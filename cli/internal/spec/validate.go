package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// validateAgentVersions is the CLI's semantic sweep beyond JSON Schema — the
// checks the schema cannot express, run so `fishhawk validate` catches them
// locally instead of deferring them to the backend at dispatch (the same
// first-line-of-defense role the schema validation plays). The name is
// historical: the sweep began (E32.13 / #1743) as the agent_version check
// alone and has since taken the workflow- and stage-level semantic rules the
// backend enforces.
//
// It covers:
//
//   - agent_version compatibility ranges (#1743) — a plain string to the
//     schema, so a malformed range like ">=abc" passes schema validation but
//     is a spec authoring error;
//   - reviewers.authority with no agent reviewers (E53.2 / #2225);
//   - a workflow's applies_to routing predicate (E53.3 / #2226), including
//     the plan-stage rule on its `paths` criterion (E53.15 / #2377);
//   - a workflow's schedule (E79.1 / #3725, schedule.go): the cross-field
//     rule requiring applies_to.trigger to list `scheduled`, the cron
//     grammar, the timezone, and never-fires;
//   - a workflow's escalations block (E53.4 / #2227), minus the one check
//     that needs the v2 autonomy resolver — see checkEscalations — including
//     the require.reviewers rungs (ADR-084 D2(c) / E55.9 / #3754);
//   - the review_conventions family (ADR-068 / E55.2 / #2243,
//     review_conventions.go): each declared entry's canonical repo-relative
//     path and well-formed applies_to (no change_kind), a stage's
//     reviewers.conventions (plan / implement only, declared names only, an
//     agent reviewer required), and every declared entry selected by some
//     stage — run at the backend's three positions (declarations before the
//     workflow loop, stage checks inside it, the reference check after it);
//   - the reviewer_personas family (ADR-084 / E55.8 / #3753,
//     reviewer_personas.go): each declared persona's canonical remit.path and
//     well-formed agent.agent_version, a stage's reviewers.personas (plan /
//     implement only, declared names only, an agent reviewer required), and
//     every declared persona attached by some stage or required by some
//     escalation's require.reviewers — each rung run immediately after its
//     review_conventions sibling, as the backend does;
//   - a stage's concurrency.groups (ADR-094 / #4240; A2 / #4241): the
//     reserved host verify and host capacity entries, a duplicate (scope,
//     group) pair, and a limit on any scope-host entry.
//   - a stage's acceptance `target` (ADR-086 decision 4 / #3796; ADR-160
//     D1): acceptance-only, exactly one of `provisioner` and `provision`, no
//     `_teardown` / `_ready` provisioner suffix, a `provision` block's argv,
//     budgets, keys, 4 KiB size cap and single egress target host, and one
//     target across every acceptance stage of a workflow.
//   - replay on acceptance stages only, with a representable count and a
//     positive total duration that fits time.Duration.
//
// It operates on the yaml.v3-decoded map[string]any / []any tree (never
// structs — this package carries no typed decode; the stage-reference
// resolution added in E52.13 / #2323 lives in graphshape.go and works the same
// raw tree), tolerating any shape mismatch by skipping: the schema layer
// already rejected genuinely malformed structure, so a non-map/non-string node
// here is simply not a value to check.
//
// Workflows are swept in sorted name order (via sortedKeys, v2reuse.go:141)
// so `fishhawk validate` reports the same entry sequence across runs over
// the same bytes, deterministic-report-order the package convention already
// establishes for walkV2RemovedForms' sorted-key sweep (validate.go:733).
func validateAgentVersions(raw any) error {
	var errs []ValidationErrorEntry
	root, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	// review_conventions DECLARATION checks run before the workflow loop and
	// the REFERENCE check after it, mirroring the backend's Validate, so the
	// list leads with the entry the backend returns first. A document with no
	// readable workflows map ranges over nothing rather than returning early,
	// so the reference rung still runs, as the backend's does.
	checkReviewConventionDeclarations(root, &errs)
	checkReviewerPersonaDeclarations(root, &errs)
	declaredConventions, _ := root["review_conventions"].(map[string]any)
	declaredPersonas, _ := root["reviewer_personas"].(map[string]any)
	workflows, _ := root["workflows"].(map[string]any)
	for _, wfName := range sortedKeys(workflows) {
		wfRaw := workflows[wfName]
		wf, ok := wfRaw.(map[string]any)
		if !ok {
			continue
		}
		// applies_to is a WORKFLOW member, not a stage member, so it is
		// checked before the stage-shaped guard below rather than inside
		// the stage loop — a stages-less workflow must still have its
		// routing predicate reported.
		checkAppliesTo(wf, wfName, &errs)
		// schedule (E79.1 / #3725, schedule.go) is a WORKFLOW member too, and
		// runs right after applies_to as the backend's validateSchedule does:
		// its first rule reads applies_to.trigger.
		checkSchedule(wf, wfName, &errs)
		// escalations is likewise a WORKFLOW member and must be reported for
		// a stages-less workflow too.
		checkEscalations(wf, wfName, declaredPersonas, &errs)
		stages, ok := wf["stages"].([]any)
		if !ok {
			continue
		}
		for i, stRaw := range stages {
			st, ok := stRaw.(map[string]any)
			if !ok {
				continue
			}
			base := fmt.Sprintf("/workflows/%s/stages/%d", wfName, i)
			checkExecutorAgentVersion(st, base, &errs)
			checkReviewerAgentVersions(st, base, &errs)
			checkReviewerAuthority(st, base, &errs)
			checkStageReviewConventions(st, wfName, i, declaredConventions, &errs)
			checkStageReviewerPersonas(st, wfName, i, declaredPersonas, &errs)
			checkStagePermissions(st, base, wfName, &errs)
			checkStageConcurrencyGroups(st, base, &errs)
			checkStageTarget(st, base, wfName, &errs)
			checkStageReplay(st, base, &errs)
		}
		checkAcceptanceTargetsAgree(stages, wfName, &errs)
	}
	checkReviewConventionsReferenced(root, &errs)
	checkReviewerPersonasReferenced(root, &errs)
	if len(errs) > 0 {
		return &ValidationError{Errors: errs}
	}
	return nil
}

// checkStageReplay mirrors the backend's pre-decode count check and
// per-stage semantic checks on the resolved, schema-validated document.
func checkStageReplay(stage map[string]any, base string, errs *[]ValidationErrorEntry) {
	replay, ok := stage["replay"].(map[string]any)
	if !ok {
		return
	}
	ptr := base + "/replay"
	if count, ok := replay["max_scenarios"]; ok {
		// Match the backend's JSON round trip, including 1.0 and exact uint64s.
		b, err := json.Marshal(count)
		if _, parseErr := strconv.Atoi(string(b)); err != nil || parseErr != nil {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/max_scenarios",
				Message: "replay.max_scenarios must be an integer from 0 through 9223372036854775807",
			})
			return
		}
	}
	if stage["type"] != "acceptance" {
		*errs = append(*errs, ValidationErrorEntry{Path: ptr, Message: replayStageMessage})
		return
	}
	if cap, ok := replay["time_cap"].(string); ok && !validReplayTimeCap(cap) {
		*errs = append(*errs, ValidationErrorEntry{Path: ptr + "/time_cap", Message: replayTimeMessage})
	}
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

// checkExecutorAgentVersion validates a stage's executor.agent_version range.
func checkExecutorAgentVersion(stage map[string]any, base string, errs *[]ValidationErrorEntry) {
	executor, ok := stage["executor"].(map[string]any)
	if !ok {
		return
	}
	appendRangeError(executor["agent_version"], base+"/executor/agent_version", errs)
}

// checkReviewerAgentVersions validates each reviewers.agents[].agent_version range.
func checkReviewerAgentVersions(stage map[string]any, base string, errs *[]ValidationErrorEntry) {
	reviewers, ok := stage["reviewers"].(map[string]any)
	if !ok {
		return
	}
	agents, ok := reviewers["agents"].([]any)
	if !ok {
		return
	}
	for j, agentRaw := range agents {
		agent, ok := agentRaw.(map[string]any)
		if !ok {
			continue
		}
		appendRangeError(agent["agent_version"], fmt.Sprintf("%s/reviewers/agents/%d/agent_version", base, j), errs)
	}
}

