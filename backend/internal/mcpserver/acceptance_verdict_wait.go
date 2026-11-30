package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
)

// acceptance_verdict_wait.go closes the settle-before-verdict window on the MCP
// surfaces (E72.56 / #4072). The runner settles an acceptance stage
// `succeeded` with its trace upload and ships the acceptance verdict AFTER
// that (transcript, then POST /acceptance), so for a few seconds a settled
// acceptance stage carries no acceptance_outcome_recorded entry. Read in that
// window, the stage looks exactly like the #1574 / #3447 settled-outcome-unknown
// hole, whose recovery is fishhawk_retry_stage. This file holds the shared
// logic that tells the two apart:
//
//   - fishhawk_await_stage(acceptance) HOLDS a settled-succeeded release until
//     the verdict for the stage's LATEST attempt lands, bounded by the caller's
//     deadline and the in-flight window below (awaitAcceptanceVerdict).
//   - fishhawk_get_run_status / fishhawk_run_stage next_actions classify an
//     acceptance_verdict_pending state inside the window instead of the
//     retry-offering outcome-unknown arm (acceptanceVerdictSignal).
//
// The two surfaces read DIFFERENT audit windows and do not share one. The
// await_stage probe reads auditLimitMax (50) entries; get_run_status reads the
// CALLER's clamped audit_limit (default auditLimitDefault, 5), and run_stage
// reads runStageAuditWindow. So the probe can see a verdict the status
// snapshot's window has already aged out, and the reverse never matters: the
// get_run_status-derived sentinel fires only when NO verdict is visible in that
// snapshot's window and the stage settled inside the in-flight window, so a
// too-narrow window fails toward verdict_pending (wait/read), never toward
// retry or merge.

// acceptanceVerdictInFlightWindow is how long after an acceptance stage's
// ended_at a missing verdict is still read as IN FLIGHT rather than as the
// settled-outcome-unknown hole. The runner ships the verdict after the trace
// upload succeeds, and that ship opens a FRESH terminal-egress phase bounded by
// runner/internal/upload/upload.go DefaultTerminalEgressBudget (90s), so a
// verdict can legitimately land up to ~90s after the stage settles. 120s adds
// margin over that budget. The observed lag in #4072 was ~5s.
const acceptanceVerdictInFlightWindow = 120 * time.Second

// acceptanceAttemptDispositionSkipped names a latest attempt that the
// orchestrator auto-terminated as out of scope (E38.3): no verdict is recorded
// BY DESIGN, so the hold must release at once. The unshipped disposition reuses
// the acceptanceVerdictUnshipped sentinel.
const acceptanceAttemptDispositionSkipped = "skipped_out_of_scope"

// The two scenario-corpus persist report categories (E106.64 / #5307),
// MIRRORED as literals rather than imported from backend/internal/server, the
// #875 discipline every other audit category in this package follows. The
// runner writes exactly one of them per acceptance attempt AFTER it shipped the
// verdict: acceptance_scenarios_pushed when its corpus commit landed on the run
// branch, acceptance_scenarios_not_pushed {persist_outcome, push_attempted,
// reason, branch} on every other exit of the persist step.
const (
	auditCategoryAcceptanceScenariosPushed    = "acceptance_scenarios_pushed"
	auditCategoryAcceptanceScenariosNotPushed = "acceptance_scenarios_not_pushed"
)

// The scenarios_persist.outcome vocabulary (#5307). persist_pushed maps the
// acceptance_scenarios_pushed row; persist_skipped / persist_refused /
// persist_failed are the not-pushed row's persist_outcome; unknown is
// synthesized HERE when no row landed inside the persist window.
const (
	scenariosPersistPushed  = "persist_pushed"
	scenariosPersistSkipped = "persist_skipped"
	scenariosPersistRefused = "persist_refused"
	scenariosPersistFailed  = "persist_failed"
	scenariosPersistUnknown = "unknown"
)

