package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The captain repository partition end to end (#6207, Captain ruling D89 =
// C). Every request runs through s.Handler() with REAL credentials (F5): a
// Web UI session from authRepo.SignIn plus the CSRF cookie and header, and
// api-token bearers from Issue (untenanted) and IssueForAccount (tenanted),
// over the Postgres run, audit, api-token and auth repositories and the
// production captain.Store. Persisted rows are read straight from
// audit_entries, never through the code under test.

const partitionPGRepo = "kuhlman-labs/partitioned"

// liveShapeAccount is the account shape of the live seq-216044 Web UI claim.
var liveShapeAccount = uuid.MustParse("2b0dd787-0000-4000-8000-000000000001")

type partitionPG struct {
	t      *testing.T
	pool   *pgxpool.Pool
	audit  audit.Repository
	tokens apitoken.Repository
	auth   auth.Repository
	srv    *Server
}

func newPartitionPG(t *testing.T) *partitionPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &partitionPG{t: t, pool: pool, audit: audit.NewPostgresRepository(pool),
		tokens: apitoken.NewPostgresRepository(pool), auth: auth.NewPostgresRepository(pool)}
	f.srv = New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      run.NewPostgresRepository(pool),
		AuditRepo:    f.audit,
		CaptainStore: captain.NewStore(pool),
		APITokenRepo: f.tokens,
		AuthRepo:     f.auth,
	})
	// The claim predicate's input: a trivial-spec UNTENANTED run, visible to
	// every caller under the ListRuns rule.
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'succeeded', 'local', $3)`, uuid.New(), partitionPGRepo, trivialSpec)
	return f
}

func (f *partitionPG) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *partitionPG) account(id uuid.UUID) uuid.UUID {
	f.t.Helper()
	f.exec(`INSERT INTO accounts (id, provider, account_key) VALUES ($1, 'github', $2)`, id, "acct-"+id.String()[:8])
	return id
}

func (f *partitionPG) mapRepo(acct *uuid.UUID) {
	basis := captainPartitionBasisAppNotInstalled
	if acct != nil {
		basis = captainPartitionBasisInstallationAccount
	}
	f.srv.cfg.RepoPartitions = staticRepoPartitions{partitionPGRepo: {AccountID: acct, Basis: basis}}
}

// bearer mints an api token for subject: untenanted when acct is nil.
func (f *partitionPG) bearer(subject string, acct *uuid.UUID) string {
	f.t.Helper()
	scopes := []string{"write:approvals", "read:audit"}
	var (
		tok *apitoken.Token
		err error
	)
	if acct == nil {
		tok, err = f.tokens.Issue(context.Background(), subject, scopes)
	} else {
		tok, err = f.tokens.IssueForAccount(context.Background(), subject, scopes, acct.String())
	}
	if err != nil {
		f.t.Fatalf("issue token: %v", err)
	}
	return tok.PlainText
}

// cred is one real credential: a bearer, or a Web UI session with CSRF.
type cred struct {
	bearer  string
	session string
	csrf    string
}

// sessionIn signs github:alice in, bound to acct.
func (f *partitionPG) sessionIn(acct uuid.UUID) cred {
	f.t.Helper()
	_, sess, err := f.auth.SignIn(context.Background(), "github", auth.GitHubProfile{ID: 4242, Login: "alice", Name: "Alice"}, acct)
	if err != nil {
		f.t.Fatalf("SignIn: %v", err)
	}
	csrf, err := generateCSRFToken()
	if err != nil {
		f.t.Fatalf("csrf: %v", err)
	}
	return cred{session: sess.PlainText, csrf: csrf}
}

func (f *partitionPG) do(c cred, method, path, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.session != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.session})
		req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: c.csrf})
		req.Header.Set(CSRFHeaderName, c.csrf)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

func (f *partitionPG) claim(c cred) *httptest.ResponseRecorder {
	return f.do(c, http.MethodPost, "/v0/captain/claim", captainBody(partitionPGRepo))
}

// get reads GET /v0/captain as c, requiring 200.
func (f *partitionPG) get(c cred) captainResponse {
	f.t.Helper()
	w := f.do(c, http.MethodGet, "/v0/captain?repo="+partitionPGRepo, "")
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET /v0/captain = %d:\n%s", w.Code, w.Body.String())
	}
	var body captainResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		f.t.Fatalf("decode: %v", err)
	}
	return body
}

// rows reads the repository's captain_* rows' account ids straight from
// audit_entries, ascending ("" = untenanted).
func (f *partitionPG) rows() []string {
	f.t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT coalesce(account_id::text, '') FROM audit_entries
		WHERE run_id IS NULL AND category LIKE 'captain_%' AND payload->>'repo' = $1 ORDER BY sequence`, partitionPGRepo)
	if err != nil {
		f.t.Fatalf("read rows: %v", err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var a string
		if err := rs.Scan(&a); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// seedClaim appends a captain_claimed BY CONSTRUCTION in acct's partition.
func (f *partitionPG) seedClaim(acct *uuid.UUID, subject string) {
	f.t.Helper()
	raw, _ := json.Marshal(map[string]any{"repo": partitionPGRepo, "subject": subject,
		"identity_verified": captain.IdentityVerified(subject), "claim_verified": false, "predicate_basis": captainTrivialBasis})
	kind := audit.ActorUser
	if _, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: captain.CategoryClaimed, ActorKind: &kind, ActorSubject: &subject,
		Payload: raw, AccountID: acct,
	}); err != nil {
		f.t.Fatalf("seed claim: %v", err)
	}
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v\n%s", err, w.Body.String())
	}
	return env.Error.Code, env.Error.Details
}

