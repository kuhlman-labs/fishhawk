package tracestore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

const (
	rustfsUser = "fishhawk-test"
	rustfsPass = "fishhawk-test-secret-key"
	// rustfs/rustfs replaced the MinIO image after it was deleted from
	// Docker Hub (#3386). Keep this stable release aligned with Compose and Helm.
	rustfsImage = "rustfs/rustfs:1.0.7"
	rustfsPort  = "9000/tcp"
)

// rustfsRunOptions returns the container customizers used to start the shared
// RustFS container. It is pure and needs no Docker, so the shipped container
// configuration is assertable in TestRustfsRunOptions_IncludeAPortResolvingWait.
//
// There is no testcontainers module for RustFS, so the container is started
// with the generic testcontainers.Run and carries NO module default wait
// strategy to preserve — WithWaitStrategy (which REPLACES req.WaitingFor) is
// therefore the correct customizer here, unlike the minio-module era where
// WithAdditionalWaitStrategy was needed to keep the module's default. What
// still matters is #2948: the strategy set MUST carry a port-bearing member. A
// log-only wait (wait.ForLog) never resolves the published port mapping, so
// PortEndpoint = Host()+MappedPort() can fail immediately on Docker Desktop,
// where the published port is served by an asynchronously started proxy. Both
// members below retry MappedPort until the mapping resolves: ForHTTP("/health")
// .WithPort(rustfsPort) proves the S3 API answers (RustFS returns 200 on
// /health once up; `/` returns 503, so it is NOT a usable readiness path), and
// ForListeningPort additionally dials host:port, proving the proxy is serving.
// SkipInternalCheck drops the in-container /bin/sh probe so the strategy
// depends only on the host-side dial.
//
// The RUSTFS_ACCESS_KEY / RUSTFS_SECRET_KEY env is load-bearing too: a
// container started without them falls back to the image's built-in
// rustfsadmin credentials and the static-credential client below would 403.
func rustfsRunOptions() []testcontainers.ContainerCustomizer {
	return []testcontainers.ContainerCustomizer{
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": rustfsUser,
			"RUSTFS_SECRET_KEY": rustfsPass,
		}),
		testcontainers.WithExposedPorts(rustfsPort),
		testcontainers.WithWaitStrategy(
			wait.ForHTTP("/health").WithPort(rustfsPort).WithStartupTimeout(60*time.Second),
			wait.ForListeningPort(rustfsPort).SkipInternalCheck(),
		),
	}
}

// sharedRustFS is process-scoped RustFS state started at most once per package
// process (not the cross-process pgtest reuse — this needs no lease bookkeeping
// and is unaffected by TESTCONTAINERS_RYUK_DISABLED because TestMain terminates
// it deterministically). Collapsing the suite's per-test containers to one
// removes the daemon pressure that opens the port-mapping race.
type sharedRustFSState struct {
	container *testcontainers.DockerContainer
	endpoint  string
	err       error
}

var (
	sharedRustFSOnce sync.Once
	sharedRustFS     sharedRustFSState
)

func resolveSharedRustFS() sharedRustFSState {
	sharedRustFSOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		c, err := testcontainers.Run(ctx, rustfsImage, rustfsRunOptions()...)
		if err != nil {
			// Keep any partially-started container handle so TestMain can
			// terminate it.
			sharedRustFS = sharedRustFSState{container: c, err: err}
			return
		}
		// host:port — the same shape the minio module's ConnectionString
		// produced (it was PortEndpoint(ctx, "9000/tcp", "") under the hood),
		// and the same errdefs.ErrNotFound port-not-found error the
		// rustfsSkipReason classifier keys on when the mapping never resolves.
		endpoint, err := c.PortEndpoint(ctx, rustfsPort, "")
		if err != nil {
			sharedRustFS = sharedRustFSState{container: c, err: err}
			return
		}
		sharedRustFS = sharedRustFSState{container: c, endpoint: endpoint}
	})
	return sharedRustFS
}

// finalExitCode is TestMain's exit-code policy for a shared-container
// termination failure (item A, #2948). A cleanup failure is SURFACED on stderr
// by the caller but MUST NOT escalate a passing suite to a failure: otherwise a
// transient Docker hiccup during Terminate turns tracestore red, which turns
// `scripts/test verify` red, which discards an unrelated package's local fix-up
// — the exact class of failure this issue exists to eliminate (done-means 2). So
// the suite's own exit code is returned unchanged regardless of terminateErr; a
// leaked container is made observable by the stderr line, not by the exit code.
func finalExitCode(testCode int, terminateErr error) int {
	_ = terminateErr // reported on stderr by the caller; never escalates the code.
	return testCode
}

