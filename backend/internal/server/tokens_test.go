package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// fakeTokenRepo is the in-memory apitoken.Repository used by the
// handler tests. Issue / Authenticate / Revoke / List all behave
// like the Postgres impl; tests drive errors via the *Err fields.
type fakeTokenRepo struct {
	mu     sync.Mutex
	rows   map[uuid.UUID]*apitoken.Token
	byHash map[string]*apitoken.Token

	issueErr        error
	authenticateErr error
	listErr         error
	revokeErr       error
}

func newFakeTokenRepo() *fakeTokenRepo {
	return &fakeTokenRepo{
		rows:   map[uuid.UUID]*apitoken.Token{},
		byHash: map[string]*apitoken.Token{},
	}
}

func (f *fakeTokenRepo) Issue(_ context.Context, subject string, scopes []string) (*apitoken.Token, error) {
	if f.issueErr != nil {
		return nil, f.issueErr
	}
	if subject == "" {
		return nil, errors.New("subject required")
	}
	id := uuid.New()
	plain := apitoken.TokenPrefix + id.String()
	hash, _ := apitoken.HashPlaintext(plain)
	tok := &apitoken.Token{
		ID:        id,
		Subject:   subject,
		Scopes:    append([]string(nil), scopes...),
		CreatedAt: time.Now().UTC(),
		PlainText: plain,
	}
	stored := *tok
	stored.PlainText = ""
	f.mu.Lock()
	f.rows[id] = &stored
	f.byHash[hash] = &stored
	f.mu.Unlock()
	return tok, nil
}

// IssueForAccount mirrors the Postgres tenanted mint (#4506): it refuses
// an account id uuid.Parse rejects, honors issueErr (via Issue), then
// stamps AccountID on both the returned token and the stored row, so a
// fake-authenticated minted bearer resolves tenanted.
func (f *fakeTokenRepo) IssueForAccount(ctx context.Context, subject string, scopes []string, accountID string) (*apitoken.Token, error) {
	if _, err := uuid.Parse(accountID); err != nil {
		return nil, fmt.Errorf("account id: %w", err)
	}
	tok, err := f.Issue(ctx, subject, scopes)
	if err != nil {
		return nil, err
	}
	tok.AccountID = accountID
	f.mu.Lock()
	if row := f.rows[tok.ID]; row != nil {
		row.AccountID = accountID
	}
	f.mu.Unlock()
	return tok, nil
}

// IssueOAuth makes fakeTokenRepo an apitoken.OAuthIssuer so the mint
// handler's type-assert passes. It mints like Issue but stamps
// auth_method='oauth' + the provider on both the returned token and the
// stored rows, mirroring the Postgres CreateOAuthToken path.
func (f *fakeTokenRepo) IssueOAuth(ctx context.Context, subject string, scopes []string, provider string) (*apitoken.Token, error) {
	if provider == "" {
		return nil, errors.New("provider required")
	}
	tok, err := f.Issue(ctx, subject, scopes)
	if err != nil {
		return nil, err
	}
	tok.AuthMethod = "oauth"
	tok.Provider = provider
	f.mu.Lock()
	for _, row := range []*apitoken.Token{f.rows[tok.ID]} {
		if row != nil {
			row.AuthMethod = "oauth"
			row.Provider = provider
		}
	}
	f.mu.Unlock()
	return tok, nil
}

func (f *fakeTokenRepo) Authenticate(_ context.Context, plaintext string) (*apitoken.Token, error) {
	if f.authenticateErr != nil {
		return nil, f.authenticateErr
	}
	hash, err := apitoken.HashPlaintext(plaintext)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.byHash[hash]
	if !ok || tok.IsRevoked() {
		return nil, apitoken.ErrNotFound
	}
	return tok, nil
}

func (f *fakeTokenRepo) ListForSubject(_ context.Context, subject string) ([]*apitoken.Token, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*apitoken.Token{}
	for _, t := range f.rows {
		if t.Subject == subject && !t.IsRevoked() {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeTokenRepo) Revoke(_ context.Context, id uuid.UUID, requesterSubject string) (*apitoken.Token, error) {
	if f.revokeErr != nil {
		return nil, f.revokeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.rows[id]
	if !ok {
		return nil, apitoken.ErrNotFound
	}
	if tok.Subject != requesterSubject {
		return nil, apitoken.ErrForbidden
	}
	if tok.RevokedAt == nil {
		now := time.Now().UTC()
		tok.RevokedAt = &now
	}
	return tok, nil
}

func (f *fakeTokenRepo) GetByID(_ context.Context, id uuid.UUID) (*apitoken.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.rows[id]
	if !ok {
		return nil, apitoken.ErrNotFound
	}
	return tok, nil
}

// newTokenServer wires a Server with the apitoken repo and pre-seeds
// a token belonging to "github:42". Returns the server, repo, and
// the bearer string for that user so tests can use it as auth.
func newTokenServer(t *testing.T) (*Server, *fakeTokenRepo, string) {
	t.Helper()
	repo := newFakeTokenRepo()
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo})
	tok, err := repo.Issue(context.Background(), "github:42", []string{"runs:read"})
	if err != nil {
		t.Fatal(err)
	}
	return s, repo, tok.PlainText
}

func tokenRequest(t *testing.T, s *Server, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		bodyReader = strings.NewReader(string(raw))
	}
	var req *http.Request
	if bodyReader != nil {
		req = httptest.NewRequest(method, path, bodyReader)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

func TestCreateToken_HappyPath(t *testing.T) {
	s, repo, bearer := newTokenServer(t)

	// The seeded bearer holds [runs:read]; #4503 bounds a mint to a subset
	// of the caller's own scopes.
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", bearer,
		map[string]any{"scopes": []string{"runs:read"}})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var resp apiTokenCreatedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Token, apitoken.TokenPrefix) {
		t.Errorf("token plaintext missing prefix: %q", resp.Token)
	}
	if !slices.Equal(resp.Scopes, []string{"runs:read"}) {
		t.Errorf("Scopes = %v, want [runs:read]", resp.Scopes)
	}
	toks, err := repo.ListForSubject(context.Background(), "github:42")
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 2 {
		t.Errorf("github:42 tokens after mint = %d, want 2 (seed + minted)", len(toks))
	}
}

// mintAs drives handleCreateToken directly with an injected Identity, for
// the identity shapes the bearer middleware cannot produce from a fake
// repo (a cookie session, an AS-issued fho_ token).
func mintAs(t *testing.T, s *Server, id Identity, scopes []string) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"scopes": scopes})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v0/tokens", bytes.NewReader(raw))
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleCreateToken(w, req)
	return w
}

// assertMintRefused checks a refused mint's status and error code WITHOUT
// stopping the test, so the committed-state assertions that follow still
// run (and report) when the refusal is absent.
func assertMintRefused(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if w.Code != http.StatusForbidden || env.Error.Code != code {
		t.Errorf("mint = %d %q, want 403 %q; body = %s", w.Code, env.Error.Code, code, w.Body.String())
	}
}

// mintRefusalDetails decodes a scope_escalation_refused body's
// details.excess_scopes and details.ceiling.
func mintRefusalDetails(t *testing.T, w *httptest.ResponseRecorder) (excess []string, ceiling string) {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	raw, _ := env.Error.Details["excess_scopes"].([]any)
	for _, v := range raw {
		sc, _ := v.(string)
		excess = append(excess, sc)
	}
	ceiling, _ = env.Error.Details["ceiling"].(string)
	return excess, ceiling
}

// requireTokenCount reads COMMITTED state: the active token rows the
// store holds for subject after the call returned.
func requireTokenCount(t *testing.T, repo *fakeTokenRepo, subject string, want int) {
	t.Helper()
	toks, err := repo.ListForSubject(context.Background(), subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != want {
		t.Errorf("%s tokens after mint = %d, want %d", subject, len(toks), want)
	}
}

// TestCreateToken_SubsetOfOwnScopesIssued (#4503): the ceiling admits any
// subset of the bearer's own scopes, including the full set and the empty
// list, and the persisted row carries exactly the requested scopes.
func TestCreateToken_SubsetOfOwnScopesIssued(t *testing.T) {
	repo := newFakeTokenRepo()
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo})
	const subject = "github:7"
	seed, err := repo.Issue(context.Background(), subject, []string{"read:runs", "write:runs", "read:audit"})
	if err != nil {
		t.Fatal(err)
	}
	requests := [][]string{
		{"read:runs", "write:runs"},
		{"read:runs", "write:runs", "read:audit"},
		{},
	}
	for i, scopes := range requests {
		w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", seed.PlainText, map[string]any{"scopes": scopes})
		if w.Code != http.StatusCreated {
			t.Fatalf("mint %d %v: status = %d, want 201:\n%s", i, scopes, w.Code, w.Body.String())
		}
		var resp apiTokenCreatedResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		row, err := repo.GetByID(context.Background(), uuid.MustParse(resp.ID))
		if err != nil {
			t.Fatalf("mint %d: minted row not persisted: %v", i, err)
		}
		if !slices.Equal(row.Scopes, scopes) {
			t.Errorf("mint %d: persisted scopes = %v, want %v", i, row.Scopes, scopes)
		}
	}
	requireTokenCount(t, repo, subject, 1+len(requests))
}

// TestCreateToken_ScopeEscalationRefused (#4503): a bearer cannot mint a
// token carrying a scope it does not itself hold. Each case reads
// COMMITTED state after the call: no new token row and no
// api_token_issued audit row. The github: subject is neither a seat nor
// run-bound, so the ceiling is the only control in the path; with it
// neutralized the handler issues (201, a second row, an issued audit row).
func TestCreateToken_ScopeEscalationRefused(t *testing.T) {
	mintFixture := func(t *testing.T) (*Server, *fakeTokenRepo, *foAuditFake) {
		t.Helper()
		repo, aud := newFakeTokenRepo(), &foAuditFake{}
		return New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, AuditRepo: aud}), repo, aud
	}

	t.Run("read-only bearer cannot mint write scopes", func(t *testing.T) {
		s, repo, aud := mintFixture(t)
		const subject = "github:narrow"
		seed, err := repo.Issue(context.Background(), subject, []string{"read:runs"})
		if err != nil {
			t.Fatal(err)
		}
		w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", seed.PlainText, map[string]any{
			"scopes": []string{"read:runs", "write:runs", "write:stages", "write:approvals"},
		})
		assertMintRefused(t, w, "scope_escalation_refused")
		toks, err := repo.ListForSubject(context.Background(), subject)
		if err != nil {
			t.Fatal(err)
		}
		if len(toks) != 1 || toks[0].ID != seed.ID {
			t.Errorf("tokens after refused mint = %d, want exactly the seeded one", len(toks))
		}
		if got := aud.globalOf("api_token_issued"); len(got) != 0 {
			t.Errorf("api_token_issued rows = %d, want 0", len(got))
		}
		excess, ceiling := mintRefusalDetails(t, w)
		if want := []string{"write:runs", "write:stages", "write:approvals"}; !slices.Equal(excess, want) {
			t.Errorf("excess_scopes = %v, want %v", excess, want)
		}
		if ceiling != "token_scopes" {
			t.Errorf("ceiling = %q, want token_scopes", ceiling)
		}
	})

	t.Run("AS-issued token cannot widen its granted set", func(t *testing.T) {
		s, repo, aud := mintFixture(t)
		const subject = "github:as-user"
		w := mintAs(t, s, Identity{
			Subject:       subject,
			TokenID:       uuid.NewString(),
			Scopes:        []string{"read:runs", "write:runs"},
			OAuthAudience: "https://fishhawk.example/mcp",
		}, []string{"write:deploy"})
		assertMintRefused(t, w, "scope_escalation_refused")
		requireTokenCount(t, repo, subject, 0)
		if got := aud.globalOf("api_token_issued"); len(got) != 0 {
			t.Errorf("api_token_issued rows = %d, want 0", len(got))
		}
		if excess, _ := mintRefusalDetails(t, w); !slices.Equal(excess, []string{"write:deploy"}) {
			t.Errorf("excess_scopes = %v, want [write:deploy]", excess)
		}
	})

	t.Run("duplicate excess scopes reported once", func(t *testing.T) {
		s, repo, _ := mintFixture(t)
		const subject = "github:dup"
		seed, err := repo.Issue(context.Background(), subject, []string{"read:runs"})
		if err != nil {
			t.Fatal(err)
		}
		w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", seed.PlainText, map[string]any{
			"scopes": []string{"write:runs", "read:runs", "write:runs", "write:stages", "write:stages"},
		})
		assertMintRefused(t, w, "scope_escalation_refused")
		requireTokenCount(t, repo, subject, 1)
		if excess, _ := mintRefusalDetails(t, w); !slices.Equal(excess, []string{"write:runs", "write:stages"}) {
			t.Errorf("excess_scopes = %v, want [write:runs write:stages]", excess)
		}
	})
}

