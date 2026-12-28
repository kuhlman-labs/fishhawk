package receiptcutover

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// acquire returns the transaction even on a partial acquisition so the
// caller can distinguish a confirmed rollback from a lost connection.
// Only a nil error permits preflight. Call release on every exit.
func (s *ownerSession) acquire() (pgx.Tx, error) {
	// Use the key pinned by migrationConfig. As in golang-migrate's pgx5
	// driver, this is a session lock taken before BEGIN.
	if err := s.takeLock(s.conn, "SELECT pg_catalog.pg_advisory_lock($1::bigint)", false, s.key); err != nil {
		return nil, err
	}

	w, err := s.before(s.conn, s.budget.acquiring)
	if err != nil {
		return nil, err
	}
	ctx, cancel := w.callContext()
	tx, err := s.conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	cancel()
	if err != nil {
		return nil, errors.New("cutover begin failed")
	}

	// Drain writers before inspecting evidence. Cover CREATE TRIGGER and
	// both ALTERs up front. Administrative DDL still requires external
	// exclusion. Recheck actual isolation on this transaction in preflight.
	locks := [...]string{
		"LOCK TABLE ONLY public.schema_migrations IN SHARE MODE",
		"LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE",
		"LOCK TABLE ONLY public.operator_action_receipts IN SHARE ROW EXCLUSIVE MODE",
		"LOCK TABLE ONLY public.run_terminal_clocks IN ACCESS EXCLUSIVE MODE",
		"LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE",
	}
	for i, sql := range locks {
		if err := s.takeLock(tx, sql, i == len(locks)-1); err != nil {
			return tx, err
		}
	}
	return tx, nil
}

// Any later required lock or upgrade must use the same primitive. before
// re-enters acquisition on the original deadlines, invalidating older
// completion evidence. Only the last successful reply ends acquisition.
func (s *ownerSession) takeLock(q sessionSQL, sql string, last bool, args ...any) error {
	w, err := s.before(q, s.budget.acquiring)
	if err != nil {
		return err
	}
	ctx, cancel := w.callContext()
	defer cancel()
	_, lockErr := q.Exec(ctx, sql, args...)
	if lockErr == nil && last {
		return s.budget.acquired()
	}
	if _, err := s.budget.acquiring(); err != nil {
		return err
	}
	if lockErr != nil {
		return fmt.Errorf("cutover lock failed: %s", sql)
	}
	return nil
}

// Pass nil before BEGIN or after transaction end. Keep migration exclusion
// through rollback, even on a partial acquisition. Discard the session
// rather than unlocking and reusing it.
func (s *ownerSession) release(tx pgx.Tx) error {
	defer s.close()
	if tx != nil {
		return rollbackSession(tx)
	}
	return nil
}
