package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/stageenv"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// --- per-stage environment (ADR-115 / #4019) run-level seam tests ----------

// stageEnvGolden decodes the SHARED wire golden the backend's
// TestPromptResponse_AcceptanceStageEnvironment pins (a real buildAcceptance
// render for an opted-in stage) through the runner's FetchedPrompt decoder.
func stageEnvGolden(t *testing.T) upload.FetchedPrompt {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "acceptance_stage_environment_prompt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got upload.FetchedPrompt
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	if !got.AcceptanceStageEnvironment || len(got.EgressTargetHosts) != 1 || got.EgressTargetHosts[0] != "localhost:8090" ||
		!strings.Contains(got.Prompt, "Target instance URL: http://localhost:8090\n") {
		t.Fatalf("golden is not the opted-in localhost:8090 render: %+v", got)
	}
	return got
}

// fakeStageEnvLease is the stageEnvLease a test seam returns. Release records
// whether the teardown hook's marker already existed when it ran.
type fakeStageEnvLease struct {
	portBase       int
	env            []string
	teardownMarker string

	mu                    sync.Mutex
	released              int
	teardownDoneAtRelease bool
}

func (l *fakeStageEnvLease) Env() []string { return l.env }
func (l *fakeStageEnvLease) PortBase() int { return l.portBase }
func (l *fakeStageEnvLease) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released == 0 && l.teardownMarker != "" {
		_, err := os.Stat(l.teardownMarker)
		l.teardownDoneAtRelease = err == nil
	}
	l.released++
}

// stageEnvSeam records stageEnvAllocate calls.
type stageEnvSeam struct {
	mu    sync.Mutex
	hosts []string
	lease *fakeStageEnvLease
	err   error
}

func (s *stageEnvSeam) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hosts...)
}

// withStageEnvSeam swaps stageEnvAllocate for a recorder returning lease (or
// err) for the test's duration.
func withStageEnvSeam(t *testing.T, lease *fakeStageEnvLease, err error) *stageEnvSeam {
	t.Helper()
	seam := &stageEnvSeam{lease: lease, err: err}
	orig := stageEnvAllocate
	stageEnvAllocate = func(stageID, host string) (stageEnvLease, error) {
		seam.mu.Lock()
		seam.hosts = append(seam.hosts, host)
		seam.mu.Unlock()
		if seam.err != nil {
			return nil, seam.err
		}
		return seam.lease, nil
	}
	t.Cleanup(func() { stageEnvAllocate = orig })
	return seam
}

// stageEnvFixture is one opted-in acceptance run: the golden prompt served on
// the fake backend, a /healthz target at 127.0.0.1:P serving the expected SHA,
// the golden's dev_preview provisioner registered with marker-writing hooks,
// and a fake lease whose port base is P.
type stageEnvFixture struct {
	fu                   *fakeUploader
	args                 []string
	port                 int
	provisioned, torn    string
	lease                *fakeStageEnvLease
	seam                 *stageEnvSeam
	allocatedAuthority   string
	expectedPromptBefore string
}

const stageEnvHookRecord = `printf '%s|%s|%s|%s' "$FISHHAWK_STAGE_PORT_BASE" "$FISHHAWK_STAGE_NAMESPACE" "$FISHHAWK_STAGE_ID" "$FISHHAWK_PREVIEW_TARGET_HOST" > `

