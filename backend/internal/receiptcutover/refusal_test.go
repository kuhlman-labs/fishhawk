package receiptcutover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	journalLock     = "LOCK TABLE ONLY public.schema_migrations IN SHARE MODE"
	clockLock       = "LOCK TABLE ONLY public.run_terminal_clocks IN ACCESS EXCLUSIVE MODE"
	observationRead = "FROM ONLY public.receipt_cutover_observation"
)

// Match the whole pgx trace. A premature ALTER followed by a perfect
// rollback would be invisible even to the independent xmin snapshots.
func refusalTrace(t traceReporter, a *driverTrial, last, recheck string) {
	t.Helper()
	want := []string{sessionQuery}
	if last != "startup" {
		for _, q := range []string{
			"SELECT pg_catalog.pg_advisory_lock($1::bigint)", "begin isolation level read committed",
			journalLock, "LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE",
			"LOCK TABLE ONLY public.operator_action_receipts IN SHARE ROW EXCLUSIVE MODE",
			clockLock, "LOCK TABLE ONLY public.receipt_cutover_observation IN ACCESS EXCLUSIVE MODE",
			sessionQuery, lockedHeapsQuery, "has_table_privilege", "row_security_active", journalQuery,
			observationRead, "FROM ONLY public.operator_action_receipts", "FROM ONLY public.run_terminal_clocks",
			relationQuery, keyQuery, trackingQuery, permitObservation, insertObservation,
			permitClocks, createTracker, relationQuery, keyQuery, trackingQuery, installedQuery, "COMMIT",
		} {
			if q != sessionQuery {
				want = append(want, refreshQuery)
			}
			sql := q
			switch q {
			case sessionQuery:
				sql = recheck
			case "has_table_privilege":
				sql = "SELECT count(*) FILTER (WHERE pg_catalog.has_table_privilege(oid,'SELECT'))=4" + evidenceHeaps
			case "row_security_active":
				sql = "SELECT count(*) FILTER (WHERE NOT pg_catalog.row_security_active(oid))=4" + evidenceHeaps
			case observationRead, "FROM ONLY public.operator_action_receipts", "FROM ONLY public.run_terminal_clocks":
				sql = "SELECT NOT EXISTS (SELECT " + q + ")"
			}
			want = append(want, sql)
			if q == last {
				break
			}
		}
		if last != "COMMIT" {
			want = append(want, "rollback")
		}
	}
	for i, q := range a.queries {
		if i >= len(want) || q != want[i] || a.deadlineAt(i).IsZero() {
			t.Fatalf("unexpected or unbounded statement %d: %.65q, expected stop at %.45q, %s", i+1, q, last, a.completed.Load())
		}
	}
	if len(a.queries) != len(want) {
		t.Fatalf("stopped after %d statements, want %d through %.45q, %s", len(a.queries), len(want), last, a.completed.Load())
	}
}

func deniedClaim(t *testing.T, db *fixture, a *driverTrial, problem string, claims, grants int32) {
	t.Helper()
	before := snapshot(t, db)
	r, err := a.run(t.Context())
	requireDenied(t, a, r, err, problem, claims, grants)
	before.requireChanges(t, snapshot(t, db))
}

func requireDenied(t *testing.T, a *driverTrial, r result, err error, problem string, claims, grants int32) {
	t.Helper()
	if a.auth.claims.Load() != claims || a.auth.grants.Load() != grants || a.auth.reads.Load() != 0 ||
		a.b != nil || a.dials.Load() != 0 || len(a.queries) != 0 || r != (result{Outcome: refused}) {
		t.Fatalf("claim boundary crossed: claims=%d grants=%d reads=%d dials=%d SQL=%d, %s",
			a.auth.claims.Load(), a.auth.grants.Load(), a.auth.reads.Load(), a.dials.Load(), len(a.queries), a.completed.Load())
	}
	requireOutcome(t, r, err, refused, "claim: "+problem)
}

