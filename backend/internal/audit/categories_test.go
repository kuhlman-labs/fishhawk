package audit

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestIsKnownCategory pins membership for a sample of real canonical
// categories (true) and garbage / wrong-surface strings (false). The
// scope_amendment_pending case is the #1764 reproduction: the runner-log
// event string is NOT a known audit category, so a wait armed on it must be
// rejectable.
func TestIsKnownCategory(t *testing.T) {
	known := []string{
		"scope_amendment_requested",
		"implement_reviewed",
		"plan_reviewed",
		"fixup_pushed",
		"acceptance_outcome_recorded",
		"plan_review_started",
		"plan_review_failed",
		"plan_review_skipped",
		"run_completed",
		"deployment_outcome_recorded",
		"run_revived",
		"merge_verdict_recorded",   // E48.7 / #1954 operator merge-verdict chain entry
		"grooming_report_recorded", // E54.3 / #2235 grooming_report ingest entry
		"grooming_churn_filtered",  // E54.8 / #2240 churn-guard verdict entry
		"grooming_apply_started",   // E54.77 / #3232 once-per-apply progress denominator
		// E64.62 / #3202 bounded conflict-resolution pass: the trigger the
		// rebase verb's 202 arm writes, and the failure that CONSUMES it.
		"stage_conflict_resolution_triggered",
		"stage_conflict_resolution_failed",
		"conflict_resolution_pushed",
		// #4795: the conflict-resolution report's automatic review skip row.
		"conflict_resolution_review_skipped",
		// #2292 push-notification claim + failure rows (travel together).
		"push_notification_sent",
		"push_notification_failed",
	}
	for _, c := range known {
		if !IsKnownCategory(c) {
			t.Errorf("IsKnownCategory(%q) = false, want true (canonical category missing from registry)", c)
		}
	}

	unknown := []string{
		"scope_amendment_pending", // the #1764 runner-log event, NOT an audit category
		"implement_review",        // truncated
		"",                        // empty
		"garbage_not_a_category",
		// #3202 near-misses: the runner-side refusal reason and a truncation of
		// the trigger category are NOT audit categories.
		"conflict_resolution_residual_marker",
		"stage_conflict_resolution",
		"IMPLEMENT_REVIEWED", // wrong case
	}
	for _, c := range unknown {
		if IsKnownCategory(c) {
			t.Errorf("IsKnownCategory(%q) = true, want false", c)
		}
	}
}

// TestSuggestCategories_RanksNearest is the #1764 reproduction: the
// misspelled/wrong-surface "scope_amendment_pending" must surface the real
// "scope_amendment_requested" among its nearest suggestions, so the operator
// who typed the runner-log event string is pointed at the audit category.
//
// Note the plan's prose asserted "requested first"; with the full registry
// that is mechanically not the closest by Levenshtein — the equally-real
// "scope_amendment_decided" (suffix edit "pending"→"decided" = 6) beats
// "pending"→"requested" (= 8). Both are correct scope_amendment_* siblings
// and both land in the top suggestions, which is the property that matters:
// the fail-loud message names the right family. We assert membership among
// the three nearest rather than distorting the specified metric or dropping a
// genuine category to force a first-place tie. Since #4127 registered
// scope_amendment_lapsed ("pending"→"lapsed" is also nearer than
// "requested"), the measured top three are [decided lapsed requested]: all
// three suggestions are scope_amendment_* siblings and requested is among them.
func TestSuggestCategories_RanksNearest(t *testing.T) {
	got := SuggestCategories("scope_amendment_pending", 4)
	if len(got) == 0 {
		t.Fatal("SuggestCategories returned no suggestions")
	}
	if len(got) > 4 {
		t.Errorf("returned %d suggestions, want <= 4", len(got))
	}
	// Every suggestion is a scope_amendment_* sibling, and
	// scope_amendment_requested is among them — the operator sees it and
	// fixes the wrong-surface string.
	found := false
	for _, c := range got {
		if !strings.HasPrefix(c, "scope_amendment_") {
			t.Errorf("suggestion %q is not a scope_amendment_* sibling; got=%v", c, got)
		}
		if c == "scope_amendment_requested" {
			found = true
		}
	}
	if !found {
		t.Errorf("scope_amendment_requested not among the four nearest suggestions; got=%v", got)
	}
	// #4679: the newest sibling is reachable by its own near-miss.
	if near := SuggestCategories("scope_amendment_refuse", 3); len(near) == 0 || near[0] != "scope_amendment_refused" {
		t.Errorf("SuggestCategories(scope_amendment_refuse) = %v, want scope_amendment_refused first", near)
	}
}

// TestSuggestCategories_MaxCapAndDeterminism proves the max cap is honored
// and the ranking is deterministic across repeated calls (stable tie-break).
func TestSuggestCategories_MaxCapAndDeterminism(t *testing.T) {
	if got := SuggestCategories("plan_reviewd", 0); got != nil {
		t.Errorf("max=0 must return nil, got %v", got)
	}
	if got := SuggestCategories("plan_reviewd", -1); got != nil {
		t.Errorf("negative max must return nil, got %v", got)
	}

	first := SuggestCategories("plan_reviewd", 5)
	if len(first) != 5 {
		t.Fatalf("max=5 returned %d suggestions, want exactly 5", len(first))
	}
	// A near-miss of "plan_reviewed" should rank it first.
	if first[0] != "plan_reviewed" {
		t.Errorf("nearest to plan_reviewd = %q, want plan_reviewed; full=%v", first[0], first)
	}
	for i := 0; i < 5; i++ {
		again := SuggestCategories("plan_reviewd", 5)
		if len(again) != len(first) {
			t.Fatalf("non-deterministic length: %d vs %d", len(again), len(first))
		}
		for j := range first {
			if again[j] != first[j] {
				t.Fatalf("non-deterministic order at %d: %q vs %q", j, again[j], first[j])
			}
		}
	}

	// A max larger than the registry returns the whole registry, not a panic.
	all := SuggestCategories("x", len(KnownCategories)+50)
	if len(all) != len(KnownCategories) {
		t.Errorf("oversized max returned %d, want the full registry size %d", len(all), len(KnownCategories))
	}
}

// TestKnownCategoryList_NonEmptyAndSorted asserts the exported sorted view
// is non-empty, sorted, and a defensive copy (mutating it does not corrupt
// the shared registry order).
func TestKnownCategoryList_NonEmptyAndSorted(t *testing.T) {
	list := KnownCategoryList()
	if len(list) == 0 {
		t.Fatal("KnownCategoryList is empty")
	}
	if len(list) != len(KnownCategories) {
		t.Errorf("list length %d != map length %d", len(list), len(KnownCategories))
	}
	if !sort.StringsAreSorted(list) {
		t.Errorf("KnownCategoryList is not sorted: %v", list)
	}
	// Every listed entry is a known category and vice versa.
	for _, c := range list {
		if !IsKnownCategory(c) {
			t.Errorf("listed category %q is not IsKnownCategory", c)
		}
	}

	// Mutating the returned slice must not affect a subsequent call.
	list[0] = "zzz_mutated"
	fresh := KnownCategoryList()
	if fresh[0] == "zzz_mutated" {
		t.Error("KnownCategoryList returned a shared backing array; callers can corrupt it")
	}
}

