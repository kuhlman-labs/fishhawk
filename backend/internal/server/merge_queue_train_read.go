package server

// merge_queue_train_read.go is the merge-queue read's ADR-150 D8 surface
// (#5651): the wire types of effective_depth, train_revision, train[],
// unplaced_reservation and wait, and the PURE projections that build them
// (pass state, the held-red rule, the listing rule and the nearest-rank p90).
// mergeQueueBaseViewFor (merge_queue_read.go) does the reads.
// docs/merge-queue.md § "Merge queue read" is the contract. The MCP mirror
// (backend/internal/mcpserver/client.go) decodes these types; the json tags
// MUST byte-match or a field silently decodes to its zero value.

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
)

// mergeQueueWaitSamples bounds the enqueue-to-landing history the wait
// statistics read: the base's newest N merged entries
// (mergequeue.LandingWaitReader.RecentLandingWaits).
const mergeQueueWaitSamples = 20

// mergeQueueWaitNote is the constant statement of what wait measures.
const mergeQueueWaitNote = "wait = enqueue to landing (enqueued_at to settled_at, database clock) of the base's newest merged entries, at most 20, in the caller's account; distinct from eta_basis, which measures the admission-to-merge line turn"

// mergeQueueETABasisTrainNote is eta_basis.note at an effective train depth
// above 1 (ADR-150 D8, #5651 approval condition C5); at depth 1 the note is
// mergeQueueETABasisNote, byte-identical to before.
const mergeQueueETABasisTrainNote = "at effective train depth above 1, a held, non-yielded entry at listed train position k has eta_seconds = (k-1) x the median line-turn time (admission to merge) of the base's newest merged entries, counting the train positions ahead of it, so eta_seconds 0 means no train positions ahead, not an immediate landing; every other held entry keeps position x that median"

// The pass_state vocabulary of a train position, derived from its live
// candidate's state.
const (
	// mergeQueuePassNone: the position holds no live candidate.
	mergeQueuePassNone = "none"
	// mergeQueuePassPending: the candidate is building or verifying.
	mergeQueuePassPending = "pending"
	// mergeQueuePassPassed: the candidate's verify passed (or reused a pass).
	mergeQueuePassPassed = "passed"
	// mergeQueuePassFailed: the candidate's verify failed (or reused a
	// failure).
	mergeQueuePassFailed = "failed"
)

// mergeQueueEffectiveDepthView is a base's effective train depth (ADR-150
// D1) as the queue read resolves it for the head-of-line entry's run.
type mergeQueueEffectiveDepthView struct {
	// Declared is the declared depth after the below-1 floor; 1 when no
	// head-of-line run supplies a declaration (an empty base, or a run-read
	// failure).
	Declared int `json:"declared"`
	// Depth is the effective depth: 1 when any reason fired, else Declared.
	Depth int `json:"depth"`
	// Reasons is every D1 clamp that fired, in canonical order
	// (mergequeue.DepthReasons). Never nil.
	Reasons []string `json:"reasons"`
	// Stop is the base's D6 stop, read from the train row; authoritative for
	// a stop even when Reasons omits base_stopped (the depth-1 fast path
	// reads no train state). Omitted when the base is not stopped.
	Stop *mergeQueueTrainStopView `json:"stop,omitempty"`
}

// mergeQueueTrainStopView is a stopped train's D6 stop.
type mergeQueueTrainStopView struct {
	Reason string `json:"reason"`
	// Detail is the stop's detail, UNTRUSTED: passed through the
	// mergeQueueYieldDetail sanitiser. Omitted when empty.
	Detail    string     `json:"detail,omitempty"`
	StoppedAt *time.Time `json:"stopped_at,omitempty"`
}

