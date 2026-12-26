package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// checkBlockingBudget is the HTTP-handler admission gate for blocking
// periodic budgets (#688 / ADR-030), the counterpart to the webhook
// dispatcher's refusedByBlockingBudget. It returns admit=true to ADMIT the
// run and false when the run was refused (an HTTP error response is
// written and the caller must return immediately). grant is non-nil ONLY
// on the override-admitted arm: the caller binds it to the created run
// with bindBudgetOverride (ADR-030 Amendment A1), which is what exempts
// that run's later host-dispatched stages from the dispatch-time check.
//
// It shares the decision core (webhook.CheckBlockingBudget) with the
// dispatcher seam. Behaviour:
//   - RunRepo/AuditRepo nil, or RunRepo doesn't implement the cost-sum
//     capability → admit (capability-absent skip; mirrors
//     checkBudgetAlerts).
//   - sum error → WARN-log and admit (fail-open).
//   - blocking budget over + override → append a
//     run_admitted_budget_override audit and admit, returning the grant.
//   - blocking budget over + no override → append a run_rejected_budget
//     audit, write 402 budget_exhausted, refuse.
func (s *Server) checkBlockingBudget(w http.ResponseWriter, r *http.Request, repo, workflowID string, budgets []spec.PeriodicBudget, override bool) (admit bool, grant *budgetOverrideGrant) {
	summer, _ := s.cfg.RunRepo.(webhook.CostSummer)
	grant, failure := s.poolAdmission(r.Context()).blockingBudget(r.Context(), summer, s.cfg.BudgetLocation, repo, workflowID, budgets, override)
	if failure != nil {
		s.writeStartFailure(w, r, failure)
		return false, nil
	}
	return true, grant
}

// Inherited best-effort budget audit: a failed grant append still returns
// the grant for post-create binding. Receipt atomicity belongs to #6233.
func (a startAdmission) blockingBudget(ctx context.Context, summer webhook.CostSummer, location *time.Location, repo, workflowID string, budgets []spec.PeriodicBudget, override bool) (*budgetOverrideGrant, *startFailure) {
	if len(budgets) == 0 || summer == nil || a.global == nil {
		return nil, nil
	}

	now := time.Now()
	blocked, b, dec, err := webhook.CheckBlockingBudget(ctx, summer, repo, workflowID, budgets, now, location)
	if err != nil {
		a.logger.LogAttrs(ctx, slog.LevelWarn,
			"blocking budget: sum period spend failed — admitting run (fail-open)",
			slog.String("repo", repo),
			slog.String("workflow_id", workflowID),
			slog.String("error", err.Error()))
		return nil, nil
	}
	if !blocked {
		return nil, nil
	}

	systemKind := audit.ActorKind("system")
	if override {
		// Operator force-past. Record the override decision in the
		// global chain so the bypass is auditable.
		payload, _ := json.Marshal(map[string]any{
			"workflow_id": workflowID,
			"repo":        repo,
			"period":      b.Period,
			"limit_usd":   b.LimitUSD,
			"spent":       dec.Spent,
		})
		if _, aerr := a.global.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
			Timestamp: now.UTC(),
			Category:  "run_admitted_budget_override",
			ActorKind: &systemKind,
			Payload:   payload,
			AccountID: a.accountID,
		}); aerr != nil {
			a.logger.Warn("append run_admitted_budget_override audit entry failed",
				"repo", repo, "workflow_id", workflowID, "error", aerr.Error())
		}
		return &budgetOverrideGrant{WorkflowID: workflowID, Repo: repo, Period: b.Period, LimitUSD: b.LimitUSD, Spent: dec.Spent}, nil
	}

	payload, _ := json.Marshal(map[string]any{
		"reason":      "budget_exhausted",
		"workflow_id": workflowID,
		"repo":        repo,
		"period":      b.Period,
		"limit_usd":   b.LimitUSD,
		"spent":       dec.Spent,
	})
	if _, aerr := a.global.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: now.UTC(),
		Category:  "run_rejected_budget",
		ActorKind: &systemKind,
		Payload:   payload,
		AccountID: a.accountID,
	}); aerr != nil {
		a.logger.Warn("append run_rejected_budget audit entry failed",
			"repo", repo, "workflow_id", workflowID, "error", aerr.Error())
	}

	return nil, &startFailure{http.StatusPaymentRequired, "budget_exhausted",
		fmt.Sprintf("workflow %q has exhausted its %s cost budget for the current period "+
			"(limit $%.2f, spent $%.2f); raise limit_usd, set the budget's enforcement to advisory, "+
			"or pass budget_override to force this run", workflowID, b.Period, b.LimitUSD, dec.Spent),
		map[string]any{"workflow_id": workflowID, "period": b.Period, "limit_usd": b.LimitUSD, "spent": dec.Spent}}
}