func TestMain(m *testing.M) {
	code := m.Run()
	// Terminate the shared container using a FRESH context — the 90s start
	// context is cancelled by resolveSharedRustFS's defer. Tolerate a nil handle
	// (every test skipped, or the Once stored a start error before a container
	// existed), so a skip host cannot turn a clean skip into a package failure.
	if sharedRustFS.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := sharedRustFS.container.Terminate(ctx)
		cancel()
		// Surface a possible orphan on stderr: with Ryuk disabled (scripts/test
		// sets TESTCONTAINERS_RYUK_DISABLED=true) nothing else reaps this
		// container, so a failed Terminate leaks one. Reporting only — the exit
		// code is decided by finalExitCode, which deliberately does NOT escalate.
		if err != nil {
			fmt.Fprintf(os.Stderr, "tracestore: shared RustFS container terminate failed (possible orphan): %v\n", err)
		}
		code = finalExitCode(code, err)
	}
	os.Exit(code)
}

// bucketLister is the S3 operation waitForS3Ready needs; *s3.Client satisfies it.
type bucketLister interface {
	ListBuckets(ctx context.Context, params *s3.ListBucketsInput, optFns ...func(*s3.Options)) (*s3.ListBucketsOutput, error)
}

type bucketListerFunc func(context.Context) error

func (f bucketListerFunc) ListBuckets(ctx context.Context, _ *s3.ListBucketsInput, _ ...func(*s3.Options)) (*s3.ListBucketsOutput, error) {
	return nil, f(ctx)
}

// s3ReadyRetry is how often waitForS3Ready retries a 503 while RustFS is still
// bringing its S3 API up.
const s3ReadyRetry = 250 * time.Millisecond

// s3ServiceUnavailable reports whether err is S3's 503 ServiceUnavailable.
func s3ServiceUnavailable(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ServiceUnavailable" {
		return true
	}
	var respErr *smithyhttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusServiceUnavailable
}

// waitForS3Ready retries ListBuckets until the S3 API answers, so a test does
// not call CreateBucket in the readiness window where RustFS answers 503
// ServiceUnavailable (#5739). It retries only that transient error and returns
// a clear error when the context deadline passes first.
// A non-503 error returned after the context is done is reported as a readiness
// timeout with its own text omitted.
func waitForS3Ready(ctx context.Context, client bucketLister, retry time.Duration) error {
	var last error
	for {
		_, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
		if err == nil {
			return nil
		}
		unavailable := s3ServiceUnavailable(err)
		if unavailable {
			last = err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return s3ReadinessError(ctxErr, last)
		}
		if !unavailable {
			return fmt.Errorf("list buckets: %w", err)
		}
		select {
		case <-ctx.Done():
			return s3ReadinessError(ctx.Err(), last)
		case <-time.After(retry):
		}
	}
}

func s3ReadinessError(cause, last error) error {
	if last == nil {
		return fmt.Errorf("S3 API did not become ready: %w", cause)
	}
	return fmt.Errorf("S3 API did not become ready: %w (last error: %v)", cause, last)
}

// startRustFS returns an S3 client bound to the shared RustFS container plus a
// fresh per-test bucket (the uuid-suffixed name keeps tests isolated even
// though they share the container). It skips only for the environmental
// preconditions rustfsSkipReason recognises, and fatals on anything else.
func startRustFS(t *testing.T) (*s3.Client, string) {
	t.Helper()

	// FISHHAWK_SKIP_INTEGRATION is an unconditional pre-startup gate: it must be
	// honoured on a healthy Docker host too, so it cannot live only inside the
	// error classifier, which runs only on a startup/endpoint error.
	if os.Getenv("FISHHAWK_SKIP_INTEGRATION") != "" {
		t.Skip(skipMsg("FISHHAWK_SKIP_INTEGRATION is set"))
	}
	// Inside the runner's gate container there is no Docker daemon and the
	// runner provisions only Postgres (#2137), so the start below cannot succeed
	// and its error matches no skip marker: skip by name, before startup.
	if reason, ok := gateContainerSkip(os.Getenv); ok {
		t.Skip(reason)
	}

	shared := resolveSharedRustFS()
	if shared.err != nil {
		if reason, ok := rustfsSkipReason(shared.err); ok {
			t.Skip(reason)
		}
		t.Fatalf("start rustfs: %v", shared.err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(rustfsUser, rustfsPass, ""),
		),
	)
	if err != nil {
		t.Fatalf("aws config: %v", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String("http://" + shared.endpoint)
		// RustFS is addressed path-style (there is no virtual-host DNS for
		// a container); AWS S3 also accepts path-style requests, so this is
		// the safe choice in either environment.
		o.UsePathStyle = true
	})

	// RustFS can answer its health probe before bucket operations work and
	// return 503 ServiceUnavailable to the first CreateBucket (#5739).
	if err := waitForS3Ready(ctx, client, s3ReadyRetry); err != nil {
		t.Fatalf("wait for S3 API readiness: %v", err)
	}

	// Per-test bucket name keeps tests isolated on the shared container.
	bucket := "fishhawk-test-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(bucket),
	}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}

	return client, bucket
}

