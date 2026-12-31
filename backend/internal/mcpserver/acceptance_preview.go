package mcpserver

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
)

/*
 * Acceptance preview bring-up surfacing (E68.43 / #3321) and provisioner
 * resolution (ADR-086 decision 4 / #3796, #4659).
 *
 * The acceptance stage may declare `target: {provisioner: <name>|none}` in the
 * workflow spec. The NAME reaches this process on the stage read
 * (Stage.AcceptanceProvisioner); the COMMAND text never does. It lives only in
 * the runner host's registry, FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD /
 * _TEARDOWN_CMD / _TIMEOUT_SECS / _READY_TIMEOUT_SECS, which the spawned runner
 * inherits from this process's environment and resolves itself.
 *
 * A target.provision verdict takes precedence over every host hook (ADR-160).
 * Only in its absence does resolveAcceptanceProvisioning apply:
 * declared provisioner -> legacy runner-host FISHHAWK_ACCEPTANCE_PREVIEW_CMD ->
 * otherwise unconfigured. There is NO built-in default: an unconfigured stage
 * under auto_preview (and on the host dispatcher) refuses preview_unconfigured.
 * Nothing is injected into the spawned runner's environment.
 *
 * Its result type, acceptanceProvisioning, has NO command field, so no MCP
 * surface (refusal, warning, next action, remediation) can render command text
 * by construction. The renderers below name the provisioner, its source and
 * the registry variable, never a value.
 */

// The provisioning sources. They byte-mirror the runner's
// acceptance_provisioner_resolved source vocabulary
// (runner/cmd/fishhawk-runner/previewprobe.go).
const (
	acceptanceProvisionerSourceSpecArgv     = "spec_argv"
	acceptanceProvisionerSourceSpec         = "spec"
	acceptanceProvisionerSourceLegacyEnv    = "legacy_env"
	acceptanceProvisionerSourceNone         = "none"
	acceptanceProvisionerSourceUnconfigured = "unconfigured"
)

// acceptanceProvisionerNone is the reserved `target.provisioner` literal for
// an externally managed target: no provisioning, the identity gate still runs.
const acceptanceProvisionerNone = "none"

// acceptanceProvisionerVarPrefix is the runner-host registry prefix. The
// registry variable for a name is the prefix + UPPER(name) + a suffix (_CMD,
// _TEARDOWN_CMD, _TIMEOUT_SECS, _READY_TIMEOUT_SECS).
const acceptanceProvisionerVarPrefix = "FISHHAWK_ACCEPTANCE_PROVISIONER_"

// The two structured refusals for legacy provisioning.
// acceptanceProvisionerUnregisteredCode byte-mirrors the runner's category-C
// reason of the same name, so a dispatch that bypasses this verb fails for the
// same named reason.
const (
	acceptancePreviewUnconfiguredCode     = "preview_unconfigured"
	acceptanceProvisionerUnregisteredCode = "acceptance_provisioner_unregistered"
)

// acceptanceProvisionerNameShape is the schema's provisioner name pattern.
// acceptanceProvisionerReservedSuffix rejects the names whose registry
// variables alias another name's (`x_teardown`'s _CMD is `x`'s _TEARDOWN_CMD,
// `x_ready`'s _TIMEOUT_SECS is `x`'s _READY_TIMEOUT_SECS). Both are defence in
// depth here: the schema and both validators reject such a name first.
var (
	acceptanceProvisionerNameShape      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	acceptanceProvisionerReservedSuffix = regexp.MustCompile(`_(teardown|ready)$`)
)

// acceptanceProvisionerNameValid reports whether a declared name can be looked
// up in the registry at all.
func acceptanceProvisionerNameValid(name string) bool {
	return acceptanceProvisionerNameShape.MatchString(name) && !acceptanceProvisionerReservedSuffix.MatchString(name)
}

// acceptanceProvisionerRegistryVar names the _CMD registry variable for a
// valid declared name.
func acceptanceProvisionerRegistryVar(name string) string {
	return acceptanceProvisionerVarPrefix + strings.ToUpper(name) + "_CMD"
}

