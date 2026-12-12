package server

// run_dispatch_hold.go is the operator per-run DISPATCH HOLD (E110.50 /
// #5486): POST /v0/runs/{run_id}/dispatch-hold sets or clears a hold that
// the host-dispatch marker enforces for the run and for every run below it
// in its DecomposedFrom / ParentRunID ancestry.
//
// State: the hold has no column. It is derived from the run's OWN audit
// chain as an EPISODE (deriveRunDispatchEpisode, #4762): the latest
// run_dispatch_hold_set row S is active until a run_dispatch_hold_cleared row
// stamped clears_set_sequence == S.Sequence ends it, or a LEGACY cleared row
// (no clears_set_sequence) newer than S does (latest-wins, so pre-#4762
// chains read unchanged). A clear stamped for an older set never ends a newer
// one. Set and clear commit through audit.GuardedChainAppender, the guard
// re-deriving the episode under the run-row lock. No migration; a reverted
// binary reads the same rows latest-wins and ignores the extra payload keys.
//
// A set may carry until_merged (run_dispatch_hold_until_merged.go): the hold
// then releases itself once every named target merged.
//
// Placement: guardRunDispatchHold runs in the marker's pre-admission block
// after the state switch (the idempotent dispatched arm is exempt, so an
// in-flight stage is never touched) and BEFORE the fan-in verify hold, the
// superseded-pass settle, the host-memory hold, the campaign dispatch hold
// and the CAS / slot admission, so a held stage commits nothing and takes no
// queue row. The refusal is a plain 409 run_dispatch_held, so an MCP slot
// waiter re-POSTing the marker stops on it. There is no per-dispatch
// override: the audited clear is the operator's explicit override.
//
// The hold reason is operator free text. It is rendered ONLY as a data field
// (details.reason, dispatch_hold.reason); no message or next_step embeds it.
//
// Watch-set holds (E116.5 / #5714, ADR-151 D2(a)) add, over the shared
// vocabulary in run_dispatch_hold_watch.go:
//
//   - EXPIRY for any hold: a set may carry expires_in_minutes; the episode
//     LAPSES BY DERIVATION at its effective expiry (no write needed to stop
//     enforcing it), and the write-capable evaluator records a guarded system
//     release {release expired}.
//   - RENEW replaces an active episode's expiry with now+N; it is refused when
//     it shortens the remaining time, reuses a reason or comes after expiry.
//     episode_sequence makes clear and renew compare-and-swap.
//   - SUPERSEDE: a non-watch set over an active watch-protected episode S
//     records S2 {supersedes_watch_set_sequence S} and a system release of S.
//     S2 inherits S's clear protection, and may carry an expiry or
//     until_merged only when the caller passes the clear authority, so a
//     supersede never releases earlier or more easily than a clear. An
//     unauthorised supersede therefore creates an INDEFINITE, clear-protected
//     operator episode that the setting agent cannot clear or shorten.
//   - The watch-set exemption: an inherited WATCH hold never parks a run whose
//     own lineage positively resolves to a hotfix item (evaluated on the run
//     being dispatched); the walk continues past it to the next ancestor.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The hold's audit pair (registered INTERNAL in audit/categories.go).
const (
	CategoryRunDispatchHoldSet     = "run_dispatch_hold_set"
	CategoryRunDispatchHoldCleared = "run_dispatch_hold_cleared"
)

// Hold verb actions.
const (
	runDispatchHoldActionSet   = "set"
	runDispatchHoldActionClear = "clear"
	runDispatchHoldActionRenew = "renew"
)

// Expiry and evidence bounds (approver-accepted plan choices, #5714 Q5).
const (
	holdExpiresMinMinutes    = 1
	holdExpiresMaxMinutes    = 1440
	holdEvidenceMaxPaths     = 20
	holdEvidencePathMaxBytes = 512
)

// runDispatchHeldRedactedMessage is the marker's run_dispatch_held message
// for an inherited hold whose ancestor is outside the caller's visibility: it
// names no ancestor id and carries no free text (#6198).
const runDispatchHeldRedactedMessage = "an operator dispatch hold inherited from an ancestor run outside your visibility parks new host dispatches of this run; in-flight stages continue. It can be cleared only on that ancestor, by a caller who can see it; there is no per-dispatch override"

// Hold response codes.
const (
	runDispatchHoldCodeHeld        = "run_dispatch_held"
	runDispatchHoldCodeUnavailable = "dispatch_hold_unavailable"
	runDispatchHoldCodeFailed      = "dispatch_hold_failed"
	runDispatchHoldCodeTerminal    = "run_terminal"

	dispatchHoldCodeNotRenewable       = "dispatch_hold_not_renewable"
	dispatchHoldCodeExpired            = "dispatch_hold_expired"
	dispatchHoldCodeReasonNotFresh     = "dispatch_hold_reason_not_fresh"
	dispatchHoldCodeRenewShortens      = "dispatch_hold_renew_shortens"
	dispatchHoldCodeRenewForbidden     = "dispatch_hold_renew_forbidden"
	dispatchHoldCodeSupersedeForbidden = "dispatch_hold_supersede_forbidden"
)

// dispatchHoldReasonExpired / dispatchHoldReasonSuperseded are the reasons of
// the system releases.
const (
	dispatchHoldReasonExpired    = "expired"
	dispatchHoldReasonSuperseded = "superseded"
)

// runDispatchHoldPayload is the EFFECTIVE hold of a run: its own, or the
// nearest held ancestor's (inherited true). It is the GET /v0/runs/{id}
// dispatch_hold block, the verb's 200 dispatch_hold and the campaign awaiting
// block's dispatch_hold. The MCP mirror (mcpserver RunDispatchHold) decodes
// it; the json tags MUST byte-match.
//
// Every render site projects it through forViewer (#6198): an inherited hold
// from an ancestor the caller could not GET renders redacted, as exactly
// {"held":true,"inherited":true} (run_dispatch_hold_redact.go).
//
// until_merged (each target's evaluated state) and until_merged_unsatisfiable
// (the unsatisfiable subset) are present only on an until_merged hold.
// until_merged_satisfied is true only when a release was due but not
// committed (the pure projection, or no guarded append capability).
type runDispatchHoldPayload struct {
	HeldRunID                string                   `json:"held_run_id"`
	Inherited                bool                     `json:"inherited"`
	Reason                   string                   `json:"reason"`
	HeldBy                   string                   `json:"held_by"`
	HeldAt                   time.Time                `json:"held_at"`
	AuditSequence            int64                    `json:"audit_sequence"`
	UntilMerged              []untilMergedTargetState `json:"until_merged,omitempty"`
	UntilMergedUnsatisfiable []untilMergedTargetState `json:"until_merged_unsatisfiable,omitempty"`
	UntilMergedSatisfied     bool                     `json:"until_merged_satisfied,omitempty"`
	// Setter is the stamped setter (absent on a legacy row). ExpiresAt is the
	// EFFECTIVE expiry (renewals applied). EvidencePaths are the watch's
	// repo-relative evidence paths (untrusted, enveloped on the watch status).
	Setter        *dispatchHoldSetter `json:"setter,omitempty"`
	ExpiresAt     *time.Time          `json:"expires_at,omitempty"`
	EvidencePaths []string            `json:"evidence_paths,omitempty"`
	// heldRun is the run whose own episode the walk found (the run itself, or
	// the held ancestor); forViewer decides an inherited hold's visibility on
	// it. redacted marks the redacted inherited shape, which MarshalJSON
	// renders as exactly {"held":true,"inherited":true}
	// (run_dispatch_hold_redact.go). Neither is ever serialized.
	heldRun  *run.Run `json:"-"`
	redacted bool     `json:"-"`
}

