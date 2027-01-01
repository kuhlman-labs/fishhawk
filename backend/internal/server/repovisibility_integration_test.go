package server

// repovisibility_integration_test.go is the CROSS-BOUNDARY test for repo-scoped
// in-workspace visibility (ADR-057 Amendment A2, E44.10 / #2071).
//
// Why it exists as its own file: scope.files for this change spans persistence
// (migration 0059 + repoacl/db), a domain package (repoacl), the server authz
// seam (repovisibility.go), and five HTTP handlers. Every layer's unit tests
// can pass while the seam between them fails open — a mirror that answers
// correctly but is never consulted, a filter resolved but never applied, a
// subject keyed one way when written and another when read. So this drives
// REAL HTTP requests through the REAL handlers against a REAL Postgres-backed
// mirror, a REAL account-role store, and a fake forge.
//
// It also pins the honest boundary of the change: migration 0057's RLS
// policies are inert under the superuser test role, so the filtering asserted
// here is entirely the handler-side filter's doing. That is the point — it
// passes with RLS bypassed and would fail if the handler filter regressed.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	authpkg "github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/refinement"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repoacl"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const (
	visibleRepo = "acme/visible"
	hiddenRepo  = "acme/hidden"
)

// fakeForge is the identity.IdentityProvider slice the mirror consumes. alice
// holds read on acme/visible only; everyone else holds nothing. Calls are
// counted so the cross-forge case can assert ZERO forge traffic.
type fakeForge struct {
	calls int
}

func (f *fakeForge) PermissionLevel(_ context.Context, repo, subject string) (identity.Permission, error) {
	f.calls++
	if subject == "alice" && repo == visibleRepo {
		return identity.PermissionRead, nil
	}
	return identity.PermissionNone, nil
}

// visibilityFixture is the fully-wired stack plus the ids the assertions need.
type visibilityFixture struct {
	srv       *Server
	forge     *fakeForge
	accountID uuid.UUID
	visRun    uuid.UUID
	hidRun    uuid.UUID
	visCamp   uuid.UUID
	hidCamp   uuid.UUID
	hidSess   uuid.UUID
	// alice / bob are REAL session cookies minted through the real auth
	// repository, so requests traverse the real bearerAuth middleware rather
	// than an injected context identity — the middleware is part of the seam
	// under test.
	alice *http.Cookie
	bob   *http.Cookie
}

