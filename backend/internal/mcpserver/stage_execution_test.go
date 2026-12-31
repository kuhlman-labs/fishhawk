package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// numberedBackend sits between a resolver and its fake backend. It adds the
// attempt number to every successful host-dispatch answer and records the
// failure reports, so one test covers verbs whose fakes share no code.
type numberedBackend struct {
	mu    sync.Mutex
	reaps []reapFailureRequest
}

const numberedExecution = 7

func numberBackend(t *testing.T, r *runResolver) *numberedBackend {
	t.Helper()
	target, err := url.Parse(r.api.baseURL)
	if err != nil {
		t.Fatal(err)
	}
	n := &numberedBackend{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK || !strings.HasSuffix(resp.Request.URL.Path, "/host-dispatch") {
			return nil
		}
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return err
		}
		body["stage_execution"] = numberedExecution
		raw, _ := json.Marshal(body)
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/reap-failure") {
			raw, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(raw))
			var body reapFailureRequest
			_ = json.Unmarshal(raw, &body)
			n.mu.Lock()
			n.reaps = append(n.reaps, body)
			n.mu.Unlock()
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.api.baseURL = srv.URL
	return n
}

func (n *numberedBackend) reports() []reapFailureRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]reapFailureRequest(nil), n.reaps...)
}

