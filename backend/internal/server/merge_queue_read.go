package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// The per-base merge-queue read (ADR-093 slice 1 D7, E87.4 / #4295):
// GET /v0/repos/{owner}/{name}/merge-queue[?base_ref=]. README.md § "Merge
// queue read" is the contract.

// mergeQueueETASamples bounds the line-turn history the ETA median reads: the
// base's newest N merged entries (mergequeue.Store.RecentLineTurns).
const mergeQueueETASamples = 10

// scopeMergeQueueRead is the read's scope tier: the gate view's read:audit,
// the same tier as the cross-run scope-overlap read, because the payload names
// other runs' ids and heads.
const scopeMergeQueueRead = scopeGateViewRead

// mergeQueueETABasisNote is the constant statement of what eta_seconds
// measures (approval condition C9).
const mergeQueueETABasisNote = "eta_seconds = position x the median line-turn time (admission to merge) of the base's newest merged entries; until ADR-093 slice 2's merge-on-pass lands a line turn includes the operator's merge step, so the estimate is as fast as the operator merges"

// Head-of-line current-head degrade reasons: the forge read is best-effort,
// so each names why current_head_sha is absent and the read still answers 200.
const (
	mergeQueueHeadRunReadFailed      = "run_read_failed"
	mergeQueueHeadForgeUnwired       = "forge_unwired"
	mergeQueueHeadPullRequestUnknown = "pull_request_unresolvable"
	mergeQueueHeadForgeReadFailed    = "forge_read_failed"
)

// mergeQueueReadResponse is the read's body. The MCP mirror
// (backend/internal/mcpserver/client.go) decodes it; the json tags MUST
// byte-match or a field silently decodes to its zero value.
type mergeQueueReadResponse struct {
	Repo string `json:"repo"`
	// Bases is one block per base ref: the requested one, or every base of
	// the repository in the caller's account with an active entry, a
	// standing merge window or a standing occupancy. Never nil.
	Bases []mergeQueueBaseView `json:"bases"`
}

// mergeQueueBaseView is one (account, repository, base ref) queue.
type mergeQueueBaseView struct {
	BaseRef string `json:"base_ref"`
	// Entries are the base's active entries in the store's queue order
	// (ListForBase): the live entry first, then unmarked held entries by
	// (COALESCE(order_key, enqueued_at), id) — FIFO by eligibility time
	// unless an operator promote set the order key (ADR-093 D2, promoted) —
	// then YIELDED held entries (ADR-112 R3: admission skips them until a
	// re-probe clears the marker). Never nil.
	Entries []mergeQueueEntryView `json:"entries"`
	// HeadOfLine is the first entry (the live one, or the next held entry to
	// admit when none is live; a yielded entry only when every held entry is
	// yielded) with its PR's current head; omitted when the base has no
	// active entry.
	HeadOfLine *mergeQueueHeadOfLine `json:"head_of_line,omitempty"`
	ETABasis   mergeQueueETABasis    `json:"eta_basis"`
	// Ejections are the base's UNRESOLVED ejections (ADR-093 D4, slice 3):
	// ejected rows still their run's newest row (no re-entry since), newest
	// settle first, at most mergeQueueEjectionLimit, in the caller's account,
	// each projected by mergeQueueEjectionProjectionFor. Never nil; empty
	// when the store lacks the mergequeue.EjectionReader capability.
	Ejections []mergeQueueEjectionView `json:"ejections"`
	// The ADR-150 D8 fields (#5651, merge_queue_train_read.go), all additive:
	// at effective depth 1 every field above is unchanged.
	//
	// EffectiveDepth is resolved for the head-of-line entry's run; a run read
	// failure fails closed to depth 1, declaration_unreadable.
	EffectiveDepth mergeQueueEffectiveDepthView `json:"effective_depth"`
	// TrainRevision is the train row's revision; 0 with no train row or
	// without the mergequeue.TrainViewReader capability.
	TrainRevision int64 `json:"train_revision"`
	// Train is the listed train positions (mergeQueueTrainPositionsFor).
	// Never nil; empty without the capability.
	Train []mergeQueueTrainPositionView `json:"train"`
	// UnplacedReservation is the unresolved landing reservation when it names
	// no listed position; omitted otherwise.
	UnplacedReservation *mergeQueueLandingReservationView `json:"unplaced_reservation,omitempty"`
	// Wait is the enqueue-to-landing wait statistics; samples 0 without the
	// mergequeue.LandingWaitReader capability.
	Wait mergeQueueWaitView `json:"wait"`
	// MergeWindow is the base's STANDING operator merge window (ADR-156,
	// #5753): waiting or in_effect, with its sanitised last forge read error
	// (X8a egress). Omitted when no window stands or the queue store keeps no
	// windows. Set by handleGetMergeQueue only (the REST read, mirrored over
	// MCP by fishhawk_get_merge_queue), never by mergeQueueBaseViewFor.
	MergeWindow *mergeWindowView `json:"merge_window,omitempty"`
	// Occupancies are the base's ADR-152 D2 occupancies (#5721): each
	// standing dispatch occupancy with its run, PR and age, oldest first, then
	// the in-effect merge window (ADR-156 D1/D5; mergeQueueOccupanciesFor).
	// Never nil on the REST read; no dispatch rows without the
	// mergequeue.OccupancyStore capability. Set by handleGetMergeQueue only.
	Occupancies []mergeQueueOccupancyView `json:"occupancies"`
	// ExternalAdvances are the base's newest ADR-152 D4 external-advance
	// records (#5721), newest first, at most mergeQueueExternalAdvanceLimit
	// (mergeQueueExternalAdvancesFor). Never nil on the REST read; empty
	// without the mergequeue.ExternalAdvanceStore capability. Set by
	// handleGetMergeQueue only.
	ExternalAdvances []mergeQueueExternalAdvanceView `json:"external_advances"`
}

