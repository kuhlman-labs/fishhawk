package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func listAll(t *testing.T, pool *pgxpool.Pool) []Row {
	t.Helper()
	rows, err := NewStore(pool).List(context.Background(), ListFilter{AnyAccount: true})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestRebuild_ReproducesIndependentlyComputedRows seeds the chain with
// HAND-WRITTEN payloads through audit.AppendGlobalChainedTx (two accounts, two
// repositories; answered, withdrawn, dismissed and superseded requests; a
// second terminal for one ID; an orphan terminal; an undecodable entry), then
// truncates and rebuilds with a page size that splits the chain, and compares
// the index with hand-written Row literals and stats. A stale row in the index
// before the rebuild is gone after it, and a second rebuild without Truncate
// changes nothing.
// COUNTERFACTUAL: make fold apply the LAST terminal -> A's D1 rebuilds as
// dismissed at the later sequence -> red.
func TestRebuild_ReproducesIndependentlyComputedRows(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	accts := newAccounts(t, pool, 2)
	a, b := accts[0], accts[1]
	at := func(i int) time.Time { return testBase.Add(time.Duration(i) * time.Minute) }

	aD1 := seedEntry(t, pool, &a, CategoryRaised, "agent:x", at(1), `{"repository":"o/a","kind":"decision","number":1,"id":"D1","question":"Q?","options":[{"key":"A","label":"a","recommended":true},{"key":"B","label":"b"}],"topic":"deploy"}`)
	aD2 := seedEntry(t, pool, &a, CategoryRaised, "agent:x", at(2), `{"repository":"o/a","kind":"decision","number":2,"id":"D2","question":"Q2?","options":[{"key":"A","label":"a","recommended":true},{"key":"B","label":"b"}]}`)
	aA1 := seedEntry(t, pool, &a, CategoryRaised, "agent:y", at(3), `{"repository":"o/b","kind":"action","number":1,"id":"A1","step":"Restart"}`)
	bD1 := seedEntry(t, pool, &b, CategoryRaised, "agent:z", at(4), `{"repository":"o/a","kind":"decision","number":1,"id":"D1","question":"Q?","options":[{"key":"A","label":"a","recommended":true},{"key":"B","label":"b"}],"topic":"x"}`)
	bD2 := seedEntry(t, pool, &b, CategoryRaised, "agent:z", at(5), `{"repository":"o/a","kind":"decision","number":2,"id":"D2","question":"Q3?","options":[{"key":"A","label":"a","recommended":true},{"key":"B","label":"b"}],"topic":"x","supersedes":"D1"}`)
	ansD1 := seedEntry(t, pool, &a, CategoryAnswered, "user:cap", at(6), `{"repository":"o/a","kind":"decision","number":1,"choice":"B","credential_kind":"session","confirmed":false,"flags":{"answered_by_raiser":false,"non_session_credential":false,"not_sitting_captain":false}}`)
	seedEntry(t, pool, &a, CategoryDismissed, "user:cap", at(7), `{"repository":"o/a","kind":"decision","number":1,"route":"dismiss","reason":"moot","note":"late","credential_kind":"session","confirmed":true,"flags":{"answered_by_raiser":false,"non_session_credential":false,"not_sitting_captain":false}}`)
	wdD2 := seedEntry(t, pool, &a, CategoryWithdrawn, "agent:x", at(8), `{"repository":"o/a","kind":"decision","number":2,"route":"withdraw","reason":"moot","note":"done"}`)
	dsA1 := seedEntry(t, pool, &a, CategoryDismissed, "user:cap", at(9), `{"repository":"o/b","kind":"action","number":1,"route":"dismiss","reason":"misaddressed","note":"n","credential_kind":"static","confirmed":true,"flags":{"answered_by_raiser":false,"non_session_credential":true,"not_sitting_captain":true}}`)
	rtD1 := seedEntry(t, pool, &b, CategoryRetired, "system", at(10), `{"repository":"o/a","kind":"decision","number":1,"predicate":"superseded","superseded_by":"D2","evidence":{"sequence":1}}`)
	seedEntry(t, pool, &a, CategoryAnswered, "user:cap", at(11), `{"repository":"o/a","kind":"decision","number":9,"choice":"A"}`)
	seedEntry(t, pool, &a, CategoryAnswered, "user:cap", at(12), `{"repository":"o/a","kind":"decision"`+`,"number":"one"}`)

	// A stale row the chain does not support: Truncate must drop it.
	if err := NewStore(pool).Insert(ctx, openRow(999999, nil, KindAction, 77, "o/stale", "agent:s")); err != nil {
		t.Fatal(err)
	}

	ptr := func(i int64) *int64 { return &i }
	tp := func(i int) *time.Time { v := at(i); return &v }
	want := []Row{
		{RaisedSequence: aD1.Sequence, RaisedEntryHash: aD1.EntryHash, AccountID: &a, Kind: KindDecision, Number: 1, Repository: "o/a",
			RaisedBySubject: "agent:x", RaisedByActorKind: "user", Topic: "deploy", State: StateAnswered, TerminalSequence: ptr(ansD1.Sequence),
			RaisedAt: at(1), ClosedAt: tp(6), LastAppliedSequence: ansD1.Sequence},
		{RaisedSequence: aD2.Sequence, RaisedEntryHash: aD2.EntryHash, AccountID: &a, Kind: KindDecision, Number: 2, Repository: "o/a",
			RaisedBySubject: "agent:x", RaisedByActorKind: "user", State: StateWithdrawn, TerminalSequence: ptr(wdD2.Sequence),
			RaisedAt: at(2), ClosedAt: tp(8), LastAppliedSequence: wdD2.Sequence},
		{RaisedSequence: aA1.Sequence, RaisedEntryHash: aA1.EntryHash, AccountID: &a, Kind: KindAction, Number: 1, Repository: "o/b",
			RaisedBySubject: "agent:y", RaisedByActorKind: "user", State: StateDismissed, TerminalSequence: ptr(dsA1.Sequence),
			RaisedAt: at(3), ClosedAt: tp(9), LastAppliedSequence: dsA1.Sequence},
		{RaisedSequence: bD1.Sequence, RaisedEntryHash: bD1.EntryHash, AccountID: &b, Kind: KindDecision, Number: 1, Repository: "o/a",
			RaisedBySubject: "agent:z", RaisedByActorKind: "user", Topic: "x", State: StateRetired, TerminalSequence: ptr(rtD1.Sequence),
			RetirePredicate: "superseded", SupersededBy: "D2", RaisedAt: at(4), ClosedAt: tp(10), LastAppliedSequence: rtD1.Sequence},
		{RaisedSequence: bD2.Sequence, RaisedEntryHash: bD2.EntryHash, AccountID: &b, Kind: KindDecision, Number: 2, Repository: "o/a",
			RaisedBySubject: "agent:z", RaisedByActorKind: "user", Topic: "x", Supersedes: "D1", State: StateOpen,
			RaisedAt: at(5), LastAppliedSequence: bD2.Sequence},
	}

	stats, err := Rebuild(ctx, pool, RebuildOptions{Truncate: true, PageSize: 2, Logger: quietLogger})
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	wantStats := RebuildStats{EntriesRead: 12, RowsUpserted: 5, Undecodable: 1, OrphanTerminals: 1, IgnoredTerminals: 1}
	if stats != wantStats {
		t.Errorf("stats = %+v, want %+v", stats, wantStats)
	}
	got := listAll(t, pool)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rebuilt rows:\n%+v\nwant:\n%+v", got, want)
	}

	// Idempotent: a rebuild without Truncate over an up-to-date index changes
	// nothing.
	if _, err := Rebuild(ctx, pool, RebuildOptions{Logger: quietLogger}); err != nil {
		t.Fatal(err)
	}
	if again := listAll(t, pool); !reflect.DeepEqual(again, want) {
		t.Errorf("second rebuild rows = %+v, want unchanged", again)
	}
}

