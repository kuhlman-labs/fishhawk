package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
)

// Merge-base occupancy overdue page (ADR-152 D2, #4832): "an occupancy past
// its bound pages the operator". The third stall-watch condition
// (backend/internal/stallwatch/README.md), so it runs only with
// --enable-stall-watch, which is off by default in fishhawkd. Its bound is
// the ADR-112 merge-queue approval wait (mergeQueueApprovalWait), NOT
// --stall-watch-threshold. Page-only: it never merges, closes, re-arms,
// reconciles or ends an occupancy.

// Merge-base occupancy audit categories, both on the OCCUPYING run's own
// chain (run-bound, actor system). issuecomment duplicates the literals
// because it cannot import this package.
const (
	// CategoryMergeBaseOccupancyOverdue pages one occupancy instant (run,
	// occupied_since) that outlived the approval wait. Written only while
	// that occupancy stands, in its base-locked transaction.
	CategoryMergeBaseOccupancyOverdue = "merge_base_occupancy_overdue"
	// CategoryMergeBaseOccupancyEnded records that a PAGED occupancy ended,
	// in the delete's own transaction; it resolves the page.
	CategoryMergeBaseOccupancyEnded = "merge_base_occupancy_ended"
)

// The closed claim_state set on an overdue row.
const (
	mergeBaseClaimDispatched     = "dispatched"
	mergeBaseClaimDispatchFailed = "dispatch_failed"
	mergeBaseClaimNone           = "none"
)

// The closed remedy set on an overdue row. It depends on claim_state AND
// path: only an inline 'dispatched' claim is judged by the crash-left sweep,
// so a queue or delegated 'dispatched' claim (an orphan with no active entry
// included) gets the reconcile remedy, never "wait for the sweep".
const (
	MergeBaseRemedyAwaitCrashSweep = "await_crash_sweep"
	MergeBaseRemedyReconcile       = "reconcile_merge"
	MergeBaseRemedyRearm           = "rearm_and_reinvoke"
	MergeBaseRemedyMergeOrClose    = "merge_or_close"
)

// mergeBaseFailureClasses maps a stored dispatch failure cause to its closed
// class, first match wins: the head mismatch rides on ErrMergeConflict, so it
// is checked first. The stored cause text itself never reaches the row.
var mergeBaseFailureClasses = []struct{ needle, class string }{
	{"pull request head moved", "head_mismatch_uncertain"},
	{forge.ErrPullRequestUnstableStatus.Error(), "unstable_status"},
	{forge.ErrPullRequestNotMergeReady.Error(), "not_merge_ready"},
	{forge.ErrPullRequestNotMergeable.Error(), "not_mergeable"},
	{forge.ErrMergeConflict.Error(), "merge_conflict"},
	{forge.ErrMergeUnprocessable.Error(), "unprocessable"},
	{forge.ErrValidation.Error(), "validation_envelope"},
	{forge.ErrForbidden.Error(), "forbidden"},
	{context.Canceled.Error(), "canceled"},
	{context.DeadlineExceeded.Error(), "canceled"},
	{"connection refused", "transport"},
	{"connection reset", "transport"},
	{"i/o timeout", "transport"},
	{"no such host", "transport"},
	{"unexpected EOF", "transport"},
}

// mergeBaseFailureClass is the closed class of a stored failure cause:
// "none" with no cause, orphaned_by_restart for the sweep's and resume's
// cause, the first mergeBaseFailureClasses match, else "unknown".
func mergeBaseFailureClass(cause string) string {
	switch cause {
	case "":
		return "none"
	case mergeQueueResumeReasonOrphanedByRestart:
		return mergeQueueResumeReasonOrphanedByRestart
	}
	for _, c := range mergeBaseFailureClasses {
		if strings.Contains(cause, c.needle) {
			return c.class
		}
	}
	return "unknown"
}

// mergeBaseClaimState maps the joined claim state to the closed set.
func mergeBaseClaimState(st mergequeue.DispatchState) string {
	switch st {
	case mergequeue.DispatchDispatched:
		return mergeBaseClaimDispatched
	case mergequeue.DispatchFailed:
		return mergeBaseClaimDispatchFailed
	}
	return mergeBaseClaimNone
}

// mergeBaseOverdueRemedy is the ONE remedy derivation (claim_state, path).
func mergeBaseOverdueRemedy(path, claimState string) string {
	switch claimState {
	case mergeBaseClaimDispatched:
		if path == mergequeue.DispatchPathInline {
			return MergeBaseRemedyAwaitCrashSweep
		}
		return MergeBaseRemedyReconcile
	case mergeBaseClaimDispatchFailed:
		return MergeBaseRemedyRearm
	}
	return MergeBaseRemedyMergeOrClose
}

// mergeBaseOccupiedSinceKey is the canonical occupied_since string both the
// overdue row and the ended row carry, and the page's resolution key.
func mergeBaseOccupiedSinceKey(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// ScanMergeBaseOverdue pages each merge-base occupancy older than the ADR-112
// approval wait (s.mergeQueueApprovalWait(), NOT p.Threshold). For each it
// appends merge_base_occupancy_overdue on the occupying run's chain INSIDE
// WithStandingOccupancy, so the row lands only while that exact occupancy
// stands, in the base-locked transaction the single ender also takes; the
// row is deduped per (run, occupied_since). A landed row fires
// notifyPageClass. The payload carries closed fields only (path,
// claim_state, uncertain, failure_class, remedy, age_seconds,
// bound_seconds, occupied_since, repo, base_ref, pr_url), never stored forge
// text.
//
// No merge queue, or one without the occupancy capability, has nothing to
// page. A list error fails the scan and pages nothing; a per-occupancy read
// or append error WARN-logs and skips only that occupancy.
func (s *Server) ScanMergeBaseOverdue(ctx context.Context, p StallScanParams) (StallScanReport, error) {
	var rep StallScanReport
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return rep, errStallWatchUnwired
	}
	if err := p.validate(); err != nil {
		return rep, err
	}
	occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore)
	if !ok {
		return rep, nil
	}
	bound := s.mergeQueueApprovalWait()
	overdue, err := occ.OccupanciesOlderThan(ctx, bound)
	if err != nil {
		return rep, fmt.Errorf("stall watch: list overdue merge-base occupancies: %w", err)
	}
	for _, st := range overdue {
		rep.Scanned++
		paged, err := s.pageMergeBaseOverdue(ctx, occ, st, bound)
		if err != nil {
			rep.Skipped++
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"stall watch: merge-base overdue page of one occupancy failed; skipping it",
				slog.String("run_id", st.RunID.String()), slog.String("error", err.Error()))
			continue
		}
		if paged {
			rep.Paged++
		}
	}
	return rep, nil
}

