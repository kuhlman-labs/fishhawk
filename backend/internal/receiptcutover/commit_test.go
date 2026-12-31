package receiptcutover

import (
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// pgx sends an argument-free Exec as a simple Query. Observe the actual
// frame independently of the SQL trace. Both pgtest routes use plaintext.
type commitWire struct {
	net.Conn
	*driverTrial
	mode                       string
	query                      []byte
	writes, forwarded          atomic.Int32
	pending, withheld, expired atomic.Bool
	cleanup                    <-chan struct{}
	ack                        bool
	cancel                     context.CancelFunc
	closedAfterTag             bool
	beforeCommit               func() error
}

func (w *commitWire) wrap(cfg *pgx.ConnConfig) {
	cfg.Tracer = w
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		// Leave the real clone reachable and healthy on any illicit redial.
		if err != nil || w.dials.Load() != 1 {
			return c, err
		}
		w.Conn = c
		return w, nil
	}
}

func (w *commitWire) Write(p []byte) (int, error) {
	if !bytes.Equal(p, w.query) {
		return w.Conn.Write(p)
	}
	w.writes.Add(1)
	if w.mode == "send-failure" {
		return 0, io.ErrUnexpectedEOF
	}
	if w.beforeCommit != nil {
		if err := w.beforeCommit(); err != nil {
			return 0, err
		}
	}
	w.pending.Store(w.mode == "lost-reply" || w.mode == "watchdog-first")
	n, err := w.Conn.Write(p)
	if n == len(p) {
		w.forwarded.Add(1)
	}
	return n, err
}

func (w *commitWire) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if n == 0 || !w.pending.Swap(false) {
		return n, err
	}

	// Consume both complete messages even if fragmented across reads.
	// Never return any part of either message to pgx.
	f := pgproto3.NewFrontend(io.MultiReader(bytes.NewReader(p[:n]), w.Conn), io.Discard)
	msg, err := f.Receive()
	tag, ok := msg.(*pgproto3.CommandComplete)
	if err != nil || !ok || string(tag.CommandTag) != "COMMIT" {
		return 0, io.ErrUnexpectedEOF
	}
	msg, err = f.Receive()
	ready, ok := msg.(*pgproto3.ReadyForQuery)
	if err != nil || !ok || ready.TxStatus != 'I' {
		return 0, io.ErrUnexpectedEOF
	}
	w.withheld.Store(true)
	if w.mode == "watchdog-first" {
		// Keep Read blocked until the original deadline, with the server
		// already done. Observe Close before pgx or teardown can do it.
		time.Sleep(w.want.Total - time.Since(w.b.acquisitionEvidence().Started))
		synctest.Wait()
		w.expired.Store(w.closes.Load() == 1 && w.b.failure == errTotal)
	}
	return 0, io.ErrUnexpectedEOF
}

func (w *commitWire) TraceQueryEnd(_ context.Context, c *pgx.Conn, d pgx.TraceQueryEndData) {
	switch lastQuery(w.queries) {
	case installedQuery:
		w.cleanup = c.PgConn().CleanupDone()
		if w.mode == "disconnect" && d.Err == nil {
			_ = w.Close()
		}
	case "COMMIT":
		w.ack = d.Err == nil && d.CommandTag.String() == "COMMIT"
		if w.ack && (w.mode == "expire-after-tag" || w.mode == "cancel-after-tag") {
			if w.mode == "cancel-after-tag" {
				w.cancel()
			} else {
				time.Sleep(w.want.Total)
			}
			synctest.Wait()
			select {
			case <-w.b.done:
				w.closedAfterTag = w.closes.Load() == 1 && (w.b.failure == errTotal) == (w.mode == "expire-after-tag")
			default:
			}
		}
		if w.mode == "ack-first" && w.ack {
			// pgx has decoded the positive reply. Move the next elapsed
			// reading past total without dispatching the watchdog first.
			w.clock.atElapsed(w.b, w.want.Total+time.Second)
		}
	}
}

