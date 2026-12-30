package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fishhawk_all_stop (ADR-151 D5, E116.1 / #5710) is the operator wrapper over
// the repository all stop: GET /v0/all-stop (status), POST
// /v0/all-stop/engage and POST /v0/all-stop/release. A stop is an audited,
// per-repository dispatch freeze recorded on the engaging account's global
// chain (backend/internal/allstop). While a stop binds, every admission
// point refuses new work for the repository with 409 repository_all_stop:
// the host-dispatch marker (so every spawner), specialist-job create and
// admission, inline and delegated merge dispatch, merge-on-pass, fresh
// merge-queue admission and the operator review re-run. In-flight stages,
// live merge-queue entries and completing review rounds drain.
//
// Every refusal, the credential ladder and the audit rows live server-side
// (backend/internal/server/repository_all_stop_verbs.go); this tool validates
// the input before any HTTP, passes the result through and names the
// follow-up. It never reads or writes the host dispatcher's pause file: the
// two are independent controls.
//
// The engage reason and the release acknowledgment are operator free text.
// They ride only data fields; no next_step or message embeds them.
//
// The watchseat allow-lists govern availability for the officer of the
// watch (ADR-151 D2(b)/D5). The server decides every watch rule. This tool
// relays release_by and names the watch refusals' remedies.

// The tool's actions and its text bound (allstop.MaxTextBytes, re-checked
// server-side).
const (
	allStopActionEngage  = "engage"
	allStopActionRelease = "release"
	allStopActionStatus  = "status"
	allStopTextMax       = 1000
)

// AllStopInput is the fishhawk_all_stop input schema.
type AllStopInput struct {
	Action         string `json:"action" jsonschema:"required: status (read the stops binding the repository and your release notices), engage (freeze the repository) or release (lift one stop)"`
	Repo           string `json:"repo" jsonschema:"required: the repository as owner/name, or a GitLab nested group/sub/project, compared as exact text (no case folding)"`
	Reason         string `json:"reason,omitempty" jsonschema:"engage only, required: why the repository is frozen. Recorded on the audit row and shown to whoever releases it; at most 1000 bytes after trimming"`
	ExpiresAt      string `json:"expires_at,omitempty" jsonschema:"engage only: an RFC 3339 time in the future. Optional for a human; REQUIRED for the officer of the watch, within the server's bound (FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY, default 24h; beyond it refused, never clamped). Advisory: an expired stop is marked expired but still binds until released"`
	StopID         string `json:"stop_id,omitempty" jsonschema:"release only, required: the UUID of the stop to release (from action status or a 409 repository_all_stop)"`
	Acknowledgment string `json:"acknowledgment,omitempty" jsonschema:"release only, required: your acknowledgment of the stop's reason. Recorded on the release row and sent to the engager as a notice; at most 1000 bytes after trimming"`
}

// AllStopOutput is the tool response: the backend's 200 body plus the
// follow-up.
type AllStopOutput struct {
	Action string `json:"action" jsonschema:"status, engage or release"`
	Repo   string `json:"repo" jsonschema:"the repository"`
	Frozen bool   `json:"frozen" jsonschema:"true when at least one stop still binds your admission scope on the repository"`
	// Stop is the stop an engage or release acted on.
	Stop *AllStopStop `json:"stop,omitempty" jsonschema:"engage and release: the stop acted on"`
	// Stops is the status read's visible stops.
	Stops []allStopVisibleStop `json:"stops,omitempty" jsonschema:"status: every stop an admission point enforces against a run you can see, each tagged by what it binds; reason and owner_subject only for a stop in your own partition (an untenanted stop's only for an untenanted caller), the same rule for a human and an agent"`
	// RemainingStops is what still binds the caller after an engage or
	// release.
	RemainingStops []AllStopStop   `json:"remaining_stops,omitempty" jsonschema:"engage and release: the stops still binding your admission scope after the act"`
	Notices        []allStopNotice `json:"notices,omitempty" jsonschema:"status: releases of stops you engaged, newest first (who released, on what basis, and their acknowledgment)"`
	// ReleaseBy is the status read's release_by, relayed exactly as the
	// backend sent it (rule, verb and owner_subjects in its order).
	ReleaseBy     *AllStopReleaseBy `json:"release_by,omitempty" jsonschema:"status, when frozen: who may release the listed stops (the backend's rule, verb and the owners you may see, in stop order)"`
	AuditSequence int64             `json:"audit_sequence,omitempty" jsonschema:"engage and release: the sequence of the recorded repository_all_stop_engaged / repository_all_stop_released row"`

	// The release outcome. Absent on status and engage.
	StopReason         string `json:"stop_reason,omitempty" jsonschema:"release: the released stop's reason, copied from its engage row; always present on a successful release, cross-partition included"`
	Acknowledgment     string `json:"acknowledgment,omitempty" jsonschema:"release: the acknowledgment recorded"`
	ReleaseBasis       string `json:"release_basis,omitempty" jsonschema:"release: owner, captain or strictest_gate_predicate"`
	IdentityVerified   *bool  `json:"identity_verified,omitempty" jsonschema:"release: false when the release rested on a trivial (unverified) gate predicate"`
	CrossPartition     *bool  `json:"cross_partition,omitempty" jsonschema:"release: true when you released a stop engaged in another partition"`
	NoticeTo           string `json:"notice_to,omitempty" jsonschema:"release: the engager the release notice is addressed to; always present on a successful release"`
	QueueResumeStarted *bool  `json:"queue_resume_started,omitempty" jsonschema:"release: true when the repository's merge-queue bases were pumped (a held fresh admission resumes once no stop binds); false when the base list could not be read (the one-minute periodic pump resumes it)"`

	NextStep string `json:"next_step" jsonschema:"what happens next and what to do"`
}

// registerAllStop wires the fishhawk_all_stop tool (ADR-151 D5, E116.1 /
// #5710), beside the per-run dispatch hold.
//
// Auth: status needs read:runs; engage and release need write:runs on a
// human credential or a watch seat with all_stop for this repository.
// The backend refuses a run-bound token
// (run_token_forbidden) on all three, and every other agent subject
// (operator-agent, first-officer seat, host dispatcher) on the mutations
// (all_stop_agent_forbidden).
func registerAllStop(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_all_stop",
		Description: strings.TrimSpace(`
Use this when NOTHING new may start on a whole repository — typically before
restarting the local stack (fishhawk-mcp, fishhawkd or the host dispatcher),
or while an incident on the repository is investigated. The signature is a
need to stop every spawner and every merge on the repository at once, not one
run (use fishhawk_hold_dispatch for one run and its descendants).

What a stop binds: the backend refuses new work for the repository with 409
repository_all_stop at every admission point — the host-dispatch marker (so
the host dispatcher, fishhawk_dispatch_stage, fishhawk_run_stage,
fishhawk_drive_run, fishhawk_run_children and the slot waiters; a dead
runner of a dispatched stage is not re-spawned either), specialist-job create
and admission, fishhawk_merge_run, a delegated merge, merge-on-pass, fresh
merge-queue admission and fishhawk_rerun_review. In-flight stages, live
merge-queue entries and completing review rounds drain. Several stops may
bind at once; each must be released. A stop engaged from an account binds
that account's runs and every untenanted run; an untenanted stop binds every
run. NOT yet bound (remaining scope): a routine-change auto_merge stage
(#5737), non-local agent stages, webhook and GitLab first stages and CI
retries, and fishhawk runner start --fetch-prompt. This tool never touches
the host dispatcher's pause file; the two are independent.

ELIGIBILITY:
  - status: read:runs; a run-bound token is refused (run_token_forbidden)
  - engage and release: write:runs on a human credential or the watch seat
    described below. A run-bound token is refused (run_token_forbidden).
    An operator-agent, first-officer seat or host-dispatcher token is refused
    (all_stop_agent_forbidden). A cookie session with no resolved account
    is refused (account_unresolved).
  - engage: any human credential the route accepts may engage, on any
    repository name (ADR-151 D5; residual tracked by #5742). The stop is
    recorded in your account's partition
  - officer of the watch: status, engage and release require the all_stop
    grant and the seat's own repository (watch_repository_mismatch). The
    same scopes apply. Engage requires a future expires_at within
    FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY (--watch-all-stop-max-expiry,
    default 24h). Missing expiry is watch_all_stop_expiry_required and
    excess is watch_all_stop_expiry_too_far, never clamped. The watch
    pages the captain on engagement and again at expiry if still engaged.
    Expiry never releases a stop. It still blocks admission until released.
    Each act notifies the operators of affected nonterminal runs with the
    reason by reference. A tenanted recipient of an untenanted watch stop
    sees the stop ID, expiry and release rule but cannot read the referenced
    act's audit row to get the reason.
    The watch may release only a stop its current grant generation engaged
    (watch_all_stop_not_owned). A configured charter lease check covers
    this repository in the stop's account and the untenanted partition,
    or every partition for an untenanted stop. Without a reader the check
    is inactive. For an applicable active charter lease
    (watch_all_stop_release_charter_lease), ask an authorized human with
    captain tier to release the stop. If the check fails
    (charter_lease_unverifiable), check lease status before retrying.
  - human release: the human who engaged the stop may release it from the
    same partition. Other humans need captain tier in their OWN partition: the
    sitting captain, or a human meeting the repository's strictest human gate
    predicate (a trivial predicate is recorded identity_verified false, and
    does not count when only a run outside your partition links you to the
    repository, nor does a captain seat won by a trivial claim when your
    partition holds no run or campaign of the repository). The stop must bind
    your partition (else 404 all_stop_not_found). A successful release always
    shows the stop's reason and sends the engager a notice; status shows a
    stop's reason only for a stop in your own partition. A captain-tier
    human can release a watch stop even during a charter lease. See
    release_by on status for the applicable rule.

Input:
  - action (required) — status, engage or release.
  - repo (required) — owner/name, or a GitLab nested group/sub/project.
  - reason (engage, required) — why; at most 1000 bytes.
  - expires_at (engage; optional for a human, required for the watch) —
    RFC 3339, in the future; advisory.
  - stop_id (release, required) — the stop's UUID.
  - acknowledgment (release, required) — at most 1000 bytes.

Response: {action, repo, frozen, stop, stops, remaining_stops, notices,
release_by, audit_sequence, stop_reason, acknowledgment, release_basis,
identity_verified, cross_partition, notice_to, queue_resume_started,
next_step}. After the LAST binding stop clears, the host dispatcher can
resume eligible parks and held merge-queue admissions can resume.
fishhawk_drive_run and slot waiters do NOT retry a stop refusal. Check
fishhawk_get_run_status first. Inspect an already dispatched attempt even
after release. Consider fishhawk_dispatch_stage only for a fresh eligible
local park with no competing work.

After a timeout or a lost connection, read the all-stop status first
(action=status), then decide whether to repeat. The act may have committed
even if its reply was lost.

Tool errors (the backend refusal verbatim, plus a remedy hint):
  - an unknown action, a repo that is not owner/name or group/sub/project
    (no empty, '.' or '..' segment past the second), a missing or over-long
    reason or acknowledgment, an expires_at that is not a future RFC 3339
    time, a stop_id that is not a UUID, or a field on the wrong action
    (caught before the HTTP hop)
  - run_token_forbidden / insufficient_scope / all_stop_agent_forbidden /
    account_unresolved (403)
  - all_stop_release_forbidden (403 — not the owner and no captain tier)
  - all_stop_not_found (404) / all_stop_already_released (409)
  - repository_all_stop_unavailable (503 — status: unknown whether the repo
    is stopped; engage or release: not confirmed, so read status and repeat
    the act if needed)
  - watch refusals (one watch_action_refused append attempt per refusal):
    watch_grant_not_held / watch_repository_mismatch /
    watch_all_stop_not_owned / watch_all_stop_release_charter_lease (403),
    watch_all_stop_expiry_required / watch_all_stop_expiry_too_far (400),
    watch_seat_invalid / watch_seat_retired (401),
    watch_all_stop_bound_invalid (500 — a server configuration fault),
    watch_notice_audience_unverifiable / watch_seat_unverifiable /
    charter_lease_unverifiable (503)
`),
	}, resolver.allStop)
}