// skipMsg builds an actionable skip line naming the package, the reason, and
// the operator remedy.
func skipMsg(reason string) string {
	return fmt.Sprintf("tracestore S3 integration suite skipped: %s. "+
		"Check `docker ps` and restart Docker Desktop if the daemon is loaded. See #2948.", reason)
}

// gateContainerSkip reports the pre-startup skip for a run inside the runner's
// gate container (FISHHAWK_GATE_CONTAINER=1, pinned on every container exec):
// no RustFS service is provisioned there (#2137). CI and host-side verify runs
// still exercise the suite.
func gateContainerSkip(getenv func(string) string) (string, bool) {
	if getenv("FISHHAWK_GATE_CONTAINER") != "1" {
		return "", false
	}
	return "tracestore S3 integration suite skipped: running inside the Fishhawk gate container " +
		"(FISHHAWK_GATE_CONTAINER=1), where the runner provisions Postgres only and no RustFS service (#2137); " +
		"CI and the host-side verify still run it.", true
}

// rustfsSkipReason classifies a RustFS container-start / endpoint-resolution
// error into a fail-soft skip. It returns an actionable reason and true for
// exactly the environmental preconditions this suite cannot control, and false
// for everything else so a genuine tracestore regression still fails. It is
// reached ONLY from the container-start / endpoint path in startRustFS, never
// from an S3 operation.
func rustfsSkipReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	// (a) explicit opt-out. Also honoured as a pre-startup gate in startRustFS.
	if os.Getenv("FISHHAWK_SKIP_INTEGRATION") != "" {
		return skipMsg("FISHHAWK_SKIP_INTEGRATION is set"), true
	}
	msg := strings.ToLower(err.Error())
	// (b) Docker daemon unreachable.
	for _, marker := range []string{
		"cannot connect to the docker daemon",
		"docker: not found",
		"executable file not found",
		"dial unix /var/run/docker.sock",
	} {
		if strings.Contains(msg, marker) {
			return skipMsg("Docker daemon unreachable: " + marker), true
		}
	}
	// (c) the published-port mapping never appeared — the #2948 shape. The real
	// error is errdefs.ErrNotFound.WithMessage(`port "9000/tcp" not found`)
	// (docker.go PortEndpoint). Require the CONJUNCTION of the sentinel AND the
	// port-naming message, NOT errors.Is alone: ErrNotFound is a GENERIC
	// not-found sentinel (also raised for a missing image, container, or
	// network), so matching it alone would silently skip the whole suite on an
	// unrelated Docker not-found.
	portNotFound := strings.Contains(msg, `port "9000/tcp" not found`)
	if errors.Is(err, errdefs.ErrNotFound) && portNotFound {
		return skipMsg(`RustFS published port "9000/tcp" not found (errdefs.ErrNotFound); ` +
			`the Docker Desktop port proxy never resolved the mapping`), true
	}
	// A bare port-not-found string carrying no sentinel is strictly narrower and
	// still unambiguously ours.
	if portNotFound {
		return skipMsg(`RustFS published port "9000/tcp" not found; ` +
			`the Docker Desktop port proxy never resolved the mapping`), true
	}
	return "", false
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// readinessTestClient builds an S3 client against a plain HTTP test server with
// SDK retries disabled, so each call reaches the server exactly once.
func readinessTestClient(t *testing.T, endpoint string) *s3.Client {
	t.Helper()
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "")),
		config.WithRetryMaxAttempts(1),
	)
	if err != nil {
		t.Fatalf("aws config: %v", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
}

// readinessServer answers 503 ServiceUnavailable for the first unavailable
// calls, then returns a successful empty response for every operation.
func readinessServer(unavailable int32) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		if n <= unavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>ServiceUnavailable</Code><Message>Service Unavailable</Message></Error>`)
			return
		}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets></Buckets></ListAllMyBucketsResult>`)
	}))
	return srv, &calls
}

func requireS3ReadinessError(t *testing.T, err, cause, last error) {
	t.Helper()
	const prefix = "S3 API did not become ready"
	if err == nil || !strings.HasPrefix(err.Error(), prefix) {
		t.Fatalf("waitForS3Ready error = %v, want prefix %q", err, prefix)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("waitForS3Ready error = %v, want wrapped %v", err, cause)
	}
	want := prefix + ": " + cause.Error()
	if last != nil {
		want += fmt.Sprintf(" (last error: %v)", last)
	}
	if err.Error() != want {
		t.Fatalf("waitForS3Ready diagnostic = %q, want %q", err, want)
	}
}