// mergeQueueEntryView is one active entry.
type mergeQueueEntryView struct {
	RunID   string `json:"run_id"`
	EntryID string `json:"entry_id"`
	State   string `json:"state"`
	// Phase is a live entry's progress; omitted while held (the store
	// clears it on every held row). handleGetMergeQueue replaces a recorded
	// verifying with the derived pass phase (#5683); the base view the
	// watch composer reads keeps the recorded value.
	Phase string `json:"phase,omitempty"`
	// Position is the 1-based place among the base's held entries; omitted
	// (0) for the live entry.
	Position int `json:"position,omitempty"`
	// MergeIntent is whether the operator's merge_run recorded merge intent
	// on the entry (ADR-093 D2); false for a rebase-path entry. Always on
	// the wire.
	MergeIntent   bool       `json:"merge_intent"`
	MergeIntentAt *time.Time `json:"merge_intent_at,omitempty"`
	// Promoted is whether an operator promote (ADR-093 D2,
	// fishhawk_promote_merge_queue_entry) set the entry's order key, so it
	// sorts ahead of its enqueue time. Always on the wire.
	Promoted        bool       `json:"promoted"`
	EnqueuedAt      time.Time  `json:"enqueued_at"`
	AdmittedAt      *time.Time `json:"admitted_at,omitempty"`
	AnchoredHeadSHA string     `json:"anchored_head_sha"`
	AnchoredBaseSHA string     `json:"anchored_base_sha,omitempty"`
	// ETASeconds is a held entry's estimated wait: Position x the median
	// line turn; at effective train depth above 1, (k-1) x the median for a
	// held entry at listed train position k (0: no train positions ahead).
	// Omitted for the live entry, for a YIELDED entry (it waits on the
	// operator, not the line) and when the base has no merged history.
	ETASeconds *int64 `json:"eta_seconds,omitempty"`
	// The ADR-112 R5 yield fields (mergeQueueYieldProjection): omitted on an
	// entry with no yield marker and no approval-wait anchor.
	YieldReason           string     `json:"yield_reason,omitempty"`
	YieldDetail           string     `json:"yield_detail,omitempty"`
	YieldedAt             *time.Time `json:"yielded_at,omitempty"`
	NextStep              string     `json:"next_step,omitempty"`
	ApprovalWaitStartedAt *time.Time `json:"approval_wait_started_at,omitempty"`
	// DispatchClaim is the run's merge-dispatch claim (ADR-093 approval
	// condition D1, ruling R2): present while a claim exists, so a
	// dispatch_failed claim holding the line is visible. Omitted with none.
	DispatchClaim *mergeQueueDispatchClaimView `json:"dispatch_claim,omitempty"`
	// The #5683 head-of-line projections (merge_candidate_pass.go), applied
	// by handleGetMergeQueue AFTER the base view is built: a live verifying
	// entry's derived phase and its verify_* fields, and merge_refusal.
	headOfLineWireFields
}

// mergeQueueDispatchClaimView is one run's merge_dispatch_claims row.
type mergeQueueDispatchClaimView struct {
	// State is dispatched or dispatch_failed.
	State string `json:"state"`
	// Path is the claiming dispatch path: inline, delegated or queue.
	Path      string    `json:"path"`
	HeadSHA   string    `json:"head_sha"`
	ClaimedAt time.Time `json:"claimed_at"`
	// AgeSeconds is the claim's age at read time.
	AgeSeconds int64      `json:"age_seconds"`
	FailedAt   *time.Time `json:"failed_at,omitempty"`
	// Reason is a dispatch_failed claim's recorded forge failure.
	Reason string `json:"reason,omitempty"`
	// Orphan labels a crash-left QUEUE claim (ADR-109 A1, #4711):
	// orphaned or orphaned_by_restart (mergeQueueDispatchClaimOrphan).
	// Omitted otherwise, and "orphaned" is omitted when the database clock
	// cannot be read.
	Orphan string `json:"orphan,omitempty"`
}

// The dispatch-claim orphan labels (ADR-109 A1, #4711), shared by the
// merge-queue read's dispatch_claim.orphan and the run read's
// merge_candidate_queue.dispatch_claim_orphan.
const (
	// mergeQueueClaimOrphaned: a queue claim still dispatched past
	// mergeQueueCrashLeftClaimAge on the database clock. On a merging entry
	// the next restart resume releases it when the PR reads open and
	// unmerged, before the forge-approval fold (ADR-109 A2). On any other
	// phase (an orphan left before A2) the next merge-on-pass decision whose
	// fold approves releases it in step 8, the backstop; while that fold does
	// not approve, the claim holds the head (ADR-109: a claimed dispatch is
	// never yielded).
	mergeQueueClaimOrphaned = "orphaned"
	// mergeQueueClaimOrphanedByRestart: a queue claim the restart resume
	// moved to dispatch_failed (orphaned_by_restart, the unreadable-PR arm).
	// It holds for the operator re-arm; nothing releases it automatically.
	mergeQueueClaimOrphanedByRestart = "orphaned_by_restart"
)

// mergeQueueDispatchClaimOrphan labels c: orphaned for a queue claim still
// dispatched whose non-zero claimed_at is older than
// mergeQueueCrashLeftClaimAge against dbNow (only when clockOK: the same
// predicate as mergeQueueClaimCrashLeft, so the label never names a claim the
// resume or step 8 would not judge crash-left); orphaned_by_restart for a queue dispatch_failed
// claim whose cause is orphaned_by_restart; "" otherwise (inline and delegated
// claims are never labelled). The decision never reads the label.
func mergeQueueDispatchClaimOrphan(c mergequeue.DispatchClaim, dbNow time.Time, clockOK bool) string {
	if c.Path != mergeDispatchPathQueue {
		return ""
	}
	switch c.State {
	case mergequeue.DispatchDispatched:
		if clockOK && !c.ClaimedAt.IsZero() && c.ClaimedAt.Before(dbNow.Add(-mergeQueueCrashLeftClaimAge)) {
			return mergeQueueClaimOrphaned
		}
	case mergequeue.DispatchFailed:
		if c.FailureCause == mergeQueueResumeReasonOrphanedByRestart {
			return mergeQueueClaimOrphanedByRestart
		}
	}
	return ""
}

// mergeQueueReadClock returns a read-once database clock for the orphan
// label: the first call reads Resumer.DatabaseNow, later calls reuse it. Only
// a queue dispatched claim calls it (mergeQueueDispatchClaimOrphanFor), so a
// read with no such claim never touches the clock. A store without the
// Resumer capability or a failed read yields (zero, false): the label is
// omitted and the caller's read never fails on it.
func (s *Server) mergeQueueReadClock(ctx context.Context) func() (time.Time, bool) {
	var (
		read bool
		now  time.Time
		ok   bool
	)
	return func() (time.Time, bool) {
		if read {
			return now, ok
		}
		read = true
		rs, has := s.cfg.MergeQueue.(mergequeue.Resumer)
		if !has {
			return now, false
		}
		n, err := rs.DatabaseNow(ctx)
		if err != nil {
			s.cfg.Logger.Warn("merge queue: database clock read failed; omitting the orphaned dispatch-claim label", "error", err.Error())
			return now, false
		}
		now, ok = n, true
		return now, ok
	}
}