// checkReviewerAuthority mirrors the backend's step-5 semantic check
// (E53.2 / #2225, backend/internal/spec/validate.go): a declared
// reviewers.authority (EITHER "advisory" or "gating") is incoherent with
// zero agent reviewers — there is no agent verdict to gate on or to
// surface — so it is rejected naming the stage and the fix. Independent
// implementation over the raw yaml.v3 map (this package shares no code
// with the backend spec module); the paired spec_test.go assertions on
// both sides are what keep the two message strings from drifting. The
// schema enforces agents minItems:1, so `agents: []` is already a schema
// error; this layer owns the ABSENT-agents form. `authority` exists only
// in the v2 schema, so a v0/v1 document declaring it never reaches here.
func checkReviewerAuthority(stage map[string]any, base string, errs *[]ValidationErrorEntry) {
	reviewers, ok := stage["reviewers"].(map[string]any)
	if !ok {
		return
	}
	authority, ok := reviewers["authority"].(string)
	if !ok || authority == "" {
		return
	}
	if agents, ok := reviewers["agents"].([]any); ok && len(agents) > 0 {
		return
	}
	stageID, _ := stage["id"].(string)
	*errs = append(*errs, ValidationErrorEntry{
		Path: base + "/reviewers/authority",
		Message: fmt.Sprintf(
			"stage %q: reviewers.authority: %q declares agent-reviewer authority but the stage configures no agent reviewers; declare at least one entry under reviewers.agents, or remove reviewers.authority to fall back to the count-derived ADR-027 default",
			stageID, authority),
	})
}

// MsgFmtPermissionsEgressConflict is the rejection for declaring BOTH `egress`
// and `permissions.network` on one stage (E53.5 / #2228). Byte-identical to
// backend/internal/spec/permissions.go's constant of the same name — the two Go
// modules are deliberately separate (see this package's doc comment), so the
// duplication is by design and the paired assertions in both spec_test.go files
// (TestPermissionsMessageParity reads both source files) keep the strings in
// lockstep. The `write` glob rejection reuses the shared Predicate.Validate
// message from this package's byte-identical predicate.go, so it needs no
// constant; the executor-binding and shell-posture rejections stay backend-only
// (the schema enum catches shell, and the executor binding is a graph-shape
// rule the CLI leaves to the backend, as it does the deploy executor binding).
const MsgFmtPermissionsEgressConflict = "workflow %q stage %q: declares both `egress` and `permissions.network`; they are two spellings of one allowance, so declare exactly one — there is deliberately no precedence rule. permissions are validated, audited and surfaced but are NOT enforced until E51 (#2133); do not rely on this as containment"

// checkStagePermissions mirrors the two E53.5 permissions checks the JSON
// Schema cannot express (E53.5 / #2228, backend/internal/spec/permissions.go),
// so `fishhawk validate` and `fishhawk doctor` reject them locally instead of
// deferring to the backend at dispatch: the `egress` + `permissions.network`
// conflict, and `write` glob validity through the SHARED predicate (this
// package's byte-identical predicate.go). Shape mismatches are skipped, as
// everywhere in this file — the schema already rejected genuinely malformed
// structure. The unknown-shell posture is left to the schema's enum, and the
// executor binding to the backend.
func checkStagePermissions(stage map[string]any, base, wfName string, errs *[]ValidationErrorEntry) {
	perms, ok := stage["permissions"].(map[string]any)
	if !ok {
		return
	}
	stageID, _ := stage["id"].(string)
	if _, hasEgress := stage["egress"]; hasEgress {
		if _, hasNetwork := perms["network"]; hasNetwork {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    base + "/permissions/network",
				Message: fmt.Sprintf(MsgFmtPermissionsEgressConflict, wfName, stageID),
			})
			return
		}
	}
	if writes := rawStringList(perms["write"]); len(writes) > 0 {
		ptr := base + "/permissions"
		p := Predicate{Paths: writes}
		if err := p.Validate(ptr); err != nil {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/write",
				Message: strings.Replace(err.Error(), ptr+"/paths/", ptr+"/write/", 1),
			})
		}
	}
}

// The acceptance target rules (ADR-086 decision 4 / #3796). Byte-identical to
// backend/internal/spec/validate.go's constants of the same names: the two Go
// modules are deliberately separate (see this package's doc comment), so
// TestTargetMessageParity reads both source files and requires each
// declaration verbatim. They must therefore stay single-line `const … = "…"`
// declarations. Both modules validate the RESOLVED document, so a stage that
// inherits `target` through `extends` is checked too.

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

// msgFmtTargetProvisionUnknownKey rejects a key inside target.provision that
// the block does not declare. CLI-only, so not parity-held: the backend's
// typed StageProvision cannot carry an unknown key past ParseBytes'
// DisallowUnknownFields decode. Its arguments are the workflow, the stage id
// and the key; it is reported at `…/target/provision/<key>`.
const msgFmtTargetProvisionUnknownKey = "workflow %q stage %q: target.provision declares the unknown key %q: the block accepts only argv, teardown_argv, timeout_secs and ready_timeout_secs (ADR-160 D1)"

// targetProvisionKeys are the keys a target.provision block may declare.
var targetProvisionKeys = map[string]bool{"argv": true, "teardown_argv": true, "timeout_secs": true, "ready_timeout_secs": true}

// targetProvisionerNone mirrors the backend's spec.ProvisionerNone: the
// reserved provisioner name declaring an externally managed target.
const targetProvisionerNone = "none"

// targetReservedSuffixes mirrors the backend's list: a provisioner name ending
// in one of these has registry variables that alias another name's.
var targetReservedSuffixes = []string{"_teardown", "_ready"}

// provisionerHasReservedSuffix reports whether name ends in a reserved suffix.
// The schema's not-pattern refuses the same names; this is the semantic copy.
func provisionerHasReservedSuffix(name string) bool {
	for _, suffix := range targetReservedSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// checkStageTarget mirrors the backend's validateStageTarget: a `target`
// block is valid only on an acceptance stage (reported at base+"/target"),
// declares exactly one of `provisioner` and `provision` by key presence
// (reported at base+"/target", ADR-160 D1), and a non-empty provisioner must
// not end in a reserved suffix (reported at base+"/target/provisioner"). A
// `provision` block is then checked by checkStageProvision. A stage that opts
// into the per-stage environment (target.stage_environment true, ADR-115 /
// #4019) must also not name `none` (R1), resolve exactly one loopback egress
// target host under either spelling (R2) and not declare the host
// preview-target group (R3), each reported at
// base+"/target/stage_environment" and each applied to a `provision` stage
// unchanged. The backend returns its first refusal; this sweep reports each
// that applies, in the same order, so its list leads with the backend's
// entry. Other shape mismatches are skipped, as everywhere in this file — the
// schema already rejected genuinely malformed structure.
func checkStageTarget(stage map[string]any, base, wfName string, errs *[]ValidationErrorEntry) {
	target, ok := stage["target"].(map[string]any)
	if !ok {
		return
	}
	stageID, _ := stage["id"].(string)
	stageType, _ := stage["type"].(string)
	if stageType != "acceptance" {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    base + "/target",
			Message: fmt.Sprintf(MsgFmtTargetNotAcceptance, wfName, stageID, stageType),
		})
		return
	}
	_, named := target["provisioner"]
	provisionRaw, hasProvision := target["provision"]
	switch {
	case !named && !hasProvision:
		*errs = append(*errs, ValidationErrorEntry{
			Path:    base + "/target",
			Message: fmt.Sprintf(MsgFmtTargetNoSource, wfName, stageID),
		})
	case named && hasProvision:
		*errs = append(*errs, ValidationErrorEntry{
			Path:    base + "/target",
			Message: fmt.Sprintf(MsgFmtTargetBothSources, wfName, stageID),
		})
	}
	provisioner, _ := target["provisioner"].(string)
	if provisioner != "" && provisionerHasReservedSuffix(provisioner) {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    base + "/target/provisioner",
			Message: fmt.Sprintf(MsgFmtTargetProvisionerReservedSuffix, wfName, stageID, provisioner),
		})
	}
	if hasProvision {
		provision, _ := provisionRaw.(map[string]any)
		checkStageProvision(stage, provision, base, wfName, stageID, errs)
	}
	stageEnvironment, _ := target["stage_environment"].(bool)
	ptr := base + "/target/stage_environment"
	if stageEnvironment && provisioner == targetProvisionerNone {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentExternal, wfName, stageID),
		})
	}
	hosts := rawStageEgressTargetHosts(stage)
	if stageEnvironment && !stageEnvironmentEgressValid(hosts) {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentEgress, wfName, stageID, hosts),
		})
	}
	if stageEnvironment && rawDeclaresHostPreviewTarget(stage) {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetStageEnvironmentPreviewTarget, wfName, stageID),
		})
	}
}

