package server

// merge_queue_train_build.go builds the speculative train's candidates
// (ADR-150 D2, D4, D6; #5648 slice 2) and installs the production
// InvalidationHook. Membership per derived slot, in position order up to the
// effective depth: the ADMISSION eligibility at Hₖ (ADR-093 D1 minus behind,
// ADR-112 R2 veto), the forge approval fold at Hₖ (R6), the PR head at Hₖ on
// the entry's base from the base repository itself (a fork or unreadable head
// repository is excluded) and a resolved verify command (none sets the D2
// no_verify_command barrier, truncating the train). The first failed
// membership truncates this pump's build. Building runs OUTSIDE the base lock:
// CreateCandidate, CreateRef fishhawk-queue/<base>/<candidate id> at Cₖ₋₁,
// MergeBranch(Hₖ), GetCommit (parents exactly [Cₖ₋₁, Hₖ]), MarkBuilt, then
// merge_queue_candidate_built on the entry's own run chain.
//
// The hook (trainInvalidationHook) runs inside the store transaction that
// already holds the per-base advisory lock and then takes run rows FOR UPDATE
// through audit.AppendChainedTx in RUN-ID order, so two invalidating
// transactions over the same runs lock them in one order (R10). An append
// error is RETURNED, so the store transaction rolls the invalidation back
// (S6). Each invalidated candidate's branch is published to the per-Server
// pending set, drained after commit by the sweep, whose liveness read
// (mergequeue CandidateLiveUnderBaseLock) waits out the base lock.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const (
	// mergeQueueCandidateBuiltCategory is the own-run record that a candidate
	// was built (S7).
	mergeQueueCandidateBuiltCategory = "merge_queue_candidate_built"
	// mergeQueueCandidateInvalidatedCategory is the hook's record (#5646).
	mergeQueueCandidateInvalidatedCategory = "merge_queue_candidate_invalidated"
	// trainCandidateBranchPrefix prefixes every candidate branch; a name is
	// never reused because each carries its fresh candidate UUID.
	trainCandidateBranchPrefix = "fishhawk-queue/"
)

// trainCandidateBranch is candidate id's branch on base.
func trainCandidateBranch(base mergequeue.Base, id uuid.UUID) string {
	return trainCandidateBranchPrefix + base.BaseRef + "/" + id.String()
}

// trainPendingRecord is one invalidated candidate whose branch (and
// undispatched trigger) the sweep's drain still owes a cleanup.
type trainPendingRecord struct {
	Base        mergequeue.Base
	CandidateID uuid.UUID
	RunID       uuid.UUID
	Branch      string
}

// TrainPendingSet is the per-Server in-process set of invalidated candidates
// awaiting branch deletion (S8 residual: a restart drops it; ADR-150 D7
// restart reconciliation owns those branches). Safe for concurrent use.
type TrainPendingSet struct {
	mu   sync.Mutex
	recs []trainPendingRecord
}

// NewTrainPendingSet returns an empty pending set.
func NewTrainPendingSet() *TrainPendingSet { return &TrainPendingSet{} }

func (p *TrainPendingSet) add(recs ...trainPendingRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range recs {
		if !slices.Contains(p.recs, r) {
			p.recs = append(p.recs, r)
		}
	}
}

// forBase returns a copy of base's records, in insertion order.
func (p *TrainPendingSet) forBase(base mergequeue.Base) []trainPendingRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []trainPendingRecord
	for _, r := range p.recs {
		if r.Base == base {
			out = append(out, r)
		}
	}
	return out
}

// remove drops rec (a no-op when absent).
func (p *TrainPendingSet) remove(rec trainPendingRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recs = slices.DeleteFunc(p.recs, func(r trainPendingRecord) bool { return r == rec })
}

// bases lists the bases holding records, in first-seen order.
func (p *TrainPendingSet) bases() []mergequeue.Base {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []mergequeue.Base
	for _, r := range p.recs {
		if !slices.Contains(out, r.Base) {
			out = append(out, r.Base)
		}
	}
	return out
}

// trainInvalidationHook is the production mergequeue.InvalidationHook.
// afterAppend and appendFault are TEST-ONLY seams, nil in production.
type trainInvalidationHook struct {
	pending *TrainPendingSet
	// afterAppend runs after each successful append with the appended run.
	afterAppend func(ctx context.Context, runID uuid.UUID)
	// appendFault, when non-nil, is consulted before the n-th (1-based)
	// append; a non-nil answer REPLACES that append and is handled as its
	// error.
	appendFault func(n int) error
}

// NewTrainInvalidationHook returns the production hook publishing to pending
// (nil: no branch cleanup is queued).
func NewTrainInvalidationHook(pending *TrainPendingSet) mergequeue.InvalidationHook {
	return (&trainInvalidationHook{pending: pending}).hook
}

