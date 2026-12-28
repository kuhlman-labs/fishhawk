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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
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
	// No issuing path may grant read:audit to a run-bound token: GET
	// /v0/audit closes run-less entries to a caller lacking it, and that is
	// what keeps them from a run's agent. Refusing here covers every path a
	// test issues through, the self-retry and plan-defect grants included.
	if slices.Contains(p.Scopes, scopeGateViewRead) {
		return nil, fmt.Errorf("run-bound token issued with %s: %v", scopeGateViewRead, p.Scopes)
	}
	if p.Binding != nil {
		pin := *p.Binding
		p.Binding = &pin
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
	mu        sync.Mutex
	appended  []audit.ChainAppendParams
	appendErr error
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
	return &audit.Entry{}, a.appendErr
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
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, newMCPTokenRequest(runID, priv, body))
	return rr
}

func newMCPTokenRequest(runID uuid.UUID, priv ed25519.PrivateKey, body []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/mcp-token",
		bytes.NewReader(body))
	if priv != nil {
		sig := ed25519.Sign(priv, signing.ComputeMessage(body))
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(sig))
	}
	return req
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

// TestHandleIssueMCPToken_NeverGrantsReadAudit: a run-bound token, as
// issued for each stage type, does not clear the read:audit tier (the other
// issuing paths are covered by the refusal in fakeMCPTokenRepo.Issue). GET
// /v0/audit relies on it: run-less entries are closed to a caller lacking
// read:audit, and that is what keeps them from a run's agent.
func TestHandleIssueMCPToken_NeverGrantsReadAudit(t *testing.T) {
	for _, typ := range []run.StageType{run.StageTypePlan, run.StageTypeReview, run.StageTypeImplement, run.StageTypeDeploy, run.StageTypeAcceptance} {
		t.Run(string(typ), func(t *testing.T) {
			s, sf, mt, _, runRow, _ := scopeAmendmentTokenServer(t, typ)
			id := Identity{Subject: "mcp:run:" + runRow.ID.String(), TokenID: "t", Scopes: issuedScopes(t, s, sf, mt, runRow)}
			if hasAuditReadScope(id) {
				t.Errorf("%s-stage token scopes %v clear read:audit", typ, id.Scopes)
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

// Each request gets its own script. Override the wrapper read independently
// of the handler read, which normally loads the actual fixture row.
type mcpAccountRuns struct {
	run.Repository
	firstRow, finalRow *run.Run
	nilFinal           bool
	stageErr           error
	firstErr, finalErr error
	reads              []uuid.UUID
	stageReads         int
}

func (r *mcpAccountRuns) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	r.reads = append(r.reads, id)
	if len(r.reads) == 1 {
		if r.firstRow != nil || r.firstErr != nil {
			return r.firstRow, r.firstErr
		}
	} else if r.finalErr != nil || r.nilFinal || r.finalRow != nil {
		return r.finalRow, r.finalErr
	}
	return r.Repository.GetRun(ctx, id)
}

func (r *mcpAccountRuns) ListStagesForRun(ctx context.Context, id uuid.UUID) ([]*run.Stage, error) {
	r.stageReads++
	rows, err := r.Repository.ListStagesForRun(ctx, id)
	if r.stageErr != nil {
		return rows, r.stageErr // partial data is never authoritative
	}
	return rows, err
}

type mcpAccountSigner struct {
	signing.Repository
	verifies int
}

func (s *mcpAccountSigner) Verify(ctx context.Context, id uuid.UUID, message, signature []byte) error {
	s.verifies++
	return s.Repository.Verify(ctx, id, message, signature)
}

func checkMCPRefusal(t *testing.T, got int, header http.Header, body []byte, status int, code string, secrets ...string) {
	t.Helper()
	if got != status {
		t.Errorf("status = %d, want %d %s", got, status, code)
	}
	var envelope errorEnvelope
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) != 1 || fields["error"] == nil ||
		json.Unmarshal(body, &envelope) != nil || envelope.Error.Code != code {
		t.Errorf("want one error envelope with code %s", code)
	}
	if status >= 500 && (envelope.Error.ErrorRef == "" || envelope.Error.ErrorRef != header.Get("X-Request-ID")) {
		t.Error("missing or mismatched error_ref")
	}
	for _, value := range append(secrets, `"token"`, `"token_id"`, `"run_id"`, `"expires_at"`, mcptoken.TokenPrefix) {
		if value != "" && bytes.Contains(body, []byte(value)) {
			t.Error("refusal exposed a token field, credential, account or internal cause")
			break
		}
	}
}

func checkMCPIssuedAudit(t *testing.T, payload []byte, resp mcpTokenResponse, scopes []string) {
	t.Helper()
	var event struct {
		TokenID uuid.UUID `json:"token_id"`
		RunID   uuid.UUID `json:"run_id"`
		Scopes  []string  `json:"scopes"`
	}
	if json.Unmarshal(payload, &event) != nil || event.TokenID != resp.TokenID || event.RunID != resp.RunID ||
		!slices.Equal(event.Scopes, scopes) || bytes.Contains(payload, []byte(resp.Token)) {
		t.Error("issuance audit disagrees with token or includes plaintext")
	}
}

// With a valid signature and writable store, dropping the handler check
// issues a token even after a failed wrapper read or a change of owner.
func TestHandleIssueMCPToken_ResolvedAccount(t *testing.T) {
	testMintOwnership(t, nil)
}

// TestPlanDefectIntegratedOwnership repeats the same independent wrapper and
// handler faults with real stores behind the counters, including a usable key.
func TestPlanDefectIntegratedOwnership(t *testing.T) {
	testMintOwnership(t, pgtest.NewPool(t))
}

func testMintOwnership(t *testing.T, pool *pgxpool.Pool) {
	ownerID, foreignID := authzAcctA, authzAcctB
	var owned, local *mintDatabase
	if pool != nil {
		ownerID, foreignID = seedPGAccount(t, pool).String(), seedPGAccount(t, pool).String()
		owned, local = newMintDatabase(t, pool, ownerID), newMintDatabase(t, pool, "")
	}
	lookupErr := errors.New("synthetic lookup fault")
	roleErr := errors.New("synthetic role fault")
	owner, foreign := bearerID(ownerID), bearerID(foreignID)
	for _, shape := range []string{"empty", "tuple"} {
		for _, tc := range []struct {
			name                                               string
			caller                                             Identity
			local, unsigned, wrongKey, csrf, nilFinal, wrongID bool
			firstErr, finalErr                                 error
			ownerChanged, wrapperDenied                        bool
			roles                                              fakeAccountRoles
			status                                             int
			code                                               string
		}{
			{name: "transient-foreign", caller: foreign, firstErr: lookupErr, status: 403, code: "account_forbidden"},
			{name: "transient-anonymous", firstErr: lookupErr, status: 403, code: "account_forbidden"},
			{name: "transient-unbound-bearer", caller: bearerID(""), firstErr: lookupErr, status: 403, code: "account_forbidden"},
			{name: "missing-foreign", caller: foreign, firstErr: run.ErrNotFound, status: 403, code: "account_forbidden"},
			{name: "owner-changed", caller: foreign, ownerChanged: true, status: 403, code: "account_forbidden"},
			{name: "stable-foreign", caller: foreign, wrapperDenied: true, status: 403, code: "account_forbidden"},
			{name: "unsigned-foreign", caller: foreign, unsigned: true, firstErr: lookupErr, status: 403, code: "account_forbidden"},
			{name: "cookie-unbound", caller: cookieID(""), local: true, firstErr: lookupErr, status: 403, code: "account_unresolved"},
			{name: "cookie-member", caller: cookieID(ownerID), roles: fakeAccountRoles{role: account.RoleMember}, firstErr: lookupErr, status: 403, code: "insufficient_role"},
			{name: "cookie-role-error", caller: cookieID(ownerID), roles: fakeAccountRoles{err: roleErr}, firstErr: lookupErr, status: 503, code: "service_unavailable"},
			{name: "final-missing", caller: owner, firstErr: lookupErr, finalErr: run.ErrNotFound, status: 404, code: "run_not_found"},
			{name: "final-error", caller: owner, firstErr: lookupErr, finalErr: lookupErr, status: 500, code: "internal_error"},
			{name: "final-nil", caller: owner, nilFinal: true, status: 500, code: "internal_error"},
			{name: "final-wrong-id", caller: owner, wrongID: true, status: 500, code: "internal_error"},
			{name: "csrf", caller: cookieID(ownerID), roles: fakeAccountRoles{role: account.RoleAdmin}, csrf: true, status: 403, code: "csrf_required"},
			{name: "owner", caller: owner, status: 201},
			{name: "admin", caller: cookieID(ownerID), roles: fakeAccountRoles{role: account.RoleAdmin}, status: 201},
			{name: "local", local: true, status: 201},
			{name: "anonymous", wrapperDenied: true, status: 403, code: "account_forbidden"},
			{name: "unbound-bearer", caller: bearerID(""), wrapperDenied: true, status: 403, code: "account_forbidden"},
			{name: "wrong-role", caller: cookieID(ownerID), roles: fakeAccountRoles{role: account.RoleMember}, wrapperDenied: true, status: 403, code: "insufficient_role"},
			{name: "transient-owner", caller: owner, firstErr: lookupErr, status: 201},
			{name: "cookie-admin", caller: cookieID(ownerID), roles: fakeAccountRoles{role: account.RoleAdmin}, firstErr: lookupErr, status: 201},
			{name: "transient-local", local: true, firstErr: lookupErr, status: 201},
			{name: "unsigned-owner", caller: owner, unsigned: true, firstErr: lookupErr, status: 401, code: "auth_required"},
			{name: "wrong-key-owner", caller: owner, wrongKey: true, firstErr: lookupErr, status: 401, code: "signature_invalid"},
		} {
			t.Run(shape+"/"+tc.name, func(t *testing.T) {
				db := owned
				if tc.local {
					db = local
				}
				runs := &mcpAccountRuns{firstErr: tc.firstErr, finalErr: tc.finalErr, nilFinal: tc.nilFinal}
				signer := &mcpAccountSigner{}
				var row *run.Run
				var stage *run.Stage
				var priv ed25519.PrivateKey
				var before mintCounts
				if db != nil {
					row, stage, priv = db.row, db.stage, db.key
					runs.Repository, signer.Repository = db.runs, db.keys
					before = db.counts(t)
				} else {
					base := newOrchestratorRepo()
					row = base.seedRun()
					if !tc.local {
						row.AccountID = ownerID
					}
					stage = base.seedStage(row.ID, 1, run.StageStateRunning)
					stage.Type = run.StageTypeImplement
					keys := newSigningFake()
					priv, _ = keys.issue(t, row.ID)
					runs.Repository, signer.Repository = base, keys
				}
				if tc.wrongID {
					wrong := *row
					wrong.ID = uuid.New()
					runs.finalRow = &wrong
				}
				if tc.ownerChanged {
					before := *row
					before.AccountID = foreignID
					runs.firstRow = &before
				}

				if tc.unsigned {
					priv = nil
				} else if tc.wrongKey {
					priv, _ = newSigningFake().issue(t, row.ID)
				}
				body, binding, scopes := mintRequestFor(stage, shape == "tuple")
				req := newMCPTokenRequest(row.ID, priv, body)
				api, sessions := stubToken(), newFakeAuthRepo()
				secrets := []string{ownerID, foreignID, lookupErr.Error(), roleErr.Error(), req.Header.Get("X-Fishhawk-Signature")}
				switch {
				case tc.caller.TokenID != "":
					api.tok.AccountID = tc.caller.AccountID
					req.Header.Set("Authorization", "Bearer "+api.tok.PlainText)
					secrets = append(secrets, api.tok.PlainText)
				case tc.caller.SessionID != "":
					var acct uuid.UUID
					if tc.caller.AccountID != "" {
						acct = uuid.MustParse(tc.caller.AccountID)
					}
					_, session, err := sessions.SignIn(t.Context(), "github", auth.GitHubProfile{ID: 42, Login: "op"}, acct)
					if err != nil {
						t.Fatal("fixture sign-in failed")
					}
					csrf, err := generateCSRFToken()
					if err != nil {
						t.Fatal("fixture CSRF generation failed")
					}
					req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session.PlainText})
					req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrf})
					if !tc.csrf {
						req.Header.Set(CSRFHeaderName, csrf)
					}
					secrets = append(secrets, session.PlainText, csrf)
				}
				tokens, events := newFakeMCPTokenRepo(), &auditCapture{}
				var tokenRepo mcptoken.Repository = tokens
				var auditRepo audit.Repository = events
				if db != nil {
					tokenRepo, auditRepo = db.tokens, db.events
				}
				issues, appends := &mintIssues{Repository: tokenRepo}, &mintAudits{Repository: auditRepo}
				s := New(Config{
					Logger: slog.New(slog.DiscardHandler), RunRepo: runs, SigningRepo: signer,
					MCPTokenRepo: issues, AuditRepo: appends, APITokenRepo: api, AuthRepo: sessions, AccountRoles: tc.roles,
				})
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)

				wantReads := []uuid.UUID{row.ID, row.ID}
				if tc.wrapperDenied {
					wantReads = wantReads[:1]
				}
				if tc.csrf {
					wantReads = nil
				}
				if !slices.Equal(runs.reads, wantReads) {
					t.Errorf("unexpected GetRun sequence (%d calls, want %d)", len(runs.reads), len(wantReads))
				}
				if tc.status != http.StatusCreated {
					checkMCPRefusal(t, rec.Code, rec.Header(), rec.Body.Bytes(), tc.status, tc.code, secrets...)
					wantVerify := 0
					if tc.wrongKey {
						wantVerify = 1
					}
					if db != nil && db.counts(t) != before {
						t.Error("denial changed persisted keys, tokens or issuance events")
					}
					if signer.verifies != wantVerify || runs.stageReads != 0 || issues.calls != 0 || appends.calls != 0 {
						t.Errorf("Verify=%d stage reads=%d Issue=%d audit=%d, want Verify=%d and no side effects",
							signer.verifies, runs.stageReads, issues.calls, appends.calls, wantVerify)
					}
					if len(tokens.issued) != 0 || len(tokens.tokens) != 0 || len(tokens.byPlain) != 0 || len(events.appended) != 0 {
						t.Error("denial left a token or audit in the fake stores")
					}
					return
				}
				var resp mcpTokenResponse
				if rec.Code != tc.status || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.RunID != row.ID || resp.Token == "" ||
					signer.verifies != 1 || runs.stageReads != 1 || issues.calls != 1 || appends.calls != 1 {
					t.Fatalf("expected one verified issuance and audit, status=%d", rec.Code)
				}
				if db != nil {
					db.checkIssued(t, s, before, resp, binding, scopes)
					return
				}
				if len(tokens.issued) != 1 || len(tokens.tokens) != 1 || len(events.appended) != 1 {
					t.Fatal("missing token or audit")
				}
				params, stored, event := tokens.issued[0], tokens.tokens[resp.TokenID], events.appended[0]
				if params.RunID != row.ID || params.TTL != mcptoken.DefaultTTL ||
					params.AccountID != row.AccountID || !slices.Equal(params.Scopes, scopes) ||
					!reflect.DeepEqual(params.Binding, binding) || stored == nil || !reflect.DeepEqual(stored.Binding, binding) ||
					stored.PlainText != resp.Token || !stored.ExpiresAt.Equal(resp.ExpiresAt) ||
					event.RunID != row.ID || event.Category != CategoryMCPTokenIssued {
					t.Error("unexpected grant, stored token or audit event")
				}
				checkMCPIssuedAudit(t, event.Payload, resp, params.Scopes)
			})
		}
	}
}

