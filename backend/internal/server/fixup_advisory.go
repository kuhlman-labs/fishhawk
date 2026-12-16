package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

// fixupAdvisory is a point-in-time observation for one already authorized run.
// It neither admits an action nor fences a subsequent dispatch or head change.
type fixupAdvisory struct {
	runID           uuid.UUID
	Routes          []fixupRoute
	incomplete      bool // a gap without a stage to attach it to
	unboundSequence int64
}

type fixupRef struct {
	StageID         uuid.UUID       `json:"stage_id,omitzero"`
	TriggerSequence int64           `json:"trigger_sequence,omitempty"`
	Phase           string          `json:"phase"`
	ActorKind       audit.ActorKind `json:"actor_kind,omitempty"`
	ActorSubject    string          `json:"actor_subject,omitempty"`
	Delegated       string          `json:"delegated,omitempty"`
}

type fixupRoute struct {
	fixupRef
	StageType  run.StageType  `json:"stage_type,omitempty"`
	StageState run.StageState `json:"stage_state,omitempty"`
	// An explicit [] is an ID-less pass. Only nil means unknown membership.
	ConcernIDs []uuid.UUID `json:"concern_ids,omitzero"`
	// Other possible selections are for waiver caution only. Never attach
	// their IDs to the displayed trigger or use them for a confirmed match.
	unsequenced [][]uuid.UUID
}

func (r fixupRoute) live() bool {
	switch r.Phase {
	case "queued", "dispatched", "running", "paused":
		return true
	}
	return false
}

// resolveFixupAdvisory accepts the gate's already-read categories (including
// successful empty reads) and gaps. Other run reads can pass nil for both.
func (s *Server) resolveFixupAdvisory(ctx context.Context, rn *run.Run, rows map[string][]*audit.Entry, gaps []string) fixupAdvisory {
	return s.readFixupAdvisory(ctx, rn.ID, rn, rows, gaps)
}

// sampleFixupAdvisory is for writes without a loaded run. Sample once before
// mutation, outside any guarded append, then filter the snapshot for the batch.
func (s *Server) sampleFixupAdvisory(ctx context.Context, runID uuid.UUID) fixupAdvisory {
	return s.readFixupAdvisory(ctx, runID, nil, nil, nil)
}

