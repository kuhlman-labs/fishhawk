package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/configsource"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scaffold"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// DoctorInput is the fishhawk_doctor tool's input schema (E29.6 / #1506).
// Repo falls back to the GITHUB_REPOSITORY env when omitted (the in-runner
// case), mirroring fishhawk_file_issue's resolver, then to GitLab CI's
// CI_PROJECT_PATH (E45.43 / #3348). Forge names the family; omitted, it
// defaults to gitlab only when CI_PROJECT_PATH supplied the repo, else the
// backend resolves it from its account registry (defaulting to github).
type DoctorInput struct {
	Repo  string `json:"repo,omitempty" jsonschema:"target repo: owner/name on GitHub, or a namespace/project path (nested groups allowed) on GitLab; falls back to GITHUB_REPOSITORY then CI_PROJECT_PATH env when omitted"`
	Forge string `json:"forge,omitempty" jsonschema:"forge family of repo: github or gitlab; omitted → gitlab when CI_PROJECT_PATH supplied the repo, otherwise the backend resolves it from the account registry and defaults to github"`
}

// DoctorOutput wraps the readiness report. Kept under a `report` key so the
// client indexes on a stable shape.
//
// RunnerCredentials is a SIBLING of Report, never a field inside it (E45.82 /
// #3617). `report` is the byte-mirror of what fishhawkd served — the
// re-emission tests pin its json tags against the backend's — and this rung is
// computed LOCALLY by this MCP process about its OWN environment. Folding it
// into `report` would render a locally-computed fact as something the daemon
// answered, which is a false claim about provenance. HostLabel (#4212) is the
// second such locally-computed sibling, under the same rule, Credential and
// ModelCredential (#5227) are the third and fourth, and HostCapacity (#4241)
// is the fifth; since #5615 it also carries the served governing block, kept
// in the rung (not in `report`) beside this process's own value.
// HostDispatchBudget (#5473) is the sixth, and DeprecatedConfig (#5996) the
// seventh. AcceptanceProvisioning (#5991) is the eighth.
type DoctorOutput struct {
	Report            OnboardingReadinessReport `json:"report"`
	RunnerCredentials *runnerCredentialsRung    `json:"runner_credentials,omitempty" jsonschema:"computed LOCALLY by this MCP server about its OWN process environment (NOT served by fishhawkd): whether the RUNNER-held GitLab push credential a local runner would inherit is present; reports PRESENCE only and says nothing about a gitlab_ci runner"`
	HostLabel         *hostLabelRung            `json:"host_label,omitempty" jsonschema:"computed LOCALLY by this MCP server (NOT served by fishhawkd): the host label this process sends on the host-dispatch marker, which keys the default local-implement:<label> concurrency group, and which rung of the resolution ladder answered it"`
	HostCapacity      *hostCapacityRung         `json:"host_capacity,omitempty" jsonschema:"the server's GOVERNING value and source for the host:<label>:capacity group (served by fishhawkd for the caller's account, ADR-094 A5) that every host-dispatched agent stage holds one slot of (fishhawkd review rounds and specialist jobs hold no host capacity slot), compared against this process's own FISHHAWK_HOST_CAPACITY (computed locally: env, the retained local default 3 with nothing sent, or an invalid value that fails every marker closed), plus named host groups, implement ceiling, group_checks and advisory gate_container_bound"`
	// Credential and ModelCredential (#5227) are the third and fourth
	// locally-computed siblings, under the same provenance rule. Both are
	// HOST-LOCAL: they run only when Config.LocalHostRungs is set and the
	// bearer is not run-bound, and otherwise report not_applicable.
	Credential      *credentialSourceRung `json:"credential,omitempty" jsonschema:"computed LOCALLY by this MCP server (NOT served by fishhawkd): where this server's bearer came from (env:FISHHAWK_API_TOKEN, stored_login, stored_login_refreshed, mcp_route_request_bearer) and whether an env token is shadowing a stored login. Never a credential value. The subject the bearer acts as is report.scopes.subject"`
	ModelCredential *modelCredentialRung  `json:"model_credential,omitempty" jsonschema:"computed LOCALLY by this MCP server (NOT served by fishhawkd): whether the claude model CLI a local runner execs is signed in on this host, from claude auth status --json (loggedIn, authMethod and loginExpiresAt only)"`
	// HostDispatchBudget (ADR-030 Amendment A1 / #5473) is the sixth
	// locally-computed sibling, under the same provenance rule and the same
	// HOST-LOCAL posture as Credential.
	HostDispatchBudget *hostDispatchBudgetRung `json:"host_dispatch_budget,omitempty" jsonschema:"computed LOCALLY by this MCP server (NOT served by fishhawkd) from the host dispatcher's status.json: the runs a blocking periodic budget holds (budget_blocked refusals), with each verdict's budget_source"`
	// DeprecatedConfig (ADR-161 D6 / #5996) is the seventh locally-computed
	// sibling, under the same provenance rule and the same HOST-LOCAL posture
	// as Credential.
	DeprecatedConfig       *deprecatedConfigRung    `json:"deprecated_config,omitempty" jsonschema:"computed LOCALLY by this MCP server (NOT served by fishhawkd), covering ONLY this MCP process's own environment (not fishhawkd's or a runner's): which registered deprecated configuration variables (ADR-161 D6) it sets, by name with each one's replacement spec field, never a value. A variable another rung in this result advises setting is not listed"`
	AcceptanceProvisioning *acceptanceProvisionRung `json:"acceptance_provisioning,omitempty" jsonschema:"target.provision setup guidance and separate local launcher observations, never a server entitlement verdict"`
}

type acceptanceProvisionRung struct {
	Status                 string              `json:"status" jsonschema:"ok or not_applicable"`
	Reason                 string              `json:"reason,omitempty" jsonschema:"not_local_stdio_process or run_bound_token"`
	EntitlementVariable    string              `json:"entitlement_variable"`
	EntitlementEntry       string              `json:"entitlement_entry,omitempty" jsonschema:"owner/name to configure on fishhawkd, not evidence of a grant"`
	EntitlementEntryReason string              `json:"entitlement_entry_reason,omitempty" jsonschema:"owner_name_required for nested paths"`
	RunnerVariable         string              `json:"runner_variable" jsonschema:"set to exactly 1 in each compatible runner launcher"`
	ReplacementField       string              `json:"replacement_field"`
	Interactive            *acceptanceLauncher `json:"interactive,omitempty" jsonschema:"this MCP process's launch environment"`
	Dispatcher             *acceptanceLauncher `json:"dispatcher,omitempty" jsonschema:"filtered runner environment at the last trusted dispatcher tick, or unknown with a reason"`
}

type acceptanceLauncher struct {
	Host                string                         `json:"host,omitempty" jsonschema:"observed dispatcher only"`
	Supply              string                         `json:"supply" jsonschema:"on, off or unknown, independent of binary support"`
	Reason              string                         `json:"reason,omitempty" jsonschema:"no_trusted_status, unreadable_status, future_status, stale_status or observation_unavailable"`
	DeprecatedVariables *acceptanceDeprecatedVariables `json:"deprecated_variables,omitempty"`
	Warnings            []string                       `json:"warnings,omitzero" jsonschema:"one migration warning for each present family, including omitted names"`
}

// observedLauncher only receives a local scan or a validated status member.
func observedLauncher(obs *acceptanceProvisionObservation, host string) *acceptanceLauncher {
	v := &obs.DeprecatedVariables
	out := &acceptanceLauncher{Host: host, Supply: "off", DeprecatedVariables: v, Warnings: []string{}}
	if *obs.RunnerSwitchOn {
		out.Supply = "on"
	}
	if len(v.Preview.Names) > 0 || v.Preview.Omitted > 0 {
		out.Warnings = append(out.Warnings, "FISHHAWK_ACCEPTANCE_PREVIEW_* is deprecated. Use target.provision.")
	}
	if len(v.Provisioner.Names) > 0 || v.Provisioner.Omitted > 0 {
		out.Warnings = append(out.Warnings, "FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_* is deprecated. Use target.provision.")
	}
	return out
}

func (*runResolver) acceptanceProvisioningRung(repo string, hd doctorHostDispatch) *acceptanceProvisionRung {
	out := &acceptanceProvisionRung{
		Status: "ok", EntitlementVariable: "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS",
		RunnerVariable: specProvisionersEnv, ReplacementField: "target.provision",
	}
	if owner, name, ok := strings.Cut(repo, "/"); ok && owner != "" && name != "" && !strings.Contains(name, "/") {
		out.EntitlementEntry = repo
	} else {
		out.EntitlementEntryReason = "owner_name_required"
	}
	// doctorHostDispatchProbe applied hostRungNotApplicableReason before
	// walking the ladder. Apply that same decision before reading our env.
	if hd.notApplicable != "" {
		out.Status, out.Reason = "not_applicable", hd.notApplicable
		return out
	}
	out.Interactive = observedLauncher(new(scanAcceptanceProvisioning(os.Environ())), "")
	st := hd.found.st
	host := boundHostDispatchText(st.Host)
	d := &acceptanceLauncher{Supply: "unknown"}
	switch {
	case !hd.found.found:
		d.Reason = "no_trusted_status"
	case hd.found.readErr != "":
		d.Reason = "unreadable_status"
	case st.FutureDated(hd.now):
		d.Reason = "future_status"
	case st.State(hd.now) == hostDispatchStateStale:
		d.Reason = "stale_status"
	case strings.TrimSpace(host) == "" || st.AcceptanceProvisioning == nil:
		d.Reason = "observation_unavailable"
	default:
		d = observedLauncher(st.AcceptanceProvisioning, host)
	}
	out.Dispatcher = d
	return out
}

// deprecated_config rung statuses (#5996).
const (
	deprecatedConfigNone          = "none"
	deprecatedConfigSet           = "set"
	deprecatedConfigNotApplicable = "not_applicable"
)

// deprecatedConfigScope is the clause every deprecated_config note carries:
// whose environment was read and that only presence was.
const deprecatedConfigScope = "This rung covers only this MCP process's own environment, not fishhawkd's or a runner's, and reports presence only, never a value."

// deprecatedConfigRung is the LOCALLY-computed doctor rung listing the
// registered deprecated configuration variables (backend/internal/configsource,
// ADR-161 D6) this MCP process's environment sets. It holds names only: no
// value is read into it. Unexported for the export-surface reason
// runnerCredentialsRung documents.
type deprecatedConfigRung struct {
	Status    string                     `json:"status" jsonschema:"none (no registered deprecated variable is set in this MCP process's environment), set (variables lists each one), or not_applicable (not the operator's stdio fishhawk-mcp process, or a run-bound token: no environment variable is read)"`
	Reason    string                     `json:"reason,omitempty" jsonschema:"on not_applicable: not_local_stdio_process or run_bound_token"`
	Variables []deprecatedConfigVariable `json:"variables,omitempty" jsonschema:"on set: each registered deprecated variable this MCP process's environment sets (non-empty after trimming whitespace), sorted by name; never a value"`
	Note      string                     `json:"note" jsonschema:"the human sentence, stating that the rung covers only this MCP process's environment"`
}

// deprecatedConfigVariable is one set deprecated variable on the rung.
type deprecatedConfigVariable struct {
	Variable         string `json:"variable" jsonschema:"the deprecated environment variable"`
	ReplacementField string `json:"replacement_field" jsonschema:"the workflow-spec field that replaces it"`
	ReadBy           string `json:"read_by" jsonschema:"the process that reads it as a host fallback: runner or fishhawkd"`
}

// newDeprecatedConfigRung lists every entry of reg whose variable getenv
// reports set (non-empty after strings.TrimSpace, the gateImageSet
// convention), sorted by name, omitting each variable in advised: a variable
// another rung in the same result recommends setting is never reported as
// deprecated beside that advice. A nil getenv reads every variable as unset.
// Only presence is kept; the value getenv returns is dropped here.
func newDeprecatedConfigRung(reg *configsource.Registry, getenv func(string) string, advised []string) *deprecatedConfigRung {
	skip := make(map[string]bool, len(advised))
	for _, v := range advised {
		skip[v] = true
	}
	rung := &deprecatedConfigRung{}
	for _, e := range reg.Entries() {
		if skip[e.Variable] || getenv == nil || strings.TrimSpace(getenv(e.Variable)) == "" {
			continue
		}
		rung.Variables = append(rung.Variables, deprecatedConfigVariable{
			Variable:         e.Variable,
			ReplacementField: e.Field,
			ReadBy:           string(e.Process),
		})
	}
	if len(rung.Variables) == 0 {
		rung.Status = deprecatedConfigNone
		rung.Note = "No registered deprecated configuration variable is set in this MCP process's environment. " + deprecatedConfigScope
		return rung
	}
	rung.Status = deprecatedConfigSet
	names := make([]string, 0, len(rung.Variables))
	for _, v := range rung.Variables {
		names = append(names, v.Variable)
	}
	rung.Note = fmt.Sprintf("This MCP process's environment sets %d deprecated configuration variable(s): %s. Each is read only as a host fallback when the spec does not declare its replacement_field (ADR-161 D6); declare that field in the workflow spec and unset the variable. %s",
		len(names), strings.Join(names, ", "), deprecatedConfigScope)
	return rung
}

