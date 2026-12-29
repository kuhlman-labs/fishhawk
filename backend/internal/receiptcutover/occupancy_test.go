package receiptcutover

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const occupancyArgs = "(pg_catalog.text, pg_catalog.text)"

var occupancyFunctions = []string{"fishhawk_start_key_occupied", "fishhawk_legacy_key_occupied"}

// Answers of both functions to the seeded key and an unused one.
const (
	occupancyLive   = "true/false true/false"
	occupancyAbsent = "missing/missing missing/missing"
)

type occupancyMigration struct {
	files         fstest.MapFS
	tip, boundary int
	up, down      string
}

// Find the pair by name so that a later migration cannot move the boundary.
func occupancySource(t *testing.T) occupancyMigration {
	t.Helper()
	files, tip := migrationSource(t)
	o := occupancyMigration{files: files, tip: tip}
	for version := 1; version <= tip; version++ {
		up := fmt.Sprintf("%04d_receipt_key_occupancy.up.sql", version)
		if files[up] == nil {
			continue
		}
		if o.boundary != 0 {
			t.Fatalf("ambiguous occupancy migrations at %d and %d", o.boundary, version)
		}
		o.boundary, o.up = version, up
		o.down = strings.TrimSuffix(up, ".up.sql") + ".down.sql"
	}
	// The driver itself refuses a release without a migration after 0139.
	if o.boundary <= 140 || files[o.down] == nil {
		t.Fatalf("missing occupancy pair or predecessor at %d", o.boundary)
	}
	return o
}

// Copy the complete paired prefix. Edits stay local to one source.
func (o occupancyMigration) through(t *testing.T, version int) fstest.MapFS {
	t.Helper()
	files := maps.Clone(o.files)
	maps.DeleteFunc(files, func(name string, _ *fstest.MapFile) bool {
		return name[:4] > fmt.Sprintf("%04d", version)
	})
	if len(files) != 2*version {
		t.Fatalf("expected %d contiguous pairs, found %d files", version, len(files))
	}
	return files
}

type occupancyClone struct {
	*migrationFixture
	occupancyMigration
	repo, key string
}

// Reach the predecessor before any fixture write. Its release authorizes
// the attempt, so the observation must name that version forever.
func (o occupancyMigration) clone(t *testing.T, state string) *occupancyClone {
	t.Helper()
	db := newFixture(t)
	for version := o.tip; version >= o.boundary; version-- {
		if !cleanJournal(t, db.reader, version) {
			t.Fatalf("expected clean %d before down", version)
		}
		if err := postgres.MigrateDown(db.dsn); err != nil {
			t.Fatal(err)
		}
	}
	predecessor := o.boundary - 1
	if !cleanJournal(t, db.reader, predecessor) {
		t.Fatalf("expected clean predecessor %d", predecessor)
	}
	run := createOldRun(t, db.writer, "running")
	args := seedProbes(t, db.writer, run.ID, predecessor)
	if state != "inert" {
		a := newDriverTrial(t, db)
		a.src.files = o.through(t, predecessor)
		a.driver.source = a.src
		a.want.Release.Migration = int64(predecessor)
		a.auth = newAuthority(t, a.want)
		a.proof.Authority = a.auth
		if state == "installed" {
			publishAttempt(t, db, a, false)
		} else {
			p := &installProbe{after: createTracker, witness: func() error { return errors.New("abort after attachment") }}
			a.driver.transaction = func(tx pgx.Tx) pgx.Tx { p.Tx = tx; return p }
			checkRefusal(t, db, a, "install: cutover tracker creation failed", createTracker)
			if !p.witnessed {
				t.Fatal("missing successful CREATE TRIGGER before forced abort")
			}
		}
	}
	execSQL(t, db.reader, "SET search_path=pg_catalog, pg_temp; SET row_security=off")
	m := &migrationFixture{fixture: db, tip: predecessor, args: args, installed: state == "installed"}
	m.evidence = m.cutoverIdentity(t)
	m.enterTerminal(t, m.installed)
	m.checkState(t, predecessor)
	c := &occupancyClone{m, o, run.Repo, *run.IdempotencyKey}
	if problem := c.problem(t, predecessor); problem != "" {
		t.Fatal(problem)
	}
	return c
}

// The journal alone proves neither direction. A clean version can still
// accompany missing calls or surviving functions.
func (c *occupancyClone) problem(t *testing.T, version int) string {
	t.Helper()
	if !cleanJournal(t, c.reader, version) {
		return fmt.Sprintf("expected clean %d", version)
	}
	var answers []string
	for _, fn := range occupancyFunctions {
		var pair [2]string
		for i, key := range []string{c.key, c.key + "-unused"} {
			var hit bool
			err := c.reader.QueryRow(t.Context(), "SELECT public."+fn+"($1::text, $2::text)", c.repo, key).Scan(&hit)
			var pg *pgconn.PgError
			switch {
			case errors.As(err, &pg) && pg.Code == "42883" && pg.Where == "":
				pair[i] = "missing"
			case err != nil:
				t.Fatalf("call %s at %d: %v", fn, version, err)
			default:
				pair[i] = fmt.Sprint(hit)
			}
		}
		answers = append(answers, pair[0]+"/"+pair[1])
	}
	want := occupancyAbsent
	if version >= c.boundary {
		want = occupancyLive
	}
	if got := strings.Join(answers, " "); got != want {
		return fmt.Sprintf("clean %d answers %s", version, got)
	}
	return ""
}

