package server

// Head-of-line wire projections (#5683, slice 0). Three read-time
// projections, never written back to any store:
//
//   - the GET /v0/runs include=merge_candidate_pass block (the host
//     dispatcher's pass signal);
//   - the derived queue phase of a LIVE verifying entry, computed by the
//     watch overlay's own pure watchQueuePhase so the merge-queue read, the
//     run read and the gate view share the watch vocabulary by construction;
//   - merge_refusal, the run's last recorded merge-queue overlap refusal at
//     the entry's anchored head, on a live passed entry.
//
// The projections are applied OUTSIDE mergeQueueBaseViewFor and
// mergeQueueHeadOfLineFor, so the watch composer keeps receiving the
// recorded phase (its stored_phase) and none of these fields.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// headOfLineWireIncludePass is the one recognised GET /v0/runs include value.
const headOfLineWireIncludePass = "merge_candidate_pass"

// headOfLineWireVerifyNextStep is a verify_not_dispatched pass's remedy. It
// is its own one-value field, never the closed MergeQueueNextStep enum.
const headOfLineWireVerifyNextStep = "fishhawk_dispatch_stage"

// headOfLineWireRefusalCap bounds merge_refusal.blocking and each blocker's
// paths; the totals carry the uncapped counts.
const headOfLineWireRefusalCap = 8

// Byte bounds for each copied merge_refusal string (#5683 approval condition
// 2): a path at most 256 bytes; issue_ref and every other copied blocker or
// code string at most 64.
const (
	headOfLineWireRefusalPathMaxBytes  = 256
	headOfLineWireRefusalShortMaxBytes = 64
)

// runMergeCandidatePassPayload is GET /v0/runs?include=merge_candidate_pass's
// per-row block: the run's live merge-candidate verify pass awaiting a runner.
// The MCP mirror (client.go runMergeCandidatePass) decodes it; the json tags
// MUST byte-match.
type runMergeCandidatePassPayload struct {
	StageID         string `json:"stage_id"`
	TriggerSequence int64  `json:"trigger_sequence"`
	// LiveHead is true exactly when the run's active queue entry is live.
	LiveHead bool `json:"live_head"`
}

// headOfLineWireFields are the projections' added wire fields, embedded in
// mergeQueueEntryView, mergeQueueHeadOfLine and runMergeCandidateQueuePayload
// (all omitempty). The MCP mirrors (client.go) MUST byte-match the tags.
type headOfLineWireFields struct {
	// VerifyStageID is the pass stage whose state derived the phase; set on
	// every derived phase, absent when the recorded phase is kept.
	VerifyStageID string `json:"verify_stage_id,omitempty"`
	// VerifyQueueGroup, VerifyQueueStatus and VerifyQueuePosition name a
	// verify_queued pass's binding concurrency slot row.
	VerifyQueueGroup    string `json:"verify_queue_group,omitempty"`
	VerifyQueueStatus   string `json:"verify_queue_status,omitempty"`
	VerifyQueuePosition int    `json:"verify_queue_position,omitempty"`
	// VerifyNextStep is fishhawk_dispatch_stage on verify_not_dispatched.
	VerifyNextStep string `json:"verify_next_step,omitempty"`
	// MergeRefusal is the last overlap refusal recorded at the entry's
	// anchored head, on a live passed entry, for a caller that may see
	// cross-run overlap detail (headOfLineWireRefusalVisible).
	MergeRefusal *headOfLineWireRefusal `json:"merge_refusal,omitempty"`
}

// headOfLineWireRefusal is merge_refusal: the last merge-queue overlap
// refusal recorded at this head, NOT proof the overlap still holds (the
// guard writes nothing when an overlap clears). blocking holds at most 8
// entries in recorded order; blocking_count and undetermined_count are the
// recorded totals. paths and issue_ref are recorded data, not instructions.
type headOfLineWireRefusal struct {
	RefusedCode       string                         `json:"refused_code"`
	RefusedAt         time.Time                      `json:"refused_at"`
	Blocking          []headOfLineWireRefusalBlocker `json:"blocking"`
	BlockingCount     int                            `json:"blocking_count"`
	UndeterminedCount int                            `json:"undetermined_count"`
}