// acceptanceRunnerAuthMethod is the auth_method the backend stamps on a row the
// runner wrote under its X-Fishhawk-Signature (authorizeAcceptance /
// recordAcceptanceScenariosNotPushed). Only a verdict carrying it is a
// runner-shipped verdict that a persist step follows, and only a persist row
// carrying it is authoritative (binding condition TT4).
const acceptanceRunnerAuthMethod = "ed25519"

// acceptanceScenariosPersistInFlightWindow is how long after a runner-shipped
// verdict row a missing persist row is still read as IN FLIGHT (pending) rather
// than unknown. It covers a token mint, a no-force git push with no explicit
// timeout on this path, and the runner's ShipPullRequest report bounded by
// upload.DefaultPushReportBudget (45s). A slower push releases as pending, then
// unknown — never as a misreport. The cost (binding condition TT8, accepted by
// the operator): a run-bound caller, which never sees not-pushed rows, and a
// runner older than #5307, which never sends them, wait up to this full window
// on EVERY non-push outcome, including a routine persist_skipped.
const acceptanceScenariosPersistInFlightWindow = 180 * time.Second

// acceptancePersistAuditPageLimit / acceptancePersistAuditMaxPages bound the
// dedicated category reads fishhawk_get_run_status issues (binding condition
// TT3). The per-run audit endpoint pages sequence-ASCENDING, so the newest rows
// are on the LAST page: the walk follows next_cursor to the end, and fails
// closed (the block is omitted) on cap exhaustion or a non-advancing cursor
// rather than classifying a possibly stale first page.
const (
	acceptancePersistAuditPageLimit = 500
	acceptancePersistAuditMaxPages  = 20
)

// acceptanceAttemptVerdict is what one probe of the audit chain established
// about the LATEST attempt of one acceptance stage.
//
//   - Determined false: the slice was exhausted before any stage-scoped
//     acceptance signal was found (the entries aged out of the window, or the
//     read failed) — the probe cannot tell an in-flight verdict from a missing
//     one.
//   - Determined true with Verdict set: the attempt's verdict is recorded.
//   - Determined true with Disposition set: a named non-verdict outcome — the
//     verdict ship FAILED (acceptanceVerdictUnshipped) or the stage was
//     auto-terminated out of scope (acceptanceAttemptDispositionSkipped).
//   - Determined true with neither: the newest signal is the attempt's own
//     dispatch / reopen ANCHOR, so the latest attempt has not shipped a verdict.
//
// With a Verdict, the probe also carries the verdict row's Sequence and
// backend-stamped ts (VerdictSequence / VerdictAt), whether a scenario-corpus
// persist step FOLLOWS it (PersistExpected, #5307: a runner-shipped verdict, so
// its payload carries an artifact_id AND auth_method ed25519 — the orchestrator
// short-circuit writes no artifact_id and a bearer-shipped verdict runs no
// persist step), and the attempt's authoritative persist row when one sits
// above the verdict (Persist).
type acceptanceAttemptVerdict struct {
	Determined      bool
	Verdict         string
	Disposition     string
	VerdictSequence int64
	VerdictAt       time.Time
	PersistExpected bool
	Persist         *acceptanceScenariosPersist
}

