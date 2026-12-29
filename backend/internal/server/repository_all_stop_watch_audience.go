package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The officer of the watch's repository all-stop notice audience (#6185,
// ADR-151 D5): every non-terminal run the stop binds, computed at the
// DECISION POINT, under the all-stop record lock, on the watch seat's own
// transaction. The watch verbs call watchAllStopAudienceTx as
// allstop.ApplyParams.InLock, so the audience is read after the record lock
// is taken and before decide/append, and the row's notice_runs is exactly
// the audience (never capped).
//
// Fail closed: when the audience cannot be shown complete (no transaction,
// a tenanted transaction not scoped to the stop's partition, an untenanted
// stop read by a role row-level security would filter, any read error, the
// scan deadline, or a savepoint rollback / row_security restore that cannot
// be shown to have succeeded) the call returns errWatchAudienceUnverifiable, Apply
// rolls back with nothing appended, and the handler answers 503
// watch_notice_audience_unverifiable.
//
// TIME BOUND: the watch act has 23s from handler entry, including prechecks,
// seat waits and commit. Record acquisition gets up to 15s in total and
// the audience scan up to 10s, each capped by the remaining caller budget.
// Cleanup has its own 5s bound. One scan does not bound a queue.
//
// For an exact repo, human acts and watch engagement take only the stop's
// partition key. They can queue on that partition, independently of other
// accounts. Tenanted watch releases and lease writers also share the common
// key compatibly. A NULL act takes it exclusively and can block or wait for
// those users. Even a queued NULL writer can delay a later watch release in
// another account. A watch act holds its seat gate and row while waiting,
// so retirement of that seat can wait too, up to the outer limit plus cleanup.
//
// RESIDUAL (admission window): a run whose first admission read precedes
// the engage COMMIT and whose row is created after the audience's
// decision-point statement may start work and receives no notice for this
// act. Admission does not close that window; the run's all_stop block shows
// the stop once the engage has committed.

// errWatchAudienceUnverifiable is the audience's fail-closed refusal. The
// cause (scope, read error, context.DeadlineExceeded) is wrapped beside it.
var errWatchAudienceUnverifiable = errors.New("watch all stop: the notice audience cannot be verified complete")

// watchAudience is the decision-point audience. Runs is exactly the in-scope
// non-terminal set the decision statement saw: the paged runs it kept (page
// order) and then the runs it rescued (statement order). Rescued holds runs
// no page saw; Dropped holds runs a page saw that the statement no longer
// lists (turned terminal, or gone).
type watchAudience struct {
	Runs    []uuid.UUID
	Rescued []uuid.UUID
	Dropped []uuid.UUID
}

// Seams and bounds. Tests substitute them; they are package variables so
// the handler and its tests drive the same code path. Tests that change
// them must not run in parallel.
var (
	// Bound only the scan under the record lock. Earlier waits consume
	// the same outer watch budget (see TIME BOUND above).
	watchAllStopAudienceTimeout = 10 * time.Second
	// watchAudienceCleanupTimeout bounds the always-run savepoint rollback.
	// It runs on a context detached from the scan's cancellation (so a scan
	// deadline still rolls the savepoint back) that still honours this
	// short cleanup deadline.
	watchAudienceCleanupTimeout = 5 * time.Second
	// watchAudiencePageLimit is the page size of the NonTerminal scan; the
	// scan pages until a short page, with no cap on the total.
	watchAudiencePageLimit = 500

	// watchAudienceBeginSavepoint opens the audience's own nested savepoint
	// on the act's transaction.
	watchAudienceBeginSavepoint = func(ctx context.Context, tx pgx.Tx) (pgx.Tx, error) {
		return tx.Begin(ctx)
	}
	// watchAudienceTenantGUC reads the transaction's app.account_id ("" when
	// unset or empty).
	watchAudienceTenantGUC = readWatchAudienceTenantGUC
	// watchAudienceRowSecurity reads the transaction's row_security setting:
	// an untenanted scan reads it before its savepoint and again after the
	// rollback, and refuses unless the two agree.
	watchAudienceRowSecurity = readWatchAudienceRowSecurity
	// watchAudienceListRunsTx reads one page of the NonTerminal scan.
	watchAudienceListRunsTx = run.ListRunsTx
	// watchAudienceLiveIDsTx is the decision-point statement: every in-scope
	// non-terminal run id, in one statement, no limit.
	watchAudienceLiveIDsTx = run.ListNonTerminalRunIDsTx
	// watchAudienceAfterPage is a test hook run after each page is read;
	// last is true for the final (short) page.
	watchAudienceAfterPage func(ctx context.Context, page int, last bool)
	// watchAudienceCheckEvery is how many ids reconciliation processes
	// between two checks of the scan deadline (the first id included).
	watchAudienceCheckEvery = 256
)

// watchAudienceGUCSQL reads the tenant setting; NULL when never defined on
// the session.
const watchAudienceGUCSQL = `SELECT current_setting('` + postgres.TenantGUC + `', true)`