// allStopRequest is a validated fishhawk_all_stop input.
type allStopRequest struct {
	action         string
	repo           string
	reason         string
	expiresAt      *time.Time
	stopID         string
	acknowledgment string
}

// validateAllStopInput checks the input before any HTTP: the action, the
// owner/name repo, and each action's own fields (refusing a field that
// belongs to another action, so a mistyped call never half-applies). now is
// the clock expires_at is checked against.
func validateAllStopInput(in AllStopInput, now time.Time) (allStopRequest, error) {
	req := allStopRequest{action: strings.TrimSpace(in.Action), repo: strings.TrimSpace(in.Repo)}
	switch req.action {
	case allStopActionEngage, allStopActionRelease, allStopActionStatus:
	case "":
		return allStopRequest{}, errors.New("action is required: status (read the stops), engage (freeze the repository) or release (lift one stop)")
	default:
		return allStopRequest{}, fmt.Errorf("action %q is not valid: use status, engage or release", in.Action)
	}
	if !allStopRepoValid(req.repo) {
		return allStopRequest{}, fmt.Errorf("repo %q is not valid: name the repository as owner/name or group/sub/project (no empty, '.' or '..' segment)", in.Repo)
	}
	engageFields := in.Reason != "" || in.ExpiresAt != ""
	releaseFields := in.StopID != "" || in.Acknowledgment != ""
	switch req.action {
	case allStopActionStatus:
		if engageFields || releaseFields {
			return allStopRequest{}, errors.New("action status takes only repo: drop reason, expires_at, stop_id and acknowledgment")
		}
	case allStopActionEngage:
		if releaseFields {
			return allStopRequest{}, errors.New("action engage takes repo, reason and an optional expires_at: drop stop_id and acknowledgment")
		}
		reason, err := allStopText("reason", in.Reason, "say why the repository is frozen (it is recorded and shown to whoever releases it)")
		if err != nil {
			return allStopRequest{}, err
		}
		req.reason = reason
		if strings.TrimSpace(in.ExpiresAt) != "" {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(in.ExpiresAt))
			if err != nil {
				return allStopRequest{}, fmt.Errorf("expires_at %q is not an RFC 3339 time: %w", in.ExpiresAt, err)
			}
			if !t.After(now) {
				return allStopRequest{}, fmt.Errorf("expires_at %s is not in the future", t.UTC().Format(time.RFC3339))
			}
			t = t.UTC()
			req.expiresAt = &t
		}
	case allStopActionRelease:
		if engageFields {
			return allStopRequest{}, errors.New("action release takes repo, stop_id and acknowledgment: drop reason and expires_at")
		}
		id, err := uuid.Parse(strings.TrimSpace(in.StopID))
		if err != nil {
			return allStopRequest{}, fmt.Errorf("stop_id %q is not a valid UUID (read it with action status): %w", in.StopID, err)
		}
		req.stopID = id.String()
		ack, err := allStopText("acknowledgment", in.Acknowledgment, "acknowledge the stop's reason (it is recorded and sent to the engager)")
		if err != nil {
			return allStopRequest{}, err
		}
		req.acknowledgment = ack
	}
	return req, nil
}