// db is always the unfiltered observer, even for restricted owner trials.
func checkRefusal(t *testing.T, db *fixture, a *driverTrial, problem, last string) {
	t.Helper()
	if last == "startup" {
		// A startup refusal may precede VerifyService. Capture the PID and
		// start independently without adding a query to the owner's trace.
		a.configure = func(cfg *pgx.ConnConfig) {
			cfg.AfterConnect = func(ctx context.Context, c *pgconn.PgConn) error {
				a.id.PID = c.PID()
				return db.reader.QueryRow(ctx, "SELECT backend_start FROM pg_stat_activity WHERE pid=$1", a.id.PID).Scan(&a.id.BackendStart)
			}
		}
	}
	before := snapshot(t, db)
	r, err := a.run(t.Context())
	refusalTrace(t, a, last, sessionQuery)
	complete := last != "startup" && last != journalLock && last != clockLock
	rollbacks := 1
	if last == "startup" {
		rollbacks = 0
	}
	a.checkExit(t, db, r, complete, 0, rollbacks)
	before.requireChanges(t, snapshot(t, db))
	requireOutcome(t, r, err, aborted, problem)
	var reads int32
	if complete {
		reads = 1
	}
	if a.auth.reads.Load() != reads {
		t.Fatalf("authority rechecks=%d, want %d, %s", a.auth.reads.Load(), reads, a.completed.Load())
	}
}

func TestCutoverRefusals(t *testing.T) {
	db := newFixture(t)
	seedDriverHistory(t, db.writer, createOldRun(t, db.writer, "running").ID)
	t.Run("input", func(t *testing.T) { refusalInputs(t, db) })
	t.Run("proof", func(t *testing.T) { refusalProofs(t, db) })
	t.Run("session", func(t *testing.T) { refusalSession(t, db) })
	t.Run("database", refusalDatabase)
	t.Run("installed", func(t *testing.T) {
		db := newFixture(t)
		publishAttempt(t, db, newDriverTrial(t, db), false)
		checkRefusal(t, db, newDriverTrial(t, db), "preflight: existing cutover observation", observationRead)
	})
	t.Run("drift", refusalDrifts)
}

func refusalInputs(t *testing.T, db *fixture) {
	invalid := func(t *testing.T, a *driverTrial, problem string) {
		t.Helper()
		a.authorize(t)
		deniedClaim(t, db, a, problem, 0, 0)
	}
	for name, service := range map[string]string{
		"empty": "", "blank": "  ", "leading": " west", "trailing": "west ", "control": "w\x1fest",
		"nul": "w\x00est", "delete": "w\x7fest", "utf8": "w\xffest",
	} {
		t.Run("service/"+name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.seedService(t, service)
			invalid(t, a, "invalid database service")
		})
	}
	for _, edge := range " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000" {
		t.Run(fmt.Sprintf("edge/%U", edge), func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.seedService(t, "west"+string(edge))
			invalid(t, a, "invalid database service")
		})
	}
	for name, id := range map[string]string{"missing": "", "nil": uuid.Nil.String(), "malformed": "invalid", "compact": strings.Repeat("a", 32)} {
		t.Run("id/"+name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.input.ObservationID = id
			a.want.ObservationID, _ = uuid.Parse(id)
			invalid(t, a, "invalid observation ID")
		})
	}
	for _, field := range []string{"acquisition", "total"} {
		for _, tc := range invalidLimits() {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				a := newDriverTrial(t, db)
				if field == "acquisition" {
					a.input.Acquisition, a.want.Acquisition = tc.raw, tc.converted
				} else {
					a.input.Total, a.want.Total = tc.raw, tc.converted
				}
				invalid(t, a, "invalid "+field+" limit")
			})
		}
	}
	for _, tc := range []struct{ name, version, sha string }{
		{"missing-version", "", releaseSHA}, {"missing-sha", "v1.2.3", ""},
		{"dev", "dev", releaseSHA}, {"unknown", "v1.2.3", "unknown"},
		{"ci", "ci-123", releaseSHA}, {"short-sha", "v1.2.3", "0123456"},
		{"zero-sha", "v1.2.3", strings.Repeat("0", 40)},
	} {
		t.Run("release/"+tc.name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.driver.source.version, a.driver.source.gitSHA = tc.version, tc.sha
			a.want.Release.Version, a.want.Release.GitSHA = tc.version, tc.sha
			invalid(t, a, "invalid release stamps")
		})
	}
	const up, down = "0140_tip.up.sql", "0140_tip.down.sql"
	for _, tc := range []struct {
		name, problem string
		files         fs.FS
		tip           int64
	}{
		{"missing", "missing migration inventory", nil, 0},
		{"unreadable", "unreadable migration inventory", os.DirFS(t.TempDir() + "/absent"), 0},
		{"empty", "missing post-0139 migration", migrationFiles(), 0},
		{"down-only", "missing post-0139 migration", migrationFiles(down), 0},
		{"at-139", "missing post-0139 migration", migrationFiles("139_old.up.sql", "139_old.down.sql"), 139},
		{"below-139", "missing post-0139 migration", migrationFiles("138_old.up.sql", "138_old.down.sql"), 138},
		{"bad-name", "invalid migration file", migrationFiles(up, down, "abc_bad.up.sql"), 140},
		{"bad-direction", "invalid migration file", migrationFiles(up, down, "141_extra.side.sql"), 140},
		{"directory", "invalid migration file", migrationFiles(up, down, "141_dir.up.sql/x"), 140},
		{"overflow", "invalid migration number", migrationFiles(up, down, "9223372036854775808_bad.up.sql"), 140},
		{"zero", "invalid migration number", migrationFiles(up, down, "0_bad.up.sql"), 140},
		{"duplicate-hidden", "duplicate migration version", migrationFiles(up, down, "0140_earlier.up.sql"), 140},
		{"duplicate-up", "duplicate migration version", migrationFiles(up, down, "140_tip.up.sql"), 140},
		{"duplicate-down", "duplicate migration version", migrationFiles(up, down, "0140_other.down.sql"), 140},
		{"unpaired-tip", "unpaired migration", migrationFiles(up, down, "0141_new.up.sql"), 141},
		{"orphan-down", "unpaired migration", migrationFiles(up, down, "0141_new.down.sql"), 140},
		{"wrong-name", "unpaired migration", migrationFiles(up, "0140_other.down.sql"), 140},
		{"wrong-prefix", "unpaired migration", migrationFiles(up, "140_tip.down.sql"), 140},
	} {
		t.Run("release/"+tc.name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.driver.source.files, a.want.Release.Migration = tc.files, tc.tip
			invalid(t, a, tc.problem)
		})
	}
}

