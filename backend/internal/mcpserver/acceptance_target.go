package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

/*
 * Verb-side acceptance target-identity gate (E48.6 / #1953).
 *
 * For target.provision the runner owns both provisioning and identity.
 * MCP checks the two consents, available target facts and dispatch checkout.
 * For other sources, when admission reports needs_target (the approved plan
 * needs LIVE validation and the spec declares egress target hosts), a
 * dispatch verb must not spawn a runner that would immediately fail
 * category-C acceptance_target_unreachable (evidence run 27da3ecc). Instead
 * the verb probes the first declared target host FROM THE DISPATCH HOST — the
 * same network position the local runner would probe from — using the
 * runner's identity-probe semantics, and refuses to spawn when the target is
 * unreachable or stale, leaving the stage parked at awaiting_host_dispatch for
 * a clean re-dispatch after the operator provisions the target.
 *
 * This intentionally DUPLICATES the runner's classification
 * (runner/cmd/fishhawk-runner/previewprobe.go — a separate Go module,
 * package main, not importable). The classification table is mirrored in
 * acceptance_target_test.go; a semantic divergence fails that table.
 */

// acceptancePreviewCmdEnv is the legacy runner-host provision hook (#1569).
// It applies only without target.provision or target.provisioner.
const acceptancePreviewCmdEnv = "FISHHAWK_ACCEPTANCE_PREVIEW_CMD"

// acceptanceReasonHeadUnresolved names the #3091 fail-closed refusal: the
// backend resolved no merge-candidate head, so the target's identity cannot be
// verified against anything. It byte-mirrors the runner gate's category-C
// reason constant of the same name (runner/cmd/fishhawk-runner/previewprobe.go)
// so a dispatch that bypasses this verb refuses for the same named reason.
const acceptanceReasonHeadUnresolved = "acceptance_expected_head_unresolved"

// acceptanceProbeHTTPClient dials the /healthz probe DIRECT (Proxy explicitly
// nil: the verb must never route its own probe through an ambient operator
// proxy, matching the runner's direct-dial probe so a proxy cannot fake
// reachability). Package var so tests can substitute a client that trusts an
// httptest server.
//
// Redirects are REFUSED (CheckRedirect returns http.ErrUseLastResponse): a
// spec-declared or compromised target must not be able to redirect the dispatch
// host's probe to an arbitrary internal/external URL, widening egress from a
// host that runs repository-controlled workflows. Leaving the 3xx response
// unfollowed means a redirect at the declared target classifies as unverifiable
// (non-200) rather than chasing the Location header off-target.
var acceptanceProbeHTTPClient = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// acceptanceQuickProbeAttempts / acceptanceQuickPollInterval bound the probe:
// a fixed target either answers or it doesn't, so the gate only absorbs
// connection blips on the UNREACHABLE outcome rather than waiting a boot
// budget. Package vars so tests can shrink them to run without wall-clock waits.
var (
	acceptanceQuickProbeAttempts = 3
	acceptanceQuickPollInterval  = 500 * time.Millisecond
)

// acceptanceProbeOutcome is the four-way classification of a target-identity
// probe, mirroring the runner's probeOutcome. Ordered unreachable <
// unverifiable < stale < verified so the most-informative scheme attempt wins.
type acceptanceProbeOutcome int

const (
	acceptanceProbeUnreachable acceptanceProbeOutcome = iota
	acceptanceProbeUnverifiable
	acceptanceProbeStale
	acceptanceProbeVerified
)

func (o acceptanceProbeOutcome) String() string {
	switch o {
	case acceptanceProbeVerified:
		return "verified"
	case acceptanceProbeStale:
		return "stale"
	case acceptanceProbeUnverifiable:
		return "unverifiable"
	default:
		return "unreachable"
	}
}

// acceptanceProbeResult carries the classified outcome plus a precise detail
// string (expected vs got, URL probed) and the observed git_sha when present.
type acceptanceProbeResult struct {
	outcome acceptanceProbeOutcome
	detail  string
	gitSHA  string
}

