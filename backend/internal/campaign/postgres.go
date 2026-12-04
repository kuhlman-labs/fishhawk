package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	campaigndb "github.com/kuhlman-labs/fishhawk/backend/internal/campaign/db"
)

// postgresRepo is the production Repository implementation. State
// transitions are wrapped in a transaction with SELECT … FOR UPDATE to
// prevent two concurrent transitions from observing the same prior state —
// the same posture as run.postgresRepo.
type postgresRepo struct {
	pool *pgxpool.Pool

	// terminalObserver is the post-commit campaign-terminal hook (#5935);
	// nil when none is installed.
	terminalObserver atomic.Pointer[TerminalCampaignObserver]
}

// Compile-time assertion that the concrete repo carries the campaign-terminal
// observer capability captainrequest.InstallRetirementHooks probes (#5935).
var _ TerminalCampaignObservable = (*postgresRepo)(nil)

// SetCampaignTerminalObserver installs the TerminalCampaignObserver; nil
// clears it.
func (r *postgresRepo) SetCampaignTerminalObserver(obs TerminalCampaignObserver) {
	if obs == nil {
		r.terminalObserver.Store(nil)
		return
	}
	r.terminalObserver.Store(&obs)
}

// notifyCampaignTerminal fires the installed TerminalCampaignObserver for a
// committed campaign in a terminal state. Call it only AFTER the transaction
// committed.
func (r *postgresRepo) notifyCampaignTerminal(ctx context.Context, c *Campaign) {
	if c == nil || !c.State.IsTerminal() {
		return
	}
	if obs := r.terminalObserver.Load(); obs != nil {
		(*obs)(ctx, c)
	}
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository. Caller
// retains ownership of the pool and is responsible for Close.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{pool: pool}
}

// --- Campaign methods ---

func (r *postgresRepo) CreateCampaign(ctx context.Context, p CreateCampaignParams) (*Campaign, error) {
	q := campaigndb.New(r.pool)
	id := uuid.New()
	// GROOMING-CURRENCY GUARD (E54.17 / #2817). A non-nil GroomingGuard routes to
	// the guarded INSERT, which decides currency INSIDE the campaign row's own
	// statement rather than in a check-then-act window ahead of it. A zero-row
	// result — the ONLY way an otherwise-unconditional INSERT returns no row —
	// means a strictly-newer approved grooming run was VISIBLE to the guard's
	// snapshot, so it maps to ErrGroomingOrderSuperseded. Nil (every epic_ref /
	// explicit-items / allow_superseded campaign) keeps the byte-identical
	// unguarded q.CreateCampaign path below.
	if p.GroomingGuard != nil {
		row, err := q.CreateCampaignGuardedByGroomingCurrency(ctx, campaigndb.CreateCampaignGuardedByGroomingCurrencyParams{
			ID:             id,
			Repo:           p.Repo,
			EpicRef:        p.EpicRef,
			State:          string(StatePending),
			PausePolicy:    string(normalizePausePolicy(p.PausePolicy)),
			OperatorAgent:  p.OperatorAgent,
			IdempotencyKey: p.IdempotencyKey,
			WorkingDir:     p.WorkingDir,
			GroomingSource: p.GroomingSource,
			RunnerKind:     p.RunnerKind,
			// The six guard params. AccountID is the domain "" (untenanted) / UUID
			// string; accountIDArg maps "" -> nil (SQL NULL), which the query's
			// `IS NOT DISTINCT FROM $13::uuid` matches only against another
			// untenanted run — the exact-match tenancy sameGroomingTenant enforces.
			SourceRunID:          p.GroomingGuard.SourceRunID,
			SourceRepo:           p.GroomingGuard.Repo,
			SourceWorkflowID:     p.GroomingGuard.WorkflowID,
			SourceAccountID:      accountIDArg(p.GroomingGuard.AccountID),
			SourceInstallationID: p.GroomingGuard.SourceInstallationID,
			SourceCreatedAt:      p.GroomingGuard.SourceCreatedAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrGroomingOrderSuperseded
		}
		if err != nil {
			return nil, fmt.Errorf("create campaign: %w", err)
		}
		return rowToCampaign(row), nil
	}
	row, err := q.CreateCampaign(ctx, campaigndb.CreateCampaignParams{
		ID:      id,
		Repo:    p.Repo,
		EpicRef: p.EpicRef,
		State:   string(StatePending),
		// Normalize a zero policy to the conservative block-the-campaign
		// default so a direct caller that omits PausePolicy never hands the
		// column CHECK an empty string. campaign.Persist normalizes too; this
		// is the defensive last line for any other repository caller.
		PausePolicy: string(normalizePausePolicy(p.PausePolicy)),
		// OperatorAgent is the OPTIONAL campaign-level delegation override
		// (E25.12), stored opaquely. Nil persists as NULL — no override.
		OperatorAgent: p.OperatorAgent,
		// IdempotencyKey is the OPTIONAL create idempotency key (E25.13). Nil
		// persists as NULL — no key; the partial unique index excludes NULLs.
		IdempotencyKey: p.IdempotencyKey,
		// WorkingDir is the OPTIONAL campaign-level checkout binding (E48.87 /
		// #2527). Empty persists as the '' no-binding default.
		WorkingDir: p.WorkingDir,
		// GroomingSource is the OPTIONAL durable provenance of a grooming-order
		// campaign (E54.6 / #2238), written by THIS insert so the campaign row and
		// its provenance are created atomically — there is no window in which a
		// grooming-sourced campaign exists unprovenanced. Nil persists as NULL.
		GroomingSource: p.GroomingSource,
		// RunnerKind is the OPTIONAL campaign-level runner kind (#4485). Empty
		// persists as the '' not-recorded default.
		RunnerKind: p.RunnerKind,
	})
	if err != nil {
		return nil, fmt.Errorf("create campaign: %w", err)
	}
	return rowToCampaign(row), nil
}

func (r *postgresRepo) GetCampaign(ctx context.Context, id uuid.UUID) (*Campaign, error) {
	q := campaigndb.New(r.pool)
	row, err := q.GetCampaign(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get campaign: %w", err)
	}
	return rowToCampaign(row), nil
}

// GetCampaignAccountID satisfies the REQUIRED AccountGetter portion of
// Repository (ADR-057 / #1830, promoted from an optional capability by
// E44.11 / #2074): just the campaign's account_id, "" for an untenanted
// NULL row, ErrNotFound for a missing campaign. Mirrors run's
// GetRunAccountID.
func (r *postgresRepo) GetCampaignAccountID(ctx context.Context, id uuid.UUID) (string, error) {
	q := campaigndb.New(r.pool)
	acct, err := q.GetCampaignAccountID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get campaign account_id: %w", err)
	}
	if acct == nil {
		return "", nil
	}
	return acct.String(), nil
}