// TestCreateToken_RunBoundRefused (#4503) is the end-to-end reachability
// proof: a REAL fhm_ token resolved by the bearerAuth middleware reaches
// POST /v0/tokens, and the run-bound refusal turns it away. Every case
// requests a SUBSET of the caller's own scopes, so the ceiling admits it
// and cannot mask the refusal; with the refusal neutralized the handler
// issues (201 and a new mcp:run row). Before the fix this fixture
// returned 201.
func TestCreateToken_RunBoundRefused(t *testing.T) {
	mintFixture := func(t *testing.T) (*Server, *fakeTokenRepo, *fakeMCPTokenRepo, *foAuditFake, uuid.UUID) {
		t.Helper()
		repo, mcpRepo, runs, aud := newFakeTokenRepo(), newFakeMCPTokenRepo(), newFakeRepo(), &foAuditFake{}
		runID := uuid.New()
		// bearerAuth's fhm_ arm resolves the run's account, so the run must exist.
		runs.runs[runID] = &run.Run{ID: runID, State: run.StateRunning}
		s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, MCPTokenRepo: mcpRepo, RunRepo: runs, AuditRepo: aud})
		return s, repo, mcpRepo, aud, runID
	}
	noIssuedRow := func(t *testing.T, aud *foAuditFake) {
		t.Helper()
		if got := aud.globalOf("api_token_issued"); len(got) != 0 {
			t.Errorf("api_token_issued rows = %d, want 0", len(got))
		}
	}

	for _, tc := range []struct {
		name   string
		scopes []string
	}{
		// A subset of the agent token's own scopes: only the refusal stops it.
		{"fhm", []string{"mcp:read"}},
		// Operator scopes: the refusal precedes the ceiling, so the code is
		// still run_bound_cannot_mint_tokens, not scope_escalation_refused.
		{"fhm-operator-scopes", []string{"write:runs", "write:approvals"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, mcpRepo, aud, runID := mintFixture(t)
			agent, err := mcpRepo.Issue(context.Background(), mcptoken.IssueParams{
				RunID:  runID,
				Scopes: []string{"mcp:read", "write:scope-amendments"},
			})
			if err != nil {
				t.Fatal(err)
			}
			w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", agent.PlainText, map[string]any{"scopes": tc.scopes})
			assertMintRefused(t, w, "run_bound_cannot_mint_tokens")
			requireTokenCount(t, repo, "mcp:run:"+runID.String(), 0)
			noIssuedRow(t, aud)
		})
	}

	for _, tc := range []struct {
		name    string
		subject string
	}{
		// An fhk_ row self-minted under the old hole carries the run subject.
		{"legacy-fhk", "mcp:run:" + uuid.NewString()},
		// The prefix match refuses a suffix no UUID parser would accept.
		{"malformed", "mcp:run:not-a-uuid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, _, aud, _ := mintFixture(t)
			legacy, err := repo.Issue(context.Background(), tc.subject, []string{"read:runs"})
			if err != nil {
				t.Fatal(err)
			}
			w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", legacy.PlainText,
				map[string]any{"scopes": []string{"read:runs"}})
			assertMintRefused(t, w, "run_bound_cannot_mint_tokens")
			requireTokenCount(t, repo, tc.subject, 1)
			noIssuedRow(t, aud)
		})
	}
}

// TestCreateToken_CookieSessionCeiling (#4503): a cookie session carries no
// scope list, so it uses the ordinary defaults, and an
// unwired default set admits no explicit scope. With the cookie ceiling
// replaced by the request itself, the excess and deny-by-default cases
// would issue (201 and a row).
func TestCreateToken_CookieSessionCeiling(t *testing.T) {
	const subject = "github:alice"
	cookie := Identity{Subject: subject, SessionID: "sess-1", AccountID: authzAcctA}
	mintFixture := func(defaults []string) (*Server, *fakeTokenRepo) {
		repo := newFakeTokenRepo()
		return New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, OperatorDefaultScopes: defaults, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}}), repo
	}

	t.Run("within-default", func(t *testing.T) {
		s, repo := mintFixture([]string{"read:runs", "write:runs"})
		w := mintAs(t, s, cookie, []string{"write:runs"})
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		requireTokenCount(t, repo, subject, 1)
	})

	t.Run("excess", func(t *testing.T) {
		s, repo := mintFixture([]string{"read:runs", "write:runs"})
		w := mintAs(t, s, cookie, []string{"write:runs", "admin:everything"})
		assertMintRefused(t, w, "scope_escalation_refused")
		requireTokenCount(t, repo, subject, 0)
		excess, ceiling := mintRefusalDetails(t, w)
		if !slices.Equal(excess, []string{"admin:everything"}) {
			t.Errorf("excess_scopes = %v, want [admin:everything]", excess)
		}
		if ceiling != "operator_default_scopes" {
			t.Errorf("ceiling = %q, want operator_default_scopes", ceiling)
		}
	})

	t.Run("deny-by-default", func(t *testing.T) {
		s, repo := mintFixture(nil)
		w := mintAs(t, s, cookie, []string{"read:runs"})
		assertMintRefused(t, w, "scope_escalation_refused")
		requireTokenCount(t, repo, subject, 0)
	})

	t.Run("empty", func(t *testing.T) {
		s, repo := mintFixture(nil)
		w := mintAs(t, s, cookie, []string{})
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		requireTokenCount(t, repo, subject, 1)
	})
}

// TestCreateToken_FirstOfficerSeatRefused (E85.6 / #4148): a seat cannot
// mint itself a token. The assertion reads the token store after the call:
// the seat still holds exactly the one token it was attached with.
// Counterfactual run by hand: deleting the tokens.go seat guard turned this
// test RED (201, and ListForSubject read two tokens).
func TestCreateToken_FirstOfficerSeatRefused(t *testing.T) {
	repo := newFakeTokenRepo()
	runs := newFakeRepo()
	runID := uuid.New()
	runs.runs[runID] = &run.Run{ID: runID, State: run.StateRunning}
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, RunRepo: runs})
	subject := "first_officer/run/" + runID.String()
	seat, err := repo.Issue(context.Background(), subject, []string{"read:runs", "read:audit", "write:messages", "request:specialist_jobs"})
	if err != nil {
		t.Fatal(err)
	}
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", seat.PlainText,
		map[string]any{"scopes": []string{"write:approvals", "write:runs"}})
	requireCrewRefusal(t, w, http.StatusForbidden, "first_officer_cannot_mint_tokens")
	toks, err := repo.ListForSubject(context.Background(), subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 1 || toks[0].ID != seat.ID {
		t.Fatalf("seat tokens after refused mint = %d, want exactly the attached one", len(toks))
	}
}

func TestCreateToken_AnonymousRejected(t *testing.T) {
	s, _, _ := newTokenServer(t)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", "", map[string]any{"scopes": []string{}})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestCreateToken_BadJSON(t *testing.T) {
	s, _, bearer := newTokenServer(t)
	req := httptest.NewRequest(http.MethodPost, "/v0/tokens",
		strings.NewReader("{not json"))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestCreateToken_RepoError(t *testing.T) {
	s, repo, bearer := newTokenServer(t)
	repo.issueErr = errors.New("disk full")
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens", bearer, map[string]any{"scopes": []string{}})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

// TestCreateToken_TenantedIssueError (#4506): a repository failure on the
// TENANTED mint path is a 500 internal_error with no token row and no
// api_token_issued audit row, read from committed state after the call.
func TestCreateToken_TenantedIssueError(t *testing.T) {
	repo, aud := newFakeTokenRepo(), &foAuditFake{}
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo, AuditRepo: aud})
	repo.issueErr = errors.New("disk full")
	const subject = "github:tenanted"
	w := mintAs(t, s, Identity{
		Subject:   subject,
		TokenID:   uuid.NewString(),
		Scopes:    []string{"read:runs"},
		AccountID: uuid.NewString(),
	}, []string{"read:runs"})
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if w.Code != http.StatusInternalServerError || env.Error.Code != "internal_error" {
		t.Errorf("mint = %d %q, want 500 internal_error; body = %s", w.Code, env.Error.Code, w.Body.String())
	}
	requireTokenCount(t, repo, subject, 0)
	if got := aud.globalOf("api_token_issued"); len(got) != 0 {
		t.Errorf("api_token_issued rows = %d, want 0", len(got))
	}
}

func TestListTokens_HappyPath(t *testing.T) {
	s, repo, bearer := newTokenServer(t)
	// Seed a second token for the same user.
	if _, err := repo.Issue(context.Background(), "github:42", []string{"runs:write"}); err != nil {
		t.Fatal(err)
	}
	// And one for a different user that should NOT appear.
	if _, err := repo.Issue(context.Background(), "github:99", []string{}); err != nil {
		t.Fatal(err)
	}

	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens", bearer, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []apiTokenResponse `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 2 {
		t.Errorf("got %d items, want 2 (other user's token must not leak)", len(resp.Items))
	}
	// Each projected item carries the bound subject (#1755) so `fishhawk
	// token list` can render the identity, not a bare dash.
	for i, it := range resp.Items {
		if it.Subject != "github:42" {
			t.Errorf("item[%d] subject = %q, want github:42", i, it.Subject)
		}
	}
}

// TestTokenLoginMint_ResponseIncludesSubject is the backend wire-contract
// pin (binding approval condition): it decodes the REAL handleTokenLoginMint
// 201 body into a raw map[string]any and asserts the literal "subject" key is
// present and equals the provider-qualified verified subject. Decoding into a
// map (rather than the apiTokenResponse struct) means a rename of the JSON
// tag — the exact divergence that shipped this bug, where the CLI read
// `subject` but the handler never wrote it — fails this test instead of being
// silently tolerated by a struct decode.
func TestTokenLoginMint_ResponseIncludesSubject(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)

	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli", "provider": "github", "scopes": []string{"read:runs"}})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	subject, ok := body["subject"]
	if !ok {
		t.Fatalf("mint 201 body missing the literal \"subject\" key: %s", w.Body.String())
	}
	if subject != "github:octocat" {
		t.Errorf("subject = %v, want github:octocat", subject)
	}
}

func TestListTokens_AnonymousRejected(t *testing.T) {
	s, _, _ := newTokenServer(t)
	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRevokeToken_HappyPath(t *testing.T) {
	s, repo, bearer := newTokenServer(t)
	tok, _ := repo.Issue(context.Background(), "github:42", nil)

	w := tokenRequest(t, s, http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", tok.ID), bearer, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204:\n%s", w.Code, w.Body.String())
	}
	got, _ := repo.GetByID(context.Background(), tok.ID)
	if !got.IsRevoked() {
		t.Errorf("token not marked revoked")
	}
}

// TestRevokeToken_RunBoundSubject pins the documented DELETE decision
// (#4503): revocation needs no scope and does NOT refuse a run-bound
// subject, so an fhk_ row self-minted under the old unbounded mint (subject
// mcp:run:<uuid>) can revoke itself.
func TestRevokeToken_RunBoundSubject(t *testing.T) {
	t.Run("fhk mcp:run row revokes its own token", func(t *testing.T) {
		repo := newFakeTokenRepo()
		s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: repo})
		subject := "mcp:run:" + uuid.NewString()
		legacy, err := repo.Issue(context.Background(), subject, []string{"write:runs"})
		if err != nil {
			t.Fatal(err)
		}
		w := tokenRequest(t, s, http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", legacy.ID), legacy.PlainText, nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204:\n%s", w.Code, w.Body.String())
		}
		got, err := repo.GetByID(context.Background(), legacy.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.IsRevoked() {
			t.Errorf("run-bound subject's token not marked revoked")
		}
	})
}