// runDispatchHoldAuditPayload is the payload of both audit rows: this run's
// own action, the reason and the actor subject. A set row may carry the
// resolved until_merged list (fixed at set time); a cleared row carries
// clears_set_sequence, the set row it ends (absent on a legacy row).
//
// The watch clearance (#6036) adds, all omitempty so a verb row carries none
// of them: the embedded watchClearanceHoldMarker (initiated_by, trigger,
// clearance_id) on a clearance-set row and on its release, and
// evidence_dropped_invalid / evidence_overflow, the counts
// clearanceBoundEvidencePaths dropped (invalid) or cut (over the cap) on the
// trigger path.
type runDispatchHoldAuditPayload struct {
	Action                 string              `json:"action"`
	Reason                 string              `json:"reason"`
	Actor                  string              `json:"actor"`
	UntilMerged            []untilMergedTarget `json:"until_merged,omitempty"`
	ClearsSetSequence      int64               `json:"clears_set_sequence,omitempty"`
	EvidenceDroppedInvalid int                 `json:"evidence_dropped_invalid,omitempty"`
	EvidenceOverflow       int                 `json:"evidence_overflow,omitempty"`
	dispatchHoldSetFields
	dispatchHoldClearFields
	watchClearanceHoldMarker
}

// runDispatchHoldRequest is the verb's body: {action, reason, until_merged?,
// expires_in_minutes?, evidence_paths?, episode_sequence?}. until_merged and
// evidence_paths are kept raw so presence (null, []) is detected.
type runDispatchHoldRequest struct {
	Action           string          `json:"action"`
	Reason           string          `json:"reason"`
	UntilMerged      json.RawMessage `json:"until_merged"`
	ExpiresInMinutes *int            `json:"expires_in_minutes"`
	EvidencePaths    json.RawMessage `json:"evidence_paths"`
	EpisodeSequence  *int64          `json:"episode_sequence"`
}

// runDispatchHoldResponse is the verb's 200 body. dispatch_hold is the
// EFFECTIVE hold after the act (own or inherited; omitted when none), so a
// clear on a child that still inherits a parent's hold says so.
// dispatch_hold_unavailable reports that the post-act read failed (the act
// itself is recorded).
type runDispatchHoldResponse struct {
	RunID                   string                  `json:"run_id"`
	Action                  string                  `json:"action"`
	Changed                 bool                    `json:"changed"`
	DispatchHold            *runDispatchHoldPayload `json:"dispatch_hold,omitempty"`
	DispatchHoldUnavailable bool                    `json:"dispatch_hold_unavailable,omitempty"`
	AuditSequence           int64                   `json:"audit_sequence,omitempty"`
	// NoticeSequence is the crew sequence of the operator notice the act owed
	// (sent inline). NoticeUnavailable reports that the owed notice could not
	// be sent now; the act stands and the sweep retries the notice.
	NoticeSequence    int64 `json:"notice_sequence,omitempty"`
	NoticeUnavailable bool  `json:"notice_unavailable,omitempty"`
}

// deriveRunDispatchEpisode is the pure episode derivation over a run's set
// and cleared rows. The active episode is the latest set row S (by Sequence)
// unless a cleared row stamped clears_set_sequence == S.Sequence exists, or a
// LEGACY cleared row (no clears_set_sequence) has a Sequence above S's. It
// returns S, or nil when the run is not held.
func deriveRunDispatchEpisode(sets, clears []*audit.Entry) *audit.Entry {
	set := latestBySequence(sets)
	if set == nil {
		return nil
	}
	for _, c := range clears {
		if c == nil {
			continue
		}
		var p runDispatchHoldAuditPayload
		_ = json.Unmarshal(c.Payload, &p)
		if p.ClearsSetSequence == set.Sequence {
			return nil
		}
		if p.ClearsSetSequence == 0 && c.Sequence > set.Sequence {
			return nil
		}
	}
	return set
}

// latestBySequence returns the entry with the highest Sequence (the later one
// on a tie), or nil for an empty list.
func latestBySequence(entries []*audit.Entry) *audit.Entry {
	var latest *audit.Entry
	for _, e := range entries {
		if e == nil {
			continue
		}
		if latest == nil || e.Sequence >= latest.Sequence {
			latest = e
		}
	}
	return latest
}

// runDispatchChain is a run's own hold rows: sets, clears and renewals.
type runDispatchChain struct {
	sets, clears, renewals []*audit.Entry
}

// readRunDispatchChain reads runID's set, cleared and renewed rows through
// read (the repository, or a guarded append's tx-bound reader).
func readRunDispatchChain(ctx context.Context, read audit.ChainReader, runID uuid.UUID) (runDispatchChain, error) {
	var c runDispatchChain
	var err error
	if c.sets, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet); err != nil {
		return c, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldSet, runID, err)
	}
	if c.clears, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared); err != nil {
		return c, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldCleared, runID, err)
	}
	if c.renewals, err = read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed); err != nil {
		return c, fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldRenewed, runID, err)
	}
	return c, nil
}

// open is the latest set row no clear ended, IGNORING expiry: the release
// path's view (a lapsed episode with no release still owes one).
func (c runDispatchChain) open() *audit.Entry { return deriveRunDispatchEpisode(c.sets, c.clears) }

// active is the episode in force at now: open, unless it has lapsed by
// derivation (its effective expiry is at or before now).
func (c runDispatchChain) active(now time.Time) *audit.Entry {
	ep := c.open()
	if ep != nil && episodeLapsed(ep, c.renewals, now) {
		return nil
	}
	return ep
}

// clearStampedFor reports whether a cleared row stamped clears_set_sequence
// == setSeq exists.
func (c runDispatchChain) clearStampedFor(setSeq int64) bool {
	for _, e := range c.clears {
		var p runDispatchHoldAuditPayload
		if decodeHoldPayload(e, &p) && p.ClearsSetSequence == setSeq {
			return true
		}
	}
	return false
}

// usedReasons returns the set reason of set and every renewal reason stamped
// for it, trimmed.
func (c runDispatchChain) usedReasons(set *audit.Entry) []string {
	var p runDispatchHoldAuditPayload
	out := []string{}
	if decodeHoldPayload(set, &p) {
		out = append(out, strings.TrimSpace(p.Reason))
	}
	for _, r := range c.renewals {
		if rp, ok := decodeHoldRenewed(r); ok && rp.RenewsSetSequence == set.Sequence {
			out = append(out, strings.TrimSpace(rp.Reason))
		}
	}
	return out
}

// readRunDispatchEpisode reads runID's hold rows through read and derives the
// episode ACTIVE at now (nil when not held, or when the open episode lapsed).
func readRunDispatchEpisode(ctx context.Context, read audit.ChainReader, runID uuid.UUID, now time.Time) (*audit.Entry, error) {
	c, err := readRunDispatchChain(ctx, read, runID)
	if err != nil {
		return nil, err
	}
	return c.active(now), nil
}

// runDispatchHoldFromEpisode renders the active set row as the run's own
// hold. A malformed payload still holds (the set row exists) with no
// until_merged, so it never auto-clears; only the rendered reason and actor
// are lost. renewals give the effective expiry.
func runDispatchHoldFromEpisode(runID uuid.UUID, set *audit.Entry, renewals []*audit.Entry) (*runDispatchHoldPayload, runDispatchHoldAuditPayload) {
	var p runDispatchHoldAuditPayload
	if json.Unmarshal(set.Payload, &p) != nil {
		p = runDispatchHoldAuditPayload{}
	}
	heldBy := p.Actor
	if heldBy == "" && set.ActorSubject != nil {
		heldBy = *set.ActorSubject
	}
	hold := &runDispatchHoldPayload{
		HeldRunID:     runID.String(),
		Reason:        p.Reason,
		HeldBy:        heldBy,
		HeldAt:        set.Timestamp,
		AuditSequence: set.Sequence,
		Setter:        p.Setter,
		EvidencePaths: p.EvidencePaths,
	}
	if exp, ok := effectiveExpiry(set, renewals); ok {
		hold.ExpiresAt = &exp
	}
	return hold, p
}

