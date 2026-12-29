package receiptcutover

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func TestObserverReadback(t *testing.T) {
	t.Run("committed", receiptObsCommitted)
	t.Run("decoder", receiptObsDecoder)
}

func receiptObsCommitted(t *testing.T) {
	db := newFixture(t)
	a := newDriverTrial(t, db)
	r, err := a.run(t.Context())
	requireOutcome(t, r, err, committed, "")
	a.checkExit(t, db, r, true, 1, 0)
	state, err := a.auth.ledger(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := receiptObsBinding{state.Consumed[a.want.ObservationID], a.id, r.Acquisition.Started}
	var inserted time.Time
	var xmin string
	if err := db.reader.QueryRow(t.Context(),
		"SELECT observed_at, xmin::text FROM ONLY public.receipt_cutover_observation WHERE observation_id=$1",
		a.want.ObservationID).Scan(&inserted, &xmin); err != nil {
		t.Fatal(err)
	}

	probe := &sessionProbe{}
	proof := receiptObsTestProof(&fixture{reader: db.writer})
	setup := receiptObsSetup{
		record: b.reservation, intended: a.want, issuer: testIssuer, observer: testObserver, owner: a.id,
		started: b.started, clock: receiptObsLiveClock(b.started), lifetime: timescale.D(12 * time.Second),
		dsn: a.dsn, verifier: proof, factory: receiptObsFactory{configure: probe.factory().configure},
	}
	o, err := openReceiptObserver(t.Context(), setup)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeReceiptObserver(o); err != nil || probe.closes.Load() != 1 {
			t.Errorf("close=%v sockets=%d", err, probe.closes.Load())
		}
	}()
	if probe.dials.Load() != 1 || proof.calls != 1 || o.binding != b || o.session.timeline.last.sequence != 8 {
		t.Fatalf("dials=%d proofs=%d bound=%t stamps=%d", probe.dials.Load(), proof.calls, o.binding == b, o.session.timeline.last.sequence)
	}
	ev := finishReceiptObserver(o, b, receiptObsTerminal{r, inserted})
	want := observationRow{true, a.want.Service, a.want.Release.Migration, a.want.ObservationID, inserted, a.id.PID, a.id.BackendStart.UTC()}
	if !ev.released || ev.binding != b || ev.readback != (receiptObsReadback{receiptObsMatched, want, xmin}) {
		t.Fatalf("committed readback=%+v release=%t bound=%t", ev.readback, ev.released, ev.binding == b)
	}
	check := []string{receiptObsInventorySQL, receiptObsActivitySQL, receiptObsLocksSQL, receiptObsActivitySQL}
	trace := slices.Concat([]string{sessionQuery, receiptObsReadOnly}, check, []string{receiptObsVisibilitySQL, receiptObsObservationSQL}, check)
	if !slices.Equal(probe.queries, trace) {
		t.Fatalf("observer query order=%q", probe.queries)
	}
	t.Logf("committed pid=%d xmin=%s instant=%v release upper=%s", r.PID, xmin, inserted, ev.releaseUpper)

	t.Run("setup-pause", func(t *testing.T) {
		// Advance both domains inside a successful service proof.
		// Only the post-proof stamp can detect the uncovered gap.
		probe := &sessionProbe{}
		proof := receiptObsTestProof(&fixture{reader: db.writer})
		setup.factory.configure = probe.factory().configure
		setup.verifier = proof
		setup.clock = receiptObsLiveClock(b.started)
		read := setup.clock.read
		setup.clock.read = func() receiptObsSample {
			sample := read()
			if proof.calls != 0 {
				sample.instant = sample.instant.Add(setup.clock.maxGap)
				sample.wall = sample.instant.Round(0)
			}
			return sample
		}
		opened, err := openReceiptObserver(t.Context(), setup)
		if opened != nil {
			_ = closeReceiptObserver(opened)
		}
		if opened != nil || err == nil || proof.calls != 1 || probe.closes.Load() != 1 {
			t.Fatalf("uncovered setup open=%t err=%v proofs=%d closes=%d", opened != nil, err, proof.calls, probe.closes.Load())
		}
	})
}

