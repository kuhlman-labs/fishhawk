package server

// run_dispatch_hold_until_merged.go is the until_merged release condition of
// the operator run dispatch hold (#4762, ADR-151 D2(a)): a set may name runs
// or PR numbers in the held run's repository, the list is resolved and
// validated at set time and recorded on the run_dispatch_hold_set row, and
// the server releases the hold itself (a run_dispatch_hold_cleared row with
// reason until_merged_satisfied, actor system:dispatch-hold) once every named
// target carries merge evidence. The contract is in server/docs/dispatch.md
// § "Release condition: until_merged".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryRunDispatchHoldUntilMergedUnsatisfiable is the guarded, one per
// (set_sequence, target) notice that a named target can no longer merge. It
// is an INTERNAL page-class marker (issuecomment/ping.go projects it).
const CategoryRunDispatchHoldUntilMergedUnsatisfiable = "run_dispatch_hold_until_merged_unsatisfiable"

const (
	// untilMergedMaxTargets bounds the request's until_merged list.
	untilMergedMaxTargets = 10
	// untilMergedPRScanBound bounds the newest-first repository scan a PR
	// number ref resolves through.
	untilMergedPRScanBound = 500
	// untilMergedLineageDepth bounds the ancestor / descendant walk.
	untilMergedLineageDepth = 8
	// untilMergedMaxPasses bounds the resolver's re-derive loop.
	untilMergedMaxPasses = 3
	// untilMergedPageBudget bounds the detached page.
	untilMergedPageBudget = 30 * time.Second

	runDispatchHoldSystemActor           = "system:dispatch-hold"
	runDispatchHoldReasonUntilMerged     = "until_merged_satisfied"
	runDispatchHoldCodeUntilMergedTarget = "until_merged_target_invalid"
)

// Per-target states.
const (
	untilMergedStatePending       = "pending"
	untilMergedStateMerged        = "merged"
	untilMergedStateUnsatisfiable = "unsatisfiable"
	untilMergedStateUnknown       = "unknown"
)

// Set-time refusal reasons and unsatisfiable reasons.
const (
	untilMergedRefuseNotFound      = "not_found"
	untilMergedRefuseNoRunForPR    = "no_run_for_pr_in_repository"
	untilMergedRefuseLineage       = "lineage"
	untilMergedRefuseDecomposition = "decomposition_child"
	untilMergedRefuseAlreadyMerged = "already_merged"
	untilMergedRefuseCannotMerge   = "cannot_merge"

	untilMergedReasonRunCancelled = "run_cancelled"
	untilMergedReasonRunFailed    = "run_failed"
	untilMergedReasonPRClosed     = "pr_closed_without_merge"
)

// untilMergedTarget is one resolved target as recorded on the set row.
type untilMergedTarget struct {
	Ref      string `json:"ref"`
	RunID    string `json:"run_id"`
	PRNumber int    `json:"pr_number,omitempty"`
}

