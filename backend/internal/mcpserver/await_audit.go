package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// AwaitAuditInput is the fishhawk_await_audit tool's input schema (#962).
// since_sequence is the anchor that makes the wait race-free: only an
// entry whose audit Sequence is strictly greater than it resolves the
// wait, so a stale pre-anchor entry (e.g. the pre-fix-up
// implement_reviewed verdict, #894) can never be returned as the answer.
type AwaitAuditInput struct {
	RunID    string `json:"run_id" jsonschema:"the Fishhawk run UUID"`
	Category string `json:"category" jsonschema:"the audit category to wait for (e.g. 'implement_reviewed', 'fixup_pushed'). Provide this OR categories (or both — they union). An unknown/misspelled category is rejected up front with the nearest known categories unless allow_unknown is set"`
	// Categories is the plural, OR-semantics form (#1764): the wait
	// resolves on the FIRST audit entry (lowest sequence) matching ANY of
	// the listed categories past the anchor, in one call. Unioned with the
	// singular Category. Use it when one wait must resolve across several
	// anchors — e.g. awaiting either implement_reviewed OR fixup_pushed.
	Categories     []string `json:"categories,omitempty" jsonschema:"OR-semantics list of audit categories; the wait resolves on the first entry matching ANY of them past the anchor. Unioned with category. Each is validated against the known-category registry unless allow_unknown is set"`
	SinceSequence  int64    `json:"since_sequence,omitempty" jsonschema:"only an entry with sequence strictly greater than this resolves the wait (default 0 = the next entry of the category). Anchor it at the sequence of the event you are waiting past — e.g. the fixup_pushed entry's sequence when waiting for the post-fix-up implement_reviewed verdict"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"how long to wait before returning 'timeout' (default 360). Cap is 600 by default, raised to 7200 when long_wait=true OR your MCP client supplied a progressToken. On timeout, re-call with since_sequence = the returned latest_sequence to resume with no gap"`
	// LongWait makes the raised 7200s timeout cap REACHABLE from a tool call
	// (#2490): the progressToken path is client-supplied MCP request metadata an
	// agent cannot set, so this boolean is the caller-settable knob that unlocks
	// the same cap.
	LongWait bool `json:"long_wait,omitempty" jsonschema:"unlock the 7200s timeout cap WITHOUT a progressToken (default false = 600s cap). There is no keep-alive on this path, so your MCP client's own idle timeout may still cut the call short — but the wait holds no state and is resumable, so a cut-short call is a safe no-op to re-issue"`
	// AllowUnknown bypasses the known-category validation (#1764) for a
	// category legitimately absent from the curated registry. Default false:
	// an unknown category is rejected up front (no wait armed) naming the
	// nearest known categories, so a misspelled or wrong-surface string
	// (e.g. the runner-log event 'scope_amendment_pending' vs the audit
	// category 'scope_amendment_requested') can never silently arm an
	// unsatisfiable wait that blocks the full timeout.
	AllowUnknown bool `json:"allow_unknown,omitempty" jsonschema:"bypass the known-category validation for a category not in the curated registry; default false rejects an unknown category up front with the nearest known categories"`
	// IncludeIssueContext / IncludeReviewProse opt the heavy free-text
	// back into the returned entry's payload. Both default false: the
	// compact default strips reviewer free_form and issue-context
	// body/comments from the found entry's payload while retaining the
	// verdict/severity/category keys (#1727).
	IncludeIssueContext bool `json:"include_issue_context,omitempty" jsonschema:"include the found entry's issue-context body + comments in its payload; omitted by default to stay within the tool-result token budget"`
	IncludeReviewProse  bool `json:"include_review_prose,omitempty" jsonschema:"include the found entry's reviewer free_form prose in its payload; omitted by default to stay within the tool-result token budget. Verdicts/severities/concern keys are always present regardless of this flag"`
}