// watchAudienceRowSecuritySQL reads the transaction's row_security.
const watchAudienceRowSecuritySQL = `SELECT current_setting('row_security')`

func readWatchAudienceRowSecurity(ctx context.Context, tx pgx.Tx) (string, error) {
	var v string
	if err := tx.QueryRow(ctx, watchAudienceRowSecuritySQL).Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

func readWatchAudienceTenantGUC(ctx context.Context, tx pgx.Tx) (string, error) {
	var guc *string
	if err := tx.QueryRow(ctx, watchAudienceGUCSQL).Scan(&guc); err != nil {
		return "", err
	}
	if guc == nil {
		return "", nil
	}
	return *guc, nil
}

// watchAllStopAudienceTx computes the notice audience of a watch all-stop
// act on partition/repo, on tx (the seat transaction's savepoint Apply
// hands to InLock), under the record lock.
//
// The whole scan runs under watchAllStopAudienceTimeout inside its OWN
// nested savepoint, which is ALWAYS rolled back when the scan returns,
// success or failure: the scan only reads, so nothing is lost, and the
// SET LOCAL row_security = off it issues for an untenanted stop is undone,
// so decide/append and every later statement on the seat transaction run
// with the transaction's prior row_security. The record lock was taken
// before this savepoint, so rolling it back keeps the lock.
//
// The cleanup is checked, not assumed: a savepoint rollback that fails, or
// (untenanted stop) a row_security read after it that fails or differs from
// the value read before the savepoint, turns a successful scan into
// errWatchAudienceUnverifiable, so Apply never calls decide and the handler
// answers 503. A scan that already failed keeps its own refusal.
//
// Steps: (1) scope check, fail closed; (2) a paged NonTerminal scan, the
// terminal filter applied in SQL before LIMIT/OFFSET; (3) ONE decision-point
// statement listing the in-scope non-terminal set L, which drops paged runs
// absent from L and rescues runs of L no page saw. Runs equals L. The
// reconciliation in (3) checks the scan deadline while it walks the ids.
func watchAllStopAudienceTx(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) (aud watchAudience, err error) {
	if tx == nil {
		return watchAudience{}, fmt.Errorf("%w: no transaction", errWatchAudienceUnverifiable)
	}
	if repo == "" {
		return watchAudience{}, fmt.Errorf("%w: no repository", errWatchAudienceUnverifiable)
	}
	ctx, cancel := context.WithTimeout(ctx, watchAllStopAudienceTimeout)
	defer cancel()

	priorRowSecurity := ""
	if partition == nil {
		if priorRowSecurity, err = watchAudienceRowSecurity(ctx, tx); err != nil {
			return watchAudience{}, watchAudienceRefusal(ctx, "read row_security before the scan", err)
		}
	}
	sp, err := watchAudienceBeginSavepoint(ctx, tx)
	if err != nil {
		return watchAudience{}, watchAudienceRefusal(ctx, "open the audience savepoint", err)
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), watchAudienceCleanupTimeout)
		defer done()
		rbErr := sp.Rollback(cleanup)
		if err != nil {
			return
		}
		if rbErr != nil {
			aud, err = watchAudience{}, fmt.Errorf("%w: roll back the audience savepoint (row_security not restored): %w", errWatchAudienceUnverifiable, rbErr)
			return
		}
		if partition == nil {
			got, rsErr := watchAudienceRowSecurity(cleanup, tx)
			switch {
			case rsErr != nil:
				aud, err = watchAudience{}, fmt.Errorf("%w: read row_security after the rollback: %w", errWatchAudienceUnverifiable, rsErr)
			case got != priorRowSecurity:
				aud, err = watchAudience{}, fmt.Errorf("%w: row_security is %q after the rollback, want %q", errWatchAudienceUnverifiable, got, priorRowSecurity)
			}
		}
	}()

	acct, err := watchAudienceScope(ctx, sp, partition)
	if err != nil {
		return watchAudience{}, watchAudienceRefusal(ctx, "scope", err)
	}

	paged, err := watchAudiencePages(ctx, sp, repo, acct)
	if err != nil {
		return watchAudience{}, watchAudienceRefusal(ctx, "paged scan", err)
	}

	live, err := watchAudienceLiveIDsTx(ctx, sp, repo, acct)
	if err != nil {
		return watchAudience{}, watchAudienceRefusal(ctx, "decision-point statement", err)
	}

	aud, err = reconcileAudience(ctx, paged, live)
	if err != nil {
		return watchAudience{}, watchAudienceRefusal(ctx, "reconcile", err)
	}
	return aud, nil
}

