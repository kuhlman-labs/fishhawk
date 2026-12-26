package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// watch_traffic_descriptions_test.go pins the officer-of-the-watch rules the
// two promotion tools' descriptions carry since the promotion verbs went live
// for a watch seat (E5715.1 / #6019, ADR-151 D2(c)), and the promote message
// for a watch caller whose host-scoped group counts the server withheld
// (approval condition T3). A watch session reads a tool description to learn
// what the server will refuse, so each rule the handler enforces is named
// here by its refusal code and its reason.
//
// Counterfactual: reverting either description's watch paragraph turns this
// test RED, naming the missing rule.

// watchPromoteRules are the rules both promotion descriptions must state.
var watchPromoteRules = []struct{ rule, anchor string }{
	{"the watch arm is named", "officer of the watch"},
	{"the grant it needs", "promotion grant"},
	{"the latest non-agent promotion refusal", "watch_promotion_past_human_promotion"},
	{"the latest-row rule", "latest promotion was not an agent's"},
	{"the unrecorded promotion refusal", "promotion_record_missing"},
	{"the notice obligation to every affected run", "owes a run-anchored notice to the operator of every run it affects"},
	{"the delivery guarantee", "at least once"},
	{"the next-admission rule", "takes effect at the next admission"},
	{"the retryable unverifiable refusal", "watch_promotion_unverifiable"},
	{"the retired seat refusal", "watch_seat_retired"},
	{"the grant refusal", "watch_grant_not_held"},
}

// watchPromoteToolRules are each tool's own rules.
var watchPromoteToolRules = map[string][]struct{ rule, anchor string }{
	"fishhawk_promote_merge_queue_entry": {
		{"the in-flight pass refusal", "watch_promotion_invalidates_pass"},
		{"the in-flight pass reason", "never cancels an in-flight pass"},
		{"the refusal's run list", "invalidated_run_ids"},
	},
	"fishhawk_promote_queued_stage": {
		{"the held verify pass refusal", "watch_promotion_not_granted"},
		{"the held verify pass reason", "never promotes a held verify pass"},
		{"the cross-repository waiter refusal", "watch_promotion_crosses_repository"},
		{"the repository binding", "watch_repository_mismatch"},
		{"the A7 head-of-line exemption (approval condition T1)", "an a7 promote does not count as a non-agent promotion"},
		{"the campaign-hotfix promotion stands (approval condition T1)", "campaign-hotfix auto-promote"},
		{"the host-scoped group withholding (approval condition T3)", "withholds limit, old_position, new_position and holders"},
	},
}

func TestWatchTrafficDescriptions_NameEveryWatchRule(t *testing.T) {
	tools := fixupGuidanceTools(t)
	for name, own := range watchPromoteToolRules {
		desc := fixupGuidanceDescription(t, tools, name)
		for _, r := range append(append([]struct{ rule, anchor string }{}, watchPromoteRules...), own...) {
			if !strings.Contains(desc, fixupGuidanceFlatten(r.anchor)) {
				t.Errorf("%s description does not state %s (want %q):\n%s", name, r.rule, r.anchor, desc)
			}
		}
	}
	// The merge-queue arm has no A7 exemption: only the stage arm's
	// head-of-line row is passable, so the merge-queue description must not
	// claim one.
	if desc := fixupGuidanceDescription(t, tools, "fishhawk_promote_merge_queue_entry"); strings.Contains(desc, "head_of_line") {
		t.Errorf("fishhawk_promote_merge_queue_entry description names the A7 head-of-line exemption, which only the stage arm applies:\n%s", desc)
	}
}

// TestPromoteQueuedStage_WatchWithheldCountsMessage (approval condition T3,
// the MCP output surface): when the server withheld a host-scoped group's
// counts from a watch caller (limit, old_position and new_position zero,
// holders empty), the tool's message names no position, limit or holder and
// says the counts are withheld, for both the promoted and the unchanged
// answer. Counterfactual: dropping the withheld branch renders "from position
// 0 to 0" and "of the group's 0 slot(s)": RED.
func TestPromoteQueuedStage_WatchWithheldCountsMessage(t *testing.T) {
	for _, promoted := range []bool{true, false} {
		stageID, runID := uuid.NewString(), uuid.NewString()
		body := `{"stage_id":"` + stageID + `","run_id":"` + runID + `","group":"local-implement:h1","limit":0,"promoted":false,` +
			`"old_position":0,"new_position":0,"holders":[]}`
		if promoted {
			body = strings.Replace(body, `"promoted":false`, `"promoted":true`, 1)
			body = strings.Replace(body, `"holders":[]}`, `"holders":[],"audit_sequence":42}`, 1)
		}
		r := (&promoteStub{body: body, stagesBody: `[]`}).resolver(t)
		_, out, err := r.promoteQueuedStage(context.Background(), nil, PromoteQueuedStageInput{StageID: stageID, Reason: "watch"})
		if err != nil {
			t.Fatalf("promoted=%v: promoteQueuedStage: %v", promoted, err)
		}
		if out.Result.Limit != 0 || out.Result.OldPosition != 0 || out.Result.NewPosition != 0 || len(out.Result.Holders) != 0 {
			t.Fatalf("promoted=%v: result = %+v, want the withheld counts passed through as zero", promoted, out.Result)
		}
		for _, leak := range []string{"position 0", "0 slot", "already first"} {
			if strings.Contains(out.Message, leak) {
				t.Errorf("promoted=%v: message %q renders a withheld count (%q)", promoted, out.Message, leak)
			}
		}
		if !strings.Contains(out.Message, "withheld from a watch seat on a host-scoped group") {
			t.Errorf("promoted=%v: message %q does not say the counts are withheld", promoted, out.Message)
		}
		if promoted && !strings.Contains(out.Message, "audit sequence 42") {
			t.Errorf("message %q does not name the act's audit sequence", out.Message)
		}
	}
}
