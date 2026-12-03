package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// MergeWindowStore is the ADR-156 operator merge window capability (#5753):
// the merge_windows record (0127), its lifecycle, its bounds and its reads
// (README.md § "Operator merge window"). Callers reach it through a type
// assertion, so a store without it (every fake) is unchanged.
type MergeWindowStore interface {
	// OpenMergeWindow opens a window on a base, refusing a second standing
	// window (ErrMergeWindowExists) and a pull request that has a run
	// (ErrMergeWindowPRHasRun).
	OpenMergeWindow(ctx context.Context, req OpenWindowRequest) (MergeWindow, error)
	// ReleaseMergeWindow closes a standing window with reason released.
	ReleaseMergeWindow(ctx context.Context, id uuid.UUID, scope Base, actor string, record WindowRecordFunc) (MergeWindow, bool, error)
	// CloseMergeWindow closes a standing window with reason pr_merged or
	// pr_closed.
	CloseMergeWindow(ctx context.Context, id uuid.UUID, reason, mergeCommitSHA string, record WindowRecordFunc) (MergeWindow, bool, error)
	// RecordWindowForgeError and ClearWindowForgeError keep the last failed
	// forge read of the named pull request.
	RecordWindowForgeError(ctx context.Context, id uuid.UUID, msg string) error
	ClearWindowForgeError(ctx context.Context, id uuid.UUID) error
	// TryTakeEffect stamps effective_at when no ADR-156 D4 blocker stands.
	TryTakeEffect(ctx context.Context, id uuid.UUID, record WindowRecordFunc) (TakeEffectResult, error)
	// PageWaitOverdue and ExpireOpenBound evaluate the two bounds on the
	// database clock alone.
	PageWaitOverdue(ctx context.Context, record WindowRecordFunc) ([]MergeWindow, error)
	ExpireOpenBound(ctx context.Context, record WindowRecordFunc) ([]MergeWindow, error)
	// Reads.
	StandingMergeWindows(ctx context.Context) ([]MergeWindow, error)
	MergeWindowForBase(ctx context.Context, base Base) (*MergeWindow, error)
	MergeWindowInEffect(ctx context.Context, base Base) (*MergeWindow, error)
	MergeWindowStands(ctx context.Context, base Base) (*MergeWindow, error)
	BaseOccupancies(ctx context.Context, base Base) ([]BaseOccupancy, error)
	// Pool is the store's pool, compared with the audit repository's pool so
	// a Record callback's in-transaction append lands on the same database
	// (ADR-156 X8b).
	Pool() *pgxpool.Pool
}

var _ MergeWindowStore = (*PostgresStore)(nil)

// WindowRecordFunc records a window transition INSIDE the transaction that
// makes it (the server's global-chain audit append, through
// audit.AppendGlobalChainedTx). An error rolls the transition back.
type WindowRecordFunc func(ctx context.Context, tx pgx.Tx, w MergeWindow) error

// MaxWindowForgeErrorBytes caps merge_windows.last_forge_error. The server
// stores only a sanitised detail; this cap is the store's backstop.
const MaxWindowForgeErrorBytes = 512

// afterTakeEffectBlockerReadHook is a TEST-ONLY seam, nil in production: it
// runs inside TryTakeEffect after the blocker read and before the
// effective_at UPDATE, while the base lock is held. Tests set it and reset it
// with t.Cleanup; a test that sets it must not run in parallel.
var afterTakeEffectBlockerReadHook func()

// OpenWindowRequest opens one window. The server resolves the bounds (the
// per-request override, else the configured default) and derives OpenedBy
// from the authenticated actor. PRNumberOf parses a run's pull_request_url to
// its pull-request number (0: unparseable); the PR-has-run check compares
// numbers, never URL text. Installation is the credential scope to read the
// pull request with; the zero scope stores a NULL installation_id. Record,
// when set, runs before COMMIT.
type OpenWindowRequest struct {
	Base         Base
	PRNumber     int64
	PRURL        string
	Installation forge.CredentialScope
	OpenedBy     string
	WaitBound    time.Duration
	OpenBound    time.Duration
	PRNumberOf   func(url string) int
	Record       WindowRecordFunc
}

