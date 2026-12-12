package server

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// wsNow is the fixed clock of every watch-section test.
var wsNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// wsCandidate is case (a): a host-spawnable run whose active implement stage
// is pending and has been quiet for 30 minutes, with no slot row, no
// heartbeat, no hold and the 10-minute bound. Every other case mutates it.
func wsCandidate() watchStrandedCandidate {
	r := &run.Run{ID: uuid.New(), AutoDispatch: true, RunnerKind: run.RunnerKindLocal, CreatedAt: wsNow.Add(-time.Hour)}
	plan := &run.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 1, Type: run.StageTypePlan,
		State: run.StageStateSucceeded, UpdatedAt: wsNow.Add(-time.Hour)}
	impl := &run.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 2, Type: run.StageTypeImplement,
		State: run.StageStatePending, UpdatedAt: wsNow.Add(-30 * time.Minute)}
	return watchStrandedCandidate{Run: r, Stages: []*run.Stage{plan, impl}, Now: wsNow, Bound: watchStatusStrandedAfter}
}

func wsActive(c watchStrandedCandidate) *run.Stage { return c.Stages[len(c.Stages)-1] }

// wsRecord is a heartbeat with a 30 s interval (stale after 90 s) received
// age before wsNow.
func wsRecord(host string, age time.Duration, mutate func(*hostdispatcher.Heartbeat)) dispatcherheartbeat.Record {
	hb := hostdispatcher.Heartbeat{IntervalSeconds: 30, RunRefusals: []hostdispatcher.RunRefusal{}}
	if mutate != nil {
		mutate(&hb)
	}
	return dispatcherheartbeat.Record{HostLabel: host, Heartbeat: hb, ReceivedAt: wsNow.Add(-age)}
}

func wsRefusal(runID, stageID uuid.UUID) hostdispatcher.RunRefusal {
	return hostdispatcher.RunRefusal{RunID: runID.String(), StageID: stageID.String(), Code: "slot_wait",
		Disposition: hostdispatcher.DispositionWaiting, FirstAt: wsNow.Add(-time.Minute), LastAt: wsNow.Add(-time.Minute)}
}

func TestWatchStrandedStage(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*watchStrandedCandidate)
		want   bool
	}{
		{"a pending quiet past the bound strands", func(*watchStrandedCandidate) {}, true},
		{"b inside the bound does not", func(c *watchStrandedCandidate) {
			wsActive(*c).UpdatedAt = wsNow.Add(-5 * time.Minute)
		}, false},
		{"c a live queued row does not", func(c *watchStrandedCandidate) {
			c.Slot = &concurrency.Status{State: concurrency.SlotQueued, WaiterLive: true}
		}, false},
		{"d a held row does not", func(c *watchStrandedCandidate) {
			c.Slot = &concurrency.Status{State: concurrency.SlotHeld}
		}, false},
		{"e a fresh record with the run's entry does not", func(c *watchStrandedCandidate) {
			// The record names the run, so it also folds into since; a
			// 5 s bound keeps the stage past the bound so only the
			// fresh-entry exclusion keeps it off the list.
			c.Bound = 5 * time.Second
			c.Records = []dispatcherheartbeat.Record{wsRecord("h1", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
				hb.RunRefusals = []hostdispatcher.RunRefusal{wsRefusal(c.Run.ID, wsActive(*c).ID)}
			})}
		}, false},
		{"f that entry on a stale record strands", func(c *watchStrandedCandidate) {
			c.Records = []dispatcherheartbeat.Record{wsRecord("h1", 20*time.Minute, func(hb *hostdispatcher.Heartbeat) {
				hb.RunRefusals = []hostdispatcher.RunRefusal{wsRefusal(c.Run.ID, wsActive(*c).ID)}
			})}
		}, true},
		{"g auto_dispatch false does not", func(c *watchStrandedCandidate) { c.Run.AutoDispatch = false }, false},
		{"h runner_kind github_actions does not", func(c *watchStrandedCandidate) {
			c.Run.RunnerKind = run.RunnerKindGitHubActions
		}, false},
		{"i an effective hold does not", func(c *watchStrandedCandidate) {
			c.Hold = &runDispatchHoldPayload{HeldRunID: c.Run.ID.String(), Reason: "r"}
		}, false},
		{"j an earlier stage still running does not", func(c *watchStrandedCandidate) {
			c.Stages[0].State = run.StageStateRunning
			c.Stages[0].UpdatedAt = wsNow.Add(-time.Hour)
		}, false},
		{"k awaiting_host_dispatch strands like pending", func(c *watchStrandedCandidate) {
			wsActive(*c).State = run.StageStateAwaitingHostDispatch
		}, true},
		{"an entry naming another stage on a fresh record is discarded", func(c *watchStrandedCandidate) {
			c.Bound = 5 * time.Second
			c.Records = []dispatcherheartbeat.Record{wsRecord("h1", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
				hb.RunRefusals = []hostdispatcher.RunRefusal{wsRefusal(c.Run.ID, uuid.New())}
			})}
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := wsCandidate()
			tc.mutate(&c)
			v := watchClassifyStage(c)
			if got := v.Stranded != nil; got != tc.want {
				t.Fatalf("stranded = %v, want %v (verdict %+v)", got, tc.want, v)
			}
			if v.Blocked != nil {
				t.Fatalf("dispatcher_blocked = %+v, want none", v.Blocked)
			}
			if tc.want {
				act := wsActive(c)
				if v.Stranded.RunID != c.Run.ID.String() || v.Stranded.StageID != act.ID.String() ||
					v.Stranded.StageState != string(act.State) || v.Stranded.StageType != string(run.StageTypeImplement) {
					t.Fatalf("stranded entry = %+v, want run %s stage %s", v.Stranded, c.Run.ID, act.ID)
				}
			}
		})
	}
}