// deprecatedConfigRungFrom renders the deprecated_config rung over reg,
// reading through hostDispatchEnv, the getenv seam host_capacity's gate-image
// check reads. In a posture the host-local rungs do not run in it returns
// not_applicable before any variable is read.
func (r *runResolver) deprecatedConfigRungFrom(reg *configsource.Registry, advised []string) *deprecatedConfigRung {
	if reason := r.hostRungNotApplicableReason(); reason != "" {
		return &deprecatedConfigRung{Status: deprecatedConfigNotApplicable, Reason: reason,
			Note: notApplicableNote(reason, "no environment variable is read for deprecated configuration")}
	}
	return newDeprecatedConfigRung(reg, r.hostDispatchEnv, advised)
}

// doctorAdvisedVariables is every variable a rung in out advises setting:
// today host_capacity's ADR-094 A6 item 5 gate-image advice.
func doctorAdvisedVariables(out *DoctorOutput) []string {
	if out.HostCapacity == nil {
		return nil
	}
	return out.HostCapacity.advises
}

// host_dispatch_budget rung statuses (#5473).
const (
	hostDispatchBudgetNotApplicable = "not_applicable"
	hostDispatchBudgetAbsent        = "absent"
	hostDispatchBudgetUnverified    = "unverified"
	hostDispatchBudgetOK            = "ok"
	hostDispatchBudgetBlocked       = "blocked"
)

// hostDispatchBudgetRungMax bounds the refusals the rung lists; the rest are
// counted in more.
const hostDispatchBudgetRungMax = 8

// hostDispatchBudgetRung is the LOCALLY-computed doctor rung naming the runs a
// blocking periodic budget holds (ADR-030 Amendment A1 / #5473). It probes the
// dispatcher's state-dir ladder (the env rung, else the cwd rung, then
// TMPDIR) with NO run read, so a run's working_dir rung is never consulted.
// Every string from status.json is bounded by boundHostDispatchText.
// Unexported for the export-surface reason runnerCredentialsRung documents.
type hostDispatchBudgetRung struct {
	Status     string                      `json:"status" jsonschema:"ok (a dispatcher status was read and no run is budget_blocked), blocked (refusals lists the runs a blocking budget holds), absent (no status file on the ladder), unverified (the status file could not be read or is stale), or not_applicable (not the operator's stdio fishhawk-mcp process, or a run-bound token: no status file is read)"`
	Reason     string                      `json:"reason,omitempty" jsonschema:"on not_applicable: not_local_stdio_process or run_bound_token"`
	StatusPath string                      `json:"status_path,omitempty" jsonschema:"the status.json read"`
	PathsTried []string                    `json:"paths_tried,omitempty" jsonschema:"the state dirs probed, in order"`
	Refusals   []hostDispatchBudgetRefusal `json:"refusals,omitempty" jsonschema:"on blocked: at most 8 budget_blocked refusals, sorted by run id"`
	More       int                         `json:"more,omitempty" jsonschema:"budget_blocked refusals past the 8 listed"`
	Note       string                      `json:"note" jsonschema:"the human sentence, naming the remedies"`
}

// hostDispatchBudgetRefusal is one budget_blocked refusal on the rung.
type hostDispatchBudgetRefusal struct {
	RunID        string `json:"run_id"`
	StageID      string `json:"stage_id,omitempty"`
	Since        string `json:"since,omitempty" jsonschema:"RFC 3339: the first refusal of the unbroken run"`
	BudgetSource string `json:"budget_source,omitempty" jsonschema:"live_spec (the default branch's current spec decided; a limit_usd raise or enforcement: advisory there applies on the next tick) or admission_spec (the run's admission spec decided; only the period rollover or a run with budget_override clears it); omitted when the detail names none"`
	Detail       string `json:"detail,omitempty" jsonschema:"the dispatcher's bounded refusal detail: the budget, its period, its spend and its remedies"`
}

// doctorHostDispatch is ONE read of the host dispatcher's state-dir ladder,
// shared by every doctor rung that reports on the dispatcher (#5592 C7):
// host_dispatch_budget, host_label and acceptance_provisioning all render
// the same version of the same status.json.
type doctorHostDispatch struct {
	// notApplicable is the host-local posture refusal (not_local_stdio_process
	// or run_bound_token); when set, nothing was read.
	notApplicable string
	now           time.Time
	found         hostDispatchProbe
}

// doctorHostDispatchProbe walks the doctor's state-dir ladder ONCE: the call
// rungs (FISHHAWK_HOST_DISPATCH_STATE_DIR, else the cwd checkout's state dir),
// then TMPDIR's default rung when the env var is unset. It reads no run, so a
// run's working_dir rung is never consulted. In a posture the host-local rungs
// do not run in it returns before any file is read.
func (r *runResolver) doctorHostDispatchProbe() doctorHostDispatch {
	var hd doctorHostDispatch
	if hd.notApplicable = r.hostRungNotApplicableReason(); hd.notApplicable != "" {
		return hd
	}
	hd.now = r.hostDispatchClock()
	lad := r.newHostDispatchLadder(hd.now)
	for _, dir := range r.hostDispatchCallRungs() {
		lad.probe(dir)
	}
	if r.hostDispatchEnv(hostDispatchStateDirEnv) == "" {
		lad.probe(hostDispatchDefaultRung())
	}
	hd.found = lad.result()
	return hd
}

// hostDispatchBudgetRung renders the host_dispatch_budget rung from its own
// ladder walk. The doctor handler shares one walk across rungs through
// hostDispatchBudgetRungFrom instead.
func (r *runResolver) hostDispatchBudgetRung() *hostDispatchBudgetRung {
	return hostDispatchBudgetRungFrom(r.doctorHostDispatchProbe())
}

// hostDispatchBudgetRungFrom renders the host_dispatch_budget rung from one
// ladder read. In a posture the host-local rungs do not run in it returns
// not_applicable, and the probe read no file.
func hostDispatchBudgetRungFrom(hd doctorHostDispatch) *hostDispatchBudgetRung {
	if hd.notApplicable != "" {
		return &hostDispatchBudgetRung{Status: hostDispatchBudgetNotApplicable, Reason: hd.notApplicable,
			Note: notApplicableNote(hd.notApplicable, "no host dispatcher status file is read")}
	}
	found, now := hd.found, hd.now
	rung := &hostDispatchBudgetRung{PathsTried: hostDispatchBoundedPaths(found.tried)}
	if !found.found {
		rung.Status = hostDispatchBudgetAbsent
		rung.Note = fmt.Sprintf("No host dispatcher status file found at %s, so no budget_blocked refusal can be read. If a dispatcher runs with another --state-dir, set %s in this MCP server's environment.",
			strings.Join(rung.PathsTried, ", "), hostDispatchStateDirEnv)
		return rung
	}
	rung.StatusPath = boundHostDispatchText(filepath.Join(found.dir, hostDispatchStatusFile))
	if found.readErr != "" {
		rung.Status = hostDispatchBudgetUnverified
		rung.Note = "The host dispatcher status file at " + rung.StatusPath + " could not be read: " + boundHostDispatchText(found.readErr)
		return rung
	}
	if found.st.State(now) == hostDispatchStateStale {
		rung.Status = hostDispatchBudgetUnverified
		rung.Note = "The host dispatcher status file at " + rung.StatusPath + " is stale (last tick at " + hostDispatchRFC3339(found.st.LastTickAt) + "), so its refusals may not describe a running dispatcher."
		return rung
	}
	refs := found.st.BudgetRefusals()
	if len(refs) == 0 {
		rung.Status = hostDispatchBudgetOK
		rung.Note = "No run is refused budget_blocked by the host dispatcher."
		return rung
	}
	rung.Status = hostDispatchBudgetBlocked
	if len(refs) > hostDispatchBudgetRungMax {
		rung.More = len(refs) - hostDispatchBudgetRungMax
		refs = refs[:hostDispatchBudgetRungMax]
	}
	for _, ref := range refs {
		detail := boundHostDispatchText(ref.Detail)
		rung.Refusals = append(rung.Refusals, hostDispatchBudgetRefusal{
			RunID:        boundHostDispatchText(ref.RunID),
			StageID:      boundHostDispatchText(ref.StageID),
			Since:        hostDispatchRFC3339(ref.FirstAt),
			BudgetSource: hostDispatchBudgetSourceOf(detail),
			Detail:       detail,
		})
	}
	rung.Note = "A blocking periodic budget holds these runs: the host dispatcher refuses their new spawns budget_blocked. On a live_spec verdict, raising limit_usd or setting enforcement: advisory on the default branch lets it spawn them on its next tick; on an admission_spec verdict only the period rollover or a new run with budget_override clears it. A hand fishhawk_dispatch_stage is not budget-gated and spends past the limit."
	return rung
}

// Credential source labels (#5227). They are duplicated as literals in
// backend/cmd/fishhawk-mcp/main.go (the three loadConfig rungs) and
// backend/cmd/fishhawkd/serve.go (the /mcp route); each side's tests assert the
// literal so a rename on one side reddens the other.
const (
	credentialSourceEnv                  = "env:FISHHAWK_API_TOKEN"
	credentialSourceStoredLogin          = "stored_login"
	credentialSourceStoredLoginRefreshed = "stored_login_refreshed"
	credentialSourceRouteBearer          = "mcp_route_request_bearer"
)

// apiTokenEnv is the env var fishhawk-mcp's loadConfig rung 1 reads.
const apiTokenEnv = "FISHHAWK_API_TOKEN"

// credentialSourceRung statuses.
const (
	credentialRungOK            = "ok"
	credentialRungWarn          = "warn"
	credentialRungUnknown       = "unknown"
	credentialRungNotApplicable = "not_applicable"
)

// credentialSourceRung is the LOCALLY-computed doctor rung naming where this
// server's bearer came from (#5227). It never carries the bearer, its prefix,
// or the stored credential: shadowed_stored_login is a presence answer only.
// Unexported for the export-surface reason runnerCredentialsRung documents.
type credentialSourceRung struct {
	Status              string `json:"status" jsonschema:"ok, warn (an env token is shadowing a stored login), unknown (the embedder recorded no source), or not_applicable (not the operator's stdio fishhawk-mcp process, or a run-bound token: the credential store is not read)"`
	Reason              string `json:"reason,omitempty" jsonschema:"on not_applicable: not_local_stdio_process or run_bound_token"`
	Source              string `json:"source,omitempty" jsonschema:"where the bearer came from: env:FISHHAWK_API_TOKEN, stored_login, stored_login_refreshed or mcp_route_request_bearer"`
	Variable            string `json:"variable,omitempty" jsonschema:"FISHHAWK_API_TOKEN when the source is the env rung"`
	ShadowedStoredLogin *bool  `json:"shadowed_stored_login,omitempty" jsonschema:"set only when the source is env and the stored-login presence check answered: true means a stored login exists and the env token wins over it. Absent (never false) when the check did not run or could not read the store"`
	Note                string `json:"note" jsonschema:"the human sentence, naming report.scopes.subject as the subject this bearer acts as"`
	Remediation         string `json:"remediation,omitempty" jsonschema:"on a shadow: how to act as the stored login instead"`
}

// credentialSubjectNote names the subject the bearer resolves to. The subject
// is read from the served report, never derived locally.
func credentialSubjectNote(subject string) string {
	if strings.TrimSpace(subject) == "" {
		return "The subject this bearer acts as is report.scopes.subject; this fishhawkd did not report one."
	}
	return "This bearer acts as " + subject + " (report.scopes.subject, resolved by fishhawkd)."
}