// mergeQueueDispatchClaimOrphanFor labels c, reading clock only for a queue
// dispatched claim.
func mergeQueueDispatchClaimOrphanFor(c mergequeue.DispatchClaim, clock func() (time.Time, bool)) string {
	var (
		now time.Time
		ok  bool
	)
	if c.Path == mergeDispatchPathQueue && c.State == mergequeue.DispatchDispatched {
		now, ok = clock()
	}
	return mergeQueueDispatchClaimOrphan(c, now, ok)
}

// mergeQueueHeadOfLine is the base's first entry plus its PR's live head.
type mergeQueueHeadOfLine struct {
	RunID           string `json:"run_id"`
	EntryID         string `json:"entry_id"`
	State           string `json:"state"`
	Phase           string `json:"phase,omitempty"`
	AnchoredHeadSHA string `json:"anchored_head_sha"`
	// CurrentHeadSHA is the PR head read from the forge now; when it
	// differs from AnchoredHeadSHA the admission re-anchors before the pass.
	CurrentHeadSHA string `json:"current_head_sha,omitempty"`
	// CurrentHeadUnavailable names why CurrentHeadSHA is absent:
	// run_read_failed, forge_unwired, pull_request_unresolvable or
	// forge_read_failed.
	CurrentHeadUnavailable string `json:"current_head_unavailable,omitempty"`
	// The ADR-112 R5 yield fields, as on mergeQueueEntryView.
	YieldReason           string     `json:"yield_reason,omitempty"`
	YieldDetail           string     `json:"yield_detail,omitempty"`
	YieldedAt             *time.Time `json:"yielded_at,omitempty"`
	NextStep              string     `json:"next_step,omitempty"`
	ApprovalWaitStartedAt *time.Time `json:"approval_wait_started_at,omitempty"`
	// The #5683 head-of-line projections, as on mergeQueueEntryView.
	headOfLineWireFields
}

// mergeQueueYieldProjection is the ADR-112 R5 yield projection of one entry,
// shared by every read surface (the queue read's entries and head_of_line,
// and runMergeCandidateQueuePayload on the run read and the gate view) so
// they cannot disagree. ON A YIELDED ENTRY: yield_reason (the closed
// vocabulary, merge_queue_yield.go), yield_detail passed through THE
// sanitiser mergeQueueYieldDetail (forge-derived, untrusted: tokens
// redacted, cut at the first line break, control characters dropped,
// bounded), yielded_at, and next_step DERIVED from the reason through the
// total mapping mergeQueueYieldNextStep (never stored). approval_wait_started_at
// is the episode's persisted head-of-line wait anchor, carried whenever set
// (a live entry waiting at the head, or a yielded one). An entry with neither
// carries the zero value, so every field is omitted.
type mergeQueueYieldProjection struct {
	Reason                string
	Detail                string
	YieldedAt             *time.Time
	NextStep              string
	ApprovalWaitStartedAt *time.Time
}

// mergeQueueYieldProjectionFor projects e's yield marker and wait anchor.
func mergeQueueYieldProjectionFor(e mergequeue.Entry) mergeQueueYieldProjection {
	p := mergeQueueYieldProjection{ApprovalWaitStartedAt: e.ApprovalWaitStartedAt}
	if !e.Yielded() {
		return p
	}
	p.Reason = e.YieldReason
	p.Detail = mergeQueueYieldDetail(e.YieldDetail)
	p.YieldedAt = e.YieldedAt
	p.NextStep = mergeQueueYieldNextStep(e.YieldReason)
	return p
}

// mergeQueueETABasis is what every eta_seconds on the base is derived from.
type mergeQueueETABasis struct {
	// Samples is how many merged line turns the median read (at most
	// mergeQueueETASamples).
	Samples int `json:"samples"`
	// MedianSeconds is their median, rounded to the second; omitted with no
	// samples.
	MedianSeconds *int64 `json:"median_seconds,omitempty"`
	Note          string `json:"note"`
}