func TestWaitForS3ReadyRetriesServiceUnavailable(t *testing.T) {
	const deadline = 60 * time.Millisecond
	const retry = 10 * time.Millisecond
	t.Run("wait retries and succeeds", func(t *testing.T) {
		srv, calls := readinessServer(2)
		defer srv.Close()
		client := readinessTestClient(t, srv.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := waitForS3Ready(ctx, client, 10*time.Millisecond); err != nil {
			t.Fatalf("waitForS3Ready: %v", err)
		}
		if got := calls.Load(); got < 3 {
			t.Fatalf("ListBuckets calls = %d, want at least 3", got)
		}
		if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("ready-test")}); err != nil {
			t.Fatalf("CreateBucket after readiness wait: %v", err)
		}
	})
	t.Run("no wait fails on first 503", func(t *testing.T) {
		srv, _ := readinessServer(1)
		defer srv.Close()
		client := readinessTestClient(t, srv.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("ready-test")})
		if err == nil || !s3ServiceUnavailable(err) {
			t.Fatalf("CreateBucket without readiness wait = %v, want 503 ServiceUnavailable", err)
		}
	})
	t.Run("deadline_during_http_call", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()
		// Close active connections first so any blocked handler can exit.
		defer srv.CloseClientConnections()
		client := readinessTestClient(t, srv.URL)
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		err := waitForS3Ready(ctx, client, retry)
		requireS3ReadinessError(t, err, context.DeadlineExceeded, nil)
	})

	first503 := &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "first 503"}
	latest503 := &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "latest 503"}
	t.Run("deadline_returns_a_clear_error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(deadline))
			defer cancel()
			calls := 0
			client := bucketListerFunc(func(context.Context) error {
				calls++
				return first503
			})
			err := waitForS3Ready(ctx, client, timescale.D(2*deadline))
			if calls != 1 {
				t.Fatalf("ListBuckets calls = %d, want 1", calls)
			}
			requireS3ReadinessError(t, err, context.DeadlineExceeded, first503)
		})
	})
	t.Run("deadline_during_first_call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(deadline))
			defer cancel()
			calls := 0
			client := bucketListerFunc(func(ctx context.Context) error {
				calls++
				if err := ctx.Err(); err != nil {
					t.Fatalf("ListBuckets call %d entered with context error %v", calls, err)
				}
				<-ctx.Done()
				return fmt.Errorf("request expired: %w", ctx.Err())
			})
			err := waitForS3Ready(ctx, client, timescale.D(retry))
			if calls != 1 {
				t.Fatalf("ListBuckets calls = %d, want 1", calls)
			}
			requireS3ReadinessError(t, err, context.DeadlineExceeded, nil)
		})
	})
	t.Run("deadline_during_call_after_503", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), timescale.D(deadline))
			defer cancel()
			calls := 0
			client := bucketListerFunc(func(ctx context.Context) error {
				calls++
				if err := ctx.Err(); err != nil {
					t.Fatalf("ListBuckets call %d entered with context error %v", calls, err)
				}
				switch calls {
				case 1:
					return first503
				case 2:
					return latest503
				}
				<-ctx.Done()
				return errors.New("transport failed")
			})
			err := waitForS3Ready(ctx, client, timescale.D(retry))
			if calls != 3 {
				t.Fatalf("ListBuckets calls = %d, want 3", calls)
			}
			requireS3ReadinessError(t, err, context.DeadlineExceeded, latest503)
		})
	})
	t.Run("canceled_during_503", func(t *testing.T) {
		// Characterization test for cancellation inside a call that returns 503.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		client := bucketListerFunc(func(context.Context) error {
			calls++
			cancel()
			return first503
		})
		err := waitForS3Ready(ctx, client, timescale.D(retry))
		if calls != 1 {
			t.Fatalf("ListBuckets calls = %d, want 1", calls)
		}
		requireS3ReadinessError(t, err, context.Canceled, first503)
	})

	sentinel := errors.New("sentinel ListBuckets error")
	for _, tc := range []struct {
		name string
		errs []error
	}{
		{name: "live_non_503", errs: []error{sentinel}},
		{name: "live_non_503_after_503", errs: []error{first503, sentinel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), timescale.D(deadline))
				defer cancel()
				calls := 0
				client := bucketListerFunc(func(context.Context) error {
					if calls == len(tc.errs) {
						t.Fatalf("unexpected ListBuckets call %d", calls+1)
					}
					err := tc.errs[calls]
					calls++
					return err
				})
				err := waitForS3Ready(ctx, client, timescale.D(retry))
				if calls != len(tc.errs) {
					t.Fatalf("ListBuckets calls = %d, want %d", calls, len(tc.errs))
				}
				if err := ctx.Err(); err != nil {
					t.Fatalf("context error after ListBuckets = %v, want live context", err)
				}
				if err == nil || !strings.HasPrefix(err.Error(), "list buckets: ") {
					t.Fatalf("waitForS3Ready error = %v, want prefix %q", err, "list buckets: ")
				}
				if !errors.Is(err, sentinel) {
					t.Fatalf("waitForS3Ready error = %v, want wrapped sentinel %v", err, sentinel)
				}
			})
		})
	}
}

// --- Pure unit tests of types ---