// credentialRung renders the credential rung. In a posture it does not run in
// it returns not_applicable before the presence seam is consulted, so the
// credential store is never read there.
func (r *runResolver) credentialRung(subject string) *credentialSourceRung {
	rung := &credentialSourceRung{Source: r.credentialSource}
	if r.credentialSource == credentialSourceEnv {
		rung.Variable = apiTokenEnv
	}
	if reason := r.hostRungNotApplicableReason(); reason != "" {
		rung.Status = credentialRungNotApplicable
		rung.Reason = reason
		rung.Note = notApplicableNote(reason, "the credential store is not read")
		return rung
	}
	note := credentialSubjectNote(subject)
	switch r.credentialSource {
	case credentialSourceEnv:
		rung.Status = credentialRungOK
		note = "The bearer comes from " + apiTokenEnv + " in this process's environment. " + note
		if r.storedLoginPresent == nil {
			rung.Note = note + " Whether it shadows a stored login was not checked."
			return rung
		}
		present, err := r.storedLoginPresent()
		if err != nil {
			rung.Note = note + " The credential store could not be read, so whether this env token shadows a stored login is undetermined."
			return rung
		}
		rung.ShadowedStoredLogin = &present
		if !present {
			rung.Note = note + " No stored login exists for this backend, so nothing is shadowed."
			return rung
		}
		rung.Status = credentialRungWarn
		rung.Note = note + " A stored login also exists for this backend, and the env token wins over it, so this server does not act as the stored login."
		rung.Remediation = "To act as the stored login, unset " + apiTokenEnv + " in the environment that LAUNCHES fishhawk-mcp (the MCP registration's env block or the launching shell), then reconnect the MCP server (/mcp)."
	case credentialSourceStoredLogin, credentialSourceStoredLoginRefreshed:
		rung.Status = credentialRungOK
		rung.Note = "The bearer is the stored `fishhawk token login` credential for this backend. " + note
	default:
		rung.Status = credentialRungUnknown
		rung.Note = "This server's embedder recorded no credential source. " + note
	}
	return rung
}

// hostRungNotApplicableReason returns why the host-local rungs do not run, or
// "" when they do: off unless Config.LocalHostRungs is set, and off for a
// run-bound bearer whatever the posture.
func (r *runResolver) hostRungNotApplicableReason() string {
	if !r.localHostRungs {
		return hostRungNotLocalStdio
	}
	if r.runBoundToken {
		return hostRungRunBoundToken
	}
	return ""
}

// modelCredentialRung renders the model_credential rung, exec'ing the model
// CLI only in a posture the host-local rungs run in.
func (r *runResolver) modelCredentialRung(ctx context.Context) *modelCredentialRung {
	if reason := r.hostRungNotApplicableReason(); reason != "" {
		return newModelCredentialNotApplicable(reason)
	}
	return modelCredential(ctx)
}

// hostLabelRung is the LOCALLY-computed doctor rung reporting this process's
// host-dispatch host label (#4212). Like runnerCredentialsRung it is a sibling
// of `report`, never inside it: the daemon does not know the label until a
// marker carries it. Unexported for the same export-surface reason.
type hostLabelRung struct {
	Label        string `json:"label" jsonschema:"the sanitised host label the host-dispatch marker sends; empty when nothing resolved (source none)"`
	Source       string `json:"source" jsonschema:"which rung answered, in precedence order: override (FISHHAWK_HOST_LABEL), persisted (the per-machine host-id file), hostname (the volatile os.Hostname fallback), or none"`
	DefaultGroup string `json:"default_group" jsonschema:"the default local concurrency group a host-dispatched implement stage from this process holds: local-implement:<label>, or local-implement:unknown with no label. A spec-named group is repo-scoped, does not carry the label, and is held in addition to this default since #4241. Every host-dispatched agent stage also holds host:<label>:capacity (the host_capacity rung)"`
	Path         string `json:"path,omitempty" jsonschema:"the host-id file path the persisted rung read or created; absent when the override answered or the path could not be resolved"`
	Variable     string `json:"variable" jsonschema:"the override env var: FISHHAWK_HOST_LABEL"`
	Note         string `json:"note" jsonschema:"the human sentence on how the label was resolved, naming the cause on a fallback"`
	Remediation  string `json:"remediation,omitempty" jsonschema:"on source hostname or none: the operator next step, naming FISHHAWK_HOST_LABEL and the host-id path"`
	// The dispatcher check (#5592 C1): this process's label against the host
	// field of the host dispatcher status.json the doctor's ladder reads.
	DispatcherCheck      string `json:"dispatcher_check,omitempty" jsonschema:"this label compared with the host label of the host dispatcher whose status.json this process reads: match (this process and that dispatcher file host-dispatched stages under the same local-implement and host capacity groups), mismatch (they never share a group; warning names both), absent (no status file on the ladder), unreadable (the status file could not be read), stale (the status file is stale: no live dispatcher to compare with), or not_applicable (not the operator's stdio fishhawk-mcp process, or a run-bound token: no status file is read)"`
	DispatcherLabel      string `json:"dispatcher_label,omitempty" jsonschema:"on match or mismatch: the host label in the dispatcher's status.json, bounded (control runes dropped, at most 300 bytes)"`
	DispatcherStatusPath string `json:"dispatcher_status_path,omitempty" jsonschema:"the dispatcher status.json the check read; absent on absent and not_applicable"`
	Warning              string `json:"warning,omitempty" jsonschema:"on mismatch: both default groups, the account caveat (status.json carries no backend or account identity, so first confirm the dispatcher serves the same backend and account) and the remedies"`
}

// host_label dispatcher_check values (#5592 C1).
const (
	hostLabelDispatcherMatch         = "match"
	hostLabelDispatcherMismatch      = "mismatch"
	hostLabelDispatcherAbsent        = "absent"
	hostLabelDispatcherUnreadable    = "unreadable"
	hostLabelDispatcherStale         = "stale"
	hostLabelDispatcherNotApplicable = "not_applicable"
)

// checkHostLabelAgainstDispatcher fills the rung's dispatcher check from one
// ladder read (#5592 C1). The status file carries no backend or account
// identity, so the comparison is against the host dispatcher whose status file
// this process reads, and the warning says to confirm the account first. Only
// the BOUNDED status host reaches output (D3: every string from status.json is
// bounded, as on hostDispatchBudgetRung); the comparison reads the raw host,
// so a difference that bounding would hide still reads mismatch.
func (*runResolver) checkHostLabelAgainstDispatcher(rung *hostLabelRung, res hostLabelResolution, hd doctorHostDispatch) {
	if reason := hd.notApplicable; reason != "" {
		rung.DispatcherCheck = hostLabelDispatcherNotApplicable
		return
	}
	if !hd.found.found {
		rung.DispatcherCheck = hostLabelDispatcherAbsent
		return
	}
	rung.DispatcherStatusPath = boundHostDispatchText(filepath.Join(hd.found.dir, hostDispatchStatusFile))
	if hd.found.readErr != "" {
		rung.DispatcherCheck = hostLabelDispatcherUnreadable
		return
	}
	if hd.found.st.State(hd.now) == hostDispatchStateStale {
		rung.DispatcherCheck = hostLabelDispatcherStale
		return
	}
	dispatcherLabel := boundHostDispatchText(hd.found.st.Host)
	rung.DispatcherLabel = dispatcherLabel
	if defaultGroupKeyFor(hd.found.st.Host) != defaultGroupKeyFor(res.Label) {
		rung.DispatcherCheck = hostLabelDispatcherMismatch
		rung.Warning = fmt.Sprintf("host_label differs from the label of the host dispatcher whose status file this process reads (%s): this process admits host-dispatched stages in %s and %s, that dispatcher in %s and %s, so they never share a concurrency group. The status file carries no backend or account identity: first confirm that dispatcher serves the same backend and account as this process. If it does, set %s in the checkout .env (the stdio shim sources it at its next child spawn; scripts/dev passes it to the dispatcher at the next up or reload), or remove a stale %s from the MCP registration's env, then reconnect (/mcp).",
			rung.DispatcherStatusPath,
			defaultGroupKeyFor(res.Label), capacityGroupKeyFor(res.Label),
			defaultGroupKeyFor(dispatcherLabel), capacityGroupKeyFor(dispatcherLabel),
			hostLabelEnv, hostLabelEnv)
		return
	}
	rung.DispatcherCheck = hostLabelDispatcherMatch
}

// newHostLabelRung renders a resolution as the doctor rung. The volatile rungs
// (hostname, none) carry a remediation: the hostname can change with the
// network and split this machine's local-implement group.
func newHostLabelRung(res hostLabelResolution) *hostLabelRung {
	rung := &hostLabelRung{
		Label:        res.Label,
		Source:       res.Source,
		DefaultGroup: defaultGroupKeyFor(res.Label),
		Path:         res.Path,
		Variable:     hostLabelEnv,
		Note:         res.Note,
	}
	switch res.Source {
	case hostLabelSourceHostname, hostLabelSourceNone:
		where := "the per-machine host-id file"
		if res.Path != "" {
			where = "the host-id file at " + res.Path
		}
		rung.Remediation = "Pin a stable label: export " + hostLabelEnv + "=<label> in the environment that LAUNCHES fishhawk-mcp (or fishhawkd, for the /mcp route) and reconnect the MCP server (/mcp), or fix " + where + " so the persisted rung can answer (a damaged file is never overwritten: delete it to regenerate)."
	}
	return rung
}

// hostCapacityRung is the doctor rung for the host capacity group
// (ADR-094 D4 / #4241, A5 / #5615). Governing is the server's value and
// source, read from GET /v0/host-dispatchers/{host}/capacity for the
// caller's account; it is primary, because since A5 the server admits
// against it and never against the marker's capacity. Capacity and Source
// are this process's own FISHHAWK_HOST_CAPACITY, computed locally.
type hostCapacityRung struct {
	Governing          *hostCapacityGoverningView `json:"governing,omitempty" jsonschema:"the server's governing limits for this host label and the CALLER's account (GET /v0/host-dispatchers/{host}/capacity): what admits host:<label>:capacity. Absent when governing_check is unverified. Runs in another account partition may govern differently"`
	GroupChecks        []doctorHostGroupCheck     `json:"group_checks" jsonschema:"implement, verify, preview-target, other served names and local-only settings, joined by name to governing"`
	GateContainerBound doctorGateContainerBound   `json:"gate_container_bound" jsonschema:"advisory per-container estimate from verified server limits and the operator stdio runtime"`
	GoverningCheck     string                     `json:"governing_check" jsonschema:"match (the sent FISHHAWK_HOST_CAPACITY equals governing.capacity) | mismatch (it differs: every marker from this process earns a capacity_warning) | not_sent (source default or invalid: nothing is sent, so there is nothing to compare; governing is still shown) | unverified (the governing read failed, was refused or timed out: no match is claimed)"`
	GoverningError     string                     `json:"governing_error,omitempty" jsonschema:"on unverified: why the governing read failed, bounded"`
	Warning            string                     `json:"warning,omitempty" jsonschema:"set on group drift, invalid local settings, incomplete evidence, a stale or dropped heartbeat declaration (naming the field, the server's reason and the dispatcher input to fix), a governing verify limit above 1 while this MCP process's environment sets no FISHHAWK_GATE_IMAGE (advisory, ADR-094 A6 item 5), or an unverified read, with the remedy"`
	Capacity           *int                       `json:"capacity,omitempty" jsonschema:"on source env: this process's marker value (not used for admission since A5), the FISHHAWK_HOST_CAPACITY value; on source default: the retained local default 3, which this process does NOT send, declare or have applied (nothing is sent); absent on source invalid. governing.capacity is what admits"`
	Source             string                     `json:"source" jsonschema:"env (FISHHAWK_HOST_CAPACITY is set to an integer in 1..64 and sent on the marker, which the server validates and ignores for admission) | default (unset: this process sends nothing on the marker) | invalid (set to anything else: every host-dispatch marker from this process fails closed before any request, so nothing spawns; governing_check is not_sent and governing is still read)"`
	CapacityGroup      string                     `json:"capacity_group" jsonschema:"the host capacity group key the server files this process's host-dispatched stages under: host:<label>:capacity, or host:unknown:capacity with no label"`
	Variable           string                     `json:"variable" jsonschema:"the env var: FISHHAWK_HOST_CAPACITY"`
	Note               string                     `json:"note" jsonschema:"the governing capacity first (fail-closed error first on invalid capacity), local marker value and group comparisons with sources"`
	Remediation        string                     `json:"remediation,omitempty" jsonschema:"on source invalid: the operator next step, naming FISHHAWK_HOST_CAPACITY and the accepted range"`
	// advises names each variable this rung's warning recommends setting
	// (FISHHAWK_GATE_IMAGE exactly when gateImageWarning fires). Unexported,
	// so never serialized: the deprecated_config rung reads it so the same
	// result never reports an advised variable as deprecated (#5996).
	advises []string
}

