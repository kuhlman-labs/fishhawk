package receiptcutover

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// A pending call has exclusive use of its connection until done closes.
// The test can join again during teardown if a live witness fails.
type pendingSQL struct {
	done chan struct{}
	err  error
}

func startSQL(call func() error) *pendingSQL {
	p := &pendingSQL{done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.err = call()
	}()
	return p
}

func (p *pendingSQL) join(t *testing.T) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(timescale.D(10 * time.Second)):
		t.Fatal("SQL still running after peer release")
		return nil
	}
}

// Allow explicit release as soon as a wait is witnessed and unconditional
// release on an assertion failure, independent of the test's context.
func peerTransaction(t *testing.T, c *pgx.Conn) (pgx.Tx, func()) {
	t.Helper()
	tx, err := c.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rollback := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
		defer cancel()
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("rollback peer: %v", err)
		}
	})
	t.Cleanup(rollback)
	return tx, rollback
}

type lockSample struct {
	relation uint32
	key      int64
	mode     string
}

type lockWait struct {
	lockSample
	pid   uint32
	held  string
	since time.Time
}

// Adapt postgres_test.cutoverWaiter. Read only system views, matching both
// sides of the same lock in this database. Return the observed identity and
// modes so the caller can distinguish a wait on the wrong object or PID.
// A blocker can also hold compatible modes on that very same relation.
func waitForLock(t *testing.T, ctx context.Context, reader *pgx.Conn, blocker uint32, held string, done <-chan struct{}) lockWait {
	t.Helper()
	const sample = `WITH locks AS MATERIALIZED (SELECT * FROM pg_catalog.pg_locks)
		SELECT w.pid, w.waitstart, w.mode, b.mode, coalesce(w.relation,0),
		       coalesce((w.classid::bigint << 32) | w.objid::bigint,0)
		FROM locks w JOIN locks b USING (database,locktype)
		WHERE w.database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
		  AND NOT w.granted AND w.waitstart IS NOT NULL AND b.granted
		  AND b.pid=$1 AND b.mode=$2 AND b.pid=ANY(pg_catalog.pg_blocking_pids(w.pid))
		  AND ((w.locktype='relation' AND w.relation=b.relation)
		    OR (w.locktype='advisory' AND w.objsubid=1 AND b.objsubid=1
		        AND w.classid=b.classid AND w.objid=b.objid))`
	for {
		var w lockWait
		err := reader.QueryRow(ctx, sample, blocker, held).Scan(&w.pid, &w.since, &w.mode, &w.held, &w.relation, &w.key)
		if err == nil {
			t.Logf("waiter=%d/%s blocker=%d/%s oid=%d key=%d since=%s",
				w.pid, w.mode, blocker, w.held, w.relation, w.key, w.since)
			return w
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("observe wait behind %d: %v", blocker, err)
		}
		select {
		case <-done:
			t.Fatalf("SQL returned without waiting behind %d", blocker)
		case <-ctx.Done():
			t.Fatalf("no lock wait behind %d: %v", blocker, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Compare all granted public heap locks and the single-bigint migration
// lock. No probe opens a protected heap.
func requireLocks(t *testing.T, reader *pgx.Conn, pid uint32, want ...lockSample) {
	t.Helper()
	checkGranted(t, reader, pid, false, want)
}

// During the rollback-only installation, ignore weaker modes taken by
// ordinary reads and writes. Any new writer exclusion is an upgrade.
func checkGranted(t *testing.T, reader *pgx.Conn, pid uint32, writersOnly bool, want []lockSample) {
	t.Helper()
	rows, err := reader.Query(t.Context(), `SELECT coalesce(l.relation,0),
		coalesce((l.classid::bigint << 32) | l.objid::bigint,0), l.mode
		FROM pg_catalog.pg_locks l LEFT JOIN pg_catalog.pg_class c ON c.oid=l.relation
		WHERE l.pid=$1 AND l.granted
		  AND l.database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
		  AND ((l.locktype='advisory' AND l.objsubid=1)
		    OR (l.locktype='relation' AND c.relnamespace='public'::regnamespace AND c.relkind='r'
		        AND (NOT $2 OR l.mode IN ('ShareLock','ShareRowExclusiveLock','ExclusiveLock','AccessExclusiveLock'))))`, pid, writersOnly)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lockSample, error) {
		var l lockSample
		err := row.Scan(&l.relation, &l.key, &l.mode)
		return l, err
	})
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[lockSample]int)
	for _, l := range got {
		counts[l]++
	}
	for _, l := range want {
		counts[l]--
	}
	for _, count := range counts {
		if count != 0 {
			t.Fatalf("pid=%d granted %+v, want %+v", pid, got, want)
		}
	}
}
