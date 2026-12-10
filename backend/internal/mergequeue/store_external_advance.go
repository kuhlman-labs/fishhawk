package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ExternalAdvanceStore is the ADR-152 D4 external-advance capability, as
// amended by ADR-156 D5 (#5721): the merge_queue_external_advances record
// (0129), its replay pre-check, its newest-first read, and the two pre-scan
// reads the server's push observer runs before any forge call (README.md §
// "External advances"). Callers reach it through a type assertion, so a store
// without it (every fake) is unchanged.
type ExternalAdvanceStore interface {
	// RecordExternalAdvance writes one record and runs Record before COMMIT;
	// a replay of the same (account, repo, base, tip) writes nothing.
	RecordExternalAdvance(ctx context.Context, req ExternalAdvanceRequest) (ExternalAdvance, bool, error)
	// ExternalAdvanceRecorded is the replay pre-check.
	ExternalAdvanceRecorded(ctx context.Context, base Base, tip string) (bool, error)
	// ExternalAdvancesForBase lists base's records, newest first.
	ExternalAdvancesForBase(ctx context.Context, base Base, limit int) ([]ExternalAdvance, error)
	// OwnedBasesForRef lists every account's base on (repo, baseRef) the
	// queue owns.
	OwnedBasesForRef(ctx context.Context, repo, baseRef string) ([]Base, error)
	// MergeWindowsForAdvance lists every account's IN-EFFECT window on
	// (repo, baseRef) that an advance to tip falls under.
	MergeWindowsForAdvance(ctx context.Context, repo, baseRef, tip string) ([]MergeWindow, error)
	// ExternalAdvanceDispatchWithin reports whether base carries a Fishhawk
	// dispatch claim a PR-less advance could be the landing of: a claim of a
	// run with a queue entry on base, claimed within the look-back, or of a
	// run still occupying base.
	ExternalAdvanceDispatchWithin(ctx context.Context, base Base, within time.Duration) (bool, error)
	// Pool is the store's pool, compared with the audit repository's pool so
	// a Record callback's in-transaction append lands on the same database
	// (ADR-156 X8b).
	Pool() *pgxpool.Pool
}

var _ ExternalAdvanceStore = (*PostgresStore)(nil)

// Attribution is who an external advance is attributed to (ADR-152 D4).
type Attribution string

// The three attributions. Unknown is never external: unreadable evidence
// stays unknown.
const (
	AttributionFishhawk Attribution = "fishhawk"
	AttributionExternal Attribution = "external"
	AttributionUnknown  Attribution = "unknown"
)

// AttributionBasis is the closed server vocabulary naming the evidence an
// attribution rests on. Each basis belongs to exactly ONE attribution
// (externalAdvanceBasisAttribution); the store refuses any other pairing.
type AttributionBasis string

// The attribution bases, grouped by the attribution each belongs to.
const (
	// fishhawk: a Fishhawk dispatch exists for the pull request.
	BasisQueueClaimOtherHead      AttributionBasis = "queue_claim_other_head"
	BasisQueueClaimDispatchFailed AttributionBasis = "queue_claim_dispatch_failed"
	BasisDispatchClaim            AttributionBasis = "dispatch_claim"
	BasisDispatchSettled          AttributionBasis = "dispatch_settled"
	// external: no Fishhawk evidence; the forge names the actor.
	BasisMergedBy   AttributionBasis = "merged_by"
	BasisPushSender AttributionBasis = "push_sender"
	// unknown: the attribution evidence is missing or unreadable.
	BasisPREvidenceUnreadable AttributionBasis = "pr_evidence_unreadable"
	BasisRunsUnreadable       AttributionBasis = "runs_unreadable"
	BasisClaimUnreadable      AttributionBasis = "claim_unreadable"
	BasisSettledUnreadable    AttributionBasis = "settled_unreadable"
	BasisEvidenceTimeout      AttributionBasis = "evidence_timeout"
	BasisNoActor              AttributionBasis = "no_actor"
	// BasisPRAssociationMissing: no pull request is confirmed for the tip
	// while a Fishhawk dispatch claim stands on the base within the
	// association-lag look-back, so the advance may be a Fishhawk landing
	// whose commit->PR association lags (#5721 concern 7625408f).
	BasisPRAssociationMissing AttributionBasis = "pr_association_missing"
)

