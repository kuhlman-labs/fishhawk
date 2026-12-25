package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// --- fixture helpers ---

// seedChildWithSlice seeds a child run row carrying the authoritative
// slice_index + slice_depends_on the ChildrenStatus snapshot reads, plus its
// implement stage.
func seedChildWithSlice(fb *fakeBackend, childID uuid.UUID, runState, stageState string, sliceIndex int, dependsOn []int) uuid.UUID {
	stageID := uuid.New()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	si := sliceIndex
	fb.getRunByID[childID] = Run{
		ID: childID.String(), State: runState, Repo: "x/y",
		SliceIndex: &si, SliceDependsOn: dependsOn,
	}
	fb.stagesByRun[childID] = []Stage{{ID: stageID.String(), RunID: childID.String(), Type: "implement", State: stageState}}
	return stageID
}

// seedSlicesIntegrated appends a slices_integrated audit entry to the parent
// carrying the given merged child run ids.
//
// KEY PROVENANCE (binding condition 3): the payload keys are NOT hand-written
// here. They are taken from slicesIntegratedPayload's json tags — the SAME
// declaration decodeIntegratedChildRunIDs / decodeConsolidatedBranch read —
// which TestSlicesIntegratedPayloadKeysMatchEmitter separately proves match
// orchestrator.emitSlicesIntegrated's real payload literal on disk. So a
// renamed key on either side reddens instead of staying green in every mode
// test while the real verb never releases.
func seedSlicesIntegrated(t *testing.T, fb *fakeBackend, parent uuid.UUID, branch string, childRunIDs []string) {
	t.Helper()
	payload := slicesIntegratedPayloadMap(t, branch, childRunIDs)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	seq := int64(len(fb.perRunAuditByRun[parent]) + 1)
	fb.perRunAuditByRun[parent] = append(fb.perRunAuditByRun[parent], AuditEntry{
		ID:       uuid.NewString(),
		Sequence: seq,
		RunID:    parent.String(),
		Category: "slices_integrated",
		Payload:  payload,
	})
}

// seedFillerAudit appends n benign audit entries (category "stage_advanced",
// none of the fan-in kinds) to the parent so a subsequent fan-in marker lands
// BEYOND the endpoint's first 500-entry page — the #2695 long-history situation.
func seedFillerAudit(fb *fakeBackend, parent uuid.UUID, n int) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for i := 0; i < n; i++ {
		seq := int64(len(fb.perRunAuditByRun[parent]) + 1)
		fb.perRunAuditByRun[parent] = append(fb.perRunAuditByRun[parent], AuditEntry{
			ID:       uuid.NewString(),
			Sequence: seq,
			RunID:    parent.String(),
			Category: "stage_advanced",
		})
	}
}

// seedFillerFanIn appends n slices_integrated markers that cover NOTHING
// relevant (each a throwaway child run id), so a later covering marker of the
// SAME category lands beyond the endpoint's first 500-entry page. This is the
// situation seedFillerAudit + a single fan-in marker cannot create: there the
// fillers are a DIFFERENT category (stage_advanced), so the category-filtered
// fan-in read collapses to one page and the paginate-to-last-page walk never
// runs to a second page. Here the fan-in category itself spans multiple pages.
func seedFillerFanIn(t *testing.T, fb *fakeBackend, parent uuid.UUID, n int) {
	t.Helper()
	payload := slicesIntegratedPayloadMap(t, "fishhawk/filler", []string{uuid.NewString()})
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for i := 0; i < n; i++ {
		seq := int64(len(fb.perRunAuditByRun[parent]) + 1)
		fb.perRunAuditByRun[parent] = append(fb.perRunAuditByRun[parent], AuditEntry{
			ID:       uuid.NewString(),
			Sequence: seq,
			RunID:    parent.String(),
			Category: "slices_integrated",
			Payload:  payload,
		})
	}
}

func newAwaitResolver(t *testing.T) (*fakeBackend, *runResolver) {
	t.Helper()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond
	return fb, r
}

type awaitChildrenTransport struct {
	handler http.Handler
}

func (tr awaitChildrenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	tr.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

func withVirtualAwaitResolver(t *testing.T, test func(*testing.T, *fakeBackend, *runResolver)) {
	t.Helper()
	// The outer test owns server cleanup. Requests inside the bubble use the
	// fake backend's HTTP handler directly so no socket I/O blocks virtual time.
	fb, srv := newFakeBackend(t)
	synctest.Test(t, func(t *testing.T) {
		r := newResolver(srv, nil)
		r.api.http.Transport = awaitChildrenTransport{handler: srv.Config.Handler}
		// Poll at 240s and 480s for the default wait. Short waits can only
		// release from the initial evaluation because their deadline comes first.
		r.reviewPollInterval = 4 * time.Minute
		test(t, fb, r)
	})
}

func awaitIn(parent uuid.UUID) AwaitChildrenInput {
	return AwaitChildrenInput{RunID: parent.String(), TimeoutSeconds: 2}
}

// --- release condition (2): children_dispatchable ---

// TestAwaitChildren_DispatchableReleasesOnFirstPoll pins the NO-BASELINE
// property. A covered, awaiting-host-dispatch child that already exists when
// the call is armed must release on the FIRST poll — a transition-keyed release
// would wait forever for a change that already happened.
func TestAwaitChildren_DispatchableReleasesOnFirstPoll(t *testing.T) {
	withVirtualAwaitResolver(t, func(t *testing.T, fb *fakeBackend, r *runResolver) {
		parent, a := uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "pending", "awaiting_host_dispatch", 0, nil)
		seedPlanDecomposed(fb, parent, []string{a.String()}, 0)

		start := time.Now()
		_, out, err := r.awaitChildren(t.Context(), nil, awaitIn(parent))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_dispatchable" {
			t.Fatalf("status = %q, want children_dispatchable", out.Status)
		}
		if elapsed != 0 {
			t.Errorf("virtual elapsed time = %v, want 0s for the first-poll release", elapsed)
		}
		if len(out.DispatchableChildRunIDs) != 1 || out.DispatchableChildRunIDs[0] != a.String() {
			t.Errorf("dispatchable = %v, want [%s]", out.DispatchableChildRunIDs, a)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_run_children" {
			t.Errorf("next_step = %+v, want fishhawk_run_children", out.NextStep)
		}
		if out.Children == nil {
			t.Error("release carried no ChildrenStatus snapshot")
		}
	})
}

// TestAwaitChildren_SucceededButNotCoveredDoesNotRelease is the load-bearing
// discrimination: predecessor run state flips to succeeded BEFORE the
// between-wave integration runs, so a Blocked-keyed (state-keyed) release would
// announce a dispatch the server refuses 409 wave_not_integrated. The dependent
// child must stay unreleased until the integration set is EXTENDED to cover it.
func TestAwaitChildren_SucceededButNotCoveredDoesNotRelease(t *testing.T) {
	// Sequential (#5817): the first wait asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	// B is parked by RuleChildrenDispatch: its RUN state is 'running' (#1237)
	// while its implement STAGE waits at awaiting_host_dispatch. The release
	// keys on the stage state, so it must still become dispatchable once the
	// integration covers A — a run-state predicate would skip B forever.
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	// A slices_integrated entry EXISTS but covers nothing relevant — the stale
	// case. Blocked would be false here (slice 0 succeeded); coverage is not.
	seedSlicesIntegrated(t, fb, parent, "fishhawk/consolidated", []string{uuid.NewString()})

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout — a succeeded-but-unmerged predecessor must NOT release children_dispatchable", out.Status)
	}

	// Extend the integration to cover slice 0 and the SAME predicate releases.
	seedSlicesIntegrated(t, fb, parent, "fishhawk/consolidated", []string{a.String()})
	_, out2, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren (post-integration): %v", err)
	}
	if out2.Status != "children_dispatchable" {
		t.Fatalf("status after integration = %q, want children_dispatchable", out2.Status)
	}
	if len(out2.DispatchableChildRunIDs) != 1 || out2.DispatchableChildRunIDs[0] != b.String() {
		t.Errorf("dispatchable = %v, want [%s]", out2.DispatchableChildRunIDs, b)
	}
}

// --- release condition (4): children_failed / integration_pending / children_settled ---

// TestAwaitChildren_AllTerminalReleasesSettled: a succeeded + failed fan-out is
// terminal but NOT settled (#4080) — it releases children_failed naming the
// failed child, with next_step get_run_status on it. Before #4080 this released
// children_settled and pointed at fishhawk_consolidate_slices, which cannot
// integrate a failed slice.
func TestAwaitChildren_AllTerminalReleasesSettled(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "failed", "failed", 1, nil)
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_failed" {
		t.Fatalf("status = %q, want children_failed", out.Status)
	}
	if len(out.FailedChildRunIDs) != 1 || out.FailedChildRunIDs[0] != b.String() {
		t.Errorf("failed_child_run_ids = %v, want [%s]", out.FailedChildRunIDs, b)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != b.String() {
		t.Errorf("next_step = %+v, want fishhawk_get_run_status on the failed child %s", out.NextStep, b)
	}
	if !strings.Contains(out.Message, b.String()) {
		t.Errorf("message %q does not name the failed child", out.Message)
	}
}

// --- release condition (4): timeout ---

func TestAwaitChildren_TimeoutIsResumable(t *testing.T) {
	// Sequential (#5817): asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, r := newAwaitResolver(t)
	parent, a := uuid.New(), uuid.New()
	// running: not dispatchable, not terminal, no amendment.
	seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{a.String()}, 0)

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout", out.Status)
	}
	if out.PollIntervalSeconds != suggestedStageWaitPollIntervalSeconds {
		t.Errorf("poll_interval_seconds = %d, want %d", out.PollIntervalSeconds, suggestedStageWaitPollIntervalSeconds)
	}
	// The contract requires EVERY release — timeout included — to carry the
	// ChildrenStatus snapshot and a re-arm next_step.
	if out.Children == nil {
		t.Error("timeout release carried no ChildrenStatus snapshot")
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_await_children" {
		t.Errorf("next_step = %+v, want a fishhawk_await_children re-arm", out.NextStep)
	} else if out.NextStep.Params["run_id"] != parent.String() {
		t.Errorf("re-arm run_id = %q, want the parent %s", out.NextStep.Params["run_id"], parent)
	}
}

// --- release condition (1): amendment_pending, and its two negative pins ---

func TestAwaitChildren_AmendmentPendingReleasesWithPrefilledDecide(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a := uuid.New(), uuid.New()
	stageID := seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{a.String()}, 0)
	amendmentID := uuid.NewString()
	fb.mu.Lock()
	fb.amendmentsByRun[a] = []ScopeAmendmentItem{{
		ID: amendmentID, RunID: a.String(), StageID: stageID.String(),
		Status: "pending", Reason: "needs a coupled test",
		Paths: []ScopeAmendmentPath{{Path: "x/y_test.go", Operation: "create"}},
	}}
	fb.mu.Unlock()

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("status = %q, want amendment_pending", out.Status)
	}
	if out.PendingAmendmentChildRunID != a.String() {
		t.Errorf("child = %q, want %s", out.PendingAmendmentChildRunID, a)
	}
	if out.PendingAmendment == nil || out.PendingAmendment.ID != amendmentID {
		t.Fatalf("pending_amendment = %+v, want the seeded row", out.PendingAmendment)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_decide_scope_amendment" {
		t.Fatalf("next_step = %+v, want fishhawk_decide_scope_amendment", out.NextStep)
	}
	if out.NextStep.Params["run_id"] != a.String() || out.NextStep.Params["amendment_id"] != amendmentID {
		t.Errorf("next_step params = %v, want the CHILD run id + amendment id", out.NextStep.Params)
	}
}

// TestAwaitChildren_StrictAmendmentPredicate is the pair of NEGATIVE pins the
// strict #2588 predicate exists for: an amendment on a DIFFERENT stage id, and
// one whose status is not exactly "pending", must NOT release. A re-derivation
// that loosened either half would go green on the positive test above.
func TestAwaitChildren_StrictAmendmentPredicate(t *testing.T) {
	// Sequential (#5817): each case polls without releasing until a 1s tool-side timeout_seconds deadline.
	cases := []struct {
		name    string
		mutate  func(item *ScopeAmendmentItem)
		wantErr string
	}{
		{"different_stage_id", func(i *ScopeAmendmentItem) { i.StageID = uuid.NewString() }, ""},
		{"already_decided", func(i *ScopeAmendmentItem) { i.Status = "approved" }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, r := newAwaitResolver(t)
			parent, a := uuid.New(), uuid.New()
			stageID := seedChildWithSlice(fb, a, "running", "running", 0, nil)
			seedPlanDecomposed(fb, parent, []string{a.String()}, 0)
			item := ScopeAmendmentItem{
				ID: uuid.NewString(), RunID: a.String(), StageID: stageID.String(), Status: "pending",
			}
			tc.mutate(&item)
			fb.mu.Lock()
			fb.amendmentsByRun[a] = []ScopeAmendmentItem{item}
			fb.mu.Unlock()

			in := awaitIn(parent)
			in.TimeoutSeconds = 1
			_, out, err := r.awaitChildren(context.Background(), nil, in)
			if err != nil {
				t.Fatalf("awaitChildren: %v", err)
			}
			if out.Status == "amendment_pending" {
				t.Fatalf("released amendment_pending on a %s row — the strict predicate is not enforced", tc.name)
			}
		})
	}
}

