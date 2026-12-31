package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// terminalStageStates are the states in which a stage takes no plan any more.
var terminalStageStates = []string{
	string(run.StageStateSucceeded), string(run.StageStateFailed),
	string(run.StageStateCancelled), string(run.StageStateSuperseded),
}

// coercionTime is the time coercion fills into a plan. Taken from the attempt, a
// repeat of the upload gives the same bytes and finds the stored plan.
func coercionTime(stage *run.Stage) time.Time {
	if stage.DispatchedAt != nil {
		return stage.DispatchedAt.UTC()
	}
	return time.Now().UTC()
}

// storedPlanHash is the content hash an upload is stored under.
func storedPlanHash(stage *run.Stage, body []byte) string {
	var schemaErr *plan.SchemaError
	if errors.As(plan.Validate(body), &schemaErr) {
		if coerced, coercions, err := plan.TryCoerce(body, coercionTime(stage)); err == nil && len(coercions) > 0 {
			body = coerced
		}
	}
	return sha256Hex(body)
}

// answerTerminalPlanUpload answers an upload to a finished plan stage: a
// byte-identical repeat within the attempt is acknowledged, anything else is refused.
func (s *Server) answerTerminalPlanUpload(w http.ResponseWriter, r *http.Request, stage *run.Stage, contentHash, state string) {
	stageID := stage.ID
	existing, err := s.planOfAttempt(r.Context(), stageID, stage.Attempt(), contentHash)
	if errors.Is(err, artifact.ErrNotFound) {
		// A report carries no attempt number and is repeated by its content alone.
		existing, err = s.cfg.ArtifactRepo.GetByHash(r.Context(), stageID, contentHash)
		if err == nil && existing.Kind == artifact.KindPlan {
			err = artifact.ErrNotFound
		}
	}
	switch {
	case err == nil:
		s.writeJSON(w, r, http.StatusOK, planResponse{
			ID: existing.ID, StageID: existing.StageID, ContentHash: existing.ContentHash,
			SchemaVersion: deref(existing.SchemaVersion), Idempotent: true,
		})
	case errors.Is(err, artifact.ErrNotFound):
		s.writeError(w, r, http.StatusConflict, "stage_terminal", "plan stage is no longer accepting uploads",
			map[string]any{"stage_id": stageID.String(), "state": state})
	default:
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"check existing plan failed", map[string]any{"error": err.Error()})
	}
}

// stagePlans returns the stage's standard_v1 plans, newest first, by the pick
// rule every plan reader uses.
func (s *Server) stagePlans(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, stageID)
	if err != nil {
		return nil, err
	}
	var plans []*artifact.Artifact
	for _, a := range arts {
		if a.Kind == artifact.KindPlan && a.SchemaVersion != nil && *a.SchemaVersion == "standard_v1" {
			plans = append(plans, a)
		}
	}
	slices.SortStableFunc(plans, func(a, b *artifact.Artifact) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return plans, nil
}

// planBindingRefusal is why a decision was not bound to a plan.
type planBindingRefusal struct {
	status  int
	code    string
	message string
	details map[string]any
}

const (
	planChangedCode    = "plan_changed"
	planIDRequiredCode = "plan_artifact_id_required"
)

func planChangedRefusal(stageID, sent, newest uuid.UUID) *planBindingRefusal {
	d := map[string]any{"stage_id": stageID.String(), "plan_artifact_id": sent.String()}
	if newest != uuid.Nil {
		d["newest_plan_artifact_id"] = newest.String()
	}
	return &planBindingRefusal{http.StatusConflict, planChangedCode,
		"the plan changed since it was read; read the newest plan and decide on that one", d}
}

// overtakenDecisionMessage answers an approve that was recorded but did not
// advance the stage (overtakenDecision).
const overtakenDecisionMessage = "another plan or planning attempt arrived while this approve was recorded; the approve is on record but did not advance the run, and you cannot vote on this stage again. Another approver can decide on the newest plan; if there is none, cancel this run and start a new one"

// planAttemptMarkers are the audit categories that start a new planning attempt
// on the same stage.
var planAttemptMarkers = []string{
	CategoryPlanRevised, CategoryStageRetried, CategoryStageOverrideRetried,
	categoryPlanSchemaRetry, categoryPlanScopeRetry, categoryPlanGeneratedSurfaceRetry,
	RunRevivedCategory,
}

