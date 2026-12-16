package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/wirecontract"
)

// fakeMCPTokenRepo is an in-memory mcptoken.Repository for handler
// tests. Issue records its inputs + returns a deterministic token;
// Authenticate / Revoke / RevokeForRun are stubbed enough to let
// the rest of the suite read back the issuance.
type fakeMCPTokenRepo struct {
	mu         sync.Mutex
	issued     []mcptoken.IssueParams
	tokens     map[uuid.UUID]*mcptoken.Token
	byPlain    map[string]*mcptoken.Token
	issueCalls int
	issueErr   error
	nextToken  func(p mcptoken.IssueParams) *mcptoken.Token
}

func newFakeMCPTokenRepo() *fakeMCPTokenRepo {
	return &fakeMCPTokenRepo{
		tokens:  map[uuid.UUID]*mcptoken.Token{},
		byPlain: map[string]*mcptoken.Token{},
	}
}

func (f *fakeMCPTokenRepo) Issue(_ context.Context, p mcptoken.IssueParams) (*mcptoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueCalls++
	if f.issueErr != nil {
		return nil, f.issueErr
	}
	f.issued = append(f.issued, p)
	var tok *mcptoken.Token
	if f.nextToken != nil {
		tok = f.nextToken(p)
	} else {
		ttl := p.TTL
		if ttl <= 0 {
			ttl = mcptoken.DefaultTTL
		}
		id := uuid.New()
		tok = &mcptoken.Token{
			ID:        id,
			RunID:     p.RunID,
			IssuedAt:  time.Now().UTC(),
			ExpiresAt: time.Now().UTC().Add(ttl),
			Scopes:    append([]string(nil), p.Scopes...),
			PlainText: mcptoken.TokenPrefix + "stub-plaintext-" + id.String(),
		}
	}
	if p.Binding != nil {
		binding := *p.Binding
		tok.Binding = &binding
	}
	f.tokens[tok.ID] = tok
	if tok.PlainText != "" {
		f.byPlain[tok.PlainText] = tok
	}
	return tok, nil
}

func (f *fakeMCPTokenRepo) Authenticate(_ context.Context, plaintext string) (*mcptoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tok, ok := f.byPlain[plaintext]; ok {
		return tok, nil
	}
	return nil, mcptoken.ErrNotFound
}

func (f *fakeMCPTokenRepo) Revoke(_ context.Context, id uuid.UUID) (*mcptoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.tokens[id]
	if !ok {
		return nil, mcptoken.ErrNotFound
	}
	now := time.Now().UTC()
	tok.RevokedAt = &now
	return tok, nil
}

func (f *fakeMCPTokenRepo) RevokeForRun(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}

func (f *fakeMCPTokenRepo) GetByID(_ context.Context, id uuid.UUID) (*mcptoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.tokens[id]
	if !ok {
		return nil, mcptoken.ErrNotFound
	}
	return tok, nil
}

// auditCapture is a minimal audit.Repository that just records
// AppendChained calls. Sufficient for handler tests that assert
// the right audit row was written.
type auditCapture struct {
	mu       sync.Mutex
	appended []audit.ChainAppendParams
}

func (a *auditCapture) Append(_ context.Context, _ audit.AppendParams) (*audit.Entry, error) {
	return nil, errors.New("not implemented")
}

func (a *auditCapture) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *auditCapture) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appended = append(a.appended, p)
	return &audit.Entry{}, nil
}
func (a *auditCapture) AppendGlobalChained(_ context.Context, _ audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("not implemented")
}
func (a *auditCapture) ListForRun(_ context.Context, _ uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *auditCapture) ListForRunByCategory(_ context.Context, _ uuid.UUID, _ string) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *auditCapture) ListGlobal(_ context.Context) ([]*audit.Entry, error) {
	return nil, nil
}

func (a *auditCapture) ListGlobalByAccount(_ context.Context, _ *uuid.UUID) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *auditCapture) ListAll(_ context.Context, _ audit.ListAllParams) ([]*audit.Entry, error) {
	return nil, nil
}
func (a *auditCapture) Get(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not implemented")
}
func (a *auditCapture) LastForRun(_ context.Context, _ uuid.UUID) (*audit.Entry, error) {
	return nil, errors.New("not implemented")
}

// mcpTokenServer wires the four repos the handler needs. Uses the
// existing signingFake (defined in trace_test.go) so the request-
// signing path is testable without a real Postgres backend.
func mcpTokenServer(t *testing.T, runID uuid.UUID) (*Server, *signingFake, *fakeMCPTokenRepo, *auditCapture) {
	t.Helper()
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	au := &auditCapture{}
	rr := newOrchestratorRepo()
	rr.runs[runID] = &run.Run{ID: runID, Repo: "x/y", State: run.StatePending}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		MCPTokenRepo: mt,
		AuditRepo:    au,
	})
	return s, sf, mt, au
}

// signedMCPTokenRequest builds a POST /v0/runs/{id}/mcp-token
// request signed with the run's private key. body may be empty;
// the signature is over signing.ComputeMessage(body) per the
// installation-token convention.
func signedMCPTokenRequest(t *testing.T, s *Server, runID uuid.UUID, priv ed25519.PrivateKey, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/mcp-token",
		bytes.NewReader(body))
	if priv != nil {
		sig := ed25519.Sign(priv, signing.ComputeMessage(body))
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func TestHandleIssueMCPToken_HappyPath(t *testing.T) {
	runID := uuid.New()
	s, sf, mt, _ := mcpTokenServer(t, runID)
	priv, _ := sf.issue(t, runID)

	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", resp.Code, resp.Body.String())
	}
	var body mcpTokenResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !strings.HasPrefix(body.Token, mcptoken.TokenPrefix) {
		t.Errorf("token = %q, want prefix %q", body.Token, mcptoken.TokenPrefix)
	}
	if body.RunID != runID {
		t.Errorf("RunID = %s, want %s", body.RunID, runID)
	}
	if body.ExpiresAt.IsZero() {
		t.Error("ExpiresAt zero in response")
	}
	if len(mt.issued) != 1 {
		t.Fatalf("Issue calls = %d, want 1", len(mt.issued))
	}
	if got := mt.issued[0].RunID; got != runID {
		t.Errorf("Issue.RunID = %s, want %s", got, runID)
	}
	if got := mt.issued[0].TTL; got != mcptoken.DefaultTTL {
		t.Errorf("Issue.TTL = %v, want DefaultTTL %v", got, mcptoken.DefaultTTL)
	}
}

func TestHandleIssueMCPToken_WritesAuditRow(t *testing.T) {
	runID := uuid.New()
	s, sf, _, au := mcpTokenServer(t, runID)
	priv, _ := sf.issue(t, runID)

	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d; body = %s", resp.Code, resp.Body.String())
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit appended = %d, want 1", len(au.appended))
	}
	row := au.appended[0]
	if row.Category != CategoryMCPTokenIssued {
		t.Errorf("audit category = %q", row.Category)
	}
	if row.RunID != runID {
		t.Errorf("audit run_id = %s, want %s", row.RunID, runID)
	}
}

func TestHandleIssueMCPToken_PlaintextNotInAuditPayload(t *testing.T) {
	runID := uuid.New()
	s, sf, mt, au := mcpTokenServer(t, runID)
	plaintext := mcptoken.TokenPrefix + "secret-plaintext-leaked-if-anywhere"
	mt.nextToken = func(p mcptoken.IssueParams) *mcptoken.Token {
		return &mcptoken.Token{
			ID:        uuid.New(),
			RunID:     p.RunID,
			IssuedAt:  time.Now().UTC(),
			ExpiresAt: time.Now().UTC().Add(time.Hour),
			PlainText: plaintext,
		}
	}
	priv, _ := sf.issue(t, runID)

	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d", resp.Code)
	}
	if len(au.appended) != 1 {
		t.Fatalf("audit appended = %d", len(au.appended))
	}
	if strings.Contains(string(au.appended[0].Payload), plaintext) {
		t.Errorf("audit payload leaked plaintext: %s", au.appended[0].Payload)
	}
}