func (req OpenWindowRequest) validate() error {
	if err := req.Base.validate(); err != nil {
		return err
	}
	switch {
	case req.PRNumber <= 0:
		return fmt.Errorf("%w: pull request number must be positive", ErrInvalidRequest)
	case req.PRURL == "":
		return fmt.Errorf("%w: pull request url is required", ErrInvalidRequest)
	case req.OpenedBy == "":
		return fmt.Errorf("%w: opened_by is required", ErrInvalidRequest)
	case req.WaitBound < time.Second || req.OpenBound < time.Second:
		return fmt.Errorf("%w: wait and open bounds must be at least one second", ErrInvalidRequest)
	case req.PRNumberOf == nil:
		return fmt.Errorf("%w: a pull-request number parser is required", ErrInvalidRequest)
	}
	return nil
}

// TakeEffectBlockers is the ADR-156 D4 blocker set TryTakeEffect read, each a
// separate named check.
type TakeEffectBlockers struct {
	// RunningPass: a live entry in phase verifying; a live candidate in state
	// verifying whose pass started (pass_started_at); or a live entry whose
	// run holds an unsettled non-fan_in merge-candidate trigger, whatever the
	// entry's phase.
	RunningPass bool
	// LandingHead: at depth 1, a live entry in phase passed with merge intent.
	LandingHead bool
	// GreenPrefix: the train's position-1 candidate passed, its entry active
	// and neither yielded nor train-conflict held.
	GreenPrefix bool
	// UnresolvedReservation: an unresolved landing reservation (ADR-150 D5).
	UnresolvedReservation bool
	// OutstandingDispatch: an occupancy on the base whose ledger claim is
	// dispatched or dispatch_failed, or a live entry in phase merging or
	// settling.
	OutstandingDispatch bool
}

// Any reports whether any blocker stands.
func (b TakeEffectBlockers) Any() bool { return len(b.Names()) > 0 }

// Names lists the standing blockers by their closed names.
func (b TakeEffectBlockers) Names() []string {
	var out []string
	if b.RunningPass {
		out = append(out, "running_pass")
	}
	if b.LandingHead {
		out = append(out, "landing_head")
	}
	if b.GreenPrefix {
		out = append(out, "green_prefix")
	}
	if b.UnresolvedReservation { // ADR-156 D4 landing reservation blocker
		out = append(out, "landing_reservation")
	}
	if b.OutstandingDispatch {
		out = append(out, "outstanding_dispatch")
	}
	return out
}

// TakeEffectResult is TryTakeEffect's verdict. Window is the row after the
// call. TookEffect reports THIS call stamped effective_at; Blockers is what
// it saw (empty when it took effect, or when the window was already in
// effect or closed).
type TakeEffectResult struct {
	Window     MergeWindow
	TookEffect bool
	Blockers   TakeEffectBlockers
}

const windowCols = `id, COALESCE(account_id::text, ''), repo, base_ref, pr_number, pr_url, installation_id, opened_by, opened_at,
  wait_bound_seconds, open_bound_seconds, effective_at, wait_paged_at, COALESCE(last_forge_error, ''), last_forge_error_at,
  closed_at, COALESCE(close_reason, ''), COALESCE(closed_by, ''), COALESCE(merge_commit_sha, '')`

func scanWindow(row pgx.Row) (MergeWindow, error) {
	var w MergeWindow
	var wait, open int32
	var inst *int64
	err := row.Scan(&w.ID, &w.AccountID, &w.Repo, &w.BaseRef, &w.PRNumber, &w.PRURL, &inst, &w.OpenedBy, &w.OpenedAt,
		&wait, &open, &w.EffectiveAt, &w.WaitPagedAt, &w.LastForgeError, &w.LastForgeErrorAt,
		&w.ClosedAt, &w.CloseReason, &w.ClosedBy, &w.MergeCommitSHA)
	w.WaitBound, w.OpenBound = time.Duration(wait)*time.Second, time.Duration(open)*time.Second
	if inst != nil {
		w.Installation = forge.FromGitHubInstallationID(*inst)
	}
	return w, err
}

