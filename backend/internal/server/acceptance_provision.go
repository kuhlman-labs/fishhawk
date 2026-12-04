package server

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Spec-declared acceptance provisioner serving (ADR-160 D3 / D7, #5989).
//
// An acceptance stage whose run spec declares target.provision carries its
// provisioner argv in the spec itself. fishhawkd serves that argv to a runner
// only when BOTH of the following hold, checked in this order on the signed
// GET /v0/stages/{id}/prompt, after the stage-environment arm and before the
// liveness flip and any prompt construction:
//
//  1. Capability (D7): the runner advertises capabilitySpecProvisioner. An
//     older runner, or one whose operator has not switched spec-declared
//     provisioners on, is refused 409 spec_provisioner_capability_missing.
//  2. Entitlement (D3): the RUN RECORD's repository is listed in
//     Config.AcceptanceSpecProvisionerRepos (case-folded). Any other
//     repository is refused 409 acceptance_provisioner_not_enabled.
//
// Either refusal fails the stage category C and walks the run on, so a
// target.provision stage is either served with acceptance_provision or
// refused: it is never served as undeclared (the #5988 interval, in which an
// older runner would fall back to the legacy FISHHAWK_ACCEPTANCE_PREVIEW_*
// pair). Argv is never logged, echoed in an error, or placed on the stage
// read.

// capabilitySpecProvisioner is the runnerCapabilitiesHeader token for ADR-160
// D7: the runner decodes acceptance_provision and executes the spec-declared
// provisioner. The signed /prompt REFUSES a target.provision acceptance
// stage's prompt to a runner that does not advertise it (409
// specProvisionerReasonCapabilityMissing).
//
// WIRE VALUE: byte-identical to the runner's upload.CapabilitySpecProvisioner,
// which #5990 adds together with the FISHHAWK_RUNNER_SPEC_PROVISIONERS supply
// switch. A drift is fail-SAFE: every target.provision acceptance prompt is
// refused.
const capabilitySpecProvisioner = "spec-provisioner"

// specProvisionerReasonCapabilityMissing is the 409 error code the signed
// /prompt answers when a target.provision acceptance stage's prompt is fetched
// by a runner that does not advertise capabilitySpecProvisioner.
const specProvisionerReasonCapabilityMissing = "spec_provisioner_capability_missing"

// acceptanceProvisionerReasonNotEnabled is the 409 error code the signed
// /prompt answers when a capable runner fetches a target.provision acceptance
// stage's prompt for a repository that is not entitled.
const acceptanceProvisionerReasonNotEnabled = "acceptance_provisioner_not_enabled"

// acceptanceSpecProvisionerReposEnv names the fishhawkd variable that carries
// the entitlement list, quoted in the not-enabled refusal's remedy.
const acceptanceSpecProvisionerReposEnv = "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS"

// specProvisionerCapabilityMissingDetail is the human half of the capability
// refusal: what happened, both causes, and the remedy for each.
const specProvisionerCapabilityMissingDetail = "this acceptance stage declares a spec-declared provisioner " +
	"(target.provision) and the requesting runner does not advertise the " + capabilitySpecProvisioner +
	" capability: either the runner predates it (rebuild bin/fishhawk-runner from a release that carries it), " +
	"or its operator has not switched spec-declared provisioners on (set FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 " +
	"on the runner host); then retry the stage"

// acceptanceProvisionFromSpec resolves the declared acceptance
// target.provision (ADR-160 D1) from the run's pinned workflow spec: the
// workflow's FIRST acceptance-type stage, matched exactly as
// acceptanceProvisionerFromSpec does, and its Target.Provision. It returns nil
// for a nil run, an absent or unparseable spec, an unknown workflow id, a
// workflow without an acceptance stage, an acceptance stage that declares no
// target, and a target that names a provisioner instead. Pure: no audit or
// store read.
func acceptanceProvisionFromSpec(runRow *run.Run) *spec.StageProvision {
	if runRow == nil || runRow.WorkflowSpec == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil
	}
	for _, ss := range wf.Stages {
		if ss.Type != spec.StageTypeAcceptance {
			continue
		}
		if ss.Target == nil {
			return nil
		}
		return ss.Target.Provision
	}
	return nil
}

// acceptanceSpecProvisionerEntitled reports whether repo (the RUN RECORD's
// repository, never spec text or request data) is listed in
// Config.AcceptanceSpecProvisionerRepos under case folding. An empty repo or
// an empty list entitles nothing; there is no wildcard.
func (s *Server) acceptanceSpecProvisionerEntitled(repo string) bool {
	if repo == "" {
		return false
	}
	for _, entry := range s.cfg.AcceptanceSpecProvisionerRepos {
		if strings.EqualFold(entry, repo) {
			return true
		}
	}
	return false
}

