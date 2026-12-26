package mergequeue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// ADR-152 D4 external advances (#5721). Every fixture is seeded BY
// CONSTRUCTION and every outcome is read back from committed state.

// extAdvCategory is the audit category the server's Record callback appends;
// the test appends it directly so a doubled record shows as a doubled row.
const extAdvCategory = "merge_queue_external_advance"

// extAdvAccount inserts a fresh account and returns its id.
func (f *fixture) extAdvAccount() uuid.UUID {
	f.t.Helper()
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
	return acct
}

// extAdvRunIn creates a run in account acct (uuid.Nil: untenanted).
func (f *fixture) extAdvRunIn(acct uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := f.run()
	if acct != uuid.Nil {
		f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, id)
	}
	return id
}

// extAdvBase is main in account acct (uuid.Nil: untenanted).
func extAdvBase(acct uuid.UUID) Base {
	b := mainBase()
	if acct != uuid.Nil {
		b.AccountID = acct.String()
	}
	return b
}

// extAdvExternal is a valid external/merged_by request for PR 7 at tip.
func extAdvExternal(base Base, tip string) ExternalAdvanceRequest {
	return ExternalAdvanceRequest{Base: base, ObservedTipSHA: tip, PriorTipSHA: "prior-" + tip, PRNumber: 7,
		PRURL: prURL(7), Actor: "alice", Attribution: AttributionExternal, Basis: BasisMergedBy, DeliveryID: "d-" + tip}
}

// extAdvAuditRecord appends the record on the base account's global chain,
// as the server's Record callback does, and counts its calls.
func extAdvAuditRecord(calls *int) ExternalAdvanceRecordFunc {
	return func(ctx context.Context, tx pgx.Tx, adv ExternalAdvance) error {
		*calls++
		payload, _ := json.Marshal(map[string]string{"id": adv.ID.String(), "tip": adv.ObservedTipSHA})
		var acct *uuid.UUID
		if id, err := uuid.Parse(adv.AccountID); err == nil {
			acct = &id
		}
		_, err := audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{Category: extAdvCategory, Payload: payload, AccountID: acct})
		return err
	}
}

func (f *fixture) extAdvRecord(s *PostgresStore, req ExternalAdvanceRequest) (ExternalAdvance, bool) {
	f.t.Helper()
	adv, recorded, err := s.RecordExternalAdvance(context.Background(), req)
	if err != nil {
		f.t.Fatalf("RecordExternalAdvance(%+v): %v", req, err)
	}
	return adv, recorded
}

func (f *fixture) extAdvRows() int {
	f.t.Helper()
	return f.countWhere("merge_queue_external_advances", "true")
}

func (f *fixture) extAdvAuditRows() int {
	f.t.Helper()
	return f.countWhere("audit_entries", "category = $1", extAdvCategory)
}

func TestRecordExternalAdvance_RecordsOnce(t *testing.T) {
	f := newFixture(t)
	calls := 0
	req := extAdvExternal(mainBase(), "t1")
	req.Record = extAdvAuditRecord(&calls)
	first, recorded := f.extAdvRecord(f.store, req)
	if !recorded || calls != 1 {
		t.Fatalf("first record: recorded %v, Record calls %d; want true and 1", recorded, calls)
	}
	want := ExternalAdvance{ID: first.ID, Repo: testRepo, BaseRef: "main", ObservedTipSHA: "t1", PriorTipSHA: "prior-t1",
		PRNumber: 7, PRURL: prURL(7), Actor: "alice", Attribution: AttributionExternal, Basis: BasisMergedBy,
		DeliveryID: "d-t1", ObservedAt: first.ObservedAt}
	if first != want || first.ObservedAt.IsZero() {
		t.Fatalf("recorded row = %+v, want %+v with an observed_at", first, want)
	}
	again, recorded := f.extAdvRecord(f.store, req)
	if recorded || again.ID != first.ID || calls != 1 {
		t.Fatalf("second record: recorded %v, id %s (first %s), Record calls %d; want false, the first row, 1 call",
			recorded, again.ID, first.ID, calls)
	}
	if n, a := f.extAdvRows(), f.extAdvAuditRows(); n != 1 || a != 1 {
		t.Fatalf("rows %d, audit rows %d; want 1 and 1", n, a)
	}
}