func TestHandleIssueMCPToken_RejectsUnsignedRequest(t *testing.T) {
	runID := uuid.New()
	s, _, _, _ := mcpTokenServer(t, runID)

	resp := signedMCPTokenRequest(t, s, runID, nil, []byte{})
	if resp.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 on missing signature", resp.Code)
	}
}

func TestHandleIssueMCPToken_RejectsBadSignature(t *testing.T) {
	runID := uuid.New()
	s, sf, _, _ := mcpTokenServer(t, runID)
	// Issue a key for the run, then sign with a DIFFERENT random
	// key so Verify rejects.
	_, _ = sf.issue(t, runID)
	_, otherPriv, _ := ed25519.GenerateKey(nil)

	resp := signedMCPTokenRequest(t, s, runID, otherPriv, []byte{})
	if resp.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 on bad signature", resp.Code)
	}
}

func TestHandleIssueMCPToken_RejectsMissingSigningKey(t *testing.T) {
	// Run exists but no signing key was issued for it.
	runID := uuid.New()
	s, _, _, _ := mcpTokenServer(t, runID)
	_, priv, _ := ed25519.GenerateKey(nil)

	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 on missing signing key", resp.Code)
	}
}

func TestHandleIssueMCPToken_RejectsUnknownRun(t *testing.T) {
	// Server wired but the run id doesn't exist.
	runID := uuid.New()
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	au := &auditCapture{}
	rr := newOrchestratorRepo()
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		MCPTokenRepo: mt,
		AuditRepo:    au,
	})

	_, priv, _ := ed25519.GenerateKey(nil)
	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.Code)
	}
	if len(mt.issued) != 0 {
		t.Errorf("Issue called despite unknown run")
	}
}

func TestHandleIssueMCPToken_RejectsBadUUID(t *testing.T) {
	runID := uuid.New()
	s, _, _, _ := mcpTokenServer(t, runID)

	req := httptest.NewRequest(http.MethodPost, "/v0/runs/not-a-uuid/mcp-token", http.NoBody)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestHandleIssueMCPToken_503WhenMCPRepoMissing(t *testing.T) {
	s := New(Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     newOrchestratorRepo(),
		SigningRepo: newSigningFake(),
	})

	resp := signedMCPTokenRequest(t, s, uuid.New(), nil, []byte{})
	if resp.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.Code)
	}
}

func TestHandleIssueMCPToken_AuditRepoMissing_StillIssues(t *testing.T) {
	// Best-effort audit: a missing AuditRepo doesn't unwind issuance.
	runID := uuid.New()
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	rr := newOrchestratorRepo()
	rr.runs[runID] = &run.Run{ID: runID, Repo: "x/y", State: run.StatePending}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		SigningRepo:  sf,
		MCPTokenRepo: mt,
		// AuditRepo intentionally nil
	})
	priv, _ := sf.issue(t, runID)

	resp := signedMCPTokenRequest(t, s, runID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201 (audit-missing should not block)", resp.Code)
	}
	if len(mt.issued) != 1 {
		t.Errorf("Issue should still fire when AuditRepo is missing")
	}
}

// --- bearer-auth middleware tests (E19.8 routing) ---

// stubMCPAuthenticator implements mcptokenAuthenticator with a
// fixed return so the middleware test can assert routing without
// running the real Postgres-backed repo.
type stubMCPAuthenticator struct {
	token  *mcptoken.Token
	err    error
	called int
}

func (s *stubMCPAuthenticator) Authenticate(_ context.Context, _ string) (*mcptoken.Token, error) {
	s.called++
	if s.err != nil {
		return nil, s.err
	}
	return s.token, nil
}

func TestBearerAuth_MCPTokenRoutesToMCPAuthenticator(t *testing.T) {
	runID := uuid.New()
	mcpAuth := &stubMCPAuthenticator{
		token: &mcptoken.Token{
			ID:        uuid.New(),
			RunID:     runID,
			ExpiresAt: time.Now().UTC().Add(time.Hour),
			Scopes:    []string{"mcp:read"},
		},
	}

	// Register the token's run (untenanted) so the mcp:run account lookup
	// returns ("", nil): bearerAuth fails closed on ANY GetRunAccountID error
	// (incl. ErrNotFound), and an mcp:run token is always run-bound in
	// production, so a registered run is the realistic fixture for routing.
	fr := newFakeRepo()
	fr.runs[runID] = &run.Run{ID: runID}

	var captured Identity
	h := newServer(t, fr).bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+mcptoken.TokenPrefix+"matchingplaintext")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if captured.Subject != "mcp:run:"+runID.String() {
		t.Errorf("Subject = %q, want mcp:run:%s", captured.Subject, runID)
	}
	if len(captured.Scopes) != 1 || captured.Scopes[0] != "mcp:read" {
		t.Errorf("Scopes = %v, want [mcp:read]", captured.Scopes)
	}
	if mcpAuth.called != 1 {
		t.Errorf("MCP authenticator called %d times; want 1", mcpAuth.called)
	}
}

func TestBearerAuth_APITokenSkipsMCPRoute(t *testing.T) {
	mcpAuth := &stubMCPAuthenticator{}
	h := newServer(t, newFakeRepo()).bearerAuth(nil, mcpAuth, nil)(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", http.NoBody)
	req.Header.Set("Authorization", "Bearer fhk_apitokenstylevaluethatishhopefullyenoughlong")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if mcpAuth.called != 0 {
		t.Errorf("MCP authenticator hit on fhk_ token; called %d times", mcpAuth.called)
	}
}

// --- write:scope-amendments grant (E22.X / #961) ---

// scopeAmendmentTokenServer is mcpTokenServer plus a seeded executing
// stage of the given type and a scope-amendment repo, exercising the
// NON-self-retry implement path: the run carries no workflow spec, so
// resolveAgentSelfRetry contributes nothing and the grant must come
// from the unconditional implement-stage branch alone.
func scopeAmendmentTokenServer(t *testing.T, stageType run.StageType) (*Server, *signingFake, *fakeMCPTokenRepo, *orchestratorRepo, *run.Run, *run.Stage) {
	t.Helper()
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	stage := rr.seedStage(runRow.ID, 1, run.StageStateRunning)
	stage.Type = stageType
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		SigningRepo:        sf,
		MCPTokenRepo:       mt,
		AuditRepo:          &auditCapture{},
		ScopeAmendmentRepo: newFakeScopeAmendmentRepo(),
	})
	return s, sf, mt, rr, runRow, stage
}

func TestHandleIssueMCPToken_ImplementStageGrantsScopeAmendments(t *testing.T) {
	s, sf, mt, _, runRow, _ := scopeAmendmentTokenServer(t, run.StageTypeImplement)
	priv, _ := sf.issue(t, runRow.ID)

	resp := signedMCPTokenRequest(t, s, runRow.ID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d; body = %s", resp.Code, resp.Body.String())
	}
	if len(mt.issued) != 1 {
		t.Fatalf("Issue calls = %d, want 1", len(mt.issued))
	}
	scopes := mt.issued[0].Scopes
	want := map[string]bool{"mcp:read": false, "write:scope-amendments": false}
	for _, sc := range scopes {
		if sc == "write:retries" {
			t.Errorf("non-self-retry implement token granted write:retries: %v", scopes)
		}
		if _, ok := want[sc]; ok {
			want[sc] = true
		}
	}
	for sc, got := range want {
		if !got {
			t.Errorf("implement-stage token missing scope %q: %v", sc, scopes)
		}
	}
}