func (s *Server) readFixupAdvisory(ctx context.Context, runID uuid.UUID, rn *run.Run, rows map[string][]*audit.Entry, gaps []string) fixupAdvisory {
	a := fixupAdvisory{runID: runID}
	if rn != nil && rn.State.IsTerminal() {
		return a
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	history := fixupHistory{repo: s.cfg.AuditRepo, runID: runID, rows: rows, gaps: gaps}
	read := func(cat string) []*audit.Entry { return history.read(ctx, cat) }
	triggers := read(CategoryStageFixupTriggered)
	if len(triggers) == 0 {
		a.incomplete = history.incomplete
		return a
	}
	if rn == nil && s.cfg.RunRepo != nil {
		var err error
		rn, err = s.cfg.RunRepo.GetRun(ctx, runID)
		if err != nil || rn == nil || rn.ID != runID {
			history.incomplete = true
		} else if rn.State.IsTerminal() {
			return a
		}
	}

	if rn != nil && rn.State != run.StateRunning && rn.State != run.StatePending {
		history.incomplete = true
	}

	// Bind by the envelope before decoding. Bad payloads cannot resurrect
	// an older pass. Unsequenced rows cannot establish ordering on their stage.
	newest := make(map[uuid.UUID]*audit.Entry)
	unordered := make(map[uuid.UUID][][]uuid.UUID)
	for _, e := range triggers {
		if e.StageID == nil || *e.StageID == uuid.Nil {
			a.incomplete = true
			a.unboundSequence = max(a.unboundSequence, e.Sequence)
			continue
		}
		id := *e.StageID
		if e.Sequence <= 0 {
			candidate := fixupRoute{fixupRef: fixupRef{StageID: id}}
			candidate.decodeTrigger(e)
			unordered[id] = append(unordered[id], candidate.ConcernIDs)
		}
		if prev := newest[id]; prev == nil || e.Sequence > prev.Sequence {
			newest[id] = e
		}
	}

	// As in fixupTriggerActive and gate history, settlement is an envelope
	// fact. A push followed by recovery remains a push. Recovery alone can
	// mean reopen was refused. Neither needs a readable detail payload.
	var outcomes []gateViewOutcome
	for _, cat := range []string{CategoryFixupPushed, CategoryFixupNoChanges, CategoryStageFixupRecovered} {
		for _, e := range read(cat) {
			outcomes = append(outcomes, gateViewOutcome{sequence: e.Sequence, stageID: e.StageID, outcome: cat})
		}
	}
	markers := read(CategoryStageFixupSuperseded)
	verify := read(CategoryStageMergeCandidateVerifyTriggered)
	converted := confirmedFixupSupersessions(markers, verify)
	for id, e := range newest {
		_, settled := earliestOutcomeAfter(outcomes, e.StageID, e.Sequence)
		_, superseded := converted[fixupSupersessionKey{StageID: id, TriggerSequence: e.Sequence}]
		if unordered[id] == nil && (settled || superseded) {
			delete(newest, id)
		}
	}
	if len(newest) == 0 {
		return a
	}

	// liveMergeCandidateTrigger and liveConflictResolutionTrigger consume
	// at >=, including both conflict outcomes. Here a live competitor and
	// an undecodable unconsumed competitor both make attribution uncertain.
	conflict := read(CategoryStageConflictResolutionTriggered)
	failed := read(CategoryStageConflictResolutionFailed)
	pushed := read(CategoryConflictResolutionPushed)
	// A missing verify result matters only on stages with a verify trigger.
	incomplete := history.incomplete
	var verified []*audit.Entry
	if len(verify) != 0 {
		verified = read(CategoryMergeCandidateVerified)
	}
	for id, e := range newest {
		uncertain := incomplete || unordered[id] != nil || fixupCompetitor(id, verify, verified) ||
			fixupCompetitor(id, conflict, failed, pushed)
		if route, keep := s.projectFixupRoute(ctx, runID, id, e, uncertain); keep {
			route.unsequenced = unordered[id]
			a.Routes = append(a.Routes, route)
		}
	}
	slices.SortFunc(a.Routes, func(x, y fixupRoute) int {
		return cmp.Or(cmp.Compare(x.TriggerSequence, y.TriggerSequence), slices.Compare(x.StageID[:], y.StageID[:]))
	})
	return a
}

// fixupHistory reads each full category once for all candidates. Preloaded
// empty reads and gaps are final for this request. Never forward store errors.
type fixupHistory struct {
	repo       audit.Repository
	runID      uuid.UUID
	rows       map[string][]*audit.Entry
	gaps       []string
	incomplete bool
}

func (h *fixupHistory) read(ctx context.Context, cat string) []*audit.Entry {
	if slices.Contains(h.gaps, cat) {
		h.incomplete = true
		return nil
	}
	entries, ok := h.rows[cat]
	if !ok {
		if h.repo == nil {
			h.incomplete = true
			return nil
		}
		var err error
		entries, err = h.repo.ListForRunByCategory(ctx, h.runID, cat)
		if err != nil {
			h.incomplete = true
			return nil
		}
	}
	var bound []*audit.Entry
	for _, e := range entries {
		if e == nil || e.RunID == nil {
			h.incomplete = true
			continue
		}
		if *e.RunID == h.runID && e.Category == cat {
			bound = append(bound, e)
		}
	}
	return bound
}

func (s *Server) projectFixupRoute(ctx context.Context, runID, id uuid.UUID, e *audit.Entry, uncertain bool) (fixupRoute, bool) {
	r := fixupRoute{fixupRef: fixupRef{StageID: id, TriggerSequence: max(e.Sequence, 0), Phase: "unknown"}}
	valid := r.decodeTrigger(e)
	if s.cfg.RunRepo == nil {
		return r, true
	}
	st, err := s.cfg.RunRepo.GetStage(ctx, id)
	if err != nil || st == nil || st.RunID != runID || st.ID != id || st.Type != run.StageTypeImplement {
		return r, true
	}
	if st.State == run.StageStateCancelled || st.State == run.StageStateSuperseded {
		return r, false
	}
	r.StageType = st.Type
	phase := fixupPhase(st.State)
	if phase != "unknown" || st.State == run.StageStateSucceeded || st.State == run.StageStateAwaitingApproval {
		r.StageState = st.State
	}
	if valid && !uncertain {
		r.Phase = phase
	}
	return r, true
}

func fixupCompetitor(id uuid.UUID, triggers []*audit.Entry, outcomes ...[]*audit.Entry) bool {
	var consumed int64
	for _, entries := range outcomes {
		for _, e := range entries {
			if e.StageID != nil && *e.StageID == id {
				consumed = max(consumed, e.Sequence)
			}
		}
	}
	for _, e := range triggers {
		if e.StageID != nil && *e.StageID == id && (e.Sequence <= 0 || e.Sequence > consumed) {
			return true
		}
	}
	return false
}

func fixupPhase(state run.StageState) string {
	switch state {
	case run.StageStatePending, run.StageStateAwaitingHostDispatch:
		return "queued"
	case run.StageStateDispatched, run.StageStateRunning:
		return string(state)
	case run.StageStateAwaitingScopeDecision:
		return "paused"
	case run.StageStateFailed:
		return "stopped"
	default:
		// The trigger precedes reopen. Never infer delivery from success,
		// failure prose, an inspection ref or an approval gate.
		return "unknown"
	}
}

// Only bounded, single-line identity labels belong in prose or compact refs.
// Reject the entire value so truncation cannot expose part of a credential.
var fixupLabel = regexp.MustCompile(`^[a-zA-Z0-9_.@:/+-]{1,80}$`)
var fixupToken = regexp.MustCompile(`(?i)fh[kmo]_`)

func safeFixupLabel(value string) string {
	if !fixupLabel.MatchString(value) || fixupToken.MatchString(value) {
		return ""
	}
	if _, hits := redaction.RedactDefault([]byte(value)); len(hits) != 0 {
		return ""
	}
	return value
}

func (r *fixupRoute) decodeTrigger(e *audit.Entry) bool {
	if e.ActorKind != nil {
		switch *e.ActorKind {
		case audit.ActorAgent, audit.ActorUser, audit.ActorSystem:
			r.ActorKind = *e.ActorKind
		}
	}
	if e.ActorSubject != nil {
		r.ActorSubject = safeFixupLabel(*e.ActorSubject)
	}
	var p struct {
		StageID    json.RawMessage `json:"stage_id"`
		ConcernIDs json.RawMessage `json:"concern_ids"`
		Delegated  string          `json:"delegated"`
	}
	if json.Unmarshal(e.Payload, &p) != nil {
		return false
	}
	var id uuid.UUID
	if p.StageID != nil && (json.Unmarshal(p.StageID, &id) != nil || id != r.StageID) {
		return false
	}
	r.Delegated = safeFixupLabel(p.Delegated)
	// The producer already included the minted operator concern. Never
	// append it again or reconstruct IDs from prose or today's open set.
	var ids []uuid.UUID
	if json.Unmarshal(p.ConcernIDs, &ids) != nil || ids == nil {
		return false
	}
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if id == uuid.Nil || seen[id] {
			return false
		}
		seen[id] = true
	}
	r.ConcernIDs = ids
	return r.ActorKind != "" && r.ActorSubject != "" && r.Delegated == p.Delegated
}