// externalAdvanceBasisAttribution maps each basis to the one attribution it
// supports.
var externalAdvanceBasisAttribution = map[AttributionBasis]Attribution{
	BasisQueueClaimOtherHead:      AttributionFishhawk,
	BasisQueueClaimDispatchFailed: AttributionFishhawk,
	BasisDispatchClaim:            AttributionFishhawk,
	BasisDispatchSettled:          AttributionFishhawk,
	BasisMergedBy:                 AttributionExternal,
	BasisPushSender:               AttributionExternal,
	BasisPREvidenceUnreadable:     AttributionUnknown,
	BasisRunsUnreadable:           AttributionUnknown,
	BasisClaimUnreadable:          AttributionUnknown,
	BasisSettledUnreadable:        AttributionUnknown,
	BasisEvidenceTimeout:          AttributionUnknown,
	BasisNoActor:                  AttributionUnknown,
	BasisPRAssociationMissing:     AttributionUnknown,
}

// PrescanReadFailure names the ONE pre-scan read that failed while the other
// established the base in scope (approval condition K6): an evidence field,
// never an attribution.
type PrescanReadFailure string

// The two pre-scan reads. "" is none failed.
const (
	PrescanOwnershipReadFailed    PrescanReadFailure = "ownership"
	PrescanMergeWindowsReadFailed PrescanReadFailure = "merge_windows"
)

// MaxExternalAdvanceActorBytes caps merge_queue_external_advances.actor. The
// server stores only a sanitised forge login; this cap is the store's
// backstop.
const MaxExternalAdvanceActorBytes = 256

// MaxExternalAdvancesRead caps one ExternalAdvancesForBase read.
const MaxExternalAdvancesRead = 100

// ErrAttributedRunAccountMismatch is a record whose AttributedRunID names no
// run in the base's account (the store-side second layer of the account
// scope, R3). Nothing is written.
var ErrAttributedRunAccountMismatch = errors.New("mergequeue: attributed run is not in the base's account")

// ErrExternalAdvanceWindowMismatch is a record whose WindowID names no
// window on the record's own base and account. Nothing is written.
var ErrExternalAdvanceWindowMismatch = errors.New("mergequeue: merge window is not on the record's base")

// ExternalAdvance is one merge_queue_external_advances row. AccountID is ""
// for NULL; the optional text fields are "" for NULL and the optional ids nil.
type ExternalAdvance struct {
	ID                uuid.UUID
	AccountID         string
	Repo              string
	BaseRef           string
	ObservedTipSHA    string
	PriorTipSHA       string
	PRNumber          int64
	PRURL             string
	PushedCommitSHA   string
	Actor             string
	Attribution       Attribution
	Basis             AttributionBasis
	AttributedRunID   *uuid.UUID
	WindowID          *uuid.UUID
	PrescanReadFailed PrescanReadFailure
	DeliveryID        string
	ObservedAt        time.Time
}

// Base is the record's base.
func (a ExternalAdvance) Base() Base {
	return Base{AccountID: a.AccountID, Repo: a.Repo, BaseRef: a.BaseRef}
}

// ExternalAdvanceRecordFunc records an external advance INSIDE the
// transaction that inserts it (the server's global-chain audit append,
// through audit.AppendGlobalChainedTx). An error rolls the insert back.
type ExternalAdvanceRecordFunc func(ctx context.Context, tx pgx.Tx, adv ExternalAdvance) error

// ExternalAdvanceRequest is one record to write. Base is the in-scope base
// (its account from the base, never from forge input). A record names a
// pull request (PRNumber > 0) or a pushed commit (PushedCommitSHA), or both.
// Actor is sanitised by the caller and truncated here as a backstop. Record,
// when set, runs before COMMIT on a fresh insert only.
type ExternalAdvanceRequest struct {
	Base              Base
	ObservedTipSHA    string
	PriorTipSHA       string
	PRNumber          int64
	PRURL             string
	PushedCommitSHA   string
	Actor             string
	Attribution       Attribution
	Basis             AttributionBasis
	AttributedRunID   *uuid.UUID
	WindowID          *uuid.UUID
	PrescanReadFailed PrescanReadFailure
	DeliveryID        string
	Record            ExternalAdvanceRecordFunc
}

