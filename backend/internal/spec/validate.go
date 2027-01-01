package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kuhlman-labs/fishhawk/backend/internal/agentpaths"
)

// Validate runs the semantic checks that the JSON Schema can't
// express. Schema-level validation (structure, enums, types) has
// already happened in Parse; this layer enforces graph-shape rules:
//
//   - Stage IDs are unique within a workflow.
//   - inputs[].from_stage references an existing stage in the same
//     workflow.
//   - approvers.any_of / approvers.all_of reference roles defined at
//     the top level. This rule is version-agnostic in code but
//     UNREACHABLE for a routed major >= 2 (E52.2 / #2214): workflow-v2
//     removed both the gate `approvers` allow-list and the top-level
//     `roles` map, so the v2removed sweep rejects either raw key before
//     a v2 document ever reaches Validate, leaving Gate.Approvers nil.
//     validateApproverRefs is RETAINED because Validate and the Spec
//     struct are shared across every major and v0/v1 documents still
//     carry both surfaces (deleting it would break the existing
//     TestParse_UndefinedApproverRole and the v0/v1 legacy-form pins).
//   - Plan-producing stages declare schema: standard_v1.
//   - type<->executor<->constraint binding (ADR-038 / #925): a deploy
//     stage must use a delegating executor and may carry only pre-flight
//     constraints; a non-deploy stage must not use either; and the
//     deployment artifact is deploy-only. These cross-member rules can't
//     live in the JSON Schema because the executor/constraint $defs are
//     shared across every stage type. The rules are version-agnostic —
//     they never fire on a v0 spec because the v0 schema rejects the
//     deploy members before Validate runs. The `acceptance` stage type
//     (ADR-049 / #1519, E31.2) is a non-deploy agent/human stage, so it
//     is covered by the SAME non-deploy branches with no acceptance-
//     specific code: a delegating executor, a pre-flight deploy
//     constraint, or the deployment artifact on an acceptance stage each
//     falls into the isDeploy==false else-branch below and is rejected
//     exactly as on any other non-deploy stage.
//   - workflow `applies_to` well-formedness (E53.3 / #2226; E53.15 / #2377):
//     the routing predicate is checked at its declaration site — `change_kind`
//     is rejected outright (no producer emits one), then the shared
//     Predicate.Validate runs at /workflows/<name>/applies_to, then a `paths`
//     criterion is refused on a workflow declaring no plan stage (the plan
//     gate is the only evaluator of `paths`, so such a declaration could never
//     be evaluated — the control-that-silently-does-nothing failure E53 exists
//     to prevent). All three rules are version-agnostic in code but
//     unreachable below major 2, because no v0/v1 schema declares the
//     property.
//   - post-hoc-constraint<->produced-artifact binding at major >= 2 (E52.7 /
//     #2219): a v2 stage carrying a post-hoc diff constraint must declare the
//     pull_request artifact. The stage TYPES are general (plan / implement /
//     review read as propose / apply / gate, ADR-067 §2), so validity binds to
//     what a stage produces, not to its name. v0/v1 keep the type-keyed rule.
//   - agent_instruction_paths binding (E80.12 / #3942): the opt-out from the
//     built-in agent-instruction-path constraint is valid only on an
//     implement stage, and each writable entry must be a canonical,
//     repo-relative agent-instruction path (validateAgentInstructionPaths).
//     Runs after the produced-artifact rule, alongside the #1888
//     diff_coverage block. v2-only in practice — no v0/v1 schema declares
//     the key.
//   - egress / permissions declaration binding (ADR-050 / #1532; generalized
//     E53.5 / #2228): BELOW major 2 an `egress` allowance is acceptance-stage-
//     only (frozen). AT major >= 2 an `egress` allowance (equivalently the
//     normalized `permissions.network` spelling) or a `permissions` block is
//     valid on any agent-executor stage and rejected on a human or delegate
//     executor; the `permissions` block's `write` globs and `shell` posture are
//     then validated. The block is DECLARATION-ONLY — validated, audited and
//     surfaced but not enforced until E51 #2133.
//   - review_conventions (ADR-068 / E55.2 / #2243): each declared entry's path
//     is a canonical repo-relative path and its applies_to is a well-formed
//     predicate without change_kind; a stage's reviewers.conventions is valid
//     only on a plan / implement stage, names declared entries only, and needs
//     an agent reviewer; and every declared entry is selected by some stage.
//     Rule order and the selection contract: review_conventions.go. v2-only in
//     practice — no v0/v1 schema declares either key.
//   - replay on acceptance stages only, with a positive total duration
//     that fits time.Duration. ParseBytes checks the count before decode.
//   - post-deploy acceptance binding (E35.1 / #1598, ADR-053): an input
//     consuming the `deployment` artifact is valid only on an acceptance
//     stage; its from_stage must name a deploy stage; that deploy stage's
//     allowed_environments must not include `production` (case-insensitive;
//     ADR-053 Decision 3 — staging-only, and the environment declaration is
//     the signal because a host string is not classified); and the consuming
//     acceptance stage must declare an egress allowance (egress.target_hosts,
//     or the normalized permissions.network spelling) naming the deployed
//     host. The four rules run in that order, right after the input's
//     from_stage resolves. Version-agnostic in code but unreachable below
//     major 2: only the workflow-v2 schema admits `deployment` in
//     $defs/input's artifact enum. Backend-only — the CLI's graph-shape port
//     does not carry them, so they surface via fishhawk_validate (MCP) and
//     run creation.
//   - reviewer_personas (ADR-084 / E55.8 / #3753): each declared persona's
//     remit.path is a canonical repo-relative path (the review_conventions
//     rule) and its agent.agent_version a well-formed range; a stage's
//     reviewers.personas is valid only on a plan / implement stage, names
//     declared personas only, and needs an agent reviewer; and every declared
//     persona is attached by some stage. Each rung runs immediately after its
//     review_conventions sibling. Rule order and the selection contract:
//     reviewer_personas.go. v2-only in practice.
//
// Validate is exported so tests and Spec-builder code can exercise
// the semantic layer without the YAML→schema round trip.
func Validate(s *Spec) error {
	if s == nil {
		return &ValidationError{Path: "/", Message: "nil spec"}
	}
	// review_conventions DECLARATION checks (E55.2 / #2243) run before the
	// workflow loop, so a malformed entry is reported ahead of any stage that
	// selects it; the per-stage selection checks run inside validateWorkflow
	// and the unreferenced-entry check after the loop. Rule order:
	// review_conventions.go.
	if err := validateReviewConventionDeclarations(s); err != nil {
		return err
	}
	// reviewer_personas (E55.8 / #3753) mirrors that placement rung for rung,
	// each persona rung immediately after its review_conventions sibling.
	// Rule order: reviewer_personas.go.
	if err := validateReviewerPersonaDeclarations(s); err != nil {
		return err
	}
	major := specVersionMajor(s.Version)
	for wfName, wf := range s.Workflows {
		if err := validateWorkflow(s, wfName, &wf, major); err != nil {
			return err
		}
	}
	if err := validateReviewConventionsReferenced(s); err != nil {
		return err
	}
	return validateReviewerPersonasReferenced(s)
}

// specVersionMajor parses a spec version string's major component, the way
// ParseBytes' schemaForVersion routes. It is used ONLY to select the FORM of
// a reported constraint path (see constraintPath), never to gate a rule. A
// missing / unparseable version returns 0 — which is also what a
// programmatically built *Spec with an empty Version yields, so the legacy
// index form is preserved for the Validate-only callers that rely on it.
func specVersionMajor(version string) int {
	majorPart := version
	if idx := strings.IndexByte(majorPart, '.'); idx >= 0 {
		majorPart = majorPart[:idx]
	}
	major, err := strconv.Atoi(majorPart)
	if err != nil {
		return 0
	}
	return major
}

// constraintPath renders the path segment naming a constraint in a
// validation error. Below major 2 that is the LIST INDEX the author wrote
// (`/constraints/0`). At major 2 and above a v2 document spells constraints
// as a single OBJECT that normalizes to a one-element slice, so an index
// names nothing the author wrote — the KIND does (`/constraints/change_freeze`).
// An empty kind (defensive: a Constraint with no field set) falls back to the
// index form rather than emitting a dangling `/constraints/`.
func constraintPath(major, idx int, kind string) string {
	if major >= 2 && kind != "" {
		return "/constraints/" + kind
	}
	return fmt.Sprintf("/constraints/%d", idx)
}