// TestRebuild_RefusesDuplicateID: two raised entries with one untenanted
// (decision, 1) abort the rebuild with ErrDuplicateID, and the index read
// AFTER the call equals the index before it: the truncate rolled back.
// COUNTERFACTUAL: delete the fold's duplicate check -> the second Upsert hits
// captain_requests_id_key and the error is a pg unique_violation, not
// ErrDuplicateID -> red.
func TestRebuild_RefusesDuplicateID(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	seedEntry(t, pool, nil, CategoryRaised, "agent:x", testBase, raisedJSON("o/r", KindDecision, 1))
	seedEntry(t, pool, nil, CategoryRaised, "agent:x", testBase, raisedJSON("o/r", KindAction, 1))
	if _, err := Rebuild(ctx, pool, RebuildOptions{Truncate: true, Logger: quietLogger}); err != nil {
		t.Fatal(err)
	}
	before := listAll(t, pool)
	if len(before) != 2 {
		t.Fatalf("pre-populated index = %d rows, want 2", len(before))
	}

	seedEntry(t, pool, nil, CategoryRaised, "agent:y", testBase, raisedJSON("o/other", KindDecision, 1))
	_, err := Rebuild(ctx, pool, RebuildOptions{Truncate: true, Logger: quietLogger})
	if !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("Rebuild err = %v, want ErrDuplicateID", err)
	}
	if after := listAll(t, pool); !reflect.DeepEqual(after, before) {
		t.Errorf("index after a refused rebuild = %+v, want the prior index %+v", after, before)
	}
}

// TestRebuild_CoversEveryVisibleAccount: Rebuild runs in the caller's
// tenancy context; under the admin pool it sees every account, so both
// accounts' requests are rebuilt, each under its own account.
func TestRebuild_CoversEveryVisibleAccount(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	accts := newAccounts(t, pool, 2)
	for i, a := range accts {
		a := a
		seedEntry(t, pool, &a, CategoryRaised, "agent:x", testBase, raisedJSON(fmt.Sprintf("o/r%d", i), KindAction, 1))
	}
	if _, err := Rebuild(ctx, pool, RebuildOptions{Truncate: true, Logger: quietLogger}); err != nil {
		t.Fatal(err)
	}
	for _, a := range accts {
		a := a
		rows, err := NewStore(pool).List(ctx, ListFilter{Account: &a})
		if err != nil || len(rows) != 1 || rows[0].AccountID == nil || *rows[0].AccountID != a {
			t.Errorf("account %s rows = %+v, %v; want its A1", a, rows, err)
		}
	}
}