func TestHandleIssueMCPToken_PlanStageOmitsScopeAmendments(t *testing.T) {
	s, sf, mt, _, runRow, _ := scopeAmendmentTokenServer(t, run.StageTypePlan)
	priv, _ := sf.issue(t, runRow.ID)

	resp := signedMCPTokenRequest(t, s, runRow.ID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d; body = %s", resp.Code, resp.Body.String())
	}
	for _, sc := range mt.issued[0].Scopes {
		if sc == "write:scope-amendments" {
			t.Errorf("plan-stage token granted write:scope-amendments: %v", mt.issued[0].Scopes)
		}
	}
}

// --- write:messages grant (E77.3 / #3737, ADR-081 rule 3) ---

// TestHandleIssueMCPToken_WriteMessagesGrantTable pins the stage-typed
// write:messages grant: plan and review carry it; implement, deploy and
// acceptance do NOT. Every row runs the SAME spec-less fixture differing only
// in the executing stage's type, so the stage-type predicate is the only thing
// withholding the scope.
func TestHandleIssueMCPToken_WriteMessagesGrantTable(t *testing.T) {
	cases := []struct {
		typ  run.StageType
		want bool
	}{
		{run.StageTypePlan, true},
		{run.StageTypeReview, true},
		{run.StageTypeImplement, false},
		{run.StageTypeDeploy, false},
		{run.StageTypeAcceptance, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.typ), func(t *testing.T) {
			s, sf, mt, _, runRow, _ := scopeAmendmentTokenServer(t, tc.typ)
			got := false
			for _, sc := range issuedScopes(t, s, sf, mt, runRow) {
				if sc == "write:messages" {
					got = true
				}
			}
			if got != tc.want {
				t.Errorf("%s-stage token carries write:messages = %v, want %v", tc.typ, got, tc.want)
			}
		})
	}
}

// TestHandleIssueMCPToken_ImplementStageDoesNotCarryWriteMessages is the
// named invariant-#8 pin: the implement token's scope set is EXACTLY
// {mcp:read, write:scope-amendments} — widening the mint predicate adds
// write:messages and fails the want-set comparison.
func TestHandleIssueMCPToken_ImplementStageDoesNotCarryWriteMessages(t *testing.T) {
	s, sf, mt, _, runRow, _ := scopeAmendmentTokenServer(t, run.StageTypeImplement)
	scopes := issuedScopes(t, s, sf, mt, runRow)
	want := []string{"mcp:read", "write:scope-amendments"}
	if strings.Join(scopes, ",") != strings.Join(want, ",") {
		t.Errorf("implement-stage scopes = %v, want exactly %v", scopes, want)
	}
}

// TestHandleIssueMCPToken_NoResolvableStageOmitsWriteMessages: a run whose
// every stage is terminal resolves no executing stage, so no stage type is
// admitted and the scope is withheld.
func TestHandleIssueMCPToken_NoResolvableStageOmitsWriteMessages(t *testing.T) {
	s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
		stageSeed{run.StageTypePlan, run.StageStateSucceeded})
	for _, sc := range issuedScopes(t, s, sf, mt, runRow) {
		if sc == "write:messages" {
			t.Errorf("no-executing-stage token granted write:messages: %v", sc)
		}
	}
}

// --- #1030: local-runner first-stage fallback ---

// stageSeed is one stage to seed for the fallback contract tests;
// slice order is sequence order.
type stageSeed struct {
	typ   run.StageType
	state run.StageState
}

// scopeAmendmentTokenServerSeeded is scopeAmendmentTokenServer with
// caller-controlled stage shapes, for the #1030 fallback contracts:
// local-runner stages stay `pending` for their whole execution, so
// the grant must resolve runs with NO dispatched/running stage.
func scopeAmendmentTokenServerSeeded(t *testing.T, seeds ...stageSeed) (*Server, *signingFake, *fakeMCPTokenRepo, *run.Run) {
	t.Helper()
	sf := newSigningFake()
	mt := newFakeMCPTokenRepo()
	rr := newOrchestratorRepo()
	runRow := rr.seedRun()
	for i, seed := range seeds {
		st := rr.seedStage(runRow.ID, i+1, seed.state)
		st.Type = seed.typ
	}
	s := New(Config{
		Addr:               "127.0.0.1:0",
		RunRepo:            rr,
		SigningRepo:        sf,
		MCPTokenRepo:       mt,
		AuditRepo:          &auditCapture{},
		ScopeAmendmentRepo: newFakeScopeAmendmentRepo(),
	})
	return s, sf, mt, runRow
}

func issuedScopes(t *testing.T, s *Server, sf *signingFake, mt *fakeMCPTokenRepo, runRow *run.Run) []string {
	t.Helper()
	priv, _ := sf.issue(t, runRow.ID)
	resp := signedMCPTokenRequest(t, s, runRow.ID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("issue status = %d; body = %s", resp.Code, resp.Body.String())
	}
	if len(mt.issued) != 1 {
		t.Fatalf("Issue calls = %d, want 1", len(mt.issued))
	}
	return mt.issued[0].Scopes
}

func TestHandleIssueMCPToken_PendingImplementOnlyGrantsScopeAmendments(t *testing.T) {
	// Decomposition-child shape (#1030, run 8b0282a2): the run's ONLY
	// stage is a still-pending implement stage. Fails on the pre-fix
	// dispatched/running-only gate.
	s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
		stageSeed{run.StageTypeImplement, run.StageStatePending})

	scopes := issuedScopes(t, s, sf, mt, runRow)
	found := false
	for _, sc := range scopes {
		if sc == "write:scope-amendments" {
			found = true
		}
	}
	if !found {
		t.Errorf("pending-implement child token missing write:scope-amendments: %v", scopes)
	}
}

func TestHandleIssueMCPToken_PlanFirstOmitsScopeAmendments(t *testing.T) {
	// The fallback stops at the FIRST non-terminal stage: a plan stage
	// ahead of the pending implement stage keeps the scope off the
	// token — pending AND awaiting_approval (non-terminal, must not be
	// skipped) both block.
	for _, planState := range []run.StageState{run.StageStatePending, run.StageStateAwaitingApproval} {
		t.Run(string(planState), func(t *testing.T) {
			s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
				stageSeed{run.StageTypePlan, planState},
				stageSeed{run.StageTypeImplement, run.StageStatePending})

			for _, sc := range issuedScopes(t, s, sf, mt, runRow) {
				if sc == "write:scope-amendments" {
					t.Errorf("plan-first token granted write:scope-amendments")
				}
			}
		})
	}
}

func TestHandleIssueMCPToken_SucceededPlanPendingImplementGrantsScopeAmendments(t *testing.T) {
	// Post-approval local gap: plan succeeded, implement still pending
	// (no orchestrator dispatch under a local runner) — terminal
	// stages are skipped and the implement stage resolves.
	s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
		stageSeed{run.StageTypePlan, run.StageStateSucceeded},
		stageSeed{run.StageTypeImplement, run.StageStatePending})

	scopes := issuedScopes(t, s, sf, mt, runRow)
	found := false
	for _, sc := range scopes {
		if sc == "write:scope-amendments" {
			found = true
		}
	}
	if !found {
		t.Errorf("succeeded-plan/pending-implement token missing write:scope-amendments: %v", scopes)
	}
}

