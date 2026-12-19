package server

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// vouchBaseEvidence establishes only a branch name. Historical tips establish
// the object ID width, never today's tip or ancestry. The graph proof must
// match that width and pin the current tip independently. On refusal keep
// diagnostic observations, but never return a usable base.
type vouchBaseEvidence struct {
	HeadRef       string
	BaseRef       string
	ObjectIDWidth int
	Source        string
	Sequences     []int64
	Refusal       vouchEvidenceRefusal
}

type vouchEvidenceRefusal string

const (
	vouchNotParent       vouchEvidenceRefusal = "not_decomposed_parent"
	vouchInvalidPR       vouchEvidenceRefusal = "invalid_tracked_pr"
	vouchEvidenceRead    vouchEvidenceRefusal = "evidence_read_failed"
	vouchBadEntry        vouchEvidenceRefusal = "invalid_audit_entry"
	vouchBadActor        vouchEvidenceRefusal = "invalid_evidence_actor"
	vouchBadPayload      vouchEvidenceRefusal = "invalid_evidence_payload"
	vouchMixedOrigins    vouchEvidenceRefusal = "mixed_pr_origins"
	vouchOpeningMismatch vouchEvidenceRefusal = "opening_mismatch"
	vouchRebaseMismatch  vouchEvidenceRefusal = "rebase_mismatch"
	vouchBadIntegration  vouchEvidenceRefusal = "invalid_integration"
	vouchBadBaseRef      vouchEvidenceRefusal = "invalid_base_ref"
	vouchConflictingBase vouchEvidenceRefusal = "conflicting_base"
	vouchMissingBase     vouchEvidenceRefusal = "missing_base_evidence"
)

// The number used for the forge read must agree with both the existing
// number parser (which scans the entire URL) and the actual PR path. A
// "/pull/N" in a query or fragment cannot substitute another PR.
func vouchTrackedPRRepo(prURL *string, number int) (string, bool) {
	if number <= 0 || parsePRNumberFromURL(prURL) != number {
		return "", false
	}
	raw := *prURL
	repo, ok := parsePRURLRepo(raw)
	if !ok {
		return "", false
	}
	u, _ := url.Parse(raw) // parsePRURLRepo succeeded on these exact bytes.
	return repo.String(), u.EscapedPath() == "/"+repo.String()+"/pull/"+strconv.Itoa(number)
}

// resolveVouchBaseEvidence runs only for an uncovered intermediate. The PR
// target is deliberately absent from its inputs. Only system fan-in on the
// parent can name a base. PR-derived observations can only veto that answer.
// Best-effort emitters can leave real merges unprovable, including on resume.
func (s *Server) resolveVouchBaseEvidence(ctx context.Context, row *run.Run, prNumber int) vouchBaseEvidence {
	if row == nil || !s.isDecomposedParentRun(ctx, row) {
		return vouchBaseEvidence{Refusal: vouchNotParent}
	}
	ev := vouchBaseEvidence{HeadRef: orchestrator.ConsolidatedBranch(row.ID)}
	refuse := func(reason vouchEvidenceRefusal) vouchBaseEvidence {
		ev.BaseRef = ""
		ev.Refusal = reason
		return ev
	}
	// Independent parent evidence requires the exact repository spelling.
	urlRepo, ok := vouchTrackedPRRepo(row.PullRequestURL, prNumber)
	if !ok || urlRepo != row.Repo {
		return refuse(vouchInvalidPR)
	}
	if s.cfg.AuditRepo == nil {
		return refuse(vouchEvidenceRead)
	}
	runID, trackedURL := row.ID, *row.PullRequestURL
	for _, category := range []string{
		lineageIntegrationLedgerCategory, lineageIntegrationCommitCategory,
		"pull_request_opened", "consolidated_pr_opened", CategoryBranchRebased,
	} {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			return refuse(vouchEvidenceRead)
		}
		for _, e := range entries {
			if reason := ev.checkEntry(runID, trackedURL, prNumber, category, e); reason != "" {
				return refuse(reason)
			}
		}
	}
	if ev.Source == "" {
		return refuse(vouchMissingBase)
	}
	slices.Sort(ev.Sequences)
	return ev
}