func newStageEnvFixture(t *testing.T, fu *fakeUploader, args []string, expectedSHA string) *stageEnvFixture {
	t.Helper()
	golden := stageEnvGolden(t)
	fu.promptResp.Prompt = golden.Prompt
	fu.promptResp.EgressTargetHosts = golden.EgressTargetHosts
	fu.promptResp.AcceptanceProvisioner = golden.AcceptanceProvisioner
	fu.promptResp.AcceptanceStageEnvironment = golden.AcceptanceStageEnvironment
	fu.promptResp.AcceptanceExpectedHeadSHA = expectedSHA
	clearLegacyPreviewEnv(t)

	ts, _ := healthzServer(t, 200, `{"git_sha":"`+expectedSHA+`"}`)
	_, portStr, err := net.SplitHostPort(hostOf(ts))
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)

	f := &stageEnvFixture{fu: fu, args: args, port: port, provisioned: markerPath(t), torn: markerPath(t)}
	setProvisioner(t, golden.AcceptanceProvisioner, provisionerCmdSuffix, stageEnvHookRecord+f.provisioned)
	setProvisioner(t, golden.AcceptanceProvisioner, provisionerTeardownCmdSuffix, stageEnvHookRecord+f.torn)
	setProvisioner(t, golden.AcceptanceProvisioner, provisionerReadyTimeoutSecsSuffix, "5")
	f.lease = &fakeStageEnvLease{
		portBase: port,
		env: []string{
			stageenv.EnvPortBase + "=" + portStr,
			stageenv.EnvNamespace + "=" + stageenv.Namespace(acceptanceTestStageID),
			stageenv.EnvStageID + "=" + acceptanceTestStageID,
		},
		teardownMarker: f.torn,
	}
	f.seam = withStageEnvSeam(t, f.lease, nil)
	f.allocatedAuthority = "localhost:" + portStr
	return f
}

func (f *stageEnvFixture) wantHookRecord() string {
	return strconv.Itoa(f.port) + "|" + stageenv.Namespace(acceptanceTestStageID) + "|" + acceptanceTestStageID + "|" + f.allocatedAuthority
}

func assertRunnerFailed(t *testing.T, out, reason string) {
	t.Helper()
	failed := gateEventLine(t, out, "runner_failed")
	if !strings.Contains(failed, `"reason":"`+reason+`"`) || !strings.Contains(failed, `"category":"C"`) {
		t.Errorf("want category-C %s: %s", reason, failed)
	}
}

func envValue(env []string, key string) (string, int) {
	val, n := "", 0
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			val = v
			n++
		}
	}
	return val, n
}