func TestRevokeToken_OtherUsersToken_403(t *testing.T) {
	s, repo, bearer := newTokenServer(t)
	others, _ := repo.Issue(context.Background(), "github:99", nil)

	w := tokenRequest(t, s, http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", others.ID), bearer, nil)
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestRevokeToken_NotFound_404(t *testing.T) {
	s, _, bearer := newTokenServer(t)
	w := tokenRequest(t, s, http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", uuid.New()), bearer, nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestRevokeToken_BadUUID_400(t *testing.T) {
	s, _, bearer := newTokenServer(t)
	w := tokenRequest(t, s, http.MethodDelete, "/v0/tokens/not-a-uuid", bearer, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestRevokeToken_AnonymousRejected(t *testing.T) {
	s, repo, _ := newTokenServer(t)
	tok, _ := repo.Issue(context.Background(), "github:42", nil)
	w := tokenRequest(t, s, http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", tok.ID), "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestTokens_Unconfigured_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"}) // no APITokenRepo

	for _, route := range []struct {
		method, path string
	}{
		{http.MethodPost, "/v0/tokens"},
		{http.MethodGet, "/v0/tokens"},
		{http.MethodDelete, fmt.Sprintf("/v0/tokens/%s", uuid.New())},
	} {
		t.Run(route.method, func(t *testing.T) {
			w := tokenRequest(t, s, route.method, route.path, "", map[string]any{})
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("status = %d, want 503", w.Code)
			}
		})
	}
}

// -------- bearerAuth middleware tests --------

func TestBearerAuth_ValidToken_ResolvesIdentity(t *testing.T) {
	repo := newFakeTokenRepo()
	tok, _ := repo.Issue(context.Background(), "github:42", []string{"runs:read"})

	var captured Identity
	h := newServer(t, newFakeRepo()).bearerAuth(repo, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok.PlainText)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if captured.IsAnonymous() {
		t.Errorf("expected non-anonymous identity, got %+v", captured)
	}
	if captured.Subject != "github:42" {
		t.Errorf("Subject = %q", captured.Subject)
	}
	if captured.TokenID != tok.ID.String() {
		t.Errorf("TokenID = %q", captured.TokenID)
	}
	if len(captured.Scopes) != 1 || captured.Scopes[0] != "runs:read" {
		t.Errorf("Scopes = %v", captured.Scopes)
	}
}

func TestBearerAuth_InvalidToken_FallsBackToAnonymous(t *testing.T) {
	repo := newFakeTokenRepo()
	var captured Identity
	h := newServer(t, newFakeRepo()).bearerAuth(repo, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_unknown_token_xxx_yyyy_zzzzz")
	h.ServeHTTP(httptest.NewRecorder(), req)

	// Middleware doesn't 401 on invalid bearer; per-handler logic
	// decides whether anonymous is acceptable.
	if !captured.IsAnonymous() {
		t.Errorf("expected anonymous fallback, got %+v", captured)
	}
}

func TestBearerAuth_NonBearerScheme_Anonymous(t *testing.T) {
	repo := newFakeTokenRepo()
	var captured Identity
	h := newServer(t, newFakeRepo()).bearerAuth(repo, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if !captured.IsAnonymous() {
		t.Errorf("Basic-auth header should produce anonymous, got %+v", captured)
	}
}

func TestBearerAuth_NilRepo_Anonymous(t *testing.T) {
	var captured Identity
	h := newServer(t, newFakeRepo()).bearerAuth(nil, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = IdentityFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer fhk_xxx")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if !captured.IsAnonymous() {
		t.Errorf("nil repo should produce anonymous, got %+v", captured)
	}
}

// -------- token-login (OAuth device-flow mint) tests --------

// fakeIdentityProvider stubs identity.IdentityProvider for the
// token-login handler tests. VerifyAccessToken maps any token to a fixed
// subject (or returns verifyErr) — it performs no client binding, so the
// #4627 binding is exercised against the REAL providers in
// tokens_clientbinding_test.go; PermissionLevel returns a fixed tier
// (or permErr). ResolveMembership/VerifyUser are unused here.
type fakeIdentityProvider struct {
	subject   string
	verifyErr error
	perm      identity.Permission
	permErr   error
	// member/memberErr back ResolveMembership; permCalls/memberCalls count
	// invocations so the approval-predicate tests (E39.5 / #1710) can assert
	// no forge result is cached or reused across approval events.
	member      bool
	memberErr   error
	verifyCalls int
	permCalls   int
	memberCalls int
}

func (f *fakeIdentityProvider) VerifyUser(context.Context, identity.DeviceCodePrompt) (string, error) {
	return f.subject, f.verifyErr
}

func (f *fakeIdentityProvider) VerifyAccessToken(context.Context, string) (string, error) {
	f.verifyCalls++
	if f.verifyErr != nil {
		return "", f.verifyErr
	}
	return f.subject, nil
}

func (f *fakeIdentityProvider) PermissionLevel(context.Context, string, string) (identity.Permission, error) {
	f.permCalls++
	if f.permErr != nil {
		return identity.PermissionNone, f.permErr
	}
	return f.perm, nil
}

func (f *fakeIdentityProvider) ResolveMembership(context.Context, string, string) (bool, error) {
	f.memberCalls++
	if f.memberErr != nil {
		return false, f.memberErr
	}
	return f.member, nil
}

// repoWithoutOAuth wraps a Repository but promotes only the base
// Repository method set (embedding the interface), so it deliberately
// does NOT satisfy apitoken.OAuthIssuer — driving the mint handler's
// "repo cannot mint OAuth" 503 branch.
type repoWithoutOAuth struct{ apitoken.Repository }

// loginConfig is the fully-configured token-login Config; individual
// per-failure-mode tests mutate one field via the mut callback.
func loginConfig(repo apitoken.Repository, idp identity.IdentityProvider) Config {
	return Config{
		Addr:                  "127.0.0.1:0",
		APITokenRepo:          repo,
		AccountRoles:          fakeAccountRoles{role: account.RoleAdmin},
		IdentityProvider:      idp,
		OAuthClientID:         "Iv1.testclient",
		OperatorRepo:          "kuhlman-labs/fishhawk",
		OperatorMinPermission: identity.PermissionWrite,
		OperatorDefaultScopes: []string{"read:runs", "write:runs", "write:approvals"},
	}
}

// newFakeLoginServer builds a token-login Server over the in-memory fake
// repo (an OAuthIssuer) + a fake identity provider, for the fast
// per-failure-mode branch tests. mut optionally tweaks the Config.
func newFakeLoginServer(t *testing.T, idp identity.IdentityProvider, mut func(*Config)) *Server {
	t.Helper()
	cfg := loginConfig(newFakeTokenRepo(), idp)
	if mut != nil {
		mut(&cfg)
	}
	return New(cfg)
}

// A GitHub-only deployment: the legacy top-level fields are byte-identical
// to the pre-#2392 response and the providers array carries exactly one
// entry. The IdentityProvider is a non-NoOp fake because a client_id backed
// by a NoOp is no longer advertised (binding constraint 8) - see the
// nil-provider sibling below.
func TestTokenLoginDiscovery_HappyPath(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", OAuthClientID: "Iv1.abc123",
		IdentityProvider: &fakeIdentityProvider{subject: "github:octocat"}})
	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens/login", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp tokenLoginDiscoveryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ClientID != "Iv1.abc123" {
		t.Errorf("client_id = %q, want Iv1.abc123", resp.ClientID)
	}
	if resp.Provider != "github" {
		t.Errorf("provider = %q, want github", resp.Provider)
	}
	if len(resp.Providers) != 1 || resp.Providers[0].Provider != "github" ||
		resp.Providers[0].ClientID != "Iv1.abc123" {
		t.Fatalf("providers = %+v, want one github entry carrying the device client id", resp.Providers)
	}
	if resp.Providers[0].BaseURL != "" {
		t.Errorf("github base_url = %q, want omitted", resp.Providers[0].BaseURL)
	}
}

// The deliberate behavior TIGHTENING of binding constraint 8: a client_id
// advertised WITHOUT a real provider behind it is the "advertises a provider
// that cannot authenticate anyone" state, so it now 503s where it previously
// returned 200. Production-neutral - serve.go gates cfg.OAuthClientID and
// cfg.IdentityProvider on the same *oauthClientID != "" condition.
func TestTokenLoginDiscovery_ClientIDWithNilProvider_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", OAuthClientID: "Iv1.abc123"})
	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens/login", "", nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "tokens_unconfigured") {
		t.Errorf("body missing tokens_unconfigured:\n%s", w.Body.String())
	}
}

func TestTokenLoginDiscovery_Unconfigured_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"}) // no OAuthClientID
	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens/login", "", nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

// TestTokenLoginMint_PersistsOAuthRow is the cross-boundary mint test
// (binding approval condition 2): a REAL apitoken repository backed by
// pgtest, faking ONLY the IdentityProvider. POST /v0/tokens/login is
// driven through VerifyToken to actual Postgres persistence, asserting
// the PERSISTED row's auth_method='oauth' + provider='github' and the GET
// /v0/tokens projection.
func TestTokenLoginMint_PersistsOAuthRow(t *testing.T) {
	url := pgtest.NewURL(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := apitoken.NewPostgresRepository(pool)

	idp := &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}
	s := New(loginConfig(repo, idp))

	// Post the CLI's real body shape, which includes the provider field
	// (`fishhawk token login` always sends it). The mint request decoder
	// uses DisallowUnknownFields, so this also guards against a regression
	// where the request type omits provider and rejects a real CLI login.
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli", "provider": "github", "scopes": []string{"read:runs", "write:runs"}})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created apiTokenCreatedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.AuthMethod != "oauth" || created.Provider != "github" {
		t.Errorf("created projection auth_method/provider = %q/%q, want oauth/github",
			created.AuthMethod, created.Provider)
	}

	// The PERSISTED row (handler → apitoken → Postgres) carries the OAuth
	// provenance. Re-read via Authenticate on the returned plaintext.
	persisted, err := repo.Authenticate(context.Background(), created.Token)
	if err != nil {
		t.Fatalf("Authenticate minted token: %v", err)
	}
	if persisted.AuthMethod != "oauth" {
		t.Errorf("persisted auth_method = %q, want oauth", persisted.AuthMethod)
	}
	if persisted.Provider != "github" {
		t.Errorf("persisted provider = %q, want github", persisted.Provider)
	}
	if persisted.Subject != "github:octocat" {
		t.Errorf("persisted subject = %q, want github:octocat", persisted.Subject)
	}

	// GET /v0/tokens, authenticated as the minted subject via the new
	// token, projects the same OAuth provenance.
	lw := tokenRequest(t, s, http.MethodGet, "/v0/tokens", created.Token, nil)
	if lw.Code != http.StatusOK {
		t.Fatalf("GET /v0/tokens status = %d, want 200:\n%s", lw.Code, lw.Body.String())
	}
	var list struct {
		Items []apiTokenResponse `json:"items"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("GET /v0/tokens items = %d, want 1", len(list.Items))
	}
	if list.Items[0].AuthMethod != "oauth" || list.Items[0].Provider != "github" {
		t.Errorf("projection auth_method/provider = %q/%q, want oauth/github",
			list.Items[0].AuthMethod, list.Items[0].Provider)
	}
}

// A posted provider that names something other than the one supported
// provider is refused at the backend with 400 unsupported provider — the
// guard is independent of the CLI's own pre-flight rejection, so a
// regression that loosened or dropped it is caught server-side.
func TestTokenLoginMint_ProviderMismatch_400(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli", "provider": "gitlab"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "unsupported provider") {
		t.Errorf("body missing unsupported provider:\n%s", w.Body.String())
	}
}

func TestTokenLoginMint_APITokenRepoNil_503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0",
		IdentityProvider: &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin},
		OAuthClientID:    "Iv1.x", OperatorRepo: "o/r"})
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestTokenLoginMint_RepoNotOAuthIssuer_503(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin},
		func(c *Config) { c.APITokenRepo = repoWithoutOAuth{newFakeTokenRepo()} })
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestTokenLoginMint_OperatorRepoUnconfigured_503(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin},
		func(c *Config) { c.OperatorRepo = "" })
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestTokenLoginMint_IdentityUnconfigured_503(t *testing.T) {
	// A NoOp identity provider (nil → defaulted in New) returns
	// ErrNotConfigured from VerifyAccessToken → 503 tokens_unconfigured.
	s := newFakeLoginServer(t, identity.NewNoOp(), nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "tokens_unconfigured") {
		t.Errorf("body missing tokens_unconfigured:\n%s", w.Body.String())
	}
}

func TestTokenLoginMint_BadJSON_400(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)
	req := httptest.NewRequest(http.MethodPost, "/v0/tokens/login", strings.NewReader("{not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestTokenLoginMint_EmptyAccessToken_400(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"scopes": []string{"read:runs"}})
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestTokenLoginMint_VerificationFails_401(t *testing.T) {
	// The server log gets the provider + a closed-set reason class, never
	// the provider's error text (#4627 C1).
	var logs bytes.Buffer
	s := newFakeLoginServer(t, &fakeIdentityProvider{verifyErr: errors.New("bad token")}, func(cfg *Config) {
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_bad"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "token_verification_failed") {
		t.Errorf("body missing token_verification_failed:\n%s", w.Body.String())
	}
	if got := logs.String(); !strings.Contains(got, "reason="+tokenLoginReasonSubjectResolutionFailed) ||
		strings.Contains(got, "bad token") {
		t.Errorf("server log must carry the reason class and not the provider error text; got:\n%s", got)
	}
}

func TestTokenLoginMint_PermissionBelowMinimum_403(t *testing.T) {
	// Subject holds only read; the minimum is write → 403.
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionRead}, nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "insufficient_permission") {
		t.Errorf("body missing insufficient_permission:\n%s", w.Body.String())
	}
}

func TestTokenLoginMint_ScopeOutsideDefault_403(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli", "scopes": []string{"read:runs", "admin:everything"}})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "scope_not_allowed") {
		t.Errorf("body missing scope_not_allowed:\n%s", w.Body.String())
	}
}

func TestTokenLoginMint_IssueError_500(t *testing.T) {
	repo := newFakeTokenRepo()
	repo.issueErr = errors.New("disk full")
	cfg := loginConfig(repo, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin})
	s := New(cfg)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
}

func TestTokenLoginMint_PermissionCheckError_500(t *testing.T) {
	// #1753 retains actionable diagnostics without logging the forge body.
	var logs bytes.Buffer
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", permErr: fmt.Errorf("unsafe-marker: %w", identity.ErrRateLimited)},
		func(cfg *Config) {
			cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		})
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	checkLoginFailure(t, w, 500, "internal_error", "rate_limited", logs.String())
	if !strings.Contains(logs.String(), "token-login permission check failed") {
		t.Error("missing permission diagnostic")
	}
}

func TestIdentity_IsAnonymous(t *testing.T) {
	cases := []struct {
		id   Identity
		want bool
	}{
		{Identity{}, true},
		{Identity{Subject: "anonymous"}, true},
		{Identity{Subject: "github:42"}, false},
	}
	for _, c := range cases {
		if got := c.id.IsAnonymous(); got != c.want {
			t.Errorf("IsAnonymous(%+v) = %v, want %v", c.id, got, c.want)
		}
	}
}

// -------- multi-provider discovery + mint (E66.4 / #2392) --------

// dualForgeConfig is a deployment with BOTH device legs configured: the
// github entry New seeds from the single IdentityProvider + OAuthClientID
// fields, plus an explicitly wired gitlab one.
func dualForgeConfig(mut func(*Config)) Config {
	cfg := Config{
		Addr:             "127.0.0.1:0",
		AccountRoles:     fakeAccountRoles{role: account.RoleAdmin},
		OAuthClientID:    "Iv1.abc123",
		IdentityProvider: &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin},
		IdentityProviders: map[string]identity.IdentityProvider{
			identity.ProviderGitLab: &fakeIdentityProvider{subject: "gitlab:alice", perm: identity.PermissionAdmin},
		},
		IdentityDeviceClientIDs: map[string]string{identity.ProviderGitLab: "gl-device-id"},
		IdentityBaseURLs:        map[string]string{identity.ProviderGitLab: "https://gitlab.example.test"},
	}
	if mut != nil {
		mut(&cfg)
	}
	return cfg
}

func discover(t *testing.T, s *Server) tokenLoginDiscoveryResponse {
	t.Helper()
	w := tokenRequest(t, s, http.MethodGet, "/v0/tokens/login", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp tokenLoginDiscoveryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// BC2: the gitlab entry must carry the CONFIGURED instance base URL — not a
// default and not an empty string — because the CLI reaches
// {base}/oauth/authorize_device and {base}/oauth/token through it. A
// device-only GitLab deployment is undrivable without this field.
func TestTokenLoginDiscovery_AdvertisesGitLabBaseURL(t *testing.T) {
	resp := discover(t, New(dualForgeConfig(nil)))
	var gitlab *tokenLoginProviderEntry
	for i := range resp.Providers {
		if resp.Providers[i].Provider == identity.ProviderGitLab {
			gitlab = &resp.Providers[i]
		}
	}
	if gitlab == nil {
		t.Fatalf("providers = %+v, want a gitlab entry", resp.Providers)
	}
	if gitlab.BaseURL != "https://gitlab.example.test" {
		t.Errorf("gitlab base_url = %q, want the configured https://gitlab.example.test", gitlab.BaseURL)
	}
	if gitlab.ClientID != "gl-device-id" {
		t.Errorf("gitlab client_id = %q, want the DEVICE client id gl-device-id", gitlab.ClientID)
	}
}

// The array order is github-then-gitlab and the legacy top-level fields
// mirror the FIRST entry, so a CLI predating the array keeps driving GitHub
// byte-compatibly on a dual-forge deployment.
func TestTokenLoginDiscovery_DualForge_OrderAndLegacyMirror(t *testing.T) {
	resp := discover(t, New(dualForgeConfig(nil)))
	if len(resp.Providers) != 2 ||
		resp.Providers[0].Provider != identity.ProviderGitHub ||
		resp.Providers[1].Provider != identity.ProviderGitLab {
		t.Fatalf("providers = %+v, want [github gitlab]", resp.Providers)
	}
	if resp.Provider != resp.Providers[0].Provider || resp.ClientID != resp.Providers[0].ClientID {
		t.Errorf("legacy top-level %q/%q does not mirror first entry %+v",
			resp.Provider, resp.ClientID, resp.Providers[0])
	}
}

// BC5, direction 1: the GitLab DEVICE leg is configured but the Confidential
// BROWSER trio is not. Discovery advertises both providers (the device flow
// is drivable) while the authorization endpoint still renders the GitHub-only
// redirect (the browser leg is not). The two enumerations are independent on
// purpose — reading one from the other would link a sign-in to a 503 route.
func TestHalfConfiguredGitLab_DeviceWithoutBrowser(t *testing.T) {
	_, gh := stubGitHubOAuthServer(t)
	store := newFakeOAuthStore()
	store.seedClient(storeClient("github", "client-x", []string{"https://app.example/cb"}))
	s := New(dualForgeConfig(func(c *Config) {
		c.OAuthASIssuer = testIssuer
		c.OAuthStore = store
		c.OAuthCIMDFetcher = newCIMDFetcher(newCIMD())
		c.GitHubOAuth = gh // no GitLabOAuth: browser leg unconfigured
	}))
	if got := len(discover(t, s).Providers); got != 2 {
		t.Errorf("discovery providers = %d, want 2 (the device leg IS configured)", got)
	}
	rr := getAuthorize(s, authorizeQuery(nil), nil)
	if rr.Code != http.StatusFound {
		t.Fatalf("authorize status = %d, want 302:\n%s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); !strings.HasPrefix(loc, "/v0/auth/github/login?next=") {
		t.Errorf("Location = %q, want the byte-identical GitHub-only redirect", loc)
	}
}

// BC5, direction 2: the Confidential BROWSER trio is configured but the
// device client id is NOT (the no-fallback rule). Discovery advertises only
// github, while the authorize endpoint offers BOTH sign-in choices.
func TestHalfConfiguredGitLab_BrowserWithoutDevice(t *testing.T) {
	s := New(dualForgeConfig(func(c *Config) {
		c.IdentityProviders = nil
		c.IdentityDeviceClientIDs = nil
		c.IdentityBaseURLs = nil
		_, gh := stubGitHubOAuthServer(t)
		c.GitHubOAuth = gh
		c.GitLabOAuth = testGitLabOAuth()
	}))
	resp := discover(t, s)
	if len(resp.Providers) != 1 || resp.Providers[0].Provider != identity.ProviderGitHub {
		t.Errorf("providers = %+v, want github only: no device client id means no gitlab device flow", resp.Providers)
	}
	if got := s.signInForges(); len(got) != 2 {
		t.Errorf("signInForges() = %v, want both browser legs", got)
	}
}

// BC4: on a GitLab-ONLY deployment an omitted provider must default to the
// sole configured entry rather than to a hardcoded github, or an old CLI (and
// any plain POST) is locked out with 400 on the one deployment shape the
// forge-agnostic mint exists to serve.
func TestTokenLoginMint_GitLabOnly_OmittedProviderDefaultsToSole(t *testing.T) {
	idp := &fakeIdentityProvider{subject: "gitlab:alice", perm: identity.PermissionAdmin}
	s := New(Config{
		Addr:                    "127.0.0.1:0",
		APITokenRepo:            newFakeTokenRepo(),
		AccountRoles:            fakeAccountRoles{role: account.RoleAdmin},
		IdentityProviders:       map[string]identity.IdentityProvider{identity.ProviderGitLab: idp},
		IdentityDeviceClientIDs: map[string]string{identity.ProviderGitLab: "gl-device-id"},
		OperatorRepo:            "group/project",
		OperatorMinPermission:   identity.PermissionWrite,
		OperatorDefaultScopes:   []string{"read:runs", "write:runs"},
	})
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "glpat_cli"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created apiTokenCreatedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Provider != identity.ProviderGitLab || created.Subject != "gitlab:alice" {
		t.Errorf("minted provider/subject = %q/%q, want gitlab/gitlab:alice", created.Provider, created.Subject)
	}
}

// With MORE than one provider configured an omitted provider keeps
// defaulting to github — the pre-#2392 implicit behavior.
func TestTokenLoginMint_DualForge_OmittedProviderDefaultsToGitHub(t *testing.T) {
	s := New(dualForgeConfig(func(c *Config) {
		c.APITokenRepo = newFakeTokenRepo()
		c.OperatorRepo = "kuhlman-labs/fishhawk"
		c.OperatorMinPermission = identity.PermissionWrite
		c.OperatorDefaultScopes = []string{"read:runs", "write:runs"}
	}))
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created apiTokenCreatedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Provider != identity.ProviderGitHub {
		t.Errorf("minted provider = %q, want github", created.Provider)
	}
}

// A posted provider that is not CONFIGURED on this deployment is refused
// server-side, and the refusal names the configured set.
func TestTokenLoginMint_UnconfiguredProvider_400NamesConfiguredSet(t *testing.T) {
	s := newFakeLoginServer(t, &fakeIdentityProvider{subject: "github:octocat", perm: identity.PermissionAdmin}, nil)
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "gho_cli", "provider": "gitlab"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "unsupported provider") || !strings.Contains(body, "github") {
		t.Errorf("body should refuse and name the configured set:\n%s", body)
	}
}

// Defence in depth: a provider implementation that hands back a subject
// qualified for a DIFFERENT forge (or an unqualified one) must never produce
// a mis-stamped row. The refusal is 401, not a mint.
func TestTokenLoginMint_SubjectProviderMismatch_401(t *testing.T) {
	for _, tc := range []struct{ name, subject string }{
		{"foreign provider", "gitlab:alice"},
		{"unqualified", "octocat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeLoginServer(t, &fakeIdentityProvider{subject: tc.subject, perm: identity.PermissionAdmin}, nil)
			w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
				map[string]any{"access_token": "gho_cli", "provider": "github"})
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
			}
		})
	}
}

// CROSS-BOUNDARY (request → handler → apitoken → Postgres → projection): a
// GitLab mint must persist provider='gitlab' on the real row, not the
// hardcoded 'github' the deleted oauthProvider constant stamped.
func TestTokenLoginMint_PersistsGitLabOAuthRow(t *testing.T) {
	url := pgtest.NewURL(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := apitoken.NewPostgresRepository(pool)

	s := New(dualForgeConfig(func(c *Config) {
		c.APITokenRepo = repo
		c.OperatorRepo = "group/project"
		c.OperatorMinPermission = identity.PermissionWrite
		c.OperatorDefaultScopes = []string{"read:runs", "write:runs"}
	}))
	w := tokenRequest(t, s, http.MethodPost, "/v0/tokens/login", "",
		map[string]any{"access_token": "glpat_cli", "provider": "gitlab", "scopes": []string{"read:runs"}})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var created apiTokenCreatedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	persisted, err := repo.Authenticate(context.Background(), created.Token)
	if err != nil {
		t.Fatalf("Authenticate minted token: %v", err)
	}
	if persisted.AuthMethod != "oauth" || persisted.Provider != "gitlab" {
		t.Errorf("persisted auth_method/provider = %q/%q, want oauth/gitlab",
			persisted.AuthMethod, persisted.Provider)
	}
	if persisted.Subject != "gitlab:alice" {
		t.Errorf("persisted subject = %q, want gitlab:alice", persisted.Subject)
	}

	lw := tokenRequest(t, s, http.MethodGet, "/v0/tokens", created.Token, nil)
	if lw.Code != http.StatusOK {
		t.Fatalf("GET /v0/tokens status = %d, want 200:\n%s", lw.Code, lw.Body.String())
	}
	var list struct {
		Items []apiTokenResponse `json:"items"`
	}
	if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Provider != "gitlab" {
		t.Errorf("projection = %+v, want one gitlab-provider token", list.Items)
	}
}

func TestIdentityEndpointAccountParity(t *testing.T) {
	for _, tc := range []struct {
		name, root            string
		accountOK, identityOK bool
	}{
		{"public", "https://api.github.com", true, true},
		{"enterprise", "https://GH.example:8443/api/v3/", true, true},
		{"ipv6", "https://[::1]:443", true, true},
		{"http", "http://forge.example", false, false},
		{"empty", "", false, false},
		{"no_host", "https:///api", false, false},
		{"malformed", "https://[", false, false},
		{"invalid_port", "https://forge.example:x", false, false},
		// Identity additionally requires an unambiguous authority and prefix.
		{"empty_hostname", "https://:443", true, false},
		{"userinfo", "https://user@forge.example", true, false},
		{"empty_port", "https://forge.example:", true, false},
		{"zero_port", "https://forge.example:0", true, false},
		{"noncanonical_port", "https://forge.example:0443", true, false},
		{"port_overflow", "https://forge.example:65536", true, false},
		{"query", "https://forge.example/?x", true, false},
		{"fragment", "https://forge.example/#x", true, false},
		{"escaped_path", "https://forge.example/a%2Fb", true, false},
		{"repeated_slash", "https://forge.example/a//b", true, false},
		{"traversal", "https://forge.example/a/../b", true, false},
		{"residency", "https://api.acme.ghe.com", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseErr := account.ValidateResolvedBaseURL(tc.root)
			_, _, err := identity.IdentityEndpoint(identity.ProviderGitHub, tc.root)
			if (baseErr == nil) != tc.accountOK || (err == nil) != tc.identityOK || err == nil && baseErr != nil {
				t.Fatalf("endpoint policy drift: account %v, identity %v", baseErr, err)
			}
		})
	}
}

const (
	loginSecret      = "synthetic-submitted-marker"
	deploymentSecret = "synthetic-deployment-marker"
)

func loginJSON(t *testing.T, token, scopes string) string {
	t.Helper()
	body := map[string]any{"access_token": token}
	if scopes != "" {
		body["scopes"] = json.RawMessage(scopes)
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type loginDevice struct {
	fakeIdentityProvider
	owner, holder              identity.ForgeUser
	verifications, permissions int
	// strictErr fails only the numbered read. verifyErr fails both.
	strictErr error
}

func newLoginDevice() *loginDevice {
	user := ratificationTestUser()
	return &loginDevice{
		fakeIdentityProvider: fakeIdentityProvider{subject: user.Subject, perm: identity.PermissionAdmin},
		owner:                user, holder: user,
	}
}

func (d *loginDevice) VerifyDeviceIdentity(context.Context, string) (identity.ForgeUser, error) {
	d.verifications++
	if d.strictErr != nil {
		return identity.ForgeUser{}, d.strictErr
	}
	return d.owner, d.verifyErr
}

func (d *loginDevice) PermissionIdentity(context.Context, string, string) (identity.ForgeUser, identity.Permission, error) {
	d.permissions++
	return d.holder, d.perm, d.permErr
}

// Count both issue paths even if a later database check would also refuse.
type loginIssuer struct {
	apitoken.OAuthIssuer
	ordinary, dedicated int
	fail                error
}

func (i *loginIssuer) IssueOAuth(ctx context.Context, subject string, scopes []string, provider string) (*apitoken.Token, error) {
	i.ordinary++
	if i.fail != nil {
		return nil, i.fail
	}
	return i.OAuthIssuer.IssueOAuth(ctx, subject, scopes, provider)
}

func (i *loginIssuer) IssueIdentifiedOAuth(ctx context.Context, user identity.ForgeUser, scopes []string) (*apitoken.Token, error) {
	i.ordinary++
	if i.fail != nil {
		return nil, i.fail
	}
	return i.OAuthIssuer.(apitoken.IdentifiedIssuer).IssueIdentifiedOAuth(ctx, user, scopes)
}

func (i *loginIssuer) IssueRatificationOAuth(ctx context.Context, user identity.ForgeUser) (*apitoken.Token, error) {
	i.dedicated++
	if i.fail != nil {
		return nil, i.fail
	}
	return i.OAuthIssuer.(apitoken.RatificationIssuer).IssueRatificationOAuth(ctx, user)
}

func ratifyConfig(pool *pgxpool.Pool, provider string, idp identity.IdentityProvider, logs *bytes.Buffer) (Config, *loginIssuer) {
	issuer := &loginIssuer{OAuthIssuer: apitoken.NewPostgresRepository(pool).(apitoken.OAuthIssuer)}
	cfg := loginConfig(issuer, nil)
	cfg.IdentityProviders = map[string]identity.IdentityProvider{provider: idp}
	cfg.IdentityDeviceClientIDs = map[string]string{"github": acmeGitHubClientID, "gitlab": acmeGitLabClientID}
	cfg.OperatorRepo = acmeRepo
	cfg.AuditRepo = audit.NewPostgresRepository(pool)
	cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	return cfg, issuer
}

func checkLoginCounts(t *testing.T, pool *pgxpool.Pool, tokens, events int) {
	t.Helper()
	var rows, auditRows int
	err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM api_tokens),
		(SELECT count(*) FROM audit_entries WHERE category IN ('api_token_issued','api_token_revoked'))`).Scan(&rows, &auditRows)
	if err != nil {
		t.Fatal(err)
	}
	if rows != tokens || auditRows != events {
		t.Errorf("committed tokens/events = %d/%d, want %d/%d", rows, auditRows, tokens, events)
	}
}

func rawLogin(s *Server, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/tokens/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

func checkLoginFailure(t *testing.T, w *httptest.ResponseRecorder, status int, code, reason, logs string) {
	t.Helper()
	var env errorEnvelope
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || w.Code != status || env.Error.Code != code {
		t.Errorf("login = %d %q, want %d %q", w.Code, env.Error.Code, status, code)
	}
	if reason != "" {
		if len(env.Error.Details) != 1 || env.Error.Details["reason"] != reason {
			t.Errorf("expected only reason %q", reason)
		}
		ref := env.Error.ErrorRef
		if ref == "" || ref != w.Header().Get("X-Request-ID") || !strings.Contains(logs, "error_ref="+ref) || !strings.Contains(logs, "reason="+reason) {
			t.Error("missing correlated login failure")
		}
	}
	if strings.Contains(logs+w.Body.String(), "unsafe-marker") {
		t.Error("raw cause escaped")
	}
}

func TestTokenLoginRatification_Scopes(t *testing.T) {
	pool := pgtest.NewPool(t)
	defaults := []string{"write:runs", "adr:ratify", "read:runs", "adr:ratify"}
	ordinary := []string{"write:runs", "read:runs"}
	count := 0
	for _, tc := range []struct {
		name, raw     string
		ceiling, want []string
		excess        string
	}{
		{"omitted", "", defaults, ordinary, ""},
		{"null", "null", defaults, ordinary, ""},
		{"empty", "[]", defaults, ordinary, ""},
		{"subset", `["read:runs"]`, defaults, []string{"read:runs"}, ""},
		{"singleton", `["adr:ratify"]`, defaults, []string{"adr:ratify"}, ""},
		{"repeated", `["adr:ratify","adr:ratify"]`, defaults, nil, "adr:ratify"},
		{"mixed", `["adr:ratify","read:runs"]`, defaults, nil, "adr:ratify"},
		{"mixed_reverse", `["read:runs","adr:ratify"]`, defaults, nil, "adr:ratify"},
		{"blank_reserved", `["","adr:ratify"]`, defaults, nil, ""},
		{"blank_unknown", `["","unknown"]`, defaults, nil, ""},
		{"excess", `["read:runs","unknown"]`, defaults, nil, "unknown"},
		{"nil_ceiling", `["adr:ratify"]`, nil, nil, "adr:ratify"},
		{"empty_ceiling", `["adr:ratify"]`, []string{}, nil, "adr:ratify"},
		{"reserved_only", `["adr:ratify"]`, []string{"adr:ratify"}, nil, "adr:ratify"},
		{"ordinary_unwired", `["read:runs"]`, nil, nil, "read:runs"},
		{"omitted_unwired", "", nil, []string{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			device := newLoginDevice()
			cfg, issuer := ratifyConfig(pool, "github", device, &logs)
			cfg.OperatorDefaultScopes = slices.Clone(tc.ceiling)
			const scopedToken = "synthetic"
			w := rawLogin(New(cfg), loginJSON(t, scopedToken, tc.raw))
			if !slices.Equal(cfg.OperatorDefaultScopes, tc.ceiling) {
				t.Error("changed operator defaults")
			}
			if tc.want == nil {
				checkLoginFailure(t, w, 403, "scope_not_allowed", "", logs.String())
				var env errorEnvelope
				if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
					t.Fatal(err)
				}
				if got, present := env.Error.Details["scope"]; !present || got != tc.excess {
					t.Errorf("scope detail = %#v, want %q (see docs/api/v0.{md,openapi.yaml} and server/docs/auth.md)", got, tc.excess)
				}
				if issuer.ordinary+issuer.dedicated+device.verifications+device.permissions+device.verifyCalls+device.permCalls != 0 {
					t.Error("invalid scopes reached login dependencies")
				}
			} else {
				count++
				dedicated := tc.name == "singleton"
				if w.Code != 201 || issuer.ordinary+issuer.dedicated != 1 || (issuer.dedicated == 1) != dedicated {
					t.Errorf("status %d, ordinary/dedicated calls %d/%d", w.Code, issuer.ordinary, issuer.dedicated)
				}
				var created apiTokenCreatedResponse
				var stored []string
				if json.Unmarshal(w.Body.Bytes(), &created) != nil || !slices.Equal(created.Scopes, tc.want) ||
					pool.QueryRow(t.Context(), "SELECT scopes FROM api_tokens WHERE id=$1", created.ID).Scan(&stored) != nil || !slices.Equal(stored, tc.want) {
					t.Errorf("returned or persisted scopes differ from %v (check Config.OperatorDefaultScopes, server/docs/auth.md and docs/api/v0.{md,openapi.yaml})", tc.want)
				}
			}
			checkLoginCounts(t, pool, count, count)
		})
	}
}

func TestCreateToken_ReservedScope(t *testing.T) {
	pool := pgtest.NewPool(t)
	var logs bytes.Buffer
	cfg, _ := ratifyConfig(pool, "github", newLoginDevice(), &logs)
	cfg.OperatorDefaultScopes = []string{"read:runs", "adr:ratify"}
	s := New(cfg)
	for _, tc := range []struct {
		name   string
		parent []string
	}{
		{"reserved", []string{"adr:ratify"}},
		{"mixed", []string{"adr:ratify", "read:runs"}},
		{"cookie", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := Identity{Subject: "github:alice", Scopes: tc.parent}
			kind := "operator_default_scopes"
			if tc.parent != nil {
				id.TokenID = uuid.NewString()
				kind = "token_scopes"
			}
			for _, scopes := range [][]string{{"adr:ratify"}, {"extra", "adr:ratify", "extra", "other"}} {
				w := mintAs(t, s, id, scopes)
				checkLoginFailure(t, w, 403, "scope_escalation_refused", "", logs.String())
				want := []string{"adr:ratify"}
				if len(scopes) > 1 {
					want = []string{"extra", "adr:ratify", "other"}
				}
				if excess, ceiling := mintRefusalDetails(t, w); !slices.Equal(excess, want) || ceiling != kind {
					t.Errorf("excess %v ceiling %q, want %v %q", excess, ceiling, want, kind)
				}
				checkLoginCounts(t, pool, 0, 0)
			}
		})
	}
}