// acceptanceProvisioning carries source and consent metadata, never a command.
type acceptanceProvisioning struct {
	// Only spec_argv uses these. The repository comes from the run record.
	repo, entitlement, supply string
	// Provisioner is the declared name (or `none`); empty when undeclared AND
	// when the declaration is not a valid name (NameInvalid), whose raw value
	// is never kept, so no renderer can echo it.
	Provisioner string
	// NameInvalid is true when the stage declares a provisioner that fails the
	// name pattern or ends in a reserved suffix. Defence in depth behind the
	// schema: such a value is arbitrary spec-supplied text.
	NameInvalid bool
	// Source is one of the acceptanceProvisionerSource* values.
	Source string
	// RegistryVar names the variable that registers the command: the
	// provisioner's _CMD variable for a valid declared name, the legacy
	// FISHHAWK_ACCEPTANCE_PREVIEW_CMD for legacy_env, else empty.
	RegistryVar string
	// Registered is true only for a configured host hook: a valid
	// declared name whose _CMD variable is set, or legacy_env.
	Registered bool
	// LegacyShadowed is true when a declaration (a name or `none`) coexists
	// with a set FISHHAWK_ACCEPTANCE_PREVIEW_CMD, which the declaration beats.
	LegacyShadowed bool
}

func isSpecProvisionStage(st Stage) bool {
	return st.Type == "acceptance" && st.AcceptanceProvisionEntitlement != ""
}

const specProvisionersEnv = "FISHHAWK_RUNNER_SPEC_PROVISIONERS"

// nil describes a future launcher. An observed empty environment is off.
// Like os/exec, use the last assignment if a key occurs more than once.
func specProvisionSupply(env []string) string {
	if env == nil {
		return "unknown"
	}
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], specProvisionersEnv+"="); ok {
			if value == "1" {
				return "on"
			}
			return "off"
		}
	}
	return "off"
}

func resolveStageProvisioning(st Stage, repo string, env []string, getenv func(string) string) acceptanceProvisioning {
	if st.Type != "acceptance" {
		return acceptanceProvisioning{}
	}
	if isSpecProvisionStage(st) {
		return acceptanceProvisioning{
			Source:      acceptanceProvisionerSourceSpecArgv,
			repo:        repo,
			entitlement: provisionEntitlement(st.AcceptanceProvisionEntitlement),
			supply:      specProvisionSupply(env),
		}
	}
	return resolveAcceptanceProvisioning(getenv, st.AcceptanceProvisioner)
}

// resolveAcceptanceProvisioning is the PURE resolver. getenv is this process's
// environment, which the spawned runner inherits; declared is the stage read's
// acceptance_provisioner.
//
//   - declared name -> spec; Registered when its _CMD variable is set. A name
//     failing the pattern or ending in a reserved suffix is never Registered,
//     and is DROPPED (NameInvalid, Provisioner empty) rather than kept, so
//     untrusted spec text never reaches a refusal, reason, param or warning.
//   - `none` -> none (FISHHAWK_ACCEPTANCE_PROVISIONER_NONE_* is never read).
//   - undeclared -> legacy_env when FISHHAWK_ACCEPTANCE_PREVIEW_CMD is set,
//     else unconfigured.
func resolveAcceptanceProvisioning(getenv func(string) string, declared string) acceptanceProvisioning {
	get := func(k string) string {
		if getenv == nil {
			return ""
		}
		return getenv(k)
	}
	legacy := get(acceptancePreviewCmdEnv) != ""
	switch declared {
	case "":
		if legacy {
			return acceptanceProvisioning{Source: acceptanceProvisionerSourceLegacyEnv, RegistryVar: acceptancePreviewCmdEnv, Registered: true}
		}
		return acceptanceProvisioning{Source: acceptanceProvisionerSourceUnconfigured}
	case acceptanceProvisionerNone:
		return acceptanceProvisioning{Provisioner: declared, Source: acceptanceProvisionerSourceNone, LegacyShadowed: legacy}
	default:
		if !acceptanceProvisionerNameValid(declared) {
			return acceptanceProvisioning{Source: acceptanceProvisionerSourceSpec, NameInvalid: true, LegacyShadowed: legacy}
		}
		p := acceptanceProvisioning{Provisioner: declared, Source: acceptanceProvisionerSourceSpec, LegacyShadowed: legacy}
		p.RegistryVar = acceptanceProvisionerRegistryVar(declared)
		p.Registered = get(p.RegistryVar) != ""
		return p
	}
}