// ownRunDispatchHold reads runID's OWN active episode without evaluating any
// until_merged condition and without writing. It returns nil when the run is
// not itself held. A read error is returned.
func (s *Server) ownRunDispatchHold(ctx context.Context, runID uuid.UUID) (*runDispatchHoldPayload, error) {
	c, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
	if err != nil {
		return nil, err
	}
	set := c.active(s.nowFunc())
	if set == nil {
		return nil, nil
	}
	hold, _ := runDispatchHoldFromEpisode(runID, set, c.renewals)
	return hold, nil
}

// resolveRunDispatchHold returns runRow's EFFECTIVE hold: its own, else the
// nearest held ancestor's through DecomposedFrom / ParentRunID (runParentID,
// at most maxCampaignAncestorDepth hops, the campaign hold's bound). The
// first held run wins; inherited is true when it is an ancestor.
//
// A missing ancestor (run.ErrNotFound), a cycle or a depth past the bound
// stops the walk and decides on the runs read so far, with a WARN naming the
// run: a hold can only be placed through a readable run, and failing closed
// would wedge a broken lineage with no remedy. Any other read error is
// returned (the marker fails closed on it). With no AuditRepo the resolver is
// inert (nil, nil): no hold can then exist.
//
// It is WRITE-CAPABLE (#4762): for each run on the walk whose own episode
// carries until_merged it evaluates the condition and appends the guarded
// auto-clear or unsatisfiable notices (evaluateOwnUntilMerged), firing any
// page detached. It backs the host-dispatch marker, GET /v0/runs/{id} for an
// authorized caller, the verb's post-act read and the campaign awaiting block
// for a campaignRefreshAccess caller. Every read that must write nothing (the
// ADR-151 watch status, an anonymous or other-account read) uses
// projectRunDispatchHold instead.
func (s *Server) resolveRunDispatchHold(ctx context.Context, runRow *run.Run) (*runDispatchHoldPayload, error) {
	return s.walkRunDispatchHold(ctx, runRow, true)
}

// projectRunDispatchHold is the PURE variant of resolveRunDispatchHold: the
// same derivation and evaluation, but it never appends and never pages. A due
// release reads as until_merged_satisfied true; a target whose read failed
// reads as state unknown.
func (s *Server) projectRunDispatchHold(ctx context.Context, runRow *run.Run) (*runDispatchHoldPayload, error) {
	return s.walkRunDispatchHold(ctx, runRow, false)
}

func (s *Server) walkRunDispatchHold(ctx context.Context, runRow *run.Run, write bool) (*runDispatchHoldPayload, error) {
	if s.cfg.AuditRepo == nil || runRow == nil {
		return nil, nil
	}
	stop := func(why string, at uuid.UUID) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold: ancestry walk stopped; deciding on the runs read so far, so a hold above this point is not applied",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stopped_at_run_id", at.String()),
			slog.String("reason", why))
	}
	cur := runRow
	seen := map[uuid.UUID]bool{cur.ID: true}
	exemptKnown, exempt := false, false
	for hops := 0; ; hops++ {
		hold, protected, err := s.evaluateOwnDispatchHold(ctx, cur.ID, write)
		if err != nil {
			return nil, err
		}
		if write && protected {
			s.retryHoldNoticesIfOwed(ctx, cur.ID)
		}
		if hold != nil {
			// R7: a WATCH-set hold is skipped (the walk continues to the
			// parent) when the run BEING DISPATCHED positively resolves to a
			// hotfix item. Evaluated once, on runRow, never on cur. A
			// supersede (S2) is operator-owned and never skipped.
			skip := false
			if hold.Setter != nil && hold.Setter.Kind == dispatchHoldSetterWatch {
				if !exemptKnown {
					exempt, exemptKnown = s.watchHoldExemptForHotfix(ctx, runRow), true
				}
				skip = exempt
			}
			if !skip {
				hold.Inherited = cur.ID != runRow.ID
				hold.heldRun = cur
				return hold, nil
			}
		}
		parent := runParentID(cur)
		if parent == nil {
			return nil, nil
		}
		if seen[*parent] {
			stop(campaignAncestryCycle, cur.ID)
			return nil, nil
		}
		if hops >= maxCampaignAncestorDepth {
			stop(campaignAncestryDepthExceeded, cur.ID)
			return nil, nil
		}
		if s.cfg.RunRepo == nil {
			return nil, nil
		}
		next, err := s.cfg.RunRepo.GetRun(ctx, *parent)
		if errors.Is(err, run.ErrNotFound) {
			stop(campaignAncestryMissingParent, cur.ID)
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read ancestor run %s: %w", *parent, err)
		}
		seen[next.ID] = true
		cur = next
	}
}

// guardRunDispatchHold is the host-dispatch marker's per-run dispatch hold.
// With an effective hold (own or inherited) it refuses 409
// run_dispatch_held for every stage type; a resolver read error answers 500
// dependency_check_failed (fail closed). nil admits.
//
// The refusal is projected through forViewer with the request's rule
// (#6198): an inherited hold from an ancestor the caller could not GET is
// still refused, with details exactly {run_id, stage_id, held, inherited}
// and a message that names no ancestor and no free text.
func (s *Server) guardRunDispatchHold(ctx context.Context, runRow *run.Run, stage *run.Stage) *campaignSourceRefusal {
	hold, err := s.resolveRunDispatchHold(ctx, runRow)
	if err != nil {
		return &campaignSourceRefusal{
			Status:  http.StatusInternalServerError,
			Code:    "dependency_check_failed",
			Message: "could not read the run's dispatch hold or its ancestry; the stage is not admitted until the read succeeds",
			Details: map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), internalCauseKey: err.Error()},
		}
	}
	hold = hold.forViewer(s.requestHoldViewer(ctx), s.newRunLineageViewer(ctx).admits)
	if hold == nil {
		return nil
	}
	if hold.redacted {
		return &campaignSourceRefusal{
			Status:  http.StatusConflict,
			Code:    runDispatchHoldCodeHeld,
			Message: runDispatchHeldRedactedMessage,
			Details: map[string]any{
				"run_id":    runRow.ID.String(),
				"stage_id":  stage.ID.String(),
				"held":      true,
				"inherited": true,
			},
		}
	}
	whose := "this run"
	if hold.Inherited {
		whose = "its ancestor run " + hold.HeldRunID
	}
	return &campaignSourceRefusal{
		Status: http.StatusConflict,
		Code:   runDispatchHoldCodeHeld,
		Message: fmt.Sprintf("an operator dispatch hold on %s parks new host dispatches of this run; in-flight stages continue. Clear it with POST /v0/runs/%s/dispatch-hold {\"action\":\"clear\"} (fishhawk_hold_dispatch action clear); there is no per-dispatch override",
			whose, hold.HeldRunID),
		Details: map[string]any{
			"run_id":         runRow.ID.String(),
			"stage_id":       stage.ID.String(),
			"held_run_id":    hold.HeldRunID,
			"inherited":      hold.Inherited,
			"reason":         hold.Reason,
			"held_by":        hold.HeldBy,
			"held_at":        hold.HeldAt,
			"audit_sequence": hold.AuditSequence,
		},
	}
}