func (req ExternalAdvanceRequest) validate() error {
	if err := req.Base.validate(); err != nil {
		return err
	}
	want, known := externalAdvanceBasisAttribution[req.Basis]
	switch {
	case req.ObservedTipSHA == "":
		return fmt.Errorf("%w: observed tip sha is required", ErrInvalidRequest)
	case req.PRNumber < 0:
		return fmt.Errorf("%w: pull request number must not be negative", ErrInvalidRequest)
	case req.PRNumber == 0 && req.PushedCommitSHA == "":
		return fmt.Errorf("%w: a record names a pull request or a pushed commit", ErrInvalidRequest)
	case req.PRNumber == 0 && req.PRURL != "":
		return fmt.Errorf("%w: a pull request url needs its number", ErrInvalidRequest)
	case !known:
		return fmt.Errorf("%w: attribution basis %q is not in the vocabulary", ErrInvalidRequest, req.Basis)
	case req.Attribution != want:
		return fmt.Errorf("%w: basis %q supports attribution %q, not %q", ErrInvalidRequest, req.Basis, want, req.Attribution)
	case req.Attribution == AttributionFishhawk && (req.AttributedRunID == nil || *req.AttributedRunID == uuid.Nil):
		return fmt.Errorf("%w: a fishhawk attribution names its run", ErrInvalidRequest)
	case req.Attribution != AttributionFishhawk && req.AttributedRunID != nil:
		return fmt.Errorf("%w: only a fishhawk attribution names a run", ErrInvalidRequest)
	case req.WindowID != nil && (*req.WindowID == uuid.Nil || req.PRNumber == 0):
		return fmt.Errorf("%w: a window id names the window's own merged pull request", ErrInvalidRequest)
	case req.PrescanReadFailed != "" && req.PrescanReadFailed != PrescanOwnershipReadFailed &&
		req.PrescanReadFailed != PrescanMergeWindowsReadFailed:
		return fmt.Errorf("%w: pre-scan read failure %q is not ownership or merge_windows", ErrInvalidRequest, req.PrescanReadFailed)
	case req.PrescanReadFailed == PrescanMergeWindowsReadFailed && req.WindowID != nil:
		return fmt.Errorf("%w: a failed window read cannot name a window", ErrInvalidRequest)
	}
	return nil
}

const externalAdvanceCols = `id, COALESCE(account_id::text, ''), repo, base_ref, observed_tip_sha, COALESCE(prior_tip_sha, ''),
  COALESCE(pr_number, 0), COALESCE(pr_url, ''), COALESCE(pushed_commit_sha, ''), COALESCE(actor, ''), attribution,
  attribution_basis, attributed_run_id, window_id, COALESCE(prescan_read_failed, ''), COALESCE(delivery_id, ''), observed_at`

func scanExternalAdvance(row pgx.Row) (ExternalAdvance, error) {
	var a ExternalAdvance
	err := row.Scan(&a.ID, &a.AccountID, &a.Repo, &a.BaseRef, &a.ObservedTipSHA, &a.PriorTipSHA,
		&a.PRNumber, &a.PRURL, &a.PushedCommitSHA, &a.Actor, &a.Attribution,
		&a.Basis, &a.AttributedRunID, &a.WindowID, &a.PrescanReadFailed, &a.DeliveryID, &a.ObservedAt)
	return a, err
}

// externalAdvanceIdentityWhere matches the record of ($1 account, $2 repo,
// $3 base_ref, $4 observed tip).
const externalAdvanceIdentityWhere = `account_id IS NOT DISTINCT FROM $1 AND repo = $2 AND base_ref = $3 AND observed_tip_sha = $4`