const mintBase = "0123456789abcdef0123456789abcdef01234567"

func mintWire(id uuid.UUID, attempt, base string) string {
	return fmt.Sprintf(`{"stage_id":%q,"stage_attempt":%q,"base_sha":%q}`, id.String(), attempt, base)
}

func mintRequestFor(st *run.Stage, bound bool) ([]byte, *mcptoken.Binding, []string) {
	scopes := []string{"mcp:read", "write:scope-amendments"}
	if !bound {
		return nil, nil, scopes
	}
	b := &mcptoken.Binding{StageID: st.ID, StageAttempt: run.StageAttemptToken(st.DispatchedAt), BaseSHA: mintBase}
	return []byte(mintWire(b.StageID, b.StageAttempt, b.BaseSHA)), b, append(scopes, "write:plan-defects")
}

type mintIssues struct {
	mcptoken.Repository
	calls int
}

func (m *mintIssues) Issue(ctx context.Context, p mcptoken.IssueParams) (*mcptoken.Token, error) {
	m.calls++
	return m.Repository.Issue(ctx, p)
}

type mintAudits struct {
	audit.Repository
	calls int
}

func (m *mintAudits) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	m.calls++
	return m.Repository.AppendChained(ctx, p)
}

type mintDatabase struct {
	pool   *pgxpool.Pool
	runs   run.Repository
	tokens mcptoken.Repository
	events audit.Repository
	keys   signing.Repository
	api    apitoken.Repository
	row    *run.Run
	stage  *run.Stage
	key    ed25519.PrivateKey
	owner  string
	server *Server
}

