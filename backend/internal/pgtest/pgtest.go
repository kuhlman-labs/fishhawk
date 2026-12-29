// Package pgtest gives every backend integration test a freshly-migrated
// Postgres database while starting only ONE container for the whole
// `scripts/test` run, eliminating the base start-contention flake (#1174,
// #972). Instead of one testcontainers Postgres per package, a single
// process-singleton, WithReuseByName-keyed container (fishhawk-test-postgres)
// is shared across every test binary, and each test gets its own cheap
// ephemeral database via CREATE DATABASE ... TEMPLATE.
//
// The template is keyed by the migration set (#3848). Its name is
// fishhawk_tmpl_<12 hex of a sha256 over every embedded migration file's name
// and bytes>, so two trees carrying different migration sets (two worktrees,
// or main against a feature branch) that share the one reused container each
// bootstrap and clone their OWN template. A fixed name made the first
// bootstrapper's set win: a newer tree migrated it past an older tree's head
// and the older tree then failed every test at setup with golang-migrate's
// "no migration found for version N", while the reverse order ran the newer
// tree against an under-migrated template. Distinct sets coexist as distinct
// templates until the scripts/test lease drains and removes the container.
//
// Because `scripts/test` runs with TESTCONTAINERS_RYUK_DISABLED=true, the
// named container persists across package processes, so three concurrency
// hazards arise and are each handled with a pure, unit-testable classifier:
//
//   - First-start name-conflict race (isContainerNameConflict): two test
//     binaries can both try to create the named container; the loser gets a
//     docker name conflict. A bounded attach-retry re-resolves to the now
//     existing container instead of erroring or starting a second one.
//   - Stale reuse reference (isStaleContainerRef): the WithReuseByName handle
//     can point at a container the daemon has since evicted, so the start
//     fails with docker "No such container: <id>" (#1402, PR #1401). The same
//     bounded attach-retry re-creates the evicted container instead of failing
//     hard, because re-invoking WithReuseByName falls through to a fresh create
//     once the dangling id is gone.
//   - Cross-process template bootstrap (isDuplicateDatabase): each process
//     has its own sync.Once, so the 2nd+ processes re-attempt CREATE DATABASE
//     fishhawk_tmpl_<digest> and hit SQLSTATE 42P04. The advisory-locked
//     bootstrap tolerates 42P04 and adopts the already-bootstrapped template.
//   - Per-test template contention (isTemplate1Contention): concurrent
//     CREATE DATABASE ... TEMPLATE can fail with SQLSTATE 55006; a bounded
//     retry rides it out.
//
// Direct go test (#6597). The shared container is only for processes whose
// testcontainers cleaner (Ryuk) is off. With Ryuk on, which is the library's
// default, Ryuk removes every container of the run about 10 seconds after the
// run ends, also one that other runs have attached to by name. Such a process
// therefore starts a container of its own, with a random name, and neither
// creates nor attaches to the shared one (containerOptions). That is one
// container per test binary, and Ryuk may keep them all until the whole go test
// has ended, also with -p 1: for more than a few packages use scripts/test.
//
// When Docker is unreachable (isDockerUnavailable) the helpers Skip so devs
// without Docker still pass the rest of the suite — preserving the old
// per-package skip behavior at the shared level.
//
// External server (#2137). Inside the runner's --network=none gate container
// there is no Docker daemon, so the runner provisions a Postgres service and
// hands its unix-socket DSN in as FISHHAWK_TEST_PG_URL. When that variable is
// set, resolveBase uses it as the shared base WITHOUT touching testcontainers,
// still bootstraps the template, and routes EVERY failure to Fatalf — never a
// Skip, because the runner promised a database and a skip would silently drop
// the whole suite from the gate. With FISHHAWK_GATE_CONTAINER=1 and no URL the
// helpers Fatalf with the runner-side remedy instead of attempting a
// testcontainers start that cannot succeed. FISHHAWK_SKIP_INTEGRATION keeps
// precedence over both.
//
// Connect diagnostics (#5116). NewPool times the clone (base connect, CREATE
// DATABASE ... TEMPLATE, 55006 retries) and watches the postgres.Connect that
// follows. If that connect is still pending after probeAfter (2 s) it starts
// ONE live probe; if it fails with no live probe it runs one post-failure
// probe. A probe opens at most two phase-timed connections, to the per-test
// and the base database concurrently, recording lookup, dial, first server
// byte, ready (ReadyForQuery) and ping, and takes a read-only server snapshot
// (slots against max_connections, per-test backends, a top-5 wait-event
// histogram, per-test and template database counts, checkpoint counters,
// uptime) on the base connection. A stalled probe names the furthest phase
// reached: stalled-at-lookup, stalled-at-dial, stalled-awaiting-server (dialed,
// no server byte), stalled-in-startup (server bytes, no ReadyForQuery) or
// stalled-at-ping; otherwise ok or connect-error:<class>. The connect error's
// shape is classified as acquire-wait (a bare context deadline from
// pgxpool.Ping: puddle gave up on a NEW connection still being built inside
// postgres.Connect's fixed 5 s window), query-timeout (an established
// connection stalled), connect-error:<class>, server-error:sqlstate=<code> or
// other. A failure still routes to Fatalf, never Skip: the message keeps the
// ORIGINAL error unchanged as its prefix and appends one `pgtest diagnostics:`
// suffix capped at maxDiagBytes that never carries a DSN, password, user,
// database name, host:port or query text. A slow connect that succeeds is
// logged with the same suffix.
package pgtest

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const (
	// containerName keys the shared, reused container. Slice 1's
	// scripts/test teardown removes it by this name after the run.
	containerName = "fishhawk-test-postgres"
	baseDB        = "fishhawk"
	baseUser      = "fishhawk"
	basePass      = "fishhawk"

	// templatePrefix + the migration-set digest names the template that is
	// migrated once per migration set per container and used as the source
	// for each per-test CREATE DATABASE ... TEMPLATE (#3848). The 26-byte
	// result stays inside Postgres's 63-byte identifier limit.
	templatePrefix = "fishhawk_tmpl_"
	digestHexLen   = 12

	// bootstrapLockKey serializes the template bootstrap across the
	// processes sharing the container. Advisory locks are cluster-wide,
	// so locking on the base database serializes every bootstrapper.
	bootstrapLockKey int64 = 1174

	attachAttempts     = 20
	attachRetryDelay   = 500 * time.Millisecond
	contentionAttempts = 12
	contentionDelay    = 250 * time.Millisecond
	startTimeout       = 180 * time.Second

	// externalURLEnv names the runner-provisioned server (#2137); see the
	// package doc. gateContainerEnv is the marker the runner pins on every
	// gate-container exec.
	externalURLEnv   = "FISHHAWK_TEST_PG_URL"
	gateContainerEnv = "FISHHAWK_GATE_CONTAINER"
)

