package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// hostOf strips the scheme from an httptest server URL, yielding the host:port
// the probe (which builds scheme://host/healthz itself) expects.
func hostOf(serverURL string) string {
	return strings.TrimPrefix(serverURL, "http://")
}

// healthzServer stands up an httptest server whose /healthz returns the given
// status + body, so a probe leg can drive one classification branch.
func healthzServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts
}

const probeExpectedSHA = "abc1234def567890abc1234def567890abc12345"

// TestProbeAcceptanceTargetIdentity_Classification pins the verb-side probe's
// four-way classification against a live /healthz per branch — the mirror of the
// runner's previewprobe.go table (#1953). A semantic divergence from the runner
// fails here.
func TestProbeAcceptanceTargetIdentity_Classification(t *testing.T) {
	t.Run("verified: git_sha is a >=7-char prefix of expected", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeVerified {
			t.Errorf("outcome = %s, want verified (%s)", res.outcome, res.detail)
		}
	})
	t.Run("stale: git_sha is a different build", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"deadbeefcafe"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeStale {
			t.Errorf("outcome = %s, want stale", res.outcome)
		}
	})
	t.Run("stale: dirty-suffixed git_sha fails closed even on a prefix match", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def-dirty"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeStale {
			t.Errorf("outcome = %s, want stale (dirty build is not the committed merge candidate)", res.outcome)
		}
	})
	t.Run("unverifiable: non-200 status", func(t *testing.T) {
		ts := healthzServer(t, http.StatusServiceUnavailable, `{"git_sha":"abc1234def"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (non-200)", res.outcome)
		}
	})
	t.Run("unverifiable: non-JSON body", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `not json`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (non-JSON)", res.outcome)
		}
	})
	t.Run("unverifiable: missing git_sha", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"status":"ok"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (no git_sha)", res.outcome)
		}
	})
	t.Run("unverifiable: git_sha unknown", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"unknown"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (unknown git_sha)", res.outcome)
		}
	})
	t.Run("unverifiable: git_sha too short (<7)", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc12"}`)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (too short)", res.outcome)
		}
	})
	t.Run("unverifiable: empty expected SHA (older backend)", func(t *testing.T) {
		res := probeAcceptanceTargetIdentity(context.Background(), "localhost:65535", "")
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (no expected SHA short-circuits before dialing)", res.outcome)
		}
	})
	t.Run("unverifiable: a /healthz redirect is refused, not followed", func(t *testing.T) {
		// A target whose /healthz 3xx-redirects to another path must NOT be
		// followed — a compromised or spec-declared target could otherwise point
		// the probe at an arbitrary internal/external URL. The 3xx is a non-200
		// so it classifies unverifiable, and the redirect destination is never hit.
		var redirectFollowed bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				http.Redirect(w, r, "/exfil", http.StatusFound)
				return
			}
			redirectFollowed = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"git_sha":"abc1234def"}`))
		}))
		t.Cleanup(ts.Close)
		res := probeAcceptanceTargetIdentity(context.Background(), hostOf(ts.URL), probeExpectedSHA)
		if res.outcome != acceptanceProbeUnverifiable {
			t.Errorf("outcome = %s, want unverifiable (redirect refused, non-200)", res.outcome)
		}
		if redirectFollowed {
			t.Error("probe followed the /healthz redirect to /exfil; redirects must be refused")
		}
	})
	t.Run("unreachable: no listener", func(t *testing.T) {
		// A server we immediately close: nothing listens, both schemes fail.
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
		host := hostOf(ts.URL)
		ts.Close()
		res := probeAcceptanceTargetIdentity(context.Background(), host, probeExpectedSHA)
		if res.outcome != acceptanceProbeUnreachable {
			t.Errorf("outcome = %s, want unreachable (no listener)", res.outcome)
		}
	})
}

// TestAcceptanceProbeSchemeOrder pins the scheme-attempt order — the
// security-relevant half of the probe: it decides whether a NON-loopback target
// is tried over https before http. It mirrors the runner's probeSchemeOrder
// (runner/cmd/fishhawk-runner/previewprobe.go — a separate Go module, not
// importable), so a divergence from the runner's byte-for-byte logic must be
// caught here. The loopback/IP-literal cases (http-first, the dev loop) are the
// only order the httptest-driven probe tests exercise; this covers the https-first
// branch and the bracketed-IPv6 trim that those never reach.
func TestAcceptanceProbeSchemeOrder(t *testing.T) {
	cases := []struct {
		host string
		want string // comma-joined scheme order
	}{
		{"localhost:8080", "http,https"},           // loopback name + port
		{"localhost", "http,https"},                // loopback name, no port
		{"127.0.0.1:9000", "http,https"},           // IPv4 literal + port
		{"127.0.0.1", "http,https"},                // IPv4 literal, no port
		{"[::1]:8080", "http,https"},               // bracketed IPv6 + port (SplitHostPort strips)
		{"::1", "http,https"},                      // bare IPv6 literal -> ParseIP
		{"[2001:db8::1]", "http,https"},            // bracketed IPv6, NO port -> bracket trim
		{"preview.example.com:8080", "https,http"}, // non-loopback host -> https first
		{"preview.example.com", "https,http"},      // non-loopback host, no port
		{"example.com", "https,http"},              // non-loopback, https first
	}
	for _, c := range cases {
		if got := strings.Join(acceptanceProbeSchemeOrder(c.host), ","); got != c.want {
			t.Errorf("acceptanceProbeSchemeOrder(%q) = %s, want %s", c.host, got, c.want)
		}
	}
}

// TestAcceptanceSleepCtx pins acceptanceSleepCtx's two outcomes: an early return
// on a cancelled context (the retry-loop cancellation path) and a full elapse.
func TestAcceptanceSleepCtx(t *testing.T) {
	t.Run("cancelled ctx -> false without sleeping", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if acceptanceSleepCtx(ctx, time.Hour) {
			t.Error("acceptanceSleepCtx = true on a cancelled ctx, want false (early return)")
		}
	})
	t.Run("full sleep -> true", func(t *testing.T) {
		if !acceptanceSleepCtx(context.Background(), time.Millisecond) {
			t.Error("acceptanceSleepCtx = false, want true when the sleep elapses")
		}
	})
}

// TestAwaitAcceptanceTargetReady_RetryAndCancel exercises the unreachable-retry
// loop (attempt > 1) and the ctx-cancellation break the gate-branch tests skip
// by shrinking attempts to 1. Both use a closed listener so every probe leg is
// unreachable.
func TestAwaitAcceptanceTargetReady_RetryAndCancel(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	origInterval := acceptanceQuickPollInterval
	acceptanceQuickProbeAttempts = 3
	acceptanceQuickPollInterval = time.Millisecond
	t.Cleanup(func() {
		acceptanceQuickProbeAttempts = origAttempts
		acceptanceQuickPollInterval = origInterval
	})

	ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	host := hostOf(ts.URL)
	ts.Close() // nothing listens: every probe is unreachable

	t.Run("retries the unreachable outcome to exhaustion", func(t *testing.T) {
		res := awaitAcceptanceTargetReady(context.Background(), host, probeExpectedSHA)
		if res.outcome != acceptanceProbeUnreachable {
			t.Errorf("outcome = %s, want unreachable after retries", res.outcome)
		}
	})
	t.Run("cancelled ctx breaks the retry loop early", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res := awaitAcceptanceTargetReady(ctx, host, probeExpectedSHA)
		if res.outcome != acceptanceProbeUnreachable {
			t.Errorf("outcome = %s, want unreachable (cancellation returns the last probe)", res.outcome)
		}
	})
}

// TestCheckAcceptanceTarget_GateBranches pins every proceed/refuse branch of the
// verb-side gate (#1953). The quick-retry knobs are shrunk so the unreachable
// leg does not sleep.
func TestCheckAcceptanceTarget_GateBranches(t *testing.T) {
	// Shrink the retry budget so the unreachable refusal returns immediately.
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	newResolver := func(env map[string]string) *runResolver {
		return &runResolver{getenv: envFuncFromMap(env)}
	}

	t.Run("nil admission -> proceed", func(t *testing.T) {
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), nil, acceptanceTargetOpts{})
		if refusal != nil || warn != "" {
			t.Errorf("got (%+v, %q), want proceed silently", refusal, warn)
		}
	})
	t.Run("!NeedsTarget -> proceed", func(t *testing.T) {
		adm := &AcceptanceAdmissionResult{NeedsTarget: false, TargetHosts: []string{"localhost:8090"}}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal != nil || warn != "" {
			t.Errorf("got (%+v, %q), want proceed silently", refusal, warn)
		}
	})
	t.Run("no declared hosts -> proceed", func(t *testing.T) {
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: nil, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal != nil || warn != "" {
			t.Errorf("got (%+v, %q), want proceed silently", refusal, warn)
		}
	})
	t.Run("FISHHAWK_ACCEPTANCE_PREVIEW_CMD set -> proceed with note", func(t *testing.T) {
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{"localhost:8090"}, ExpectedHeadSHA: probeExpectedSHA}
		env := map[string]string{acceptancePreviewCmdEnv: "SENTINEL-legacy-cmd"}
		r := newResolver(env)
		refusal, warn := r.checkAcceptanceTarget(context.Background(), adm,
			acceptanceTargetOpts{provisioning: resolveAcceptanceProvisioning(r.getenv, "")})
		if refusal != nil {
			t.Fatalf("refusal = %+v, want proceed (the spawned runner provisions)", refusal)
		}
		if !strings.Contains(warn, "legacy_env") || !strings.Contains(warn, acceptancePreviewCmdEnv) {
			t.Errorf("warning = %q, want it to name the source and the variable", warn)
		}
		if strings.Contains(warn, "SENTINEL") {
			t.Errorf("warning = %q carries command text", warn)
		}
	})
	// (l) #3091: an unresolvable expectation REFUSES. The assertion is on the
	// refusal IDENTITY (the named reason) and on an EMPTY warning, not merely on
	// non-nil: a warning-plus-nil-refusal is exactly the shipped defect this
	// closes, so a test asserting only "something came back" would stay green
	// against it.
	t.Run("empty expected head SHA -> refuse", func(t *testing.T) {
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{"localhost:8090"}, ExpectedHeadSHA: ""}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal == nil {
			t.Fatalf("refusal = nil (warn=%q), want an %s refusal", warn, acceptanceReasonHeadUnresolved)
		}
		if warn != "" {
			t.Errorf("warning = %q, want empty — a refusal must not also warn-and-proceed", warn)
		}
		if !strings.Contains(refusal.Detail, acceptanceReasonHeadUnresolved) {
			t.Errorf("detail = %q, want it to name %s", refusal.Detail, acceptanceReasonHeadUnresolved)
		}
		if refusal.TargetHost != "localhost:8090" {
			t.Errorf("refusal.TargetHost = %q, want the declared host", refusal.TargetHost)
		}
		if refusal.ExpectedHeadSHA != "" {
			t.Errorf("refusal.ExpectedHeadSHA = %q, want empty (there is none)", refusal.ExpectedHeadSHA)
		}
		if refusal.Remediation == "" {
			t.Error("remediation = empty, want the operator action that unblocks the dispatch")
		}
	})
	// (m) ORDERING: the preview-cmd proceed branch must NOT outrank the
	// unresolved-head refusal — a provision command cannot provision an unknown
	// head. Same inputs as (l) plus the env var set.
	t.Run("empty expected head SHA with preview cmd set -> still refuse", func(t *testing.T) {
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{"localhost:8090"}, ExpectedHeadSHA: ""}
		env := map[string]string{acceptancePreviewCmdEnv: "legacy"}
		r := newResolver(env)
		refusal, warn := r.checkAcceptanceTarget(context.Background(), adm,
			acceptanceTargetOpts{provisioning: resolveAcceptanceProvisioning(r.getenv, "")})
		if refusal == nil {
			t.Fatalf("refusal = nil (warn=%q), want the %s refusal to outrank the preview-cmd proceed branch",
				warn, acceptanceReasonHeadUnresolved)
		}
		if !strings.Contains(refusal.Detail, acceptanceReasonHeadUnresolved) {
			t.Errorf("detail = %q, want it to name %s", refusal.Detail, acceptanceReasonHeadUnresolved)
		}
		if warn != "" {
			t.Errorf("warning = %q, want no preview-cmd proceed note on a refusal", warn)
		}
		// #3321: the empty-head refusal carries NO preview action — running a
		// preview is not its remediation and there is no head to render.
		if refusal.PreviewAction != nil {
			t.Errorf("PreviewAction = %+v, want nil on the empty-head refusal", refusal.PreviewAction)
		}
	})
	// (n) the #3091 stale-slot criterion at the verb layer: a REACHABLE in-test
	// /healthz serving head A against an admission expecting head B must draw a
	// refusal naming BOTH SHAs. The target is reachable by construction, so an
	// unreachable-address explanation cannot green this either way.
	t.Run("stale slot -> refuse naming expected vs got", func(t *testing.T) {
		const servedSHA = "9f2c1ab" // head A: a valid >=7-char sha, NOT a prefix of probeExpectedSHA
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"`+servedSHA+`"}`)
		host := hostOf(ts.URL)
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal == nil {
			t.Fatalf("refusal = nil (warn=%q), want a stale refusal against a REACHABLE target", warn)
		}
		if !strings.Contains(refusal.Detail, probeExpectedSHA) {
			t.Errorf("detail = %q, want it to name the EXPECTED head %s", refusal.Detail, probeExpectedSHA)
		}
		if !strings.Contains(refusal.Detail, servedSHA) {
			t.Errorf("detail = %q, want it to name the GOT git_sha %s", refusal.Detail, servedSHA)
		}
		if refusal.TargetHost != host || refusal.ExpectedHeadSHA != probeExpectedSHA {
			t.Errorf("refusal = %+v, want host %q + expected head %q", refusal, host, probeExpectedSHA)
		}
	})
	t.Run("probe verified -> proceed", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{hostOf(ts.URL)}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal != nil || warn != "" {
			t.Errorf("got (%+v, %q), want proceed silently on verified", refusal, warn)
		}
	})
	t.Run("probe unverifiable -> proceed with warning", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"status":"ok"}`) // no git_sha
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{hostOf(ts.URL)}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal != nil {
			t.Fatalf("refusal = %+v, want proceed with a warning on unverifiable", refusal)
		}
		if warn == "" {
			t.Error("warning = empty, want the probe detail as a warning")
		}
	})
	t.Run("probe stale -> refuse", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"deadbeefcafe"}`)
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{hostOf(ts.URL)}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal == nil {
			t.Fatalf("refusal = nil, want a stale refusal (warn=%q)", warn)
		}
		if refusal.TargetHost != hostOf(ts.URL) || refusal.ExpectedHeadSHA != probeExpectedSHA {
			t.Errorf("refusal = %+v, want host+sha populated", refusal)
		}
		if !strings.Contains(refusal.Remediation, probeExpectedSHA) {
			t.Errorf("remediation = %q, want it to name the head SHA", refusal.Remediation)
		}
	})
	t.Run("probe unreachable -> refuse", func(t *testing.T) {
		ts := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
		host := hostOf(ts.URL)
		ts.Close()
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, _ := newResolver(nil).checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal == nil {
			t.Fatal("refusal = nil, want an unreachable refusal")
		}
		if refusal.TargetHost != host {
			t.Errorf("refusal.TargetHost = %q, want %q", refusal.TargetHost, host)
		}
	})
}