// checkStageProvision mirrors the backend's validateStageProvision over the
// raw `provision` map (nil when the value is not a map), in the backend's
// order: argv, teardown_argv, timeout_secs, ready_timeout_secs (each at
// …/target/provision/<key>), then any undeclared key in sorted order (the
// backend's equivalent is its DisallowUnknownFields decode), the argv size cap
// and the egress target count (each at …/target/provision).
func checkStageProvision(stage, provision map[string]any, base, wfName, stageID string, errs *[]ValidationErrorEntry) {
	ptr := base + "/target/provision"
	for _, key := range []string{"argv", "teardown_argv"} {
		value, present := provision[key]
		if (present || key == "argv") && !rawProvisionArgvValid(value) {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/" + key,
				Message: fmt.Sprintf(MsgFmtTargetProvisionArgv, wfName, stageID, key),
			})
		}
	}
	for _, key := range []string{"timeout_secs", "ready_timeout_secs"} {
		if value, present := provision[key]; present {
			if _, ok := rawProvisionBudget(value); !ok {
				*errs = append(*errs, ValidationErrorEntry{
					Path:    ptr + "/" + key,
					Message: fmt.Sprintf(MsgFmtTargetProvisionBudget, wfName, stageID, key, targetProvisionBudgetMaxSecs),
				})
			}
		}
	}
	for _, key := range sortedKeys(provision) {
		if !targetProvisionKeys[key] {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/" + key,
				Message: fmt.Sprintf(msgFmtTargetProvisionUnknownKey, wfName, stageID, key),
			})
		}
	}
	if total := rawProvisionArgvBytes(provision); total > targetProvisionArgvMaxBytes {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetProvisionArgvTooLarge, wfName, stageID, total, targetProvisionArgvMaxBytes),
		})
	}
	if hosts := rawStageEgressTargetHosts(stage); !provisionEgressTargetCountValid(hosts) {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetProvisionEgress, wfName, stageID, hosts),
		})
	}
}

// rawProvisionArgvValid reports whether node is a non-empty list whose every
// element is a non-empty string.
func rawProvisionArgvValid(node any) bool {
	list, ok := node.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	for _, item := range list {
		if s, ok := item.(string); !ok || s == "" {
			return false
		}
	}
	return true
}

// rawProvisionBudget projects a raw target.provision budget onto int when it
// is a whole number in 1..targetProvisionBudgetMaxSecs, the backend's range:
// a yaml.v3 int, int64 or uint64, or an INTEGRAL float64 (a `300.0` scalar,
// which the backend's JSON re-marshal decodes into *int), through rawInt. The
// range and integrality are checked BEFORE any conversion, so no
// out-of-range or fractional value wraps or truncates into range.
func rawProvisionBudget(node any) (int, bool) {
	switch v := node.(type) {
	case uint64:
		if v < 1 || v > targetProvisionBudgetMaxSecs {
			return 0, false
		}
		return int(v), true
	case int64:
		if v < 1 || v > targetProvisionBudgetMaxSecs {
			return 0, false
		}
	case float64:
		if v != math.Trunc(v) || v < 1 || v > targetProvisionBudgetMaxSecs {
			return 0, false
		}
	}
	n, ok := rawInt(node)
	if !ok || n < 1 || n > targetProvisionBudgetMaxSecs {
		return 0, false
	}
	return n, true
}

// rawProvisionArgvBytes mirrors the backend's provisionArgvBytes over the raw
// map: the sum of the UTF-8 byte lengths of every string element of argv and
// teardown_argv.
func rawProvisionArgvBytes(provision map[string]any) int {
	total := 0
	for _, key := range []string{"argv", "teardown_argv"} {
		list, _ := provision[key].([]any)
		for _, item := range list {
			if s, ok := item.(string); ok {
				total += len(s)
			}
		}
	}
	return total
}

// provisionEgressTargetCountValid mirrors the backend's rule of the same name:
// a `provision` stage resolves exactly one egress target host (ADR-160 D1).
func provisionEgressTargetCountValid(hosts []string) bool {
	return len(hosts) == 1
}

// rawStageEgressTargetHosts returns a raw stage's egress target hosts under
// either spelling: `egress.target_hosts`, else
// `permissions.network.target_hosts`. The backend folds the second spelling
// into the first before validating; declaring both is reported separately
// (checkStagePermissions).
func rawStageEgressTargetHosts(stage map[string]any) []string {
	if egress, ok := stage["egress"].(map[string]any); ok {
		return rawStringList(egress["target_hosts"])
	}
	if perms, ok := stage["permissions"].(map[string]any); ok {
		if network, ok := perms["network"].(map[string]any); ok {
			return rawStringList(network["target_hosts"])
		}
	}
	return nil
}

// stageEnvironmentEgressValid mirrors the backend's rule of the same name
// (R2): exactly one `<host>:<port>` whose host is `localhost` (ASCII
// case-insensitive) or the literal `127.0.0.1`, with a canonical decimal
// port 1-65535. Every other 127/8 literal, `::1`, a bare host and any
// non-loopback host are refused.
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

// validStageEnvironmentPort mirrors the backend's: ASCII digits only, no sign,
// no leading zero, 1-65535.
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

// rawDeclaresHostPreviewTarget mirrors the backend's declaresHostPreviewTarget
// (R3) over the raw concurrency.groups list, under the same canonical
// trimmed, lowercased compare. A repository-scoped preview-target entry and
// the single-group shorthand stay legal.
func rawDeclaresHostPreviewTarget(stage map[string]any) bool {
	conc, ok := stage["concurrency"].(map[string]any)
	if !ok {
		return false
	}
	groups, _ := conc["groups"].([]any)
	for _, raw := range groups {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		scope, _ := entry["scope"].(string)
		name, _ := entry["group"].(string)
		if strings.ToLower(strings.TrimSpace(scope)) == "host" && strings.ToLower(strings.TrimSpace(name)) == "preview-target" {
			return true
		}
	}
	return false
}

// targetDeclLabel renders a raw stage's target declaration exactly as the
// backend's targetDeclLabel renders the typed one: a true stage_environment
// adds a suffix, false renders exactly as absent, and a `provision` block
// renders as `target.provision (sha256:<12 hex>)` over the same canonical
// string, so the message never echoes argv. The label only RENDERS:
// agreement is decided on targetDeclKey.
func targetDeclLabel(stage map[string]any) string {
	return renderTargetDecl(stage, provisionFingerprint)
}

// targetDeclKey mirrors the backend's: the label's shape with a `provision`
// block's FULL canonical string in place of its truncated fingerprint.
func targetDeclKey(stage map[string]any) string {
	return renderTargetDecl(stage, func(canonical string) string { return canonical })
}

// renderTargetDecl renders a raw stage's target with a `provision` block's
// canonical string passed through provision.
func renderTargetDecl(stage map[string]any, provision func(canonical string) string) string {
	target, ok := stage["target"].(map[string]any)
	if !ok {
		return "no target"
	}
	name, _ := target["provisioner"].(string)
	label := fmt.Sprintf("target.provisioner %q", name)
	if p, ok := target["provision"].(map[string]any); ok {
		label = "target.provision " + provision(rawProvisionCanonical(p))
	}
	if stageEnvironment, _ := target["stage_environment"].(bool); stageEnvironment {
		label += ", target.stage_environment true"
	}
	return label
}

// rawProvisionCanonical builds the backend's provisionCanonical string from
// the raw map: budgets as declared (absent renders 0; an integral float
// renders as its integer, as the backend's *int decode reads it).
func rawProvisionCanonical(p map[string]any) string {
	timeout, _ := rawProvisionBudget(p["timeout_secs"])
	ready, _ := rawProvisionBudget(p["ready_timeout_secs"])
	return fmt.Sprintf("argv=%q;teardown_argv=%q;timeout_secs=%d;ready_timeout_secs=%d",
		rawStringList(p["argv"]), rawStringList(p["teardown_argv"]), timeout, ready)
}