// hook appends merge_queue_candidate_invalidated on each invalidated
// candidate's run chain in run-id order (R10 lock order) through the store
// transaction, returning the first append error (S6: the store rolls the
// whole invalidation back). Only after every append succeeded are the
// branches published to the pending set; a later rollback leaves the
// candidates live, and the drain's locked liveness read drops the record.
func (h *trainInvalidationHook) hook(ctx context.Context, tx pgx.Tx, base mergequeue.Base, _ int64, invalidated []mergequeue.Invalidation) error {
	sorted := slices.Clone(invalidated)
	slices.SortStableFunc(sorted, func(a, b mergequeue.Invalidation) int { // R10 run-id lock order
		if c := bytes.Compare(a.RunID[:], b.RunID[:]); c != 0 {
			return c
		}
		return bytes.Compare(a.CandidateID[:], b.CandidateID[:])
	})
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	recs := make([]trainPendingRecord, 0, len(sorted))
	for i, inv := range sorted {
		payload, err := json.Marshal(map[string]any{
			"candidate_id": inv.CandidateID.String(), "entry_id": inv.EntryID.String(), "run_id": inv.RunID.String(),
			"repo": base.Repo, "base_ref": base.BaseRef, "position": inv.Position,
			"train_revision": inv.TrainRevision, "head_sha": inv.HeadSHA, "cause": string(inv.Cause),
		})
		if err != nil {
			return err
		}
		if h.appendFault != nil {
			err = h.appendFault(i + 1)
		}
		if err == nil {
			_, err = audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{RunID: inv.RunID, Timestamp: time.Now().UTC(),
				Category: mergeQueueCandidateInvalidatedCategory, ActorKind: &kind, ActorSubject: &subject, Payload: payload})
		}
		if err != nil {
			return fmt.Errorf("append %s for candidate %s: %w", mergeQueueCandidateInvalidatedCategory, inv.CandidateID, err) // S6: rolls the invalidation back
		}
		if h.afterAppend != nil {
			h.afterAppend(ctx, inv.RunID)
		}
		recs = append(recs, trainPendingRecord{Base: base, CandidateID: inv.CandidateID, RunID: inv.RunID,
			Branch: trainCandidateBranch(base, inv.CandidateID)})
	}
	if h.pending != nil {
		h.pending.add(recs...)
	}
	return nil
}

// trainForge is the narrow forge surface the train builder and sweeps call;
// *githubclient.Client satisfies it.
type trainForge interface {
	CreateRef(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, branch, sha string) error
	GetBranchSHA(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, branch string) (string, bool, error)
	MergeBranch(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, base, head, commitMessage string) (string, error)
	GetCommit(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, sha string) (*forge.GitCommit, error)
	DeleteRef(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, branch string) error
	GetPullRequest(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int) (*forge.PullRequest, error)
}

// trainForgeFor resolves the forge, credential scope and repository a train
// on runRow's repository acts through; ok=false when none is wired.
func (s *Server) trainForgeFor(runRow *run.Run) (trainForge, forge.CredentialScope, forge.RepoRef, bool) {
	var f trainForge
	switch {
	case s.train.forge != nil:
		f = s.train.forge
	case s.cfg.GitHub != nil:
		f = s.cfg.GitHub
	default:
		return nil, forge.CredentialScope{}, forge.RepoRef{}, false
	}
	if runRow == nil || runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return nil, forge.CredentialScope{}, forge.RepoRef{}, false
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return nil, forge.CredentialScope{}, forge.RepoRef{}, false
	}
	return f, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, true
}

// trainBuildResult reports one buildTrainCandidates pass.
type trainBuildResult struct {
	// Built is every candidate this pass marked built, in position order.
	Built []mergequeue.Candidate
	// Stopped names why the pass stopped before the depth ("" when it
	// reached it or ran out of slots).
	Stopped string
}