// ResolveAcceptanceProvisioner reports the provisioning source and whether the
// spawned runner will provision, for a stage declaring declared under getenv:
// resolveAcceptanceProvisioning's Source and Registered, nothing else. It
// carries no command text. It is the seam the fishhawk-mcp-shim cross-boundary
// test resolves the child's sourced environment through (#5885), as
// ValidateHostCapacityEnv is reused there.
func ResolveAcceptanceProvisioner(getenv func(string) string, declared string) (source string, registered bool) {
	p := resolveAcceptanceProvisioning(getenv, declared)
	return p.Source, p.Registered
}

// acceptanceProvisionerInvalidNameText is the fixed prose an invalid
// declaration renders as: the pattern it fails, never its value.
const acceptanceProvisionerInvalidNameText = "the acceptance stage declares a target.provisioner that is not a valid provisioner name (it fails ^[a-z][a-z0-9_]{0,31}$ or ends in _teardown or _ready; the value is not shown)"

// quotedName renders the declared name for prose: the quoted name (or
// `none`), or a fixed placeholder for an invalid declaration.
func (p acceptanceProvisioning) quotedName() string {
	if p.NameInvalid {
		return "(an invalid name, not shown)"
	}
	return strconv.Quote(p.Provisioner)
}

// acceptanceProvisionerOf returns the declared provisioner of the run's first
// acceptance stage row, "" when there is none (the same first-acceptance-stage
// match the server's acceptanceProvisionerFromSpec uses).
func acceptanceProvisionerOf(stages []Stage) string {
	return firstAcceptanceStage(stages).AcceptanceProvisioner
}

func firstAcceptanceStage(stages []Stage) Stage {
	for _, st := range stages {
		if st.Type == "acceptance" {
			return st
		}
	}
	return Stage{}
}

// acceptancePreviewActionName is the next_actions / refusal action name for the
// preview bring-up. It is a named RITUAL STEP, not an MCP tool: the bring-up
// happens on the operator's host outside the MCP surface (ADR-038 keeps host
// mutation off that surface).
const acceptancePreviewActionName = "run_preview"

// acceptancePreviewSHAShape is the strict plausibility check applied to a head
// SHA before it is rendered into a param. The SHA reaches this renderer from
// agent-reported audit payloads and from the backend's admission response, so
// it is untrusted input for display purposes: anything that is not 7..64 hex
// characters is DROPPED.
var acceptancePreviewSHAShape = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// acceptancePreviewNoneHint is the shared remediation clause naming the
// externally managed declaration and the host dispatcher's standing refusal
// (approval condition H7).
const acceptancePreviewNoneHint = "for an externally managed target, declare `target: {provisioner: none}` instead; the host dispatcher keeps refusing an undeclared acceptance stage with preview_unconfigured until one of these is in place"

const (
	specProvisionCapabilityMissing = "spec_provisioner_capability_missing"
	specProvisionNotEnabled        = "acceptance_provisioner_not_enabled"
	specProvisionUnverifiable      = "acceptance_target_unverifiable"
	specProvisionCheckoutMismatch  = "acceptance_provisioner_checkout_mismatch"
)

var specProvisionRepairs = map[string]string{
	specProvisionCapabilityMissing: "Use a compatible runner and enable its launch switch.",
	specProvisionNotEnabled:        "Enable the run repository on fishhawkd.",
	specProvisionUnverifiable:      "Declare a nonblank first acceptance target host.",
	acceptanceReasonHeadUnresolved: "Wait for a reported merge-candidate head or record the fan-in commits.",
	specProvisionCheckoutMismatch:  "Set working_dir to an allowed checkout whose origin matches the run repository.",
}

func isSpecProvisionRefusal(code string) bool {
	_, ok := specProvisionRepairs[code]
	return ok
}

// Only run metadata and fixed instructions belong here. Queued failures can
// carry this remedy even when the interactive diagnosis must stay local.
func specProvisionRemedy(code, repo string) string {
	prefix := "If live validation is needed, confirm both settings before dispatch. "
	if repair, ok := specProvisionRepairs[code]; ok {
		prefix = code + ": " + repair + " "
	}
	entry := "the run repository"
	if repo != "" {
		entry = quoteCheckoutValue(repo)
	}
	return prefix + "For target.provision, include " + entry + " in FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS on fishhawkd and set " + specProvisionersEnv + "=1 in the runner launcher configuration."
}

