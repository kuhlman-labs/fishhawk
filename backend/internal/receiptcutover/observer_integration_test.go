package receiptcutover

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Only values cross from the owner. Take the first reading at handoff,
// even if the observer does not get scheduled until after driver return.
type receiptObsHandoff struct {
	binding receiptObsBinding
	first   clockSample
}

type receiptObsTrial struct {
	ready   chan receiptObsHandoff
	setup   receiptObsSetup
	proof   *receiptObsProof
	probe   sessionProbe
	binding receiptObsBinding
	stamps  []clockSample
	o       *receiptObserver
}

func receiptObsPrepare(t *testing.T, db *fixture, a *driverTrial) (*receiptObsTrial, *reservation) {
	t.Helper()
	var accepted reservation
	a.auth.reply = func(r *reservation) error {
		accepted = *r
		a.auth.reply = nil // Recheck cannot replace the original.
		return nil
	}
	proof := receiptObsTestProof(&fixture{reader: db.connect(t)})
	trial := &receiptObsTrial{ready: make(chan receiptObsHandoff, 1), proof: proof}
	trial.setup = receiptObsSetup{
		intended: a.want, issuer: testIssuer, observer: testObserver, dsn: migrationURL(t, db),
		lifetime: timescale.D(12 * time.Second), verifier: proof,
		factory: receiptObsFactory{configure: trial.probe.factory().configure},
	}
	return trial, &accepted
}

func receiptObsFollow(t *testing.T, db *fixture, a *driverTrial) *receiptObsTrial {
	t.Helper()
	trial, accepted := receiptObsPrepare(t, db, a)
	a.verified = func(id sessionIdentity, started time.Time) {
		trial.ready <- receiptObsHandoff{receiptObsBinding{*accepted, id, started}, receiptObsLiveClock(started).read().clockSample}
	}
	return trial
}

func (trial *receiptObsTrial) open(t *testing.T) {
	t.Helper()
	if err := trial.connect(t); err != nil {
		t.Fatal(err)
	}
}

func (trial *receiptObsTrial) connect(t *testing.T) error {
	var h receiptObsHandoff
	select {
	case h = <-trial.ready:
	case <-time.After(cutoverWindow()):
		return fmt.Errorf("missing verified owner handoff")
	}
	b := h.binding
	trial.binding = b
	in := trial.setup
	in.record, in.owner, in.started = b.reservation, b.owner, b.started
	in.clock = receiptObsLiveClock(b.started, receiptObsInput{first: &h.first})
	trial.stamps = []clockSample{in.clock.origin.clockSample}
	read := in.clock.read
	in.clock.read = func() receiptObsSample {
		s := read()
		trial.stamps = append(trial.stamps, s.clockSample)
		return s
	}
	o, err := openReceiptObserver(t.Context(), in)
	if err != nil {
		return fmt.Errorf("observer open: %v consumed=%t pid=%d epoch=%v", err, b.Consumed, b.owner.PID, b.started)
	}
	trial.o = o
	t.Cleanup(func() {
		if err := closeReceiptObserver(o); err != nil || trial.probe.closes.Load() != 1 {
			t.Errorf("observer close=%v closed sockets=%d", err, trial.probe.closes.Load())
		}
	})
	if trial.probe.dials.Load() != 1 || trial.proof.calls != 1 || trial.proof.got.PID == b.owner.PID || trial.proof.got.PID == 0 {
		return fmt.Errorf("observer dials=%d proofs=%d observer=%d owner=%d", trial.probe.dials.Load(), trial.proof.calls, trial.proof.got.PID, b.owner.PID)
	}
	return nil
}

// Independently account for both domains, including setup and idle time.
func (trial *receiptObsTrial) gaps(t *testing.T) {
	t.Helper()
	var first, largest time.Duration
	for i, next := range trial.stamps[1:] {
		prev := trial.stamps[i]
		mono, wall := next.instant.Sub(prev.instant), next.wall.Sub(prev.wall)
		gap := max(mono, wall) + 2*time.Millisecond
		if mono < 0 || wall < 0 || gap > timescale.D(4*time.Second) {
			t.Fatalf("interval %d mono=%s wall=%s charged=%s", i+1, mono, wall, gap)
		}
		if i == 0 {
			first = gap
		}
		largest = max(largest, gap)
	}
	t.Logf("scale=%d first gap=%s maximum gap=%s intervals=%d", timescale.Factor(), first, largest, len(trial.stamps)-1)
}

