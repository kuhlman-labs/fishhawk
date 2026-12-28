package receiptcutover

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// The next operation takes this result, never a new transaction or a
// caller-supplied observation. Keep the checked values by value and use the
// same session for its original budget, wait settings and server cutoff.
type checkedCutover struct {
	session  *ownerSession
	tx       pgx.Tx
	attempt  attempt
	identity sessionIdentity
}

// A completed acquisition sample alone would survive a rollback and
// another BEGIN on the same connection. Match the live grants to the
// public heaps before referencing any of them in a data query.
const lockedHeapsQuery = `
WITH held AS MATERIALIZED (
	SELECT * FROM pg_catalog.pg_locks
	WHERE pid=pg_catalog.pg_backend_pid() AND granted
	AND database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=pg_catalog.current_database())
)
SELECT count(*)=5 AND EXISTS (
	SELECT FROM held WHERE locktype='advisory' AND mode='ExclusiveLock' AND objsubid=1
	AND ((classid::bigint << 32) | objid::bigint)=$1
)
FROM (VALUES
	('schema_migrations','ShareLock'),
	('runs','ShareRowExclusiveLock'),
	('operator_action_receipts','ShareRowExclusiveLock'),
	('run_terminal_clocks','AccessExclusiveLock'),
	('receipt_cutover_observation','AccessExclusiveLock')
) required(name, mode)
JOIN pg_catalog.pg_class c ON c.relname=required.name AND c.relnamespace='public'::regnamespace
JOIN held ON held.relation=c.oid AND held.locktype='relation' AND held.mode=required.mode
WHERE c.relkind='r' AND c.relpersistence='p'
AND (c.relname<>'schema_migrations' OR NOT EXISTS (
	SELECT FROM pg_catalog.pg_inherits WHERE inhparent=c.oid OR inhrelid=c.oid
))`

const evidenceHeaps = ` FROM pg_catalog.pg_class
	WHERE relnamespace='public'::regnamespace AND relname IN
	('schema_migrations','receipt_cutover_observation','operator_action_receipts','run_terminal_clocks')`

const journalQuery = `SELECT count(*)=1 AND count(*) FILTER (WHERE version=$1::bigint AND dirty IS FALSE)=1
	FROM ONLY public.schema_migrations`

// Use a fresh READ COMMITTED statement for each check. The caller retains
// responsibility for rollback and session teardown on every refusal.
func (s *ownerSession) preflight(tx pgx.Tx, src releaseSource) (*checkedCutover, error) {
	// Verify actual settings before the first refresh. This also checks
	// acquisition completion, the original reservation and both histories.
	if err := s.recheck(tx); err != nil {
		return nil, err
	}
	build, err := src.identify()
	if err != nil || build != s.claim.Release {
		return nil, errors.New("cutover release mismatch")
	}

	// Fail on hidden or existing evidence before diagnosing any damaged
	// barrier. Neither the catalog nor an empty heap proves unused history.
	for _, check := range []struct {
		query, problem string
		args           []any
	}{
		{lockedHeapsQuery, "expected locked cutover heaps", []any{s.key}},
		{"SELECT count(*) FILTER (WHERE pg_catalog.has_table_privilege(oid,'SELECT'))=4" + evidenceHeaps,
			"missing cutover SELECT privilege", nil},
		{"SELECT count(*) FILTER (WHERE NOT pg_catalog.row_security_active(oid))=4" + evidenceHeaps,
			"filtered cutover evidence", nil},
		{journalQuery, "expected one clean cutover journal row at release", []any{build.Migration}},
		{"SELECT NOT EXISTS (SELECT FROM ONLY public.receipt_cutover_observation)", "existing cutover observation", nil},
		{"SELECT NOT EXISTS (SELECT FROM ONLY public.operator_action_receipts)", "existing operator receipts", nil},
		{"SELECT NOT EXISTS (SELECT FROM ONLY public.run_terminal_clocks)", "existing terminal clocks", nil},
	} {
		err := s.checkedStatement(tx, func(ctx context.Context) error {
			rows, err := tx.Query(ctx, check.query, check.args...)
			if err != nil {
				return errors.New("cutover preflight query failed")
			}
			ok, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[bool])
			if err != nil {
				return errors.New("unreadable cutover preflight result")
			}
			if !ok {
				return errors.New(check.problem)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, projection := range [...]catalogProjection{relations, keys, tracking} {
		if err := s.checkedStatement(tx, func(ctx context.Context) error {
			return projection.check(ctx, tx, false)
		}); err != nil {
			return nil, err
		}
	}
	return &checkedCutover{s, tx, s.claim.attempt, s.identity}, nil
}

// Charge both the refresh and the reply, including the last read before
// handing the transaction on. Never grant a new budget between statements.
func (s *ownerSession) checkedStatement(tx pgx.Tx, run func(context.Context) error) error {
	w, err := s.before(tx, s.budget.installing)
	if err != nil {
		return err
	}
	ctx, cancel := w.callContext()
	defer cancel()
	statementErr := run(ctx)
	if _, err := s.budget.installing(); err != nil {
		return err
	}
	return statementErr
}
