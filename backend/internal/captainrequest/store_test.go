package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// openRow is a hand-written open projection row.
func openRow(seq int64, account *uuid.UUID, kind Kind, n int64, repo, subject string) Row {
	return Row{
		RaisedSequence: seq, RaisedEntryHash: fmt.Sprintf("h%d", seq), AccountID: account, Kind: kind, Number: n,
		Repository: repo, RaisedBySubject: subject, RaisedByActorKind: "agent", Topic: "t", State: StateOpen,
		RaisedAt: testBase, LastAppliedSequence: seq,
	}
}

// closed returns r closed to state by the terminal entry at seq.
func closed(r Row, state State, seq int64) Row {
	at := testBase.Add(time.Hour)
	r.State, r.TerminalSequence, r.ClosedAt, r.LastAppliedSequence = state, &seq, &at, seq
	return r
}

// TestStore_UpsertIsMonotonic: a stale open projection written after the
// terminal one is a no-op, a replay of the terminal projection is a no-op, and
// a strictly newer projection applies.
// COUNTERFACTUAL: drop the upsert's WHERE guard -> the stale open row regresses
// the dismissed row to open -> red.
func TestStore_UpsertIsMonotonic(t *testing.T) {
	s := NewStore(pgtest.NewPool(t))
	ctx := context.Background()
	open := openRow(10, nil, KindDecision, 1, "o/r", "agent:a")
	term := closed(open, StateDismissed, 12)
	if err := s.Upsert(ctx, term); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert(ctx, open); err != nil {
		t.Fatalf("stale upsert must be a no-op, not an error: %v", err)
	}
	got, err := s.Get(ctx, nil, ID{KindDecision, 1})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, term) {
		t.Fatalf("after a stale upsert row = %+v, want the terminal row %+v", got, term)
	}
	// An open row projected first is moved forward by the terminal projection.
	open2 := openRow(20, nil, KindAction, 1, "o/r", "agent:a")
	if err := s.Upsert(ctx, open2); err != nil {
		t.Fatal(err)
	}
	term2 := closed(open2, StateDone, 21)
	if err := s.Upsert(ctx, term2); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, nil, ID{KindAction, 1}); got.State != StateDone || got.LastAppliedSequence != 21 {
		t.Errorf("forward upsert row = %+v, want done at 21", got)
	}
}

// TestStore_InsertGetListTruncate covers the plain reads and writes: Insert
// never overwrites, Get selects by account and ID (nil = untenanted), List
// filters and orders by raised sequence, Truncate empties the index.
func TestStore_InsertGetListTruncate(t *testing.T) {
	pool := pgtest.NewPool(t)
	s := NewStore(pool)
	ctx := context.Background()
	acct := newAccounts(t, pool, 1)[0]
	rows := []Row{
		openRow(3, &acct, KindDecision, 1, "o/a", "agent:x"),
		openRow(1, nil, KindDecision, 1, "o/a", "agent:x"),
		closed(openRow(2, nil, KindAction, 1, "o/b", "agent:y"), StateDone, 4),
		openRow(5, nil, KindDecision, 2, "o/a", "agent:y"),
	}
	for _, r := range rows {
		if err := s.Insert(ctx, r); err != nil {
			t.Fatalf("insert %d: %v", r.RaisedSequence, err)
		}
	}
	if err := s.Insert(ctx, rows[0]); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second Insert of one row = %v, want a unique violation (Insert never overwrites)", err)
	}
	dupID := openRow(9, nil, KindDecision, 1, "o/z", "agent:z")
	if err := s.Insert(ctx, dupID); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("Insert of a second untenanted D1 = %v, want captain_requests_id_key (23505)", err)
	}
	if got, err := s.Get(ctx, &acct, ID{KindDecision, 1}); err != nil || got.RaisedSequence != 3 {
		t.Errorf("Get(acct, D1) = %d, %v; want sequence 3", got.RaisedSequence, err)
	}
	if got, err := s.Get(ctx, nil, ID{KindDecision, 1}); err != nil || got.RaisedSequence != 1 {
		t.Errorf("Get(untenanted, D1) = %d, %v; want sequence 1", got.RaisedSequence, err)
	}
	if got, err := s.Get(ctx, nil, ID{KindAction, 1}); err != nil || !reflect.DeepEqual(got, rows[2]) {
		t.Errorf("Get(A1) = %+v, %v; want %+v", got, err, rows[2])
	}
	if _, err := s.Get(ctx, nil, ID{KindDecision, 7}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get(D7) err = %v, want ErrNotFound", err)
	}

	list := func(f ListFilter) string {
		t.Helper()
		got, err := s.List(ctx, f)
		if err != nil {
			t.Fatalf("List(%+v): %v", f, err)
		}
		var seqs []int64
		for _, r := range got {
			seqs = append(seqs, r.RaisedSequence)
		}
		return fmt.Sprint(seqs)
	}
	for _, tc := range []struct {
		f    ListFilter
		want string
	}{
		// The account tri-state, on the admin pool, which bypasses row-level
		// security: a nil Account is the untenanted partition, as for Get,
		// never every account. COUNTERFACTUAL: read a nil Account as "any"
		// ($2::uuid IS NULL OR account_id = $2) -> the {} row lists
		// [1 2 3 5] -> red.
		{ListFilter{}, "[1 2 5]"},
		{ListFilter{Repository: "o/a"}, "[1 5]"},
		{ListFilter{Account: &acct}, "[3]"},
		{ListFilter{AnyAccount: true}, "[1 2 3 5]"},
		{ListFilter{AnyAccount: true, Repository: "o/a"}, "[1 3 5]"},
		{ListFilter{AnyAccount: true, State: StateOpen}, "[1 3 5]"},
		{ListFilter{AnyAccount: true, State: StateDone}, "[2]"},
		{ListFilter{AnyAccount: true, Kind: KindAction}, "[2]"},
		{ListFilter{AnyAccount: true, RaisedBy: "agent:y"}, "[2 5]"},
		{ListFilter{AnyAccount: true, Repository: "o/a", RaisedBy: "agent:x", State: StateOpen}, "[1 3]"},
		{ListFilter{AnyAccount: true, Limit: 2}, "[1 2]"},
	} {
		if got := list(tc.f); got != tc.want {
			t.Errorf("List(%+v) = %s, want %s", tc.f, got, tc.want)
		}
	}
	if _, err := s.List(ctx, ListFilter{AnyAccount: true, Account: &acct}); err == nil {
		t.Error("List with AnyAccount and Account = nil error, want the exclusive-filter refusal")
	}
	if err := s.Truncate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := list(ListFilter{AnyAccount: true}); got != "[]" {
		t.Errorf("after Truncate List = %s, want []", got)
	}
}