// installationArg maps a credential scope to the BIGINT installation_id
// column, converting once at the persistence boundary: the zero scope is
// NULL; any other scope must parse as a positive GitHub installation id.
func installationArg(scope forge.CredentialScope) (*int64, error) {
	if scope.IsZero() {
		return nil, nil
	}
	id, err := scope.GitHubInstallationID()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if id <= 0 {
		return nil, fmt.Errorf("%w: installation id must be positive, got %d", ErrInvalidRequest, id)
	}
	return &id, nil
}

func collectWindows(rows pgx.Rows, err error) ([]MergeWindow, error) {
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list merge windows: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (MergeWindow, error) { return scanWindow(row) })
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan merge windows: %w", err)
	}
	return out, nil
}

// baseWindowWhere matches the standing window of base ($1 repo, $2 base_ref,
// $3 account).
const baseWindowWhere = `repo = $1 AND base_ref = $2 AND account_id IS NOT DISTINCT FROM $3 AND closed_at IS NULL`

// MergeWindowStandsTx reads base's STANDING window (waiting or in effect) in
// the caller's transaction, row-locking it; nil when none stands. The caller
// MUST hold lockKey(base) in tx: it is the ADR-156 D3 barrier seam the
// admission, candidate creation and pass-start writes (and #5648's builder)
// check in their own transaction.
func MergeWindowStandsTx(ctx context.Context, tx pgx.Tx, base Base) (*MergeWindow, error) {
	w, err := scanWindow(tx.QueryRow(ctx, `SELECT `+windowCols+` FROM merge_windows WHERE `+baseWindowWhere+` FOR UPDATE`,
		base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read standing merge window: %w", err)
	}
	return &w, nil
}

// MergeWindowInEffectTx is MergeWindowStandsTx narrowed to a window IN
// EFFECT (ADR-156 D5); nil when none stands or the standing one still waits.
// The caller MUST hold lockKey(base) in tx.
func MergeWindowInEffectTx(ctx context.Context, tx pgx.Tx, base Base) (*MergeWindow, error) {
	w, err := MergeWindowStandsTx(ctx, tx, base)
	if err != nil || w == nil || w.EffectiveAt == nil {
		return nil, err
	}
	return w, nil
}

// Pool returns the store's pool (ADR-156 X8b pool identity).
func (s *PostgresStore) Pool() *pgxpool.Pool { return s.pool }

// OpenMergeWindow opens a window in ONE transaction under the base lock: it
// refuses a standing window, then a pull request that has a run, then
// inserts and records before COMMIT. A refusal writes nothing.
func (s *PostgresStore) OpenMergeWindow(ctx context.Context, req OpenWindowRequest) (MergeWindow, error) {
	if err := req.validate(); err != nil {
		return MergeWindow{}, err
	}
	inst, err := installationArg(req.Installation)
	if err != nil {
		return MergeWindow{}, err
	}
	b := req.Base
	var out MergeWindow
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(b.AccountID, b.Repo, b.BaseRef)); err != nil {
			return err
		}
		existing, err := MergeWindowStandsTx(ctx, tx, b)
		if err != nil {
			return err
		}
		if existing != nil { // ADR-156 D1 one window per base
			return fmt.Errorf("%w: window %s on %s %s", ErrMergeWindowExists, existing.ID, b.Repo, b.BaseRef)
		}
		if err := prHasRunTx(ctx, tx, req); err != nil {
			return err
		}
		out, err = scanWindow(tx.QueryRow(ctx, `INSERT INTO merge_windows
  (account_id, repo, base_ref, pr_number, pr_url, installation_id, opened_by, wait_bound_seconds, open_bound_seconds)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING `+windowCols,
			acctArg(b.AccountID), b.Repo, b.BaseRef, req.PRNumber, req.PRURL, inst, req.OpenedBy,
			boundSeconds(req.WaitBound), boundSeconds(req.OpenBound)))
		if err != nil {
			return fmt.Errorf("mergequeue: insert merge window: %w", err)
		}
		if req.Record != nil {
			return req.Record(ctx, tx, out)
		}
		return nil
	})
	if err != nil {
		return MergeWindow{}, err
	}
	return out, nil
}