// hostCapacityGoverningView is the served governing block, every server
// string bounded with hostdispatcher.BoundText.
type hostCapacityGoverningView struct {
	Capacity                 int                            `json:"capacity" jsonschema:"the limit the server admits host:<label>:capacity at"`
	Source                   string                         `json:"source" jsonschema:"declaration (a fresh heartbeat declaration) | fishhawkd_default (--default-host-capacity) | default (3)"`
	CapacityGroup            string                         `json:"capacity_group" jsonschema:"the governed group key"`
	DeclaringTokenID         string                         `json:"declaring_token_id,omitempty" jsonschema:"the declaring heartbeat's token id, on source declaration"`
	IgnoredDeclaration       *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty" jsonschema:"why the capacity declaration did not govern"`
	ImplementCeiling         *doctorImplementCeiling        `json:"implement_ceiling,omitempty" jsonschema:"verified host ceiling independent of stage spec, absent on incomplete evidence"`
	HostImplementLimit       *int                           `json:"host_implement_limit,omitempty" jsonschema:"a fresh declared host_implement_limit capping local-implement:<label>"`
	Heartbeat                string                         `json:"heartbeat" jsonschema:"fresh | stale | absent | not_configured"`
	LastHeartbeatAt          *time.Time                     `json:"last_heartbeat_at,omitempty" jsonschema:"the heartbeat row's fishhawkd receive time"`
	DroppedDeclaration       string                         `json:"dropped_declaration,omitempty" jsonschema:"the last heartbeat's dropped declaration field"`
	DroppedDeclarationReason string                         `json:"dropped_declaration_reason,omitempty" jsonschema:"the server's reason for the dropped declaration"`
	HostGroups               []hostGroupGoverningView       `json:"host_groups,omitempty" jsonschema:"every other host group's governing limit (ADR-094 A6): verify (local-verify:<label>, which merge-candidate verify passes and specialist jobs hold), preview-target, then each other name in the fresh or stale declaration or fishhawkd's default, in the server's order; at most 34 entries are kept"`
	// Include unverified names for group_checks without claiming served values.
	names []string
}

// hostGroupGoverningView is one served kind=host_group entry, every string
// bounded with hostdispatcher.BoundText.
type hostGroupGoverningView struct {
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty" jsonschema:"stale or dropped declaration"`
	Name               string                         `json:"name" jsonschema:"the host_group_limits name: verify, preview-target or <n>"`
	Group              string                         `json:"group" jsonschema:"the governed group key: local-verify:<label>, host:<label>:preview-target or host:<label>:<n>"`
	Limit              int                            `json:"limit" jsonschema:"the limit the server admits the group at"`
	Source             string                         `json:"source" jsonschema:"declaration (the dispatcher's fresh host_group_limits, from its FISHHAWK_HOST_GROUP_LIMITS) | fishhawkd_default (--default-host-group-limit) | default (the built-in 1)"`
}

// maxGoverningHostGroups bounds governing.host_groups: verify and
// preview-target plus at most MaxHostGroupLimits names from each of the
// declaration and the fishhawkd default, the most a server can list.
const maxGoverningHostGroups = 2 + 2*hostdispatcher.MaxHostGroupLimits

// The env vars the host-group warnings name. gateImageEnv is read from THIS
// MCP process's environment only (ADR-094 A6 item 5): the doctor cannot see
// a repository's gate_container or the runner's environment, so its warning
// is advisory. hostGroupLimitsEnv is the dispatcher's host_group_limits
// input (ADR-104 A4).
const (
	gateImageEnv       = "FISHHAWK_GATE_IMAGE"
	hostGroupLimitsEnv = "FISHHAWK_HOST_GROUP_LIMITS"
)

// governing_check values.
const (
	governingCheckMatch      = "match"
	governingCheckMismatch   = "mismatch"
	governingCheckNotSent    = "not_sent"
	governingCheckUnverified = "unverified"
)

// accountResidual is the R4 clause every governed note and warning carries.
const accountResidual = "the value is for this caller's account, and runs in another account partition may govern differently"

// newHostCapacityRung renders a capacity resolution for label as the
// rung's local half. Only source invalid carries a remediation.
func newHostCapacityRung(res hostCapacityResolution, err error, label string) *hostCapacityRung {
	group := capacityGroupKeyFor(label)
	rung := &hostCapacityRung{
		Source:        res.Source,
		CapacityGroup: group,
		Variable:      hostCapacityEnv,
	}
	if err != nil {
		rung.Source = hostCapacitySourceInvalid
		rung.Note = fmt.Sprintf("%v. Every host-dispatch marker from this process fails closed before any request, so no stage is marked and nothing spawns.", err)
		rung.Remediation = fmt.Sprintf("Set %s to an integer in 1..%d, or unset it for the default %d, in the environment that LAUNCHES fishhawk-mcp (or fishhawkd, for the /mcp route), then restart that process and reconnect the MCP server (/mcp).", hostCapacityEnv, maxHostCapacity, defaultHostCapacity)
		return rung
	}
	n := res.Capacity
	rung.Capacity = &n
	switch res.Source {
	case hostCapacitySourceEnv:
		rung.Note = fmt.Sprintf("%s=%d is this process's marker value (not used for admission since A5): every host-dispatch marker from this process sends capacity %d, which the server validates and ignores, sizing %s from the governing value instead.", hostCapacityEnv, n, n, group)
	default:
		rung.Note = fmt.Sprintf("%s is unset, so this process sends NOTHING on the marker. The %d shown in capacity is only the retained local default: not a value this process declares or the server applies.", hostCapacityEnv, defaultHostCapacity)
	}
	return rung
}

// hostCapacityRung is the doctor's host_capacity rung for label, with the
// governing read bounded by governingReadTimeout.
func (r *runResolver) hostCapacityRung(ctx context.Context, label string) *hostCapacityRung {
	return r.hostCapacityRungWithin(ctx, label, governingReadTimeout)
}

// hostCapacityRungWithin is hostCapacityRung with an injectable read bound.
func (r *runResolver) hostCapacityRungWithin(ctx context.Context, label string, bound time.Duration) *hostCapacityRung {
	res, resErr := r.api.hostCapacityResolution()
	rung := newHostCapacityRung(res, resErr, label)
	readCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	gov, readErr := r.api.hostCapacityGoverning(readCtx, label)
	// hostDispatchEnv is the nil-safe getenv seam (os.Getenv when unset).
	gateImageSet := strings.TrimSpace(r.hostDispatchEnv(gateImageEnv)) != ""
	applyGoverningHostCapacity(rung, res, gov, readErr, gateImageSet)
	reason := r.hostRungNotApplicableReason()
	rung.compareHostGroups(r.lookupEnv, reason)
	rung.GateContainerBound = r.doctorGateBound(ctx, rung.Governing, reason)
	return rung
}

// applyGoverningHostCapacity folds the governing read into rung: the served
// value is primary, governing_check compares a SENT capacity only (the
// marker warns only on a sent value), and a dropped declaration warns
// independently. A failed, refused or hung read is unverified, never a
// claimed match, and claims no host-group value. gateImageSet reports
// whether this MCP process's environment sets FISHHAWK_GATE_IMAGE: a
// governing verify limit above 1 without it warns (ADR-094 A6 item 5).
func applyGoverningHostCapacity(rung *hostCapacityRung, res hostCapacityResolution, gov *hostGoverningLimits, readErr error, gateImageSet bool) {
	local := rung.Note
	capEntry, ok := gov.capacityGroup()
	if ok && !capEntry.validFor(rung.CapacityGroup) {
		readErr = errors.New("invalid governing capacity group for this host")
	}
	if readErr != nil || !ok {
		rung.GoverningCheck = governingCheckUnverified
		if readErr != nil {
			rung.GoverningError = hostdispatcher.BoundText(readErr.Error())
		} else {
			rung.GoverningError = "the server's answer carried no kind=capacity group"
		}
		rung.Warning = "The governing host capacity could not be read, so this rung does not claim a match: " + governingReadRemedy(readErr)
		rung.Note = leadNote(rung, "The governing value could not be read.", local)
		return
	}
	view := &hostCapacityGoverningView{
		Capacity:                 capEntry.Limit,
		Source:                   hostdispatcher.BoundText(capEntry.Source),
		CapacityGroup:            hostdispatcher.BoundText(capEntry.Group),
		DeclaringTokenID:         hostdispatcher.BoundText(capEntry.DeclaringTokenID),
		IgnoredDeclaration:       capEntry.ignored(),
		ImplementCeiling:         gov.implementCeiling(),
		Heartbeat:                hostdispatcher.BoundText(gov.Heartbeat),
		LastHeartbeatAt:          gov.LastHeartbeatAt,
		DroppedDeclaration:       hostdispatcher.BoundText(gov.DroppedDeclaration),
		DroppedDeclarationReason: hostdispatcher.BoundText(gov.DroppedDeclarationReason),
	}
	view.names, view.HostGroups = gov.namedGroups()
	if n := gov.HostImplementLimit; n != nil && *n > 0 && *n <= maxHostCapacity && (gov.ImplementCeilingConfigured == nil || view.ImplementCeiling != nil) {
		view.HostImplementLimit = n
	}
	rung.Governing = view
	requested, sent := res.declared()
	governing := capEntry.Limit
	var warnings []string
	switch {
	case !sent:
		rung.GoverningCheck = governingCheckNotSent
	case requested == governing:
		rung.GoverningCheck = governingCheckMatch
	default:
		rung.GoverningCheck = governingCheckMismatch
		warnings = append(warnings, fmt.Sprintf("%s=%d here differs from the governing %d (source %s) for %s, so every host-dispatch marker from this process earns a capacity_warning. %s Note %s.",
			hostCapacityEnv, requested, governing, view.Source, view.CapacityGroup, mismatchRemedy(view.Source, governing), accountResidual))
	}
	if view.DroppedDeclaration != "" {
		reason := view.DroppedDeclarationReason
		warnings = append(warnings, fmt.Sprintf("The host dispatcher's last heartbeat dropped its declaration (%s): %s. No declared limit governs: host_capacity, host_implement_limit and host_group_limits all fall back. Implement has only the fishhawkd default or no host ceiling. Please fix the dispatcher's %s and restart it.",
			view.DroppedDeclaration, reason, droppedDeclarationInput(view.DroppedDeclaration)))
	}
	if view.Heartbeat == "stale" {
		when := ""
		if view.LastHeartbeatAt != nil {
			when = " received " + view.LastHeartbeatAt.Format(time.RFC3339)
		}
		warnings = append(warnings, "The dispatcher heartbeat"+when+" is stale. Check the dispatcher and its clock. "+accountResidual+".")
	}
	if w := gateImageWarning(view, gateImageSet); w != "" {
		warnings = append(warnings, w)
		rung.advises = append(rung.advises, gateImageEnv)
	}
	rung.Warning = strings.Join(warnings, " ")
	rung.Note = leadNote(rung, fmt.Sprintf("The server admits %s at %d (source %s)%s; %s.", view.CapacityGroup, governing, view.Source, ignoredClause(view.IgnoredDeclaration), accountResidual), local)
}

// governingHostGroupViews bounds the served kind=host_group entries: at
// most maxGoverningHostGroups, every string through BoundText.
func governingHostGroupViews(groups []hostGoverningGroup) []hostGroupGoverningView {
	if len(groups) > maxGoverningHostGroups {
		groups = groups[:maxGoverningHostGroups]
	}
	var out []hostGroupGoverningView
	for _, g := range groups {
		out = append(out, hostGroupGoverningView{
			IgnoredDeclaration: g.ignored(),
			Name:               hostdispatcher.BoundText(g.Name),
			Group:              hostdispatcher.BoundText(g.Group),
			Limit:              g.Limit,
			Source:             hostdispatcher.BoundText(g.Source),
		})
	}
	return out
}

// droppedDeclarationInput names the dispatcher input that produced a
// dropped declaration field (approval condition F3): FISHHAWK_HOST_CAPACITY
// for host_capacity, FISHHAWK_HOST_IMPLEMENT_LIMIT for host_implement_limit,
// FISHHAWK_HOST_GROUP_LIMITS for host_group_limits and
// host_group_limits.<key>, and all three for anything else.
func droppedDeclarationInput(field string) string {
	switch {
	case field == hostdispatcher.DeclarationFieldHostCapacity:
		return hostCapacityEnv
	case field == hostdispatcher.DeclarationFieldHostImplementLimit:
		return hostImplementLimitEnv
	case field == hostdispatcher.DeclarationFieldHostGroupLimits,
		strings.HasPrefix(field, hostdispatcher.DeclarationFieldHostGroupLimits+"."):
		return hostGroupLimitsEnv
	}
	return hostCapacityEnv + " / " + hostImplementLimitEnv + " / " + hostGroupLimitsEnv
}

