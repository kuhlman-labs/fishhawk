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

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegationconfirm"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// delegationConfirmPG drives the REAL handlers against a pgtest database: the
// production delegationconfirm.Store (with its captain-record lock), the
// Postgres run repository serving source=run_cache, and the real global
// chain.
type delegationConfirmPG struct {
	captainPG
}

func newDelegationConfirmPG(t *testing.T) *delegationConfirmPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	srv := New(Config{
		Addr:                   "127.0.0.1:0",
		RunRepo:                run.NewPostgresRepository(pool),
		CaptainStore:           captain.NewStore(pool),
		DelegationConfirmStore: delegationconfirm.NewStore(pool),
	})
	return &delegationConfirmPG{captainPG{pool: pool, audit: audit.NewPostgresRepository(pool), srv: srv}}
}

// seedSpecAt seeds a run of acme/app carrying specYAML, created at `at` so
// the NEWEST run (the one source=run_cache reads) is deterministic.
func (f *delegationConfirmPG) seedSpecAt(t *testing.T, specYAML string, at time.Time) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec, created_at, updated_at)
		VALUES ($1, 'acme/app', 'ship', 'sha', 'cli', 'succeeded', 'local', $2, $3, $3)`, uuid.New(), []byte(specYAML), at); err != nil {
		t.Fatalf("seed run: %v", err)
	}
}

func (f *delegationConfirmPG) countEntries(t *testing.T, category string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries
		WHERE run_id IS NULL AND category = $1 AND payload->>'repo' = 'acme/app'`, category).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// TestDelegationConfirmPG_EndToEnd is the cross-boundary test: request
// payload -> domain fold -> audit persistence -> both read surfaces, with
// the three arms (confirmed, hash_stale after a tightened spec, handover
// after a later captain_assigned). Staleness is asserted on the two
// delegation-confirmation reads only (approval condition 2).
func TestDelegationConfirmPG_EndToEnd(t *testing.T) {
	f := newDelegationConfirmPG(t)
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	f.seedSpecAt(t, confirmSpecA, base)
	f.seedCaptain(t, "acme/app", confirmCaptain)

	first := readConfirmation(t, f.srv)
	if len(first.UnconfirmedWorkflows) != 2 {
		t.Fatalf("first handover unconfirmed = %v, want both workflows", first.UnconfirmedWorkflows)
	}

	hash := hashOfWorkflow(t, confirmSpecA, "ship")
	if w := serveDelegationConfirm(t, f.srv, "confirm", confirmBody("ship", hash), confirmCaptain); w.Code != http.StatusOK {
		t.Fatalf("confirm = %d: %s", w.Code, w.Body.String())
	}
	if n := f.countEntries(t, delegationconfirm.CategoryDelegationConfirmed); n != 1 {
		t.Fatalf("delegation_confirmed entries = %d, want exactly 1", n)
	}
	if st := statusFor(t, readConfirmation(t, f.srv).Workflows, "ship"); st.Status != delegationconfirm.StatusConfirmed || st.Confirmation.ContentHash != hash {
		t.Fatalf("confirmation read = %+v", st)
	}
	if c := delegationRespWorkflow(t, readDelegationBody(t, f.srv), "ship").Confirmation; c == nil || c.Status != delegationconfirm.StatusConfirmed {
		t.Fatalf("delegation read = %+v", c)
	}

	// Arm 2: the tightened spec becomes the newest run's.
	f.seedSpecAt(t, confirmSpecTightened, base.Add(time.Hour))
	if st := statusFor(t, readConfirmation(t, f.srv).Workflows, "ship"); st.Reason != delegationconfirm.ReasonHashStale {
		t.Fatalf("after tightening, confirmation read = %+v, want hash_stale", st)
	}
	if c := delegationRespWorkflow(t, readDelegationBody(t, f.srv), "ship").Confirmation; c.Reason != delegationconfirm.ReasonHashStale {
		t.Fatalf("after tightening, delegation read = %+v, want hash_stale", c)
	}

	// Arm 3: a handover voids every confirmation.
	f.seedCaptain(t, "acme/app", "github:successor")
	got := readConfirmation(t, f.srv)
	if st := statusFor(t, got.Workflows, "ship"); st.Reason != delegationconfirm.ReasonHandover {
		t.Fatalf("after handover = %+v, want handover", st)
	}
	if c := delegationRespWorkflow(t, readDelegationBody(t, f.srv), "ship").Confirmation; c.Reason != delegationconfirm.ReasonHandover {
		t.Fatalf("after handover delegation read = %+v, want handover", c)
	}

	// The outgoing captain can no longer confirm: the captain check runs on
	// state read under the captain record's lock.
	w := serveDelegationConfirm(t, f.srv, "confirm", confirmBody("ship", hashOfWorkflow(t, confirmSpecTightened, "ship")), confirmCaptain)
	wantCode(t, w, http.StatusForbidden, "delegation_not_captain")
	if n := f.countEntries(t, delegationconfirm.CategoryDelegationConfirmed); n != 1 {
		t.Fatalf("delegation_confirmed entries = %d after the refused confirm, want still 1", n)
	}
}