// provisionFingerprint mirrors the backend's: `(sha256:<first 12 hex>)` of a
// canonical string.
func provisionFingerprint(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return "(sha256:" + hex.EncodeToString(sum[:])[:12] + ")"
}

// checkAcceptanceTargetsAgree mirrors the backend's
// validateAcceptanceTargetsAgree: every acceptance stage of a workflow must
// declare the same target (an absent target included), because a run's
// acceptance provisioner is resolved from the first acceptance stage. It
// reports the first differing stage at its `target` key, or at the stage
// itself when it declares none.
func checkAcceptanceTargetsAgree(stages []any, wfName string, errs *[]ValidationErrorEntry) {
	var first map[string]any
	for i, stRaw := range stages {
		st, ok := stRaw.(map[string]any)
		if !ok {
			continue
		}
		if stType, _ := st["type"].(string); stType != "acceptance" {
			continue
		}
		if first == nil {
			first = st
			continue
		}
		if targetDeclKey(st) == targetDeclKey(first) {
			continue
		}
		got, want := targetDeclLabel(st), targetDeclLabel(first)
		ptr := fmt.Sprintf("/workflows/%s/stages/%d", wfName, i)
		if _, declared := st["target"].(map[string]any); declared {
			ptr += "/target"
		}
		stageID, _ := st["id"].(string)
		firstID, _ := first["id"].(string)
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr,
			Message: fmt.Sprintf(MsgFmtTargetAcceptanceStagesDiffer, wfName, stageID, got, firstID, want),
		})
		return
	}
}

// MsgAppliesToChangeKindUnsupported is the rejection for a `change_kind`
// criterion inside a workflow's `applies_to` (E53.3 / #2226). Byte-identical
// to backend/internal/spec/validate.go's constant of the same name: the two
// Go modules are deliberately separate (see this package's doc comment), so
// the duplication is by design and the paired message assertions in both
// spec_test.go files are what keep the strings in lockstep — the same
// arrangement the eight v2removed messages and the reviewers.authority
// message (E53.2 / #2225) already use.
const MsgAppliesToChangeKindUnsupported = "applies_to does not accept the change_kind criterion: nothing produces a change kind today, so the criterion can never be satisfied and this workflow would be selectable by no run; route on paths, labels or trigger instead (the shared predicate keeps change_kind for its other consumers)"

// MsgFmtAppliesToPathsNoPlanStage is the rejection for a `paths` criterion
// inside the `applies_to` of a workflow that declares no plan stage
// (E53.15 / #2377). Argument: the workflow name. Byte-identical to
// backend/internal/spec/validate.go's constant of the same name: the two Go
// modules are deliberately separate (see this package's doc comment), so the
// duplication is by design and TestAppliesToPathsNoPlanStageMessageParity —
// which reads both source files over the repo root — is what keeps the
// strings in lockstep, exactly as MsgAppliesToChangeKindUnsupported is. It
// must therefore stay a single-line `const … = "…"` declaration.
//
// The rule is UNCONDITIONAL: there is no carve-out admitting the declaration
// because some other control (a stage's post-hoc `constraints.allowed_paths`,
// say) holds a similar envelope. Such a declaration is still never evaluated
// at routing time, which is the failure the rule closes.
const MsgFmtAppliesToPathsNoPlanStage = "workflow %q declares applies_to.paths but no plan stage: `paths` is evaluated at the plan gate against the approved plan's scope.files, so a workflow that produces no plan produces no path set to check it against and this criterion could never be evaluated — it is refused rather than silently accepted as a control that does something. Give this workflow a plan stage; or route on applies_to labels / trigger, which are evaluated at run admission on every workflow whatever its shape; or declare the stage's constraints.allowed_paths, a post-hoc envelope checked against the produced diff after the agent has run rather than at routing."

// appliesToPathsNoPlanStageMessage renders MsgFmtAppliesToPathsNoPlanStage,
// mirroring the backend's shared shape helper so the check and its tests
// assert one rendering rather than two hand-built strings.
func appliesToPathsNoPlanStageMessage(workflow string) string {
	return fmt.Sprintf(MsgFmtAppliesToPathsNoPlanStage, workflow)
}

// hasPlanStageFromRaw reports whether the RESOLVED workflow declares a plan
// stage, and whether its `stages` node was READABLE at all (the sweep runs
// after reuse resolution, so a stage inherited through `extends` is present).
// The two returns are separate because the caller must distinguish "no plan
// stage" from "no stages node to look at" — see checkAppliesTo's rung 3.
// Non-map entries are skipped, in the same shape-tolerant style as
// approvalGatesFromRaw.
func hasPlanStageFromRaw(wf map[string]any) (found, readable bool) {
	stages, ok := wf["stages"].([]any)
	if !ok {
		return false, false
	}
	for _, stRaw := range stages {
		st, ok := stRaw.(map[string]any)
		if !ok {
			continue
		}
		if stType, _ := st["type"].(string); stType == "plan" {
			return true, true
		}
	}
	return false, true
}

// checkAppliesTo mirrors the backend's semantic check on a workflow's
// `applies_to` routing predicate (E53.3 / #2226; E53.15 / #2377,
// backend/internal/spec/validate.go), so `fishhawk validate` does not accept
// a spec the backend refuses at dispatch. Three rungs, in a FIXED order that
// matches the backend's:
//
//  1. a `change_kind` criterion is rejected outright, naming the missing
//     producer — it is wrong regardless of what else the predicate declares,
//     and its message names a fix the generic predicate error cannot;
//  2. the SHARED Predicate.Validate runs at /workflows/<name>/applies_to, so
//     the empty-predicate, malformed-glob, empty-label and unknown-trigger
//     rules are the predicate's own rather than a re-implementation. This
//     package carries a byte-identical copy of predicate.go, so rung 2's
//     messages match the backend's by construction; only the two message
//     constants are hand-duplicated;
//  3. a `paths` criterion on a workflow declaring no plan stage is refused
//     (the structural-impossibility rung, last for the reason the backend's
//     doc comment gives). UNCONDITIONALLY: no other control admits it.
//
// ONE DELIBERATE DIVERGENCE from the typed backend, in rung 3: when `stages`
// is not a list this sweep SKIPS the rung rather than reporting no-plan-stage.
// This file's posture is that a node which is not the shape the schema
// requires was already rejected upstream, and stacking a semantic
// no-plan-stage error on a structural one would be a second, misleading
// diagnosis. The backend has no equivalent leg: a typed *Spec with zero
// stages genuinely HAS no plan stage, and the schema's minItems keeps that
// unreachable from a parsed document.
//
// A workflow declaring no `applies_to` is untouched — that is the
// accepts-any-change reading every pre-#2226 document gets. The projection
// below is shape-tolerant like every other check in this file: this sweep
// runs AFTER schema validation, so a criterion that is not the list of
// strings the schema requires was already rejected upstream.
func checkAppliesTo(wf map[string]any, wfName string, errs *[]ValidationErrorEntry) {
	appliesTo, ok := wf["applies_to"].(map[string]any)
	if !ok {
		return
	}
	ptr := fmt.Sprintf("/workflows/%s/applies_to", wfName)
	p := predicateFromRaw(appliesTo)
	if len(p.ChangeKinds) > 0 {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr + "/change_kind",
			Message: MsgAppliesToChangeKindUnsupported,
		})
		return
	}
	if err := p.Validate(ptr); err != nil {
		*errs = append(*errs, ValidationErrorEntry{Path: ptr, Message: err.Error()})
		return
	}
	if len(p.Paths) == 0 {
		return
	}
	if found, readable := hasPlanStageFromRaw(wf); readable && !found {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr + "/paths",
			Message: appliesToPathsNoPlanStageMessage(wfName),
		})
	}
}

// MsgEscalationChangeKindUnsupported is the rejection for a `change_kind`
// criterion inside an escalation's `match` (E53.4 / #2227). Byte-identical to
// backend/internal/spec/escalation.go's constant of the same name, as are the
// two format constants below: the two Go modules are deliberately separate
// (see this package's doc comment), so the duplication is by design and the
// paired message assertions in both spec_test.go files — plus
// TestEscalationMessageParity, which reads both source files — are what keep
// the strings in lockstep, exactly as MsgAppliesToChangeKindUnsupported is.
const MsgEscalationChangeKindUnsupported = "escalations does not accept the change_kind criterion in `match`: nothing produces a change kind today, so the criterion can never be satisfied and this escalation could never fire; match on paths, labels or trigger instead (the shared predicate keeps change_kind for its other consumers)"