func requireMismatch(t *testing.T, w *httptest.ResponseRecorder, callerPart, repoPart, remedyWord string) {
	t.Helper()
	code, d := errCode(t, w)
	if w.Code != http.StatusConflict || code != "captain_partition_mismatch" {
		t.Fatalf("status = %d code %q, want 409 captain_partition_mismatch:\n%s", w.Code, code, w.Body.String())
	}
	if d["caller_partition"] != callerPart || d["repository_partition"] != repoPart {
		t.Fatalf("details = %v, want caller %s / repository %s", d, callerPart, repoPart)
	}
	if r, _ := d["remedy"].(string); !strings.Contains(r, remedyWord) {
		t.Fatalf("remedy = %q, want it to name %q", d["remedy"], remedyWord)
	}
}

func captainSubjectOf(b captainResponse) string {
	if b.Captain == nil {
		return ""
	}
	return b.Captain.Subject
}

// TestCaptainPartition_SessionClaimOnUntenantedRepoRefused (D5c, cookie to
// bearer): the repository partition is untenanted. A Web UI session bound to
// account A is refused 409 with the untenanted-token remedy and writes
// nothing; the untenanted bearer's claim lands in the untenanted partition,
// and both credentials then read github:alice.
func TestCaptainPartition_SessionClaimOnUntenantedRepoRefused(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	f.mapRepo(nil)
	cookie := f.sessionIn(acctA)
	untenanted := cred{bearer: f.bearer("github:alice", nil)}

	requireMismatch(t, f.claim(cookie), "account", "untenanted", "untenanted api token")
	if rows := f.rows(); len(rows) != 0 {
		t.Fatalf("a refused claim wrote captain rows %v, want none", rows)
	}
	if w := f.claim(untenanted); w.Code != http.StatusOK {
		t.Fatalf("untenanted bearer claim = %d:\n%s", w.Code, w.Body.String())
	}
	if rows := f.rows(); len(rows) != 1 || rows[0] != "" {
		t.Fatalf("captain rows = %v, want one untenanted (NULL account_id) row", rows)
	}
	for name, c := range map[string]cred{"cookie": cookie, "bearer": untenanted} {
		b := f.get(c)
		if captainSubjectOf(b) != "github:alice" || b.Partition.Record != "untenanted" {
			t.Errorf("%s GET captain = %q record %q, want github:alice in untenanted", name, captainSubjectOf(b), b.Partition.Record)
		}
	}
}