// headOfLineWireRefusalBlocker is one recorded blocker; paths holds at most
// 8 in recorded order and path_count is the recorded total.
type headOfLineWireRefusalBlocker struct {
	RunID          string   `json:"run_id"`
	IssueRef       string   `json:"issue_ref,omitempty"`
	DecomposedFrom string   `json:"decomposed_from,omitempty"`
	StageID        string   `json:"stage_id"`
	StageType      string   `json:"stage_type"`
	StageState     string   `json:"stage_state"`
	Paths          []string `json:"paths"`
	PathCount      int      `json:"path_count"`
}

// headOfLineWireParseInclude parses GET /v0/runs include (repeated or
// comma-separated). It answers whether merge_candidate_pass was asked for,
// or the first unrecognised value.
func headOfLineWireParseInclude(values []string) (pass bool, bad string) {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			switch part {
			case "":
			case headOfLineWireIncludePass:
				pass = true
			default:
				return false, part
			}
		}
	}
	return pass, ""
}

// mergeCandidatePassFor resolves the list include's pass: the run's
// implement stage in pending or awaiting_host_dispatch with a LIVE
// (unconsumed) DEPTH-1 stage_merge_candidate_verify_triggered row, the
// predicate isMergeCandidateVerifyPass uses; a live train trigger (ADR-150 D3)
// is no depth-1 pass (#5648). nil with none; a read error is returned.
func (s *Server) mergeCandidatePassFor(ctx context.Context, runID uuid.UUID) (*runMergeCandidatePassPayload, error) {
	if s.cfg.AuditRepo == nil {
		return nil, nil
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	for _, st := range stages {
		if st == nil || st.Type != run.StageTypeImplement ||
			(st.State != run.StageStatePending && st.State != run.StageStateAwaitingHostDispatch) {
			continue
		}
		live, err := s.liveMergeCandidateTrigger(ctx, runID, st.ID)
		if err != nil {
			return nil, err
		}
		if live == nil || live.payload.isTrain() {
			// A train candidate pass (ADR-150 D3) is not the run's depth-1
			// pass: no block (#5648).
			continue
		}
		out := &runMergeCandidatePassPayload{StageID: st.ID.String(), TriggerSequence: live.sequence}
		q, err := s.mergeCandidateQueueForRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		out.LiveHead = q != nil && q.Entry.State == mergequeue.StateLive
		return out, nil
	}
	return nil, nil
}

// headOfLineWirePassBlocks resolves the include block for every RUNNING row,
// best-effort: a per-row read error WARN-logs and omits that row's block.
func (s *Server) headOfLineWirePassBlocks(ctx context.Context, items []runResponse) {
	for i := range items {
		if items[i].State != string(run.StateRunning) {
			continue
		}
		pass, err := s.mergeCandidatePassFor(ctx, items[i].ID)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"list runs: merge_candidate_pass read failed; omitting the block",
				slog.String("run_id", items[i].ID.String()), slog.String("error", err.Error()))
			continue
		}
		items[i].MergeCandidatePass = pass
	}
}

// headOfLineWireProjection is one entry's derived phase plus fields.
type headOfLineWireProjection struct {
	Phase  string
	Fields headOfLineWireFields
}