// TestDelegationConfirmPG_OutgoingCaptainConfirmAfterHandoverIgnored
// (approval condition 3): an outgoing captain's confirmation that reaches
// the chain AFTER a newer captain_assigned — seeded by construction,
// bypassing the handler's lock — leaves the workflow unconfirmed.
func TestDelegationConfirmPG_OutgoingCaptainConfirmAfterHandoverIgnored(t *testing.T) {
	f := newDelegationConfirmPG(t)
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedCaptain(t, "acme/app", confirmCaptain)
	f.seedCaptain(t, "acme/app", "github:successor")
	f.seedEntry(t, delegationconfirm.CategoryDelegationConfirmed, map[string]any{
		"repo": "acme/app", "workflow": "ship", "subject": confirmCaptain, "content_hash": hashOfWorkflow(t, confirmSpecA, "ship")})
	got := readConfirmation(t, f.srv)
	if st := statusFor(t, got.Workflows, "ship"); st.Status != delegationconfirm.StatusUnconfirmed {
		t.Fatalf("ship = %+v, want unconfirmed", st)
	}
	if got.IgnoredEntries != 1 {
		t.Errorf("ignored_entries = %d, want 1", got.IgnoredEntries)
	}
}

// --- repository partition (#6207, Captain ruling D89) ------------------------