// allStopText trims a required free-text field and bounds it.
func allStopText(field, v, why string) (string, error) {
	t := strings.TrimSpace(v)
	if t == "" {
		return "", fmt.Errorf("%s is required: %s", field, why)
	}
	if len(t) > allStopTextMax {
		return "", fmt.Errorf("%s is %d bytes after trimming; it must be at most %d", field, len(t), allStopTextMax)
	}
	return t, nil
}

// allStopRepoValid mirrors the backend's allStopValidRepo
// (server/repository_all_stop_verbs.go), decided per input shape. A
// TWO-segment input is decided by the owner/name rule: both parts non-empty
// and free of whitespace, so `group/..` is admitted as the backend admits it
// (owner "group", name ".."). Every other input is decided by
// allStopNestedRepoValid, the watch-seat grammar, which admits
// group/sub/project and refuses any empty, '.' or '..' segment (`a/b/..`,
// `a//b`, `a/./b`). The grammar is mirrored locally, never imported
// (approval condition 14 of #6185); TestAllStopRepoValid_MirrorsBackend pins
// its parity with watchseat.ValidateRepository from the test side. This
// owner/name rule refuses interior whitespace the backend's exact-text rule
// admits, so it never admits what the backend refuses.
func allStopRepoValid(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	if ok && owner != "" && name != "" && !strings.Contains(name, "/") {
		return !strings.ContainsAny(repo, " \t\r\n")
	}
	return allStopNestedRepoValid(repo)
}