// AcceptanceNeedsTarget describes a pre-spawn refusal. The stage remains
// parked while the operator repairs provisioning or the target.
type AcceptanceNeedsTarget struct {
	TargetHost      string           `json:"target_host" jsonschema:"first acceptance egress target host when reported"`
	ExpectedHeadSHA string           `json:"expected_head_sha" jsonschema:"merge-candidate head SHA the target must serve when available"`
	Detail          string           `json:"detail" jsonschema:"target identity or provisioning failure, including the refusal code when available"`
	Remediation     string           `json:"remediation" jsonschema:"how to repair provisioning or bring up the expected target before dispatch"`
	Code            string           `json:"code,omitempty" jsonschema:"target.provision refusal (spec_provisioner_capability_missing, acceptance_provisioner_not_enabled, acceptance_target_unverifiable, acceptance_expected_head_unresolved or acceptance_provisioner_checkout_mismatch), preview_unconfigured or acceptance_provisioner_unregistered. Absent for uncoded target probe and legacy head refusals"`
	PreviewAction   *SuggestedAction `json:"preview_action,omitempty" jsonschema:"run_preview setup advice for target.provision or a stale or unreachable target. Includes the source and applicable consent or registry metadata, never command text"`
}

// acceptanceProbeSchemeOrder returns the scheme attempt order for a declared
// egress host (the grammar carries no scheme): http first for loopback and
// IP-literal hosts (the dev loop), https first otherwise. The probe always
// falls back to the other scheme. Byte-mirrors the runner's probeSchemeOrder.
func acceptanceProbeSchemeOrder(host string) []string {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") || net.ParseIP(name) != nil {
		return []string{"http", "https"}
	}
	return []string{"https", "http"}
}

// probeAcceptanceTargetIdentity GETs <scheme>://<host>/healthz, decodes the
// JSON body's git_sha build identifier, and classifies the target against
// expectedSHA. Both schemes are attempted in acceptanceProbeSchemeOrder and the
// most informative outcome wins (verified > stale > unverifiable >
// unreachable). Mirrors the runner's probeTargetIdentity.
func probeAcceptanceTargetIdentity(ctx context.Context, host, expectedSHA string) acceptanceProbeResult {
	// Defensive only since #3091: checkAcceptanceTarget now REFUSES an empty
	// expectation before it ever probes, so this branch is unreachable from the
	// gate. It is kept because the probe is a standalone classifier and an
	// unverifiable answer is the right one for a direct caller with no
	// expectation — it must never classify as verified.
	if expectedSHA == "" {
		return acceptanceProbeResult{
			outcome: acceptanceProbeUnverifiable,
			detail:  "backend sent no expected head SHA (older backend or ledger resolution failure); target identity not verifiable",
		}
	}
	best := acceptanceProbeResult{
		outcome: acceptanceProbeUnreachable,
		detail:  fmt.Sprintf("no scheme reached host %q", host),
	}
	for _, scheme := range acceptanceProbeSchemeOrder(host) {
		res := acceptanceProbeOnce(ctx, scheme+"://"+host+"/healthz", expectedSHA)
		if res.outcome == acceptanceProbeVerified {
			return res
		}
		if res.outcome > best.outcome {
			best = res
		}
	}
	return best
}