func (c *occupancyClone) checkDefinitions(t *testing.T) {
	t.Helper()
	for _, fn := range occupancyFunctions {
		_, def, ok := strings.Cut(string(c.files[c.up].Data), "CREATE FUNCTION public."+fn+occupancyArgs)
		parts := strings.SplitN(def, "$occupancy$", 3)
		if !ok || len(parts) != 3 {
			t.Fatalf("missing embedded definition of %s", fn)
		}
		if !value[bool](t, c.reader, `SELECT count(*)=1 AND bool_and(p.oid=to_regprocedure($1)
			AND proowner=current_user::regrole AND prosrc=$2 AND prosecdef AND provolatile='s' AND NOT proisstrict
			AND prorettype='bool'::regtype AND NOT proretset AND lanname='plpgsql'
			AND proconfig=ARRAY['search_path=pg_catalog, pg_temp','row_security=off']
			AND proacl=ARRAY[makeaclitem(proowner,proowner,'EXECUTE',false)]) IS TRUE
			FROM pg_proc p JOIN pg_language l ON l.oid=prolang
			WHERE pronamespace='public'::regnamespace AND proname=$3`, "public."+fn+occupancyArgs, parts[1], fn) {
			t.Fatalf("unexpected definition, overload or access for %s", fn)
		}
	}
}

// Compare the rest of the catalog, every earlier row and its xmin. The two
// routines may add their own rows and outgoing dependencies, nothing else.
func (c *occupancyClone) checkDelta(t *testing.T, without, with dbSnapshot) {
	t.Helper()
	without.requireChanges(t, with, "catalog", "dependencies", "schema_migrations")
	if !value[bool](t, c.reader, `WITH added AS (
			SELECT p->>'oid' AS oid FROM jsonb_array_elements($2::jsonb->7) p WHERE p->>'proname'=ANY($5::text[])
		)
		SELECT (SELECT count(*) FROM added)=2
		AND $1::jsonb=jsonb_set($2::jsonb,'{7}',(SELECT jsonb_agg(p ORDER BY pos)
			FROM jsonb_array_elements($2::jsonb->7) WITH ORDINALITY r(p,pos)
			WHERE p->>'oid' NOT IN (SELECT oid FROM added)))
		AND $3::jsonb=(SELECT jsonb_agg(d ORDER BY pos)
			FROM jsonb_array_elements($4::jsonb) WITH ORDINALITY r(d,pos)
			WHERE (d->>'classid')::oid<>'pg_proc'::regclass OR d->>'objid' NOT IN (SELECT oid FROM added))`,
		without["catalog"], with["catalog"], without["dependencies"], with["dependencies"], occupancyFunctions) {
		t.Fatal("unexpected catalog or dependency change outside the occupancy functions")
	}
}

// Verify the committed result inside step, before its next run writes.
// step then checks the barrier, projections, evidence and live tracking.
func (c *occupancyClone) move(t *testing.T, up bool) {
	t.Helper()
	version := c.boundary - 1
	if up {
		version = c.boundary
	}
	c.step(t, version, false, func() error {
		before := snapshot(t, c.fixture)
		var err error
		if up {
			err = postgres.MigrateUpFS(c.through(t, c.boundary), c.dsn)
		} else {
			err = postgres.MigrateDown(c.dsn)
		}
		if err != nil {
			return err
		}
		if problem := c.problem(t, version); problem != "" {
			t.Fatal(problem)
		}
		after := snapshot(t, c.fixture)
		if up {
			c.checkDefinitions(t)
			c.checkDelta(t, before, after)
		} else {
			c.checkDelta(t, after, before)
		}
		return nil
	})
}

// A file that does nothing still leaves a clean journal. Each empty file
// also undoes the other's marker, so the real pair restores both states.
func (c *occupancyClone) probeEmptyFiles(t *testing.T) {
	t.Helper()
	empty := c.through(t, c.boundary)
	for _, name := range []string{c.up, c.down} {
		empty[name] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	}
	up := func() error { return postgres.MigrateUpFS(empty, c.dsn) }
	down := func() error { return downFromSource(empty, c.dsn) }
	apply := func(call func() error, version int, want string) {
		t.Helper()
		if err := call(); err != nil {
			t.Fatal(err)
		}
		if got := c.problem(t, version); got != want {
			t.Fatalf("empty file: got %q, want %q", got, want)
		}
		t.Logf("clean %d after empty file: %q", version, want)
	}
	predecessor := c.boundary - 1
	apply(down, predecessor, fmt.Sprintf("clean %d answers %s", predecessor, occupancyLive))
	apply(up, c.boundary, "")
	c.move(t, false)
	apply(up, c.boundary, fmt.Sprintf("clean %d answers %s", c.boundary, occupancyAbsent))
	apply(down, predecessor, "")
	c.move(t, true)
}

// TestCutoverDowns already reapplies the real chain after a cutover at the
// tip. Cover the functions, all three states and a predecessor's cutover.
func TestCutoverReceiptKeyOccupancy(t *testing.T) {
	o := occupancySource(t)
	for _, state := range []string{"inert", "aborted", "installed"} {
		t.Run(state, func(t *testing.T) {
			c := o.clone(t, state)
			for _, up := range []bool{true, false, true} {
				c.move(t, up)
			}
			if state == "inert" {
				t.Run("empty-files", c.probeEmptyFiles)
			}
		})
	}
}
