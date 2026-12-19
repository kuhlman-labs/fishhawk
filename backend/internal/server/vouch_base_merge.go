package server

import (
	"context"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// vouchProofDecision is bounded even when the forge returns arbitrary data.
// A proven base is only an intermediate result. The caller still has to
// re-read the same PR and check the probe context before stamping P -> V.
type vouchProofDecision string

const (
	vouchRangeValid      vouchProofDecision = "range_valid"
	vouchCompareFailed   vouchProofDecision = "compare_failed"
	vouchRangeEmpty      vouchProofDecision = "range_empty"
	vouchRangeCapped     vouchProofDecision = "range_capped"
	vouchRangeInvalid    vouchProofDecision = "range_invalid_id"
	vouchRangeDuplicate  vouchProofDecision = "range_duplicate"
	vouchRangeHasPrior   vouchProofDecision = "range_contains_prior"
	vouchRangeMissingTip vouchProofDecision = "range_missing_tip"
	vouchCommitFailed    vouchProofDecision = "commit_read_failed"
	vouchWrongCommit     vouchProofDecision = "wrong_commit"
	vouchWrongParents    vouchProofDecision = "wrong_parent_count"
	vouchWrongFirst      vouchProofDecision = "wrong_first_parent"
	vouchWrongSecond     vouchProofDecision = "wrong_second_parent"
	vouchEvidenceRefused vouchProofDecision = "evidence_refused"
	vouchEvidenceWidth   vouchProofDecision = "evidence_width_mismatch"
	vouchPRMismatch      vouchProofDecision = "pr_mismatch"
	vouchTipFailed       vouchProofDecision = "base_read_failed"
	vouchTipAbsent       vouchProofDecision = "base_not_found"
	vouchTipInvalid      vouchProofDecision = "base_invalid_id"
	vouchParentOffBase   vouchProofDecision = "parent_off_base"
	vouchForeignGap      vouchProofDecision = "foreign_gap"
	vouchTipMoved        vouchProofDecision = "base_moved"
	vouchProofCancelled  vouchProofDecision = "probe_cancelled"
	vouchBaseProven      vouchProofDecision = "base_proven"
)

// Keep the operands and ordered response together. Membership in the index
// proves inclusion of a full object ID, never a prefix. Preserve P's spelling
// for replay and the original order for first-offender diagnostics.
type vouchRange struct {
	prior, tip string
	commits    []string
	index      map[string]bool
}

// vouchProofRange validates either positive compare before any closure test.
// The caller already checked the two immutable operands. An empty entry must
// never reach firstUnattributedCommit, where "" means no offender.
func vouchProofRange(prior, tip string, commits []string, err error) (vouchRange, vouchProofDecision) {
	switch {
	case err != nil:
		return vouchRange{}, vouchCompareFailed
	case len(commits) == 0:
		return vouchRange{}, vouchRangeEmpty
	case vouchProbeAtCap(len(commits)):
		return vouchRange{}, vouchRangeCapped
	}
	index := make(map[string]bool, len(commits))
	for _, id := range commits {
		if !isDeployCommitSHA(id) || len(id) != len(prior) {
			return vouchRange{}, vouchRangeInvalid
		}
		key := strings.ToLower(id)
		if index[key] {
			return vouchRange{}, vouchRangeDuplicate
		}
		if strings.EqualFold(id, prior) {
			return vouchRange{}, vouchRangeHasPrior
		}
		index[key] = true
	}
	if !index[strings.ToLower(tip)] {
		return vouchRange{}, vouchRangeMissingTip
	}
	return vouchRange{prior: prior, tip: tip, commits: commits, index: index}, vouchRangeValid
}

// vouchProofTarget carries the caller's exact GetPullRequest coordinates.
// GetPullRequest does not populate Number or HTMLURL on the returned object.
type vouchProofTarget struct {
	Scope  forge.CredentialScope
	Repo   forge.RepoRef
	Number int
}

type vouchBaseProof struct {
	Decision  vouchProofDecision
	Evidence  vouchBaseEvidence
	Parents   []string
	FirstTip  string
	LastTip   string
	BaseCount int
	GapCount  int
	FirstGap  string
	Remaining string
}

func (proof *vouchBaseProof) checkCommit(ahead vouchRange, commit *forge.GitCommit, err error) vouchProofDecision {
	if err != nil || commit == nil {
		return vouchCommitFailed
	}
	proof.Parents = commit.Parents
	switch {
	case !strings.EqualFold(commit.SHA, ahead.tip):
		return vouchWrongCommit
	case len(commit.Parents) != 2:
		return vouchWrongParents
	case !strings.EqualFold(commit.Parents[0], ahead.prior):
		return vouchWrongFirst
	case strings.EqualFold(commit.Parents[1], ahead.tip) || !ahead.index[strings.ToLower(commit.Parents[1])]:
		return vouchWrongSecond
	}
	return ""
}

func vouchTipDecision(width int, tip string, found bool, err error) vouchProofDecision {
	switch {
	case err != nil:
		return vouchTipFailed
	case !found:
		return vouchTipAbsent
	case !isDeployCommitSHA(tip) || len(tip) != width:
		return vouchTipInvalid
	}
	return ""
}

// proveVouchBaseMerge runs only for a validated P...V with an uncovered
// intermediate. The caller has checked the first live SHA against V. With
// ordered parents [P,B], all new history except V comes through B. Require
// positive inclusion of B itself in P...T even if already ledgered, and of
// every gap. T can have diverged from P. Never extend either ledger with
// these observations or infer ancestry from a missing compare entry.
func (s *Server) proveVouchBaseMerge(ctx context.Context, row *run.Run, target vouchProofTarget, first forge.PullRequest, ahead vouchRange, ledger map[string]struct{}) vouchBaseProof {
	var proof vouchBaseProof
	finish := func(decision vouchProofDecision) vouchBaseProof {
		proof.Decision = decision
		return proof
	}
	var gaps []string
	for _, id := range ahead.commits {
		if _, known := ledger[strings.ToLower(id)]; !known && !strings.EqualFold(id, ahead.tip) {
			if len(gaps) == 0 {
				proof.FirstGap = id
			}
			gaps = append(gaps, id)
		}
	}
	proof.GapCount = len(gaps)

	if target.Repo.String() != row.Repo {
		return finish(vouchPRMismatch)
	}
	gh := s.cfg.GitHub
	commit, err := gh.GetCommit(ctx, target.Scope, target.Repo, ahead.tip)
	if decision := proof.checkCommit(ahead, commit, err); decision != "" {
		return finish(decision)
	}

	ev := s.resolveVouchBaseEvidence(ctx, row, target.Number)
	proof.Evidence = ev
	switch {
	case ev.Refusal != "":
		return finish(vouchEvidenceRefused)
	case ev.ObjectIDWidth != len(ahead.prior):
		return finish(vouchEvidenceWidth)
	case first.HeadRepoFullName != row.Repo || first.HeadRef != ev.HeadRef || first.BaseRef != ev.BaseRef:
		return finish(vouchPRMismatch)
	}

	readTip := func() (string, vouchProofDecision) {
		tip, found, err := gh.GetBranchSHA(ctx, target.Scope, target.Repo, ev.BaseRef)
		return tip, vouchTipDecision(ev.ObjectIDWidth, tip, found, err)
	}
	proof.FirstTip, proof.Decision = readTip()
	if proof.Decision != "" {
		return proof
	}
	ids, err := gh.CompareCommits(ctx, target.Scope, target.Repo, ahead.prior, proof.FirstTip)
	proof.BaseCount = len(ids)
	base, decision := vouchProofRange(ahead.prior, proof.FirstTip, ids, err)
	if decision != vouchRangeValid {
		return finish(decision)
	}
	for _, id := range gaps {
		if !base.index[strings.ToLower(id)] {
			proof.Remaining = id
			break
		}
	}
	if !base.index[strings.ToLower(proof.Parents[1])] {
		return finish(vouchParentOffBase)
	}
	if proof.Remaining != "" {
		return finish(vouchForeignGap)
	}
	proof.LastTip, proof.Decision = readTip()
	if proof.Decision != "" {
		return proof
	}
	if !strings.EqualFold(proof.FirstTip, proof.LastTip) {
		return finish(vouchTipMoved)
	}
	if ctx.Err() != nil {
		return finish(vouchProofCancelled)
	}
	return finish(vouchBaseProven)
}
