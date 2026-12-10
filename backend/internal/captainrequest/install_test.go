package captainrequest

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// TestInstallRetirementHooks_EndToEnd (#5935, cross-boundary) drives the REAL
// run and campaign postgres repositories with the hooks installed exactly as
// fishhawkd installs them: a scopeamendment-style Set observer first, then
// InstallRetirementHooks. TransitionRun(failed) retires the run_terminal
// request AND still fires the Set observer; TransitionCampaign(cancelled)
// retires the campaign_terminal request; RetryRun back to running and a second
// failure leave the request retired with ONE retired entry.
// COUNTERFACTUAL: skip the run (or campaign) arm in InstallRetirementHooks ->
// that request stays open -> RED.
func TestInstallRetirementHooks_EndToEnd(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	ctx := context.Background()
	runRepo := run.NewPostgresRepository(f.pool)
	campaignRepo := campaign.NewPostgresRepository(f.pool)

	var (
		mu      sync.Mutex
		setRuns []run.State
	)
	runRepo.(run.TerminalRunObservable).SetRunTerminalObserver(func(_ context.Context, r *run.Run) {
		mu.Lock()
		defer mu.Unlock()
		setRuns = append(setRuns, r.State)
	})
	InstallRetirementHooks(runRepo, campaignRepo, f.eval, discardLogger())

	runID := seedRun(t, f.pool, f.acct, "o/r")
	cid := seedCampaign(t, f.pool, f.acct, "o/r")
	rr := f.mustRaise(t, raiser, retireBody("o/r", "run", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	rc := f.mustRaise(t, raiser, retireBody("o/r", "campaign", RetirePredicate{Predicate: PredicateCampaignTerminal, Ref: cid}))

	if _, err := runRepo.TransitionRun(ctx, uuid.MustParse(runID), run.StateFailed); err != nil {
		t.Fatalf("TransitionRun(failed): %v", err)
	}
	e := f.assertRetiredOnce(t, rr.ID(), PredicateRunTerminal)
	assertObserved(t, e.payload.Evidence, "failed", testBase)
	mu.Lock()
	gotSet := append([]run.State(nil), setRuns...)
	mu.Unlock()
	if len(gotSet) != 1 || gotSet[0] != run.StateFailed {
		t.Fatalf("pre-installed Set observer calls = %v, want exactly [failed]: InstallRetirementHooks displaced the lapse hook's slot", gotSet)
	}
	if s := f.state(t, rc.ID()); s != StateOpen {
		t.Fatalf("campaign_terminal request %s = %s before its campaign transitioned, want open", rc.ID(), s)
	}

	if _, err := campaignRepo.TransitionCampaign(ctx, uuid.MustParse(cid), campaign.StateCancelled); err != nil {
		t.Fatalf("TransitionCampaign(cancelled): %v", err)
	}
	ec := f.assertRetiredOnce(t, rc.ID(), PredicateCampaignTerminal)
	assertObserved(t, ec.payload.Evidence, "cancelled", testBase)

	// Revival: a retired request never reopens and is never retired twice.
	if _, err := runRepo.RetryRun(ctx, uuid.MustParse(runID), run.StateRunning); err != nil {
		t.Fatalf("RetryRun(running): %v", err)
	}
	if _, err := runRepo.TransitionRun(ctx, uuid.MustParse(runID), run.StateFailed); err != nil {
		t.Fatalf("TransitionRun(failed) after retry: %v", err)
	}
	f.assertRetiredOnce(t, rr.ID(), PredicateRunTerminal)
}

// countingAdder is a run repository that records AddRunTerminalObserver
// calls and nothing else.
type countingAdder struct{ adds int }

func (c *countingAdder) AddRunTerminalObserver(run.TerminalRunObserver) { c.adds++ }

// countingCampaignObservable records SetCampaignTerminalObserver calls.
type countingCampaignObservable struct{ sets int }

func (c *countingCampaignObservable) SetCampaignTerminalObserver(campaign.TerminalCampaignObserver) {
	c.sets++
}

// TestInstallRetirementHooks_DegradedWiringWarns pins the two fail-soft arms
// of InstallRetirementHooks: a nil evaluator installs NOTHING (an observer
// closed over a nil evaluator would panic in TransitionRun's caller) and
// WARNs; a repository lacking the capability WARNs naming the arm and its
// type, while the other arm is still wired.
// COUNTERFACTUAL: drop the nil-evaluator return -> adds = 1 -> RED; drop
// either capability else-branch -> its WARN line is missing -> RED.
func TestInstallRetirementHooks_DegradedWiringWarns(t *testing.T) {
	capture := func() (*slog.Logger, *bytes.Buffer) {
		var buf bytes.Buffer
		return slog.New(slog.NewTextHandler(&buf, nil)), &buf
	}

	t.Run("nil_evaluator", func(t *testing.T) {
		logger, buf := capture()
		adder, camp := &countingAdder{}, &countingCampaignObservable{}
		InstallRetirementHooks(adder, camp, nil, logger)
		if adder.adds != 0 || camp.sets != 0 {
			t.Fatalf("nil evaluator installed observers: run adds = %d, campaign sets = %d, want 0 and 0", adder.adds, camp.sets)
		}
		if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "no evaluator") {
			t.Fatalf("log = %q, want a WARN naming the missing evaluator", out)
		}
	})

	f := newEvalFixture(t, Limits{})

	t.Run("run_repo_lacks_adder", func(t *testing.T) {
		logger, buf := capture()
		camp := &countingCampaignObservable{}
		InstallRetirementHooks(struct{}{}, camp, f.eval, logger)
		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "run-terminal retirement hook NOT wired") || !strings.Contains(out, "struct {}") {
			t.Fatalf("log = %q, want a WARN naming the run arm and the repository type", out)
		}
		if strings.Contains(out, "campaign-terminal") || camp.sets != 1 {
			t.Fatalf("campaign arm: sets = %d, log = %q, want it wired with no WARN", camp.sets, out)
		}
	})

	t.Run("campaign_repo_lacks_observable", func(t *testing.T) {
		logger, buf := capture()
		adder := &countingAdder{}
		InstallRetirementHooks(adder, struct{}{}, f.eval, logger)
		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "campaign-terminal retirement hook NOT wired") || !strings.Contains(out, "struct {}") {
			t.Fatalf("log = %q, want a WARN naming the campaign arm and the repository type", out)
		}
		if strings.Contains(out, "run-terminal") || adder.adds != 1 {
			t.Fatalf("run arm: adds = %d, log = %q, want it wired with no WARN", adder.adds, out)
		}
	})
}

