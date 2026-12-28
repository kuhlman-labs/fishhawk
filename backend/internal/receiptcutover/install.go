package receiptcutover

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	permitObservation = "ALTER TABLE ONLY public.receipt_cutover_observation DROP CONSTRAINT receipt_cutover_observation_inert"
	insertObservation = `INSERT INTO public.receipt_cutover_observation
		(singleton, database_service, migration_version, observation_id, observed_at, backend_pid, backend_start)
		VALUES (TRUE, $1, $2, $3, pg_catalog.clock_timestamp(), $4, $5)
		RETURNING singleton, database_service, migration_version, observation_id, observed_at, backend_pid, backend_start`
	permitClocks  = "ALTER TABLE ONLY public.run_terminal_clocks DROP CONSTRAINT run_terminal_clocks_inert"
	createTracker = `CREATE TRIGGER track_terminal AFTER INSERT OR UPDATE ON public.runs
		FOR EACH ROW EXECUTE FUNCTION public.fishhawk_track_run_terminal_clock()`
)

//go:embed installed.sql
var installedQuery string

type observationRow struct {
	Singleton bool
	Service   string
	Version   int64
	ID        uuid.UUID
	Observed  time.Time
	PID       uint32
	Start     time.Time
}

// install leaves the checked transaction open and its watchdog armed.
// The driver must sample the original budget again before sending COMMIT.
func (c checkedCutover) install() error {
	s, tx := c.session, c.tx
	a, id, window := c.attempt, c.identity, s.server
	ddl := func(sql, problem string) error {
		return s.checkedStatement(tx, func(ctx context.Context) error {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return errors.New(problem)
			}
			return nil
		})
	}
	if err := ddl(permitObservation, "cutover observation barrier change failed"); err != nil {
		return err
	}

	// Bind the values saved by preflight. Only the observation instant
	// comes from the insert, and the final read must match it exactly.
	args := []any{a.Service, a.Release.Migration, a.ObservationID, id.PID, id.BackendStart}
	var observed time.Time
	if err := s.checkedStatement(tx, func(ctx context.Context) error {
		rows, err := tx.Query(ctx, insertObservation, args...)
		if err != nil {
			return errors.New("cutover observation insert failed")
		}
		row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[observationRow])
		if err != nil {
			return errors.New("expected one readable cutover observation")
		}
		if rows.CommandTag().String() != "INSERT 0 1" {
			return errors.New("unexpected cutover insert count")
		}
		if !row.Singleton || row.Service != a.Service || row.Version != a.Release.Migration ||
			row.ID != a.ObservationID || row.PID != id.PID || !row.Start.Equal(id.BackendStart) {
			return errors.New("cutover observation mismatch")
		}
		if row.Observed.Before(window.sample) || !row.Observed.Before(window.cutoff) {
			return errServerTime
		}
		observed = row.Observed
		return nil
	}); err != nil {
		return err
	}

	if err := ddl(permitClocks, "cutover clock barrier change failed"); err != nil {
		return err
	}
	if err := ddl(createTracker, "cutover tracker creation failed"); err != nil {
		return err
	}
	for _, projection := range [...]catalogProjection{relations, keys, tracking} {
		if err := s.checkedStatement(tx, func(ctx context.Context) error {
			return projection.check(ctx, tx, true)
		}); err != nil {
			return err
		}
	}

	return s.checkedStatement(tx, func(ctx context.Context) error {
		rows, err := tx.Query(ctx, installedQuery, append(args, observed, window.cutoff)...)
		if err != nil {
			return errors.New("cutover final query failed")
		}
		type result struct {
			Intact, Timely bool
			CheckedAt      time.Time
		}
		r, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[result])
		if err != nil {
			return errors.New("unreadable cutover final result")
		}
		if !r.Intact {
			return errors.New("cutover installed data mismatch")
		}
		if !r.Timely || r.CheckedAt.Before(observed) || !r.CheckedAt.Before(window.cutoff) {
			return errServerTime
		}
		return nil
	})
}