// forConcerns narrows write warnings to validated source rows. A missing ID
// list warrants caution on its own stage only. Never expose unrelated IDs.
func (a fixupAdvisory) forConcerns(rows ...*concern.Concern) fixupAdvisory {
	subset := fixupAdvisory{runID: a.runID}
	byStage := make(map[uuid.UUID]map[uuid.UUID]bool)
	for _, row := range rows {
		if row.RunID != a.runID || row.StageKind != concern.StageKindImplement {
			continue
		}
		subset.incomplete, subset.unboundSequence = a.incomplete, a.unboundSequence
		if byStage[row.StageID] == nil {
			byStage[row.StageID] = make(map[uuid.UUID]bool)
		}
		byStage[row.StageID][row.ID] = true
	}
	for _, r := range a.Routes {
		ids := byStage[r.StageID]
		overlaps := func(selection []uuid.UUID) bool {
			return selection == nil || slices.ContainsFunc(selection, func(id uuid.UUID) bool { return ids[id] })
		}
		if ids != nil && (overlaps(r.ConcernIDs) || slices.ContainsFunc(r.unsequenced, overlaps)) {
			subset.Routes = append(subset.Routes, r)
		}
	}
	return subset
}

// match is for confirmed pending links only. Callers separately decide which
// dispositions can carry the overlay. No write or history change is implied.
func (a fixupAdvisory) match(row *concern.Concern) *fixupRef {
	if row.RunID != a.runID || row.StageKind != concern.StageKindImplement {
		return nil
	}
	for _, r := range a.Routes {
		if r.live() && r.StageID == row.StageID && slices.Contains(r.ConcernIDs, row.ID) {
			return &r.fixupRef
		}
	}
	return nil
}