// TestAwaitChildren_TwoPendingAmendments_DeterministicSelectionAndReArm pins
// the concurrent-amendment contract: with pending amendments on BOTH a slice-0
// and a slice-1 child, the first await releases on the SLICE-0 child (ascending
// slice index), deciding it and re-invoking releases on the slice-1 child's
// remaining amendment (the re-arm), and a third await no longer releases on
// amendment_pending.
func TestAwaitChildren_TwoPendingAmendments_DeterministicSelectionAndReArm(t *testing.T) {
	// Sequential (#5817): the third wait polls without releasing until a 1s tool-side timeout_seconds deadline.
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	// Seed slice 1 FIRST so plan_decomposed order does NOT coincide with slice
	// order — a positional implementation would pick b and fail here.
	stageB := seedChildWithSlice(fb, b, "running", "running", 1, nil)
	stageA := seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{b.String(), a.String()}, 0)

	amendA, amendB := uuid.New(), uuid.New()
	fb.mu.Lock()
	fb.decideFlipsListStatus = true
	fb.amendmentsByRun[a] = []ScopeAmendmentItem{{ID: amendA.String(), RunID: a.String(), StageID: stageA.String(), Status: "pending"}}
	fb.amendmentsByRun[b] = []ScopeAmendmentItem{{ID: amendB.String(), RunID: b.String(), StageID: stageB.String(), Status: "pending"}}
	fb.mu.Unlock()

	_, first, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("first await: %v", err)
	}
	if first.Status != "amendment_pending" || first.PendingAmendmentChildRunID != a.String() {
		t.Fatalf("first release = %q on %s, want amendment_pending on the SLICE-0 child %s",
			first.Status, first.PendingAmendmentChildRunID, a)
	}

	// Decide it through the real handler with the next_step's OWN arguments.
	if _, _, err := r.decideScopeAmendment(context.Background(), nil, DecideScopeAmendmentInput{
		RunID:       first.NextStep.Params["run_id"],
		AmendmentID: first.NextStep.Params["amendment_id"],
		Decision:    "approve",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}

	_, second, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("second await: %v", err)
	}
	if second.Status != "amendment_pending" || second.PendingAmendmentChildRunID != b.String() {
		t.Fatalf("second release = %q on %s, want the re-arm on slice-1 child %s",
			second.Status, second.PendingAmendmentChildRunID, b)
	}
	if _, _, err := r.decideScopeAmendment(context.Background(), nil, DecideScopeAmendmentInput{
		RunID:       second.NextStep.Params["run_id"],
		AmendmentID: second.NextStep.Params["amendment_id"],
		Decision:    "approve",
	}); err != nil {
		t.Fatalf("decide 2: %v", err)
	}

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, third, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("third await: %v", err)
	}
	if third.Status == "amendment_pending" {
		t.Fatalf("third await still released amendment_pending (%s) — the decisions did not clear the queue",
			third.PendingAmendmentChildRunID)
	}
}

// --- item 2 (#2695): the omitted-timeout 600s default ---

// TestClampAwaitChildrenTimeout pins the boundary set: a non-positive input
// resolves to the 600s default (NOT the shared 360s review default), a positive
// input clamps against effectiveAwaitCap, and long_wait unlocks 7200s.
func TestClampAwaitChildrenTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		n         int
		heartbeat bool
		longWait  bool
		want      int
	}{
		{0, false, false, 600},    // omitted → the 600s default
		{-5, false, false, 600},   // negative → the 600s default
		{1, false, false, 1},      // small positive passes through
		{600, false, false, 600},  // at the default cap
		{601, false, false, 600},  // over the 600s cap with no opt-in → clamped down
		{601, false, true, 601},   // long_wait raises the cap → passes through
		{7201, false, true, 7200}, // over the raised cap → clamped to 7200
		{7201, true, false, 7200}, // progressToken raises the cap likewise
	}
	for _, c := range cases {
		if got := clampAwaitChildrenTimeout(c.n, c.heartbeat, c.longWait); got != c.want {
			t.Errorf("clampAwaitChildrenTimeout(%d, heartbeat=%v, longWait=%v) = %d, want %d",
				c.n, c.heartbeat, c.longWait, got, c.want)
		}
	}
}

// TestAwaitChildren_OmittedTimeoutDefaultsTo600s checks the displayed default
// and the full virtual wait when timeout_seconds is omitted.
func TestAwaitChildren_OmittedTimeoutDefaultsTo600s(t *testing.T) {
	withVirtualAwaitResolver(t, func(t *testing.T, fb *fakeBackend, r *runResolver) {
		parent, a := uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "running", "running", 0, nil)
		seedPlanDecomposed(fb, parent, []string{a.String()}, 0)

		start := time.Now()
		_, out, err := r.awaitChildren(t.Context(), nil, AwaitChildrenInput{RunID: parent.String()})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "timeout" {
			t.Fatalf("status = %q, want timeout", out.Status)
		}
		if !strings.Contains(out.Message, "within 600s") {
			t.Errorf("timeout message = %q, want it to contain %q", out.Message, "within 600s")
		}
		if out.TimeoutCapSeconds != 600 {
			t.Errorf("timeout_cap_seconds = %d, want 600", out.TimeoutCapSeconds)
		}
		if elapsed != 600*time.Second {
			t.Errorf("virtual elapsed time = %v, want 600s", elapsed)
		}
	})
}

// --- item 1 (#2695): the fan-in marker beyond the first audit page ---

// TestAwaitChildren_IntegrationMarkerBeyondFirstAuditPage is the item-1 control.
// The slices_integrated marker that covers slice 0 sits AFTER 600 filler entries,
// i.e. beyond the endpoint's first 500-entry page. The old single unfiltered
// ListRunAudit{Limit:500} read never saw it and every await timed out; the
// category-filtered, paginated fan-in read finds it regardless of history length,
// so the dependent child releases children_dispatchable. The counterfactual
// (restore the single read, observe status "timeout") is recorded in the PR body.
func TestAwaitChildren_IntegrationMarkerBeyondFirstAuditPage(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	// Wave-0 child a succeeded; dependent child b parked at awaiting_host_dispatch
	// (run 'running', #1237) depending on slice 0.
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	// Bury the fan-in marker beyond the first 500-entry page.
	seedFillerAudit(fb, parent, 600)
	// THEN the slices_integrated entry that covers slice 0 (the newest entry).
	seedSlicesIntegrated(t, fb, parent, "fishhawk/consolidated", []string{a.String()})

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_dispatchable" {
		t.Fatalf("status = %q, want children_dispatchable — the integration marker beyond page one must still be found", out.Status)
	}
	if len(out.DispatchableChildRunIDs) != 1 || out.DispatchableChildRunIDs[0] != b.String() {
		t.Errorf("dispatchable = %v, want [%s]", out.DispatchableChildRunIDs, b)
	}
}

// TestAwaitChildren_MultiPageFanInWalkKeepsLastPage is the item-1 SUCCESS-branch
// control (#2695). TestAwaitChildren_IntegrationMarkerBeyondFirstAuditPage buries
// the marker after 600 stage_advanced fillers, but those are a DIFFERENT category:
// the category-filtered fan-in read of slices_integrated returns the single marker
// on page one, so lastFanInAuditPage's cursor-follow-and-keep-last-page loop never
// runs to a second page and its success branch is never exercised green. Here the
// fan-in CATEGORY itself has 501 entries: page one holds 500 markers covering
// nothing, page two holds the ONE covering marker (the newest). The walk must keep
// the LAST page, so dependent child b releases children_dispatchable. A regression
// returning the FIRST page instead (assigning `last` once, or breaking out early)
// would keep marker #500 — which covers nothing — and b would never release
// (status "timeout"). That counterfactual (return page one instead of the last
// page → observed "timeout") is recorded in the PR body.
func TestAwaitChildren_MultiPageFanInWalkKeepsLastPage(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	// 500 slices_integrated markers covering nothing relevant fill page one...
	seedFillerFanIn(t, fb, parent, 500)
	// ...and the 501st — newest, on page two — covers slice 0's child a.
	seedSlicesIntegrated(t, fb, parent, "fishhawk/consolidated", []string{a.String()})

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_dispatchable" {
		t.Fatalf("status = %q, want children_dispatchable — the covering marker on the LAST fan-in page must be kept, not page one's stale one", out.Status)
	}
	if len(out.DispatchableChildRunIDs) != 1 || out.DispatchableChildRunIDs[0] != b.String() {
		t.Errorf("dispatchable = %v, want [%s]", out.DispatchableChildRunIDs, b)
	}
}

// TestAwaitChildren_FanInHistoryExceedsPageCapFailsLoud pins binding condition 1's
// CAP-EXHAUSTION fault: an unbounded/pathological fan-in history (the endpoint
// keeps returning an advancing cursor) is a READ FAILURE naming its own cause —
// never a silently stale last-fetched page. Deleting the page-cap return reddens
// this (the walk would spin forever / hang the test).
func TestAwaitChildren_FanInHistoryExceedsPageCapFailsLoud(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	// A real decomposed parent: fanInChildrenStatus probes plan_decomposed FIRST
	// (approval condition C1) and only then walks the fan-in categories. The
	// plan_decomposed probe is a single read, so the never-ending cursor below
	// reaches only the fan-in walk this test pins.
	seedPlanDecomposed(fb, parent, []string{uuid.NewString()}, 0)
	fb.mu.Lock()
	fb.perRunAuditNeverEndByRun[parent] = true // advancing cursor that never terminates
	fb.mu.Unlock()

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err == nil {
		t.Fatalf("expected a loud read error on cap exhaustion, got status %q", out.Status)
	}
	if !strings.Contains(err.Error(), "read parent audit") || !strings.Contains(err.Error(), "page walk cap") {
		t.Errorf("error = %v, want a wrapped 'read parent audit' cap-exhaustion failure", err)
	}
	// It must be DISTINCT from the non-progressing-cursor diagnosis.
	if strings.Contains(err.Error(), "did not advance") {
		t.Errorf("cap-exhaustion error collapsed into the non-progressing-cursor message: %v", err)
	}
}

// TestAwaitChildren_FanInCursorNonProgressingFailsLoud pins binding condition 1's
// NON-PROGRESSING-CURSOR fault, kept DISTINCT from cap exhaustion: the endpoint
// hands back the SAME cursor it was given, which is detected as its own fault
// rather than spun on. Deleting the next==cursor guard reddens this (the walk
// would run to the cap and report the wrong cause).
func TestAwaitChildren_FanInCursorNonProgressingFailsLoud(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	// See the cap-exhaustion test: plan_decomposed is probed first (C1).
	seedPlanDecomposed(fb, parent, []string{uuid.NewString()}, 0)
	fb.mu.Lock()
	// A FIXED (non-advancing) next cursor on every page — the back-compat literal
	// branch returns it verbatim, so the walk sees next == the cursor it just sent.
	fb.perRunAuditNextByRun[parent] = "stuck-cursor"
	fb.mu.Unlock()

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err == nil {
		t.Fatalf("expected a loud read error on a non-progressing cursor, got status %q", out.Status)
	}
	if !strings.Contains(err.Error(), "read parent audit") || !strings.Contains(err.Error(), "did not advance") {
		t.Errorf("error = %v, want a wrapped 'read parent audit' non-progressing-cursor failure", err)
	}
	// It must be DISTINCT from the cap-exhaustion diagnosis.
	if strings.Contains(err.Error(), "page walk cap") {
		t.Errorf("non-progressing error collapsed into the cap-exhaustion message: %v", err)
	}
}

// TestAwaitChildren_NotDecomposedErrors pins the caller-error branch.
func TestAwaitChildren_NotDecomposedErrors(t *testing.T) {
	t.Parallel()
	_, r := newAwaitResolver(t)
	if _, _, err := r.awaitChildren(context.Background(), nil, awaitIn(uuid.New())); err == nil {
		t.Fatal("expected an error for a run with no plan_decomposed entry")
	}
	if _, _, err := r.awaitChildren(context.Background(), nil, AwaitChildrenInput{RunID: "nope"}); err == nil {
		t.Fatal("expected an error for a non-UUID run_id")
	}
}

// TestAwaitChildrenDispatchableIsPure exercises the release predicate directly
// across its branches, including the not-minted fail-closed case wavecoverage
// owns. It keys on ImplementStageState, NOT the run-level State: the parked
// children r1/r2 carry run state 'running' (the RuleChildrenDispatch reality,
// #1237) with their implement stage at awaiting_host_dispatch, so a predicate
// that read the run state would find NONE dispatchable and this would fail.
func TestAwaitChildrenDispatchableIsPure(t *testing.T) {
	t.Parallel()
	cs := &ChildrenStatus{
		Children: []ChildStatus{
			{RunID: "r0", SliceIndex: 0, State: "succeeded", ImplementStageState: "succeeded"},
			{RunID: "r1", SliceIndex: 1, State: "running", ImplementStageState: "awaiting_host_dispatch", DependsOn: []int{0}},
			{RunID: "r2", SliceIndex: 2, State: "running", ImplementStageState: "awaiting_host_dispatch", DependsOn: []int{5}}, // not minted
			{RunID: "r3", SliceIndex: 3, State: "running", ImplementStageState: "running"},                                     // in flight
		},
		IntegratedChildRunIDs: []string{"r0"},
	}
	got := awaitChildrenDispatchable(cs)
	if len(got) != 1 || got[0] != "r1" {
		t.Fatalf("dispatchable = %v, want [r1] (r2's dependency slice is not minted; r3's stage is in flight)", got)
	}
	cs.IntegratedChildRunIDs = nil
	if got := awaitChildrenDispatchable(cs); len(got) != 0 {
		t.Errorf("dispatchable with NO integration = %v, want none", got)
	}
}