func (r *postgresRepo) GetCampaignByIdempotencyKey(ctx context.Context, repo, key string) (*Campaign, error) {
	q := campaigndb.New(r.pool)
	row, err := q.GetCampaignByIdempotencyKey(ctx, campaigndb.GetCampaignByIdempotencyKeyParams{
		Repo:           repo,
		IdempotencyKey: &key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get campaign by idempotency_key: %w", err)
	}
	return rowToCampaign(row), nil
}

func (r *postgresRepo) ListCampaigns(ctx context.Context, f ListCampaignsFilter) ([]*Campaign, error) {
	if f.Limit <= 0 {
		return nil, fmt.Errorf("list campaigns: limit must be > 0")
	}
	if f.Offset < 0 {
		return nil, fmt.Errorf("list campaigns: offset must be >= 0")
	}
	q := campaigndb.New(r.pool)
	rows, err := q.ListCampaigns(ctx, campaigndb.ListCampaignsParams{
		Repo:      f.Repo,
		State:     f.State,
		AccountID: accountIDArg(f.AccountID),
		Lim:       int32(f.Limit),
		Off:       int32(f.Offset),
	})
	if err != nil {
		return nil, fmt.Errorf("list campaigns: %w", err)
	}
	out := make([]*Campaign, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToCampaign(row))
	}
	return out, nil
}

func (r *postgresRepo) TransitionCampaign(ctx context.Context, id uuid.UUID, to State) (*Campaign, error) {
	var result *Campaign
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign: %w", err)
		}
		from := State(current.State)
		if from == to {
			result = rowToCampaign(current)
			return nil
		}
		if !ValidCampaignTransition(from, to) {
			return InvalidTransitionError{Kind: "campaign", From: string(from), To: string(to)}
		}
		updated, err := q.UpdateCampaignState(ctx, campaigndb.UpdateCampaignStateParams{
			ID:    id,
			State: string(to),
		})
		if err != nil {
			return fmt.Errorf("update campaign state: %w", err)
		}
		result = rowToCampaign(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.notifyCampaignTerminal(ctx, result)
	return result, nil
}

// --- Campaign item methods ---

func (r *postgresRepo) CreateCampaignItem(ctx context.Context, p CreateCampaignItemParams) (*Item, error) {
	dependsOn, err := marshalDependsOn(p.DependsOn)
	if err != nil {
		return nil, err
	}
	q := campaigndb.New(r.pool)
	row, err := q.CreateCampaignItem(ctx, campaigndb.CreateCampaignItemParams{
		ID:         uuid.New(),
		CampaignID: p.CampaignID,
		IssueRef:   p.IssueRef,
		DependsOn:  dependsOn,
		State:      string(ItemStatePending),
		// Autonomy tier (#1551 / E32.4), normalized so no write path persists
		// "": an empty or out-of-set tier lands as the built-in medium
		// (ADR-069 decision 4, #5316). The column CHECK still admits '' only for
		// legacy rows.
		Autonomy: normalizeAutonomy(p.Autonomy),
		// Queue position (migration 0074): the item's explicit place in the
		// campaign queue. Written rather than inferred from insertion sequence,
		// which is not an ordering — every item of one campaign shares one
		// transaction timestamp. int -> int32 narrowing is safe: positions are
		// dense indices over one campaign's item slice.
		QueuePosition: int32(p.Position), //nolint:gosec // dense 0-based index over one campaign's items
	})
	if err != nil {
		return nil, fmt.Errorf("create campaign item: %w", err)
	}
	return rowToCampaignItem(row), nil
}