func newVisibilityFixture(t *testing.T) *visibilityFixture {
	t.Helper()
	ctx := context.Background()
	// The paired TLS callback supplies the real admission links. Alice is
	// filtered and Bob bypasses the mirror through his own admin grant.
	browser := newCaptainHTTP(t)
	pool, accountID := browser.pool, browser.account
	roleExec(t, browser, "UPDATE accounts SET account_key='acme' WHERE id=$1", accountID)
	roleExec(t, browser, "UPDATE account_members SET role='admin' WHERE member_ref='bob'")

	runRepo := runpkg.NewPostgresRepository(pool)
	campRepo := campaign.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)
	refineRepo := refinement.NewPostgresRepository(pool)

	newRun := func(repo string) uuid.UUID {
		t.Helper()
		r, err := runRepo.CreateRun(ctx, runpkg.CreateRunParams{
			Repo:          repo,
			WorkflowID:    "feature_change",
			WorkflowSHA:   "deadbeef",
			TriggerSource: runpkg.TriggerCLI,
		})
		if err != nil {
			t.Fatalf("create run %s: %v", repo, err)
		}
		return r.ID
	}
	visRun, hidRun := newRun(visibleRepo), newRun(hiddenRepo)

	newCampaign := func(repo, epic string) uuid.UUID {
		t.Helper()
		c, err := campRepo.CreateCampaign(ctx, campaign.CreateCampaignParams{
			Repo: repo, EpicRef: epic, PausePolicy: campaign.PausePolicyPauseCampaign,
		})
		if err != nil {
			t.Fatalf("create campaign %s: %v", repo, err)
		}
		return c.ID
	}
	visCamp, hidCamp := newCampaign(visibleRepo, "#1"), newCampaign(hiddenRepo, "#2")

	// One audit entry per run, plus one GLOBAL-CHAIN entry (no run) — the
	// admin-only case.
	for _, id := range []uuid.UUID{visRun, hidRun} {
		if _, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID: id, Category: "run_created", Payload: json.RawMessage(`{}`),
		}); err != nil {
			t.Fatalf("append run audit: %v", err)
		}
	}
	if _, err := auditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Category: "installation_token_issued", Payload: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("append global audit: %v", err)
	}

	// A refinement session filed against the HIDDEN repo (binding condition 5:
	// refinement gates on its own field, not the run-scoped middleware path).
	hidSess := uuid.New()
	draft, err := refineRepo.CreateDraft(ctx, refinement.CreateParams{
		SessionID: hidSess,
		Brief:     "stand up X",
		Draft:     refinementValidDraft(),
		Model:     "test",
		Origin:    refinement.OriginBrief,
	})
	if err != nil {
		t.Fatalf("create refinement draft: %v", err)
	}
	if _, err := refineRepo.CreateFilingSession(ctx, refinement.FilingSessionParams{
		DraftID: draft.ID, SessionID: hidSess, Repo: hiddenRepo,
	}); err != nil {
		t.Fatalf("create filing session: %v", err)
	}

	forge := &fakeForge{}
	authRepo := authpkg.NewPostgresRepository(pool)
	srv := New(Config{
		Addr:           "127.0.0.1:0",
		AuthRepo:       authRepo,
		RunRepo:        runRepo,
		CampaignRepo:   campRepo,
		AuditRepo:      auditRepo,
		RefinementRepo: refineRepo,
		AccountRoles:   account.NewStore(accountdb.New(pool)),
		RepoProviders:  account.NewResolver(accountdb.New(pool)),
		// The REAL mirror over the REAL Postgres store — this is the seam the
		// per-layer units cannot cover.
		RepoVisibility: repoacl.NewMirror(repoacl.NewPostgresStore(pool), forge, repoacl.DefaultTTL, nil),
	})

	signIn := func(code string) *http.Cookie {
		return &http.Cookie{Name: authpkg.SessionCookieName, Value: browser.login(t, code).session}
	}

	return &visibilityFixture{
		srv: srv, forge: forge, accountID: accountID,
		visRun: visRun, hidRun: hidRun,
		visCamp: visCamp, hidCamp: hidCamp, hidSess: hidSess,
		alice: signIn("a"), bob: signIn("b"),
	}
}

// get drives one GET through the REAL router + middleware chain carrying a
// real session cookie. The router owns path values, so nothing is injected.
func (f *visibilityFixture) get(t *testing.T, target string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

// getAs injects a cross-forge caller into this GitHub-only fixture.
func (f *visibilityFixture) getAs(t *testing.T, target string, id Identity, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := withIdentity(httptest.NewRequest(http.MethodGet, target, nil), id)
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

// decodeItems asserts the response IS a successful list page before reading it.
// Without the status check an empty-items assertion is vacuous: a 403/500/503
// error envelope carries no "items" key, so it decodes to a nil slice and every
// "want none" case passes on a failed request (as does a zero-forge-call
// assertion, since a request that errors early never reaches the forge).
func decodeItems(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a filtered list page must succeed):\n%s", w.Code, w.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return body.Items
}

func repoField(items []map[string]any) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if r, ok := it["repo"].(string); ok {
			out = append(out, r)
		}
	}
	return out
}