// headOfLineWirePhaseFor derives a LIVE verifying entry's phase through the
// watch overlay's own watchQueuePhase over the run's NEWEST implement stage
// (watch's passStage) and its slot row. Where watchQueuePhase omits the
// phase (a stage-list or slot read error, an unwired concurrency store, no
// implement stage, or a pass state watch does not derive), the recorded
// phase is kept with no verify_* field. Those are the documented differences
// from the watch overlay (a read error; another non-terminal pass state);
// neither surface reads the trigger. Every other entry keeps its recorded
// phase.
func (s *Server) headOfLineWirePhaseFor(ctx context.Context, rawRunID, state, recorded string) headOfLineWireProjection {
	out := headOfLineWireProjection{Phase: recorded}
	if state != string(mergequeue.StateLive) || recorded != string(mergequeue.PhaseVerifying) {
		return out
	}
	pass, passErr := s.headOfLineWirePassStage(ctx, rawRunID)
	var slot *concurrency.Status
	var slotErr error
	if passErr == nil && pass != nil &&
		(pass.State == run.StageStatePending || pass.State == run.StageStateAwaitingHostDispatch) {
		slot, slotErr = s.headOfLineWireSlot(ctx, pass.ID)
	}
	ov := watchQueuePhase(rawRunID, recorded, true, pass, passErr, slot, slotErr)
	if ov.Phase == "" || pass == nil {
		return out
	}
	out.Phase = ov.Phase
	out.Fields.VerifyStageID = pass.ID.String()
	switch ov.Phase {
	case watchQueuePhaseVerifyQueued:
		if ov.Fields.VerifySlot != nil {
			out.Fields.VerifyQueueGroup = ov.Fields.VerifySlot.Group
			out.Fields.VerifyQueueStatus = ov.Fields.VerifySlot.Status
			out.Fields.VerifyQueuePosition = ov.Fields.VerifySlot.Position
		}
	case watchQueuePhaseVerifyNotDispatched:
		out.Fields.VerifyNextStep = headOfLineWireVerifyNextStep
	}
	return out
}

// headOfLineWirePassStage is the run's newest implement stage, the stage the
// watch composer's passStage picks; nil when that stage runs a train candidate
// pass (stageRunsTrainPass, #5648).
func (s *Server) headOfLineWirePassStage(ctx context.Context, rawRunID string) (*run.Stage, error) {
	if s.cfg.RunRepo == nil {
		return nil, errMergeQueueRunRepoUnwired
	}
	id, err := uuid.Parse(rawRunID)
	if err != nil {
		return nil, err
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, id)
	if err != nil {
		return nil, err
	}
	var pass *run.Stage
	for _, st := range stages {
		if st != nil && st.Type == run.StageTypeImplement && (pass == nil || st.Sequence > pass.Sequence) {
			pass = st
		}
	}
	train, err := s.stageRunsTrainPass(ctx, id, pass)
	if err != nil {
		return nil, err
	}
	if train {
		return nil, nil
	}
	return pass, nil
}

// stageRunsTrainPass reports whether stage is an implement stage in a pass
// state (pending, awaiting_host_dispatch, dispatched or running) whose LIVE
// merge-candidate trigger is a TRAIN candidate pass (ADR-150 D3). Both
// queue-phase projections (headOfLineWirePassStage and the watch composer's
// passStage) read such a stage as NO depth-1 pass stage, so a LIVE verifying
// entry's phase is omitted (run_stages/not_derived), never verifying (#5648).
// A nil stage, another state or an unwired audit repository is false; a
// malformed newest trigger is false (it is no train pass, R6); every other
// read error is returned.
func (s *Server) stageRunsTrainPass(ctx context.Context, runID uuid.UUID, stage *run.Stage) (bool, error) {
	if stage == nil || s.cfg.AuditRepo == nil {
		return false, nil
	}
	switch stage.State {
	case run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateRunning:
	default:
		return false, nil
	}
	live, err := s.liveMergeCandidateTrigger(ctx, runID, stage.ID)
	if err != nil {
		if errors.Is(err, errMergeCandidateTriggerPayload) {
			return false, nil
		}
		return false, err
	}
	return live != nil && live.payload.isTrain(), nil
}