func validateWorkflow(s *Spec, name string, wf *Workflow, major int) error {
	stagePath := func(i int, suffix string) string {
		return fmt.Sprintf("/workflows/%s/stages/%d%s", name, i, suffix)
	}

	if err := validateAppliesTo(name, wf); err != nil {
		return err
	}

	// workflow `schedule` (E79.1 / #3725): the cross-field trigger rule,
	// cron grammar, timezone and never-fires checks. Runs right after
	// applies_to because its first rule reads applies_to.trigger, which is
	// therefore already a well-formed predicate here.
	if err := validateSchedule(name, wf); err != nil {
		return err
	}

	// workflow `escalations` well-formedness (E53.4 / #2227): the
	// only-ever-raise family, checked at the declaration site. Runs beside
	// applies_to and AFTER it, so a workflow wrong in both places reports
	// its routing declaration first (routing decides whether the workflow
	// is usable at all; an escalation only decides how strict it gets).
	// Version-agnostic in code but unreachable below major 2 — no v0/v1
	// schema declares the property.
	if err := validateEscalations(s, name, wf); err != nil {
		return err
	}

	seen := make(map[string]int, len(wf.Stages))
	for i, stage := range wf.Stages {
		if prev, ok := seen[stage.ID]; ok {
			return &ValidationError{
				Path:    fmt.Sprintf(PathFmtStageID, name, i),
				Message: fmt.Sprintf(MsgFmtDuplicateStageID, stage.ID, name, prev),
			}
		}
		seen[stage.ID] = i
	}

	for i, stage := range wf.Stages {
		isDeploy := stage.Type == StageTypeDeploy

		// type<->executor binding (ADR-038 / #925). The JSON Schema's
		// executor oneOf permits agent/human/delegate on ANY stage type
		// (the $def is shared across all types), so the deploy-vs-other
		// pairing is a graph-shape rule enforced here.
		if isDeploy {
			// A deploy stage MUST delegate (Fishhawk holds no deploy
			// logic/credentials) and MUST NOT run an agent or human.
			if stage.Executor.Delegate == nil {
				return &ValidationError{
					Path:    stagePath(i, "/executor"),
					Message: "deploy stage must use a delegating executor (executor.delegate); Fishhawk holds no deploy logic or credentials (ADR-038)",
				}
			}
			if stage.Executor.Agent != "" || stage.Executor.Human {
				return &ValidationError{
					Path:    stagePath(i, "/executor"),
					Message: "deploy stage must not use an agent or human executor; it delegates to an external pipeline via executor.delegate (ADR-038)",
				}
			}
			if err := validateWebhookSecretChannel(stage.Executor.Delegate, func(suffix string) string {
				return stagePath(i, "/executor/delegate"+suffix)
			}); err != nil {
				return err
			}
		} else if stage.Executor.Delegate != nil {
			// A delegating executor is meaningless off a deploy stage. This
			// else-branch is type-generic: it fires for an acceptance stage
			// (ADR-049) exactly as for plan/implement/review — acceptance is an
			// agent/human stage, never delegating.
			return &ValidationError{
				Path:    stagePath(i, "/executor/delegate"),
				Message: fmt.Sprintf("delegating executor (executor.delegate) is valid only on a deploy stage, not a %q stage (ADR-038)", stage.Type),
			}
		}

		// type<->constraint binding (ADR-038 / #925). Pre-flight deploy
		// constraints (allowed_environments, change_freeze,
		// required_upstream) are valid ONLY on a deploy stage; the
		// post-hoc diff constraints (max_files_changed, forbidden_paths,
		// allowed_paths, required_outcomes, diff_coverage,
		// agent_instruction_paths) are meaningless for a delegating deploy. Presence of change_freeze is detected via
		// the *bool pointer, so `{change_freeze: false}` on a non-deploy
		// stage is correctly rejected; diff_coverage presence (#1888) is
		// detected the same way, so it is rejected on a deploy stage
		// identically to its four post-hoc siblings.
		//
		// The loop stays a slice walk: it is correct for BOTH shapes — a
		// v0/v1 list of single-kind entries and the one-element slice a v2
		// object normalizes to. Only the reported PATH is version-aware
		// (constraintPath); the three binding MESSAGES below are verbatim
		// unchanged, which #2219 depends on.
		//
		// A FOURTH rule joins them at major >= 2 (E52.7 / #2219): a post-hoc
		// diff constraint is valid only on a stage that actually PRODUCES a
		// diff, i.e. declares the pull_request artifact. The stage types are
		// general — plan / implement / review are conceptually propose / apply
		// / gate (ADR-067 §2, names deliberately retained) — so a grooming-
		// shaped workflow runs on those same types and produces no diff at
		// all; keying diff-constraint validity on the type name would have
		// silently accepted a constraint that can never be evaluated.
		//
		// ORDER within the loop is a CONTRACT, not an accident (both
		// directions pinned by tests):
		//
		//  1. pre-flight-off-deploy and post-hoc-on-deploy (ADR-038) run
		//     FIRST, so a deploy stage keeps its existing message and never
		//     sees the new one, and a mixed v2 constraints OBJECT declaring
		//     both families keeps reporting the pre-flight diagnosis — that
		//     constraint is wrong regardless of what the stage produces
		//     (TestValidate_MixedPreflightPostHocConstraintObject_BindingOrderPinned).
		//  2. The produced-artifact rule runs NEXT, so a non-diff-producing
		//     stage gets the general "declare produces / drop the constraint"
		//     message rather than the narrower diff_coverage one.
		//  3. The #1888 diff_coverage block runs LAST, staying reachable at v2
		//     for a stage that DOES produce pull_request but is typed other
		//     than implement. The E80.12 / #3942 agent_instruction_paths block
		//     (validateAgentInstructionPaths) shares that last position for the
		//     same reason: its implement-only message is reachable only on a
		//     diff-producing stage typed other than implement.
		//
		// VERSION GATE: the produced-artifact rule fires only at major >= 2.
		// v0/v1 documents legitimately declare post-hoc constraints on an
		// implement stage with NO `produces` list at all (the v1.5 document in
		// TestParse_DiffCoverage_NoRegression is the concrete case), so
		// applying it below major 2 would newly reject valid specs. v2 is
		// where the generalization is licensed — and there, an absent or empty
		// `produces` list reads as "produces no diff" (see Stage.producesDiff
		// for why the permissive reading was rejected).
		for j, c := range stage.Constraints {
			if c.isPreflight() && !isDeploy {
				return &ValidationError{
					Path:    stagePath(i, constraintPath(major, j, c.preflightKindName())),
					Message: fmt.Sprintf("pre-flight deploy constraint is valid only on a deploy stage, not a %q stage (ADR-038)", stage.Type),
				}
			}
			if c.isPostHoc() && isDeploy {
				return &ValidationError{
					Path:    stagePath(i, constraintPath(major, j, c.postHocKindName())),
					Message: "post-hoc diff constraint is not valid on a deploy stage; a delegating deploy produces no reviewable diff (ADR-038)",
				}
			}
			if major >= 2 && c.isPostHoc() && !isDeploy && !stage.producesDiff() {
				kind := c.postHocKindName()
				return &ValidationError{
					Path: stagePath(i, constraintPath(major, j, kind)),
					Message: fmt.Sprintf(
						"post-hoc diff constraint %q is valid only on a stage that produces a diff; stage %q declares no pull_request artifact (ADR-067). Declare produces: [{artifact: pull_request}] on this stage, or remove the constraint.",
						kind, stage.ID,
					),
				}
			}
			// diff_coverage.report_path must stay inside the checkout
			// (#1888). The JSON Schema can express minLength but not
			// "repo-relative", and the runner reads the report by joining
			// this path onto a throwaway checkout of the committed tree —
			// so an absolute path or a `..` escape would read a file
			// outside the tree the measurement claims to describe. Reject
			// at parse time rather than as an opaque measurement failure.
			if c.DiffCoverage != nil {
				dcPath := constraintPath(major, j, "diff_coverage")
				if major < 2 {
					dcPath += "/diff_coverage"
				}
				// diff_coverage is an IMPLEMENT-stage constraint (#1888).
				// Only the implement path measures it: the runner's
				// measurement needs the staged, committed scope-only tree
				// the implement stage produces, and no other stage type
				// emits a diff_coverage signal. Because an ABSENT signal on
				// a declared constraint is by design a violation, declaring
				// it on (say) an acceptance stage whose bundle carries a
				// diff would be a GUARANTEED false category-B failure — the
				// exact false-RED this opt-in gate exists to avoid. Reject
				// it at parse time, where the spec author can act on it,
				// rather than at evaluation time on a real run.
				if stage.Type != "implement" {
					return &ValidationError{
						Path:    stagePath(i, dcPath),
						Message: fmt.Sprintf("diff_coverage is valid only on an implement stage, not a %q stage (#1888): the measurement is emitted by the implement runner, and a declared constraint with no measurement is a violation", stage.Type),
					}
				}
				if err := validRepoRelativePath(c.DiffCoverage.ReportPath); err != nil {
					return &ValidationError{
						Path:    stagePath(i, dcPath+"/report_path"),
						Message: err.Error(),
					}
				}
			}
			if c.AgentInstructionPaths != nil {
				if err := validateAgentInstructionPaths(stage, major, j, c.AgentInstructionPaths); err != nil {
					err.Path = stagePath(i, err.Path)
					return err
				}
			}
		}

		// agent_version compatibility ranges (E32.13 / #1743) are plain
		// strings to the JSON Schema, so a malformed range like ">=abc"
		// passes schema validation. Validate the syntactic shape here — on
		// the executor's agent branch and each heterogeneous reviewer — so a
		// bad range is a spec authoring error caught at parse time rather
		// than an opaque dispatch-time failure. Empty = absent (no
		// constraint), skipped.
		if stage.Executor.AgentVersion != "" {
			if err := ValidAgentVersionRange(stage.Executor.AgentVersion); err != nil {
				return &ValidationError{
					Path:    stagePath(i, "/executor/agent_version"),
					Message: err.Error(),
				}
			}
		}
		if stage.Reviewers != nil {
			for j, ar := range stage.Reviewers.Agents {
				if ar.AgentVersion == "" {
					continue
				}
				if err := ValidAgentVersionRange(ar.AgentVersion); err != nil {
					return &ValidationError{
						Path:    stagePath(i, fmt.Sprintf("/reviewers/agents/%d/agent_version", j)),
						Message: err.Error(),
					}
				}
			}
			// An explicit reviewers.authority (E53.2 / #2225) declares a
			// policy about AGENT verdicts, so it is incoherent with zero
			// agent reviewers — there is no verdict to gate on or to
			// surface. Reject a declared authority (EITHER value) when the
			// stage configures no agent reviewers, naming the stage and the
			// fix. `gateless` is the zero-agent outcome, never a declarable
			// policy. The schema enforces agents minItems:1, so the literal
			// `agents: []` form is already a schema error; this layer owns
			// the ABSENT-agents form. Version-agnostic in code but
			// unreachable below major 2 — no v0/v1 schema accepts the
			// property — matching this file's convention for such rules.
			if stage.Reviewers.Authority != "" && stage.Reviewers.AgentCount() == 0 {
				return &ValidationError{
					Path: stagePath(i, "/reviewers/authority"),
					Message: fmt.Sprintf(
						"stage %q: reviewers.authority: %q declares agent-reviewer authority but the stage configures no agent reviewers; declare at least one entry under reviewers.agents, or remove reviewers.authority to fall back to the count-derived ADR-027 default",
						stage.ID, stage.Reviewers.Authority),
				}
			}
			// reviewers.conventions (E55.2 / #2243): stage type, then each
			// selected name resolves, then an agent reviewer exists. Reads the
			// RESOLVED stage, so a selection inherited from defaults.reviewers
			// is checked on every stage that inherits it.
			if err := validateStageReviewConventions(s, name, i, &stage); err != nil {
				return err
			}
			// reviewers.personas (E55.8 / #3753): stage type, then each
			// attached name resolves, then an agent reviewer exists — the
			// conventions rung's shape, run after it.
			if err := validateStageReviewerPersonas(s, name, i, &stage); err != nil {
				return err
			}
		}

		// inputs[].from_stage cross-references must resolve.
		for j, in := range stage.Inputs {
			if in.FromStage == "" {
				continue
			}
			if _, ok := seen[in.FromStage]; !ok {
				return &ValidationError{
					Path:    fmt.Sprintf(PathFmtFromStage, name, i, j),
					Message: fmt.Sprintf(MsgFmtFromStageUnknown, in.FromStage, name),
				}
			}
			// Cannot reference self or a later stage; runs are
			// linear in v0.
			refIdx := seen[in.FromStage]
			if refIdx >= i {
				return &ValidationError{
					Path:    fmt.Sprintf(PathFmtFromStage, name, i, j),
					Message: fmt.Sprintf(MsgFmtFromStageNotEarlier, in.FromStage, refIdx, i),
				}
			}
			// Post-deploy acceptance binding (E35.1 / #1598, ADR-053). Runs
			// here, after the referent is known to exist and be earlier, so
			// wf.Stages[refIdx] is the resolved producer.
			if in.Artifact == string(ArtifactDeployment) {
				if err := validateDeploymentInput(name, i, j, &stage, &wf.Stages[refIdx]); err != nil {
					return err
				}
			}
		}

		// Plan-producing stages must declare schema: standard_v1.
		// MVP_SPEC §4.3: plans are schema-versioned for forward
		// compatibility; a missing schema directive is a
		// permanent-data-loss risk.
		for j, p := range stage.Produces {
			if p.Artifact == ArtifactPlan && p.Schema != "standard_v1" {
				return &ValidationError{
					Path: stagePath(i, fmt.Sprintf("/produces/%d/schema", j)),
					Message: fmt.Sprintf(
						"plan-producing stage must declare schema: standard_v1, got %q",
						p.Schema,
					),
				}
			}
			// The deployment artifact (ADR-038 / #925) is emitted only by
			// a deploy stage; declaring it elsewhere is a binding error.
			if p.Artifact == ArtifactDeployment && !isDeploy {
				return &ValidationError{
					Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
					Message: fmt.Sprintf(
						"deployment artifact is valid only on a deploy stage, not a %q stage (ADR-038)",
						stage.Type,
					),
				}
			}
			// The acceptance artifact (ADR-049 / #1531) is emitted only by
			// an acceptance stage; declaring it elsewhere is a binding error.
			// Mirror of the deployment binding above — the produces $def is
			// shared across every stage type, so this stage-type pairing is a
			// graph-shape rule enforced here rather than in the JSON Schema.
			if p.Artifact == ArtifactAcceptance && stage.Type != StageTypeAcceptance {
				return &ValidationError{
					Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
					Message: fmt.Sprintf(
						"acceptance artifact is valid only on an acceptance stage, not a %q stage (ADR-049)",
						stage.Type,
					),
				}
			}
			// The grooming_report artifact (ADR-065 §3 / #2235) is emitted only
			// by a `plan`-typed PROPOSE stage — ADR-067 §2 settled that the v0
			// stage-type names are retained but GENERAL, and `plan` reads as
			// PROPOSE. Third mirror of the deployment / acceptance bindings
			// above: the produces $def is shared across every stage type, so
			// this stage-type pairing is a graph-shape rule enforced here
			// rather than in the JSON Schema. The binding keys on the stage
			// TYPE, not on a workflow NAME — binding on a name would be unlike
			// every existing artifact binding and would make the artifact
			// undeclarable in any other propose workflow.
			if p.Artifact == ArtifactGroomingReport {
				if stage.Type != StageTypePlan {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
						Message: fmt.Sprintf(
							"grooming_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 — not a %q stage (ADR-065 §3)",
							stage.Type,
						),
					}
				}
				// Mirrors the plan/standard_v1 rule above and MVP_SPEC §4.3's
				// forward-compatibility argument: a grooming report is
				// schema-versioned, so an undeclared schema is a
				// permanent-data-loss risk.
				if p.Schema != GroomingReportSchemaVersion {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/schema", j)),
						Message: fmt.Sprintf(
							"grooming_report-producing stage must declare schema: %s, got %q",
							GroomingReportSchemaVersion, p.Schema,
						),
					}
				}
				// A propose stage proposes ONE thing: a plan OR a grooming
				// report, never both. Two proposal artifacts on one stage give
				// the plan-stage ingest discriminator two legitimate answers.
				for k, other := range stage.Produces {
					if k != j && other.Artifact == ArtifactPlan {
						return &ValidationError{
							Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
							Message: fmt.Sprintf(
								"stage %q declares both the plan and grooming_report artifacts; a propose stage proposes one thing — drop whichever this stage does not emit (ADR-065 §3)",
								stage.ID,
							),
						}
					}
				}
			}
			// The upkeep_report artifact (E79.2 / #3726) is the upkeep-scan
			// sibling of the grooming_report binding above: emitted only by a
			// `plan`-typed PROPOSE stage (ADR-067 §2), schema-versioned, and
			// never beside another proposal artifact. The block runs for
			// whichever produces entry carries the artifact, so both
			// declaration orders of a conflicting pair are refused here.
			if p.Artifact == ArtifactUpkeepReport {
				if stage.Type != StageTypePlan {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
						Message: fmt.Sprintf(
							"upkeep_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 — not a %q stage (E79.2)",
							stage.Type,
						),
					}
				}
				if p.Schema != UpkeepReportSchemaVersion {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/schema", j)),
						Message: fmt.Sprintf(
							"upkeep_report-producing stage must declare schema: %s, got %q",
							UpkeepReportSchemaVersion, p.Schema,
						),
					}
				}
				for k, other := range stage.Produces {
					if k == j {
						continue
					}
					if other.Artifact == ArtifactPlan || other.Artifact == ArtifactGroomingReport || other.Artifact == ArtifactCommsReport {
						return &ValidationError{
							Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
							Message: fmt.Sprintf(
								"stage %q declares both the upkeep_report and %s artifacts; a propose stage proposes one thing — drop whichever this stage does not emit (E79.2)",
								stage.ID, other.Artifact,
							),
						}
					}
				}
			}
			// The comms_report artifact (E81.5 / #3775) is the user-report-scan
			// sibling of the upkeep_report binding above: emitted only by a
			// `plan`-typed PROPOSE stage (ADR-067 §2), schema-versioned, and
			// never beside another proposal artifact. Like the upkeep block it
			// runs for whichever produces entry carries the artifact; the
			// upkeep block's conflict list names comms_report too, so an
			// upkeep-first pair is refused at the upkeep entry and every other
			// order of a conflicting pair is refused here.
			if p.Artifact == ArtifactCommsReport {
				if stage.Type != StageTypePlan {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
						Message: fmt.Sprintf(
							"comms_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 — not a %q stage (E81.5)",
							stage.Type,
						),
					}
				}
				if p.Schema != CommsReportSchemaVersion {
					return &ValidationError{
						Path: stagePath(i, fmt.Sprintf("/produces/%d/schema", j)),
						Message: fmt.Sprintf(
							"comms_report-producing stage must declare schema: %s, got %q",
							CommsReportSchemaVersion, p.Schema,
						),
					}
				}
				for k, other := range stage.Produces {
					if k == j {
						continue
					}
					if other.Artifact == ArtifactPlan || other.Artifact == ArtifactGroomingReport || other.Artifact == ArtifactUpkeepReport {
						return &ValidationError{
							Path: stagePath(i, fmt.Sprintf("/produces/%d/artifact", j)),
							Message: fmt.Sprintf(
								"stage %q declares both the comms_report and %s artifacts; a propose stage proposes one thing — drop whichever this stage does not emit (E81.5)",
								stage.ID, other.Artifact,
							),
						}
					}
				}
			}
		}

		// Egress / permissions declaration binding (ADR-050 / #1532;
		// generalized E53.5 / #2228). BELOW major 2 the acceptance-only egress
		// rule is FROZEN exactly as shipped: egress is valid only on an
		// acceptance stage — only an acceptance stage runs under the runner's
		// default-deny proxy. AT major >= 2 the binding GENERALIZES — an
		// `egress` allowance (equivalently the normalized `permissions.network`
		// spelling) or a `permissions` block is valid on any stage whose
		// executor is the AGENT branch, and rejected on a human or delegate
		// executor, because a stage that runs no agent has no such declaration
		// to make. permissions.network has already been folded into stage.Egress
		// by normalizeStagePermissions, so both spellings reach the same check.
		if major < 2 {
			if stage.Egress != nil && stage.Type != StageTypeAcceptance {
				return &ValidationError{
					Path: stagePath(i, "/egress"),
					Message: fmt.Sprintf(
						"egress allowance is valid only on an acceptance stage, not a %q stage (ADR-050)",
						stage.Type,
					),
				}
			}
		} else {
			if (stage.Egress != nil || stage.Permissions != nil) && stage.Executor.Agent == "" {
				ptr := "/egress"
				if stage.Permissions != nil {
					ptr = "/permissions"
				}
				return &ValidationError{
					Path:    stagePath(i, ptr),
					Message: fmt.Sprintf(MsgFmtPermissionsExecutorBinding, name, stage.ID, executorBranchName(stage.Executor)),
				}
			}
			if err := validateStagePermissions(stagePath(i, "/permissions"), stage.Permissions); err != nil {
				return err
			}
		}

		// concurrency.groups (ADR-094 D2/D3 / #4240; A2 / #4241): the rules
		// the schema cannot express. Version-agnostic in code but unreachable
		// below major 2 (no v0/v1 schema declares `concurrency`).
		if err := validateStageConcurrencyGroups(stagePath(i, "/concurrency/groups"), stage.Concurrency); err != nil {
			return err
		}

		// target (ADR-086 decision 4 / #3796; ADR-160 D1): acceptance-only,
		// exactly one of a name and a `provision` block, a name whose
		// registry variables would alias another name's is refused, and a
		// `provision` block's argv, budgets, size and egress count are checked.
		// Version-agnostic in code but unreachable below major 2 (no v0/v1
		// schema declares `target`).
		if err := validateStageTarget(name, stagePath(i, "/target"), stage); err != nil {
			return err
		}

		if stage.Replay != nil {
			if stage.Type != StageTypeAcceptance {
				return &ValidationError{Path: stagePath(i, "/replay"), Message: replayStageMessage}
			}
			if cap := stage.Replay.TimeCap; cap != nil && !validReplayTimeCap(*cap) {
				return &ValidationError{Path: stagePath(i, "/replay/time_cap"), Message: replayTimeMessage}
			}
		}

		// Approver role refs must resolve. Version-agnostic in code but
		// unreachable for major >= 2: a v2 gate can never carry Approvers
		// (the v2removed sweep rejects the raw `approvers` key upstream), so
		// this loop only ever fires for v0/v1 gates. Retained deliberately —
		// see the Validate header (E52.2 / #2214).
		for j, g := range stage.Gates {
			if g.Approvers == nil {
				continue
			}
			gatePath := stagePath(i, fmt.Sprintf("/gates/%d/approvers", j))
			if err := validateApproverRefs(s, gatePath, "any_of", g.Approvers.AnyOf); err != nil {
				return err
			}
			if err := validateApproverRefs(s, gatePath, "all_of", g.Approvers.AllOf); err != nil {
				return err
			}
		}
	}
	return validateAcceptanceTargetsAgree(name, wf.Stages, stagePath)
}