func (ev *vouchBaseEvidence) checkEntry(runID uuid.UUID, trackedURL string, number int, category string, e *audit.Entry) vouchEvidenceRefusal {
	if e == nil || e.RunID == nil || *e.RunID != runID || e.Category != category || e.Sequence <= 0 {
		return vouchBadEntry
	}
	var p map[string]json.RawMessage
	if json.Unmarshal(e.Payload, &p) != nil || p == nil {
		return vouchBadPayload
	}
	if category == "pull_request_opened" {
		return vouchMixedOrigins
	}
	if e.ActorKind == nil {
		return vouchBadActor
	}
	if *e.ActorKind != audit.ActorSystem && (category != CategoryBranchRebased || *e.ActorKind != audit.ActorUser) {
		return vouchBadActor
	}
	switch category {
	case "consolidated_pr_opened":
		if vouchField[string](p["pull_request_url"]) != trackedURL {
			return vouchOpeningMismatch
		}
	case CategoryBranchRebased:
		if vouchField[string](p["run_id"]) != runID.String() || vouchField[int](p["pr_number"]) != number ||
			vouchField[string](p["branch"]) != ev.HeadRef || vouchField[string](p["base_ref"]) != ev.BaseRef {
			return vouchRebaseMismatch
		}
	default:
		return ev.checkIntegration(category, e.Sequence, p)
	}
	return ""
}

// Decode exact JSON keys. A present null is still a claim for disallowed
// fields. For required fields a decode failure yields the invalid zero value
// (use *int for a slice index because zero is a valid index).
func vouchField[T any](raw json.RawMessage) T {
	var value T
	if json.Unmarshal(raw, &value) != nil {
		var zero T
		return zero
	}
	return value
}

func (ev *vouchBaseEvidence) checkIntegration(category string, seq int64, p map[string]json.RawMessage) vouchEvidenceRefusal {
	if vouchField[string](p["consolidated_branch"]) != ev.HeadRef {
		return vouchBadIntegration
	}
	source := lineageIntegrationLedgerCategory
	if category == lineageIntegrationCommitCategory {
		if !ev.checkID(vouchField[string](p["merge_sha"])) {
			return vouchBadIntegration
		}
		if p["kind"] == nil {
			// An ordinary slice merge can seed the walk but has no base.
			index := vouchField[*int](p["slice_index"])
			if index == nil || *index < 0 || !vouchChildID(vouchField[string](p["child_run_id"])) ||
				p["base_ref"] != nil || p["base_sha"] != nil {
				return vouchBadIntegration
			}
			return ""
		}
		if vouchField[string](p["kind"]) != "base_fold" || p["slice_index"] != nil || p["child_run_id"] != nil {
			return vouchBadIntegration
		}
		source = "base_fold"
	} else {
		children := vouchField[[]string](p["child_run_ids"])
		merges := vouchField[[]string](p["integration_commit_shas"])
		if p["kind"] != nil || len(children) == 0 || vouchField[int](p["slice_count"]) != len(children) || merges == nil {
			return vouchBadIntegration
		}
		for _, child := range children {
			if !vouchChildID(child) {
				return vouchBadIntegration
			}
		}
		for _, sha := range merges { // empty on an idempotent pass
			if !ev.checkID(sha) {
				return vouchBadIntegration
			}
		}
	}
	if !ev.checkID(vouchField[string](p["base_sha"])) {
		return vouchBadIntegration
	}
	ref := vouchField[string](p["base_ref"])
	if !validPersistBranch(ref) || isDeployCommitSHA(ref) || ref == "HEAD" || ref == ev.HeadRef ||
		strings.HasPrefix(ref, "refs/") || strings.HasPrefix(ref, "remotes/") || strings.HasPrefix(ref, "origin/") {
		return vouchBadBaseRef
	}
	if ev.BaseRef != "" && ev.BaseRef != ref {
		return vouchConflictingBase
	}
	ev.BaseRef = ref
	if ev.Source != "" && ev.Source != source {
		source = "slices_integrated+base_fold"
	}
	ev.Source = source
	ev.Sequences = append(ev.Sequences, seq)
	return ""
}

func vouchChildID(child string) bool {
	id, err := uuid.Parse(child)
	return err == nil && id != uuid.Nil
}

func (ev *vouchBaseEvidence) checkID(sha string) bool {
	if !isDeployCommitSHA(sha) || (ev.ObjectIDWidth != 0 && len(sha) != ev.ObjectIDWidth) {
		return false
	}
	ev.ObjectIDWidth = len(sha)
	return true
}