// TestAwaitChildrenDispatchable_SkipsQueuedChildWithLiveWaiter (#3969): a
// child queued for a local concurrency slot whose waiter is LIVE is not
// announced, because that waiter spawns it on admission; announcing it would
// spin the run_children/await_children loop. A queued child whose waiter is
// stale (waiter_live false) and a child with no concurrency block are both
// announced, so the exclusion keys on liveness, not on queued status.
func TestAwaitChildrenDispatchable_SkipsQueuedChildWithLiveWaiter(t *testing.T) {
	t.Parallel()
	live, stale := true, false
	queued := func(l *bool) Stage {
		return Stage{Type: "implement", State: "awaiting_host_dispatch", Concurrency: &StageConcurrency{
			Status: concurrencyStatusAwaitingSlot, Group: "local-implement:h1", Limit: 1, Position: 1, WaiterLive: l,
		}}
	}
	cs := &ChildrenStatus{
		Children: []ChildStatus{
			{RunID: "r0", SliceIndex: 0, State: "running", ImplementStageState: "awaiting_host_dispatch"},
			{RunID: "r1", SliceIndex: 1, State: "running", ImplementStageState: "awaiting_host_dispatch"},
			{RunID: "r2", SliceIndex: 2, State: "running", ImplementStageState: "awaiting_host_dispatch"},
		},
		implementStages: map[string]Stage{
			"r0": queued(&live),
			"r1": queued(&stale),
			"r2": {Type: "implement", State: "awaiting_host_dispatch"},
		},
	}
	got := awaitChildrenDispatchable(cs)
	if len(got) != 2 || got[0] != "r1" || got[1] != "r2" {
		t.Fatalf("dispatchable = %v, want [r1 r2] (r0 is queued with a live waiter; r1's waiter is stale; r2 has no slot row)", got)
	}
	for _, tc := range []struct {
		c    *StageConcurrency
		want bool
	}{
		{nil, false},
		{&StageConcurrency{Status: concurrencyStatusAwaitingSlot}, false}, // waiter_live absent
		{&StageConcurrency{Status: "holding", WaiterLive: &live}, false},
		{queued(&stale).Concurrency, false},
		{queued(&live).Concurrency, true},
	} {
		if got := childQueuedWithLiveWaiter(tc.c); got != tc.want {
			t.Errorf("childQueuedWithLiveWaiter(%+v) = %v, want %v", tc.c, got, tc.want)
		}
	}
}

// --- #4080: coverage-aware releases ---

// seedParentImplementStage seeds the decomposed parent's implement stage at
// state, so the integration_pending arm can read whether the parent is still
// awaiting_children (approval condition C4) and the C3 arm whether it already
// succeeded.
func seedParentImplementStage(fb *fakeBackend, parent uuid.UUID, state string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.stagesByRun[parent] = []Stage{
		{ID: uuid.NewString(), RunID: parent.String(), Sequence: 1, Type: "plan", State: "succeeded"},
		{ID: uuid.NewString(), RunID: parent.String(), Sequence: 2, Type: "implement", State: state},
	}
}

// seedParentSliceIntegration seeds the decomposed parent's single-run GET with
// a capabilities.slice_integration block (#4165) — the server gate's own
// predicate the await's C3 arm keys on. nil seeds a block WITHOUT the key (an
// older backend).
func seedParentSliceIntegration(fb *fakeBackend, parent uuid.UUID, si *runSliceIntegration) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.getRunByID[parent] = Run{
		ID: parent.String(), Repo: "x/y", State: "running",
		Capabilities: &runCapabilities{ProductFeedbackProviders: []string{}, SliceIntegration: si},
	}
}

// TestAwaitChildren_SliceIntegrationReadOnlyOnUncoveredArm pins the cost
// claim: the parent's single-run GET (capabilities.slice_integration) is read
// ONLY inside the not-integrated all-terminal arm. A fully integrated fan-out
// releases children_settled without it.
func TestAwaitChildren_SliceIntegrationReadOnlyOnUncoveredArm(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	kids := seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "awaiting_children")
	ids := make([]string, len(kids))
	for i, k := range kids {
		ids[i] = k.String()
	}
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", ids)

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_settled" {
		t.Fatalf("status = %q, want children_settled", out.Status)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if n := fb.getRunCalledByID[parent]; n != 0 {
		t.Errorf("parent GET /v0/runs/{id} reads = %d, want 0 on a fully integrated release", n)
	}
}

// TestAwaitChildren_ParentReadsFailClosed pins the direction of the two parent
// reads the C3 arm takes (#4165, #4220): a failed parent stage list or a parent
// with no implement stage reads "" (never "succeeded"), and the parent GET is a
// three-way split — a read error returns a non-nil error, an absent
// slice_integration key on a successful read returns (nil, nil), and a present
// key is authoritative. A read error is therefore never the absent key.
func TestAwaitChildren_ParentReadsFailClosed(t *testing.T) {
	t.Parallel()
	t.Run("stage list error reads empty state", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedParentImplementStage(fb, parent, "succeeded")
		fb.mu.Lock()
		fb.stagesStatusByRun[parent] = 500
		fb.mu.Unlock()
		if got := r.parentImplementStageState(context.Background(), parent); got != "" {
			t.Errorf("parentImplementStageState = %q, want \"\" on a read error", got)
		}
	})
	t.Run("no implement stage reads empty state", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		fb.mu.Lock()
		fb.stagesByRun[parent] = []Stage{{ID: uuid.NewString(), RunID: parent.String(), Sequence: 1, Type: "plan", State: "succeeded"}}
		fb.mu.Unlock()
		if got := r.parentImplementStageState(context.Background(), parent); got != "" {
			t.Errorf("parentImplementStageState = %q, want \"\" with no implement stage", got)
		}
	})
	t.Run("parent GET error returns an error, not an absent key", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: false, Reason: "GitHub not configured"})
		fb.mu.Lock()
		fb.getStatusByID[parent] = 500
		fb.mu.Unlock()
		got, err := r.parentSliceIntegration(context.Background(), parent)
		if err == nil {
			t.Fatalf("parentSliceIntegration err = nil (authority %+v), want a non-nil error on a read failure", got)
		}
		if got != nil {
			t.Errorf("parentSliceIntegration authority = %+v, want nil alongside the error", got)
		}
	})
	t.Run("parent GET success without the key returns nil, nil", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedParentSliceIntegration(fb, parent, nil)
		got, err := r.parentSliceIntegration(context.Background(), parent)
		if err != nil {
			t.Fatalf("parentSliceIntegration err = %v, want nil on a successful read with an absent key", err)
		}
		if got != nil {
			t.Errorf("parentSliceIntegration authority = %+v, want nil for an absent key", got)
		}
	})
	t.Run("parent GET success with the key is authoritative", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})
		got, err := r.parentSliceIntegration(context.Background(), parent)
		if err != nil {
			t.Fatalf("parentSliceIntegration err = %v, want nil", err)
		}
		if got == nil || !got.Available {
			t.Errorf("parentSliceIntegration authority = %+v, want the present key {available:true}", got)
		}
	})
	t.Run("authority available + no record + UNREADABLE parent stage -> integration_pending, not the wedge", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})
		fb.mu.Lock()
		fb.stagesStatusByRun[parent] = 500
		fb.mu.Unlock()
		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" || strings.Contains(out.Message, "integrate-wave") {
			t.Errorf("status = %q message %q, want the ordinary integration_pending (an unreadable parent stage is not the lost-record wedge)", out.Status, out.Message)
		}
	})
}

// seedWedgeWithUnreadableParent builds the #4165 lost-record wedge BY
// CONSTRUCTION — four succeeded children, the parent's implement stage
// succeeded, NO slices_integrated record, and a seeded
// capabilities.slice_integration {available:true} that a failed parent GET
// makes unreachable (500). Under the pre-#4220 nil-on-error read this snapshot
// took the C3 inference (!fanInRecorded && parent implement succeeded) and
// released children_settled.
func seedWedgeWithUnreadableParent(fb *fakeBackend, parent uuid.UUID) {
	seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "succeeded")
	seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})
	fb.mu.Lock()
	fb.getStatusByID[parent] = 500
	fb.mu.Unlock()
}

// TestAwaitChildren_ParentGETErrorOnWedgeNeverSettles is the #4220 done-means: a
// failed read of the parent's capabilities must not be read as an absent key.
// On the lost-record wedge the wait keeps polling (re-reading the parent each
// tick) and surfaces the resumable timeout — never children_settled.
func TestAwaitChildren_ParentGETErrorOnWedgeNeverSettles(t *testing.T) {
	// Sequential (#5817): needs >= 2 parent reads on later poll ticks before a 1s tool-side timeout_seconds deadline.
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	seedWedgeWithUnreadableParent(fb, parent)

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status == "children_settled" {
		t.Fatalf("status = children_settled (message %q): a failed parent GET fell back to the C3 inference on the lost-record wedge", out.Message)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout (the wait fails closed on an unreadable parent)", out.Status)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if n := fb.getRunCalledByID[parent]; n < 2 {
		t.Errorf("parent GET reads = %d, want >= 2 (the arm must re-read on a later tick, not release on the first)", n)
	}
}

// TestAwaitChildrenEvaluate_ParentGETErrorHoldsThenRecovers pins the
// evaluate-level contract directly: an unreadable parent keeps polling
// (zero output, done=false, NO error — a transient blip must not abort the
// tool call), and once the read recovers the same snapshot releases the
// correct #4165 integration_pending naming the integrate-wave recovery.
func TestAwaitChildrenEvaluate_ParentGETErrorHoldsThenRecovers(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	seedWedgeWithUnreadableParent(fb, parent)

	out, done, err := r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
	if err != nil {
		t.Fatalf("awaitChildrenEvaluate err = %v, want nil (a failed parent GET holds, it does not abort)", err)
	}
	if done {
		t.Fatalf("awaitChildrenEvaluate released %q (message %q) on an unreadable parent, want done=false", out.Status, out.Message)
	}
	if out.Status != "" {
		t.Errorf("out = %+v, want the zero output while holding", out)
	}

	fb.mu.Lock()
	delete(fb.getStatusByID, parent)
	fb.mu.Unlock()

	out, done, err = r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
	if err != nil {
		t.Fatalf("awaitChildrenEvaluate after recovery: %v", err)
	}
	if !done || out.Status != "integration_pending" {
		t.Fatalf("after recovery: done=%v status=%q, want a released integration_pending", done, out.Status)
	}
	if want := "/v0/runs/" + parent.String() + "/integrate-wave"; !strings.Contains(out.Message, want) {
		t.Errorf("message %q must name the recovery %q", out.Message, want)
	}
}

// seedLostRecordRace builds the #5222 read-order race BY CONSTRUCTION: four
// succeeded children, authority available, NO slices_integrated record and the
// parent's implement stage still awaiting_children — then a settle that lands
// strictly AFTER the snapshot's audit read (on the first stage read of child
// kids[0], which the snapshot's per-child enrichment issues after its audit
// reads) and BEFORE the parent stage read. It mirrors every settle path's
// order: append the covering slices_integrated, THEN stamp the stage
// succeeded. Without the re-read, the evaluate pairs the stale no-record
// snapshot with the succeeded stage and names the integrate-wave recovery for
// a record that already exists.
func seedLostRecordRace(t *testing.T, fb *fakeBackend, parent uuid.UUID) []uuid.UUID {
	t.Helper()
	kids := seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "awaiting_children")
	seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})
	ids := make([]string, len(kids))
	for i, k := range kids {
		ids[i] = k.String()
	}
	payload := slicesIntegratedPayloadMap(t, "fishhawk/run-"+parent.String(), ids)
	landed := false
	fb.mu.Lock()
	defer fb.mu.Unlock()
	// stagesFlip runs under fb.mu, so it mutates the maps directly.
	fb.stagesFlip = func(id uuid.UUID, _ int) {
		if id != kids[0] || landed {
			return
		}
		landed = true
		fb.perRunAuditByRun[parent] = append(fb.perRunAuditByRun[parent], AuditEntry{
			ID:       uuid.NewString(),
			Sequence: int64(len(fb.perRunAuditByRun[parent]) + 1),
			RunID:    parent.String(),
			Category: "slices_integrated",
			Payload:  payload,
		})
		for i := range fb.stagesByRun[parent] {
			if fb.stagesByRun[parent][i].Type == "implement" {
				fb.stagesByRun[parent][i].State = "succeeded"
			}
		}
	}
	return kids
}

// TestAwaitChildren_LostRecordRace_ReReadBeforeNamingIntegrateWave is the
// #5222 gap-3 done-means: a settle landing between the snapshot read and the
// parent stage read must not release integration_pending naming the
// integrate-wave recovery. The re-read keeps polling on the race, so
// children_settled is released on the NEXT tick (approval condition G4): the
// test drives two evaluate calls and the real poll loop, never one return.
func TestAwaitChildren_LostRecordRace_ReReadBeforeNamingIntegrateWave(t *testing.T) {
	// Sequential (#5817): its poll-loop subtest must reach a later tick before awaitIn's 2s tool-side timeout_seconds deadline.
	t.Run("evaluate keeps polling on the race, then settles on the next tick", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedLostRecordRace(t, fb, parent)

		out, done, err := r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
		if err != nil {
			t.Fatalf("first evaluate: %v", err)
		}
		if done {
			t.Fatalf("first evaluate released %q (message %q), want keep-polling: the covering record landed before the parent stage read", out.Status, out.Message)
		}
		out, done, err = r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
		if err != nil {
			t.Fatalf("second evaluate: %v", err)
		}
		if !done || out.Status != "children_settled" {
			t.Fatalf("second evaluate: done=%v status=%q (message %q), want children_settled", done, out.Status, out.Message)
		}
	})
	t.Run("the poll loop releases children_settled, never the integrate-wave recovery", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedLostRecordRace(t, fb, parent)

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q (message %q), want children_settled", out.Status, out.Message)
		}
		if strings.Contains(out.Message, "integrate-wave") {
			t.Errorf("message %q names the integrate-wave recovery for a record that landed", out.Message)
		}
	})
}