// acceptanceAttemptVerdictIn walks the audit entries for stageID newest-first
// and returns the first acceptance signal it meets. It copies and sorts by
// Sequence DESCENDING, so it does not depend on the endpoint's ordering, and it
// ignores every entry not scoped to stageID (each writer — the dispatch anchors,
// acceptance_reopened, handleShipAcceptance, the reap-failure marker and the
// orchestrator's skip marker — stage-scopes its entry). An anchor found ABOVE
// any outcome means the latest attempt has not shipped: an older outcome below
// it is a PRIOR attempt's verdict and is deliberately not returned.
//
// The walk also remembers the NEWEST authoritative scenario-corpus persist row
// (#5307) it passes before reaching the attempt's verdict, and attaches it to
// that verdict. A persist row BELOW the verdict belongs to a prior attempt and
// is never reached; one above an anchor is never attached, because the anchor
// returns first. A persist row not written with the runner signature
// (auth_method ed25519) is ignored (binding condition TT4).
func acceptanceAttemptVerdictIn(entries []AuditEntry, stageID string) acceptanceAttemptVerdict {
	sorted := append([]AuditEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Sequence > sorted[j].Sequence })
	var persist *acceptanceScenariosPersist
	for _, e := range sorted {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		switch e.Category {
		case auditCategoryAcceptanceScenariosPushed, auditCategoryAcceptanceScenariosNotPushed:
			if persist == nil {
				persist = scenariosPersistFromEntry(e)
			}
		case auditCategoryAcceptanceOutcomeRecorded:
			v := acceptanceAttemptVerdict{
				Determined:      true,
				Verdict:         acceptancePayloadString(e.Payload, "verdict"),
				VerdictSequence: e.Sequence,
				VerdictAt:       e.Timestamp,
				PersistExpected: acceptancePayloadString(e.Payload, "artifact_id") != "" &&
					acceptancePayloadString(e.Payload, "auth_method") == acceptanceRunnerAuthMethod,
			}
			if v.PersistExpected {
				v.Persist = persist
			}
			return v
		case auditCategoryAcceptanceVerdictUnshipped:
			return acceptanceAttemptVerdict{Determined: true, Disposition: acceptanceVerdictUnshipped}
		case auditCategoryAcceptanceSkippedOutOfScope:
			return acceptanceAttemptVerdict{Determined: true, Disposition: acceptanceAttemptDispositionSkipped}
		case auditCategoryAcceptanceDispatched, categoryAcceptanceReopened:
			return acceptanceAttemptVerdict{Determined: true}
		}
	}
	return acceptanceAttemptVerdict{}
}

// scenariosPersistFromEntry maps one persist row to the scenarios_persist
// block, or nil when the row is not authoritative: not written with the runner
// signature (TT4). pushed carries head_sha, base_sha and branch; not_pushed
// carries persist_outcome, push_attempted, branch and the UNTRUSTED reason
// (redacted, control-stripped and bounded by the backend, and never
// interpolated into a message).
func scenariosPersistFromEntry(e AuditEntry) *acceptanceScenariosPersist {
	if acceptancePayloadString(e.Payload, "auth_method") != acceptanceRunnerAuthMethod {
		return nil
	}
	p := &acceptanceScenariosPersist{Branch: acceptancePayloadString(e.Payload, "branch")}
	if e.Category == auditCategoryAcceptanceScenariosPushed {
		p.Outcome = scenariosPersistPushed
		p.HeadSHA = acceptancePayloadString(e.Payload, "head_sha")
		p.BaseSHA = acceptancePayloadString(e.Payload, "base_sha")
		return p
	}
	p.Outcome = acceptancePayloadString(e.Payload, "persist_outcome")
	p.Reason = acceptancePayloadString(e.Payload, "reason")
	if m, ok := e.Payload.(map[string]any); ok {
		p.PushAttempted, _ = m["push_attempted"].(bool)
	}
	return p
}

// scenariosPersistFor is the ONE classifier both surfaces call
// (fishhawk_await_stage's hold release and fishhawk_get_run_status), so they
// cannot disagree on the same audit state (#5307 SS2). It returns nil when no
// persist step follows the verdict (!PersistExpected), a copy of the attempt's
// persist row when one landed, and otherwise {pending:true} while now is before
// the persist window closes and {outcome:unknown} after it. The window is
// anchored on the verdict row's backend-stamped ts and clamped by
// acceptanceVerdictHoldUntil (the #3048 skew discipline), so a backend clock
// far behind can only turn a fresh verdict into unknown — which still tells the
// caller to read the audit before acting.
func scenariosPersistFor(attempt acceptanceAttemptVerdict, now time.Time, window time.Duration) *acceptanceScenariosPersist {
	if !attempt.PersistExpected {
		return nil
	}
	if attempt.Persist != nil {
		p := *attempt.Persist
		return &p
	}
	var at *time.Time
	if !attempt.VerdictAt.IsZero() {
		v := attempt.VerdictAt
		at = &v
	}
	if now.Before(acceptanceVerdictHoldUntil(at, now, window)) {
		return &acceptanceScenariosPersist{Pending: true}
	}
	return &acceptanceScenariosPersist{Outcome: scenariosPersistUnknown}
}

