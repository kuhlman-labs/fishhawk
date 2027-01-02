package server

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// watchClearanceLineage pins the subject's partition and each runParentID
// link before taking locks. ids is subject first, root last. Sort a copy for
// lock acquisition. The zero value means the walk could not be proved.
type watchClearanceLineage struct {
	ids             []uuid.UUID
	accountID, repo string
	hotfix          bool
}

type watchClearanceGetRun func(context.Context, uuid.UUID) (*run.Run, error)

// watchClearanceMember admits the exact requested row, including for a
// subject without an account. Under lock, get must read on the seat's tx.
func (l watchClearanceLineage) watchClearanceMember(ctx context.Context, get watchClearanceGetRun, id uuid.UUID) (*run.Run, error) {
	if get == nil || id == uuid.Nil || ctx.Err() != nil {
		return nil, errWatchClearanceReadUnavailable
	}
	r, err := get(ctx, id)
	if err != nil {
		return nil, err
	}
	if r == nil || r.ID != id || r.AccountID != l.accountID || r.Repo != l.repo {
		return nil, errWatchClearanceTxReadOutOfSet
	}
	return r, nil
}

// watchClearancePrepareLineage runs in the scan budget. As in
// resolveCampaignAncestry, only the nearest campaign-linked run determines
// the subject's hotfix exemption. Higher ancestors can still impose holds.
func (s *Server) watchClearancePrepareLineage(ctx context.Context, subject *run.Run) watchClearanceLineage {
	if subject == nil || subject.ID == uuid.Nil || s.cfg.RunRepo == nil || s.cfg.CampaignRepo == nil {
		return watchClearanceLineage{}
	}
	l := watchClearanceLineage{accountID: subject.AccountID, repo: subject.Repo}
	linked := false
	cur := subject
	for {
		if ctx.Err() != nil {
			return watchClearanceLineage{}
		}
		l.ids = append(l.ids, cur.ID)
		if !linked {
			items, err := s.cfg.CampaignRepo.ListCampaignItemsForRun(ctx, cur.ID)
			if err != nil || ctx.Err() != nil {
				return watchClearanceLineage{}
			}
			linked = len(items) > 0
			for _, item := range items {
				if item != nil && item.Expedite != nil && item.Expedite.Kind == campaign.ExpediteKindHotfix {
					l.hotfix = true
				}
			}
		}
		parent := runParentID(cur)
		if parent == nil {
			return l
		}
		if len(l.ids) > maxCampaignAncestorDepth || slices.Contains(l.ids, *parent) {
			return watchClearanceLineage{}
		}
		next, err := l.watchClearanceMember(ctx, s.cfg.RunRepo.GetRun, *parent)
		if err != nil {
			return watchClearanceLineage{}
		}
		cur = next
	}
}

// watchClearanceHoldFold consumes an advisory decision after the caller
// locks the prepared runs. No hold is released here, even when all of its
// targets have merged. No reader can fall back to the pool under lock.
func watchClearanceHoldFold(ctx context.Context, l watchClearanceLineage, get watchClearanceGetRun,
	read watchClearanceTxReader, now time.Time, d watchClearanceDecision,
) watchClearanceDecision {
	if d.Outcome == watchClearanceOutcomeUnknown {
		return d
	}
	unknown := func() watchClearanceDecision {
		d.Outcome, d.Reason = watchClearanceOutcomeUnknown, watchClearanceEvidenceHoldStateUnknown
		if ctx.Err() != nil {
			d.Reason = watchClearanceEvidenceCheckTimeout
		}
		d.Evidence = watchClearanceClosedEvidence(d.Evidence, []string{d.Reason})
		return d
	}
	if len(l.ids) == 0 {
		return unknown()
	}
	held, inherited := false, false
	var satisfied []uuid.UUID
	for i, id := range l.ids {
		row, err := l.watchClearanceMember(ctx, get, id)
		if err != nil {
			return unknown()
		}
		parent := runParentID(row)
		if (parent != nil) != (i+1 < len(l.ids)) || parent != nil && *parent != l.ids[i+1] {
			return unknown()
		}
		read.allowed = map[uuid.UUID]struct{}{id: {}}
		chain, err := readRunDispatchChain(ctx, read, id)
		if err != nil {
			return unknown()
		}
		set := chain.active(now)
		if set == nil {
			continue
		}
		_, payload := runDispatchHoldFromEpisode(id, set, chain.renewals)
		if l.hotfix && payload.Setter != nil && payload.Setter.Kind == dispatchHoldSetterWatch {
			continue
		}
		held = true
		if i != 0 {
			inherited = true
			continue
		}
		// A plain or malformed set still binds. Only this exact active
		// sequence can supply the old targets for the exception below.
		if set.Sequence > 0 && len(payload.UntilMerged) <= untilMergedMaxTargets {
			satisfied, err = l.watchClearanceMergeProof(ctx, get, read, payload.UntilMerged)
			if err != nil {
				return unknown()
			}
		}
	}
	if ctx.Err() != nil {
		return unknown()
	}
	if !held {
		return d
	}
	if !inherited && len(satisfied) > 0 && d.Outcome == watchClearanceOutcomeHoldRecommended {
		for _, id := range d.Targets {
			if !slices.Contains(satisfied, id) {
				if d.Reason != watchClearanceReasonReciprocalHold {
					d.Reason = watchClearanceReasonSatisfiedHoldNewOverlap
				}
				return d
			}
		}
	}
	if d.Outcome != watchClearanceOutcomeHoldWithheld {
		d.Outcome, d.Reason = watchClearanceOutcomeHoldWithheld, watchClearanceReasonAlreadyHeld
	}
	return d
}

// watchClearanceMergeProof returns the locked episode's targets only on
// positive proof for every one. As in evaluateUntilMergedTarget, an observed
// merge wins even for a cancelled run. No terminal state proves a merge.
func (l watchClearanceLineage) watchClearanceMergeProof(ctx context.Context, get watchClearanceGetRun,
	read watchClearanceTxReader, targets []untilMergedTarget,
) ([]uuid.UUID, error) {
	var merged []uuid.UUID
	for _, target := range targets {
		id, err := uuid.Parse(target.RunID)
		if err != nil {
			return nil, err
		}
		if _, err := l.watchClearanceMember(ctx, get, id); err != nil {
			return nil, err
		}
		read.allowed = map[uuid.UUID]struct{}{id: {}}
		for _, category := range audit.MergeEvidenceCategories() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			rows, err := read.ListForRunByCategory(ctx, id, category)
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				merged = append(merged, id)
				break
			}
		}
	}
	if len(merged) != len(targets) {
		return nil, nil
	}
	return merged, nil
}