// TestRepoVisibility_Integration_MemberSeesOnlyGrantedRepo is the primary
// cross-layer assertion: one cookie session, real handlers, real mirror, and a
// forge that grants read on exactly one of two repos.
func TestRepoVisibility_Integration_MemberSeesOnlyGrantedRepo(t *testing.T) {
	f := newVisibilityFixture(t)
	alice := f.alice

	t.Run("runs list", func(t *testing.T) {
		items := decodeItems(t, f.get(t, "/v0/runs", alice))
		if got := repoField(items); len(got) != 1 || got[0] != visibleRepo {
			t.Errorf("runs = %v, want only [%s]", got, visibleRepo)
		}
	})

	t.Run("campaigns list", func(t *testing.T) {
		items := decodeItems(t, f.get(t, "/v0/campaigns", alice))
		if got := repoField(items); len(got) != 1 || got[0] != visibleRepo {
			t.Errorf("campaigns = %v, want only [%s]", got, visibleRepo)
		}
	})

	t.Run("audit feed drops the hidden run AND the global chain", func(t *testing.T) {
		items := decodeItems(t, f.get(t, "/v0/audit", alice))
		if len(items) != 1 {
			t.Fatalf("audit items = %d, want 1 (visible run only)", len(items))
		}
		if items[0]["run_id"] != f.visRun.String() {
			t.Errorf("audit run_id = %v, want the visible run %s", items[0]["run_id"], f.visRun)
		}
	})

	// Binding condition (3): POINT reads 403 repo_forbidden, they do not merely
	// filter away.
	t.Run("point reads 403 repo_forbidden", func(t *testing.T) {
		cases := []struct {
			name, target string
		}{
			{"run", "/v0/runs/" + f.hidRun.String()},
			{"campaign", "/v0/campaigns/" + f.hidCamp.String()},
			{"refinement session", "/v0/refinement/sessions/" + f.hidSess.String()},
			// Onboarding readiness point read (#1512): the repo is a query
			// param, not a path value, but it inherits the same 403 contract.
			{"onboarding readiness", "/v0/onboarding/readiness?repo=" + url.QueryEscape(hiddenRepo)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				w := f.get(t, tc.target, alice)
				if w.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
				}
				var body struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				if body.Error.Code != "repo_forbidden" {
					t.Errorf("error code = %q, want repo_forbidden (body: %s)", body.Error.Code, w.Body.String())
				}
			})
		}
	})

	t.Run("visible point reads still 200", func(t *testing.T) {
		w := f.get(t, "/v0/runs/"+f.visRun.String(), alice)
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 on the granted repo:\n%s", w.Code, w.Body.String())
		}
	})

	// Onboarding readiness on the GRANTED repo is admitted. The fixture wires
	// no Config.GitHub, so the handler takes its nil-GitHub branch (App.Reason
	// set, Spec cascaded to unavailable) and returns a hard 200 — the same
	// branch TestOnboardingReadiness_GitHubUnconfigured pins. Re-confirmed by
	// reading onboarding.go at the s.cfg.GitHub == nil branch.
	t.Run("visible onboarding readiness is admitted (200)", func(t *testing.T) {
		w := f.get(t, "/v0/onboarding/readiness?repo="+url.QueryEscape(visibleRepo), alice)
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 on the granted repo:\n%s", w.Code, w.Body.String())
		}
	})
}