// parseRunDispatchHoldBody decodes exactly the verb's body: unknown fields and
// trailing content are refused, action defaults to set, the trimmed reason
// must be 1..promoteReasonMax bytes, and a PRESENT until_merged must be a
// non-empty list of at most untilMergedMaxTargets run ids or PR numbers on
// action set (null and [] are refused, never absent). expires_in_minutes is
// 1..1440 (set, or required on renew); evidence_paths (set only) is 1..20
// repo-relative paths of at most 512 bytes; episode_sequence (clear, renew)
// is a positive set sequence.
func (s *Server) parseRunDispatchHoldBody(w http.ResponseWriter, r *http.Request) (dispatchHoldAct, bool) {
	const shape = `request body must be a single JSON object {"action": "set"|"clear"|"renew", "reason": string, "until_merged"?: [string], "expires_in_minutes"?: int, "evidence_paths"?: [string], "episode_sequence"?: int}`
	var body runDispatchHoldRequest
	bad := func(field, msg string, extra map[string]any) (dispatchHoldAct, bool) {
		d := map[string]any{"field": field}
		for k, v := range extra {
			d[k] = v
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", msg, d)
		return dispatchHoldAct{}, false
	}
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, promoteBodyMax))
		dec.DisallowUnknownFields()
		decErr := dec.Decode(&body)
		switch {
		case decErr != nil && !errors.Is(decErr, io.EOF):
			return bad("body", shape, map[string]any{"error": decErr.Error()})
		case decErr == nil:
			var trailing json.RawMessage
			if tErr := dec.Decode(&trailing); !errors.Is(tErr, io.EOF) {
				return bad("body", shape+"; trailing content is refused", nil)
			}
		}
	}
	act := dispatchHoldAct{Action: body.Action}
	if act.Action == "" {
		act.Action = runDispatchHoldActionSet
	}
	switch act.Action {
	case runDispatchHoldActionSet, runDispatchHoldActionClear, runDispatchHoldActionRenew:
	default:
		return bad("action", `action must be "set", "clear" or "renew"`, map[string]any{"got": body.Action})
	}
	act.Reason = strings.TrimSpace(body.Reason)
	if act.Reason == "" {
		return bad("reason", "reason is required: say why this run's dispatches are held, released or renewed", nil)
	}
	if len(act.Reason) > promoteReasonMax {
		return bad("reason", fmt.Sprintf("reason must be at most %d bytes", promoteReasonMax), nil)
	}
	if body.UntilMerged != nil {
		if act.Action != runDispatchHoldActionSet {
			return bad("until_merged", "until_merged is a release condition of a set; a "+act.Action+" takes none", nil)
		}
		refs, msg := parseUntilMergedRefs(body.UntilMerged)
		if msg != "" {
			return bad("until_merged", msg, nil)
		}
		act.UntilMerged = refs
	}
	if body.ExpiresInMinutes != nil {
		if act.Action == runDispatchHoldActionClear {
			return bad("expires_in_minutes", "expires_in_minutes is a release condition of a set or a renew; a clear takes none", nil)
		}
		n := *body.ExpiresInMinutes
		if n < holdExpiresMinMinutes || n > holdExpiresMaxMinutes {
			return bad("expires_in_minutes", fmt.Sprintf("expires_in_minutes must be %d..%d", holdExpiresMinMinutes, holdExpiresMaxMinutes), map[string]any{"got": n})
		}
		act.ExpiresInMinutes = n
	} else if act.Action == runDispatchHoldActionRenew {
		return bad("expires_in_minutes", "a renew needs expires_in_minutes: the new expiry is now plus that many minutes", nil)
	}
	if body.EvidencePaths != nil {
		if act.Action != runDispatchHoldActionSet {
			return bad("evidence_paths", "evidence_paths is evidence of a set; a "+act.Action+" takes none", nil)
		}
		paths, msg := parseHoldEvidencePaths(body.EvidencePaths)
		if msg != "" {
			return bad("evidence_paths", msg, nil)
		}
		act.EvidencePaths = paths
	}
	if body.EpisodeSequence != nil {
		if act.Action == runDispatchHoldActionSet {
			return bad("episode_sequence", "episode_sequence names the episode a clear or renew acts on; a set takes none", nil)
		}
		if *body.EpisodeSequence <= 0 {
			return bad("episode_sequence", "episode_sequence must be a positive set sequence (dispatch_hold.audit_sequence)", nil)
		}
		act.EpisodeSequence = *body.EpisodeSequence
	}
	return act, true
}

// parseHoldEvidencePaths validates a PRESENT evidence_paths member: a
// non-empty list of at most holdEvidenceMaxPaths repo-relative paths, each
// 1..holdEvidencePathMaxBytes bytes with no leading '/', no backslash, no
// control byte and no '..' segment. It returns a 400 message on refusal.
func parseHoldEvidencePaths(raw json.RawMessage) ([]string, string) {
	var paths []string
	if strings.TrimSpace(string(raw)) == "null" || json.Unmarshal(raw, &paths) != nil {
		return nil, "evidence_paths must be a list of repo-relative path strings"
	}
	if len(paths) == 0 || len(paths) > holdEvidenceMaxPaths {
		return nil, fmt.Sprintf("evidence_paths must hold 1..%d paths", holdEvidenceMaxPaths)
	}
	for i, p := range paths {
		if msg := holdEvidencePathInvalid(p); msg != "" {
			return nil, fmt.Sprintf("evidence_paths[%d] %s", i, msg)
		}
	}
	return paths, ""
}