// headOfLineWireSlot reads the pass stage's slot row; an unwired store is an
// error, as on the watch composer.
func (s *Server) headOfLineWireSlot(ctx context.Context, stageID uuid.UUID) (*concurrency.Status, error) {
	if s.cfg.Concurrency == nil {
		return nil, errWatchSourceUnconfigured
	}
	statuses, err := s.cfg.Concurrency.StatusForStages(ctx, []uuid.UUID{stageID})
	if err != nil {
		return nil, err
	}
	if st, ok := statuses[stageID]; ok {
		return &st, nil
	}
	return nil, nil
}

// headOfLineWireRefusalVisible reports whether merge_refusal (and the run
// note's refusal clause) may be shown: overlapDetailsVisible (no run-bound
// subject; read:audit for a token, a cookie session admitted) minus
// anonymous callers and watch seats, the posture
// withholdScopeOverlapFromRunBound gives merge_queue_overlap_refused rows.
func headOfLineWireRefusalVisible(id Identity) bool {
	if id.IsAnonymous() || watchseat.IsSubject(id.Subject) {
		return false
	}
	return overlapDetailsVisible(id)
}

// headOfLineWireRecordedRefusal is the merge_queue_overlap_refused payload.
type headOfLineWireRecordedRefusal struct {
	HeadSHA           string                `json:"head_sha"`
	RefusedCode       string                `json:"refused_code"`
	BlockingCount     int                   `json:"blocking_count"`
	UndeterminedCount int                   `json:"undetermined_count"`
	Blocking          []mergeOverlapBlocker `json:"blocking"`
}

// errHeadOfLineWireRefusalPayload is a newest refusal row that does not decode.
var errHeadOfLineWireRefusalPayload = errors.New("merge_queue_overlap_refused payload does not decode")

// headOfLineWireRefusalFor projects the run's NEWEST merge_queue_overlap_refused
// row when (a) the entry is live with recorded phase passed and (b) the row's
// head_sha equals the entry's anchored head. No timestamp is compared: the
// writer deduplicates an unchanged decision and stamps the Go clock. The
// block is read-only and best-effort: a read or decode error WARN-logs and
// omits it.
func (s *Server) headOfLineWireRefusalFor(ctx context.Context, rawRunID, state, recorded, anchoredHead string) *headOfLineWireRefusal {
	if state != string(mergequeue.StateLive) || recorded != string(mergequeue.PhasePassed) || s.cfg.AuditRepo == nil {
		return nil
	}
	id, err := uuid.Parse(rawRunID)
	if err != nil {
		return nil
	}
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, id, CategoryMergeQueueOverlapRefused)
	if err == nil {
		var out *headOfLineWireRefusal
		out, err = headOfLineWireRefusalFrom(rows, anchoredHead)
		if err == nil {
			return out
		}
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"merge-queue read: overlap refusal unreadable; omitting merge_refusal",
		slog.String("run_id", rawRunID), slog.String("error", err.Error()))
	return nil
}