// TestAwaitChildren_LostRecordReReadFailureNeverNamesIntegrateWave pins the
// re-read failure mode by OUTCOME: on a genuine lost-record wedge, a failed
// re-read (the parent's audit answers 500 after the parent stage read) keeps
// polling with no error and no release — never the integrate-wave recovery on
// the stale snapshot — and once the read recovers the same wedge releases
// integration_pending naming integrate-wave. The ferr != nil disjunct alone is
// MASKED here (a nil fresh snapshot already fails fanInRecordLost), so this
// test is the counterfactual vehicle for the re-read as a whole.
func TestAwaitChildren_LostRecordReReadFailureNeverNamesIntegrateWave(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "succeeded")
	seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})
	failed := false
	fb.mu.Lock()
	fb.stagesFlip = func(id uuid.UUID, _ int) {
		if id != parent || failed {
			return
		}
		failed = true
		fb.perRunAuditStatus = http.StatusInternalServerError
	}
	fb.mu.Unlock()

	out, done, err := r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
	if err != nil {
		t.Fatalf("evaluate err = %v, want nil (a failed re-read holds, it does not abort)", err)
	}
	if done {
		t.Fatalf("evaluate released %q (message %q) on a failed re-read, want keep-polling", out.Status, out.Message)
	}
	if out.Status != "" {
		t.Errorf("out = %+v, want the zero output while holding", out)
	}

	fb.mu.Lock()
	fb.perRunAuditStatus = http.StatusOK
	fb.mu.Unlock()

	out, done, err = r.awaitChildrenEvaluate(context.Background(), parent, time.Now(), false, 600)
	if err != nil {
		t.Fatalf("evaluate after recovery: %v", err)
	}
	if !done || out.Status != "integration_pending" {
		t.Fatalf("after recovery: done=%v status=%q, want integration_pending", done, out.Status)
	}
	if want := "/v0/runs/" + parent.String() + "/integrate-wave"; !strings.Contains(out.Message, want) {
		t.Errorf("message %q must name the recovery %q on a genuine wedge", out.Message, want)
	}
}

// TestAwaitChildrenNoAuthorityOutput_EmptyReason pins the defensive arm for an
// authority block that says unavailable without a reason: the message still
// states the stand-down and never renders an empty parenthetical.
func TestAwaitChildrenNoAuthorityOutput_EmptyReason(t *testing.T) {
	t.Parallel()
	parent := uuid.New()
	cs := &ChildrenStatus{Total: 1}
	out := awaitChildrenNoAuthorityOutput(AwaitChildrenOutput{}, parent, cs, "awaiting_children", &runSliceIntegration{Available: false})
	if !strings.Contains(out.Message, "(unspecified)") || strings.Contains(out.Message, "()") {
		t.Errorf("message %q must name an unspecified reason", out.Message)
	}
}

// seedFanInEntry appends a fan-in audit entry of category to the parent. The
// payload is a DECODER struct (sliceHeadMissingPayload, …) marshalled through
// encoding/json, so its keys come from the decoder's own json tags — which the
// payload-key-tie tests separately bind to the real emitters on disk. No test
// hand-writes a key that could agree with a wrong decoder.
func seedFanInEntry(t *testing.T, fb *fakeBackend, parent uuid.UUID, category string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", category, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("re-decode %s payload: %v", category, err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	seq := int64(len(fb.perRunAuditByRun[parent]) + 1)
	fb.perRunAuditByRun[parent] = append(fb.perRunAuditByRun[parent], AuditEntry{
		ID:       uuid.NewString(),
		Sequence: seq,
		RunID:    parent.String(),
		Category: category,
		Payload:  m,
	})
}

// seedFourSucceeded seeds a decomposed parent with four SUCCEEDED, terminal
// children at slices 0..3.
func seedFourSucceeded(fb *fakeBackend, parent uuid.UUID) []uuid.UUID {
	kids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	ids := make([]string, len(kids))
	for i, k := range kids {
		seedChildWithSlice(fb, k, "succeeded", "succeeded", i, nil)
		ids[i] = k.String()
	}
	seedPlanDecomposed(fb, parent, ids, 0)
	return kids
}

// TestAwaitChildren_FourSucceededThreeIntegrated_IntegrationPendingNotSettled is
// the DONE-MEANS test (#4080). All four children are succeeded and terminal, so
// the pre-change awaitChildrenAllSettled arm WOULD release children_settled; the
// newest slices_integrated names only three. The verb must release
// integration_pending naming the fourth, with next_step consolidate (the parent
// is still awaiting_children, C4), and only release children_settled once an
// entry covering all four lands.
func TestAwaitChildren_FourSucceededThreeIntegrated_IntegrationPendingNotSettled(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	kids := seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "awaiting_children")
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", []string{kids[0].String(), kids[1].String(), kids[2].String()})

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "integration_pending" {
		t.Fatalf("status = %q, want integration_pending — 3 of 4 slices integrated must NOT read as settled", out.Status)
	}
	if len(out.UnintegratedChildRunIDs) != 1 || out.UnintegratedChildRunIDs[0] != kids[3].String() {
		t.Errorf("unintegrated_child_run_ids = %v, want [%s]", out.UnintegratedChildRunIDs, kids[3])
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_consolidate_slices" || out.NextStep.Params["run_id"] != parent.String() {
		t.Errorf("next_step = %+v, want fishhawk_consolidate_slices on the parent", out.NextStep)
	}
	if !strings.Contains(out.Message, kids[3].String()) || !strings.Contains(out.Message, "Acceptance and review must wait") {
		t.Errorf("message %q must name the uncovered child and hold acceptance/review", out.Message)
	}
	if out.Children == nil || out.Children.IntegrationPhase != integrationPhaseReadyToIntegrate {
		t.Errorf("children.integration_phase = %+v, want ready_to_integrate", out.Children)
	}

	// A covering entry lands: the SAME absolute predicate now releases settled.
	all := []string{kids[0].String(), kids[1].String(), kids[2].String(), kids[3].String()}
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", all)
	_, out2, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren (covered): %v", err)
	}
	if out2.Status != "children_settled" {
		t.Fatalf("status after full coverage = %q, want children_settled", out2.Status)
	}
	if out2.NextStep == nil || out2.NextStep.Action != "fishhawk_consolidate_slices" {
		t.Errorf("settled next_step = %+v, want fishhawk_consolidate_slices", out2.NextStep)
	}
}

// TestAwaitChildren_IntegrationPending_ParentAdvanced (approval condition C4):
// once the parent's implement stage has LEFT awaiting_children,
// fishhawk_consolidate_slices answers 409 not_awaiting_children, so
// integration_pending must not point there. next_step reads the uncovered
// child and the message names the real recovery (re-drive or resume it). An
// UNREADABLE parent stage takes the same non-consolidate arm.
func TestAwaitChildren_IntegrationPending_ParentAdvanced(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		parentState string // "" = no parent stage seeded (unreadable)
		wantInMsg   string
	}{
		{"parent implement succeeded", "succeeded", "implement stage is succeeded"},
		{"parent implement failed", "failed", "implement stage is failed"},
		{"parent stage unreadable", "", "implement stage is unreadable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, r := newAwaitResolver(t)
			parent := uuid.New()
			kids := seedFourSucceeded(fb, parent)
			if c.parentState != "" {
				seedParentImplementStage(fb, parent, c.parentState)
			}
			seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", []string{kids[0].String(), kids[1].String(), kids[2].String()})

			_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
			if err != nil {
				t.Fatalf("awaitChildren: %v", err)
			}
			if out.Status != "integration_pending" {
				t.Fatalf("status = %q, want integration_pending", out.Status)
			}
			if out.NextStep == nil || out.NextStep.Action == "fishhawk_consolidate_slices" {
				t.Fatalf("next_step = %+v — must NOT be fishhawk_consolidate_slices for an advanced parent (409 not_awaiting_children)", out.NextStep)
			}
			if out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != kids[3].String() {
				t.Errorf("next_step = %+v, want fishhawk_get_run_status on the uncovered child %s", out.NextStep, kids[3])
			}
			for _, want := range []string{"re-drive or resume the uncovered child", "409 not_awaiting_children", c.wantInMsg, kids[3].String()} {
				if !strings.Contains(out.Message, want) {
					t.Errorf("message %q missing %q", out.Message, want)
				}
			}
		})
	}
}

// TestAwaitChildren_NoIntegrationAuthority_FallsBackToSettled (approval
// condition C3): on a deployment with no slice-integration authority the
// server writes NO fan-in record and advances the parent anyway. Requiring
// coverage there would wedge the parent forever, so — exactly where the server
// gate stands down — the verb falls back to the pre-#4080 settled release. The
// negative arm pins that the fallback needs the parent's implement stage to
// have SUCCEEDED: with the parent still awaiting_children the same no-record
// snapshot is integration_pending (the fan-in simply has not run yet).
func TestAwaitChildren_NoIntegrationAuthority_FallsBackToSettled(t *testing.T) {
	t.Parallel()
	t.Run("no record + parent implement succeeded -> settled", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q, want children_settled (no integration authority — nothing to require)", out.Status)
		}
		if !strings.Contains(out.Message, "no slice-integration authority") {
			t.Errorf("message %q must say the deployment has no slice-integration authority", out.Message)
		}
		// run 671e7f41 low (a): the parent's implement stage already left
		// awaiting_children, so fishhawk_consolidate_slices would answer 409
		// not_awaiting_children — next_step reads the PARENT's status instead.
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != parent.String() {
			t.Errorf("next_step = %+v, want fishhawk_get_run_status on the parent %s", out.NextStep, parent)
		}
	})
	t.Run("capabilities block WITHOUT slice_integration + no record + parent succeeded -> settled via inference", func(t *testing.T) {
		// #4220: a SUCCESSFUL parent GET whose capabilities block omits the key
		// is an older backend — undecidable, so the inference applies. It is the
		// (nil, nil) counterpart to a failed GET, which waits instead.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")
		seedParentSliceIntegration(fb, parent, nil)

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q, want children_settled via the inference on an absent key", out.Status)
		}
		if !strings.Contains(out.Message, "No slices_integrated record exists although") {
			t.Errorf("message %q must carry the inference text, not a server reason", out.Message)
		}
	})
	t.Run("authority unavailable + parent awaiting_children -> settled with consolidate", func(t *testing.T) {
		// #4165: the server's own predicate says no authority. Under the
		// inference alone a parent still awaiting_children would release
		// integration_pending; only the authority signal settles it, and
		// consolidate is the right step because it graceful-skips and resolves
		// an awaiting_children parent.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "awaiting_children")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: false, Reason: "GitHub not configured"})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q, want children_settled (the server reports no integration authority)", out.Status)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_consolidate_slices" || out.NextStep.Params["run_id"] != parent.String() {
			t.Errorf("next_step = %+v, want fishhawk_consolidate_slices on the awaiting_children parent", out.NextStep)
		}
		if !strings.Contains(out.Message, "GitHub not configured") {
			t.Errorf("message %q must name the server's reason", out.Message)
		}
	})
	t.Run("authority unavailable + PARTIAL record + parent succeeded -> settled", func(t *testing.T) {
		// A partial record would keep the inference's hold; the server gate
		// stands down on the predicate alone, so the await must too.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		kids := seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")
		seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", []string{kids[0].String()})
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: false, Reason: "run has no installation_id"})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q, want children_settled", out.Status)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != parent.String() {
			t.Errorf("next_step = %+v, want fishhawk_get_run_status on the advanced parent", out.NextStep)
		}
		if !strings.Contains(out.Message, "run has no installation_id") {
			t.Errorf("message %q must name the server's reason", out.Message)
		}
	})
	t.Run("authority AVAILABLE + no record + parent succeeded -> integration_pending naming integrate-wave", func(t *testing.T) {
		// #4165 wedge: this snapshot IS the inference's positive case, so
		// without the authority signal it would release children_settled while
		// the server refuses acceptance 409 acceptance_integration_incomplete.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" {
			t.Fatalf("status = %q, want integration_pending (authority present, record lost)", out.Status)
		}
		if len(out.UnintegratedChildRunIDs) != 4 {
			t.Errorf("unintegrated_child_run_ids = %v, want all four", out.UnintegratedChildRunIDs)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != parent.String() {
			t.Errorf("next_step = %+v, want fishhawk_get_run_status on the parent", out.NextStep)
		}
		for _, want := range []string{"/v0/runs/" + parent.String() + "/integrate-wave", "409 acceptance_integration_incomplete", "not_awaiting_children", "re-invoke fishhawk_await_children"} {
			if !strings.Contains(out.Message, want) {
				t.Errorf("message %q missing %q", out.Message, want)
			}
		}
	})
	t.Run("authority AVAILABLE + no record + parent awaiting_children -> integration_pending with consolidate", func(t *testing.T) {
		// The fan-in simply has not run yet: the ordinary pending release, not
		// the lost-record wedge.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "awaiting_children")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" || out.NextStep == nil || out.NextStep.Action != "fishhawk_consolidate_slices" {
			t.Fatalf("status = %q next_step = %+v, want integration_pending with fishhawk_consolidate_slices", out.Status, out.NextStep)
		}
		if strings.Contains(out.Message, "integrate-wave") {
			t.Errorf("message %q must not name the lost-record recovery before the fan-in ran", out.Message)
		}
	})
	t.Run("multi-implement-stage parent reads the NEWEST implement stage", func(t *testing.T) {
		// A retried parent carries two implement stages. resolveStage would
		// error on the ambiguity, the state would read "", and the nil-authority
		// inference would refuse to fire (integration_pending). Selecting the
		// newest by Sequence reads succeeded and takes the C3 fallback.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		fb.mu.Lock()
		fb.stagesByRun[parent] = []Stage{
			{ID: uuid.NewString(), RunID: parent.String(), Sequence: 1, Type: "plan", State: "succeeded"},
			{ID: uuid.NewString(), RunID: parent.String(), Sequence: 2, Type: "implement", State: "failed"},
			{ID: uuid.NewString(), RunID: parent.String(), Sequence: 4, Type: "implement", State: "succeeded"},
		}
		fb.mu.Unlock()

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_settled" {
			t.Fatalf("status = %q, want children_settled (newest implement stage succeeded)", out.Status)
		}
	})
	t.Run("C1: authority unavailable + failed child blocking a dependent -> child_failed", func(t *testing.T) {
		// #4178's child_failed arm runs BEFORE the all-terminal arm that hosts
		// C3, so a no-authority parent with a failed slice and a parked
		// dependent still releases child_failed — never children_settled.
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
		seedChildWithSlice(fb, b, "pending", "awaiting_host_dispatch", 1, []int{0})
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
		seedParentImplementStage(fb, parent, "awaiting_children")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: false, Reason: "GitHub not configured"})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_failed" {
			t.Fatalf("status = %q, want child_failed (#4178 precedes the C3 fallback)", out.Status)
		}
		if len(out.FailedChildRunIDs) != 1 || out.FailedChildRunIDs[0] != a.String() {
			t.Errorf("failed_child_run_ids = %v, want [%s]", out.FailedChildRunIDs, a)
		}
	})
	t.Run("C1: authority unavailable + all terminal with a failed child -> children_failed", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
		seedChildWithSlice(fb, b, "failed", "failed", 1, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
		seedParentImplementStage(fb, parent, "succeeded")
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: false, Reason: "GitHub not configured"})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_failed" {
			t.Fatalf("status = %q, want children_failed (a failed child is never settled by C3)", out.Status)
		}
	})
	t.Run("no record + parent still awaiting_children -> integration_pending", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "awaiting_children")

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" {
			t.Fatalf("status = %q, want integration_pending", out.Status)
		}
		if len(out.UnintegratedChildRunIDs) != 4 {
			t.Errorf("unintegrated_child_run_ids = %v, want all four", out.UnintegratedChildRunIDs)
		}
	})
	t.Run("PARTIAL record + parent implement succeeded -> integration_pending", func(t *testing.T) {
		// A record exists, so integration authority demonstrably exists: the
		// fallback must not fire on an advanced parent with partial coverage.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		kids := seedFourSucceeded(fb, parent)
		seedParentImplementStage(fb, parent, "succeeded")
		seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", []string{kids[0].String()})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" {
			t.Fatalf("status = %q, want integration_pending", out.Status)
		}
	})
}

