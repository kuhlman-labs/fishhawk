package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// All calls are synchronous. Keep the inputs and read order observable even
// when a later check would independently refuse the same fixture.
// R = run, S = seat, C = captain, X = scan.
type clearanceProbeRuns struct {
	run.Repository
	get func(context.Context, uuid.UUID) (*run.Run, error)
}

func (r clearanceProbeRuns) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	return r.get(ctx, id)
}

type clearanceProbeSeats struct {
	watchseat.Repository
	get func(context.Context, string, string) (watchseat.Seat, error)
}

func (r clearanceProbeSeats) GetLive(ctx context.Context, account, repo string) (watchseat.Seat, error) {
	return r.get(ctx, account, repo)
}

type clearanceProbeFixture struct {
	s                           *Server
	id                          uuid.UUID
	subject                     *run.Run
	seat                        watchseat.Seat
	rec                         *captain.Record
	runErr, seatErr, captainErr error
	calls                       string
	contexts                    []context.Context
	before                      func(string)
}

func clearanceNewProbe(t *testing.T) *clearanceProbeFixture {
	t.Helper()
	id, account := uuid.New(), uuid.NewString()
	f := &clearanceProbeFixture{
		s: &Server{}, id: id,
		subject: &run.Run{ID: id, AccountID: account, Repo: "org/project"},
		seat: watchseat.Seat{ID: uuid.NewString(), AccountID: account, Repository: "org/project",
			Generation: 3, CaptainSubject: "github:cap", CaptainSequence: 17},
		rec: &captain.Record{Subject: "github:cap", AssignedSequence: 17},
	}
	f.s.cfg.RunRepo = clearanceProbeRuns{get: func(ctx context.Context, requested uuid.UUID) (*run.Run, error) {
		f.note(ctx, "R")
		if requested != id {
			t.Errorf("read run %s, want %s", requested, id)
		}
		return f.subject, f.runErr
	}}
	f.s.cfg.WatchSeatRepo = clearanceProbeSeats{get: func(ctx context.Context, account, repo string) (watchseat.Seat, error) {
		f.note(ctx, "S")
		if account != f.subject.AccountID || repo != f.subject.Repo {
			t.Errorf("seat lookup in wrong partition %q %q", account, repo)
		}
		return f.seat, f.seatErr
	}}
	f.s.watchCaptainRead = func(ctx context.Context, account *uuid.UUID, repo string) (*captain.Record, error) {
		f.note(ctx, "C")
		if repo != f.subject.Repo || (account == nil) != (f.subject.AccountID == "") ||
			(account != nil && account.String() != f.subject.AccountID) {
			t.Errorf("captain lookup in wrong partition %v %q", account, repo)
		}
		return f.rec, f.captainErr
	}
	return f
}

func (f *clearanceProbeFixture) note(ctx context.Context, step string) {
	f.calls += step
	f.contexts = append(f.contexts, ctx)
	if f.before != nil {
		f.before(f.calls)
	}
}

func (f *clearanceProbeFixture) scan(ctx context.Context, _ *run.Run, _ watchseat.Seat) watchClearanceDecision {
	f.note(ctx, "X")
	return watchClearanceDecision{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeClearance,
		Reason: watchClearanceReasonNoCodeOverlap}
}