func TestVariant_Valid(t *testing.T) {
	cases := map[tracestore.Variant]bool{
		tracestore.VariantRaw:      true,
		tracestore.VariantRedacted: true,
		"unknown":                  false,
		"":                         false,
	}
	for v, want := range cases {
		if got := v.Valid(); got != want {
			t.Errorf("Variant(%q).Valid() = %v, want %v", v, got, want)
		}
	}
}

func TestBundleRef_Key(t *testing.T) {
	runID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	hash := strings.Repeat("a", 64)
	ref := tracestore.BundleRef{
		RunID:       runID,
		Variant:     tracestore.VariantRedacted,
		ContentHash: hash,
	}
	want := fmt.Sprintf("%s/redacted/%s.jsonl.gz", runID, hash)
	if got := ref.Key(); got != want {
		t.Errorf("Key() = %q, want %q", got, want)
	}
}

func TestBundleRef_Validate(t *testing.T) {
	good := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRaw,
		ContentHash: strings.Repeat("a", 64),
	}
	if err := good.Validate(); err != nil {
		t.Errorf("good ref validates with err = %v", err)
	}

	cases := []struct {
		name string
		ref  tracestore.BundleRef
	}{
		{"zero RunID", tracestore.BundleRef{Variant: tracestore.VariantRaw, ContentHash: strings.Repeat("a", 64)}},
		{"bad Variant", tracestore.BundleRef{RunID: uuid.New(), Variant: "weird", ContentHash: strings.Repeat("a", 64)}},
		{"short ContentHash", tracestore.BundleRef{RunID: uuid.New(), Variant: tracestore.VariantRaw, ContentHash: "short"}},
		{"empty ContentHash", tracestore.BundleRef{RunID: uuid.New(), Variant: tracestore.VariantRaw, ContentHash: ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.ref.Validate(); err == nil {
				t.Errorf("expected error for %s; got none", tc.name)
			}
		})
	}
}

// --- RustFS-backed integration tests ---

func TestS3_PutAndGetRoundTrip(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	body := []byte("dummy gzipped trace payload")
	ref := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRaw,
		ContentHash: sha256Hex(body),
	}
	if err := store.Put(context.Background(), ref, bytes.NewReader(body)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, err := store.Get(context.Background(), ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("round-trip mismatch")
	}
}

func TestS3_Get_NotFound(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	ref := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRedacted,
		ContentHash: sha256Hex([]byte("not stored")),
	}
	_, err := store.Get(context.Background(), ref)
	if !errors.Is(err, tracestore.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestS3_Stat_NotFound(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	ref := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRaw,
		ContentHash: sha256Hex([]byte("not stored")),
	}
	_, err := store.Stat(context.Background(), ref)
	if !errors.Is(err, tracestore.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestS3_StatReturnsSizeAndETag(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	body := []byte("0123456789abcdef")
	ref := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRaw,
		ContentHash: sha256Hex(body),
	}
	if err := store.Put(context.Background(), ref, bytes.NewReader(body)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	stat, err := store.Stat(context.Background(), ref)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if stat.Size != int64(len(body)) {
		t.Errorf("Size = %d, want %d", stat.Size, len(body))
	}
	if stat.ETag == "" {
		t.Error("ETag should be set")
	}
	if stat.LastModified.IsZero() {
		t.Error("LastModified should be set")
	}
}

func TestS3_Put_DedupsIdenticalContent(t *testing.T) {
	// Putting byte-identical bundles a second time should be a no-op
	// at the API level: same key (content-addressed), same bytes,
	// Get returns the same content.
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	body := []byte("identical bytes")
	ref := tracestore.BundleRef{
		RunID:       uuid.New(),
		Variant:     tracestore.VariantRaw,
		ContentHash: sha256Hex(body),
	}
	for i := 0; i < 3; i++ {
		if err := store.Put(context.Background(), ref, bytes.NewReader(body)); err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
	}
	rc, err := store.Get(context.Background(), ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if !bytes.Equal(got, body) {
		t.Errorf("after dedup: content mismatch")
	}
}

func TestS3_ListReturnsBundlesUnderRun(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	runID := uuid.New()
	otherRun := uuid.New()
	bundles := []struct {
		runID   uuid.UUID
		variant tracestore.Variant
		body    []byte
	}{
		{runID, tracestore.VariantRaw, []byte("run1 raw")},
		{runID, tracestore.VariantRedacted, []byte("run1 redacted")},
		{runID, tracestore.VariantRaw, []byte("run1 raw v2")},
		{otherRun, tracestore.VariantRaw, []byte("run2 raw")},
	}
	for _, b := range bundles {
		ref := tracestore.BundleRef{
			RunID:       b.runID,
			Variant:     b.variant,
			ContentHash: sha256Hex(b.body),
		}
		if err := store.Put(context.Background(), ref, bytes.NewReader(b.body)); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}

	got, err := store.List(context.Background(), runID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("got %d bundles for runID, want 3 (others should be filtered): %v", len(got), got)
	}
	for _, ref := range got {
		if ref.RunID != runID {
			t.Errorf("ref %v leaked from a different run", ref)
		}
	}
}

func TestS3_List_IgnoresForeignObjects(t *testing.T) {
	// An object whose key doesn't fit the canonical layout (e.g.
	// dropped there by an unrelated process) should be ignored by
	// List rather than returned as a half-broken BundleRef.
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)
	runID := uuid.New()

	body := []byte("legit bundle")
	canonical := tracestore.BundleRef{
		RunID:       runID,
		Variant:     tracestore.VariantRaw,
		ContentHash: sha256Hex(body),
	}
	if err := store.Put(context.Background(), canonical, bytes.NewReader(body)); err != nil {
		t.Fatalf("Put canonical: %v", err)
	}

	// Direct PUT under the same run prefix with a non-canonical key.
	foreignKey := runID.String() + "/something/else.txt"
	_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(foreignKey),
		Body:   bytes.NewReader([]byte("foreign")),
	})
	if err != nil {
		t.Fatalf("put foreign: %v", err)
	}

	got, err := store.List(context.Background(), runID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("List returned %d, want 1 (foreign should be filtered): %v", len(got), got)
	}
}