type mintCounts struct{ keys, tokens, events int }

func (d *mintDatabase) counts(t *testing.T) mintCounts {
	t.Helper()
	var c mintCounts
	err := d.pool.QueryRow(t.Context(), `SELECT
        (SELECT count(*) FROM signing_keys WHERE run_id=$1),
        (SELECT count(*) FROM mcp_tokens WHERE run_id=$1)`, d.row.ID).Scan(&c.keys, &c.tokens)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := d.events.ListForRunByCategory(t.Context(), d.row.ID, CategoryMCPTokenIssued)
	if err != nil {
		t.Fatal(err)
	}
	c.events = len(entries)
	return c
}

func newMintDatabase(t *testing.T, pool *pgxpool.Pool, owner string) *mintDatabase {
	t.Helper()
	ctx := t.Context()
	d := &mintDatabase{pool: pool, runs: run.NewPostgresRepository(pool), tokens: mcptoken.NewPostgresRepository(pool),
		events: audit.NewPostgresRepository(pool), keys: signing.NewPostgresRepository(pool), api: apitoken.NewPostgresRepository(pool)}
	row, err := d.runs.CreateRun(ctx, run.CreateRunParams{Repo: "sample/widget", WorkflowID: "build", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI, RunnerKind: run.RunnerKindLocal})
	if err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		if _, err = pool.Exec(ctx, "UPDATE runs SET account_id=$1 WHERE id=$2", owner, row.ID); err != nil {
			t.Fatal(err)
		}
		d.owner = d.operator(t, owner)
	}
	d.row, err = d.runs.TransitionRun(ctx, row.ID, run.StateRunning)
	if err != nil || d.row.AccountID != owner {
		t.Fatal("start run with exact owner")
	}
	d.stage, err = d.runs.CreateStage(ctx, run.CreateStageParams{RunID: row.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		d.stage, err = d.runs.TransitionStage(ctx, d.stage.ID, state, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	d.server = New(Config{Logger: slog.New(slog.DiscardHandler), RunRepo: d.runs, SigningRepo: d.keys, APITokenRepo: d.api, MCPTokenRepo: d.tokens, AuditRepo: d.events})
	w := d.postKey(t, d.owner)
	var issued signingKeyResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &issued) != nil || issued.RunID != row.ID {
		t.Fatalf("signing-key status=%d", w.Code)
	}
	d.key, err = base64.StdEncoding.DecodeString(issued.PrivateKey)
	if err != nil || len(d.key) != ed25519.PrivateKeySize || d.counts(t) != (mintCounts{keys: 1}) {
		t.Fatal("signing-key bootstrap failed")
	}
	d.checkKeyAudit(t, issued)
	return d
}

// checkKeyAudit checks that the signing_key_issued row names the caller that
// asked: the account's operator, or nobody.
func (d *mintDatabase) checkKeyAudit(t *testing.T, issued signingKeyResponse) {
	t.Helper()
	kind, subject := identity.CredentialUnknown, "anonymous"
	if d.owner != "" {
		tok, err := d.api.Authenticate(t.Context(), d.owner)
		if err != nil {
			t.Fatal("authenticate the operator")
		}
		kind, subject = identity.CredentialStatic, tok.Subject
	}
	rows, err := d.events.ListForRunByCategory(t.Context(), d.row.ID, CategorySigningKeyIssued)
	if err != nil || len(rows) != 1 {
		t.Fatalf("signing-key audit rows = %d, err = %v, want 1", len(rows), err)
	}
	var row map[string]any
	if err := json.Unmarshal(rows[0].Payload, &row); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{
		"auth_method": "local_unverified", "caller_kind": kind, "caller_subject": subject,
		"remote_addr": devLoopbackPeer, "public_key_sha256": publicKeyFingerprint(t, issued.PublicKey),
	} {
		if row[field] != want {
			t.Errorf("signing-key audit %s = %v, want %q", field, row[field], want)
		}
	}
}

func (d *mintDatabase) operator(t *testing.T, acct string) string {
	t.Helper()
	tok, err := d.api.IssueForAccount(t.Context(), "github:"+uuid.NewString(), []string{"write:runs"}, acct)
	if err != nil {
		t.Fatal("issue account bearer")
	}
	return tok.PlainText
}

func (d *mintDatabase) postKey(t *testing.T, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v0/runs/"+d.row.ID.String()+"/signing-key", strings.NewReader("{}"))
	r.RemoteAddr, r.Host = devLoopbackPeer, "localhost:8080"
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	d.server.Handler().ServeHTTP(w, r)
	return w
}

func (d *mintDatabase) checkIssued(t *testing.T, s *Server, before mintCounts, out mcpTokenResponse, binding *mcptoken.Binding, scopes []string) {
	t.Helper()
	before.tokens++
	before.events++
	if got := d.counts(t); got != before {
		t.Fatalf("committed counts=%v want %v", got, before)
	}
	stored, err := d.tokens.GetByID(t.Context(), out.TokenID)
	if err != nil || stored.ID != out.TokenID || stored.RunID != d.row.ID || !stored.ExpiresAt.Equal(out.ExpiresAt) ||
		stored.PlainText != "" || !slices.Equal(stored.Scopes, scopes) || !reflect.DeepEqual(stored.Binding, binding) {
		t.Fatal("persisted grant, expiry or binding mismatch")
	}
	authed, err := d.tokens.Authenticate(t.Context(), out.Token)
	if err != nil || !reflect.DeepEqual(authed, stored) {
		t.Fatal("authenticated grant does not match persisted token")
	}
	var id Identity
	probe := s.bearerAuth(d.api, d.tokens, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { id = IdentityFrom(r.Context()) }))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+out.Token)
	probe.ServeHTTP(httptest.NewRecorder(), req)
	if id.TokenID != out.TokenID.String() || id.Subject != "mcp:run:"+d.row.ID.String() || id.AccountID != d.row.AccountID || !slices.Equal(id.Scopes, scopes) {
		t.Fatal("wrong authenticated identity or scopes")
	}
	entries, err := d.events.ListForRunByCategory(t.Context(), d.row.ID, CategoryMCPTokenIssued)
	if err != nil || len(entries) != before.events {
		t.Fatal("read back issuance audit")
	}
	last := entries[len(entries)-1]
	var owner *uuid.UUID
	if d.row.AccountID != "" {
		o := uuid.MustParse(d.row.AccountID)
		owner = &o
	}
	if !reflect.DeepEqual(last.AccountID, owner) || last.RunID == nil || *last.RunID != d.row.ID {
		t.Error("wrong issuance audit owner or run")
	}
	checkMCPIssuedAudit(t, last.Payload, out, scopes)
}