// pageMergeBaseOverdue appends one occupancy's overdue row, if it still
// stands and is not yet paged, and fires the page. paged=true only when a
// row landed.
func (s *Server) pageMergeBaseOverdue(ctx context.Context, occ mergequeue.OccupancyStore,
	st mergequeue.OccupancyStatus, bound time.Duration) (bool, error) {
	r, err := s.cfg.RunRepo.GetRun(ctx, st.RunID)
	if err != nil {
		return false, fmt.Errorf("get occupying run: %w", err)
	}
	prURL := ""
	if r.PullRequestURL != nil {
		prURL = *r.PullRequestURL
	}
	claimState := mergeBaseClaimState(st.ClaimState)
	key := mergeBaseOccupiedSinceKey(st.OccupiedSince)
	payload, err := json.Marshal(map[string]any{
		"path":           st.Path,
		"claim_state":    claimState,
		"uncertain":      st.UncertainAt != nil,
		"failure_class":  mergeBaseFailureClass(st.FailureCause),
		"remedy":         mergeBaseOverdueRemedy(st.Path, claimState),
		"age_seconds":    int64(st.Age / time.Second),
		"bound_seconds":  int64(bound / time.Second),
		"occupied_since": key,
		"repo":           st.Repo,
		"base_ref":       st.BaseRef,
		"pr_url":         prURL,
	})
	if err != nil {
		return false, fmt.Errorf("encode overdue payload: %w", err)
	}
	p := mergeBaseOccupancyAppendParams(st.RunID, CategoryMergeBaseOccupancyOverdue, payload)
	spec := audit.DedupeSpec{PayloadKey: "occupied_since", PayloadValue: key}
	err = occ.WithStandingOccupancy(ctx, st.RunID, st.OccupiedSince, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.AppendChainedDedupedTx(ctx, tx, p, spec)
		return err
	})
	var dup *audit.DedupedDuplicateError
	switch {
	case errors.Is(err, mergequeue.ErrOccupancyGone), errors.As(err, &dup):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("append overdue row: %w", err)
	}
	s.notifyPageClass(ctx, st.RunID, "stall_watch")
	return true, nil
}

// mergeBaseOccupancyAppendParams is one system row on the occupying run's
// chain (no stage: an occupancy is run-scoped).
func mergeBaseOccupancyAppendParams(runID uuid.UUID, category string, payload []byte) audit.ChainAppendParams {
	kind := audit.ActorSystem
	subject := StallWatchActorSubject
	return audit.ChainAppendParams{
		RunID:        runID,
		Timestamp:    time.Now().UTC(),
		Category:     category,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}
}

// recordMergeBaseOccupancyEndedTx is the Record callback the single ender
// passes to mergequeue EndMergeBaseOccupancy: it runs in the delete's
// transaction before COMMIT. It appends merge_base_occupancy_ended {reason,
// source, occupied_since} ONLY when the run's chain holds an overdue row for
// that occupied_since, so an ordinary (never paged) ending adds no row, and
// "a later ended row" and "the occupancy no longer exists" are one fact by
// construction. Any error rolls the delete back: the occupancy keeps
// standing (fail closed).
func (*Server) recordMergeBaseOccupancyEndedTx(ctx context.Context, tx pgx.Tx, ended mergequeue.EndedOccupancy,
	reason mergequeue.EndReason, source string) error {
	runID := ended.Occupancy.RunID
	key := mergeBaseOccupiedSinceKey(ended.Occupancy.OccupiedSince)
	rows, err := auditdb.New(tx).ListAuditEntriesByCategory(ctx, auditdb.ListAuditEntriesByCategoryParams{
		RunID: &runID, Category: CategoryMergeBaseOccupancyOverdue,
	})
	if err != nil {
		return fmt.Errorf("merge-base occupancy ended: read overdue rows: %w", err)
	}
	paged := false
	for _, row := range rows {
		var v struct {
			OccupiedSince string `json:"occupied_since"`
		}
		if json.Unmarshal(row.Payload, &v) == nil && v.OccupiedSince == key {
			paged = true
			break
		}
	}
	if !paged {
		return nil
	}
	payload, err := json.Marshal(map[string]any{
		"reason":         string(reason),
		"source":         source,
		"occupied_since": key,
	})
	if err != nil {
		return fmt.Errorf("merge-base occupancy ended: encode: %w", err)
	}
	p := mergeBaseOccupancyAppendParams(runID, CategoryMergeBaseOccupancyEnded, payload)
	_, err = audit.AppendChainedDedupedTx(ctx, tx, p, audit.DedupeSpec{PayloadKey: "occupied_since", PayloadValue: key})
	var dup *audit.DedupedDuplicateError
	if errors.As(err, &dup) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("merge-base occupancy ended: append: %w", err)
	}
	return nil
}