// RecordExternalAdvance writes one record in ONE transaction: it validates,
// refuses an AttributedRunID that names no run in the base's account
// (ErrAttributedRunAccountMismatch) and a WindowID that names no window on
// the base (ErrExternalAdvanceWindowMismatch), then INSERT ... ON CONFLICT DO
// NOTHING on the (account, repo, base, tip) identity. A fresh insert runs
// req.Record before COMMIT (an error rolls the insert back) and answers
// recorded=true; a conflict answers the existing row with recorded=false and
// runs no Record. A refusal writes nothing.
func (s *PostgresStore) RecordExternalAdvance(ctx context.Context, req ExternalAdvanceRequest) (ExternalAdvance, bool, error) {
	if err := req.validate(); err != nil {
		return ExternalAdvance{}, false, err
	}
	b := req.Base
	actor := truncateRunes(req.Actor, MaxExternalAdvanceActorBytes)
	var out ExternalAdvance
	var recorded bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := externalAdvanceScopeTx(ctx, tx, req); err != nil {
			return err
		}
		row := tx.QueryRow(ctx, `INSERT INTO merge_queue_external_advances
  (account_id, repo, base_ref, observed_tip_sha, prior_tip_sha, pr_number, pr_url, pushed_commit_sha, actor,
   attribution, attribution_basis, attributed_run_id, window_id, prescan_read_failed, delivery_id)
VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, 0::bigint), NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''),
  $10, $11, $12, $13, NULLIF($14, ''), NULLIF($15, ''))
ON CONFLICT (COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid), repo, base_ref, observed_tip_sha) DO NOTHING
RETURNING `+externalAdvanceCols,
			acctArg(b.AccountID), b.Repo, b.BaseRef, req.ObservedTipSHA, req.PriorTipSHA, req.PRNumber, req.PRURL,
			req.PushedCommitSHA, actor, string(req.Attribution), string(req.Basis), req.AttributedRunID, req.WindowID,
			string(req.PrescanReadFailed), req.DeliveryID)
		var err error
		out, err = scanExternalAdvance(row)
		if errors.Is(err, pgx.ErrNoRows) { // the identity is already recorded
			out, err = scanExternalAdvance(tx.QueryRow(ctx, `SELECT `+externalAdvanceCols+
				` FROM merge_queue_external_advances WHERE `+externalAdvanceIdentityWhere,
				acctArg(b.AccountID), b.Repo, b.BaseRef, req.ObservedTipSHA))
			if err != nil {
				return fmt.Errorf("mergequeue: read recorded external advance: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("mergequeue: insert external advance: %w", err)
		}
		recorded = true
		if req.Record != nil {
			return req.Record(ctx, tx, out)
		}
		return nil
	})
	if err != nil {
		return ExternalAdvance{}, false, err
	}
	return out, recorded, nil
}

// externalAdvanceScopeTx is the store-side account scope of a record: an
// AttributedRunID must name a run whose account IS NOT DISTINCT FROM the
// base's, and a WindowID a window on the base itself (account, repo and base
// ref). It writes nothing.
func externalAdvanceScopeTx(ctx context.Context, tx pgx.Tx, req ExternalAdvanceRequest) error {
	b := req.Base
	if req.AttributedRunID != nil {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2)`,
			*req.AttributedRunID, acctArg(b.AccountID)).Scan(&ok)
		if err != nil {
			return fmt.Errorf("mergequeue: read attributed run scope: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w: run %s, base %s %s", ErrAttributedRunAccountMismatch, *req.AttributedRunID, b.Repo, b.BaseRef)
		}
	}
	if req.WindowID != nil {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_windows
WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 AND repo = $3 AND base_ref = $4)`,
			*req.WindowID, acctArg(b.AccountID), b.Repo, b.BaseRef).Scan(&ok)
		if err != nil {
			return fmt.Errorf("mergequeue: read merge window scope: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w: window %s, base %s %s", ErrExternalAdvanceWindowMismatch, *req.WindowID, b.Repo, b.BaseRef)
		}
	}
	return nil
}

