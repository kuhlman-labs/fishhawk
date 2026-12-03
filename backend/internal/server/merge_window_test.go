package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// --- fixture helpers (ADR-156, #5753 slice 2) ---

// windowBase reads r's queue entry base.
func (f *mcqFixture) windowBase(r *mcqRun) mergequeue.Base {
	f.t.Helper()
	var ref string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT base_ref FROM merge_candidate_queue_entries WHERE run_id = $1 ORDER BY enqueued_at DESC LIMIT 1`, r.id).Scan(&ref); err != nil {
		f.t.Fatalf("read entry base: %v", err)
	}
	return mergequeue.Base{Repo: "x/y", BaseRef: ref}
}

// openWindow opens a waiting window for a run-less PR on base.
func (f *mcqFixture) openWindow(base mergequeue.Base, pr int64) mergequeue.MergeWindow {
	f.t.Helper()
	w, err := f.store.OpenMergeWindow(context.Background(), mergequeue.OpenWindowRequest{
		Base: base, PRNumber: pr, PRURL: "https://github.com/x/y/pull/" + itoa64(pr),
		Installation: forge.FromGitHubInstallationID(99), OpenedBy: "github:ops",
		WaitBound: DefaultMergeWindowWaitBound, OpenBound: DefaultMergeWindowOpenBound,
		PRNumberOf: func(u string) int { return parsePRNumberFromURL(&u) },
		Record:     f.srv.mergeWindowOpenedRecord(audit.ActorUser, "github:ops", nil),
	})
	if err != nil {
		f.t.Fatalf("open window: %v", err)
	}
	return w
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// globalRows counts run-less rows of category.
func (f *mcqFixture) globalRows(category string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_entries WHERE category = $1 AND run_id IS NULL`, category).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", category, err)
	}
	return n
}

// requireReturnedToPlace asserts the W1 return to place: the newest verdict
// is not_executed with the window id, A is held ahead of B at its original
// enqueued_at.
func (f *mcqFixture) requireReturnedToPlace(a, b *mcqRun, win mergequeue.MergeWindow, before mergequeue.Entry) {
	f.t.Helper()
	vs := f.verdicts(a)
	if len(vs) == 0 {
		f.t.Fatal("A has no merge_candidate_verified row; the pass was not settled")
	}
	v := vs[len(vs)-1]
	if v.Result != mergeCandidateResultNotExecuted || v.MergeWindowID == nil || *v.MergeWindowID != win.ID ||
		!strings.HasPrefix(v.Reason, mergeWindowReasonBarrier) {
		f.t.Fatalf("A verdict = %+v, want not_executed merge_window_barrier with merge_window_id %s", v, win.ID)
	}
	ea := f.requireState(a, mergequeue.StateHeld, "")
	if ea.Phase != "" || !ea.EnqueuedAt.Equal(before.EnqueuedAt) {
		f.t.Fatalf("A entry = phase %q enqueued %v, want held with phase cleared at its original %v", ea.Phase, ea.EnqueuedAt, before.EnqueuedAt)
	}
	eb := f.requireState(b, mergequeue.StateHeld, "")
	if !ea.EnqueuedAt.Before(eb.EnqueuedAt) {
		f.t.Fatalf("A (%v) is not ahead of B (%v)", ea.EnqueuedAt, eb.EnqueuedAt)
	}
}

func hostDispatchDetails(t *testing.T, body []byte) (string, map[string]any) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, body)
	}
	if env.Error.Code != "" {
		return env.Error.Code, env.Error.Details
	}
	return env.Code, env.Details
}

// --- C3 / X8b: the wiring check ---

// TestNew_MergeWindowWiring: the production shape (a decision-index-wrapped
// postgres audit repository on the queue store's pool) wires the capability;
// a non-postgres audit repository and a postgres one on a second pool are a
// BOOT REFUSAL (approval condition C3): Start() returns the error naming the
// mismatch and the remedy, the capability is nil and every window guard
// fails closed. A fake queue store is unaffected.
func TestNew_MergeWindowWiring(t *testing.T) {
	pool := pgtest.NewPool(t)
	store := mergequeue.NewPostgresStore(pool)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// (1) production shape.
	indexed, err := decisionindex.NewIndexingRepository(audit.NewPostgresRepository(pool), decisionindex.NewStore(pool),
		decisionindex.NewPoolResolver(pool), quiet)
	if err != nil {
		t.Fatalf("indexing repository: %v", err)
	}
	s1 := New(Config{Addr: "127.0.0.1:0", AuditRepo: indexed, MergeQueue: store, Logger: quiet})
	if s1.mergeWindows == nil || s1.MergeWindowWiringError() != nil {
		t.Fatalf("case 1: capability %v, wiring error %v; want wired with no error", s1.mergeWindows, s1.MergeWindowWiringError())
	}

	// (2) a non-postgres audit repository: boot refusal.
	s2 := New(Config{Addr: "127.0.0.1:0", AuditRepo: &calibrationAuditFake{}, MergeQueue: store, Logger: quiet})
	requireWiringRefusal(t, "case 2", s2, "non-postgres audit repository")

	// (3) a postgres audit repository on a SECOND pool: boot refusal.
	second, err := pgxpool.NewWithConfig(context.Background(), pool.Config())
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	t.Cleanup(second.Close)
	s3 := New(Config{Addr: "127.0.0.1:0", AuditRepo: audit.NewPostgresRepository(second), MergeQueue: store, Logger: quiet})
	requireWiringRefusal(t, "case 3", s3, "different connection pool")

	// A queue store without the window capability is unaffected.
	s4 := New(Config{Addr: "127.0.0.1:0", AuditRepo: &calibrationAuditFake{}, MergeQueue: &headOfLineAdmitQueue{Store: store}, Logger: quiet})
	if s4.mergeWindows != nil || s4.MergeWindowWiringError() != nil {
		t.Fatalf("fake store: capability %v, wiring error %v; want neither", s4.mergeWindows, s4.MergeWindowWiringError())
	}
}