func receiptObsDecoder(t *testing.T) {
	if strings.Join(strings.Fields(receiptObsObservationSQL), " ") != "SELECT singleton, database_service, migration_version, observation_id, observed_at, backend_pid, backend_start, xmin::text FROM ONLY public.receipt_cutover_observation" {
		t.Fatalf("unexpected readback scope %s", receiptObsObservationSQL)
	}
	for _, fragment := range []string{
		"pg_catalog.has_table_privilege('public.receipt_cutover_observation','SELECT')",
		"pg_catalog.row_security_active('public.receipt_cutover_observation')",
		"pg_catalog.current_setting('row_security')",
	} {
		if !strings.Contains(receiptObsVisibilitySQL, fragment) {
			t.Errorf("visibility SQL missing %s", fragment)
		}
	}
	fault := errors.New("read fault")
	for _, tc := range []struct {
		name   string
		change func(*receiptObsScript)
		want   receiptObsStatus
		reads  int
	}{
		{"visible", func(*receiptObsScript) {}, receiptObsMatched, 2},
		{"visibility-error", func(q *receiptObsScript) { q.visibility.scan = fault }, receiptObsUnavailable, 1},
		{"select", func(q *receiptObsScript) { q.visibility.data[0][0] = false }, receiptObsUnavailable, 1},
		{"filter", func(q *receiptObsScript) { q.visibility.data[0][1] = true }, receiptObsUnavailable, 1},
		{"security", func(q *receiptObsScript) { q.visibility.data[0][2] = "on" }, receiptObsUnavailable, 1},
		{"query", func(q *receiptObsScript) { q.heap.query = fault }, receiptObsUnavailable, 2},
		{"scan", func(q *receiptObsScript) { q.heap.scan = fault }, receiptObsUnavailable, 2},
		{"short", func(q *receiptObsScript) { q.heap.tag = "SELECT 2" }, receiptObsUnavailable, 2},
		{"false-empty", func(q *receiptObsScript) { q.heap.data = nil; q.heap.tag = "SELECT 1" }, receiptObsUnavailable, 2},
		{"stream", func(q *receiptObsScript) { q.heap.stream = fault }, receiptObsUnavailable, 2},
		{"empty", func(q *receiptObsScript) { q.heap.data = nil }, receiptObsMissing, 2},
		{"double", func(q *receiptObsScript) { q.heap.data = append(q.heap.data, slices.Clone(q.heap.data[0])) }, receiptObsMismatch, 2},
		{"extra", func(q *receiptObsScript) {
			other := slices.Clone(q.heap.data[0])
			other[0] = false
			q.heap.data = append(q.heap.data, other)
		}, receiptObsMismatch, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			tc.change(q)
			got := q.o.session.receiptObsReadback(q.b, time.Time{}, "")
			if got.status != tc.want || !slices.Equal(q.calls, []string{receiptObsVisibilitySQL, receiptObsObservationSQL}[:tc.reads]) ||
				(got.status != receiptObsMatched && got != (receiptObsReadback{status: tc.want})) {
				t.Fatalf("status=%s reads=%d row=%+v", got.status, len(q.calls), got.row)
			}
			if tc.reads == 2 && q.heap.query == nil && !q.heap.closed {
				t.Fatal("heap stream left open")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		column int
		value  any
	}{
		{"singleton", 0, false}, {"service", 1, "primary EU "}, {"migration", 2, int64(142)},
		{"id", 3, uuid.New()}, {"pid", 5, uint32(24)}, {"start", 6, receiptObsTimestamp(99)},
		{"null-start", 6, pgtype.Timestamptz{Time: time.Unix(10, 0).UTC()}},
		{"infinite-start", 6, pgtype.Timestamptz{Time: time.Unix(10, 0).UTC(), Valid: true, InfinityModifier: pgtype.Infinity}},
		{"null", 4, pgtype.Timestamptz{Time: time.Unix(12, 0)}},
		{"infinite", 4, pgtype.Timestamptz{Time: time.Unix(12, 0), Valid: true, InfinityModifier: pgtype.Infinity}},
		{"zero", 4, pgtype.Timestamptz{Valid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.heap.data[0][tc.column] = tc.value
			if got := q.o.session.receiptObsReadback(q.b, time.Time{}, ""); got != (receiptObsReadback{status: receiptObsMismatch}) {
				t.Fatalf("invalid column %d returned %s", tc.column, got.status)
			}
		})
	}
	instant := receiptObsTimestamp(12).Time
	for _, tc := range []struct {
		name     string
		inserted time.Time
		xid      string
		want     receiptObsStatus
	}{
		{"both", instant, "71", receiptObsMatched}, {"instant", instant, "", receiptObsMatched},
		{"xid", time.Time{}, "71", receiptObsMatched}, {"other-xid", instant, "72", receiptObsMismatch},
		{"other-instant", instant.Add(time.Microsecond), "71", receiptObsMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			got := q.o.session.receiptObsReadback(q.b, tc.inserted, tc.xid)
			if got.status != tc.want || (tc.want == receiptObsMatched && (got.xmin != "71" || got.row.Observed != instant)) {
				t.Fatalf("witness status=%s xmin=%s instant=%v", got.status, got.xmin, got.row.Observed)
			}
		})
	}
}

func receiptObsTimestamp(sec int64) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: time.Unix(sec, 0).UTC(), Valid: true}
}

// Supply plausible data even on errors. A permissive scan or ignored
// trailing failure must be distinguishable from an empty reply.
type receiptObsRows struct {
	pgx.Rows
	tag                 string
	data                [][]any
	query, scan, stream error
	i                   int
	closed              bool
	drain               func()
}

func (r *receiptObsRows) Next() bool {
	r.i++
	return r.i <= len(r.data)
}

func (r *receiptObsRows) Scan(dest ...any) error {
	for i, v := range r.data[r.i-1] {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(v))
	}
	return r.scan
}

func (r *receiptObsRows) Close() {
	r.closed = true
	r.drain()
}

func (r *receiptObsRows) Err() error { return r.stream }

func (q *receiptObsScript) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, _ := q.Query(ctx, sql, args...)
	rows.Next()
	rows.Close()
	return rows
}

func (r *receiptObsRows) CommandTag() pgconn.CommandTag {
	if r.tag != "" {
		return pgconn.NewCommandTag(r.tag)
	}
	return pgconn.NewCommandTag("SELECT " + strconv.Itoa(len(r.data)))
}
