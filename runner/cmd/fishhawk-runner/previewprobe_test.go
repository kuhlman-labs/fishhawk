package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testExpectedSHA = "abc1234def5678901234567890123456789012ab"

// healthzServer serves a fixed /healthz body and counts hits.
func healthzServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

// hostOf strips the scheme off an httptest server URL, yielding the
// scheme-less egress-host grammar the probe consumes.
func hostOf(ts *httptest.Server) string {
	return strings.TrimPrefix(strings.TrimPrefix(ts.URL, "http://"), "https://")
}

// closedPortHost returns a loopback host:port with nothing listening.
func closedPortHost(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := l.Addr().String()
	_ = l.Close()
	return host
}

// (a) matching git_sha → verified.
func TestProbeTargetIdentity_Verified(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	res := probeTargetIdentity(context.Background(), hostOf(ts), testExpectedSHA)
	if res.outcome != probeVerified {
		t.Fatalf("outcome = %s (%s), want verified", res.outcome, res.detail)
	}
	if res.gitSHA != "abc1234" {
		t.Errorf("gitSHA = %q, want abc1234", res.gitSHA)
	}
}

// (b) mismatched git_sha → stale, detail carries expected vs got + URL.
func TestProbeTargetIdentity_StaleMismatch(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"1111111"}`)
	res := probeTargetIdentity(context.Background(), hostOf(ts), testExpectedSHA)
	if res.outcome != probeStale {
		t.Fatalf("outcome = %s (%s), want stale", res.outcome, res.detail)
	}
	for _, want := range []string{testExpectedSHA, `"1111111"`, ts.URL} {
		if !strings.Contains(res.detail, want) {
			t.Errorf("detail %q missing %q", res.detail, want)
		}
	}
}

// (c) '-dirty'-suffixed git_sha → stale even when the prefix matches:
// a dirty build is not the committed merge candidate (fail closed).
func TestProbeTargetIdentity_StaleDirty(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234-dirty"}`)
	res := probeTargetIdentity(context.Background(), hostOf(ts), testExpectedSHA)
	if res.outcome != probeStale {
		t.Fatalf("outcome = %s (%s), want stale for a dirty build", res.outcome, res.detail)
	}
	if !strings.Contains(res.detail, "dirty") {
		t.Errorf("detail %q should name the dirty build", res.detail)
	}
}

// (d) connection refused on both schemes → unreachable.
func TestProbeTargetIdentity_Unreachable(t *testing.T) {
	res := probeTargetIdentity(context.Background(), closedPortHost(t), testExpectedSHA)
	if res.outcome != probeUnreachable {
		t.Fatalf("outcome = %s (%s), want unreachable", res.outcome, res.detail)
	}
}

// (e) reachable but no comparable build identity → unverifiable, per shape.
func TestProbeTargetIdentity_Unverifiable(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"missing git_sha field", 200, `{"status":"ok"}`},
		{"unknown git_sha", 200, `{"git_sha":"unknown"}`},
		{"empty git_sha", 200, `{"git_sha":""}`},
		{"too-short git_sha", 200, `{"git_sha":"abc12"}`},
		{"non-JSON body", 200, `<html>ok</html>`},
		{"non-200 status", 503, `{"git_sha":"abc1234"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := healthzServer(t, tc.status, tc.body)
			res := probeTargetIdentity(context.Background(), hostOf(ts), testExpectedSHA)
			if res.outcome != probeUnverifiable {
				t.Fatalf("outcome = %s (%s), want unverifiable", res.outcome, res.detail)
			}
		})
	}
}

// (f) empty expected SHA (older backend) → unverifiable without dialing.
func TestProbeTargetIdentity_EmptyExpectedSHA(t *testing.T) {
	ts, hits := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	res := probeTargetIdentity(context.Background(), hostOf(ts), "")
	if res.outcome != probeUnverifiable {
		t.Fatalf("outcome = %s (%s), want unverifiable on empty expectation", res.outcome, res.detail)
	}
	if hits.Load() != 0 {
		t.Errorf("probe dialed the target %d times despite no expectation", hits.Load())
	}
}

// (g) scheme order: http first for loopback/IP-literal hosts, https first
// otherwise.
func TestProbeSchemeOrder(t *testing.T) {
	cases := []struct {
		host  string
		first string
	}{
		{"localhost:8090", "http"},
		{"127.0.0.1:8080", "http"},
		{"[::1]:8080", "http"},
		{"10.0.0.7", "http"},
		{"preview.internal:8443", "https"},
		{"app.fishhawk.example", "https"},
	}
	for _, tc := range cases {
		order := probeSchemeOrder(tc.host)
		if len(order) != 2 || order[0] == order[1] {
			t.Fatalf("%s: order = %v, want both schemes once", tc.host, order)
		}
		if order[0] != tc.first {
			t.Errorf("%s: first scheme = %s, want %s", tc.host, order[0], tc.first)
		}
	}
}

// (g) fallback behavior: an IP-literal host tries http first; when the
// listener is TLS the plain-HTTP attempt cannot verify, and the https
// fallback must win with the real answer.
func TestProbeTargetIdentity_HTTPSFallback(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"git_sha":"abc1234"}`)
	}))
	t.Cleanup(ts.Close)

	orig := probeHTTPClient
	probeHTTPClient = ts.Client() // trusts the httptest certificate
	t.Cleanup(func() { probeHTTPClient = orig })

	res := probeTargetIdentity(context.Background(), hostOf(ts), testExpectedSHA)
	if res.outcome != probeVerified {
		t.Fatalf("outcome = %s (%s), want verified via https fallback", res.outcome, res.detail)
	}
	if !strings.Contains(res.detail, "https://") {
		t.Errorf("detail %q should carry the https URL that verified", res.detail)
	}
}