func refusalProofs(t *testing.T, db *fixture) {
	for name, omit := range map[string]func(*trust){
		"authority": func(p *trust) { p.Authority = nil },
		"owner":     func(p *trust) { p.Owner = nil },
		"issuer":    func(p *trust) { p.Issuer = " " },
	} {
		t.Run("absent/"+name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			omit(&a.proof)
			deniedClaim(t, db, a, "missing cutover trust", 0, 0)
		})
	}
	cases := evidenceDefects()
	for _, tc := range tupleDefects() {
		for mode, change := range map[string]func(*attempt){"omit": tc.omit, "mismatch": tc.mismatch} {
			cases = append(cases, replyDefect(mode+"/"+tc.name, "authorized attempt mismatch", func(r *reservation) { change(&r.Attempt) }))
		}
	}
	for _, tc := range cases {
		t.Run("claim/"+tc.name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			tc.apply(a.claimFixture)
			deniedClaim(t, db, a, tc.problem, 1, 1)
		})
	}
	cases = append(cases,
		replyDefect("replaced-observer", "invalid issuer or designated observer", func(r *reservation) { r.Observer = "other" }),
		evidenceDefect{"unknown", "authority recheck failed", func(f *claimFixture) {
			f.auth.reply = func(*reservation) error { return errors.New("lost read") }
		}},
	)
	for _, tc := range cases {
		t.Run("drained/"+tc.name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
				tc.apply(a.claimFixture)
				return tx
			}
			checkRefusal(t, db, a, "preflight: "+tc.problem, sessionQuery)
		})
	}
	// A missing ledger entry is different from a faulty reply. Capture
	// the externally changed bytes here since checkExit normally requires
	// an intact reservation at return.
	for _, lost := range []string{"lost-service", "lost-record", "aborted"} {
		t.Run("drained/"+lost, func(t *testing.T) {
			a := newDriverTrial(t, db)
			var saved []byte
			a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
				a.auth.edit(t, func(s *testLedger) {
					switch lost {
					case "lost-service":
						delete(s.Last, a.want.Service)
					case "lost-record":
						delete(s.Consumed, a.want.ObservationID)
					case "aborted":
						s.Aborted[a.want.ObservationID] = true
					}
				})
				var err error
				saved, err = os.ReadFile(a.auth.path)
				if err != nil {
					t.Fatal(err)
				}
				return tx
			}
			before := snapshot(t, db)
			r, err := a.run(t.Context())
			refusalTrace(t, a, sessionQuery, sessionQuery)
			requireSessionExit(t, db, a.exitSession(t))
			requireLocks(t, db.reader, a.id.PID)
			before.requireChanges(t, snapshot(t, db))
			requireOutcome(t, r, err, aborted, "preflight: authority recheck failed")
			after, err := os.ReadFile(a.auth.path)
			if err != nil || !bytes.Equal(saved, after) || a.auth.claims.Load() != 1 || a.auth.grants.Load() != 1 || a.auth.reads.Load() != 1 ||
				a.dials.Load() != 1 || a.closes.Load() != 1 || r.PID != a.id.PID || !r.BackendStart.Equal(a.id.BackendStart) || !r.Acquisition.Complete {
				t.Fatalf("lost locked session evidence or changed revoked reservation: %v", err)
			}
		})
	}
	other := newFixture(t)
	for _, name := range []string{"missing-proof", "wrong-proof", "same-label-other-clone", "revoked"} {
		t.Run("service/"+name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			target := db
			switch name {
			case "missing-proof":
				a.proof.Owner = missingService{a}
			case "wrong-proof":
				a.owner.reader = other.reader
			case "same-label-other-clone":
				target, a.dsn = other, migrationURL(t, other)
			case "revoked":
				a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
					a.owner.reader = other.reader
					return tx
				}
				checkRefusal(t, db, a, "preflight: unverified database service", sessionQuery)
				return
			}
			checkRefusal(t, target, a, "connect: unverified database service", "startup")
		})
	}
}