func requireWiringRefusal(t *testing.T, name string, s *Server, mismatch string) {
	t.Helper()
	if s.mergeWindows != nil {
		t.Fatalf("%s: capability wired, want nil", name)
	}
	// Start must refuse BEFORE listening; a Start that serves is a boot that
	// did not refuse.
	errCh := make(chan error, 1)
	go func() { errCh <- s.Start() }()
	var err error
	select {
	case err = <-errCh:
	case <-time.After(3 * time.Second):
		_ = s.Shutdown(context.Background())
		t.Fatalf("%s: Start() did not refuse within 3s; the server is serving under an invalid window wiring", name)
	}
	if err == nil || !strings.Contains(err.Error(), mismatch) || !strings.Contains(err.Error(), "SAME pgxpool") {
		t.Fatalf("%s: Start() = %v, want the boot refusal naming %q and the remedy", name, err, mismatch)
	}
	// Every window guard fails closed meanwhile.
	if _, gerr := s.mergeWindowStandsFor(context.Background(), mergequeue.Base{Repo: "x/y", BaseRef: "main"}); gerr == nil {
		t.Fatalf("%s: mergeWindowStandsFor answered no error under the wiring refusal", name)
	}
	if gerr := s.appendMergeCandidateTriggerGated(context.Background(), [16]byte{1}, [16]byte{2}, mergeCandidateVerifyTrigger{},
		mergeCandidateSystemActor(), mergeCandidateVerifyParams{Cause: mergeCandidateCauseBaseAdvance}); gerr == nil {
		t.Fatalf("%s: the gated trigger append answered no error under the wiring refusal (a degraded legacy append)", name)
	}
}

// --- W2 / X3: the pass-start barrier ---

// TestMergeWindowPassStart_HoldsTheLineRefusalKeepsPhase: A holds the line
// unverified (a not_executed verdict); a window opens; a new pass start for A
// answers a TRANSIENT merge_window_barrier refusal, appends no trigger and
// leaves the phase unverified (nothing committed). B stays held.
func TestMergeWindowPassStart_HoldsTheLineRefusalKeepsPhase(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	f.verdict(a, mergeCandidateResultNotExecuted)
	if e := f.requireState(a, mergequeue.StateLive, ""); e.Phase != mergequeue.PhaseUnverified {
		t.Fatalf("A phase = %q, want unverified", e.Phase)
	}
	// The verdict leaves the re-opened stage pending (the runner's restore is
	// not modelled); park it at its gate so only the window can refuse.
	f.setStage(a.impl.ID, run.StageStateSucceeded)
	base := f.windowBase(a)
	f.openWindow(base, 500)
	before := len(f.triggers(a))

	start, refusal := f.srv.startMergeCandidateVerifyPass(context.Background(), a.id, mergeCandidateVerifyParams{
		Branch: a.branch, BaseRef: base.BaseRef, HeadSHA: "a1", Cause: mergeCandidateCauseBaseAdvance,
	}, mergeCandidateSystemActor())
	if start != nil || refusal == nil || !refusal.Transient || !strings.HasPrefix(refusal.Reason, mergeWindowReasonBarrier) {
		t.Fatalf("start = %+v refusal = %+v, want a Transient merge_window_barrier refusal", start, refusal)
	}
	if n := len(f.triggers(a)); n != before {
		t.Fatalf("A triggers = %d, want %d (no trigger under the window)", n, before)
	}
	if e := f.requireState(a, mergequeue.StateLive, ""); e.Phase != mergequeue.PhaseUnverified {
		t.Fatalf("A phase = %q, want unverified (nothing committed)", e.Phase)
	}
	f.requireState(b, mergequeue.StateHeld, "")
}

// mwAdmitHeld frees A's line and admits B through the STORE before any window
// opens (AdmitNext itself bars admission under a standing window), answering
// B's held entry before admission and its admitted entry. A window opened
// after this is the "window commits between AdmitNext and begin" interleaving,
// so only the pass-start barrier can refuse B's pass.
func mwAdmitHeld(f *mcqFixture, a, b *mcqRun) (held, admitted mergequeue.Entry) {
	f.t.Helper()
	held = f.requireState(b, mergequeue.StateHeld, "")
	f.freeLine(a)
	runRow, err := f.repo.GetRun(context.Background(), b.id)
	if err != nil {
		f.t.Fatalf("get run: %v", err)
	}
	adm, err := f.store.AdmitNext(context.Background(), mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: mcqBase})
	if err != nil || !adm.Admitted || adm.Entry == nil || adm.Entry.RunID != b.id {
		f.t.Fatalf("admit B: %+v %v", adm, err)
	}
	return held, *adm.Entry
}