// bindPlanDecision names the plan a decision applies to. sent is the id the
// caller read, nil when it sent none. The returned id goes into
// approval.ObservedStage, which compares it again under the stage lock.
//
// An approve without an id is accepted only when the current attempt stored
// exactly one plan: then there is nothing to mistake it for. A reject without an
// id names no plan, because it lets nothing through. A stage that holds no plan
// (a report, a human plan stage) is bound to the nil id, which means "no plan"
// to Submit.
func (s *Server) bindPlanDecision(ctx context.Context, stage *run.Stage, decision approval.Decision, sent *uuid.UUID) (*uuid.UUID, *planBindingRefusal) {
	if stage.Type != run.StageTypePlan {
		if sent != nil {
			return nil, &planBindingRefusal{http.StatusBadRequest, "validation_failed",
				"plan_artifact_id applies to a plan stage only",
				map[string]any{"field": "plan_artifact_id", "stage_type": string(stage.Type)}}
		}
		return nil, nil
	}
	if sent == nil && decision != approval.DecisionApprove {
		return nil, nil
	}
	// An approve of a stage that already succeeded only repeats the steps that
	// follow an approval. One of a running stage recovers a plan whose move to the
	// gate failed.
	notWaiting := &planBindingRefusal{http.StatusConflict, "invalid_state_transition",
		"the plan stage is not waiting for a decision",
		map[string]any{"stage_id": stage.ID.String(), "state": string(stage.State)}}
	if decision == approval.DecisionApprove && !planApprovable(stage.State) {
		return nil, notWaiting
	}
	if s.cfg.ArtifactRepo == nil {
		if sent == nil {
			return nil, nil // the exclusivity gate refuses this approve
		}
		return nil, &planBindingRefusal{http.StatusServiceUnavailable, "plan_binding_unverifiable",
			"the plan could not be checked: no artifact store is configured", nil}
	}
	unreadable := func(err error) *planBindingRefusal {
		return &planBindingRefusal{http.StatusInternalServerError, "plan_binding_unverifiable",
			"the plan could not be checked; try again", map[string]any{"error": err.Error()}}
	}
	plans, err := s.stagePlans(ctx, stage.ID)
	if err != nil {
		if sent == nil {
			// The exclusivity gate refuses this approve with its own code. If its
			// read succeeds after this one failed, Submit refuses the nil id.
			return new(uuid.UUID), nil
		}
		return nil, unreadable(err)
	}
	// A running stage whose newest plan is from before its dispatch is still at
	// work on the next one.
	if at := stage.DispatchedAt; decision == approval.DecisionApprove && stage.State == run.StageStateRunning &&
		at != nil && len(plans) > 0 && plans[0].CreatedAt.Before(*at) {
		return nil, notWaiting
	}
	switch {
	case sent != nil && len(plans) == 0:
		return nil, planChangedRefusal(stage.ID, *sent, uuid.Nil)
	case sent != nil && plans[0].ID != *sent:
		return nil, planChangedRefusal(stage.ID, *sent, plans[0].ID)
	case sent != nil:
		return sent, nil
	case len(plans) == 0:
		// Submit refuses the nil id if a plan is stored before the lock.
		return new(uuid.UUID), nil
	}
	sole, err := s.solePlanOfAttempt(ctx, stage, plans)
	if err != nil {
		return nil, unreadable(err)
	}
	if !sole {
		return nil, &planBindingRefusal{http.StatusConflict, planIDRequiredCode,
			"the current planning attempt stored more than one plan; read the plan again and approve it with its plan_artifact_id",
			map[string]any{"stage_id": stage.ID.String(), "field": "plan_artifact_id"}}
	}
	return &plans[0].ID, nil
}

// planApprovable reports whether a plan stage in this state takes an approve.
func planApprovable(st run.StageState) bool {
	return st == run.StageStateAwaitingApproval || st == run.StageStateSucceeded || st == run.StageStateRunning
}

