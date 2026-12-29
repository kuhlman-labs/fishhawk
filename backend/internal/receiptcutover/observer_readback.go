package receiptcutover

import (
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const receiptObsVisibilitySQL = `SELECT
	pg_catalog.has_table_privilege('public.receipt_cutover_observation','SELECT'),
	pg_catalog.row_security_active('public.receipt_cutover_observation'),
	pg_catalog.current_setting('row_security')`

const receiptObsObservationSQL = `SELECT singleton, database_service, migration_version,
	observation_id, observed_at, backend_pid, backend_start, xmin::text
	FROM ONLY public.receipt_cutover_observation`

type receiptObsStatus string

const (
	receiptObsUnavailable receiptObsStatus = "unavailable"
	receiptObsMissing     receiptObsStatus = "missing"
	receiptObsMismatch    receiptObsStatus = "mismatch"
	receiptObsUnwitnessed receiptObsStatus = "unwitnessed"
	receiptObsMatched     receiptObsStatus = "matched"
)

type receiptObsReadback struct {
	status receiptObsStatus
	row    observationRow
	xmin   string
}

// Read only after clearance. Use separate autocommit statements on the
// verified session. Never filter out an unexpected second row.
func (s *receiptObsSession) receiptObsReadback(b receiptObsBinding, inserted time.Time, xid string) receiptObsReadback {
	var allowed, active bool
	var security string
	_, err := s.receiptObsBracket(func() error {
		return s.q.QueryRow(s.ctx, receiptObsVisibilitySQL).Scan(&allowed, &active, &security)
	})
	if err != nil || !allowed || active || security != "off" {
		return receiptObsReadback{status: receiptObsUnavailable}
	}

	var row observationRow
	var observed, start pgtype.Timestamptz
	var xmin string
	var count int
	_, err = s.receiptObsBracket(func() error {
		rows, err := s.q.Query(s.ctx, receiptObsObservationSQL)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := rows.Scan(&row.Singleton, &row.Service, &row.Version, &row.ID, &observed, &row.PID, &start, &xmin); err != nil {
				return err
			}
			count++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// A short stream cannot establish even absence.
		if rows.CommandTag().String() != "SELECT "+strconv.Itoa(count) {
			return receiptObsFailure(nil)
		}
		return nil
	})
	if err != nil {
		return receiptObsReadback{status: receiptObsUnavailable}
	}
	if count == 0 {
		return receiptObsReadback{status: receiptObsMissing}
	}
	row.Start = start.Time.UTC()
	want := observationRow{Singleton: true, Service: b.Attempt.Service, Version: b.Attempt.Release.Migration,
		ID: b.Attempt.ObservationID, PID: b.owner.PID, Start: b.owner.BackendStart.UTC()}
	if count != 1 || row != want || !receiptObsFinite(start) || !receiptObsFinite(observed) ||
		(!inserted.IsZero() && !observed.Time.Equal(inserted)) {
		return receiptObsReadback{status: receiptObsMismatch}
	}
	if xid == "" {
		return receiptObsReadback{status: receiptObsUnwitnessed}
	}
	if xmin != xid {
		return receiptObsReadback{status: receiptObsMismatch}
	}
	row.Observed = observed.Time
	return receiptObsReadback{receiptObsMatched, row, xmin}
}