func TestPlanDefectBootstrapOwnership(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range []string{"owned", "untenanted"} {
		t.Run(name, func(t *testing.T) {
			owner := ""
			if name == "owned" {
				owner = seedPGAccount(t, pool).String()
			}
			d := newMintDatabase(t, pool, owner)
			if owner != "" {
				for who, bearer := range map[string]string{"anonymous": "", "foreign": d.operator(t, seedPGAccount(t, pool).String())} {
					t.Run(who+"/key", func(t *testing.T) {
						before := d.counts(t)
						w := d.postKey(t, bearer)
						checkMCPRefusal(t, w.Code, w.Header(), w.Body.Bytes(), 403, "account_forbidden", bearer, owner, "private_key")
						if d.counts(t) != before {
							t.Error("denial persisted a key or token")
						}
					})
					for _, shape := range []string{"empty", "bound"} {
						t.Run(who+"/"+shape, func(t *testing.T) {
							before := d.counts(t)
							body, _, _ := mintRequestFor(d.stage, shape == "bound")
							sig := hex.EncodeToString(ed25519.Sign(d.key, signing.ComputeMessage(body)))
							res, data := postSignedMCPToken(t, d.server.Handler(), d.row.ID, body, sig, bearer)
							checkMCPRefusal(t, res.StatusCode, res.Header, data, 403, "account_forbidden", sig, bearer, owner)
							if d.counts(t) != before {
								t.Error("denial changed persisted counts")
							}
						})
					}
				}
			}
			// A second key does not invalidate the original run key. It
			// proves possession, not which process prepared a checkout.
			if d.postKey(t, d.owner).Code != 201 || d.counts(t) != (mintCounts{keys: 2}) {
				t.Fatal("expected a second signing key and no mint")
			}
			mint := func(t *testing.T, bound bool) {
				t.Helper()
				before := d.counts(t)
				body, binding, scopes := mintRequestFor(d.stage, bound)
				sig := hex.EncodeToString(ed25519.Sign(d.key, signing.ComputeMessage(body)))
				res, data := postSignedMCPToken(t, d.server.Handler(), d.row.ID, body, sig, d.owner)
				var out mcpTokenResponse
				if res.StatusCode != 201 || json.Unmarshal(data, &out) != nil || out.RunID != d.row.ID {
					t.Fatalf("mint status=%d", res.StatusCode)
				}
				d.checkIssued(t, d.server, before, out, binding, scopes)
			}
			t.Run("empty", func(t *testing.T) { mint(t, false) })
			t.Run("bound", func(t *testing.T) { mint(t, true) })
			t.Run("redispatch", func(t *testing.T) {
				stale, _, _ := mintRequestFor(d.stage, true)
				for _, state := range []run.StageState{run.StageStateAwaitingInput, run.StageStatePending, run.StageStateDispatched, run.StageStateRunning} {
					stage, err := d.runs.TransitionStage(t.Context(), d.stage.ID, state, nil)
					if err != nil {
						t.Fatal(err)
					}
					d.stage = stage
				}
				before := d.counts(t)
				sig := hex.EncodeToString(ed25519.Sign(d.key, signing.ComputeMessage(stale)))
				res, data := postSignedMCPToken(t, d.server.Handler(), d.row.ID, stale, sig, d.owner)
				checkMCPRefusal(t, res.StatusCode, res.Header, data, 409, "plan_defect_attempt_mismatch", sig, d.owner)
				if d.counts(t) != before {
					t.Fatal("old attempt issued after redispatch")
				}
				mint(t, true)
			})
		})
	}
}