// mwStageRow appends a system row of category on r's implement stage BY
// CONSTRUCTION and answers its sequence.
func mwStageRow(f *mcqFixture, r *mcqRun, category string, payload any) int64 {
	f.t.Helper()
	raw, _ := json.Marshal(payload)
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	stage := r.impl.ID
	e, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: r.id, StageID: &stage, Timestamp: time.Now().UTC(), Category: category,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	})
	if err != nil {
		f.t.Fatalf("append %s: %v", category, err)
	}
	return e.Sequence
}

// mwRequireBarrierRefusal asserts a TRANSIENT merge_window_barrier refusal
// and no start.
func mwRequireBarrierRefusal(t *testing.T, start *mergeCandidateVerifyStart, refusal *mergeCandidateVerifyRefusal) {
	t.Helper()
	if start != nil || refusal == nil || !refusal.Transient || !strings.HasPrefix(refusal.Reason, mergeWindowReasonBarrier) {
		t.Fatalf("start = %+v refusal = %+v, want a Transient merge_window_barrier refusal", start, refusal)
	}
}

// TestMergeWindowPassStart_Refused (#5753 fix-up H2): every gated pass-start
// site under a window that commits after AdmitNext.
//   - (a) base_advance through QUEUE ADMISSION: the Transient barrier
//     refusal un-admits B to held at its original place (not ejected
//     pass_not_startable), no trigger, the stage untouched.
//   - (b) a candidate_id (train) start is refused through StartCandidatePass:
//     no trigger, the candidate's pass_started_at stays NULL, the stage is
//     not re-opened.
//   - (c) a fan_in start is NOT gated: it triggers under the standing window.
//   - (d) beginSupersededFixupPass (X3) through queue admission: with a window
//     standing it refuses Transient and B returns to held at its place; with
//     none, the conversion trigger lands (supersedes the D6 fix-up) and B
//     verifies.
//   - (e) begin's PENDING REPLACEMENT site refuses Transient under the window
//     and the live pass still targets the old head.
//
// Counterfactuals: make mergeWindowBarrierRefusal non-Transient and (a) and
// (d) eject B pass_not_startable: RED; remove the fan_in bypass in
// appendMergeCandidateTriggerGated and (c) is refused: RED; remove the
// barrier check at the pending-replacement site and (e) answers the
// non-transient replacement-failed refusal: RED; drop StartCandidatePass's
// window check and (b) appends the train trigger: RED.
func TestMergeWindowPassStart_Refused(t *testing.T) {
	ctx := context.Background()

	t.Run("a base_advance through queue admission returns to held", func(t *testing.T) {
		f := newMCQFixture(t)
		a, b := f.wave()
		held, adm := mwAdmitHeld(f, a, b)
		f.openWindow(f.windowBase(b), 520)
		triggers := len(f.triggers(b))

		res := f.srv.admitMergeCandidateEntry(ctx, adm)
		eb := f.requireState(b, mergequeue.StateHeld, "") // not ejected pass_not_startable
		if res.outcome != admitReturnedToHeld || res.refusal == nil || !strings.Contains(res.refusal.Reason, mergeWindowReasonBarrier) {
			t.Fatalf("admission = %+v, want returned to held on the merge_window_barrier refusal", res)
		}
		if eb.Phase != "" || !eb.EnqueuedAt.Equal(held.EnqueuedAt) {
			t.Fatalf("B = held/%q enqueued %v, want held with no phase at its original %v", eb.Phase, eb.EnqueuedAt, held.EnqueuedAt)
		}
		if n := len(f.triggers(b)); n != triggers {
			t.Fatalf("B triggers = %d, want %d (no trigger under the window)", n, triggers)
		}
		if st := f.stageState(b.impl.ID); st != run.StageStateSucceeded {
			t.Fatalf("B implement = %s, want succeeded (not re-opened)", st)
		}
	})

	t.Run("b candidate_id trigger refused through StartCandidatePass", func(t *testing.T) {
		f := newMCQFixture(t)
		_, b := f.wave()
		eb := f.requireState(b, mergequeue.StateHeld, "")
		cand := f.mqtCandidate(f.mqtTrainRow(2), eb.ID, 1, string(mergequeue.CandidateVerifying))
		f.openWindow(f.windowBase(b), 521)
		triggers := len(f.triggers(b))

		start, refusal := f.srv.beginMergeCandidateVerifyPass(ctx, b.id, mergeCandidateVerifyParams{
			Branch: b.branch, BaseRef: mcqBase, HeadSHA: eb.AnchoredHeadSHA, Cause: mergeCandidateCauseTrainCandidate,
			CandidateID: cand.String(), DiffBaseSHA: strings.Repeat("d", 40),
		}, mergeCandidateSystemActor())
		mwRequireBarrierRefusal(t, start, refusal)
		if n := len(f.triggers(b)); n != triggers {
			t.Fatalf("B triggers = %d, want %d (nothing written)", n, triggers)
		}
		var unstarted bool
		if err := f.pool.QueryRow(ctx, `SELECT pass_started_at IS NULL FROM merge_queue_candidates WHERE id = $1`, cand).Scan(&unstarted); err != nil || !unstarted {
			t.Fatalf("candidate pass_started_at unset = %v (%v), want NULL (nothing written)", unstarted, err)
		}
		if st := f.stageState(b.impl.ID); st != run.StageStateSucceeded {
			t.Fatalf("B implement = %s, want succeeded (not re-opened)", st)
		}
	})

	t.Run("c fan_in start is not gated", func(t *testing.T) {
		f := newMCQFixture(t)
		_, b := f.wave()
		eb := f.requireState(b, mergequeue.StateHeld, "")
		win := f.openWindow(f.windowBase(b), 522)
		triggers := len(f.triggers(b))

		start, refusal := f.srv.beginMergeCandidateVerifyPass(ctx, b.id, mergeCandidateVerifyParams{
			Branch: b.branch, BaseRef: mcqBase, HeadSHA: eb.AnchoredHeadSHA, Cause: mergeCandidateCauseFanIn,
		}, mergeCandidateSystemActor())
		if refusal != nil || start == nil || start.State != mergeCandidateStateInFlight || !start.Triggered {
			t.Fatalf("start = %+v refusal = %+v, want a fan_in pass triggered under the window", start, refusal)
		}
		ts := f.triggers(b)
		if len(ts) != triggers+1 || ts[len(ts)-1].Cause != mergeCandidateCauseFanIn {
			t.Fatalf("B triggers = %+v, want one new fan_in trigger", ts)
		}
		if got, err := f.store.MergeWindowForBase(ctx, win.Base()); err != nil || got == nil || got.ID != win.ID {
			t.Fatalf("window = %+v, %v; want %s still standing", got, err, win.ID)
		}
	})

	t.Run("d superseded fix-up conversion", func(t *testing.T) {
		for _, withWindow := range []bool{true, false} {
			name := "no window proceeds"
			if withWindow {
				name = "window refuses transient and returns to place"
			}
			t.Run(name, func(t *testing.T) {
				f := newMCQFixture(t)
				a, b := f.wave()
				// B's implement stage is re-opened behind a queued ADR-090 D6
				// fix-up that the operator's rerun superseded (the marker names
				// it), so begin reaches beginSupersededFixupPass.
				tSeq := mwStageRow(f, b, CategoryStageFixupTriggered, map[string]any{
					"delegated": mergeCandidateDelegatedRule, "prior_state": string(run.StageStateSucceeded),
					"reparked_review_stage_id": b.review.ID.String(), "concern_ids": []string{}})
				mwStageRow(f, b, CategoryStageFixupSuperseded, stageFixupSupersededPayload{
					TriggerSequence: tSeq, SupersededBy: fixupSupersededByVerifyRerun, Reason: "operator_rerun: x"})
				f.setStage(b.impl.ID, run.StageStatePending)
				held, adm := mwAdmitHeld(f, a, b)
				if withWindow {
					f.openWindow(f.windowBase(b), 523)
				}
				triggers := len(f.triggers(b))

				res := f.srv.admitMergeCandidateEntry(ctx, adm)
				ts := f.triggers(b)
				if withWindow {
					eb := f.requireState(b, mergequeue.StateHeld, "") // not ejected pass_not_startable
					if res.outcome != admitReturnedToHeld || res.refusal == nil || !strings.Contains(res.refusal.Reason, mergeWindowReasonBarrier) {
						t.Fatalf("admission = %+v, want returned to held on the merge_window_barrier refusal", res)
					}
					if eb.Phase != "" || !eb.EnqueuedAt.Equal(held.EnqueuedAt) {
						t.Fatalf("B = held/%q enqueued %v, want held at its original %v", eb.Phase, eb.EnqueuedAt, held.EnqueuedAt)
					}
					if len(ts) != triggers {
						t.Fatalf("B triggers = %d, want %d (no conversion under the window)", len(ts), triggers)
					}
					if st := f.stageState(b.impl.ID); st != run.StageStatePending {
						t.Fatalf("B implement = %s, want still pending behind its fix-up", st)
					}
					return
				}
				if res.refusal != nil || res.start == nil || !res.start.Triggered || res.start.SupersededFixupSequence != tSeq {
					t.Fatalf("admission = %+v, want the conversion of fix-up %d", res, tSeq)
				}
				if len(ts) != triggers+1 || ts[len(ts)-1].SupersedesFixupTriggerSequence != tSeq {
					t.Fatalf("B triggers = %+v, want one conversion trigger superseding %d", ts, tSeq)
				}
				if eb := f.requireState(b, mergequeue.StateLive, ""); eb.Phase != mergequeue.PhaseVerifying {
					t.Fatalf("B = live/%s, want live/verifying", eb.Phase)
				}
			})
		}
	})

	t.Run("e pending replacement refused", func(t *testing.T) {
		f := newMCQFixture(t)
		a, _ := f.wave()
		before := f.requireState(a, mergequeue.StateLive, "")
		if st := f.stageState(a.impl.ID); st != run.StageStatePending && st != run.StageStateAwaitingHostDispatch {
			t.Fatalf("A implement = %s, want re-opened and undispatched (the replacement arm's state)", st)
		}
		f.openWindow(f.windowBase(a), 524)
		ts := f.triggers(a)

		start, refusal := f.srv.beginMergeCandidateVerifyPass(ctx, a.id, mergeCandidateVerifyParams{
			Branch: a.branch, BaseRef: mcqBase, HeadSHA: "a2", Cause: mergeCandidateCauseBaseAdvance,
		}, mergeCandidateSystemActor())
		mwRequireBarrierRefusal(t, start, refusal)
		after := f.triggers(a)
		if len(after) != len(ts) || after[len(after)-1].ExpectedHeadSHA != ts[len(ts)-1].ExpectedHeadSHA {
			t.Fatalf("A triggers = %+v, want unchanged (the live pass still targets %s)", after, ts[len(ts)-1].ExpectedHeadSHA)
		}
		if e := f.requireState(a, mergequeue.StateLive, ""); e.Phase != before.Phase {
			t.Fatalf("A phase = %q, want %q (nothing committed)", e.Phase, before.Phase)
		}
	})
}