// trainMembership answers whether slot may hold a candidate this pump; why
// names a refusal. barrier is set when the slot gets a D2 barrier instead.
func (s *Server) trainMembership(ctx context.Context, base mergequeue.Base, slot mergequeue.TrainSlot, e mergequeue.Entry) (runRow *run.Run, verify string, why string) {
	if s.cfg.RunRepo == nil {
		return nil, "", "no run repository is wired"
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, slot.RunID)
	if err != nil || runRow == nil {
		return nil, "", fmt.Sprintf("run %s is unreadable", slot.RunID)
	}
	verify, _, _ = s.resolveVerifyConfig(ctx, runRow, run.StageTypeImplement)
	if verify == "" { // D2 no-verify barrier
		if ts, ok := s.cfg.MergeQueue.(mergequeue.TrainStore); ok {
			if _, err := ts.SetTrainBarrier(ctx, slot.EntryID, mergequeue.BarrierNoVerifyCommand); err != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: set no_verify_command barrier failed",
					slog.String("entry_id", slot.EntryID.String()), slog.String("err", err.Error()))
			}
		}
		return nil, "", "no_verify_command"
	}
	if elig := s.mergeQueueAdmissionEligibilityAt(ctx, runRow, slot.HeadSHA, mergeQueueAnchorFor(e)); !elig.Eligible { // ADR-093 D1 / ADR-112 R2
		return nil, "", "ineligible: " + strings.Join(elig.codes(), ",")
	}
	d, err := s.forgeApprovalFold(ctx, runRow, slot.HeadSHA)
	if err != nil || (d.Declared && d.Result != forgeApprovalApproved) { // R6 approval at Hₖ
		return nil, "", "not approved at " + slot.HeadSHA
	}
	f, scope, repo, ok := s.trainForgeFor(runRow)
	if !ok {
		return nil, "", "no forge is wired for " + runRow.Repo
	}
	n := parsePRNumberFromURL(runRow.PullRequestURL)
	if n <= 0 {
		return nil, "", "the run carries no pull request"
	}
	pr, err := f.GetPullRequest(ctx, scope, repo, n)
	if err != nil || pr == nil {
		return nil, "", "the pull request is unreadable"
	}
	if pr.HeadSHA != slot.HeadSHA || pr.BaseRef != base.BaseRef { // PR head/base currency
		return nil, "", fmt.Sprintf("the pull request is at %s on %s", pr.HeadSHA, pr.BaseRef)
	}
	if pr.HeadRepoFullName == "" || !strings.EqualFold(pr.HeadRepoFullName, runRow.Repo) { // fork / unreadable head-repository exclusion
		return nil, "", "the pull request head is not in the base repository"
	}
	return runRow, verify, ""
}

// buildTrainCandidates builds the missing candidates of base's derived train
// up to depth, in position order, stopping at the first slot it cannot
// build (membership, an unbuilt predecessor, a store refusal or a forge
// failure). It never holds the base lock across a forge call.
func (s *Server) buildTrainCandidates(ctx context.Context, base mergequeue.Base, depth int) trainBuildResult {
	var res trainBuildResult
	cs, ok1 := s.cfg.MergeQueue.(mergequeue.CandidateStore)
	ts, ok2 := s.cfg.MergeQueue.(mergequeue.TrainStore)
	if !ok1 || !ok2 || depth < 2 {
		res.Stopped = "no train store"
		return res
	}
	rev, slots, err := ts.TrainOrder(ctx, base)
	if err != nil {
		res.Stopped = "train order unreadable"
		return res
	}
	live, err := cs.Candidates(ctx, base)
	if err != nil {
		res.Stopped = "candidates unreadable"
		return res
	}
	byID := map[uuid.UUID]mergequeue.Candidate{}
	for _, c := range live {
		byID[c.ID] = c
	}
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		res.Stopped = "queue unreadable"
		return res
	}
	entryByID := map[uuid.UUID]mergequeue.Entry{}
	for _, e := range entries {
		entryByID[e.ID] = e
	}
	var prev *mergequeue.Candidate
	for i, slot := range slots {
		if i >= depth {
			break
		}
		if slot.LiveCandidateID != uuid.Nil {
			c, ok := byID[slot.LiveCandidateID]
			if !ok || c.CandidateSHA == "" { // unbuilt predecessor: nothing behind builds
				res.Stopped = "position " + fmt.Sprint(i+1) + " is not built"
				return res
			}
			prev = &c
			continue
		}
		e, ok := entryByID[slot.EntryID]
		if !ok {
			res.Stopped = "entry unreadable"
			return res
		}
		runRow, verify, why := s.trainMembership(ctx, base, slot, e)
		if why != "" { // membership truncates this pump's build
			res.Stopped = why
			return res
		}
		c, stop := s.buildTrainCandidate(ctx, cs, base, runRow, slot, i+1, prev, verify, depth, rev)
		if stop != "" {
			res.Stopped = stop
			return res
		}
		res.Built = append(res.Built, c)
		prev = &c
	}
	return res
}