func TestCutoverLostReply(t *testing.T) {
	const refreshFailed = "before commit: cutover wait refresh failed"
	const uncertain = "commit: unconfirmed submission or reply"
	for _, tc := range []struct {
		name              string
		want              outcome
		problem           string
		writes, forwarded int32
		readback          receiptObsStatus
		released          bool
	}{
		{"refused-refresh", aborted, refreshFailed, 0, 0, "", false},
		{"disconnect", unknown, refreshFailed + "\ncutover rollback unconfirmed", 0, 0, "", false},
		{"send-failure", unknown, uncertain, 1, 0, receiptObsMissing, false},
		{"lost-reply", unknown, uncertain, 1, 1, receiptObsMatched, true},
		{"watchdog-first", unknown, uncertain, 1, 1, "", false},
		{"expire-after-tag", committed, "", 1, 1, "", false},
		{"cancel-after-tag", committed, "", 1, 1, "", false},
		{"ack-first", committed, "", 1, 1, "", false},
		{"acknowledged", committed, "", 1, 1, receiptObsUnwitnessed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			a := newDriverTrial(t, db)
			query, err := (&pgproto3.Query{String: "COMMIT"}).Encode(nil)
			if err != nil {
				t.Fatal(err)
			}
			var obs *receiptObsTrial
			switch tc.name {
			case "send-failure", "lost-reply", "acknowledged":
				obs = receiptObsFollow(t, db, a)
			}
			w := &commitWire{driverTrial: a, mode: tc.name, query: query}
			if obs != nil && tc.name == "lost-reply" {
				w.beforeCommit = func() error {
					if err := obs.connect(t); err != nil {
						return err
					}
					return sampleReceiptObserver(obs.o)
				}
			}
			a.configure = w.wrap
			if tc.name == "refused-refresh" {
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx { return &failRefresh{tx, a} }
			}
			createOldRun(t, db.writer, "failed")
			before := snapshot(t, db)
			lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
			run := func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w.cancel = cancel
				r, err := a.run(ctx)
				requireOutcome(t, r, err, tc.want, tc.problem)
				// pgx may attempt a CancelRequest during asynchronous close.
				// Include it in the physical dial count.
				select {
				case <-w.cleanup:
				case <-time.After(timescale.D(10 * time.Second)):
					t.Fatal("pgx cleanup stalled after cutover")
				}
				switch tc.name {
				case "refused-refresh":
					refusalTrace(t, a, installedQuery, sessionQuery)
				case "disconnect":
					if len(a.queries) < 3 || !slices.Equal(a.queries[len(a.queries)-3:], []string{installedQuery, refreshQuery, "rollback"}) {
						t.Fatalf("disconnect missed final wait refresh: %s", a.completed.Load())
					}
				default:
					refusalTrace(t, a, "COMMIT", sessionQuery)
				}
				a.checkExit(t, db, r, true, int(tc.writes), 1-int(tc.writes))
				var ev receiptObsEvidence
				if obs != nil {
					if obs.o == nil {
						obs.open(t)
					}
					ev = finishReceiptObserver(obs.o, obs.binding, receiptObsTerminal{r, a.observed})
					obs.check(t, db, a, r, ev, tc.readback)
				}
				if ev.readback.status != tc.readback || ev.released != tc.released {
					t.Fatalf("observation readback=%q released=%t, want %q/%t", ev.readback.status, ev.released, tc.readback, tc.released)
				}
				if tc.name == "ack-first" && !a.b.read().instant.After(r.Acquisition.Started.Add(a.want.Total)) {
					t.Fatal("positive acknowledgment did not precede a late clock reading")
				}
			}
			afterTag := tc.name == "expire-after-tag" || tc.name == "cancel-after-tag"
			if tc.name == "watchdog-first" || tc.name == "ack-first" || afterTag {
				a.clock.read = virtualReading
				a.afterConnect = func() { time.Sleep(timescale.D(time.Second)) }
				synctest.Test(t, run)
			} else {
				run(t)
			}
			if w.closedAfterTag != afterTag {
				t.Fatal("missing watchdog close between pgx COMMIT tag and Exec return")
			}
			if w.writes.Load() != tc.writes || w.forwarded.Load() != tc.forwarded {
				t.Fatalf("wire COMMIT attempts=%d forwarded=%d, want %d/%d", w.writes.Load(), w.forwarded.Load(), tc.writes, tc.forwarded)
			}
			if w.withheld.Load() != (tc.forwarded == 1 && tc.want == unknown) || w.ack != (tc.want == committed) {
				t.Fatalf("server COMMIT and idle withheld=%t, pgx acknowledged=%t", w.withheld.Load(), w.ack)
			}
			if w.expired.Load() != (tc.name == "watchdog-first") {
				t.Fatal("missing watchdog close during withheld COMMIT reply")
			}
			if tc.forwarded == 1 {
				a.checkPublished(t, db, lower)
				before.requireChanges(t, snapshot(t, db), "constraints", "dependencies", "receipt_cutover_observation", "triggers")
				terminal := createOldRun(t, db.writer, "failed")
				if !value[bool](t, db.reader, `SELECT count(*)=1 AND bool_and(k.run_id=$1 AND k.xmin=r.xmin)
					FROM public.run_terminal_clocks k JOIN public.runs r ON r.id=k.run_id`, terminal.ID) {
					t.Fatal("committed tracker did not clock the new terminal run")
				}
			} else {
				before.requireChanges(t, snapshot(t, db))
			}
			replayDenied(t, db, a, a.want.ObservationID)
		})
	}
}
