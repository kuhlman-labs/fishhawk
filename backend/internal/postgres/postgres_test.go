// Parallel tests use isolated databases. Use pgtest clones for tests that
// can start at the migration tip. Raw migration tests need an empty database
// in their own container or on the runner-provided server (#2137, #3881).
// A new test that needs t.Setenv / t.Chdir CANNOT call t.Parallel — Go
// panics ("test using t.Setenv or t.Chdir can not use t.Parallel") — so put it
// in (or alongside) startcontainer_test.go, which is deliberately NOT parallel.
package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	authdb "github.com/kuhlman-labs/fishhawk/backend/internal/auth/db"
	campaigndb "github.com/kuhlman-labs/fishhawk/backend/internal/campaign/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	refinementdb "github.com/kuhlman-labs/fishhawk/backend/internal/refinement/db"
	repoacldb "github.com/kuhlman-labs/fishhawk/backend/internal/repoacl/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// fataler is the subset of *testing.T that startContainerWith needs. Isolating
// it lets startcontainer_test.go drive the container-start ERROR BRANCH — the
// branch that decides whether the leaked container is terminated — through a
// fake, so the load-bearing test exercises the call site and not just the leaf
// helper (#3122). A real *testing.T's Fatalf/Skipf ends the goroutine; a fake's
// records the call and RETURNS, which is why startContainerWith has explicit
// post-Fatalf returns below.
type fataler interface {
	Helper()
	Skipf(format string, args ...any)
	Fatalf(format string, args ...any)
	// Logf is non-terminal: rawDropCleanup reports a best-effort drop failure
	// through it without ending the test.
	Logf(format string, args ...any)
}

// connStringFunc resolves a started container's connection URL. The run closure
// returns it (capturing the concrete *tcpostgres.PostgresContainer, whose
// ConnectionString is not on the testcontainers.Container interface) so
// startContainerWith can call ConnectionString only on the success path, after
// registering the terminate cleanup — preserving the original ordering.
type connStringFunc func(context.Context) (string, error)

// startContainer returns the URL of a throwaway, EMPTY (un-migrated) Postgres
// 16 database. Normally it spins up a throwaway container; skips the test if
// Docker isn't reachable so devs without Docker still pass `go test`. Inside
// the runner's gate container (#2137) there is no daemon, so when the runner
// provides FISHHAWK_TEST_PG_URL it instead creates a fresh raw database on that
// server (see rawDBSource). For a clean tip or a named rewind from it,
// use a private pgtest.NewURL clone instead.
func startContainer(t *testing.T) string {
	t.Helper()
	return rawDBSource(t, t.Cleanup, os.Getenv, func() string {
		t.Helper()
		return startRawContainer(t)
	})
}

const (
	// externalPGURLEnv names the runner-provisioned server; gateContainerEnv
	// is the marker the runner pins on every gate-container exec (#2137).
	externalPGURLEnv = "FISHHAWK_TEST_PG_URL"
	gateContainerEnv = "FISHHAWK_GATE_CONTAINER"

	rawCreateAttempts = 12
	rawCreateDelay    = 250 * time.Millisecond

	// The drop budget stays at the pre-#5170 30s (smaller than the create path's
	// 60s connect budget): each raw fixture registers a drop, so a
	// persistently failing server must not add minutes across the suite. Each
	// attempt gets its own rawDropAttemptTimeout slice of it, and non-PgError
	// failures are capped at rawDropMaxConnectFailures (12 x rawCreateDelay = 3s
	// of waiting) well before the budget runs out.
	rawDropBudget             = 30 * time.Second
	rawDropAttemptTimeout     = 10 * time.Second
	rawDropMaxConnectFailures = 12
)

// rawDBSource routes startContainer (#2137), in pgtest's resolveBase order:
// FISHHAWK_SKIP_INTEGRATION set -> Skipf, before any server or container is
// touched; FISHHAWK_TEST_PG_URL set -> a fresh raw database on that server
// (every failure Fatalf's, never a skip: the runner promised a database);
// FISHHAWK_GATE_CONTAINER=1 without a URL -> Fatalf naming the runner remedy,
// container never attempted; otherwise the testcontainers path, unchanged.
// Taking getenv instead of reading os.Getenv keeps it drivable from tests
// without t.Setenv, which this package's parallel tests cannot call.
func rawDBSource(f fataler, cleanup func(func()), getenv func(string) string, container func() string) string {
	f.Helper()
	if getenv("FISHHAWK_SKIP_INTEGRATION") != "" {
		f.Skipf("FISHHAWK_SKIP_INTEGRATION set; skipping integration test")
		return ""
	}
	if base := getenv(externalPGURLEnv); base != "" {
		return createExternalRawDB(f, cleanup, base)
	}
	if getenv(gateContainerEnv) == "1" {
		f.Fatalf("postgres tests: inside the gate container (%s=1) with no provisioned Postgres (%s unset); "+
			"set FISHHAWK_GATE_SERVICES=postgres on the runner so it provisions one (#2137)", gateContainerEnv, externalPGURLEnv)
		return ""
	}
	return container()
}

// createExternalRawDB creates an empty database fh_raw_<uuid> from template0 on
// the server behind base, registers a WITH (FORCE) drop, and returns its URL
// (path replaced, query — including a unix-socket host= — kept).
func createExternalRawDB(f fataler, cleanup func(func()), base string) string {
	f.Helper()
	u, err := url.Parse(base)
	if err != nil {
		f.Fatalf("parse %s: %v", externalPGURLEnv, err)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		f.Fatalf("%s is set but the provided Postgres server is unreachable (no testcontainers fallback, never skipped): %v", externalPGURLEnv, err)
		return ""
	}
	defer func() { _ = conn.Close(ctx) }()

	name := "fh_raw_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	create := func() error {
		_, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" TEMPLATE template0")
		return err
	}
	if err := retryObjectInUse(rawCreateAttempts, rawCreateDelay, create); err != nil {
		f.Fatalf("create raw database on %s: %v", externalPGURLEnv, err)
		return ""
	}
	// Best-effort (the per-exec server is discarded anyway) but retried across
	// the wider class isRetryableRawDropErr names — the gate server is shared by
	// every package in the test loop, so a connect can meet 53300
	// too_many_connections or a connect-level failure (a unix-socket dial EAGAIN,
	// ECONNREFUSED, a dial timeout, an EOF), and a single attempt silently leaked
	// the database. The DROP itself can meet the terminate-process 42501
	// (pgTerminateProcessDenied, #5820). A give-up is logged and recorded, never
	// Fatalf'd.
	cleanup(rawDropCleanup(f, name, rawDropBudget, rawDropPolicy{
		delay:              rawCreateDelay,
		attemptTimeout:     rawDropAttemptTimeout,
		maxConnectFailures: rawDropMaxConnectFailures,
	}, rawDropAttempt(base, name)))
	u.Path = "/" + name
	return u.String()
}

// rawDropAttempt returns one drop attempt for the raw database name: connect to
// base and run DROP DATABASE IF EXISTS ... WITH (FORCE).
func rawDropAttempt(base, name string) func(context.Context) error {
	return func(ctx context.Context) error {
		c, err := pgx.Connect(ctx, base)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close(ctx) }()
		_, err = c.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		return err
	}
}

// rawDropPolicy bounds one raw-database drop: delay is the wait between
// attempts, attemptTimeout the slice of the overall budget one attempt may use
// (so a stalled connect or a blocking DROP ... WITH (FORCE) is retried instead
// of consuming the whole budget), and maxConnectFailures caps the non-PgError
// failures (a persistently unreachable server) independently of the budget.
type rawDropPolicy struct {
	delay              time.Duration
	attemptTimeout     time.Duration
	maxConnectFailures int
}

// isRetryableRawDropErr reports whether a failed raw-database drop is worth
// another attempt: the transient server refusals (isTransientPGRefusal) and
// every non-PgError failure — the connect-level class (a unix-socket dial
// EAGAIN or ECONNREFUSED, a dial or connect timeout, io.ErrUnexpectedEOF, a
// closed conn). Any OTHER *pgconn.PgError is a definitive server answer (28P01
// invalid_password, or a 42501 insufficient_privilege such as the DROP's own
// "must be owner of database ...") that no retry changes; the one transient
// 42501 is the terminate-process refusal isTransientPGRefusal names. Context
// errors are not special-cased: retries end when the loop's OWN context ends.
func isRetryableRawDropErr(err error) bool {
	if err == nil {
		return false
	}
	if isTransientPGRefusal(err) {
		return true
	}
	var pg *pgconn.PgError
	return !errors.As(err, &pg)
}

// dropRawDB runs attempt until it succeeds, retrying each retryable failure
// (isRetryableRawDropErr) after p.delay while ctx lasts. Every attempt gets its
// own context.WithTimeout(ctx, p.attemptTimeout) — never longer than what is
// left of ctx — so one stalled attempt cannot consume the whole budget. It
// returns nil on success; otherwise the final error wrapped with the attempt
// count and a reason that names which of the three exits fired: a non-retryable
// error, an exhausted budget, or the connect-failure cap. The wrap uses %w so
// errors.Is/As still reach the cause; on the budget exit that is the last REAL
// attempt error, never a context error from an attempt started after expiry. Retries are idempotent: the statement is
// DROP DATABASE IF EXISTS, so an attempt whose reply was lost after the drop
// committed is followed by a no-op success.
func dropRawDB(ctx context.Context, p rawDropPolicy, attempt func(context.Context) error) error {
	attempts, connectFailures := 0, 0
	for {
		actx, cancel := context.WithTimeout(ctx, p.attemptTimeout)
		err := attempt(actx)
		cancel()
		attempts++
		if err == nil {
			return nil
		}
		if !isRetryableRawDropErr(err) {
			return fmt.Errorf("drop gave up after %d attempt(s): non-retryable error: %w", attempts, err)
		}
		if !isTransientPGRefusal(err) {
			connectFailures++
			if connectFailures >= p.maxConnectFailures {
				return fmt.Errorf("drop gave up after %d attempt(s): %d connect-level failures reached the cap of %d: %w",
					attempts, connectFailures, p.maxConnectFailures, err)
			}
		}
		t := time.NewTimer(p.delay)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
		// The ONE budget check, after the wait so it covers a budget that ended
		// during the attempt and one that ended during the wait alike: without it
		// the loop would run one more attempt on the expired ctx, whose connect
		// error (a context error) would replace err — the real cause, e.g. 53300 —
		// in the returned message.
		if ctx.Err() != nil {
			return fmt.Errorf("drop gave up after %d attempt(s): budget exhausted (%v): %w", attempts, ctx.Err(), err)
		}
	}
}

// rawDropFailures records, per raw database name, the error a give-up left
// behind. A passing subtest's Logf is discarded in a non-verbose run, so the
// parent test reads the cause back through rawDropErr when the survival probe
// finds the database still there.
var rawDropFailures sync.Map

// rawDropErr returns the recorded drop error for name, or a fixed sentence.
func rawDropErr(name string) string {
	if v, ok := rawDropFailures.Load(name); ok {
		return fmt.Sprint(v)
	}
	return "no drop error recorded"
}

// rawDropCleanup returns the cleanup func createExternalRawDB registers: it
// runs dropRawDB under a fresh budget-long context. On a give-up it logs the
// error and records it per name; it NEVER calls Fatalf/Errorf — the drop stays
// best-effort for raw fixtures, and the per-exec server is
// discarded anyway.
//
// Mutation -> RED test, each run by hand and observed RED (#5170; the controls
// live in _test.go files so runner-executed counterfactuals cannot name them;
// precedent: the #2815 block further down):
//   - isRetryableRawDropErr body = isTransientPGRefusal(err)
//     -> TestDropRawDB_RetriesNonPgErrorFailure, TestIsRetryableRawDropErr,
//     TestDropRawDB_AttemptTimeoutIsRetried, TestDropRawDB_BudgetExpiryReturnsLastError,
//     TestDropRawDB_ConnectFailureCap
//   - isRetryableRawDropErr body = true for every non-nil error
//     -> TestDropRawDB_StopsOnNonTransientPgError, TestIsRetryableRawDropErr
//   - f.Logf call deleted from rawDropCleanup -> TestRawDropCleanup_LogsAndRecordsFailure
//   - rawDropFailures.Store call deleted      -> TestRawDropCleanup_LogsAndRecordsFailure
//   - dropRawDB's non-retryable exit returns nil (the old silent discard)
//     -> TestDropRawDB_StopsOnNonTransientPgError, TestRawDropCleanup_LogsAndRecordsFailure
//   - dropRawDB's budget exit returns nil     -> TestDropRawDB_BudgetExpiryReturnsLastError
//   - dropRawDB's connect-failure-cap exit returns nil -> TestDropRawDB_ConnectFailureCap
//   - budget (ctx.Err()) check removed        -> TestDropRawDB_BudgetExpiryReturnsLastError,
//     TestDropRawDB_BudgetExpiryDuringWaitReturnsLastError
//     (the check has ONE site, after the wait; a check only before the wait, the
//     earlier shape, let the wait's ctx.Done() fall through to an attempt on the
//     dead ctx -> TestDropRawDB_BudgetExpiryDuringWaitReturnsLastError)
//   - connect-failure cap check removed       -> TestDropRawDB_ConnectFailureCap
//   - per-attempt context.WithTimeout replaced by a plain cancel context
//     -> TestDropRawDB_AttemptTimeoutIsRetried
//
// The terminate-process 42501 arm (#5820), each mutation run by hand against only
// the tests it was predicted to redden; the sets below are the ones OBSERVED RED:
//   - M1: isTransientPGRefusal's `case "42501"` arm deleted
//     -> TestIsRetryableRawDropErr, TestIsTransientPGRefusal,
//     TestDropRawDB_RetriesTerminateProcessRefusal,
//     TestDropRawDB_TerminateRefusalIsBudgetBoundedNotCapped,
//     TestDropRawDB_RealTerminateRefusalIsRetried (its classifier assertion on
//     the real error; the premise itself still holds)
//   - M2: that arm returns true for every 42501 (message comparison dropped)
//     -> TestIsRetryableRawDropErr, TestIsTransientPGRefusal,
//     TestDropRawDB_StopsOnNonTransientPgError (both rows, calls=50)
//   - M3: the arm moved out of isTransientPGRefusal into isRetryableRawDropErr
//     only (the refusals then count against the connect-failure cap)
//     -> TestIsTransientPGRefusal,
//     TestDropRawDB_TerminateRefusalIsBudgetBoundedNotCapped
//   - M4: pgTerminateProcessDenied's text changed ("process" dropped)
//     -> TestDropRawDB_RealTerminateRefusalIsRetried (its premise)
//     The unit rows share the constant, so only the real-server test can see it.
func rawDropCleanup(f fataler, name string, budget time.Duration, p rawDropPolicy, attempt func(context.Context) error) func() {
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		if err := dropRawDB(ctx, p, attempt); err != nil {
			f.Logf("best-effort drop of raw database %q failed; the database leaks: %v", name, err)
			rawDropFailures.Store(name, err)
		}
	}
}

// pgTerminateProcessDenied is PostgreSQL 16's message for the refusal DROP
// DATABASE ... WITH (FORCE) raises (SQLSTATE 42501) when another backend in the
// database belongs to a role the caller cannot signal (TerminateOtherDBBackends).
const pgTerminateProcessDenied = "permission denied to terminate process"

// isTransientPGRefusal reports whether err is a server refusal worth retrying:
// 53300 too_many_connections, 57P03 cannot_connect_now, 55006 object_in_use, or
// a 42501 whose message is exactly pgTerminateProcessDenied (#5820): the backend
// the gate role cannot signal (an autovacuum worker, or the closing session of a
// role it created) exits shortly. Every other 42501 is definitive, including
// dropdb's ownership check that precedes the termination ("must be owner of
// database ...").
func isTransientPGRefusal(err error) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return false
	}
	switch pg.Code {
	case "53300", "57P03", "55006":
		return true
	case "42501":
		return pg.Message == pgTerminateProcessDenied
	}
	return false
}

// retryObjectInUse runs create, retrying ONLY on SQLSTATE 55006 (object_in_use,
// a concurrently-accessed template); any other error returns immediately.
func retryObjectInUse(attempts int, delay time.Duration, create func() error) error {
	var lastErr error
	for i := 0; i < attempts; i++ {
		err := create()
		if err == nil {
			return nil
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "55006" {
			return err
		}
		lastErr = err
		time.Sleep(delay)
	}
	return fmt.Errorf("contention (55006) persisted after %d attempts: %w", attempts, lastErr)
}

// startRawContainer is the testcontainers path: a throwaway Postgres 16
// container. It is a one-line wrapper over startContainerWith, which contains
// the error-branch leak fix (#3122).
func startRawContainer(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(rawContainerStartBudget))
	defer cancel()
	return startRawContainerAdmitted(t, t.Cleanup, ctx, rawContainerStartSlots, runRawPostgres)
}

const (
	rawContainerStartLimit  = 4
	rawContainerStartBudget = 90 * time.Second
	rawContainerReadyBudget = 60 * time.Second
)

// Limit Docker startup/port-inspection pressure, not parallel migration work.
// Every test still owns a separate container. A slot leaves before the test
// starts its SQL assertions, and admission has a separate bounded deadline.
var rawContainerStartSlots = make(chan struct{}, rawContainerStartLimit)

func startRawContainerAdmitted(
	f fataler,
	cleanup func(func()),
	admissionCtx context.Context,
	slots chan struct{},
	run func(context.Context) (testcontainers.Container, connStringFunc, error),
) string {
	f.Helper()
	queuedAt := time.Now()
	if err := admissionCtx.Err(); err != nil {
		f.Fatalf("raw postgres startup admission: %v", err)
		return ""
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-admissionCtx.Done():
		f.Fatalf("raw postgres startup admission: %v", admissionCtx.Err())
		return ""
	}
	if err := admissionCtx.Err(); err != nil {
		f.Fatalf("raw postgres startup admission: %v", err)
		return ""
	}
	if waited := time.Since(queuedAt); waited >= timescale.D(2*time.Second) {
		f.Logf("raw postgres startup admission: waited %s (limit %d)", waited, cap(slots))
	}
	// Queueing cannot spend the Docker startup budget. The slot covers both
	// the ready wait and ConnectionString's mapped-port inspection.
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(rawContainerStartBudget))
	defer cancel()
	return startContainerWith(f, cleanup, ctx, run)
}

// Mutable only in non-parallel hermetic tests, before parallel migration tests
// start. This seam lets those tests exercise the shipped admission call site.
var runRawPostgres = func(ctx context.Context) (testcontainers.Container, connStringFunc, error) {
	c, err := tcpostgres.Run(ctx,
		"postgres:16.16-alpine",
		tcpostgres.WithDatabase("fishhawk"),
		tcpostgres.WithUsername("fishhawk"),
		tcpostgres.WithPassword("fishhawk"),
		testcontainers.WithWaitStrategy(
			wait.ForAll(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(timescale.D(rawContainerReadyBudget)),
				wait.ForListeningPort("5432/tcp").WithStartupTimeout(timescale.D(rawContainerReadyBudget)),
			),
		),
	)
	if err != nil {
		// The module may return a handle alongside a start error. Preserve it
		// so startContainerWith terminates the partially started container.
		return c, nil, err
	}
	return c, func(ctx context.Context) (string, error) {
		return c.ConnectionString(ctx, "sslmode=disable")
	}, nil
}

// startContainerWith is the injectable seam under startContainer. It runs the
// container start via run, and on error TERMINATES the returned handle before
// skipping/fataling — the #3122 leak fix — then, on success, registers the
// terminate cleanup and resolves the connection URL. Splitting run/cleanup out
// of *testing.T is what makes the error branch drivable by startcontainer_test.go
// without Docker; startRawContainer passes t, t.Cleanup and a real tcpostgres.Run.
func startContainerWith(
	f fataler,
	cleanup func(func()),
	startCtx context.Context,
	run func(context.Context) (testcontainers.Container, connStringFunc, error),
) string {
	f.Helper()
	c, connString, err := run(startCtx)
	if err != nil {
		terminateStartFailure(startCtx, c)
		if isDockerUnavailable(err) {
			f.Skipf("Docker not available; skipping integration test: %v", err)
			return "" // fake fataler returns; real *testing.T.Skipf never reaches here
		}
		f.Fatalf("start postgres: %v", err)
		return "" // fake fataler returns; real *testing.T.Fatalf never reaches here
	}
	cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = c.Terminate(ctx)
	})

	url, err := connString(startCtx)
	if err != nil {
		f.Fatalf("conn string: %v", err)
		return ""
	}
	return url
}

// terminateStartFailure terminates a container handle returned ALONGSIDE a start
// error. testcontainers-go returns a non-nil, already-created, already-running
// container even when Run reports an error (generic.go: "At this point `c` might
// not be nil. Give the caller an opportunity to call Destroy on the container."),
// and with ryuk disabled (scripts/test sets TESTCONTAINERS_RYUK_DISABLED=true)
// nothing else reaps it — so this raw-container exemption must terminate it here
// or every start timeout leaks a Postgres container (#3122). Three properties,
// each pinned by a test in startcontainer_test.go:
//
//   - TYPED-NIL guard: postgres.Run returns a nil *PostgresContainer boxed in a
//     non-nil testcontainers.Container interface when the inner container is nil,
//     so a bare `c != nil` is insufficient — the interface is non-nil. reflect
//     catches the typed nil before Terminate dereferences it and panics.
//   - FRESH context, NOT startCtx: startCtx is the start's own deadline, and the
//     budget left on it when a start fails LATE is unpredictable and can be near
//     zero, so cleanup gets its OWN bounded 30s deadline rather than an unknown
//     remainder. startCtx is deliberately not derived from — passing it keeps the
//     choice visible at the call site (and is the counterfactual seam).
//   - Terminate error SWALLOWED: the ORIGINAL start error must reach the caller's
//     Fatalf/Skipf verbatim — the #3122 diagnostic signature must not be replaced
//     by a cleanup error.
func terminateStartFailure(startCtx context.Context, c testcontainers.Container) {
	_ = startCtx // deliberately NOT the cleanup deadline; see the fresh-context note above.
	if c == nil {
		return
	}
	if v := reflect.ValueOf(c); v.Kind() == reflect.Pointer && v.IsNil() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = c.Terminate(ctx)
}

func isDockerUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if os.Getenv("FISHHAWK_SKIP_INTEGRATION") != "" {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"cannot connect to the docker daemon",
		"docker: not found",
		"executable file not found",
		"dial unix /var/run/docker.sock",
	} {
		if strings.Contains(msg, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

// Anti-relaxation + counterfactual evidence for the #2815 conversion
// (recorded here rather than only in the PR body, because implement review is
// diff-only). The conversion replaced hand-counted MigrateDown ladders with
// downThrough, preserving every existing assertion verbatim.
//
//   Assertion inventory (the four complete testing.T idioms for this file, per
//   C2): 888 before -> 645 after.
//     - REMOVED: 281, ALL generic ladder MigrateDown t.Fatalf calls (280
//       "roll back <NNNN>" + 1 "reverse 0053 backfill" — the final step of the
//       0053 down-reversal ladder, worded bespoke but mechanically a ladder
//       step). ZERO t.Error/t.Errorf removed, ZERO t.Fatal (non-f) removed,
//       ZERO non-ladder t.Fatalf removed — no assertion was weakened.
//     - ADDED: 38, all belonging to the new tests/helpers: downThrough (4),
//       migrationVersion (2), highestEmbeddedMigration (2),
//       TestMigrations_EmbeddedFiles contiguity (6),
//       TestDownThrough_ReachesNamedTarget (13), TestMigrateVersion_MalformedURL (2),
//       TestMigrateVersion_FreshDatabase (3), TestMigrateVersion_VersionQueryError (6).
//
//   Counterfactuals against downThrough's landed-version post-condition, each
//   EXECUTED, observed RED on a behavioral landed-version assertion (never a
//   setup error), and restored to GREEN:
//     (a) loop bound v>=want -> v>want (one step SHORT):
//         TestMigrateDown_RemovesTables  -> "landed on version 60, want 59"
//         TestDownThrough_ReachesNamedTarget -> "landed on version 63, want 62"
//     (b) one extra MigrateDown after the loop (one step TOO FAR):
//         TestMigrateDown_RemovesTables  -> "landed on version 58, want 59"
//         TestDownThrough_ReachesNamedTarget -> "landed on version 61, want 62"

// migrationVersion parses a "0063"-style migration name into its numeric
// version. It t.Fatalf's on a non-numeric or zero name — zero is invalid
// because MigrateVersion reserves version 0 for "no migration applied".
func migrationVersion(t *testing.T, target string) uint {
	t.Helper()
	n, err := strconv.ParseUint(target, 10, 64)
	if err != nil {
		t.Fatalf("migrationVersion(%q): not a numeric migration name: %v", target, err)
	}
	if n == 0 {
		t.Fatalf("migrationVersion(%q): zero is not a valid migration number", target)
	}
	return uint(n)
}

// downThrough rolls the schema back until the migration named by target
// has been reverted — i.e. it lands the schema on target-1 — then
// ASSERTS it did. It NAMES its destination instead of counting steps
// from the tip (#2815): it reads the live version via MigrateVersion and
// steps MigrateDown exactly (from - want + 1) times, so a migration
// landing ABOVE target shifts `from` without any edit here. downThrough
// contains no reference to the tip, which is what makes it indifferent
// to migrations added above its target.
//
// The re-read + equality check after the loop is the self-verifying
// post-condition: it fires on EVERY call, so a downThrough site that
// stops one step short or one step too far reddens the calling test on
// this assertion rather than surfacing later as a mysterious schema
// mismatch. TestDownThrough_ReachesNamedTarget pins that this
// post-condition is discriminating.
func downThrough(t *testing.T, url, target string) {
	t.Helper()
	want := migrationVersion(t, target)
	from, _, err := postgres.MigrateVersion(url)
	if err != nil {
		t.Fatalf("MigrateVersion (before rolling back to revert %s): %v", target, err)
	}
	for v := from; v >= want; v-- {
		if err := postgres.MigrateDown(url); err != nil {
			t.Fatalf("MigrateDown (roll back %04d, on the way to reverting %s): %v", v, target, err)
		}
	}
	got, _, err := postgres.MigrateVersion(url)
	if err != nil {
		t.Fatalf("MigrateVersion (after reverting %s): %v", target, err)
	}
	if got != want-1 {
		t.Fatalf("downThrough(%s): landed on version %d, want %d (target-1)", target, got, want-1)
	}
}

// migrationNumPrefix parses the leading "NNNN" numeric prefix of a
// migration file name (the run of digits before the first underscore).
func migrationNumPrefix(name string) (uint64, bool) {
	base := name
	if i := strings.IndexByte(base, '_'); i >= 0 {
		base = base[:i]
	}
	n, err := strconv.ParseUint(base, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// duplicateMigrationPrefixes returns the file names whose numeric prefix
// repeats an earlier file sharing the same up/down suffix. The
// map[uint64]bool sets in TestMigrations_EmbeddedFiles collapse a repeated
// prefix to one key, so two differently named files carrying the same
// number (e.g. 0005_a.up.sql and 0005_b.up.sql) still satisfy the
// matching-pair and contiguous-1..N checks while masking an ambiguous
// migration. This scans the RAW entry list before that deduplication so a
// genuine duplicate reddens, closing the vacuity the map checks cannot see
// (#2815).
func duplicateMigrationPrefixes(entries []string) []string {
	upSeen := map[uint64]bool{}
	downSeen := map[uint64]bool{}
	var dups []string
	for _, e := range entries {
		var seen map[uint64]bool
		switch {
		case strings.HasSuffix(e, ".up.sql"):
			seen = upSeen
		case strings.HasSuffix(e, ".down.sql"):
			seen = downSeen
		default:
			continue
		}
		n, ok := migrationNumPrefix(e)
		if !ok {
			continue
		}
		if seen[n] {
			dups = append(dups, e)
			continue
		}
		seen[n] = true
	}
	return dups
}

// TestMigrations_EmbeddedFiles confirms the //go:embed directive
// captured at least one .up.sql and one .down.sql migration. Catches
// the failure mode where someone moves the migrations directory and
// the embed silently empties.
func TestMigrations_EmbeddedFiles(t *testing.T) {
	t.Parallel()
	checkClockPair(t)
	checkCutoverPair(t)
	keyFiles(t).pairs(t)
	mfs := postgres.Migrations()
	var entries []string
	if err := fs.WalkDir(mfs, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			entries = append(entries, path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk migrations: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one embedded migration file; got none")
	}

	var foundUp, foundDown bool
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e, ".up.sql"):
			foundUp = true
		case strings.HasSuffix(e, ".down.sql"):
			foundDown = true
		}
	}
	if !foundUp {
		t.Errorf("no .up.sql migration found in embed; entries: %v", entries)
	}
	if !foundDown {
		t.Errorf("no .down.sql migration found in embed; entries: %v", entries)
	}

	// Contiguity invariant (#2815). downThrough computes its step count
	// as (from - target + 1) from the LIVE version, which is only
	// correct if the migration numbers form the contiguous run 1..N.
	// MigrateVersion's mapping of a fresh database to version 0 is
	// likewise unambiguous ONLY because no real migration is numbered 0.
	// Enforce both here so the helper's arithmetic and the version
	// mapping rest on a tested invariant, not an assumption: every
	// .up.sql has a matching .down.sql, and the sorted numeric prefixes
	// are exactly 1..N with the LOWEST equal to 1 and no gap or
	// duplicate. This reddens if a future migration skips a number,
	// duplicates one, or (C1) introduces a 0000.
	upNums := map[uint64]bool{}
	downNums := map[uint64]bool{}
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e, ".up.sql"):
			n, ok := migrationNumPrefix(e)
			if !ok {
				t.Errorf("up migration %q has no numeric prefix", e)
				continue
			}
			upNums[n] = true
		case strings.HasSuffix(e, ".down.sql"):
			n, ok := migrationNumPrefix(e)
			if !ok {
				t.Errorf("down migration %q has no numeric prefix", e)
				continue
			}
			downNums[n] = true
		}
	}
	// The upNums/downNums sets above collapse a repeated numeric prefix to
	// one key, so a genuine duplicate (two differently named files with the
	// same number) would satisfy the matching-pair and 1..N checks below
	// while masking an ambiguous migration. Detect duplicates on the raw
	// entry list, BEFORE that deduplication, so they redden here (#2815).
	for _, dup := range duplicateMigrationPrefixes(entries) {
		t.Errorf("migration %q duplicates the numeric prefix of an earlier file; prefixes must be unique per up/down suffix", dup)
	}
	for n := range upNums {
		if !downNums[n] {
			t.Errorf("up migration %04d has no matching .down.sql", n)
		}
	}
	for n := range downNums {
		if !upNums[n] {
			t.Errorf("down migration %04d has no matching .up.sql", n)
		}
	}
	nums := make([]uint64, 0, len(upNums))
	for n := range upNums {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	if len(nums) > 0 {
		if nums[0] != 1 {
			t.Errorf("lowest migration number is %04d, want 0001 "+
				"(MigrateVersion maps a fresh DB to 0, which is only unambiguous while no migration is numbered 0000)", nums[0])
		}
		for i, n := range nums {
			if want := uint64(i + 1); n != want {
				t.Errorf("migration numbers are not contiguous 1..N: at index %d got %04d, want %04d", i, n, want)
				break
			}
		}
	}
}

// TestMigrations_DuplicatePrefixDetected pins duplicateMigrationPrefixes as a
// counterfactual vehicle for the fix to the vacuity #2815 review flagged: the
// map-based checks in TestMigrations_EmbeddedFiles run on the REAL embed, which
// has no duplicates, so they can never observe a duplicate go RED. The
// "duplicate up prefix, gapless overall" case is the exact shape the map checks
// miss — a repeated 0002 with 1..N otherwise complete — and it must be reported.
// Counterfactual (verified): dropping the `if seen[n]` branch in
// duplicateMigrationPrefixes leaves that case with zero duplicates and reddens
// this test on "want at least one".
func TestMigrations_DuplicatePrefixDetected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		entries []string
		wantDup bool
	}{
		{
			name:    "clean 1..N",
			entries: []string{"0001_a.up.sql", "0001_a.down.sql", "0002_b.up.sql", "0002_b.down.sql"},
			wantDup: false,
		},
		{
			name: "duplicate up prefix, gapless overall",
			entries: []string{
				"0001_a.up.sql", "0001_a.down.sql",
				"0002_b.up.sql", "0002_b.down.sql",
				"0002_c.up.sql", "0002_c.down.sql",
			},
			wantDup: true,
		},
		{
			// Up-only duplicate: exercises the upSeen branch in
			// isolation. The "duplicate up prefix, gapless overall" case
			// above repeats BOTH suffixes, so it still reports a duplicate
			// via downSeen even if up detection is broken; this case has no
			// repeated .down.sql prefix, so it reddens only when the upSeen
			// branch actually fires.
			name: "duplicate up prefix only",
			entries: []string{
				"0001_a.up.sql", "0001_a.down.sql",
				"0002_b.up.sql", "0002_b.down.sql",
				"0002_c.up.sql",
			},
			wantDup: true,
		},
		{
			name: "duplicate down prefix only",
			entries: []string{
				"0001_a.up.sql", "0001_a.down.sql",
				"0001_b.down.sql",
			},
			wantDup: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := duplicateMigrationPrefixes(tc.entries)
			switch {
			case tc.wantDup && len(got) == 0:
				t.Errorf("duplicateMigrationPrefixes(%v) reported no duplicates, want at least one", tc.entries)
			case !tc.wantDup && len(got) != 0:
				t.Errorf("duplicateMigrationPrefixes(%v) = %v, want no duplicates", tc.entries, got)
			}
		})
	}
}

func TestConnect_HappyPath(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Errorf("post-Connect Ping: %v", err)
	}
}

func TestConnect_MalformedURL(t *testing.T) {
	t.Parallel()
	_, err := postgres.Connect(context.Background(), "not-a-url-at-all")
	if err == nil {
		t.Fatal("expected error on malformed URL")
	}
}

func TestConnect_UnreachableHost(t *testing.T) {
	t.Parallel()
	// 127.0.0.1:1 is a privileged port no daemon listens on by default.
	// Use a tight context deadline so the test completes quickly even
	// if the OS would otherwise wait for the connect syscall to time
	// out.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := postgres.Connect(ctx, "postgres://x:y@127.0.0.1:1/db?sslmode=disable")
	if err == nil {
		t.Fatal("expected error connecting to unreachable host")
	}
}

func TestMigrateUp_AppliesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	url := startContainer(t)

	// First application creates the schema.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("first MigrateUp: %v", err)
	}

	// Verify a known table exists.
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`,
	).Scan(&n); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if n != 1 {
		t.Errorf("'runs' table count after MigrateUp = %d, want 1", n)
	}

	// 0035 (#1231) widened stages_state_check to admit
	// 'awaiting_scope_decision' and added the scope_completeness_park
	// column. Confirm both are present after a full MigrateUp.
	var stageStateCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'stages_state_check'`,
	).Scan(&stageStateCheckDef); err != nil {
		t.Fatalf("query stages_state_check constraint def: %v", err)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_scope_decision") {
		t.Errorf("stages_state_check after MigrateUp does not admit 'awaiting_scope_decision': %s", stageStateCheckDef)
	}
	var scopeParkCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'scope_completeness_park'`,
	).Scan(&scopeParkCol); err != nil {
		t.Fatalf("query stages.scope_completeness_park column: %v", err)
	}
	if scopeParkCol != 1 {
		t.Errorf("stages.scope_completeness_park count after MigrateUp = %d, want 1", scopeParkCol)
	}

	// 0070 (#2541, E48.96) added the stages.progress heartbeat column. Confirm
	// it is present after a full MigrateUp.
	var stagesProgressCol int
	if err := pool.QueryRow(context.Background(), stagesProgressColumnSQL).Scan(&stagesProgressCol); err != nil {
		t.Fatalf("query stages.progress column: %v", err)
	}
	if stagesProgressCol != 1 {
		t.Errorf("stages.progress count after MigrateUp = %d, want 1 (0070)", stagesProgressCol)
	}

	// 0072 (#2744, E67.69) added the stages.dispatched_at dispatch-clock column.
	// Confirm it is present after a full MigrateUp.
	var stagesDispatchedAtCol int
	if err := pool.QueryRow(context.Background(), stagesDispatchedAtColumnSQL).Scan(&stagesDispatchedAtCol); err != nil {
		t.Fatalf("query stages.dispatched_at column: %v", err)
	}
	if stagesDispatchedAtCol != 1 {
		t.Errorf("stages.dispatched_at count after MigrateUp = %d, want 1 (0072)", stagesDispatchedAtCol)
	}

	// 0036 (#1346) added the runs.runner_kind_resolved lock flag. Confirm it
	// is present after a full MigrateUp.
	var runnerKindResolvedCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'runner_kind_resolved'`,
	).Scan(&runnerKindResolvedCol); err != nil {
		t.Fatalf("query runs.runner_kind_resolved column: %v", err)
	}
	if runnerKindResolvedCol != 1 {
		t.Errorf("runs.runner_kind_resolved count after MigrateUp = %d, want 1", runnerKindResolvedCol)
	}

	// 0037 (#1385) widened artifacts_kind_check to admit 'deployment'.
	// Confirm the CHECK names it after a full MigrateUp.
	var artifactsKindCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'artifacts_kind_check'`,
	).Scan(&artifactsKindCheckDef); err != nil {
		t.Fatalf("query artifacts_kind_check constraint def: %v", err)
	}
	if !strings.Contains(artifactsKindCheckDef, "deployment") {
		t.Errorf("artifacts_kind_check after MigrateUp does not admit 'deployment': %s", artifactsKindCheckDef)
	}
	// 0045 (#1531) widened artifacts_kind_check to admit 'acceptance' (the
	// acceptance-evidence artifact, E31.3 / ADR-049). Confirm the CHECK names
	// it after a full MigrateUp — without this widening a real acceptance
	// artifact row is uninsertable (SQLSTATE 23514).
	if !strings.Contains(artifactsKindCheckDef, "acceptance") {
		t.Errorf("artifacts_kind_check after MigrateUp does not admit 'acceptance': %s", artifactsKindCheckDef)
	}

	// 0038 (#1400) widened stages_type_check to admit 'deploy' and
	// stages_state_check to admit the two deploy states
	// 'awaiting_deploy_approval' and 'awaiting_deployment'. Confirm both
	// CHECKs name them after a full MigrateUp — without this widening a
	// real deploy stage row is uninsertable (SQLSTATE 23514).
	var stageTypeCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'stages_type_check'`,
	).Scan(&stageTypeCheckDef); err != nil {
		t.Fatalf("query stages_type_check constraint def: %v", err)
	}
	if !strings.Contains(stageTypeCheckDef, "deploy") {
		t.Errorf("stages_type_check after MigrateUp does not admit 'deploy': %s", stageTypeCheckDef)
	}
	// 0044 (#1519) widened stages_type_check to admit 'acceptance' (no new
	// state — acceptance rides the existing agent-stage lifecycle). Confirm
	// the CHECK names it after a full MigrateUp.
	if !strings.Contains(stageTypeCheckDef, "acceptance") {
		t.Errorf("stages_type_check after MigrateUp does not admit 'acceptance': %s", stageTypeCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_deploy_approval") {
		t.Errorf("stages_state_check after MigrateUp does not admit 'awaiting_deploy_approval': %s", stageStateCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_deployment") {
		t.Errorf("stages_state_check after MigrateUp does not admit 'awaiting_deployment': %s", stageStateCheckDef)
	}
	// 0053 (#1912) widened stages_state_check to admit the parked-for-host-
	// dispatch state 'awaiting_host_dispatch' (the #1912 split of the conflated
	// local 'dispatched' state). Confirm the CHECK names it after a full
	// MigrateUp — without this widening a real awaiting_host_dispatch row is
	// uninsertable (SQLSTATE 23514).
	if !strings.Contains(stageStateCheckDef, "awaiting_host_dispatch") {
		t.Errorf("stages_state_check after MigrateUp does not admit 'awaiting_host_dispatch': %s", stageStateCheckDef)
	}

	// 0039 (#1437) added the campaigns + campaign_items tables (the
	// campaign keystone). Confirm both exist after a full MigrateUp.
	var campaignsTable, campaignItemsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaigns'`,
	).Scan(&campaignsTable); err != nil {
		t.Fatalf("query campaigns table: %v", err)
	}
	if campaignsTable != 1 {
		t.Errorf("'campaigns' table count after MigrateUp = %d, want 1", campaignsTable)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaign_items'`,
	).Scan(&campaignItemsTable); err != nil {
		t.Fatalf("query campaign_items table: %v", err)
	}
	if campaignItemsTable != 1 {
		t.Errorf("'campaign_items' table count after MigrateUp = %d, want 1", campaignItemsTable)
	}

	// 0040 (#1446) widened campaigns_state_check + campaign_items_state_check
	// to admit 'paused', added campaigns.pause_policy, and added the nullable
	// campaign_items.pause_reason JSONB. Confirm the columns exist and a
	// 'paused' campaign + item row insert succeeds (the widened CHECK) —
	// without the widening a paused row is uninsertable (SQLSTATE 23514).
	var pausePolicyCol, pauseReasonCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'pause_policy'`,
	).Scan(&pausePolicyCol); err != nil {
		t.Fatalf("query campaigns.pause_policy column: %v", err)
	}
	if pausePolicyCol != 1 {
		t.Errorf("campaigns.pause_policy count after MigrateUp = %d, want 1", pausePolicyCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaign_items' AND column_name = 'pause_reason'`,
	).Scan(&pauseReasonCol); err != nil {
		t.Fatalf("query campaign_items.pause_reason column: %v", err)
	}
	if pauseReasonCol != 1 {
		t.Errorf("campaign_items.pause_reason count after MigrateUp = %d, want 1", pauseReasonCol)
	}
	campaignID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'r', 'issue:1', 'paused')`,
		campaignID,
	); err != nil {
		t.Errorf("insert 'paused' campaign after MigrateUp failed (widened CHECK?): %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state, pause_reason)
		 VALUES ($1, $2, 'issue:2', 'paused', '{"page_event":"campaign_gate_paged"}'::jsonb)`,
		uuid.New(), campaignID,
	); err != nil {
		t.Errorf("insert 'paused' campaign_item after MigrateUp failed (widened CHECK?): %v", err)
	}

	// 0041 (#1451) added the nullable campaigns.operator_agent JSONB column —
	// the campaign-level delegation override. Confirm it exists and a non-null
	// block round-trips (an additive nullable column, no CHECK).
	var operatorAgentCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'operator_agent'`,
	).Scan(&operatorAgentCol); err != nil {
		t.Fatalf("query campaigns.operator_agent column: %v", err)
	}
	if operatorAgentCol != 1 {
		t.Errorf("campaigns.operator_agent count after MigrateUp = %d, want 1", operatorAgentCol)
	}
	overrideID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state, operator_agent)
		 VALUES ($1, 'r', 'issue:9', 'pending', '{"may_approve":"solo_low"}'::jsonb)`,
		overrideID,
	); err != nil {
		t.Errorf("insert campaign with operator_agent after MigrateUp failed: %v", err)
	}
	var operatorAgentBack string
	if err := pool.QueryRow(context.Background(),
		`SELECT operator_agent::text FROM campaigns WHERE id = $1`, overrideID,
	).Scan(&operatorAgentBack); err != nil {
		t.Fatalf("read back operator_agent: %v", err)
	}
	if !strings.Contains(operatorAgentBack, "may_approve") {
		t.Errorf("operator_agent round-trip = %q, want it to contain may_approve", operatorAgentBack)
	}

	// 0042 (#1455) added the nullable campaigns.idempotency_key TEXT column +
	// the partial unique index over (repo, idempotency_key). Confirm the column
	// exists and the index dedups: two campaigns sharing (repo, key) conflict,
	// while NULL keys never collide.
	var idempotencyKeyCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'idempotency_key'`,
	).Scan(&idempotencyKeyCol); err != nil {
		t.Fatalf("query campaigns.idempotency_key column: %v", err)
	}
	if idempotencyKeyCol != 1 {
		t.Errorf("campaigns.idempotency_key count after MigrateUp = %d, want 1", idempotencyKeyCol)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state, idempotency_key)
		 VALUES ($1, 'idem/r', 'issue:1', 'pending', 'k1')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert campaign with idempotency_key after MigrateUp failed: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state, idempotency_key)
		 VALUES ($1, 'idem/r', 'issue:2', 'pending', 'k1')`,
		uuid.New(),
	); err == nil {
		t.Error("duplicate (repo, idempotency_key) insert succeeded, want unique-index conflict")
	}
	// Two NULL-key campaigns in the same repo do not collide (partial index).
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'idem/r', 'issue:3', 'pending')`,
			uuid.New(),
		); err != nil {
			t.Errorf("NULL-key campaign insert #%d failed (partial index should exclude NULLs): %v", i, err)
		}
	}

	// 0049 (#1551) added the campaign_items.autonomy TEXT column (NOT NULL
	// DEFAULT '') with a fail-closed CHECK admitting only ('','low','medium',
	// 'high'). Confirm the column exists, a known tier inserts and reads back,
	// and an out-of-set value is rejected by the CHECK (SQLSTATE 23514).
	var autonomyCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaign_items' AND column_name = 'autonomy'`,
	).Scan(&autonomyCol); err != nil {
		t.Fatalf("query campaign_items.autonomy column: %v", err)
	}
	if autonomyCol != 1 {
		t.Errorf("campaign_items.autonomy count after MigrateUp = %d, want 1", autonomyCol)
	}
	autonomyItemID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state, autonomy)
		 VALUES ($1, $2, 'issue:autonomy', 'pending', 'low')`,
		autonomyItemID, campaignID,
	); err != nil {
		t.Errorf("insert campaign_item with autonomy='low' after MigrateUp failed: %v", err)
	}
	var readAutonomy string
	if err := pool.QueryRow(context.Background(),
		`SELECT autonomy FROM campaign_items WHERE id = $1`, autonomyItemID,
	).Scan(&readAutonomy); err != nil {
		t.Fatalf("read autonomy column after MigrateUp: %v", err)
	}
	if readAutonomy != "low" {
		t.Errorf("campaign_items.autonomy read-back = %q, want low", readAutonomy)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state, autonomy)
		 VALUES ($1, $2, 'issue:bogus', 'pending', 'bogus')`,
		uuid.New(), campaignID,
	); err == nil {
		t.Error("insert campaign_item with autonomy='bogus' succeeded, want CHECK-constraint rejection")
	}

	// 0050 (#1708) added the nullable api_tokens.auth_method (DEFAULT 'static',
	// CHECK IN ('static','oauth')) and provider TEXT columns. Confirm both
	// columns exist, a row inserted without auth_method reads back the 'static'
	// default with a NULL provider, an explicit ('oauth','github') row round-
	// trips, and an out-of-set auth_method is rejected by the fail-closed CHECK
	// (SQLSTATE 23514).
	var authMethodCol, providerCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'api_tokens' AND column_name = 'auth_method'`,
	).Scan(&authMethodCol); err != nil {
		t.Fatalf("query api_tokens.auth_method column: %v", err)
	}
	if authMethodCol != 1 {
		t.Errorf("api_tokens.auth_method count after MigrateUp = %d, want 1", authMethodCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'api_tokens' AND column_name = 'provider'`,
	).Scan(&providerCol); err != nil {
		t.Fatalf("query api_tokens.provider column: %v", err)
	}
	if providerCol != 1 {
		t.Errorf("api_tokens.provider count after MigrateUp = %d, want 1", providerCol)
	}
	staticTokenID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO api_tokens (id, subject, token_hash, scopes)
		 VALUES ($1, 'github:1', 'hash-static', '{}')`,
		staticTokenID,
	); err != nil {
		t.Errorf("insert api_token without auth_method after MigrateUp failed: %v", err)
	}
	var staticMethod string
	var staticProvider *string
	if err := pool.QueryRow(context.Background(),
		`SELECT auth_method, provider FROM api_tokens WHERE id = $1`, staticTokenID,
	).Scan(&staticMethod, &staticProvider); err != nil {
		t.Fatalf("read back api_token auth_method/provider: %v", err)
	}
	if staticMethod != "static" {
		t.Errorf("api_tokens.auth_method default = %q, want static", staticMethod)
	}
	if staticProvider != nil {
		t.Errorf("api_tokens.provider default = %q, want NULL", *staticProvider)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO api_tokens (id, subject, token_hash, scopes, auth_method, provider)
		 VALUES ($1, 'github:2', 'hash-oauth', '{}', 'oauth', 'github')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert oauth api_token after MigrateUp failed (widened CHECK?): %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO api_tokens (id, subject, token_hash, scopes, auth_method)
		 VALUES ($1, 'github:3', 'hash-bogus', '{}', 'bogus')`,
		uuid.New(),
	); err == nil {
		t.Error("insert api_token with auth_method='bogus' succeeded, want CHECK-constraint rejection")
	}

	// 0052 (#1854, ADR-057 / ADR-058) created the accounts + installations
	// tenancy tables carrying a forge `provider` discriminator at birth. These
	// are behavioral done-means assertions (a comment-only touch cannot pass):
	// both tables exist; provider defaults to 'github'; the CHECK admits
	// 'gitlab' but rejects 'bitbucket' (the additive-provider guarantee);
	// (provider, account_key) is unique; the endpoint columns are forge-neutral
	// (no accounts column matches 'github_%'); and an installation's provider is
	// pinned to its account's by the composite FK.
	var accountsTable, installationsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'accounts'`,
	).Scan(&accountsTable); err != nil {
		t.Fatalf("query accounts table: %v", err)
	}
	if accountsTable != 1 {
		t.Errorf("'accounts' table count after MigrateUp = %d, want 1", accountsTable)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'installations'`,
	).Scan(&installationsTable); err != nil {
		t.Fatalf("query installations table: %v", err)
	}
	if installationsTable != 1 {
		t.Errorf("'installations' table count after MigrateUp = %d, want 1", installationsTable)
	}
	// Default mode: INSERT omitting provider reads back the shipped 'github'
	// default (asserts the DEFAULT, not just column presence).
	githubAccountID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, account_key) VALUES ($1, 'acme-corp')`,
		githubAccountID,
	); err != nil {
		t.Errorf("insert account without provider after MigrateUp failed: %v", err)
	}
	var accountProvider, accountGranularity string
	if err := pool.QueryRow(context.Background(),
		`SELECT provider, granularity FROM accounts WHERE id = $1`, githubAccountID,
	).Scan(&accountProvider, &accountGranularity); err != nil {
		t.Fatalf("read back account provider/granularity: %v", err)
	}
	if accountProvider != "github" {
		t.Errorf("accounts.provider default = %q, want github", accountProvider)
	}
	if accountGranularity != "enterprise" {
		t.Errorf("accounts.granularity default = %q, want enterprise", accountGranularity)
	}
	// CHECK fail-closed mode: an out-of-set provider is rejected on accounts.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key) VALUES ($1, 'bitbucket', 'bb-team')`,
		uuid.New(),
	); err == nil {
		t.Error("insert account with provider='bitbucket' succeeded, want accounts_provider_check rejection")
	}
	// Additive-provider mode: 'gitlab' succeeds (the guarantee #1854 exists to
	// preserve — a narrower CHECK would fail this).
	gitlabAccountID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key, granularity)
		 VALUES ($1, 'gitlab', 'acme-group', 'group')`,
		gitlabAccountID,
	); err != nil {
		t.Errorf("insert account with provider='gitlab' after MigrateUp failed (narrower CHECK?): %v", err)
	}
	// Uniqueness mode: a duplicate (provider, account_key) is rejected. The
	// same account_key under a DIFFERENT provider does NOT collide (the key is
	// provider-scoped).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key) VALUES ($1, 'github', 'acme-corp')`,
		uuid.New(),
	); err == nil {
		t.Error("duplicate (github, acme-corp) account insert succeeded, want unique-constraint conflict")
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key, granularity)
		 VALUES ($1, 'gitlab', 'acme-corp', 'group')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert (gitlab, acme-corp) account failed, want success (account_key is provider-scoped): %v", err)
	}
	// 0077 (#2925, E44.35) widened accounts_granularity_check to admit 'user' —
	// the personal-namespace tier. This is a behavioral done-means assertion (a
	// comment-only touch cannot pass): an accounts row with granularity='user'
	// now INSERTs where it previously violated the CHECK (SQLSTATE 23514), while
	// an out-of-set granularity is still rejected by the fail-closed CHECK.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key, granularity)
		 VALUES ($1, 'github', 'octocat', 'user')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert granularity='user' account after MigrateUp failed (widened CHECK?): %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, provider, account_key, granularity)
		 VALUES ($1, 'github', 'bogus-key', 'team')`,
		uuid.New(),
	); err == nil {
		t.Error("insert account with granularity='team' succeeded, want accounts_granularity_check rejection")
	}
	// Forge-neutral-naming mode (Amendment A1 relocation, 0055): the endpoint-
	// config columns forge_base_url/oauth_base_url now live on INSTALLATIONS,
	// not accounts — a forge-agnostic workspace spanning a github.com install and
	// a gitlab.com group cannot share one per-account base URL. Assert they are
	// PRESENT on installations and ABSENT from accounts, and that NEITHER table
	// carries a provider-named endpoint column (pins acceptance criterion 2 as a
	// test on both tables).
	var forgeBaseURLOnInstallations, oauthBaseURLOnInstallations int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'installations' AND column_name = 'forge_base_url'`,
	).Scan(&forgeBaseURLOnInstallations); err != nil {
		t.Fatalf("query installations.forge_base_url column: %v", err)
	}
	if forgeBaseURLOnInstallations != 1 {
		t.Errorf("installations.forge_base_url count after MigrateUp = %d, want 1 (Amendment A1 relocation)", forgeBaseURLOnInstallations)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'installations' AND column_name = 'oauth_base_url'`,
	).Scan(&oauthBaseURLOnInstallations); err != nil {
		t.Fatalf("query installations.oauth_base_url column: %v", err)
	}
	if oauthBaseURLOnInstallations != 1 {
		t.Errorf("installations.oauth_base_url count after MigrateUp = %d, want 1 (Amendment A1 relocation)", oauthBaseURLOnInstallations)
	}
	var forgeBaseURLOnAccounts, oauthBaseURLOnAccounts int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name = 'forge_base_url'`,
	).Scan(&forgeBaseURLOnAccounts); err != nil {
		t.Fatalf("query accounts.forge_base_url column: %v", err)
	}
	if forgeBaseURLOnAccounts != 0 {
		t.Errorf("accounts.forge_base_url count after MigrateUp = %d, want 0 (0055 dropped it from accounts, Amendment A1)", forgeBaseURLOnAccounts)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name = 'oauth_base_url'`,
	).Scan(&oauthBaseURLOnAccounts); err != nil {
		t.Fatalf("query accounts.oauth_base_url column: %v", err)
	}
	if oauthBaseURLOnAccounts != 0 {
		t.Errorf("accounts.oauth_base_url count after MigrateUp = %d, want 0 (0055 dropped it from accounts, Amendment A1)", oauthBaseURLOnAccounts)
	}
	var githubNamedAccountCols, githubNamedInstallationCols int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name LIKE 'github_%'`,
	).Scan(&githubNamedAccountCols); err != nil {
		t.Fatalf("query accounts github_%% columns: %v", err)
	}
	if githubNamedAccountCols != 0 {
		t.Errorf("accounts has %d column(s) named 'github_%%', want 0 (endpoint columns must be forge-neutral)", githubNamedAccountCols)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'installations' AND column_name LIKE 'github_%'`,
	).Scan(&githubNamedInstallationCols); err != nil {
		t.Fatalf("query installations github_%% columns: %v", err)
	}
	if githubNamedInstallationCols != 0 {
		t.Errorf("installations has %d column(s) named 'github_%%', want 0 (endpoint columns must be forge-neutral)", githubNamedInstallationCols)
	}
	// An installations row FK'd to the github account inserts and reads back its
	// TEXT credential-scope key.
	installationID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, installation_ref) VALUES ($1, $2, '4242')`,
		installationID, githubAccountID,
	); err != nil {
		t.Errorf("insert installation FK'd to github account after MigrateUp failed: %v", err)
	}
	var installationProvider, installationRef string
	if err := pool.QueryRow(context.Background(),
		`SELECT provider, installation_ref FROM installations WHERE id = $1`, installationID,
	).Scan(&installationProvider, &installationRef); err != nil {
		t.Fatalf("read back installation provider/ref: %v", err)
	}
	if installationProvider != "github" {
		t.Errorf("installations.provider default = %q, want github", installationProvider)
	}
	if installationRef != "4242" {
		t.Errorf("installations.installation_ref round-trip = %q, want 4242", installationRef)
	}
	// CHECK fail-closed mode (installations): an out-of-set provider is rejected.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'bitbucket', 'bb-1')`,
		uuid.New(), githubAccountID,
	); err == nil {
		t.Error("insert installation with provider='bitbucket' succeeded, want installations_provider_check rejection")
	}
	// Provider-coherence mode: an installation whose provider differs from its
	// account's is rejected by the composite FK (the github account has no
	// (id, 'gitlab') row to reference).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'gitlab', 'mismatch-1')`,
		uuid.New(), githubAccountID,
	); err == nil {
		t.Error("insert installation whose provider ('gitlab') differs from its account's ('github') succeeded, want composite-FK rejection")
	}
	// An installation matching its account's provider succeeds via the composite FK.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'gitlab', 'gl-auth-1')`,
		uuid.New(), gitlabAccountID,
	); err != nil {
		t.Errorf("insert gitlab installation FK'd to gitlab account failed, want success (composite FK matches): %v", err)
	}
	// Uniqueness mode (installations): a duplicate (provider, installation_ref) is
	// rejected by the UNIQUE (provider, installation_ref). The FIRST '4242' row inserted
	// above (github, FK'd to githubAccountID) makes a second (github, '4242') a
	// conflict — this is the exercised failure path for the UNIQUE constraint. The
	// same installation_ref under a DIFFERENT provider does NOT collide (the key is
	// provider-scoped), mirroring the accounts (provider, account_key) pair above.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'github', '4242')`,
		uuid.New(), githubAccountID,
	); err == nil {
		t.Error("duplicate (github, 4242) installation insert succeeded, want unique-constraint conflict")
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'gitlab', '4242')`,
		uuid.New(), gitlabAccountID,
	); err != nil {
		t.Errorf("insert (gitlab, 4242) installation failed, want success (installation_ref is provider-scoped): %v", err)
	}

	// 0054 (#1861, ADR-058 / E45.8) widened runs_runner_kind_check to admit
	// 'gitlab_ci' — the additive, dormant GitLab pipeline dispatch backend. This
	// is a behavioral done-means assertion (a comment-only touch cannot pass): a
	// run row with runner_kind='gitlab_ci' now INSERTs where it previously
	// violated the CHECK (SQLSTATE 23514), while an out-of-set runner_kind is
	// still rejected by the fail-closed CHECK.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'gitlab_ci')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert runner_kind='gitlab_ci' run after MigrateUp failed (widened CHECK?): %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'gitlab_pipeline')`,
		uuid.New(),
	); err == nil {
		t.Error("insert run with runner_kind='gitlab_pipeline' succeeded, want runs_runner_kind_check rejection")
	}

	// 0055 (#1825, E44.1, ADR-057 / ADR-058) threads a nullable account_id FK
	// through every root entity and adds the account_members membership table.
	// These are behavioral done-means assertions (a comment-only touch cannot
	// pass): account_id must exist, be NULLABLE, and carry a <t>_account_id_fkey
	// FK to accounts on ALL EIGHT threaded root tables.
	for _, tbl := range []string{
		"runs", "campaigns", "refinement_drafts", "refinement_decisions",
		"refinement_filing_sessions", "refinement_filed_items", "api_tokens", "audit_entries",
	} {
		var isNullable string
		if err := pool.QueryRow(context.Background(),
			`SELECT is_nullable FROM information_schema.columns
			 WHERE table_name = $1 AND column_name = 'account_id'`, tbl,
		).Scan(&isNullable); err != nil {
			t.Fatalf("query %s.account_id column (missing?): %v", tbl, err)
		}
		if isNullable != "YES" {
			t.Errorf("%s.account_id is_nullable after MigrateUp = %q, want YES (nullable throughout E44.1)", tbl, isNullable)
		}
		var fkCount int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.table_constraints
			 WHERE table_name = $1 AND constraint_name = $2 AND constraint_type = 'FOREIGN KEY'`,
			tbl, tbl+"_account_id_fkey",
		).Scan(&fkCount); err != nil {
			t.Fatalf("query %s_account_id_fkey: %v", tbl, err)
		}
		if fkCount != 1 {
			t.Errorf("%s_account_id_fkey count after MigrateUp = %d, want 1", tbl, fkCount)
		}
	}

	// account_members: the forge-neutral membership table. Assert it exists, its
	// provider CHECK admits 'gitlab' (FK'd to the gitlab account) but rejects
	// 'bitbucket', and its composite FK rejects a member whose (account_id,
	// provider) has no matching account.
	var accountMembersTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'account_members'`,
	).Scan(&accountMembersTable); err != nil {
		t.Fatalf("query account_members table: %v", err)
	}
	if accountMembersTable != 1 {
		t.Errorf("'account_members' table count after MigrateUp = %d, want 1", accountMembersTable)
	}
	// Happy path: a member FK'd to the github account inserts (provider defaults
	// to 'github').
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, member_ref) VALUES ($1, $2, 'octocat')`,
		uuid.New(), githubAccountID,
	); err != nil {
		t.Errorf("insert account_member FK'd to github account after MigrateUp failed: %v", err)
	}
	// CHECK admits 'gitlab' (FK'd to the gitlab account — the additive-provider
	// guarantee; a narrower CHECK would fail this).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, provider, member_ref)
		 VALUES ($1, $2, 'gitlab', 'gl-user')`,
		uuid.New(), gitlabAccountID,
	); err != nil {
		t.Errorf("insert account_member with provider='gitlab' FK'd to gitlab account failed (narrower CHECK?): %v", err)
	}
	// CHECK fail-closed: an out-of-set provider is rejected by
	// account_members_provider_check. Assert the specific constraint name, not
	// merely that some error fired — a bitbucket member FK'd to the github
	// account ALSO violates the composite FK (no (id, 'bitbucket') accounts row),
	// so a non-nil error alone would pass even if the provider CHECK were dropped.
	// Pinning the constraint name proves the CHECK, not the FK, is the rejector.
	_, err = pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, provider, member_ref)
		 VALUES ($1, $2, 'bitbucket', 'bb-user')`,
		uuid.New(), githubAccountID,
	)
	var bitbucketErr *pgconn.PgError
	if !errors.As(err, &bitbucketErr) {
		t.Errorf("insert account_member with provider='bitbucket' returned %v, want *pgconn.PgError from account_members_provider_check", err)
	} else if bitbucketErr.ConstraintName != "account_members_provider_check" {
		t.Errorf("insert account_member with provider='bitbucket' rejected by constraint %q, want account_members_provider_check (the CHECK, not the composite FK)", bitbucketErr.ConstraintName)
	}
	// Composite FK fail-closed: a member whose provider ('gitlab') differs from
	// its account's ('github') is rejected — the github account has no
	// (id, 'gitlab') row to reference.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, provider, member_ref)
		 VALUES ($1, $2, 'gitlab', 'mismatch-user')`,
		uuid.New(), githubAccountID,
	); err == nil {
		t.Error("insert account_member whose provider ('gitlab') differs from its account's ('github') succeeded, want composite-FK rejection")
	}

	// 0056 (#1827, E44.3, ADR-057 Amendment A2) binds sessions to their
	// admitting account and stands up the admission-model columns. Behavioral
	// done-means assertions: sessions.account_id exists, is NULLABLE, and
	// carries sessions_account_id_fkey; account_members.origin defaults to
	// 'invited', admits 'auto_join', and rejects an out-of-set origin via
	// account_members_origin_check; accounts.auto_join_role exists nullable.
	var sessionsAccountIDNullable string
	if err := pool.QueryRow(context.Background(),
		`SELECT is_nullable FROM information_schema.columns
		 WHERE table_name = 'sessions' AND column_name = 'account_id'`,
	).Scan(&sessionsAccountIDNullable); err != nil {
		t.Fatalf("query sessions.account_id column (missing?): %v", err)
	}
	if sessionsAccountIDNullable != "YES" {
		t.Errorf("sessions.account_id is_nullable after MigrateUp = %q, want YES", sessionsAccountIDNullable)
	}
	var sessionsAccountFK int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.table_constraints
		 WHERE table_name = 'sessions' AND constraint_name = 'sessions_account_id_fkey'
		   AND constraint_type = 'FOREIGN KEY'`,
	).Scan(&sessionsAccountFK); err != nil {
		t.Fatalf("query sessions_account_id_fkey: %v", err)
	}
	if sessionsAccountFK != 1 {
		t.Errorf("sessions_account_id_fkey count after MigrateUp = %d, want 1", sessionsAccountFK)
	}
	// origin defaults to 'invited' (the pre-0056 rows' semantics)...
	var octoOrigin string
	if err := pool.QueryRow(context.Background(),
		`SELECT origin FROM account_members WHERE member_ref = 'octocat'`,
	).Scan(&octoOrigin); err != nil {
		t.Fatalf("read account_members.origin (missing column?): %v", err)
	}
	if octoOrigin != "invited" {
		t.Errorf("account_members.origin default = %q, want invited", octoOrigin)
	}
	// ...admits 'auto_join'...
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, member_ref, origin, role)
		 VALUES ($1, $2, 'auto-joiner', 'auto_join', 'member')`,
		uuid.New(), githubAccountID,
	); err != nil {
		t.Errorf("insert account_member with origin='auto_join' failed (narrower CHECK?): %v", err)
	}
	// ...and rejects an out-of-set origin via the named CHECK.
	_, err = pool.Exec(context.Background(),
		`INSERT INTO account_members (id, account_id, member_ref, origin)
		 VALUES ($1, $2, 'synced-user', 'synced')`,
		uuid.New(), githubAccountID,
	)
	var originErr *pgconn.PgError
	if !errors.As(err, &originErr) {
		t.Errorf("insert account_member with origin='synced' returned %v, want *pgconn.PgError from account_members_origin_check", err)
	} else if originErr.ConstraintName != "account_members_origin_check" {
		t.Errorf("insert account_member with origin='synced' rejected by constraint %q, want account_members_origin_check", originErr.ConstraintName)
	}
	var autoJoinRoleNullable string
	if err := pool.QueryRow(context.Background(),
		`SELECT is_nullable FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name = 'auto_join_role'`,
	).Scan(&autoJoinRoleNullable); err != nil {
		t.Fatalf("query accounts.auto_join_role column (missing?): %v", err)
	}
	if autoJoinRoleNullable != "YES" {
		t.Errorf("accounts.auto_join_role is_nullable after MigrateUp = %q, want YES (NULL = no auto-join policy)", autoJoinRoleNullable)
	}

	// 0057 (#1830, E44.6, ADR-057) enabled + FORCED row-level security with a
	// <table>_tenant_isolation policy on every account-scoped table: the eight
	// 0055 root tables, 0056's sessions, and stages (scoped via its parent
	// run). Done-means shape pin — an empty/no-op migration fails these. The
	// assertions are shape-only by necessity: this test connects as the
	// superuser owner, which bypasses RLS even under FORCE; the behavioral
	// isolation proof under a purpose-created non-superuser NOBYPASSRLS role
	// is rls_test.go.
	for _, tbl := range []string{
		"runs", "campaigns", "refinement_drafts", "refinement_decisions",
		"refinement_filing_sessions", "refinement_filed_items", "api_tokens",
		"audit_entries", "sessions", "stages",
	} {
		var rowSec, forceSec bool
		if err := pool.QueryRow(context.Background(),
			`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = $1`, tbl,
		).Scan(&rowSec, &forceSec); err != nil {
			t.Fatalf("query %s pg_class RLS flags: %v", tbl, err)
		}
		if !rowSec || !forceSec {
			t.Errorf("%s relrowsecurity=%v relforcerowsecurity=%v after MigrateUp, want true/true (0057 ENABLE + FORCE)", tbl, rowSec, forceSec)
		}
		var polCount int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			tbl, tbl+"_tenant_isolation",
		).Scan(&polCount); err != nil {
			t.Fatalf("query %s_tenant_isolation policy: %v", tbl, err)
		}
		if polCount != 1 {
			t.Errorf("%s_tenant_isolation policy count after MigrateUp = %d, want 1", tbl, polCount)
		}
	}

	// 0058 (#1828, E44.4, ADR-057) added the partial index serving the
	// per-account run-less chain's prev_hash lookup (run_id IS NULL AND
	// account_id = $1 ORDER BY sequence DESC LIMIT 1). Shape pin: the index
	// exists, is partial on run_id IS NULL, and leads on account_id.
	var globalAccountIdxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_global_account_seq_idx'`,
	).Scan(&globalAccountIdxDef); err != nil {
		t.Fatalf("query audit_entries_global_account_seq_idx (missing?): %v", err)
	}
	if !strings.Contains(globalAccountIdxDef, "run_id IS NULL") {
		t.Errorf("audit_entries_global_account_seq_idx indexdef = %q, want partial WHERE run_id IS NULL (0058)", globalAccountIdxDef)
	}
	if !strings.Contains(globalAccountIdxDef, "account_id") {
		t.Errorf("audit_entries_global_account_seq_idx indexdef = %q, want account_id key column (0058)", globalAccountIdxDef)
	}

	// 0059 (#2071, E44.10, ADR-057 Amendment A2) created repo_acl_entries, the
	// per-identity forge repo-permission mirror. Shape pin: the table exists,
	// carries the (provider, subject, repo) natural key as a UNIQUE constraint,
	// and is deliberately NOT account-scoped — it mirrors a per-identity forge
	// fact, not tenant data, so it stands outside the 0057 RLS regime. That
	// last assertion is the one a reviewer should be able to challenge: if the
	// table ever gains an account_id it must gain a policy too, and this test
	// is where the choice becomes visible.
	var repoACLTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'repo_acl_entries'`,
	).Scan(&repoACLTable); err != nil {
		t.Fatalf("query repo_acl_entries table: %v", err)
	}
	if repoACLTable != 1 {
		t.Errorf("'repo_acl_entries' table count after MigrateUp = %d, want 1 (0059)", repoACLTable)
	}
	var repoACLUnique int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'repo_acl_entries' AND indexdef LIKE '%UNIQUE%'
		   AND indexdef LIKE '%provider%' AND indexdef LIKE '%subject%' AND indexdef LIKE '%repo%'`,
	).Scan(&repoACLUnique); err != nil {
		t.Fatalf("query repo_acl_entries unique index: %v", err)
	}
	if repoACLUnique != 1 {
		t.Errorf("repo_acl_entries UNIQUE(provider, subject, repo) index count = %d, want 1 (0059)", repoACLUnique)
	}
	var repoACLAccountCol, repoACLRowSec int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'repo_acl_entries' AND column_name = 'account_id'`,
	).Scan(&repoACLAccountCol); err != nil {
		t.Fatalf("query repo_acl_entries.account_id: %v", err)
	}
	if repoACLAccountCol != 0 {
		t.Errorf("repo_acl_entries.account_id count = %d, want 0 — the mirror is deliberately not account-scoped (0059); adding the column requires an RLS policy too", repoACLAccountCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_class WHERE relname = 'repo_acl_entries' AND relrowsecurity`,
	).Scan(&repoACLRowSec); err != nil {
		t.Fatalf("query repo_acl_entries RLS flag: %v", err)
	}
	if repoACLRowSec != 0 {
		t.Errorf("repo_acl_entries relrowsecurity count = %d, want 0 (outside the 0057 RLS regime by design)", repoACLRowSec)
	}

	// 0060 (#2116, E44.25) created repo_acl_purge_watermarks, the per-(provider,
	// subject) purge generation counter that orders a login purge against an
	// in-flight resolution. Shape pin: the table exists, carries the
	// (provider, subject) PRIMARY KEY, has the generation column and the provider
	// CHECK, and — like 0059's repo_acl_entries — is deliberately NOT
	// account-scoped and stands outside the 0057 RLS regime.
	var watermarkTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'repo_acl_purge_watermarks'`,
	).Scan(&watermarkTable); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks table: %v", err)
	}
	if watermarkTable != 1 {
		t.Errorf("'repo_acl_purge_watermarks' table count after MigrateUp = %d, want 1 (0060)", watermarkTable)
	}
	var watermarkPK int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'repo_acl_purge_watermarks' AND indexdef LIKE '%UNIQUE%'
		   AND indexdef LIKE '%provider%' AND indexdef LIKE '%subject%'`,
	).Scan(&watermarkPK); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks PK: %v", err)
	}
	if watermarkPK != 1 {
		t.Errorf("repo_acl_purge_watermarks PRIMARY KEY(provider, subject) index count = %d, want 1 (0060)", watermarkPK)
	}
	var watermarkGenCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'repo_acl_purge_watermarks' AND column_name = 'generation'`,
	).Scan(&watermarkGenCol); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks.generation: %v", err)
	}
	if watermarkGenCol != 1 {
		t.Errorf("repo_acl_purge_watermarks.generation column count = %d, want 1 (0060)", watermarkGenCol)
	}
	var watermarkProviderCheck int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.check_constraints
		 WHERE constraint_name = 'repo_acl_purge_watermarks_provider_check'`,
	).Scan(&watermarkProviderCheck); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks provider CHECK: %v", err)
	}
	if watermarkProviderCheck != 1 {
		t.Errorf("repo_acl_purge_watermarks_provider_check count = %d, want 1 (0060)", watermarkProviderCheck)
	}
	var watermarkAccountCol, watermarkRowSec int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'repo_acl_purge_watermarks' AND column_name = 'account_id'`,
	).Scan(&watermarkAccountCol); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks.account_id: %v", err)
	}
	if watermarkAccountCol != 0 {
		t.Errorf("repo_acl_purge_watermarks.account_id count = %d, want 0 — the watermark is deliberately not account-scoped (0060); adding the column requires an RLS policy too", watermarkAccountCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_class WHERE relname = 'repo_acl_purge_watermarks' AND relrowsecurity`,
	).Scan(&watermarkRowSec); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks RLS flag: %v", err)
	}
	if watermarkRowSec != 0 {
		t.Errorf("repo_acl_purge_watermarks relrowsecurity count = %d, want 0 (outside the 0057 RLS regime by design)", watermarkRowSec)
	}

	// 0061 (#2109, E44.22) adds the users.provider discriminator so a GitLab
	// browser sign-in lands alongside GitHub. Behavioral done-means (a
	// comment-only touch cannot pass): the column exists and defaults to
	// 'github'; the CHECK admits 'gitlab' but rejects 'bitbucket'; and the old
	// single-column UNIQUE(github_user_id) is REPLACED by UNIQUE(provider,
	// github_user_id) — a github id and a gitlab id sharing a numeric value are
	// two distinct rows, but a duplicate (provider, id) still conflicts.
	var usersProviderCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'users' AND column_name = 'provider'`,
	).Scan(&usersProviderCol); err != nil {
		t.Fatalf("query users.provider column: %v", err)
	}
	if usersProviderCol != 1 {
		t.Errorf("users.provider count after MigrateUp = %d, want 1", usersProviderCol)
	}
	ghUserID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, github_user_id, github_login, name) VALUES ($1, 500, 'gh-500', 'GH')`,
		ghUserID,
	); err != nil {
		t.Errorf("insert user without provider after MigrateUp failed: %v", err)
	}
	var userProvider string
	if err := pool.QueryRow(context.Background(),
		`SELECT provider FROM users WHERE id = $1`, ghUserID,
	).Scan(&userProvider); err != nil {
		t.Fatalf("read back users.provider default: %v", err)
	}
	if userProvider != "github" {
		t.Errorf("users.provider default = %q, want github", userProvider)
	}
	// A gitlab user with the SAME numeric id is a distinct row (composite UNIQUE).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'gitlab', 500, 'gl-500', 'GL')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert (gitlab, 500) user failed, want success (numeric id is provider-scoped): %v", err)
	}
	// A duplicate (github, 500) still conflicts.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'github', 500, 'gh-500-dup', 'Dup')`,
		uuid.New(),
	); err == nil {
		t.Error("duplicate (github, 500) user insert succeeded, want users_provider_github_user_id_key conflict")
	}
	// CHECK fail-closed: an out-of-set provider is rejected.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'bitbucket', 501, 'bb', 'BB')`,
		uuid.New(),
	); err == nil {
		t.Error("insert user with provider='bitbucket' succeeded, want users_provider_check rejection")
	}

	// Second application is a no-op.
	if err := postgres.MigrateUp(url); err != nil {
		t.Errorf("second MigrateUp returned %v, want nil (idempotent)", err)
	}
}

func TestMigrateUp_MalformedURL(t *testing.T) {
	t.Parallel()
	if err := postgres.MigrateUp("not-a-url"); err == nil {
		t.Fatal("expected error on malformed URL")
	}
}

func TestMigrateDown_RemovesTables(t *testing.T) {
	t.Parallel()
	url := startContainer(t)

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	// Roll back through 0060 (#2116, E44.25; created
	// repo_acl_purge_watermarks) so this test's historical assertions,
	// which pin 0060 as the one-step-rollback target, land on version 59.
	// downThrough names the target, so migrations added above 0060 shift
	// the tip without editing this call; each of those migrations carries
	// its own reversal test elsewhere in this file.
	downThrough(t, url, "0060")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// MigrateDown rolls back one step. 0060 (#2116, E44.25) is now the latest
	// migration: it created repo_acl_purge_watermarks, the per-(provider,
	// subject) purge generation counter. So its one-step rollback DROPs exactly
	// that table — touching nothing else. 0059's (#2071, E44.10, ADR-057
	// Amendment A2) repo_acl_entries mirror table now SURVIVES. 0058's (#1828, E44.4)
	// audit_entries_global_account_seq_idx partial index now SURVIVES, as do 0057's
	// (#1830, E44.6) RLS ENABLE+FORCE and its <table>_tenant_isolation
	// policies now SURVIVE, as do 0056's (#1827, E44.3) sessions.account_id,
	// account_members.origin, and accounts.auto_join_role columns, 0055's
	// (#1825, E44.1) account_members table, its eight root-table
	// account_id columns, and its Amendment A1 endpoint relocation, 0054's
	// (#1861, ADR-058 / E45.8) runs_runner_kind_check 'gitlab_ci'
	// member, 0053's (#1912) stages_state_check 'awaiting_host_dispatch' member,
	// 0052's (#1854, ADR-057 / ADR-058) accounts + installations tenancy tables,
	// and every prior migration's effect: 0051's (#1587) artifacts_kind_check
	// 'release_notes' member, 0050's (#1708) api_tokens.auth_method/provider
	// columns, 0044's (#1519) stages_type_check 'acceptance' member, 0043's
	// (#1417) runs.upstream_run_id column + partial index, 0042's (#1455)
	// campaigns.idempotency_key column + unique index, 0041's (#1451)
	// operator_agent column, and 0040's (#1446) pause_policy + pause_reason
	// columns + widened 'paused' state CHECK. 0039's (#1437) campaigns +
	// campaign_items tables likewise still EXIST, as does every earlier
	// migration's effect — 0038's (#1400) widened stages_type_check ('deploy'),
	// 0037's (#1385) artifacts_kind_check 'deployment', 0036's (#1346)
	// runs.runner_kind_resolved column, etc.
	//
	// This is the binding TestMigrateDown flip for 0060: the
	// repo_acl_purge_watermarks table must be ABSENT, while 0059's
	// repo_acl_entries mirror (now a prior migration) SURVIVES alongside 0058's
	// partial index, 0057's RLS + policies, 0056's three columns, and 0055's
	// account_members table and eight account_id columns.
	var watermarkTableDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'repo_acl_purge_watermarks'`,
	).Scan(&watermarkTableDown); err != nil {
		t.Fatalf("query repo_acl_purge_watermarks table: %v", err)
	}
	if watermarkTableDown != 0 {
		t.Errorf("'repo_acl_purge_watermarks' table count after MigrateDown = %d, want 0 (0060 rolled back)", watermarkTableDown)
	}
	var repoACLTableDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'repo_acl_entries'`,
	).Scan(&repoACLTableDown); err != nil {
		t.Fatalf("query repo_acl_entries table: %v", err)
	}
	if repoACLTableDown != 1 {
		t.Errorf("'repo_acl_entries' table count after MigrateDown = %d, want 1 (0059 still applied; only 0060 rolled back)", repoACLTableDown)
	}
	var globalAccountIdxDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_global_account_seq_idx'`,
	).Scan(&globalAccountIdxDown); err != nil {
		t.Fatalf("query audit_entries_global_account_seq_idx: %v", err)
	}
	if globalAccountIdxDown != 1 {
		t.Errorf("audit_entries_global_account_seq_idx count after MigrateDown = %d, want 1 (0058 still applied; only 0060 rolled back)", globalAccountIdxDown)
	}
	var accountsTableDown, installationsTableDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'accounts'`,
	).Scan(&accountsTableDown); err != nil {
		t.Fatalf("query accounts table: %v", err)
	}
	if accountsTableDown != 1 {
		t.Errorf("'accounts' table count after MigrateDown = %d, want 1 (0052 still applied; only 0060 rolled back)", accountsTableDown)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'installations'`,
	).Scan(&installationsTableDown); err != nil {
		t.Fatalf("query installations table: %v", err)
	}
	if installationsTableDown != 1 {
		t.Errorf("'installations' table count after MigrateDown = %d, want 1 (0052 still applied; only 0060 rolled back)", installationsTableDown)
	}
	// 0057 (now a prior migration) SURVIVES: RLS stays ENABLEd + FORCEd and
	// every <table>_tenant_isolation policy remains on all ten tables.
	for _, tbl := range []string{
		"runs", "campaigns", "refinement_drafts", "refinement_decisions",
		"refinement_filing_sessions", "refinement_filed_items", "api_tokens",
		"audit_entries", "sessions", "stages",
	} {
		var rowSec, forceSec bool
		if err := pool.QueryRow(context.Background(),
			`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = $1`, tbl,
		).Scan(&rowSec, &forceSec); err != nil {
			t.Fatalf("query %s pg_class RLS flags: %v", tbl, err)
		}
		if !rowSec || !forceSec {
			t.Errorf("%s relrowsecurity=%v relforcerowsecurity=%v after MigrateDown, want true/true (0057 still applied; only 0060 rolled back)", tbl, rowSec, forceSec)
		}
		var polCount int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			tbl, tbl+"_tenant_isolation",
		).Scan(&polCount); err != nil {
			t.Fatalf("query %s policies: %v", tbl, err)
		}
		if polCount != 1 {
			t.Errorf("%s_tenant_isolation policy count after MigrateDown = %d, want 1 (0057 still applied; only 0060 rolled back)", tbl, polCount)
		}
	}
	// 0056 (now a prior migration) SURVIVES: sessions.account_id,
	// account_members.origin, and accounts.auto_join_role remain.
	for _, col := range []struct{ table, column string }{
		{"sessions", "account_id"},
		{"account_members", "origin"},
		{"accounts", "auto_join_role"},
	} {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_name = $1 AND column_name = $2`, col.table, col.column,
		).Scan(&n); err != nil {
			t.Fatalf("query %s.%s column: %v", col.table, col.column, err)
		}
		if n != 1 {
			t.Errorf("%s.%s count after MigrateDown = %d, want 1 (0056 still applied; only 0060 rolled back)", col.table, col.column, n)
		}
	}
	// 0055 (now a prior migration) SURVIVES: account_members exists and every
	// one of the eight root tables still carries account_id.
	var accountMembersTableDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'account_members'`,
	).Scan(&accountMembersTableDown); err != nil {
		t.Fatalf("query account_members table: %v", err)
	}
	if accountMembersTableDown != 1 {
		t.Errorf("'account_members' table count after MigrateDown = %d, want 1 (0055 still applied; only 0060 rolled back)", accountMembersTableDown)
	}
	for _, tbl := range []string{
		"runs", "campaigns", "refinement_drafts", "refinement_decisions",
		"refinement_filing_sessions", "refinement_filed_items", "api_tokens", "audit_entries",
	} {
		var accountIDCol int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_name = $1 AND column_name = 'account_id'`, tbl,
		).Scan(&accountIDCol); err != nil {
			t.Fatalf("query %s.account_id column: %v", tbl, err)
		}
		if accountIDCol != 1 {
			t.Errorf("%s.account_id count after MigrateDown = %d, want 1 (0055 still applied)", tbl, accountIDCol)
		}
	}
	// 0055's Amendment A1 relocation likewise survives: the endpoint columns
	// stay on installations and stay off accounts.
	var forgeOnAccountsDown, oauthOnAccountsDown, forgeOnInstallationsDown, oauthOnInstallationsDown int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name = 'forge_base_url'`,
	).Scan(&forgeOnAccountsDown); err != nil {
		t.Fatalf("query accounts.forge_base_url column: %v", err)
	}
	if forgeOnAccountsDown != 0 {
		t.Errorf("accounts.forge_base_url count after MigrateDown = %d, want 0 (0055 still applied)", forgeOnAccountsDown)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'accounts' AND column_name = 'oauth_base_url'`,
	).Scan(&oauthOnAccountsDown); err != nil {
		t.Fatalf("query accounts.oauth_base_url column: %v", err)
	}
	if oauthOnAccountsDown != 0 {
		t.Errorf("accounts.oauth_base_url count after MigrateDown = %d, want 0 (0055 still applied)", oauthOnAccountsDown)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'installations' AND column_name = 'forge_base_url'`,
	).Scan(&forgeOnInstallationsDown); err != nil {
		t.Fatalf("query installations.forge_base_url column: %v", err)
	}
	if forgeOnInstallationsDown != 1 {
		t.Errorf("installations.forge_base_url count after MigrateDown = %d, want 1 (0055 still applied)", forgeOnInstallationsDown)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'installations' AND column_name = 'oauth_base_url'`,
	).Scan(&oauthOnInstallationsDown); err != nil {
		t.Fatalf("query installations.oauth_base_url column: %v", err)
	}
	if oauthOnInstallationsDown != 1 {
		t.Errorf("installations.oauth_base_url count after MigrateDown = %d, want 1 (0055 still applied)", oauthOnInstallationsDown)
	}
	var campaignsTable, campaignItemsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaigns'`,
	).Scan(&campaignsTable); err != nil {
		t.Fatalf("query campaigns table: %v", err)
	}
	if campaignsTable != 1 {
		t.Errorf("'campaigns' table count after MigrateDown = %d, want 1 (0041 is an ALTER; 0039's table survives)", campaignsTable)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaign_items'`,
	).Scan(&campaignItemsTable); err != nil {
		t.Fatalf("query campaign_items table: %v", err)
	}
	if campaignItemsTable != 1 {
		t.Errorf("'campaign_items' table count after MigrateDown = %d, want 1 (0041 is an ALTER; 0039's table survives)", campaignItemsTable)
	}
	// 0043's added column now SURVIVES the one-step down (only 0044 rolled
	// back) — the binding TestMigrateDown flip for this migration.
	var upstreamRunIDCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'upstream_run_id'`,
	).Scan(&upstreamRunIDCol); err != nil {
		t.Fatalf("query runs.upstream_run_id column: %v", err)
	}
	if upstreamRunIDCol != 1 {
		t.Errorf("runs.upstream_run_id count after MigrateDown = %d, want 1 (0043 still applied; only 0045 rolled back)", upstreamRunIDCol)
	}
	// 0042's idempotency_key column SURVIVES the one-step down (only 0044
	// rolled back).
	var idempotencyKeyCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'idempotency_key'`,
	).Scan(&idempotencyKeyCol); err != nil {
		t.Fatalf("query campaigns.idempotency_key column: %v", err)
	}
	if idempotencyKeyCol != 1 {
		t.Errorf("campaigns.idempotency_key count after MigrateDown = %d, want 1 (0042 still applied; only 0045 rolled back)", idempotencyKeyCol)
	}
	// 0041's operator_agent column SURVIVES the one-step down (only 0043
	// rolled back).
	var operatorAgentCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'operator_agent'`,
	).Scan(&operatorAgentCol); err != nil {
		t.Fatalf("query campaigns.operator_agent column: %v", err)
	}
	if operatorAgentCol != 1 {
		t.Errorf("campaigns.operator_agent count after MigrateDown = %d, want 1 (0041 still applied; only 0045 rolled back)", operatorAgentCol)
	}
	// 0040's two added columns SURVIVE the one-step down (only 0042 rolled
	// back).
	var pausePolicyCol, pauseReasonCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaigns' AND column_name = 'pause_policy'`,
	).Scan(&pausePolicyCol); err != nil {
		t.Fatalf("query campaigns.pause_policy column: %v", err)
	}
	if pausePolicyCol != 1 {
		t.Errorf("campaigns.pause_policy count after MigrateDown = %d, want 1 (0040 still applied; only 0045 rolled back)", pausePolicyCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaign_items' AND column_name = 'pause_reason'`,
	).Scan(&pauseReasonCol); err != nil {
		t.Fatalf("query campaign_items.pause_reason column: %v", err)
	}
	if pauseReasonCol != 1 {
		t.Errorf("campaign_items.pause_reason count after MigrateDown = %d, want 1 (0040 still applied; only 0045 rolled back)", pauseReasonCol)
	}
	// 0040's widened CHECK survives, so a 'paused' campaign insert now SUCCEEDS
	// after the one-step down (only 0045 rolled back).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'r', 'issue:1', 'paused')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert 'paused' campaign after MigrateDown failed, want success (0040's widened CHECK survives; only 0045 rolled back): %v", err)
	}
	var artifactsKindCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'artifacts_kind_check'`,
	).Scan(&artifactsKindCheckDef); err != nil {
		t.Fatalf("query artifacts_kind_check constraint def: %v", err)
	}
	if !strings.Contains(artifactsKindCheckDef, "deployment") {
		t.Errorf("artifacts_kind_check after MigrateDown dropped 'deployment' (0037 still applied; only 0052 rolled back): %s", artifactsKindCheckDef)
	}
	// 0051 (#1587) is now a PRIOR migration (only 0052 rolled back), so its
	// additive 'release_notes' artifact-kind widening SURVIVES the one-step down,
	// alongside 0045's (#1531) 'acceptance' member. Before 0052 shipped, 0051
	// was the migration a one-step down rolled back and 'release_notes' had to be
	// GONE here — 0052 flips that assertion.
	if !strings.Contains(artifactsKindCheckDef, "release_notes") {
		t.Errorf("artifacts_kind_check after MigrateDown dropped 'release_notes' (0051 still applied; only 0052 rolled back): %s", artifactsKindCheckDef)
	}
	if !strings.Contains(artifactsKindCheckDef, "acceptance") {
		t.Errorf("artifacts_kind_check after MigrateDown dropped 'acceptance' (0045 still applied; only 0052 rolled back): %s", artifactsKindCheckDef)
	}
	// 0046 (#1592) is now a PRIOR migration (only 0049 rolled back), so its
	// refinement_drafts table SURVIVES the one-step down.
	var refinementDraftsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'refinement_drafts'`,
	).Scan(&refinementDraftsTable); err != nil {
		t.Fatalf("query refinement_drafts table: %v", err)
	}
	if refinementDraftsTable != 1 {
		t.Errorf("'refinement_drafts' table count after MigrateDown = %d, want 1 (0046 still applied; only 0048 rolled back)", refinementDraftsTable)
	}
	// 0047 (#1593) is now a PRIOR migration (only 0048 rolled back), so its
	// refinement_decisions table and the refinement_drafts.origin column it added
	// both SURVIVE the one-step down.
	var refinementDecisionsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'refinement_decisions'`,
	).Scan(&refinementDecisionsTable); err != nil {
		t.Fatalf("query refinement_decisions table: %v", err)
	}
	if refinementDecisionsTable != 1 {
		t.Errorf("'refinement_decisions' table count after MigrateDown = %d, want 1 (0047 still applied; only 0048 rolled back)", refinementDecisionsTable)
	}
	var refinementDraftsOriginCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'refinement_drafts' AND column_name = 'origin'`,
	).Scan(&refinementDraftsOriginCol); err != nil {
		t.Fatalf("query refinement_drafts.origin column: %v", err)
	}
	if refinementDraftsOriginCol != 1 {
		t.Errorf("refinement_drafts.origin count after MigrateDown = %d, want 1 (0047 still applied; only 0048 rolled back)", refinementDraftsOriginCol)
	}
	// 0048 (#1594) is now a PRIOR migration (only 0049 rolled back), so its two
	// ledger tables — refinement_filing_sessions and refinement_filed_items —
	// both SURVIVE the one-step down.
	var refinementFilingSessionsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'refinement_filing_sessions'`,
	).Scan(&refinementFilingSessionsTable); err != nil {
		t.Fatalf("query refinement_filing_sessions table: %v", err)
	}
	if refinementFilingSessionsTable != 1 {
		t.Errorf("'refinement_filing_sessions' table count after MigrateDown = %d, want 1 (0048 still applied; only 0049 rolled back)", refinementFilingSessionsTable)
	}
	var refinementFiledItemsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'refinement_filed_items'`,
	).Scan(&refinementFiledItemsTable); err != nil {
		t.Fatalf("query refinement_filed_items table: %v", err)
	}
	if refinementFiledItemsTable != 1 {
		t.Errorf("'refinement_filed_items' table count after MigrateDown = %d, want 1 (0048 still applied; only 0049 rolled back)", refinementFiledItemsTable)
	}
	// 0049 (#1551) is now a PRIOR migration (only 0052 rolled back), so its
	// campaign_items.autonomy column SURVIVES the one-step down.
	var autonomyCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'campaign_items' AND column_name = 'autonomy'`,
	).Scan(&autonomyCol); err != nil {
		t.Fatalf("query campaign_items.autonomy column: %v", err)
	}
	if autonomyCol != 1 {
		t.Errorf("campaign_items.autonomy count after MigrateDown = %d, want 1 (0049 still applied; only 0052 rolled back)", autonomyCol)
	}
	// 0050 (#1708) is now a PRIOR migration (only 0052 rolled back), so its two
	// added api_tokens columns — auth_method + provider — both SURVIVE the
	// one-step down.
	var authMethodCol, providerCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'api_tokens' AND column_name = 'auth_method'`,
	).Scan(&authMethodCol); err != nil {
		t.Fatalf("query api_tokens.auth_method column: %v", err)
	}
	if authMethodCol != 1 {
		t.Errorf("api_tokens.auth_method count after MigrateDown = %d, want 1 (0050 still applied; only 0052 rolled back)", authMethodCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'api_tokens' AND column_name = 'provider'`,
	).Scan(&providerCol); err != nil {
		t.Fatalf("query api_tokens.provider column: %v", err)
	}
	if providerCol != 1 {
		t.Errorf("api_tokens.provider count after MigrateDown = %d, want 1 (0050 still applied; only 0052 rolled back)", providerCol)
	}
	// 0044 (#1519) is now a PRIOR migration (only 0045 rolled back), so its
	// widening — the 'acceptance' stage type — must STILL be present in
	// stages_type_check, alongside 0038's 'deploy'. 0038's stages_state_check
	// (the two deploy states) is likewise still present; 0045 touched neither.
	var stageTypeCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'stages_type_check'`,
	).Scan(&stageTypeCheckDef); err != nil {
		t.Fatalf("query stages_type_check constraint def: %v", err)
	}
	if !strings.Contains(stageTypeCheckDef, "deploy") {
		t.Errorf("stages_type_check after MigrateDown dropped 'deploy' (0038 still applied; only 0045 rolled back): %s", stageTypeCheckDef)
	}
	if !strings.Contains(stageTypeCheckDef, "acceptance") {
		t.Errorf("stages_type_check after MigrateDown dropped 'acceptance' (0044 still applied; only 0045 rolled back): %s", stageTypeCheckDef)
	}
	var runnerKindResolvedCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'runner_kind_resolved'`,
	).Scan(&runnerKindResolvedCol); err != nil {
		t.Fatalf("query runs.runner_kind_resolved column: %v", err)
	}
	if runnerKindResolvedCol != 1 {
		t.Errorf("runs.runner_kind_resolved count after MigrateDown = %d, want 1 (0036 still applied; only 0045 rolled back)", runnerKindResolvedCol)
	}
	var scopeParkCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'scope_completeness_park'`,
	).Scan(&scopeParkCol); err != nil {
		t.Fatalf("query stages.scope_completeness_park column: %v", err)
	}
	if scopeParkCol != 1 {
		t.Errorf("stages.scope_completeness_park count after MigrateDown = %d, want 1 (0035 still applied; only 0045 rolled back)", scopeParkCol)
	}
	var sliceIndexCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'slice_index'`,
	).Scan(&sliceIndexCol); err != nil {
		t.Fatalf("query runs.slice_index column: %v", err)
	}
	if sliceIndexCol != 1 {
		t.Errorf("runs.slice_index count after MigrateDown = %d, want 1 (0034 still applied; only 0045 rolled back)", sliceIndexCol)
	}
	var suggestedPatchCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'review_concerns' AND column_name = 'suggested_patch'`,
	).Scan(&suggestedPatchCol); err != nil {
		t.Fatalf("query review_concerns.suggested_patch column: %v", err)
	}
	if suggestedPatchCol != 1 {
		t.Errorf("review_concerns.suggested_patch count after MigrateDown = %d, want 1 (0033 still applied; only 0045 rolled back)", suggestedPatchCol)
	}
	var stageStateCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'stages_state_check'`,
	).Scan(&stageStateCheckDef); err != nil {
		t.Fatalf("query stages_state_check constraint def: %v", err)
	}
	// 0038 (#1400) is a PRIOR migration now (only 0045 rolled back), so its
	// widened stages_state_check still admits the two deploy states, and
	// 0035's 'awaiting_scope_decision', 0032's 'awaiting_input' and
	// 'awaiting_children' survive too.
	if !strings.Contains(stageStateCheckDef, "awaiting_deploy_approval") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_deploy_approval' (0038 still applied; only 0045 rolled back): %s", stageStateCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_deployment") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_deployment' (0038 still applied; only 0045 rolled back): %s", stageStateCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_scope_decision") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_scope_decision' (0035 still applied; only 0039 should roll back): %s", stageStateCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_input") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_input' (0032 still applied; only 0038 should roll back): %s", stageStateCheckDef)
	}
	if !strings.Contains(stageStateCheckDef, "awaiting_children") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_children': %s", stageStateCheckDef)
	}
	// 0053 (#1912) is now a PRIOR migration (only 0054 rolled back), so its
	// widening — the parked-for-host-dispatch state 'awaiting_host_dispatch' —
	// SURVIVES the one-step down. Before 0054 shipped, 0053 was the migration a
	// one-step down rolled back and 'awaiting_host_dispatch' had to be GONE here
	// — 0054 flips that assertion.
	if !strings.Contains(stageStateCheckDef, "awaiting_host_dispatch") {
		t.Errorf("stages_state_check after MigrateDown dropped 'awaiting_host_dispatch' (0053 still applied; only 0054 rolled back): %s", stageStateCheckDef)
	}
	// 0054 (#1861, ADR-058 / E45.8) is now a PRIOR migration (only 0057 rolled
	// back), so its widening — the 'gitlab_ci' runner_kind — SURVIVES the
	// one-step down. Before 0055 shipped, 0054 was the migration a one-step down
	// rolled back and 'gitlab_ci' had to be GONE here — 0055 flips that assertion
	// (the binding TestMigrateDown flip for 0054). This is a behavioral done-means
	// assertion: a run row with runner_kind='gitlab_ci' now INSERTs, while a
	// 'github_actions' run still inserts too.
	var runnerKindCheckDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'runs_runner_kind_check'`,
	).Scan(&runnerKindCheckDef); err != nil {
		t.Fatalf("query runs_runner_kind_check constraint def: %v", err)
	}
	if !strings.Contains(runnerKindCheckDef, "gitlab_ci") {
		t.Errorf("runs_runner_kind_check after MigrateDown dropped 'gitlab_ci' (0054 still applied; only 0060 rolled back): %s", runnerKindCheckDef)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'gitlab_ci')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert runner_kind='gitlab_ci' run after MigrateDown failed, want success (0054 survives; only 0060 rolled back): %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'github_actions')`,
		uuid.New(),
	); err != nil {
		t.Errorf("insert runner_kind='github_actions' run after MigrateDown failed, want success (0024's kinds survive): %v", err)
	}
	var driveCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'drive'`,
	).Scan(&driveCol); err != nil {
		t.Fatalf("query runs.drive column: %v", err)
	}
	if driveCol != 1 {
		t.Errorf("runs.drive column count after MigrateDown = %d, want 1 (0031 still applied; only 0033 rolled back)", driveCol)
	}
	var reviewConcernsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_name = 'review_concerns'`,
	).Scan(&reviewConcernsTable); err != nil {
		t.Fatalf("query review_concerns table: %v", err)
	}
	if reviewConcernsTable != 1 {
		t.Errorf("review_concerns table count after MigrateDown = %d, want 1 (0030 still applied; only 0033 rolled back)", reviewConcernsTable)
	}
	var scopeAmendmentsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_name = 'scope_amendments'`,
	).Scan(&scopeAmendmentsTable); err != nil {
		t.Fatalf("query scope_amendments table: %v", err)
	}
	if scopeAmendmentsTable != 1 {
		t.Errorf("scope_amendments table count after MigrateDown = %d, want 1 (0029 still applied; only 0031 rolled back)", scopeAmendmentsTable)
	}
	var costUSDTotalCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'cost_usd_total'`,
	).Scan(&costUSDTotalCol); err != nil {
		t.Fatalf("query runs.cost_usd_total column: %v", err)
	}
	if costUSDTotalCol != 1 {
		t.Errorf("runs.cost_usd_total count after MigrateDown = %d, want 1 (0028 still applied after one-step down)", costUSDTotalCol)
	}
	var resolvedModelCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'resolved_model'`,
	).Scan(&resolvedModelCol); err != nil {
		t.Fatalf("query runs.resolved_model column: %v", err)
	}
	if resolvedModelCol != 1 {
		t.Errorf("runs.resolved_model count after MigrateDown = %d, want 1 (0028 still applied after one-step down)", resolvedModelCol)
	}
	var selfRetryCountCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'self_retry_count'`,
	).Scan(&selfRetryCountCol); err != nil {
		t.Fatalf("query stages.self_retry_count column: %v", err)
	}
	if selfRetryCountCol != 1 {
		t.Errorf("stages.self_retry_count count after MigrateDown = %d, want 1 (0027 still applied; only 0028 rolled back)", selfRetryCountCol)
	}
	var mcpScopesCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'mcp_tokens' AND column_name = 'scopes'`,
	).Scan(&mcpScopesCol); err != nil {
		t.Fatalf("query mcp_tokens.scopes column: %v", err)
	}
	if mcpScopesCol != 1 {
		t.Errorf("mcp_tokens.scopes count after MigrateDown = %d, want 1 (0027 still applied; only 0028 rolled back)", mcpScopesCol)
	}
	var decomposedFromCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'decomposed_from'`,
	).Scan(&decomposedFromCol); err != nil {
		t.Fatalf("query runs.decomposed_from column: %v", err)
	}
	if decomposedFromCol != 1 {
		t.Errorf("runs.decomposed_from count after MigrateDown = %d, want 1 (0026 still applied; only 0027 rolled back)", decomposedFromCol)
	}
	var issueContextCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'issue_context'`,
	).Scan(&issueContextCol); err != nil {
		t.Fatalf("query runs.issue_context column: %v", err)
	}
	if issueContextCol != 1 {
		t.Errorf("runs.issue_context count after MigrateDown = %d, want 1 (0025 still applied; only 0027 rolled back)", issueContextCol)
	}
	var runnerKindCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'runner_kind'`,
	).Scan(&runnerKindCol); err != nil {
		t.Fatalf("query runs.runner_kind column: %v", err)
	}
	if runnerKindCol != 1 {
		t.Errorf("runs.runner_kind count after MigrateDown = %d, want 1 (0024 still applied; only 0027 rolled back)", runnerKindCol)
	}
	var mcpTokensTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_name = 'mcp_tokens'`,
	).Scan(&mcpTokensTable); err != nil {
		t.Fatalf("query mcp_tokens table: %v", err)
	}
	if mcpTokensTable != 1 {
		t.Errorf("mcp_tokens table count after MigrateDown = %d, want 1 (0023 still applied; only 0027 rolled back)", mcpTokensTable)
	}
	var maxRetriesCol, retryAttemptCol, workflowSpecCol, gateBlockingChecksCol, requiredChecksCol, parentRunIDCol, pullRequestURLCol, stageChecksTable, gateTypeCol, requiresApprovalCol, signingIDCol, idempotencyCol, usersCount, sessionsCount, apiTokensCount, deliveriesCount, approvalsCount, runsCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'max_retries_snapshot'`,
	).Scan(&maxRetriesCol); err != nil {
		t.Fatalf("query runs.max_retries_snapshot column: %v", err)
	}
	if maxRetriesCol != 1 {
		t.Errorf("runs.max_retries_snapshot count after MigrateDown = %d, want 1 (0021 still applied; only 0022 rolled back)", maxRetriesCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'retry_attempt'`,
	).Scan(&retryAttemptCol); err != nil {
		t.Fatalf("query runs.retry_attempt column: %v", err)
	}
	if retryAttemptCol != 1 {
		t.Errorf("runs.retry_attempt count after MigrateDown = %d, want 1 (0020 still applied)", retryAttemptCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'workflow_spec'`,
	).Scan(&workflowSpecCol); err != nil {
		t.Fatalf("query runs.workflow_spec column: %v", err)
	}
	if workflowSpecCol != 1 {
		t.Errorf("runs.workflow_spec count after MigrateDown = %d, want 1 (0019 still applied)", workflowSpecCol)
	}
	// 0018 (drop gate_blocking_checks) is still applied — its down
	// would restore the column, but we only rolled back 0019.
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'gate_blocking_checks'`,
	).Scan(&gateBlockingChecksCol); err != nil {
		t.Fatalf("query stages.gate_blocking_checks column: %v", err)
	}
	if gateBlockingChecksCol != 0 {
		t.Errorf("stages.gate_blocking_checks count after MigrateDown = %d, want 0 (0018 still applied — only 0019 rolled back)", gateBlockingChecksCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'required_checks_snapshot'`,
	).Scan(&requiredChecksCol); err != nil {
		t.Fatalf("query runs.required_checks_snapshot column: %v", err)
	}
	if requiredChecksCol != 1 {
		t.Errorf("runs.required_checks_snapshot count after MigrateDown = %d, want 1 (0017 still applied)", requiredChecksCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'parent_run_id'`,
	).Scan(&parentRunIDCol); err != nil {
		t.Fatalf("query runs.parent_run_id column: %v", err)
	}
	if parentRunIDCol != 1 {
		t.Errorf("runs.parent_run_id count after MigrateDown = %d, want 1 (0016 still applied)", parentRunIDCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'pull_request_url'`,
	).Scan(&pullRequestURLCol); err != nil {
		t.Fatalf("query runs.pull_request_url column: %v", err)
	}
	if pullRequestURLCol != 1 {
		t.Errorf("runs.pull_request_url count after MigrateDown = %d, want 1 (0016 still applied)", pullRequestURLCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_name = 'stage_checks'`,
	).Scan(&stageChecksTable); err != nil {
		t.Fatalf("query stage_checks table: %v", err)
	}
	if stageChecksTable != 1 {
		t.Errorf("stage_checks table count after MigrateDown = %d, want 1 (0015 still applied)", stageChecksTable)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'gate_type'`,
	).Scan(&gateTypeCol); err != nil {
		t.Fatalf("query stages.gate_type column: %v", err)
	}
	if gateTypeCol != 1 {
		t.Errorf("stages.gate_type count after MigrateDown = %d, want 1 (0014 still applied)", gateTypeCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'stages' AND column_name = 'requires_approval'`,
	).Scan(&requiresApprovalCol); err != nil {
		t.Fatalf("query stages.requires_approval column: %v", err)
	}
	if requiresApprovalCol != 1 {
		t.Errorf("stages.requires_approval count after MigrateDown = %d, want 1 (0013 still applied)", requiresApprovalCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'signing_keys' AND column_name = 'id'`,
	).Scan(&signingIDCol); err != nil {
		t.Fatalf("query signing_keys.id column: %v", err)
	}
	if signingIDCol != 1 {
		t.Errorf("signing_keys.id count after MigrateDown = %d, want 1 (0012 still applied)", signingIDCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'runs' AND column_name = 'idempotency_key'`,
	).Scan(&idempotencyCol); err != nil {
		t.Fatalf("query idempotency_key column: %v", err)
	}
	if idempotencyCol != 1 {
		t.Errorf("runs.idempotency_key count after MigrateDown = %d, want 1 (0011 still applied)", idempotencyCol)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'sessions'`,
	).Scan(&sessionsCount); err != nil {
		t.Fatalf("query sessions table: %v", err)
	}
	if sessionsCount != 1 {
		t.Errorf("sessions count after MigrateDown = %d, want 1 (0010 still applied)", sessionsCount)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'users'`,
	).Scan(&usersCount); err != nil {
		t.Fatalf("query users table: %v", err)
	}
	if usersCount != 1 {
		t.Errorf("users count after MigrateDown = %d, want 1 (0010 still applied)", usersCount)
	}
	var auditRunIDNullable string
	if err := pool.QueryRow(context.Background(),
		`SELECT is_nullable FROM information_schema.columns
		 WHERE table_name = 'audit_entries' AND column_name = 'run_id'`,
	).Scan(&auditRunIDNullable); err != nil {
		t.Fatalf("query audit_entries.run_id is_nullable: %v", err)
	}
	if auditRunIDNullable != "YES" {
		t.Errorf("audit_entries.run_id is_nullable after MigrateDown = %q, want YES (0009 still applied)", auditRunIDNullable)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'api_tokens'`,
	).Scan(&apiTokensCount); err != nil {
		t.Fatalf("query api_tokens table: %v", err)
	}
	if apiTokensCount != 1 {
		t.Errorf("api_tokens count after MigrateDown = %d, want 1 (0008 still applied)", apiTokensCount)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'webhook_deliveries'`,
	).Scan(&deliveriesCount); err != nil {
		t.Fatalf("query webhook_deliveries table: %v", err)
	}
	if deliveriesCount != 1 {
		t.Errorf("webhook_deliveries count after MigrateDown = %d, want 1 (0007 still applied)", deliveriesCount)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'approvals'`,
	).Scan(&approvalsCount); err != nil {
		t.Fatalf("query approvals table: %v", err)
	}
	if approvalsCount != 1 {
		t.Errorf("approvals count after one MigrateDown = %d, want 1 (still present)", approvalsCount)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`,
	).Scan(&runsCount); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsCount != 1 {
		t.Errorf("'runs' count after one MigrateDown = %d, want 1 (still present)", runsCount)
	}
}

// TestMigrateDown_UsersProviderReversal is the binding-condition-#3
// rollback-realism guard for 0061 (#2109, E44.22): the down migration must
// succeed against the POST-feature data state — after GitLab sign-ins, and even
// when a GitLab numeric id collides with a GitHub row. It removes the
// gitlab-provider rows (they have no representation in the github-only pre-0061
// schema) before restoring the single-column UNIQUE(github_user_id), so the
// reversal cannot raise a 23505 on the collision, and it leaves the github rows
// intact. Seeds a github user id=900, a gitlab user id=901, AND a gitlab user
// id=900 that COLLIDES with the github row, then asserts the one-step down
// SUCCEEDS, drops both gitlab rows, and keeps the github row.
func TestMigrateDown_UsersProviderReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ghID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'github', 900, 'gh-user', 'GH')`, ghID,
	); err != nil {
		t.Fatalf("seed github user: %v", err)
	}
	// A gitlab user whose numeric id COLLIDES with the github row (900) — the
	// case a github-only single-column UNIQUE cannot represent.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'gitlab', 900, 'gl-collide', 'GL')`, uuid.New(),
	); err != nil {
		t.Fatalf("seed colliding gitlab user: %v", err)
	}
	// A non-colliding gitlab user too.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, provider, github_user_id, github_login, name)
		 VALUES ($1, 'gitlab', 901, 'gl-user', 'GL2')`, uuid.New(),
	); err != nil {
		t.Fatalf("seed gitlab user: %v", err)
	}

	// Roll back through 0062 (the index-only merge-verdict uniqueness) as
	// prep so the next one-step down targets 0061 — the reversal under
	// test. downThrough names 0062, so migrations added above it need no
	// edit here.
	downThrough(t, url, "0062")
	// The reversal must SUCCEED despite the collision.
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatalf("MigrateDown (roll back 0061 with a github/gitlab id collision present) failed: %v", err)
	}

	// provider column is gone (0061 reverted).
	var providerCol int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_name = 'users' AND column_name = 'provider'`,
	).Scan(&providerCol); err != nil {
		t.Fatalf("query users.provider after down: %v", err)
	}
	if providerCol != 0 {
		t.Errorf("users.provider count after MigrateDown = %d, want 0 (0061 reverted)", providerCol)
	}
	// The github row survives; both gitlab rows are gone.
	var total, ghSurvives int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM users`).Scan(&total); err != nil {
		t.Fatalf("count users after down: %v", err)
	}
	if total != 1 {
		t.Errorf("users count after MigrateDown = %d, want 1 (gitlab rows removed, github kept)", total)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM users WHERE id = $1 AND github_login = 'gh-user'`, ghID,
	).Scan(&ghSurvives); err != nil {
		t.Fatalf("read github row after down: %v", err)
	}
	if ghSurvives != 1 {
		t.Errorf("github row survives count = %d, want 1 (reversal keeps github-provider rows intact)", ghSurvives)
	}
	// The restored single-column UNIQUE(github_user_id) is in force: a second
	// row with github_user_id=900 now conflicts.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, github_user_id, github_login, name) VALUES ($1, 900, 'dup', 'Dup')`,
		uuid.New(),
	); err == nil {
		t.Error("duplicate github_user_id=900 insert succeeded after down, want the restored users_github_user_id_key conflict")
	}
}

// TestMigrateDown_MergeVerdictUniqueReversal pins 0062 (#1983, E48.23): the
// partial unique index audit_entries_merge_verdict_recorded_once_idx must be
// PRESENT after MigrateUp and ABSENT after one MigrateDown (index-only, clean
// DROP INDEX). Mirrors TestMigrateDown_UsersProviderReversal in shape.
func TestMigrateDown_MergeVerdictUniqueReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// Present after MigrateUp, and partial on the merge_verdict_recorded category.
	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_merge_verdict_recorded_once_idx'`,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query audit_entries_merge_verdict_recorded_once_idx after MigrateUp (missing?): %v", err)
	}
	if !strings.Contains(idxDef, "merge_verdict_recorded") {
		t.Errorf("index def = %q, want partial WHERE category = 'merge_verdict_recorded' (0062)", idxDef)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0062)", idxDef)
	}

	// Roll back through 0062, the reversal under test: one clean index-only
	// DROP INDEX. downThrough names 0062 and lands the schema on version 61,
	// so migrations added above 0062 need no edit here.
	downThrough(t, url, "0062")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_merge_verdict_recorded_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("audit_entries_merge_verdict_recorded_once_idx count after MigrateDown = %d, want 0 (0062 reverted)", idxCount)
	}
	// audit_entries itself survives (0062 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0062 is index-only)", auditTable)
	}
}

// TestMigrateDown_ParentAwaitingChildScopeDecisionUniqueReversal pins 0067
// (#2594, E67.19): the partial unique index
// audit_entries_parent_awaiting_child_scope_decision_once_idx must be PRESENT
// after MigrateUp — UNIQUE, partial on the parent_awaiting_child_scope_decision
// category, and keyed on BOTH run_id and payload->>'child_stage_id' — and ABSENT
// after one MigrateDown (index-only, clean DROP INDEX). 0068 (#2622) now sits
// above 0067, so one preparatory step-down (roll back 0068) is taken first.
// Mirrors TestMigrateDown_MergeVerdictUniqueReversal.
func TestMigrateDown_ParentAwaitingChildScopeDecisionUniqueReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// Present after MigrateUp: UNIQUE, partial on the category, and keyed on
	// BOTH run_id and the child_stage_id json expression (the shape that fails if
	// the index were keyed on run_id alone).
	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_parent_awaiting_child_scope_decision_once_idx'`,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query audit_entries_parent_awaiting_child_scope_decision_once_idx after MigrateUp (missing?): %v", err)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0067)", idxDef)
	}
	if !strings.Contains(idxDef, "parent_awaiting_child_scope_decision") {
		t.Errorf("index def = %q, want partial WHERE category = 'parent_awaiting_child_scope_decision' (0067)", idxDef)
	}
	if !strings.Contains(idxDef, "run_id") {
		t.Errorf("index def = %q, want run_id as a key expression (0067)", idxDef)
	}
	if !strings.Contains(idxDef, "child_stage_id") {
		t.Errorf("index def = %q, want payload->>'child_stage_id' as a key expression — a run_id-only key would collapse distinct parked children (0067)", idxDef)
	}

	// Roll back through 0067, the reversal under test: one clean index-only
	// DROP INDEX. downThrough names 0067 and lands the schema on version 66,
	// so migrations added above 0067 need no edit here.
	downThrough(t, url, "0067")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_parent_awaiting_child_scope_decision_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("audit_entries_parent_awaiting_child_scope_decision_once_idx count after MigrateDown = %d, want 0 (0067 reverted)", idxCount)
	}
	// audit_entries itself survives (0067 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0067 is index-only)", auditTable)
	}
}

// TestMigrateDown_ClarificationAnswersTruncatedOnce pins 0086 (#3063, E68.29):
// the partial unique index audit_entries_clarification_answers_truncated_once_idx
// must be PRESENT after MigrateUp — UNIQUE, partial on the
// clarification_answers_truncated category, and keyed on BOTH run_id and
// payload->>'source_entry_id' — and ABSENT after rolling back through it
// (index-only, clean DROP INDEX). Modelled on
// TestMigrateDown_ApprovalConditionsTruncatedUniqueReversal (the 0068 analogue).
//
// The MigrateUp step is itself load-bearing beyond the index assertions: it
// proves payload->>'source_entry_id' is an IMMUTABLE, indexable expression and
// that the CREATE cannot fail loud on legacy rows (NULL-distinct semantics). If
// either assumption were wrong, MigrateUp would error before this test reached
// its first Scan.
func TestMigrateDown_ClarificationAnswersTruncatedOnce(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	const idxName = "audit_entries_clarification_answers_truncated_once_idx"
	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = $1`, idxName,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query %s after MigrateUp (missing?): %v", idxName, err)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0086)", idxDef)
	}
	if !strings.Contains(idxDef, "clarification_answers_truncated") {
		t.Errorf("index def = %q, want partial WHERE category = 'clarification_answers_truncated' (0086)", idxDef)
	}
	if !strings.Contains(idxDef, "run_id") {
		t.Errorf("index def = %q, want run_id as a key expression (0086)", idxDef)
	}
	if !strings.Contains(idxDef, "source_entry_id") {
		t.Errorf("index def = %q, want payload->>'source_entry_id' as a key expression — a run_id-only key would suppress a second distinct over-cap answer set's truncation (0086)", idxDef)
	}

	// Roll back through 0086, the reversal under test: one clean index-only
	// DROP INDEX.
	downThrough(t, url, "0086")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = $1`, idxName,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("%s count after MigrateDown = %d, want 0 (0086 reverted)", idxName, idxCount)
	}
	// audit_entries itself survives (0086 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0086 is index-only)", auditTable)
	}
}

// TestMigrateDown_CampaignsAwaitingHumanReversal pins 0087 (E72.33 / #3660): the
// campaigns_state_check must ADMIT 'awaiting_human' after MigrateUp, and after
// rolling back through 0087 (i) a row HOLDING that value must have been rewritten
// to 'running' by the down migration's pre-narrowing UPDATE and (ii) the narrower
// CHECK must REJECT 'awaiting_human' with SQLSTATE 23514.
//
// The fixture SEEDS a row holding the new value BEFORE the rollback, which is what
// makes the pre-narrowing UPDATE observable (counterfactual c7): with that UPDATE
// deleted, ADD CONSTRAINT fails validating the existing row and MigrateDown errors.
// A fixture WITHOUT such a row would let the narrower CHECK apply cleanly and the
// arm would prove nothing.
func TestMigrateDown_CampaignsAwaitingHumanReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	// After MigrateUp the widened CHECK admits 'awaiting_human'. Seeding the row
	// through a plain INSERT (not a repository method) keeps the fixture
	// independent of the Go state machine under test.
	campaignID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, $2, $3, 'awaiting_human')`,
		campaignID, "kuhlman-labs/fishhawk", "issue:3660",
	); err != nil {
		t.Fatalf("insert awaiting_human campaign after MigrateUp (0087 widening missing?): %v", err)
	}

	// Roll back through 0087, the reversal under test.
	downThrough(t, url, "0087")

	// (i) The pre-narrowing UPDATE rewrote the seeded row to 'running'.
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM campaigns WHERE id = $1`, campaignID).Scan(&state); err != nil {
		t.Fatalf("re-read seeded campaign after MigrateDown: %v", err)
	}
	if state != "running" {
		t.Errorf("seeded campaign state after rollback = %q, want running (0087's pre-narrowing UPDATE)", state)
	}

	// (ii) The narrower CHECK now REJECTS 'awaiting_human' with 23514.
	_, err = pool.Exec(ctx, `UPDATE campaigns SET state = 'awaiting_human' WHERE id = $1`, campaignID)
	if err == nil {
		t.Fatal("UPDATE to awaiting_human succeeded after rollback, want a CHECK violation")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("UPDATE error = %v, want SQLSTATE 23514 (campaigns_state_check)", err)
	}
}

// TestMigrateDown_DecisionIndexReversal pins 0088 (E75.2 / #3730, ADR-082):
// after MigrateUp decision_index exists under ENABLE + FORCE row-level
// security with ONE decision_index_tenant_isolation policy whose USING and
// WITH CHECK predicates are identical to audit_entries' 0057 policy (the
// comparison reads pg_policies for BOTH tables, so a drifted predicate on
// either side reddens it); after rolling back through 0088 the policy and the
// table are gone, the schema lands on 0087, and a row in the table 0087 widened
// (campaigns, state 'awaiting_human') survives — the down migration touches
// only its own derived table.
func TestMigrateDown_DecisionIndexReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'decision_index'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("query decision_index pg_class RLS flags (0088 table missing?): %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("decision_index relrowsecurity=%v relforcerowsecurity=%v after MigrateUp, want true/true (0088 ENABLE + FORCE)", rowSec, forceSec)
	}
	policyPredicates := func(table, policy string) (qual, check string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT qual, with_check FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			table, policy,
		).Scan(&qual, &check); err != nil {
			t.Fatalf("read %s.%s from pg_policies: %v", table, policy, err)
		}
		return qual, check
	}
	diQual, diCheck := policyPredicates("decision_index", "decision_index_tenant_isolation")
	aeQual, aeCheck := policyPredicates("audit_entries", "audit_entries_tenant_isolation")
	if diQual != aeQual || diCheck != aeCheck {
		t.Errorf("decision_index policy predicates drifted from audit_entries':\n USING      %q\n want       %q\n WITH CHECK %q\n want       %q",
			diQual, aeQual, diCheck, aeCheck)
	}

	// Seed the table so the DROP is exercised against real data, and a row in
	// the table one migration below so its survival is observable.
	runID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO decision_index (source_sequence, source_entry_hash, run_id, repo, workflow_id,
		     doctrine_version, decision_class, decided_at, reason_sequence)
		 VALUES (1, 'h', $1, 'r', 'feature_change', 'sha', 'plan_approval', now(), 1)`, runID,
	); err != nil {
		t.Fatalf("seed decision_index row after MigrateUp: %v", err)
	}
	campaignID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'r', 'issue:3730', 'awaiting_human')`,
		campaignID,
	); err != nil {
		t.Fatalf("seed 0087 campaign: %v", err)
	}

	// Roll back through 0088, the reversal under test. downThrough asserts the
	// schema lands on 0087.
	downThrough(t, url, "0088")

	var tables, policies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'decision_index'`,
	).Scan(&tables); err != nil {
		t.Fatalf("count decision_index tables after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("decision_index table count after rollback = %d, want 0", tables)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE policyname = 'decision_index_tenant_isolation'`,
	).Scan(&policies); err != nil {
		t.Fatalf("count decision_index policy after rollback: %v", err)
	}
	if policies != 0 {
		t.Errorf("decision_index_tenant_isolation policy count after rollback = %d, want 0", policies)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM campaigns WHERE id = $1`, campaignID).Scan(&state); err != nil {
		t.Fatalf("re-read 0087 campaign after rolling back 0088: %v", err)
	}
	if state != "awaiting_human" {
		t.Errorf("0087 campaign state after rolling back 0088 = %q, want awaiting_human (untouched)", state)
	}
}

// TestMigrateDown_CaptainReadWatermarksReversal pins 0089 (E75.6 / #3734):
// after MigrateUp captain_read_watermarks exists under ENABLE + FORCE row-level
// security with a captain_read_watermarks_tenant_isolation policy whose
// predicates equal decision_index's 0088 policy, the COALESCE-sentinel unique
// index collapses two untenanted rows for one (subject, repo), and
// decision_index_repo_sequence_idx exists; after rolling back through 0089 the
// table, policy and index are gone, the schema lands on 0088, and a
// decision_index row (the table 0088 created) survives.
func TestMigrateDown_CaptainReadWatermarksReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'captain_read_watermarks'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("query captain_read_watermarks pg_class RLS flags (0089 table missing?): %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("captain_read_watermarks relrowsecurity=%v relforcerowsecurity=%v, want true/true (0089 ENABLE + FORCE)", rowSec, forceSec)
	}
	policyPredicates := func(table, policy string) (qual, check string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT qual, with_check FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			table, policy,
		).Scan(&qual, &check); err != nil {
			t.Fatalf("read %s.%s from pg_policies: %v", table, policy, err)
		}
		return qual, check
	}
	wQual, wCheck := policyPredicates("captain_read_watermarks", "captain_read_watermarks_tenant_isolation")
	diQual, diCheck := policyPredicates("decision_index", "decision_index_tenant_isolation")
	if wQual != diQual || wCheck != diCheck {
		t.Errorf("captain_read_watermarks policy predicates drifted from decision_index's:\n USING      %q\n want       %q\n WITH CHECK %q\n want       %q",
			wQual, diQual, wCheck, diCheck)
	}
	indexCount := func(name string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = $1`, name).Scan(&n); err != nil {
			t.Fatalf("count index %s: %v", name, err)
		}
		return n
	}
	if n := indexCount("decision_index_repo_sequence_idx"); n != 1 {
		t.Errorf("decision_index_repo_sequence_idx count after MigrateUp = %d, want 1", n)
	}

	// The NULL-account sentinel: a second untenanted row for the same
	// (subject, repo) must collide rather than accumulate.
	if _, err := pool.Exec(ctx,
		`INSERT INTO captain_read_watermarks (captain_subject, repo, sequence) VALUES ('cap', 'r', 1)`,
	); err != nil {
		t.Fatalf("seed watermark row: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO captain_read_watermarks (captain_subject, repo, sequence) VALUES ('cap', 'r', 2)`,
	); err == nil {
		t.Errorf("second untenanted watermark row for the same (subject, repo) was accepted, want a unique violation")
	}

	runID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO decision_index (source_sequence, source_entry_hash, run_id, repo, workflow_id,
		     doctrine_version, decision_class, decided_at, reason_sequence)
		 VALUES (1, 'h', $1, 'r', 'feature_change', 'sha', 'plan_approval', now(), 1)`, runID,
	); err != nil {
		t.Fatalf("seed 0088 decision_index row: %v", err)
	}

	downThrough(t, url, "0089")

	var tables, policies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'captain_read_watermarks'`,
	).Scan(&tables); err != nil {
		t.Fatalf("count captain_read_watermarks tables after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("captain_read_watermarks table count after rollback = %d, want 0", tables)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE policyname = 'captain_read_watermarks_tenant_isolation'`,
	).Scan(&policies); err != nil {
		t.Fatalf("count watermark policy after rollback: %v", err)
	}
	if policies != 0 {
		t.Errorf("captain_read_watermarks_tenant_isolation policy count after rollback = %d, want 0", policies)
	}
	if n := indexCount("decision_index_repo_sequence_idx"); n != 0 {
		t.Errorf("decision_index_repo_sequence_idx count after rollback = %d, want 0", n)
	}
	var survivors int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM decision_index WHERE run_id = $1`, runID).Scan(&survivors); err != nil {
		t.Fatalf("re-read 0088 decision_index after rolling back 0089: %v", err)
	}
	if survivors != 1 {
		t.Errorf("0088 decision_index rows after rolling back 0089 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_CrewMessagesReversal pins 0090 (E77.2 / #3736, ADR-081):
// after MigrateUp crew_messages exists under ENABLE + FORCE row-level security
// with ONE crew_messages_tenant_isolation policy whose USING and WITH CHECK
// predicates are identical to audit_entries' 0057 policy (read from
// pg_policies for BOTH tables, so a drifted predicate on either side reddens
// it); the table carries NO trigger (it is DERIVED — truncatable and
// rebuildable, unlike the append-only chain); after rolling back through 0090
// the policy and the table are gone, the schema lands on 0089, and a row in
// the table 0089 created (captain_read_watermarks) survives — the down
// migration touches only its own derived table.
func TestMigrateDown_CrewMessagesReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'crew_messages'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("query crew_messages pg_class RLS flags (0090 table missing?): %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("crew_messages relrowsecurity=%v relforcerowsecurity=%v after MigrateUp, want true/true (0090 ENABLE + FORCE)", rowSec, forceSec)
	}
	policyPredicates := func(table, policy string) (qual, check string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT qual, with_check FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			table, policy,
		).Scan(&qual, &check); err != nil {
			t.Fatalf("read %s.%s from pg_policies: %v", table, policy, err)
		}
		return qual, check
	}
	cmQual, cmCheck := policyPredicates("crew_messages", "crew_messages_tenant_isolation")
	aeQual, aeCheck := policyPredicates("audit_entries", "audit_entries_tenant_isolation")
	if cmQual != aeQual || cmCheck != aeCheck {
		t.Errorf("crew_messages policy predicates drifted from audit_entries':\n USING      %q\n want       %q\n WITH CHECK %q\n want       %q",
			cmQual, aeQual, cmCheck, aeCheck)
	}
	var policyCount, triggers int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE tablename = 'crew_messages'`,
	).Scan(&policyCount); err != nil {
		t.Fatalf("count crew_messages policies: %v", err)
	}
	if policyCount != 1 {
		t.Errorf("crew_messages policy count = %d, want 1 (a second permissive policy would OR-widen the tenant predicate)", policyCount)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'crew_messages'::regclass AND NOT tgisinternal`,
	).Scan(&triggers); err != nil {
		t.Fatalf("count crew_messages triggers: %v", err)
	}
	if triggers != 0 {
		t.Errorf("crew_messages trigger count = %d, want 0 (the table is DERIVED and must stay truncatable)", triggers)
	}

	// Seed the table so the DROP is exercised against real data (and TRUNCATE
	// is proven to work), and a row in the table one migration below so its
	// survival is observable.
	if _, err := pool.Exec(ctx,
		`INSERT INTO crew_messages (sent_sequence, sent_entry_hash, issue_ref, message_type, sender_role,
		     recipient_role, thread_root_sequence, state, sent_at, last_applied_sequence)
		 VALUES (1, 'h', 'issue:3736', 'notice', 'reviewer', 'captain', 1, 'open', now(), 1)`,
	); err != nil {
		t.Fatalf("seed crew_messages row after MigrateUp: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE crew_messages`); err != nil {
		t.Errorf("TRUNCATE crew_messages = %v, want nil (the derived table must be rebuildable)", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO crew_messages (sent_sequence, sent_entry_hash, issue_ref, message_type, sender_role,
		     recipient_role, thread_root_sequence, state, sent_at, last_applied_sequence)
		 VALUES (2, 'h', 'issue:3736', 'notice', 'reviewer', 'captain', 2, 'open', now(), 2)`,
	); err != nil {
		t.Fatalf("re-seed crew_messages row after TRUNCATE: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO captain_read_watermarks (captain_subject, repo, sequence) VALUES ('cap', 'r', 7)`,
	); err != nil {
		t.Fatalf("seed 0089 watermark row: %v", err)
	}

	// Roll back through 0090, the reversal under test. downThrough asserts the
	// schema lands on 0089.
	downThrough(t, url, "0090")

	var tables, policies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'crew_messages'`,
	).Scan(&tables); err != nil {
		t.Fatalf("count crew_messages tables after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("crew_messages table count after rollback = %d, want 0", tables)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE policyname = 'crew_messages_tenant_isolation'`,
	).Scan(&policies); err != nil {
		t.Fatalf("count crew_messages policy after rollback: %v", err)
	}
	if policies != 0 {
		t.Errorf("crew_messages_tenant_isolation policy count after rollback = %d, want 0", policies)
	}
	var seq int64
	if err := pool.QueryRow(ctx,
		`SELECT sequence FROM captain_read_watermarks WHERE captain_subject = 'cap' AND repo = 'r'`,
	).Scan(&seq); err != nil {
		t.Fatalf("re-read 0089 watermark after rolling back 0090: %v", err)
	}
	if seq != 7 {
		t.Errorf("0089 watermark sequence after rolling back 0090 = %d, want 7 (untouched)", seq)
	}
}

// TestMigrateDown_ApprovalConditionsTruncatedUniqueReversal pins 0068 (#2622,
// E67.25): the partial unique index
// audit_entries_approval_conditions_truncated_once_idx must be PRESENT after
// MigrateUp — UNIQUE, partial on the approval_conditions_truncated category, and
// keyed on BOTH run_id and payload->>'source_entry_id' — and ABSENT after one
// MigrateDown (index-only, clean DROP INDEX). 0068 is the head, so no preparatory
// step-downs are needed. Mirrors
// TestMigrateDown_ParentAwaitingChildScopeDecisionUniqueReversal.
//
// This is the PLAIN reversal fixture; the NULL-distinct safety of the migration
// against the duplicate rows this bug already produced is a SEPARATE two-phase
// fixture, TestMigrateUp_ApprovalConditionsTruncatedUnique_ToleratesPreExistingKeylessDuplicates
// (kept distinct per binding condition 2).
func TestMigrateDown_ApprovalConditionsTruncatedUniqueReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// Present after MigrateUp: UNIQUE, partial on the category, and keyed on
	// BOTH run_id and the source_entry_id json expression (the shape that fails
	// if the index were keyed on run_id alone).
	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_approval_conditions_truncated_once_idx'`,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query audit_entries_approval_conditions_truncated_once_idx after MigrateUp (missing?): %v", err)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0068)", idxDef)
	}
	if !strings.Contains(idxDef, "approval_conditions_truncated") {
		t.Errorf("index def = %q, want partial WHERE category = 'approval_conditions_truncated' (0068)", idxDef)
	}
	if !strings.Contains(idxDef, "run_id") {
		t.Errorf("index def = %q, want run_id as a key expression (0068)", idxDef)
	}
	if !strings.Contains(idxDef, "source_entry_id") {
		t.Errorf("index def = %q, want payload->>'source_entry_id' as a key expression — a run_id-only key would suppress a second distinct over-cap comment's truncation (0068)", idxDef)
	}

	// Roll back through 0068, the reversal under test: one clean index-only
	// DROP INDEX. downThrough names 0068 and lands the schema on version 67,
	// so migrations added above 0068 need no edit here.
	downThrough(t, url, "0068")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_approval_conditions_truncated_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("audit_entries_approval_conditions_truncated_once_idx count after MigrateDown = %d, want 0 (0068 reverted)", idxCount)
	}
	// audit_entries itself survives (0068 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0068 is index-only)", auditTable)
	}
}

// TestMigrateUp_ApprovalConditionsTruncatedUnique_ToleratesPreExistingKeylessDuplicates
// is the DISTINCT two-phase fixture required by binding condition 2 (#2622): it
// proves migration 0068's CREATE UNIQUE INDEX cannot fail loud on the very
// duplicate rows this bug already produced, because every pre-0068
// approval_conditions_truncated row lacks the source_entry_id payload key,
// payload->>'source_entry_id' yields SQL NULL, and NULLs are DISTINCT in a
// PostgreSQL unique index.
//
// Two-phase setup (it deliberately does NOT reuse the plain reversal path):
// MigrateUp to the 0068 head, then step DOWN once to 0067 so the index is absent,
// insert two key-less approval_conditions_truncated rows for the SAME run (the
// pre-fix accumulation), then step UP again to re-apply 0068. The re-apply must
// REACH the index-exists assertion rather than erroring at migrate time. The
// audit_entries append-only triggers block UPDATE/DELETE only — a plain INSERT of
// the seed rows is permitted — so the two-phase seeding works against them.
func TestMigrateUp_ApprovalConditionsTruncatedUnique_ToleratesPreExistingKeylessDuplicates(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Phase 1: roll back through 0068 so the 0068 index is absent while we
	// seed the pre-fix key-less duplicate rows, landing the schema on 0067.
	// downThrough names 0068, so migrations added above it need no edit here;
	// its post-condition also guards the failure mode this two-phase fixture
	// is most sensitive to — stopping ABOVE 0068 would leave the index in
	// place and phase 2 would re-apply nothing over the seeded rows.
	downThrough(t, url, "0068")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Guard the SEAM the ladder above establishes: 0068's index must actually be
	// ABSENT here. This is what makes phase 2 a real re-apply. Without this
	// assertion a future migration landing on top silently turns the whole test
	// vacuous — the index never goes away, phase 2 re-applies nothing over the
	// seeded duplicates, and every assertion below still passes. That is exactly
	// how it drifted once already (0069/0070 landed above 0068 while the ladder
	// kept its single step-down), so the precondition is pinned rather than
	// assumed.
	var preIdx int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_approval_conditions_truncated_once_idx'`,
	).Scan(&preIdx); err != nil {
		t.Fatalf("query index after stepping down to 0067: %v", err)
	}
	if preIdx != 0 {
		t.Fatalf("0068's index is still present after the step-down ladder (count = %d, want 0) — the ladder no longer reaches 0067, so phase 2 would re-apply nothing and this test would assert nothing; add a preparatory rollback for each migration landed above 0068", preIdx)
	}

	runID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	// Two approval_conditions_truncated rows for the SAME run, both WITHOUT a
	// source_entry_id payload key — exactly the duplicate accumulation the bug
	// produced. They index as NULL under 0068 and, being NULL-distinct, coexist.
	for i, hash := range []string{"h1", "h2"} {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO audit_entries (id, run_id, category, payload, entry_hash)
			 VALUES ($1, $2, 'approval_conditions_truncated', '{"source":"approval_submitted"}'::jsonb, $3)`,
			uuid.New(), runID, hash,
		); err != nil {
			t.Fatalf("seed key-less duplicate row %d: %v", i, err)
		}
	}
	pool.Close()

	// Phase 2: re-apply 0068. This MUST succeed despite the two key-less rows.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0068 over two pre-existing key-less duplicates) failed — the index must tolerate NULL-keyed duplicates: %v", err)
	}

	pool2, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("re-Connect: %v", err)
	}
	defer pool2.Close()

	// The index exists again, and both seeded rows survived (index-only, no data
	// migration).
	var idxCount int
	if err := pool2.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_approval_conditions_truncated_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after re-apply: %v", err)
	}
	if idxCount != 1 {
		t.Errorf("audit_entries_approval_conditions_truncated_once_idx count after re-apply = %d, want 1", idxCount)
	}
	var rowCount int
	if err := pool2.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_entries WHERE run_id = $1 AND category = 'approval_conditions_truncated'`, runID,
	).Scan(&rowCount); err != nil {
		t.Fatalf("count seeded rows after re-apply: %v", err)
	}
	if rowCount != 2 {
		t.Errorf("seeded key-less rows after re-apply = %d, want 2 (both NULL-keyed rows coexist; 0068 is index-only)", rowCount)
	}
}

// TestMigrateDown_OAuthASStorageReversal pins 0063 (#2433, E66.18) on three
// axes:
//
//  1. REVERSAL — all four oauth_* tables exist after MigrateUp and are ABSENT
//     after exactly one MigrateDown, taken once 0064 (#2437, E66.20 — the
//     oauth_clients.provider drop, which sits above 0063 and touches only
//     oauth_clients) has been rolled back to reach 0063.
//  2. TOUCHES NOTHING PRE-EXISTING — a representative earlier surface survives
//     that rollback: api_tokens AND its 0057 api_tokens_tenant_isolation policy.
//     That pairing is the binding proof, because a down migration that
//     over-reached into the RLS-policied tables would drop the policy while
//     leaving the table.
//  3. THE RLS DECISION ITSELF — while the tables exist, pg_policies must carry
//     ZERO policies for them and pg_class.relrowsecurity must be false for all
//     four. 0063's header explains WHY these tables sit outside row-level
//     security (the token endpoint's code lookup is pre-identity by
//     construction); this makes that decision machine-enforced rather than only
//     commented, so a later accidental policy addition is caught here.
func TestMigrateDown_OAuthASStorageReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	oauthTables := []string{
		"oauth_clients",
		"oauth_authorization_codes",
		"oauth_access_tokens",
		"oauth_refresh_tokens",
	}

	// (1) Present after MigrateUp.
	for _, tbl := range oauthTables {
		var count int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, tbl,
		).Scan(&count); err != nil {
			t.Fatalf("query %s table after MigrateUp: %v", tbl, err)
		}
		if count != 1 {
			t.Errorf("'%s' table count after MigrateUp = %d, want 1 (0063 applied)", tbl, count)
		}
	}

	// (3) The RLS decision, asserted while the tables exist.
	for _, tbl := range oauthTables {
		var polCount int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_policies WHERE tablename = $1`, tbl,
		).Scan(&polCount); err != nil {
			t.Fatalf("query %s policies: %v", tbl, err)
		}
		if polCount != 0 {
			t.Errorf("%s carries %d row-level-security policies, want 0 — 0063 places these tables OUTSIDE RLS deliberately (see its header); adding a policy needs that decision revisited", tbl, polCount)
		}
		var rowSec, forceSec bool
		if err := pool.QueryRow(context.Background(),
			`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = $1`, tbl,
		).Scan(&rowSec, &forceSec); err != nil {
			t.Fatalf("query %s pg_class RLS flags: %v", tbl, err)
		}
		if rowSec || forceSec {
			t.Errorf("%s relrowsecurity=%v relforcerowsecurity=%v, want false/false (0063 leaves these outside RLS)", tbl, rowSec, forceSec)
		}
	}

	// Roll back through 0063, the reversal under test: one step drops
	// exactly the four OAuth AS tables. downThrough names 0063 and lands the
	// schema on version 62, so migrations added above 0063 need no edit here.
	downThrough(t, url, "0063")
	for _, tbl := range oauthTables {
		var count int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, tbl,
		).Scan(&count); err != nil {
			t.Fatalf("query %s table after MigrateDown: %v", tbl, err)
		}
		if count != 0 {
			t.Errorf("'%s' table count after MigrateDown = %d, want 0 (0063 reverted)", tbl, count)
		}
	}

	// (2) Nothing pre-existing was touched: api_tokens AND its 0057 policy.
	var apiTokens int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'api_tokens'`,
	).Scan(&apiTokens); err != nil {
		t.Fatalf("query api_tokens after MigrateDown: %v", err)
	}
	if apiTokens != 1 {
		t.Errorf("'api_tokens' table count after MigrateDown = %d, want 1 (0063's down touches nothing pre-existing)", apiTokens)
	}
	var apiTokenPolicy int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_policies
		 WHERE tablename = 'api_tokens' AND policyname = 'api_tokens_tenant_isolation'`,
	).Scan(&apiTokenPolicy); err != nil {
		t.Fatalf("query api_tokens_tenant_isolation after MigrateDown: %v", err)
	}
	if apiTokenPolicy != 1 {
		t.Errorf("api_tokens_tenant_isolation policy count after MigrateDown = %d, want 1 (0057 survives 0063's rollback)", apiTokenPolicy)
	}
	var apiTokensRowSec bool
	if err := pool.QueryRow(context.Background(),
		`SELECT relrowsecurity FROM pg_class WHERE relname = 'api_tokens'`,
	).Scan(&apiTokensRowSec); err != nil {
		t.Fatalf("query api_tokens pg_class RLS flag after MigrateDown: %v", err)
	}
	if !apiTokensRowSec {
		t.Error("api_tokens relrowsecurity = false after MigrateDown, want true (0057 survives 0063's rollback)")
	}
}

// TestMigrateDown_OAuthClientsProviderReversal pins 0064 (#2437, E66.20) in
// BOTH directions, and pins the blast radius:
//
//  1. AFTER MigrateUp — oauth_clients has NO provider column, NO
//     oauth_clients_provider_check and NO composite
//     oauth_clients_provider_client_id_key, while client_id ALONE is unique.
//     The absent CHECK and composite are the assertion that DROP COLUMN really
//     does take dependent constraints with it (PostgreSQL ALTER TABLE, DROP
//     COLUMN: "Indexes and table constraints involving the column will be
//     automatically dropped as well"), which is why the migration adds no
//     explicit DROP CONSTRAINT.
//  2. AFTER exactly one MigrateDown — the column, its CHECK and the composite
//     unique are all BACK, and the single-column unique is gone: the 0063 shape
//     restored exactly.
//  3. BLAST RADIUS — the three SIBLING oauth_* tables keep their provider
//     column across BOTH directions. They record WHO authenticated, which
//     genuinely is forge-scoped; only oauth_clients (which records which
//     SOFTWARE is asking) loses the discriminator. A sweep that over-reached
//     into the credential tables fails here.
func TestMigrateDown_OAuthClientsProviderReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	count := func(what, sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
			t.Fatalf("query %s: %v", what, err)
		}
		return n
	}
	providerColumn := func(table string) int {
		return count(table+".provider",
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = $1 AND column_name = 'provider'`, table)
	}
	constraintCount := func(name string) int {
		return count(name,
			`SELECT count(*) FROM pg_constraint con
			   JOIN pg_class rel ON rel.oid = con.conrelid
			  WHERE rel.relname = 'oauth_clients' AND con.conname = $1`, name)
	}

	siblings := []string{"oauth_authorization_codes", "oauth_access_tokens", "oauth_refresh_tokens"}

	// (1) After MigrateUp: no provider column, no CHECK, no composite unique,
	// and client_id alone IS unique.
	if n := providerColumn("oauth_clients"); n != 0 {
		t.Errorf("oauth_clients.provider count after MigrateUp = %d, want 0 (0064 dropped it)", n)
	}
	if n := constraintCount("oauth_clients_provider_check"); n != 0 {
		t.Errorf("oauth_clients_provider_check count after MigrateUp = %d, want 0 — DROP COLUMN must take the "+
			"dependent CHECK with it, which is why 0064 adds no explicit DROP CONSTRAINT", n)
	}
	if n := constraintCount("oauth_clients_provider_client_id_key"); n != 0 {
		t.Errorf("oauth_clients_provider_client_id_key count after MigrateUp = %d, want 0 — DROP COLUMN must take "+
			"the dependent composite unique with it", n)
	}
	if n := constraintCount("oauth_clients_client_id_key"); n != 1 {
		t.Errorf("oauth_clients_client_id_key count after MigrateUp = %d, want 1 — without it "+
			"`ON CONFLICT (client_id)` has no arbiter index and one CIMD URL could be registered twice", n)
	}

	// (3) The three identity-bearing siblings keep their discriminator.
	for _, tbl := range siblings {
		if n := providerColumn(tbl); n != 1 {
			t.Errorf("%s.provider count after MigrateUp = %d, want 1 — 0064 touches ONLY oauth_clients; the "+
				"credential tables record WHO authenticated and stay forge-scoped", tbl, n)
		}
	}

	// Roll back through 0064, the reversal under test: one step restores the
	// 0063 shape. downThrough names 0064 and lands the schema on version 63,
	// so migrations added above 0064 need no edit here.
	downThrough(t, url, "0064")
	if n := providerColumn("oauth_clients"); n != 1 {
		t.Errorf("oauth_clients.provider count after MigrateDown = %d, want 1 (0064 reverted)", n)
	}
	if n := constraintCount("oauth_clients_provider_check"); n != 1 {
		t.Errorf("oauth_clients_provider_check count after MigrateDown = %d, want 1 (0063's CHECK restored)", n)
	}
	if n := constraintCount("oauth_clients_provider_client_id_key"); n != 1 {
		t.Errorf("oauth_clients_provider_client_id_key count after MigrateDown = %d, want 1 (0063's composite restored)", n)
	}
	if n := constraintCount("oauth_clients_client_id_key"); n != 0 {
		t.Errorf("oauth_clients_client_id_key count after MigrateDown = %d, want 0 — the reversal must not leave "+
			"BOTH keys in place", n)
	}
	// The rollback also leaves the four tables themselves — it is an ALTER, not a
	// drop — so 0063's tables survive it.
	if n := count("oauth_clients table",
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'oauth_clients'`); n != 1 {
		t.Errorf("'oauth_clients' table count after MigrateDown = %d, want 1 (0064 is an ALTER; 0063's table survives)", n)
	}
	for _, tbl := range siblings {
		if n := providerColumn(tbl); n != 1 {
			t.Errorf("%s.provider count after MigrateDown = %d, want 1 (0064's down touches only oauth_clients)", tbl, n)
		}
	}
}

// TestMigrateDown_RunsPredictedRuntimeMinutesReversal pins 0066 (#2489,
// E48.62) in BOTH directions: runs.predicted_runtime_minutes EXISTS after
// MigrateUp and is GONE after exactly one MigrateDown. Mirrors the 0065
// reversal shape.
func TestMigrateDown_RunsPredictedRuntimeMinutesReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	predictedColumn := func() int {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'predicted_runtime_minutes'`).Scan(&n); err != nil {
			t.Fatalf("query runs.predicted_runtime_minutes: %v", err)
		}
		return n
	}

	if n := predictedColumn(); n != 1 {
		t.Errorf("runs.predicted_runtime_minutes count after MigrateUp = %d, want 1 (0066 added it)", n)
	}

	// Roll back through 0066, the reversal under test: one step drops the
	// column. downThrough names 0066 and lands the schema on version 65, so
	// migrations added above 0066 need no edit here.
	downThrough(t, url, "0066")
	if n := predictedColumn(); n != 0 {
		t.Errorf("runs.predicted_runtime_minutes count after MigrateDown = %d, want 0 (0066 reverted)", n)
	}
	// The rollback is an ALTER, not a drop — the runs table itself survives.
	var runsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0066 is an ALTER)", runsTable)
	}
}

// TestMigrateDown_RunsWorkingDirReversal pins 0065 (#2482, E66.42) in BOTH
// directions: runs.working_dir EXISTS after MigrateUp and is GONE after exactly
// one MigrateDown. Mirrors the 0064 reversal shape.
func TestMigrateDown_RunsWorkingDirReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	workingDirColumn := func() int {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'working_dir'`).Scan(&n); err != nil {
			t.Fatalf("query runs.working_dir: %v", err)
		}
		return n
	}

	if n := workingDirColumn(); n != 1 {
		t.Errorf("runs.working_dir count after MigrateUp = %d, want 1 (0065 added it)", n)
	}

	// Roll back through 0065, the reversal under test: one step drops the
	// column. downThrough names 0065 and lands the schema on version 64, so
	// migrations added above 0065 need no edit here.
	downThrough(t, url, "0065")
	if n := workingDirColumn(); n != 0 {
		t.Errorf("runs.working_dir count after MigrateDown = %d, want 0 (0065 reverted)", n)
	}
	// The rollback is an ALTER, not a drop — the runs table itself survives.
	var runsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0065 is an ALTER)", runsTable)
	}
}

// concernEvidenceColumnsSQL counts how many of review_concerns.new_evidence and
// review_concerns.settled_ref (0069, #2353) exist. 2 after MigrateUp, 0 after
// the one-step rollback.
const concernEvidenceColumnsSQL = `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'review_concerns'
	    AND column_name IN ('new_evidence', 'settled_ref')`

// stagesProgressColumnSQL counts whether stages.progress (0070, #2541) exists.
// 1 after MigrateUp, 0 after the one-step rollback.
const stagesProgressColumnSQL = `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'stages' AND column_name = 'progress'`

// TestMigrateDown_StagesProgressReversal pins 0070 (#2541, E48.96) in BOTH
// directions: stages.progress EXISTS after MigrateUp and is gone after exactly
// one MigrateDown, with the stages table itself surviving (0070 is an ALTER,
// not a drop). Mirrors the 0069 reversal shape. 0072 (#2744, E67.69;
// stages.dispatched_at) and 0071 (#2527, E48.87; campaigns.working_dir) now
// both sit above it, so two preparatory step-downs (roll back 0072 then 0071)
// are taken first — without them the single MigrateDown below would target 0071
// and leave stages.progress in place.
func TestMigrateDown_StagesProgressReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	progressColumns := func() int {
		var n int
		if err := pool.QueryRow(context.Background(), stagesProgressColumnSQL).Scan(&n); err != nil {
			t.Fatalf("query stages.progress column: %v", err)
		}
		return n
	}

	if n := progressColumns(); n != 1 {
		t.Errorf("stages.progress count after MigrateUp = %d, want 1 (0070 added it)", n)
	}

	// Roll back through 0070, the reversal under test: one step drops the
	// column. downThrough names 0070 and lands the schema on version 69, so
	// migrations added above 0070 need no edit here.
	downThrough(t, url, "0070")
	if n := progressColumns(); n != 0 {
		t.Errorf("stages.progress count after MigrateDown = %d, want 0 (0070 reverted)", n)
	}
	// The rollback is an ALTER, not a drop — the stages table itself survives.
	var stagesTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'stages'`).Scan(&stagesTable); err != nil {
		t.Fatalf("query stages table: %v", err)
	}
	if stagesTable != 1 {
		t.Errorf("'stages' table count after MigrateDown = %d, want 1 (0070 is an ALTER)", stagesTable)
	}
}

// runsTriggerSourceCheckDefSQL reads the runs trigger_source CHECK expression,
// whose admitted-value set 0075 (#2826) widens with 'on_demand'.
const runsTriggerSourceCheckDefSQL = `SELECT pg_get_constraintdef(oid) FROM pg_constraint
	  WHERE conname = 'runs_trigger_source_check'`

// TestMigrateDown_RunsInstallationRefReversal pins 0076 (#2043, E45.22) in
// BOTH directions and on BOTH of the objects it creates: runs.installation_ref
// and the runs_retry_child_once_idx partial unique index EXIST after MigrateUp
// and are GONE after exactly one MigrateDown, with the runs table surviving
// (0076 is an ALTER + a CREATE INDEX, never a DROP TABLE). Mirrors the 0065 /
// 0066 column-reversal shape, extended to cover the index.
func TestMigrateDown_RunsInstallationRefReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	installationRefColumn := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'installation_ref'`).Scan(&n); err != nil {
			t.Fatalf("query runs.installation_ref: %v", err)
		}
		return n
	}
	retryChildIndex := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes
			  WHERE tablename = 'runs' AND indexname = 'runs_retry_child_once_idx'`).Scan(&n); err != nil {
			t.Fatalf("query runs_retry_child_once_idx: %v", err)
		}
		return n
	}

	if n := installationRefColumn(); n != 1 {
		t.Errorf("runs.installation_ref count after MigrateUp = %d, want 1 (0076 added it)", n)
	}
	if n := retryChildIndex(); n != 1 {
		t.Errorf("runs_retry_child_once_idx count after MigrateUp = %d, want 1 (0076 created it)", n)
	}
	// The column is NULLABLE by design — the three-state contract (NULL /
	// recorded-empty / a value) collapses to two if the column is NOT NULL,
	// and every pre-0076 row with no derivable ref would have blocked the
	// ALTER outright.
	var nullable string
	if err := pool.QueryRow(ctx,
		`SELECT is_nullable FROM information_schema.columns
		  WHERE table_name = 'runs' AND column_name = 'installation_ref'`).Scan(&nullable); err != nil {
		t.Fatalf("query runs.installation_ref nullability: %v", err)
	}
	if nullable != "YES" {
		t.Errorf("runs.installation_ref is_nullable = %q, want YES (the NULL state is load-bearing)", nullable)
	}
	// The index must be PARTIAL and UNIQUE. A non-partial index would refuse a
	// second ordinary #216 follow-up child (which carries parent_run_id with
	// retry_attempt 0); a non-unique one would dedup nothing at all.
	var indexDef string
	if err := pool.QueryRow(ctx,
		`SELECT indexdef FROM pg_indexes
		  WHERE tablename = 'runs' AND indexname = 'runs_retry_child_once_idx'`).Scan(&indexDef); err != nil {
		t.Fatalf("query runs_retry_child_once_idx def: %v", err)
	}
	if !strings.Contains(indexDef, "UNIQUE") {
		t.Errorf("runs_retry_child_once_idx is not UNIQUE: %s", indexDef)
	}
	if !strings.Contains(indexDef, "WHERE") {
		t.Errorf("runs_retry_child_once_idx is not PARTIAL: %s", indexDef)
	}

	// Roll back through 0076, the reversal under test: one step removes both
	// objects. downThrough names 0076 (rather than a single MigrateDown at the
	// tip) so this stays a one-line target when a migration lands above it.
	downThrough(t, url, "0076")
	if n := installationRefColumn(); n != 0 {
		t.Errorf("runs.installation_ref count after MigrateDown = %d, want 0 (0076 reverted)", n)
	}
	if n := retryChildIndex(); n != 0 {
		t.Errorf("runs_retry_child_once_idx count after MigrateDown = %d, want 0 (0076 reverted)", n)
	}
	var runsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0076 is an ALTER + CREATE INDEX)", runsTable)
	}
}

// TestMigrateDown_RunsRequiresCharterReversal pins 0082 (E54.13 / #2806) in
// BOTH directions and on the column's SHAPE, not just its existence:
// runs.requires_charter EXISTS after MigrateUp, is NULLABLE, and carries NO
// column default; it is GONE after rolling back through 0082 with the runs
// table surviving (0082 is a single ALTER, never a DROP TABLE); and it RETURNS
// on a second MigrateUp. Mirrors the 0076 column-reversal shape.
//
// The nullable + no-default assertions are the done-means no compiler checks:
// the tri-state (TRUE / FALSE / NULL = no persisted determination) collapses if
// the column is NOT NULL, and a `DEFAULT false` regression would silently
// assert non-grooming for every legacy grooming row and fall the prompt-serve
// control open. Both are asserted from information_schema so that regression
// fails HERE rather than surfacing as a served-without-charter prompt.
func TestMigrateDown_RunsRequiresCharterReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	requiresCharterColumn := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'requires_charter'`).Scan(&n); err != nil {
			t.Fatalf("query runs.requires_charter: %v", err)
		}
		return n
	}
	assertShape := func(phase string) {
		t.Helper()
		var nullable, dataType string
		var columnDefault *string
		if err := pool.QueryRow(ctx,
			`SELECT is_nullable, data_type, column_default FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'requires_charter'`).Scan(&nullable, &dataType, &columnDefault); err != nil {
			t.Fatalf("%s: query runs.requires_charter shape: %v", phase, err)
		}
		if nullable != "YES" {
			t.Errorf("%s: runs.requires_charter is_nullable = %q, want YES (NULL = no persisted determination is load-bearing)", phase, nullable)
		}
		if columnDefault != nil {
			t.Errorf("%s: runs.requires_charter column_default = %q, want none (a DEFAULT would assert a determination for rows nothing decided)", phase, *columnDefault)
		}
		if dataType != "boolean" {
			t.Errorf("%s: runs.requires_charter data_type = %q, want boolean", phase, dataType)
		}
	}

	if n := requiresCharterColumn(); n != 1 {
		t.Fatalf("runs.requires_charter count after MigrateUp = %d, want 1 (0082 added it)", n)
	}
	assertShape("after MigrateUp")

	// Roll back through 0082, the reversal under test. downThrough names 0082
	// (rather than a single MigrateDown at the tip) so this stays a one-line
	// target when a migration lands above it.
	downThrough(t, url, "0082")
	if n := requiresCharterColumn(); n != 0 {
		t.Errorf("runs.requires_charter count after MigrateDown = %d, want 0 (0082 reverted)", n)
	}
	var runsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0082 is a single ALTER)", runsTable)
	}

	// Re-apply: the column returns with the same shape, so the up migration
	// is re-runnable after a rollback (IF NOT EXISTS keeps it idempotent).
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply after rollback): %v", err)
	}
	if n := requiresCharterColumn(); n != 1 {
		t.Fatalf("runs.requires_charter count after re-apply = %d, want 1 (0082 re-added it)", n)
	}
	assertShape("after re-apply")
}

// TestMigrateDown_InstallationsProjectPathReversal pins 0078 (E45.26 / #2877)
// in BOTH directions: installations.project_path EXISTS after MigrateUp and is
// GONE after rolling back through 0078, with the installations table surviving
// (0078 is an ALTER, never a DROP TABLE). Mirrors the 0076 column-reversal
// shape.
//
// It also pins the two properties the migration's whole design rests on. The
// column must be NULLABLE — the pre-0078 row shape the authorizer refuses
// fail-closed is precisely "project_path IS NULL", and a NOT NULL column would
// have blocked the ALTER on any existing row anyway. And it must carry NO
// DEFAULT: a default would silently BACKFILL every pre-existing row with an
// invented binding, which is the one thing this migration must not do — the
// project path is an operator authorization decision, not something derivable
// from the payload being authorized.
func TestMigrateDown_InstallationsProjectPathReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	projectPathColumn := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'installations' AND column_name = 'project_path'`).Scan(&n); err != nil {
			t.Fatalf("query installations.project_path: %v", err)
		}
		return n
	}

	if n := projectPathColumn(); n != 1 {
		t.Errorf("installations.project_path count after MigrateUp = %d, want 1 (0078 added it)", n)
	}
	var nullable string
	var columnDefault *string
	if err := pool.QueryRow(ctx,
		`SELECT is_nullable, column_default FROM information_schema.columns
		  WHERE table_name = 'installations' AND column_name = 'project_path'`).Scan(&nullable, &columnDefault); err != nil {
		t.Fatalf("query installations.project_path attributes: %v", err)
	}
	if nullable != "YES" {
		t.Errorf("installations.project_path is_nullable = %q, want YES (the unbound state is load-bearing)", nullable)
	}
	if columnDefault != nil {
		t.Errorf("installations.project_path column_default = %q, want none (a default would backfill an invented binding)", *columnDefault)
	}

	// Additive, behaviorally: an INSERT that names no project_path — every
	// pre-0078 writer's shape — still succeeds and lands NULL.
	acctID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO accounts (id, provider, account_key, granularity)
		 VALUES ($1, 'gitlab', 'acme-0078', 'group')`, acctID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO installations (id, account_id, provider, installation_ref)
		 VALUES ($1, $2, 'gitlab', 'gitlab:78')`, uuid.New(), acctID); err != nil {
		t.Fatalf("insert installation without project_path failed (column not nullable?): %v", err)
	}
	var landedNull bool
	if err := pool.QueryRow(ctx,
		`SELECT project_path IS NULL FROM installations WHERE installation_ref = 'gitlab:78'`).Scan(&landedNull); err != nil {
		t.Fatalf("read back project_path: %v", err)
	}
	if !landedNull {
		t.Error("project_path is not NULL on a row inserted without it, want NULL (no backfill / no default)")
	}

	// Roll back through 0078, the reversal under test. downThrough names the
	// target so this stays a one-line target when a migration lands above it.
	downThrough(t, url, "0078")
	if n := projectPathColumn(); n != 0 {
		t.Errorf("installations.project_path count after MigrateDown = %d, want 0 (0078 reverted)", n)
	}
	var installationsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'installations'`).Scan(&installationsTable); err != nil {
		t.Fatalf("query installations table: %v", err)
	}
	if installationsTable != 1 {
		t.Errorf("'installations' table count after MigrateDown = %d, want 1 (0078 is an ALTER)", installationsTable)
	}
}

// accountsGranularityCheckDefSQL reads the accounts granularity CHECK
// expression, whose admitted-value set 0077 (#2925) widens with 'user'.
const accountsGranularityCheckDefSQL = `SELECT pg_get_constraintdef(oid) FROM pg_constraint
	  WHERE conname = 'accounts_granularity_check'`

// TestMigrateDown_AccountsGranularityUserReversal pins 0077 (#2925, E44.35) in
// BOTH directions: after MigrateUp the accounts granularity CHECK ADMITS a
// 'user' row, and after reverting 0077 it REFUSES one while still accepting the
// three original tiers — proving the constraint was RESTORED, not merely
// dropped off the 'user' value. A re-MigrateUp re-widens it.
//
// Per approval condition 6, the seeded 'user' row is DELETED before the
// rollback so the test exercises the INTENDED operator path (re-key/delete the
// user-granularity accounts first) rather than the down migration's documented
// SQLSTATE-23514 refusal. The 'nonsense' row is rejected in BOTH states — the
// assertion that distinguishes RELAXED from DROPPED, and the counterfactual
// target for the up migration's re-ADD.
func TestMigrateDown_AccountsGranularityUserReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	// An ABSENT constraint reads as the empty string rather than a fatal, so a
	// migration that DROPped without re-ADDing fails on the BEHAVIOURAL
	// assertions below (a 'user'/'team' insert is no longer governed) — the
	// property that distinguishes relaxed from dropped — not on a query error.
	constraintDef := func() string {
		var def string
		switch err := pool.QueryRow(ctx, accountsGranularityCheckDefSQL).Scan(&def); {
		case errors.Is(err, pgx.ErrNoRows):
			return ""
		case err != nil:
			t.Fatalf("query accounts_granularity_check constraint def: %v", err)
		}
		return def
	}
	// A real accounts row is what the CHECK governs, so every assertion INSERTs
	// one rather than grepping the rendered constraint text.
	insertAccount := func(key, granularity string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO accounts (id, provider, account_key, granularity) VALUES ($1, 'github', $2, $3)`,
			uuid.New(), key, granularity)
		return err
	}
	rejectedBy := func(err error) *pgconn.PgError {
		t.Helper()
		if err == nil {
			t.Fatalf("insert SUCCEEDED, want a CHECK-constraint rejection — the constraint was dropped rather than relaxed/restored")
		}
		var checkErr *pgconn.PgError
		if !errors.As(err, &checkErr) {
			t.Fatalf("insert returned %v, want a *pgconn.PgError from the CHECK constraint", err)
		}
		return checkErr
	}

	// ---- state 1: 0077 applied ----
	if def := constraintDef(); !strings.Contains(def, "user") {
		t.Errorf("accounts_granularity_check after MigrateUp does not admit 'user': %s", def)
	}
	if err := insertAccount("octocat", "user"); err != nil {
		t.Fatalf("insert granularity='user' after MigrateUp: %v — 0077 must make the row insertable", err)
	}
	// RELAXED, NOT DROPPED: an unrecognized granularity is still refused.
	if e := rejectedBy(insertAccount("bogus", "team")); e.Code != "23514" || e.ConstraintName != "accounts_granularity_check" {
		t.Errorf("insert granularity='team' after MigrateUp: SQLSTATE %s constraint %q, want 23514 accounts_granularity_check — 0077 must RELAX the CHECK, not drop it",
			e.Code, e.ConstraintName)
	}
	// The three original tiers are undisturbed.
	for _, g := range []string{"enterprise", "organization", "group"} {
		if err := insertAccount("k-"+g, g); err != nil {
			t.Errorf("insert granularity=%q after MigrateUp: %v — 0077 must disturb no pre-existing tier", g, err)
		}
	}

	// ---- the operator action the down migration requires (condition 6) ----
	// 0077's down re-adds a CHECK the 'user' row would violate; its header names
	// the remedy (re-key or delete the user-granularity accounts first). Model
	// that decision explicitly so the rollback exercises the intended path, not
	// the documented refusal.
	if _, err := pool.Exec(ctx, `DELETE FROM accounts WHERE granularity = 'user'`); err != nil {
		t.Fatalf("clear user-granularity accounts before rollback: %v", err)
	}

	// ---- state 2: 0077 reverted ----
	// downThrough names 0077 (rather than a bare MigrateDown at the tip) so this
	// stays a one-line target when a migration lands above it.
	downThrough(t, url, "0077")

	if def := constraintDef(); strings.Contains(def, "user") {
		t.Errorf("accounts_granularity_check after rollback still admits 'user': %s", def)
	}
	if e := rejectedBy(insertAccount("octocat", "user")); e.Code != "23514" || e.ConstraintName != "accounts_granularity_check" {
		t.Errorf("insert granularity='user' after rollback: SQLSTATE %s constraint %q, want 23514 accounts_granularity_check",
			e.Code, e.ConstraintName)
	}
	// RESTORED, not merely dropped-off-'user': 'organization' still inserts and
	// 'team' is still refused.
	if err := insertAccount("acme-corp", "organization"); err != nil {
		t.Errorf("insert granularity='organization' after rollback: %v — the rollback must restore the three-value set, not drop the constraint", err)
	}
	if e := rejectedBy(insertAccount("bogus2", "team")); e.Code != "23514" || e.ConstraintName != "accounts_granularity_check" {
		t.Errorf("insert granularity='team' after rollback: SQLSTATE %s constraint %q, want 23514 accounts_granularity_check",
			e.Code, e.ConstraintName)
	}

	// ---- re-widened after MigrateUp ----
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("re-MigrateUp: %v", err)
	}
	if err := insertAccount("octocat", "user"); err != nil {
		t.Errorf("insert granularity='user' after re-MigrateUp: %v — 0077 must re-widen the CHECK", err)
	}
}

// TestMigration0076_BackfillsInstallationRef is the #2043 backfill round-trip
// guard, in the partial-migrate + seed + migrate + assert shape of
// TestMigration0055_BackfillsRunsAccountID. Every column-level assertion in the
// reversal test above passes even if the UPDATE is deleted — it seeds no rows,
// so the backfill silently updates nothing. This test seeds three pre-0076 run
// shapes at 0075 and asserts each lands in the state 0076 promises:
//
//   - installation_id 12345 -> installation_ref '12345', the BARE base-10
//     decimal forge.FromGitHubInstallationID produces. A 'github:'-prefixed
//     backfill (or a dropped ::text cast) fails here.
//   - installation_id 0 -> installation_ref STAYS NULL. Zero is the
//     unresolved-installation sentinel; backfilling '0' would turn a
//     no-credentials run into one claiming installation 0.
//   - installation_id NULL -> installation_ref STAYS NULL.
func TestMigration0076_BackfillsInstallationRef(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Roll back through 0076 to land on 0075 — the pre-0076 schema, where runs
	// exists with installation_id but without installation_ref. downThrough
	// names 0076 so this stays a one-line target when a migration lands above it.
	downThrough(t, url, "0076")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	seed := func(installationID *int64) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, installation_id)
			 VALUES ($1, 'kuhlman-labs/fishhawk', 'feature_change', 'sha', 'github_issue', 'pending', 'github_actions', $2)`,
			id, installationID); err != nil {
			t.Fatalf("seed run (installation_id=%v): %v", installationID, err)
		}
		return id
	}
	githubID := int64(12345)
	zeroID := int64(0)
	withInstallation := seed(&githubID)
	withZeroInstallation := seed(&zeroID)
	withNoInstallation := seed(nil)

	// Re-apply 0076: the ADD COLUMN + the backfill UPDATE + the index.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0076): %v", err)
	}

	refOf := func(id uuid.UUID) *string {
		t.Helper()
		var ref *string
		if err := pool.QueryRow(ctx, `SELECT installation_ref FROM runs WHERE id = $1`, id).Scan(&ref); err != nil {
			t.Fatalf("read installation_ref for %s: %v", id, err)
		}
		return ref
	}

	if got := refOf(withInstallation); got == nil {
		t.Errorf("installation_id=12345 run: installation_ref = NULL, want '12345' — the backfill UPDATE did not fire")
	} else if *got != "12345" {
		t.Errorf("installation_id=12345 run: installation_ref = %q, want %q (the BARE decimal, not a 'github:'-prefixed ref)", *got, "12345")
	}
	if got := refOf(withZeroInstallation); got != nil {
		t.Errorf("installation_id=0 run: installation_ref = %q, want NULL — 0 is the unresolved-installation sentinel and must not be backfilled", *got)
	}
	if got := refOf(withNoInstallation); got != nil {
		t.Errorf("installation_id=NULL run: installation_ref = %q, want NULL", *got)
	}
}

// TestMigration0076_RetryChildOnceIndexDedups is the BEHAVIOURAL pin on
// runs_retry_child_once_idx (#2043, C1/BC3). The reversal test asserts the
// index EXISTS; this one asserts what it DOES, against real rows:
//
//   - a second child at the SAME (parent_run_id, retry_attempt) with
//     retry_attempt > 0 is refused with SQLSTATE 23505 naming the index — the
//     benign "someone else won" branch run.IsRetryChildDuplicate keys on;
//   - a child at a DIFFERENT retry_attempt is ACCEPTED, because one parent
//     legitimately carries a CHAIN of retries (attempt 1, then 2). A
//     parent_run_id-only key would wrongly refuse this;
//   - TWO children at retry_attempt = 0 are BOTH accepted, because the
//     partial predicate excludes ordinary #216 follow-up children, which are
//     legitimately many-per-parent.
//
// The middle two cases are why the index is keyed and partial rather than a
// blanket uniqueness on parent_run_id: an index that only refused duplicates
// would pass a test that checked nothing else.
func TestMigration0076_RetryChildOnceIndexDedups(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	insert := func(parent *uuid.UUID, attempt int) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, parent_run_id, retry_attempt)
			 VALUES ($1, 'kuhlman-labs/fishhawk', 'feature_change', 'sha', 'github_issue', 'pending', 'github_actions', $2, $3)`,
			uuid.New(), parent, attempt)
		return err
	}

	parent := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'kuhlman-labs/fishhawk', 'feature_change', 'sha', 'github_issue', 'pending', 'github_actions')`,
		parent); err != nil {
		t.Fatalf("seed parent run: %v", err)
	}

	// First retry child at attempt 1 lands.
	if err := insert(&parent, 1); err != nil {
		t.Fatalf("first retry child (attempt 1): %v", err)
	}
	// A concurrent delivery computing the SAME parent-derived attempt is
	// refused by the index, not by a read-then-write guard.
	err = insert(&parent, 1)
	if err == nil {
		t.Fatal("second retry child at attempt 1 was ACCEPTED; want a unique_violation — the index dedups nothing")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("second retry child returned %v, want a *pgconn.PgError", err)
	}
	if pgErr.Code != "23505" || pgErr.ConstraintName != "runs_retry_child_once_idx" {
		t.Errorf("second retry child: SQLSTATE %s constraint %q, want 23505 runs_retry_child_once_idx",
			pgErr.Code, pgErr.ConstraintName)
	}
	// The NEXT link in the retry chain is legitimate and must be accepted.
	if err := insert(&parent, 2); err != nil {
		t.Errorf("retry child at attempt 2: %v — the key must be (parent_run_id, retry_attempt), not parent_run_id alone", err)
	}
	// Ordinary follow-up children (retry_attempt 0) are outside the partial
	// predicate and stay many-per-parent.
	if err := insert(&parent, 0); err != nil {
		t.Fatalf("first follow-up child (attempt 0): %v", err)
	}
	if err := insert(&parent, 0); err != nil {
		t.Errorf("second follow-up child (attempt 0): %v — the index must be PARTIAL on retry_attempt > 0", err)
	}
}

// TestMigrateDown_RunsTriggerSourceOnDemandReversal pins 0075 (#2826, E54.22)
// in BOTH directions, and is the ONLY place the domain constant
// run.TriggerOnDemand and the storage CHECK constraint are proven to agree
// against a real PostgreSQL.
//
// The ladder is written to model the operator action 0075's down migration
// REQUIRES rather than to dodge it (approval condition C1): re-adding the
// narrower CHECK VALIDATES existing rows, so a live on_demand run makes the
// rollback fail with SQLSTATE 23514. The sequence is therefore:
//
//  1. after MigrateUp, an on_demand run INSERT SUCCEEDS;
//  2. a rollback attempted WHILE that row is live is REFUSED with SQLSTATE
//     23514, and the widened constraint survives the refusal intact — the two
//     guarantees the down migration's header makes, neither of which a ladder
//     that clears the rows first would establish;
//  3. DELETE the on_demand rows — exactly what the down migration's header
//     tells an operator to do, so the delete is honest, not a workaround;
//  4. roll 0075 back;
//  5. the same on_demand INSERT is now REJECTED (23514) while a 'cli' INSERT
//     still succeeds — proving the constraint was RESTORED, not just dropped
//     off the on_demand value.
//
// The 'nonsense' row is rejected in BOTH states. That assertion is what
// distinguishes RELAXED from DROPPED, and it is the counterfactual target for
// the up migration's re-ADD: delete the ADD CONSTRAINT from
// 0075_...up.sql and the post-MigrateUp 'nonsense' assertion goes RED, because
// a table with no constraint admits every string.
//
// 0075 is the latest migration, so no preparatory step-downs.
func TestMigrateDown_RunsTriggerSourceOnDemandReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Roll back through 0076 so 0075 becomes the APPLIED tip — the whole
	// test's premise is that 0075 is applied, and the documented-refusal
	// probe below calls MigrateDown expecting 0075's OWN down to refuse.
	// Without this prep that probe would roll back a migration above 0075
	// (which succeeds) and observe no refusal at all. downThrough names 0076
	// (one above the target), so migrations added above it need no edit here.
	downThrough(t, url, "0076")
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	// An ABSENT constraint reads as the empty string rather than a fatal: a
	// migration that DROPped without re-ADDing must fail on the BEHAVIOURAL
	// assertions below ('nonsense' is no longer rejected), which is what
	// distinguishes relaxed from dropped — not on a query error that would
	// mask which property broke.
	constraintDef := func() string {
		var def string
		switch err := pool.QueryRow(ctx, runsTriggerSourceCheckDefSQL).Scan(&def); {
		case errors.Is(err, pgx.ErrNoRows):
			return ""
		case err != nil:
			t.Fatalf("query runs_trigger_source_check constraint def: %v", err)
		}
		return def
	}

	// schemaVersion reads golang-migrate's bookkeeping row so a REFUSED
	// migration step's dirty flag can be restored afterwards (the `migrate
	// force` an operator runs after a failed step).
	schemaVersion := func() (int64, bool) {
		t.Helper()
		var version int64
		var dirty bool
		if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
			t.Fatalf("read schema_migrations: %v", err)
		}
		return version, dirty
	}

	// A real run row is what the CHECK actually governs, so every assertion
	// below INSERTs one rather than grepping the rendered constraint text: a
	// CHECK that merely MENTIONS 'on_demand' (in a negated or misspelled
	// clause) would satisfy a text search while still rejecting the row the
	// product must write.
	insertRun := func(triggerSource string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
			 VALUES ($1, 'kuhlman-labs/fishhawk', 'backlog_grooming', 'sha', $2, 'pending', 'local')`,
			uuid.New(), triggerSource)
		return err
	}
	// rejectedBy reports the SQLSTATE/constraint of a refused insert. A
	// SUCCESSFUL insert is the interesting failure — it means no constraint
	// refused the row — so it is reported as such rather than as a type
	// assertion mishap.
	rejectedBy := func(err error) *pgconn.PgError {
		t.Helper()
		if err == nil {
			t.Fatalf("insert SUCCEEDED, want a CHECK-constraint rejection — the constraint was dropped rather than relaxed/restored")
		}
		var checkErr *pgconn.PgError
		if !errors.As(err, &checkErr) {
			t.Fatalf("insert returned %v, want a *pgconn.PgError from the CHECK constraint", err)
		}
		return checkErr
	}

	// ---- state 1: 0075 applied ----
	if def := constraintDef(); !strings.Contains(def, "on_demand") {
		t.Errorf("runs_trigger_source_check after MigrateUp does not admit 'on_demand': %s", def)
	}
	if err := insertRun(string(run.TriggerOnDemand)); err != nil {
		t.Fatalf("insert trigger_source=%q after MigrateUp: %v — 0075 must make the row insertable, not merely name it in the CHECK",
			run.TriggerOnDemand, err)
	}
	// RELAXED, NOT DROPPED: an unrecognized source must still be refused while
	// the widened constraint is in force. This is the assertion the up
	// migration's re-ADD is the control for.
	if e := rejectedBy(insertRun("nonsense")); e.Code != "23514" || e.ConstraintName != "runs_trigger_source_check" {
		t.Errorf("insert trigger_source='nonsense' after MigrateUp: SQLSTATE %s constraint %q, want 23514 runs_trigger_source_check — 0075 must RELAX the CHECK, not drop it",
			e.Code, e.ConstraintName)
	}
	// The three v0 sources are undisturbed by the widening.
	for _, ts := range []run.TriggerSource{run.TriggerGitHubIssue, run.TriggerCLI, run.TriggerUI} {
		if err := insertRun(string(ts)); err != nil {
			t.Errorf("insert trigger_source=%q after MigrateUp: %v — 0075 must disturb no pre-existing member", ts, err)
		}
	}

	// ---- the down migration's DOCUMENTED refusal, exercised ----
	// 0075's down header promises two things about a rollback attempted while
	// an on_demand run is live: it FAILS LOUDLY (rather than deleting run
	// history to satisfy the narrower CHECK), and it fails ATOMICALLY (the
	// widened constraint survives, rather than the DROP landing without the
	// re-ADD and leaving the table unconstrained). A ladder that clears the
	// rows first establishes NEITHER, so exercise the path here while the
	// state-1 on_demand row is still live.
	cleanVersion, cleanDirty := schemaVersion()
	downErr := postgres.MigrateDown(url)
	if downErr == nil {
		t.Fatalf("MigrateDown with a live on_demand run SUCCEEDED, want a refusal — 0075's down re-adds a CHECK that row violates, and its header promises the rollback fails rather than destroying run history")
	}
	// Error IDENTITY, not merely non-nil: a dirty-version complaint, a
	// connection blip or a missing-constraint error would each also be
	// non-nil while proving nothing about the documented guarantee. The
	// refusal must be PostgreSQL validating the re-added CHECK (23514).
	// golang-migrate's database.Error carries no Unwrap, so reach its
	// OrigErr explicitly instead of errors.As-ing straight to *pgconn.PgError.
	var migrateErr database.Error
	if !errors.As(downErr, &migrateErr) {
		t.Fatalf("MigrateDown returned %v, want a golang-migrate database.Error carrying the CHECK violation", downErr)
	}
	var downCheckErr *pgconn.PgError
	if !errors.As(migrateErr.OrigErr, &downCheckErr) {
		t.Fatalf("MigrateDown error %v carries OrigErr %v, want a *pgconn.PgError", downErr, migrateErr.OrigErr)
	}
	if downCheckErr.Code != "23514" || !strings.Contains(downCheckErr.Message, "runs_trigger_source_check") {
		t.Errorf("MigrateDown with a live on_demand run failed with SQLSTATE %s (%s), want 23514 naming runs_trigger_source_check — the refusal must be the narrower CHECK validating existing rows, not an unrelated failure",
			downCheckErr.Code, downCheckErr.Message)
	}
	// ATOMIC: the refused rollback left the WIDENED constraint in force. Read
	// the STATE after the call returns, not just the error — a down migration
	// whose DROP committed and whose re-ADD failed returns a byte-identical
	// error while leaving the table admitting every string.
	if def := constraintDef(); !strings.Contains(def, "on_demand") {
		t.Errorf("runs_trigger_source_check after the REFUSED rollback: %q — the failed down migration must leave the widened constraint intact", def)
	}
	if err := insertRun(string(run.TriggerOnDemand)); err != nil {
		t.Errorf("insert trigger_source=%q after the REFUSED rollback: %v — a refused rollback must leave on_demand still accepted", run.TriggerOnDemand, err)
	}
	if e := rejectedBy(insertRun("nonsense")); e.Code != "23514" || e.ConstraintName != "runs_trigger_source_check" {
		t.Errorf("insert trigger_source='nonsense' after the REFUSED rollback: SQLSTATE %s constraint %q, want 23514 runs_trigger_source_check — the failed down migration must not have left the table unconstrained",
			e.Code, e.ConstraintName)
	}
	// golang-migrate marks the version dirty BEFORE running a step, so the
	// refused rollback leaves dirty=true and every later migrate call refuses
	// with ErrDirty before touching SQL. Restoring the pre-attempt row is
	// exactly the `migrate force <version>` an operator runs after a failed
	// step, and it is honest here rather than a fudge: the DDL itself rolled
	// back, so 0075 genuinely is still the applied version.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, cleanVersion, cleanDirty); err != nil {
		t.Fatalf("force schema_migrations back to version=%d dirty=%v after the refused rollback: %v", cleanVersion, cleanDirty, err)
	}

	// ---- the operator action the down migration requires ----
	// 0075's down re-adds a CHECK these rows would violate, and its header
	// states plainly that the rollback FAILS LOUDLY rather than deleting run
	// history — as just demonstrated. Deleting the rows here models that
	// operator decision explicitly. Two rows: the state-1 seed and the one the
	// atomicity probe above inserted through the surviving widened constraint.
	tag, err := pool.Exec(ctx, `DELETE FROM runs WHERE trigger_source = 'on_demand'`)
	if err != nil {
		t.Fatalf("clear on_demand runs before rollback: %v", err)
	}
	if tag.RowsAffected() != 2 {
		t.Fatalf("DELETE removed %d on_demand runs, want 2 — both the seeded row and the atomicity probe's row must actually have persisted", tag.RowsAffected())
	}

	// ---- state 2: 0075 rolled back ----
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatalf("MigrateDown (roll back 0075, the migration under test): %v", err)
	}

	def := constraintDef()
	if strings.Contains(def, "on_demand") {
		t.Errorf("runs_trigger_source_check after rollback still admits 'on_demand': %s", def)
	}
	if e := rejectedBy(insertRun(string(run.TriggerOnDemand))); e.Code != "23514" || e.ConstraintName != "runs_trigger_source_check" {
		t.Errorf("insert trigger_source=%q after rollback: SQLSTATE %s constraint %q, want 23514 runs_trigger_source_check",
			run.TriggerOnDemand, e.Code, e.ConstraintName)
	}
	// RESTORED, not merely dropped-off-on_demand: 'cli' still inserts and
	// 'nonsense' is still refused. Without the down migration's re-ADD the
	// second of these would pass any string.
	if err := insertRun(string(run.TriggerCLI)); err != nil {
		t.Errorf("insert trigger_source=%q after rollback: %v — the rollback must restore the three-value set, not drop the constraint", run.TriggerCLI, err)
	}
	if e := rejectedBy(insertRun("nonsense")); e.Code != "23514" || e.ConstraintName != "runs_trigger_source_check" {
		t.Errorf("insert trigger_source='nonsense' after rollback: SQLSTATE %s constraint %q, want 23514 runs_trigger_source_check",
			e.Code, e.ConstraintName)
	}
}

// artifactsKindCheckDefSQL reads the artifacts kind CHECK expression, whose
// admitted-value set 0073 (#2235) widens with 'grooming_report'.
const artifactsKindCheckDefSQL = `SELECT pg_get_constraintdef(oid) FROM pg_constraint
	  WHERE conname = 'artifacts_kind_check'`

// TestMigrateDown_ArtifactGroomingReportReversal pins 0073 (#2235, E54.3) in
// BOTH directions: after MigrateUp the artifacts kind CHECK ADMITS a
// 'grooming_report' row, and after exactly one MigrateDown it REFUSES one
// (SQLSTATE 23514) while the prior additive members 0051's 'release_notes' and
// 0045's 'acceptance' SURVIVE — 0073 widens the set and its down restores
// exactly the five-value set, disturbing no earlier widening. This is also the
// real-DB proof of the PostgreSQL constraint fact 0073 rests on: a CHECK
// expression cannot be altered in place, so the migration DROPs and re-ADDs.
// 0074 (#2238) and 0075 (#2826) now sit above 0073, so two preparatory
// step-downs are taken before the step under test.
func TestMigrateDown_ArtifactGroomingReportReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	constraintDef := func() string {
		var def string
		if err := pool.QueryRow(context.Background(), artifactsKindCheckDefSQL).Scan(&def); err != nil {
			t.Fatalf("query artifacts_kind_check constraint def: %v", err)
		}
		return def
	}

	ctx := context.Background()

	// A real artifact row is what the CHECK actually governs, so the assertions
	// below INSERT one per kind rather than grepping the rendered constraint
	// text: a CHECK that merely MENTIONS 'grooming_report' (say, in a negated
	// or misspelled clause) would satisfy a text search while still rejecting
	// the row the product must write.
	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'backlog_grooming', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'plan', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed plan stage: %v", err)
	}
	insertArtifact := func(kind string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
			 VALUES ($1, $2, $3, 'grooming_report_v1', '{}'::jsonb, 'hash-'||$3)`,
			uuid.New(), stageID, kind)
		return err
	}

	if def := constraintDef(); !strings.Contains(def, "grooming_report") {
		t.Errorf("artifacts_kind_check after MigrateUp does not admit 'grooming_report': %s", def)
	}
	// BEHAVIOR after MigrateUp: the row inserts.
	if err := insertArtifact("grooming_report"); err != nil {
		t.Fatalf("insert kind='grooming_report' after MigrateUp: %v — 0073 must make the row insertable, not merely name it in the CHECK", err)
	}

	// Remove it before rolling back: 0073's down restores a CHECK the row would
	// violate, and its documented contract is that the rollback runs before any
	// grooming_report artifact is persisted. Leaving it would fail the ADD
	// CONSTRAINT and mask the assertion under test.
	if _, err := pool.Exec(ctx, `DELETE FROM artifacts WHERE kind = 'grooming_report'`); err != nil {
		t.Fatalf("clear grooming_report artifacts before rollback: %v", err)
	}

	// Roll back through 0073, the reversal under test: one step restores the
	// narrower artifacts_kind_check. downThrough names 0073 and lands the
	// schema on version 72, so migrations added above 0073 need no edit here.
	downThrough(t, url, "0073")

	def := constraintDef()
	if strings.Contains(def, "grooming_report") {
		t.Errorf("artifacts_kind_check after rollback still admits 'grooming_report': %s", def)
	}
	// BEHAVIOR after rollback: the same insert is REFUSED by the restored CHECK.
	var checkErr *pgconn.PgError
	if err := insertArtifact("grooming_report"); !errors.As(err, &checkErr) || checkErr.Code != "23514" {
		t.Fatalf("insert kind='grooming_report' after rollback returned %v, want SQLSTATE 23514 from artifacts_kind_check", err)
	}
	if checkErr.ConstraintName != "artifacts_kind_check" {
		t.Errorf("rejecting constraint = %q, want artifacts_kind_check", checkErr.ConstraintName)
	}

	// The prior additive widenings are untouched by 0073's rollback — asserted
	// the same way, by inserting a row of each kind.
	if !strings.Contains(def, "release_notes") {
		t.Errorf("artifacts_kind_check after 0073 rollback dropped 0051's 'release_notes': %s", def)
	}
	if !strings.Contains(def, "acceptance") {
		t.Errorf("artifacts_kind_check after 0073 rollback dropped 0045's 'acceptance': %s", def)
	}
	for _, kind := range []string{"release_notes", "acceptance", "plan"} {
		if err := insertArtifact(kind); err != nil {
			t.Errorf("insert kind=%q after 0073 rollback: %v — the rollback must disturb no earlier widening", kind, err)
		}
	}
}

// TestMigrateDown_ArtifactAcceptanceTranscriptReversal pins 0083 (#3329,
// E72.5) in BOTH directions, mirroring the 0073 test above: after MigrateUp
// the artifacts kind CHECK ADMITS an 'acceptance_transcript' row, and after
// rolling back through 0083 it REFUSES one (SQLSTATE 23514 naming
// artifacts_kind_check) while every prior kind — 0073's 'grooming_report'
// included — still inserts. A comment-only touch of the migration fails
// here: the assertion is on the INSERT, not on the rendered constraint text.
func TestMigrateDown_ArtifactAcceptanceTranscriptReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'acceptance', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed acceptance stage: %v", err)
	}
	insertArtifact := func(kind string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
			 VALUES ($1, $2, $3, NULL, '{}'::jsonb, 'hash-'||$3)`,
			uuid.New(), stageID, kind)
		return err
	}

	// BEHAVIOR after MigrateUp: the row inserts.
	if err := insertArtifact("acceptance_transcript"); err != nil {
		t.Fatalf("insert kind='acceptance_transcript' after MigrateUp: %v — 0083 must make the row insertable", err)
	}
	// Remove it before rolling back: 0083's down restores a CHECK the row would
	// violate (the documented revert-before-use contract).
	if _, err := pool.Exec(ctx, `DELETE FROM artifacts WHERE kind = 'acceptance_transcript'`); err != nil {
		t.Fatalf("clear acceptance_transcript artifacts before rollback: %v", err)
	}

	downThrough(t, url, "0083")

	var checkErr *pgconn.PgError
	if err := insertArtifact("acceptance_transcript"); !errors.As(err, &checkErr) || checkErr.Code != "23514" {
		t.Fatalf("insert kind='acceptance_transcript' after rollback returned %v, want SQLSTATE 23514 from artifacts_kind_check", err)
	}
	if checkErr.ConstraintName != "artifacts_kind_check" {
		t.Errorf("rejecting constraint = %q, want artifacts_kind_check", checkErr.ConstraintName)
	}
	// The six prior kinds survive the rollback — asserted by inserting each.
	for _, kind := range []string{"plan", "pull_request", "deployment", "acceptance", "release_notes", "grooming_report"} {
		if err := insertArtifact(kind); err != nil {
			t.Errorf("insert kind=%q after 0083 rollback: %v — the rollback must disturb no earlier widening", kind, err)
		}
	}
}

// TestMigrateDown_ArtifactUpkeepReportReversal pins 0095 (#3726, E79.2) in
// BOTH directions, mirroring the 0083 test above: after MigrateUp the
// artifacts kind CHECK ADMITS an 'upkeep_report' row, and after rolling back
// through 0095 it REFUSES one (SQLSTATE 23514 naming artifacts_kind_check)
// while every prior kind — 0083's 'acceptance_transcript' included — still
// inserts. The test removes its own upkeep_report row before rolling back, so
// the down migration's restored CHECK is the only thing deciding the second
// insert. A comment-only touch of the migration fails here: the assertion is
// on the INSERT, not on the rendered constraint text.
func TestMigrateDown_ArtifactUpkeepReportReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'upkeep_scan', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'plan', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed plan stage: %v", err)
	}
	insertArtifact := func(kind string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
			 VALUES ($1, $2, $3, NULL, '{}'::jsonb, 'hash-'||$3)`,
			uuid.New(), stageID, kind)
		return err
	}

	// BEHAVIOR after MigrateUp: the row inserts.
	if err := insertArtifact("upkeep_report"); err != nil {
		t.Fatalf("insert kind='upkeep_report' after MigrateUp: %v — 0095 must make the row insertable", err)
	}
	// Remove it before rolling back: 0095's down restores a CHECK the row would
	// violate (the documented revert-before-use contract).
	if _, err := pool.Exec(ctx, `DELETE FROM artifacts WHERE kind = 'upkeep_report'`); err != nil {
		t.Fatalf("clear upkeep_report artifacts before rollback: %v", err)
	}

	downThrough(t, url, "0095")

	var checkErr *pgconn.PgError
	if err := insertArtifact("upkeep_report"); !errors.As(err, &checkErr) || checkErr.Code != "23514" {
		t.Fatalf("insert kind='upkeep_report' after rollback returned %v, want SQLSTATE 23514 from artifacts_kind_check", err)
	}
	if checkErr.ConstraintName != "artifacts_kind_check" {
		t.Errorf("rejecting constraint = %q, want artifacts_kind_check", checkErr.ConstraintName)
	}
	// The seven prior kinds survive the rollback — asserted by inserting each.
	for _, kind := range []string{"plan", "pull_request", "deployment", "acceptance", "release_notes", "grooming_report", "acceptance_transcript"} {
		if err := insertArtifact(kind); err != nil {
			t.Errorf("insert kind=%q after 0095 rollback: %v — the rollback must disturb no earlier widening", kind, err)
		}
	}
}

// TestMigrateDown_ArtifactCommsReportReversal pins 0098 (#3775, E81.5) in
// BOTH directions, mirroring the 0095 test above: after MigrateUp the
// artifacts kind CHECK ADMITS a 'comms_report' row, and after rolling back
// through 0098 it REFUSES one (SQLSTATE 23514 naming artifacts_kind_check)
// while every prior kind — 0095's 'upkeep_report' included — still inserts.
// The test removes its own comms_report row before rolling back, so the down
// migration's restored CHECK is the only thing deciding the second insert. A
// comment-only touch of the migration fails here: the assertion is on the
// INSERT, not on the rendered constraint text.
func TestMigrateDown_ArtifactCommsReportReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'user_report_scan', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'plan', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed plan stage: %v", err)
	}
	insertArtifact := func(kind string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
			 VALUES ($1, $2, $3, NULL, '{}'::jsonb, 'hash-'||$3)`,
			uuid.New(), stageID, kind)
		return err
	}

	// BEHAVIOR after MigrateUp: the row inserts.
	if err := insertArtifact("comms_report"); err != nil {
		t.Fatalf("insert kind='comms_report' after MigrateUp: %v — 0098 must make the row insertable", err)
	}
	// Remove it before rolling back: 0098's down restores a CHECK the row would
	// violate (the documented revert-before-use contract).
	if _, err := pool.Exec(ctx, `DELETE FROM artifacts WHERE kind = 'comms_report'`); err != nil {
		t.Fatalf("clear comms_report artifacts before rollback: %v", err)
	}

	downThrough(t, url, "0098")

	var checkErr *pgconn.PgError
	if err := insertArtifact("comms_report"); !errors.As(err, &checkErr) || checkErr.Code != "23514" {
		t.Fatalf("insert kind='comms_report' after rollback returned %v, want SQLSTATE 23514 from artifacts_kind_check", err)
	}
	if checkErr.ConstraintName != "artifacts_kind_check" {
		t.Errorf("rejecting constraint = %q, want artifacts_kind_check", checkErr.ConstraintName)
	}
	// The eight prior kinds survive the rollback — asserted by inserting each.
	for _, kind := range []string{"plan", "pull_request", "deployment", "acceptance", "release_notes", "grooming_report", "acceptance_transcript", "upkeep_report"} {
		if err := insertArtifact(kind); err != nil {
			t.Errorf("insert kind=%q after 0098 rollback: %v — the rollback must disturb no earlier widening", kind, err)
		}
	}
}

// TestMigrateDown_ArtifactConflictResolutionDiffReversal pins 0117 (#4795) in
// BOTH directions, mirroring the 0098 test above: after MigrateUp the
// artifacts kind CHECK ADMITS a 'conflict_resolution_diff' row, and after
// rolling back through 0117 it REFUSES one (SQLSTATE 23514 naming
// artifacts_kind_check) while every prior kind — 0098's 'comms_report'
// included — still inserts. The test removes its own row before rolling back,
// so the down migration's restored CHECK is the only thing deciding the second
// insert.
func TestMigrateDown_ArtifactConflictResolutionDiffReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed implement stage: %v", err)
	}
	insertArtifact := func(kind string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
			 VALUES ($1, $2, $3, NULL, '{}'::jsonb, 'hash-'||$3)`,
			uuid.New(), stageID, kind)
		return err
	}

	if err := insertArtifact("conflict_resolution_diff"); err != nil {
		t.Fatalf("insert kind='conflict_resolution_diff' after MigrateUp: %v — 0117 must make the row insertable", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM artifacts WHERE kind = 'conflict_resolution_diff'`); err != nil {
		t.Fatalf("clear conflict_resolution_diff artifacts before rollback: %v", err)
	}

	downThrough(t, url, "0117")

	var checkErr *pgconn.PgError
	if err := insertArtifact("conflict_resolution_diff"); !errors.As(err, &checkErr) || checkErr.Code != "23514" {
		t.Fatalf("insert kind='conflict_resolution_diff' after rollback returned %v, want SQLSTATE 23514 from artifacts_kind_check", err)
	}
	if checkErr.ConstraintName != "artifacts_kind_check" {
		t.Errorf("rejecting constraint = %q, want artifacts_kind_check", checkErr.ConstraintName)
	}
	for _, kind := range []string{"plan", "pull_request", "deployment", "acceptance", "release_notes", "grooming_report", "acceptance_transcript", "upkeep_report", "comms_report"} {
		if err := insertArtifact(kind); err != nil {
			t.Errorf("insert kind=%q after 0117 rollback: %v — the rollback must disturb no earlier widening", kind, err)
		}
	}
}

// TestMigrateDown_StageChecksGitLabPipelineIDReversal pins 0084 (E45.55 /
// #3490) in BOTH directions and on the column's SHAPE: stage_checks.
// gitlab_pipeline_id EXISTS after MigrateUp, is NULLABLE bigint with NO
// column default; it is GONE after rolling back through 0084 with the
// stage_checks table surviving (0084 is a single ALTER, never a DROP TABLE);
// and it RETURNS on a second MigrateUp. Mirrors the 0082 column-reversal
// shape.
//
// The nullable + no-default assertions are the done-means no compiler
// checks: the column doubles as an ORDERING KEY for the stagecheck latest-row
// readers (`gitlab_pipeline_id DESC NULLS LAST, ts DESC`), and the GitHub
// check_run rows keep their pure ts ordering ONLY because they carry NULL
// there. A `DEFAULT 0` regression would sort every GitHub row ahead of
// nothing and behind every GitLab row uniformly — harmless today, but a NOT
// NULL or a default would make "NULL = not a GitLab pipeline row" undecidable.
func TestMigrateDown_StageChecksGitLabPipelineIDReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	pipelineIDColumn := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'stage_checks' AND column_name = 'gitlab_pipeline_id'`).Scan(&n); err != nil {
			t.Fatalf("query stage_checks.gitlab_pipeline_id: %v", err)
		}
		return n
	}
	assertShape := func(phase string) {
		t.Helper()
		var nullable, dataType string
		var columnDefault *string
		if err := pool.QueryRow(ctx,
			`SELECT is_nullable, data_type, column_default FROM information_schema.columns
			  WHERE table_name = 'stage_checks' AND column_name = 'gitlab_pipeline_id'`).Scan(&nullable, &dataType, &columnDefault); err != nil {
			t.Fatalf("%s: query stage_checks.gitlab_pipeline_id shape: %v", phase, err)
		}
		if nullable != "YES" {
			t.Errorf("%s: stage_checks.gitlab_pipeline_id is_nullable = %q, want YES (NULL = not a GitLab pipeline row is load-bearing for the reader ORDER BY)", phase, nullable)
		}
		if columnDefault != nil {
			t.Errorf("%s: stage_checks.gitlab_pipeline_id column_default = %q, want none", phase, *columnDefault)
		}
		if dataType != "bigint" {
			t.Errorf("%s: stage_checks.gitlab_pipeline_id data_type = %q, want bigint", phase, dataType)
		}
	}

	if n := pipelineIDColumn(); n != 1 {
		t.Fatalf("stage_checks.gitlab_pipeline_id count after MigrateUp = %d, want 1 (0084 added it)", n)
	}
	assertShape("after MigrateUp")

	// Roll back through 0084, the reversal under test. downThrough names 0084
	// (rather than a single MigrateDown at the tip) so this stays a one-line
	// target when a migration lands above it.
	downThrough(t, url, "0084")
	if n := pipelineIDColumn(); n != 0 {
		t.Errorf("stage_checks.gitlab_pipeline_id count after MigrateDown = %d, want 0 (0084 reverted)", n)
	}
	var stageChecksTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'stage_checks'`).Scan(&stageChecksTable); err != nil {
		t.Fatalf("query stage_checks table: %v", err)
	}
	if stageChecksTable != 1 {
		t.Errorf("'stage_checks' table count after MigrateDown = %d, want 1 (0084 is a single ALTER)", stageChecksTable)
	}

	// Re-apply: the column returns with the same shape, so the up migration
	// is re-runnable after a rollback (IF NOT EXISTS keeps it idempotent).
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply after rollback): %v", err)
	}
	if n := pipelineIDColumn(); n != 1 {
		t.Fatalf("stage_checks.gitlab_pipeline_id count after re-apply = %d, want 1 (0084 re-added it)", n)
	}
	assertShape("after re-apply")
}

// stagesDispatchedAtColumnSQL counts whether stages.dispatched_at (0072, #2744)
// exists. 1 after MigrateUp, 0 after the one-step rollback.
const stagesDispatchedAtColumnSQL = `SELECT count(*) FROM information_schema.columns
	  WHERE table_name = 'stages' AND column_name = 'dispatched_at'`

// TestMigrateDown_StagesDispatchedAtReversal pins 0072 (#2744, E67.69) in BOTH
// directions. After MigrateUp the column, the function
// fishhawk_stamp_stage_dispatched_at, and the trigger stages_stamp_dispatched_at
// all exist; after exactly one MigrateDown all three are gone AND the 0001
// stages_set_updated_at trigger + fishhawk_set_updated_at function SURVIVE — 0072
// is purely additive alongside them and its rollback must not disturb the
// updated_at trigger. 0073 (#2235) now sits above 0072, so one preparatory
// step-down rolls it back before the step under test.
func TestMigrateDown_StagesDispatchedAtReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	count := func(query string) int {
		var n int
		if err := pool.QueryRow(context.Background(), query).Scan(&n); err != nil {
			t.Fatalf("count query %q: %v", query, err)
		}
		return n
	}
	const (
		stampFnSQL     = `SELECT count(*) FROM pg_proc WHERE proname = 'fishhawk_stamp_stage_dispatched_at'`
		stampTrigSQL   = `SELECT count(*) FROM pg_trigger WHERE tgname = 'stages_stamp_dispatched_at'`
		updatedFnSQL   = `SELECT count(*) FROM pg_proc WHERE proname = 'fishhawk_set_updated_at'`
		updatedTrigSQL = `SELECT count(*) FROM pg_trigger WHERE tgname = 'stages_set_updated_at'`
	)

	if n := count(stagesDispatchedAtColumnSQL); n != 1 {
		t.Errorf("stages.dispatched_at after MigrateUp = %d, want 1", n)
	}
	if n := count(stampFnSQL); n != 1 {
		t.Errorf("fishhawk_stamp_stage_dispatched_at after MigrateUp = %d, want 1", n)
	}
	if n := count(stampTrigSQL); n != 1 {
		t.Errorf("stages_stamp_dispatched_at trigger after MigrateUp = %d, want 1", n)
	}

	// Roll back through 0072, the reversal under test: one step drops the
	// column, function and trigger. downThrough names 0072 and lands the
	// schema on version 71, so migrations added above 0072 need no edit here.
	downThrough(t, url, "0072")

	if n := count(stagesDispatchedAtColumnSQL); n != 0 {
		t.Errorf("stages.dispatched_at after rollback = %d, want 0", n)
	}
	if n := count(stampFnSQL); n != 0 {
		t.Errorf("fishhawk_stamp_stage_dispatched_at after rollback = %d, want 0", n)
	}
	if n := count(stampTrigSQL); n != 0 {
		t.Errorf("stages_stamp_dispatched_at trigger after rollback = %d, want 0", n)
	}
	// The 0001 updated_at trigger + function are untouched by 0072's rollback.
	if n := count(updatedFnSQL); n != 1 {
		t.Errorf("fishhawk_set_updated_at after 0072 rollback = %d, want 1 (0072 must not disturb the 0001 trigger)", n)
	}
	if n := count(updatedTrigSQL); n != 1 {
		t.Errorf("stages_set_updated_at trigger after 0072 rollback = %d, want 1 (0072 must not disturb the 0001 trigger)", n)
	}
}

// TestMigrateUp_StagesDispatchedAtBackfill exercises 0072's BACKFILL (#2744
// approval condition 2) — the population every liveness test misses because it
// creates stages AFTER all migrations run. It seeds a row ALREADY in 'dispatched'
// at the pre-0072 schema (no dedicated column, no trigger), applies 0072, and
// asserts (a) the backfill stamped dispatched_at from updated_at, and (b) a
// subsequent progress heartbeat — the exact write that used to forge the
// watchdog's clock — does NOT move the backfilled dispatch clock.
func TestMigrateUp_StagesDispatchedAtBackfill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := pgtest.NewURL(t)
	// Roll back through 0072 to reach the pre-0072 schema: stages exists
	// WITHOUT dispatched_at and WITHOUT the stamp trigger, so the seeded
	// dispatched row predates the column. downThrough names 0072 and lands
	// on version 71, so migrations added above 0072 need no edit here.
	downThrough(t, url, "0072")
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed dispatched stage: %v", err)
	}

	// Re-apply 0072: the backfill should stamp dispatched_at for this pre-existing
	// dispatched row.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0072): %v", err)
	}

	dispatchedAt := func() *time.Time {
		var ts *time.Time
		if err := pool.QueryRow(ctx, `SELECT dispatched_at FROM stages WHERE id = $1`, stageID).Scan(&ts); err != nil {
			t.Fatalf("read dispatched_at: %v", err)
		}
		return ts
	}

	backfilled := dispatchedAt()
	if backfilled == nil {
		t.Fatal("dispatched_at is NULL after the 0072 backfill; a row already dispatched at deploy time would fall back to the heartbeat-defeatable updated_at")
	}

	// A progress heartbeat: bumps updated_at (0001 trigger) but must NOT re-stamp
	// dispatched_at — state stays 'dispatched', so 0072's transition predicate is
	// false. This is the whole control the backfilled population depends on.
	if _, err := pool.Exec(ctx, `UPDATE stages SET progress = $2 WHERE id = $1`,
		stageID, []byte(`{"last_event":"assistant","reported_at":"2026-01-01T00:00:00Z"}`)); err != nil {
		t.Fatalf("heartbeat UPDATE: %v", err)
	}

	after := dispatchedAt()
	if after == nil {
		t.Fatal("dispatched_at became NULL after a heartbeat")
	}
	if !after.Equal(*backfilled) {
		t.Errorf("backfilled dispatched_at MOVED on a heartbeat: before=%v after=%v (the dispatch clock must not move on a progress-only UPDATE)", backfilled, after)
	}
}

// TestStagesDispatchedAt_InsertDirectlyDispatched exercises 0072's trigger
// TG_OP = 'INSERT' arm (#2744 fix-up) — the load-bearing branch the other tests
// miss. The backfill test seeds its dispatched row BEFORE 0072 exists (no
// trigger fires), and the run-package liveness tests create pending stages and
// transition them into 'dispatched' through UPDATE (the TG_OP = 'UPDATE' arm).
// Neither performs an INSERT that lands directly in 'dispatched' with the
// trigger installed. That path must (a) NOT dereference the unassigned OLD —
// OLD is unassigned inside an INSERT-fired trigger, so an unconditional
// OLD.state read would raise — and (b) stamp dispatched_at from the transition.
// The dispatched_at == created_at assertion is skew-free: both are the same
// server-side now() at insert (created_at via its DEFAULT, dispatched_at via the
// trigger), so a NULL or stale stamp fails without depending on the test host's
// clock.
func TestStagesDispatchedAt_InsertDirectlyDispatched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	// INSERT a stage that lands DIRECTLY in 'dispatched' with the trigger live.
	// A regression that drops the TG_OP = 'INSERT' guard and reads OLD.state
	// unconditionally raises HERE (SQLSTATE, "record \"old\" is not assigned yet").
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("INSERT stage directly in 'dispatched' raised (INSERT trigger arm dereferenced the unassigned OLD?): %v", err)
	}

	var dispatchedAt, createdAt *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT dispatched_at, created_at FROM stages WHERE id = $1`, stageID,
	).Scan(&dispatchedAt, &createdAt); err != nil {
		t.Fatalf("read dispatched_at/created_at: %v", err)
	}
	if dispatchedAt == nil {
		t.Fatal("dispatched_at is NULL after an INSERT directly into 'dispatched'; the TG_OP = 'INSERT' arm did not stamp the transition")
	}
	if !dispatchedAt.Equal(*createdAt) {
		t.Errorf("dispatched_at %v != created_at %v after a direct-dispatched INSERT; the trigger did not stamp now() at insert time", dispatchedAt, createdAt)
	}
}

// TestMigrate_StagesStateEnteredAt pins 0140 (#6519): a row parked before the
// migration keeps NULL rather than a made-up time, a write that leaves state
// alone never stamps, a transition does, an INSERT takes the arm with no OLD,
// and the rollback removes the column, function and trigger while the 0001 and
// 0072 triggers survive.
func TestMigrate_StagesStateEnteredAt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := pgtest.NewURL(t)
	downThrough(t, url, "0140")
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	stageIDs := []uuid.UUID{uuid.New(), uuid.New()}
	runID := uuid.New()
	const insert = `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, $3, 'plan', 'agent', 'claude-code', 'awaiting_approval')`
	exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`, runID)
	exec(insert, stageIDs[0], runID, 0)

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("re-apply 0140: %v", err)
	}
	// read returns state_entered_at and whether it equals updated_at, both
	// stamped by triggers from the same transaction's now().
	read := func(id uuid.UUID) (*time.Time, bool) {
		t.Helper()
		var at *time.Time
		var same *bool
		if err := pool.QueryRow(ctx, `SELECT state_entered_at, state_entered_at = updated_at FROM stages WHERE id = $1`, id).Scan(&at, &same); err != nil {
			t.Fatalf("read stage: %v", err)
		}
		return at, same != nil && *same
	}
	const heartbeat = `UPDATE stages SET progress = '{"last_event":"assistant"}' WHERE id = $1`
	exec(heartbeat, stageIDs[0])
	if at, _ := read(stageIDs[0]); at != nil {
		t.Errorf("a stage parked before 0140 reads %v, want NULL until its next transition", at)
	}
	exec(`UPDATE stages SET state = 'pending' WHERE id = $1`, stageIDs[0])
	if at, same := read(stageIDs[0]); at == nil || !same {
		t.Errorf("after a transition state_entered_at = %v (equal to updated_at: %v), want the transition's now()", at, same)
	}

	exec(insert, stageIDs[1], runID, 1)
	inserted, _ := read(stageIDs[1])
	if inserted == nil {
		t.Fatal("state_entered_at is NULL after an INSERT")
	}
	exec(heartbeat, stageIDs[1])
	exec(`UPDATE stages SET state = state WHERE id = $1`, stageIDs[1])
	if at, same := read(stageIDs[1]); at == nil || !at.Equal(*inserted) || same {
		t.Errorf("state_entered_at moved from %v to %v on writes that kept the state", inserted, at)
	}

	const objects = `SELECT
		(SELECT count(*) FROM information_schema.columns WHERE table_name = 'stages' AND column_name = 'state_entered_at'),
		(SELECT count(*) FROM pg_proc WHERE proname = 'fishhawk_stamp_stage_state_entered_at'),
		(SELECT count(*) FROM pg_trigger WHERE tgname = 'stages_stamp_state_entered_at'),
		(SELECT count(*) FROM pg_trigger WHERE tgname IN ('stages_set_updated_at', 'stages_stamp_dispatched_at'))`
	check := func(when string, want [4]int) {
		t.Helper()
		var got [4]int
		if err := pool.QueryRow(ctx, objects).Scan(&got[0], &got[1], &got[2], &got[3]); err != nil {
			t.Fatalf("count objects: %v", err)
		}
		if got != want {
			t.Errorf("%s: column, function, trigger, older triggers = %v, want %v", when, got, want)
		}
	}
	check("after MigrateUp", [4]int{1, 1, 1, 2})
	downThrough(t, url, "0140")
	check("after the rollback", [4]int{0, 0, 0, 2})
}

// TestMigrateDown_ConcernNewEvidenceReversal pins 0069 (#2353, E60.8) in BOTH
// directions: review_concerns.new_evidence AND review_concerns.settled_ref
// EXIST after MigrateUp and are BOTH gone after exactly one MigrateDown, with
// the table itself surviving (0069 is an ALTER, not a drop). Mirrors the 0065 /
// 0066 reversal shape. 0072 (#2744, stages.dispatched_at), 0071 (#2527,
// campaigns.working_dir) and 0070 (#2541, stages.progress) now all sit above
// 0069, so three preparatory step-downs (roll back 0072 then 0071 then 0070)
// are taken first.
func TestMigrateDown_ConcernNewEvidenceReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	evidenceColumns := func() int {
		var n int
		if err := pool.QueryRow(context.Background(), concernEvidenceColumnsSQL).Scan(&n); err != nil {
			t.Fatalf("query review_concerns evidence columns: %v", err)
		}
		return n
	}

	if n := evidenceColumns(); n != 2 {
		t.Errorf("review_concerns new_evidence+settled_ref count after MigrateUp = %d, want 2 (0069 added both)", n)
	}

	// Roll back through 0069, the reversal under test: one step drops BOTH
	// columns — a down migration that dropped only one would leave the count
	// below at 1. downThrough names 0069 and lands the schema on version 68,
	// so migrations added above 0069 need no edit here.
	downThrough(t, url, "0069")
	if n := evidenceColumns(); n != 0 {
		t.Errorf("review_concerns new_evidence+settled_ref count after MigrateDown = %d, want 0 (0069 reverted)", n)
	}
	// The rollback is an ALTER, not a drop — the table itself survives.
	var concernTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'review_concerns'`).Scan(&concernTable); err != nil {
		t.Fatalf("query review_concerns table: %v", err)
	}
	if concernTable != 1 {
		t.Errorf("'review_concerns' table count after MigrateDown = %d, want 1 (0069 is an ALTER)", concernTable)
	}
}

// TestMigrateDown_CampaignsWorkingDirReversal pins 0071 (#2527, E48.87) in BOTH
// directions: campaigns.working_dir EXISTS after MigrateUp and is GONE after
// exactly one MigrateDown, with the campaigns table itself surviving (0071 is an
// ALTER, not a drop). Mirrors TestMigrateDown_RunsWorkingDirReversal, the 0065
// column this one is modelled on. 0072 (#2744, stages.dispatched_at) now sits
// above it, so one preparatory step-down (roll back 0072) is taken first.
func TestMigrateDown_CampaignsWorkingDirReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	workingDirColumn := func() int {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'campaigns' AND column_name = 'working_dir'`).Scan(&n); err != nil {
			t.Fatalf("query campaigns.working_dir: %v", err)
		}
		return n
	}

	if n := workingDirColumn(); n != 1 {
		t.Errorf("campaigns.working_dir count after MigrateUp = %d, want 1 (0071 added it)", n)
	}

	// Roll back through 0071, the reversal under test: one step drops the
	// column. downThrough names 0071 and lands the schema on version 70, so
	// migrations added above 0071 need no edit here.
	downThrough(t, url, "0071")
	if n := workingDirColumn(); n != 0 {
		t.Errorf("campaigns.working_dir count after MigrateDown = %d, want 0 (0071 reverted)", n)
	}
	// The rollback is an ALTER, not a drop — the table itself survives.
	var campaignsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaigns'`).Scan(&campaignsTable); err != nil {
		t.Fatalf("query campaigns table: %v", err)
	}
	if campaignsTable != 1 {
		t.Errorf("'campaigns' table count after MigrateDown = %d, want 1 (0071 is an ALTER)", campaignsTable)
	}
}

// TestMigrateUp_ConcernNewEvidenceDefaultsExistingRows exercises the MIGRATION
// DEFAULT itself, which an insert-with-explicit-empty-strings test cannot: it
// writes a review_concerns row that genuinely PREDATES the two columns and then
// applies 0069 over it.
//
// Phase 1 rolls 0069 back so the columns do not exist, then seeds a run + stage
// + concern row — the insert physically CANNOT supply new_evidence/settled_ref,
// which is the point. Phase 2 re-applies 0069 and reads the pre-existing row
// back: both fields must be the empty string, never NULL. That is the claim
// migration 0069's `NOT NULL DEFAULT ”` makes, and a NULL here would surface
// as a pgx scan error on every concern read against a live database that
// already had rows.
func TestMigrateUp_ConcernNewEvidenceDefaultsExistingRows(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Phase 1: roll back through 0069 so review_concerns is in its pre-0069
	// shape (both evidence columns absent), landing the schema on version 68.
	// downThrough names 0069, so migrations added above it need no edit here.
	downThrough(t, url, "0069")
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var preCols int
	if err := pool.QueryRow(context.Background(), concernEvidenceColumnsSQL).Scan(&preCols); err != nil {
		t.Fatalf("query review_concerns evidence columns: %v", err)
	}
	if preCols != 0 {
		t.Fatalf("evidence columns still present after rollback = %d, want 0 — the seeded row would not predate them", preCols)
	}

	runID, stageID, concernID := uuid.New(), uuid.New(), uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state, started_at)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched', NULL)`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	// The pre-existing row: no new_evidence / settled_ref column to write to.
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO review_concerns
		   (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, category, note)
		 VALUES ($1, $2, $3, 'implement', 42, 'high', 'correctness', 'predates 0069')`,
		concernID, runID, stageID,
	); err != nil {
		t.Fatalf("seed pre-0069 concern row: %v", err)
	}
	pool.Close()

	// Phase 2: apply 0069 over the pre-existing row and read it back.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0069 over a pre-existing row): %v", err)
	}
	pool2, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect (phase 2): %v", err)
	}
	defer pool2.Close()

	// Scan into non-pointer strings: a NULL would fail the scan outright,
	// which is exactly the failure a missing DEFAULT '' would produce.
	var newEvidence, settledRef, note string
	if err := pool2.QueryRow(context.Background(),
		`SELECT new_evidence, settled_ref, note FROM review_concerns WHERE id = $1`, concernID,
	).Scan(&newEvidence, &settledRef, &note); err != nil {
		t.Fatalf("read pre-existing row after 0069 (a NULL default would fail here): %v", err)
	}
	if note != "predates 0069" {
		t.Fatalf("note = %q, want the seeded pre-existing row", note)
	}
	if newEvidence != "" {
		t.Errorf("pre-existing row new_evidence = %q, want '' (0069's NOT NULL DEFAULT '')", newEvidence)
	}
	if settledRef != "" {
		t.Errorf("pre-existing row settled_ref = %q, want '' (0069's NOT NULL DEFAULT '')", settledRef)
	}
}

// TestMigrateDown_NormalizesPausedRows is the binding-condition-#1
// rollback-realism guard: 0040's down migration must NOT fail when live
// 'paused' rows exist. Before re-adding the narrower state CHECK constraints
// the down migration normalizes any paused campaign/item to 'running', so the
// re-add validates instead of raising SQLSTATE 23514. Insert a paused campaign
// + item, then step DOWN through 0045 (narrow artifacts_kind_check) then 0044
// (narrow stages_type_check) then 0043 (drop upstream_run_id) then 0042
// (drop idempotency_key) then 0041 (drop operator_agent) then 0040 (the
// normalizing rollback under test) — and assert the final step succeeds AND the
// rows were normalized to running. The extra steps are needed because 0045
// (#1531), 0044 (#1519), 0043 (#1417), 0042 (#1455), 0041 (#1451) and now
// 0052 (#1854) sit above 0040, so fewer MigrateDowns would
// only roll back the inert CHECK/column/table changes and never reach 0040's normalization
// (the campaign tables survive all — 0039 is the table create).
func TestMigrateDown_NormalizesPausedRows(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Seed a live paused campaign and a paused item (admitted by 0040).
	campaignID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'r', 'issue:1', 'paused')`,
		campaignID,
	); err != nil {
		t.Fatalf("seed paused campaign: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state) VALUES ($1, $2, 'issue:2', 'paused')`,
		uuid.New(), campaignID,
	); err != nil {
		t.Fatalf("seed paused item: %v", err)
	}
	pool.Close()

	// Roll back through 0040, the normalizing rollback under test: its down
	// migration must succeed despite the live paused rows and flip the paused
	// campaign to running. Every migration above 0040 is inert with respect to
	// these paused campaign/item rows — none touches campaigns.state or
	// campaign_items.state, and no paused row holds an account_id, a runner
	// kind, or a stage state that any of them governs — so rolling through
	// them leaves the seeded rows untouched. downThrough names 0040 and lands
	// the schema on version 39, so migrations added above 0040 need no edit here.
	downThrough(t, url, "0040")

	pool, err = postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("re-Connect: %v", err)
	}
	defer pool.Close()

	// The paused campaign was normalized to running (not dropped — 0040 is an
	// ALTER, so 0039's table survives the one-step down).
	var campaignState string
	if err := pool.QueryRow(context.Background(),
		`SELECT state FROM campaigns WHERE id = $1`, campaignID,
	).Scan(&campaignState); err != nil {
		t.Fatalf("read campaign state after MigrateDown: %v", err)
	}
	if campaignState != "running" {
		t.Errorf("campaign state after MigrateDown = %q, want running (paused normalized)", campaignState)
	}
}

// TestMigration0053_BackfillsParkedLocalStages is the #1912 backfill
// round-trip guard (plan failure-mode (f)). It seeds three 'dispatched' stage
// rows under the pre-0053 (narrow) CHECK, re-applies 0053's up migration, and
// asserts ONLY the parked-local row (dispatched + started_at NULL + on a
// non-terminal local run) flips to 'awaiting_host_dispatch' — a github_actions
// row and a re-opened row carrying a prior attempt's started_at both stay
// 'dispatched' (the deliberately-conservative skip). The down then reverses the
// flip, restoring the exact pre-split row shape. This is a behavioral done-means
// assertion: a comment-only touch of the migration cannot pass it.
func TestMigration0053_BackfillsParkedLocalStages(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Roll back through 0053 so we can seed 'dispatched' rows under the
	// pre-0053 narrow stages_state_check before re-applying the backfill,
	// landing the schema on version 52. Every migration above 0053 is inert
	// with respect to the stage rows this test seeds — none touches
	// stages.state or the runner_kind scoping the backfill reads. downThrough
	// names 0053, so migrations added above it need no edit here.
	downThrough(t, url, "0053")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// A non-terminal local run and a non-terminal github_actions run.
	localRunID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`,
		localRunID,
	); err != nil {
		t.Fatalf("seed local run: %v", err)
	}
	ghRunID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'github_actions')`,
		ghRunID,
	); err != nil {
		t.Fatalf("seed github_actions run: %v", err)
	}

	// Parked-local stage: dispatched + started_at NULL on the non-terminal local
	// run — the backfill flips exactly this one.
	parkedStageID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state, started_at)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched', NULL)`,
		parkedStageID, localRunID,
	); err != nil {
		t.Fatalf("seed parked-local stage: %v", err)
	}
	// github_actions stage: dispatched + started_at NULL — must stay dispatched
	// (the backfill scopes to runner_kind='local').
	ghStageID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state, started_at)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched', NULL)`,
		ghStageID, ghRunID,
	); err != nil {
		t.Fatalf("seed github_actions stage: %v", err)
	}
	// Re-opened local stage: dispatched but carrying a PRIOR attempt's started_at
	// — conservatively SKIPPED (started_at IS NOT NULL), stays dispatched.
	reopenedStageID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state, started_at)
		 VALUES ($1, $2, 1, 'implement', 'agent', 'claude-code', 'dispatched', now())`,
		reopenedStageID, localRunID,
	); err != nil {
		t.Fatalf("seed re-opened local stage: %v", err)
	}
	pool.Close()

	// Re-apply 0053: the CHECK widens and the backfill runs.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0053 backfill): %v", err)
	}

	pool2, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("re-Connect: %v", err)
	}
	defer pool2.Close()

	stageState := func(id uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool2.QueryRow(context.Background(),
			`SELECT state FROM stages WHERE id = $1`, id,
		).Scan(&s); err != nil {
			t.Fatalf("read stage %s state: %v", id, err)
		}
		return s
	}

	if got := stageState(parkedStageID); got != "awaiting_host_dispatch" {
		t.Errorf("parked-local stage state after backfill = %q, want awaiting_host_dispatch", got)
	}
	if got := stageState(ghStageID); got != "dispatched" {
		t.Errorf("github_actions stage state after backfill = %q, want dispatched (untouched)", got)
	}
	if got := stageState(reopenedStageID); got != "dispatched" {
		t.Errorf("re-opened local stage (started_at set) state after backfill = %q, want dispatched (conservatively skipped)", got)
	}

	// Down reverses the backfill: roll back through 0053 and the flipped row
	// returns to dispatched. Every migration above 0053 is inert with respect
	// to these stage rows. downThrough names 0053 and lands the schema on
	// version 52, so migrations added above 0053 need no edit here.
	downThrough(t, url, "0053")
	if got := stageState(parkedStageID); got != "dispatched" {
		t.Errorf("parked-local stage state after down = %q, want dispatched (backfill reversed)", got)
	}
}

// TestMigration0055_BackfillsRunsAccountID is the #1825 backfill round-trip
// guard. 0055's up migration ends with an UPDATE that associates pre-existing
// runs with their account via the installations mapping:
//
//	UPDATE runs SET account_id = i.account_id FROM installations i
//	 WHERE runs.installation_id IS NOT NULL
//	   AND i.installation_ref = runs.installation_id::text;
//
// The schema-shape/provider/rollback assertions in TestMigrateUp/TestMigrateDown
// all pass even if this UPDATE (or its ::text cast) is removed — they never seed
// a run+installation pair, so the backfill silently updates nothing and the
// column-level assertions can't tell. This test seeds the pair BEFORE 0055 (at
// 0054) and asserts the UPDATE actually fires: a run whose installation_id::text
// matches an installation_ref gets that installation's account_id, while a run
// with NULL installation_id stays NULL (the `installation_id IS NOT NULL`
// guard). Removing the UPDATE, dropping the ::text cast, or breaking the join
// makes this FAIL. Follows the partial-migrate + seed + migrate + assert shape
// of TestMigration0053_BackfillsParkedLocalStages, seeding via raw SQL against
// the migrated-to-0054 DB (not the sqlc package).
func TestMigration0055_BackfillsRunsAccountID(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Roll back through 0055 so we can seed a run+installation pair under the
	// pre-0055 schema (accounts + installations exist at 0052;
	// runs.installation_id exists at 0005; runs.account_id does NOT yet
	// exist), landing the schema on version 54. downThrough names 0055, so
	// migrations added above it need no edit here.
	downThrough(t, url, "0055")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// An account and an installation whose installation_ref is the string form of
	// a BIGINT installation id — so installation_id::text = installation_ref joins.
	const installationBigint = int64(987654321)
	accountID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, account_key) VALUES ($1, 'backfill-acct')`,
		accountID,
	); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO installations (id, account_id, installation_ref) VALUES ($1, $2, $3)`,
		uuid.New(), accountID, strconv.FormatInt(installationBigint, 10),
	); err != nil {
		t.Fatalf("seed installation: %v", err)
	}

	// A run whose installation_id (BIGINT) equals the installation's ref — the
	// backfill must associate it with the account.
	matchedRunID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, installation_id)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'github_actions', $2)`,
		matchedRunID, installationBigint,
	); err != nil {
		t.Fatalf("seed run with installation_id: %v", err)
	}
	// A run with NULL installation_id — the `installation_id IS NOT NULL` guard
	// must leave its account_id NULL.
	nullRunID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, installation_id)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local', NULL)`,
		nullRunID,
	); err != nil {
		t.Fatalf("seed run with NULL installation_id: %v", err)
	}
	pool.Close()

	// Re-apply 0055: adds runs.account_id then runs the backfill UPDATE.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0055 backfill): %v", err)
	}

	pool2, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("re-Connect: %v", err)
	}
	defer pool2.Close()

	runAccountID := func(id uuid.UUID) *uuid.UUID {
		t.Helper()
		var acct *uuid.UUID
		if err := pool2.QueryRow(context.Background(),
			`SELECT account_id FROM runs WHERE id = $1`, id,
		).Scan(&acct); err != nil {
			t.Fatalf("read run %s account_id: %v", id, err)
		}
		return acct
	}

	if got := runAccountID(matchedRunID); got == nil {
		t.Error("matched run account_id after backfill = NULL, want the seeded account (backfill UPDATE did not fire)")
	} else if *got != accountID {
		t.Errorf("matched run account_id after backfill = %s, want %s", *got, accountID)
	}
	if got := runAccountID(nullRunID); got != nil {
		t.Errorf("NULL-installation run account_id after backfill = %s, want NULL (installation_id IS NOT NULL guard)", *got)
	}
}

func TestMigrateDown_MalformedURL(t *testing.T) {
	t.Parallel()
	if err := postgres.MigrateDown("not-a-url"); err == nil {
		t.Fatal("expected error on malformed URL")
	}
}

func TestMigrateVersion_MalformedURL(t *testing.T) {
	t.Parallel()
	version, _, err := postgres.MigrateVersion("not-a-url")
	if err == nil {
		t.Fatal("expected error on malformed URL")
	}
	if version != 0 {
		t.Errorf("MigrateVersion on malformed URL returned version %d, want 0", version)
	}
}

// TestMigrateVersion_FreshDatabase pins the migrate.ErrNilVersion mapping that
// downThrough's want-1 post-condition depends on: a database with NO migration
// applied must read as (0, false, nil), NOT as an error. golang-migrate returns
// migrate.ErrNilVersion in that case; a mis-mapped sentinel would make every
// fresh database report an error and would break the version-0 reservation the
// contiguity assertion protects.
func TestMigrateVersion_FreshDatabase(t *testing.T) {
	t.Parallel()
	url := startContainer(t) // deliberately NOT migrated
	version, dirty, err := postgres.MigrateVersion(url)
	if err != nil {
		t.Fatalf("MigrateVersion on a fresh (un-migrated) database: %v — ErrNilVersion must map to (0, false, nil)", err)
	}
	if version != 0 {
		t.Errorf("MigrateVersion on a fresh database returned version %d, want 0", version)
	}
	if dirty {
		t.Errorf("MigrateVersion on a fresh database returned dirty=true, want false")
	}
}

// TestMigrateVersion_VersionQueryError pins the generic error-wrap branch: a
// (*migrate.Migrate).Version() failure that is NOT ErrNilVersion must surface
// wrapped as "migrate version: %w", not swallowed. It seeds the broken state by
// construction — renaming schema_migrations.version so the driver's version
// SELECT fails with a column-not-found error — rather than through the control's
// own path, so the RED lands on the behavioral assertion.
func TestMigrateVersion_VersionQueryError(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`ALTER TABLE schema_migrations RENAME COLUMN version TO version_broken`); err != nil {
		t.Fatalf("break schema_migrations: %v", err)
	}
	pool.Close()

	version, _, err := postgres.MigrateVersion(url)
	if err == nil {
		t.Fatal("MigrateVersion with a broken schema_migrations returned nil error, want the wrapped version-query failure")
	}
	if !strings.Contains(err.Error(), "migrate version:") {
		t.Errorf("MigrateVersion error = %q, want it wrapped with the \"migrate version:\" prefix", err.Error())
	}
	if version != 0 {
		t.Errorf("MigrateVersion on a version-query error returned version %d, want 0", version)
	}
}

// highestEmbeddedMigration derives the tip migration number from the embedded
// filesystem rather than hard-coding it, so this test does not reintroduce the
// tip-counting tax #2815 removes.
func highestEmbeddedMigration(t *testing.T) uint {
	t.Helper()
	var highest uint
	if err := fs.WalkDir(postgres.Migrations(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".up.sql") {
			return nil
		}
		base := path
		if i := strings.IndexByte(base, '_'); i >= 0 {
			base = base[:i]
		}
		n, perr := strconv.ParseUint(base, 10, 64)
		if perr != nil {
			return nil
		}
		if uint(n) > highest {
			highest = uint(n)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk migrations: %v", err)
	}
	if highest == 0 {
		t.Fatal("no numbered .up.sql migrations found")
	}
	return highest
}

// TestDownThrough_ReachesNamedTarget is the behavioral pin on downThrough
// (#2815): the change's own correctness is NOT enforced by compilation — a
// helper that stops one step short still compiles and leaves the schema
// "somewhere below the tip". This test drives downThrough to a NAMED target
// (0063, the OAuth AS storage tables) and asserts, in the body and
// independently of the helper's internal post-condition, that it landed EXACTLY
// on target-1: the four 0063 tables are gone (the target was reverted) AND
// 0062's merge-verdict index is STILL present (the migration immediately below
// the target survived — the helper stopped where it was told, not merely
// somewhere below the tip). The one-below assertion is what makes this
// discriminating rather than a "we rolled back a lot" test, and it is the RED
// site for both counterfactual mutations in the plan.
func TestDownThrough_ReachesNamedTarget(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	oauthTables := []string{
		"oauth_clients",
		"oauth_authorization_codes",
		"oauth_access_tokens",
		"oauth_refresh_tokens",
	}
	const mergeVerdictIndex = "audit_entries_merge_verdict_recorded_once_idx"

	tableCount := func(tbl string) int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, tbl).Scan(&n); err != nil {
			t.Fatalf("query %s table: %v", tbl, err)
		}
		return n
	}
	indexCount := func(name string) int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes WHERE tablename = 'audit_entries' AND indexname = $1`, name).Scan(&n); err != nil {
			t.Fatalf("query index %s: %v", name, err)
		}
		return n
	}

	// Pre-state: MigrateVersion reports a clean tip derived from the embedded
	// migration set (never a hard-coded 76), and the 0063 tables + 0062 index
	// are present.
	tip := highestEmbeddedMigration(t)
	version, dirty, err := postgres.MigrateVersion(url)
	if err != nil {
		t.Fatalf("MigrateVersion after MigrateUp: %v", err)
	}
	if dirty {
		t.Errorf("MigrateVersion reports dirty=true after a clean MigrateUp, want false")
	}
	if version != tip {
		t.Errorf("MigrateVersion after MigrateUp = %d, want %d (the highest embedded migration)", version, tip)
	}
	for _, tbl := range oauthTables {
		if n := tableCount(tbl); n != 1 {
			t.Errorf("%s table count before downThrough = %d, want 1 (0063 applied)", tbl, n)
		}
	}
	if n := indexCount(mergeVerdictIndex); n != 1 {
		t.Errorf("%s count before downThrough = %d, want 1 (0062 applied)", mergeVerdictIndex, n)
	}

	// Roll back through 0063.
	downThrough(t, url, "0063")

	// Post-state, asserted independently of the helper's own post-condition.
	version, _, err = postgres.MigrateVersion(url)
	if err != nil {
		t.Fatalf("MigrateVersion after downThrough: %v", err)
	}
	if version != 62 {
		t.Errorf("MigrateVersion after downThrough(0063) = %d, want 62 (landed on target-1)", version)
	}
	for _, tbl := range oauthTables {
		if n := tableCount(tbl); n != 0 {
			t.Errorf("%s table count after downThrough(0063) = %d, want 0 (the named target was reverted)", tbl, n)
		}
	}
	// The migration immediately BELOW the target survives — this is the
	// discriminating assertion: the helper stopped exactly on target-1, not
	// merely somewhere below the tip.
	if n := indexCount(mergeVerdictIndex); n != 1 {
		t.Errorf("%s count after downThrough(0063) = %d, want 1 (0062, one below the target, must survive)", mergeVerdictIndex, n)
	}
}

// Compare committed results of two independent installation paths. Keep the
// raw reference alive while advancing it by up migrations only.
func TestMigrationFixtureParity(t *testing.T) {
	ref := startContainer(t)
	tip := highestEmbeddedMigration(t)
	_, beforeGrants := grantBoundary(t)
	var live string
	var comparisons []fixtureComparison
	for _, version := range []uint{135, 136, beforeGrants, tip} {
		t.Logf("%04d reference installation (up)", version)
		var clone string
		direction := "rewind"
		if version == tip {
			if err := postgres.MigrateUp(ref); err != nil {
				t.Fatalf("%04d reference installation failed: %v", version, err)
			}
			direction = "tip clone"
			live = pgtest.NewURL(t)
			clone = live
		} else {
			historicalPrefix(t, ref, fmt.Sprintf("%04d", version))
			clone = progressFixtureURL(t, version)
		}
		up, down := migrationConn(t, ref), migrationConn(t, clone)
		want := fmt.Sprintf("%d/false", version)
		reference, actual := receiptJournal(t, up), receiptJournal(t, down)
		if reference != want {
			t.Fatalf("%04d reference installation failed: journal %q, want %q", version, reference, want)
		}
		if actual != reference {
			t.Fatalf("%04d %s failed: journal %q, want up reference %q", version, direction, actual, reference)
		}
		historicalSchema(t, ref, up, version)
		historicalSchema(t, clone, down, version)
		t.Logf("%04d state after successful %s against up reference", version, direction)
		expected, got := fixtureSnapshot(t, up, version), fixtureSnapshot(t, down, version)
		comparisons = append(comparisons, fixtureComparison{version, direction, expected, got})
		for _, db := range []*pgx.Conn{up, down} {
			if version == 135 {
				if !repositoryValue[bool](t, db, `SELECT to_regclass('public.receipt_expiry_progress') IS NULL
					AND to_regclass('public.receipt_expiry_progress_pkey') IS NULL
					AND to_regtype('public.receipt_expiry_progress') IS NULL
					AND to_regtype('public._receipt_expiry_progress') IS NULL`) {
					t.Error("0135 unexpected progress objects")
				}
			} else {
				receiptSeed(t, db)
				checkProgressPrivate(t, db)
			}
			if version == tip && !repositoryValue[bool](t, db, `SELECT
				to_regclass('public.operator_action_receipts') IS NOT NULL AND
				to_regclass('public.run_terminal_clocks') IS NOT NULL AND
				to_regclass('public.receipt_cutover_observation') IS NOT NULL AND
				to_regprocedure('public.fishhawk_track_run_terminal_clock()') IS NOT NULL AND
				to_regprocedure('public.fishhawk_reject_cutover_observation_change()') IS NOT NULL AND
				to_regprocedure('public.fishhawk_stamp_stage_state_entered_at()') IS NOT NULL AND
				(SELECT count(*)=12 FROM pg_attribute WHERE NOT attisdropped AND (
					(attrelid='public.stages'::regclass AND attname='state_entered_at') OR
					(attrelid='public.api_tokens'::regclass AND attname IN ('forge_host','forge_user_id')) OR
					(attrelid='public.account_members'::regclass AND attname IN
						('forge_host','forge_user_id','revoked_at','retired_member_ref','grant_revision')) OR
					(attrelid='public.sessions'::regclass AND attname IN
						('forge_subject','forge_host','forge_user_id','admitted_grant_id'))))`) {
				t.Errorf("%04d missing later objects", version)
			}
		}
	}
	// Only the independently up-built tip can justify extra dropped slots.
	tipLayout := comparisons[len(comparisons)-1].up
	for _, comparison := range comparisons {
		comparison.check(t, tipLayout)
	}

	sibling := pgtest.NewURL(t)
	repositoryExec(t, migrationConn(t, live), "CREATE TABLE public.fixture_marker(id int)")
	for _, tc := range []struct {
		name, url string
		present   bool
	}{
		{"writer", live, true}, {"existing sibling", sibling, false}, {"new clone", pgtest.NewURL(t), false},
	} {
		if got := repositoryValue[bool](t, migrationConn(t, tc.url), "SELECT to_regclass('public.fixture_marker') IS NOT NULL"); got != tc.present {
			t.Errorf("%s: committed marker present=%t, want %t", tc.name, got, tc.present)
		}
	}
}

// Keep a multiset per logical object. Multiple dependency edges or generated
// triggers with the same identity must not overwrite one another.
type fixtureRows struct {
	values    map[string][]string
	columns   map[string]fixtureColumn
	maxAttnum map[string]int
}

type fixtureColumn struct {
	relation string
	number   int
	dropped  bool
}

type fixtureComparison struct {
	version   uint
	direction string
	up, clone fixtureRows
}

func (s fixtureRows) add(t *testing.T, key string, row any) {
	t.Helper()
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	s.values[key] = append(s.values[key], string(data))
}

func fixtureJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var v T
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (f fixtureComparison) check(t *testing.T, tip fixtureRows) {
	t.Helper()
	differences, retained := f.differences(tip)
	for _, difference := range differences {
		t.Errorf("%s", difference)
	}
	for _, key := range retained {
		t.Logf("%04d rewind retained dropped tip slot %s", f.version, key)
	}
}

// PostgreSQL leaves pg_attribute tombstones on DROP COLUMN. They are inert
// for the progress tests, which compare the same database before and after
// 0136. Require a real tip slot beyond the up-built layout for each extra
// tombstone. All shared slots (including old drops) still compare in full.
func (f fixtureComparison) differences(tip fixtureRows) (mismatches, retained []string) {
	for key, expected := range f.up.values {
		if actual := f.clone.values[key]; !reflect.DeepEqual(expected, actual) {
			mismatches = append(mismatches, fmt.Sprintf("%04d state differs after successful %s: %s expected %v, actual %v", f.version, f.direction, key, expected, actual))
		}
	}
	for key, actual := range f.clone.values {
		if _, ok := f.up.values[key]; ok {
			continue
		}
		col, isColumn := f.clone.columns[key]
		if isColumn {
			top, exists := f.up.maxAttnum[col.relation]
			pos, atTip := tip.columns[fmt.Sprintf("receiptCatalog pg_attribute %s attnum=%d", col.relation, col.number)]
			if f.direction == "rewind" && col.dropped && len(actual) == 1 && exists && col.number > top && atTip && !pos.dropped {
				retained = append(retained, key)
				continue
			}
		}
		mismatches = append(mismatches, fmt.Sprintf("%04d state differs after successful %s: %s expected absent, actual %v", f.version, f.direction, key, actual))
	}
	return mismatches, retained
}

func TestFixtureComparisonDifferences(t *testing.T) {
	const (
		relation      = "public.t"
		sharedKey     = "seed public.t"
		slotKey       = "receiptCatalog pg_attribute public.t attnum=3"
		objectKey     = "receiptCatalog pg_class public.u"
		rewind        = "0135 state differs after successful rewind: "
		changedShared = rewind + sharedKey + " expected [before], actual [after]"
		refusedSlot   = rewind + slotKey + " expected absent, actual [extra]"
	)
	for _, tc := range []struct {
		name, extraKey  string
		change          func(*fixtureComparison, fixtureRows)
		wantDifferences []string
		wantRetained    []string
	}{
		{
			name: "changed-shared",
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.clone.values[sharedKey] = []string{"after"}
			},
			wantDifferences: []string{changedShared},
		},
		{
			name: "missing-shared",
			change: func(f *fixtureComparison, _ fixtureRows) {
				delete(f.clone.values, sharedKey)
			},
			wantDifferences: []string{rewind + sharedKey + " expected [before], actual []"},
		},
		{
			name: "live-column", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.clone.columns[slotKey] = fixtureColumn{relation: relation, number: 3}
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "at-maximum", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.up.maxAttnum[relation] = 3
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "below-maximum", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.up.maxAttnum[relation] = 4
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "missing-tip", extraKey: slotKey,
			change: func(_ *fixtureComparison, tip fixtureRows) {
				delete(tip.columns, slotKey)
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "non-column", extraKey: objectKey,
			wantDifferences: []string{rewind + objectKey + " expected absent, actual [extra]"},
		},
		{
			name: "tip-clone", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.direction = "tip clone"
			},
			wantDifferences: []string{"0135 state differs after successful tip clone: " + slotKey + " expected absent, actual [extra]"},
		},
		{
			name: "dropped-tip", extraKey: slotKey,
			change: func(_ *fixtureComparison, tip fixtureRows) {
				tip.columns[slotKey] = fixtureColumn{relation: relation, number: 3, dropped: true}
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "unknown-relation", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				delete(f.up.maxAttnum, relation)
			},
			wantDifferences: []string{refusedSlot},
		},
		{
			name: "duplicate-slot", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.clone.values[slotKey] = []string{"extra", "extra"}
			},
			wantDifferences: []string{rewind + slotKey + " expected absent, actual [extra extra]"},
		},
		{
			name: "allowed-rewind", extraKey: slotKey,
			wantRetained: []string{slotKey},
		},
		{
			name: "changed-shared-and-extra", extraKey: slotKey,
			change: func(f *fixtureComparison, _ fixtureRows) {
				f.clone.values[sharedKey] = []string{"after"}
				f.clone.columns[slotKey] = fixtureColumn{relation: relation, number: 3}
			},
			wantDifferences: []string{refusedSlot, changedShared},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixtureComparison{
				version:   135,
				direction: "rewind",
				up: fixtureRows{
					values:    map[string][]string{sharedKey: {"before"}},
					maxAttnum: map[string]int{relation: 2},
				},
				clone: fixtureRows{
					values:  map[string][]string{sharedKey: {"before"}},
					columns: make(map[string]fixtureColumn),
				},
			}
			tip := fixtureRows{columns: map[string]fixtureColumn{
				slotKey: {relation: relation, number: 3},
			}}
			if tc.extraKey != "" {
				f.clone.values[tc.extraKey] = []string{"extra"}
			}
			if tc.extraKey == slotKey {
				f.clone.columns[slotKey] = fixtureColumn{relation: relation, number: 3, dropped: true}
			}
			if tc.change != nil {
				tc.change(&f, tip)
			}
			differences, retained := f.differences(tip)
			sort.Strings(differences)
			if !slices.Equal(differences, tc.wantDifferences) {
				t.Errorf("differences = %q, want %q", differences, tc.wantDifferences)
			}
			if !slices.Equal(retained, tc.wantRetained) {
				t.Errorf("retained keys = %q, want %q", retained, tc.wantRetained)
			}
		})
	}
}

// Resolve catalog addresses in their own database. Include both endpoints
// of every edge touching the public schema, including automatic/internal
// dependencies, rewrite rules and the owning table's TOAST heap and indexes.
const fixtureIdentities = `WITH relations AS (
	SELECT oid,format('public.%I',relname) AS name FROM pg_class WHERE relnamespace='public'::regnamespace
), toast AS (
	SELECT c.reltoastrelid AS oid,'TOAST of '||r.name AS name FROM relations r JOIN pg_class c USING(oid)
	WHERE c.reltoastrelid<>0
), objects(class,id,name) AS (
	SELECT 'pg_class'::regclass,oid,name FROM relations
	UNION ALL SELECT 'pg_class'::regclass,oid,name FROM toast
	UNION ALL SELECT 'pg_class'::regclass,indexrelid,'index of '||name FROM toast JOIN pg_index ON indrelid=oid
	UNION ALL SELECT 'pg_namespace'::regclass,oid,nspname FROM pg_namespace WHERE nspname='public'
	UNION ALL SELECT 'pg_type'::regclass,oid,format('public.%I',typname) FROM pg_type WHERE typnamespace='public'::regnamespace
	UNION ALL SELECT 'pg_proc'::regclass,oid,(pg_identify_object('pg_proc'::regclass,oid,0)).identity FROM pg_proc WHERE pronamespace='public'::regnamespace
	UNION ALL SELECT 'pg_constraint'::regclass,oid,(pg_identify_object('pg_constraint'::regclass,oid,0)).identity FROM pg_constraint WHERE connamespace='public'::regnamespace
	UNION ALL SELECT 'pg_attrdef'::regclass,a.oid,name||'.'||adnum FROM pg_attrdef a JOIN relations r ON r.oid=adrelid
	UNION ALL SELECT 'pg_policy'::regclass,p.oid,name||'.'||polname FROM pg_policy p JOIN relations r ON r.oid=polrelid
	UNION ALL SELECT 'pg_rewrite'::regclass,w.oid,name||'.'||rulename FROM pg_rewrite w JOIN relations r ON r.oid=ev_class
	UNION ALL SELECT 'pg_trigger'::regclass,t.oid,name||'.'||CASE WHEN tgisinternal THEN
		regexp_replace(tgname,'_[0-9]+$','')||':'||tgfoid::regprocedure||':'||
		(pg_identify_object('pg_constraint'::regclass,tgconstraint,0)).identity ELSE tgname END
	FROM pg_trigger t JOIN relations r ON r.oid=tgrelid
), edges AS (
	SELECT d.* FROM pg_depend d WHERE (classid,objid) IN (SELECT class,id FROM objects)
	OR (refclassid,refobjid) IN (SELECT class,id FROM objects)
), names AS (
	SELECT * FROM objects
	UNION ALL SELECT 'pg_am'::regclass,oid,amname FROM pg_am
	UNION ALL SELECT 'pg_language'::regclass,oid,lanname FROM pg_language
	UNION ALL SELECT 'pg_collation'::regclass,oid,(pg_identify_object('pg_collation'::regclass,oid,0)).identity FROM pg_collation
	WHERE oid IN (SELECT attcollation FROM pg_attribute JOIN relations r ON attrelid=r.oid)
		OR oid IN (SELECT typcollation FROM pg_type WHERE typnamespace='public'::regnamespace)
	UNION ALL SELECT 'pg_opclass'::regclass,oid,(pg_identify_object('pg_opclass'::regclass,oid,0)).identity FROM pg_opclass
	UNION ALL SELECT 'pg_authid'::regclass,oid,rolname FROM pg_roles
	UNION ALL SELECT 'pg_namespace'::regclass,oid,nspname FROM pg_namespace WHERE nspname<>'public'
	UNION ALL SELECT 'pg_type'::regclass,oid,'pg_catalog.'||typname FROM pg_type WHERE typnamespace='pg_catalog'::regnamespace
	UNION ALL SELECT 'pg_proc'::regclass,oid,(pg_identify_object('pg_proc'::regclass,oid,0)).identity FROM pg_proc
		WHERE pronamespace='pg_catalog'::regnamespace AND oid IN (SELECT tgfoid FROM pg_trigger)
	UNION ALL SELECT class,id,(pg_identify_object(class,id,0)).identity FROM (
		SELECT classid AS class,objid AS id FROM edges UNION SELECT refclassid,refobjid FROM edges
		EXCEPT SELECT class,id FROM objects) external
), definitions AS (
	SELECT 'pg_attrdef/'||a.oid AS key, pg_get_expr(adbin,adrelid) AS def FROM pg_attrdef a JOIN relations r ON r.oid=adrelid
	UNION ALL SELECT 'pg_index/'||indexrelid,pg_get_indexdef(indexrelid) FROM pg_index JOIN relations r ON r.oid=indrelid
	UNION ALL SELECT 'pg_constraint/'||oid,pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace='public'::regnamespace
	UNION ALL SELECT 'pg_trigger/'||t.oid,pg_get_triggerdef(t.oid) FROM pg_trigger t JOIN relations r ON r.oid=tgrelid WHERE tgqual IS NOT NULL
	UNION ALL SELECT 'pg_proc/'||oid,pg_get_functiondef(oid) FROM pg_proc WHERE pronamespace='public'::regnamespace
	UNION ALL SELECT 'pg_policy/'||p.oid,jsonb_build_array(pg_get_expr(polqual,polrelid),pg_get_expr(polwithcheck,polrelid))::text
	FROM pg_policy p JOIN relations r ON r.oid=polrelid
)
SELECT jsonb_build_object(
	'names',(SELECT jsonb_object_agg(class::regclass::text||'/'||id,name) FROM names),
	'definitions',(SELECT jsonb_object_agg(key,def) FROM definitions),
	'edges',(SELECT jsonb_agg(e) FROM edges e),
	'classes',(SELECT jsonb_object_agg(oid,relname) FROM pg_class WHERE relnamespace='pg_catalog'::regnamespace))`

type fixtureCatalog struct {
	Names, Definitions, Classes map[string]string
	Edges                       json.RawMessage
}

func TestFixtureCatalogLargeOIDs(t *testing.T) {
	var c fixtureCatalog
	if err := json.Unmarshal([]byte(`{
		"names":{"pg_class/1000000":"public.t","pg_type/4000000000":"public.u"},
		"classes":{"1259":"pg_class","1247":"pg_type"},
		"edges":[{"classid":1259,"objid":1000000,"objsubid":3,"refclassid":1247,"refobjid":4000000000,"refobjsubid":4,"deptype":"n"}]
	}`), &c); err != nil {
		t.Fatal(err)
	}
	s := fixtureRows{values: make(map[string][]string)}
	c.dependencies(t, s, "pg_depend", c.Edges)
	want := map[string][]string{
		"pg_depend pg_class public.t -> pg_type public.u": {
			`{"classid":"pg_class","deptype":"n","objid":"public.t","objsubid":3,"refclassid":"pg_type","refobjid":"public.u","refobjsubid":4}`,
		},
	}
	if !reflect.DeepEqual(s.values, want) {
		t.Errorf("dependencies = %v, want %v", s.values, want)
	}
}

func (c fixtureCatalog) name(t *testing.T, class string, id any) string {
	t.Helper()
	key := fmt.Sprint(class, "/", id)
	if name := c.Names[key]; name != "" {
		return name
	}
	t.Fatalf("unresolved fixture address %s", key)
	return ""
}

func (c fixtureCatalog) dependencies(t *testing.T, s fixtureRows, section string, raw json.RawMessage) {
	for _, d := range fixtureJSON[[]map[string]any](t, string(raw)) {
		for _, prefix := range []string{"", "ref"} {
			class := c.Classes[fmt.Sprint(d[prefix+"classid"])]
			d[prefix+"classid"] = class
			d[prefix+"objid"] = c.name(t, class, d[prefix+"objid"])
		}
		s.add(t, fmt.Sprintf("%s %s %s -> %s %s", section, d["classid"], d["objid"], d["refclassid"], d["refobjid"]), d)
	}
}

// Decode only known catalog fields. In particular never substitute numeric
// strings in user data or compare storage-specific pg_node_tree strings.
func (c fixtureCatalog) catalog(t *testing.T, s fixtureRows, section, raw string) {
	t.Helper()
	groups := fixtureJSON[[]json.RawMessage](t, raw)
	for _, row := range fixtureJSON[[][]any](t, string(groups[0])) {
		row[0] = c.name(t, "pg_class", row[0])
		row[3] = c.name(t, "pg_authid", row[3])
		if fmt.Sprint(row[5]) != "0" {
			row[5] = c.name(t, "pg_am", row[5])
		}
		s.add(t, section+" pg_class "+row[0].(string), row)
	}
	for i, class := range []string{"pg_type", "pg_attribute", "pg_attrdef", "pg_index", "pg_constraint", "pg_views", "pg_proc", "pg_trigger", "pg_policy"} {
		for _, r := range fixtureJSON[[]map[string]any](t, string(groups[i+1])) {
			id := r["oid"]
			if class == "pg_index" {
				id = r["indexrelid"]
			}
			def := c.Definitions[fmt.Sprint(class, "/", id)]
			for _, field := range []string{"adbin", "indexprs", "indpred", "conbin", "tgqual", "proargdefaults", "prosqlbody", "polqual", "polwithcheck"} {
				if r[field] != nil {
					if def == "" {
						t.Fatalf("%s %v: missing definition for %s", class, id, field)
					}
					r[field] = def
				}
			}
			for target, fields := range map[string][]string{
				"pg_class":      {"typrelid", "attrelid", "adrelid", "indexrelid", "indrelid", "conrelid", "conindid", "confrelid", "tgrelid", "tgconstrrelid", "tgconstrindid", "polrelid"},
				"pg_type":       {"typelem", "typarray", "typbasetype", "atttypid", "contypid", "prorettype", "provariadic"},
				"pg_proc":       {"tgfoid"},
				"pg_language":   {"prolang"},
				"pg_collation":  {"attcollation", "typcollation"},
				"pg_namespace":  {"typnamespace", "connamespace", "pronamespace"},
				"pg_authid":     {"typowner", "proowner"},
				"pg_constraint": {"conparentid", "tgconstraint"},
				"pg_trigger":    {"tgparentid"},
			} {
				for _, field := range fields {
					if value := r[field]; value != nil && fmt.Sprint(value) != "0" {
						r[field] = c.name(t, target, value)
					}
				}
			}
			for field, target := range map[string]string{"proargtypes": "pg_type", "indclass": "pg_opclass", "indcollation": "pg_collation"} {
				if args, ok := r[field].(string); ok {
					ids := strings.Fields(args)
					for j, n := range ids {
						if n != "0" {
							ids[j] = c.name(t, target, n)
						}
					}
					r[field] = ids
				}
			}
			for field, target := range map[string]string{"polroles": "pg_authid", "proallargtypes": "pg_type"} {
				if ids, ok := r[field].([]any); ok {
					for j, n := range ids {
						if fmt.Sprint(n) != "0" {
							ids[j] = c.name(t, target, n)
						}
					}
				}
			}
			var key string
			switch class {
			case "pg_attribute":
				rel := r["attrelid"].(string)
				n, err := strconv.Atoi(r["attnum"].(json.Number).String())
				if err != nil {
					t.Fatal(err)
				}
				key = fmt.Sprintf("%s attnum=%d", rel, n)
				s.columns[section+" pg_attribute "+key] = fixtureColumn{rel, n, r["attisdropped"].(bool)}
				s.maxAttnum[rel] = max(s.maxAttnum[rel], n)
				// PG16.16 stores a local composite attribute version in attoptions.
				// No composite datum crosses databases. Preserve its presence and all
				// other options, mapping only the version to its logical column.
				if opts, ok := r["attoptions"].([]any); ok {
					for i, opt := range opts {
						if v, ok := strings.CutPrefix(opt.(string), "pg_attver="); ok {
							if _, err := strconv.ParseUint(v, 10, 64); err != nil {
								t.Fatalf("%s: invalid pg_attver: %v", key, err)
							}
							opts[i] = "pg_attver=" + key
						}
					}
				}
			case "pg_index":
				key = r["indexrelid"].(string)
			case "pg_views":
				key = fmt.Sprint(r["schemaname"], ".", r["viewname"])
			default:
				key = c.name(t, class, id)
				r["oid"] = key
				if r["tgisinternal"] == true {
					r["tgname"] = key
				}
			}
			s.add(t, section+" "+class+" "+key, r)
		}
	}
}

func fixtureSnapshot(t *testing.T, db *pgx.Conn, version uint) fixtureRows {
	t.Helper()
	s := fixtureRows{
		values:    make(map[string][]string),
		columns:   make(map[string]fixtureColumn),
		maxAttnum: make(map[string]int),
	}
	c := repositoryValue[fixtureCatalog](t, db, fixtureIdentities)
	c.dependencies(t, s, "pg_depend", c.Edges)
	catalog, legacy := receiptCatalog(t, db, false), receiptLegacyRows(t, db)
	reversal, progress := reversalSnapshot(t, db), readProgressState(t, db)
	// The embedded snapshots must be byte-identical to the direct reads in
	// this same database. Normalize their common contents only once.
	if reversal.catalog != catalog || progress.catalog != catalog || reversal.legacy != legacy || progress.legacy != legacy {
		t.Errorf("%04d reversalSnapshot/readProgressState embedded catalog or legacy rows differ from direct reads", version)
	}
	c.catalog(t, s, "receiptCatalog", catalog)
	if version == 136 {
		c.catalog(t, s, "omitProgress", receiptCatalog(t, db, true))
	}
	for i, rows := range fixtureJSON[[][][]any](t, legacy) {
		for _, row := range rows {
			row[0] = nil // tuple xmin
		}
		s.add(t, fmt.Sprintf("receiptLegacyRows[%d]", i), rows)
	}
	for i, group := range fixtureJSON[[]any](t, planDefectLegacySnapshot(t, db, false)) {
		if i == 1 || i == 2 { // trigger and constraint definitions ordered by OID
			if defs, ok := group.([]any); ok {
				sort.Slice(defs, func(i, j int) bool { return defs[i].(string) < defs[j].(string) })
			}
		}
		s.add(t, fmt.Sprintf("planDefectLegacySnapshot[%d]", i), group)
	}
	if reversal.edges != "" {
		c.dependencies(t, s, "reversalSnapshot.edges", json.RawMessage(reversal.edges))
	}
	if reversal.rows == "absent" {
		s.add(t, "reversalSnapshot.rows", "absent")
	} else {
		rows := fixtureJSON[[][]any](t, reversal.rows)
		for _, row := range rows {
			row[0] = nil // tuple xmin
		}
		s.add(t, "reversalSnapshot.rows", rows)
	}
	if progress.progress == "absent" {
		s.add(t, "readProgressState.progress", "absent")
	} else {
		state := fixtureJSON[[]any](t, progress.progress)
		state[0] = c.name(t, "pg_class", state[0])
		if rows, ok := state[3].([]any); ok {
			for _, row := range rows {
				row.([]any)[0] = nil // tuple xmin
			}
		}
		s.add(t, "readProgressState.progress", state)
	}
	defaults := fixtureJSON[[]map[string]any](t, progress.defaults)
	s.add(t, "readProgressState.pg_default_acl count", len(defaults))
	for _, d := range defaults {
		delete(d, "oid")
		d["defaclrole"] = c.name(t, "pg_authid", d["defaclrole"])
		if fmt.Sprint(d["defaclnamespace"]) == "0" {
			d["defaclnamespace"] = "global"
		} else {
			d["defaclnamespace"] = "schema " + c.name(t, "pg_namespace", d["defaclnamespace"])
		}
		s.add(t, fmt.Sprintf("readProgressState.pg_default_acl %s %s %s", d["defaclrole"], d["defaclnamespace"], d["defaclobjtype"]), d)
	}
	// Compare seed contents independently of tuple layout or insertion order.
	// Seed rows must be identical across installations. Values generated by
	// now() or gen_random_uuid() can differ between independently built fixtures.
	for _, table := range repositoryValue[[]string](t, db, `SELECT array_agg(relname ORDER BY relname)
			FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind='r'`) {
		name := pgx.Identifier{"public", table}.Sanitize()
		s.add(t, "seed "+name, repositoryValue[string](t, db,
			"SELECT coalesce(jsonb_agg(to_jsonb(x) ORDER BY to_jsonb(x))::text,'[]') FROM "+name+" x"))
	}
	s.add(t, "sequences", repositoryValue[string](t, db, `SELECT coalesce(jsonb_agg(s ORDER BY sequencename)::text,'[]')
			FROM pg_sequences s WHERE schemaname='public'`))
	for _, rows := range s.values {
		sort.Strings(rows)
	}
	return s
}

// TestMigrateDown_CampaignQueuePositionAndGroomingSourceReversal pins 0074
// (E54.6 / #2238) in BOTH directions: campaign_items.queue_position and
// campaigns.grooming_source EXIST after MigrateUp and are GONE after exactly
// one MigrateDown, with both tables surviving (0074 is a pair of ALTERs, not a
// drop). Without this the down-migration is shipped untested — every other
// rollback ladder in this file merely STEPS OVER 0074 to reach its own target,
// which proves the down file runs but asserts nothing about what it reverted.
//
// It also asserts the column DEFAULTS the additive migration promises, because
// those are what make 0074 safe on a populated table: queue_position is NOT
// NULL DEFAULT 0 (so every pre-0074 row keeps its exact prior (created_at, id)
// order through the retained tiebreak) and grooming_source is NULLABLE (so a
// campaign not built from a grooming order carries no provenance at all).
func TestMigrateDown_CampaignQueuePositionAndGroomingSourceReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	// column reports (count, is_nullable, column_default) so the assertions can
	// distinguish "present" from "present with the right additive shape".
	column := func(table, col string) (int, string, string) {
		var n int
		var nullable, def *string
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*), max(is_nullable), max(column_default) FROM information_schema.columns
			  WHERE table_name = $1 AND column_name = $2`, table, col).Scan(&n, &nullable, &def); err != nil {
			t.Fatalf("query %s.%s: %v", table, col, err)
		}
		var nullableStr, defStr string
		if nullable != nil {
			nullableStr = *nullable
		}
		if def != nil {
			defStr = *def
		}
		return n, nullableStr, defStr
	}

	n, nullable, def := column("campaign_items", "queue_position")
	if n != 1 {
		t.Errorf("campaign_items.queue_position count after MigrateUp = %d, want 1 (0074 added it)", n)
	}
	if nullable != "NO" {
		t.Errorf("campaign_items.queue_position is_nullable = %q, want NO (the queue order is never absent)", nullable)
	}
	if !strings.Contains(def, "0") {
		t.Errorf("campaign_items.queue_position default = %q, want a 0 default so every pre-0074 row keeps its prior order", def)
	}

	n, nullable, _ = column("campaigns", "grooming_source")
	if n != 1 {
		t.Errorf("campaigns.grooming_source count after MigrateUp = %d, want 1 (0074 added it)", n)
	}
	if nullable != "YES" {
		t.Errorf("campaigns.grooming_source is_nullable = %q, want YES (NULL = not created from a grooming order)", nullable)
	}

	// Roll back through 0074, the reversal under test: one step drops both
	// columns. downThrough names 0074 and lands the schema on version 73, so
	// migrations added above 0074 need no edit here.
	downThrough(t, url, "0074")

	if n, _, _ := column("campaign_items", "queue_position"); n != 0 {
		t.Errorf("campaign_items.queue_position count after MigrateDown = %d, want 0 (0074 reverted)", n)
	}
	if n, _, _ := column("campaigns", "grooming_source"); n != 0 {
		t.Errorf("campaigns.grooming_source count after MigrateDown = %d, want 0 (0074 reverted)", n)
	}
	// The rollback is a pair of ALTERs, not drops — both tables survive.
	for _, table := range []string{"campaign_items", "campaigns"} {
		var got int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, table).Scan(&got); err != nil {
			t.Fatalf("query %s table: %v", table, err)
		}
		if got != 1 {
			t.Errorf("%q table count after MigrateDown = %d, want 1 (0074 is an ALTER)", table, got)
		}
	}
}

// TestMigrateDown_CampaignItemsResolvedByReversal pins 0085 (E72.24 / #3563) in
// BOTH directions: campaign_items.resolved_by and its CHECK constraint EXIST
// after MigrateUp and are GONE after exactly one MigrateDown, with the table and
// 0074's queue_position surviving (0085 is an ALTER, not a drop).
//
// It also asserts the additive shape the migration promises (NOT NULL with a ”
// DEFAULT, so every pre-0085 row reads as "no recorded resolution provenance"
// and stays Restartable exactly as today) AND that the CHECK is genuinely
// enforced — an out-of-set marker is REFUSED at write time rather than silently
// persisting a value campaign.NextEligible cannot interpret. That refusal is the
// fail-closed control; deleting the CHECK from the up-migration makes the
// 'bogus' insert succeed and this test go RED.
//
// Modelled on TestMigrateDown_CampaignQueuePositionAndGroomingSourceReversal.
func TestMigrateDown_CampaignItemsResolvedByReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columnShape := func(table, col string) (int, string, string) {
		var n int
		var nullable, def *string
		if err := pool.QueryRow(ctx,
			`SELECT count(*), max(is_nullable), max(column_default) FROM information_schema.columns
			  WHERE table_name = $1 AND column_name = $2`, table, col).Scan(&n, &nullable, &def); err != nil {
			t.Fatalf("query %s.%s: %v", table, col, err)
		}
		var nullableStr, defStr string
		if nullable != nil {
			nullableStr = *nullable
		}
		if def != nil {
			defStr = *def
		}
		return n, nullableStr, defStr
	}
	constraintCount := func(name string) int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_constraint WHERE conname = $1`, name).Scan(&n); err != nil {
			t.Fatalf("query constraint %s: %v", name, err)
		}
		return n
	}

	n, nullable, def := columnShape("campaign_items", "resolved_by")
	if n != 1 {
		t.Errorf("campaign_items.resolved_by count after MigrateUp = %d, want 1 (0085 added it)", n)
	}
	if nullable != "NO" {
		t.Errorf("campaign_items.resolved_by is_nullable = %q, want NO (the marker is never absent)", nullable)
	}
	if !strings.Contains(def, "''") {
		t.Errorf("campaign_items.resolved_by default = %q, want an empty-string default so every pre-0085 row behaves as today", def)
	}
	if got := constraintCount("campaign_items_resolved_by_check"); got != 1 {
		t.Errorf("campaign_items_resolved_by_check count after MigrateUp = %d, want 1", got)
	}

	// Seed the rows the CHECK is asserted against. A campaign row first (the
	// item's FK target).
	campaignID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'kuhlman-labs/fishhawk', 'issue:1439', 'pending')`,
		campaignID); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	// An in-set marker is ACCEPTED and reads back verbatim.
	okID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state, resolved_by) VALUES ($1, $2, 'issue:1', 'cancelled', 'issue_closed')`,
		okID, campaignID); err != nil {
		t.Fatalf("insert resolved_by='issue_closed': %v (the CHECK must admit the in-set value)", err)
	}
	var readBack string
	if err := pool.QueryRow(ctx, `SELECT resolved_by FROM campaign_items WHERE id = $1`, okID).Scan(&readBack); err != nil {
		t.Fatalf("read back resolved_by: %v", err)
	}
	if readBack != "issue_closed" {
		t.Errorf("resolved_by read back = %q, want issue_closed", readBack)
	}
	// An OUT-OF-SET marker is REFUSED by the CHECK — the fail-closed control.
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, state, resolved_by) VALUES ($1, $2, 'issue:2', 'cancelled', 'bogus')`,
		uuid.New(), campaignID); err == nil {
		t.Error("insert resolved_by='bogus' succeeded, want the migration-0085 CHECK to REFUSE an out-of-set marker")
	} else if !strings.Contains(err.Error(), "campaign_items_resolved_by_check") {
		t.Errorf("insert resolved_by='bogus' err = %v, want a campaign_items_resolved_by_check violation", err)
	}

	// Roll back through 0085, the reversal under test. downThrough names 0085 and
	// lands the schema on version 84, so migrations added above it need no edit.
	downThrough(t, url, "0085")

	if got, _, _ := postgres.MigrateVersion(url); got != 84 {
		t.Errorf("MigrateVersion after reverting 0085 = %d, want 84", got)
	}
	if n, _, _ := columnShape("campaign_items", "resolved_by"); n != 0 {
		t.Errorf("campaign_items.resolved_by count after MigrateDown = %d, want 0 (0085 reverted)", n)
	}
	// The CHECK is dropped WITH the column — no orphaned constraint survives.
	if got := constraintCount("campaign_items_resolved_by_check"); got != 0 {
		t.Errorf("campaign_items_resolved_by_check count after MigrateDown = %d, want 0 (dropped with the column)", got)
	}
	// The rollback is an ALTER, not a drop: the table and 0074's queue_position
	// both survive.
	var tables int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaign_items'`).Scan(&tables); err != nil {
		t.Fatalf("query campaign_items table: %v", err)
	}
	if tables != 1 {
		t.Errorf("campaign_items table count after MigrateDown = %d, want 1 (0085 is an ALTER)", tables)
	}
	if n, _, _ := columnShape("campaign_items", "queue_position"); n != 1 {
		t.Errorf("campaign_items.queue_position count after reverting 0085 = %d, want 1 (0074 untouched)", n)
	}
}

// --- Committed-state migration-failure tests (E62.2 / #2301) ---------------
//
// These drive the REAL migration path (postgres.MigrateUpFS) against a
// SYNTHETIC migration set, so the failure they characterise is deliberate and
// reproducible rather than dependent on a broken committed migration. They use
// startContainer above — the AGENTS.md-recorded exemption to the shared pgtest
// container — because they need a RAW, un-migrated database: pgtest.NewURL
// hands back a database the committed migrations have already been applied to,
// against which a synthetic version-1 migration set is meaningless.

// partialMigrationFS is the deciding fixture: migration 1 is valid and applies
// cleanly; migration 2 PARTIALLY executes — its first statement is valid DDL
// that would create a table, its second is invalid SQL. That distinction is the
// point. "The migration was marked dirty and the next run refused" is a weaker
// invariant than the one the deploy docs claim, because a migration can be
// marked dirty having LEFT DDL BEHIND. What is asserted below is the SCHEMA
// STATE after the failure returns.
func partialMigrationFS() fstest.MapFS {
	return fstest.MapFS{
		"1_baseline.up.sql":   {Data: []byte("CREATE TABLE bc3_baseline (id integer PRIMARY KEY);")},
		"1_baseline.down.sql": {Data: []byte("DROP TABLE IF EXISTS bc3_baseline;")},
		// Statement 1 succeeds, statement 2 is a syntax error.
		"2_partial.up.sql": {Data: []byte(
			"CREATE TABLE bc3_partial (id integer PRIMARY KEY);\n" +
				"CREATE TABLE bc3_never (id integer NOT A VALID COLUMN DEFINITION);\n")},
		"2_partial.down.sql": {Data: []byte("DROP TABLE IF EXISTS bc3_partial; DROP TABLE IF EXISTS bc3_never;")},
	}
}

func tableExists(t *testing.T, url, table string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, table,
	).Scan(&n); err != nil {
		t.Fatalf("query table %q: %v", table, err)
	}
	return n > 0
}

// TestMigrateUp_PartialMigrationLeavesNoSchemaBehind asserts the invariant the
// deploy docs actually claim — no half-migrated schema — by reading COMMITTED
// STATE after the call returns, not by matching an error string. A control that
// fires and is then rolled back returns a byte-identical error, so error
// identity could not discriminate here.
func TestMigrateUp_PartialMigrationLeavesNoSchemaBehind(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	mfs := partialMigrationFS()

	err := postgres.MigrateUpFS(mfs, url)
	if err == nil {
		t.Fatal("expected MigrateUpFS to fail on the invalid second migration")
	}

	// Migration 1 committed: its object IS present. This is the discriminating
	// half — without it, "bc3_partial absent" would also be satisfied by a
	// migration path that applied nothing at all.
	if !tableExists(t, url, "bc3_baseline") {
		t.Error("migration 1's table bc3_baseline is absent; the failure was not scoped to migration 2")
	}
	// Migration 2 PARTIALLY executed. The object its FIRST statement created
	// must not survive the failure of its second.
	if tableExists(t, url, "bc3_partial") {
		t.Error("migration 2's first statement left table bc3_partial behind after the migration failed: " +
			"the schema IS half-migrated, contradicting the no-half-migrated-schema claim in docs/deploy/kubernetes.md")
	}
	if tableExists(t, url, "bc3_never") {
		t.Error("migration 2's invalid second statement somehow created bc3_never")
	}
}

// TestMigrateUp_FailingMigrationMarksDirtyAndRefusesSecondRun characterises
// golang-migrate's dirty-flag behaviour and pins the consequence this change
// depends on: a SECOND run refuses rather than proceeding over an unverified
// schema. Stated honestly — the dirty flag is golang-migrate's, not this
// package's, so this test is a CHARACTERISATION test and is NOT claimed as a
// counterfactual vehicle for code in this repo.
func TestMigrateUp_FailingMigrationMarksDirtyAndRefusesSecondRun(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	mfs := partialMigrationFS()

	if err := postgres.MigrateUpFS(mfs, url); err == nil {
		t.Fatal("expected MigrateUpFS to fail on the invalid second migration")
	}

	// COMMITTED STATE, read after the call returned.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var version int
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
		pool.Close()
		t.Fatalf("read schema_migrations: %v", err)
	}
	pool.Close()
	if !dirty {
		t.Errorf("schema_migrations.dirty = false after a failed migration; want true")
	}
	if version != 2 {
		t.Errorf("schema_migrations.version = %d after the failed migration; want 2", version)
	}

	// The load-bearing assertion: a second run REFUSES. This is the code-layer
	// form of "no green release over a broken schema".
	second := postgres.MigrateUpFS(mfs, url)
	if second == nil {
		t.Fatal("second MigrateUpFS silently succeeded over a dirty, half-verified schema; want a refusal")
	}
	if !strings.Contains(second.Error(), "dirty") {
		t.Errorf("second MigrateUpFS error does not report a dirty database: %v", second)
	}
}

// TestMigrateUp_DirtyErrorNamesRecovery asserts the enrichment this package
// OWNS: golang-migrate's bare "Dirty database version N. Fix and force
// version." is replaced with a message naming the dirty version and the
// recovery step. This is the counterfactual vehicle for enrichDirtyError —
// deleting that enrichment leaves the bare text and this test goes red.
func TestMigrateUp_DirtyErrorNamesRecovery(t *testing.T) {
	t.Parallel()
	url := startContainer(t)
	mfs := partialMigrationFS()

	if err := postgres.MigrateUpFS(mfs, url); err == nil {
		t.Fatal("expected the first MigrateUpFS to fail")
	}
	err := postgres.MigrateUpFS(mfs, url)
	if err == nil {
		t.Fatal("expected the second MigrateUpFS to refuse against the dirty database")
	}
	msg := err.Error()
	for _, want := range []string{
		"marked dirty at version 2",
		"REFUSE",
		"force 2",
		"re-run migrate up",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("dirty error does not contain %q; got: %s", want, msg)
		}
	}
}

// TestMigrateDown_StagesSupersededReversal pins 0079 (E64.2 / #3083) in BOTH
// directions against REAL ROWS, not against the rendered constraint text: a
// CHECK that merely MENTIONS 'superseded' (in a negated or misspelled clause)
// would satisfy a text search while still rejecting the row the product must
// write.
//
// Up: a stage row carrying state='superseded' INSERTs. Without the widening it
// is uninsertable with SQLSTATE 23514, so a no-op migration fails here rather
// than passing silently.
//
// Down: the NORMALIZE-THEN-NARROW order is the load-bearing property. The
// rollback maps every 'superseded' row to 'cancelled' BEFORE re-adding the
// narrower 0053 CHECK; if the ordering were inverted the ADD CONSTRAINT would
// raise 23514 against the surviving row and MigrateDown would fail outright —
// which is precisely what downThrough would surface. This asserts both that the
// rollback SUCCEEDS and that the row normalized to 'cancelled' (the closest
// pre-0079 legal value) rather than being deleted or left behind.
func TestMigrateDown_StagesSupersededReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, supersededID, cancelledID := uuid.New(), uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	// The row the widening exists for: acceptance, superseded by a merge.
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'acceptance', 'agent', 'claude-code', 'superseded')`,
		supersededID, runID,
	); err != nil {
		t.Fatalf("INSERT a superseded stage failed (0079 did not widen stages_state_check?): %v", err)
	}
	// A genuinely cancelled sibling, so the down-direction assertion below
	// distinguishes "normalized" from "was already cancelled".
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 1, 'review', 'human', 'operator', 'cancelled')`,
		cancelledID, runID,
	); err != nil {
		t.Fatalf("seed cancelled stage: %v", err)
	}
	// An out-of-set value is still refused — the widening is ADDITIVE, not a
	// removal of the CHECK.
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 2, 'plan', 'agent', 'claude-code', 'obsoleted')`,
		uuid.New(), runID,
	); err == nil {
		t.Error("INSERT with an out-of-set state succeeded; 0079 must widen stages_state_check, not drop it")
	}

	// Roll back through 0079, the reversal under test. downThrough names the
	// target so this stays a one-line target when a migration lands above it.
	// This call FAILS if the down migration narrows before normalizing (the
	// ADD CONSTRAINT would raise 23514 against the superseded row).
	downThrough(t, url, "0079")

	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM stages WHERE id = $1`, supersededID).Scan(&state); err != nil {
		t.Fatalf("read back the formerly-superseded stage: %v", err)
	}
	if state != "cancelled" {
		t.Errorf("formerly-superseded stage state after rollback = %q, want cancelled "+
			"(the down migration normalizes to the closest pre-0079 legal value)", state)
	}
	// The sibling is untouched and the row was normalized, not deleted.
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM stages WHERE run_id = $1`, runID).Scan(&n); err != nil {
		t.Fatalf("count stages: %v", err)
	}
	if n != 2 {
		t.Errorf("stage count after rollback = %d, want 2 (normalize, never delete)", n)
	}
	// And the narrowed CHECK is back in force: 'superseded' is uninsertable.
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 3, 'acceptance', 'agent', 'claude-code', 'superseded')`,
		uuid.New(), runID,
	); err == nil {
		t.Error("INSERT of a superseded stage succeeded after rollback; the 0053 CHECK was not restored")
	}
}

// TestMigrateDown_AcceptanceArbitrationUniqueReversal pins 0080 (#2536, E48.91):
// the partial unique index audit_entries_acceptance_triage_arbitrated_once_idx
// must be PRESENT after MigrateUp — UNIQUE, partial on the
// acceptance_triage_arbitrated category, and keyed on BOTH run_id and
// payload->>'outcome_sequence' — and ABSENT after one MigrateDown (index-only,
// clean DROP INDEX). downThrough names 0080 and computes its step count from
// the LANDED version, so migrations landed above it (0081, #3133) shift `from`
// with no edit here — the earlier "0080 is the head" note no longer holds.
// Re-applying 0080 afterwards must succeed (idempotent re-application). Mirrors
// TestMigrateDown_ApprovalConditionsTruncatedUniqueReversal.
//
// The key must NOT be run_id alone: one run legitimately carries one arbitration
// per DISTINCT discharged outcome as acceptance re-runs supersede each other.
func TestMigrateDown_AcceptanceArbitrationUniqueReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_acceptance_triage_arbitrated_once_idx'`,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query audit_entries_acceptance_triage_arbitrated_once_idx after MigrateUp (missing?): %v", err)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0080)", idxDef)
	}
	if !strings.Contains(idxDef, "acceptance_triage_arbitrated") {
		t.Errorf("index def = %q, want partial WHERE category = 'acceptance_triage_arbitrated' (0080)", idxDef)
	}
	if !strings.Contains(idxDef, "run_id") {
		t.Errorf("index def = %q, want run_id as a key expression (0080)", idxDef)
	}
	if !strings.Contains(idxDef, "outcome_sequence") {
		t.Errorf("index def = %q, want payload->>'outcome_sequence' as a key expression — a run_id-only key would refuse the legitimate arbitration of a SECOND, superseding outcome (0080)", idxDef)
	}

	// Roll back through 0080: one clean index-only DROP INDEX. downThrough names
	// 0080 and lands the schema on version 79, so migrations added above 0080
	// need no edit here.
	downThrough(t, url, "0080")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_acceptance_triage_arbitrated_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("audit_entries_acceptance_triage_arbitrated_once_idx count after MigrateDown = %d, want 0 (0080 reverted)", idxCount)
	}
	// audit_entries itself survives (0080 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0080 is index-only)", auditTable)
	}

	// Re-apply: idempotent, and the DO-block pre-flight leaves no residue.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0080): %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_acceptance_triage_arbitrated_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after re-apply: %v", err)
	}
	if idxCount != 1 {
		t.Errorf("index count after re-apply = %d, want 1", idxCount)
	}
}

// TestMigrateUp_AcceptanceArbitrationUnique_FailsLoudOnPreExistingDuplicates is
// the DISTINCT fixture for migration 0080's DO-block pre-flight (#2536): when
// audit_entries already carries two acceptance_triage_arbitrated rows sharing a
// (run_id, payload->>'outcome_sequence') key, MigrateUp must fail with an
// explicit message NAMING the offending run_id and outcome_sequence — not with
// an opaque index-build error.
//
// Two-phase setup: MigrateUp to the head, step DOWN through 0080 so the index is
// absent, seed the two colliding rows (the append-only triggers block UPDATE and
// DELETE only, so a plain INSERT is permitted), then step UP again.
func TestMigrateUp_AcceptanceArbitrationUnique_FailsLoudOnPreExistingDuplicates(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	downThrough(t, url, "0080")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Guard the SEAM: 0080's index must actually be ABSENT here, or phase 2
	// re-applies nothing over the seeded rows and this test asserts nothing.
	var preIdx int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_acceptance_triage_arbitrated_once_idx'`,
	).Scan(&preIdx); err != nil {
		t.Fatalf("query index after stepping down through 0080: %v", err)
	}
	if preIdx != 0 {
		t.Fatalf("0080's index is still present after the step-down (count = %d, want 0) — add a preparatory rollback for each migration landed above 0080", preIdx)
	}

	runID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	for i, hash := range []string{"a1", "a2"} {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO audit_entries (id, run_id, category, payload, entry_hash)
			 VALUES ($1, $2, 'acceptance_triage_arbitrated', '{"outcome_sequence":42}'::jsonb, $3)`,
			uuid.New(), runID, hash,
		); err != nil {
			t.Fatalf("seed colliding row %d: %v", i, err)
		}
	}
	pool.Close()

	// Phase 2: re-apply 0080. It MUST fail, and the message must NAME the
	// offending (run_id, outcome_sequence).
	upErr := postgres.MigrateUp(url)
	if upErr == nil {
		t.Fatal("MigrateUp succeeded over two colliding acceptance_triage_arbitrated rows; the DO-block pre-flight must RAISE")
	}
	msg := upErr.Error()
	if !strings.Contains(msg, runID.String()) {
		t.Errorf("MigrateUp error does not NAME the offending run_id %s: %v", runID, upErr)
	}
	if !strings.Contains(msg, "42") {
		t.Errorf("MigrateUp error does not NAME the offending outcome_sequence 42: %v", upErr)
	}
	if !strings.Contains(msg, "acceptance_triage_arbitrated") {
		t.Errorf("MigrateUp error does not name the category: %v", upErr)
	}
	// DISCRIMINATION: the two assertions above are satisfied by Postgres's OWN
	// index-build failure too ("Key (run_id, (payload->>'outcome_sequence'))=(…,
	// 42) is duplicated", on an index whose NAME carries the category) — that is
	// exactly the opaque error the DO-block pre-flight exists to replace. So
	// assert on text ONLY the pre-flight can emit: the migration's own prefix
	// and the append-only/hash-chain REMEDY hint. Without the DO block this
	// test goes RED here.
	if !strings.Contains(msg, "migration 0080") {
		t.Errorf("MigrateUp error is not the DO-block pre-flight's explicit diagnostic (missing the 'migration 0080' prefix); it looks like Postgres's opaque index-build error: %v", upErr)
	}
	if !strings.Contains(msg, "append-only") {
		t.Errorf("MigrateUp error does not carry the pre-flight's remedy HINT (append-only / hash-chained / recreate the database): %v", upErr)
	}
}

// TestMigrations_StageSupersededByMergeUnique pins 0081 (#3133, E64.29): the
// partial unique index audit_entries_stage_superseded_by_merge_once_idx must be
// PRESENT after MigrateUp — UNIQUE, partial on the stage_superseded_by_merge
// category, and keyed on BOTH run_id and stage_id — and ABSENT after one
// MigrateDown (index-only, clean DROP INDEX). Re-applying afterwards must
// succeed (idempotent re-application). Mirrors
// TestMigrateDown_AcceptanceArbitrationUniqueReversal.
//
// The key must NOT be run_id alone: one run legitimately supersedes SEVERAL
// stages (a merge can strand an acceptance stage at awaiting_host_dispatch AND a
// review stage at awaiting_approval), so a run_id-only key would refuse the
// second, legitimate supersession.
//
// Asserting the RENDERED index DEFINITION — not merely that some index exists —
// is the done-means test for a change whose correctness compilation does not
// enforce: a comment-only or no-op touch of the migration would satisfy the
// scope-completeness presence gate but fails here.
func TestMigrations_StageSupersededByMergeUnique(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var idxDef string
	if err := pool.QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_stage_superseded_by_merge_once_idx'`,
	).Scan(&idxDef); err != nil {
		t.Fatalf("query audit_entries_stage_superseded_by_merge_once_idx after MigrateUp (missing?): %v", err)
	}
	if !strings.Contains(idxDef, "UNIQUE") {
		t.Errorf("index def = %q, want a UNIQUE index (0081)", idxDef)
	}
	if !strings.Contains(idxDef, "stage_superseded_by_merge") {
		t.Errorf("index def = %q, want partial WHERE category = 'stage_superseded_by_merge' (0081)", idxDef)
	}
	if !strings.Contains(idxDef, "run_id") {
		t.Errorf("index def = %q, want run_id as a key column (0081)", idxDef)
	}
	if !strings.Contains(idxDef, "stage_id") {
		t.Errorf("index def = %q, want stage_id as a key column — a run_id-only key would refuse the legitimate supersession of a SECOND stage of the same run (0081)", idxDef)
	}

	// Roll back through 0081: one clean index-only DROP INDEX. downThrough names
	// 0081 and lands the schema on version 80, so migrations added above 0081
	// need no edit here.
	downThrough(t, url, "0081")
	var idxCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_stage_superseded_by_merge_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after MigrateDown: %v", err)
	}
	if idxCount != 0 {
		t.Errorf("audit_entries_stage_superseded_by_merge_once_idx count after MigrateDown = %d, want 0 (0081 reverted)", idxCount)
	}
	// audit_entries itself survives (0081 is index-only; the table predates it).
	var auditTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'audit_entries'`,
	).Scan(&auditTable); err != nil {
		t.Fatalf("query audit_entries table after MigrateDown: %v", err)
	}
	if auditTable != 1 {
		t.Errorf("'audit_entries' table count after MigrateDown = %d, want 1 (0081 is index-only)", auditTable)
	}

	// Re-apply: idempotent, and the DO-block pre-flight leaves no residue.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0081): %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_stage_superseded_by_merge_once_idx'`,
	).Scan(&idxCount); err != nil {
		t.Fatalf("query index after re-apply: %v", err)
	}
	if idxCount != 1 {
		t.Errorf("index count after re-apply = %d, want 1", idxCount)
	}
}

// TestMigrateUp_StageSupersededByMergeUnique_FailsLoudOnPreExistingDuplicates is
// the DISTINCT fixture for migration 0081's DO-block pre-flight (#3133): when
// audit_entries already carries two stage_superseded_by_merge rows sharing a
// (run_id, stage_id) key, MigrateUp must fail with an explicit message NAMING
// the offending run_id and stage_id — not with an opaque index-build error.
//
// Two-phase setup: MigrateUp to the head, step DOWN through 0081 so the index is
// absent, seed the two colliding rows (the append-only triggers block UPDATE and
// DELETE only, so a plain INSERT is permitted), then step UP again.
func TestMigrateUp_StageSupersededByMergeUnique_FailsLoudOnPreExistingDuplicates(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	downThrough(t, url, "0081")

	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Guard the SEAM: 0081's index must actually be ABSENT here, or phase 2
	// re-applies nothing over the seeded rows and this test asserts nothing.
	var preIdx int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_indexes
		 WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_stage_superseded_by_merge_once_idx'`,
	).Scan(&preIdx); err != nil {
		t.Fatalf("query index after stepping down through 0081: %v", err)
	}
	if preIdx != 0 {
		t.Fatalf("0081's index is still present after the step-down (count = %d, want 0) — add a preparatory rollback for each migration landed above 0081", preIdx)
	}

	runID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	// The index keys on the stage_id COLUMN, so the colliding rows need a real
	// stage row to reference (audit_entries.stage_id REFERENCES stages).
	stageID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'acceptance', 'agent', 'claude-code', 'pending')`, stageID, runID,
	); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	for i, hash := range []string{"s1", "s2"} {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO audit_entries (id, run_id, stage_id, category, payload, entry_hash)
			 VALUES ($1, $2, $3, 'stage_superseded_by_merge', '{"reason":"repair"}'::jsonb, $4)`,
			uuid.New(), runID, stageID, hash,
		); err != nil {
			t.Fatalf("seed colliding row %d: %v", i, err)
		}
	}
	pool.Close()

	// Phase 2: re-apply 0081. It MUST fail, and the message must NAME the
	// offending (run_id, stage_id).
	upErr := postgres.MigrateUp(url)
	if upErr == nil {
		t.Fatal("MigrateUp succeeded over two colliding stage_superseded_by_merge rows; the DO-block pre-flight must RAISE")
	}
	msg := upErr.Error()
	if !strings.Contains(msg, runID.String()) {
		t.Errorf("MigrateUp error does not NAME the offending run_id %s: %v", runID, upErr)
	}
	if !strings.Contains(msg, stageID.String()) {
		t.Errorf("MigrateUp error does not NAME the offending stage_id %s: %v", stageID, upErr)
	}
	if !strings.Contains(msg, "stage_superseded_by_merge") {
		t.Errorf("MigrateUp error does not name the category: %v", upErr)
	}
	// DISCRIMINATION: the assertions above are satisfied by Postgres's OWN
	// index-build failure too ("Key (run_id, stage_id)=(…, …) is duplicated", on
	// an index whose NAME carries the category) — exactly the opaque error the
	// DO-block pre-flight exists to replace. So assert on text ONLY the
	// pre-flight can emit: the migration's own prefix and the
	// append-only/hash-chain REMEDY hint. Without the DO block this test goes
	// RED here.
	if !strings.Contains(msg, "migration 0081") {
		t.Errorf("MigrateUp error is not the DO-block pre-flight's explicit diagnostic (missing the 'migration 0081' prefix); it looks like Postgres's opaque index-build error: %v", upErr)
	}
	if !strings.Contains(msg, "append-only") {
		t.Errorf("MigrateUp error does not carry the pre-flight's remedy HINT (append-only / hash-chained / recreate the database): %v", upErr)
	}
}

// TestMigrateDown_RunsDocumentBaseCommitReversal pins 0091 (E55.7 / #3746) in
// BOTH directions. After MigrateUp runs.document_base_commit EXISTS as a
// NULLABLE TEXT column with NO default (NULL = "no commit recorded at
// admission" is load-bearing — a default would assert a pin nothing recorded)
// and runs_document_base_commit_check is present and ENFORCING: a lowercase
// 40-hex commit and NULL insert, while a branch name, an uppercase SHA and a
// short SHA are rejected with SQLSTATE 23514. After rolling back through 0091
// the constraint and the column are gone while the runs table survives (0091
// is an ALTER, never a DROP TABLE), and a re-apply restores the same shape.
func TestMigrateDown_RunsDocumentBaseCommitReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()

	columnCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'document_base_commit'`).Scan(&n); err != nil {
			t.Fatalf("query runs.document_base_commit: %v", err)
		}
		return n
	}
	constraintCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_constraint WHERE conname = 'runs_document_base_commit_check'`).Scan(&n); err != nil {
			t.Fatalf("query runs_document_base_commit_check: %v", err)
		}
		return n
	}
	insertRun := func(commit *string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, document_base_commit)
			 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local', $2)`,
			uuid.New(), commit)
		return err
	}
	assertShape := func(phase string) {
		t.Helper()
		var nullable, dataType string
		var columnDefault *string
		if err := pool.QueryRow(ctx,
			`SELECT is_nullable, data_type, column_default FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'document_base_commit'`).Scan(&nullable, &dataType, &columnDefault); err != nil {
			t.Fatalf("%s: query runs.document_base_commit shape: %v", phase, err)
		}
		if nullable != "YES" {
			t.Errorf("%s: runs.document_base_commit is_nullable = %q, want YES (NULL = no commit recorded at admission is load-bearing)", phase, nullable)
		}
		if columnDefault != nil {
			t.Errorf("%s: runs.document_base_commit column_default = %q, want none (a DEFAULT would assert a pin nothing recorded)", phase, *columnDefault)
		}
		if dataType != "text" {
			t.Errorf("%s: runs.document_base_commit data_type = %q, want text", phase, dataType)
		}
		if n := constraintCount(); n != 1 {
			t.Fatalf("%s: runs_document_base_commit_check count = %d, want 1", phase, n)
		}
		var def string
		if err := pool.QueryRow(ctx,
			`SELECT pg_get_constraintdef(oid) FROM pg_constraint
			  WHERE conname = 'runs_document_base_commit_check'`).Scan(&def); err != nil {
			t.Fatalf("%s: query runs_document_base_commit_check def: %v", phase, err)
		}
		if !strings.Contains(def, "^[0-9a-f]{40}$") {
			t.Errorf("%s: runs_document_base_commit_check def = %q, want the lowercase 40-hex pattern", phase, def)
		}
		// The CHECK is asserted BEHAVIOURALLY, not only by its text: the
		// accepted states insert, every mutable or ambiguous ref is refused.
		commit := strings.Repeat("ab", 20)
		if err := insertRun(&commit); err != nil {
			t.Errorf("%s: insert lowercase 40-hex document_base_commit failed, want success: %v", phase, err)
		}
		if err := insertRun(nil); err != nil {
			t.Errorf("%s: insert NULL document_base_commit failed, want success: %v", phase, err)
		}
		for _, bad := range []string{"main", strings.ToUpper(commit), commit[:12], commit + "0"} {
			err := insertRun(&bad)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "runs_document_base_commit_check" {
				t.Errorf("%s: insert document_base_commit=%q returned %v, want SQLSTATE 23514 from runs_document_base_commit_check", phase, bad, err)
			}
		}
	}

	if n := columnCount(); n != 1 {
		t.Fatalf("runs.document_base_commit count after MigrateUp = %d, want 1 (0091 added it)", n)
	}
	assertShape("after MigrateUp")

	// Roll back through 0091, the reversal under test. downThrough names 0091
	// so this stays a one-line target when a migration lands above it.
	downThrough(t, url, "0091")
	if n := columnCount(); n != 0 {
		t.Errorf("runs.document_base_commit count after MigrateDown = %d, want 0 (0091 reverted)", n)
	}
	if n := constraintCount(); n != 0 {
		t.Errorf("runs_document_base_commit_check count after MigrateDown = %d, want 0 (0091 reverted)", n)
	}
	var runsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0091 is an ALTER, never a DROP TABLE)", runsTable)
	}

	// Re-apply: the column and its CHECK return with the same shape.
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply after rollback): %v", err)
	}
	if n := columnCount(); n != 1 {
		t.Fatalf("runs.document_base_commit count after re-apply = %d, want 1 (0091 re-added it)", n)
	}
	assertShape("after re-apply")
}

// TestMigrateDown_ReviewConcernsPersonaAttributionReversal pins 0092 (E55.10 /
// #3755) in BOTH directions. After MigrateUp review_concerns carries
// reviewer_role (TEXT NOT NULL, empty-string default), quote_unverified
// (BOOLEAN NOT NULL DEFAULT false) and severity_clamped_from (TEXT NOT NULL,
// empty-string default), and a row inserted WITHOUT naming them reads back
// empty / false / empty — the no-backfill "unattributed" reading a legacy row
// gets. After rolling back
// through 0092 all three columns are gone while the table survives (0092 is an
// ALTER, never a DROP TABLE), and a re-apply restores them.
func TestMigrateDown_ReviewConcernsPersonaAttributionReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	columnCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'review_concerns'
			    AND column_name IN ('reviewer_role', 'quote_unverified', 'severity_clamped_from')`).Scan(&n); err != nil {
			t.Fatalf("query review_concerns persona-attribution columns: %v", err)
		}
		return n
	}

	if n := columnCount(); n != 3 {
		t.Fatalf("review_concerns persona-attribution column count after MigrateUp = %d, want 3 (0092 adds reviewer_role, quote_unverified, severity_clamped_from)", n)
	}

	// A row that names none of the new columns reads back the defaults: ''
	// reviewer_role is the load-bearing "unattributed" state (no backfill).
	runID, stageID, concernID := uuid.New(), uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID); err != nil {
		t.Fatalf("insert stage: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO review_concerns (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, category, note)
		 VALUES ($1, $2, $3, 'implement', 7, 'high', 'correctness', 'n')`,
		concernID, runID, stageID); err != nil {
		t.Fatalf("insert review_concerns row without the 0092 columns: %v", err)
	}
	var role, clampedFrom string
	var quoteUnverified bool
	if err := pool.QueryRow(ctx,
		`SELECT reviewer_role, quote_unverified, severity_clamped_from FROM review_concerns WHERE id = $1`,
		concernID).Scan(&role, &quoteUnverified, &clampedFrom); err != nil {
		t.Fatalf("read back 0092 columns: %v", err)
	}
	if role != "" || quoteUnverified || clampedFrom != "" {
		t.Errorf("0092 defaults = (reviewer_role %q, quote_unverified %v, severity_clamped_from %q), want ('', false, '') — a legacy row is unattributed, never backfilled", role, quoteUnverified, clampedFrom)
	}

	// Roll back through 0092, the reversal under test: one step drops all
	// three columns — a down migration that dropped only some would leave a
	// non-zero count.
	downThrough(t, url, "0092")
	if n := columnCount(); n != 0 {
		t.Errorf("review_concerns persona-attribution column count after MigrateDown = %d, want 0 (0092 reverted)", n)
	}
	var survivors int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM review_concerns WHERE id = $1`, concernID).Scan(&survivors); err != nil {
		t.Fatalf("query review_concerns after MigrateDown (table dropped?): %v", err)
	}
	if survivors != 1 {
		t.Errorf("review_concerns row count after MigrateDown = %d, want 1 (0092 is an ALTER, never a DROP TABLE)", survivors)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply after rollback): %v", err)
	}
	if n := columnCount(); n != 3 {
		t.Fatalf("review_concerns persona-attribution column count after re-apply = %d, want 3 (0092 re-added them)", n)
	}
}

// TestMigrateDown_RunsTriggerSourceScheduledReversal pins 0093 (E79.1 /
// #3725) in BOTH directions, mirroring the 0075 ladder above, and is the place
// the domain constant run.TriggerScheduled and the storage CHECK constraint
// are proven to agree against a real PostgreSQL:
//
//  1. with 0093 applied a scheduled run INSERT SUCCEEDS, 'nonsense' is still
//     REFUSED (relaxed, not dropped) and the four earlier sources still insert;
//  2. a rollback attempted WHILE a scheduled row is live is REFUSED with
//     SQLSTATE 23514 and leaves the widened constraint intact — the down
//     migration's documented fail-loudly posture (0075 precedent);
//  3. the operator action the down header names (delete the scheduled rows)
//     is modelled explicitly;
//  4. the rollback then succeeds and RESTORES the four-value set: scheduled is
//     refused, on_demand (0075's member) still inserts, 'nonsense' is refused.
//
// Counterfactual target: delete the ADD CONSTRAINT from 0093's up file and the
// state-1 'nonsense' assertion goes RED (a table with no constraint admits
// every string); widen 0093's down file to keep 'scheduled' and the state-2
// scheduled-refused assertion goes RED.
func TestMigrateDown_RunsTriggerSourceScheduledReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Land 0093 as the APPLIED tip: the documented-refusal probe below calls
	// MigrateDown expecting 0093's OWN down to refuse. Stepping down from
	// whatever the tip is means migrations added above 0093 need no edit here.
	const target = 93
	for {
		v, _, err := postgres.MigrateVersion(url)
		if err != nil {
			t.Fatalf("MigrateVersion: %v", err)
		}
		if v <= target {
			if v != target {
				t.Fatalf("schema at version %d after MigrateUp, want >= %d (0093 missing?)", v, target)
			}
			break
		}
		if err := postgres.MigrateDown(url); err != nil {
			t.Fatalf("MigrateDown (roll back %04d on the way to 0093): %v", v, err)
		}
	}
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	insertRun := func(triggerSource string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
			 VALUES ($1, 'kuhlman-labs/fishhawk', 'backlog_grooming', 'sha', $2, 'pending', 'local')`,
			uuid.New(), triggerSource)
		return err
	}
	// assertRefused requires a CHECK rejection by runs_trigger_source_check;
	// a SUCCESSFUL insert is the interesting failure (no constraint refused it).
	assertRefused := func(state, triggerSource string) {
		t.Helper()
		err := insertRun(triggerSource)
		if err == nil {
			t.Errorf("%s: insert trigger_source=%q SUCCEEDED, want a 23514 runs_trigger_source_check rejection", state, triggerSource)
			return
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "runs_trigger_source_check" {
			t.Errorf("%s: insert trigger_source=%q failed with %v, want SQLSTATE 23514 on runs_trigger_source_check", state, triggerSource, err)
		}
	}
	assertAccepted := func(state, triggerSource string) {
		t.Helper()
		if err := insertRun(triggerSource); err != nil {
			t.Errorf("%s: insert trigger_source=%q: %v, want accepted", state, triggerSource, err)
		}
	}

	// ---- state 1: 0093 applied ----
	assertAccepted("after MigrateUp", string(run.TriggerScheduled))
	assertRefused("after MigrateUp", "nonsense")
	for _, ts := range run.ValidTriggerSources() {
		assertAccepted("after MigrateUp", string(ts))
	}

	// ---- the documented refusal: rollback with a live scheduled row ----
	var cleanVersion int64
	var cleanDirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&cleanVersion, &cleanDirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	downErr := postgres.MigrateDown(url)
	if downErr == nil {
		t.Fatalf("MigrateDown with a live scheduled run SUCCEEDED, want a refusal — 0093's down re-adds a CHECK that row violates and must fail rather than destroy run history")
	}
	var migrateErr database.Error
	if !errors.As(downErr, &migrateErr) {
		t.Fatalf("MigrateDown returned %v, want a golang-migrate database.Error carrying the CHECK violation", downErr)
	}
	var downCheckErr *pgconn.PgError
	if !errors.As(migrateErr.OrigErr, &downCheckErr) || downCheckErr.Code != "23514" ||
		!strings.Contains(downCheckErr.Message, "runs_trigger_source_check") {
		t.Errorf("MigrateDown with a live scheduled run failed with %v, want SQLSTATE 23514 naming runs_trigger_source_check", migrateErr.OrigErr)
	}
	// ATOMIC: read the STATE after the refusal — the widened constraint must
	// survive (scheduled still accepted, nonsense still refused).
	assertAccepted("after the REFUSED rollback", string(run.TriggerScheduled))
	assertRefused("after the REFUSED rollback", "nonsense")
	// Restore the pre-attempt bookkeeping row (the operator's `migrate force`):
	// the DDL rolled back, so 0093 genuinely is still the applied version.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, cleanVersion, cleanDirty); err != nil {
		t.Fatalf("force schema_migrations back to version=%d dirty=%v: %v", cleanVersion, cleanDirty, err)
	}

	// ---- the operator action the down migration requires ----
	tag, err := pool.Exec(ctx, `DELETE FROM runs WHERE trigger_source = 'scheduled'`)
	if err != nil {
		t.Fatalf("clear scheduled runs before rollback: %v", err)
	}
	if tag.RowsAffected() != 2 {
		t.Fatalf("DELETE removed %d scheduled runs, want 2 (the state-1 seed and the atomicity probe's row)", tag.RowsAffected())
	}

	// ---- state 2: 0093 rolled back ----
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatalf("MigrateDown (roll back 0093): %v", err)
	}
	assertRefused("after rollback", string(run.TriggerScheduled))
	assertRefused("after rollback", "nonsense")
	// RESTORED to 0075's four-value set, not 0001's three: on_demand survives.
	assertAccepted("after rollback", string(run.TriggerOnDemand))
	assertAccepted("after rollback", string(run.TriggerCLI))
}

// TestMigrateDown_ReviewConcernsProvenanceReversal pins 0094 (E80.3 / #3760)
// in BOTH directions. After MigrateUp review_concerns carries provenance and
// check_key (both TEXT NOT NULL, empty-string default), and a row inserted
// WITHOUT naming them reads back empty strings for both — the reading every
// reviewer-raised and legacy row gets (an empty provenance is NOT a server
// check, so the human-only clearing guards never fire on it). After rolling back through 0094 both
// columns are gone while the row survives (0094 is an ALTER, never a DROP
// TABLE), and a re-apply restores them.
func TestMigrateDown_ReviewConcernsProvenanceReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	ctx := context.Background()
	columnCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'review_concerns'
			    AND column_name IN ('provenance', 'check_key')`).Scan(&n); err != nil {
			t.Fatalf("query review_concerns provenance columns: %v", err)
		}
		return n
	}

	if n := columnCount(); n != 2 {
		t.Fatalf("review_concerns provenance column count after MigrateUp = %d, want 2 (0094 adds provenance, check_key)", n)
	}

	runID, stageID, concernID := uuid.New(), uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'dispatched')`,
		stageID, runID); err != nil {
		t.Fatalf("insert stage: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO review_concerns (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, category, note)
		 VALUES ($1, $2, $3, 'implement', 7, 'high', 'security', 'n')`,
		concernID, runID, stageID); err != nil {
		t.Fatalf("insert review_concerns row without the 0094 columns: %v", err)
	}
	var provenance, checkKey string
	if err := pool.QueryRow(ctx,
		`SELECT provenance, check_key FROM review_concerns WHERE id = $1`,
		concernID).Scan(&provenance, &checkKey); err != nil {
		t.Fatalf("read back 0094 columns: %v", err)
	}
	if provenance != "" || checkKey != "" {
		t.Errorf("0094 defaults = (provenance %q, check_key %q), want ('', '') — a row naming neither is not a server check", provenance, checkKey)
	}

	// Roll back through 0094, the reversal under test: one step drops both
	// columns — a down migration that dropped only one would leave a count
	// of 1.
	downThrough(t, url, "0094")
	if n := columnCount(); n != 0 {
		t.Errorf("review_concerns provenance column count after MigrateDown = %d, want 0 (0094 reverted)", n)
	}
	var survivors int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM review_concerns WHERE id = $1`, concernID).Scan(&survivors); err != nil {
		t.Fatalf("query review_concerns after MigrateDown (table dropped?): %v", err)
	}
	if survivors != 1 {
		t.Errorf("review_concerns row count after MigrateDown = %d, want 1 (0094 is an ALTER, never a DROP TABLE)", survivors)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply after rollback): %v", err)
	}
	if n := columnCount(); n != 2 {
		t.Fatalf("review_concerns provenance column count after re-apply = %d, want 2 (0094 re-added them)", n)
	}
}

// TestMigrateDown_UserReportCursorsReversal pins 0096 (E81.1 / #3771): after
// MigrateUp user_report_cursors exists under ENABLE + FORCE row-level security
// with a user_report_cursors_tenant_isolation policy whose predicates equal
// captain_read_watermarks' 0089 policy, a row is insertable, and the
// COALESCE-sentinel unique index collapses a second untenanted row for one
// (repo, source); after rolling back through 0096 the table and policy are
// gone, the schema lands on 0095, and a captain_read_watermarks row (0089)
// survives.
func TestMigrateDown_UserReportCursorsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'user_report_cursors'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("query user_report_cursors pg_class RLS flags (0096 table missing?): %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("user_report_cursors relrowsecurity=%v relforcerowsecurity=%v, want true/true (0096 ENABLE + FORCE)", rowSec, forceSec)
	}
	policyPredicates := func(table, policy string) (qual, check string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT qual, with_check FROM pg_policies WHERE tablename = $1 AND policyname = $2`,
			table, policy,
		).Scan(&qual, &check); err != nil {
			t.Fatalf("read %s.%s from pg_policies: %v", table, policy, err)
		}
		return qual, check
	}
	uQual, uCheck := policyPredicates("user_report_cursors", "user_report_cursors_tenant_isolation")
	wQual, wCheck := policyPredicates("captain_read_watermarks", "captain_read_watermarks_tenant_isolation")
	if uQual != wQual || uCheck != wCheck {
		t.Errorf("user_report_cursors policy predicates drifted from captain_read_watermarks':\n USING      %q\n want       %q\n WITH CHECK %q\n want       %q",
			uQual, wQual, uCheck, wCheck)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO user_report_cursors (repo, source, cursor_at) VALUES ('r', 'issues', now())`,
	); err != nil {
		t.Fatalf("insert user_report_cursors row after MigrateUp: %v — 0096 must make it insertable", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_report_cursors (repo, source, cursor_at) VALUES ('r', 'issues', now())`,
	); err == nil {
		t.Errorf("second untenanted cursor row for the same (repo, source) was accepted, want a unique violation")
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO captain_read_watermarks (captain_subject, repo, sequence) VALUES ('cap', 'r', 1)`,
	); err != nil {
		t.Fatalf("seed 0089 watermark row: %v", err)
	}

	downThrough(t, url, "0096")

	var tables, policies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'user_report_cursors'`,
	).Scan(&tables); err != nil {
		t.Fatalf("count user_report_cursors tables after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("user_report_cursors table count after rollback = %d, want 0", tables)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE policyname = 'user_report_cursors_tenant_isolation'`,
	).Scan(&policies); err != nil {
		t.Fatalf("count cursor policy after rollback: %v", err)
	}
	if policies != 0 {
		t.Errorf("user_report_cursors_tenant_isolation policy count after rollback = %d, want 0", policies)
	}
	var survivors int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM captain_read_watermarks WHERE repo = 'r'`).Scan(&survivors); err != nil {
		t.Fatalf("re-read 0089 captain_read_watermarks after rolling back 0096: %v", err)
	}
	if survivors != 1 {
		t.Errorf("0089 captain_read_watermarks rows after rolling back 0096 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_StageConcurrencySlotsReversal pins 0097 (#3964 / ADR-087):
// after MigrateUp stage_concurrency_slots accepts a queued row, refuses an
// out-of-range slot_limit and an unknown state, cascades away with its
// stage, and fishhawk_stage_heartbeat_at parses a valid heartbeat while
// mapping a special/out-of-range one to NULL; after rolling back through
// 0097 the table and function are gone, the schema lands on 0096, and a
// stages row survives.
func TestMigrateDown_StageConcurrencySlotsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var runID, stageID, survivorID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	seedStage := func(seq int) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, $2, 'implement', 'agent', 'claude-code', 'awaiting_host_dispatch') RETURNING id`, runID, seq).Scan(&id); err != nil {
			t.Fatalf("seed stage: %v", err)
		}
		return id
	}
	stageID, survivorID = seedStage(1), seedStage(2)

	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state)
VALUES ($1, $2, 'local-implement:h1', 1, 'queued')`, stageID, runID); err != nil {
		t.Fatalf("insert slot row after MigrateUp: %v — 0097 must make it insertable", err)
	}
	for name, sql := range map[string]string{
		"slot_limit 0":  `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state) VALUES ($1, $2, 'g', 0, 'queued')`,
		"slot_limit 65": `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state) VALUES ($1, $2, 'g', 65, 'queued')`,
		"state waiting": `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state) VALUES ($1, $2, 'g', 1, 'waiting')`,
	} {
		if _, err := pool.Exec(ctx, sql, survivorID, runID); err == nil {
			t.Errorf("%s accepted, want a CHECK violation", name)
		}
	}

	var valid, special, outOfRange *time.Time
	if err := pool.QueryRow(ctx, `SELECT
  fishhawk_stage_heartbeat_at(jsonb_build_object('reported_at', to_jsonb(now()))),
  fishhawk_stage_heartbeat_at('{"reported_at":"infinity"}'::jsonb),
  fishhawk_stage_heartbeat_at('{"reported_at":"2026-13-45T00:00:00Z"}'::jsonb)`).Scan(&valid, &special, &outOfRange); err != nil {
		t.Fatalf("fishhawk_stage_heartbeat_at: %v", err)
	}
	if valid == nil || special != nil || outOfRange != nil {
		t.Errorf("heartbeat parse valid=%v special=%v outOfRange=%v, want non-nil/nil/nil", valid, special, outOfRange)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM stages WHERE id = $1`, stageID); err != nil {
		t.Fatalf("delete stage with a slot row: %v — ON DELETE CASCADE must not block it", err)
	}
	var slots int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM stage_concurrency_slots`).Scan(&slots); err != nil {
		t.Fatalf("count slots: %v", err)
	}
	if slots != 0 {
		t.Errorf("slot rows after deleting their stage = %d, want 0 (cascade)", slots)
	}

	downThrough(t, url, "0097")

	var tables, funcs, survivors int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_name = 'stage_concurrency_slots'),
  (SELECT count(*) FROM pg_proc WHERE proname = 'fishhawk_stage_heartbeat_at'),
  (SELECT count(*) FROM stages WHERE id = $1)`, survivorID).Scan(&tables, &funcs, &survivors); err != nil {
		t.Fatalf("read back after rollback: %v", err)
	}
	if tables != 0 || funcs != 0 {
		t.Errorf("after rolling back 0097: tables=%d functions=%d, want 0/0", tables, funcs)
	}
	if survivors != 1 {
		t.Errorf("stages row after rolling back 0097 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_AlertIncidentsReversal pins 0099 (E35.4 / #1601): after
// MigrateUp alert_incidents accepts a claim row and a filed row, refuses a
// zero occurrence count, a non-positive issue number and a half-filed row
// (number without URL), and nulls run_id when its run is deleted; after
// rolling back through 0099 (0100 first, which leaves no alert run to refuse
// it) the table is gone, the schema lands on 0098, and a runs row survives.
func TestMigrateDown_AlertIncidentsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	seedRun := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'pending') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return id
	}
	doomedRun, survivorRun := seedRun(), seedRun()

	if _, err := pool.Exec(ctx, `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token)
VALUES ('src', 'o/r', 'claim', gen_random_uuid())`); err != nil {
		t.Fatalf("insert claim row after MigrateUp: %v — 0099 must make it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, issue_number, issue_url, run_id)
VALUES ('src', 'o/r', 'filed', gen_random_uuid(), 7, 'https://example.test/7', $1)`, doomedRun); err != nil {
		t.Fatalf("insert filed row after MigrateUp: %v", err)
	}
	for name, sql := range map[string]string{
		"occurrences 0":          `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, occurrences) VALUES ('src', 'o/r', 'a', gen_random_uuid(), 0)`,
		"issue_number 0":         `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, issue_number, issue_url) VALUES ('src', 'o/r', 'b', gen_random_uuid(), 0, 'u')`,
		"number without url":     `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, issue_number) VALUES ('src', 'o/r', 'c', gen_random_uuid(), 3)`,
		"url without number":     `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, issue_url) VALUES ('src', 'o/r', 'd', gen_random_uuid(), 'u')`,
		"duplicate key":          `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token) VALUES ('src', 'o/r', 'claim', gen_random_uuid())`,
		"null claim_token":       `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token) VALUES ('src', 'o/r', 'e', NULL)`,
		"run_id not a known run": `INSERT INTO alert_incidents (source_id, repo, fingerprint, claim_token, issue_number, issue_url, run_id) VALUES ('src', 'o/r', 'f', gen_random_uuid(), 4, 'u', gen_random_uuid())`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s accepted, want a constraint violation", name)
		}
	}

	if _, err := pool.Exec(ctx, `DELETE FROM runs WHERE id = $1`, doomedRun); err != nil {
		t.Fatalf("delete a run referenced by alert_incidents: %v — ON DELETE SET NULL must not block it", err)
	}
	var runID *uuid.UUID
	var incidents int
	if err := pool.QueryRow(ctx, `SELECT run_id, (SELECT count(*) FROM alert_incidents) FROM alert_incidents WHERE fingerprint = 'filed'`).Scan(&runID, &incidents); err != nil {
		t.Fatalf("read filed row after run delete: %v", err)
	}
	if runID != nil || incidents != 2 {
		t.Errorf("after deleting its run: run_id=%v rows=%d, want NULL and 2 (SET NULL, never cascade)", runID, incidents)
	}

	downThrough(t, url, "0099")

	var tables, survivors int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_name = 'alert_incidents'),
  (SELECT count(*) FROM runs WHERE id = $1)`, survivorRun).Scan(&tables, &survivors); err != nil {
		t.Fatalf("read back after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("alert_incidents tables after rolling back 0099 = %d, want 0", tables)
	}
	if survivors != 1 {
		t.Errorf("runs row after rolling back 0099 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_RunsTriggerSourceAlertReversal pins 0100's
// runs_trigger_source_check widening (E35.4 / #1601) in BOTH directions,
// mirroring the 0093 ladder, and is where run.TriggerAlert and the storage
// CHECK constraint are proven to agree against a real PostgreSQL (0099,
// alert_incidents, is TestMigrateDown_AlertIncidentsReversal):
//
//  1. with 0100 applied an alert run INSERT SUCCEEDS, 'nonsense' is still
//     REFUSED (relaxed, not dropped) and every earlier source — the four
//     operator-submittable ones plus 'scheduled' — still inserts;
//  2. a rollback attempted WHILE an alert row is live is REFUSED with SQLSTATE
//     23514 and leaves the widened constraint intact (the down migration's
//     documented fail-loudly posture, 0093 precedent);
//  3. the operator action the down header names (delete the alert rows) is
//     modelled explicitly;
//  4. the rollback then succeeds, lands on 0099 and RESTORES 0093's
//     five-value set: alert is refused, scheduled (0093's member) still
//     inserts, 'nonsense' is refused — and 0099's alert_incidents is left
//     alone (0100's down touches only the CHECK).
//
// Counterfactual target: delete 'alert' from 0100's re-ADDed CHECK and the
// state-1 alert insert goes RED; delete the re-ADD entirely and the state-1
// 'nonsense' assertion goes RED; widen 0100's down to keep 'alert' and the
// documented-refusal probe goes RED (the rollback with a live alert row
// succeeds), ahead of the state-4 alert-refused assertion.
func TestMigrateDown_RunsTriggerSourceAlertReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	// Land 0100 as the APPLIED tip: the documented-refusal probe below calls
	// MigrateDown expecting 0100's OWN down to refuse. Stepping down from
	// whatever the tip is means migrations added above 0100 need no edit here.
	target := migrationVersion(t, "0100")
	for {
		v, _, err := postgres.MigrateVersion(url)
		if err != nil {
			t.Fatalf("MigrateVersion: %v", err)
		}
		if v <= target {
			if v != target {
				t.Fatalf("schema at version %d after MigrateUp, want >= %d (0100 missing?)", v, target)
			}
			break
		}
		if err := postgres.MigrateDown(url); err != nil {
			t.Fatalf("MigrateDown (roll back %04d on the way to 0100): %v", v, err)
		}
	}
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	insertRun := func(triggerSource string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
			 VALUES ($1, 'kuhlman-labs/fishhawk', 'hotfix_change', 'sha', $2, 'pending', 'local')`,
			uuid.New(), triggerSource)
		return err
	}
	assertRefused := func(state, triggerSource string) {
		t.Helper()
		err := insertRun(triggerSource)
		if err == nil {
			t.Errorf("%s: insert trigger_source=%q SUCCEEDED, want a 23514 runs_trigger_source_check rejection", state, triggerSource)
			return
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "runs_trigger_source_check" {
			t.Errorf("%s: insert trigger_source=%q failed with %v, want SQLSTATE 23514 on runs_trigger_source_check", state, triggerSource, err)
		}
	}
	assertAccepted := func(state, triggerSource string) {
		t.Helper()
		if err := insertRun(triggerSource); err != nil {
			t.Errorf("%s: insert trigger_source=%q: %v, want accepted", state, triggerSource, err)
		}
	}
	alertIncidentsTables := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'alert_incidents'`).Scan(&n); err != nil {
			t.Fatalf("count alert_incidents tables: %v", err)
		}
		return n
	}

	// ---- state 1: 0100 applied ----
	assertAccepted("after MigrateUp", string(run.TriggerAlert))
	assertRefused("after MigrateUp", "nonsense")
	assertAccepted("after MigrateUp", string(run.TriggerScheduled))
	for _, ts := range run.ValidTriggerSources() {
		assertAccepted("after MigrateUp", string(ts))
	}

	// ---- the documented refusal: rollback with a live alert row ----
	var cleanVersion int64
	var cleanDirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&cleanVersion, &cleanDirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	downErr := postgres.MigrateDown(url)
	if downErr == nil {
		t.Fatalf("MigrateDown with a live alert run SUCCEEDED, want a refusal — 0100's down re-adds a CHECK that row violates and must fail rather than destroy run history")
	}
	var migrateErr database.Error
	if !errors.As(downErr, &migrateErr) {
		t.Fatalf("MigrateDown returned %v, want a golang-migrate database.Error carrying the CHECK violation", downErr)
	}
	var downCheckErr *pgconn.PgError
	if !errors.As(migrateErr.OrigErr, &downCheckErr) || downCheckErr.Code != "23514" ||
		!strings.Contains(downCheckErr.Message, "runs_trigger_source_check") {
		t.Errorf("MigrateDown with a live alert run failed with %v, want SQLSTATE 23514 naming runs_trigger_source_check", migrateErr.OrigErr)
	}
	// ATOMIC: the widened constraint survives the refused rollback (the
	// DROP that precedes the failing re-ADD rolls back with it).
	assertAccepted("after the REFUSED rollback", string(run.TriggerAlert))
	assertRefused("after the REFUSED rollback", "nonsense")
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, cleanVersion, cleanDirty); err != nil {
		t.Fatalf("force schema_migrations back to version=%d dirty=%v: %v", cleanVersion, cleanDirty, err)
	}

	// ---- the operator action the down migration requires ----
	tag, err := pool.Exec(ctx, `DELETE FROM runs WHERE trigger_source = 'alert'`)
	if err != nil {
		t.Fatalf("clear alert runs before rollback: %v", err)
	}
	if tag.RowsAffected() != 2 {
		t.Fatalf("DELETE removed %d alert runs, want 2 (the state-1 seed and the atomicity probe's row)", tag.RowsAffected())
	}

	// ---- state 2: 0100 rolled back ----
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatalf("MigrateDown (roll back 0100): %v", err)
	}
	if v, _, err := postgres.MigrateVersion(url); err != nil || v != target-1 {
		t.Fatalf("version after rolling back 0100 = %d (err %v), want %d (0099)", v, err, target-1)
	}
	assertRefused("after rollback", string(run.TriggerAlert))
	assertRefused("after rollback", "nonsense")
	// RESTORED to 0093's five-value set: scheduled and on_demand survive.
	assertAccepted("after rollback", string(run.TriggerScheduled))
	assertAccepted("after rollback", string(run.TriggerOnDemand))
	// 0100's down touches only the CHECK; 0099's ledger is untouched.
	if n := alertIncidentsTables(); n != 1 {
		t.Errorf("alert_incidents tables after rolling back 0100 = %d, want 1 (0099 still applied)", n)
	}
}

// TestMigrateDown_MergeCandidateQueueReversal pins 0101 (ADR-092 D1 / #4200):
// after MigrateUp merge_candidate_queue_entries exists with its partial
// UNIQUE (run_id) WHERE active index and NO account_id column and no RLS
// (explicit runs.account_id scoping, like 0097); it accepts a held row and a
// terminal row beside it, refuses a second ACTIVE row for one run, an
// unknown state, an ejected/dropped row without a reason, a live row without
// admitted_at, a settled_at that disagrees with the state and an empty head,
// and cascades away with its run; after rolling back 0101 the table is gone,
// the schema lands on 0100, and a runs row survives.
func TestMigrateDown_MergeCandidateQueueReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var activeIdx, accountCol, rowSec int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM pg_indexes WHERE tablename = 'merge_candidate_queue_entries'
     AND indexname = 'merge_candidate_queue_entries_active_run_idx'
     AND indexdef LIKE '%UNIQUE%' AND indexdef LIKE '%(run_id)%' AND indexdef LIKE '%WHERE%'),
  (SELECT count(*) FROM information_schema.columns WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'account_id'),
  (SELECT count(*) FROM pg_class WHERE relname = 'merge_candidate_queue_entries' AND relrowsecurity)`).Scan(&activeIdx, &accountCol, &rowSec); err != nil {
		t.Fatalf("read 0101 schema: %v", err)
	}
	if activeIdx != 1 {
		t.Errorf("partial UNIQUE (run_id) WHERE active index count = %d, want 1 (0101)", activeIdx)
	}
	if accountCol != 0 || rowSec != 0 {
		t.Errorf("merge_candidate_queue_entries account_id columns=%d relrowsecurity=%d, want 0/0 — account scoping is the store's explicit runs.account_id join; adding the column requires an RLS policy too", accountCol, rowSec)
	}

	seedRun := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return id
	}
	doomedRun, survivorRun := seedRun(), seedRun()
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, doomedRun); err != nil {
		t.Fatalf("insert held row after MigrateUp: %v — 0101 must make it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, eject_reason, anchored_head_sha, settled_at)
VALUES ($1, 'o/r', 'main', 'ejected', 'verify_failed', 'h0', now())`, doomedRun); err != nil {
		t.Fatalf("insert a terminal row beside the active one: %v — only ACTIVE rows are unique per run", err)
	}
	for name, sql := range map[string]string{
		"second active row":   `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha) VALUES ($1, 'o/r', 'release', 'held', 'h2')`,
		"state queued":        `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, settled_at) VALUES ($1, 'o/r', 'main', 'queued', 'h', now())`,
		"ejected no reason":   `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, settled_at) VALUES ($1, 'o/r', 'main', 'ejected', 'h', now())`,
		"dropped empty":       `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, eject_reason, anchored_head_sha, settled_at) VALUES ($1, 'o/r', 'main', 'dropped', '', 'h', now())`,
		"terminal unsettled":  `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha) VALUES ($1, 'o/r', 'main', 'merged', 'h')`,
		"held but settled":    `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, settled_at) VALUES ($1, 'o/r', 'main', 'held', 'h', now())`,
		"live no admitted_at": `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha) VALUES ($1, 'o/r', 'other', 'live', 'h')`,
		"empty head":          `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, settled_at) VALUES ($1, 'o/r', 'main', 'merged', '', now())`,
		"empty base ref":      `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, settled_at) VALUES ($1, 'o/r', '', 'merged', 'h', now())`,
	} {
		// The active-row probes target the run WITHOUT an active entry, so
		// each is refused by its own CHECK, never by the unique index.
		run := doomedRun
		if name == "live no admitted_at" || name == "held but settled" {
			run = survivorRun
		}
		if _, err := pool.Exec(ctx, sql, run); err == nil {
			t.Errorf("%s accepted, want a constraint violation", name)
		}
	}

	if _, err := pool.Exec(ctx, `DELETE FROM runs WHERE id = $1`, doomedRun); err != nil {
		t.Fatalf("delete a run with queue entries: %v — ON DELETE CASCADE must not block it", err)
	}
	var entries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries`).Scan(&entries); err != nil {
		t.Fatalf("count entries: %v", err)
	}
	if entries != 0 {
		t.Errorf("queue entries after deleting their run = %d, want 0 (cascade)", entries)
	}

	downThrough(t, url, "0101")

	var tables, survivors int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_name = 'merge_candidate_queue_entries'),
  (SELECT count(*) FROM runs WHERE id = $1)`, survivorRun).Scan(&tables, &survivors); err != nil {
		t.Fatalf("read back after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("merge_candidate_queue_entries tables after rolling back 0101 = %d, want 0", tables)
	}
	if survivors != 1 {
		t.Errorf("runs row after rolling back 0101 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_StageConcurrencyOrderKeyReversal pins 0102 (#4191): after
// MigrateUp stage_concurrency_slots carries a nullable TIMESTAMPTZ order_key
// (NULL by default, so every existing row stays FIFO by enqueued_at); after
// rolling back through 0102 the column is gone, the schema lands on 0101, the
// 0097 table and its queued row survive intact; MigrateUp again restores the
// column.
func TestMigrateDown_StageConcurrencyOrderKeyReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	orderKeyColumn := func() (n int, typ, nullable string) {
		t.Helper()
		err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(max(data_type), ''), COALESCE(max(is_nullable), '')
FROM information_schema.columns WHERE table_name = 'stage_concurrency_slots' AND column_name = 'order_key'`).Scan(&n, &typ, &nullable)
		if err != nil {
			t.Fatalf("read order_key column: %v", err)
		}
		return n, typ, nullable
	}
	if n, typ, nullable := orderKeyColumn(); n != 1 || typ != "timestamp with time zone" || nullable != "YES" {
		t.Fatalf("order_key after MigrateUp: count=%d type=%q nullable=%q, want 1 / timestamp with time zone / YES (0102)", n, typ, nullable)
	}

	var runID, stageID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, 1, 'implement', 'agent', 'claude-code', 'awaiting_host_dispatch') RETURNING id`, runID).Scan(&stageID); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	var orderKey *time.Time
	if err := pool.QueryRow(ctx, `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state)
VALUES ($1, $2, 'local-implement:h1', 1, 'queued') RETURNING order_key`, stageID, runID).Scan(&orderKey); err != nil {
		t.Fatalf("insert slot row after MigrateUp: %v", err)
	}
	if orderKey != nil {
		t.Errorf("order_key of a fresh row = %v, want NULL (FIFO by enqueued_at)", orderKey)
	}
	if _, err := pool.Exec(ctx, `UPDATE stage_concurrency_slots SET order_key = enqueued_at - interval '1 millisecond' WHERE stage_id = $1`, stageID); err != nil {
		t.Fatalf("write order_key: %v", err)
	}

	downThrough(t, url, "0102")

	if n, _, _ := orderKeyColumn(); n != 0 {
		t.Errorf("order_key columns after rolling back 0102 = %d, want 0", n)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM stage_concurrency_slots WHERE stage_id = $1 AND state = 'queued'`, stageID).Scan(&rows); err != nil {
		t.Fatalf("read slot row after rollback: %v — the 0097 table must survive", err)
	}
	if rows != 1 {
		t.Errorf("queued slot rows after rolling back 0102 = %d, want 1 (untouched)", rows)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n, _, _ := orderKeyColumn(); n != 1 {
		t.Errorf("order_key columns after re-applying 0102 = %d, want 1", n)
	}
}

// TestMigrateDown_SpecialistJobsReversal pins 0103 (ADR-097 D2/D6 / #4300):
// after MigrateUp specialist_jobs exists with its admission index and NO RLS
// (explicit account scoping in the store, like 0097/0101); it accepts a
// queued row and refuses an unknown kind/state/seat/verdict, an empty
// requester, a completed row without its completion and a running row
// without started_at or a nonce; after rolling back 0103 the table is gone,
// the schema lands on 0102 and a runs row survives.
func TestMigrateDown_SpecialistJobsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var idx, rowSec int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM pg_indexes WHERE tablename = 'specialist_jobs' AND indexname = 'specialist_jobs_admission_idx'),
  (SELECT count(*) FROM pg_class WHERE relname = 'specialist_jobs' AND relrowsecurity)`).Scan(&idx, &rowSec); err != nil {
		t.Fatalf("read 0103 schema: %v", err)
	}
	if idx != 1 || rowSec != 0 {
		t.Errorf("admission index=%d relrowsecurity=%d, want 1/0 (0103: explicit account scoping, no RLS)", idx, rowSec)
	}

	const cols = `(kind, state, requester_seat, requester_actor_kind, requester_subject, inputs, requested_sequence`
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+`) VALUES ('inventory', 'queued', 'operator', 'user', 's', '{}', 1)`); err != nil {
		t.Fatalf("insert queued row after MigrateUp: %v — 0103 must make it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+`, started_at, execution_nonce)
VALUES ('fanin_build', 'running', 'first_officer', 'agent', 's', '{}', 2, now(), 'n')`); err != nil {
		t.Fatalf("insert running row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+`, verdict, result, completed_at)
VALUES ('draft', 'completed', 'operator', 'user', 's', '{}', 3, 'pass', '{}', now())`); err != nil {
		t.Fatalf("insert completed row: %v", err)
	}
	for name, sql := range map[string]string{
		"unknown kind":        `INSERT INTO specialist_jobs ` + cols + `) VALUES ('shell', 'queued', 'operator', 'user', 's', '{}', 1)`,
		"unknown state":       `INSERT INTO specialist_jobs ` + cols + `) VALUES ('inventory', 'waiting', 'operator', 'user', 's', '{}', 1)`,
		"unknown seat":        `INSERT INTO specialist_jobs ` + cols + `) VALUES ('inventory', 'queued', 'captain', 'user', 's', '{}', 1)`,
		"empty actor kind":    `INSERT INTO specialist_jobs ` + cols + `) VALUES ('inventory', 'queued', 'operator', '', 's', '{}', 1)`,
		"empty subject":       `INSERT INTO specialist_jobs ` + cols + `) VALUES ('inventory', 'queued', 'operator', 'user', '', '{}', 1)`,
		"unknown verdict":     `INSERT INTO specialist_jobs ` + cols + `, verdict, result, completed_at) VALUES ('draft', 'completed', 'operator', 'user', 's', '{}', 1, 'maybe', '{}', now())`,
		"completed no result": `INSERT INTO specialist_jobs ` + cols + `, verdict, completed_at) VALUES ('draft', 'completed', 'operator', 'user', 's', '{}', 1, 'pass', now())`,
		"queued with verdict": `INSERT INTO specialist_jobs ` + cols + `, verdict, result, completed_at) VALUES ('draft', 'queued', 'operator', 'user', 's', '{}', 1, 'pass', '{}', now())`,
		"running no nonce":    `INSERT INTO specialist_jobs ` + cols + `, started_at) VALUES ('inventory', 'running', 'operator', 'user', 's', '{}', 1, now())`,
		"running no start":    `INSERT INTO specialist_jobs ` + cols + `, execution_nonce) VALUES ('inventory', 'running', 'operator', 'user', 's', '{}', 1, 'n')`,
		"no inputs":           `INSERT INTO specialist_jobs (kind, state, requester_seat, requester_actor_kind, requester_subject, requested_sequence) VALUES ('inventory', 'queued', 'operator', 'user', 's', 1)`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s accepted, want a constraint violation", name)
		}
	}

	var survivor uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&survivor); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	downThrough(t, url, "0103")

	var tables, survivors int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_name = 'specialist_jobs'),
  (SELECT count(*) FROM runs WHERE id = $1)`, survivor).Scan(&tables, &survivors); err != nil {
		t.Fatalf("read back after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("specialist_jobs tables after rolling back 0103 = %d, want 0", tables)
	}
	if survivors != 1 {
		t.Errorf("runs row after rolling back 0103 = %d, want 1 (untouched)", survivors)
	}
}

// TestMigrateDown_SpecialistJobAttestationReversal pins 0104 (E85.15 /
// #4363): after MigrateUp specialist_jobs carries the four nullable
// attestation columns; a pre-0104-shaped row (all NULL) and a completed row
// with a known provenance are accepted, while an unknown provenance, a
// provenance on a non-completed row and a public key that is not 32 bytes are
// refused; after rolling back 0104 the columns are gone, the schema lands on
// 0103 and the job rows survive.
func TestMigrateDown_SpecialistJobAttestationReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	attestationColumns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'specialist_jobs' AND is_nullable = 'YES'
  AND column_name IN ('attestation_public_key', 'attestation_subject', 'attestation_expires_at', 'provenance')`).Scan(&n); err != nil {
			t.Fatalf("read 0104 columns: %v", err)
		}
		return n
	}
	if n := attestationColumns(); n != 4 {
		t.Fatalf("nullable attestation columns after MigrateUp = %d, want 4", n)
	}

	const cols = `(kind, state, requester_seat, requester_actor_kind, requester_subject, inputs, requested_sequence`
	const completed = `, verdict, result, completed_at`
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+`) VALUES ('inventory', 'queued', 'operator', 'user', 's', '{}', 1)`); err != nil {
		t.Fatalf("insert pre-0104-shaped row: %v — 0104 must leave it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+completed+`, provenance)
VALUES ('inventory', 'completed', 'operator', 'user', 's', '{}', 2, 'pass', '{}', now(), 'runner_attested')`); err != nil {
		t.Fatalf("insert runner_attested completed row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+completed+`)
VALUES ('inventory', 'completed', 'operator', 'user', 's', '{}', 3, 'pass', '{}', now())`); err != nil {
		t.Fatalf("insert legacy completed row (provenance NULL): %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO specialist_jobs `+cols+`, started_at, execution_nonce, attestation_public_key, attestation_subject, attestation_expires_at)
VALUES ('inventory', 'running', 'operator', 'user', 's', '{}', 4, now(), 'n', decode(repeat('ab', 32), 'hex'), 'specialist-runner/h', now())`); err != nil {
		t.Fatalf("insert running row with a 32-byte key: %v", err)
	}
	for name, sql := range map[string]string{
		"unknown provenance":   `INSERT INTO specialist_jobs ` + cols + completed + `, provenance) VALUES ('inventory', 'completed', 'operator', 'user', 's', '{}', 1, 'pass', '{}', now(), 'signed')`,
		"provenance on queued": `INSERT INTO specialist_jobs ` + cols + `, provenance) VALUES ('inventory', 'queued', 'operator', 'user', 's', '{}', 1, 'bearer')`,
		"31-byte key":          `INSERT INTO specialist_jobs ` + cols + `, attestation_public_key) VALUES ('inventory', 'queued', 'operator', 'user', 's', '{}', 1, decode(repeat('ab', 31), 'hex'))`,
		"33-byte key":          `INSERT INTO specialist_jobs ` + cols + `, attestation_public_key) VALUES ('inventory', 'queued', 'operator', 'user', 's', '{}', 1, decode(repeat('ab', 33), 'hex'))`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s accepted, want a constraint violation", name)
		}
	}

	downThrough(t, url, "0104")

	if n := attestationColumns(); n != 0 {
		t.Errorf("attestation columns after rolling back 0104 = %d, want 0", n)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM specialist_jobs`).Scan(&rows); err != nil {
		t.Fatalf("read jobs after rollback: %v — the 0103 table must survive", err)
	}
	if rows != 4 {
		t.Errorf("job rows after rolling back 0104 = %d, want 4 (untouched)", rows)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := attestationColumns(); n != 4 {
		t.Errorf("attestation columns after re-applying 0104 = %d, want 4", n)
	}
}

// TestMigrateDown_ScopeAmendmentsLapsedReversal pins 0105 (E83.64 / #4127):
// up admits status 'lapsed'; down maps every lapsed row back to an undecided
// pending row (decision fields cleared) BEFORE narrowing the CHECK, leaves the
// approved and pending rows untouched, and re-refuses 'lapsed'; re-applying up
// admits it again.
func TestMigrateDown_ScopeAmendmentsLapsedReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		 VALUES ($1, 'r', 'feature_change', 'sha', 'cli', 'running', 'local')`, runID,
	); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1, $2, 1, 'implement', 'agent', 'claude-code', 'succeeded')`,
		stageID, runID,
	); err != nil {
		t.Fatalf("seed implement stage: %v", err)
	}
	insert := func(status string, decided bool) (uuid.UUID, error) {
		id := uuid.New()
		var err error
		if decided {
			_, err = pool.Exec(ctx,
				`INSERT INTO scope_amendments (id, run_id, stage_id, paths, reason, status, decision_reason, decided_by, decided_at)
				 VALUES ($1, $2, $3, '[]'::jsonb, 'r', $4, 'why '||$4, CASE WHEN $4 = 'lapsed' THEN NULL ELSE 'github:op' END, now())`,
				id, runID, stageID, status)
		} else {
			_, err = pool.Exec(ctx,
				`INSERT INTO scope_amendments (id, run_id, stage_id, paths, reason) VALUES ($1, $2, $3, '[]'::jsonb, 'r')`,
				id, runID, stageID)
		}
		return id, err
	}
	lapsedID, err := insert("lapsed", true)
	if err != nil {
		t.Fatalf("insert lapsed row after 0105: %v", err)
	}
	approvedID, err := insert("approved", true)
	if err != nil {
		t.Fatalf("insert approved row: %v", err)
	}
	pendingID, err := insert("pending", false)
	if err != nil {
		t.Fatalf("insert pending row: %v", err)
	}

	type row struct {
		status    string
		reason    *string
		decidedBy *string
		decided   bool
	}
	read := func(id uuid.UUID) row {
		t.Helper()
		var r row
		if err := pool.QueryRow(ctx,
			`SELECT status, decision_reason, decided_by, decided_at IS NOT NULL FROM scope_amendments WHERE id = $1`, id,
		).Scan(&r.status, &r.reason, &r.decidedBy, &r.decided); err != nil {
			t.Fatalf("read amendment %s: %v", id, err)
		}
		return r
	}

	downThrough(t, url, "0105")

	if got := read(lapsedID); got.status != "pending" || got.reason != nil || got.decidedBy != nil || got.decided {
		t.Errorf("lapsed row after rolling back 0105 = %+v, want pending with decision_reason/decided_by/decided_at NULL", got)
	}
	if got := read(approvedID); got.status != "approved" || got.reason == nil || *got.reason != "why approved" ||
		got.decidedBy == nil || *got.decidedBy != "github:op" || !got.decided {
		t.Errorf("approved row after rolling back 0105 = %+v, want it untouched", got)
	}
	if got := read(pendingID); got.status != "pending" || got.reason != nil || got.decided {
		t.Errorf("pending row after rolling back 0105 = %+v, want it untouched", got)
	}
	_, err = insert("lapsed", true)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "scope_amendments_status_check" {
		t.Errorf("insert status 'lapsed' after rolling back 0105: err = %v, want a scope_amendments_status_check violation", err)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if _, err := insert("lapsed", true); err != nil {
		t.Errorf("insert status 'lapsed' after re-applying 0105: %v", err)
	}
}

// TestMigrateDown_CampaignExpediteDispatchHoldReversal pins 0106 (E83.100 /
// #4234): after MigrateUp campaign_item_expedites and campaign_dispatch_holds
// exist with their CHECKs (a known kind, a non-empty workflow, expires_at >
// held_at), the hold PK admits ONE hold per campaign, a NEGATIVE
// queue_position is legal (0074 has no CHECK, which the expedited head
// position relies on) and both rows cascade with their campaign; after
// rolling back 0106 both tables are gone, the schema lands on 0105 and the
// campaign and item rows survive.
func TestMigrateDown_CampaignExpediteDispatchHoldReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	seedCampaign := func() (uuid.UUID, uuid.UUID) {
		t.Helper()
		campaignID, itemID := uuid.New(), uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref) VALUES ($1, 'o/r', 'issue:1')`, campaignID); err != nil {
			t.Fatalf("seed campaign: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO campaign_items (id, campaign_id, issue_ref, queue_position) VALUES ($1, $2, 'issue:2', -1)`,
			itemID, campaignID); err != nil {
			t.Fatalf("seed item at a negative queue_position: %v — the expedited head position needs it legal", err)
		}
		return campaignID, itemID
	}
	campaignID, itemID := seedCampaign()

	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_item_expedites (item_id, campaign_id, kind, workflow, reason) VALUES ($1, $2, 'hotfix', 'hotfix_change', 'prod down')`,
		itemID, campaignID); err != nil {
		t.Fatalf("insert expedite row after MigrateUp: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_dispatch_holds (campaign_id, hotfix_item_id, held_at, expires_at) VALUES ($1, $2, now(), now() + interval '2 hours')`,
		campaignID, itemID); err != nil {
		t.Fatalf("insert dispatch hold after MigrateUp: %v", err)
	}
	var pgErr *pgconn.PgError
	for name, tc := range map[string]struct {
		sql        string
		constraint string
	}{
		"unknown kind": {
			`INSERT INTO campaign_item_expedites (item_id, campaign_id, kind, workflow) VALUES ($1, $2, 'urgent', 'w')`,
			"campaign_item_expedites_kind_check",
		},
		"empty workflow": {
			`INSERT INTO campaign_item_expedites (item_id, campaign_id, kind, workflow) VALUES ($1, $2, 'hotfix', '')`,
			"campaign_item_expedites_workflow_check",
		},
		"expires_at not after held_at": {
			`INSERT INTO campaign_dispatch_holds (campaign_id, hotfix_item_id, held_at, expires_at) VALUES ($1, $2, now(), now())`,
			"campaign_dispatch_holds_window_check",
		},
	} {
		// A fresh campaign + item per case, so the PK never masks the CHECK.
		c, i := seedCampaign()
		args := []any{i, c}
		if strings.Contains(tc.sql, "campaign_dispatch_holds") {
			args = []any{c, i}
		}
		_, err := pool.Exec(ctx, tc.sql, args...)
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != tc.constraint {
			t.Errorf("%s: err = %v, want a %s violation", name, err, tc.constraint)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_dispatch_holds (campaign_id, hotfix_item_id, held_at, expires_at) VALUES ($1, $2, now(), now() + interval '1 hour')`,
		campaignID, itemID); !errors.As(err, &pgErr) || pgErr.ConstraintName != "campaign_dispatch_holds_pkey" {
		t.Errorf("second hold on one campaign: err = %v, want a campaign_dispatch_holds_pkey violation", err)
	}

	// Cascade: deleting a campaign removes its expedite and hold rows.
	cascadeCampaign, cascadeItem := seedCampaign()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_item_expedites (item_id, campaign_id, kind, workflow) VALUES ($1, $2, 'hotfix', 'w')`,
		cascadeItem, cascadeCampaign); err != nil {
		t.Fatalf("insert cascade expedite: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_dispatch_holds (campaign_id, hotfix_item_id, held_at, expires_at) VALUES ($1, $2, now(), now() + interval '1 hour')`,
		cascadeCampaign, cascadeItem); err != nil {
		t.Fatalf("insert cascade hold: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM campaigns WHERE id = $1`, cascadeCampaign); err != nil {
		t.Fatalf("delete cascade campaign: %v", err)
	}
	var leftExpedites, leftHolds int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM campaign_item_expedites WHERE campaign_id = $1),
  (SELECT count(*) FROM campaign_dispatch_holds WHERE campaign_id = $1)`, cascadeCampaign).Scan(&leftExpedites, &leftHolds); err != nil {
		t.Fatalf("read cascade: %v", err)
	}
	if leftExpedites != 0 || leftHolds != 0 {
		t.Errorf("after deleting the campaign: expedites=%d holds=%d, want 0/0 (ON DELETE CASCADE)", leftExpedites, leftHolds)
	}

	downThrough(t, url, "0106")

	var tables, items int
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM information_schema.tables WHERE table_name IN ('campaign_item_expedites', 'campaign_dispatch_holds')),
  (SELECT count(*) FROM campaign_items WHERE id = $1 AND queue_position = -1)`, itemID).Scan(&tables, &items); err != nil {
		t.Fatalf("read back after rollback: %v", err)
	}
	if tables != 0 {
		t.Errorf("0106 tables after rolling back 0106 = %d, want 0", tables)
	}
	if items != 1 {
		t.Errorf("expedited item after rolling back 0106 = %d, want 1 (an ordinary item at its position)", items)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if !tableExists(t, url, "campaign_item_expedites") || !tableExists(t, url, "campaign_dispatch_holds") {
		t.Error("0106 tables missing after re-applying 0106")
	}
}

// TestMigrateDown_MergeQueueIntentReversal pins 0107 (ADR-093 D2 / #4295):
// after MigrateUp merge_candidate_queue_entries carries a nullable
// TIMESTAMPTZ merge_intent_at (NULL by default, so a pre-0107-shaped insert
// records no intent); after rolling back through 0107 the column is gone,
// the schema lands on 0106, and the 0101 rows survive; MigrateUp again
// restores the column.
func TestMigrateDown_MergeQueueIntentReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	intentColumn := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'merge_intent_at'
  AND is_nullable = 'YES' AND data_type = 'timestamp with time zone'`).Scan(&n); err != nil {
			t.Fatalf("read 0107 column: %v", err)
		}
		return n
	}
	if n := intentColumn(); n != 1 {
		t.Fatalf("nullable TIMESTAMPTZ merge_intent_at columns after MigrateUp = %d, want 1", n)
	}

	var runID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, runID); err != nil {
		t.Fatalf("insert pre-0107-shaped row: %v — 0107 must leave it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, eject_reason, anchored_head_sha, settled_at, merge_intent_at)
VALUES ($1, 'o/r', 'main', 'dropped', 'pr_closed', 'h0', now(), now())`, runID); err != nil {
		t.Fatalf("insert a row carrying merge intent: %v", err)
	}
	var nullIntent int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE state = 'held' AND merge_intent_at IS NULL`).Scan(&nullIntent); err != nil {
		t.Fatalf("read default intent: %v", err)
	}
	if nullIntent != 1 {
		t.Errorf("held rows with NULL merge_intent_at = %d, want 1 (no default, no backfill)", nullIntent)
	}

	downThrough(t, url, "0107")

	if n := intentColumn(); n != 0 {
		t.Errorf("merge_intent_at columns after rolling back 0107 = %d, want 0", n)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE run_id = $1`, runID).Scan(&rows); err != nil {
		t.Fatalf("read entries after rollback: %v — the 0101 table must survive", err)
	}
	if rows != 2 {
		t.Errorf("queue rows after rolling back 0107 = %d, want 2 (untouched)", rows)
	}
	// The rollback lands on 0106 (#4234's campaign expedite/dispatch-hold
	// migration), so its tables must survive the 0107 revert.
	var expediteTables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables
WHERE table_name IN ('campaign_item_expedites', 'campaign_dispatch_holds')`).Scan(&expediteTables); err != nil {
		t.Fatalf("read 0106 tables after rolling back 0107: %v", err)
	}
	if expediteTables != 2 {
		t.Errorf("0106 campaign tables after rolling back 0107 = %d, want 2 (untouched)", expediteTables)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := intentColumn(); n != 1 {
		t.Errorf("merge_intent_at columns after re-applying 0107 = %d, want 1", n)
	}
}

// TestMigrateDown_MergeQueueIntentSequenceEpochReversal pins 0108 (ADR-093
// slice 2 / #4296): after MigrateUp merge_candidate_queue_entries carries a
// nullable BIGINT merge_intent_sequence and a NOT NULL admission_epoch
// defaulting to 0 (a pre-0108-shaped insert reads epoch 0, no sequence), and
// merge_dispatch_claims refuses a second claim for one run (the D1 UNIQUE
// run_id). After rolling back through 0108 the columns and the ledger are
// gone, the schema lands on 0107 (merge_intent_at survives) and the queue
// rows survive; MigrateUp again restores both.
func TestMigrateDown_MergeQueueIntentSequenceEpochReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND data_type = 'bigint' AND (
  (column_name = 'merge_intent_sequence' AND is_nullable = 'YES') OR
  (column_name = 'admission_epoch' AND is_nullable = 'NO' AND column_default = '0'))`).Scan(&n); err != nil {
			t.Fatalf("read 0108 columns: %v", err)
		}
		return n
	}
	if n := columns(); n != 2 {
		t.Fatalf("0108 columns after MigrateUp = %d, want 2", n)
	}
	if !tableExists(t, url, "merge_dispatch_claims") {
		t.Fatal("merge_dispatch_claims missing after MigrateUp")
	}

	var runID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, runID); err != nil {
		t.Fatalf("insert pre-0108-shaped row: %v — 0108 must leave it insertable", err)
	}
	var epoch int64
	var seqNull bool
	if err := pool.QueryRow(ctx, `SELECT admission_epoch, merge_intent_sequence IS NULL FROM merge_candidate_queue_entries WHERE run_id = $1`, runID).
		Scan(&epoch, &seqNull); err != nil {
		t.Fatalf("read defaults: %v", err)
	}
	if epoch != 0 || !seqNull {
		t.Errorf("pre-0108-shaped row: admission_epoch = %d, sequence NULL = %v; want 0, true (no backfill)", epoch, seqNull)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, 'dispatched', 'queue', 'h1')`, runID); err != nil {
		t.Fatalf("first dispatch claim: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, 'dispatched', 'inline', 'h1')`, runID); err == nil {
		t.Error("a second dispatch claim for one run was accepted; want the UNIQUE run_id refusal (approval condition D1)")
	}

	downThrough(t, url, "0108")

	if n := columns(); n != 0 {
		t.Errorf("0108 columns after rolling back 0108 = %d, want 0", n)
	}
	if tableExists(t, url, "merge_dispatch_claims") {
		t.Error("merge_dispatch_claims survived rolling back 0108")
	}
	var rows, intentCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE run_id = $1`, runID).Scan(&rows); err != nil {
		t.Fatalf("read entries after rollback: %v — the 0101 table must survive", err)
	}
	if rows != 1 {
		t.Errorf("queue rows after rolling back 0108 = %d, want 1 (untouched)", rows)
	}
	// The rollback lands on 0107, so its merge_intent_at column survives.
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'merge_intent_at'`).Scan(&intentCols); err != nil {
		t.Fatalf("read 0107 column after rolling back 0108: %v", err)
	}
	if intentCols != 1 {
		t.Errorf("merge_intent_at columns after rolling back 0108 = %d, want 1 (0107 untouched)", intentCols)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := columns(); n != 2 {
		t.Errorf("0108 columns after re-applying 0108 = %d, want 2", n)
	}
	if !tableExists(t, url, "merge_dispatch_claims") {
		t.Error("merge_dispatch_claims missing after re-applying 0108")
	}
}

// TestMigrateDown_MergeQueueYieldReversal pins 0109 (ADR-112 R3 / #4632):
// after MigrateUp merge_candidate_queue_entries carries the four nullable
// yield columns (a pre-0109-shaped insert carries no marker), a held row
// accepts a complete marker, a LIVE row carrying one is refused, and a
// half-set or empty-reason marker is refused. After rolling back through 0109
// the columns are gone, the schema lands on 0108 (admission_epoch survives)
// and the queue rows survive, the marked one as a plain held row; MigrateUp
// again restores the columns and the live-row refusal.
func TestMigrateDown_MergeQueueYieldReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND is_nullable = 'YES' AND (
  (column_name IN ('yield_reason', 'yield_detail') AND data_type = 'text') OR
  (column_name IN ('yielded_at', 'approval_wait_started_at') AND data_type = 'timestamp with time zone'))`).Scan(&n); err != nil {
			t.Fatalf("read 0109 columns: %v", err)
		}
		return n
	}
	if n := columns(); n != 4 {
		t.Fatalf("0109 columns after MigrateUp = %d, want 4", n)
	}

	seedRun := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return id
	}
	plainRun, markedRun, liveRun := seedRun(), seedRun(), seedRun()
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, plainRun); err != nil {
		t.Fatalf("insert pre-0109-shaped row: %v — 0109 must leave it insertable", err)
	}
	var markerNull bool
	if err := pool.QueryRow(ctx, `SELECT yield_reason IS NULL AND yield_detail IS NULL AND yielded_at IS NULL AND approval_wait_started_at IS NULL
FROM merge_candidate_queue_entries WHERE run_id = $1`, plainRun).Scan(&markerNull); err != nil {
		t.Fatalf("read defaults: %v", err)
	}
	if !markerNull {
		t.Error("pre-0109-shaped row carries a yield column; want all four NULL (no backfill)")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, anchored_head_sha, yield_reason, yield_detail, yielded_at, approval_wait_started_at)
VALUES ($1, 'o/r', 'main', 'held', 'h2', 'forge_approval_absent', 'no approval', now(), now())`, markedRun); err != nil {
		t.Fatalf("insert marked held row: %v — a held row must accept a complete marker", err)
	}
	refused := []struct{ name, sql string }{
		{"a live row carrying a marker", `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, admitted_at, anchored_head_sha, yield_reason, yielded_at)
VALUES ($1, 'o/r', 'main', 'live', now(), 'h3', 'forge_approval_absent', now())`},
		{"yielded_at without a reason", `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, anchored_head_sha, yielded_at)
VALUES ($1, 'o/r', 'main', 'held', 'h3', now())`},
		{"a reason without yielded_at", `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, anchored_head_sha, yield_reason)
VALUES ($1, 'o/r', 'main', 'held', 'h3', 'forge_approval_absent')`},
		{"an empty reason", `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, anchored_head_sha, yield_reason, yielded_at)
VALUES ($1, 'o/r', 'main', 'held', 'h3', '', now())`},
	}
	for _, tc := range refused {
		if _, err := pool.Exec(ctx, tc.sql, liveRun); err == nil {
			t.Errorf("%s was accepted; want the 0109 CHECK refusal", tc.name)
		}
	}

	downThrough(t, url, "0109")

	if n := columns(); n != 0 {
		t.Errorf("0109 columns after rolling back 0109 = %d, want 0", n)
	}
	var rows, epochCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE run_id IN ($1, $2)`, plainRun, markedRun).Scan(&rows); err != nil {
		t.Fatalf("read entries after rollback: %v — the 0101 table must survive", err)
	}
	if rows != 2 {
		t.Errorf("queue rows after rolling back 0109 = %d, want 2 (untouched)", rows)
	}
	// The rollback lands on 0108, so its admission_epoch column survives.
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'admission_epoch'`).Scan(&epochCols); err != nil {
		t.Fatalf("read 0108 column after rolling back 0109: %v", err)
	}
	if epochCols != 1 {
		t.Errorf("admission_epoch columns after rolling back 0109 = %d, want 1 (0108 untouched)", epochCols)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := columns(); n != 4 {
		t.Errorf("0109 columns after re-applying 0109 = %d, want 4", n)
	}
	if _, err := pool.Exec(ctx, refused[0].sql, liveRun); err == nil {
		t.Error("a live row carrying a marker was accepted after re-applying 0109; want the CHECK refusal")
	}
}

// TestMigrateDown_RefinementDraftsRepoReversal pins 0110 (ADR-114 / #4642,
// E89.25 / #4626): after MigrateUp refinement_drafts carries a nullable TEXT
// repo column, a pre-0110-shaped insert reads it back NULL (no default, no
// backfill) and a repo-scoped insert reads its repo back. After rolling back
// through 0110 the column is gone, the draft rows survive and the schema
// lands on 0109 (its merge-queue yield columns survive); MigrateUp again restores it.
func TestMigrateDown_RefinementDraftsRepoReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	repoColumn := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'refinement_drafts' AND column_name = 'repo'
  AND is_nullable = 'YES' AND data_type = 'text' AND column_default IS NULL`).Scan(&n); err != nil {
			t.Fatalf("read 0110 column: %v", err)
		}
		return n
	}
	if n := repoColumn(); n != 1 {
		t.Fatalf("nullable TEXT refinement_drafts.repo columns after MigrateUp = %d, want 1", n)
	}

	sessionID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO refinement_drafts (id, session_id, brief, draft)
VALUES (gen_random_uuid(), $1, 'b', '{}')`, sessionID); err != nil {
		t.Fatalf("insert pre-0110-shaped draft: %v — 0110 must leave it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO refinement_drafts (id, session_id, brief, draft, repo)
VALUES (gen_random_uuid(), $1, 'b', '{}', 'acme/widgets')`, sessionID); err != nil {
		t.Fatalf("insert repo-scoped draft: %v", err)
	}
	var nullRepo, scoped int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE repo IS NULL), count(*) FILTER (WHERE repo = 'acme/widgets')
FROM refinement_drafts WHERE session_id = $1`, sessionID).Scan(&nullRepo, &scoped); err != nil {
		t.Fatalf("read repo values: %v", err)
	}
	if nullRepo != 1 || scoped != 1 {
		t.Errorf("drafts with NULL repo = %d, with acme/widgets = %d; want 1, 1 (no default, no backfill)", nullRepo, scoped)
	}

	downThrough(t, url, "0110")

	if n := repoColumn(); n != 0 {
		t.Errorf("refinement_drafts.repo columns after rolling back 0110 = %d, want 0", n)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM refinement_drafts WHERE session_id = $1`, sessionID).Scan(&rows); err != nil {
		t.Fatalf("read drafts after rollback: %v — the 0046 table must survive", err)
	}
	if rows != 2 {
		t.Errorf("draft rows after rolling back 0110 = %d, want 2 (untouched)", rows)
	}
	// The rollback lands on 0109, so its merge-queue yield columns survive.
	var yieldCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'yield_reason'`).Scan(&yieldCols); err != nil {
		t.Fatalf("read 0109 column after rolling back 0110: %v", err)
	}
	if yieldCols != 1 {
		t.Errorf("yield_reason columns after rolling back 0110 = %d, want 1 (0109 untouched)", yieldCols)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := repoColumn(); n != 1 {
		t.Errorf("refinement_drafts.repo columns after re-applying 0110 = %d, want 1", n)
	}
}

// TestMigrateDown_MergeQueueOrderKeyReversal pins 0111 (ADR-093 slice 3 /
// #4297): after MigrateUp merge_candidate_queue_entries carries a nullable
// TIMESTAMPTZ order_key with no default, a pre-0111-shaped insert reads it
// back NULL (no backfill) and a promoted row reads its key back. After rolling
// back through 0111 the column is gone, the queue rows survive and the schema
// lands on 0110 (refinement_drafts.repo survives); MigrateUp again restores it.
func TestMigrateDown_MergeQueueOrderKeyReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	orderKeyColumn := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'order_key'
  AND is_nullable = 'YES' AND data_type = 'timestamp with time zone' AND column_default IS NULL`).Scan(&n); err != nil {
			t.Fatalf("read 0111 column: %v", err)
		}
		return n
	}
	if n := orderKeyColumn(); n != 1 {
		t.Fatalf("nullable TIMESTAMPTZ order_key columns after MigrateUp = %d, want 1", n)
	}

	var plainRun, promotedRun uuid.UUID
	for _, id := range []*uuid.UUID{&plainRun, &promotedRun} {
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, plainRun); err != nil {
		t.Fatalf("insert pre-0111-shaped row: %v — 0111 must leave it insertable", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, order_key)
VALUES ($1, 'o/r', 'main', 'held', 'h2', now() - interval '1 hour')`, promotedRun); err != nil {
		t.Fatalf("insert promoted row: %v", err)
	}
	var nullKeys, setKeys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE order_key IS NULL), count(*) FILTER (WHERE order_key IS NOT NULL)
FROM merge_candidate_queue_entries WHERE run_id IN ($1, $2)`, plainRun, promotedRun).Scan(&nullKeys, &setKeys); err != nil {
		t.Fatalf("read order keys: %v", err)
	}
	if nullKeys != 1 || setKeys != 1 {
		t.Errorf("rows with NULL order_key = %d, set = %d; want 1, 1 (no default, no backfill)", nullKeys, setKeys)
	}

	downThrough(t, url, "0111")

	if n := orderKeyColumn(); n != 0 {
		t.Errorf("order_key columns after rolling back 0111 = %d, want 0", n)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE run_id IN ($1, $2)`, plainRun, promotedRun).Scan(&rows); err != nil {
		t.Fatalf("read entries after rollback: %v — the 0101 table must survive", err)
	}
	if rows != 2 {
		t.Errorf("queue rows after rolling back 0111 = %d, want 2 (untouched)", rows)
	}
	// The rollback lands on 0110, so its refinement_drafts.repo column survives.
	var repoCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'refinement_drafts' AND column_name = 'repo'`).Scan(&repoCols); err != nil {
		t.Fatalf("read 0110 column after rolling back 0111: %v", err)
	}
	if repoCols != 1 {
		t.Errorf("refinement_drafts.repo columns after rolling back 0111 = %d, want 1 (0110 untouched)", repoCols)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if n := orderKeyColumn(); n != 1 {
		t.Errorf("order_key columns after re-applying 0111 = %d, want 1", n)
	}
}

// TestMigrateDown_ReviewConcernsOutcomeRollupReversal pins 0112 (E94.1 /
// #4692): after MigrateUp review_concerns carries outcome TEXT NOT NULL with an
// empty-string default and a nullable UUID rolled_up_from, a pre-0112-shaped
// insert reads back an empty outcome and a NULL rolled_up_from, and
// review_concerns_rolled_up_once_idx refuses a second (run_id, rolled_up_from)
// row while allowing many NULLs. Rolling back through 0112 drops both columns
// and the index, keeps the rows, and lands on 0111
// (merge_candidate_queue_entries.order_key survives); MigrateUp again restores
// them.
func TestMigrateDown_ReviewConcernsOutcomeRollupReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columns := func() (outcome, rolledUp int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT
  count(*) FILTER (WHERE column_name = 'outcome' AND data_type = 'text' AND is_nullable = 'NO' AND column_default LIKE '''''::text%'),
  count(*) FILTER (WHERE column_name = 'rolled_up_from' AND data_type = 'uuid' AND is_nullable = 'YES' AND column_default IS NULL)
FROM information_schema.columns WHERE table_name = 'review_concerns'`).Scan(&outcome, &rolledUp); err != nil {
			t.Fatalf("read 0112 columns: %v", err)
		}
		return outcome, rolledUp
	}
	index := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'review_concerns_rolled_up_once_idx'`).Scan(&n); err != nil {
			t.Fatalf("read 0112 index: %v", err)
		}
		return n
	}
	if o, r := columns(); o != 1 || r != 1 {
		t.Fatalf("outcome / rolled_up_from columns after MigrateUp = %d / %d, want 1 / 1 (TEXT NOT NULL DEFAULT '', nullable UUID)", o, r)
	}
	if n := index(); n != 1 {
		t.Fatalf("review_concerns_rolled_up_once_idx after MigrateUp = %d, want 1", n)
	}

	var runID, stageID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'acme-widgets/storefront', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, 1, 'implement', 'agent', 'fishhawk/runner@v1', 'pending') RETURNING id`, runID).Scan(&stageID); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	insert := func(rolledUpFrom *uuid.UUID) error {
		_, err := pool.Exec(ctx, `INSERT INTO review_concerns (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, note, rolled_up_from)
VALUES (gen_random_uuid(), $1, $2, 'implement', 1, 'high', 'n', $3)`, runID, stageID, rolledUpFrom)
		return err
	}
	// Pre-0112-shaped insert: neither new column named.
	var legacyOutcome string
	var legacyRolled *uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO review_concerns (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, note)
VALUES (gen_random_uuid(), $1, $2, 'implement', 1, 'high', 'legacy') RETURNING outcome, rolled_up_from`, runID, stageID).Scan(&legacyOutcome, &legacyRolled); err != nil {
		t.Fatalf("insert pre-0112-shaped row: %v — 0112 must leave it insertable", err)
	}
	if legacyOutcome != "" || legacyRolled != nil {
		t.Errorf("pre-0112-shaped row reads outcome=%q rolled_up_from=%v, want empty / NULL", legacyOutcome, legacyRolled)
	}
	for i := 0; i < 2; i++ {
		if err := insert(nil); err != nil {
			t.Fatalf("insert NULL rolled_up_from #%d: %v — NULLs must never conflict", i, err)
		}
	}
	src := uuid.New()
	if err := insert(&src); err != nil {
		t.Fatalf("insert first copy: %v", err)
	}
	if err := insert(&src); err == nil {
		t.Error("a second (run_id, rolled_up_from) row was accepted; review_concerns_rolled_up_once_idx must refuse it")
	}
	var rowsBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM review_concerns WHERE run_id = $1`, runID).Scan(&rowsBefore); err != nil {
		t.Fatal(err)
	}

	downThrough(t, url, "0112")

	if o, r := columns(); o != 0 || r != 0 {
		t.Errorf("outcome / rolled_up_from columns after rolling back 0112 = %d / %d, want 0 / 0", o, r)
	}
	if n := index(); n != 0 {
		t.Errorf("review_concerns_rolled_up_once_idx after rolling back 0112 = %d, want 0", n)
	}
	var rowsAfter int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM review_concerns WHERE run_id = $1`, runID).Scan(&rowsAfter); err != nil {
		t.Fatalf("read concerns after rollback: %v", err)
	}
	if rowsAfter != rowsBefore {
		t.Errorf("review_concerns rows after rolling back 0112 = %d, want %d (untouched)", rowsAfter, rowsBefore)
	}
	var orderKey int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name = 'order_key'`).Scan(&orderKey); err != nil {
		t.Fatalf("read 0111 column after rolling back 0112: %v", err)
	}
	if orderKey != 1 {
		t.Errorf("merge_candidate_queue_entries.order_key after rolling back 0112 = %d, want 1 (0111 untouched)", orderKey)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if o, r := columns(); o != 1 || r != 1 {
		t.Errorf("outcome / rolled_up_from after re-applying 0112 = %d / %d, want 1 / 1", o, r)
	}
	if n := index(); n != 1 {
		t.Errorf("review_concerns_rolled_up_once_idx after re-applying 0112 = %d, want 1", n)
	}
}

// TestMigrateDown_CampaignsRunnerKindReversal pins 0113 (#4485): MigrateUp
// adds campaigns.runner_kind, rolling back through 0113 drops it while the
// campaigns table survives, and a row written BEFORE the column existed reads
// back empty (never NULL) once 0113 is re-applied — the not-recorded default every
// pre-existing campaign takes.
func TestMigrateDown_CampaignsRunnerKindReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	runnerKindColumn := func() int {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_name = 'campaigns' AND column_name = 'runner_kind'`).Scan(&n); err != nil {
			t.Fatalf("query campaigns.runner_kind: %v", err)
		}
		return n
	}

	if n := runnerKindColumn(); n != 1 {
		t.Errorf("campaigns.runner_kind count after MigrateUp = %d, want 1 (0113 added it)", n)
	}

	downThrough(t, url, "0113")
	if n := runnerKindColumn(); n != 0 {
		t.Errorf("campaigns.runner_kind count after MigrateDown = %d, want 0 (0113 reverted)", n)
	}
	var campaignsTable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'campaigns'`).Scan(&campaignsTable); err != nil {
		t.Fatalf("query campaigns table: %v", err)
	}
	if campaignsTable != 1 {
		t.Errorf("'campaigns' table count after MigrateDown = %d, want 1 (0113 is an ALTER)", campaignsTable)
	}

	// A pre-0113 row, inserted without the column, takes the DEFAULT when 0113
	// is re-applied.
	id := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'acme/widgets', 'issue:1', 'pending')`, id); err != nil {
		t.Fatalf("insert pre-0113 campaign: %v", err)
	}
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	var rk *string
	if err := pool.QueryRow(ctx, `SELECT runner_kind FROM campaigns WHERE id = $1`, id).Scan(&rk); err != nil {
		t.Fatalf("read runner_kind of pre-0113 campaign: %v", err)
	}
	if rk == nil || *rk != "" {
		t.Errorf("pre-0113 campaign runner_kind after re-applying 0113 = %v, want '' (not recorded, never NULL)", rk)
	}
}

// TestIsTransientPGRefusal: isTransientPGRefusal identifies the retryable
// server refusals (also through a connect error's wrap) and nothing else — of
// the 42501s only the terminate-process refusal (#5820), never a bare one or the
// ownership check; the drop's wider retry policy, which adds the connect-level class, is
// isRetryableRawDropErr (TestIsRetryableRawDropErr).
func TestIsTransientPGRefusal(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"53300", "57P03", "55006"} {
		if err := fmt.Errorf("connect: %w", &pgconn.PgError{Code: code}); !isTransientPGRefusal(err) {
			t.Errorf("wrapped SQLSTATE %s: got false, want true", code)
		}
	}
	terminate := &pgconn.PgError{Code: "42501", Message: pgTerminateProcessDenied}
	if err := fmt.Errorf("drop: %w", terminate); !isTransientPGRefusal(err) {
		t.Errorf("wrapped terminate-process 42501: got false, want true")
	}
	for _, err := range []error{
		nil,
		errors.New("dial unix: no such file"),
		&pgconn.PgError{Code: "42501"},
		&pgconn.PgError{Code: "42501", Message: "must be owner of database fh_raw_x"},
	} {
		if isTransientPGRefusal(err) {
			t.Errorf("%v: got true, want false", err)
		}
	}
}

// TestMigrateDown_ReviewConcernsJudgementReversal pins 0114 (E94.2 phase 1 /
// #4693, ADR-117 D1): a row inserted at 0113 (before the judgement columns
// exist) reads judgement 'unlabelled' after MigrateUp — the column DEFAULT is
// the ONLY source of that value, because nothing ever writes it — with the
// three flags false, actor kind and tradeoff_cost empty, duplicate_of NULL and
// its outcome untouched; rolling 0114 back drops the seven columns and keeps
// every row.
func TestMigrateDown_ReviewConcernsJudgementReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'review_concerns' AND column_name IN
  ('judgement', 'judgement_actor_kind', 'judgement_delegated', 'judgement_bulk', 'judgement_backfill', 'tradeoff_cost', 'duplicate_of')`).Scan(&n); err != nil {
			t.Fatalf("read 0114 columns: %v", err)
		}
		return n
	}
	if n := columns(); n != 7 {
		t.Fatalf("0114 columns after MigrateUp = %d, want 7", n)
	}

	// Land on 0113 and insert a row the judgement columns do not exist for yet.
	downThrough(t, url, "0114")
	if n := columns(); n != 0 {
		t.Fatalf("0114 columns at 0113 = %d, want 0", n)
	}
	var runID, stageID, rowID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'acme-widgets/storefront', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, 1, 'implement', 'agent', 'fishhawk/runner@v1', 'pending') RETURNING id`, runID).Scan(&stageID); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO review_concerns (id, run_id, stage_id, stage_kind, origin_review_sequence, severity, note, outcome)
VALUES (gen_random_uuid(), $1, $2, 'implement', 1, 'high', 'legacy', 'carried') RETURNING id`, runID, stageID).Scan(&rowID); err != nil {
		t.Fatalf("insert pre-0114-shaped row: %v", err)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp over the pre-0114 row: %v", err)
	}
	var (
		judgement, actorKind, cost, outcome string
		delegated, bulk, backfill           bool
		duplicateOf                         *uuid.UUID
	)
	if err := pool.QueryRow(ctx, `SELECT judgement, judgement_actor_kind, judgement_delegated, judgement_bulk, judgement_backfill, tradeoff_cost, duplicate_of, outcome
FROM review_concerns WHERE id = $1`, rowID).Scan(&judgement, &actorKind, &delegated, &bulk, &backfill, &cost, &duplicateOf, &outcome); err != nil {
		t.Fatalf("read the pre-0114 row after MigrateUp: %v", err)
	}
	if judgement != "unlabelled" {
		t.Errorf("pre-0114 row judgement = %q, want unlabelled (the column default)", judgement)
	}
	if actorKind != "" || delegated || bulk || backfill || cost != "" || duplicateOf != nil {
		t.Errorf("pre-0114 row reads actor_kind=%q delegated=%v bulk=%v backfill=%v tradeoff_cost=%q duplicate_of=%v, want empty / false / NULL",
			actorKind, delegated, bulk, backfill, cost, duplicateOf)
	}
	if outcome != "carried" {
		t.Errorf("pre-0114 row outcome = %q, want carried (0114 never touches outcome)", outcome)
	}

	downThrough(t, url, "0114")
	if n := columns(); n != 0 {
		t.Errorf("0114 columns after rolling back 0114 = %d, want 0", n)
	}
	var survived int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM review_concerns WHERE id = $1 AND outcome = 'carried'`, rowID).Scan(&survived); err != nil {
		t.Fatalf("read the row after rolling back 0114: %v", err)
	}
	if survived != 1 {
		t.Errorf("rows with the pre-0114 id + outcome after rollback = %d, want 1 (rollback keeps every row)", survived)
	}
}

// TestMigrateDown_MergeQueueGateWaitReversal pins 0115 (docs/adr/112
// Amendment A3 / #4780): after MigrateUp merge_candidate_queue_entries
// carries the seven merge-gate columns with defaults a pre-0115-shaped insert
// satisfies (revision 0, no row-4 flag, no gate window, a full budget of 3,
// no approval wait open), a token count outside [0,3] and a half-set gate
// window are refused, a pre-0115 approval anchor is backfilled as an open
// wait, and a pre-0115 forge_review_required yield is backfilled with
// row4_flag (concern fd0cf884; another reason is not). After rolling back
// through 0115 the seven columns and both CHECKs are gone and the rows
// survive.
func TestMigrateDown_MergeQueueGateWaitReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	columns := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'merge_candidate_queue_entries' AND column_name IN
  ('yield_revision', 'row4_flag', 'gate_wait_started_at', 'gate_wait_epoch', 'gate_hold_tokens',
   'gate_tokens_refilled_at', 'approval_wait_open')`).Scan(&n); err != nil {
			t.Fatalf("read 0115 columns: %v", err)
		}
		return n
	}
	checks := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname IN
  ('merge_candidate_queue_entries_gate_hold_tokens_check', 'merge_candidate_queue_entries_gate_wait_check')`).Scan(&n); err != nil {
			t.Fatalf("read 0115 constraints: %v", err)
		}
		return n
	}
	if n, c := columns(), checks(); n != 7 || c != 2 {
		t.Fatalf("0115 columns / CHECKs after MigrateUp = %d / %d, want 7 / 2", n, c)
	}

	seedRun := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return id
	}
	plainRun, otherRun := seedRun(), seedRun()
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1')`, plainRun); err != nil {
		t.Fatalf("insert pre-0115-shaped row: %v — 0115 must leave it insertable", err)
	}
	var defaults bool
	if err := pool.QueryRow(ctx, `SELECT yield_revision = 0 AND NOT row4_flag AND gate_wait_started_at IS NULL AND gate_wait_epoch IS NULL
  AND gate_hold_tokens = 3 AND gate_tokens_refilled_at IS NULL AND NOT approval_wait_open
FROM merge_candidate_queue_entries WHERE run_id = $1`, plainRun).Scan(&defaults); err != nil {
		t.Fatalf("read defaults: %v", err)
	}
	if !defaults {
		t.Error("a pre-0115-shaped row does not carry the 0115 defaults (revision 0, no flag, no window, 3 tokens, no open wait)")
	}
	for _, tc := range []struct{ name, set string }{
		{"a negative token count", `gate_hold_tokens = -1`},
		{"a token count above the budget", `gate_hold_tokens = 4`},
		{"a window start without its epoch", `gate_wait_started_at = now()`},
		{"a window epoch without its start", `gate_wait_epoch = 1`},
	} {
		if _, err := pool.Exec(ctx, `UPDATE merge_candidate_queue_entries SET `+tc.set+` WHERE run_id = $1`, plainRun); err == nil {
			t.Errorf("%s was accepted; want the 0115 CHECK refusal", tc.name)
		}
	}

	// The backfill: roll back to 0114, write a pre-0115 approval anchor, and
	// re-apply 0115: the anchor is an open wait.
	downThrough(t, url, "0115")
	if n, c := columns(), checks(); n != 0 || c != 0 {
		t.Errorf("0115 columns / CHECKs after rolling back 0115 = %d / %d, want 0 / 0", n, c)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_candidate_queue_entries WHERE run_id = $1`, plainRun).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("queue rows after rolling back 0115 = %d (%v), want 1 (untouched)", rows, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, approval_wait_started_at)
VALUES ($1, 'o/r', 'main', 'held', 'h2', now())`, otherRun); err != nil {
		t.Fatalf("insert a pre-0115 anchored row: %v", err)
	}
	// Concern fd0cf884: a pre-0115 row-4 yield (its obligation was the stored
	// reason) and a yield for another reason.
	row4Run, redRun := seedRun(), seedRun()
	if _, err := pool.Exec(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha, yield_reason, yielded_at)
VALUES ($1, 'o/r', 'main', 'held', 'h3', 'forge_review_required', now()), ($2, 'o/r', 'main', 'held', 'h4', 'merge_checks_red', now())`, row4Run, redRun); err != nil {
		t.Fatalf("insert pre-0115 yielded rows: %v", err)
	}
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	var plainOpen, anchoredOpen bool
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT approval_wait_open FROM merge_candidate_queue_entries WHERE run_id = $1),
  (SELECT approval_wait_open FROM merge_candidate_queue_entries WHERE run_id = $2)`, plainRun, otherRun).Scan(&plainOpen, &anchoredOpen); err != nil {
		t.Fatalf("read the backfill: %v", err)
	}
	if plainOpen || !anchoredOpen {
		t.Errorf("approval_wait_open after re-applying 0115 = unanchored %v / anchored %v, want false / true (backfill)", plainOpen, anchoredOpen)
	}
	var row4Flag, redFlag, plainFlag bool
	if err := pool.QueryRow(ctx, `SELECT
  (SELECT row4_flag FROM merge_candidate_queue_entries WHERE run_id = $1),
  (SELECT row4_flag FROM merge_candidate_queue_entries WHERE run_id = $2),
  (SELECT row4_flag FROM merge_candidate_queue_entries WHERE run_id = $3)`, row4Run, redRun, plainRun).Scan(&row4Flag, &redFlag, &plainFlag); err != nil {
		t.Fatalf("read the row4_flag backfill: %v", err)
	}
	if !row4Flag || redFlag || plainFlag {
		t.Errorf("row4_flag after re-applying 0115 = forge_review_required %v / merge_checks_red %v / unyielded %v, want true / false / false (an upgraded row-4 yield keeps its obligation)",
			row4Flag, redFlag, plainFlag)
	}
}

// TestMigrateDown_RunsAutoDispatchReversal pins 0116 (E88.2 / #4526, the
// ADR-104 Q3 host-dispatcher mark) in BOTH directions: runs.auto_dispatch
// EXISTS after MigrateUp as a NOT NULL boolean defaulting false, and is GONE
// after rolling back through 0116 while the runs table survives.
func TestMigrateDown_RunsAutoDispatchReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	type column struct {
		count      int
		nullable   string
		defaultSQL string
	}
	autoDispatchColumn := func() column {
		var c column
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*), coalesce(max(is_nullable), ''), coalesce(max(column_default), '')
			   FROM information_schema.columns
			  WHERE table_name = 'runs' AND column_name = 'auto_dispatch'`).Scan(&c.count, &c.nullable, &c.defaultSQL); err != nil {
			t.Fatalf("query runs.auto_dispatch: %v", err)
		}
		return c
	}

	c := autoDispatchColumn()
	if c.count != 1 {
		t.Fatalf("runs.auto_dispatch count after MigrateUp = %d, want 1 (0116 added it)", c.count)
	}
	if c.nullable != "NO" || c.defaultSQL != "false" {
		t.Errorf("runs.auto_dispatch is_nullable=%q default=%q, want NO / false (every legacy row reads unmarked)", c.nullable, c.defaultSQL)
	}

	downThrough(t, url, "0116")
	if c := autoDispatchColumn(); c.count != 0 {
		t.Errorf("runs.auto_dispatch count after MigrateDown = %d, want 0 (0116 reverted)", c.count)
	}
	var runsTable int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name = 'runs'`).Scan(&runsTable); err != nil {
		t.Fatalf("query runs table: %v", err)
	}
	if runsTable != 1 {
		t.Errorf("'runs' table count after MigrateDown = %d, want 1 (0116 is an ALTER)", runsTable)
	}
}

// TestMigrate_StageConcurrencySlotsMultiGroup pins 0118 (#4240, ADR-094 D2):
// MigrateUp widens stage_concurrency_slots' primary key in place to
// (stage_id, group_key) with every held and queued row surviving
// column-for-column, so a stage can hold one row per group. The down
// migration is FAIL-CLOSED for a held multi-group stage (approval condition
// H2): it RAISEs naming the stage and changes nothing. Once that hold is
// drained, it collapses a queued-only multi-row stage to its canonical-first
// (byte-order) row, restores PRIMARY KEY (stage_id) and lands on 0117.
func TestMigrate_StageConcurrencySlotsMultiGroup(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	downThrough(t, url, "0118")
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	var runID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	seq := 0
	seedStage := func(state string) uuid.UUID {
		t.Helper()
		seq++
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, $3, 'implement', 'agent', 'claude-code', $2) RETURNING id`, runID, state, seq).Scan(&id); err != nil {
			t.Fatalf("seed stage: %v", err)
		}
		return id
	}
	held, queued := seedStage("dispatched"), seedStage("awaiting_host_dispatch")
	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots
  (stage_id, run_id, group_key, slot_limit, host, state, acquired_at, held_dispatched_at, admission_nonce)
VALUES ($1, $3, 'local-implement:h1', 1, 'h1', 'held', now(), now(), 'n1'),
       ($2, $3, 'spec:o/r:deploy', 2, 'h1', 'queued', NULL, NULL, NULL)`, held, queued, runID); err != nil {
		t.Fatalf("seed slot rows at 0117: %v", err)
	}
	rowJSON := func(id uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT row_to_json(s)::text FROM stage_concurrency_slots s WHERE stage_id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("read slot row %s: %v", id, err)
		}
		return s
	}
	heldBefore, queuedBefore := rowJSON(held), rowJSON(queued)
	pkColumns := func() string {
		t.Helper()
		var cols string
		if err := pool.QueryRow(ctx, `SELECT string_agg(a.attname, ',' ORDER BY k.ord)
FROM pg_constraint c
CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
WHERE c.conname = 'stage_concurrency_slots_pkey' AND c.contype = 'p'`).Scan(&cols); err != nil {
			t.Fatalf("read primary key: %v", err)
		}
		return cols
	}
	if got := pkColumns(); got != "stage_id" {
		t.Fatalf("primary key at 0117 = %q, want stage_id", got)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp through 0118: %v", err)
	}
	// Pin the schema at exactly 0118: revert everything from the tip down
	// through 0119 (downThrough asserts it lands on 118; a no-op while 0118 is
	// the tip). The bare MigrateDown below then always reverts 0118, so the
	// cleanVersion check holds once a later migration lands.
	downThrough(t, url, "0119")
	if got := pkColumns(); got != "stage_id,group_key" {
		t.Fatalf("primary key after 0118 = %q, want stage_id,group_key", got)
	}
	if got := rowJSON(held); got != heldBefore {
		t.Errorf("held row after 0118 = %s, want unchanged %s", got, heldBefore)
	}
	if got := rowJSON(queued); got != queuedBefore {
		t.Errorf("queued row after 0118 = %s, want unchanged %s", got, queuedBefore)
	}
	// A second row for the queued stage in another group now inserts; its key
	// sorts BEFORE the original in byte order, so the down keeps it.
	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state)
VALUES ($1, $2, 'local-implement:h1', 1, 'queued')`, queued, runID); err != nil {
		t.Fatalf("insert a second group row for one stage after 0118: %v", err)
	}
	// A held two-row stage: the down migration must refuse while it exists.
	multiHeld := seedStage("running")
	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state, acquired_at, held_dispatched_at)
VALUES ($1, $2, 'spec:o/r:a', 1, 'held', now(), now()), ($1, $2, 'spec:o/r:b', 1, 'held', now(), now())`, multiHeld, runID); err != nil {
		t.Fatalf("seed held multi-group stage: %v", err)
	}
	slotCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM stage_concurrency_slots`).Scan(&n); err != nil {
			t.Fatalf("count slot rows: %v", err)
		}
		return n
	}
	var cleanVersion int64
	var cleanDirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&cleanVersion, &cleanDirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	downErr := postgres.MigrateDown(url)
	if downErr == nil || !strings.Contains(downErr.Error(), multiHeld.String()) || !strings.Contains(downErr.Error(), "rollback of 0118 refused") {
		t.Fatalf("MigrateDown with a held multi-group stage = %v, want the 0118 refusal naming stage %s", downErr, multiHeld)
	}
	// The recovery rides in DETAIL: golang-migrate appends the rendered DETAIL
	// to the message after ", " and drops HINT. Its error also dumps the raw
	// migration body, so match only text the server renders: the ", " DETAIL
	// join and the DELETE with the stage id filled in.
	for _, want := range []string{
		", This attempt left the database dirty at version 117; 0118 is still applied, so clear it with migrate force 118 (not 117).",
		"DELETE FROM stage_concurrency_slots WHERE stage_id = '" + multiHeld.String() + "'",
	} {
		if !strings.Contains(downErr.Error(), want) {
			t.Errorf("MigrateDown refusal = %v, want its rendered DETAIL to contain %q", downErr, want)
		}
	}
	// Read the STATE, not just the error: the refusal changed nothing.
	if got := pkColumns(); got != "stage_id,group_key" {
		t.Errorf("primary key after the refused rollback = %q, want stage_id,group_key", got)
	}
	if n := slotCount(); n != 5 {
		t.Errorf("slot rows after the refused rollback = %d, want 5 (nothing collapsed)", n)
	}
	// golang-migrate marked the step's TARGET version dirty before the refused
	// step; the DDL rolled back, so 0118 is genuinely still applied. The
	// documented recovery is `migrate force 118`, never the reported 117.
	var dirtyVersion int64
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&dirtyVersion, &dirty); err != nil {
		t.Fatalf("read schema_migrations after the refused rollback: %v", err)
	}
	if cleanVersion != 118 || cleanDirty || dirtyVersion != 117 || !dirty {
		t.Fatalf("schema_migrations before/after the refused rollback = %d dirty=%v / %d dirty=%v, want 118 clean / 117 dirty; "+
			"if this moved, update the force-118 recovery in the 0118.down header and DETAIL, the 0118.up header, "+
			"backend/internal/concurrency/README.md § \"Migration 0118\" and deploy/helm/fishhawk/README.md",
			cleanVersion, cleanDirty, dirtyVersion, dirty)
	}
	// The documented recovery: `migrate force 118` clears the marker.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, cleanVersion, cleanDirty); err != nil {
		t.Fatalf("force schema_migrations back after the refused rollback: %v", err)
	}
	// The operator drains the hold: the stage settles and its rows go.
	if _, err := pool.Exec(ctx, `DELETE FROM stage_concurrency_slots WHERE stage_id = $1`, multiHeld); err != nil {
		t.Fatalf("drain the held multi-group stage: %v", err)
	}

	downThrough(t, url, "0118")
	if got := pkColumns(); got != "stage_id" {
		t.Errorf("primary key after rolling back 0118 = %q, want stage_id", got)
	}
	var groups []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(group_key) FROM stage_concurrency_slots WHERE stage_id = $1`, queued).Scan(&groups); err != nil {
		t.Fatalf("read the collapsed stage: %v", err)
	}
	if len(groups) != 1 || groups[0] != "local-implement:h1" {
		t.Errorf("queued two-row stage after rolling back 0118 = %v, want only its canonical-first row local-implement:h1", groups)
	}
	if got := rowJSON(held); got != heldBefore {
		t.Errorf("single-row held stage after rolling back 0118 = %s, want unchanged %s", got, heldBefore)
	}
}

// TestMigrate_0119_CampaignItemStartClaims_Constraints pins 0119 (#5266):
// campaign_item_start_claims admits a valid claim; a starter outside
// {operator, campaign_driver} names campaign_item_start_claims_starter_check;
// expires_at <= claimed_at names campaign_item_start_claims_window_check; the
// primary key admits ONE claim per item; and deleting the item deletes its
// claim.
func TestMigrate_0119_CampaignItemStartClaims_Constraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	seedItem := func() uuid.UUID {
		t.Helper()
		campaignID, itemID := uuid.New(), uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref) VALUES ($1, 'o/r', 'issue:1')`, campaignID); err != nil {
			t.Fatalf("seed campaign: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO campaign_items (id, campaign_id, issue_ref) VALUES ($1, $2, 'issue:2')`, itemID, campaignID); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		return itemID
	}
	const insert = `INSERT INTO campaign_item_start_claims (item_id, claim_id, starter, claimed_at, expires_at) VALUES ($1, $2, $3, $4, $5)`
	t0 := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	itemID := seedItem()
	if _, err := pool.Exec(ctx, insert, itemID, uuid.New(), "operator", t0, t0.Add(10*time.Minute)); err != nil {
		t.Fatalf("insert a valid claim: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, seedItem(), uuid.New(), "campaign_driver", t0, t0.Add(time.Second)); err != nil {
		t.Errorf("insert a valid campaign_driver claim: %v", err)
	}
	var pgErr *pgconn.PgError
	for name, tc := range map[string]struct {
		starter    string
		expiresAt  time.Time
		constraint string
	}{
		"starter outside the set":   {"human", t0.Add(time.Minute), "campaign_item_start_claims_starter_check"},
		"empty starter":             {"", t0.Add(time.Minute), "campaign_item_start_claims_starter_check"},
		"expires_at == claimed_at":  {"operator", t0, "campaign_item_start_claims_window_check"},
		"expires_at before claimed": {"operator", t0.Add(-time.Minute), "campaign_item_start_claims_window_check"},
	} {
		// A fresh item per case, so the primary key never masks the CHECK.
		_, err := pool.Exec(ctx, insert, seedItem(), uuid.New(), tc.starter, t0, tc.expiresAt)
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != tc.constraint {
			t.Errorf("%s: err = %v, want a %s violation", name, err, tc.constraint)
		}
	}
	if _, err := pool.Exec(ctx, insert, itemID, uuid.New(), "campaign_driver", t0, t0.Add(time.Minute)); !errors.As(err, &pgErr) || pgErr.ConstraintName != "campaign_item_start_claims_pkey" {
		t.Errorf("second claim on one item: err = %v, want a campaign_item_start_claims_pkey violation", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM campaign_items WHERE id = $1`, itemID); err != nil {
		t.Fatalf("delete the claimed item: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM campaign_item_start_claims WHERE item_id = $1`, itemID).Scan(&left); err != nil {
		t.Fatalf("read cascade: %v", err)
	}
	if left != 0 {
		t.Errorf("claims after deleting the item = %d, want 0 (ON DELETE CASCADE)", left)
	}
}

// TestMigrateDown_CampaignItemStartClaimsReversal pins the 0119 down
// (#5266): rolling back 0119 drops campaign_item_start_claims (and the claim
// rows in it) and leaves campaign_items and the claimed item intact;
// MigrateUp again restores the table.
func TestMigrateDown_CampaignItemStartClaimsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	campaignID, itemID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref) VALUES ($1, 'o/r', 'issue:1')`, campaignID); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_items (id, campaign_id, issue_ref) VALUES ($1, $2, 'issue:2')`, itemID, campaignID); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	t0 := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_item_start_claims (item_id, claim_id, starter, claimed_at, expires_at) VALUES ($1, $2, 'operator', $3, $4)`,
		itemID, uuid.New(), t0, t0.Add(10*time.Minute)); err != nil {
		t.Fatalf("insert claim after MigrateUp: %v", err)
	}

	downThrough(t, url, "0119")

	if tableExists(t, url, "campaign_item_start_claims") {
		t.Error("campaign_item_start_claims exists after rolling back 0119, want dropped")
	}
	var items int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM campaign_items WHERE id = $1`, itemID).Scan(&items); err != nil {
		t.Fatalf("read campaign_items after rollback: %v", err)
	}
	if items != 1 {
		t.Errorf("claimed item after rolling back 0119 = %d rows, want 1 (campaign_items untouched)", items)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if !tableExists(t, url, "campaign_item_start_claims") {
		t.Error("campaign_item_start_claims missing after re-applying 0119")
	}
}

// TestMigrateDown_CampaignItemsReplanningReversal pins 0120 (#5379): after
// MigrateUp a 'replanning' campaign item is insertable (the widened
// campaign_items_state_check); rolling 0120 back rewrites that live row to
// 'failed' — the pre-0120 reading, still offered Restartable — leaves every
// other row's state alone, and restores the narrower CHECK, which then refuses
// a new 'replanning' row. The replanning row is inserted BEFORE the rollback,
// so a down migration without its UPDATE fails to re-add the narrower CHECK.
// MigrateUp again re-admits the state.
func TestMigrateDown_CampaignItemsReplanningReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	campaignID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1, 'o/r', 'issue:1', 'running')`, campaignID); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	insertItem := func(ref, state string) (uuid.UUID, error) {
		id := uuid.New()
		_, err := pool.Exec(ctx,
			`INSERT INTO campaign_items (id, campaign_id, issue_ref, state) VALUES ($1, $2, $3, $4)`,
			id, campaignID, ref, state)
		return id, err
	}
	replanningID, err := insertItem("issue:2", "replanning")
	if err != nil {
		t.Fatalf("insert replanning item after MigrateUp: %v (0120 must widen campaign_items_state_check)", err)
	}
	runningID, err := insertItem("issue:3", "running")
	if err != nil {
		t.Fatalf("insert running item: %v", err)
	}

	downThrough(t, url, "0120")

	stateOf := func(id uuid.UUID) string {
		var s string
		if err := pool.QueryRow(ctx, `SELECT state FROM campaign_items WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("read item state: %v", err)
		}
		return s
	}
	if got := stateOf(replanningID); got != "failed" {
		t.Errorf("replanning item after rolling back 0120 = %q, want failed", got)
	}
	if got := stateOf(runningID); got != "running" {
		t.Errorf("running item after rolling back 0120 = %q, want running (untouched)", got)
	}
	var pgErr *pgconn.PgError
	if _, err := insertItem("issue:4", "replanning"); !errors.As(err, &pgErr) || pgErr.ConstraintName != "campaign_items_state_check" {
		t.Errorf("insert replanning item after rolling back 0120: err = %v, want a campaign_items_state_check violation", err)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if _, err := insertItem("issue:5", "replanning"); err != nil {
		t.Errorf("insert replanning item after re-applying 0120: %v", err)
	}
}

// TestMigrate_0121_HostDispatcherHeartbeats_Constraints pins 0121 (#5489): an
// empty or slash-bearing host label names host_dispatcher_heartbeats_label_check;
// the same label under two accounts inserts two rows (the key is per account);
// the same label twice in the untenanted partition names
// host_dispatcher_heartbeats_key_idx (COALESCE makes NULLs collide); the table
// is under ENABLE + FORCE row-level security with the 0089 predicates; and
// rolling 0121 back drops the table and lands on 0120.
func TestMigrate_0121_HostDispatcherHeartbeats_Constraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()
	t0 := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	const insert = `INSERT INTO host_dispatcher_heartbeats (account_id, host_label, payload, received_at) VALUES ($1, $2, '{}'::jsonb, $3)`

	var pgErr *pgconn.PgError
	for _, label := range []string{"", "a/b", "has space", strings.Repeat("a", 65)} {
		if _, err := pool.Exec(ctx, insert, nil, label, t0); !errors.As(err, &pgErr) || pgErr.ConstraintName != "host_dispatcher_heartbeats_label_check" {
			t.Errorf("label %q: err = %v, want a host_dispatcher_heartbeats_label_check violation", label, err)
		}
	}
	acctX, acctY := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, insert, acctX, "devbox", t0); err != nil {
		t.Fatalf("insert devbox under account X: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, acctY, "devbox", t0); err != nil {
		t.Errorf("insert devbox under account Y: %v, want a second row (the key is per account)", err)
	}
	if _, err := pool.Exec(ctx, insert, nil, "devbox", t0); err != nil {
		t.Errorf("insert untenanted devbox: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, nil, "devbox", t0); !errors.As(err, &pgErr) || pgErr.ConstraintName != "host_dispatcher_heartbeats_key_idx" {
		t.Errorf("second untenanted devbox: err = %v, want a host_dispatcher_heartbeats_key_idx violation", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO host_dispatcher_heartbeats (host_label, payload) VALUES ('nostamp', '{}'::jsonb)`); err == nil {
		t.Error("insert without received_at succeeded; want NOT NULL with no DEFAULT (the server clock stamps it)")
	}

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'host_dispatcher_heartbeats'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("read pg_class RLS flags: %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("relrowsecurity=%v relforcerowsecurity=%v, want true/true (0121 ENABLE + FORCE)", rowSec, forceSec)
	}
	policy := func(tbl, name string) (string, string) {
		var qual, check string
		if err := pool.QueryRow(ctx,
			`SELECT pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid) FROM pg_policy
			  WHERE polrelid = $1::regclass AND polname = $2`, tbl, name).Scan(&qual, &check); err != nil {
			t.Fatalf("read policy %s on %s: %v", name, tbl, err)
		}
		return qual, check
	}
	gotQ, gotC := policy("host_dispatcher_heartbeats", "host_dispatcher_heartbeats_tenant_isolation")
	wantQ, wantC := policy("captain_read_watermarks", "captain_read_watermarks_tenant_isolation")
	if gotQ != wantQ || gotC != wantC {
		t.Errorf("0121 policy drifted from 0089's:\n USING %q\n want  %q\n CHECK %q\n want  %q", gotQ, wantQ, gotC, wantC)
	}

	pool.Close()
	downThrough(t, url, "0121")
	check, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect after down: %v", err)
	}
	defer check.Close()
	var n int
	if err := check.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'host_dispatcher_heartbeats'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("host_dispatcher_heartbeats after rolling back 0121: count %d (%v), want dropped", n, err)
	}
}

// TestMigrate_0122_MergeQueueTrain_Constraints pins 0122 (#5646, ADR-150 D2,
// D4, D6, D7). Every CHECK names its constraint; the COALESCE keys make two
// untenanted trains on one (repo, base) and two untenanted verdicts on one
// three-part key collide on their key index while the same key under two
// accounts inserts twice (and the verdict key is inferable by ON CONFLICT);
// the partial uniques allow one LIVE candidate per entry and one UNRESOLVED
// reservation per train while terminal rows coexist; all four tables are
// under ENABLE + FORCE row-level security with 0121's predicates; deleting a
// run is never blocked by its train rows; and rolling 0122 back drops the four
// tables and both entry columns while a 0101 entry row survives.
func TestMigrate_0122_MergeQueueTrain_Constraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	seedRun := func() uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("seed run: %v", err)
		}
		return id
	}
	seedEntry := func(run uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO merge_candidate_queue_entries (run_id, repo, base_ref, state, anchored_head_sha)
VALUES ($1, 'o/r', 'main', 'held', 'h1') RETURNING id`, run).Scan(&id); err != nil {
			t.Fatalf("seed entry: %v", err)
		}
		return id
	}
	doomedRun, survivorRun := seedRun(), seedRun()
	doomedEntry, survivorEntry := seedEntry(doomedRun), seedEntry(survivorRun)

	var pgErr *pgconn.PgError
	violates := func(arm, wantConstraint, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); !errors.As(err, &pgErr) || pgErr.ConstraintName != wantConstraint {
			t.Errorf("%s: err = %v, want a %s violation", arm, err, wantConstraint)
		}
	}
	mustInsertID := func(arm, sql string, args ...any) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, sql+` RETURNING id`, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", arm, err)
		}
		return id
	}

	// The entry columns.
	violates("empty train_barrier", "merge_candidate_queue_entries_train_barrier_check",
		`UPDATE merge_candidate_queue_entries SET train_barrier = '' WHERE id = $1`, survivorEntry)
	if _, err := pool.Exec(ctx, `UPDATE merge_candidate_queue_entries SET train_barrier = 'no_verify_command', train_conflict_at = now() WHERE id = $1`, survivorEntry); err != nil {
		t.Errorf("set a barrier and a conflict hold: %v", err)
	}

	// merge_queue_trains.
	const trainCols = `INSERT INTO merge_queue_trains (account_id, repo, base_ref, revision, stopped, stopped_at, stop_reason, resumed_at, resumed_by, capability_outcome, capability_recorded_at)`
	for _, c := range []struct {
		arm, want string
		sql       string
	}{
		{"empty repo", "merge_queue_trains_repo_check", trainCols + ` VALUES (NULL, '', 'x', 0, false, NULL, NULL, NULL, NULL, NULL, NULL)`},
		{"empty base_ref", "merge_queue_trains_base_ref_check", trainCols + ` VALUES (NULL, 'o/r', '', 0, false, NULL, NULL, NULL, NULL, NULL, NULL)`},
		{"negative revision", "merge_queue_trains_revision_check", trainCols + ` VALUES (NULL, 'o/r', 'x', -1, false, NULL, NULL, NULL, NULL, NULL, NULL)`},
		{"stopped without stopped_at", "merge_queue_trains_stop_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, true, NULL, 'r', NULL, NULL, NULL, NULL)`},
		{"stopped with empty reason", "merge_queue_trains_stop_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, true, now(), '', NULL, NULL, NULL, NULL)`},
		{"stopped with no reason", "merge_queue_trains_stop_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, true, now(), NULL, NULL, NULL, NULL, NULL)`},
		{"resumed_at without resumed_by", "merge_queue_trains_resume_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, now(), NULL, NULL, NULL)`},
		{"resumed_by without resumed_at", "merge_queue_trains_resume_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, NULL, 'op', NULL, NULL)`},
		{"empty resumed_by", "merge_queue_trains_resume_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, now(), '', NULL, NULL)`},
		{"outcome without stamp", "merge_queue_trains_capability_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, NULL, NULL, 'present', NULL)`},
		{"stamp without outcome", "merge_queue_trains_capability_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, NULL, NULL, NULL, now())`},
		{"unknown outcome", "merge_queue_trains_capability_check", trainCols + ` VALUES (NULL, 'o/r', 'x', 0, false, NULL, NULL, NULL, NULL, 'maybe', now())`},
	} {
		violates("train "+c.arm, c.want, c.sql)
	}
	// A resumed train retains its stop history (stopped=false, stop columns set).
	mustInsertID("resumed train with retained stop history",
		trainCols+` VALUES (NULL, 'o/r', 'resumed', 3, false, now(), 'merge_conflict', now(), 'op', 'absent', now())`)
	const insertTrain = `INSERT INTO merge_queue_trains (account_id, repo, base_ref) VALUES ($1, 'o/r', 'main')`
	train := mustInsertID("untenanted train", insertTrain, nil)
	violates("second untenanted train on one base", "merge_queue_trains_key_idx", insertTrain, nil)
	acctX, acctY := uuid.New(), uuid.New()
	mustInsertID("train under account X", insertTrain, acctX)
	mustInsertID("train under account Y (the key is per account)", insertTrain, acctY)
	violates("second train under account X", "merge_queue_trains_key_idx", insertTrain, acctX)

	// merge_queue_candidates. Each CHECK arm targets survivorEntry, which holds
	// no live candidate, so the live-entry index cannot fire first.
	const candCols = `INSERT INTO merge_queue_candidates (train_id, entry_id, run_id, position, train_revision, admission_epoch,
 predecessor_candidate_id, predecessor_sha, predecessor_tree_sha, head_sha, candidate_sha, candidate_tree_sha, verify_config,
 state, invalidation_cause, invalidated_at)`
	type cand struct {
		position                int
		rev, epoch              int64
		pred                    *uuid.UUID
		predSHA, predTree, head string
		candSHA, candTree       *string
		verifyConfig, state     string
		cause                   *string
		invalidated             bool
	}
	insertCand := func(entry, run uuid.UUID, c cand) (uuid.UUID, error) {
		var at *time.Time
		if c.invalidated {
			now := time.Now()
			at = &now
		}
		var id uuid.UUID
		err := pool.QueryRow(ctx, candCols+` VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`,
			train, entry, run, c.position, c.rev, c.epoch, c.pred, c.predSHA, c.predTree, c.head,
			c.candSHA, c.candTree, c.verifyConfig, c.state, c.cause, at).Scan(&id)
		return id, err
	}
	str := func(s string) *string { return &s }
	valid := func() cand {
		return cand{position: 1, predSHA: "b", predTree: "bt", head: "h1", verifyConfig: "vc", state: "building"}
	}
	someID := uuid.New()
	for _, c := range []struct {
		arm, want string
		mut       func(*cand)
	}{
		{"position 0", "merge_queue_candidates_position_check", func(c *cand) { c.position = 0; c.pred = &someID }},
		{"position 9", "merge_queue_candidates_position_check", func(c *cand) { c.position = 9; c.pred = &someID }},
		{"negative train_revision", "merge_queue_candidates_train_revision_check", func(c *cand) { c.rev = -1 }},
		{"negative admission_epoch", "merge_queue_candidates_admission_epoch_check", func(c *cand) { c.epoch = -1 }},
		{"position 1 with a predecessor", "merge_queue_candidates_predecessor_check", func(c *cand) { c.pred = &someID }},
		{"position 2 without a predecessor", "merge_queue_candidates_predecessor_check", func(c *cand) { c.position = 2 }},
		{"empty predecessor_sha", "merge_queue_candidates_predecessor_sha_check", func(c *cand) { c.predSHA = "" }},
		{"empty predecessor_tree_sha", "merge_queue_candidates_predecessor_tree_check", func(c *cand) { c.predTree = "" }},
		{"empty head_sha", "merge_queue_candidates_head_check", func(c *cand) { c.head = "" }},
		{"empty verify_config", "merge_queue_candidates_verify_config_check", func(c *cand) { c.verifyConfig = "" }},
		{"unknown state", "merge_queue_candidates_state_check", func(c *cand) { c.state, c.candSHA, c.candTree = "queued", str("c"), str("ct") }},
		{"candidate_sha without tree", "merge_queue_candidates_built_pair_check", func(c *cand) { c.candSHA = str("c") }},
		{"tree without candidate_sha", "merge_queue_candidates_built_pair_check", func(c *cand) { c.candTree = str("ct") }},
		{"empty built pair", "merge_queue_candidates_built_pair_check", func(c *cand) { c.candSHA, c.candTree = str(""), str("") }},
		{"verifying unbuilt", "merge_queue_candidates_built_state_check", func(c *cand) { c.state = "verifying" }},
		{"passed unbuilt", "merge_queue_candidates_built_state_check", func(c *cand) { c.state = "passed" }},
		{"landed unbuilt", "merge_queue_candidates_built_state_check", func(c *cand) { c.state = "landed" }},
		{"invalidated without invalidated_at", "merge_queue_candidates_invalidated_check", func(c *cand) { c.state = "invalidated" }},
		{"building with invalidated_at", "merge_queue_candidates_invalidated_check", func(c *cand) { c.invalidated, c.cause = true, str("promoted") }},
		{"invalidated without a cause", "merge_queue_candidates_invalidation_cause_check", func(c *cand) { c.state, c.invalidated = "invalidated", true }},
		{"invalidated with an empty cause", "merge_queue_candidates_invalidation_cause_check", func(c *cand) { c.state, c.invalidated, c.cause = "invalidated", true, str("") }},
		{"cause on a live candidate", "merge_queue_candidates_invalidation_cause_check", func(c *cand) { c.cause = str("promoted") }},
	} {
		v := valid()
		c.mut(&v)
		if _, err := insertCand(survivorEntry, survivorRun, v); !errors.As(err, &pgErr) || pgErr.ConstraintName != c.want {
			t.Errorf("candidate %s: err = %v, want a %s violation", c.arm, err, c.want)
		}
	}
	built := valid()
	built.state, built.candSHA, built.candTree = "passed", str("c1"), str("ct1")
	live, err := insertCand(doomedEntry, doomedRun, built)
	if err != nil {
		t.Fatalf("insert a live passed candidate: %v", err)
	}
	if _, err := insertCand(doomedEntry, doomedRun, valid()); !errors.As(err, &pgErr) || pgErr.ConstraintName != "merge_queue_candidates_live_entry_idx" {
		t.Errorf("second live candidate for one entry: err = %v, want a merge_queue_candidates_live_entry_idx violation", err)
	}
	gone := valid()
	gone.state, gone.cause, gone.invalidated = "invalidated", str("promoted"), true
	if _, err := insertCand(doomedEntry, doomedRun, gone); err != nil {
		t.Errorf("an invalidated candidate beside the live one: %v, want inserted (only LIVE candidates are unique per entry)", err)
	}
	landed := built
	landed.state = "landed"
	if _, err := insertCand(doomedEntry, doomedRun, landed); err != nil {
		t.Errorf("a landed candidate beside the live one: %v, want inserted (landed is terminal)", err)
	}
	behind := valid()
	behind.position, behind.pred = 2, &live
	if _, err := insertCand(survivorEntry, survivorRun, behind); err != nil {
		t.Errorf("a position-2 building candidate naming its predecessor: %v", err)
	}

	// merge_queue_verdicts.
	const verdictCols = `INSERT INTO merge_queue_verdicts (account_id, repo, verify_config, predecessor_tree_sha, candidate_tree_sha, outcome, source_candidate_id)`
	for _, c := range []struct{ arm, want, sql string }{
		{"empty repo", "merge_queue_verdicts_repo_check", verdictCols + ` VALUES (NULL, '', 'vc', 'pt', 'ct', 'passed', NULL)`},
		{"empty verify_config", "merge_queue_verdicts_verify_config_check", verdictCols + ` VALUES (NULL, 'o/r', '', 'pt', 'ct', 'passed', NULL)`},
		{"empty predecessor tree", "merge_queue_verdicts_predecessor_tree_check", verdictCols + ` VALUES (NULL, 'o/r', 'vc', '', 'ct', 'passed', NULL)`},
		{"empty candidate tree", "merge_queue_verdicts_candidate_tree_check", verdictCols + ` VALUES (NULL, 'o/r', 'vc', 'pt', '', 'passed', NULL)`},
		{"not_required outcome", "merge_queue_verdicts_outcome_check", verdictCols + ` VALUES (NULL, 'o/r', 'vc', 'pt', 'ct', 'not_required', NULL)`},
	} {
		violates("verdict "+c.arm, c.want, c.sql)
	}
	const insertVerdict = verdictCols + ` VALUES ($1, 'o/r', 'vc', 'pt', 'ct', 'passed', $2)`
	verdict := mustInsertID("untenanted verdict", insertVerdict, nil, live)
	violates("second untenanted verdict on one key", "merge_queue_verdicts_key_idx", insertVerdict, nil, nil)
	mustInsertID("verdict under account X", insertVerdict, acctX, nil)
	mustInsertID("verdict under account Y (the key is per account)", insertVerdict, acctY, nil)
	mustInsertID("verdict in another repo", verdictCols+` VALUES (NULL, 'o/other', 'vc', 'pt', 'ct', 'passed', NULL)`)
	// The key index is inferable as an ON CONFLICT target, and the latest
	// outcome wins on the untenanted key.
	if _, err := pool.Exec(ctx, verdictCols+` VALUES (NULL, 'o/r', 'vc', 'pt', 'ct', 'failed', NULL)
ON CONFLICT (repo, verify_config, predecessor_tree_sha, candidate_tree_sha, COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid))
DO UPDATE SET outcome = EXCLUDED.outcome, recorded_at = clock_timestamp()`); err != nil {
		t.Errorf("verdict upsert on the expression key: %v, want merge_queue_verdicts_key_idx inferred", err)
	}
	var outcome string
	var untenanted int
	if err := pool.QueryRow(ctx, `SELECT (SELECT outcome FROM merge_queue_verdicts WHERE id = $1),
 (SELECT count(*) FROM merge_queue_verdicts WHERE account_id IS NULL AND repo = 'o/r')`, verdict).Scan(&outcome, &untenanted); err != nil {
		t.Fatalf("read untenanted verdict: %v", err)
	}
	if outcome != "failed" || untenanted != 1 {
		t.Errorf("untenanted verdict after upsert: outcome %q rows %d, want failed / 1 (one row, latest outcome wins)", outcome, untenanted)
	}

	// merge_queue_landing_reservations.
	const resCols = `INSERT INTO merge_queue_landing_reservations (train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision, resolved_at, resolution)`
	for _, c := range []struct {
		arm, want, sql string
	}{
		{"empty head", "merge_queue_landing_reservations_head_check", resCols + ` VALUES ($1, $2, $3, $4, '', 'c1', 0, NULL, NULL)`},
		{"empty candidate_sha", "merge_queue_landing_reservations_candidate_sha_check", resCols + ` VALUES ($1, $2, $3, $4, 'h1', '', 0, NULL, NULL)`},
		{"negative train_revision", "merge_queue_landing_reservations_train_revision_check", resCols + ` VALUES ($1, $2, $3, $4, 'h1', 'c1', -1, NULL, NULL)`},
		{"resolved without a resolution", "merge_queue_landing_reservations_resolution_check", resCols + ` VALUES ($1, $2, $3, $4, 'h1', 'c1', 0, now(), NULL)`},
		{"resolution without resolved_at", "merge_queue_landing_reservations_resolution_check", resCols + ` VALUES ($1, $2, $3, $4, 'h1', 'c1', 0, NULL, 'landed')`},
		{"empty resolution", "merge_queue_landing_reservations_resolution_check", resCols + ` VALUES ($1, $2, $3, $4, 'h1', 'c1', 0, now(), '')`},
	} {
		violates("reservation "+c.arm, c.want, c.sql, train, live, doomedEntry, doomedRun)
	}
	const insertRes = resCols + ` VALUES ($1, $2, $3, $4, 'h1', 'c1', 0, NULL, NULL)`
	mustInsertID("resolved reservation", resCols+` VALUES ($1, $2, $3, $4, 'h1', 'c1', 0, now(), 'landed')`, train, live, doomedEntry, doomedRun)
	mustInsertID("unresolved reservation beside a resolved one", insertRes, train, live, doomedEntry, doomedRun)
	violates("second unresolved reservation on one train", "merge_queue_landing_reservations_unresolved_idx", insertRes, train, live, doomedEntry, doomedRun)

	// Row-level security: ENABLE + FORCE, with 0121's predicates byte-for-byte.
	policy := func(tbl, name string) (string, string) {
		t.Helper()
		var qual, check string
		if err := pool.QueryRow(ctx,
			`SELECT pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid) FROM pg_policy
			  WHERE polrelid = $1::regclass AND polname = $2`, tbl, name).Scan(&qual, &check); err != nil {
			t.Fatalf("read policy %s on %s: %v", name, tbl, err)
		}
		return qual, check
	}
	wantQ, wantC := policy("host_dispatcher_heartbeats", "host_dispatcher_heartbeats_tenant_isolation")
	trainTables := []string{"merge_queue_trains", "merge_queue_candidates", "merge_queue_verdicts", "merge_queue_landing_reservations"}
	for _, tbl := range trainTables {
		var rowSec, forceSec bool
		if err := pool.QueryRow(ctx,
			`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = $1`, tbl,
		).Scan(&rowSec, &forceSec); err != nil {
			t.Fatalf("read pg_class RLS flags for %s: %v", tbl, err)
		}
		if !rowSec || !forceSec {
			t.Errorf("%s relrowsecurity=%v relforcerowsecurity=%v, want true/true (0122 ENABLE + FORCE)", tbl, rowSec, forceSec)
		}
		gotQ, gotC := policy(tbl, tbl+"_tenant_isolation")
		if gotQ != wantQ || gotC != wantC {
			t.Errorf("%s policy drifted from 0121's:\n USING %q\n want  %q\n CHECK %q\n want  %q", tbl, gotQ, wantQ, gotC, wantC)
		}
	}

	// Deleting a run is never blocked by its train rows: its entry, candidates
	// and reservations cascade, and a verdict it sourced keeps its key.
	if _, err := pool.Exec(ctx, `DELETE FROM runs WHERE id = $1`, doomedRun); err != nil {
		t.Fatalf("delete a run holding candidates and reservations: %v", err)
	}
	var cands, reservations int
	var source *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM merge_queue_candidates WHERE run_id = $1),
 (SELECT count(*) FROM merge_queue_landing_reservations WHERE run_id = $1),
 (SELECT source_candidate_id FROM merge_queue_verdicts WHERE id = $2)`, doomedRun, verdict).Scan(&cands, &reservations, &source); err != nil {
		t.Fatalf("read rows after the run delete: %v", err)
	}
	if cands != 0 || reservations != 0 || source != nil {
		t.Errorf("after deleting the run: candidates %d reservations %d verdict source %v, want 0 / 0 / NULL", cands, reservations, source)
	}

	pool.Close()
	downThrough(t, url, "0122")
	check, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect after down: %v", err)
	}
	defer check.Close()
	for _, tbl := range trainTables {
		var n int
		if err := check.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = $1`, tbl).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s after rolling back 0122: count %d (%v), want dropped", tbl, n, err)
		}
	}
	var cols int
	if err := check.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
 WHERE table_name = 'merge_candidate_queue_entries' AND column_name IN ('train_conflict_at', 'train_barrier')`).Scan(&cols); err != nil || cols != 0 {
		t.Errorf("entry train columns after rolling back 0122: count %d (%v), want dropped", cols, err)
	}
	var head string
	if err := check.QueryRow(ctx, `SELECT anchored_head_sha FROM merge_candidate_queue_entries WHERE id = $1`, survivorEntry).Scan(&head); err != nil || head != "h1" {
		t.Errorf("0101 entry row after rolling back 0122: head %q (%v), want the row to survive", head, err)
	}
}

// TestMigrate_0123_WatchSeats_Constraints pins 0123 (#5711, ADR-151 D1/D2):
// every CHECK names its own constraint (repository grammar, generation, grant
// subset, the maintenance_window -> all_stop dependency, spend-cap and
// delay-threshold presence and bounds, attach facts, the retired pair and
// reason set); at most one LIVE seat per (account, repository), with NULL
// accounts colliding; each generation unique per partition; token_id unique;
// the BEFORE UPDATE trigger refuses a change to every fixed column (each
// otherwise CHECK-valid, so the trigger is the only refusal in the path) and
// any change to a retired row; ENABLE + FORCE RLS with the 0089 predicates;
// and rolling 0123 back drops the table and its function and lands on 0122.
func TestMigrate_0123_WatchSeats_Constraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	type seat struct {
		account    any
		repo       string
		generation int
		grants     []string
		spendCap   any
		delay      any
		attachedBy string
		retiredAt  any
		reason     any
	}
	base := func() seat {
		return seat{repo: "o/r", generation: 1, grants: []string{}, attachedBy: "github:cap"}
	}
	insert := func(s seat) (uuid.UUID, error) {
		id := uuid.New()
		_, err := pool.Exec(ctx,
			`INSERT INTO watch_seats (id, account_id, repository, generation, grants, spend_cap_usd,
			   delay_threshold_minutes, token_id, attached_by, captain_subject, captain_sequence,
			   unproven, proof_basis, retired_at, retired_reason)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'github:cap', 7, true,
			   'interim_captain_credential', $10, $11)`,
			id, s.account, s.repo, s.generation, s.grants, s.spendCap, s.delay, uuid.New(), s.attachedBy,
			s.retiredAt, s.reason)
		return id, err
	}
	var pgErr *pgconn.PgError
	wantConstraint := func(label string, err error, name string) {
		t.Helper()
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != name {
			t.Errorf("%s: err = %v, want a %s violation", label, err, name)
		}
	}

	for _, repo := range []string{"", "owner", "a//b", "a/../b", "a/./b", "../b", "a/b/", "/a/b", "a b/c", "a/b%2f",
		strings.Repeat("a", 128) + "/" + strings.Repeat("b", 127)} {
		s := base()
		s.repo = repo
		_, err := insert(s)
		wantConstraint("repository "+repo, err, "watch_seats_repository_check")
	}
	for _, repo := range []string{"group/sub/project", "Kuhlman-Labs/fish.hawk_2", strings.Repeat("a", 127) + "/" + strings.Repeat("b", 127)} {
		s := base()
		s.repo, s.account = repo, uuid.New()
		if _, err := insert(s); err != nil {
			t.Errorf("repository %q: %v, want accepted", repo, err)
		}
	}
	{
		s := base()
		s.generation = 0
		_, err := insert(s)
		wantConstraint("generation 0", err, "watch_seats_generation_check")
	}
	for label, grants := range map[string][]string{"unknown grant": {"approve"}, "mixed unknown": {"all_stop", "merge"}} {
		s := base()
		s.grants = grants
		_, err := insert(s)
		wantConstraint(label, err, "watch_seats_grants_check")
	}
	{
		s := base()
		s.grants = []string{"maintenance_window"}
		_, err := insert(s)
		wantConstraint("maintenance_window without all_stop", err, "watch_seats_grant_dependency_check")
	}
	for label, mod := range map[string]func(*seat){
		"verification_jobs without a cap": func(s *seat) { s.grants = []string{"verification_jobs"} },
		"a cap without verification_jobs": func(s *seat) { s.spendCap = 5 },
		"a negative cap":                  func(s *seat) { s.grants, s.spendCap = []string{"verification_jobs"}, -1 },
	} {
		s := base()
		mod(&s)
		_, err := insert(s)
		wantConstraint(label, err, "watch_seats_spend_cap_check")
	}
	for label, mod := range map[string]func(*seat){
		"hold_dispatch without a threshold": func(s *seat) { s.grants = []string{"hold_dispatch"} },
		"a threshold without hold_dispatch": func(s *seat) { s.delay = 240 },
		"a threshold below 15":              func(s *seat) { s.grants, s.delay = []string{"hold_dispatch"}, 14 },
		"a threshold above 10080":           func(s *seat) { s.grants, s.delay = []string{"hold_dispatch"}, 10081 },
	} {
		s := base()
		mod(&s)
		_, err := insert(s)
		wantConstraint(label, err, "watch_seats_delay_threshold_check")
	}
	{
		s := base()
		s.attachedBy = ""
		_, err := insert(s)
		wantConstraint("empty attached_by", err, "watch_seats_attach_facts_check")
	}
	{
		s := base()
		s.retiredAt = time.Now()
		_, err := insert(s)
		wantConstraint("retired_at without a reason", err, "watch_seats_retired_pair_check")
		s.reason = "bored"
		_, err = insert(s)
		wantConstraint("an unknown retire reason", err, "watch_seats_retired_reason_check")
	}

	// One live seat per (account, repository); NULL accounts collide.
	acctX, acctY := uuid.New(), uuid.New()
	live := func(account any, gen int) (uuid.UUID, error) {
		s := base()
		s.account, s.repo, s.generation = account, "o/live", gen
		return insert(s)
	}
	if _, err := live(acctX, 1); err != nil {
		t.Fatalf("live seat under X: %v", err)
	}
	_, err = live(acctX, 2)
	wantConstraint("second live seat under X", err, "watch_seats_live_idx")
	if _, err := live(acctY, 1); err != nil {
		t.Errorf("live seat under Y: %v, want a second partition", err)
	}
	if _, err := live(nil, 1); err != nil {
		t.Errorf("untenanted live seat: %v", err)
	}
	_, err = live(nil, 2)
	wantConstraint("second untenanted live seat", err, "watch_seats_live_idx")
	{
		s := base()
		s.account, s.repo, s.generation, s.retiredAt, s.reason = acctX, "o/live", 1, time.Now(), "retired_by_human"
		_, err := insert(s)
		wantConstraint("a retired duplicate generation", err, "watch_seats_generation_idx")
		s.generation = 5
		if _, err := insert(s); err != nil {
			t.Errorf("a retired seat beside the live one: %v, want accepted", err)
		}
	}
	{
		tok := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO watch_seats (repository, generation, grants, token_id, attached_by, captain_subject, captain_sequence, unproven, proof_basis)
			VALUES ('o/tok', 1, '{}', $1, 'a', 'a', 1, true, 'p')`, tok); err != nil {
			t.Fatalf("token seat: %v", err)
		}
		_, err := pool.Exec(ctx, `INSERT INTO watch_seats (repository, generation, grants, token_id, attached_by, captain_subject, captain_sequence, unproven, proof_basis)
			VALUES ('o/tok2', 1, '{}', $1, 'a', 'a', 1, true, 'p')`, tok)
		wantConstraint("a reused token_id", err, "watch_seats_token_id_key")
	}

	// The trigger: every fixed column is immutable. Each SET is CHECK-valid on
	// the fixture row, so only the trigger refuses it (SQLSTATE 23000, not
	// a 23514 CHECK violation).
	fixture := seat{account: acctX, repo: "o/fixed", generation: 1, grants: []string{"hold_dispatch", "verification_jobs"},
		spendCap: 5, delay: 240, attachedBy: "github:cap"}
	fixedID, err := insert(fixture)
	if err != nil {
		t.Fatalf("fixture seat: %v", err)
	}
	for _, set := range []string{
		"id = gen_random_uuid()",
		"account_id = gen_random_uuid()",
		"repository = 'o/moved'",
		"generation = generation + 1",
		"grants = ARRAY['verification_jobs', 'hold_dispatch']",
		"spend_cap_usd = 6",
		"delay_threshold_minutes = 241",
		"token_id = gen_random_uuid()",
		"attached_by = 'github:eve'",
		"captain_subject = 'github:eve'",
		"captain_sequence = captain_sequence + 1",
		"unproven = NOT unproven",
		"proof_basis = 'other'",
		"attached_at = attached_at + interval '1 second'",
	} {
		_, err := pool.Exec(ctx, `UPDATE watch_seats SET `+set+` WHERE id = $1`, fixedID)
		if !errors.As(err, &pgErr) || pgErr.Code != "23000" || !strings.Contains(pgErr.Message, "attach facts are fixed") {
			t.Errorf("UPDATE SET %s: err = %v, want the watch_seats_refuse_update refusal", set, err)
		}
	}
	if _, err := pool.Exec(ctx,
		`UPDATE watch_seats SET retired_at = clock_timestamp(), retired_reason = 'retired_by_human', retired_by = 'github:bob' WHERE id = $1`,
		fixedID); err != nil {
		t.Fatalf("retire the fixture seat: %v (the one legal UPDATE)", err)
	}
	for _, set := range []string{
		"retired_at = NULL, retired_reason = NULL",
		"retired_reason = 'captain_changed'",
		"retired_by = 'github:eve'",
		"retire_note = 'rewritten'",
		"retired_at = retired_at + interval '1 second'",
	} {
		_, err := pool.Exec(ctx, `UPDATE watch_seats SET `+set+` WHERE id = $1`, fixedID)
		if !errors.As(err, &pgErr) || pgErr.Code != "23000" || !strings.Contains(pgErr.Message, "retired and final") {
			t.Errorf("UPDATE retired SET %s: err = %v, want the retired-is-final refusal", set, err)
		}
	}

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'watch_seats'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("read pg_class RLS flags: %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("relrowsecurity=%v relforcerowsecurity=%v, want true/true (0123 ENABLE + FORCE)", rowSec, forceSec)
	}
	policy := func(tbl, name string) (string, string) {
		var qual, check string
		if err := pool.QueryRow(ctx,
			`SELECT pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid) FROM pg_policy
			  WHERE polrelid = $1::regclass AND polname = $2`, tbl, name).Scan(&qual, &check); err != nil {
			t.Fatalf("read policy %s on %s: %v", name, tbl, err)
		}
		return qual, check
	}
	gotQ, gotC := policy("watch_seats", "watch_seats_tenant_isolation")
	wantQ, wantC := policy("captain_read_watermarks", "captain_read_watermarks_tenant_isolation")
	if gotQ != wantQ || gotC != wantC {
		t.Errorf("0123 policy drifted from 0089's:\n USING %q\n want  %q\n CHECK %q\n want  %q", gotQ, wantQ, gotC, wantC)
	}

	pool.Close()
	downThrough(t, url, "0123")
	check, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect after down: %v", err)
	}
	defer check.Close()
	var tables, funcs int
	if err := check.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM information_schema.tables WHERE table_name = 'watch_seats'),
		(SELECT count(*) FROM pg_proc WHERE proname = 'watch_seats_refuse_update')`).Scan(&tables, &funcs); err != nil || tables != 0 || funcs != 0 {
		t.Errorf("after rolling back 0123: watch_seats count %d, function count %d (%v), want both dropped", tables, funcs, err)
	}
}

// TestMigrate_0124_CrewMessagesRepositoryAnchor pins 0124 (#5713, E116.4,
// ADR-151 D7): crew_messages gains a repository TEXT column, NOT NULL with
// default ”. A row written BEFORE 0124 (at 0123, without the column) reads
// back ” once 0124 applies, which is the backfill the additive column
// promises. Rolling 0124 back drops the column and lands on 0123.
func TestMigrate_0124_CrewMessagesRepositoryAnchor(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()

	columnState := func(label string) (exists bool, nullable, dataType, def string) {
		t.Helper()
		pool, err := postgres.Connect(ctx, url)
		if err != nil {
			t.Fatalf("%s: Connect: %v", label, err)
		}
		defer pool.Close()
		var d *string
		err = pool.QueryRow(ctx, `SELECT is_nullable, data_type, column_default FROM information_schema.columns
			WHERE table_name = 'crew_messages' AND column_name = 'repository'`).Scan(&nullable, &dataType, &d)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "", "", ""
		}
		if err != nil {
			t.Fatalf("%s: read column: %v", label, err)
		}
		if d != nil {
			def = *d
		}
		return true, nullable, dataType, def
	}
	assertColumn := func(label string) {
		t.Helper()
		exists, nullable, dataType, def := columnState(label)
		if !exists || nullable != "NO" || dataType != "text" || def != "''::text" {
			t.Errorf("%s: crew_messages.repository exists=%v nullable=%q type=%q default=%q, want true/NO/text/''::text",
				label, exists, nullable, dataType, def)
		}
	}
	assertColumn("after MigrateUp")

	// Seed a pre-0124 row: roll back to 0123, insert without the column,
	// re-apply 0124 and read the backfilled value.
	downThrough(t, url, "0124")
	if exists, _, _, _ := columnState("at 0123"); exists {
		t.Fatal("at 0123: crew_messages.repository still exists, want it dropped by the 0124 down")
	}
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect at 0123: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO crew_messages (sent_sequence, sent_entry_hash, issue_ref, message_type,
		sender_role, recipient_role, thread_root_sequence, state, sent_at, last_applied_sequence)
		VALUES (7, 'hash-7', 'o/r#1', 'notice', 'captain', 'planner', 7, 'open', now(), 7)`); err != nil {
		pool.Close()
		t.Fatalf("seed pre-0124 row: %v", err)
	}
	pool.Close()
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("re-apply 0124: %v", err)
	}
	assertColumn("after re-applying 0124")
	pool, err = postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect after re-apply: %v", err)
	}
	var repo string
	err = pool.QueryRow(ctx, `SELECT repository FROM crew_messages WHERE sent_sequence = 7`).Scan(&repo)
	pool.Close()
	if err != nil || repo != "" {
		t.Errorf("pre-0124 row repository = %q (%v), want '' (the NOT NULL DEFAULT backfill)", repo, err)
	}

	downThrough(t, url, "0124")
	if exists, _, _, _ := columnState("after rolling back 0124"); exists {
		t.Error("after rolling back 0124: crew_messages.repository still exists, want it dropped")
	}
}

// TestMigrate_0125_AuditEntriesXactID pins 0125 (#5716, ADR-151 D3): after
// up, audit_entries.xact_id is a nullable xid8 defaulting to
// pg_current_xact_id(), served by the partial audit_entries_xact_seq_idx; a
// new row written without naming the column carries its writing
// transaction's id, and every row of one transaction carries the same id; a
// row written before 0125 reads NULL (no rewrite). Rolling 0125 back drops
// the index and the column and lands on 0124.
func TestMigrate_0125_AuditEntriesXactID(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	insert := func(pool interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	}) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO audit_entries (id, category, payload, entry_hash) VALUES ($1, 'feed_migration_test', '{}'::jsonb, $2)`,
			id, id.String()); err != nil {
			t.Fatalf("insert audit row: %v", err)
		}
		return id
	}

	// A row written while 0125 is not applied.
	downThrough(t, url, "0125")
	pre, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	legacy := insert(pre)
	pre.Close()
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp (re-apply 0125): %v", err)
	}

	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var dataType, nullable string
	var colDefault *string
	if err := pool.QueryRow(ctx,
		`SELECT data_type, is_nullable, column_default FROM information_schema.columns
		  WHERE table_name = 'audit_entries' AND column_name = 'xact_id'`).Scan(&dataType, &nullable, &colDefault); err != nil {
		t.Fatalf("read xact_id column: %v", err)
	}
	if dataType != "xid8" || nullable != "YES" || colDefault == nil || *colDefault != "pg_current_xact_id()" {
		t.Errorf("xact_id = %s nullable=%s default=%v, want xid8 nullable=YES default=pg_current_xact_id()", dataType, nullable, colDefault)
	}
	var indexDef string
	if err := pool.QueryRow(ctx,
		`SELECT indexdef FROM pg_indexes WHERE tablename = 'audit_entries' AND indexname = 'audit_entries_xact_seq_idx'`).Scan(&indexDef); err != nil {
		t.Fatalf("read audit_entries_xact_seq_idx: %v", err)
	}
	if !strings.Contains(indexDef, "(xact_id, sequence)") || !strings.Contains(indexDef, "WHERE (xact_id IS NOT NULL)") {
		t.Errorf("audit_entries_xact_seq_idx = %q, want (xact_id, sequence) WHERE xact_id IS NOT NULL", indexDef)
	}

	xactOf := func(id uuid.UUID) *string {
		t.Helper()
		var x *string
		if err := pool.QueryRow(ctx, `SELECT xact_id::text FROM audit_entries WHERE id = $1`, id).Scan(&x); err != nil {
			t.Fatalf("read xact_id of %s: %v", id, err)
		}
		return x
	}
	if x := xactOf(legacy); x != nil {
		t.Errorf("row written before 0125 has xact_id %q, want NULL", *x)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	first, second := insert(tx), insert(tx)
	var txXact string
	if err := tx.QueryRow(ctx, `SELECT pg_current_xact_id()::text`).Scan(&txXact); err != nil {
		t.Fatalf("read pg_current_xact_id: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	later := insert(pool)
	for _, id := range []uuid.UUID{first, second} {
		if x := xactOf(id); x == nil || *x != txXact {
			t.Errorf("row %s xact_id = %v, want the writing transaction's %s", id, x, txXact)
		}
	}
	if x := xactOf(later); x == nil || *x == txXact {
		t.Errorf("row of a later transaction xact_id = %v, want non-NULL and distinct from %s", x, txXact)
	}

	pool.Close()
	downThrough(t, url, "0125")
	check, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect after down: %v", err)
	}
	defer check.Close()
	var cols, idx int
	if err := check.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM information_schema.columns WHERE table_name = 'audit_entries' AND column_name = 'xact_id'),
		(SELECT count(*) FROM pg_indexes WHERE indexname = 'audit_entries_xact_seq_idx')`).Scan(&cols, &idx); err != nil || cols != 0 || idx != 0 {
		t.Errorf("after rolling back 0125: xact_id column count %d, index count %d (%v), want both dropped", cols, idx, err)
	}
}

// TestMigrate_0126_MergeBaseOwnership pins 0126 (#4832, ADR-152 D1-D2):
// merge_base_occupancies exists with its CHECKs (a nullable account_id for
// the untenanted scope, non-empty repo/base/head, the three dispatch paths)
// and its run_id primary key. Rolling 0126 back drops the table and lands on
// 0125.
func TestMigrate_0126_MergeBaseOwnership(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	tableExists := func(label string) bool {
		t.Helper()
		pool, err := postgres.Connect(ctx, url)
		if err != nil {
			t.Fatalf("%s: Connect: %v", label, err)
		}
		defer pool.Close()
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass('merge_base_occupancies') IS NOT NULL`).Scan(&ok); err != nil {
			t.Fatalf("%s: read table: %v", label, err)
		}
		return ok
	}
	if !tableExists("after MigrateUp") {
		t.Fatal("after MigrateUp: merge_base_occupancies does not exist")
	}

	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var runID string
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source)
VALUES (gen_random_uuid(), 'o/r', 'feature_change', 'sha', 'cli') RETURNING id::text`).Scan(&runID); err != nil {
		pool.Close()
		t.Fatalf("seed run: %v", err)
	}
	insert := func(repo, base, path, head string) error {
		_, err := pool.Exec(ctx, `INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
VALUES ($1, NULL, $2, $3, $4, $5, now())`, runID, repo, base, path, head)
		return err
	}
	for name, args := range map[string][4]string{
		"empty repo": {"", "main", "inline", "h"}, "empty base": {"o/r", "", "inline", "h"},
		"unknown path": {"o/r", "main", "auto_merge_stage", "h"}, "empty head": {"o/r", "main", "inline", ""},
	} {
		if err := insert(args[0], args[1], args[2], args[3]); err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: insert err = %v, want a CHECK violation (23514)", name, err)
		}
	}
	if err := insert("o/r", "main", "queue", "h"); err != nil {
		t.Errorf("untenanted (NULL account_id) insert: %v", err)
	}
	if err := insert("o/r", "release", "inline", "h"); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second occupancy of one run = %v, want the run_id primary key (23505)", err)
	}
	var since, uncertain *string
	if err := pool.QueryRow(ctx, `SELECT occupied_since::text, uncertain_at::text FROM merge_base_occupancies WHERE run_id = $1`, runID).
		Scan(&since, &uncertain); err != nil || since == nil || uncertain != nil {
		t.Errorf("occupied_since %v, uncertain_at %v (%v); want a defaulted instant and NULL", since, uncertain, err)
	}
	pool.Close()

	downThrough(t, url, "0126")
	if tableExists("after rolling back 0126") {
		t.Error("after rolling back 0126: merge_base_occupancies still exists, want it dropped")
	}
}

// TestMigrate_0127_MergeWindows pins ADR-156's merge_windows table (#5753):
// its CHECKs, the one-standing-window-per-base partial unique index (a second
// standing row is refused; one is admitted after the first closes), the
// merge_queue_candidates.pass_started_at column, and that MigrateDown drops
// both and lands on 0126.
func TestMigrate_0127_MergeWindows(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	shape := func(label string) (table, column bool) {
		t.Helper()
		pool, err := postgres.Connect(ctx, url)
		if err != nil {
			t.Fatalf("%s: Connect: %v", label, err)
		}
		defer pool.Close()
		if err := pool.QueryRow(ctx, `SELECT to_regclass('merge_windows') IS NOT NULL,
  EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'merge_queue_candidates' AND column_name = 'pass_started_at')`).
			Scan(&table, &column); err != nil {
			t.Fatalf("%s: read shape: %v", label, err)
		}
		return table, column
	}
	if table, column := shape("after MigrateUp"); !table || !column {
		t.Fatalf("after MigrateUp: merge_windows %v, pass_started_at %v; want both", table, column)
	}

	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// insert writes one window; extraCol/extraVal add one more column (a SQL
	// literal), "" for none.
	insert := func(repo, base string, pr int64, wait, open int, extraCol, extraVal string) error {
		cols, vals := "", ""
		if extraCol != "" {
			cols, vals = ", "+extraCol, ", "+extraVal
		}
		_, err := pool.Exec(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds`+cols+`)
VALUES ($1, $2, $3, 'https://github.com/o/r/pull/1', 'operator:a', $4, $5`+vals+`)`, repo, base, pr, wait, open)
		return err
	}
	for name, err := range map[string]error{
		"empty repo":               insert("", "main", 1, 60, 60, "", ""),
		"empty base":               insert("o/r", "", 1, 60, 60, "", ""),
		"zero pr":                  insert("o/r", "main", 0, 60, 60, "", ""),
		"zero wait bound":          insert("o/r", "main", 1, 0, 60, "", ""),
		"zero open bound":          insert("o/r", "main", 1, 60, 0, "", ""),
		"close reason, no instant": insert("o/r", "main", 1, 60, 60, "close_reason", "'released'"),
		"closed, no reason":        insert("o/r", "main", 1, 60, 60, "closed_at", "clock_timestamp()"),
		"effect before open":       insert("o/r", "main", 1, 60, 60, "effective_at", "'2000-01-01'::timestamptz"),
		"forge error, no instant":  insert("o/r", "main", 1, 60, 60, "last_forge_error", "'boom'"),
	} {
		if err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: insert err = %v, want a CHECK violation (23514)", name, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds, close_reason, closed_at)
VALUES ('o/r', 'main', 1, 'u', 'op', 60, 60, 'abandoned', clock_timestamp())`); err == nil || !strings.Contains(err.Error(), "23514") {
		t.Errorf("unknown close reason = %v, want a CHECK violation (23514)", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds, last_forge_error, last_forge_error_at)
VALUES ('o/r', 'main', 1, 'u', 'op', 60, 60, repeat('x', 513), clock_timestamp())`); err == nil || !strings.Contains(err.Error(), "23514") {
		t.Errorf("513-byte forge error = %v, want a CHECK violation (23514)", err)
	}
	if err := insert("o/r", "main", 1, 60, 60, "", ""); err != nil {
		t.Fatalf("first standing (untenanted) window: %v", err)
	}
	if err := insert("o/r", "main", 2, 60, 60, "", ""); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second standing window on one base = %v, want the partial unique index (23505)", err)
	}
	if err := insert("o/r", "release", 2, 60, 60, "", ""); err != nil {
		t.Errorf("standing window on another base: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE merge_windows SET closed_at = clock_timestamp(), close_reason = 'released'
WHERE repo = 'o/r' AND base_ref = 'main'`); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := insert("o/r", "main", 3, 60, 60, "", ""); err != nil {
		t.Errorf("standing window after the first closed: %v", err)
	}
	var opened, paged *string
	if err := pool.QueryRow(ctx, `SELECT opened_at::text, wait_paged_at::text FROM merge_windows WHERE pr_number = 3`).
		Scan(&opened, &paged); err != nil || opened == nil || paged != nil {
		t.Errorf("opened_at %v, wait_paged_at %v (%v); want a defaulted instant and NULL", opened, paged, err)
	}
	pool.Close()

	downThrough(t, url, "0127")
	if table, column := shape("after rolling back 0127"); table || column {
		t.Errorf("after rolling back 0127: merge_windows %v, pass_started_at %v; want both dropped", table, column)
	}
}

// TestMigrate_CaptainRequestsTable pins 0128 (#5933, ADR-159 D1 Storage):
// captain_requests exists under ENABLE + FORCE row-level security with ONE
// captain_requests_tenant_isolation policy whose USING and WITH CHECK equal
// audit_entries' (read from pg_policies for both tables); it carries NO trigger
// and TRUNCATE succeeds (the table is derived and rebuildable); and the ID key
// is UNIQUE NULLS NOT DISTINCT, so a second untenanted (NULL-account) row with
// one (kind, number) is refused unique_violation.
// COUNTERFACTUALS: drop NULLS NOT DISTINCT -> the duplicate NULL-account insert
// succeeds -> red; policy USING (true) -> the predicate equality is red.
func TestMigrate_CaptainRequestsTable(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var rowSec, forceSec bool
	if err := pool.QueryRow(ctx,
		`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = 'captain_requests'`,
	).Scan(&rowSec, &forceSec); err != nil {
		t.Fatalf("query captain_requests RLS flags (0128 table missing?): %v", err)
	}
	if !rowSec || !forceSec {
		t.Errorf("captain_requests relrowsecurity=%v relforcerowsecurity=%v, want true/true", rowSec, forceSec)
	}
	policyPredicates := func(table, policy string) (qual, check string) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT qual, with_check FROM pg_policies WHERE tablename = $1 AND policyname = $2`, table, policy,
		).Scan(&qual, &check); err != nil {
			t.Fatalf("read %s.%s from pg_policies: %v", table, policy, err)
		}
		return qual, check
	}
	crQual, crCheck := policyPredicates("captain_requests", "captain_requests_tenant_isolation")
	aeQual, aeCheck := policyPredicates("audit_entries", "audit_entries_tenant_isolation")
	if crQual != aeQual || crCheck != aeCheck {
		t.Errorf("captain_requests policy predicates drifted from audit_entries':\n USING      %q\n want       %q\n WITH CHECK %q\n want       %q",
			crQual, aeQual, crCheck, aeCheck)
	}
	var policies, triggers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE tablename = 'captain_requests'`).Scan(&policies); err != nil {
		t.Fatalf("count policies: %v", err)
	}
	if policies != 1 {
		t.Errorf("captain_requests policy count = %d, want 1 (a second permissive policy would OR-widen the predicate)", policies)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_trigger WHERE tgrelid = 'captain_requests'::regclass AND NOT tgisinternal`,
	).Scan(&triggers); err != nil {
		t.Fatalf("count triggers: %v", err)
	}
	if triggers != 0 {
		t.Errorf("captain_requests trigger count = %d, want 0 (the table is derived and must stay truncatable)", triggers)
	}

	insert := func(seq int64) error {
		_, err := pool.Exec(ctx, `INSERT INTO captain_requests (raised_sequence, raised_entry_hash, account_id, kind, number,
			repository, raised_by_subject, state, raised_at, last_applied_sequence)
			VALUES ($1, 'h', NULL, 'decision', 1, 'o/r', 'user:a', 'open', now(), $1)`, seq)
		return err
	}
	if err := insert(1); err != nil {
		t.Fatalf("seed untenanted D1: %v", err)
	}
	if err := insert(2); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second untenanted D1 = %v, want unique_violation (23505) from captain_requests_id_key NULLS NOT DISTINCT", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE captain_requests`); err != nil {
		t.Errorf("TRUNCATE captain_requests = %v, want nil (the derived table must be rebuildable)", err)
	}
	if err := insert(3); err != nil {
		t.Errorf("re-seed untenanted D1 after TRUNCATE: %v", err)
	}
}

// TestMigrateDown_CaptainRequestsReversal pins 0128's down migration: after
// rolling back through 0128 the table and its policy are gone, the schema lands
// on 0127, and rows seeded first in the tables 0127 (merge_windows) and 0126
// (merge_base_occupancies) created are untouched.
func TestMigrateDown_CaptainRequestsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var runID string
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source)
VALUES (gen_random_uuid(), 'o/r', 'feature_change', 'sha', 'cli') RETURNING id::text`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
VALUES ($1, NULL, 'o/r', 'main', 'queue', 'h', now())`, runID); err != nil {
		t.Fatalf("seed 0126 merge_base_occupancies row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds)
VALUES ('o/r', 'main', 7, 'https://github.com/o/r/pull/7', 'operator:a', 60, 60)`); err != nil {
		t.Fatalf("seed 0127 merge_windows row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO captain_requests (raised_sequence, raised_entry_hash, kind, number,
		repository, raised_by_subject, state, raised_at, last_applied_sequence)
		VALUES (1, 'h', 'action', 1, 'o/r', 'user:a', 'open', now(), 1)`); err != nil {
		t.Fatalf("seed captain_requests row: %v", err)
	}

	downThrough(t, url, "0128")

	var tables, policies, occupancies, windows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'captain_requests'`).Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables != 0 {
		t.Errorf("captain_requests table count after rollback = %d, want 0", tables)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE policyname = 'captain_requests_tenant_isolation'`).Scan(&policies); err != nil {
		t.Fatalf("count policies: %v", err)
	}
	if policies != 0 {
		t.Errorf("captain_requests_tenant_isolation policy count after rollback = %d, want 0", policies)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_base_occupancies WHERE run_id = $1`, runID).Scan(&occupancies); err != nil {
		t.Fatalf("re-read 0126 row: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM merge_windows WHERE pr_number = 7`).Scan(&windows); err != nil {
		t.Fatalf("re-read 0127 row: %v", err)
	}
	if occupancies != 1 || windows != 1 {
		t.Errorf("after rolling back 0128: merge_base_occupancies rows %d, merge_windows rows %d; want 1 and 1 (untouched)", occupancies, windows)
	}
}

// campaignItemDroppedDependenciesMigration is the version of the migration
// that creates campaign_item_dropped_dependencies (#4512). It is the ONE
// place the number is named: the migration takes main's max+1 at the final
// rebase, and a renumber touches only the up/down pair and this const.
const campaignItemDroppedDependenciesMigration = "0129"

// TestMigrate_CampaignItemDroppedDependencies_Constraints pins the edge-drop
// record table (#4512): the shape CHECK admits only external and
// cancelled_member, the ref CHECK admits only the canonical issue:N form, the
// (item_id, ref) primary key refuses a duplicate record, and deleting the item
// cascades its records.
func TestMigrate_CampaignItemDroppedDependencies_Constraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	campaignID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref) VALUES ($1, 'o/r', 'issue:1')`, campaignID); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	next := 1
	seedItem := func() uuid.UUID {
		t.Helper()
		itemID := uuid.New()
		next++
		if _, err := pool.Exec(ctx,
			`INSERT INTO campaign_items (id, campaign_id, issue_ref) VALUES ($1, $2, $3)`,
			itemID, campaignID, "issue:"+strconv.Itoa(next)); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		return itemID
	}
	const insert = `INSERT INTO campaign_item_dropped_dependencies (item_id, campaign_id, ref, shape, dropped_at) VALUES ($1, $2, $3, $4, $5)`
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	itemID := seedItem()
	if _, err := pool.Exec(ctx, insert, itemID, campaignID, "issue:7", "external", t0); err != nil {
		t.Fatalf("insert a valid external record: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, itemID, campaignID, "issue:12", "cancelled_member", t0); err != nil {
		t.Fatalf("insert a valid cancelled_member record: %v", err)
	}
	var pgErr *pgconn.PgError
	for name, tc := range map[string]struct {
		ref, shape, constraint string
	}{
		"shape outside the set": {"issue:8", "other", "campaign_item_dropped_dependencies_shape_check"},
		"empty shape":           {"issue:9", "", "campaign_item_dropped_dependencies_shape_check"},
		"ref issue:0":           {"issue:0", "external", "campaign_item_dropped_dependencies_ref_check"},
		"ref #5":                {"#5", "external", "campaign_item_dropped_dependencies_ref_check"},
		"ref leading zero":      {"issue:05", "external", "campaign_item_dropped_dependencies_ref_check"},
	} {
		// A fresh item per case, so the primary key never masks the CHECK.
		_, err := pool.Exec(ctx, insert, seedItem(), campaignID, tc.ref, tc.shape, t0)
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != tc.constraint {
			t.Errorf("%s: err = %v, want a %s violation", name, err, tc.constraint)
		}
	}
	if _, err := pool.Exec(ctx, insert, itemID, campaignID, "issue:7", "cancelled_member", t0); !errors.As(err, &pgErr) || pgErr.ConstraintName != "campaign_item_dropped_dependencies_pkey" {
		t.Errorf("duplicate (item_id, ref): err = %v, want a campaign_item_dropped_dependencies_pkey violation", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM campaign_items WHERE id = $1`, itemID); err != nil {
		t.Fatalf("delete the item: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM campaign_item_dropped_dependencies WHERE item_id = $1`, itemID).Scan(&left); err != nil {
		t.Fatalf("read cascade: %v", err)
	}
	if left != 0 {
		t.Errorf("records after deleting the item = %d, want 0 (ON DELETE CASCADE)", left)
	}
}

// TestMigrateDown_CampaignItemDroppedDependenciesReversal pins the edge-drop
// record migration's down (#4512): rolling it back drops
// campaign_item_dropped_dependencies and leaves campaign_items and the item
// intact; MigrateUp again restores the table.
func TestMigrateDown_CampaignItemDroppedDependenciesReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	ctx := context.Background()

	campaignID, itemID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref) VALUES ($1, 'o/r', 'issue:1')`, campaignID); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_items (id, campaign_id, issue_ref, depends_on) VALUES ($1, $2, 'issue:2', '["issue:3"]')`, itemID, campaignID); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO campaign_item_dropped_dependencies (item_id, campaign_id, ref, shape, dropped_at) VALUES ($1, $2, 'issue:9', 'external', $3)`,
		itemID, campaignID, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("insert record after MigrateUp: %v", err)
	}

	downThrough(t, url, campaignItemDroppedDependenciesMigration)

	if tableExists(t, url, "campaign_item_dropped_dependencies") {
		t.Errorf("campaign_item_dropped_dependencies exists after rolling back %s, want dropped", campaignItemDroppedDependenciesMigration)
	}
	var deps string
	if err := pool.QueryRow(ctx, `SELECT depends_on::text FROM campaign_items WHERE id = $1`, itemID).Scan(&deps); err != nil {
		t.Fatalf("read campaign_items after rollback: %v", err)
	}
	if deps != `["issue:3"]` {
		t.Errorf("item depends_on after rollback = %s, want [\"issue:3\"] (campaign_items untouched)", deps)
	}

	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	if !tableExists(t, url, "campaign_item_dropped_dependencies") {
		t.Errorf("campaign_item_dropped_dependencies missing after re-applying %s", campaignItemDroppedDependenciesMigration)
	}
}

// TestMigrate_0130_StageConcurrencySlotsLimitSource pins 0130 (#5745, ADR-154
// D3): stage_concurrency_slots gains three NULLABLE provenance columns, a row
// inserted without them reads three NULLs (the pre-0130 shape read surfaces
// render `unavailable`), and each named CHECK refuses an out-of-vocabulary
// value with check_violation (23514) — including a limit beside a NULL reason,
// which a plain `ignored_declaration = 'stale'` would let through (NULL passes
// a CHECK), and a stale reason without its limit. The store-side vocabulary table is
// backend/internal/concurrency TestSlotRow_LimitSourceCheckRefusesOutOfVocabulary.
func TestMigrate_0130_StageConcurrencySlotsLimitSource(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	for col, wantType := range map[string]string{
		"limit_source": "text", "ignored_declaration": "text", "ignored_declaration_limit": "integer",
	} {
		var dataType, nullable string
		if err := pool.QueryRow(ctx, `SELECT data_type, is_nullable FROM information_schema.columns
WHERE table_name = 'stage_concurrency_slots' AND column_name = $1`, col).Scan(&dataType, &nullable); err != nil {
			t.Fatalf("read column %s (0130 missing?): %v", col, err)
		}
		if dataType != wantType || nullable != "YES" {
			t.Errorf("column %s = %s nullable %s, want %s nullable YES", col, dataType, nullable, wantType)
		}
	}
	for _, name := range []string{
		"stage_concurrency_slots_limit_source_check",
		"stage_concurrency_slots_ignored_declaration_check",
		"stage_concurrency_slots_ignored_declaration_limit_check",
		"stage_concurrency_slots_stale_limit_required_check",
	} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint
WHERE conrelid = 'stage_concurrency_slots'::regclass AND contype = 'c' AND conname = $1`, name).Scan(&n); err != nil {
			t.Fatalf("read constraint %s: %v", name, err)
		}
		if n != 1 {
			t.Errorf("CHECK %s count = %d, want 1", name, n)
		}
	}

	var runID, stageID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, 1, 'implement', 'agent', 'claude-code', 'awaiting_host_dispatch') RETURNING id`, runID).Scan(&stageID); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots (stage_id, run_id, group_key, slot_limit, state)
VALUES ($1, $2, 'local-implement:h1', 1, 'queued')`, stageID, runID); err != nil {
		t.Fatalf("insert a slot row without provenance: %v — 0130 must keep it insertable", err)
	}
	var src, ign *string
	var lim *int32
	if err := pool.QueryRow(ctx, `SELECT limit_source, ignored_declaration, ignored_declaration_limit
FROM stage_concurrency_slots WHERE stage_id = $1`, stageID).Scan(&src, &ign, &lim); err != nil {
		t.Fatalf("read provenance: %v", err)
	}
	if src != nil || ign != nil || lim != nil {
		t.Errorf("unset provenance = (%v, %v, %v), want three NULLs", src, ign, lim)
	}
	for name, set := range map[string]string{
		"source out of vocabulary": `limit_source = 'host'`,
		"source unavailable":       `limit_source = 'unavailable'`,
		"reason out of vocabulary": `ignored_declaration = 'expired'`,
		"limit beside NULL reason": `ignored_declaration = NULL, ignored_declaration_limit = 3`,
		"limit beside dropped":     `ignored_declaration = 'dropped', ignored_declaration_limit = 3`,
		"stale limit 65":           `ignored_declaration = 'stale', ignored_declaration_limit = 65`,
		"stale without a limit":    `ignored_declaration = 'stale', ignored_declaration_limit = NULL`,
	} {
		if _, err := pool.Exec(ctx, `UPDATE stage_concurrency_slots SET `+set+` WHERE stage_id = $1`, stageID); err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: UPDATE err = %v, want a CHECK violation (23514)", name, err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE stage_concurrency_slots
SET limit_source = 'fishhawkd_default', ignored_declaration = 'stale', ignored_declaration_limit = 3 WHERE stage_id = $1`, stageID); err != nil {
		t.Errorf("a valid stale trio: UPDATE = %v, want accepted", err)
	}
}

// TestMigrateDown_StageConcurrencySlotsLimitSourceReversal pins 0130's down
// migration (#2815 convention): rolling back through 0130 drops the three
// provenance columns (and their CHECKs with them) while a seeded slot row
// survives with its slot_limit and state.
func TestMigrateDown_StageConcurrencySlotsLimitSourceReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var runID, stageID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state)
VALUES (gen_random_uuid(), 'o/r', 'w', 'sha', 'cli', 'running') RETURNING id`).Scan(&runID); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
VALUES (gen_random_uuid(), $1, 1, 'implement', 'agent', 'claude-code', 'awaiting_host_dispatch') RETURNING id`, runID).Scan(&stageID); err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stage_concurrency_slots
  (stage_id, run_id, group_key, slot_limit, state, limit_source, ignored_declaration, ignored_declaration_limit)
VALUES ($1, $2, 'local-implement:h1', 3, 'queued', 'fishhawkd_default', 'stale', 2)`, stageID, runID); err != nil {
		t.Fatalf("seed a slot row with provenance: %v", err)
	}

	downThrough(t, url, "0130")

	var cols, checks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
WHERE table_name = 'stage_concurrency_slots'
  AND column_name IN ('limit_source', 'ignored_declaration', 'ignored_declaration_limit')`).Scan(&cols); err != nil {
		t.Fatalf("count columns: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint
WHERE conrelid = 'stage_concurrency_slots'::regclass AND conname IN (
  'stage_concurrency_slots_limit_source_check',
  'stage_concurrency_slots_ignored_declaration_check',
  'stage_concurrency_slots_ignored_declaration_limit_check',
  'stage_concurrency_slots_stale_limit_required_check')`).Scan(&checks); err != nil {
		t.Fatalf("count constraints: %v", err)
	}
	if cols != 0 || checks != 0 {
		t.Errorf("after rolling back 0130: %d provenance columns and %d CHECKs remain, want 0 and 0", cols, checks)
	}
	var limit int
	var state string
	if err := pool.QueryRow(ctx, `SELECT slot_limit, state FROM stage_concurrency_slots WHERE stage_id = $1`, stageID).Scan(&limit, &state); err != nil {
		t.Fatalf("re-read the seeded slot row after rolling back 0130: %v", err)
	}
	if limit != 3 || state != "queued" {
		t.Errorf("seeded slot row after rollback = (slot_limit %d, state %q), want (3, queued)", limit, state)
	}
}

func TestMigrateDown_OperatorModelUsageReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	if !tableExists(t, url, "operator_model_usage") {
		t.Fatal("operator usage table missing")
	}
	downThrough(t, url, "0131")
	if tableExists(t, url, "operator_model_usage") || !tableExists(t, url, "runs") {
		t.Fatal("rollback must remove only usage storage")
	}
}

// TestMigrate_0132_MergeQueueExternalAdvances pins ADR-152 D4's
// merge_queue_external_advances table (#5721): its columns, its CHECKs (the
// closed attribution set, a pull request or a pushed commit named, a run
// named only by a fishhawk attribution, no window after a failed window
// read, the 256-byte actor backstop, the two pre-scan read names), RLS off,
// and the (COALESCE(account_id, nil UUID), repo, base_ref, observed_tip_sha)
// unique identity: a second untenanted row for one tip is refused, another
// account's row for the same tip is admitted.
func TestMigrate_0132_MergeQueueExternalAdvances(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()

	var cols []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(column_name::text ORDER BY ordinal_position), '{}')
FROM information_schema.columns WHERE table_name = 'merge_queue_external_advances'`).Scan(&cols); err != nil {
		t.Fatalf("read columns: %v", err)
	}
	wantCols := []string{"id", "account_id", "repo", "base_ref", "observed_tip_sha", "prior_tip_sha", "pr_number", "pr_url",
		"pushed_commit_sha", "actor", "attribution", "attribution_basis", "attributed_run_id", "window_id",
		"prescan_read_failed", "delivery_id", "observed_at", "repository_id"}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("columns = %v, want %v", cols, wantCols)
	}
	var rls bool
	if err := pool.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE relname = 'merge_queue_external_advances'`).Scan(&rls); err != nil || rls {
		t.Errorf("relrowsecurity = %v (%v), want false (explicit account scoping, as 0126/0127)", rls, err)
	}

	// insert writes one row at tip: the base row is a valid untenanted
	// external/merged_by record; extraCols/extraVals (comma-separated SQL
	// literals) override base columns or add others.
	insert := func(tip string, extraCols, extraVals string) error {
		set := map[string]string{"repo": "'o/r'", "base_ref": "'main'", "observed_tip_sha": "$1",
			"attribution": "'external'", "attribution_basis": "'merged_by'"}
		order := []string{"repo", "base_ref", "observed_tip_sha", "attribution", "attribution_basis"}
		if extraCols != "" {
			vals := strings.Split(extraVals, ", ")
			for i, c := range strings.Split(extraCols, ", ") {
				if _, ok := set[c]; !ok {
					order = append(order, c)
				}
				set[c] = vals[i]
			}
		}
		vals := make([]string, len(order))
		for i, c := range order {
			vals[i] = set[c]
		}
		_, err := pool.Exec(ctx, `INSERT INTO merge_queue_external_advances (`+strings.Join(order, ", ")+`)
VALUES (`+strings.Join(vals, ", ")+`)`, tip)
		return err
	}
	for name, err := range map[string]error{
		"empty repo":            insert("t", "pr_number, repo", "7, ''"),
		"empty base":            insert("t", "pr_number, base_ref", "7, ''"),
		"empty tip":             insert("", "pr_number", "7"),
		"zero pr":               insert("t", "pr_number", "0"),
		"no pr, no pushed sha":  insert("t", "", ""),
		"unknown attribution":   insert("t", "pr_number, attribution", "7, 'maybe'"),
		"empty basis":           insert("t", "pr_number, attribution_basis", "7, ''"),
		"run on external":       insert("t", "pr_number, attributed_run_id", "7, gen_random_uuid()"),
		"257-byte actor":        insert("t", "pr_number, actor", "7, repeat('a',257)"),
		"empty actor":           insert("t", "pr_number, actor", "7, ''"),
		"unknown pre-scan read": insert("t", "pr_number, prescan_read_failed", "7, 'forge'"),
		"window after a failed window read": insert("t", "pr_number, prescan_read_failed, window_id",
			"7, 'merge_windows', gen_random_uuid()"),
	} {
		if err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: insert err = %v, want a CHECK violation (23514)", name, err)
		}
	}
	for name, err := range map[string]error{
		"direct push":                       insert("t-push", "pushed_commit_sha", "'t-push'"),
		"fishhawk naming a run":             insert("t-run", "pr_number, attribution, attribution_basis, attributed_run_id", "7, 'fishhawk', 'dispatch_claim', gen_random_uuid()"),
		"256-byte actor":                    insert("t-actor", "pr_number, actor", "7, repeat('a',256)"),
		"ownership read failed with window": insert("t-own", "pr_number, prescan_read_failed, window_id", "7, 'ownership', gen_random_uuid()"),
		"window read failed, no window":     insert("t-win", "pr_number, prescan_read_failed", "7, 'merge_windows'"),
	} {
		if err != nil {
			t.Errorf("%s: insert err = %v, want accepted", name, err)
		}
	}

	if err := insert("t1", "pr_number", "7"); err != nil {
		t.Fatalf("first untenanted row: %v", err)
	}
	if err := insert("t1", "pr_number", "8"); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second untenanted row for one tip = %v, want the unique identity (23505)", err)
	}
	acct := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "xa-"+acct.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if err := insert("t1", "pr_number, account_id", "7, '"+acct.String()+"'"); err != nil {
		t.Errorf("another account's row for the same tip: %v", err)
	}
	if err := insert("t1", "pr_number, account_id", "7, '"+acct.String()+"'"); err == nil || !strings.Contains(err.Error(), "23505") {
		t.Errorf("second tenanted row for one tip = %v, want the unique identity (23505)", err)
	}
	if err := insert("t1", "pr_number, base_ref", "7, 'release'"); err != nil {
		t.Errorf("same tip on another base: %v", err)
	}
	var observed *string
	if err := pool.QueryRow(ctx, `SELECT observed_at::text FROM merge_queue_external_advances WHERE observed_tip_sha = 't1' AND account_id IS NULL AND base_ref = 'main'`).
		Scan(&observed); err != nil || observed == nil {
		t.Errorf("observed_at %v (%v); want a defaulted instant", observed, err)
	}
}

// TestMigrateDown_MergeQueueExternalAdvancesReversal pins 0132's down
// migration: rolling back through 0132 drops merge_queue_external_advances,
// lands on 0128, and leaves rows seeded first in the tables 0127
// (merge_windows) and 0128 (captain_requests) created untouched.
func TestMigrateDown_MergeQueueExternalAdvancesReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds)
VALUES ('o/r', 'main', 7, 'https://github.com/o/r/pull/7', 'operator:a', 60, 60)`); err != nil {
		t.Fatalf("seed 0127 merge_windows row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO captain_requests (raised_sequence, raised_entry_hash, kind, number,
		repository, raised_by_subject, state, raised_at, last_applied_sequence)
		VALUES (1, 'h', 'action', 1, 'o/r', 'user:a', 'open', now(), 1)`); err != nil {
		t.Fatalf("seed 0128 captain_requests row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO merge_queue_external_advances (repo, base_ref, observed_tip_sha, pr_number, attribution, attribution_basis)
VALUES ('o/r', 'main', 't', 7, 'external', 'merged_by')`); err != nil {
		t.Fatalf("seed 0132 row: %v", err)
	}

	downThrough(t, url, "0132")

	var table bool
	var windows, requests int
	if err := pool.QueryRow(ctx, `SELECT to_regclass('merge_queue_external_advances') IS NOT NULL`).Scan(&table); err != nil {
		t.Fatalf("read table: %v", err)
	}
	if table {
		t.Error("after rolling back 0132: merge_queue_external_advances still exists, want it dropped")
	}
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM merge_windows WHERE pr_number = 7), (SELECT count(*) FROM captain_requests)`).
		Scan(&windows, &requests); err != nil {
		t.Fatalf("re-read 0127/0128 rows: %v", err)
	}
	if windows != 1 || requests != 1 {
		t.Errorf("after rolling back 0132: merge_windows rows %d, captain_requests rows %d; want 1 and 1 (untouched)", windows, requests)
	}
}

// Keep the observer on another connection so it sees only committed state.
func repositoryFixture(t *testing.T) (string, *pgx.Conn, *pgx.Conn) {
	t.Helper()
	url := startContainer(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatal(err)
	}
	return url, migrationConn(t, url), migrationConn(t, url)
}

func migrationConn(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func repositoryExec(t *testing.T, c *pgx.Conn, query string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func repositoryValue[T any](t *testing.T, c *pgx.Conn, query string, args ...any) T {
	t.Helper()
	var v T
	if err := c.QueryRow(t.Context(), query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

func repositoryReject(t *testing.T, c *pgx.Conn, code, constraint, query string, args ...any) {
	t.Helper()
	_, err := c.Exec(t.Context(), query, args...)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != code || pg.ConstraintName != constraint {
		t.Fatalf("want %s %s, got %v", code, constraint, err)
	}
}

const insertRepository = `INSERT INTO repositories (id, provider, forge_host, forge_repo_id, display_name)
	VALUES ($1, $2, $3, $4, $5)`

const insertRepositoryName = `INSERT INTO repository_names
	(provider, forge_host, name_folded, display_name, repository_id, first_seen, verified_at)
	VALUES ($1, $2, $3, $4, $5, now(), now())`

const insertRepositoryRun = `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, updated_at)
	VALUES ($1, 'Owner/Repo', 'wf', 'sha', 'cli', '2001-01-01 UTC')`

func TestMigrate_0133_RepositoryIdentity(t *testing.T) {
	t.Parallel()
	_, db, read := repositoryFixture(t)
	ctx := t.Context()
	id := uuid.New()
	repositoryExec(t, db, insertRepository, id, "github", "github.com", "42", "Owner/Repo")

	t.Run("shape", func(t *testing.T) {
		for table, want := range map[string]string{
			"repositories":     "id uuid,provider text,forge_host text,forge_repo_id text,account_id uuid?,display_name text",
			"repository_names": "provider text,forge_host text,name_folded text,display_name text,repository_id uuid,first_seen timestamptz,verified_at timestamptz,superseded_at timestamptz?",
		} {
			got := repositoryValue[string](t, read, `SELECT coalesce(string_agg(a.attname || ' ' || typ.typname ||
				CASE WHEN a.attnotnull THEN '' ELSE '?' END, ',' ORDER BY a.attnum), '')
				FROM pg_attribute a JOIN pg_type typ ON typ.oid = a.atttypid
				WHERE a.attrelid = to_regclass($1) AND a.attnum > 0 AND NOT a.attisdropped`, table)
			if got != want {
				t.Errorf("%s columns = %q, want %q", table, got, want)
			}
		}
		keys := repositoryValue[[]string](t, read, `SELECT array_agg(pg_get_constraintdef(oid) ORDER BY pg_get_constraintdef(oid))
			FROM pg_constraint WHERE conrelid IN ('repositories'::regclass, 'repository_names'::regclass)
			AND contype IN ('p','u','f')`)
		wantKeys := []string{
			"FOREIGN KEY (repository_id, provider, forge_host) REFERENCES repositories(id, provider, forge_host)",
			"PRIMARY KEY (id)", "UNIQUE (id, provider, forge_host)", "UNIQUE (provider, forge_host, forge_repo_id)",
		}
		if !reflect.DeepEqual(keys, wantKeys) {
			t.Errorf("identity keys = %v, want %v", keys, wantKeys)
		}
		indexes := repositoryValue[[]string](t, read, `SELECT array_agg(indexrelid::regclass::text ORDER BY indexrelid::regclass::text)
			FROM pg_index WHERE indrelid='repository_names'::regclass AND indisunique AND indisvalid
			AND pg_get_expr(indpred,indrelid) = '(superseded_at IS NULL)'`)
		if !reflect.DeepEqual(indexes, []string{"repository_names_live_claim", "repository_names_live_repository"}) {
			t.Errorf("live unique indexes = %v", indexes)
		}
		links := repositoryValue[[]string](t, read, `SELECT array_agg(c.relname::text ORDER BY c.relname)
			FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
			JOIN pg_constraint fk ON fk.conrelid = c.oid AND fk.conkey = ARRAY[a.attnum]
			WHERE a.attname = 'repository_id' AND a.atttypid = 'uuid'::regtype AND NOT a.attnotnull AND NOT a.atthasdef
			AND fk.convalidated AND pg_get_constraintdef(fk.oid) = 'FOREIGN KEY (repository_id) REFERENCES repositories(id)'`)
		wantLinks := strings.Fields(`alert_incidents campaigns captain_read_watermarks captain_requests crew_messages decision_index
			merge_base_occupancies merge_candidate_queue_entries merge_queue_external_advances merge_queue_trains merge_queue_verdicts
			merge_windows refinement_drafts refinement_filing_sessions repo_acl_entries runs specialist_jobs user_report_cursors watch_seats`)
		if !reflect.DeepEqual(links, wantLinks) {
			t.Errorf("nullable repository links = %v, want %v", links, wantLinks)
		}
	})

	t.Run("lastOwner", func(t *testing.T) {
		owner, repo := uuid.New(), uuid.New()
		repositoryExec(t, db, "INSERT INTO accounts (id,account_key) VALUES ($1,'owner')", owner)
		repositoryExec(t, db, `INSERT INTO repositories (id,provider,forge_host,forge_repo_id,account_id,display_name)
			VALUES ($1,'github','github.com','99',$2,'Owner/Gone')`, repo, owner)
		repositoryExec(t, db, "DELETE FROM accounts WHERE id=$1", owner)
		if !repositoryValue[bool](t, read, "SELECT EXISTS (SELECT FROM repositories WHERE id=$1 AND account_id=$2)", repo, owner) {
			t.Error("account deletion lost last observed owner")
		}
	})
	t.Run("identity", func(t *testing.T) {
		repositoryReject(t, db, "23505", "repositories_identity_key", insertRepository, uuid.New(), "github", "github.com", "42", "Owner/Repo")
		repositoryReject(t, db, "23505", "repositories_pkey", insertRepository, id, "github", "other.example", "43", "Other/Repo")
		// Equal numeric ids are independent across providers and hosts.
		repositoryExec(t, db, insertRepository, uuid.New(), "gitlab", "github.com", "42", "Owner/Repo")
		repositoryExec(t, db, insertRepository, uuid.New(), "github", "git.example:8443", "42", "Owner/Repo")
	})
	for _, tc := range []struct{ name, column, provider, host, number, display string }{
		{"provider", "provider", "other", "github.com", "1", "Owner/Repo"},
		{"decimal/zero", "forge_repo_id", "github", "github.com", "0", "Owner/Repo"},
		{"decimal/negative", "forge_repo_id", "github", "github.com", "-1", "Owner/Repo"},
		{"decimal/leadingZero", "forge_repo_id", "github", "github.com", "01", "Owner/Repo"},
		{"decimal/node", "forge_repo_id", "github", "github.com", "R_abc", "Owner/Repo"},
		{"host/empty", "forge_host", "github", "", "1", "Owner/Repo"},
		{"host/uppercase", "forge_host", "github", "GitHub.com", "1", "Owner/Repo"},
		{"host/path", "forge_host", "github", "github.com/api", "1", "Owner/Repo"},
		{"display", "display_name", "github", "github.com", "1", "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repositoryReject(t, db, "23514", "repositories_"+tc.column+"_check", insertRepository, uuid.New(), tc.provider, tc.host, tc.number, tc.display)
		})
	}
	t.Run("FK", func(t *testing.T) {
		runID := uuid.New()
		repositoryExec(t, db, insertRepositoryRun, runID)
		repositoryReject(t, db, "23503", "runs_repository_id_fkey", `UPDATE runs SET repository_id=$1 WHERE id=$2`, uuid.New(), runID)
		repositoryReject(t, db, "23503", "repository_names_route_fkey", insertRepositoryName, "github", "github.com", "owner/repo", "Owner/Repo", uuid.New())
	})
	t.Run("crossRoute", func(t *testing.T) {
		repositoryReject(t, db, "23503", "repository_names_route_fkey", insertRepositoryName, "github", "other.example", "owner/repo", "Owner/Repo", id)
		repositoryReject(t, db, "23503", "repository_names_route_fkey", insertRepositoryName, "gitlab", "github.com", "owner/repo", "Owner/Repo", id)
	})

	t.Run("closed", func(t *testing.T) {
		repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/repo", "Owner/Repo", id)
		// Roll back the disposable role and its test-only grants together.
		repositoryExec(t, read, "BEGIN")
		defer repositoryExec(t, read, "ROLLBACK")
		role := pgx.Identifier{"probe_" + uuid.NewString()}.Sanitize()
		repositoryExec(t, read, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS")
		repositoryExec(t, read, "GRANT "+role+" TO CURRENT_USER")
		for _, table := range []string{"repositories", "repository_names"} {
			closed := repositoryValue[bool](t, read, `SELECT relrowsecurity AND relforcerowsecurity
				AND NOT EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid)
				AND NOT EXISTS (SELECT FROM aclexplode(c.relacl) WHERE grantee <> c.relowner)
				FROM pg_class c WHERE oid=to_regclass($1)`, table)
			if !closed {
				t.Errorf("%s requires ENABLE + FORCE RLS, no policies or grants", table)
			}
		}
		repositoryExec(t, read, "GRANT SELECT ON repositories, repository_names TO "+role)
		repositoryExec(t, read, "SET LOCAL ROLE "+role)
		if n := repositoryValue[int](t, read, `SELECT (SELECT count(*) FROM repositories)+(SELECT count(*) FROM repository_names)`); n != 0 {
			t.Errorf("probe saw %d offline rows", n)
		}
	})

	t.Run("scans", func(t *testing.T) {
		key := uuid.New()
		repositoryExec(t, db, insertRepositoryRun, key)
		repositoryExec(t, db, `INSERT INTO campaigns (id,repo,epic_ref) VALUES ($1,'Owner/Repo','issue:1')`, key)
		repositoryExec(t, db, `INSERT INTO refinement_drafts (id,session_id,brief,draft,repo) VALUES ($1,$1,'brief','{}','Owner/Repo')`, key)
		repositoryExec(t, db, `INSERT INTO refinement_filing_sessions (draft_id,session_id,repo) VALUES ($1,$1,'Owner/Repo')`, key)
		repositoryExec(t, db, `INSERT INTO repo_acl_entries (id,provider,subject,repo,permission) VALUES ($1,'github','user','Owner/Repo','read')`, key)
		check := func(want *uuid.UUID) {
			assertID := func(table string, got *uuid.UUID, err error) {
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("%s RepositoryID = %v (%v), want %v", table, got, err, want)
				}
			}
			r, err := rundb.New(read).GetRun(ctx, key)
			assertID("runs", r.RepositoryID, err)
			c, err := campaigndb.New(read).GetCampaign(ctx, key)
			assertID("campaigns", c.RepositoryID, err)
			d, err := refinementdb.New(read).GetRefinementDraft(ctx, key)
			assertID("drafts", d.RepositoryID, err)
			s, err := refinementdb.New(read).GetRefinementFilingSession(ctx, key)
			assertID("filings", s.RepositoryID, err)
			a, err := repoacldb.New(read).GetRepoACLEntry(ctx, repoacldb.GetRepoACLEntryParams{Provider: "github", Subject: "user", Repo: "Owner/Repo"})
			assertID("ACL", a.RepositoryID, err)
		}
		check(nil)
		for _, table := range []string{"runs", "campaigns", "refinement_drafts", "repo_acl_entries"} {
			repositoryExec(t, db, "UPDATE "+pgx.Identifier{table}.Sanitize()+" SET repository_id=$1 WHERE id=$2", id, key)
		}
		repositoryExec(t, db, `UPDATE refinement_filing_sessions SET repository_id=$1 WHERE draft_id=$2`, id, key)
		check(&id)
	})
}

func TestMigrate_0133_RepositoryNamesLiveClaimUnique(t *testing.T) {
	t.Parallel()
	_, db, read := repositoryFixture(t)
	a, b := uuid.New(), uuid.New()
	repositoryExec(t, db, insertRepository, a, "github", "github.com", "1", "Owner/Repo")
	repositoryExec(t, db, insertRepository, b, "github", "github.com", "2", "owner/repo")
	repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/repo", "Owner/Repo", a)
	t.Run("case", func(t *testing.T) {
		repositoryReject(t, db, "23505", "repository_names_live_claim", insertRepositoryName, "github", "github.com", "owner/repo", "owner/repo", b)
	})
	t.Run("wrongFold", func(t *testing.T) {
		repositoryReject(t, db, "23514", "repository_names_name_folded_check", insertRepositoryName, "github", "github.com", "forged", "owner/repo", b)
	})
	t.Run("empty", func(t *testing.T) {
		repositoryReject(t, db, "23514", "repository_names_name_folded_check", insertRepositoryName, "github", "github.com", "", "", b)
	})
	t.Run("secondName", func(t *testing.T) {
		repositoryReject(t, db, "23505", "repository_names_live_repository", insertRepositoryName, "github", "github.com", "owner/new", "Owner/New", a)
	})
	t.Run("otherRoute", func(t *testing.T) {
		for _, route := range []struct{ provider, host string }{{"github", "git.example:8443"}, {"gitlab", "github.com"}} {
			id := uuid.New()
			repositoryExec(t, db, insertRepository, id, route.provider, route.host, "1", "Owner/Repo")
			repositoryExec(t, db, insertRepositoryName, route.provider, route.host, "owner/repo", "Owner/Repo", id)
			if got := repositoryValue[string](t, read, `SELECT display_name FROM repository_names WHERE repository_id=$1`, id); got != "Owner/Repo" {
				t.Errorf("display = %q", got)
			}
		}
	})
	t.Run("history", func(t *testing.T) {
		repositoryExec(t, db, `UPDATE repository_names SET superseded_at=verified_at WHERE repository_id=$1`, a)
		repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/repo", "owner/repo", b)
		repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/new", "Owner/New", a)
		got := repositoryValue[bool](t, read, `SELECT
			count(*) FILTER (WHERE repository_id=$1 AND display_name='Owner/Repo' AND superseded_at=first_seen)=1 AND
			count(*) FILTER (WHERE repository_id=$2 AND display_name='owner/repo' AND superseded_at IS NULL)=1 AND
			count(*) FILTER (WHERE repository_id=$1 AND display_name='Owner/New' AND superseded_at IS NULL)=1
			FROM repository_names`, a, b)
		if !got {
			t.Error("lost superseded spelling or live replacement")
		}
	})
}

func TestMigrate_0133_RepositoryBindKeepsUpdatedAt(t *testing.T) {
	t.Parallel()
	_, db, read := repositoryFixture(t)
	id, key := uuid.New(), uuid.New()
	repositoryExec(t, db, insertRepository, id, "github", "github.com", "42", "Owner/Repo")
	repositoryExec(t, db, insertRepositoryRun, key)
	repositoryExec(t, db, `INSERT INTO campaigns (id,repo,epic_ref,updated_at)
		VALUES ($1,'Owner/Repo','issue:1','2001-01-01 UTC')`, key)
	repositoryExec(t, db, `INSERT INTO repo_acl_entries (id,provider,subject,repo,permission,updated_at)
		VALUES ($1,'github','user','Owner/Repo','read','2001-01-01 UTC')`, key)
	repositoryExec(t, db, `INSERT INTO merge_candidate_queue_entries (id,run_id,repo,base_ref,state,anchored_head_sha,updated_at)
		VALUES ($1,$1,'Owner/Repo','main','held','head','2001-01-01 UTC')`, key)
	repositoryExec(t, db, `INSERT INTO merge_queue_trains (id,repo,base_ref,updated_at)
		VALUES ($1,'Owner/Repo','main','2001-01-01 UTC')`, key)

	for _, table := range []string{"runs", "campaigns", "repo_acl_entries", "merge_candidate_queue_entries", "merge_queue_trains"} {
		t.Run(table, func(t *testing.T) {
			triggers := repositoryValue[[]string](t, read, `SELECT array_agg(tgname::text ORDER BY tgname)
				FROM pg_trigger WHERE tgrelid=to_regclass($1) AND NOT tgisinternal AND octet_length(tgname)<64
				AND tgfoid IN ('fishhawk_set_updated_at()'::regprocedure,'fishhawk_keep_repo_bind_time()'::regprocedure)`, table)
			if !reflect.DeepEqual(triggers, []string{table + "_set_updated_at", "zz_repo_bind_time"}) {
				t.Errorf("trigger order on %s = %v", table, triggers)
			}
			name := pgx.Identifier{table}.Sanitize()
			before := repositoryValue[string](t, read, "SELECT (to_jsonb(r)-'repository_id')::text FROM "+name+" r WHERE id=$1", key)
			repositoryExec(t, db, "UPDATE "+name+" SET repository_id=$1 WHERE id=$2", id, key)
			if !repositoryValue[bool](t, read, `SELECT repository_id IS NOT DISTINCT FROM $1 AND updated_at='2001-01-01 UTC'
				AND to_jsonb(r)-'repository_id'=$2::jsonb FROM `+name+" r WHERE id=$3", id, before, key) {
				t.Errorf("%s bind changed clock or row, or missed ID", table)
			}
		})
	}
	for _, tc := range []struct {
		name, set, repo string
		from, to        *uuid.UUID
		arg             any
	}{
		{"mixed", "repo='Other/Repo', repository_id=$2", "Other/Repo", nil, &id, id},
		{"ordinary", "repo=$2", "Other/Repo", nil, nil, "Other/Repo"},
		{"stillNull", "repository_id=$2", "Owner/Repo", nil, nil, nil},
		{"alreadyBound", "repository_id=$2", "Owner/Repo", &id, &id, id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			repositoryExec(t, db, `INSERT INTO runs (id,repo,workflow_id,workflow_sha,trigger_source,updated_at,repository_id)
				VALUES ($1,'Owner/Repo','wf','sha','cli','2001-01-01 UTC',$2)`, runID, tc.from)
			repositoryExec(t, db, "UPDATE runs SET "+tc.set+" WHERE id=$1", runID, tc.arg)
			if !repositoryValue[bool](t, read, `SELECT updated_at>'2001-01-01 UTC' AND repo=$2 AND repository_id IS NOT DISTINCT FROM $3
				FROM runs WHERE id=$1`, runID, tc.repo, tc.to) {
				t.Errorf("%s clock stalled or changes lost", tc.name)
			}
		})
	}
}

func TestMigrateDown_RepositoryIdentityReversal(t *testing.T) {
	t.Parallel()
	url, db, read := repositoryFixture(t)
	down := func() {
		t.Helper()
		downThrough(t, url, "0133")
		if !repositoryValue[bool](t, read, `SELECT to_regclass('repositories') IS NULL AND to_regclass('repository_names') IS NULL
		AND to_regprocedure('fishhawk_keep_repo_bind_time()') IS NULL
		AND NOT EXISTS (SELECT FROM information_schema.columns WHERE table_schema='public' AND column_name='repository_id')`) {
			t.Fatal("0133 objects survived reversal")
		}
	}
	down()
	// Compare the actual pre-up constraints and triggers, including the five
	// existing setters and watch_seats_immutable, across a populated round trip.
	schema := func() []string {
		return repositoryValue[[]string](t, read, `SELECT array_agg(def ORDER BY def) FROM (
			SELECT conrelid::regclass::text || ':' || conname || ':' || pg_get_constraintdef(oid) AS def
			FROM pg_constraint WHERE connamespace='public'::regnamespace
			UNION ALL SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
		) catalog`)
	}
	before := schema()
	key, id := uuid.New(), uuid.New()
	repositoryExec(t, db, insertRepositoryRun, key)
	up := func() {
		t.Helper()
		if err := postgres.MigrateUp(url); err != nil {
			t.Fatal(err)
		}
		if !repositoryValue[bool](t, read, `SELECT repo='Owner/Repo' AND repository_id IS NULL AND updated_at='2001-01-01 UTC' FROM runs WHERE id=$1`, key) {
			t.Fatal("up lost legacy text/time or assigned a binding")
		}
	}
	up()
	repositoryExec(t, db, insertRepository, id, "github", "github.com", "42", "Owner/Repo")
	repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/repo", "Owner/Repo", id)
	repositoryExec(t, db, "UPDATE runs SET repository_id=$1 WHERE id=$2", id, key)
	down()
	if !reflect.DeepEqual(before, schema()) {
		t.Error("0132 constraints or triggers changed")
	}
	if !repositoryValue[bool](t, read, `SELECT repo='Owner/Repo' AND updated_at='2001-01-01 UTC' FROM runs WHERE id=$1`, key) {
		t.Fatal("down changed legacy row")
	}
	up()
}

const insertPlanDefectToken = `INSERT INTO mcp_tokens
	(id, run_id, token_hash, expires_at, scopes, stage_id, stage_attempt, base_sha)
	VALUES (gen_random_uuid(), $1, gen_random_uuid()::text, now() + interval '1 hour', $2, $3, $4, $5)`

const insertPlanDefectIndex = `INSERT INTO plan_defects
	(source_sequence, source_entry_hash, account_id, run_id, stage_id, stage_attempt, plan_artifact_id, base_sha)
	VALUES ($1, $2, $3, $4, $5, 'attempt', gen_random_uuid(), repeat('a',40))`

func TestPlanDefectBindingConstraint(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db, read := migrationConn(t, url), migrationConn(t, url)
	id, stage := uuid.New(), uuid.New()
	repositoryExec(t, db, insertRepositoryRun, id)
	sha := strings.Repeat("ab12", 10)
	legacy := []string{"mcp:read", "write:scope-amendments"}
	bound := []string{"mcp:read", "write:plan-defects", "write:scope-amendments"}
	const binding = "mcp_tokens_plan_defect_binding"
	const grant = "mcp_tokens_plan_defect_grant"

	// Match the grant to stage_id in every partial row. Without the binding
	// check each insert commits, even when its other predicates evaluate NULL.
	for _, tc := range []struct {
		name                 string
		scopes               []string
		stage, attempt, base any
		reject               string
	}{
		{"unbound", legacy, nil, nil, nil, ""},
		{"bound", bound, stage, " v ", sha, ""},
		{"partial/stage-only", bound, stage, nil, nil, binding},
		{"partial/attempt-only", legacy, nil, "attempt", nil, binding},
		{"partial/base-only", legacy, nil, nil, sha, binding},
		{"partial/missing-stage", legacy, nil, "attempt", sha, binding},
		{"partial/missing-attempt", bound, stage, nil, sha, binding},
		{"partial/missing-base", bound, stage, "attempt", nil, binding},
		{"zero-id", bound, uuid.Nil, "attempt", sha, binding},
		{"blank/empty", bound, stage, "", sha, binding},
		{"blank/ascii", bound, stage, " \t\n\v\f\r", sha, binding},
		{"blank/unicode", bound, stage, "\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000", sha, binding},
		{"hash/short", bound, stage, "attempt", sha[1:], binding},
		{"hash/long", bound, stage, "attempt", sha + "a", binding},
		{"hash/uppercase", bound, stage, "attempt", strings.ToUpper(sha), binding},
		{"hash/nonhex", bound, stage, "attempt", "g" + sha[1:], binding},
		{"scope/unbound-grant", bound, nil, nil, nil, grant},
		{"scope/bound-no-grant", legacy, stage, "attempt", sha, grant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := func() int {
				return repositoryValue[int](t, read, "SELECT count(*) FROM mcp_tokens WHERE run_id=$1", id)
			}
			want := count()
			_, err := db.Exec(t.Context(), insertPlanDefectToken, id, tc.scopes, tc.stage, tc.attempt, tc.base)
			if tc.reject == "" {
				if err != nil {
					t.Fatal(err)
				}
				want++
			} else {
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != tc.reject {
					t.Errorf("want 23514 %s, got %v", tc.reject, err)
				}
			}
			if got := count(); got != want {
				t.Fatalf("committed tokens = %d, want %d", got, want)
			}
		})
	}
}

func TestPlanDefectIndexTenantIsolation(t *testing.T) {
	t.Parallel()
	db := migrationConn(t, pgtest.NewURL(t))
	a, b := uuid.New(), uuid.New()
	repositoryExec(t, db, "INSERT INTO accounts (id,account_key) VALUES ($1,'owner-a'), ($2,'owner-b')", a, b)
	seed := func(seq int, account any, repo string) uuid.UUID {
		id := uuid.New()
		repositoryExec(t, db, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, account_id)
			VALUES ($1,$2,'wf','sha','cli',$3)`, id, repo, account)
		repositoryExec(t, db, insertPlanDefectIndex, seq, "hash", account, id, uuid.New())
		return id
	}
	runA := seed(1, a, "example/a")
	runB := seed(2, b, "example/a")
	local := seed(3, nil, "example/a")
	seed(4, a, "example/b")

	// FORCE matters for the owner. Undo the cluster-wide role, grants and
	// ownership change in one rollback, even when a subtest fails.
	repositoryExec(t, db, "BEGIN")
	defer repositoryExec(t, db, "ROLLBACK")
	role := pgx.Identifier{"defects_" + uuid.NewString()}.Sanitize()
	repositoryExec(t, db, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS")
	repositoryExec(t, db, "GRANT "+role+" TO CURRENT_USER")
	repositoryExec(t, db, "GRANT CREATE ON SCHEMA public TO "+role)
	repositoryExec(t, db, "ALTER TABLE plan_defects OWNER TO "+role)
	repositoryExec(t, db, "SET LOCAL ROLE "+role)
	t.Run("using", func(t *testing.T) {
		for _, tc := range []struct {
			name, account string
			want          []int64
		}{
			{"unset", "", []int64{3}},
			{"owner-a", a.String(), []int64{1, 3, 4}},
			{"owner-b", b.String(), []int64{2, 3}},
			{"empty", "", []int64{3}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.name != "unset" {
					repositoryExec(t, db, "SELECT set_config('app.account_id',$1,true)", tc.account)
				}
				got := repositoryValue[[]int64](t, db, "SELECT array_agg(source_sequence ORDER BY source_sequence) FROM plan_defects")
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("visible sequences = %v, want %v", got, tc.want)
				}
			})
		}
	})
	t.Run("check", func(t *testing.T) {
		repositoryExec(t, db, "SELECT set_config('app.account_id',$1,true)", a.String())
		for _, tc := range []struct {
			name    string
			seq     int
			account any
			run     uuid.UUID
		}{{"own", 5, a, runA}, {"local", 6, nil, local}} {
			t.Run(tc.name, func(t *testing.T) {
				tag, err := db.Exec(t.Context(), insertPlanDefectIndex, tc.seq, "hash", tc.account, tc.run, uuid.New())
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("want one permitted insert, got %v (%v)", tag, err)
				}
			})
		}
		for _, tc := range []struct {
			name, account string
			seq           int
		}{{"foreign", a.String(), 7}, {"empty", "", 8}} {
			t.Run(tc.name, func(t *testing.T) {
				repositoryExec(t, db, "SELECT set_config('app.account_id',$1,true)", tc.account)
				repositoryExec(t, db, "SAVEPOINT foreign_write")
				_, err := db.Exec(t.Context(), insertPlanDefectIndex, tc.seq, "hash", b, runB, uuid.New())
				if err != nil {
					repositoryExec(t, db, "ROLLBACK TO foreign_write")
				}
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege || !strings.Contains(pg.Message, "row-level security") {
					t.Errorf("want RLS refusal, got %v", err)
				}
			})
		}
		repositoryExec(t, db, "RESET ROLE")
		if got := repositoryValue[int](t, db, "SELECT count(*) FROM plan_defects WHERE source_sequence>=7"); got != 0 {
			t.Errorf("foreign inserts = %d, want 0", got)
		}
	})
}

func appendMigrationAudit(t *testing.T, db *pgx.Conn, id, stage uuid.UUID, category, payload string) *audit.Entry {
	t.Helper()
	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	kind := audit.ActorAgent
	entry, err := audit.AppendChainedTx(t.Context(), tx, audit.ChainAppendParams{
		RunID: id, StageID: &stage, Timestamp: time.Now(), Category: category,
		ActorKind: &kind, Payload: []byte(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return entry
}

// Compare the old schema and populated rows across 0134 in both directions.
// A5/A6: omitting either 0137 exclusion exposes the new indexes or
// constraints as a change to the populated 0133 snapshot on upgrade.
// Compute the expected downgrade independently of PostgreSQL array_remove.
func planDefectLegacySnapshot(t *testing.T, read *pgx.Conn, stripGrant bool) string {
	t.Helper()
	return repositoryValue[string](t, read, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(indexdef ORDER BY indexname) FROM pg_indexes
		 WHERE schemaname='public' AND tablename NOT IN ('plan_defects','child_pr_evidence')
		 AND NOT (tablename='account_members' AND indexname='account_members_forge_identity_key'
		     AND EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.account_members'::regclass
		         AND contype='u' AND conname='account_members_forge_identity_key'
		         AND conindid=to_regclass('public.account_members_forge_identity_key')))
		 AND NOT (tablename='receipt_expiry_progress' AND indexname='receipt_expiry_progress_pkey'
		     AND EXISTS (SELECT FROM pg_index WHERE indisprimary
		         AND indrelid=to_regclass('public.receipt_expiry_progress')
		         AND indexrelid=to_regclass('public.receipt_expiry_progress_pkey')))
		 AND NOT (tablename='receipt_cutover_observation' AND indexname='receipt_cutover_observation_pkey'
		     AND EXISTS (SELECT FROM pg_index WHERE indisprimary AND indkey='1'::int2vector
		         AND indrelid=to_regclass('public.receipt_cutover_observation')
		         AND indexrelid=to_regclass('public.receipt_cutover_observation_pkey')))
		 AND NOT (tablename='run_terminal_clocks' AND indexname='run_terminal_clocks_pkey'
		     AND EXISTS (SELECT FROM pg_index WHERE indisprimary
		         AND indrelid=to_regclass('public.run_terminal_clocks')
		         AND indexrelid=to_regclass('public.run_terminal_clocks_pkey')))
		 AND NOT (tablename='operator_action_receipts' AND indexname IN (
		     'operator_action_receipts_pkey', 'operator_action_receipts_caller_key_idx',
		     'operator_action_receipts_key_target_idx', 'operator_action_receipts_target_id_idx',
		     'operator_action_receipts_expiry_idx', 'operator_action_receipts_attempt_idx')
		     AND EXISTS (SELECT FROM pg_index WHERE indrelid=to_regclass('public.operator_action_receipts')
		         AND indexrelid=to_regclass('public.' || quote_ident(indexname))))),
		(SELECT jsonb_agg(pg_get_triggerdef(oid) ORDER BY oid) FROM pg_trigger
		 WHERE NOT tgisinternal AND tgrelid<>coalesce(to_regclass('child_pr_evidence'),0)
		 AND (tgrelid IS DISTINCT FROM to_regclass('public.receipt_cutover_observation')
		      OR tgname<>'receipt_cutover_observation_immutable'
		      OR tgfoid IS DISTINCT FROM to_regprocedure('public.fishhawk_reject_cutover_observation_change()')
		      OR tgtype<>58 OR tgenabled<>'A' OR tgnargs<>0 OR tgattr<>''::int2vector OR tgqual IS NOT NULL)
		 AND (tgrelid<>'public.stages'::regclass
		      OR tgname<>'stages_stamp_state_entered_at'
		      OR tgfoid IS DISTINCT FROM to_regprocedure('public.fishhawk_stamp_stage_state_entered_at()')
		      OR tgtype<>23 OR tgenabled<>'O' OR tgnargs<>0 OR tgattr<>''::int2vector OR tgqual IS NOT NULL)
		 AND (tgrelid<>'public.stages'::regclass
		      OR tgname<>'stages_count_execution'
		      OR tgfoid IS DISTINCT FROM to_regprocedure('public.fishhawk_count_stage_execution()')
		      OR tgtype<>19 OR tgenabled<>'O' OR tgnargs<>0 OR tgattr<>''::int2vector OR tgqual IS NOT NULL)),
		(SELECT jsonb_agg(pg_get_constraintdef(oid) ORDER BY oid) FROM pg_constraint
		 WHERE connamespace='public'::regnamespace AND conrelid<>coalesce(to_regclass('plan_defects'),0)
		 AND conrelid<>coalesce(to_regclass('child_pr_evidence'),0)
		 AND NOT (conrelid='public.account_members'::regclass AND (contype,conname) IN (
		          ('c','account_members_forge_identity_check'),('c','account_members_grant_state_check'),
		          ('u','account_members_forge_identity_key')))
		 AND NOT (conrelid='public.oauth_authorization_codes'::regclass AND contype='c'
		          AND conname='oauth_authorization_codes_grant_check')
		 AND NOT (conrelid='public.api_tokens'::regclass AND contype='c'
		          AND conname='api_tokens_forge_identity_check')
		 AND NOT (conrelid='public.sessions'::regclass AND contype='c'
		          AND conname='sessions_forge_identity_check')
		 AND (conrelid IS DISTINCT FROM to_regclass('public.receipt_expiry_progress')
		      OR (contype,conname) NOT IN (('p','receipt_expiry_progress_pkey'),
		          ('c','receipt_expiry_progress_singleton_true'),('c','receipt_expiry_progress_cursor_null')))
		 AND (conrelid IS DISTINCT FROM to_regclass('public.receipt_cutover_observation')
		      OR (contype,conname) NOT IN (
		          ('p','receipt_cutover_observation_pkey'),('c','receipt_cutover_observation_singleton'),
		          ('c','receipt_cutover_observation_service'),('c','receipt_cutover_observation_version'),
		          ('c','receipt_cutover_observation_id'),('c','receipt_cutover_observation_instant'),
		          ('c','receipt_cutover_observation_pid'),('c','receipt_cutover_observation_start'),
		          ('c','receipt_cutover_observation_inert')))
		 AND (conrelid IS DISTINCT FROM to_regclass('public.run_terminal_clocks')
		      OR (contype,conname) NOT IN (('p','run_terminal_clocks_pkey'),('f','run_terminal_clocks_run_id_fkey'),
		          ('c','run_terminal_clocks_finite'),('c','run_terminal_clocks_inert')))
		 AND (conrelid IS DISTINCT FROM to_regclass('public.operator_action_receipts')
		      OR (contype,conname) NOT IN (
		          ('p','operator_action_receipts_pkey'),
		          ('f','operator_action_receipts_caller_account_id_fkey'),
		          ('f','operator_action_receipts_target_run_id_fkey'),
		          ('f','operator_action_receipts_audit_entry_id_fkey'),
		          ('c','operator_action_receipts_inert'),
		          ('c','operator_action_receipts_id'),
		          ('c','operator_action_receipts_decided'),
		          ('c','operator_action_receipts_caller'),
		          ('c','operator_action_receipts_key'),
		          ('c','operator_action_receipts_target'),
		          ('c','operator_action_receipts_verb'),
		          ('c','operator_action_receipts_actor_kind'),
		          ('c','operator_action_receipts_actor_subject'),
		          ('c','operator_action_receipts_head'),
		          ('c','operator_action_receipts_version'),
		          ('c','operator_action_receipts_fingerprint'),
		          ('c','operator_action_receipts_audit'),
		          ('c','operator_action_receipts_sequence'),
		          ('c','operator_action_receipts_stage_id'),
		          ('c','operator_action_receipts_result_id'),
		          ('c','operator_action_receipts_attempt_id'),
		          ('c','operator_action_receipts_disposition'),
		          ('c','operator_action_receipts_queue'),
		          ('c','operator_action_receipts_stage'),
		          ('c','operator_action_receipts_state'),
		          ('c','operator_action_receipts_result'),
		          ('c','operator_action_receipts_transition'),
		          ('c','operator_action_receipts_refusal'),
		          ('c','operator_action_receipts_attempt'),
		          ('c','operator_action_receipts_outcome')))
		 AND conname NOT IN ('mcp_tokens_plan_defect_binding','mcp_tokens_plan_defect_grant')),
		(SELECT jsonb_agg(ARRAY[relname::text,relrowsecurity::text,relforcerowsecurity::text] ORDER BY relname)
		 FROM pg_class WHERE relname IN ('repositories','repository_names')),
		(SELECT count(*) FROM pg_policies WHERE tablename IN ('repositories','repository_names')),
		(SELECT to_jsonb(r) FROM repositories r), (SELECT to_jsonb(n) FROM repository_names n),
		(SELECT to_jsonb(r) FROM runs r), (SELECT to_jsonb(s)-'state_entered_at'-'execution' FROM stages s),
		(SELECT jsonb_agg(a ORDER BY sequence) FROM audit_entries a),
		(SELECT jsonb_agg((to_jsonb(m)-'stage_id'-'stage_attempt'-'base_sha') ||
		 CASE WHEN $1 THEN jsonb_build_object('scopes',to_jsonb(scopes)-'write:plan-defects')
		 ELSE '{}'::jsonb END ORDER BY id) FROM mcp_tokens m)
	)::text`, stripGrant)
}

func checkPlanDefectCatalog(t *testing.T, read *pgx.Conn, applied bool) {
	t.Helper()
	columns := repositoryValue[string](t, read, `SELECT coalesce(string_agg(column_name||' '||data_type||
		CASE is_nullable WHEN 'YES' THEN '?' ELSE '' END, ',' ORDER BY table_name,ordinal_position),'')
		FROM information_schema.columns WHERE table_schema='public' AND (table_name='plan_defects' OR
		(table_name='mcp_tokens' AND column_name IN ('stage_id','stage_attempt','base_sha')))`)
	checks := repositoryValue[int](t, read, `SELECT count(*) FROM pg_constraint WHERE conrelid='mcp_tokens'::regclass
		AND contype='c' AND convalidated AND conname IN ('mcp_tokens_plan_defect_grant','mcp_tokens_plan_defect_binding')`)
	if !applied {
		if columns != "" || checks != 0 || repositoryValue[bool](t, read, "SELECT to_regclass('plan_defects') IS NOT NULL") {
			t.Fatalf("0134 survived downgrade, columns %q, checks %d", columns, checks)
		}
		return
	}
	if checks != 2 || columns != "stage_id uuid?,stage_attempt text?,base_sha text?,"+
		"source_sequence bigint,source_entry_hash text,account_id uuid?,run_id uuid,"+
		"stage_id uuid,stage_attempt text,plan_artifact_id uuid,base_sha text" {
		t.Errorf("unexpected 0134 columns %q, checks %d", columns, checks)
	}
	if !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM pg_constraint WHERE conrelid='plan_defects'::regclass
		AND pg_get_constraintdef(oid)='PRIMARY KEY (source_sequence)')`) {
		t.Error("missing source sequence primary key")
	}
	if !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM pg_indexes WHERE schemaname='public' AND tablename='plan_defects'
		AND indexname='plan_defects_run_stage_idx' AND indexdef LIKE '% (run_id, stage_id, source_sequence)')`) {
		t.Error("missing run/stage/sequence index")
	}
	if !repositoryValue[bool](t, read, `SELECT relrowsecurity AND relforcerowsecurity AND EXISTS (
		SELECT FROM pg_policies WHERE schemaname='public' AND tablename='plan_defects'
		AND policyname='plan_defects_tenant_isolation' AND qual IS NOT NULL AND with_check IS NOT NULL)
		FROM pg_class WHERE oid='plan_defects'::regclass`) {
		t.Error("missing forced RLS or explicit tenant read/write policy")
	}
}

func TestMigrateDown_PlanDefectsReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db, read := migrationConn(t, url), migrationConn(t, url)
	checkVersion := func(want uint) {
		t.Helper()
		version, dirty, err := postgres.MigrateVersion(url)
		if err != nil || dirty || version != want {
			t.Fatalf("want clean migration %d, got %d dirty=%t err=%v", want, version, dirty, err)
		}
	}
	down := func() {
		t.Helper()
		downThrough(t, url, "0134")
		checkVersion(migrationVersion(t, "0133"))
		checkPlanDefectCatalog(t, read, false)
	}
	down()
	id, repo, stage := uuid.New(), uuid.New(), uuid.New()
	repositoryExec(t, db, insertRepository, repo, "github", "github.com", "42", "Owner/Repo")
	repositoryExec(t, db, insertRepositoryName, "github", "github.com", "owner/repo", "Owner/Repo", repo)
	repositoryExec(t, db, insertRepositoryRun, id)
	repositoryExec(t, db, "UPDATE runs SET repository_id=$1 WHERE id=$2", repo, id)
	repositoryExec(t, db, `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref)
		VALUES ($1,$2,0,'implement','agent','claude-code')`, stage, id)
	repositoryExec(t, db, `INSERT INTO mcp_tokens (id,run_id,token_hash,expires_at,scopes,last_used_at)
		VALUES (gen_random_uuid(),$1,gen_random_uuid()::text,now()+interval '1 hour','{mcp:read,write:scope-amendments}',now())`, id)
	legacyVersion := repositoryValue[string](t, read, "SELECT xmin::text FROM mcp_tokens")
	first := appendMigrationAudit(t, db, id, stage, "stage_started", `{}`)
	up := func(want string) {
		t.Helper()
		if err := postgres.MigrateUp(url); err != nil {
			t.Fatal(err)
		}
		checkVersion(highestEmbeddedMigration(t))
		checkPlanDefectCatalog(t, read, true)
		if planDefectLegacySnapshot(t, read, false) != want {
			t.Fatal("up changed 0133 catalog, repository identity, run, stage, tokens or audit chain")
		}
		if !repositoryValue[bool](t, read, `SELECT bool_and(stage_id IS NULL AND stage_attempt IS NULL AND base_sha IS NULL)
			FROM mcp_tokens`) {
			t.Fatal("up conferred a binding")
		}
		if repositoryValue[int](t, read, "SELECT count(*) FROM plan_defects") != 0 {
			t.Fatal("expected empty projection on up")
		}
	}
	before := planDefectLegacySnapshot(t, read, false)
	up(before)
	up(before)

	grants := []string{"mcp:read", "write:plan-defects", "write:scope-amendments", "write:plan-defects"}
	repositoryExec(t, db, insertPlanDefectToken, id, grants, stage, "attempt", strings.Repeat("a", 40))
	source := appendMigrationAudit(t, db, id, stage, "plan_defect", `{"report":{"assumption":"fixture"}}`)
	repositoryExec(t, db, insertPlanDefectIndex, source.Sequence, source.EntryHash, nil, id, stage)
	if !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM plan_defects p JOIN audit_entries a
		ON a.sequence=p.source_sequence AND a.entry_hash=p.source_entry_hash
		WHERE a.prev_hash=$1 AND p.run_id=$2 AND p.stage_id=$3)`, first.EntryHash, id, stage) {
		t.Fatal("projection did not reference the chained report")
	}
	for _, column := range []string{"source_sequence", "source_entry_hash", "run_id", "stage_id", "stage_attempt", "plan_artifact_id", "base_sha"} {
		t.Run("required/"+column, func(t *testing.T) {
			_, err := db.Exec(t.Context(), "UPDATE plan_defects SET "+pgx.Identifier{column}.Sanitize()+"=NULL")
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23502" || pg.ColumnName != column {
				t.Errorf("want 23502 for %s, got %v", column, err)
			}
		})
	}
	t.Run("primary-key", func(t *testing.T) {
		repositoryReject(t, db, "23505", "plan_defects_pkey", insertPlanDefectIndex, source.Sequence, "other", nil, id, uuid.New())
	})
	t.Run("foreign-key", func(t *testing.T) {
		repositoryReject(t, db, "23503", "plan_defects_run_id_fkey", insertPlanDefectIndex, 99, "hash", nil, uuid.New(), uuid.New())
	})
	t.Run("cascade", func(t *testing.T) {
		other := uuid.New()
		repositoryExec(t, db, insertRepositoryRun, other)
		repositoryExec(t, db, insertPlanDefectIndex, 100, "hash", nil, other, uuid.New())
		repositoryExec(t, db, "DELETE FROM runs WHERE id=$1", other)
		if !repositoryValue[bool](t, read, "SELECT count(*)=1 AND min(source_sequence)=$1 FROM plan_defects", source.Sequence) {
			t.Error("run deletion must remove only its own projection")
		}
	})
	want := planDefectLegacySnapshot(t, read, true)
	down()
	if repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM mcp_tokens WHERE 'write:plan-defects'=ANY(scopes))`) {
		t.Fatal("reporting grant survived down")
	}
	if !repositoryValue[bool](t, read, "SELECT EXISTS (SELECT FROM mcp_tokens WHERE xmin::text=$1)", legacyVersion) {
		t.Error("down rewrote the legacy token")
	}
	if planDefectLegacySnapshot(t, read, false) != want {
		t.Fatal("down changed 0133 catalog, repository identity, run, stage, ordinary grants, token fields or audit chain")
	}
	up(want)
}

// Use real chain appends throughout. In particular a second stage may have
// identical payload bytes, and two reports can share a head and fitted prefix.
type childPRFixture struct {
	run, stage uuid.UUID
}

func newChildPRFixture(t *testing.T, db *pgx.Conn, account *uuid.UUID) childPRFixture {
	t.Helper()
	f := childPRFixture{run: uuid.New(), stage: uuid.New()}
	parent := uuid.New()
	repositoryExec(t, db, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,account_id,decomposed_from,slice_index)
		VALUES ($1,'example/demo','wf','sha','cli',$3,NULL,NULL), ($2,'example/demo','wf','sha','cli',$3,$1,0)`, parent, f.run, account)
	repositoryExec(t, db, `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref)
		VALUES ($1,$2,0,'implement','agent','claude-code')`, f.stage, f.run)
	return f
}

func childPRDigest(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func (f childPRFixture) source(t *testing.T, db *pgx.Conn, category string) *audit.Entry {
	t.Helper()
	payload := `{"head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"example","pr_body":"same prefix"}`
	switch category {
	case "trace_uploaded":
		payload = fmt.Sprintf(`{"variant":"redacted","content_hash":"%x"}`, childPRDigest("bundle"))
	case "push_resume_checkpoint":
		payload = `{"resume_kind":"push","push_checkpoint":` + payload + `}`
	}
	return appendMigrationAudit(t, db, f.run, f.stage, category, payload)
}

func childPRParams(e *audit.Entry, role, attempt string, parent *auditdb.ChildPrEvidence) auditdb.InsertChildPREvidenceParams {
	p := auditdb.InsertChildPREvidenceParams{
		EntryID: e.ID, EntryHash: e.EntryHash, RunID: *e.RunID, StageID: *e.StageID, Role: role, Attempt: attempt,
		BundleSha256: childPRDigest("bundle"), BodySha256: childPRDigest("same prefix: tail one"),
	}
	if parent != nil {
		p.ParentID, p.ParentRole = &parent.ID, parent.Role
	}
	return p
}

func childPRLookup(e auditdb.ChildPrEvidence) auditdb.GetChildPREvidenceParams {
	return auditdb.GetChildPREvidenceParams{EntryID: e.EntryID, EntryHash: e.EntryHash, RunID: e.RunID, StageID: e.StageID, Role: e.Role, Attempt: e.Attempt}
}

func TestChildPREvidenceBindings(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db, read := migrationConn(t, url), migrationConn(t, url)
	q, reader := auditdb.New(db), auditdb.New(read)
	a, b := uuid.New(), uuid.New()
	repositoryExec(t, db, "INSERT INTO accounts (id,account_key) VALUES ($1,'owner-a'), ($2,'owner-b')", a, b)
	f, other := newChildPRFixture(t, db, &a), newChildPRFixture(t, db, &b)
	count := func() int { return repositoryValue[int](t, read, "SELECT count(*) FROM child_pr_evidence") }
	check := func(t *testing.T, e auditdb.ChildPrEvidence, err error) auditdb.ChildPrEvidence {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got, err := reader.GetChildPREvidence(t.Context(), childPRLookup(e))
		if err != nil || !reflect.DeepEqual(auditdb.ChildPrEvidence(got), e) {
			t.Fatalf("exact committed binding missing or changed: %v", err)
		}
		return e
	}
	insert := func(t *testing.T, p auditdb.InsertChildPREvidenceParams) auditdb.ChildPrEvidence {
		t.Helper()
		e, err := q.InsertChildPREvidence(t.Context(), p)
		return check(t, e, err)
	}
	upload := insert(t, childPRParams(f.source(t, db, "trace_uploaded"), "upload", "A", nil))
	if upload.AccountID == nil || *upload.AccountID != a || upload.ParentID != nil {
		t.Fatal("wrong upload ownership or parent")
	}
	cp := insert(t, childPRParams(f.source(t, db, "push_resume_checkpoint"), "checkpoint", "A", &upload))
	serve := func(cp auditdb.ChildPrEvidence, attempt string) auditdb.ServeChildPRCheckpointParams {
		return auditdb.ServeChildPRCheckpointParams{EntryID: cp.EntryID, EntryHash: cp.EntryHash, RunID: cp.RunID, StageID: cp.StageID, Attempt: attempt}
	}
	mustServe := func(t *testing.T, cp auditdb.ChildPrEvidence, attempt string) auditdb.ChildPrEvidence {
		t.Helper()
		e, err := q.ServeChildPRCheckpoint(t.Context(), serve(cp, attempt))
		return check(t, e, err)
	}
	t.Run("chain", func(t *testing.T) {
		s := mustServe(t, cp, "B")
		rearm := insert(t, childPRParams(f.source(t, db, "push_resume_checkpoint"), "checkpoint", "B", &s))
		s2 := mustServe(t, rearm, "C")
		push := insert(t, childPRParams(f.source(t, db, "child_pushed"), "pushed", "C", &s2))
		parent := upload
		for _, e := range []auditdb.ChildPrEvidence{cp, s, rearm, s2, push} {
			if e.ParentID == nil || *e.ParentID != parent.ID || e.UploadEntryID == nil || *e.UploadEntryID != upload.EntryID ||
				e.UploadAttempt == nil || *e.UploadAttempt != "A" || !reflect.DeepEqual(e.BundleSha256, childPRDigest("bundle")) ||
				!reflect.DeepEqual(e.BodySha256, childPRDigest("same prefix: tail one")) {
				t.Fatalf("lost original upload or exact parent on %s", e.Role)
			}
			parent = e
		}
		if push.Attempt != "C" || s.EntryID != cp.EntryID || s2.EntryID != rearm.EntryID {
			t.Fatal("wrong dispatch association")
		}
	})
	t.Run("unconfirmed", func(t *testing.T) {
		p := childPRParams(f.source(t, db, "push_resume_checkpoint"), "checkpoint", "A", nil)
		p.BundleSha256, p.BodySha256 = nil, nil
		before := count()
		unlinked, err := q.InsertChildPREvidence(t.Context(), p)
		if count() != before+1 {
			t.Fatalf("unconfirmed checkpoint not recorded: %v", err)
		}
		s := mustServe(t, check(t, unlinked, err), "D")
		if s.UploadEntryID != nil || s.BundleSha256 != nil || s.BodySha256 != nil {
			t.Fatal("inferred a copy from a checkpoint")
		}
	})
	// The candidate is always a fresh entry. Without the indicated filter the
	// INSERT commits, rather than hitting an unrelated uniqueness constraint.
	reject := func(t *testing.T, before int, err error) {
		t.Helper()
		if n := count() - before; n != 0 {
			t.Fatalf("unexpected committed bindings = %d", n)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("want no matching source, got %v", err)
		}
	}
	t.Run("insert", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			change func(*auditdb.InsertChildPREvidenceParams)
		}{
			{"entry", func(p *auditdb.InsertChildPREvidenceParams) { p.EntryID = upload.EntryID }},
			{"hash", func(p *auditdb.InsertChildPREvidenceParams) { p.EntryHash = upload.EntryHash }},
			{"child", func(p *auditdb.InsertChildPREvidenceParams) { p.RunID = other.run }},
			{"stage", func(p *auditdb.InsertChildPREvidenceParams) { p.StageID = other.stage }},
			{"category", func(p *auditdb.InsertChildPREvidenceParams) { p.Role = "checkpoint" }},
			{"origin", func(p *auditdb.InsertChildPREvidenceParams) { p.Attempt = "B" }},
			{"parent-role", func(p *auditdb.InsertChildPREvidenceParams) { p.ParentRole = "served" }},
			{"unserved", func(p *auditdb.InsertChildPREvidenceParams) { p.ParentID, p.ParentRole = &cp.ID, "checkpoint" }},
			{"parent", func(p *auditdb.InsertChildPREvidenceParams) { p.ParentID = &cp.ID }},
			{"bundle", func(p *auditdb.InsertChildPREvidenceParams) { p.BundleSha256 = childPRDigest("replacement") }},
			{"body", func(p *auditdb.InsertChildPREvidenceParams) { p.BodySha256 = childPRDigest("same prefix: tail two") }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := childPRParams(f.source(t, db, "child_pushed"), "pushed", "A", &upload)
				tc.change(&p)
				before := count()
				_, err := q.InsertChildPREvidence(t.Context(), p)
				reject(t, before, err)
			})
		}
	})
	t.Run("serve", func(t *testing.T) {
		push := insert(t, childPRParams(f.source(t, db, "child_pushed"), "pushed", "A", &upload))
		for _, tc := range []struct {
			name   string
			change func(*auditdb.ServeChildPRCheckpointParams)
		}{
			{"entry", func(p *auditdb.ServeChildPRCheckpointParams) { p.EntryID = upload.EntryID }},
			{"hash", func(p *auditdb.ServeChildPRCheckpointParams) { p.EntryHash = upload.EntryHash }},
			{"child", func(p *auditdb.ServeChildPRCheckpointParams) { p.RunID = other.run }},
			{"stage", func(p *auditdb.ServeChildPRCheckpointParams) { p.StageID = other.stage }},
			{"category", func(p *auditdb.ServeChildPRCheckpointParams) {
				// Use a fully linked push. An upload would hit the comparison constraint.
				*p = serve(push, "E")
			}},
			{"same-attempt", func(p *auditdb.ServeChildPRCheckpointParams) { p.Attempt = "A" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := serve(cp, "E")
				tc.change(&p)
				before := count()
				_, err := q.ServeChildPRCheckpoint(t.Context(), p)
				reject(t, before, err)
			})
		}
	})
	t.Run("lookup", func(t *testing.T) {
		s := mustServe(t, cp, "F")
		next := childPRParams(f.source(t, db, "trace_uploaded"), "upload", "G", nil)
		next.BodySha256 = childPRDigest("same prefix: tail two")
		newUpload := insert(t, next)
		nextCP := childPRParams(f.source(t, db, "push_resume_checkpoint"), "checkpoint", "G", &newUpload)
		nextCP.BodySha256 = next.BodySha256
		replacement := insert(t, nextCP)
		for _, tc := range []struct {
			name   string
			change func(*auditdb.GetChildPREvidenceParams)
		}{
			{"entry", func(p *auditdb.GetChildPREvidenceParams) { p.EntryID = replacement.EntryID }},
			{"hash", func(p *auditdb.GetChildPREvidenceParams) { p.EntryHash = upload.EntryHash }},
			{"child", func(p *auditdb.GetChildPREvidenceParams) { p.RunID = other.run }},
			{"stage", func(p *auditdb.GetChildPREvidenceParams) { p.StageID = other.stage }},
			{"role", func(p *auditdb.GetChildPREvidenceParams) { p.Role = "pushed" }},
			{"consumer", func(p *auditdb.GetChildPREvidenceParams) { p.Attempt = "G" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := childPRLookup(s)
				tc.change(&p)
				if _, err := reader.GetChildPREvidence(t.Context(), p); !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("unexpected private read: %v", err)
				}
			})
		}
	})
	t.Run("source", func(t *testing.T) {
		for _, name := range []string{"ordinary", "plan", "foreign-stage", "audit-run", "audit-stage", "account", "raw", "content", "unrelated", "foreign-parent", "second-stage"} {
			t.Run(name, func(t *testing.T) {
				x := newChildPRFixture(t, db, &a)
				e := x.source(t, db, "trace_uploaded")
				p := childPRParams(e, "upload", "A", nil)
				switch name {
				case "ordinary":
					repositoryExec(t, db, "UPDATE runs SET decomposed_from=NULL WHERE id=$1", x.run)
				case "plan":
					repositoryExec(t, db, "UPDATE stages SET stage_type='plan' WHERE id=$1", x.stage)
				case "foreign-stage":
					// The audit FKs separately admit an existing stage of another run.
					x.stage = other.stage
					p = childPRParams(x.source(t, db, "trace_uploaded"), "upload", "A", nil)
				case "audit-run":
					x.stage = f.stage
					p = childPRParams(x.source(t, db, "trace_uploaded"), "upload", "A", nil)
					p.RunID = f.run
				case "audit-stage":
					p.StageID = uuid.New()
					repositoryExec(t, db, `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref)
						VALUES ($1,$2,1,'implement','agent','claude-code')`, p.StageID, x.run)
				case "account":
					repositoryExec(t, db, "UPDATE runs SET account_id=$1 WHERE id=$2", b, x.run)
				case "raw":
					raw := fmt.Sprintf(`{"variant":"raw","content_hash":"%x"}`, p.BundleSha256)
					p = childPRParams(appendMigrationAudit(t, db, x.run, x.stage, "trace_uploaded", raw), "upload", "A", nil)
				case "unrelated":
					p = childPRParams(x.source(t, db, "stage_started"), "pushed", "A", nil)
					p.BundleSha256, p.BodySha256 = nil, nil
				case "content":
					p.BundleSha256 = childPRDigest("other bundle")
				case "foreign-parent":
					p = childPRParams(other.source(t, db, "child_pushed"), "pushed", "A", &upload)
				case "second-stage":
					x = f
					x.stage = uuid.New()
					repositoryExec(t, db, `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref)
						VALUES ($1,$2,1,'implement','agent','claude-code')`, x.stage, x.run)
					p = childPRParams(x.source(t, db, "child_pushed"), "pushed", "A", &upload)
				}
				before := count()
				_, err := q.InsertChildPREvidence(t.Context(), p)
				reject(t, before, err)
			})
		}
	})

	// Seed inconsistent metadata directly. Match every supplied coordinate
	// to that metadata, so only rejoining the chain can reject it.
	t.Run("anchor", func(t *testing.T) {
		for _, name := range []string{"entry", "hash", "child", "stage", "account", "category"} {
			t.Run(name, func(t *testing.T) {
				e := childPRRow(f.source(t, db, "child_pushed"), "pushed", "A")
				switch name {
				case "entry":
					e.EntryID = f.source(t, db, "child_pushed").ID
				case "hash":
					e.EntryHash = upload.EntryHash
				case "child":
					e.RunID = other.run
				case "stage":
					e.StageID = other.stage
				case "account":
					e.AccountID = &b
				case "category":
					e.Role = "checkpoint"
				}
				repositoryExec(t, db, insertChildPRRow, childPRValues(e)...)
				if _, err := reader.GetChildPREvidence(t.Context(), childPRLookup(e)); !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("unexpected private read: %v", err)
				}
			})
		}
	})
}

const insertChildPRRow = `INSERT INTO child_pr_evidence
	(id,entry_id,entry_hash,run_id,stage_id,account_id,role,attempt,parent_id,upload_entry_id,upload_attempt,bundle_sha256,body_sha256)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`

func childPRRow(e *audit.Entry, role, attempt string) auditdb.ChildPrEvidence {
	return auditdb.ChildPrEvidence{ID: uuid.New(), EntryID: e.ID, EntryHash: e.EntryHash, RunID: *e.RunID, StageID: *e.StageID, AccountID: e.AccountID, Role: role, Attempt: attempt}
}

func childPRValues(e auditdb.ChildPrEvidence) []any {
	return []any{e.ID, e.EntryID, e.EntryHash, e.RunID, e.StageID, e.AccountID, e.Role, e.Attempt, e.ParentID, e.UploadEntryID, e.UploadAttempt, e.BundleSha256, e.BodySha256}
}

func TestChildPREvidenceConstraints(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db, read := migrationConn(t, url), migrationConn(t, url)
	f := newChildPRFixture(t, db, nil)
	up := childPRRow(f.source(t, db, "trace_uploaded"), "upload", "A")
	up.BundleSha256, up.BodySha256 = childPRDigest("bundle"), childPRDigest("same prefix: tail one")
	repositoryExec(t, db, insertChildPRRow, childPRValues(up)...)
	linked := func(role string) auditdb.ChildPrEvidence {
		t.Helper()
		category := "child_pushed"
		if role == "checkpoint" {
			category = "push_resume_checkpoint"
		}
		e := childPRRow(f.source(t, db, category), role, "A")
		e.UploadEntryID, e.UploadAttempt, e.ParentID = &up.EntryID, &up.Attempt, &up.ID
		e.BundleSha256, e.BodySha256 = up.BundleSha256, up.BodySha256
		return e
	}
	served := func() auditdb.ChildPrEvidence {
		t.Helper()
		e := linked("checkpoint")
		repositoryExec(t, db, insertChildPRRow, childPRValues(e)...)
		parent := e.ID
		e.ID, e.Role, e.Attempt, e.ParentID = uuid.New(), "served", "B", &parent
		return e
	}
	first := served()
	repositoryExec(t, db, insertChildPRRow, childPRValues(first)...)
	snapshot := func() string {
		return repositoryValue[string](t, read, "SELECT jsonb_agg(e ORDER BY id)::text FROM child_pr_evidence e")
	}
	// Each rejected insert must leave the previously committed rows intact,
	// including the selected checkpoint and both original digests.
	for _, tc := range []struct {
		name, constraint string
		change           func(*auditdb.ChildPrEvidence)
	}{
		{"no-body", "hash_pair", func(e *auditdb.ChildPrEvidence) { e.BodySha256 = nil }},
		{"no-bundle", "hash_pair", func(e *auditdb.ChildPrEvidence) {
			e.BundleSha256 = nil
			e.UploadEntryID = nil
			e.UploadAttempt = nil
			e.ParentID = nil
		}},
		{"short-body", "body_size", func(e *auditdb.ChildPrEvidence) { e.BodySha256 = make([]byte, 31) }},
		{"long-body", "body_size", func(e *auditdb.ChildPrEvidence) { e.BodySha256 = make([]byte, 33) }},
		{"short-bundle", "bundle_size", func(e *auditdb.ChildPrEvidence) { e.BundleSha256 = make([]byte, 31) }},
		{"long-bundle", "bundle_size", func(e *auditdb.ChildPrEvidence) { e.BundleSha256 = make([]byte, 33) }},
		{"blank", "attempt", func(e *auditdb.ChildPrEvidence) { e.Attempt = " \t\n\u00a0" }},
		{"blank-origin", "upload_attempt", func(e *auditdb.ChildPrEvidence) { blank := ""; e.UploadAttempt = &blank }},
		{"no-origin-attempt", "origin", func(e *auditdb.ChildPrEvidence) { e.UploadAttempt = nil }},
		{"no-origin-entry", "origin", func(e *auditdb.ChildPrEvidence) {
			e.UploadEntryID = nil
			e.BundleSha256 = nil
			e.BodySha256 = nil
			e.ParentID = nil
		}},
		{"no-pair", "comparison", func(e *auditdb.ChildPrEvidence) { e.BundleSha256 = nil; e.BodySha256 = nil }},
		{"no-origin", "comparison", func(e *auditdb.ChildPrEvidence) { e.UploadAttempt = nil; e.UploadEntryID = nil; e.ParentID = nil }},
		{"role", "role", func(e *auditdb.ChildPrEvidence) { e.Role = "other" }},
		{"missing-parent", "role", func(e *auditdb.ChildPrEvidence) { e.ParentID = nil }},
		{"orphan-parent", "role", func(e *auditdb.ChildPrEvidence) {
			e.UploadEntryID = nil
			e.UploadAttempt = nil
			e.BundleSha256 = nil
			e.BodySha256 = nil
		}},
		{"served-parent", "role", func(e *auditdb.ChildPrEvidence) { *e = served(); e.Attempt = "C"; e.ParentID = nil }},
		{"upload-parent", "role", func(e *auditdb.ChildPrEvidence) { e.Role = "upload"; e.UploadEntryID = nil; e.UploadAttempt = nil }},
		{"upload-origin", "role", func(e *auditdb.ChildPrEvidence) { e.Role = "upload"; e.ParentID = nil }},
		{"upload-pair", "role", func(e *auditdb.ChildPrEvidence) { *e = childPRRow(f.source(t, db, "trace_uploaded"), "upload", "A") }},
		{"source", "evidence_entry_id_fkey", func(e *auditdb.ChildPrEvidence) { e.EntryID = uuid.New() }},
		{"parent", "evidence_parent_id_fkey", func(e *auditdb.ChildPrEvidence) { id := uuid.New(); e.ParentID = &id }},
		{"upload", "evidence_upload_entry_id_fkey", func(e *auditdb.ChildPrEvidence) { id := uuid.New(); e.UploadEntryID = &id }},
		{"duplicate", "entry", func(e *auditdb.ChildPrEvidence) {
			*e = up
			e.ID = uuid.New()
			e.Attempt = "C"
			e.BodySha256 = childPRDigest("same prefix: tail two")
		}},
		{"dispatch", "dispatch", func(e *auditdb.ChildPrEvidence) { *e = served() }},
		{"id", "evidence_pkey", func(e *auditdb.ChildPrEvidence) { e.ID = first.ID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := linked("pushed")
			tc.change(&e)
			before := snapshot()
			_, err := db.Exec(t.Context(), insertChildPRRow, childPRValues(e)...)
			if snapshot() != before {
				t.Fatal("invalid association committed")
			}
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.ConstraintName != "child_pr_"+tc.constraint {
				t.Fatalf("want child_pr_%s, got %v", tc.constraint, err)
			}
		})
	}
	// Positions match the direct insert above. account_id is nullable.
	for _, field := range []struct {
		col   string
		index int
	}{
		{"entry_id", 1}, {"entry_hash", 2}, {"run_id", 3}, {"stage_id", 4}, {"role", 6}, {"attempt", 7},
	} {
		col := field.col
		t.Run("required-"+col, func(t *testing.T) {
			e := childPRRow(f.source(t, db, "child_pushed"), "pushed", "A")
			values := childPRValues(e)
			values[field.index] = nil
			before := snapshot()
			_, err := db.Exec(t.Context(), insertChildPRRow, values...)
			if snapshot() != before {
				t.Fatal("null coordinate committed")
			}
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23502" || pg.ColumnName != col {
				t.Fatalf("want missing %s, got %v", col, err)
			}
		})
	}
	for _, tc := range []struct{ name, query string }{
		{"update", "UPDATE child_pr_evidence SET attempt='C' WHERE id=$1"},
		{"delete", "DELETE FROM child_pr_evidence WHERE id=$1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot()
			_, err := db.Exec(t.Context(), tc.query, first.ID)
			if snapshot() != before {
				t.Fatal("immutable evidence changed")
			}
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Message != "child_pr_evidence is append-only" {
				t.Fatalf("want immutable refusal, got %v", err)
			}
		})
	}
}

func TestChildPREvidenceTenantIsolation(t *testing.T) {
	t.Parallel()
	db := migrationConn(t, pgtest.NewURL(t))
	a, b := uuid.New(), uuid.New()
	repositoryExec(t, db, "INSERT INTO accounts (id,account_key) VALUES ($1,'owner-a'), ($2,'owner-b')", a, b)
	own, other, local := newChildPRFixture(t, db, &a), newChildPRFixture(t, db, &b), newChildPRFixture(t, db, nil)
	seed := func(f childPRFixture) auditdb.ChildPrEvidence {
		t.Helper()
		return childPRRow(f.source(t, db, "child_pushed"), "pushed", "A")
	}
	for _, f := range []childPRFixture{own, other, local} {
		repositoryExec(t, db, insertChildPRRow, childPRValues(seed(f))...)
	}
	writes := []struct {
		name, tenant string
		row          auditdb.ChildPrEvidence
		allow        bool
	}{
		{"own", a.String(), seed(own), true},
		{"other", b.String(), seed(other), true},
		{"local", a.String(), seed(local), true},
		{"unset-local", "", seed(local), true},
		{"foreign", a.String(), seed(other), false},
		{"unset", "", seed(own), false},
	}
	// Roll back cluster-wide objects and ownership even on a failed assertion.
	repositoryExec(t, db, "BEGIN")
	defer repositoryExec(t, db, "ROLLBACK")
	role := pgx.Identifier{"child_pr_" + uuid.NewString()}.Sanitize()
	repositoryExec(t, db, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS")
	repositoryExec(t, db, "GRANT "+role+" TO CURRENT_USER")
	repositoryExec(t, db, "GRANT CREATE ON SCHEMA public TO "+role)
	repositoryExec(t, db, "GRANT SELECT ON child_pr_sources,child_pr_bindings,runs,stages,audit_entries TO "+role)
	repositoryExec(t, db, "SET LOCAL ROLE "+role)
	t.Run("invoker", func(t *testing.T) {
		repositoryExec(t, db, "SAVEPOINT private_read")
		var n int
		err := db.QueryRow(t.Context(), "SELECT count(*) FROM child_pr_bindings").Scan(&n)
		repositoryExec(t, db, "ROLLBACK TO private_read")
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege || !strings.Contains(pg.Message, "child_pr_evidence") {
			t.Fatalf("unprivileged view read returned %d rows, err=%v", n, err)
		}
	})
	repositoryExec(t, db, "RESET ROLE")
	repositoryExec(t, db, "ALTER TABLE child_pr_evidence OWNER TO "+role)
	repositoryExec(t, db, "SET LOCAL ROLE "+role)
	for _, tc := range []struct {
		name, tenant string
		want         []uuid.UUID
	}{
		{"unset", "", []uuid.UUID{local.run}},
		{"owner-a", a.String(), []uuid.UUID{own.run, local.run}},
		{"owner-b", b.String(), []uuid.UUID{other.run, local.run}},
		{"empty", "", []uuid.UUID{local.run}},
	} {
		t.Run("using/"+tc.name, func(t *testing.T) {
			if tc.name != "unset" {
				repositoryExec(t, db, "SELECT set_config('app.account_id',$1,true)", tc.tenant)
			}
			for _, table := range []string{"child_pr_evidence", "child_pr_sources", "child_pr_bindings"} {
				if !repositoryValue[bool](t, db, "SELECT count(DISTINCT run_id)=cardinality($1::uuid[]) AND bool_and(run_id=ANY($1)) FROM "+table, tc.want) {
					t.Errorf("wrong visible tenants in %s", table)
				}
			}
		})
	}
	for _, tc := range writes {
		t.Run("check/"+tc.name, func(t *testing.T) {
			repositoryExec(t, db, "SELECT set_config('app.account_id',$1,true)", tc.tenant)
			repositoryExec(t, db, "SAVEPOINT tenant_write")
			_, err := db.Exec(t.Context(), insertChildPRRow, childPRValues(tc.row)...)
			if err != nil {
				repositoryExec(t, db, "ROLLBACK TO tenant_write")
			}
			repositoryExec(t, db, "RESET ROLE")
			defer repositoryExec(t, db, "SET LOCAL ROLE "+role)
			if got := repositoryValue[bool](t, db, "SELECT EXISTS (SELECT FROM child_pr_evidence WHERE id=$1)", tc.row.ID); got != tc.allow {
				t.Fatalf("persisted insert = %t, want %t", got, tc.allow)
			}
			if !tc.allow {
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != pgInsufficientPrivilege || !strings.Contains(pg.Message, "row-level security") {
					t.Fatalf("want RLS refusal, got %v", err)
				}
			}
		})
	}
	t.Run("catalog", func(t *testing.T) {
		if !repositoryValue[bool](t, db, `SELECT relrowsecurity AND relforcerowsecurity AND pg_get_userbyid(relowner)=current_user AND EXISTS (
			SELECT FROM pg_policies WHERE schemaname='public' AND tablename='child_pr_evidence'
			AND policyname='child_pr_tenant_isolation' AND qual IS NOT NULL AND with_check IS NOT NULL)
			FROM pg_class WHERE oid='child_pr_evidence'::regclass`) {
			t.Fatal("missing owner-enforced tenant policy")
		}
	})
}

func TestMigrateDown_ChildPREvidenceReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db, read := migrationConn(t, url), migrationConn(t, url)
	f := newChildPRFixture(t, db, nil)
	repositoryExec(t, db, insertPlanDefectToken, f.run, []string{"write:plan-defects"}, f.stage, "attempt", strings.Repeat("a", 40))
	report := appendMigrationAudit(t, db, f.run, f.stage, "plan_defect", `{"report":{"assumption":"fixture"}}`)
	repositoryExec(t, db, insertPlanDefectIndex, report.Sequence, report.EntryHash, nil, f.run, f.stage)
	upload := f.source(t, db, "trace_uploaded")
	original, err := auditdb.New(db).InsertChildPREvidence(t.Context(), childPRParams(upload, "upload", "A", nil))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		return repositoryValue[string](t, read, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(a ORDER BY sequence) FROM audit_entries a),
			(SELECT to_jsonb(p) FROM plan_defects p),
			(SELECT to_jsonb(m) FROM mcp_tokens m))::text`)
	}
	before := snapshot()
	check := func() {
		t.Helper()
		checkPlanDefectCatalog(t, read, true)
		if snapshot() != before || !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM plan_defects p
			JOIN audit_entries a ON a.sequence=p.source_sequence AND a.entry_hash=p.source_entry_hash
			JOIN audit_entries next ON next.prev_hash=a.entry_hash
			JOIN mcp_tokens m ON m.run_id=p.run_id AND m.stage_id=p.stage_id AND m.stage_attempt=p.stage_attempt
			WHERE next.id=$1 AND next.entry_hash=$2)`, upload.ID, upload.EntryHash) {
			t.Fatal("0134 token, report or chain changed")
		}
	}
	downThrough(t, url, "0135")
	if !repositoryValue[bool](t, read, `SELECT to_regclass('child_pr_evidence') IS NULL AND
		to_regclass('child_pr_sources') IS NULL AND to_regclass('child_pr_bindings') IS NULL AND
		to_regprocedure('fishhawk_child_pr_immutable()') IS NULL`) {
		t.Fatal("0135 objects survived downgrade")
	}
	check()
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := auditdb.New(read).GetChildPREvidence(t.Context(), childPRLookup(original)); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("old proof after reapply: %v", err)
	}
	if repositoryValue[int](t, read, "SELECT count(*) FROM child_pr_evidence") != 0 {
		t.Fatal("unexpected backfill")
	}
}

// A private tip clone avoids installing the prefix per case. Both setup cost
// and failure modes depend on every down migration above the requested version.
func progressFixtureURL(t *testing.T, version uint) string {
	t.Helper()
	url := pgtest.NewURL(t)
	step := fmt.Sprintf("%04d", version+1)
	t.Logf("fixture rewind to %04d through %s", version, step)
	downThrough(t, url, step)
	return url
}

// Keep the journal rows separate. SetVersion truncates the journal, so compare
// logical relation properties and identities, not storage files or statistics.
// Only the reversal's 136 side omits the separately checked additions.
func receiptCatalog(t *testing.T, db *pgx.Conn, omitProgress bool) string {
	t.Helper()
	return repositoryValue[string](t, db, `WITH rels AS (
		SELECT * FROM pg_class WHERE relnamespace='public'::regnamespace
		AND NOT ($1 AND relname IN ('receipt_expiry_progress','receipt_expiry_progress_pkey'))
	)
	SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(oid,relname,relkind,relowner,relacl,relam,relpersistence,
			relrowsecurity,relforcerowsecurity,reloptions) ORDER BY oid) FROM rels),
		(SELECT jsonb_agg(t ORDER BY oid) FROM pg_type t WHERE typnamespace='public'::regnamespace
			AND NOT ($1 AND typname IN ('receipt_expiry_progress','_receipt_expiry_progress'))),
		(SELECT jsonb_agg(a ORDER BY attrelid,attnum) FROM pg_attribute a WHERE attrelid IN (SELECT oid FROM rels)),
		(SELECT jsonb_agg(d ORDER BY oid) FROM pg_attrdef d WHERE adrelid IN (SELECT oid FROM rels)),
		(SELECT jsonb_agg(i ORDER BY indexrelid) FROM pg_index i WHERE indexrelid IN (SELECT oid FROM rels)),
		(SELECT jsonb_agg(c ORDER BY oid) FROM pg_constraint c WHERE connamespace='public'::regnamespace
			AND NOT ($1 AND conrelid IS NOT DISTINCT FROM to_regclass('public.receipt_expiry_progress'))),
		(SELECT jsonb_agg(v ORDER BY viewname) FROM pg_views v WHERE schemaname='public'),
		(SELECT jsonb_agg(p ORDER BY oid) FROM pg_proc p WHERE pronamespace='public'::regnamespace),
		(SELECT jsonb_agg(t ORDER BY t.oid) FROM pg_trigger t JOIN pg_class r ON r.oid=t.tgrelid
			WHERE r.relnamespace='public'::regnamespace),
		(SELECT jsonb_agg(p ORDER BY p.oid) FROM pg_policy p JOIN pg_class r ON r.oid=p.polrelid
			WHERE r.relnamespace='public'::regnamespace)
	)::text`, omitProgress)
}

func receiptLegacyRows(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	return repositoryValue[string](t, db, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(xmin,r) ORDER BY id) FROM runs r),
		(SELECT jsonb_agg(jsonb_build_array(xmin,s) ORDER BY id) FROM stages s),
		(SELECT jsonb_agg(jsonb_build_array(xmin,m) ORDER BY id) FROM mcp_tokens m),
		(SELECT jsonb_agg(jsonb_build_array(xmin,a) ORDER BY sequence) FROM audit_entries a),
		(SELECT jsonb_agg(jsonb_build_array(xmin,p) ORDER BY source_sequence) FROM plan_defects p),
		(SELECT jsonb_agg(jsonb_build_array(xmin,e) ORDER BY id) FROM child_pr_evidence e)
	)::text`)
}

func receiptJournal(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	return repositoryValue[string](t, db, `SELECT coalesce(string_agg(version||'/'||dirty, ',' ORDER BY version,dirty),'')
		FROM public.schema_migrations`)
}

func checkReceiptVersion(t *testing.T, url string, db *pgx.Conn, version uint, dirty bool) {
	t.Helper()
	rows := receiptJournal(t, db)
	got, marked, err := postgres.MigrateVersion(url)
	if rows != fmt.Sprintf("%d/%t", version, dirty) || got != version || marked != dirty || err != nil {
		t.Fatalf("journal %q, MigrateVersion %d/%t err=%v, want %d/%t", rows, got, marked, err, version, dirty)
	}
}

// Read all committed rows before inspecting definitions or attempting down.
func receiptSeed(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	var count int
	var xmin string
	err := db.QueryRow(t.Context(), `SELECT count(*), coalesce(string_agg(xmin::text, ',')
		FILTER (WHERE singleton IS TRUE AND cursor_id IS NULL),'') FROM public.receipt_expiry_progress`).Scan(&count, &xmin)
	if err != nil || count != 1 || xmin == "" {
		t.Fatalf("progress rows=%d TRUE/NULL xmin=%q err=%v, want one seed", count, xmin, err)
	}
	return xmin
}

func checkReceiptAdditions(t *testing.T, db *pgx.Conn) {
	t.Helper()
	if !repositoryValue[bool](t, db, `SELECT c.relkind='r' AND c.relpersistence='p' AND am.amname='heap'
		AND c.relrowsecurity AND NOT c.relforcerowsecurity AND c.relowner=current_user::regrole
		AND t.oid='public.receipt_expiry_progress'::regtype AND t.typrelid=c.oid
		AND t.typarray='public._receipt_expiry_progress'::regtype
		FROM pg_class c JOIN pg_am am ON am.oid=c.relam JOIN pg_type t ON t.oid=c.reltype
		WHERE c.oid='public.receipt_expiry_progress'::regclass`) {
		t.Fatal("wrong progress heap, owner, RLS or composite/array types")
	}
	if !repositoryValue[bool](t, db, `SELECT array_agg(attname||':'||atttypid::regtype||':'||attnotnull ORDER BY attnum)
		= ARRAY['singleton:boolean:true','cursor_id:uuid:false'] AND NOT bool_or(atthasdef)
		FROM pg_attribute WHERE attrelid='public.receipt_expiry_progress'::regclass AND attnum>0 AND NOT attisdropped`) {
		t.Fatal("unexpected progress columns")
	}
	if !repositoryValue[bool](t, db, `SELECT count(*)=1 AND bool_and(indisprimary AND indisunique
		AND indexrelid='public.receipt_expiry_progress_pkey'::regclass)
		FROM pg_index WHERE indrelid='public.receipt_expiry_progress'::regclass`) {
		t.Fatal("expected precisely the progress primary index")
	}
	if !repositoryValue[bool](t, db, `SELECT array_agg(conname||':'||pg_get_constraintdef(oid) ORDER BY conname) = ARRAY[
		'receipt_expiry_progress_cursor_null:CHECK ((cursor_id IS NULL))',
		'receipt_expiry_progress_pkey:PRIMARY KEY (singleton)',
		'receipt_expiry_progress_singleton_true:CHECK ((singleton IS TRUE))']
		FROM pg_constraint WHERE conrelid='public.receipt_expiry_progress'::regclass`) {
		t.Fatal("unexpected progress constraints")
	}
}

func TestMigrateDown_ReceiptExpiryProgressReversal(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	files, err := fs.Glob(postgres.Migrations(), "0136_*")
	if err != nil || !reflect.DeepEqual(files, []string{"0136_receipt_expiry_progress.down.sql", "0136_receipt_expiry_progress.up.sql"}) {
		t.Fatalf("unexpected 0136 pair: %v, err=%v", files, err)
	}
	url := startContainer(t)
	historicalPrefix(t, url, "0135")
	db := historicalOpen(t, timer, url, 135)
	checkReceiptVersion(t, url, db.reader, 135, false)
	f := newChildPRFixture(t, db.writer, nil)
	repositoryExec(t, db.writer, insertPlanDefectToken, f.run, []string{"write:plan-defects"}, f.stage, "attempt", strings.Repeat("a", 40))
	report := appendMigrationAudit(t, db.writer, f.run, f.stage, "plan_defect", `{"report":{"assumption":"fixture"}}`)
	repositoryExec(t, db.writer, insertPlanDefectIndex, report.Sequence, report.EntryHash, nil, f.run, f.stage)
	upload := f.source(t, db.writer, "trace_uploaded")
	proof, err := auditdb.New(db.writer).InsertChildPREvidence(t.Context(), childPRParams(upload, "upload", "A", nil))
	if err != nil {
		t.Fatal(err)
	}
	catalog, rows := receiptCatalog(t, db.reader, false), receiptLegacyRows(t, db.reader)
	check := func(read *pgx.Conn, applied bool) {
		t.Helper()
		checkPlanDefectCatalog(t, read, true)
		got, err := auditdb.New(read).GetChildPREvidence(t.Context(), childPRLookup(proof))
		if err != nil || !reflect.DeepEqual(auditdb.ChildPrEvidence(got), proof) {
			t.Fatalf("0135 evidence binding changed: %v", err)
		}
		if receiptLegacyRows(t, read) != rows {
			t.Fatal("0136 changed earlier rows or xmin")
		}
		if receiptCatalog(t, read, applied) != catalog {
			t.Fatal("0136 changed earlier public catalog or left unexpected objects")
		}
	}
	up := func() {
		t.Helper()
		historicalPrefix(t, url, "0136")
		read := migrationConn(t, url)
		checkReceiptVersion(t, url, read, 136, false)
		receiptSeed(t, read)
		checkReceiptAdditions(t, read)
		check(read, true)
	}
	up()
	downThrough(t, url, "0137")
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatal(err)
	}
	read := migrationConn(t, url)
	checkReceiptVersion(t, url, read, 135, false)
	if repositoryValue[bool](t, read, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL") {
		t.Fatal("progress table survived clean 135")
	}
	check(read, false)
	up()
}

func receiptJournalIdentity(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	return repositoryValue[string](t, db, `SELECT coalesce(jsonb_agg(jsonb_build_array(version,dirty,xmin)
		ORDER BY version,dirty,xmin::text)::text,'[]') FROM public.schema_migrations`)
}

func TestReceiptProgressMarker(t *testing.T) {
	sql, err := fs.ReadFile(postgres.Migrations(), "0136_receipt_expiry_progress.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, setup, journal string
	}{
		{"clean-136", "", "136/false"},
		{"clean-135", "UPDATE public.schema_migrations SET version=135", "135/false"},
		{"dirty-136", "UPDATE public.schema_migrations SET dirty=true", "136/true"},
		{"multiple", "INSERT INTO public.schema_migrations VALUES (135,true)", "135/true,136/false"},
		{"empty", "DELETE FROM public.schema_migrations", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			url := progressFixtureURL(t, 136)
			db := historicalOpen(t, timer, url, 136)
			if tc.setup != "" {
				repositoryExec(t, db.writer, tc.setup)
			}
			if got := receiptJournal(t, db.reader); got != tc.journal {
				t.Fatalf("arranged journal %q, want %q", got, tc.journal)
			}
			before := receiptJournalIdentity(t, db.reader)
			catalog, xmin := receiptCatalog(t, db.reader, false), receiptSeed(t, db.reader)
			_, err := db.writer.Exec(t.Context(), string(sql), pgx.QueryExecModeSimpleProtocol)
			read := migrationConn(t, url)
			after := receiptJournalIdentity(t, read)
			present := repositoryValue[bool](t, read, "SELECT to_regclass('public.receipt_expiry_progress') IS NOT NULL")
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "P0001" ||
				pg.Message != "0136 down: expected exactly one dirty 135 migration marker" ||
				!strings.Contains(pg.Detail, "Stop and check the actual schema and migration journal separately") {
				t.Errorf("want 0136 marker refusal with recovery advice, got %v, journal %s -> %s, table present=%t", err, before, after, present)
			} else {
				t.Logf("%s %s: %s", pg.Code, pg.Message, pg.Detail)
			}
			if after != before || !present || receiptSeed(t, read) != xmin || receiptCatalog(t, read, false) != catalog {
				t.Fatalf("direct down changed journal %s -> %s, table present=%t or seed/catalog changed", before, after, present)
			}
			switch tc.name {
			case "clean-136":
				checkReceiptVersion(t, url, read, 136, false)
			case "clean-135":
				checkReceiptVersion(t, url, read, 135, false)
			case "dirty-136":
				checkReceiptVersion(t, url, read, 136, true)
			}
		})
	}
}

func TestReceiptProgressDependentView(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	url := progressFixtureURL(t, 136)
	db := historicalOpen(t, timer, url, 136)
	downThrough(t, url, "0137")
	checkReceiptVersion(t, url, db.reader, 136, false)
	repositoryExec(t, db.writer, `CREATE VIEW public.progress_reader AS
		SELECT singleton,cursor_id FROM public.receipt_expiry_progress`)
	checkView := func(read *pgx.Conn) {
		t.Helper()
		if !repositoryValue[bool](t, read, `SELECT count(*)=1 AND bool_and(singleton IS TRUE AND cursor_id IS NULL)
			FROM public.progress_reader`) {
			t.Fatal("dependent view must return the seed")
		}
	}
	checkView(db.reader)
	catalog, xmin := receiptCatalog(t, db.reader, false), receiptSeed(t, db.reader)
	err := postgres.MigrateDown(url)
	read := migrationConn(t, url)
	var body database.Error
	var pg *pgconn.PgError
	if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || pg.Code != "2BP01" ||
		!strings.Contains(pg.Message, "receipt_expiry_progress") || !strings.Contains(pg.Detail, "progress_reader") {
		objects := repositoryValue[string](t, read, `SELECT jsonb_build_array(to_regclass('public.receipt_expiry_progress'),
			to_regclass('public.progress_reader'))::text`)
		t.Fatalf("want 2BP01 naming dependent view, got %v, journal=%s table/view=%s", pg, receiptJournal(t, read), objects)
	}
	t.Logf("%s %s: %s", pg.Code, pg.Message, pg.Detail)
	journal := receiptJournalIdentity(t, read)
	check := func(read *pgx.Conn) {
		t.Helper()
		checkReceiptVersion(t, url, read, 135, true)
		checkView(read)
		if receiptJournalIdentity(t, read) != journal || receiptSeed(t, read) != xmin || receiptCatalog(t, read, false) != catalog {
			t.Fatal("refusal or retry rewrote the dirty marker, seed, table or view")
		}
	}
	check(read)
	for _, retry := range []func(string) error{postgres.MigrateUp, postgres.MigrateDown} {
		var dirty migrate.ErrDirty
		if err := retry(url); !errors.As(err, &dirty) || dirty.Version != 135 {
			t.Fatalf("retry: want ErrDirty at 135, got %v", err)
		}
		check(migrationConn(t, url))
	}
}

func TestReceiptProgressSnapshotExclusions(t *testing.T) {
	for _, tc := range []struct{ name, ddl, witness string }{
		{"near-index", "CREATE INDEX receipt_expiry_progress_pkey_extra ON public.receipt_expiry_progress(cursor_id)",
			"SELECT to_regclass('public.receipt_expiry_progress_pkey_extra') IS NOT NULL"},
		{"other-relation", "ALTER TABLE public.runs ADD CONSTRAINT receipt_expiry_progress_cursor_null CHECK (repo IS NOT NULL)",
			`SELECT EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.runs'::regclass
				AND contype='c' AND conname='receipt_expiry_progress_cursor_null')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timer := pg16StartTiming(t)
			defer timer.done()
			url := progressFixtureURL(t, 135)
			db := historicalOpen(t, timer, url, 135)
			repositoryExec(t, db.writer, insertRepositoryRun, uuid.New())
			before := planDefectLegacySnapshot(t, db.reader, false)
			historicalPrefix(t, url, "0136")
			read := migrationConn(t, url)
			checkReceiptVersion(t, url, read, 136, false)
			checkReceiptAdditions(t, read)
			if planDefectLegacySnapshot(t, read, false) != before {
				t.Fatal("the progress PK index or its three constraints leaked into the legacy snapshot")
			}
			repositoryExec(t, db.writer, tc.ddl)
			after := migrationConn(t, url)
			if !repositoryValue[bool](t, after, tc.witness) {
				t.Fatalf("missing committed object after %s", tc.ddl)
			}
			if planDefectLegacySnapshot(t, after, false) == before {
				t.Fatalf("legacy snapshot hid committed %s", tc.ddl)
			}
		})
	}
}

// A3/A4: a no-op up or an omitted final DROP advances the journal but
// leaves the wrong physical schema. Verify both independently at each step.
func TestMigrateDown_OperatorActionReceiptsReversal(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	files, err := fs.Glob(postgres.Migrations(), "0137_*")
	if err != nil || !reflect.DeepEqual(files, []string{op137Down, op137Up}) {
		t.Fatalf("unexpected 0137 pair: %v, err=%v", files, err)
	}
	url := startContainer(t)
	historicalPrefix(t, url, "0136")
	db := historicalOpen(t, timer, url, 136)
	checkReceiptVersion(t, url, db.reader, 136, false)
	populateProgressHistory(t, db)
	before, rows, seed := receiptCatalog(t, db.reader, false), receiptLegacyRows(t, db.reader), receiptSeed(t, db.reader)
	check := func(version uint, applied bool) {
		t.Helper()
		read := migrationConn(t, url)
		checkReceiptVersion(t, url, read, version, false)
		present := repositoryValue[bool](t, read, "SELECT to_regclass('public.operator_action_receipts') IS NOT NULL")
		t.Logf("journal=%s heap=%t cursor xmin=%s", receiptJournal(t, read), present, receiptSeed(t, read))
		if present != applied {
			t.Fatalf("operator_action_receipts present=%t at clean %d, want %t", present, version, applied)
		}
		if receiptLegacyRows(t, read) != rows || receiptSeed(t, read) != seed {
			t.Fatal("0137 changed earlier data, audit chain or progress xmin")
		}
		after := receiptCatalog(t, read, false)
		if !applied {
			if after != before {
				t.Fatal("0137 objects survived reversal or earlier catalog changed")
			}
			return
		}
		op137CheckInert(t, read)
		// The new FKs add internal triggers on earlier relations too. Each
		// original catalog entry must still be present in its original group.
		if repositoryValue[bool](t, read, `SELECT EXISTS (
			SELECT ordinality, jsonb_array_elements(nullif(value, 'null')) FROM jsonb_array_elements($1::jsonb) WITH ORDINALITY
			EXCEPT ALL
			SELECT ordinality, jsonb_array_elements(nullif(value, 'null')) FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY
		)`, before, after) {
			t.Fatal("0137 changed earlier public catalog")
		}
	}
	up := func() {
		t.Helper()
		historicalPrefix(t, url, "0137")
		downThrough(t, url, "0138")
		check(137, true)
	}
	up()
	if err := postgres.MigrateDown(url); err != nil {
		t.Fatal(err)
	}
	check(136, false)
	up()
}

func checkClockPair(t *testing.T) {
	t.Helper()
	files, err := fs.Glob(postgres.Migrations(), "0138_*")
	if err != nil || !reflect.DeepEqual(files, []string{clockDown, clockUp}) {
		t.Fatalf("unexpected 0138 pair: %v, err=%v", files, err)
	}
}

func TestMigrateDown_RunTerminalClocksReversal(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	checkClockPair(t)
	dsn := startContainer(t)
	historicalPrefix(t, dsn, "0137")
	db := historicalOpen(t, timer, dsn, 137)
	before := clockPrefix(t, db)
	up := func() {
		t.Helper()
		historicalPrefix(t, dsn, "0138")
		read := clockRead(t, dsn)
		checkReceiptVersion(t, dsn, read, 138, false)
		clockPrevious(t, read, before)
	}
	up()
	if err := postgres.MigrateDown(dsn); err != nil {
		t.Fatal(err)
	}
	read := clockRead(t, dsn)
	checkReceiptVersion(t, dsn, read, 137, false)
	after := opCatSnapshot(t, read)
	before.journal = after.journal
	if after != before {
		t.Fatalf("clean 137 failed to restore prefix: clock=%d routine=%d", after.clockOID, after.trackerOID)
	}
	up()
}

func checkCutoverPair(t *testing.T) {
	t.Helper()
	files, err := fs.Glob(postgres.Migrations(), "0139_*")
	if err != nil || !reflect.DeepEqual(files, []string{cutoverDown, cutoverUp}) {
		t.Fatalf("unexpected 0139 pair: %v, err=%v", files, err)
	}
}

func TestMigrateDown_ReceiptCutoverObservationReversal(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	checkCutoverPair(t)
	db := clockClone(t, timer)
	populateProgressHistory(t, db)
	db.boundRun(t)
	repositoryExec(t, db.writer, clockInsertRun, uuid.New(), "succeeded")
	before := opCatSnapshot(t, db.reader)
	up := func() {
		t.Helper()
		if err := op137Step(db.url, cutoverPairs(t), true); err != nil {
			t.Fatal(err)
		}
		read := clockRead(t, db.url)
		checkReceiptVersion(t, db.url, read, 139, false)
		cutoverPrevious(t, read, before)
	}
	up()
	if err := postgres.MigrateDown(db.url); err != nil {
		t.Fatal(err)
	}
	read := clockRead(t, db.url)
	checkReceiptVersion(t, db.url, read, 138, false)
	after := clockCheck(t, read)
	before.journal = after.journal
	if after != before {
		t.Fatalf("0139 down changed the clean 138 prefix: heap=%d guard=%d trigger=%d", after.cutoverOID, after.guardOID, after.triggerOID)
	}
	up()
}

func TestAPITokensForgeIdentityCheck(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	write, read := migrationConn(t, url), migrationConn(t, url)
	const insert = `INSERT INTO api_tokens
		(id, subject, token_hash, scopes, auth_method, provider, forge_host, forge_user_id)
		VALUES ($1, 'github:operator', $2, '{adr:ratify}', 'oauth', 'github', $3, $4)`
	for _, tc := range []struct {
		name         string
		host, userID any
		valid        bool
	}{
		{"unbound", nil, nil, true},
		{"bound", "github.com", int64(1), true},
		{"host_only", "github.com", nil, false},
		{"id_only", nil, 1, false},
		{"empty_host", "", 1, false},
		{"whitespace_host", " \t\n\r", 1, false},
		{"unicode_space_host", "\u00a0\u2003", 1, false},
		{"zero_id", "github.com", 0, false},
		{"negative_id", "github.com", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			_, err := write.Exec(t.Context(), insert, id, tc.name, tc.host, tc.userID)
			if tc.valid {
				if err != nil {
					t.Fatalf("legal pair rejected: %v", err)
				}
			} else {
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "api_tokens_forge_identity_check" {
					t.Errorf("want 23514 api_tokens_forge_identity_check, got %v", err)
				}
			}
			if committed := repositoryValue[bool](t, read, "SELECT EXISTS (SELECT FROM api_tokens WHERE id=$1)", id); committed != tc.valid {
				t.Errorf("insert committed=%t, want %t", committed, tc.valid)
			}
		})
	}
}

func TestMigrateDown_APITokensForgeIdentityReversal(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	write, read := migrationConn(t, url), migrationConn(t, url)
	down := func() {
		t.Helper()
		downThrough(t, url, "0141")
		checkReceiptVersion(t, url, read, 140, false)
		if repositoryValue[bool](t, read, `SELECT EXISTS (
			SELECT FROM information_schema.columns WHERE table_schema='public' AND table_name='api_tokens'
				AND column_name IN ('forge_host','forge_user_id')
		) OR EXISTS (
			SELECT FROM pg_constraint WHERE conrelid='public.api_tokens'::regclass AND conname='api_tokens_forge_identity_check'
		)`) {
			t.Fatal("0141 columns or constraint survived rollback")
		}
	}
	down()
	account := uuid.New()
	repositoryExec(t, write, "INSERT INTO accounts (id, account_key) VALUES ($1, 'tenant')", account)
	repositoryExec(t, write, `INSERT INTO api_tokens
		(id, subject, token_hash, scopes, auth_method, provider, revoked_at, account_id) VALUES
		(gen_random_uuid(), 'active', 'active', '{read:runs}', 'static', NULL, NULL, NULL),
		(gen_random_uuid(), 'revoked', 'revoked', '{}', 'static', NULL, now(), NULL),
		(gen_random_uuid(), 'gitlab:old', 'oauth', '{read:runs,read:audit}', 'oauth', 'gitlab', NULL, NULL),
		(gen_random_uuid(), 'legacy', 'legacy', '{}', NULL, NULL, NULL, NULL),
		(gen_random_uuid(), 'tenant', 'tenant', '{read:runs}', 'static', NULL, NULL, $1),
		(gen_random_uuid(), 'github:operator', 'literal', '{adr:ratify}', 'oauth', 'github', NULL, NULL)`, account)

	// Compare every pre-0141 field, including the hash, revocation and account,
	// without logging token material or depending on JSON object key order.
	tokens := func() []map[string]any {
		t.Helper()
		return repositoryValue[[]map[string]any](t, read, `SELECT jsonb_agg(
			to_jsonb(t) - 'forge_host' - 'forge_user_id' ORDER BY id) FROM api_tokens t`)
	}
	before := tokens()
	up := func() {
		t.Helper()
		historicalPrefix(t, url, "0141")
		checkReceiptVersion(t, url, read, 141, false)
		if !repositoryValue[bool](t, read, `SELECT count(*)=2 FROM information_schema.columns
			WHERE table_schema='public' AND table_name='api_tokens' AND is_nullable='YES' AND column_default IS NULL
			AND (column_name, data_type) IN (('forge_host','text'), ('forge_user_id','bigint'))`) {
			t.Fatal("want nullable forge_host text and forge_user_id bigint without defaults")
		}
		if n := repositoryValue[int](t, read, `SELECT count(*) FROM api_tokens
			WHERE forge_host IS NOT NULL OR forge_user_id IS NOT NULL`); n != 0 {
			t.Fatalf("0141 supplied proof to %d existing tokens", n)
		}
		if !reflect.DeepEqual(tokens(), before) {
			t.Fatal("0141 changed existing token data")
		}
	}
	up()
	// Issue a separate bound row alongside the legacy literal scope.
	repositoryExec(t, write, `INSERT INTO api_tokens
		(id, subject, token_hash, scopes, auth_method, provider, forge_host, forge_user_id)
		VALUES (gen_random_uuid(), 'github:operator', 'bound', '{adr:ratify}', 'oauth', 'github', 'github.com', 9007199254740993)`)
	if !repositoryValue[bool](t, read, `SELECT forge_host='github.com' AND forge_user_id=9007199254740993
		FROM api_tokens WHERE token_hash='bound'`) {
		t.Fatal("bound token did not retain its exact forge identity")
	}
	before = tokens()
	down()
	if !reflect.DeepEqual(tokens(), before) {
		t.Fatal("0141 rollback changed token data outside the forge identity pair")
	}
	runID := uuid.New()
	repositoryExec(t, write, insertRepositoryRun, runID)
	if !repositoryValue[bool](t, write, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		VALUES (gen_random_uuid(), $1, 0, 'plan', 'agent', 'claude-code', 'pending')
		RETURNING state_entered_at IS NOT NULL`, runID) {
		t.Fatal("0141 rollback broke the 0140 stage clock")
	}
	up()
}

// Freeze the compiled 9a834ac4 auth/db statements and positional scan.
// The stars in the sqlc input are expanded before binaries ship.
const oldCreateSession = `-- name: CreateSession :one
INSERT INTO sessions (
    id, user_id, token_hash,
    sliding_expires_at, absolute_expires_at, account_id
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, user_id, token_hash, issued_at, last_used_at, sliding_expires_at, absolute_expires_at, revoked_at, account_id
`
const oldGetSessionByHash = `-- name: GetSessionByHash :one
SELECT id, user_id, token_hash, issued_at, last_used_at, sliding_expires_at, absolute_expires_at, revoked_at, account_id FROM sessions
 WHERE token_hash = $1
   AND revoked_at IS NULL
   AND absolute_expires_at > now()
`

type oldSession struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	TokenHash         string
	IssuedAt          pgtype.Timestamptz
	LastUsedAt        pgtype.Timestamptz
	SlidingExpiresAt  pgtype.Timestamptz
	AbsoluteExpiresAt pgtype.Timestamptz
	RevokedAt         pgtype.Timestamptz
	AccountID         *uuid.UUID
}

func scanOldSession(t *testing.T, row pgx.Row) oldSession {
	t.Helper()
	var i oldSession
	err := row.Scan(
		&i.ID,
		&i.UserID,
		&i.TokenHash,
		&i.IssuedAt,
		&i.LastUsedAt,
		&i.SlidingExpiresAt,
		&i.AbsoluteExpiresAt,
		&i.RevokedAt,
		&i.AccountID,
	)
	if err != nil {
		t.Fatalf("9a834ac4 session scan: %v", err)
	}
	return i
}

func sessionMember(t *testing.T, write *pgx.Conn) (account, user uuid.UUID) {
	t.Helper()
	account, user = uuid.New(), uuid.New()
	repositoryExec(t, write, `INSERT INTO accounts (id,provider,account_key) VALUES ($1,'github','acme')`, account)
	repositoryExec(t, write, `INSERT INTO account_members (id,account_id,provider,member_ref,origin,role)
		VALUES (gen_random_uuid(),$1,'github','alice','invited','member')`, account)
	repositoryExec(t, write, `INSERT INTO users (id,provider,github_user_id,github_login,name)
		VALUES ($1,'github',71,'alice','Alice')`, user)
	return account, user
}

func insertOldSession(t *testing.T, write *pgx.Conn, account, user uuid.UUID) (string, oldSession) {
	t.Helper()
	cookie := auth.SessionTokenPrefix + uuid.NewString()
	hash, err := auth.HashPlaintext(cookie)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	now := repositoryValue[time.Time](t, write, "SELECT now()")
	sliding := pgtype.Timestamptz{Time: now.Add(2 * time.Hour), Valid: true}
	absolute := pgtype.Timestamptz{Time: now.Add(7 * 24 * time.Hour), Valid: true}
	s := scanOldSession(t, write.QueryRow(t.Context(), oldCreateSession, id, user, hash, sliding, absolute, &account))
	if s.ID != id || s.UserID != user || s.TokenHash != hash || !s.IssuedAt.Valid || !s.LastUsedAt.Valid ||
		s.SlidingExpiresAt != sliding || s.AbsoluteExpiresAt != absolute || s.RevokedAt.Valid || s.AccountID == nil || *s.AccountID != account {
		t.Fatal("old RETURNING projection changed")
	}
	return cookie, s
}

func TestMigrateDown_SessionForgeIdentityReversal(t *testing.T) {
	url := pgtest.NewURL(t)
	write, read := migrationConn(t, url), migrationConn(t, url)
	down := func() {
		t.Helper()
		downThrough(t, url, "0142")
		checkReceiptVersion(t, url, read, 141, false)
		if repositoryValue[bool](t, read, `SELECT EXISTS (
			SELECT FROM information_schema.columns WHERE table_schema='public' AND table_name='sessions'
			AND column_name IN ('forge_subject','forge_host','forge_user_id')
		) OR EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.sessions'::regclass
			AND conname='sessions_forge_identity_check')`) {
			t.Fatal("0142 columns or check survived rollback")
		}
		if !repositoryValue[bool](t, read, `SELECT EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.api_tokens'::regclass
			AND contype='c' AND conname='api_tokens_forge_identity_check' AND convalidated)`) {
			t.Fatal("0141 check missing")
		}
	}
	down()
	account, user := sessionMember(t, write)
	_, old := insertOldSession(t, write, account, user)
	prior := func() string {
		t.Helper()
		return repositoryValue[string](t, read, `SELECT (to_jsonb(s)-'forge_subject'-'forge_host'-'forge_user_id')::text FROM sessions s WHERE id=$1`, old.ID)
	}
	before := prior()
	up := func() {
		t.Helper()
		historicalPrefix(t, url, "0142")
		checkReceiptVersion(t, url, read, 142, false)
		if !repositoryValue[bool](t, read, `SELECT count(*)=3 FROM information_schema.columns WHERE table_schema='public'
			AND table_name='sessions' AND is_nullable='YES' AND column_default IS NULL
			AND (column_name,data_type) IN (('forge_subject','text'),('forge_host','text'),('forge_user_id','bigint'))`) {
			t.Fatal("expected three nullable columns without defaults")
		}
		if !repositoryValue[bool](t, read, `SELECT forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL FROM sessions WHERE id=$1`, old.ID) || prior() != before {
			t.Fatal("upgrade changed an existing session or backfilled evidence")
		}
	}
	up()
	const update = `UPDATE sessions SET forge_subject=$2, forge_host=$3, forge_user_id=$4 WHERE id=$1`
	const subject, host, id = "github:alice", "forge.example", int64(9007199254740993)
	full := func(t *testing.T) {
		t.Helper()
		repositoryExec(t, write, update, old.ID, subject, host, id)
		if !repositoryValue[bool](t, read, `SELECT forge_subject=$2 AND forge_host=$3 AND forge_user_id=$4 FROM sessions WHERE id=$1`, old.ID, subject, host, id) {
			t.Fatal("full observation not stored")
		}
	}
	t.Run("all-null", func(t *testing.T) {
		full(t)
		repositoryExec(t, write, update, old.ID, nil, nil, nil)
		if !repositoryValue[bool](t, read, `SELECT forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL FROM sessions WHERE id=$1`, old.ID) {
			t.Fatal("all-null tuple not stored")
		}
	})
	t.Run("full", full)
	for _, tc := range []struct {
		name              string
		subject, host, id any
	}{
		{"one-missing/subject", nil, host, id},
		{"one-missing/host", subject, nil, id},
		{"one-missing/id", subject, host, nil},
		{"one-present/subject", subject, nil, nil},
		{"one-present/host", nil, host, nil},
		{"one-present/id", nil, nil, id},
		{"empty-subject", "", host, id},
		{"empty-host", subject, "", id},
		{"blank-subject", " \t\n", host, id},
		{"blank-host", subject, " \t\n", id},
		{"unicode-subject", "\u00a0\u2003", host, id},
		{"unicode-host", subject, "\u00a0\u2003", id},
		{"zero-id", subject, host, 0},
		{"negative-id", subject, host, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full(t)
			const row = `SELECT to_jsonb(s)::text FROM sessions s WHERE id=$1`
			want := repositoryValue[string](t, read, row, old.ID)
			_, err := write.Exec(t.Context(), update, old.ID, tc.subject, tc.host, tc.id)
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "sessions_forge_identity_check" {
				t.Errorf("want 23514 sessions_forge_identity_check, got %v", err)
			}
			if repositoryValue[string](t, read, row, old.ID) != want {
				t.Error("invalid tuple committed on writer and visible to independent reader")
			}
		})
	}
	full(t)
	down()
	if prior() != before || !reflect.DeepEqual(scanOldSession(t, read.QueryRow(t.Context(), oldGetSessionByHash, old.TokenHash)), old) {
		t.Fatal("rollback changed original active session")
	}
	repositoryReject(t, write, "23514", "api_tokens_forge_identity_check", `INSERT INTO api_tokens
		(id,subject,token_hash,scopes,forge_host) VALUES (gen_random_uuid(),'github:alice','partial','{}','forge.example')`)
	up()
}

func TestSession0142Compatibility_Postgres(t *testing.T) {
	for _, name := range []string{"old-sql", "pre-deploy"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			url := pgtest.NewURL(t)
			write, read := migrationConn(t, url), migrationConn(t, url)
			downThrough(t, url, "0142")
			account, user := sessionMember(t, write)
			if name == "old-sql" {
				historicalPrefix(t, url, "0142")
			}
			cookie, old := insertOldSession(t, write, account, user)
			if name == "pre-deploy" {
				historicalPrefix(t, url, "0142")
			}
			checkReceiptVersion(t, url, read, 142, false)
			oldRead := func(t *testing.T) oldSession {
				t.Helper()
				return scanOldSession(t, read.QueryRow(t.Context(), oldGetSessionByHash, old.TokenHash))
			}
			noProof := func(t *testing.T) {
				t.Helper()
				if !repositoryValue[bool](t, read, `SELECT forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL FROM sessions WHERE id=$1`, old.ID) {
					t.Fatal("old cookie acquired evidence")
				}
			}
			noProof(t)
			if !reflect.DeepEqual(oldRead(t), old) {
				t.Fatal("old active SELECT disagrees with old RETURNING")
			}
			if name == "old-sql" {
				subject, host, id := "github:alice", "forge.example", int64(71)
				fresh, err := authdb.New(write).CreateSession(ctx, authdb.CreateSessionParams{
					ID: uuid.New(), UserID: user, TokenHash: "new-writer", AccountID: &account,
					SlidingExpiresAt: old.SlidingExpiresAt, AbsoluteExpiresAt: old.AbsoluteExpiresAt,
					ForgeSubject: &subject, ForgeHost: &host, ForgeUserID: &id,
				})
				if err != nil {
					t.Fatal(err)
				}
				if !repositoryValue[bool](t, read, `SELECT forge_subject=$2 AND forge_host=$3 AND forge_user_id=$4 FROM sessions WHERE id=$1`, fresh.ID, subject, host, id) {
					t.Fatal("new writer omitted evidence")
				}
				got := scanOldSession(t, read.QueryRow(ctx, oldGetSessionByHash, fresh.TokenHash))
				want := oldSession{fresh.ID, user, fresh.TokenHash, fresh.IssuedAt, fresh.LastUsedAt, old.SlidingExpiresAt, old.AbsoluteExpiresAt, fresh.RevokedAt, &account}
				if !reflect.DeepEqual(got, want) {
					t.Fatal("old active SELECT misread new proof-bearing session")
				}
			}

			pool, err := pgxpool.New(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			repo := auth.NewPostgresRepository(pool)
			handler := server.New(server.Config{AuthRepo: repo}).Handler()
			me := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, "/v0/auth/me", nil)
				req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				return w
			}
			u, s, err := repo.Authenticate(ctx, cookie)
			if err != nil || u.ID != user.String() || u.Provider != "github" || u.GitHubLogin != "alice" ||
				s.ID != old.ID.String() || s.AccountID != account.String() || s.VerifiedForgeUser(u) != (identity.ForgeUser{}) {
				t.Fatalf("old cookie must resolve original member without proof: %v", err)
			}
			checkRefresh := func() {
				t.Helper()
				active := oldRead(t)
				if !active.SlidingExpiresAt.Time.After(old.SlidingExpiresAt.Time) ||
					active.SlidingExpiresAt.Time.Sub(active.LastUsedAt.Time) != 24*time.Hour ||
					active.AbsoluteExpiresAt != old.AbsoluteExpiresAt {
					t.Fatal("expected 24h sliding refresh with original absolute limit (auth/README.md)")
				}
				noProof(t)
			}
			checkRefresh()
			repositoryExec(t, write, `UPDATE sessions SET sliding_expires_at=$2 WHERE id=$1`, old.ID, old.SlidingExpiresAt)
			w := me()
			var body map[string]any
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["id"] != user.String() ||
				body["github_login"] != "alice" || body["account_id"] != account.String() {
				t.Fatalf("GET /v0/auth/me: status=%d, expected original member and account", w.Code)
			}
			checkRefresh()
			if name != "pre-deploy" {
				return
			}
			for _, tc := range []struct{ name, sql string }{
				{"sliding-expiry", `UPDATE sessions SET sliding_expires_at=now()-interval '1 day' WHERE id=$1`},
				{"absolute-expiry", `UPDATE sessions SET absolute_expires_at=now()-interval '1 day' WHERE id=$1`},
				{"revocation", `UPDATE sessions SET revoked_at=now() WHERE id=$1`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					repositoryExec(t, write, `UPDATE sessions SET sliding_expires_at=$2,absolute_expires_at=$3,revoked_at=NULL WHERE id=$1`, old.ID, old.SlidingExpiresAt, old.AbsoluteExpiresAt)
					repositoryExec(t, write, tc.sql, old.ID)
					const snapshot = `SELECT to_jsonb(s)::text FROM sessions s WHERE id=$1`
					before := repositoryValue[string](t, read, snapshot, old.ID)
					w := me()
					var denied struct{ Error struct{ Code string } }
					if w.Code != http.StatusUnauthorized || json.Unmarshal(w.Body.Bytes(), &denied) != nil || denied.Error.Code != "auth_required" {
						t.Errorf("got %d %q, want 401 auth_required", w.Code, denied.Error.Code)
					}
					if repositoryValue[string](t, read, snapshot, old.ID) != before {
						t.Error("denied request changed session")
					}
				})
			}
		})
	}
}

// Find both sides of this boundary in the ordered embedded inventory.
func grantBoundary(t *testing.T) (target, previous uint) {
	t.Helper()
	files := postgres.Migrations()
	names, err := fs.Glob(files, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	var last uint
	for _, name := range names {
		prefix, _, _ := strings.Cut(name, "_")
		n := migrationVersion(t, prefix)
		if strings.HasSuffix(name, "_account_member_forge_identity.up.sql") {
			if target != 0 || last == 0 {
				t.Fatalf("ambiguous grant migration or missing predecessor at %s", name)
			}
			target, previous = n, last
		}
		last = n
	}
	if target == 0 {
		t.Fatal("missing account_member_forge_identity migration")
	}
	return target, previous
}

// Codes from before the upgrade name no entry. A code names an entry and its
// revision or neither.
func TestMigrate_OAuthConsentGrant(t *testing.T) {
	url := pgtest.NewURL(t)
	downThrough(t, url, "0146")
	write := migrationConn(t, url)
	const insert = `INSERT INTO oauth_authorization_codes
		(id,code_hash,client_id,redirect_uri,code_challenge,code_challenge_method,scopes,subject,provider,expires_at`
	const values = `) VALUES (gen_random_uuid(),$1,'c','https://app.example/cb','x','S256','{}','github:alice','github',now()`
	repositoryExec(t, write, insert+values+")", "old")
	for range 2 {
		historicalPrefix(t, url, "0146")
		if !repositoryValue[bool](t, write, `SELECT count(*)=1 AND count(grant_id)=0 AND count(grant_revision)=0 FROM oauth_authorization_codes`) {
			t.Fatal("the upgrade lost a code or inferred its entry")
		}
		for grant, ok := range map[string]bool{
			"gen_random_uuid(),1": true, "gen_random_uuid(),NULL": false, "NULL,1": false, "gen_random_uuid(),0": false,
		} {
			_, err := write.Exec(t.Context(), insert+",grant_id,grant_revision"+values+","+grant+")", grant)
			if (err == nil) != ok {
				t.Errorf("%s: %v", grant, err)
			}
		}
		repositoryExec(t, write, `DELETE FROM oauth_authorization_codes WHERE code_hash<>'old'`)
		if err := postgres.MigrateDown(url); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAccountMemberGrantConstraints(t *testing.T) {
	url := pgtest.NewURL(t)
	write, read := migrationConn(t, url), migrationConn(t, url)
	repositoryExec(t, write, `INSERT INTO accounts(id,provider,account_key) VALUES
		('00000000-0000-0000-0000-000000000001','github','home'),
		('00000000-0000-0000-0000-000000000002','github','away'),
		('00000000-0000-0000-0000-000000000003','gitlab','home')`)
	const insert = `INSERT INTO account_members
		(id,account_id,provider,member_ref,forge_host,forge_user_id,revoked_at,retired_member_ref,grant_revision)
		SELECT $1,id,provider,$4,$5,$6,$7,$8,$9 FROM accounts WHERE provider=$2 AND account_key=$3`
	const host = "forge.example:443"
	const revoked = "2026-01-02 UTC"
	// Each invalid insert would otherwise commit. Check from a second connection
	// and isolate the next arm even when a permissive mutation lets one through.
	reject := func(t *testing.T, code, constraint string, fields ...any) {
		t.Helper()
		id := uuid.New()
		_, err := write.Exec(t.Context(), insert, append([]any{id, "github", "home"}, fields...)...)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != code || pg.ConstraintName != constraint {
			t.Errorf("want %s %s, got %v", code, constraint, err)
		}
		if repositoryValue[bool](t, read, "SELECT EXISTS (SELECT FROM account_members WHERE id=$1)", id) {
			t.Error("invalid grant committed")
			repositoryExec(t, write, "DELETE FROM account_members WHERE id=$1", id)
		}
	}
	t.Run("pair", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			host, id any
		}{
			{"host-only", host, nil}, {"id-only", nil, 71},
			{"empty", "", 71}, {"blank", " \t\n", 71}, {"unicode", "\u00a0\u2003", 71},
			{"zero", host, 0}, {"negative", host, -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reject(t, "23514", "account_members_forge_identity_check", "alice", tc.host, tc.id, nil, nil, 1)
			})
		}
	})
	t.Run("retirement", func(t *testing.T) {
		for _, tc := range []struct {
			name                                      string
			ref, host, id, revoked, retired, revision any
		}{
			{"both", "alice", host, 71, revoked, "alice", 1},
			{"neither", nil, host, 71, revoked, nil, 1},
			{"active", nil, host, 71, nil, "alice", 1},
			{"unbound", nil, nil, nil, revoked, "alice", 1},
			{"zero", "alice", nil, nil, nil, nil, 0},
			{"negative", "alice", nil, nil, nil, nil, -1},
			{"retired-zero", nil, host, 71, revoked, "alice", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reject(t, "23514", "account_members_grant_state_check", tc.ref, tc.host, tc.id, tc.revoked, tc.retired, tc.revision)
			})
		}
		reject(t, "23502", "", "alice", nil, nil, nil, nil, nil)
	})
	t.Run("reservation", func(t *testing.T) {
		id := uuid.New()
		repositoryExec(t, write, insert, id, "github", "home", "alice", host, 71, nil, nil, 1)
		conflict := func() {
			t.Helper()
			reject(t, "23505", "account_members_forge_identity_key", "alias", host, 71, nil, nil, 1)
		}
		conflict()
		repositoryExec(t, write, "UPDATE account_members SET revoked_at=$2 WHERE id=$1", id, revoked)
		conflict()
		reject(t, "23505", "account_members_account_id_provider_member_ref_key", "alice", host, 72, nil, nil, 1)
		repositoryExec(t, write, "UPDATE account_members SET member_ref=NULL, retired_member_ref=member_ref WHERE id=$1", id)
		conflict()
		repositoryExec(t, write, insert, uuid.New(), "github", "home", "alice", host, 72, nil, nil, 1)
		repositoryExec(t, write, insert, uuid.New(), "github", "home", "port", "forge.example:8443", 71, nil, nil, 1)
		repositoryExec(t, write, insert, uuid.New(), "github", "home", "other", "other.example:443", 71, nil, nil, 1)
		repositoryExec(t, write, insert, uuid.New(), "github", "away", "alice", host, 71, nil, nil, 1)
		repositoryExec(t, write, insert, uuid.New(), "gitlab", "home", "alice", host, 71, nil, nil, 1)
		if repositoryValue[int](t, read, "SELECT count(*) FROM account_members") != 6 {
			t.Fatal("expected retained predecessor, replacement and four independent reservations")
		}
	})
}

// A real, matching 0142 observation and token binding must not cause an
// enrollment or identify an admitting grant. Include odd old TEXT values.
func seedGrantPredecessor(t *testing.T, write *pgx.Conn) {
	t.Helper()
	account, user := sessionMember(t, write)
	repositoryExec(t, write, `INSERT INTO account_members
		(id,account_id,member_ref,origin,role,created_at,updated_at) VALUES
		('00000000-0000-0000-0000-000000000011',$1,'bob','auto_join','admin','2022-01-01','2023-01-01'),
		('00000000-0000-0000-0000-000000000012',$1,'  ','invited',NULL,'2022-02-02','2023-02-02'),
		('00000000-0000-0000-0000-000000000013',$1,'','auto_join','custom','2022-03-03','2023-03-03')`, account)
	_, observed := insertOldSession(t, write, account, user)
	insertOldSession(t, write, account, user)
	repositoryExec(t, write, `UPDATE sessions SET forge_subject='github:alice',
		forge_host='forge.example:443', forge_user_id=71 WHERE id=$1`, observed.ID)
	repositoryExec(t, write, `INSERT INTO api_tokens
		(id,account_id,subject,token_hash,forge_host,forge_user_id) VALUES
		('00000000-0000-0000-0000-000000000021',$1,'github:alice','bound','forge.example:443',71),
		('00000000-0000-0000-0000-000000000022',NULL,'github:bob','legacy',NULL,NULL)`, account)
}

func grantRows(t *testing.T, db *pgx.Conn, legacy bool) string {
	t.Helper()
	return repositoryValue[string](t, db, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(a ORDER BY id) FROM accounts a),
		(SELECT jsonb_agg(u ORDER BY id) FROM users u),
		(SELECT jsonb_agg(t ORDER BY id) FROM api_tokens t),
		(SELECT jsonb_agg(CASE WHEN $1 THEN to_jsonb(m)-'forge_host'-'forge_user_id'
			-'revoked_at'-'retired_member_ref'-'grant_revision' ELSE to_jsonb(m) END ORDER BY id)
			FROM account_members m),
		(SELECT jsonb_agg(CASE WHEN $1 THEN to_jsonb(s)-'admitted_grant_id' ELSE to_jsonb(s) END ORDER BY id)
			FROM sessions s))::text`, legacy)
}

func grantUpgrade(t *testing.T, db historicalDB, target, previous uint) string {
	t.Helper()
	downThrough(t, db.url, fmt.Sprintf("%04d", target))
	checkReceiptVersion(t, db.url, db.reader, previous, false)
	seedGrantPredecessor(t, db.writer)
	before := grantRows(t, db.reader, false)
	checkGrantUp(t, db, target, before)
	return before
}

func checkGrantUp(t *testing.T, db historicalDB, target uint, before string) {
	t.Helper()
	historicalPrefix(t, db.url, fmt.Sprintf("%04d", target))
	checkReceiptVersion(t, db.url, db.reader, target, false)
	if grantRows(t, db.reader, true) != before || !repositoryValue[bool](t, db.reader, `SELECT
		(SELECT count(*)=4 AND bool_and(forge_host IS NULL AND forge_user_id IS NULL AND
			revoked_at IS NULL AND retired_member_ref IS NULL AND grant_revision IS NOT DISTINCT FROM 1)
			FROM account_members)
		AND (SELECT count(*)=2 AND count(admitted_grant_id)=0 FROM sessions)`) {
		t.Fatal("upgrade changed legacy rows or inferred grant evidence")
	}
}

const grantLink = `UPDATE sessions SET admitted_grant_id=(SELECT id FROM account_members WHERE member_ref='alice')
	WHERE forge_subject='github:alice'`

func checkGrantRefusal(t *testing.T, db historicalDB, previous uint, catalog, rows, code, reason string, err error) {
	t.Helper()
	var body database.Error
	var pg *pgconn.PgError
	if !errors.As(err, &body) || !errors.As(body.OrigErr, &pg) || pg.Code != code || pg.Message != reason {
		t.Errorf("want %s %q, got %v", code, reason, err)
	}
	if grantRows(t, db.reader, false) != rows || receiptCatalog(t, db.reader, false) != catalog {
		t.Error("down changed grant data or schema")
	}
	checkReceiptVersion(t, db.url, db.reader, previous, true)
}

func TestMigrateDown_AccountMemberForgeIdentityReversal(t *testing.T) {
	target, previous := grantBoundary(t)
	clone := func(t *testing.T) (historicalDB, string) {
		t.Helper()
		url := pgtest.NewURL(t)
		db := historicalDB{url, migrationConn(t, url), migrationConn(t, url)}
		return db, grantUpgrade(t, db, target, previous)
	}
	for _, name := range []string{"legacy", "clean", "round-trip"} {
		t.Run(name, func(t *testing.T) {
			db, before := clone(t)
			if name == "legacy" {
				return
			}
			if err := postgres.MigrateDown(db.url); err != nil {
				t.Fatal(err)
			}
			checkReceiptVersion(t, db.url, db.reader, previous, false)
			if grantRows(t, db.reader, false) != before || !repositoryValue[bool](t, db.reader, `SELECT attnotnull
				FROM pg_attribute WHERE attrelid='account_members'::regclass AND attname='member_ref'`) {
				t.Fatal("clean down did not restore legacy rows and required member_ref")
			}
			if name == "round-trip" {
				checkGrantUp(t, db, target, before)
			}
		})
	}
	const linkReason = "0145 down: session admission links exist"
	for _, tc := range []struct{ name, seed, reason string }{
		{"bind-only", `UPDATE account_members SET forge_host='forge.example:443',forge_user_id=71 WHERE member_ref='alice'`,
			"0145 down: bound account members exist"},
		{"revoke-only", `UPDATE account_members SET revoked_at='2026-01-01' WHERE member_ref='bob'`,
			"0145 down: revoked account members exist"},
		{"retired", `UPDATE account_members SET member_ref=NULL,retired_member_ref=member_ref,
			forge_host='forge.example:443',forge_user_id=71,revoked_at='2026-01-01' WHERE member_ref='alice'`,
			"0145 down: retired account members exist"},
		{"link-only", `UPDATE sessions SET revoked_at='2026-01-01',
			admitted_grant_id='00000000-0000-0000-0000-000000000099' WHERE forge_subject IS NULL`, linkReason},
		{"expired", grantLink + `; UPDATE sessions SET sliding_expires_at='2023-01-01',
			absolute_expires_at='2023-01-02' WHERE admitted_grant_id IS NOT NULL`, linkReason},
		{"orphan", grantLink + `; DELETE FROM account_members WHERE member_ref='alice'`, linkReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := clone(t)
			repositoryExec(t, db.writer, tc.seed)
			before, rows := receiptCatalog(t, db.reader, false), grantRows(t, db.reader, false)
			checkGrantRefusal(t, db, previous, before, rows, "P0001", tc.reason, postgres.MigrateDown(db.url))
		})
	}
	t.Run("hidden", func(t *testing.T) {
		opPrivRoles(t, func(_ context.Context, f *pg16Roles, _ func() *pgx.Conn) {
			db := historicalDB{f.admin.Config().ConnString(), f.admin, f.observer}
			grantUpgrade(t, db, target, previous)
			repositoryExec(t, f.admin, grantLink)
			role := keyRole(t, f, f.owner, true)
			repositoryExec(t, f.admin, "ALTER TABLE account_members OWNER TO "+role+
				"; ALTER TABLE sessions OWNER TO "+role+"; GRANT SELECT, INSERT, TRUNCATE ON schema_migrations TO "+role)
			if !repositoryValue[bool](t, f.owner, `SELECT row_security_active('sessions') AND
				NULLIF(current_setting('app.account_id',true),'') IS NULL AND NOT EXISTS (SELECT FROM sessions)`) ||
				repositoryValue[int](t, f.observer, "SELECT count(admitted_grant_id) FROM sessions") != 1 {
				t.Fatal("expected a single linked session hidden from the restricted owner")
			}
			before, rows := receiptCatalog(t, db.reader, false), grantRows(t, db.reader, false)
			err := postgres.MigrateDown(progressCreatorURL(t, f.owner.Config()))
			checkGrantRefusal(t, db, previous, before, rows, "42501",
				`query would be affected by row-level security policy for table "sessions"`, err)
		})
	})
	t.Run("blocked-writer", func(t *testing.T) {
		db, _ := clone(t)
		before := receiptCatalog(t, db.reader, false)
		repositoryExec(t, db.writer, `BEGIN; UPDATE sessions SET admitted_grant_id='00000000-0000-0000-0000-000000000011'
			WHERE forge_subject IS NULL`)
		// Release the snapshot's read lock on account_members. Only the
		// pending sessions write should stand in the way of down.
		repositoryExec(t, db.writer, "SAVEPOINT snapshot")
		rows := grantRows(t, db.writer, false)
		repositoryExec(t, db.writer, "ROLLBACK TO snapshot")
		err := grantDownBehindWriter(t, db, previous)
		checkGrantRefusal(t, db, previous, before, rows, "P0001", linkReason, err)
	})
}

// Commit a link while down is waiting for the second table. The first
// lock must already exclude a second writer, with neither table scanned.
// Without the locks ALTER would still wait, but after a stale empty scan.
func grantDownBehindWriter(t *testing.T, db historicalDB, previous uint) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- postgres.MigrateDown(db.url) }()
	defer func() {
		if db.writer.PgConn().TxStatus() != 'I' {
			pg16Drop(t, db.writer, "ROLLBACK")
			cleanup, stop := pg16Context()
			defer stop()
			select {
			case <-done:
			case <-cleanup.Done():
				t.Error("down did not exit after releasing writer")
			}
		}
	}()
	for {
		var held, scanned bool
		err := db.reader.QueryRow(ctx, `SELECT
			EXISTS (SELECT FROM pg_locks l WHERE l.pid=w.pid AND l.granted AND
				l.relation='account_members'::regclass AND l.mode='AccessExclusiveLock'),
			EXISTS (SELECT FROM pg_locks l WHERE l.pid=w.pid AND l.granted AND
				l.relation IN ('account_members'::regclass,'sessions'::regclass) AND l.mode='AccessShareLock')
			FROM pg_locks w WHERE NOT w.granted AND w.mode='AccessExclusiveLock'
			AND w.relation='sessions'::regclass AND $1=ANY(pg_blocking_pids(w.pid))`,
			db.writer.PgConn().PID()).Scan(&held, &scanned)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			t.Fatalf("observe down waiting for sessions: %v", err)
		}
		if !held || scanned {
			t.Errorf("before sessions lock: account_members exclusive=%t, premature scan=%t", held, scanned)
		}
		break
	}
	if got := receiptJournal(t, db.reader); got != fmt.Sprintf("%d/true", previous) {
		t.Errorf("unexpected waiting journal %q", got)
	}
	repositoryExec(t, db.reader, "BEGIN")
	_, lockErr := db.reader.Exec(ctx, "LOCK TABLE account_members IN ROW EXCLUSIVE MODE NOWAIT")
	if pg16ErrorCode(lockErr) != "SQLSTATE 55P03" {
		t.Errorf("expected blocked grant writer, got %v", lockErr)
	}
	repositoryExec(t, db.reader, "ROLLBACK")
	repositoryExec(t, db.writer, "COMMIT")
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("down did not exit after writer commit")
		return nil
	}
}

func TestMigrateDown_ReceiptKeyOccupancyReversal(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	m := keyFiles(t)
	url := pgtest.NewURL(t)
	downThrough(t, url, m.prefix)
	db := historicalOpen(t, timer, url, m.version-1)
	populateProgressHistory(t, db)
	db.boundRun(t)
	keySeed(t, db.writer, "Owner/Repo", "occupied")
	prior := func() opCatState {
		read := clockRead(t, url)
		defer read.Close(t.Context())
		checkReceiptVersion(t, url, read, m.version-1, false)
		for _, fn := range keyFunctions {
			if got := keyBehavior(t, read, fn); got != keyAbsent {
				t.Fatalf("%s before up: %s", fn, got)
			}
		}
		state := opCatSnapshot(t, read)
		state.journal = ""
		return state
	}
	before := prior()
	install := func() opCatState {
		historicalPrefix(t, url, m.prefix)
		read := clockRead(t, url)
		defer read.Close(t.Context())
		checkReceiptVersion(t, url, read, m.version, false)
		keyInstalled(t, read)
		for _, fn := range keyFunctions {
			if got := keyBehavior(t, read, fn); got != keyLive {
				t.Fatalf("%s after up: %s", fn, got)
			}
		}
		after := opCatSnapshot(t, read)
		keyPrevious(t, read, before, after)
		return after
	}
	if first := install(); first != install() {
		t.Fatal("repeated up changed OIDs, journal or earlier state")
	}

	// I9. Omit each target in turn. A clean marker alone cannot prove
	// either signature disappeared. Preserve an unrelated overload even
	// in the permissive trial and remove it before comparing prefixes.
	const targets = keyStart + keyArgs + ",\n              " + keyLegacy + keyArgs
	for i, fn := range keyFunctions {
		other := keyFunctions[1-i]
		keyCounterfactual(t, "I9 "+fn, "callable survivor", func(edited bool) string {
			repositoryExec(t, db.writer, "CREATE FUNCTION "+fn+"(integer) RETURNS integer LANGUAGE sql AS 'SELECT $1'")
			sentinel := repositoryValue[uint32](t, db.writer, "SELECT $1::regprocedure::oid", fn+"(integer)")
			var err error
			if edited {
				err = op137Step(url, migrationVariant(t, m.pairs(t), m.down, targets, other+keyArgs), false)
			} else {
				err = postgres.MigrateDown(url)
			}
			if err != nil {
				t.Fatalf("down: %s", pg16ErrorCode(err))
			}
			read := clockRead(t, url)
			defer read.Close(t.Context())
			checkReceiptVersion(t, url, read, m.version-1, false)
			if !repositoryValue[bool](t, read, "SELECT "+fn+"(42)=42 AND $1::regprocedure::oid=$2", fn+"(integer)", sentinel) {
				t.Fatal("unrelated overload changed")
			}
			if got := keyBehavior(t, read, other); got != keyAbsent {
				t.Fatalf("other signature survived: %s", got)
			}
			diff := ""
			switch got := keyBehavior(t, read, fn); got {
			case keyAbsent:
			case keyLive:
				diff = "callable survivor"
				repositoryExec(t, db.writer, "DROP FUNCTION "+fn+keyArgs)
			default:
				t.Fatalf("unexpected survivor: %s", got)
			}
			repositoryExec(t, db.writer, "DROP FUNCTION "+fn+"(integer)")
			if prior() != before {
				t.Fatal("down changed earlier catalog, dependencies or rows")
			}
			install()
			return diff
		})
	}
}

// 0144 counts a stage's attempts. A stage from before it gets 2, "not known to
// be the first", without a row update, because approval deadlines count from
// updated_at. A new stage starts at 1, and only a change INTO pending counts.
func TestMigrate_StageExecution(t *testing.T) {
	t.Parallel()
	url := pgtest.NewURL(t)
	db := migrationConn(t, url)
	downThrough(t, url, "0144")
	runID, before, after := uuid.New(), uuid.New(), uuid.New()
	insert := func(id uuid.UUID, sequence int) {
		t.Helper()
		repositoryExec(t, db, `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref)
			VALUES ($1,$2,$3,'plan','agent','claude-code')`, id, runID, sequence)
	}
	repositoryExec(t, db, insertRepositoryRun, runID)
	insert(before, 0)
	row := func() string {
		t.Helper()
		return repositoryValue[string](t, db, "SELECT xmin::text||' '||updated_at::text FROM stages WHERE sequence=0")
	}
	untouched := row()
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatal(err)
	}
	if got := row(); got != untouched {
		t.Errorf("up rewrote the stage: %s, was %s", got, untouched)
	}
	insert(after, 1)
	check := func(step string, sequence, want int) {
		t.Helper()
		if got := repositoryValue[int](t, db, "SELECT execution FROM stages WHERE sequence="+strconv.Itoa(sequence)); got != want {
			t.Errorf("%s: execution = %d, want %d", step, got, want)
		}
	}
	check("stage from before", 0, 2)
	check("new stage", 1, 1)
	for _, step := range []struct {
		state string
		want  int
	}{
		{"pending", 1}, {"dispatched", 1}, {"running", 1}, {"failed", 1}, {"awaiting_approval", 1},
		{"pending", 2}, {"pending", 2}, {"dispatched", 2}, {"awaiting_input", 2}, {"pending", 3},
	} {
		repositoryExec(t, db, "UPDATE stages SET state=$1 WHERE id=$2", step.state, after)
		check(step.state, 1, step.want)
	}
	repositoryExec(t, db, "UPDATE stages SET progress='{}' WHERE id=$1", after)
	check("an update of another column", 1, 3)
	if repositoryValue[string](t, db, `SELECT is_nullable||data_type FROM information_schema.columns
		WHERE table_schema='public' AND table_name='artifacts' AND column_name='execution'`) != "YESinteger" {
		t.Error("artifacts.execution is not a nullable integer")
	}

	downThrough(t, url, "0144")
	if repositoryValue[int](t, db, `SELECT (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
		AND table_name IN ('stages','artifacts') AND column_name='execution')
		+ (SELECT count(*) FROM pg_trigger WHERE tgname='stages_count_execution')
		+ (SELECT count(*) FROM pg_proc WHERE proname='fishhawk_count_stage_execution')`) != 0 {
		t.Error("0144 survived its downgrade")
	}
	repositoryExec(t, db, "UPDATE stages SET state='dispatched' WHERE id=$1", after)
}