// handleGetMergeQueue implements GET /v0/repos/{owner}/{name}/merge-queue.
//
// Read authorization: the payload names other runs' ids and heads, so a
// run-bound mcp:run:<uuid> token is refused 403 run_token_forbidden
// (isRunBoundSubject). Every other caller must clear scopeMergeQueueRead
// (read:audit) via requireWriteScope: 401 anonymous, 403 insufficient_scope
// for a token missing it; a cookie-session operator passes. The repository is
// a point read (403 repo_forbidden when not visible). Both authorization
// checks run BEFORE the unwired-queue 503 (merge_queue_unconfigured), as on
// the sibling merge verb, so an unauthenticated or under-scoped caller cannot
// learn whether the deployment wires a merge queue.
//
// Account scope: the caller identity's AccountID is the Base account, so
// another account's queue on the same repository and base ref is structurally
// unreadable; an untenanted caller reads the untenanted queue. A non-UUID
// account fails closed 500 (callerAccountUUID).
//
// Store reads fail closed (500); the head-of-line forge read is best-effort
// (current_head_unavailable names the degrade, the read answers 200).
func (s *Server) handleGetMergeQueue(w http.ResponseWriter, r *http.Request) {
	if isRunBoundSubject(IdentityFrom(r.Context()).Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not read the merge queue; it names other runs and their heads", nil)
		return
	}
	if !s.requireWriteScope(w, r, scopeMergeQueueRead) {
		return
	}
	if s.cfg.MergeQueue == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_queue_unconfigured",
			"the merge-queue read requires a configured merge queue", nil)
		return
	}
	acct, ok := s.callerAccountUUID(w, r)
	if !ok {
		return
	}
	account := ""
	if acct != nil {
		account = acct.String()
	}
	repo := r.PathValue("owner") + "/" + r.PathValue("name")
	if !s.enforceRepoVisibility(w, r, repo) {
		return
	}
	ctx := r.Context()

	var bases []mergequeue.Base
	if ref := r.URL.Query().Get("base_ref"); ref != "" {
		bases = []mergequeue.Base{{AccountID: account, Repo: repo, BaseRef: ref}}
	} else {
		all, err := s.cfg.MergeQueue.ActiveBases(ctx)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list merge-queue bases failed", nil)
			return
		}
		for _, b := range all {
			if b.AccountID == account && b.Repo == repo {
				bases = append(bases, b)
			}
		}
		// A base with a standing merge window and no active entry is listed
		// too, so a window-only base is visible (ADR-156).
		windowBases, err := s.mergeWindowStandingBases(ctx, account, repo)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list merge windows failed", nil)
			return
		}
		for _, b := range windowBases {
			if !slices.Contains(bases, b) {
				bases = append(bases, b)
			}
		}
		// A base with a standing ADR-152 D2 occupancy and neither an entry nor
		// a window is listed too, so an occupied base is visible (#5721).
		// OccupiedBases lists every account's bases; filter as ActiveBases.
		if occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore); ok {
			occupied, err := occ.OccupiedBases(ctx)
			if err != nil {
				s.writeError(w, r, http.StatusInternalServerError, "internal_error",
					"list occupied merge bases failed", nil)
				return
			}
			for _, b := range occupied {
				if b.AccountID == account && b.Repo == repo && !slices.Contains(bases, b) {
					bases = append(bases, b)
				}
			}
		}
	}

	resp := mergeQueueReadResponse{Repo: repo, Bases: make([]mergeQueueBaseView, 0, len(bases))}
	refusalVisible := headOfLineWireRefusalVisible(IdentityFrom(ctx))
	for _, b := range bases {
		view, err := s.mergeQueueBaseViewFor(ctx, b)
		if err != nil {
			s.cfg.Logger.Warn("merge-queue read failed", "repo", repo, "base_ref", b.BaseRef, "error", err.Error())
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read the merge queue failed", map[string]any{"base_ref": b.BaseRef})
			return
		}
		// The #5683 projections run here, never inside mergeQueueBaseViewFor,
		// so the watch composer keeps the recorded phase.
		s.headOfLineWireOverlayBase(ctx, &view, refusalVisible)
		win, err := s.mergeWindowViewForBase(ctx, b)
		if err != nil {
			s.cfg.Logger.Warn("merge-queue read: merge window read failed", "repo", repo, "base_ref", b.BaseRef, "error", err.Error())
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read the merge window failed", map[string]any{"base_ref": b.BaseRef})
			return
		}
		view.MergeWindow = win
		if view.Occupancies, err = s.mergeQueueOccupanciesFor(ctx, b, win); err != nil {
			s.cfg.Logger.Warn("merge-queue read: base occupancy read failed", "repo", repo, "base_ref", b.BaseRef, "error", err.Error())
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read the base occupancies failed", map[string]any{"base_ref": b.BaseRef})
			return
		}
		if view.ExternalAdvances, err = s.mergeQueueExternalAdvancesFor(ctx, b); err != nil {
			s.cfg.Logger.Warn("merge-queue read: external advance read failed", "repo", repo, "base_ref", b.BaseRef, "error", err.Error())
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read the external advances failed", map[string]any{"base_ref": b.BaseRef})
			return
		}
		resp.Bases = append(resp.Bases, view)
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// The occupancy kinds of a base's occupancies[] (ADR-152 D2, #5721).
const (
	// mergeQueueOccupancyDispatch: a merge_base_occupancies row, a claimed
	// merge dispatch that owns the base until its PR is observed merged or
	// closed, or a typed refusal releases it.
	mergeQueueOccupancyDispatch = "dispatch"
	// mergeQueueOccupancyMergeWindow: an operator merge window in effect,
	// an occupancy from take-effect (ADR-156 D1/D5).
	mergeQueueOccupancyMergeWindow = "merge_window"
)

// mergeQueueOccupancyView is one occupancy of a base (#5721). It names other
// runs, so it is on the REST read only (never the watch passthrough).
type mergeQueueOccupancyView struct {
	// Kind is dispatch or merge_window.
	Kind string `json:"kind"`
	// RunID is a dispatch occupancy's run; omitted for a window.
	RunID string `json:"run_id,omitempty"`
	// WindowID is a merge_window occupancy's window; omitted for a dispatch.
	WindowID string `json:"window_id,omitempty"`
	// Path (inline, delegated or queue) and HeadSHA are a dispatch
	// occupancy's claimed dispatch path and head; omitted for a window.
	Path    string `json:"path,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`
	// PRNumber and PullRequestURL are the run's PR (a dispatch, read from the
	// run) or the window's named PR. Omitted when PullRequestUnavailable is
	// set.
	PRNumber       int64  `json:"pr_number,omitempty"`
	PullRequestURL string `json:"pull_request_url,omitempty"`
	// PullRequestUnavailable names why a dispatch occupancy's PR is absent:
	// run_read_failed (the run read failed or no run repository is wired)
	// or pull_request_unresolvable (the run names no PR). The read still
	// answers 200.
	PullRequestUnavailable string `json:"pull_request_unavailable,omitempty"`
	// OccupiedSince is when the occupancy began: the claim's occupancy row,
	// or the window's take-effect.
	OccupiedSince time.Time `json:"occupied_since"`
	// AgeSeconds is the occupancy's age at read time (a dispatch on the
	// database clock).
	AgeSeconds int64 `json:"age_seconds"`
	// UncertainAt is set on a dispatch occupancy marked uncertain (a
	// dispatch_failed claim or an orphan release): it never moves and only
	// the PR's observed outcome ends it.
	UncertainAt *time.Time `json:"uncertain_at,omitempty"`
}

// mergeQueueOccupanciesFor projects b's occupancies: its dispatch
// occupancies in store order (OccupanciesForBase: oldest first), each with
// its run's PR read best-effort, then win when it is in effect (a window
// takes effect only once no dispatch is outstanding, ADR-156 D5). Never nil;
// the dispatch rows are absent without the mergequeue.OccupancyStore
// capability. A store read error is returned.
func (s *Server) mergeQueueOccupanciesFor(ctx context.Context, b mergequeue.Base, win *mergeWindowView) ([]mergeQueueOccupancyView, error) {
	out := []mergeQueueOccupancyView{}
	if occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore); ok {
		rows, err := occ.OccupanciesForBase(ctx, b)
		if err != nil {
			return nil, err
		}
		for _, st := range rows {
			v := mergeQueueOccupancyView{
				Kind: mergeQueueOccupancyDispatch, RunID: st.RunID.String(), Path: st.Path, HeadSHA: st.HeadSHA,
				OccupiedSince: st.OccupiedSince.UTC(), AgeSeconds: max(int64(st.Age/time.Second), 0),
				UncertainAt: utcPtr(st.UncertainAt),
			}
			v.PRNumber, v.PullRequestURL, v.PullRequestUnavailable = s.mergeQueueOccupancyPR(ctx, st.RunID)
			out = append(out, v)
		}
	}
	if win != nil && win.EffectiveAt != nil { // a standing window with effective_at is in effect
		out = append(out, mergeQueueOccupancyView{
			Kind: mergeQueueOccupancyMergeWindow, WindowID: win.WindowID, PRNumber: win.PRNumber, PullRequestURL: win.PRURL,
			OccupiedSince: *win.EffectiveAt, AgeSeconds: max(int64(time.Since(*win.EffectiveAt)/time.Second), 0),
		})
	}
	return out, nil
}

