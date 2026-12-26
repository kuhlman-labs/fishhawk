package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// obligation_read_test.go drives ReadObligationRows (#6184) against a REAL
// Postgres: the SQL filters are the control, so a fake cannot exercise them.
//
// Hand-run counterfactual CF8 (performed; restored byte-identically): drop
// the act filter (payload->>'act_sequence' = $4) from readObligationRowsSQL
// — _FiltersFloorActRecipient goes RED with another act's rows returned.

const obligationCat = "watch_act_notice"

func obligationAppend(t *testing.T, repo audit.Repository, runID uuid.UUID, payload map[string]any) *audit.Entry {
	t.Helper()
	raw, _ := json.Marshal(payload)
	e, err := repo.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: obligationCat, Payload: raw,
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	return e
}

func obligationReader(repo audit.Repository) audit.ObligationReader {
	return repo.(audit.ObligationReader)
}

func TestReadObligationRows_FiltersFloorActRecipient(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := audit.NewPostgresRepository(pool)
	ctx := context.Background()
	runID := makeRun(t, pool)
	act := appendHead(t, repo, runID, "pull_request_opened", "act")
	var want []int64
	for i := 1; i <= 3; i++ {
		want = append(want, obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "operator", "attempt": i}).Sequence)
	}
	// Another act's rows, another recipient's rows and another category's rows.
	obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": act.Sequence + 1, "recipient": "operator"})
	obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "recipient": "watch"})
	appendHead(t, repo, runID, "fixup_pushed", "x")

	rows, err := obligationReader(repo).ReadObligationRows(ctx, audit.ObligationQuery{
		RunID: runID, Category: obligationCat, ActSequence: act.Sequence, Recipient: "operator", Limit: 32})
	if err != nil {
		t.Fatal(err)
	}
	if got := seqsOf(rows); len(got) != 3 || got[0] != want[0] || got[2] != want[2] {
		t.Fatalf("rows %v, want exactly the operator obligation's %v", got, want)
	}
	// No recipient filter: both recipients of the act, never the other act.
	rows, err = obligationReader(repo).ReadObligationRows(ctx, audit.ObligationQuery{
		RunID: runID, Category: obligationCat, ActSequence: act.Sequence, Limit: 32})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows %v, want the act's 4 rows", seqsOf(rows))
	}
	// The floor: a row that matches every other filter but whose own
	// sequence is below the act it names is never read. Seeded by
	// construction: it names an act sequence far above any allocated one.
	const futureAct = int64(9_000_000_000)
	obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": futureAct})
	floorRows, err := obligationReader(repo).ReadObligationRows(ctx, audit.ObligationQuery{
		RunID: runID, Category: obligationCat, ActSequence: futureAct, Limit: 32})
	if err != nil {
		t.Fatal(err)
	}
	if len(floorRows) != 0 {
		t.Fatalf("floor: rows %v below the act sequence were returned", seqsOf(floorRows))
	}
}

func TestReadObligationRows_NewestKAscendingMatchesPoolRead(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := audit.NewPostgresRepository(pool)
	ctx := context.Background()
	runID := makeRun(t, pool)
	act := appendHead(t, repo, runID, "pull_request_opened", "act")
	for i := 1; i <= 40; i++ {
		obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": act.Sequence, "attempt": i})
	}
	rows, err := obligationReader(repo).ReadObligationRows(ctx, audit.ObligationQuery{
		RunID: runID, Category: obligationCat, ActSequence: act.Sequence, Limit: 32})
	if err != nil {
		t.Fatal(err)
	}
	all, err := repo.ListForRunByCategory(ctx, runID, obligationCat)
	if err != nil {
		t.Fatal(err)
	}
	wantRows := all[len(all)-32:]
	got, want := seqsOf(rows), seqsOf(wantRows)
	if len(got) != 32 {
		t.Fatalf("%d rows, want the newest 32", len(got))
	}
	for i := range got {
		if got[i] != want[i] || rows[i].EntryHash != wantRows[i].EntryHash {
			t.Fatalf("row %d: seq %d, want the filtered pool read's %d (ascending, newest 32)", i, got[i], want[i])
		}
	}
}