// seedTwoWaveLostFinalRecord builds the #4221 wedge BY CONSTRUCTION: a
// two-wave fan-out (child a at slice 0, child b at slice 1 depending on slice
// 0), both succeeded, the parent's implement stage succeeded, and only the
// wave-0 slices_integrated (covering a) survives — the FINAL record covering
// b was lost. It returns a and b.
func seedTwoWaveLostFinalRecord(t *testing.T, fb *fakeBackend, parent uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	a, b := uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "succeeded", "succeeded", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-"+parent.String(), []string{a.String()})
	seedParentImplementStage(fb, parent, "succeeded")
	return a, b
}

// TestAwaitChildren_LostFinalRecordMultiWave_NamesIntegrateWave is the #4221
// done-means: in a two-wave fan-out whose FINAL slices_integrated append was
// lost (only the wave-0 record survives), with authority present and the
// parent's implement stage succeeded, the verb must name the integrate-wave
// recovery on the PARENT — not advise re-driving child b, which already
// succeeded. MECHANISM: the surviving wave-0 record sets fanInRecorded, so the
// pre-#4221 !fanInRecorded conjunct sent this snapshot to the generic
// integration_pending arm (next_step on b, "re-drive or resume").
func TestAwaitChildren_LostFinalRecordMultiWave_NamesIntegrateWave(t *testing.T) {
	t.Parallel()
	t.Run("authority available -> integrate-wave on the parent", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		_, b := seedTwoWaveLostFinalRecord(t, fb, parent)
		seedParentSliceIntegration(fb, parent, &runSliceIntegration{Available: true})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" {
			t.Fatalf("status = %q, want integration_pending", out.Status)
		}
		if len(out.UnintegratedChildRunIDs) != 1 || out.UnintegratedChildRunIDs[0] != b.String() {
			t.Errorf("unintegrated_child_run_ids = %v, want [%s]", out.UnintegratedChildRunIDs, b)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != parent.String() {
			t.Errorf("next_step = %+v, want fishhawk_get_run_status on the PARENT %s (not the already-succeeded child %s)", out.NextStep, parent, b)
		}
		for _, want := range []string{"/v0/runs/" + parent.String() + "/integrate-wave", "409 acceptance_integration_incomplete", "not_awaiting_children", b.String(), "re-invoke fishhawk_await_children", "final"} {
			if !strings.Contains(out.Message, want) {
				t.Errorf("message %q missing %q", out.Message, want)
			}
		}
		if strings.Contains(out.Message, "re-drive") {
			t.Errorf("message %q must not advise a re-drive: child %s already succeeded", out.Message, b)
		}
	})
	t.Run("nil authority (older backend) keeps the generic re-drive arm", func(t *testing.T) {
		// The generalisation still needs a POSITIVE authority signal: the same
		// snapshot without capabilities.slice_integration is not the wedge.
		fb, r := newAwaitResolver(t)
		parent := uuid.New()
		_, b := seedTwoWaveLostFinalRecord(t, fb, parent)

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_pending" {
			t.Fatalf("status = %q, want integration_pending", out.Status)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != b.String() {
			t.Errorf("next_step = %+v, want the generic arm's fishhawk_get_run_status on the uncovered child %s", out.NextStep, b)
		}
		if !strings.Contains(out.Message, "re-drive or resume the uncovered child") || strings.Contains(out.Message, "integrate-wave") {
			t.Errorf("message %q, want the generic re-drive advice without integrate-wave", out.Message)
		}
	})
}

// TestAwaitChildren_IntegrationFailed_PerCause pins one release per fan-in
// failure cause (#4080). MECHANISM: every child is succeeded, so without the
// failure arm the snapshot would release integration_pending — a different
// status this test catches. Each asserts the cause, the failing child, and
// next_step fishhawk_list_audit category=<cause>.
func TestAwaitChildren_IntegrationFailed_PerCause(t *testing.T) {
	t.Parallel()
	type tc struct {
		name      string
		category  string
		payload   func(kids []uuid.UUID) any
		wantChild func(kids []uuid.UUID) string
		wantInMsg []string
		wantNotIn []string
	}
	cases := []tc{
		{
			name:     "slice_head_missing names the child, slice and detail",
			category: auditCategorySliceHeadMissing,
			payload: func(kids []uuid.UUID) any {
				return sliceHeadMissingPayload{ChildRunID: kids[2].String(), SliceIndex: intPtr(2), Branch: "fishhawk/run-p/slice-2", Detail: "ref not found"}
			},
			wantChild: func(kids []uuid.UUID) string { return kids[2].String() },
			wantInMsg: []string{"slice 2", "ref not found", "fishhawk/run-p/slice-2", "push the missing slice branch"},
		},
		{
			name:     "slice_integration_conflict names the conflicting child",
			category: auditCategorySliceIntegrationConflict,
			payload: func(kids []uuid.UUID) any {
				return sliceIntegrationConflictPayload{ConflictingChildRunID: kids[1].String(), ConflictingSliceIndex: intPtr(1)}
			},
			wantChild: func(kids []uuid.UUID) string { return kids[1].String() },
			wantInMsg: []string{"slice 1", "merge conflict", "fishhawk_start_run", "fishhawk_start_campaign_item_run", "fan_in_conflict", "drive the new run"},
			wantNotIn: []string{"re-drive the conflicting child", "re-invoke fishhawk_await_children"},
		},
		{
			name:     "slice_integration_failed names the cause",
			category: auditCategorySliceIntegrationFailed,
			payload: func([]uuid.UUID) any {
				return sliceIntegrationFailedPayload{Attempts: 5, Error: "github 502"}
			},
			wantChild: func([]uuid.UUID) string { return "" },
			wantInMsg: []string{"after 5 attempts: github 502", "category-B"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, r := newAwaitResolver(t)
			parent := uuid.New()
			kids := seedFourSucceeded(fb, parent)
			seedParentImplementStage(fb, parent, "awaiting_children")
			seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", []string{kids[0].String()})
			seedFanInEntry(t, fb, parent, c.category, c.payload(kids))

			_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
			if err != nil {
				t.Fatalf("awaitChildren: %v", err)
			}
			if out.Status != "integration_failed" {
				t.Fatalf("status = %q, want integration_failed", out.Status)
			}
			if out.IntegrationFailure == nil || out.IntegrationFailure.Cause != c.category {
				t.Fatalf("integration_failure = %+v, want cause %s", out.IntegrationFailure, c.category)
			}
			if got, want := out.IntegrationFailure.ChildRunID, c.wantChild(kids); got != want {
				t.Errorf("integration_failure.child_run_id = %q, want %q", got, want)
			}
			if out.NextStep == nil || out.NextStep.Action != "fishhawk_list_audit" ||
				out.NextStep.Params["category"] != c.category || out.NextStep.Params["run_id"] != parent.String() {
				t.Errorf("next_step = %+v, want fishhawk_list_audit {run_id: parent, category: %s}", out.NextStep, c.category)
			}
			if !strings.Contains(out.Message, "Do NOT dispatch acceptance or approve the review") {
				t.Errorf("message %q must forbid acceptance/review", out.Message)
			}
			for _, want := range append(c.wantInMsg, c.wantChild(kids)) {
				if !strings.Contains(out.Message, want) {
					t.Errorf("message %q missing %q", out.Message, want)
				}
			}
			for _, banned := range c.wantNotIn {
				if strings.Contains(out.Message, banned) {
					t.Errorf("message %q must not carry %q", out.Message, banned)
				}
			}
			if out.Children == nil || out.Children.IntegrationFailure == nil {
				t.Errorf("children block lacks integration_failure: %+v", out.Children)
			}
		})
	}
}

// TestAwaitChildren_IntegrationFailedReleasedMidFanOut: a between-wave
// slice_head_missing blocks the dependent wave indefinitely, so the failure
// releases even while a sibling is still running. Without the arm nothing
// releases (a running child is neither dispatchable nor terminal) and the
// short timeout returns 'timeout'.
func TestAwaitChildren_IntegrationFailedReleasedMidFanOut(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
	seedChildWithSlice(fb, b, "running", "running", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	seedFanInEntry(t, fb, parent, auditCategorySliceHeadMissing,
		sliceHeadMissingPayload{ChildRunID: a.String(), SliceIndex: intPtr(0), Branch: "fishhawk/run-p/slice-0", Detail: "absent"})

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "integration_failed" {
		t.Fatalf("status = %q, want integration_failed released mid-fan-out", out.Status)
	}
	if out.IntegrationFailure == nil || out.IntegrationFailure.ChildRunID != a.String() {
		t.Errorf("integration_failure = %+v, want child %s", out.IntegrationFailure, a)
	}
}

// TestAwaitChildren_CleanIntegrationNewerThanHeadMissingSettles pins the
// ordering: a full clean integration NEWER than a head-missing supersedes it.
func TestAwaitChildren_CleanIntegrationNewerThanHeadMissingSettles(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	kids := seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, "awaiting_children")
	seedFanInEntry(t, fb, parent, auditCategorySliceHeadMissing,
		sliceHeadMissingPayload{ChildRunID: kids[3].String(), SliceIndex: intPtr(3), Branch: "b", Detail: "absent"})
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x",
		[]string{kids[0].String(), kids[1].String(), kids[2].String(), kids[3].String()})

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_settled" {
		t.Fatalf("status = %q, want children_settled (the newer clean integration supersedes the head-missing)", out.Status)
	}
	if out.IntegrationFailure != nil {
		t.Errorf("integration_failure = %+v, want nil once superseded", out.IntegrationFailure)
	}
}

// --- #4178: child_failed — a failed slice blocking every remaining child ---

// setChildImplementFailure stamps the seeded implement stage of childID (see
// seedChildWithSlice) with a failure category and, when non-empty, a failure
// reason — the fields the child_failed arm reads off the stage on the wire.
func setChildImplementFailure(fb *fakeBackend, childID uuid.UUID, category, reason string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	stages := fb.stagesByRun[childID]
	for i := range stages {
		if stages[i].Type != "implement" {
			continue
		}
		if category != "" {
			c := category
			stages[i].FailureCategory = &c
		}
		if reason != "" {
			r := reason
			stages[i].FailureReason = &r
		}
	}
	fb.stagesByRun[childID] = stages
}

// TestAwaitChildren_FailedSliceBlocksUndispatchedDependents_ReleasesChildFailed
// is the issue scenario (campaign 7ae8f7a5 / run #4018): wave-0 slice 0 failed
// category A while slices 1-4 sit at awaiting_host_dispatch depending on it.
// MECHANISM: no other arm can fire on this fixture — not every child is
// terminal (arm 4 is silent), no dependent is covered by an integration record
// (children_dispatchable is silent) and no fan-in failure exists — so without
// the child_failed arm the call times out.
func TestAwaitChildren_FailedSliceBlocksUndispatchedDependents_ReleasesChildFailed(t *testing.T) {
	withVirtualAwaitResolver(t, func(t *testing.T, fb *fakeBackend, r *runResolver) {
		parent := uuid.New()
		kids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
		stage0 := seedChildWithSlice(fb, kids[0], "failed", "failed", 0, nil)
		setChildImplementFailure(fb, kids[0], "A", "agent exited non-zero")
		ids := []string{kids[0].String()}
		for i := 1; i < len(kids); i++ {
			seedChildWithSlice(fb, kids[i], "running", "awaiting_host_dispatch", i, []int{0})
			ids = append(ids, kids[i].String())
		}
		seedPlanDecomposed(fb, parent, ids, 0)

		start := time.Now()
		_, out, err := r.awaitChildren(t.Context(), nil, awaitIn(parent))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_failed" {
			t.Fatalf("status = %q, want child_failed — a failed wave-0 slice with every dependent parked must release, not wait out the timeout", out.Status)
		}
		if elapsed != 0 {
			t.Errorf("virtual elapsed time = %v, want 0s for the first-poll release", elapsed)
		}
		if len(out.FailedChildRunIDs) != 1 || out.FailedChildRunIDs[0] != kids[0].String() {
			t.Errorf("failed_child_run_ids = %v, want [%s]", out.FailedChildRunIDs, kids[0])
		}
		wantBlocked := ids[1:]
		if strings.Join(out.BlockedChildRunIDs, ",") != strings.Join(wantBlocked, ",") {
			t.Errorf("blocked_child_run_ids = %v, want %v (slice order)", out.BlockedChildRunIDs, wantBlocked)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_retry_stage" || out.NextStep.Params["stage_id"] != stage0.String() {
			t.Errorf("next_step = %+v, want fishhawk_retry_stage {stage_id: %s}", out.NextStep, stage0)
		}
		if out.Children == nil {
			t.Fatal("release carried no ChildrenStatus snapshot")
		}
		var got0 *ChildStatus
		for i := range out.Children.Children {
			if out.Children.Children[i].RunID == kids[0].String() {
				got0 = &out.Children.Children[i]
			}
		}
		if got0 == nil || got0.ImplementFailureCategory != "A" {
			t.Errorf("children[slice0] = %+v, want implement_failure_category A", got0)
		}
		for _, want := range []string{kids[0].String(), "category A", "Do NOT cancel the dependents", "re-invoke fishhawk_await_children"} {
			if !strings.Contains(out.Message, want) {
				t.Errorf("message %q missing %q", out.Message, want)
			}
		}
	})
}

