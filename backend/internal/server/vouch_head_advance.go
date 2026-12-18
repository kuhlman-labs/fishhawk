package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// A verified advance binds only the observed prior and vouched IDs. The
// optional proof neither attributes base commits nor verifies the merge tree.
type vouchHeadAdvance struct {
	Verified bool
	Note     string
	lookup   vouchPRLookup
	proof    vouchProofDiagnostics
}

// Bound the whole read-only proof, including evidence and both final reads.
// The append and any publication refresh use the original request context.
const defaultVouchHeadAdvanceProbeTimeout = 5 * time.Second

// Tests shorten the deadline. Production never writes it.
var vouchHeadAdvanceProbeTimeout = defaultVouchHeadAdvanceProbeTimeout

// probeVouchHeadAdvance retains partial observations even on refusal. A
// complete closure ledger needs only the two PR reads and two compares.
// Only an uncovered intermediate can enter the independent parent proof.
func (s *Server) probeVouchHeadAdvance(ctx context.Context, row *run.Run, sha string) vouchHeadAdvance {
	adv := vouchHeadAdvance{lookup: s.vouchLookup(row)}
	target := adv.lookup.target
	d := &adv.proof
	d.PRNumber, d.ExpectedRepo = target.Number, target.Repo.String()
	noAdvance := func(decision vouchProofDecision) vouchHeadAdvance {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			decision = vouchDeadline
		}
		d.Decision = decision
		adv.Note = d.refusalNote(sha)
		return adv
	}
	if adv.lookup.failure != "" {
		return noAdvance(adv.lookup.failure)
	}
	if decision := s.vouchPriorHead(ctx, row.ID, d); decision != "" {
		return noAdvance(decision)
	}
	prior := d.Prior
	if prior == "" {
		return noAdvance(vouchNoPrior)
	}
	if !isDeployCommitSHA(prior) || len(prior) != len(sha) {
		return noAdvance(vouchPriorInvalid)
	}
	if strings.EqualFold(prior, sha) {
		return noAdvance(vouchAlreadyRecorded)
	}

	first, err := s.readVouchPR(ctx, target)
	if err != nil {
		return noAdvance(vouchLiveFailed)
	}
	d.FirstPR = *first
	if !isDeployCommitSHA(first.HeadSHA) {
		return noAdvance(vouchLiveInvalid)
	}
	if !shaEqualsHead(sha, first.HeadSHA) {
		return noAdvance(vouchNotLive)
	}

	behind, err := s.cfg.GitHub.CompareCommits(ctx, target.Scope, target.Repo, sha, prior)
	d.BehindCount = len(behind)
	if err != nil {
		return noAdvance(vouchBehindFailed)
	}
	if len(behind) != 0 {
		return noAdvance(vouchNotFastForward)
	}
	ids, err := s.cfg.GitHub.CompareCommits(ctx, target.Scope, target.Repo, prior, sha)
	d.AheadCount = len(ids)
	ahead, decision := vouchProofRange(prior, sha, ids, err)
	if decision != vouchRangeValid {
		return noAdvance(decision)
	}
	ledger, complete := s.vouchClosureLedger(ctx, row)
	if !complete {
		return noAdvance(vouchLedgerIncomplete)
	}
	if firstUnattributedCommit(ahead.commits, ledger, sha) != "" {
		d.Base = s.proveVouchBaseMerge(ctx, row, target, d.FirstPR, ahead, ledger)
		if d.Base.Decision != vouchBaseProven {
			return noAdvance(d.Base.Decision)
		}
	}

	// GetPullRequest omits Number and HTMLURL. Reuse the exact request
	// coordinates, and for a base proof recheck the independent names too.
	last, err := s.readVouchPR(ctx, target)
	if err != nil {
		return noAdvance(vouchRereadFailed)
	}
	d.LastPR = *last
	if !isDeployCommitSHA(last.HeadSHA) {
		return noAdvance(vouchLiveInvalid)
	}
	if !shaEqualsHead(sha, last.HeadSHA) {
		return noAdvance(vouchHeadMoved)
	}
	if d.Base.Decision == vouchBaseProven {
		ev := d.Base.Evidence
		if last.HeadRepoFullName != d.ExpectedRepo || last.HeadRef != ev.HeadRef || last.BaseRef != ev.BaseRef {
			return noAdvance(vouchPRMismatch)
		}
	}
	if ctx.Err() != nil {
		return noAdvance(vouchProofCancelled)
	}
	d.Decision = vouchVerified
	adv.Verified = true
	return adv
}