// TestRepoVisibility_Integration_AdminSeesEverything is the mode (f) bypass
// across ALL the surfaces — lists, the audit feed's global chain, point reads,
// and refinement (binding condition 3's admin criterion).
func TestRepoVisibility_Integration_AdminSeesEverything(t *testing.T) {
	f := newVisibilityFixture(t)
	bob := f.bob

	if got := repoField(decodeItems(t, f.get(t, "/v0/runs", bob))); len(got) != 2 {
		t.Errorf("admin runs = %v, want both repos", got)
	}
	if got := repoField(decodeItems(t, f.get(t, "/v0/campaigns", bob))); len(got) != 2 {
		t.Errorf("admin campaigns = %v, want both repos", got)
	}
	if got := decodeItems(t, f.get(t, "/v0/audit", bob)); len(got) != 3 {
		t.Errorf("admin audit items = %d, want 3 (both runs + the global-chain entry)", len(got))
	}
	if w := f.get(t, "/v0/runs/"+f.hidRun.String(), bob); w.Code != http.StatusOK {
		t.Errorf("admin run point read = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Binding condition (5): refinement is the one surface the shared
	// middleware seam does NOT cover, so assert the admin bypass reaches it.
	if w := f.get(t, "/v0/refinement/sessions/"+f.hidSess.String(), bob); w.Code != http.StatusOK {
		t.Errorf("admin refinement read = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// Onboarding readiness (#1512) is the same handler-resolved gate: an admin
	// cookie session is admitted on the hidden repo (200, nil-GitHub branch).
	if w := f.get(t, "/v0/onboarding/readiness?repo="+url.QueryEscape(hiddenRepo), bob); w.Code != http.StatusOK {
		t.Errorf("admin onboarding readiness = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if f.forge.calls != 0 {
		t.Errorf("admin bypass made %d forge calls, want 0", f.forge.calls)
	}
}

// TestRepoVisibility_Integration_CrossForgeDefaultDeny is mode (e) end to end: a
// session whose subject provider differs from the rows' forge sees NOTHING, and
// the forge is never asked — a GitHub-only login must not spend rate limit
// asking GitHub about a GitLab row, nor vice versa.
func TestRepoVisibility_Integration_CrossForgeDefaultDeny(t *testing.T) {
	f := newVisibilityFixture(t)
	// A gitlab-provider session. Its account_members row is keyed on the
	// github provider, so it resolves to no role — a filtered caller. The rows
	// belong to a github-provider account, so every one is cross-forge.
	gl := Identity{
		Subject:   "gitlab:alice",
		UserID:    uuid.NewString(),
		SessionID: uuid.NewString(),
		AccountID: f.accountID.String(),
	}

	if got := repoField(decodeItems(t, f.getAs(t, "/v0/runs", gl, f.srv.handleListRuns))); len(got) != 0 {
		t.Errorf("cross-forge runs = %v, want none", got)
	}
	if got := repoField(decodeItems(t, f.getAs(t, "/v0/campaigns", gl, f.srv.handleListCampaigns))); len(got) != 0 {
		t.Errorf("cross-forge campaigns = %v, want none", got)
	}
	if got := decodeItems(t, f.getAs(t, "/v0/audit", gl, f.srv.handleListGlobalAudit)); len(got) != 0 {
		t.Errorf("cross-forge audit items = %d, want 0", len(got))
	}
	if f.forge.calls != 0 {
		t.Errorf("cross-forge deny made %d forge calls, want 0", f.forge.calls)
	}
}

// TestRepoVisibility_Integration_MirrorMemoizesAcrossRequests proves the
// persistence layer is actually load-bearing: the SECOND request for the same
// (subject, repo) is served from the mirrored row rather than re-asking the
// forge. A mirror that wrote nothing, or keyed writes and reads differently,
// fails here while every in-memory unit test still passes.
func TestRepoVisibility_Integration_MirrorMemoizesAcrossRequests(t *testing.T) {
	f := newVisibilityFixture(t)
	alice := f.alice

	f.get(t, "/v0/runs", alice)
	after := f.forge.calls
	if after == 0 {
		t.Fatal("first request made no forge call; the mirror never resolved anything")
	}
	f.get(t, "/v0/runs", alice)
	if f.forge.calls != after {
		t.Errorf("forge calls grew %d → %d across requests; the mirrored rows are not being read back",
			after, f.forge.calls)
	}
}

func roleExec(t *testing.T, f *captainHTTP, query string, args ...any) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), query, args...)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("role fixture %s: %v (%v)", query, err, tag)
	}
}

type roleHTTP struct {
	*captainHTTP
	runID string
}

func newRoleHTTP(t *testing.T, role string) *roleHTTP {
	t.Helper()
	f := newCaptainHTTP(t)
	roleExec(t, f, "UPDATE accounts SET account_key='acme' WHERE id=$1", f.account)
	roleExec(t, f, "UPDATE account_members SET role=$1, forge_host=$2, forge_user_id=71 WHERE member_ref='alice'", role, f.host)
	runID := uuid.NewString()
	roleExec(t, f, `INSERT INTO runs (id,account_id,repo,workflow_id,workflow_sha,trigger_source,state,runner_kind)
		VALUES ($1,$2,$3,'feature_change','sha','cli','succeeded','local')`, runID, f.account, hiddenRepo)
	f.srv.cfg.RepoProviders = account.NewResolver(accountdb.New(f.pool))
	f.srv.cfg.RepoVisibility = repoacl.NewMirror(repoacl.NewPostgresStore(f.pool), &fakeForge{}, repoacl.DefaultTTL, nil)
	f.srv.cfg.AllStopStore = allstop.NewStore(f.pool)
	return &roleHTTP{captainHTTP: f, runID: runID}
}

const hiddenStatus = "/v0/all-stop?repo=" + hiddenRepo

// Use the router for reads and the same authentication, CSRF and account
// wrappers around a harmless write sentinel. Check both status and dispatch.
func (f *roleHTTP) check(t *testing.T, c captainClient, path string, want int, code string) {
	t.Helper()
	h := f.srv.Handler()
	method := http.MethodGet
	reached := false
	write := path == "admin" || path == "member"
	if write {
		method = http.MethodPost
		tier := adminWrite
		if path == "member" {
			tier = memberWrite
		}
		path = "/v0/runs/" + f.runID + "/sentinel"
		h = f.srv.bearerAuth(f.srv.cfg.APITokenRepo, nil, f.srv.cfg.AuthRepo)(
			f.srv.csrf(f.srv.requireRunAccount(tier, nextReached(&reached))))
	}
	req := httptest.NewRequest(method, path, nil)
	req.SetPathValue("run_id", f.runID)
	if c.session != "" {
		req.AddCookie(&http.Cookie{Name: authpkg.SessionCookieName, Value: c.session})
		req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: c.csrf})
		req.Header.Set(CSRFHeaderName, c.csrf)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var body struct{ Error struct{ Code string } }
	if code != "" {
		_ = json.Unmarshal(w.Body.Bytes(), &body)
	}
	if w.Code != want || body.Error.Code != code || reached != (write && want == 200) {
		t.Errorf("%s %s = %d %q reached=%t, want %d %q. If the role contract changed, update "+
			"middleware.go, server.go Config.AccountRoles, fishhawkd/serve.go, server/docs/auth.md and docs/deploy/self-hosted.md",
			method, path, w.Code, body.Error.Code, reached, want, code)
	}
}

