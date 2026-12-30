package receiptcutover

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

func TestCutoverLaterMigrations(t *testing.T) {
	for _, state := range []string{"inert", "aborted", "installed"} {
		t.Run(state, func(t *testing.T) {
			m := migrationClone(t, state)
			m.syntheticRoundTrip(t)
		})
	}
}

func TestCutoverGrantMigration(t *testing.T) {
	files, _ := migrationSource(t)
	names, err := fs.Glob(files, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	targets, err := fs.Glob(files, "*_account_member_forge_identity.up.sql")
	if err != nil || len(targets) != 1 {
		t.Fatalf("expected one grant migration, got %v: %v", targets, err)
	}
	i := slices.Index(names, targets[0])
	if i < 1 {
		t.Fatal("missing grant migration predecessor")
	}
	version := func(name string) int {
		prefix, _, _ := strings.Cut(name, "_")
		n, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	target, previous := version(names[i]), version(names[i-1])
	// Cap up at the actual grant boundary even after later migrations land.
	for name := range files {
		if version(name) > target {
			delete(files, name)
		}
	}
	for _, state := range []string{"inert", "aborted", "installed"} {
		t.Run(state, func(t *testing.T) {
			m := migrationClone(t, state)
			m.rewindTo(t, previous)
			check := func(want int) {
				t.Helper()
				if got := value[int](t, m.reader, `SELECT count(*) FROM pg_attribute WHERE NOT attisdropped AND (
					(attrelid='public.account_members'::regclass AND attname='grant_revision') OR
					(attrelid='public.sessions'::regclass AND attname='admitted_grant_id'))`); got != want {
					t.Fatalf("grant migration columns = %d, want %d", got, want)
				}
			}
			check(0)
			m.step(t, target, false, func() error { return postgres.MigrateUpFS(files, m.dsn) })
			check(2)
		})
	}
}

type migrationFixture struct {
	*fixture
	tip       int
	args      pgx.NamedArgs
	installed bool
	evidence  string
}

func migrationClone(t *testing.T, state string) *migrationFixture {
	t.Helper()
	db := newFixture(t)
	_, tip := migrationSource(t)
	run := createOldRun(t, db.writer, "running")
	args := seedProbes(t, db.writer, run.ID, tip)
	switch state {
	case "installed":
		publishAttempt(t, db, newDriverTrial(t, db), false)
	case "aborted":
		// Roll back both lifted barriers, the observation and a working
		// attachment. A later migration must see none of those changes.
		a := newDriverTrial(t, db)
		p := &installProbe{after: createTracker, witness: func() error { return errors.New("abort after attachment") }}
		a.driver.transaction = func(tx pgx.Tx) pgx.Tx { p.Tx = tx; return p }
		checkRefusal(t, db, a, "install: cutover tracker creation failed", createTracker)
		if !p.witnessed {
			t.Fatal("missing successful CREATE TRIGGER before forced abort")
		}
	}
	execSQL(t, db.reader, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	m := &migrationFixture{fixture: db, tip: tip, args: args, installed: state == "installed"}
	m.evidence = m.cutoverIdentity(t)
	m.enterTerminal(t, m.installed)
	m.checkState(t, tip)
	return m
}

// Pin the initial identities across *all* steps, including intervening run
// writes. A definition-identical replacement or same-value rewrite counts.
func (m *migrationFixture) cutoverIdentity(t *testing.T) string {
	t.Helper()
	return value[string](t, m.reader, `SELECT json_build_array(
		(SELECT json_agg(json_build_array(o.tableoid,o.xmin,o)) FROM public.receipt_cutover_observation o),
		(SELECT json_agg(json_build_array(g.xmin,g) ORDER BY g.oid) FROM pg_trigger g
		 WHERE tgrelid='public.receipt_cutover_observation'::regclass
		 OR (tgrelid='public.runs'::regclass AND tgname='track_terminal')))::text`)
}

func (m *migrationFixture) checkState(t *testing.T, version int) {
	t.Helper()
	if !cleanJournal(t, m.reader, version) || m.cutoverIdentity(t) != m.evidence {
		t.Fatalf("expected clean %d with unchanged observation and triggers", version)
	}
	// Check ACLs, all barriers and bindings in the original release state,
	// even when unrelated catalog sections change during a real down.
	for _, p := range []catalogProjection{relations, keys, tracking} {
		if err := p.check(t.Context(), m.reader, m.installed); err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
	}
	probe := barrierProbes()[0]
	if _, err := m.writer.Exec(t.Context(), probe.insert, m.args); !probe.rejected(err, "operator_action_receipts_inert") {
		t.Fatalf("version %d: expected 0137 receipt barrier, got %v", version, err)
	}
}

func (m *migrationFixture) enterTerminal(t *testing.T, track bool) {
	t.Helper()
	id := m.args["run"]
	if !value[bool](t, m.writer, `UPDATE public.runs SET state='failed'
		WHERE id=$1 AND state='running' RETURNING state='failed'`, id) {
		t.Fatal("run did not enter terminal state")
	}
	if !value[bool](t, m.reader, `SELECT r.state='failed' AND
		(SELECT count(*)=CASE WHEN $2 THEN 1 ELSE 0 END AND
		 count(*) FILTER (WHERE k.run_id=r.id AND k.xmin=r.xmin AND isfinite(k.terminal_since))=count(*)
		 FROM public.run_terminal_clocks k)
		FROM public.runs r WHERE id=$1`, id, track) {
		t.Fatalf("expected committed transition with tracking=%t", track)
	}
}

// Compare before making another write. The synthetic steps should change
// only the journal in public. Real migrations can change unrelated tables,
// so compare protected data and recheck the catalog projections separately.
// Carry one committed clock across each step.
func (m *migrationFixture) step(t *testing.T, version int, synthetic bool, apply func() error) {
	t.Helper()
	before := snapshot(t, m.fixture)
	if err := apply(); err != nil {
		t.Fatalf("migration to %d: %v", version, err)
	}
	after := snapshot(t, m.fixture)
	if synthetic {
		before.requireChanges(t, after, "schema_migrations")
	} else {
		for _, section := range []string{"runs", "receipt_expiry_progress", "operator_action_receipts",
			"run_terminal_clocks", "receipt_cutover_observation", "audit_entries", "sequences"} {
			if before[section] != after[section] {
				t.Fatalf("migration to %d changed %s", version, section)
			}
		}
	}
	execSQL(t, m.writer, "UPDATE public.runs SET state='running' WHERE id=$1 AND state='failed'", m.args["run"])
	if !value[bool](t, m.reader, `SELECT state='running' AND NOT EXISTS (SELECT FROM public.run_terminal_clocks)
		FROM public.runs WHERE id=$1`, m.args["run"]) {
		t.Fatalf("version %d did not reopen clockless", version)
	}
	m.enterTerminal(t, m.installed)
	m.checkState(t, version)
	t.Logf("clean %d tracking=%t, preserved evidence and checked reopen/re-entry", version, m.installed)
}

func (m *migrationFixture) syntheticRoundTrip(t *testing.T) {
	t.Helper()
	files, tip := nextMigration(t, "")
	name := fmt.Sprintf("%04d_second", tip+2)
	up := func() error { return postgres.MigrateUpFS(files, m.dsn) }
	down := func() error { return downFromSource(files, m.dsn) }
	for _, step := range []struct {
		offset int
		apply  func() error
	}{{1, up}, {2, up}, {1, down}, {0, down}} {
		if step.offset == 2 {
			files[name+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE cutover_next.second_step(id integer)")}
			files[name+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE cutover_next.second_step")}
		}
		m.step(t, tip+step.offset, true, step.apply)
		if !value[bool](t, m.reader, `SELECT (to_regnamespace('cutover_next') IS NOT NULL)=$1
			AND (to_regclass('cutover_next.first_step') IS NOT NULL)=$1
			AND (to_regclass('cutover_next.second_step') IS NOT NULL)=$2`, step.offset > 0, step.offset == 2) {
			t.Fatalf("wrong synthetic sentinels at %d", tip+step.offset)
		}
	}
}

// Like postgres_test.downThrough, follow the embedded contiguous version
// series. Check the actual journal at each boundary and stop on any failure.
func (m *migrationFixture) rewindTo(t *testing.T, stop int) {
	t.Helper()
	if !cleanJournal(t, m.reader, m.tip) {
		t.Fatalf("expected clean release %d", m.tip)
	}
	for version := m.tip; version > stop; version-- {
		m.step(t, version-1, false, func() error { return postgres.MigrateDown(m.dsn) })
	}
}

const (
	attached139 = "0139 down: missing or attached fishhawk_track_run_terminal_clock()"
	nonempty138 = "0138 down: run_terminal_clocks is not empty"
	lifted138   = "0138 down: missing or invalid run_terminal_clocks_inert barrier"
)

func TestCutoverDowns(t *testing.T) {
	installed := migrationClone(t, "installed")
	definition := installed.liveTracker(t)
	files, _ := migrationSource(t)
	clockBody := files["0138_run_terminal_clocks.down.sql"].Data
	t.Run("installed", func(t *testing.T) {
		installed.syntheticRoundTrip(t)
		installed.rewindTo(t, 139)
		installed.step(t, installed.tip, false, func() error { return postgres.MigrateUp(installed.dsn) })
		installed.rewindTo(t, 139)
		t.Run("0138-savepoint", func(t *testing.T) { installed.probeClockDown(t, clockBody) })
		// A failed 0139 leaves dirty 138. Never attempt the next down on it.
		installed.refuseDown(t, 139, files["0139_receipt_cutover_observation.down.sql"].Data, attached139)
	})
	for _, tc := range []struct {
		name, reason string
		clock        bool
	}{{"0138-with-clock", nonempty138, true}, {"0138-without-clock", lifted138, false}} {
		t.Run(tc.name, func(t *testing.T) {
			m := migrationClone(t, "inert")
			m.rewindTo(t, 139)
			if err := postgres.MigrateDown(m.dsn); err != nil {
				t.Fatal(err)
			}
			if !cleanJournal(t, m.reader, 138) || !value[bool](t, m.reader, `SELECT
				to_regclass('public.receipt_cutover_observation') IS NULL
				AND to_regprocedure('public.fishhawk_reject_cutover_observation_change()') IS NULL`) {
				t.Fatal("expected real 0139 reversal to clean 138")
			}
			// Reproduce only the committed 0138 part of the verified delta.
			execSQL(t, m.writer, "BEGIN; "+permitClocks+"; "+definition.trigger+"; COMMIT")
			if m.liveTracker(t) != definition || !value[bool](t, m.reader, `SELECT
				NOT EXISTS (SELECT FROM public.run_terminal_clocks)
				AND NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass
					AND conname='run_terminal_clocks_inert')`) {
				t.Fatal("clean 138 clone did not reproduce the installed clock delta")
			}
			if tc.clock {
				execSQL(t, m.writer, "UPDATE public.runs SET state='running' WHERE id=$1", m.args["run"])
				m.enterTerminal(t, true)
			}
			m.refuseDown(t, 138, clockBody, tc.reason)
		})
	}
}

type trackerDefinition struct{ trigger, routine string }

func (m *migrationFixture) liveTracker(t *testing.T) trackerDefinition {
	t.Helper()
	var d trackerDefinition
	if err := m.reader.QueryRow(t.Context(), `SELECT pg_get_triggerdef(oid),pg_get_functiondef(tgfoid)
		FROM pg_trigger WHERE tgrelid='public.runs'::regclass AND tgname='track_terminal'
		AND tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure AND tgenabled='O'`).
		Scan(&d.trigger, &d.routine); err != nil {
		t.Fatal(err)
	}
	return d
}

func checkDownError(t *testing.T, err error, reason string) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != reason ||
		pg.Detail != "Stop and check the actual schema and migration journal separately." {
		t.Fatalf("expected P0001 %q with recovery advice, got %v", reason, err)
	}
}

func (m *migrationFixture) refuseDown(t *testing.T, version int, body []byte, reason string) {
	t.Helper()
	if !cleanJournal(t, m.reader, version) {
		t.Fatalf("expected clean %d before down", version)
	}
	before := snapshot(t, m.fixture)
	err := postgres.MigrateDown(m.dsn)
	var failure database.Error
	if !errors.As(err, &failure) || !bytes.Equal(failure.Query, body) {
		t.Fatalf("refusal did not come from the embedded %04d down: %T", version, err)
	}
	checkDownError(t, failure.OrigErr, reason)
	before.requireChanges(t, snapshot(t, m.fixture), "schema_migrations")
	if !value[bool](t, m.reader, `SELECT count(*)=1 AND bool_and(version=$1 AND dirty) FROM public.schema_migrations`, version-1) {
		t.Fatalf("expected dirty %d after refusal", version-1)
	}
	t.Logf("P0001 %s, only journal changed to dirty %d", reason, version-1)
}

// The real chain cannot reach 0138 with the observation present. Simulate
// its prerequisite marker inside a rollback-only savepoint on clean 139.
func (m *migrationFixture) probeClockDown(t *testing.T, body []byte) {
	t.Helper()
	before := snapshot(t, m.fixture)
	_, release := peerTransaction(t, m.writer)
	execSQL(t, m.writer, `SAVEPOINT clock_down;
		UPDATE public.schema_migrations SET version=137, dirty=true WHERE version=139 AND NOT dirty`)
	_, err := m.writer.Exec(t.Context(), string(body))
	checkDownError(t, err, nonempty138)
	execSQL(t, m.writer, "ROLLBACK TO clock_down; RELEASE clock_down")
	if !cleanJournal(t, m.writer, 139) {
		t.Fatal("savepoint did not restore clean 139")
	}
	release()
	before.requireChanges(t, snapshot(t, m.fixture))
}