// boundSeconds rounds a bound up to whole seconds, clamped to INTEGER.
func boundSeconds(d time.Duration) int32 {
	secs := (d + time.Second - 1) / time.Second
	if secs > 1<<31-1 {
		return 1<<31 - 1
	}
	return int32(secs) //nolint:gosec // clamped above
}

// prHasRunTx refuses ErrMergeWindowPRHasRun when the named pull request
// belongs to a run in the base's account and repository that is non-terminal
// or holds an active queue entry (ADR-156 D1). The match is by PARSED
// pull-request number (W7), never URL text. It runs at open only (X8e).
func prHasRunTx(ctx context.Context, tx pgx.Tx, req OpenWindowRequest) error {
	rows, err := tx.Query(ctx, `SELECT r.id, r.pull_request_url FROM runs r
WHERE r.repo = $1 AND r.account_id IS NOT DISTINCT FROM $2 AND r.pull_request_url IS NOT NULL
  AND (r.state NOT IN ('succeeded', 'failed', 'cancelled')
       OR EXISTS (SELECT 1 FROM merge_candidate_queue_entries e WHERE e.run_id = r.id AND e.state IN ('live', 'held')))`,
		req.Base.Repo, acctArg(req.Base.AccountID))
	if err != nil {
		return fmt.Errorf("mergequeue: read pull-request runs: %w", err)
	}
	type prRun struct {
		id  uuid.UUID
		url string
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (prRun, error) {
		var r prRun
		return r, row.Scan(&r.id, &r.url)
	})
	if err != nil {
		return fmt.Errorf("mergequeue: scan pull-request runs: %w", err)
	}
	for _, r := range runs {
		if int64(req.PRNumberOf(r.url)) == req.PRNumber {
			return fmt.Errorf("%w: pull request %d belongs to run %s", ErrMergeWindowPRHasRun, req.PRNumber, r.id)
		}
	}
	return nil
}

// lockWindowTx reads window id (optionally scoped to scope's account and
// repository, and its base ref when set), takes its base lock, and re-reads
// it row-locked. ErrMergeWindowNotFound when it names no window in scope.
func lockWindowTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, scope *Base) (MergeWindow, error) {
	w, err := scanWindow(tx.QueryRow(ctx, `SELECT `+windowCols+` FROM merge_windows WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return MergeWindow{}, fmt.Errorf("%w: %s", ErrMergeWindowNotFound, id)
	}
	if err != nil {
		return MergeWindow{}, fmt.Errorf("mergequeue: read merge window: %w", err)
	}
	if scope != nil && (w.AccountID != canonicalAccount(scope.AccountID) || w.Repo != scope.Repo ||
		(scope.BaseRef != "" && w.BaseRef != scope.BaseRef)) {
		return MergeWindow{}, fmt.Errorf("%w: %s", ErrMergeWindowNotFound, id)
	}
	if err := lockTx(ctx, tx, lockKey(w.AccountID, w.Repo, w.BaseRef)); err != nil {
		return MergeWindow{}, err
	}
	w, err = scanWindow(tx.QueryRow(ctx, `SELECT `+windowCols+` FROM merge_windows WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return MergeWindow{}, fmt.Errorf("mergequeue: re-read merge window: %w", err)
	}
	return w, nil
}

// canonicalAccount renders an account id the way COALESCE(account_id::text,
// the empty string) reads it back ("" untenanted or unparseable).
func canonicalAccount(account string) string {
	id, err := uuid.Parse(account)
	if err != nil {
		return ""
	}
	return id.String()
}

// ReleaseMergeWindow closes standing window id with reason released and
// closed_by actor, recording before COMMIT. scope is the caller's account and
// repository (BaseRef "": any base); a window outside it is
// ErrMergeWindowNotFound. An already-closed window answers closed=false and
// writes nothing. Any operator allowed to release may release any window in
// scope, not only its opener (README.md § "Operator merge window").
func (s *PostgresStore) ReleaseMergeWindow(ctx context.Context, id uuid.UUID, scope Base, actor string,
	record WindowRecordFunc) (MergeWindow, bool, error) {
	if id == uuid.Nil || scope.Repo == "" || actor == "" {
		return MergeWindow{}, false, fmt.Errorf("%w: window id, repository and actor are required", ErrInvalidRequest)
	}
	return s.closeWindow(ctx, id, &scope, WindowCloseReleased, actor, "", record)
}

// CloseMergeWindow closes standing window id with reason pr_merged (stamping
// mergeCommitSHA when given) or pr_closed, recording before COMMIT. An
// already-closed window answers closed=false and writes nothing.
func (s *PostgresStore) CloseMergeWindow(ctx context.Context, id uuid.UUID, reason, mergeCommitSHA string,
	record WindowRecordFunc) (MergeWindow, bool, error) {
	if id == uuid.Nil {
		return MergeWindow{}, false, fmt.Errorf("%w: window id is required", ErrInvalidRequest)
	}
	switch reason {
	case WindowClosePRMerged:
	case WindowClosePRClosed:
		mergeCommitSHA = ""
	default:
		return MergeWindow{}, false, fmt.Errorf("%w: close reason %q is not pr_merged or pr_closed", ErrInvalidRequest, reason)
	}
	return s.closeWindow(ctx, id, nil, reason, "", mergeCommitSHA, record)
}

func (s *PostgresStore) closeWindow(ctx context.Context, id uuid.UUID, scope *Base, reason, closedBy, sha string,
	record WindowRecordFunc) (MergeWindow, bool, error) {
	var out MergeWindow
	var closed bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		w, err := lockWindowTx(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if w.ClosedAt != nil {
			out = w
			return nil
		}
		out, err = scanWindow(tx.QueryRow(ctx, `UPDATE merge_windows
SET closed_at = clock_timestamp(), close_reason = $2, closed_by = NULLIF($3, ''), merge_commit_sha = NULLIF($4, '')
WHERE id = $1 AND closed_at IS NULL RETURNING `+windowCols, id, reason, closedBy, sha))
		if err != nil {
			return fmt.Errorf("mergequeue: close merge window: %w", err)
		}
		closed = true
		if record != nil {
			return record(ctx, tx, out)
		}
		return nil
	})
	if err != nil {
		return MergeWindow{}, false, err
	}
	return out, closed, nil
}