// allStopNestedRepoMaxLen mirrors watchseat.MaxRepositoryLen.
const allStopNestedRepoMaxLen = 255

// allStopNestedRepoValid mirrors watchseat.ValidateRepository: two or more
// '/'-separated segments of [A-Za-z0-9._-], none empty, '.' or '..', at most
// allStopNestedRepoMaxLen bytes.
func allStopNestedRepoValid(repo string) bool {
	if repo == "" || len(repo) > allStopNestedRepoMaxLen {
		return false
	}
	segs := strings.Split(repo, "/")
	if len(segs) < 2 {
		return false
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			default:
				return false
			}
		}
	}
	return true
}

// allStop is the tool handler.
func (r *runResolver) allStop(ctx context.Context, _ *mcp.CallToolRequest, in AllStopInput) (*mcp.CallToolResult, AllStopOutput, error) {
	req, err := validateAllStopInput(in, time.Now())
	if err != nil {
		return nil, AllStopOutput{}, err
	}
	out := AllStopOutput{Action: req.action, Repo: req.repo}
	switch req.action {
	case allStopActionStatus:
		res, err := r.api.GetAllStop(ctx, req.repo)
		if err != nil {
			return nil, AllStopOutput{}, allStopToolError(req.action, err)
		}
		out.Frozen = res.Frozen
		out.Stops = res.Stops
		out.Notices = res.Notices
		out.ReleaseBy = res.ReleaseBy
	case allStopActionEngage:
		res, err := r.api.EngageAllStop(ctx, req.repo, req.reason, req.expiresAt)
		if err != nil {
			return nil, AllStopOutput{}, allStopToolError(req.action, err)
		}
		applyAllStopVerbResult(&out, res)
	case allStopActionRelease:
		res, err := r.api.ReleaseAllStop(ctx, req.repo, req.stopID, req.acknowledgment)
		if err != nil {
			return nil, AllStopOutput{}, allStopToolError(req.action, err)
		}
		applyAllStopVerbResult(&out, res)
		out.StopReason, out.Acknowledgment = res.StopReason, res.Acknowledgment
		out.ReleaseBasis, out.NoticeTo = res.ReleaseBasis, res.NoticeTo
		out.IdentityVerified, out.CrossPartition, out.QueueResumeStarted = res.IdentityVerified, res.CrossPartition, res.QueueResumeStarted
	}
	if out.Repo == "" {
		out.Repo = req.repo
	}
	out.NextStep = allStopNextStep(out)
	return nil, out, nil
}