func (a fixupAdvisory) refs() []fixupRef {
	var refs []fixupRef
	for _, r := range a.Routes {
		refs = append(refs, r.fixupRef)
	}
	return refs
}

// warning reports the first confirmed hit in preference to a partial route.
// The complete list stays in trigger order on reads.
func (a fixupAdvisory) warning() string {
	if len(a.Routes) == 0 && !a.incomplete {
		return ""
	}
	var b strings.Builder
	b.WriteString("WARNING — ")
	incomplete, stopped, queued := a.incomplete, false, false
	var first *fixupRoute
	for i := range a.Routes {
		r := &a.Routes[i]
		incomplete = incomplete || r.Phase == "unknown"
		stopped = stopped || r.Phase == "stopped"
		queued = queued || r.Phase == "queued"
		if first == nil || (!first.live() && r.live()) {
			first = r
		}
	}
	if first != nil {
		fmt.Fprintf(&b, "%s implement fix-up %s", first.Phase, first.StageID)
		if first.TriggerSequence > 0 {
			fmt.Fprintf(&b, ", trigger %d", first.TriggerSequence)
		}
		if first.ActorSubject != "" {
			b.WriteString(" by " + first.ActorSubject)
		}
		if first.Delegated != "" {
			b.WriteString(" (" + first.Delegated + ")")
		}
		if first.ConcernIDs != nil {
			n := len(first.ConcernIDs)
			fmt.Fprintf(&b, ", %d routed %s", n, pluralize(n, "concern", "concerns"))
		}
		if n := len(a.Routes) - 1; n > 0 {
			fmt.Fprintf(&b, " and %d other %s", n, pluralize(n, "route", "routes"))
		}
		b.WriteString(". ")
	}
	if a.unboundSequence > 0 {
		fmt.Fprintf(&b, "Unbound fix-up trigger %d. ", a.unboundSequence)
	}
	if incomplete {
		b.WriteString("Fix-up evidence incomplete. ")
	}
	if stopped {
		b.WriteString("Stopped pass outcome unresolved. ")
	}
	if stopped || incomplete {
		b.WriteString("Check status and recovery. ")
	}
	if queued {
		b.WriteString("Dispatch may be needed. ")
	}
	b.WriteString("Pre-action observation. Fix-ups can move the head. Wait for settlement, refresh and verify the PR head, then reread gate-view for full routes before waiving, rebasing or approving.")
	return b.String()
}