func TestPlanDefectMintWireManifest(t *testing.T) {
	m := wirecontract.SeedManifest()
	root, err := wirecontract.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	const typ = "mcpTokenBindingRequest"
	want := wirecontract.Pair{Name: "mcp_token_binding", Anchor: "#6241", Mode: wirecontract.ModeExact,
		Emitter:  wirecontract.Endpoint{File: "runner/internal/upload/upload.go", Type: typ},
		Consumer: wirecontract.Endpoint{File: "backend/internal/server/mcptoken.go", Type: typ}}
	if !slices.ContainsFunc(m.Pairs, func(p wirecontract.Pair) bool { return reflect.DeepEqual(p, want) }) {
		t.Fatal("missing exact mcp_token_binding pair")
	}
	// With no pair registered, each marker must trigger the real sweep.
	missing := wirecontract.Check(root, wirecontract.Manifest{CoveredFiles: []string{want.Consumer.File, want.Emitter.File}})
	for _, ep := range []wirecontract.Endpoint{want.Emitter, want.Consumer} {
		if !slices.ContainsFunc(missing, func(err error) bool { return strings.Contains(err.Error(), ep.File+"."+ep.Type) }) {
			t.Errorf("missing CROSS-MODULE WIRE CONTRACT marker for %s", ep.File)
		}
		if !slices.Contains(m.CoveredFiles, ep.File) {
			t.Errorf("unscanned mint wire %s", ep.File)
		}
		fields, err := wirecontract.ExtractStruct(filepath.Join(root, ep.File), ep.Type)
		if err != nil || len(fields) != 3 {
			t.Fatalf("wrong mint wire in %s", ep.File)
		}
		for _, key := range []string{"stage_id", "stage_attempt", "base_sha"} {
			if !slices.ContainsFunc(fields, func(f wirecontract.Field) bool { return f.JSONName == key && len(f.Options) == 0 }) {
				t.Errorf("missing exact %s in %s", key, ep.File)
			}
		}
	}
}

// mintFixture keeps the normal mux and a working issuer behind every refusal.
type mintFixture struct {
	s       *Server
	runs    *mcpAccountRuns
	repo    *orchestratorRepo
	row     *run.Run
	st      *run.Stage
	keys    *signingFake
	signer  *mcpAccountSigner
	key     ed25519.PrivateKey
	tokens  *fakeMCPTokenRepo
	events  *auditCapture
	logs    bytes.Buffer
	wire    string
	binding *mcptoken.Binding
	scopes  []string
}

