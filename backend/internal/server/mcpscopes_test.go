package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
)

// TestMCPToolScopeTable_CoversRegistry is the DONE-MEANS drift test for
// mcpToolScopes: a config-shaped surface no compiler enforces, where a tool
// added without an entry would be refused at runtime and a stale entry would
// linger forever. It asserts SET EQUALITY IN BOTH DIRECTIONS against the LIVE
// registry — mcpserver.NewServer over the SDK's in-memory transport, the same
// mcpToolNamesDirect helper TestMCPRoute_ToolRegistryParity uses.
//
// A presence-only check would pass a table missing the 54th tool; the
// both-directions set comparison is what makes that RED.
func TestMCPToolScopeTable_CoversRegistry(t *testing.T) {
	registered := mcpToolNamesDirect(t, context.Background())
	if len(registered) == 0 {
		t.Fatal("mcpserver.NewServer advertised zero tools; the comparison would be vacuous")
	}
	for name := range registered {
		if _, ok := mcpToolScopeFor(name); !ok {
			t.Errorf("tool %q is registered by mcpserver.NewServer but has NO mcpToolScopes entry; "+
				"it would be refused mcp_tool_not_authorized at runtime", name)
		}
	}
	for name := range mcpToolScopes {
		if !registered[name] {
			t.Errorf("mcpToolScopes carries a stale entry %q that mcpserver.NewServer does not register", name)
		}
	}
}

// TestMCPToolScopeTable_VocabularyIsNotParallel pins every anyOf member to a
// scope this product already speaks: the ratified operator vocabulary
// (oauthas.SupportedScopes, #2391), the tool-facing run-bound scopes
// (mcptoken.go), or a named constant an existing handler enforces. Without it
// a typo ("write:stage") or an invented MCP-only scope would silently make a
// tool unreachable for every real token.
func TestMCPToolScopeTable_VocabularyIsNotParallel(t *testing.T) {
	allowed := map[string]string{}
	for _, sc := range oauthas.SupportedScopes {
		allowed[sc] = "oauthas.SupportedScopes"
	}
	allowed[scopeRunBoundRead] = "run-bound fhm_ scope (mcptoken.go)"
	allowed[scopeRunBoundRetry] = "run-bound fhm_ scope (mcptoken.go)"
	allowed[scopeRunBoundScopeAmendments] = "run-bound fhm_ scope (mcptoken.go)"
	allowed[scopeRunBoundMessages] = "run-bound fhm_ scope (mcptoken.go)"
	allowed[scopeGateViewRead] = "named constant (gateview.go)"
	allowed[scopeAuditExport] = "named constant (audit_export.go)"
	allowed[scopeRefinementGate] = "named constant (refinement.go)"
	allowed[scopeFixupAlternate] = "handler alternate (fixup.go/waive.go/defer_concern.go)"
	// specialistjob.RequestScope is product vocabulary (the seat's REST-only
	// request scope) but is deliberately on NO /mcp tool; that boundary is
	// pinned by TestFirstOfficerSeat_MCPRefusesRunnerSpawningTools, not here.
	allowed[specialistjob.RequestScope] = "named constant (specialistjob.RequestScope, seat-only alternative in specialist_job.go)"

	for name, rule := range mcpToolScopes {
		for _, sc := range rule.anyOf {
			if _, ok := allowed[sc]; !ok {
				t.Errorf("tool %q requires scope %q, which is not in the product's scope vocabulary "+
					"(oauthas.SupportedScopes, the run-bound fhm_ scopes, or an existing named constant); "+
					"a parallel vocabulary makes the tool unreachable for every real token", name, sc)
			}
		}
	}
}

// TestMCPToolScopeFor covers the lookup's two outcomes: a known tool resolves,
// and an unmapped name reports ok=false so the gate can fail closed rather
// than defaulting an unknown tool to the sentinel.
func TestMCPToolScopeFor(t *testing.T) {
	if _, ok := mcpToolScopeFor("fishhawk_start_run"); !ok {
		t.Error("fishhawk_start_run did not resolve; the table lookup is broken")
	}
	if _, ok := mcpToolScopeFor("fishhawk_definitely_not_a_tool"); ok {
		t.Error("an unmapped tool name resolved; the gate would admit an unknown tool")
	}
	if _, ok := mcpToolScopeFor(""); ok {
		t.Error("the empty tool name resolved")
	}
}