// --- X1 / W1 / C1: the slot-grant checks ---

// TestMergeWindowSlotGrant_ReturnsEntryToPlace (the pre-check): A verifies
// (trigger + phase committed together, implement re-opened pending), B is
// held; a window opens. Host dispatch for A's stage answers 409
// merge_window_barrier WITHOUT granted_then_undone (no slot was granted),
// the stage is not dispatched, the trigger is settled not_executed with the
// window id, and A is held at its original place ahead of B (W1).
func TestMergeWindowSlotGrant_ReturnsEntryToPlace(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	win := f.openWindow(f.windowBase(a), 502)

	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("host dispatch = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	code, details := hostDispatchDetails(t, w.Body.Bytes())
	if code != "dispatch_not_admissible" || details["reason"] != mergeWindowReasonBarrier || details["window_id"] != win.ID.String() {
		t.Fatalf("refusal = %s %+v, want dispatch_not_admissible merge_window_barrier naming %s", code, details, win.ID)
	}
	if _, granted := details["granted_then_undone"]; granted {
		t.Fatalf("refusal = %+v: granted_then_undone set, so the pre-check did not fire before the grant", details)
	}
	if st := f.stageState(a.impl.ID); st == run.StageStateDispatched || st == run.StageStateRunning {
		t.Fatalf("A implement = %s, want not dispatched", st)
	}
	f.requireReturnedToPlace(a, b, win, before)
}

// TestMergeWindowSlotGrant_PostCASRecheckUndoesGrant (X1, the interleaving):
// the window commits from inside the seam AFTER the pre-check answered false
// and BEFORE the CAS, so only the post-CAS re-check can observe it: 409 with
// granted_then_undone, the stage restored (not dispatched), the trigger
// settled with the window id and A held at its place.
func TestMergeWindowSlotGrant_PostCASRecheckUndoesGrant(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	base := f.windowBase(a)
	var win mergequeue.MergeWindow
	hostDispatchAfterWindowPrecheck = func(context.Context) { win = f.openWindow(base, 503) }
	t.Cleanup(func() { hostDispatchAfterWindowPrecheck = nil })

	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("host dispatch = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	code, details := hostDispatchDetails(t, w.Body.Bytes())
	if code != "dispatch_not_admissible" || details["reason"] != mergeWindowReasonBarrier || details["granted_then_undone"] != true {
		t.Fatalf("refusal = %s %+v, want merge_window_barrier with granted_then_undone", code, details)
	}
	if st := f.stageState(a.impl.ID); st == run.StageStateDispatched || st == run.StageStateRunning {
		t.Fatalf("A implement = %s, want restored, not dispatched", st)
	}
	f.requireReturnedToPlace(a, b, win, before)
}

// TestMergeWindowSlotGrant_AfterGrantWindowWaitsForPass: the other half of
// the linearization claim: a window opened only AFTER the dispatch answered
// 200 finds a running pass, and take-effect reports blocker (a).
func TestMergeWindowSlotGrant_AfterGrantWindowWaitsForPass(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("host dispatch = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	win := f.openWindow(f.windowBase(a), 504)
	res, err := f.srv.mergeWindowTryTakeEffect(context.Background(), win.ID)
	if err != nil || res.TookEffect || !res.Blockers.RunningPass {
		t.Fatalf("take effect = %+v, %v; want blocked by running_pass", res, err)
	}
}

// TestMergeWindowSlotGrant_DispatchedArmRefuses (approval condition C1): the
// persisted post-CAS, pre-re-check state (the stage dispatched with a live
// trigger) plus a standing window. A retry of host dispatch takes the
// idempotent arm, which must refuse with the same undo instead of answering
// 200 and letting the caller spawn.
func TestMergeWindowSlotGrant_DispatchedArmRefuses(t *testing.T) {
	f := newMCQFixture(t)
	a, b := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	f.setStage(a.impl.ID, run.StageStateDispatched)
	win := f.openWindow(f.windowBase(a), 505)

	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("host dispatch = %d, want 409 (no spawn under the window):\n%s", w.Code, w.Body.String())
	}
	code, details := hostDispatchDetails(t, w.Body.Bytes())
	if code != "dispatch_not_admissible" || details["reason"] != mergeWindowReasonBarrier || details["granted_then_undone"] != true {
		t.Fatalf("refusal = %s %+v, want merge_window_barrier with granted_then_undone", code, details)
	}
	if st := f.stageState(a.impl.ID); st == run.StageStateDispatched {
		t.Fatalf("A implement = %s, want restored", st)
	}
	f.requireReturnedToPlace(a, b, win, before)
}

// TestMergeWindowSlotGrant_IncompleteRefusalRefuses (#5753 fix-up F1): the
// exact post-verdict, pre-FailStage state a window refusal's settle leaves
// when FailStage errors or the process stops: the not_executed verdict with
// merge_window_id consumed the trigger (no live trigger), the stage is still
// in its pass state, nothing was restored and the W1 return never ran (A is
// still verifying). Host dispatch must refuse 409 merge_window_barrier with no
// spawn, complete the undo (implement back to succeeded, review back to
// awaiting_approval) and return A to held at its place, whether or not the
// window still stands. Cases: dispatched (the dispatched arm) with the window
// standing and with it already closed, and pending (the pre-check).
// Counterfactual: make incompleteMergeWindowRefusal answer nil and the
// dispatched cases answer 200 transitioned=false, the pending case 200
// transitioned=true: RED.
func TestMergeWindowSlotGrant_IncompleteRefusalRefuses(t *testing.T) {
	cases := []struct {
		name    string
		stage   run.StageState
		closed  bool
		granted bool
	}{
		{"dispatched, window stands", run.StageStateDispatched, false, true},
		{"dispatched, window closed", run.StageStateDispatched, true, true},
		{"pending, window stands", run.StageStatePending, false, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newMCQFixture(t)
			a, b := f.wave()
			before := f.requireState(a, mergequeue.StateLive, "")
			f.setStage(a.impl.ID, tc.stage)
			base := f.windowBase(a)
			win := f.openWindow(base, int64(510+i))
			mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
			if tc.closed {
				if _, released, err := f.store.ReleaseMergeWindow(ctx, win.ID, base, "github:ops",
					f.srv.mergeWindowReleasedRecord(audit.ActorUser, "github:ops", nil)); err != nil || !released {
					t.Fatalf("release = %v, %v; want released", released, err)
				}
			}
			if live, err := f.srv.liveMergeCandidateTrigger(ctx, a.id, a.impl.ID); err != nil || live != nil {
				t.Fatalf("live trigger = %+v, %v; want none (the verdict consumed it)", live, err)
			}
			if st := f.stageState(a.impl.ID); st != tc.stage {
				t.Fatalf("A implement = %s, want %s (the seeded pass state)", st, tc.stage)
			}

			w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
			if w.Code != http.StatusConflict {
				t.Fatalf("host dispatch = %d, want 409 (no spawn after an unfinished window refusal):\n%s", w.Code, w.Body.String())
			}
			code, details := hostDispatchDetails(t, w.Body.Bytes())
			if code != "dispatch_not_admissible" || details["reason"] != mergeWindowReasonBarrier ||
				details["window_id"] != win.ID.String() || details["incomplete_refusal"] != true || details["settled"] != true {
				t.Fatalf("refusal = %s %+v, want dispatch_not_admissible merge_window_barrier, incomplete_refusal, settled, naming %s", code, details, win.ID)
			}
			if _, granted := details["granted_then_undone"]; granted != tc.granted {
				t.Fatalf("refusal = %+v: granted_then_undone present %v, want %v", details, granted, tc.granted)
			}
			if st := f.stageState(a.impl.ID); st != run.StageStateSucceeded {
				t.Fatalf("A implement = %s, want restored to succeeded", st)
			}
			if st := f.stageState(a.review.ID); st != run.StageStateAwaitingApproval {
				t.Fatalf("A review = %s, want re-parked awaiting_approval", st)
			}
			f.requireReturnedToPlace(a, b, win, before)
			if n := len(f.verdicts(a)); n != 1 {
				t.Fatalf("A verdicts = %d, want 1 (the completion appends no second verdict)", n)
			}
		})
	}
}

// mwReturnFaultStarter fails the W1 entry return to place (fix-up G5).
type mwReturnFaultStarter struct {
	mergequeue.MergeWindowPassStarter
}

func (mwReturnFaultStarter) ReturnEntryToPrePass(context.Context, uuid.UUID, int64) (mergequeue.Entry, error) {
	return mergequeue.Entry{}, errors.New("injected return-to-place failure")
}

// TestMergeWindowSlotGrant_IncompleteRefusalReturnFailsNotSettled (fix-up G5,
// e1e27e54): host dispatch completes an unfinished window refusal, the stage
// restore lands, but the W1 return to place fails. The refusal still holds
// (409 dispatch_not_admissible, no spawn) and the body reports settled:false,
// because the entry was not returned to its place (it stays verifying for the
// restart resume and the next pump). Counterfactual: derive settled from the
// step alone and the body reports settled:true: RED.
func TestMergeWindowSlotGrant_IncompleteRefusalReturnFailsNotSettled(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	f.setStage(a.impl.ID, run.StageStateDispatched)
	win := f.openWindow(f.windowBase(a), 516)
	mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
	saved := f.srv.mergeWindows.starter
	f.srv.mergeWindows.starter = mwReturnFaultStarter{saved}
	t.Cleanup(func() { f.srv.mergeWindows.starter = saved })

	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusConflict {
		t.Fatalf("host dispatch = %d, want 409 (no spawn while the undo is unfinished):\n%s", w.Code, w.Body.String())
	}
	code, details := hostDispatchDetails(t, w.Body.Bytes())
	if code != "dispatch_not_admissible" || details["reason"] != mergeWindowReasonBarrier || details["incomplete_refusal"] != true {
		t.Fatalf("refusal = %s %+v, want dispatch_not_admissible merge_window_barrier incomplete_refusal", code, details)
	}
	if details["settled"] != false {
		t.Fatalf("refusal settled = %v, want false (the return to place failed)", details["settled"])
	}
	if st := f.stageState(a.impl.ID); st != run.StageStateSucceeded {
		t.Fatalf("A implement = %s, want restored to succeeded (the restore landed)", st)
	}
	if e := f.requireState(a, mergequeue.StateLive, ""); e.Phase != mergequeue.PhaseVerifying {
		t.Fatalf("A = live/%s, want live/verifying (the return to place did not land)", e.Phase)
	}
}

// TestMergeWindowSlotGrant_LaterReopenNotRefused: a window refusal's verdict
// is the newest merge_candidate_verified row, but a LATER re-open owns the
// stage (a stage_fixup_triggered row sequenced after the verdict re-opened
// it pending). That pending stage is a fix-up pass, not the refused one, so
// host dispatch admits it (200) and restores nothing. Counterfactual: drop
// the later-re-open check in newestMergeWindowRefusal and the fix-up is
// refused 409 merge_window_barrier: RED.
func TestMergeWindowSlotGrant_LaterReopenNotRefused(t *testing.T) {
	f := newMCQFixture(t)
	a, _ := f.wave()
	before := f.requireState(a, mergequeue.StateLive, "")
	win := f.openWindow(f.windowBase(a), 520)
	mwpWindowVerdict(f, a, before.AnchoredHeadSHA, win)
	kind, subj, stage := audit.ActorUser, "github:ops", a.impl.ID
	if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: a.id, StageID: &stage,
		Timestamp: time.Now().UTC(), Category: CategoryStageFixupTriggered, ActorKind: &kind, ActorSubject: &subj,
		Payload: []byte(`{"reason":"operator fix-up"}`)}); err != nil {
		t.Fatalf("seed the later fix-up re-open: %v", err)
	}
	f.setStage(a.impl.ID, run.StageStatePending)

	w := postHostDispatch(t, f.srv, a.id, a.impl.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("host dispatch = %d, want 200 (a later re-open owns the stage):\n%s", w.Code, w.Body.String())
	}
	if st := f.stageState(a.impl.ID); st != run.StageStateDispatched {
		t.Fatalf("A implement = %s, want dispatched", st)
	}
}