const replayStageMessage = "replay is valid only on an acceptance stage"
const replayTimeMessage = "replay.time_cap must total 1 through 9223372036854775807 nanoseconds"

// The schema already requires unsigned number/unit pairs. Check each
// addition because parsing the whole string can wrap to a positive total.
func validReplayTimeCap(value string) bool {
	var total time.Duration
	for value != "" {
		unit := strings.TrimLeft(value, "0123456789")
		rest := strings.TrimLeftFunc(unit, unicode.IsLetter)
		part, err := time.ParseDuration(value[:len(value)-len(rest)])
		if err != nil || part > math.MaxInt64-total {
			return false
		}
		total += part
		value = rest
	}
	return total > 0
}

// The acceptance target rules (ADR-086 decision 4 / #3796). Byte-identical
// copies live in cli/internal/spec/validate.go: the two Go modules cannot
// share a constant, so TestTargetMessageParity (cli/internal/spec) reads both
// files and requires each declaration verbatim. They must therefore stay
// single-line `const … = "…"` declarations.
//
// MsgFmtTargetNotAcceptance's arguments are the workflow, the stage id and the
// stage type; MsgFmtTargetProvisionerReservedSuffix's the workflow, the stage
// id and the provisioner name; MsgFmtTargetAcceptanceStagesDiffer's the
// workflow, the differing stage id and its rendered target, then the first
// acceptance stage id and its rendered target (targetDeclLabel).
// MsgFmtTargetStageEnvironmentExternal's and
// MsgFmtTargetStageEnvironmentPreviewTarget's arguments are the workflow and
// the stage id; MsgFmtTargetStageEnvironmentEgress's the workflow, the stage
// id and the resolved egress target hosts rendered with %q.
//
// The target.provision rules (ADR-160 D1): MsgFmtTargetNoSource's and
// MsgFmtTargetBothSources' arguments are the workflow and the stage id
// (reported at `…/target`); MsgFmtTargetProvisionArgv's the workflow, the
// stage id and the key (`argv` or `teardown_argv`, reported at
// `…/target/provision/<key>`); MsgFmtTargetProvisionBudget's the workflow, the
// stage id, the key (`timeout_secs` or `ready_timeout_secs`, reported at
// `…/target/provision/<key>`) and targetProvisionBudgetMaxSecs;
// MsgFmtTargetProvisionArgvTooLarge's the workflow, the stage id, the total
// bytes and targetProvisionArgvMaxBytes; MsgFmtTargetProvisionEgress's the
// workflow, the stage id and the resolved egress target hosts rendered with
// %q (both reported at `…/target/provision`). The two caps are parity-held
// too. An unknown key inside `provision` is refused by the schema and then by
// ParseBytes' DisallowUnknownFields decode into StageProvision, so it has no
// backend message.