// --- provision / teardown command execution ---------------------------------

// markerPath returns a temp path a hook command can write to prove it ran.
func markerPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "marker")
}

func TestRunPreviewCommand_EnvAndSuccess(t *testing.T) {
	marker := markerPath(t)
	cmd := `printf '%s %s' "$FISHHAWK_PREVIEW_SHA" "$FISHHAWK_PREVIEW_TARGET_HOST" > ` + marker
	if err := runPreviewCommand(context.Background(), cmd, testExpectedSHA, "localhost:8090", "", 30*time.Second, nil); err != nil {
		t.Fatalf("runPreviewCommand: %v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if want := testExpectedSHA + " localhost:8090"; string(got) != want {
		t.Errorf("hook env = %q, want %q", got, want)
	}
}

// (g2) The hook — which builds and runs untrusted merge-candidate code — must
// NOT inherit the runner's secrets (#1569 security fixup): runPreviewCommand
// hands it the default-deny sanitizedGateEnv, so a runner secret (whether on
// the explicit denylist or dropped by omission) is absent while PATH survives
// for the Go build the hook performs.
func TestRunPreviewCommand_StripsRunnerSecrets(t *testing.T) {
	t.Setenv("FISHHAWK_API_TOKEN", "denylisted-secret") // explicit denylist
	t.Setenv("SOME_UNLISTED_SECRET", "omitted-secret")  // dropped by default-deny
	marker := markerPath(t)
	cmd := `printf '%s|%s|%s' "$FISHHAWK_API_TOKEN" "$SOME_UNLISTED_SECRET" "$PATH" > ` + marker
	if err := runPreviewCommand(context.Background(), cmd, testExpectedSHA, "h", "", 30*time.Second, nil); err != nil {
		t.Fatalf("runPreviewCommand: %v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.SplitN(string(got), "|", 3)
	if len(fields) != 3 {
		t.Fatalf("marker = %q, want three |-separated fields", got)
	}
	if fields[0] != "" || fields[1] != "" {
		t.Errorf("hook saw runner secrets FISHHAWK_API_TOKEN=%q SOME_UNLISTED_SECRET=%q, want both empty", fields[0], fields[1])
	}
	if fields[2] == "" {
		t.Error("hook PATH is empty; the Go build the hook runs would break")
	}
}

// (h) non-zero exit → error carrying exit code and output tail.
func TestRunPreviewCommand_NonZeroExit(t *testing.T) {
	err := runPreviewCommand(context.Background(), "echo boom-tail; exit 3", testExpectedSHA, "h", "", 30*time.Second, nil)
	if err == nil {
		t.Fatal("want error on exit 3")
	}
	if !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "boom-tail") {
		t.Errorf("error %q must carry exit code and output tail", err)
	}
}

func TestRunPreviewCommand_Timeout(t *testing.T) {
	err := runPreviewCommand(context.Background(), "sleep 5", testExpectedSHA, "h", "", 100*time.Millisecond, nil)
	if err == nil {
		t.Fatal("want error on timeout")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error %q should name the timeout", err)
	}
}

// dir != "" → the hook runs with cmd.Dir set, so a RELATIVE output path
// resolves against dir (the operator's dispatch checkout), not the runner
// process cwd (#1746). Asserted via a relative marker file rather than
// macOS-symlink-sensitive `pwd`.
func TestRunPreviewCommand_RunsInHookDir(t *testing.T) {
	dir := t.TempDir()
	if err := runPreviewCommand(context.Background(), "printf ok > marker.txt", testExpectedSHA, "h", dir, 30*time.Second, nil); err != nil {
		t.Fatalf("runPreviewCommand: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "marker.txt"))
	if err != nil {
		t.Fatalf("marker not written in hook dir: %v", err)
	}
	if string(got) != "ok" {
		t.Errorf("marker = %q, want %q", got, "ok")
	}
}

// dir == "" → the hook falls back to the runner process cwd (an empty
// cmd.Dir is os/exec's process-cwd default), preserving the pre-#1746
// behavior. Guards the empty-dir fallback against regression.
func TestRunPreviewCommand_EmptyDirInheritsProcessCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := runPreviewCommand(context.Background(), "printf ok > marker.txt", testExpectedSHA, "h", "", 30*time.Second, nil); err != nil {
		t.Fatalf("runPreviewCommand: %v", err)
	}
	if _, err := os.ReadFile(filepath.Join(dir, "marker.txt")); err != nil {
		t.Fatalf("empty dir must run in process cwd, marker not found there: %v", err)
	}
}

// TestRunPreviewCommand_ExtraEnvReachesHook pins the per-stage environment
// hand-off (ADR-115 / #4019): extraEnv reaches the hook, and with nil extraEnv
// an ambient FISHHAWK_STAGE_PORT_BASE never does (the hook env stays exactly
// what it was before the opt-in existed).
func TestRunPreviewCommand_ExtraEnvReachesHook(t *testing.T) {
	t.Setenv("FISHHAWK_STAGE_PORT_BASE", "1")
	printEnv := `printf '%s|%s|%s' "$FISHHAWK_STAGE_PORT_BASE" "$FISHHAWK_STAGE_NAMESPACE" "$FISHHAWK_STAGE_ID" > `

	t.Run("extraEnv set", func(t *testing.T) {
		marker := markerPath(t)
		extra := []string{"FISHHAWK_STAGE_PORT_BASE=24010", "FISHHAWK_STAGE_NAMESPACE=fh0123456789abcdef", "FISHHAWK_STAGE_ID=stage-1"}
		if err := runPreviewCommand(context.Background(), printEnv+marker, testExpectedSHA, "localhost:24010", "", 30*time.Second, extra); err != nil {
			t.Fatalf("runPreviewCommand: %v", err)
		}
		got, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if want := "24010|fh0123456789abcdef|stage-1"; string(got) != want {
			t.Errorf("hook env = %q, want %q", got, want)
		}
	})

	t.Run("nil extraEnv", func(t *testing.T) {
		marker := markerPath(t)
		if err := runPreviewCommand(context.Background(), printEnv+marker, testExpectedSHA, "localhost:8090", "", 30*time.Second, nil); err != nil {
			t.Fatalf("runPreviewCommand: %v", err)
		}
		got, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "||" {
			t.Errorf("hook env = %q, want all three FISHHAWK_STAGE_* empty with no opt-in", got)
		}
	})
}

// TestRunPreviewCommand_StageEnvWinsOverAmbient is the ambient-collision row
// (approval condition C4): with FISHHAWK_STAGE_PORT_BASE / FISHHAWK_STAGE_ID
// already in the runner's ambient env, BOTH the provision and the teardown
// hook see the runner-supplied lease values. Two layers hold this: the
// default-deny sanitizedGateEnv drops the ambient names, and extraEnv is
// appended last so os/exec's last-wins rule would still pick it.
func TestRunPreviewCommand_StageEnvWinsOverAmbient(t *testing.T) {
	t.Setenv("FISHHAWK_STAGE_PORT_BASE", "1")
	t.Setenv("FISHHAWK_STAGE_ID", "ambient-stage")
	t.Setenv("FISHHAWK_STAGE_NAMESPACE", "ambientns")
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	printEnv := `printf '%s|%s|%s' "$FISHHAWK_STAGE_PORT_BASE" "$FISHHAWK_STAGE_NAMESPACE" "$FISHHAWK_STAGE_ID" > `
	provisionMarker, teardownMarker := markerPath(t), markerPath(t)

	gcfg := fastGateConfig()
	gcfg.provisionCmd = printEnv + provisionMarker
	gcfg.teardownCmd = printEnv + teardownMarker
	gcfg.stageEnv = []string{"FISHHAWK_STAGE_PORT_BASE=24020", "FISHHAWK_STAGE_NAMESPACE=fhfedcba9876543210", "FISHHAWK_STAGE_ID=runner-stage"}
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if teardown == nil {
		t.Fatal("teardown = nil, want the registered teardown hook")
	}
	if got := teardown(); got != previewReleaseOK {
		t.Fatalf("teardown outcome = %q, want %q", got, previewReleaseOK)
	}
	const want = "24020|fhfedcba9876543210|runner-stage"
	for name, marker := range map[string]string{"provision": provisionMarker, "teardown": teardownMarker} {
		got, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("%s hook did not run: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s hook env = %q, want the runner-supplied %q", name, got, want)
		}
	}
}

// --- acceptanceTargetGate ----------------------------------------------------

// fastGateConfig bounds every gate timing for tests.
func fastGateConfig() previewGateConfig {
	return previewGateConfig{
		provisionTimeout: 10 * time.Second,
		readyTimeout:     2 * time.Second,
		pollInterval:     50 * time.Millisecond,
		quickInterval:    20 * time.Millisecond,
		quickAttempts:    3,
	}
}

// No declared hosts → the gate skips entirely: no probe, no provision, no
// teardown, proceed.
func TestAcceptanceTargetGate_NoHostsSkips(t *testing.T) {
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "echo should-not-run > " + markerPath(t)
	var log strings.Builder
	teardown, _, reason, _ := acceptanceTargetGate(context.Background(), gcfg, nil, testExpectedSHA, "run-1", &log)
	if reason != "" || teardown != nil {
		t.Fatalf("gate must skip on zero hosts, got reason %q teardown %v", reason, teardown != nil)
	}
	if log.Len() != 0 {
		t.Errorf("skip must be silent, got %q", log.String())
	}
}

// (o) A DECLARED target with an empty expected SHA → fail CLOSED category-C
// acceptance_expected_head_unresolved, provisioning NOTHING (#3091). This
// replaces the pre-#3091 warn-and-proceed: with no expectation the gate could
// not fail for the reason it named, so the stage validated whatever build
// answered at the shared slot and the verdict bound to no tree. The provision
// hook is asserted NOT to have run — a provision command cannot provision an
// unknown head, and running it would leak a preview instance behind a refusal.
func TestAcceptanceTargetGate_EmptyExpectation_FailsClosed(t *testing.T) {
	marker := markerPath(t)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "echo ran > " + marker
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{"localhost:1"}, "", "run-1", &log)
	if reason != acceptanceReasonHeadUnresolved {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonHeadUnresolved)
	}
	if !strings.Contains(detail, "localhost:1") {
		t.Errorf("detail %q must name the declared host", detail)
	}
	if teardown != nil {
		t.Error("no provision happened; no teardown must be returned")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("provision command must not run without an expected SHA")
	}
}