func TestS3_List_ZeroRunIDRejected(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	if _, err := store.List(context.Background(), uuid.Nil); err == nil {
		t.Fatal("List with zero RunID should error")
	}
}

func TestS3_Operations_RejectInvalidRef(t *testing.T) {
	client, bucket := startRustFS(t)
	store := tracestore.NewS3Storage(client, bucket)

	bad := tracestore.BundleRef{} // all-zero, fails Validate

	if err := store.Put(context.Background(), bad, bytes.NewReader([]byte{})); err == nil {
		t.Error("Put should reject bad ref")
	}
	if _, err := store.Get(context.Background(), bad); err == nil {
		t.Error("Get should reject bad ref")
	}
	if _, err := store.Stat(context.Background(), bad); err == nil {
		t.Error("Stat should reject bad ref")
	}
}

// --- Done-means and fail-soft classifier tests (no Docker required) ---

// flattenStrategies walks a wait strategy tree, recursing into the exported
// *wait.MultiStrategy.Strategies, returning every leaf strategy.
func flattenStrategies(s wait.Strategy) []wait.Strategy {
	if s == nil {
		return nil
	}
	if ms, ok := s.(*wait.MultiStrategy); ok {
		var out []wait.Strategy
		for _, inner := range ms.Strategies {
			out = append(out, flattenStrategies(inner)...)
		}
		return out
	}
	return []wait.Strategy{s}
}

// strategyResolvesPort reports whether a leaf wait strategy resolves the
// published port mapping (retries MappedPort until it appears — the #2948 fix).
// A *wait.HostPortStrategy always does. A *wait.HTTPStrategy does so ONLY when it
// carries a port: a portless HTTP wait probes a default port and is NOT proof
// the published mapping resolved, so counting it would let a portless HTTP wait
// satisfy the requirement vacuously. This is the guard counterfactual (b)
// reverts; it is shared by the main test and the portless-HTTP sub-case so a
// revert to an unconditional `havePort = true` reddens the sub-case (item B).
func strategyResolvesPort(s wait.Strategy) bool {
	switch v := s.(type) {
	case *wait.HostPortStrategy:
		return v.Port != ""
	case *wait.HTTPStrategy:
		// nat.Port.Port() returns "" for a zero-value (no port set).
		return v.Port.Port() != ""
	default:
		return false
	}
}