// gateImageWarning is ADR-094 A6 item 5's advisory: the governing verify
// limit is above 1 and this MCP process's environment sets no
// FISHHAWK_GATE_IMAGE. It returns "" when the server listed no verify entry,
// the limit is 1 or less, or a gate image is set.
func gateImageWarning(view *hostCapacityGoverningView, gateImageSet bool) string {
	if gateImageSet {
		return ""
	}
	for _, g := range view.HostGroups {
		if g.Name != governingHostGroupVerify {
			continue
		}
		if g.Limit <= 1 {
			return ""
		}
		return fmt.Sprintf("The governing verify limit is %d (source %s), so up to %d merge-candidate verify gates and specialist jobs may run at once on %s, but %s is unset in this MCP process's environment. Advisory: the doctor cannot see a repository's gate_container or the runner's environment; a limit above 1 is the host operator's statement that that many gates fit, so set %s where the runner runs (container-isolated gates) or lower verify in the dispatcher's %s or fishhawkd's --default-host-group-limit.",
			g.Limit, g.Source, g.Limit, g.Group, gateImageEnv, gateImageEnv, hostGroupLimitsEnv)
	}
	return ""
}

// leadNote orders the note: the governing sentence first, except on source
// invalid, where the fail-closed note and its remediation lead.
func leadNote(rung *hostCapacityRung, governing, local string) string {
	if rung.Source == hostCapacitySourceInvalid {
		return local + " " + governing
	}
	return governing + " " + local
}

// governingReadRemedy names the remedy for a failed governing read by cause.
func governingReadRemedy(err error) string {
	var ae *apiError
	switch {
	case err == nil:
		return "the server answered no kind=capacity group; upgrade this MCP server or fishhawkd so they agree on the read's shape."
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("the backend did not answer within %s (slow or hung); check fishhawkd's health and retry.", governingReadTimeout)
	case errors.As(err, &ae) && ae.StatusCode == http.StatusForbidden && (ae.Code == "run_token_forbidden" || ae.Code == "insufficient_scope"):
		return "GET /v0/host-dispatchers/{host}/capacity needs a non-run-bound token holding read:audit, or a session; a run-bound or scope-limited bearer cannot read it."
	case errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound:
		return "this fishhawkd predates the governing read (#5615); upgrade fishhawkd."
	default:
		return "check FISHHAWK_BACKEND_URL and that fishhawkd is reachable."
	}
}

// mismatchRemedy is the source-keyed remedy for a mismatch.
func mismatchRemedy(source string, governing int) string {
	if source == "declaration" {
		return fmt.Sprintf("Unset %s here or set it to the dispatcher's declared %d.", hostCapacityEnv, governing)
	}
	return fmt.Sprintf("No fresh declaration governs, so fix the host dispatcher's heartbeat (its %s) or fishhawkd's --default-host-capacity; or unset %s here.", hostCapacityEnv, hostCapacityEnv)
}

// gitLabRunnerPushCredentialEnv is the env var the RUNNER reads its GitLab
// push / MR-open credential from (E45.82 / #3617). It is DUPLICATED here on
// purpose: the runner and backend are separate Go modules with no import edge,
// so the literal already has independent copies in
// runner/cmd/fishhawk-runner/main.go, runner/cmd/fishhawk-runner/gateenv.go,
// runner/internal/agentenv, runner/internal/acceptenv and
// cli/cmd/fishhawk/doctor_verify.go. Each side's tests assert the literal, so a
// rename in one module reddens the other rather than silently decoupling this
// rung from the runner it describes.
//
// Note the near-identical daemon-side name: FISHHAWKD_GITLAB_TOKEN (trailing
// D) is fishhawkd's own REST credential and is what the `app` rung already
// covers. This rung is about the OTHER one.
const gitLabRunnerPushCredentialEnv = "FISHHAWK_GITLAB_TOKEN"

// runnerCredentials rung statuses.
const (
	runnerCredentialPresent       = "present"
	runnerCredentialMissing       = "missing"
	runnerCredentialNotApplicable = "not_applicable"
	runnerCredentialUnknown       = "unknown"
)

// runnerCredentialsScope is the FIXED sentence every report carries. It states
// exactly what the rung observed and, just as importantly, the two things it
// does NOT claim: the token's validity/scope, and anything at all about a
// gitlab_ci runner (binding condition 2 — this process cannot read a CI/CD
// variable on the GitLab instance).
const runnerCredentialsScope = "This rung reads the fishhawk-mcp process's OWN environment, which a LOCAL runner spawned by fishhawk_run_stage / fishhawk_dispatch_stage / fishhawk_drive_run / fishhawk_run_children inherits verbatim (append(os.Environ(), ...)). It reports PRESENCE only — never the value, never the token's validity or scope. It describes the MCP server's spawning environment ONLY (local runner) and does NOT apply to a gitlab_ci runner, whose credential is a CI/CD variable on the GitLab instance that this process cannot see."

// runnerCredentialsRung is the LOCALLY-computed doctor rung answering the
// second of a GitLab run's two credentials (E45.82 / #3617): fishhawkd's own
// FISHHAWKD_GITLAB_TOKEN is covered by the `app` rung, but the RUNNER's
// FISHHAWK_GITLAB_TOKEN was covered by nothing — so a registration that omitted
// it produced a run that planned and implemented correctly and then failed at
// the push, after a complete paid agent pass.
//
// The daemon genuinely cannot answer this: the runner's spawning environment is
// not its own. But the MCP SERVER is that environment on the local channel, so
// the rung reports a fact it actually holds instead of "cannot determine".
//
// Unexported deliberately, like onboardingTraceStore and
// onboardingGitLabRegistration: export_surface_test.go pins the package's
// exported-name baseline, and jsonschema reflection reaches this type through
// the exported DoctorOutput.
type runnerCredentialsRung struct {
	Status      string `json:"status" jsonschema:"present (the variable is set in this process's environment), missing (gitlab forge and the variable is absent or whitespace-only), not_applicable (a github-family report: the runner mints from the App installation broker), or unknown (the report named no forge family, so applicability could not be decided)"`
	Variable    string `json:"variable" jsonschema:"the env var this rung reports on: FISHHAWK_GITLAB_TOKEN, the RUNNER's push/MR-open credential - note the near-identical FISHHAWKD_GITLAB_TOKEN (trailing D) is the DAEMON's REST credential, a different variable covered by the app rung"`
	Forge       string `json:"forge,omitempty" jsonschema:"the forge family this verdict was computed for, echoed from the report; empty when the report named none"`
	Scope       string `json:"scope" jsonschema:"the fixed sentence bounding this rung's claim: whose environment was read, that it is PRESENCE only, and that it says nothing about a gitlab_ci runner"`
	Note        string `json:"note,omitempty" jsonschema:"the human sentence for the not_applicable and unknown verdicts, and the consequence sentence on missing"`
	Remediation string `json:"remediation,omitempty" jsonschema:"on status missing: the operator next step, naming where the variable must live (the environment that launches fishhawk-mcp)"`
}

// runnerCredentials computes the rung from the report's own forge family and
// the injected env seam. Four branches, one per status; a nil getenv is
// tolerated (treated as unset) so no test or embedding path panics — but
// NewServer wires os.Getenv, so the nil fallback never fires in production.
func runnerCredentials(forgeFamily string, getenv func(string) string) *runnerCredentialsRung {
	rung := &runnerCredentialsRung{
		Variable: gitLabRunnerPushCredentialEnv,
		Forge:    strings.TrimSpace(forgeFamily),
		Scope:    runnerCredentialsScope,
	}
	switch rung.Forge {
	case "gitlab":
		value := ""
		if getenv != nil {
			value = getenv(gitLabRunnerPushCredentialEnv)
		}
		if strings.TrimSpace(value) == "" {
			rung.Status = runnerCredentialMissing
			rung.Note = "A gitlab run needs TWO credentials: fishhawkd's FISHHAWKD_GITLAB_TOKEN (the app rung above) and the RUNNER's " + gitLabRunnerPushCredentialEnv + ". This one is absent here, so a local runner spawned from this process would refuse the implement stage at prompt-fetch time (runner_failed, reason gitlab_push_credential_missing) — or, on a runner that predates that refusal, fail at the push after a complete paid agent pass."
			rung.Remediation = "Export " + gitLabRunnerPushCredentialEnv + " (a GitLab access token with `api` scope) in the environment that LAUNCHES fishhawk-mcp — an MCP registration that omits it is the common cause: `claude mcp add fishhawk <cmd> -e " + gitLabRunnerPushCredentialEnv + "=<token>` — then reconnect the MCP server (/mcp) so the new environment takes effect."
			return rung
		}
		rung.Status = runnerCredentialPresent
		rung.Note = "The variable is set in this process's environment, so a local runner spawned from here inherits it. Presence is not validity: this rung never reads the value, so an expired, revoked or wrong-scope token still reports present."
		return rung
	case "github":
		rung.Status = runnerCredentialNotApplicable
		rung.Note = "A github-family run mints its push credential from the GitHub App installation broker (with the local `gh` CLI token as the fallback), so no runner-held env credential applies."
		return rung
	default:
		rung.Status = runnerCredentialUnknown
		rung.Note = "The readiness report named no forge family (an older fishhawkd serves no `forge` key), so whether a runner-held GitLab credential applies could not be decided. This is NOT a finding that the credential is missing."
		return rung
	}
}

// InitInput is the fishhawk_init tool's input schema (E29.6 / #1506). Preset
// selects the autonomy tier; it defaults to "medium" (the recommended default)
// when omitted. Shape selects the repository shape; it defaults to "app" when
// omitted, and is chosen explicitly — never inferred from the working
// directory.
//
// Forge, ProjectOwner, ProjectNumber and GitLabProject (E74.3 / #3718) select
// the work-management provider connection, mirroring the CLI's
// --gitlab-project / --project-owner / --project-number flags: the MCP tool
// cannot read the caller's git origin, so the caller supplies what the CLI
// would have detected.
type InitInput struct {
	Preset        string `json:"preset,omitempty" jsonschema:"workflow autonomy preset: one of low, medium, high; defaults to medium when omitted"`
	Shape         string `json:"shape,omitempty" jsonschema:"repository shape: app (a repository with a test entrypoint) or config-only (a config- or docs-only repository with none, dropping the verify block and tests_added_or_updated and raising max_files_changed); defaults to app when omitted"`
	Forge         string `json:"forge,omitempty" jsonschema:"work-management provider family: github (GitHub Projects) or gitlab; defaults to gitlab when gitlab_project is set, otherwise github"`
	ProjectOwner  string `json:"project_owner,omitempty" jsonschema:"github only: the GitHub Projects owner login (the repo owner), at most 39 letters, digits or hyphens; omitted leaves the project block commented with a fill-me-in marker"`
	ProjectNumber int    `json:"project_number,omitempty" jsonschema:"github only: the GitHub Projects number (the integer in the Project URL); omitted leaves the project block commented with a fill-me-in marker"`
	GitLabProject string `json:"gitlab_project,omitempty" jsonschema:"gitlab only: the namespaced project path filed issues land in (group/project, over letters, digits, '.', '_' and '-'); omitted means the repository's own path"`
}

// InitOutput carries the scaffold file set. The conversational agent writes
// each document to its target path in the target repo — fishhawk_init itself
// writes no file. Since E74.3 / #3718 the set is the same FOUR documents the
// CLI `fishhawk init` writes: the workflow spec plus the charter skeleton,
// operator overlay and work-management config rendered by
// backend/internal/scaffold (the byte-mirror of cli/internal/scaffold). Files
// repeats all four keyed by repo-relative path so a client indexes on one
// stable shape. The spec delta options and the AGENTS.md/CLAUDE.md bridge
// remain CLI-only (the delta-applying generator lives only in
// cli/internal/spec).
type InitOutput struct {
	Preset             string            `json:"preset" jsonschema:"the resolved preset (echoes the default when the input was omitted)"`
	Shape              string            `json:"shape" jsonschema:"the resolved repository shape (echoes app when the input was omitted)"`
	Forge              string            `json:"forge" jsonschema:"the resolved work-management provider family: github or gitlab"`
	WorkflowYAML       string            `json:"workflow_yaml" jsonschema:"the canonical workflow-v2 preset spec bytes to write to the repo"`
	TargetPath         string            `json:"target_path" jsonschema:"the repo-relative path workflow_yaml should be committed to (.fishhawk/workflows.yaml)"`
	CharterMD          string            `json:"charter_md" jsonschema:"the human-authored charter SKELETON: section structure and stable rubric ids, every body a fill-me-in marker; write it only when charter_path does not exist"`
	CharterPath        string            `json:"charter_path" jsonschema:"the repo-relative path charter_md targets (.fishhawk/charter.md)"`
	OperatorYAML       string            `json:"operator_yaml" jsonschema:"the thin operator role overlay (knob preset, fill-me-in conventions, work-management pointer)"`
	OperatorPath       string            `json:"operator_path" jsonschema:"the repo-relative path operator_yaml targets (.fishhawk/operator.yaml)"`
	WorkManagementYAML string            `json:"work_management_yaml" jsonschema:"the complete work-management config for the resolved provider, including the charter block the grooming gate requires"`
	WorkManagementPath string            `json:"work_management_path" jsonschema:"the repo-relative path work_management_yaml targets (.fishhawk/work-management.yaml)"`
	Files              map[string]string `json:"files" jsonschema:"all four documents keyed by repo-relative target path"`
	Incomplete         []string          `json:"incomplete,omitempty" jsonschema:"work-management fields left for the operator to fill (project.owner, project.number): the project block is written commented and grooming/filing fail closed until it is filled"`
	NextStep           string            `json:"next_step" jsonschema:"what to do with the scaffold next: write each file only where absent, fill the human-authored charter, then validate the spec with fishhawk_validate BEFORE committing (E45.65 / #3579, E74.3 / #3718)"`
}