// holdEvidencePathInvalid names why p is not a valid evidence path, or "".
func holdEvidencePathInvalid(p string) string {
	switch {
	case p == "":
		return "is empty"
	case len(p) > holdEvidencePathMaxBytes:
		return fmt.Sprintf("is over %d bytes", holdEvidencePathMaxBytes)
	case strings.HasPrefix(p, "/"):
		return "must be repo-relative (no leading '/')"
	case strings.Contains(p, `\`):
		return "must not contain a backslash"
	}
	for _, b := range []byte(p) {
		if b < 0x20 || b == 0x7f {
			return "must not contain a control byte"
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "must not contain a '..' segment"
		}
	}
	return ""
}

// errRunDispatchHoldAlreadyHeld is the set guard's refusal: the run is
// already own-held under the run-row lock.
var errRunDispatchHoldAlreadyHeld = errors.New("dispatch hold: run already held")

// errHoldSupersedeRepaired is the supersede-release guard's refusal: the
// superseded episode already has a stamped clear.
var errHoldSupersedeRepaired = errors.New("dispatch hold: the superseded episode already has a release")

// errHoldClearRefusedRecorded is the clear_refused guard's refusal: a row for
// the same (set_sequence, actor, code) already exists.
var errHoldClearRefusedRecorded = errors.New("dispatch hold: refusal already recorded")

// Test-only hooks. holdSupersedeBeforeRelease runs between a supersede's two
// appends and may return an error that fails the second one;
// holdRenewBeforeCommit runs after the renew pre-checks and before the
// guarded append.
var (
	holdSupersedeBeforeRelease func(ctx context.Context, runID uuid.UUID) error
	holdRenewBeforeCommit      func()
)

// holdActOutcome is one act's result: the committed row (nil on a no-op) and
// the episode whose notices / delay the act touches.
type holdActOutcome struct {
	entry   *audit.Entry
	episode *audit.Entry
}

// handleRunDispatchHold implements POST /v0/runs/{run_id}/dispatch-hold. The
// rungs, every one decided before any write:
//
//	401 authentication_required      — anonymous.
//	403 run_token_forbidden          — a run-bound agent token, even its own run.
//	403 insufficient_scope           — a token without write:runs.
//	400 validation_failed            — a non-UUID run_id, an unknown action, an
//	                                   empty or over-1000-byte trimmed reason, an
//	                                   unknown body field, trailing content, a
//	                                   malformed until_merged, expires_in_minutes
//	                                   outside 1..1440 or on clear (required on
//	                                   renew), malformed evidence_paths (set
//	                                   only), episode_sequence on set or not
//	                                   positive, or a watch clear / renew
//	                                   without episode_sequence.
//	503 dispatch_hold_unavailable    — no run or audit repository, or the audit
//	                                   repository lacks the atomic guarded append.
//	404 run_not_found                — no such run.
//	409 run_terminal                 — action set on a terminal run.
//	422 until_merged_target_invalid  — a named target is refused.
//	500 dispatch_hold_failed         — a read or the append failed.
//
// Watch seat acts (watchSeatFrom resolves) commit under the seat's live lock
// and add the watch policy: 422 watch_hold_release_condition_required /
// watch_hold_evidence_required, 409 watch_hold_hotfix_item /
// watch_hold_lineage_unresolved / watch_hold_reset_limit /
// watch_hold_reason_not_fresh, 503 watch_hold_lineage_unavailable /
// watch_seat_unverifiable, 403 watch_hold_not_owned, 401 watch_seat_retired.
//
// A non-watch clear, renew or time-limited supersede of a watch-protected
// episode needs dispatchHoldClearAuthority: 403 dispatch_hold_clear_forbidden
// / dispatch_hold_renew_forbidden / dispatch_hold_supersede_forbidden (one
// deduplicated run_dispatch_hold_clear_refused row per (set_sequence, actor,
// code)), or 503 dispatch_hold_clear_unevaluable (nothing recorded).
//
// Renew: 409 dispatch_hold_not_renewable (no active episode, or one with no
// expiry), dispatch_hold_expired, dispatch_hold_reason_not_fresh,
// dispatch_hold_renew_shortens. A stale episode_sequence on clear or renew is
// 200 changed:false naming the current hold.
//
// A set while own-held is 200 changed:false, EXCEPT a non-watch set over a
// watch-protected episode, which supersedes it. After a committed act that
// owes a notice, the notice is delivered inline (notice_sequence, or
// notice_unavailable: the act stands and the sweep retries).
//
// Auth: memberWrite via requireRunAccount. A delegated operator-agent token
// is admitted to the verb, but not to the clear authority. Host-dispatcher
// tokens are denied by hostdispatcher.RouteAllowed.
func (s *Server) handleRunDispatchHold(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if _, runBound := runBoundTokenRunID(id); runBound {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not set or clear a dispatch hold; holding a run's dispatches is an operator action", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:runs") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:runs",
			map[string]any{"required_scope": "write:runs"})
		return
	}
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	act, ok := s.parseRunDispatchHoldBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	seatVal, isWatch := watchSeatFrom(ctx)
	var seat *watchseat.Seat
	if isWatch {
		seat = &seatVal
		if act.Action != runDispatchHoldActionSet && act.EpisodeSequence == 0 {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"a watch "+act.Action+" must name the episode it acts on: episode_sequence (dispatch_hold.audit_sequence)",
				map[string]any{"field": "episode_sequence"})
			return
		}
	}
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, runDispatchHoldCodeUnavailable,
			"the dispatch hold verb requires the run and audit repositories", nil)
		return
	}
	ga, guarded := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if !guarded {
		s.writeError(w, r, http.StatusServiceUnavailable, runDispatchHoldCodeUnavailable,
			"the dispatch hold verb requires the audit repository's atomic guarded append; nothing was recorded",
			map[string]any{"missing": "audit.GuardedChainAppender (atomic lock-then-guard-then-append)"})
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if errors.Is(err, run.ErrNotFound) {
		s.writeError(w, r, http.StatusNotFound, "run_not_found",
			"no run with that id", map[string]any{"run_id": runID.String()})
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, runDispatchHoldCodeFailed,
			"could not read the run; nothing was recorded",
			map[string]any{"run_id": runID.String(), internalCauseKey: err.Error()})
		return
	}
	if act.Action == runDispatchHoldActionSet && runRow.State.IsTerminal() {
		s.writeError(w, r, http.StatusConflict, runDispatchHoldCodeTerminal,
			"run is "+string(runRow.State)+"; a terminal run dispatches nothing, so it cannot be held",
			map[string]any{"run_id": runID.String(), "run_state": string(runRow.State)})
		return
	}
	var untilMerged []untilMergedTarget
	if len(act.UntilMerged) > 0 {
		targets, refusals, err := s.resolveUntilMergedTargets(ctx, runRow, act.UntilMerged)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, runDispatchHoldCodeFailed,
				"could not resolve the until_merged targets; nothing was recorded",
				map[string]any{"run_id": runID.String(), internalCauseKey: err.Error()})
			return
		}
		if len(refusals) > 0 {
			s.writeError(w, r, http.StatusUnprocessableEntity, runDispatchHoldCodeUntilMergedTarget,
				"one or more until_merged targets cannot be waited on; nothing was recorded",
				map[string]any{"run_id": runID.String(), "targets": refusals})
			return
		}
		untilMerged = targets
	}
	h := &holdActHandler{s: s, w: w, r: r, id: id, ga: ga, seat: seat, runRow: runRow, act: act}
	var out holdActOutcome
	var done bool
	switch act.Action {
	case runDispatchHoldActionSet:
		out, done = h.set(untilMerged)
	case runDispatchHoldActionClear:
		out, done = h.clear()
	default:
		out, done = h.renew()
	}
	if done {
		return
	}
	resp := runDispatchHoldResponse{RunID: runID.String(), Action: act.Action}
	if out.entry != nil {
		resp.Changed = true
		resp.AuditSequence = out.entry.Sequence
		if out.episode != nil && (watchProtectedEpisode(out.episode) || isWatch) {
			rep, nerr := s.deliverHoldNotices(ctx, runID)
			if seq, ok := rep.holdNoticeOperatorSequence(out.entry.Sequence); ok {
				resp.NoticeSequence = seq
			} else if nerr != nil || rep.Outstanding > 0 {
				resp.NoticeUnavailable = true
				if nerr != nil {
					s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
						"dispatch hold: the act's notice could not be delivered now; the act stands and the sweep retries it",
						slog.String("run_id", runID.String()), slog.String("error", nerr.Error()))
				}
			}
			s.triggerHoldDelay(ctx, out.episode)
		}
	}
	effective, err := s.resolveRunDispatchHold(ctx, runRow)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold: post-act effective hold read failed; reporting dispatch_hold_unavailable",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		resp.DispatchHoldUnavailable = true
	} else {
		// Projected like GET /v0/runs/{id} (#6198): an inherited hold from an
		// ancestor the caller could not GET renders redacted.
		resp.DispatchHold = effective.forViewer(s.requestHoldViewer(ctx), s.newRunLineageViewer(ctx).admits)
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// holdActHandler carries one verb act's request state across set, clear and
// renew. A method returning done=true has already written the response.
type holdActHandler struct {
	s      *Server
	w      http.ResponseWriter
	r      *http.Request
	id     Identity
	ga     audit.GuardedChainAppender
	seat   *watchseat.Seat
	runRow *run.Run
	act    dispatchHoldAct
}

func (h *holdActHandler) fail(msg string, err error) (holdActOutcome, bool) {
	h.s.writeError(h.w, h.r, http.StatusInternalServerError, runDispatchHoldCodeFailed, msg,
		map[string]any{"run_id": h.runRow.ID.String(), internalCauseKey: err.Error()})
	return holdActOutcome{}, true
}

// refuse writes a policy refusal. A watch caller's non-403 refusal writes one
// watch_action_refused row (a 403 relies on writeError's hook).
func (h *holdActHandler) refuse(ref *watchHoldRefusal) (holdActOutcome, bool) {
	if h.seat != nil && ref.Status != http.StatusForbidden {
		h.s.appendWatchRefusal(h.r, h.id.Subject, h.seat, h.runRow.AccountID, ref.Code, ref.Details)
	}
	h.s.writeError(h.w, h.r, ref.Status, ref.Code, ref.Message, ref.Details)
	return holdActOutcome{}, true
}

// commit appends p under guard: a watch act under the seat's live lock, any
// other through the guarded append.
func (h *holdActHandler) commit(p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if h.seat != nil {
		return h.s.commitWatchHoldAct(h.r.Context(), *h.seat, p, guard)
	}
	return h.ga.AppendChainedGuarded(h.r.Context(), p, guard)
}

// params builds the act row's append params for category and payload.
func (h *holdActHandler) params(category string, payload any) (audit.ChainAppendParams, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return audit.ChainAppendParams{}, err
	}
	subject := h.id.Subject
	kind := actorKindForSubject(subject)
	return audit.ChainAppendParams{
		RunID: h.runRow.ID, Timestamp: h.s.nowFunc().UTC(), Category: category,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	}, nil
}

// commitErr maps a commit error: a policy refusal or a seat refusal is
// written (done); a moved episode is a no-op (nil entry, not done); anything
// else is a 500.
func (h *holdActHandler) commitErr(err error, moved ...error) (holdActOutcome, bool) {
	if ref := asWatchHoldRefusal(err); ref != nil {
		return h.refuse(ref)
	}
	if status, code, msg, ok := watchHoldCommitRefusal(err); ok {
		h.s.writeError(h.w, h.r, status, code, msg, map[string]any{"run_id": h.runRow.ID.String()})
		return holdActOutcome{}, true
	}
	for _, m := range moved {
		if errors.Is(err, m) {
			return holdActOutcome{}, false
		}
	}
	return h.fail("could not record the dispatch hold; nothing was changed", err)
}

// nonWatchSetter is the setter of a non-watch act: operator for an agent
// subject, human otherwise.
func nonWatchSetter(subject string) *dispatchHoldSetter {
	kind := dispatchHoldSetterHuman
	if isAgentSubject(subject) {
		kind = dispatchHoldSetterOperator
	}
	return &dispatchHoldSetter{Kind: kind, Subject: subject}
}

// set records a new episode, or supersedes an active watch-protected one.
func (h *holdActHandler) set(untilMerged []untilMergedTarget) (holdActOutcome, bool) {
	ctx, s, runID := h.r.Context(), h.s, h.runRow.ID
	var setter *dispatchHoldSetter
	if h.seat != nil {
		st, ref := s.admitWatchSet(ctx, *h.seat, h.runRow, h.act)
		if ref != nil {
			return h.refuse(ref)
		}
		setter = &st
	} else {
		setter = nonWatchSetter(h.id.Subject)
	}
	// A set first commits any DUE release of the run's own episode (an
	// until_merged release, an expiry, a supersede repair), so a
	// due-but-unevaluated episode cannot read as "already held" here and then
	// be released by the post-act read, losing the new set (#4762 fix-up).
	if _, err := s.evaluateOwnUntilMerged(ctx, runID, true); err != nil {
		return h.fail("could not evaluate the run's own dispatch hold before the set; the set was not recorded", err)
	}
	chain, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
	if err != nil {
		return h.fail("could not read the run's dispatch hold state; nothing was recorded", err)
	}
	now := s.nowFunc().UTC()
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: h.act.Reason, Actor: h.id.Subject, UntilMerged: untilMerged}
	payload.Setter = setter
	payload.EvidencePaths = h.act.EvidencePaths
	if h.act.ExpiresInMinutes > 0 {
		exp := now.Add(time.Duration(h.act.ExpiresInMinutes) * time.Minute)
		payload.ExpiresAt = &exp
	}
	active := chain.active(now)
	if active != nil {
		if h.seat != nil || !watchProtectedEpisode(active) {
			return holdActOutcome{}, false // already held: changed:false
		}
		return h.supersede(active, payload)
	}
	p, err := h.params(CategoryRunDispatchHoldSet, payload)
	if err != nil {
		return h.fail("could not encode the dispatch hold record; nothing was recorded", err)
	}
	reason := h.act.Reason
	watch := h.seat != nil
	guard := func(ctx context.Context, read audit.ChainReader) error {
		ep, err := readRunDispatchEpisode(ctx, read, runID, s.nowFunc())
		if err != nil {
			return err
		}
		if ep != nil {
			return errRunDispatchHoldAlreadyHeld
		}
		if watch {
			return watchResetGuard(ctx, read, runID, reason)
		}
		return nil
	}
	var entry *audit.Entry
	if watch {
		// The seat's set runs through the clearance's grant-checked core on
		// the live-seat transaction, with the request's evidence order and
		// payload keys unchanged (L3, W5). The route already refused a seat
		// without hold_dispatch (watch_grant_not_held), so the core's own
		// grant refusal is defence in depth here.
		entry, err = s.commitWatchHoldActWith(ctx, *h.seat, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) (*audit.Entry, error) {
			return s.clearanceCommitHoldSet(ctx, tx, live, p, payload, guard)
		})
	} else {
		entry, err = h.commit(p, guard)
	}
	if err != nil {
		return h.commitErr(err, errRunDispatchHoldAlreadyHeld)
	}
	return holdActOutcome{entry: entry, episode: entry}, false
}

// supersede records S2 over the active watch-protected episode S, then the
// system release of S (R1). S2 may carry an expiry or until_merged only when
// the caller passes the clear authority.
func (h *holdActHandler) supersede(active *audit.Entry, payload runDispatchHoldAuditPayload) (holdActOutcome, bool) {
	ctx, s, runID := h.r.Context(), h.s, h.runRow.ID
	if payload.ExpiresAt != nil || len(payload.UntilMerged) > 0 {
		auth, ref := s.dispatchHoldClearAuthority(ctx, h.id, h.runRow)
		if ref != nil {
			if ref.Status != http.StatusForbidden {
				return h.refuse(ref)
			}
			h.recordClearRefused(active, dispatchHoldCodeSupersedeForbidden, "supersede")
			d := map[string]any{"run_id": runID.String(), "set_sequence": active.Sequence,
				"required_authority": "the dispatch hold clear authority",
				"remedy":             "supersede without expires_in_minutes or until_merged, or clear as an authorized human"}
			if legs, ok := ref.Details["legs"]; ok {
				d["legs"] = legs
			}
			if rs, ok := ref.Details["required_scope"]; ok {
				d["required_scope"] = rs
			}
			s.writeError(h.w, h.r, http.StatusForbidden, dispatchHoldCodeSupersedeForbidden,
				"superseding a watch-protected dispatch hold with an expiry or until_merged needs the clear authority; nothing was recorded", d)
			return holdActOutcome{}, true
		}
		payload.Authority = auth
	}
	sSeq := active.Sequence
	payload.SupersedesWatchSetSequence = sSeq
	p, err := h.params(CategoryRunDispatchHoldSet, payload)
	if err != nil {
		return h.fail("could not encode the dispatch hold record; nothing was recorded", err)
	}
	entry, err := h.ga.AppendChainedGuarded(ctx, p, func(ctx context.Context, read audit.ChainReader) error {
		ep, err := readRunDispatchEpisode(ctx, read, runID, s.nowFunc())
		if err != nil {
			return err
		}
		if ep == nil || ep.Sequence != sSeq || !watchProtectedEpisode(ep) {
			return errRunDispatchHoldEpisodeMoved
		}
		return nil
	})
	if err != nil {
		return h.commitErr(err, errRunDispatchHoldEpisodeMoved)
	}
	var hookErr error
	if hook := holdSupersedeBeforeRelease; hook != nil {
		hookErr = hook(ctx, runID)
	}
	if hookErr == nil {
		hookErr = s.appendSupersedeRelease(ctx, h.ga, runID, active, entry.Sequence)
	}
	if hookErr != nil && !errors.Is(hookErr, errHoldSupersedeRepaired) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold: supersede release of the watch episode failed; the run stays held by the superseding episode and the evaluator repairs the release",
			slog.String("run_id", runID.String()), slog.Int64("superseded_set_sequence", sSeq), slog.String("error", hookErr.Error()))
	}
	return holdActOutcome{entry: entry, episode: entry}, false
}

// appendSupersedeRelease appends the system {release superseded} clear of
// superseded, stamped superseded_by_set_sequence, guarded on superseded still
// having no stamped clear (so the verb and the repair never both commit).
func (s *Server) appendSupersedeRelease(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, superseded *audit.Entry, bySeq int64) error {
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: dispatchHoldReasonSuperseded,
		Actor: runDispatchHoldSystemActor, ClearsSetSequence: superseded.Sequence}
	payload.Release = dispatchHoldReleaseSuperseded
	payload.ClearedSetterKind = setterOf(superseded).Kind
	payload.SupersededBySetSequence = bySeq
	return s.appendHoldSystemRelease(ctx, ga, runID, payload, func(ctx context.Context, read audit.ChainReader) error {
		c, err := readRunDispatchChain(ctx, read, runID)
		if err != nil {
			return err
		}
		if c.clearStampedFor(superseded.Sequence) {
			return errHoldSupersedeRepaired
		}
		return nil
	})
}

// appendHoldSystemRelease appends one system cleared row under guard.
func (s *Server) appendHoldSystemRelease(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, payload runDispatchHoldAuditPayload, guard audit.AppendGuard) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	kind, subject := audit.ActorSystem, runDispatchHoldSystemActor
	_, err = ga.AppendChainedGuarded(ctx, audit.ChainAppendParams{
		RunID: runID, Timestamp: s.nowFunc().UTC(), Category: CategoryRunDispatchHoldCleared,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	}, guard)
	return err
}

// recordClearRefused appends one run_dispatch_hold_clear_refused row for a
// refused clear, renew or supersede of set, deduplicated per (set_sequence,
// actor, code) by its guard (R10a). A failure is logged; the refusal stands.
func (h *holdActHandler) recordClearRefused(set *audit.Entry, code, action string) {
	ctx := h.r.Context()
	payload := dispatchHoldClearRefusedPayload{SetSequence: set.Sequence, SetterKind: setterOf(set).Kind,
		Actor: h.id.Subject, Code: code, Action: action}
	p, err := h.params(CategoryRunDispatchHoldClearRefused, payload)
	if err == nil {
		runID := h.runRow.ID
		_, err = h.ga.AppendChainedGuarded(ctx, p, func(ctx context.Context, read audit.ChainReader) error {
			rows, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldClearRefused)
			if err != nil {
				return err
			}
			for _, e := range rows {
				var q dispatchHoldClearRefusedPayload
				if decodeHoldPayload(e, &q) && q.SetSequence == payload.SetSequence && q.Actor == payload.Actor && q.Code == payload.Code {
					return errHoldClearRefusedRecorded
				}
			}
			return nil
		})
	}
	if err != nil && !errors.Is(err, errHoldClearRefusedRecorded) {
		h.s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold: could not record the refused act; the refusal stands",
			slog.String("run_id", h.runRow.ID.String()), slog.String("error", err.Error()))
	}
}

// authorize decides a non-watch act on a watch-protected episode: nil admits
// with the authority to stamp; otherwise the refusal is written (a 403 also
// records the deduplicated clear_refused row under refusedCode).
func (h *holdActHandler) authorize(set *audit.Entry, refusedCode, action string) (*dispatchHoldAuthority, bool) {
	auth, ref := h.s.dispatchHoldClearAuthority(h.r.Context(), h.id, h.runRow)
	if ref == nil {
		return auth, false
	}
	if ref.Status == http.StatusForbidden {
		h.recordClearRefused(set, refusedCode, action)
		if refusedCode != ref.Code {
			ref = &watchHoldRefusal{Status: ref.Status, Code: refusedCode,
				Message: "renewing a watch-protected dispatch hold needs the clear authority; nothing was recorded",
				Details: ref.Details}
		}
	}
	h.refuse(ref)
	return nil, true
}

// clear ends the active episode (CAS on episode_sequence when given).
func (h *holdActHandler) clear() (holdActOutcome, bool) {
	ctx, s, runID := h.r.Context(), h.s, h.runRow.ID
	active, err := readRunDispatchEpisode(ctx, s.cfg.AuditRepo, runID, s.nowFunc())
	if err != nil {
		return h.fail("could not read the run's dispatch hold state; nothing was recorded", err)
	}
	if active == nil || (h.act.EpisodeSequence > 0 && h.act.EpisodeSequence != active.Sequence) {
		return holdActOutcome{}, false // changed:false names the current hold
	}
	setter := setterOf(active)
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: h.act.Reason, Actor: h.id.Subject, ClearsSetSequence: active.Sequence}
	payload.Release = dispatchHoldReleaseManual
	payload.ClearedSetterKind = setter.Kind
	switch {
	case h.seat != nil:
		if ref := watchOwnsEpisode(*h.seat, setter); ref != nil {
			return h.refuse(ref)
		}
	case watchProtectedEpisode(active):
		auth, done := h.authorize(active, dispatchHoldCodeClearForbidden, runDispatchHoldActionClear)
		if done {
			return holdActOutcome{}, true
		}
		payload.Authority = auth
	}
	p, err := h.params(CategoryRunDispatchHoldCleared, payload)
	if err != nil {
		return h.fail("could not encode the dispatch hold record; nothing was recorded", err)
	}
	observed := active.Sequence
	entry, err := h.commit(p, func(ctx context.Context, read audit.ChainReader) error {
		return episodeStillActive(ctx, read, runID, observed, s.nowFunc())
	})
	if err != nil {
		return h.commitErr(err, errRunDispatchHoldEpisodeMoved)
	}
	return holdActOutcome{entry: entry, episode: active}, false
}

// errHoldRenewRefused carries a renew guard refusal through the append.
type errHoldRenewRefused struct{ code, msg string }

func (e *errHoldRenewRefused) Error() string { return e.code + ": " + e.msg }

// renewCheck is the renew decision over chain at now for set sequence setSeq.
// It returns nil (admit), a refusal, or errRunDispatchHoldEpisodeMoved.
func renewCheck(chain runDispatchChain, setSeq int64, reason string, newExp, now time.Time) error {
	open := chain.open()
	if open == nil || open.Sequence != setSeq {
		return errRunDispatchHoldEpisodeMoved
	}
	cur, has := effectiveExpiry(open, chain.renewals)
	if !has {
		return &errHoldRenewRefused{dispatchHoldCodeNotRenewable, "the active episode has no expiry to renew; set one with a new episode instead"}
	}
	if !cur.After(now) {
		return &errHoldRenewRefused{dispatchHoldCodeExpired, "the episode has already expired; a renewal cannot revive it"}
	}
	for _, used := range chain.usedReasons(open) {
		if used == strings.TrimSpace(reason) {
			return &errHoldRenewRefused{dispatchHoldCodeReasonNotFresh, "a renewal needs a reason this episode has not used"}
		}
	}
	if newExp.Before(cur) {
		return &errHoldRenewRefused{dispatchHoldCodeRenewShortens, "a renewal replaces the expiry with now plus expires_in_minutes and may not shorten the remaining time"}
	}
	return nil
}

// renew replaces the active episode's expiry with now+N.
func (h *holdActHandler) renew() (holdActOutcome, bool) {
	ctx, s, runID := h.r.Context(), h.s, h.runRow.ID
	chain, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
	if err != nil {
		return h.fail("could not read the run's dispatch hold state; nothing was recorded", err)
	}
	now := s.nowFunc().UTC()
	open := chain.open()
	if open == nil {
		s.writeError(h.w, h.r, http.StatusConflict, dispatchHoldCodeNotRenewable,
			"the run has no active dispatch hold episode to renew", map[string]any{"run_id": runID.String()})
		return holdActOutcome{}, true
	}
	if h.act.EpisodeSequence > 0 && h.act.EpisodeSequence != open.Sequence {
		return holdActOutcome{}, false
	}
	setter := setterOf(open)
	switch {
	case h.seat != nil:
		if ref := s.admitWatchRenew(ctx, h.runRow); ref != nil {
			return h.refuse(ref)
		}
		if ref := watchOwnsEpisode(*h.seat, setter); ref != nil {
			return h.refuse(ref)
		}
	case watchProtectedEpisode(open):
		if _, done := h.authorize(open, dispatchHoldCodeRenewForbidden, runDispatchHoldActionRenew); done {
			return holdActOutcome{}, true
		}
	}
	minutes := time.Duration(h.act.ExpiresInMinutes) * time.Minute
	if rerr := renewCheck(chain, open.Sequence, h.act.Reason, now.Add(minutes), now); rerr != nil {
		return h.renewRefusal(rerr)
	}
	if hook := holdRenewBeforeCommit; hook != nil {
		hook()
	}
	setSeq, reason := open.Sequence, h.act.Reason
	newExp := now.Add(minutes)
	payload := dispatchHoldRenewedPayload{RenewsSetSequence: setSeq, Reason: reason, ExpiresAt: newExp, Actor: h.id.Subject}
	p, err := h.params(CategoryRunDispatchHoldRenewed, payload)
	if err != nil {
		return h.fail("could not encode the dispatch hold record; nothing was recorded", err)
	}
	entry, err := h.commit(p, func(ctx context.Context, read audit.ChainReader) error {
		c, err := readRunDispatchChain(ctx, read, runID)
		if err != nil {
			return err
		}
		return renewCheck(c, setSeq, reason, newExp, s.nowFunc())
	})
	if err != nil {
		var rr *errHoldRenewRefused
		if errors.As(err, &rr) {
			return h.renewRefusal(err)
		}
		return h.commitErr(err, errRunDispatchHoldEpisodeMoved)
	}
	return holdActOutcome{entry: entry, episode: open}, false
}

func (h *holdActHandler) renewRefusal(err error) (holdActOutcome, bool) {
	var rr *errHoldRenewRefused
	if !errors.As(err, &rr) {
		return holdActOutcome{}, false // moved: changed:false
	}
	return h.refuse(&watchHoldRefusal{Status: http.StatusConflict, Code: rr.code, Message: rr.msg,
		Details: map[string]any{"run_id": h.runRow.ID.String()}})
}

// triggerHoldDelay fires the detached bounded-delay evaluation for a
// watch-set episode's delay key.
func (s *Server) triggerHoldDelay(ctx context.Context, episode *audit.Entry) {
	if !watchSetEpisode(episode) {
		return
	}
	account := ""
	if episode.AccountID != nil {
		account = episode.AccountID.String()
	}
	s.evaluateWatchHoldDelayDetached(ctx, account, setterOf(episode).DelayKey)
}

// errWatchClearanceNotReleasable is the clearance release guard's refusal:
// the observed episode is active but is not a clearance episode this seat
// may release (clearanceEpisodeReleasable), or its clearance_id is not the
// one the caller decided on. Nothing is recorded.
var errWatchClearanceNotReleasable = errors.New("watch clearance: the active episode is not a clearance hold this seat may release")

// clearanceCommitHoldSet is the INNER hold-set core (#6036 C0a, C0b, L3): it
// appends one run_dispatch_hold_set row carrying payload under guard, on the
// caller's live-seat transaction tx (the audit repository's
// GuardedChainAppender when tx is nil, the memory store). base supplies the
// run, timestamp and actor; the core forces the category and encodes payload
// as given.
//
// A seat without hold_dispatch is refused errWatchClearanceNoGrant before
// anything is encoded or appended, so nothing is recorded. The core never
// reorders, filters or caps evidence_paths: the verb's request order stands
// (L3), and the trigger path bounds its evidence with
// clearanceBoundEvidencePaths BEFORE calling it. A guard refusal is returned
// unwrapped.
func (s *Server) clearanceCommitHoldSet(ctx context.Context, tx pgx.Tx, seat watchseat.Seat, base audit.ChainAppendParams, payload runDispatchHoldAuditPayload, guard audit.AppendGuard) (*audit.Entry, error) {
	if !seat.Holds(watchseat.GrantHoldDispatch) {
		return nil, errWatchClearanceNoGrant
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", CategoryRunDispatchHoldSet, err)
	}
	base.Category = CategoryRunDispatchHoldSet
	base.Payload = raw
	return s.watchHoldAppendTx(ctx, tx, base, guard)
}

// clearanceBoundEvidencePaths bounds the clearance TRIGGER's evidence paths
// (#6036 U2): every path holdEvidencePathInvalid refuses is dropped and
// counted (droppedInvalid), the valid paths are deduplicated and sorted, and
// only the first holdEvidenceMaxPaths are kept; the rest are counted
// (overflow). The verb never calls it: a verb set keeps its validated request
// order (L3).
func clearanceBoundEvidencePaths(paths []string) (bounded []string, droppedInvalid, overflow int) {
	seen := make(map[string]struct{}, len(paths))
	valid := make([]string, 0, len(paths))
	for _, p := range paths {
		if holdEvidencePathInvalid(p) != "" {
			droppedInvalid++
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		valid = append(valid, p)
	}
	sort.Strings(valid)
	if len(valid) > holdEvidenceMaxPaths {
		overflow = len(valid) - holdEvidenceMaxPaths
		valid = valid[:holdEvidenceMaxPaths]
	}
	return valid, droppedInvalid, overflow
}

// clearanceCommitHoldRelease is the clearance RELEASE core (#6036 V6, L6): a
// guarded clear of subjectID's episode observedSetSeq, on the caller's
// live-seat transaction tx (the GuardedChainAppender when tx is nil). Its
// guard, over the tx-bound reader of the subject's OWN chain, requires:
//
//   - episodeStillActive: the active episode (lapse applied) is still
//     observedSetSeq, else errRunDispatchHoldEpisodeMoved;
//   - clearanceEpisodeReleasable: this seat's own generation set it, the
//     clearance trigger initiated it and its clearance_id parses; and that
//     clearance_id equals clearanceID, else errWatchClearanceNotReleasable.
//
// So a manual watch set, an operator set, another generation's episode or a
// different clearance is never released here. Because the episode is read
// from the subject's own chain and the verb cannot stamp initiated_by, a
// releasable episode's clearance_id belongs to this subject (Y6).
//
// It does NOT require hold_dispatch: it removes only a restriction the server
// set for this seat generation, and requiring the grant would strand the hold
// after a grant change. A release by a seat without the grant stamps
// authority {kind clearance_release_no_grant} on the cleared row. That is
// defence in depth: seat grants are immutable (migration 0123
// watch_seats_refuse_update), so it is unreachable in production and its test
// fixture is hand-built (Y7).
//
// The cleared row carries the fixed watchClearanceReleaseReason, release
// manual, cleared_setter_kind watch, the seat's subject as actor and the
// clearance marker {initiated_by, trigger, clearance_id}.
func (s *Server) clearanceCommitHoldRelease(ctx context.Context, tx pgx.Tx, seat watchseat.Seat, subjectID uuid.UUID, observedSetSeq int64, clearanceID, trigger string) (*audit.Entry, error) {
	subject := seat.Subject()
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: watchClearanceReleaseReason,
		Actor: subject, ClearsSetSequence: observedSetSeq}
	payload.Release = dispatchHoldReleaseManual
	payload.ClearedSetterKind = dispatchHoldSetterWatch
	payload.watchClearanceHoldMarker = watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: trigger, ClearanceID: clearanceID}
	if !seat.Holds(watchseat.GrantHoldDispatch) {
		payload.Authority = &dispatchHoldAuthority{Kind: watchClearanceAuthorityNoGrant}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", CategoryRunDispatchHoldCleared, err)
	}
	kind := actorKindForSubject(subject)
	p := audit.ChainAppendParams{RunID: subjectID, Timestamp: s.nowFunc().UTC(), Category: CategoryRunDispatchHoldCleared,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw}
	return s.watchHoldAppendTx(ctx, tx, p, func(ctx context.Context, read audit.ChainReader) error {
		if err := episodeStillActive(ctx, read, subjectID, observedSetSeq, s.nowFunc()); err != nil {
			return err
		}
		sets, err := read.ListForRunByCategory(ctx, subjectID, CategoryRunDispatchHoldSet)
		if err != nil {
			return fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldSet, subjectID, err)
		}
		var set *audit.Entry
		for _, e := range sets {
			if e != nil && e.Sequence == observedSetSeq {
				set = e
			}
		}
		var sp runDispatchHoldAuditPayload
		if set == nil || !decodeHoldPayload(set, &sp) {
			return errWatchClearanceNotReleasable
		}
		if !clearanceEpisodeReleasable(seat, setterOf(set), sp.watchClearanceHoldMarker) || sp.ClearanceID != clearanceID {
			return errWatchClearanceNotReleasable
		}
		return nil
	})
}
