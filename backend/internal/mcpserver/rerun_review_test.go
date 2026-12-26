package mcpserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// rerunReviewStub answers POST /v0/runs/{run_id}/reviews/rerun with
// status/body, recording each request line.
type rerunReviewStub struct {
	requests []string
	status   int
	body     string
}

func (b *rerunReviewStub) resolver(t *testing.T) *runResolver {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		if b.status != 0 {
			w.WriteHeader(b.status)
		}
		_, _ = io.WriteString(w, b.body)
	}))
	t.Cleanup(ts.Close)
	return newResolver(ts, nil)
}

// TestRerunReview_PassesThrough: the tool POSTs the run-scoped rerun route,
// decodes every field of the backend's 200 body (a tag drift would zero one)
// and names fishhawk_await_review on the implement stage as the follow-up.
func TestRerunReview_PassesThrough(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.NewString()
	stub := &rerunReviewStub{body: `{"run_id":"` + runID.String() + `","stage":"implement","stage_id":"` + stageID +
		`","rerun_of_sequence":41,"new_round_sequence":57,"configured_agents":2}`}
	r := stub.resolver(t)

	_, out, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("rerunReview: %v", err)
	}
	if len(stub.requests) != 1 || stub.requests[0] != "POST /v0/runs/"+runID.String()+"/reviews/rerun" {
		t.Fatalf("requests = %v, want one POST to the rerun route", stub.requests)
	}
	want := RerunReviewResult{RunID: runID.String(), Stage: "implement", StageID: stageID, RerunOfSequence: 41, NewRoundSequence: 57, ConfiguredAgents: 2}
	if out.Result != want {
		t.Errorf("result = %+v, want %+v", out.Result, want)
	}
	for _, s := range []string{"round 41", "round 57", "2 configured reviewer", "fishhawk_await_review"} {
		if !strings.Contains(out.Message, s) {
			t.Errorf("message missing %q: %q", s, out.Message)
		}
	}
	na := out.NextAction
	if na == nil || na.Action != "fishhawk_await_review" || na.Params["run_id"] != runID.String() || na.Params["stage"] != "implement" {
		t.Errorf("next_action = %+v, want fishhawk_await_review{run_id, stage=implement}", na)
	}
}

// TestRerunReview_FirstConsolidatedRound (#4282): a 200 with
// rerun_of_sequence 0 is the backend's first-round path — a decomposed parent
// whose consolidated dispatch never started a round. The message names the
// parent's FIRST consolidated round and the new round sequence, never a
// re-run of "round 0", and next_action stays fishhawk_await_review on the
// implement stage.
//
// COUNTERFACTUAL: drop the RerunOfSequence == 0 branch in rerunReview → the
// message reads "re-ran implement-review round 0 as round 12" → RED on both
// the "FIRST consolidated" and the no-"round 0" assertions.
func TestRerunReview_FirstConsolidatedRound(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.NewString()
	stub := &rerunReviewStub{body: `{"run_id":"` + runID.String() + `","stage":"implement","stage_id":"` + stageID +
		`","rerun_of_sequence":0,"new_round_sequence":12,"configured_agents":2}`}
	r := stub.resolver(t)

	_, out, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("rerunReview: %v", err)
	}
	want := RerunReviewResult{RunID: runID.String(), Stage: "implement", StageID: stageID, RerunOfSequence: 0, NewRoundSequence: 12, ConfiguredAgents: 2}
	if out.Result != want {
		t.Errorf("result = %+v, want %+v", out.Result, want)
	}
	for _, s := range []string{"FIRST consolidated implement-review round", "as round 12", "2 configured reviewer", "fishhawk_await_review"} {
		if !strings.Contains(out.Message, s) {
			t.Errorf("message missing %q: %q", s, out.Message)
		}
	}
	if strings.Contains(out.Message, "round 0") {
		t.Errorf("message = %q, want no claim that a round 0 was re-run", out.Message)
	}
	na := out.NextAction
	if na == nil || na.Action != "fishhawk_await_review" || na.Params["run_id"] != runID.String() || na.Params["stage"] != "implement" {
		t.Fatalf("next_action = %+v, want fishhawk_await_review{run_id, stage=implement}", na)
	}
	if !strings.Contains(na.Precondition, "first consolidated") {
		t.Errorf("next_action.precondition = %q, want the first-round precondition", na.Precondition)
	}
}

// TestRerunReview_EmptyRunIDFallsBackToInput: a body without run_id (an older
// or partial response) still reports the requested run, so next_action never
// carries an empty run_id.
func TestRerunReview_EmptyRunIDFallsBackToInput(t *testing.T) {
	runID := uuid.New()
	stub := &rerunReviewStub{body: `{"stage":"implement","rerun_of_sequence":3,"new_round_sequence":9,"configured_agents":1}`}
	r := stub.resolver(t)

	_, out, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("rerunReview: %v", err)
	}
	if out.Result.RunID != runID.String() {
		t.Errorf("result.run_id = %q, want the input run %s", out.Result.RunID, runID)
	}
	if out.NextAction == nil || out.NextAction.Params["run_id"] != runID.String() {
		t.Errorf("next_action = %+v, want run_id %s", out.NextAction, runID)
	}
}