// As in TestCutoverIdentity, perturb one field of the real second read.
// The session must be refused before even a read of the external ledger.
func refusalSession(t *testing.T, db *fixture) {
	const (
		missing   = "expected one readable cutover session"
		start     = "invalid cutover backend start"
		settings  = "unsafe cutover session settings"
		isolation = "cutover requires read committed"
	)
	for _, tc := range []struct{ name, old, replacement, want string }{
		{"missing", "WHERE a.pid=", "WHERE false AND a.pid=", missing},
		{"duplicate", "pg_stat_activity a", "pg_stat_activity a CROSS JOIN (VALUES (1),(2)) x(n)", missing},
		{"masked", "a.backend_start", "NULL::timestamptz", start},
		{"infinite", "a.backend_start", "'infinity'::timestamptz", start},
		{"negative-infinite", "a.backend_start", "'-infinity'::timestamptz", start},
		{"zero-start", "a.backend_start", "'0001-01-01 UTC'::timestamptz", start},
		{"wrong-start", "a.backend_start", "a.backend_start + interval '1 microsecond'", start},
		{"wrong-pid", "pg_catalog.pg_backend_pid()", "a.pid+1", "cutover handshake PID mismatch"},
		{"wrong-database", "pg_catalog.current_database()", "'other'::name", "cutover database mismatch"},
		{"wrong-login", "session_user", "'other'::name", "cutover owner mismatch"},
		{"effective-role", "current_user", "'other'::name", "cutover owner mismatch"},
		{"path", "pg_catalog.current_setting('search_path')", "'public'::text", settings},
		{"security", "pg_catalog.current_setting('row_security')", "'on'::text", settings},
		{"replica", "pg_catalog.current_setting('session_replication_role')", "'replica'::text", settings},
		{"local", "pg_catalog.current_setting('session_replication_role')", "'local'::text", settings},
		{"default-isolation", "pg_catalog.current_setting('default_transaction_isolation')", "'serializable'::text", isolation},
		{"read-uncommitted", "pg_catalog.current_setting('transaction_isolation')", "'read uncommitted'::text", isolation},
		{"repeatable-read", "pg_catalog.current_setting('transaction_isolation')", "'repeatable read'::text", isolation},
		{"serializable", "pg_catalog.current_setting('transaction_isolation')", "'serializable'::text", isolation},
		{"waits", "setting::integer ORDER BY", "0 ORDER BY", "cutover wait settings mismatch"},
		{"read-error", "a.backend_start", "a.missing_column", "cutover session query failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newDriverTrial(t, db)
			a.driver.transaction = func(tx pgx.Tx) pgx.Tx { return &evidenceTx{Tx: tx, old: tc.old, replacement: tc.replacement} }
			before := snapshot(t, db)
			r, err := a.run(t.Context())
			refusalTrace(t, a, sessionQuery, strings.Replace(sessionQuery, tc.old, tc.replacement, 1))
			a.checkExit(t, db, r, true, 0, 1)
			before.requireChanges(t, snapshot(t, db))
			requireOutcome(t, r, err, aborted, "preflight: "+tc.want)
			if a.auth.reads.Load() != 0 {
				t.Fatal("rechecked authority despite invalid session")
			}
		})
	}
}