func stageExecutionEntries(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, stageExecutionEnv+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// Every path that starts a runner names the attempt of the admission it started
// from, to the runner and in the report about its end. The number this process
// inherited belongs to whatever started it.
func TestEveryStartNamesItsAdmission(t *testing.T) {
	type started struct {
		env    []string
		report detachedFailureReporter
		waits  bool // the verb waits for the runner itself and reports in place
	}
	fromCall := func(c detachedSpawnCall) started { return started{env: c.env, report: c.report} }
	admitCaptured := func(t *testing.T, specs *[]slotWaiterSpec) {
		t.Helper()
		if len(*specs) != 1 {
			t.Fatalf("queued waiters = %d, want 1", len(*specs))
		}
		_, done := slotWaiters.start((*specs)[0])
		waitDone(t, done)
	}
	only := func(t *testing.T, calls []detachedSpawnCall) started {
		t.Helper()
		if len(calls) != 1 {
			t.Fatalf("spawns = %d, want 1", len(calls))
		}
		return fromCall(calls[0])
	}
	stageIn := func(runID uuid.UUID, dir string) RunStageInput {
		return RunStageInput{RunID: runID.String(), Workflow: "feature_change", Stage: "implement", WorkingDir: dir, GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false)}
	}

	paths := map[string]func(t *testing.T) (started, *numberedBackend){
		"dispatch_stage": func(t *testing.T) (started, *numberedBackend) {
			f, r := newSlotDispatchFake(t, http.StatusOK, `{"transitioned":true,"stage_state":"dispatched"}`)
			n := numberBackend(t, r)
			spawn := &fakeDetachedSpawn{}
			saved := dispatchSpawnDetached
			dispatchSpawnDetached = spawn.fn
			t.Cleanup(func() { dispatchSpawnDetached = saved })
			if _, _, err := r.dispatchStage(context.Background(), nil, f.input()); err != nil {
				t.Fatal(err)
			}
			return only(t, spawn.snapshot()), n
		},
		"dispatch_stage from the queue": func(t *testing.T) (started, *numberedBackend) {
			f, r := newSlotDispatchFake(t, http.StatusConflict, slotQueuedBody)
			r.api.hostLabel = fixedHostLabel("h1")
			n := numberBackend(t, r)
			queuedRunStageSeams(t) // restores the seam below
			spawn := &fakeDetachedSpawn{}
			dispatchSpawnDetached = spawn.fn
			specs := captureSlotWaiterStarts(t)
			if _, _, err := r.dispatchStage(context.Background(), nil, f.input()); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.markerStatus, f.markerBody = http.StatusOK, `{"transitioned":true,"stage_state":"dispatched"}`
			f.mu.Unlock()
			admitCaptured(t, specs)
			return only(t, spawn.snapshot()), n
		},
		"run_stage": func(t *testing.T) (started, *numberedBackend) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			n := numberBackend(t, r)
			captureArgv(t)
			var cmd *exec.Cmd
			inner := runStageCommand
			runStageCommand = func(b string, a ...string) *exec.Cmd { cmd = inner(b, a...); return cmd }
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "implement", "pending")
			if _, _, err := r.runStage(context.Background(), nil, stageIn(runID, t.TempDir())); err != nil {
				t.Fatal(err)
			}
			return started{env: cmd.Env, waits: true}, n
		},
		"run_stage from the queue": func(t *testing.T) (started, *numberedBackend) {
			fb, srv := newFakeBackend(t)
			sc, r := newQueuedMarkerResolver(t, srv)
			n := numberBackend(t, r)
			queuedRunStageSeams(t) // restores the seam below
			spawn := &fakeDetachedSpawn{}
			dispatchSpawnDetached = spawn.fn
			specs := captureSlotWaiterStarts(t)
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "implement", "awaiting_host_dispatch")
			if _, _, err := r.runStage(context.Background(), nil, stageIn(runID, t.TempDir())); err != nil {
				t.Fatal(err)
			}
			sc.admit()
			admitCaptured(t, specs)
			return only(t, spawn.snapshot()), n
		},
		"drive_run": func(t *testing.T) (started, *numberedBackend) {
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
			})
			f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			t.Cleanup(srv.Close)
			n := numberBackend(t, r)
			spawn := &fakeDetachedSpawn{}
			r.driveSpawn = spawn.fn
			r.driveMaxWallclock = 200 * time.Millisecond
			if _, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"}); err != nil {
				t.Fatal(err)
			}
			return only(t, spawn.snapshot()), n
		},
		"drive_run from the queue": func(t *testing.T) (started, *numberedBackend) {
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
			})
			f.hostDispatchQueued = true
			f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			t.Cleanup(srv.Close)
			n := numberBackend(t, r)
			queuedDriveSeams(t)
			r.getenv = driveRunnerBinEnv(func() string { return "/fake/fishhawk-runner" })
			spawn := &fakeDetachedSpawn{}
			r.driveSpawn = spawn.fn
			specs := captureSlotWaiterStarts(t)
			if _, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"}); err != nil {
				t.Fatal(err)
			}
			f.admitQueued()
			admitCaptured(t, specs)
			return only(t, spawn.snapshot()), n
		},
		"run_children": func(t *testing.T) (started, *numberedBackend) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			n := numberBackend(t, r)
			captureArgv(t)
			spawn := withFakeDetachedSpawn(t)
			parent, child := uuid.New(), uuid.New()
			seedChildRun(fb, child, "awaiting_host_dispatch")
			seedPlanDecomposed(fb, parent, []string{child.String()}, 1)
			if _, _, err := r.runChildren(context.Background(), nil, runChildrenIn(parent)); err != nil {
				t.Fatal(err)
			}
			return only(t, spawn.snapshot()), n
		},
		"run_children from the queue": func(t *testing.T) (started, *numberedBackend) {
			fb, srv := newFakeBackend(t)
			sc, r := newQueuedMarkerResolver(t, srv)
			n := numberBackend(t, r)
			spawn := queuedRunChildrenSeams(t)
			specs := captureSlotWaiterStarts(t)
			parent, child := uuid.New(), uuid.New()
			seedChildRun(fb, child, "awaiting_host_dispatch")
			seedPlanDecomposed(fb, parent, []string{child.String()}, 1)
			if _, _, err := r.runChildren(context.Background(), nil, runChildrenIn(parent)); err != nil {
				t.Fatal(err)
			}
			sc.admit()
			admitCaptured(t, specs)
			return only(t, spawn.snapshot()), n
		},
		"host dispatcher, again after a dead runner": func(t *testing.T) (started, *numberedBackend) {
			h := newHDHarness(t)
			n := numberBackend(t, h.d.r)
			spawn := &fakeDetachedSpawn{}
			h.d.spawn = spawn.fn
			h.d.environ = func() []string { return []string{"PATH=/usr/bin", stageExecutionEnv + "=3"} }
			if o := h.eval(t, staleRun(h, time.Hour)); !o.Spawned || !o.Respawn {
				t.Fatalf("eval = %+v, want spawned again", o)
			}
			return only(t, spawn.snapshot()), n
		},
		"host dispatcher": func(t *testing.T) (started, *numberedBackend) {
			h := newHDHarness(t)
			n := numberBackend(t, h.d.r)
			spawn := &fakeDetachedSpawn{}
			h.d.spawn = spawn.fn
			h.d.environ = func() []string { return []string{"PATH=/usr/bin", stageExecutionEnv + "=3"} }
			if o := h.eval(t, h.addRun(nil)); !o.Spawned {
				t.Fatalf("eval = %+v, want spawned", o)
			}
			return only(t, spawn.snapshot()), n
		},
	}
	for name, start := range paths {
		for _, inherited := range []string{"3", "manual"} {
			t.Run(name+"/inherited "+inherited, func(t *testing.T) {
				t.Setenv(stageExecutionEnv, inherited)
				got, n := start(t)
				want := stageExecutionEnv + "=" + strconv.Itoa(numberedExecution)
				if e := stageExecutionEntries(got.env); len(e) != 1 || e[0] != want {
					t.Errorf("runner environment = %v, want only %s", e, want)
				}
				if got.waits {
					return
				}
				if got.report == nil {
					t.Fatal("a detached start without a reporter")
				}
				before := len(n.reports())
				if err := got.report(context.Background(), "C", "runner died", "", 1); err != nil {
					t.Fatal(err)
				}
				after := n.reports()
				if len(after) != before+1 || after[before].ExpectedExecution != numberedExecution || after[before].ExpectedState != nil {
					t.Errorf("report = %+v, want attempt %d and no state", after[before:], numberedExecution)
				}
			})
		}
	}
}

