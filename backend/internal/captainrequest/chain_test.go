package captainrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// testBase is the fixed timestamp chain fixtures start from. It is whole
// seconds, so it survives Postgres' microsecond timestamptz unchanged.
var testBase = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// entry builds an in-memory chain entry for the pure fold tests.
func entry(seq int64, account *uuid.UUID, category, subject string, payload string) *audit.Entry {
	k := audit.ActorUser
	s := subject
	return &audit.Entry{
		Sequence: seq, AccountID: account, Category: category, ActorKind: &k, ActorSubject: &s,
		Payload: json.RawMessage(payload), EntryHash: fmt.Sprintf("hash-%d", seq),
		Timestamp: testBase.Add(time.Duration(seq) * time.Second),
	}
}

func raisedJSON(repo string, kind Kind, n int64) string {
	id := ID{Kind: kind, Number: n}.String()
	if kind == KindDecision {
		return fmt.Sprintf(`{"repository":%q,"kind":"decision","number":%d,"id":%q,"question":"Pick one?",`+
			`"options":[{"key":"A","label":"one","recommended":true},{"key":"B","label":"two"}],"topic":"t%d"}`, repo, n, id, n)
	}
	return fmt.Sprintf(`{"repository":%q,"kind":"action","number":%d,"id":%q,"step":"Restart the stack"}`, repo, n, id)
}

func refJSON(repo string, kind Kind, n int64, rest string) string {
	return fmt.Sprintf(`{"repository":%q,"kind":%q,"number":%d,%s}`, repo, kind, n, rest)
}