// observedPlanStage is what a decision on a plan stage is bound to: the state and
// the attempt the caller read. It is nil for another stage type and for a reject
// that names no plan at a stage whose gate is not open, which it may stop at any
// time.
func observedPlanStage(stage *run.Stage, planArtifactID *uuid.UUID) *approval.ObservedStage {
	if stage.Type != run.StageTypePlan || (planArtifactID == nil &&
		stage.State != run.StageStateAwaitingApproval && stage.State != run.StageStateSucceeded) {
		return nil
	}
	return &approval.ObservedStage{State: string(stage.State), DispatchedAt: stage.DispatchedAt, PlanArtifactID: planArtifactID}
}

// solePlanOfAttempt reports whether plans[0], the newest, is the only plan of the
// stage's current attempt.
//
// When the newest plan was stored after the last dispatch, the one before it
// decides: the database stamps all three times. Otherwise the audit rows decide by
// their sequences. A plan without a plan_generated row
// belongs to an unknown attempt, so the answer is then no.
func (s *Server) solePlanOfAttempt(ctx context.Context, stage *run.Stage, plans []*artifact.Artifact) (bool, error) {
	if len(plans) == 1 {
		return true, nil
	}
	newest := plans[0].ID
	if at := stage.DispatchedAt; at != nil && !plans[0].CreatedAt.Before(*at) {
		return plans[1].CreatedAt.Before(*at), nil
	}
	if s.cfg.AuditRepo == nil {
		return false, errors.New("no audit store is configured")
	}
	generated, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, "plan_generated")
	if err != nil {
		return false, err
	}
	at := map[string]int64{}
	for _, e := range generated {
		if id := payloadArtifactID(e); id != "" && ofStage(e, stage.ID) {
			at[id] = e.Sequence
		}
	}
	own, found := at[newest.String()]
	if !found || len(at) < len(plans) {
		return false, nil
	}
	// The attempt that stored the plan began at the last marker before it. A
	// later marker belongs to a reopen that kept this plan.
	var since int64
	for _, cat := range planAttemptMarkers {
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, cat)
		if err != nil {
			return false, err
		}
		for _, e := range rows {
			if ofStage(e, stage.ID) && e.Sequence < own {
				since = max(since, e.Sequence)
			}
		}
	}
	for id, seq := range at {
		if seq > since && id != newest.String() {
			return false, nil
		}
	}
	return true, nil
}

// ofStage reports whether e belongs to the stage. A row that names no stage
// counts: it is of the same run, which has one plan stage.
func ofStage(e *audit.Entry, stageID uuid.UUID) bool {
	return e.StageID == nil || *e.StageID == stageID
}

func payloadArtifactID(e *audit.Entry) string {
	var p struct {
		ArtifactID string `json:"artifact_id"`
	}
	if json.Unmarshal(e.Payload, &p) != nil {
		return ""
	}
	return p.ArtifactID
}

type reviewedPlanCtxKey struct{}

// withReviewedPlan marks ctx with the plan artifact a review round is about.
// Every row of the round names it, so a review that ends after the plan was
// replaced is not taken for a review of the replacement.
func withReviewedPlan(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, reviewedPlanCtxKey{}, id)
}

// stampReviewedPlan adds the plan ctx carries to a plan-review payload. The rows
// of other stages are unchanged.
func stampReviewedPlan(ctx context.Context, category string, payload json.RawMessage) json.RawMessage {
	id, _ := ctx.Value(reviewedPlanCtxKey{}).(string)
	if !strings.HasPrefix(category, "plan_review") {
		return payload
	}
	return planreview.WithPlanArtifactID(payload, id)
}

// planReviewState is the review round of the newest plan, as the approval gate
// reads it.
type planReviewState struct {
	pending    bool
	configured int
	landed     int
	// ownRound: the run's latest review round is one of this plan.
	ownRound bool
	// elapsed is set when only the backstop ended the wait that began at anchor.
	anchor  time.Time
	elapsed time.Duration
	// unknown: a read failed, so the other fields say nothing.
	unknown bool
}

// delegable reports whether a delegated approval may rely on the round. It is
// stricter than the operator's gate: a round that ended short at the backstop is
// the operator's to judge, and so is a plan whose own round never started,
// because the delegation rules read the run's latest round.
func (st planReviewState) delegable() bool {
	return !st.unknown && !st.pending && st.landed >= st.configured && (st.configured == 0 || st.ownRound)
}