// mergeQueueTrainPositionView is one listed train position.
type mergeQueueTrainPositionView struct {
	// Position is the 1-based slot index of the derived train.
	Position int    `json:"position"`
	EntryID  string `json:"entry_id"`
	RunID    string `json:"run_id"`
	// HeadSHA is H_k, the head the slot carries.
	HeadSHA string `json:"head_sha"`
	// Candidate is the slot's live candidate; omitted when none.
	Candidate *mergeQueueTrainCandidateView `json:"candidate,omitempty"`
	// PassState is none, pending, passed or failed (mergeQueuePassState).
	PassState string `json:"pass_state"`
	// RedHeld: the position failed while a position ahead of it has not
	// passed, so the red is held (ADR-150 D6). Always on the wire.
	RedHeld bool `json:"red_held"`
	// Reservation is the unresolved landing reservation when it names this
	// position's entry; omitted otherwise.
	Reservation *mergeQueueLandingReservationView `json:"reservation,omitempty"`
}

// mergeQueueTrainCandidateView is one live candidate's identity and state.
type mergeQueueTrainCandidateView struct {
	CandidateID string `json:"candidate_id"`
	// TrainRevision and Position are the candidate's CREATION revision and
	// position; Position can differ from the slot after a landed entry ahead
	// is filtered out.
	TrainRevision int64  `json:"train_revision"`
	Position      int    `json:"position"`
	State         string `json:"state"`
	// PredecessorSHA is C_{k-1} (the base tip B at position 1).
	PredecessorSHA string `json:"predecessor_sha"`
	// CandidateSHA is C_k; omitted until built.
	CandidateSHA  string `json:"candidate_sha,omitempty"`
	VerdictReused bool   `json:"verdict_reused"`
}

// mergeQueueLandingReservationView is the base's unresolved landing
// reservation.
type mergeQueueLandingReservationView struct {
	ReservationID string    `json:"reservation_id"`
	CandidateID   string    `json:"candidate_id"`
	EntryID       string    `json:"entry_id"`
	RunID         string    `json:"run_id"`
	HeadSHA       string    `json:"head_sha"`
	CandidateSHA  string    `json:"candidate_sha"`
	TrainRevision int64     `json:"train_revision"`
	ReservedAt    time.Time `json:"reserved_at"`
}

// mergeQueueWaitView is the base's enqueue-to-landing wait statistics.
type mergeQueueWaitView struct {
	// Samples is how many merged entries the statistics read (at most
	// mergeQueueWaitSamples); 0 when the store lacks the capability.
	Samples int `json:"samples"`
	// MedianSeconds and P90Seconds are rounded to the second; omitted with
	// no samples.
	MedianSeconds *int64 `json:"median_seconds,omitempty"`
	P90Seconds    *int64 `json:"p90_seconds,omitempty"`
	Note          string `json:"note"`
}

// mergeQueueEffectiveDepthViewFor projects eff. Reasons is never nil.
func mergeQueueEffectiveDepthViewFor(eff mergequeue.EffectiveDepth) mergeQueueEffectiveDepthView {
	v := mergeQueueEffectiveDepthView{Declared: eff.Declared, Depth: eff.Depth, Reasons: make([]string, 0, len(eff.Reasons))}
	for _, r := range eff.Reasons {
		v.Reasons = append(v.Reasons, string(r))
	}
	return v
}

// mergeQueueTrainStopFor projects a stopped train's stop, sanitising the
// detail.
func mergeQueueTrainStopFor(t mergequeue.Train) *mergeQueueTrainStopView {
	return &mergeQueueTrainStopView{Reason: t.StopReason, Detail: mergeQueueYieldDetail(t.StopDetail), StoppedAt: t.StoppedAt}
}

// mergeQueuePassState maps a position's live candidate to its pass state:
// none without one, pending while building or verifying, passed, failed.
func mergeQueuePassState(c *mergequeue.Candidate) string {
	if c == nil {
		return mergeQueuePassNone
	}
	switch c.State {
	case mergequeue.CandidateBuilding, mergequeue.CandidateVerifying:
		return mergeQueuePassPending
	case mergequeue.CandidatePassed:
		return mergeQueuePassPassed
	case mergequeue.CandidateFailed:
		return mergeQueuePassFailed
	}
	return mergeQueuePassNone
}

