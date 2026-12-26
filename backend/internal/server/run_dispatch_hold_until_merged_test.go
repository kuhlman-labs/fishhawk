package server

// Tests for the until_merged release condition (#4762): request shape and
// set-time resolution (R*), the evaluator and the write-capable resolver (A*).
// Every refusal test reads the COMMITTED chain after the call; a response
// code alone never decides a test. Counterfactual REDs are recorded in the
// PR body (approval condition 10), not re-run in the gate.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// untilMergedTargetRun seeds a run in the fixture's repository carrying PR
// number pr (0 = no PR URL), in state, created at the given offset.
func untilMergedTargetRun(f *runHoldFixture, pr int, state run.State, age time.Duration) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	defer f.rr.mu.Unlock()
	r.State = state
	r.CreatedAt = time.Now().UTC().Add(-age)
	if pr > 0 {
		u := fmt.Sprintf("https://github.com/x/y/pull/%d", pr)
		r.PullRequestURL = &u
	}
	return r
}

// untilMergedMark seeds a row of category on runID BY CONSTRUCTION.
func untilMergedMark(t *testing.T, f *runHoldFixture, runID uuid.UUID, category string) int64 {
	t.Helper()
	return f.aud.untilMergedSeedPayload(t, runID, category, map[string]any{"seeded": true})
}

// untilMergedSeedHold seeds an until_merged set row on held BY CONSTRUCTION.
func untilMergedSeedHold(t *testing.T, f *runHoldFixture, held uuid.UUID, targets ...*run.Run) int64 {
	t.Helper()
	list := make([]untilMergedTarget, 0, len(targets))
	for _, tr := range targets {
		list = append(list, untilMergedTarget{Ref: tr.ID.String(), RunID: tr.ID.String()})
	}
	return f.aud.untilMergedSeedPayload(t, held, CategoryRunDispatchHoldSet,
		runDispatchHoldAuditPayload{Action: "set", Reason: "wait for merges", Actor: "github:ops", UntilMerged: list})
}

// untilMergedPostSet posts a set carrying until_merged refs.
func untilMergedPostSet(t *testing.T, f *runHoldFixture, held uuid.UUID, refs ...string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(refs)
	return f.postHold(t, held.String(), `{"action":"set","reason":"wait","until_merged":`+string(raw)+`}`, holdOperator)
}