// TestCaptainPartition_BearerClaimOnAccountRepoRefused (D5c, bearer to
// cookie): the repository maps to account A. The untenanted bearer is
// refused 409 with the account-credential remedy; the session claim lands in
// A; the untenanted bearer reads it; a tenanted bearer of B is 403.
func TestCaptainPartition_BearerClaimOnAccountRepoRefused(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	acctB := f.account(uuid.New())
	f.mapRepo(&acctA)
	cookie := f.sessionIn(acctA)
	untenanted := cred{bearer: f.bearer("github:alice", nil)}

	requireMismatch(t, f.claim(untenanted), "untenanted", "account", "workspace account")
	if rows := f.rows(); len(rows) != 0 {
		t.Fatalf("a refused claim wrote captain rows %v, want none", rows)
	}
	if w := f.claim(cookie); w.Code != http.StatusOK {
		t.Fatalf("session claim = %d:\n%s", w.Code, w.Body.String())
	}
	if rows := f.rows(); len(rows) != 1 || rows[0] != acctA.String() {
		t.Fatalf("captain rows = %v, want one row in account A", rows)
	}
	b := f.get(untenanted)
	if captainSubjectOf(b) != "github:alice" || b.Partition.Record != "account" || b.Partition.AccountID != acctA.String() ||
		b.Partition.Basis != captainPartitionBasisInstallationAccount {
		t.Errorf("untenanted GET = captain %q partition %+v, want github:alice in account A", captainSubjectOf(b), b.Partition)
	}
	w := f.do(cred{bearer: f.bearer("github:bob", &acctB)}, http.MethodGet, "/v0/captain?repo="+partitionPGRepo, "")
	if code, _ := errCode(t, w); w.Code != http.StatusForbidden || code != "account_forbidden" {
		t.Fatalf("tenanted-B GET = %d %s, want 403 account_forbidden:\n%s", w.Code, code, w.Body.String())
	}
}

// TestCaptainPartition_EveryVerbRefusesMismatch: every verb from a caller
// whose partition differs from the repository's is 409 and the chain is
// unchanged (the seated untenanted captain's tenanted token is the caller).
func TestCaptainPartition_EveryVerbRefusesMismatch(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	f.mapRepo(nil)
	f.seedClaim(nil, "github:alice")
	tenanted := cred{bearer: f.bearer("github:alice", &acctA)}
	before := f.rows()
	for _, verb := range []string{"offer", "withdraw", "accept", "relinquish", "claim"} {
		body := captainBody(partitionPGRepo)
		if verb == "offer" {
			body = `{"repo":"` + partitionPGRepo + `","successor":"github:bob"}`
		}
		w := f.do(tenanted, http.MethodPost, "/v0/captain/"+verb, body)
		requireMismatch(t, w, "account", "untenanted", "untenanted api token")
		if _, d := errCode(t, w); d["verb"] != verb {
			t.Errorf("%s: details.verb = %v", verb, d["verb"])
		}
	}
	if after := f.rows(); len(after) != len(before) {
		t.Fatalf("captain rows %v -> %v, want unchanged", before, after)
	}
}

// TestCaptainPartition_LiveShape_UntenantedClaimStaysCaptain (D5a): an
// account-partition Web UI claim, then a LATER untenanted claim by the same
// subject. The untenanted record is the captain; the account record is a
// stray that agrees with it.
func TestCaptainPartition_LiveShape_UntenantedClaimStaysCaptain(t *testing.T) {
	f := newPartitionPG(t)
	f.account(liveShapeAccount)
	f.mapRepo(nil)
	f.seedClaim(&liveShapeAccount, "github:kuhlman-labs")
	f.seedClaim(nil, "github:kuhlman-labs")
	b := f.get(cred{bearer: f.bearer("github:reader", nil)})
	if b.Captain == nil || b.Captain.Subject != "github:kuhlman-labs" || b.Captain.Basis != string(captain.BasisClaimed) ||
		b.Partition.Record != "untenanted" {
		t.Fatalf("GET = captain %+v record %q, want claimed github:kuhlman-labs in untenanted", b.Captain, b.Partition.Record)
	}
	if len(b.Partition.Strays) != 1 {
		t.Fatalf("strays = %+v, want exactly the account stray", b.Partition.Strays)
	}
	s := b.Partition.Strays[0]
	if s.Partition != "account" || s.AccountID != liveShapeAccount.String() || s.Captain == nil || *s.Captain != "github:kuhlman-labs" ||
		s.Entries != 1 || s.AgreesWithRecord == nil || !*s.AgreesWithRecord || s.Redacted {
		t.Errorf("stray = %+v, want account 2b0dd787 github:kuhlman-labs, 1 entry, agreeing, not redacted", s)
	}
	ctx := context.Background()
	for _, tenancy := range []*uuid.UUID{nil, &liveShapeAccount} {
		if subj, _, basis := f.srv.currentCaptain(ctx, tenancy, partitionPGRepo); subj != "github:kuhlman-labs" || basis != captainBasisCaptain {
			t.Errorf("currentCaptain(%v) = (%q, %q), want github:kuhlman-labs", tenancy, subj, basis)
		}
	}
}