// TestMCPToolScopeRule_SatisfiedBy tables the rule predicate: the sentinel, a
// single-scope rule, the any-of shape (satisfied by EITHER member and by
// neither of a disjoint set), and the run-bound-subject shape both ways.
func TestMCPToolScopeRule_SatisfiedBy(t *testing.T) {
	operator := func(scopes ...string) Identity {
		return Identity{Subject: "svc:operator", TokenID: "tok", Scopes: scopes}
	}
	runBound := func(scopes ...string) Identity {
		return Identity{Subject: "mcp:run:11111111-1111-1111-1111-111111111111", TokenID: "tok", Scopes: scopes}
	}

	for _, tc := range []struct {
		name string
		rule mcpToolScopeRule
		id   Identity
		want bool
	}{
		{"sentinel admits a scopeless authenticated identity", mcpScopeAuthenticatedOnly, operator(), true},
		{"single scope held", mcpToolScopeRule{anyOf: []string{"write:runs"}}, operator("write:runs"), true},
		{"single scope not held", mcpToolScopeRule{anyOf: []string{"write:runs"}}, operator("read:runs"), false},
		{"any-of satisfied by first member", mcpToolScopeRule{anyOf: []string{"write:stages", "write:retries"}}, operator("write:stages"), true},
		{"any-of satisfied by second member", mcpToolScopeRule{anyOf: []string{"write:stages", "write:retries"}}, operator("write:retries"), true},
		{"any-of unsatisfied by a disjoint set", mcpToolScopeRule{anyOf: []string{"write:stages", "write:retries"}}, operator("read:runs", "write:campaigns"), false},
		{"run-bound subject admitted where the handler admits it", mcpToolScopeRule{anyOf: []string{"read:audit"}, runBoundSubjectOK: true}, runBound("mcp:read"), true},
		{"run-bound subject NOT admitted where the handler does not", mcpToolScopeRule{anyOf: []string{"read:audit"}}, runBound("mcp:read"), false},
		{"operator identity still needs the scope on a run-bound-lenient rule", mcpToolScopeRule{anyOf: []string{"read:audit"}, runBoundSubjectOK: true}, operator("read:runs"), false},
	} {
		if got := tc.rule.satisfiedBy(tc.id); got != tc.want {
			t.Errorf("%s: satisfiedBy = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Reporting is optional. Every agent tool must keep the same authorization
// result with or without the REST grant.
func TestMCPToolScopeTable_RunBoundAgentLoopIntact(t *testing.T) {
	selfRetryImplement := Identity{
		Subject: "mcp:run:22222222-2222-2222-2222-222222222222",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments},
	}
	reporter := selfRetryImplement
	reporter.Scopes = append(slices.Clone(selfRetryImplement.Scopes), scopeRunBoundPlanDefects)
	const contracts = "mcpscopes.go, mcptoken.go, server/docs/auth.md, docs/api/v0.md, docs/api/v0.openapi.yaml and the generated site API reference"
	if scopeRunBoundPlanDefects != "write:plan-defects" {
		t.Errorf("reporting grant spelling changed, check %s", contracts)
	}
	if slices.Contains(oauthas.SupportedScopes, scopeRunBoundPlanDefects) || slices.Contains(oauthas.DefaultScopes, scopeRunBoundPlanDefects) {
		t.Errorf("OAuth supports or defaults to the REST-only run grant, check %s", contracts)
	}
	for name, rule := range mcpToolScopes {
		if slices.Contains(rule.anyOf, scopeRunBoundPlanDefects) || rule.satisfiedBy(reporter) != rule.satisfiedBy(selfRetryImplement) {
			t.Errorf("%s uses the REST-only reporting grant, check %s", name, contracts)
		}
	}
	// The plan/review arm of the issued vocabulary: write:messages replaces
	// write:scope-amendments (mcptoken.go mints each for disjoint stage types).
	selfRetryPlanReview := Identity{
		Subject: "mcp:run:22222222-2222-2222-2222-222222222222",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundMessages},
	}
	for _, tool := range []string{
		"fishhawk_get_run_status",
		"fishhawk_get_gate_view",
		"fishhawk_list_scope_amendments",
		"fishhawk_await_stage",
		"fishhawk_await_audit",
		"fishhawk_retry_stage",
		"fishhawk_file_issue",
		"fishhawk_report_product_issue",
	} {
		rule, ok := mcpToolScopeFor(tool)
		if !ok {
			t.Errorf("%s: no table entry", tool)
			continue
		}
		for _, id := range []Identity{selfRetryImplement, reporter, selfRetryPlanReview} {
			if !rule.satisfiedBy(id) {
				t.Errorf("%s: a run-bound self-retrying token (%s) is refused by the gate, "+
					"but the REST endpoint admits it — this breaks the in-run agent loop",
					tool, strings.Join(id.Scopes, " "))
			}
		}
	}
}

// TestMCPToolScopeTable_MergeRecoveryPairRequiresWriteRuns pins the two
// merge-recovery entries to {anyOf: [write:runs]} and proves the gate admits
// and refuses exactly who the endpoints do.
//
// THE DERIVATION, stated positively: since E45.95 / #3635 BOTH
// handleRecordMergeObservation (merge_observation.go) and handleReconcileMerge
// (merge_supersede.go) call requireWriteScope(w, r, "write:runs") as their rung
// 0, ahead of every other refusal. write:runs is therefore the predicate those
// endpoints enforce, and this table mirrors it.
//
// WHY THE ASSERTION RUNS IN BOTH DIRECTIONS. The derivation rule forbids the
// gate being STRICTER than the endpoint (a needless scope here would refuse a
// token the REST endpoint still admits, breaking the recovery path with no
// failing REST test) AND forbids it being LOOSER (a sentinel here would let an
// under-scoped call construct a per-request tool registry only to be refused by
// the inner REST hop, relocating the enforcement point back where #2459 moved
// it from). So this pins the rule exactly: a read-only operator bearer is
// REFUSED, a run-bound mcp:read token is REFUSED, and a write:runs bearer is
// ADMITTED. A comment-only touch of mcpscopes.go fails it.
func TestMCPToolScopeTable_MergeRecoveryPairRequiresWriteRuns(t *testing.T) {
	// A read-only operator bearer: the identity the endpoints admitted before
	// #3635 and refuse now. Its scope set is DISJOINT from the requirement, so
	// the refusal is produced by construction, not by a fixture guard.
	readOnlyOperator := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:runs"}}
	// A run-bound fhm_ token at its FULL issued vocabulary (mcptoken.go). Not
	// one of these scopes is write:runs, and neither handler authorizes such a
	// token by SUBJECT, so the gate must refuse it exactly as the REST layer
	// does — admitting it would make this gate LOOSER than the endpoint.
	runBound := Identity{
		Subject: "mcp:run:33333333-3333-3333-3333-333333333333",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages, scopeRunBoundPlanDefects},
	}
	// The operator identity the endpoints admit.
	writeRunsOperator := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:runs"}}

	for _, tool := range []string{"fishhawk_record_merge_observation", "fishhawk_reconcile_merge"} {
		rule, ok := mcpToolScopeFor(tool)
		if !ok {
			t.Errorf("%s: no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime", tool)
			continue
		}
		if len(rule.anyOf) != 1 || rule.anyOf[0] != "write:runs" {
			t.Errorf("%s: rule.anyOf = %v, want exactly [write:runs] — the mirrored handler enforces "+
				"requireWriteScope(\"write:runs\") as its rung 0 (E45.95 / #3635), and this table must mirror "+
				"the endpoint in BOTH directions: neither stricter nor looser", tool, rule.anyOf)
			continue
		}
		if rule.runBoundSubjectOK {
			t.Errorf("%s: runBoundSubjectOK is set, but neither handler authorizes a run-bound token by "+
				"SUBJECT — a run-bound fhm_ token is refused at the REST layer too, so this makes the gate "+
				"LOOSER than the endpoint it mirrors", tool)
		}
		if rule.satisfiedBy(readOnlyOperator) {
			t.Errorf("%s: a read-scoped operator bearer (%s) is ADMITTED by the gate, but the REST endpoint "+
				"now refuses it 403 insufficient_scope", tool, strings.Join(readOnlyOperator.Scopes, " "))
		}
		if rule.satisfiedBy(runBound) {
			t.Errorf("%s: a run-bound fhm_ token (%s) is ADMITTED by the gate, but the REST endpoint refuses "+
				"it 403 insufficient_scope", tool, strings.Join(runBound.Scopes, " "))
		}
		if !rule.satisfiedBy(writeRunsOperator) {
			t.Errorf("%s: an operator bearer holding write:runs is REFUSED by the gate, but the REST endpoint "+
				"admits it — the merge-recovery verb completion_blocked hands an operator would be unreachable",
				tool)
		}
	}
}

// TestMCPToolScopeTable_FileIssueRequiresWriteRuns pins the fishhawk_file_issue
// row (#4481) to {anyOf: [write:runs], runBoundSubjectOK: true} and proves the
// gate admits and refuses exactly who POST /v0/work-items does: the handler
// calls requireWriteScope(w, r, "write:runs") for every NON-run-bound caller
// and admits a run-bound subject by its own-run entitlement (the
// product_report.go switch). A read-only operator bearer is REFUSED, a
// write:runs operator bearer is ADMITTED, and a run-bound mcp:read token is
// ADMITTED. A comment-only touch of mcpscopes.go fails it.
func TestMCPToolScopeTable_FileIssueRequiresWriteRuns(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_file_issue")
	if !ok {
		t.Fatal("fishhawk_file_issue has no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime")
	}
	if len(rule.anyOf) != 1 || rule.anyOf[0] != "write:runs" {
		t.Errorf("rule.anyOf = %v, want exactly [write:runs]: workitems.go requires write:runs of every "+
			"non-run-bound caller (#4481)", rule.anyOf)
	}
	if !rule.runBoundSubjectOK {
		t.Error("runBoundSubjectOK is unset, but workitems.go admits a run-bound subject by its own-run " +
			"entitlement without write:runs: the in-run agent's filing would be refused at the gate")
	}
	// Disjoint from the requirement by construction.
	readOnlyOperator := Identity{Subject: "github:reader", TokenID: "tok", Scopes: []string{"read:runs"}}
	if rule.satisfiedBy(readOnlyOperator) {
		t.Errorf("a read-scoped operator bearer (%s) is ADMITTED by the gate, but POST /v0/work-items refuses "+
			"it 403 insufficient_scope", strings.Join(readOnlyOperator.Scopes, " "))
	}
	writeRunsOperator := Identity{Subject: "github:operator", TokenID: "tok", Scopes: []string{"write:runs"}}
	if !rule.satisfiedBy(writeRunsOperator) {
		t.Error("an operator bearer holding write:runs is REFUSED by the gate, but POST /v0/work-items files for it")
	}
	runBound := Identity{
		Subject: "mcp:run:44444444-4444-4444-4444-444444444444",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead},
	}
	if !rule.satisfiedBy(runBound) {
		t.Error("a run-bound mcp:read token is REFUSED by the gate, but POST /v0/work-items admits it on its own run")
	}
}