// AwaitAuditOutput is the fishhawk_await_audit response. Status is one of:
//
//   - "amendment_pending" — decide on the filing run, then resume at the same cursor.
//   - "found"        — an entry with the requested category and sequence >
//     since_sequence landed; Entry carries it.
//   - "timeout"      — nothing landed within the window. LatestSequence is
//     the gapless re-arm anchor: re-calling with since_sequence =
//     latest_sequence cannot skip an entry.
//   - "run_terminal" — the run reached a terminal state (succeeded /
//     failed / cancelled) while the wait was pending (ADR-036 backstop);
//     a final since-anchored read found nothing, so the entry will most
//     likely never land. Do not re-arm blindly.
type AwaitAuditOutput struct {
	amendmentOutput
	Status string `json:"status" jsonschema:"one of found, timeout, run_terminal, amendment_pending"`
	// Entry is the matched audit entry, present only on status=found.
	Entry *AuditEntry `json:"entry,omitempty" jsonschema:"the matched audit entry; present only on status=found"`
	// LatestSequence is always set: the matched entry's sequence on
	// found; otherwise the highest matching-category sequence observed
	// (== since_sequence when nothing landed) — the gapless re-arm anchor.
	LatestSequence      int64   `json:"latest_sequence" jsonschema:"the matched entry's sequence on found; otherwise the gapless re-arm anchor (== since_sequence when nothing landed). Re-call with since_sequence set to this value to resume the wait with no gap"`
	WaitedSeconds       float64 `json:"waited_seconds" jsonschema:"elapsed wall time spent waiting"`
	Message             string  `json:"message,omitempty" jsonschema:"actionable explanation on timeout, run_terminal or amendment_pending"`
	PollIntervalSeconds int     `json:"poll_interval_seconds,omitempty" jsonschema:"server-suggested cadence (seconds) for switching to fishhawk_get_run_status polling; present only on the timeout status"`
	// Heartbeat reports whether the CLIENT supplied a progressToken and a
	// per-tick keep-alive was therefore emitted (#2490). A false value is the
	// operator's evidence their client does not supply one, so the raised cap is
	// reachable only via long_wait. Present on every return path.
	Heartbeat bool `json:"heartbeat" jsonschema:"true when your MCP client supplied a progressToken and a per-tick keep-alive was emitted; false means it did not (use long_wait to reach the raised timeout cap)"`
	// TimeoutCapSeconds is the timeout cap actually applied to this call: 7200
	// when long_wait or a progressToken was in effect, else 600 (#2490).
	// Present on every return path.
	TimeoutCapSeconds int `json:"timeout_cap_seconds" jsonschema:"the timeout cap actually applied to this call (600 by default, 7200 when long_wait or a progressToken was in effect)"`
}

// registerAwaitAudit wires the fishhawk_await_audit tool (#962): the
// sequence-anchored await primitive underlying the category-specific
// waits. Read-only per ADR-021 — the primary audit poll runs independently
// of advisory amendment discovery.
func registerAwaitAudit(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_await_audit",
		Description: strings.TrimSpace(`
Block until the next audit entry with the given category and sequence >
since_sequence lands for a run, and return that entry. This is the
sequence-anchored await primitive (#962) that replaces hand-rolled audit
poll loops: anchoring at a known sequence makes the wait race-free.

The anchoring contract: an event that happens AFTER another event always
has a strictly greater audit sequence. So "the review after the fix-up"
is the implement_reviewed entry with sequence > the fixup_pushed entry's
sequence — pass that as since_sequence and a stale pre-fix-up verdict
can never satisfy the wait (the #894 class of stale-read race).

Statuses:
  - "amendment_pending" — before a match, a scope request on this run,
                     its campaign or a visible workspace run can interrupt.
                     Use fishhawk_decide_scope_amendment on the filing run
                     (pending_amendment_run_id), then re-arm at the same
                     since_sequence. A partial scan can miss requests.
  - "found"        — Entry carries the matched audit entry;
                     latest_sequence is its sequence.
  - "timeout"      — nothing landed within the window. Gapless re-arm:
                     re-call with since_sequence = the returned
                     latest_sequence (== your anchor when nothing
                     landed) and no entry can be skipped. The wait holds
                     no server state, so a cut-short call is a safe
                     no-op to re-issue.
  - "run_terminal" — the run reached succeeded/failed/cancelled while
                     waiting (the ADR-036 non-stranding backstop); a
                     final anchored read found nothing. The entry will
                     most likely never land — do not re-arm blindly;
                     check fishhawk_get_run_status first. EXCEPTION
                     (#1915): a wait on a review verdict (plan_reviewed /
                     implement_reviewed) whose review is still in flight
                     keeps polling instead — the verdict is recorded with
                     no run-state guard, so it WILL land despite the
                     terminal run. A failed final audit or in-flight read
                     keeps polling until a result, amendment or timeout.

Inputs:
  - run_id          (required) — Fishhawk run UUID.
  - category        — audit category to wait for. Provide this OR
                      categories (or both — they union). An unknown or
                      misspelled category is REJECTED up front (no wait
                      armed) naming the nearest known categories, so a
                      wrong-surface string like the runner-log event
                      'scope_amendment_pending' (vs the audit category
                      'scope_amendment_requested') can never silently arm
                      an unsatisfiable wait that blocks the full timeout.
  - categories      — OR-semantics list; the wait resolves on the FIRST
                      entry (lowest sequence) matching ANY listed category
                      past the anchor, in one call. Unioned with category.
  - allow_unknown   — bypass the known-category validation for a category
                      legitimately absent from the curated registry
                      (default false).
  - since_sequence  — anchor; default 0 waits for the next entry of the
                      category regardless of history.
  - long_wait       — unlock the 7200s cap from a tool call (default false).
  - timeout_seconds — default 360; cap 600, or 7200 when long_wait=true OR a
                      progressToken is present.

Raising the timeout cap (#1963, #2490): the default cap is 600s; it rises to
7200s (2h) so one call can wait out a full implement pass or review round.
There are two ways to reach the raised cap, and only one is settable from a
tool call:

  - long_wait:true — the REACHABLE knob. Set it plus timeout_seconds up to 7200.
    There is no keep-alive on this path, so your MCP client's own idle timeout
    may still cut the call short — a safe no-op to re-issue, since the wait holds
    no state (the gapless re-arm contract is unchanged).
  - a progressToken — this is MCP request metadata
    supplied by your MCP client, not a tool input; you cannot set it from a tool
    call, and whether your client sends one depends on the client
    implementation. When present it also drives an MCP notifications/progress
    keep-alive once per poll tick (category + anchor + elapsed) that resets the
    client's idle clock. The response's heartbeat field reports whether yours did.

WITHOUT either the 600s cap and the gapless re-arm contract are unchanged.

The returned entry's payload is compact by default (#1727): oversized
free-text — reviewer free_form prose and issue-context body/comments —
is stripped to stay within the tool-result token budget, while the
verdict/severity/category keys are always retained. Set
include_review_prose=true or include_issue_context=true to restore the
full payload.

Re-polling fishhawk_get_run_status remains the authoritative fallback
path (ADR-037); this tool blocks that poll for you when you would
rather wait synchronously than loop yourself.
`),
	}, resolver.awaitAudit)
}