// (p) NO declared hosts + an empty expected SHA → still unaffected: the gate
// skips before the #3091 refusal can fire. A stage with no declared target has
// nothing to bind an identity to, so tightening the missing-expectation branch
// must not start failing it.
func TestAcceptanceTargetGate_NoHosts_EmptyExpectation_Unaffected(t *testing.T) {
	marker := markerPath(t)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "echo ran > " + marker
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, nil, "", "run-1", &log)
	if reason != "" {
		t.Fatalf("no declared hosts must skip the gate, got reason %q (%s)", reason, detail)
	}
	if teardown != nil {
		t.Error("skip must return no teardown")
	}
	if log.Len() != 0 {
		t.Errorf("skip must be silent, got %q", log.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("skipped gate must not provision")
	}
}

// Provision failure → acceptance_preview_provision_failed; the teardown
// closure is still returned so the caller's defer cleans up partial state.
func TestAcceptanceTargetGate_ProvisionFailure(t *testing.T) {
	marker := markerPath(t)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "echo provision-tail; exit 9"
	gcfg.teardownCmd = "echo torn > " + marker
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{"localhost:1"}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonProvisionFailed {
		t.Fatalf("reason = %q, want %q", reason, acceptanceReasonProvisionFailed)
	}
	if !strings.Contains(detail, "exit status 9") || !strings.Contains(detail, "provision-tail") {
		t.Errorf("detail %q must carry exit code and output tail", detail)
	}
	if teardown == nil {
		t.Fatal("teardown must be returned on provision failure for the caller's defer")
	}
	teardown()
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("teardown did not run: %v", err)
	}
}