// TestRustfsRunOptions_IncludeAPortResolvingWait is the done-means test: the
// change's correctness is configuration, not compilation, so presence-of-touch
// proves nothing. It applies the shipped rustfsRunOptions() customizers to a
// bare request and asserts the SHIPPED container configuration: at least one
// port-resolving wait strategy is present (a portless-HTTP-only config fails it
// — the #2948 trap), the S3 port is declared exposed (otherwise no mapping can
// ever resolve), and the RUSTFS_ACCESS_KEY / RUSTFS_SECRET_KEY env is set (a
// container started without them serves the image's built-in rustfsadmin
// credentials and the static-credential client would 403). There is no module
// default to preserve any more, so the minio-era seeded-log APPEND assertion is
// gone. It needs no Docker, so it runs everywhere including CI.
//
// The portless-HTTP sub-case pins the strategyResolvesPort guard (item B, #2948).
// Counterfactual (b) — reverting that guard's HTTPStrategy arm to an
// unconditional `return true` — is observed RED on the sub-case, while the
// parent test's own assertions stay GREEN under that revert (the shipped config
// carries no portless HTTP wait), which is exactly why the sub-case is required
// to make the guard falsifiable.
func TestRustfsRunOptions_IncludeAPortResolvingWait(t *testing.T) {
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Env: map[string]string{},
		},
	}
	for _, opt := range rustfsRunOptions() {
		if err := opt.Customize(&req); err != nil {
			t.Fatalf("customize: %v", err)
		}
	}

	strategies := flattenStrategies(req.WaitingFor)
	if len(strategies) == 0 {
		t.Fatal("no wait strategy present after applying options")
	}

	var havePort bool
	for _, s := range strategies {
		if strategyResolvesPort(s) {
			havePort = true
		}
	}
	if !havePort {
		t.Error("no port-resolving wait strategy present (*wait.HostPortStrategy or *wait.HTTPStrategy with a port)")
	}

	var exposed bool
	for _, p := range req.ExposedPorts {
		if p == rustfsPort {
			exposed = true
		}
	}
	if !exposed {
		t.Errorf("exposed ports %v do not include %s; the S3 port mapping can never resolve", req.ExposedPorts, rustfsPort)
	}

	if got := req.Env["RUSTFS_ACCESS_KEY"]; got != rustfsUser {
		t.Errorf("RUSTFS_ACCESS_KEY = %q, want %q; the static-credential client would 403", got, rustfsUser)
	}
	if got := req.Env["RUSTFS_SECRET_KEY"]; got != rustfsPass {
		t.Errorf("RUSTFS_SECRET_KEY = %q, want %q; the static-credential client would 403", got, rustfsPass)
	}

	// Sub-case (item B, #2948): a PORTLESS HTTP wait must NOT count as
	// port-resolving. The shipped configuration contains no portless HTTP wait,
	// so the strategyResolvesPort guard is otherwise unfalsifiable and a revert
	// to an unconditional true would redden no test. Apply the shipped options,
	// then APPEND a portless wait.ForHTTP("/health") alongside them, and assert
	// the port requirement is satisfied only by the port-bearing members
	// (the ForListeningPort HostPortStrategy and the WithPort HTTP wait) — never
	// by the portless HTTP wait.
	t.Run("portless HTTP wait does not satisfy the port requirement", func(t *testing.T) {
		req := testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Env: map[string]string{},
			},
		}
		opts := append(rustfsRunOptions(),
			testcontainers.WithAdditionalWaitStrategy(wait.ForHTTP("/health")),
		)
		for _, opt := range opts {
			if err := opt.Customize(&req); err != nil {
				t.Fatalf("customize: %v", err)
			}
		}

		var portFromBearing, sawPortlessHTTP, portlessHTTPResolvesPort bool
		for _, s := range flattenStrategies(req.WaitingFor) {
			switch v := s.(type) {
			case *wait.HostPortStrategy:
				if strategyResolvesPort(s) {
					portFromBearing = true
				}
			case *wait.HTTPStrategy:
				if v.Port.Port() == "" {
					sawPortlessHTTP = true
					if strategyResolvesPort(s) {
						portlessHTTPResolvesPort = true
					}
				} else if strategyResolvesPort(s) {
					portFromBearing = true
				}
			}
		}

		if !sawPortlessHTTP {
			t.Fatal("fixture lost the seeded portless HTTP wait; the assertion would be vacuous")
		}
		if portlessHTTPResolvesPort {
			t.Error(`a portless HTTP wait must not count as port-resolving; the guard v.Port.Port() != "" was bypassed`)
		}
		if !portFromBearing {
			t.Error("expected a port-bearing member (ForListeningPort or ForHTTP.WithPort) to satisfy the port requirement")
		}
	})
}

// TestRustfsPreSkip_GateContainer pins the gate-container pre-startup skip
// (#2137) and its negative controls.
func TestRustfsPreSkip_GateContainer(t *testing.T) {
	reason, ok := gateContainerSkip(func(k string) string {
		if k == "FISHHAWK_GATE_CONTAINER" {
			return "1"
		}
		return ""
	})
	if !ok {
		t.Fatal("expected a pre-startup skip inside the gate container")
	}
	if !strings.Contains(reason, "gate container") || !strings.Contains(reason, "FISHHAWK_GATE_CONTAINER=1") {
		t.Errorf("reason %q should name the gate container marker", reason)
	}
	for _, v := range []string{"", "0", "true"} {
		if _, ok := gateContainerSkip(func(string) string { return v }); ok {
			t.Errorf("FISHHAWK_GATE_CONTAINER=%q skipped; only the runner's exact pin 1 may", v)
		}
	}
}