func TestWatchStrandedStage_DeadWaiterQueuedRow(t *testing.T) {
	for _, tc := range []struct {
		live bool
		want bool
	}{{live: false, want: true}, {live: true, want: false}} {
		c := wsCandidate()
		c.Slot = &concurrency.Status{State: concurrency.SlotQueued, WaiterLive: tc.live}
		if got := watchClassifyStage(c).Stranded != nil; got != tc.want {
			t.Errorf("queued row waiter_live=%v: stranded = %v, want %v", tc.live, got, tc.want)
		}
	}
}

func TestWatchStrandedStage_Since(t *testing.T) {
	recent := wsNow.Add(-2 * time.Minute)
	arms := []struct {
		name   string
		mutate func(*watchStrandedCandidate)
	}{
		{"predecessor UpdatedAt", func(c *watchStrandedCandidate) { c.Stages[0].UpdatedAt = recent }},
		// The composer folds the run's and every ancestor's newest
		// run_dispatch_hold_cleared into LatestHoldClear.
		{"hold clear on the run or an ancestor", func(c *watchStrandedCandidate) { c.LatestHoldClear = recent }},
		{"stale record naming the run", func(c *watchStrandedCandidate) {
			c.Records = []dispatcherheartbeat.Record{wsRecord("h1", 2*time.Minute, func(hb *hostdispatcher.Heartbeat) {
				hb.RunRefusals = []hostdispatcher.RunRefusal{wsRefusal(c.Run.ID, wsActive(*c).ID)}
			})}
		}},
	}
	base := wsCandidate()
	if v := watchClassifyStage(base); v.Stranded == nil {
		t.Fatalf("fixture: the unmutated candidate must strand, got %+v", v)
	}
	for _, a := range arms {
		t.Run(a.name, func(t *testing.T) {
			c := wsCandidate()
			a.mutate(&c)
			if v := watchClassifyStage(c); v.Stranded != nil || v.Blocked != nil {
				t.Fatalf("a %s inside the bound must keep the stage off both lists, got %+v / %+v", a.name, v.Stranded, v.Blocked)
			}
			c.Now = wsNow.Add(watchStatusStrandedAfter)
			v := watchClassifyStage(c)
			if v.Stranded == nil || !v.Stranded.Since.Equal(recent) {
				t.Fatalf("past the bound since must be the %s (%s), got %+v", a.name, recent, v.Stranded)
			}
		})
	}
}