// gcfg.hookDir threads through the gate to the provision hook's cmd.Dir:
// a provision command writing a RELATIVE marker lands it in hookDir, not
// the process cwd — pinning the config → gate → hook seam (#1746).
func TestAcceptanceTargetGate_ProvisionRunsInHookDir(t *testing.T) {
	dir := t.TempDir()
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := fastGateConfig()
	gcfg.readyTimeout = 500 * time.Millisecond
	gcfg.provisionCmd = "printf ok > marker.txt"
	gcfg.hookDir = dir
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("gate must proceed, got reason %q (%s)", reason, detail)
	}
	got, err := os.ReadFile(filepath.Join(dir, "marker.txt"))
	if err != nil {
		t.Fatalf("provision hook did not run in gcfg.hookDir: %v", err)
	}
	if string(got) != "ok" {
		t.Errorf("marker = %q, want %q", got, "ok")
	}
}

// (i) provision ok, target never comes up → readiness timeout maps to
// acceptance_target_unreachable with a not-ready detail; teardown returned.
func TestAcceptanceTargetGate_ReadinessTimeout_Unreachable(t *testing.T) {
	gcfg := fastGateConfig()
	gcfg.readyTimeout = 300 * time.Millisecond
	gcfg.provisionCmd = "true"
	gcfg.teardownCmd = "true"
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{closedPortHost(t)}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetUnreach {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetUnreach)
	}
	if !strings.Contains(detail, "not ready within") {
		t.Errorf("detail %q should name the readiness budget", detail)
	}
	if teardown == nil {
		t.Error("teardown must be returned after a successful provision")
	}
}

