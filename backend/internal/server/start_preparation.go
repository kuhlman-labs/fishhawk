package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// startFailure carries the original details to the HTTP boundary for redaction.
type startFailure struct {
	status        int
	code, message string
	details       map[string]any
}

type preparedStart struct {
	params CreateRunForTriggerParams
	parsed *spec.Spec
}

// prepareStart resolves and validates only the inputs needed before replay.
// Admission, charter loading and snapshot capture stay behind that lookup.
func (s *Server) prepareStart(ctx context.Context, req *createRunRequest) (*preparedStart, *startFailure) {
	out := &preparedStart{params: CreateRunForTriggerParams{
		Repo:          req.Repo,
		WorkflowID:    req.WorkflowID,
		WorkflowSHA:   req.WorkflowSHA,
		TriggerSource: run.TriggerSource(req.TriggerSource),
		TriggerRef:    req.TriggerRef,
		RunnerKind:    req.RunnerKind,
		WorkingDir:    req.WorkingDir,
		Drive:         req.Drive,
		AutoDispatch:  req.AutoDispatch,
		UpstreamRunID: req.UpstreamRunID,
	}}
	p := &out.params
	// Resolve the repo's GitHub App installation best-effort (#713).
	// This runs for BOTH the inline-spec path (the one MCP/local runs
	// take — they ship the spec inline, so they'd otherwise skip the
	// GitHub-fetch branch below and never resolve an installation) and
	// the GitHub-fetch path. The resolved id is stamped onto the run row
	// so the runner's push_and_open_pr can mint an installation token and
	// the merge reconciler can poll the PR. When no installation is
	// attributable (non-App / local setup), the id stays nil and the
	// runner falls back to the operator's `gh` CLI token — so we do NOT
	// hard-fail here. The GitHub-fetch branch below DOES hard-fail on
	// ErrNotInstalled (it cannot read the spec without an installation);
	// it reuses installResolveErr instead of calling GetRepoInstallation
	// a second time.
	//
	// Forge ladder first (E45.46 / #3463): a gitlab run stamps the
	// registered installation_ref instead and SKIPS this GitHub App lookup
	// entirely — a GitLab project has no App installation to resolve, and
	// dialing api.github.com for it would be the cross-forge leak the
	// rest of the package refuses.
	forgeID, failure := s.resolveCreateForge(ctx, req)
	if failure != nil {
		return nil, failure
	}
	var installResolveErr error
	owner, name, ok := strings.Cut(req.Repo, "/")
	validRepo := ok && owner != "" && name != ""
	repoRef := forge.RepoRef{Owner: owner, Name: name}
	if forgeID == webhook.ForgeGitLab {
		p.InstallationRef, failure = s.resolveCreateGitLabInstallation(ctx, req)
		if failure != nil {
			return nil, failure
		}
	}
	if s.cfg.GitHub != nil && forgeID != webhook.ForgeGitLab && validRepo {
		id, err := s.cfg.GitHub.GetRepoInstallation(ctx, repoRef)
		switch {
		case err == nil:
			p.InstallationID = &id
		case errors.Is(err, forge.ErrNotInstalled):
			installResolveErr = err
		default:
			installResolveErr = err
			s.cfg.Logger.Warn("resolve repo installation failed; run created without an attributed installation",
				"repo", req.Repo, "error", err.Error())
		}
	}

	if req.WorkflowSpec != "" {
		p.WorkflowSpec = []byte(req.WorkflowSpec)
		parsed, err := spec.ParseBytes(p.WorkflowSpec)
		if err != nil {
			return nil, &startFailure{http.StatusBadRequest, "validation_failed",
				"workflow_spec failed to parse",
				map[string]any{"field": "workflow_spec", "error": err.Error()}}
		}
		wf, ok := parsed.Workflows[req.WorkflowID]
		if !ok {
			return nil, &startFailure{http.StatusBadRequest, "validation_failed",
				"workflow_id not defined in workflow_spec",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID}}
		}
		if len(wf.Stages) == 0 {
			return nil, &startFailure{http.StatusBadRequest, "validation_failed",
				"workflow has no stages",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID}}
		}
		out.parsed = parsed
		p.WorkflowDef = wf
	} else if s.cfg.GitHub != nil {
		// workflow_spec omitted but GitHub client is configured (#413).
		// Resolve the App's installation for the repo, then fetch the
		// spec at workflow_sha. Used by MCP-driven runs and cross-repo
		// CLI invocations that can't easily ship the spec inline.
		if !validRepo {
			return nil, &startFailure{http.StatusBadRequest, "validation_failed",
				"repo must be in owner/name format",
				map[string]any{"field": "repo", "got": req.Repo}}
		}
		// Reuse the installation resolved above. Unlike the inline path,
		// the fetch path genuinely needs the installation to read the
		// spec, so it hard-fails: ErrNotInstalled → 422, any other
		// resolve error → 500.
		if installResolveErr != nil {
			if errors.Is(installResolveErr, forge.ErrNotInstalled) {
				return nil, &startFailure{http.StatusUnprocessableEntity, "repo_not_installed",
					"GitHub App is not installed on the target repository",
					map[string]any{"repo": req.Repo}}
			}
			return nil, &startFailure{http.StatusInternalServerError, "internal_error",
				"could not resolve installation for repo",
				map[string]any{"error": installResolveErr.Error()}}
		}
		fc, err := s.cfg.GitHub.GetWorkflowSpec(ctx, forge.FromGitHubInstallationID(*p.InstallationID), repoRef, req.WorkflowSHA)
		if err != nil {
			if errors.Is(err, forge.ErrNotFound) {
				return nil, &startFailure{http.StatusUnprocessableEntity, "spec_not_found",
					"workflow spec not found at the given sha",
					map[string]any{"repo": req.Repo, "workflow_sha": req.WorkflowSHA}}
			}
			return nil, &startFailure{http.StatusInternalServerError, "internal_error",
				"could not fetch workflow spec from repo",
				map[string]any{"error": err.Error()}}
		}
		p.WorkflowSpec = fc.Content
		parsed, err := spec.ParseBytes(p.WorkflowSpec)
		if err != nil {
			return nil, &startFailure{http.StatusUnprocessableEntity, "spec_not_found",
				"fetched workflow spec failed to parse",
				map[string]any{"error": err.Error()}}
		}
		wf, ok := parsed.Workflows[req.WorkflowID]
		if !ok {
			return nil, &startFailure{http.StatusUnprocessableEntity, "spec_not_found",
				"workflow_id not defined in fetched workflow spec",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID}}
		}
		if len(wf.Stages) == 0 {
			return nil, &startFailure{http.StatusUnprocessableEntity, "spec_not_found",
				"workflow in fetched spec has no stages",
				map[string]any{"field": "workflow_id", "got": req.WorkflowID}}
		}
		out.parsed = parsed
		p.WorkflowDef = wf
	}
	// Model-id validity layer (#1339). Validate every model named in the
	// resolved spec (executor.model + reviewers.agents[].model) against the
	// snapshot oracle BEFORE the idempotency / repository writes, so a
	// definitively-invalid model fails fast with a 422 and inserts no run row.
	// Fail-OPEN: a nil oracle, no snapshot (ok=false), or a stale one
	// (fresh=false) accepts with a warning — so the wired no-data oracle can
	// never hard-fail production today. Warnings are logged only this slice
	// (no HTTP response field; the user-facing surface lands with #1335).
	if out.parsed != nil {
		p.HaveStageDefs = true
		p.MaxRetriesSnapshot = webhook.WorkflowMaxRetries(p.WorkflowDef)
		warnings, verr := spec.ValidateModels(out.parsed, s.cfg.ModelOracle)
		for _, wn := range warnings {
			s.cfg.Logger.Warn("workflow model unverifiable",
				"repo", req.Repo,
				"workflow_id", req.WorkflowID,
				"path", wn.Path,
				"code", wn.Code,
				"message", wn.Message)
		}
		if verr != nil {
			return nil, &startFailure{http.StatusUnprocessableEntity, "model_invalid",
				verr.Error(),
				map[string]any{"field": "workflow_spec", "workflow_id": req.WorkflowID}}
		}
	}

	return out, nil
}