// TestFold_FirstTerminalWins: an answer followed by a dismissal of the same
// request folds to answered at the answer's sequence, and the dismissal is
// skipped as later_terminal_ignored (ADR-159 D4).
// COUNTERFACTUAL: make fold apply the LAST terminal (drop the
// `r.Terminal != nil` skip) -> the state is dismissed at sequence 3 -> red.
func TestFold_FirstTerminalWins(t *testing.T) {
	f, err := fold([]*audit.Entry{
		// Deliberately out of order: fold sorts by sequence.
		entry(3, nil, CategoryDismissed, "user:b", refJSON("o/r", KindDecision, 1, `"route":"dismiss","reason":"moot","note":"n","credential_kind":"session","confirmed":false,"flags":{"answered_by_raiser":false,"non_session_credential":false,"not_sitting_captain":false}`)),
		entry(1, nil, CategoryRaised, "agent:x", raisedJSON("o/r", KindDecision, 1)),
		entry(2, nil, CategoryAnswered, "user:a", refJSON("o/r", KindDecision, 1, `"choice":"B","credential_kind":"session","confirmed":true,"flags":{"answered_by_raiser":false,"non_session_credential":false,"not_sitting_captain":true}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	r := f.Lookup(nil, ID{Kind: KindDecision, Number: 1})
	if r == nil {
		t.Fatal("D1 not folded")
	}
	if r.State != StateAnswered || r.Terminal == nil || r.Terminal.Sequence != 2 || r.Answered == nil || r.Dismissed != nil {
		t.Fatalf("D1 = state %s terminal %+v answered %v dismissed %v; want answered at sequence 2 only", r.State, r.Terminal, r.Answered, r.Dismissed)
	}
	if !r.Answered.Flags.NotSittingCaptain || !r.Answered.Confirmed || r.Terminal.ActorSubject != "user:a" {
		t.Errorf("answered payload = %+v actor %q; want the recorded flags and actor", r.Answered, r.Terminal.ActorSubject)
	}
	if got := f.Count(SkipIgnored); got != 1 {
		t.Errorf("later_terminal_ignored = %d, want 1", got)
	}
	row := r.Row()
	if row.State != StateAnswered || row.TerminalSequence == nil || *row.TerminalSequence != 2 || row.LastAppliedSequence != 2 ||
		row.ClosedAt == nil || !row.ClosedAt.Equal(testBase.Add(2*time.Second)) || row.RaisedBySubject != "agent:x" || row.Topic != "t1" {
		t.Errorf("row = %+v; want answered, terminal 2, last applied 2, closed at the answer's time, raiser agent:x, topic t1", row)
	}
}

// TestFold_TerminalStates: each terminal category folds to its state; an
// action answered "declined" is declined, "done" is done; a retirement keeps
// its predicate and superseded_by on the row.
// COUNTERFACTUAL: derive every answered state as StateAnswered -> the action
// rows are red.
func TestFold_TerminalStates(t *testing.T) {
	f, err := fold([]*audit.Entry{
		entry(1, nil, CategoryRaised, "s", raisedJSON("o/r", KindAction, 1)),
		entry(2, nil, CategoryRaised, "s", raisedJSON("o/r", KindAction, 2)),
		entry(3, nil, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 1)),
		entry(4, nil, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 2)),
		entry(5, nil, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 3)),
		entry(6, nil, CategoryAnswered, "u", refJSON("o/r", KindAction, 1, `"choice":"declined","reason":"no"`)),
		entry(7, nil, CategoryAnswered, "u", refJSON("o/r", KindAction, 2, `"choice":"done"`)),
		entry(8, nil, CategoryWithdrawn, "s", refJSON("o/r", KindDecision, 1, `"route":"withdraw","reason":"moot","note":"n"`)),
		entry(9, nil, CategoryRetired, "", refJSON("o/r", KindDecision, 2, `"predicate":"superseded","superseded_by":"D3","evidence":{"sequence":5}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[ID]State{
		{KindAction, 1}: StateDeclined, {KindAction, 2}: StateDone,
		{KindDecision, 1}: StateWithdrawn, {KindDecision, 2}: StateRetired, {KindDecision, 3}: StateOpen,
	}
	for id, st := range want {
		if r := f.Lookup(nil, id); r == nil || r.State != st {
			t.Errorf("%s folded to %v, want %s", id, r, st)
		}
	}
	row := f.Lookup(nil, ID{KindDecision, 2}).Row()
	if row.RetirePredicate != "superseded" || row.SupersededBy != "D3" {
		t.Errorf("retired row predicate %q superseded_by %q, want superseded / D3", row.RetirePredicate, row.SupersededBy)
	}
	if open := f.Lookup(nil, ID{KindDecision, 3}).Row(); open.TerminalSequence != nil || open.ClosedAt != nil || open.LastAppliedSequence != 5 {
		t.Errorf("open row = %+v, want no terminal and last applied = raised sequence 5", open)
	}
	if len(f.Skipped) != 0 {
		t.Errorf("skipped = %+v, want none", f.Skipped)
	}
}

// TestFold_SkipsOrphanAndUndecodable: a terminal with no raised entry, a
// terminal naming another repository, an undecodable payload, a raised entry
// whose id disagrees with its number, a route that does not match its
// category and an unknown predicate are each skipped, never applied.
// COUNTERFACTUAL: drop the repository comparison -> D1 closes -> red; drop the
// id-consistency check -> D9 is folded -> red; accept any route -> D1 closes
// withdrawn -> red.
func TestFold_SkipsOrphanAndUndecodable(t *testing.T) {
	acct := uuid.New()
	f, err := fold([]*audit.Entry{
		entry(1, nil, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 1)),
		entry(2, nil, CategoryAnswered, "u", refJSON("o/r", KindDecision, 5, `"choice":"A"`)),                       // orphan: no D5
		entry(3, &acct, CategoryAnswered, "u", refJSON("o/r", KindDecision, 1, `"choice":"A"`)),                     // orphan: other account
		entry(4, nil, CategoryAnswered, "u", refJSON("o/other", KindDecision, 1, `"choice":"A"`)),                   // orphan: other repository
		entry(5, nil, CategoryAnswered, "u", `{not json`),                                                           // undecodable
		entry(6, nil, CategoryRaised, "s", `{"repository":"o/r","kind":"decision","number":9,"id":"D8"}`),           // undecodable: id mismatch
		entry(7, nil, CategoryWithdrawn, "s", refJSON("o/r", KindDecision, 1, `"route":"dismiss","reason":"moot"`)), // undecodable: wrong route
		entry(8, nil, CategoryRetired, "", refJSON("o/r", KindDecision, 1, `"predicate":"whenever"`)),               // undecodable: predicate
		entry(9, nil, CategoryRaised, "s", `{"repository":"","kind":"decision","number":2,"id":"D2"}`),              // undecodable: no repository
		entry(10, nil, CategoryAnswered, "u", refJSON("o/r", KindDecision, 0, `"choice":"A"`)),                      // undecodable: number 0
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := f.Lookup(nil, ID{KindDecision, 1}); r == nil || !r.Open() {
		t.Fatalf("D1 = %+v, want open (no skipped entry may close it)", r)
	}
	if f.Lookup(nil, ID{KindDecision, 9}) != nil || f.Lookup(nil, ID{KindDecision, 8}) != nil || f.Lookup(nil, ID{KindDecision, 2}) != nil {
		t.Error("an undecodable raised entry was folded")
	}
	if got := f.Count(SkipOrphan); got != 3 {
		t.Errorf("orphan_terminal = %d, want 3", got)
	}
	if got := f.Count(SkipUndecodable); got != 6 {
		t.Errorf("undecodable = %d, want 6 (%+v)", got, f.Skipped)
	}
}

// TestFold_DuplicateRaisedIsErrDuplicateID: two raised entries with one
// (account, kind, number) fail the fold; the same number in another account
// or kind does not.
// COUNTERFACTUAL: delete the duplicate check -> the second raise overwrites
// the first and fold returns nil -> red.
func TestFold_DuplicateRaisedIsErrDuplicateID(t *testing.T) {
	acct := uuid.New()
	ok := []*audit.Entry{
		entry(1, nil, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 1)),
		entry(2, &acct, CategoryRaised, "s", raisedJSON("o/r", KindDecision, 1)),
		entry(3, nil, CategoryRaised, "s", raisedJSON("o/r", KindAction, 1)),
	}
	if _, err := fold(ok); err != nil {
		t.Fatalf("distinct accounts and kinds: %v", err)
	}
	_, err := fold(append(ok, entry(4, nil, CategoryRaised, "s", raisedJSON("o/other", KindDecision, 1))))
	if !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("duplicate D1 err = %v, want ErrDuplicateID", err)
	}
}

// TestFoldOne_NotFound: a request with no raised entry is ErrNotFound.
func TestFoldOne_NotFound(t *testing.T) {
	_, err := foldOne([]*audit.Entry{entry(1, nil, CategoryAnswered, "u", refJSON("o/r", KindDecision, 1, `"choice":"A"`))}, nil, ID{KindDecision, 1})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestRaisedPayload_RoundTrip: NewRaisedPayload assigns option keys in order
// and Input reconstructs the body the raise compares for collapse.
func TestRaisedPayload_RoundTrip(t *testing.T) {
	in := &RaiseInput{Kind: KindDecision, Repository: "o/r", Question: "Q?", Topic: "t",
		Options: []Option{{Label: "x"}, {Label: "y", Recommended: true}, {Label: "z"}}}
	p := NewRaisedPayload(ID{KindDecision, 4}, in)
	if p.ID != "D4" || p.Number != 4 || p.Options[2].Key != "C" || !p.Options[1].Recommended {
		t.Fatalf("payload = %+v", p)
	}
	if got := p.Input(); fmt.Sprint(*got) != fmt.Sprint(*in) {
		t.Errorf("Input() = %+v, want %+v", *got, *in)
	}
}

// TestEvidence_Empty: a sequence, or an observed state with its time, is
// evidence; anything less is empty and retires nothing.
func TestEvidence_Empty(t *testing.T) {
	now := testBase
	for _, tc := range []struct {
		e    Evidence
		want bool
	}{
		{Evidence{}, true},
		{Evidence{ObservedState: "merged"}, true},
		{Evidence{ObservedAt: &now}, true},
		{Evidence{Sequence: 7}, false},
		{Evidence{ObservedState: "merged", ObservedAt: &now}, false},
	} {
		if got := tc.e.Empty(); got != tc.want {
			t.Errorf("%+v.Empty() = %v, want %v", tc.e, got, tc.want)
		}
	}
}

// TestCategoryIn_NamesEveryCategory pins the SQL literal list to
// AllCategories, so a reader cannot silently miss a category.
func TestCategoryIn_NamesEveryCategory(t *testing.T) {
	for _, c := range AllCategories {
		if !strings.Contains(categoryIn, "'"+c+"'") {
			t.Errorf("categoryIn does not name %s", c)
		}
	}
	if n := strings.Count(categoryIn, "'captain_request_"); n != len(AllCategories) {
		t.Errorf("categoryIn names %d categories, want %d", n, len(AllCategories))
	}
}

// TestAppendEntry_RefusesUnknownCategory: an unknown category is refused before
// the transaction is touched (a nil tx would panic if it were).
func TestAppendEntry_RefusesUnknownCategory(t *testing.T) {
	if _, err := appendEntry(context.Background(), nil, AppendParams{Category: "captain_request_reopened"}); err == nil {
		t.Fatal("unknown category appended")
	}
}

// newAccounts inserts n account rows (audit_entries.account_id is a foreign
// key) and returns their IDs.
func newAccounts(t *testing.T, pool *pgxpool.Pool, n int) []uuid.UUID {
	t.Helper()
	out := make([]uuid.UUID, n)
	for i := range out {
		out[i] = uuid.New()
		if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`,
			out[i], "cr-"+out[i].String()); err != nil {
			t.Fatalf("seed account: %v", err)
		}
	}
	return out
}

// seedEntry appends one hand-written entry on account's global chain through
// audit.AppendGlobalChainedTx, bypassing the Desk.
func seedEntry(t *testing.T, pool *pgxpool.Pool, account *uuid.UUID, category, subject string, at time.Time, payload string) *audit.Entry {
	t.Helper()
	var out *audit.Entry
	if err := pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
		k := audit.ActorUser
		s := subject
		var err error
		out, err = audit.AppendGlobalChainedTx(context.Background(), tx, audit.GlobalChainAppendParams{
			Timestamp: at, Category: category, ActorKind: &k, ActorSubject: &s, Payload: json.RawMessage(payload), AccountID: account,
		})
		return err
	}); err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	return out
}

// TestMaxNumber_OrdersNumericallyAndSkipsMalformed (approval condition C3):
// raised D9 and D10 make the max 10, not the text max "9"; a malformed number
// (a string, a leading zero, 19 digits) is skipped without a cast error;
// another account, another kind and the untenanted partition are separate
// counters.
// COUNTERFACTUAL: compare as text (MAX(payload->>'number')) -> 9 -> red; drop
// the regular-expression guard -> the cast fails on "x" -> red.
func TestMaxNumber_OrdersNumericallyAndSkipsMalformed(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	accts := newAccounts(t, pool, 2)
	acct, other := accts[0], accts[1]
	seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, raisedJSON("o/r", KindDecision, 9))
	seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, raisedJSON("o/r", KindDecision, 10))
	for _, n := range []string{`"x"`, `"010"`, `"1234567890123456789"`} {
		seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, `{"repository":"o/r","kind":"decision","number":`+n+`,"id":"D0"}`)
	}
	seedEntry(t, pool, &other, CategoryRaised, "s", testBase, raisedJSON("o/r", KindDecision, 99))
	seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, raisedJSON("o/r", KindAction, 50))
	seedEntry(t, pool, &acct, CategoryAnswered, "s", testBase, refJSON("o/r", KindDecision, 77, `"choice":"A"`))

	for _, tc := range []struct {
		account *uuid.UUID
		kind    Kind
		want    int64
	}{
		{&acct, KindDecision, 10}, {&acct, KindAction, 50}, {&other, KindDecision, 99}, {&other, KindAction, 0}, {nil, KindDecision, 0},
	} {
		got, err := maxNumber(ctx, pool, tc.account, tc.kind)
		if err != nil {
			t.Fatalf("maxNumber(%v, %s): %v", tc.account, tc.kind, err)
		}
		if got != tc.want {
			t.Errorf("maxNumber(%v, %s) = %d, want %d", tc.account, tc.kind, got, tc.want)
		}
	}
}

// seedRunEntry appends one hand-written entry on a run's per-run chain
// through audit.AppendChainedTx, which stamps the run's account on it.
func seedRunEntry(t *testing.T, pool *pgxpool.Pool, runID, category, subject string, at time.Time, payload string) *audit.Entry {
	t.Helper()
	var out *audit.Entry
	if err := pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
		k := audit.ActorUser
		s := subject
		var err error
		out, err = audit.AppendChainedTx(context.Background(), tx, audit.ChainAppendParams{
			RunID: uuid.MustParse(runID), Timestamp: at, Category: category, ActorKind: &k, ActorSubject: &s, Payload: json.RawMessage(payload),
		})
		return err
	}); err != nil {
		t.Fatalf("seed per-run %s: %v", category, err)
	}
	return out
}

// TestReaders_ScopeToAccountRepositoryAndRequest: readRepositoryEntries
// returns one repository's entries on one account's chain, and
// readRequestEntries one request's, each in sequence order; a per-run entry
// and an unrelated category are never read. The per-run entry is a
// captain-request category on a run of the SAME account, naming the same
// repository and request, so only `run_id IS NULL` excludes it.
// COUNTERFACTUAL: drop `account_id IS NOT DISTINCT FROM $1` -> the other
// account's entry is read -> red; drop the repository comparison -> o/b's
// entry is read -> red; drop `run_id IS NULL` from chainScope -> the per-run
// dismissal is read by both readers -> red.
func TestReaders_ScopeToAccountRepositoryAndRequest(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	accts := newAccounts(t, pool, 2)
	acct, other := accts[0], accts[1]
	e1 := seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, raisedJSON("o/a", KindDecision, 1))
	seedEntry(t, pool, &acct, CategoryRaised, "s", testBase, raisedJSON("o/b", KindDecision, 2))
	seedEntry(t, pool, &other, CategoryRaised, "s", testBase, raisedJSON("o/a", KindDecision, 1))
	e4 := seedEntry(t, pool, &acct, CategoryAnswered, "u", testBase, refJSON("o/a", KindDecision, 1, `"choice":"A"`))
	seedEntry(t, pool, &acct, "token_issued", "u", testBase, `{"repository":"o/a","kind":"decision","number":1}`)
	perRun := seedRunEntry(t, pool, seedRun(t, pool, &acct, "o/a"), CategoryDismissed, "u", testBase,
		refJSON("o/a", KindDecision, 1, `"route":"dismiss","reason":"moot","note":"n"`))
	if perRun.AccountID == nil || *perRun.AccountID != acct || perRun.RunID == nil {
		t.Fatalf("precondition: per-run entry must carry the run and account %s: %+v", acct, perRun)
	}

	seqs := func(es []*audit.Entry) []int64 {
		var out []int64
		for _, e := range es {
			out = append(out, e.Sequence)
		}
		return out
	}
	repo, err := readRepositoryEntries(ctx, pool, &acct, "o/a")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(seqs(repo)), fmt.Sprint([]int64{e1.Sequence, e4.Sequence}); got != want {
		t.Errorf("readRepositoryEntries = %s, want %s", got, want)
	}
	req, err := readRequestEntries(ctx, pool, &acct, ID{KindDecision, 1})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(seqs(req)), fmt.Sprint([]int64{e1.Sequence, e4.Sequence}); got != want {
		t.Errorf("readRequestEntries = %s, want %s", got, want)
	}
	if req[0].ActorSubject == nil || *req[0].ActorSubject != "s" || req[0].ActorKind == nil || *req[0].ActorKind != audit.ActorUser {
		t.Errorf("actor columns not scanned: %+v", req[0])
	}
	r, err := foldOne(req, &acct, ID{KindDecision, 1})
	if err != nil || r.State != StateAnswered {
		t.Errorf("foldOne = %+v, %v; want answered", r, err)
	}
	if got, _ := readRequestEntries(ctx, pool, nil, ID{KindDecision, 1}); len(got) != 0 {
		t.Errorf("untenanted readRequestEntries = %d entries, want 0", len(got))
	}
}

// TestAppendEntry_WritesGlobalChainEntry: appendEntry writes a run-less entry
// with the actor columns and a payload the fold reads back.
func TestAppendEntry_WritesGlobalChainEntry(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	acct := newAccounts(t, pool, 1)[0]
	in := &RaiseInput{Kind: KindAction, Repository: "o/r", Step: "Restart"}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := appendEntry(ctx, tx, AppendParams{AccountID: &acct, Category: CategoryRaised, ActorKind: audit.ActorAgent,
			ActorSubject: "agent:run", Payload: NewRaisedPayload(ID{KindAction, 1}, in), At: testBase})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	es, err := readRequestEntries(ctx, pool, &acct, ID{KindAction, 1})
	if err != nil || len(es) != 1 {
		t.Fatalf("read back = %d, %v", len(es), err)
	}
	r, err := foldOne(es, &acct, ID{KindAction, 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.RaisedBySubject != "agent:run" || r.RaisedByActorKind != "agent" || r.Raised.Step != "Restart" || !r.RaisedAt.Equal(testBase) {
		t.Errorf("folded = %+v", r)
	}
}