// ExternalAdvanceRecorded is the replay pre-check: whether base already holds
// the record of an advance to tip.
func (s *PostgresStore) ExternalAdvanceRecorded(ctx context.Context, base Base, tip string) (bool, error) {
	if err := base.validate(); err != nil {
		return false, err
	}
	if tip == "" {
		return false, fmt.Errorf("%w: observed tip sha is required", ErrInvalidRequest)
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_queue_external_advances WHERE `+externalAdvanceIdentityWhere+`)`,
		acctArg(base.AccountID), base.Repo, base.BaseRef, tip).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("mergequeue: read external advance: %w", err)
	}
	return ok, nil
}

// ExternalAdvancesForBase lists base's records newest first (observed_at,
// then id), at most limit (1..MaxExternalAdvancesRead). It never answers nil.
func (s *PostgresStore) ExternalAdvancesForBase(ctx context.Context, base Base, limit int) ([]ExternalAdvance, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > MaxExternalAdvancesRead {
		return nil, fmt.Errorf("%w: limit %d is outside 1..%d", ErrInvalidRequest, limit, MaxExternalAdvancesRead)
	}
	rows, err := s.pool.Query(ctx, `SELECT `+externalAdvanceCols+` FROM merge_queue_external_advances
WHERE repo = $1 AND base_ref = $2 AND account_id IS NOT DISTINCT FROM $3
ORDER BY observed_at DESC, id DESC LIMIT $4`, base.Repo, base.BaseRef, acctArg(base.AccountID), limit)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list external advances: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ExternalAdvance, error) { return scanExternalAdvance(row) })
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan external advances: %w", err)
	}
	return out, nil
}

// OwnedBasesForRef lists every account's base on (repo, baseRef) that the
// queue owns for ADR-152 D4: a live or held entry (a yielded entry is held,
// so it counts) or an unresolved landing reservation on the base's train. A
// base whose only entries are terminal is not owned. One row per account, in
// account order; never nil.
func (s *PostgresStore) OwnedBasesForRef(ctx context.Context, repo, baseRef string) ([]Base, error) {
	if repo == "" || baseRef == "" {
		return nil, fmt.Errorf("%w: repo and base ref are required", ErrInvalidRequest)
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT acct FROM (
  SELECT COALESCE(r.account_id::text, '') AS acct`+entryFrom+`
  WHERE e.repo = $1 AND e.base_ref = $2 AND e.state IN ('live', 'held')
  UNION
  SELECT COALESCE(t.account_id::text, '')
  FROM merge_queue_landing_reservations res JOIN merge_queue_trains t ON t.id = res.train_id
  WHERE t.repo = $1 AND t.base_ref = $2 AND res.resolved_at IS NULL
) owned ORDER BY acct`, repo, baseRef)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list owned bases for ref: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Base, error) {
		b := Base{Repo: repo, BaseRef: baseRef}
		return b, row.Scan(&b.AccountID)
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan owned bases for ref: %w", err)
	}
	return out, nil
}

// MergeWindowsForAdvance lists every account's window on (repo, baseRef) an
// advance to tip falls under, IN EFFECT only (effective_at set): a standing
// window, or a closed one whose merge_commit_sha is tip (the window's own
// pull request merged at this advance). A window that still waits is
// excluded: a merge while it waits is an ordinary outside merge (ADR-156 D5).
// Ordered by account, then opened_at; never nil.
func (s *PostgresStore) MergeWindowsForAdvance(ctx context.Context, repo, baseRef, tip string) ([]MergeWindow, error) {
	if repo == "" || baseRef == "" || tip == "" {
		return nil, fmt.Errorf("%w: repo, base ref and tip are required", ErrInvalidRequest)
	}
	return collectWindows(s.pool.Query(ctx, `SELECT `+windowCols+` FROM merge_windows
WHERE repo = $1 AND base_ref = $2 AND effective_at IS NOT NULL
  AND (closed_at IS NULL OR merge_commit_sha = $3)
ORDER BY COALESCE(account_id::text, ''), opened_at, id`, repo, baseRef, tip))
}

// ExternalAdvanceDispatchWithin is the PR-less advance's positive "not the
// queue" evidence (#5721 concern 7625408f): whether base, account-scoped,
// carries a dispatch claim (either state, any path) of a run that has a queue
// entry on base and claimed at or after the database clock minus within, or
// of a run whose occupancy still stands on base (a standing occupancy is a
// dispatch in flight, so it is not time-bounded). false is the only answer
// that lets the observer record a PR-less advance external.
func (s *PostgresStore) ExternalAdvanceDispatchWithin(ctx context.Context, base Base, within time.Duration) (bool, error) {
	if err := base.validate(); err != nil {
		return false, err
	}
	if within <= 0 {
		return false, fmt.Errorf("%w: the dispatch look-back must be positive", ErrInvalidRequest)
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM merge_dispatch_claims c
  JOIN merge_candidate_queue_entries e ON e.run_id = c.run_id
  JOIN runs r ON r.id = c.run_id
  WHERE e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3
    AND c.claimed_at >= clock_timestamp() - make_interval(secs => $4::float8)
) OR EXISTS (
  SELECT 1 FROM merge_dispatch_claims c
  JOIN merge_base_occupancies o ON o.run_id = c.run_id
  WHERE o.repo = $1 AND o.base_ref = $2 AND o.account_id IS NOT DISTINCT FROM $3
)`, base.Repo, base.BaseRef, acctArg(base.AccountID), within.Seconds()).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("mergequeue: read dispatch claims on base: %w", err)
	}
	return ok, nil
}