// planReviewSettled reads whether the newest plan's own review round is over.
// A row counts for the plan it names. A row that names none was written by an
// older server and counts when it follows the plan's plan_generated row.
// Reviewed, failed and skipped rows all count as landed. Every wait ends at the
// backstop.
//
// A plan with a wired reviewer but no plan_review_started row is waited for too:
// it was stored a moment ago, or the row was lost and nobody knows how many
// reviewers are at work. Only a failure recorded before the round (NoRound) says
// that no row will come. Without a wired reviewer none ever comes either.
//
// Read failures leave the operator's gate open, as before (ADR-036): the locked
// binding and the exclusivity gate fail closed. Auto-drive refuses on unknown.
func (s *Server) planReviewSettled(ctx context.Context, stage *run.Stage) planReviewState {
	open := func(what string, err error) planReviewState {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "plan-review gate: "+what+" failed",
			slog.String("stage_id", stage.ID.String()), slog.String("error", err.Error()))
		return planReviewState{unknown: true}
	}
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return planReviewState{unknown: true}
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		return open("get run", err)
	}
	cfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypePlan)
	if cfg == nil || cfg.AgentCount() == 0 {
		return planReviewState{}
	}

	// after is the newest plan's own plan_generated row. recorded is false for
	// a plan without one: the only plan of a stage then keeps the whole-run
	// count, a second one waits.
	var newestID string
	var after int64
	var stored time.Time
	recorded, single := false, true
	if s.cfg.ArtifactRepo != nil {
		plans, err := s.stagePlans(ctx, stage.ID)
		if err != nil {
			return open("list plans", err)
		}
		if len(plans) > 0 {
			newestID, stored, single = plans[0].ID.String(), plans[0].CreatedAt, len(plans) == 1
			rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, "plan_generated")
			if err != nil {
				return open("list plan_generated", err)
			}
			for _, e := range rows {
				if ofStage(e, stage.ID) && payloadArtifactID(e) == newestID {
					after, recorded = e.Sequence, true
				}
			}
		}
	}
	about := func(e *audit.Entry) bool {
		if !ofStage(e, stage.ID) {
			return false
		}
		if id := planreview.PlanArtifactID(e.Payload); id != "" {
			return id == newestID
		}
		if recorded {
			return e.Sequence > after
		}
		return single
	}

	starts, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, "plan_review_started")
	if err != nil {
		return open("list plan_review_started", err)
	}
	var started, latest *audit.Entry
	for _, e := range starts {
		if latest == nil || e.Sequence > latest.Sequence {
			latest = e
		}
		if about(e) && (started == nil || e.Sequence > started.Sequence) {
			started = e
		}
	}
	st := planReviewState{configured: cfg.AgentCount(), ownRound: started != nil && started == latest}
	if started != nil {
		// The round's own count includes the reviewer personas.
		var p planreview.ReviewStartedPayload
		if json.Unmarshal(started.Payload, &p) == nil && p.ConfiguredAgents > 0 {
			st.configured = p.ConfiguredAgents
		}
	}
	noRound := false
	for _, cat := range []string{"plan_reviewed", "plan_review_failed", "plan_review_skipped"} {
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, cat)
		if err != nil {
			return open("list "+cat, err)
		}
		for _, e := range rows {
			// A round that was started again counts from its latest start.
			if about(e) && (started == nil || e.Sequence > started.Sequence) {
				st.landed++
				var p planreview.ReviewFailedPayload
				if cat == "plan_review_failed" && json.Unmarshal(e.Payload, &p) == nil && p.NoRound {
					noRound = true
				}
			}
		}
	}
	anchor := stored
	if started != nil {
		if st.landed >= st.configured {
			return st
		}
		anchor = started.Timestamp
	} else if noRound || newestID == "" || s.defaultPlanReviewer() == nil {
		return st
	}
	if elapsed := time.Now().UTC().Sub(anchor); elapsed > s.planReviewBackstop(st.configured) {
		st.anchor, st.elapsed = anchor, elapsed
		return st
	}
	st.pending = true
	return st
}