// --- #1030 fallback × agent_self_retry (direct pins, PR #1032 concern 4f13d8b2) ---

func TestHandleIssueMCPToken_PendingImplementSelfRetryGrantsWriteRetries(t *testing.T) {
	// Decomposition-child shape: the run's ONLY stage is a still-
	// pending implement stage whose spec stage opts into
	// executor.agent_self_retry. The #1030 fallback must resolve the
	// pending stage so the token carries write:retries. Workflow key
	// matches seedRun's WorkflowID ("w"); resolveAgentSelfRetry looks
	// the spec stage up by sequence, so the implement-only spec mirrors
	// the implement-only stage row.
	s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
		stageSeed{run.StageTypeImplement, run.StageStatePending})
	runRow.WorkflowSpec = []byte(`
version: "0.3"
workflows:
  w:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
          agent_self_retry: true
        produces:
          - artifact: pull_request
`)

	scopes := issuedScopes(t, s, sf, mt, runRow)
	found := false
	for _, sc := range scopes {
		if sc == "write:retries" {
			found = true
		}
	}
	if !found {
		t.Errorf("pending-implement self-retry child token missing write:retries: %v", scopes)
	}
}

func TestHandleIssueMCPToken_PlanFirstSelfRetryOmitsWriteRetries(t *testing.T) {
	// Plan-first run with the implement stage opted into
	// agent_self_retry: the fallback stops at the FIRST non-terminal
	// stage (the plan stage), which does not opt in, so write:retries
	// must stay off the token.
	s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t,
		stageSeed{run.StageTypePlan, run.StageStatePending},
		stageSeed{run.StageTypeImplement, run.StageStatePending})
	runRow.WorkflowSpec = []byte(`
version: "0.3"
workflows:
  w:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          agent_self_retry: true
        produces:
          - artifact: pull_request
`)

	for _, sc := range issuedScopes(t, s, sf, mt, runRow) {
		if sc == "write:retries" {
			t.Errorf("plan-first token granted write:retries")
		}
	}
}

// TestHandleIssueMCPToken_TokenCanReadOwnRunAmendments is the
// end-to-end auth check the #961 plan names: a freshly issued
// implement-stage agent token GETs its own run's scope amendments
// (200) through the full bearer-auth middleware, and gets 403 on
// another run's.
func TestHandleIssueMCPToken_TokenCanReadOwnRunAmendments(t *testing.T) {
	s, sf, _, rr, runRow, _ := scopeAmendmentTokenServer(t, run.StageTypeImplement)
	priv, _ := sf.issue(t, runRow.ID)

	resp := signedMCPTokenRequest(t, s, runRow.ID, priv, []byte{})
	if resp.Code != http.StatusCreated {
		t.Fatalf("issue status = %d; body = %s", resp.Code, resp.Body.String())
	}
	var issued mcpTokenResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}

	// Own run → 200 through the real middleware + handler chain.
	req := httptest.NewRequest(http.MethodGet,
		"/v0/runs/"+runRow.ID.String()+"/scope-amendments", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+issued.Token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("own-run GET status = %d; body = %s", w.Code, w.Body.String())
	}

	// Another run → 403.
	otherRun := rr.seedRun()
	req = httptest.NewRequest(http.MethodGet,
		"/v0/runs/"+otherRun.ID.String()+"/scope-amendments", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+issued.Token)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-run GET status = %d, want 403; body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "cross_run_scope_amendment") {
		t.Errorf("body: %s", w.Body.String())
	}
}

// TestHandleIssueMCPToken_ScopesNeverReachHostDispatch pins #3500 done-means
// 2: the one token the acceptance sandbox can mint via its signing key — the
// run-bound MCP token — never carries write:runs or write:approvals, the two
// scopes mcpToolScopes grants the host-spawn verbs (fishhawk_run_stage /
// dispatch_stage / run_children / drive_run) under, so it cannot reach the
// host-dispatch marker on ANY stage type, including the self-retry shape that
// widens the grant to write:retries.
func TestHandleIssueMCPToken_ScopesNeverReachHostDispatch(t *testing.T) {
	for _, typ := range []run.StageType{run.StageTypePlan, run.StageTypeImplement, run.StageTypeReview, run.StageTypeAcceptance} {
		t.Run(string(typ), func(t *testing.T) {
			s, sf, mt, runRow := scopeAmendmentTokenServerSeeded(t, stageSeed{typ, run.StageStateRunning})
			for _, sc := range issuedScopes(t, s, sf, mt, runRow) {
				if sc == "write:runs" || sc == "write:approvals" {
					t.Errorf("%s-stage MCP token granted %s (reaches the host-dispatch marker): %v", typ, sc, mt.issued[0].Scopes)
				}
			}
		})
	}
}

const mintSHA = "abcdef0123456789abcdef0123456789abcdef01"

// A second read would authorize a different stage. Return rows even with
// an error to catch use of a partial result on both mint and preflight.
type mintStageRepo struct {
	run.Repository
	stages     []*run.Stage
	err        error
	reads      int
	beforeList func()
}

func (m *mintStageRepo) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	if m.beforeList != nil {
		m.beforeList()
	}
	m.reads++
	if m.reads > 1 {
		return []*run.Stage{{ID: uuid.New(), RunID: id, Type: run.StageTypeReview, State: run.StageStateRunning}}, nil
	}
	return m.stages, m.err
}

func mintWire(id uuid.UUID, attempt, base string) string {
	return fmt.Sprintf(`{"stage_id":%q,"stage_attempt":%q,"base_sha":%q}`, id.String(), attempt, base)
}

func checkMintSuccess(t *testing.T, w *httptest.ResponseRecorder, tokens *fakeMCPTokenRepo, logs *auditCapture, row *run.Run, scopes []string, binding *mcptoken.Binding) {
	t.Helper()
	if w.Code != 201 || len(tokens.issued) != 1 || len(tokens.tokens) != 1 || len(logs.appended) != 1 {
		t.Fatalf("status=%d issued=%d stored=%d audits=%d, want 201 and one of each", w.Code, len(tokens.issued), len(tokens.tokens), len(logs.appended))
	}
	var out mcpTokenResponse
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Token == "" || out.RunID != row.ID || out.TokenID == uuid.Nil || out.ExpiresAt.IsZero() {
		t.Fatal("invalid 201 token response")
	}
	stored, err := tokens.Authenticate(t.Context(), out.Token)
	if err != nil || stored.ID != out.TokenID || !stored.ExpiresAt.Equal(out.ExpiresAt) || stored.RunID != row.ID || !slices.Equal(stored.Scopes, scopes) {
		t.Fatalf("persisted token or grants differ, expected %v", scopes)
	}
	p := tokens.issued[0]
	if p.TTL != mcptoken.DefaultTTL || p.AccountID != row.AccountID || !slices.Equal(p.Scopes, scopes) {
		t.Error("wrong mint parameters")
	}
	for _, got := range []*mcptoken.Binding{p.Binding, stored.Binding} {
		if (got == nil) != (binding == nil) || (got != nil && *got != *binding) {
			t.Error("wrong binding at Issue or Authenticate")
		}
	}
	e := logs.appended[0]
	var payload struct {
		ID     uuid.UUID `json:"token_id"`
		Scopes []string  `json:"scopes"`
	}
	if e.Category != "mcp_token_issued" || e.RunID != row.ID || json.Unmarshal(e.Payload, &payload) != nil ||
		payload.ID != out.TokenID || !slices.Equal(payload.Scopes, scopes) || bytes.Contains(e.Payload, []byte(out.Token)) {
		t.Error("wrong issuance audit or plaintext leak")
	}
}