// Both walks must agree when both have seeds. A fan-in-only parent has
// an acceptance seed but no strict fix-up expectation. Preserve the exact
// spelling of the walked prior for sequence replay.
func (s *Server) vouchPriorHead(ctx context.Context, runID uuid.UUID, d *vouchProofDiagnostics) vouchProofDecision {
	if s.cfg.AuditRepo == nil {
		return ""
	}
	var err error
	d.FixupHead, err = s.recordedFixupHead(ctx, runID)
	if err != nil {
		return vouchPriorFailed
	}
	seed, seedSHA, err := s.acceptanceHeadSeed(ctx, runID, 0, false)
	if err != nil {
		return vouchPriorFailed
	}
	if seed == nil {
		d.Prior = d.FixupHead
		return ""
	}
	rows, err := s.fixupHeadWalkRows(ctx, runID)
	if err != nil {
		return vouchPriorFailed
	}
	d.AcceptanceHead = walkRecordedBaseMerges(rows, seed.Sequence, seedSHA)
	if d.FixupHead != "" && d.FixupHead != d.AcceptanceHead {
		return vouchWalksDisagree
	}
	d.Prior = d.AcceptanceHead
	return ""
}

// firstUnattributedCommit returns the first commit in ahead that is neither
// sha itself (case-insensitively) nor a closure-ledger member, or "" when
// every commit is attributed.
func firstUnattributedCommit(ahead []string, ledger map[string]struct{}, sha string) string {
	for _, c := range ahead {
		if strings.EqualFold(c, sha) {
			continue
		}
		if _, ok := ledger[strings.ToLower(c)]; ok {
			continue
		}
		return c
	}
	return ""
}