// TestRerunReview_BadUUIDRefusedLocally: an invalid run id never reaches the
// backend.
func TestRerunReview_BadUUIDRefusedLocally(t *testing.T) {
	stub := &rerunReviewStub{body: `{}`}
	r := stub.resolver(t)

	_, _, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: "not-a-uuid"})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want the local UUID refusal", err)
	}
	if len(stub.requests) != 0 {
		t.Errorf("the malformed id reached the backend: %v", stub.requests)
	}
}

// TestRerunReview_RefusalsSurfaceVerbatimWithHint: every backend refusal is a
// tool error carrying the backend code and details verbatim — never a false
// success — plus the remedy hint for the codes that have one.
func TestRerunReview_RefusalsSurfaceVerbatimWithHint(t *testing.T) {
	description := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_rerun_review")), " ")
	for state, hints := range map[string][]string{
		"failed":     {"rerun_failed_verify", "infrastructure", "reason", "non-agent operator credential", "operator_concern", "budget"},
		"in_flight":  {"may have started", "await", "pass"},
		"unverified": {"plain confirmed", "fishhawk_rebase_run_branch"},
		"unreadable": {"retry the read"},
		"passed":     {"Advance", "fishhawk_rebase_run_branch"},
	} {
		t.Run(state, func(t *testing.T) {
			detail := `"merge_candidate_state":"` + state + `","reason":"fanin_verify_held"`
			stub := &rerunReviewStub{status: 502, body: `{"error":{"code":"review_rerun_not_started","message":"held","details":{` + detail + `}}}`}
			_, out, err := stub.resolver(t).rerunReview(t.Context(), nil, RerunReviewInput{RunID: uuid.NewString()})
			if err == nil || out.NextAction != nil || !strings.Contains(err.Error(), detail) || !strings.Contains(err.Error(), "review_rerun_not_started") {
				t.Fatalf("want verbatim refusal, got %+v, %v", out, err)
			}
			for _, hint := range append(hints, "no round started") {
				if !strings.Contains(err.Error(), hint) || !strings.Contains(description, hint) || !strings.Contains(description, state) {
					t.Errorf("check shipped fishhawk_rerun_review description, remedy and docs/api/v0.{md,openapi.yaml} for %s: missing %q, error %v", state, hint, err)
				}
			}
			if state != "failed" && strings.Contains(err.Error(), "fishhawk_fixup_stage") {
				t.Errorf("spurious repair: %v", err)
			}
		})
	}
	cases := []struct {
		status int
		code   string
		detail string
		hint   string
	}{
		{http.StatusConflict, "no_review_round", "", "nothing to re-run"},
		{http.StatusConflict, "review_round_in_flight", `"reason":"round_unsettled"`, "fishhawk_reconcile_reviews"},
		{http.StatusConflict, "review_round_has_verdict", `"verdicts":1`, "needs no re-run"},
		{http.StatusConflict, "review_rerun_ineligible", `"reason":"gating_authority"`, "fishhawk_rebase_run_branch"},
		{http.StatusInternalServerError, "review_rerun_check_failed", "", "pinned workflow"},
		{http.StatusBadGateway, "review_rerun_not_started", `"reason":"forge_compare_unavailable"`, "call fishhawk_rerun_review again"},
		// The conflict-head arm (#4795): an arm refusal carries
		// details.conflict_resolution_sequence and its reason-specific remedy.
		{http.StatusConflict, "review_rerun_ineligible", `"conflict_resolution_sequence":7,"head_sha":"m1","reason":"conflict_base_unresolved"`, "fishhawk_fixup_stage on the implement stage"},
		{http.StatusConflict, "review_rerun_ineligible", `"conflict_resolution_sequence":7,"head_sha":"m1","reason":"superseded_by_fixup"`, "fishhawk_fixup_stage on the implement stage"},
		{http.StatusConflict, "review_rerun_ineligible", `"conflict_resolution_sequence":7,"head_sha":"m1","reason":"conflict_head_moved"`, "no longer carries that merge head"},
		{http.StatusForbidden, "operator_agent_forbidden", "", ""},
		{http.StatusNotFound, "run_not_found", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			details := "{}"
			if tc.detail != "" {
				details = "{" + tc.detail + "}"
			}
			stub := &rerunReviewStub{status: tc.status, body: `{"error":{"code":"` + tc.code + `","message":"refused","details":` + details + `}}`}
			r := stub.resolver(t)

			_, out, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: uuid.NewString()})
			if err == nil {
				t.Fatalf("want a tool error for %s, got output %+v", tc.code, out)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.code) {
				t.Errorf("error = %q, want the backend code %s verbatim", msg, tc.code)
			}
			if tc.detail != "" && !strings.Contains(msg, tc.detail) {
				t.Errorf("error = %q, want the details %s verbatim", msg, tc.detail)
			}
			if tc.hint != "" && !strings.Contains(msg, tc.hint) {
				t.Errorf("error = %q, want the remedy hint %q", msg, tc.hint)
			}
			if tc.hint == "" && strings.Contains(msg, " — ") {
				t.Errorf("error = %q, want no remedy hint for %s", msg, tc.code)
			}
			if out.NextAction != nil {
				t.Errorf("next_action = %+v on a refusal, want none", out.NextAction)
			}
		})
	}
}