var (
	sharedOnce sync.Once
	sharedBase string
	sharedErr  error

	externalOnce sync.Once
	externalErr  error

	embeddedTmplOnce sync.Once
	embeddedTmpl     string
	embeddedTmplErr  error
)

// NewURL returns the connection URL of a freshly-migrated, per-test
// ephemeral database on the single process-shared container. The database
// is dropped via t.Cleanup. Skips the test if Docker is unavailable.
func NewURL(t *testing.T) string {
	t.Helper()
	base := sharedBaseURL(t)
	tmpl, err := embeddedTemplateName()
	if err != nil {
		t.Fatalf("resolve template name: %v", err)
	}
	return newURLFrom(t, base, tmpl)
}

// newURLFrom creates the per-test database on the server behind baseURL,
// cloned from the named template.
func newURLFrom(t *testing.T, baseURL, tmpl string) string {
	t.Helper()
	dbURL, _ := newURLTimed(t, baseURL, tmpl)
	return dbURL
}

// newURLTimed is newURLFrom that also reports how long the clone took, for
// NewPool's connect diagnostics (#5116).
func newURLTimed(t *testing.T, baseURL, tmpl string) (string, cloneTiming) {
	t.Helper()
	var clone cloneTiming
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	connStart := time.Now()
	conn, err := pgx.Connect(ctx, baseURL)
	clone.baseConnect = time.Since(connStart)
	if err != nil {
		t.Fatalf("connect base db: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	dbName := "fh_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	attempts := 0
	create := func() error {
		attempts++
		_, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s",
			pgx.Identifier{dbName}.Sanitize(),
			pgx.Identifier{tmpl}.Sanitize()))
		return err
	}
	createStart := time.Now()
	err = createWithContentionRetry(contentionAttempts, contentionDelay, create)
	clone.create = time.Since(createStart)
	clone.contentionRetries = max(attempts-1, 0)
	if err != nil {
		t.Fatalf("create per-test db: %v", err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, baseURL)
		if err != nil {
			return // best-effort drop
		}
		defer func() { _ = c.Close(ctx) }()
		_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
	})

	return replaceDBName(baseURL, dbName), clone
}