// vouchClosureLedger is the run-lineage set the probe's closure check reads
// (#4856, approval condition C5). It is deliberately NARROWER than the ADR-035
// reported-head ledger (buildReportedHeadLedger), which unions EVERY vouched
// sha: trust here is transitive only through verified edges. A commit counts
// only when it is
//
//   - a run-reported push head (lineageLedgerCategories on the run's own chain,
//     lineageChildLedgerCategories on its decomposition children);
//   - a server-recorded merge: the merge commit of a CLEAN recorded
//     branch_rebased row (isCleanAdvance), or a fan-in integration merge
//     (slices_integrated, integration_commit_recorded). A branch_reset row
//     moves the branch to an existing commit and adds no member;
//   - the vouched sha of an EARLIER verified vouch (isVerifiedVouchAdvance) on
//     the run or one of its children.
//
// A commit present only through an unverified vouch does NOT count, so vouching
// a foreign commit A unverified and then vouching V over A never verifies V.
// Keys are lowercased. complete is false when any read failed; the probe then
// refuses the advance.
func (s *Server) vouchClosureLedger(ctx context.Context, runRow *run.Run) (map[string]struct{}, bool) {
	ledger := map[string]struct{}{}
	add := func(sha string) {
		if sha != "" {
			ledger[strings.ToLower(sha)] = struct{}{}
		}
	}
	read := func(runID uuid.UUID, cat string) ([]*audit.Entry, bool) {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"vouch-commit: list closure ledger rows failed; the recorded head will not advance",
				slog.String("run_id", runRow.ID.String()),
				slog.String("ledger_run_id", runID.String()),
				slog.String("category", cat))
			return nil, false
		}
		return entries, true
	}
	addField := func(entries []*audit.Entry, field func(json.RawMessage) []string) {
		for _, e := range entries {
			if e == nil {
				continue
			}
			for _, sha := range field(e.Payload) {
				add(sha)
			}
		}
	}

	for _, cat := range lineageLedgerCategories {
		entries, ok := read(runRow.ID, cat)
		if !ok {
			return ledger, false
		}
		addField(entries, headSHAField)
	}
	rebased, ok := read(runRow.ID, CategoryBranchRebased)
	if !ok {
		return ledger, false
	}
	addField(rebased, cleanMergeCommitField)
	integrated, ok := read(runRow.ID, lineageIntegrationLedgerCategory)
	if !ok {
		return ledger, false
	}
	addField(integrated, integrationCommitSHAsField)
	recorded, ok := read(runRow.ID, lineageIntegrationCommitCategory)
	if !ok {
		return ledger, false
	}
	addField(recorded, integrationMergeSHAField)
	vouched, ok := read(runRow.ID, CategoryOperatorCommitVouched)
	if !ok {
		return ledger, false
	}
	addField(vouched, verifiedVouchField)

	if s.cfg.RunRepo == nil {
		return ledger, false
	}
	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		DecomposedFrom: &runRow.ID,
		Limit:          lineageChildRunsLimit,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"vouch-commit: list decomposition children failed; the recorded head will not advance",
			slog.String("run_id", runRow.ID.String()))
		return ledger, false
	}
	for _, child := range children {
		if child == nil {
			continue
		}
		for _, cat := range lineageChildLedgerCategories {
			entries, ok := read(child.ID, cat)
			if !ok {
				return ledger, false
			}
			addField(entries, headSHAField)
		}
		childVouched, ok := read(child.ID, CategoryOperatorCommitVouched)
		if !ok {
			return ledger, false
		}
		addField(childVouched, verifiedVouchField)
	}
	return ledger, true
}

// headSHAField decodes a reported-head row's head_sha.
func headSHAField(raw json.RawMessage) []string {
	var p struct {
		HeadSHA string `json:"head_sha"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return []string{p.HeadSHA}
}

// cleanMergeCommitField decodes a branch_rebased row's merge commit, only when
// the row is a CLEAN advance (isCleanAdvance).
func cleanMergeCommitField(raw json.RawMessage) []string {
	var p branchRebasedAdvance
	if json.Unmarshal(raw, &p) != nil || !isCleanAdvance(p) {
		return nil
	}
	return []string{p.MergeCommitSHA}
}

// integrationCommitSHAsField decodes a slices_integrated row's merge commits.
func integrationCommitSHAsField(raw json.RawMessage) []string {
	var p struct {
		IntegrationCommitSHAs []string `json:"integration_commit_shas"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return p.IntegrationCommitSHAs
}

// integrationMergeSHAField decodes an integration_commit_recorded row's merge.
func integrationMergeSHAField(raw json.RawMessage) []string {
	var p struct {
		MergeSHA string `json:"merge_sha"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return []string{p.MergeSHA}
}

// verifiedVouchField decodes a vouch row's vouched_sha, only when the row is a
// server-verified advance (isVerifiedVouchAdvance).
func verifiedVouchField(raw json.RawMessage) []string {
	var p vouchAdvanceRow
	if json.Unmarshal(raw, &p) != nil || !isVerifiedVouchAdvance(p) {
		return nil
	}
	return []string{p.VouchedSHA}
}

// vouchAdvanceLogAttrs are the attributes the vouch handler logs its advance
// outcome with.
func vouchAdvanceLogAttrs(runID uuid.UUID, sha string, adv vouchHeadAdvance) []slog.Attr {
	return adv.proof.logAttrs(runID, sha, adv.Verified)
}