func setupMint(t *testing.T) *mintFixture {
	t.Helper()
	var f mintFixture
	f.s, f.keys, f.tokens, f.repo, f.row, f.st = scopeAmendmentTokenServer(t, run.StageTypeImplement)
	f.key, _ = f.keys.issue(t, f.row.ID)
	f.runs = &mcpAccountRuns{Repository: f.repo}
	f.signer = &mcpAccountSigner{Repository: f.keys}
	f.events = f.s.cfg.AuditRepo.(*auditCapture)
	f.s.cfg.RunRepo, f.s.cfg.SigningRepo = f.runs, f.signer
	f.s.cfg.Logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	body, b, scopes := mintRequestFor(f.st, true)
	f.wire, f.binding, f.scopes = string(body), b, scopes
	return &f
}

func (f *mintFixture) request() *http.Request {
	return newMCPTokenRequest(f.row.ID, f.key, []byte(f.wire))
}

func (f *mintFixture) refuse(t *testing.T, r *http.Request, status int, code string, verify, reads, issues int) {
	t.Helper()
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, r)
	var result errorEnvelope
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Error.Code != code {
		t.Errorf("status=%d code=%s want %d %s", w.Code, result.Error.Code, status, code)
	}
	if status >= 500 && (result.Error.ErrorRef == "" || result.Error.ErrorRef != w.Header().Get("X-Request-ID") || !strings.Contains(f.logs.String(), result.Error.ErrorRef)) {
		t.Error("missing error_ref")
	}
	for _, bad := range []string{"mint-canary", "invalid byte", mintBase, mcptoken.TokenPrefix, `"token"`, r.Header.Get("X-Fishhawk-Signature")} {
		if bad != "" && strings.Contains(w.Body.String(), bad) {
			t.Error("mint refusal leaked private data")
		}
	}
	if f.signer.verifies != verify || f.runs.stageReads != reads || f.tokens.issueCalls != issues ||
		len(f.tokens.tokens) != 0 || len(f.events.appended) != 0 {
		t.Errorf("Verify/stages/Issue=%d/%d/%d want %d/%d/%d, stored=%d audit=%d", f.signer.verifies, f.runs.stageReads, f.tokens.issueCalls, verify, reads, issues, len(f.tokens.tokens), len(f.events.appended))
	}
}

func (f *mintFixture) success(t *testing.T) {
	t.Helper()
	w := signedMCPTokenRequest(t, f.s, f.row.ID, f.key, []byte(f.wire))
	var out mcpTokenResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.RunID != f.row.ID || out.TokenID == uuid.Nil || out.Token == "" ||
		f.signer.verifies != 1 || f.runs.stageReads != 1 || f.tokens.issueCalls != 1 || len(f.tokens.issued) != 1 || len(f.events.appended) != 1 {
		t.Fatalf("want one verified mint and audit, status=%d Verify/stages/Issue/audit=%d/%d/%d/%d", w.Code, f.signer.verifies, f.runs.stageReads, f.tokens.issueCalls, len(f.events.appended))
	}
	tok, err := f.tokens.Authenticate(t.Context(), out.Token)
	params := f.tokens.issued[0]
	if err != nil || tok.ID != out.TokenID || tok.RunID != out.RunID || !tok.ExpiresAt.Equal(out.ExpiresAt) ||
		params.TTL != mcptoken.DefaultTTL || !slices.Equal(tok.Scopes, f.scopes) || !reflect.DeepEqual(tok.Binding, f.binding) ||
		!reflect.DeepEqual(params.Binding, f.binding) || (tok.Binding != nil && params.Binding == tok.Binding) {
		t.Fatalf("incorrect token, TTL, binding or grant, got scopes %v want %v", params.Scopes, f.scopes)
	}
	event := f.events.appended[0]
	if event.RunID != out.RunID || event.Category != CategoryMCPTokenIssued || strings.Contains(f.logs.String(), out.Token) {
		t.Error("incorrect issuance event or plaintext log")
	}
	checkMCPIssuedAudit(t, event.Payload, out, f.scopes)
}

const mintWorkflow = `
version: "0.3"
workflows:
  w:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
          agent_self_retry: %t
        produces:
          - artifact: pull_request
`