func TestTokenLoginRatification_NoRoutes(t *testing.T) {
	s := New(Config{})
	for _, route := range []string{
		"POST /v0/adr/6355/ratification-challenge",
		"POST /v0/adr/6355/ratification",
		"POST /v0/adr/6355/ratification/apply",
		"GET /v0/adr/6355/ratification",
	} {
		method, path, _ := strings.Cut(route, " ")
		if w := tokenRequest(t, s, method, path, "", nil); w.Code != 404 {
			t.Errorf("%s = %d, want 404", route, w.Code)
		}
	}
}

// TestTokenLogin_AccountNumber: an ordinary sign-in stores the verified number,
// and still works without one when the provider cannot verify it.
func TestTokenLogin_AccountNumber(t *testing.T) {
	user := ratificationTestUser()
	for _, tc := range []struct {
		name   string
		change func(*loginDevice, *Config)
		status int
		bound  bool
	}{
		{"stored", func(*loginDevice, *Config) {}, 201, true},
		{"provider without the capability", func(d *loginDevice, c *Config) {
			c.IdentityProviders["github"] = struct{ identity.IdentityProvider }{d}
		}, 201, false},
		{"unsupported forge root", func(d *loginDevice, _ *Config) { d.strictErr = identity.ErrUnsafeBase }, 201, false},
		{"answer without a number", func(d *loginDevice, _ *Config) { d.strictErr = identity.ErrInvalidForgeUser }, 201, false},
		{"incomplete owner", func(d *loginDevice, _ *Config) { d.owner.UserID = 0 }, 201, false},
		{"padded login", func(d *loginDevice, _ *Config) { d.owner.Subject = "github:  alice  " }, 201, false},
		{"issuer without the capability", func(_ *loginDevice, c *Config) {
			c.APITokenRepo = struct{ apitoken.OAuthIssuer }{c.APITokenRepo.(apitoken.OAuthIssuer)}
		}, 201, false},
		{"token of another client", func(d *loginDevice, _ *Config) { d.strictErr = identity.ErrTokenClientMismatch }, 401, false},
		{"owner of another forge", func(d *loginDevice, _ *Config) {
			d.owner = identity.ForgeUser{Provider: "gitlab", Subject: "gitlab:alice", Host: "forge.example", UserID: 1}
		}, 401, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			var logs bytes.Buffer
			d := newLoginDevice()
			cfg, _ := ratifyConfig(pool, "github", d, &logs)
			tc.change(d, &cfg)
			w := rawLogin(New(cfg), loginJSON(t, loginSecret, `["read:runs"]`))
			if w.Code != tc.status {
				t.Fatalf("login = %d: %s", w.Code, w.Body.String())
			}
			if tc.status != 201 {
				checkLoginCounts(t, pool, 0, 0)
				return
			}
			if strings.Contains(w.Body.String(), "forge_") {
				t.Fatal("the answer names the account number")
			}
			var created apiTokenCreatedResponse
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			host, uid := "", int64(0)
			if tc.bound {
				host, uid = user.Host, user.UserID
			}
			// Without a number the login-only read names the subject.
			if fallback := d.verifyCalls == 1; fallback == (tc.bound || tc.name == "issuer without the capability") || created.Subject != d.subject {
				t.Fatalf("fallback read ran = %v, subject = %q", fallback, created.Subject)
			}
			checkLoginRow(t, pool, created, host, uid)
			checkLoginAudit(t, pool, "api_token_issued", w.Header().Get("X-Request-ID"), "", created, host, uid)
		})
	}
}