// acceptancePreviewReason renders the per-source remediation. It never carries
// command text: only names, the source and registry variable names.
func acceptancePreviewReason(prov acceptanceProvisioning) string {
	switch prov.Source {
	case acceptanceProvisionerSourceSpecArgv:
		return specProvisionRemedy("", prov.repo)
	case acceptanceProvisionerSourceSpec:
		if prov.NameInvalid {
			return acceptanceProvisionerInvalidNameText + "; correct the declaration, then re-dispatch"
		}
		if !prov.Registered {
			return fmt.Sprintf("the acceptance stage declares target.provisioner %q but %s (and its _TEARDOWN_CMD) is not registered on the dispatch host; register it there, or bring the target up at the expected head by your own means, then re-dispatch", prov.Provisioner, prov.RegistryVar)
		}
		return fmt.Sprintf("the acceptance stage declares target.provisioner %q, registered in %s; the spawned runner provisions the target itself", prov.Provisioner, prov.RegistryVar)
	case acceptanceProvisionerSourceLegacyEnv:
		return fmt.Sprintf("%s is set on the dispatch host; the spawned runner provisions the target itself", acceptancePreviewCmdEnv)
	case acceptanceProvisionerSourceNone:
		return "the acceptance stage declares `target: {provisioner: none}`: the target is externally managed, so redeploy it at the expected head by its own means, then re-dispatch"
	default:
		return fmt.Sprintf("the acceptance stage declares no target.provisioner and %s is unset on the dispatch host: declare `target: {provisioner: <name>}` on the acceptance stage and register %s<NAME>_CMD (and _TEARDOWN_CMD) on the dispatch host, or bring the target up at the expected head by your own means and re-dispatch; %s", acceptancePreviewCmdEnv, acceptanceProvisionerVarPrefix, acceptancePreviewNoneHint)
	}
}

// acceptancePreviewAction builds the run_preview suggested action. Its params
// name the provisioning (provisioner_source always; provisioner for a valid
// declared name or `none`; registered_in for a valid declared name), never a
// command and never an invalid declaration's value; expected_head_sha,
// working_dir and target_host are omitted when empty.
func acceptancePreviewAction(prov acceptanceProvisioning, sha, workingDir, targetHost string) SuggestedAction {
	params := map[string]string{"provisioner_source": prov.Source}
	if prov.Source == acceptanceProvisionerSourceSpecArgv {
		params["acceptance_provision_entitlement"] = prov.entitlement
		params["runner_supply"] = prov.supply
	} else if prov.Provisioner != "" {
		params["provisioner"] = prov.Provisioner
	}
	if prov.Source == acceptanceProvisionerSourceSpec && prov.RegistryVar != "" {
		params["registered_in"] = prov.RegistryVar
	}
	if acceptancePreviewSHAShape.MatchString(sha) {
		params["expected_head_sha"] = sha
	}
	if workingDir != "" {
		params["working_dir"] = workingDir
	}
	if targetHost != "" {
		params["target_host"] = targetHost
	}
	return SuggestedAction{
		Action:       acceptancePreviewActionName,
		Params:       params,
		Precondition: "the run is on the LOCAL runner kind and the acceptance stage declares an egress target host that must serve the merge candidate at expected_head_sha",
		Consumes:     consumesNone,
		Reason:       "the acceptance stage validates against a live target serving the merge candidate; " + acceptancePreviewReason(prov),
	}
}

// acceptancePreviewLedgerCategories are the audit categories whose entries
// carry a head_sha for THIS run's own commits. It is BUILT FROM
// auditcomplete.ReportedHeadLedgerCategories, the same list the backend's
// lineageLedgerCategories (backend/internal/server/lineage.go) aliases, so the
// mirror cannot drift from the set acceptanceHeadAsOf seeds from (#4874).
var acceptancePreviewLedgerCategories = func() map[string]bool {
	m := make(map[string]bool, len(auditcomplete.ReportedHeadLedgerCategories))
	for _, c := range auditcomplete.ReportedHeadLedgerCategories {
		m[c] = true
	}
	return m
}()

// The categories the mirror reads beside the shared ledger list. The
// integration row is a SEED source read next to that list, never added to it,
// exactly as the server's acceptanceHeadSeed reads it (#4874).
const (
	acceptancePreviewIntegrationCategory = "integration_commit_recorded"
	acceptancePreviewBranchRebased       = "branch_rebased"
	acceptancePreviewBranchReset         = "branch_reset"
)