// MsgFmtTargetNotAcceptance rejects a `target` block on a non-acceptance stage.
const MsgFmtTargetNotAcceptance = "workflow %q stage %q: `target` (target.provisioner or target.provision) is valid only on an acceptance stage, not a %q stage: it declares how the acceptance target is brought up, by an operator-registered provisioner name or a spec-declared target.provision argv (ADR-086 decision 4, ADR-160 D1)"

// MsgFmtTargetProvisionerReservedSuffix rejects a provisioner name ending in `_teardown` or `_ready`.
const MsgFmtTargetProvisionerReservedSuffix = "workflow %q stage %q: target.provisioner %q ends in the reserved suffix `_teardown` or `_ready`: its runner-host registry variables would alias another provisioner's (`x_teardown`'s FISHHAWK_ACCEPTANCE_PROVISIONER_X_TEARDOWN_CMD is `x`'s teardown command, and `x_ready`'s _TIMEOUT_SECS is `x`'s _READY_TIMEOUT_SECS), so choose a name without that suffix"

// MsgFmtTargetAcceptanceStagesDiffer rejects a workflow whose acceptance stages declare different targets.
const MsgFmtTargetAcceptanceStagesDiffer = "workflow %q: acceptance stage %q declares %s but the first acceptance stage %q declares %s: every acceptance stage of a workflow must declare the same `target`, because a run's acceptance provisioner is resolved from the workflow's first acceptance stage"

// MsgFmtTargetStageEnvironmentExternal rejects target.stage_environment with provisioner `none`.
const MsgFmtTargetStageEnvironmentExternal = "workflow %q stage %q: target.stage_environment is true but target.provisioner is `none`: a per-stage environment is brought up by a NAMED provisioner or a target.provision argv whose provision and teardown commands consume FISHHAWK_STAGE_PORT_BASE, FISHHAWK_STAGE_NAMESPACE and FISHHAWK_STAGE_ID, and an externally managed target cannot be moved to the stage's allocated port (ADR-115); name a registered provisioner, declare target.provision, or drop stage_environment"

// MsgFmtTargetStageEnvironmentEgress rejects target.stage_environment without exactly one loopback egress target host.
const MsgFmtTargetStageEnvironmentEgress = "workflow %q stage %q: target.stage_environment requires exactly one egress target host `localhost:<port>` or `127.0.0.1:<port>` (port 1-65535), got %q: the runner rebinds that single loopback target to the stage's allocated port block, and checks the block free on exactly the loopback addresses that host dials (ADR-115)"

// MsgFmtTargetStageEnvironmentPreviewTarget rejects target.stage_environment alongside the host preview-target concurrency group.
const MsgFmtTargetStageEnvironmentPreviewTarget = "workflow %q stage %q: target.stage_environment cannot be combined with the concurrency group {group: preview-target, scope: host}: an opted-in target is per-stage, which is ADR-094 D5's exit condition for that shared slot (ADR-115); remove the entry, or drop stage_environment to keep the fixed shared target"

// MsgFmtTargetNoSource rejects a `target` block declaring neither target.provisioner nor target.provision.
const MsgFmtTargetNoSource = "workflow %q stage %q: `target` declares neither target.provisioner nor target.provision: declare exactly one, an operator-registered provisioner name or a spec-declared provision argv (ADR-160 D1)"

// MsgFmtTargetBothSources rejects a `target` block declaring both target.provisioner and target.provision.
const MsgFmtTargetBothSources = "workflow %q stage %q: `target` declares both target.provisioner and target.provision: declare exactly one, because the runner brings the target up from either a registered provisioner name or the spec-declared provision argv, never both (ADR-160 D1)"

// MsgFmtTargetProvisionArgv rejects a target.provision argv or teardown_argv that is absent (argv only), empty, or holds an empty or non-string element.
const MsgFmtTargetProvisionArgv = "workflow %q stage %q: target.provision.%s must be a non-empty list of non-empty strings: the runner execs it directly as an argument vector (argv[0] the program, no shell, no templating), so an empty list or element declares no command (ADR-160 D1)"

// MsgFmtTargetProvisionBudget rejects a target.provision timeout_secs or ready_timeout_secs outside 1..targetProvisionBudgetMaxSecs.
const MsgFmtTargetProvisionBudget = "workflow %q stage %q: target.provision.%s must be a whole number of seconds from 1 to %d: omit it to keep the runner's default (300 s to provision, 60 s for readiness) (ADR-160 D1)"

// MsgFmtTargetProvisionArgvTooLarge rejects a target.provision whose argv plus teardown_argv exceed targetProvisionArgvMaxBytes.
const MsgFmtTargetProvisionArgvTooLarge = "workflow %q stage %q: target.provision argv and teardown_argv total %d bytes, over the %d-byte cap (the sum of every element's UTF-8 byte length): move a longer command into a repository script the argv invokes (ADR-160 D1)"

// MsgFmtTargetProvisionEgress rejects a target.provision stage that does not resolve exactly one egress target host.
const MsgFmtTargetProvisionEgress = "workflow %q stage %q: target.provision requires exactly one egress target host, got %q: the runner hands that single host to the provision command as FISHHAWK_PREVIEW_TARGET_HOST and probes it for the target's identity (ADR-160 D1)"