// TestAwaitChildren_FailedSliceWithInFlightIndependentSiblingWaits (approval
// condition C4): an independent sibling still in flight can make progress, so
// the wait stays armed; once it settles, the parked dependent releases
// child_failed. MECHANISM: slice 1 is the only child that is neither terminal
// nor failure-blocked; a predicate that skipped in-flight children would
// release on the first await.
func TestAwaitChildren_FailedSliceWithInFlightIndependentSiblingWaits(t *testing.T) {
	// Sequential (#5817): the first wait asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, r := newAwaitResolver(t)
	parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
	setChildImplementFailure(fb, a, "A", "")
	seedChildWithSlice(fb, b, "running", "running", 1, nil)
	seedChildWithSlice(fb, c, "running", "awaiting_host_dispatch", 2, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout — an in-flight independent sibling can still progress", out.Status)
	}

	// The sibling settles: now nothing can progress, so the wait releases.
	seedChildWithSlice(fb, b, "succeeded", "succeeded", 1, nil)
	_, out2, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren (sibling settled): %v", err)
	}
	if out2.Status != "child_failed" {
		t.Fatalf("status after the sibling settled = %q, want child_failed", out2.Status)
	}
	if len(out2.BlockedChildRunIDs) != 1 || out2.BlockedChildRunIDs[0] != c.String() {
		t.Errorf("blocked_child_run_ids = %v, want [%s]", out2.BlockedChildRunIDs, c)
	}
}

// TestAwaitChildren_FailedSliceTransitiveDependentsRelease: slice 2 depends
// only on the non-failed slice 1, which depends on the failed slice 0, so the
// failure blocks slice 2 transitively. MECHANISM: a direct-dependency-only
// predicate leaves slice 2 unblocked and the call times out.
func TestAwaitChildren_FailedSliceTransitiveDependentsRelease(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	stageA := seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
	setChildImplementFailure(fb, a, "C", "")
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, []int{0})
	seedChildWithSlice(fb, c, "pending", "pending", 2, []int{1})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "child_failed" {
		t.Fatalf("status = %q, want child_failed (slice 2 is blocked transitively through slice 1)", out.Status)
	}
	if strings.Join(out.BlockedChildRunIDs, ",") != b.String()+","+c.String() {
		t.Errorf("blocked_child_run_ids = %v, want [%s %s]", out.BlockedChildRunIDs, b, c)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_retry_stage" || out.NextStep.Params["stage_id"] != stageA.String() {
		t.Errorf("next_step = %+v, want fishhawk_retry_stage {stage_id: %s} (category C)", out.NextStep, stageA)
	}
}

// TestAwaitChildren_FailedSliceBesideIntegrationWaitingSiblingWaits: slice 2's
// only dependency (slice 1) SUCCEEDED but is not yet integrated — it becomes
// dispatchable after the server's between-wave integration, so progress is
// possible and the wait stays armed. MECHANISM: treating an uncovered (but not
// failed) dependency as failure-blocking would release child_failed here.
func TestAwaitChildren_FailedSliceBesideIntegrationWaitingSiblingWaits(t *testing.T) {
	// Sequential (#5817): asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, r := newAwaitResolver(t)
	parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
	setChildImplementFailure(fb, a, "A", "")
	seedChildWithSlice(fb, b, "succeeded", "succeeded", 1, nil)
	seedChildWithSlice(fb, c, "running", "awaiting_host_dispatch", 2, []int{1})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout — slice 2 waits only on the between-wave integration, not on the failure", out.Status)
	}
}

// seedChildFailedFixture seeds a parent whose slice 0 child is in runState with
// its implement stage at stageState (stamped with category/reason), plus one
// slice-1 dependent parked at awaiting_host_dispatch. Returns the parent, the
// failed child and its implement stage id.
func seedChildFailedFixture(t *testing.T, fb *fakeBackend, runState, stageState, category, reason string) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	stageA := seedChildWithSlice(fb, a, runState, stageState, 0, nil)
	setChildImplementFailure(fb, a, category, reason)
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
	return parent, a, stageA
}

// TestAwaitChildren_ChildFailedNextStepPerCategory pins every next_step mode of
// the child_failed release, with its pre-filled params. MECHANISM: the
// fixtures differ only in the failed child's run state and implement stage, so
// a constant next_step cannot satisfy both the retry/resume rows and the
// get_run_status rows.
func TestAwaitChildren_ChildFailedNextStepPerCategory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		runState   string
		stageState string
		category   string
		reason     string
		stagesFail bool
		wantAction string
		// wantParam names the param that must carry the expected id: "stage_id"
		// (the failed stage) or "parent_run_id"/"run_id" (the failed child).
		wantParam    string
		wantStageID  bool
		wantCategory string
		wantInReason []string
	}{
		{name: "category A retries the stage", runState: "failed", stageState: "failed", category: "A",
			wantAction: "fishhawk_retry_stage", wantParam: "stage_id", wantStageID: true, wantCategory: "A"},
		{name: "category C retries the stage", runState: "failed", stageState: "failed", category: "C",
			wantAction: "fishhawk_retry_stage", wantParam: "stage_id", wantStageID: true, wantCategory: "C"},
		{name: "category D retries the stage", runState: "failed", stageState: "failed", category: "D",
			wantAction: "fishhawk_retry_stage", wantParam: "stage_id", wantStageID: true, wantCategory: "D"},
		// The fixture Run carries NO parent_run_id (seedChildWithSlice never sets
		// one), so the B mapping can only come from the arm's constructed
		// decomposition-child Run. The reason carries neither the conflict nor
		// the give-up prefix.
		{name: "category B resumes the child in place", runState: "failed", stageState: "failed", category: "B",
			reason:     "scope violation: wrote an undeclared path",
			wantAction: "fishhawk_resume_run", wantParam: "parent_run_id", wantCategory: "B"},
		{name: "cancelled run with a cancelled stage reads the child", runState: "cancelled", stageState: "cancelled",
			wantAction: "fishhawk_get_run_status", wantParam: "run_id",
			wantInReason: []string{"cancelled", "re-planned or the item restarted"}},
		{name: "unreadable stage reads the child", runState: "failed", stageState: "failed", category: "A", stagesFail: true,
			wantAction: "fishhawk_get_run_status", wantParam: "run_id"},
		// Approval condition C1: a category-B stage carrying the
		// slice-integration-conflict prefix maps (in the shared table) to a
		// PARENT-shaped resume with a field-path-pointer param; the give-up
		// prefix maps to fishhawk_start_run. Neither may surface here.
		{name: "C1 slice-integration-conflict prefix falls back to get_run_status", runState: "failed", stageState: "failed", category: "B",
			reason:     sliceIntegrationConflictReasonPrefix + " slice 0 could not merge",
			wantAction: "fishhawk_get_run_status", wantParam: "run_id", wantCategory: "B"},
		{name: "C1 slice-integration give-up prefix falls back to get_run_status", runState: "failed", stageState: "failed", category: "B",
			reason:     sliceIntegrationGiveUpReasonPrefix + " after 5 attempts",
			wantAction: "fishhawk_get_run_status", wantParam: "run_id", wantCategory: "B"},
		// Approval condition C2: a CANCELLED run whose implement stage failed
		// category A must NOT be pointed at fishhawk_retry_stage — the run
		// cannot be retried. Without the cancelled branch the stage's category
		// would route it to retry_stage.
		{name: "C2 cancelled run with a failed category-A stage reads the child", runState: "cancelled", stageState: "failed", category: "A",
			wantAction: "fishhawk_get_run_status", wantParam: "run_id", wantCategory: "A",
			wantInReason: []string{"cancelled", "re-planned or the item restarted"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fb, r := newAwaitResolver(t)
			parent, child, stageID := seedChildFailedFixture(t, fb, c.runState, c.stageState, c.category, c.reason)
			if c.stagesFail {
				fb.mu.Lock()
				fb.stagesStatusByRun[child] = 500
				fb.mu.Unlock()
			}

			_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
			if err != nil {
				t.Fatalf("awaitChildren: %v", err)
			}
			if out.Status != "child_failed" {
				t.Fatalf("status = %q, want child_failed", out.Status)
			}
			if out.NextStep == nil {
				t.Fatal("child_failed release carried no next_step")
			}
			if out.NextStep.Action != c.wantAction {
				t.Fatalf("next_step = %+v, want action %s", out.NextStep, c.wantAction)
			}
			want := child.String()
			if c.wantStageID {
				want = stageID.String()
			}
			if got := out.NextStep.Params[c.wantParam]; got != want {
				t.Errorf("next_step.params[%s] = %q, want %q (params %v)", c.wantParam, got, want, out.NextStep.Params)
			}
			for k, v := range out.NextStep.Params {
				if strings.Contains(v, "recent_audit[") {
					t.Errorf("next_step param %s = %q is a field-path pointer — it must never surface on child_failed", k, v)
				}
			}
			for _, w := range c.wantInReason {
				if !strings.Contains(out.NextStep.Reason, w) {
					t.Errorf("next_step.reason %q missing %q", out.NextStep.Reason, w)
				}
			}
			if got := failureCategoryOf(out.Children, child.String()); got != c.wantCategory {
				t.Errorf("children[%s].implement_failure_category = %q, want %q", child, got, c.wantCategory)
			}
		})
	}
}

// failureCategoryOf returns the implement_failure_category the snapshot
// carries for runID ("" when absent).
func failureCategoryOf(cs *ChildrenStatus, runID string) string {
	if cs == nil {
		return ""
	}
	for _, c := range cs.Children {
		if c.RunID == runID {
			return c.ImplementFailureCategory
		}
	}
	return ""
}

// TestAwaitChildren_AllTerminalWithFailedDependencyStaysChildrenFailed
// (approval condition C4 / AC3): an all-terminal fan-out keeps releasing the
// existing children_failed, never child_failed, even when a dependency edge
// points at the failed slice. MECHANISM: with every child terminal the
// child_failed arm's non-terminal set is empty; without the len(N) > 0 guard
// the arm (which runs before arm 4) would release child_failed.
func TestAwaitChildren_AllTerminalWithFailedDependencyStaysChildrenFailed(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
	setChildImplementFailure(fb, a, "A", "")
	seedChildWithSlice(fb, b, "cancelled", "cancelled", 1, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_failed" {
		t.Fatalf("status = %q, want children_failed — an all-terminal fan-out stays arm (4)'s release", out.Status)
	}
	if strings.Join(out.FailedChildRunIDs, ",") != a.String()+","+b.String() {
		t.Errorf("failed_child_run_ids = %v, want [%s %s]", out.FailedChildRunIDs, a, b)
	}
	if len(out.BlockedChildRunIDs) != 0 {
		t.Errorf("blocked_child_run_ids = %v, want none on children_failed", out.BlockedChildRunIDs)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != a.String() {
		t.Errorf("next_step = %+v, want fishhawk_get_run_status on slice 0 (%s)", out.NextStep, a)
	}
}

// TestAwaitChildren_FailedSliceBesideDispatchableSiblingReleasesDispatchable is
// a behavioural pin with NO counterfactual claim: a dispatchable sibling is
// progress, so children_dispatchable wins. On a well-formed snapshot the two
// predicates are mutually exclusive (a dispatchable child is undispatched AND
// covered, so it is never failure-blocked, and its presence falsifies
// child_failed), so the arm ORDER is not independently verifiable.
func TestAwaitChildren_FailedSliceBesideDispatchableSiblingReleasesDispatchable(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
	setChildImplementFailure(fb, a, "A", "")
	seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, nil)
	seedChildWithSlice(fb, c, "running", "awaiting_host_dispatch", 2, []int{0})
	seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_dispatchable" {
		t.Fatalf("status = %q, want children_dispatchable — a progressable sibling wins", out.Status)
	}
	if len(out.DispatchableChildRunIDs) != 1 || out.DispatchableChildRunIDs[0] != b.String() {
		t.Errorf("dispatchable = %v, want [%s]", out.DispatchableChildRunIDs, b)
	}
}