func refusalDatabase(t *testing.T) {
	_, tip := migrationSource(t)
	for _, tc := range preflightDrifts() {
		t.Run(tc.name, func(t *testing.T) {
			db := newFixture(t)
			if tc.sql != "" {
				execSQL(t, db.writer, tc.sql)
			}
			a := newDriverTrial(t, db)
			if tc.want == "" {
				if tc.name == "unrelated" {
					a.want.Total, a.want.Acquisition = a.want.Acquisition, a.want.Total
					a.input.Total, a.input.Acquisition = a.input.Acquisition, a.input.Total
					a.authorize(t)
				}
				publishAttempt(t, db, a, false)
				return
			}
			checkRefusal(t, db, a, "preflight: "+tc.want, tc.last)
		})
	}
	t.Run("missing", func(t *testing.T) {
		db := newFixture(t)
		execSQL(t, db.writer, "DROP TABLE public.schema_migrations")
		checkRefusal(t, db, newDriverTrial(t, db), "acquire: cutover lock failed: "+journalLock, journalLock)
	})
	t.Run("matching-other-journal", func(t *testing.T) {
		db := newFixture(t)
		execSQL(t, db.writer, "UPDATE public.schema_migrations SET version=version+1")
		a := newDriverTrial(t, db)
		files, _ := migrationSource(t)
		next := fmt.Sprintf("%04d_other", tip+1)
		for name, file := range migrationFiles(next+".up.sql", next+".down.sql") {
			files[name] = file
		}
		a.driver.source.files = files
		a.want.Release.Migration++
		a.authorize(t)
		// Only the running build changes. The authorization and the
		// clean journal still agree on the other version after drain.
		a.driver.transaction = func(tx pgx.Tx) pgx.Tx {
			delete(files, next+".up.sql")
			delete(files, next+".down.sql")
			return tx
		}
		checkRefusal(t, db, a, "preflight: "+wantRelease, sessionQuery)
	})
	t.Run("isolation", func(t *testing.T) {
		db := newFixture(t)
		for _, level := range []string{"read uncommitted", "repeatable read", "serializable"} {
			t.Run(level, func(t *testing.T) {
				a := newDriverTrial(t, db)
				a.dsn = migrationURL(t, db) + "&default_transaction_isolation=" + strings.ReplaceAll(level, " ", "%20")
				checkRefusal(t, db, a, "connect: cutover requires read committed", "startup")
			})
		}
	})
	for _, probe := range barrierProbes() {
		t.Run("evidence/"+probe.table, func(t *testing.T) {
			db := newFixture(t)
			plantEvidence(t, db, probe, tip)
			want := map[string]string{
				keyObservation: "existing cutover observation",
				keyReceipts:    "existing operator receipts",
				keyClocks:      "existing terminal clocks",
			}
			checkRefusal(t, db, newDriverTrial(t, db), "preflight: "+want[probe.table], "FROM ONLY public."+probe.table)
		})
	}
	for _, name := range []string{"filtered", "no-select"} {
		t.Run("visibility/"+name, func(t *testing.T) {
			db := newFixture(t)
			if name == "filtered" {
				plantEvidence(t, db, barrierProbes()[2], tip)
			}
			owner := restrictedOwner(t, db, name == "no-select")
			a := newDriverTrial(t, owner)
			if name == "no-select" {
				if value[bool](t, owner.reader, "SELECT has_table_privilege('public.schema_migrations','SELECT')") {
					t.Fatal("restricted login can read the journal")
				}
				checkRefusal(t, db, a, "preflight: missing cutover SELECT privilege", "has_table_privilege")
				return
			}
			execSQL(t, owner.reader, "SET row_security=on")
			const count = "SELECT count(*) FROM public.receipt_cutover_observation"
			if value[int](t, owner.reader, count) != 0 || value[int](t, db.reader, count) != 1 {
				t.Fatal("expected an observation hidden from the owner alone")
			}
			checkRefusal(t, db, a, "preflight: filtered cutover evidence", "row_security_active")
		})
	}
}

// The producer fixtures normally roll back their DDL. Here a separate
// owner connection must see it committed. Release cluster-wide roles even
// if the direct drift witness or the subsequent driver assertion fails.
func commitDrift(t *testing.T, db *fixture, tc relationDrift) {
	t.Helper()
	execSQL(t, db.writer, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	execSQL(t, db.writer, tc.ddl)
	if ddl, ok := strings.CutPrefix(tc.ddl, "CREATE ROLE "); ok {
		role, _, _ := strings.Cut(ddl, " NOLOGIN;")
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
			defer cancel()
			if _, err := db.writer.Exec(ctx, "GRANT "+role+" TO CURRENT_USER WITH SET TRUE; REASSIGN OWNED BY "+role+" TO CURRENT_USER; DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
				t.Errorf("release drift role: %v", err)
			}
		})
	}
	if !value[bool](t, db.writer, tc.witness) {
		t.Fatalf("unwitnessed drift %s", tc.name)
	}
}