// targetProvisionArgvMaxBytes is the 4 KiB cap on a target.provision block's
// argv plus teardown_argv: the sum of every element's len() (UTF-8 bytes), with
// no separator or terminator bytes (ADR-160 D1).
const targetProvisionArgvMaxBytes = 4096

// targetProvisionBudgetMaxSecs is the largest target.provision timeout_secs or
// ready_timeout_secs (one day), so every accepted budget fits int and
// time.Duration on every platform. The schema declares the same maximum.
const targetProvisionBudgetMaxSecs = 86400

// targetReservedSuffixes are the provisioner-name suffixes whose registry
// variables alias another name's (ADR-086 decision 4 / #3796; H2 on #4659):
// FISHHAWK_ACCEPTANCE_PROVISIONER_<X>_TEARDOWN_CMD is both `x`'s teardown
// command and `x_teardown`'s provision command, and <X>_READY_TIMEOUT_SECS is
// both `x`'s readiness timeout and `x_ready`'s provision timeout.
var targetReservedSuffixes = []string{"_teardown", "_ready"}

// provisionerHasReservedSuffix reports whether name ends in a reserved suffix.
// The schema's not-pattern refuses the same names; this is the semantic copy
// so a hand-built Spec, or a schema drift, still cannot admit one.
func provisionerHasReservedSuffix(name string) bool {
	for _, suffix := range targetReservedSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// validateStageTarget enforces the per-stage target rules: the block is valid
// only on an acceptance stage, declares exactly one of a provisioner name and
// a `provision` block (ADR-160 D1), and a name must not carry a reserved
// suffix. A `provision` block's argv and teardown_argv must be non-empty lists
// of non-empty strings, its budgets 1..targetProvisionBudgetMaxSecs, its argv
// total at most targetProvisionArgvMaxBytes, and its stage must resolve
// exactly one egress target host. A stage that opts into the per-stage
// environment (target.stage_environment, ADR-115 / #4019) must also not name
// `none` (R1), resolve exactly one loopback egress target host (R2) and not
// declare the host preview-target group (R3); each is reported at
// `/target/stage_environment`, and each applies to a `provision` stage
// unchanged. A stage that has not opted in never reaches R1-R3. ptr is the
// stage's `/target` pointer.
func validateStageTarget(workflow, ptr string, stage Stage) error {
	if stage.Target == nil {
		return nil
	}
	if stage.Type != StageTypeAcceptance {
		return &ValidationError{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetNotAcceptance, workflow, stage.ID, stage.Type),
		}
	}
	named, provision := stage.Target.Provisioner != "", stage.Target.Provision
	if !named && provision == nil {
		return &ValidationError{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetNoSource, workflow, stage.ID),
		}
	}
	if named && provision != nil {
		return &ValidationError{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetBothSources, workflow, stage.ID),
		}
	}
	if named && provisionerHasReservedSuffix(stage.Target.Provisioner) {
		return &ValidationError{
			Path:    ptr + "/provisioner",
			Message: fmt.Sprintf(MsgFmtTargetProvisionerReservedSuffix, workflow, stage.ID, stage.Target.Provisioner),
		}
	}
	if provision != nil {
		if err := validateStageProvision(workflow, ptr, stage, provision); err != nil {
			return err
		}
	}
	if stage.Target.StageEnvironment && stage.Target.Provisioner == ProvisionerNone {
		return &ValidationError{
			Path:    ptr + "/stage_environment",
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentExternal, workflow, stage.ID),
		}
	}
	targetHosts := stageEgressTargetHosts(stage)
	if stage.Target.StageEnvironment && !stageEnvironmentEgressValid(targetHosts) {
		return &ValidationError{
			Path:    ptr + "/stage_environment",
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, workflow, stage.ID, targetHosts),
		}
	}
	if stage.Target.StageEnvironment && declaresHostPreviewTarget(stage.Concurrency) {
		return &ValidationError{
			Path:    ptr + "/stage_environment",
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, workflow, stage.ID),
		}
	}
	return nil
}

// validateStageProvision enforces a `provision` block's semantic copy of the
// schema (ADR-160 D1), in order: argv, teardown_argv, timeout_secs,
// ready_timeout_secs (each at `…/target/provision/<key>`), then the argv size
// cap and the egress target count (each at `…/target/provision`).
func validateStageProvision(workflow, ptr string, stage Stage, p *StageProvision) error {
	pptr := ptr + "/provision"
	if !provisionArgvValid(p.Argv, true) {
		return &ValidationError{
			Path:    pptr + "/argv",
			Message: fmt.Sprintf(MsgFmtTargetProvisionArgv, workflow, stage.ID, "argv"),
		}
	}
	if !provisionArgvValid(p.TeardownArgv, false) {
		return &ValidationError{
			Path:    pptr + "/teardown_argv",
			Message: fmt.Sprintf(MsgFmtTargetProvisionArgv, workflow, stage.ID, "teardown_argv"),
		}
	}
	for _, b := range []struct {
		key  string
		secs *int
	}{{"timeout_secs", p.TimeoutSecs}, {"ready_timeout_secs", p.ReadyTimeoutSecs}} {
		if b.secs != nil && (*b.secs < 1 || *b.secs > targetProvisionBudgetMaxSecs) {
			return &ValidationError{
				Path:    pptr + "/" + b.key,
				Message: fmt.Sprintf(MsgFmtTargetProvisionBudget, workflow, stage.ID, b.key, targetProvisionBudgetMaxSecs),
			}
		}
	}
	if total := provisionArgvBytes(p.Argv, p.TeardownArgv); total > targetProvisionArgvMaxBytes {
		return &ValidationError{
			Path:    pptr,
			Message: fmt.Sprintf(MsgFmtTargetProvisionArgvTooLarge, workflow, stage.ID, total, targetProvisionArgvMaxBytes),
		}
	}
	if hosts := stageEgressTargetHosts(stage); !provisionEgressTargetCountValid(hosts) {
		return &ValidationError{
			Path:    pptr,
			Message: fmt.Sprintf(MsgFmtTargetProvisionEgress, workflow, stage.ID, hosts),
		}
	}
	return nil
}

// provisionArgvValid reports whether argv is a valid target.provision argv:
// every element non-empty, and the list non-empty. A nil list is valid only
// when the key is optional (teardown_argv absent); a non-nil empty list never
// is.
func provisionArgvValid(argv []string, required bool) bool {
	if argv == nil {
		return !required
	}
	if len(argv) == 0 {
		return false
	}
	for _, a := range argv {
		if a == "" {
			return false
		}
	}
	return true
}

// provisionArgvBytes is the size targetProvisionArgvMaxBytes caps: the sum of
// the UTF-8 byte lengths of every argv and teardown_argv element, with no
// separator bytes.
func provisionArgvBytes(argv, teardownArgv []string) int {
	total := 0
	for _, list := range [][]string{argv, teardownArgv} {
		for _, a := range list {
			total += len(a)
		}
	}
	return total
}

// provisionEgressTargetCountValid reports whether a `provision` stage resolves
// exactly one egress target host (ADR-160 D1): the single host the runner
// hands the command as FISHHAWK_PREVIEW_TARGET_HOST. It is a COUNT, not R2's
// loopback rule, which applies only to an opted-in stage.
func provisionEgressTargetCountValid(hosts []string) bool {
	return len(hosts) == 1
}

// stageEgressTargetHosts returns the stage's resolved egress target hosts.
// ParseBytes has already folded a `permissions.network` declaration into
// Stage.Egress (normalizeStagePermissions); the Permissions fallback keeps a
// Spec built in Go and passed straight to Validate on the same rule.
func stageEgressTargetHosts(stage Stage) []string {
	if stage.Egress != nil {
		return stage.Egress.TargetHosts
	}
	if stage.Permissions != nil && stage.Permissions.Network != nil {
		return stage.Permissions.Network.TargetHosts
	}
	return nil
}

// stageEnvironmentEgressValid reports whether hosts is exactly one
// `<host>:<port>` whose host is `localhost` (ASCII case-insensitive) or the
// literal `127.0.0.1`, with a decimal port 1-65535 and no leading zero (R2,
// ADR-115 / #4019). Every other 127/8 literal, `::1`, a bare host and any
// non-loopback host are refused: the runner checks an allocated block free on
// exactly the loopback addresses the declared host dials, so the accepted
// hosts are pinned to the two whose addresses it knows.
func stageEnvironmentEgressValid(hosts []string) bool {
	if len(hosts) != 1 {
		return false
	}
	host, port, ok := strings.Cut(hosts[0], ":")
	if !ok || (!strings.EqualFold(host, "localhost") && host != "127.0.0.1") {
		return false
	}
	return validStageEnvironmentPort(port)
}