// Post-provision stale target → acceptance_target_stale; teardown returned.
func TestAcceptanceTargetGate_Stale(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"2222222"}`)
	gcfg := fastGateConfig()
	gcfg.readyTimeout = 200 * time.Millisecond
	gcfg.provisionCmd = "true"
	gcfg.teardownCmd = "true"
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetStale {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetStale)
	}
	if !strings.Contains(detail, testExpectedSHA) || !strings.Contains(detail, "2222222") {
		t.Errorf("detail %q must carry expected vs got", detail)
	}
	if teardown == nil {
		t.Error("teardown must be returned after a successful provision")
	}
}

// (j) provision ok, target becomes verified within the ready budget after
// transient not-ready answers → proceed with acceptance_target_verified.
func TestAcceptanceTargetGate_VerifiedWithinBudget(t *testing.T) {
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"git_sha":"abc1234"}`)
	}))
	t.Cleanup(ts.Close)

	gcfg := fastGateConfig()
	gcfg.provisionCmd = "true"
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_target_verified"`) ||
		!strings.Contains(log.String(), `"git_sha":"abc1234"`) {
		t.Errorf("missing acceptance_target_verified{git_sha}: %s", log.String())
	}
	if hits.Load() < 3 {
		t.Errorf("readiness poll gave up after %d probes", hits.Load())
	}
}

// Unverifiable target (reachable, no identifier) → warn and proceed.
func TestAcceptanceTargetGate_Unverifiable_WarnsAndProceeds(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"status":"ok"}`)
	gcfg := fastGateConfig()
	var log strings.Builder
	_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed on unverifiable", reason, detail)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_target_unverified"`) {
		t.Errorf("missing acceptance_target_unverified warn: %s", log.String())
	}
}

// No provision command → single-shot identity gate: a definitive stale
// answer gates immediately (no boot-budget polling).
func TestAcceptanceTargetGate_NoProvision_StaleImmediate(t *testing.T) {
	ts, hits := healthzServer(t, 200, `{"git_sha":"3333333"}`)
	gcfg := fastGateConfig()
	var log strings.Builder
	teardown, _, reason, _ := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetStale {
		t.Fatalf("reason = %q, want stale", reason)
	}
	if hits.Load() != 1 {
		t.Errorf("definitive stale answer re-probed %d times, want 1", hits.Load())
	}
	if teardown != nil {
		t.Error("no teardown configured; none must be returned")
	}
}

// No provision command + unreachable → the quick-attempt ladder retries
// connection blips (quickAttempts probes) before failing unreachable.
func TestAcceptanceTargetGate_NoProvision_UnreachableAfterQuickAttempts(t *testing.T) {
	gcfg := fastGateConfig()
	var log strings.Builder
	_, _, reason, _ := acceptanceTargetGate(context.Background(), gcfg, []string{closedPortHost(t)}, testExpectedSHA, "run-1", &log)
	if reason != acceptanceReasonTargetUnreach {
		t.Fatalf("reason = %q, want unreachable", reason)
	}
}