// TestRecordExternalAdvance_ReplayAfterRestartWritesNothing: a second
// PostgresStore on the same pool (a restarted server) replaying the same
// base and tip writes no row and no audit row, and answers the first row.
func TestRecordExternalAdvance_ReplayAfterRestartWritesNothing(t *testing.T) {
	f := newFixture(t)
	calls := 0
	req := extAdvExternal(mainBase(), "t1")
	req.Record = extAdvAuditRecord(&calls)
	first, _ := f.extAdvRecord(f.store, req)
	restarted := NewPostgresStore(f.pool)
	req.DeliveryID = "a-fresh-delivery"
	replay, recorded, err := restarted.RecordExternalAdvance(context.Background(), req)
	if err != nil || recorded || replay.ID != first.ID || replay.DeliveryID != "d-t1" {
		t.Fatalf("replay = %+v, recorded %v, err %v; want the first row (delivery d-t1), recorded false, nil error", replay, recorded, err)
	}
	if n, a := f.extAdvRows(), f.extAdvAuditRows(); n != 1 || a != 1 || calls != 1 {
		t.Fatalf("rows %d, audit rows %d, Record calls %d; want 1, 1, 1", n, a, calls)
	}
	if ok, err := restarted.ExternalAdvanceRecorded(context.Background(), mainBase(), "t1"); err != nil || !ok {
		t.Fatalf("ExternalAdvanceRecorded after the replay = %v, %v; want true", ok, err)
	}
}

