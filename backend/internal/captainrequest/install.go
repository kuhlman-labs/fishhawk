package captainrequest

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// InstallRetirementHooks wires the evaluator's production-transition hooks
// (ADR-159 D4 Evaluation; #5935) onto the run and campaign repositories:
//
//   - the run arm APPENDS a run-terminal observer through
//     run.TerminalRunObserverAdder, so scopeamendment.InstallLapseHooks keeps
//     the single Set slot and still fires first; it calls OnRunTerminal
//     (run_terminal and run_merged);
//   - the campaign arm installs the campaign-terminal observer through
//     campaign.TerminalCampaignObservable; it calls OnCampaignTerminal.
//
// The merge-evidence hook is not wired here: the server calls OnMergeEvidence
// after each merge-evidence append (server Config.CaptainRequestRetirer).
//
// fishhawkd calls it once at startup, AFTER scopeamendment.InstallLapseHooks,
// and the cross-boundary test calls the same function. A missing capability or
// a nil evaluator is logged at WARN and leaves that arm unwired: the sweep
// still retires within one SweepInterval, so a broken wiring degrades latency,
// never correctness.
func InstallRetirementHooks(runRepo, campaignRepo any, e *Evaluator, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if e == nil {
		logger.Warn("captain-request retirement hooks NOT wired: no evaluator; the sweep is the only retirement path")
		return
	}
	if adder, ok := runRepo.(run.TerminalRunObserverAdder); ok {
		adder.AddRunTerminalObserver(func(ctx context.Context, r *run.Run) {
			e.OnRunTerminal(ctx, r.ID)
		})
	} else {
		logger.Warn("captain-request run-terminal retirement hook NOT wired: run repository lacks TerminalRunObserverAdder",
			slog.String("type", fmt.Sprintf("%T", runRepo)))
	}
	if obs, ok := campaignRepo.(campaign.TerminalCampaignObservable); ok {
		obs.SetCampaignTerminalObserver(func(ctx context.Context, c *campaign.Campaign) {
			e.OnCampaignTerminal(ctx, c.ID)
		})
	} else {
		logger.Warn("captain-request campaign-terminal retirement hook NOT wired: campaign repository lacks TerminalCampaignObservable",
			slog.String("type", fmt.Sprintf("%T", campaignRepo)))
	}
}