// A backend without attempt numbers gets none back, and the inherited number is
// removed all the same.
func TestStageExecution_OlderBackendNamesNone(t *testing.T) {
	env := withStageExecution([]string{"A=1", stageExecutionEnv + "=3"}, &HostDispatchResult{Transitioned: true})
	if len(env) != 1 || env[0] != "A=1" {
		t.Errorf("env = %v, want only A=1", env)
	}
	raw, _ := json.Marshal(reapFailureRequest{Category: "C", Reason: "x"})
	if bytes.Contains(raw, []byte("expected_execution")) {
		t.Errorf("body = %s, want no attempt", raw)
	}
}

// The answer that admitted the stage was lost. The next one says it is dispatched
// already, and the runner is started from that one.
func TestSlotWaiter_NamesItsAdmissionAfterALostAnswer(t *testing.T) {
	m := &seqMarker{
		answers: []markerAnswer{transportAnswer, {res: &HostDispatchResult{StageState: "dispatched", StageExecution: numberedExecution}}},
		stageWait: &RunStageWait{State: "dispatched", Concurrency: &StageConcurrency{
			Status: concurrencyStatusHolding, Host: "h1", AdmissionNonce: testSlotNonce}},
	}
	spec := testSlotSpec(m, &slotSpawnRecorder{})
	spawn := &fakeDetachedSpawn{}
	spec.spawn = spawn.fn
	var reported *HostDispatchResult
	spec.report = func(admit *HostDispatchResult) detachedFailureReporter {
		reported = admit
		return func(context.Context, string, string, string, int) error { return nil }
	}
	_, done := slotWaiters.start(spec)
	waitDone(t, done)
	calls := spawn.snapshot()
	if len(calls) != 1 || calls[0].report == nil || reported.execution() != numberedExecution {
		t.Fatalf("spawns = %d, reporter for %+v; want one for attempt %d", len(calls), reported, numberedExecution)
	}
	if e := stageExecutionEntries(calls[0].env); len(e) != 1 || e[0] != stageExecutionEnv+"="+strconv.Itoa(numberedExecution) {
		t.Errorf("runner environment = %v, want attempt %d", e, numberedExecution)
	}
}