// buildTrainCandidate builds one candidate C(position) on prev (nil: the base
// tip). It answers the built candidate, or why it stopped.
func (s *Server) buildTrainCandidate(ctx context.Context, cs mergequeue.CandidateStore, base mergequeue.Base, runRow *run.Run,
	slot mergequeue.TrainSlot, position int, prev *mergequeue.Candidate, verify string, depth int, rev int64) (mergequeue.Candidate, string) {
	f, scope, repo, _ := s.trainForgeFor(runRow)
	req := mergequeue.CreateCandidateRequest{Base: base, EntryID: slot.EntryID, Position: position, HeadSHA: slot.HeadSHA,
		VerifyConfig: verify, Depth: depth, TrainRevision: rev}
	if prev != nil {
		req.PredecessorCandidateID, req.PredecessorSHA, req.PredecessorTreeSHA = prev.ID, prev.CandidateSHA, prev.CandidateTreeSHA
	} else {
		tip, found, err := f.GetBranchSHA(ctx, scope, repo, base.BaseRef)
		if err != nil || !found {
			return mergequeue.Candidate{}, "the base tip is unreadable"
		}
		commit, err := f.GetCommit(ctx, scope, repo, tip)
		if err != nil || commit == nil || commit.TreeSHA == "" {
			return mergequeue.Candidate{}, "the base tip's tree is unreadable"
		}
		req.PredecessorSHA, req.PredecessorTreeSHA = tip, commit.TreeSHA
	}
	c, err := cs.CreateCandidate(ctx, req)
	if err != nil { // a standing window, occupancy, stale revision or full train creates nothing
		return mergequeue.Candidate{}, "create refused: " + err.Error()
	}
	branch := trainCandidateBranch(base, c.ID)
	fail := func(cause mergequeue.InvalidationCause, why string) (mergequeue.Candidate, string) {
		if _, err := cs.InvalidateCandidate(ctx, c.Ref(), cause); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: invalidate failed build",
				slog.String("candidate_id", c.ID.String()), slog.String("err", err.Error()))
		}
		return mergequeue.Candidate{}, why
	}
	if err := f.CreateRef(ctx, scope, repo, branch, req.PredecessorSHA); err != nil {
		return fail(mergequeue.CauseBuildStale, "create ref failed")
	}
	sha, err := f.MergeBranch(ctx, scope, repo, branch, slot.HeadSHA,
		fmt.Sprintf("Merge train candidate %d for %s", position, slot.HeadSHA))
	if errors.Is(err, forge.ErrMergeConflict) {
		if position > 1 { // D6 train-conflict hold past position 1
			if _, herr := cs.HoldForConflict(ctx, c.Ref()); herr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: conflict hold failed",
					slog.String("candidate_id", c.ID.String()), slog.String("err", herr.Error()))
			}
			return mergequeue.Candidate{}, "merge conflict held"
		}
		return fail(mergequeue.CauseMergeConflict, "merge conflict at position 1")
	}
	if err != nil || sha == "" { // a build error or a 204 (nothing merged) is never built
		return fail(mergequeue.CauseBuildStale, "merge produced no candidate commit")
	}
	commit, err := f.GetCommit(ctx, scope, repo, sha)
	if err != nil || commit == nil || commit.TreeSHA == "" ||
		!slices.Equal(commit.Parents, []string{req.PredecessorSHA, slot.HeadSHA}) { // exact-parent check
		return fail(mergequeue.CauseBuildStale, "candidate commit parents are not [C(k-1), H(k)]")
	}
	built, err := cs.MarkBuilt(ctx, c.Ref(), sha, commit.TreeSHA)
	if err != nil { // a window that opened meanwhile invalidated it (operator_window) through the hook
		return mergequeue.Candidate{}, "mark built refused: " + err.Error()
	}
	s.appendTrainCandidateBuilt(ctx, base, built)
	return built, ""
}

// trainCandidateBuiltPayload is merge_queue_candidate_built's payload: OWN-RUN
// fields only (S7, ADR-106) — never Cₖ₋₁, Cₖ or another run's id or head.
func trainCandidateBuiltPayload(base mergequeue.Base, c mergequeue.Candidate) map[string]any {
	return map[string]any{
		"candidate_id": c.ID.String(), "run_id": c.RunID.String(), "position": c.Position,
		"head_sha": c.HeadSHA, "base_ref": base.BaseRef, "train_revision": c.TrainRevision,
	}
}

// appendTrainCandidateBuilt records the build on the entry's own run chain
// (best effort, logged).
func (s *Server) appendTrainCandidateBuilt(ctx context.Context, base mergequeue.Base, c mergequeue.Candidate) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, err := json.Marshal(trainCandidateBuiltPayload(base, c))
	if err != nil {
		return
	}
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{RunID: c.RunID, Timestamp: time.Now().UTC(),
		Category: mergeQueueCandidateBuiltCategory, ActorKind: &kind, ActorSubject: &subject, Payload: payload}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: append candidate_built failed",
			slog.String("candidate_id", c.ID.String()), slog.String("err", err.Error()))
	}
}