func checkMintRefusal(t *testing.T, w *httptest.ResponseRecorder, tokens *fakeMCPTokenRepo, logs *auditCapture, status int, code string, calls int) {
	t.Helper()
	var env errorEnvelope
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Error.Code != code ||
		tokens.issueCalls != calls || len(tokens.tokens) != 0 || len(logs.appended) != 0 {
		t.Fatalf("want %d %s and %d Issue calls, got status=%d calls=%d stored=%d audits=%d", status, code, calls, w.Code, tokens.issueCalls, len(tokens.tokens), len(logs.appended))
	}
	if strings.Contains(w.Body.String(), "private-canary") {
		t.Error("refusal echoed input or storage details")
	}
}

func TestHandleIssueMCPToken_PlanDefectGrant(t *testing.T) {
	const workflow = `
version: "0.3"
workflows:
  w:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
          agent_self_retry: %s
        produces:
          - artifact: pull_request
`
	for _, name := range []string{
		"running", "dispatched", "pending", "parked", "completed", "host-wait", "terminal-run", "absent", "stamp-less", "zero-stamp",
		"foreign-stage", "wrong-id", "wrong-attempt", "first", "later", "list-error", "legacy-list-error", "race", "issue-error",
		"empty", "object", "legacy", "uppercase", "order", "4096", "4097", "retry-on", "retry-off", "spec-absent", "spec-unreadable",
	} {
		t.Run(name, func(t *testing.T) {
			s, sf, mt, repo, row, stage := scopeAmendmentTokenServer(t, run.StageTypeImplement)
			au := s.cfg.AuditRepo.(*auditCapture)
			stages := &mintStageRepo{Repository: repo, stages: []*run.Stage{stage}}
			s.cfg.RunRepo = stages
			priv, _ := sf.issue(t, row.ID)
			attempt := run.StageAttemptToken(stage.DispatchedAt)
			body := mintWire(stage.ID, attempt, mintSHA)
			want := &mcptoken.Binding{StageID: stage.ID, StageAttempt: attempt, BaseSHA: mintSHA}
			scopes := []string{"mcp:read", "write:scope-amendments", "write:plan-defects"}
			status, code, calls, reads := 201, "", 0, 1
			switch name {
			case "running", "spec-absent":
			case "dispatched":
				stage.State = run.StageStateDispatched
			case "retry-on", "retry-off":
				row.Repo = "other/widget"
				row.WorkflowSpec = []byte(fmt.Sprintf(workflow, fmt.Sprint(name == "retry-on")))
				if name == "retry-on" {
					scopes = []string{"mcp:read", "write:retries", "write:scope-amendments", "write:plan-defects"}
				}
			case "spec-unreadable":
				row.WorkflowSpec = []byte("broken: [")
			case "empty", "object", "legacy":
				body = map[string]string{"empty": "", "object": "{}", "legacy": `{"old":{"stage_id":null},"v":1}`}[name]
				want, scopes = nil, scopes[:2]
			case "uppercase":
				body = mintWire(stage.ID, attempt, strings.ToUpper(mintSHA))
			case "order":
				body = fmt.Sprintf(`{"base_sha":%q,"stage_attempt":%q,"stage_id":%q}`, mintSHA, attempt, stage.ID)
			case "4096", "4097":
				body += strings.Repeat(" ", 4096-len(body))
				if name == "4097" {
					body += " "
					status, code, reads = 413, "body_too_large", 0
				}
			case "race":
				mt.issueErr = fmt.Errorf("lost dispatch: %w", mcptoken.ErrAttemptMismatch)
				status, code, calls = 409, "plan_defect_attempt_mismatch", 1
			case "issue-error":
				mt.issueErr = errors.New("private-canary")
				status, code, calls = 500, "internal_error", 1
			case "list-error", "legacy-list-error":
				row.WorkflowSpec = []byte(fmt.Sprintf(workflow, "true"))
				stages.err = errors.New("private-canary")
				if name == "list-error" {
					status, code = 503, "plan_defect_binding_unavailable"
				} else {
					body, want, scopes = "", nil, scopes[:1]
				}
			default:
				status, code = 409, "plan_defect_attempt_mismatch"
				switch name {
				case "pending":
					stage.State = run.StageStatePending
				case "parked":
					stage.State = run.StageStateAwaitingScopeDecision
				case "host-wait":
					stage.State = run.StageStateAwaitingHostDispatch
				case "completed":
					stage.State = run.StageStateSucceeded
				case "terminal-run":
					row.State = run.StateSucceeded
				case "absent":
					stages.stages = nil
				case "stamp-less":
					stage.DispatchedAt = nil
				case "zero-stamp":
					stage.DispatchedAt = &time.Time{}
					body = mintWire(stage.ID, "0001-01-01T00:00:00Z", mintSHA)
				case "foreign-stage":
					stage.RunID = uuid.New()
				case "wrong-id":
					body = mintWire(uuid.New(), attempt, mintSHA)
				case "wrong-attempt":
					body = mintWire(stage.ID, attempt+" ", mintSHA)
				case "first", "later":
					second := *stage
					second.ID, second.Sequence = uuid.New(), 2
					stages.stages = append(stages.stages, &second)
					if name == "later" {
						body = mintWire(second.ID, attempt, mintSHA)
					} else {
						status = 201
					}
				default:
					t.Fatal("unknown fixture")
				}
			}
			resp := signedMCPTokenRequest(t, s, row.ID, priv, []byte(body))
			if status == 201 {
				checkMintSuccess(t, resp, mt, au, row, scopes, want)
			} else {
				checkMintRefusal(t, resp, mt, au, status, code, calls)
			}
			if stages.reads != reads {
				t.Fatalf("stage snapshots=%d want %d", stages.reads, reads)
			}
		})
	}
	for _, typ := range []run.StageType{run.StageTypePlan, run.StageTypeReview, run.StageTypeDeploy, run.StageTypeAcceptance, "unknown"} {
		t.Run(string(typ), func(t *testing.T) {
			s, sf, mt, _, row, stage := scopeAmendmentTokenServer(t, typ)
			priv, _ := sf.issue(t, row.ID)
			au := s.cfg.AuditRepo.(*auditCapture)
			body := mintWire(stage.ID, run.StageAttemptToken(stage.DispatchedAt), mintSHA)
			resp := signedMCPTokenRequest(t, s, row.ID, priv, []byte(body))
			checkMintRefusal(t, resp, mt, au, 409, "plan_defect_attempt_mismatch", 0)
			ordinary := []string{"mcp:read"}
			if typ == run.StageTypePlan || typ == run.StageTypeReview {
				ordinary = append(ordinary, "write:messages")
			}
			checkMintSuccess(t, signedMCPTokenRequest(t, s, row.ID, priv, []byte("{}")), mt, au, row, ordinary, nil)
		})
	}
	t.Run("wire", testPlanDefectMintWire)
}