// TestAwaitChildrenFailureBlockedIsPure exercises the child_failed predicate
// directly over hand-built snapshots, including every fail-closed case.
func TestAwaitChildrenFailureBlockedIsPure(t *testing.T) {
	t.Parallel()
	failed0 := ChildStatus{RunID: "r0", SliceIndex: 0, State: "failed", ImplementStageState: "failed"}
	parked := func(id string, slice int, deps ...int) ChildStatus {
		return ChildStatus{RunID: id, SliceIndex: slice, State: "running", ImplementStageState: "awaiting_host_dispatch", DependsOn: deps}
	}
	// infraParked is a #4426 PARKED child: a non-terminal run whose implement
	// stage failed category C (distinct from parked(), an undispatched child).
	infraParked := func(id string, slice int, deps ...int) ChildStatus {
		return ChildStatus{RunID: id, SliceIndex: slice, State: "running", ImplementStageState: "failed", ImplementFailureCategory: "C", DependsOn: deps}
	}
	cases := []struct {
		name        string
		children    []ChildStatus
		wantFailed  []string
		wantBlocked []string
		wantParked  []string
	}{
		{
			name:        "issue scenario releases",
			children:    []ChildStatus{failed0, parked("r1", 1, 0), parked("r2", 2, 0)},
			wantFailed:  []string{"r0"},
			wantBlocked: []string{"r1", "r2"},
		},
		{
			name: "in-flight independent sibling does not release",
			children: []ChildStatus{failed0, parked("r2", 2, 0),
				{RunID: "r1", SliceIndex: 1, State: "running", ImplementStageState: "running"}},
		},
		{
			name: "transitive chain releases",
			children: []ChildStatus{failed0, parked("r1", 1, 0),
				{RunID: "r2", SliceIndex: 2, State: "pending", ImplementStageState: "pending", DependsOn: []int{1}}},
			wantFailed:  []string{"r0"},
			wantBlocked: []string{"r1", "r2"},
		},
		{
			name:        "cancelled failed child releases",
			children:    []ChildStatus{{RunID: "r0", SliceIndex: 0, State: "cancelled", ImplementStageState: "cancelled"}, parked("r1", 1, 0)},
			wantFailed:  []string{"r0"},
			wantBlocked: []string{"r1"},
		},
		{
			// r1 and r2 depend only on each other — never on the failed r0 — so
			// the cycle must resolve false rather than read as blocked.
			name:     "dependency cycle beside a failed child does not release",
			children: []ChildStatus{failed0, parked("r1", 1, 2), parked("r2", 2, 1)},
		},
		{
			name:     "dependency on a not-minted slice does not release",
			children: []ChildStatus{failed0, parked("r1", 1, 7)},
		},
		{
			name: "unknown-state child with an empty stage does not release",
			children: []ChildStatus{failed0, parked("r1", 1, 0),
				{RunID: "r2", SliceIndex: 2, State: "unknown"}},
		},
		{
			// Approval condition C3: the GetRun failed, so the child's run state
			// is unknown — it fails closed whatever its readable implement
			// stage says, even awaiting_host_dispatch on the failed slice.
			name: "C3 unknown-state child with a readable parked stage on the failed slice does not release",
			children: []ChildStatus{failed0, parked("r1", 1, 0),
				{RunID: "r2", SliceIndex: 2, State: "unknown", ImplementStageState: "awaiting_host_dispatch", DependsOn: []int{0}}},
		},
		{
			name: "failure-dependent child with an empty stage does not release",
			children: []ChildStatus{failed0,
				{RunID: "r1", SliceIndex: 1, State: "running", DependsOn: []int{0}}},
		},
		{
			name: "all terminal does not release (arm 4's territory)",
			children: []ChildStatus{failed0,
				{RunID: "r1", SliceIndex: 1, State: "cancelled", ImplementStageState: "cancelled", DependsOn: []int{0}}},
		},
		{
			name: "no failed child does not release",
			children: []ChildStatus{{RunID: "r0", SliceIndex: 0, State: "succeeded", ImplementStageState: "succeeded"},
				parked("r1", 1, 0)},
		},
		// R5 (#4426): a parked sibling is STALLED, not progressing.
		{
			name:       "R5 failed child beside only a parked sibling releases",
			children:   []ChildStatus{{RunID: "r0", SliceIndex: 0, State: "failed", ImplementStageState: "failed", ImplementFailureCategory: "C"}, infraParked("r1", 1)},
			wantFailed: []string{"r0"},
			wantParked: []string{"r1"},
		},
		{
			name:        "R5 failed child beside a parked sibling and a failure-blocked dependent releases",
			children:    []ChildStatus{failed0, infraParked("r1", 1), parked("r2", 2, 0)},
			wantFailed:  []string{"r0"},
			wantBlocked: []string{"r2"},
			wantParked:  []string{"r1"},
		},
		{
			name: "R5 a progressing sibling beside the parked one keeps the wait",
			children: []ChildStatus{failed0, infraParked("r2", 2),
				{RunID: "r1", SliceIndex: 1, State: "running", ImplementStageState: "running"}},
		},
		{
			name:     "a parked child with no failed sibling does not release child_failed",
			children: []ChildStatus{{RunID: "r0", SliceIndex: 0, State: "succeeded", ImplementStageState: "succeeded"}, infraParked("r1", 1)},
		},
		{
			// A category-A failed stage on a running run is a transient window,
			// not a park, so it is neither parked nor undispatched.
			name: "a running child with a category-A failed stage keeps the wait",
			children: []ChildStatus{failed0,
				{RunID: "r1", SliceIndex: 1, State: "running", ImplementStageState: "failed", ImplementFailureCategory: "A"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			failed, blocked, parkedIDs := awaitChildrenFailureBlocked(&ChildrenStatus{Children: c.children})
			if strings.Join(failed, ",") != strings.Join(c.wantFailed, ",") ||
				strings.Join(blocked, ",") != strings.Join(c.wantBlocked, ",") ||
				strings.Join(parkedIDs, ",") != strings.Join(c.wantParked, ",") {
				t.Errorf("awaitChildrenFailureBlocked = (%v, %v, %v), want (%v, %v, %v)", failed, blocked, parkedIDs, c.wantFailed, c.wantBlocked, c.wantParked)
			}
		})
	}
}

// TestAwaitChildParkedIsPure pins the #4426 parked-child predicate over
// hand-built children, including the fail-closed unknown-state row.
func TestAwaitChildParkedIsPure(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		child ChildStatus
		want  bool
	}{
		{"running run with implement failed C is parked", ChildStatus{State: "running", ImplementStageState: "failed", ImplementFailureCategory: "C"}, true},
		{"pending run with implement failed C is parked", ChildStatus{State: "pending", ImplementStageState: "failed", ImplementFailureCategory: "C"}, true},
		{"terminal-failed run is not parked", ChildStatus{State: "failed", ImplementStageState: "failed", ImplementFailureCategory: "C"}, false},
		{"unknown run state fails closed", ChildStatus{State: "unknown", ImplementStageState: "failed", ImplementFailureCategory: "C"}, false},
		{"category A is not a park", ChildStatus{State: "running", ImplementStageState: "failed", ImplementFailureCategory: "A"}, false},
		{"category D is not a park", ChildStatus{State: "running", ImplementStageState: "failed", ImplementFailureCategory: "D"}, false},
		{"a running stage is not a park", ChildStatus{State: "running", ImplementStageState: "running"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := awaitChildParked(c.child); got != c.want {
				t.Errorf("awaitChildParked(%+v) = %v, want %v", c.child, got, c.want)
			}
		})
	}
}

// seedParkedChild seeds a #4426 PARKED child — run state running, implement
// stage failed category C — and returns its implement stage id.
func seedParkedChild(fb *fakeBackend, childID uuid.UUID, sliceIndex int, dependsOn []int) uuid.UUID {
	stageID := seedChildWithSlice(fb, childID, "running", "failed", sliceIndex, dependsOn)
	setChildImplementFailure(fb, childID, "C", "runner_lost")
	return stageID
}

// TestAwaitChildren_ChildParkedReleases pins the #4426 child_parked release
// and its precedence (T-AC-1). MECHANISM: a parked child's run is non-terminal
// and its implement stage is failed — neither dispatchable nor in flight — so
// without (3c) no arm fires and the call times out; without the R5 widening
// row (d)'s non-terminal parked sibling closes child_failed.
func TestAwaitChildren_ChildParkedReleases(t *testing.T) {
	// Sequential (#5817): cases g and h assert the timeout of a 1s tool-side timeout_seconds poll deadline.
	t.Run("a: parked beside an in-flight sibling releases child_parked", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "running", "running", 0, nil)
		stageB := seedParkedChild(fb, b, 1, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_parked" {
			t.Fatalf("status = %q, want child_parked", out.Status)
		}
		if strings.Join(out.ParkedChildRunIDs, ",") != b.String() {
			t.Errorf("parked_child_run_ids = %v, want [%s]", out.ParkedChildRunIDs, b)
		}
		if len(out.FailedChildRunIDs) != 0 || len(out.BlockedChildRunIDs) != 0 {
			t.Errorf("failed/blocked = %v / %v, want none on child_parked", out.FailedChildRunIDs, out.BlockedChildRunIDs)
		}
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_retry_stage" || out.NextStep.Params["stage_id"] != stageB.String() {
			t.Fatalf("next_step = %+v, want fishhawk_retry_stage {stage_id: %s}", out.NextStep, stageB)
		}
		if !strings.Contains(out.NextStep.Precondition, "#4426") {
			t.Errorf("next_step.precondition %q must name the park (#4426)", out.NextStep.Precondition)
		}
		for _, want := range []string{b.String(), "awaiting_children", "Do NOT cancel the parked child", "consolidate", "re-invoke fishhawk_await_children"} {
			if !strings.Contains(out.Message, want) {
				t.Errorf("message %q missing %q", out.Message, want)
			}
		}
	})

	t.Run("b: a dispatchable sibling wins over a parked child", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		seedParkedChild(fb, a, 0, nil)
		seedChildWithSlice(fb, b, "running", "awaiting_host_dispatch", 1, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "children_dispatchable" {
			t.Fatalf("status = %q, want children_dispatchable", out.Status)
		}
	})

	t.Run("c: a newer fan-in failure wins over a parked child", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "succeeded", "succeeded", 0, nil)
		seedParkedChild(fb, b, 1, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)
		seedFanInEntry(t, fb, parent, auditCategorySliceHeadMissing,
			sliceHeadMissingPayload{ChildRunID: a.String(), SliceIndex: intPtr(0), Branch: "fishhawk/run-p/slice-0", Detail: "absent"})

		_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "integration_failed" {
			t.Fatalf("status = %q, want integration_failed", out.Status)
		}
	})

	t.Run("d: R5 a terminal failure beside a parked sibling keeps child_failed", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b := uuid.New(), uuid.New(), uuid.New()
		stageA := seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
		setChildImplementFailure(fb, a, "C", "runner_lost")
		seedParkedChild(fb, b, 1, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_failed" {
			t.Fatalf("status = %q, want child_failed — a terminal failure keeps precedence over a parked sibling (R5)", out.Status)
		}
		if strings.Join(out.FailedChildRunIDs, ",") != a.String() {
			t.Errorf("failed_child_run_ids = %v, want [%s]", out.FailedChildRunIDs, a)
		}
		if strings.Join(out.ParkedChildRunIDs, ",") != b.String() {
			t.Errorf("parked_child_run_ids = %v, want [%s]", out.ParkedChildRunIDs, b)
		}
		if len(out.BlockedChildRunIDs) != 0 {
			t.Errorf("blocked_child_run_ids = %v, want none", out.BlockedChildRunIDs)
		}
		// Today's child_failed derivation for a TERMINAL-failed category-C
		// child: the retry with the terminal wording, never the park's.
		if out.NextStep == nil || out.NextStep.Action != "fishhawk_retry_stage" || out.NextStep.Params["stage_id"] != stageA.String() {
			t.Fatalf("next_step = %+v, want fishhawk_retry_stage {stage_id: %s}", out.NextStep, stageA)
		}
		wantPre := `the implement stage failed category "C" (retry serves categories A/C/D; B routes to fishhawk_resume_run)`
		if out.NextStep.Precondition != wantPre {
			t.Errorf("next_step.precondition = %q, want today's terminal wording %q", out.NextStep.Precondition, wantPre)
		}
		if !strings.Contains(out.Message, b.String()) {
			t.Errorf("message %q must name the parked child %s", out.Message, b)
		}
		if strings.Contains(out.Message, "Every remaining undispatched child") {
			t.Errorf("message %q must drop the every-remaining-child sentence when nothing is blocked", out.Message)
		}
	})

	t.Run("e: R5 failed, parked and a failure-blocked dependent", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
		setChildImplementFailure(fb, a, "A", "")
		seedParkedChild(fb, b, 1, nil)
		seedChildWithSlice(fb, c, "pending", "pending", 2, []int{0})
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_failed" {
			t.Fatalf("status = %q, want child_failed", out.Status)
		}
		if strings.Join(out.FailedChildRunIDs, ",") != a.String() ||
			strings.Join(out.BlockedChildRunIDs, ",") != c.String() ||
			strings.Join(out.ParkedChildRunIDs, ",") != b.String() {
			t.Errorf("failed/blocked/parked = %v / %v / %v, want [%s] / [%s] / [%s]",
				out.FailedChildRunIDs, out.BlockedChildRunIDs, out.ParkedChildRunIDs, a, c, b)
		}
		for _, want := range []string{"Every remaining undispatched child (" + c.String() + ")", b.String()} {
			if !strings.Contains(out.Message, want) {
				t.Errorf("message %q missing %q", out.Message, want)
			}
		}
	})

	t.Run("f: a progressing sibling keeps child_failed closed and child_parked releases", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "failed", "failed", 0, nil)
		setChildImplementFailure(fb, a, "A", "")
		seedChildWithSlice(fb, b, "running", "running", 1, nil)
		stageC := seedParkedChild(fb, c, 2, nil)
		seedPlanDecomposed(fb, parent, []string{a.String(), b.String(), c.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "child_parked" {
			t.Fatalf("status = %q, want child_parked", out.Status)
		}
		if strings.Join(out.ParkedChildRunIDs, ",") != c.String() {
			t.Errorf("parked_child_run_ids = %v, want [%s]", out.ParkedChildRunIDs, c)
		}
		if out.NextStep == nil || out.NextStep.Params["stage_id"] != stageC.String() {
			t.Errorf("next_step = %+v, want the retry of %s", out.NextStep, stageC)
		}
	})

	t.Run("g: an unknown-state child with a failed implement fails closed", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a := uuid.New(), uuid.New()
		seedParkedChild(fb, a, 0, nil)
		fb.mu.Lock()
		fb.getStatusByID[a] = 500
		fb.mu.Unlock()
		seedPlanDecomposed(fb, parent, []string{a.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "timeout" {
			t.Fatalf("status = %q, want timeout — an unreadable child run never reads as parked", out.Status)
		}
	})

	t.Run("h: a running child with a category-A failed stage is not parked", func(t *testing.T) {
		fb, r := newAwaitResolver(t)
		parent, a := uuid.New(), uuid.New()
		seedChildWithSlice(fb, a, "running", "failed", 0, nil)
		setChildImplementFailure(fb, a, "A", "agent exited non-zero")
		seedPlanDecomposed(fb, parent, []string{a.String()}, 0)

		in := awaitIn(parent)
		in.TimeoutSeconds = 1
		_, out, err := r.awaitChildren(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("awaitChildren: %v", err)
		}
		if out.Status != "timeout" {
			t.Fatalf("status = %q, want timeout — a category-A failure on a running run is a transient window, not a park", out.Status)
		}
	})
}