func mergeQueueReservationViewFor(r *mergequeue.Reservation) *mergeQueueLandingReservationView {
	return &mergeQueueLandingReservationView{
		ReservationID: r.ID.String(), CandidateID: r.CandidateID.String(), EntryID: r.EntryID.String(),
		RunID: r.RunID.String(), HeadSHA: r.HeadSHA, CandidateSHA: r.CandidateSHA,
		TrainRevision: r.TrainRevision, ReservedAt: r.ReservedAt,
	}
}

// mergeQueueTrainPositionsFor lists view's train positions at effective depth
// and returns the unresolved reservation separately when it names no listed
// position (unplaced_reservation), else nil.
//
// The listing rule: at depth above 1, the first min(depth, len(slots)) slots.
// At ANY depth the list extends through the last slot that holds a live
// candidate or that the unresolved reservation names, capped at
// mergequeue.MaxTrainDepth, so a clamp never hides live train state. At depth
// 1 with neither, the list is empty (never nil).
//
// The held-red rule (ADR-150 D6): a red at position k is acted on only when
// positions 1..k-1 have all passed, and is held until then.
func mergeQueueTrainPositionsFor(view mergequeue.TrainView, depth int) ([]mergeQueueTrainPositionView, *mergeQueueLandingReservationView) {
	n := 0
	if depth > 1 {
		n = min(depth, len(view.Slots))
	}
	for i, s := range view.Slots {
		if s.LiveCandidateID != uuid.Nil || (view.Reservation != nil && view.Reservation.EntryID == s.EntryID) {
			n = max(n, i+1)
		}
	}
	n = min(n, mergequeue.MaxTrainDepth)
	byID := make(map[uuid.UUID]*mergequeue.Candidate, len(view.Candidates))
	for i := range view.Candidates {
		byID[view.Candidates[i].ID] = &view.Candidates[i]
	}
	out := make([]mergeQueueTrainPositionView, 0, n)
	placed := false
	aheadPassed := true
	for i, s := range view.Slots[:n] {
		p := mergeQueueTrainPositionView{Position: i + 1, EntryID: s.EntryID.String(), RunID: s.RunID.String(), HeadSHA: s.HeadSHA}
		var c *mergequeue.Candidate
		if s.LiveCandidateID != uuid.Nil {
			c = byID[s.LiveCandidateID]
		}
		if c != nil {
			p.Candidate = &mergeQueueTrainCandidateView{
				CandidateID: c.ID.String(), TrainRevision: c.TrainRevision, Position: c.Position, State: string(c.State),
				PredecessorSHA: c.PredecessorSHA, CandidateSHA: c.CandidateSHA, VerdictReused: c.VerdictReused,
			}
		}
		p.PassState = mergeQueuePassState(c)
		p.RedHeld = p.PassState == mergeQueuePassFailed && !aheadPassed
		aheadPassed = aheadPassed && p.PassState == mergeQueuePassPassed
		if view.Reservation != nil && view.Reservation.EntryID == s.EntryID {
			p.Reservation = mergeQueueReservationViewFor(view.Reservation)
			placed = true
		}
		out = append(out, p)
	}
	if view.Reservation != nil && !placed {
		return out, mergeQueueReservationViewFor(view.Reservation)
	}
	return out, nil
}

// landingWaitStats is the median (medianLineTurnSeconds) and the NEAREST-RANK
// p90 of waits, each rounded to the second. The p90 is the ceil(0.9n)-th
// smallest sample, index (9n+9)/10 - 1 of the ascending sort, with no
// interpolation. ok is false with no samples. waits is not reordered.
func landingWaitStats(waits []time.Duration) (median, p90 int64, ok bool) {
	median, ok = medianLineTurnSeconds(waits)
	if !ok {
		return 0, 0, false
	}
	sorted := slices.Clone(waits)
	slices.Sort(sorted)
	idx := (9*len(sorted)+9)/10 - 1
	return median, int64(sorted[idx].Round(time.Second) / time.Second), true
}