// MsgFmtEscalationNoRaise is the ONE message shape every only-ever-raise
// rejection uses. Arguments, in order: workflow name, escalation index,
// dimension, the escalated value as written, the baseline it fails to raise,
// and the fix.
const MsgFmtEscalationNoRaise = "workflow %q escalation %d: require.%s: %s does not raise %s; an escalation may only ever RAISE a requirement, so one that changes nothing is refused rather than silently accepted as a control that does something. %s"

// MsgFmtEscalationApprovalsNoApprovalGate is the rejection for a
// `require.approvals` block on a workflow declaring no approval gate at all.
// Arguments: workflow name, escalation index.
const MsgFmtEscalationApprovalsNoApprovalGate = "workflow %q escalation %d: require.approvals raises the approval gate, but workflow %q declares no approval gate for it to raise; declare an approval gate on a stage of this workflow, or drop require.approvals (an escalation may still raise max_autonomy on a gate-less workflow)"

// MsgFmtEscalationPathsNoPlanStage is the rejection for a `paths` criterion
// inside an escalation's `match` on a workflow declaring no plan stage
// (E53.16 / #2382). Arguments: workflow name, escalation index. Byte-identical
// to backend/internal/spec/escalation.go's constant of the same name (the
// escalation constants live in escalation.go there, not validate.go): the two
// Go modules are deliberately separate (see this package's doc comment), so
// the duplication is by design and TestEscalationPathsNoPlanStageMessageParity
// — which reads both source files over the repo root — is what keeps the
// strings in lockstep. It must therefore stay a single-line `const … = "…"`
// declaration.
//
// The rule is UNCONDITIONAL: there is no carve-out admitting the declaration
// because some other control (a stage's post-hoc `constraints.allowed_paths`,
// say) holds a similar envelope. Such an escalation is still never evaluated
// at gate time, which is the failure the rule closes.
const MsgFmtEscalationPathsNoPlanStage = "workflow %q escalation %d declares match.paths but the workflow declares no plan stage: an escalation's paths are evaluated at the approval gate against the approved plan's scope.files, so a workflow that produces no plan produces no path set to match against and this escalation could never fire — it is refused rather than silently accepted as a control that does something. Give this workflow a plan stage; or match on labels / trigger, which are evaluated from the run's admission context on every workflow whatever its shape (the require dimensions that do not depend on paths — approvals, min_permission and max_autonomy under a non-paths match — still hold)."

// escalationNoRaiseMessage renders MsgFmtEscalationNoRaise — the shared shape
// helper, mirroring the backend's, so the dimensions it renders (count,
// min_permission, member_of, reviewers) cannot drift into differently
// actionable messages on either side.
func escalationNoRaiseMessage(workflow string, idx int, dimension, escalated, baseline, fix string) string {
	return fmt.Sprintf(MsgFmtEscalationNoRaise, workflow, idx, dimension, escalated, baseline, fix)
}

// escalationPathsNoPlanStageMessage renders MsgFmtEscalationPathsNoPlanStage,
// mirroring the backend's shared shape helper so the check and its tests
// assert one rendering rather than two hand-built strings.
func escalationPathsNoPlanStageMessage(workflow string, idx int) string {
	return fmt.Sprintf(MsgFmtEscalationPathsNoPlanStage, workflow, idx)
}

// checkEscalations mirrors the backend's only-ever-raise family on a
// workflow's `escalations` block (E53.4 / #2227; E53.16 / #2382,
// backend/internal/spec/escalation.go), so `fishhawk validate` and `fishhawk
// doctor` reject a no-op or lowering escalation — or a `match.paths` that a
// plan-less workflow can never fire — locally instead of deferring it to the
// backend at dispatch. The rungs and their ORDER match the backend's exactly:
// the `change_kind` refusal, the shared Predicate.Validate, the
// approvals-with-no-approval-gate rejection, the count, min_permission and
// member_of checks, then the three require.reviewers rungs (E55.9 / #3754:
// an undeclared persona, no agent-reviewing plan / implement stage to join, a
// no-op attachment — checkEscalatedReviewers), then LAST the
// `match.paths`-on-a-plan-less-workflow refusal (the structural-impossibility
// rung, last for the reason the backend's doc comment gives). The plan-stage
// predicate is the reused hasPlanStageFromRaw. declared is the root
// reviewer_personas map (nil when absent, so every required name is
// undeclared).
//
// THE ONE CHECK THAT STAYS BACKEND-ONLY is `max_autonomy`'s no-op check: it
// needs the v2 tier expansion and a resolved-matrix comparison, and this
// package deliberately carries no v2autonomy.go — mirroring the resolver here
// would be precisely the duplicate-implementation drift E53 exists to prevent.
// The schema mirror still gives the CLI every STRUCTURAL rule for free
// (including `require: {}` and `require: {approvals: {}}`), so what the CLI
// misses is exactly one semantic no-op refusal, which the backend raises at
// dispatch.
//
// Unlike the backend this sweep COLLECTS every entry's first error rather than
// returning on the first, matching the file's existing accumulate-then-report
// posture. To keep the backend's ONE-ENTRY-PER-ESCALATION contract, the
// error count is captured before the require-side rungs: the reviewers rungs
// run only when no approvals rung reported, and the paths rung only when no
// earlier rung reported, for THIS escalation. It also runs regardless
// of whether the `require` node was a readable map — `require` is
// schema-required, so an unreadable one means a document already rejected
// structurally, but the rung must not be silently dead on that leg.
//
// ONE DELIBERATE DIVERGENCE from the typed backend, applied to BOTH
// stages-reading rungs: when `stages` is not a list (hasPlanStageFromRaw's
// second return is false) this sweep SKIPS the paths rung AND the reviewers
// no-agent-review rung rather than stacking a semantic "no such stage"
// diagnosis on the structural one already reported upstream. The typed
// backend has no equivalent leg — a typed *Spec with zero stages genuinely HAS
// no plan stage, and the schema's minItems keeps that unreachable from a
// parsed document.
//
// It runs AFTER schema validation, so a node that is not the shape the schema
// requires was already rejected upstream and is skipped here.
func checkEscalations(wf map[string]any, wfName string, declared map[string]any, errs *[]ValidationErrorEntry) {
	list, ok := wf["escalations"].([]any)
	if !ok {
		return
	}
	gates := approvalGatesFromRaw(wf)
	planStageFound, stagesReadable := hasPlanStageFromRaw(wf)
	for i, raw := range list {
		esc, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ptr := fmt.Sprintf("/workflows/%s/escalations/%d", wfName, i)
		matchRaw, ok := esc["match"].(map[string]any)
		if !ok {
			continue
		}
		p := predicateFromRaw(matchRaw)
		if len(p.ChangeKinds) > 0 {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/match/change_kind",
				Message: MsgEscalationChangeKindUnsupported,
			})
			continue
		}
		if err := p.Validate(ptr + "/match"); err != nil {
			*errs = append(*errs, ValidationErrorEntry{Path: ptr + "/match", Message: err.Error()})
			continue
		}
		// Capture the count before the require-side rungs so the paths rung
		// can preserve one-entry-per-escalation: it reports only when no
		// earlier rung reported for THIS escalation.
		before := len(*errs)
		if require, ok := esc["require"].(map[string]any); ok {
			checkEscalatedApprovals(require, wfName, i, ptr, gates, errs)
			if len(*errs) == before {
				checkEscalatedReviewers(require, wf, wfName, i, declared, errs)
			}
		}
		if len(*errs) == before && stagesReadable && !planStageFound && len(p.Paths) > 0 {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/match/paths",
				Message: escalationPathsNoPlanStageMessage(wfName, i),
			})
		}
	}
}

