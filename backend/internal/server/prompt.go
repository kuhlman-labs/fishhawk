package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/fixupobligation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

// promptResponse is the 200 body for GET /v0/stages/{stage_id}/prompt.
// Wrapped in a JSON object so future fields (template version,
// hash, redaction notes) can be added without breaking the runner.
type promptResponse struct {
	StageID             string `json:"stage_id"`
	StageType           string `json:"stage_type"`
	Prompt              string `json:"prompt"`
	PromptHash          string `json:"prompt_hash"`
	AgentTimeoutSeconds int    `json:"agent_timeout_seconds"`
	// DecomposedFromRunID is the parent run's ID when this run is a
	// decomposed child. Absent for standalone runs. Runners use this to
	// route decomposed children onto a shared parent branch.
	DecomposedFromRunID string `json:"decomposed_from_run_id,omitempty"`
	// SliceIndex is the decomposed child's 0-based sub_plan position
	// (E24.1 / #1141 / ADR-041), consumed by the runner to route the
	// child onto its own sole-writer slice branch
	// fishhawk/run-<parent>/slice-<n>. omitempty drops a 0 value: only
	// decomposed children carry it, and the runner reads it only when
	// decomposed_from_run_id is set, defaulting to 0 — the correct
	// value for slice 0.
	SliceIndex           int    `json:"slice_index,omitempty"`
	VerifyCommand        string `json:"verify_command,omitempty"`
	VerifyTimeoutSeconds int    `json:"verify_timeout_seconds,omitempty"`
	// VerifyMaxIterations is the verify-fix loop budget from
	// executor.verify.max_iterations. 0 (or absent) preserves the
	// single-shot demote-on-failure gate; >0 enables the bounded fix
	// loop. Wired through but not yet consumed by the runner.
	VerifyMaxIterations int `json:"verify_max_iterations,omitempty"`
	// VerifyScopedPrepass is the stage's executor.verify.scoped_prepass
	// (E118.30 / #6000, ADR-161 D6): auto | always | never, served verbatim
	// by resolveVerifyScopedPrepass and omitted when the spec is silent.
	// Advisory: no runner capability is read for it.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// the runner's upload.FetchedPrompt.VerifyScopedPrepass
	// (runner/internal/upload/upload.go), pinned by the wirecontract
	// prompt_response pair and the shared golden
	// testdata/wire/verify_scoped_prepass_prompt.json.
	VerifyScopedPrepass string `json:"verify_scoped_prepass,omitempty"`
	// DiffCoverage is the stage's spec-declared `diff_coverage` constraint
	// (workflow-v1.6, ADR-059 / #1888), echoed so the runner knows what
	// coverage command to run, where it writes its report, and what
	// threshold the BACKEND will hold the measurement to. Nil (the
	// byte-identical default) when the stage does not declare it — a
	// non-declaring workflow's response is unchanged and the runner runs
	// no extra command.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the runner's upload.FetchedPrompt.DiffCoverage / DiffCoverageConfig
	// (runner/internal/upload/upload.go), the same independent-struct-by-tag
	// convention as ScopeExemptions / BindingAssertions / AgentVersionRange.
	// A tag drift here silently DISABLES the measurement: the runner sees no
	// config, runs nothing, emits no evidence — and the gate reports nothing
	// wrong because it never ran.
	DiffCoverage *diffCoverageConfig `json:"diff_coverage,omitempty"`
	// GateContainer is the stage's effective workflow-v2 `gate_container`
	// declaration (E51.3 / #2136): the stage's own block (source "stage"),
	// else the workflow's (source "workflow"), resolved by stage IDENTITY
	// (resolveGateContainerConfig). Nil — the key omitted, byte-identical to
	// before — when neither declares one or the spec cannot be read; the
	// runner then applies FISHHAWK_GATE_IMAGE and its fallback as today.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the runner's upload.FetchedPrompt.GateContainer / GateContainerConfig
	// (runner/internal/upload/upload.go) — the gate_container_config
	// ModeExact pair in backend/internal/wirecontract, plus the shared golden
	// testdata/wire/gate_container_prompt.json. A tag drift silently drops
	// the declaration: the runner decodes nil and runs the operator's image.
	GateContainer *gateContainerConfig `json:"gate_container,omitempty"`
	// SliceGate is the decomposition-child slice-gate config (#5498): the
	// declared verdict-transfer surface reduced to the paths that force the
	// full gate and the declared-inert paths, or the reason it is unavailable
	// (resolveSliceGateConfig, slice_gate.go). Nil — the key omitted,
	// byte-identical to before — for every stage that is not a NON-fix-up
	// implement stage of a decomposition child, and for a merge-candidate
	// verify pass; the runner then keeps today's full gate
	// (slice_gate_not_offered).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the runner's upload.FetchedPrompt.SliceGate / SliceGateConfig
	// (runner/internal/upload/upload.go) — the slice_gate_config ModeExact
	// pair in backend/internal/wirecontract, plus the shared golden
	// testdata/wire/slice_gate_prompt.json. A tag drift fails safe: the
	// runner decodes nil and runs the full gate.
	SliceGate *sliceGateConfig `json:"slice_gate,omitempty"`
	// MinRunnerVersion is the minimum runner version the backend requires.
	// Runners that are older than this should exit with a version-skew error
	// rather than proceeding to invoke the agent.
	MinRunnerVersion string `json:"min_runner_version,omitempty"`
	// AgentVersionRange is the stage executor's spec-declared agent CLI
	// compatibility range (executor.agent_version, E32.13 / #1743): a semver
	// comparator range (e.g. ">=2.1 <2.2") the workflow was validated
	// against. Non-empty only when the stage's executor declares it. The
	// runner compares its resolved (#1769-probed) coding-agent CLI version
	// against this range BEFORE spawning the agent and fails the stage loudly
	// pre-spawn (category C) on an out-of-range version, degrading-and-
	// proceeding on an unprobeable one. Empty/omitted (the common case) means
	// no constraint — byte-identical to today.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`agent_version_range`) MUST
	// stay byte-identical to the runner's upload.FetchedPrompt.AgentVersionRange
	// decoder (runner/internal/upload/upload.go) — the same independent-struct-
	// by-tag convention as ImplementModel/MinRunnerVersion. A tag drift here
	// silently disables the runner's pre-spawn compatibility check.
	AgentVersionRange string `json:"agent_version_range,omitempty"`
	// AgentSelfRetry is true when the workflow spec opts the stage into
	// ADR-023 runner-side self-retry on category-A/C failures.
	AgentSelfRetry bool `json:"agent_self_retry,omitempty"`
	// MaxRetriesSnapshot is the run's max_retries_snapshot at prompt-fetch
	// time. Together with RetryAttempt it lets the runner compute the
	// remaining self-retry budget without a separate API call.
	MaxRetriesSnapshot int `json:"max_retries_snapshot,omitempty"`
	// RetryAttempt is the run's current retry_attempt counter. 0 for
	// original runs; incremented by the backend on each auto-retry.
	RetryAttempt int `json:"retry_attempt,omitempty"`
	// StageAttempt is this stage's per-attempt identity token
	// (run.StageAttemptToken of dispatched_at, #3598). The prompt is fetched
	// once per dispatch, AFTER the transition into dispatched, so the runner
	// receives exactly its own attempt's token and echoes it back as the
	// reap-failure self-report's expected_attempt pin — the backend refuses a
	// report whose attempt was superseded by a re-dispatch. omitempty: a nil
	// dispatched_at (legacy pre-migration-0072 row) renders the empty token and
	// the key is omitted, byte-identical to before; the runner then has no
	// anchor and skips its self-report.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`stage_attempt`) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt.StageAttempt decoder
	// (runner/internal/upload/upload.go) — covered by the existing
	// prompt_response ModeSubset pair in backend/internal/wirecontract.
	StageAttempt string `json:"stage_attempt,omitempty"`
	// StageExecution is the number of the attempt this prompt belongs to
	// (run.Stage.Attempt). The runner sends it back with its plan upload, which is
	// refused once the stage is in another attempt. The json tag is a
	// cross-module contract like stage_attempt's.
	StageExecution int `json:"stage_execution"`
	// ScopeFiles is the approved plan's scope.files list, echoed on
	// implement stages so the runner can bound the commit to exactly
	// those declared paths instead of `git add -A` (#581). Empty/omitted
	// when no approved plan is available (plan_missing_for_implement) —
	// the runner falls back to staging every change.
	ScopeFiles []scopeFile `json:"scope_files,omitempty"`
	// BindingAssertions is the operator-declared binding-assertion list
	// (#1171) echoed on implement stages so the runner can decode and
	// evaluate each deterministic substring check against the committed
	// scope-only tree post-implement (slice 2). Empty/omitted when no
	// assertions were declared at approval time — byte-identical to today.
	// Resolved across the decomposition fan-out boundary so children inherit
	// the parent's declared assertions. The wire tags (type/path/literal)
	// match the runner's upload.BindingAssertion decoder.
	BindingAssertions []bindingAssertion `json:"binding_assertions,omitempty"`
	// Counterfactuals is the approved plan's runner-executed counterfactual
	// list (E85.3 / #4143), flattened one counterfactualSpec per plan entry in
	// plan order. Served ONLY on an implement stage whose run has an approved
	// plan declaring entries, is NOT a decomposition child (v0 executes the
	// parent plan's entries on non-child implement stages only), and is not an
	// ADR-090 merge-candidate verify-only pass (counterfactualSpecsForPrompt).
	// Absent (the byte-identical default) everywhere else. The runner executes
	// each entry after the committed-tree verify gate passes and records one
	// counterfactual_observed event per entry.
	//
	// CROSS-MODULE WIRE CONTRACT: the element tags MUST stay byte-identical to
	// the runner's upload.CounterfactualSpec (runner/internal/upload/upload.go)
	// — the counterfactual_spec ModeExact pair in backend/internal/wirecontract,
	// plus the shared golden testdata/wire/counterfactual_spec.json. A tag drift
	// silently drops the specs and the runner records no observation.
	Counterfactuals []counterfactualSpec `json:"counterfactuals,omitempty"`
	// CommitAuthorName / CommitAuthorEmail are the GitHub App bot account's
	// git commit identity, resolved from the App (slug + bot user-id) and
	// echoed so the runner attributes App-backed commits to the App's bot
	// account instead of its hardcoded fallback (#722). Empty/omitted when
	// the identity can't be resolved (no App JWT, dev/CLI) — the runner then
	// keeps gitops.DefaultAuthorName/DefaultAuthorEmail.
	CommitAuthorName  string `json:"commit_author_name,omitempty"`
	CommitAuthorEmail string `json:"commit_author_email,omitempty"`
	// Fixup is true when this implement stage is an operator-triggered
	// implement-review fix-up pass (#762/#784): an unconsumed
	// stage_fixup_triggered audit entry routed review concerns back to this
	// stage. The runner takes its RebaseFromRemote same-branch path (fetch +
	// checkout + pull --rebase on FixupBranch) and updates the open PR rather
	// than opening a new one. Both false/empty on a normal implement dispatch,
	// so the runner's branch routing falls through to the per-stage branch.
	// Keys (`fixup`/`fixup_branch`) are byte-identical to what the runner's
	// fetchPromptToFile reads (runner/internal/upload/upload.go).
	Fixup bool `json:"fixup,omitempty"`
	// FixupBranch is the existing PR branch a fix-up pass commits onto.
	// Non-empty only when Fixup is true. Derived to EXACTLY match the runner's
	// branch formula: non-decomposed
	// `fishhawk/run-<shortID(runID)>/stage-<shortID(stageID)>`, decomposed
	// `fishhawk/run-<shortID(decomposedFromRunID)>`. A divergence would
	// re-create the `checkout -b <existing branch>` already-exists failure.
	FixupBranch string `json:"fixup_branch,omitempty"`
	// FixupExpectedHeadSHA is the run's recorded head — the newest head_sha
	// across the run's reported-head ledger (pull_request_opened /
	// child_pushed / fixup_pushed audit entries, the same source the ADR-035
	// branch-lineage verifier treats as the run's legitimate tips), advanced
	// through the clean branch_rebased base merges recorded after it (E89.6 /
	// #4574, resolveFixupExpectedHeadSHA). Set only
	// when Fixup is true so the runner can verify the fetched PR-branch tip
	// IS the stage's recorded head before invoking the agent (#967). Empty
	// when resolution fails (WARN-and-proceed) — the runner then skips the
	// SHA comparison rather than blocking the pass.
	FixupExpectedHeadSHA string `json:"fixup_expected_head_sha,omitempty"`
	// FixupPolicyIncrement is true ONLY on a decomposed PARENT's fix-up serve
	// (#4391) — the parent analogue of #765's per-child increment base. A
	// parent fix-up commits onto the consolidated head, which already carries
	// every child's fan-in commit, so a policy diff measured against the base
	// branch counts the WHOLE fan-out and fails max_files_changed on an
	// over-cap decomposed change no matter how small the fix-up is. With the
	// flag set the runner measures both git_diff emitters against the
	// consolidated tip it fetched for the pass, so the in-band
	// enforceConstraints and the backend's reEvaluatePolicy (which reads the
	// bundle's last git_diff) see only the fix-up's own increment. Derived
	// from the SAME predicate as fixupBranchForRun's consolidated branch
	// (isDecomposedParentRun), so the two can never disagree. Omitted on an
	// ordinary run's fix-up, a decomposed CHILD's fix-up, a non-fix-up
	// implement dispatch and a verify-only merge-candidate pass; a probe error
	// also omits it, keeping today's cumulative diff.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (fixup_policy_increment) MUST
	// stay byte-identical to the runner's upload.FetchedPrompt
	// (runner/internal/upload/upload.go). A tag drift silently restores the
	// cumulative diff and the parent fix-up fails category B again.
	FixupPolicyIncrement bool `json:"fixup_policy_increment,omitempty"`
	// PlanRevision is true ONLY on a PLAN stage dispatch of a run that holds a
	// durable plan_revised constraint (#4867) — the same loadRevisionConstraint
	// source the prompt's "Revision constraint" section renders from, so the
	// section and this signal can never disagree. The runner uses it to
	// fast-forward the reused lineage worktree to the current declared base
	// before it captures the plan seed, so a revised planner reads the base as
	// it stands now instead of the admission commit. The signal is durable:
	// once a revise recorded a constraint, every later plan dispatch of the run
	// (a clarification resume, a retry, a plan_scope_retry re-dispatch) carries
	// it too. Omitted on a first-pass plan and on every non-plan stage
	// (trigger.RevisionConstraint is loaded only inside the plan branch).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (plan_revision) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt
	// (runner/internal/upload/upload.go). A tag drift silently restores the
	// stale-tree revise and the revised planner reads the admission commit.
	PlanRevision bool `json:"plan_revision,omitempty"`
	// FixupApplyPatches is the near-deterministic apply-list (#1165): one
	// reviewer-emitted unified diff per routed concern, in routing order.
	// Populated ONLY when Fixup is true AND every routed concern carries a
	// non-empty suggested_patch (the all-or-nothing eligibility gate). The
	// runner then attempts `git apply --3way` of each patch against the
	// already-checked-out PR branch and, on a clean apply that passes the
	// committed-tree verify gate, commits/pushes via the existing fixup_pushed
	// path WITHOUT spawning the agent. ANY apply failure, verify-gate failure,
	// or an absent field (a routed concern lacked a patch) sends the runner
	// down the unchanged agent fix-up path. Omitted on a normal implement
	// dispatch and on a non-eligible fix-up — byte-identical to today.
	FixupApplyPatches []fixupApplyPatch `json:"fixup_apply_patches,omitempty"`

	// Conflict-resolution pass (E64.62 / #3202): the operator invoked
	// fishhawk_rebase_run_branch, the base merge conflicted, and the backend
	// re-opened this implement stage to have the agent resolve the conflict ON
	// the run branch instead of failing closed. The runner merges the base
	// LOCALLY, gates the agent's edits to the conflicted hunks, and pushes the
	// single merge commit itself — it takes NONE of the ordinary implement /
	// fix-up branch, worktree or verify wiring.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (conflict_resolution /
	// conflict_resolution_branch / conflict_resolution_base_ref /
	// conflict_resolution_expected_head_sha) MUST stay byte-identical to the
	// runner's upload.FetchedPrompt (runner/internal/upload/upload.go). A tag
	// drift silently DISABLES the pass — the runner decodes false and takes the
	// ordinary implement path, and nothing reports that the pass never ran.
	//
	// All four are served TOGETHER or not at all: a half-populated instruction
	// is refused at the resolver, because a runner handed an empty base ref
	// would merge nothing and refuse naming the wrong cause.
	ConflictResolution bool `json:"conflict_resolution,omitempty"`
	// ConflictResolutionBranch is the run branch the pass runs ON.
	ConflictResolutionBranch string `json:"conflict_resolution_branch,omitempty"`
	// ConflictResolutionBaseRef is the base branch whose advance conflicts.
	ConflictResolutionBaseRef string `json:"conflict_resolution_base_ref,omitempty"`
	// ConflictResolutionExpectedHeadSHA is the run-branch tip the trigger was
	// anchored to; the runner refuses BEFORE mutating anything on a mismatch.
	ConflictResolutionExpectedHeadSHA string `json:"conflict_resolution_expected_head_sha,omitempty"`
	// ConflictResolutionSummary is the #4795 capability advert: served true
	// ONLY alongside ConflictResolution, it tells the runner this backend
	// accepts the resolved_paths / resolution_* report fields, so the runner
	// runs its remerge-diff summary step and ships them. Absent on every other
	// prompt, so a runner talking to a pre-#4795 backend sends nothing new.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// the runner's upload.FetchedPrompt.ConflictResolutionSummary (the
	// prompt_response pair in backend/internal/wirecontract).
	ConflictResolutionSummary bool `json:"conflict_resolution_summary,omitempty"`

	// Merge-candidate verify pass (ADR-090 D3 / #4018): a Fishhawk write
	// (a base advance, a conflict-resolution push or a fan-in integration)
	// produced a head no runner gated, and the backend re-opened this
	// implement stage for a VERIFY-ONLY pass. The runner fetches the run-branch
	// tip, refuses unless it equals the expected head, runs ONLY the declared
	// verify command in full form in the isolated committed-tree gate, and ships
	// one merge_candidate_verified report — no agent, no commit, no push.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (merge_candidate_verify /
	// merge_candidate_verify_branch / merge_candidate_verify_expected_head_sha /
	// merge_candidate_verify_cause) MUST stay byte-identical to the runner's
	// upload.FetchedPrompt (runner/internal/upload/upload.go). A tag drift
	// silently DISABLES the pass: the runner decodes false and takes the
	// ordinary implement path.
	//
	// All four are served TOGETHER or not at all: the resolver refuses a
	// half-populated trigger. A live pass suppresses the fix-up and
	// conflict-resolution instructions on the same response, so the runner is
	// never handed two passes at once.
	MergeCandidateVerify bool `json:"merge_candidate_verify,omitempty"`
	// MergeCandidateVerifyBranch is the run branch whose tip is verified.
	MergeCandidateVerifyBranch string `json:"merge_candidate_verify_branch,omitempty"`
	// MergeCandidateVerifyExpectedHeadSHA is the head the result binds to; the
	// runner reports not_executed (head_moved) without running verify on a
	// mismatch.
	MergeCandidateVerifyExpectedHeadSHA string `json:"merge_candidate_verify_expected_head_sha,omitempty"`
	// MergeCandidateVerifyCause names the write that produced the head:
	// base_advance, conflict_resolution, fan_in or train_candidate.
	MergeCandidateVerifyCause string `json:"merge_candidate_verify_cause,omitempty"`
	// MergeCandidateVerifyCandidateID and MergeCandidateVerifyDiffBaseSHA are
	// the train anchors (ADR-150 D3, #5647): the merge-train candidate identity
	// and the diff base C(k-1) the gate measures against. Set ONLY from a
	// train_candidate trigger, which populated() serves only with both; a
	// depth-1 trigger leaves them empty, so they are omitted and the served
	// bytes are unchanged. A train pass is served only to a runner advertising
	// capabilityMergeCandidateTrainVerify (409 capability_absent otherwise).
	// The same CROSS-MODULE WIRE CONTRACT applies (upload.FetchedPrompt).
	MergeCandidateVerifyCandidateID string `json:"merge_candidate_verify_candidate_id,omitempty"`
	MergeCandidateVerifyDiffBaseSHA string `json:"merge_candidate_verify_diff_base_sha,omitempty"`
	// ScopeExemptions is the operator's exempt_scope_files list (#1229) echoed
	// on a recovery run's implement stage so the runner's #1151 MissingScopeFiles
	// shortfall gate subtracts each operator-justified-unchanged declared path —
	// the inverse of add_scope_files (it subtracts from the gate, it does not
	// widen scope). Resolved from the run's OWN plan_reused_from audit entry, so
	// it is empty/omitted on every non-recovery run — byte-identical to today.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (scope_exemptions/path/reason)
	// MUST stay byte-identical to the runner's upload.FetchedPrompt.ScopeExemptions
	// decoder (runner/internal/upload/upload.go), the counterpart of this field —
	// the same independent-struct-by-tag convention as BindingAssertions (#1171)
	// and add_scope_files (#824). A tag drift here breaks the runner gate silently.
	ScopeExemptions []scopeExemption `json:"scope_exemptions,omitempty"`
	// ImplementModel is the backend-resolved implement model id (#1013),
	// carried on an implement-stage prompt so the runner pins the agent spawn
	// to it (`--model <ImplementModel>`). Resolved through the
	// implement-model ladder (resolveImplementModelForRun): operator gate
	// decision > plan model_recommendation.implement_model > spec
	// executor.model > deployment default. EMPTY/omitted (the common case)
	// means no rung supplied a model, and the runner spawns the agent on the
	// adapter's built-in default exactly as today, byte-for-byte.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`implement_model`) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt.ImplementModel
	// decoder (runner/internal/upload/upload.go) — the same independent-struct-
	// by-tag convention as ScopeExemptions/BindingAssertions. A tag drift here
	// silently drops the model and the runner falls back to today's spawn.
	ImplementModel string `json:"implement_model,omitempty"`
	// PlanModel is the backend-resolved plan model id (#1416), carried on a
	// plan-stage prompt so the runner pins the plan agent spawn to it
	// (`--model <PlanModel>`), reusing the same FetchedPrompt -> inv.Model seam
	// as ImplementModel. Resolved through the plan-model ladder
	// (resolvePlanModelForRun): spec executor.model (plan stage) > deployment
	// default, with the operator gate rung added by a sibling slice. EMPTY/
	// omitted (the common case) means no rung supplied a model, and the runner
	// spawns the plan agent on the adapter's built-in default exactly as today,
	// byte-for-byte.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`plan_model`) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt.PlanModel decoder
	// (runner/internal/upload/upload.go) — the same independent-struct-by-tag
	// convention as ImplementModel. A tag drift here silently drops the model and
	// the runner falls back to today's spawn.
	PlanModel string `json:"plan_model,omitempty"`
	// ReasoningEffort is the dispatched stage executor's resolved reasoning
	// effort (#3896), carried on EVERY agent-stage prompt (plan, implement
	// incl. fix-up, acceptance) whose spec declares executor.reasoning_effort.
	// The runner pins it onto the agent spawn (claudecode `--effort <e>`,
	// codex `-c model_reasoning_effort=<e>`). Resolved through
	// resolveStageReasoningEffort (spec rung only today). EMPTY/omitted means
	// no effort was declared and the spawn is byte-identical to today.
	// ReasoningEffortSource names the winning rung (`spec`) and is set exactly
	// when ReasoningEffort is.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (`reasoning_effort`,
	// `reasoning_effort_source`) MUST stay byte-identical to the runner's
	// upload.FetchedPrompt.ReasoningEffort / ReasoningEffortSource decoders
	// (runner/internal/upload/upload.go) — the same independent-struct-by-tag
	// convention as ImplementModel/PlanModel, and the shared golden
	// testdata/wire/reasoning_effort_prompt.json pins both sides. A tag drift
	// here silently drops the effort and the runner spawns at today's default.
	ReasoningEffort       string `json:"reasoning_effort,omitempty"`
	ReasoningEffortSource string `json:"reasoning_effort_source,omitempty"`
	// EgressTargetHosts is the acceptance stage's FULL spec-declared egress
	// target-host list (the E31.4/#1532 grammar), served ONLY on acceptance
	// stages (E31.7 / #1535). The runner feeds it into the ADR-050 egress
	// proxy's allow-list before spawning the acceptance agent. Distinct from
	// the prompt TEXT's target-instance line, which renders only the first
	// host. Absent on every other stage type, and on an acceptance stage whose
	// spec declares no egress block — the proxy then admits only model + backend
	// hosts (fail-closed).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`egress_target_hosts`) MUST
	// stay byte-identical to the runner's upload.FetchedPrompt.EgressTargetHosts
	// decoder (runner/internal/upload/upload.go) — the same independent-struct-
	// by-tag convention as ImplementModel/ScopeExemptions. A tag drift here
	// silently empties the proxy allow-list and the agent cannot reach the
	// target instance.
	EgressTargetHosts []string `json:"egress_target_hosts,omitempty"`
	// AcceptanceProvisioner is the acceptance stage's declared
	// target.provisioner (ADR-086 decision 4 / #3796), served ONLY on
	// acceptance stages: the NAME of the operator-registered provisioner the
	// runner resolves from its own FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*
	// registry, or `none` for an externally managed target. Never command
	// text. Absent on every other stage type and on an acceptance stage whose
	// spec declares no target — the runner then keeps its legacy
	// FISHHAWK_ACCEPTANCE_PREVIEW_CMD behaviour. Resolved by
	// acceptanceProvisionerFromSpec (reads.go), shared with the stage read.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`acceptance_provisioner`)
	// MUST stay byte-identical to the runner's
	// upload.FetchedPrompt.AcceptanceProvisioner decoder
	// (runner/internal/upload/upload.go) — the same independent-struct-by-tag
	// convention as EgressTargetHosts above. A tag drift here silently drops
	// the declaration and the runner falls back to the legacy variable.
	AcceptanceProvisioner string `json:"acceptance_provisioner,omitempty"`
	// AcceptanceStageEnvironment is ADR-115's per-stage environment opt-in
	// (#4019): true when the run's acceptance stage declares
	// target.stage_environment: true, served ONLY on acceptance stages and
	// absent (omitempty) on every other stage and on a stage that has not
	// opted in. The runner then allocates its own port block and rebinds the
	// declared target to it. Resolved by acceptanceStageEnvironmentFromSpec
	// (reads.go). The signed /prompt serves it only to a runner advertising
	// capabilityStageEnvironment; any other runner is refused 409
	// stage_environment_capability_missing before a prompt is built.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag
	// (`acceptance_stage_environment`) MUST stay byte-identical to the runner's
	// upload.FetchedPrompt.AcceptanceStageEnvironment decoder
	// (runner/internal/upload/upload.go) — the same independent-struct-by-tag
	// convention as AcceptanceProvisioner above. A tag drift silently drops
	// the opt-in and the runner provisions at the declared fixed port.
	AcceptanceStageEnvironment bool `json:"acceptance_stage_environment,omitempty"`
	// AcceptanceProvision is ADR-160's spec-declared acceptance provisioner
	// (D3 / D7, #5989): the acceptance stage's target.provision argv, teardown
	// argv and budgets plus the run record's repository. Served ONLY on an
	// acceptance stage whose spec declares target.provision AND whose
	// repository is entitled (Config.AcceptanceSpecProvisionerRepos); the
	// signed /prompt serves it only to a runner advertising
	// capabilitySpecProvisioner and otherwise refuses 409 before a prompt is
	// built (refuseAcceptanceProvision), so a target.provision stage is never
	// served as undeclared. Absent on every other stage. Resolved by
	// acceptanceProvisionForResponse (acceptance_provision.go).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`acceptance_provision`) and
	// the acceptanceProvision leaf tags MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.AcceptanceProvision decoder and its
	// upload.AcceptanceProvision type (runner/internal/upload/upload.go);
	// wirecontract pair acceptance_provision and the golden
	// testdata/wire/acceptance_provision_prompt.json pin both sides.
	AcceptanceProvision *acceptanceProvision `json:"acceptance_provision,omitempty"`
	// AcceptanceCriteriaIDs is the approved plan's
	// verification.acceptance_criteria id list (the E31.1 join keys) plus every
	// operator-added id (#3181, the effective seam's AllIDs superset), served
	// ONLY on acceptance stages (E31.7 / #1535). The runner validates the
	// acceptance verdict's criteria[].id join keys against this set before
	// shipping, failing closed on an unknown id. Absent on every other stage
	// type, and when the approved plan carries no criteria.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`acceptance_criteria_ids`)
	// MUST stay byte-identical to the runner's
	// upload.FetchedPrompt.AcceptanceCriteriaIDs decoder
	// (runner/internal/upload/upload.go). A tag drift here silently disables
	// the runner's verdict join-key validation.
	AcceptanceCriteriaIDs []string `json:"acceptance_criteria_ids,omitempty"`
	// AcceptanceExpectedHeadSHA is the run's merge-candidate identity — the
	// newest head_sha across the run's reported-head ledger entries
	// (pull_request_opened / child_pushed / fixup_pushed /
	// acceptance_scenarios_pushed, the same ADR-035 lineage source
	// FixupExpectedHeadSHA resolves from), falling back to
	// the newest integration_commit_recorded merge_sha on the run's own
	// chain for a decomposed parent whose reported-head ledger is empty
	// (#3091) — served ONLY on acceptance stages (E31.18 / #1569). The
	// runner's pre-spawn target-identity gate compares the declared
	// target's /healthz git_sha against it before spawning the acceptance
	// agent, so acceptance validates the merge candidate rather than
	// whatever build answers at the declared host. Empty/omitted when
	// resolution fails (empty ledger + no fan-in record, or a read error,
	// WARN-and-omit) — the runner then FAILS the stage pre-spawn,
	// category C, reason acceptance_expected_head_unresolved, rather than
	// warning and proceeding (#3091): with no expectation there is nothing
	// to verify the target against, so a recorded verdict would bind to no
	// tree.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag
	// (`acceptance_expected_head_sha`) MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.AcceptanceExpectedHeadSHA decoder
	// (runner/internal/upload/upload.go) — the same independent-struct-by-tag
	// convention as EgressTargetHosts above. A tag drift here silently drops
	// the expectation — which since #3091 HARD-FAILS every declared-target
	// acceptance dispatch category-C rather than degrading the gate to an
	// unverifiable warn, so the drift is loud but total.
	AcceptanceExpectedHeadSHA string `json:"acceptance_expected_head_sha,omitempty"`
	// ForgeWrites is the backend's forge-write policy for the stage (E72.13 /
	// #3500): "deny" when this daemon is in dev mode (a dev-only surface is
	// mounted — `scripts/dev preview`), omitted otherwise. The runner's
	// pre-spawn forge-writes gate refuses the stage on "deny" (runner_failed
	// forge_writes_denied, category C) before any agent spawn, push or PR
	// open, so a runner a dev-mode daemon somehow dispatched still writes
	// nothing to the real forge. Stamped on EVERY stage type, on both the
	// dispatch and the render path.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`forge_writes`) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt.ForgeWrites decoder
	// (runner/internal/upload/upload.go), the same convention as
	// AcceptanceExpectedHeadSHA above. A tag drift here silently drops the
	// deny and the runner-side gate falls open to the env-only source.
	ForgeWrites string `json:"forge_writes,omitempty"`
	// Replayable scenario corpus inputs (E72.4 / #3328), served ONLY on
	// acceptance stages and all omitempty so every other response is
	// byte-identical. AcceptanceRunBranch is the run branch the acceptance
	// runner pushes its scenario-corpus commit to (the branch of the run's
	// newest reported-head ledger entry; empty when unresolvable, which makes
	// the runner take persist_skipped{no_run_branch} and report the drop).
	// AcceptancePullRequestNumber is the run's PR number from its newest
	// pull_request_opened ledger entry, 0 when unresolvable — the runner
	// records it as the scenario's origin.pr, never substituting the issue.
	// AcceptanceCriteria is the EFFECTIVE criteria set the runner's Compose
	// reads (id / statement / verify_hint / preconditions / drivable).
	// AcceptanceRetiredScenarios is the FULL retirement entry list the
	// operator approved via retire_scenario, each with its reason, run_id,
	// pr (filled here from the ledger) and retired_at, which the runner merges
	// into acceptance/scenarios/retired.yaml.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the runner's upload.FetchedPrompt decoders (runner/internal/upload/
	// upload.go) and, for the element types, to runner/internal/scenario.
	// RetiredEntry and upload.AcceptanceCriterionEntry — pinned by the
	// wirecontract manifest. A tag drift silently drops a retirement.
	AcceptanceRunBranch         string                     `json:"acceptance_run_branch,omitempty"`
	AcceptancePullRequestNumber int                        `json:"acceptance_pull_request_number,omitempty"`
	AcceptanceCriteria          []acceptanceCriterionEntry `json:"acceptance_criteria,omitempty"`
	AcceptanceRetiredScenarios  []retiredScenarioEntry     `json:"acceptance_retired_scenarios,omitempty"`
	// AcceptanceIssueNumber is the run's trigger issue number (E72.4 /
	// #3328, scope amendment 604519dc): the runner keys each recorded scenario
	// `scenario:issue-<N>/<criterion-id>` and its origin.issue on it. Served
	// ONLY on acceptance stages, omitempty; 0 (a non-issue trigger) makes the
	// runner skip recording rather than substitute the PR number.
	AcceptanceIssueNumber int `json:"acceptance_issue_number,omitempty"`
	// OpenPRFromHeldCommit / HeldCommitSHA / HeldCommitBranch are the
	// scope-completeness EXEMPT resolution fields (#1231's zero-re-run promise,
	// finally emitted by #2501). They are served ONLY when the implement stage's
	// park was resolved `exempt` (resolveHeldCommitExemption below): the runner
	// then skips the agent, the gates, and CommitAndPush entirely and opens the
	// PR from HeldCommitBranch at HeldCommitSHA. All three omitempty, so every
	// other dispatch — including a park still UNDECIDED and a park resolved
	// `fail` — is byte-identical to today and can never skip the agent.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (open_pr_from_held_commit /
	// held_commit_sha / held_commit_branch / held_commit_base_sha) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt decoder
	// (runner/internal/upload/upload.go, the OpenPRFromHeldCommit /
	// HeldCommitSHA / HeldCommitBranch / HeldCommitBaseSHA fields) — the same
	// independent-struct-by-tag convention as ScopeExemptions (#1229) and
	// BindingAssertions (#1171). A tag drift here silently re-runs the agent
	// from the top, which is the ~$23/~50-minute loss #2501 exists to eliminate.
	//
	// HeldCommitBaseSHA (#2563) is the base commit the held commit was built
	// on; openHeldCommitPR ships it as the pull-request artifact's base_sha,
	// which the backend's success-arm validate() requires. It is resolved by
	// resolveHeldCommitExemption alongside the other three (park field, with an
	// audit fallback for pre-#2563 legacy parks), and is emitted only when all
	// four resolve — so a park without a recoverable base SHA omits every
	// exempt field and the runner takes its ordinary agent path.
	OpenPRFromHeldCommit bool   `json:"open_pr_from_held_commit,omitempty"`
	HeldCommitSHA        string `json:"held_commit_sha,omitempty"`
	HeldCommitBranch     string `json:"held_commit_branch,omitempty"`
	HeldCommitBaseSHA    string `json:"held_commit_base_sha,omitempty"`
	// HeldCommitResumeKind DISCRIMINATES which recovery the four fields above
	// encode (#2169). Empty is the legacy #1231 scope-completeness EXEMPT
	// resolution — byte-identical to every response before this field existed.
	// "pr_open" is the PR-open CHECKPOINT resume (resolvePushCheckpointResume
	// below): the implement stage already committed and PUSHED and then failed
	// opening the PR or shipping the artifact, so the runner re-attempts only
	// the idempotent adopt-then-create OpenPR from the pushed head. The runner
	// additionally verifies the run branch's remote tip still equals
	// HeldCommitSHA on that kind, because a checkpointed commit passed no
	// operator gate the way a park did. "push" (E45.86 / #3621) is a
	// gate-verified commit that exists only locally. "reverify" (E83.80 /
	// #4190) is a held commit whose tree FAILED the committed verify gate: the
	// runner re-runs one full verify over it with no agent and publishes only on
	// a pass. reverify is served only to a runner advertising
	// capabilityReverifyResume, never to a decomposition child or a fix-up.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (held_commit_resume_kind) MUST
	// stay byte-identical to the runner's upload.FetchedPrompt.
	// HeldCommitResumeKind decoder, same convention as the four fields above. A
	// tag drift degrades a pr_open resume into the legacy exempt path: still
	// correct (same branch, same PR) but without the remote-tip guard.
	HeldCommitResumeKind string `json:"held_commit_resume_kind,omitempty"`
	// HeldCommitVerifiedTreeSHA is the gate-certified TREE object id the held
	// commit carries (E45.86 / #3621). Served ONLY with HeldCommitResumeKind
	// "push", where the commit is NOT yet on the remote and the runner must
	// re-prove byte-exactly that the local commit's tree IS the verified one
	// before publishing it. Empty on every other response — including
	// "reverify", whose held tree is the one that failed verify.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (held_commit_verified_tree_sha)
	// MUST stay byte-identical to the runner's
	// upload.FetchedPrompt.HeldCommitVerifiedTreeSHA.
	HeldCommitVerifiedTreeSHA string `json:"held_commit_verified_tree_sha,omitempty"`
	// SupportsPushResume advertises the BACKEND half of the E45.86 / #3621
	// bidirectional capability handshake on every implement-stage response: this
	// build understands resume_kind "push" and will record a push-kind
	// checkpoint under its own audit category. It describes the BUILD, not a
	// per-run decision.
	//
	// The runner arms a pre-push checkpoint and emits resume_kind only when it
	// saw this, so against an OLD backend (which omits the key) the failure
	// report is byte-identical to today and no unknown field can 400 it.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (supports_push_resume) MUST stay
	// byte-identical to the runner's upload.FetchedPrompt.SupportsPushResume.
	SupportsPushResume bool `json:"supports_push_resume,omitempty"`
	// HeldCommitPRTitle / HeldCommitPRBody are the pull-request text the resumed
	// runner opens its PR with (#2570): the agent-authored title + body recovered
	// from the park row or the checkpoint payload, or the documented
	// issue-context fallback when no agent text survived. Before this, a resume
	// always opened `chore: fishhawk implement stage <id>` with no summary, no
	// test plan and no `Closes #N`, so the trigger issue never auto-closed.
	//
	// Emitted ONLY alongside the held-commit fields above, and each independently
	// omitempty — an unrecoverable field is emitted empty and the runner keeps
	// its own placeholder half, so a resume never fails on missing text. The body
	// is FOOTER-FREE; the opening runner appends the attribution footer once.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.HeldCommitPRTitle / HeldCommitPRBody
	// (runner/internal/upload/upload.go). Same independent-struct-by-tag
	// convention as the four fields above.
	HeldCommitPRTitle string `json:"held_commit_pr_title,omitempty"`
	HeldCommitPRBody  string `json:"held_commit_pr_body,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: prompt_response, exact child checkpoint only.
	HeldCommitPRBodyStatus   string `json:"held_commit_pr_body_status,omitempty"`
	HeldCommitPRBodyRawBytes *int   `json:"held_commit_pr_body_raw_bytes,omitempty"`
	// HeldCommitReviewObligation is the required supplemental review a held-commit
	// resume still owes (ADR-140 (#5047) D9), served only alongside the held-commit
	// fields above. Its list has three states on the wire; see
	// reviewObligationKnowledge. A resume admitHeldCommitObligation proved owes
	// nothing is served an empty list, so the runner can tell it from an old
	// backend that says nothing.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.HeldCommitReviewObligation.
	HeldCommitReviewObligation *reviewObligation `json:"held_commit_review_obligation,omitempty"`
	// SupportsReviewObligationResume is the BACKEND half of the
	// review-obligation-resume handshake (ADR-140 (#5047) D9). Like
	// SupportsPushResume it advertises the BUILD, so it is set on every
	// implement-stage response. A runner reads an absent flag as proving nothing.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.SupportsReviewObligationResume.
	SupportsReviewObligationResume bool `json:"supports_review_obligation_resume,omitempty"`
	// SupportsAmendmentPark is the BACKEND half of the #5412 amendment-pending
	// park handshake. Like SupportsPushResume it advertises the BUILD, so it is
	// set on every implement-stage response: this backend holds a trace whose
	// signed manifest reads amendment_park_pending at running, accepts the
	// /pull-request outcome amendment_park, and fails an agent_failed manifest
	// with agent_failure_category "C" category C. The runner sets the manifest
	// flag and sends the park report ONLY when it saw this, so a new runner
	// against an old backend keeps today's path. A tag drift decodes false on
	// the runner, which disables the park: the safe direction.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (supports_amendment_park) MUST
	// stay byte-identical to the runner's upload.FetchedPrompt.SupportsAmendmentPark.
	SupportsAmendmentPark bool `json:"supports_amendment_park,omitempty"`
	// SupportsPatchCoverageOutcome is the BACKEND half of the #5825
	// patch-coverage outcome handshake. Like SupportsPushResume it advertises
	// the BUILD, so it is set on every implement-stage response: this backend
	// declares patch_coverage_outcome on the /pull-request body (whose decoder
	// is DisallowUnknownFields) and records it on pull_request_opened,
	// fixup_pushed and executed merge_candidate_verified rows. The runner
	// sends the key ONLY when it saw this, so a new runner against an old
	// backend never 400s a report. A tag drift decodes false on the runner,
	// which keeps today's bytes: the safe direction.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// runner's upload.FetchedPrompt.SupportsPatchCoverageOutcome.
	SupportsPatchCoverageOutcome bool `json:"supports_patch_coverage_outcome,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: prompt_response. Each delivery also needs a live probe.
	SupportsChildPRBodyStatus bool `json:"supports_child_pr_body_status,omitempty"`
	// ScopeConstraint is the decomposed child's agent-facing narrowing (#1669,
	// slice-move gained/lost fold #2596), served ONLY for a fan-out slice child
	// whose sub-plan resolved (trigger.ScopeConstraint != nil). Its ScopeFiles
	// mirror the child's enforced scope after any approved slice-boundary move,
	// so a moved-away source path is absent and a moved-in destination path is
	// present on BOTH the enforced scope_files and this agent-facing narrowing.
	// omitempty, so every non-decomposed response is byte-identical to today.
	ScopeConstraint *promptScopeConstraint `json:"scope_constraint,omitempty"`
}

// acceptanceProvision is the prompt response's acceptance_provision block
// (ADR-160 D3 / D7, #5989): the spec-declared provisioner argv, the optional
// teardown argv, the optional budgets and the run record's repository. The
// budgets are pointers so an undeclared budget stays absent on the wire, which
// the runner reads as its own defaults (300 s / 60 s).
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// runner's upload.AcceptanceProvision decoder
// (runner/internal/upload/upload.go), pinned by the ModeExact wirecontract
// pair acceptance_provision and the shared golden
// testdata/wire/acceptance_provision_prompt.json.
type acceptanceProvision struct {
	Argv             []string `json:"argv"`
	TeardownArgv     []string `json:"teardown_argv,omitempty"`
	TimeoutSecs      *int     `json:"timeout_secs,omitempty"`
	ReadyTimeoutSecs *int     `json:"ready_timeout_secs,omitempty"`
	Repo             string   `json:"repo"`
}

// promptScopeConstraint is the serialized view of prompt.ScopeConstraint for a
// decomposed child's prompt-render response (#2596). Only the agent-facing
// scope_files narrowing is surfaced today; the SPA reads it to show the slice
// the child was constrained to.
type promptScopeConstraint struct {
	ScopeFiles []string `json:"scope_files,omitempty"`
}

// scopeExemption is one operator scope exemption: a DECLARED scope.files path
// marked operator-justified-unchanged so the runner's #1151 shortfall gate
// subtracts it (#1229). {path, reason}, both required at the recover endpoint.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (path/reason) MUST stay
// byte-identical to the runner's upload.ScopeExemption decoder
// (runner/internal/upload/upload.go), the counterpart of this struct. Same
// independent-struct-by-tag convention as bindingAssertion (#1171) and the
// add_scope_files (#824) cross-module pair. This single server-package type
// is shared by recoverRunRequest.ExemptScopeFiles (the request + validation),
// the plan_reused_from exempted_paths persistence, and this response field.
type scopeExemption struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Counterfactual mutation kinds carried on counterfactualSpec.MutationKind.
const (
	counterfactualMutationReplace = "replace"
	counterfactualMutationPatch   = "patch"
)

// counterfactualSpec is one approved-plan counterfactual (E85.3 / #4143),
// FLATTENED for the runner: Index is the entry's position in the plan's
// counterfactuals array (the join key every observation carries back),
// MutationKind discriminates the two mutation forms ("replace" carries Find +
// Replace, "patch" carries Patch), TestRun / TestPackage are the plan's
// tests.run / tests.package. Replace has NO omitempty: an empty replacement is
// a legal deletion of the match, so the key is always present and the runner
// never has to tell an absent replacement from an empty one.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names AND options) MUST stay
// byte-identical to the runner's upload.CounterfactualSpec
// (runner/internal/upload/upload.go) — the counterfactual_spec ModeExact pair
// in backend/internal/wirecontract, plus the shared golden
// testdata/wire/counterfactual_spec.json both modules' tests read.
type counterfactualSpec struct {
	Index        int    `json:"index"`
	ControlPath  string `json:"control_path"`
	MutationKind string `json:"mutation_kind"`
	Find         string `json:"find,omitempty"`
	Replace      string `json:"replace"`
	Patch        string `json:"patch,omitempty"`
	TestRun      string `json:"test_run"`
	TestPackage  string `json:"test_package"`
	Expect       string `json:"expect"`
}

// counterfactualSpecsForPrompt flattens the approved plan's counterfactuals
// into the implement prompt-response's wire shape (E85.3 / #4143). It returns
// nil — the key omitted — when there is no approved plan or it declares no
// entries, when the run is a decomposition child (v0 does not execute
// counterfactuals on a fan-out slice; plan.Warnings advises the planner of
// that), and when the dispatch is an ADR-090 merge-candidate verify-only pass,
// which runs no agent and no counterfactual phase.
//
// A Patch-bearing entry is the patch form; anything else is the replace form.
// plan.Validate / plan.Parse already enforced exactly-one-form, so the replace
// form's nil Replace cannot reach here from an approved plan; it is read as an
// empty replacement rather than dereferenced.
func counterfactualSpecsForPrompt(approvedPlan *plan.Plan, runRow *run.Run, mergeCandidate *mergeCandidateVerifyTrigger) []counterfactualSpec {
	if approvedPlan == nil || len(approvedPlan.Counterfactuals) == 0 {
		return nil
	}
	if runRow.DecomposedFrom != nil || mergeCandidate != nil {
		return nil
	}
	out := make([]counterfactualSpec, 0, len(approvedPlan.Counterfactuals))
	for i, c := range approvedPlan.Counterfactuals {
		spec := counterfactualSpec{
			Index:       i,
			ControlPath: c.ControlPath,
			TestRun:     c.Tests.Run,
			TestPackage: c.Tests.Package,
			Expect:      c.Expect,
		}
		if c.Mutation.Patch != "" {
			spec.MutationKind = counterfactualMutationPatch
			spec.Patch = c.Mutation.Patch
		} else {
			spec.MutationKind = counterfactualMutationReplace
			spec.Find = c.Mutation.Find
			if c.Mutation.Replace != nil {
				spec.Replace = *c.Mutation.Replace
			}
		}
		out = append(out, spec)
	}
	return out
}

// acceptanceCriterionEntry is one effective acceptance criterion served to
// the acceptance runner's scenario Compose (E72.4 / #3328): the plan text plus
// whether the criterion is drivable (not skip_expected).
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// runner's upload.AcceptanceCriterionEntry decoder (runner/internal/upload/
// upload.go); the wirecontract manifest pins the pair ModeExact.
type acceptanceCriterionEntry struct {
	ID            string   `json:"id"`
	Statement     string   `json:"statement"`
	VerifyHint    string   `json:"verify_hint,omitempty"`
	Preconditions []string `json:"preconditions,omitempty"`
	Drivable      bool     `json:"drivable"`
}

// retiredScenarioEntry is the FULL scenario-retirement entry (E72.4 / #3328):
// ONE shape for the approval_submitted `retired_scenarios` record, the served
// acceptance_retired_scenarios prompt field, and the acceptance_scenarios_pushed
// / acceptance_scenario_retirement_dropped report elements — so a retirement's
// reason cannot be lost at a conversion boundary. PR is 0 at approval and is
// filled from the run's pull_request_opened ledger at the acceptance prompt
// fetch.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
// runner/internal/scenario.RetiredEntry (runner/internal/scenario/scenario.go),
// the type the runner decodes the served field into AND writes to
// retired.yaml; the wirecontract manifest pins the pair ModeExact.
type retiredScenarioEntry struct {
	ID        string `json:"id"`
	Reason    string `json:"reason"`
	RunID     string `json:"run_id"`
	PR        int    `json:"pr"`
	RetiredAt string `json:"retired_at"`
}

// fixupApplyPatch is one entry in promptResponse.FixupApplyPatches: a single
// routed concern's reviewer-emitted unified diff (#1165). The patch carries its
// own file paths in the diff headers, so no separate path field is needed; the
// runner extracts the touched paths for provenance. The wire tag (patch) is
// byte-identical to the runner's upload.FixupApplyPatch decoder.
type fixupApplyPatch struct {
	Patch string `json:"patch"`
}

// shortID returns the first 8 characters of a UUID's string form, mirroring
// the runner's shortID (runner/cmd/fishhawk-runner/main.go) and
// auditcomplete.shortID. Used to derive the fix-up branch name so the
// backend-emitted FixupBranch matches the runner's branch-routing formula
// byte-for-byte.
func shortID(id uuid.UUID) string {
	return id.String()[:8]
}

// fixupBranchFor derives the existing PR branch a fix-up pass commits onto,
// matching the runner's branch-routing logic. For a decomposed child the
// branch is that child's per-slice sole-writer branch
// `fishhawk/run-<shortID(parentRunID)>/slice-<n>` (ADR-041 / #1141): after
// ADR-041 a child's work lives on its slice branch, NOT the pre-ADR-041 shared
// `fishhawk/run-<parent>` bare prefix — which is orphaned from both the slice
// work and the #1243 consolidated PR head, and path-NESTS with the slice refs
// (the directory/file ref-conflict #1243 eliminated for fan-in, #1246). The
// slice index comes from the child's SliceIndex, defaulting to 0 when nil to
// match the runner's slice-0 default (runSliceIndex, runner main.go). We call
// the exported orchestrator.SliceBranch rather than re-hardcoding the literal
// — the single-source-of-truth discipline #1245 introduced for the
// consolidated name. Otherwise the branch is the per-stage branch
// `fishhawk/run-<shortID(runID)>/stage-<shortID(stageID)>`.
func fixupBranchFor(runRow *run.Run, stage *run.Stage) string {
	if runRow.DecomposedFrom != nil {
		idx := 0
		if runRow.SliceIndex != nil {
			idx = *runRow.SliceIndex
		}
		return orchestrator.SliceBranch(*runRow.DecomposedFrom, idx)
	}
	return fmt.Sprintf("fishhawk/run-%s/stage-%s", shortID(runRow.ID), shortID(stage.ID))
}

// fixupBranchForRun resolves the fix-up branch for a run, extending
// fixupBranchFor to handle the decomposed-PARENT case (#1063). A decomposed
// parent has DecomposedFrom == nil, so fixupBranchFor would return a per-stage
// branch — but a parent fix-up's commit must land on the consolidated PR head,
// the shared branch `fishhawk/run-<shortID(runID)>-consolidated`,
// byte-matching orchestrator.ConsolidatedBranch. We delegate to that exported
// helper rather than re-hardcoding the literal: a second, duplicated
// reconstruction here returned the pre-#1243 `fishhawk/run-<short>` form and
// diverged from the renamed consolidated branch, orphaning the parent fix-up
// commit (#1245). When the run is a parent (DecomposedFrom == nil) WITH minted
// children, return that consolidated head; otherwise delegate to
// fixupBranchFor, which lands a decomposed child on its own per-slice branch
// (#1246) and an ordinary run on its per-stage branch. On a probe error, fall
// back to fixupBranchFor — never widen an ordinary run onto a shared branch.
func (s *Server) fixupBranchForRun(ctx context.Context, runRow *run.Run, stage *run.Stage) string {
	if s.isDecomposedParentRun(ctx, runRow) {
		return orchestrator.ConsolidatedBranch(runRow.ID)
	}
	return fixupBranchFor(runRow, stage)
}

// isDecomposedParentRun reports whether the run is a decomposed PARENT — not
// itself a child (DecomposedFrom == nil) and WITH minted children. It is the
// ONE predicate behind both the consolidated fix-up branch (fixupBranchForRun)
// and the fixup_policy_increment flag (#4391), so a parent fix-up can never be
// routed onto the consolidated head while measuring its policy diff
// cumulatively, or vice versa. A probe error reads false (the conservative
// per-stage branch and today's cumulative policy diff).
func (s *Server) isDecomposedParentRun(ctx context.Context, runRow *run.Run) bool {
	return runRow.DecomposedFrom == nil && s.hasDecomposedChildren(ctx, runRow.ID)
}

// hasDecomposedChildren reports whether the run has minted decomposition
// children (a bounded Limit:1 probe). A nil RunRepo or a probe error returns
// false so the caller falls back to the conservative per-stage branch.
func (s *Server) hasDecomposedChildren(ctx context.Context, runID uuid.UUID) bool {
	if s.cfg.RunRepo == nil {
		return false
	}
	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		DecomposedFrom: &runID,
		Limit:          1,
	})
	if err != nil {
		return false
	}
	return len(children) > 0
}

// scopeFile is one entry in promptResponse.ScopeFiles: the path the
// agent declared it would touch plus the per-file operation
// (create/modify/delete). Mirrors plan.ScopeFile but pins the wire
// shape to the prompt-response contract rather than re-exporting the
// plan type.
type scopeFile struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
}

// scopeFilesFromPlan converts an approved plan's scope.files into the
// prompt-response wire shape. Returns nil when the plan is nil or
// declares no files, so the field is omitted and the runner falls
// back to `git add -A`.
func scopeFilesFromPlan(p *plan.Plan) []scopeFile {
	if p == nil {
		return nil
	}
	return scopeFilesFromScope(&p.Scope)
}

// scopeFilesFromScope converts a plan.Scope's files into the
// prompt-response wire shape. Returns nil when the scope is nil or
// declares no files. Shared by scopeFilesFromPlan (top-level scope)
// and resolveDecomposedScopeFiles (per-sub-plan scope) so both produce
// identical wire shapes.
func scopeFilesFromScope(sc *plan.Scope) []scopeFile {
	if sc == nil || len(sc.Files) == 0 {
		return nil
	}
	out := make([]scopeFile, 0, len(sc.Files))
	for _, f := range sc.Files {
		out = append(out, scopeFile{Path: f.Path, Operation: string(f.Operation)})
	}
	return out
}

// scopeFilesFromApprovedPlanFull returns an approved plan's FULL declared
// scope.files: the top-level p.Scope.Files UNIONED with every
// p.Decomposition.SubPlans[i].Scope.Files, operations preserved verbatim and
// deduped by Path (first-seen operation wins; the top-level entries come
// first). It is the inclusion counterpart of scopeFilesFromPlan, which reads
// ONLY the top-level scope: a file declared ONLY in a decomposition sub_plan
// slice is invisible to scopeFilesFromPlan, so a plan-stage-less recovery child
// re-executing a decomposed parent's approved plan — a child that carries no
// DecomposedFrom and therefore never resolves the requireDecomposedScope
// per-slice narrowing — would drop that path entirely from its implement scope
// (#2027 case 1). Returns nil when the plan is nil or declares no files at all,
// so the field stays omitted and the runner keeps its `git add -A` fallback.
func scopeFilesFromApprovedPlanFull(p *plan.Plan) []scopeFile {
	if p == nil {
		return nil
	}
	out := scopeFilesFromScope(&p.Scope)
	if p.Decomposition == nil {
		return out
	}
	seen := make(map[string]struct{}, len(out))
	for _, f := range out {
		seen[f.Path] = struct{}{}
	}
	for i := range p.Decomposition.SubPlans {
		sub := p.Decomposition.SubPlans[i]
		if sub.Scope == nil {
			continue
		}
		for _, f := range scopeFilesFromScope(sub.Scope) {
			if _, ok := seen[f.Path]; ok {
				continue
			}
			seen[f.Path] = struct{}{}
			out = append(out, f)
		}
	}
	return out
}

// isPlanStagelessRecoveryChild reports whether the run is a plan-stage-less
// recovery/retry child that re-executes a PARENT's approved plan via the
// loadApprovedPlanForRun parent-walk: it chains to a parent (ParentRunID !=
// nil), is NOT a decomposition fan-out slice (DecomposedFrom == nil), and
// carries no plan stage of its own. For exactly that shape the caller resolves
// the implement scope from scopeFilesFromApprovedPlanFull instead of
// scopeFilesFromPlan (#2027 case 1), so a file declared only in the parent
// plan's decomposition sub_plans is not silently dropped — the
// requireDecomposedScope per-slice narrowing never runs without a DecomposedFrom
// to key it. The predicate is strictly gated to this shape so normal implements
// (no ParentRunID), genuine decomposition slices (DecomposedFrom set, narrowed),
// and fix-ups stay byte-identical.
//
// Best-effort, matching the surrounding prompt resolvers: a nil RunRepo or a
// ListStagesForRun error logs and returns false, degrading to today's
// scopeFilesFromPlan behavior rather than failing the prompt fetch.
func (s *Server) isPlanStagelessRecoveryChild(ctx context.Context, runRow *run.Run) bool {
	if runRow.ParentRunID == nil || runRow.DecomposedFrom != nil {
		return false
	}
	if s.cfg.RunRepo == nil {
		return false
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: list stages for recovery-child detection failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()))
		return false
	}
	for _, st := range stages {
		if st.Type == run.StageTypePlan {
			return false
		}
	}
	return true
}

// isRepoRelativePath reports whether p is a clean repo-relative path: not
// absolute (no leading '/') and free of any '..' parent-traversal segment. It
// mirrors validateAllowCreate's repo-relative contract (backend/internal/server/
// fixup.go) so the binding assertion validation (binding_assertions.go) and the
// recover-stage shortfall handling (recover.go) agree with the #1151 shortfall
// gate (runner MissingScopeFiles) on what token can name a real scope.files
// entry — a git diff-tree file set is always repo-relative, so an absolute or
// traversal token can never match a committed path (#1155). The #730 approve-
// reason prose fold that originally shared this helper was removed in #1225.
func isRepoRelativePath(p string) bool {
	return !strings.HasPrefix(p, "/") && !strings.Contains(p, "..")
}

// mergeStructuredScopeFiles folds the authoritative add_scope_files paths a
// reviewer named at approval time (#824) into the implement stage's effective
// scope set. It is the SOLE source of approve-time scope.files additions
// (the #730 approve-reason prose fold was removed in #1225). Because it takes
// the structured slice directly (no regex scrape), it stages directories
// (trailing slash), extensionless/repo-root files, and described-not-spelled
// paths a prose scrape could never reach. It shares the same empty-scope guard:
// an otherwise-empty scope stays empty so the runner's `git add -A` fallback
// isn't narrowed.
func (s *Server) mergeStructuredScopeFiles(ctx context.Context, scopeFiles []scopeFile, paths []string) []scopeFile {
	if len(scopeFiles) == 0 || len(paths) == 0 {
		return scopeFiles
	}
	return s.foldScopePaths(ctx, scopeFiles, paths, "approval-add-scope-files")
}

// mergeApprovedScopeAmendments folds the operator-approved mid-stage scope
// amendment paths (E22.X / #961) into the implement stage's effective scope
// set, so a stage restart or fix-up prompt fetch carries the amended scope —
// the prompt-side half of the activation path; the runner's pre-commit
// refresh is the other. Shares the same empty-scope guard as the other
// folders: an otherwise-empty scope stays empty so the runner's `git add -A`
// fallback isn't narrowed.
func (s *Server) mergeApprovedScopeAmendments(ctx context.Context, scopeFiles []scopeFile, runID, stageID uuid.UUID) []scopeFile {
	if len(scopeFiles) == 0 || s.cfg.ScopeAmendmentRepo == nil {
		return scopeFiles
	}
	// Operation-preserving fold (#2027): route through the {path, operation}
	// entries so an inherited/approved `create` amendment folds as create rather
	// than being flattened to modify by the []string path fold. resolveApproved-
	// ScopeAmendments/foldScopePaths stay []string for their other callers
	// (effectiveFixupScope #1162/#1314, the review-prompt derivation #824).
	entries := s.resolveApprovedScopeAmendmentEntries(ctx, runID, stageID)
	return s.foldScopeEntries(ctx, scopeFiles, entries, "scope-amendment")
}

// resolveApprovedScopeAmendmentEntries returns the {path, operation} entries of
// every APPROVED scope amendment filed by the given stage, operation preserved
// (#2027) — the operation-carrying counterpart of resolveApprovedScopeAmendments'
// []string result. Pending/denied rows are excluded (a pending amendment confers
// nothing until decided). Best-effort, matching resolveApprovedScopeAmendments'
// posture: an unconfigured repo or a ListByRun error logs and returns nil so the
// original scope stays authoritative.
func (s *Server) resolveApprovedScopeAmendmentEntries(ctx context.Context, runID, stageID uuid.UUID) []scopeamendment.PathEntry {
	if s.cfg.ScopeAmendmentRepo == nil {
		return nil
	}
	items, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: list scope amendments failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	var out []scopeamendment.PathEntry
	for _, a := range items {
		if a.StageID != stageID || a.Status != scopeamendment.StatusApproved {
			continue
		}
		out = append(out, a.Paths...)
	}
	return out
}

// resolveApprovedScopeAmendments returns the paths of every APPROVED scope
// amendment filed by the given stage. Pending/denied rows are excluded — a
// pending amendment confers nothing until the operator decides. Best-effort:
// a repository error logs and returns nil (the original scope remains
// authoritative).
func (s *Server) resolveApprovedScopeAmendments(ctx context.Context, runID, stageID uuid.UUID) []string {
	// Guard the unconfigured repo here (not only in mergeApprovedScopeAmendments)
	// so effectiveFixupScope can call this directly on a server with no
	// ScopeAmendmentRepo wired without a nil deref (#1162/#1314).
	if s.cfg.ScopeAmendmentRepo == nil {
		return nil
	}
	items, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: list scope amendments failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	var out []string
	for _, a := range items {
		if a.StageID != stageID || a.Status != scopeamendment.StatusApproved {
			continue
		}
		for _, p := range a.Paths {
			out = append(out, p.Path)
		}
	}
	return out
}

// resolveAnsweredCrewConsults returns the plan stage's OWN answered consults
// (E77.5 / #3739) as prompt crew messages — each consult followed by its
// threaded answer — so a resumed or retried attempt of the stage sees its
// prior answers inside writeUntrustedCrewMessages' existing quarantine
// envelope instead of re-asking, exactly as mergeApprovedScopeAmendments folds
// decided amendments back in. A retry re-opens the SAME stage row
// (run.RetryStage bumps self_retry_count in place), so the stage id filter
// spans every attempt.
//
// Selection: a consult is a response_required `consult` THREAD ROOT whose
// crew_message_sent chain entry is stamped with stageID (the stamping the
// per-stage budget counts, crewConsultBudgetUsed); it folds in only when its
// derived row is `accepted` AND a threaded reply exists. An open, expired or
// rejected consult is not an answer and renders nothing — the plan prompt's
// consult section already tells the agent an expiry is not a refusal.
//
// Best-effort, matching resolveApprovedScopeAmendments' posture: an
// unconfigured mailbox/audit repo or a list error logs and returns nil, and a
// single consult whose documents cannot be resolved is skipped with a WARN,
// rather than failing the prompt build.
func (s *Server) resolveAnsweredCrewConsults(ctx context.Context, runID, stageID uuid.UUID) []prompt.CrewMessage {
	if s.cfg.CrewMailbox == nil || s.cfg.AuditRepo == nil {
		return nil
	}
	warn := func(msg string, err error, attrs ...slog.Attr) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, append([]slog.Attr{
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		}, attrs...)...)
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, crewmessage.CategorySent)
	if err != nil {
		warn("prompt: list crew consults failed", err)
		return nil
	}
	var roots []int64
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p struct {
			Message struct {
				Type             crewmessage.MessageType `json:"type"`
				ResponseRequired bool                    `json:"response_required"`
			} `json:"message"`
			ThreadRootSequence *int64 `json:"thread_root_sequence"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.ThreadRootSequence == nil && p.Message.Type == crewmessage.TypeConsult && p.Message.ResponseRequired {
			roots = append(roots, e.Sequence)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	rows, err := s.cfg.CrewMailbox.Store().ListByAnchor(ctx, crewmessage.AnchorFilter{RunID: &runID})
	if err != nil {
		warn("prompt: list crew messages failed", err)
		return nil
	}
	bySeq := make(map[int64]crewmessage.Row, len(rows))
	for _, r := range rows {
		bySeq[r.SentSequence] = r
	}
	var out []prompt.CrewMessage
	for _, seq := range roots {
		row, ok := bySeq[seq]
		if !ok || row.State != crewmessage.StateAccepted {
			continue
		}
		var reply *crewmessage.Row
		for i := range rows {
			if rows[i].ThreadRootSequence == row.ThreadRootSequence && rows[i].SentSequence > row.SentSequence {
				reply = &rows[i]
				break
			}
		}
		if reply == nil {
			continue
		}
		question, err := s.crewSentDocument(ctx, row)
		if err != nil {
			warn("prompt: resolve crew consult failed", err, slog.Int64("sent_sequence", seq))
			continue
		}
		answer, err := s.crewSentDocument(ctx, *reply)
		if err != nil {
			warn("prompt: resolve crew consult answer failed", err, slog.Int64("sent_sequence", seq))
			continue
		}
		out = append(out, crewMessageForPrompt(question), crewMessageForPrompt(answer))
	}
	return out
}

// resolveDecidedCrewEscalations returns the captain's rulings on this run's
// escalated crew disagreements (E77.6 / #3740) as trusted prompt rulings, so a
// decided escalation — and ONLY a decided one — produces binding plan text.
//
// Selection is the binding rule:
//
//   - a `type: escalation` THREAD ROOT on this run (run-scoped, not
//     stage-scoped: an escalation is the run's business whichever stage raised
//     it, unlike resolveAnsweredCrewConsults' own-stage fold);
//   - whose DERIVED ROW state is terminal, `accepted` or `rejected` — i.e. the
//     captain decided via the E77.3 escalation-decision endpoint;
//   - with the decision and the reason read from the crew_message_disposed CHAIN
//     entry, the one place the reason prose lives (the row only points at it);
//   - NOT sent by the officer of the watch: a ruling on a watch-sent
//     escalation is advice to the watch, never binding plan text (ADR-151 D2,
//     E116.4 / #5713). The send route refuses a run-anchored watch
//     escalation, so this is the read-side rung for a chain entry that
//     reached the run some other way;
//   - whose disposition entry was recorded by a USER actor. The ruling
//     handler (handleDecideCrewEscalation) refuses every agent identity
//     first, then records the actor kind derived from the subject
//     (actorKindForSubject, #5927), so a binding ruling's user kind is the
//     derived kind of a human subject. Any other actor —
//     system, agent, or absent — is skipped and logged, so a future
//     Mailbox.Dispose caller that disposes an escalation cannot mint a binding
//     ruling (#3884). This is the read-side complement to the write-side guards
//     (handleDecideCrewEscalation is captain-only; RespondToCrewMessage refuses
//     escalations).
//
// An OPEN escalation yields NOTHING. That is what makes an unanswered
// disagreement bind nothing and park nothing: the page (activePageEvent's
// PageEventCrewEscalation + the two issuecomment page kinds) is what stops the
// auto-driver, and this fold is what makes the answer binding.
//
// Best-effort, identical in posture to resolveAnsweredCrewConsults: an
// unconfigured mailbox/audit repository or a list error logs WARN and returns
// nil, and a single escalation that cannot be resolved is skipped, rather than
// failing the prompt build.
func (s *Server) resolveDecidedCrewEscalations(ctx context.Context, runID uuid.UUID) []prompt.CrewEscalationRuling {
	if s.cfg.CrewMailbox == nil || s.cfg.AuditRepo == nil {
		return nil
	}
	warn := func(msg string, err error, attrs ...slog.Attr) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, append([]slog.Attr{
			slog.String("run_id", runID.String()), slog.String("error", err.Error()),
		}, attrs...)...)
	}
	sent, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, crewmessage.CategorySent)
	if err != nil {
		warn("prompt: list crew escalations failed", err)
		return nil
	}
	var roots []int64
	for _, e := range sent {
		var p struct {
			Message struct {
				Type       crewmessage.MessageType `json:"type"`
				SenderRole crewmessage.Role        `json:"sender_role"`
			} `json:"message"`
			ThreadRootSequence *int64 `json:"thread_root_sequence"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		// ADR-151 D2: a captain's ruling on a watch escalation is advice to
		// the watch, never binding plan text.
		if p.Message.SenderRole == crewmessage.RoleWatch {
			continue
		}
		if p.ThreadRootSequence == nil && p.Message.Type == crewmessage.TypeEscalation {
			roots = append(roots, e.Sequence)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	rows, err := s.cfg.CrewMailbox.Store().ListByAnchor(ctx, crewmessage.AnchorFilter{RunID: &runID})
	if err != nil {
		warn("prompt: list crew messages failed", err)
		return nil
	}
	terminal := make(map[int64]bool, len(rows))
	for _, r := range rows {
		if r.State == crewmessage.StateAccepted || r.State == crewmessage.StateRejected {
			terminal[r.SentSequence] = true
		}
	}
	disposed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, crewmessage.CategoryDisposed)
	if err != nil {
		warn("prompt: list crew dispositions failed", err)
		return nil
	}
	type ruling struct {
		decision, reason string
		actorKind        *audit.ActorKind
	}
	bySent := make(map[int64]ruling, len(disposed))
	for _, e := range disposed {
		var p struct {
			SentSequence int64  `json:"sent_sequence"`
			Disposition  string `json:"disposition"`
			Reason       string `json:"reason"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.Disposition != string(crewmessage.DispositionAccepted) &&
			p.Disposition != string(crewmessage.DispositionRejected) {
			continue
		}
		// The FIRST disposition in chain order wins, matching
		// crewmessage.projectDisposition's own first-wins rule.
		if _, seen := bySent[p.SentSequence]; !seen {
			bySent[p.SentSequence] = ruling{decision: p.Disposition, reason: p.Reason, actorKind: e.ActorKind}
		}
	}
	var out []prompt.CrewEscalationRuling
	for _, seq := range roots {
		if !terminal[seq] {
			continue
		}
		r, ok := bySent[seq]
		if !ok {
			// Terminal row with no readable ruling entry: skip rather than render
			// a binding instruction whose decision we cannot name.
			warn("prompt: terminal crew escalation has no readable disposition entry",
				errors.New("no accepted/rejected crew_message_disposed entry"), slog.Int64("sent_sequence", seq))
			continue
		}
		if r.actorKind == nil || *r.actorKind != audit.ActorUser {
			// Only the captain's decision endpoint may mint binding text: it
			// refuses every agent identity first, then records the actor kind
			// derived from the subject, so a human ruling carries user. A
			// disposition by any other actor is not a ruling (#3884, #5927).
			actor := ""
			if r.actorKind != nil {
				actor = string(*r.actorKind)
			}
			warn("prompt: crew escalation disposition was not recorded by a user actor; not a binding ruling",
				errors.New("disposition actor is not the user"), slog.Int64("sent_sequence", seq), slog.String("actor_kind", actor))
			continue
		}
		out = append(out, prompt.CrewEscalationRuling{Sequence: seq, Decision: r.decision, Reason: r.reason})
	}
	return out
}

// coupledTestSiblings derives the stem-sibling test file for each owned
// source file in a scope slice: for every entry whose normalized path ends in
// `.go` but NOT `_test.go` and whose operation is create or modify (a deleted
// or renamed source file's test is handled separately), it returns the
// `<dir>/<stem>_test.go` sibling in the same directory. Returned paths are
// de-duped in first-seen order. The derivation is purely syntactic — no
// directory listing is consulted, so the sibling is folded whether it exists
// on the base ref (the agent will modify it) or not (the agent will create
// it). Mirrors evaluateTestSweep's testSweepRuleStemSibling rule
// (test_sweep.go) so the auto-fold and the advisory sweep agree on what a
// "coupled test" is.
func coupledTestSiblings(files []scopeFile) []string {
	seen := make(map[string]struct{}, len(files))
	var out []string
	for _, f := range files {
		switch f.Operation {
		case "create", "modify":
		default:
			continue
		}
		p := filepath.ToSlash(f.Path)
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			continue
		}
		base := path.Base(p)
		sibling := path.Join(path.Dir(p), strings.TrimSuffix(base, ".go")+"_test.go")
		if _, ok := seen[sibling]; ok {
			continue
		}
		seen[sibling] = struct{}{}
		out = append(out, sibling)
	}
	return out
}

// foldScopePaths appends paths not already present (compared by .Path) to the
// scope set with Operation=modify, dedups, and info-logs the additions. It is
// the shared body behind mergeStructuredScopeFiles (#824 structured fold),
// mergeApprovedScopeAmendments (#961), and effectiveFixupScope (#1162/#1314).
// Callers own the empty-scope and empty-paths guards. (The #730 approve-reason
// prose fold that also shared this body was removed in #1225.)
func (s *Server) foldScopePaths(ctx context.Context, scopeFiles []scopeFile, paths []string, source string) []scopeFile {
	if len(paths) == 0 {
		return scopeFiles
	}
	existing := make(map[string]struct{}, len(scopeFiles))
	for _, f := range scopeFiles {
		existing[f.Path] = struct{}{}
	}
	added := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := existing[p]; ok {
			continue
		}
		existing[p] = struct{}{}
		scopeFiles = append(scopeFiles, scopeFile{Path: p, Operation: "modify"})
		added = append(added, p)
	}
	if len(added) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: folded files into implement scope",
			slog.String("source", source),
			slog.Int("count", len(added)),
			slog.String("paths", strings.Join(added, ",")),
		)
	}
	return scopeFiles
}

// foldScopeEntries is the operation-preserving counterpart of foldScopePaths
// (#2027): it appends amendment entries not already present (compared by .Path)
// to the scope set, preserving each entry's declared operation and defaulting to
// modify ONLY when Operation is empty; it dedups and info-logs the additions.
// An inherited/approved `create` amendment therefore folds as create instead of
// being flattened to modify. Callers own the empty-scope and empty-entries
// guards. foldScopePaths stays byte-identical for its #824/#1314 callers.
func (s *Server) foldScopeEntries(ctx context.Context, scopeFiles []scopeFile, entries []scopeamendment.PathEntry, source string) []scopeFile {
	if len(entries) == 0 {
		return scopeFiles
	}
	existing := make(map[string]struct{}, len(scopeFiles))
	for _, f := range scopeFiles {
		existing[f.Path] = struct{}{}
	}
	added := make([]string, 0, len(entries))
	for _, e := range entries {
		if _, ok := existing[e.Path]; ok {
			continue
		}
		existing[e.Path] = struct{}{}
		op := e.Operation
		if op == "" {
			op = scopeamendment.OperationModify
		}
		scopeFiles = append(scopeFiles, scopeFile{Path: e.Path, Operation: op})
		added = append(added, e.Path)
	}
	if len(added) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: folded files into implement scope",
			slog.String("source", source),
			slog.Int("count", len(added)),
			slog.String("paths", strings.Join(added, ",")),
		)
	}
	return scopeFiles
}

// subtractScopePaths is the inverse of foldScopePaths (#1726): it removes every
// scope entry whose .Path is in paths (compare-by-Path, the same semantics the
// fold uses) and info-logs the removals. It is the prompt-side half of a
// gate-time remove_scope_files edit — the runner reads cfg.scopeFiles solely
// from the prompt-response ScopeFiles, so subtracting here makes every runner
// gate (created-out-of-scope, commit-in-scope, category-B) honor the removal
// with no runner change. Empty paths is a no-op.
//
// A subtraction that would empty a non-empty scope is refused at the plan gate
// (checkRemoveScopeFiles). This helper reasserts that non-empty invariant as
// defense-in-depth (#1726): when the gate's presence/would-empty checks were
// skipped in a fail-open window (effectiveScopePathSet returned ok=false), an
// operator removal could otherwise empty the scope here and silently re-enable
// the runner's `git add -A` fallback, disabling enforcement. If the subtraction
// would drop every entry of a non-empty scope, the removal is refused (the
// original scope is returned unchanged, WARN-logged) — preserving enforcement
// is strictly safer than an unguarded empty. In normal operation the gate
// already prevents this, so the guard never fires.
func (s *Server) subtractScopePaths(ctx context.Context, scopeFiles []scopeFile, paths []string, source string) []scopeFile {
	if len(paths) == 0 || len(scopeFiles) == 0 {
		return scopeFiles
	}
	remove := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		remove[p] = struct{}{}
	}
	out := make([]scopeFile, 0, len(scopeFiles))
	removed := make([]string, 0, len(paths))
	for _, f := range scopeFiles {
		if _, drop := remove[f.Path]; drop {
			removed = append(removed, f.Path)
			continue
		}
		out = append(out, f)
	}
	// Defense-in-depth: refuse a subtraction that would empty a non-empty
	// scope (the gate's would-empty check may have been skipped in a fail-open
	// window). An empty scope disables enforcement; keeping the full scope is
	// the safer failure mode.
	if len(out) == 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: refusing scope subtraction that would empty a non-empty scope; retaining full scope",
			slog.String("source", source),
			slog.Int("scope_count", len(scopeFiles)),
			slog.String("paths", strings.Join(removed, ",")),
		)
		return scopeFiles
	}
	if len(removed) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: subtracted files from implement scope",
			slog.String("source", source),
			slog.Int("count", len(removed)),
			slog.String("paths", strings.Join(removed, ",")),
		)
	}
	return out
}

// effectiveFixupScope computes the effective scope for an implement-review
// fix-up dispatch. It RETAINS the FULL inherited plan scope (#1314), reversing
// the #1162 concern-surface narrowing that rebuilt the fix-up scope from an
// empty slice using only concern-scraped paths. That narrowing silently
// collapsed the committed blast radius to ~1 file whenever a routed concern
// carried only prose (planreview.Concern has no structured file field, so the
// scrape was usually empty) AND a mid-stage scope amendment was present: the
// narrowed set was non-empty (= just the amendment target), so the empty-narrow
// fail-safe never fired, the entire approved plan scope was dropped, and the
// agent's legitimate in-plan edits were drift-excluded from the commit — a
// silent no-op fix-up that left PR HEAD unchanged and re-opened every routed
// concern (#1314).
//
// Accepted tradeoff (#1314): because the full plan scope is always retained, a
// fix-up may now ship an edit to ANY approved-plan-scope file even if the
// reviewer did not name that file. That is fine — the plan scope was approved,
// so edits within it are authorized; it is strictly better than the silent
// no-op + burned pass + wedged run the #1162 narrowing produced.
//
// The retained surface is the inherited planScope folded with:
//   - the operator-declared net-new files (allow_create, #823), so the runner's
//     #818 created-out-of-scope gate stages them rather than failing category-B,
//   - the stage's operator-approved mid-pass scope amendments (#961 — already
//     merged into planScope upstream by mergeApprovedScopeAmendments at the call
//     sites, so this fold is defensive/idempotent),
//   - the coupled *_test.go stem-sibling of each resulting source file (#1214),
//     mirroring resolveDecomposedScopeFiles (#1083): a fix-up whose fix touches
//     only a production file (e.g. main.go) still lands the agent's sibling test
//     (main_test.go) in the same commit instead of having it stripped as
//     scope_drift and pushed to a follow-up.
//
// A created file NOT declared via allow_create (or named by an approved
// amendment) is still absent from the effective scope, so the #818
// silent-strip hole stays closed — an undeclared create still fails category-B
// at the runner's created-out-of-scope gate (#818/#825).
//
// An empty plan scope STAYS empty (a plan_missing_for_implement fix-up keeps the
// runner's git add -A fallback; we do not synthesize a scope).
func (s *Server) effectiveFixupScope(ctx context.Context, planScope []scopeFile, allowCreate, amendmentPaths []string) []scopeFile {
	if len(planScope) == 0 {
		// Empty plan scope stays empty (keeps the runner's git add -A fallback).
		return planScope
	}
	// Retain the FULL inherited plan scope and fold in the operator-declared
	// creates and approved amendments. The amendment fold is idempotent — the
	// call sites already merged approved amendments into planScope via
	// mergeApprovedScopeAmendments — but is kept defensively so this helper is
	// correct regardless of caller order.
	scoped := s.foldScopePaths(ctx, planScope, allowCreate, "fixup-allow-create")
	scoped = s.foldScopePaths(ctx, scoped, amendmentPaths, "scope-amendment")
	// Fold the coupled stem-sibling *_test.go for each source file into the scope
	// so a fix-up's "fix + test" pass lands the sibling test in the same commit
	// instead of having it stripped as scope_drift (#1214). Mirrors
	// resolveDecomposedScopeFiles (#1083) for the identical "fix and test must
	// land together" reason. foldScopePaths dedups an already-scoped sibling and
	// defaults net-new ones to operation=modify.
	scoped = s.foldScopePaths(ctx, scoped, coupledTestSiblings(scoped), "fixup-coupled-test-sibling")
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"prompt: retained full plan scope for fix-up pass",
		slog.Int("scoped_count", len(scoped)),
		slog.Int("plan_scope_count", len(planScope)),
	)
	return scoped
}

// issueGetter is the slice of githubclient.Client the prompt
// handler consumes. Defining the interface in the server package
// lets tests substitute a stub without spinning up an httptest
// fake of api.github.com — *githubclient.Client satisfies it
// in production.
type issueGetter interface {
	GetIssue(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) (*githubclient.Issue, error)
	ListIssueComments(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, number int) ([]githubclient.FetchedIssueComment, error)
}

// handleGetStagePrompt implements GET /v0/stages/{stage_id}/prompt.
//
// Auth is the same per-run signing-key signature used by the trace
// upload endpoint: the canonical message is sha256("prompt:" +
// stage_id), signed by the runner with the private half issued at
// signing-key time. Bound-to-stage scope keeps a leaked signature
// from being replayed against a different stage's prompt.
//
// Construction is server-side and pull-style (E3.12 design): the
// runner sees the constructed prompt rather than building it
// itself, so two replays of the same stage produce byte-identical
// prompts. Auditability of "what the agent was asked to do" is
// the load-bearing reason for that choice.
func (s *Server) handleGetStagePrompt(w http.ResponseWriter, r *http.Request) {
	// A nil issueGetter is tolerated since E45.45 / #3461: a GitLab-only
	// fishhawkd (no GitHub App configured) must still serve prompts. On a
	// github-family run, fillIssueContext degrades to
	// issueContextReasonForgeUnresolved instead of dereferencing nil.
	github := s.issueGetter()
	if s.cfg.SigningRepo == nil || s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "prompt_unconfigured",
			"prompt construction requires signing and run repos to be configured", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", map[string]any{"stage_id": stageID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get stage failed", map[string]any{"error": err.Error()})
		return
	}

	// A runner that comes back for an earlier attempt is told so, whatever state
	// the stage is in now. Only for an authenticated one: every other request keeps
	// the answers below.
	if n, ok := parseStageExecution(r.Header.Get(stageExecutionHeader)); ok && n != stage.Attempt() {
		if s.verifyPromptSignature(w, r, stage.RunID, stageID) {
			s.refusePrompt(w, r, stage, stageAttemptSupersededCode, promptSupersededMessage)
		}
		return
	}

	switch stage.State {
	case run.StageStateAwaitingApproval, run.StageStateAwaitingChildren,
		run.StageStateSucceeded, run.StageStateFailed, run.StageStateCancelled,
		// A merge-superseded stage is terminal (#3083): the merge made it
		// unreachable, so it must be refused a prompt rather than served one.
		run.StageStateSuperseded:
		s.writeError(w, r, http.StatusConflict, "stage_not_runnable",
			"stage is not in a runnable state",
			map[string]any{"current_state": string(stage.State), "stage_id": stageID.String()})
		return
	}

	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run for stage failed", map[string]any{"error": err.Error()})
		return
	}

	if !s.verifyPromptSignature(w, r, runRow.ID, stageID) {
		return
	}
	// Before anything below writes for the stage.
	r, ok := s.pinPromptFetch(w, r, stage)
	if !ok {
		return
	}

	// Merge-candidate verify pass (ADR-090 D3 / #4018), resolved HERE — as early
	// as the trigger is resolvable, since it needs only the run and stage ids —
	// so the runner-capability gate (#4183) runs before the liveness flip, the
	// issue fetch, the plan_missing_for_implement row and the decomposed-scope
	// branch. A live trigger fetched by a runner that does not advertise
	// capabilityMergeCandidateVerify is a STALE runner: it would ignore the
	// merge_candidate_verify_* fields and run a plain implement agent pass on the
	// re-opened stage. Build no prompt, settle the pass as not_executed and
	// answer 409, so the runner exits before any agent spawn and the head stays
	// re-triggerable. The refused fetch makes no forge call and appends no
	// issue_context_unresolved / plan_missing_for_implement row.
	//
	// A TRAIN trigger (ADR-150 D3, #5647) is checked FIRST: a runner that does
	// not advertise BOTH capabilityMergeCandidateVerify and
	// capabilityMergeCandidateTrainVerify is refused 409 capability_absent, the
	// pass is settled not_executed with runner_train_capability absent, and
	// the candidate is never re-triggered. A depth-1 trigger keeps the #4183
	// gate below byte-unchanged.
	var mergeCandidate *mergeCandidateVerifyTrigger
	if stage.Type == run.StageTypeImplement {
		mergeCandidate = s.resolveMergeCandidateVerifyTrigger(r.Context(), runRow.ID, stage.ID)
		if mergeCandidate.isTrain() && (!runnerAdvertises(r, capabilityMergeCandidateVerify) ||
			!runnerAdvertises(r, capabilityMergeCandidateTrainVerify)) {
			settled := s.refuseTrainCandidatePassToIncapableRunner(r.Context(), runRow.ID, stage.ID)
			s.writeError(w, r, http.StatusConflict, mergeCandidateReasonCapabilityAbsent,
				"this stage carries a live merge-train candidate verify pass and "+mergeCandidateTrainCapabilityAbsentDetail,
				map[string]any{
					"run_id":              runRow.ID.String(),
					"stage_id":            stage.ID.String(),
					"required_capability": capabilityMergeCandidateTrainVerify,
					"candidate_id":        mergeCandidate.CandidateID,
					"expected_head_sha":   mergeCandidate.ExpectedHeadSHA,
					"diff_base_sha":       mergeCandidate.DiffBaseSHA,
					"settled":             settled,
				})
			return
		}
		if mergeCandidate != nil && !runnerAdvertises(r, capabilityMergeCandidateVerify) {
			settled := s.refuseMergeCandidatePassToIncapableRunner(r.Context(), runRow.ID, stage.ID)
			s.writeError(w, r, http.StatusConflict, mergeCandidateReasonRunnerCapabilityMissing,
				"this stage carries a live merge-candidate verify pass and "+mergeCandidateCapabilityMissingDetail,
				map[string]any{
					"run_id":              runRow.ID.String(),
					"stage_id":            stage.ID.String(),
					"required_capability": capabilityMergeCandidateVerify,
					"expected_head_sha":   mergeCandidate.ExpectedHeadSHA,
					"settled":             settled,
				})
			return
		}
	}

	// Per-stage environment version skew (ADR-115 / #4019), resolved HERE for
	// the same reason as the merge-candidate arms above: before the liveness
	// flip, the issue fetch and every prompt-construction row. A runner that
	// does not advertise capabilityStageEnvironment cannot decode
	// acceptance_stage_environment: it would provision the opted-in stage at
	// the declared fixed port, without a port block and without the host
	// preview-target slot the opt-in forbids it to declare (R3), so two such
	// stages could collide on one target. Fail the stage category C (reason
	// leading with stage_environment_capability_missing), walk the run on, and
	// answer 409 with no prompt, so the runner exits pre-spawn and the stage
	// fails closed whatever the runner kind. The SPA's /prompt-render is never
	// a runner and carries no such gate.
	if stage.Type == run.StageTypeAcceptance {
		if acceptanceStageEnvironmentFromSpec(runRow) && !runnerAdvertises(r, capabilityStageEnvironment) {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "acceptance_stage_environment_runner_capability_missing",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("required_capability", capabilityStageEnvironment))
			failed := s.failStageEnvironmentIncapableRunner(r, runRow.ID, stage.ID)
			s.writeError(w, r, http.StatusConflict, stageEnvironmentReasonCapabilityMissing,
				stageEnvironmentCapabilityMissingDetail,
				map[string]any{
					"run_id":              runRow.ID.String(),
					"stage_id":            stage.ID.String(),
					"required_capability": capabilityStageEnvironment,
					"failed":              failed,
				})
			return
		}
	}

	// Spec-declared acceptance provisioner (ADR-160 D7 then D3, #5989),
	// resolved HERE for the same reason as the stage-environment arm above:
	// before the liveness flip, the issue fetch and every prompt-construction
	// row. A target.provision stage fetched by a runner without the
	// spec-provisioner capability, or for an unentitled repository, fails
	// category C and is answered 409 with no prompt, so it is never served
	// as undeclared.
	if s.refuseAcceptanceProvision(w, r, runRow, stage) {
		return
	}

	// Liveness flip (#1924): a valid signature proves a runner holding
	// THIS run's signing key is fetching THIS stage's prompt, and that
	// fetch lands within seconds of spawn — so it is the earliest
	// authenticated proof a runner is alive. Flip a 'dispatched' stage to
	// 'running' now, before prompt construction, giving runner_kind:local
	// the real-time dispatched→running signal it otherwise lacks until
	// trace upload at settle. Best-effort: a flip failure logs and never
	// blocks the prompt response.
	s.markStageRunningOnPromptFetch(r.Context(), stage)
	if s.refuseOvertakenPrompt(w, r, stage) {
		return
	}

	// Build the trigger context. For issue-style triggers the issue
	// context comes from the run's cached snapshot when present, else a
	// forge fetch at request time (fillIssueContext's ladder). A PLAN stage
	// of a credentialed run re-reads the live issue even over a cached
	// snapshot (#5219), so a late steer reaches the planner — two forge
	// calls per fetch, which is acceptable. If the issue can't be fetched
	// (e.g., deleted, App lacks access) we still return a prompt rather
	// than failing — the agent will work without it, or with the cached
	// snapshot.
	trigger := prompt.Trigger{
		Source: string(runRow.TriggerSource),
		Repo:   runRow.Repo,
	}
	// crewDeliveries is resolved inside the plan-type guard below and recorded
	// only after the build succeeds; for every other stage type it stays empty.
	var crewDeliveries crewDelivery
	if runRow.TriggerRef != nil {
		if number, ok := parseIssueRef(*runRow.TriggerRef); ok {
			trigger.IssueNumber = number
			// Plan-stage refresh (#5219): a credentialed run's PLAN prompt renders
			// the live issue from an in-memory copy of the row (promptRun), so a
			// late steer reaches the planner; runRow and runs.issue_context are
			// never rewritten. Every other runRow use below stays on the persisted
			// row. The signed fetch records the rendered digest (and a drift row
			// when the live content differs from the cache).
			refresh := s.refreshPlanIssueContext(r.Context(), github, runRow, stage.Type, number)
			promptRun := refresh.run
			s.recordPlanPromptRefresh(r.Context(), runRow, stage.ID, number, refresh)
			if s.refuseOvertakenPrompt(w, r, stage) {
				return
			}
			if reason := s.fillIssueContext(r.Context(), github, promptRun, number, &trigger); reason != "" {
				s.emitIssueContextUnresolved(r.Context(), promptRun, stage.ID, number, runForge(promptRun), reason)
			}
		}
	}
	// Plan-as-contract (#223): for implement stages, the approved
	// plan is the binding instruction. Look up the run's
	// plan-stage's most-recent standard_v1 artifact and feed it
	// into the prompt builder. Missing plan → fall back to the
	// issue-only template and emit `plan_missing_for_implement` so
	// the audit log captures the gap.
	var scopeFiles []scopeFile
	var bindingAssertions []bindingAssertion
	var counterfactuals []counterfactualSpec
	var scopeExemptions []scopeExemption
	var fixup bool
	var fixupBranch string
	var fixupExpectedHeadSHA string
	var fixupPolicyIncrement bool
	var fixupApplyPatches []fixupApplyPatch
	var conflictResolution *conflictResolutionTrigger
	if stage.Type == run.StageTypeImplement {
		// Run/stage ids for the implement prompt's scope self-exempt sidecar
		// path (#1153). Populated only on the implement path; plan/review
		// triggers leave them empty so buildImplement omits the section.
		trigger.ImplementRunID = runRow.ID.String()
		trigger.ImplementStageID = stage.ID.String()
		approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), runRow.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"load approved plan failed", map[string]any{"error": err.Error()})
			return
		}
		if approvedPlan == nil {
			s.emitPlanMissingForImplement(r.Context(), runRow.ID, stage.ID)
		}
		trigger.ApprovedPlan = approvedPlan
		if approvedPlan != nil {
			budgetSecs := s.resolveAgentTimeout(r.Context(), runRow, run.StageTypeImplement)
			trigger.PredictionContext = &prompt.PredictionContext{
				PredictedMinutes:    approvedPlan.PredictedRuntimeMinutes,
				PredictedConfidence: string(approvedPlan.PredictedRuntimeConfidence),
				StageBudgetMinutes:  budgetSecs / 60,
			}
		}
		scopeFiles = scopeFilesFromPlan(approvedPlan)
		// Recovery/retry child re-executing a parent's APPROVED plan (#2027 case
		// 1): scopeFilesFromPlan enumerates ONLY the top-level scope.files, so a
		// path declared only in the parent plan's decomposition sub_plans is
		// dropped. A plan-stage-less recovery child carries no DecomposedFrom, so
		// the requireDecomposedScope per-slice narrowing below never resolves it —
		// the slice-only path would never reach the child's implement prompt.
		// Resolve the FULL declared scope (top-level unioned with every sub_plan
		// slice, operations preserved) for that shape only, so normal implements,
		// genuine decomposition slices, and fix-ups stay byte-identical.
		if approvedPlan != nil && s.isPlanStagelessRecoveryChild(r.Context(), runRow) {
			scopeFiles = scopeFilesFromApprovedPlanFull(approvedPlan)
		}
		// Decomposition fan-out (#676, fail-loud #1721): a genuine fan-out slice
		// child carries DecomposedFrom and narrows its scope to its own sub-plan
		// slice, linked by the SliceIndex the orchestrator stamps on every
		// fan-out child. A fan-out child whose slice scope cannot be resolved —
		// no linked sub-plan (INCLUDING a loaded plan whose Decomposition is nil,
		// via matchDecomposedSubPlan's nil-plan degrade), a NIL SliceIndex against
		// a decomposed plan, an unmatched/out-of-range index, or a matched slice
		// with empty scope — FAILS CLOSED (409 decomposed_scope_unresolved) rather
		// than silently inheriting the parent's full scope — the #1669 regression
		// that reopened when campaign-minted parents fanned out children with a
		// nil IssueContext.
		//
		// The guard fires for a decomposed child that either claims a slice
		// (SliceIndex != nil) OR resolves to a plan that actually carries a
		// Decomposition to narrow to. It deliberately does NOT require
		// approvedPlan.Decomposition to be non-nil once a SliceIndex is present
		// (a slice child whose loaded plan carries no decomposition has nothing
		// legitimate to narrow to → still fails closed). But a decomposed child
		// with a NIL SliceIndex AND a resolved plan with no Decomposition is not a
		// fan-out slice at all — it is a standalone child with its own top-level
		// plan — so it keeps that plan's scope rather than failing closed. A
		// missing plan is handled above (emitPlanMissingForImplement).
		// Non-decomposed runs are untouched.
		if runRow.DecomposedFrom != nil && approvedPlan != nil &&
			(runRow.SliceIndex != nil || approvedPlan.Decomposition != nil) {
			childScope, childConstraint, scopeErr := s.requireDecomposedScope(r.Context(), runRow, approvedPlan)
			if errors.Is(scopeErr, errApprovalScopeUnreadable) {
				s.writeScopeApprovalUnreadable(w, r, runRow.ID, scopeErr)
				return
			}
			if scopeErr != nil {
				s.writeDecomposedScopeUnresolved(w, r, scopeErr)
				return
			}
			scopeFiles = childScope
			trigger.ScopeConstraint = childConstraint
		}
		trigger.ApprovalConditions = s.resolveApprovalConditions(r.Context(), runRow)
		// Part D (#1229): a recovery run's resume_run reason rides the existing
		// #558 binding-conditions channel so the operator's steer at recovery
		// reaches the agent. No-op (byte-identical conditions) on every
		// non-recovery run — loadRecoveryResumeReason returns nil without a
		// plan_reused_from entry.
		trigger.ApprovalConditions = appendRecoveryResumeReason(
			trigger.ApprovalConditions, s.loadRecoveryResumeReason(r.Context(), runRow.ID))
		// Binding-assertion declaration (#1171): echo the operator's declared
		// assertions on the implement prompt-response so the runner can decode
		// and evaluate them post-implement (slice 2). Only when an approved
		// plan exists — a plan_missing_for_implement fallback carries no
		// declaration. Resolved across the decomposition fan-out boundary so
		// children inherit the parent's assertions exactly as they inherit
		// add_scope_files / ApprovalConditions.
		// Runner-executed counterfactuals (E85.3 / #4143): echo the approved
		// plan's entries for the runner's post-verify counterfactual phase.
		// Never on a decomposition child or a merge-candidate verify-only pass
		// (mergeCandidate is resolved at the capability gate above).
		counterfactuals = counterfactualSpecsForPrompt(approvedPlan, runRow, mergeCandidate)
		if approvedPlan != nil {
			bindingAssertions = s.resolveApprovalBindingAssertions(r.Context(), runRow)
			// Operator scope exemptions (#1229): echo the recovery run's
			// exempt_scope_files so the runner's #1151 shortfall gate subtracts
			// each operator-justified-unchanged declared path. Read from the
			// run's OWN plan_reused_from entry — nil on every non-recovery run.
			scopeExemptions = s.resolveRecoveryScopeExemptions(r.Context(), runRow.ID)
		}
		// Fold the authoritative add_scope_files paths a reviewer named at
		// approval time into the effective scope set (#824). This structured
		// param is the SOLE source of approve-time scope.files additions: it
		// stages directories, extensionless/repo-root files, and
		// described-not-spelled paths a regex scrape cannot reach. The #730
		// approve-reason PROSE fold was removed (#1225) — repo-relative tokens
		// scraped out of the operator's free-text reason/comment no longer
		// mutate scope, so an explanatory path in the reason can never be
		// folded as an unsatisfiable required-to-touch entry (the E24.4/#1144
		// category-B burn). ApprovalConditions are still injected as #558
		// binding instructions; only the scope-mutation consumption is gone.
		// No-op on an empty scope (keeps the runner's git add -A fallback).
		// The add read is strict (#6192 D92): a failed read refuses the prompt
		// (503 scope_approval_unreadable) rather than serve a scope missing the
		// additions, which the removal's would-empty guard below can turn into a
		// WIDER serve than a later successful clearance read reports.
		approvalAdds, err := s.resolveApprovalAddScopeFilesStrict(r.Context(), runRow)
		if err != nil {
			s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
			return
		}
		scopeFiles = s.mergeStructuredScopeFiles(r.Context(), scopeFiles, approvalAdds)
		// Surface the operator's approval-time add_scope_files additions AND the
		// stage's approved mid-stage scope amendments in the implement prompt TEXT
		// (#1406 / #2095 gap #2). The folds above already put both channels in the
		// ENFORCED scope, but writeApprovedPlan renders only the immutable plan
		// artifact's scope.files, so a defensive agent reads the shown scope,
		// concludes the added/amended paths are out of scope, and files a redundant
		// mid-stage amendment for paths already folded (run 6434aae9; the #2095
		// retry_stage incident where a re-run agent re-filed an already-approved
		// amendment, burning its last slot). shownScopeFilesForPrompt unions the
		// SAME add_scope_files source amendedScopeFilesForReview uses with the
		// CURRENT stage's approved amendments (resolveApprovedScopeAmendments — the
		// same a.StageID == stageID filter the enforced fold below applies), so the
		// shown set is a SUBSET of the enforced permission for this stage (never a
		// superset → no category-B). It returns nil for a nil/empty-scope plan and
		// excludes paths already in raw scope.files, so a run with no operator
		// additions leaves trigger.AmendedScopeFiles nil and the prompt
		// byte-identical (audit prompt-hash replay stability). The REVIEW surface
		// keeps using amendedScopeFilesForReview (amendments excluded) unchanged.
		trigger.AmendedScopeFiles = s.shownScopeFilesForPrompt(r.Context(), runRow, approvedPlan, stage.ID)
		// Fold the operator-approved mid-stage scope amendment paths (#961)
		// into the effective scope so a stage restart or fix-up prompt
		// carries the amended scope. No-op on an empty scope (keeps the
		// runner's git add -A fallback).
		scopeFiles = s.mergeApprovedScopeAmendments(r.Context(), scopeFiles, runRow.ID, stage.ID)
		// Subtract the operator's gate-time remove_scope_files (#1726) AFTER
		// the add fold, the approved-amendment fold, and (for decomposed
		// children) the per-slice narrowing above — so the removal covers
		// top-level, decomposed per-slice, and fix-up scopes uniformly (a
		// decomposed parent's fix-up union, folded later, re-applies it — #4338).
		// The runner reads cfg.scopeFiles solely from this ScopeFiles, so a removed
		// path is honored by every runner gate with no runner change. Resolved
		// across the decomposition fan-out boundary so removals reach
		// implement-only decomposed and recovery children. No-op on an empty
		// removal set (audit prompt-hash replay stability).
		// A failed removal read REFUSES the prompt (#6192 H1, D92: 503
		// scope_approval_unreadable) rather than serve the removal unsubtracted; a
		// genuinely absent removal is an empty one.
		removedScopeFiles, err := s.resolveApprovalRemoveScopeFilesStrict(r.Context(), runRow)
		if err != nil {
			s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
			return
		}
		scopeFiles = s.subtractScopePaths(r.Context(), scopeFiles, removedScopeFiles, "approval-remove-scope-files")
		trigger.RemovedScopeFiles = removedScopeFiles
		// Fix-up pass (#762): when the operator routed implement-review
		// concerns back to this stage, deliver them as binding instructions
		// (reusing #558's framing) and RETAIN the FULL approved plan scope as the
		// effective fix-up scope (#1314) — the inherited plan scope.files, plus
		// the operator-declared net-new files (#823), the stage's approved
		// mid-pass scope amendments (#961), and coupled test siblings (#1214).
		// On a decomposed PARENT it also retains the decomposed-parent union
		// (#4338, decomposedParentFixupScope): every sub_plan's declared scope,
		// every slice's add_scope_files_to_slice grant and every child's approved
		// amendment, folded BEFORE effectiveFixupScope so its coupled-test fold
		// covers them. The union is gated on isDecomposedParentRun, the predicate
		// fixupBranchForRun uses for the consolidated branch and the local
		// fixupPolicyIncrement flag below is assigned from (#4391).
		// This reverses the #1162 concern-surface narrowing, which silently
		// collapsed the scope to ~1 file and drift-excluded the agent's in-plan
		// edits whenever a concern carried only prose and an amendment was
		// present. An undeclared create still fails category-B at the runner's
		// #818 gate. No-op for a normal (non-fix-up) implement dispatch.
		// Conflict-resolution pass (#3202). Resolved BEFORE the fix-up block:
		// a live trigger makes this dispatch a conflict-resolution pass, and
		// the runner routes on it ahead of every implement/fix-up path. The
		// resolver returns nil for a CONSUMED trigger — one a later
		// stage_conflict_resolution_failed (refused) or conflict_resolution_
		// pushed (succeeded) entry spent — so an ordinary fix-up that follows
		// EITHER terminal outcome is served conflict_resolution=false and takes
		// the unchanged fix-up path.
		// Merge-candidate verify pass (ADR-090 D3 / #4018). Resolved FIRST (at
		// the capability gate above) and EXCLUSIVE: a live trigger makes this
		// dispatch a verify-only pass, so neither the conflict-resolution
		// instruction nor the fix-up concern block is served beside it — the pass
		// must never be handed an instruction to edit, commit or push. The
		// resolver returns nil for a CONSUMED trigger (a later
		// merge_candidate_verified row), so an ordinary fix-up that follows the
		// pass takes the unchanged fix-up path.
		if mergeCandidate == nil {
			conflictResolution = s.resolveConflictResolutionTrigger(r.Context(), runRow.ID, stage.ID)
		}
		if rendered := s.resolveFixupConcerns(r.Context(), runRow.ID, stage.ID); mergeCandidate == nil && len(rendered) > 0 {
			// The decomposed-parent union reads its slice grants strictly
			// (#6192 D96): a failed read REFUSES before this serve writes the
			// obligations anchor below, rather than serve a union composed from
			// a row whose stage lookup failed.
			parentScope, err := s.decomposedParentFixupScope(r.Context(), runRow, approvedPlan, scopeFiles, removedScopeFiles)
			if err != nil {
				s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
				return
			}
			trigger.FixupConcerns = rendered
			// Routed reporting obligations (#2737) ride the same trigger, derived
			// from the SAME newest stage-bound trigger entry — and this serve PINS
			// that entry by audit Sequence so the implement review joins against
			// the exact entry the agent's prompt named, not against whatever is
			// newest when the review runs.
			obligations, triggerSeq := s.resolveFixupReportObligations(r.Context(), runRow.ID, stage.ID, 0)
			trigger.FixupReportObligations = fixupReportObligationsForPrompt(obligations)
			s.recordFixupReportObligationsDeclared(r.Context(), runRow.ID, stage.ID, triggerSeq, obligations)
			scopeFiles = s.effectiveFixupScope(r.Context(), parentScope,
				s.resolveFixupAllowCreate(r.Context(), runRow.ID, stage.ID),
				s.resolveApprovedScopeAmendments(r.Context(), runRow.ID, stage.ID))
			// Inject the prior implement commit's diff (#1163) so the slim
			// fix-up prompt shows the agent the change it is amending. Sourced
			// from the stage's newest redacted trace bundle (repo code only).
			trigger.FixupPriorDiff, trigger.FixupPriorDiffFiles = s.resolveFixupPriorDiff(r.Context(), runRow.ID, stage.ID)
			// The failed merge-candidate pass this fix-up answers (E86.8 /
			// #4250): its recorded evidence, rendered enveloped as untrusted
			// verify output. Nil (no section) when the fix-up answers none.
			trigger.MergeCandidateFailure = s.resolveMergeCandidateFixupEvidence(r.Context(), runRow.ID, stage.ID)
			// Emit the fix-up routing flag (#784): point the runner at the
			// stage's existing PR branch so it takes the RebaseFromRemote
			// same-branch path instead of `checkout -b <existing branch>`.
			fixup = true
			fixupBranch = s.fixupBranchForRun(r.Context(), runRow, stage)
			// A decomposed parent's fix-up measures its policy diff against the
			// consolidated tip it checks out, not the base branch (#4391), so the
			// cumulative fan-out cannot fail the fix-up's max_files_changed.
			fixupPolicyIncrement = s.isDecomposedParentRun(r.Context(), runRow)
			// Advertise the run's recorded head so the runner can verify the
			// fetched PR-branch tip before invoking the agent (#967).
			fixupExpectedHeadSHA = s.resolveFixupExpectedHeadSHA(r.Context(), runRow.ID, stage.ID)
			// Near-deterministic apply-list (#1165): serve the routed concerns'
			// suggested_patches ONLY when every routed concern carries one, so the
			// runner can git-apply them instead of spawning the agent. nil (the
			// agent path) when any concern lacks a patch.
			fixupApplyPatches = s.resolveFixupApplyPatches(r.Context(), runRow.ID, stage.ID)
		}
	}

	// Acceptance stage (E31.6 / #1534): the independent validator judges the
	// running instance against the approved plan's acceptance criteria. Feed the
	// approved plan (the criteria source) and the target-instance URL seam.
	// Unlike the implement branch, do NOT attach ScopeFiles / BindingAssertions
	// / diff-adjacent fields — the diff is deliberately withheld for
	// independence (ADR-049 decision #4). resolveAcceptanceTargetURL returns the
	// empty string until E31.4/#1532's egress-allowance grammar lands, and
	// buildAcceptance then renders an explicit not-declared line.
	if stage.Type == run.StageTypeAcceptance {
		// Run/stage ids for the acceptance prompt's run/stage-keyed verdict
		// file-fallback path (#1780). Populated only on the acceptance path so
		// acceptanceVerdictPathForTrigger names the SAME keyed path the runner
		// reads first; other prompts leave them empty and fall back to the
		// legacy fixed path, staying byte-identical.
		trigger.AcceptanceRunID = runRow.ID.String()
		trigger.AcceptanceStageID = stage.ID.String()
		approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), runRow.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"load approved plan failed", map[string]any{"error": err.Error()})
			return
		}
		trigger.ApprovedPlan = approvedPlan
		trigger.TargetInstanceURL = s.resolveAcceptanceTargetURL(r.Context(), runRow)
		// Contested context + effective criteria (#2581). The binding approval
		// conditions ride the SAME resolver the implement path uses (nil when the
		// operator approved with no reason, leaving the prompt byte-identical),
		// alongside the paths the operator dropped from scope at that gate. The
		// criteria set comes from the single resolveEffectiveAcceptanceCriteria
		// seam; it FAILS OPEN (both fields nil -> the FULL plan criteria set
		// renders), so a degraded audit read can never silence a criterion.
		trigger.ApprovalConditions = s.resolveApprovalConditions(r.Context(), runRow)
		trigger.AcceptanceDroppedScopePaths = s.loadApprovalRemoveScopeFilesFailOpen(r.Context(), runRow.ID)
		trigger.AcceptanceCriteriaEffective, trigger.AcceptanceCriteriaRetired, trigger.AcceptanceCriteriaOperatorAdded =
			s.resolveAcceptancePromptCriteria(r.Context(), runRow.ID, approvedPlan)
	}

	// Decompose-required hint: when the run's last plan approval was
	// rejected with --decompose, tell the agent it must populate
	// decomposition.sub_plans in the next plan attempt.
	if stage.Type == run.StageTypePlan {
		// Run/stage-keyed plan handoff path (#4067): every plan-typed render
		// (plan, clarification park, grooming/upkeep/comms propose) names
		// prompt.PlanArtifactPath(run, stage) instead of the shared fixed path
		// concurrent plan stages used to collide on. Set on BOTH prompt handlers
		// so the signed prompt and the render preview stay byte-identical.
		trigger.PlanRunID = runRow.ID.String()
		trigger.PlanStageID = stage.ID.String()
		if s.loadLastDecomposeRejectionReason(r.Context(), runRow.ID) {
			trigger.DecomposeRequired = true
		}
		if hint, err := s.resolveCalibrationHint(r.Context(), runRow.WorkflowID); err != nil {
			slog.WarnContext(r.Context(), "calibration hint resolution failed", "error", err)
		} else {
			trigger.CalibrationHint = hint
		}
		// Surface-coupling sibling map (#763/#1797): thread the static
		// surface-sweep registry into the plan prompt's Coupling-discovery
		// checklist so the planner scopes (or justifies) lockstep siblings at
		// first emission instead of the plan gate burning a review round on a
		// deterministic miss. surfacePatterns is the single source of truth; the
		// accessor is a pure projection. Set on BOTH prompt handlers so the
		// signed prompt and the render preview stay byte-identical.
		trigger.SurfaceCouplingPatterns = surfaceCouplingPatternsForPrompt()
		// Generated-surface derivative map + restoration (#3437): thread the
		// generated_surface rule-table projection (first-shot prevention) and,
		// after a refusal, the binding restoration section. Set on BOTH prompt
		// handlers so the signed prompt and the render preview stay byte-identical.
		trigger.GeneratedSurfaceRelations = generatedSurfaceRelationsForPrompt()
		trigger.GeneratedSurfaceRestoration = s.loadGeneratedSurfaceRestoration(r.Context(), runRow.ID, stage.ID)
		// Deferred crew delivery (E77.7 / #3741) + consult fold-in (E77.5 /
		// #3739). The OPEN findings/notices addressed to the planner go FIRST
		// on purpose: writeUntrustedCrewMessages' block cap drops from the
		// FRONT, so under byte pressure the advisory deliveries (still open,
		// re-offered next stage, visible on the gate view) are elided before the
		// stage's OWN answered consults, which it cannot re-obtain once its
		// consult budget is spent. Resolved identically on BOTH prompt handlers
		// so the signed prompt and the render preview stay byte-identical;
		// ONLY this signed handler records the delivery (after the build).
		crewDeliveries = s.resolveDeliverableCrewMessages(r.Context(), runRow.ID, stage.ID, stage.Type)
		trigger.CrewMessages = append(crewDeliveries.Messages, s.resolveAnsweredCrewConsults(r.Context(), runRow.ID, stage.ID)...)
		// Captain's rulings on escalated disagreements (E77.6 / #3740): a DECIDED
		// escalation becomes binding plan text; an open one folds in nothing. Set
		// on BOTH prompt handlers so the signed prompt and the render preview stay
		// byte-identical.
		trigger.CrewEscalationRulings = s.resolveDecidedCrewEscalations(r.Context(), runRow.ID)
		if runRow.TriggerRef != nil {
			// #2680: thread BOTH the feedback text and the rejecting run's id
			// so buildPlan's truncation marker can name a concrete retrieval
			// pointer. Set on BOTH prompt handlers so the signed prompt and the
			// render preview stay byte-identical.
			feedback, priorRunID := s.loadPriorRejectionFeedback(r.Context(), runRow.Repo, *runRow.TriggerRef, runRow.ID)
			trigger.PriorRejectionFeedback = feedback
			if priorRunID != uuid.Nil {
				trigger.PriorRejectionFeedbackRunID = priorRunID.String()
			}
		}
		trigger.PriorSchemaValidationError = s.loadPriorSchemaValidationError(r.Context(), runRow.ID)
		// Clarification answers (#1088): on resume after an awaiting_input
		// park, the operator's answers to the parked clarification_request
		// ride the binding-conditions channel (t.ApprovalConditions) so the
		// existing "Clarification answers (binding ...)" section renders. A
		// dedicated clarification_answered channel, NOT the implement-stage
		// approval_submitted one — a parked plan stage is not yet approved.
		// nil on a normal first-pass plan (no answers recorded).
		trigger.ApprovalConditions = s.loadClarificationAnswers(r.Context(), runRow.ID)
		// Revision constraint (#1099): on a plan-gate `revise` re-open, the
		// operator's binding design constraint rides a DEDICATED plan_revised
		// channel (not the approval/clarification one) and the prior plan is
		// carried as the revision base. First-pass plan dispatch records no
		// plan_revised entry, so RevisionConstraint stays nil and the base is
		// not loaded — normal plans are byte-unchanged.
		trigger.RevisionConstraint = s.loadRevisionConstraint(r.Context(), runRow.ID)
		if trigger.RevisionConstraint != nil {
			trigger.RevisionBasePlan = s.loadRevisionBasePlan(r.Context(), runRow.ID)
		}
		// Scope carry-forward + restoration (#2516): thread the ENUMERATED
		// carry-forward path set (and, after a refusal, the dropped-path
		// restoration notice) as their own channels. The revision base above
		// now rides WHOLE under prompt.MaxRevisionBasePlanBytes and, above that
		// cap, as a step-complete digest (#3087) — it is no longer cut at 4000
		// bytes. This list is authoritative for an INDEPENDENT reason, not as a
		// workaround for a truncated blob: it is derived from the newest
		// plan_scope_retry entry, which on a corrective re-dispatch is NOT the
		// newest plan artifact. Best-effort:
		// both stay nil when nothing is recorded, keeping first-pass plan
		// prompts byte-unchanged. Set on BOTH prompt handlers so the signed
		// prompt and the render preview stay byte-identical.
		trigger.RevisionBaseScopeFiles, trigger.ScopeRestoration =
			s.loadScopeCarryForward(r.Context(), runRow.ID, stage.ID)
		// File-count constraint (#2053): resolve the implement-stage
		// max_files_changed cap from the workflow spec and inject it into the
		// plan prompt as a hard planning constraint. resolveImplementConstraints
		// fails open (ok=false, zero Constraints) when the spec is absent,
		// unparseable, or has no implement stage, so MaxFilesChanged stays 0 and
		// buildPlan omits the block — keeping the prompt byte-unchanged for
		// uncapped workflows. Set on BOTH prompt handlers so the signed prompt
		// and the render preview stay byte-identical.
		if constraints, _, ok := s.resolveImplementConstraints(r.Context(), runRow); ok {
			trigger.MaxFilesChanged = constraints.MaxFilesChanged
		}
		// Implement-stage executor scoping (#6132): thread the implement
		// stage's reuse-resolved executor.agent (and optional executor.model)
		// into the plan prompt so `### Model recommendation` steers non-Claude
		// workflows away from Claude model IDs. Set on BOTH prompt handlers so
		// the signed prompt and the render preview stay byte-identical.
		trigger.ImplementExecutorAgent = specImplementExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID)
		trigger.ImplementExecutorModel = specImplementExecutorModel(runRow.WorkflowSpec, runRow.WorkflowID)
	}

	trigger.PlanStageTimeout = time.Duration(s.resolveAgentTimeout(r.Context(), runRow, run.StageTypePlan)) * time.Second
	trigger.ImplementStageTimeout = time.Duration(s.resolveAgentTimeout(r.Context(), runRow, run.StageTypeImplement)) * time.Second

	// Repo-authored document injection (E55.1 / #2242). Resolved here, AFTER
	// both trigger-construction branches above, so every stage type this
	// handler serves (plan, implement, and both reviews) gets the same
	// treatment from one call. Fails the request CLOSED: serving a prompt
	// whose declared governance document silently went missing is the failure
	// this mechanism exists to prevent. Inert (nil, nil) until a consumer
	// declares a document, keeping today's prompts byte-identical.
	injected, err := s.resolveInjectedDocuments(r.Context(), runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "document_injection_failed",
			"resolve declared repo document failed", charterAwareInjectionErrorDetails(err))
		return
	}
	// Charter fail-closed layer L2 (E54.2 / #2234). Runs AFTER resolution and
	// BEFORE prompt.Build: a backlog-grooming propose stage must never serve a
	// prompt that carries no document resolved from the declared charter path.
	// It is deliberately independent of the declaration seam above — a
	// deployment that never wired DocumentDeclarations is exactly the
	// configuration in which L1 cannot run, and it is still refused here.
	// Every non-grooming stage returns nil from the first line of the check,
	// so this adds nothing to any other prompt. BOTH prompt handlers run L1+L2
	// (E54.12 / #2804): the /prompt-render preview runs this same sequence and
	// differs ONLY in that its L1 wrapper suppresses attribution, so the two
	// endpoints agree on the rendered bytes and on every refusal.
	// assertCharterInjected is BOTH the fail-closed check AND the sole producer
	// of the prompt layer's grooming determination (E54.28 / #2834): it returns
	// a non-nil *prompt.GroomingContext for a grooming propose stage and (nil,
	// nil) for every other stage. Threading that value straight into prompt.Build
	// is what makes the two layers agree — there is exactly one determination per
	// served prompt.
	groomingCtx, err := s.assertCharterInjected(r.Context(), runRow, stage, injected)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "document_injection_failed",
			"required charter document was not injected", charterAwareInjectionErrorDetails(err))
		return
	}
	trigger.InjectedDocuments = injected
	trigger.Grooming = groomingCtx
	// Upkeep scan evidence (#3922): a plan stage declaring `produces:
	// upkeep_report` is forked to the upkeep scan prompt with the
	// server-gathered pin-drift and flake facts. nil for every other stage, so
	// every other prompt is unchanged. /prompt-render runs this same call;
	// both are served through the per-(run, stage) scan cache
	// (upkeepScanCacheTTL), so within the TTL they share one gather and agree.
	// A cache miss or an expired entry still re-gathers, so the preview can
	// differ from this serve when a run lands or the gather budget expires
	// between the two gathers.
	upkeepCtx, err := s.resolveUpkeepScanContext(r.Context(), runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"resolve the stage's upkeep_report declaration failed", map[string]any{"error": err.Error()})
		return
	}
	trigger.Upkeep = upkeepCtx
	// Comms scan gather (E81.5 / #4014): a plan stage declaring `produces:
	// comms_report` is served the server-gathered user reports. /prompt-render
	// runs this same call through the same per-(run, stage) gather cache
	// (commsScanCacheTTL), so the two agree within the TTL and refuse
	// identically (422 comms_charter_refused).
	gathered, ok := s.applyCommsScan(w, r, runRow, stage, &trigger)
	if !ok {
		return
	}

	// Run-context verify rule (#5148): resolved before Build so the implement
	// prompt states whether a runner gate runs after the agent. A
	// conflict-resolution pass is forced to the fail-closed arm because its
	// runner path runs no project verify.
	verifyCmd, verifyTimeoutSecs, verifyMaxIterations := s.resolveVerifyConfig(r.Context(), runRow, stage.Type)
	trigger.VerifyGateConfigured = verifyGateConfigured(verifyCmd) && conflictResolution == nil
	text, err := prompt.Build(string(stage.Type), trigger)
	if err != nil {
		s.writePromptBuildError(w, r, string(stage.Type), err)
		return
	}
	// Record what this SIGNED serve showed (#4014) only once the prompt carrying
	// it has built: one comms_scan_gathered row per distinct gather digest.
	// Phases 5 and 7 bind to that row, so a prompt whose gather cannot be
	// recorded is not served — the runner's 5xx loop retries it. /prompt-render
	// never records: a preview is not a serve.
	if gathered != nil {
		if _, _, err := s.recordCommsScanGathered(r.Context(), runRow.ID, stage.ID, gathered.payloadFor(stage)); err != nil {
			if s.refuseOvertakenPrompt(w, r, stage) {
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"record the comms scan gather failed", map[string]any{"error": err.Error()})
			return
		}
	}
	// Record the deferred crew delivery (E77.7 / #3741) only once the prompt
	// carrying it has actually built — the signed serve IS the delivery.
	s.recordCrewMessagesDelivered(r.Context(), runRow.ID, stage.ID, stage.Type, string(stage.Type), crewDeliveries.Sequences)
	if s.refuseOvertakenPrompt(w, r, stage) {
		return
	}

	hash := signing.ComputeMessage([]byte(text))
	commitAuthorName, commitAuthorEmail := s.resolveAppBotIdentity(r.Context())
	resp := promptResponse{
		StageID:              stageID.String(),
		StageType:            string(stage.Type),
		Prompt:               text,
		PromptHash:           hex.EncodeToString(hash),
		AgentTimeoutSeconds:  s.resolveAgentTimeout(r.Context(), runRow, stage.Type),
		VerifyCommand:        verifyCmd,
		VerifyTimeoutSeconds: verifyTimeoutSecs,
		VerifyMaxIterations:  verifyMaxIterations,
		VerifyScopedPrepass:  s.resolveVerifyScopedPrepass(r.Context(), runRow, stage.Type),
		ForgeWrites:          s.forgeWritesPolicy(),
		DiffCoverage:         s.resolveDiffCoverageConfig(r.Context(), runRow, stage.Type),
		GateContainer:        s.resolveGateContainerConfig(r.Context(), runRow, stage),
		SliceGate:            s.resolveSliceGateConfig(r.Context(), runRow, stage, fixup, mergeCandidate),
		MinRunnerVersion:     version.MinRunnerVersion,
		AgentVersionRange:    s.resolveExecutorAgentVersionRange(r.Context(), runRow, stage.Type),
		AgentSelfRetry:       s.resolveAgentSelfRetryForStage(r.Context(), runRow, stage.Type),
		MaxRetriesSnapshot:   runRow.MaxRetriesSnapshot,
		RetryAttempt:         runRow.RetryAttempt,
		StageAttempt:         run.StageAttemptToken(stage.DispatchedAt),
		StageExecution:       stage.Attempt(),
		ScopeFiles:           scopeFiles,
		BindingAssertions:    bindingAssertions,
		Counterfactuals:      counterfactuals,
		ScopeExemptions:      scopeExemptions,
		CommitAuthorName:     commitAuthorName,
		CommitAuthorEmail:    commitAuthorEmail,
		Fixup:                fixup,
		FixupBranch:          fixupBranch,
		FixupExpectedHeadSHA: fixupExpectedHeadSHA,
		FixupPolicyIncrement: fixupPolicyIncrement,
		FixupApplyPatches:    fixupApplyPatches,
		PlanRevision:         planRevisionDispatch(trigger.RevisionConstraint),
	}
	// Conflict-resolution instruction (#3202). Served as a UNIT: the resolver
	// already refused a half-populated trigger, so a non-nil value here carries
	// all three anchors and the runner can route on the flag alone.
	if conflictResolution != nil {
		resp.ConflictResolution = true
		resp.ConflictResolutionSummary = true
		resp.ConflictResolutionBranch = conflictResolution.Branch
		resp.ConflictResolutionBaseRef = conflictResolution.BaseRef
		resp.ConflictResolutionExpectedHeadSHA = conflictResolution.ExpectedHeadSHA
	}
	// Merge-candidate verify instruction (ADR-090 D3). Served as a UNIT for
	// the same reason: the resolver refused a half-populated trigger.
	if mergeCandidate != nil {
		resp.MergeCandidateVerify = true
		resp.MergeCandidateVerifyBranch = mergeCandidate.Branch
		resp.MergeCandidateVerifyExpectedHeadSHA = mergeCandidate.ExpectedHeadSHA
		resp.MergeCandidateVerifyCause = mergeCandidate.Cause
		// ADR-150 D3 (#5647): empty, and so omitted, on a depth-1 pass.
		resp.MergeCandidateVerifyCandidateID = mergeCandidate.CandidateID
		resp.MergeCandidateVerifyDiffBaseSHA = mergeCandidate.DiffBaseSHA
	}
	if runRow.DecomposedFrom != nil {
		resp.DecomposedFromRunID = runRow.DecomposedFrom.String()
		if runRow.SliceIndex != nil {
			resp.SliceIndex = *runRow.SliceIndex
		}
	}
	if trigger.ScopeConstraint != nil {
		resp.ScopeConstraint = &promptScopeConstraint{ScopeFiles: trigger.ScopeConstraint.ScopeFiles}
	}
	if stage.Type == run.StageTypeImplement {
		rm := s.resolveImplementDispatchModel(r.Context(), runRow, stage, fixup)
		resp.ImplementModel = rm.Value
		s.logModelResolution(r.Context(), runRow.ID, rm)
		// BACKEND half of the E45.86 / #3621 capability handshake. It advertises
		// the BUILD's capability, not a per-run decision, so it is set
		// unconditionally on every implement-stage response.
		resp.SupportsPushResume = true
		resp.SupportsReviewObligationResume = true
		// BACKEND half of the #5412 amendment-park handshake; a BUILD
		// capability, set unconditionally like SupportsPushResume.
		resp.SupportsAmendmentPark = true
		// BACKEND half of the #5825 patch-coverage outcome handshake; a
		// BUILD capability, set unconditionally like SupportsPushResume.
		resp.SupportsPatchCoverageOutcome = true
		resp.SupportsChildPRBodyStatus = true
		// Scope-completeness EXEMPT resolution (#2501): emit the held-commit
		// fields ONLY for a park whose newest decision entry is `exempted`, so the
		// re-dispatched runner opens the PR from the held commit with no agent
		// re-run. Fail-closed — see resolveHeldCommitExemption. A fix-up dispatch
		// is refused inside the resolver (#2630) so the fetched fix-up prompt runs
		// instead of the pre-agent held-commit short-circuit.
		// ADR-140 (#5047) D9: a resolved resume is still subject to admission, on
		// both arms. A declined exempt arm falls through to a checkpoint resolver
		// that finds the newer `exempted` row and declines as well.
		if held, exempt := s.resolveHeldCommitExemption(r.Context(), runRow, stage, fixup); exempt && s.admitHeldCommitObligation(r.Context(), r, runRow, stage, &held, true) {
			resp.OpenPRFromHeldCommit = true
			resp.HeldCommitSHA = held.sha
			resp.HeldCommitBranch = held.branch
			resp.HeldCommitBaseSHA = held.baseSHA
			// #2570: the resolved PR text rides alongside, so the resume opens a
			// real pull request rather than the placeholder. Empty when neither the
			// agent text nor the issue-context fallback was available.
			resp.HeldCommitPRTitle = held.prTitle
			resp.HeldCommitPRBody = held.prBody
			resp.HeldCommitReviewObligation = held.reviewObligation
		} else if held, resume := s.resolveCheckpoint(r.Context(), runRow, stage, fixup, runnerAdvertises(r, capabilityPushResume), runnerAdvertises(r, capabilityChildPushResume), runnerAdvertises(r, capabilityReverifyResume), true, childPROptIn(r)); resume && s.admitHeldCommitObligation(r.Context(), r, runRow, stage, &held, true) {
			// Held-commit CHECKPOINT resume (#2169 pr_open, E45.86 / #3621 push),
			// taken ONLY when the exempt resolution above returned false. An
			// exempt-resolved park always wins: #1231 keeps precedence, and the two
			// can never both set the fields (so the resume kind an exempt emission
			// carries is always empty).
			resp.OpenPRFromHeldCommit = true
			resp.HeldCommitSHA = held.sha
			resp.HeldCommitBranch = held.branch
			resp.HeldCommitBaseSHA = held.baseSHA
			resp.HeldCommitResumeKind = held.resumeKind
			// Non-empty only for the push kind; the consume side re-proves the
			// unpublished local commit's tree against it.
			resp.HeldCommitVerifiedTreeSHA = held.verifiedTreeSHA
			// #2570, same as the exempt arm above.
			resp.HeldCommitPRTitle = held.prTitle
			resp.HeldCommitPRBody = held.prBody
			resp.HeldCommitReviewObligation = held.reviewObligation
			s.serveChildCheckpoint(r, stage, &resp, held.childCheckpoint, true)
		}
	}
	// Plan-stage model routing (#1416): resolve the plan-model ladder and carry
	// the resolved value to the runner, which pins it onto the plan agent spawn
	// (parallel to ImplementModel). An empty resolution (no rung supplied a
	// model) leaves PlanModel empty so the spawn is byte-identical to today.
	if stage.Type == run.StageTypePlan {
		rm := s.resolvePlanModelForRun(r.Context(), runRow)
		resp.PlanModel = rm.Value
		s.logModelResolution(r.Context(), runRow.ID, rm)
	}
	// Stage-executor reasoning effort (#3896): carried for any agent stage
	// whose spec executor declares one (plan, implement incl. fix-up,
	// acceptance). An undeclared effort resolves to {"", ModelSourceNone==""},
	// which omitempty drops, so the spawn is byte-identical to today.
	re := s.resolveStageReasoningEffort(r.Context(), runRow, stage.Type)
	resp.ReasoningEffort = re.Value
	resp.ReasoningEffortSource = string(re.Source)
	s.logEffortResolution(r.Context(), runRow.ID, stage.Type, re)
	// Acceptance-stage containment inputs (E31.7 / #1535): the FULL egress
	// target-host list (the runner's ADR-050 proxy allow-list) and the approved
	// plan's criterion ids (the runner's verdict join-key validation set).
	// trigger.ApprovedPlan was loaded by the acceptance branch above. Plus the
	// merge-candidate identity (E31.18 / #1569) the runner's pre-spawn
	// target-identity gate verifies the declared target against. All
	// omitempty, so every non-acceptance response is byte-identical to today.
	if stage.Type == run.StageTypeAcceptance {
		resp.EgressTargetHosts = s.resolveAcceptanceEgressTargetHosts(r.Context(), runRow)
		resp.AcceptanceProvisioner = acceptanceProvisionerFromSpec(runRow)
		resp.AcceptanceProvision = s.acceptanceProvisionForResponse(runRow)
		resp.AcceptanceStageEnvironment = acceptanceStageEnvironmentFromSpec(runRow)
		resp.AcceptanceCriteriaIDs = acceptanceCriteriaIDsFromPlan(trigger.ApprovedPlan)
		resp.AcceptanceExpectedHeadSHA = s.resolveAcceptanceExpectedHeadSHA(r.Context(), runRow.ID, stage.ID)
		s.fillAcceptanceReplayFields(r.Context(), runRow.ID, stage.ID, trigger.ApprovedPlan, &resp, true)
		resp.AcceptanceIssueNumber = trigger.IssueNumber
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// markStageRunningOnPromptFetch gives runner_kind:local a real-time
// dispatched→running liveness signal (#1924). Today nothing flips a local
// stage into 'running' until trace upload at settle (trace.go
// advanceStageAfterTrace), so every local implement stage sits in
// 'dispatched' for its entire runtime and fishhawk_drive_run's
// dispatched_stale detector deterministically false-stales any healthy
// implement past its liveness threshold. The signed prompt fetch that
// drives this call is authenticated by the per-run signing key with a
// stage-bound message and lands within seconds of spawn, so it is proof a
// runner for THIS stage is alive.
//
// The flip is best-effort and must never unwind the load-bearing prompt
// response: every failure path logs at warn and returns. It fires ONLY on
// an observed 'dispatched' OR 'awaiting_host_dispatch' state:
//
//   - 'dispatched' walks the single dispatched → running edge (the common
//     case: the MCP host-dispatch marker already flipped the park).
//   - 'awaiting_host_dispatch' (#1912) is the version-skew / raced-marker
//     defensive walk: a runner that spawned against a still-parked stage —
//     because an older MCP binary never called the host-dispatch marker, or
//     the marker call lost a race — presents this state. The authenticated
//     prompt fetch is proof a runner for THIS stage is alive, so converge
//     the state by walking awaiting_host_dispatch → dispatched → running.
//   - 'pending' is left untouched to preserve the #1030 local first-stage
//     semantics (advanceStageAfterTrace owns the pending→dispatched walk).
//   - a 'running' replay re-fetch is a no-op by the state guard.
//   - every other runnable state the prompt endpoint admits
//     (awaiting_input, awaiting_scope_decision) is left untouched, so a
//     legitimately-parked stage is never advanced.
//
// Both steps apply only to the attempt ctx is pinned to; the caller asks
// stagepin.Superseded afterwards and serves no prompt when the stage has moved on.
//
// It anchors each step via the run.StageCASTransitioner capability
// (mirroring run.failStageCAS) so a concurrent advance — a scope park, a
// reap, any other writer — refuses atomically with StageStateChangedError
// instead of being stomped; the park's legal →running edge can never be
// collapsed. Repos without the capability (in-memory fakes) fall back to
// plain TransitionStage, still guarded on the observed state. As
// a side effect the repo sets started_at at real start time on this first
// →running transition (postgres.go), improving duration accuracy.
//
// RESIDUAL DETECTION GAP (#1924, accepted tradeoff): the flip is plan-mandated
// to fire after verifyPromptSignature succeeds and BEFORE prompt construction,
// so a handler failure AFTER a successful flip — the 501 unsupported-stage-type
// path, or a load-approved-plan / decomposed-scope error — leaves the stage
// persisted as 'running' even though the runner never executes. Such a stage is
// outside the dispatched_stale detector's coverage (it only examines
// 'dispatched'), converting what was previously a correctly-detected stale into
// an undetected wedged-'running' stage. The blast radius is bounded by the
// runner's own failure/reap paths and operator visibility, and is strictly
// narrower than the deterministic false-stale class this flip removes, so the
// pre-construction ordering stands. The
// TestGetStagePrompt_LivenessFlip_FlipsThenBuildFails test pins the
// flip-succeeded-then-construction-failed ordering.
func (s *Server) markStageRunningOnPromptFetch(ctx context.Context, stage *run.Stage) {
	if stage.State != run.StageStateDispatched && stage.State != run.StageStateAwaitingHostDispatch {
		return
	}
	cas, hasCAS := s.cfg.RunRepo.(run.StageCASTransitioner)

	// #1912 defensive first step: converge a still-parked stage to dispatched
	// before the dispatched → running flip. Anchored on awaiting_host_dispatch
	// so a concurrent cancel/reap refuses atomically rather than being stomped.
	if stage.State == run.StageStateAwaitingHostDispatch {
		var err error
		if hasCAS {
			_, err = cas.TransitionStageFrom(ctx, stage.ID,
				run.StageStateAwaitingHostDispatch, run.StageStateDispatched, nil)
		} else {
			_, err = s.cfg.RunRepo.TransitionStage(ctx, stage.ID, run.StageStateDispatched, nil)
		}
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt-fetch awaiting_host_dispatch→dispatched liveness flip failed (advisory; prompt still served)",
				slog.String("run_id", stage.RunID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
			return
		}
	}

	var err error
	if hasCAS {
		_, err = cas.TransitionStageFrom(ctx, stage.ID,
			run.StageStateDispatched, run.StageStateRunning, nil)
	} else {
		_, err = s.cfg.RunRepo.TransitionStage(ctx, stage.ID, run.StageStateRunning, nil)
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt-fetch dispatched→running liveness flip failed (advisory; prompt still served)",
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	}
}

// writePromptBuildError is the ONE prompt.Build error mapping, shared by
// handleGetStagePrompt and handleGetStagePromptRender so the two endpoints
// cannot answer the same build failure differently (E54.12 / #2804). It carries
// three branches:
//
//   - prompt.ErrUnsupportedStage -> 501 unsupported_stage_type, naming the type.
//   - prompt.ErrCharterNotInjected -> 500 document_injection_failed with
//     reason=charter_not_injected. DEFENCE IN DEPTH (E54.28 / #2834):
//     prompt.buildGroomingPropose fails closed if a grooming propose stage
//     reaches it with no charter among the injected documents. It is practically
//     UNREACHABLE through either handler — assertCharterInjected refuses on the
//     same condition FIRST — but the prompt layer keeps its own copy of the
//     policy so buildGroomingPropose cannot emit a report prompt without a
//     charter EVEN IF a future caller forgets L2, and this is its server-side
//     translation: the same charter refusal shape L2 produces, not a generic
//     internal_error. Extracting it here is also what makes it directly
//     testable (TestPromptBuildError_Mapping) rather than a second unreachable
//     copy — unreachable is not uncovered nor unimportant.
//   - prompt.ErrCommsRubricEmpty -> 422 comms_charter_refused with reason
//     charter_rubric_unconforming (#4014). The prompt layer's backstop: the
//     comms gather refuses an unconforming rubric FIRST, so through either
//     handler this is unreachable, and it maps onto the same refusal shape.
//   - anything else -> 500 internal_error.
func (s *Server) writePromptBuildError(w http.ResponseWriter, r *http.Request, stageType string, err error) {
	if errors.Is(err, prompt.ErrUnsupportedStage) {
		s.writeError(w, r, http.StatusNotImplemented, "unsupported_stage_type",
			"prompt construction not yet implemented for this stage type",
			map[string]any{"stage_type": stageType})
		return
	}
	if errors.Is(err, prompt.ErrCharterNotInjected) {
		s.writeError(w, r, http.StatusInternalServerError, "document_injection_failed",
			"required charter document was not injected",
			map[string]any{"reason": reasonCharterNotInjected, "error": err.Error()})
		return
	}
	if errors.Is(err, prompt.ErrCommsRubricEmpty) {
		s.writeCommsCharterRefusal(w, r, &commsCharterRefusal{Reason: commsRefusalCharterRubricUnconforms})
		return
	}
	s.writeError(w, r, http.StatusInternalServerError, "internal_error",
		"build prompt failed", map[string]any{"error": err.Error()})
}

// applyCommsScan resolves the comms scan gather (E81.5 / #4014) for both
// prompt handlers. For a plan stage declaring `produces: comms_report` it sets
// trigger.Comms and CLEARS the triggering issue's title, body and comments
// (IssueNumber stays): a comms scan renders no triggering-issue text, so the
// column-0 "User report · " attribution line is emitted only by the user-report
// envelope writer and no issue text can forge a shown report (option (a) of
// the #4013 carry). It returns the gather (nil for every other stage) and
// whether serving may continue; on false it has already written the response:
// 422 comms_charter_refused for a *commsCharterRefusal, 500 internal_error for
// a binding transport error.
func (s *Server) applyCommsScan(w http.ResponseWriter, r *http.Request, runRow *run.Run, stage *run.Stage, trigger *prompt.Trigger) (*commsGather, bool) {
	cc, g, err := s.resolveCommsScanContext(r.Context(), runRow, stage)
	if err != nil {
		var refusal *commsCharterRefusal
		if errors.As(err, &refusal) {
			s.writeCommsCharterRefusal(w, r, refusal)
			return nil, false
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"resolve the stage's comms_report declaration failed", map[string]any{"error": err.Error()})
		return nil, false
	}
	if cc == nil {
		return nil, true
	}
	trigger.Comms = cc
	trigger.IssueTitle = ""
	trigger.IssueBody = ""
	trigger.IssueComments = nil
	return g, true
}

// writeCommsCharterRefusal writes the 422 comms_charter_refused BOTH prompt
// endpoints return when the charter cannot anchor a comms scan. details.reason
// is one of commsCharterRefusalReasons(); details.charter_path is set when the
// declaration was read. The refusal's log-only Detail never reaches the body.
// A 422 is not retried by the runner (upload.FetchPrompt returns on a non-5xx
// client error), so the stage fails and an operator retries after fixing the
// charter.
func (s *Server) writeCommsCharterRefusal(w http.ResponseWriter, r *http.Request, refusal *commsCharterRefusal) {
	details := map[string]any{"reason": refusal.Reason}
	if refusal.CharterPath != "" {
		details["charter_path"] = refusal.CharterPath
	}
	s.writeError(w, r, http.StatusUnprocessableEntity, "comms_charter_refused",
		"the comms scan charter could not anchor the scan", details)
}

// handleGetStagePromptRender implements GET /v0/stages/{stage_id}/prompt-render.
//
// SPA-readable counterpart of handleGetStagePrompt: same response
// shape, same construction, but no X-Fishhawk-Signature requirement.
// The runner contract on the signature-authed path stays untouched.
//
// It runs the SAME repo-authored document injection and charter fail-closed
// sequence as the signed handler (E54.12 / #2804), so the preview bytes equal
// the served bytes and both endpoints refuse on the same conditions with the
// same status / code / reason. The one divergence is that the preview does NOT
// write document_injected / document_truncated attribution — see
// previewInjectedDocuments.
//
// Read access tracks the existing stage/audit read endpoints — no
// auth gate at the handler level today; the surrounding middleware
// handles cookie/bearer resolution. Used by the implement-stage
// session view (#215) to show the user the deterministic prompt
// the agent received.
func (s *Server) handleGetStagePromptRender(w http.ResponseWriter, r *http.Request) {
	// A nil issueGetter is tolerated since E45.45 / #3461: a GitLab-only
	// fishhawkd (no GitHub App configured) must still serve prompts. On a
	// github-family run, fillIssueContext degrades to
	// issueContextReasonForgeUnresolved instead of dereferencing nil.
	github := s.issueGetter()
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "prompt_unconfigured",
			"prompt construction requires the run repo to be configured", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", map[string]any{"stage_id": stageID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get stage failed", map[string]any{"error": err.Error()})
		return
	}

	switch stage.State {
	case run.StageStateAwaitingApproval, run.StageStateAwaitingChildren,
		run.StageStateSucceeded, run.StageStateFailed, run.StageStateCancelled,
		// A merge-superseded stage is terminal (#3083): the merge made it
		// unreachable, so it must be refused a prompt rather than served one.
		run.StageStateSuperseded:
		s.writeError(w, r, http.StatusConflict, "stage_not_runnable",
			"stage is not in a runnable state",
			map[string]any{"current_state": string(stage.State), "stage_id": stageID.String()})
		return
	}

	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run for stage failed", map[string]any{"error": err.Error()})
		return
	}

	// GET also routes HEAD. Authorize the actual owner again on middleware
	// lookup fall-through, before revealing even the dispatch capability.
	if r.Method == http.MethodHead {
		w.Header().Set("Cache-Control", "private, no-store")
		if !s.enforceAccount(w, r, readAccess, runRow) {
			return
		}
		if childPROptIn(r) && stage.ID == stageID && stage.RunID == runRow.ID &&
			stage.Type == run.StageTypeImplement && runRow.DecomposedFrom != nil &&
			(stage.State == run.StageStateRunning || stage.State == run.StageStateDispatched) &&
			stage.DispatchedAt != nil && len(r.Header.Values("X-Fishhawk-Child-Run")) == 1 &&
			len(r.Header.Values("X-Fishhawk-Stage-Attempt")) == 1 &&
			r.Header.Get("X-Fishhawk-Child-Run") == runRow.ID.String() &&
			r.Header.Get("X-Fishhawk-Stage-Attempt") == run.StageAttemptToken(stage.DispatchedAt) {
			w.Header().Set(childPRHeader, "v1")
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	trigger := prompt.Trigger{
		Source: string(runRow.TriggerSource),
		Repo:   runRow.Repo,
	}
	if runRow.TriggerRef != nil {
		if number, ok := parseIssueRef(*runRow.TriggerRef); ok {
			trigger.IssueNumber = number
			// Plan-stage refresh preview (#5219): render what the runner's signed
			// fetch would get, WITHOUT recording any audit row.
			preview := s.refreshPlanIssueContext(r.Context(), github, runRow, stage.Type, number)
			promptRun := preview.run
			if reason := s.fillIssueContext(r.Context(), github, promptRun, number, &trigger); reason != "" {
				s.emitIssueContextUnresolved(r.Context(), promptRun, stage.ID, number, runForge(promptRun), reason)
			}
		}
	}
	// Plan-as-contract (#223): for implement stages, the approved
	// plan is the binding instruction. Look up the run's
	// plan-stage's most-recent standard_v1 artifact and feed it
	// into the prompt builder. Missing plan → fall back to the
	// issue-only template and emit `plan_missing_for_implement` so
	// the audit log captures the gap.
	var scopeFiles []scopeFile
	var bindingAssertions []bindingAssertion
	var counterfactuals []counterfactualSpec
	var scopeExemptions []scopeExemption
	var fixup bool
	var fixupBranch string
	var fixupExpectedHeadSHA string
	var fixupPolicyIncrement bool
	var fixupApplyPatches []fixupApplyPatch
	var conflictResolution *conflictResolutionTrigger
	var mergeCandidate *mergeCandidateVerifyTrigger
	if stage.Type == run.StageTypeImplement {
		// Run/stage ids for the implement prompt's scope self-exempt sidecar
		// path (#1153). Populated only on the implement path; plan/review
		// triggers leave them empty so buildImplement omits the section.
		trigger.ImplementRunID = runRow.ID.String()
		trigger.ImplementStageID = stage.ID.String()
		approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), runRow.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"load approved plan failed", map[string]any{"error": err.Error()})
			return
		}
		if approvedPlan == nil {
			s.emitPlanMissingForImplement(r.Context(), runRow.ID, stage.ID)
		}
		trigger.ApprovedPlan = approvedPlan
		if approvedPlan != nil {
			budgetSecs := s.resolveAgentTimeout(r.Context(), runRow, run.StageTypeImplement)
			trigger.PredictionContext = &prompt.PredictionContext{
				PredictedMinutes:    approvedPlan.PredictedRuntimeMinutes,
				PredictedConfidence: string(approvedPlan.PredictedRuntimeConfidence),
				StageBudgetMinutes:  budgetSecs / 60,
			}
		}
		scopeFiles = scopeFilesFromPlan(approvedPlan)
		// Recovery/retry child re-executing a parent's APPROVED plan (#2027 case
		// 1): scopeFilesFromPlan enumerates ONLY the top-level scope.files, so a
		// path declared only in the parent plan's decomposition sub_plans is
		// dropped. A plan-stage-less recovery child carries no DecomposedFrom, so
		// the requireDecomposedScope per-slice narrowing below never resolves it —
		// the slice-only path would never reach the child's implement prompt.
		// Resolve the FULL declared scope (top-level unioned with every sub_plan
		// slice, operations preserved) for that shape only, so normal implements,
		// genuine decomposition slices, and fix-ups stay byte-identical.
		if approvedPlan != nil && s.isPlanStagelessRecoveryChild(r.Context(), runRow) {
			scopeFiles = scopeFilesFromApprovedPlanFull(approvedPlan)
		}
		// Decomposition fan-out (#676, fail-loud #1721): a genuine fan-out slice
		// child carries DecomposedFrom and narrows its scope to its own sub-plan
		// slice, linked by the SliceIndex the orchestrator stamps on every
		// fan-out child. A fan-out child whose slice scope cannot be resolved —
		// no linked sub-plan (INCLUDING a loaded plan whose Decomposition is nil,
		// via matchDecomposedSubPlan's nil-plan degrade), a NIL SliceIndex against
		// a decomposed plan, an unmatched/out-of-range index, or a matched slice
		// with empty scope — FAILS CLOSED (409 decomposed_scope_unresolved) rather
		// than silently inheriting the parent's full scope — the #1669 regression
		// that reopened when campaign-minted parents fanned out children with a
		// nil IssueContext.
		//
		// The guard fires for a decomposed child that either claims a slice
		// (SliceIndex != nil) OR resolves to a plan that actually carries a
		// Decomposition to narrow to. It deliberately does NOT require
		// approvedPlan.Decomposition to be non-nil once a SliceIndex is present
		// (a slice child whose loaded plan carries no decomposition has nothing
		// legitimate to narrow to → still fails closed). But a decomposed child
		// with a NIL SliceIndex AND a resolved plan with no Decomposition is not a
		// fan-out slice at all — it is a standalone child with its own top-level
		// plan — so it keeps that plan's scope rather than failing closed. A
		// missing plan is handled above (emitPlanMissingForImplement).
		// Non-decomposed runs are untouched.
		if runRow.DecomposedFrom != nil && approvedPlan != nil &&
			(runRow.SliceIndex != nil || approvedPlan.Decomposition != nil) {
			childScope, childConstraint, scopeErr := s.requireDecomposedScope(r.Context(), runRow, approvedPlan)
			if errors.Is(scopeErr, errApprovalScopeUnreadable) {
				s.writeScopeApprovalUnreadable(w, r, runRow.ID, scopeErr)
				return
			}
			if scopeErr != nil {
				s.writeDecomposedScopeUnresolved(w, r, scopeErr)
				return
			}
			scopeFiles = childScope
			trigger.ScopeConstraint = childConstraint
		}
		trigger.ApprovalConditions = s.resolveApprovalConditions(r.Context(), runRow)
		// Part D (#1229): a recovery run's resume_run reason rides the existing
		// #558 binding-conditions channel so the operator's steer at recovery
		// reaches the agent. No-op (byte-identical conditions) on every
		// non-recovery run — loadRecoveryResumeReason returns nil without a
		// plan_reused_from entry.
		trigger.ApprovalConditions = appendRecoveryResumeReason(
			trigger.ApprovalConditions, s.loadRecoveryResumeReason(r.Context(), runRow.ID))
		// Binding-assertion declaration (#1171): echo the operator's declared
		// assertions on the implement prompt-response so the runner can decode
		// and evaluate them post-implement (slice 2). Only when an approved
		// plan exists — a plan_missing_for_implement fallback carries no
		// declaration. Resolved across the decomposition fan-out boundary so
		// children inherit the parent's assertions exactly as they inherit
		// add_scope_files / ApprovalConditions.
		if approvedPlan != nil {
			bindingAssertions = s.resolveApprovalBindingAssertions(r.Context(), runRow)
			// Operator scope exemptions (#1229): echo the recovery run's
			// exempt_scope_files so the runner's #1151 shortfall gate subtracts
			// each operator-justified-unchanged declared path. Read from the
			// run's OWN plan_reused_from entry — nil on every non-recovery run.
			scopeExemptions = s.resolveRecoveryScopeExemptions(r.Context(), runRow.ID)
		}
		// Fold the authoritative add_scope_files paths a reviewer named at
		// approval time into the effective scope set (#824). This structured
		// param is the SOLE source of approve-time scope.files additions, the
		// same derivation as the dispatch path so the rendered view matches.
		// The #730 approve-reason PROSE fold was removed (#1225) — repo-relative
		// tokens scraped from the operator's free-text reason/comment no longer
		// mutate scope. No-op on an empty scope (keeps the runner's git add -A
		// fallback).
		// The add read is strict (#6192 D92): a failed read refuses the prompt
		// (503 scope_approval_unreadable) rather than serve a scope missing the
		// additions, which the removal's would-empty guard below can turn into a
		// WIDER serve than a later successful clearance read reports.
		approvalAdds, err := s.resolveApprovalAddScopeFilesStrict(r.Context(), runRow)
		if err != nil {
			s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
			return
		}
		scopeFiles = s.mergeStructuredScopeFiles(r.Context(), scopeFiles, approvalAdds)
		// Surface the operator's approval-time add_scope_files additions AND the
		// stage's approved mid-stage scope amendments in the rendered (SPA-readable)
		// implement prompt TEXT (#1406 / #2095 gap #2), the SAME derivation as the
		// dispatch path above so the displayed prompt stays byte-for-byte consistent
		// with the runner-facing prompt.
		trigger.AmendedScopeFiles = s.shownScopeFilesForPrompt(r.Context(), runRow, approvedPlan, stage.ID)
		// Fold the operator-approved mid-stage scope amendment paths (#961),
		// same derivation as the dispatch path so the rendered view matches.
		scopeFiles = s.mergeApprovedScopeAmendments(r.Context(), scopeFiles, runRow.ID, stage.ID)
		// Subtract the operator's gate-time remove_scope_files (#1726), the same
		// derivation as the dispatch path so the rendered (SPA-readable) view
		// stays byte-for-byte consistent with the runner-facing prompt, and
		// refuses identically on a failed removal read (#6192 H1, D92).
		removedScopeFiles, err := s.resolveApprovalRemoveScopeFilesStrict(r.Context(), runRow)
		if err != nil {
			s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
			return
		}
		scopeFiles = s.subtractScopePaths(r.Context(), scopeFiles, removedScopeFiles, "approval-remove-scope-files")
		trigger.RemovedScopeFiles = removedScopeFiles
		// Fix-up pass (#762): when the operator routed implement-review
		// concerns back to this stage, deliver them as binding instructions
		// (reusing #558's framing) and RETAIN the FULL approved plan scope
		// (#1314), identical derivation to the dispatch path so the rendered view
		// matches byte-for-byte — the inherited plan scope.files, allow_create
		// (#823), and the stage's approved mid-pass scope amendments (#961), plus
		// on a decomposed PARENT the decomposed-parent union (#4338,
		// decomposedParentFixupScope), gated on isDecomposedParentRun — the
		// predicate fixupBranchForRun uses and the local fixupPolicyIncrement flag
		// below is assigned from (#4391). No-op for a normal (non-fix-up)
		// implement dispatch.
		// Conflict-resolution pass (#3202). Resolved BEFORE the fix-up block:
		// a live trigger makes this dispatch a conflict-resolution pass, and
		// the runner routes on it ahead of every implement/fix-up path. The
		// resolver returns nil for a CONSUMED trigger — one a later
		// stage_conflict_resolution_failed (refused) or conflict_resolution_
		// pushed (succeeded) entry spent — so an ordinary fix-up that follows
		// EITHER terminal outcome is served conflict_resolution=false and takes
		// the unchanged fix-up path.
		// Merge-candidate verify pass (ADR-090 D3 / #4018). This PREVIEW is
		// deliberately NOT capability-gated (#4183): the gate SETTLES a live
		// trigger (a not_executed row, a stage transition), and a preview must
		// never mutate the run, so it always renders the served shape. Resolved
		// FIRST and EXCLUSIVE: a live trigger makes this dispatch a verify-only
		// pass, so neither the conflict-resolution instruction nor the fix-up
		// concern block is served beside it — the pass must never be handed an
		// instruction to edit, commit or push. The resolver returns nil for a
		// CONSUMED trigger (a later merge_candidate_verified row), so an ordinary
		// fix-up that follows the pass takes the unchanged fix-up path.
		mergeCandidate = s.resolveMergeCandidateVerifyTrigger(r.Context(), runRow.ID, stage.ID)
		// Runner-executed counterfactuals (E85.3 / #4143): the same derivation
		// as the dispatch path, read AFTER the merge-candidate resolution so a
		// verify-only pass renders none.
		counterfactuals = counterfactualSpecsForPrompt(approvedPlan, runRow, mergeCandidate)
		if mergeCandidate == nil {
			conflictResolution = s.resolveConflictResolutionTrigger(r.Context(), runRow.ID, stage.ID)
		}
		if rendered := s.resolveFixupConcerns(r.Context(), runRow.ID, stage.ID); mergeCandidate == nil && len(rendered) > 0 {
			trigger.FixupConcerns = rendered
			// Routed reporting obligations (#2737) ride the same trigger, derived
			// from the SAME newest stage-bound trigger entry. This is the
			// SPA-readable preview, so it renders the block but writes NO anchor —
			// only the runner-facing serve pins the entry a review joins against.
			obligations, _ := s.resolveFixupReportObligations(r.Context(), runRow.ID, stage.ID, 0)
			trigger.FixupReportObligations = fixupReportObligationsForPrompt(obligations)
			// The same strict decomposed-parent union as the dispatch path
			// (#6192 D96): a failed slice-grant read refuses.
			parentScope, err := s.decomposedParentFixupScope(r.Context(), runRow, approvedPlan, scopeFiles, removedScopeFiles)
			if err != nil {
				s.writeScopeApprovalUnreadable(w, r, runRow.ID, err)
				return
			}
			scopeFiles = s.effectiveFixupScope(r.Context(), parentScope,
				s.resolveFixupAllowCreate(r.Context(), runRow.ID, stage.ID),
				s.resolveApprovedScopeAmendments(r.Context(), runRow.ID, stage.ID))
			// Inject the prior implement commit's diff (#1163), identical
			// derivation to the dispatch path so the rendered view matches the
			// runner-facing prompt byte-for-byte.
			trigger.FixupPriorDiff, trigger.FixupPriorDiffFiles = s.resolveFixupPriorDiff(r.Context(), runRow.ID, stage.ID)
			// The failed merge-candidate pass's evidence (E86.8 / #4250), the
			// same derivation as the dispatch path.
			trigger.MergeCandidateFailure = s.resolveMergeCandidateFixupEvidence(r.Context(), runRow.ID, stage.ID)
			// Emit the fix-up routing flag (#784) so the rendered prompt view
			// and the runner-facing response stay byte-consistent. The SPA path
			// is read-only and never drives a commit; the same derivation keeps
			// the displayed and dispatched responses identical.
			fixup = true
			fixupBranch = s.fixupBranchForRun(r.Context(), runRow, stage)
			fixupPolicyIncrement = s.isDecomposedParentRun(r.Context(), runRow)
			fixupExpectedHeadSHA = s.resolveFixupExpectedHeadSHA(r.Context(), runRow.ID, stage.ID)
			// Near-deterministic apply-list (#1165): serve the routed concerns'
			// suggested_patches ONLY when every routed concern carries one, so the
			// runner can git-apply them instead of spawning the agent. nil (the
			// agent path) when any concern lacks a patch.
			fixupApplyPatches = s.resolveFixupApplyPatches(r.Context(), runRow.ID, stage.ID)
		}
	}

	// Acceptance stage (E31.6 / #1534): the independent validator judges the
	// running instance against the approved plan's acceptance criteria. Feed the
	// approved plan (the criteria source) and the target-instance URL seam.
	// Unlike the implement branch, do NOT attach ScopeFiles / BindingAssertions
	// / diff-adjacent fields — the diff is deliberately withheld for
	// independence (ADR-049 decision #4). resolveAcceptanceTargetURL returns the
	// empty string until E31.4/#1532's egress-allowance grammar lands, and
	// buildAcceptance then renders an explicit not-declared line.
	if stage.Type == run.StageTypeAcceptance {
		// Run/stage ids for the acceptance prompt's run/stage-keyed verdict
		// file-fallback path (#1780). Populated only on the acceptance path so
		// acceptanceVerdictPathForTrigger names the SAME keyed path the runner
		// reads first; other prompts leave them empty and fall back to the
		// legacy fixed path, staying byte-identical.
		trigger.AcceptanceRunID = runRow.ID.String()
		trigger.AcceptanceStageID = stage.ID.String()
		approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), runRow.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"load approved plan failed", map[string]any{"error": err.Error()})
			return
		}
		trigger.ApprovedPlan = approvedPlan
		trigger.TargetInstanceURL = s.resolveAcceptanceTargetURL(r.Context(), runRow)
		// Contested context + effective criteria (#2581). The binding approval
		// conditions ride the SAME resolver the implement path uses (nil when the
		// operator approved with no reason, leaving the prompt byte-identical),
		// alongside the paths the operator dropped from scope at that gate. The
		// criteria set comes from the single resolveEffectiveAcceptanceCriteria
		// seam; it FAILS OPEN (both fields nil -> the FULL plan criteria set
		// renders), so a degraded audit read can never silence a criterion.
		trigger.ApprovalConditions = s.resolveApprovalConditions(r.Context(), runRow)
		trigger.AcceptanceDroppedScopePaths = s.loadApprovalRemoveScopeFilesFailOpen(r.Context(), runRow.ID)
		trigger.AcceptanceCriteriaEffective, trigger.AcceptanceCriteriaRetired, trigger.AcceptanceCriteriaOperatorAdded =
			s.resolveAcceptancePromptCriteria(r.Context(), runRow.ID, approvedPlan)
	}

	// Decompose-required hint: when the run's last plan approval was
	// rejected with --decompose, tell the agent it must populate
	// decomposition.sub_plans in the next plan attempt.
	if stage.Type == run.StageTypePlan {
		// Run/stage-keyed plan handoff path (#4067): every plan-typed render
		// (plan, clarification park, grooming/upkeep/comms propose) names
		// prompt.PlanArtifactPath(run, stage) instead of the shared fixed path
		// concurrent plan stages used to collide on. Set on BOTH prompt handlers
		// so the signed prompt and the render preview stay byte-identical.
		trigger.PlanRunID = runRow.ID.String()
		trigger.PlanStageID = stage.ID.String()
		if s.loadLastDecomposeRejectionReason(r.Context(), runRow.ID) {
			trigger.DecomposeRequired = true
		}
		if hint, err := s.resolveCalibrationHint(r.Context(), runRow.WorkflowID); err != nil {
			slog.WarnContext(r.Context(), "calibration hint resolution failed", "error", err)
		} else {
			trigger.CalibrationHint = hint
		}
		// Surface-coupling sibling map (#763/#1797): thread the static
		// surface-sweep registry into the plan prompt's Coupling-discovery
		// checklist so the planner scopes (or justifies) lockstep siblings at
		// first emission instead of the plan gate burning a review round on a
		// deterministic miss. surfacePatterns is the single source of truth; the
		// accessor is a pure projection. Set on BOTH prompt handlers so the
		// signed prompt and the render preview stay byte-identical.
		trigger.SurfaceCouplingPatterns = surfaceCouplingPatternsForPrompt()
		// Generated-surface derivative map + restoration (#3437): thread the
		// generated_surface rule-table projection (first-shot prevention) and,
		// after a refusal, the binding restoration section. Set on BOTH prompt
		// handlers so the signed prompt and the render preview stay byte-identical.
		trigger.GeneratedSurfaceRelations = generatedSurfaceRelationsForPrompt()
		trigger.GeneratedSurfaceRestoration = s.loadGeneratedSurfaceRestoration(r.Context(), runRow.ID, stage.ID)
		// Deferred crew delivery (E77.7 / #3741) + consult fold-in (E77.5 /
		// #3739), resolved exactly as the signed handler does (deliveries
		// FIRST — see there) so the two stay byte-identical. This preview is a
		// READ: it never records crew_message_delivered.
		previewDeliveries := s.resolveDeliverableCrewMessages(r.Context(), runRow.ID, stage.ID, stage.Type)
		trigger.CrewMessages = append(previewDeliveries.Messages, s.resolveAnsweredCrewConsults(r.Context(), runRow.ID, stage.ID)...)
		// Captain's rulings on escalated disagreements (E77.6 / #3740): a DECIDED
		// escalation becomes binding plan text; an open one folds in nothing. Set
		// on BOTH prompt handlers so the signed prompt and the render preview stay
		// byte-identical.
		trigger.CrewEscalationRulings = s.resolveDecidedCrewEscalations(r.Context(), runRow.ID)
		if runRow.TriggerRef != nil {
			// #2680: thread BOTH the feedback text and the rejecting run's id
			// so buildPlan's truncation marker can name a concrete retrieval
			// pointer. Set on BOTH prompt handlers so the signed prompt and the
			// render preview stay byte-identical.
			feedback, priorRunID := s.loadPriorRejectionFeedback(r.Context(), runRow.Repo, *runRow.TriggerRef, runRow.ID)
			trigger.PriorRejectionFeedback = feedback
			if priorRunID != uuid.Nil {
				trigger.PriorRejectionFeedbackRunID = priorRunID.String()
			}
		}
		trigger.PriorSchemaValidationError = s.loadPriorSchemaValidationError(r.Context(), runRow.ID)
		// Clarification answers (#1088): on resume after an awaiting_input
		// park, the operator's answers to the parked clarification_request
		// ride the binding-conditions channel (t.ApprovalConditions) so the
		// existing "Clarification answers (binding ...)" section renders. A
		// dedicated clarification_answered channel, NOT the implement-stage
		// approval_submitted one — a parked plan stage is not yet approved.
		// nil on a normal first-pass plan (no answers recorded).
		trigger.ApprovalConditions = s.loadClarificationAnswers(r.Context(), runRow.ID)
		// Revision constraint (#1099): on a plan-gate `revise` re-open, the
		// operator's binding design constraint rides a DEDICATED plan_revised
		// channel (not the approval/clarification one) and the prior plan is
		// carried as the revision base. First-pass plan dispatch records no
		// plan_revised entry, so RevisionConstraint stays nil and the base is
		// not loaded — normal plans are byte-unchanged.
		trigger.RevisionConstraint = s.loadRevisionConstraint(r.Context(), runRow.ID)
		if trigger.RevisionConstraint != nil {
			trigger.RevisionBasePlan = s.loadRevisionBasePlan(r.Context(), runRow.ID)
		}
		// Scope carry-forward + restoration (#2516): thread the ENUMERATED
		// carry-forward path set (and, after a refusal, the dropped-path
		// restoration notice) as their own channels. The revision base above
		// now rides WHOLE under prompt.MaxRevisionBasePlanBytes and, above that
		// cap, as a step-complete digest (#3087) — it is no longer cut at 4000
		// bytes. This list is authoritative for an INDEPENDENT reason, not as a
		// workaround for a truncated blob: it is derived from the newest
		// plan_scope_retry entry, which on a corrective re-dispatch is NOT the
		// newest plan artifact. Best-effort:
		// both stay nil when nothing is recorded, keeping first-pass plan
		// prompts byte-unchanged. Set on BOTH prompt handlers so the signed
		// prompt and the render preview stay byte-identical.
		trigger.RevisionBaseScopeFiles, trigger.ScopeRestoration =
			s.loadScopeCarryForward(r.Context(), runRow.ID, stage.ID)
		// File-count constraint (#2053): resolve the implement-stage
		// max_files_changed cap from the workflow spec and inject it into the
		// plan prompt as a hard planning constraint. resolveImplementConstraints
		// fails open (ok=false, zero Constraints) when the spec is absent,
		// unparseable, or has no implement stage, so MaxFilesChanged stays 0 and
		// buildPlan omits the block — keeping the prompt byte-unchanged for
		// uncapped workflows. Set on BOTH prompt handlers so the signed prompt
		// and the render preview stay byte-identical.
		if constraints, _, ok := s.resolveImplementConstraints(r.Context(), runRow); ok {
			trigger.MaxFilesChanged = constraints.MaxFilesChanged
		}
		// Implement-stage executor scoping (#6132), resolved identically to
		// handleGetStagePrompt so preview and signed serve stay byte-identical.
		trigger.ImplementExecutorAgent = specImplementExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID)
		trigger.ImplementExecutorModel = specImplementExecutorModel(runRow.WorkflowSpec, runRow.WorkflowID)
	}

	trigger.PlanStageTimeout = time.Duration(s.resolveAgentTimeout(r.Context(), runRow, run.StageTypePlan)) * time.Second
	trigger.ImplementStageTimeout = time.Duration(s.resolveAgentTimeout(r.Context(), runRow, run.StageTypeImplement)) * time.Second

	// Repo-authored document injection + the charter fail-closed layer, run on
	// the PREVIEW exactly as handleGetStagePrompt runs them (E54.12 / #2804).
	// Placed at the same point (after both trigger-construction branches, after
	// the stage timeouts, immediately before prompt.Build) and using the same
	// error codes, messages and details builder, so the two endpoints agree on
	// the rendered document block AND are indistinguishable to a caller on every
	// refusal.
	//
	// The ONE deliberate divergence is previewInjectedDocuments in place of
	// resolveInjectedDocuments: same resolve/render core, attribution
	// SUPPRESSED. A preview constrains no agent, and this is an unsigned
	// read-access GET the SPA re-fetches at will, so it must not append
	// document_injected / document_truncated claims to the append-only audit
	// log. Rationale and residual: previewInjectedDocuments' doc comment.
	injected, err := s.previewInjectedDocuments(r.Context(), runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "document_injection_failed",
			"resolve declared repo document failed", charterAwareInjectionErrorDetails(err))
		return
	}
	groomingCtx, err := s.assertCharterInjected(r.Context(), runRow, stage, injected)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "document_injection_failed",
			"required charter document was not injected", charterAwareInjectionErrorDetails(err))
		return
	}
	trigger.InjectedDocuments = injected
	trigger.Grooming = groomingCtx
	// Upkeep scan evidence (#3922), resolved exactly as handleGetStagePrompt
	// resolves it, so the two endpoints share one sequence. Both are served
	// through the per-(run, stage) scan cache (upkeepScanCacheTTL), so within
	// the TTL the preview reuses the signed serve's gather and the two agree.
	// A cache miss or an expired entry still re-gathers: it reads the same
	// fixed commit, but a run landing or the gather budget expiring between
	// the two gathers can make the rendered facts differ.
	upkeepCtx, err := s.resolveUpkeepScanContext(r.Context(), runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"resolve the stage's upkeep_report declaration failed", map[string]any{"error": err.Error()})
		return
	}
	trigger.Upkeep = upkeepCtx
	// Comms scan gather (#4014), resolved exactly as handleGetStagePrompt
	// resolves it and through the same gather cache, so the preview's bytes
	// and refusals match the signed serve's. The preview records nothing.
	if _, ok := s.applyCommsScan(w, r, runRow, stage, &trigger); !ok {
		return
	}

	// Run-context verify rule (#5148), resolved exactly as
	// handleGetStagePrompt resolves it so the preview matches the signed serve.
	verifyCmd, verifyTimeoutSecs, verifyMaxIterations := s.resolveVerifyConfig(r.Context(), runRow, stage.Type)
	trigger.VerifyGateConfigured = verifyGateConfigured(verifyCmd) && conflictResolution == nil
	text, err := prompt.Build(string(stage.Type), trigger)
	if err != nil {
		s.writePromptBuildError(w, r, string(stage.Type), err)
		return
	}

	hash := signing.ComputeMessage([]byte(text))
	commitAuthorName, commitAuthorEmail := s.resolveAppBotIdentity(r.Context())
	resp := promptResponse{
		StageID:              stageID.String(),
		StageType:            string(stage.Type),
		Prompt:               text,
		PromptHash:           hex.EncodeToString(hash),
		AgentTimeoutSeconds:  s.resolveAgentTimeout(r.Context(), runRow, stage.Type),
		VerifyCommand:        verifyCmd,
		VerifyTimeoutSeconds: verifyTimeoutSecs,
		VerifyMaxIterations:  verifyMaxIterations,
		VerifyScopedPrepass:  s.resolveVerifyScopedPrepass(r.Context(), runRow, stage.Type),
		ForgeWrites:          s.forgeWritesPolicy(),
		DiffCoverage:         s.resolveDiffCoverageConfig(r.Context(), runRow, stage.Type),
		GateContainer:        s.resolveGateContainerConfig(r.Context(), runRow, stage),
		SliceGate:            s.resolveSliceGateConfig(r.Context(), runRow, stage, fixup, mergeCandidate),
		MinRunnerVersion:     version.MinRunnerVersion,
		AgentVersionRange:    s.resolveExecutorAgentVersionRange(r.Context(), runRow, stage.Type),
		AgentSelfRetry:       s.resolveAgentSelfRetryForStage(r.Context(), runRow, stage.Type),
		MaxRetriesSnapshot:   runRow.MaxRetriesSnapshot,
		RetryAttempt:         runRow.RetryAttempt,
		StageAttempt:         run.StageAttemptToken(stage.DispatchedAt),
		StageExecution:       stage.Attempt(),
		ScopeFiles:           scopeFiles,
		BindingAssertions:    bindingAssertions,
		Counterfactuals:      counterfactuals,
		ScopeExemptions:      scopeExemptions,
		CommitAuthorName:     commitAuthorName,
		CommitAuthorEmail:    commitAuthorEmail,
		Fixup:                fixup,
		FixupBranch:          fixupBranch,
		FixupExpectedHeadSHA: fixupExpectedHeadSHA,
		FixupPolicyIncrement: fixupPolicyIncrement,
		FixupApplyPatches:    fixupApplyPatches,
		PlanRevision:         planRevisionDispatch(trigger.RevisionConstraint),
	}
	// Conflict-resolution instruction (#3202). Served as a UNIT: the resolver
	// already refused a half-populated trigger, so a non-nil value here carries
	// all three anchors and the runner can route on the flag alone.
	if conflictResolution != nil {
		resp.ConflictResolution = true
		resp.ConflictResolutionSummary = true
		resp.ConflictResolutionBranch = conflictResolution.Branch
		resp.ConflictResolutionBaseRef = conflictResolution.BaseRef
		resp.ConflictResolutionExpectedHeadSHA = conflictResolution.ExpectedHeadSHA
	}
	// Merge-candidate verify instruction (ADR-090 D3). Served as a UNIT for
	// the same reason: the resolver refused a half-populated trigger.
	if mergeCandidate != nil {
		resp.MergeCandidateVerify = true
		resp.MergeCandidateVerifyBranch = mergeCandidate.Branch
		resp.MergeCandidateVerifyExpectedHeadSHA = mergeCandidate.ExpectedHeadSHA
		resp.MergeCandidateVerifyCause = mergeCandidate.Cause
		// ADR-150 D3 (#5647): empty, and so omitted, on a depth-1 pass.
		resp.MergeCandidateVerifyCandidateID = mergeCandidate.CandidateID
		resp.MergeCandidateVerifyDiffBaseSHA = mergeCandidate.DiffBaseSHA
	}
	if runRow.DecomposedFrom != nil {
		resp.DecomposedFromRunID = runRow.DecomposedFrom.String()
		if runRow.SliceIndex != nil {
			resp.SliceIndex = *runRow.SliceIndex
		}
	}
	if trigger.ScopeConstraint != nil {
		resp.ScopeConstraint = &promptScopeConstraint{ScopeFiles: trigger.ScopeConstraint.ScopeFiles}
	}
	if stage.Type == run.StageTypeImplement {
		rm := s.resolveImplementDispatchModel(r.Context(), runRow, stage, fixup)
		resp.ImplementModel = rm.Value
		// BACKEND half of the E45.86 / #3621 capability handshake, same
		// unconditional derivation as the dispatch path.
		resp.SupportsPushResume = true
		resp.SupportsReviewObligationResume = true
		// BACKEND half of the #5412 amendment-park handshake; a BUILD
		// capability, set unconditionally like SupportsPushResume.
		resp.SupportsAmendmentPark = true
		// BACKEND half of the #5825 patch-coverage outcome handshake; a
		// BUILD capability, set unconditionally like SupportsPushResume.
		resp.SupportsPatchCoverageOutcome = true
		resp.SupportsChildPRBodyStatus = true
		// Scope-completeness EXEMPT resolution (#2501), same derivation as the
		// dispatch path so the rendered (SPA-readable) prompt response stays
		// byte-consistent with the runner-facing one. A fix-up dispatch is refused
		// inside the resolver (#2630) identically to the dispatch path.
		if held, exempt := s.resolveHeldCommitExemption(r.Context(), runRow, stage, fixup); exempt && s.admitHeldCommitObligation(r.Context(), r, runRow, stage, &held, false) {
			resp.OpenPRFromHeldCommit = true
			resp.HeldCommitSHA = held.sha
			resp.HeldCommitBranch = held.branch
			resp.HeldCommitBaseSHA = held.baseSHA
			// #2570: the resolved PR text rides alongside, so the resume opens a
			// real pull request rather than the placeholder. Empty when neither the
			// agent text nor the issue-context fallback was available.
			resp.HeldCommitPRTitle = held.prTitle
			resp.HeldCommitPRBody = held.prBody
			resp.HeldCommitReviewObligation = held.reviewObligation
		} else if held, resume := s.resolveCheckpoint(r.Context(), runRow, stage, fixup, runnerAdvertises(r, capabilityPushResume), runnerAdvertises(r, capabilityChildPushResume), runnerAdvertises(r, capabilityReverifyResume), false, childPROptIn(r)); resume && s.admitHeldCommitObligation(r.Context(), r, runRow, stage, &held, false) {
			// Held-commit CHECKPOINT resume, same derivation + same exempt-wins
			// precedence as the dispatch path so the rendered (SPA-readable) prompt
			// response stays byte-consistent with it. recordDrop is FALSE here: a
			// preview must never write to the audit chain. So an operator previewing
			// WITHOUT the capability header sees the declined shape (no held-commit
			// fields) and no row is written — documented in runner/README.md.
			resp.OpenPRFromHeldCommit = true
			resp.HeldCommitSHA = held.sha
			resp.HeldCommitBranch = held.branch
			resp.HeldCommitBaseSHA = held.baseSHA
			resp.HeldCommitResumeKind = held.resumeKind
			resp.HeldCommitVerifiedTreeSHA = held.verifiedTreeSHA
			// #2570, same as the exempt arm above.
			resp.HeldCommitPRTitle = held.prTitle
			resp.HeldCommitPRBody = held.prBody
			resp.HeldCommitReviewObligation = held.reviewObligation
			s.serveChildCheckpoint(r, stage, &resp, held.childCheckpoint, false)
		}
	}
	// Plan-stage model routing (#1416), same derivation as the dispatch path so
	// the rendered (SPA-readable) prompt response stays byte-consistent with the
	// runner-facing one.
	if stage.Type == run.StageTypePlan {
		rm := s.resolvePlanModelForRun(r.Context(), runRow)
		resp.PlanModel = rm.Value
	}
	// Stage-executor reasoning effort (#3896), same derivation as the dispatch
	// path so the rendered response stays byte-consistent with it.
	re := s.resolveStageReasoningEffort(r.Context(), runRow, stage.Type)
	resp.ReasoningEffort = re.Value
	resp.ReasoningEffortSource = string(re.Source)
	// Acceptance-stage containment inputs (E31.7 / #1535) and the E31.18
	// merge-candidate identity, same derivation as the dispatch path so the
	// rendered response stays byte-consistent.
	if stage.Type == run.StageTypeAcceptance {
		resp.EgressTargetHosts = s.resolveAcceptanceEgressTargetHosts(r.Context(), runRow)
		resp.AcceptanceProvisioner = acceptanceProvisionerFromSpec(runRow)
		resp.AcceptanceProvision = s.acceptanceProvisionForResponse(runRow)
		resp.AcceptanceStageEnvironment = acceptanceStageEnvironmentFromSpec(runRow)
		resp.AcceptanceCriteriaIDs = acceptanceCriteriaIDsFromPlan(trigger.ApprovedPlan)
		resp.AcceptanceExpectedHeadSHA = s.resolveAcceptanceExpectedHeadSHA(r.Context(), runRow.ID, stage.ID)
		s.fillAcceptanceReplayFields(r.Context(), runRow.ID, stage.ID, trigger.ApprovedPlan, &resp, false)
		resp.AcceptanceIssueNumber = trigger.IssueNumber
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// resolveImplementDispatchModel returns the implement model an implement-stage
// prompt fetch should carry to the runner's --model (#1164). For a fix-up
// dispatch it honors the model PINNED on the stage_fixup_triggered audit entry
// at trigger time (fixupResolvedModelFromAudit): when that read returns ok the
// pin wins EVEN IF its value is empty (a deliberately-pinned empty-ladder spawn
// stays empty regardless of any later config change) — the whole point of
// pinning at trigger time. The function falls through to live resolution
// (resolveImplementModelForRun) ONLY when fixup is false (a normal implement
// dispatch) or the read returns ok=false (no pin written: a pre-#1164 fix-up),
// keeping those paths byte-identical to today.
func (s *Server) resolveImplementDispatchModel(ctx context.Context, runRow *run.Run, stage *run.Stage, fixup bool) ResolvedModel {
	if fixup {
		if pinned, ok := s.fixupResolvedModelFromAudit(ctx, runRow.ID, stage.ID); ok {
			return pinned
		}
	}
	return s.resolveImplementModelForRun(ctx, runRow)
}

// verifyPromptSignature reads the X-Fishhawk-Signature header and
// validates it against sha256("prompt:" + stage_id) using the
// run's stored public key. Returns true on success; on failure
// writes the response and returns false so the caller short-circuits.
func (s *Server) verifyPromptSignature(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID) bool {
	sigHeader := r.Header.Get("X-Fishhawk-Signature")
	if sigHeader == "" {
		s.writeError(w, r, http.StatusUnauthorized, "signature_missing",
			"X-Fishhawk-Signature header is required", nil)
		return false
	}
	signature, err := hex.DecodeString(sigHeader)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
			"X-Fishhawk-Signature is not valid hex",
			map[string]any{"error": err.Error()})
		return false
	}

	message := promptCanonicalMessage(stageID)
	if err := s.cfg.SigningRepo.Verify(r.Context(), runID, message, signature); err != nil {
		switch {
		case errors.Is(err, signing.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "signing_key_not_found",
				"no signing key issued for this run", map[string]any{"run_id": runID.String()})
		case errors.Is(err, signing.ErrExpired):
			s.writeError(w, r, http.StatusUnauthorized, "signing_key_expired",
				"signing key TTL has passed", map[string]any{"run_id": runID.String()})
		case errors.Is(err, signing.ErrSignatureInvalid):
			s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
				"signature does not match the run's stored public key", nil)
		default:
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"signature verification failed", map[string]any{"error": err.Error()})
		}
		return false
	}
	return true
}

// PromptCanonicalMessage exposes the canonical message the prompt
// endpoint signs over so the runner can derive the same bytes
// without re-implementing the format.
func PromptCanonicalMessage(stageID uuid.UUID) []byte {
	return promptCanonicalMessage(stageID)
}

func promptCanonicalMessage(stageID uuid.UUID) []byte {
	return signing.ComputeMessage([]byte("prompt:" + stageID.String()))
}

// loadApprovedPlanForRun returns the plan stage's most-recent
// kind=plan, schema_version=standard_v1 artifact for the run, decoded
// into a *plan.Plan. Returns (nil, nil) when no such artifact exists
// (race between plan upload and implement dispatch, or a manual run
// with no plan stage). The implement-stage prompt builder treats nil
// as "no plan available" and falls back to the issue-only template.
//
// CI-failure retry runs (#279 / E16) intentionally skip the plan
// stage — their implement stage is meant to re-run against the
// parent's already-approved plan. When the current run has no plan
// stage of its own, we walk ParentRunID upward until we find a run
// that does (or until the chain ends). The walk is capped at
// retryPlanChainDepth so a corrupt parent_run_id cycle can't loop
// forever.
//
// Errors are returned to the caller only when the underlying repo
// IO fails — a missing or malformed plan logs and yields nil so the
// prompt fetch stays robust against the kinds of mid-flight states
// the runner sees during re-tries.
func (s *Server) loadApprovedPlanForRun(ctx context.Context, runID uuid.UUID) (*plan.Plan, error) {
	if s.cfg.ArtifactRepo == nil || s.cfg.RunRepo == nil {
		return nil, nil
	}
	current := runID
	for depth := 0; depth < retryPlanChainDepth; depth++ {
		p, found, err := s.tryLoadPlanForRun(ctx, current)
		if err != nil {
			return nil, err
		}
		if found {
			return p, nil
		}
		// No plan stage on this run; walk to the parent.
		runRow, err := s.cfg.RunRepo.GetRun(ctx, current)
		if err != nil {
			return nil, fmt.Errorf("get run for parent walk: %w", err)
		}
		if runRow.ParentRunID == nil {
			return nil, nil
		}
		current = *runRow.ParentRunID
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parent-walk hit depth cap",
		slog.String("run_id", runID.String()),
		slog.Int("max_depth", retryPlanChainDepth))
	return nil, nil
}

// calibrationHintMinSamples is the minimum number of historical implement-
// stage samples required before the calibration hint is appended to the
// plan-stage prompt. Below this threshold the section is silently omitted.
const calibrationHintMinSamples = 5

// resolveCalibrationHint loads runtime_observed audit entries for the
// workflow, filters to implement-stage samples, and computes calibration
// statistics. Returns nil when the AuditRepo is unconfigured, when RunRepo
// is nil (can't resolve workflow_id per entry), or when the sample count
// is below calibrationHintMinSamples. Errors degrade gracefully — the
// caller logs at WARN and proceeds with a hint-free prompt.
func (s *Server) resolveCalibrationHint(ctx context.Context, workflowID string) (*prompt.CalibrationHint, error) {
	if s.cfg.AuditRepo == nil {
		return nil, nil
	}
	const runtimeObservedCategory = "runtime_observed"
	cat := runtimeObservedCategory
	entries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &cat})
	if err != nil {
		return nil, fmt.Errorf("list runtime_observed entries: %w", err)
	}
	var samples []runtimeObservedPayload
	for _, e := range entries {
		var p runtimeObservedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.StageType != "implement" {
			continue
		}
		if e.RunID == nil || s.cfg.RunRepo == nil {
			continue
		}
		runRow, err := s.cfg.RunRepo.GetRun(ctx, *e.RunID)
		if err != nil || runRow.WorkflowID != workflowID {
			continue
		}
		samples = append(samples, p)
	}
	result := computeCalibration(workflowID, "implement", samples)
	if result.Samples < calibrationHintMinSamples {
		return nil, nil
	}
	bands := make(map[string]prompt.CalibrationBand, len(result.ConfidenceBandAccuracy))
	for level, b := range result.ConfidenceBandAccuracy {
		bands[level] = prompt.CalibrationBand{Samples: b.Samples, WithinScale: b.Within1p5x}
	}
	return &prompt.CalibrationHint{
		Samples:          result.Samples,
		CalibrationRatio: result.CalibrationRatio,
		ActualP50Minutes: result.ActualP50Minutes,
		ActualP95Minutes: result.ActualP95Minutes,
		ConfidenceBands:  bands,
	}, nil
}

// retryPlanChainDepth caps the parent-walk in loadApprovedPlanForRun.
// In practice an auto-retry chain is at most a handful of links
// (max_retries defaults to 1); 8 is generous and bounds a corrupt
// cycle without imposing on legitimate workflows.
const retryPlanChainDepth = 8

// tryLoadPlanForRun looks for a standard_v1 plan artifact on the
// single run identified by runID. Returns (plan, true, nil) on a
// hit; (nil, false, nil) when the run has no plan stage or its plan
// stage has no usable plan artifact (caller should walk to parent);
// (nil, false, err) on repo IO failure.
func (s *Server) tryLoadPlanForRun(ctx context.Context, runID uuid.UUID) (*plan.Plan, bool, error) {
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, false, fmt.Errorf("list stages for run: %w", err)
	}
	var planStageID uuid.UUID
	for _, st := range stages {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
			break
		}
	}
	if planStageID == uuid.Nil {
		return nil, false, nil
	}
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, planStageID)
	if err != nil {
		return nil, false, fmt.Errorf("list plan stage artifacts: %w", err)
	}
	var picked *artifact.Artifact
	for _, a := range arts {
		if a.Kind != artifact.KindPlan {
			continue
		}
		if a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
			picked = a
		}
	}
	if picked == nil {
		return nil, false, nil
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: plan unmarshal failed",
			slog.String("run_id", runID.String()),
			slog.String("artifact_id", picked.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil, false, nil
	}
	return &p, true, nil
}

// emitPlanMissingForImplement records the case where an implement-
// stage prompt was served without an approved plan. It's not an
// error in the HTTP sense — the runner gets a usable issue-only
// prompt — but the audit log should capture the gap so reviewers can
// tell whether the agent was working off the plan they approved.
//
// Best-effort: a failure to append the audit entry doesn't unwind
// the prompt response. Logged at warn level for operator visibility.
func (s *Server) emitPlanMissingForImplement(ctx context.Context, runID, stageID uuid.UUID) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id":   runID.String(),
		"stage_id": stageID.String(),
		"reason":   "no standard_v1 plan artifact found for the run's plan stage at implement-prompt fetch time",
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_missing_for_implement",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: append plan_missing_for_implement failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// Unresolved reasons fillIssueContext returns (E45.42 / #3347). Each names
// the rung of the resolution ladder that left the trigger with NEITHER a
// title NOR a body; the prompt handlers record the reason on the
// issue_context_unresolved audit row so an operator can tell a missing
// credential from a forge that could not be resolved from a fetch that
// failed, instead of every shape landing on one silent "(no issue context
// provided)" prompt.
const (
	// issueContextReasonNoCredential: the run carries no usable credential
	// scope — a github-family run with a nil/zero installation_id, or a
	// non-GitHub run with an empty installation_ref.
	issueContextReasonNoCredential = "no_credential"
	// issueContextReasonForgeUnresolved: issueOpsFor returned nil for the
	// run's forge family (resolver error, nil/typed-nil forge, or a forge
	// lacking forge.IssueOperations); or, for a github-family run, the
	// issueGetter is nil (E45.45 / #3461 — a GitLab-only fishhawkd with no
	// GitHub App configured). A server misconfiguration.
	issueContextReasonForgeUnresolved = "forge_unresolved"
	// issueContextReasonFetchFailed: the forge fetch of the issue itself
	// errored (comments are best-effort and never produce this reason).
	issueContextReasonFetchFailed = "fetch_failed"
	// issueContextReasonCachedContextEmpty: the run row's cached
	// IssueContext was present but carried neither a title nor a body.
	issueContextReasonCachedContextEmpty = "cached_context_empty"
	// issueContextReasonFetchedContextEmpty: the forge fetch of the issue
	// itself SUCCEEDED but the returned issue carried neither a title nor a
	// body (#3436) — the fetched-shape mirror of
	// issueContextReasonCachedContextEmpty. Decided at the end of the
	// fetch branch, after the best-effort comment fetch, on both the
	// comment-success and comment-error paths, so fetched comments and the
	// browse URL still reach the trigger.
	issueContextReasonFetchedContextEmpty = "fetched_context_empty"
	// issueContextReasonRepoUnparseable: the run's Repo could not be split
	// into a forge repo reference.
	issueContextReasonRepoUnparseable = "repo_unparseable"
)

// issueContextUnresolvedCategory is the audit category
// emitIssueContextUnresolved writes (E45.42 / #3347). Registered in
// backend/internal/audit/categories.go.
const issueContextUnresolvedCategory = "issue_context_unresolved"

// fillIssueContext populates the trigger's IssueTitle, IssueBody,
// IssueComments and IssueURL, FORGE-NEUTRALLY since E45.42 / #3347. It
// returns "" when the context resolved (title OR body populated) and
// otherwise one of the issueContextReason* constants naming the rung that
// left both empty; the caller records that on an issue_context_unresolved
// audit row. The prompt still renders either way — enforcing an issue
// context is E45.40's, not this function's.
//
// The forge family is derived by runForge (fail-closed: gitlab on EITHER a
// "gitlab:<id>" installation_ref OR the gitlab_ci runner kind).
//
// Title/body/comments resolution order (#415, #618, #621):
//  1. The run row's cached IssueContext — present when the CLI ran
//     `gh issue view` at run-create time and shipped the payload inline, or
//     the operator passed issue_context. Used as-is; no forge call. On a
//     PLAN stage the handlers first refresh it from the live forge when the
//     run holds a credential (#5219, issue_context_refresh.go), passing an
//     in-memory copy of the row here; the persisted snapshot never changes.
//  2. github family: the webhook-dispatched path — fetch via the GitHub App
//     installation token through the issueGetter seam (byte-for-byte the
//     pre-#3347 path; it NEVER consults cfg.ForgeResolver). A nil issueGetter
//     (E45.45 / #3461 — a GitLab-only fishhawkd with no GitHub App
//     configured) degrades to issueContextReasonForgeUnresolved rather than
//     dereferencing nil, checked after the credential check so a
//     credential-less run still reports no_credential.
//     Any other family: resolve forge.IssueOperations through the shared
//     issueOpsFor ladder (cfg.ForgeResolver / forge.Get, isNilForge, the
//     capability assertion), authenticate with forge.FromRef(installation_ref)
//     and map FetchIssue / FetchIssueComments onto the trigger exactly as the
//     GitHub branch does. This branch never touches the issueGetter. Both
//     fetch branches treat a successful fetch that returns neither a title
//     nor a body as unresolved (issueContextReasonFetchedContextEmpty,
//     #3436), decided after the best-effort comment fetch on either comment
//     outcome — mirroring cached_context_empty for the fetched shape.
//
// IssueURL ladder, applied ONCE at the end over whatever the branch above
// learned: the cached IssueContext.URL when present → the browse URL the
// forge fetch returned (forge.Issue.HTMLURL: GitHub html_url / GitLab
// web_url) → for a github-family run ONLY, the github.com format string
// derived from repo + number → empty. A non-GitHub run therefore never gets
// a fabricated github.com URL; the link-only renderer omits the URL line.
func (s *Server) fillIssueContext(ctx context.Context, github issueGetter, runRow *run.Run, issueNumber int, trigger *prompt.Trigger) (reason string) {
	family := runForge(runRow)
	var (
		cachedURL  string
		fetchedURL string
	)
	// The URL ladder runs on EVERY exit below, including the unresolved
	// ones, so a partial fetch still leaves the link-only renderer with
	// whatever browse URL is legitimately known.
	defer func() {
		trigger.IssueURL = s.issueContextURL(ctx, family, runRow, issueNumber, cachedURL, fetchedURL)
	}()

	// Branch 1: operator's `gh` fetch at run-create time (or an inline
	// issue_context) pre-populated the row. Prefer this over a fresh forge
	// call so local-runner runs (which lack a credential) get the full
	// prompt context.
	if runRow.IssueContext != nil {
		cachedURL = runRow.IssueContext.URL
		trigger.IssueTitle = runRow.IssueContext.Title
		trigger.IssueBody = runRow.IssueContext.Body
		// Comments (#618): map the cached comment snapshot into the
		// trigger so the plan-stage prompt can render comment-borne
		// refinements. Branch 2 fetches comments to populate the same shape.
		for _, c := range runRow.IssueContext.Comments {
			trigger.IssueComments = append(trigger.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
		s.warnOverCapComments(ctx, runRow, issueNumber, trigger.IssueComments)
		if trigger.IssueTitle == "" && trigger.IssueBody == "" {
			return issueContextReasonCachedContextEmpty
		}
		return ""
	}

	if family != forgeNameGitHub {
		fetchedURL, reason = s.fillIssueContextViaForge(ctx, family, runRow, issueNumber, trigger)
		return reason
	}

	// Branch 2, github family: webhook-dispatched runs — fetch via the
	// App's installation token. Unchanged from the pre-#415 behavior.
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse repo failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("error", err.Error()),
		)
		return issueContextReasonRepoUnparseable
	}
	if runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return issueContextReasonNoCredential
	}
	if github == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: no GitHub client configured for github-family run",
			slog.String("run_id", runRow.ID.String()),
			slog.Int("issue", issueNumber),
			slog.String("forge", forgeNameGitHub),
		)
		return issueContextReasonForgeUnresolved
	}
	scope := forge.FromGitHubInstallationID(*runRow.InstallationID)
	issue, err := github.GetIssue(ctx, scope, repo, issueNumber)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: get issue failed",
			slog.String("run_id", runRow.ID.String()),
			slog.Int("issue", issueNumber),
			slog.String("error", err.Error()),
		)
		return issueContextReasonFetchFailed
	}
	trigger.IssueTitle = issue.Title
	trigger.IssueBody = issue.Body
	fetchedURL = issue.HTMLURL

	// Comments (#621): fetch the issue's comment thread so webhook-
	// triggered runs render comment-borne refinements identically to
	// branch 1. Best-effort: a fetch error degrades to title+body
	// rather than failing the prompt build (same WARN-and-proceed
	// posture as the GetIssue failure above).
	comments, err := github.ListIssueComments(ctx, scope, repo, issueNumber)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list issue comments failed",
			slog.String("run_id", runRow.ID.String()),
			slog.Int("issue", issueNumber),
			slog.String("error", err.Error()),
		)
	} else {
		for _, c := range comments {
			trigger.IssueComments = append(trigger.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
		s.warnOverCapComments(ctx, runRow, issueNumber, trigger.IssueComments)
	}
	if trigger.IssueTitle == "" && trigger.IssueBody == "" {
		return issueContextReasonFetchedContextEmpty
	}
	return ""
}

// fillIssueContextViaForge is fillIssueContext's branch 2 for a NON-GitHub
// forge family (E45.42 / #3347): credential scope from the run's
// installation_ref, forge.IssueOperations from the shared issueOpsFor
// ladder, the repo split on its last slash (nested GitLab paths), then
// FetchIssue (required) and FetchIssueComments (best-effort) mapped onto
// the trigger. Returns the fetched browse URL (empty when the forge sent
// none — never fabricated) and the unresolved reason: "" on a populated
// fetch, issueContextReasonFetchedContextEmpty (#3436) when the fetch
// succeeded but the issue carried neither a title nor a body, decided after
// the best-effort comment fetch on either comment outcome.
func (s *Server) fillIssueContextViaForge(ctx context.Context, family string, runRow *run.Run, issueNumber int, trigger *prompt.Trigger) (fetchedURL, reason string) {
	if runRow.InstallationRef == nil || *runRow.InstallationRef == "" {
		return "", issueContextReasonNoCredential
	}
	scope := forge.FromRef(*runRow.InstallationRef)
	ops := s.issueOpsFor(family)
	if ops == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: no issue-operations forge configured for family",
			slog.String("run_id", runRow.ID.String()),
			slog.String("forge", family),
			slog.Int("issue", issueNumber),
		)
		return "", issueContextReasonForgeUnresolved
	}
	repo, ok := splitParentRepoRef(runRow.Repo)
	if !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse repo failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("repo", runRow.Repo),
		)
		return "", issueContextReasonRepoUnparseable
	}
	issue, err := ops.FetchIssue(ctx, scope, repo, issueNumber)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: get issue failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("forge", family),
			slog.Int("issue", issueNumber),
			slog.String("error", err.Error()),
		)
		return "", issueContextReasonFetchFailed
	}
	trigger.IssueTitle = issue.Title
	trigger.IssueBody = issue.Body
	fetchedURL = issue.HTMLURL

	comments, err := ops.FetchIssueComments(ctx, scope, repo, issueNumber)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list issue comments failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("forge", family),
			slog.Int("issue", issueNumber),
			slog.String("error", err.Error()),
		)
	} else {
		for _, c := range comments {
			trigger.IssueComments = append(trigger.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
		s.warnOverCapComments(ctx, runRow, issueNumber, trigger.IssueComments)
	}
	if trigger.IssueTitle == "" && trigger.IssueBody == "" {
		return fetchedURL, issueContextReasonFetchedContextEmpty
	}
	return fetchedURL, ""
}

// issueContextURL applies the IssueURL ladder documented on
// fillIssueContext: cached → fetched → (github family ONLY) the github.com
// format string → empty. The github-family guard is the #3347 control: a
// GitLab run with no forge-reported URL renders NO URL rather than a
// fabricated github.com one.
func (s *Server) issueContextURL(ctx context.Context, family string, runRow *run.Run, issueNumber int, cachedURL, fetchedURL string) string {
	if cachedURL != "" {
		return cachedURL
	}
	if fetchedURL != "" {
		return fetchedURL
	}
	if family != forgeNameGitHub {
		return ""
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse repo failed; no issue URL derived",
			slog.String("run_id", runRow.ID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("error", err.Error()),
		)
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/issues/%d", repo.Owner, repo.Name, issueNumber)
}

// emitIssueContextUnresolved records that an issue-anchored run's prompt was
// built with NEITHER an issue title NOR a body (E45.42 / #3347), beside
// emitPlanMissingForImplement: ONE WARN line and, when an AuditRepo is
// configured, ONE issue_context_unresolved audit row carrying the run/stage,
// issue number, forge family and the ladder reason. Not an HTTP error — the
// runner still gets a usable prompt — but the audit log captures that the
// agent worked without the issue's content. One row per prompt build,
// deliberately (both endpoints, every fetch/replay): rows are evidence, not
// state, and dedup would hide a persisting misconfiguration.
//
// Best-effort: a failure to append the audit entry doesn't unwind the
// prompt response; it WARNs and proceeds.
func (s *Server) emitIssueContextUnresolved(ctx context.Context, runRow *run.Run, stageID uuid.UUID, issueNumber int, family, reason string) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: issue context unresolved; prompt built without issue title or body",
		slog.String("run_id", runRow.ID.String()),
		slog.String("stage_id", stageID.String()),
		slog.Int("issue", issueNumber),
		slog.String("forge", family),
		slog.String("reason", reason),
	)
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id":   runRow.ID.String(),
		"stage_id": stageID.String(),
		"issue":    issueNumber,
		"forge":    family,
		"reason":   reason,
		"hint":     "the prompt rendered with no issue title or body; pass issue_context inline at run creation or fix the run's credential/forge wiring",
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runRow.ID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  issueContextUnresolvedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: append issue_context_unresolved failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// warnOverCapComments emits a single greppable WARN when any resolved issue
// comment exceeds prompt.MaxIssueCommentBytes, covering the run paths that have
// no operator tool result to carry the fishhawk_start_run warning — the
// webhook-fetch branch and the campaign-hydrated cached-context branch (both of
// which land the comments on runRow.IssueContext.Comments and flow through
// fillIssueContext, #2946). It logs at most ONE line per prompt build (never per
// comment) and never fails or alters the prompt build — the truncation itself is
// handled by the renderer's elision marker; this only makes it visible in
// fishhawkd's logs. Mirrors the exceeds_rejection_feedback_cap attribute shape.
func (s *Server) warnOverCapComments(ctx context.Context, runRow *run.Run, issueNumber int, comments []prompt.IssueComment) {
	overCap := 0
	largest := 0
	for _, c := range comments {
		if len(c.Body) > prompt.MaxIssueCommentBytes {
			overCap++
			if len(c.Body) > largest {
				largest = len(c.Body)
			}
		}
	}
	if overCap == 0 {
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: issue comment over per-comment cap; truncated with elision marker",
		slog.String("run_id", runRow.ID.String()),
		slog.Int("issue", issueNumber),
		slog.Int("over_cap_comments", overCap),
		slog.Int("largest_comment_bytes", largest),
		slog.Int("cap_bytes", prompt.MaxIssueCommentBytes),
	)
}

// issueGetter returns the configured client cast to the small
// interface the handler needs. Returns nil when GitHub is unset —
// callers MUST tolerate nil (E45.45 / #3461: a GitLab-only fishhawkd
// has no GitHub client and must still serve prompts).
// The promptIssueGetterOverride test seam takes precedence so
// handler tests don't need a real *githubclient.Client.
func (s *Server) issueGetter() issueGetter {
	if s.promptIssueGetterOverride != nil {
		return s.promptIssueGetterOverride
	}
	if s.cfg.GitHub == nil {
		return nil
	}
	return s.cfg.GitHub
}

// appIdentityGetter is the slice of githubclient.Client that
// resolveAppBotIdentity consumes. Defining the interface in the server
// package lets tests substitute a stub without an httptest fake of
// api.github.com — *githubclient.Client satisfies it in production.
type appIdentityGetter interface {
	GetApp(ctx context.Context) (*githubclient.App, error)
	GetUser(ctx context.Context, login string) (*githubclient.User, error)
}

// appIdentityResolver returns the configured client cast to the small
// interface resolveAppBotIdentity needs, or nil when GitHub is unset.
// The appIdentityGetterOverride test seam takes precedence.
func (s *Server) appIdentityResolver() appIdentityGetter {
	if s.appIdentityGetterOverride != nil {
		return s.appIdentityGetterOverride
	}
	if s.cfg.GitHub == nil {
		return nil
	}
	return s.cfg.GitHub
}

// resolveAppBotIdentity returns the GitHub App bot account's git commit
// identity (name, email) for echoing on the prompt response so App-backed
// commits attribute to the App's bot account rather than the runner's
// hardcoded fallback (#722). A SUCCESSFUL result is memoized for the
// process lifetime (the App slug and bot user-id are App-global and
// immutable), so GetApp + GetUser run at most once regardless of how many
// stages dispatch.
//
// Returns ("", "") when GitHub is unconfigured, the App JWT isn't wired
// (dev / CLI client built via New), or any API call fails — and a
// failed/empty resolution is NOT cached, so a transient first-call error
// can't permanently disable dynamic attribution; it is retried on the next
// fetch (the runner falls back to gitops.DefaultAuthorName/Email meanwhile).
// Failures log at WARN — never block the prompt response.
func (s *Server) resolveAppBotIdentity(ctx context.Context) (name, email string) {
	s.appBotIdentityMu.Lock()
	if s.appBotIdentityResolved {
		name, email = s.appBotIdentityName, s.appBotIdentityEmail
		s.appBotIdentityMu.Unlock()
		return name, email
	}
	s.appBotIdentityMu.Unlock()

	// Not yet resolved. Compute outside the lock so concurrent prompt fetches
	// don't serialize on the GetApp/GetUser round-trips; a rare double-compute
	// is harmless (slug/bot-id are stable, so it yields the same result).
	name, email = s.computeAppBotIdentity(ctx)
	if name == "" {
		// Transient/empty resolution is NOT cached — retry on the next fetch
		// so a first-call hiccup can't permanently disable dynamic attribution.
		return "", ""
	}
	s.appBotIdentityMu.Lock()
	s.appBotIdentityName, s.appBotIdentityEmail = name, email
	s.appBotIdentityResolved = true
	s.appBotIdentityMu.Unlock()
	return name, email
}

// computeAppBotIdentity performs the actual GetApp + GetUser resolution.
// Split out from resolveAppBotIdentity so the sync.Once wrapper stays
// trivial. Returns empty strings on any failure (logged at WARN).
func (s *Server) computeAppBotIdentity(ctx context.Context) (name, email string) {
	gh := s.appIdentityResolver()
	if gh == nil {
		return "", ""
	}
	app, err := gh.GetApp(ctx)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: resolve app bot identity: get app failed",
			slog.String("error", err.Error()))
		return "", ""
	}
	if app.Slug == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: resolve app bot identity: app slug empty")
		return "", ""
	}
	login := app.Slug + "[bot]"
	user, err := gh.GetUser(ctx, login)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: resolve app bot identity: get user failed",
			slog.String("login", login), slog.String("error", err.Error()))
		return "", ""
	}
	if user.ID == 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: resolve app bot identity: user id zero",
			slog.String("login", login))
		return "", ""
	}
	name = login
	email = fmt.Sprintf("%d+%s@users.noreply.github.com", user.ID, login)
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: resolved app bot commit identity",
		slog.String("name", name), slog.String("email", email))
	return name, email
}

// resolveAgentTimeout returns the spec-governed timeout in seconds for the
// given run stage. Returns 0 when the workflow spec is absent or unparseable
// — the runner falls back to its own 15-minute constant in that case.
func (s *Server) resolveAgentTimeout(ctx context.Context, runRow *run.Run, stageType run.StageType) int {
	if runRow.WorkflowSpec == nil {
		return 0
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for timeout",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return 0
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return 0
	}
	// Primary match: spec stage ID == string(stageType) (canonical workflow).
	// Fallback: spec stage Type == stageType string.
	var specStage spec.Stage
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			specStage = st
			break
		}
	}
	if specStage.ID == "" {
		for _, st := range wf.Stages {
			if string(st.Type) == string(stageType) {
				specStage = st
				break
			}
		}
	}
	resolved := spec.ResolveStageTimeout(wf, specStage, spec.DefaultStageTimeout)
	// Implement stages get a dynamically-widened runtime kill cap (#523):
	// correctly-scoped work whose actual runtime lands in the deep
	// calibration tail should be allowed to finish rather than being
	// SIGKILLed mid-tail. Every other stage type keeps the spec-resolved
	// value unchanged. Both call sites that pass run.StageTypeImplement
	// (prompt.go:248/399 wire value and the :226/377 prompt-text hint)
	// flow through here, so the hint and the kill cap can't diverge.
	if stageType == run.StageTypeImplement {
		return int(s.resolveImplementTimeout(ctx, runRow, resolved).Seconds())
	}
	return int(resolved.Seconds())
}

// Dynamic implement-stage timeout terms (#523, #994). The shared
// plan-gate budget (resolvePlanGateBudget) is max(spec budget, p95×1.5)
// clamped to spec×2 — the same number checkPlanBudget enforces at
// approval and the plan-review prompt cites as gate evidence. The
// runtime kill cap (resolveImplementTimeout) builds on that base and
// additionally raises it to predicted×2, so the cap can widen past the
// gate budget but the two can never disagree about the shared terms.
const (
	implementPlanMultiplier       = 2   // plan.predicted_runtime_minutes × 2
	implementP95Multiplier        = 1.5 // calibration implement p95 × 1.5
	implementTimeoutCeilingFactor = 2   // hard ceiling = spec budget × 2
)

// resolvePlanGateBudget computes the shared implement-stage budget (#994):
// the spec-resolved budget raised to the calibration p95×implementP95Multiplier
// when data exists, clamped to spec×implementTimeoutCeilingFactor. Returns
// the resolved value and its source ("spec" | "p95" | "ceiling").
//
// It deliberately EXCLUDES the plan term (predicted×implementPlanMultiplier)
// resolveImplementTimeout adds: feeding the plan's own prediction into the
// budget would make the approval gate self-satisfying — any prediction X
// yields a budget ≥ 2X up to the ceiling, so nothing could ever fail.
//
// Three surfaces consume it so they all cite the same number and source:
// checkPlanBudget (approval gate + 422/audit payloads), resolveImplementTimeout
// (kill-cap base), and runPlanReviews (the plan-review prompt's Budget check
// gate evidence). Fail-open: calibration unavailability leaves the budget at
// the spec-resolved floor. Reuses the memoized implementCalibrationP95
// (60s TTL), so prompt build and approval gate read the same cached p95.
func (s *Server) resolvePlanGateBudget(ctx context.Context, workflowID string, specResolved time.Duration) (time.Duration, string) {
	candidate, source := specResolved, "spec"
	if p95, ok := s.implementCalibrationP95(ctx, workflowID); ok && p95 > 0 {
		if p95Term := time.Duration(p95 * implementP95Multiplier * float64(time.Minute)); p95Term > candidate {
			candidate, source = p95Term, "p95"
		}
	}
	if ceiling := specResolved * implementTimeoutCeilingFactor; candidate > ceiling {
		candidate, source = ceiling, "ceiling"
	}
	return candidate, source
}

// resolveImplementTimeout computes the dynamic wall-clock kill cap for an
// implement stage. It starts from resolvePlanGateBudget's shared base —
// max(spec budget, p95×1.5) clamped to spec×2, the floor, so the timeout
// can never be smaller than the approval-gate budget — raises the candidate
// to predicted_runtime_minutes×2 when an approved plan is loadable, then
// re-clamps the result to spec×implementTimeoutCeilingFactor.
//
// Best-effort throughout: a plan-load or calibration failure leaves the
// candidate at the spec floor. Crucially, at PLAN-stage prompt build there
// is no approved plan yet, so loadApprovedPlanForRun returns nil and the
// plan term falls back to the floor — the implement budget shown to the
// planner stays spec-resolved (no circularity).
func (s *Server) resolveImplementTimeout(ctx context.Context, runRow *run.Run, specResolved time.Duration) time.Duration {
	// Shared base (#994): max(spec, p95×1.5) clamped to spec×2 — the same
	// number checkPlanBudget gates on, so gate and kill cap cannot drift.
	candidate, winner := s.resolvePlanGateBudget(ctx, runRow.WorkflowID, specResolved)

	// Raw p95 term, re-read for the log line below (memoized — the same
	// cached scan resolvePlanGateBudget just consulted).
	var planTerm, p95Term time.Duration
	if p95, ok := s.implementCalibrationP95(ctx, runRow.WorkflowID); ok && p95 > 0 {
		p95Term = time.Duration(p95 * implementP95Multiplier * float64(time.Minute))
	}

	// Plan term: predicted_runtime_minutes × 2. Best-effort — any load
	// failure or absent/zero prediction leaves the candidate at the base.
	if p, err := s.loadApprovedPlanForRun(ctx, runRow.ID); err == nil && p != nil && p.PredictedRuntimeMinutes > 0 {
		planTerm = time.Duration(p.PredictedRuntimeMinutes*implementPlanMultiplier) * time.Minute
		if planTerm > candidate {
			candidate, winner = planTerm, "plan"
		}
	}

	// Re-clamp: a pathological plan estimate cannot produce an unbounded
	// timeout (the base is already clamped).
	if ceiling := specResolved * implementTimeoutCeilingFactor; candidate > ceiling {
		candidate, winner = ceiling, "ceiling"
	}

	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: resolved dynamic implement timeout",
		slog.String("run_id", runRow.ID.String()),
		slog.Int64("spec_budget_seconds", int64(specResolved.Seconds())),
		slog.Int64("plan_term_seconds", int64(planTerm.Seconds())),
		slog.Int64("p95_term_seconds", int64(p95Term.Seconds())),
		slog.Int64("timeout_seconds", int64(candidate.Seconds())),
		slog.String("winner", winner),
	)
	return candidate
}

// verifyGateConfigured reports whether a resolved verify command means the
// runner runs a verify gate after the implement agent finishes (#5148). The
// command comes from resolveVerifyConfig, which reads the run's own
// workflow-spec snapshot and yields "" on any parse or lookup failure, so an
// unresolvable spec selects the prompt's fail-closed arm. Callers also force
// false on a conflict-resolution pass, which runs no project verify.
func verifyGateConfigured(verifyCmd string) bool {
	return verifyCmd != ""
}

// resolveVerifyConfig returns the verify command, timeout (in seconds),
// and max-iterations budget for the given stage from the run's workflow
// spec. Returns ("", 0, 0) when the spec is absent, the stage declares no
// executor.verify block, or the timeout is zero. Mirrors
// resolveAgentTimeout's parse + lookup pattern.
func (s *Server) resolveVerifyConfig(ctx context.Context, runRow *run.Run, stageType run.StageType) (command string, timeoutSecs int, maxIterations int) {
	if runRow.WorkflowSpec == nil {
		return "", 0, 0
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for verify config",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return "", 0, 0
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return "", 0, 0
	}
	var specStage spec.Stage
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			specStage = st
			break
		}
	}
	if specStage.ID == "" {
		for _, st := range wf.Stages {
			if string(st.Type) == string(stageType) {
				specStage = st
				break
			}
		}
	}
	if specStage.Executor.Verify == nil || specStage.Executor.Verify.Command == "" {
		return "", 0, 0
	}
	secs := int(specStage.Executor.Verify.Timeout.Seconds())
	return specStage.Executor.Verify.Command, secs, specStage.Executor.Verify.MaxIterations
}

// diffCoverageConfig is the prompt-response shape of the spec's
// `diff_coverage` constraint (#1888). Mirrors the runner's
// upload.DiffCoverageConfig field-for-field by json tag.
type diffCoverageConfig struct {
	Command            string `json:"command"`
	ReportPath         string `json:"report_path"`
	Format             string `json:"format,omitempty"`
	MinNewLineCoverage int    `json:"min_new_line_coverage"`
	BaseRef            string `json:"base_ref,omitempty"`
}

// resolveDiffCoverageConfig returns the stage's spec-declared
// `diff_coverage` constraint (#1888) for the given stage type, threaded to
// the runner as promptResponse.diff_coverage so it knows what to measure.
// Mirrors resolveVerifyConfig's parse + stage-lookup pattern.
//
// Returns nil on every degradation — nil spec, parse failure, missing
// workflow, missing stage, or a stage that simply does not declare the
// constraint — so a non-declaring workflow's prompt response stays
// byte-identical and the runner runs no coverage command. That is safe
// precisely because it is symmetric: the same spec lookup drives the
// BACKEND's policy.Constraints.DiffCoverage, so a spec the backend cannot
// read yields neither a measurement request nor a gate.
//
// When more than one constraint entry declares diff_coverage the most
// RESTRICTIVE (highest) threshold wins, matching mergeConstraints so the
// runner measures against the same threshold the backend will enforce.
func (s *Server) resolveDiffCoverageConfig(ctx context.Context, runRow *run.Run, stageType run.StageType) *diffCoverageConfig {
	if runRow.WorkflowSpec == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for diff_coverage config",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil
	}
	var out *diffCoverageConfig
	for _, st := range wf.Stages {
		if string(st.Type) != string(stageType) {
			continue
		}
		for _, c := range st.Constraints {
			if c.DiffCoverage == nil {
				continue
			}
			if out == nil || c.DiffCoverage.MinNewLineCoverage > out.MinNewLineCoverage {
				out = &diffCoverageConfig{
					Command:            c.DiffCoverage.Command,
					ReportPath:         c.DiffCoverage.ReportPath,
					Format:             c.DiffCoverage.Format,
					MinNewLineCoverage: c.DiffCoverage.MinNewLineCoverage,
					BaseRef:            c.DiffCoverage.BaseRef,
				}
			}
		}
		break
	}
	return out
}

// gateContainerConfig is the prompt-response shape of a stage's effective
// workflow-v2 `gate_container` declaration (E51.3 / #2136): exactly one
// source — Image, OR Dockerfile + Context — plus Source, which names the
// level that declared it ("stage" or "workflow", spec.GateContainerSource*).
// The runner owns the image policy, pull and build; this is an echo of the
// declaration, never a decision.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names AND options) MUST stay
// byte-identical to the runner's upload.GateContainerConfig
// (runner/internal/upload/upload.go). Pinned by the gate_container_config
// ModeExact pair in backend/internal/wirecontract and by the shared golden
// testdata/wire/gate_container_prompt.json, which this package's emit test
// and the runner's decode test both read.
type gateContainerConfig struct {
	Image      string `json:"image,omitempty"`
	Dockerfile string `json:"dockerfile,omitempty"`
	Context    string `json:"context,omitempty"`
	Source     string `json:"source"`
}

// sliceGateConfig is promptResponse.slice_gate (#5498). FullGatePaths are
// root-anchored doublestar patterns (the workflow spec path, G, doc-check and
// opaque); a scope path matching one forces the full gate. InertPaths are the
// declared-inert patterns. UnavailableReason, when set, is the only member:
// surface_undeclared, invalid_surface:<entry>, surface_incomplete or
// surface_unreadable, and the runner runs the full gate with it as the
// reason.
type sliceGateConfig struct {
	FullGatePaths     []string `json:"full_gate_paths,omitempty"`
	InertPaths        []string `json:"inert_paths,omitempty"`
	UnavailableReason string   `json:"unavailable_reason,omitempty"`
}

// resolveGateContainerConfig returns the stage's effective `gate_container`
// declaration (E51.3 / #2136), threaded to the runner as
// promptResponse.gate_container.
//
// The spec stage is resolved by IDENTITY via specStageForRunStage (the type
// ordinal: the k-th runtime row of a type is the k-th spec stage of that
// type), never first-of-type — two stages of one type may declare different
// images, and the plan-filtered retry/recovery children renumber Sequence.
// `extends` / v2 reuse is already resolved by spec.ParseBytes, so a deriving
// workflow's stage carries its merged block here.
//
// ListStagesForRun is called ONLY when the workflow or one of its stages
// declares gate_container, so an ordinary workflow pays one spec parse and
// never lists stages.
//
// Degradations: a nil spec, a parse failure, a missing workflow, or a
// workflow declaring nothing return nil (the key omitted, byte-identical).
// A stage-list error or a stage that cannot be mapped onto its spec stage
// degrades to the WORKFLOW-level block (nil when the workflow declares none)
// with a warn log: the workflow's declaration still binds every stage that
// does not override it, and the runner's hosted profile refuses rather than
// falls back when a declared image cannot be honoured.
func (s *Server) resolveGateContainerConfig(ctx context.Context, runRow *run.Run, stage *run.Stage) *gateContainerConfig {
	if runRow == nil || runRow.WorkflowSpec == nil || stage == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for gate_container config",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil
	}
	declared := wf.GateContainer != nil
	for _, st := range wf.Stages {
		if st.GateContainer != nil {
			declared = true
			break
		}
	}
	if !declared {
		return nil
	}
	workflowLevel := func(reason string, attrs ...slog.Attr) *gateContainerConfig {
		attrs = append([]slog.Attr{
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("stage_type", string(stage.Type)),
		}, attrs...)
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: gate_container "+reason+"; degrading to the workflow-level declaration", attrs...)
		return toGateContainerConfig(spec.EffectiveGateContainer(wf, spec.Stage{}))
	}
	rows, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		return workflowLevel("list run stages failed", slog.String("error", err.Error()))
	}
	specStage, mapped := specStageForRunStage(wf, rows, stage)
	if !mapped {
		return workflowLevel("stage has no spec stage at its type ordinal")
	}
	return toGateContainerConfig(spec.EffectiveGateContainer(wf, specStage))
}

// toGateContainerConfig converts spec.EffectiveGateContainer's result into
// the wire shape; a nil block is nil.
func toGateContainerConfig(gc *spec.GateContainer, source string) *gateContainerConfig {
	if gc == nil {
		return nil
	}
	return &gateContainerConfig{
		Image:      gc.Image,
		Dockerfile: gc.Dockerfile,
		Context:    gc.Context,
		Source:     source,
	}
}

// resolveExecutorAgentVersionRange returns the stage executor's spec-declared
// agent CLI compatibility range (executor.agent_version, #1743) for the given
// stage type, threaded to the runner as promptResponse.agent_version_range.
// Mirrors resolveVerifyConfig's parse + stage-lookup pattern. Returns the
// empty string on any error (nil spec, missing workflow, parse failure) or an
// absent field so the runner performs no compatibility check — byte-identical
// to today.
func (s *Server) resolveExecutorAgentVersionRange(ctx context.Context, runRow *run.Run, stageType run.StageType) string {
	if runRow.WorkflowSpec == nil {
		return ""
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for agent_version range",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return ""
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return ""
	}
	var specStage spec.Stage
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			specStage = st
			break
		}
	}
	if specStage.ID == "" {
		for _, st := range wf.Stages {
			if string(st.Type) == string(stageType) {
				specStage = st
				break
			}
		}
	}
	return specStage.Executor.AgentVersion
}

// parseIssueRef extracts the issue number from a TriggerRef of the
// form "issue:<n>". Returns (n, true) on match; (0, false) otherwise.
func parseIssueRef(ref string) (int, bool) {
	const prefix = "issue:"
	if !strings.HasPrefix(ref, prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(ref[len(prefix):])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// parseRepoOwnerName splits "owner/name" into a RepoRef. Returns
// an error if the input doesn't contain exactly one slash with
// non-empty segments.
func parseRepoOwnerName(s string) (githubclient.RepoRef, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return githubclient.RepoRef{}, fmt.Errorf("repo %q is not owner/name", s)
	}
	return githubclient.RepoRef{Owner: parts[0], Name: parts[1]}, nil
}

// resolveAgentSelfRetryForStage returns whether the workflow spec opts the
// given stage type into runner-side self-retry on category-A/C failures
// (ADR-023). Mirrors resolveVerifyConfig's parse + lookup pattern. Returns
// false on any error (nil spec, missing workflow, parse failure) so the
// runner degrades gracefully to the pre-ADR-023 behavior.
func (s *Server) resolveAgentSelfRetryForStage(ctx context.Context, runRow *run.Run, stageType run.StageType) bool {
	if runRow.WorkflowSpec == nil {
		return false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for agent_self_retry",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return false
	}
	var specStage spec.Stage
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			specStage = st
			break
		}
	}
	if specStage.ID == "" {
		for _, st := range wf.Stages {
			if string(st.Type) == string(stageType) {
				specStage = st
				break
			}
		}
	}
	return specStage.Executor.AgentSelfRetry
}

// loadPriorRejectionFeedback searches the most-recent prior runs for
// the same trigger_ref and returns the rejection_comment from the newest
// approval_submitted audit entry where decision=reject and
// rejection_comment is non-empty, ALONG WITH the id of the run that
// supplied it (#2680) — the render layer uses that id to build the
// truncation marker's retrieval pointer. Returns (nil, uuid.Nil) when there
// is no matching prior rejection, when RunRepo or AuditRepo is unconfigured,
// or on any error (best-effort, same posture as CalibrationHint). At most 3
// prior runs are inspected to bound audit fan-out; at most 10 runs are
// fetched from the repo in total (Limit=10).
func (s *Server) loadPriorRejectionFeedback(ctx context.Context, repo, triggerRef string, currentRunID uuid.UUID) (*string, uuid.UUID) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return nil, uuid.Nil
	}
	ref := triggerRef
	runs, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		Repo:       repo,
		TriggerRef: &ref,
		Limit:      10,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list runs for prior rejection failed",
			slog.String("trigger_ref", triggerRef),
			slog.String("error", err.Error()),
		)
		return nil, uuid.Nil
	}

	checked := 0
	for _, r := range runs {
		if r.ID == currentRunID {
			continue
		}
		if checked >= 3 {
			break
		}
		checked++

		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, r.ID, "approval_submitted")
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list approval_submitted for prior run failed",
				slog.String("run_id", r.ID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}

		// Scan newest-first (ListForRunByCategory returns entries ordered ASC by ts).
		for i := len(entries) - 1; i >= 0; i-- {
			var payload struct {
				Decision         string `json:"decision"`
				RejectionComment string `json:"rejection_comment"`
			}
			if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
				continue
			}
			if payload.Decision == "reject" && payload.RejectionComment != "" {
				c := payload.RejectionComment
				s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
					"prompt: loaded prior rejection feedback into plan prompt",
					slog.String("prior_run_id", r.ID.String()),
					slog.Int("comment_bytes", len(c)),
					// #2680: greppable server-side signal that the reason will be
					// delivered with an elision marker rather than whole, so a
					// residual drop is visible even when the operator missed the
					// reject-time warning.
					slog.Bool("exceeds_rejection_feedback_cap", len(c) > prompt.MaxRejectionFeedbackBytes),
				)
				return &c, r.ID
			}
		}
	}
	return nil, uuid.Nil
}

// loadPriorSchemaValidationError scans the run's plan_schema_retry audit
// entries (newest-first) and returns the newest entry's validation_error
// (#646). Used by the plan-stage prompt builder to inject a binding "fix
// exactly this" section on a re-dispatched plan attempt after a transient
// schema-validation failure. The payload-key (validation_error) is the
// contract this reader shares with the trySchemaRetry writer in plan.go —
// the cross-boundary seam test guards it from drifting.
//
// Best-effort: returns nil when the AuditRepo is unconfigured, no
// plan_schema_retry entry exists, or on any error (WARN-logged), so the
// prompt fetch stays robust.
func (s *Server) loadPriorSchemaValidationError(ctx context.Context, runID uuid.UUID) *string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "plan_schema_retry")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list plan_schema_retry audit failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	// Scan newest-first (ListForRunByCategory returns entries ordered ASC by ts).
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			ValidationError string `json:"validation_error"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.ValidationError != "" {
			c := payload.ValidationError
			return &c
		}
	}
	return nil
}

// resolveFixupConcerns returns the operator-selected implement-review
// concerns for an implement stage that has been re-opened for a bounded
// fix-up pass (#762), rendered one-per-line for the prompt's binding
// "### Fix-up concerns" section.
//
// It reads the stage_fixup_triggered audit entries the fix-up handler writes
// (server/fixup.go), filters to the current stage, and uses the NEWEST entry
// — a fix-up re-opens the stage to pending and the renderer must reflect the
// most recent trigger. Each entry's `concerns` field is the resolved
// []planreview.Concern set the operator selected; they are formatted by
// fixupConcernLine — "[severity/category] note", with the raising persona and
// an unverified-quote marker inside the bracket for a persona-raised concern
// (E55.10 / #3755) — so the agent sees the full reviewer context.
//
// Each returned prompt.FixupConcern carries AcceptanceDerived = (the persisted
// concern's Provenance == planreview.ConcernProvenanceAcceptance), so the
// prompt renderer routes acceptance-synthesized concerns (ADR-050 / E31.8 /
// #1613) through the untrusted-DATA quarantine envelope while operator/reviewer
// concerns (empty Provenance) render on the unchanged trusted path. Since
// #4284 the entry's `concern_ids` are paired with its `concerns` by
// fixupPromptConcerns (only when the two lengths match), so each concern
// renders under its durable id, and an operator-category concern carries
// Operator — the renderer lists it first and never trims it.
//
// Returns nil when the AuditRepo is unconfigured, the stage carries no fix-up
// trigger (the common, non-fix-up case), or on any error — best-effort, same
// WARN-and-proceed posture as the other prompt resolvers. The concern-scrape
// that the prior #1162 narrowing fed off was removed in #1314: a fix-up now
// retains the full approved plan scope, so the joined concern text no longer
// feeds scope computation.
func (s *Server) resolveFixupConcerns(ctx context.Context, runID, stageID uuid.UUID) (rendered []prompt.FixupConcern) {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list stage_fixup_triggered audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	// Scan newest-first (ListForRunByCategory returns entries ordered ASC by
	// ts) for the first entry bound to this stage with a non-empty concern set.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			Concerns   []planreview.Concern `json:"concerns"`
			ConcernIDs []string             `json:"concern_ids"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: unmarshal stage_fixup_triggered payload failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}
		if len(payload.Concerns) == 0 {
			continue
		}
		rendered = fixupPromptConcerns(payload.Concerns, payload.ConcernIDs)
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded fix-up concerns into implement prompt",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("concern_count", len(rendered)),
		)
		return rendered
	}
	return nil
}

// fixupPromptConcerns maps a fix-up pass's routed concerns onto the prompt
// renderer's shape (#4284). It is the ONE mapping both the prompt-serve
// resolver (resolveFixupConcerns) and the route-time fit check (fixupRouteFit)
// use, so the bytes the route measures are the bytes the agent is served.
//
//   - Text is fixupConcernLine(c); AcceptanceDerived is the acceptance
//     provenance, which routes the concern into the untrusted envelope.
//   - Operator marks an operator-authored concern (category "operator", never
//     acceptance-derived): the renderer lists it first and never trims it.
//   - ID is ids[i] ONLY when len(ids) == len(concerns) — the same pairing rule
//     resolveRoutedFixupConcerns documents. writeFixupAudit writes both arrays
//     from the same selection-order slices, so an aligned pair is exact; on a
//     length mismatch (the deferred-acceptance release, a degraded operator-
//     concern mint, the positional path) every ID stays empty and the concern
//     renders id-less rather than under a misattributed id.
//
// The input order is preserved: the operator-first partition happens inside
// the renderer, after this pairing, so concern_ids alignment never moves.
func fixupPromptConcerns(concerns []planreview.Concern, ids []string) []prompt.FixupConcern {
	aligned := len(ids) == len(concerns)
	out := make([]prompt.FixupConcern, 0, len(concerns))
	for i, c := range concerns {
		acceptance := c.Provenance == planreview.ConcernProvenanceAcceptance
		fc := prompt.FixupConcern{
			Text:              fixupConcernLine(c),
			AcceptanceDerived: acceptance,
			Operator:          c.Category == operatorConcernCategory && !acceptance,
		}
		if aligned {
			fc.ID = ids[i]
		}
		out = append(out, fc)
	}
	return out
}

// fixupConcernLine renders one routed concern for the fix-up prompt's binding
// "### Fix-up concerns" section. A standard-reviewer or legacy (unattributed)
// concern renders as the byte-identical "[severity/category] note" line. A
// persona-raised concern (E55.10 / #3755) names its persona inside the bracket
// — "[severity/category · persona <name>] note" — so the fix-up agent knows
// which reviewer's remit the obligation comes from, and a concern whose quoted
// document passage failed verification at ingest also carries
// " · quote unverified" there, telling the agent the reviewer's citation could
// not be found in the text the server injected (the concern was demoted to
// low for that reason).
func fixupConcernLine(c planreview.Concern) string {
	label := fmt.Sprintf("%s/%s", c.Severity, c.Category)
	if role := strings.TrimSpace(c.ReviewerRole); role != "" && role != concern.ReviewerRoleStandard {
		label += " · persona " + role
	}
	if c.QuoteUnverified {
		label += " · quote unverified"
	}
	return fmt.Sprintf("[%s] %s", label, c.Note)
}

// CategoryFixupReportObligationsDeclared is the audit category the fix-up
// PROMPT-SERVE path appends when it renders a reporting-obligation block
// (#2737). Its payload pins WHICH stage_fixup_triggered entry the served prompt
// derived that block from, by audit Sequence.
//
// It exists because the two derivation sites are separated in time. The prompt
// site resolves the NEWEST stage-bound trigger entry; the implement review
// re-derives later. If a second fix-up were triggered for the same stage in
// between, a newest-first review-time read would derive its declared set from an
// entry the agent's prompt never named — reporting ids the agent never saw, or
// missing ones it did report. Either outcome discredits the signal. So the
// review does NOT re-select: it reads this anchor and resolves the trigger entry
// by its exact Sequence.
const CategoryFixupReportObligationsDeclared = "fixup_report_obligations_declared"

// fixupReportObligationsDeclaredPayload is the anchor payload: the audit
// Sequence of the stage_fixup_triggered entry the served prompt derived its
// obligation block from, plus the ids it named (observability only — the review
// re-derives the authoritative set from the pinned entry rather than trusting
// this list, so there is no persisted duplicate that can drift).
type fixupReportObligationsDeclaredPayload struct {
	TriggerSequence int64    `json:"trigger_sequence"`
	ObligationIDs   []string `json:"obligation_ids"`
}

// resolveFixupReportObligations returns the REPORTING obligations routed with
// this stage's fix-up pass (#2737) — the routed instructions that ask the agent
// to RECORD something on a report surface rather than to change code — together
// with the audit Sequence of the stage_fixup_triggered entry they came from.
//
// atTriggerSequence selects that entry:
//
//   - <= 0 — the PROMPT-SERVE mode: the same predicate resolveFixupConcerns
//     uses, newest-first, the first entry bound to this stage with a non-empty
//     concern set. This is the entry the agent's prompt is rendered from.
//   - > 0 — the REVIEW mode: ONLY the stage-bound entry whose audit Sequence is
//     exactly that value, i.e. the entry the served prompt pinned via its
//     CategoryFixupReportObligationsDeclared anchor. A newer trigger entry
//     appended after the prompt was served is therefore invisible here, which is
//     the whole point: the review joins against the exact entry the agent saw,
//     not against whatever is newest when the review happens to run.
//
// The selected entry's `concerns` notes and `operator_concern` — with the
// router-declared targets recorded beside them (concern_targets /
// operator_concern_target, E83.37 / #4022; absent = code) — are fed to
// fixupobligation.Detect, so the same entry always mints the same `ob-N` ids and
// the same PR-body classification. The entry's `reason` is an audit note and is
// deliberately not decoded (#5561), so it never reaches the prompt; a legacy
// entry's `reason_target` is ignored the same way.
//
// Returns nil when the AuditRepo is unconfigured, the stage carries no fix-up
// trigger (the common, non-fix-up case), no routed instruction carries a
// reporting obligation (the common fix-up case), the pinned Sequence matches no
// entry, or on any error — best-effort, the same WARN-and-proceed posture as the
// other fix-up resolvers. A nil return keeps the fix-up prompt byte-identical
// and emits no signal.
func (s *Server) resolveFixupReportObligations(ctx context.Context, runID, stageID uuid.UUID, atTriggerSequence int64) ([]fixupobligation.Obligation, int64) {
	if s.cfg.AuditRepo == nil {
		return nil, 0
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list stage_fixup_triggered audit for report obligations failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, 0
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		// Review mode: skip every entry but the pinned one. A newer round's
		// entry is passed over rather than silently preferred.
		if atTriggerSequence > 0 && e.Sequence != atTriggerSequence {
			continue
		}
		// The embedded fixupInstructionTargets decodes the router-declared
		// targets the trigger recorded (E83.37 / #4022) from the SAME struct
		// writeFixupAudit wrote them from; an absent key decodes to code, so a
		// pre-#4022 payload re-derives as all-code.
		var payload struct {
			Concerns        []planreview.Concern `json:"concerns"`
			OperatorConcern string               `json:"operator_concern"`
			fixupInstructionTargets
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			// Same tolerance as resolveFixupConcerns: skip a malformed entry.
			continue
		}
		if len(payload.Concerns) == 0 {
			continue
		}
		// The SAME source-slice construction the routing-time PR-body detection
		// uses (buildFixupObligationSources), so the two sites cannot drift on id
		// minting: the ids the operator sees in the routing-time warning are the
		// ids the reviewer sees here (#2782). The RAW concern note is used (not
		// the "[severity/category]" render) so the operator_concern dedupe
		// compares against the minted concern's note text (#2623), and each
		// concern's TRUST provenance rides through so an obligation detected
		// inside an acceptance-synthesized note stays quarantined at every render
		// site (ADR-050 / E31.8 / #1613). The recorded targets ride the same
		// helper, so PRBody here is the routing-time PRBody (E83.37 / #4022).
		obligations := fixupobligation.Detect(
			buildFixupObligationSources(payload.Concerns, payload.OperatorConcern, payload.fixupInstructionTargets))
		if len(obligations) == 0 {
			return nil, 0
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: detected routed reporting obligations on fix-up pass",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("obligation_count", len(obligations)),
			slog.Int64("trigger_sequence", e.Sequence),
		)
		return obligations, e.Sequence
	}
	return nil, 0
}

// recordFixupReportObligationsDeclared appends the CategoryFixupReportObligations
// Declared anchor pinning which stage_fixup_triggered entry the prompt just
// served derived its obligation block from (#2737 concurrency fix-up). Called
// ONLY from the runner-facing prompt-serve path — never from the SPA
// prompt-render preview, which must stay a read.
//
// Best-effort with a WARN, and it refuses to write a non-positive sequence: a
// missing anchor makes the implement-review join resolve nothing and emit no
// signal, which is the fail-SAFE direction for an evidence-only surface. The
// alternative — falling back to a newest-first review-time read — is exactly the
// divergence the anchor exists to prevent.
func (s *Server) recordFixupReportObligationsDeclared(ctx context.Context, runID, stageID uuid.UUID, triggerSequence int64, obligations []fixupobligation.Obligation) {
	if s.cfg.AuditRepo == nil || len(obligations) == 0 {
		return
	}
	if triggerSequence <= 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: fix-up trigger entry carries no audit sequence — skipping the report-obligation anchor",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return
	}
	ids := make([]string, 0, len(obligations))
	for _, ob := range obligations {
		ids = append(ids, ob.ID)
	}
	payload, err := json.Marshal(fixupReportObligationsDeclaredPayload{
		TriggerSequence: triggerSequence,
		ObligationIDs:   ids,
	})
	if err != nil {
		return
	}
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryFixupReportObligationsDeclared,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: append fixup_report_obligations_declared anchor failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()),
		)
	}
}

// resolveFixupReportObligationAnchor returns the stage_fixup_triggered audit
// Sequence the most recently SERVED fix-up prompt derived its obligation block
// from (#2737), or 0 when no prompt for this stage ever rendered one.
//
// The implement review passes this to resolveFixupReportObligations so the join
// is against the exact entry the agent's prompt named. A trigger entry appended
// after that serve has no anchor of its own until ITS prompt is served, so it
// cannot capture an in-flight review.
func (s *Server) resolveFixupReportObligationAnchor(ctx context.Context, runID, stageID uuid.UUID) int64 {
	if s.cfg.AuditRepo == nil {
		return 0
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryFixupReportObligationsDeclared)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list fixup_report_obligations_declared anchor failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return 0
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload fixupReportObligationsDeclaredPayload
		if json.Unmarshal(e.Payload, &payload) != nil {
			continue
		}
		if payload.TriggerSequence > 0 {
			return payload.TriggerSequence
		}
	}
	return 0
}

// fixupReportObligationsForPrompt maps the detected obligations into the prompt
// package's mirror, keeping prompt free of a fixupobligation import.
func fixupReportObligationsForPrompt(obligations []fixupobligation.Obligation) []prompt.FixupReportObligation {
	if len(obligations) == 0 {
		return nil
	}
	out := make([]prompt.FixupReportObligation, 0, len(obligations))
	for _, ob := range obligations {
		out = append(out, prompt.FixupReportObligation{
			ID:        ob.ID,
			Source:    string(ob.Source),
			PRBody:    ob.PRBody,
			Text:      ob.Text,
			Untrusted: ob.Untrusted,
		})
	}
	return out
}

// resolveFixupApplyPatches returns the near-deterministic apply-list (#1165) for
// a fix-up dispatch: one reviewer-emitted unified diff per routed concern, in
// routing order — but ONLY when EVERY routed concern carries a non-empty
// suggested_patch. A single patch-less concern (non-mechanical, or a reviewer
// that declined a diff) makes the whole pass ineligible and returns nil, so the
// runner takes the unchanged agent fix-up path; a partial apply is never
// served. This is the all-or-nothing gate that mirrors fixupApplyEligible on
// the trigger-audit side.
//
// It scans the SAME newest stage_fixup_triggered entry resolveFixupConcerns
// selects (newest-first, first stage-bound entry with a non-empty concern set)
// so the served patches correspond exactly to the rendered fix-up concerns.
// Returns nil when the AuditRepo is unconfigured, the stage carries no fix-up
// trigger, any routed concern lacks a patch, or on any error — best-effort,
// WARN-and-proceed like the other fix-up resolvers; a nil return only means the
// runner re-derives the change with the agent, never a wrong fix.
func (s *Server) resolveFixupApplyPatches(ctx context.Context, runID, stageID uuid.UUID) []fixupApplyPatch {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list stage_fixup_triggered audit for apply patches failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			Concerns []planreview.Concern `json:"concerns"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			// Same tolerance as resolveFixupConcerns: skip a malformed entry.
			continue
		}
		if len(payload.Concerns) == 0 {
			continue
		}
		patches := make([]fixupApplyPatch, 0, len(payload.Concerns))
		for _, c := range payload.Concerns {
			if strings.TrimSpace(c.SuggestedPatch) == "" {
				// Not every routed concern carries a patch → ineligible. Bail to
				// the agent path rather than serve a partial apply-list.
				s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
					"prompt: fix-up not apply-eligible (a routed concern lacks a suggested_patch); agent path",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
				)
				return nil
			}
			patches = append(patches, fixupApplyPatch{Patch: c.SuggestedPatch})
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: serving near-deterministic fix-up apply-list",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("patch_count", len(patches)),
		)
		return patches
	}
	return nil
}

// resolveFixupPriorDiff returns the prior implement commit's diff for a fix-up
// pass (#1163): the full unified-diff patch and the rendered changed-file list,
// sourced from the stage's newest REDACTED trace bundle via the same
// pickRedactedTraceHash + TraceStore.Get + bundle.ExtractDiff seam the
// implement-review prompt consumes (server/trace.go). Injected into the slim
// fix-up prompt so the fresh fix-up agent sees the change it is amending without
// cold-re-exploring the repo. On a decomposed parent whose newest bundle came
// from an earlier parent fix-up, that bundle's diff is the earlier fix-up's
// INCREMENT over the consolidated head, not the whole fan-in diff, because the
// runner measures a parent fix-up's git_diff from the tip it checked out
// (fixup_policy_increment, #4391).
//
// Both return values are populated together on the success path — the changed-
// file list (the second value, trigger.FixupPriorDiffFiles) is ALWAYS returned
// alongside the patch whenever the bundle carries a diff, NOT only when the patch
// is oversize/absent. writeFixupPriorDiff renders that list as an explicit
// concern-relevant focus block on every fix-up dispatch (#1724), IN ADDITION to
// the inline patch, so the slim prompt always carries the concern-relevant files
// without narrowing scope.files (#1314 keeps the effective fix-up scope whole).
//
// The redacted bundle is pre-redacted by the runner and carries only repo-code
// diff — never IssueBody / IssueComments — so feeding it to the network-and-
// state-capable implement agent upholds the never-re-ingest invariant (ADR-029).
// The Variant is pinned to VariantRedacted (never the raw variant) for exactly
// this reason.
//
// Returns ("", "") when AuditRepo or TraceStore is unconfigured, no redacted
// trace exists for the stage, the bundle has no git_diff event (ErrNoDiffEvent),
// or on any list / get / read / extract error — best-effort WARN-and-proceed,
// the same posture as the other fix-up resolvers; it never blocks the dispatch.
func (s *Server) resolveFixupPriorDiff(ctx context.Context, runID, stageID uuid.UUID) (patch, fileList string) {
	if s.cfg.AuditRepo == nil || s.cfg.TraceStore == nil {
		return "", ""
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "trace_uploaded")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list trace_uploaded audit for fixup prior diff failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return "", ""
	}
	hash, ok := pickRedactedTraceHash(entries, stageID)
	if !ok {
		// No redacted trace for this stage yet — nothing to amend against.
		return "", ""
	}
	body, err := s.cfg.TraceStore.Get(ctx, tracestore.BundleRef{
		RunID:       runID,
		Variant:     tracestore.VariantRedacted,
		ContentHash: hash,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: get redacted trace bundle for fixup prior diff failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return "", ""
	}
	defer func() { _ = body.Close() }()
	bundleBytes, err := io.ReadAll(body)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: read redacted trace bundle for fixup prior diff failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return "", ""
	}
	diff, err := bundle.ExtractDiff(bundleBytes)
	if err != nil {
		// ErrNoDiffEvent (older bundle / no diff) and any parse error degrade to
		// no injection — the slim prompt simply omits the section.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: extract diff from redacted trace for fixup prior diff failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return "", ""
	}
	return diff.Patch, renderDiffForReview(diff)
}

// resolveStageGateEvidence loads the stage's own committed-tree gate evidence
// out of its newest REDACTED trace bundle (#3042), reusing the exact
// ListForRunByCategory("trace_uploaded") -> pickRedactedTraceHash ->
// TraceStore.Get -> bundle.Extract* seam resolveFixupPriorDiff uses.
//
// It exists for the fix-up re-review backstop (maybeBackstopFixupReReview),
// which dispatches from the fixup_pushed PUSH REPORT and therefore has no
// bundle in hand at its call site. The trace-time hook (#793) — the only other
// path that extracts gate_evidence — is deliberately SKIPPED for a push_fixup
// manifest, so before this every fix-up re-review reached the implement
// reviewers with NO verify tail and no verify summary at all, and they correctly
// but unresolvably re-raised the same unverifiable-evidence concern against each
// new head.
//
// ORDERING (binding condition 3, resolved EXPLICITLY here rather than left as a
// pre-seeded test's implicit assumption). The fix-up stage ships its trace
// BEFORE the push report reaches the backend — that is the #794 forward gate: a
// push_fixup stage is held in `running` at trace-upload time precisely so the
// later /pull-request report can drive the terminal transition. So on the normal
// path the trace_uploaded audit row and the bundle are both durable by the time
// this runs. This function does NOT verify that ordering and cannot: it reads
// the audit ledger at one instant. A trace_uploaded row that lands LATE — after
// the push report — degrades to (nil, "no_redacted_trace_for_stage") and the
// reviewer gets the named-absence block instead of the verify tail. That is an
// ACCEPTED, NAMED failure mode: the round is honest about what it does not have
// rather than silently omitting the section, which is the defect this change
// closes.
//
// The redacted variant is pinned (never the raw one) for the same ADR-029
// reason resolveFixupPriorDiff documents: the redacted bundle is pre-redacted by
// the runner and carries only repo-derived gate output, never IssueBody /
// IssueComments.
//
// On a FULL success returns (evidence, ""). Every LOAD degrade returns
// (nil, reason) with one DISTINCT machine literal per branch —
// trace_store_not_wired, trace_list_failed, no_redacted_trace_for_stage,
// trace_fetch_failed, trace_read_failed, no_gate_evidence_in_trace,
// gate_evidence_parse_failed — so the caller can render an explicit named
// absence. Every branch logs and returns; this helper NEVER blocks or fails a
// dispatch.
//
// PARTIAL evidence is a THIRD outcome, not a success (#3042 fix-up). A bundle
// can parse cleanly and yet carry NO verify tail at all — a counterfactual-only
// or scope-facts-only gate_evidence payload is well-formed, and a stage whose
// verify never ran emits exactly that. Returning ("") there would leave
// VerifyEvidenceUnavailableReason empty, so writeGateEvidence's named-absence
// block (gated on a non-empty reason) would NOT render and the round would be
// back to the silently-omitted verify section this change exists to end. So
// when the mapped evidence has no verify RUN this returns a named reason AND
// stamps that literal onto the returned evidence's
// VerifyEvidenceUnavailableReason — the evidence is still handed over (its
// counterfactuals / scope facts are real and must render), but the missing
// verify tail is NAMED rather than absent. The second return value is therefore
// "the reason the verify tail is unavailable", not "the load failed": a
// non-empty reason with a NON-nil evidence is a partial case, with a nil
// evidence the load-degrade case.
//
// The partial case is itself TWO states, kept apart on purpose (#3042 fix-up
// pass 2) — three verify states THIS FUNCTION can produce, not two. (A FOURTH
// RENDER state, the #3132 decomposed-parent per-slice block, is described at the
// end of this comment; it is never produced here, because a fan-out parent has
// no stage of its own to resolve.)
//
//   - no run AND no summary -> no_verify_runs_in_gate_evidence. There is no
//     committed-tree verify evidence of any kind, so writeGateEvidence renders
//     the NOT-ATTACHED block, which states that compile/test state is
//     UNVERIFIED for this head.
//   - no run but a summary IS present -> no_verify_run_tail_in_gate_evidence.
//     Only the per-command output tail is missing; the summary is REAL
//     committed-tree evidence (weaker than a tail, but not nothing). Rendering
//     the UNVERIFIED block over it would assert something FALSE and would teach
//     the reviewer to distrust a passing summary — a worse defect than the one
//     being fixed. So this literal is DISTINCT and draws its own short note
//     that narrows what is missing without impeaching the summary.
//
// Both render blocks in writeGateEvidence are mutually exclusive on
// VerifySummary's nil-ness. There is a FOURTH verify state (#3132): a DECOMPOSED
// PARENT, whose implement stage is a fan-out that spawns no agent and so has no
// parent-level gate evidence AT ALL by construction. That state renders the
// per-slice block instead, and BOTH named-absence blocks above additionally
// require len(SliceVerify) == 0 — their "this is a transport gap / compile-test
// state is UNVERIFIED" framing is FALSE for a fan-out parent, whose absence is
// structural and whose per-slice committed-tree evidence exists and renders. So
// exactly one of the four states renders.
//
// This function is ALSO called per CHILD run by childSliceVerifyEvidence
// (child_verify_evidence.go), which resolves each fan-out slice's own implement
// stage. It is already run-id and stage-id parameterized, so that is a NEW
// CALLER, not a behavior change — and each of its named degrade / partial
// literals is passed through verbatim onto that slice's row.
func (s *Server) resolveStageGateEvidence(ctx context.Context, runID, stageID uuid.UUID) (*prompt.GateEvidence, string) {
	if s.cfg.AuditRepo == nil || s.cfg.TraceStore == nil {
		return nil, "trace_store_not_wired"
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "trace_uploaded")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list trace_uploaded audit for stage gate evidence failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, "trace_list_failed"
	}
	hash, ok := pickRedactedTraceHash(entries, stageID)
	if !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: no redacted trace for stage gate evidence",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return nil, "no_redacted_trace_for_stage"
	}
	body, err := s.cfg.TraceStore.Get(ctx, tracestore.BundleRef{
		RunID:       runID,
		Variant:     tracestore.VariantRedacted,
		ContentHash: hash,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: get redacted trace bundle for stage gate evidence failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, "trace_fetch_failed"
	}
	defer func() { _ = body.Close() }()
	bundleBytes, err := io.ReadAll(body)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: read redacted trace bundle for stage gate evidence failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, "trace_read_failed"
	}
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	if err != nil {
		// ErrNoGateEvidence is the ordinary older-bundle / no-gate-ran case —
		// INFO, matching the trace handler's silent-degrade posture. Any other
		// error is a real parse failure and WARNs.
		if errors.Is(err, bundle.ErrNoGateEvidence) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: redacted trace carries no gate evidence",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
			)
			return nil, "no_gate_evidence_in_trace"
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: extract gate evidence from redacted trace failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, "gate_evidence_parse_failed"
	}
	// The fold record reconciles the review-presentation drift surfaces exactly
	// as the trace handler does (#1317); a failure subtracts nothing.
	folded, ferr := bundle.ExtractScopeAmendmentsFolded(bundleBytes)
	if ferr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: extract scope amendments folded for stage gate evidence failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", ferr.Error()),
		)
		folded = nil
	}
	out := gateEvidenceForReview(ev, folded)
	// Partial-bundle paths: the payload parsed fine, but the verify tail is
	// wholly or partly absent. Name it on the evidence itself so
	// writeGateEvidence renders the required named absence instead of omitting
	// the section (see the doc comment). The two partial states are kept APART
	// deliberately — collapsing them onto one literal would assert
	// compile/test-state-UNVERIFIED over a real passing summary.
	if len(out.VerifyRuns) == 0 {
		if out.VerifySummary == nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: redacted trace gate evidence carries no verify runs",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
			)
			out.VerifyEvidenceUnavailableReason = "no_verify_runs_in_gate_evidence"
			return out, "no_verify_runs_in_gate_evidence"
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "prompt: redacted trace gate evidence carries a verify summary but no run tail",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		out.VerifyEvidenceUnavailableReason = "no_verify_run_tail_in_gate_evidence"
		return out, "no_verify_run_tail_in_gate_evidence"
	}
	return out, ""
}

// resolveFixupExpectedHeadSHA returns the run's recorded head SHA — the
// newest head_sha across the run's reported-head ledger entries
// (lineageLedgerCategories: pull_request_opened / child_pushed /
// fixup_pushed), the same audit source buildReportedHeadLedger feeds the
// ADR-035 branch-lineage verifier and resolveLastRunAuthoredHead. A
// fix-up dispatch advertises it as `fixup_expected_head_sha` so the
// runner can verify the PR-branch tip it fetched IS the stage's recorded
// head before invoking the agent (#967).
//
// Returns "" when the AuditRepo is unconfigured, no entry carries a
// head_sha, or on any read error — best-effort WARN-and-proceed, same
// posture as the other prompt resolvers. The runner then skips the SHA
// comparison (checkout only) rather than blocking the pass.
//
// E89.6 / #4574: a Fishhawk-recorded base merge counts as fix-up lineage.
// fishhawk_rebase_run_branch (and the ADR-092 queue's auto-advance) records
// its merge commit as a branch_rebased row, which is not a reported-head
// category, so the seed alone would make every fix-up after a rebase fail the
// runner's ADR-035 tip check (fixup_base_mismatch, run 3fa73698). The seed is
// therefore advanced through the CLEAN branch_rebased / branch_reset rows
// recorded AFTER it (advanceFixupHeadThroughBaseMerges). A rebase alone never
// invents a head: with no seed the field stays "". The acceptance resolvers
// walk the same rows through acceptanceHeadAsOf (#4874), with a sequence-ordered
// seed and a fail-closed read; this fix-up seed keeps its timestamp ordering.
//
// #4856: the walk also reads operator_commit_vouched rows
// (fixupHeadWalkCategories), and a SERVER-VERIFIED fast-forward vouch (one
// carrying prior_head_sha + head_advance_verified:true, isVerifiedVouchAdvance)
// whose prior is the head walked so far advances the expectation to the
// vouched commit. That is the commit fishhawk_reset_run_branch already treats
// as the last run-authored HEAD, so reset and this base check agree. A legacy
// or unverified vouch stays membership-only and moves nothing. recordedFixupHead
// is the strict (error-returning) twin the vouch probe reads.
func (s *Server) resolveFixupExpectedHeadSHA(ctx context.Context, runID, stageID uuid.UUID) string {
	seed, seedSHA := s.newestReportedHead(ctx, runID, stageID, "fixup_expected_head_sha")
	if seed == nil {
		return ""
	}
	return s.advanceFixupHeadThroughBaseMerges(ctx, runID, stageID, seed.Sequence, seedSHA)
}

// resolveConsolidatedFanInHeadSHA resolves a DECOMPOSED PARENT's
// consolidated-branch tip from its OWN integration_commit_recorded audit
// entries (#3091).
//
// A decomposed parent never writes a reported-head ledger entry on its own
// chain: each child's child_pushed/fixup_pushed lands on the CHILD's chain
// (see the decomposition-awareness note on buildReportedHeadLedger), and the
// consolidated PR is opened by the orchestrator, which emits
// consolidated_pr_opened with a pull_request_url-only payload — no SHA. So
// resolveNewestReportedHeadSHA resolves "" for such a run and the acceptance
// dispatch would ship an empty expectation. The fan-in DOES record each
// "Integrate slice N" merge commit incrementally as
// integration_commit_recorded{merge_sha} (lineageIntegrationCommitCategory,
// #1806), and each such merge commit becomes the consolidated branch tip, so
// the NEWEST recorded merge IS the consolidated head.
//
// Ordering is by SEQUENCE (the chain's monotone append order), not timestamp:
// the fan-in writes these entries in merge order within one pass, and the
// dispatch-anchored caller compares against a sequence anchor.
//
// When bounded is true only entries with Sequence <= maxSeq are candidates —
// the acceptanceValidatedHeadSHA semantics, where a merge recorded AFTER the
// acceptance dispatch must never re-bind the verdict to a tree the stage did
// not validate. When bounded is false every entry is a candidate.
//
// Returns ("", false) on an unconfigured AuditRepo, a read error, no entries,
// or no entry carrying a non-empty merge_sha — the same WARN-and-omit posture
// as every other prompt resolver, so an unreadable ledger degrades to today's
// empty answer and the fail-closed dispatch gates take over.
func (s *Server) resolveConsolidatedFanInHeadSHA(ctx context.Context, runID uuid.UUID, maxSeq int64, bounded bool) (string, bool) {
	if s.cfg.AuditRepo == nil {
		return "", false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, lineageIntegrationCommitCategory)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: list integration_commit_recorded entries failed; no consolidated fan-in head",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return "", false
	}
	if bounded {
		entries = rowsAtOrBefore(entries, maxSeq)
	}
	newest, newestSHA := newestFanInHead(entries)
	if newest == nil {
		return "", false
	}
	return newestSHA, true
}

// acceptanceHeadForRun resolves ONE run's acceptance merge-candidate head
// through acceptanceHeadAsOf, unbounded (#4874): the newest row by CHAIN
// SEQUENCE across the run's reported-head ledger rows and its consolidated
// fan-in integration_commit_recorded rows, advanced through the clean recorded
// base merges after it. A late integration row newer than a reported head
// therefore wins, and a reported head newer than every integration row wins;
// neither set is subordinate. The integration category is read beside
// lineageLedgerCategories and does NOT widen it or
// auditcomplete.HeadReportCategoriesByPrecedence, which are shared with the
// audit-check publisher and the branch-lineage guard.
//
// When the chosen seed is an integration row it logs the existing INFO line
// naming the walked head. A read error WARNs and answers "" (the dispatch gates
// then refuse acceptance_expected_head_unresolved); no seed keeps the existing
// "no reported-head audit entry found" WARN.
func (s *Server) acceptanceHeadForRun(ctx context.Context, runID, stageID uuid.UUID) string {
	res, err := s.acceptanceHeadResolved(ctx, runID, 0, false)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: resolve acceptance head failed; omitting field",
			slog.String("field", "acceptance_expected_head_sha"),
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return ""
	}
	if res.head == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: no reported-head audit entry found; omitting field",
			slog.String("field", "acceptance_expected_head_sha"),
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return ""
	}
	if res.fanInSeed {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: acceptance head resolved from the consolidated fan-in ledger",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("head_sha", res.head),
		)
	}
	return res.head
}

// resolveAcceptanceExpectedHeadSHA returns the run's merge-candidate
// identity — acceptanceHeadForRun's sequence-ordered seed across the
// reported-head and consolidated fan-in rows, walked through clean recorded
// base merges (#4874) — advertised on acceptance
// dispatches as `acceptance_expected_head_sha` (E31.18 / #1569) so the
// runner's pre-spawn target-identity gate can verify the declared acceptance
// target serves the merge candidate (its /healthz git_sha) rather than a
// stale build.
//
// Same "" posture: unconfigured AuditRepo, empty ledger + empty fan-in ledger,
// or read error all WARN-and-omit. Since #3091 an omitted expectation is NOT
// warn-and-proceed at the dispatch gates: both the verb gate and the runner
// gate refuse (acceptance_expected_head_unresolved), because a verdict bound
// to no tree is unfalsifiable.
//
// RELEASE ARM PRECEDENCE (E35.2 / #1599). resolvePostDeployExpectedSHA runs
// FIRST: when the stage consumes a deployment — or when it cannot be
// determined whether it does — its answer is returned VERBATIM, "" included,
// and the reported-head ledger is never consulted. The deployed commit SHA is
// what a post-deploy acceptance stage validates; a reported head there would
// name a PR candidate the deployed host may not serve. Only a stage positively
// known NOT to consume a deployment reaches acceptanceHeadForRun below, whose
// answer is byte-identical to before #1599.
func (s *Server) resolveAcceptanceExpectedHeadSHA(ctx context.Context, runID, stageID uuid.UUID) string {
	if sha, applies := s.resolvePostDeployExpectedSHA(ctx, runID, stageID); applies {
		return sha
	}
	return s.acceptanceHeadForRun(ctx, runID, stageID)
}

// resolveAcceptanceExpectedHeadSHAWalkingParents resolves the acceptance
// merge-candidate head SHA with a ParentRunID fallback (#2028): it runs the
// own-run resolution FIRST — the same release-arm-then-acceptanceHeadForRun
// sequence resolveAcceptanceExpectedHeadSHA performs — and returns its result
// verbatim when non-empty (BYTE-IDENTICAL to the top-level path). Only when the own-run
// ledger resolves "" AND r.ParentRunID != nil does it walk ParentRunID upward,
// re-running the same chain-then-consolidated resolution (acceptanceHeadForRun)
// against each ancestor's runID until a non-empty head resolves, ParentRunID is
// nil, or retryPlanChainDepth is hit.
//
// It mirrors loadApprovedPlanForRun's parent walk so a plan-stageless recovery
// child — whose implement lineage was recorded under the PARENT runID — carries
// its ancestor's non-empty merge-candidate head instead of shipping an empty
// expected_head_sha (which since #3091 makes the #1953 dispatch verb REFUSE
// with acceptance_expected_head_unresolved rather than spawn). The walk is a
// PURE fallback: a top-level run
// (ParentRunID==nil) never enters it, so every own-plan / top-level path is
// unchanged. Preserves the WARN-and-omit "" posture — an exhausted walk returns
// "" exactly as the own-run resolver would.
//
// The RELEASE ARM short-circuits FIRST (E35.2 / #1599): when
// resolvePostDeployExpectedSHA applies, its answer is returned verbatim — ""
// included — with NO ParentRunID walk. An ancestor's reported head names a PR
// candidate, never the build the consumed deploy stage put on the host, so
// walking to it on an unresolved deployment would bind the probe to the wrong
// tree.
func (s *Server) resolveAcceptanceExpectedHeadSHAWalkingParents(ctx context.Context, r *run.Run, stageID uuid.UUID) string {
	if r == nil {
		return ""
	}
	if sha, applies := s.resolvePostDeployExpectedSHA(ctx, r.ID, stageID); applies {
		return sha
	}
	if sha := s.acceptanceHeadForRun(ctx, r.ID, stageID); sha != "" {
		return sha
	}
	if r.ParentRunID == nil || s.cfg.RunRepo == nil {
		return ""
	}
	current := *r.ParentRunID
	for depth := 0; depth < retryPlanChainDepth; depth++ {
		// Each ancestor gets the SAME chain-then-consolidated resolution the
		// own-run path uses (#3091): an ancestor can itself be a decomposed
		// parent whose head lives only in its fan-in ledger.
		if sha := s.acceptanceHeadForRun(ctx, current, stageID); sha != "" {
			return sha
		}
		runRow, err := s.cfg.RunRepo.GetRun(ctx, current)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: acceptance head parent-walk get run failed; omitting field",
				slog.String("run_id", current.String()),
				slog.String("error", err.Error()))
			return ""
		}
		if runRow.ParentRunID == nil {
			return ""
		}
		current = *runRow.ParentRunID
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: acceptance head parent-walk hit depth cap; omitting field",
		slog.String("run_id", r.ID.String()),
		slog.Int("max_depth", retryPlanChainDepth))
	return ""
}

// scopeCompletenessDecisionInvalidatorCategories is the audit-category set
// resolveHeldCommitExemption walks to find THIS stage's newest terminal
// implement outcome. It is a DECISION-plus-INVALIDATOR set, not just the three
// scope_completeness_* lifecycle kinds: like pushCheckpointCategories it must
// contain every category that can SUPERSEDE an `exempted` decision, not only
// the three that record the park's own lifecycle. The three scope_completeness_*
// kinds are the decision carriers; pull_request_opened / fixup_pushed /
// child_pushed are the invalidators — a stage that opened its PR, pushed a
// fix-up, or pushed a child AFTER an earlier exempt has moved past that
// exemption, and the newest-wins comparison below is what makes the gate
// self-invalidating rather than incidentally correct: with only the three
// lifecycle kinds a superseding pull_request_opened / fixup_pushed / child_pushed
// never demotes a stale `exempted`, so the gate would re-emit the held-commit
// fields on a later dispatch (the #2630 sticky re-entry). The newestParked walk
// below stays restricted to CategoryScopeCompletenessParked, so widening this
// list does NOT change which entry supplies the #2563 base-SHA fallback.
//
// CategoryStageAmendmentParkResumed (#5412) is an invalidator too: an
// amendment-park resume re-runs the agent from base, so a stale
// scope_completeness_exempted entry from an earlier episode on the same stage
// must never make the resumed dispatch open a PR from an old held commit.
var scopeCompletenessDecisionInvalidatorCategories = []string{
	CategoryScopeCompletenessParked,
	CategoryScopeCompletenessExempted,
	CategoryScopeCompletenessFailed,
	CategoryScopeCompletenessAmended,
	CategoryStageAmendmentParkResumed,
	"pull_request_opened",
	"fixup_pushed",
	"child_pushed",
}

// resolveHeldCommitExemption is the emission GATE for the four exempt
// prompt-response fields (#2501, base SHA added by #2563). It returns ok=true —
// and the held commit's SHA + branch + base SHA — only when ALL of the
// following hold:
//
//   - the stage is an implement stage carrying a ScopeCompletenessPark, and
//   - the stage has left awaiting_scope_decision (see FAIL-CLOSED below), and
//   - the dispatch is NOT a fix-up (see the fix-up refusal below), and
//   - the NEWEST audit entry for THIS stage across
//     scopeCompletenessDecisionInvalidatorCategories is `exempted`, and
//   - a non-empty base SHA resolves (park field, or the audit fallback below).
//
// FIX-UP REFUSAL (#2630). A fix-up dispatch MUST re-invoke the agent — emitting
// the held-commit fields sends the runner to its pre-agent openHeldCommitPR
// short-circuit, which discards the fix-up prompt it just fetched and re-opens
// the PR from the stale held commit, running none of the fix the operator
// requested (the #2630 sticky re-entry that stranded a stage in `running`). The
// sibling resolvePushCheckpointResume refuses a fix-up too, so both gates serve
// a fix-up no held-commit fields; since #3641 the checkpoint sibling also records
// a verified_tree_discarded row (reason fixup_dispatch) when its resumable
// checkpoint recorded a tree, while this exempt gate's refusal writes no row.
//
// DECOMPOSITION-CHILD REFUSAL (E55.16 / #3916). A child run (DecomposedFrom
// set) never takes the exempt resume: it opens a PR from the held commit, and
// a child must never open a standalone PR for its slice branch.
//
// The newest-wins rule across every category is what makes the gate
// self-invalidating: a re-park after an earlier exempt emits nothing because the
// later `parked` entry wins, AND — with the invalidator categories now in the
// walk — a superseding pull_request_opened / fixup_pushed / child_pushed demotes
// a stale `exempted` so the runner takes its ordinary agent path.
//
// BASE SHA SOURCE ORDER (#2563): (a) park.BaseSHA when non-empty — every park
// recorded since #2563 carries it; (b) fallback — the base_sha of the NEWEST
// scope_completeness_parked audit entry for this stage, read from the same
// category walk this gate already performs. The fallback is what makes an
// ALREADY-parked legacy row resumable: a pre-#2563 park (e.g. #2169's) has an
// empty park.BaseSHA yet its parked audit payload carries base_sha, so it
// resumes instead of re-failing category-B identically after a retry_stage.
// (c) ADR-140 (#5047) D9: a park that reported a required review withholds both
// of those, so an older resolver takes this no-base refusal; only this rung reads
// the true value (requiredReviewBaseFromParked). The obligation the park recorded
// rides on the result, and admitHeldCommitObligation decides whether it is served.
//
// FAIL-CLOSED, deliberately. This gate is the only thing standing between a
// parked stage reachable in `pending` through the widened
// awaiting_scope_decision → pending edge and a PR opened from a commit no
// operator accepted, so every uncertain branch — a nil AuditRepo, a list
// error, no entry for the stage, an empty held SHA/branch, OR no recoverable
// base SHA — WARN-logs and returns ok=false rather than emitting on an
// unproven or unshippable exemption. A missing base SHA fails closed here
// because the runner would otherwise open the PR and then fail category-B
// shipping an artifact the backend rejects (#2563), orphaning the PR.
//
// The `exempted` entry it reads is committed in one transaction with the stage's
// move out of the park (#2559, run.ScopeParkDecider), so a new entry cannot exist
// without its transition. The gate still refuses a stage in
// awaiting_scope_decision itself rather than relying on dispatch admission: the
// prompt handlers serve a parked stage to the SPA preview, and an entry written
// before #2559 may have outlived a failed transition.
func (s *Server) resolveHeldCommitExemption(ctx context.Context, runRow *run.Run, stage *run.Stage, fixup bool) (heldCommitResume, bool) {
	if stage == nil || stage.Type != run.StageTypeImplement || stage.ScopeCompletenessPark == nil {
		return heldCommitResume{}, false
	}
	if stage.State == run.StageStateAwaitingScopeDecision {
		return heldCommitResume{}, false
	}
	// FIX-UP REFUSAL (#2630): a fix-up dispatch carries a fix-up prompt the
	// runner MUST run; emitting the held-commit fields would send it to the
	// pre-agent openHeldCommitPR short-circuit and discard that prompt. Both
	// gates refuse a fix-up and serve it no held-commit fields; since #3641 the
	// sibling resolvePushCheckpointResume also records a verified_tree_discarded
	// row (reason fixup_dispatch) when its resumable checkpoint recorded a tree,
	// while this exempt gate's refusal writes no row.
	if fixup {
		return heldCommitResume{}, false
	}
	// DECOMPOSITION-CHILD REFUSAL (E55.16 / #3916): the exempt resume opens a PR
	// from the held commit, and a child must never open one. A post-#4079
	// runner refuses that kind for a child permanently; refusing here turns the
	// hard runner refusal into an ordinary dispatch. Log-only: no audit row.
	if runRow != nil && runRow.DecomposedFrom != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: decomposed child never resumes through the exempt open-PR path; omitting held-commit exempt fields",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()))
		return heldCommitResume{}, false
	}
	if s.cfg.AuditRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: audit repository unconfigured; omitting held-commit exempt fields",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()))
		return heldCommitResume{}, false
	}
	var newest *audit.Entry
	var newestCategory string
	var newestParked *audit.Entry
	for _, cat := range scopeCompletenessDecisionInvalidatorCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: list scope-completeness audit entries failed; omitting held-commit exempt fields",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()))
			return heldCommitResume{}, false
		}
		for _, e := range entries {
			if e.StageID == nil || *e.StageID != stage.ID {
				continue
			}
			if newest == nil || e.Sequence > newest.Sequence {
				newest = e
				newestCategory = cat
			}
			if cat == CategoryScopeCompletenessParked && (newestParked == nil || e.Sequence > newestParked.Sequence) {
				newestParked = e
			}
		}
	}
	if newest == nil || newestCategory != CategoryScopeCompletenessExempted {
		return heldCommitResume{}, false
	}
	park := stage.ScopeCompletenessPark
	// #2548 BUILD-REQUIRED WITHHOLDING GATE — defence in depth behind the
	// endpoint refusal (server/scope_completeness.go::exemptScopeCompleteness).
	// A build-required park's held commit has a RED committed tree by
	// construction, so emitting the held-commit fields would drive a PR-open
	// from it. The endpoint refuses `exempt` for this class, so an `exempted`
	// entry should be unreachable — but this gate is the last thing between a
	// hand-written, legacy, or otherwise-anomalous exempted entry and that PR,
	// and it fires regardless of how the entry got there.
	if len(park.BuildRequiredPaths) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: exempted entry on a build-required scope-drift park; withholding held-commit fields (this class is exempt-ineligible — its committed tree is red)",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.Int("build_required_path_count", len(park.BuildRequiredPaths)))
		return heldCommitResume{}, false
	}
	if park.HeldCommitSHA == "" || park.RunBranch == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: exempt-resolved park carries no held commit; omitting held-commit exempt fields",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()))
		return heldCommitResume{}, false
	}
	// #2563: resolve the base SHA the exempt resume ships as the artifact's
	// base_sha. Prefer the park field; fall back to the newest parked audit
	// payload so a pre-#2563 legacy park is still resumable.
	base := park.BaseSHA
	if base == "" && newestParked != nil {
		var payload struct {
			BaseSHA string `json:"base_sha"`
		}
		if err := json.Unmarshal(newestParked.Payload, &payload); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: parked audit payload undecodable; omitting held-commit exempt fields",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
			return heldCommitResume{}, false
		}
		base = payload.BaseSHA
	}
	// ADR-140 (#5047) D9: a park reporting a required review withholds base_sha from
	// the two places an older resolver reads, so its retry is one agent pass there.
	// This build reads the true value from the one key that older build ignores.
	if base == "" && newestParked != nil {
		base = requiredReviewBaseFromParked(newestParked, park.HeldCommitSHA)
	}
	if base == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: exempt-resolved park carries no base SHA (park.base_sha empty, no parked-audit fallback); omitting held-commit exempt fields",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()))
		return heldCommitResume{}, false
	}
	// #2570: recover the agent-authored PR text so the resume opens a REAL pull
	// request. Same legacy-row ladder as base_sha above — prefer the park row's
	// own fields, fall back to the newest parked audit payload for a park written
	// before the struct carried them. PER-FIELD (binding condition 4): the
	// fallback fills whichever field the park row left empty, so a park carrying
	// only a title is not discarded.
	//
	// UNRECOVERABLE PR TEXT IS NEVER A REASON TO WITHHOLD THE RESUME. Every
	// branch here degrades to empty and lets the caller synthesize (or the runner
	// fall back to its placeholder); the held-commit fields are emitted
	// regardless. The text is a quality input, not a safety precondition — the
	// fail-closed gates above are about opening a PR from an unintended head.
	prTitle, prBody := park.PRTitle, park.PRBody
	if (prTitle == "" || prBody == "") && newestParked != nil {
		var payload struct {
			PRTitle string `json:"pr_title"`
			PRBody  string `json:"pr_body"`
		}
		if err := json.Unmarshal(newestParked.Payload, &payload); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: parked audit payload undecodable for PR-text recovery; the resume opens with synthesized text",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
		} else {
			if prTitle == "" {
				prTitle = payload.PRTitle
			}
			if prBody == "" {
				prBody = payload.PRBody
			}
		}
	}
	// E83.52 / #4085: a partial-delivery plan resumes with `Refs #N`, not
	// `Closes #N` (heldCommitPRTitleBody's partial branch).
	_, partial := s.partialDeliveryPlan(ctx, runRow.ID)
	title, body := heldCommitPRTitleBody(runRow, prTitle, prBody, partial)
	return heldCommitResume{
		sha: park.HeldCommitSHA, branch: park.RunBranch, baseSHA: base,
		prTitle: title, prBody: body,
		reviewObligation: parkedReviewObligation(newestParked),
		discardTreeSHA:   park.VerifiedTreeSHA,
	}, true
}

// parkedReviewObligation reads the obligation a park recorded. A park with no
// key, or a key that does not decode, proves nothing: it stays unknown and
// admission decides.
func parkedReviewObligation(parked *audit.Entry) *reviewObligation {
	if parked == nil {
		return nil
	}
	var payload struct {
		ReviewObligation *reviewObligation `json:"review_obligation"`
	}
	if err := json.Unmarshal(parked.Payload, &payload); err != nil {
		return nil
	}
	return payload.ReviewObligation
}

// requiredReviewBaseFromParked reads the base a required-review park withheld. It
// answers only for a known-required obligation bound to the held commit, so a
// stray key cannot supply a base for any other park; anything else is empty and
// takes the resolver's existing no-base refusal.
func requiredReviewBaseFromParked(parked *audit.Entry, heldSHA string) string {
	var payload struct {
		ReviewObligation      *reviewObligation `json:"review_obligation"`
		RequiredReviewBaseSHA string            `json:"required_review_base_sha"`
	}
	if err := json.Unmarshal(parked.Payload, &payload); err != nil {
		return ""
	}
	var obligation reviewObligation
	if payload.ReviewObligation != nil {
		obligation = *payload.ReviewObligation
	}
	if reviewObligationKnowledge(&obligation) != obligationKnownRequired {
		return ""
	}
	if obligation.HeadSHA != heldSHA {
		return ""
	}
	return payload.RequiredReviewBaseSHA
}

// admitHeldCommitObligation is the ADR-140 (#5047) D9 admission every resolved
// held-commit resume passes, at both prompt sites. It reports whether the resume
// may be served, and on success leaves the obligation to serve on held. A decline
// is TOTAL: no held-commit field reaches the runner, so the retry is one full
// agent pass, never a resume that loses the required review.
//
//   - A decomposition child or a reverify carrier proves none by construction: a
//     child's ship body has no such field, and a reverify carrier is armed before
//     any delta exists.
//   - A known obligation bound to another head declines. A non-empty set served
//     to a runner lacking the capability declines. Any other known one is served.
//   - An unknown one, which a nil pointer, an absent list and a null list all are,
//     declines where the configured implement review is gating or unreadable, and
//     otherwise proves none.
//
// Knowledge is read before the obligation is dereferenced, so a nil obligation
// stays unknown. Known-none remains runner-attested and the capability advisory;
// neither is a defence against a dishonest reporter (#5078). recordDrop keeps a
// preview render off the audit chain.
func (s *Server) admitHeldCommitObligation(ctx context.Context, r *http.Request, runRow *run.Run, stage *run.Stage, held *heldCommitResume, recordDrop bool) bool {
	decline := func(reason string) bool {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: declining held-commit resume on its review obligation",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("reason", reason))
		if recordDrop {
			s.appendVerifiedTreeDiscarded(ctx, runRow.ID, stage.ID, pushCheckpointPayload{
				Branch: held.branch, HeadSHA: held.sha, VerifiedTreeSHA: held.discardTreeSHA,
			}, reason)
		}
		return false
	}
	provenNone := func() bool {
		held.reviewObligation = &reviewObligation{
			HeadSHA:                     held.sha,
			StageAttempt:                run.StageAttemptToken(stage.DispatchedAt),
			SupplementalScopeExemptions: []scopeExemption{},
		}
		return true
	}
	isChild := runRow.DecomposedFrom != nil
	if isChild || held.resumeKind == resumeKindReverify {
		return provenNone()
	}
	if reviewObligationKnowledge(held.reviewObligation) != obligationUnknown {
		if held.reviewObligation.HeadSHA != held.sha {
			return decline("review_obligation_head_mismatch")
		}
		if len(held.reviewObligation.SupplementalScopeExemptions) > 0 && !runnerAdvertises(r, capabilityReviewObligationResume) {
			return decline("runner_review_obligation_capability_absent")
		}
		return true
	}
	req := s.resolveSupplementalPassRequirement(ctx, runRow.ID)
	if req.state == passRequiredGating || req.state == passRequirementUnknown {
		return decline("review_obligation_unknown")
	}
	return provenNone()
}

// heldCommitResume is what the two held-commit resume gates return: the
// coordinates the runner opens the PR from, plus the pull-request text it opens
// with (#2570). Grouped into a struct rather than grown into a six-value tuple.
//
// prTitle/prBody are already RESOLVED — the recovered agent text, the
// issue-context fallback, or empty when neither was available (see
// heldCommitPRTitleBody). Empty is a legitimate value: the runner keeps its own
// placeholder there, i.e. today's behavior. prBody is FOOTER-FREE; the opening
// runner appends the attribution footer exactly once.
type heldCommitResume struct {
	childCheckpoint *pushCheckpointPayload
	sha             string
	branch          string
	baseSHA         string
	prTitle         string
	prBody          string
	// resumeKind is the wire discriminator this resolution serves (E45.86 /
	// #3621): resumeKindPROpen for the #2169 post-push checkpoint and the #1231
	// exempt path (where the caller leaves it empty on the response),
	// resumeKindPush for the pre-push one, or resumeKindReverify (E83.80 /
	// #4190) for a held commit that failed the committed verify gate.
	resumeKind string
	// verifiedTreeSHA is served ONLY with resumeKindPush — the tree the consume
	// side re-proves the unpublished local commit against. Never with
	// resumeKindReverify, whose held tree failed verify.
	verifiedTreeSHA string
	// reviewObligation is the recorded required review this resume still owes, nil
	// until a carrier supplies one; admitHeldCommitObligation decides what a nil
	// or absent list means. Served on the prompt only after admission.
	reviewObligation *reviewObligation
	// discardTreeSHA names the recorded verified tree a declined admission throws
	// away, for its verified_tree_discarded row. It is never served.
	discardTreeSHA string
}

// resumeKindPROpen is the held_commit_resume_kind wire value for a PR-open
// CHECKPOINT resume (#2169). WIRE VALUE: byte-identical to the runner's
// resumeKindPROpen constant (runner/cmd/fishhawk-runner/main.go), which selects
// the remote-tip guard and the repeatable-resume report.
const resumeKindPROpen = "pr_open"

// resumeKindPush is the held_commit_resume_kind wire value for the
// PUSH-FAILURE resume (E45.86 / #3621): the implement agent ran, the
// committed-tree gates passed, the commit was produced LOCALLY, and only the
// push transport failed. WIRE VALUE: byte-identical to the runner's
// resumeKindPush.
const resumeKindPush = "push"

// resumeKindPushDiscarded is the report-only kind a runner sends when it
// PERMANENTLY refuses a served push resume (E45.86 / #3621). It records NO
// checkpoint; it makes the thrown-away verified tree auditable.
// WIRE VALUE: byte-identical to the runner's resumeKindPushDiscarded.
const resumeKindPushDiscarded = "push_discarded"

// resumeKindReverify is the held_commit_resume_kind wire value for the
// VERIFY-FAILURE resume (E83.80 / #4190): the implement agent ran and
// succeeded, but the committed-tree verify gate failed category C, so the
// runner pinned the verified-but-failed head (the throwaway `fishhawk verify
// wip` commit carrying the complete agent output) at a local ref. The retry
// re-runs ONE full verify over that held commit instead of the whole agent,
// and on a pass synthesizes a DCO-signed commit on the same parent and
// publishes it through the push-resume tail.
//
// It carries NO verified tree: the held tree is exactly the one that FAILED
// verify, so serving one would let a consume side skip the re-verify. Recorded
// under its own category (CategoryVerifyResumeCheckpoint), capability-gated on
// capabilityReverifyResume, and never served to a decomposition child or a
// fix-up dispatch.
//
// WIRE VALUE: byte-identical to the runner's resumeKindReverify.
const resumeKindReverify = "reverify"

// runnerCapabilitiesHeader is the request header carrying the RUNNER half of
// the E45.86 / #3621 capability handshake — a comma-separated token list
// naming what the requesting runner BINARY understands. Modelled on the
// X-Fishhawk-Plan-Reachability precedent.
//
// WIRE VALUE: byte-identical to the runner's upload.RunnerCapabilitiesHeader.
// A drift means no request ever advertises, which DISABLES the push resume —
// the fail-safe direction.
const runnerCapabilitiesHeader = "X-Fishhawk-Runner-Capabilities"

// capabilityPushResume is the runnerCapabilitiesHeader token for the
// push-failure resume. WIRE VALUE: byte-identical to the runner's
// upload.CapabilityPushResume.
const capabilityPushResume = "push-resume"

// capabilityMergeCandidateVerify is the runnerCapabilitiesHeader token for the
// ADR-090 merge-candidate verify-only pass (#4183): this runner understands
// the merge_candidate_verify_* prompt fields and runs the declared verify
// command instead of an agent. A runner that does not advertise it is REFUSED
// a live pass (409 runner_capability_missing), never served it.
// WIRE VALUE: byte-identical to the runner's
// upload.CapabilityMergeCandidateVerify. A drift is fail-SAFE: every runner is
// refused the pass and nothing runs an agent.
const capabilityMergeCandidateVerify = "merge-candidate-verify"

// capabilityChildPushResume is the runnerCapabilitiesHeader token for the
// decomposition-child push resume (E55.16 / #3916). It certifies that this
// runner's openHeldCommitPR carries the E72.60 / #4079 decomposition-child
// arm: a child push resume publishes the slice branch, reports `pushed` and
// NEVER opens a PR, and every non-push kind is refused for a child. A runner
// advertising only capabilityPushResume may predate that arm and open a
// standalone PR from the slice branch (the #3910 mechanism), so
// resolvePushCheckpointResume serves a push kind to a decomposition child only
// when this token is present too.
// WIRE VALUE: byte-identical to the runner's upload.CapabilityChildPushResume.
// A drift is fail-SAFE: no request advertises it, so every child push resume
// is declined and the agent re-runs.
const capabilityChildPushResume = "child-push-resume"

// capabilityReverifyResume is the runnerCapabilitiesHeader token for the
// verify-failure resume (E83.80 / #4190): this runner's held-commit early
// return carries the reverify consume arm (precheck, one full-form committed
// verify, synthesize on the recorded parent, then the push-resume tail). A
// runner that does not advertise it is served NO held-commit fields for a
// reverify checkpoint — the decline is total, never a downgrade to push or
// pr_open, which would publish a tree that failed verify.
// WIRE VALUE: byte-identical to the runner's upload.CapabilityReverifyResume.
// A drift is fail-SAFE: no request advertises it, so every reverify resume is
// declined and the agent re-runs.
const capabilityReverifyResume = "reverify-resume"

// capabilityReviewObligationResume is the runnerCapabilitiesHeader token for the
// required-review retention of ADR-140 (#5047) D9: this runner retains a served
// held_commit_review_obligation across its resume. A runner that does not
// advertise it is served no held-commit field at all for a non-empty obligation,
// never a resume that drops it; a known-none carrier is served as before. The
// token is advisory: it does not prove a client implements the contract (#5078).
// WIRE VALUE: byte-identical to the runner's
// upload.CapabilityReviewObligationResume. A drift is fail-SAFE: every required
// obligation is declined and the agent re-runs.
const capabilityReviewObligationResume = "review-obligation-resume"

// capabilityMergeCandidateTrainVerify is the runnerCapabilitiesHeader token for
// the ADR-150 D3 merge-train candidate pass (#5647): this runner understands
// the merge_candidate_verify_candidate_id / _diff_base_sha prompt fields,
// ensures the diff base is a proper ancestor of the candidate tip, injects
// FISHHAWK_DIFF_BASE into the gate and ships both anchors on every report. A
// runner that does not advertise it (with capabilityMergeCandidateVerify) is
// REFUSED a train pass (409 capability_absent), settled not_executed with
// runner_train_capability absent, and the candidate is never re-triggered. On a
// ship request it is the SELF-ASSERTED runner_train_capability present
// observation, not proof (#5078).
// WIRE VALUE: byte-identical to the runner's
// upload.CapabilityMergeCandidateTrainVerify. A drift is fail-SAFE: every
// train pass is refused and ADR-150 D1 clamps the base to depth 1.
const capabilityMergeCandidateTrainVerify = "merge-candidate-train-verify"

// capabilityStageEnvironment is the runnerCapabilitiesHeader token for ADR-115's
// per-stage acceptance environment (#4019): the runner decodes
// acceptance_stage_environment, allocates a host-local port block and rebinds
// the declared target to it. The signed /prompt REFUSES an opted-in
// acceptance stage's prompt to a runner that does not advertise it (409
// stageEnvironmentReasonCapabilityMissing).
//
// WIRE VALUE: byte-identical to the runner's upload.CapabilityStageEnvironment
// (runner/internal/upload/upload.go). A drift is fail-SAFE: every opted-in
// acceptance prompt is refused.
const capabilityStageEnvironment = "stage-environment"

// stageEnvironmentReasonCapabilityMissing is the 409 error code the signed
// /prompt answers when an opted-in acceptance stage's prompt is fetched by a
// runner that does not advertise capabilityStageEnvironment. It names the
// capability so the runner's fetch_prompt failure line is self-diagnosing.
const stageEnvironmentReasonCapabilityMissing = "stage_environment_capability_missing"

// stageEnvironmentCapabilityMissingDetail is the human half of the refusal:
// what happened and the remedy.
const stageEnvironmentCapabilityMissingDetail = "this acceptance stage opts into the per-stage environment " +
	"(target.stage_environment) and the requesting runner does not advertise the " + capabilityStageEnvironment +
	" capability; rebuild bin/fishhawk-runner from a release that carries it, then retry the stage"

// failStageEnvironmentIncapableRunner fails an opted-in acceptance stage
// category C when its prompt is fetched by a runner that does not advertise
// capabilityStageEnvironment (#4019), then walks the run to its next state,
// mirroring failCommsStage. It reports whether the stage reached failed; a
// transition failure is logged, never fatal: the 409 is the runner's signal
// and the runner exits pre-spawn either way.
func (s *Server) failStageEnvironmentIncapableRunner(r *http.Request, runID, stageID uuid.UUID) bool {
	reason := stageEnvironmentReasonCapabilityMissing + ": " + stageEnvironmentCapabilityMissingDetail
	if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureC, reason); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"acceptance stage environment refusal: transition to failed-C failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	}
	s.advanceAfterFailure(r, runID, stageID)
	return true
}

// runnerAdvertises reports whether the request's capability header carries
// token. Comma-separated, space-trimmed, CASE-SENSITIVE (the tokens are wire
// values, not user text). A nil request or an absent header is false, so an
// old runner — and every non-runner caller — is treated as not advertising.
func runnerAdvertises(r *http.Request, token string) bool {
	if r == nil {
		return false
	}
	for _, raw := range strings.Split(r.Header.Get(runnerCapabilitiesHeader), ",") {
		if strings.TrimSpace(raw) == token {
			return true
		}
	}
	return false
}

// pushCheckpointCategories is the audit-category set resolvePushCheckpointResume
// walks to find THIS stage's newest terminal implement outcome. It must contain
// every category that can SUPERSEDE a checkpoint, not just the one that carries
// it — a walk over pull_request_failed alone would happily resume a stage that
// has since opened its PR, parked, or pushed a fix-up. pull_request_failed and
// the three separate checkpoint categories are the carriers; the rest are the
// invalidators.
var pushCheckpointCategories = []string{
	"pull_request_failed",
	CategoryPushResumeCheckpoint,
	CategoryVerifyResumeCheckpoint,
	CategoryReviewObligationCheckpoint,
	"pull_request_opened",
	CategoryScopeCompletenessParked,
	CategoryScopeCompletenessExempted,
	CategoryScopeCompletenessFailed,
	"fixup_pushed",
	"child_pushed",
}

// CategoryPushResumeCheckpoint is the audit category a PUSH-KIND checkpoint is
// recorded under (E45.86 / #3621). It is a SEPARATE category, not a field on
// the pull_request_failed payload, and that separation is the ROLLBACK
// PROPERTY the operator required:
//
//	A pre-#3621 backend's resolver walks pull_request_failed and reads
//	push_checkpoint off it. It does not know this category exists and never
//	queries it. So a push-kind checkpoint — whose pull_request_failed sibling
//	carries NO push_checkpoint at all — is INVISIBLE to the old resolver, which
//	therefore returns no checkpoint and falls back to a full agent re-run.
//
// A resume_kind FIELD on the existing row could not give that guarantee: a
// reverted backend would ignore the field and serve the row as a pr_open
// checkpoint, sending the retry to open a PR on a branch that was never pushed.
const CategoryPushResumeCheckpoint = "push_resume_checkpoint"

// CategoryVerifyResumeCheckpoint is the audit category a REVERIFY-KIND
// checkpoint is recorded under (E83.80 / #4190). It is a separate category for
// the same rollback property as CategoryPushResumeCheckpoint: a backend that
// predates it never queries it, so a reverted resolver sees only a
// checkpoint-less pull_request_failed and the retry is a full agent re-run —
// it can never serve a held commit whose tree FAILED verify as a pr_open or
// push resume. newestPushCheckpoint derives resumeKindReverify from this
// category alone.
//
// DELIBERATELY NOT in backend/internal/issuecomment's activityCategories, like
// push_resume_checkpoint: it is a retry hint for the resolver, not an
// operator-visible event.
const CategoryVerifyResumeCheckpoint = "verify_resume_checkpoint"

// Verdicts newestPushCheckpoint returns. They double as the `reason` values on
// the verified_tree_discarded audit row, so they are tokens, not prose.
const (
	// checkpointResumable: the stage's newest terminal entry IS a complete,
	// serviceable checkpoint.
	checkpointResumable = "resumable"
	// checkpointNone: no carrier at all, or the newest entry is a
	// pull_request_failed carrying no checkpoint (the ordinary pre-push failure).
	checkpointNone = "no_checkpoint"
	// checkpointSuperseded: a carrier exists but a NEWER entry invalidated it —
	// the PR opened, the stage parked or was exempted, a fix-up or child pushed.
	checkpointSuperseded = "checkpoint_superseded"
	// checkpointIncomplete: the newest entry is a carrier but a required
	// coordinate is missing.
	checkpointIncomplete = "incomplete_checkpoint"
)

// declineReasonFixupDispatch is the verified_tree_discarded `reason` a FIX-UP
// dispatch records when it declines a RESUMABLE checkpoint (#3641): the fix-up
// re-runs the agent, so the recorded verified tree is thrown away and the row
// names it. A wire token asserted by identity, not prose.
const declineReasonFixupDispatch = "fixup_dispatch"

// pushCheckpointPayload is the decoded checkpoint plus the kind that carried
// it. VerifiedTreeSHA is populated for the pr_open and push kinds (the #2169
// payload has carried it since it existed) — it is what the
// verified_tree_discarded audit row names when a retry throws the tree away. A
// reverify checkpoint records none (its tree failed verify), so a discard of
// one writes no row.
type pushCheckpointPayload struct {
	entry           *audit.Entry
	status          string
	rawBytes        *int
	unavailable     bool
	Branch          string
	HeadSHA         string
	BaseSHA         string
	VerifiedTreeSHA string
	PRTitle         string
	PRBody          string
	ResumeKind      string
	// ReviewObligation is the carrier's recorded obligation; absent stays nil.
	ReviewObligation *reviewObligation
}

// checkpointEnvelope is the JSON shape EVERY carrier uses. Sharing it is what
// keeps the carrier categories' payloads decodable by one path.
type checkpointEnvelope struct {
	// ResumeKind is read only for CategoryReviewObligationCheckpoint, the one
	// carrier whose category does not itself name the kind.
	ResumeKind     string `json:"resume_kind"`
	PushCheckpoint *struct {
		Branch          string `json:"branch"`
		HeadSHA         string `json:"head_sha"`
		BaseSHA         string `json:"base_sha"`
		VerifiedTreeSHA string `json:"verified_tree_sha"`
		// #2570: the agent-authored PR text the checkpoint carried, so the
		// resume opens a real pull request. Absent on every pre-#2570
		// checkpoint. Only legacy and ordinary recovery synthesize text.
		PRTitle     string `json:"pr_title"`
		PRBody      string `json:"pr_body"`
		Status      string `json:"pr_body_status"`
		RawBytes    *int   `json:"pr_body_raw_bytes"`
		Unavailable bool   `json:"pr_body_trace_unavailable"`
		// ADR-140 (#5047) D9: absent on every carrier that recorded no obligation.
		ReviewObligation *reviewObligation `json:"review_obligation"`
	} `json:"push_checkpoint"`
}

// newestPushCheckpoint is the SINGLE newest-wins walk behind both the prompt
// resume gate and the retry-side supersede/discard decision (E45.86 / #3621) —
// one walk, not two, so the two gates can never disagree about what the stage's
// newest terminal outcome is.
//
// It returns the newest CARRIER's decoded payload (so a caller can name the
// verified tree even when the checkpoint is not serviceable) together with the
// verdict from the newest-wins rule:
//
//   - checkpointResumable — the newest entry across every category IS the
//     carrier and every required coordinate is present.
//   - checkpointIncomplete — the newest entry is the carrier but a coordinate
//     is missing.
//   - checkpointSuperseded — a carrier exists but something newer invalidated it.
//   - checkpointNone — no carrier, or the newest entry is a checkpoint-less
//     pull_request_failed (the ordinary pre-push failure), or the state is
//     undecidable (nil audit repo, list error, undecodable payload). Every
//     undecidable branch maps here so callers FAIL SAFE toward today's behavior.
func (s *Server) newestPushCheckpoint(ctx context.Context, runID, stageID uuid.UUID) (pushCheckpointPayload, string) {
	if s.cfg.AuditRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: audit repository unconfigured; omitting push-checkpoint resume fields",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()))
		return pushCheckpointPayload{}, checkpointNone
	}
	// Two things in one pass: `newest` is the newest entry across EVERY category
	// (the invalidators included), `newestCarrier` the newest entry of a category
	// that can CARRY a checkpoint. Requiring the two to be the SAME entry IS the
	// newest-wins rule, and keeping them separate is what makes the rule
	// load-bearing rather than incidentally satisfied.
	var newest, newestCarrier *audit.Entry
	var newestCarrierCat string
	for _, cat := range pushCheckpointCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: list audit entries failed; omitting push-checkpoint resume fields",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()))
			return pushCheckpointPayload{}, checkpointNone
		}
		for _, e := range entries {
			if e.StageID == nil || *e.StageID != stageID {
				continue
			}
			if newest == nil || e.Sequence > newest.Sequence {
				newest = e
			}
			if (cat == "pull_request_failed" || cat == CategoryPushResumeCheckpoint ||
				cat == CategoryVerifyResumeCheckpoint || cat == CategoryReviewObligationCheckpoint) &&
				(newestCarrier == nil || e.Sequence > newestCarrier.Sequence) {
				newestCarrier = e
				newestCarrierCat = cat
			}
		}
	}
	if newestCarrier == nil {
		return pushCheckpointPayload{}, checkpointNone
	}
	var env checkpointEnvelope
	if err := json.Unmarshal(newestCarrier.Payload, &env); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: checkpoint payload undecodable; omitting push-checkpoint resume fields",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", newestCarrierCat),
			slog.String("error", err.Error()))
		return pushCheckpointPayload{}, checkpointNone
	}
	if env.PushCheckpoint == nil {
		// The ordinary pre-push failure: nothing was pushed, so there is nothing
		// to resume. Not an anomaly — no WARN.
		return pushCheckpointPayload{}, checkpointNone
	}
	cp := env.PushCheckpoint
	kind := resumeKindPROpen
	switch newestCarrierCat {
	case CategoryPushResumeCheckpoint:
		kind = resumeKindPush
	case CategoryVerifyResumeCheckpoint:
		kind = resumeKindReverify
	case CategoryReviewObligationCheckpoint:
		// Only pr_open and push are valid on this carrier. reverify is a kind
		// this build serves elsewhere, but never from here: a reverify carrier
		// is armed before any delta exists, so it cannot hold a required set.
		// It and any other value are cleared, so they reach the resolver's
		// unknown_resume_kind decline rather than a served or guessed kind.
		kind = ""
		if env.ResumeKind == resumeKindPROpen || env.ResumeKind == resumeKindPush {
			kind = env.ResumeKind
		}
	}
	out := pushCheckpointPayload{
		entry: newestCarrier, status: cp.Status, rawBytes: cp.RawBytes, unavailable: cp.Unavailable,
		Branch: cp.Branch, HeadSHA: cp.HeadSHA, BaseSHA: cp.BaseSHA,
		VerifiedTreeSHA: cp.VerifiedTreeSHA,
		PRTitle:         cp.PRTitle, PRBody: cp.PRBody,
		ResumeKind:       kind,
		ReviewObligation: cp.ReviewObligation,
	}
	// NEWEST-WINS. A carrier that is no longer this stage's newest terminal
	// outcome has been superseded — the PR opened, the stage parked or was
	// exempted, a fix-up or child push landed — so its checkpoint is stale.
	// Self-invalidating by construction: a successful resume writes
	// pull_request_opened, which makes this comparison fail next time.
	if newest != newestCarrier {
		return out, checkpointSuperseded
	}
	// BASE SHA IS REQUIRED, not optional. The backend's success-arm validate()
	// requires base_sha on the shipped artifact, so a resume without one would
	// open the PR and then always fail category-B, orphaning it — the
	// #2563/#2562 defect.
	if cp.HeadSHA == "" || cp.Branch == "" || cp.BaseSHA == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: push_checkpoint incomplete; omitting push-checkpoint resume fields",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()))
		return out, checkpointIncomplete
	}
	return out, checkpointResumable
}

// resolvePushCheckpointResume is the emission GATE for the held-commit
// CHECKPOINT resume, the sibling of resolveHeldCommitExemption above. It serves
// three kinds:
//
//   - resumeKindPROpen (#2169) — the stage committed and PUSHED and then failed
//     opening the PR or shipping the artifact. The retry re-attempts only the
//     idempotent adopt-then-create OpenPR (#2167) from the pushed head.
//   - resumeKindPush (E45.86 / #3621) — the stage committed, the gates passed,
//     and only the PUSH failed. The retry publishes the held commit and then
//     opens the PR. This kind is CAPABILITY-GATED.
//   - resumeKindReverify (E83.80 / #4190) — the agent succeeded but the
//     committed verify gate failed category C. The retry re-runs one full
//     verify over the pinned head with no agent and publishes only on a pass.
//     CAPABILITY-GATED like push, standalone-only, and served with no tree.
//
// THE CAPABILITY GATE IS A TOTAL DECLINE, NOT A DEGRADE. A runner that did not
// advertise capabilityPushResume is served NO held-commit fields at all for a
// push-kind checkpoint — never a downgraded pr_open, which would send it to
// open a PR on a branch that was never pushed (the wrong-commit bug). The retry
// is then an ordinary agent re-run, exactly as today, and the decline is
// AUDITED (verified_tree_discarded) on the dispatch path so no recorded
// verified tree is thrown away silently.
//
// DECOMPOSITION-CHILD GATING (E55.16 / #3916), also a TOTAL DECLINE. A child
// (runRow.DecomposedFrom set) must never open a standalone PR for its slice
// branch, so: (a) a push kind is served to a child ONLY when the runner also
// advertises capabilityChildPushResume — the token certifying the #4079 child
// arm that publishes the slice branch and reports `pushed` — and is otherwise
// declined with reason runner_child_capability_absent (a runner advertising
// push-resume alone may predate that arm and fall into the PR-open tail, the
// #3910 mechanism); (b) a pr_open kind is never served to a child (reason
// child_resume_kind_unsupported, mirroring the runner's own refusal token),
// since serving it sends the runner to open a PR from the slice branch. The
// child token never gates a non-child run.
//
// REVERIFY (E83.80 / #4190), a third kind with the same TOTAL-DECLINE shape: a
// runner that did not advertise capabilityReverifyResume is declined
// (runner_capability_absent), and a decomposition child is declined
// unconditionally (child_resume_kind_unsupported) — the runner arms reverify
// only for a standalone open-PR stage, and its consume arm ends in the
// standalone PR-open tail. A fix-up is declined by the fix-up arm below, which
// runs after the newest-wins read. A served reverify carries NO verified tree,
// even when the recorded payload has one: the held tree is the one that FAILED
// verify.
//
// FIX-UP DISPATCH (#2630, audited since #3641), a TOTAL DECLINE for every kind:
// a fix-up MUST re-invoke the agent, so it is never served a held-commit field.
// The refusal runs AFTER the newest-wins read so that, like the capability
// declines, it audits a resumable checkpoint's recorded tree on the dispatch
// path (reason fixup_dispatch). The real path is a fix-up whose push failed:
// the backend recovers it to its review gate (maybeRecoverFixupFailure) before
// recording the checkpoint, so the NEXT fix-up's dispatch is what meets it.
//
// recordDrop selects the DISPATCH path (handleGetStagePrompt, true) over the
// preview render (handleGetStagePromptRender, false): only a real dispatch may
// write the decline audit row, so previewing a stage never mutates the chain.
//
// FAIL-CLOSED on every uncertain branch: a nil stage, a non-implement stage, a
// FIXUP dispatch (a fix-up MUST re-invoke the agent; a TOTAL decline that, like
// the capability declines, audits a recorded tree on the dispatch path), any
// undecidable audit state, an incomplete checkpoint, a push kind with no verified tree, or an
// unrecognized kind. The cost of a wrong emission is a PR opened from an
// unintended head; the cost of a wrong omission is today's agent re-run. Those
// are not symmetric.
func (s *Server) resolvePushCheckpointResume(ctx context.Context, runRow *run.Run, stage *run.Stage, fixup bool, runnerAdvertisesPushResume, runnerAdvertisesChildPushResume, runnerAdvertisesReverifyResume, recordDrop bool) (heldCommitResume, bool) {
	return s.resolveCheckpoint(ctx, runRow, stage, fixup, runnerAdvertisesPushResume, runnerAdvertisesChildPushResume, runnerAdvertisesReverifyResume, recordDrop, false)
}

const childPRHeader = "X-Fishhawk-Child-PR-Body"

func childPROptIn(r *http.Request) bool {
	return len(r.Header.Values(childPRHeader)) == 1 && r.Header.Get(childPRHeader) == "v1"
}

func (s *Server) serveChildCheckpoint(r *http.Request, stage *run.Stage, resp *promptResponse, cp *pushCheckpointPayload, signed bool) {
	if cp == nil {
		return
	}
	if orchestrator.ValidChildPRStatus(cp.status) {
		resp.HeldCommitPRBodyStatus = cp.status
	}
	if cp.rawBytes != nil && *cp.rawBytes >= 0 {
		resp.HeldCommitPRBodyRawBytes = cp.rawBytes
	}
	if signed {
		s.bindChildPRCheckpoint(r.Context(), stage, cp.entry)
	}
}

func (s *Server) resolveCheckpoint(ctx context.Context, runRow *run.Run, stage *run.Stage, fixup bool, runnerAdvertisesPushResume, runnerAdvertisesChildPushResume, runnerAdvertisesReverifyResume, recordDrop, exactChild bool) (heldCommitResume, bool) {
	if stage == nil || stage.Type != run.StageTypeImplement {
		return heldCommitResume{}, false
	}
	cp, verdict := s.newestPushCheckpoint(ctx, runRow.ID, stage.ID)
	if verdict != checkpointResumable {
		return heldCommitResume{}, false
	}
	decline := func(reason string) (heldCommitResume, bool) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: declining push-kind checkpoint resume",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("reason", reason))
		if recordDrop {
			s.appendVerifiedTreeDiscarded(ctx, runRow.ID, stage.ID, cp, reason)
		}
		return heldCommitResume{}, false
	}
	// FIX-UP ARM (#2630 refusal, audited by #3641): a fix-up is served no
	// held-commit field for any kind, and the decline records the resumable
	// checkpoint's verified tree (none for reverify) on the dispatch path.
	if fixup {
		return decline(declineReasonFixupDispatch)
	}
	isChild := runRow != nil && runRow.DecomposedFrom != nil
	switch cp.ResumeKind {
	case resumeKindPROpen:
		// Unchanged by #3621 and UNAFFECTED by the capability flags for a
		// standalone run: every pre-existing checkpoint is a post-push one, and
		// this is what keeps the #2169 path byte-identical.
		if isChild {
			// E55.16 / #3916: a child never arms pr_open after #4079, and serving
			// one sends the runner to open a PR from the slice branch.
			return decline("child_resume_kind_unsupported")
		}
	case resumeKindPush:
		if !runnerAdvertisesPushResume {
			return decline("runner_capability_absent")
		}
		if isChild && !runnerAdvertisesChildPushResume {
			// E55.16 / #3916: only a runner with the #4079 child arm may resume a
			// child's push; an older push-resume runner opens a standalone PR.
			return decline("runner_child_capability_absent")
		}
		if cp.VerifiedTreeSHA == "" {
			return decline("verified_tree_missing")
		}
	case resumeKindReverify:
		if !runnerAdvertisesReverifyResume {
			return decline("runner_capability_absent")
		}
		if isChild {
			// The runner never arms reverify for a child, and its consume arm
			// ends in the standalone PR-open tail — the #3910 mechanism.
			return decline("child_resume_kind_unsupported")
		}
	default:
		// A kind this build does not implement is a version anomaly. Refuse
		// outright rather than guess.
		return decline("unknown_resume_kind")
	}
	held := heldCommitResume{
		sha: cp.HeadSHA, branch: cp.Branch, baseSHA: cp.BaseSHA,
		resumeKind:       cp.ResumeKind,
		reviewObligation: cp.ReviewObligation,
		discardTreeSHA:   cp.VerifiedTreeSHA,
	}
	// Only an opted-in child uses the admitted text verbatim. A missing
	// body stays missing, even if the issue has a usable description.
	if isChild && exactChild {
		held.childCheckpoint = &cp
		held.prTitle, held.prBody = cp.PRTitle, cp.PRBody
	} else {
		_, partial := s.partialDeliveryPlan(ctx, runRow.ID)
		held.prTitle, held.prBody = heldCommitPRTitleBody(runRow, cp.PRTitle, cp.PRBody, partial)
	}
	if cp.ResumeKind == resumeKindPush {
		held.verifiedTreeSHA = cp.VerifiedTreeSHA
	}
	return held, true
}

// appendVerifiedTreeDiscarded records that a gate-verified tree recorded on a
// checkpoint is being thrown away and the work will be redone by a full agent
// re-run (E45.86 / #3621, operator condition 2). It is the accounting row for
// the ~$3/~8-minute cost of a discard: no path may drop a recorded verified
// tree without one.
//
// Best-effort / warn-only: neither a prompt dispatch nor a retry may fail
// because the diagnostic could not be written. Inert when the checkpoint
// carried no verified tree — there is then nothing being discarded.
//
// DELIBERATELY NOT in backend/internal/issuecomment's activityCategories: it is
// a per-retry cost diagnostic for the audit chain, and rendering it would post
// an issue comment on every non-resumable retry.
func (s *Server) appendVerifiedTreeDiscarded(ctx context.Context, runID, stageID uuid.UUID, cp pushCheckpointPayload, reason string) {
	if s.cfg.AuditRepo == nil || cp.VerifiedTreeSHA == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"run_id":            runID.String(),
		"stage_id":          stageID.String(),
		"verified_tree_sha": cp.VerifiedTreeSHA,
		"head_sha":          cp.HeadSHA,
		"branch":            cp.Branch,
		"reason":            reason,
	})
	if err != nil {
		return
	}
	sid := stageID
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &sid,
		Timestamp: time.Now().UTC(),
		Category:  "verified_tree_discarded",
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"append verified_tree_discarded failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// resolveNewestReportedHeadSHA is the shared reported-head ledger walk behind
// fillAcceptanceReplayFields populates the E72.4 / #3328 replayable-scenario
// inputs on an acceptance-stage prompt response: the run branch + PR number
// from the reported-head ledger (resolveAcceptanceRunBranchAndPR), the
// effective criteria set (through the single resolveEffectiveAcceptanceCriteria
// seam; FAILS OPEN to the plan's full set on a read error, the same direction
// resolveAcceptancePromptCriteria takes), and the FULL approved
// retire_scenario entries with pr filled from the ledger. Every field is
// omitempty, so an acceptance response with nothing to serve is unchanged.
//
// recordDrop selects the dispatch path (handleGetStagePrompt, true) over the
// preview render (handleGetStagePromptRender, false): on an approval-chain
// read error the criteria direction is unchanged (fail-open), but the
// approved retirements that read would have named are NOT served — and
// nothing else on that fetch can say so (#3396). The dispatch path therefore
// WARN-logs the named event acceptance_retirements_unserved and best-effort
// appends ONE acceptance_scenario_retirement_dropped row for the stage with
// reason approval_chain_unreadable (retired: [] — the read that would name
// them is the one that failed), idempotent per (stage, reason). A preview
// render never mints the row.
func (s *Server) fillAcceptanceReplayFields(ctx context.Context, runID, stageID uuid.UUID, p *plan.Plan, resp *promptResponse, recordDrop bool) {
	resp.AcceptanceRunBranch, resp.AcceptancePullRequestNumber = s.resolveAcceptanceRunBranchAndPR(ctx, runID, stageID)
	eff, err := s.resolveEffectiveAcceptanceCriteria(ctx, runID, p, nil)
	live := eff.Live
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: acceptance_retirements_unserved: approval chain unreadable; approved scenario retirements NOT served this fetch (criteria fail open to the full plan set)",
			slog.String("event", acceptanceRetirementsUnservedEvent),
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		if p != nil {
			live = p.Verification.AcceptanceCriteria
		}
		if recordDrop && s.cfg.AuditRepo != nil {
			s.recordAcceptanceRetirementsUnserved(ctx, runID, stageID, err)
		}
	}
	// acceptance_criteria_ids must stay a SUPERSET of every id a verdict may
	// name (#3181): the seam's AllIDs is the plan ids plus every operator-added
	// id, so the runner's served-id join-key check admits a verdict row for an
	// added criterion. On a read error the plan-only set stays as served.
	if err == nil && len(eff.AllIDs) > 0 {
		resp.AcceptanceCriteriaIDs = eff.AllIDs
	}
	for _, c := range live {
		resp.AcceptanceCriteria = append(resp.AcceptanceCriteria, acceptanceCriterionEntry{
			ID:            c.ID,
			Statement:     c.Statement,
			VerifyHint:    c.VerifyHint,
			Preconditions: c.Preconditions,
			Drivable:      !c.SkipExpected,
		})
	}
	for _, e := range eff.RetiredScenarios {
		if e.PR == 0 {
			e.PR = resp.AcceptancePullRequestNumber
		}
		resp.AcceptanceRetiredScenarios = append(resp.AcceptanceRetiredScenarios, e)
	}
}

// acceptanceRetirementsUnservedEvent is the WARN log event the dispatch and
// render prompt paths emit when the approval-chain read behind the replay
// corpus fails (#3396) — the floor of the operator surface; the audit row
// below is the ceiling (it may itself fail on a degraded store).
const acceptanceRetirementsUnservedEvent = "acceptance_retirements_unserved"

// acceptanceRetirementDropReasonChainUnreadable is the reason the backend
// writes on the acceptance_scenario_retirement_dropped row it mints from the
// dispatch prompt path when the approval-chain read fails. Unlike the
// runner-reported reasons this row carries retired: [] — the failed read is
// the only source of the entries it would name.
const acceptanceRetirementDropReasonChainUnreadable = "approval_chain_unreadable"

// recordAcceptanceRetirementsUnserved best-effort appends ONE
// acceptance_scenario_retirement_dropped entry for stageID with reason
// approval_chain_unreadable (#3396), idempotent per (stage_id, reason) via
// appendRetirementDropOnce (#3439: atomic under the run-row lock on the
// Postgres repo; on a non-capable repo a list error is WARN + proceed,
// mirroring recordAcceptanceScenarioRetirementDropped). An append failure is
// WARN-logged and never unwinds the prompt response. No notifyStatusUpdate:
// the row is the operator surface for this category.
func (s *Server) recordAcceptanceRetirementsUnserved(ctx context.Context, runID, stageID uuid.UUID, readErr error) {
	payload, _ := json.Marshal(map[string]any{
		"run_id":       runID.String(),
		"stage_id":     stageID.String(),
		"retired":      []retiredScenarioEntry{},
		"scenario_ids": []string{},
		"reason":       acceptanceRetirementDropReasonChainUnreadable,
		"error":        readErr.Error(),
	})
	actorKind := audit.ActorSystem
	if _, err := s.appendRetirementDropOnce(ctx, runID, stageID, acceptanceRetirementDropReasonChainUnreadable,
		"prompt: acceptance retirements-unserved drop", audit.ChainAppendParams{
			RunID:     runID,
			StageID:   &stageID,
			Timestamp: time.Now().UTC(),
			Category:  CategoryAcceptanceScenarioRetirementDropped,
			ActorKind: &actorKind,
			Payload:   payload,
		}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: acceptance retirements-unserved drop: append audit entry failed",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()), slog.String("error", err.Error()))
	}
}

// resolveAcceptanceRunBranchAndPR returns the run branch and PR number the
// acceptance runner persists its scenario commit against (E72.4 / #3328): the
// branch of the NEWEST reported-head ledger entry (the same
// lineageLedgerCategories walk resolveNewestReportedHeadSHA uses) and the
// pr_number of the newest pull_request_opened entry. ("", 0) on an
// unconfigured AuditRepo, no entry, or any read error — WARN-and-omit, so a
// degraded read makes the runner skip persistence (and report the drop)
// rather than push to a guessed branch.
//
// DECOMPOSED PARENT (#4874). A parent's own chain carries no reported-head row
// unless a fix-up ran, so when the ledger names no branch and the run has an
// integration_commit_recorded row, the branch is the server-derived
// consolidated branch (acceptanceFanInBranch). The orchestrator sets the
// consolidated PR through SetRunPullRequestURL and writes no
// pull_request_opened row, so a KNOWN branch with an unresolved PR number reads
// the run row's URL (acceptanceRunPRNumber). That lookup is scoped: a run whose
// ledger resolved both fields, or neither ledger nor fan-in rows, never reaches
// RunRepo. A lookup failure WARNs and omits both fields on the derived
// fan-in branch, and keeps today's (branch, 0) for a ledger branch, so the new
// read can never regress a ledger-resolved branch. A run with no URL answers
// (branch, 0) with no WARN.
func (s *Server) resolveAcceptanceRunBranchAndPR(ctx context.Context, runID, stageID uuid.UUID) (string, int) {
	if s.cfg.AuditRepo == nil {
		return "", 0
	}
	var newest, newestPR *audit.Entry
	branch, prNumber := "", 0
	for _, cat := range lineageLedgerCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: list reported-head audit entries failed; omitting acceptance run branch",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()))
			return "", 0
		}
		for _, e := range entries {
			var payload struct {
				Branch   string `json:"branch"`
				PRNumber int    `json:"pr_number"`
			}
			if err := json.Unmarshal(e.Payload, &payload); err != nil {
				continue
			}
			isNewer := func(cur *audit.Entry) bool {
				return cur == nil || e.Timestamp.After(cur.Timestamp) ||
					(e.Timestamp.Equal(cur.Timestamp) && e.Sequence > cur.Sequence)
			}
			if payload.Branch != "" && isNewer(newest) {
				newest, branch = e, payload.Branch
			}
			if cat == "pull_request_opened" && payload.PRNumber > 0 && isNewer(newestPR) {
				newestPR, prNumber = e, payload.PRNumber
			}
		}
	}
	derived := false
	if branch == "" {
		fanBranch, err := s.acceptanceFanInBranch(ctx, runID)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: list integration audit entries failed; omitting acceptance run branch",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
			return "", 0
		}
		if fanBranch != "" {
			branch, derived = fanBranch, true
		}
	}
	if branch == "" || prNumber > 0 {
		return branch, prNumber
	}
	n, err := s.acceptanceRunPRNumber(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: resolve acceptance pull request number from the run failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		if derived {
			return "", 0
		}
		return branch, 0
	}
	return branch, n
}

// resolveFixupExpectedHeadSHA and resolveAcceptanceExpectedHeadSHA: the newest
// head_sha across lineageLedgerCategories, "" (WARN-and-omit, logging forField
// as the omitted wire field) when the AuditRepo is unconfigured, no entry
// carries a head_sha, or on any read error.
func (s *Server) resolveNewestReportedHeadSHA(ctx context.Context, runID, stageID uuid.UUID, forField string) string {
	_, sha := s.newestReportedHead(ctx, runID, stageID, forField)
	return sha
}

// newestReportedHead is resolveNewestReportedHeadSHA's walk returning the
// winning entry as well as its head_sha, so the fix-up resolver can order
// later rows against the seed's chain sequence (E89.6 / #4574). It returns
// (nil, "") on every case resolveNewestReportedHeadSHA resolves "". The
// selection rule itself is newestReportedHeadEntry, shared with the vouch
// probe's strict recordedFixupHead (#4856).
func (s *Server) newestReportedHead(ctx context.Context, runID, stageID uuid.UUID, forField string) (*audit.Entry, string) {
	if s.cfg.AuditRepo == nil {
		return nil, ""
	}
	var reported []*audit.Entry
	for _, cat := range lineageLedgerCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"prompt: list reported-head audit entries failed; omitting field",
				slog.String("field", forField),
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			return nil, ""
		}
		reported = append(reported, entries...)
	}
	newest, newestSHA := newestReportedHeadEntry(reported)
	if newest == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: no reported-head audit entry found; omitting field",
			slog.String("field", forField),
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return nil, ""
	}
	return newest, newestSHA
}

// resolveFixupAllowCreate returns the net-new file paths the operator
// declared on the fix-up that re-opened this implement stage (#823),
// folded into the effective scope.files so the runner's #818
// created-out-of-scope gate stages them rather than failing category-B.
//
// It mirrors resolveFixupConcerns: it reads the stage_fixup_triggered
// audit entries (server/fixup.go), filters to the current stage, and
// uses the NEWEST entry (a fix-up re-opens the stage to pending and the
// renderer must reflect the most recent trigger). Each entry's
// `allow_create` field is the validated, repo-relative path slice the
// fix-up handler persisted.
//
// Returns nil when the AuditRepo is unconfigured, the stage carries no
// fix-up trigger (the common, non-fix-up case), the newest trigger
// declared no paths, or on any error — best-effort, same WARN-and-proceed
// posture as the other prompt resolvers.
func (s *Server) resolveFixupAllowCreate(ctx context.Context, runID, stageID uuid.UUID) []string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list stage_fixup_triggered audit for allow_create failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	// Scan newest-first (ListForRunByCategory returns entries ordered ASC by
	// ts) for the first entry bound to this stage.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			AllowCreate []string `json:"allow_create"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: unmarshal stage_fixup_triggered allow_create failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()),
			)
			return nil
		}
		if len(payload.AllowCreate) == 0 {
			return nil
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded fix-up allow_create paths into implement scope",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("count", len(payload.AllowCreate)),
		)
		return payload.AllowCreate
	}
	return nil
}

// matchDecomposedSubPlan returns the sub-plan a decomposed child run owns,
// plus its index within the decomposition's sub_plans. Linkage is by the
// child run row's SliceIndex — the 0-based sub_plan position the orchestrator
// persists on every fan-out child (orchestrator.fanoutIfDecomposed sets
// CreateRunParams.SliceIndex, round-tripped through the runs.slice_index
// column). This durable index replaces the earlier string-prefix match
// against IssueContext.Body, which returned nil for a campaign-minted parent:
// its nil IssueContext yielded a headerless child body, so every prefix match
// failed and each child silently inherited the parent's full scope (#1721,
// reopening #1669).
//
// Returns (nil, -1) when:
//   - the run is not decomposed (DecomposedFrom == nil)
//   - the run carries no SliceIndex (not a fan-out child)
//   - parentPlan is nil or carries no decomposition (degrade gracefully)
//   - *SliceIndex is out of range for the decomposition's sub_plans
//     (defensive — an out-of-band plan whose sub_plans no longer cover the
//     persisted index)
//
// parentPlan is the already-loaded approved plan for the child run; for a
// decomposed child loadApprovedPlanForRun walks ParentRunID up to the
// parent's decomposed plan, so the caller's single load is reused here
// instead of re-reading the artifact.
func matchDecomposedSubPlan(runRow *run.Run, parentPlan *plan.Plan) (*plan.SubPlanSummary, int) {
	if runRow.DecomposedFrom == nil || runRow.SliceIndex == nil {
		return nil, -1
	}
	if parentPlan == nil || parentPlan.Decomposition == nil {
		return nil, -1
	}
	idx := *runRow.SliceIndex
	if idx < 0 || idx >= len(parentPlan.Decomposition.SubPlans) {
		return nil, -1
	}
	return &parentPlan.Decomposition.SubPlans[idx], idx
}

// decomposedScopeError is returned by requireDecomposedScope when a decomposed
// child's slice scope cannot be resolved. It is the fail-loud (#1721)
// replacement for the pre-fix silent full-parent-scope fallback: the prompt
// handlers render it as a 409 decomposed_scope_unresolved naming the child,
// its slice index, and the parent, rather than serving the parent's full
// scope to a child that would then conflict permanently at fan-in.
type decomposedScopeError struct {
	childRunID  string
	sliceIndex  int // -1 when the run carries no SliceIndex
	parentRunID string
	reason      string
}

func (e *decomposedScopeError) Error() string {
	return fmt.Sprintf("decomposed child %s (slice %d, parent %s): %s",
		e.childRunID, e.sliceIndex, e.parentRunID, e.reason)
}

// requireDecomposedScope resolves the narrowed scope for a decomposed child
// run, failing closed rather than degrading to the parent's full scope
// (#1721). It requires matchDecomposedSubPlan to link the child to a sub-plan
// (by the persisted SliceIndex) whose Scope declares >=1 file; any miss —
// no linkage, out-of-range index, or a matched slice with nil/empty scope —
// returns a *decomposedScopeError naming the child, its slice index, and the
// parent. On success it returns the slice's own scope.files (with coupled
// *_test.go siblings folded, matching the narrowing) plus the per-slice
// ScopeConstraint. A failed move read (#6192 D92) returns the
// *approvalScopeReadError instead, which the callers render as 503
// scope_approval_unreadable rather than the 409.
//
// Callers MUST invoke this only for a decomposed child (runRow.DecomposedFrom
// != nil); a non-decomposed run keeps the parent plan's full scope and a nil
// constraint at the call site.
func (s *Server) requireDecomposedScope(ctx context.Context, runRow *run.Run, parentPlan *plan.Plan) ([]scopeFile, *prompt.ScopeConstraint, error) {
	sliceIdx := -1
	if runRow.SliceIndex != nil {
		sliceIdx = *runRow.SliceIndex
	}
	parentRunID := ""
	if runRow.DecomposedFrom != nil {
		parentRunID = runRow.DecomposedFrom.String()
	}
	matched, matchIdx := matchDecomposedSubPlan(runRow, parentPlan)
	if matched == nil {
		return nil, nil, &decomposedScopeError{
			childRunID:  runRow.ID.String(),
			sliceIndex:  sliceIdx,
			parentRunID: parentRunID,
			reason:      "no sub-plan linked to the child's slice index",
		}
	}
	// Per-slice MOVE channel (#2596). `lost` is every path moved AWAY from this
	// child's slice; `gained` is every path moved INTO it. `lost` is subtracted
	// from BOTH halves requireDecomposedScope returns — the enforced scope.files
	// AND the agent-facing ScopeConstraint.ScopeFiles — so a moved-away source
	// file no longer appears in either. `gained` is folded into the agent-facing
	// ScopeConstraint (resolveDecomposedScopeConstraint) so the destination
	// slice's constraint MATCHES its enforced scope: the enforced scope.files
	// already gain the moved-in path via resolveApprovalAddScopeFiles at the call
	// site (the SOLE add fold), but that fold does not reach this constraint, so
	// without the gained fold the moved-in file would be enforced-in-scope yet
	// ABSENT from the narrowing the agent reads. The gate's
	// move_would_empty_source_slice refusal keeps the empty-scope 409 below
	// unreachable via this channel.
	//
	// The move read is strict (#6192 D92): a failed read on the child or its
	// parent returns the *approvalScopeReadError and the caller refuses 503
	// scope_approval_unreadable, so a moved-away path and its *_test.go sibling
	// are never served to the source slice.
	gained, lost, err := s.resolveApprovalSliceMoves(ctx, runRow, true)
	if err != nil {
		return nil, nil, err
	}
	if len(lost) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: subtracted moved-away paths from decomposed child slice",
			slog.String("child_run_id", runRow.ID.String()),
			slog.Int("slice_index", matchIdx),
			slog.Int("count", len(lost)),
		)
	}
	files := s.resolveDecomposedScopeFiles(ctx, runRow, parentPlan, lost)
	if len(files) == 0 {
		return nil, nil, &decomposedScopeError{
			childRunID:  runRow.ID.String(),
			sliceIndex:  matchIdx,
			parentRunID: parentRunID,
			reason:      "linked sub-plan declares no scope files",
		}
	}
	return files, s.resolveDecomposedScopeConstraint(ctx, runRow, parentPlan, gained, lost), nil
}

// pathIsLost reports whether path was moved away from this slice — i.e. it
// matches one of the `lost` paths under normalizeOwnershipPath equality, the
// same exact-identity comparison the #2596 gate enforces when it resolves a
// move's source. A nil/empty lost set never matches.
func pathIsLost(path string, lost []string) bool {
	if len(lost) == 0 {
		return false
	}
	np := normalizeOwnershipPath(path)
	for _, l := range lost {
		if normalizeOwnershipPath(l) == np {
			return true
		}
	}
	return false
}

// writeDecomposedScopeUnresolved renders a requireDecomposedScope failure as a
// 409 decomposed_scope_unresolved with run_id / slice_index / parent_run_id
// details. Shared by both prompt endpoints (handleGetStagePrompt and
// handleGetStagePromptRender) so the dispatch and preview/render surfaces fail
// closed identically (#1721).
func (s *Server) writeDecomposedScopeUnresolved(w http.ResponseWriter, r *http.Request, err error) {
	var scopeErr *decomposedScopeError
	if errors.As(err, &scopeErr) {
		s.writeError(w, r, http.StatusConflict, "decomposed_scope_unresolved", scopeErr.Error(),
			map[string]any{
				"run_id":        scopeErr.childRunID,
				"slice_index":   scopeErr.sliceIndex,
				"parent_run_id": scopeErr.parentRunID,
			})
		return
	}
	// Defensive: any non-typed error from the require path still fails closed.
	s.writeError(w, r, http.StatusConflict, "decomposed_scope_unresolved", err.Error(), nil)
}

// resolveDecomposedScopeConstraint builds a *prompt.ScopeConstraint for
// child runs of a decomposed plan. Returns nil when the child doesn't
// match a sub-plan (see matchDecomposedSubPlan) — for a decomposed child
// requireDecomposedScope now turns that nil into a fail-loud 409 rather than
// letting the caller degrade to the parent's full scope (#1721). parentPlan
// is the caller's already-loaded approved plan — for a decomposed child this
// is the parent's decomposed plan — so no additional artifact read happens.
// `lost`/`gained` are this slice's moved-away/moved-in paths (#2596): `lost` is
// subtracted from and `gained` is folded into the returned constraint so it
// matches the child's enforced scope on both sides of a slice-boundary move.
func (s *Server) resolveDecomposedScopeConstraint(ctx context.Context, runRow *run.Run, parentPlan *plan.Plan, gained, lost []string) *prompt.ScopeConstraint {
	matched, matchIdx := matchDecomposedSubPlan(runRow, parentPlan)
	if matched == nil {
		return nil
	}

	var siblingHints []string
	for i, sub := range parentPlan.Decomposition.SubPlans {
		if i != matchIdx {
			siblingHints = append(siblingHints, sub.ScopeHint)
		}
	}
	// Narrow the child to its slice via the matched sub-plan's own scope.files
	// (#1669). The plan gate now requires per-slice scope, so a matched child
	// always carries these paths — the nil guard is defensive for an
	// out-of-band plan constructed without the gate. A path moved AWAY from this
	// slice by an approved move (#2596) is subtracted here so the agent-facing
	// constraint matches the enforced scope exactly.
	var scopeFiles []string
	seen := make(map[string]struct{})
	if matched.Scope != nil {
		for _, f := range matched.Scope.Files {
			if pathIsLost(f.Path, lost) {
				continue
			}
			scopeFiles = append(scopeFiles, f.Path)
			seen[normalizeOwnershipPath(f.Path)] = struct{}{}
		}
	}
	// Destination side of the per-slice MOVE channel (#2596): a path moved INTO
	// this slice is folded into the agent-facing constraint so it matches the
	// enforced scope, which gains the same path via resolveApprovalAddScopeFiles
	// at the call site. Without this the moved-in file is enforced-in-scope yet
	// absent from the narrowing the agent reads, so a defensive agent would treat
	// it as out of scope and decline to touch it. A gained path is declared in a
	// DIFFERENT slice's scope (never this one), so the dedup guard is defensive.
	for _, g := range gained {
		if _, ok := seen[normalizeOwnershipPath(g)]; ok {
			continue
		}
		scopeFiles = append(scopeFiles, g)
		seen[normalizeOwnershipPath(g)] = struct{}{}
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"prompt: injected scope constraint for decomposed child",
		slog.String("child_run_id", runRow.ID.String()),
		slog.String("parent_run_id", runRow.DecomposedFrom.String()),
		slog.Int("sibling_count", len(siblingHints)),
		slog.Int("scope_file_count", len(scopeFiles)),
	)
	return &prompt.ScopeConstraint{
		ScopeHint:    matched.ScopeHint,
		ParentRunID:  runRow.DecomposedFrom.String(),
		SiblingHints: siblingHints,
		ScopeFiles:   scopeFiles,
	}
}

// resolveDecomposedScopeFiles returns the matched sub-plan's own
// scope.files for a decomposed child, converted to the prompt-response
// wire shape. Returns nil when the child doesn't match a sub-plan or the
// matched sub-plan omits scope. For a decomposed child this nil is no
// longer a silent full-scope fallback: requireDecomposedScope treats it as
// a fail-closed condition and the caller returns 409
// decomposed_scope_unresolved (#1721). parentPlan is the caller's already-
// loaded approved plan, reused here rather than re-read.
func (s *Server) resolveDecomposedScopeFiles(ctx context.Context, runRow *run.Run, parentPlan *plan.Plan, lost []string) []scopeFile {
	matched, _ := matchDecomposedSubPlan(runRow, parentPlan)
	if matched == nil || matched.Scope == nil {
		return nil
	}
	files := scopeFilesFromScope(matched.Scope)
	// Subtract the paths moved AWAY from this slice by an approved move (#2596)
	// BEFORE the coupled-test-sibling fold below — ordering is load-bearing: a
	// moved-away foo.go must not drag its foo_test.go stem sibling back into the
	// slice it just left. The exact-identity comparison (pathIsLost) matches the
	// gate's rule.
	if len(lost) > 0 {
		kept := files[:0:0]
		for _, f := range files {
			if pathIsLost(f.Path, lost) {
				continue
			}
			kept = append(kept, f)
		}
		files = kept
	}
	if len(files) == 0 {
		return nil
	}
	// Fold the coupled stem-sibling *_test.go for each owned source file into
	// the narrowed slice so "write the coupled unit tests" is always in-scope
	// for the slice that owns the code (#1083). foldScopePaths dedups an
	// already-scoped sibling and defaults net-new ones to operation=modify.
	files = s.foldScopePaths(ctx, files, coupledTestSiblings(files), "coupled-test-sibling")
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"prompt: narrowed scope_files to sub-plan slice for decomposed child",
		slog.String("child_run_id", runRow.ID.String()),
		slog.String("parent_run_id", runRow.DecomposedFrom.String()),
		slog.Int("file_count", len(files)),
	)
	return files
}

// loadLastDecomposeRejectionReason scans the run's approval_submitted
// audit entries (newest-first) and returns true when it finds one with
// decision=reject and reject_reason=decompose_required. Used by the
// plan-stage prompt builder to inject a binding decompose hint on
// re-plan attempts after the approver requested decomposition.
func (s *Server) loadLastDecomposeRejectionReason(ctx context.Context, runID uuid.UUID) bool {
	if s.cfg.AuditRepo == nil {
		return false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list approval_submitted audit failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Decision     string `json:"decision"`
			RejectReason string `json:"reject_reason"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.Decision == "reject" && payload.RejectReason == "decompose_required" {
			return true
		}
	}
	return false
}

// CategoryApprovalConditionsTruncated is the audit category emitted when a
// stored approve-with-conditions comment is truncated at implement-prompt-build
// time (#2583). Since the approval gate now refuses an over-cap approve comment
// (handleSubmitApproval / HandleApprovalCommand), this path is reachable ONLY
// for a comment stored BEFORE the gate existed, or via a channel that bypasses
// it (e.g. the in-process auto-driver). The entry makes that residual, silent
// truncation VISIBLE in the run record rather than dropping the tail unseen.
//
// The append is idempotent per (run, source approval comment): at most one entry
// per (run_id, source_entry_id) is enforced by migration 0068's partial unique
// index (#2622). Prompt construction for a stage repeats (retries, prompt-render
// fetches), so without the index one truncation would accumulate N entries and
// the observability surface would report one dropped condition as five.
const CategoryApprovalConditionsTruncated = "approval_conditions_truncated"

// loadApprovalConditions scans the run's approval_submitted audit entries
// (newest-first) for the first entry where decision=="approve" and the
// comment payload key is non-empty. Returns the comment string (capped at
// prompt.MaxApprovalConditionBytes) or nil when none is found. When the stored
// comment exceeds the cap it is truncated AND an approval_conditions_truncated
// audit entry is appended (best-effort) so the residual drop is visible. That
// append is idempotent per (run, source approval comment): repeated prompt
// builds for the same stage record AT MOST ONE entry per truncated source
// comment, enforced by migration 0068's partial unique index (#2622), rather
// than one entry per build.
// Best-effort: WARN-logs and returns nil on any error.
func (s *Server) loadApprovalConditions(ctx context.Context, runID uuid.UUID) *string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list approval_submitted for conditions failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Decision string `json:"decision"`
			Comment  string `json:"comment"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.Decision == "approve" && payload.Comment != "" {
			c, truncated := prompt.CapText(payload.Comment, prompt.MaxApprovalConditionBytes)
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: loaded approval conditions into implement prompt",
				slog.String("run_id", runID.String()),
				slog.Int("comment_bytes", len(payload.Comment)),
				slog.Bool("truncated", truncated),
			)
			if truncated {
				s.appendApprovalConditionsTruncatedAudit(ctx, runID, entries[i].ID, len(payload.Comment))
			}
			return &c
		}
	}
	return nil
}

// appendApprovalConditionsTruncatedAudit records the residual truncation of a
// stored over-cap approve-with-conditions comment (#2583). Best-effort: a
// WARN-logged append failure never blocks prompt construction, matching the
// surrounding loader style. Payload records the original size, the cap, the
// dropped-byte count, tagged source="approval_submitted" (the channel the
// truncated comment was read from), AND source_entry_id — the id of the
// approval_submitted entry whose comment was truncated. source_entry_id is the
// key of migration 0068's partial unique index (#2622): it makes the append
// idempotent per (run, source approval comment) so repeated prompt builds do not
// multiply the entry, while a SECOND, genuinely different over-cap approve
// comment in the same run still records its own truncation under its own key.
//
// On a 0068 collision (this truncation was already recorded on an earlier prompt
// build) AppendChained returns an audit.IsApprovalConditionsTruncatedDuplicate
// error; that is the benign already-recorded outcome, logged at INFO and NOT
// WARN. Every other append error keeps the WARN. No pre-read fast path is added:
// the append is reached only on the rare legacy over-cap path, so a doomed
// INSERT that rolls back is cheaper than an unconditional ListForRunByCategory
// scan on every truncating build, and a read-then-append would reintroduce the
// check-then-append race #2594 was filed to eliminate.
func (s *Server) appendApprovalConditionsTruncatedAudit(ctx context.Context, runID, sourceEntryID uuid.UUID, originalBytes int) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"original_bytes":  originalBytes,
		"cap_bytes":       prompt.MaxApprovalConditionBytes,
		"dropped_bytes":   originalBytes - prompt.MaxApprovalConditionBytes,
		"source":          "approval_submitted",
		"source_entry_id": sourceEntryID.String(),
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryApprovalConditionsTruncated,
		Payload:   payload,
	}); err != nil {
		if audit.IsApprovalConditionsTruncatedDuplicate(err) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: approval_conditions_truncated already recorded for this approval comment",
				slog.String("run_id", runID.String()),
				slog.String("source_entry_id", sourceEntryID.String()),
				slog.Int("original_bytes", originalBytes),
			)
			return
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: append approval_conditions_truncated audit failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// CategoryClarificationAnswersTruncated is the audit category emitted when a
// stored clarification-answers blob is truncated at plan-prompt-build time
// (#3063). Since the answer gate now refuses an over-cap submission
// (handleAnswerClarification → validateClarificationAnswers), this path is
// reachable ONLY for a blob stored BEFORE that gate existed, or via a channel
// that bypasses it. The entry makes that residual truncation VISIBLE in the run
// record rather than dropping the operator's LAST answer unseen.
//
// The append is idempotent per (run, source clarification answer): at most one
// entry per (run_id, source_entry_id) is enforced by migration 0086's partial
// unique index. Prompt construction for a stage repeats (retries, prompt-render
// fetches), so without the index one truncation would accumulate N entries and
// the observability surface would report one dropped answer as five. Exactly
// mirrors CategoryApprovalConditionsTruncated / migration 0068 (#2622).
const CategoryClarificationAnswersTruncated = "clarification_answers_truncated"

// loadClarificationAnswers scans the run's clarification_answered audit
// entries (newest-first) for the first entry carrying a non-empty rendered
// `conditions` blob — the operator's answers to a parked clarification_request
// (#1088). Returns the blob (capped at prompt.MaxClarificationAnswerBytes) or
// nil when none is found. Best-effort: WARN-logs and returns nil on any error.
//
// The cap is the SAME constant the renderer (prompt.writeClarificationAnswers)
// applies, so the loader and the renderer agree on ONE value and the #2871
// two-caps-lower-one-wins-silently shape cannot recur here (#3063: the historical
// 4000 was applied by BOTH, and the loader's cut was the binding one in
// production). When the stored blob exceeds the cap it is truncated AND a
// clarification_answers_truncated audit entry is appended (best-effort) so the
// residual drop is visible; that append is idempotent per (run, source answer
// entry) via migration 0086's partial unique index.
//
// This is a DEDICATED channel, isolated from loadApprovalConditions'
// approval_submitted entries: a plan stage parked at awaiting_input is NOT
// approved, so its answers must never ride a decision=approve entry. The
// plan-stage prompt branch feeds this into trigger.ApprovalConditions so the
// existing "Clarification answers (binding ...)" renderer fires on resume.
func (s *Server) loadClarificationAnswers(ctx context.Context, runID uuid.UUID) *string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "clarification_answered")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list clarification_answered for resume failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Conditions string `json:"conditions"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.Conditions != "" {
			c, truncated := prompt.CapText(payload.Conditions, prompt.MaxClarificationAnswerBytes)
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: loaded clarification answers into resumed plan prompt",
				slog.String("run_id", runID.String()),
				slog.Int("conditions_bytes", len(payload.Conditions)),
				slog.Bool("truncated", truncated),
			)
			if truncated {
				s.appendClarificationAnswersTruncatedAudit(ctx, runID, entries[i].ID, len(payload.Conditions))
			}
			return &c
		}
	}
	return nil
}

// appendClarificationAnswersTruncatedAudit records the residual truncation of a
// stored over-cap clarification-answers blob (#3063). Best-effort: a WARN-logged
// append failure never blocks prompt construction, matching the surrounding
// loader style. Payload records the original size, the cap, the dropped-byte
// count, tagged source="clarification_answered" (the channel the truncated blob
// was read from), AND source_entry_id — the id of the clarification_answered
// entry whose blob was truncated. source_entry_id is the key of migration
// 0086's partial unique index: it makes the append idempotent per (run, source
// answer set) so repeated prompt builds do not multiply the entry, while a
// SECOND, genuinely different over-cap answer set in the same run (a re-park
// and re-answer) still records its own truncation under its own key.
//
// On an 0086 collision (this truncation was already recorded on an earlier
// prompt build) AppendChained returns an
// audit.IsClarificationAnswersTruncatedDuplicate error; that is the benign
// already-recorded outcome, logged at INFO and NOT WARN. Every other append
// error keeps the WARN. Modelled line-for-line on
// appendApprovalConditionsTruncatedAudit (#2583/#2622), including its reasoning
// for adding no pre-read fast path: the append is reached only on the rare
// legacy over-cap path, so a doomed INSERT that rolls back is cheaper than an
// unconditional scan on every truncating build, and a read-then-append would
// reintroduce the check-then-append race #2594 was filed to eliminate.
func (s *Server) appendClarificationAnswersTruncatedAudit(ctx context.Context, runID, sourceEntryID uuid.UUID, originalBytes int) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"original_bytes":  originalBytes,
		"cap_bytes":       prompt.MaxClarificationAnswerBytes,
		"dropped_bytes":   originalBytes - prompt.MaxClarificationAnswerBytes,
		"source":          "clarification_answered",
		"source_entry_id": sourceEntryID.String(),
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryClarificationAnswersTruncated,
		Payload:   payload,
	}); err != nil {
		if audit.IsClarificationAnswersTruncatedDuplicate(err) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: clarification_answers_truncated already recorded for this answer set",
				slog.String("run_id", runID.String()),
				slog.String("source_entry_id", sourceEntryID.String()),
				slog.Int("original_bytes", originalBytes),
			)
			return
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: append clarification_answers_truncated audit failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// planRevisionDispatch reports whether a prompt serve is a plan-revision
// dispatch (#4867): the plan branch of each prompt handler loaded a durable
// plan_revised constraint into trigger.RevisionConstraint. It is the single
// source of promptResponse.PlanRevision on BOTH prompt endpoints, so the
// signed prompt and prompt-render can never disagree, and it shares
// loadRevisionConstraint with the prompt's "Revision constraint" section.
func planRevisionDispatch(revisionConstraint *string) bool {
	return revisionConstraint != nil
}

// loadRevisionConstraint scans the run's plan_revised audit entries
// (newest-first) for the first entry carrying a non-empty rendered
// `conditions` blob — the operator's binding design constraint for a
// plan-gate `revise` re-open (#1099). Returns the blob RAW — uncapped — or
// nil when none is found. Best-effort: WARN-logs and returns nil on any error.
//
// The loader deliberately does NOT cap (#2871). Exactly one site owns this
// channel's cap: the renderer (prompt.writeOperatorConstraint via
// prompt.MaxRevisionConstraintBytes), with handleRevisePlan gate-REFUSING an
// over-cap constraint before it can ever be persisted. Capping here as well was
// a SECOND silent truncation, and the lower of the two caps won — so a
// constraint the gate accepted could still be cut on the way to the prompt.
// This mirrors the loader/renderer split loadPriorRejectionFeedback already
// uses. An over-cap blob can therefore only be a legacy entry stored before the
// gate shipped; it is WARN-logged as its own event (distinct from the ordinary
// INFO load) so it is conspicuous to whoever is watching logs, and the renderer
// elides it loudly with an ADR-077 retrieval marker rather than a bare cut.
//
// This is a DEDICATED channel, isolated from loadApprovalConditions
// (approval_submitted) and loadClarificationAnswers (clarification_
// answered): the revise constraint must never ride a decision=approve or
// a clarification answer entry. The plan-stage prompt branch feeds this
// into trigger.RevisionConstraint so the dedicated "Revision constraint
// (binding ...)" renderer fires on the re-dispatch.
func (s *Server) loadRevisionConstraint(ctx context.Context, runID uuid.UUID) *string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryPlanRevised)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list plan_revised for revise resume failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Conditions string `json:"conditions"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.Conditions != "" {
			c := payload.Conditions
			if len(c) > prompt.MaxRevisionConstraintBytes {
				// A legacy over-cap entry: stored before handleRevisePlan
				// gained its refusal, so the renderer will elide it. WARN, not
				// INFO — this is an operational anomaly a log watcher should
				// see, not a routine load (#2871).
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"prompt: revision constraint exceeds the cap and will be elided in the plan prompt",
					slog.String("run_id", runID.String()),
					slog.Int("constraint_bytes", len(c)),
					slog.Int("max_bytes", prompt.MaxRevisionConstraintBytes),
				)
			} else {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
					"prompt: loaded revision constraint into re-dispatched plan prompt",
					slog.String("run_id", runID.String()),
					slog.Int("constraint_bytes", len(c)),
				)
			}
			return &c
		}
	}
	return nil
}

// loadRevisionBasePlan returns the run's most-recent plan artifact
// serialized to indented JSON — the revision base a plan-gate `revise`
// re-open carries so the planner revises the existing plan rather than
// replanning blank-slate (#1099). Returns nil when no plan artifact
// exists yet (impossible on a real revise, which only fires after a plan
// landed) or on any load/marshal error — best-effort, the prompt still
// binds the constraint without the base block.
func (s *Server) loadRevisionBasePlan(ctx context.Context, runID uuid.UUID) *string {
	p, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil || p == nil {
		return nil
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil
	}
	base := string(raw)
	return &base
}

// loadScopeCarryForward resolves the two scope channels a re-dispatched plan
// prompt carries (#2516): the ENUMERATED carry-forward path set (every path
// the revision base scoped, which the revised plan must carry forward or
// declare in scope_removals) and, when the previous revision was REFUSED for
// an undeclared narrowing, the restoration notice naming the dropped paths.
//
// The resolution order is LOAD-BEARING. The newest plan_scope_retry entry for
// the stage wins: its required_scope_files IS the authoritative carry-forward
// set (server-derived at refusal time from the base minus the declared
// removals) and its undeclared_removals is the refusal notice. ONLY when no
// such entry exists does it fall back to deriving the set from the newest
// plan artifact. That order matters because on a corrective re-dispatch the
// newest plan artifact is the REFUSED narrowed plan — deriving carry-forward
// from it would cement the very drop the retry exists to undo.
//
// Best-effort and warn-only throughout: an unwired AuditRepo, an audit read
// error, an undecodable payload, or a missing/unparseable plan artifact
// yields (nil, nil) and the prompt renders exactly as it does today.
//
// The audit-read-error and undecodable-payload legs deliberately return
// (nil, nil) rather than falling through to the artifact derivation. Both
// mean "a refusal MAY be recorded and I cannot read it" — and on a corrective
// re-dispatch the newest plan artifact is the REFUSED narrowed plan, so the
// fallback would render the narrowed set under the "authoritative scope set"
// heading and instruct the planner to cement the very drop the refusal
// rejected. Rendering nothing is strictly better than rendering that.
//
// NOTE on the artifact fallback: it does not itself test for a revise, so on
// ANY plan-stage prompt build with a plan artifact present it returns that
// artifact's scoped union. The "first-pass plan prompts stay byte-unchanged"
// guarantee therefore lives at the RENDERER: buildPlan writes the
// carry-forward list only inside its `RevisionConstraint != nil` block, and a
// first-pass dispatch records no plan_revised entry so that constraint is nil.
// Pinned by TestGetStagePrompt_Plan_NonRevise_NoCarryForwardSection.
func (s *Server) loadScopeCarryForward(ctx context.Context, runID, stageID uuid.UUID) ([]string, *prompt.ScopeRestoration) {
	if s.cfg.AuditRepo == nil {
		return nil, nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, categoryPlanScopeRetry)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list plan_scope_retry for carry-forward failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		// A refusal may be recorded and unreadable; the artifact fallback
		// would render the REFUSED plan's narrowed scope as authoritative.
		return nil, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].StageID != nil && *entries[i].StageID != stageID {
			continue
		}
		var payload struct {
			RequiredScopeFiles []string `json:"required_scope_files"`
			UndeclaredRemovals []string `json:"undeclared_removals"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			// Same hazard as the read error: this stage HAS a refusal entry,
			// it is just unreadable. Never fall through to the artifact.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: undecodable plan_scope_retry payload",
				slog.String("run_id", runID.String()),
				slog.String("error", err.Error()),
			)
			return nil, nil
		}
		if len(payload.RequiredScopeFiles) == 0 && len(payload.UndeclaredRemovals) == 0 {
			continue
		}
		var restoration *prompt.ScopeRestoration
		if len(payload.UndeclaredRemovals) > 0 {
			restoration = &prompt.ScopeRestoration{UndeclaredRemovals: payload.UndeclaredRemovals}
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded scope carry-forward from plan_scope_retry entry",
			slog.String("run_id", runID.String()),
			slog.Int("required_scope_files", len(payload.RequiredScopeFiles)),
			slog.Int("undeclared_removals", len(payload.UndeclaredRemovals)),
		)
		return payload.RequiredScopeFiles, restoration
	}

	// No refusal recorded for this stage: this is an ordinary revise, so the
	// carry-forward set is the newest plan artifact's own scoped path union.
	p, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil || p == nil {
		return nil, nil
	}
	paths := scopedPaths(p)
	if len(paths) == 0 {
		return nil, nil
	}
	return paths, nil
}

// resolveApprovalConditions returns the binding approve-with-conditions text
// for an implement-stage prompt, resolving across the decomposition fan-out
// boundary (#677). It first reads the run's own approval_submitted entries
// via loadApprovalConditions; for a decomposed child (DecomposedFrom != nil)
// that has no plan stage and no human approval gate of its own, this is
// always nil, so it falls back to the PARENT run's conditions — mirroring
// loadApprovedPlanForRun's parent walk (#558 approval-note delivery now
// reaches implement-only children).
//
// The child-first lookup keeps standalone runs unchanged (DecomposedFrom nil
// → exactly loadApprovalConditions(runRow.ID)) and future-proofs the case
// where a child ever gains its own gate: its own conditions win over the
// parent's.
//
// Runs minted by the CI-retry or category-B recovery paths (#978) carry
// ParentRunID instead of DecomposedFrom; they execute the parent's plan,
// so the parent's binding conditions fall through to them too —
// single-level only, mirroring the decomposition fallback (the deeper
// walk stays loadApprovedPlanForRun's plan-side mechanism).
func (s *Server) resolveApprovalConditions(ctx context.Context, runRow *run.Run) *string {
	if cond := s.loadApprovalConditions(ctx, runRow.ID); cond != nil {
		return cond
	}
	if runRow.DecomposedFrom != nil {
		cond := s.loadApprovalConditions(ctx, *runRow.DecomposedFrom)
		if cond != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: inherited approval conditions from decomposition parent",
				slog.String("child_run_id", runRow.ID.String()),
				slog.String("parent_run_id", runRow.DecomposedFrom.String()),
			)
		}
		return cond
	}
	if runRow.ParentRunID == nil {
		return nil
	}
	cond := s.loadApprovalConditions(ctx, *runRow.ParentRunID)
	if cond != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: inherited approval conditions from retry/recovery parent",
			slog.String("child_run_id", runRow.ID.String()),
			slog.String("parent_run_id", runRow.ParentRunID.String()),
		)
	}
	return cond
}

// resolveRecoveryScopeExemptions returns the operator scope exemptions for an
// implement-stage prompt, read from the run's OWN plan_reused_from audit entry
// (#1229). A recovery run — the new-child mint OR the in-place re-driven
// decomposition child (same id) — records exempted_paths on its own
// plan_reused_from entry, so NO fan-out parent fallback is needed (unlike
// resolveApprovalConditions): the exemptions belong to the run executing the
// implement stage. Returns nil on every non-recovery run (no plan_reused_from),
// keeping the response byte-identical to today. Best-effort: WARN-logs and
// returns nil on any error.
func (s *Server) resolveRecoveryScopeExemptions(ctx context.Context, runID uuid.UUID) []scopeExemption {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryPlanReusedFrom)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list plan_reused_from for scope exemptions failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			ExemptedPaths []scopeExemption `json:"exempted_paths"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if len(payload.ExemptedPaths) > 0 {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: loaded operator scope exemptions into implement prompt-response",
				slog.String("run_id", runID.String()),
				slog.Int("count", len(payload.ExemptedPaths)),
			)
			return payload.ExemptedPaths
		}
	}
	return nil
}

// loadRecoveryResumeReason returns the operator's resume_run reason recorded on
// the run's OWN plan_reused_from audit entry (#1229, Part D), capped at 4000
// bytes. nil when no plan_reused_from entry exists (every non-recovery run) or
// its reason is empty/whitespace — so normal prompts are byte-identical.
// Best-effort: WARN-logs and returns nil on any error. The caller appends this
// to trigger.ApprovalConditions so the recovery directive rides the existing
// #558 binding-conditions channel, mirroring approve_plan note delivery.
func (s *Server) loadRecoveryResumeReason(ctx context.Context, runID uuid.UUID) *string {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryPlanReusedFrom)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list plan_reused_from for resume reason failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.Reason) != "" {
			c, _ := prompt.CapText(payload.Reason, prompt.MaxConditionBytes)
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: loaded recovery resume reason into implement prompt conditions",
				slog.String("run_id", runID.String()),
				slog.Int("reason_bytes", len(payload.Reason)),
			)
			return &c
		}
	}
	return nil
}

// appendRecoveryResumeReason folds the recovery run's resume_run reason
// (#1229, Part D) into the implement prompt's binding conditions so the
// operator's steer at recovery reaches the agent through the existing #558
// "Approval conditions" channel. The reason is appended under a labeled
// marker so the agent can tell it apart from inherited approve-with-conditions
// text. When recoveryReason is nil the conditions are returned unchanged
// (every non-recovery run), keeping normal prompts byte-identical.
func appendRecoveryResumeReason(conditions, recoveryReason *string) *string {
	if recoveryReason == nil {
		return conditions
	}
	labeled := "Recovery directive (resume_run reason): " + *recoveryReason
	if conditions == nil {
		return &labeled
	}
	combined := *conditions + "\n\n" + labeled
	return &combined
}

// approvalEntryStageIsPlan reports whether an approval_submitted entry was
// recorded on a PLAN stage — the one stage whose approve runs the gates that
// validate the three approve-time scope channels (add_scope_files,
// remove_scope_files, add_scope_files_to_slice). It is the loader-side SECOND
// WALL for #2598: the recording-side fix (plan-block locals in
// handleSubmitApproval) makes non-plan recording unreachable by construction
// going forward, and THAT is the control; this wall exists so a row a PRE-fix
// non-plan approve may already have written stops folding into implement scope.
//
// It FAILS OPEN deliberately: an entry is dropped ONLY on positive confirmation
// that its recording stage is a non-plan stage (GetStage succeeded, the resolved
// type is non-empty, and it is not plan). Every other outcome folds the entry
// exactly as before — s.cfg.RunRepo == nil, a payload with no stage_id key, an
// unparseable stage_id, a GetStage error, and a resolved stage with an EMPTY
// type. Fail-closed would drop legitimate folds for every hand-built or legacy
// audit row that omits stage_id. Those degrade branches are reachable only by
// synthetic rows in practice: writeApprovalAudit (and its slash-command sibling
// writeSlashApprovalAudit) stamp stage_id unconditionally on every row the
// server writes, so for a real approve this filter is decisive.
//
// The implement prompt's scope reads, including a decomposed parent's fix-up
// slice-grant read, use approvalEntryStageIsPlanStrict instead (#6192 D92,
// D96), which refuses on a GetStage error. This fail-open form serves no
// scope: its callers are readApprovalScopeChannel's fail-open reads and the acceptance
// amendment fold (acceptance_amendments.go), a verdict input.
func (s *Server) approvalEntryStageIsPlan(ctx context.Context, entry *audit.Entry) bool {
	isPlan, err := s.approvalEntryStageIsPlanStrict(ctx, entry)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, stage lookup failed — folding",
			slog.String("audit_entry_id", entry.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	return isPlan
}

// approvalEntryStageIsPlanStrict is approvalEntryStageIsPlan for the implement
// prompt's scope reads (#6192 D92): a GetStage error is returned, so the row is
// never counted as a plan row on a failed lookup and the prompt refuses
// (scope_approval_unreadable). Every other degrade branch folds as
// approvalEntryStageIsPlan does, and so does a stage the store reports as not
// found (run.ErrNotFound) or a nil stage: those are answers a retry cannot
// change, and the watch clearance reads the same row as unknown evidence
// (clearanceApprovalEntryStageIsPlan), never as a narrower set.
func (s *Server) approvalEntryStageIsPlanStrict(ctx context.Context, entry *audit.Entry) (bool, error) {
	if s.cfg.RunRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, no run repo — folding",
			slog.String("audit_entry_id", entry.ID.String()),
		)
		return true, nil
	}
	var payload struct {
		StageID string `json:"stage_id"`
	}
	if err := json.Unmarshal(entry.Payload, &payload); err != nil || payload.StageID == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, no stage_id on payload — folding",
			slog.String("audit_entry_id", entry.ID.String()),
		)
		return true, nil
	}
	stageID, err := uuid.Parse(payload.StageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, unparseable stage_id — folding",
			slog.String("audit_entry_id", entry.ID.String()),
			slog.String("stage_id", payload.StageID),
		)
		return true, nil
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil && !errors.Is(err, run.ErrNotFound) {
		return false, fmt.Errorf("entry %s stage %s lookup: %w", entry.ID, stageID, err)
	}
	if stage == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, stage lookup failed — folding",
			slog.String("audit_entry_id", entry.ID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return true, nil
	}
	if stage.Type == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: approval stage-type filter degraded, empty resolved stage type — folding",
			slog.String("audit_entry_id", entry.ID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return true, nil
	}
	if stage.Type != run.StageTypePlan {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"prompt: dropped approve-time scope channel recorded off the plan stage",
			slog.String("audit_entry_id", entry.ID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("stage_type", string(stage.Type)),
		)
		return false, nil
	}
	return true, nil
}

// errApprovalScopeUnreadable marks a failed approval_submitted read feeding
// the implement prompt's scope (#6192 H1, D92): the add_scope_files,
// remove_scope_files, add_scope_files_to_slice or move_scope_files_to_slice
// read, on the run or on the DecomposedFrom / ParentRunID parent it inherits
// from, a decomposed parent's fix-up slice-grant read (D96,
// parentSliceGrantRecords), or a failed GetStage lookup of a candidate row's
// stage. Both prompt
// endpoints refuse an implement stage on it (503 scope_approval_unreadable,
// writeScopeApprovalUnreadable) rather than serve a scope composed from a
// partial read: a missing removal, move or (through the would-empty guard)
// addition serves a WIDER scope that a later successful clearance read
// narrows, leaving the runner holding a path the watch clearance no longer
// reports (D75: the clearance is never narrower than served scope).
var errApprovalScopeUnreadable = errors.New("approval scope unreadable")

// approvalStageLookupChannel names a failed GetStage lookup of a candidate
// approval row's stage in an approvalScopeReadError.
const approvalStageLookupChannel = "approval_stage_lookup"

// approvalScopeReadError is one failed strict approval scope read: channel is
// the approval_submitted field the read resolves (or
// approvalStageLookupChannel), runID the run whose rows it read.
type approvalScopeReadError struct {
	channel string
	runID   uuid.UUID
	err     error
}

func (e *approvalScopeReadError) Error() string {
	return fmt.Sprintf("approval %s read for run %s: %v", e.channel, e.runID, e.err)
}

func (e *approvalScopeReadError) Unwrap() error { return e.err }

func (*approvalScopeReadError) Is(target error) bool { return target == errApprovalScopeUnreadable }

// readApprovalScopeChannel scans runID's approval_submitted entries
// newest-first for the first one pick accepts (decision approve, channel
// non-empty) whose recording stage is a plan stage (#2598), and returns pick's
// value. A run with no such row, or no audit repository, is the zero value
// with no error.
//
// strict is the implement prompt's read (#6192 D92): a list error or a failed
// stage lookup (approvalEntryStageIsPlanStrict) is an *approvalScopeReadError
// naming channel. Fail-open (every other consumer) WARN-logs a list error and
// returns the zero value, and folds a row whose stage lookup failed
// (approvalEntryStageIsPlan).
func readApprovalScopeChannel[T any](s *Server, ctx context.Context, runID uuid.UUID, channel string, strict bool, pick func(payload []byte) (T, bool)) (T, error) {
	var zero T
	if s.cfg.AuditRepo == nil {
		return zero, nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil {
		if strict {
			return zero, &approvalScopeReadError{channel: channel, runID: runID, err: err}
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list approval_submitted for "+channel+" failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return zero, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		v, ok := pick(entries[i].Payload)
		if !ok {
			continue
		}
		var isPlan bool
		if strict {
			isPlan, err = s.approvalEntryStageIsPlanStrict(ctx, entries[i])
			if err != nil {
				return zero, &approvalScopeReadError{channel: approvalStageLookupChannel, runID: runID, err: err}
			}
		} else {
			isPlan = s.approvalEntryStageIsPlan(ctx, entries[i])
		}
		if !isPlan {
			continue
		}
		return v, nil
	}
	return zero, nil
}

// walkApprovalScopePaths is the own-then-parent walk the flat path channels
// (add_scope_files, remove_scope_files) share: the run's own read first; for a
// decomposed child with no row of its own, its DecomposedFrom parent's, else a
// retry/recovery child's ParentRunID parent's. read is one run's read; its
// error is returned (only a strict read returns one).
func (s *Server) walkApprovalScopePaths(ctx context.Context, runRow *run.Run, channel string, read func(uuid.UUID) ([]string, error)) ([]string, error) {
	if paths, err := read(runRow.ID); err != nil || len(paths) > 0 {
		return paths, err
	}
	if runRow.DecomposedFrom != nil {
		paths, err := read(*runRow.DecomposedFrom)
		if err != nil {
			return nil, err
		}
		if len(paths) > 0 {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: inherited "+channel+" from decomposition parent",
				slog.String("child_run_id", runRow.ID.String()),
				slog.String("parent_run_id", runRow.DecomposedFrom.String()),
			)
		}
		return paths, nil
	}
	if runRow.ParentRunID == nil {
		return nil, nil
	}
	paths, err := read(*runRow.ParentRunID)
	if err != nil {
		return nil, err
	}
	if len(paths) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: inherited "+channel+" from retry/recovery parent",
			slog.String("child_run_id", runRow.ID.String()),
			slog.String("parent_run_id", runRow.ParentRunID.String()),
		)
	}
	return paths, nil
}

// loadApprovalAddScopeFiles scans the run's approval_submitted audit entries
// (newest-first) for the first entry where decision=="approve" and returns its
// structured add_scope_files slice (#824). Returns nil when none is found.
// Best-effort: WARN-logs and returns nil on any error. The implement prompt
// reads the strict form (readApprovalAddScopeFiles, #6192 D92).
//
// A candidate row recorded off a PLAN stage is skipped (#2598,
// approvalEntryStageIsPlan) and the scan continues to an older legitimate row.
func (s *Server) loadApprovalAddScopeFiles(ctx context.Context, runID uuid.UUID) []string {
	paths, _ := s.readApprovalAddScopeFiles(ctx, runID, false)
	return paths
}

// readApprovalAddScopeFiles is loadApprovalAddScopeFiles with the strict
// selector (readApprovalScopeChannel): strict, a failed read is an
// *approvalScopeReadError.
func (s *Server) readApprovalAddScopeFiles(ctx context.Context, runID uuid.UUID, strict bool) ([]string, error) {
	paths, err := readApprovalScopeChannel(s, ctx, runID, "add_scope_files", strict, func(raw []byte) ([]string, bool) {
		var payload struct {
			Decision      string   `json:"decision"`
			AddScopeFiles []string `json:"add_scope_files"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, false
		}
		return payload.AddScopeFiles, payload.Decision == "approve" && len(payload.AddScopeFiles) > 0
	})
	if len(paths) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded structured add_scope_files for implement scope",
			slog.String("run_id", runID.String()),
			slog.Int("count", len(paths)),
		)
	}
	return paths, err
}

// resolveApprovalAddScopeFiles is the SOLE fold source for approve-time
// scope.files additions. Every consumer reads it: the enforced implement scope
// (mergeStructuredScopeFiles, on both the dispatch and render prompt paths,
// through its strict form resolveApprovalAddScopeFilesStrict),
// the agent-facing shown set (shownScopeFilesForPrompt), the reviewer drift
// baseline (amendedScopeFilesForReview), and trace.go's
// operator-deliberate-add provenance sets. It returns the FLAT add_scope_files
// paths (#824) unioned with the paths the per-slice channel (#2515) targeted at
// THIS run's own slice — routing the per-slice channel through this one
// function is what makes every consumer inherit it with no new call site to
// miss. A run with no SliceIndex, or a slice with no recorded entry, unions
// nothing and returns the identical result as before #2515. Every read is
// fail-open here: its callers (the shown set, the review baselines and trace
// provenance) display or judge scope and serve none (#6192 D96).
func (s *Server) resolveApprovalAddScopeFiles(ctx context.Context, runRow *run.Run) []string {
	paths, _ := s.composeApprovalAddScopeFiles(ctx, runRow, false)
	return paths
}

// resolveApprovalAddScopeFilesStrict is resolveApprovalAddScopeFiles for the
// implement prompt's enforced scope (#6192 D92): a failed flat add, slice
// grant or slice move read (or a parent fallback read, or a stage lookup) is
// an *approvalScopeReadError, and both prompt endpoints refuse on it. A
// missing addition can serve a WIDER scope: subtractScopePaths keeps every
// path when the removal would empty the add-less scope.
func (s *Server) resolveApprovalAddScopeFilesStrict(ctx context.Context, runRow *run.Run) ([]string, error) {
	return s.composeApprovalAddScopeFiles(ctx, runRow, true)
}

// composeApprovalAddScopeFiles is the shared body of the two add resolvers.
func (s *Server) composeApprovalAddScopeFiles(ctx context.Context, runRow *run.Run, strict bool) ([]string, error) {
	flat, err := s.resolveApprovalFlatAddScopeFiles(ctx, runRow, strict)
	if err != nil {
		return nil, err
	}
	slicePaths, err := s.readResolvedSliceAddScopeFiles(ctx, runRow, strict)
	if err != nil {
		return nil, err
	}
	// Destination side of the per-slice MOVE channel (#2596): the paths moved
	// INTO this child's own slice. Routing them through THIS sole fold source is
	// what makes every consumer — enforced scope, shown set, reviewer drift
	// baseline, trace provenance — inherit the move's destination side with no new
	// call site. gained is empty for a child that is not the destination of any
	// recorded move, so a no-move run returns the identical result as before.
	gained, _, err := s.resolveApprovalSliceMoves(ctx, runRow, strict)
	if err != nil {
		return nil, err
	}
	if len(slicePaths) == 0 && len(gained) == 0 {
		return flat, nil
	}
	seen := make(map[string]struct{}, len(flat)+len(slicePaths)+len(gained))
	out := make([]string, 0, len(flat)+len(slicePaths)+len(gained))
	add := func(paths []string) {
		for _, p := range paths {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	add(flat)
	add(slicePaths)
	add(gained)
	return out, nil
}

// resolveApprovalFlatAddScopeFiles returns the structured FLAT add_scope_files
// paths for an implement-stage prompt, resolving across the decomposition
// fan-out boundary (#824, mirroring resolveApprovalConditions / #677). It reads
// the run's own approval_submitted entries first; for a decomposed child with
// no gate of its own that yields nil, so it falls back to the PARENT run's
// paths so folded paths reach implement-only decomposed children.
//
// CI-retry / category-B recovery children (#978) carry ParentRunID instead
// of DecomposedFrom and get the same single-level fallback: the parent's
// folded paths were part of its effective scope and must reach the
// recovery implement stage too.
//
// Split out of resolveApprovalAddScopeFiles when the per-slice channel (#2515)
// joined the fold; the walk is walkApprovalScopePaths. strict (#6192 D92)
// returns a failed own or parent read; fail-open, each read degrades to none.
func (s *Server) resolveApprovalFlatAddScopeFiles(ctx context.Context, runRow *run.Run, strict bool) ([]string, error) {
	return s.walkApprovalScopePaths(ctx, runRow, "add_scope_files", func(id uuid.UUID) ([]string, error) {
		return s.readApprovalAddScopeFiles(ctx, id, strict)
	})
}

// loadApprovalSliceAddScopeFiles scans the run's approval_submitted audit
// entries (newest-first) for the first approve carrying a non-empty
// add_scope_files_to_slice map and returns it (#2515). The per-slice mirror of
// loadApprovalAddScopeFiles; the map is CANONICAL index-keyed form (the gate
// canonicalises before recording), so the key is strconv.Itoa(slice_index).
// Best-effort: WARN-logs and returns nil on any error. The implement prompt
// reads the strict form (readApprovalSliceAddScopeFiles, #6192 D92), and so
// does a decomposed parent's fix-up union (parentSliceGrantRecords strict,
// D96). Its one remaining caller, the approve-time cap gate's
// effectiveScopePathSet, counts headroom and serves no scope, so it stays
// fail-open.
//
// A candidate row recorded off a PLAN stage is skipped (#2598,
// approvalEntryStageIsPlan) and the scan continues to an older legitimate row.
func (s *Server) loadApprovalSliceAddScopeFiles(ctx context.Context, runID uuid.UUID) map[string][]string {
	m, _ := s.readApprovalSliceAddScopeFiles(ctx, runID, false)
	return m
}

// readApprovalSliceAddScopeFiles is loadApprovalSliceAddScopeFiles with the
// strict selector (readApprovalScopeChannel).
func (s *Server) readApprovalSliceAddScopeFiles(ctx context.Context, runID uuid.UUID, strict bool) (map[string][]string, error) {
	m, err := readApprovalScopeChannel(s, ctx, runID, "add_scope_files_to_slice", strict, func(raw []byte) (map[string][]string, bool) {
		var payload struct {
			Decision             string              `json:"decision"`
			AddScopeFilesToSlice map[string][]string `json:"add_scope_files_to_slice"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, false
		}
		return payload.AddScopeFilesToSlice, payload.Decision == "approve" && len(payload.AddScopeFilesToSlice) > 0
	})
	if len(m) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded per-slice add_scope_files for implement scope",
			slog.String("run_id", runID.String()),
			slog.Int("slice_count", len(m)),
		)
	}
	return m, err
}

// resolveApprovalSliceAddScopeFiles returns the per-slice add_scope_files paths
// targeted at THIS run's own slice (#2515), or nil.
//
// It returns paths ONLY for a decomposition fan-out child — DecomposedFrom AND
// SliceIndex both non-nil — and selects solely m[strconv.Itoa(*SliceIndex)], so
// a path added to one slice reaches that slice and NO other. That single
// selection is what upholds single-owner-file across the channel; folding the
// whole map would reproduce the exact add/add fan-in #2103's refusal names.
//
// It reads the run's own approval_submitted rows first, then falls back to the
// decomposition parent's — the same single-level fan-out walk
// resolveApprovalFlatAddScopeFiles does, and the one that matters in practice
// since the gate that records the map lives on the PARENT's plan stage.
//
// A run with a nil SliceIndex folds NOTHING, deliberately: a plan-stage-less
// recovery child of a decomposed parent (#2027 case 1) inherits the parent's
// FULL declared scope, and folding the union there would widen its scope beyond
// what any single slice was granted. An out-of-range persisted SliceIndex
// likewise folds nothing (no such key) rather than falling back to another
// slice's paths. Fail-open; the implement prompt reads it strictly through
// resolveApprovalAddScopeFilesStrict (#6192 D92).
func (s *Server) resolveApprovalSliceAddScopeFiles(ctx context.Context, runRow *run.Run) []string {
	paths, _ := s.readResolvedSliceAddScopeFiles(ctx, runRow, false)
	return paths
}

// readResolvedSliceAddScopeFiles is resolveApprovalSliceAddScopeFiles' body;
// strict, a failed own or parent read is returned.
func (s *Server) readResolvedSliceAddScopeFiles(ctx context.Context, runRow *run.Run, strict bool) ([]string, error) {
	if runRow.DecomposedFrom == nil || runRow.SliceIndex == nil {
		return nil, nil
	}
	m, err := s.readApprovalSliceAddScopeFiles(ctx, runRow.ID, strict)
	if err != nil {
		return nil, err
	}
	if len(m) == 0 {
		if m, err = s.readApprovalSliceAddScopeFiles(ctx, *runRow.DecomposedFrom, strict); err != nil {
			return nil, err
		}
	}
	if len(m) == 0 {
		return nil, nil
	}
	paths := m[strconv.Itoa(*runRow.SliceIndex)]
	if len(paths) == 0 {
		return nil, nil
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"prompt: folded per-slice add_scope_files for this child's own slice",
		slog.String("child_run_id", runRow.ID.String()),
		slog.Int("slice_index", *runRow.SliceIndex),
		slog.Int("count", len(paths)),
	)
	return paths, nil
}

// loadApprovalSliceMoveScopeFiles scans the run's approval_submitted audit
// entries (newest-first) for the first approve carrying a non-empty
// move_scope_files_to_slice map and returns it (#2596). The per-slice MOVE
// mirror of loadApprovalSliceAddScopeFiles; the map is CANONICAL index-keyed
// DESTINATION form (the gate canonicalises before recording), so the key is
// strconv.Itoa(destination_slice_index). Best-effort: WARN-logs and returns nil
// on any error. A second approve carrying a non-empty map SUPERSEDES an earlier
// one (newest-first, first-wins), matching every sibling channel. The
// implement prompt reads the strict form (readApprovalSliceMoveScopeFiles,
// #6192 D92).
//
// A candidate row recorded off a PLAN stage is skipped (#2598,
// approvalEntryStageIsPlan) and the scan continues to an older legitimate row.
func (s *Server) loadApprovalSliceMoveScopeFiles(ctx context.Context, runID uuid.UUID) map[string][]string {
	m, _ := s.readApprovalSliceMoveScopeFiles(ctx, runID, false)
	return m
}

// readApprovalSliceMoveScopeFiles is loadApprovalSliceMoveScopeFiles with the
// strict selector (readApprovalScopeChannel).
func (s *Server) readApprovalSliceMoveScopeFiles(ctx context.Context, runID uuid.UUID, strict bool) (map[string][]string, error) {
	m, err := readApprovalScopeChannel(s, ctx, runID, "move_scope_files_to_slice", strict, func(raw []byte) (map[string][]string, bool) {
		var payload struct {
			Decision              string              `json:"decision"`
			MoveScopeFilesToSlice map[string][]string `json:"move_scope_files_to_slice"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, false
		}
		return payload.MoveScopeFilesToSlice, payload.Decision == "approve" && len(payload.MoveScopeFilesToSlice) > 0
	})
	if len(m) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded per-slice move_scope_files for implement scope",
			slog.String("run_id", runID.String()),
			slog.Int("slice_count", len(m)),
		)
	}
	return m, err
}

// resolveApprovalSliceMoves returns the two sides of the per-slice MOVE channel
// for THIS run (#2596): `gained` is every path moved INTO this child's own slice,
// `lost` is every path moved AWAY from it. Both are nil unless this is a
// decomposition fan-out child (DecomposedFrom AND SliceIndex both non-nil) — the
// same guard resolveApprovalSliceAddScopeFiles uses, because a nil-SliceIndex
// recovery child inherits the parent's FULL declared scope and must fold nothing.
//
// It reads the run's own approval_submitted rows first, then falls back one level
// to the decomposition parent's — the gate that records the map lives on the
// PARENT's plan stage, so that fallback is the one that matters in practice.
//
// gained is m[strconv.Itoa(*SliceIndex)]; lost is every path under EVERY OTHER
// key. lost is deliberately NOT filtered against this slice's declared scope:
// subtracting a path this slice never owned is a harmless no-op on a set
// difference, so no plan re-read is needed to compute it.
//
// The implement prompt reads both sides strictly (#6192 D92):
// requireDecomposedScope for lost and resolveApprovalAddScopeFilesStrict for
// gained, because a missing lost side would serve the moved-away path and its
// *_test.go sibling to the source slice. strict returns a failed own or parent
// read; fail-open (resolveApprovalAddScopeFiles), each read degrades to none.
func (s *Server) resolveApprovalSliceMoves(ctx context.Context, runRow *run.Run, strict bool) (gained, lost []string, err error) {
	if runRow.DecomposedFrom == nil || runRow.SliceIndex == nil {
		return nil, nil, nil
	}
	m, err := s.readApprovalSliceMoveScopeFiles(ctx, runRow.ID, strict)
	if err != nil {
		return nil, nil, err
	}
	if len(m) == 0 {
		if m, err = s.readApprovalSliceMoveScopeFiles(ctx, *runRow.DecomposedFrom, strict); err != nil {
			return nil, nil, err
		}
	}
	if len(m) == 0 {
		return nil, nil, nil
	}
	ownKey := strconv.Itoa(*runRow.SliceIndex)
	gained = m[ownKey]
	for k, paths := range m {
		if k == ownKey {
			continue
		}
		lost = append(lost, paths...)
	}
	// Deterministic order despite Go's randomized map iteration, so the enforced
	// scope and prompt-hash stay byte-stable across builds.
	sort.Strings(lost)
	if len(gained) > 0 || len(lost) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: resolved per-slice move for this child's own slice",
			slog.String("child_run_id", runRow.ID.String()),
			slog.Int("slice_index", *runRow.SliceIndex),
			slog.Int("gained", len(gained)),
			slog.Int("lost", len(lost)),
		)
	}
	return gained, lost, nil
}

// loadApprovalRemoveScopeFilesFailOpen is loadApprovalRemoveScopeFiles'
// fail-open form for the consumers that are not the implement scope: the
// acceptance prompt's dropped-path context, the advisory overlayOverlapScope
// and the review baseline's walk (resolveApprovalRemoveScopeFiles). It
// WARN-logs and returns nil on a read error, and folds a row whose stage
// lookup failed (approvalEntryStageIsPlan).
func (s *Server) loadApprovalRemoveScopeFilesFailOpen(ctx context.Context, runID uuid.UUID) []string {
	paths, _ := s.readApprovalRemoveScopeFiles(ctx, runID, false)
	return paths
}

// loadApprovalRemoveScopeFiles scans the run's approval_submitted audit
// entries (newest-first) for the first approve carrying remove_scope_files and
// returns its paths (#1726). The inverse of loadApprovalAddScopeFiles: the
// prompt builder subtracts these from the effective scope. It is the strict
// read (#6192 H1, D92): a list error or a failed stage lookup is an
// *approvalScopeReadError (errApprovalScopeUnreadable); a genuinely absent
// removal (no matching row, or no audit repository) is nil with no error.
//
// A candidate row recorded off a PLAN stage is skipped (#2598,
// approvalEntryStageIsPlanStrict) and the scan continues to an older legitimate row.
func (s *Server) loadApprovalRemoveScopeFiles(ctx context.Context, runID uuid.UUID) ([]string, error) {
	return s.readApprovalRemoveScopeFiles(ctx, runID, true)
}

// readApprovalRemoveScopeFiles is the remove_scope_files read with the strict
// selector (readApprovalScopeChannel).
func (s *Server) readApprovalRemoveScopeFiles(ctx context.Context, runID uuid.UUID, strict bool) ([]string, error) {
	paths, err := readApprovalScopeChannel(s, ctx, runID, "remove_scope_files", strict, func(raw []byte) ([]string, bool) {
		var payload struct {
			Decision         string   `json:"decision"`
			RemoveScopeFiles []string `json:"remove_scope_files"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, false
		}
		return payload.RemoveScopeFiles, payload.Decision == "approve" && len(payload.RemoveScopeFiles) > 0
	})
	if len(paths) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: loaded structured remove_scope_files for implement scope",
			slog.String("run_id", runID.String()),
			slog.Int("count", len(paths)),
		)
	}
	return paths, err
}

// resolveApprovalRemoveScopeFiles is resolveApprovalRemoveScopeFilesStrict's
// fail-open form for the review baseline (parentFanOutScopeForReview): each
// read degrades to no removal, as before #6192 H1. The implement prompt never
// reads it.
func (s *Server) resolveApprovalRemoveScopeFiles(ctx context.Context, runRow *run.Run) []string {
	paths, _ := s.walkApprovalScopePaths(ctx, runRow, "remove_scope_files", func(id uuid.UUID) ([]string, error) {
		return s.loadApprovalRemoveScopeFilesFailOpen(ctx, id), nil
	})
	return paths
}

// resolveApprovalRemoveScopeFilesStrict returns the structured
// remove_scope_files paths for an implement-stage prompt, resolving across the
// decomposition fan-out boundary (#1726, mirroring resolveApprovalAddScopeFiles
// / #824). It reads the run's own approval_submitted entries first; for a
// decomposed child with no gate of its own that yields nil, so it falls back to
// the PARENT run's paths so removals reach implement-only decomposed children.
// CI-retry / category-B recovery children carry ParentRunID and get the same
// single-level fallback. A failed read on the run or on that parent is an
// *approvalScopeReadError (#6192 H1): both prompt endpoints refuse on it
// rather than serve the removal unsubtracted.
func (s *Server) resolveApprovalRemoveScopeFilesStrict(ctx context.Context, runRow *run.Run) ([]string, error) {
	return s.walkApprovalScopePaths(ctx, runRow, "remove_scope_files", func(id uuid.UUID) ([]string, error) {
		return s.loadApprovalRemoveScopeFiles(ctx, id)
	})
}

// writeScopeApprovalUnreadable is both prompt endpoints' refusal when an
// approval read feeding the implement scope fails (#6192 H1, D92: the
// add_scope_files, remove_scope_files, add_scope_files_to_slice or
// move_scope_files_to_slice read, on the run or its inherited parent, or a
// candidate row's stage lookup): 503 scope_approval_unreadable, retryable (the
// runner's FetchPrompt retries a 5xx); the message names the failed read (the
// channel, or the stage lookup), never its cause. scope_removal_unreadable,
// the code the removal-only refusal carried, is a documented alias of this
// code. No scope set is served. The read cause rides internalCauseKey
// (operator log only).
func (s *Server) writeScopeApprovalUnreadable(w http.ResponseWriter, r *http.Request, runID uuid.UUID, err error) {
	read := "an approval_submitted read"
	var readErr *approvalScopeReadError
	if errors.As(err, &readErr) {
		read = "the approval_submitted " + readErr.channel + " read"
		if readErr.channel == approvalStageLookupChannel {
			read = "an approval_submitted row's stage lookup"
		}
	}
	s.writeError(w, r, http.StatusServiceUnavailable, "scope_approval_unreadable",
		read+" failed, so the implement scope is not served; retry the prompt fetch",
		map[string]any{"run_id": runID.String(), "retryable": true, internalCauseKey: err.Error()})
}

// loadApprovalBindingAssertions scans the run's approval_submitted audit
// entries (newest-first) for the first entry where decision=="approve" and
// returns its structured binding_assertions slice (#1171). Returns nil when
// none is found. Best-effort: WARN-logs and returns nil on any error.
func (s *Server) loadApprovalBindingAssertions(ctx context.Context, runID uuid.UUID) []bindingAssertion {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: list approval_submitted for binding_assertions failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		var payload struct {
			Decision          string             `json:"decision"`
			BindingAssertions []bindingAssertion `json:"binding_assertions"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			continue
		}
		if payload.Decision == "approve" && len(payload.BindingAssertions) > 0 {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: loaded binding_assertions for implement prompt-response",
				slog.String("run_id", runID.String()),
				slog.Int("count", len(payload.BindingAssertions)),
			)
			return payload.BindingAssertions
		}
	}
	return nil
}

// resolveApprovalBindingAssertions returns the operator-declared binding
// assertions for an implement-stage prompt, resolving across the decomposition
// fan-out boundary (#1171, mirroring resolveApprovalAddScopeFiles / #824). It
// reads the run's own approval_submitted entries first; for a decomposed child
// with no gate of its own that yields nil, so it falls back to the PARENT
// run's declared assertions so they reach implement-only decomposed children.
//
// CI-retry / category-B recovery children (#978) carry ParentRunID instead of
// DecomposedFrom and get the same single-level fallback: the parent's declared
// assertions were part of its effective approval contract and must reach the
// recovery implement stage too.
func (s *Server) resolveApprovalBindingAssertions(ctx context.Context, runRow *run.Run) []bindingAssertion {
	if a := s.loadApprovalBindingAssertions(ctx, runRow.ID); len(a) > 0 {
		return a
	}
	if runRow.DecomposedFrom != nil {
		a := s.loadApprovalBindingAssertions(ctx, *runRow.DecomposedFrom)
		if len(a) > 0 {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"prompt: inherited binding_assertions from decomposition parent",
				slog.String("child_run_id", runRow.ID.String()),
				slog.String("parent_run_id", runRow.DecomposedFrom.String()),
			)
		}
		return a
	}
	if runRow.ParentRunID == nil {
		return nil
	}
	a := s.loadApprovalBindingAssertions(ctx, *runRow.ParentRunID)
	if len(a) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"prompt: inherited binding_assertions from retry/recovery parent",
			slog.String("child_run_id", runRow.ID.String()),
			slog.String("parent_run_id", runRow.ParentRunID.String()),
		)
	}
	return a
}

// Strict scope evidence for the watch clearance (E5717.1, #6036 R1, S2, V11).
// The legacy plan loader above is best-effort for the prompt path (a malformed
// plan walks to the parent). The prompt's approval scope reads fail closed on a
// list error or a failed stage lookup (readApprovalScopeChannel, #6192 D92)
// but still fold a row whose stage is missing or has no stage_id. The
// clearance must never read "no scope" or "path removed" from a failed read,
// because either can turn an overlap into a clearance. The clearance* loaders
// below mirror those scans but return an error on every degraded branch;
// clearanceResolveScope (scope_overlap.go) maps the error to evidence. The plan
// walk takes the run ROW and admits each parent through clearanceInheritedRun
// (same tenant and repository), and the four approval scope channels come from
// ONE strict approval_submitted read, clearanceLoadApprovalScope (#6192).
var (
	// errClearanceScopeUnresolved: a repository the read needs is not wired
	// (nil ArtifactRepo, RunRepo or AuditRepo) or the parent walk hit its
	// depth cap, so the scope cannot be resolved. Evidence scope_unresolved.
	errClearanceScopeUnresolved = errors.New("clearance scope unresolved")
	// errClearancePlanMalformed: the run's newest standard_v1 plan artifact
	// does not unmarshal. The strict loader stops here and never walks to the
	// parent's plan. Evidence scope_read_failed.
	errClearancePlanMalformed = errors.New("clearance plan artifact malformed")
	// errClearanceStageUnverifiable: an approval entry's stage could not be
	// verified as a plan stage (no run repository, no or unparseable stage_id,
	// a GetStage error or nil stage, an empty stage type). Evidence
	// scope_unresolved.
	errClearanceStageUnverifiable = errors.New("clearance approval stage unverifiable")
	// errClearanceApprovalUndecodable: an approval_submitted payload does not
	// decode. Evidence scope_read_failed.
	errClearanceApprovalUndecodable = errors.New("clearance approval payload undecodable")
)

// clearanceLoadApprovedPlanForRun is loadApprovedPlanForRun's strict twin: the
// same ParentRunID walk bounded by retryPlanChainDepth, starting at the run
// ROW, but every hop to a parent first passes clearanceInheritedRun against
// the ORIGIN run (same tenant under overlapSameTenant, same repository), so a
// foreign parent's stages and plan are never read (#6192). A nil ArtifactRepo
// or RunRepo, a refused parent and a depth cap are errClearanceScopeUnresolved,
// a malformed plan is errClearancePlanMalformed (never a walk to the parent),
// and a GetRun error is returned. (nil, nil) means no plan anywhere on the walk.
func (s *Server) clearanceLoadApprovedPlanForRun(ctx context.Context, runRow *run.Run) (*plan.Plan, error) {
	if s.cfg.ArtifactRepo == nil || s.cfg.RunRepo == nil {
		return nil, errClearanceScopeUnresolved
	}
	current := runRow
	for depth := 0; depth < retryPlanChainDepth; depth++ {
		p, found, err := s.clearanceTryLoadPlanForRun(ctx, current.ID)
		if err != nil {
			return nil, err
		}
		if found {
			return p, nil
		}
		if current.ParentRunID == nil {
			return nil, nil
		}
		parent, err := s.clearanceInheritedRun(ctx, runRow, *current.ParentRunID)
		if err != nil {
			return nil, fmt.Errorf("parent walk: %w", err)
		}
		current = parent
	}
	return nil, fmt.Errorf("%w: parent walk from run %s hit depth cap %d", errClearanceScopeUnresolved, runRow.ID, retryPlanChainDepth)
}

// clearanceTryLoadPlanForRun is tryLoadPlanForRun's strict twin: it picks the
// same artifact, but an artifact that does not unmarshal is
// errClearancePlanMalformed instead of (nil, false, nil).
func (s *Server) clearanceTryLoadPlanForRun(ctx context.Context, runID uuid.UUID) (*plan.Plan, bool, error) {
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, false, fmt.Errorf("list stages for run: %w", err)
	}
	var planStageID uuid.UUID
	for _, st := range stages {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
			break
		}
	}
	if planStageID == uuid.Nil {
		return nil, false, nil
	}
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, planStageID)
	if err != nil {
		return nil, false, fmt.Errorf("list plan stage artifacts: %w", err)
	}
	var picked *artifact.Artifact
	for _, a := range arts {
		if a.Kind != artifact.KindPlan {
			continue
		}
		if a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
			picked = a
		}
	}
	if picked == nil {
		return nil, false, nil
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		return nil, false, fmt.Errorf("%w: run %s artifact %s: %v", errClearancePlanMalformed, runID, picked.ID, err)
	}
	return &p, true, nil
}

// clearanceApprovalEntryStageIsPlan is approvalEntryStageIsPlan's strict
// twin. It answers (true, nil) for a plan stage and (false, nil) for a
// positively resolved non-plan stage; every branch where the legacy filter
// degrades and folds is errClearanceStageUnverifiable instead.
func (s *Server) clearanceApprovalEntryStageIsPlan(ctx context.Context, entry *audit.Entry) (bool, error) {
	if s.cfg.RunRepo == nil {
		return false, fmt.Errorf("%w: no run repository", errClearanceStageUnverifiable)
	}
	var payload struct {
		StageID string `json:"stage_id"`
	}
	if err := json.Unmarshal(entry.Payload, &payload); err != nil || payload.StageID == "" {
		return false, fmt.Errorf("%w: entry %s carries no stage_id", errClearanceStageUnverifiable, entry.ID)
	}
	stageID, err := uuid.Parse(payload.StageID)
	if err != nil {
		return false, fmt.Errorf("%w: entry %s stage_id unparseable", errClearanceStageUnverifiable, entry.ID)
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage == nil {
		return false, fmt.Errorf("%w: entry %s stage %s lookup failed", errClearanceStageUnverifiable, entry.ID, stageID)
	}
	if stage.Type == "" {
		return false, fmt.Errorf("%w: entry %s stage %s has an empty type", errClearanceStageUnverifiable, entry.ID, stageID)
	}
	return stage.Type == run.StageTypePlan, nil
}

// clearanceApprovalScope is the four scope channels one approval_submitted
// read yields: the flat add_scope_files and remove_scope_files, and the
// per-slice add_scope_files_to_slice and move_scope_files_to_slice maps.
type clearanceApprovalScope struct {
	add, remove         []string
	sliceAdd, sliceMove map[string][]string
}

// clearanceLoadApprovalScope is the strict twin of loadApprovalAddScopeFiles,
// loadApprovalRemoveScopeFiles, loadApprovalSliceAddScopeFiles and
// loadApprovalSliceMoveScopeFiles in ONE read (#6192): one
// ListForRunByCategory(approval_submitted), scanned newest-first. Each channel
// takes the first decision=approve entry carrying it non-empty whose stage
// clearanceApprovalEntryStageIsPlan confirms (the legacy per-channel rule).
// The stage is verified once per entry, and only when the entry carries a
// still-unresolved channel; the scan stops once all four resolve. A nil
// AuditRepo is errClearanceScopeUnresolved, a list error is returned wrapped,
// an undecodable payload met before every channel resolves is
// errClearanceApprovalUndecodable (so an older undecodable row past one
// channel's first match still fails the read) and an unverifiable stage is
// errClearanceStageUnverifiable; none of them is "no paths".
func (s *Server) clearanceLoadApprovalScope(ctx context.Context, runID uuid.UUID) (clearanceApprovalScope, error) {
	var out clearanceApprovalScope
	if s.cfg.AuditRepo == nil {
		return out, fmt.Errorf("%w: no audit repository", errClearanceScopeUnresolved)
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "approval_submitted")
	if err != nil {
		return out, fmt.Errorf("list approval_submitted for run %s: %w", runID, err)
	}
	var addDone, removeDone, sliceAddDone, sliceMoveDone bool
	for i := len(entries) - 1; i >= 0 && (!addDone || !removeDone || !sliceAddDone || !sliceMoveDone); i-- {
		var payload struct {
			Decision              string              `json:"decision"`
			AddScopeFiles         []string            `json:"add_scope_files"`
			RemoveScopeFiles      []string            `json:"remove_scope_files"`
			AddScopeFilesToSlice  map[string][]string `json:"add_scope_files_to_slice"`
			MoveScopeFilesToSlice map[string][]string `json:"move_scope_files_to_slice"`
		}
		if err := json.Unmarshal(entries[i].Payload, &payload); err != nil {
			return clearanceApprovalScope{}, fmt.Errorf("%w: entry %s: %v", errClearanceApprovalUndecodable, entries[i].ID, err)
		}
		if payload.Decision != "approve" {
			continue
		}
		takeAdd := !addDone && len(payload.AddScopeFiles) > 0
		takeRemove := !removeDone && len(payload.RemoveScopeFiles) > 0
		takeSliceAdd := !sliceAddDone && len(payload.AddScopeFilesToSlice) > 0
		takeSliceMove := !sliceMoveDone && len(payload.MoveScopeFilesToSlice) > 0
		if !takeAdd && !takeRemove && !takeSliceAdd && !takeSliceMove {
			continue
		}
		isPlan, err := s.clearanceApprovalEntryStageIsPlan(ctx, entries[i])
		if err != nil {
			return clearanceApprovalScope{}, err
		}
		if !isPlan {
			continue
		}
		if takeAdd {
			out.add, addDone = payload.AddScopeFiles, true
		}
		if takeRemove {
			out.remove, removeDone = payload.RemoveScopeFiles, true
		}
		if takeSliceAdd {
			out.sliceAdd, sliceAddDone = payload.AddScopeFilesToSlice, true
		}
		if takeSliceMove {
			out.sliceMove, sliceMoveDone = payload.MoveScopeFilesToSlice, true
		}
	}
	return out, nil
}