// mergeQueueOccupancyPR reads a dispatch occupancy's run for its PR,
// best-effort: (number, url, "") or (0, "", the degrade reason).
func (s *Server) mergeQueueOccupancyPR(ctx context.Context, runID uuid.UUID) (int64, string, string) {
	if s.cfg.RunRepo == nil {
		return 0, "", mergeQueueHeadRunReadFailed
	}
	r, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil || r == nil {
		if err == nil {
			err = errors.New("the run read returned no run")
		}
		s.cfg.Logger.Warn("merge-queue read: occupancy run read failed; omitting its pull request",
			"run_id", runID.String(), "error", err.Error())
		return 0, "", mergeQueueHeadRunReadFailed
	}
	n := parsePRNumberFromURL(r.PullRequestURL)
	if n <= 0 {
		return 0, "", mergeQueueHeadPullRequestUnknown
	}
	return int64(n), *r.PullRequestURL, ""
}

// mergeQueueExternalAdvanceLimit bounds a base's external_advances[].
const mergeQueueExternalAdvanceLimit = 10

// mergeQueueExternalAdvanceView is one ADR-152 D4 external-advance record
// (#5721; ADR-156 D5 adds window_id). Actor is forge-derived text, sanitised
// when stored AND again on this egress.
type mergeQueueExternalAdvanceView struct {
	ID             string `json:"id"`
	ObservedTipSHA string `json:"observed_tip_sha"`
	PriorTipSHA    string `json:"prior_tip_sha,omitempty"`
	// PRNumber and PullRequestURL name the merged pull request;
	// PushedCommitSHA (the observed tip) names an advance with no confirmed PR.
	PRNumber        int64  `json:"pr_number,omitempty"`
	PullRequestURL  string `json:"pull_request_url,omitempty"`
	PushedCommitSHA string `json:"pushed_commit_sha,omitempty"`
	// Actor is the forge-reported merger or push sender; omitted when the
	// forge reported none.
	Actor string `json:"actor,omitempty"`
	// Attribution is fishhawk, external or unknown; AttributionBasis is the
	// closed server vocabulary naming the evidence it rests on.
	Attribution      string `json:"attribution"`
	AttributionBasis string `json:"attribution_basis"`
	// AttributedRunID is the in-account run whose dispatch evidence made the
	// attribution fishhawk; omitted otherwise.
	AttributedRunID string `json:"attributed_run_id,omitempty"`
	// WindowID is the in-effect merge window whose OWN named PR merged
	// (ADR-156 D5); omitted for any other advance, and when the window read
	// failed (prescan_read_failed merge_windows).
	WindowID string `json:"window_id,omitempty"`
	// PrescanReadFailed names the ONE pre-scan read that failed while the
	// other established the base in scope: ownership or merge_windows.
	PrescanReadFailed string    `json:"prescan_read_failed,omitempty"`
	DeliveryID        string    `json:"delivery_id,omitempty"`
	ObservedAt        time.Time `json:"observed_at"`
}

// mergeQueueExternalAdvancesFor projects b's newest external-advance
// records, newest first. Never nil; empty without the
// mergequeue.ExternalAdvanceStore capability. A store read error is
// returned.
func (s *Server) mergeQueueExternalAdvancesFor(ctx context.Context, b mergequeue.Base) ([]mergeQueueExternalAdvanceView, error) {
	out := []mergeQueueExternalAdvanceView{}
	ea, ok := s.cfg.MergeQueue.(mergequeue.ExternalAdvanceStore)
	if !ok {
		return out, nil
	}
	rows, err := ea.ExternalAdvancesForBase(ctx, b, mergeQueueExternalAdvanceLimit)
	if err != nil {
		return nil, err
	}
	for _, a := range rows {
		v := mergeQueueExternalAdvanceView{
			ID: a.ID.String(), ObservedTipSHA: a.ObservedTipSHA, PriorTipSHA: a.PriorTipSHA, PRNumber: a.PRNumber,
			PullRequestURL: a.PRURL, PushedCommitSHA: a.PushedCommitSHA, Attribution: string(a.Attribution),
			AttributionBasis: string(a.Basis), PrescanReadFailed: string(a.PrescanReadFailed), DeliveryID: a.DeliveryID,
			ObservedAt: a.ObservedAt.UTC(),
		}
		if a.Actor != "" {
			v.Actor = sanitizeForgeReadDetail("", a.Actor) // forge-derived: sanitised again on egress
		}
		if a.AttributedRunID != nil {
			v.AttributedRunID = a.AttributedRunID.String()
		}
		if a.WindowID != nil {
			v.WindowID = a.WindowID.String()
		}
		out = append(out, v)
	}
	return out, nil
}

// mergeWindowStandingBases lists the bases of repo in account with a standing
// merge window; nil when the queue store keeps no windows.
func (s *Server) mergeWindowStandingBases(ctx context.Context, account, repo string) ([]mergequeue.Base, error) {
	if s.mergeWindows == nil {
		return nil, nil
	}
	all, err := s.mergeWindows.store.StandingMergeWindows(ctx)
	if err != nil {
		return nil, err
	}
	var out []mergequeue.Base
	for _, w := range all {
		if b := w.Base(); b.AccountID == account && b.Repo == repo {
			out = append(out, b)
		}
	}
	return out, nil
}

// mergeWindowViewForBase projects b's standing merge window, or nil. The
// stored last_forge_error is sanitised again on this egress (X8a).
func (s *Server) mergeWindowViewForBase(ctx context.Context, b mergequeue.Base) (*mergeWindowView, error) {
	if s.mergeWindows == nil {
		return nil, nil
	}
	w, err := s.mergeWindows.store.MergeWindowForBase(ctx, b)
	if err != nil || w == nil || !w.Standing() {
		return nil, err
	}
	v := mergeWindowViewOf(*w, time.Now())
	return &v, nil
}

