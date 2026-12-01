package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

// categoryPlanSurfaceSweep is the audit-log category for the entry
// runSurfaceSweep writes when it evaluates a plan's scope.files against the
// static surface-pattern registry (#763). Like plan_scope_precheck it is
// written even on a clean sweep (empty Findings) so a reader can
// distinguish "checked and clean" from "never checked" (an older run
// predating this feature).
const categoryPlanSurfaceSweep = "plan_surface_sweep"

// SurfaceSweepFinding is one missing-sibling result: the plan touched a
// trigger path belonging to a known multi-surface pattern but omitted one
// or more sibling surfaces that pattern requires move in lockstep.
//
// SubPlanTitle attributes the finding to a decomposition sub-plan when the
// trigger came from that sub-plan's own scope.files rather than the flat
// parent scope (#1077). Empty for parent-scope findings.
//
// Category is set ONLY by the prose-triggered audit-category rule (#3410,
// audit_category_sweep.go): the unregistered audit category the plan named.
// omitempty keeps every path-triggered finding's payload byte-identical.
//
// ForbiddenPath and ForbiddenPattern are set ONLY by the prose-triggered
// forbidden-criterion rule (#3620, forbidden_criterion_sweep.go): the
// repository path an acceptance criterion named and the implement-stage
// forbidden_paths glob that forbids it. Both carry omitempty for the same
// reason Category does — every existing finding's payload stays byte-identical.
//
// ForbiddenInScope (#5499) is set ONLY by the same rule: true when the plan
// itself puts the forbidden path in play as something to change — scoped
// (top-level, sub-plan or split phase, directory and glob tokens matched
// against the files under them), named as a change target by the criterion's
// own statement or verify_hint, or named by an approach step. The review
// prompt asserts UNENFORCEABLE CRITERION only then and otherwise renders the
// reviewer-judged FORBIDDEN PATH NAMED advisory. Its wire key is written by
// MarshalJSON and read by UnmarshalJSON below, never by the struct tag: every
// forbidden-criterion finding carries forbidden_in_scope, false included, so
// a reader can tell "not in play" from a row written before #5499. Such a
// legacy row (forbidden_pattern present, forbidden_in_scope ABSENT) decodes as
// true, so the re-dispatch path (redispatchPlanRound -> loadPlanGatePayload ->
// planGateEvidence) keeps its asserted UNENFORCEABLE CRITERION line rather
// than demoting a true positive to the advisory. Every other finding omits
// the key, so its payload stays byte-identical.
type SurfaceSweepFinding struct {
	Pattern          string   `json:"pattern"`
	TriggerPath      string   `json:"trigger_path"`
	MissingSiblings  []string `json:"missing_siblings"`
	SubPlanTitle     string   `json:"sub_plan_title,omitempty"`
	Category         string   `json:"category,omitempty"`
	ForbiddenPath    string   `json:"forbidden_path,omitempty"`
	ForbiddenPattern string   `json:"forbidden_pattern,omitempty"`
	ForbiddenInScope bool     `json:"-"`
}

// surfaceSweepFindingWire is SurfaceSweepFinding without its JSON methods,
// so the two below can delegate every other key to the struct tags.
type surfaceSweepFindingWire SurfaceSweepFinding

// MarshalJSON writes forbidden_in_scope on every finding that carries a
// forbidden_pattern, false included, and on no other finding.
func (f SurfaceSweepFinding) MarshalJSON() ([]byte, error) {
	aux := struct {
		surfaceSweepFindingWire
		ForbiddenInScope *bool `json:"forbidden_in_scope,omitempty"`
	}{surfaceSweepFindingWire: surfaceSweepFindingWire(f)}
	if f.ForbiddenPattern != "" {
		inScope := f.ForbiddenInScope
		aux.ForbiddenInScope = &inScope
	}
	return json.Marshal(aux)
}