// latestReportedHeadSHA mirrors the server's acceptance head resolution
// (acceptanceHeadAsOf, unbounded) over the recent audit slice, for DISPLAY
// only: the admission's expected_head_sha stays the authority (#4874).
//
// Response order carries NO meaning. The seed is the highest-SEQUENCE ledger
// row with a non-empty head_sha, or the highest-sequence
// integration_commit_recorded merge_sha when that row is newer by chain
// sequence (a reported row wins only an equal-sequence tie). Inside one set
// an equal sequence keeps the row delivered first, so rows carrying no
// sequence keep the old first-delivered answer. The rows above the seed's
// sequence are then walked in sequence order applying the server's
// walkRecordedBaseMerges rules: a CLEAN branch_rebased row whose prior head is
// the current head advances to its merge commit, a branch_reset to a head on
// the walked chain moves there, a reset off the chain (or an undecodable one)
// RE-SEEDS the walk and continues, and a server-VERIFIED
// operator_commit_vouched row whose prior head is the current head advances to
// its vouched sha (#4856's stamp; every other vouch row is inert). The shared
// parity table (backend/internal/auditcomplete/testdata/recorded-walk-parity.json)
// holds this mirror and the server resolver to one answer per case. Returns "" on an empty window, a malformed payload, or no seed in the
// window (a seed aged out while a rebase row is inside degrades to ""); the
// SHA is then omitted from the rendered run_preview params.
func latestReportedHeadSHA(recent []AuditEntry) string {
	seed, sha := newestPreviewSeed(recent, func(c string) bool { return acceptancePreviewLedgerCategories[c] }, "head_sha")
	fan, fanSHA := newestPreviewSeed(recent, func(c string) bool { return c == acceptancePreviewIntegrationCategory }, "merge_sha")
	if fan != nil && (seed == nil || fan.Sequence > seed.Sequence) {
		seed, sha = fan, fanSHA
	}
	if seed == nil {
		return ""
	}
	var newer []AuditEntry
	for _, e := range recent {
		if e.Sequence > seed.Sequence {
			newer = append(newer, e)
		}
	}
	sort.SliceStable(newer, func(i, j int) bool { return newer[i].Sequence < newer[j].Sequence })
	return walkPreviewBaseMerges(newer, sha)
}

// newestPreviewSeed selects the highest-sequence row of a matching category
// whose field decodes to a non-empty string. An equal sequence keeps the row
// delivered first. No timestamp is read.
func newestPreviewSeed(recent []AuditEntry, match func(string) bool, field string) (*AuditEntry, string) {
	var seed *AuditEntry
	var seedSHA string
	for i := range recent {
		e := &recent[i]
		if !match(e.Category) {
			continue
		}
		v := acceptancePayloadString(e.Payload, field)
		if v == "" {
			continue
		}
		if seed == nil || e.Sequence > seed.Sequence {
			seed = e
			seedSHA = v
		}
	}
	return seed, seedSHA
}

// previewBranchRebased is the decoded slice of a branch_rebased payload the
// mirror's clean-advance check reads; it mirrors the server's
// branchRebasedAdvance (CleanVerified a pointer, so a legacy row with no key
// is not clean).
type previewBranchRebased struct {
	PriorHeadSHA    string `json:"prior_head_sha"`
	NewHeadSHA      string `json:"new_head_sha"`
	MergeCommitSHA  string `json:"merge_commit_sha"`
	AlreadyUpToDate bool   `json:"already_up_to_date"`
	CleanVerified   *bool  `json:"clean_verified"`
}

// decodePreviewPayload re-decodes a wire payload into a typed struct so the
// mirror's decode failures match the server's json.Unmarshal ones.
func decodePreviewPayload(payload any, into any) bool {
	if payload == nil {
		return false
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, into) == nil
}

// previewVouchAdvance is the decoded slice of an operator_commit_vouched
// payload the mirror's vouch step reads; it mirrors the server's
// vouchAdvanceRow. verified is true only for an explicit head_advance_verified
// true, so a legacy row (no key) and an explicit false are both inert.
type previewVouchAdvance struct {
	vouchedSHA   string
	priorHeadSHA string
	verified     bool
}

