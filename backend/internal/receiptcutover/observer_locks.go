package receiptcutover

import (
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Scan all rows, including the last protocol reply, inside one interval.
// The callback owns only the decoded values. Discard them on any error.
func (s *receiptObsSession) receiptObsRead(sql string, scan func(pgx.Rows) error, args ...any) (receiptObsInterval, error) {
	return s.receiptObsBracket(func() error {
		rows, err := s.q.Query(s.ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}

// Resolving names in the catalogs avoids opening any excluded heap.
const receiptObsInventorySQL = `SELECT d.oid, c.relname, c.oid
	FROM pg_catalog.pg_database d CROSS JOIN pg_catalog.pg_class c
	WHERE d.datname=pg_catalog.current_database()
	AND c.relnamespace='public'::regnamespace AND c.relkind='r' AND c.relpersistence='p'
	AND c.relname IN ('schema_migrations','runs','operator_action_receipts',
		'run_terminal_clocks','receipt_cutover_observation')
	ORDER BY c.relname COLLATE "C"`

type receiptObsInventory struct {
	database uint32
	heaps    map[string]uint32
}

func (s *receiptObsSession) receiptObsInventory() (receiptObsInventory, error) {
	names := [...]string{"operator_action_receipts", "receipt_cutover_observation", "run_terminal_clocks", "runs", "schema_migrations"}
	inv := receiptObsInventory{heaps: make(map[string]uint32)}
	seen := make(map[uint32]bool)
	_, err := s.receiptObsRead(receiptObsInventorySQL, func(row pgx.Rows) error {
		var db, oid uint32
		var name string
		if err := row.Scan(&db, &name, &oid); err != nil {
			return err
		}
		i := len(inv.heaps)
		if i >= len(names) || name != names[i] || oid == 0 || seen[oid] ||
			db == 0 || (i > 0 && db != inv.database) {
			return receiptObsFailure(nil)
		}
		inv.database, inv.heaps[name], seen[oid] = db, oid, true
		return nil
	})
	if err != nil || len(inv.heaps) != len(names) {
		return receiptObsInventory{}, receiptObsFailure(err)
	}
	return inv, nil
}

// Never predicate absence on a match to the expected start, login or
// database. A recycled PID or masked row invalidates the whole check.
const receiptObsActivitySQL = `SELECT pid, datid, usename, backend_start, coalesce(backend_xid::text,'')
	FROM pg_catalog.pg_stat_activity WHERE pid=$1`

type receiptObsBackend struct {
	pid, database uint32
	login         string
	start         time.Time
}

type receiptObsActivity struct {
	backend receiptObsBackend
	xid     string
	present bool
}

func (s *receiptObsSession) receiptObsActivity(database uint32) (receiptObsActivity, receiptObsInterval, error) {
	var a receiptObsActivity
	span, err := s.receiptObsRead(receiptObsActivitySQL, func(row pgx.Rows) error {
		var start pgtype.Timestamptz
		b := &a.backend
		if err := row.Scan(&b.pid, &b.database, &b.login, &start, &a.xid); err != nil {
			return err
		}
		b.start = start.Time.UTC()
		if a.present || !receiptObsFinite(start) ||
			*b != (receiptObsBackend{s.owner.PID, database, s.owner.SessionUser, s.owner.BackendStart.UTC()}) {
			return receiptObsFailure(nil)
		}
		a.present = true
		return nil
	}, s.owner.PID)
	return a, span, err
}

// Count *every* row for the PID. In particular no activity join, database,
// mode or granted filter may discard a waiter, upgrade, transaction lock
// or session advisory lock. A missing stream is never a successful zero.
const receiptObsLocksSQL = `WITH held AS MATERIALIZED (
	SELECT * FROM pg_catalog.pg_locks WHERE pid=$1
)
SELECT true, count(*), 0::integer, '', 0::oid, 0::oid, '', false, '', '', 0::bigint, 0::smallint FROM held
UNION ALL
SELECT false, 0, pid, locktype, coalesce(database,0), coalesce(relation,0), mode, granted,
	coalesce(virtualtransaction,''), coalesce(transactionid::text,''),
	coalesce((classid::bigint << 32) | objid::bigint,0), coalesce(objsubid,0)
FROM held`

type receiptObsLock struct {
	pid                uint32
	kind               string
	database, relation uint32
	mode               string
	granted            bool
	virtual, xid       string
	key                int64
	subID              int16
}

func (s *receiptObsSession) receiptObsLocks() ([]receiptObsLock, error) {
	var locks []receiptObsLock
	var total int64
	var summarized bool
	_, err := s.receiptObsRead(receiptObsLocksSQL, func(row pgx.Rows) error {
		var summary bool
		var n int64
		var l receiptObsLock
		if err := row.Scan(&summary, &n, &l.pid, &l.kind, &l.database, &l.relation, &l.mode, &l.granted,
			&l.virtual, &l.xid, &l.key, &l.subID); err != nil {
			return err
		}
		if summary {
			if summarized {
				return receiptObsFailure(nil)
			}
			summarized, total = true, n
		} else {
			locks = append(locks, l)
		}
		return nil
	}, s.owner.PID)
	if err != nil || !summarized || total != int64(len(locks)) {
		return nil, receiptObsFailure(err)
	}
	return locks, nil
}

// The owner has one top-level transaction and no savepoints. A relation
// grant alone could have been lost and reacquired by the same backend.
type receiptObsGrant struct {
	backend receiptObsBackend
	lock    receiptObsLock
	xid     string
}

func (g receiptObsGrant) receiptObsContinuous(next receiptObsGrant) bool {
	return g != (receiptObsGrant{}) && g == next
}

func receiptObsHeld(before, after receiptObsActivity, runs uint32, locks []receiptObsLock) receiptObsGrant {
	if !before.present || !after.present || before.xid == "" || before.xid != after.xid {
		return receiptObsGrant{}
	}
	b := before.backend
	var grant receiptObsLock
	var matches int
	for _, l := range locks {
		want := receiptObsLock{pid: b.pid, kind: "relation", database: b.database, relation: runs,
			mode: "ShareRowExclusiveLock", granted: true, virtual: l.virtual}
		if l == want {
			grant = l
			matches++
		}
	}
	if matches != 1 || grant.virtual == "" {
		return receiptObsGrant{}
	}
	xact := receiptObsLock{pid: b.pid, kind: "transactionid", mode: "ExclusiveLock", granted: true,
		virtual: grant.virtual, xid: before.xid}
	var transactions int
	for _, l := range locks {
		if l == xact {
			transactions++
		}
	}
	if transactions != 1 {
		return receiptObsGrant{}
	}
	return receiptObsGrant{b, grant, before.xid}
}

// Only a successful check with exited and outstanding == 0 proves
// clearance. Exit between the reads is pending. Reappearance is invalid.
type receiptObsCheck struct {
	exited, departed bool
	outstanding      int
	grant            receiptObsGrant
	interval         receiptObsInterval
}

func (s *receiptObsSession) receiptObsCheck() (receiptObsCheck, error) {
	inv, err := s.receiptObsInventory()
	if err != nil {
		return receiptObsCheck{}, err
	}
	before, first, err := s.receiptObsActivity(inv.database)
	if err != nil {
		return receiptObsCheck{}, err
	}
	locks, err := s.receiptObsLocks()
	if err != nil {
		return receiptObsCheck{}, err
	}
	after, last, err := s.receiptObsActivity(inv.database)
	if err != nil || (!before.present && after.present) {
		return receiptObsCheck{}, receiptObsFailure(err)
	}
	return receiptObsCheck{
		exited: !before.present && !after.present, departed: before.present && !after.present, outstanding: len(locks),
		grant:    receiptObsHeld(before, after, inv.heaps["runs"], locks),
		interval: receiptObsInterval{first.before, last.after},
	}, nil
}