// TestHandleMCP_FileIssueRequiresWriteRuns is the CROSS-BOUNDARY assertion for
// the #4481 row: the table entry, the gate predicate and the wire envelope on
// ONE path, over the real HTTP /mcp transport. A bearer minted read:runs draws
// 403 insufficient_scope naming write:runs and NEVER reaches the per-request
// tool registry; a bearer minted write:runs passes the gate into the SDK.
func TestHandleMCP_FileIssueRequiresWriteRuns(t *testing.T) {
	const tool = "fishhawk_file_issue"
	t.Run("refused", func(t *testing.T) {
		s, bearer, f := mcpGateServer(t, "read:runs")
		body := assertMCPGateRefusal(t, s, f, newMCPToolCall(tool, bearer),
			http.StatusForbidden, "insufficient_scope")
		if !strings.Contains(body, "required_scope") || !strings.Contains(body, "write:runs") {
			t.Errorf("body = %s, want details.required_scope naming write:runs", body)
		}
	})
	t.Run("admitted", func(t *testing.T) {
		s, bearer, f := mcpGateServer(t, "write:runs")
		status, body := mcpGateResult(t, s, newMCPToolCall(tool, bearer))
		if status == http.StatusForbidden {
			t.Fatalf("a granted-scope tools/call was refused %d: %s", status, body)
		}
		if strings.Contains(body, "insufficient_scope") {
			t.Errorf("granted-scope call drew insufficient_scope: %s", body)
		}
		if f.calls.Load() == 0 {
			t.Error("the granted-scope call never reached the per-request tool registry")
		}
	})
}