// reconcileAudience is step (3) after the statement: Runs is the paged runs
// L still lists (page order), then the runs of L no page saw. It checks the
// scan deadline every watchAudienceCheckEvery ids, so an expiry while it
// walks a large audience stops the work with ctx.Err().
func reconcileAudience(ctx context.Context, paged, live []uuid.UUID) (watchAudience, error) {
	step := 0
	tick := func() error {
		defer func() { step++ }()
		if step%watchAudienceCheckEvery == 0 {
			return ctx.Err()
		}
		return nil
	}
	kept, err := keepLive(paged, live, tick)
	if err != nil {
		return watchAudience{}, err
	}
	rescued, err := rescueUnseen(paged, live, tick)
	if err != nil {
		return watchAudience{}, err
	}
	dropped, err := missingFrom(paged, kept, tick)
	if err != nil {
		return watchAudience{}, err
	}
	return watchAudience{Runs: append(kept, rescued...), Rescued: rescued, Dropped: dropped}, nil
}

// watchAudienceScope checks that sp can read every run the stop binds and
// returns the account filter for the reads ("" spans every account).
//
// A tenanted stop binds its own partition's runs plus the untenanted ones,
// exactly what the 0057 runs policy shows under app.account_id = the
// partition, so its scan is complete only when the transaction is scoped to
// that partition. An untenanted stop binds every account's runs: under a
// role row-level security would filter, row_security = off makes the read
// RAISE instead of silently returning only the NULL-account runs.
func watchAudienceScope(ctx context.Context, sp pgx.Tx, partition *uuid.UUID) (string, error) {
	if partition != nil {
		guc, err := watchAudienceTenantGUC(ctx, sp)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", postgres.TenantGUC, err)
		}
		if guc != partition.String() {
			return "", fmt.Errorf("the transaction's %s is %q, not the stop's partition %s", postgres.TenantGUC, guc, partition)
		}
		return partition.String(), nil
	}
	if _, err := sp.Exec(ctx, "SET LOCAL row_security = off"); err != nil {
		return "", fmt.Errorf("set row_security off: %w", err)
	}
	return "", nil
}

// watchAudiencePages reads the NonTerminal scan page by page until a short
// page, deduplicating across pages (an insert between pages can shift a run
// onto the next page). There is no cap.
func watchAudiencePages(ctx context.Context, sp pgx.Tx, repo, acct string) ([]uuid.UUID, error) {
	seen := map[uuid.UUID]bool{}
	var paged []uuid.UUID
	for page, offset := 1, 0; ; page++ {
		f := run.ListRunsFilter{Repo: repo, AccountID: acct, NonTerminal: true, Limit: watchAudiencePageLimit, Offset: offset}
		rows, err := watchAudienceListRunsTx(ctx, sp, f)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			paged = append(paged, r.ID)
		}
		last := len(rows) < watchAudiencePageLimit
		if watchAudienceAfterPage != nil {
			watchAudienceAfterPage(ctx, page, last)
		}
		if last {
			return paged, nil
		}
		offset += watchAudiencePageLimit
	}
}

// keepLive keeps the paged runs the decision-point statement still lists, in
// page order. The rest turned terminal (or are gone) since their page. tick
// runs once per id walked; its error stops the walk.
func keepLive(paged, live []uuid.UUID, tick func() error) ([]uuid.UUID, error) {
	in := make(map[uuid.UUID]bool, len(live))
	for _, id := range live {
		if err := tick(); err != nil {
			return nil, err
		}
		in[id] = true
	}
	kept := make([]uuid.UUID, 0, len(paged))
	for _, id := range paged {
		if err := tick(); err != nil {
			return nil, err
		}
		if in[id] {
			kept = append(kept, id)
		}
	}
	return kept, nil
}

// missingFrom returns the ids of all that are not in kept, in order: the
// paged runs the decision-point filter dropped.
func missingFrom(all, kept []uuid.UUID, tick func() error) ([]uuid.UUID, error) {
	in := make(map[uuid.UUID]bool, len(kept))
	for _, id := range kept {
		if err := tick(); err != nil {
			return nil, err
		}
		in[id] = true
	}
	var out []uuid.UUID
	for _, id := range all {
		if err := tick(); err != nil {
			return nil, err
		}
		if !in[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// rescueUnseen returns the decision-point runs no page saw (created before
// the statement after their page was read, or skipped by an OFFSET shift),
// in statement order, deduplicated.
func rescueUnseen(paged, live []uuid.UUID, tick func() error) ([]uuid.UUID, error) {
	seen := make(map[uuid.UUID]bool, len(paged)+len(live))
	for _, id := range paged {
		if err := tick(); err != nil {
			return nil, err
		}
		seen[id] = true
	}
	var rescued []uuid.UUID
	for _, id := range live {
		if err := tick(); err != nil {
			return nil, err
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		rescued = append(rescued, id)
	}
	return rescued, nil
}

// watchAudienceRefusal wraps a scan failure in errWatchAudienceUnverifiable,
// naming the scan deadline when it is what ended the scan.
func watchAudienceRefusal(ctx context.Context, step string, cause error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(cause, ctxErr) {
		return fmt.Errorf("%w: %s: %w (%v)", errWatchAudienceUnverifiable, step, ctxErr, cause)
	}
	return fmt.Errorf("%w: %s: %w", errWatchAudienceUnverifiable, step, cause)
}