// TestCaptainPartition_LiveShape_AccountRecordIsStray (D5b): only the
// account-partition Web UI claim exists and the repository is untenanted.
// The record is vacant; the account claim is a disagreeing stray, listed for
// the untenanted reader and for account A, never for account B. C8: an
// untenanted stray reaches a tenanted reader redacted.
func TestCaptainPartition_LiveShape_AccountRecordIsStray(t *testing.T) {
	f := newPartitionPG(t)
	f.account(liveShapeAccount)
	acctB := f.account(uuid.New())
	f.mapRepo(nil)
	f.seedClaim(&liveShapeAccount, "github:kuhlman-labs")

	b := f.get(cred{bearer: f.bearer("github:reader", nil)})
	if b.Captain != nil || len(b.Partition.Strays) != 1 {
		t.Fatalf("untenanted GET = captain %+v strays %+v, want vacant with one stray", b.Captain, b.Partition.Strays)
	}
	if s := b.Partition.Strays[0]; s.Partition != "account" || s.Captain == nil || *s.Captain != "github:kuhlman-labs" ||
		s.AgreesWithRecord == nil || *s.AgreesWithRecord {
		t.Errorf("stray = %+v, want the disagreeing github:kuhlman-labs account record", s)
	}
	a := f.get(cred{bearer: f.bearer("github:reader", &liveShapeAccount)})
	if a.Captain != nil || len(a.Partition.Strays) != 1 || a.Partition.Strays[0].AccountID != liveShapeAccount.String() ||
		a.Partition.Strays[0].Captain == nil {
		t.Errorf("tenanted-A GET = captain %+v strays %+v, want vacant with the disclosed A record", a.Captain, a.Partition.Strays)
	}
	bb := f.get(cred{bearer: f.bearer("github:reader", &acctB)})
	if bb.Captain != nil || bb.Partition.Strays == nil || len(bb.Partition.Strays) != 0 {
		t.Errorf("tenanted-B GET strays = %+v, want [] (nothing crosses tenants)", bb.Partition.Strays)
	}
	if subj, _, basis := f.srv.currentCaptain(context.Background(), &liveShapeAccount, partitionPGRepo); basis != captainBasisVacant || subj != "" {
		t.Errorf("currentCaptain(&A) = (%q, %q), want vacant", subj, basis)
	}

	// C8 redaction: the repository maps to A and an untenanted stray exists;
	// tenanted A is neither an operator credential nor "in" the untenanted
	// partition, so the stray reaches it counted but redacted.
	f.mapRepo(&liveShapeAccount)
	f.seedClaim(nil, "github:other")
	r := f.get(cred{bearer: f.bearer("github:reader", &liveShapeAccount)})
	if len(r.Partition.Strays) != 1 {
		t.Fatalf("strays = %+v, want the untenanted stray", r.Partition.Strays)
	}
	s := r.Partition.Strays[0]
	if s.Partition != "untenanted" || !s.Redacted || s.Captain != nil || s.AgreesWithRecord != nil || s.AccountID != "" ||
		s.Entries != 1 || s.LastSequence == 0 || !strings.Contains(s.RedactionNote, "untenanted api token") {
		t.Errorf("stray = %+v, want a counted, redacted untenanted stray naming the untenanted api token", s)
	}
}

// TestCaptainPartition_ForeignTenantReadRefused: a seat in A, the repository
// mapped to A, a reader in B: GET 403 and currentCaptain unavailable.
func TestCaptainPartition_ForeignTenantReadRefused(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	acctB := f.account(uuid.New())
	f.mapRepo(&acctA)
	f.seedClaim(&acctA, "github:alice")
	w := f.do(cred{bearer: f.bearer("github:bob", &acctB)}, http.MethodGet, "/v0/captain?repo="+partitionPGRepo, "")
	if code, _ := errCode(t, w); w.Code != http.StatusForbidden || code != "account_forbidden" || strings.Contains(w.Body.String(), "github:alice") {
		t.Fatalf("tenanted-B GET = %d %s, want 403 account_forbidden with no captain:\n%s", w.Code, code, w.Body.String())
	}
	if subj, _, basis := f.srv.currentCaptain(context.Background(), &acctB, partitionPGRepo); basis != captainBasisUnavailable || subj != "" {
		t.Errorf("currentCaptain(&B) = (%q, %q), want unavailable", subj, basis)
	}
}