func (r *postgresRepo) GetCampaignItem(ctx context.Context, id uuid.UUID) (*Item, error) {
	q := campaigndb.New(r.pool)
	row, err := q.GetCampaignItem(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get campaign item: %w", err)
	}
	item := rowToCampaignItem(row)
	if err := attachExpedites(ctx, r.pool, []*Item{item}); err != nil {
		return nil, err
	}
	return item, nil
}

func (r *postgresRepo) ListCampaignItemsForCampaign(ctx context.Context, campaignID uuid.UUID) ([]*Item, error) {
	q := campaigndb.New(r.pool)
	rows, err := q.ListCampaignItemsForCampaign(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("list campaign items for campaign: %w", err)
	}
	out := make([]*Item, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToCampaignItem(row))
	}
	if err := attachExpedites(ctx, r.pool, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *postgresRepo) ListCampaignItemsForRun(ctx context.Context, runID uuid.UUID) ([]*Item, error) {
	q := campaigndb.New(r.pool)
	rows, err := q.ListCampaignItemsForRun(ctx, &runID)
	if err != nil {
		return nil, fmt.Errorf("list campaign items for run: %w", err)
	}
	out := make([]*Item, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToCampaignItem(row))
	}
	if err := attachExpedites(ctx, r.pool, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *postgresRepo) SetCampaignItemRun(ctx context.Context, itemID uuid.UUID, runID *uuid.UUID) (*Item, error) {
	q := campaigndb.New(r.pool)
	row, err := q.SetCampaignItemRun(ctx, campaigndb.SetCampaignItemRunParams{
		ID:    itemID,
		RunID: runID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set campaign item run: %w", err)
	}
	return rowToCampaignItem(row), nil
}

// SetCampaignItemAutonomy overwrites the item's autonomy tier (#2355). It is a
// single UPDATE, NOT a state transition — autonomy is routing metadata, not
// lifecycle state — so it takes no FOR UPDATE lock. The input is normalized
// FIRST via normalizeAutonomy, so "" or an out-of-set tier persists as the
// built-in medium (ADR-069 decision 4, #5316) — never "" and never a
// migration-0049 column CHECK violation. pgx.ErrNoRows -> ErrNotFound for a missing item;
// any other error is wrapped. Modelled on SetCampaignItemRun.
func (r *postgresRepo) SetCampaignItemAutonomy(ctx context.Context, id uuid.UUID, autonomy string) (*Item, error) {
	q := campaigndb.New(r.pool)
	row, err := q.SetCampaignItemAutonomy(ctx, campaigndb.SetCampaignItemAutonomyParams{
		ID:       id,
		Autonomy: normalizeAutonomy(autonomy),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set campaign item autonomy: %w", err)
	}
	return rowToCampaignItem(row), nil
}

func (r *postgresRepo) TransitionCampaignItem(ctx context.Context, id uuid.UUID, to ItemState) (*Item, error) {
	var result *Item
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignItemForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		from := ItemState(current.State)
		if from == to {
			result = rowToCampaignItem(current)
			return nil
		}
		if !ValidCampaignItemTransition(from, to) {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(to)}
		}
		updated, err := q.UpdateCampaignItemState(ctx, campaigndb.UpdateCampaignItemStateParams{
			ID:    id,
			State: string(to),
		})
		if err != nil {
			return fmt.Errorf("update campaign item state: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *postgresRepo) PauseCampaignItem(ctx context.Context, id uuid.UUID, reason PauseReason) (*Item, error) {
	payload, err := json.Marshal(reason)
	if err != nil {
		return nil, fmt.Errorf("marshal pause_reason: %w", err)
	}
	var result *Item
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignItemForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		from := ItemState(current.State)
		// Already paused: idempotent no-op preserving the first PauseReason.
		if from == ItemStatePaused {
			result = rowToCampaignItem(current)
			return nil
		}
		if !ValidCampaignItemTransition(from, ItemStatePaused) {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(ItemStatePaused)}
		}
		updated, err := q.SetCampaignItemPause(ctx, campaigndb.SetCampaignItemPauseParams{
			ID:          id,
			PauseReason: payload,
		})
		if err != nil {
			return fmt.Errorf("set campaign item pause: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// RestartCampaignItem resets a restartable item (cancelled, failed, or the
// non-terminal plan-rejected replanning state, #5379) to pending and clears its
// run link, atomically under SELECT … FOR UPDATE. It mirrors
// TransitionCampaignItem/PauseCampaignItem's lock posture but bypasses the
// campaignItemTransitions table on purpose (a restart is an operator reset,
// not a lifecycle transition — see the Repository doc): it enforces its own
// from ∈ {cancelled, failed, replanning} check under the lock, then reuses the
// generated SetCampaignItemRun{nil} + UpdateCampaignItemState{pending}
// queries. Any other from — running/succeeded/pending/blocked/paused — is
// rejected InvalidTransitionError; a missing item is ErrNotFound.
func (r *postgresRepo) RestartCampaignItem(ctx context.Context, id uuid.UUID) (*Item, error) {
	var result *Item
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignItemForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		from := ItemState(current.State)
		// Restart is only defined from a restartable state: terminal
		// cancelled/failed, or replanning (#5379). This guard stands in for the
		// transition table, which refuses every terminal from and deliberately
		// has no replanning → pending edge.
		if from != ItemStateCancelled && from != ItemStateFailed && from != ItemStateReplanning {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(ItemStatePending)}
		}
		// Clear the run link first, then reset the state to pending. Both go
		// through the same tx so the reset is all-or-nothing.
		if _, err := q.SetCampaignItemRun(ctx, campaigndb.SetCampaignItemRunParams{ID: id, RunID: nil}); err != nil {
			return fmt.Errorf("clear campaign item run: %w", err)
		}
		updated, err := q.UpdateCampaignItemState(ctx, campaigndb.UpdateCampaignItemStateParams{
			ID:    id,
			State: string(ItemStatePending),
		})
		if err != nil {
			return fmt.Errorf("reset campaign item state: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ReopenCampaignForItemRestart reopens a terminal-FAILED campaign and resets one
// of its restartable-terminal items in ONE transaction (see the Repository doc
// for the full contract). Lock order is campaign row THEN item row — the
// package-wide order, so no lock cycle — and every guard runs under both locks
// before the first write, so a rejection commits nothing.
//
// Like RestartCampaignItem it deliberately bypasses the transition tables (which
// refuse every terminal `from`, for the campaign as well as the item) and
// enforces its own guards: a missing campaign is ErrCampaignNotFound, a
// non-failed campaign is InvalidTransitionError{Kind:"campaign"}, a missing or
// foreign-owned item is ErrCampaignItemNotFound, and an item outside
// {cancelled, failed} is InvalidTransitionError{Kind:"campaign_item"}.
func (r *postgresRepo) ReopenCampaignForItemRestart(ctx context.Context, campaignID, itemID uuid.UUID) (*Campaign, *Item, error) {
	var (
		outCampaign *Campaign
		outItem     *Item
	)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)

		// 1. Lock and guard the CAMPAIGN row first (the package-wide lock order).
		currentCampaign, err := q.LockCampaignForUpdate(ctx, campaignID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCampaignNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign: %w", err)
		}
		if from := State(currentCampaign.State); from != StateFailed {
			// Only a terminal-FAILED campaign is reopened. A cancelled or
			// succeeded campaign carries an operator/derived VERDICT this verb must
			// not undo; a pending/running/paused one needs no reopen at all.
			return InvalidTransitionError{Kind: "campaign", From: string(from), To: string(StateRunning)}
		}

		// 2. Lock and guard the ITEM row, still inside the same transaction.
		currentItem, err := q.LockCampaignItemForUpdate(ctx, itemID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCampaignItemNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		if currentItem.CampaignID != campaignID {
			// The item exists but belongs to another campaign: from THIS campaign's
			// perspective it does not exist. Reported as an item miss (never as a
			// cross-campaign leak of the other campaign's state).
			return ErrCampaignItemNotFound
		}
		if from := ItemState(currentItem.State); from != ItemStateCancelled && from != ItemStateFailed {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(ItemStatePending)}
		}

		// 3. Both guards passed: apply BOTH mutations. Clearing the run link and
		// resetting the item mirrors RestartCampaignItem; flipping the campaign
		// back to running is what makes the item reachable by the verb again.
		if _, err := q.SetCampaignItemRun(ctx, campaigndb.SetCampaignItemRunParams{ID: itemID, RunID: nil}); err != nil {
			return fmt.Errorf("clear campaign item run: %w", err)
		}
		updatedItem, err := q.UpdateCampaignItemState(ctx, campaigndb.UpdateCampaignItemStateParams{
			ID:    itemID,
			State: string(ItemStatePending),
		})
		if err != nil {
			return fmt.Errorf("reset campaign item state: %w", err)
		}
		updatedCampaign, err := q.UpdateCampaignState(ctx, campaigndb.UpdateCampaignStateParams{
			ID:    campaignID,
			State: string(StateRunning),
		})
		if err != nil {
			return fmt.Errorf("reopen campaign state: %w", err)
		}
		outCampaign = rowToCampaign(updatedCampaign)
		outItem = rowToCampaignItem(updatedItem)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return outCampaign, outItem, nil
}

// SettleCampaignItemOutOfBand settles a restartable-terminal item (cancelled or
// failed) to succeeded WITHOUT clearing its run link, atomically under
// SELECT … FOR UPDATE. It mirrors RestartCampaignItem's lock posture and its
// own-guard bypass of the campaignItemTransitions terminal check (see the
// Repository doc), but differs in two ways: the target is succeeded (not
// pending) and the run link is RETAINED (no SetCampaignItemRun{nil}) so the dead
// run stays as provenance for the out-of-band delivery. Any `from` other than
// {cancelled, failed} — running/succeeded/pending/blocked/paused — is rejected
// InvalidTransitionError; a missing item is ErrNotFound.
func (r *postgresRepo) SettleCampaignItemOutOfBand(ctx context.Context, id uuid.UUID) (*Item, error) {
	var result *Item
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignItemForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		from := ItemState(current.State)
		// Out-of-band settle is only defined from a restartable terminal state.
		// This guard stands in for the transition table, which refuses every
		// terminal from.
		if from != ItemStateCancelled && from != ItemStateFailed {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(ItemStateSucceeded)}
		}
		// Settle to succeeded, RETAINING the run link (unlike RestartCampaignItem,
		// which clears it): the dead run is preserved as provenance. State and the
		// resolved_by marker land in ONE statement (#3563) so there is no window
		// in which the settled item lacks its provenance.
		updated, err := q.SettleCampaignItemForClosedIssue(ctx, campaigndb.SettleCampaignItemForClosedIssueParams{
			ID:         id,
			State:      string(ItemStateSucceeded),
			ResolvedBy: normalizeResolvedBy(ResolvedByIssueClosed),
		})
		if err != nil {
			return fmt.Errorf("settle campaign item state: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// SettleCampaignItemForClosedIssue settles a NOT-YET-RUN item (pending or
// blocked) or a plan-rejected replanning item (#5379) off a CLOSED issue,
// stamping the resolved_by provenance marker ATOMICALLY with the state write,
// under SELECT … FOR UPDATE (see the Repository doc for the full contract). It
// never touches the run link, so a replanning item keeps its rejected run as
// provenance.
//
// `to` is the classifier's target: succeeded for a closed-as-completed issue,
// cancelled for a not_planned/duplicate closure. Both edges are already
// admitted by campaignItemTransitions, so this is NOT a guard bypass like
// RestartCampaignItem / SettleCampaignItemOutOfBand — it exists for the ATOMIC
// marker write, which UpdateCampaignItemState cannot do. Any `from` other than
// {pending, blocked, replanning}, or any `to` other than {succeeded,
// cancelled}, is
// rejected InvalidTransitionError{Kind:"campaign_item"}; a missing item is
// ErrNotFound.
//
// The marker is ALWAYS ResolvedByIssueClosed (normalized, so an out-of-set
// value can never trip the migration-0085 CHECK): a caller reaching this method
// is by construction the issue-closed settle.
func (r *postgresRepo) SettleCampaignItemForClosedIssue(ctx context.Context, id uuid.UUID, to ItemState) (*Item, error) {
	var result *Item
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		current, err := q.LockCampaignItemForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		from := ItemState(current.State)
		// The issue-closed settle is only defined from a not-yet-run state, or a
		// replanning item whose rejected run is no longer live (#5379), onto a
		// terminal delivery/abandonment outcome. Anything else — a running item
		// (pass 1's), an already-settled one, a paused one, or a `to` outside the
		// two outcomes — is refused rather than silently coerced.
		if from != ItemStatePending && from != ItemStateBlocked && from != ItemStateReplanning {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(to)}
		}
		if to != ItemStateSucceeded && to != ItemStateCancelled {
			return InvalidTransitionError{Kind: "campaign_item", From: string(from), To: string(to)}
		}
		updated, err := q.SettleCampaignItemForClosedIssue(ctx, campaigndb.SettleCampaignItemForClosedIssueParams{
			ID:         id,
			State:      string(to),
			ResolvedBy: normalizeResolvedBy(ResolvedByIssueClosed),
		})
		if err != nil {
			return fmt.Errorf("settle campaign item for closed issue: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AppendCampaignItems inserts new items and applies add-only depends_on
// additions in ONE transaction (see the Repository doc for the contract). Lock
// order is the package-wide one — campaign row, then the dispatch-hold row (an
// expedited append asking for a hold), then item rows — and every guard runs
// under the campaign lock before the first write, so a refusal commits
// nothing. An expedited item's expedite row and hold are written in the same
// transaction. p.Record runs last, still inside it, so an unrecordable append
// rolls back whole.
func (r *postgresRepo) AppendCampaignItems(ctx context.Context, p AppendCampaignItemsParams) (*AppendOutcome, error) {
	var out *AppendOutcome
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)

		// 1. Lock and guard the CAMPAIGN row first (the package-wide order).
		current, err := q.LockCampaignForUpdate(ctx, p.CampaignID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCampaignNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign: %w", err)
		}
		if st := State(current.State); st.IsTerminal() {
			return InvalidTransitionError{Kind: "campaign", From: string(st), To: "append"}
		}

		// 2. Re-read the members inside the transaction and re-run every guard
		// under the lock, so a pre-lock check cannot be raced by a concurrent
		// append (which takes the same campaign lock first).
		rows, err := q.ListCampaignItemsForCampaign(ctx, p.CampaignID)
		if err != nil {
			return fmt.Errorf("list campaign items: %w", err)
		}
		existing := make([]*Item, 0, len(rows))
		maxPos := -1
		for _, row := range rows {
			it := rowToCampaignItem(row)
			existing = append(existing, it)
			if it.Position > maxPos {
				maxPos = it.Position
			}
		}
		if err := ValidateAppend(existing, p); err != nil {
			return err
		}
		// 2b. An expedited append asking for a dispatch hold is refused while
		// the campaign already holds one, before the first write. The campaign
		// lock above serializes every hold writer; the hold row is locked
		// second (the package order).
		if p.Expedite != nil && p.Expedite.Hold != nil {
			held, err := lockDispatchHold(ctx, tx, p.CampaignID)
			if err != nil {
				return err
			}
			if held != nil {
				return fmt.Errorf("%w: hotfix item %s holds it until %s",
					ErrDispatchHoldActive, held.HotfixItemID, held.ExpiresAt.UTC().Format(time.RFC3339))
			}
		}

		// 3. Additions, in queue order for a deterministic outcome. Each item
		// row is locked AFTER the campaign row; a started item is skipped and
		// reported, never written. An addition naming one of the item's
		// RECORDED dropped edges (#4512) is filtered out under the lock, so an
		// operator drop that committed after the caller's own pre-filter read
		// is still never re-added; an empty remainder writes nothing.
		outcome := AppendOutcome{Campaign: rowToCampaign(current)}
		for _, it := range existing {
			add, ok := p.AddDependencies[it.ID]
			if !ok {
				continue
			}
			locked, err := q.LockCampaignItemForUpdate(ctx, it.ID)
			if err != nil {
				return fmt.Errorf("lock campaign item: %w", err)
			}
			item := rowToCampaignItem(locked)
			if (item.State != ItemStatePending && item.State != ItemStateBlocked) || item.RunID != nil {
				outcome.SkippedStarted = append(outcome.SkippedStarted, item.IssueRef)
				continue
			}
			dropped, err := droppedRefsForItem(ctx, tx, item.ID)
			if err != nil {
				return err
			}
			add = FilterDroppedAdditions(add, dropped)
			merged := MergeDependsOn(item.DependsOn, add)
			if len(merged) == len(item.DependsOn) {
				continue // the union adds nothing: no write
			}
			deps, err := marshalDependsOn(merged)
			if err != nil {
				return err
			}
			if _, err := q.SetCampaignItemDependsOn(ctx, campaigndb.SetCampaignItemDependsOnParams{ID: item.ID, DependsOn: deps}); err != nil {
				return fmt.Errorf("set campaign item depends_on: %w", err)
			}
			outcome.Added = append(outcome.Added, AppliedAddition{
				ItemID:   item.ID,
				IssueRef: item.IssueRef,
				Refs:     merged[len(item.DependsOn):],
			})
		}

		// 4. New items queue after every existing item, in request order. An
		// expedited item (exactly one, ValidateExpedite) heads the queue
		// instead, at min(existing)-1, and gets its campaign_item_expedites row.
		for i, ni := range p.NewItems {
			deps, err := marshalDependsOn(ni.DependsOn)
			if err != nil {
				return err
			}
			pos := maxPos + 1 + i
			if p.Expedite != nil {
				pos = ExpeditedHeadPosition(existing)
			}
			row, err := q.CreateCampaignItem(ctx, campaigndb.CreateCampaignItemParams{
				ID:            uuid.New(),
				CampaignID:    p.CampaignID,
				IssueRef:      ni.IssueRef,
				DependsOn:     deps,
				State:         string(ItemStatePending),
				Autonomy:      normalizeAutonomy(ni.Autonomy),
				QueuePosition: int32(pos), //nolint:gosec // an index over one campaign's items, offset by at most the expedited heads
			})
			if err != nil {
				return fmt.Errorf("create campaign item: %w", err)
			}
			item := rowToCampaignItem(row)
			if p.Expedite != nil {
				if item.Expedite, err = insertExpedite(ctx, tx, item.ID, p.CampaignID, *p.Expedite); err != nil {
					return err
				}
			}
			outcome.Created = append(outcome.Created, item)
		}

		// 4b. The dispatch hold names the expedited item, stamped with the
		// caller's clock.
		if p.Expedite != nil && p.Expedite.Hold != nil {
			hold, err := insertDispatchHold(ctx, tx, p.CampaignID, outcome.Created[0].ID, p.Expedite.Hold.HeldAt, p.Expedite.Hold.ExpiresAt)
			if err != nil {
				return err
			}
			outcome.Hold = hold
		}

		// 5. Record before commit: an error here rolls every write above back.
		if p.Record != nil {
			if err := p.Record(ctx, outcome); err != nil {
				return fmt.Errorf("%w: %w", ErrAppendUnrecorded, err)
			}
		}
		out = &outcome
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// --- Conversions between DB and domain types ---

// marshalDependsOn renders the depends_on edge slice as a JSONB array. A nil
// or empty slice marshals to `[]` (never `null`) so the column always holds
// a well-formed array, matching the migration's DEFAULT '[]'.
func marshalDependsOn(deps []string) ([]byte, error) {
	if len(deps) == 0 {
		return []byte("[]"), nil
	}
	b, err := json.Marshal(deps)
	if err != nil {
		return nil, fmt.Errorf("marshal depends_on: %w", err)
	}
	return b, nil
}

// accountIDArg maps a ListCampaignsFilter.AccountID (empty = no constraint,
// else an account UUID string) to the nullable *uuid.UUID the sqlc filter
// takes (ADR-057 / #1830). A malformed non-empty value maps to nil (no
// constraint) rather than erroring — the handler validates the account
// source (the caller's resolved Identity.AccountID), so this is defensive.
// Same shape as run's accountIDArg (unexported there, so mirrored here).
func accountIDArg(s string) *uuid.UUID {
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

func rowToCampaign(c campaigndb.Campaign) *Campaign {
	out := &Campaign{
		ID:          c.ID,
		Repo:        c.Repo,
		EpicRef:     c.EpicRef,
		State:       State(c.State),
		PausePolicy: PausePolicy(c.PausePolicy),
		// The campaign-level checkout binding (E48.87 / #2527), read straight
		// back from the NOT NULL column. Empty is the no-binding default. This
		// ONE mapper covers every campaign read path (get / by-idempotency-key /
		// list / lock-for-update / state-update), so the binding is visible
		// wherever a campaign row is.
		WorkingDir: c.WorkingDir,
		CreatedAt:  c.CreatedAt.Time,
		UpdatedAt:  c.UpdatedAt.Time,
	}
	// JSONB → raw []byte passthrough. A NULL/empty column yields nil (no
	// override) rather than an empty slice, so the unchanged-behavior path is
	// nil-clean — same len()>0 tolerance posture as the pause_reason carrier.
	if len(c.OperatorAgent) > 0 {
		out.OperatorAgent = c.OperatorAgent
	}
	// Nullable idempotency_key: a *string passthrough. NULL yields nil (no
	// key) — the unchanged-behavior default.
	out.IdempotencyKey = c.IdempotencyKey
	// JSONB → raw []byte passthrough, same posture as OperatorAgent above: a
	// NULL/empty column yields nil (NOT grooming-sourced) rather than an empty
	// slice. This ONE mapper covers every campaign read path, so the durable
	// provenance is visible wherever a campaign row is — including long after
	// the create response is gone, which is the whole point of persisting it.
	if len(c.GroomingSource) > 0 {
		out.GroomingSource = c.GroomingSource
	}
	// The campaign-level runner kind (#4485), read straight back from the NOT
	// NULL column through this ONE mapper, so it is visible on every campaign
	// read path. Empty is the not-recorded default.
	out.RunnerKind = c.RunnerKind
	return out
}

func rowToCampaignItem(i campaigndb.CampaignItem) *Item {
	out := &Item{
		ID:         i.ID,
		CampaignID: i.CampaignID,
		IssueRef:   i.IssueRef,
		RunID:      i.RunID,
		State:      ItemState(i.State),
		// Autonomy tier read straight back from the column (#1551 / E32.4).
		// Empty is the unknown/default tier.
		Autonomy: i.Autonomy,
		// Queue position read straight back from the NOT NULL column
		// (migration 0074). Every pre-0074 row carries the DEFAULT 0.
		Position: int(i.QueuePosition),
		// Resolution provenance read straight back from the NOT NULL column
		// (migration 0085 / #3563). Every pre-0085 row carries the DEFAULT ''.
		ResolvedBy: i.ResolvedBy,
		CreatedAt:  i.CreatedAt.Time,
		UpdatedAt:  i.UpdatedAt.Time,
	}
	// JSONB → []string. An empty/NULL payload yields a nil slice (no
	// dependencies). Tolerate a malformed blob by dropping it rather than
	// failing the read — the column is written through json.Marshal so this
	// should never trigger in practice; mirrors run.rowToRun's tolerance
	// posture on its JSONB columns.
	if len(i.DependsOn) > 0 {
		var deps []string
		if err := json.Unmarshal(i.DependsOn, &deps); err == nil {
			out.DependsOn = deps
		}
	}
	// JSONB → *PauseReason. NULL/empty yields nil (item never paused). A
	// malformed blob is dropped to nil rather than failing the read, same
	// tolerance posture as depends_on above.
	if len(i.PauseReason) > 0 {
		var pr PauseReason
		if err := json.Unmarshal(i.PauseReason, &pr); err == nil {
			out.PauseReason = &pr
		}
	}
	return out
}

// --- Item start claims (#5266) ---
//
// campaign_item_start_claims (migration 0119) is a hand-written-pgx child
// table of campaign_items, on the migration 0106 precedent: new
// campaign_items columns would change every sqlc SELECT * / RETURNING * scan
// of that table, so no sqlc query is added (the plan gate ratified this; a
// later need for one goes through a scope amendment). Every claim write takes
// the campaign_items row lock FIRST (LockCampaignItemForUpdate), then the
// claim row — the package lock order.

const startClaimColumns = `item_id, claim_id, starter, claimed_at, expires_at`

func scanStartClaim(row pgx.Row) (*StartClaim, error) {
	var c StartClaim
	if err := row.Scan(&c.ItemID, &c.ClaimID, &c.Starter, &c.ClaimedAt, &c.ExpiresAt); err != nil {
		return nil, err
	}
	return &c, nil
}

// heldStartClaim reads the item's claim row, or (nil, nil) when it has none.
// Callers hold the item row lock, so the read cannot race a claim write.
func heldStartClaim(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (*StartClaim, error) {
	c, err := scanStartClaim(tx.QueryRow(ctx,
		`SELECT `+startClaimColumns+` FROM campaign_item_start_claims WHERE item_id = $1`, itemID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read campaign item start claim: %w", err)
	}
	return c, nil
}

func validStarter(s string) bool {
	return s == StarterOperator || s == StarterCampaignDriver
}

func (r *postgresRepo) ClaimCampaignItemStart(ctx context.Context, p ClaimCampaignItemStartParams) (*StartClaim, error) {
	if !validStarter(p.Starter) {
		return nil, fmt.Errorf("%w: starter %q is not %q or %q", ErrStartClaimInvalid, p.Starter, StarterOperator, StarterCampaignDriver)
	}
	if p.Clock == nil {
		return nil, fmt.Errorf("%w: nil clock", ErrStartClaimInvalid)
	}
	var result *StartClaim
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		item, err := q.LockCampaignItemForUpdate(ctx, p.ItemID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		// X4: the clock is read only once the item lock is held, so a lock
		// wait never eats into the claim's TTL.
		now := p.Clock()
		if now.IsZero() {
			return fmt.Errorf("%w: zero clock reading", ErrStartClaimInvalid)
		}
		if item.RunID != nil {
			winner := *item.RunID
			return &ItemStartConflictError{ItemID: p.ItemID, Reason: StartConflictLinked, WinnerRunID: &winner}
		}
		// Insert, or replace an EXPIRED claim (crash recovery). A live claim
		// fails the WHERE, so no row returns and the holder is reported.
		claim, err := scanStartClaim(tx.QueryRow(ctx,
			`INSERT INTO campaign_item_start_claims (`+startClaimColumns+`)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (item_id) DO UPDATE SET
  claim_id = EXCLUDED.claim_id,
  starter = EXCLUDED.starter,
  claimed_at = EXCLUDED.claimed_at,
  expires_at = EXCLUDED.expires_at
WHERE campaign_item_start_claims.expires_at <= EXCLUDED.claimed_at
RETURNING `+startClaimColumns,
			p.ItemID, uuid.New(), p.Starter, now, now.Add(ItemStartClaimTTL)))
		if errors.Is(err, pgx.ErrNoRows) {
			held, herr := heldStartClaim(ctx, tx, p.ItemID)
			if herr != nil {
				return herr
			}
			return &ItemStartConflictError{ItemID: p.ItemID, Reason: StartConflictClaimed, HeldClaim: held}
		}
		if err != nil {
			return fmt.Errorf("insert campaign item start claim: %w", err)
		}
		result = claim
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *postgresRepo) LinkClaimedCampaignItemRun(ctx context.Context, p LinkClaimedCampaignItemRunParams) (*Item, error) {
	if p.ClaimID == uuid.Nil || p.RunID == uuid.Nil {
		return nil, fmt.Errorf("%w: nil claim or run id", ErrStartClaimInvalid)
	}
	var result *Item
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := campaigndb.New(tx)
		item, err := q.LockCampaignItemForUpdate(ctx, p.ItemID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock campaign item: %w", err)
		}
		consume := func() (bool, error) {
			tag, err := tx.Exec(ctx,
				`DELETE FROM campaign_item_start_claims WHERE item_id = $1 AND claim_id = $2`, p.ItemID, p.ClaimID)
			if err != nil {
				return false, fmt.Errorf("consume campaign item start claim: %w", err)
			}
			return tag.RowsAffected() > 0, nil
		}
		if item.RunID != nil {
			if *item.RunID != p.RunID {
				winner := *item.RunID
				return &ItemStartConflictError{ItemID: p.ItemID, Reason: StartConflictLinked, WinnerRunID: &winner}
			}
			// Idempotent re-link of the same run: drop any claim row left.
			if _, err := consume(); err != nil {
				return err
			}
			result = rowToCampaignItem(item)
			return nil
		}
		consumed, err := consume()
		if err != nil {
			return err
		}
		if !consumed {
			held, herr := heldStartClaim(ctx, tx, p.ItemID)
			if herr != nil {
				return herr
			}
			return &ItemStartConflictError{ItemID: p.ItemID, Reason: StartConflictClaimLost, HeldClaim: held}
		}
		runID := p.RunID
		updated, err := q.SetCampaignItemRun(ctx, campaigndb.SetCampaignItemRunParams{ID: p.ItemID, RunID: &runID})
		if err != nil {
			return fmt.Errorf("set campaign item run: %w", err)
		}
		result = rowToCampaignItem(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *postgresRepo) ReleaseCampaignItemStart(ctx context.Context, itemID, claimID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx,
		`DELETE FROM campaign_item_start_claims WHERE item_id = $1 AND claim_id = $2`, itemID, claimID); err != nil {
		return fmt.Errorf("release campaign item start claim: %w", err)
	}
	return nil
}

// Compile-time check that postgresRepo implements Repository.
var _ Repository = (*postgresRepo)(nil)

// Compile-time check that postgresRepo carries the AccountGetter method set.
// Redundant since Repository embeds AccountGetter (E44.11 / #2074) — retained
// because it documents intent at the definition site and costs nothing.
var _ AccountGetter = (*postgresRepo)(nil)