// acceptanceVerdictHoldUntil is the instant the in-flight window closes: the
// stage's backend-stamped ended_at plus window, CLAMPED to [now, now+window].
// ended_at is stamped by the backend's clock and now is this process's, so the
// clamp is what bounds cross-clock skew in BOTH directions (the AGENTS.md #3048
// class): a backend clock ahead of this host can never make the hold longer
// than one window, and one behind can never make it negative. A nil ended_at
// (an older backend, or a stage that never stamped one) holds a full window
// from now.
func acceptanceVerdictHoldUntil(endedAt *time.Time, now time.Time, window time.Duration) time.Time {
	ceiling := now.Add(window)
	if endedAt == nil {
		return ceiling
	}
	until := endedAt.Add(window)
	if until.Before(now) {
		return now
	}
	if until.After(ceiling) {
		return ceiling
	}
	return until
}

// acceptanceVerdictSignal is the verdict string BOTH nextActionsFor call sites
// (getRunStatus, runStage) hand the classifier. A visible verdict (or the #3447
// unshipped sentinel) passes through unchanged. Otherwise it returns the
// acceptanceVerdictPending sentinel iff the acceptance stage is `succeeded`,
// carries an ended_at, and settled inside the in-flight window — and "" in
// every other case, including:
//
//   - an acceptance_skipped_out_of_scope marker in the window (binding
//     condition C1 on #4072): an out-of-scope skip writes NO outcome row by
//     design, and the classifier's acceptance_skipped_out_of_scope arms key on
//     an EMPTY verdict, so a sentinel here would shadow that merge-eligible
//     disposition with a wait;
//   - a nil ended_at: without the stamp the window cannot be anchored, so the
//     surface keeps its pre-#4072 outcome-unknown reading.
func acceptanceVerdictSignal(recent []AuditEntry, stages []Stage, now time.Time) string {
	if v := latestAcceptanceVerdict(recent); v != "" {
		return v
	}
	if acceptanceSkippedOutOfScopeIn(recent) {
		return ""
	}
	acc := stageByType(stages, "acceptance")
	if acc == nil || acc.State != "succeeded" || acc.EndedAt == nil {
		return ""
	}
	if now.Before(acceptanceVerdictHoldUntil(acc.EndedAt, now, acceptanceVerdictInFlightWindow)) {
		return acceptanceVerdictPending
	}
	return ""
}

// acceptanceAttemptVerdictFor is the BEST-EFFORT probe: ONE recent-audit read
// at auditLimitMax, classified by acceptanceAttemptVerdictIn. A read error
// returns Determined=false and never fails the wait — losing the verdict
// confirmation is strictly cheaper than failing a wait that may have been held
// for hours (the awaitStageRunTerminalBackstop / fixupRecoveryFor discipline).
func (r *runResolver) acceptanceAttemptVerdictFor(ctx context.Context, runID, stageID uuid.UUID) acceptanceAttemptVerdict {
	entries, err := r.api.ListRecentRunAudit(ctx, runID, auditLimitMax)
	if err != nil {
		return acceptanceAttemptVerdict{}
	}
	return acceptanceAttemptVerdictIn(entries, stageID.String())
}

// acceptanceVerdictHold is the outcome of awaitAcceptanceVerdict. Verdict or
// Disposition is set when a probe found one; otherwise Pending reports whether
// the release is still UNCONFIRMED (true) or a confirmed absence past the
// in-flight window (false). Pending keeps its #4072 meaning: it is about the
// VERDICT only. Persist is the #5307 scenario-corpus persist block for a
// runner-shipped verdict (nil otherwise), computed by scenariosPersistFor; its
// Superseded flag marks a latched verdict a newer attempt replaced (TT6).
type acceptanceVerdictHold struct {
	Verdict     string
	Disposition string
	Pending     bool
	Persist     *acceptanceScenariosPersist
}

