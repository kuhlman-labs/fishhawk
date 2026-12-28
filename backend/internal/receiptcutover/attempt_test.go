package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

const releaseSHA = "0123456789abcdef0123456789abcdef01234567"

type claimFixture struct {
	input attemptInput
	src   releaseSource
	want  attempt
	proof trust
	auth  *testAuthority
	owner *testOwner
}

func newClaimFixture(t *testing.T, db *fixture, tip int) *claimFixture {
	t.Helper()
	src := embeddedRelease()
	src.version, src.gitSHA = "v1.2.3-rc.1", releaseSHA
	want := attempt{"primary EU", uuid.New(), timescale.D(5 * time.Second), timescale.D(20 * time.Second),
		release{src.version, src.gitSHA, int64(tip)}}
	f := &claimFixture{src: src, want: want, owner: &testOwner{reader: db.reader, history: cleanHistory(want.Service)}}
	f.input = attemptInput{want.Service, want.ObservationID.String(), want.Acquisition.String(), want.Total.String()}
	f.auth = newAuthority(t, want)
	f.proof = trust{testIssuer, f.auth, f.owner}
	return f
}

// Seed the identical service bytes independently of validation, including
// malformed UTF-8. Only a new ledger can assert initial service history.
func (f *claimFixture) seedService(t *testing.T, service string) {
	t.Helper()
	f.input.Service, f.want.Service, f.owner.history.Service = service, service, service
	f.auth = newAuthority(t, f.want)
	f.proof.Authority = f.auth
}

func (f *claimFixture) authorize(t *testing.T) {
	t.Helper()
	f.auth.edit(t, func(s *testLedger) {
		allowed := testAuthorization{Attempt: f.want}
		if prior := s.Last[f.want.Service]; s.Aborted[prior] {
			allowed.After = prior
		}
		s.Authorized[f.want.ObservationID] = allowed
	})
}

// Count the first forbidden operation independently of the error. Wrap
// pgx's own dialer so the same probe works on a socket and on TCP.
type submissionRecorder struct {
	connects, dials, submissions atomic.Int32
}

func (r *submissionRecorder) submit(ctx context.Context, f *claimFixture, dsn string) (claimedAttempt, error) {
	c, err := claimAttempt(ctx, f.input, f.src, f.proof)
	if err != nil {
		return claimedAttempt{}, err
	}
	r.connects.Add(1)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return c, errors.New("bad fixture config")
	}
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		r.dials.Add(1)
		// Reopen at dial time. A later write cannot satisfy this witness.
		state, err := (&testAuthority{path: f.auth.path}).ledger(nil)
		if err != nil || state.Last[c.Service] != c.ObservationID ||
			state.Consumed[c.ObservationID].Attempt != c.attempt || !state.Consumed[c.ObservationID].Consumed {
			return nil, errors.New("dial before durable claim")
		}
		return dial(ctx, network, address)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return c, errors.New("fixture dial failed")
	}
	defer conn.Close(ctx)
	session, err := fixtureSession(ctx, conn)
	if err != nil {
		return c, err
	}
	if err := c.verifyService(ctx, session); err != nil {
		return c, err
	}
	r.submissions.Add(1)
	// This slice has no installer. Force a real transaction abort without
	// granting the fake any ability to reconcile the result itself.
	_, err = conn.Exec(ctx, "BEGIN; SELECT 1; ROLLBACK")
	return c, err
}

func (f *claimFixture) check(t *testing.T, db *fixture, wantErr string, claims int32) {
	t.Helper()
	before := snapshot(t, db)
	var calls submissionRecorder
	c, err := calls.submit(t.Context(), f, db.dsn)
	dials, submissions := calls.dials.Load(), calls.submissions.Load()
	if wantErr == "" {
		if err != nil || c.attempt != f.want || c.observer != testObserver || dials != 1 || submissions != 1 {
			t.Fatalf("expected exact grant and one submission, err=%v dials=%d submissions=%d", err, dials, submissions)
		}
	} else if err == nil || err.Error() != wantErr || c != (claimedAttempt{}) || dials != 0 || submissions != 0 {
		t.Fatalf("want %q before dial, got %v, claims=%d dials=%d submissions=%d",
			wantErr, err, f.auth.claims.Load(), dials, submissions)
	}
	if got := f.auth.claims.Load(); got != claims {
		t.Fatalf("crossed claim boundary %d times, want %d", got, claims)
	}
	before.requireChanges(t, snapshot(t, db))
}