func refusalDrifts(t *testing.T) {
	var live driftCounter
	var dispatched atomic.Int32
	err := dispatchDrifts(refusalCases(t), func(job refusalDrift, serial bool) {
		t.Run(job.name(), func(t *testing.T) {
			// Count only children selected by -run.
			dispatched.Add(1)
			t.Cleanup(live.enter(serial))
			runRefusalDrift(t, job)
		})
	})
	if err != nil {
		t.Error(err)
	}
	t.Logf("drift cases=%d active=%d peak=%d", live.seen, live.active, live.peak)
	if err := live.check(int(dispatched.Load())); err != nil {
		t.Error(err)
	}
}

func runRefusalDrift(t *testing.T, job refusalDrift) {
	tc := job.tc
	db := newFixture(t)
	if tc.name == "filtered-owner" {
		// SET LOCAL ROLE in the producer ends on COMMIT. Use a
		// genuine filtered login for this independent session.
		owner := restrictedOwner(t, db, false)
		if !value[bool](t, owner.reader, tc.witness) {
			t.Fatal("owner is not filtered")
		}
		checkRefusal(t, db, newDriverTrial(t, owner), "preflight: filtered cutover evidence", "row_security_active")
		return
	}
	commitDrift(t, db, tc)
	a := newDriverTrial(t, db)
	if tc.want == "" {
		publishAttempt(t, db, a, false)
		return
	}
	switch tc.name {
	case "missing":
		checkRefusal(t, db, a, "acquire: cutover lock failed: "+clockLock, clockLock)
	case "replaced", "unlogged":
		checkRefusal(t, db, a, "preflight: "+wantLocked, lockedHeapsQuery)
	default:
		p, problem := firstMismatch(job.projection, tc)
		checkRefusal(t, db, a, "preflight: cutover "+p.name+": "+problem, p.query)
	}
}

// Some key and trigger changes necessarily disturb pg_depend first.
// Pin that earlier refusal independently of the candidate catalog. Counts
// below include both normal and automatic edges of each CHECK column.
func firstMismatch(p catalogProjection, tc relationDrift) (catalogProjection, string) {
	count := func(delta int) (catalogProjection, string) {
		return relations, fmt.Sprintf("catalog row count %d, expected 183", 183+delta)
	}
	edge := func(row int) (catalogProjection, string) {
		return relations, keyMismatch("dependency", row)
	}
	name, mode, _ := strings.Cut(tc.name, "/")
	switch p.name {
	case "keys":
		switch name {
		case "operator_action_receipts_inert", "receipt_cutover_observation_inert", "run_terminal_clocks_inert":
			switch mode {
			case "missing", "decoy":
				return count(-1)
			case "renamed":
				return edge(map[string]int{"operator_action_receipts_inert": 35, "receipt_cutover_observation_inert": 143, "run_terminal_clocks_inert": 162}[name])
			}
		case "operator_action_receipts_pkey", "receipt_cutover_observation_pkey", "run_terminal_clocks_pkey":
			switch mode {
			case "missing":
				return count(-1)
			case "include":
				return count(1)
			case "column":
				return edge(map[string]int{"operator_action_receipts_pkey": 40, "receipt_cutover_observation_pkey": 147, "run_terminal_clocks_pkey": 164}[name])
			}
		case "wrong-check-column":
			return edge(41)
		case "extra-check":
			return count(2)
		case "fk-absent", "index-no-predicate", "index-attempt", "index-method", "index-impostor", "index-expiry":
			return count(-1)
		case "receipt-fk-child":
			return edge(60)
		case "fk-incoming", "index-extra":
			return count(1)
		case "index-missing", "index-decoy":
			return count(-2)
		case "index-rename":
			return edge(42)
		default:
			if mode == "missing" || mode == "changed" {
				columns := map[string]int{
					"operator_action_receipts_attempt": 4, "operator_action_receipts_outcome": 6,
					"operator_action_receipts_queue": 2, "operator_action_receipts_refusal": 3,
					"operator_action_receipts_result": 3, "operator_action_receipts_stage": 2,
					"operator_action_receipts_state": 2, "operator_action_receipts_transition": 5,
				}
				lost := max(1, columns[name])
				if mode == "changed" {
					lost--
				}
				if lost > 0 {
					return count(-2 * lost)
				}
			}
		}
	case "tracking":
		switch tc.name {
		case "guard-routine/missing", "guard-routine/signature", "guard-routine/procedure", "guard-routine/result", "guard-routine/language",
			"receipt_cutover_observation_immutable/missing":
			return count(-1)
		case "receipt_cutover_observation_immutable/renamed":
			return edge(145)
		case "receipt_cutover_observation_immutable/update-of", "extra-observation":
			return count(1)
		case "ri-order", "ri-suffix", "ri-displaced":
			return keys, keyMismatch("ri", 71)
		}
	}
	return p, tc.want
}