func TestHandleIssueMCPToken_PlanDefectGrant(t *testing.T) {
	for _, name := range []string{"running", "dispatched", "retry-on", "retry-off", "spec-unreadable", "uppercase", "order", "4096", "first", "pending-before-active", "legacy-list-error"} {
		t.Run(name, func(t *testing.T) {
			f := setupMint(t)
			switch name {
			case "dispatched":
				f.st.State = run.StageStateDispatched
			case "retry-on", "retry-off":
				f.row.WorkflowSpec = []byte(fmt.Sprintf(mintWorkflow, name == "retry-on"))
				if name == "retry-on" {
					f.scopes = slices.Insert(f.scopes, 1, "write:retries")
				}
			case "spec-unreadable":
				f.row.WorkflowSpec = []byte("invalid: [")
			case "uppercase":
				f.wire = strings.Replace(f.wire, mintBase, strings.ToUpper(mintBase), 1)
			case "order":
				f.wire = fmt.Sprintf(` { "base_sha":%q, "stage_attempt":%q, "stage_\u0069d":%q } `, mintBase, f.binding.StageAttempt, f.st.ID)
			case "4096":
				f.wire += strings.Repeat(" ", 4096-len(f.wire))
			case "first":
				f.repo.seedStage(f.row.ID, 2, run.StageStateRunning).Type = run.StageTypeImplement
			case "pending-before-active":
				f.st.State = run.StageStatePending
				f.st.Type = run.StageTypePlan
				second := f.repo.seedStage(f.row.ID, 2, run.StageStateDispatched)
				second.Type = run.StageTypeImplement
				b, pin, scopes := mintRequestFor(second, true)
				f.wire, f.binding, f.scopes = string(b), pin, scopes
			case "legacy-list-error":
				f.row.WorkflowSpec = []byte(fmt.Sprintf(mintWorkflow, true))
				f.runs.stageErr = errors.New("mint-canary")
				f.wire, f.binding, f.scopes = "", nil, []string{"mcp:read"}
			}
			f.success(t)
		})
	}
	for _, name := range []string{"plan", "review", "deploy", "acceptance", "unknown", "pending", "parked", "host-wait", "terminal", "terminal-run", "absent", "stamp-less", "zero-stamp", "foreign-stage", "wrong-id", "wrong-attempt", "equivalent-instant", "prior", "later"} {
		t.Run(name, func(t *testing.T) {
			f := setupMint(t)
			switch name {
			case "pending":
				f.st.State = run.StageStatePending
			case "parked":
				f.st.State = run.StageStateAwaitingScopeDecision
			case "host-wait":
				f.st.State = run.StageStateAwaitingHostDispatch
			case "terminal":
				f.st.State = run.StageStateSucceeded
			case "terminal-run":
				f.row.State = run.StateSucceeded
			case "absent":
				f.repo.stagesByRunID[f.row.ID] = nil
			case "stamp-less":
				f.st.DispatchedAt = nil
			case "zero-stamp":
				f.st.DispatchedAt = &time.Time{}
				f.wire = mintWire(f.st.ID, "0001-01-01T00:00:00Z", mintBase)
			case "foreign-stage":
				f.st.RunID = uuid.New()
			case "wrong-id":
				f.wire = mintWire(uuid.New(), f.binding.StageAttempt, mintBase)
			case "wrong-attempt":
				f.wire = mintWire(f.st.ID, f.binding.StageAttempt+" ", mintBase)
			case "equivalent-instant":
				f.wire = mintWire(f.st.ID, strings.TrimSuffix(f.binding.StageAttempt, "Z")+"+00:00", mintBase)
			case "prior":
				later := f.st.DispatchedAt.Add(time.Second)
				f.st.DispatchedAt = &later
			case "later":
				next := f.repo.seedStage(f.row.ID, 2, run.StageStateRunning)
				next.Type = run.StageTypeImplement
				f.wire = mintWire(next.ID, run.StageAttemptToken(next.DispatchedAt), mintBase)
			default:
				f.st.Type = run.StageType(name)
				ordinary := setupMint(t)
				ordinary.st.Type = f.st.Type
				ordinary.wire, ordinary.binding, ordinary.scopes = "", nil, []string{"mcp:read"}
				if name == "plan" || name == "review" {
					ordinary.scopes = append(ordinary.scopes, "write:messages")
				}
				ordinary.success(t)
			}
			f.refuse(t, f.request(), 409, "plan_defect_attempt_mismatch", 1, 1, 0)
		})
	}
}

func TestPlanDefectMintMixedVersions(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "object": "{}", "legacy": `{"nested":{"stage_id":null},"old":1}`} {
		t.Run(name, func(t *testing.T) {
			f := setupMint(t)
			f.wire, f.binding, f.scopes = body, nil, f.scopes[:2]
			f.success(t)
		})
	}
}

func TestHandleIssueMCPToken_BindingFailures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		status                  int
		code                    string
		verifies, reads, issues int
	}{
		{"no-signing", 503, "mcp_token_unconfigured", 0, 0, 0},
		{"no-runs", 503, "mcp_token_unconfigured", 0, 0, 0},
		{"no-tokens", 503, "mcp_token_unconfigured", 0, 0, 0},
		{"unsigned", 401, "auth_required", 0, 0, 0},
		{"bad-hex", 401, "signature_invalid", 0, 0, 0},
		{"wrong-key", 401, "signature_invalid", 1, 0, 0},
		{"tamper", 401, "signature_invalid", 1, 0, 0},
		{"tamper-sha", 401, "signature_invalid", 1, 0, 0},
		{"signature-first", 401, "signature_invalid", 1, 0, 0},
		{"missing-key", 404, "signing_key_not_found", 1, 0, 0},
		{"expired", 401, "signing_key_expired", 1, 0, 0},
		{"verification-error", 500, "internal_error", 1, 0, 0},
		{"read", 400, "validation_failed", 0, 0, 0},
		{"oversize", 413, "body_too_large", 0, 0, 0},
		{"snapshot", 503, "plan_defect_binding_unavailable", 1, 1, 0},
		{"issue", 500, "internal_error", 1, 1, 1},
		{"race", 409, "plan_defect_attempt_mismatch", 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMint(t)
			r := f.request()
			fault := errors.New("mint-canary")
			switch tc.name {
			case "no-signing":
				f.s.cfg.SigningRepo = nil
			case "no-runs":
				f.s.cfg.RunRepo = nil
			case "no-tokens":
				f.s.cfg.MCPTokenRepo = nil
			case "unsigned":
				r.Header.Del("X-Fishhawk-Signature")
			case "bad-hex":
				r.Header.Set("X-Fishhawk-Signature", "XX")
			case "wrong-key":
				_, _ = f.keys.issue(t, f.row.ID)
			case "tamper":
				r.Body = io.NopCloser(strings.NewReader(f.wire + " "))
			case "tamper-sha":
				r.Body = io.NopCloser(strings.NewReader(strings.Replace(f.wire, mintBase, "e"+mintBase[1:], 1)))
			case "signature-first":
				r.Body = io.NopCloser(strings.NewReader("{"))
			case "missing-key":
				delete(f.keys.keys, f.row.ID)
			case "expired":
				f.keys.verifyErr = signing.ErrExpired
			case "verification-error":
				f.keys.verifyErr = fault
			case "read":
				r.Body = io.NopCloser(io.MultiReader(strings.NewReader(f.wire), iotest.ErrReader(fault)))
			case "oversize":
				f.wire += strings.Repeat(" ", 4097-len(f.wire))
				r = f.request()
				r.ContentLength = -1
			case "snapshot":
				f.runs.stageErr = fault
			case "issue":
				f.tokens.issueErr = fault
			case "race":
				f.tokens.issueErr = fmt.Errorf("redispatch: %w", mcptoken.ErrAttemptMismatch)
			}
			f.refuse(t, r, tc.status, tc.code, tc.verifies, tc.reads, tc.issues)
			if (tc.name == "verification-error" || tc.name == "issue") && !strings.Contains(f.logs.String(), fault.Error()) {
				t.Error("operator cause lost")
			}
		})
	}
	t.Run("shape", testMintShapes)
	t.Run("audit-failure", func(t *testing.T) {
		db := newMintDatabase(t, pgtest.NewPool(t), "")
		issues := &mintIssues{Repository: db.tokens}
		events := &auditCapture{appendErr: errors.New("mint-canary")}
		var logs bytes.Buffer
		s := New(Config{Logger: slog.New(slog.NewTextHandler(&logs, nil)), RunRepo: db.runs,
			SigningRepo: db.keys, MCPTokenRepo: issues, AuditRepo: events})
		body, binding, scopes := mintRequestFor(db.stage, true)
		w := signedMCPTokenRequest(t, s, db.row.ID, db.key, body)
		var out mcpTokenResponse
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || issues.calls != 1 ||
			len(events.appended) != 1 || db.counts(t) != (mintCounts{keys: 1, tokens: 1}) {
			t.Fatalf("audit failure changed issuance, status=%d Issue=%d audit=%d", w.Code, issues.calls, len(events.appended))
		}
		tok, err := db.tokens.Authenticate(t.Context(), out.Token)
		if err != nil || tok.ID != out.TokenID || !reflect.DeepEqual(tok.Binding, binding) || !slices.Equal(tok.Scopes, scopes) {
			t.Fatal("committed bearer unusable after audit failure")
		}
		checkMCPIssuedAudit(t, events.appended[0].Payload, out, scopes)
		if strings.Contains(logs.String(), "mint-canary") || strings.Contains(logs.String(), out.Token) ||
			!strings.Contains(logs.String(), "mcp_token_issued audit append failed") || !strings.Contains(logs.String(), tok.ID.String()) {
			t.Fatal("missing safe audit warning")
		}
	})
}