// untilMergedRefusals decodes a 422's details.targets.
func untilMergedRefusals(t *testing.T, w *httptest.ResponseRecorder) []untilMergedRefusal {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Targets []untilMergedRefusal `json:"targets"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if w.Code != http.StatusUnprocessableEntity || env.Error.Code != runDispatchHoldCodeUntilMergedTarget {
		t.Fatalf("= %d %s; want 422 until_merged_target_invalid", w.Code, w.Body.String())
	}
	return env.Error.Details.Targets
}

func untilMergedNoSetRow(t *testing.T, f *runHoldFixture, held uuid.UUID) {
	t.Helper()
	if rows := f.aud.untilMergedRowsOf(held, CategoryRunDispatchHoldSet); len(rows) != 0 {
		t.Fatalf("a refused set appended %d set rows", len(rows))
	}
}

// TestUntilMerged_RequestShapeRefusals (R1-R5): 400 validation_failed and no
// set row for [], null, 11 entries, a malformed ref and until_merged on clear.
func TestUntilMerged_RequestShapeRefusals(t *testing.T) {
	eleven := make([]string, 11)
	for i := range eleven {
		eleven[i] = fmt.Sprintf(`"#%d"`, i+1)
	}
	// msg is the refusal's own message fragment, so a later rung refusing
	// the same input under a different message cannot keep the test green.
	for _, tc := range []struct{ name, body, msg string }{
		{"R1 empty array", `{"action":"set","reason":"r","until_merged":[]}`, "must not be empty"},
		{"R2 null", `{"action":"set","reason":"r","until_merged":null}`, "null is refused"},
		{"R3 eleven entries", `{"action":"set","reason":"r","until_merged":[` + strings.Join(eleven, ",") + `]}`, "at most 10"},
		{"R4 malformed ref", `{"action":"set","reason":"r","until_merged":["pr-12"]}`, "neither a run id nor a PR number"},
		{"R5 on clear", `{"action":"clear","reason":"r","until_merged":["#1"]}`, "a clear takes none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			held := f.rr.seedRun()
			w := f.postHold(t, held.ID.String(), tc.body, holdOperator)
			code, details := decodeCampaignErrorDetails(t, w)
			if w.Code != http.StatusBadRequest || code != "validation_failed" || details["field"] != "until_merged" ||
				!strings.Contains(decodeCampaignErrorMessage(t, w), tc.msg) {
				t.Fatalf("= %d %s; want 400 validation_failed on until_merged", w.Code, w.Body.String())
			}
			untilMergedNoSetRow(t, f, held.ID)
		})
	}
}

// TestUntilMerged_TargetRefusals (R6-R13 and condition 1's cancelled arm):
// 422 until_merged_target_invalid with the per-target reason, nothing written.
func TestUntilMerged_TargetRefusals(t *testing.T) {
	t.Run("R6 not_found and R7 cross-account answer identical details", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		unknown := uuid.New()
		w := untilMergedPostSet(t, f, held.ID, unknown.String())
		r6 := untilMergedRefusals(t, w)
		cross := untilMergedTargetRun(f, 0, run.StateRunning, 0)
		f.rr.mu.Lock()
		cross.AccountID = uuid.NewString()
		f.rr.mu.Unlock()
		r7 := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, cross.ID.String()))
		b6, _ := json.Marshal(r6)
		b7, _ := json.Marshal(r7)
		if r6[0].Reason != untilMergedRefuseNotFound ||
			strings.ReplaceAll(string(b7), cross.ID.String(), "REF") != strings.ReplaceAll(string(b6), unknown.String(), "REF") {
			t.Fatalf("R6 = %s\nR7 = %s\nwant byte-identical not_found details once the ref is normalised", b6, b7)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("R8 other repository is not_found", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		other := untilMergedTargetRun(f, 0, run.StateRunning, 0)
		f.rr.mu.Lock()
		other.Repo = "x/other"
		f.rr.mu.Unlock()
		if got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, other.ID.String())); got[0].Reason != untilMergedRefuseNotFound || got[0].RunID != "" {
			t.Fatalf("refusals = %+v", got)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("R9 no_run_for_pr_in_repository", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		untilMergedTargetRun(f, 5, run.StateRunning, 0)
		if got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, "#6")); got[0].Reason != untilMergedRefuseNoRunForPR || got[0].Ref != "#6" {
			t.Fatalf("refusals = %+v", got)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("R10 lineage", func(t *testing.T) {
		for _, mode := range []string{"self", "ancestor", "descendant", "sibling"} {
			t.Run(mode, func(t *testing.T) {
				f := newRunHoldFixture(t)
				root := f.rr.seedRun()
				held := f.followUpOf(root.ID)
				var target *run.Run
				switch mode {
				case "self":
					target = held
				case "ancestor":
					target = root
				case "descendant":
					target = f.followUpOf(f.followUpOf(held.ID).ID)
				case "sibling":
					parent := f.rr.seedRun()
					held = f.childOf(parent.ID)
					target = f.childOf(parent.ID)
				}
				got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, target.ID.String()))
				if got[0].Reason != untilMergedRefuseLineage {
					t.Fatalf("refusals = %+v; want lineage", got)
				}
				untilMergedNoSetRow(t, f, held.ID)
			})
		}
	})
	t.Run("R11 decomposition_child names the parent", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		parent := f.rr.seedRun()
		child := f.childOf(parent.ID)
		got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, child.ID.String()))
		if got[0].Reason != untilMergedRefuseDecomposition || !strings.Contains(got[0].Remedy, parent.ID.String()) {
			t.Fatalf("refusals = %+v; want decomposition_child naming %s", got, parent.ID)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("R12 already_merged when every target merged", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		a := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
		b := untilMergedTargetRun(f, 2, run.StateSucceeded, 0)
		untilMergedMark(t, f, a.ID, CategoryPRMerged)
		untilMergedMark(t, f, b.ID, CategoryPostMergeObserved)
		got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, "#1", b.ID.String()))
		if len(got) != 2 || got[0].Reason != untilMergedRefuseAlreadyMerged || got[1].Reason != untilMergedRefuseAlreadyMerged {
			t.Fatalf("refusals = %+v; want already_merged for both", got)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("R13 cannot_merge for a run ref", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		failed := untilMergedTargetRun(f, 0, run.StateFailed, 0)
		got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, failed.ID.String()))
		if got[0].Reason != untilMergedRefuseCannotMerge || got[0].RunID != failed.ID.String() {
			t.Fatalf("refusals = %+v", got)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
	t.Run("condition 1: newer cancelled run on the PR is cannot_merge, naming it", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		untilMergedTargetRun(f, 77, run.StateRunning, time.Hour)
		newer := untilMergedTargetRun(f, 77, run.StateCancelled, 0)
		got := untilMergedRefusals(t, untilMergedPostSet(t, f, held.ID, "#77"))
		if got[0].Reason != untilMergedRefuseCannotMerge || got[0].RunID != newer.ID.String() || got[0].Ref != "#77" {
			t.Fatalf("refusals = %+v; want cannot_merge naming the newer run %s", got, newer.ID)
		}
		untilMergedNoSetRow(t, f, held.ID)
	})
}

// TestUntilMerged_PRRefResolvesNewestRun (R14, condition 1): two runs carry PR
// #77 and the newer one is PENDING; the set records the newer run_id.
func TestUntilMerged_PRRefResolvesNewestRun(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	untilMergedTargetRun(f, 77, run.StateCancelled, time.Hour)
	newer := untilMergedTargetRun(f, 77, run.StateSucceeded, 0)
	w := untilMergedPostSet(t, f, held.ID, "77")
	if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldSet)
	var p runDispatchHoldAuditPayload
	if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &p) != nil || len(p.UntilMerged) != 1 ||
		p.UntilMerged[0] != (untilMergedTarget{Ref: "#77", RunID: newer.ID.String(), PRNumber: 77}) {
		t.Fatalf("set payload = %+v; want the newer run %s recorded", p, newer.ID)
	}
}

// TestUntilMerged_AlreadyHeldNotApplied (R15): a set with until_merged on an
// own-held run is changed:false and the original set row stays the only one.
func TestUntilMerged_AlreadyHeldNotApplied(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	f.aud.seed(t, held.ID, CategoryRunDispatchHoldSet, "plain")
	target := untilMergedTargetRun(f, 3, run.StateRunning, 0)
	w := untilMergedPostSet(t, f, held.ID, target.ID.String())
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || resp.Changed || resp.DispatchHold == nil || len(resp.DispatchHold.UntilMerged) != 0 {
		t.Fatalf("= %d %+v; want changed:false with the plain hold", w.Code, resp)
	}
	if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldSet); len(rows) != 1 {
		t.Fatalf("set rows = %d, want the original only", len(rows))
	}
}

// TestUntilMerged_SetOverDueReleaseLandsNewHold (fix-up 541f76c7/953e4b6d): an
// until_merged episode whose targets all merged, with NO evaluating read since,
// then a plain set. The set must commit the due release first and land as a
// fresh episode, so the run ends HELD by the new set rather than auto-cleared
// by the post-act read with the set discarded as "already held".
func TestUntilMerged_SetOverDueReleaseLandsNewHold(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	a := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	oldSeq := untilMergedSeedHold(t, f, held.ID, a)
	untilMergedMark(t, f, a.ID, CategoryPRMerged)
	w := f.postHold(t, held.ID.String(), `{"action":"set","reason":"quiet window"}`, holdOperator)
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || !resp.Changed || resp.AuditSequence <= oldSeq {
		t.Fatalf("set = %d %s; want changed:true with a new set row after %d", w.Code, w.Body.String(), oldSeq)
	}
	if resp.DispatchHold == nil || resp.DispatchHold.AuditSequence != resp.AuditSequence ||
		resp.DispatchHold.Reason != "quiet window" || len(resp.DispatchHold.UntilMerged) != 0 {
		t.Fatalf("dispatch_hold = %+v; want the NEW episode %d", resp.DispatchHold, resp.AuditSequence)
	}
	if hold, err := f.s.ownRunDispatchHold(context.Background(), held.ID); err != nil || hold == nil || hold.AuditSequence != resp.AuditSequence {
		t.Fatalf("committed own hold = %+v (%v); want the new set %d", hold, err, resp.AuditSequence)
	}
	if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldSet); len(rows) != 2 {
		t.Fatalf("set rows = %d, want the seeded one plus the new set", len(rows))
	}
}

// TestUntilMerged_AlreadyMergedTargetCountsSatisfied (condition 2): one merged
// and one pending target; the set succeeds, the merged one reads merged, and
// the hold stays until the pending one merges.
func TestUntilMerged_AlreadyMergedTargetCountsSatisfied(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	merged := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	pending := untilMergedTargetRun(f, 2, run.StateRunning, 0)
	untilMergedMark(t, f, merged.ID, CategoryPRMerged)
	w := untilMergedPostSet(t, f, held.ID, merged.ID.String(), "#2")
	resp := decodeHoldResponse(t, w)
	if w.Code != http.StatusOK || !resp.Changed || resp.DispatchHold == nil || len(resp.DispatchHold.UntilMerged) != 2 ||
		resp.DispatchHold.UntilMerged[0].State != untilMergedStateMerged || resp.DispatchHold.UntilMerged[1].State != untilMergedStatePending {
		t.Fatalf("set = %d %s; want held with [merged, pending]", w.Code, w.Body.String())
	}
	untilMergedMark(t, f, pending.ID, CategoryPRMerged)
	if hold, err := f.s.resolveRunDispatchHold(context.Background(), held); err != nil || hold != nil {
		t.Fatalf("after the pending target merged hold = %+v (%v); want released", hold, err)
	}
}

// TestUntilMerged_AutoClearWhenAllMerged (A1): every target merged; the
// resolver appends ONE system clear stamped for S and the marker admits.
func TestUntilMerged_AutoClearWhenAllMerged(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	st := f.stage(held.ID, run.StageTypePlan, run.StageStatePending)
	a := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	b := untilMergedTargetRun(f, 2, run.StateRunning, 0)
	setSeq := untilMergedSeedHold(t, f, held.ID, a, b)
	untilMergedMark(t, f, a.ID, CategoryPRMerged)
	untilMergedMark(t, f, b.ID, CategoryMergeObservationRecorded)
	w := postHostDispatch(t, f.s, held.ID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker = %d %s; want admitted", w.Code, w.Body.String())
	}
	rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared)
	var p runDispatchHoldAuditPayload
	if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &p) != nil ||
		p.Reason != runDispatchHoldReasonUntilMerged || p.Actor != runDispatchHoldSystemActor || p.ClearsSetSequence != setSeq ||
		rows[0].ActorKind == nil || *rows[0].ActorKind != "system" || rows[0].ActorSubject == nil || *rows[0].ActorSubject != runDispatchHoldSystemActor {
		t.Fatalf("cleared rows = %+v payload %+v; want one system until_merged_satisfied clear of %d", rows, p, setSeq)
	}
}

// TestUntilMerged_PartialMergeStillHeld (A2).
func TestUntilMerged_PartialMergeStillHeld(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	st := f.stage(held.ID, run.StageTypePlan, run.StageStatePending)
	a := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	b := untilMergedTargetRun(f, 2, run.StateRunning, 0)
	untilMergedSeedHold(t, f, held.ID, a, b)
	untilMergedMark(t, f, a.ID, CategoryPRMerged)
	hold, err := f.s.resolveRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || len(hold.UntilMerged) != 2 ||
		hold.UntilMerged[0].State != untilMergedStateMerged || hold.UntilMerged[1].State != untilMergedStatePending {
		t.Fatalf("hold = %+v (%v); want held [merged, pending]", hold, err)
	}
	if w := postHostDispatch(t, f.s, held.ID, st.ID, withHostDispatchOperator); w.Code != http.StatusConflict {
		t.Fatalf("marker = %d %s; want 409", w.Code, w.Body.String())
	}
	if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared); len(rows) != 0 {
		t.Fatalf("cleared rows = %d, want 0", len(rows))
	}
}

// TestUntilMerged_SucceededWithoutMergeIsPending (A3).
func TestUntilMerged_SucceededWithoutMergeIsPending(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	a := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	untilMergedSeedHold(t, f, held.ID, a)
	hold, err := f.s.resolveRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || hold.UntilMerged[0].State != untilMergedStatePending || len(hold.UntilMergedUnsatisfiable) != 0 {
		t.Fatalf("hold = %+v (%v); want pending", hold, err)
	}
	if n := len(f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable)); n != 0 {
		t.Fatalf("notices = %d, want 0", n)
	}
}

// TestUntilMerged_UnsatisfiableModes (A4): each mode stays held, names the
// target and reason, and records exactly one notice over three evaluations.
func TestUntilMerged_UnsatisfiableModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  run.State
		closed bool
		want   string
	}{
		{"run_cancelled", run.StateCancelled, false, untilMergedReasonRunCancelled},
		{"run_failed", run.StateFailed, false, untilMergedReasonRunFailed},
		{"pr_closed_without_merge on a running target", run.StateRunning, true, untilMergedReasonPRClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			held := f.rr.seedRun()
			target := untilMergedTargetRun(f, 4, tc.state, 0)
			setSeq := untilMergedSeedHold(t, f, held.ID, target)
			if tc.closed {
				untilMergedMark(t, f, target.ID, CategoryPRClosedWithoutMerge)
			}
			for range 3 {
				hold, err := f.s.resolveRunDispatchHold(context.Background(), held)
				if err != nil || hold == nil || len(hold.UntilMergedUnsatisfiable) != 1 ||
					hold.UntilMergedUnsatisfiable[0].RunID != target.ID.String() || hold.UntilMergedUnsatisfiable[0].Reason != tc.want {
					t.Fatalf("hold = %+v (%v); want held naming %s %s", hold, err, target.ID, tc.want)
				}
			}
			f.s.waitHoldNotices()
			// The out-of-lock notice pre-check keeps a repeat read from
			// opening a guarded write transaction: one attempt in total.
			f.aud.mu.Lock()
			guards := f.aud.guardCalls
			f.aud.mu.Unlock()
			if guards != 1 {
				t.Fatalf("guarded append attempts = %d over three evaluations, want 1", guards)
			}
			rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable)
			var p untilMergedNoticePayload
			if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &p) != nil || p.SetSequence != setSeq || p.TargetRunID != target.ID.String() || p.Reason != tc.want {
				t.Fatalf("notices = %d (%+v); want exactly one for (set %d, target)", len(rows), p, setSeq)
			}
		})
	}
}

// TestUntilMerged_ReopenRevivedTargetPendingAgain (A5): a run_revived_on_reopen
// newer than the close makes the target pending again.
func TestUntilMerged_ReopenRevivedTargetPendingAgain(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 4, run.StateRunning, 0)
	untilMergedSeedHold(t, f, held.ID, target)
	untilMergedMark(t, f, target.ID, CategoryPRClosedWithoutMerge)
	untilMergedMark(t, f, target.ID, CategoryRunRevivedOnReopen)
	hold, err := f.s.projectRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || hold.UntilMerged[0].State != untilMergedStatePending {
		t.Fatalf("hold = %+v (%v); want pending after the revive", hold, err)
	}
}

// TestUntilMerged_ReopenWithoutReviveStaysUnsatisfiable (condition 5): a live
// review-less target whose PR closed and reopened with NO run_revived_on_reopen
// row stays unsatisfiable; only a revive row clears the close evidence.
func TestUntilMerged_ReopenWithoutReviveStaysUnsatisfiable(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 4, run.StateRunning, 0)
	untilMergedSeedHold(t, f, held.ID, target)
	untilMergedMark(t, f, target.ID, CategoryRunRevivedOnReopen) // an OLDER revive
	untilMergedMark(t, f, target.ID, CategoryPRClosedWithoutMerge)
	hold, err := f.s.projectRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || hold.UntilMerged[0].State != untilMergedStateUnsatisfiable || hold.UntilMerged[0].Reason != untilMergedReasonPRClosed {
		t.Fatalf("hold = %+v (%v); want unsatisfiable pr_closed_without_merge", hold, err)
	}
}

// TestUntilMerged_SameEvaluationReturnsRacedEpisode (A6): S1's targets merged;
// before the auto-clear guard the hook appends a manual clear of S1 and a plain
// re-set S2. The same resolver call returns S2 and the marker refuses naming it.
func TestUntilMerged_SameEvaluationReturnsRacedEpisode(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	st := f.stage(held.ID, run.StageTypePlan, run.StageStatePending)
	target := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	s1 := untilMergedSeedHold(t, f, held.ID, target)
	untilMergedMark(t, f, target.ID, CategoryPRMerged)
	var s2 int64
	f.aud.untilMergedArmHook(CategoryRunDispatchHoldCleared, func() {
		f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldCleared, runDispatchHoldAuditPayload{Action: "clear", Reason: "manual", ClearsSetSequence: s1})
		s2 = f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S2"})
	})
	w := postHostDispatch(t, f.s, held.ID, st.ID, withHostDispatchOperator)
	code, details := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusConflict || code != runDispatchHoldCodeHeld || details["audit_sequence"] != float64(s2) {
		t.Fatalf("marker = %d %s; want 409 naming S2 (seq %d)", w.Code, w.Body.String(), s2)
	}
	if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared); len(rows) != 1 {
		t.Fatalf("cleared rows = %d; want only the manual one", len(rows))
	}
}

// TestUntilMerged_ConcurrentEvaluationsOneClearOneNotice (A7).
func TestUntilMerged_ConcurrentEvaluationsOneClearOneNotice(t *testing.T) {
	const n = 16
	run16 := func(f *runHoldFixture, held *run.Run) {
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = f.s.resolveRunDispatchHold(context.Background(), held)
			}()
		}
		wg.Wait()
		f.s.waitHoldNotices()
	}
	t.Run("satisfied: one clear", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		target := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
		untilMergedSeedHold(t, f, held.ID, target)
		untilMergedMark(t, f, target.ID, CategoryPRMerged)
		run16(f, held)
		if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared); len(rows) != 1 {
			t.Fatalf("cleared rows = %d, want 1", len(rows))
		}
	})
	t.Run("unsatisfiable: one notice per target", func(t *testing.T) {
		f := newRunHoldFixture(t)
		held := f.rr.seedRun()
		a := untilMergedTargetRun(f, 1, run.StateCancelled, 0)
		b := untilMergedTargetRun(f, 2, run.StateFailed, 0)
		untilMergedSeedHold(t, f, held.ID, a, b)
		run16(f, held)
		if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable); len(rows) != 2 {
			t.Fatalf("notices = %d, want 2 (one per target)", len(rows))
		}
	})
}

// untilMergedBlockingPager is a page spy that blocks every page until release
// closes, so a caller returning while it blocks proves the page is detached.
type untilMergedBlockingPager struct {
	pageClassRecorder
	mu      sync.Mutex
	release chan struct{}
	calls   int
}

func (p *untilMergedBlockingPager) NotifyPageClassForRun(ctx context.Context, runID uuid.UUID) error {
	<-p.release
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return nil
}

// TestUntilMerged_NoPageInlineOnRead (A8, condition 9): with a pager that
// blocks until released, resolveRunDispatchHold and guardRunDispatchHold both
// RETURN while the page is still blocked; the page lands once released and
// bgHoldNotices drains.
func TestUntilMerged_NoPageInlineOnRead(t *testing.T) {
	for _, via := range []string{"resolveRunDispatchHold", "guardRunDispatchHold"} {
		t.Run(via, func(t *testing.T) {
			f := newRunHoldFixture(t)
			pager := &untilMergedBlockingPager{release: make(chan struct{})}
			f.s.issueNotifier = pager
			held := f.rr.seedRun()
			st := f.stage(held.ID, run.StageTypePlan, run.StageStatePending)
			target := untilMergedTargetRun(f, 1, run.StateCancelled, 0)
			untilMergedSeedHold(t, f, held.ID, target)
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				if via == "resolveRunDispatchHold" {
					_, _ = f.s.resolveRunDispatchHold(context.Background(), held)
				} else {
					_ = f.s.guardRunDispatchHold(context.Background(), held, st)
				}
			}()
			select {
			case <-returned:
			case <-time.After(timescale.D(5 * time.Second)):
				close(pager.release)
				<-returned
				t.Fatalf("%s did not return while the page was blocked: the page ran inline", via)
			}
			n := len(f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable))
			close(pager.release)
			if n != 1 {
				t.Fatalf("notices = %d, want 1", n)
			}
			f.s.waitHoldNotices()
			pager.mu.Lock()
			defer pager.mu.Unlock()
			if pager.calls != 1 {
				t.Fatalf("pages = %d after drain, want 1", pager.calls)
			}
		})
	}
}

// TestUntilMerged_ProjectionWritesNothing: the pure projection reports a due
// release as until_merged_satisfied and an unsatisfiable target, appending
// nothing and paging nothing.
func TestUntilMerged_ProjectionWritesNothing(t *testing.T) {
	f := newRunHoldFixture(t)
	pager := &pageClassRecorder{}
	f.s.issueNotifier = pager
	sat := f.rr.seedRun()
	ta := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	untilMergedSeedHold(t, f, sat.ID, ta)
	untilMergedMark(t, f, ta.ID, CategoryPRMerged)
	unsat := f.rr.seedRun()
	tb := untilMergedTargetRun(f, 2, run.StateCancelled, 0)
	untilMergedSeedHold(t, f, unsat.ID, tb)
	f.aud.mu.Lock()
	before := len(f.aud.appended)
	f.aud.mu.Unlock()
	h1, err1 := f.s.projectRunDispatchHold(context.Background(), sat)
	h2, err2 := f.s.projectRunDispatchHold(context.Background(), unsat)
	f.s.waitHoldNotices()
	if err1 != nil || h1 == nil || !h1.UntilMergedSatisfied || err2 != nil || h2 == nil || len(h2.UntilMergedUnsatisfiable) != 1 {
		t.Fatalf("projections = %+v (%v) / %+v (%v)", h1, err1, h2, err2)
	}
	f.aud.mu.Lock()
	after := len(f.aud.appended)
	f.aud.mu.Unlock()
	if after != before || len(pager.pageClass) != 0 {
		t.Fatalf("projection appended %d rows and paged %d times; want none", after-before, len(pager.pageClass))
	}
}

// TestUntilMerged_NoGuardedCapabilitySkipsWrites: the write-capable resolver
// over a repository without the guarded append writes nothing; the hold stays
// with until_merged_satisfied true.
func TestUntilMerged_NoGuardedCapabilitySkipsWrites(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	untilMergedSeedHold(t, f, held.ID, target)
	untilMergedMark(t, f, target.ID, CategoryPRMerged)
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: untilMergedNoGuardRepo{f.aud}})
	hold, err := f.s.resolveRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || !hold.UntilMergedSatisfied {
		t.Fatalf("hold = %+v (%v); want held, until_merged_satisfied", hold, err)
	}
	if rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared); len(rows) != 0 {
		t.Fatalf("cleared rows = %d without the capability, want 0", len(rows))
	}
}

// TestUntilMerged_TargetReadFailureIsUnknown: a target whose read fails
// evaluates unknown and the hold stays (fail toward held).
func TestUntilMerged_TargetReadFailureIsUnknown(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
	untilMergedSeedHold(t, f, held.ID, target)
	f.aud.listByCategoryErrCategory = CategoryPRMerged
	hold, err := f.s.resolveRunDispatchHold(context.Background(), held)
	if err != nil || hold == nil || hold.UntilMerged[0].State != untilMergedStateUnknown || hold.UntilMergedSatisfied {
		t.Fatalf("hold = %+v (%v); want held with the target unknown", hold, err)
	}
}

// holdSeedDoubleSupersedeLostFirst seeds, BY CONSTRUCTION, the chain a crash
// leaves under two concurrent supersedes (#5714 fbae072f): S1 a watch set; S2
// an operator supersede of S1 whose release of S1 never committed (request A
// crashed after its first append); S3 an operator supersede of S2 (request B,
// which read S2 as the active episode) with S2's {release superseded}
// committed. Only S1's release is missing; the latest set's predecessor (S2)
// has its release.
func holdSeedDoubleSupersedeLostFirst(t *testing.T, f *holdNoticeFixture, runID uuid.UUID) (s1, s2, s3 *audit.Entry) {
	t.Helper()
	at := f.clock().Add(-10 * time.Minute)
	s1 = f.aud.seed(t, runID, CategoryRunDispatchHoldSet, at, "watch/o/r", holdNoticeWatchSet("watch", "campaign:c", 600, nil))
	supersede := func(of *audit.Entry) *audit.Entry {
		return f.aud.seed(t, runID, CategoryRunDispatchHoldSet, at, "github:op", map[string]any{
			"action": "set", "reason": "operator", "actor": "github:op", "supersedes_watch_set_sequence": of.Sequence,
			"setter": dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: "github:op"}})
	}
	s2 = supersede(s1)
	s3 = supersede(s2)
	rel := holdNoticeClear(s2.Sequence, dispatchHoldReasonSuperseded, runDispatchHoldSystemActor, dispatchHoldReleaseSuperseded)
	rel["superseded_by_set_sequence"] = s3.Sequence
	f.aud.seed(t, runID, CategoryRunDispatchHoldCleared, at, runDispatchHoldSystemActor, rel)
	return s1, s2, s3
}

// fbae072f: two successive supersedes where the FIRST lost its release append.
// The repair walks every superseding set, not only the latest: the sweep's
// shared evaluator appends S1's {release superseded, superseded_by S2} and
// delivers its notice, and further sweeps and write-capable evaluations add
// neither a second release nor a second notice.
func TestUntilMerged_RepairReleasesEarlierSupersededEpisodeOnce(t *testing.T) {
	f := newHoldNoticeFixture(t)
	r := f.newRun()
	s1, s2, _ := holdSeedDoubleSupersedeLostFirst(t, f, r.ID)
	ctx := context.Background()
	st := newHoldSweepState()
	f.s.sweepWatchHolds(ctx, st)
	f.s.waitHoldNotices()
	f.advance(time.Minute)
	f.s.sweepWatchHolds(ctx, st)
	for i := 0; i < 2; i++ {
		if _, err := f.s.evaluateOwnUntilMerged(ctx, r.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	f.s.sweepWatchHolds(ctx, st)
	f.s.waitHoldNotices()
	var releases []*audit.Entry
	for _, c := range f.aud.rows(r.ID, CategoryRunDispatchHoldCleared) {
		var p runDispatchHoldAuditPayload
		if decodeHoldPayload(c, &p) && p.ClearsSetSequence == s1.Sequence {
			releases = append(releases, c)
		}
	}
	if len(releases) != 1 {
		t.Fatalf("releases of S1 (%d) = %d; want exactly one repaired release", s1.Sequence, len(releases))
	}
	if cf, _ := decodeHoldClearFields(releases[0]); cf.Release != dispatchHoldReleaseSuperseded || cf.SupersededBySetSequence != s2.Sequence {
		t.Errorf("S1 release = %+v; want {release superseded, superseded_by_set_sequence %d}", cf, s2.Sequence)
	}
	act := releases[0].Sequence
	if p := holdSweepActPhases(f, r.ID, act); p["sent/"+holdNoticeRecipientOperator] != 1 || p["claimed/"+holdNoticeRecipientOperator] != 1 {
		t.Errorf("S1 release notice rows = %v; want one claim and one sent", p)
	}
	sends := 0
	for _, m := range f.sender.all() {
		if len(m.msg.Evidence) > 0 && m.msg.Evidence[0].Ref == fmt.Sprint(act) {
			sends++
		}
	}
	if sends != 1 {
		t.Errorf("crew sends for the S1 release = %d, want exactly 1", sends)
	}
}