// The observation and the tracker must survive even when the caller
// cannot distinguish the server's reply from a failed submission.
func publishAttempt(t *testing.T, db *fixture, a *driverTrial, loseReply bool) {
	t.Helper()
	before := snapshot(t, db)
	lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
	var socket *outcomeSocket
	if loseReply {
		a.configure = func(cfg *pgx.ConnConfig) {
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
				c, err := dial(ctx, network, address)
				if err != nil || socket != nil {
					return c, err
				}
				socket = &outcomeSocket{Conn: c, mode: "missing-reply"}
				return socket, nil
			}
		}
		a.driver.transaction = func(tx pgx.Tx) pgx.Tx { return &outcomeTx{tx, a, socket} }
	}
	r, err := a.run(t.Context())
	if loseReply {
		requireOutcome(t, r, err, unknown, "commit: unconfirmed submission or reply")
		if !socket.wrote.Load() || !socket.received.Load() {
			t.Fatal("missing wire evidence for lost reply")
		}
	} else {
		requireOutcome(t, r, err, committed, "")
	}
	requirePublication(t, db, a, r, lower, before)
}

func requirePublication(t *testing.T, db *fixture, a *driverTrial, r result, lower time.Time, before dbSnapshot) {
	t.Helper()
	refusalTrace(t, a, "COMMIT", sessionQuery)
	a.checkExit(t, db, r, true, 1, 0)
	a.checkPublished(t, db, lower)
	before.requireChanges(t, snapshot(t, db), "constraints", "dependencies", "receipt_cutover_observation", "triggers")
}

// Restart with only the request, the external file name and an independent
// verifier for this target. Do not carry any grant, session or budget over.
func restartTrial(t *testing.T, db *fixture, old *driverTrial, id uuid.UUID) *driverTrial {
	t.Helper()
	a := newDriverTrial(t, db)
	a.input, a.want = old.input, old.want
	a.changeID(id)
	a.auth.path = old.auth.path
	a.reopen()
	return a
}

func replayDenied(t *testing.T, db *fixture, old *driverTrial, id uuid.UUID) {
	t.Helper()
	a := restartTrial(t, db, old, id)
	deniedClaim(t, db, a, "authority claim failed", 1, 0)
}

func TestCutoverReplay(t *testing.T) {
	t.Run("race", raceAttempt)
	t.Run("abort", replayAbort)
	for _, lost := range []string{"abort-proof", "consumed-record"} {
		t.Run("lost-after-authorization/"+lost, func(t *testing.T) {
			db := newFixture(t)
			a := newDriverTrial(t, db)
			id := a.want.ObservationID
			a.owner.reader = newFixture(t).reader
			checkRefusal(t, db, a, "connect: unverified database service", "startup")
			a.auth.edit(t, func(s *testLedger) { s.Aborted[id] = true })
			next := restartTrial(t, db, a, uuid.New())
			next.authorize(t)
			a.auth.edit(t, func(s *testLedger) {
				if lost == "abort-proof" {
					delete(s.Aborted, id)
				} else {
					delete(s.Consumed, id)
				}
			})
			replayDenied(t, db, a, next.want.ObservationID)
		})
	}
	for _, state := range []string{"unknown-reply", "committed"} {
		t.Run(state, func(t *testing.T) {
			db, restored := newFixture(t), newFixture(t)
			a := newDriverTrial(t, db)
			id := a.want.ObservationID
			publishAttempt(t, db, a, state == "unknown-reply")
			if state == "committed" {
				a.auth.edit(t, func(s *testLedger) {
					r := s.Consumed[id]
					r.Unresolved = false
					s.Consumed[id] = r
				})
			}
			replayDenied(t, db, a, id)
			replayDenied(t, restored, a, id)
			fresh := restartTrial(t, restored, a, uuid.New())
			fresh.authorize(t)
			replayDenied(t, restored, a, fresh.want.ObservationID)
			// Remove the external refusal as a mask. Even an independent,
			// fully authorized request must stop at the committed row.
			checkRefusal(t, db, newDriverTrial(t, db), "preflight: existing cutover observation", observationRead)
		})
	}
	for _, state := range []string{"failed-consumption", "uncertain-consumption", "lost-ledger", "lost-service", "lost-record"} {
		t.Run(state, func(t *testing.T) {
			db := newFixture(t)
			a := newDriverTrial(t, db)
			id := a.want.ObservationID
			if state == "failed-consumption" {
				a.auth.edit(t, func(s *testLedger) { delete(s.Authorized, id) })
				deniedClaim(t, db, a, "authority claim failed", 1, 0)
				return
			}
			a.auth.reply = func(*reservation) error { return errors.New("lost acknowledgment") }
			deniedClaim(t, db, a, "authority claim failed", 1, 1)
			switch state {
			case "lost-ledger":
				if err := os.Remove(a.auth.path); err != nil {
					t.Fatal(err)
				}
			case "lost-service":
				a.auth.edit(t, func(s *testLedger) { delete(s.Last, a.want.Service) })
			case "lost-record":
				a.auth.edit(t, func(s *testLedger) { delete(s.Consumed, id) })
			}
			replayDenied(t, db, a, id)
			if state != "lost-ledger" {
				fresh := restartTrial(t, db, a, uuid.New())
				fresh.authorize(t)
				replayDenied(t, db, a, fresh.want.ObservationID)
			}
		})
	}
}