func TestRecordExternalAdvance_RecordFailureRollsBack(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("audit append failed")
	req := extAdvExternal(mainBase(), "t1")
	req.Record = func(ctx context.Context, tx pgx.Tx, adv ExternalAdvance) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM merge_queue_external_advances WHERE id = $1`, adv.ID).Scan(&n); err != nil || n != 1 {
			t.Errorf("inside Record: row count %d (%v), want the uncommitted insert visible", n, err)
		}
		return boom
	}
	if _, recorded, err := f.store.RecordExternalAdvance(context.Background(), req); !errors.Is(err, boom) || recorded {
		t.Fatalf("RecordExternalAdvance with a failing Record = recorded %v, err %v; want %v", recorded, err, boom)
	}
	if n := f.extAdvRows(); n != 0 {
		t.Fatalf("rows after a failed Record = %d, want 0 (rolled back)", n)
	}
	// The identity is free again: a retry records.
	req.Record = nil
	if _, recorded := f.extAdvRecord(f.store, req); !recorded || f.extAdvRows() != 1 {
		t.Fatalf("retry after rollback: recorded %v, rows %d; want true and 1", recorded, f.extAdvRows())
	}
}

// TestRecordExternalAdvance_AccountScopedIdentity: one tip on one repo and
// base is a separate record per account, the untenanted scope included.
func TestRecordExternalAdvance_AccountScopedIdentity(t *testing.T) {
	f := newFixture(t)
	a, b := f.extAdvAccount(), f.extAdvAccount()
	for _, acct := range []uuid.UUID{uuid.Nil, a, b} {
		if adv, recorded := f.extAdvRecord(f.store, extAdvExternal(extAdvBase(acct), "t1")); !recorded ||
			adv.AccountID != extAdvBase(acct).AccountID {
			t.Fatalf("account %q: recorded %v, row account %q; want a fresh row in that account", acct, recorded, adv.AccountID)
		}
	}
	if n := f.extAdvRows(); n != 3 {
		t.Fatalf("rows = %d, want 3 (one per account)", n)
	}
	if _, recorded := f.extAdvRecord(f.store, extAdvExternal(extAdvBase(uuid.Nil), "t1")); recorded {
		t.Fatal("untenanted replay recorded a second row; want the NULL account to be one scope")
	}
}

// TestRecordExternalAdvance_RefusesCrossAccountRun is the store-side second
// layer of the account scope (R3): a fishhawk record naming a run outside
// the base's account is refused and writes nothing; a run in the account is
// accepted.
func TestRecordExternalAdvance_RefusesCrossAccountRun(t *testing.T) {
	f := newFixture(t)
	a, b := f.extAdvAccount(), f.extAdvAccount()
	runA, runB, untenanted := f.extAdvRunIn(a), f.extAdvRunIn(b), f.extAdvRunIn(uuid.Nil)
	missing := uuid.New()
	fishhawk := func(base Base, runID uuid.UUID, tip string) ExternalAdvanceRequest {
		req := extAdvExternal(base, tip)
		req.Attribution, req.Basis, req.AttributedRunID = AttributionFishhawk, BasisDispatchSettled, &runID
		return req
	}
	for name, req := range map[string]ExternalAdvanceRequest{
		"account B run on an account A base":    fishhawk(extAdvBase(a), runB, "t-b"),
		"untenanted run on an account A base":   fishhawk(extAdvBase(a), untenanted, "t-u"),
		"account A run on the untenanted base":  fishhawk(extAdvBase(uuid.Nil), runA, "t-a"),
		"a run that does not exist (account A)": fishhawk(extAdvBase(a), missing, "t-m"),
	} {
		calls := 0
		req.Record = extAdvAuditRecord(&calls)
		if _, _, err := f.store.RecordExternalAdvance(context.Background(), req); !errors.Is(err, ErrAttributedRunAccountMismatch) {
			t.Errorf("%s: err = %v, want ErrAttributedRunAccountMismatch", name, err)
		}
		if calls != 0 {
			t.Errorf("%s: Record ran %d times, want 0", name, calls)
		}
	}
	if n := f.extAdvRows(); n != 0 {
		t.Fatalf("rows after the refusals = %d, want 0", n)
	}
	adv, recorded := f.extAdvRecord(f.store, fishhawk(extAdvBase(a), runA, "t-ok"))
	if !recorded || adv.AttributedRunID == nil || *adv.AttributedRunID != runA {
		t.Fatalf("in-account run: recorded %v, run %v; want a row naming %s", recorded, adv.AttributedRunID, runA)
	}
	if _, recorded := f.extAdvRecord(f.store, fishhawk(extAdvBase(uuid.Nil), untenanted, "t-ok")); !recorded {
		t.Fatal("untenanted run on the untenanted base was not recorded")
	}
}

// TestRecordExternalAdvance_RefusesWindowOffBase: a window id must name a
// window on the record's own account, repository and base ref.
func TestRecordExternalAdvance_RefusesWindowOffBase(t *testing.T) {
	f := newFixture(t)
	a, b := f.extAdvAccount(), f.extAdvAccount()
	winA := f.extAdvSeedWindow(extAdvBase(a), 7, true, "", "")
	winB := f.extAdvSeedWindow(extAdvBase(b), 7, true, "", "")
	release := extAdvBase(a)
	release.BaseRef = "release"
	winRelease := f.extAdvSeedWindow(release, 7, true, "", "")
	for name, w := range map[string]uuid.UUID{
		"account B window": winB, "another base's window": winRelease, "an unknown window": uuid.New(),
	} {
		req := extAdvExternal(extAdvBase(a), "t-"+name)
		req.WindowID = &w
		if _, _, err := f.store.RecordExternalAdvance(context.Background(), req); !errors.Is(err, ErrExternalAdvanceWindowMismatch) {
			t.Errorf("%s: err = %v, want ErrExternalAdvanceWindowMismatch", name, err)
		}
	}
	if n := f.extAdvRows(); n != 0 {
		t.Fatalf("rows after the refusals = %d, want 0", n)
	}
	req := extAdvExternal(extAdvBase(a), "t-ok")
	req.WindowID = &winA
	if adv, recorded := f.extAdvRecord(f.store, req); !recorded || adv.WindowID == nil || *adv.WindowID != winA {
		t.Fatalf("own window: recorded %v, window %v; want a row naming %s", recorded, adv.WindowID, winA)
	}
}

// TestRecordExternalAdvance_Validation: each malformed request differs from a
// valid one in ONE field, is ErrInvalidRequest, and writes nothing.
func TestRecordExternalAdvance_Validation(t *testing.T) {
	f := newFixture(t)
	runID, winID := f.run(), f.extAdvSeedWindow(mainBase(), 7, true, "", "")
	for name, mutate := range map[string]func(*ExternalAdvanceRequest){
		"empty repo":                 func(r *ExternalAdvanceRequest) { r.Base.Repo = "" },
		"empty base ref":             func(r *ExternalAdvanceRequest) { r.Base.BaseRef = "" },
		"unparseable account":        func(r *ExternalAdvanceRequest) { r.Base.AccountID = "acct" },
		"empty tip":                  func(r *ExternalAdvanceRequest) { r.ObservedTipSHA = "" },
		"negative pr":                func(r *ExternalAdvanceRequest) { r.PRNumber = -1 },
		"no pr and no pushed commit": func(r *ExternalAdvanceRequest) { r.PRNumber, r.PRURL = 0, "" },
		"pr url without a number":    func(r *ExternalAdvanceRequest) { r.PRNumber, r.PushedCommitSHA = 0, "t" },
		"unknown basis":              func(r *ExternalAdvanceRequest) { r.Basis = "window_read_unreadable" },
		"empty basis":                func(r *ExternalAdvanceRequest) { r.Basis = "" },
		// An unknown basis maps to no attribution, so pairing it with the empty
		// attribution isolates the vocabulary check from the pairing check.
		"unknown basis, empty attribution": func(r *ExternalAdvanceRequest) { r.Attribution, r.Basis = "", "window_read_unreadable" },
		"basis of another attribution": func(r *ExternalAdvanceRequest) {
			r.Basis = BasisPREvidenceUnreadable // an unknown basis on an external record
		},
		"unknown attribution": func(r *ExternalAdvanceRequest) { r.Attribution = "maybe" },
		"fishhawk without its run": func(r *ExternalAdvanceRequest) {
			r.Attribution, r.Basis = AttributionFishhawk, BasisDispatchClaim
		},
		"fishhawk naming the nil run": func(r *ExternalAdvanceRequest) {
			nilRun := uuid.Nil
			r.Attribution, r.Basis, r.AttributedRunID = AttributionFishhawk, BasisDispatchClaim, &nilRun
		},
		"external naming a run": func(r *ExternalAdvanceRequest) { r.AttributedRunID = &runID },
		"window id on a pushed commit": func(r *ExternalAdvanceRequest) {
			r.PRNumber, r.PRURL, r.PushedCommitSHA, r.WindowID = 0, "", "t", &winID
		},
		"nil window id":         func(r *ExternalAdvanceRequest) { nilWin := uuid.Nil; r.WindowID = &nilWin },
		"unknown pre-scan read": func(r *ExternalAdvanceRequest) { r.PrescanReadFailed = "forge" },
		"window id after a failed window": func(r *ExternalAdvanceRequest) {
			r.PrescanReadFailed, r.WindowID = PrescanMergeWindowsReadFailed, &winID
		},
	} {
		req := extAdvExternal(mainBase(), "t")
		mutate(&req)
		if _, _, err := f.store.RecordExternalAdvance(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if n := f.extAdvRows(); n != 0 {
		t.Fatalf("rows after the refusals = %d, want 0", n)
	}
	// Positive controls: a direct push (no pull request) and each pre-scan
	// failure record; the window-read failure carries no window id.
	push := extAdvExternal(mainBase(), "t-push")
	push.PRNumber, push.PRURL, push.PushedCommitSHA, push.Basis = 0, "", "t-push", BasisPushSender
	push.PrescanReadFailed = PrescanMergeWindowsReadFailed
	if adv, recorded := f.extAdvRecord(f.store, push); !recorded || adv.PRNumber != 0 || adv.PushedCommitSHA != "t-push" ||
		adv.PrescanReadFailed != PrescanMergeWindowsReadFailed || adv.WindowID != nil {
		t.Fatalf("direct push record = %+v (recorded %v); want pr 0, pushed t-push, prescan merge_windows, no window", adv, recorded)
	}
	own := extAdvExternal(mainBase(), "t-own")
	own.PrescanReadFailed, own.WindowID = PrescanOwnershipReadFailed, &winID
	if adv, recorded := f.extAdvRecord(f.store, own); !recorded || adv.PrescanReadFailed != PrescanOwnershipReadFailed ||
		adv.WindowID == nil || *adv.WindowID != winID {
		t.Fatalf("ownership-read-failed window record = %+v (recorded %v); want prescan ownership and window %s", adv, recorded, winID)
	}
}

// TestRecordExternalAdvance_ActorTruncatedOnRuneBoundary: the store caps a
// forge actor at MaxExternalAdvanceActorBytes without splitting a rune.
func TestRecordExternalAdvance_ActorTruncatedOnRuneBoundary(t *testing.T) {
	f := newFixture(t)
	req := extAdvExternal(mainBase(), "t1")
	req.Actor = strings.Repeat("a", MaxExternalAdvanceActorBytes-1) + "é" + "tail"
	adv, _ := f.extAdvRecord(f.store, req)
	if len(adv.Actor) != MaxExternalAdvanceActorBytes-1 || !utf8.ValidString(adv.Actor) {
		t.Fatalf("stored actor = %d bytes (valid UTF-8 %v), want %d bytes cut before the split rune",
			len(adv.Actor), utf8.ValidString(adv.Actor), MaxExternalAdvanceActorBytes-1)
	}
}

func TestExternalAdvanceRecorded_AccountScoped(t *testing.T) {
	f := newFixture(t)
	a := f.extAdvAccount()
	ctx := context.Background()
	if ok, err := f.store.ExternalAdvanceRecorded(ctx, extAdvBase(a), "t1"); err != nil || ok {
		t.Fatalf("before any record = %v, %v; want false", ok, err)
	}
	f.extAdvRecord(f.store, extAdvExternal(extAdvBase(a), "t1"))
	for name, c := range map[string]struct {
		base Base
		tip  string
		want bool
	}{
		"recorded":           {extAdvBase(a), "t1", true},
		"other tip":          {extAdvBase(a), "t2", false},
		"untenanted scope":   {mainBase(), "t1", false},
		"other base ref":     {Base{AccountID: a.String(), Repo: testRepo, BaseRef: "release"}, "t1", false},
		"another repository": {Base{AccountID: a.String(), Repo: "o/other", BaseRef: "main"}, "t1", false},
	} {
		if ok, err := f.store.ExternalAdvanceRecorded(ctx, c.base, c.tip); err != nil || ok != c.want {
			t.Errorf("%s: = %v, %v; want %v", name, ok, err, c.want)
		}
	}
	if _, err := f.store.ExternalAdvanceRecorded(ctx, extAdvBase(a), ""); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty tip err = %v, want ErrInvalidRequest", err)
	}
}

func TestExternalAdvancesForBase_NewestFirstAccountScoped(t *testing.T) {
	f := newFixture(t)
	a, b := f.extAdvAccount(), f.extAdvAccount()
	ctx := context.Background()
	if got, err := f.store.ExternalAdvancesForBase(ctx, extAdvBase(a), 10); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty read = %v, %v; want an empty non-nil list", got, err)
	}
	// Seeded oldest first; observed_at is stamped relative to the database
	// clock so the order is the observation order.
	for i, tip := range []string{"old", "mid", "new"} {
		f.extAdvRecord(f.store, extAdvExternal(extAdvBase(a), tip))
		f.exec(`UPDATE merge_queue_external_advances SET observed_at = clock_timestamp() - make_interval(mins => $1)
WHERE observed_tip_sha = $2`, 10-i, tip)
	}
	f.extAdvRecord(f.store, extAdvExternal(extAdvBase(b), "other-account"))
	f.extAdvRecord(f.store, extAdvExternal(mainBase(), "untenanted"))
	release := extAdvBase(a)
	release.BaseRef = "release"
	f.extAdvRecord(f.store, extAdvExternal(release, "other-base"))

	got, err := f.store.ExternalAdvancesForBase(ctx, extAdvBase(a), 2)
	if err != nil || len(got) != 2 || got[0].ObservedTipSHA != "new" || got[1].ObservedTipSHA != "mid" {
		t.Fatalf("account A, limit 2 = %+v, %v; want [new mid]", got, err)
	}
	all, err := f.store.ExternalAdvancesForBase(ctx, extAdvBase(a), MaxExternalAdvancesRead)
	if err != nil || len(all) != 3 || all[2].ObservedTipSHA != "old" {
		t.Fatalf("account A, all = %+v, %v; want exactly [new mid old]", all, err)
	}
	for _, adv := range all {
		if adv.AccountID != a.String() || adv.BaseRef != "main" {
			t.Errorf("account A read returned %+v from another scope", adv)
		}
	}
	if un, err := f.store.ExternalAdvancesForBase(ctx, mainBase(), 10); err != nil || len(un) != 1 || un[0].ObservedTipSHA != "untenanted" {
		t.Fatalf("untenanted read = %+v, %v; want only the untenanted row", un, err)
	}
	for _, limit := range []int{0, -1, MaxExternalAdvancesRead + 1} {
		if _, err := f.store.ExternalAdvancesForBase(ctx, extAdvBase(a), limit); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("limit %d err = %v, want ErrInvalidRequest", limit, err)
		}
	}
}

// TestOwnedBasesForRef: each owned state lists its account's base once; a
// base whose only entry is terminal, an entry on another base ref, a
// resolved reservation and another repository own nothing.
func TestOwnedBasesForRef(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if got, err := f.store.OwnedBasesForRef(ctx, testRepo, "main"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty read = %v, %v; want an empty non-nil list", got, err)
	}
	live, held, yielded, reserved := f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount()
	terminal, otherRef, resolved := f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount()

	f.baseOwnSeedEntry(f.extAdvRunIn(uuid.Nil), "main", StateLive, 0) // untenanted live
	f.baseOwnSeedEntry(f.extAdvRunIn(live), "main", StateLive, 0)
	f.baseOwnSeedEntry(f.extAdvRunIn(live), "main", StateHeld, 0) // a second leg: still one row
	f.baseOwnSeedEntry(f.extAdvRunIn(held), "main", StateHeld, 0)
	y := f.baseOwnSeedEntry(f.extAdvRunIn(yielded), "main", StateHeld, 0)
	f.exec(`UPDATE merge_candidate_queue_entries SET yielded_at = clock_timestamp(), yield_reason = 'approval_wait' WHERE id = $1`, y)
	f.baseOwnSeedReservation(f.extAdvRunIn(reserved), extAdvBase(reserved)) // reservation only
	settled := f.baseOwnSeedEntry(f.extAdvRunIn(terminal), "main", StateHeld, 0)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp()
WHERE id = $1`, settled)
	f.baseOwnSeedEntry(f.extAdvRunIn(otherRef), "release", StateLive, 0)
	f.baseOwnSeedReservation(f.extAdvRunIn(resolved), extAdvBase(resolved))
	f.exec(`UPDATE merge_queue_landing_reservations SET resolved_at = clock_timestamp(), resolution = 'landed'
WHERE run_id IN (SELECT id FROM runs WHERE account_id = $1)`, resolved)

	got, err := f.store.OwnedBasesForRef(ctx, testRepo, "main")
	if err != nil {
		t.Fatalf("OwnedBasesForRef: %v", err)
	}
	want := map[string]bool{"": true, live.String(): true, held.String(): true, yielded.String(): true, reserved.String(): true}
	seen := map[string]bool{}
	for _, b := range got {
		if b.Repo != testRepo || b.BaseRef != "main" || !want[b.AccountID] || seen[b.AccountID] {
			t.Errorf("owned base %+v is unexpected or repeated", b)
		}
		seen[b.AccountID] = true
	}
	if len(seen) != len(want) {
		t.Errorf("owned accounts = %v, want %v (terminal %s, other-ref %s, resolved %s excluded)", seen, want, terminal, otherRef, resolved)
	}
	if other, err := f.store.OwnedBasesForRef(ctx, "o/other", "main"); err != nil || len(other) != 0 {
		t.Errorf("another repository = %v, %v; want none", other, err)
	}
	if _, err := f.store.OwnedBasesForRef(ctx, testRepo, ""); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty base ref err = %v, want ErrInvalidRequest", err)
	}
}