type loginTransport func(*http.Request) (*http.Response, error)

func (f loginTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTokenLoginRatification_Refusals(t *testing.T) {
	dedicatedLogin := loginJSON(t, loginSecret, `["adr:ratify"]`)
	pool := pgtest.NewPool(t)
	const (
		invalid      = "token_verification_failed"
		unconfigured = "tokens_unconfigured"
	)
	// Mint-time wrong_host is defence in depth with a stub. The issue's
	// post-issuance evidence is TestRatificationCredential_Recheck/current_wrong_host.
	for _, tc := range []struct {
		name               string
		change             func(*loginDevice, *Config)
		status             int
		code               string
		verify, permission int
	}{
		{"wrong_host", func(d *loginDevice, _ *Config) { d.holder.Host = "other.example:8443" }, 401, invalid, 1, 1},
		{"wrong_port", func(d *loginDevice, _ *Config) { d.holder.Host = "forge.example:443" }, 401, invalid, 1, 1},
		{"wrong_id", func(d *loginDevice, _ *Config) { d.holder.UserID++ }, 401, invalid, 1, 1},
		{"wrong_login", func(d *loginDevice, _ *Config) { d.holder.Subject = "github:alice_emu" }, 401, invalid, 1, 1},
		{"wrong_provider", func(d *loginDevice, _ *Config) { d.holder.Provider = "gitlab" }, 401, invalid, 1, 1},
		{"foreign_holder", func(d *loginDevice, _ *Config) { d.holder.Provider = "gitlab"; d.holder.Subject = "gitlab:Alice_emu" }, 401, invalid, 1, 1},
		{"missing_id", func(d *loginDevice, _ *Config) { d.holder.UserID = 0 }, 401, invalid, 1, 1},
		{"missing_login", func(d *loginDevice, _ *Config) { d.holder.Subject = "" }, 401, invalid, 1, 1},
		{"incomplete_owner", func(d *loginDevice, _ *Config) { d.owner.UserID = 0 }, 401, invalid, 1, 0},
		{"missing_owner_login", func(d *loginDevice, _ *Config) { d.owner.Subject = "github:" }, 401, invalid, 1, 0},
		{"foreign_owner", func(d *loginDevice, _ *Config) { d.owner.Subject = "gitlab:Alice_emu" }, 401, invalid, 1, 0},
		{"selected_provider", func(d *loginDevice, c *Config) {
			c.IdentityProviders = map[string]identity.IdentityProvider{"gitlab": d}
			c.IdentityDeviceClientIDs = map[string]string{"gitlab": "device"}
		}, 401, invalid, 1, 0},
		{"verification_error", func(d *loginDevice, _ *Config) {
			d.verifyErr = fmt.Errorf("verification-unsafe-marker: %w", identity.ErrTokenClientMismatch)
		}, 401, invalid, 1, 0},
		{"permission_error", func(d *loginDevice, _ *Config) {
			d.permErr = fmt.Errorf("holder-unsafe-marker: %w", identity.ErrInvalidForgeUser)
		}, 401, invalid, 1, 1},
		{"permission_root", func(d *loginDevice, _ *Config) { d.permErr = identity.ErrUnsafeBase }, 503, unconfigured, 1, 1},
		{"low_role", func(d *loginDevice, _ *Config) { d.perm = identity.PermissionRead }, 403, "insufficient_permission", 1, 1},
		{"no_repository", func(_ *loginDevice, c *Config) { c.APITokenRepo = nil }, 503, unconfigured, 0, 0},
		{"no_oauth", func(_ *loginDevice, c *Config) { c.APITokenRepo = repoWithoutOAuth{c.APITokenRepo} }, 503, unconfigured, 0, 0},
		{"no_operator_repo", func(_ *loginDevice, c *Config) { c.OperatorRepo = "" }, 503, unconfigured, 0, 0},
		{"no_provider", func(_ *loginDevice, c *Config) { c.IdentityProviders = nil }, 503, unconfigured, 0, 0},
		{"unconfigured", func(d *loginDevice, _ *Config) { d.verifyErr = identity.ErrNotConfigured }, 503, unconfigured, 1, 0},
		{"no_device_capability", func(d *loginDevice, c *Config) {
			c.IdentityProviders["github"] = struct{ identity.IdentityProvider }{d}
		}, 503, unconfigured, 0, 0},
		{"no_issuer_capability", func(_ *loginDevice, c *Config) {
			c.APITokenRepo = struct{ apitoken.OAuthIssuer }{c.APITokenRepo.(apitoken.OAuthIssuer)}
		}, 503, unconfigured, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			d := newLoginDevice()
			cfg, issuer := ratifyConfig(pool, "github", d, &logs)
			tc.change(d, &cfg)
			w := rawLogin(New(cfg), dedicatedLogin)
			checkLoginFailure(t, w, tc.status, tc.code, "", logs.String())
			switch tc.name {
			case "wrong_host", "wrong_id", "selected_provider":
				if !strings.Contains(logs.String(), "repo="+acmeRepo) || !strings.Contains(logs.String(), "reason=identity_mismatch") || strings.Contains(w.Body.String(), "identity_mismatch") {
					t.Error("expected identity_mismatch and repo only in the refusal log (see server/docs/auth.md)")
				}
			case "permission_error":
				if !strings.Contains(logs.String(), "reason=subject_resolution_failed") {
					t.Error("provider refusal misclassified as a mismatch")
				}
			}
			if d.verifications != tc.verify || d.permissions != tc.permission || d.permCalls != 0 || issuer.ordinary+issuer.dedicated != 0 {
				t.Errorf("strict verification/permission = %d/%d, ordinary permission = %d, issue calls = %d/%d", d.verifications, d.permissions, d.permCalls, issuer.ordinary, issuer.dedicated)
			}
			checkLoginCounts(t, pool, 0, 0)
		})
	}

	for name, body := range map[string]string{
		"bad_json":         "{",
		"trailing":         dedicatedLogin + ` {}`,
		"missing_token":    `{"scopes":["adr:ratify"]}`,
		"unknown_field":    `{"unknown":1,` + dedicatedLogin[1:],
		"forge_host":       `{"forge_host":"forge.example",` + dedicatedLogin[1:],
		"forge_user_id":    `{"forge_user_id":123,` + dedicatedLogin[1:],
		"subject":          `{"subject":"github:alice",` + dedicatedLogin[1:],
		"unknown_provider": `{"provider":"other",` + dedicatedLogin[1:],
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			d := newLoginDevice()
			cfg, issuer := ratifyConfig(pool, "github", d, &logs)
			w := rawLogin(New(cfg), body)
			checkLoginFailure(t, w, 400, "validation_failed", "", logs.String())
			if d.verifications+d.permissions+d.permCalls+issuer.ordinary+issuer.dedicated != 0 {
				t.Error("malformed request reached login dependencies")
			}
			checkLoginCounts(t, pool, 0, 0)
		})
	}
	for _, tc := range []struct{ name, root, oauth, remedy string }{
		{"http", "http://forge.example", "http://forge.example", "HTTPS"},
		{"malformed", "https://[", "https://forge.example", "HTTPS"},
		{"residency", "https://api.acme.ghe.com", "https://acme.ghe.com", "HTTPS"},
		{"disagreement", "https://forge.example", "https://other.example", "HTTPS"},
		{"gitlab_http", "http://forge.example", "", "HTTPS"},
		{"github_secret", "https://forge.example", "https://forge.example", "FISHHAWKD_OAUTH_CLIENT_SECRET"},
		{"gitlab_client", "https://forge.example", "", "FISHHAWKD_GITLAB_DEVICE_CLIENT_ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			transport := loginTransport(func(*http.Request) (*http.Response, error) {
				hits++
				return nil, errors.New("unexpected dial")
			})
			var idp identity.IdentityProvider
			provider := "github"
			if tc.oauth == "" {
				provider = "gitlab"
				client := acmeGitLabClientID
				if tc.name == "gitlab_client" {
					client = ""
				}
				idp = identity.NewGitLabIdentityProvider(tc.root, client, nil).(*identity.GitLabIdentityProvider).WithTransport(transport)
			} else {
				secret := acmeGitHubSecret
				if tc.name == "github_secret" {
					secret = ""
				}
				idp = identity.NewGitHubIdentityProvider(acmeGitHubClientID, nil, identity.WithBaseURLs(tc.root, tc.oauth), identity.WithClientSecret(secret)).(*identity.GitHubIdentityProvider).WithTransport(transport)
			}
			var logs bytes.Buffer
			cfg, issuer := ratifyConfig(pool, provider, idp, &logs)
			w := rawLogin(New(cfg), dedicatedLogin)
			checkLoginFailure(t, w, 503, unconfigured, "", logs.String())
			if hits != 0 || issuer.ordinary+issuer.dedicated != 0 || !strings.Contains(w.Body.String(), tc.remedy) || strings.Contains(w.Body.String(), tc.root) {
				t.Errorf("bad deployment config: attempted %d requests or missing safe remedy", hits)
			}
			checkLoginCounts(t, pool, 0, 0)
		})
	}
}