// validStageEnvironmentPort reports whether port is a canonical decimal port
// 1-65535: ASCII digits only, no sign and no leading zero.
func validStageEnvironmentPort(port string) bool {
	if port == "" || len(port) > 5 || port[0] == '0' {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

// declaresHostPreviewTarget reports whether c declares the host preview-target
// group (R3, ADR-115 / #4019) under the CANONICAL compare isHostCapacityEntry
// uses: scope and name whitespace-trimmed and lowercased. ParseBytes' schema
// already refuses a case or whitespace variant, so the fold is the backstop
// for a Spec built in Go. A repository-scoped group named preview-target, and
// the single-group shorthand (always repository-scoped), stay legal.
func declaresHostPreviewTarget(c *StageConcurrency) bool {
	if c == nil {
		return false
	}
	for _, g := range c.Groups {
		if strings.ToLower(strings.TrimSpace(g.Scope)) == ConcurrencyScopeHost &&
			strings.ToLower(strings.TrimSpace(g.Group)) == concurrencyHostPreviewTargetGroup {
			return true
		}
	}
	return false
}

// targetDeclLabel renders a stage's target declaration for
// MsgFmtTargetAcceptanceStagesDiffer. The CLI renders the raw tree the same
// way, so both validators report one string for one spec. The label covers
// the WHOLE block: a true stage_environment adds a suffix, and false renders
// exactly as absent, because the two declare the same thing. A `provision`
// block renders as `target.provision (sha256:<12 hex>)`, a fingerprint of
// its canonical string, so the message never echoes argv (ADR-160 D2 item
// 6). The label only RENDERS: agreement is decided on targetDeclKey.
func targetDeclLabel(t *StageTarget) string {
	return renderTargetDecl(t, provisionFingerprint)
}

// targetDeclKey is the comparison key validateAcceptanceTargetsAgree decides
// agreement on: the label's shape with a `provision` block's FULL canonical
// string in place of its truncated fingerprint, so two blocks whose
// fingerprints collide still differ.
func targetDeclKey(t *StageTarget) string {
	return renderTargetDecl(t, func(canonical string) string { return canonical })
}

// renderTargetDecl renders t with a `provision` block's canonical string
// passed through provision.
func renderTargetDecl(t *StageTarget, provision func(canonical string) string) string {
	if t == nil {
		return "no target"
	}
	label := fmt.Sprintf("target.provisioner %q", t.Provisioner)
	if t.Provision != nil {
		label = "target.provision " + provision(provisionCanonical(t.Provision))
	}
	if t.StageEnvironment {
		label += ", target.stage_environment true"
	}
	return label
}

// provisionCanonical is a `provision` block's canonical string. Budgets
// compare as declared (absent renders 0), so an explicit default differs from
// an absent one. The CLI builds the identical string from the raw tree.
func provisionCanonical(p *StageProvision) string {
	timeout, ready := 0, 0
	if p.TimeoutSecs != nil {
		timeout = *p.TimeoutSecs
	}
	if p.ReadyTimeoutSecs != nil {
		ready = *p.ReadyTimeoutSecs
	}
	return fmt.Sprintf("argv=%q;teardown_argv=%q;timeout_secs=%d;ready_timeout_secs=%d", p.Argv, p.TeardownArgv, timeout, ready)
}

// provisionFingerprint renders a canonical string as `(sha256:<first 12
// hex>)` for a message label.
func provisionFingerprint(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return "(sha256:" + hex.EncodeToString(sum[:])[:12] + ")"
}

// validateAcceptanceTargetsAgree rejects a workflow whose acceptance stages
// declare different targets, an absent target included (H8 on #4659): the
// stage read and the prompt resolve EVERY acceptance stage's provisioner from
// the workflow's FIRST acceptance stage, so a differing declaration on a later
// one would be silently ignored. The path names the differing stage's
// `target` key, or the stage itself when it declares none.
func validateAcceptanceTargetsAgree(workflow string, stages []Stage, stagePath func(int, string) string) error {
	first := -1
	for i, st := range stages {
		if st.Type != StageTypeAcceptance {
			continue
		}
		if first < 0 {
			first = i
			continue
		}
		if targetDeclKey(st.Target) == targetDeclKey(stages[first].Target) {
			continue
		}
		ptr := stagePath(i, "/target")
		if st.Target == nil {
			ptr = stagePath(i, "")
		}
		return &ValidationError{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, workflow, st.ID, targetDeclLabel(st.Target), stages[first].ID, targetDeclLabel(stages[first].Target)),
		}
	}
	return nil
}

// The stage-reference-resolution rules (E52.13 / #2323) — duplicate stage id
// and inputs[].from_stage resolution — extracted to constants so the CLI's
// independent port in cli/internal/spec/graphshape.go can carry byte-identical
// copies. The two Go modules cannot share a package, so parity of BOTH the
// message text AND the reported JSON-pointer path is held mechanically by
// TestGraphShapeMessageParity, which reads this file, v2shape.go and
// graphshape.go over the repo root and requires each declaration verbatim.
// They must therefore stay single-line `const … = "…"` declarations.
//
// MsgFmtDuplicateStageID's arguments are the duplicated id, the workflow name
// and the index of the earlier occurrence. PathFmtStageID formats the reported
// path from the workflow name and the current stage index; PathFmtFromStage
// from the workflow name, the stage index and the inputs index. Each is a
// single-line `const … = "…"` declaration because the parity test matches it
// verbatim.

// MsgFmtFromStageUnknown rejects an inputs[].from_stage naming no declared stage.
const MsgFmtFromStageUnknown = "from_stage %q does not match any stage id in workflow %q"

// MsgFmtFromStageNotEarlier rejects an inputs[].from_stage naming self or a later stage.
const MsgFmtFromStageNotEarlier = "from_stage %q must be a stage earlier in the workflow (got index %d, this stage is index %d)"

// MsgFmtDuplicateStageID rejects a workflow declaring two stages with one id.
const MsgFmtDuplicateStageID = "duplicate stage id %q (also at /workflows/%s/stages/%d/id)"

// PathFmtFromStage is the reported path for a from_stage rejection (wf, stage, input index).
const PathFmtFromStage = "/workflows/%s/stages/%d/inputs/%d/from_stage"

// PathFmtStageID is the reported path for a duplicate-stage-id rejection (wf, stage index).
const PathFmtStageID = "/workflows/%s/stages/%d/id"

// The post-deploy acceptance binding rules (E35.1 / #1598, ADR-053). Exported
// so the tests assert the shipped text rather than a paraphrase. Unlike the
// stage-reference constants above these are BACKEND-ONLY: the CLI's
// graph-shape port does not carry the rules, so there is no CLI copy to hold
// in parity.

// MsgFmtDeploymentInputNotAcceptance rejects a deployment input on a non-acceptance stage (arg: the consuming stage's type).
const MsgFmtDeploymentInputNotAcceptance = "deployment input is valid only on an acceptance stage, not a %q stage (ADR-053)"

// MsgFmtDeploymentInputNotFromDeploy rejects a deployment input whose from_stage is not a deploy stage (args: the referent id and its type).
const MsgFmtDeploymentInputNotFromDeploy = "deployment input must come from a deploy stage; from_stage %q is a %q stage (ADR-053)"

// MsgDeploymentInputRequiresEgress rejects a deployment-consuming acceptance stage that declares no egress allowance.
const MsgDeploymentInputRequiresEgress = "an acceptance stage consuming a deployment artifact must declare egress.target_hosts naming the deployed environment host (ADR-053)"

// MsgFmtDeploymentInputProductionTarget rejects a deployment-consuming acceptance
// stage whose deploy stage may target production (args: the acceptance stage id,
// the deploy stage id, and the matching allowed_environments entry as written).
const MsgFmtDeploymentInputProductionTarget = "acceptance stage %q consumes the deployment of deploy stage %q, whose allowed_environments includes %q: post-deploy acceptance is staging-only and a production target is rejected (ADR-053 Decision 3). Remove production from that deploy stage's allowed_environments, or drop the deployment input. The environment declaration is the signal because a target host string is not classified."

// productionEnvironment is the allowed_environments entry the post-deploy
// acceptance staging-only rule refuses, compared case-insensitively.
const productionEnvironment = "production"

// validateDeploymentInput applies the post-deploy acceptance binding to ONE
// input entry carrying the deployment artifact (E35.1 / #1598, ADR-053). The
// caller has already resolved from_stage to an EARLIER stage, passed as
// producer. ORDER IS A CONTRACT, pinned by post_deploy_acceptance_test.go:
//
//  1. the consumer must be an acceptance stage — the artifact is only
//     meaningful to an acceptance agent probing the deployed environment;
//  2. the producer must be a deploy stage — only a deploy stage emits the
//     deployment artifact (the ADR-038 produces binding);
//  3. the producer's allowed_environments must not include `production`
//     (ADR-053 Decision 3, staging-only). The egress allow-list carries hosts,
//     and a host string cannot be classified as production or not, so the
//     deploy stage's environment declaration is the signal. Only the literal
//     environment name is recognised (case-insensitively); an alias such as
//     `prod` is not;
//  4. the consumer must declare an egress allowance. permissions.network has
//     already been folded into stage.Egress (normalizeStagePermissions), so
//     either spelling satisfies it. At major >= 2 egress is also bound to the
//     agent executor, so a post-deploy acceptance stage runs under an agent.
func validateDeploymentInput(wf string, stageIdx, inputIdx int, stage, producer *Stage) error {
	inputPath := fmt.Sprintf("/workflows/%s/stages/%d/inputs/%d", wf, stageIdx, inputIdx)
	if stage.Type != StageTypeAcceptance {
		return &ValidationError{
			Path:    inputPath + "/artifact",
			Message: fmt.Sprintf(MsgFmtDeploymentInputNotAcceptance, stage.Type),
		}
	}
	if producer.Type != StageTypeDeploy {
		return &ValidationError{
			Path:    fmt.Sprintf(PathFmtFromStage, wf, stageIdx, inputIdx),
			Message: fmt.Sprintf(MsgFmtDeploymentInputNotFromDeploy, producer.ID, producer.Type),
		}
	}
	for _, c := range producer.Constraints {
		for _, env := range c.AllowedEnvironments {
			if strings.EqualFold(strings.TrimSpace(env), productionEnvironment) {
				return &ValidationError{
					Path:    fmt.Sprintf(PathFmtFromStage, wf, stageIdx, inputIdx),
					Message: fmt.Sprintf(MsgFmtDeploymentInputProductionTarget, stage.ID, producer.ID, env),
				}
			}
		}
	}
	if stage.Egress == nil {
		return &ValidationError{
			Path:    fmt.Sprintf("/workflows/%s/stages/%d/egress", wf, stageIdx),
			Message: MsgDeploymentInputRequiresEgress,
		}
	}
	return nil
}

// MsgAppliesToChangeKindUnsupported is the rejection for a `change_kind`
// criterion inside a workflow's `applies_to` (E53.3 / #2226). It is
// exported so a test can assert the shipped text rather than a paraphrase,
// and it is duplicated BYTE-FOR-BYTE in cli/internal/spec/validate.go —
// the two Go modules cannot share a package, so parity is held by the
// paired message assertions in both spec_test.go files, exactly as the
// reviewers.authority message (E53.2 / #2225) and the v2removed set are.
//
// The rejection is narrow on purpose. `change_kind` stays in the shared
// $defs/predicate for #2227 and #2211; only THIS consumer refuses it,
// because no producer populates Change.ChangeKind today. A workflow
// declaring it would therefore match nothing and be selectable by no run
// — a state indistinguishable, from the operator's side, from the routing
// control being broken. Rejecting at declaration time turns that silent
// unusability into an authoring error naming the missing producer.
const MsgAppliesToChangeKindUnsupported = "applies_to does not accept the change_kind criterion: nothing produces a change kind today, so the criterion can never be satisfied and this workflow would be selectable by no run; route on paths, labels or trigger instead (the shared predicate keeps change_kind for its other consumers)"

// MsgFmtAppliesToPathsNoPlanStage is the rejection for a `paths` criterion
// inside the `applies_to` of a workflow that declares no plan stage
// (E53.15 / #2377). Argument: the workflow name.
//
// It is exported so a test can assert the shipped text rather than a
// paraphrase, and it is duplicated BYTE-FOR-BYTE in
// cli/internal/spec/validate.go — the two Go modules cannot share a package,
// so parity is held by TestAppliesToPathsNoPlanStageMessageParity, which
// reads both source files, exactly as MsgAppliesToChangeKindUnsupported's is.
// It must therefore stay a single-line `const … = "…"` declaration.
//
// The rule is UNCONDITIONAL. `applies_to.paths` is evaluated at the plan
// gate against the approved plan's `scope.files`; a workflow that ships no
// plan stage never produces that set, so the criterion is never evaluated —
// no rejection, no audit entry, no signal that the declaration did nothing.
// A declaration admitted because some OTHER control holds a similar envelope
// (a stage's post-hoc `constraints.allowed_paths`, say) is still never
// evaluated at routing time, so there is no carve-out for one: the routing
// criterion is refused at authoring time and the operator picks a control
// that actually holds.
const MsgFmtAppliesToPathsNoPlanStage = "workflow %q declares applies_to.paths but no plan stage: `paths` is evaluated at the plan gate against the approved plan's scope.files, so a workflow that produces no plan produces no path set to check it against and this criterion could never be evaluated — it is refused rather than silently accepted as a control that does something. Give this workflow a plan stage; or route on applies_to labels / trigger, which are evaluated at run admission on every workflow whatever its shape; or declare the stage's constraints.allowed_paths, a post-hoc envelope checked against the produced diff after the agent has run rather than at routing."

// appliesToPathsNoPlanStageMessage renders MsgFmtAppliesToPathsNoPlanStage —
// the shared shape helper (the escalationNoRaiseMessage precedent), so the
// check and its tests assert ONE rendering rather than two hand-built strings.
func appliesToPathsNoPlanStageMessage(workflow string) string {
	return fmt.Sprintf(MsgFmtAppliesToPathsNoPlanStage, workflow)
}

// hasPlanStage reports whether the RESOLVED workflow declares a plan stage.
// Resolved is the load-bearing word: parse.go folds workflow-v2 same-document
// reuse before Validate runs, so a plan stage inherited through `extends`
// counts — it is the resolved shape that decides whether a `scope.files`
// producer exists.
func hasPlanStage(wf *Workflow) bool {
	for _, st := range wf.Stages {
		if st.Type == StageTypePlan {
			return true
		}
	}
	return false
}

// validateAppliesTo checks a workflow's routing predicate at its own
// declaration site (E53.3 / #2226, extended E53.15 / #2377). A nil predicate
// — the workflow declared no `applies_to` — is valid and means "accepts any
// change", which is what leaves every pre-#2226 document unaffected. It takes
// the whole *Workflow rather than the predicate alone because rung 3 is a
// CROSS-MEMBER rule: a criterion's validity is conditioned on the workflow's
// stage list, which is exactly what the JSON Schema cannot express.
//
// ORDER IS A CONTRACT (pinned by TestValidate_AppliesTo_ChangeKindWinsOverGlob
// and TestValidate_AppliesTo_MalformedGlobWinsOverNoPlanStage), three rungs:
//
//  1. the change_kind rejection runs FIRST, so a predicate declaring both an
//     unsupported change_kind and some other malformed criterion reports the
//     change_kind diagnosis — that criterion is wrong regardless of what else
//     the predicate says, and its message names a fix the generic predicate
//     error cannot;
//  2. the SHARED Predicate.Validate, called at this workflow's pointer so the
//     empty-predicate, malformed-glob, empty-label and unknown-trigger-form
//     rules are the predicate's own rather than a re-implementation that could
//     drift from #2227's and #2211's reading of the same grammar. A malformed
//     glob is a grammar error the author must fix either way;
//  3. the STRUCTURAL-IMPOSSIBILITY rung last: `paths` on a workflow declaring
//     no plan stage. This is where validateEscalations puts its own structural
//     rung (require.approvals on a workflow with no approval gate runs after
//     Predicate.Validate), and the same reasoning applies — the diagnosis is
//     about the workflow's shape, not the criterion's spelling, so it is only
//     worth reporting once the criterion is well-formed.
//
// Rung 3 reads wf.Stages AFTER v2 reuse resolution (parse.go resolves reuse
// before calling Validate), so a plan stage inherited via `extends` satisfies
// it. Like its two siblings the rule is version-agnostic in code but
// unreachable below major 2: no v0/v1 schema declares `applies_to`.
func validateAppliesTo(name string, wf *Workflow) error {
	if wf == nil || wf.AppliesTo == nil {
		return nil
	}
	p := wf.AppliesTo
	ptr := fmt.Sprintf("/workflows/%s/applies_to", name)
	if len(p.ChangeKinds) > 0 {
		return &ValidationError{
			Path:    ptr + "/change_kind",
			Message: MsgAppliesToChangeKindUnsupported,
		}
	}
	if err := p.Validate(ptr); err != nil {
		return &ValidationError{Path: ptr, Message: err.Error()}
	}
	if len(p.Paths) > 0 && !hasPlanStage(wf) {
		return &ValidationError{
			Path:    ptr + "/paths",
			Message: appliesToPathsNoPlanStageMessage(name),
		}
	}
	return nil
}

// agentInstructionPathsKind is the constraint kind name the E80.12 / #3942
// rules report under.
const agentInstructionPathsKind = "agent_instruction_paths"

// validateAgentInstructionPaths enforces the two stage-binding rules the JSON
// Schema cannot express for a declared agent_instruction_paths opt-out
// (E80.12 / #3942). It returns a ValidationError whose Path is RELATIVE to the
// stage (the caller prefixes stagePath), so the reported location is
// `/constraints/agent_instruction_paths[/writable/<k>]` at v2.
//
//  1. The key is valid only on an implement stage. The built-in it relaxes
//     applies only there (Stage.AgentInstructionPathsRule), so an opt-out on
//     any other stage would relax nothing and read as a control that does
//     something.
//  2. Each writable entry must be an EXACT, canonical repo-relative path that
//     is itself an agent-instruction path: not absolute, no `..` component,
//     equal to its own path.Clean, and an agentpaths.IsInstructionPath match.
//     The schema's pattern already rejects glob metacharacters and a leading
//     `/`; it cannot express cleanliness, `..` or class membership. An entry
//     outside the class would exempt nothing and so is a misconfiguration,
//     and a non-canonical spelling (`./AGENTS.md`) would never equal a diff
//     path under the case-sensitive exact match the gate applies.
//
// Both rules are backend-only, like the other stage-binding rules (#2323):
// `fishhawk validate` enforces only the schema half.
func validateAgentInstructionPaths(stage Stage, major, idx int, aip *AgentInstructionPathsConstraint) *ValidationError {
	base := constraintPath(major, idx, agentInstructionPathsKind)
	if major < 2 {
		base += "/" + agentInstructionPathsKind
	}
	if stage.Type != StageTypeImplement {
		return &ValidationError{
			Path:    base,
			Message: fmt.Sprintf("agent_instruction_paths is valid only on an implement stage, not a %q stage (#3942): the built-in agent-instruction-path constraint applies only to implement stages, so an opt-out anywhere else relaxes nothing", stage.Type),
		}
	}
	for k, w := range aip.Writable {
		var reason string
		switch {
		case strings.HasPrefix(w, "/"):
			reason = "must be repo-relative, not absolute"
		case hasDotDotComponent(w):
			reason = "must stay inside the repository (no `..` component)"
		case path.Clean(w) != w:
			reason = fmt.Sprintf("must be written in canonical form %q", path.Clean(w))
		case !agentpaths.IsInstructionPath(w):
			reason = "is not an agent-instruction path (an AGENTS.md / AGENTS.override.md / CLAUDE.md / CLAUDE.local.md file, or a path under .agents / .claude / .codex), so exempting it relaxes nothing"
		default:
			continue
		}
		return &ValidationError{
			Path:    base + "/writable/" + strconv.Itoa(k),
			Message: fmt.Sprintf("agent_instruction_paths.writable entry %q %s (#3942): each entry is an exact, case-sensitive repo-relative path", w, reason),
		}
	}
	return nil
}

// hasDotDotComponent reports whether a forward-slash path has a `..`
// component anywhere.
func hasDotDotComponent(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// validRepoRelativePath rejects a path that does not name a location
// inside the repository checkout: an absolute path, a Windows-style
// drive/backslash path, or one that escapes upward via `..`. Used for
// diff_coverage.report_path (#1888), which the runner joins onto a
// throwaway checkout of the committed tree.
//
// The empty case is left to the schema's minLength, so this reports only
// on paths that are non-empty but out-of-tree.
func validRepoRelativePath(p string) error {
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, `\`) ||
		(len(p) > 1 && p[1] == ':') {
		return fmt.Errorf("report_path %q must be repo-relative, not absolute", p)
	}
	// path.Clean collapses "a/../.." to ".." and "./x" to "x", so a
	// cleaned result of ".." or a "../" prefix is exactly the escape set.
	clean := path.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("report_path %q must stay inside the repository (no `..` escape)", p)
	}
	return nil
}

// executorBranchName names the non-agent executor branch a stage selected, for
// the E53.5 egress/permissions executor-binding rejection message. The agent
// branch never reaches this (the caller guards on Executor.Agent == ""); an
// executor-less stage is a schema error, so "non-agent" is defensive only.
func executorBranchName(e Executor) string {
	switch {
	case e.Human:
		return "human"
	case e.Delegate != nil:
		return "delegate"
	default:
		return "non-agent"
	}
}

func validateApproverRefs(s *Spec, gatePath, key string, refs []string) error {
	for k, role := range refs {
		if _, ok := s.Roles[role]; !ok {
			return &ValidationError{
				Path: fmt.Sprintf("%s/%s/%d", gatePath, key, k),
				Message: fmt.Sprintf(
					"approver role %q is not defined in the top-level roles map",
					role,
				),
			}
		}
	}
	return nil
}

// webhookSecretEnvForbiddenPrefixes is Fishhawk's own configuration
// namespace. A webhook delegate's secret_env naming a variable under it would
// let a committed spec exfiltrate fishhawkd's own credentials (database URL,
// forge tokens) to an arbitrary URL, so validateWebhookSecretChannel refuses
// it at run admission.
var webhookSecretEnvForbiddenPrefixes = []string{"FISHHAWKD_", "FISHHAWK_"}

// validateWebhookSecretChannel applies the SEMANTIC rules of a webhook
// delegate's secret channel (E45.57 / #3497) that the JSON Schema cannot
// express (santhosh-tekuri/jsonschema compiles `pattern` with Go regexp, which
// has no negative lookahead, and the reserved-key set lives in Go):
//
//	(a) secret_env MUST NOT start with FISHHAWKD_ or FISHHAWK_ — the
//	    exfiltration guard over Fishhawk's own configuration namespace;
//	(b) secret_field MUST NOT be one of WebhookReservedBodyKeys — the
//	    correlation marker would be overwritten silently otherwise;
//	(c) belt-and-braces re-check of the schema's mutual exclusivity of
//	    secret_header and secret_field.
//
// These are SERVER-SIDE rules applied at run admission (POST /v0/runs) by the
// backend validator; `fishhawk validate` is schema-only and ACCEPTS such a
// spec. A nil or non-webhook delegate is a no-op. path renders the reported
// path from a suffix under /executor/delegate.
func validateWebhookSecretChannel(d *DelegateConfig, path func(suffix string) string) error {
	if d == nil || d.Target != DelegateTargetWebhook {
		return nil
	}
	for _, prefix := range webhookSecretEnvForbiddenPrefixes {
		if strings.HasPrefix(d.SecretEnv, prefix) {
			return &ValidationError{
				Path: path("/secret_env"),
				Message: fmt.Sprintf("webhook delegate secret_env %q is in Fishhawk's own configuration namespace (%s); name a variable outside it so a committed spec cannot exfiltrate fishhawkd's credentials",
					d.SecretEnv, strings.Join(webhookSecretEnvForbiddenPrefixes, " / ")),
			}
		}
	}
	if d.SecretField != "" && IsWebhookReservedBodyKey(d.SecretField) {
		return &ValidationError{
			Path: path("/secret_field"),
			Message: fmt.Sprintf("webhook delegate secret_field %q collides with a reserved trigger-body key (%s); the correlation marker would be overwritten silently — choose another key",
				d.SecretField, strings.Join(WebhookReservedBodyKeys, ", ")),
		}
	}
	if d.SecretHeader != "" && d.SecretField != "" {
		return &ValidationError{
			Path:    path(""),
			Message: "webhook delegate declares both secret_header and secret_field; the secret is placed in exactly one of them",
		}
	}
	return nil
}

// The concurrency.groups semantic refusals (ADR-094 / #4240). Byte-identical
// to cli/internal/spec/validate.go's constants of the same name: the two Go
// modules are deliberately separate, so TestConcurrencyGroupsMessageParity
// (cli/internal/spec/spec_test.go) reads both source files and requires each
// declaration verbatim. They must
// stay single-line `const … = "…"` declarations.
//
// MsgFmtConcurrencyGroupDuplicate's arguments are the scope, the group name
// and the index of the earlier entry; MsgFmtConcurrencyHostGroupLimit's is
// the group name; MsgConcurrencyHostVerifyReserved and
// MsgConcurrencyHostCapacityReserved take none.

// MsgFmtConcurrencyGroupDuplicate rejects a (scope, group) pair listed twice in one stage's set.
const MsgFmtConcurrencyGroupDuplicate = "concurrency.groups lists (scope %q, group %q) twice (also at entry %d); a stage holds each group once, so declare it once"

// MsgFmtConcurrencyHostGroupLimit rejects a limit on any scope-host groups entry.
const MsgFmtConcurrencyHostGroupLimit = "concurrency.groups entry (scope \"host\", group %q) declares a limit: a host-scoped group is shared by every repository on the host, so its limit belongs to the host operator, not to a repository's spec; the host's implement group takes the host default limit, the host capacity group is sized by FISHHAWK_HOST_CAPACITY, and preview-target and any other host-scoped group takes the host operator's governing limit (the host dispatcher's host_group_limits entry, else fishhawkd's --default-host-group-limit, else 1). Remove limit, or declare the group with scope repository"

// MsgConcurrencyHostVerifyReserved rejects a scope-host entry naming the host verify group.
const MsgConcurrencyHostVerifyReserved = "concurrency.groups entry (scope \"host\", group \"verify\") is reserved: local-verify:<host> is reserved for server-decided merge-candidate verify passes and specialist jobs, so a spec cannot declare it. Remove the entry, or declare a group with scope repository"

// MsgConcurrencyHostCapacityReserved rejects a scope-host entry naming the host capacity group.
const MsgConcurrencyHostCapacityReserved = "concurrency.groups entry (scope \"host\", group \"capacity\") is reserved: host:<host>:capacity is the host capacity group every host-dispatched stage already holds, sized by the host operator through FISHHAWK_HOST_CAPACITY (default 3), so a spec cannot declare it. Remove the entry, or declare a group with scope repository"

// concurrencyHostVerifyGroup is the host-scoped name concurrency.ScopedGroupKey
// maps onto local-verify:<host> (ADR-094 A1 decision 1).
const concurrencyHostVerifyGroup = "verify"

// concurrencyHostCapacityGroup is the host-scoped name of the host capacity
// group host:<host>:capacity (concurrency.CapacityGroupName; ADR-094 D4 / A2).
const concurrencyHostCapacityGroup = "capacity"

// concurrencyHostPreviewTargetGroup is the host-scoped name of the built-in
// preview-target group host:<host>:preview-target
// (concurrency.PreviewTargetGroupName; ADR-094 D5), which an acceptance stage
// opted into target.stage_environment may not declare (ADR-115 / #4019).
const concurrencyHostPreviewTargetGroup = "preview-target"

// isHostCapacityEntry reports whether a groups entry names the host capacity
// group under the CANONICAL compare (ADR-094 A2 item 7): scope and name are
// whitespace-trimmed and lowercased before the match. ParseBytes' schema
// pattern already refuses a case or whitespace variant of the name, so the
// fold is the backstop for a Spec built in Go and passed to Validate, which
// skips the schema pass.
func isHostCapacityEntry(g StageConcurrencyGroup) bool {
	return strings.ToLower(strings.TrimSpace(g.Scope)) == ConcurrencyScopeHost &&
		strings.ToLower(strings.TrimSpace(g.Group)) == concurrencyHostCapacityGroup
}

// validateStageConcurrencyGroups enforces the four concurrency.groups rules
// the schema cannot express, entry by entry in declaration order: (1) a
// scope-host entry does not name verify (ADR-094 A1 decision 6:
// concurrency.ScopedGroupKey maps it onto local-verify:<host>, reserved for
// server-decided merge-candidate verify passes and specialist jobs), refused
// at the entry's pointer; (2) a scope-host entry does not name capacity
// (ADR-094 A2: host:<host>:capacity is held by every host-dispatched stage
// already and is sized by the host operator, not a spec), refused at the
// entry's pointer under the canonical case- and whitespace-folded compare;
// (3) a scope-host entry carries no limit (H1 / R6: host-scoped groups are
// shared by every repository on the host; host implement maps onto
// local-implement:<host>, whose limit is the host default); (4) no (scope,
// group) pair appears twice. This package does not import concurrency, so
// the predicates are checked on the declared scope and name directly. Nil or
// shorthand-only blocks pass.
func validateStageConcurrencyGroups(groupsPath string, c *StageConcurrency) error {
	if c == nil {
		return nil
	}
	seen := make(map[[2]string]int, len(c.Groups))
	for j, g := range c.Groups {
		if g.Scope == ConcurrencyScopeHost && g.Group == concurrencyHostVerifyGroup {
			return &ValidationError{
				Path:    fmt.Sprintf("%s/%d", groupsPath, j),
				Message: MsgConcurrencyHostVerifyReserved,
			}
		}
		if isHostCapacityEntry(g) {
			return &ValidationError{
				Path:    fmt.Sprintf("%s/%d", groupsPath, j),
				Message: MsgConcurrencyHostCapacityReserved,
			}
		}
		if g.Scope == ConcurrencyScopeHost && g.Limit != 0 {
			return &ValidationError{
				Path:    fmt.Sprintf("%s/%d/limit", groupsPath, j),
				Message: fmt.Sprintf(MsgFmtConcurrencyHostGroupLimit, g.Group),
			}
		}
		k := [2]string{g.Scope, g.Group}
		if prev, dup := seen[k]; dup {
			return &ValidationError{
				Path:    fmt.Sprintf("%s/%d", groupsPath, j),
				Message: fmt.Sprintf(MsgFmtConcurrencyGroupDuplicate, g.Scope, g.Group, prev),
			}
		}
		seen[k] = j
	}
	return nil
}