func testPlanDefectMintWire(t *testing.T) {
	s, sf, _, repo, row, st := scopeAmendmentTokenServer(t, run.StageTypeImplement)
	fresh := func() (*fakeMCPTokenRepo, *auditCapture, *mintStageRepo) {
		mt, au := newFakeMCPTokenRepo(), &auditCapture{}
		stages := &mintStageRepo{Repository: repo, stages: []*run.Stage{st}}
		s.cfg.MCPTokenRepo, s.cfg.AuditRepo, s.cfg.RunRepo = mt, au, stages
		return mt, au, stages
	}
	priv, _ := sf.issue(t, row.ID)
	attempt := run.StageAttemptToken(st.DispatchedAt)
	full := mintWire(st.ID, attempt, mintSHA)
	prefix := strings.TrimSuffix(full, "}")
	cases := map[string]string{
		"array": "[]", "null": "null", "malformed": "{", "trailing": full + "{}", "trailing-junk": full + "!", "unterminated": prefix,
		"invalid-key": prefix + ",3:4}", "bad-legacy": `{"old":}`, "unknown": prefix + `,"private-canary":true}`,
		"case": prefix + `,"BASE_SHA":"private-canary"}`, "escaped-repeat": prefix + `,"base_\u0073ha":"` + mintSHA + `"}`,
		"bad-uuid":     strings.Replace(full, st.ID.String(), st.ID.String()[:35]+"z", 1),
		"compact-uuid": strings.Replace(full, st.ID.String(), strings.ReplaceAll(st.ID.String(), "-", ""), 1),
		"zero-uuid":    mintWire(uuid.Nil, attempt, mintSHA), "blank": mintWire(st.ID, "  ", mintSHA),
		"non-hex": mintWire(st.ID, attempt, "g"+mintSHA[1:]), "short": mintWire(st.ID, attempt, mintSHA[1:]), "long": mintWire(st.ID, attempt, mintSHA+"0"),
	}
	for key, value := range map[string]string{"stage_id": st.ID.String(), "stage_attempt": attempt, "base_sha": mintSHA} {
		field := fmt.Sprintf("%q:%q", key, value)
		cases["only-"+key] = "{" + field + "}"
		cases["repeat-"+key] = prefix + "," + field + "}"
		cases["omit-"+key] = strings.Replace(strings.Replace(full, field+",", "", 1), ","+field, "", 1)
		for kind, raw := range map[string]string{"null": "null", "type": "17", "empty": `""`} {
			cases[kind+"-"+key] = strings.Replace(full, field, fmt.Sprintf("%q:%s", key, raw), 1)
		}
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			mt, au, stages := fresh()
			w := signedMCPTokenRequest(t, s, row.ID, priv, []byte(body))
			checkMintRefusal(t, w, mt, au, 400, "validation_failed", 0)
			if stages.reads != 0 {
				t.Error("invalid wire reached stage store")
			}
		})
	}
	for name, body := range map[string]string{"tamper": mintWire(st.ID, attempt, "0"+mintSHA[1:]), "signature-first": "{"} {
		t.Run(name, func(t *testing.T) {
			mt, au, stages := fresh()
			r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+row.ID.String()+"/mcp-token", strings.NewReader(body))
			r.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, signing.ComputeMessage([]byte(full)))))
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			checkMintRefusal(t, w, mt, au, 401, "signature_invalid", 0)
			if stages.reads != 0 {
				t.Error("unsigned body reached stage store")
			}
		})
	}
}

func TestPlanDefectMintMixedVersions(t *testing.T) {
	s, sf, mt, _, row, _ := scopeAmendmentTokenServer(t, run.StageTypeImplement)
	priv, _ := sf.issue(t, row.ID)
	checkMintSuccess(t, signedMCPTokenRequest(t, s, row.ID, priv, nil), mt, s.cfg.AuditRepo.(*auditCapture), row, []string{"mcp:read", "write:scope-amendments"}, nil)
}

// This spy always returns its configured row, even for the wrong ID. A
// fallback lookup must be observable independently of the row comparisons.
type mintLookup struct {
	mcptoken.Repository
	token *mcptoken.Token
	err   error
	ids   []uuid.UUID
}

func (m *mintLookup) GetByID(_ context.Context, id uuid.UUID) (*mcptoken.Token, error) {
	m.ids = append(m.ids, id)
	return m.token, m.err
}