// checkEscalatedApprovals mirrors the backend's approvals rungs for one
// escalation, appending the FIRST rejection it finds so the reported
// dimension order matches the backend's.
func checkEscalatedApprovals(require map[string]any, wfName string, idx int, ptr string, gates []map[string]any, errs *[]ValidationErrorEntry) {
	approvals, ok := require["approvals"].(map[string]any)
	if !ok {
		return
	}
	if len(gates) == 0 {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    ptr + "/require/approvals",
			Message: fmt.Sprintf(MsgFmtEscalationApprovalsNoApprovalGate, wfName, idx, wfName),
		})
		return
	}
	if count, ok := rawInt(approvals["count"]); ok {
		baseline := baselineApprovalCountFromRaw(gates)
		if count <= baseline {
			*errs = append(*errs, ValidationErrorEntry{
				Path: ptr + "/require/approvals/count",
				Message: escalationNoRaiseMessage(wfName, idx, "approvals.count",
					fmt.Sprintf("count %d", count),
					fmt.Sprintf("the workflow's baseline of %d (the highest count any approval gate declares)", baseline),
					fmt.Sprintf("Declare a count above %d, or drop require.approvals.count.", baseline)),
			})
			return
		}
	}
	if perm, _ := approvals["min_permission"].(string); perm != "" {
		baseline := baselineMinPermissionFromRaw(gates)
		if permissionRank(perm) <= permissionRank(baseline) {
			*errs = append(*errs, ValidationErrorEntry{
				Path: ptr + "/require/approvals/min_permission",
				Message: escalationNoRaiseMessage(wfName, idx, "approvals.min_permission",
					fmt.Sprintf("min_permission %q", perm),
					fmt.Sprintf("the workflow's baseline of %q (the strictest tier any approval gate declares)", baseline),
					fmt.Sprintf("Declare a tier stricter than %q, or drop require.approvals.min_permission.", baseline)),
			})
			return
		}
	}
	if group, _ := approvals["member_of"].(string); group != "" && everyGateRequiresGroupRaw(gates, group) {
		*errs = append(*errs, ValidationErrorEntry{
			Path: ptr + "/require/approvals/member_of",
			Message: escalationNoRaiseMessage(wfName, idx, "approvals.member_of",
				fmt.Sprintf("member_of %q", group),
				fmt.Sprintf("the workflow's baseline: every approval gate already requires %q, and membership composes as a de-duplicated conjunction, so the composed set is identical to the baseline", group),
				"Name a group some approval gate does NOT already require, or drop require.approvals.member_of."),
		})
	}
}

// checkEscalatedReviewers mirrors the backend's require.reviewers rungs
// (validateEscalatedReviewers, E55.9 / #3754) for one escalation, appending
// the FIRST rejection it finds: an undeclared name (at .../require/reviewers/<j>),
// then no agent-reviewing plan / implement stage (at .../require/reviewers),
// then a persona every such stage already attaches statically (the no-op,
// rendered through the shared MsgFmtEscalationNoRaise shape). The stages are
// the RESOLVED ones (the sweep runs after reuse resolution); the agent count is
// len(reviewers.agents) and the static attachment set rawStringList of
// reviewers.personas — the backend's AgentCount / Reviewers.Personas reading.
//
// The no-agent-review rung is gated on the SAME stagesReadable reading the
// paths rung uses (hasPlanStageFromRaw's second return): an unreadable
// `stages` node was already rejected structurally, so the rung is skipped
// rather than reporting a second, misleading "no agent-reviewing stage"
// diagnosis — and the no-op rung after it, which reads the same node, is
// skipped with it (#3755, carried from the #3754 review).
func checkEscalatedReviewers(require, wf map[string]any, wfName string, idx int, declared map[string]any, errs *[]ValidationErrorEntry) {
	names := rawStringList(require["reviewers"])
	if len(names) == 0 {
		return
	}
	for j, name := range names {
		if _, ok := declared[name]; !ok {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    fmt.Sprintf(PathFmtEscalationReviewerItem, wfName, idx, j),
				Message: fmt.Sprintf(MsgFmtEscalationReviewerPersonaUnknown, wfName, idx, name, name),
			})
			return
		}
	}
	if _, stagesReadable := hasPlanStageFromRaw(wf); !stagesReadable {
		return
	}
	reviewing := agentReviewingStagesFromRaw(wf)
	if len(reviewing) == 0 {
		*errs = append(*errs, ValidationErrorEntry{
			Path:    fmt.Sprintf(PathFmtEscalationReviewers, wfName, idx),
			Message: fmt.Sprintf(MsgFmtEscalationReviewersNoAgentReview, wfName, idx, wfName),
		})
		return
	}
	for j, name := range names {
		if everyStageAttachesPersonaRaw(reviewing, name) {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    fmt.Sprintf(PathFmtEscalationReviewerItem, wfName, idx, j),
				Message: escalationReviewerNoRaiseMessage(wfName, idx, name),
			})
			return
		}
	}
}

// escalationReviewerNoRaiseMessage renders the require.reviewers no-op
// rejection, mirroring the backend helper of the same name so both validators
// render byte-identical text (the corpus row persona-escalation-noop pins it).
func escalationReviewerNoRaiseMessage(workflow string, idx int, persona string) string {
	return escalationNoRaiseMessage(workflow, idx, "reviewers",
		fmt.Sprintf("persona %q", persona),
		fmt.Sprintf(MsgFmtEscalationReviewerNoRaiseBaseline, persona),
		fmt.Sprintf(MsgFmtEscalationReviewerNoRaiseFix, persona, persona))
}

// agentReviewingStagesFromRaw returns the reviewers node of every stage of
// the resolved workflow that runs the agent-review loop a persona joins: a
// plan or implement stage with a non-empty reviewers.agents list.
func agentReviewingStagesFromRaw(wf map[string]any) []map[string]any {
	stages, _ := wf["stages"].([]any)
	var out []map[string]any
	for _, stRaw := range stages {
		st, ok := stRaw.(map[string]any)
		if !ok {
			continue
		}
		stType, _ := st["type"].(string)
		if !reviewConventionStageType(stType) {
			continue
		}
		reviewers, ok := st["reviewers"].(map[string]any)
		if !ok {
			continue
		}
		if agents, ok := reviewers["agents"].([]any); ok && len(agents) > 0 {
			out = append(out, reviewers)
		}
	}
	return out
}

