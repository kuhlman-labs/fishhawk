package server

import (
	"context"
	"log/slog"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// resolveStageVerifySpec returns the executor.verify block of the run's
// pinned workflow spec for the given stage, looked up exactly as
// resolveVerifyConfig does: the stage whose id equals the stage type first,
// else the first stage of that type. The spec served is the stage's RESOLVED
// executor (after defaults and extends), which keeps no provenance.
//
// It returns nil on every degrade: a nil run or spec, an unparsable spec
// (WARN-logged), an unknown workflow, no matching stage, or a stage that
// declares no verify block.
func (s *Server) resolveStageVerifySpec(ctx context.Context, runRow *run.Run, stageType run.StageType) *spec.VerifyConfig {
	if runRow == nil || runRow.WorkflowSpec == nil {
		return nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "prompt: parse workflow spec for verify scoped_prepass",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil
	}
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			return st.Executor.Verify
		}
	}
	for _, st := range wf.Stages {
		if string(st.Type) == string(stageType) {
			return st.Executor.Verify
		}
	}
	return nil
}

// resolveVerifyScopedPrepass returns the stage's spec-declared
// executor.verify.scoped_prepass (E118.30 / #6000, ADR-161 D6), served on
// both prompt responses as verify_scoped_prepass. "" when the spec is silent
// or unresolvable, so omitempty keeps a non-declaring workflow's response
// byte-identical.
//
// The value is served verbatim: the schema enum (auto | always | never) is
// the whole validation rule, and the runner, which owns the precedence
// (spec, then the deprecated FISHHAWK_GATE_SCOPED_PREPASS host fallback,
// then auto), refuses a member it does not know before the agent runs. The
// field is ADVISORY (ADR-161 D2 item 3): no runner capability is read and
// nothing is refused here, because an older runner that ignores the key
// still runs the full verify form, which always decides.
func (s *Server) resolveVerifyScopedPrepass(ctx context.Context, runRow *run.Run, stageType run.StageType) string {
	verify := s.resolveStageVerifySpec(ctx, runRow, stageType)
	if verify == nil {
		return ""
	}
	return verify.ScopedPrepass
}