// errMergeQueueRunRepoUnwired is the head-of-line run read's error when no
// run repository is wired.
var errMergeQueueRunRepoUnwired = errors.New("merge-queue read: no run repository is wired")

// mergeQueueBaseViewFor projects one base: its entries in queue order, the
// ETA basis, the head of line, the ejections and the ADR-150 D8 fields
// (effective depth, train, wait). A store read error is returned.
func (s *Server) mergeQueueBaseViewFor(ctx context.Context, b mergequeue.Base) (mergeQueueBaseView, error) {
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, b)
	if err != nil {
		return mergeQueueBaseView{}, err
	}
	turns, err := s.cfg.MergeQueue.RecentLineTurns(ctx, b, mergeQueueETASamples)
	if err != nil {
		return mergeQueueBaseView{}, err
	}
	view := mergeQueueBaseView{
		BaseRef:  b.BaseRef,
		Entries:  make([]mergeQueueEntryView, 0, len(entries)),
		ETABasis: mergeQueueETABasis{Samples: len(turns), Note: mergeQueueETABasisNote},
		Train:    []mergeQueueTrainPositionView{},
		Wait:     mergeQueueWaitView{Note: mergeQueueWaitNote},
	}
	median, haveMedian := medianLineTurnSeconds(turns)
	if haveMedian {
		view.ETABasis.MedianSeconds = &median
	}

	// The head-of-line run is read ONCE: the same row, or the same error,
	// feeds the effective depth and the head of line's current head, so the
	// two cannot disagree within one request.
	var holRun *run.Run
	var holRunErr error
	var eff mergequeue.EffectiveDepth
	if len(entries) > 0 {
		holRun, holRunErr = s.mergeQueueHeadOfLineRun(ctx, entries[0])
	}
	switch {
	case len(entries) == 0:
		eff = s.mergeQueueResolveDepth(ctx, b, nil)
	case holRunErr != nil:
		// Fail closed: the declaration cannot be read.
		eff = mergequeue.ResolveDepth(mergequeue.DepthInputs{DeclarationUnreadable: true})
	default:
		eff = s.mergeQueueResolveDepth(ctx, b, holRun)
	}
	view.EffectiveDepth = mergeQueueEffectiveDepthViewFor(eff)
	if tv, ok := s.cfg.MergeQueue.(mergequeue.TrainViewReader); ok {
		train, err := tv.TrainView(ctx, b)
		if err != nil {
			return mergeQueueBaseView{}, err
		}
		view.TrainRevision = train.Revision
		view.Train, view.UnplacedReservation = mergeQueueTrainPositionsFor(train, eff.Depth)
		if train.Found && train.Train.Stopped {
			view.EffectiveDepth.Stop = mergeQueueTrainStopFor(train.Train)
		}
	}
	if lw, ok := s.cfg.MergeQueue.(mergequeue.LandingWaitReader); ok {
		waits, err := lw.RecentLandingWaits(ctx, b, mergeQueueWaitSamples)
		if err != nil {
			return mergeQueueBaseView{}, err
		}
		view.Wait.Samples = len(waits)
		if m, p90, ok := landingWaitStats(waits); ok {
			view.Wait.MedianSeconds, view.Wait.P90Seconds = &m, &p90
		}
	}
	// At depth above 1 a held entry at listed train position k counts the
	// positions ahead of it (approval condition C5).
	trainPos := map[string]int{}
	if eff.Depth > 1 {
		view.ETABasis.Note = mergeQueueETABasisTrainNote
		for _, p := range view.Train {
			trainPos[p.EntryID] = p.Position
		}
	}

	held := 0
	clock := s.mergeQueueReadClock(ctx)
	for _, e := range entries {
		ev := mergeQueueEntryView{
			RunID:           e.RunID.String(),
			EntryID:         e.ID.String(),
			State:           string(e.State),
			Phase:           string(e.Phase),
			MergeIntent:     e.MergeIntentAt != nil,
			MergeIntentAt:   e.MergeIntentAt,
			Promoted:        e.Promoted(),
			EnqueuedAt:      e.EnqueuedAt,
			AdmittedAt:      e.AdmittedAt,
			AnchoredHeadSHA: e.AnchoredHeadSHA,
			AnchoredBaseSHA: e.AnchoredBaseSHA,
		}
		y := mergeQueueYieldProjectionFor(e)
		ev.YieldReason, ev.YieldDetail, ev.YieldedAt, ev.NextStep, ev.ApprovalWaitStartedAt =
			y.Reason, y.Detail, y.YieldedAt, y.NextStep, y.ApprovalWaitStartedAt
		claim, found, err := s.cfg.MergeQueue.MergeDispatch(ctx, e.RunID)
		if err != nil {
			return mergeQueueBaseView{}, err
		}
		if found {
			ev.DispatchClaim = &mergeQueueDispatchClaimView{
				State: string(claim.State), Path: claim.Path, HeadSHA: claim.HeadSHA, ClaimedAt: claim.ClaimedAt,
				AgeSeconds: int64(time.Since(claim.ClaimedAt) / time.Second), FailedAt: claim.FailedAt, Reason: claim.FailureCause,
				Orphan: mergeQueueDispatchClaimOrphanFor(claim, clock),
			}
		}
		if e.State == mergequeue.StateHeld {
			held++
			ev.Position = held
			// A yielded entry waits on the operator's remedy, not on the
			// line, so it carries no ETA (ADR-112 R5).
			if haveMedian && !e.Yielded() {
				eta := int64(held) * median
				if k := trainPos[e.ID.String()]; k > 0 {
					eta = int64(k-1) * median
				}
				ev.ETASeconds = &eta
			}
		}
		view.Entries = append(view.Entries, ev)
	}
	if len(entries) > 0 {
		view.HeadOfLine = s.mergeQueueHeadOfLineFor(ctx, entries[0], holRun, holRunErr)
	}
	view.Ejections, err = s.mergeQueueEjectionsFor(ctx, b)
	if err != nil {
		return mergeQueueBaseView{}, err
	}
	return view, nil
}

// medianLineTurnSeconds is the median of turns rounded to the second (the
// mean of the middle two for an even count); false with no samples.
func medianLineTurnSeconds(turns []time.Duration) (int64, bool) {
	if len(turns) == 0 {
		return 0, false
	}
	sorted := slices.Clone(turns)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	m := sorted[mid]
	if len(sorted)%2 == 0 {
		m = (sorted[mid-1] + sorted[mid]) / 2
	}
	return int64(m.Round(time.Second) / time.Second), true
}