// awaitAcceptanceVerdict holds a settled-succeeded acceptance release until the
// latest attempt's verdict lands AND, for a runner-shipped verdict, until that
// attempt's scenario-corpus persist row lands (#5307). It probes immediately
// and re-probes on r.reviewPollInterval until the release instant or ctx is
// done, with one final probe at the release instant.
//
// Before a verdict lands the behaviour is the #4072 hold: release at
// min(deadline, holdUntil) where holdUntil is the verdict in-flight window
// after ended_at; any probe carrying a disposition returns at once.
//
// The FIRST probe that yields a verdict is LATCHED (SS3). A verdict that no
// persist step follows (!PersistExpected), or one whose persist row is already
// visible, returns at once. Otherwise the release instant becomes
// min(deadline, persist window after the verdict row's ts) and the loop polls
// on with the latch held:
//
//   - a probe that errors (Determined false) keeps the latch;
//   - a cancelled ctx — on the await_stage poll path the caller deadline cancels
//     it — breaks the loop and returns the latch;
//   - a probe whose newest signal is a NEWER anchor, a disposition, or a verdict
//     with a different sequence releases at once with Persist.Superseded set
//     (TT6): the latched verdict belongs to an attempt that is no longer the
//     latest;
//   - a probe showing the latched attempt's persist row returns it.
//
// Every latched release returns the latched verdict with Persist from
// scenariosPersistFor(latched, now, window): pending before the persist window
// closes, unknown after it.
//
// deadline is the CALLER's: start + the clamped timeout from
// clampAwaitTimeoutHeartbeat. A cancelled probe is undetermined and never an
// error.
func (r *runResolver) awaitAcceptanceVerdict(ctx context.Context, runID, stageID uuid.UUID, endedAt *time.Time, deadline time.Time) acceptanceVerdictHold {
	window := r.acceptanceVerdictWindow
	if window <= 0 {
		window = acceptanceVerdictInFlightWindow
	}
	persistWindow := r.acceptancePersistWindowOrDefault()
	interval := r.reviewPollInterval
	if interval <= 0 {
		interval = defaultReviewPollInterval
	}
	holdUntil := acceptanceVerdictHoldUntil(endedAt, time.Now(), window)
	release := holdUntil
	if deadline.Before(release) {
		release = deadline
	}

	var last acceptanceAttemptVerdict
	var latched *acceptanceAttemptVerdict
	for {
		last = r.acceptanceAttemptVerdictFor(ctx, runID, stageID)
		if latched == nil {
			if last.Verdict != "" || last.Disposition != "" {
				if last.Verdict == "" || !last.PersistExpected || last.Persist != nil {
					return acceptanceVerdictHold{Verdict: last.Verdict, Disposition: last.Disposition,
						Persist: scenariosPersistFor(last, time.Now(), persistWindow)}
				}
				v := last
				latched = &v
				release = acceptanceVerdictHoldUntil(&v.VerdictAt, time.Now(), persistWindow)
				if deadline.Before(release) {
					release = deadline
				}
			}
		} else if last.Determined {
			if last.Verdict == "" || last.VerdictSequence != latched.VerdictSequence {
				persist := scenariosPersistFor(*latched, time.Now(), persistWindow)
				persist.Superseded = true
				return acceptanceVerdictHold{Verdict: latched.Verdict, Persist: persist}
			}
			if last.Persist != nil {
				return acceptanceVerdictHold{Verdict: latched.Verdict, Persist: scenariosPersistFor(last, time.Now(), persistWindow)}
			}
		}
		remaining := time.Until(release)
		if remaining <= 0 || ctx.Err() != nil {
			break
		}
		if remaining > interval {
			remaining = interval
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	if latched != nil {
		return acceptanceVerdictHold{Verdict: latched.Verdict, Persist: scenariosPersistFor(*latched, time.Now(), persistWindow)}
	}
	return acceptanceVerdictHold{Pending: !last.Determined || time.Now().Before(holdUntil)}
}

// acceptancePersistWindowOrDefault is the injectable persist window: the
// resolver's acceptancePersistWindow when set (tests), else
// acceptanceScenariosPersistInFlightWindow.
func (r *runResolver) acceptancePersistWindowOrDefault() time.Duration {
	if r.acceptancePersistWindow > 0 {
		return r.acceptancePersistWindow
	}
	return acceptanceScenariosPersistInFlightWindow
}

// errAcceptancePersistAuditWalk names a dedicated category walk that could not
// reach the end of the category: a non-advancing cursor or the page cap.
var errAcceptancePersistAuditWalk = errors.New("acceptance persist audit walk incomplete")

// listAcceptanceAuditCategory reads EVERY row of one category for the run
// (optionally narrowed to one stage) by following the per-run endpoint's
// next_cursor to the end (TT3): the endpoint pages sequence-ascending, so a
// single page holds the OLDEST rows and would hide the newest verdict, anchor
// or persist row. A read error, a non-advancing cursor or the page cap returns
// an error, never a partial slice.
func (r *runResolver) listAcceptanceAuditCategory(ctx context.Context, runID uuid.UUID, category, stageID string) ([]AuditEntry, error) {
	cursor := ""
	var all []AuditEntry
	for page := 0; page < acceptancePersistAuditMaxPages; page++ {
		items, next, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{
			Category: category,
			StageID:  stageID,
			Limit:    acceptancePersistAuditPageLimit,
			Cursor:   cursor,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if next == "" {
			return all, nil
		}
		if next == cursor {
			return nil, fmt.Errorf("%w: %s cursor did not advance", errAcceptancePersistAuditWalk, category)
		}
		cursor = next
	}
	return nil, fmt.Errorf("%w: %s exceeds %d pages", errAcceptancePersistAuditWalk, category, acceptancePersistAuditMaxPages)
}

// acceptanceScenariosPersistFor is fishhawk_get_run_status's scenarios_persist
// read (#5307 SS4). It never touches the recent slice, so the caller's
// audit_limit cannot age the block out. Gated on an acceptance stage in state
// succeeded and on outcomes (the shared acceptance_outcome_recorded read, also
// used by acceptanceTranscriptFrom) carrying a runner-shipped newest verdict for
// that stage; only then does it read the attempt anchors (acceptance_dispatched,
// acceptance_reopened — TT2) and the two persist categories, all stage-scoped
// and cursor-followed. The merged rows are classified by the SAME
// acceptanceAttemptVerdictIn walk and scenariosPersistFor classifier the
// await_stage hold uses, so an anchor above the newest verdict omits the block
// and a prior attempt's persist row is never shown. Any read error leaves the
// block nil and never fails the snapshot.
func (r *runResolver) acceptanceScenariosPersistFor(ctx context.Context, runID uuid.UUID, stages []Stage, outcomes []AuditEntry, outcomesErr error, now time.Time) *acceptanceScenariosPersist {
	acc := stageByType(stages, "acceptance")
	if acc == nil || acc.State != "succeeded" || outcomesErr != nil {
		return nil
	}
	if !acceptanceAttemptVerdictIn(outcomes, acc.ID).PersistExpected {
		return nil
	}
	merged := append([]AuditEntry(nil), outcomes...)
	for _, category := range []string{
		auditCategoryAcceptanceDispatched,
		categoryAcceptanceReopened,
		auditCategoryAcceptanceScenariosPushed,
		auditCategoryAcceptanceScenariosNotPushed,
	} {
		rows, err := r.listAcceptanceAuditCategory(ctx, runID, category, acc.ID)
		if err != nil {
			return nil
		}
		merged = append(merged, rows...)
	}
	attempt := acceptanceAttemptVerdictIn(merged, acc.ID)
	if attempt.Verdict == "" {
		return nil
	}
	return scenariosPersistFor(attempt, now, r.acceptancePersistWindowOrDefault())
}
