package server

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// A provider/session-qualified turn identifier and a resolved model name.
var usageID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

func validOperatorUsage(u run.OperatorUsage) bool {
	return usageID.MatchString(u.TurnID) && usageID.MatchString(u.Model) &&
		u.InputTokens >= 0 && u.OutputTokens >= 0 && u.CacheReadInputTokens >= 0 && u.CacheWriteInputTokens >= 0 &&
		(u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheWriteInputTokens > 0)
}

// Resolve the repository's pinned declaration. Workflow IDs are repository-defined.
func adoptsExternalPR(rn *run.Run) bool {
	parsed, err := spec.ParseBytes(rn.WorkflowSpec)
	if err != nil {
		return false
	}
	wf := parsed.Workflows[rn.WorkflowID]
	humanPRReview := false
	for _, stage := range wf.Stages {
		for _, output := range stage.Produces {
			if output.Artifact == spec.ArtifactPullRequest {
				return false
			}
		}
		if stage.Type == spec.StageTypeReview && stage.Executor.Human {
			for _, input := range stage.Inputs {
				if input.Source == spec.InputSourcePullRequest {
					humanPRReview = true
				}
			}
		}
	}
	return humanPRReview
}

func (s *Server) handleReportOperatorUsage(w http.ResponseWriter, r *http.Request) {
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	id := IdentityFrom(r.Context())
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden", "external usage requires an operator credential", nil)
		return
	}
	store, ok := s.cfg.RunRepo.(run.OperatorUsageStore)
	if !ok {
		s.writeError(w, r, http.StatusServiceUnavailable, "operator_usage_unconfigured", "operator usage storage is unavailable", nil)
		return
	}
	rn, ok := s.resolveRequestRun(w, r)
	if !ok || !s.enforceAccount(w, r, memberWrite, rn) {
		return
	}
	if !adoptsExternalPR(rn) {
		s.writeError(w, r, http.StatusConflict, "external_usage_requires_pr_adoption", "the pinned workflow must consume an external PR at human review and produce no PR", nil)
		return
	}
	var usage run.OperatorUsage
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if !s.decodeStrictSingleJSONBody(w, r, &usage, "expected one external model usage object", "expected only one usage object") {
		return
	}
	if !validOperatorUsage(usage) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "supply a turn ID, model and nonnegative token counts with at least one positive count", nil)
		return
	}
	err := store.RecordOperatorUsage(r.Context(), rn, id.Subject, usage)
	if errors.Is(err, run.ErrUsageConflict) {
		s.writeError(w, r, http.StatusConflict, "external_usage_conflict", err.Error(), nil)
		return
	}
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "could not record external usage", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