// initNextStep is the fixed next_step sentence fishhawk_init returns (E45.65 /
// #3579). It points the agent at fishhawk_validate for the pre-commit check
// and says why fishhawk_doctor cannot stand in for it: the doctor's spec rung
// reads the DEFAULT BRANCH, so re-running it against an uncommitted file is
// the dead loop the issue reported.
//
// Since E74.3 / #3718 it also carries the charter rule: the charter is
// HUMAN-AUTHORED, so the agent writes the skeleton, the human fills it, and an
// existing charter is never overwritten — the MCP counterpart of the CLI
// writer having no force parameter at all.
const initNextStep = "Write each of the four files in files to its path in the checkout ONLY where that path does not already exist — never overwrite an existing file, and NEVER overwrite an existing .fishhawk/charter.md under any circumstance. The charter is human-authored: write the skeleton, then have the human FILL every fill-me-in marker (north star, current phase, non-goals, every rubric line); do not draft its direction text yourself. If incomplete is non-empty, fill those fields in the work-management file's commented project block. Then call fishhawk_validate (working_dir = the checkout, or workflow_spec = these bytes) and fix any diagnostics until valid:true BEFORE committing. Do not re-run fishhawk_doctor to confirm the file: its spec rung reads the DEFAULT BRANCH and stays unavailable until the spec is merged."