// TestMCPToolScopeTable_AuthenticatedOnlyRowsEnumerated pins the EXACT set of
// rows whose anyOf is empty (mcpScopeAuthenticatedOnly), so a new
// authenticated-only row, or a write row regressing back to one (the #4481
// fishhawk_file_issue shape), fails loudly and is reviewed. Every row here
// must front a handler that enforces no scope beyond authentication, or one
// whose write arm the inner handler enforces itself ("gate admits, handler
// refuses"): fishhawk_release_notes (prepare: write:runs),
// fishhawk_delegation_confirm (confirm/lower: write:approvals) and
// fishhawk_preview_issue (writes nothing; refuses run-bound tokens).
func TestMCPToolScopeTable_AuthenticatedOnlyRowsEnumerated(t *testing.T) {
	want := []string{
		"fishhawk_await_audit",
		"fishhawk_await_children",
		"fishhawk_await_review",
		"fishhawk_await_stage",
		"fishhawk_delegation",
		"fishhawk_delegation_confirm",
		"fishhawk_doctor",
		"fishhawk_get_active_run",
		"fishhawk_get_campaign_status",
		"fishhawk_get_plan",
		"fishhawk_get_run_status",
		"fishhawk_init",
		"fishhawk_list_audit",
		"fishhawk_list_runs",
		"fishhawk_list_schedules",
		"fishhawk_list_scope_amendments",
		"fishhawk_precedent",
		"fishhawk_preview_issue",
		"fishhawk_release_notes",
		"fishhawk_runtime_calibration",
		"fishhawk_validate",
		"fishhawk_verify_run",
	}
	var got []string
	for tool, rule := range mcpToolScopes {
		if len(rule.anyOf) == 0 {
			got = append(got, tool)
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("authenticated-only rows changed:\n got  %v\n want %v\n"+
			"a row added here must front a handler that checks no scope (or whose inner handler enforces its "+
			"write arm); a write route must name its scope instead (#4481)", got, want)
	}
}

// TestMCPToolScopeTable_HandoverBriefMirrorsReadAudit pins the
// fishhawk_handover_brief row (E76.4 / #3767) to the endpoint it fronts:
// handleGetHandoverBrief enforces requireWriteScope(scopeHandoverBriefRead),
// which IS scopeDigestRead (read:audit), and admits no run-bound subject. A
// read:audit bearer is ADMITTED; a write:approvals-only bearer and a run-bound
// fhm_ token at its full vocabulary are REFUSED — the row is neither stricter
// nor looser than the handler.
func TestMCPToolScopeTable_HandoverBriefMirrorsReadAudit(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_handover_brief")
	if !ok {
		t.Fatal("fishhawk_handover_brief has no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime")
	}
	if len(rule.anyOf) != 1 || rule.anyOf[0] != scopeHandoverBriefRead || scopeHandoverBriefRead != "read:audit" {
		t.Errorf("rule.anyOf = %v, want exactly [%s] (read:audit) — the scope handleGetHandoverBrief enforces", rule.anyOf, scopeHandoverBriefRead)
	}
	if rule.runBoundSubjectOK {
		t.Error("runBoundSubjectOK is set, but handleGetHandoverBrief authorizes no run-bound token by subject")
	}
	cases := []struct {
		name string
		id   Identity
		want bool
	}{
		{"read:audit operator admitted", Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:audit"}}, true},
		{"write:approvals-only operator refused", Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:approvals"}}, false},
		{"run-bound token refused", Identity{
			Subject: "mcp:run:33333333-3333-3333-3333-333333333333", TokenID: "tok",
			Scopes: []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages, scopeRunBoundPlanDefects},
		}, false},
	}
	for _, c := range cases {
		if got := rule.satisfiedBy(c.id); got != c.want {
			t.Errorf("%s: satisfiedBy = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestMCPToolScopeTable_CrewMessageRowsMirrorHandlers pins the three E77.3
// (#3737) crew-message rows to the handlers in crewmessage.go, in BOTH
// directions: each identity below is admitted by the row exactly when the
// mirrored handler's scope predicate admits it. The implement-stage run-bound
// token (never minted write:messages) is refused by EVERY row — the gate-level
// face of ARCHITECTURE.md §6 invariant #8.
func TestMCPToolScopeTable_CrewMessageRowsMirrorHandlers(t *testing.T) {
	const runSubject = "mcp:run:44444444-4444-4444-4444-444444444444"
	implementToken := Identity{Subject: runSubject, TokenID: "tok",
		Scopes: []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments}}
	planToken := Identity{Subject: runSubject, TokenID: "tok",
		Scopes: []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundMessages}}
	writeStagesOp := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:stages"}}
	readAuditOp := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:audit"}}
	neitherOp := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:runs", "write:approvals"}}

	cases := []struct {
		tool string
		id   Identity
		name string
		want bool
	}{
		// handleSendCrewMessage: run-bound needs write:messages; else write:stages.
		{"fishhawk_send_crew_message", implementToken, "implement token", false},
		{"fishhawk_send_crew_message", planToken, "plan token", true},
		{"fishhawk_send_crew_message", writeStagesOp, "write:stages operator", true},
		{"fishhawk_send_crew_message", readAuditOp, "read:audit-only operator", false},
		{"fishhawk_send_crew_message", neitherOp, "write:runs+approvals operator", false},
		// authorizeCrewRead: run-bound needs write:messages; else read:audit.
		{"fishhawk_read_crew_messages", implementToken, "implement token", false},
		{"fishhawk_read_crew_messages", planToken, "plan token", true},
		{"fishhawk_read_crew_messages", readAuditOp, "read:audit operator", true},
		{"fishhawk_read_crew_messages", writeStagesOp, "write:stages-only operator", false},
		{"fishhawk_read_crew_messages", neitherOp, "write:runs+approvals operator", false},
		// handleDecideCrewEscalation: run-bound refused self_decision; else write:stages.
		{"fishhawk_decide_crew_escalation", implementToken, "implement token", false},
		{"fishhawk_decide_crew_escalation", planToken, "plan token", false},
		{"fishhawk_decide_crew_escalation", writeStagesOp, "write:stages operator", true},
		{"fishhawk_decide_crew_escalation", readAuditOp, "read:audit-only operator", false},
		// handleConvertCrewFindingToConcern: run-bound refused self_decision; else write:stages.
		{"fishhawk_convert_crew_finding", implementToken, "implement token", false},
		{"fishhawk_convert_crew_finding", planToken, "plan token", false},
		{"fishhawk_convert_crew_finding", writeStagesOp, "write:stages operator", true},
		{"fishhawk_convert_crew_finding", readAuditOp, "read:audit-only operator", false},
		{"fishhawk_convert_crew_finding", neitherOp, "write:runs+approvals operator", false},
	}
	for _, c := range cases {
		rule, ok := mcpToolScopeFor(c.tool)
		if !ok {
			t.Errorf("%s: no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime", c.tool)
			continue
		}
		if rule.runBoundSubjectOK {
			t.Errorf("%s: runBoundSubjectOK is set, but no crew-message handler admits a run-bound token by subject alone", c.tool)
		}
		if got := rule.satisfiedBy(c.id); got != c.want {
			t.Errorf("%s / %s (%s): satisfiedBy = %v, want %v — the row must mirror its handler in both directions",
				c.tool, c.name, strings.Join(c.id.Scopes, " "), got, c.want)
		}
	}
	if got := []string{scopeRunBoundMessages, scopeWriteMessages}; got[0] != "write:messages" || got[1] != got[0] {
		t.Errorf("scopeRunBoundMessages / scopeWriteMessages = %q, want both the write:messages spelling", got)
	}
}

// TestMCPToolScopeTable_AnswerDivergenceMirrorsHandler (E75.5 / #3733):
// fishhawk_answer_divergence carries EXACTLY handleAnswerDivergence's
// predicate — write:stages OR write:fixups, the waive/defer posture — so a
// fixups-only token the handler admits is not refused at the MCP gate, and a
// read-only token the handler refuses is not admitted.
func TestMCPToolScopeTable_AnswerDivergenceMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_answer_divergence")
	if !ok {
		t.Fatal("fishhawk_answer_divergence has no scope rule")
	}
	defer_, _ := mcpToolScopeFor("fishhawk_defer_concern")
	if strings.Join(rule.anyOf, ",") != strings.Join(defer_.anyOf, ",") {
		t.Errorf("answer_divergence anyOf = %v, want the defer posture %v", rule.anyOf, defer_.anyOf)
	}
	if strings.Join(rule.anyOf, ",") != "write:stages,"+scopeFixupAlternate {
		t.Errorf("answer_divergence anyOf = %v, want [write:stages %s]", rule.anyOf, scopeFixupAlternate)
	}
}

// TestMCPToolScopeTable_CommsDispositionsMirrorsHandler (#4016):
// fishhawk_record_comms_dispositions carries EXACTLY the predicate
// handleRecordCommsDispositions enforces through requireOperatorCapture —
// write:approvals, unconditionally, with no run-bound subject admitted (the
// handler refuses every run-bound token run_token_forbidden). A
// write:approvals operator is ADMITTED; an operator holding only other write
// scopes and a run-bound fhm_ token at its full vocabulary are REFUSED, so the
// row is neither stricter nor looser than the handler.
func TestMCPToolScopeTable_CommsDispositionsMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_record_comms_dispositions")
	if !ok {
		t.Fatal("fishhawk_record_comms_dispositions has no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime")
	}
	if len(rule.anyOf) != 1 || rule.anyOf[0] != "write:approvals" {
		t.Errorf("rule.anyOf = %v, want exactly [write:approvals] — the scope requireOperatorCapture enforces", rule.anyOf)
	}
	if rule.runBoundSubjectOK {
		t.Error("runBoundSubjectOK is set, but handleRecordCommsDispositions refuses every run-bound token")
	}
	cases := []struct {
		name string
		id   Identity
		want bool
	}{
		{"write:approvals operator admitted", Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:approvals"}}, true},
		{"write:stages+runs operator refused", Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:stages", "write:runs", "read:audit"}}, false},
		{"run-bound token refused", Identity{
			Subject: "mcp:run:55555555-5555-5555-5555-555555555555", TokenID: "tok",
			Scopes: []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages, scopeRunBoundPlanDefects},
		}, false},
	}
	for _, c := range cases {
		if got := rule.satisfiedBy(c.id); got != c.want {
			t.Errorf("%s: satisfiedBy = %v, want %v", c.name, got, c.want)
		}
	}
	upkeep, _ := mcpToolScopeFor("fishhawk_record_upkeep_dispositions")
	if strings.Join(rule.anyOf, ",") != strings.Join(upkeep.anyOf, ",") {
		t.Errorf("comms anyOf = %v, want the upkeep capture posture %v (both captures share requireOperatorCapture)", rule.anyOf, upkeep.anyOf)
	}
}

// TestMCPToolScopeTable_AppendCampaignItemsMirrorsHandler (E86.47 / #4358):
// fishhawk_append_campaign_items carries EXACTLY the predicate
// handleAppendCampaignItems enforces — requireWriteScope("write:campaigns").
// A write:campaigns token passes the handler's scope guard (it reaches the
// campaign lookup, 404) and the row; a token holding only other write scopes
// is refused by both, so the row is neither stricter nor looser.
func TestMCPToolScopeTable_AppendCampaignItemsMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_append_campaign_items")
	if !ok {
		t.Fatal("fishhawk_append_campaign_items has no scope rule")
	}
	if strings.Join(rule.anyOf, ",") != "write:campaigns" || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [write:campaigns], no run-bound subject", rule)
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: newFakeCampaignRepo()})
	id := uuid.NewString()
	post := func(scopes ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+id+"/items", strings.NewReader(`{"items":["20"]}`))
		req.SetPathValue("campaign_id", id)
		w := httptest.NewRecorder()
		s.handleAppendCampaignItems(w, withIdentity(req, Identity{Subject: "github:op", TokenID: "tok", Scopes: scopes}))
		return w
	}
	if w := post("write:campaigns"); w.Code != http.StatusNotFound {
		t.Errorf("write:campaigns = %d %s, want past the scope guard (404)", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"write:campaigns"}}) {
		t.Error("row refuses write:campaigns, which the handler admits")
	}
	other := []string{"write:runs", "write:approvals", "write:stages"}
	if w := post(other...); w.Code != http.StatusForbidden {
		t.Errorf("other write scopes = %d, want 403 insufficient_scope", w.Code)
	}
	if rule.satisfiedBy(Identity{Subject: "github:op", TokenID: "tok", Scopes: other}) {
		t.Error("row admits a token the handler refuses")
	}
}