func TestPlanDefectBearerPreflight(t *testing.T) {
	const (
		agent    = "agent_token_required"
		lost     = "authentication_required"
		mismatch = "plan_defect_attempt_mismatch"
		scope    = "insufficient_scope"
	)
	for _, tc := range []struct {
		name            string
		status          int
		code            string
		lookups, stages int
	}{
		{"ok", 200, "", 1, 1}, {"snapshot", 200, "", 1, 1}, {"dispatched", 200, "", 1, 1},
		{"no-token-store", 503, "plan_defect_unconfigured", 0, 0}, {"no-run-store", 503, "plan_defect_unconfigured", 0, 0},
		{"anonymous", 401, lost, 0, 0}, {"session", 403, agent, 0, 0}, {"api", 403, agent, 0, 0},
		{"no-header", 403, agent, 0, 0}, {"prefix", 403, agent, 0, 0}, {"subject", 403, agent, 0, 0},
		{"bad-subject", 403, agent, 0, 0}, {"zero-subject", 403, agent, 0, 0},
		{"no-id", 403, agent, 0, 0}, {"bad-id", 403, agent, 0, 0}, {"zero-id", 403, agent, 0, 0},
		{"other-run", 403, "cross_run_plan_defect", 0, 0}, {"missing-scope", 403, scope, 0, 0},
		{"not-found", 401, lost, 1, 0}, {"gone", 401, lost, 1, 0}, {"expired-error", 401, lost, 1, 0},
		{"token-error", 500, "internal_error", 1, 0}, {"stored-id", 403, agent, 1, 0}, {"stored-run", 403, agent, 1, 0},
		{"stored-scope", 403, scope, 1, 0}, {"revoked", 401, lost, 1, 0}, {"expired", 401, lost, 1, 0}, {"zero-expiry", 401, lost, 1, 0},
		{"missing-binding", 409, mismatch, 1, 0}, {"empty-attempt", 409, mismatch, 1, 0}, {"zero-stage", 409, mismatch, 1, 0},
		{"missing-base", 409, mismatch, 1, 0}, {"invalid-base", 409, mismatch, 1, 0}, {"uppercase-base", 409, mismatch, 1, 0},
		{"stage-error", 500, "internal_error", 1, 1}, {"absent", 409, mismatch, 1, 1}, {"terminal-run", 409, mismatch, 1, 1},
		{"wrong-stage", 409, mismatch, 1, 1}, {"later", 409, mismatch, 1, 1}, {"foreign-stage", 409, mismatch, 1, 1},
		{"stale", 409, mismatch, 1, 1}, {"plan", 409, mismatch, 1, 1}, {"review", 409, mismatch, 1, 1},
		{"pending", 409, mismatch, 1, 1}, {"parked", 409, mismatch, 1, 1}, {"completed", 409, mismatch, 1, 1},
		{"stamp-less", 409, mismatch, 1, 1}, {"zero-stamp", 409, mismatch, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, repo, row, stage := scopeAmendmentTokenServer(t, run.StageTypeImplement)
			stages := &mintStageRepo{Repository: repo, stages: []*run.Stage{stage}}
			tokenID := uuid.New()
			b := mcptoken.Binding{StageID: stage.ID, StageAttempt: run.StageAttemptToken(stage.DispatchedAt), BaseSHA: mintSHA}
			now := time.Now()
			tok := &mcptoken.Token{ID: tokenID, RunID: row.ID, Scopes: []string{"write:plan-defects"}, ExpiresAt: now.Add(time.Hour), Binding: &b}
			lookup := &mintLookup{token: tok}
			s.cfg.MCPTokenRepo, s.cfg.RunRepo = lookup, stages
			id := Identity{Subject: "mcp:run:" + row.ID.String(), TokenID: tokenID.String(), Scopes: slices.Clone(tok.Scopes)}
			body := strings.NewReader("unread")
			req := httptest.NewRequest(http.MethodPost, "/", body)
			bearer := mcptoken.TokenPrefix + uuid.NewString()
			req.Header.Set("Authorization", "Bearer "+bearer)
			switch tc.name {
			case "ok":
			case "snapshot":
				stages.beforeList = func() {
					tok.Binding = &mcptoken.Binding{StageID: b.StageID, StageAttempt: b.StageAttempt, BaseSHA: strings.Repeat("1", 40)}
				}
			case "dispatched":
				stage.State = run.StageStateDispatched
			case "no-token-store":
				s.cfg.MCPTokenRepo = nil
			case "no-run-store":
				s.cfg.RunRepo = nil
			case "anonymous":
				id = Identity{}
			case "session":
				id = Identity{Subject: "github:test", SessionID: uuid.NewString()}
			case "api":
				id.Subject = "github:test"
				req.Header.Set("Authorization", "Bearer fhk_"+uuid.NewString())
			case "no-header":
				req.Header.Del("Authorization")
			case "prefix":
				req.Header.Set("Authorization", "Bearer fhk_"+uuid.NewString())
			case "subject":
				id.Subject = "github:other"
			case "bad-subject":
				id.Subject = "mcp:run:invalid"
			case "zero-subject":
				id.Subject = "mcp:run:" + uuid.Nil.String()
			case "no-id":
				id.TokenID = ""
			case "bad-id":
				id.TokenID = tokenID.String()[:35] + "z"
			case "zero-id":
				id.TokenID = uuid.Nil.String()
			case "other-run":
				id.Subject = "mcp:run:" + uuid.NewString()
			case "missing-scope":
				id.Scopes = []string{"write:scope-amendments"}
			case "not-found":
				lookup.err = mcptoken.ErrNotFound
			case "expired-error":
				lookup.err = mcptoken.ErrExpired
			case "gone":
				lookup.token = nil
			case "token-error":
				lookup.err = errors.New("private-canary")
			case "stored-id":
				tok.ID = uuid.New()
			case "stored-run":
				tok.RunID = uuid.New()
			case "stored-scope":
				tok.Scopes = []string{"mcp:read"}
			case "revoked":
				tok.RevokedAt = &now
			case "expired":
				tok.ExpiresAt = now.Add(-time.Hour)
			case "zero-expiry":
				tok.ExpiresAt = time.Time{}
			case "missing-binding":
				tok.Binding = nil
			case "empty-attempt":
				b.StageAttempt = ""
			case "zero-stage":
				b.StageID = uuid.Nil
			case "missing-base":
				b.BaseSHA = ""
			case "invalid-base":
				b.BaseSHA = "x" + mintSHA[1:]
			case "uppercase-base":
				b.BaseSHA = strings.ToUpper(mintSHA)
			case "stage-error":
				stages.err = errors.New("private-canary")
			case "absent":
				stages.stages = nil
			case "terminal-run":
				row.State = run.StateSucceeded
			case "wrong-stage":
				b.StageID = uuid.New()
			case "later":
				later := *stage
				later.Sequence, later.ID = 2, uuid.New()
				stages.stages = append(stages.stages, &later)
				b.StageID = later.ID
			case "foreign-stage":
				stage.RunID = uuid.New()
			case "stale":
				b.StageAttempt = strings.TrimSuffix(b.StageAttempt, "Z") + "+00:00"
			case "plan":
				stage.Type = run.StageTypePlan
			case "review":
				stage.Type = run.StageTypeReview
			case "pending":
				stage.State = run.StageStatePending
			case "parked":
				stage.State = run.StageStateAwaitingScopeDecision
			case "completed":
				stage.State = run.StageStateSucceeded
			case "stamp-less":
				stage.DispatchedAt = nil
			case "zero-stamp":
				stage.DispatchedAt = &time.Time{}
				b.StageAttempt = "0001-01-01T00:00:00Z"
			default:
				t.Fatal("unknown preflight arm")
			}
			w := httptest.NewRecorder()
			got := s.planDefectBearerPreflight(w, req, row, id)
			if body.Len() != len("unread") || len(lookup.ids) != tc.lookups || (len(lookup.ids) == 1 && lookup.ids[0] != tokenID) || stages.reads != tc.stages {
				t.Errorf("remaining=%d lookups=%d stages=%d, want unread and %d/%d with authenticated ID", body.Len(), len(lookup.ids), stages.reads, tc.lookups, tc.stages)
			}
			if tc.code != "" {
				var env errorEnvelope
				if got != nil || w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Error.Code != tc.code {
					t.Fatalf("pins=%t status=%d code=%s, want no pins and %d %s", got != nil, w.Code, env.Error.Code, tc.status, tc.code)
				}
				if strings.Contains(w.Body.String(), "private-canary") || strings.Contains(w.Body.String(), bearer) {
					t.Error("unsafe refusal")
				}
				return
			}
			if got == nil || got.TokenID != tokenID || got.Subject != id.Subject || got.Bearer != bearer || got.Binding != b ||
				!got.DispatchedAt.Equal(*stage.DispatchedAt) || w.Body.Len() != 0 {
				t.Fatal("wrong authority pins")
			}
			b.BaseSHA = ""
			if got.Binding.BaseSHA != mintSHA {
				t.Fatal("returned mutable credential binding")
			}
		})
	}
}

// Count calls as well as committed rows. A downstream refusal must not
// masquerade as an ownership refusal.
type bootstrapKeys struct {
	signing.Repository
	issued, verified int
}

func (k *bootstrapKeys) Issue(ctx context.Context, id uuid.UUID, ttl time.Duration) (*signing.IssuedKey, error) {
	k.issued++
	return k.Repository.Issue(ctx, id, ttl)
}

func (k *bootstrapKeys) Verify(ctx context.Context, id uuid.UUID, message, signature []byte) error {
	k.verified++
	return k.Repository.Verify(ctx, id, message, signature)
}

type bootstrapTokens struct {
	mcptoken.Repository
	issued int
}

func (b *bootstrapTokens) Issue(ctx context.Context, p mcptoken.IssueParams) (*mcptoken.Token, error) {
	b.issued++
	return b.Repository.Issue(ctx, p)
}