// registerDoctor wires the fishhawk_doctor tool (E29.6 / #1506): the in-band
// counterpart to the CLI `fishhawk doctor` (E29.4/E29.5). It wraps
// GET /v0/onboarding/readiness so a connecting Claude Code agent can drive a
// conversational "help me onboard a repo" flow — one onboarding engine, another
// frontend. Read-only per ADR-021. Five checks since #3161, the fifth being the
// merge-gate reconciliation of the published check against the forge — and
// forge-family-aware since E45.43 / #3348 (the GitHub-shaped merge_gate is
// omitted on GitLab by design; since E45.66 / #3580 the fifth check on GitLab
// is the GitLab-shaped gitlab_merge_gate rung, and since E45.68 / #3582 GitLab
// carries a sixth, gitlab_registration). Since E45.75 / #3600 both families
// also carry the deployment-scoped trace_store rung, since E45.90 / #3625 the
// deployment-scoped review_grounding rung, and since E45.94 / #3646 the
// HYBRID-scoped work_item_provider rung (a repo-resolved provider id compared
// against a deployment-registered set).
func registerDoctor(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_doctor",
		Description: strings.TrimSpace(`
Use this when onboarding a repository to Fishhawk and you need its first-run
readiness before starting a run — the in-band counterpart to the CLI
` + "`fishhawk doctor`" + ` (E29.4/E29.6). It wraps GET /v0/onboarding/readiness and
returns five server-side-only checks the first feature_change run needs on
GitHub and six on GitLab (the fifth on GitLab being gitlab_merge_gate and the
sixth gitlab_registration — see merge_gate, gitlab_merge_gate and
gitlab_registration below), plus on both families the deployment-scoped
trace_store and review_grounding rungs and the hybrid-scoped
work_item_provider rung (see below):

  - app     — is the Fishhawk-specific authorization a run needs in place? On
              GitHub: is the GitHub App installed on the target repo
              (installation_id when it is, a reason when it is not). On
              GitLab there is no App: installed is true ONLY when a gitlab
              installation is registered for EXACTLY this project path
              (fishhawkd installation register — the authorization
              POST /v0/runs checks) AND the project resolves with the
              deployment GitLab credential; note says so. The weaker fact is
              its own field: resolvable (gitlab only; absent when the gitlab
              forge is unconfigured, i.e. never read). A resolvable but
              unregistered project reports installed:false with a reason
              pointing at gitlab_registration.remediation; a not-visible
              project reports resolvable:false with a reason naming the
              credential.
  - spec    — the committed .fishhawk/workflows.yaml fetch + parse + validate
              state (source fetched|unavailable, valid, error, note). Only
              meaningful once the app is installed (on GitLab: once the
              project RESOLVED — the spec and gitlab_merge_gate cascades key
              on resolvable, not on registration, so an unregistered project
              still gets its spec read).
  - reviewers — per spec-declared reviewer availability on THIS deployment
              (available, plus a missing_hint naming the env var to set when a
              provider cannot be resolved). Each also carries the model-id
              honesty fields: model_status (verified | rejected | unverifiable),
              model_hint (did-you-mean on a rejection, the verbatim-to-vendor
              warning when unverifiable, or the unpriced $0 note), and priced
              (whether the pricing table knows the model family; computed from
              the resolved deployment default when the spec omits the model,
              absent only when the resolved model id is unavailable, false flags
              usage booked at $0). Empty when the spec is unavailable or invalid.
  - scopes  — whether the caller token holds the run-driving scope subset
              (adequate, required[], missing[]); a cookie-session caller
              bypasses scope enforcement and is adequate by construction.
  - merge_gate — a FORGE-CONFIG read (#3161): does the repo's protection on its
              REAL default branch actually REQUIRE the fishhawk_audit_complete
              Check Run Fishhawk publishes? status is required | not_required |
              unknown. Read it FAIL-CLOSED: "unknown" means the question could
              NOT be settled — no installation, a 403 from a missing
              ` + "`administration: read`" + ` scope, a rulesets endpoint that 404s, a
              ref_name condition this version cannot evaluate, or a transport
              error — and reason names which. An unknown is NOT evidence the
              check is unrequired. When required, sources[] names each surface
              that requires it with its OWN bypass posture; bypassable is true
              only when EVERY requiring source can be bypassed, since a merger
              has to get past all of them. The key is OMITTED ENTIRELY against
              an older fishhawkd that does not serve it — that absence means
              this backend cannot answer, which is NOT the same claim as
              status unknown, and merge_gate is never emitted with an empty
              status. The key is ALSO OMITTED on a GitLab-family report, by
              design: branch protection and rulesets are GitHub-only surfaces
              the backend never reads there, so its absence on GitLab is
              deliberate, not a stale backend — GitLab gets the SEPARATE
              gitlab_merge_gate rung instead.
  - gitlab_merge_gate — GitLab only (E45.66): the GitLab-shaped sibling of
              merge_gate, under its OWN key because it answers a DIFFERENT
              question. GitLab has no per-context required status check, so
              nothing can say whether a named check gates the merge; this rung
              answers what GitLab CAN answer — is the project's REAL default
              branch protected (protected, matched_rules naming EVERY exact or
              wildcard rule that covers it, push/merge access levels as the
              effective union across those rules, allow_force_push) and does
              the project require a successful head pipeline to merge
              (pipeline_must_succeed, plus the informational
              allow_skipped_pipeline and discussions_must_be_resolved).
              status is pipeline_gated | not_pipeline_gated | unknown. Read it
              FAIL-CLOSED exactly like merge_gate: "unknown" means the question
              could NOT be settled — no gitlab forge, project not visible, an
              adapter without protected-branch reads, an unresolved default
              branch, a 403 (the protected_branches API needs at least the
              Maintainer role), a transport error — and reason names which;
              every signal that was never read is ABSENT, never false. The
              rule-derived signals (allow_force_push, push/merge access levels)
              are ALSO absent on an authoritative UNPROTECTED read (no rule
              matched): an unprotected GitLab branch permits force pushes to
              anyone with push access, so allow_force_push is never rendered
              false to mean blocked.
              not_pipeline_gated is a positive finding whose detail names what
              is off (unprotected default branch and/or pipeline not required)
              and remediation names the GitLab settings to change. It is NOT a
              statement that the fishhawk_audit_complete commit status
              individually gates the merge — note says so on every report —
              and approval rules are not read; confirm those by hand. The key
              is OMITTED on a github-family report and against an older
              fishhawkd; absence means no claim, not status unknown.
  - gitlab_registration — GitLab only (E45.68): is an installations row
              registered for EXACTLY this project path? This is the check
              POST /v0/runs performs — through the same registry seam and the
              same exact-path rule — and refuses 422
              gitlab_project_not_registered on, so status registered means a
              run for this path will pass that check. status is registered |
              not_registered | unknown. not_registered is a POSITIVE finding
              (no row, or an ambiguous double registration); read unknown
              FAIL-CLOSED — the registry could NOT answer, either
              registry_unwired (no installation registry / no database on
              this deployment) or registry_lookup_failed, and reason names
              which; unknown is NOT evidence the project is unregistered.
              When registered, installation_ref is the registered
              gitlab:<project_id> (the project a run would act on) and
              resolved_ref the id the path resolved to with the deployment
              credential; ref_matches compares them and is set ONLY when both
              are known — false means the registration is bound to a
              DIFFERENT project than the path resolves to (detail names both
              refs), which a run would silently act on. remediation is a
              copy-pasteable fishhawkd installation register command carrying
              the REAL resolved project id when the path resolved — a human
              action on the fishhawkd host, never performed by an agent. The
              rung does NOT check the account_key binding the webhook
              receiver additionally enforces (note says so). The key is
              OMITTED on a github-family report and against an older
              fishhawkd; absence means no claim, not status unknown.
  - trace_store — DEPLOYMENT-scoped, both families (E45.75): will this
              fishhawkd accept a run's trace bundle, or will POST
              /v0/runs/{id}/trace respond 503 AFTER the agent has run and been
              billed? kind is s3 (durable S3/RustFS) | memory (the
              --dev-fixtures in-memory store: configured but EPHEMERAL, lost on
              restart) | none (configured:false; remediation names
              FISHHAWKD_S3_BUCKET and make s3-init) | other (a non-S3,
              non-memory store, no durability claim). It is a fact about the
              deployment, not the repo, so it NEVER cascades: a not-installed
              repo or an unavailable spec still carries it. The key is ABSENT
              only against an older fishhawkd; absence means the backend
              cannot answer, which is NOT the same claim as configured:false.
  - review_grounding — DEPLOYMENT-scoped, both families (E45.90): does this
              fishhawkd ground its plan- and implement-review agents against an
              exported read-only source tree at the reviewed commit, or leave
              them DIFF-ONLY? enabled:false is the SUPPORTED DEFAULT, not a
              defect — grounding ships DORMANT behind FISHHAWKD_REVIEW_GROUNDING
              — so report it as an opt-in posture, never as a misconfiguration.
              When it is off, a reviewer that cannot settle a diff-invisible
              question downgrades it to UNTRACED / UNESTABLISHED and calibrates
              the severity DOWN, which is why an operator seeing such findings
              wants to know the switch exists. adapters[] states the read bound
              a GROUNDED reviewer runs under, PER ADAPTER, and renders in BOTH
              postures because it is what an operator deciding whether to opt in
              needs. The two bounds are NOT equivalent and must never be
              collapsed into one word: codex is bound=confined (a synthesized
              confined permission profile — an OS-level deny-by-default
              allowlist; an out-of-tree read returns EPERM), claude is
              bound=blocklist (a bounded --disallowed-tools deny-rule list over
              credential roots, enforced at the TOOL layer: defence-in-depth,
              NOT confinement). The table is a STATIC restatement of the shipped
              posture, never a live probe of the adapter argv. It is a fact
              about the deployment, not the repo, so it NEVER cascades: a
              not-installed repo or an unavailable spec still carries it. The
              key is ABSENT only against an older fishhawkd; absence means the
              backend cannot answer, which is NOT the same claim as
              enabled:false.
  - work_item_provider — HYBRID-scoped, both families (E45.94): can this
              deployment file work items for this repo AT ALL? It answers the
              two facts a 501 provider_unimplemented already prints, but
              AHEAD of the call: provider is the work-item provider id the
              REPO's .fishhawk/work-management.yaml conventions resolve to (a
              REPO fact), registered[] is the provider set wired on THIS
              deployment at startup (a DEPLOYMENT fact), and status is their
              INTERSECTION: registered | unregistered | unknown.
              status=unregistered is a FAILURE, not data — report it as one:
              fishhawk_start_campaign, fishhawk_file_issue and the whole
              backlog-grooming loop respond 501 provider_unimplemented on
              this deployment, so do NOT start a campaign before it is fixed.
              missing_hint names the resolved provider's REAL startup env
              vars plus the restart requirement (registration is a STARTUP
              fact: a credential set after boot changes nothing until
              fishhawkd restarts), or — when registered[] is EMPTY, i.e. NO
              provider is wired at all — a distinguished hint naming all
              three credential sets rather than one provider's; an id this
              build has no startup configuration for draws a generic hint
              that fabricates no env var. Read status=unknown FAIL-CLOSED:
              the repo's conventions could NOT be resolved (reason names the
              closed-set class conventions_unresolved), so the question was
              not SETTLED — it is NOT evidence the provider is unregistered,
              and it must never be rendered as a pass. registered[] is served
              even on unknown, because the deployment registry answers when
              the repo's conventions do not. campaign_sources[] (#3658) is the
              campaign sources the resolved provider serves, in the fixed
              order epic_ref, items — ALWAYS an array: [] on unregistered and
              unknown (no capability claim is made), and [] on a registered
              provider means fishhawk_start_campaign refuses 501 in either
              mode (gitlab serves both since #3658; its Premium group epics
              stay refused). Because the resolved provider is
              repo-scoped, this rung is hybrid — but it is set OUTSIDE every
              repo-scoped cascade, so a not-installed repo or an unavailable
              spec still carries it. The key is ABSENT only against an older
              fishhawkd; absence means the backend cannot answer, which is
              NOT the same claim as unregistered.

Alongside the report key the output carries eight rungs, each a SIBLING key,
never a field inside it: runner_credentials, host_label, host_capacity,
credential, model_credential, host_dispatch_budget, deprecated_config and
acceptance_provisioning, computed LOCALLY by this MCP server and NOT served by
fishhawkd. host_capacity
also carries the served governing block, read from fishhawkd:

  - runner_credentials — a GitLab run needs TWO credentials: fishhawkd's
              FISHHAWKD_GITLAB_TOKEN (what the app rung covers) and the RUNNER
              process's FISHHAWK_GITLAB_TOKEN, which pushes the run branch and
              opens the merge request. The daemon cannot see the runner's
              environment — but this MCP server IS that environment on the local
              channel: fishhawk_run_stage, fishhawk_dispatch_stage,
              fishhawk_drive_run and fishhawk_run_children each spawn the runner
              with append(os.Environ(), ...), so a local runner inherits this
              process's variables verbatim. status is present | missing |
              not_applicable (a github-family run mints from the App
              installation broker) | unknown (the report named no forge family,
              so applicability could not be decided — NOT a finding that the
              credential is missing). It reports PRESENCE only: never the value,
              and never the token's validity or scope, so an expired or
              wrong-scope token still reports present. It describes the MCP
              server's spawning environment ONLY (local runner) and says NOTHING
              about a gitlab_ci runner, whose credential is a CI/CD variable on
              the GitLab instance this process cannot read. On missing,
              remediation names where the variable must live — the environment
              that LAUNCHES fishhawk-mcp.
  - host_label — the host label this process sends on the host-dispatch
              marker, which keys the default local concurrency group
              local-implement:<label> (default_group). One machine must send
              ONE label, or its stages split across two groups and the
              effective limit doubles. source names the rung that answered,
              in precedence order: override (FISHHAWK_HOST_LABEL, sanitised) |
              persisted (the per-machine host-id file at path, created once
              from the then-current hostname and never overwritten, so it
              survives a hostname change) | hostname (the volatile fallback
              when the host-id file is unusable: the name can change with the
              network, which splits the group) | none (no label; the server
              files the stage under local-implement:unknown). On hostname and
              none, remediation names FISHHAWK_HOST_LABEL and the host-id
              path. A spec-named concurrency group is repo-scoped and does not
              carry the label; since #4241 it is held in addition to
              default_group on an implement stage, never instead of it.
              Resolved once per process, on the first doctor or host-dispatch
              call. dispatcher_check compares this label with the host field
              of the host dispatcher status.json that host_dispatch_budget
              reads (one shared read): match | mismatch (the two file stages
              under different local-implement and host capacity groups, so
              they never share one; warning names both groups and the
              remedies) | absent (no status file) | unreadable | stale (no
              live dispatcher to compare with) | not_applicable (the same
              host-local posture as credential). dispatcher_label and
              dispatcher_status_path name what was read, bounded. The status
              file carries no backend or account identity, so on a mismatch
              first confirm that dispatcher serves the same backend and
              account as this process.
  - host_capacity — the host capacity group capacity_group
              (host:<label>:capacity), which every host-dispatched agent stage
              (plan, implement, acceptance, a host-dispatched agent review
              stage, a verify pass) holds one slot of. fishhawkd's own review
              rounds and specialist jobs hold no host capacity slot (Captain
              ruling, #5618), so capacity bounds host-dispatched stages, not
              every agent session on the host. governing is the server's
              value: {capacity, source (declaration | fishhawkd_default |
              default), capacity_group, declaring_token_id?,
              host_implement_limit?, implement_ceiling?, ignored_declaration?,
              host_groups?, heartbeat, last_heartbeat_at?,
              dropped_declaration?, dropped_declaration_reason?}, read from
              GET /v0/host-dispatchers/{host}/capacity, the marker's own
              ladder. Since ADR-094 A5 it is what admits. governing_check is
              match | mismatch | not_sent | unverified: mismatch when the sent
              FISHHAWK_HOST_CAPACITY differs (every marker from this process
              then earns a capacity_warning); not_sent when nothing is sent;
              unverified when the read failed, was refused or timed out
              (bounded at 10s), never a claimed match. warning names a
              mismatch, a dropped heartbeat declaration with the server's
              reason, or an unverified read with its remedy. The read needs a
              non-run-bound token holding read:audit, or a session; a
              run-bound or scope-limited bearer reads unverified. The read
              keys on the CALLER's account and the marker on the run's, so the
              value is for this caller's account, and runs in another account
              partition may govern differently. governing.host_groups lists
              each verified named group {name, group, limit, source,
              ignored_declaration?} (ADR-094 A6): verify (local-verify:<label>),
              preview-target, then each other declared (fresh or stale) or defaulted name;
              source is declaration (the dispatcher's host_group_limits, from
              FISHHAWK_HOST_GROUP_LIMITS) | fishhawkd_default
              (--default-host-group-limit) | default (the built-in 1). warning
              also names a verify limit above 1 while this MCP process's
              environment sets no FISHHAWK_GATE_IMAGE (advisory: the doctor
              cannot see a repository's gate_container). capacity and source
              are this process's own value: source is env (FISHHAWK_HOST_CAPACITY is an
              integer in 1..64; capacity is this process's marker value, not
              used for admission since A5) | default (unset: this process
              sends nothing on the marker, and capacity shows only the
              retained local default 3) | invalid (any other value, including
              set-but-empty: every host-dispatch marker from this process
              fails closed before any request, the note leads with that,
              remediation names FISHHAWK_HOST_CAPACITY and the range, and
              governing_check is not_sent). Under the stdio shim
              (fishhawk-mcp-shim), a FISHHAWK_HOST_CAPACITY (or
              FISHHAWK_HOST_LABEL) absent from the shim's own environment is
              sourced from the checkout .env at each child spawn. The stdio
              fishhawk-mcp refuses to start on an invalid value; fishhawkd's
              /mcp route reads it lazily, so there it surfaces here and at
              marker time.
              governing.implement_ceiling is one host ceiling or explicit
              absence. Each stage uses min(spec, ceiling) when configured.
              group_checks compares implement, verify, preview-target and
              other named groups, including local-only names. Missing
              evidence is unverified, including
              implement on older servers. Local values are those of this MCP
              process only. The shim does not read FISHHAWK_HOST_IMPLEMENT_LIMIT
              or FISHHAWK_HOST_GROUP_LIMITS from a checkout .env. The dispatcher
              may still declare them. Empty settings are invalid.
              Only non-run-bound operator stdio reads these settings or probes
              Docker then Podman for gate_container_bound. This per-container
              suggestion uses server verify plus implement and changes nothing.
  - credential — where this server's bearer came from: source is
              env:FISHHAWK_API_TOKEN (variable names it) | stored_login |
              stored_login_refreshed (the stored ` + "`fishhawk token login`" + `
              credential, refreshed at startup) | mcp_route_request_bearer
              (fishhawkd's /mcp route). The subject the bearer acts as is
              report.scopes.subject, with report.scopes.credential_kind
              naming its kind (static, oauth, oauth_as, session, mcp_run, ...).
              On the env source, shadowed_stored_login:true with status warn
              means a stored login also exists and the env token wins over it;
              remediation says to unset FISHHAWK_API_TOKEN in the launch
              environment and reconnect (/mcp). shadowed_stored_login is
              ABSENT, never false, when the store could not be read. Never a
              credential value: presence only.
  - model_credential — is the claude model CLI a local runner execs signed in
              on this host? Read from ` + "`claude auth status --json`" + `
              (loggedIn, authMethod and loginExpiresAt only; account fields
              are never held). status is ok | warn (signed out, expired, or
              expiring within 72h; remediation names ` + "`claude auth login`" + `
              on the host — local runners fail until then) | unknown (the CLI
              failed or timed out, printed undecodable output, or omitted
              loggedIn — NOT a finding that it is signed out) | not_available
              (claude is not on PATH). A non-zero exit that prints
              loggedIn:false is the signed-out answer and reads warn. Signed in with no or an unparseable expiry is ok, noting
              no expiry reported.
              Both credential and model_credential are HOST-LOCAL: they run
              only in the operator's own stdio fishhawk-mcp process. On
              fishhawkd's /mcp route, on --transport http, and for a run-bound
              in-runner agent token they report status not_applicable with
              reason not_local_stdio_process or run_bound_token, and nothing is
              exec'd or read.
  - host_dispatch_budget — the runs a blocking periodic budget holds (ADR-030
              Amendment A1): the host dispatcher's budget_blocked refusals,
              read from its status.json on the state-dir ladder
              (FISHHAWK_HOST_DISPATCH_STATE_DIR, else the cwd checkout's
              .fishhawk/cache/host-dispatch, then TMPDIR) with no run read.
              status is ok (no run is budget_blocked) | blocked (refusals lists
              at most 8 entries {run_id, stage_id, since, budget_source,
              detail}; more counts the rest) | absent (no status file) |
              unverified (unreadable or stale) | not_applicable (the same
              host-local posture as credential). budget_source live_spec means
              the default branch's current spec decided, so raising limit_usd
              or setting enforcement: advisory there applies on the
              dispatcher's next tick; admission_spec means only the period
              rollover or a new run with budget_override clears it. A hand
              fishhawk_dispatch_stage is not budget-gated.
  - deprecated_config — which registered deprecated configuration variables
              (ADR-161 D6: a host variable a workflow-spec field replaces)
              this MCP process's environment sets. It covers ONLY this MCP
              process's own environment, not fishhawkd's or a runner's.
              status is none | set (variables lists each one as {variable,
              replacement_field, read_by (runner | fishhawkd)}, sorted by
              name) | not_applicable (the same host-local posture as
              credential: nothing is read). A variable counts as set when it
              is non-empty after trimming whitespace. Presence only: never a
              value. A variable another rung in this result advises setting
              (host_capacity's FISHHAWK_GATE_IMAGE advice) is not listed.
  - acceptance_provisioning — setup guidance for target.provision. Include
              the owner/name entry in FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS
              on fishhawkd (nested paths report owner_name_required). Set
              FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 in each compatible launcher.
              This verifies neither entitlement nor binary support. On ok,
              interactive and dispatcher report supply separately (on | off,
              or unknown with a reason for missing or unusable tick evidence).
              The dispatcher shares the host_label and budget status read.
              Deprecated preview and named provisioner variables are listed
              by bounded name only, with one warning per family. On
              not_applicable (same posture as credential), both launchers
              are omitted.

The report's forge field names the family that answered (github|gitlab). repo
is owner/name on GitHub, or a namespace/project path on GitLab — nested groups
(group/subgroup/project) are accepted; a nested path on the github family is a
400 telling you to pass forge=gitlab. forge is optional: omitted, the backend
resolves the family from its account registry (the namespace registered via
fishhawkd account create) and defaults to github when the owner is unknown —
so pass forge=gitlab explicitly for a GitLab project whose namespace is not
registered. repo defaults to GITHUB_REPOSITORY env when omitted, then to GitLab
CI's CI_PROJECT_PATH (which also defaults forge to gitlab). The endpoint gates
on AUTHENTICATION only, so a token with a scope gap still gets a report naming
its gap rather than a 403. Pair with fishhawk_init to scaffold a missing spec.
Tool errors: authentication_required (401), validation_failed (400, malformed
repo or forge). The fishhawk://onboarding-skill resource walks the full
onboarding flow (doctor → init → validate → commit); fishhawk_validate is the
pre-commit spec check — this tool's spec rung reads the DEFAULT BRANCH, so it
cannot confirm an uncommitted file.
`),
	}, resolver.doctor)
}