// TestMCPToolScopeTable_CampaignHotfixMirrorsHandler (E83.100 / #4234):
// fishhawk_campaign_hotfix carries EXACTLY the scope predicate
// handleCampaignHotfix enforces — requireWriteScope("write:campaigns") — and
// no run-bound subject exemption, because the handler refuses a run-bound
// token for the whole verb. A write:campaigns operator token passes both
// (the handler reaches the campaign lookup, 404); other write scopes are
// refused by both; a run-bound subject is refused by both, even holding
// write:campaigns. A delegated operator-agent token satisfies the row (the
// table has no subject-class axis for it) and the handler refuses it 403
// operator_agent_forbidden, so the inner call stays the authoritative gate.
func TestMCPToolScopeTable_CampaignHotfixMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_campaign_hotfix")
	if !ok {
		t.Fatal("fishhawk_campaign_hotfix has no scope rule")
	}
	if strings.Join(rule.anyOf, ",") != "write:campaigns" || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [write:campaigns], no run-bound subject", rule)
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: newFakeCampaignRepo()})
	id := uuid.NewString()
	post := func(ident Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+id+"/hotfix", strings.NewReader(`{"issue":"20"}`))
		req.SetPathValue("campaign_id", id)
		w := httptest.NewRecorder()
		s.handleCampaignHotfix(w, withIdentity(req, ident))
		return w
	}
	op := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"write:campaigns"}}
	if w := post(op); w.Code != http.StatusNotFound {
		t.Errorf("write:campaigns = %d %s, want past the scope guard (404)", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(op) {
		t.Error("row refuses write:campaigns, which the handler admits")
	}
	other := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"write:runs", "write:approvals", "write:stages"}}
	if w := post(other); w.Code != http.StatusForbidden {
		t.Errorf("other write scopes = %d, want 403 insufficient_scope", w.Code)
	}
	if rule.satisfiedBy(other) {
		t.Error("row admits a token the handler refuses")
	}
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok", Scopes: []string{"write:campaigns", scopeRunBoundRead}}
	if w := post(runBound); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Errorf("run-bound = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(Identity{Subject: runBound.Subject, TokenID: "tok", Scopes: []string{scopeRunBoundRead}}) {
		t.Error("row admits a run-bound token without write:campaigns")
	}
	agent := Identity{Subject: "operator-agent/v1", TokenID: "tok", Scopes: []string{"write:campaigns"}}
	if w := post(agent); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "operator_agent_forbidden") {
		t.Errorf("operator-agent = %d %s, want 403 operator_agent_forbidden from the handler", w.Code, w.Body.String())
	}
}

// TestMCPToolScopeTable_DropCampaignDependenciesMirrorsHandler (E86.95 /
// #4512): fishhawk_drop_campaign_dependencies carries EXACTLY the scope
// predicate handleDropCampaignDependencies enforces —
// requireWriteScope("write:campaigns") — and no run-bound subject exemption,
// because the handler refuses a run-bound token for the whole verb. A
// write:campaigns operator token passes both (the handler reaches the campaign
// lookup, 404); a read:campaigns token and other write scopes are refused by
// both; a run-bound subject is refused by both, even holding write:campaigns.
// A delegated operator-agent token is admitted by both (the handler reaches the
// campaign lookup), as on the append verb.
func TestMCPToolScopeTable_DropCampaignDependenciesMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_drop_campaign_dependencies")
	if !ok {
		t.Fatal("fishhawk_drop_campaign_dependencies has no scope rule")
	}
	if strings.Join(rule.anyOf, ",") != "write:campaigns" || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [write:campaigns], no run-bound subject", rule)
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: newFakeCampaignRepo()})
	id := uuid.NewString()
	post := func(ident Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+id+"/drop-dependencies", strings.NewReader(`{"item":"20","refs":["30"]}`))
		req.SetPathValue("campaign_id", id)
		w := httptest.NewRecorder()
		s.handleDropCampaignDependencies(w, withIdentity(req, ident))
		return w
	}
	op := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"write:campaigns"}}
	if w := post(op); w.Code != http.StatusNotFound {
		t.Errorf("write:campaigns = %d %s, want past the scope guard (404)", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(op) {
		t.Error("row refuses write:campaigns, which the handler admits")
	}
	for _, scopes := range [][]string{{"read:campaigns"}, {"write:runs", "write:approvals", "write:stages"}} {
		other := Identity{Subject: "github:op", TokenID: "tok", Scopes: scopes}
		if w := post(other); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "insufficient_scope") {
			t.Errorf("scopes %v = %d %s, want 403 insufficient_scope", scopes, w.Code, w.Body.String())
		}
		if rule.satisfiedBy(other) {
			t.Errorf("row admits scopes %v, which the handler refuses", scopes)
		}
	}
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok", Scopes: []string{"write:campaigns", scopeRunBoundRead}}
	if w := post(runBound); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Errorf("run-bound = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(Identity{Subject: runBound.Subject, TokenID: "tok", Scopes: []string{scopeRunBoundRead}}) {
		t.Error("row admits a run-bound token without write:campaigns")
	}
	agent := Identity{Subject: "operator-agent/v1", TokenID: "tok", Scopes: []string{"write:campaigns"}}
	if w := post(agent); w.Code != http.StatusNotFound {
		t.Errorf("operator-agent = %d %s, want admitted past the scope guard (404)", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(agent) {
		t.Error("row refuses a delegated operator-agent token, which the handler admits")
	}
}

// TestMCPToolScopeTable_GetMergeQueueMirrorsHandler (E87.4 / #4295):
// fishhawk_get_merge_queue carries EXACTLY the predicate handleGetMergeQueue
// enforces — a run-bound subject refused 403 run_token_forbidden (approval
// condition C10, so no runBoundSubjectOK), otherwise
// requireWriteScope(scopeMergeQueueRead) = read:audit. A read:audit token
// passes the handler (200) and the row; a token holding only other scopes,
// and a run-bound token even carrying read:audit, are refused by both.
func TestMCPToolScopeTable_GetMergeQueueMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_get_merge_queue")
	if !ok {
		t.Fatal("fishhawk_get_merge_queue has no scope rule")
	}
	if strings.Join(rule.anyOf, ",") != scopeGateViewRead || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [%s], no run-bound subject", rule, scopeGateViewRead)
	}
	store := &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) { return nil, nil }}
	s := New(Config{Addr: "127.0.0.1:0", MergeQueue: store})
	get := func(id Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/repos/x/y/merge-queue", nil)
		req.SetPathValue("owner", "x")
		req.SetPathValue("name", "y")
		w := httptest.NewRecorder()
		s.handleGetMergeQueue(w, withIdentity(req, id))
		return w
	}
	audit := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{scopeGateViewRead}}
	if w := get(audit); w.Code != http.StatusOK {
		t.Errorf("read:audit = %d %s, want 200", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(audit) {
		t.Error("row refuses read:audit, which the handler admits")
	}
	other := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"read:runs", "write:runs", "write:approvals"}}
	if w := get(other); w.Code != http.StatusForbidden {
		t.Errorf("other scopes = %d, want 403 insufficient_scope", w.Code)
	}
	if rule.satisfiedBy(other) {
		t.Error("row admits a token the handler refuses")
	}
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok-run", Scopes: []string{scopeRunBoundRead}}
	if w := get(runBound); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Errorf("run-bound = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(runBound) {
		t.Error("row admits a run-bound token the handler refuses")
	}
}

// TestMCPToolScopeTable_GetWatchStatusMirrorsHandler (#5712):
// fishhawk_get_watch_status carries read:audit with no runBoundSubjectOK, the
// stricter of handleGetWatchStatus's two scopes (the table is anyOf only; the
// inner REST call enforces read:runs). read:runs + read:audit passes both; a
// token with read:runs only, or other scopes, is refused by both; a run-bound
// token at its minted vocabulary is refused by both; and a read:audit-only token,
// which the row admits, is refused by the REST call naming read:runs, so the
// row never widens what the route serves.
func TestMCPToolScopeTable_GetWatchStatusMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_get_watch_status")
	if !ok {
		t.Fatal("fishhawk_get_watch_status has no scope rule")
	}
	if strings.Join(rule.anyOf, ",") != scopeGateViewRead || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [%s], no run-bound subject", rule, scopeGateViewRead)
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: newFakeCampaignRepo(), RunRepo: newFakeRepo()})
	get := func(id Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/repos/x/y/watch-status", nil)
		req.SetPathValue("owner", "x")
		req.SetPathValue("name", "y")
		w := httptest.NewRecorder()
		s.handleGetWatchStatus(w, withIdentity(req, id))
		return w
	}
	both := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"read:runs", scopeGateViewRead}}
	if w := get(both); w.Code != http.StatusOK {
		t.Errorf("read:runs + read:audit = %d %s, want 200", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(both) {
		t.Error("row refuses read:runs + read:audit, which the handler admits")
	}
	runsOnly := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"read:runs", "write:runs", "write:approvals"}}
	if w := get(runsOnly); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), scopeGateViewRead) {
		t.Errorf("read:runs only = %d %s, want 403 insufficient_scope naming read:audit", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(runsOnly) {
		t.Error("row admits a token without read:audit, which the handler refuses")
	}
	auditOnly := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{scopeGateViewRead}}
	if w := get(auditOnly); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read:runs") {
		t.Errorf("read:audit only = %d %s, want 403 insufficient_scope naming read:runs (the inner REST check the anyOf row relies on)", w.Code, w.Body.String())
	}
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok-run", Scopes: []string{scopeRunBoundRead}}
	if w := get(runBound); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Errorf("run-bound = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(runBound) {
		t.Error("row admits a run-bound token the handler refuses")
	}
}