func TestWatchStrandedStage_DispatcherWideCauses(t *testing.T) {
	today := wsNow.Format(time.DateOnly)
	yesterday := wsNow.AddDate(0, 0, -1).Format(time.DateOnly)
	arms := []struct {
		name      string
		rec       dispatcherheartbeat.Record
		wantCause string
		wantCode  string
	}{
		{"paused", wsRecord("h-paused", 30*time.Second, func(hb *hostdispatcher.Heartbeat) { hb.Paused = true }),
			watchDispatcherCausePaused, ""},
		{"tick failure", wsRecord("h-failing", 30*time.Second, func(hb *hostdispatcher.Heartbeat) { hb.TickFailureCode = "list_runs_failed" }),
			watchDispatcherCauseTickFailure, "list_runs_failed"},
		{"daily cap today", wsRecord("h-capped", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
			hb.DailyCap, hb.SpawnsToday, hb.SpawnsDay = 3, 3, today
		}), watchDispatcherCauseDailyCap, ""},
		{"stale capped record does not block", wsRecord("h-stale", 20*time.Minute, func(hb *hostdispatcher.Heartbeat) {
			hb.DailyCap, hb.SpawnsToday, hb.SpawnsDay = 3, 3, today
		}), "", ""},
		{"yesterday's cap does not block", wsRecord("h-yesterday", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
			hb.DailyCap, hb.SpawnsToday, hb.SpawnsDay = 3, 3, yesterday
		}), "", ""},
		{"under the cap does not block", wsRecord("h-under", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
			hb.DailyCap, hb.SpawnsToday, hb.SpawnsDay = 3, 2, today
		}), "", ""},
	}
	for _, a := range arms {
		t.Run(a.name, func(t *testing.T) {
			c := wsCandidate()
			c.Records = []dispatcherheartbeat.Record{a.rec}
			v := watchClassifyStage(c)
			if a.wantCause == "" {
				if v.Stranded == nil || v.Blocked != nil {
					t.Fatalf("want stranded with no cause, got %+v / %+v", v.Stranded, v.Blocked)
				}
				return
			}
			if v.Stranded != nil {
				t.Fatalf("a fresh %s dispatcher must not list the stage stranded, got %+v", a.name, v.Stranded)
			}
			if v.Blocked == nil || v.Blocked.Host != a.rec.HostLabel || v.Blocked.Cause != a.wantCause ||
				v.Blocked.TickFailureCode != a.wantCode || v.Blocked.RunID != c.Run.ID.String() ||
				v.Blocked.StageID != wsActive(c).ID.String() {
				t.Fatalf("dispatcher_blocked = %+v, want host %s cause %s code %q", v.Blocked, a.rec.HostLabel, a.wantCause, a.wantCode)
			}
		})
	}
	t.Run("the newest blocking record names the host", func(t *testing.T) {
		c := wsCandidate()
		c.Records = []dispatcherheartbeat.Record{
			wsRecord("h-old", time.Minute, func(hb *hostdispatcher.Heartbeat) { hb.Paused = true }),
			wsRecord("h-new", 10*time.Second, func(hb *hostdispatcher.Heartbeat) { hb.TickFailureCode = "x_failed" }),
		}
		v := watchClassifyStage(c)
		if v.Blocked == nil || v.Blocked.Host != "h-new" || v.Blocked.Cause != watchDispatcherCauseTickFailure {
			t.Fatalf("dispatcher_blocked = %+v, want h-new tick_failure", v.Blocked)
		}
	})
}

func TestWatchStrandedStages_FailedInputsOmitSection(t *testing.T) {
	cands := []watchStrandedCandidate{wsCandidate()}
	sec, passed := watchStrandedStages(cands, nil)
	if sec == nil || len(sec.StrandedStages) != 1 || passed != nil {
		t.Fatalf("fixture: with no failed input the candidate must strand, got %+v / %+v", sec, passed)
	}
	if sec.StrandedAfterSeconds != 600 || sec.DispatcherBlocked == nil {
		t.Fatalf("section = %+v, want stranded_after_seconds 600 and a non-nil blocked list", sec)
	}
	failed := []watchUnavailable{{Source: watchSourceConcurrency, Reason: watchReasonReadFailed}}
	sec, passed = watchStrandedStages(cands, failed)
	if sec != nil {
		t.Fatalf("a failed input must omit the whole section, got %+v", sec)
	}
	if len(passed) != 1 || passed[0] != failed[0] {
		t.Fatalf("the failed entries must pass through, got %+v", passed)
	}
	// An empty candidate list still renders both lists as [].
	sec, _ = watchStrandedStages(nil, nil)
	b, _ := json.Marshal(sec)
	if !strings.Contains(string(b), `"stranded_stages":[]`) || !strings.Contains(string(b), `"dispatcher_blocked_stages":[]`) {
		t.Fatalf("empty section = %s, want both lists []", b)
	}
}

func wsPass(state run.StageState) *run.Stage {
	return &run.Stage{ID: uuid.New(), Type: run.StageTypeImplement, State: state}
}