// extAdvSeedClaim claims runID's dispatch on path, claimed ago.
func (f *fixture) extAdvSeedClaim(runID uuid.UUID, path string, ago time.Duration) {
	f.t.Helper()
	if _, err := f.store.ClaimMergeDispatch(context.Background(), runID, path, "h-"+runID.String()); err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	f.exec(`UPDATE merge_dispatch_claims SET claimed_at = clock_timestamp() - make_interval(secs => $2::float8)
WHERE run_id = $1`, runID, ago.Seconds())
}

// TestExternalAdvanceDispatchWithin (#5721 concern 7625408f): the PR-less
// advance's "not the queue" evidence. A claim of a run with a queue entry on
// the base counts within the look-back (either state); a standing occupancy's
// claim counts at any age. An older claim, a claim on another base, a claim
// in another account and an entry with no claim do not.
func TestExternalAdvanceDispatchWithin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	within := time.Hour
	answer := func(acct uuid.UUID) bool {
		t.Helper()
		ok, err := f.store.ExternalAdvanceDispatchWithin(ctx, extAdvBase(acct), within)
		if err != nil {
			t.Fatalf("ExternalAdvanceDispatchWithin: %v", err)
		}
		return ok
	}
	merged := func(runID uuid.UUID) { // a settled queue entry on main
		t.Helper()
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp() WHERE id = $1`,
			f.baseOwnSeedEntry(runID, "main", StateHeld, 0))
	}
	recent, failed, inline, old, otherRef, noClaim, occupied := f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount(),
		f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount()
	for _, acct := range []uuid.UUID{recent, failed, inline, old, otherRef, noClaim, occupied, uuid.Nil} {
		if answer(acct) {
			t.Fatalf("account %s answered a dispatch before any claim", acct)
		}
	}
	r := f.extAdvRunIn(recent)
	f.baseOwnSeedEntry(r, "main", StateLive, 0)
	f.extAdvSeedClaim(r, DispatchPathQueue, time.Minute)
	fr := f.extAdvRunIn(failed)
	merged(fr)
	f.extAdvSeedClaim(fr, DispatchPathQueue, time.Minute)
	if err := f.store.MarkMergeDispatchFailed(ctx, fr, "timeout"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	ir := f.extAdvRunIn(inline)
	merged(ir)
	f.extAdvSeedClaim(ir, DispatchPathInline, time.Minute)
	or := f.extAdvRunIn(old)
	merged(or)
	f.extAdvSeedClaim(or, DispatchPathQueue, 2*within)
	xr := f.extAdvRunIn(otherRef)
	f.baseOwnSeedEntry(xr, "release", StateLive, 0)
	f.extAdvSeedClaim(xr, DispatchPathQueue, time.Minute)
	f.baseOwnSeedEntry(f.extAdvRunIn(noClaim), "main", StateLive, 0)
	occ := f.extAdvRunIn(occupied)
	f.baseOwnSeedOccupancy(occ, "main", true)
	f.extAdvSeedClaim(occ, DispatchPathInline, 2*within)

	for acct, want := range map[uuid.UUID]bool{recent: true, failed: true, inline: true, occupied: true,
		old: false, otherRef: false, noClaim: false, uuid.Nil: false} {
		if got := answer(acct); got != want {
			t.Errorf("account %s answered %v, want %v", acct, got, want)
		}
	}
	if _, err := f.store.ExternalAdvanceDispatchWithin(ctx, mainBase(), 0); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("zero look-back err = %v, want ErrInvalidRequest", err)
	}
	if _, err := f.store.ExternalAdvanceDispatchWithin(ctx, Base{Repo: testRepo}, within); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("invalid base err = %v, want ErrInvalidRequest", err)
	}
}

// extAdvSeedWindow seeds a window on base by construction: in effect when
// effective; closed with closeReason and mergeSHA when closeReason is set.
func (f *fixture) extAdvSeedWindow(base Base, pr int64, effective bool, closeReason, mergeSHA string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_windows
  (account_id, repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds, effective_at,
   closed_at, close_reason, merge_commit_sha)
VALUES ($1, $2, $3, $4, $5, 'operator:alice', 600, 600, CASE WHEN $6 THEN clock_timestamp() END,
  CASE WHEN $7 <> '' THEN clock_timestamp() END, NULLIF($7, ''), NULLIF($8, ''))
RETURNING id`, acctArg(base.AccountID), base.Repo, base.BaseRef, pr, prURL(pr), effective, closeReason, mergeSHA).Scan(&id); err != nil {
		f.t.Fatalf("seed window: %v", err)
	}
	return id
}