// NewPool returns a connected pgxpool against a freshly-migrated per-test
// database. The pool is closed (before the database is dropped) via
// t.Cleanup. Skips the test if Docker is unavailable. A connect failure
// carries the connect diagnostics suffix (see the package doc).
func NewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	base := sharedBaseURL(t)
	tmpl, err := embeddedTemplateName()
	if err != nil {
		t.Fatalf("resolve template name: %v", err)
	}
	dbURL, clone := newURLTimed(t, base, tmpl)
	return newPoolWith(t, poolOpen{
		url:       dbURL,
		baseURL:   base,
		perTestDB: dbNameOf(dbURL),
		clone:     clone,
		connect:   postgres.Connect,
		probe: func(ctx context.Context, baseURL, perTestURL, perTestDB, when string) diagReport {
			return runConnectProbe(ctx, baseURL, perTestURL, perTestDB, when, probeHooks{})
		},
		after: time.After,
	})
}

// Connect-diagnostics timing (#5116). These are deliberately NOT
// timescale-scaled: they compete with postgres.Connect's fixed, unscaled 5 s
// ping window, and a scaled trigger (5x under CI) would never fire before the
// failure.
const (
	probeAfter             = 2 * time.Second
	liveProbeBudget        = 3 * time.Second
	postFailureProbeBudget = 5 * time.Second
)

// poolTB is the subset of *testing.T newPoolWith needs. It embeds fataler so
// the fail-closed routing is unit-testable with a fake.
type poolTB interface {
	fataler
	Logf(format string, args ...any)
	Cleanup(func())
}

// poolOpen carries one per-test pool open and its injectable seams.
type poolOpen struct {
	url       string
	baseURL   string
	perTestDB string
	clone     cloneTiming
	connect   func(context.Context, string) (*pgxpool.Pool, error)
	probe     func(ctx context.Context, baseURL, perTestURL, perTestDB, when string) diagReport
	after     func(time.Duration) <-chan time.Time
}

// newPoolWith opens the pool, starting ONE live probe if the connect is still
// pending after probeAfter. On success after a live probe it cancels and joins
// the probe and logs the report. On failure it joins the live probe (bounded
// by liveProbeBudget) or runs one post-failure probe, then Fatalf's with the
// original error as an unchanged prefix — never Skip. The fake poolTB returns
// from Fatalf, so the terminal call is followed by an explicit return.
func newPoolWith(tb poolTB, o poolOpen) *pgxpool.Pool {
	tb.Helper()
	type connected struct {
		pool *pgxpool.Pool
		err  error
	}
	start := time.Now()
	done := make(chan connected, 1)
	go func() {
		pool, err := o.connect(context.Background(), o.url)
		done <- connected{pool, err}
	}()

	var (
		res        connected
		liveRep    diagReport
		liveDone   chan struct{}
		liveCancel context.CancelFunc
	)
	select {
	case res = <-done:
	case <-o.after(probeAfter):
		var liveCtx context.Context
		liveCtx, liveCancel = context.WithTimeout(context.Background(), liveProbeBudget)
		defer liveCancel()
		liveDone = make(chan struct{})
		go func() {
			defer close(liveDone)
			liveRep = o.probe(liveCtx, o.baseURL, o.url, o.perTestDB, "live")
		}()
		res = <-done
	}
	elapsed := time.Since(start)

	if res.err == nil {
		if liveDone != nil {
			liveCancel()
			<-liveDone
			tb.Logf("pgtest: slow per-test pool connect %s; %s", elapsed.Round(time.Millisecond),
				renderDiag(classifyConnectErr(nil), o.clone, elapsed, &liveRep))
		}
		// Registered AFTER newURLTimed's drop cleanup, so it runs FIRST
		// (LIFO): the pool must close before the database can be dropped.
		tb.Cleanup(res.pool.Close)
		return res.pool
	}

	var rep diagReport
	if liveDone != nil {
		<-liveDone // the live probe's own ctx bounds this by liveProbeBudget
		rep = liveRep
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), postFailureProbeBudget)
		rep = o.probe(ctx, o.baseURL, o.url, o.perTestDB, "post-failure")
		cancel()
	}
	err := res.err
	report := renderDiag(classifyConnectErr(err), o.clone, elapsed, &rep)
	tb.Fatalf("connect per-test pool: %v; %s", err, report)
	return nil
}