// The TLS fixture accepts only the expected credentials on each leg. The
// transport records every attempt, including any refused before the dial.
type loginForge struct {
	provider, root, fault string
	owner, holder         atomic.Int64
	calls                 []string
	idp                   identity.IdentityProvider
}

const loginUserID int64 = 9007199254740993

func newLoginForge(t *testing.T, provider, fault string) *loginForge {
	t.Helper()
	f := &loginForge{provider: provider, fault: fault}
	f.owner.Store(loginUserID)
	f.holder.Store(loginUserID)
	srv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.root = srv.URL
	transport := loginTransport(func(req *http.Request) (*http.Response, error) {
		f.calls = append(f.calls, req.URL.Path)
		if req.URL.Scheme+"://"+req.URL.Host != srv.URL {
			t.Error("unexpected forge origin")
			return nil, errors.New("refused origin")
		}
		if fault == "transport" && req.URL.Path == f.permissionPath() {
			return nil, errors.New("transport-unsafe-marker")
		}
		return srv.Client().Transport.RoundTrip(req)
	})
	accessor := func(context.Context) (string, error) {
		if fault == "accessor" {
			return "", errors.New("accessor-unsafe-marker")
		}
		return deploymentSecret, nil
	}
	if provider == "github" {
		p := identity.NewGitHubIdentityProvider(acmeGitHubClientID, accessor,
			identity.WithBaseURLs(srv.URL, srv.URL), identity.WithClientSecret(acmeGitHubSecret))
		f.idp = p.(*identity.GitHubIdentityProvider).WithTransport(transport)
	} else {
		p := identity.NewGitLabIdentityProvider(srv.URL, acmeGitLabClientID, accessor)
		f.idp = p.(*identity.GitLabIdentityProvider).WithTransport(transport)
	}
	return f
}