// truncateRunes cuts s to at most limit bytes on a rune boundary.
func truncateRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// RecordWindowForgeError stamps a standing window's last failed forge read.
// The server passes only a sanitised detail; msg is truncated to
// MaxWindowForgeErrorBytes on a rune boundary as a backstop. An empty msg is
// ErrInvalidRequest; a closed or unknown window is a no-op.
func (s *PostgresStore) RecordWindowForgeError(ctx context.Context, id uuid.UUID, msg string) error {
	msg = truncateRunes(msg, MaxWindowForgeErrorBytes)
	if id == uuid.Nil || msg == "" {
		return fmt.Errorf("%w: window id and a forge error are required", ErrInvalidRequest)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE merge_windows SET last_forge_error = $2, last_forge_error_at = clock_timestamp()
WHERE id = $1 AND closed_at IS NULL`, id, msg); err != nil {
		return fmt.Errorf("mergequeue: record merge-window forge error: %w", err)
	}
	return nil
}

// ClearWindowForgeError clears the last forge error after a good read.
func (s *PostgresStore) ClearWindowForgeError(ctx context.Context, id uuid.UUID) error {
	if _, err := s.pool.Exec(ctx, `UPDATE merge_windows SET last_forge_error = NULL, last_forge_error_at = NULL
WHERE id = $1 AND last_forge_error IS NOT NULL`, id); err != nil {
		return fmt.Errorf("mergequeue: clear merge-window forge error: %w", err)
	}
	return nil
}

// TryTakeEffect stamps a waiting window's effective_at, under its base lock,
// only when NONE of the ADR-156 D4 blockers stands, and records before
// COMMIT. A window already in effect or closed is returned unchanged.
func (s *PostgresStore) TryTakeEffect(ctx context.Context, id uuid.UUID, record WindowRecordFunc) (TakeEffectResult, error) {
	if id == uuid.Nil {
		return TakeEffectResult{}, fmt.Errorf("%w: window id is required", ErrInvalidRequest)
	}
	var out TakeEffectResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		w, err := lockWindowTx(ctx, tx, id, nil)
		if err != nil {
			return err
		}
		out = TakeEffectResult{Window: w}
		if w.ClosedAt != nil || w.EffectiveAt != nil {
			return nil
		}
		b, err := takeEffectBlockersTx(ctx, tx, w.Base())
		if err != nil {
			return err
		}
		out.Blockers = b
		if afterTakeEffectBlockerReadHook != nil {
			afterTakeEffectBlockerReadHook()
		}
		if b.Any() {
			return nil
		}
		w, err = scanWindow(tx.QueryRow(ctx, `UPDATE merge_windows SET effective_at = GREATEST(clock_timestamp(), opened_at)
WHERE id = $1 AND closed_at IS NULL AND effective_at IS NULL RETURNING `+windowCols, id))
		if err != nil {
			return fmt.Errorf("mergequeue: stamp merge-window effect: %w", err)
		}
		out.Window, out.TookEffect = w, true
		if record != nil {
			return record(ctx, tx, w)
		}
		return nil
	})
	if err != nil {
		return TakeEffectResult{}, err
	}
	return out, nil
}

// Blocker SQL, each over base ($1 repo, $2 base_ref, $3 account).
const (
	// (a) running pass: a live verifying entry; a verifying candidate whose
	// pass started; or a live entry whose run holds an unsettled non-fan_in
	// merge-candidate trigger (no same-stage merge_candidate_verified row at
	// a later sequence), whatever the entry's phase (C2).
	blockerRunningPassSQL = `SELECT
  EXISTS (SELECT 1` + entryFrom + `
    WHERE e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3
      AND e.state = 'live' AND e.phase = 'verifying'),
  EXISTS (SELECT 1 FROM merge_queue_candidates c JOIN merge_queue_trains t ON t.id = c.train_id
    WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
      AND c.state = 'verifying' AND c.pass_started_at IS NOT NULL),
  EXISTS (SELECT 1` + entryFrom + `
    JOIN audit_entries tr ON tr.run_id = e.run_id AND tr.category = 'stage_merge_candidate_verify_triggered'
    WHERE e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3 AND e.state = 'live'
      AND COALESCE(tr.payload->>'cause', '') <> 'fan_in'
      AND NOT EXISTS (SELECT 1 FROM audit_entries v
        WHERE v.run_id = tr.run_id AND v.category = 'merge_candidate_verified'
          AND v.stage_id IS NOT DISTINCT FROM tr.stage_id AND v.sequence > tr.sequence))`
	// (b) depth-1 landing head: a live entry passed with merge intent.
	blockerLandingHeadSQL = `SELECT EXISTS (SELECT 1` + entryFrom + `
  WHERE e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3
    AND e.state = 'live' AND e.phase = 'passed' AND e.merge_intent_at IS NOT NULL)`
	// (c) green prefix: the position-1 candidate passed, its entry active and
	// neither yielded nor train-conflict held (a yielded or held entry needs
	// re-admission before it can land, so it does not block).
	blockerGreenPrefixSQL = `SELECT EXISTS (SELECT 1 FROM merge_queue_candidates c
  JOIN merge_queue_trains t ON t.id = c.train_id
  JOIN merge_candidate_queue_entries e ON e.id = c.entry_id
  WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
    AND c.position = 1 AND c.state = 'passed'
    AND e.state IN ('live', 'held') AND e.yielded_at IS NULL AND e.train_conflict_at IS NULL)`
	// (d) an unresolved landing reservation on the base's train.
	blockerReservationSQL = `SELECT EXISTS (SELECT 1 FROM merge_queue_landing_reservations res
  JOIN merge_queue_trains t ON t.id = res.train_id
  WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3 AND res.resolved_at IS NULL)`
	// (e) an outstanding merge dispatch: an occupancy whose ledger claim is
	// dispatched or dispatch_failed (C7), or a live entry merging or settling.
	blockerDispatchSQL = `SELECT
  EXISTS (SELECT 1 FROM merge_base_occupancies o JOIN merge_dispatch_claims c ON c.run_id = o.run_id
    WHERE o.repo = $1 AND o.base_ref = $2 AND o.account_id IS NOT DISTINCT FROM $3
      AND c.state IN ('dispatched', 'dispatch_failed')),
  EXISTS (SELECT 1` + entryFrom + `
    WHERE e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3
      AND e.state = 'live' AND e.phase IN ('merging', 'settling'))`
)

// takeEffectBlockersTx reads each ADR-156 D4 blocker as its own check. The
// caller holds lockKey(base).
func takeEffectBlockersTx(ctx context.Context, tx pgx.Tx, base Base) (TakeEffectBlockers, error) {
	var b TakeEffectBlockers
	args := []any{base.Repo, base.BaseRef, acctArg(base.AccountID)}
	var verifying, candidatePass, liveTrigger bool
	if err := tx.QueryRow(ctx, blockerRunningPassSQL, args...).Scan(&verifying, &candidatePass, &liveTrigger); err != nil {
		return b, fmt.Errorf("mergequeue: read running-pass blocker: %w", err)
	}
	b.RunningPass = verifying || candidatePass || liveTrigger
	if err := tx.QueryRow(ctx, blockerLandingHeadSQL, args...).Scan(&b.LandingHead); err != nil {
		return b, fmt.Errorf("mergequeue: read landing-head blocker: %w", err)
	}
	if err := tx.QueryRow(ctx, blockerGreenPrefixSQL, args...).Scan(&b.GreenPrefix); err != nil {
		return b, fmt.Errorf("mergequeue: read green-prefix blocker: %w", err)
	}
	if err := tx.QueryRow(ctx, blockerReservationSQL, args...).Scan(&b.UnresolvedReservation); err != nil {
		return b, fmt.Errorf("mergequeue: read landing-reservation blocker: %w", err)
	}
	var claim, merging bool
	if err := tx.QueryRow(ctx, blockerDispatchSQL, args...).Scan(&claim, &merging); err != nil {
		return b, fmt.Errorf("mergequeue: read dispatch blocker: %w", err)
	}
	b.OutstandingDispatch = claim || merging
	return b, nil
}

// PageWaitOverdue stamps wait_paged_at ONCE on each waiting window past its
// wait bound, recording before each COMMIT, and returns the windows it paged.
// It never closes a window and reads only stored timestamps on the database
// clock, never the forge (ADR-156 D6, X7).
func (s *PostgresStore) PageWaitOverdue(ctx context.Context, record WindowRecordFunc) ([]MergeWindow, error) {
	ids, err := s.windowIDs(ctx, `closed_at IS NULL AND effective_at IS NULL
  AND opened_at + make_interval(secs => wait_bound_seconds) <= clock_timestamp()`)
	if err != nil {
		return nil, err
	}
	return s.boundEach(ctx, ids, record, `UPDATE merge_windows SET wait_paged_at = clock_timestamp()
WHERE id = $1 AND closed_at IS NULL AND effective_at IS NULL
  AND wait_paged_at IS NULL -- ADR-156 D6 wait page once
  AND opened_at + make_interval(secs => wait_bound_seconds) <= clock_timestamp()
RETURNING `+windowCols)
}

// ExpireOpenBound closes each in-effect window past its open bound with
// reason open_bound_expired, once, recording before each COMMIT, and returns
// the windows it closed. It reads only stored timestamps on the database
// clock, never the forge (ADR-156 D6, X7).
func (s *PostgresStore) ExpireOpenBound(ctx context.Context, record WindowRecordFunc) ([]MergeWindow, error) {
	ids, err := s.windowIDs(ctx, `closed_at IS NULL AND effective_at IS NOT NULL
  AND effective_at + make_interval(secs => open_bound_seconds) <= clock_timestamp()`)
	if err != nil {
		return nil, err
	}
	return s.boundEach(ctx, ids, record, `UPDATE merge_windows
SET closed_at = clock_timestamp(), close_reason = 'open_bound_expired'
WHERE id = $1 AND closed_at IS NULL AND effective_at IS NOT NULL
  AND effective_at + make_interval(secs => open_bound_seconds) <= clock_timestamp()
RETURNING `+windowCols)
}

func (s *PostgresStore) windowIDs(ctx context.Context, where string) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM merge_windows WHERE `+where+` ORDER BY opened_at, id`)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list merge windows past a bound: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan merge windows past a bound: %w", err)
	}
	return ids, nil
}