// everyStageAttachesPersonaRaw reports whether EVERY reviewers node already
// attaches persona through reviewers.personas — the backend's
// everyStageAttachesPersona over the raw tree.
func everyStageAttachesPersonaRaw(reviewing []map[string]any, persona string) bool {
	for _, reviewers := range reviewing {
		found := false
		for _, name := range rawStringList(reviewers["personas"]) {
			if name == persona {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(reviewing) > 0
}

// approvalGatesFromRaw collects every approval gate's `approvals` node in the
// RESOLVED workflow (the sweep runs after reuse resolution, so a gate
// inherited through `extends` is present). Shape mismatches are skipped, as
// everywhere in this file.
func approvalGatesFromRaw(wf map[string]any) []map[string]any {
	var out []map[string]any
	stages, ok := wf["stages"].([]any)
	if !ok {
		return nil
	}
	for _, stRaw := range stages {
		st, ok := stRaw.(map[string]any)
		if !ok {
			continue
		}
		gates, ok := st["gates"].([]any)
		if !ok {
			continue
		}
		for _, gRaw := range gates {
			g, ok := gRaw.(map[string]any)
			if !ok {
				continue
			}
			if gType, _ := g["type"].(string); gType != "approval" {
				continue
			}
			if approvals, ok := g["approvals"].(map[string]any); ok {
				out = append(out, approvals)
			}
		}
	}
	return out
}

// baselineApprovalCountFromRaw is the workflow's LEAST-RESTRICTIVE approval
// count — the MAX of each approval gate's EFFECTIVE count — mirroring the
// backend's baseline. A gate that declares no explicit `count` still requires
// ONE approval (the runtime default), so its effective count is 1, not 0:
// treating an omitted count as 0 would let an escalation declaring `count: 1`
// pass this raise-check while raising nothing at runtime (#2227 fixup).
func baselineApprovalCountFromRaw(gates []map[string]any) int {
	baseline := 0
	for _, a := range gates {
		c := 1
		if v, ok := rawInt(a["count"]); ok {
			c = v
		}
		if c > baseline {
			baseline = c
		}
	}
	return baseline
}

// baselineMinPermissionFromRaw is the STRICTEST min_permission declared over
// the workflow's approval gates, or "" when none declares one.
func baselineMinPermissionFromRaw(gates []map[string]any) string {
	baseline := ""
	for _, a := range gates {
		if p, _ := a["min_permission"].(string); permissionRank(p) > permissionRank(baseline) {
			baseline = p
		}
	}
	return baseline
}

// everyGateRequiresGroupRaw reports whether EVERY approval gate already names
// group — the condition under which an escalated member_of de-duplicates away
// and raises nothing.
func everyGateRequiresGroupRaw(gates []map[string]any, group string) bool {
	for _, a := range gates {
		if g, _ := a["member_of"].(string); g != group {
			return false
		}
	}
	return len(gates) > 0
}

// permissionOrder is the forge-neutral permission ladder, weakest first,
// mirroring the backend's. Index = strictness ordinal.
var permissionOrder = []string{"read", "triage", "write", "maintain", "admin"}

// permissionRank returns the strictness ordinal of a permission tier, or -1
// for an unrecognized / absent one (so any declared tier raises an absent
// baseline).
func permissionRank(p string) int {
	for i, name := range permissionOrder {
		if name == p {
			return i
		}
	}
	return -1
}

// rawInt projects a yaml.v3-decoded numeric node onto int. yaml.v3 decodes a
// plain integer as `int`, but a document round-tripped through JSON (as the
// backend's parse path does) carries float64, so both are accepted; anything
// else is not a count and reports absent rather than being coerced.
func rawInt(node any) (int, bool) {
	switch v := node.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	}
	return 0, false
}

// predicateFromRaw projects a yaml.v3-decoded predicate node onto the typed
// Predicate so the shared validator can run over it. A criterion whose value
// is not a list, or a list entry that is not a string, is skipped rather than
// coerced — the schema already rejected those shapes, and a coercion here
// would invent a criterion the author never wrote.
func predicateFromRaw(m map[string]any) Predicate {
	var p Predicate
	p.Paths = rawStringList(m["paths"])
	p.Labels = rawStringList(m["labels"])
	p.ChangeKinds = rawStringList(m["change_kind"])
	for _, s := range rawStringList(m["trigger"]) {
		p.Triggers = append(p.Triggers, TriggerForm(s))
	}
	return p
}

// rawStringList projects a decoded YAML node onto []string, returning nil for
// anything that is not a non-empty list of strings — including a list that is
// only PARTLY strings, which is projected as undeclared rather than half
// converted, so a criterion can never be evaluated against a subset of what
// the author wrote.
//
// Only the absent-key case is reachable through ValidateBytes: the schema
// runs first and enforces `minItems: 1` plus `items.type: string` on every
// predicate criterion, so a non-list value and a non-string entry are both
// rejected before this sweep. The guards stay as the file's shape-tolerant
// convention and to keep the projection total.
func rawStringList(node any) []string {
	list, ok := node.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// appendRangeError validates a single agent_version node when it is a
// non-empty string, appending a ValidationErrorEntry on a malformed range.
// A non-string or empty value is skipped — absence is not an error, and a
// non-string shape was already rejected by the schema layer.
func appendRangeError(node any, path string, errs *[]ValidationErrorEntry) {
	s, ok := node.(string)
	if !ok || s == "" {
		return
	}
	if err := ValidAgentVersionRange(s); err != nil {
		*errs = append(*errs, ValidationErrorEntry{Path: path, Message: err.Error()})
	}
}

// Messages for the eight back-compat surfaces workflow-v2 REMOVES (E52.3 /
// #2215, E52.2 / #2214, E52.10 / #2222), RESHAPES (E52.6 / #2218) or RENAMES
// (E52.5 / #2217).
// Byte-identical to backend/internal/spec/v2removed.go's set: `fishhawk
// validate` is where a spec author most often meets these errors, so the CLI
// must not degrade to the generic schema message, and the two surfaces must
// not drift. The Go modules are deliberately separate (see this package's doc
// comment), so the duplication is by design; the message-content assertions on
// both sides are what keep the strings in lockstep.
const (
	msgV2RemovedReviewerReject          = `page event "reviewer_reject" was removed in workflow-v2: use "advisory_reviewer_reject" (an agent reject under advisory review authority) or "gating_reviewer_reject" (under gating authority)`
	msgV2RemovedReviewersAgent          = `reviewers.agent was removed in workflow-v2: declare agent reviewers with reviewers.agents[] (one {provider, model?} entry per reviewer); the effective agent count is len(agents)`
	msgV2RenamedDrive                   = `the workflow flag "drive" is spelled "auto_advance" in workflow-v2: rename the key; the semantics are unchanged (fishhawkd auto-advances mechanical transitions, judgment points still park), and v0/v1 keep the "drive" spelling`
	msgV2ReshapedConstraints            = `constraints is an OBJECT in workflow-v2, not a list: write the kinds as one object, e.g. constraints: {max_files_changed: 45, forbidden_paths: ["infra/**"]}; keys are unique, so the one-kind-per-entry list form is gone`
	msgV2RenamedBudgetMaxRuntimeMinutes = `budget.max_runtime_minutes was renamed to budget.max_runtime in workflow-v2: write the same value as a Go duration string parsed by time.ParseDuration — max_runtime_minutes: 15 becomes max_runtime: 15m; v0/v1 keep the max_runtime_minutes spelling`
	msgV2RemovedApprovers               = `the gate "approvers" role allow-list was removed in workflow-v2: declare the forge-neutral "approvals" block instead (a role allow-list becomes approvals: {count, members | member_of | min_permission}); the mapping is NOT mechanical, so review the translation rather than applying it blind`
	msgV2RemovedRolesMap                = `the top-level "roles" map was removed in workflow-v2: forge-neutral membership moves onto a gate's "approvals" block (approvals.member_of / approvals.members); there is no top-level role map at major 2`
	msgV2RemovedOperatorAgent           = `the "operator_agent" block was removed in workflow-v2: declare the action matrix (actions: {approve: {mode: auto, when: clean_dual_approval}, …}) or the tier shorthand (autonomy: low | medium | high) instead; may_approve -> actions.approve, may_route_fixup -> actions.fixup, route_fixup_min_severity -> actions.fixup.min_severity, may_waive -> actions.waive, may_retry -> actions.retry, may_merge -> actions.merge, must_page_human -> actions.page_human_on, model_policy -> actions.model_policy, and knob-absence -> mode: gated`
)

// legacyPageEventReviewerReject is the bare page-event token workflow-v2
// removed. v0/v1 still accept it; this package only names it to detect it.
const legacyPageEventReviewerReject = "reviewer_reject"

// validateV2RemovedForms sweeps a yaml.v3-decoded generic document for the
// eight forms workflow-v2 removed, reshaped or renamed and returns the first
// match as a *ValidationError naming the replacement surface, or nil. It
// mirrors the backend's checkV2RemovedForms exactly, including the ordering
// contract: it runs ONLY for a routed major >= 2 and BEFORE schema validation,
// so the actionable message wins over the generic
// `additional properties 'agent' not allowed` / enum / type message.
//
// Matching contract — read this before changing the walk. The sweep
// matches by KEY NAME at any depth: any `must_page_human` array carrying
// "reviewer_reject", any `reviewers` map carrying an `agent` key, any
// `drive` key, any `constraints` value that is a LIST, any `budget`
// map carrying a `max_runtime_minutes` key, any `approvers` map (the
// removed gate role allow-list, E52.2 / #2214), any `roles` map (the
// removed top-level role map), and any `operator_agent` key whatever its
// value shape (the removed delegation block, E52.10 / #2222). It is
// deliberately NOT position-aware and deliberately OVER-TRIGGERS in
// exchange for never missing a legacy form, so in an already-invalid
// document the legacy-form message may PRECEDE the genuine structural
// error. A position-aware sweep would re-encode the schema's structural
// knowledge in Go, which E52 is actively restructuring. Nodes that are
// neither maps nor arrays are skipped, as is a non-array
// `must_page_human`, a non-map `reviewers`, `budget`, `approvers` or
// `roles`, or a `constraints` that is neither a list nor an object —
// those are not legacy forms, and schema validation (which runs next)
// reports them.
func validateV2RemovedForms(raw any) error {
	if e := walkV2RemovedForms(raw, ""); e != nil {
		return &ValidationError{Errors: []ValidationErrorEntry{*e}}
	}
	return nil
}

// walkV2RemovedForms is validateV2RemovedForms' recursion, carrying the
// JSON pointer of the node under inspection. Map keys are visited in
// sorted order so the reported first match is deterministic across runs.
func walkV2RemovedForms(node any, ptr string) *ValidationErrorEntry {
	switch v := node.(type) {
	case map[string]any:
		if e := checkV2RemovedAtNode(v, ptr); e != nil {
			return e
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if e := walkV2RemovedForms(v[k], ptr+"/"+k); e != nil {
				return e
			}
		}
	case []any:
		for i, item := range v {
			if e := walkV2RemovedForms(item, fmt.Sprintf("%s/%d", ptr, i)); e != nil {
				return e
			}
		}
	}
	return nil
}

// checkV2RemovedAtNode reports a legacy form declared directly on this map
// node. The eight forms are checked in a FIXED order — page event,
// reviewers.agent, the two E52.6 reshapes (drive, list-form constraints),
// the E52.5 budget.max_runtime_minutes rename, then the two E52.2 removals
// (gate `approvers`, top-level `roles`), then the E52.10 `operator_agent`
// removal — so a document carrying several always reports the same one.
// Each new branch is appended LAST so the preceding report order stays
// byte-preserved.
func checkV2RemovedAtNode(m map[string]any, ptr string) *ValidationErrorEntry {
	if events, ok := m["must_page_human"].([]any); ok {
		for i, ev := range events {
			if s, ok := ev.(string); ok && s == legacyPageEventReviewerReject {
				return &ValidationErrorEntry{
					Path:    fmt.Sprintf("%s/must_page_human/%d", ptr, i),
					Message: msgV2RemovedReviewerReject,
				}
			}
		}
	}
	if reviewers, ok := m["reviewers"].(map[string]any); ok {
		if _, ok := reviewers["agent"]; ok {
			return &ValidationErrorEntry{
				Path:    ptr + "/reviewers/agent",
				Message: msgV2RemovedReviewersAgent,
			}
		}
	}
	if _, ok := m["drive"]; ok {
		return &ValidationErrorEntry{
			Path:    ptr + "/drive",
			Message: msgV2RenamedDrive,
		}
	}
	if _, ok := m["constraints"].([]any); ok {
		return &ValidationErrorEntry{
			Path:    ptr + "/constraints",
			Message: msgV2ReshapedConstraints,
		}
	}
	if budget, ok := m["budget"].(map[string]any); ok {
		if _, ok := budget["max_runtime_minutes"]; ok {
			return &ValidationErrorEntry{
				Path:    ptr + "/budget/max_runtime_minutes",
				Message: msgV2RenamedBudgetMaxRuntimeMinutes,
			}
		}
	}
	// E52.2 / #2214: the gate `approvers` role allow-list and the top-level
	// `roles` map were removed — `approvals` is the sole approval predicate at
	// major 2. Appended LAST (approvers before roles) so the five-form order
	// above is byte-preserved. A non-map `approvers`/`roles` is not a legacy
	// form and is left to schema validation.
	if _, ok := m["approvers"].(map[string]any); ok {
		return &ValidationErrorEntry{
			Path:    ptr + "/approvers",
			Message: msgV2RemovedApprovers,
		}
	}
	if _, ok := m["roles"].(map[string]any); ok {
		return &ValidationErrorEntry{
			Path:    ptr + "/roles",
			Message: msgV2RemovedRolesMap,
		}
	}
	// ADR-066 / E52.10 / #2222: the `operator_agent` delegation block was
	// removed — the `actions` matrix and the `autonomy` tier shorthand
	// replace it. Appended LAST so the seven-form order above is
	// byte-preserved. Matched on KEY PRESENCE regardless of value shape
	// (like `drive`, unlike the map-typed `approvers`/`roles` checks): the
	// key itself is gone at major 2, whatever it holds.
	if _, ok := m["operator_agent"]; ok {
		return &ValidationErrorEntry{
			Path:    ptr + "/operator_agent",
			Message: msgV2RemovedOperatorAgent,
		}
	}
	return nil
}

// The concurrency.groups semantic refusals (ADR-094 / #4240). Byte-identical
// to backend/internal/spec/validate.go's constants of the same name: the two
// Go modules are deliberately separate, so TestConcurrencyGroupsMessageParity
// (this package's spec_test.go) reads both source files and requires each
// declaration verbatim. They must stay single-line `const … = "…"`
// declarations.

// MsgFmtConcurrencyGroupDuplicate rejects a (scope, group) pair listed twice in one stage's set.
const MsgFmtConcurrencyGroupDuplicate = "concurrency.groups lists (scope %q, group %q) twice (also at entry %d); a stage holds each group once, so declare it once"

// MsgFmtConcurrencyHostGroupLimit rejects a limit on any scope-host groups entry.
const MsgFmtConcurrencyHostGroupLimit = "concurrency.groups entry (scope \"host\", group %q) declares a limit: a host-scoped group is shared by every repository on the host, so its limit belongs to the host operator, not to a repository's spec; the host's implement group takes the host default limit, the host capacity group is sized by FISHHAWK_HOST_CAPACITY, and preview-target and any other host-scoped group takes the host operator's governing limit (the host dispatcher's host_group_limits entry, else fishhawkd's --default-host-group-limit, else 1). Remove limit, or declare the group with scope repository"

// MsgConcurrencyHostVerifyReserved rejects a scope-host entry naming the host verify group.
const MsgConcurrencyHostVerifyReserved = "concurrency.groups entry (scope \"host\", group \"verify\") is reserved: local-verify:<host> is reserved for server-decided merge-candidate verify passes and specialist jobs, so a spec cannot declare it. Remove the entry, or declare a group with scope repository"

// MsgConcurrencyHostCapacityReserved rejects a scope-host entry naming the host capacity group.
const MsgConcurrencyHostCapacityReserved = "concurrency.groups entry (scope \"host\", group \"capacity\") is reserved: host:<host>:capacity is the host capacity group every host-dispatched stage already holds, sized by the host operator through FISHHAWK_HOST_CAPACITY (default 3), so a spec cannot declare it. Remove the entry, or declare a group with scope repository"

// checkStageConcurrencyGroups mirrors the backend's
// validateStageConcurrencyGroups over the raw yaml.v3 tree: per entry in
// declaration order, a scope-host entry naming `verify` is refused at the
// entry's pointer (local-verify:<host> is reserved for server-decided
// merge-candidate verify passes and specialist jobs), and so is a scope-host
// entry naming `capacity` (host:<host>:capacity is held by every
// host-dispatched stage already and sized by the host operator; ADR-094 A2);
// either reserved entry's other checks are skipped, as the backend returns on
// it. Otherwise a scope-host entry carrying `limit` is refused (host groups
// are shared by every repository on the host), then a (scope, group) pair
// already seen is refused. The backend returns the first refusal; this sweep
// reports every one. Shape mismatches are skipped, as everywhere in this
// file — the schema already rejected them.
//
// The capacity compare is CANONICAL (trimmed, lowercased), as the backend's
// is. Here it is defence in depth only: ValidateBytes returns on the schema
// pass, whose group pattern already refuses a case or whitespace variant, so
// no input reaches the fold with a non-canonical name.
func checkStageConcurrencyGroups(stage map[string]any, base string, errs *[]ValidationErrorEntry) {
	conc, ok := stage["concurrency"].(map[string]any)
	if !ok {
		return
	}
	groups, ok := conc["groups"].([]any)
	if !ok {
		return
	}
	seen := make(map[[2]string]int, len(groups))
	for j, raw := range groups {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		scope, _ := entry["scope"].(string)
		name, _ := entry["group"].(string)
		ptr := fmt.Sprintf("%s/concurrency/groups/%d", base, j)
		if scope == "host" && name == "verify" {
			*errs = append(*errs, ValidationErrorEntry{Path: ptr, Message: MsgConcurrencyHostVerifyReserved})
			continue
		}
		if strings.ToLower(strings.TrimSpace(scope)) == "host" && strings.ToLower(strings.TrimSpace(name)) == "capacity" {
			*errs = append(*errs, ValidationErrorEntry{Path: ptr, Message: MsgConcurrencyHostCapacityReserved})
			continue
		}
		if _, hasLimit := entry["limit"]; hasLimit && scope == "host" {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr + "/limit",
				Message: fmt.Sprintf(MsgFmtConcurrencyHostGroupLimit, name),
			})
		}
		k := [2]string{scope, name}
		if prev, dup := seen[k]; dup {
			*errs = append(*errs, ValidationErrorEntry{
				Path:    ptr,
				Message: fmt.Sprintf(MsgFmtConcurrencyGroupDuplicate, scope, name, prev),
			})
			continue
		}
		seen[k] = j
	}
}