// PinPhases (#6184 D74 item i, approval condition C2): with an exhausted row
// and a failed row older than the newest 32, the read returns the window PLUS
// the newest row of each pinned phase (the newer failed row, not the older),
// ascending, with no duplicate when a pinned row is already inside the window.
// Counterfactual: drop the UNION ALL branch of readObligationRowsSQL -> only
// the 32-row window: RED.
func TestReadObligationRows_PinsNewestPhaseRows(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := audit.NewPostgresRepository(pool)
	ctx := context.Background()
	runID := makeRun(t, pool)
	act := appendHead(t, repo, runID, "pull_request_opened", "act")
	add := func(phase string) *audit.Entry {
		return obligationAppend(t, repo, runID, map[string]any{"phase": phase, "act_sequence": act.Sequence})
	}
	add("failed")
	failed := add("failed")
	exhausted := add("exhausted")
	for range 33 {
		add("claimed")
	}
	q := audit.ObligationQuery{RunID: runID, Category: obligationCat, ActSequence: act.Sequence, Limit: 32,
		PinPhases: []string{"exhausted", "failed"}}
	rows, err := obligationReader(repo).ReadObligationRows(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	got := seqsOf(rows)
	if len(got) != 34 || got[0] != failed.Sequence || got[1] != exhausted.Sequence {
		t.Fatalf("rows %v, want the newest failed %d and exhausted %d, then the 32-row window", got, failed.Sequence, exhausted.Sequence)
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("rows %v not strictly ascending", got)
		}
	}
	// A pinned phase already inside the window is not returned twice.
	inside := add("failed")
	rows, err = obligationReader(repo).ReadObligationRows(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	got = seqsOf(rows)
	if len(got) != 33 || got[0] != exhausted.Sequence || got[len(got)-1] != inside.Sequence {
		t.Fatalf("rows %v, want the exhausted row then the window ending at %d, no duplicate", got, inside.Sequence)
	}
}

func TestReadObligationRows_TxReaderScopedToLockedRun(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := audit.NewPostgresRepository(pool)
	runID, other := makeRun(t, pool), makeRun(t, pool)
	act := appendHead(t, repo, runID, "pull_request_opened", "act")
	mine := obligationAppend(t, repo, runID, map[string]any{"phase": "claimed", "act_sequence": act.Sequence})
	otherAct := appendHead(t, repo, other, "pull_request_opened", "act")
	obligationAppend(t, repo, other, map[string]any{"phase": "claimed", "act_sequence": otherAct.Sequence})
	var own []*audit.Entry
	var ownErr, otherErr error
	_, err := guarded(pool).AppendChainedGuarded(context.Background(), guardedWaiveParams(runID),
		func(ctx context.Context, read audit.ChainReader) error {
			or := read.(audit.ObligationReader)
			own, ownErr = or.ReadObligationRows(ctx, audit.ObligationQuery{RunID: runID, Category: obligationCat, ActSequence: act.Sequence, Limit: 32})
			_, otherErr = or.ReadObligationRows(ctx, audit.ObligationQuery{RunID: other, Category: obligationCat, ActSequence: otherAct.Sequence, Limit: 32})
			return errors.New("read only")
		})
	if err == nil {
		t.Fatal("the probe guard must refuse")
	}
	if ownErr != nil || len(own) != 1 || own[0].Sequence != mine.Sequence {
		t.Errorf("own read: %v %v, want the locked run's row %d", seqsOf(own), ownErr, mine.Sequence)
	}
	if !errors.Is(otherErr, audit.ErrGuardReaderRunScope) {
		t.Errorf("other run: %v, want ErrGuardReaderRunScope", otherErr)
	}
}

// Invalid queries are refused before any SQL: a nil pool would panic on a
// query, so a clean ErrInvalidObligationQuery proves no query ran.
func TestReadObligationRows_InvalidQueryRefusedBeforeSQL(t *testing.T) {
	or := obligationReader(audit.NewPostgresRepository(nil))
	run := uuid.New()
	for _, q := range []audit.ObligationQuery{
		{Category: obligationCat, ActSequence: 1, Limit: 1},
		{RunID: run, ActSequence: 1, Limit: 1},
		{RunID: run, Category: obligationCat, ActSequence: 0, Limit: 1},
		{RunID: run, Category: obligationCat, ActSequence: -4, Limit: 1},
		{RunID: run, Category: obligationCat, ActSequence: 1, Limit: 0},
		{RunID: run, Category: obligationCat, ActSequence: 1, Limit: audit.SequenceReadMaxLimit + 1},
		{RunID: run, Category: obligationCat, ActSequence: 1, Limit: 1, PinPhases: []string{""}},
		{RunID: run, Category: obligationCat, ActSequence: 1, Limit: 1, PinPhases: make([]string, audit.ObligationPinMax+1)},
	} {
		if _, err := or.ReadObligationRows(context.Background(), q); !errors.Is(err, audit.ErrInvalidObligationQuery) {
			t.Errorf("%+v: err = %v, want ErrInvalidObligationQuery", q, err)
		}
	}
}