// dbNameOf is the database name of a Postgres URL, or "" when unparseable.
func dbNameOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// sharedBaseURL returns the base (admin) connection URL of the shared
// server: the runner-provided FISHHAWK_TEST_PG_URL when set, otherwise the
// shared container, started on first use. See resolveBase for the routing.
func sharedBaseURL(t *testing.T) string {
	t.Helper()
	return resolveBase(t, os.Getenv, sharedContainerBaseURL, bootstrapExternalOnce)
}

// resolveBase is the pure routing seam under sharedBaseURL (#2137). Order:
//
//  1. FISHHAWK_SKIP_INTEGRATION set: Skip (unchanged precedence).
//  2. FISHHAWK_TEST_PG_URL set: bootstrap the template on that server and
//     return it; start is NEVER called, and any error Fatalf's — never routed
//     through failStart, whose Docker-unavailable markers would turn a broken
//     provisioned server into a silent skip.
//  3. FISHHAWK_GATE_CONTAINER=1 without a URL: Fatalf naming the runner-side
//     remedy; start is never called (no daemon is reachable in there).
//  4. Otherwise the shared testcontainers start, through failStart.
//
// Fake fatalers return from Skipf/Fatalf, so every terminal call is followed
// by an explicit return.
func resolveBase(tb fataler, getenv func(string) string, start func() (string, error), bootstrapExternal func(string) error) string {
	tb.Helper()
	if getenv("FISHHAWK_SKIP_INTEGRATION") != "" {
		tb.Skipf("FISHHAWK_SKIP_INTEGRATION set; skipping integration test")
		return ""
	}
	if ext := getenv(externalURLEnv); ext != "" {
		if err := bootstrapExternal(ext); err != nil {
			tb.Fatalf("%s is set but the provided Postgres server is unusable (no testcontainers fallback, never skipped): %v", externalURLEnv, err)
			return ""
		}
		return ext
	}
	if getenv(gateContainerEnv) == "1" {
		tb.Fatalf("pgtest: inside the gate container (%s=1) with no provisioned Postgres (%s unset); "+
			"set FISHHAWK_GATE_SERVICES=postgres on the runner so it provisions one (#2137)", gateContainerEnv, externalURLEnv)
		return ""
	}
	base, err := start()
	if err != nil {
		failStart(tb, err)
		return ""
	}
	return base
}

// bootstrapExternalOnce bootstraps the template on the runner-provided server
// once per process (the advisory lock serializes it across processes).
func bootstrapExternalOnce(baseURL string) error {
	externalOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		defer cancel()
		externalErr = bootstrapTemplate(ctx, baseURL, postgres.Migrations())
	})
	return externalErr
}

func sharedContainerBaseURL() (string, error) {
	sharedOnce.Do(func() {
		sharedBase, sharedErr = startSharedContainer()
	})
	return sharedBase, sharedErr
}

// ryukDisabled reports whether testcontainers runs this process without its
// cleaner. It asks the library, so the environment and
// ~/.testcontainers.properties count exactly as they do there, and values that
// the library ignores are ignored here. With no valid setting Ryuk is on.
func ryukDisabled() bool {
	return testcontainers.ReadConfig().Config.RyukDisabled
}

// containerOptions returns the options of the base container: the shared,
// reused one with Ryuk off, one of this process's own with Ryuk on.
func containerOptions(ryukOff bool) []testcontainers.ContainerCustomizer {
	opts := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase(baseDB),
		tcpostgres.WithUsername(baseUser),
		tcpostgres.WithPassword(basePass),
		tcpostgres.BasicWaitStrategies(),
	}
	if ryukOff {
		opts = append(opts, testcontainers.WithReuseByName(containerName))
	}
	return opts
}

// baseContainer is the one place where this process's Ryuk setting picks its
// base container.
func baseContainer() (ryukOff bool, opts []testcontainers.ContainerCustomizer) {
	ryukOff = ryukDisabled()
	return ryukOff, containerOptions(ryukOff)
}