// registerInit wires the fishhawk_init tool (E29.6 / #1506): the in-band
// preset-scaffold counterpart to the CLI `fishhawk init`. It generates the
// starter spec IN-PROCESS via backend/internal/spec.PresetBytes — there is NO
// HTTP generation endpoint (spec generation is CLI-local), and the fishhawk-mcp
// binary is built from the backend module (ADR-021) so it may import
// backend/internal/spec directly (it already does for spec parsing).
func registerInit(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_init",
		Description: strings.TrimSpace(`
Use this when onboarding a repository that has no .fishhawk/workflows.yaml yet
and you need a starter workflow spec to commit — the in-band counterpart to the
CLI ` + "`fishhawk init`" + ` (E29.6). It returns the canonical workflow-v2 preset
scaffold for the chosen autonomy tier, generated IN-PROCESS from the backend's
embedded preset library (there is no HTTP generation endpoint). The three
scaffolds are one shared base plus a single ` + "`autonomy:`" + ` line:

  - low    — human-led: nothing delegated, every judgment point pages the
             human.
  - medium — the recommended default: the operator agent may approve / route
             fixup / retry under named conditions; waive and merge stay human.
  - high   — adds waive (solo low-severity concern) and merge (gates resolved,
             CI green) on top of medium.

preset defaults to medium when omitted. The library also has a SHAPE axis,
selected by the optional shape input and chosen EXPLICITLY — never inferred from
the working directory:

  - app         — the default: a repository with a test entrypoint. The
                  implement stage runs an execution-grounded verifier and
                  requires tests to be added.
  - config-only — a config- or docs-only repository with no test entrypoint:
                  the implement stage omits the verifier (a commented starter
                  only), drops tests_added_or_updated, keeps ci_green and raises
                  max_files_changed so a docs reorganisation fits.

shape defaults to app when omitted; the output echoes the resolved shape.

Alongside the spec it returns the same three governance documents the CLI
writes (E74.3), each with its repo-relative path and all four repeated in a
files map keyed by path:

  - charter_md (.fishhawk/charter.md) — a human-authored charter SKELETON:
    section structure and stable rubric ids (V1-V5, R1-R5, U1-U4, S1-S5),
    every body a fill-me-in marker. The human fills it; never overwrite an
    existing charter.
  - operator_yaml (.fishhawk/operator.yaml) — the thin operator overlay.
  - work_management_yaml (.fishhawk/work-management.yaml) — a complete
    work-management config with the charter block backlog grooming requires.

The optional forge (github | gitlab), project_owner, project_number and
gitlab_project inputs select the work-management connection; the tool cannot
read the caller's git origin, so pass what it names. forge defaults to gitlab
when gitlab_project is set, otherwise github. On github, omitting
project_owner or project_number leaves the project block COMMENTED under a
fill-me-in marker and lists the missing fields in incomplete — grooming and
issue filing fail closed until it is filled. project_owner / project_number
with forge gitlab, or gitlab_project with forge github, is a clean tool error.
project_owner and gitlab_project are rendered into a YAML document, so they
are constrained to forge-identifier characters (an owner is at most 39
letters, digits or '-'; a gitlab project is a '/'-separated path over letters,
digits, '.', '_' and '-') and anything else is a clean tool error rather than
text that could become configuration.

This tool writes no file itself: the conversational agent writes each document
ONLY where its path does not already exist. The spec delta options (budget /
single-reviewer / human-gates) and the AGENTS.md/CLAUDE.md bridge stay
CLI-only. Run fishhawk_doctor first to see whether a spec is already present.
An unknown preset, shape or forge returns a clean tool error naming the valid
values. The output's next_step says what follows: write the files, fill the
charter, then call fishhawk_validate on the spec BEFORE committing —
fishhawk_doctor's spec rung reads the DEFAULT BRANCH, so it cannot confirm an
uncommitted file. Read fishhawk://onboarding-skill for the full walk (doctor →
init → validate → commit).
`),
	}, resolver.init)
}

// doctor is the fishhawk_doctor tool handler. It resolves repo from the env
// when omitted (a fast local fail before the HTTP hop when none is present)
// and delegates the readiness probes to the backend, mapping the two 4xx
// surfaces onto clean tool errors.
//
// Repo ladder: in.Repo > GITHUB_REPOSITORY > CI_PROJECT_PATH (GitLab CI's
// predefined path_with_namespace variable). Forge ladder: in.Forge > "gitlab"
// when CI_PROJECT_PATH supplied the repo > "" (the backend resolves it from
// the account registry, defaulting to github).
func (r *runResolver) doctor(ctx context.Context, _ *mcp.CallToolRequest, in DoctorInput) (*mcp.CallToolResult, DoctorOutput, error) {
	repo := strings.TrimSpace(in.Repo)
	forgeFamily := strings.TrimSpace(in.Forge)
	if repo == "" {
		repo = strings.TrimSpace(r.getenv("GITHUB_REPOSITORY"))
	}
	if repo == "" {
		if repo = strings.TrimSpace(r.getenv("CI_PROJECT_PATH")); repo != "" && forgeFamily == "" {
			forgeFamily = "gitlab"
		}
	}
	if repo == "" {
		return nil, DoctorOutput{}, fmt.Errorf("repo is required: pass repo (owner/name, or a nested namespace/project path for GitLab) or set GITHUB_REPOSITORY / CI_PROJECT_PATH in the environment")
	}

	report, err := r.api.OnboardingReadiness(ctx, repo, forgeFamily)
	if err != nil {
		// Map the two backend 4xx surfaces onto operator-actionable tool
		// errors rather than a bare "HTTP 401 (authentication_required)".
		// The backend's validation message already names the accepted repo
		// shapes per forge and the forge enum, so it is wrapped, not restated.
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "authentication_required":
				return nil, DoctorOutput{}, fmt.Errorf("onboarding readiness: %w: set FISHHAWK_API_TOKEN to an authenticated operator token", err)
			case "validation_failed":
				return nil, DoctorOutput{}, fmt.Errorf("onboarding readiness: %w: check the repo shape for the forge (owner/name on GitHub; namespace/project, nested groups allowed, on GitLab) and that forge is github or gitlab", err)
			}
		}
		return nil, DoctorOutput{}, fmt.Errorf("onboarding readiness: %w", err)
	}
	out := DoctorOutput{Report: *report}
	hostDispatch := r.doctorHostDispatchProbe()
	// The first LOCALLY-computed rung (E45.82 / #3617): keyed on the family the
	// backend reported, answered from this process's own environment. It is
	// attached AFTER the report is copied verbatim, so `report` stays the
	// byte-mirror of what fishhawkd served.
	out.RunnerCredentials = runnerCredentials(report.Forge, r.getenv)
	// The second LOCALLY-computed rung (#4212): this process's host label,
	// resolved lazily (the first doctor or host-dispatch call resolves it).
	hostLabel := r.api.hostLabelResolution()
	out.HostLabel = newHostLabelRung(hostLabel)
	// One read of the host dispatcher's state-dir ladder, shared by the
	// host_label dispatcher check, host_dispatch_budget and acceptance_provisioning.
	// Host-local, with no run read.
	r.checkHostLabelAgainstDispatcher(out.HostLabel, hostLabel, hostDispatch)
	// The fifth rung (#4241, #5615): the server's governing host capacity
	// for this label (a bounded read; a refused or failed read degrades the
	// rung to unverified, never the tool), beside this process's own value,
	// resolved lazily like the label.
	out.HostCapacity = r.hostCapacityRung(ctx, hostLabel.Label)
	// The host-local rungs (#5227): the bearer's source and the model CLI
	// sign-in. Each reports not_applicable outside the operator's stdio
	// process or for a run-bound bearer, before anything is read or exec'd.
	out.Credential = r.credentialRung(report.Scopes.Subject)
	out.ModelCredential = r.modelCredentialRung(ctx)
	// The sixth LOCALLY-computed rung (#5473): the runs a blocking periodic
	// budget holds, from the host dispatcher's status.json. Host-local, with
	// no run read.
	out.HostDispatchBudget = hostDispatchBudgetRungFrom(hostDispatch)
	// The seventh LOCALLY-computed rung (#5996): the registered deprecated
	// variables this process sets, omitting any variable a rung above
	// advises setting. Host-local, by name only.
	out.DeprecatedConfig = r.deprecatedConfigRungFrom(configsource.Default(), doctorAdvisedVariables(&out))
	out.AcceptanceProvisioning = r.acceptanceProvisioningRung(repo, hostDispatch)
	return nil, out, nil
}

// init is the fishhawk_init tool handler. It resolves the preset (defaulting to
// medium), validates it against the backend's embedded preset set via
// spec.PresetBytes (an unknown preset fails closed with a clean error naming the
// valid tiers), and returns the canonical scaffold bytes IN-PROCESS.
func (*runResolver) init(_ context.Context, _ *mcp.CallToolRequest, in InitInput) (*mcp.CallToolResult, InitOutput, error) {
	preset := strings.TrimSpace(in.Preset)
	if preset == "" {
		preset = string(spec.PresetMedium)
	}
	shape := strings.TrimSpace(in.Shape)
	if shape == "" {
		shape = string(spec.ShapeApp)
	}
	if shape != string(spec.ShapeApp) && shape != string(spec.ShapeConfigOnly) {
		return nil, InitOutput{}, fmt.Errorf("unknown shape %q: want one of app, config-only", shape)
	}
	data, err := spec.PresetShapeBytes(spec.Preset(preset), spec.Shape(shape))
	if err != nil {
		return nil, InitOutput{}, fmt.Errorf("unknown preset %q: want one of low, medium, high", preset)
	}
	forge, opts, err := initScaffoldOptions(in)
	if err != nil {
		return nil, InitOutput{}, err
	}
	// The preset name IS the overlay's autonomy knob, as in the CLI.
	opts.Autonomy = preset
	docs, err := scaffold.Files(opts)
	if err != nil {
		return nil, InitOutput{}, fmt.Errorf("render scaffold: %w", err)
	}
	files := map[string]string{specFileName: string(data)}
	for path, b := range docs {
		files[path] = string(b)
	}
	return nil, InitOutput{
		Preset:             preset,
		Shape:              shape,
		Forge:              forge,
		WorkflowYAML:       string(data),
		TargetPath:         specFileName,
		CharterMD:          string(docs[scaffold.CharterPath]),
		CharterPath:        scaffold.CharterPath,
		OperatorYAML:       string(docs[scaffold.OperatorPath]),
		OperatorPath:       scaffold.OperatorPath,
		WorkManagementYAML: string(docs[scaffold.WorkManagementPath]),
		WorkManagementPath: scaffold.WorkManagementPath,
		Files:              files,
		Incomplete:         opts.Missing(),
		NextStep:           initNextStep,
	}, nil
}

// initScaffoldOptions resolves the work-management provider connection from
// the fishhawk_init inputs (E74.3 / #3718), returning the resolved forge
// family. It mirrors the CLI's resolution — --gitlab-project selects gitlab —
// but fails closed on a contradictory combination instead of silently
// ignoring an input, since a tool caller has no stdout note to read.
func initScaffoldOptions(in InitInput) (string, scaffold.Options, error) {
	forge := strings.TrimSpace(in.Forge)
	owner := strings.TrimSpace(in.ProjectOwner)
	glProject := strings.TrimSpace(in.GitLabProject)
	if forge == "" {
		forge = "github"
		if glProject != "" {
			forge = "gitlab"
		}
	}
	if in.ProjectNumber < 0 {
		return "", scaffold.Options{}, fmt.Errorf("project_number %d is invalid: want the positive integer in the GitHub Project URL, or omit it", in.ProjectNumber)
	}
	switch forge {
	case "github":
		if glProject != "" {
			return "", scaffold.Options{}, fmt.Errorf("gitlab_project is set but forge is github: pass forge gitlab, or drop gitlab_project")
		}
		return forge, scaffold.Options{Provider: scaffold.ProviderGitHubProjects, ProjectOwner: owner, ProjectNumber: in.ProjectNumber}, nil
	case "gitlab":
		if owner != "" || in.ProjectNumber != 0 {
			return "", scaffold.Options{}, fmt.Errorf("project_owner / project_number configure GitHub Projects, but forge is gitlab: drop them, or pass forge github")
		}
		return forge, scaffold.Options{Provider: scaffold.ProviderGitLab, GitLabProject: glProject}, nil
	default:
		return "", scaffold.Options{}, fmt.Errorf("unknown forge %q: want one of github, gitlab", forge)
	}
}
