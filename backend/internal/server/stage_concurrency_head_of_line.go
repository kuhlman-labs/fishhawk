package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Head-of-line admission (ADR-094 A7, #5683): the host-dispatch marker
// promotes a LIVE merge-queue head's verify pass in its concurrency set,
// behind every waiter already carrying a promotion and ahead of every
// unpromoted waiter (concurrency.PlaceBehindPromoted), so the pass the whole
// base waits on takes the next free slot. It runs through the audited
// promote core (promoteQueuedStageRecorded) under the system actor, after
// the campaign-hotfix auto-promote, and fails open. Contract:
// docs/dispatch.md § "Head-of-line admission".

const (
	// headOfLineAdmitReason is the stage_concurrency_promoted reason.
	headOfLineAdmitReason = "head_of_line"
	// headOfLineAdmitSubject is the promote's actor subject.
	headOfLineAdmitSubject = "system:merge-queue-head-of-line-promote"
)

// headOfLineAdmitPromote acts on every QUEUED answer (any position, 1
// included, so a pass already first is keyed in place) for an implement
// stage whose resolved set includes local-verify:<host> (only a live
// merge-candidate verify pass routes there, resolveStageConcurrency) and
// whose run holds its base's line (a LIVE merge-queue entry) and whose live
// trigger is a depth-1 pass, never a train candidate pass. It promotes at
// most once per queue episode: a status already Promoted (any writer) is
// skipped before the transaction, and the store's ErrAlreadyPromoted stays
// the authority inside it. It returns adm with the post-promote position,
// holders and groups when the promote wrote a key, else adm unchanged.
//
// Fail OPEN on every error (ADR-094 A7 item 4): the stage keeps its FIFO
// standing and the next marker re-POST retries. A queue or status read
// error, ErrNoPlacement and a promote or audit failure (rolled back) log
// WARN; ErrAlreadyPromoted logs at debug.
func (s *Server) headOfLineAdmitPromote(ctx context.Context, stage *run.Stage, groups []concurrency.GroupRequest, host string, adm concurrency.Admission) concurrency.Admission {
	if adm.Admitted || stage.Type != run.StageTypeImplement || s.cfg.Concurrency == nil {
		return adm
	}
	verifyKey := concurrency.VerifyGroupKey(host)
	if !slices.ContainsFunc(groups, func(g concurrency.GroupRequest) bool { return g.Key == verifyKey }) {
		return adm
	}
	log := func(level slog.Level, msg string, err error) {
		s.cfg.Logger.LogAttrs(ctx, level, msg,
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	}
	entry, err := s.mergeCandidateQueueForRun(ctx, stage.RunID)
	if err != nil {
		log(slog.LevelWarn, "host-dispatch: merge-queue entry unreadable; the verify pass keeps its FIFO position", err)
		return adm
	}
	if entry == nil || entry.Entry.State != mergequeue.StateLive {
		return adm
	}
	// A train candidate pass (ADR-150 D3) is never promoted: only the live
	// head's depth-1 pass holds the line (#5648). An unreadable trigger keeps
	// the FIFO position (fail open, item 4).
	if train, terr := s.stageRunsTrainPass(ctx, stage.RunID, stage); terr != nil {
		log(slog.LevelWarn, "host-dispatch: the verify pass's trigger is unreadable; keeping its FIFO position", terr)
		return adm
	} else if train {
		return adm
	}
	statuses, err := s.cfg.Concurrency.StatusForStages(ctx, []uuid.UUID{stage.ID})
	if err != nil {
		log(slog.LevelWarn, "host-dispatch: head-of-line pass status unreadable; keeping its FIFO position", err)
		return adm
	}
	if st, ok := statuses[stage.ID]; !ok || st.State != concurrency.SlotQueued || st.Promoted {
		return adm
	}
	p, _, err := s.promoteQueuedStageRecorded(ctx, stage.ID, headOfLineAdmitReason, audit.ActorSystem, headOfLineAdmitSubject, concurrency.PlaceBehindPromoted)
	switch {
	case errors.Is(err, concurrency.ErrAlreadyPromoted):
		log(slog.LevelDebug, "host-dispatch: head-of-line pass already promoted in this queue episode", err)
		return adm
	case errors.Is(err, concurrency.ErrNoPlacement):
		log(slog.LevelWarn, "host-dispatch: head-of-line pass has no placement behind the promoted waiters; keeping its FIFO position", err)
		return adm
	case err != nil:
		log(slog.LevelWarn, "host-dispatch: head-of-line pass promote failed and rolled back; keeping its FIFO position", err)
		return adm
	}
	if p.Changed {
		adm.Position = p.NewPosition
		adm.Holders = p.Holders
		adm.Groups = withPromotedGroups(adm.Groups, p.Groups)
	}
	return adm
}