// TestCaptainPartition_ResolutionFailureFailsClosed (C2): a resolver error
// is GET 503, verb 503 with zero rows, and currentCaptain unavailable (never
// vacant), with a seat that a vacant fallback would hide.
func TestCaptainPartition_ResolutionFailureFailsClosed(t *testing.T) {
	f := newPartitionPG(t)
	f.srv.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down")}
	untenanted := cred{bearer: f.bearer("github:alice", nil)}
	w := f.do(untenanted, http.MethodGet, "/v0/captain?repo="+partitionPGRepo, "")
	if code, _ := errCode(t, w); w.Code != http.StatusServiceUnavailable || code != "captain_partition_unavailable" {
		t.Fatalf("GET = %d %s, want 503 captain_partition_unavailable", w.Code, code)
	}
	w = f.claim(untenanted)
	if code, _ := errCode(t, w); w.Code != http.StatusServiceUnavailable || code != "captain_partition_unavailable" {
		t.Fatalf("claim = %d %s, want 503 captain_partition_unavailable", w.Code, code)
	}
	if rows := f.rows(); len(rows) != 0 {
		t.Fatalf("a claim on a resolution failure wrote %v", rows)
	}
	if _, _, basis := f.srv.currentCaptain(context.Background(), nil, partitionPGRepo); basis != captainBasisUnavailable {
		t.Errorf("currentCaptain = %q, want unavailable", basis)
	}
}

// TestAllStopAuthority_StillReadsCallerPartition is a PIN of ruling V3: the
// all-stop release authority keeps reading the CALLER's partition (#6211
// owns moving it). A seat in the untenanted repository partition grants
// sitting-captain authority to the untenanted caller only.
func TestAllStopAuthority_StillReadsCallerPartition(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	f.mapRepo(nil)
	f.seedClaim(nil, "github:alice")
	ctx := context.Background()
	if got, _ := f.srv.resolveAllStopAuthority(ctx, &acctA, partitionPGRepo, "github:alice"); got.authority == allstop.AuthoritySittingCaptain {
		t.Errorf("tenanted all-stop authority = sitting captain; ruling V3 keeps all-stop on the caller's partition (#6211)")
	}
	if got, err := f.srv.resolveAllStopAuthority(ctx, nil, partitionPGRepo, "github:alice"); err != nil || got.authority != allstop.AuthoritySittingCaptain {
		t.Errorf("untenanted all-stop authority = %+v (err %v), want sitting captain", got, err)
	}
}

// TestCaptainPartition_ProductionResolverRegisteredInstallation (C7): the
// PRODUCTION resolver built in New, over a REAL installations row through
// account.InstallationAccounts, maps the repository to account A. Only the
// forge call is faked (at its narrow seam). The session claim persists in A
// and the untenanted GET reports record=account, basis installation_account.
func TestCaptainPartition_ProductionResolverRegisteredInstallation(t *testing.T) {
	f := newPartitionPG(t)
	acctA := f.account(uuid.New())
	f.exec(`INSERT INTO installations (id, account_id, provider, installation_ref) VALUES ($1, $2, 'github', '6207')`, uuid.New(), acctA)
	cfg := f.srv.cfg
	cfg.InstallationAccounts = account.NewInstallationAccounts(accountdb.New(f.pool))
	f.srv = New(cfg)
	gh := &fakeRepoInstallations{id: 6207}
	f.srv.repoPartitions.github = gh

	untenanted := cred{bearer: f.bearer("github:alice", nil)}
	requireMismatch(t, f.claim(untenanted), "untenanted", "account", "workspace account")
	if w := f.claim(f.sessionIn(acctA)); w.Code != http.StatusOK {
		t.Fatalf("session claim = %d:\n%s", w.Code, w.Body.String())
	}
	if rows := f.rows(); len(rows) != 1 || rows[0] != acctA.String() {
		t.Fatalf("captain rows = %v, want one row in the installation's account", rows)
	}
	b := f.get(untenanted)
	if captainSubjectOf(b) != "github:alice" || b.Partition.Record != "account" || b.Partition.AccountID != acctA.String() ||
		b.Partition.Basis != captainPartitionBasisInstallationAccount {
		t.Errorf("GET = captain %q partition %+v, want github:alice, account A, installation_account", captainSubjectOf(b), b.Partition)
	}
	if gh.n() == 0 {
		t.Errorf("the production resolver never asked the forge")
	}
}