// serveDelegationAs drives one delegation handler like serveDelegationConfirm,
// but with a FULL identity, so a test can give the caller a workspace
// account (the tenanted credential the partition rules key on).
func serveDelegationAs(t *testing.T, s *Server, verb, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	method := http.MethodPost
	target := "/v0/repos/acme/app/delegation/" + verb
	if verb == "confirmation" || verb == "" {
		method = http.MethodGet
		target = strings.TrimSuffix(target, "/") + "?source=run_cache"
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.SetPathValue("owner", "acme")
	req.SetPathValue("name", "app")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	switch verb {
	case "confirmation":
		s.handleGetDelegationConfirmation(w, req)
	case "confirm":
		s.handleDelegationConfirm(w, req)
	case "lower":
		s.handleDelegationLower(w, req)
	case "":
		s.handleGetRepoDelegation(w, req)
	default:
		t.Fatalf("unknown verb %q", verb)
	}
	return w
}

// entryAccounts returns the account_id of every category entry for acme/app,
// read straight from audit_entries ("" for the untenanted NULL partition).
func (f *delegationConfirmPG) entryAccounts(t *testing.T, category string) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT coalesce(account_id::text, '') FROM audit_entries
		WHERE run_id IS NULL AND category = $1 AND payload->>'repo' = 'acme/app' ORDER BY sequence`, category)
	if err != nil {
		t.Fatalf("read accounts: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, a)
	}
	return out
}

func wantPartitionMismatch(t *testing.T, w *httptest.ResponseRecorder, verb, callerPartition, repoPartition string) {
	t.Helper()
	wantCode(t, w, http.StatusConflict, "captain_partition_mismatch")
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := env.Error.Details
	if d["verb"] != verb || d["caller_partition"] != callerPartition || d["repository_partition"] != repoPartition {
		t.Fatalf("mismatch details = %v, want verb %s caller %s repository %s", d, verb, callerPartition, repoPartition)
	}
}

// TestDelegationConfirmPG_CrossPartitionConfirmRefused (CF13): the captain is
// seated in the UNTENANTED repository partition. The SAME subject confirming
// through a credential bound to account A is refused 409 with ZERO
// delegation_confirmed rows; without the refusal the append into the
// repository partition would succeed (the subject IS its captain), so the
// refusal is the only control in the path. The untenanted credential of the
// same subject confirms, and its row lands in the NULL partition.
func TestDelegationConfirmPG_CrossPartitionConfirmRefused(t *testing.T) {
	f := newDelegationConfirmPG(t)
	f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {Basis: captainPartitionBasisAppNotInstalled}}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedCaptain(t, "acme/app", confirmCaptain)
	acctA := uuid.New()
	hash := hashOfWorkflow(t, confirmSpecA, "ship")

	w := serveDelegationAs(t, f.srv, "confirm", confirmBody("ship", hash), Identity{Subject: confirmCaptain, AccountID: acctA.String()})
	wantPartitionMismatch(t, w, "delegation_confirm", "account", "untenanted")
	if strings.Contains(w.Body.String(), acctA.String()) {
		t.Fatalf("mismatch body discloses the caller's account id: %s", w.Body.String())
	}
	if n := f.countEntries(t, delegationconfirm.CategoryDelegationConfirmed); n != 0 {
		t.Fatalf("delegation_confirmed entries = %d after the cross-partition confirm, want 0", n)
	}

	if w := serveDelegationAs(t, f.srv, "confirm", confirmBody("ship", hash), Identity{Subject: confirmCaptain}); w.Code != http.StatusOK {
		t.Fatalf("untenanted confirm = %d: %s", w.Code, w.Body.String())
	}
	if got := f.entryAccounts(t, delegationconfirm.CategoryDelegationConfirmed); len(got) != 1 || got[0] != "" {
		t.Fatalf("delegation_confirmed account_ids = %q, want exactly one in the untenanted (NULL) partition", got)
	}
}

// TestDelegationConfirmPG_CrossPartitionLowerRefused (C10(b)): the seated
// captain proposing a lower through a credential of ANOTHER partition (the
// repository is mapped to account A; the caller is untenanted) is refused 409
// with ZERO filings and ZERO delegation_lower_proposed rows. The seat is in
// A, so without the refusal the captain pre-check would pass and the work
// item would be filed.
func TestDelegationConfirmPG_CrossPartitionLowerRefused(t *testing.T) {
	fp := &fakeWorkProvider{}
	registerFakeProvider(t, fp)
	f := newDelegationConfirmPG(t)
	acctA := uuid.New()
	f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedAccountCaptain(t, acctA, "acme/app", confirmCaptain)
	body := lowerBody(t, map[string]any{"workflow": "ship", "proposed_tier": "low", "reason": "r"})

	w := serveDelegationAs(t, f.srv, "lower", body, Identity{Subject: confirmCaptain})
	wantPartitionMismatch(t, w, "delegation_lower", "untenanted", "account")
	if strings.Contains(w.Body.String(), acctA.String()) {
		t.Fatalf("mismatch body discloses the repository's account id: %s", w.Body.String())
	}
	if fp.called {
		t.Fatal("a cross-partition lower filed a work item")
	}
	if n := f.countEntries(t, delegationconfirm.CategoryDelegationLowerProposed); n != 0 {
		t.Fatalf("delegation_lower_proposed entries = %d, want 0", n)
	}

	// The same subject through a credential of the repository's account
	// files the proposal and appends it in A's partition.
	body = lowerBody(t, map[string]any{"workflow": "ship", "proposed_tier": "low", "reason": "r"})
	if w := serveDelegationAs(t, f.srv, "lower", body, Identity{Subject: confirmCaptain, AccountID: acctA.String()}); w.Code != http.StatusOK {
		t.Fatalf("same-partition lower = %d: %s", w.Code, w.Body.String())
	}
	if got := f.entryAccounts(t, delegationconfirm.CategoryDelegationLowerProposed); !fp.called || len(got) != 1 || got[0] != acctA.String() {
		t.Fatalf("same-partition lower: filed=%v account_ids=%q, want filed and one row in A", fp.called, got)
	}
}

// TestDelegationConfirmPG_TenantedReadSeesRepositoryRecord (CF14): a reader
// bound to account A reads the confirmation of an UNTENANTED repository and
// sees the captain seated there, not A's (empty) partition.
func TestDelegationConfirmPG_TenantedReadSeesRepositoryRecord(t *testing.T) {
	f := newDelegationConfirmPG(t)
	f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {Basis: captainPartitionBasisAppNotInstalled}}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedCaptain(t, "acme/app", confirmCaptain)

	w := serveDelegationAs(t, f.srv, "confirmation", "", Identity{Subject: "github:reader", AccountID: uuid.NewString()})
	if w.Code != http.StatusOK {
		t.Fatalf("tenanted GET confirmation = %d: %s", w.Code, w.Body.String())
	}
	var got delegationConfirmationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Captain == nil || *got.Captain != confirmCaptain || got.SeatSequence == 0 {
		t.Fatalf("captain = %v seat %d, want %s from the untenanted repository partition", got.Captain, got.SeatSequence, confirmCaptain)
	}
}

// TestDelegationConfirmPG_ForeignReaderRefused (C10(b)): the repository is
// mapped to account A with a captain seated there; a reader bound to account
// B gets 403 account_forbidden and no captain, while a reader in A and an
// untenanted reader both see the seat.
func TestDelegationConfirmPG_ForeignReaderRefused(t *testing.T) {
	f := newDelegationConfirmPG(t)
	acctA := uuid.New()
	f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedAccountCaptain(t, acctA, "acme/app", confirmCaptain)

	w := serveDelegationAs(t, f.srv, "confirmation", "", Identity{Subject: "github:reader", AccountID: uuid.NewString()})
	wantCode(t, w, http.StatusForbidden, "account_forbidden")
	if strings.Contains(w.Body.String(), confirmCaptain) {
		t.Fatalf("refusal discloses the captain: %s", w.Body.String())
	}
	for name, id := range map[string]Identity{
		"same account": {Subject: "github:reader", AccountID: acctA.String()},
		"untenanted":   {Subject: "github:reader"},
	} {
		w := serveDelegationAs(t, f.srv, "confirmation", "", id)
		if w.Code != http.StatusOK {
			t.Fatalf("%s GET = %d: %s", name, w.Code, w.Body.String())
		}
		var got delegationConfirmationResponse
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got.Captain == nil || *got.Captain != confirmCaptain {
			t.Fatalf("%s reader captain = %v, want %s from A's partition", name, got.Captain, confirmCaptain)
		}
	}
}

// TestDelegationConfirmPG_ResolutionFailureFailsClosed (C2): with the
// repository partition unresolvable, the GET answers 503 and confirm and lower
// answer 503 captain_partition_unavailable with ZERO rows and ZERO filings.
// The captain is seated untenanted and the caller is untenanted, so a handler
// that read an unresolved partition as untenanted would confirm (200) and
// file: the refusal is the only control in the path.
func TestDelegationConfirmPG_ResolutionFailureFailsClosed(t *testing.T) {
	fp := &fakeWorkProvider{}
	registerFakeProvider(t, fp)
	f := newDelegationConfirmPG(t)
	f.srv.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down: secret-host:5432")}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedCaptain(t, "acme/app", confirmCaptain)
	id := Identity{Subject: confirmCaptain}

	for _, tc := range []struct{ verb, body string }{
		{"confirmation", ""},
		{"confirm", confirmBody("ship", hashOfWorkflow(t, confirmSpecA, "ship"))},
		{"lower", lowerBody(t, map[string]any{"workflow": "ship", "proposed_tier": "low", "reason": "r"})},
	} {
		w := serveDelegationAs(t, f.srv, tc.verb, tc.body, id)
		wantCode(t, w, http.StatusServiceUnavailable, "captain_partition_unavailable")
		if strings.Contains(w.Body.String(), "secret-host") || strings.Contains(w.Body.String(), confirmCaptain) {
			t.Fatalf("%s 503 leaks the cause or the captain: %s", tc.verb, w.Body.String())
		}
	}
	if n := f.countEntries(t, delegationconfirm.CategoryDelegationConfirmed) + f.countEntries(t, delegationconfirm.CategoryDelegationLowerProposed); n != 0 {
		t.Fatalf("delegation entries = %d on an unresolved partition, want 0", n)
	}
	if fp.called {
		t.Fatal("a lower on an unresolved partition filed a work item")
	}
}