// mergeQueueHeadOfLineRun reads the head-of-line entry's run, once per base
// view; errMergeQueueRunRepoUnwired without a run repository.
func (s *Server) mergeQueueHeadOfLineRun(ctx context.Context, e mergequeue.Entry) (*run.Run, error) {
	if s.cfg.RunRepo == nil {
		return nil, errMergeQueueRunRepoUnwired
	}
	return s.cfg.RunRepo.GetRun(ctx, e.RunID)
}

// mergeQueueResolveDepth resolves b's effective depth for runRow (nil: no
// run, declared 1). A Server not built by New (nil trainDepth) gets the
// nil-run resolution and never panics.
func (s *Server) mergeQueueResolveDepth(ctx context.Context, b mergequeue.Base, runRow *run.Run) mergequeue.EffectiveDepth {
	if s.trainDepth == nil {
		return mergequeue.ResolveDepth(mergequeue.DepthInputs{Declared: spec.DefaultMergeQueueDepth})
	}
	return s.resolveTrainDepth(ctx, b, runRow)
}

// mergeQueueHeadOfLineFor projects the base's first entry and reads its PR's
// live head from runRow (the head-of-line run read once, or its error),
// best-effort: every uncertainty leaves CurrentHeadSHA empty and names the
// reason in CurrentHeadUnavailable.
func (s *Server) mergeQueueHeadOfLineFor(ctx context.Context, e mergequeue.Entry, runRow *run.Run, runErr error) *mergeQueueHeadOfLine {
	out := &mergeQueueHeadOfLine{
		RunID:           e.RunID.String(),
		EntryID:         e.ID.String(),
		State:           string(e.State),
		Phase:           string(e.Phase),
		AnchoredHeadSHA: e.AnchoredHeadSHA,
	}
	y := mergeQueueYieldProjectionFor(e)
	out.YieldReason, out.YieldDetail, out.YieldedAt, out.NextStep, out.ApprovalWaitStartedAt =
		y.Reason, y.Detail, y.YieldedAt, y.NextStep, y.ApprovalWaitStartedAt
	head, reason := s.mergeQueueCurrentHead(ctx, e, runRow, runErr)
	out.CurrentHeadSHA, out.CurrentHeadUnavailable = head, reason
	return out
}

// mergeQueueCurrentHead reads the entry's PR head from the forge for runRow
// (the head-of-line run read once; runErr its read error), or returns the
// degrade reason.
func (s *Server) mergeQueueCurrentHead(ctx context.Context, e mergequeue.Entry, runRow *run.Run, runErr error) (string, string) {
	if runErr != nil || runRow == nil {
		return "", mergeQueueHeadRunReadFailed
	}
	if s.cfg.GitHub == nil || runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return "", mergeQueueHeadForgeUnwired
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	prNumber := parsePRNumberFromURL(runRow.PullRequestURL)
	if err != nil || prNumber <= 0 {
		return "", mergeQueueHeadPullRequestUnknown
	}
	pr, err := s.cfg.GitHub.GetPullRequest(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, prNumber)
	if err == nil && pr.HeadSHA == "" {
		err = errors.New("the forge returned an empty head sha")
	}
	if err != nil {
		s.cfg.Logger.Warn("merge-queue read: head-of-line PR read failed; omitting current_head_sha",
			"run_id", e.RunID.String(), "error", err.Error())
		return "", mergeQueueHeadForgeReadFailed
	}
	return pr.HeadSHA, ""
}

// mergeQueueEjectionLimit bounds a base's ejections[] on the queue read.
const mergeQueueEjectionLimit = 10

// The closed reentry vocabulary of a merge_queue_ejection projection: how the
// ejected run gets back into the queue (always at the TAIL, ADR-093 Q2).
const (
	// mergeQueueEjectionReentryOperator: the operator's next
	// fishhawk_merge_run re-enters it.
	mergeQueueEjectionReentryOperator = "operator_merge_run"
	// mergeQueueEjectionReentryAutomatic: ADR-090 D6 routed a delegated
	// fix-up, so the re-entry sweep re-enters it once that fix-up has pushed
	// and the run is merge-queue eligible again (fishhawk_merge_run still
	// re-enters it sooner).
	mergeQueueEjectionReentryAutomatic = "automatic_after_delegated_fixup"
)

// The next_step_basis vocabulary: where the projection's fixup_routed and
// forge reason came from.
const (
	// mergeQueueEjectionBasisRecorded: the entry's merge_queue_ejected row.
	mergeQueueEjectionBasisRecorded = "recorded"
	// mergeQueueEjectionBasisReasonDefault: the row is absent (a lost
	// best-effort append) or unreadable, so next_step is the eject reason's
	// default (verify_failed reads as not routed: fail closed to the
	// operator's fishhawk_merge_run) and fixup_routed is omitted.
	mergeQueueEjectionBasisReasonDefault = "reason_default"
)

// mergeQueueEjectionView is the ONE ejection projection (ADR-093 D4, slice
// 3), shared by the queue read's ejections[], GET /v0/runs/{id} and the gate
// view (merge_queue_ejection), so the surfaces cannot disagree. The MCP
// mirror (backend/internal/mcpserver/client.go mergeQueueEjection) decodes
// it; the json tags MUST byte-match.
type mergeQueueEjectionView struct {
	RunID   string `json:"run_id"`
	EntryID string `json:"entry_id"`
	Repo    string `json:"repo"`
	BaseRef string `json:"base_ref"`
	// Reason is the store's eject reason: verify_failed, advance_conflict,
	// forge_merge_refused, pass_not_startable, or another settle reason.
	Reason string `json:"reason"`
	// NextStep is DERIVED through the total mapping mergeQueueEjectNextStep
	// from Reason and the recorded fixup_routed, never copied from the row.
	NextStep string `json:"next_step"`
	// Remedy is prose built from the closed vocabulary only
	// (mergeQueueEjectRemedy), never from forge text.
	Remedy string `json:"remedy"`
	// NextStepBasis is recorded or reason_default (the row was absent or
	// unreadable).
	NextStepBasis   string     `json:"next_step_basis"`
	EjectedAt       *time.Time `json:"ejected_at,omitempty"`
	AnchoredHeadSHA string     `json:"anchored_head_sha"`
	MergeIntent     bool       `json:"merge_intent"`
	// FixupRouted is set for a verify_failed ejection whose row was read:
	// whether ADR-090 D6 routed a delegated fix-up. Omitted otherwise.
	FixupRouted *bool `json:"fixup_routed,omitempty"`
	// ForgeReason is a forge_merge_refused ejection's typed code
	// (not_mergeable, unprocessable, checks_not_settled, merge_method_refused);
	// a recorded value outside that closed set is dropped.
	ForgeReason string `json:"forge_reason,omitempty"`
	// ForgeDetail is the forge's refusal text, UNTRUSTED: sanitised AGAIN on
	// read (mergeQueueYieldDetail) on top of the writer's pass.
	ForgeDetail string `json:"forge_detail,omitempty"`
	// Reentry is operator_merge_run or automatic_after_delegated_fixup.
	Reentry string `json:"reentry"`
}