// runBase calls run once. When the start of a container of this process's own
// fails, it discards what run returned: testcontainers creates the container
// before it connects to Ryuk, so after an error Ryuk may not know it. The
// shared container is never discarded, other processes may use it.
func runBase[T any](ryukOff bool, run func() (T, error), discard func(T)) (T, error) {
	v, err := run()
	if err != nil && !ryukOff {
		discard(v)
	}
	return v, err
}

// discardContainer removes c, if there is one, within a deadline of its own.
// The start error is the one to report, so an error here is dropped.
func discardContainer(c *tcpostgres.PostgresContainer) {
	if c == nil || c.Container == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = c.Terminate(ctx)
}

func startSharedContainer() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()

	ryukOff, opts := baseContainer()
	container, err := attachWithRetry(attachAttempts, attachRetryDelay, func() (*tcpostgres.PostgresContainer, error) {
		return runBase(ryukOff, func() (*tcpostgres.PostgresContainer, error) {
			return tcpostgres.Run(ctx, "postgres:16.16-alpine", opts...)
		}, discardContainer)
	})
	if err != nil {
		return "", err
	}
	// Intentionally NOT terminated: the shared container serves other package
	// processes and is reaped by slice 1's scripts/test teardown; a container
	// of this process's own is reaped by Ryuk.

	baseURL, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", fmt.Errorf("connection string: %w", err)
	}

	if err := bootstrapTemplate(ctx, baseURL, postgres.Migrations()); err != nil {
		return "", err
	}
	return baseURL, nil
}

// migrationSetDigest returns the first digestHexLen lowercase hex characters
// of a sha256 over every regular file in fsys: for each, in lexical walk
// order, its path, a 0x00 separator, its 8-byte big-endian length, then its
// bytes. The length frame and the separator keep the name/content boundary
// unambiguous ({"a":"bc"} and {"ab":"c"} differ). A walk or read error is
// returned with an empty digest, never a digest of a partial set.
func migrationSetDigest(fsys fs.FS) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write(size[:])
		h.Write(data)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("digest migration set: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil))[:digestHexLen], nil
}

// templateNameFor is the template database name for a migration-set digest.
func templateNameFor(digest string) string {
	return templatePrefix + digest
}

// templateNameForFS is the template database name for the migration set in
// fsys: the one seam every caller resolves a name through, so a test can
// inject a failing FS.
func templateNameForFS(fsys fs.FS) (string, error) {
	digest, err := migrationSetDigest(fsys)
	if err != nil {
		return "", err
	}
	return templateNameFor(digest), nil
}

// embeddedTemplateName is the template name of the migration set this test
// binary embeds, computed once per process.
func embeddedTemplateName() (string, error) {
	embeddedTmplOnce.Do(func() {
		embeddedTmpl, embeddedTmplErr = templateNameForFS(postgres.Migrations())
	})
	return embeddedTmpl, embeddedTmplErr
}

// bootstrapTemplate creates and migrates the template database for the
// migration set in fsys under a cluster-wide advisory lock, tolerating the
// cross-process duplicate. The lock is shared by every set, but each set
// writes only its own digest-named template, so sets never touch each other.
func bootstrapTemplate(ctx context.Context, baseURL string, fsys fs.FS) error {
	tmpl, err := templateNameForFS(fsys)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		return fmt.Errorf("connect base db: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", bootstrapLockKey); err != nil {
		return fmt.Errorf("acquire bootstrap lock: %w", err)
	}
	defer func() { _, _ = conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", bootstrapLockKey) }()

	createTemplate := func() error {
		_, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{tmpl}.Sanitize())
		return err
	}
	migrateTemplate := func() error {
		return postgres.MigrateUpFS(fsys, replaceDBName(baseURL, tmpl))
	}
	return bootstrapWith(tmpl, createTemplate, migrateTemplate)
}

// bootstrapWith is the pure, injectable core of bootstrapTemplate: create
// the template, TOLERATING SQLSTATE 42P04 (duplicate_database) so a process
// that lost the cross-process race ADOPTS the already-created template,
// then run migrations (golang-migrate no-ops at head, so re-verifying an
// adopted template is safe). Errors name tmpl, i.e. the migration set.
func bootstrapWith(tmpl string, createTemplate, migrate func() error) error {
	if err := createTemplate(); err != nil {
		if !isDuplicateDatabase(err) {
			return fmt.Errorf("create template db %s: %w", tmpl, err)
		}
		// Adopted an already-bootstrapped template (cross-process race).
	}
	if err := migrate(); err != nil {
		return fmt.Errorf("migrate template db %s: %w", tmpl, err)
	}
	return nil
}