// TestGateViewCaptain_ForeignTenantSeesNoRepositoryCaptain (C1): the
// repository maps to account A where the captain sits; a B credential reads
// the gate view of an UNTENANTED run. No A captain is disclosed (the block
// is omitted with the captain_record gap); an A credential sees it.
func TestGateViewCaptain_ForeignTenantSeesNoRepositoryCaptain(t *testing.T) {
	f := newGateCaptainPG(t)
	acctA, acctB := uuid.New(), uuid.New()
	for _, a := range []uuid.UUID{acctA, acctB} {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, a, "acct-"+a.String()[:8]); err != nil {
			t.Fatalf("seed account: %v", err)
		}
	}
	f.srv.cfg.RepoPartitions = staticRepoPartitions{gateCaptainRepo: {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	runID := f.seedRun(t, nil)
	f.seedCaptain(t, &acctA, captain.CategoryAssigned, "github:alice")
	read := func(acct uuid.UUID) (gateViewResponse, string) {
		id := gateViewReadIdentity()
		id.AccountID = acct.String()
		w := callGateView(f.srv, runID, "", id)
		if w.Code != http.StatusOK {
			t.Fatalf("gate-view = %d:\n%s", w.Code, w.Body.String())
		}
		var resp gateViewResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp, w.Body.String()
	}
	resp, body := read(acctB)
	if resp.Captain != nil || strings.Contains(body, "github:alice") {
		t.Fatalf("a B credential was shown account A's captain:\n%s", body)
	}
	if !resp.HistoryIncomplete || len(resp.HistoryGaps) == 0 {
		t.Errorf("history gaps = %v, want the captain_record gap (never a vacancy)", resp.HistoryGaps)
	}
	if a, _ := read(acctA); a.Captain == nil || a.Captain.Subject != "github:alice" {
		t.Errorf("an A credential's captain block = %+v, want github:alice", a.Captain)
	}
}

// TestFirstOfficerSeat_ResolutionFailureNeverAuthorizes (C2, the deciding
// condition): with a CaptainStore wired, a partition-resolution failure is
// 503 captain_partition_unavailable on attach and on retire, with zero seat
// tokens minted, no token revoked and zero seat audit rows appended.
func TestFirstOfficerSeat_ResolutionFailureNeverAuthorizes(t *testing.T) {
	f := newFOPG(t)
	repo := "acme/fo-partition"
	runID, _ := f.seedRun(repo)
	alice := f.issue("github:alice", "write:approvals")
	body := `{"run_id":"` + runID.String() + `"}`
	seat := firstofficer.SubjectFor(firstofficer.Anchor{Kind: firstofficer.AnchorRun, ID: runID})
	countRows := func(category string) int {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries WHERE category = $1`, category).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	f.srv.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down")}
	requireCode(t, f.do(http.MethodPost, "/v0/first-officer-seats", alice, body), http.StatusServiceUnavailable, "captain_partition_unavailable")
	if n, rows := f.activeTokens(seat), countRows(auditFirstOfficerSeatAttached); n != 0 || rows != 0 {
		t.Fatalf("attach on a resolution failure: %d seat tokens, %d attached rows; want 0, 0", n, rows)
	}

	// A seat attached while the partition resolves (vacant seat) must not be
	// retired by a caller once resolution fails.
	f.srv.cfg.RepoPartitions = staticRepoPartitions{repo: {Basis: captainPartitionBasisAppNotInstalled}}
	if w := f.do(http.MethodPost, "/v0/first-officer-seats", alice, body); w.Code != http.StatusCreated {
		t.Fatalf("attach with a resolved vacant seat = %d:\n%s", w.Code, w.Body.String())
	}
	f.srv.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down")}
	requireCode(t, f.do(http.MethodPost, "/v0/first-officer-seats/retire", alice, `{"run_id":"`+runID.String()+`","reason":"x"}`),
		http.StatusServiceUnavailable, "captain_partition_unavailable")
	if n, rows := f.activeTokens(seat), countRows(auditFirstOfficerSeatRetired); n != 1 || rows != 0 {
		t.Fatalf("retire on a resolution failure: %d active seat tokens, %d retired rows; want 1, 0", n, rows)
	}
}