// TestKnownCategories_AcceptanceReopenAwaitingOperator pins the #5308 category:
// server/acceptance.go appends it when a fix-up push re-opened an acceptance
// stage no dispatcher will run, and an unregistered category would redden
// TestKnownCategoriesCoversEmittedCategories and be un-awaitable.
func TestKnownCategories_AcceptanceReopenAwaitingOperator(t *testing.T) {
	if !IsKnownCategory("acceptance_reopen_awaiting_operator") {
		t.Fatal("acceptance_reopen_awaiting_operator is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CampaignDriverActAwaitingOperator pins the #5562 page
// category: server/campaign_gate_outcome.go appends it when a campaign-driver
// act parks a stage no dispatcher will spawn, and an unregistered category
// would redden TestKnownCategoriesCoversEmittedCategories and be un-awaitable.
func TestKnownCategories_CampaignDriverActAwaitingOperator(t *testing.T) {
	if !IsKnownCategory("campaign_driver_act_awaiting_operator") {
		t.Fatal("campaign_driver_act_awaiting_operator is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CampaignDependenciesDropped pins the #4512 edge-drop
// category: server/campaign_drop_dependencies.go appends it before commit and
// fails the drop closed when it cannot, so an unregistered category would
// redden TestKnownCategoriesCoversEmittedCategories and be un-awaitable.
func TestKnownCategories_CampaignDependenciesDropped(t *testing.T) {
	if !IsKnownCategory("campaign_dependencies_dropped") {
		t.Fatal("campaign_dependencies_dropped is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_StallWatchPages pins the two #5497 stall-watch page
// categories: server/stall_watch.go and server/stall_watch_children.go append
// them, and an unregistered category would redden
// TestKnownCategoriesCoversEmittedCategories and be un-awaitable.
func TestKnownCategories_StallWatchPages(t *testing.T) {
	for _, c := range []string{"stage_failed_awaiting_operator", "child_dispatch_awaiting_operator"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_CaptainRequest pins the five E119.1 / #5933 (ADR-159 D1
// Storage) categories captainrequest.Desk appends on the global chain. An
// unregistered one would be un-awaitable and would redden
// TestKnownCategoriesCoversEmittedCategories once a writer emits it.
// COUNTERFACTUAL: delete any one map entry and this test goes red.
func TestKnownCategories_CaptainRequest(t *testing.T) {
	for _, c := range []string{
		"captain_request_raised", "captain_request_answered", "captain_request_withdrawn",
		"captain_request_dismissed", "captain_request_retired",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_CaptainRequestRefused pins the #5934 refusal row the
// captain-request route guards append, and its INTERIM ADR-106
// classification, so E89 #4537 can absorb it: the registry line must say
// INTERNAL, withheld from callers without read:audit, run-bound READABLE with
// the exact payload statement, that the actor_subject names the refused
// identity (for a run-bound token, that run's id), and interim ADR-106.
// Counterfactual: delete the map entry, or drop any pinned phrase from its
// line, and this test goes RED naming it.
func TestKnownCategories_CaptainRequestRefused(t *testing.T) {
	const c = "captain_request_refused"
	if !IsKnownCategory(c) {
		t.Fatalf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
	}
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), strconv.Quote(c)+":") {
			line = l
			break
		}
	}
	for _, want := range []string{
		"INTERNAL",
		"run-bound READABLE (payload: refused_actor, code, method, fixed verb label; no request text, no other run id)",
		"withheld from callers without read:audit",
		"the actor_subject names the refused identity, for a run-bound token that run's id",
		"interim ADR-106",
		"#4537",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("%s registry line = %q; want it to say %q", c, line, want)
		}
	}
}

// TestKnownCategories_EscalationFired registers the E53.4 / #2227 category so
// an operator can await it. An unregistered category is an un-awaitable audit
// stream, which would leave "the operator sees why a gate got stricter" only
// half true — and categories_completeness_test.go's AST sweep fails the build
// on a category backend code emits but the registry omits.
func TestKnownCategories_EscalationFired(t *testing.T) {
	if !IsKnownCategory("escalation_fired") {
		t.Fatal("escalation_fired is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CrewEscalationPage pins the E116.16 / #5769 category:
// server/crew_escalation_page.go appends it on the global chain once per
// repository-anchored root escalation to the captain. An unregistered category
// reddens TestKnownCategoriesCoversEmittedCategories and is un-awaitable. It
// is INTERNAL, so it must NOT be an issue-comment activity category.
func TestKnownCategories_CrewEscalationPage(t *testing.T) {
	if !IsKnownCategory("crew_escalation_page") {
		t.Fatal("crew_escalation_page is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_EscapeRecorded pins the E94.3 / #4694 category: the
// escape verb (server/escape.go) appends it on every birth and closure, and an
// unregistered category reddens TestKnownCategoriesCoversEmittedCategories and
// is un-awaitable. It is INTERNAL, so it must NOT be an issue-comment activity
// category.
func TestKnownCategories_EscapeRecorded(t *testing.T) {
	if !IsKnownCategory("escape_recorded") {
		t.Fatal("escape_recorded is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_DelegationShadowEvaluated pins the E82.1 / #3778
// category: the shadow stamp's emit site (server/delegation_shadow.go) writes
// it after every human decision on a delegable class, and an unregistered
// category would redden TestKnownCategoriesCoversEmittedCategories and leave
// the E82 record un-awaitable.
func TestKnownCategories_DelegationShadowEvaluated(t *testing.T) {
	if !IsKnownCategory("delegation_shadow_evaluated") {
		t.Fatal("delegation_shadow_evaluated is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_StagePermissionsDeclared pins the E53.5 / #2228 category:
// the run-creation emitter writes it once per run whose workflow declares any
// stage `permissions`/`egress` block, and an unregistered category is
// un-awaitable, which would leave the "surfaced" half of the acceptance
// criterion untrue.
func TestKnownCategories_StagePermissionsDeclared(t *testing.T) {
	if !IsKnownCategory("stage_permissions_declared") {
		t.Fatal("stage_permissions_declared is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_AgentRequestFailedAlert pins the E48.66 / #2494
// category: the cost-ledger check writes it when an in-window cost row
// carried a placeholder model id (a request that never reached a model)
// rather than an unpriced real model. An unregistered category is
// un-awaitable — an operator could not arm fishhawk_await_audit on the new
// alert, so a failed request would be as undiagnosable as the
// unpriced_model_alert mislabel it replaces — and
// categories_completeness_test.go's AST sweep would fail the build on the
// emit site in trace.go.
// TestKnownCategories_CampaignAutoStartRefused pins the E88.1 / #4525
// category the campaign driver records when a running campaign cannot be
// auto-started: an unregistered category is un-awaitable through
// fishhawk_await_audit, and categories_completeness_test.go's AST sweep fails
// the build on the driver's emit site.
func TestKnownCategories_CampaignAutoStartRefused(t *testing.T) {
	if !IsKnownCategory("campaign_auto_start_refused") {
		t.Fatal("campaign_auto_start_refused is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CampaignGateDecisionRequired pins the E88.4 / #4528
// run-chain marker the campaign driver appends once per DecisionRequired
// occurrence; an unregistered category is un-awaitable.
func TestKnownCategories_CampaignGateDecisionRequired(t *testing.T) {
	if !IsKnownCategory("campaign_gate_decision_required") {
		t.Fatal("campaign_gate_decision_required is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CampaignGateDecisionCleared pins the E88.4 / #4528
// run-chain row that clears a recorded decision marker.
func TestKnownCategories_CampaignGateDecisionCleared(t *testing.T) {
	if !IsKnownCategory("campaign_gate_decision_cleared") {
		t.Fatal("campaign_gate_decision_cleared is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_CrewEscalationDecisionRefused pins the #5927 global-chain
// row the crew-escalation ruling verb writes when it refuses an agent identity.
func TestKnownCategories_CrewEscalationDecisionRefused(t *testing.T) {
	if !IsKnownCategory("crew_escalation_decision_refused") {
		t.Fatal("crew_escalation_decision_refused is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

func TestKnownCategories_AgentRequestFailedAlert(t *testing.T) {
	if !IsKnownCategory("agent_request_failed_alert") {
		t.Fatal("agent_request_failed_alert is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_AcceptanceTriageArbitrated pins the E66.37 / #2474
// category: the operator-only arbitration endpoint writes it to discharge a
// paged acceptance triage, and an unregistered category is un-awaitable — an
// operator could not arm fishhawk_await_audit on their own discharge, and
// categories_completeness_test.go's AST sweep would fail the build the moment
// the emit site lands.
func TestKnownCategories_AcceptanceTriageArbitrated(t *testing.T) {
	if !IsKnownCategory("acceptance_triage_arbitrated") {
		t.Fatal("acceptance_triage_arbitrated is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_PlanMissingRequiredTests pins the E67.35 / #2660
// category: the plan-approval required-tests gate writes it when it refuses
// an approve whose effective scope declares no test-shaped path while the
// implement stage requires tests_added_or_updated. An unregistered category
// is un-awaitable — an operator could not arm fishhawk_await_audit on their
// own refusal — and categories_completeness_test.go's AST sweep would fail
// the build the moment the emit site lands.
func TestKnownCategories_PlanMissingRequiredTests(t *testing.T) {
	if !IsKnownCategory("plan_missing_required_tests") {
		t.Fatal("plan_missing_required_tests is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_PlanCommentOnlyOverrideRefused pins the E67.35 /
// #2660 categorical refusal marker: --comment-only cannot authorize a scope
// carrying a non-.go testable-source path, and the refusal must be readable
// from the run record.
func TestKnownCategories_PlanCommentOnlyOverrideRefused(t *testing.T) {
	if !IsKnownCategory("plan_comment_only_override_refused") {
		t.Fatal("plan_comment_only_override_refused is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_PlanCommentOnlyOverrideAcknowledged pins the E67.35 /
// #2660 honored-override marker, which records that the override covers the
// plan gate only — the implement stage re-derives the comment-only verdict
// from the REAL diff.
func TestKnownCategories_PlanCommentOnlyOverrideAcknowledged(t *testing.T) {
	if !IsKnownCategory("plan_comment_only_override_acknowledged") {
		t.Fatal("plan_comment_only_override_acknowledged is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_FixupReportingObligationUndelivered pins the E67.66 /
// #2737 category: the implement-review assembly path writes it when a fix-up
// pass leaves a routed REPORTING obligation without a valid `met` self-report.
// An unregistered category is un-awaitable (fishhawk_await_audit would reject a
// wait armed on it) AND unfilterable via GET /v0/runs/{run_id}/audit?category=,
// which would leave the "an operator sees the omission at the gate without
// reading the PR" half of the acceptance criterion untrue — and
// categories_completeness_test.go's AST sweep fails the build on a category
// backend code emits but the registry omits.
// TestKnownCategories_FixupConcernUnattempted pins the #2896 advisory
// pre-review signal's category: the implement review appends
// fixup_concern_unattempted when a fix-up pass left the files a routed
// concern's instruction text named entirely untouched. Unregistered it would be
// unwaitable via fishhawk_await_audit and unfilterable via
// GET /v0/runs/{run_id}/audit?category=, which is the operator-facing half of
// the signal.
func TestKnownCategories_FixupConcernUnattempted(t *testing.T) {
	if !IsKnownCategory("fixup_concern_unattempted") {
		t.Fatal("fixup_concern_unattempted is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

func TestKnownCategories_FixupReportingObligationUndelivered(t *testing.T) {
	if !IsKnownCategory("fixup_reporting_obligation_undelivered") {
		t.Fatal("fixup_reporting_obligation_undelivered is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_FixupReportObligationsDeclared pins the #2737 concurrency
// fix-up's anchor category: the fix-up prompt-serve path appends it to record
// WHICH stage_fixup_triggered entry the served prompt derived its
// reporting-obligation block from, and the implement review resolves that exact
// entry rather than re-selecting the newest one. An unregistered category is
// un-awaitable and unfilterable via GET /v0/runs/{run_id}/audit?category=, and
// categories_completeness_test.go's AST sweep fails the build on a category
// backend code emits but the registry omits.
func TestKnownCategories_FixupReportObligationsDeclared(t *testing.T) {
	if !IsKnownCategory("fixup_report_obligations_declared") {
		t.Fatal("fixup_report_obligations_declared is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_FixupPRBodyUnsatisfiable pins the #2782 routing-time
// advisory category: fixupStageAs appends it when a routed instruction names
// the PR body — a surface the pass cannot write — so the operator sees the
// obligation was structurally impossible. An unregistered category is
// un-awaitable and unfilterable via GET /v0/runs/{run_id}/audit?category=, and
// categories_completeness_test.go's AST sweep fails the build on a category
// backend code emits but the registry omits.
func TestKnownCategories_FixupPRBodyUnsatisfiable(t *testing.T) {
	if !IsKnownCategory("fixup_pr_body_unsatisfiable") {
		t.Fatal("fixup_pr_body_unsatisfiable is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_GroomingReportRecorded pins E54.3 / #2235's ingest
// category: handleGroomingReport appends it once per persisted grooming_report
// artifact, carrying the content hash and the per-class entry counts #2240's
// churn guard reads. An unregistered category is un-awaitable and unfilterable
// via GET /v0/runs/{run_id}/audit?category=, and categories_completeness_test.go's
// AST sweep fails the build on a category backend code emits but the registry
// omits.
func TestKnownCategories_GroomingReportRecorded(t *testing.T) {
	if !IsKnownCategory("grooming_report_recorded") {
		t.Fatal("grooming_report_recorded is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
	// SuggestCategories must reproduce it from a plausible near-miss, so an
	// operator who armed a wait on the wrong string is pointed at the real one.
	var found bool
	for _, c := range SuggestCategories("grooming_report_created", 5) {
		if c == "grooming_report_recorded" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface grooming_report_recorded",
			"grooming_report_created", SuggestCategories("grooming_report_created", 5))
	}
}

// TestKnownCategories_RunRejectedMissingCharter pins the E54.4 / #2236
// category: the charter admission gate writes it when it refuses a
// grooming run in a repo whose work-management conventions declare no
// charter. An unregistered category is un-awaitable — an operator could not
// arm fishhawk_await_audit on their own refusal — and
// categories_completeness_test.go's AST sweep would fail the build the
// moment the emit site lands.
// TestKnownCategories_GroomingMutationApplied pins E54.5 / #2237's per-mutation
// apply category: workmgmt.ApplyGrooming records one entry per SETTLED
// candidate — applied, failed AND skipped alike — so one category filter
// returns the whole apply. An unregistered category is un-awaitable and
// unfilterable via GET /v0/runs/{run_id}/audit?category=, and
// categories_completeness_test.go's AST sweep fails the build on a category
// backend code emits but the registry omits.
func TestKnownCategories_GroomingMutationApplied(t *testing.T) {
	if !IsKnownCategory("grooming_mutation_applied") {
		t.Fatal("grooming_mutation_applied is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
	// SuggestCategories must reproduce it from a plausible near-miss.
	var found bool
	for _, c := range SuggestCategories("grooming_mutation_recorded", 5) {
		if c == "grooming_mutation_applied" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface grooming_mutation_applied",
			"grooming_mutation_recorded", SuggestCategories("grooming_mutation_recorded", 5))
	}
}

// TestKnownCategories_GroomingApplyCompleted pins E54.5 / #2237's once-per-apply
// summary category, carrying the applied/failed/skipped counts and entry ids.
func TestKnownCategories_GroomingApplyCompleted(t *testing.T) {
	if !IsKnownCategory("grooming_apply_completed") {
		t.Fatal("grooming_apply_completed is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
	var found bool
	for _, c := range SuggestCategories("grooming_apply_complete", 5) {
		if c == "grooming_apply_completed" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface grooming_apply_completed",
			"grooming_apply_complete", SuggestCategories("grooming_apply_complete", 5))
	}
}

// TestKnownCategories_GroomingApplyWindowClosed pins E54.48 / #2991's watermark
// category: the capture/apply concurrency protocol appends it at settlement to
// close a grooming-report artifact's disposition-capture window. An unregistered
// category is un-awaitable and unfilterable via GET /v0/runs/{id}/audit?category=,
// and categories_completeness_test.go's AST sweep fails the build on a category
// backend code emits but the registry omits.
func TestKnownCategories_GroomingApplyWindowClosed(t *testing.T) {
	if !IsKnownCategory("grooming_apply_window_closed") {
		t.Fatal("grooming_apply_window_closed is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
	if GroomingApplyWindowClosedCategory != "grooming_apply_window_closed" {
		t.Errorf("GroomingApplyWindowClosedCategory = %q, want %q", GroomingApplyWindowClosedCategory, "grooming_apply_window_closed")
	}
	var found bool
	for _, c := range SuggestCategories("grooming_apply_window_close", 5) {
		if c == "grooming_apply_window_closed" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface grooming_apply_window_closed",
			"grooming_apply_window_close", SuggestCategories("grooming_apply_window_close", 5))
	}
}

func TestKnownCategories_RunRejectedMissingCharter(t *testing.T) {
	if !IsKnownCategory("run_rejected_missing_charter") {
		t.Fatal("run_rejected_missing_charter is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_GroomingChurnFiltered pins E54.8 / #2240's churn-guard
// category. It is written once per guard pass on the grooming-report ingest
// path and carries #2240 AC1's visible "no changes proposed" outcome, so it is
// the ONE surface an operator arms fishhawk_await_audit on to learn what a
// grooming run actually proposes — as distinct from what the agent emitted. An
// unregistered category is un-awaitable and would 400 a
// GET /v0/runs/{run_id}/audit?category=grooming_churn_filtered.
func TestKnownCategories_GroomingChurnFiltered(t *testing.T) {
	if !IsKnownCategory("grooming_churn_filtered") {
		t.Fatal("grooming_churn_filtered is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
	var found bool
	for _, c := range SuggestCategories("grooming_churn_filter", 5) {
		if c == "grooming_churn_filtered" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface grooming_churn_filtered",
			"grooming_churn_filter", SuggestCategories("grooming_churn_filter", 5))
	}
}

// TestKnownCategories_CampaignGroomingSourceResolved pins the E54.6 / #2238
// registration of campaign_grooming_source_resolved — the audit copy of a
// grooming-sourced campaign's provenance (source run/stage/artifact, report
// content hash, ordered refs, exclusions, limit, acknowledged supersession).
//
// It matters even though the durable record is the campaigns.grooming_source
// column: an unregistered category is UN-AWAITABLE, so
// GET /v0/runs/{run_id}/audit?category=campaign_grooming_source_resolved would
// 400 and an operator could not watch for the provenance row at all.
func TestKnownCategories_CampaignGroomingSourceResolved(t *testing.T) {
	if !IsKnownCategory("campaign_grooming_source_resolved") {
		t.Fatal("campaign_grooming_source_resolved is not in KnownCategories; an audit wait armed on it would be rejected")
	}
	var found bool
	for _, c := range SuggestCategories("campaign_grooming_source", 5) {
		if c == "campaign_grooming_source_resolved" {
			found = true
		}
	}
	if !found {
		t.Errorf("SuggestCategories(%q) = %v, want it to surface campaign_grooming_source_resolved",
			"campaign_grooming_source", SuggestCategories("campaign_grooming_source", 5))
	}
}

// TestKnownCategories_StageBudgetExceeded pins the E48.55 / #2328 category: the
// per-stage budget enforcement path (trace.go checkStageBudget) writes it when
// a stage's summed cost reaches its declared limit_usd ceiling — audit-only in
// advisory mode, alongside the cancel in blocking mode. An unregistered
// category is un-awaitable — an operator could not arm fishhawk_await_audit on
// a stage breach — and categories_completeness_test.go's AST sweep would fail
// the build on the emit site in trace.go.
func TestKnownCategories_StageBudgetExceeded(t *testing.T) {
	if !IsKnownCategory("stage_budget_exceeded") {
		t.Fatal("stage_budget_exceeded is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_StageSupersededByMerge pins the E64.2 / #3083 category:
// the merge-supersede sweep (backend/internal/server/merge_supersede.go) writes
// one entry per stage a merge terminalized as `superseded`. An unregistered
// category is un-awaitable — an operator could not arm fishhawk_await_audit on
// the marker that says WHY their run completed around a parked stage, which is
// the whole point of recording `superseded` instead of laundering the stage
// into `failed`/`cancelled` — and categories_completeness_test.go's AST sweep
// would fail the build on the emit site.
func TestKnownCategories_StageSupersededByMerge(t *testing.T) {
	if !IsKnownCategory("stage_superseded_by_merge") {
		t.Fatal("stage_superseded_by_merge is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeObservationRecorded pins the E64.32 / #3136
// category: the observe half of the #3083 recovery pair
// (backend/internal/server/merge_observation.go) writes one entry per
// operator-invoked merge observation that the forge confirmed. An unregistered
// category is un-awaitable — an operator could not arm fishhawk_await_audit on
// the row that unblocks reconcile-merge — and categories_completeness_test.go's
// AST sweep would fail the build on the emit site.
func TestKnownCategories_MergeObservationRecorded(t *testing.T) {
	if !IsKnownCategory("merge_observation_recorded") {
		t.Fatal("merge_observation_recorded is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_PushResumeE45_86 pins the two categories E45.86 / #3621
// adds. Registration is not cosmetic: the committed-tree verify gate's
// TestKnownCategoriesCoversEmittedCategories fails on an emitted-but-
// unregistered category, and push_resume_checkpoint in particular is
// load-bearing — it is the SEPARATE carrier that keeps a never-pushed commit
// invisible to a reverted backend's pr_open resolver.
func TestKnownCategories_PushResumeE45_86(t *testing.T) {
	for _, c := range []string{"push_resume_checkpoint", "verified_tree_discarded"} {
		if !IsKnownCategory(c) {
			t.Errorf("category %q must be registered in categories.go", c)
		}
	}
}

// TestKnownCategoriesIncludesPushNotificationCategories pins BOTH #2292
// push-notification categories in the registry: the claim row and the
// failure row travel together (the emitter lives in
// internal/issuecomment/push.go). The paired "not activity" assertion lives
// beside activityCategories in internal/issuecomment/push_test.go.
func TestKnownCategoriesIncludesPushNotificationCategories(t *testing.T) {
	for _, c := range []string{"push_notification_sent", "push_notification_failed"} {
		if !IsKnownCategory(c) {
			t.Errorf("IsKnownCategory(%q) = false; register it in categories.go", c)
		}
	}
}

// TestKnownCategories_DigestMarkedRead pins the E75.6 / #3734 category:
// POST /v0/digest/mark-read (server/digest.go) appends one digest_marked_read
// GLOBAL-chain entry BEFORE advancing a captain's read watermark. Unregistered,
// categories_completeness_test.go's AST sweep fails the build on the emit site
// and an operator could not arm fishhawk_await_audit on the mark.
func TestKnownCategories_DigestMarkedRead(t *testing.T) {
	if !IsKnownCategory("digest_marked_read") {
		t.Fatal("digest_marked_read is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_CaptainRecord pins the E76.2 / #3765 captain-record
// categories: backend/internal/captain's Store.Apply appends exactly one of
// these GLOBAL-chain entries per accepted verb, and the current captain is
// derived from them. Unregistered, categories_completeness_test.go's AST sweep
// fails the build on the emit site and an operator could not arm
// fishhawk_await_audit on a handover.
func TestKnownCategories_CaptainRecord(t *testing.T) {
	for _, c := range []string{
		"captain_assigned",
		"captain_claimed",
		"captain_handover_offered",
		"captain_handover_withdrawn",
		"captain_relinquished",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; register it in categories.go", c)
		}
	}
}

// TestKnownCategories_CrewMessage pins the E77.2 / #3736 crew-message
// categories: backend/internal/crewmessage's Mailbox appends exactly one of
// these per send, disposition or round-bound escalation, and Rebuild replays
// them into crew_messages. Unregistered, categories_completeness_test.go's AST
// sweep fails the build on the emit site.
func TestKnownCategories_CrewMessage(t *testing.T) {
	for _, c := range []string{
		"crew_message_sent",
		"crew_message_disposed",
		"crew_message_escalated",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; register it in categories.go", c)
		}
	}
}

// TestKnownCategories_PrecedentSurfaced pins the E75.4 / #3732 category:
// server/gate_precedent.go appends one precedent_surfaced entry per distinct
// precedent block shown at an open human gate (fingerprint-deduped).
// Unregistered, categories_completeness_test.go's AST sweep fails the build on
// the emit site and an operator could not arm fishhawk_await_audit on it.
func TestKnownCategories_PrecedentSurfaced(t *testing.T) {
	if !IsKnownCategory("precedent_surfaced") {
		t.Fatal("precedent_surfaced is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_PrecedentDivergence pins the two E75.5 / #3733
// categories: server/gate_divergence.go appends precedent_divergence when a
// captain's allow-listed decision goes against clear precedent, and the
// answer verb appends precedent_divergence_answered. Both are INTERNAL
// (chain-only; docs/issue-comment-surfaces.md).
func TestKnownCategories_PrecedentDivergence(t *testing.T) {
	for _, c := range []string{"precedent_divergence", "precedent_divergence_answered"} {
		if !IsKnownCategory(c) {
			t.Fatalf("%s is not in KnownCategories; register it in categories.go", c)
		}
	}
}

// TestKnownCategories_CrewMessageDelivered pins the E77.7 / #3741 deferred
// delivery record: backend/internal/server's recordCrewMessagesDelivered
// appends one per signed plan prompt or review round that handed open
// findings/notices to the reading stage's role. Its prior-delivery filter
// reads it back, so an unregistered category would fail the emit site AND
// silently re-deliver to every later stage.
func TestKnownCategories_CrewMessageDelivered(t *testing.T) {
	if !IsKnownCategory("crew_message_delivered") {
		t.Error("crew_message_delivered is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_CrewWorkRequestFiled pins the E77.7 / #3741 record of
// a crew work_request filing exactly one work item (and no run).
func TestKnownCategories_CrewWorkRequestFiled(t *testing.T) {
	if !IsKnownCategory("crew_work_request_filed") {
		t.Error("crew_work_request_filed is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_CrewFindingConverted pins the E77.7 / #3741 record of
// the captain converting a crew finding into a concern.
func TestKnownCategories_CrewFindingConverted(t *testing.T) {
	if !IsKnownCategory("crew_finding_converted") {
		t.Error("crew_finding_converted is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_CrewFindingConvertFailed pins the E77.7 / #3741
// corrective entry: the finding was disposed accepted but the concern insert
// then failed (the concern_defer_failed shape).
func TestKnownCategories_CrewFindingConvertFailed(t *testing.T) {
	if !IsKnownCategory("crew_finding_convert_failed") {
		t.Error("crew_finding_convert_failed is not in KnownCategories; register it in categories.go")
	}
}

// TestKnownCategories_Upkeep pins #3921's four upkeep categories:
// upkeep_report_recorded (the upkeep_report ingest row) and the three the
// later upkeep children emit (upkeep_disposition_recorded from #3923,
// upkeep_finding_filed and upkeep_finding_skipped from #3924), registered
// ahead of their writers so fishhawk_await_audit can arm on them. The
// near-miss upkeep_report (the artifact KIND, not an audit category) must stay
// unknown, so a wait armed on the kind name is refused with a suggestion
// rather than silently never firing.
func TestKnownCategories_Upkeep(t *testing.T) {
	for _, c := range []string{
		"upkeep_report_recorded",
		"upkeep_disposition_recorded",
		"upkeep_finding_filed",
		"upkeep_finding_skipped",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; register it in categories.go", c)
		}
	}
	if IsKnownCategory("upkeep_report") {
		t.Error("upkeep_report (the artifact kind) is registered as an audit category; it must stay unknown")
	}
}

// TestKnownCategories_Comms pins #4012's seven forward-registered comms
// categories (report / capture / watermark rows of the comms window family,
// plus the gather and apply rows), registered ahead of their writers so
// fishhawk_await_audit can arm on them. The near-miss comms_report (the
// artifact KIND, not an audit category) must stay unknown, so a wait armed on
// the kind name is refused with a suggestion rather than silently never
// firing. The three window-family rows are checked through the exported
// constants too, so a constant and its registration cannot drift apart.
//
// Counterfactual: delete any one comms_* map entry from KnownCategories —
// that name's IsKnownCategory returns false and this test goes RED naming it.
func TestKnownCategories_Comms(t *testing.T) {
	for _, c := range []string{
		"comms_scan_gathered",
		"comms_report_recorded",
		"comms_disposition_recorded",
		"comms_apply_window_closed",
		"comms_draft_filed",
		"comms_draft_skipped",
		"comms_apply_completed",
		CommsReportRecordedCategory,
		CommsDispositionRecordedCategory,
		CommsApplyWindowClosedCategory,
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; register it in categories.go", c)
		}
	}
	if IsKnownCategory("comms_report") {
		t.Error("comms_report (the artifact kind) is registered as an audit category; it must stay unknown")
	}
}

// TestKnownCategories_CIRetriggered pins the E83.49 / #4082 category the
// fishhawk_retrigger_ci handler (server/retrigger_ci.go) appends after it
// re-runs a PR's failed CI at the current head. An unregistered category
// would redden TestKnownCategoriesCoversEmittedCategories and leave the
// re-trigger un-awaitable.
//
// Counterfactual: delete the ci_retriggered map entry — this test goes RED.
func TestKnownCategories_CIRetriggered(t *testing.T) {
	if !IsKnownCategory("ci_retriggered") {
		t.Fatal("ci_retriggered is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_RunRevivedOnReopen pins the E83.49 / #4082 category the
// pull_request.reopened handler appends when a quick reopen revives a run its
// PR close cancelled. It is registered ahead of its writer so the reopen
// slice compiles its emitter against an already-registered set.
//
// Counterfactual: delete the run_revived_on_reopen map entry — this test goes
// RED.
func TestKnownCategories_RunRevivedOnReopen(t *testing.T) {
	if !IsKnownCategory("run_revived_on_reopen") {
		t.Fatal("run_revived_on_reopen is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_RunReviveOnReopenRefused pins the E83.49 / #4082
// category the pull_request.reopened handler appends when a reopen of a
// PR-close-cancelled run fails a revive guard, naming the reason.
//
// Counterfactual: delete the run_revive_on_reopen_refused map entry — this
// test goes RED.
func TestKnownCategories_RunReviveOnReopenRefused(t *testing.T) {
	if !IsKnownCategory("run_revive_on_reopen_refused") {
		t.Fatal("run_revive_on_reopen_refused is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeCandidateVerify pins the two E83.33 / #4018
// (ADR-090) categories the merge-candidate verify pass writes
// (server/merge_candidate_verify.go): the durable trigger that re-opens the
// implement stage for a verify-only pass, and the head-bound result that
// consumes it. The merge gate and the decomposed-parent hold both await them,
// so an unregistered category would make every such wait unsatisfiable.
//
// Counterfactual: delete either map entry — this test goes RED.
func TestKnownCategories_MergeCandidateVerify(t *testing.T) {
	for _, c := range []string{
		"stage_merge_candidate_verify_triggered",
		"merge_candidate_verified",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_MergeCandidateQueue pins the four E83.85 / #4200
// (ADR-092) categories the merge-candidate held-pass queue writes
// (server/merge_candidate_queue.go): held, admitted, re-anchored and settled.
// An operator awaiting a hand-off arms fishhawk_await_audit on them, so an
// unregistered category would make that wait unsatisfiable.
//
// Counterfactual: delete any one map entry — this test goes RED.
func TestKnownCategories_MergeCandidateQueue(t *testing.T) {
	for _, c := range []string{
		"merge_candidate_queue_held",
		"merge_candidate_queue_admitted",
		"merge_candidate_queue_reanchored",
		"merge_candidate_queue_settled",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_VerifyFlakeAbsorbed pins the #4229 category the trace
// handler appends at raw upload when the runner absorbed an outside-only verify
// flake (server/verify_flake_absorbed.go). An unregistered category would
// redden TestKnownCategoriesCoversEmittedCategories and make a
// fishhawk_await_audit wait armed on it unsatisfiable.
//
// Counterfactual: delete the map entry — this test goes RED.
func TestKnownCategories_VerifyFlakeAbsorbed(t *testing.T) {
	if !IsKnownCategory("verify_flake_absorbed") {
		t.Fatal("verify_flake_absorbed is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeSettleMembersRefused pins the E39.17 / #4132
// category resolveReviewStageOnMerge's members seam appends
// (server/merge_members.go, mergeSettledMembersAdmit's hold record) when a
// merge on a members-declaring review gate is held because no listed forge
// identity accepted the change. An unregistered category would redden
// TestKnownCategoriesCoversEmittedCategories and make a fishhawk_await_audit
// wait armed on it unsatisfiable.
//
// Counterfactual: delete the map entry — this test goes RED.
func TestKnownCategories_MergeSettleMembersRefused(t *testing.T) {
	if !IsKnownCategory("merge_settle_members_refused") {
		t.Fatal("merge_settle_members_refused is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_StageFixupSuperseded pins the E86.54 / #4391 marker
// rebaseRerunFailedMergeCandidateVerify appends when it supersedes a queued,
// never-dispatched merge-candidate fix-up in place
// (server/merge_candidate_rerun.go). An unregistered category would redden
// TestKnownCategoriesCoversEmittedCategories and make a fishhawk_await_audit
// wait armed on it unsatisfiable.
//
// Counterfactual: delete the map entry — this test goes RED.
func TestKnownCategories_StageFixupSuperseded(t *testing.T) {
	if !IsKnownCategory("stage_fixup_superseded") {
		t.Fatal("stage_fixup_superseded is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_ScopeAmendmentLapsed pins the E83.64 / #4127
// registration: scopeamendment's lapse writes scope_amendment_lapsed, and a
// fishhawk_await_audit wait armed on it must not be refused as unknown.
func TestKnownCategories_ScopeAmendmentLapsed(t *testing.T) {
	if !IsKnownCategory("scope_amendment_lapsed") {
		t.Fatal("scope_amendment_lapsed is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_PlanScopeOverlap pins the E83.60 / #4118 registration:
// handleShipPlan appends plan_scope_overlap when a settling plan shares paths
// with another in-flight run (server/scope_overlap.go), and a
// fishhawk_await_audit wait armed on it must not be refused as unknown.
func TestKnownCategories_PlanScopeOverlap(t *testing.T) {
	if !IsKnownCategory("plan_scope_overlap") {
		t.Fatal("plan_scope_overlap is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeOverlapOverridden pins the E83.61 / #4119
// registration: handleMergeRun appends merge_overlap_overridden when an
// operator overrides the merge overlap guard (server/merge_overlap_guard.go),
// and a fishhawk_await_audit wait (or a category-filtered audit read) armed on
// it must not be refused as unknown.
func TestKnownCategories_MergeOverlapOverridden(t *testing.T) {
	if !IsKnownCategory("merge_overlap_overridden") {
		t.Fatal("merge_overlap_overridden is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeQueueYield pins the E89.28 / #4632 (ADR-112 R3/R5)
// registrations: merge-on-pass, admission and merge_run append
// merge_queue_yielded (server/merge_queue_yield.go), and the yield re-probe
// appends merge_queue_yield_posted and merge_queue_yield_cleared; a
// fishhawk_await_audit wait armed on any of them must not be refused.
func TestKnownCategories_MergeQueueYield(t *testing.T) {
	for _, c := range []string{"merge_queue_yielded", "merge_queue_yield_posted", "merge_queue_yield_cleared"} {
		if !IsKnownCategory(c) {
			t.Fatalf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_MergeQueueEjectedPromoted pins the E87.6 / #4297
// (ADR-093 D4/D7) categories: merge_queue_ejected, the ONE ejection record per
// ejected merge-queue entry (server/merge_queue_eject.go), and the FORWARD
// registration merge_queue_promoted, the promote verb's in-transaction row. An
// unregistered category reddens TestKnownCategoriesCoversEmittedCategories
// and is un-awaitable through fishhawk_await_audit.
func TestKnownCategories_MergeQueueEjectedPromoted(t *testing.T) {
	for _, c := range []string{"merge_queue_ejected", "merge_queue_promoted"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_MergeQueueIntentWithdrawn pins the E87.17 / #4685
// (ADR-112 R3) registration: the withdraw-intent verb appends
// merge_queue_intent_withdrawn inside its withdrawal transaction
// (server/merge_queue_withdraw.go). An unregistered category reddens
// TestKnownCategoriesCoversEmittedCategories and is un-awaitable through
// fishhawk_await_audit.
func TestKnownCategories_MergeQueueIntentWithdrawn(t *testing.T) {
	if !IsKnownCategory("merge_queue_intent_withdrawn") {
		t.Fatal("merge_queue_intent_withdrawn is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeQueueCandidateInvalidated pins the E115.3 / #5646
// (ADR-150 D4, D7) FORWARD registration: mergequeue's InvalidationHook hands
// every invalidated speculative-train candidate to its writer (#5648), which
// appends merge_queue_candidate_invalidated on the invalidated candidate's own
// run chain inside the invalidating transaction. An unregistered category
// reddens TestKnownCategoriesCoversEmittedCategories once the writer lands and
// is un-awaitable through fishhawk_await_audit. The row is run-bound-readable
// under ADR-106 (its payload carries only its own run's candidate, entry and
// head plus the closed D4 cause); the ADR-106 registry flag that will
// classify it does not exist yet (E89).
func TestKnownCategories_MergeQueueCandidateInvalidated(t *testing.T) {
	if !IsKnownCategory("merge_queue_candidate_invalidated") {
		t.Fatal("merge_queue_candidate_invalidated is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeQueueCandidateBuilt pins the E115.5 / #5648
// (ADR-150 D2) registration: the train build appends
// merge_queue_candidate_built on the built entry's own run chain once its
// candidate commit is marked built (server/merge_queue_train_build.go). An
// unregistered category reddens TestKnownCategoriesCoversEmittedCategories
// once the writer lands and is un-awaitable through fishhawk_await_audit. The
// row is run-bound-readable under ADR-106 (its payload carries only its own
// run's candidate, position and head, never another run's id or head and
// never the C(k-1) or C(k) SHAs); the ADR-106 registry flag that will
// classify it does not exist yet (E89).
func TestKnownCategories_MergeQueueCandidateBuilt(t *testing.T) {
	if !IsKnownCategory("merge_queue_candidate_built") {
		t.Fatal("merge_queue_candidate_built is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_MergeQueueResumed pins the E87.7 / #4298 (ADR-093 D8)
// registration: the restart resume appends merge_queue_resumed before every
// action it takes on a live head-of-line entry
// (server/merge_queue_resume_verifying.go). An unregistered category reddens
// TestKnownCategoriesCoversEmittedCategories and is un-awaitable through
// fishhawk_await_audit. The row is run-bound-readable under ADR-106 (its
// payload carries only its own run's ids, pinned server-side by
// TestMergeQueueResumed_PayloadCarriesOnlyOwnRun); the ADR-106 registry flag
// that will classify it does not exist yet (E89).
func TestKnownCategories_MergeQueueResumed(t *testing.T) {
	if !IsKnownCategory("merge_queue_resumed") {
		t.Fatal("merge_queue_resumed is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_ConcernRolledUp pins the E94.1 / #4692 (ADR-117 D2)
// registration: server/concern_rollup.go writes one concern_rolled_up row on
// the parent per import pass that copied child-slice concerns into the parent
// ledger. An unregistered category reddens
// TestKnownCategoriesCoversEmittedCategories and is un-awaitable through
// fishhawk_await_audit. The row carries its child runs' and stages' ids and is
// readable on the parent's per-run chain; the ADR-106 registry flag that will
// classify it does not exist yet.
func TestKnownCategories_ConcernRolledUp(t *testing.T) {
	if !IsKnownCategory("concern_rolled_up") {
		t.Fatal("concern_rolled_up is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_ConcernLabelled pins the E94.8 / #4841 (ADR-117 D1
// phase 3) registration of the relabel verb's two rows: concern_labelled, the
// intent row server/label_concern.go appends BEFORE the write, and
// concern_label_failed, its corrective row after a write that failed once the
// intent was durable. Both are INTERNAL (not issue-comment activity). An
// unregistered category reddens TestKnownCategoriesCoversEmittedCategories and
// is un-awaitable through fishhawk_await_audit.
//
// Counterfactual: delete either map entry from KnownCategories and this test
// goes RED naming it.
func TestKnownCategories_ConcernLabelled(t *testing.T) {
	for _, c := range []string{"concern_labelled", "concern_label_failed"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_AmendmentPark pins the two #5412 amendment-park kinds
// (approval condition 1: the stage_amendment_* names, not scope_amendment_*).
// The stage_ prefix keeps both FARTHER from the wrong-surface string
// "scope_amendment_pending" (Levenshtein 9 and 13) than scope_amendment_requested
// (8), so SuggestCategories(..., 4) still returns today's four scope_amendment_*
// siblings and TestSuggestCategories_RanksNearest keeps max 4 unedited.
func TestKnownCategories_AmendmentPark(t *testing.T) {
	for _, c := range []string{"stage_amendment_parked", "stage_amendment_park_resumed"} {
		if !IsKnownCategory(c) {
			t.Errorf("%q is not registered in KnownCategories", c)
		}
	}
	got := SuggestCategories("scope_amendment_pending", 4)
	want := []string{"scope_amendment_decided", "scope_amendment_refused", "scope_amendment_lapsed", "scope_amendment_requested"}
	gotSet := map[string]bool{}
	for _, c := range got {
		gotSet[c] = true
	}
	for _, c := range want {
		if !gotSet[c] {
			t.Errorf("SuggestCategories(scope_amendment_pending, 4) = %v, want it to keep %q", got, c)
		}
	}
}

// TestKnownCategories_DispatchHoldWatch pins the four #5714 (E116.5, ADR-151
// D2(a)) watch-set dispatch hold kinds (server/run_dispatch_hold_watch.go). An
// unregistered category reddens TestKnownCategoriesCoversEmittedCategories and
// is un-awaitable through fishhawk_await_audit. All four are INTERNAL, so each
// registry line must say INTERNAL and name the kind's run-bound readability
// (reads.go's deny-list enforces it). The paired not-an-activity-category
// assertion (issuecomment.RendersActivity is false) lives in
// server/run_dispatch_hold_watch_test.go, because this package cannot import
// issuecomment.
//
// Counterfactual: delete any of the four map entries, or drop INTERNAL or the
// readability phrase from its comment, and this test goes RED naming it.
func TestKnownCategories_DispatchHoldWatch(t *testing.T) {
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	for c, readability := range map[string]string{
		"run_dispatch_hold_renewed":         "WITHHELD from run-bound readers",
		"run_dispatch_hold_clear_refused":   "run-bound-readable",
		"run_dispatch_hold_notice":          "WITHHELD from run-bound readers",
		"run_dispatch_hold_delay_escalated": "WITHHELD from run-bound readers",
	} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
			continue
		}
		var line string
		for _, l := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), strconv.Quote(c)+":") {
				line = l
				break
			}
		}
		if !strings.Contains(line, "INTERNAL") || !strings.Contains(line, readability) || !strings.Contains(line, "interim ADR-106") {
			t.Errorf("%s registry line = %q; want it to say INTERNAL, %q and interim ADR-106", c, line, readability)
		}
	}
}

// Pin the persisted spelling and read policy independently of any page writer.
func TestKnownCategories_WatchPage(t *testing.T) {
	const category = "repository_all_stop_watch_page"
	if !IsKnownCategory(category) {
		t.Fatalf("%s missing from KnownCategories", category)
	}
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(src), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), strconv.Quote(category)+":") {
			continue
		}
		for _, want := range []string{
			"INTERNAL", "WITHHELD from run-bound readers", "watch seats",
			"anonymous callers", "callers lacking read:audit", "regardless of anchor",
			"NULL-account rows withheld from tenanted readers",
			"interim under ADR-106 (#4599 registry flag follow-up)",
		} {
			if !strings.Contains(line, want) {
				t.Errorf("%s registry line lacks %q: %s", category, want, line)
			}
		}
		return
	}
	t.Fatalf("missing literal registry line for %s", category)
}

// TestKnownCategories_WatchPromotion pins the #6019 (ADR-151 D2(c)) watch
// promotion registry lines: merge_queue_promoted and
// stage_concurrency_promoted (a watch act's payload names other runs) and
// the new watch_act_notice protocol rows are registered, and each line says
// INTERNAL, that the WHOLE category is WITHHELD from run-bound readers
// (server/reads.go's withholdDispatchHoldDetailFromRunBound enforces it) and
// that the entry is interim under ADR-106 pending the #4599 registry flag.
//
// Counterfactual: delete a map entry, or drop INTERNAL, the readability
// phrase or the interim phrase from one line, and this test goes RED naming
// it.
func TestKnownCategories_WatchPromotion(t *testing.T) {
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"merge_queue_promoted", "stage_concurrency_promoted", "watch_act_notice"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
			continue
		}
		var line string
		for _, l := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), strconv.Quote(c)+":") {
				line = l
				break
			}
		}
		for _, want := range []string{"INTERNAL", "WITHHELD from run-bound readers", "interim under ADR-106 (#4599 registry flag follow-up)"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s registry line = %q; want it to say %q", c, line, want)
			}
		}
	}
}

// TestKnownCategories_AllStopWatch pins the #6185 (ADR-151 D5) repository
// all stop registry lines: both categories stay registered (no new category),
// and each line says a human OR a watch seat acts, that the row is INTERNAL,
// that it is WITHHELD from run-bound readers and watch seats, that every
// UNTENANTED row is also WITHHELD from tenanted readers
// (server/reads.go's withholdUntenantedAllStopFromTenanted), that #4599 must
// carry that tenant-partition rule into the registry flag, and that the entry
// is interim under ADR-106.
//
// Counterfactual: delete a map entry, or drop one of the phrases from one
// line, and this test goes RED naming it.
func TestKnownCategories_AllStopWatch(t *testing.T) {
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"repository_all_stop_engaged", "repository_all_stop_released"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
			continue
		}
		var line string
		for _, l := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), strconv.Quote(c)+":") {
				line = l
				break
			}
		}
		for _, want := range []string{
			"a human OR a watch seat",
			"seat_id, seat_generation",
			"notice_runs",
			"INTERNAL",
			"WITHHELD from run-bound readers",
			"watch seats",
			"every UNTENANTED row, whoever the actor, is also WITHHELD from tenanted readers (withholdUntenantedAllStopFromTenanted",
			"#4599 must carry this tenant-partition rule into the registry flag",
			"interim under ADR-106 (#4599 registry flag follow-up",
		} {
			if !strings.Contains(line, want) {
				t.Errorf("%s registry line = %q; want it to say %q", c, line, want)
			}
		}
	}
}

// TestKnownCategories_MergeWindow pins ADR-156's four run-less, global-chain
// operator merge-window rows (#5753): server/merge_window.go appends them, and
// an unregistered category would redden TestKnownCategoriesCoversEmittedCategories
// and be un-awaitable.
func TestKnownCategories_MergeWindow(t *testing.T) {
	for _, c := range []string{"merge_window_opened", "merge_window_in_effect", "merge_window_wait_overdue", "merge_window_closed"} {
		if !IsKnownCategory(c) {
			t.Errorf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
		}
	}
}

// TestKnownCategories_MergeQueueExternalAdvance pins ADR-152 D4's run-less,
// global-chain external-advance row (#5721): server/merge_queue_external_advance.go
// appends it, and an unregistered category would redden
// TestKnownCategoriesCoversEmittedCategories and be un-awaitable.
func TestKnownCategories_MergeQueueExternalAdvance(t *testing.T) {
	if !IsKnownCategory("merge_queue_external_advance") {
		t.Error("merge_queue_external_advance is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it")
	}
}

// TestKnownCategories_WatchClearanceAnswered pins the E5717.1 / #6036 watch
// clearance answer row (server/watch_clearance_audit.go). An unregistered
// category reddens TestKnownCategoriesCoversEmittedCategories once phase 2
// (#6037) emits it and is un-awaitable through fishhawk_await_audit. Its
// registry line must say INTERNAL, name its run-bound withhold and mark it
// interim under ADR-106 pending the #4599 registry flag (server/reads.go's
// withholdDispatchHoldDetailFromRunBound enforces the withhold; the HTTP pin
// is server's TestWatchClearanceAnswered_WithheldFromRunBound).
//
// Counterfactual: delete the map entry, or drop INTERNAL, the withhold phrase
// or the interim ADR-106 / #4599 marker from its comment, and this test goes
// RED naming it.
func TestKnownCategories_WatchClearanceAnswered(t *testing.T) {
	const c = "watch_clearance_answered"
	if !IsKnownCategory(c) {
		t.Fatalf("%s is not in KnownCategories; fishhawk_await_audit would reject a wait armed on it", c)
	}
	src, err := os.ReadFile("categories.go")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), strconv.Quote(c)+":") {
			line = l
			break
		}
	}
	for _, want := range []string{"INTERNAL", "WITHHELD from run-bound readers", "readable by the watch seat", "interim ADR-106", "#4599"} {
		if !strings.Contains(line, want) {
			t.Errorf("%s registry line = %q; want it to say %q", c, line, want)
		}
	}
}