// TestMergeWindowsForAdvance: IN-EFFECT windows only. A standing in-effect
// window and a window closed pr_merged at the tip are returned; a waiting
// window, a window closed at another commit, a waiting window closed at the
// tip and another base's window are not.
func TestMergeWindowsForAdvance(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if got, err := f.store.MergeWindowsForAdvance(ctx, testRepo, "main", "T"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty read = %v, %v; want an empty non-nil list", got, err)
	}
	inEffect, waiting, closedAtTip := f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount()
	closedElsewhere, waitingClosedAtTip, otherBase := f.extAdvAccount(), f.extAdvAccount(), f.extAdvAccount()
	wantIn := f.extAdvSeedWindow(extAdvBase(inEffect), 9, true, "", "")
	f.extAdvSeedWindow(extAdvBase(waiting), 9, false, "", "")
	wantClosed := f.extAdvSeedWindow(extAdvBase(closedAtTip), 9, true, WindowClosePRMerged, "T")
	f.extAdvSeedWindow(extAdvBase(closedElsewhere), 9, true, WindowClosePRMerged, "other")
	f.extAdvSeedWindow(extAdvBase(waitingClosedAtTip), 9, false, WindowClosePRMerged, "T")
	release := extAdvBase(otherBase)
	release.BaseRef = "release"
	f.extAdvSeedWindow(release, 9, true, "", "")

	got, err := f.store.MergeWindowsForAdvance(ctx, testRepo, "main", "T")
	if err != nil {
		t.Fatalf("MergeWindowsForAdvance: %v", err)
	}
	ids := map[uuid.UUID]bool{}
	for _, w := range got {
		ids[w.ID] = true
	}
	if len(got) != 2 || !ids[wantIn] || !ids[wantClosed] {
		t.Fatalf("windows = %+v; want exactly the in-effect %s and the closed-at-tip %s", got, wantIn, wantClosed)
	}
	if _, err := f.store.MergeWindowsForAdvance(ctx, testRepo, "main", ""); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty tip err = %v, want ErrInvalidRequest", err)
	}
}