// TestRun_AcceptanceStage_StageEnvironment_HooksGetEnvAndTargetRebinds: the
// seam is called with the declared host; both hooks see the lease's three
// variables and the rebound target; the gate verifies the rebound target; the
// agent's prompt, env, proxy and Seatbelt profile all name localhost:P and
// never the declared localhost:8090.
func TestRun_AcceptanceStage_StageEnvironment_HooksGetEnvAndTargetRebinds(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	f := newStageEnvFixture(t, fu, args, testExpectedSHA)
	// A token the rewrite must leave alone (localhost:8090 followed by a digit).
	fu.promptResp.Prompt += "\nUnrelated port: localhost:80901\n"
	withNetSandboxProbe(t, true, "")

	var proxyAllowed, proxyDeclared int
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	invoker.onInvoke = func(_ int, inv agent.Invocation) {
		proxyURL, _ := envValue(inv.BaseEnv, "HTTP_PROXY")
		pu, err := url.Parse(proxyURL)
		if err != nil {
			return
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
		for _, tc := range []struct {
			target string
			code   *int
		}{{"http://" + f.allocatedAuthority + "/healthz", &proxyAllowed}, {"http://localhost:8090/healthz", &proxyDeclared}} {
			resp, err := client.Get(tc.target)
			if err == nil {
				*tc.code = resp.StatusCode
				_ = resp.Body.Close()
			}
		}
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(f.args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if calls := f.seam.calls(); len(calls) != 1 || calls[0] != "localhost" {
		t.Errorf("seam calls = %q, want exactly one with host localhost", calls)
	}
	for name, marker := range map[string]string{"provision": f.provisioned, "teardown": f.torn} {
		b, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("%s hook did not run: %v\n%s", name, err, out)
		}
		if string(b) != f.wantHookRecord() {
			t.Errorf("%s hook saw %q, want %q", name, b, f.wantHookRecord())
		}
	}
	if v := gateEventLine(t, out, "acceptance_target_verified"); !strings.Contains(v, `"host":"`+f.allocatedAuthority+`"`) {
		t.Errorf("gate verified the wrong host (want %s): %s", f.allocatedAuthority, v)
	}
	alloc := gateEventLine(t, out, acceptanceEventStageEnvAllocated)
	for _, want := range []string{`"target_host":"` + f.allocatedAuthority + `"`, fmt.Sprintf(`"port_base":%d`, f.port), `"namespace":"` + stageenv.Namespace(acceptanceTestStageID) + `"`} {
		if !strings.Contains(alloc, want) {
			t.Errorf("allocated event missing %s: %s", want, alloc)
		}
	}
	if invoker.callIdx != 1 || invoker.gotInv == nil {
		t.Fatalf("agent invoked %d times, want 1", invoker.callIdx)
	}
	prompt := invoker.gotInv.Prompt
	if !strings.Contains(prompt, "Target instance URL: http://"+f.allocatedAuthority+"\n") {
		t.Errorf("prompt target line not rebound to %s", f.allocatedAuthority)
	}
	if strings.Contains(strings.ReplaceAll(prompt, "localhost:80901", ""), "localhost:8090") {
		t.Errorf("prompt still names the declared localhost:8090")
	}
	if !strings.Contains(prompt, "localhost:80901") {
		t.Errorf("the rewrite touched localhost:80901 (a digit follows the declared authority)")
	}
	for _, kv := range f.lease.env {
		k, want, _ := strings.Cut(kv, "=")
		if got, n := envValue(invoker.gotInv.BaseEnv, k); n != 1 || got != want {
			t.Errorf("agent env %s = %q (x%d), want %q once", k, got, n, want)
		}
	}
	if proxyAllowed != http.StatusOK {
		t.Errorf("proxy GET %s = %d, want 200 (the rebound target is on the allow-list)", f.allocatedAuthority, proxyAllowed)
	}
	if proxyDeclared != http.StatusForbidden {
		t.Errorf("proxy GET localhost:8090 = %d, want 403 (the declared port is not on the allow-list)", proxyDeclared)
	}
	if w := invoker.gotInv.ExecWrapper; len(w) != 3 {
		t.Errorf("ExecWrapper = %q, want sandbox-exec -p <profile>", w)
	} else {
		if !strings.Contains(w[2], `(remote ip "localhost:`+strconv.Itoa(f.port)+`")`) {
			t.Errorf("Seatbelt profile does not admit %s:\n%s", f.allocatedAuthority, w[2])
		}
		if strings.Contains(w[2], `"localhost:8090"`) {
			t.Errorf("Seatbelt profile admits the declared localhost:8090:\n%s", w[2])
		}
	}
	if f.lease.released != 1 {
		t.Errorf("lease released %d times, want 1", f.lease.released)
	}
}

// TestRun_AcceptanceStage_StageEnvironment_PersistedScenarioNamesDeclaredTarget:
// the agent's passed verdict names localhost:P in every row field; the
// scenario pushed to the run branch names localhost:8090 and never localhost:P,
// while the shipped verdict keeps the allocated target_url as driven.
func TestRun_AcceptanceStage_StageEnvironment_PersistedScenarioNamesDeclaredTarget(t *testing.T) {
	_, origin, fu, args := acceptanceReplayStageSetup(t)
	f := newStageEnvFixture(t, fu, args, fu.promptResp.AcceptanceExpectedHeadSHA)
	a := f.allocatedAuthority
	verdict := `{"verdict":"passed","target_url":"http://` + a + `","criteria":[` +
		`{"id":"AC1","result":"passed","steps_taken":"GET http://` + a + `/healthz","expected":"200 from ` + a + `",` +
		`"observed":"200 from http://` + a + `/healthz","repro_handle":"curl -s http://` + a + `/healthz"},` +
		`{"id":"AC2","result":"skipped"}]}`
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(verdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(f.args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if pushedReport(fu) == nil {
		t.Fatalf("no acceptance_scenarios_pushed report:\n%s", stderr.String())
	}
	yaml := tgit(t, origin, "show", "refs/heads/fishhawk/run-x:acceptance/scenarios/issue-101/AC1.yaml")
	if strings.Contains(yaml, a) {
		t.Errorf("persisted scenario names the allocated %s:\n%s", a, yaml)
	}
	for _, want := range []string{"GET http://localhost:8090/healthz", "200 from localhost:8090", "curl -s http://localhost:8090/healthz"} {
		if !strings.Contains(yaml, want) {
			t.Errorf("persisted scenario missing %q:\n%s", want, yaml)
		}
	}
	if fu.gotAcceptanceArgs == nil || !strings.Contains(string(fu.gotAcceptanceArgs.Body), `"target_url":"http://`+a+`"`) {
		t.Errorf("the shipped verdict must keep the allocated target_url as driven")
	}
}

// TestRun_AcceptanceStage_StageEnvironment_LeaseReleasedAfterTeardown (FO
// constraint #2 item C): the lease is released only AFTER the preview
// teardown. On the normal path the synchronous releaseAcceptancePreview tears
// down first, which would mask a reversed defer order, so this test exits
// through `--agent nope`: the acceptance block provisions (gate verified),
// then selectInvoker fails agent_select before any invocation and before the
// synchronous release. Only the deferred gateTeardown can tear down, and with
// `defer lease.Release()` registered after it, LIFO would release first.
func TestRun_AcceptanceStage_StageEnvironment_LeaseReleasedAfterTeardown(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	f := newStageEnvFixture(t, fu, append(args, "--agent", "nope"), testExpectedSHA)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(f.args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if _, err := os.Stat(f.provisioned); err != nil {
		t.Fatalf("exit path did not reach provision (setup must not refuse `nope` earlier): %v\n%s", err, out)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if !strings.Contains(out, `"reason":"agent_select"`) {
		t.Fatalf("exit path is not agent_select:\n%s", out)
	}
	if strings.Contains(out, `"event":"`+acceptanceEventPreviewReleased+`"`) {
		t.Fatalf("the synchronous release ran, so it would mask the defer order:\n%s", out)
	}
	if _, err := os.Stat(f.torn); err != nil {
		t.Fatalf("the deferred teardown did not run: %v", err)
	}
	if f.lease.released != 1 || !f.lease.teardownDoneAtRelease {
		t.Errorf("lease released %d times, teardown done at release = %v; want once, after teardown",
			f.lease.released, f.lease.teardownDoneAtRelease)
	}
	t.Logf("exit path: --agent nope (agent_select), synchronous release skipped")
}

// TestRun_AcceptanceStage_StageEnvironment_AllocationFailure_FailsPreSpawn: a
// seam error, ErrLockDirUnsafe from the seam, and the REAL allocator with a
// garbage FISHHAWK_STAGE_PORT_POOL each fail category-C
// acceptance_stage_environment_unallocated with no hook and no spawn.
func TestRun_AcceptanceStage_StageEnvironment_AllocationFailure_FailsPreSpawn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seamErr error
		real    bool
		detail  string
	}{
		{"seam error", errors.New("boom"), false, "boom"},
		{"lock dir unsafe", fmt.Errorf("%w: /tmp/x has mode 0755", stageenv.ErrLockDirUnsafe), false, "lock directory unsafe"},
		{"real allocator, garbage pool", nil, true, stageenv.PoolEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fu, args := acceptanceStageSetup(t)
			f := newStageEnvFixture(t, fu, args, testExpectedSHA)
			if tc.real {
				// Undo the fixture's fake seam so the production allocator runs.
				stageEnvAllocate = origStageEnvAllocate
				t.Setenv(stageenv.PoolEnv, "garbage")
			} else {
				f.seam.err = tc.seamErr
			}
			invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
			withFakeInvoker(t, invoker)

			var stderr strings.Builder
			if got := run(f.args, &stderr); got != exitFailure {
				t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
			}
			out := stderr.String()
			assertRunnerFailed(t, out, acceptanceReasonStageEnvUnallocated)
			if !strings.Contains(gateEventLine(t, out, "runner_failed"), tc.detail) {
				t.Errorf("failure detail does not name %q:\n%s", tc.detail, out)
			}
			if invoker.callIdx != 0 {
				t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
			}
			if _, err := os.Stat(f.provisioned); !os.IsNotExist(err) {
				t.Errorf("provision hook ran on an allocation failure (stat err %v)", err)
			}
		})
	}
}

// origStageEnvAllocate is the production seam, captured before any test
// swaps it.
var origStageEnvAllocate = stageEnvAllocate

// TestRun_AcceptanceStage_StageEnvironment_UnrebindableHost_FailsPreSpawn: a
// target host other than localhost / 127.0.0.1, or a host list that is not
// exactly one entry, fails category-C acceptance_stage_environment_unbound
// with ZERO seam calls (no allocation) and no spawn.
func TestRun_AcceptanceStage_StageEnvironment_UnrebindableHost_FailsPreSpawn(t *testing.T) {
	for _, hosts := range [][]string{
		{"staging.example.com:443"},
		{"127.0.0.2:9000"},
		{"localhost:8090", "localhost:8091"},
	} {
		t.Run(strings.Join(hosts, ","), func(t *testing.T) {
			_, fu, args := acceptanceStageSetup(t)
			f := newStageEnvFixture(t, fu, args, testExpectedSHA)
			fu.promptResp.EgressTargetHosts = hosts
			invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
			withFakeInvoker(t, invoker)

			var stderr strings.Builder
			if got := run(f.args, &stderr); got != exitFailure {
				t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
			}
			assertRunnerFailed(t, stderr.String(), acceptanceReasonStageEnvUnbound)
			if calls := f.seam.calls(); len(calls) != 0 {
				t.Errorf("seam called %q, want no allocation for an unrebindable host", calls)
			}
			if invoker.callIdx != 0 {
				t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
			}
			if _, err := os.Stat(f.provisioned); !os.IsNotExist(err) {
				t.Errorf("provision hook ran (stat err %v)", err)
			}
		})
	}
}

// TestRun_AcceptanceStage_StageEnvironment_PromptWithoutTargetLine_FailsPreSpawn:
// the served prompt is the golden's REAL render with only its
// `Target instance URL:` line removed. The output contract still names
// http://localhost:8090, so the rewrite count is non-zero, and the target
// serves the expected SHA: without the target-line guard the agent spawns.
func TestRun_AcceptanceStage_StageEnvironment_PromptWithoutTargetLine_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	f := newStageEnvFixture(t, fu, args, testExpectedSHA)
	stripped := strings.Replace(fu.promptResp.Prompt, "Target instance URL: http://localhost:8090\n", "", 1)
	if stripped == fu.promptResp.Prompt || !strings.Contains(stripped, "http://localhost:8090") {
		t.Fatal("fixture: the stripped render must lose only the target line and keep the output-contract example")
	}
	fu.promptResp.Prompt = stripped
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(f.args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	assertRunnerFailed(t, stderr.String(), acceptanceReasonStageEnvUnbound)
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if f.lease.released != 1 {
		t.Errorf("lease released %d times, want 1 on the pre-spawn exit", f.lease.released)
	}
}

// TestRun_AcceptanceStage_NotOptedIn_HookEnvUnchanged: with no opt-in and
// ambient FISHHAWK_STAGE_* on the runner env, the hooks and the agent see
// none of them, the seam is never called, the target is not rebound and the
// prompt is served unchanged.
func TestRun_AcceptanceStage_NotOptedIn_HookEnvUnchanged(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	f := newStageEnvFixture(t, fu, args, testExpectedSHA)
	fu.promptResp.AcceptanceStageEnvironment = false
	declared := "127.0.0.1:" + strconv.Itoa(f.port)
	fu.promptResp.EgressTargetHosts = []string{declared}
	t.Setenv(stageenv.EnvPortBase, "1")
	t.Setenv(stageenv.EnvNamespace, "ambient")
	t.Setenv(stageenv.EnvStageID, "ambient-stage")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(f.args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if calls := f.seam.calls(); len(calls) != 0 {
		t.Errorf("seam called %q on a stage that has not opted in", calls)
	}
	for name, marker := range map[string]string{"provision": f.provisioned, "teardown": f.torn} {
		b, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("%s hook did not run: %v", name, err)
		}
		if want := "|||" + declared; string(b) != want {
			t.Errorf("%s hook saw %q, want %q (no FISHHAWK_STAGE_*, target not rebound)", name, b, want)
		}
	}
	if strings.Contains(out, acceptanceEventStageEnvAllocated) {
		t.Errorf("allocated event on a stage that has not opted in:\n%s", out)
	}
	if invoker.gotInv == nil || invoker.gotInv.Prompt != fu.promptResp.Prompt {
		t.Errorf("prompt changed on a stage that has not opted in")
	}
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, "FISHHAWK_STAGE_") {
			t.Errorf("agent env carries %q on a stage that has not opted in", kv)
		}
	}
}

// TestPromptNamesDeclaredTarget pins the guard's line anchoring and its
// digit boundary.
func TestPromptNamesDeclaredTarget(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"### Target instance\n\nTarget instance URL: http://localhost:8090\n", true},
		{"Target instance URL: http://localhost:8090", true},
		{"Target instance URL: http://localhost:80901\n", false},
		{"see http://localhost:8090 in the output contract\n", false},
		{"xTarget instance URL: http://localhost:8090\n", false},
		{"Target instance URL: http://localhost:80901\nTarget instance URL: http://localhost:8090/\n", true},
	} {
		if got := promptNamesDeclaredTarget(tc.text, "localhost:8090"); got != tc.want {
			t.Errorf("promptNamesDeclaredTarget(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestRun_AcceptanceStage_StageEnvironment_WatchAuthority(t *testing.T) {
	repo, fu, args := acceptanceStageSetup(t)
	head := gitHead(t, repo)
	f := newStageEnvFixture(t, fu, args, head)
	oldDir, oldStart := acceptanceTreeDir, startAcceptanceTargetWatch
	acceptanceTreeDir = t.TempDir()
	t.Cleanup(func() { acceptanceTreeDir, startAcceptanceTargetWatch = oldDir, oldStart })

	var starts, samples int
	startAcceptanceTargetWatch = func(ctx context.Context, seed targetWatchSeed, probe targetWatchProbe) *acceptanceTargetWatch {
		starts++
		if seed.authority != f.allocatedAuthority || seed.expectedSHA != head || !seed.everVerified {
			t.Errorf("watch seed %+v, want verified allocated authority %s at %s", seed, f.allocatedAuthority, head)
		}
		// Block periodic work. The only sample must be the synchronous
		// final check. Never dial the golden's original localhost:8090.
		return newAcceptanceTargetWatch(ctx, seed, func(ctx context.Context, host, sha string) probeResult {
			samples++
			if host != f.allocatedAuthority || sha != head {
				t.Errorf("watch probed %s at %s, want %s at %s", host, sha, f.allocatedAuthority, head)
				return probeResult{outcome: probeVerified}
			}
			if _, err := os.Stat(f.torn); !os.IsNotExist(err) || f.lease.released != 0 {
				t.Error("watch probed after teardown or lease release")
			}
			return probe(ctx, host, sha)
		}, time.Now, func(ctx context.Context, d time.Duration) bool {
			if d == targetWatchInterval {
				<-ctx.Done()
			}
			return ctx.Err() == nil
		})
	}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})
	var log strings.Builder
	if code := run(args, &log); code != exitOK || starts != 1 || samples != 1 || f.lease.released != 1 || !f.lease.teardownDoneAtRelease {
		t.Errorf("run=%d starts=%d samples=%d releases=%d torn at release=%t\n%s", code, starts, samples, f.lease.released, f.lease.teardownDoneAtRelease, log.String())
	}
}