func TestWatchQueuePhase(t *testing.T) {
	verifying := watchQueuePhaseVerifying
	live := &concurrency.Status{State: concurrency.SlotQueued, GroupKey: "repo:o/n:verify", Limit: 1, Position: 2, WaiterLive: true}
	dead := &concurrency.Status{State: concurrency.SlotQueued, GroupKey: "repo:o/n:verify", Limit: 1, Position: 2}
	held := &concurrency.Status{State: concurrency.SlotHeld, GroupKey: "repo:o/n:verify", Limit: 1}
	slotErr := errors.New("boom")
	cases := []struct {
		name        string
		stored      string
		live        bool
		pass        *run.Stage
		passErr     error
		slot        *concurrency.Status
		slotErr     error
		wantPhase   string
		wantUnavail string // source:reason
		wantSlot    *watchVerifySlot
	}{
		{name: "pending no row", stored: verifying, live: true, pass: wsPass(run.StageStatePending),
			wantPhase: watchQueuePhaseVerifyNotDispatched},
		{name: "awaiting_host_dispatch no row", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingHostDispatch),
			wantPhase: watchQueuePhaseVerifyNotDispatched},
		{name: "pending live queued row", stored: verifying, live: true, pass: wsPass(run.StageStatePending), slot: live,
			wantPhase: watchQueuePhaseVerifyQueued,
			wantSlot:  &watchVerifySlot{Group: "repo:o/n:verify", Status: stageConcurrencyStatusQueued, Position: 2}},
		{name: "pending dead-waiter row", stored: verifying, live: true, pass: wsPass(run.StageStatePending), slot: dead,
			wantPhase: watchQueuePhaseVerifyNotDispatched},
		{name: "pending held row", stored: verifying, live: true, pass: wsPass(run.StageStatePending), slot: held,
			wantPhase: watchQueuePhaseVerifyQueued,
			wantSlot:  &watchVerifySlot{Group: "repo:o/n:verify", Status: stageConcurrencyStatusHolding}},
		{name: "dispatched", stored: verifying, live: true, pass: wsPass(run.StageStateDispatched), wantPhase: verifying},
		{name: "running", stored: verifying, live: true, pass: wsPass(run.StageStateRunning), wantPhase: verifying},
		{name: "succeeded", stored: verifying, live: true, pass: wsPass(run.StageStateSucceeded), wantPhase: watchQueuePhaseVerifySettled},
		{name: "failed", stored: verifying, live: true, pass: wsPass(run.StageStateFailed), wantPhase: watchQueuePhaseVerifySettled},
		{name: "cancelled", stored: verifying, live: true, pass: wsPass(run.StageStateCancelled), wantPhase: watchQueuePhaseVerifySettled},
		{name: "awaiting_scope_decision", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingScopeDecision),
			wantPhase: watchQueuePhaseVerifyAwaitingScopeDecision},
		{name: "awaiting_approval restored gate", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingApproval),
			wantPhase: watchQueuePhaseVerifySettled},
		{name: "awaiting_input parked", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingInput),
			wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonNotDerived},
		{name: "awaiting_children parked", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingChildren),
			wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonNotDerived},
		{name: "awaiting_deployment parked", stored: verifying, live: true, pass: wsPass(run.StageStateAwaitingDeployment),
			wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonNotDerived},
		{name: "pending slot read failed", stored: verifying, live: true, pass: wsPass(run.StageStatePending), slotErr: slotErr,
			wantPhase: "", wantUnavail: watchSourceConcurrency + ":" + watchReasonReadFailed},
		{name: "pending slot store unwired", stored: verifying, live: true, pass: wsPass(run.StageStatePending),
			slotErr: errWatchSourceUnconfigured, wantPhase: "", wantUnavail: watchSourceConcurrency + ":" + watchReasonUnconfigured},
		{name: "pass stage read failed", stored: verifying, live: true, passErr: errors.New("boom"),
			wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonReadFailed},
		{name: "pass stage read failed beside a stale value", stored: verifying, live: true, pass: wsPass(run.StageStatePending),
			passErr: errors.New("boom"), wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonReadFailed},
		{name: "no pass stage", stored: verifying, live: true,
			wantPhase: "", wantUnavail: watchSourceRunStages + ":" + watchReasonNotDerived},
		{name: "slot error ignored while dispatched", stored: verifying, live: true, pass: wsPass(run.StageStateDispatched),
			slotErr: slotErr, wantPhase: verifying},
		{name: "held entry unchanged", stored: "", live: false, pass: wsPass(run.StageStatePending), wantPhase: ""},
		{name: "non-verifying live entry unchanged", stored: "advancing", live: true, pass: wsPass(run.StageStatePending),
			wantPhase: "advancing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.NewString()
			ov := watchQueuePhase(runID, tc.stored, tc.live, tc.pass, tc.passErr, tc.slot, tc.slotErr)
			if ov.Phase != tc.wantPhase {
				t.Fatalf("phase = %q, want %q", ov.Phase, tc.wantPhase)
			}
			if ov.Fields.StoredPhase != tc.stored {
				t.Fatalf("stored_phase = %q, want %q", ov.Fields.StoredPhase, tc.stored)
			}
			if tc.pass != nil && tc.passErr == nil && (ov.Fields.PassStageID != tc.pass.ID.String() || ov.Fields.PassStageState != string(tc.pass.State)) {
				t.Fatalf("pass fields = %+v, want %s/%s", ov.Fields, tc.pass.ID, tc.pass.State)
			}
			if tc.wantUnavail == "" {
				if ov.Unavailable != nil || ov.Fields.PhaseUnavailable {
					t.Fatalf("unexpected unavailable %+v (phase_unavailable %v)", ov.Unavailable, ov.Fields.PhaseUnavailable)
				}
			} else {
				if ov.Unavailable == nil || ov.Unavailable.Source+":"+ov.Unavailable.Reason != tc.wantUnavail ||
					ov.Unavailable.RunID != runID || !ov.Fields.PhaseUnavailable {
					t.Fatalf("unavailable = %+v phase_unavailable %v, want %s for run %s", ov.Unavailable, ov.Fields.PhaseUnavailable, tc.wantUnavail, runID)
				}
			}
			if (tc.wantSlot == nil) != (ov.Fields.VerifySlot == nil) || (tc.wantSlot != nil && *tc.wantSlot != *ov.Fields.VerifySlot) {
				t.Fatalf("verify_slot = %+v, want %+v", ov.Fields.VerifySlot, tc.wantSlot)
			}
			if tc.wantPhase != watchQueuePhaseVerifyNotDispatched && ov.Phase == watchQueuePhaseVerifyNotDispatched {
				t.Fatalf("phase must never be verify_not_dispatched here")
			}
			if tc.live && tc.stored == verifying && ov.Phase == verifying && (tc.pass == nil || tc.passErr != nil ||
				(tc.pass.State != run.StageStateDispatched && tc.pass.State != run.StageStateRunning)) {
				t.Fatalf("phase = verifying for pass stage %v (err %v); K6 allows it only for dispatched or running", tc.pass, tc.passErr)
			}
		})
	}
}