// TestExternalAdvance_BaseAndReadValidation: a record answers its own base,
// and the two base-scoped reads refuse a malformed base before any query.
func TestExternalAdvance_BaseAndReadValidation(t *testing.T) {
	f := newFixture(t)
	a := f.extAdvAccount()
	adv, _ := f.extAdvRecord(f.store, extAdvExternal(extAdvBase(a), "t1"))
	if got := adv.Base(); got != extAdvBase(a) {
		t.Fatalf("Base() = %+v, want %+v", got, extAdvBase(a))
	}
	ctx := context.Background()
	for name, bad := range map[string]Base{
		"empty repo":          {BaseRef: "main"},
		"empty base ref":      {Repo: testRepo},
		"unparseable account": {AccountID: "acct", Repo: testRepo, BaseRef: "main"},
	} {
		if _, err := f.store.ExternalAdvanceRecorded(ctx, bad, "t1"); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("ExternalAdvanceRecorded(%s) err = %v, want ErrInvalidRequest", name, err)
		}
		if _, err := f.store.ExternalAdvancesForBase(ctx, bad, 10); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("ExternalAdvancesForBase(%s) err = %v, want ErrInvalidRequest", name, err)
		}
	}
}

// TestExternalAdvance_UnreachableDatabaseFails: every read and the write
// surface a database failure as an error, never as an empty answer or a
// false "not recorded" (the push observer must not read an unreachable store
// as "nothing owned").
func TestExternalAdvance_UnreachableDatabaseFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, f.pool.Config())
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	pool.Close()
	s := NewPostgresStore(pool)
	failed := func(name string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s on a closed pool: err = %v, want a database error", name, err)
		}
	}
	ok, err := s.ExternalAdvanceRecorded(ctx, mainBase(), "t1")
	failed("ExternalAdvanceRecorded", err)
	if ok {
		t.Error("ExternalAdvanceRecorded on a closed pool answered recorded")
	}
	list, err := s.ExternalAdvancesForBase(ctx, mainBase(), 10)
	failed("ExternalAdvancesForBase", err)
	owned, err := s.OwnedBasesForRef(ctx, testRepo, "main")
	failed("OwnedBasesForRef", err)
	windows, err := s.MergeWindowsForAdvance(ctx, testRepo, "main", "t1")
	failed("MergeWindowsForAdvance", err)
	dispatched, err := s.ExternalAdvanceDispatchWithin(ctx, mainBase(), time.Hour)
	failed("ExternalAdvanceDispatchWithin", err)
	if dispatched {
		t.Error("ExternalAdvanceDispatchWithin on a closed pool answered a dispatch")
	}
	if list != nil || owned != nil || windows != nil {
		t.Errorf("failed reads answered rows: %v, %v, %v; want nil", list, owned, windows)
	}
	_, recorded, err := s.RecordExternalAdvance(ctx, extAdvExternal(mainBase(), "t1"))
	failed("RecordExternalAdvance", err)
	if recorded {
		t.Error("RecordExternalAdvance on a closed pool answered recorded")
	}
}