func (f *roleHTTP) checkTier(t *testing.T, c captainClient, admin bool) {
	t.Helper()
	f.check(t, c, "/v0/auth/me", 200, "")
	f.check(t, c, "member", 200, "")
	if admin {
		f.check(t, c, hiddenStatus, 200, "")
		f.check(t, c, "admin", 200, "")
	} else {
		f.check(t, c, hiddenStatus, 403, "repo_forbidden")
		f.check(t, c, "admin", 403, "insufficient_role")
	}
}

func TestSessionGrantRole_Postgres(t *testing.T) {
	for _, name := range []string{"legacy-hidden-stop", "observed-legacy", "promote"} {
		t.Run(name, func(t *testing.T) {
			role := account.RoleAdmin
			if name == "promote" {
				role = account.RoleMember
			}
			f := newRoleHTTP(t, role)
			old := f.login(t, "a")
			hash, err := authpkg.HashPlaintext(old.session)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "legacy-hidden-stop":
				roleExec(t, f.captainHTTP, `UPDATE sessions SET admitted_grant_id=NULL,
					forge_host=NULL, forge_subject=NULL, forge_user_id=NULL WHERE token_hash=$1`, hash)
			case "observed-legacy":
				// Keep an exact observation on a pre-deploy cookie. Only the
				// link distinguishes it from a new admin session.
				roleExec(t, f.captainHTTP, `UPDATE sessions SET admitted_grant_id=NULL
					WHERE token_hash=$1 AND forge_host=$2 AND forge_subject='github:alice' AND forge_user_id=71`, hash, f.host)
			case "promote":
				f.checkTier(t, old, false)
				roleExec(t, f.captainHTTP, "UPDATE account_members SET role='admin' WHERE member_ref='alice'")
			}
			f.checkTier(t, old, false)
			f.checkTier(t, f.login(t, "a"), true)
			f.checkTier(t, old, false)
		})
	}
	t.Run("admin-write", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleAdmin)
		c := f.login(t, "a")
		f.checkTier(t, c, true)
		f.checkTier(t, f.login(t, "b"), false)
	})
	t.Run("enroll-linked-admin", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleAdmin)
		roleExec(t, f.captainHTTP, "UPDATE account_members SET forge_host=NULL,forge_user_id=NULL WHERE member_ref='alice'")
		old := f.login(t, "a")
		f.checkTier(t, old, true)
		r := account.MemberChange{Action: account.MemberEnroll, Authority: f.host,
			MemberSelection: account.MemberSelection{Provider: "github", AccountKey: "acme", MemberRef: "alice"},
			Proof:           identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: f.host, UserID: 71}}
		if err := f.pool.QueryRow(t.Context(), "SELECT id,grant_revision FROM account_members WHERE account_id=$1 AND member_ref='alice'", f.account).Scan(&r.GrantID, &r.Revision); err != nil {
			t.Fatal(err)
		}
		if _, err := account.ChangeMember(t.Context(), accountdb.New(f.pool), r); err != nil {
			t.Fatal(err)
		}
		f.checkTier(t, old, false)
		f.checkTier(t, f.login(t, "a"), true)
		f.checkTier(t, old, false)
	})
	t.Run("linked-unbound", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleAdmin)
		roleExec(t, f.captainHTTP, "UPDATE account_members SET forge_host=NULL,forge_user_id=NULL WHERE member_ref='alice'")
		f.checkTier(t, f.login(t, "legacy"), true)
	})
	t.Run("unwired-roles", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleMember)
		c := f.login(t, "a")
		f.srv.cfg.AccountRoles = nil
		f.checkTier(t, c, false)
	})
	t.Run("rename", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleMember)
		// The new name is also an admin slot, already live before issuance.
		roleExec(t, f.captainHTTP, "UPDATE account_members SET role='admin' WHERE member_ref='bob'")
		c := f.login(t, "a")
		roleExec(t, f.captainHTTP, "UPDATE users SET github_login='bob' WHERE github_user_id=71")
		f.checkTier(t, c, false)
	})
	t.Run("recycled-login", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleAdmin)
		c := f.login(t, "a")
		// Keep the exact link and freshness. A different numeric holder
		// behind the same login invalidates the cookie's verified evidence.
		roleExec(t, f.captainHTTP, "UPDATE users SET github_user_id=93 WHERE github_login='alice'")
		f.checkTier(t, c, false)
	})
	t.Run("tenant-fault", func(t *testing.T) {
		for name, value := range map[string]string{"missing": "NULL", "wrong": "gen_random_uuid()"} {
			t.Run(name, func(t *testing.T) {
				f := newRoleHTTP(t, account.RoleAdmin)
				c := f.login(t, "a")
				f.checkTier(t, c, true)
				// Limit the broken readback to the role pool. Authentication,
				// run resolution and the status store all remain healthy.
				_, err := f.pool.Exec(t.Context(), "CREATE FUNCTION public.current_setting(text,boolean) RETURNS text LANGUAGE SQL AS $$ SELECT "+value+"::text $$")
				if err != nil {
					t.Fatal(err)
				}
				cfg := f.pool.Config()
				cfg.ConnConfig.RuntimeParams["search_path"] = "public,pg_catalog"
				pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(pool.Close)
				f.srv.cfg.AccountRoles = account.NewStore(accountdb.New(pool))
				f.check(t, c, hiddenStatus, 503, "service_unavailable")
				f.check(t, c, "admin", 503, "service_unavailable")
				f.check(t, c, "member", 503, "service_unavailable")
			})
		}
	})
	t.Run("bearer", func(t *testing.T) {
		f := newRoleHTTP(t, account.RoleMember)
		tok, err := f.srv.cfg.APITokenRepo.IssueForAccount(t.Context(), "github:alice", []string{"read:runs"}, f.account.String())
		if err != nil {
			t.Fatal(err)
		}
		f.srv.cfg.AccountRoles = account.NewStore(nil)
		c := captainClient{bearer: tok.PlainText}
		f.check(t, c, hiddenStatus, 200, "")
		f.check(t, c, "admin", 200, "")
	})
	t.Run("cookie-evidence", testRoleCookieEvidence)
}