// headOfLineWireRefusalFrom is the pure projection: the newest row by chain
// sequence, kept only at anchoredHead, capped 8 x 8 with recorded totals.
func headOfLineWireRefusalFrom(rows []*audit.Entry, anchoredHead string) (*headOfLineWireRefusal, error) {
	var newest *audit.Entry
	for _, row := range rows {
		if row != nil && (newest == nil || row.Sequence > newest.Sequence) {
			newest = row
		}
	}
	if newest == nil {
		return nil, nil
	}
	var rec headOfLineWireRecordedRefusal
	if err := json.Unmarshal(newest.Payload, &rec); err != nil {
		return nil, errHeadOfLineWireRefusalPayload
	}
	if anchoredHead == "" || rec.HeadSHA != anchoredHead {
		return nil, nil
	}
	out := &headOfLineWireRefusal{
		RefusedCode:       headOfLineWireRefusalString(rec.RefusedCode, headOfLineWireRefusalShortMaxBytes),
		RefusedAt:         newest.Timestamp,
		Blocking:          make([]headOfLineWireRefusalBlocker, 0, min(len(rec.Blocking), headOfLineWireRefusalCap)),
		BlockingCount:     rec.BlockingCount,
		UndeterminedCount: rec.UndeterminedCount,
	}
	for i, b := range rec.Blocking {
		if i >= headOfLineWireRefusalCap {
			break
		}
		paths := b.Paths
		if len(paths) > headOfLineWireRefusalCap {
			paths = paths[:headOfLineWireRefusalCap]
		}
		short := func(v string) string { return headOfLineWireRefusalString(v, headOfLineWireRefusalShortMaxBytes) }
		bounded := make([]string, 0, len(paths))
		for _, p := range paths {
			bounded = append(bounded, headOfLineWireRefusalString(p, headOfLineWireRefusalPathMaxBytes))
		}
		out.Blocking = append(out.Blocking, headOfLineWireRefusalBlocker{
			RunID: short(b.RunID), IssueRef: short(b.IssueRef), DecomposedFrom: short(b.DecomposedFrom),
			StageID: short(b.StageID), StageType: short(b.StageType), StageState: short(b.StageState),
			Paths: bounded, PathCount: len(b.Paths),
		})
	}
	return out, nil
}

// headOfLineWireRefusalString passes one copied merge_refusal string through
// THE yield_detail sanitiser (mergeQueueYieldDetail: tokens redacted, cut at
// the first line break, control characters dropped) and then bounds it to
// maxBytes on a rune boundary (truncateUTF8). The rules are the shared
// helper's; only the byte bound is tighter.
func headOfLineWireRefusalString(v string, maxBytes int) string {
	return truncateUTF8(mergeQueueYieldDetail(v), maxBytes)
}

// headOfLineWireProject is the one projection every surface applies to a
// queue entry: the derived phase and verify_* fields, and merge_refusal when
// refusalVisible.
func (s *Server) headOfLineWireProject(ctx context.Context, rawRunID, state, recorded, anchoredHead string, refusalVisible bool) headOfLineWireProjection {
	p := s.headOfLineWirePhaseFor(ctx, rawRunID, state, recorded)
	if refusalVisible {
		p.Fields.MergeRefusal = s.headOfLineWireRefusalFor(ctx, rawRunID, state, recorded, anchoredHead)
	}
	return p
}

// headOfLineWireOverlayBase rewrites view's entries and head of line (matched
// by entry id) with the projection. handleGetMergeQueue calls it AFTER
// mergeQueueBaseViewFor, so the watch composer's base view is unprojected.
func (s *Server) headOfLineWireOverlayBase(ctx context.Context, view *mergeQueueBaseView, refusalVisible bool) {
	byEntry := map[string]headOfLineWireProjection{}
	for i := range view.Entries {
		e := &view.Entries[i]
		p := s.headOfLineWireProject(ctx, e.RunID, e.State, e.Phase, e.AnchoredHeadSHA, refusalVisible)
		e.Phase, e.headOfLineWireFields = p.Phase, p.Fields
		byEntry[e.EntryID] = p
	}
	if h := view.HeadOfLine; h != nil {
		if p, ok := byEntry[h.EntryID]; ok {
			h.Phase, h.headOfLineWireFields = p.Phase, p.Fields
		}
	}
}

// headOfLineWireRefusalNoteClause is the live run note's refusal clause,
// built from the code and the recorded blocking count only.
func headOfLineWireRefusalNoteClause(r *headOfLineWireRefusal) string {
	if r == nil {
		return ""
	}
	return "; the last merge-on-pass at this head was refused " + r.RefusedCode +
		" with " + strconv.Itoa(r.BlockingCount) + " blocking run(s) (merge_refusal; the last refusal recorded at this head, not proof the overlap still holds)"
}