// --- release arm (1b): campaign-wide amendment_pending (E86.85 / #4486) ---

// TestAwaitChildren_ReleasesOnOtherParentsSliceAmendment is the issue's
// criterion and counterfactual (5)'s vehicle: parent A's only child is running,
// not dispatchable, not terminal and has no amendment, so no other arm can
// release; a slice of parent B (another item of the same campaign) files a live
// amendment mid-poll, and A's wait releases amendment_pending naming it.
func TestAwaitChildren_ReleasesOnOtherParentsSliceAmendment(t *testing.T) {
	// Sequential (#5817): releases only on campaign read 2, a later poll tick before awaitIn's 2s tool-side timeout_seconds deadline.
	fb, r := newAwaitResolver(t)
	parentA, childA, sliceB := uuid.New(), uuid.New(), uuid.New()
	seedChildWithSlice(fb, childA, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parentA, []string{childA.String()}, 0)
	campaignID := uuid.NewString()
	entry := campaignAmendmentEntry(sliceB, uuid.New(), "acme/widgets#2", true)
	fb.campaignAmendmentsFunc = func(anchor uuid.UUID, reads int) (runCampaignPendingAmendments, bool) {
		if anchor != parentA {
			return runCampaignPendingAmendments{}, false
		}
		cid := campaignID
		resp := runCampaignPendingAmendments{RunID: anchor.String(), CampaignID: &cid}
		if reads >= 2 {
			resp.Items = []campaignPendingAmendment{entry}
		}
		return resp, true
	}

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parentA))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("status = %q, want amendment_pending — another parent's slice filed a live amendment", out.Status)
	}
	if out.PendingAmendmentRunID != sliceB.String() {
		t.Errorf("pending_amendment_run_id = %q, want B's slice %s", out.PendingAmendmentRunID, sliceB)
	}
	if out.PendingAmendmentChildRunID != "" {
		t.Errorf("pending_amendment_child_run_id = %q, want empty — B's slice is not A's child", out.PendingAmendmentChildRunID)
	}
	if out.PendingAmendmentCampaignID != campaignID || out.PendingAmendmentIssueRef != "acme/widgets#2" {
		t.Errorf("campaign/issue = %q/%q, want %s/acme/widgets#2", out.PendingAmendmentCampaignID, out.PendingAmendmentIssueRef, campaignID)
	}
	if out.PendingAmendment == nil || out.PendingAmendment.ID != entry.Amendment.ID {
		t.Fatalf("pending_amendment = %+v, want %s", out.PendingAmendment, entry.Amendment.ID)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_decide_scope_amendment" ||
		out.NextStep.Params["run_id"] != sliceB.String() || out.NextStep.Params["amendment_id"] != entry.Amendment.ID {
		t.Errorf("next_step = %+v, want decide on B's slice %s", out.NextStep, sliceB)
	}
	if out.Children == nil || len(out.Children.Children) != 1 {
		t.Errorf("children snapshot = %+v, want A's fan-out carried on the release", out.Children)
	}
	if !strings.Contains(out.Message, "has NOT released for its own reasons") {
		t.Errorf("message = %q, want the own-reasons disclaimer", out.Message)
	}
}

// TestAwaitChildren_OwnChildAmendmentWinsOverCampaign: arm (1) releases first,
// and the campaign arm skips the child's own row (and the parent's) even when
// the campaign list carries it.
func TestAwaitChildren_OwnChildAmendmentWinsOverCampaign(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent, a := uuid.New(), uuid.New()
	stageID := seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{a.String()}, 0)
	ownID := uuid.NewString()
	fb.mu.Lock()
	fb.amendmentsByRun[a] = []ScopeAmendmentItem{{ID: ownID, RunID: a.String(), StageID: stageID.String(), Status: "pending"}}
	fb.mu.Unlock()
	seedCampaignAmendments(fb, parent, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true))

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "amendment_pending" || out.PendingAmendment == nil || out.PendingAmendment.ID != ownID {
		t.Fatalf("status/amendment = %q/%+v, want the child's own %s", out.Status, out.PendingAmendment, ownID)
	}
	if out.PendingAmendmentRunID != a.String() || out.PendingAmendmentChildRunID != a.String() {
		t.Errorf("run ids = %q/%q, want the child %s on both", out.PendingAmendmentRunID, out.PendingAmendmentChildRunID, a)
	}
	if out.PendingAmendmentCampaignID != "" || out.PendingAmendmentIssueRef != "" {
		t.Errorf("campaign fields = %q/%q, want empty on a child's own release", out.PendingAmendmentCampaignID, out.PendingAmendmentIssueRef)
	}
	if got := campaignAmendmentReads(fb, parent); got != 0 {
		t.Errorf("campaign reads = %d, want 0 — arm (1) resolves first", got)
	}

	// The campaign arm itself skips a row on an own child or on the parent.
	cs, err := r.childrenStatusForAwait(context.Background(), parent)
	if err != nil || cs == nil {
		t.Fatalf("childrenStatusForAwait: %v", err)
	}
	seedCampaignAmendments(fb, parent, uuid.NewString(),
		campaignAmendmentEntry(a, stageID, "acme/widgets#1", true),
		campaignAmendmentEntry(parent, uuid.New(), "acme/widgets#1", true))
	if _, ok := r.awaitChildrenCampaignAmendmentRelease(context.Background(), AwaitChildrenOutput{}, parent, cs); ok {
		t.Error("campaign arm released on a row filed by an own child or the awaited parent; those must be skipped")
	}
}

// TestAwaitChildren_NotLiveCampaignAmendmentDoesNotRelease: a pending request
// on a settled stage elsewhere in the campaign keeps the wait.
func TestAwaitChildren_NotLiveCampaignAmendmentDoesNotRelease(t *testing.T) {
	// Sequential (#5817): asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, r := newAwaitResolver(t)
	parent, a := uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{a.String()}, 0)
	seedCampaignAmendments(fb, parent, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", false))

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want timeout — a not-live amendment must not release", out.Status)
	}
	if !strings.Contains(out.Message, "no other run of its campaign filed a live amendment") {
		t.Errorf("timeout message must name the campaign-wide condition; got %q", out.Message)
	}
}

// TestAwaitChildren_CampaignProbeErrorDoesNotFailTheWait: a 500 from the route
// leaves a resumable timeout, never an error.
func TestAwaitChildren_CampaignProbeErrorDoesNotFailTheWait(t *testing.T) {
	// Sequential (#5817): needs >= 2 campaign reads on later poll ticks before a 1s tool-side timeout_seconds deadline.
	fb, r := newAwaitResolver(t)
	parent, a := uuid.New(), uuid.New()
	seedChildWithSlice(fb, a, "running", "running", 0, nil)
	seedPlanDecomposed(fb, parent, []string{a.String()}, 0)
	seedCampaignAmendments(fb, parent, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true))
	fb.campaignAmendmentsStatus = 500

	in := awaitIn(parent)
	in.TimeoutSeconds = 1
	_, out, err := r.awaitChildren(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("awaitChildren returned an error on a best-effort campaign probe: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("status = %q, want the resumable timeout", out.Status)
	}
	if got := campaignAmendmentReads(fb, parent); got < 2 {
		t.Errorf("campaign reads = %d, want >= 2 (the failing probe kept being attempted)", got)
	}
}

// --- #5215 (R2): the fully-integrated children_settled release is conditional
// on the parent's implement stage ---

// seedSettledFanOut seeds four succeeded children, the parent's implement stage
// at parentState, and a slices_integrated record covering every child, so the
// await reaches the fully-integrated children_settled release.
func seedSettledFanOut(t *testing.T, fb *fakeBackend, parent uuid.UUID, parentState string) {
	t.Helper()
	kids := seedFourSucceeded(fb, parent)
	seedParentImplementStage(fb, parent, parentState)
	all := make([]string, 0, len(kids))
	for _, k := range kids {
		all = append(all, k.String())
	}
	seedSlicesIntegrated(t, fb, parent, "fishhawk/run-x", all)
}

// TestAwaitChildren_Settled_ParentAwaitingChildren_Consolidates: while the
// parent's implement stage is still awaiting_children, next_step and message are
// byte-identical to the pre-#5215 release.
func TestAwaitChildren_Settled_ParentAwaitingChildren_Consolidates(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	seedSettledFanOut(t, fb, parent, "awaiting_children")

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_settled" {
		t.Fatalf("status = %q, want children_settled", out.Status)
	}
	want := SuggestedAction{
		Action:       "fishhawk_consolidate_slices",
		Params:       map[string]string{"run_id": parent.String()},
		Precondition: "every decomposed child succeeded and the newest slices_integrated record covers every child",
		Consumes:     "none",
		Reason:       "the fan-out is complete; consolidate the slices into the parent's consolidated branch and PR",
	}
	if out.NextStep == nil || !reflect.DeepEqual(*out.NextStep, want) {
		t.Errorf("next_step = %+v, want byte-identical %+v", out.NextStep, want)
	}
	if wantMsg := "all 4 children succeeded and the consolidated branch carries every slice. Consolidate with fishhawk_consolidate_slices."; out.Message != wantMsg {
		t.Errorf("message = %q, want byte-identical %q", out.Message, wantMsg)
	}
}

// TestAwaitChildren_Settled_ParentAdvanced_RoutesThroughRunStatus: once the
// server's event-driven fan-in has moved the parent's implement stage out of
// awaiting_children (settled, re-opened for the fan-in verify-only pass, or
// failed), consolidate would answer 409 not_awaiting_children, so next_step is
// fishhawk_get_run_status on the PARENT and the message names the conditional
// dispatch. Each fixture differs from the awaiting_children twin above ONLY in
// the parent stage state, so deleting the conditional reddens every row.
func TestAwaitChildren_Settled_ParentAdvanced_RoutesThroughRunStatus(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"succeeded", "awaiting_host_dispatch", "pending", "failed"} {
		t.Run(state, func(t *testing.T) {
			fb, r := newAwaitResolver(t)
			parent := uuid.New()
			seedSettledFanOut(t, fb, parent, state)

			_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
			if err != nil {
				t.Fatalf("awaitChildren: %v", err)
			}
			if out.Status != "children_settled" {
				t.Fatalf("status = %q, want children_settled", out.Status)
			}
			if out.NextStep == nil || out.NextStep.Action != "fishhawk_get_run_status" || out.NextStep.Params["run_id"] != parent.String() {
				t.Fatalf("next_step = %+v, want fishhawk_get_run_status on the parent %s", out.NextStep, parent)
			}
			if !strings.Contains(out.NextStep.Reason, "not_awaiting_children") {
				t.Errorf("next_step reason %q does not name not_awaiting_children", out.NextStep.Reason)
			}
			for _, want := range []string{
				"not_awaiting_children",
				"pending or awaiting_host_dispatch",
				"fishhawk_dispatch_stage",
				"fishhawk_drive_run",
				"fan-in verify-only pass",
				"(now " + state + ")",
			} {
				if !strings.Contains(out.Message, want) {
					t.Errorf("message %q lacks %q", out.Message, want)
				}
			}
			if strings.Contains(out.Message, "Consolidate with") {
				t.Errorf("message %q still tells the operator to consolidate an advanced parent", out.Message)
			}
		})
	}
}

// TestAwaitChildren_Settled_ParentStagesUnreadable_Consolidates: an unreadable
// parent stage list reads "" and keeps today's consolidate step — whose 409
// refusal now carries its own remedy — rather than guessing an advanced parent.
func TestAwaitChildren_Settled_ParentStagesUnreadable_Consolidates(t *testing.T) {
	t.Parallel()
	fb, r := newAwaitResolver(t)
	parent := uuid.New()
	seedSettledFanOut(t, fb, parent, "succeeded")
	fb.mu.Lock()
	fb.stagesStatusByRun[parent] = http.StatusInternalServerError
	fb.mu.Unlock()

	_, out, err := r.awaitChildren(context.Background(), nil, awaitIn(parent))
	if err != nil {
		t.Fatalf("awaitChildren: %v", err)
	}
	if out.Status != "children_settled" {
		t.Fatalf("status = %q, want children_settled", out.Status)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_consolidate_slices" {
		t.Errorf("next_step = %+v, want fishhawk_consolidate_slices on an unreadable parent stage list", out.NextStep)
	}
	if !strings.Contains(out.Message, "Consolidate with fishhawk_consolidate_slices.") {
		t.Errorf("message = %q, want today's consolidate message", out.Message)
	}
}