func TestWatchQueuePhase_HeadOfLineOverlaid(t *testing.T) {
	runID, entryID, heldID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	view := mergeQueueBaseView{
		BaseRef: "main",
		Entries: []mergeQueueEntryView{
			{RunID: runID, EntryID: entryID, State: "live", Phase: watchQueuePhaseVerifying},
			{RunID: uuid.NewString(), EntryID: heldID, State: "held", Position: 1},
		},
		// mergeQueueHeadOfLineFor copies the stored phase separately.
		HeadOfLine: &mergeQueueHeadOfLine{RunID: runID, EntryID: entryID, State: "live", Phase: watchQueuePhaseVerifying},
	}
	pass := wsPass(run.StageStatePending)
	overlays := map[string]watchQueueOverlay{
		entryID: watchQueuePhase(runID, watchQueuePhaseVerifying, true, pass, nil, nil, nil),
	}
	base := watchOverlayQueueBase(view, overlays)
	if base.Entries[0].Phase != watchQueuePhaseVerifyNotDispatched {
		t.Fatalf("entries[0].phase = %q, want verify_not_dispatched", base.Entries[0].Phase)
	}
	if base.HeadOfLine == nil || base.HeadOfLine.Phase != watchQueuePhaseVerifyNotDispatched {
		t.Fatalf("head_of_line = %+v, want phase verify_not_dispatched matching entries[0]", base.HeadOfLine)
	}
	if base.HeadOfLine.StoredPhase != watchQueuePhaseVerifying || base.HeadOfLine.PassStageID != pass.ID.String() {
		t.Fatalf("head_of_line overlay fields = %+v", base.HeadOfLine.watchQueuePhaseFields)
	}
	if base.Entries[1].Phase != "" || base.Entries[1].Position != 1 {
		t.Fatalf("held entry changed: %+v", base.Entries[1])
	}
	b, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"phase":"verifying"`) {
		t.Fatalf("no element may report phase verifying for a pending pass stage: %s", b)
	}
	if !strings.Contains(string(b), `"stored_phase":"verifying"`) || !strings.Contains(string(b), `"ejections":[]`) {
		t.Fatalf("body = %s, want stored_phase and an empty ejections list", b)
	}
}

func wsHolder(runID uuid.UUID) concurrencyHolder {
	return concurrencyHolder{RunID: runID, StageID: uuid.New(), Since: wsNow.Add(-time.Minute)}
}

func TestWatchRedactConcurrency(t *testing.T) {
	localRun, foreignRun := uuid.New(), uuid.New()
	lh, fh := wsHolder(localRun), wsHolder(foreignRun)
	block := toStageConcurrency(concurrency.Status{
		State: concurrency.SlotHeld, GroupKey: "account:local-implement:h1", Limit: 2,
		Holders: []concurrency.Holder{{RunID: lh.RunID, StageID: lh.StageID, Since: lh.Since}, {RunID: fh.RunID, StageID: fh.StageID, Since: fh.Since}},
	})
	got := watchRedactConcurrency(block, map[uuid.UUID]bool{localRun: true})
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{foreignRun.String(), fh.StageID.String()} {
		if strings.Contains(string(b), id) {
			t.Fatalf("foreign holder id %s present in %s", id, b)
		}
	}
	if !strings.Contains(string(b), lh.StageID.String()) {
		t.Fatalf("local holder missing from %s", b)
	}
	if got.OtherHolders != 1 || len(got.Holders) != 1 || len(got.Groups) != 1 ||
		got.Groups[0].OtherHolders != 1 || len(got.Groups[0].Holders) != 1 {
		t.Fatalf("redacted = %+v, want one local holder and other_holders 1 at both levels", got)
	}
	if watchRedactConcurrency(nil, nil) != nil {
		t.Fatal("nil block must redact to nil")
	}
}

func TestWatchConcurrencyGroups_RedactsOtherRepositories(t *testing.T) {
	runA, runB, otherRepo, otherAcct := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	local := map[uuid.UUID]bool{runA: true, runB: true}
	ha, ho1, ho2 := wsHolder(runA), wsHolder(otherRepo), wsHolder(otherAcct)
	holders := []concurrency.Holder{
		{RunID: ha.RunID, StageID: ha.StageID, Since: ha.Since},
		{RunID: ho1.RunID, StageID: ho1.StageID, Since: ho1.Since},
		{RunID: ho2.RunID, StageID: ho2.StageID, Since: ho2.Since},
	}
	group := "account:local-implement:h1"
	heldBlk := toStageConcurrency(concurrency.Status{State: concurrency.SlotHeld, GroupKey: group, Limit: 3, Holders: holders})
	queuedBlk := toStageConcurrency(concurrency.Status{State: concurrency.SlotQueued, GroupKey: group, Limit: 3, Position: 1,
		WaiterLive: true, Holders: holders})
	waiterStage := uuid.New()
	groups := watchConcurrencyGroups([]watchConcurrencyBlock{
		{RunID: runA, StageID: ha.StageID, Block: watchRedactConcurrency(heldBlk, local)},
		{RunID: runB, StageID: waiterStage, Block: watchRedactConcurrency(queuedBlk, local)},
		{RunID: runB, StageID: uuid.New(), Block: nil},
		// A queued pass stage of a run outside the local set is never a
		// waiter.
		{RunID: otherRepo, StageID: uuid.New(), Block: watchRedactConcurrency(queuedBlk, local)},
	}, local)
	if len(groups) != 1 {
		t.Fatalf("groups = %+v, want one", groups)
	}
	g := groups[0]
	if g.Group != group || g.Limit != 3 || g.OtherHolders != 2 || len(g.Holders) != 1 || g.Holders[0].StageID != ha.StageID {
		t.Fatalf("group = %+v, want one local holder and other_holders 2", g)
	}
	if len(g.Waiters) != 1 || g.Waiters[0].StageID != waiterStage || g.Waiters[0].Position != 1 || !g.Waiters[0].WaiterLive {
		t.Fatalf("waiters = %+v, want the one local queued stage", g.Waiters)
	}
	b, _ := json.Marshal(groups)
	for _, id := range []uuid.UUID{otherRepo, otherAcct, ho1.StageID, ho2.StageID} {
		if strings.Contains(string(b), id.String()) {
			t.Fatalf("foreign id %s present in %s", id, b)
		}
	}
	if strings.Contains(string(b), "other_waiters") {
		t.Fatalf("other_waiters has no source and must not be emitted: %s", b)
	}
}

// TestWatchHostDispatchers_ParentUnreadableNoUUID (E116.48 / #6201, D108
// R4): REST watch status keeps a parent_unreadable refusal for the reader's
// visible run but replaces its detail with the code, so a pre-upgrade
// dispatcher's "read parent run <uuid>" never reaches a reader who cannot see
// the parent. Copying the refusal verbatim leaks the uuid (RED).
func TestWatchHostDispatchers_ParentUnreadableNoUUID(t *testing.T) {
	child, parent := uuid.New(), uuid.New()
	rec := wsRecord("h-1", 10*time.Second, func(hb *hostdispatcher.Heartbeat) {
		hb.RunRefusals = []hostdispatcher.RunRefusal{{RunID: child.String(), Code: "parent_unreadable",
			Detail: "read parent run " + parent.String() + ": 500", FirstAt: wsNow.Add(-time.Minute), LastAt: wsNow}}
	})
	got := watchHostDispatchers("", []dispatcherheartbeat.Record{rec}, map[uuid.UUID]bool{child: true}, wsNow)
	if len(got) != 1 || len(got[0].RunRefusals) != 1 || got[0].RunRefusals[0].Code != "parent_unreadable" {
		t.Fatalf("dispatchers = %+v; want the child's parent_unreadable refusal kept", got)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), parent.String()) || got[0].RunRefusals[0].Detail != "parent_unreadable" {
		t.Fatalf("watch refusal = %s; want detail parent_unreadable, no parent uuid", raw)
	}
}

func TestWatchHostDispatchers_FiltersRefusals(t *testing.T) {
	visible, hidden := uuid.New(), uuid.New()
	local := map[uuid.UUID]bool{visible: true}
	cap5, impl2 := 5, 2
	fresh := wsRecord("h-fresh", 30*time.Second, func(hb *hostdispatcher.Heartbeat) {
		hb.InFlight, hb.DailyCap, hb.SpawnsToday, hb.HostCapacity, hb.HostImplementLimit = 1, 10, 4, &cap5, &impl2
		hb.RunRefusals = []hostdispatcher.RunRefusal{
			wsRefusal(visible, uuid.New()), wsRefusal(hidden, uuid.New()), {RunID: "not-a-uuid", Code: "x"},
		}
	})
	stale := wsRecord("h-stale", 2*time.Minute, nil)
	slow := wsRecord("h-slow", 4*time.Minute, func(hb *hostdispatcher.Heartbeat) { hb.IntervalSeconds = 120 })
	future := wsRecord("h-future", -30*time.Second, nil)
	if d := watchHostDispatchers("", []dispatcherheartbeat.Record{future}, local, wsNow); len(d) != 1 || d[0].AgeSeconds != 0 || !d[0].Fresh {
		t.Fatalf("future record = %+v, want age clamped to 0 and fresh within the skew", d)
	}
	foreign := wsRecord("h-foreign", 10*time.Second, nil)
	foreign.AccountID = "acct-b"
	got := watchHostDispatchers("acct-a", []dispatcherheartbeat.Record{fresh, stale, slow, foreign}, local, wsNow)
	if len(got) != 3 {
		t.Fatalf("dispatchers = %+v, want the account's three (the foreign row dropped)", got)
	}
	f := got[0]
	if !f.Fresh || f.AgeSeconds != 30 || f.StaleAfterSeconds != 90 || f.InFlight != 1 || f.DailyCap != 10 ||
		f.SpawnsToday != 4 || *f.HostCapacity != 5 || *f.HostImplementLimit != 2 {
		t.Fatalf("fresh = %+v", f)
	}
	if len(f.RunRefusals) != 1 || f.RunRefusals[0].RunID != visible.String() {
		t.Fatalf("run_refusals = %+v, want only the visible run's", f.RunRefusals)
	}
	if got[1].Fresh || got[1].StaleAfterSeconds != 90 || got[1].RunRefusals == nil {
		t.Fatalf("stale = %+v, want stale at 90 s with [] refusals", got[1])
	}
	if !got[2].Fresh || got[2].StaleAfterSeconds != 360 {
		t.Fatalf("slow = %+v, want fresh on its own 360 s interval", got[2])
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), hidden.String()) || strings.Contains(string(b), "h-foreign") {
		t.Fatalf("hidden run or foreign host present in %s", b)
	}
	if un := watchHostDispatchers("", []dispatcherheartbeat.Record{foreign, stale}, local, wsNow); len(un) != 1 || un[0].Host != "h-stale" {
		t.Fatalf("untenanted caller = %+v, want only the untenanted row", un)
	}
}

func TestWatchPendingAmendment_Window(t *testing.T) {
	for _, tc := range []struct {
		age           time.Duration
		wantAge, left int64
	}{
		{age: 100 * time.Second, wantAge: 100, left: 800},
		{age: 900 * time.Second, wantAge: 900, left: 0},
		{age: 2000 * time.Second, wantAge: 2000, left: 0},
		{age: -5 * time.Second, wantAge: 0, left: 900},
	} {
		a := scopeAmendmentResponse{ID: uuid.New(), Status: "pending", RequestedAt: wsNow.Add(-tc.age)}
		got := watchPendingAmendment(a, wsNow)
		if got.AgeSeconds != tc.wantAge || got.PollWindowSecondsRemaining != tc.left || got.ID != a.ID {
			t.Errorf("age %s: got age %d left %d, want %d / %d", tc.age, got.AgeSeconds, got.PollWindowSecondsRemaining, tc.wantAge, tc.left)
		}
	}
	b, _ := json.Marshal(watchPendingAmendment(scopeAmendmentResponse{RequestedAt: wsNow}, wsNow))
	if !strings.Contains(string(b), `"poll_window_seconds_remaining":900`) || !strings.Contains(string(b), `"age_seconds":0`) {
		t.Fatalf("body = %s", b)
	}
}

func TestWatchItemPlanGate(t *testing.T) {
	runID := uuid.New()
	planAt := &run.Stage{ID: uuid.New(), Sequence: 1, Type: run.StageTypePlan, State: run.StageStateAwaitingApproval, UpdatedAt: wsNow.Add(-time.Hour)}
	impl := &run.Stage{ID: uuid.New(), Sequence: 2, Type: run.StageTypeImplement, State: run.StageStatePending}
	hold := &runDispatchHoldPayload{HeldRunID: runID.String(), Reason: "r"}

	gate, u := watchItemPlanGate(runID, []*run.Stage{planAt, impl}, nil, nil)
	if u != nil || gate == nil || gate.RunID != runID.String() || gate.StageID != planAt.ID.String() || !gate.Since.Equal(planAt.UpdatedAt) {
		t.Fatalf("no hold: gate %+v unavailable %+v, want the plan stage", gate, u)
	}
	if gate, u = watchItemPlanGate(runID, []*run.Stage{planAt, impl}, hold, nil); gate != nil || u != nil {
		t.Fatalf("with a hold: gate %+v unavailable %+v, want none", gate, u)
	}
	gate, u = watchItemPlanGate(runID, []*run.Stage{planAt, impl}, nil, errors.New("boom"))
	if gate != nil || u == nil || u.Source != watchSourceDispatchHold || u.Reason != watchReasonReadFailed || u.RunID != runID.String() {
		t.Fatalf("hold read failed: gate %+v unavailable %+v, want dispatch_hold read_failed", gate, u)
	}
	implAt := &run.Stage{ID: uuid.New(), Sequence: 2, Type: run.StageTypeImplement, State: run.StageStateAwaitingApproval}
	planDone := &run.Stage{ID: uuid.New(), Sequence: 1, Type: run.StageTypePlan, State: run.StageStateSucceeded}
	if gate, u = watchItemPlanGate(runID, []*run.Stage{planDone, implAt}, nil, nil); gate != nil || u != nil {
		t.Fatalf("implement awaiting_approval: gate %+v unavailable %+v, want none", gate, u)
	}
}

func TestWatchRowVisible(t *testing.T) {
	for _, tc := range []struct {
		caller, row string
		want        bool
	}{
		{"", "", true},
		{"", "A", false},
		{"A", "", true},
		{"A", "A", true},
		{"A", "B", false},
	} {
		if got := watchRowVisible(tc.caller, tc.row); got != tc.want {
			t.Errorf("watchRowVisible(%q, %q) = %v, want %v", tc.caller, tc.row, got, tc.want)
		}
	}
}

func TestWatchNotImplementedSources(t *testing.T) {
	got := watchNotImplementedSources()
	// dispatch_hold_until_merged is projected since #4762, so only the pair
	// remains not_implemented.
	want := []string{watchSourceRepositoryAllStop, watchSourceMergeQueueWaitStatistics}
	if len(got) != len(want) {
		t.Fatalf("sources = %+v", got)
	}
	for i, w := range want {
		if got[i].Source != w || got[i].Reason != watchReasonNotImplemented {
			t.Fatalf("sources[%d] = %+v, want %s not_implemented", i, got[i], w)
		}
	}
}

// TestWatchUntilMergedUnavailable (W3, pure): a projected hold with an
// unknown until_merged target names dispatch_hold_until_merged read_failed
// for the run; pending, merged and unsatisfiable targets, a plain hold and no
// hold name nothing.
func TestWatchUntilMergedUnavailable(t *testing.T) {
	runID := uuid.New()
	hold := func(states ...string) *runDispatchHoldPayload {
		h := &runDispatchHoldPayload{HeldRunID: runID.String()}
		for _, st := range states {
			h.UntilMerged = append(h.UntilMerged, untilMergedTargetState{RunID: uuid.NewString(), State: st})
		}
		return h
	}
	u := watchUntilMergedUnavailable(runID, hold(untilMergedStateMerged, untilMergedStateUnknown))
	if u == nil || u.Source != watchSourceDispatchHoldUntilMerged || u.Reason != watchReasonReadFailed || u.RunID != runID.String() {
		t.Fatalf("unknown target = %+v; want dispatch_hold_until_merged read_failed naming %s", u, runID)
	}
	for name, h := range map[string]*runDispatchHoldPayload{
		"no hold":    nil,
		"plain hold": hold(),
		"known":      hold(untilMergedStatePending, untilMergedStateMerged, untilMergedStateUnsatisfiable),
	} {
		if u := watchUntilMergedUnavailable(runID, h); u != nil {
			t.Errorf("%s: = %+v, want nil", name, u)
		}
	}
}