// TestRecordExternalAdvance_InTransactionFailuresWriteNothing: a failure at
// each in-transaction step (the run scope read, the window scope read, the
// insert, and the read-back of a swallowed insert) is an error naming the
// step, runs no Record and writes no row. Each case breaks ONE step in the
// per-test database by construction and restores it afterwards.
func TestRecordExternalAdvance_InTransactionFailuresWriteNothing(t *testing.T) {
	f := newFixture(t)
	runID := f.run()
	winID := f.extAdvSeedWindow(mainBase(), 7, true, "", "")
	f.exec(`CREATE FUNCTION mq_ext_adv_raise() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`)
	f.exec(`CREATE FUNCTION mq_ext_adv_skip() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`)
	for _, c := range []struct {
		name, breakSQL, restoreSQL, wantErr string
		mutate                              func(*ExternalAdvanceRequest)
	}{
		{
			name: "run scope read", wantErr: "read attributed run scope",
			breakSQL: `ALTER TABLE runs RENAME TO runs_unreadable`, restoreSQL: `ALTER TABLE runs_unreadable RENAME TO runs`,
			mutate: func(r *ExternalAdvanceRequest) {
				r.Attribution, r.Basis, r.AttributedRunID = AttributionFishhawk, BasisDispatchSettled, &runID
			},
		},
		{
			name: "window scope read", wantErr: "read merge window scope",
			breakSQL:   `ALTER TABLE merge_windows RENAME TO merge_windows_unreadable`,
			restoreSQL: `ALTER TABLE merge_windows_unreadable RENAME TO merge_windows`,
			mutate:     func(r *ExternalAdvanceRequest) { r.WindowID = &winID },
		},
		{
			name: "insert", wantErr: "insert external advance",
			breakSQL: `CREATE TRIGGER mq_ext_adv_break BEFORE INSERT ON merge_queue_external_advances
FOR EACH ROW EXECUTE FUNCTION mq_ext_adv_raise()`,
			restoreSQL: `DROP TRIGGER mq_ext_adv_break ON merge_queue_external_advances`,
		},
		{
			name: "read-back of a swallowed insert", wantErr: "read recorded external advance",
			breakSQL: `CREATE TRIGGER mq_ext_adv_break BEFORE INSERT ON merge_queue_external_advances
FOR EACH ROW EXECUTE FUNCTION mq_ext_adv_skip()`,
			restoreSQL: `DROP TRIGGER mq_ext_adv_break ON merge_queue_external_advances`,
		},
	} {
		req := extAdvExternal(mainBase(), "t1")
		if c.mutate != nil {
			c.mutate(&req)
		}
		calls := 0
		req.Record = extAdvAuditRecord(&calls)
		f.exec(c.breakSQL)
		_, recorded, err := f.store.RecordExternalAdvance(context.Background(), req)
		f.exec(c.restoreSQL)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) || errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want an error naming %q", c.name, err, c.wantErr)
		}
		if recorded || calls != 0 {
			t.Errorf("%s: recorded %v, Record calls %d; want false and 0", c.name, recorded, calls)
		}
		if n, a := f.extAdvRows(), f.extAdvAuditRows(); n != 0 || a != 0 {
			t.Fatalf("%s: rows %d, audit rows %d; want 0 and 0", c.name, n, a)
		}
	}
	// Control: with every step restored the same request records.
	if _, recorded := f.extAdvRecord(f.store, extAdvExternal(mainBase(), "t1")); !recorded {
		t.Fatal("control: the restored store did not record")
	}
}