// boundEach applies update to each window in its own transaction under its
// base lock; a window the update no longer matches is skipped. A record
// error rolls that window back and is returned with the windows already
// committed.
func (s *PostgresStore) boundEach(ctx context.Context, ids []uuid.UUID, record WindowRecordFunc, update string) ([]MergeWindow, error) {
	var out []MergeWindow
	for _, id := range ids {
		var w MergeWindow
		var hit bool
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if _, err := lockWindowTx(ctx, tx, id, nil); err != nil {
				return err
			}
			var err error
			w, err = scanWindow(tx.QueryRow(ctx, update, id))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("mergequeue: apply merge-window bound: %w", err)
			}
			hit = true
			if record != nil {
				return record(ctx, tx, w)
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		if hit {
			out = append(out, w)
		}
	}
	return out, nil
}

// StandingMergeWindows lists every standing window, oldest first.
func (s *PostgresStore) StandingMergeWindows(ctx context.Context) ([]MergeWindow, error) {
	return collectWindows(s.pool.Query(ctx, `SELECT `+windowCols+` FROM merge_windows WHERE closed_at IS NULL ORDER BY opened_at, id`))
}

// MergeWindowForBase reads base's standing window without the base lock (the
// queue read and #5721's ADR-152 D4 record); nil when none stands.
func (s *PostgresStore) MergeWindowForBase(ctx context.Context, base Base) (*MergeWindow, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	w, err := scanWindow(s.pool.QueryRow(ctx, `SELECT `+windowCols+` FROM merge_windows WHERE `+baseWindowWhere,
		base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read merge window for base: %w", err)
	}
	return &w, nil
}

// MergeWindowStands is MergeWindowStandsTx in its own transaction under the
// base lock: the ADR-156 X1 post-CAS slot-grant re-check.
func (s *PostgresStore) MergeWindowStands(ctx context.Context, base Base) (*MergeWindow, error) {
	return s.lockedWindowRead(ctx, base, MergeWindowStandsTx)
}

// MergeWindowInEffect is MergeWindowInEffectTx in its own transaction under
// the base lock.
func (s *PostgresStore) MergeWindowInEffect(ctx context.Context, base Base) (*MergeWindow, error) {
	return s.lockedWindowRead(ctx, base, MergeWindowInEffectTx)
}

func (s *PostgresStore) lockedWindowRead(ctx context.Context, base Base,
	read func(context.Context, pgx.Tx, Base) (*MergeWindow, error)) (*MergeWindow, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	var out *MergeWindow
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		var err error
		out, err = read(ctx, tx, base)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BaseOccupancies lists base's occupants: each ledger-claim occupancy and an
// IN-EFFECT window (a waiting window is not an occupancy, ADR-156 D1), oldest
// first. OccupanciesForBase is unchanged.
func (s *PostgresStore) BaseOccupancies(ctx context.Context, base Base) ([]BaseOccupancy, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT kind, run_id, window_id, pr_number, since,
  EXTRACT(EPOCH FROM clock_timestamp() - since)::float8
FROM (
  SELECT 'ledger_claim' AS kind, o.run_id, NULL::uuid AS window_id, 0::bigint AS pr_number, o.occupied_since AS since
  FROM merge_base_occupancies o
  WHERE o.repo = $1 AND o.base_ref = $2 AND o.account_id IS NOT DISTINCT FROM $3
  UNION ALL
  SELECT 'operator_window', NULL::uuid, w.id, w.pr_number, w.effective_at
  FROM merge_windows w
  WHERE w.repo = $1 AND w.base_ref = $2 AND w.account_id IS NOT DISTINCT FROM $3
    AND w.closed_at IS NULL AND w.effective_at IS NOT NULL
) occ ORDER BY since, kind`, base.Repo, base.BaseRef, acctArg(base.AccountID))
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list base occupancies: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BaseOccupancy, error) {
		var o BaseOccupancy
		var age float64
		err := row.Scan(&o.Kind, &o.RunID, &o.WindowID, &o.PRNumber, &o.Since, &age)
		o.Age = secondsDuration(age)
		return o, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan base occupancies: %w", err)
	}
	return out, nil
}