// decodePreviewVouchAdvance decodes a vouch payload BY the auditcomplete key
// constants (no key string is re-spelled here). A non-object payload, or any
// of the three fields present with the wrong JSON type, answers false, matching
// the server's json.Unmarshal failure on vouchAdvanceRow.
func decodePreviewVouchAdvance(payload any) (previewVouchAdvance, bool) {
	var fields map[string]json.RawMessage
	if !decodePreviewPayload(payload, &fields) {
		return previewVouchAdvance{}, false
	}
	var out previewVouchAdvance
	var verified *bool
	for key, into := range map[string]any{
		auditcomplete.VouchedSHAField:               &out.vouchedSHA,
		auditcomplete.VouchPriorHeadSHAField:        &out.priorHeadSHA,
		auditcomplete.VouchHeadAdvanceVerifiedField: &verified,
	} {
		raw, present := fields[key]
		if !present {
			continue
		}
		if json.Unmarshal(raw, into) != nil {
			return previewVouchAdvance{}, false
		}
	}
	out.verified = verified != nil && *verified
	return out, true
}

// walkPreviewBaseMerges applies the server's walkRecordedBaseMerges rules to
// rows already filtered above the seed and ordered by sequence.
func walkPreviewBaseMerges(ordered []AuditEntry, seed string) string {
	head := seed
	onChain := map[string]bool{seed: true}
	for _, e := range ordered {
		switch e.Category {
		case acceptancePreviewBranchRebased:
			var p previewBranchRebased
			if !decodePreviewPayload(e.Payload, &p) {
				continue
			}
			clean := !p.AlreadyUpToDate && p.MergeCommitSHA != "" && p.NewHeadSHA == p.MergeCommitSHA &&
				p.CleanVerified != nil && *p.CleanVerified
			if clean && p.PriorHeadSHA == head {
				head = p.MergeCommitSHA
				onChain[head] = true
			}
		case acceptancePreviewBranchReset:
			var p struct {
				ResetToSHA string `json:"reset_to_sha"`
			}
			if !decodePreviewPayload(e.Payload, &p) || !onChain[p.ResetToSHA] {
				// Re-seed and continue, exactly as the server's reset arm
				// does (#4856): the starting state, never something more
				// permissive, and a later row whose prior is the seed applies.
				head = seed
				onChain = map[string]bool{seed: true}
				continue
			}
			head = p.ResetToSHA
		case auditcomplete.CategoryOperatorCommitVouched:
			vouch, ok := decodePreviewVouchAdvance(e.Payload)
			if !ok {
				continue
			}
			if vouch.verified && vouch.vouchedSHA != "" && vouch.priorHeadSHA == head {
				head = vouch.vouchedSHA
				onChain[head] = true
			}
		}
	}
	return head
}

// foldAcceptancePreviewAdvisory inserts the run_preview action IMMEDIATELY
// BEFORE the first suggested acceptance dispatch, because the preview is that
// dispatch's precondition. DISPLAY-ONLY and ADDITIVE, in the
// foldAcceptanceRedispatchAdvisory / foldLiveValidationAdvisory idiom: nil-safe,
// no round-trips, and it never gates a run.
//
// Wired at BOTH nextActionsFor call sites (tools.go's getRunStatus and
// run_stage.go's post-stage snapshot) so the two surfaces cannot diverge.
//
// No-op arms, leaving na.Actions deep-equal to its unfolded value: a nil
// run/na, an actions list carrying NO acceptance dispatch, and a provisioning
// the spawned runner performs itself (a registered declared provisioner, or
// legacy_env, or spec_argv with both consents confirmed for this launcher).
func foldAcceptancePreviewAdvisory(run *Run, prov acceptanceProvisioning, sha string, na *NextActions) {
	if run == nil || na == nil || prov.Registered {
		return
	}
	if prov.Source == acceptanceProvisionerSourceSpecArgv && prov.supply == "on" && prov.entitlement == "enabled" {
		return
	}
	idx := -1
	for i, a := range na.Actions {
		if a.Action != "fishhawk_dispatch_stage" && a.Action != "fishhawk_run_stage" {
			continue
		}
		if a.Params["stage"] == "acceptance" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	action := acceptancePreviewAction(prov, sha, run.WorkingDir, "")
	folded := make([]SuggestedAction, 0, len(na.Actions)+1)
	folded = append(folded, na.Actions[:idx]...)
	folded = append(folded, action)
	folded = append(folded, na.Actions[idx:]...)
	na.Actions = folded
}