// applyAllStopVerbResult copies an engage or release body into the output.
func applyAllStopVerbResult(out *AllStopOutput, res *allStopVerbResult) {
	if res.Repo != "" {
		out.Repo = res.Repo
	}
	stop := res.Stop
	out.Stop = &stop
	out.RemainingStops = res.Stops
	out.Frozen = res.Frozen
	out.AuditSequence = res.AuditSequence
}

// allStopToolError wraps a backend refusal of action with its remedy hint.
func allStopToolError(action string, err error) error {
	var ae *apiError
	if errors.As(err, &ae) {
		if hint := allStopRefusalHint(ae.Code, action); hint != "" {
			return fmt.Errorf("all stop: %w — %s", err, hint)
		}
	}
	return fmt.Errorf("all stop: %w", err)
}

// allStopStopIDs lists stop ids, for a next_step that names no prose.
func allStopStopIDs(stops []AllStopStop) string {
	ids := make([]string, 0, len(stops))
	for _, s := range stops {
		ids = append(ids, s.StopID)
	}
	return strings.Join(ids, ", ")
}

// allStopNextStep names what happens next. It is built from ids, flags and
// sequences only: the reason and the acknowledgment never enter it. Pure so
// a table test pins it.
func allStopNextStep(out AllStopOutput) string {
	switch out.Action {
	case allStopActionStatus:
		if !out.Frozen {
			return fmt.Sprintf("No stop binds %s for you; nothing is frozen. Engage one with fishhawk_all_stop action engage.", out.Repo)
		}
		visible := make([]AllStopStop, 0, len(out.Stops))
		for _, s := range out.Stops {
			visible = append(visible, s.AllStopStop)
		}
		who := "the human who engaged it, or a captain-tier human in a partition it binds"
		if out.ReleaseBy != nil && out.ReleaseBy.Rule != "" {
			// The rule is server-authored and names no subject; owner_subjects
			// stay in the data field.
			who = "release_by.rule: " + out.ReleaseBy.Rule
		}
		return fmt.Sprintf("%d stop(s) bind %s (%s): nothing new is admitted until each is released. Release one with fishhawk_all_stop action release, its stop_id and an acknowledgment of its reason. Who may release (%s).",
			len(visible), out.Repo, allStopStopIDs(visible), who)
	case allStopActionEngage:
		id := ""
		if out.Stop != nil {
			id = out.Stop.StopID
		}
		return fmt.Sprintf("Stop %s engaged on %s (audit sequence %d). Nothing new is admitted for the repository: host dispatch, merges, specialist jobs and operator review re-runs are refused repository_all_stop; in-flight stages and live merge-queue entries drain. Before restarting, check fishhawk_get_run_status shows no running stage. Release it with fishhawk_all_stop action release stop_id %s and an acknowledgment.",
			id, out.Repo, out.AuditSequence, id)
	case allStopActionRelease:
		id := ""
		if out.Stop != nil {
			id = out.Stop.StopID
		}
		done := fmt.Sprintf("Stop %s released on %s (audit sequence %d, basis %s).", id, out.Repo, out.AuditSequence, out.ReleaseBasis)
		if out.IdentityVerified != nil && !*out.IdentityVerified {
			done += " The release rested on a trivial gate predicate and is recorded identity_verified false."
		}
		if out.Frozen {
			return fmt.Sprintf("%s %d stop(s) still bind (%s): nothing new is admitted until each is released.",
				done, len(out.RemainingStops), allStopStopIDs(out.RemainingStops))
		}
		resume := "The merge queue's held fresh admissions resume now."
		if out.QueueResumeStarted != nil && !*out.QueueResumeStarted {
			resume = "The merge-queue base list could not be read, so held fresh admissions resume on the one-minute periodic pump."
		}
		return fmt.Sprintf("%s No stop binds your partition now. The host dispatcher can resume eligible parks. %s fishhawk_drive_run and slot waiters do NOT retry a stop refusal. Check fishhawk_get_run_status first. Inspect an already dispatched attempt even after release. Consider fishhawk_dispatch_stage only for a fresh eligible local park with no competing work.",
			done, resume)
	}
	return ""
}