// mergeQueueEjectionRecord is the subset of a merge_queue_ejected payload the
// projection reads.
type mergeQueueEjectionRecord struct {
	EntryID     string `json:"entry_id"`
	FixupRouted *bool  `json:"fixup_routed"`
	ForgeReason string `json:"forge_reason"`
	ForgeDetail string `json:"forge_detail"`
}

// mergeQueueEjectionRecordFor reads e's NEWEST merge_queue_ejected row
// (matched by entry_id); false when the audit repository is unwired, the read
// fails or no row names the entry. A failure never fails the caller's read.
func (s *Server) mergeQueueEjectionRecordFor(ctx context.Context, e mergequeue.Entry) (mergeQueueEjectionRecord, bool) {
	if s.cfg.AuditRepo == nil {
		return mergeQueueEjectionRecord{}, false
	}
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, e.RunID, CategoryMergeQueueEjected)
	if err != nil {
		s.cfg.Logger.Warn("merge queue: read merge_queue_ejected failed; the ejection projection degrades to the reason default",
			"run_id", e.RunID.String(), "entry_id", e.ID.String(), "error", err.Error())
		return mergeQueueEjectionRecord{}, false
	}
	for i := len(rows) - 1; i >= 0; i-- {
		var rec mergeQueueEjectionRecord
		if json.Unmarshal(rows[i].Payload, &rec) == nil && rec.EntryID == e.ID.String() {
			return rec, true
		}
	}
	return mergeQueueEjectionRecord{}, false
}

// mergeQueueEjectionProjectionFor projects the EJECTED entry e. The row
// contributes only fixup_routed (verify_failed), a forge reason inside the
// closed set and the re-sanitised forge detail; next_step, remedy and reentry
// are derived from the closed vocabulary. An absent or unreadable row
// degrades to the reason default (next_step_basis reason_default).
func (s *Server) mergeQueueEjectionProjectionFor(ctx context.Context, e mergequeue.Entry) mergeQueueEjectionView {
	v := mergeQueueEjectionView{
		RunID:           e.RunID.String(),
		EntryID:         e.ID.String(),
		Repo:            e.Repo,
		BaseRef:         e.BaseRef,
		Reason:          e.EjectReason,
		NextStepBasis:   mergeQueueEjectionBasisReasonDefault,
		EjectedAt:       e.SettledAt,
		AnchoredHeadSHA: e.AnchoredHeadSHA,
		MergeIntent:     e.MergeIntentAt != nil,
	}
	routed := false
	if rec, ok := s.mergeQueueEjectionRecordFor(ctx, e); ok {
		v.NextStepBasis = mergeQueueEjectionBasisRecorded
		if e.EjectReason == mergeCandidateQueueReasonVerifyFailed {
			routed = rec.FixupRouted != nil && *rec.FixupRouted
			v.FixupRouted = &routed
		}
		switch rec.ForgeReason {
		case mergeQueueForgeReasonNotMergeable, mergeQueueForgeReasonUnprocessable, mergeQueueForgeReasonChecksNotSettled,
			mergeQueueForgeReasonMergeMethodRefused:
			v.ForgeReason = rec.ForgeReason
		}
		v.ForgeDetail = mergeQueueYieldDetail(rec.ForgeDetail)
	}
	v.NextStep = mergeQueueEjectNextStep(e.EjectReason, routed)
	v.Remedy = mergeQueueEjectRemedy(v.NextStep, v.ForgeReason)
	v.Reentry = mergeQueueEjectionReentryOperator
	if v.NextStep == mergeQueueEjectNextAwaitDelegatedFixup {
		v.Reentry = mergeQueueEjectionReentryAutomatic
	}
	return v
}

// mergeQueueEjectionReader is the store's OPTIONAL ejection-read capability
// (approval condition M1): false when the queue is unwired or the store does
// not implement mergequeue.EjectionReader (a test fake embedding only
// mergequeue.Store), so every ejection surface degrades to absent / empty
// instead of panicking.
func (s *Server) mergeQueueEjectionReader() (mergequeue.EjectionReader, bool) {
	if s.cfg.MergeQueue == nil {
		return nil, false
	}
	er, ok := s.cfg.MergeQueue.(mergequeue.EjectionReader)
	return er, ok
}

// mergeQueueEjectionsFor projects base b's unresolved ejections, newest
// first. Never nil; empty without the capability. A store read error is
// returned (the queue read fails closed on store errors).
func (s *Server) mergeQueueEjectionsFor(ctx context.Context, b mergequeue.Base) ([]mergeQueueEjectionView, error) {
	out := []mergeQueueEjectionView{}
	er, ok := s.mergeQueueEjectionReader()
	if !ok {
		return out, nil
	}
	rows, err := er.UnresolvedEjections(ctx, b, mergeQueueEjectionLimit)
	if err != nil {
		return nil, err
	}
	for _, e := range rows {
		out = append(out, s.mergeQueueEjectionProjectionFor(ctx, e))
	}
	return out, nil
}

// mergeQueueEjectionFor is the run read's and the gate view's
// merge_queue_ejection block: present only when the run's NEWEST queue row is
// ejected, which also means it has no active entry (an active entry is
// always the run's newest row) and has not re-entered since. (nil, nil)
// without the capability, with no row, or with a newer non-ejected row; a
// store read error is returned for the caller's degrade (run read: omit;
// gate view: omit plus a history_gaps entry).
func (s *Server) mergeQueueEjectionFor(ctx context.Context, runID uuid.UUID) (*mergeQueueEjectionView, error) {
	er, ok := s.mergeQueueEjectionReader()
	if !ok {
		return nil, nil
	}
	latest, found, err := er.LatestForRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !found || latest.State != mergequeue.StateEjected {
		return nil, nil
	}
	v := s.mergeQueueEjectionProjectionFor(ctx, latest)
	return &v, nil
}