func receiptObsExit(t *testing.T, reader *pgx.Conn, pid uint32, started time.Time) time.Duration {
	t.Helper()
	if !value[bool](t, reader, `SELECT NOT EXISTS(SELECT FROM pg_catalog.pg_stat_activity WHERE pid=$1)
		AND NOT EXISTS(SELECT FROM pg_catalog.pg_locks WHERE pid=$1)`, pid) {
		t.Fatalf("owner %d or locks still present", pid)
	}
	return time.Since(started)
}

// A passive sample can lose the race with COMMIT.
func (trial *receiptObsTrial) publishedStatus() receiptObsStatus {
	if trial.o.held.grant.xid == "" {
		return receiptObsUnwitnessed
	}
	return receiptObsMatched
}

// Inspect driver state only after join. Pin the binding to the external
// ledger and the original result independently of the observer's inputs.
func (trial *receiptObsTrial) check(t *testing.T, db *fixture, a *driverTrial, r result, ev receiptObsEvidence, want receiptObsStatus) {
	t.Helper()
	trial.gaps(t)
	state, err := a.auth.ledger(nil)
	record := state.Consumed[a.want.ObservationID]
	if a.auth.reply != nil || err != nil || !record.Consumed || !record.Unresolved || record.Attempt != a.want || state.Aborted[a.want.ObservationID] ||
		a.auth.claims.Load() != 1 || a.auth.grants.Load() != 1 || a.auth.reads.Load() != 1 || a.proofs != 2 || len(trial.ready) != 0 {
		t.Fatalf("reply active=%t ledger=%v claims=%d grants=%d rechecks=%d proofs=%d extra handoffs=%d", a.auth.reply != nil, err, a.auth.claims.Load(), a.auth.grants.Load(), a.auth.reads.Load(), a.proofs, len(trial.ready))
	}
	expected := receiptObsBinding{record, a.id, r.Acquisition.Started}
	if trial.binding != expected || !expected.started.Before(a.firstDial) {
		t.Fatalf("attempt match=%t owner=%d want=%d epoch=%v want=%v first dial=%v", trial.binding.reservation == record, trial.binding.owner.PID, a.id.PID, trial.binding.started, expected.started, a.firstDial)
	}
	matched := want == receiptObsMatched
	if ev.binding != expected || ev.pending || ev.readback.status != want || ev.released != matched || (ev.releaseUpper > 0) != matched {
		t.Fatalf("result=%s pending=%t readback=%q want=%q release=%t upper=%s", r.Outcome, ev.pending, ev.readback.status, want, ev.released, ev.releaseUpper)
	}
	if matched {
		stored := value[time.Time](t, db.reader, "SELECT observed_at FROM ONLY public.receipt_cutover_observation")
		if a.observed.IsZero() || !stored.Equal(a.observed) || !stored.Equal(ev.readback.row.Observed) {
			t.Fatalf("trace=%v stored=%v observer=%v", a.observed, stored, ev.readback.row.Observed)
		}
	}
	t.Logf("owner=%d observer=%d result=%s readback=%s xmin=%s release=%s", a.id.PID, trial.proof.got.PID, r.Outcome, ev.readback.status, ev.readback.xmin, ev.releaseUpper)
}

// Withhold a real reply inside the observer socket. Leave setup alone and
// intercept only the first catalog read. Cleanup can always unblock Read.
type receiptObsPause struct {
	net.Conn
	armed   atomic.Bool
	reading chan struct{}
	resume  chan error
	ctx     context.Context
	call    *pendingSQL
}

func (p *receiptObsPause) Read(buf []byte) (int, error) {
	n, err := p.Conn.Read(buf)
	if n > 0 && p.armed.Swap(false) {
		close(p.reading)
		select {
		case failure := <-p.resume:
			if failure != nil {
				return 0, failure
			}
		case <-p.ctx.Done():
			return 0, p.ctx.Err()
		}
	}
	return n, err
}

func (trial *receiptObsTrial) stall(t *testing.T) *receiptObsPause {
	t.Helper()
	p := &receiptObsPause{reading: make(chan struct{}), resume: make(chan error, 1)}
	trial.probe.configure = func(cfg *pgx.ConnConfig) {
		dial := cfg.DialFunc
		cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			p.Conn = c
			return p, nil
		}
	}
	trial.open(t)
	p.ctx = trial.o.session.ctx
	p.armed.Store(true)
	p.call = startSQL(func() error { return sampleReceiptObserver(trial.o) })
	t.Cleanup(func() { trial.o.session.cancel(); p.call.join(t) })
	select {
	case <-p.reading:
	case <-p.call.done:
		t.Fatalf("observer returned before socket read: %v", p.call.err)
	case <-p.ctx.Done():
		t.Fatal("no observer read")
	}
	return p
}