// (l) a failing teardown logs acceptance_preview_teardown_failed and does
// not panic or alter anything else.
func TestAcceptanceTargetGate_TeardownFailureLoggedNonFatal(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "true"
	gcfg.teardownCmd = "echo teardown-went-wrong; exit 1"
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if teardown == nil {
		t.Fatal("teardown must be returned")
	}
	if o := teardown(); o != previewReleaseFailed {
		t.Errorf("teardown outcome = %q, want %q", o, previewReleaseFailed)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_preview_teardown_failed"`) ||
		!strings.Contains(log.String(), "teardown-went-wrong") {
		t.Errorf("missing acceptance_preview_teardown_failed with output tail: %s", log.String())
	}
}

// TestAcceptanceTargetGate_TeardownIsIdempotent (#4308): the caller both
// releases the preview synchronously after the watch stops AND keeps the
// deferred fallback, so the returned closure must fork the teardown command
// at most once and report the same outcome on every call.
func TestAcceptanceTargetGate_TeardownIsIdempotent(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "true"
	marker := markerPath(t)
	gcfg.teardownCmd = "echo torn >> " + marker
	var log strings.Builder
	teardown, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	first, second := teardown(), teardown()
	if first != previewReleaseOK || second != previewReleaseOK {
		t.Errorf("outcomes = %q, %q; want %q both times", first, second, previewReleaseOK)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("teardown did not run: %v", err)
	}
	if n := strings.Count(string(b), "torn\n"); n != 1 {
		t.Errorf("teardown command ran %d times across two calls, want 1", n)
	}
}

// TestAcceptanceTargetGate_TeardownRunsAfterContextCancel is the cancel-path
// pin for #3394: the teardown closure is invoked (via the caller's defer) AFTER
// the runner ctx is already cancelled — the SIGTERM chain from the MCP verb.
// exec.CommandContext refuses to Start on a done context, so a closure bound to
// the parent ctx never forks the teardown and the preview leaks. The marker
// file is the committed-state read: reverting the closure to `ctx` reddens
// this because the marker is never written.
func TestAcceptanceTargetGate_TeardownRunsAfterContextCancel(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "true"
	marker := markerPath(t)
	gcfg.teardownCmd = "echo torn > " + marker
	var log strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	teardown, _, reason, detail := acceptanceTargetGate(ctx, gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if teardown == nil {
		t.Fatal("teardown must be returned")
	}
	cancel() // the stage is cancelled BEFORE the deferred teardown fires
	if o := teardown(); o != previewReleaseOK {
		t.Errorf("teardown outcome = %q, want %q", o, previewReleaseOK)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("teardown did not run after the runner ctx was cancelled (marker missing: %v); log:\n%s", err, log.String())
	}
	if strings.Contains(log.String(), `"event":"acceptance_preview_teardown_failed"`) {
		t.Errorf("teardown reported a failure on the cancelled path: %s", log.String())
	}
}

// TestAcceptanceTargetGate_TeardownStillBoundedByTimeout pins that detaching
// the teardown from the runner's cancellation (#3394) did NOT remove its bound:
// a hung teardown still times out after provisionTimeout and is logged as
// acceptance_preview_teardown_failed with the `timed out after` detail. It
// asserts the error EVENT, not an elapsed bound.
func TestAcceptanceTargetGate_TeardownStillBoundedByTimeout(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := fastGateConfig()
	gcfg.provisionCmd = "true"
	gcfg.provisionTimeout = 200 * time.Millisecond
	gcfg.teardownCmd = "sleep 5"
	var log strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	teardown, _, reason, detail := acceptanceTargetGate(ctx, gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	cancel()
	if o := teardown(); o != previewReleaseTimedOut {
		t.Errorf("teardown outcome = %q, want %q", o, previewReleaseTimedOut)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_preview_teardown_failed"`) ||
		!strings.Contains(log.String(), "timed out after") {
		t.Errorf("missing acceptance_preview_teardown_failed{timed out after}: %s", log.String())
	}
}

// A host that cannot form a request URL (defense-in-depth: the egress
// proxy's allow-list build rejects malformed hosts before the gate runs)
// classifies unreachable rather than panicking.
func TestProbeTargetIdentity_MalformedHost(t *testing.T) {
	res := probeTargetIdentity(context.Background(), "bad host{", testExpectedSHA)
	if res.outcome != probeUnreachable {
		t.Fatalf("outcome = %s (%s), want unreachable", res.outcome, res.detail)
	}
}

// A canceled runner context (SIGTERM chain) aborts the readiness sleep
// immediately instead of waiting out the poll interval.
func TestSleepCtx_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, 10*time.Second) {
		t.Fatal("sleepCtx must report an aborted sleep on a done context")
	}
	if time.Since(start) > time.Second {
		t.Error("canceled context must abort the sleep immediately")
	}
}

// Config parsing: defaults apply on unset/garbage, explicit seconds win.
func TestPreviewGateConfigFromEnv(t *testing.T) {
	t.Setenv(previewCmdEnv, "scripts/dev preview")
	t.Setenv(previewTeardownCmdEnv, "scripts/dev preview-down")
	t.Setenv(previewProvisionTimeoutSecsEnv, "45")
	t.Setenv(previewReadyTimeoutSecsEnv, "garbage")
	gcfg := previewGateConfigFromEnv()
	if gcfg.provisionCmd != "scripts/dev preview" || gcfg.teardownCmd != "scripts/dev preview-down" {
		t.Errorf("commands = %q / %q", gcfg.provisionCmd, gcfg.teardownCmd)
	}
	if gcfg.provisionTimeout != 45*time.Second {
		t.Errorf("provisionTimeout = %s, want 45s", gcfg.provisionTimeout)
	}
	if gcfg.readyTimeout != defaultPreviewReadyTimeout {
		t.Errorf("readyTimeout = %s, want default on unparsable value", gcfg.readyTimeout)
	}
}

// --- release-shaped (post-deploy) identity gate (E35.2 / #1599) --------------
//
// A post-deploy acceptance stage's expectation is the DEPLOYED build's full
// commit SHA (the backend's release arm), and its target is a FIXED deployed
// host (no provision command). These pin the UNCHANGED gate's outcomes for that
// shape; the runner adds no code for it.

// releaseDeployedSHA is a full 40-hex deployed SHA — the backend's release arm
// only ever emits a full SHA, because verification prefix-matches the target's
// reported git_sha against it.
const releaseDeployedSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func releaseGate(t *testing.T, body string) (string, string, string) {
	t.Helper()
	ts, _ := healthzServer(t, 200, body)
	var log strings.Builder
	teardown, seed, reason, detail := acceptanceTargetGate(context.Background(), fastGateConfig(), []string{hostOf(ts)}, releaseDeployedSHA, "run-release", &log)
	if reason == "" && (seed == nil || seed.expectedSHA != releaseDeployedSHA || seed.authority != hostOf(ts)) {
		t.Errorf("watch must retain deployed SHA and authority: %+v", seed)
	}
	if teardown != nil {
		t.Error("a fixed deployed target declares no teardown; none must be returned")
	}
	return reason, detail, log.String()
}

// A deployed host serving a DIFFERENT build → acceptance_target_stale, with
// expected-vs-got in the detail.
func TestAcceptanceTargetGate_Release_DeployedTargetStale(t *testing.T) {
	reason, detail, _ := releaseGate(t, `{"git_sha":"9999999999aa"}`)
	if reason != acceptanceReasonTargetStale {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetStale)
	}
	if !strings.Contains(detail, releaseDeployedSHA) || !strings.Contains(detail, "9999999999aa") {
		t.Errorf("detail %q must carry the deployed sha vs the served git_sha", detail)
	}
}

// A deployed host serving the deployed SHA's 12-char prefix → verified, proceed.
func TestAcceptanceTargetGate_Release_DeployedTargetVerified(t *testing.T) {
	reason, detail, log := releaseGate(t, `{"git_sha":"`+releaseDeployedSHA[:12]+`"}`)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want proceed", reason, detail)
	}
	if !strings.Contains(log, `"event":"acceptance_target_verified"`) {
		t.Errorf("missing acceptance_target_verified: %s", log)
	}
}