func testRoleCookieEvidence(t *testing.T) {
	f := newRoleHTTP(t, account.RoleAdmin)
	c := f.login(t, "a")
	u, sess, err := f.srv.cfg.AuthRepo.Authenticate(t.Context(), c.session)
	if err != nil {
		t.Fatal(err)
	}
	want := account.CookieEvidence{SessionID: uuid.MustParse(sess.ID), UserID: uuid.MustParse(u.ID), AccountID: f.account,
		ForgeUser: identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: f.host, UserID: 71}}
	bearer := f.bearer(t, "alice")
	mcp := &stubMCPAuthenticator{token: &mcptoken.Token{ID: uuid.New(), RunID: uuid.MustParse(f.runID)}}
	capture := func(t *testing.T, parent context.Context, sessions sessionAuthenticator, token string) context.Context {
		t.Helper()
		var ctx context.Context
		h := f.srv.bearerAuth(f.srv.cfg.APITokenRepo, mcp, sessions)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() }))
		r := httptest.NewRequestWithContext(parent, "GET", "/", nil)
		if sessions != nil {
			r.AddCookie(&http.Cookie{Name: authpkg.SessionCookieName, Value: c.session})
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || ctx == nil {
			t.Fatalf("capture status = %d", w.Code)
		}
		return ctx
	}
	ctx := capture(t, t.Context(), f.srv.cfg.AuthRepo, bearer.bearer)
	if got := account.CookieEvidenceFrom(ctx); got != want {
		t.Fatalf("winning cookie evidence = %+v, want %+v", got, want)
	}
	empty := func(t *testing.T, ctx context.Context) {
		t.Helper()
		if got := account.CookieEvidenceFrom(ctx); got != (account.CookieEvidence{}) {
			t.Errorf("inherited browser evidence %+v", got)
		}
	}
	for name, token := range map[string]string{"bearer": bearer.bearer, "mcp": mcptoken.TokenPrefix + "test", "anonymous": ""} {
		t.Run(name, func(t *testing.T) {
			next := capture(t, ctx, nil, token)
			id := IdentityFrom(next)
			if id.IsAnonymous() != (token == "") || (token != "" && id.TokenID == "") {
				t.Fatalf("unexpected principal %+v", id)
			}
			empty(t, next)
		})
	}
	for _, name := range []string{"subject", "session", "user", "account", "binding", "token", "observation"} {
		t.Run("substituted-"+name, func(t *testing.T) {
			id := IdentityFrom(ctx)
			switch name {
			case "subject":
				id.Subject = "github:bob"
			case "session":
				id.SessionID = uuid.NewString()
			case "user":
				id.UserID = uuid.NewString()
			case "account":
				id.AccountID = uuid.NewString()
			case "binding":
				id.cookieAccount = nil
			case "token":
				id.TokenID = uuid.NewString()
			case "observation":
				id.cookieForgeUser.UserID++
			}
			empty(t, context.WithValue(ctx, ctxKeyIdentity, id))
		})
	}
	for _, name := range []string{"invalid-account", "zero-account", "invalid-user", "invalid-session", "zero-user", "zero-session", "fenced"} {
		t.Run(name, func(t *testing.T) {
			user, session := *u, *sess
			switch name {
			case "invalid-account":
				session.AccountID = "invalid"
			case "zero-account":
				session.AccountID = uuid.Nil.String()
			case "invalid-user":
				user.ID = u.ID[:35] + "z"
			case "invalid-session":
				session.ID = sess.ID[:35] + "z"
			case "zero-user":
				user.ID = uuid.Nil.String()
			case "zero-session":
				session.ID = uuid.Nil.String()
			case "fenced":
				user.Provider = "watch/test"
			}
			next := capture(t, ctx, stubSessionAuth{user: &user, sess: &session}, "")
			if IdentityFrom(next).IsAnonymous() != (name == "fenced") {
				t.Fatal("unexpected cookie resolution")
			}
			empty(t, next)
		})
	}
	t.Run("deleted-account", func(t *testing.T) {
		roleExec(t, f.captainHTTP, "DELETE FROM accounts WHERE id=$1", f.account)
		next := capture(t, ctx, f.srv.cfg.AuthRepo, "")
		if id := IdentityFrom(next); id.SessionID != sess.ID || id.AccountID != "" {
			t.Fatalf("deleted account identity %+v", id)
		}
		empty(t, next)
	})
}