// TestMCPToolScopeTable_AwaitWatchEventsMirrorsHandler (#5716):
// fishhawk_await_watch_events carries read:audit with no runBoundSubjectOK,
// mirroring fishhawk_get_watch_status, because handleGetWatchEvents shares
// the watch status read's authorization prologue. Each arm drives the REAL
// handler (with a feed wired, so an admitted token reaches 200): read:runs +
// read:audit passes both the row and the handler; read:runs only and a
// run-bound token are refused by both; a read:audit-only token, which the
// row admits, is refused by the REST call naming read:runs, so the row never
// widens what the route serves.
func TestMCPToolScopeTable_AwaitWatchEventsMirrorsHandler(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_await_watch_events")
	if !ok {
		t.Fatal("fishhawk_await_watch_events has no scope rule; it would be refused mcp_tool_not_authorized at runtime")
	}
	if strings.Join(rule.anyOf, ",") != scopeGateViewRead || rule.runBoundSubjectOK {
		t.Errorf("rule = %+v, want anyOf [%s], no run-bound subject", rule, scopeGateViewRead)
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: newFakeCampaignRepo(), RunRepo: newFakeRepo(), AuditFeed: newWevFeed()})
	get := func(id Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/repos/x/y/watch-events", nil)
		req.SetPathValue("owner", "x")
		req.SetPathValue("name", "y")
		w := httptest.NewRecorder()
		s.handleGetWatchEvents(w, withIdentity(req, id))
		return w
	}
	both := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"read:runs", scopeGateViewRead}}
	if w := get(both); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"initialized":true`) {
		t.Errorf("read:runs + read:audit = %d %s, want 200 initialized", w.Code, w.Body.String())
	}
	if !rule.satisfiedBy(both) {
		t.Error("row refuses read:runs + read:audit, which the handler admits")
	}
	runsOnly := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{"read:runs", "write:runs", "write:approvals"}}
	if w := get(runsOnly); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), scopeGateViewRead) {
		t.Errorf("read:runs only = %d %s, want 403 insufficient_scope naming read:audit", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(runsOnly) {
		t.Error("row admits a token without read:audit, which the handler refuses")
	}
	auditOnly := Identity{Subject: "github:op", TokenID: "tok", Scopes: []string{scopeGateViewRead}}
	if w := get(auditOnly); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read:runs") {
		t.Errorf("read:audit only = %d %s, want 403 insufficient_scope naming read:runs (the inner REST check the anyOf row relies on)", w.Code, w.Body.String())
	}
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok-run", Scopes: []string{scopeRunBoundRead}}
	if w := get(runBound); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Errorf("run-bound = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if rule.satisfiedBy(runBound) {
		t.Error("row admits a run-bound token the handler refuses")
	}
}

// TestMCPToolScopeTable_RecordEscapeRequiresWriteRuns pins the
// fishhawk_record_escape row (E94.3 / #4694) to {anyOf: [write:runs]} with no
// runBoundSubjectOK, mirroring escape.go handleRecordEscape: it refuses every
// run-bound subject (run_token_forbidden) and then requires write:runs. A
// read-scoped operator bearer and a run-bound token at its full minted
// vocabulary are REFUSED; a write:runs operator bearer is ADMITTED.
// TestMCPToolScopeTable_MergeWindowRequiresWriteRuns pins the
// fishhawk_merge_window row (ADR-156, #5886) to handleOpenMergeWindow /
// handleReleaseMergeWindow: exactly write:runs, and NO runBoundSubjectOK
// (both handlers refuse every run-bound subject 403 run_token_forbidden
// before their scope check). The refused identities are disjoint from the
// admitted one BY CONSTRUCTION: a read:runs-only operator and a run-bound fhm_
// token at its full issued vocabulary hold no write:runs. The REST refusal of
// a run-bound subject that ALSO holds write:runs is decided server-side and
// pinned by TestMergeWindowHandlers_AuthRungs.
func TestMCPToolScopeTable_MergeWindowRequiresWriteRuns(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_merge_window")
	if !ok {
		t.Fatal("fishhawk_merge_window: no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime")
	}
	if len(rule.anyOf) != 1 || rule.anyOf[0] != "write:runs" {
		t.Fatalf("rule.anyOf = %v, want exactly [write:runs] (merge_window_handlers.go scopeMergeWindowWrite)", rule.anyOf)
	}
	if rule.runBoundSubjectOK {
		t.Fatal("runBoundSubjectOK is set, but handleOpenMergeWindow / handleReleaseMergeWindow refuse every run-bound subject 403 run_token_forbidden")
	}
	readOnlyOperator := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:runs"}}
	if rule.satisfiedBy(readOnlyOperator) {
		t.Errorf("a read:runs-only operator bearer is ADMITTED, but the REST endpoints refuse it 403 insufficient_scope")
	}
	runBound := Identity{
		Subject: "mcp:run:33333333-3333-3333-3333-333333333333",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages, scopeRunBoundPlanDefects},
	}
	if rule.satisfiedBy(runBound) {
		t.Errorf("a run-bound fhm_ token (%s) is ADMITTED, but the REST endpoints refuse it", strings.Join(runBound.Scopes, " "))
	}
	if !rule.satisfiedBy(Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:runs"}}) {
		t.Error("an operator bearer holding write:runs is REFUSED by the gate, but the REST endpoints admit it")
	}
}

func TestMCPToolScopeTable_RecordEscapeRequiresWriteRuns(t *testing.T) {
	rule, ok := mcpToolScopeFor("fishhawk_record_escape")
	if !ok {
		t.Fatal("fishhawk_record_escape: no mcpToolScopes entry; it would be refused mcp_tool_not_authorized at runtime")
	}
	if len(rule.anyOf) != 1 || rule.anyOf[0] != "write:runs" {
		t.Fatalf("rule.anyOf = %v, want exactly [write:runs] (escape.go requireWriteScope)", rule.anyOf)
	}
	if rule.runBoundSubjectOK {
		t.Fatal("runBoundSubjectOK is set, but handleRecordEscape refuses every run-bound subject 403 run_token_forbidden")
	}
	readOnlyOperator := Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:runs"}}
	if rule.satisfiedBy(readOnlyOperator) {
		t.Errorf("a read:runs-only operator bearer is ADMITTED, but the REST endpoint refuses it 403 insufficient_scope")
	}
	runBound := Identity{
		Subject: "mcp:run:33333333-3333-3333-3333-333333333333",
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages, scopeRunBoundPlanDefects},
	}
	if rule.satisfiedBy(runBound) {
		t.Errorf("a run-bound fhm_ token (%s) is ADMITTED, but the REST endpoint refuses it", strings.Join(runBound.Scopes, " "))
	}
	if !rule.satisfiedBy(Identity{Subject: "svc:operator", TokenID: "tok", Scopes: []string{"write:runs"}}) {
		t.Error("an operator bearer holding write:runs is REFUSED by the gate, but the REST endpoint admits it")
	}
}

// Supply the stored grant independently of both Issue and the identity. A
// failed read can return a usable row so ignoring the error is observable.
type preflightTokens struct {
	*fakeMCPTokenRepo
	row *mcptoken.Token
	err error
	ids []uuid.UUID
}

func (p *preflightTokens) GetByID(_ context.Context, id uuid.UUID) (*mcptoken.Token, error) {
	p.ids = append(p.ids, id)
	return p.row, p.err
}

type preflightStages struct {
	*fakeRepo
	rows       []*run.Stage
	err        error
	ids        []uuid.UUID
	beforeList func()
}

func (p *preflightStages) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	p.ids = append(p.ids, id)
	if p.beforeList != nil {
		p.beforeList()
	}
	return p.rows, p.err
}

// Call immediately after account clearance. A bypass must change the first
// forbidden read, the exact refusal, or the authority returned to the caller.
func TestPlanDefectBearerPreflight(t *testing.T) {
	const (
		unavailable     = "plan_defect_unconfigured"
		unauthenticated = "authentication_required"
		agent           = "agent_token_required"
		scope           = "insufficient_scope"
		mismatch        = "plan_defect_attempt_mismatch"
		grant           = "write:plan-defects"
	)
	for _, tc := range []struct {
		name          string
		status        int
		code          string
		tokens, lists int
	}{
		{"ok", 200, "", 1, 1}, {"snapshot", 200, "", 1, 1}, {"dispatched", 200, "", 1, 1},
		{"prior-terminal", 200, "", 1, 1},
		{"no-token-store", 503, unavailable, 0, 0}, {"no-run-store", 503, unavailable, 0, 0},
		{"anonymous", 401, unauthenticated, 0, 0}, {"session", 403, agent, 0, 0}, {"api", 403, agent, 0, 0},
		{"no-header", 403, agent, 0, 0}, {"scheme", 403, agent, 0, 0}, {"prefix", 403, agent, 0, 0},
		{"empty-bearer", 403, agent, 0, 0}, {"subject", 403, agent, 0, 0}, {"bad-subject", 403, agent, 0, 0},
		{"zero-subject", 403, agent, 0, 0}, {"alias-subject", 403, agent, 0, 0},
		{"no-id", 403, agent, 0, 0}, {"bad-id", 403, agent, 0, 0}, {"zero-id", 403, agent, 0, 0},
		{"other-run", 403, "cross_run_plan_defect", 0, 0}, {"missing-scope", 403, scope, 0, 0},
		{"not-found", 401, unauthenticated, 1, 0}, {"expired-error", 401, unauthenticated, 1, 0},
		{"token-error", 500, "internal_error", 1, 0}, {"gone", 401, unauthenticated, 1, 0},
		{"revoked", 401, unauthenticated, 1, 0}, {"expired", 401, unauthenticated, 1, 0},
		{"zero-expiry", 401, unauthenticated, 1, 0}, {"stored-id", 403, agent, 1, 0},
		{"stored-run", 403, agent, 1, 0}, {"stored-scope", 403, scope, 1, 0},
		{"missing-binding", 409, mismatch, 1, 0}, {"zero-stage", 409, mismatch, 1, 0},
		{"empty-attempt", 409, mismatch, 1, 0}, {"blank-attempt", 409, mismatch, 1, 0},
		{"missing-base", 409, mismatch, 1, 0}, {"invalid-base", 409, mismatch, 1, 0},
		{"uppercase-base", 409, mismatch, 1, 0},
		{"stage-error", 500, "internal_error", 1, 1}, {"nil-stage", 500, "internal_error", 1, 1},
		{"absent", 409, mismatch, 1, 1}, {"terminal-run", 409, mismatch, 1, 1},
		{"wrong-stage", 409, mismatch, 1, 1}, {"later", 409, mismatch, 1, 1},
		{"foreign-stage", 409, mismatch, 1, 1}, {"stale", 409, mismatch, 1, 1},
		{"redispatched", 409, mismatch, 1, 1}, {"plan", 409, mismatch, 1, 1},
		{"review", 409, mismatch, 1, 1}, {"deploy", 409, mismatch, 1, 1}, {"acceptance", 409, mismatch, 1, 1},
		{"pending", 409, mismatch, 1, 1}, {"parked", 409, mismatch, 1, 1}, {"completed", 409, mismatch, 1, 1},
		{"stamp-less", 409, mismatch, 1, 1}, {"zero-stamp", 409, mismatch, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &run.Run{ID: uuid.New(), State: run.StateRunning}
			dispatch := time.Date(2026, 2, 4, 15, 0, 1, 123000000, time.UTC)
			stage := &run.Stage{ID: uuid.New(), RunID: row.ID, Sequence: 1, Type: run.StageTypeImplement,
				State: run.StageStateRunning, DispatchedAt: &dispatch}
			stages := &preflightStages{fakeRepo: newFakeRepo(), rows: []*run.Stage{stage}}
			want := mcptoken.Binding{StageID: stage.ID, StageAttempt: "2026-02-04T15:00:01.123Z", BaseSHA: strings.Repeat("ab", 20)}
			b := want
			tokenID := uuid.New()
			now := time.Now()
			tok := &mcptoken.Token{ID: tokenID, RunID: row.ID, Binding: &b,
				Scopes: []string{"mcp:read", grant}, ExpiresAt: now.Add(time.Hour)}
			tokens := &preflightTokens{fakeMCPTokenRepo: newFakeMCPTokenRepo(), row: tok}
			var logs bytes.Buffer
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: stages, MCPTokenRepo: tokens, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			id := Identity{Subject: "mcp:run:" + row.ID.String(), TokenID: tokenID.String(), Scopes: []string{"mcp:read", grant}}
			body := strings.NewReader(strings.Repeat("body-canary", 6000))
			req := httptest.NewRequest(http.MethodPost, "/", body)
			bearer := "fhm_" + strings.Repeat("b", 43)
			req.Header.Set("Authorization", "Bearer "+bearer)
			switch tc.name {
			case "ok":
			case "snapshot":
				stages.beforeList = func() {
					b.BaseSHA = strings.Repeat("c", 40)
					tok.Binding = nil
					req.Header.Del("Authorization")
				}
			case "dispatched":
				stage.State = run.StageStateDispatched
			case "prior-terminal", "later":
				first := *stage
				first.ID = uuid.New()
				stage.Sequence = 2
				if tc.name == "prior-terminal" {
					first.State = run.StageStateSucceeded
				}
				stages.rows = []*run.Stage{&first, stage}
			case "no-token-store":
				s.cfg.MCPTokenRepo = nil
			case "no-run-store":
				s.cfg.RunRepo = nil
			case "anonymous":
				id = Identity{}
			case "session":
				id = Identity{Subject: "github:viewer", SessionID: uuid.NewString()}
			case "api":
				id.Subject = "github:operator"
				req.Header.Set("Authorization", "Bearer fhk_test")
			case "no-header":
				req.Header.Del("Authorization")
			case "scheme":
				req.Header.Set("Authorization", "Basic "+bearer)
			case "prefix":
				req.Header.Set("Authorization", "Bearer fhk_test")
			case "empty-bearer":
				req.Header.Set("Authorization", "Bearer fhm_")
			case "subject":
				id.Subject = "github:operator"
			case "bad-subject":
				id.Subject = "mcp:run:bad"
			case "zero-subject":
				id.Subject = "mcp:run:" + uuid.Nil.String()
			case "alias-subject":
				id.Subject = "mcp:run:" + row.ID.URN()
			case "no-id":
				id.TokenID = ""
			case "bad-id":
				id.TokenID = tokenID.String()[:35] + "z"
			case "zero-id":
				id.TokenID = uuid.Nil.String()
			case "other-run":
				id.Subject = "mcp:run:" + uuid.NewString()
			case "missing-scope":
				id.Scopes = []string{"write:scope-amendments", grant + "-other"}
			case "not-found":
				tokens.err = mcptoken.ErrNotFound
			case "expired-error":
				tokens.err = mcptoken.ErrExpired
			case "token-error":
				tokens.err = errors.New("storage-canary")
			case "gone":
				tokens.row = nil
			case "revoked":
				tok.RevokedAt = &now
			case "expired":
				tok.ExpiresAt = now.Add(-time.Minute)
			case "zero-expiry":
				tok.ExpiresAt = time.Time{}
			case "stored-id":
				tok.ID = uuid.New()
			case "stored-run":
				tok.RunID = uuid.New()
			case "stored-scope":
				tok.Scopes = []string{"mcp:read", grant + "-other"}
			case "missing-binding":
				tok.Binding = nil
			case "zero-stage":
				b.StageID = uuid.Nil
			case "empty-attempt":
				b.StageAttempt = ""
			case "blank-attempt":
				b.StageAttempt = " \u2003"
			case "missing-base":
				b.BaseSHA = ""
			case "invalid-base":
				b.BaseSHA = "x" + b.BaseSHA[1:]
			case "uppercase-base":
				b.BaseSHA = strings.ToUpper(b.BaseSHA)
			case "stage-error":
				stages.err = errors.New("storage-canary")
			case "nil-stage":
				stages.rows = append(stages.rows, nil)
			case "absent":
				stages.rows = nil
				if matchPlanDefectAttempt(row, nil, b) != nil {
					t.Fatal("matched an absent stage")
				}
			case "terminal-run":
				row.State = run.StateSucceeded
			case "wrong-stage":
				b.StageID = uuid.New()
			case "foreign-stage":
				stage.RunID = uuid.New()
			case "stale":
				b.StageAttempt = "2026-02-04T15:00:01.123+00:00"
			case "redispatched":
				dispatch = dispatch.Add(time.Second)
			case "plan", "review", "deploy", "acceptance":
				stage.Type = run.StageType(tc.name)
			case "pending":
				stage.State = run.StageStatePending
			case "parked":
				stage.State = run.StageStateAwaitingScopeDecision
			case "completed":
				stage.State = run.StageStateSucceeded
			case "stamp-less":
				stage.DispatchedAt = nil
				if matchPlanDefectAttempt(row, stage, b) != nil {
					t.Fatal("matched a stage without dispatch")
				}
			case "zero-stamp":
				dispatch = time.Time{}
				b.StageAttempt = "0001-01-01T00:00:00Z"
			default:
				t.Fatal("missing fixture")
			}
			w := httptest.NewRecorder()
			got := s.planDefectBearerPreflight(w, req, row, id)
			if body.Len() != int(body.Size()) || len(tokens.ids) != tc.tokens || len(stages.ids) != tc.lists || stages.getRunCalls != 0 {
				t.Errorf("body bytes read=%d, run reads=%d, token/stage reads=%d/%d, want 0, 0, %d/%d",
					int(body.Size())-body.Len(), stages.getRunCalls, len(tokens.ids), len(stages.ids), tc.tokens, tc.lists)
			}
			if len(tokens.ids) == 1 && tokens.ids[0] != tokenID || len(stages.ids) == 1 && stages.ids[0] != row.ID {
				t.Error("lookup did not use authenticated token ID and cleared run ID")
			}
			for _, secret := range []string{bearer, "storage-canary", "body-canary", want.BaseSHA} {
				if strings.Contains(w.Body.String(), secret) || strings.Contains(logs.String(), secret) {
					t.Error("sensitive data in response or log")
				}
			}
			if tc.code != "" {
				var env errorEnvelope
				err := json.Unmarshal(w.Body.Bytes(), &env)
				if got != nil || w.Code != tc.status || err != nil || env.Error.Code != tc.code {
					t.Fatalf("authority=%t, got %d %q, want refusal %d %q", got != nil, w.Code, env.Error.Code, tc.status, tc.code)
				}
				return
			}
			expect := planDefectAuthority{TokenID: tokenID, Subject: id.Subject, Bearer: bearer, Binding: want, DispatchedAt: dispatch}
			b.BaseSHA = ""
			dispatch = time.Time{}
			if got == nil || *got != expect || w.Body.Len() != 0 || w.Code != tc.status {
				t.Fatal("expected exact immutable authority and no response")
			}
		})
	}
}

// The outer gate admits either scope. Only the REST action can decide
// whether it is the right one. Count both hops before inspecting the row.
func TestMCPToolScopeTable_CaptainRequest(t *testing.T) {
	const name = "fishhawk_captain_request"
	list := callToolBody(1, name, map[string]any{"action": "list"})
	raise := callToolBody(2, name, map[string]any{"action": "raise", "kind": "action", "repository": crRepo, "step": "Check the release"})
	pg := newCRPG(t, captainrequest.Limits{}, nil)
	factory := &countingMCPFactory{}
	f := newMCPFixture(t, func(c *Config) {
		c.MCPServerFactory = factory.factory
		c.CaptainRequestDesk = pg.desk
		c.AuditRepo = pg.audit
	})
	issue := func(scopes ...string) string {
		tok, err := f.tokens.IssueForAccount(t.Context(), "operator-agent/inbox", scopes, pg.account.String())
		if err != nil {
			t.Fatal(err)
		}
		return tok.PlainText
	}
	status, body := f.postMCP(t, issue("write:approvals"), "", list)
	if status != 403 || !strings.Contains(body, "insufficient_scope") || factory.calls.Load() != 0 || len(f.recorder.snapshot()) != 0 {
		t.Fatalf("approvals-only list: HTTP %d, factory=%d inner=%d, want 403 insufficient_scope and zero forwarding: %.300s", status, factory.calls.Load(), len(f.recorder.snapshot()), body)
	}
	for _, tc := range []struct {
		scope, call, want string
		refused           bool
	}{
		{"read:audit", list, `"items":[]`, false},
		{"read:audit", raise, "insufficient_scope", true},
		{"write:stages", list, "insufficient_scope", true},
		{"write:stages", raise, `"id":"A1"`, false},
	} {
		before := factory.calls.Load()
		f.recorder.reset()
		bearer := issue(tc.scope)
		failed, _, text := wpgToolResult(t, f, bearer, tc.call)
		calls := f.recorder.snapshot()
		if failed != tc.refused || !strings.Contains(text, tc.want) || factory.calls.Load() <= before || len(calls) != 1 || calls[0].path != "/v0/captain-requests" || calls[0].auth != "Bearer "+bearer || calls[0].cookie != "" {
			t.Errorf("%s want %s through one REST call, got failure=%v calls=%d %.300s", tc.scope, tc.want, failed, len(calls), text)
		}
	}
	rule, ok := mcpToolScopeFor(name)
	if !ok || rule.runBoundSubjectOK || !slices.Equal(rule.anyOf, []string{"read:audit", "write:stages"}) {
		t.Fatalf("wrong scope rule: %+v", rule)
	}
	for _, tc := range []struct {
		subject string
		scopes  []string
		want    bool
	}{
		{"svc:operator", nil, false},
		{"svc:operator", []string{"write:approvals"}, false},
		{"svc:operator", []string{"read:audit"}, true},
		{"svc:operator", []string{"write:stages"}, true},
		{"svc:operator", []string{"read:audit", "write:stages"}, true},
		{"mcp:run:44444444-4444-4444-4444-444444444444", []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments, scopeRunBoundMessages}, false},
	} {
		if rule.satisfiedBy(Identity{Subject: tc.subject, TokenID: "tok", Scopes: tc.scopes}) != tc.want {
			t.Errorf("%s scopes %v want admitted=%v", tc.subject, tc.scopes, tc.want)
		}
	}
}
