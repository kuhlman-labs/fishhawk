package mcpserver

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
)

// admitAcceptance runs after the launcher's existing guards. A missing
// verdict can be a transient projection failure (#6648). Refresh once,
// keeping the selected executor and identity. Never erase a known verdict
// when another read omits it. A failed admission can itself reveal a newer
// verdict on the state reread, but provides no target facts.
func (r *runResolver) admitAcceptance(ctx context.Context, runID, stageID uuid.UUID, selected Stage) (Stage, *AcceptanceAdmissionResult, string, error) {
	if !isSpecProvisionStage(selected) {
		if fresh, ok := r.readAcceptanceStage(ctx, runID, stageID.String()); ok && isSpecProvisionStage(fresh) {
			selected.AcceptanceProvisionEntitlement = fresh.AcceptanceProvisionEntitlement
		}
	}
	admission, warning, err := r.maybeShortCircuitAcceptance(ctx, runID, stageID)
	if admission != nil && admission.Stage != nil && admission.Stage.ID == selected.ID && isSpecProvisionStage(*admission.Stage) {
		selected.AcceptanceProvisionEntitlement = admission.Stage.AcceptanceProvisionEntitlement
	}
	if warning != "" {
		admission = nil
	}
	return selected, admission, warning, err
}

// readAcceptanceStage keeps the row for both the admission state check and
// provisioning. A missing row and an unreadable list are inconclusive.
func (r *runResolver) readAcceptanceStage(ctx context.Context, runID uuid.UUID, stageID string) (Stage, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stages, err := r.api.ListRunStages(ctx, runID)
	if err == nil {
		for _, st := range stages {
			if st.ID == stageID {
				return st, true
			}
		}
	}
	return Stage{}, false
}

func (r *runResolver) interactiveRunnerEnv() []string {
	return append(os.Environ(), "FISHHAWK_API_TOKEN="+r.api.token)
}

// unboundSpecRefusal can only refine a pre-admission omission error.
// No writes, cwd resolution, hook lookups or probes are allowed here.
func (r *runResolver) unboundSpecRefusal(ctx context.Context, runID uuid.UUID, stageType, stageID string, d dispatchDir, drive bool) (string, *AcceptanceNeedsTarget) {
	if d.source != "implicit" || d.run == nil || d.run.RunnerKind != driveRunnerKindLocal ||
		(!r.httpTransport && !d.run.isDecompositionChild()) || runStateIsTerminal(d.run.State) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	run := d.run
	var st Stage
	if drive {
		view, err := r.fetchRunDriveView(ctx, runID)
		if err != nil || view.RunnerKind != driveRunnerKindLocal || view.WorkingDir != "" || runStateIsTerminal(view.State) {
			return "", nil
		}
		run = &view.Run
		stages, err := r.api.ListRunStages(ctx, runID)
		if err != nil {
			return "", nil
		}
		current := driveDispatchableStage(stages, nil, view.DerivedStatus == derivedAcceptancePending)
		if current == nil {
			return "", nil
		}
		st = *current
	} else {
		if stageType != "acceptance" {
			return "", nil
		}
		var err error
		st, err = r.resolveStage(ctx, runID, stageType, stageID)
		if err != nil {
			return "", nil
		}
	}
	if !isSpecProvisionStage(st) || (st.State != "pending" && st.State != "awaiting_host_dispatch") {
		return "", nil
	}
	_, refusal, _ := r.checkAcceptanceDispatch(ctx, nil, acceptanceTargetOpts{
		provisioning: resolveStageProvisioning(st, run.Repo, r.interactiveRunnerEnv(), nil),
	})
	return st.ID, refusal
}

// queuedTargetFacts snapshots just the fields needed at waiter admission.
func queuedTargetFacts(admission *AcceptanceAdmissionResult) *AcceptanceAdmissionResult {
	if admission == nil {
		return nil
	}
	return &AcceptanceAdmissionResult{
		NeedsTarget:     admission.NeedsTarget,
		ExpectedHeadSHA: admission.ExpectedHeadSHA,
		TargetHosts:     slices.Clone(admission.TargetHosts),
	}
}

// recheckQueuedSpec runs after the marker has admitted this waiter. Its
// errors become conditional failure reports and must contain only fixed
// reasons or a setting remedy with the run repository. Never forward the
// interactive diagnosis, checkout data, or a backend error.
func (r *runResolver) recheckQueuedSpec(runID uuid.UUID, original Stage, repo, checkedDir string, admission *AcceptanceAdmissionResult, env []string) error {
	if !isSpecProvisionStage(original) {
		return nil
	}
	if specProvisionSupply(env) != "on" {
		return errors.New(specProvisionRemedy(specProvisionCapabilityMissing, repo))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fresh, ok := r.readAcceptanceStage(ctx, runID, original.ID)
	if !ok || !isSpecProvisionStage(fresh) {
		return errors.New("cannot confirm the queued acceptance stage's target.provision declaration")
	}
	dir, refusal, _ := r.checkAcceptanceDispatch(ctx, admission, acceptanceTargetOpts{
		workingDir: checkedDir, dirProvided: true,
		provisioning: resolveStageProvisioning(fresh, repo, env, nil),
	})
	if refusal != nil {
		return errors.New(specProvisionRemedy(refusal.Code, repo))
	}
	if dir != checkedDir {
		return errors.New(specProvisionRemedy(specProvisionCheckoutMismatch, repo))
	}
	return nil
}