func (f *loginForge) permissionPath() string {
	if f.provider == "github" {
		return "/repos/" + acmeRepo + "/collaborators/alice/permission"
	}
	return "/api/v4/projects/" + acmeRepo + "/members/all"
}

func (f *loginForge) loginPaths() []string {
	if f.provider == "github" {
		return []string{"/applications/" + acmeGitHubClientID + "/token", "/user", f.permissionPath()}
	}
	return []string{"/oauth/token/info", "/api/v4/user", f.permissionPath()}
}

func (f *loginForge) serve(w http.ResponseWriter, r *http.Request) {
	paths := f.loginPaths()
	auth := r.Header.Get("Authorization")
	private := r.Header.Get("PRIVATE-TOKEN")
	github := f.provider == "github"
	switch r.URL.Path {
	case paths[0]:
		if github {
			id, secret, ok := r.BasicAuth()
			var body tokenLoginRequest
			if !ok || id != acmeGitHubClientID || secret != acmeGitHubSecret || r.Method != "POST" ||
				json.NewDecoder(r.Body).Decode(&body) != nil || body.AccessToken != loginSecret {
				w.WriteHeader(401)
				return
			}
			_, _ = fmt.Fprintf(w, `{"app":{"client_id":%q}}`, acmeGitHubClientID)
		} else if auth == "Bearer "+loginSecret && private == "" {
			_, _ = fmt.Fprintf(w, `{"application":{"uid":%q}}`, acmeGitLabClientID)
		} else {
			w.WriteHeader(401)
		}
	case paths[1]:
		if auth != "Bearer "+loginSecret || private != "" || f.fault == "verification" {
			http.Error(w, "verification-unsafe-marker "+loginSecret, http.StatusUnauthorized)
			return
		}
		if github {
			_, _ = fmt.Fprintf(w, `{"login":"alice","id":%d}`, f.owner.Load())
		} else {
			_, _ = fmt.Fprintf(w, `{"username":"alice","id":%d}`, f.owner.Load())
		}
	case paths[2]:
		if github && auth != "Bearer "+deploymentSecret || !github && (private != deploymentSecret || auth != "" || r.URL.Query().Get("query") != "alice") {
			w.WriteHeader(403)
			return
		}
		switch f.fault {
		case "rate":
			w.Header().Set("Retry-After", "30")
			http.Error(w, "rate-unsafe-marker", http.StatusTooManyRequests)
			return
		case "401", "502", "404":
			status, _ := strconv.Atoi(f.fault)
			http.Error(w, "permission-unsafe-marker "+deploymentSecret, status)
			return
		case "invalid":
			_, _ = fmt.Fprint(w, "invalid-unsafe-marker")
			return
		}
		if github {
			_, _ = fmt.Fprintf(w, `{"user":{"login":"alice","id":%d},"role_name":"admin"}`, f.holder.Load())
		} else {
			_, _ = fmt.Fprintf(w, `[{"username":"alice","id":%d,"access_level":50}]`, f.holder.Load())
		}
	default:
		w.WriteHeader(404)
	}
}

func (f *loginForge) current(t *testing.T) identity.ForgeUser {
	t.Helper()
	subject := f.provider + ":alice"
	holder, perm, err := f.idp.(identity.DeviceIdentityProvider).PermissionIdentity(t.Context(), acmeRepo, subject)
	if err != nil || !perm.AtLeast(identity.PermissionWrite) || holder.Subject != subject ||
		holder.Host != strings.TrimPrefix(f.root, "https://") || holder.UserID != f.holder.Load() || holder.Provider != f.provider {
		t.Fatal("expected fresh permission identity")
	}
	return holder
}

func loginBody(provider string, dedicated bool) tokenLoginRequest {
	body := tokenLoginRequest{AccessToken: loginSecret, Provider: provider}
	if dedicated {
		body.Scopes = []string{"adr:ratify"}
	}
	return body
}

func rejectLoginSecrets(t *testing.T, sink string, secrets ...string) {
	t.Helper()
	for _, secret := range append(secrets, "unsafe-marker", loginSecret, deploymentSecret, acmeGitHubSecret) {
		if secret != "" && strings.Contains(sink, secret) {
			t.Error("secret or raw cause reached a login sink")
		}
	}
}