// TestRustfsSkipReason asserts one case per named branch of the fail-soft
// classifier, plus the negative controls, so the skip cannot mask a genuine
// tracestore regression. It asserts on the returned reason text, not only the
// bool.
func TestRustfsSkipReason(t *testing.T) {
	t.Run("FISHHAWK_SKIP_INTEGRATION set", func(t *testing.T) {
		t.Setenv("FISHHAWK_SKIP_INTEGRATION", "1")
		reason, ok := rustfsSkipReason(errors.New("anything at all"))
		if !ok {
			t.Fatal("expected skip when FISHHAWK_SKIP_INTEGRATION is set")
		}
		if !strings.Contains(reason, "FISHHAWK_SKIP_INTEGRATION") {
			t.Errorf("reason %q should name the flag", reason)
		}
	})

	// Ensure the flag is unset for the error-based cases (the test binary may be
	// invoked with it set).
	t.Setenv("FISHHAWK_SKIP_INTEGRATION", "")

	dockerMarkers := []string{
		"cannot connect to the docker daemon",
		"docker: not found",
		"executable file not found",
		"dial unix /var/run/docker.sock",
	}
	for _, marker := range dockerMarkers {
		t.Run("docker unavailable: "+marker, func(t *testing.T) {
			reason, ok := rustfsSkipReason(fmt.Errorf("run rustfs: %s", marker))
			if !ok {
				t.Fatalf("expected skip for docker-unavailable marker %q", marker)
			}
			if !strings.Contains(strings.ToLower(reason), marker) {
				t.Errorf("reason %q should name the marker %q", reason, marker)
			}
		})
	}

	t.Run("errdefs.ErrNotFound port-not-found", func(t *testing.T) {
		err := fmt.Errorf("connection string: %w",
			errdefs.ErrNotFound.WithMessage(`port "9000/tcp" not found`))
		reason, ok := rustfsSkipReason(err)
		if !ok {
			t.Fatal("expected skip for errdefs.ErrNotFound-wrapped port-not-found")
		}
		// The errdefs branch must be the one that fired (distinct reason text),
		// so deleting it and falling through to the bare-string branch is
		// observable.
		if !strings.Contains(reason, `port "9000/tcp" not found`) {
			t.Errorf("reason %q should name the port", reason)
		}
		if !strings.Contains(reason, "errdefs.ErrNotFound") {
			t.Errorf("reason %q should name the errdefs sentinel branch", reason)
		}
	})

	t.Run("bare port-not-found string", func(t *testing.T) {
		reason, ok := rustfsSkipReason(errors.New(`port "9000/tcp" not found`))
		if !ok {
			t.Fatal("expected skip for bare port-not-found string")
		}
		if !strings.Contains(reason, `port "9000/tcp" not found`) {
			t.Errorf("reason %q should name the port", reason)
		}
	})

	// Negative controls: the fail-soft must NOT swallow these.
	t.Run("errdefs.ErrNotFound unrelated message does not skip", func(t *testing.T) {
		// The exact hole C1 closes: ErrNotFound is a generic sentinel raised for
		// a missing image/container/network too.
		err := errdefs.ErrNotFound.WithMessage("No such image: rustfs/rustfs:latest")
		if reason, ok := rustfsSkipReason(err); ok {
			t.Errorf("ErrNotFound with an unrelated message must not skip; got reason %q", reason)
		}
	})

	t.Run("errdefs.ErrNotFound different port does not skip", func(t *testing.T) {
		// Pins the port-specific narrowness: the conjunction keys on the 9000/tcp
		// message, so a not-found naming a DIFFERENT port (e.g. postgres 5432)
		// must fall through and fatal, not be swallowed as ours.
		err := errdefs.ErrNotFound.WithMessage(`port "5432/tcp" not found`)
		if reason, ok := rustfsSkipReason(err); ok {
			t.Errorf("ErrNotFound naming a different port must not skip; got reason %q", reason)
		}
	})

	t.Run("unrelated S3 error does not skip", func(t *testing.T) {
		if reason, ok := rustfsSkipReason(errors.New("NoSuchBucket: the specified bucket does not exist")); ok {
			t.Errorf("unrelated S3 error must not skip; got reason %q", reason)
		}
	})

	t.Run("plain error does not skip", func(t *testing.T) {
		if reason, ok := rustfsSkipReason(errors.New("boom")); ok {
			t.Errorf("plain error must not skip; got reason %q", reason)
		}
	})
}

// TestFinalExitCode_TerminateFailureDoesNotEscalate pins item A (#2948): a
// shared-container termination failure must NOT turn a passing suite red, so a
// transient Docker cleanup hiccup cannot discard an unrelated package's fix-up.
//
// Counterfactual (a) — restoring the escalation inside finalExitCode:
//
//	func finalExitCode(testCode int, terminateErr error) int {
//	    if terminateErr != nil && testCode == 0 { return 1 }
//	    return testCode
//	}
//
// observed RED:
//
//	--- FAIL: TestFinalExitCode_TerminateFailureDoesNotEscalate (0.00s)
//	    s3_test.go:794: terminate failure must not escalate a passing suite: got exit 1, want 0
func TestFinalExitCode_TerminateFailureDoesNotEscalate(t *testing.T) {
	if got := finalExitCode(0, errors.New("terminate boom")); got != 0 {
		t.Errorf("terminate failure must not escalate a passing suite: got exit %d, want 0", got)
	}
	if got := finalExitCode(1, nil); got != 1 {
		t.Errorf("existing failure code must be preserved: got %d, want 1", got)
	}
	if got := finalExitCode(2, errors.New("terminate boom")); got != 2 {
		t.Errorf("existing failure code must survive a concurrent terminate error: got %d, want 2", got)
	}
}