// TestRerunReview_TransportErrorSurfaces: a non-apiError failure (the backend
// unreachable) is still a tool error, with no hint.
func TestRerunReview_TransportErrorSurfaces(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r := newResolver(ts, nil)
	ts.Close()

	_, _, err := r.rerunReview(context.Background(), nil, RerunReviewInput{RunID: uuid.NewString()})
	if err == nil || !strings.HasPrefix(err.Error(), "rerun review: ") {
		t.Fatalf("err = %v, want a wrapped transport error", err)
	}
}

// TestRerunReviewRefusalHint pins the pure hint table, including the empty
// default.
func TestRerunReviewRefusalHint(t *testing.T) {
	for _, code := range []string{"no_review_round", "review_round_in_flight", "review_round_has_verdict", "review_rerun_ineligible", "review_rerun_not_started"} {
		if rerunReviewRefusalHint(code) == "" {
			t.Errorf("hint(%s) is empty, want a remedy", code)
		}
	}
	if got := rerunReviewRefusalHint("insufficient_scope"); got != "" {
		t.Errorf("hint(insufficient_scope) = %q, want empty", got)
	}
	// The conflict-head arm's reason hints (#4795).
	for _, reason := range []string{"conflict_base_unresolved", "superseded_by_fixup"} {
		if got := rerunConflictArmHint(reason); !strings.Contains(got, "fishhawk_fixup_stage") {
			t.Errorf("arm hint(%s) = %q, want it to name fishhawk_fixup_stage", reason, got)
		}
	}
	if got := rerunConflictArmHint("conflict_head_moved"); got == "" {
		t.Error("arm hint(conflict_head_moved) is empty, want a remedy")
	}
	if got := rerunConflictArmHint("gating_authority"); got != "" {
		t.Errorf("arm hint(gating_authority) = %q, want empty (the generic hint applies)", got)
	}
}

// TestRerunReview_ConflictResolutionMessage (#4795): a 200 from the
// conflict-head arm decodes round_origin / head_sha / round_already_started
// and names the merge head — "started a full-diff conflict-resolution" round,
// or "joined" the automatic dispatch's round — never a re-run of "round 0" or
// a decomposed parent's FIRST consolidated round.
//
// COUNTERFACTUAL: drop the conflict_resolution cases in rerunReview → the
// message falls to the first-consolidated-round wording → RED.
func TestRerunReview_ConflictResolutionMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joined bool
		want   string
	}{
		{"started", false, "started a full-diff conflict-resolution implement-review round on merge head mergeH1"},
		{"joined", true, "joined the conflict-resolution round already started on head mergeH1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			joined := "false"
			if tc.joined {
				joined = "true"
			}
			stub := &rerunReviewStub{body: `{"run_id":"` + runID.String() + `","stage":"implement","stage_id":"s1","rerun_of_sequence":0,"new_round_sequence":31,"configured_agents":1,"round_origin":"conflict_resolution","head_sha":"mergeH1","round_already_started":` + joined + `}`}
			_, out, err := stub.resolver(t).rerunReview(context.Background(), nil, RerunReviewInput{RunID: runID.String()})
			if err != nil {
				t.Fatalf("rerunReview: %v", err)
			}
			if out.Result.RoundOrigin != "conflict_resolution" || out.Result.HeadSHA != "mergeH1" || out.Result.RoundAlreadyStarted != tc.joined {
				t.Errorf("result = %+v, want the arm fields decoded", out.Result)
			}
			if !strings.Contains(out.Message, tc.want) || !strings.Contains(out.Message, "round 31") {
				t.Errorf("message = %q, want %q and round 31", out.Message, tc.want)
			}
			if strings.Contains(out.Message, "FIRST consolidated") || strings.Contains(out.Message, "round 0") {
				t.Errorf("message = %q, want no first-round or round-0 wording", out.Message)
			}
			if out.NextAction == nil || out.NextAction.Action != "fishhawk_await_review" || out.NextAction.Params["stage"] != "implement" {
				t.Errorf("next_action = %+v, want fishhawk_await_review stage=implement", out.NextAction)
			}
		})
	}
}