// allStopRefusalHint names the move that resolves each backend refusal, so
// the tool error says what to do instead of only what failed. Empty for a
// code with no specific remedy (the error passes through verbatim). Pure so
// a table test pins it. Only repository_all_stop_unavailable depends on action:
// a failed engage or release is unconfirmed, not known to be unrecorded (#6631).
func allStopRefusalHint(code, action string) string {
	switch code {
	case "run_token_forbidden":
		return "a run-bound agent token cannot read, engage or release a repository all stop; use the operator session's human credential"
	case "insufficient_scope":
		return "the token lacks the scope: status needs read:runs, engage and release need write:runs"
	case "all_stop_agent_forbidden":
		return "an agent token (operator-agent, first-officer seat or host dispatcher, or a watch token with no resolved seat) cannot engage or release a stop (ADR-151 D5); use a human credential, or the officer of the watch's seat token holding all_stop"
	case "account_unresolved":
		return "this session has no resolved workspace account; sign in again (or use a human API token) and retry"
	case "all_stop_release_forbidden":
		return "only the owner who engaged the stop (the human, or for a watch-engaged stop the watch seat whose current grant generation engaged it if no applicable charter lease is active), or a captain-tier human in your own partition (the sitting captain, or a human meeting the repository's strictest human gate predicate), may release it; details.release_by names who may, and details.predicate_basis why you do not qualify"
	case "all_stop_not_found":
		return "no engaged stop with that id binds your partition on this repository; read the stops with fishhawk_all_stop action status"
	case "all_stop_already_released":
		return "the stop is already released; read what still binds with fishhawk_all_stop action status"
	case "validation_failed":
		return "repo must be owner/name or group/sub/project, reason and acknowledgment 1..1000 bytes after trimming, expires_at a future RFC 3339 time and stop_id a UUID"
	case "watch_grant_not_held":
		return "ask the captain for a watch seat with the all_stop grant"
	case "watch_repository_mismatch":
		return "use the exact repository bound to this watch seat"
	case "watch_all_stop_release_charter_lease":
		return "ask an authorized human with captain tier to release this watch stop while the charter lease is active"
	case "charter_lease_unverifiable":
		return "check lease status before retrying the watch release"
	case "watch_all_stop_expiry_required":
		return "the officer of the watch must give expires_at within the server's bound (details.max_expiry, setting FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY / --watch-all-stop-max-expiry); add one no later than details.latest_expires_at and retry"
	case "watch_all_stop_expiry_too_far":
		return "expires_at is beyond the server's officer-of-the-watch bound and is refused, never clamped; retry with an expires_at no later than details.latest_expires_at, or escalate to the captain for a longer stop"
	case "watch_all_stop_not_owned":
		return "the watch releases only a stop its seat's current grant generation engaged; a human-engaged stop, or one an earlier seat generation engaged, needs its owner or a captain-tier human: send the captain an escalation naming the stop_id"
	case "watch_notice_audience_unverifiable":
		return "the server could not read every run the stop binds, so it cannot notify them all and recorded nothing; retry, and escalate to the captain if it keeps failing"
	case "watch_all_stop_bound_invalid":
		return "the server's watch all-stop expiry bound (FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY / --watch-all-stop-max-expiry) is not a positive duration, so nothing was recorded; the host operator must fix the setting"
	case allStopUnavailableRefusalCode:
		switch action {
		case allStopActionEngage:
			return "The stop may already be in force. Read the status with fishhawk_all_stop action status, but do not assume that the repository is stopped. " +
				"Engaging again is safe, but if the first engage succeeded it adds a second stop. Each needs its own release. If the status cannot be read, retry the status read and check the backend log."
		case allStopActionRelease:
			return "The release may already be in force. Read the status with fishhawk_all_stop action status, but do not assume that the stop is released. " +
				"Release again if it is still engaged. Repeating a release for one stop_id never releases another stop. If the status cannot be read, retry the status read and check the backend log."
		}
		return "the backend could not read the all stop record, so it is unknown whether the repository is stopped; retry, and if it keeps failing read the backend log; until then do not rely on a stop"
	}
	return ""
}