// --- X7 / X8a: the lifecycle tick ---

// TestMergeWindowTick_BoundsUnderForgeFailure: the forge fails EVERY read. A
// waiting window past its wait bound records exactly ONE overdue row and
// keeps waiting; an in-effect window past its open bound closes
// open_bound_expired exactly once, over three ticks.
func TestMergeWindowTick_BoundsUnderForgeFailure(t *testing.T) {
	f := newMCQFixture(t)
	reads := 0
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		reads++
		return nil, errors.New("GET /repos/x/y/pulls: 502 bad gateway")
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	// W1's base holds a running pass (A verifying), so it keeps waiting.
	a, _ := f.wave()
	w1 := f.openWindow(f.windowBase(a), 600)
	w2 := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "release"}, 601)
	f.exec(`UPDATE merge_windows SET opened_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, w1.ID)
	f.exec(`UPDATE merge_windows SET opened_at = clock_timestamp() - interval '3 hours', effective_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, w2.ID)

	for i := 0; i < 3; i++ {
		f.srv.tickMergeWindows(context.Background())
	}
	if reads == 0 {
		t.Fatal("the tick never read the forge; the fixture does not exercise the failing read")
	}
	if n := f.globalRows(CategoryMergeWindowWaitOverdue); n != 1 {
		t.Fatalf("overdue rows = %d, want exactly 1", n)
	}
	if n := f.globalRows(CategoryMergeWindowClosed); n != 1 {
		t.Fatalf("closed rows = %d, want exactly 1 (open_bound_expired)", n)
	}
	got, err := f.store.MergeWindowForBase(context.Background(), w1.Base())
	if err != nil || got == nil || got.EffectiveAt != nil {
		t.Fatalf("W1 = %+v, %v; want still standing and waiting", got, err)
	}
	var reason string
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(close_reason,'') FROM merge_windows WHERE id = $1`, w2.ID).Scan(&reason); err != nil || reason != mergequeue.WindowCloseOpenBoundExpired {
		t.Fatalf("W2 close reason = %q, %v; want open_bound_expired", reason, err)
	}
}

// forgeDetailFixtureTokens builds, at RUNTIME, an installation token and a
// fine-grained PAT of realistic length, and a bearer value carrying the
// token, for the sanitiser tests (fix-up G2). No source line holds a literal
// prefixed token or bearer header, while the gh[spour]_ / github_pat_
// prefixes stay real, so sanitizeForgeReadDetail's prefix redaction
// (forgeDetailToken) is what the absence checks exercise.
func forgeDetailFixtureTokens() (tok, tokBody, pat, patBody, bearer string) {
	tokBody, patBody = strings.Repeat("x", 36), strings.Repeat("y", 82)
	tok, pat = "gh"+"s_"+tokBody, "github"+"_pat_"+patBody
	return tok, tokBody, pat, patBody, "Bear" + "er " + tok
}

// TestMergeWindowTick_ForgeErrorSanitised (X8a): a forge error carrying a
// bearer token, a bare installation token, a PAT, a second line and 3000 more
// bytes is stored sanitised: no token body, no newline, at most 512 bytes.
// The next good read clears it. Counterfactual (G2): delete the
// forgeDetailToken ReplaceAllString line in sanitizeForgeReadDetail and the
// bare token bodies are stored: RED.
func TestMergeWindowTick_ForgeErrorSanitised(t *testing.T) {
	f := newMCQFixture(t)
	tok, tokBody, pat, patBody, bearer := forgeDetailFixtureTokens()
	fail := true
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		if fail {
			return nil, errors.New("GET /repos/x/y/pulls/7: 401 Authorization: " + bearer + " token " + pat + " installation " + tok +
				"\nsecond line " + strings.Repeat("z", 3000))
		}
		return &forge.PullRequest{State: "open", HeadSHA: "p1"}, nil
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	w := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "main"}, 7)
	f.srv.tickMergeWindows(context.Background())
	got, err := f.store.MergeWindowForBase(context.Background(), w.Base())
	if err != nil || got == nil {
		t.Fatalf("read window: %+v, %v", got, err)
	}
	for _, leak := range []string{tokBody, patBody, "ghs_", "github_pat_", bearer, "\n"} {
		if strings.Contains(got.LastForgeError, leak) {
			t.Fatalf("last_forge_error %q contains %q", got.LastForgeError, leak)
		}
	}
	if got.LastForgeError == "" || len(got.LastForgeError) > mergequeue.MaxWindowForgeErrorBytes {
		t.Fatalf("last_forge_error = %d bytes %q, want a non-empty detail <= %d bytes", len(got.LastForgeError), got.LastForgeError, mergequeue.MaxWindowForgeErrorBytes)
	}
	fail = false
	f.srv.tickMergeWindows(context.Background())
	if got, _ = f.store.MergeWindowForBase(context.Background(), w.Base()); got == nil || got.LastForgeError != "" {
		t.Fatalf("after a good read the window = %+v, want the error cleared", got)
	}
}

// TestMergeWindowClose_PRClosedUnmerged: the named PR closes without a merge;
// the tick closes the window pr_closed and records it.
func TestMergeWindowClose_PRClosedUnmerged(t *testing.T) {
	f := newMCQFixture(t)
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		return &forge.PullRequest{State: "closed"}, nil
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	w := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "main"}, 8)
	f.srv.tickMergeWindows(context.Background())
	if got, err := f.store.MergeWindowForBase(context.Background(), w.Base()); err != nil || got != nil {
		t.Fatalf("window after close = %+v, %v; want none standing", got, err)
	}
	if n := f.globalRows(CategoryMergeWindowClosed); n != 1 {
		t.Fatalf("closed rows = %d, want 1", n)
	}
}

var defaultMergeWindowReadPR = mergeWindowReadPR

// TestMergeWindowHelpers: the slice-3 helpers are nil-safe for a server whose
// queue store keeps no windows, the window-read fault seam fails the
// in-effect read, the configured bounds resolve (Config, else the built-in
// defaults), and a release records one merge_window_closed row.
func TestMergeWindowHelpers(t *testing.T) {
	plain := New(Config{Addr: "127.0.0.1:0"})
	base := mergequeue.Base{Repo: "x/y", BaseRef: "main"}
	if w, err := plain.mergeWindowInEffectFor(context.Background(), base); w != nil || err != nil {
		t.Fatalf("no-store in-effect read = %+v, %v; want nil, nil", w, err)
	}
	if w, err := plain.mergeWindowStandsFor(context.Background(), base); w != nil || err != nil {
		t.Fatalf("no-store stands read = %+v, %v; want nil, nil", w, err)
	}
	mergeWindowInEffectReadFault = func(context.Context) error { return errors.New("injected window read fault") }
	if _, err := plain.mergeWindowInEffectFor(context.Background(), base); err == nil {
		t.Fatal("the window-read fault seam did not fail the in-effect read")
	}
	mergeWindowInEffectReadFault = nil
	if plain.mergeWindowWaitBound() != DefaultMergeWindowWaitBound || plain.mergeWindowOpenBound() != DefaultMergeWindowOpenBound {
		t.Fatalf("zero-config bounds = %v/%v, want the defaults", plain.mergeWindowWaitBound(), plain.mergeWindowOpenBound())
	}
	cfgd := New(Config{Addr: "127.0.0.1:0", MergeWindowWaitBound: 45 * time.Minute, MergeWindowOpenBound: 20 * time.Minute})
	if cfgd.mergeWindowWaitBound() != 45*time.Minute || cfgd.mergeWindowOpenBound() != 20*time.Minute {
		t.Fatalf("configured bounds = %v/%v, want 45m/20m", cfgd.mergeWindowWaitBound(), cfgd.mergeWindowOpenBound())
	}

	f := newMCQFixture(t)
	w := f.openWindow(base, 9)
	if got, err := f.srv.mergeWindowInEffectFor(context.Background(), base); got != nil || err != nil {
		t.Fatalf("waiting window in-effect read = %+v, %v; want nil (it waits)", got, err)
	}
	if got, err := f.srv.mergeWindowStandsFor(context.Background(), base); got == nil || got.ID != w.ID || err != nil {
		t.Fatalf("stands read = %+v, %v; want %s", got, err, w.ID)
	}
	if n := f.globalRows(CategoryMergeWindowOpened); n != 1 {
		t.Fatalf("opened rows = %d, want 1", n)
	}
	if _, released, err := f.store.ReleaseMergeWindow(context.Background(), w.ID, base, "github:ops",
		f.srv.mergeWindowReleasedRecord(audit.ActorUser, "github:ops", map[string]any{"release_reason": "line clear"})); err != nil || !released {
		t.Fatalf("release = %v, %v; want released", released, err)
	}
	if n := f.globalRows(CategoryMergeWindowClosed); n != 1 {
		t.Fatalf("closed rows = %d, want 1", n)
	}
}