// untilMergedTargetState is one target as the projection reports it.
type untilMergedTargetState struct {
	Ref      string `json:"ref"`
	RunID    string `json:"run_id"`
	PRNumber int    `json:"pr_number,omitempty"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
}

// untilMergedNoticePayload is the notice row's payload.
type untilMergedNoticePayload struct {
	SetSequence    int64  `json:"set_sequence"`
	TargetRunID    string `json:"target_run_id"`
	TargetRef      string `json:"target_ref"`
	TargetPRNumber int    `json:"target_pr_number,omitempty"`
	Reason         string `json:"reason"`
}

// untilMergedRefusal is one per-target set-time refusal.
// run_id names the resolved target run; it is absent on not_found and
// no_run_for_pr_in_repository, so a missing, cross-account and
// other-repository target answer identical details.
type untilMergedRefusal struct {
	Ref    string `json:"ref"`
	RunID  string `json:"run_id,omitempty"`
	Reason string `json:"reason"`
	Remedy string `json:"remedy"`
}

// untilMergedRef is one parsed request ref: a run id or a PR number.
type untilMergedRef struct {
	norm     string
	runID    uuid.UUID
	prNumber int
}

// parseUntilMergedRefs validates the raw until_merged member (present only).
// It returns a 400 message on refusal. null, [] and over-cap lists are
// refused; an empty list is never treated as absent.
func parseUntilMergedRefs(raw json.RawMessage) ([]untilMergedRef, string) {
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, "until_merged must be a non-empty array of run ids or PR numbers; null is refused (omit the field for a plain hold)"
	}
	var refs []string
	if err := json.Unmarshal(raw, &refs); err != nil {
		return nil, "until_merged must be an array of strings: run ids or PR numbers ('#123' or '123')"
	}
	if len(refs) == 0 {
		return nil, "until_merged must not be empty; omit the field for a plain hold"
	}
	if len(refs) > untilMergedMaxTargets {
		return nil, fmt.Sprintf("until_merged names at most %d targets", untilMergedMaxTargets)
	}
	out := make([]untilMergedRef, 0, len(refs))
	for _, ref := range refs {
		parsed, ok := parseUntilMergedRef(ref)
		if !ok {
			return nil, fmt.Sprintf("until_merged entry %q is neither a run id nor a PR number ('#123' or '123')", ref)
		}
		out = append(out, parsed)
	}
	return out, ""
}

func parseUntilMergedRef(ref string) (untilMergedRef, bool) {
	ref = strings.TrimSpace(ref)
	if id, err := uuid.Parse(ref); err == nil {
		return untilMergedRef{norm: id.String(), runID: id}, true
	}
	n, err := strconv.Atoi(strings.TrimPrefix(ref, "#"))
	if err != nil || n <= 0 {
		return untilMergedRef{}, false
	}
	return untilMergedRef{norm: "#" + strconv.Itoa(n), prNumber: n}, true
}

// untilMergedSameScope is the account and repository predicate every
// candidate and target must pass against the held run: the same account (or
// untenanted on both) and the same repository.
func untilMergedSameScope(held, target *run.Run) bool {
	return target.AccountID == held.AccountID && target.Repo == held.Repo
}

// resolveUntilMergedTargets resolves refs against held at set time. A
// refusal list (non-empty) answers 422 until_merged_target_invalid; err is a
// store read failure (500, nothing written).
func (s *Server) resolveUntilMergedTargets(ctx context.Context, held *run.Run, refs []untilMergedRef) ([]untilMergedTarget, []untilMergedRefusal, error) {
	var (
		targets  []untilMergedTarget
		refusals []untilMergedRefusal
		seen     = map[uuid.UUID]bool{}
		merged   int
	)
	var scanned []*run.Run
	for _, ref := range refs {
		var target *run.Run
		if ref.prNumber == 0 {
			got, err := s.cfg.RunRepo.GetRun(ctx, ref.runID)
			if err != nil && !errors.Is(err, run.ErrNotFound) {
				return nil, nil, fmt.Errorf("read target run %s: %w", ref.runID, err)
			}
			if err != nil || !untilMergedSameScope(held, got) {
				refusals = append(refusals, untilMergedRefusal{Ref: ref.norm, Reason: untilMergedRefuseNotFound,
					Remedy: "name a run in this run's repository and account"})
				continue
			}
			target = got
		} else {
			if scanned == nil {
				list, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{Repo: held.Repo, AccountID: held.AccountID, Limit: untilMergedPRScanBound})
				if err != nil {
					return nil, nil, fmt.Errorf("list repository runs: %w", err)
				}
				scanned = append([]*run.Run{}, list...)
			}
			for _, cand := range scanned {
				if cand == nil || cand.PullRequestURL == nil || !untilMergedSameScope(held, cand) {
					continue
				}
				_, _, project, number, ok := classifyPRURL(*cand.PullRequestURL)
				if !ok || number != ref.prNumber || !strings.EqualFold(project, held.Repo) {
					continue
				}
				// The NEWEST carrying run wins, whatever order the store
				// listed in (ListRuns is created_at DESC in Postgres).
				if target == nil || cand.CreatedAt.After(target.CreatedAt) {
					target = cand
				}
			}
			if target == nil {
				refusals = append(refusals, untilMergedRefusal{Ref: ref.norm, Reason: untilMergedRefuseNoRunForPR,
					Remedy: fmt.Sprintf("no Fishhawk run in the newest %d runs of this repository carries that PR; name the run id instead, or clear the hold by hand once the PR merges", untilMergedPRScanBound)})
				continue
			}
		}
		if seen[target.ID] {
			continue
		}
		seen[target.ID] = true
		if lineage, err := s.untilMergedLineage(ctx, held, target); err != nil {
			return nil, nil, err
		} else if lineage {
			refusals = append(refusals, untilMergedRefusal{Ref: ref.norm, RunID: target.ID.String(), Reason: untilMergedRefuseLineage,
				Remedy: "a run cannot wait on itself, its ancestors, its descendants or a sibling slice: the hold would never release"})
			continue
		}
		if target.DecomposedFrom != nil {
			refusals = append(refusals, untilMergedRefusal{Ref: ref.norm, RunID: target.ID.String(), Reason: untilMergedRefuseDecomposition,
				Remedy: "name the parent run " + target.DecomposedFrom.String() + " instead: its consolidated PR carries the merge"})
			continue
		}
		state, reason := s.evaluateUntilMergedTarget(ctx, target.ID)
		switch state {
		case untilMergedStateUnknown:
			return nil, nil, fmt.Errorf("evaluate target run %s: %s", target.ID, reason)
		case untilMergedStateUnsatisfiable:
			refusals = append(refusals, untilMergedRefusal{Ref: ref.norm, RunID: target.ID.String(), Reason: untilMergedRefuseCannotMerge,
				Remedy: "the target can no longer merge (" + reason + "); revive it or name a different target"})
			continue
		case untilMergedStateMerged:
			merged++
		}
		t := untilMergedTarget{Ref: ref.norm, RunID: target.ID.String()}
		if ref.prNumber > 0 {
			t.PRNumber = ref.prNumber
		} else if target.PullRequestURL != nil {
			if _, _, _, n, ok := classifyPRURL(*target.PullRequestURL); ok {
				t.PRNumber = n
			}
		}
		targets = append(targets, t)
	}
	if len(refusals) == 0 && len(targets) > 0 && merged == len(targets) {
		for _, t := range targets {
			refusals = append(refusals, untilMergedRefusal{Ref: t.Ref, RunID: t.RunID, Reason: untilMergedRefuseAlreadyMerged,
				Remedy: "every named target has already merged, so there is nothing to wait for; set a plain hold or name a pending target"})
		}
	}
	return targets, refusals, nil
}

// untilMergedLineage reports whether target is held itself, an ancestor or a
// descendant of held within untilMergedLineageDepth hops, or a sibling slice
// sharing held's DecomposedFrom parent. A missing link stops a walk.
func (s *Server) untilMergedLineage(ctx context.Context, held, target *run.Run) (bool, error) {
	if target.ID == held.ID {
		return true, nil
	}
	if held.DecomposedFrom != nil && target.DecomposedFrom != nil && *held.DecomposedFrom == *target.DecomposedFrom {
		return true, nil
	}
	walk := func(from *run.Run, want uuid.UUID) (bool, error) {
		cur := from
		for hops := 0; hops < untilMergedLineageDepth; hops++ {
			parent := runParentID(cur)
			if parent == nil {
				return false, nil
			}
			if *parent == want {
				return true, nil
			}
			next, err := s.cfg.RunRepo.GetRun(ctx, *parent)
			if errors.Is(err, run.ErrNotFound) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("read lineage run %s: %w", *parent, err)
			}
			cur = next
		}
		return false, nil
	}
	if anc, err := walk(held, target.ID); err != nil || anc {
		return anc, err
	}
	return walk(target, held.ID)
}

// evaluateUntilMergedTarget evaluates one target run: merged first (so a
// cancelled run whose PR merged still counts), then positive unsatisfiable
// evidence, else pending. A read failure is unknown (fail toward held); the
// reason then carries the error text.
func (s *Server) evaluateUntilMergedTarget(ctx context.Context, targetID uuid.UUID) (state, reason string) {
	merged, err := s.runPRObservablyMerged(ctx, targetID)
	if err != nil {
		return untilMergedStateUnknown, err.Error()
	}
	if merged {
		return untilMergedStateMerged, ""
	}
	target, err := s.cfg.RunRepo.GetRun(ctx, targetID)
	if err != nil {
		return untilMergedStateUnknown, err.Error()
	}
	switch target.State {
	case run.StateCancelled:
		return untilMergedStateUnsatisfiable, untilMergedReasonRunCancelled
	case run.StateFailed:
		return untilMergedStateUnsatisfiable, untilMergedReasonRunFailed
	}
	closed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, targetID, CategoryPRClosedWithoutMerge)
	if err != nil {
		return untilMergedStateUnknown, err.Error()
	}
	if lc := latestBySequence(closed); lc != nil {
		revived, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, targetID, CategoryRunRevivedOnReopen)
		if err != nil {
			return untilMergedStateUnknown, err.Error()
		}
		if lr := latestBySequence(revived); lr == nil || lr.Sequence < lc.Sequence {
			return untilMergedStateUnsatisfiable, untilMergedReasonPRClosed
		}
	}
	return untilMergedStatePending, ""
}

// evaluateUntilMerged evaluates every recorded target of an episode. It
// returns the per-target states and whether EVERY target merged.
func (s *Server) evaluateUntilMerged(ctx context.Context, targets []untilMergedTarget) ([]untilMergedTargetState, bool) {
	out := make([]untilMergedTargetState, 0, len(targets))
	all := len(targets) > 0
	for _, t := range targets {
		st := untilMergedTargetState{Ref: t.Ref, RunID: t.RunID, PRNumber: t.PRNumber}
		id, err := uuid.Parse(t.RunID)
		if err != nil {
			st.State = untilMergedStateUnknown
		} else {
			state, reason := s.evaluateUntilMergedTarget(ctx, id)
			st.State = state
			if state == untilMergedStateUnsatisfiable {
				st.Reason = reason
			}
		}
		if st.State != untilMergedStateMerged {
			all = false
		}
		out = append(out, st)
	}
	return out, all
}

// errRunDispatchHoldEpisodeMoved is the guard refusal when the episode the
// caller observed is no longer the active one (ended, or a newer set landed).
var errRunDispatchHoldEpisodeMoved = errors.New("dispatch hold: the observed episode is no longer active")

// errRunDispatchHoldNoticeExists is the notice guard's refusal when the
// (set_sequence, target) notice already exists.
var errRunDispatchHoldNoticeExists = errors.New("dispatch hold: until_merged notice already recorded")

// episodeStillActive is the guard shared by the auto-clear, the notice and the
// manual clear: the run's active episode at now (lapse applied), read under
// the run-row lock, must still be the set row at setSeq.
func episodeStillActive(ctx context.Context, read audit.ChainReader, runID uuid.UUID, setSeq int64, now time.Time) error {
	ep, err := readRunDispatchEpisode(ctx, read, runID, now)
	if err != nil {
		return err
	}
	if ep == nil || ep.Sequence != setSeq {
		return errRunDispatchHoldEpisodeMoved
	}
	return nil
}

// untilMergedNoticeRecorded reports whether a notice for (setSeq, target)
// exists in notices.
func untilMergedNoticeRecorded(notices []*audit.Entry, setSeq int64, targetRunID string) bool {
	for _, n := range notices {
		var p untilMergedNoticePayload
		if n == nil || json.Unmarshal(n.Payload, &p) != nil {
			continue
		}
		if p.SetSequence == setSeq && p.TargetRunID == targetRunID {
			return true
		}
	}
	return false
}

// evaluateOwnUntilMerged runs the write-capable (or, without write, pure)
// evaluation of runID's own episode; see evaluateOwnDispatchHold. A nil
// payload means the run is not itself held. It is the shared per-run
// evaluator of the walk, the verb, the merge sweep and the watch sweep.
func (s *Server) evaluateOwnUntilMerged(ctx context.Context, runID uuid.UUID, write bool) (*runDispatchHoldPayload, error) {
	hold, _, err := s.evaluateOwnDispatchHold(ctx, runID, write)
	return hold, err
}

// evaluateOwnDispatchHold evaluates runID's own episode. Terminal runs are
// NOT skipped (#5714 R6): a lapsed or superseded episode on a finished run
// still owes its release and notice. With write (and a guarded append) it:
//
//   - REPAIRS every supersede whose second append was lost (R9): for EACH set
//     carrying supersedes_watch_set_sequence S where S has no stamped clear
//     (not only the latest set's), it appends {release superseded,
//     superseded_by_set_sequence} for S, guarded on S still having no clear;
//   - RELEASES a lapsed episode: the open set's effective expiry is <= now
//     and no clear ended it, so it appends {release expired}, guarded under
//     the run-row lock on S still being the open set and its effective expiry
//     (renewals re-read) still being <= now, so a racing renewal and the
//     release cannot both commit;
//   - releases a satisfied until_merged episode, and records one notice per
//     newly unsatisfiable target, firing the page DETACHED;
//
// and after each committed release fires the detached hold notices and, for
// a watch-set episode, the bounded-delay evaluation. After any append attempt
// it re-derives (at most untilMergedMaxPasses passes, then the latest read
// state stands as held). Without write it never appends: a lapsed episode
// reads as not held (lapse is by derivation), and a due until_merged release
// reads until_merged_satisfied. protected reports that the run's chain holds
// a watch-protected set row (the walk then retries any owed notice).
func (s *Server) evaluateOwnDispatchHold(ctx context.Context, runID uuid.UUID, write bool) (*runDispatchHoldPayload, bool, error) {
	ga, guarded := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	canWrite := write && guarded
	if write && !guarded {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"dispatch hold: release writes skipped; the audit repository has no atomic guarded append, so the hold stays set",
			slog.String("run_id", runID.String()))
	}
	var (
		last      *runDispatchHoldPayload
		protected bool
		repaired  bool
	)
	for pass := 0; pass < untilMergedMaxPasses; pass++ {
		chain, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
		if err != nil {
			return nil, protected, err
		}
		for _, e := range chain.sets {
			if e != nil && watchProtectedEpisode(e) {
				protected = true
				break
			}
		}
		if canWrite && !repaired {
			repaired = true
			s.repairSupersedeRelease(ctx, ga, runID, chain)
		}
		now := s.nowFunc()
		ep := chain.open()
		if ep == nil {
			return nil, protected, nil
		}
		if episodeLapsed(ep, chain.renewals, now) {
			if !canWrite {
				return nil, protected, nil
			}
			err := s.appendExpiryRelease(ctx, ga, runID, ep)
			switch {
			case err == nil:
				s.afterHoldRelease(ctx, runID, ep)
				continue
			case errors.Is(err, errRunDispatchHoldEpisodeMoved):
				continue // renewed, cleared or superseded under the lock: re-derive
			default:
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"dispatch hold: expiry release failed; the episode reads unheld by derivation and the sweep retries the release",
					slog.String("run_id", runID.String()), slog.String("error", err.Error()))
				return nil, protected, nil
			}
		}
		hold, setP := runDispatchHoldFromEpisode(runID, ep, chain.renewals)
		last = hold
		if len(setP.UntilMerged) == 0 {
			return hold, protected, nil
		}
		states, all := s.evaluateUntilMerged(ctx, setP.UntilMerged)
		hold.UntilMerged = states
		for _, st := range states {
			if st.State == untilMergedStateUnsatisfiable {
				hold.UntilMergedUnsatisfiable = append(hold.UntilMergedUnsatisfiable, st)
			}
		}
		if all {
			if !canWrite {
				hold.UntilMergedSatisfied = true
				return hold, protected, nil
			}
			err := s.appendUntilMergedClear(ctx, ga, runID, ep)
			if err != nil && !errors.Is(err, errRunDispatchHoldEpisodeMoved) {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"dispatch hold: until_merged auto-clear failed; the hold stays set",
					slog.String("run_id", runID.String()), slog.String("error", err.Error()))
				return hold, protected, nil
			}
			if err == nil {
				s.afterHoldRelease(ctx, runID, ep)
			}
			continue // re-derive: the clear committed, or a newer episode raced in
		}
		if !canWrite || len(hold.UntilMergedUnsatisfiable) == 0 {
			return hold, protected, nil
		}
		notices, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldUntilMergedUnsatisfiable)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"dispatch hold: until_merged notice read failed; no notice recorded this pass",
				slog.String("run_id", runID.String()), slog.String("error", err.Error()))
			return hold, protected, nil
		}
		attempted := false
		for _, st := range hold.UntilMergedUnsatisfiable {
			if untilMergedNoticeRecorded(notices, ep.Sequence, st.RunID) {
				continue
			}
			attempted = true
			committed, err := s.appendUntilMergedNotice(ctx, ga, runID, ep.Sequence, st)
			if err != nil && !errors.Is(err, errRunDispatchHoldEpisodeMoved) && !errors.Is(err, errRunDispatchHoldNoticeExists) {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"dispatch hold: until_merged notice append failed",
					slog.String("run_id", runID.String()), slog.String("target_run_id", st.RunID), slog.String("error", err.Error()))
			}
			if committed {
				s.pageUntilMergedDetached(ctx, runID)
			}
		}
		if !attempted {
			return hold, protected, nil
		}
	}
	return last, protected, nil
}

// holdSupersedeOwed is one supersede whose release of the episode it
// superseded is missing: by is the superseding set row.
type holdSupersedeOwed struct {
	superseded, by *audit.Entry
}

// holdSupersedeReleasesOwed returns, in sequence order, EVERY set row of the
// chain that superseded an episode with no stamped clear, not only the latest
// set's: a second supersede can commit over the first before the first's
// release lands (a concurrent request, then a crash), and releasing the
// second episode must not hide the first's missing release (#5714 fbae072f).
// A supersede naming a set the chain does not hold owes nothing (no repair
// could append it).
func holdSupersedeReleasesOwed(sets, clears []*audit.Entry) []holdSupersedeOwed {
	bySeq := make(map[int64]*audit.Entry, len(sets))
	for _, e := range sets {
		if e != nil {
			bySeq[e.Sequence] = e
		}
	}
	stamped := map[int64]bool{}
	for _, c := range clears {
		var p runDispatchHoldAuditPayload
		if decodeHoldPayload(c, &p) && p.ClearsSetSequence > 0 {
			stamped[p.ClearsSetSequence] = true
		}
	}
	var out []holdSupersedeOwed
	for _, e := range sets {
		f, ok := decodeHoldSetFields(e)
		if !ok || f.SupersedesWatchSetSequence <= 0 || stamped[f.SupersedesWatchSetSequence] {
			continue
		}
		if superseded := bySeq[f.SupersedesWatchSetSequence]; superseded != nil {
			out = append(out, holdSupersedeOwed{superseded: superseded, by: e})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].by.Sequence < out[j].by.Sequence })
	return out
}

// repairSupersedeRelease appends the missing {release superseded} clear of
// EVERY episode a set superseded with no release yet (R9), oldest first. Each
// append is guarded on its episode still having no stamped clear, so an
// episode is released at most once. A failure is logged; the next evaluation
// retries.
func (s *Server) repairSupersedeRelease(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, chain runDispatchChain) {
	for _, owed := range holdSupersedeReleasesOwed(chain.sets, chain.clears) {
		err := s.appendSupersedeRelease(ctx, ga, runID, owed.superseded, owed.by.Sequence)
		switch {
		case err == nil:
			s.afterHoldRelease(ctx, runID, owed.superseded)
		case errors.Is(err, errHoldSupersedeRepaired):
		default:
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"dispatch hold: supersede release repair failed; retried on the next evaluation",
				slog.String("run_id", runID.String()), slog.Int64("superseded_set_sequence", owed.superseded.Sequence),
				slog.String("error", err.Error()))
		}
	}
}

// appendExpiryRelease appends the system {release expired} clear of set,
// guarded on set still being the open episode and its effective expiry
// (renewals re-read under the lock) still being at or before now.
func (s *Server) appendExpiryRelease(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, set *audit.Entry) error {
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: dispatchHoldReasonExpired,
		Actor: runDispatchHoldSystemActor, ClearsSetSequence: set.Sequence}
	payload.Release = dispatchHoldReleaseExpired
	payload.ClearedSetterKind = setterOf(set).Kind
	return s.appendHoldSystemRelease(ctx, ga, runID, payload, func(ctx context.Context, read audit.ChainReader) error {
		c, err := readRunDispatchChain(ctx, read, runID)
		if err != nil {
			return err
		}
		open := c.open()
		if open == nil || open.Sequence != set.Sequence || !episodeLapsed(open, c.renewals, s.nowFunc()) {
			return errRunDispatchHoldEpisodeMoved
		}
		return nil
	})
}

// afterHoldRelease fires the post-release triggers of a committed system
// release of set: the hold notices (detached) for a watch-protected episode,
// and the bounded-delay evaluation for a watch-set one.
func (s *Server) afterHoldRelease(ctx context.Context, runID uuid.UUID, set *audit.Entry) {
	if !watchProtectedEpisode(set) {
		return
	}
	s.deliverHoldNoticesDetached(ctx, runID)
	s.triggerHoldDelay(ctx, set)
}

// retryHoldNoticesIfOwed fires a detached delivery when runID's chain owes a
// hold notice that is neither sent nor exhausted and is DUE now (the walk's
// write path): one inside a failed attempt's retry backoff waits for it. A
// read error is logged; the sweep retries.
func (s *Server) retryHoldNoticesIfOwed(ctx context.Context, runID uuid.UUID) {
	chain, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
	if err != nil {
		return
	}
	if len(holdNoticeObligations(chain.sets, chain.clears, chain.renewals)) == 0 {
		return
	}
	notices, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		return
	}
	now := s.nowFunc().UTC()
	if owed, due := holdNoticesOwed(chain.sets, chain.clears, chain.renewals, notices, now); owed && !due.After(now) {
		s.deliverHoldNoticesDetached(ctx, runID)
	}
}

// appendUntilMergedClear appends the system auto-clear stamped for set,
// {release until_merged_satisfied}, guarded on set still being the active
// episode.
func (s *Server) appendUntilMergedClear(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, set *audit.Entry) error {
	payload := runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionClear, Reason: runDispatchHoldReasonUntilMerged,
		Actor: runDispatchHoldSystemActor, ClearsSetSequence: set.Sequence,
	}
	payload.Release = dispatchHoldReleaseUntilMergedSatisfied
	payload.ClearedSetterKind = setterOf(set).Kind
	setSeq := set.Sequence
	return s.appendHoldSystemRelease(ctx, ga, runID, payload, func(ctx context.Context, read audit.ChainReader) error {
		return episodeStillActive(ctx, read, runID, setSeq, s.nowFunc())
	})
}

// appendUntilMergedNotice appends one notice for (setSeq, st), guarded on the
// episode still being active and no such notice existing. committed reports
// a written row.
func (s *Server) appendUntilMergedNotice(ctx context.Context, ga audit.GuardedChainAppender, runID uuid.UUID, setSeq int64, st untilMergedTargetState) (bool, error) {
	raw, err := json.Marshal(untilMergedNoticePayload{
		SetSequence: setSeq, TargetRunID: st.RunID, TargetRef: st.Ref, TargetPRNumber: st.PRNumber, Reason: st.Reason,
	})
	if err != nil {
		return false, err
	}
	kind, subject := audit.ActorSystem, runDispatchHoldSystemActor
	_, err = ga.AppendChainedGuarded(ctx, audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: CategoryRunDispatchHoldUntilMergedUnsatisfiable,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	}, func(ctx context.Context, read audit.ChainReader) error {
		if err := episodeStillActive(ctx, read, runID, setSeq, s.nowFunc()); err != nil {
			return err
		}
		existing, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldUntilMergedUnsatisfiable)
		if err != nil {
			return err
		}
		if untilMergedNoticeRecorded(existing, setSeq, st.RunID) {
			return errRunDispatchHoldNoticeExists
		}
		return nil
	})
	return err == nil, err
}

// pageUntilMergedDetached fires the page for a committed notice on a
// goroutine tracked by bgHoldNotices, never inline on a read or marker path.
func (s *Server) pageUntilMergedDetached(ctx context.Context, heldRunID uuid.UUID) {
	s.bgHoldNotices.Add(1)
	go func() {
		defer s.bgHoldNotices.Done()
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), untilMergedPageBudget)
		defer cancel()
		s.notifyPageClass(pctx, heldRunID, "dispatch_hold_until_merged")
	}()
}