// refuseAcceptanceProvision is the signed /prompt's ADR-160 D7 / D3 gate. It
// returns false, writing nothing, unless stage is an acceptance stage whose
// run spec declares target.provision. On such a stage it refuses, in order, a
// runner that does not advertise capabilitySpecProvisioner and then a
// repository that is not entitled: each refusal fails the stage category C,
// walks the run on, answers 409 with no prompt, and returns true. It returns
// false when the stage may be served, in which case the acceptance branch
// fills acceptance_provision. Argv is never logged or echoed.
func (s *Server) refuseAcceptanceProvision(w http.ResponseWriter, r *http.Request, runRow *run.Run, stage *run.Stage) bool {
	if stage == nil || stage.Type != run.StageTypeAcceptance || acceptanceProvisionFromSpec(runRow) == nil {
		return false
	}
	if !runnerAdvertises(r, capabilitySpecProvisioner) {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "acceptance_spec_provisioner_runner_capability_missing",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("required_capability", capabilitySpecProvisioner))
		failed := s.failAcceptanceProvisionStage(r, runRow.ID, stage.ID,
			specProvisionerReasonCapabilityMissing+": "+specProvisionerCapabilityMissingDetail)
		s.writeError(w, r, http.StatusConflict, specProvisionerReasonCapabilityMissing,
			specProvisionerCapabilityMissingDetail,
			map[string]any{
				"run_id":              runRow.ID.String(),
				"stage_id":            stage.ID.String(),
				"required_capability": capabilitySpecProvisioner,
				"failed":              failed,
			})
		return true
	}
	if !s.acceptanceSpecProvisionerEntitled(runRow.Repo) {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, acceptanceProvisionerReasonNotEnabled,
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("entitlement_variable", acceptanceSpecProvisionerReposEnv))
		detail := acceptanceProvisionerNotEnabledDetail(runRow.Repo)
		failed := s.failAcceptanceProvisionStage(r, runRow.ID, stage.ID,
			acceptanceProvisionerReasonNotEnabled+": "+detail)
		s.writeError(w, r, http.StatusConflict, acceptanceProvisionerReasonNotEnabled, detail,
			map[string]any{
				"run_id":               runRow.ID.String(),
				"stage_id":             stage.ID.String(),
				"repo":                 runRow.Repo,
				"entitlement_variable": acceptanceSpecProvisionerReposEnv,
				"failed":               failed,
			})
		return true
	}
	return false
}

// acceptanceProvisionerNotEnabledDetail is the human half of the entitlement
// refusal: the repository, the variable, and the remedy.
func acceptanceProvisionerNotEnabledDetail(repo string) string {
	return "repository " + repo + " is not entitled to run a spec-declared acceptance provisioner " +
		"(target.provision); add it to " + acceptanceSpecProvisionerReposEnv +
		" on fishhawkd and restart the server, then retry the stage"
}

// failAcceptanceProvisionStage fails a refused target.provision acceptance
// stage category C with reason, then walks the run to its next state,
// mirroring failStageEnvironmentIncapableRunner. It reports whether the stage
// reached failed; a transition failure is logged, never fatal: the 409 is the
// runner's signal and the runner exits pre-spawn either way.
func (s *Server) failAcceptanceProvisionStage(r *http.Request, runID, stageID uuid.UUID, reason string) bool {
	if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureC, reason); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"acceptance provision refusal: transition to failed-C failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	}
	s.advanceAfterFailure(r, runID, stageID)
	return true
}

// acceptanceProvisionForResponse is the prompt response's
// acceptance_provision block: nil unless the run spec declares
// target.provision AND the run record's repository is entitled, otherwise the
// spec's argv, teardown argv and budgets plus the run record's repository.
// Shared by the signed /prompt (reached only after refuseAcceptanceProvision
// passed) and /prompt-render (never gated, so an unentitled repository renders
// no block).
func (s *Server) acceptanceProvisionForResponse(runRow *run.Run) *acceptanceProvision {
	p := acceptanceProvisionFromSpec(runRow)
	if p == nil || !s.acceptanceSpecProvisionerEntitled(runRow.Repo) {
		return nil
	}
	out := &acceptanceProvision{
		Argv:             append([]string(nil), p.Argv...),
		TimeoutSecs:      p.TimeoutSecs,
		ReadyTimeoutSecs: p.ReadyTimeoutSecs,
		Repo:             runRow.Repo,
	}
	if len(p.TeardownArgv) > 0 {
		out.TeardownArgv = append([]string(nil), p.TeardownArgv...)
	}
	return out
}

// Stage-read entitlement verdicts (acceptance_provision_entitlement).
const (
	acceptanceProvisionEntitlementEnabled    = "enabled"
	acceptanceProvisionEntitlementNotEnabled = "not_enabled"
)

// stageAcceptanceProvisionEntitlement is the stage read's
// acceptance_provision_entitlement field: "" unless st is an acceptance stage
// whose run spec declares target.provision, otherwise enabled or not_enabled
// for the run record's repository. It never carries argv.
func (s *Server) stageAcceptanceProvisionEntitlement(runRow *run.Run, st *run.Stage) string {
	if st == nil || st.Type != run.StageTypeAcceptance || acceptanceProvisionFromSpec(runRow) == nil {
		return ""
	}
	if s.acceptanceSpecProvisionerEntitled(runRow.Repo) {
		return acceptanceProvisionEntitlementEnabled
	}
	return acceptanceProvisionEntitlementNotEnabled
}