// A non-fishhawkd deploy target whose /healthz carries no git_sha →
// unverifiable: warn and proceed (the documented posture for identifier-less
// deploy targets).
func TestAcceptanceTargetGate_Release_IdentifierlessTargetUnverifiable(t *testing.T) {
	reason, detail, log := releaseGate(t, `{"status":"ok"}`)
	if reason != "" {
		t.Fatalf("reason = %q (%s), want warn-and-proceed", reason, detail)
	}
	if !strings.Contains(log, `"event":"acceptance_target_unverified"`) {
		t.Errorf("missing acceptance_target_unverified warn: %s", log)
	}
}

// A deployed host serving a DIRTY build of the deployed SHA is not that build
// → stale.
func TestAcceptanceTargetGate_Release_DirtyDeployedTargetStale(t *testing.T) {
	reason, detail, _ := releaseGate(t, `{"git_sha":"`+releaseDeployedSHA[:7]+`-dirty"}`)
	if reason != acceptanceReasonTargetStale {
		t.Fatalf("reason = %q (%s), want %q", reason, detail, acceptanceReasonTargetStale)
	}
}

// --- deprecated provisioner sources (ADR-160 D4 / #5990) --------------------

// deprecatedGate runs the gate over a config resolved by previewGateConfigFor
// from env (a fixed, verified target) with the given hookDir.
func deprecatedGate(t *testing.T, env map[string]string, declared, hookDir string) string {
	t.Helper()
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	gcfg := previewGateConfigFor(func(k string) string { return env[k] }, declared)
	gcfg.hookDir = hookDir
	gcfg.readyTimeout = 300 * time.Millisecond
	gcfg.pollInterval = 20 * time.Millisecond
	var log strings.Builder
	if teardown, _, _, _ := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log); teardown != nil {
		teardown()
	}
	return log.String()
}

func TestAcceptanceTargetGate_DeprecatedSource_LoggedWithWorkingDir(t *testing.T) {
	for _, tc := range []struct {
		name, declared, source string
		env                    map[string]string
	}{
		{"named", "dev_preview", provisionerSourceSpec, map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD": "true # CMD-SENTINEL"}},
		{"named_unregistered", "dev_preview", provisionerSourceSpec, map[string]string{}},
		{"legacy_env", "", provisionerSourceLegacyEnv, map[string]string{previewCmdEnv: "true # CMD-SENTINEL"}},
	} {
		for _, sw := range []string{"", "1"} {
			t.Run(tc.name+"/switch="+sw, func(t *testing.T) {
				env := map[string]string{specProvisionersEnv: sw}
				for k, v := range tc.env {
					env[k] = v
				}
				log := deprecatedGate(t, env, tc.declared, t.TempDir())
				line := ""
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, `"event":"`+acceptanceEventProvisionerDeprecatedSource+`"`) {
						line = l
					}
				}
				if line == "" {
					t.Fatalf("no %s line:\n%s", acceptanceEventProvisionerDeprecatedSource, log)
				}
				for _, want := range []string{`"replacement":"target.provision"`, `"source":"` + tc.source + `"`} {
					if !strings.Contains(line, want) {
						t.Errorf("line missing %s: %s", want, line)
					}
				}
				hasPrecondition := strings.Contains(line, `"precondition":"FISHHAWK_RUNNER_SPEC_PROVISIONERS=1"`)
				if hasPrecondition != (sw != "1") {
					t.Errorf("precondition named=%v with switch %q: %s", hasPrecondition, sw, line)
				}
				if strings.Contains(log, "CMD-SENTINEL") {
					t.Errorf("a command value was logged:\n%s", log)
				}
			})
		}
	}
}