// TestInstallRetirementHooks_NilLoggerDefaults pins the nil-logger arm: a nil
// logger selects slog.Default() rather than dereferencing nil, and a nil
// evaluator still installs nothing.
// COUNTERFACTUAL: drop the nil-logger default -> the nil-evaluator WARN
// dereferences a nil *slog.Logger -> panic -> RED.
func TestInstallRetirementHooks_NilLoggerDefaults(t *testing.T) {
	adder, camp := &countingAdder{}, &countingCampaignObservable{}
	InstallRetirementHooks(adder, camp, nil, nil)
	if adder.adds != 0 || camp.sets != 0 {
		t.Fatalf("nil evaluator installed observers: run adds = %d, campaign sets = %d, want 0 and 0", adder.adds, camp.sets)
	}
}

// TestEvaluator_NilLoggerDefaults pins NewEvaluator's nil-logger arm: the
// evaluator WARNs through slog.Default(), never a nil logger.
// COUNTERFACTUAL: drop the default -> e.logger is nil -> RED.
func TestEvaluator_NilLoggerDefaults(t *testing.T) {
	f := newDeskFixture(t, Options{})
	e := NewEvaluator(f.desk, EvaluatorOptions{})
	if e.logger == nil || e.logger != slog.Default() {
		t.Fatalf("NewEvaluator(nil Logger).logger = %p, want slog.Default() %p", e.logger, slog.Default())
	}
}

// sweeperLimits returns the shipped defaults with a short sweep interval, so
// RunSweeper ticks within a test's deadline.
func sweeperLimits() Limits {
	l := DefaultLimits()
	l.SweepInterval = 10 * time.Millisecond
	return l
}

// TestEvaluator_RunSweeper_RetiresOnTickAndStops (ADR-159 D4 periodic sweep;
// #5935): with NO hook installed, a run_terminal request whose run already
// failed is retired by the ticker alone, and RunSweeper returns once its ctx
// is cancelled — the fishhawkd shutdown contract.
// COUNTERFACTUAL: drop the ticker's sweepOnce call -> the request stays open
// -> RED; drop the ctx.Done arm -> RunSweeper never returns -> RED.
func TestEvaluator_RunSweeper_RetiresOnTickAndStops(t *testing.T) {
	f := newEvalFixture(t, sweeperLimits())
	runID := seedRun(t, f.pool, f.acct, "o/r")
	r := f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateRunTerminal, Ref: runID}))
	f.setRunState(t, runID, "failed")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.eval.RunSweeper(ctx)
	}()

	deadline := time.Now().Add(15 * time.Second)
	for f.state(t, r.ID()) != StateRetired {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("request %s still open after 15s of %s sweeps", r.ID(), sweeperLimits().SweepInterval)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunSweeper did not return after its ctx was cancelled")
	}
	f.assertRetiredOnce(t, r.ID(), PredicateRunTerminal)
}

// TestEvaluator_SweepOnce_LogsAndSurvives pins sweepOnce's two fail-soft arms:
// a failed candidate read and a panicking Retire are each logged at WARN and
// swallowed, so the ticker keeps running; after the panic the evaluator's
// mutex is released and a following sweep proceeds.
// COUNTERFACTUAL: drop the recover -> the panic escapes the ticker goroutine
// -> RED; drop the error WARN -> the "sweep failed" line is missing -> RED.
func TestEvaluator_SweepOnce_LogsAndSurvives(t *testing.T) {
	f := newEvalFixture(t, Limits{})
	var buf bytes.Buffer
	f.eval.logger = slog.New(slog.NewTextHandler(&buf, nil))

	t.Run("candidate_read_fails", func(t *testing.T) {
		buf.Reset()
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		f.eval.sweepOnce(cancelled)
		if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "sweep failed") {
			t.Fatalf("log = %q, want a WARN naming the failed sweep", out)
		}
	})

	t.Run("retire_panics", func(t *testing.T) {
		buf.Reset()
		f.mustRaise(t, raiser, retireBody("o/r", "q", RetirePredicate{Predicate: PredicateExpiresAt, At: testBase.Add(time.Hour).Format(time.RFC3339)}))
		inner := f.eval.retire
		f.eval.retire = func(context.Context, RetireParams) (*Request, bool, error) { panic("boom") }
		f.eval.sweepOnce(context.Background())
		f.eval.retire = inner
		if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "sweep panicked") || !strings.Contains(out, "boom") {
			t.Fatalf("log = %q, want a WARN naming the recovered panic", out)
		}
		if res, err := f.eval.Sweep(context.Background()); err != nil || res.Examined != 1 {
			t.Fatalf("sweep after a recovered panic = %+v, %v; want 1 examined (mutex released)", res, err)
		}
	})
}