// The slot waiter's report of a failed start names the admission too.
func TestSlotWaiter_FailedStartNamesItsAdmission(t *testing.T) {
	var got reapFailureRequest
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})
	spec := testSlotSpec(&seqMarker{}, &slotSpawnRecorder{})
	spec.marker = c
	spec.spawn = func(string, []string, []string, string, string, detachedFailureReporter, detachedStageStateProbe) (string, error) {
		return "", errors.New("no runner")
	}
	spawnOrRelease(context.Background(), spec, &HostDispatchResult{Transitioned: true, StageExecution: numberedExecution})
	if got.ExpectedExecution != numberedExecution || got.ExpectedState == nil || *got.ExpectedState != "dispatched" {
		t.Errorf("report = %+v, want attempt %d in state dispatched", got, numberedExecution)
	}
}

// Sending a refused report again cannot change the answer. Both loops stop: the
// one that shortens the body, and the one that waits for the backend.
func TestReport_AttemptRefusalIsSentOnce(t *testing.T) {
	savedBackoff := reapReportBackoff
	reapReportBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { reapReportBackoff = savedBackoff })
	for _, code := range []string{stageAttemptSupersededCode, stageAttemptRequiredCode} {
		t.Run(code, func(t *testing.T) {
			calls := 0
			c := releaseTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"no"}}`))
			})
			report := c.failureReporter(uuid.New(), uuid.New(), &HostDispatchResult{StageExecution: 1})
			reportDetachedFailureWithRetry("r", "s", "died", strings.Repeat("d", 200*1024), 1, report)
			if calls != 1 {
				t.Errorf("requests = %d, want 1", calls)
			}
		})
	}
}

// The shortened body names the attempt as well.
func TestReport_ShortenedBodyKeepsTheAttempt(t *testing.T) {
	var got []reapFailureRequest
	c := releaseTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var b reapFailureRequest
		_ = json.NewDecoder(r.Body).Decode(&b)
		if got = append(got, b); len(got) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":{"code":"body_too_large"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})
	})
	if _, err := c.ReportStageFailure(context.Background(), uuid.New(), uuid.New(), numberedExecution, "C", "x", strings.Repeat("d", 200*1024), 1); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ExpectedExecution != numberedExecution || got[1].ExpectedExecution != numberedExecution {
		t.Errorf("bodies name attempts %+v, want %d twice", got, numberedExecution)
	}
}

// fishhawk_run_stage waits for its runner and has no reaper. A runner whose
// prompt request the backend refused for the attempt is reported; one that
// belongs to an earlier attempt, or failed otherwise, is not.
func TestRunStage_ReportsARefusedStart(t *testing.T) {
	for _, tc := range []struct {
		name, line, state string
		reports           int
		unread            bool // the state cannot be read after the exit
	}{
		{"refused", `{"event":"runner_failed","reason":"fetch_prompt","detail":"stage_attempt_required: update the runner"}`, "failed", 1, false},
		{"refused and unread", `{"event":"runner_failed","reason":"fetch_prompt","detail":"stage_attempt_required: update the runner"}`, "failed", 1, true},
		{"superseded", `{"event":"runner_failed","reason":"fetch_prompt","detail":"stage_attempt_superseded: earlier attempt"}`, "dispatched", 0, false},
		{"other failure", `{"event":"runner_failed","reason":"config","detail":"x"}`, "dispatched", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			n := numberBackend(t, r)
			captureArgv(t)
			runID, stageID := uuid.New(), uuid.New()
			runStageCommand = func(string, ...string) *exec.Cmd {
				if tc.unread {
					fb.mu.Lock()
					fb.stagesStatusByRun[runID] = http.StatusInternalServerError
					fb.mu.Unlock()
				}
				return exec.Command("sh", "-c", "echo '"+tc.line+"' >&2; exit 1")
			}
			seedStageOfType(fb, runID, stageID, "plan", "pending")
			_, out, err := r.runStage(context.Background(), nil, RunStageInput{RunID: runID.String(), Workflow: "feature_change", Stage: "plan", GitHubRepo: "x/y"})
			if err != nil {
				t.Fatal(err)
			}
			got := n.reports()
			if len(got) != tc.reports || out.StageState != tc.state {
				t.Fatalf("reports = %+v, stage_state = %q; want %d reports and %q", got, out.StageState, tc.reports, tc.state)
			}
			if tc.reports == 1 && (got[0].ExpectedExecution != numberedExecution || got[0].ExpectedState == nil || *got[0].ExpectedState != "dispatched") {
				t.Errorf("report = %+v, want attempt %d in state dispatched", got[0], numberedExecution)
			}
		})
	}
}

// fishhawk_reap_stage names the attempt from the reading it took the state from,
// finds the stage however its id is spelled, and refuses when the stage was
// reopened between its two readings, even into the same state.
func TestReapStage_NamesTheAttemptItRead(t *testing.T) {
	seed := func(t *testing.T) (*fakeBackend, *runResolver, uuid.UUID, uuid.UUID) {
		fb, srv := newFakeBackend(t)
		runID, stageID := uuid.New(), uuid.New()
		seedLocalRun(fb, runID)
		seedStrandedStage(fb, runID, stageID.String(), "dispatched")
		fb.stagesByRun[runID][0].StageExecution = 4
		r, _ := reapResolver(t, srv, runnerDead)
		return fb, r, runID, stageID
	}
	t.Run("sends it", func(t *testing.T) {
		fb, r, runID, stageID := seed(t)
		if _, _, err := r.reapStage(context.Background(), nil, ReapStageInput{RunID: runID.String(), StageID: strings.ToUpper(stageID.String())}); err != nil {
			t.Fatal(err)
		}
		if got := fb.reapFailureByStage[stageID]; len(got) != 1 || got[0].ExpectedExecution != 4 {
			t.Errorf("reports = %+v, want one for attempt 4", got)
		}
	})
	t.Run("reopened between the readings", func(t *testing.T) {
		fb, r, runID, stageID := seed(t)
		r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict {
			fb.mu.Lock()
			fb.stagesByRun[runID][0].StageExecution = 5
			fb.mu.Unlock()
			return runnerDead
		}
		_, _, err := r.reapStage(context.Background(), nil, ReapStageInput{RunID: runID.String(), StageID: stageID.String()})
		if err == nil || !strings.Contains(err.Error(), "attempt 4") || !strings.Contains(err.Error(), "attempt 5") || reapHops(fb) != 0 {
			t.Errorf("err = %v, reports = %d; want a refusal that names both attempts and no report", err, reapHops(fb))
		}
	})
	t.Run("reopened before the report", func(t *testing.T) {
		fb, r, runID, stageID := seed(t)
		fb.reapFailureStatus = http.StatusConflict
		fb.reapFailureErrBody = `{"error":{"code":"stage_attempt_superseded","message":"earlier attempt"}}`
		_, _, err := r.reapStage(context.Background(), nil, ReapStageInput{RunID: runID.String(), StageID: stageID.String()})
		if err == nil || !strings.Contains(err.Error(), "was NOT failed") || reapHops(fb) != 1 {
			t.Errorf("err = %v, reports = %d; want one refused report", err, reapHops(fb))
		}
	})
}