func TestPlanDefectBootstrapOwnership(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)
	api := apitoken.NewPostgresRepository(pool)
	logs := audit.NewPostgresRepository(pool)
	makeAccount := func() (uuid.UUID, string) {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, "INSERT INTO accounts (id,account_key) VALUES ($1,$2)", id, id.String()); err != nil {
			t.Fatal(err)
		}
		tok, err := api.IssueForAccount(ctx, "github:"+uuid.NewString(), []string{"write:runs"}, id.String())
		if err != nil {
			t.Fatal("issue disposable account token")
		}
		return id, tok.PlainText
	}
	account, owner := makeAccount()
	_, foreign := makeAccount()
	for _, name := range []string{"owned", "untenanted"} {
		t.Run(name, func(t *testing.T) {
			keys := &bootstrapKeys{Repository: signing.NewPostgresRepository(pool)}
			tokens := &bootstrapTokens{Repository: mcptoken.NewPostgresRepository(pool)}
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: runs, SigningRepo: keys, MCPTokenRepo: tokens, APITokenRepo: api, AuditRepo: logs})
			row, err := runs.CreateRun(ctx, run.CreateRunParams{Repo: "sample/widget", WorkflowID: "build", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI})
			if err != nil {
				t.Fatal(err)
			}
			auth, accountID := "", ""
			if name == "owned" {
				auth, accountID = owner, account.String()
				if _, err = pool.Exec(ctx, "UPDATE runs SET account_id=$1 WHERE id=$2", account, row.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = runs.TransitionRun(ctx, row.ID, run.StateRunning); err != nil {
				t.Fatal(err)
			}
			stage, err := runs.CreateStage(ctx, run.CreateStageParams{RunID: row.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test"})
			if err != nil {
				t.Fatal(err)
			}
			for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
				stage, err = runs.TransitionStage(ctx, stage.ID, state, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			attempt := run.StageAttemptToken(stage.DispatchedAt)
			wire := mintWire(stage.ID, attempt, mintSHA)
			post := func(endpoint, bearer, body string, priv ed25519.PrivateKey) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+row.ID.String()+"/"+endpoint, strings.NewReader(body))
				if bearer != "" {
					r.Header.Set("Authorization", "Bearer "+bearer)
				}
				if priv != nil {
					r.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, signing.ComputeMessage([]byte(body)))))
				}
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, r)
				return w
			}
			issueKey := func() ed25519.PrivateKey {
				t.Helper()
				w := post("signing-key", auth, "{}", nil)
				var out signingKeyResponse
				if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
					t.Fatalf("issue key status=%d", w.Code)
				}
				key, err := base64.StdEncoding.DecodeString(out.PrivateKey)
				if err != nil || len(key) != ed25519.PrivateKeySize {
					t.Fatal("invalid disposable key")
				}
				return key
			}
			assertCounts := func(t *testing.T, wantKeys, wantTokens int) {
				t.Helper()
				var nk, nt int
				err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM signing_keys WHERE run_id=$1),
					(SELECT count(*) FROM mcp_tokens WHERE run_id=$1)`, row.ID).Scan(&nk, &nt)
				if err != nil {
					t.Fatal(err)
				}
				entries, err := logs.ListForRunByCategory(ctx, row.ID, CategoryMCPTokenIssued)
				if err != nil {
					t.Fatal(err)
				}
				if nk != wantKeys || nt != wantTokens || len(entries) != wantTokens || keys.issued != wantKeys || keys.verified != wantTokens || tokens.issued != wantTokens {
					t.Fatalf("keys=%d tokens=%d audits=%d calls=%d/%d/%d, want %d keys and %d mints", nk, nt, len(entries), keys.issued, keys.verified, tokens.issued, wantKeys, wantTokens)
				}
			}
			priv := issueKey()
			assertCounts(t, 1, 0)
			if name == "owned" {
				for who, bearer := range map[string]string{"anonymous": "", "foreign": foreign} {
					for _, tc := range []struct {
						name, path, body string
						key              ed25519.PrivateKey
					}{
						{"key", "signing-key", "{}", nil}, {"bound", "mcp-token", wire, priv}, {"empty", "mcp-token", "", priv},
					} {
						t.Run(who+"/"+tc.name, func(t *testing.T) {
							w := post(tc.path, bearer, tc.body, tc.key)
							assertCounts(t, 1, 0)
							if w.Code != 403 || errorCode(t, w) != "account_forbidden" {
								t.Fatalf("expected account_forbidden, got HTTP %d", w.Code)
							}
						})
					}
				}
			}
			checkMint := func(body string, wantCount int) {
				t.Helper()
				bound := body != ""
				w := post("mcp-token", auth, body, priv)
				var out mcpTokenResponse
				if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
					t.Fatalf("authorized mint status=%d", w.Code)
				}
				assertCounts(t, 2, wantCount)
				tok, err := tokens.GetByID(ctx, out.TokenID)
				if err != nil || tok.RunID != row.ID || (tok.Binding != nil) != bound || slices.Contains(tok.Scopes, "write:plan-defects") != bound {
					t.Fatal("wrong persisted reporting authority")
				}
				if bound && *tok.Binding != (mcptoken.Binding{StageID: stage.ID, StageAttempt: attempt, BaseSHA: mintSHA}) {
					t.Fatal("wrong persisted binding")
				}
				var got Identity
				probe := s.bearerAuth(api, tokens, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = IdentityFrom(r.Context()) }))
				r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				r.Header.Set("Authorization", "Bearer "+out.Token)
				probe.ServeHTTP(httptest.NewRecorder(), r)
				if got.TokenID != out.TokenID.String() || got.AccountID != accountID || got.Subject != "mcp:run:"+row.ID.String() || !slices.Equal(got.Scopes, tok.Scopes) {
					t.Fatal("issued bearer did not independently resolve its run and account")
				}
			}
			_ = issueKey()
			assertCounts(t, 2, 0)
			checkMint(wire, 1)
			checkMint("", 2)

			// A still-valid original key can even sign coordinates from
			// a later dispatch. It identifies a run, not a runner process.
			for _, state := range []run.StageState{run.StageStateAwaitingInput, run.StageStatePending, run.StageStateDispatched, run.StageStateRunning} {
				stage, err = runs.TransitionStage(ctx, stage.ID, state, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			fresh := run.StageAttemptToken(stage.DispatchedAt)
			if fresh == "" || fresh == attempt {
				t.Fatal("redispatch did not replace attempt")
			}
			attempt = fresh
			checkMint(mintWire(stage.ID, attempt, mintSHA), 3)
		})
	}
}

func TestHandleIssueMCPToken_BindingFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"no-signing", 503, "mcp_token_unconfigured"}, {"no-runs", 503, "mcp_token_unconfigured"}, {"no-tokens", 503, "mcp_token_unconfigured"},
		{"run-error", 500, "internal_error"}, {"bad-hex", 401, "signature_invalid"}, {"body-read", 400, "validation_failed"},
		{"expired", 401, "signing_key_expired"}, {"verify-error", 500, "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sf, mt, repo, row, st := scopeAmendmentTokenServer(t, run.StageTypeImplement)
			body := mintWire(st.ID, run.StageAttemptToken(st.DispatchedAt), mintSHA)
			priv, _ := sf.issue(t, row.ID)
			r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+row.ID.String()+"/mcp-token", strings.NewReader(body))
			r.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, signing.ComputeMessage([]byte(body)))))
			switch tc.name {
			case "no-signing":
				s.cfg.SigningRepo = nil
			case "no-runs":
				s.cfg.RunRepo = nil
			case "no-tokens":
				s.cfg.MCPTokenRepo = nil
			case "run-error":
				s.cfg.RunRepo = &getRunErrRepo{repo}
			case "bad-hex":
				r.Header.Set("X-Fishhawk-Signature", "private-canary")
			case "body-read":
				r.Body = io.NopCloser(errBodyReader{})
			case "expired":
				sf.verifyErr = signing.ErrExpired
			case "verify-error":
				sf.verifyErr = errors.New("private-canary")
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			checkMintRefusal(t, w, mt, s.cfg.AuditRepo.(*auditCapture), tc.status, tc.code, 0)
		})
	}
}

// Dropping a file from the sweep makes its markers invisible to the
// completeness check. Pin the registration as well as the wire behavior.
func TestPlanDefectMintWireManifest(t *testing.T) {
	m := wirecontract.SeedManifest()
	from := wirecontract.Endpoint{File: "runner/internal/upload/upload.go", Type: "mcpTokenBindingRequest"}
	to := wirecontract.Endpoint{File: "backend/internal/server/mcptoken.go", Type: "mcpTokenBindingRequest"}
	for _, ep := range []wirecontract.Endpoint{from, to} {
		if !slices.Contains(m.CoveredFiles, ep.File) {
			t.Errorf("binding sweep missing %s", ep.File)
		}
	}
	for _, pair := range m.Pairs {
		if pair.Emitter == from && pair.Consumer == to && pair.Mode == wirecontract.ModeExact {
			return
		}
	}
	t.Error("missing ModeExact pair for signed mcp-token binding")
}