// awaitAudit is the tool handler. Mirrors awaitReview's structure: a
// fast-path read, then a poll on the injectable reviewPollInterval under
// a clamped deadline, with the ADR-036 run-terminal backstop checked once
// before the loop and on each still-empty tick.
func (r *runResolver) awaitAudit(ctx context.Context, req *mcp.CallToolRequest, in AwaitAuditInput) (*mcp.CallToolResult, AwaitAuditOutput, error) {
	runID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, AwaitAuditOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}
	cats := requestedCategories(in)
	if len(cats) == 0 {
		return nil, AwaitAuditOutput{}, fmt.Errorf("provide at least one non-empty audit category via category or categories (e.g. 'implement_reviewed')")
	}
	if in.SinceSequence < 0 {
		return nil, AwaitAuditOutput{}, fmt.Errorf("since_sequence must be >= 0; got %d", in.SinceSequence)
	}
	// Fail loud on an unknown category BEFORE arming the wait (#1764): a
	// misspelled or wrong-surface string would otherwise block the full
	// timeout on an unsatisfiable wait. allow_unknown bypasses the check.
	if !in.AllowUnknown {
		if err := validateKnownCategories(cats); err != nil {
			return nil, AwaitAuditOutput{}, err
		}
	}

	// Progress heartbeat (#1963): capture the client-supplied progressToken
	// exactly as awaitReview / drive_run do (nil-guarding req and req.Params). A
	// token unlocks the 7200s cap AND a per-tick keep-alive; long_wait unlocks the
	// same cap from a tool call WITHOUT emitting (#2490); neither keeps the
	// byte-identical 360/600 contract. Opt-in per the MCP spec: no token (or no
	// session) => no emission — long_wait must NOT cause an emission.
	var progToken any
	if req != nil && req.Params != nil {
		progToken = req.Params.GetProgressToken()
	}
	heartbeat := progToken != nil
	capSeconds := effectiveAwaitCap(heartbeat, in.LongWait)
	timeout := clampAwaitTimeoutHeartbeat(in.TimeoutSeconds, heartbeat, in.LongWait)
	start := time.Now()
	ctx, cancel := context.WithDeadline(ctx, start.Add(time.Duration(timeout)*time.Second))
	probe := amendmentProbe{r: r, anchor: runID}
	defer func() {
		cancel()
		probe.wg.Wait()
	}()

	primary := func(ctx context.Context) (AwaitAuditOutput, bool, error) {
		entry, err := r.nextAuditEntry(ctx, runID, cats, in.SinceSequence, in.AllowUnknown)
		if err != nil {
			return AwaitAuditOutput{}, false, err
		}
		if entry != nil {
			return awaitAuditFoundOutput(entry, in, cats, start, heartbeat, capSeconds), true, nil
		}
		out, done := r.awaitAuditRunTerminalBackstop(ctx, runID, in, cats, start, heartbeat, capSeconds)
		return out, done, nil
	}
	timedOut := func() AwaitAuditOutput {
		return awaitAuditTimeoutOutput(in, cats, timeout, start, heartbeat, capSeconds)
	}

	out, done, err := primary(ctx)
	if waitExpired(ctx) {
		return nil, timedOut(), nil
	}
	if err != nil {
		return nil, AwaitAuditOutput{}, fmt.Errorf("list audit: %w", err)
	}
	if done {
		return nil, out, nil
	}

	interval := r.reviewPollInterval
	if interval <= 0 {
		interval = defaultReviewPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	amendmentRelease := probe.start
	var ready <-chan *amendmentHit
	ready = amendmentRelease(ctx)
	pollCtx := ctx
	var progress float64
	for !waitExpired(pollCtx) {
		select {
		case <-pollCtx.Done():
			return nil, timedOut(), nil
		case hit := <-ready:
			ready = nil
			if hit == nil || waitExpired(pollCtx) {
				continue
			}
			// A conclusive primary read wins. Failure or expiry of this extra
			// check alone must not erase a confirmed filing.
			child, stop := awaitChild(pollCtx, defaultReviewPollInterval, 2)
			out, done, err := primary(child)
			confirmed := err == nil && done && !waitExpired(child)
			stop()
			if waitExpired(pollCtx) {
				return nil, timedOut(), nil
			}
			if confirmed {
				return nil, out, nil
			}
			fields, msg := hit.output(fmt.Sprintf("The audit wait for %s on run %s since_sequence %d", categoriesDisplay(cats), runID, in.SinceSequence), runID)
			return nil, AwaitAuditOutput{
				amendmentOutput:   fields,
				Status:            "amendment_pending",
				LatestSequence:    in.SinceSequence,
				Message:           msg,
				WaitedSeconds:     time.Since(start).Seconds(),
				Heartbeat:         heartbeat,
				TimeoutCapSeconds: capSeconds,
			}, nil
		case <-ticker.C:
			if waitExpired(pollCtx) {
				return nil, timedOut(), nil
			}
			if progToken != nil && req != nil && req.Session != nil {
				progress++
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: progToken,
					Progress:      progress,
					Message:       awaitAuditProgressMessage(cats, in.SinceSequence, time.Since(start)),
				})
			}
			out, done, err := primary(pollCtx)
			if waitExpired(pollCtx) {
				return nil, timedOut(), nil
			}
			if err != nil {
				return nil, AwaitAuditOutput{}, fmt.Errorf("poll audit: %w", err)
			}
			if done {
				return nil, out, nil
			}
			if ready == nil {
				ready = amendmentRelease(pollCtx)
			}
		}
	}
	return nil, timedOut(), nil
}