// The audit JSON is decoded into int64, never float64. A rounded user ID
// would conflate two distinct forge accounts.
func checkLoginAudit(t *testing.T, pool *pgxpool.Pool, event, ref, actorToken string, created apiTokenCreatedResponse, host string, uid int64) string {
	t.Helper()
	var payload []byte
	var actor, kind string
	err := pool.QueryRow(t.Context(), `SELECT actor_kind,actor_subject,payload FROM audit_entries
		WHERE category=$1 AND payload->>'token_id'=$2 AND account_id IS NULL AND run_id IS NULL AND entry_hash <> ''`, event, created.ID).Scan(&kind, &actor, &payload)
	if err != nil {
		t.Fatalf("missing committed %s: %v", event, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	if actor != created.Subject || kind != "user" || ref == "" {
		t.Errorf("incorrect %s actor or correlation", event)
	}
	for key, want := range map[string]string{"token_id": created.ID, "actor": actor, "subject": actor, "actor_token_id": actorToken, "request_id": ref} {
		var got string
		if json.Unmarshal(fields[key], &got) != nil || got != want {
			t.Errorf("%s has wrong %s", event, key)
		}
	}
	var scopes []string
	if json.Unmarshal(fields["scopes"], &scopes) != nil || !slices.Equal(scopes, created.Scopes) {
		t.Error("audit scope mismatch")
	}
	if host == "" {
		if fields["forge_host"] != nil || fields["forge_user_id"] != nil {
			t.Errorf("%s unexpectedly carries proof", event)
		}
	} else {
		var gotHost string
		var gotID int64
		if json.Unmarshal(fields["forge_host"], &gotHost) != nil || gotHost != host {
			t.Error("missing or wrong audit forge_host")
		}
		if json.Unmarshal(fields["forge_user_id"], &gotID) != nil || gotID != uid {
			t.Error("missing or wrong audit forge_user_id")
		}
	}
	return string(payload)
}

func checkLoginRow(t *testing.T, pool *pgxpool.Pool, created apiTokenCreatedResponse, host string, uid int64) string {
	t.Helper()
	hash, err := apitoken.HashPlaintext(created.Token)
	if err != nil {
		t.Fatal("201 did not return a usable token")
	}
	var match bool
	var scopes []string
	var dbHost *string
	var dbID *int64
	err = pool.QueryRow(t.Context(), `SELECT token_hash=$2 AND subject=$3 AND provider=$4 AND auth_method='oauth'
		AND account_id IS NULL AND revoked_at IS NULL, scopes,forge_host,forge_user_id FROM api_tokens WHERE id=$1`,
		created.ID, hash, created.Subject, created.Provider).Scan(&match, &scopes, &dbHost, &dbID)
	if err != nil || !match || !slices.Equal(scopes, created.Scopes) {
		t.Fatal("committed token differs from 201")
	}
	if host == "" {
		if dbHost != nil || dbID != nil {
			t.Error("token has a forge binding")
		}
	} else if dbHost == nil || *dbHost != host || dbID == nil || *dbID != uid {
		t.Error("token missing exact forge binding")
	}
	return hash
}

func TestTokenLoginRatification_Postgres(t *testing.T) {
	for _, scenario := range []string{"reused_login_after_issue", "wrong_host_after_issue"} {
		for _, provider := range []string{"github", "gitlab"} {
			t.Run(scenario+"/"+provider, func(t *testing.T) {
				// Exercise both issue orders on each forge.
				dedicatedFirst := scenario == "wrong_host_after_issue"
				pool := pgtest.NewPool(t)
				var logs bytes.Buffer
				f := newLoginForge(t, provider, "")
				cfg, _ := ratifyConfig(pool, provider, f.idp, &logs)
				cfg.APITokenRepo = apitoken.NewPostgresRepository(pool)
				s := New(cfg)
				var secrets []string
				var sinks strings.Builder
				mint := func(dedicated bool) apiTokenCreatedResponse {
					t.Helper()
					f.calls = nil
					w := tokenRequest(t, s, "POST", "/v0/tokens/login", "", loginBody(provider, dedicated))
					if w.Code != 201 || !slices.Equal(f.calls, f.loginPaths()) {
						t.Fatalf("login = %d, forge calls %v", w.Code, f.calls)
					}
					var c apiTokenCreatedResponse
					if json.Unmarshal(w.Body.Bytes(), &c) != nil || c.Provider != provider || c.Subject != provider+":alice" || c.AuthMethod != "oauth" ||
						c.Token == "" || strings.Count(w.Body.String(), c.Token) != 1 || strings.Contains(w.Body.String(), `"forge_`) {
						t.Fatal("bad mint response")
					}
					host, uid, want := strings.TrimPrefix(f.root, "https://"), f.owner.Load(), cfg.OperatorDefaultScopes
					if dedicated {
						want = []string{"adr:ratify"}
					}
					if !slices.Equal(c.Scopes, want) {
						t.Fatalf("mint scopes = %v, want %v", c.Scopes, want)
					}
					hash := checkLoginRow(t, pool, c, host, uid)
					rejectLoginSecrets(t, strings.ReplaceAll(w.Body.String(), c.Token, ""), hash)
					secrets = append(secrets, c.Token, hash)
					sinks.WriteString(checkLoginAudit(t, pool, "api_token_issued", w.Header().Get("X-Request-ID"), "", c, host, uid))
					return c
				}
				var ordinary, dedicated apiTokenCreatedResponse
				if dedicatedFirst {
					dedicated, ordinary = mint(true), mint(false)
				} else {
					ordinary, dedicated = mint(false), mint(true)
				}
				if ordinary.ID == dedicated.ID || ordinary.Token == dedicated.Token {
					t.Fatal("credentials not distinct")
				}
				cfg.APITokenRepo = apitoken.NewPostgresRepository(pool)
				s = New(cfg)
				checkList := func(c apiTokenCreatedResponse, want int, issued ...apiTokenCreatedResponse) {
					t.Helper()
					w := tokenRequest(t, s, "GET", "/v0/tokens", c.Token, nil)
					sinks.WriteString(w.Body.String())
					if w.Code != want {
						t.Errorf("list status = %d, want %d", w.Code, want)
					}
					if want != 200 {
						return
					}
					var list struct {
						Items []apiTokenResponse `json:"items"`
					}
					if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Items) != len(issued) || strings.Contains(w.Body.String(), `"forge_`) ||
						strings.Contains(w.Body.String(), `"token"`) || strings.Contains(w.Body.String(), "token_hash") {
						t.Fatal("unsafe or incomplete token list")
					}
					for _, token := range issued {
						if !slices.ContainsFunc(list.Items, func(item apiTokenResponse) bool {
							return item.ID == token.ID && slices.Equal(item.Scopes, token.Scopes) &&
								item.Subject == c.Subject && item.Provider == provider && item.AuthMethod == "oauth"
						}) {
							t.Error("missing sibling metadata")
						}
					}
				}
				checkList(ordinary, 200, ordinary, dedicated)
				checkList(dedicated, 200, ordinary, dedicated)
				check := func(t *testing.T, c apiTokenCreatedResponse, user identity.ForgeUser, want bool) {
					t.Helper()
					ctx := authenticatedRatificationContext(t, s, &apitoken.Token{ID: uuid.MustParse(c.ID), PlainText: c.Token})
					checkRatification(t, s, ctx, user, want, nil)
				}
				current := f.current(t)
				check(t, ordinary, current, false)
				check(t, dedicated, current, true)
				if scenario == "wrong_host_after_issue" {
					other := newLoginForge(t, provider, "")
					fresh := other.current(t)
					if fresh.Host == current.Host {
						t.Fatal("expected different authority")
					}
					check(t, dedicated, fresh, false)
				} else {
					f.holder.Add(1)
					current = f.current(t)
					check(t, dedicated, current, false)
					f.owner.Store(current.UserID)
				}
				replacement := mint(true)
				if replacement.ID == dedicated.ID {
					t.Error("reused token ID")
				}
				check(t, replacement, current, true)
				w := tokenRequest(t, s, "DELETE", "/v0/tokens/"+dedicated.ID, ordinary.Token, nil)
				if w.Code != 204 {
					t.Fatalf("revoke = %d", w.Code)
				}
				sinks.WriteString(checkLoginAudit(t, pool, "api_token_revoked", w.Header().Get("X-Request-ID"), ordinary.ID, dedicated, "", 0))
				checkList(dedicated, 401)
				checkList(ordinary, 200, ordinary, replacement)
				checkList(replacement, 200, ordinary, replacement)
				checkLoginCounts(t, pool, 3, 4)
				rejectLoginSecrets(t, logs.String()+sinks.String(), secrets...)
			})
		}
	}
}

func TestTokenLoginRatification_Diagnostics(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, provider := range []string{"github", "gitlab"} {
		for _, dedicated := range []bool{false, true} {
			for _, tc := range []struct{ fault, reason string }{
				{"rate", "rate_limited"},
				{"401", "forge_refused_401"},
				{"502", "forge_refused_502"},
				{"transport", "transport_failure"},
				{"accessor", "credential_accessor_failure"},
				{"invalid", "invalid_permission_response"},
				{"unknown", "permission_check_failed"},
				{"postgres", "issuance_failed"},
				{"unavailable", "issuance_failed"},
				{"missing_identity", ""},
				{"404", ""},
			} {
				// Ordinary permission reads need no holder ID.
				if tc.fault == "missing_identity" && !dedicated {
					continue
				}
				t.Run(fmt.Sprintf("%s/dedicated_%t/%s", provider, dedicated, tc.fault), func(t *testing.T) {
					f := newLoginForge(t, provider, tc.fault)
					var logs bytes.Buffer
					cfg, issuer := ratifyConfig(pool, provider, f.idp, &logs)
					wantCalls := f.loginPaths()
					var dbLog string
					switch tc.fault {
					case "accessor":
						wantCalls = wantCalls[:2]
					case "unknown":
						d := newLoginDevice()
						d.owner.Provider = provider
						d.owner.Subject = provider + ":alice"
						d.holder = d.owner
						d.subject = d.owner.Subject
						d.permErr = errors.New("unsafe-marker forge refused 502")
						cfg.IdentityProviders[provider] = d
						wantCalls = nil
					case "postgres":
						issuer.fail = fmt.Errorf("issuer-unsafe-marker: %w", &pgconn.PgError{Code: "23514", ConstraintName: "api_tokens_forge_identity_check",
							Message: "query-unsafe-marker", Detail: "row-unsafe-marker"})
						dbLog = "sqlstate=23514 constraint=api_tokens_forge_identity_check"
					case "unavailable":
						issuer.fail = errors.New("database-unsafe-marker")
						dbLog = "database=database_unavailable"
					case "missing_identity":
						f.holder.Store(0)
					}
					w := tokenRequest(t, New(cfg), "POST", "/v0/tokens/login", "", loginBody(provider, dedicated))
					if !slices.Equal(f.calls, wantCalls) {
						t.Errorf("forge calls %v, want %v", f.calls, wantCalls)
					}
					if tc.reason == "" {
						if dedicated {
							checkLoginFailure(t, w, 401, "token_verification_failed", "", logs.String())
						} else {
							checkLoginFailure(t, w, 403, "insufficient_permission", "", logs.String())
						}
					} else {
						checkLoginFailure(t, w, 500, "internal_error", tc.reason, logs.String())
						ref := w.Header().Get("X-Request-ID")
						detail := "provider=" + provider + " repo=" + acmeRepo + " reason=" + tc.reason + " error_ref=" + ref
						if !strings.Contains(logs.String(), detail) || !strings.Contains(logs.String(), dbLog) ||
							strings.Contains(w.Body.String(), "23514") || strings.Contains(w.Body.String(), "api_tokens_forge_identity_check") ||
							strings.Contains(w.Body.String(), "database_unavailable") {
							t.Error("expected correlated provider and repo with database detail confined to logs")
						}
					}
					wantIssue := 0
					if dbLog != "" {
						wantIssue = 1
					}
					if issuer.ordinary+issuer.dedicated != wantIssue {
						t.Error("unexpected issue attempts")
					}
					rejectLoginSecrets(t, logs.String()+w.Body.String())
					checkLoginCounts(t, pool, 0, 0)
				})
			}
		}
	}
	for _, tc := range []struct {
		code int
		want string
	}{{299, "permission_check_failed"}, {300, "forge_refused_300"}, {599, "forge_refused_599"}, {600, "permission_check_failed"}} {
		status := &identity.ForgeStatusError{StatusCode: tc.code}
		if got := permissionFailureReason(status); got != tc.want {
			t.Errorf("status %d reason %q, want %q", tc.code, got, tc.want)
		}
		if got := permissionFailureReason(errors.Join(status, identity.ErrRateLimited)); got != "rate_limited" {
			t.Error("rate limit lost precedence")
		}
	}
}

type failingLoginAudit struct {
	audit.Repository
	err error
}

func (a failingLoginAudit) AppendGlobalChained(context.Context, audit.GlobalChainAppendParams) (*audit.Entry, error) {
	return nil, a.err
}

func TestLogTokenEvent_AppendFailure(t *testing.T) {
	for _, tc := range []struct{ name, event, actorToken string }{
		{"issue", "api_token_issued", ""},
		{"child", "api_token_issued", uuid.NewString()},
		{"revoke", "api_token_revoked", uuid.NewString()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cause := &pgconn.PgError{Code: "23514", ConstraintName: "audit_check", Message: "unsafe-marker", Detail: "unsafe-marker"}
			s := &Server{cfg: Config{Logger: slog.New(slog.NewTextHandler(&logs, nil)), AuditRepo: failingLoginAudit{err: fmt.Errorf("unsafe-marker: %w", cause)}}}
			tok := &apitoken.Token{ID: uuid.New()}
			s.logTokenEvent(httptest.NewRequest("POST", "/", nil), tc.event, tok, Identity{TokenID: tc.actorToken})
			if !strings.Contains(logs.String(), "event="+tc.event+" token_id="+tok.ID.String()) || !strings.Contains(logs.String(), "sqlstate=23514 constraint=audit_check") {
				t.Error("missing safe audit append diagnostic")
			}
			rejectLoginSecrets(t, logs.String())
		})
	}
}

func TestTokenLoginRatification_Redaction(t *testing.T) {
	dedicatedLogin := loginJSON(t, loginSecret, `["adr:ratify"]`)
	pool := pgtest.NewPool(t)
	var logs bytes.Buffer
	for _, fault := range []string{"verification", "502", "issuer"} {
		f := newLoginForge(t, "github", fault)
		cfg, issuer := ratifyConfig(pool, "github", f.idp, &logs)
		status, code, reason := 500, "internal_error", "forge_refused_502"
		switch fault {
		case "verification":
			status, code, reason = 401, "token_verification_failed", ""
		case "issuer":
			issuer.fail = errors.New("issuer-unsafe-marker")
			reason = "issuance_failed"
		}
		w := rawLogin(New(cfg), dedicatedLogin)
		checkLoginFailure(t, w, status, code, reason, logs.String())
		rejectLoginSecrets(t, logs.String()+w.Body.String())
		checkLoginCounts(t, pool, 0, 0)
	}
	f := newLoginForge(t, "github", "")
	cfg, _ := ratifyConfig(pool, "github", f.idp, &logs)
	s := New(cfg)
	w := rawLogin(s, dedicatedLogin)
	var c apiTokenCreatedResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &c) != nil || c.Token == "" || strings.Count(w.Body.String(), c.Token) != 1 {
		t.Fatal("expected single delivery")
	}
	host := strings.TrimPrefix(f.root, "https://")
	hash := checkLoginRow(t, pool, c, host, loginUserID)
	sinks := strings.ReplaceAll(w.Body.String(), c.Token, "")
	sinks += checkLoginAudit(t, pool, "api_token_issued", w.Header().Get("X-Request-ID"), "", c, host, loginUserID)
	list := tokenRequest(t, s, "GET", "/v0/tokens", c.Token, nil)
	if list.Code != 200 {
		t.Fatalf("list = %d", list.Code)
	}
	sinks += list.Body.String()
	del := tokenRequest(t, s, "DELETE", "/v0/tokens/"+c.ID, c.Token, nil)
	if del.Code != 204 {
		t.Fatalf("delete = %d", del.Code)
	}
	sinks += checkLoginAudit(t, pool, "api_token_revoked", del.Header().Get("X-Request-ID"), c.ID, c, "", 0)
	checkLoginCounts(t, pool, 1, 2)

	sinks += logs.String()
	logs.Reset()
	cfg.AuditRepo = failingLoginAudit{cfg.AuditRepo, errors.New("audit-unsafe-marker")}
	w = rawLogin(New(cfg), dedicatedLogin)
	var second apiTokenCreatedResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &second) != nil || !strings.Contains(logs.String(), "level=WARN msg=\"audit append failed for token event\" event=api_token_issued token_id="+second.ID) ||
		!strings.Contains(logs.String(), "database=database_unavailable") {
		t.Fatal("audit append failure must warn and preserve issuance")
	}
	secondHash := checkLoginRow(t, pool, second, host, loginUserID)
	checkLoginCounts(t, pool, 2, 2)
	rejectLoginSecrets(t, sinks+logs.String()+strings.ReplaceAll(w.Body.String(), second.Token, ""), c.Token, hash, second.Token, secondHash)
}