func TestWatchClearanceSeat(t *testing.T) {
	fault := errors.New("read failed")
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(*clearanceProbeFixture)
		calls  string
	}{
		{"no run store", func(f *clearanceProbeFixture) { f.s.cfg.RunRepo = nil }, ""},
		{"no seat store", func(f *clearanceProbeFixture) { f.s.cfg.WatchSeatRepo = nil }, ""},
		{"no captain reader", func(f *clearanceProbeFixture) { f.s.watchCaptainRead = nil }, ""},
		{"run error with row", func(f *clearanceProbeFixture) { f.runErr = fault }, "R"},
		{"missing run", func(f *clearanceProbeFixture) { f.subject = nil }, "R"},
		{"wrong run", func(f *clearanceProbeFixture) { f.subject.ID = uuid.New() }, "R"},
		{"invalid account", func(f *clearanceProbeFixture) { f.subject.AccountID, f.seat.AccountID = "bad", "bad" }, "R"},
		{"invalid repository", func(f *clearanceProbeFixture) { f.subject.Repo, f.seat.Repository = "", "" }, "R"},
		{"missing seat", func(f *clearanceProbeFixture) { f.seatErr = watchseat.ErrNotFound }, "RS"},
		{"seat error with row", func(f *clearanceProbeFixture) { f.seatErr = fault }, "RS"},
		{"retired", func(f *clearanceProbeFixture) { f.seat.RetiredAt = &now }, "RS"},
		{"empty seat id", func(f *clearanceProbeFixture) { f.seat.ID = "" }, "RS"},
		{"missing generation", func(f *clearanceProbeFixture) { f.seat.Generation = 0 }, "RS"},
		{"wrong repository", func(f *clearanceProbeFixture) { f.seat.Repository = "Org/project" }, "RS"},
		{"wrong account", func(f *clearanceProbeFixture) { f.seat.AccountID = uuid.NewString() }, "RS"},
		{"null seat account", func(f *clearanceProbeFixture) { f.seat.AccountID = "" }, "RS"},
		{"null run account", func(f *clearanceProbeFixture) { f.subject.AccountID = "" }, "RS"},
		{"captain error with record", func(f *clearanceProbeFixture) { f.captainErr = fault }, "RSC"},
		{"vacancy", func(f *clearanceProbeFixture) { f.rec = nil }, "RSC"},
		{"changed subject", func(f *clearanceProbeFixture) { f.rec.Subject = "github:other" }, "RSC"},
		{"reassigned", func(f *clearanceProbeFixture) { f.rec.AssignedSequence++ }, "RSC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := clearanceNewProbe(t)
			tc.change(f)
			f.before = func(calls string) {
				if len(calls) > len(tc.calls) {
					t.Fatalf("unexpected call %q, should stop after %q", calls, tc.calls)
				}
			}
			w := watchClearanceWindowFor(time.Now(), time.Now())
			got := f.s.watchClearanceRead(t.Context(), w, f.id, f.scan)
			if got != nil || f.calls != tc.calls {
				t.Fatalf("admitted=%t calls=%q, want refusal after %q", got != nil, f.calls, tc.calls)
			}
		})
	}
	for _, account := range []string{uuid.NewString(), "", uuid.Nil.String()} {
		t.Run("eligible "+account, func(t *testing.T) {
			f := clearanceNewProbe(t)
			f.subject.AccountID, f.seat.AccountID = account, account
			got := f.s.watchClearanceRead(t.Context(), watchClearanceWindowFor(time.Now(), time.Now()), f.id, f.scan)
			if got == nil || got.subject != f.subject || got.seat.ID != f.seat.ID || got.seat.AccountID != account ||
				got.seat.Generation != 3 || got.decision.Outcome != "clearance" || f.calls != "RSCXSC" {
				t.Fatalf("wrong confirmed check %+v calls=%q", got, f.calls)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*clearanceProbeFixture)
	}{
		{"seat id", func(f *clearanceProbeFixture) { f.seat.ID = uuid.NewString() }},
		{"generation", func(f *clearanceProbeFixture) { f.seat.Generation++ }},
		{"account", func(f *clearanceProbeFixture) { f.seat.AccountID = "" }},
		{"repository", func(f *clearanceProbeFixture) { f.seat.Repository = "org/other" }},
		{"retirement", func(f *clearanceProbeFixture) { f.seat.RetiredAt = &now }},
		{"captain", func(f *clearanceProbeFixture) { f.rec.Subject = "github:other" }},
		{"assignment", func(f *clearanceProbeFixture) { f.rec.AssignedSequence++ }},
		{"changed binding", func(f *clearanceProbeFixture) { f.seat.CaptainSubject, f.rec.Subject = "new", "new" }},
		{"rebound sequence", func(f *clearanceProbeFixture) { f.seat.CaptainSequence++; f.rec.AssignedSequence++ }},
	} {
		t.Run("reconfirm "+tc.name, func(t *testing.T) {
			f := clearanceNewProbe(t)
			f.before = func(calls string) {
				if calls == "RSCX" {
					tc.change(f)
				}
			}
			if got := f.s.watchClearanceRead(t.Context(), watchClearanceWindowFor(now, now), f.id, f.scan); got != nil ||
				(f.calls != "RSCXS" && f.calls != "RSCXSC") {
				t.Fatalf("admitted=%t after seat change, calls=%q", got != nil, f.calls)
			}
		})
	}
}

// Simulate a deadline that has arrived before its timer callback runs.
type clearanceDelayedTimer struct {
	context.Context
	end time.Time
}

func (c clearanceDelayedTimer) Deadline() (time.Time, bool) { return c.end, true }

func TestWatchClearanceWindow(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hook, finish time.Duration
	}{
		{"early hook", time.Second, 23 * time.Second},
		{"exhausted route", 26 * time.Second, 30500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			hook := start.Add(tc.hook)
			w := watchClearanceWindowFor(start, hook)
			if w.readEnd.Sub(hook) < 2*time.Second {
				t.Fatalf("only %v for seat and scope after hook, need at least 2s", w.readEnd.Sub(hook))
			}
			if w.finish.Sub(start) != tc.finish || w.readEnd.Sub(start) != tc.finish-2400*time.Millisecond ||
				w.rowEnd.Sub(start) != tc.finish-1200*time.Millisecond {
				t.Fatalf("read/row/finish offsets = %v/%v/%v", w.readEnd.Sub(start), w.rowEnd.Sub(start), w.finish.Sub(start))
			}
		})
	}
	t.Run("timer lag", func(t *testing.T) {
		f := clearanceNewProbe(t)
		if f.s.watchClearanceProbe(clearanceDelayedTimer{t.Context(), time.Now()}, f.id) != nil || f.calls != "" {
			t.Fatalf("read past absolute cutoff before timer callback: %q", f.calls)
		}
	})
	t.Run("expired request and carryover", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			type key struct{}
			parent, cancel := context.WithDeadline(context.WithValue(t.Context(), key{}, 42), time.Now())
			defer cancel()
			f := clearanceNewProbe(t)
			w := watchClearanceWindowFor(time.Now(), time.Now())
			f.before = func(string) { time.Sleep(time.Second) }
			got := f.s.watchClearanceRead(parent, w, f.id, f.scan)
			if got == nil || f.calls != "RSCXSC" || got.decision.Outcome != "clearance" {
				t.Fatalf("stored event lost or degraded: %+v calls=%q", got, f.calls)
			}
			for i, ctx := range f.contexts {
				want := w.readEnd
				if i >= 4 {
					want = w.readEnd.Add(100 * time.Millisecond)
				}
				if end, _ := ctx.Deadline(); !end.Equal(want) || ctx.Value(key{}) != 42 || ctx.Err() != context.Canceled {
					t.Fatalf("call %d deadline=%v want %v, value=%v err=%v", i, end, want, ctx.Value(key{}), ctx.Err())
				}
			}
			for _, end := range []time.Time{w.rowEnd, w.finish} {
				ctx, stop := watchClearanceContext(parent, end)
				deadline, _ := ctx.Deadline()
				if !deadline.Equal(end) || ctx.Err() != nil || time.Until(deadline) < 10*time.Second {
					t.Errorf("unused read time lost: deadline=%v want %v err=%v", deadline, end, ctx.Err())
				}
				stop()
			}
		})
	})
	for _, tc := range []struct {
		name, stall, calls string
		fail, late         string
	}{
		{name: "expired run", stall: "R", calls: "RRSC"},
		{name: "expired seat", stall: "RS", calls: "RSRSC"},
		{name: "expired captain", stall: "RSC", calls: "RSCRSC"},
		{name: "expired probe error", stall: "RS", fail: "RS", calls: "RSRSC"},
		{name: "failed recovery", stall: "RS", fail: "RSRS", calls: "RSRS"},
		{name: "expired recovery", stall: "RS", late: "RSRSC", calls: "RSRSC"},
		{name: "late scan success", stall: "RSCX", calls: "RSCXSC"},
		{name: "lost seat after timeout", stall: "RSCX", fail: "RSCXS", calls: "RSCXS"},
		{name: "expired reconfirmation", stall: "RSCX", late: "RSCXSC", calls: "RSCXSC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := clearanceNewProbe(t)
				start := time.Now()
				w := watchClearanceWindowFor(start, start)
				f.before = func(calls string) {
					f.seatErr = nil
					if calls == "RSR" {
						// Recovery must use its own verified identity.
						f.seat.ID = uuid.NewString()
					}
					if calls == tc.stall {
						time.Sleep(time.Until(w.readEnd))
					}
					if calls == tc.fail {
						f.seatErr = errors.New("unavailable")
					}
					if calls == tc.late {
						time.Sleep(101 * time.Millisecond)
					}
				}
				got := f.s.watchClearanceRead(t.Context(), w, f.id, f.scan)
				if f.calls != tc.calls {
					t.Fatalf("calls=%q, want %q", f.calls, tc.calls)
				}
				for _, ctx := range f.contexts[len(tc.stall):] {
					if end, _ := ctx.Deadline(); !end.Equal(w.readEnd.Add(100*time.Millisecond)) || ctx.Err() == nil {
						t.Fatalf("recovery cutoff offset=%v err=%v", end.Sub(w.readEnd), ctx.Err())
					}
				}
				if tc.late != "" || (tc.fail != "" && tc.fail != tc.stall) {
					if got != nil {
						t.Fatalf("unconfirmed check survived: %+v", got)
					}
					return
				}
				if got == nil || got.seat.ID != f.seat.ID || got.decision.Outcome != "unknown" ||
					got.decision.Reason != "check_timeout" || !slices.Equal(got.decision.Evidence, []string{"check_timeout"}) {
					t.Fatalf("want confirmed unknown/check_timeout, got %+v", got)
				}
			})
		})
	}
	t.Run("expired reserve", func(t *testing.T) {
		f := clearanceNewProbe(t)
		start := time.Now().Add(-time.Minute)
		if got := f.s.watchClearanceRead(t.Context(), watchClearanceWindowFor(start, start), f.id, f.scan); got != nil || f.calls != "" {
			t.Fatalf("started work after reserve: calls=%q", f.calls)
		}
	})
	t.Run("sweep without run store", func(t *testing.T) {
		f := clearanceNewProbe(t)
		f.s.cfg.RunRepo = nil
		if f.s.watchClearanceSweepSeat(t.Context(), f.subject) || f.calls != "" {
			t.Fatalf("unwired sweep admitted or read a seat: %q", f.calls)
		}
	})
	t.Run("sweep unwired", func(t *testing.T) {
		f := clearanceNewProbe(t)
		f.s.watchCaptainRead = nil
		if f.s.watchClearanceSweepSeat(t.Context(), f.subject) || f.calls != "" {
			t.Fatalf("unwired sweep admitted or read a seat: %q", f.calls)
		}
	})
	t.Run("sweep canceled", func(t *testing.T) {
		f := clearanceNewProbe(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if f.s.watchClearanceSweepSeat(ctx, f.subject) || f.calls != "" {
			t.Fatalf("canceled sweep made reads %q", f.calls)
		}
	})
	t.Run("independent sweep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := clearanceNewProbe(t)
			start := time.Now()
			if !f.s.watchClearanceSweepSeat(t.Context(), f.subject) || f.calls != "SC" {
				t.Fatalf("sweep did not independently verify seat: %q", f.calls)
			}
			for _, ctx := range f.contexts {
				if end, _ := ctx.Deadline(); end.Sub(start) != 200*time.Millisecond || ctx.Err() != context.Canceled {
					t.Fatalf("sweep budget=%v err=%v", end.Sub(start), ctx.Err())
				}
			}
			f.rec.AssignedSequence++
			if got := f.s.watchClearanceRead(t.Context(), watchClearanceWindowFor(start, start), f.id, f.scan); got != nil || f.calls != "SCRSC" {
				t.Fatalf("reused sweep identity: calls=%q", f.calls)
			}
		})
	})
	t.Run("slow sweep seat", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := clearanceNewProbe(t)
			f.before = func(string) { time.Sleep(201 * time.Millisecond) }
			if f.s.watchClearanceSweepSeat(t.Context(), f.subject) || f.calls != "S" {
				t.Fatalf("sweep continued past 200ms: %q", f.calls)
			}
		})
	})
}