// countingHealthz serves /healthz with gitSHA and counts every request, so a
// refusal test can assert the probe was NEVER issued.
func countingHealthz(t *testing.T, gitSHA string) (host string, hits *int64) {
	t.Helper()
	var n int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&n, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"git_sha":"` + gitSHA + `"}`))
	}))
	t.Cleanup(ts.Close)
	return hostOf(ts.URL), &n
}

func shrinkProbeAttempts(t *testing.T) {
	orig := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = orig })
}

// TestCheckAcceptanceTarget_PreviewUnconfigured (#4659): an undeclared stage
// under autoPreview with no legacy variable refuses preview_unconfigured
// BEFORE any probe. The target serves the EXPECTED sha, so without the
// control the probe verifies and the gate proceeds.
func TestCheckAcceptanceTarget_PreviewUnconfigured(t *testing.T) {
	shrinkProbeAttempts(t)
	host, hits := countingHealthz(t, probeExpectedSHA)
	r := &runResolver{getenv: envFuncFromMap(nil)}
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
	refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
		provisioning: resolveAcceptanceProvisioning(r.getenv, ""), autoPreview: true,
	})
	if refusal == nil {
		t.Fatalf("refusal = nil (warn=%q), want preview_unconfigured", warn)
	}
	if refusal.Code != acceptancePreviewUnconfiguredCode {
		t.Errorf("Code = %q, want %q", refusal.Code, acceptancePreviewUnconfiguredCode)
	}
	for _, want := range []string{"target: {provisioner: <name>}", "FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD", "target: {provisioner: none}", "host dispatcher keeps refusing"} {
		if !strings.Contains(refusal.Remediation, want) {
			t.Errorf("remediation missing %q: %q", want, refusal.Remediation)
		}
	}
	if refusal.PreviewAction != nil {
		t.Errorf("PreviewAction = %+v, want nil", refusal.PreviewAction)
	}
	if n := atomic.LoadInt64(hits); n != 0 {
		t.Errorf("probe requests = %d, want 0", n)
	}
}

// TestCheckAcceptanceTarget_ProvisionerUnregistered: a declared provisioner
// whose _CMD variable is unset refuses acceptance_provisioner_unregistered
// naming the variable, with no probe, whatever autoPreview says.
func TestCheckAcceptanceTarget_ProvisionerUnregistered(t *testing.T) {
	shrinkProbeAttempts(t)
	for _, auto := range []bool{true, false} {
		host, hits := countingHealthz(t, probeExpectedSHA)
		r := &runResolver{getenv: envFuncFromMap(map[string]string{acceptancePreviewCmdEnv: "legacy"})}
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
			provisioning: resolveAcceptanceProvisioning(r.getenv, "sandbox"), autoPreview: auto,
		})
		if refusal == nil {
			t.Fatalf("autoPreview=%v: refusal = nil (warn=%q), want acceptance_provisioner_unregistered", auto, warn)
		}
		if refusal.Code != acceptanceProvisionerUnregisteredCode {
			t.Errorf("autoPreview=%v: Code = %q", auto, refusal.Code)
		}
		if !strings.Contains(refusal.Detail, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") ||
			!strings.Contains(refusal.Remediation, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
			t.Errorf("autoPreview=%v: detail/remediation do not name the variable: %q / %q", auto, refusal.Detail, refusal.Remediation)
		}
		if n := atomic.LoadInt64(hits); n != 0 {
			t.Errorf("autoPreview=%v: probe requests = %d, want 0", auto, n)
		}
	}
	t.Run("reserved-suffix name is refused even when its aliased variable is set", func(t *testing.T) {
		host, hits := countingHealthz(t, probeExpectedSHA)
		r := &runResolver{getenv: envFuncFromMap(map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_TEARDOWN_CMD": "x"})}
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, _ := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
			provisioning: resolveAcceptanceProvisioning(r.getenv, "dev_preview_teardown"),
		})
		if refusal == nil || refusal.Code != acceptanceProvisionerUnregisteredCode {
			t.Fatalf("refusal = %+v, want acceptance_provisioner_unregistered", refusal)
		}
		if !strings.Contains(refusal.Detail, "not a valid provisioner name") {
			t.Errorf("detail = %q", refusal.Detail)
		}
		if n := atomic.LoadInt64(hits); n != 0 {
			t.Errorf("probe requests = %d, want 0", n)
		}
	})
}

// TestCheckAcceptanceTarget_RegisteredProvisionerProceedsWithoutProbe: a
// declared and registered provisioner proceeds with no probe. The target
// serves a WRONG sha, so without the proceed branch the probe refuses stale.
func TestCheckAcceptanceTarget_RegisteredProvisionerProceedsWithoutProbe(t *testing.T) {
	shrinkProbeAttempts(t)
	host, hits := countingHealthz(t, "9f2c1ab")
	r := &runResolver{getenv: envFuncFromMap(map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD": "SENTINEL-up"})}
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
	refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
		provisioning: resolveAcceptanceProvisioning(r.getenv, "sandbox"), autoPreview: true,
	})
	if refusal != nil {
		t.Fatalf("refusal = %+v, want proceed", refusal)
	}
	if n := atomic.LoadInt64(hits); n != 0 {
		t.Errorf("probe requests = %d, want 0", n)
	}
	if !strings.Contains(warn, "sandbox") || !strings.Contains(warn, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
		t.Errorf("warning = %q, want provisioner and variable named", warn)
	}
	if strings.Contains(warn, "SENTINEL") {
		t.Errorf("warning = %q carries command text", warn)
	}
}

// TestCheckAcceptanceTarget_NoneProbesOnly: `none` under autoPreview probes;
// a wrong sha refuses stale WITHOUT a code, naming the externally managed
// target.
func TestCheckAcceptanceTarget_NoneProbesOnly(t *testing.T) {
	shrinkProbeAttempts(t)
	host, hits := countingHealthz(t, "9f2c1ab")
	r := &runResolver{getenv: envFuncFromMap(map[string]string{acceptancePreviewCmdEnv: "legacy"})}
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
	refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
		provisioning: resolveAcceptanceProvisioning(r.getenv, "none"), autoPreview: true,
	})
	if refusal == nil {
		t.Fatalf("refusal = nil (warn=%q), want stale", warn)
	}
	if refusal.Code != "" {
		t.Errorf("Code = %q, want none on a stale refusal", refusal.Code)
	}
	if !strings.Contains(refusal.Remediation, "externally managed") {
		t.Errorf("remediation = %q, want the externally managed target named", refusal.Remediation)
	}
	if n := atomic.LoadInt64(hits); n == 0 {
		t.Error("probe requests = 0, want the identity probe issued")
	}
}

// TestCheckAcceptanceTarget_UnconfiguredWithoutAutoPreviewProbes: without
// autoPreview an undeclared stage is probed as before; a verified target
// proceeds.
func TestCheckAcceptanceTarget_UnconfiguredWithoutAutoPreviewProbes(t *testing.T) {
	shrinkProbeAttempts(t)
	host, hits := countingHealthz(t, probeExpectedSHA)
	r := &runResolver{getenv: envFuncFromMap(nil)}
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
	refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
		provisioning: resolveAcceptanceProvisioning(r.getenv, ""),
	})
	if refusal != nil || warn != "" {
		t.Fatalf("got (%+v, %q), want proceed silently", refusal, warn)
	}
	if n := atomic.LoadInt64(hits); n == 0 {
		t.Error("probe requests = 0, want the probe issued")
	}
}

// TestCheckAcceptanceTarget_EmptyHeadOutranksProvisionerRefusals: the #3091
// empty-head refusal outranks both coded refusals and the registered proceed.
func TestCheckAcceptanceTarget_EmptyHeadOutranksProvisionerRefusals(t *testing.T) {
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{"localhost:8090"}, ExpectedHeadSHA: ""}
	for _, tc := range []struct {
		name     string
		env      map[string]string
		declared string
	}{
		{"unconfigured", nil, ""},
		{"unregistered", nil, "sandbox"},
		{"registered", map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD": "x"}, "sandbox"},
	} {
		r := &runResolver{getenv: envFuncFromMap(tc.env)}
		refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
			provisioning: resolveAcceptanceProvisioning(r.getenv, tc.declared), autoPreview: true,
		})
		if refusal == nil || !strings.Contains(refusal.Detail, acceptanceReasonHeadUnresolved) || refusal.Code != "" {
			t.Errorf("%s: got (%+v, %q), want the uncoded %s refusal", tc.name, refusal, warn, acceptanceReasonHeadUnresolved)
		}
	}
}

// TestCheckAcceptanceTarget_StaleRefusalIsToolNeutral: the stale and
// unreachable refusals name the provisioning, never `scripts/dev` or a
// command param.
func TestCheckAcceptanceTarget_StaleRefusalIsToolNeutral(t *testing.T) {
	shrinkProbeAttempts(t)
	stale, _ := countingHealthz(t, "9f2c1ab")
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachable := hostOf(closed.URL)
	closed.Close()
	for _, host := range []string{stale, unreachable} {
		r := &runResolver{getenv: envFuncFromMap(nil)}
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
		refusal, _ := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{
			workingDir: "/repo", provisioning: resolveAcceptanceProvisioning(r.getenv, ""),
		})
		if refusal == nil || refusal.PreviewAction == nil {
			t.Fatalf("host %s: refusal = %+v, want a refusal with a PreviewAction", host, refusal)
		}
		if strings.Contains(refusal.Remediation, "scripts/dev") || strings.Contains(refusal.PreviewAction.Reason, "scripts/dev") {
			t.Errorf("host %s: remediation names scripts/dev: %q", host, refusal.Remediation)
		}
		if _, ok := refusal.PreviewAction.Params["command"]; ok {
			t.Errorf("host %s: PreviewAction carries a command param", host)
		}
		if refusal.PreviewAction.Params["provisioner_source"] != "unconfigured" ||
			refusal.PreviewAction.Params["working_dir"] != "/repo" || refusal.PreviewAction.Params["target_host"] != host {
			t.Errorf("host %s: params = %v", host, refusal.PreviewAction.Params)
		}
	}
}

// TestCheckAcceptanceTarget_RendersTheAdmissionsCurrentHead is the fix-up
// staleness pin: two calls with two admissions carrying DIFFERENT
// ExpectedHeadSHAs must each render their OWN head. Nothing is cached across
// calls, so a fix-up push that moves the head is reflected on the NEXT dispatch.
func TestCheckAcceptanceTarget_RendersTheAdmissionsCurrentHead(t *testing.T) {
	shrinkProbeAttempts(t)
	ts := healthzServer(t, http.StatusOK, `{"git_sha":"9f2c1ab"}`) // stale for both
	host := hostOf(ts.URL)
	r := &runResolver{getenv: envFuncFromMap(nil)}

	const headA = "1111111aaaa"
	const headB = "2222222bbbb"
	for _, head := range []string{headA, headB} {
		adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: head}
		refusal, warn := r.checkAcceptanceTarget(context.Background(), adm, acceptanceTargetOpts{})
		if refusal == nil {
			t.Fatalf("head %s: refusal = nil (warn=%q), want a stale refusal", head, warn)
		}
		if refusal.ExpectedHeadSHA != head {
			t.Errorf("head %s: refusal.ExpectedHeadSHA = %q, want the CURRENT admission's head", head, refusal.ExpectedHeadSHA)
		}
		if refusal.PreviewAction == nil {
			t.Fatalf("head %s: PreviewAction = nil", head)
		}
		if got := refusal.PreviewAction.Params["expected_head_sha"]; got != head {
			t.Errorf("head %s: preview expected_head_sha = %q — nothing may be cached across calls", head, got)
		}
	}
}

func TestSpecProvisionSupply(t *testing.T) {
	const key = "FISHHAWK_RUNNER_SPEC_PROVISIONERS="
	const repo = "Acme/Widgets"
	dir := specProvisionCheckout(t, repo)
	host, hits := countingHealthz(t, probeExpectedSHA)
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"absent", []string{"OTHER=" + key + "1"}, "off"},
		{"observed_empty", []string{}, "off"},
		{"empty", []string{key}, "off"},
		{"off", []string{key + "0"}, "off"},
		{"true", []string{key + "true"}, "off"},
		{"padded", []string{key + " 1 "}, "off"},
		{"exact", []string{key + "1", "OTHER=0"}, "on"},
		{"last_off", []string{key + "1", key + "0"}, "off"},
		{"last_on", []string{key + "0", key + "1"}, "on"},
		{"future", nil, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := resolveStageProvisioning(specProvisionStage("enabled"), repo, tc.env, nil)
			if prov.supply != tc.want {
				t.Fatalf("supply = %q, want %q", prov.supply, tc.want)
			}
			got, refusal, warning := (&runResolver{}).checkAcceptanceDispatch(t.Context(), adm, acceptanceTargetOpts{workingDir: dir, dirProvided: true, provisioning: prov})
			if tc.want == "on" {
				if got != dir || refusal != nil || warning != "" {
					t.Fatalf("enabled checkout: %q %+v %q", got, refusal, warning)
				}
			} else if got != "" || refusal == nil || refusal.Code != "spec_provisioner_capability_missing" {
				t.Fatalf("want capability refusal, got dir=%q refusal=%+v", got, refusal)
			}
		})
	}
	t.Run("unknown_verdict", func(t *testing.T) {
		prov := resolveStageProvisioning(specProvisionStage("UNKNOWN_CANARY"), repo, []string{key + "1"}, nil)
		if prov.supply != "on" || prov.entitlement != "not_enabled" {
			t.Errorf("expected independent supply and denial, got %+v", prov)
		}
	})
	if atomic.LoadInt64(hits) != 0 {
		t.Fatal("spec provisioning probed /healthz")
	}
}

func TestSpecProvisionOrder(t *testing.T) {
	const repo = "Acme/Widgets"
	dir := specProvisionCheckout(t, repo)
	host, hits := countingHealthz(t, probeExpectedSHA)
	for _, tc := range []struct {
		name, supply, verdict, host, head string
		provided                          bool
		want, repair                      string
	}{
		{"all_faults", "0", "not_enabled", "", "", false, "spec_provisioner_capability_missing", "compatible runner"},
		{"supply_fixed", "1", "not_enabled", "", "", false, "acceptance_provisioner_not_enabled", "Enable the run repository"},
		{"entitled", "1", "enabled", "", "", false, "acceptance_target_unverifiable", "target host"},
		{"host_fixed", "1", "enabled", host, "", false, "acceptance_expected_head_unresolved", "head"},
		{"head_fixed", "1", "enabled", host, probeExpectedSHA, false, "acceptance_provisioner_checkout_mismatch", "working_dir"},
		{"off_only", "0", "enabled", host, probeExpectedSHA, true, "spec_provisioner_capability_missing", "compatible runner"},
		{"denied_only", "1", "not_enabled", host, probeExpectedSHA, true, "acceptance_provisioner_not_enabled", "Enable the run repository"},
		{"unknown_verdict", "1", "UNKNOWN_CANARY", host, probeExpectedSHA, true, "acceptance_provisioner_not_enabled", "Enable the run repository"},
		{"success", "1", "enabled", host, probeExpectedSHA, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.supply != "1" || tc.verdict != "enabled" {
				forbidCheckoutGit(t)
			}
			st := specProvisionStage(tc.verdict)
			st.AcceptanceProvisioner = "sandbox"
			p := resolveStageProvisioning(st, repo, []string{"FISHHAWK_RUNNER_SPEC_PROVISIONERS=" + tc.supply}, func(string) string { return "HOOK_CANARY" })
			opts := acceptanceTargetOpts{workingDir: dir, dirProvided: tc.provided, provisioning: p, autoPreview: true}
			adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{tc.host}, ExpectedHeadSHA: tc.head}
			r := &runResolver{}
			got, refusal, warning := r.checkAcceptanceDispatch(t.Context(), adm, opts)
			if tc.want == "" {
				if got != dir || refusal != nil || warning != "" {
					t.Fatalf("want checked checkout, got %q %+v %q", got, refusal, warning)
				}
				return
			}
			if got != "" || refusal == nil || refusal.Code != tc.want || !strings.HasPrefix(refusal.Detail, tc.want+": ") {
				t.Fatalf("want %s, got dir=%q refusal=%+v", tc.want, got, refusal)
			}
			if !isSpecProvisionRefusal(tc.want) {
				t.Errorf("missing spec refusal classification for %s", tc.want)
			}
			if !strings.Contains(refusal.Remediation, tc.repair) || !strings.Contains(refusal.Remediation, tc.want) {
				t.Errorf("missing repair for %s: %s", tc.want, refusal.Remediation)
			}
			assertSpecProvisionSetup(t, refusal.Remediation, repo)
			if refusal.PreviewAction == nil || refusal.PreviewAction.Action != "run_preview" {
				t.Fatalf("missing preview: %+v", refusal)
			}
			params := refusal.PreviewAction.Params
			if params["provisioner_source"] != "spec_argv" || params["runner_supply"] != p.supply || params["acceptance_provision_entitlement"] != p.entitlement ||
				params["target_host"] != tc.host || params["expected_head_sha"] != tc.head || (params["working_dir"] == dir) != tc.provided {
				t.Errorf("wrong preview params: %v", params)
			}
			raw := string(mustMarshal(t, refusal)) + warning
			for _, bad := range []string{"HOOK_CANARY", "UNKNOWN_CANARY", "sandbox", "_CMD", "register", "target.provisioner"} {
				if strings.Contains(raw, bad) {
					t.Errorf("refusal leaked %q: %s", bad, raw)
				}
			}
			if !tc.provided && strings.Contains(raw, dir) {
				t.Error("advertised implicit cwd")
			}
			compat, _ := r.checkAcceptanceTarget(t.Context(), adm, opts)
			if compat == nil || compat.Code != tc.want {
				t.Errorf("two-result gate returned %+v", compat)
			}
		})
	}
	if atomic.LoadInt64(hits) != 0 {
		t.Fatal("spec provisioning probed /healthz")
	}
	for _, code := range []string{"", "preview_unconfigured", "acceptance_provisioner_unregistered", "unknown"} {
		if isSpecProvisionRefusal(code) {
			t.Errorf("classified %q as spec", code)
		}
	}
}

func TestSpecProvisionAdmission(t *testing.T) {
	const repo = "Acme/Widgets"
	dir := specProvisionCheckout(t, repo)
	host, hits := countingHealthz(t, probeExpectedSHA)
	r := &runResolver{}
	for _, tc := range []struct {
		name string
		adm  *AcceptanceAdmissionResult
		want string
	}{
		{"positive", &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: probeExpectedSHA}, ""},
		{"nil", nil, ""},
		{"no_op", &AcceptanceAdmissionResult{}, ""},
		{"empty_hosts", &AcceptanceAdmissionResult{NeedsTarget: true, ExpectedHeadSHA: probeExpectedSHA}, "acceptance_target_unverifiable"},
		{"blank_first", &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{"  ", host}, ExpectedHeadSHA: probeExpectedSHA}, "acceptance_target_unverifiable"},
		{"no_head", &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}}, "acceptance_expected_head_unresolved"},
		{"blank_head", &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{host}, ExpectedHeadSHA: "  "}, "acceptance_expected_head_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := acceptanceTargetOpts{workingDir: dir, dirProvided: true, provisioning: resolveStageProvisioning(specProvisionStage("enabled"), repo, []string{"FISHHAWK_RUNNER_SPEC_PROVISIONERS=1"}, nil)}
			check := func(want string) {
				t.Helper()
				got, refusal, warning := r.checkAcceptanceDispatch(t.Context(), tc.adm, opts)
				if want == "" {
					if got != dir || refusal != nil || warning != "" {
						t.Fatalf("want checkout, got %q %+v %q", got, refusal, warning)
					}
				} else if got != "" || refusal == nil || refusal.Code != want {
					t.Fatalf("want %s, got dir=%q refusal=%+v", want, got, refusal)
				}
			}
			check(tc.want)
			if tc.want == "" {
				opts.dirProvided = false
				check("acceptance_provisioner_checkout_mismatch")
				opts.provisioning.entitlement = "not_enabled"
				check("acceptance_provisioner_not_enabled")
				opts.provisioning.supply = "off"
				check("spec_provisioner_capability_missing")
			}
		})
	}
	if atomic.LoadInt64(hits) != 0 {
		t.Fatal("spec provisioning probed /healthz")
	}
}