// attachWithRetry runs the container start, retrying on either a docker name
// conflict (isContainerNameConflict) — the first-start race where a sibling
// process won the create — or a stale reuse reference (isStaleContainerRef) —
// where the WithReuseByName handle points at a daemon-evicted container. On a
// name-conflict retry, WithReuseByName re-resolves to the now-existing
// container, converging to a single shared handle; on a stale-ref retry it
// falls through to a fresh create once the dangling id is gone. Any other
// (genuinely-unretryable) error returns immediately.
func attachWithRetry[T any](attempts int, delay time.Duration, run func() (T, error)) (T, error) {
	var zero T
	var lastErr error
	for i := 0; i < attempts; i++ {
		v, err := run()
		if err == nil {
			return v, nil
		}
		if !isContainerNameConflict(err) && !isStaleContainerRef(err) {
			return zero, err
		}
		lastErr = err
		time.Sleep(delay)
	}
	return zero, fmt.Errorf("attach to shared container: name conflict or stale reuse reference persisted after %d attempts: %w", attempts, lastErr)
}

// createWithContentionRetry runs the per-test CREATE DATABASE ... TEMPLATE,
// retrying ONLY on SQLSTATE 55006 (isTemplate1Contention) — transient
// template-in-use contention under concurrency. Any other error returns
// immediately; exhausting the attempts returns a wrapped error.
func createWithContentionRetry(attempts int, delay time.Duration, create func() error) error {
	var lastErr error
	for i := 0; i < attempts; i++ {
		err := create()
		if err == nil {
			return nil
		}
		if !isTemplate1Contention(err) {
			return err
		}
		lastErr = err
		time.Sleep(delay)
	}
	return fmt.Errorf("create from template: contention (55006) persisted after %d attempts: %w", attempts, lastErr)
}

// fataler is the subset of *testing.T that failStart needs, so the skip vs
// fatal routing is unit-testable with a fake.
type fataler interface {
	Helper()
	Skipf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// failStart routes a shared-container start failure: Docker-unavailable
// skips (preserving the old per-package behavior), anything else fatals.
func failStart(tb fataler, err error) {
	tb.Helper()
	if isDockerUnavailable(err) {
		tb.Skipf("Docker not available; skipping integration test: %v", err)
		return
	}
	tb.Fatalf("start shared postgres: %v", err)
}

// replaceDBName rewrites the database path of a Postgres URL, preserving
// host, credentials, and query parameters.
func replaceDBName(baseURL, dbName string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	u.Path = "/" + dbName
	return u.String()
}

// isContainerNameConflict reports whether err is the docker "container
// name is already in use" conflict (HTTP 409) raised when a sibling test
// process won the concurrent create of the shared named container.
func isContainerNameConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "container name") && strings.Contains(msg, "already in use") {
		return true
	}
	return strings.Contains(msg, "status code 409") && strings.Contains(msg, "conflict")
}

// isStaleContainerRef reports whether err is the docker stale-reuse-handle
// shape — "No such container: <id>" — raised when the WithReuseByName
// reference points at a container the daemon has since evicted (#1402,
// PR #1401: `container start: Error response from daemon: No such container:
// b2428...`). Retrying re-creates the evicted container.
func isStaleContainerRef(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no such container")
}

// isDuplicateDatabase reports whether err carries SQLSTATE 42P04
// (duplicate_database) — the cross-process template bootstrap race.
func isDuplicateDatabase(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "42P04"
	}
	return false
}

// isTemplate1Contention reports whether err carries SQLSTATE 55006
// (object_in_use) — the template "is being accessed by other users"
// contention raised by concurrent CREATE DATABASE ... TEMPLATE.
func isTemplate1Contention(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "55006"
	}
	return false
}

// isDockerUnavailable reports whether err is the daemon-absent / cannot
// connect shape, so the helpers can Skip rather than Fatal.
func isDockerUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"cannot connect to the docker daemon",
		"docker: not found",
		"executable file not found",
		"dial unix /var/run/docker.sock",
		"is the docker daemon running",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