func replayAbort(t *testing.T) {
	db := newFixture(t)
	a := newDriverTrial(t, db)
	id := a.want.ObservationID
	p := &installProbe{after: insertObservation}
	p.witness = func() error {
		// Keep the fixture query out of the driver's pgx trace.
		const probe = "SELECT observation_id::text FROM public.receipt_cutover_observation"
		rows, err := p.Conn().PgConn().Exec(t.Context(), probe).ReadAll()
		if err != nil || len(rows) != 1 || len(rows[0].Rows) != 1 || string(rows[0].Rows[0][0]) != id.String() {
			t.Fatal("missing observation before forced abort")
		}
		return errors.New("force rollback")
	}
	a.driver.transaction = func(tx pgx.Tx) pgx.Tx { p.Tx = tx; return p }
	checkRefusal(t, db, a, "install: cutover observation insert failed", insertObservation)
	if !p.witnessed {
		t.Fatal("did not abort after INSERT RETURNING")
	}
	replayDenied(t, db, a, id)
	premature := restartTrial(t, db, a, uuid.New())
	premature.authorize(t)
	replayDenied(t, db, a, premature.want.ObservationID)

	// Independent proof of terminal abort permits a *new* authorization.
	// It neither revives the old ID nor validates a premature grant.
	a.auth.edit(t, func(s *testLedger) { s.Aborted[id] = true })
	a.authorize(t)
	replayDenied(t, db, a, id)
	replayDenied(t, db, a, premature.want.ObservationID)
	fresh := restartTrial(t, db, a, uuid.New())
	next := fresh.want.ObservationID
	replayDenied(t, db, a, next)
	fresh.authorize(t)
	publishAttempt(t, db, restartTrial(t, db, a, next), false)
	s, err := a.auth.ledger(nil)
	if err != nil || len(s.Consumed) != 2 || !s.Consumed[id].Consumed || s.Consumed[id].Attempt != a.want ||
		!s.Aborted[id] || s.Authorized[next].After != id || s.Last[a.want.Service] != next {
		t.Fatalf("fresh commit lost consumed predecessor or abort proof: %v", err)
	}
	replayDenied(t, db, a, id)
	replayDenied(t, db, a, next)
}

func raceAttempt(t *testing.T) {
	db := newFixture(t)
	one := newDriverTrial(t, db)
	two := restartTrial(t, db, one, one.want.ObservationID)
	two.owner.reader = db.connect(t)
	before := snapshot(t, db)
	lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
	start := make(chan struct{})
	type reply struct {
		a        *driverTrial
		r        result
		err      error
		reserved bool
	}
	results := make(chan reply, 2)
	for _, a := range []*driverTrial{one, two} {
		go func() {
			var out reply
			out.a = a
			a.configure = func(cfg *pgx.ConnConfig) {
				dial := cfg.DialFunc
				cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
					s, err := (&testAuthority{path: a.auth.path}).ledger(nil)
					id := a.want.ObservationID
					out.reserved = err == nil && s.Consumed[id].Consumed && s.Consumed[id].Attempt == a.want &&
						s.Last[a.want.Service] == id && a.auth.grants.Load() == 1
					return dial(ctx, network, address)
				}
			}
			<-start
			out.r, out.err = a.run(t.Context())
			results <- out
		}()
	}
	close(start)
	win, lose := <-results, <-results
	if win.r.Outcome != committed {
		win, lose = lose, win
	}
	requireDenied(t, lose.a, lose.r, lose.err, "authority claim failed", 1, 0)
	if !win.reserved {
		t.Fatalf("dial before durable exclusive consumption: %s", win.a.completed.Load())
	}
	requireOutcome(t, win.r, win.err, committed, "")
	requirePublication(t, db, win.a, win.r, lower, before)
}