func migrationFiles(names ...string) fstest.MapFS {
	files := fstest.MapFS{}
	for _, name := range names {
		files[name] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	}
	return files
}

func TestCutoverRelease(t *testing.T) {
	db := newFixture(t)
	_, tip := migrationSource(t)
	t.Run("embedded", func(t *testing.T) {
		src := embeddedRelease()
		if src.version != version.Version || src.gitSHA != version.GitSHA {
			t.Fatal("lost binary stamps")
		}
		if src.version == "dev" || src.gitSHA == "unknown" {
			if _, err := src.identify(); err == nil || err.Error() != "invalid release stamps" {
				t.Fatalf("unstamped binary admitted: %v", err)
			}
		}
		if !cleanJournal(t, db.reader, tip) {
			t.Fatalf("expected clean embedded tip %d", tip)
		}
		newClaimFixture(t, db, tip).check(t, db, "", 1)
	})
	t.Run("numeric-order", func(t *testing.T) {
		f := newClaimFixture(t, db, 1000)
		f.src.version, f.want.Release.Version = "v1.2.3", "v1.2.3"
		f.src.files = migrationFiles("999_earlier.up.sql", "1000_tip.down.sql", "1000_tip.up.sql", "999_earlier.down.sql")
		f.authorize(t)
		f.check(t, db, "", 1)
	})
	for _, tc := range []struct{ name, version, sha string }{
		{"missing-version", "", releaseSHA}, {"missing-sha", "v1.2.3", ""},
		{"dev", "dev", releaseSHA}, {"unknown", "v1.2.3", "unknown"},
		{"ci", "ci-123", releaseSHA}, {"abbreviated", "v1.2.3", "0123456"},
		{"zero-sha", "v1.2.3", strings.Repeat("0", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.src.version, f.src.gitSHA = tc.version, tc.sha
			f.want.Release.Version, f.want.Release.GitSHA = tc.version, tc.sha
			f.authorize(t)
			f.check(t, db, "invalid release stamps", 0)
		})
	}
	for name, n := range map[string]int{"at-139": 139, "below-139": 138} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t, db, n)
			stem := fmt.Sprintf("%04d_old", n)
			f.src.files = migrationFiles(stem+".up.sql", stem+".down.sql")
			f.check(t, db, "missing post-0139 migration", 0)
		})
	}
	const up, down = "0140_tip.up.sql", "0140_tip.down.sql"
	for _, tc := range []struct {
		name    string
		files   fs.FS
		problem string
	}{
		{"missing", nil, "missing migration inventory"},
		{"unreadable", os.DirFS(t.TempDir() + "/absent"), "unreadable migration inventory"},
		{"empty", migrationFiles(), "missing post-0139 migration"},
		{"down-only", migrationFiles(down), "missing post-0139 migration"},
		{"bad-name", migrationFiles(up, down, "abc_bad.up.sql"), "invalid migration file"},
		{"bad-direction", migrationFiles(up, down, "141_extra.side.sql"), "invalid migration file"},
		{"directory", migrationFiles(up, down, "141_dir.up.sql/x"), "invalid migration file"},
		{"overflow", migrationFiles(up, down, "9223372036854775808_bad.up.sql"), "invalid migration number"},
		{"zero", migrationFiles(up, down, "0_bad.up.sql"), "invalid migration number"},
		// The earlier duplicate sorts first. Ignoring it would still leave
		// a perfectly matched up/down pair.
		{"duplicate-hidden", migrationFiles(up, down, "0140_earlier.up.sql"), "duplicate migration version"},
		{"duplicate-up", migrationFiles(up, down, "140_tip.up.sql"), "duplicate migration version"},
		{"duplicate-down", migrationFiles(up, down, "0140_other.down.sql"), "duplicate migration version"},
		{"unpaired-tip", migrationFiles(up, down, "0141_new.up.sql"), "unpaired migration"},
		{"orphan-down", migrationFiles(up, down, "0141_new.down.sql"), "unpaired migration"},
		{"wrong-name", migrationFiles(up, "0140_other.down.sql"), "unpaired migration"},
		{"wrong-prefix", migrationFiles(up, "140_tip.down.sql"), "unpaired migration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t, db, 140)
			f.src.files = tc.files
			f.check(t, db, tc.problem, 0)
		})
	}
}

type tupleDefect struct {
	name           string
	omit, mismatch func(*attempt)
}