// acceptanceProbeOnce performs a single-scheme /healthz probe and classifies
// it, mirroring the runner's probeOnce: a non-200 or non-JSON body is
// unverifiable; a missing/"unknown" or <7-char git_sha is unverifiable; a
// '-dirty'-suffixed git_sha is stale (fail closed); a >=7-char prefix of the
// expected head is verified; any other git_sha is stale.
func acceptanceProbeOnce(ctx context.Context, url, expectedSHA string) acceptanceProbeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return acceptanceProbeResult{outcome: acceptanceProbeUnreachable,
			detail: fmt.Sprintf("build probe request for %s: %v", url, err)}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := acceptanceProbeHTTPClient.Do(req)
	if err != nil {
		return acceptanceProbeResult{outcome: acceptanceProbeUnreachable,
			detail: fmt.Sprintf("probe %s: %v", url, err)}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return acceptanceProbeResult{outcome: acceptanceProbeUnverifiable,
			detail: fmt.Sprintf("probe %s: status %d, build identity not verifiable", url, resp.StatusCode)}
	}
	var body struct {
		GitSHA string `json:"git_sha"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return acceptanceProbeResult{outcome: acceptanceProbeUnverifiable,
			detail: fmt.Sprintf("probe %s: non-JSON healthz body (%v), build identity not verifiable", url, err)}
	}
	got := strings.TrimSpace(body.GitSHA)
	switch {
	case got == "" || got == "unknown":
		return acceptanceProbeResult{outcome: acceptanceProbeUnverifiable, gitSHA: got,
			detail: fmt.Sprintf("probe %s: healthz exposes no git_sha build identifier", url)}
	case strings.HasSuffix(got, "-dirty"):
		// A dirty build is NOT the committed merge candidate even when its
		// prefix matches — fail closed.
		return acceptanceProbeResult{outcome: acceptanceProbeStale, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q is a dirty build, not the committed merge candidate (expected %s)", url, got, expectedSHA)}
	case len(got) < 7:
		return acceptanceProbeResult{outcome: acceptanceProbeUnverifiable, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q too short to verify (need >=7 chars)", url, got)}
	case strings.HasPrefix(expectedSHA, got):
		return acceptanceProbeResult{outcome: acceptanceProbeVerified, gitSHA: got,
			detail: fmt.Sprintf("probe %s: git_sha %q matches expected head %s", url, got, expectedSHA)}
	default:
		return acceptanceProbeResult{outcome: acceptanceProbeStale, gitSHA: got,
			detail: fmt.Sprintf("probe %s: expected head %s, got git_sha %q — target serves a different build", url, expectedSHA, got)}
	}
}

// awaitAcceptanceTargetReady probes the target once, retrying only the
// UNREACHABLE outcome up to acceptanceQuickProbeAttempts (connection blips), so
// a definitive stale/unverifiable/verified answer gates immediately. Mirrors
// the runner's no-provision-command awaitTargetReady branch.
func awaitAcceptanceTargetReady(ctx context.Context, host, expectedSHA string) acceptanceProbeResult {
	res := probeAcceptanceTargetIdentity(ctx, host, expectedSHA)
	for attempt := 1; res.outcome == acceptanceProbeUnreachable && attempt < acceptanceQuickProbeAttempts; attempt++ {
		if !acceptanceSleepCtx(ctx, acceptanceQuickPollInterval) {
			return res
		}
		res = probeAcceptanceTargetIdentity(ctx, host, expectedSHA)
	}
	return res
}

// acceptanceSleepCtx sleeps for d unless ctx is done first; reports whether the
// full sleep elapsed.
func acceptanceSleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// acceptanceTargetOpts carries the caller-resolved inputs to the verb-side
// acceptance gate. provisioning comes from resolveStageProvisioning;
// autoPreview is true for an auto_preview dispatch and for the host dispatcher,
// which then refuse preview_unconfigured rather than probing an undeclared
// stage; workingDir names the checkout the bring-up step runs in.
type acceptanceTargetOpts struct {
	workingDir   string
	provisioning acceptanceProvisioning
	autoPreview  bool
	dirProvided  bool // explicit or run-bound, never implicit cwd
	dispatcher   bool // enforce allowed roots even outside HTTP
}

// checkAcceptanceTarget preserves the two-result interface for callers
// that do not need to carry the verified directory into runner argv.
func (r *runResolver) checkAcceptanceTarget(ctx context.Context, admission *AcceptanceAdmissionResult, opts acceptanceTargetOpts) (*AcceptanceNeedsTarget, string) {
	_, refusal, warning := r.checkAcceptanceDispatch(ctx, admission, opts)
	return refusal, warning
}

// checkAcceptanceDispatch runs after admission settlement. With no target
// facts (including a transport failure), a known declaration still requires
// both consents and a matching checkout. Never probe the unprovisioned host.
func (r *runResolver) checkAcceptanceDispatch(ctx context.Context, admission *AcceptanceAdmissionResult, opts acceptanceTargetOpts) (checkedDir string, refusal *AcceptanceNeedsTarget, warning string) {
	prov := opts.provisioning
	if prov.Source != acceptanceProvisionerSourceSpecArgv {
		refusal, warning = checkLegacyAcceptanceTarget(ctx, admission, opts)
		return opts.workingDir, refusal, warning
	}

	var host, head string
	needsTarget := admission != nil && admission.NeedsTarget
	if needsTarget {
		head = admission.ExpectedHeadSHA
		if len(admission.TargetHosts) > 0 {
			host = admission.TargetHosts[0]
		}
	}
	refuse := func(code, diagnosis string) (string, *AcceptanceNeedsTarget, string) {
		var dir string
		if opts.dirProvided {
			dir = opts.workingDir
		}
		action := acceptancePreviewAction(prov, head, dir, host)
		return "", &AcceptanceNeedsTarget{
			Code: code, Detail: code + ": " + diagnosis,
			Remediation: specProvisionRemedy(code, prov.repo),
			TargetHost:  host, ExpectedHeadSHA: head, PreviewAction: &action,
		}, ""
	}
	switch {
	case prov.supply != "on":
		return refuse(specProvisionCapabilityMissing, "the launcher does not supply target.provision")
	case prov.entitlement != "enabled":
		return refuse(specProvisionNotEnabled, "fishhawkd has not enabled target.provision for this repository")
	case needsTarget && strings.TrimSpace(host) == "":
		return refuse(specProvisionUnverifiable, "admission supplied no first target host")
	case needsTarget && strings.TrimSpace(head) == "":
		return refuse(acceptanceReasonHeadUnresolved, "admission supplied no merge-candidate head")
	}
	dir, diagnosis := r.checkSpecProvisionCheckout(ctx, opts)
	if diagnosis != "" {
		return refuse(specProvisionCheckoutMismatch, diagnosis)
	}
	return dir, nil, ""
}

// checkLegacyAcceptanceTarget retains the pre-ADR-160 policy for other sources.
//
//  1. admission nil / !NeedsTarget / no declared hosts: proceed silently.
//  2. empty ExpectedHeadSHA (#3091): refuse. A provisioner cannot provision an
//     unknown head, so this outranks every legacy provisioning arm.
//  3. declared provisioner not registered (or not a valid name): refuse with
//     Code acceptance_provisioner_unregistered, no probe, whatever
//     autoPreview says: the runner would fail category C on the same fact.
//  4. unconfigured under autoPreview: refuse with Code preview_unconfigured,
//     no probe and no PreviewAction. There is no built-in default (#4659).
//  5. a registered declared provisioner, or legacy_env: proceed without a
//     probe; the spawned runner provisions (#1569). The warning names the
//     provisioner, its source and the variable, never its value.
//  6. `none`, or unconfigured without autoPreview: probe. Verified proceeds,
//     unverifiable proceeds with a warning, stale/unreachable refuses with a
//     PreviewAction naming the provisioning.
func checkLegacyAcceptanceTarget(ctx context.Context, admission *AcceptanceAdmissionResult, opts acceptanceTargetOpts) (refusal *AcceptanceNeedsTarget, warning string) {
	if admission == nil || !admission.NeedsTarget || len(admission.TargetHosts) == 0 {
		return nil, ""
	}
	host := admission.TargetHosts[0]

	// Unresolvable expectation → REFUSE (#3091). Ordered AHEAD of every
	// provisioning arm deliberately: a provisioner cannot provision an UNKNOWN
	// head, so proceeding there is the same unfalsifiable-pass hazard.
	if admission.ExpectedHeadSHA == "" {
		return &AcceptanceNeedsTarget{
			TargetHost:      host,
			ExpectedHeadSHA: "",
			Detail: fmt.Sprintf(
				"%s: acceptance target %q is declared but the backend could not resolve the merge-candidate head from the run's reported-head ledger or its consolidated fan-in; a verdict validated against an unknown head names no tree",
				acceptanceReasonHeadUnresolved, host),
			Remediation: "re-dispatch once the run has reported a head (a PR-open, child or fix-up push); for a decomposed parent, confirm the fan-in recorded its integration commits (integration_commit_recorded)",
		}, ""
	}

	prov := opts.provisioning
	if prov.Source == acceptanceProvisionerSourceSpec && !prov.Registered {
		// An invalid declaration renders fixed text: its value is arbitrary
		// spec-supplied text the resolver already dropped.
		detail := acceptanceProvisionerUnregisteredCode + ": " + acceptanceProvisionerInvalidNameText
		remediation := "correct the acceptance stage's target.provisioner declaration, then start a new run"
		if !prov.NameInvalid {
			detail = fmt.Sprintf("%s: the acceptance stage declares target.provisioner %q but %s is not set on the dispatch host, so the spawned runner could not provision the target",
				acceptanceProvisionerUnregisteredCode, prov.Provisioner, prov.RegistryVar)
			remediation = fmt.Sprintf("register %s (and %s%s_TEARDOWN_CMD) in the environment of the process that dispatches the runner (this MCP server, or the host dispatcher), then re-dispatch; %s",
				prov.RegistryVar, acceptanceProvisionerVarPrefix, strings.ToUpper(prov.Provisioner), acceptancePreviewNoneHint)
		}
		return &AcceptanceNeedsTarget{
			TargetHost:      host,
			ExpectedHeadSHA: admission.ExpectedHeadSHA,
			Code:            acceptanceProvisionerUnregisteredCode,
			Detail:          detail,
			Remediation:     remediation,
		}, ""
	}
	if prov.Source == acceptanceProvisionerSourceUnconfigured && opts.autoPreview {
		return &AcceptanceNeedsTarget{
			TargetHost:      host,
			ExpectedHeadSHA: admission.ExpectedHeadSHA,
			Code:            acceptancePreviewUnconfiguredCode,
			Detail: fmt.Sprintf("%s: the acceptance stage declares no target.provisioner and %s is unset on the dispatch host, so nothing would provision acceptance target %q",
				acceptancePreviewUnconfiguredCode, acceptancePreviewCmdEnv, host),
			Remediation: fmt.Sprintf("declare `target: {provisioner: <name>}` on the acceptance stage and register %s<NAME>_CMD (and _TEARDOWN_CMD) on the dispatch host; or bring the target up at head %s by your own means and re-dispatch without auto_preview; %s",
				acceptanceProvisionerVarPrefix, admission.ExpectedHeadSHA, acceptancePreviewNoneHint),
		}, ""
	}
	if prov.Registered {
		label := prov.Provisioner
		if label == "" {
			label = "(undeclared)"
		}
		return nil, fmt.Sprintf(
			"acceptance target %q needs the merge candidate (expected head %s); provisioner %s (source: %s, registered in %s) will be run by the spawned runner, which provisions it (#1569).",
			host, admission.ExpectedHeadSHA, label, prov.Source, prov.RegistryVar)
	}

	res := awaitAcceptanceTargetReady(ctx, host, admission.ExpectedHeadSHA)
	switch res.outcome {
	case acceptanceProbeVerified:
		return nil, ""
	case acceptanceProbeUnverifiable:
		return nil, fmt.Sprintf(
			"acceptance target %q identity not verifiable (%s); proceeding to spawn.", host, res.detail)
	default: // stale or unreachable
		preview := acceptancePreviewAction(prov, admission.ExpectedHeadSHA, opts.workingDir, host)
		return &AcceptanceNeedsTarget{
			TargetHost:      host,
			ExpectedHeadSHA: admission.ExpectedHeadSHA,
			Detail:          res.detail,
			Remediation: fmt.Sprintf(
				"bring up the acceptance target at head %s, then re-dispatch: %s",
				admission.ExpectedHeadSHA, acceptancePreviewReason(prov)),
			PreviewAction: &preview,
		}, ""
	}
}