func TestAcceptanceTargetGate_DeprecatedSource_NotLoggedWithoutWorkingDir(t *testing.T) {
	for _, tc := range []struct {
		name, declared string
		env            map[string]string
	}{
		{"named", "dev_preview", map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD": "true"}},
		{"legacy_env", "", map[string]string{previewCmdEnv: "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := deprecatedGate(t, tc.env, tc.declared, "")
			if !strings.Contains(log, `"event":"acceptance_provisioner_resolved"`) {
				t.Fatalf("gate did not resolve:\n%s", log)
			}
			if strings.Contains(log, acceptanceEventProvisionerDeprecatedSource) {
				t.Errorf("a runner dispatched without a working_dir logged the deprecation:\n%s", log)
			}
		})
	}
}

func TestAcceptanceTargetGate_DeprecatedSource_NotLoggedForNoneOrUnconfigured(t *testing.T) {
	for _, tc := range []struct{ name, declared string }{{"none", provisionerNone}, {"unconfigured", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			log := deprecatedGate(t, map[string]string{}, tc.declared, t.TempDir())
			if strings.Contains(log, acceptanceEventProvisionerDeprecatedSource) {
				t.Errorf("source %s logged the deprecation:\n%s", tc.name, log)
			}
		})
	}
}

// Named and `none` stages keep warn-and-proceed on an unverifiable target;
// only a target.provision stage refuses it (ADR-160 D7).
func TestAcceptanceTargetGate_NamedProvisioner_UnverifiableStillWarns(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":""}`)
	for _, tc := range []struct {
		name, declared string
		env            map[string]string
	}{
		{"named", "dev_preview", map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD": "true", specProvisionersEnv: "1"}},
		{"none", provisionerNone, map[string]string{specProvisionersEnv: "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gcfg := previewGateConfigFor(func(k string) string { return tc.env[k] }, tc.declared)
			gcfg.readyTimeout = 200 * time.Millisecond
			gcfg.pollInterval = 20 * time.Millisecond
			var log strings.Builder
			_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
			if reason != "" {
				t.Fatalf("reason = %q (%s), want warn-and-proceed", reason, detail)
			}
			if !strings.Contains(log.String(), `"event":"acceptance_target_unverified"`) {
				t.Errorf("missing acceptance_target_unverified warn:\n%s", log.String())
			}
		})
	}
}

// The watch inherits the readiness observation. A fresh baseline would
// lose the verified bit when the target changes immediately after admission.
func TestAcceptanceTargetGate_WatchSeed(t *testing.T) {
	verified, goodHits := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	unknown, unknownHits := healthzServer(t, 200, `{}`)
	stale, _ := healthzServer(t, 200, `{"git_sha":"1111111"}`)
	decoy, decoyHits := healthzServer(t, 200, `{}`)
	good := hostOf(verified)
	for _, tc := range []struct {
		name, host, sha, reason string
	}{
		{"verified", good, testExpectedSHA, ""},
		{"unverified", hostOf(unknown), testExpectedSHA, ""},
		{"noHosts", "", testExpectedSHA, ""},
		{"missingHead", good, "", acceptanceReasonHeadUnresolved},
		{"unregistered", good, testExpectedSHA, acceptanceReasonProvisionerUnregistered},
		{"invalidName", good, testExpectedSHA, acceptanceReasonProvisionerUnregistered},
		{"provisionFailed", good, testExpectedSHA, acceptanceReasonProvisionFailed},
		{"stale", hostOf(stale), testExpectedSHA, acceptanceReasonTargetStale},
		{"unreachable", closedPortHost(t), testExpectedSHA, acceptanceReasonTargetUnreach},
		{"strict", hostOf(unknown), testExpectedSHA, acceptanceReasonTargetUnverifiable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fastGateConfig()
			var hosts []string
			if tc.host != "" {
				hosts = []string{tc.host, hostOf(decoy)}
			}
			switch tc.name {
			case "unregistered", "invalidName":
				cfg.unregisteredVar = "MISSING"
				cfg.invalidProvisioner = tc.name == "invalidName"
			case "provisionFailed":
				cfg.provisionCmd = "exit 1"
			case "strict":
				cfg.requireIdentity = true
			}
			before := goodHits.Load() + unknownHits.Load()
			var log strings.Builder
			_, seed, reason, detail := acceptanceTargetGate(t.Context(), cfg, hosts, tc.sha, "run-1", &log)
			if reason != tc.reason || decoyHits.Load() != 0 {
				t.Errorf("gate reason %q (%s), want %q, decoy hits %d", reason, detail, tc.reason, decoyHits.Load())
			}
			if tc.reason != "" || tc.host == "" {
				if seed != nil {
					t.Errorf("skipped or refused gate returned %+v", seed)
				}
				return
			}
			want := targetWatchSeed{authority: tc.host, expectedSHA: tc.sha, everVerified: tc.name == "verified"}
			if seed == nil || *seed != want || goodHits.Load()+unknownHits.Load()-before != 1 {
				t.Errorf("watch seed %+v, want %+v from exactly one gate observation", seed, want)
			}
		})
	}
}