func (trial *receiptObsTrial) outstanding(t *testing.T, p *receiptObsPause, reader *pgx.Conn) {
	t.Helper()
	id := trial.proof.got
	if !value[bool](t, reader, `SELECT EXISTS(SELECT FROM pg_catalog.pg_stat_activity
		WHERE pid=$1 AND backend_start=$2 AND datname=current_database())`, id.PID, id.BackendStart) ||
		p.ctx.Err() != nil || trial.probe.closes.Load() != 0 {
		t.Fatalf("observer socket lost pid=%d closes=%d", id.PID, trial.probe.closes.Load())
	}
	select {
	case <-p.call.done:
		t.Fatalf("observer read already returned: %v", p.call.err)
	default:
		t.Logf("observer read outstanding pid=%d owner=%d", id.PID, trial.binding.owner.PID)
	}
}

func TestObserverIndependence(t *testing.T) {
	for _, mode := range []string{"stall", "cancel", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			db := newFixture(t)
			locks := expectedLocks(t, db)
			reader := db.connect(t)
			writer := waitingRun{oldRun: createOldRun(t, db.writer, "running")}
			a := newDriverTrial(t, db)
			obs := receiptObsFollow(t, db, a)
			before := snapshot(t, db)
			lower := value[time.Time](t, reader, "SELECT clock_timestamp()")
			ctx, cancel := context.WithTimeout(t.Context(), a.want.Total+cutoverWindow())
			resume := make(chan struct{})
			trace := &timeoutTrace{sessionProbe: &a.sessionProbe, inserted: make(chan struct{}), resume: resume, stop: ctx.Done()}
			a.configure = func(cfg *pgx.ConnConfig) { cfg.Tracer = trace }
			var r result
			call := startSQL(func() error {
				var err error
				r, err = a.run(ctx)
				return err
			})
			defer call.join(t)
			defer cancel()

			p := obs.stall(t)
			select {
			case <-trace.inserted:
			case <-call.done:
				t.Fatalf("owner stopped before INSERT: %s", a.completed.Load())
			case <-time.After(cutoverWindow()):
				t.Fatal("driver waited for observer before INSERT")
			}
			id := obs.binding.owner
			writer.queue(t, ctx, db, reader, id.PID, locks[2])
			obs.outstanding(t, p, reader)
			want := receiptObsUnavailable
			switch mode {
			case "cancel":
				obs.o.session.cancel()
				if p.ctx.Err() != context.Canceled || p.call.join(t) == nil {
					t.Fatalf("observer cancellation=%v", p.ctx.Err())
				}
			case "read-error":
				p.resume <- io.ErrUnexpectedEOF
				if err := p.call.join(t); err == nil || p.ctx.Err() != nil {
					t.Fatalf("observer read error=%v context=%v", err, p.ctx.Err())
				}
			}
			// The INSERT trace holds the owner at an independent barrier.
			// Its transport and watchdog must still be live after either fault.
			checkGranted(t, reader, id.PID, true, locks)
			if a.closes.Load() != 0 || ctx.Err() != nil {
				t.Fatal("observer interrupted driver")
			}
			close(resume)
			err := call.join(t)
			requireOutcome(t, r, err, committed, "")
			if err := writer.write.join(t); err != nil {
				t.Fatal(err)
			}
			if mode == "stall" {
				obs.outstanding(t, p, reader)
				p.resume <- nil
				if err := p.call.join(t); err != nil {
					t.Fatal(err)
				}
				want = obs.publishedStatus()
			}
			a.checkExit(t, db, r, true, 1, 0)
			first, last := a.deadlineAt(0), a.deadlineAt(len(a.deadlines)-1)
			if a.owner.reader == obs.proof.reader || a.b.transport == obs.o.session.transport ||
				a.b.failure != nil || !a.b.stopped || a.b.total != a.want.Total || a.b.acquisition != a.want.Acquisition ||
				first.IsZero() || first.After(r.Acquisition.Started.Add(a.want.Acquisition)) ||
				!last.After(first) || last.After(r.Acquisition.Started.Add(a.want.Total)) || obs.probe.dials.Load() != 1 {
				t.Fatalf("shared verifier reader=%t shared socket=%t watchdog=%v stopped=%t observer dials=%d",
					a.owner.reader == obs.proof.reader, a.b.transport == obs.o.session.transport, a.b.failure, a.b.stopped, obs.probe.dials.Load())
			}
			ev := finishReceiptObserver(obs.o, obs.binding, receiptObsTerminal{r, a.observed})
			obs.check(t, db, a, r, ev, want)
			a.checkPublished(t, db, lower)
			writer.check(t, db, before, true)
		})
	}
}