func tupleDefects() []tupleDefect {
	return []tupleDefect{
		{"service", func(a *attempt) { a.Service = "" }, func(a *attempt) { a.Service = "Primary EU" }},
		{"id", func(a *attempt) { a.ObservationID = uuid.Nil }, func(a *attempt) { a.ObservationID = uuid.New() }},
		{"acquisition", func(a *attempt) { a.Acquisition = 0 }, func(a *attempt) { a.Acquisition++ }},
		{"total", func(a *attempt) { a.Total = 0 }, func(a *attempt) { a.Total++ }},
		{"version", func(a *attempt) { a.Release.Version = "" }, func(a *attempt) { a.Release.Version = "v1.2.4" }},
		{"sha", func(a *attempt) { a.Release.GitSHA = "" }, func(a *attempt) { a.Release.GitSHA = strings.Repeat("b", 40) }},
		{"migration", func(a *attempt) { a.Release.Migration = 0 }, func(a *attempt) { a.Release.Migration++ }},
	}
}

func TestCutoverClaim(t *testing.T) {
	db := newFixture(t)
	_, tip := migrationSource(t)
	for _, tc := range []struct {
		name, acq, total string
		a, b             time.Duration
	}{
		{"acquisition-first", "3.000000001s", "9s", 3*time.Second + 1, 9 * time.Second},
		{"total-first", "1m5s", "3000.000001ms", 65 * time.Second, 3*time.Second + 1},
		{"minimum", "1ms", "1000us", time.Millisecond, time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.input.Acquisition, f.input.Total = tc.acq, tc.total
			f.want.Acquisition, f.want.Total = tc.a, tc.b
			f.seedService(t, "région  EU\u00a0east")
			f.check(t, db, "", 1)
		})
	}
	for _, tc := range tupleDefects() {
		for mode, change := range map[string]func(*attempt){"omit": tc.omit, "mismatch": tc.mismatch} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newClaimFixture(t, db, tip)
				f.auth.reply = func(r *reservation) error { change(&r.Attempt); return nil }
				f.check(t, db, "authorized attempt mismatch", 1)
			})
		}
	}
	for name, service := range map[string]string{
		"empty": "", "blank": "  ", "leading": " west", "trailing": "west ", "control": "w\x1fest",
		"c1-start": "\u0080west", "c1-next-line": "région  EU\u0085east", "c1-end": "w\u009fest",
		"nul": "w\x00est", "delete": "w\x7fest", "utf8": "w\xffest",
	} {
		t.Run("service/"+name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.seedService(t, service)
			f.check(t, db, "invalid database service", 0)
		})
	}
	// Match every code point in the explicit btrim list of 0139.
	for _, edge := range " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000" {
		t.Run(fmt.Sprintf("edge/%U", edge), func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.seedService(t, "west"+string(edge))
			f.check(t, db, "invalid database service", 0)
		})
	}
	for name, raw := range map[string]string{"missing": "", "nil": uuid.Nil.String(), "malformed": "invalid", "compact": strings.Repeat("a", 32)} {
		t.Run("id/"+name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.input.ObservationID = raw
			f.want.ObservationID = uuid.Nil
			if name == "compact" {
				f.want.ObservationID = uuid.MustParse(raw)
			}
			f.authorize(t)
			f.check(t, db, "invalid observation ID", 0)
		})
	}
	for _, field := range []string{"acquisition", "total"} {
		for _, tc := range invalidLimits() {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				f := newClaimFixture(t, db, tip)
				if field == "acquisition" {
					f.input.Acquisition, f.want.Acquisition = tc.raw, tc.converted
				} else {
					f.input.Total, f.want.Total = tc.raw, tc.converted
				}
				f.authorize(t)
				f.check(t, db, "invalid "+field+" limit", 0)
			})
		}
	}
}

// Match the value that a permissive conversion could pass on. For text
// with no typed representation even reaching Claim is a test failure.
type badLimit struct {
	name, raw string
	converted time.Duration
}

func invalidLimits() []badLimit {
	return []badLimit{
		{"missing", "", 0}, {"zero", "0s", 0}, {"negative", "-1s", 0},
		{"nan", "NaN", 0}, {"positive-infinity", "+Inf", 0}, {"negative-infinity", "-Inf", 0},
		{"invalid", "later", 0}, {"overflow", "9223372036854775808ns", 0},
		{"too-small", "999999ns", 999999}, {"inexact", "1.0000000001s", time.Second},
		{"overlong", strings.Repeat("0", 64) + "1s", time.Second},
	}
}