func testMintShapes(t *testing.T) {
	// Build each invalid request around that fixture's otherwise usable dispatch.
	shapes := map[string]func(*mintFixture) string{
		"array":        func(*mintFixture) string { return "[]" },
		"null":         func(*mintFixture) string { return "null" },
		"whitespace":   func(*mintFixture) string { return " " },
		"malformed":    func(*mintFixture) string { return "{" },
		"bad-legacy":   func(*mintFixture) string { return `{"old":}` },
		"bad-key":      func(f *mintFixture) string { return strings.TrimSuffix(f.wire, "}") + `,3:4}` },
		"wrong-close":  func(f *mintFixture) string { return strings.TrimSuffix(f.wire, "}") + "]" },
		"unterminated": func(f *mintFixture) string { return strings.TrimSuffix(f.wire, "}") },
		"trailing":     func(f *mintFixture) string { return f.wire + "{}" },
		"junk":         func(f *mintFixture) string { return f.wire + "!" },
		"unknown":      func(f *mintFixture) string { return strings.TrimSuffix(f.wire, "}") + `,"mint-canary":1}` },
		"case":         func(f *mintFixture) string { return strings.TrimSuffix(f.wire, "}") + `,"BASE_SHA":1}` },
		"escaped-repeat": func(f *mintFixture) string {
			return strings.TrimSuffix(f.wire, "}") + `,"base_\u0073ha":"` + mintBase + `"}`
		},
		"compact": func(f *mintFixture) string {
			return strings.Replace(f.wire, f.st.ID.String(), strings.ReplaceAll(f.st.ID.String(), "-", ""), 1)
		},
		"bad-uuid": func(f *mintFixture) string {
			return strings.Replace(f.wire, f.st.ID.String(), "g"+f.st.ID.String()[1:], 1)
		},
		"zero-uuid": func(f *mintFixture) string { return mintWire(uuid.Nil, f.binding.StageAttempt, mintBase) },
		"blank":     func(f *mintFixture) string { return mintWire(f.st.ID, " \t\u2003", mintBase) },
		"non-hex":   func(f *mintFixture) string { return strings.Replace(f.wire, mintBase, "g"+mintBase[1:], 1) },
		"short":     func(f *mintFixture) string { return strings.Replace(f.wire, mintBase, mintBase[1:], 1) },
		"long":      func(f *mintFixture) string { return strings.Replace(f.wire, mintBase, mintBase+"a", 1) },
	}
	for i, key := range []string{"stage_id", "stage_attempt", "base_sha"} {
		for _, variant := range []string{"only", "missing", "duplicate", "null", "number", "empty"} {
			shapes[variant+"-"+key] = func(f *mintFixture) string {
				fields := strings.Split(strings.Trim(f.wire, "{}"), ",")
				switch variant {
				case "only":
					fields = fields[i : i+1]
				case "missing":
					fields = slices.Delete(fields, i, i+1)
				case "duplicate":
					fields = append(fields, fields[i])
				default:
					raw := map[string]string{"null": "null", "number": "17", "empty": `""`}[variant]
					fields[i] = fmt.Sprintf("%q:%s", key, raw)
				}
				return "{" + strings.Join(fields, ",") + "}"
			}
		}
	}
	for name, makeBody := range shapes {
		t.Run(name, func(t *testing.T) {
			f := setupMint(t)
			f.wire = makeBody(f)
			f.refuse(t, f.request(), 400, "validation_failed", 1, 0, 0)
		})
	}
}

func TestFakeMCPTokenBinding(t *testing.T) {
	repo := newFakeMCPTokenRepo()
	b := mcptoken.Binding{StageID: uuid.New(), StageAttempt: "original", BaseSHA: mintBase}
	tok, err := repo.Issue(t.Context(), mcptoken.IssueParams{RunID: uuid.New(), Binding: &b, Scopes: []string{"write:plan-defects"}})
	b.StageAttempt = "changed"
	if err != nil || tok.Binding == nil || tok.Binding.StageAttempt != "original" || repo.issued[0].Binding.StageAttempt != "original" {
		t.Error("fake retained caller binding")
	}
}