// requestedCategories is the deduplicated, trimmed union of the singular
// Category and the plural Categories inputs, in a stable sorted order.
// Empty/blank entries are dropped, so an all-blank input yields an empty
// slice (the caller rejects it).
func requestedCategories(in AwaitAuditInput) []string {
	seen := make(map[string]struct{})
	for _, c := range append([]string{in.Category}, in.Categories...) {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		seen[c] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// validateKnownCategories rejects the first category not in the curated
// registry (#1764) with an actionable error naming the nearest known
// categories, so an unknown/misspelled category never arms a wait.
func validateKnownCategories(cats []string) error {
	for _, c := range cats {
		if !audit.IsKnownCategory(c) {
			return fmt.Errorf("category %q is not a known audit category. Did you mean one of: %s? "+
				"Pass allow_unknown=true to await it anyway",
				c, strings.Join(audit.SuggestCategories(c, 4), ", "))
		}
	}
	return nil
}

// nextAuditEntry fetches the lowest-sequence audit entry for the run
// matching ANY of the given categories with sequence > sinceSeq, or nil
// when none exists yet (#1764 multi-category OR). Per category Limit=1
// suffices because the endpoint is sequence-ascending and the anchor filter
// applies before pagination server-side; the OR-winner is the minimum of
// each category's first past-anchor entry. A single category reduces to the
// prior single-query behavior. allowUnknown threads through so the tool's
// own polling calls for an operator-approved unknown category are not
// re-rejected by the endpoint's known-category validation.
func (r *runResolver) nextAuditEntry(ctx context.Context, runID uuid.UUID, cats []string, sinceSeq int64, allowUnknown bool) (*AuditEntry, error) {
	var best *AuditEntry
	for _, category := range cats {
		entries, _, err := r.api.ListRunAudit(ctx, runID, ListRunAuditFilter{
			Category:      category,
			SinceSequence: sinceSeq,
			Limit:         1,
			AllowUnknown:  allowUnknown,
		})
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			continue
		}
		if best == nil || entries[0].Sequence < best.Sequence {
			e := entries[0]
			best = &e
		}
	}
	return best, nil
}

// awaitAuditRunTerminalBackstop resolves the wait when the run itself has
// reached a terminal state while the entry is still pending (ADR-036): the
// entry will most likely never land, so holding the session open to the
// deadline would strand the caller. It performs ONE final since-anchored
// read before resolving — some categories (e.g. run-completion entries)
// land at or just after the terminal transition, and that read must win
// over the backstop. Returns (output, true) to resolve the wait; (zero,
// false) to keep polling. An inconclusive GetRun, final audit or review read
// leaves the wait polling until a result, amendment or the original deadline.
func (r *runResolver) awaitAuditRunTerminalBackstop(ctx context.Context, runID uuid.UUID, in AwaitAuditInput, cats []string, start time.Time, heartbeat bool, capSeconds int) (AwaitAuditOutput, bool) {
	runRow, err := r.api.GetRun(ctx, runID)
	if err != nil || runRow == nil {
		return AwaitAuditOutput{}, false
	}
	if !runStateIsTerminal(runRow.State) {
		return AwaitAuditOutput{}, false
	}
	// Final read: an entry that landed at/after the terminal transition
	// still resolves as found.
	entry, err := r.nextAuditEntry(ctx, runID, cats, in.SinceSequence, in.AllowUnknown)
	if err != nil || waitExpired(ctx) {
		return AwaitAuditOutput{}, false
	}
	if entry != nil {
		return awaitAuditFoundOutput(entry, in, cats, start, heartbeat, capSeconds), true
	}
	// In-flight-review-aware (#1915): if the wait is on a review-verdict
	// category (plan_reviewed / implement_reviewed) whose review is still in
	// flight, the verdict WILL land — the server records it with no run-state
	// guard, so the terminal run flip is derived bookkeeping, not a review
	// gate. Keep polling to the bounded timeout instead of resolving
	// run_terminal.
	if pending, err := r.reviewCategoryInFlight(ctx, runID, cats); err != nil || pending {
		return AwaitAuditOutput{}, false
	}
	return AwaitAuditOutput{
		Status:            "run_terminal",
		LatestSequence:    in.SinceSequence,
		WaitedSeconds:     time.Since(start).Seconds(),
		Heartbeat:         heartbeat,
		TimeoutCapSeconds: capSeconds,
		Message: fmt.Sprintf("no %s entry with sequence > %d landed, and run %s has reached terminal state %q — "+
			"the entry will most likely never land, so the wait resolved instead of holding the session open. "+
			"Do not re-arm blindly: check fishhawk_get_run_status for the final run state first.",
			categoriesDisplay(cats), in.SinceSequence, runID, runRow.State),
	}, true
}

// reviewStageForCategory maps a review-verdict audit category to the review
// stage its in-flight state is derived from, reporting false for any
// non-review category. It is the seam the #1915 in-flight-aware backstop keys
// on so the keep-polling behavior is scoped strictly to review verdicts.
func reviewStageForCategory(category string) (string, bool) {
	switch category {
	case "plan_reviewed":
		return "plan", true
	case "implement_reviewed":
		return "implement", true
	default:
		return "", false
	}
}

// reviewCategoryInFlight reports whether ANY awaited category is a review-
// verdict category whose review is still in flight — reviewStatusFor for the
// mapped stage resolves to "pending" (a *_review_started marker exists with
// fewer than the configured verdicts landed). This is the #1915 signal that a
// terminal-run wait on a review verdict must keep polling rather than resolve
// run_terminal, because the verdict is recorded server-side with no run-state
// guard and WILL land.
// A failed lookup cannot establish absence. Keep polling to the deadline
// unless a primary result or confirmed amendment resolves the wait.
func (r *runResolver) reviewCategoryInFlight(ctx context.Context, runID uuid.UUID, cats []string) (bool, error) {
	for _, c := range cats {
		stage, ok := reviewStageForCategory(c)
		if !ok {
			continue
		}
		st, err := r.reviewStatusFor(ctx, runID, stage)
		if err != nil {
			return false, err
		}
		if st.Status == "pending" {
			return true, nil
		}
	}
	return false, nil
}

// awaitAuditFoundOutput builds the resolved response for a matched entry.
// It applies the compact-by-default projection (#1727) to a COPY of the
// entry so the returned payload has reviewer free_form and issue-context
// body/comments stripped unless the caller opted in — the shared
// backend-fetched AuditEntry is never mutated. LatestSequence is read off
// the entry before the copy, so the anchor semantics are unaffected.
func awaitAuditFoundOutput(entry *AuditEntry, in AwaitAuditInput, _ []string, start time.Time, heartbeat bool, capSeconds int) AwaitAuditOutput {
	projected := *entry
	projected.Payload = compactAuditPayload(entry.Payload, !in.IncludeIssueContext, !in.IncludeReviewProse)
	return AwaitAuditOutput{
		Status:            "found",
		Entry:             &projected,
		LatestSequence:    entry.Sequence,
		WaitedSeconds:     time.Since(start).Seconds(),
		Heartbeat:         heartbeat,
		TimeoutCapSeconds: capSeconds,
	}
}

// awaitAuditProgressMessage builds the per-tick heartbeat message for a
// pending audit wait (#1963): the awaited category display, the since_sequence
// anchor, and the elapsed wall-clock seconds. Pure (no I/O) so a table test
// pins it.
func awaitAuditProgressMessage(cats []string, sinceSeq int64, elapsed time.Duration) string {
	return fmt.Sprintf("await_audit: waiting for %s since_sequence %d; elapsed %ds",
		categoriesDisplay(cats), sinceSeq, int(elapsed.Seconds()))
}

// categoriesDisplay renders the requested categories for a message: a bare
// quoted category for the common single-category wait, or a quoted
// comma-joined list for a multi-category OR wait.
func categoriesDisplay(cats []string) string {
	if len(cats) == 1 {
		return fmt.Sprintf("%q", cats[0])
	}
	quoted := make([]string, len(cats))
	for i, c := range cats {
		quoted[i] = fmt.Sprintf("%q", c)
	}
	return "any of [" + strings.Join(quoted, ", ") + "]"
}

// awaitAuditTimeoutOutput builds the resumable timeout response. The wait
// holds no server state, so a timeout is an idempotent checkpoint, not an
// error. LatestSequence == since_sequence (nothing past the anchor was
// observed — anything observed would have resolved as found), so re-arming
// from it cannot skip an entry.
func awaitAuditTimeoutOutput(in AwaitAuditInput, cats []string, timeout int, start time.Time, heartbeat bool, capSeconds int) AwaitAuditOutput {
	return AwaitAuditOutput{
		Status: "timeout",
		// LatestSequence == the shared since_sequence anchor: nothing past
		// it was observed for ANY requested category (anything observed would
		// have resolved as found), so this single value is the gapless re-arm
		// anchor across ALL categories — the max over every category's
		// past-anchor observations, which is exactly the anchor. Re-arming
		// each category independently from a divergent per-category anchor
		// could skip an entry; one shared anchor cannot.
		LatestSequence:      in.SinceSequence,
		WaitedSeconds:       time.Since(start).Seconds(),
		PollIntervalSeconds: suggestedReviewPollIntervalSeconds,
		Heartbeat:           heartbeat,
		TimeoutCapSeconds:   capSeconds,
		Message: fmt.Sprintf("no %s entry with sequence > %d landed within %ds. The wait holds nothing: re-call "+
			"fishhawk_await_audit with since_sequence=%d to resume it with no gap, or poll fishhawk_get_run_status "+
			"every %ds (the authoritative path).",
			categoriesDisplay(cats), in.SinceSequence, timeout, in.SinceSequence, suggestedReviewPollIntervalSeconds),
	}
}