// triggerParams maps issue content only after admission, carrying the same
// validated definition, bytes, credential and trimmed lookup key to the mint.
func (out *preparedStart) triggerParams(req *createRunRequest, idempKey string) CreateRunForTriggerParams {
	var issueCtx *run.IssueContext
	if req.IssueContext != nil {
		issueCtx = &run.IssueContext{
			Title:  req.IssueContext.Title,
			Body:   req.IssueContext.Body,
			URL:    req.IssueContext.URL,
			Number: req.IssueContext.Number,
			Labels: req.IssueContext.Labels,
		}
		if len(req.IssueContext.Comments) > 0 {
			comments := make([]run.IssueComment, len(req.IssueContext.Comments))
			for i, c := range req.IssueContext.Comments {
				comments[i] = run.IssueComment{
					Author:    c.Author,
					Body:      c.Body,
					CreatedAt: c.CreatedAt,
				}
			}
			issueCtx.Comments = comments
		}
	}

	p := out.params
	p.IssueContext = issueCtx
	if idempKey != "" {
		p.IdempotencyKey = &idempKey
	}
	return p
}

// prepareStartRow performs the two independent, bounded best-effort reads
// once, at the minting seam shared with campaigns. Keep nil checks distinct
// from an authoritative snapshot with no required contexts.
func (s *Server) prepareStartRow(ctx context.Context, p CreateRunForTriggerParams, createParams run.CreateRunParams) run.CreateRunParams {
	// Build the forge credential scope from the best-effort App installation
	// (#713) for the required-checks capture below. A nil installation → a
	// zero scope, which captureRequiredChecks reads as "no credential → nil
	// snapshot" (the #2506 degrade). Kept forge-neutral here per the #1855
	// credential-scope contract; the *int64 lives only on the sanctioned run
	// persistence field.
	var checksScope forge.CredentialScope
	if p.InstallationID != nil {
		checksScope = forge.FromGitHubInstallationID(*p.InstallationID)
	}
	createParams.RequiredChecksSnapshot = s.captureRequiredChecks(ctx, p.Repo, checksScope)
	// Persist the grooming determination (E54.13 / #2806): the SAME pure
	// structural predicate the charter admission gate just evaluated, recorded
	// while the spec is known-parseable, so the prompt-serve path reads a fact
	// instead of re-deriving it from a cached spec that may since have been
	// corrupted. Stamped UNCONDITIONALLY — outside the HaveStageDefs block —
	// so a row minted here NEVER carries NULL: HaveStageDefs == false means no
	// workflow definition was resolved at all, WorkflowDef is the zero
	// spec.Workflow, and the predicate is false by construction (the argument
	// charter_gate.go records), so FALSE is the honest value there. NULL is
	// left to mean "no persisted determination" — a row minted before
	// migration 0082, or a child inheriting nil from such a parent.
	requiresCharter := WorkflowRequiresCharter(p.WorkflowDef)
	createParams.RequiresCharter = &requiresCharter
	// Record the run-admission document base commit (E55.7 / #3746): the
	// default-branch head pinned to a 40-hex commit through the document seam,
	// which every run-admission document declaration for this run (and every
	// child inheriting it through run.ChildParamsFrom) is resolved at. Stamped
	// UNCONDITIONALLY, like RequiresCharter above. Best-effort and bounded by
	// documentBaseCaptureTimeout: every capture failure records NIL — never an
	// error, never a blocked create — and nil withholds those documents with a
	// named degradation at prompt serve instead of reading a mutable ref.
	createParams.DocumentBaseCommit = s.captureDocumentBaseCommit(ctx, p.Repo)
	if p.HaveStageDefs {
		// Cache the validated spec bytes on the row so the trace handler's
		// policy re-evaluation reads constraints from storage instead of
		// refetching (mirrors dispatcher.createRun).
		createParams.WorkflowSpec = p.WorkflowSpec
		createParams.MaxRetriesSnapshot = p.MaxRetriesSnapshot
		// Drive default from the workflow spec (#1023); the per-run override
		// below wins when present.
		createParams.Drive = p.WorkflowDef.Drive
	}
	if p.Drive != nil {
		createParams.Drive = *p.Drive
	}

	return createParams
}