// UnmarshalJSON reads forbidden_in_scope by PRESENCE, not by its zero value:
// an absent key on a finding with a forbidden_pattern is a pre-#5499 row and
// decodes as true (P1 of #5499), so a legacy true positive stays asserted.
func (f *SurfaceSweepFinding) UnmarshalJSON(data []byte) error {
	var aux struct {
		surfaceSweepFindingWire
		ForbiddenInScope *bool `json:"forbidden_in_scope"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*f = SurfaceSweepFinding(aux.surfaceSweepFindingWire)
	switch {
	case aux.ForbiddenInScope != nil:
		f.ForbiddenInScope = *aux.ForbiddenInScope
	case f.ForbiddenPattern != "":
		f.ForbiddenInScope = true
	}
	return nil
}

// CrossSliceClaim records which member files of a lockstep pattern one
// decomposition slice owns. SliceTitle is the sub-plan's title; Files are
// the pattern-member paths present in that slice's declared scope.files,
// slash-normalized and sorted.
type CrossSliceClaim struct {
	SliceTitle string   `json:"slice_title"`
	Files      []string `json:"files"`
}

// CrossSliceCouplingFinding is one cross-slice write-coupling result: a
// registered multi-surface lockstep pattern's member files are partitioned
// across 2+ DISTINCT decomposition slices, so completing the seam would
// force a later slice to modify a file owned by an earlier slice via a
// runtime scope amendment (which can time out, #1035). This is the INVERSE
// of the #1062 same-file-in-two-slices gate: there two slices DECLARE the
// same file; here distinct slices each own different members of a pattern
// that must move in lockstep. The fix is consolidation (one slice owns the
// whole seam), not dual declaration. Slices is sorted by SliceTitle.
//
// It ALSO carries the #4679 shared-path pattern (surfacePatternSliceSharedPath,
// sliceSharedPathFindings): two distinct slices DECLARE overlapping paths by
// directory containment, which the raw-equal #1062 gate does not refuse. Each
// claim then names the one path that slice declares.
type CrossSliceCouplingFinding struct {
	Pattern string            `json:"pattern"`
	Slices  []CrossSliceClaim `json:"slices"`
}

// SurfaceSweepPayload is the audit-payload shape for a plan_surface_sweep
// entry (#763). Findings is marshalled as an empty array (not null) on a
// clean sweep, mirroring scope_precheck's "checked and clean vs never
// checked" rationale. ScannedFiles is the count of scope.files evaluated.
// CrossSliceFindings carries the cross-slice coupling pass (#1102) and is
// likewise an empty array (not null) on a clean sweep.
type SurfaceSweepPayload struct {
	Findings           []SurfaceSweepFinding       `json:"findings"`
	ScannedFiles       int                         `json:"scanned_files"`
	CrossSliceFindings []CrossSliceCouplingFinding `json:"cross_slice_findings"`
	// AppliedExemptions records the plan-declared surface_sweep_exemptions
	// that actually suppressed a would-be missing-sibling finding (#1544).
	// Like Findings/CrossSliceFindings it marshals as an empty array (not
	// null) when nothing was suppressed, so a reader can distinguish "no
	// exemption applied" from a legacy plan predating the field. A
	// non-matching or non-firing declared exemption is a harmless no-op and
	// is NOT recorded here — only an exemption that removed a genuinely
	// absent sibling from the missing set appears.
	AppliedExemptions []AppliedExemption `json:"applied_exemptions"`
}

// AppliedExemption records one plan-declared surface_sweep_exemption that
// suppressed a would-be missing-sibling finding (#1544): the Pattern it
// belongs to, the Sibling path it exempted, the plan's stated Reason, and —
// for a decomposition sub-plan scope — the attributing SubPlanTitle. It is
// recorded in the audit payload and rendered to plan reviewers so a bogus
// reason stays challengeable: an exemption is never silent.
type AppliedExemption struct {
	Pattern      string `json:"pattern"`
	Sibling      string `json:"sibling"`
	Reason       string `json:"reason"`
	SubPlanTitle string `json:"sub_plan_title,omitempty"`
}

// surfacePattern is one entry in the static surface registry: when any
// Triggers path appears in a plan's scope.files, every Siblings path must
// also appear or the missing ones are flagged. A self-referential pattern
// (Triggers ∩ Siblings non-empty) is intentional — touching one render
// surface flags the missing peer.
type surfacePattern struct {
	Name     string
	Triggers []string
	Siblings []string
}

// surfacePatterns is the static registry keyed to the two production misses
// cited in #763. It is NOT call-graph analysis — broadening to that is
// explicitly out of scope. A rename of any path below would silently
// disable the sweep, so surface_sweep_test.go asserts every Trigger and
// Sibling path exists on disk to make a rename break loudly.
var surfacePatterns = []surfacePattern{
	{
		// #751/#755: the actor @-mention render surfaces. status_template.go
		// owns actorMention/renderActor; notifier.go owns renderApproverHandle.
		// Touching one without the other risks the wrong-user-ping class of
		// bug that recurred until both were changed together.
		Name: "actor @-mention render surfaces",
		Triggers: []string{
			"backend/internal/issuecomment/status_template.go",
			"backend/internal/issuecomment/notifier.go",
		},
		Siblings: []string{
			"backend/internal/issuecomment/status_template.go",
			"backend/internal/issuecomment/notifier.go",
		},
	},
	{
		// #742/#748: a new audit kind shipped without the mandated
		// docs/issue-comment-surfaces.md entry. The audit-kind emitters are
		// notifier.go and pullrequest.go; touching either without the
		// surfaces doc flags the doc per the CLAUDE.md mandate.
		Name: "audit kind requires surfaces doc",
		Triggers: []string{
			"backend/internal/issuecomment/notifier.go",
			"backend/internal/server/pullrequest.go",
		},
		Siblings: []string{
			"docs/issue-comment-surfaces.md",
		},
	},
	{
		// #873/#867: registering or removing a fishhawk_* MCP tool in
		// tools.go must move in lockstep with tools_test.go — whose
		// TestToolDescriptions_ConformToHouseStyle hardcodes
		// wantToolCount = 45 (plus the when/eligibility-leading house-style
		// assertion) and red-lines verify if the count drifts — and with
		// README.md, the tool library's tool listing. tools.go is the
		// trigger only (not a sibling): the pattern fires when the
		// registration file is in scope but a coupled file is missing.
		// Retargeted to backend/internal/mcpserver by E66.7 / #2408.
		Name: "mcp tool registration requires count test + readme",
		Triggers: []string{
			"backend/internal/mcpserver/tools.go",
		},
		Siblings: []string{
			"backend/internal/mcpserver/tools_test.go",
			"backend/internal/mcpserver/README.md",
		},
	},
	// #1077: a canonical docs/spec/*.schema.json edited without its
	// embedded mirror copies fails CI's schema-sync gate. scripts/sync-schemas
	// is the authoritative routing; each canonical schema fans out to a
	// DISTINCT mirror set, so each is its own pattern rather than one glob.
	// Each pattern is self-referential (Triggers == Siblings): touching any
	// member — including a mirror without the canonical — flags the missing
	// peers. The cli/internal/spec/schemas copy is the one routinely omitted.
	{
		Name: "plan-standard schema requires every mirror",
		Triggers: []string{
			"docs/spec/plan-standard-v1.schema.json",
			"backend/internal/plan/schemas/plan-standard-v1.schema.json",
			"runner/internal/plan/schemas/plan-standard-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/plan-standard-v1.schema.json",
			"backend/internal/plan/schemas/plan-standard-v1.schema.json",
			"runner/internal/plan/schemas/plan-standard-v1.schema.json",
		},
	},
	{
		Name: "workflow schema requires every mirror",
		Triggers: []string{
			"docs/spec/workflow-v0.schema.json",
			"backend/internal/spec/schemas/workflow-v0.schema.json",
			"cli/internal/spec/schemas/workflow-v0.schema.json",
		},
		Siblings: []string{
			"docs/spec/workflow-v0.schema.json",
			"backend/internal/spec/schemas/workflow-v0.schema.json",
			"cli/internal/spec/schemas/workflow-v0.schema.json",
		},
	},
	{
		// ADR-046 / #1381: workflow-v1 fans out to the same backend + cli
		// mirror set as v0 (scripts/sync-schemas' workflow-v* case). A v1
		// canonical edit without its mirrors red-lines CI's schema-sync gate;
		// self-referential (Triggers == Siblings) so touching any member —
		// including a mirror without the canonical — flags the missing peers.
		Name: "workflow-v1 schema requires every mirror",
		Triggers: []string{
			"docs/spec/workflow-v1.schema.json",
			"backend/internal/spec/schemas/workflow-v1.schema.json",
			"cli/internal/spec/schemas/workflow-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/workflow-v1.schema.json",
			"backend/internal/spec/schemas/workflow-v1.schema.json",
			"cli/internal/spec/schemas/workflow-v1.schema.json",
		},
	},
	{
		// ADR-067 / #2213: workflow-v2 fans out to the same backend + cli
		// mirror set as v0/v1 (scripts/sync-schemas' workflow-v* case). A v2
		// canonical edit without its mirrors red-lines CI's schema-sync gate;
		// self-referential (Triggers == Siblings) so touching any member —
		// including a mirror without the canonical — flags the missing peers.
		Name: "workflow-v2 schema requires every mirror",
		Triggers: []string{
			"docs/spec/workflow-v2.schema.json",
			"backend/internal/spec/schemas/workflow-v2.schema.json",
			"cli/internal/spec/schemas/workflow-v2.schema.json",
		},
		Siblings: []string{
			"docs/spec/workflow-v2.schema.json",
			"backend/internal/spec/schemas/workflow-v2.schema.json",
			"cli/internal/spec/schemas/workflow-v2.schema.json",
		},
	},
	{
		Name: "operator-role schema requires every mirror",
		Triggers: []string{
			"docs/spec/operator-role.schema.json",
			"backend/internal/operatorrole/schemas/operator-role.schema.json",
		},
		Siblings: []string{
			"docs/spec/operator-role.schema.json",
			"backend/internal/operatorrole/schemas/operator-role.schema.json",
		},
	},
	{
		Name: "operator-role-overlay schema requires every mirror",
		Triggers: []string{
			"docs/spec/operator-role-overlay.schema.json",
			"backend/internal/operatorrole/schemas/operator-role-overlay.schema.json",
		},
		Siblings: []string{
			"docs/spec/operator-role-overlay.schema.json",
			"backend/internal/operatorrole/schemas/operator-role-overlay.schema.json",
		},
	},
	{
		// ADR-151 / #5719: the watch role schema's canonical and embedded
		// mirror move in lockstep (scripts/sync-schemas' watch-role* arm),
		// self-referential like the operator-role entries.
		Name: "watch-role schema requires every mirror",
		Triggers: []string{
			"docs/spec/watch-role.schema.json",
			"backend/internal/operatorrole/schemas/watch-role.schema.json",
		},
		Siblings: []string{
			"docs/spec/watch-role.schema.json",
			"backend/internal/operatorrole/schemas/watch-role.schema.json",
		},
	},
	{
		// E77.1 / #3735 (ADR-081 #3727): the crew-message-v1 schema's
		// canonical and embedded-mirror copies must move in lockstep
		// (scripts/sync-schemas' crew-message-* case arm routes the canonical
		// to exactly ONE backend/internal/crewmessage/schemas mirror — the
		// contract is backend-owned, and neither the runner nor the CLI reads
		// or writes a crew message). Self-referential (Triggers == Siblings),
		// matching the grooming-report / operator-role entries. A later E77
		// child that ships the schema to a non-backend process adds its mirror
		// to BOTH lists here.
		Name: "crew-message schema requires every mirror",
		Triggers: []string{
			"docs/spec/crew-message-v1.schema.json",
			"backend/internal/crewmessage/schemas/crew-message-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/crew-message-v1.schema.json",
			"backend/internal/crewmessage/schemas/crew-message-v1.schema.json",
		},
	},
	{
		// E54.3 / #2235: the grooming-report-v1 schema's canonical and
		// embedded-mirror copies must move in lockstep (scripts/sync-schemas'
		// grooming-report-* case routes the canonical to exactly the one
		// backend/internal/plan/schemas mirror — the runner writes the report
		// but does not embed the schema). Self-referential (Triggers ==
		// Siblings), matching the operator-role / work-management entries.
		Name: "grooming-report schema requires every mirror",
		Triggers: []string{
			"docs/spec/grooming-report-v1.schema.json",
			"backend/internal/plan/schemas/grooming-report-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/grooming-report-v1.schema.json",
			"backend/internal/plan/schemas/grooming-report-v1.schema.json",
		},
	},
	{
		// #3921: the upkeep-report-v1 schema's canonical and embedded-mirror
		// copies must move in lockstep (scripts/sync-schemas' upkeep-report-*
		// case routes the canonical to exactly the one
		// backend/internal/plan/schemas mirror — the runner writes the report
		// but does not embed the schema). Self-referential (Triggers ==
		// Siblings), matching the grooming-report entry above.
		Name: "upkeep-report schema requires every mirror",
		Triggers: []string{
			"docs/spec/upkeep-report-v1.schema.json",
			"backend/internal/plan/schemas/upkeep-report-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/upkeep-report-v1.schema.json",
			"backend/internal/plan/schemas/upkeep-report-v1.schema.json",
		},
	},
	{
		// #4015: the comms-report-v1 schema's canonical and embedded-mirror
		// copies must move in lockstep (scripts/sync-schemas' comms-report-*
		// case routes the canonical to exactly the one
		// backend/internal/plan/schemas mirror — the runner writes the report
		// but does not embed the schema). Self-referential (Triggers ==
		// Siblings), matching the upkeep-report entry above.
		Name: "comms-report schema requires every mirror",
		Triggers: []string{
			"docs/spec/comms-report-v1.schema.json",
			"backend/internal/plan/schemas/comms-report-v1.schema.json",
		},
		Siblings: []string{
			"docs/spec/comms-report-v1.schema.json",
			"backend/internal/plan/schemas/comms-report-v1.schema.json",
		},
	},
	{
		// #1101/#1006 case 2: the work-management-v0 schema's canonical and
		// embedded-mirror copies must move in lockstep. Self-referential
		// (Triggers == Siblings): a field-add touching the canonical without
		// its mirror flags within a slice; canonical and mirror split across
		// decomposition slices flags as a cross-slice coupling finding (#1102).
		//
		// #3203: the CLI mirror was MISSING from this pattern. The
		// scripts/sync-schemas work-management-v* case arm has copied the
		// canonical schema to cli/internal/spec/schemas/ since E54.11 /
		// #2801 (`fishhawk validate` checks a repo's conventions file
		// against it before the charter read), so the arm routes TWO
		// mirrors, not one; the registry carried only the backend copy and
		// would not have flagged a canonical edit that skipped the CLI one.
		Name: "work-management schema requires every mirror",
		Triggers: []string{
			"docs/spec/work-management-v0.schema.json",
			"backend/internal/workmgmt/schemas/work-management-v0.schema.json",
			"cli/internal/spec/schemas/work-management-v0.schema.json",
		},
		Siblings: []string{
			"docs/spec/work-management-v0.schema.json",
			"backend/internal/workmgmt/schemas/work-management-v0.schema.json",
			"cli/internal/spec/schemas/work-management-v0.schema.json",
		},
	},
}

// surfaceCouplingPatternsForPrompt maps the static surfacePatterns registry
// into the prompt-package wire type so the plan-stage prompt handler can thread
// the sibling map into the plan prompt (#763/#1797). The registry stays the
// SINGLE SOURCE OF TRUTH — this accessor is a pure structural projection with
// no second copy of the coupling knowledge, so a registry edit propagates to
// the prompt with no drift. Called only from the StageTypePlan block of the two
// prompt handlers (handleGetStagePrompt / handleGetStagePromptRender) so the
// signed prompt and the render preview stay byte-identical.
func surfaceCouplingPatternsForPrompt() []prompt.SurfaceCouplingPattern {
	out := make([]prompt.SurfaceCouplingPattern, 0, len(surfacePatterns))
	for _, p := range surfacePatterns {
		out = append(out, prompt.SurfaceCouplingPattern{
			Name:     p.Name,
			Triggers: append([]string(nil), p.Triggers...),
			Siblings: append([]string(nil), p.Siblings...),
		})
	}
	return out
}

// toSlashPath normalizes a path to forward slashes on EVERY runtime.
// filepath.ToSlash only rewrites the HOST OS separator, so on the Unix
// server it leaves a Windows-style backslash path untouched — a
// schema-valid `sibling` like `backend\internal\issuecomment\notifier.go`
// would then never match the slash-form registry sibling and the exemption
// (or trigger/scope match) would silently become a no-op (#1544).
// Backslash is not a legal path separator in this registry's slash-form
// domain, so replacing it unconditionally is safe and matches the
// documented "backslash-separated paths still match" contract.
func toSlashPath(p string) string {
	return strings.ReplaceAll(p, "\\", "/")
}

// evaluateSurfaceSweep is the pure matcher: for each pattern, if any
// Trigger path is in scope, it reports the Siblings absent from scope as a
// finding. Reporting only absent siblings means a self-referential pattern
// never flags a sibling already present. MissingSiblings is sorted for
// deterministic output. Paths are slash-normalized (via toSlashPath, which
// works on every runtime) so a plan listing backslash-separated paths still
// matches.
//
// A plan-declared surface_sweep_exemption naming (pattern.Name, sibling)
// suppresses that sibling from the missing set (#1544): the finding is
// suppressed only when the pattern's missing set is FULLY covered by
// exemptions — a partial exemption still fires a finding listing the
// remaining uncovered siblings. Only an exemption that removes a genuinely
// absent sibling is returned in the second result (an applied exemption);
// a non-matching, non-firing, or already-scoped-sibling exemption is a
// harmless no-op and is not returned. Applied exemptions carry the plan's
// reason so the caller can render it to reviewers as challengeable. Stays
// pure — no receiver, no I/O.
func evaluateSurfaceSweep(scopeFiles []string, patterns []surfacePattern, exemptions []plan.SurfaceSweepExemption) ([]SurfaceSweepFinding, []AppliedExemption) {
	scope := make(map[string]bool, len(scopeFiles))
	for _, f := range scopeFiles {
		scope[toSlashPath(f)] = true
	}

	// Index exemptions by (pattern name, slash-normalized sibling) so a
	// firing pattern can look up an exemption for an absent sibling in O(1),
	// preserving the declared reason.
	type exKey struct{ pattern, sibling string }
	exByKey := make(map[exKey]plan.SurfaceSweepExemption, len(exemptions))
	for _, e := range exemptions {
		exByKey[exKey{e.Pattern, toSlashPath(e.Sibling)}] = e
	}

	var findings []SurfaceSweepFinding
	var applied []AppliedExemption
	for _, p := range patterns {
		trigger, matched := "", false
		for _, t := range p.Triggers {
			if pathMatches(scope, t) {
				trigger, matched = toSlashPath(t), true
				break
			}
		}
		if !matched {
			continue
		}
		var missing []string
		for _, sib := range p.Siblings {
			if pathMatches(scope, sib) {
				continue
			}
			sibNorm := toSlashPath(sib)
			// Sibling absent from scope: a plan-declared exemption naming
			// (this pattern, this sibling) suppresses it from the missing
			// set and is recorded as applied for reviewer visibility.
			if e, ok := exByKey[exKey{p.Name, sibNorm}]; ok {
				applied = append(applied, AppliedExemption{
					Pattern: p.Name,
					Sibling: sibNorm,
					Reason:  e.Reason,
				})
				continue
			}
			missing = append(missing, sibNorm)
		}
		if len(missing) == 0 {
			continue
		}
		sort.Strings(missing)
		findings = append(findings, SurfaceSweepFinding{
			Pattern:         p.Name,
			TriggerPath:     trigger,
			MissingSiblings: missing,
		})
	}
	return findings, applied
}

// pathMatches reports whether the registry path is present in the scope
// set. It is a thin indirection over exact slash-normalized equality so the
// matcher stays glob-ready: a future registry entry needing prefix/glob
// triggers extends this helper without touching evaluateSurfaceSweep.
func pathMatches(scope map[string]bool, registryPath string) bool {
	return scope[toSlashPath(registryPath)]
}

// evaluateCrossSliceCoupling is the pure cross-slice detector (#1102): for
// each registered pattern it computes the pattern's member-file set
// (Triggers ∪ Siblings, slash-normalized, deduped) and which DECLARING
// decomposition slice owns each present member. When the owned members are
// claimed by 2+ DISTINCT slices the seam is split across the fan-out, so
// completing it would need a runtime scope amendment (which can time out,
// #1035) — it emits one CrossSliceCouplingFinding naming each involved
// slice and the member files it owns.
//
// Only sub-plans that DECLARE a scope are partitioned: an undeclared scope
// inherits the parent's full scope.files and cannot partition unsoundly —
// identical rationale to checkCrossSliceSharedFiles (#1062) and the #1077
// sub-plan sweep. A single slice listing the same member twice collapses to
// one claimant (map semantics). Output is deterministic: slices sorted by
// title, files sorted. Returns nil when nothing is split. Pure — no Server
// receiver, no I/O — exactly like evaluateSurfaceSweep.
func evaluateCrossSliceCoupling(parsedPlan *plan.Plan, patterns []surfacePattern) []CrossSliceCouplingFinding {
	if parsedPlan.Decomposition == nil {
		return nil
	}

	// Per-slice ownership: sliceFiles[title] is the set of that slice's
	// declared, slash-normalized scope.files. Only declaring slices count.
	sliceFiles := make(map[string]map[string]bool)
	for _, sp := range parsedPlan.Decomposition.SubPlans {
		if sp.Scope == nil {
			continue
		}
		files := make(map[string]bool, len(sp.Scope.Files))
		for _, f := range sp.Scope.Files {
			files[toSlashPath(f.Path)] = true
		}
		sliceFiles[sp.Title] = files
	}

	var findings []CrossSliceCouplingFinding
	for _, p := range patterns {
		// Member-file set: Triggers ∪ Siblings, deduped.
		members := make(map[string]bool, len(p.Triggers)+len(p.Siblings))
		for _, m := range p.Triggers {
			members[toSlashPath(m)] = true
		}
		for _, m := range p.Siblings {
			members[toSlashPath(m)] = true
		}

		// Which member files each declaring slice owns.
		owned := make(map[string][]string)
		for title, files := range sliceFiles {
			for member := range members {
				if files[member] {
					owned[title] = append(owned[title], member)
				}
			}
		}
		if len(owned) < 2 {
			continue
		}

		claims := make([]CrossSliceClaim, 0, len(owned))
		for title, files := range owned {
			sort.Strings(files)
			claims = append(claims, CrossSliceClaim{SliceTitle: title, Files: files})
		}
		sort.Slice(claims, func(i, j int) bool { return claims[i].SliceTitle < claims[j].SliceTitle })
		findings = append(findings, CrossSliceCouplingFinding{
			Pattern: p.Name,
			Slices:  claims,
		})
	}
	return findings
}

// runSurfaceSweep evaluates an uploaded plan's scope.files against the
// static surface registry and records the result as an advisory
// plan_surface_sweep audit entry (#763). It catches the class of bug where
// a plan moves one surface of a multi-surface pattern but forgets its
// siblings — e.g. editing an @-mention render surface without its peer, or
// adding an audit kind without the mandated surfaces-doc entry.
//
// Advisory-only and fail-open, matching runScopePrecheck's degradation
// contract verbatim: it guards on RunRepo+AuditRepo, resolves the run
// first, and on any failure (run not resolvable, parse error, audit-append
// failure) WARN-logs and returns without unwinding the upload. Gating on a
// resolvable run keeps it from recording an orphan advisory entry against a
// run that doesn't exist (legacy/not-found), exactly as the scope pre-check
// does — and since #3620 the run row is load-bearing in its own right, not
// only a liveness gate: the forbidden-criterion rule reads the run's
// implement-stage forbidden_paths off it, so the sweep no longer depends on
// the plan's scope.files alone.
//
// Since #3620 it ALSO reads the run's implement-stage path constraints via
// the existing fail-open s.resolveImplementConstraints — the same helper
// runScopePrecheck calls on this request path — to feed the
// forbidden-criterion rule. That read inherits the helper's contract
// verbatim: an absent, unparseable or implement-stage-less spec (or one
// configuring no forbidden_paths) skips the rule entirely and the payload is
// byte-identical to before the rule existed. It is a SECOND parse of a value
// already parsed once per plan upload — a bounded in-memory cost, taken
// deliberately so the two advisory evaluators stay independent rather than
// threading state between them.
//
// Returns the computed result payload so handleShipPlan can thread it
// into the plan-review prompt's gate-evidence section (#963); nil on
// every fail-open path (no result was computed). An audit-append failure
// still returns the computed result — the entry is observability, the
// evaluation itself succeeded.
func (s *Server) runSurfaceSweep(ctx context.Context, runID, stageID uuid.UUID, planBody []byte) *SurfaceSweepPayload {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return nil
	}

	// Resolve the run first so the sweep only records against a real,
	// resolvable run — matching runScopePrecheck's degradation contract. The
	// row is kept (it was discarded before #3620) to feed the fail-open
	// implement-constraints read the forbidden-criterion rule needs.
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "surface sweep: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}

	// handleShipPlan validates SCHEMA only, so a semanticCheck rule plan.Parse
	// adds fails here: log, record the skip note (#5392 HH6) and skip rather
	// than block. No plan_surface_sweep row is written.
	parsedPlan, perr := plan.Parse(planBody)
	if perr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "surface sweep: parse plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", perr.Error()),
		)
		s.recordAdvisorySweepSkipped(ctx, runID, stageID, advisorySweepSurfaceSweep, perr)
		return nil
	}

	scopeFiles := make([]string, 0, len(parsedPlan.Scope.Files))
	for _, f := range parsedPlan.Scope.Files {
		scopeFiles = append(scopeFiles, f.Path)
	}

	// The plan's declared surface_sweep_exemptions apply to the flat parent
	// scope AND every sub-plan scope (#1544): a top-level exemption suppresses
	// the matching missing-sibling finding wherever it would otherwise fire.
	exemptions := parsedPlan.SurfaceSweepExemptions

	findings, applied := evaluateSurfaceSweep(scopeFiles, surfacePatterns, exemptions)

	// Evaluate each decomposition sub-plan's own scope.files too (#1077):
	// an under-scoped slice's coupling gap must surface at the parent plan
	// gate the operator approves, since the fan-out child runs are
	// implement-only and never re-upload a plan. Findings and applied
	// exemptions are attributed to their sub-plan via SubPlanTitle; the
	// parent ScannedFiles count is unchanged. evaluateSurfaceSweep stays pure.
	if parsedPlan.Decomposition != nil {
		for _, sp := range parsedPlan.Decomposition.SubPlans {
			if sp.Scope == nil {
				continue
			}
			subFiles := make([]string, 0, len(sp.Scope.Files))
			for _, f := range sp.Scope.Files {
				subFiles = append(subFiles, f.Path)
			}
			subFindings, subApplied := evaluateSurfaceSweep(subFiles, surfacePatterns, exemptions)
			for _, f := range subFindings {
				f.SubPlanTitle = sp.Title
				findings = append(findings, f)
			}
			for _, a := range subApplied {
				a.SubPlanTitle = sp.Title
				applied = append(applied, a)
			}
		}
	}

	// Audit-category rule (#3410): a prose-named audit category absent from
	// audit.KnownCategories while backend/internal/audit/categories.go is in
	// neither the top-level nor any sub-plan scope. Plan-level (no
	// SubPlanTitle) because the mention is in the plan's own prose; carried in
	// this same plan_surface_sweep entry so the rule introduces no category
	// of its own. NOT a surfacePatterns entry: it is prose-triggered, not
	// path-triggered, so the plan-prompt sibling map is unchanged.
	catFindings, catApplied := evaluateAuditCategoryRule(parsedPlan, audit.IsKnownCategory, exemptions)
	findings = append(findings, catFindings...)
	applied = append(applied, catApplied...)

	// Forbidden-criterion rule (#3620): an acceptance criterion naming a
	// repository path the implement stage's forbidden_paths structurally
	// forbids the agent from touching. Carried in this same
	// plan_surface_sweep entry (no category of its own), plan-level like the
	// audit-category rule, and gated on the SAME fail-open spec read
	// runScopePrecheck uses — when the spec is absent, unparseable, the
	// workflow is missing, has no implement stage, or configures no
	// forbidden_paths, the rule is skipped and the payload is unchanged.
	if constraints, _, ok := s.resolveImplementConstraints(ctx, runRow); ok && len(constraints.ForbiddenPaths) > 0 {
		fcFindings, fcApplied := evaluateForbiddenCriterionRule(parsedPlan, constraints.ForbiddenPaths, exemptions)
		findings = append(findings, fcFindings...)
		applied = append(applied, fcApplied...)
	}

	if findings == nil {
		// Marshal an empty array rather than null so the audit payload's
		// "checked and clean" state is explicit (a missing entry means
		// "never checked").
		findings = []SurfaceSweepFinding{}
	}

	if applied == nil {
		// Empty array (not null), same "checked and clean" rationale as
		// findings: an explicit "no exemption applied" rather than a
		// legacy plan that predates the field.
		applied = []AppliedExemption{}
	}

	// Cross-slice coupling pass (#1102): when a registered lockstep
	// pattern's member files are partitioned across distinct decomposition
	// slices, completing the seam would need a runtime scope amendment that
	// can time out (#1035). Pure evaluator, guarded on a decomposition;
	// normalize nil to an empty slice so the payload marshals an array.
	crossSlice := evaluateCrossSliceCoupling(parsedPlan, surfacePatterns)
	// Shared-path pass (#4679): a path two distinct slices both declare by
	// directory containment rides the same CROSS-SLICE COUPLING reviewer line
	// under surfacePatternSliceSharedPath.
	crossSlice = append(crossSlice, sliceSharedPathFindings(parsedPlan)...)
	if crossSlice == nil {
		crossSlice = []CrossSliceCouplingFinding{}
	}

	result := &SurfaceSweepPayload{
		Findings:           findings,
		ScannedFiles:       len(scopeFiles),
		CrossSliceFindings: crossSlice,
		AppliedExemptions:  applied,
	}
	payload, _ := json.Marshal(result)
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  categoryPlanSurfaceSweep,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "surface sweep: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()),
		)
	}
	return result
}
