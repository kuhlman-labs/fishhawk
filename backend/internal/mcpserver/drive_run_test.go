package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// drive_run_test.go pins the fishhawk_drive_run loop (#1700) per-stop-mode
// against a stateful httptest fake backend + an injectable recording spawner.
// The headline is the clean-path full-audit-trail test: EXACTLY one
// run_auto_driven act:dispatch row per driver dispatch and one act:gate row
// per acted gate, in order, none missing and none extra — the driver's ACT
// SEQUENCE. The AUTHORITATIVE check that the real server write path stamps
// delegation provenance (actor + delegated_rule) onto those rows lives in
// backend/internal/server/autodrive_http_test.go against the real AuditRepo;
// this file's fake mirrors that payload shape (driveFakeGateRule) so the loop
// tests exercise a faithful model, but it cannot substitute for that check.

// fixed per-type stage IDs so the recording spawner can map a spawned
// stage_id back to its type.
var (
	drivePlanID = uuid.NewSHA1(uuid.Nil, []byte("plan")).String()
	driveImplID = uuid.NewSHA1(uuid.Nil, []byte("implement")).String()
	driveAccID  = uuid.NewSHA1(uuid.Nil, []byte("acceptance")).String()
)

// driveFakeBackend is a stateful in-memory backend modeling exactly the
// endpoints the drive loop calls: GET run, GET stages, GET audit, POST
// auto-drive, POST auto-drive/acts.
type driveFakeBackend struct {
	mu         sync.Mutex
	runID      uuid.UUID
	runState   string
	runnerKind string // GET run response runner_kind; defaults to "local"
	workingDir string // GET run response working_dir binding (E66.42 / #2482); empty = unbound
	// derivedStatus, when non-empty, is encoded as the run's derived_status on
	// the GET /v0/runs/{id} response so the drive loop's fetchRunDriveView decodes
	// the backend's authoritative acceptance_pending signal (#1961). Empty (the
	// zero value every legacy fixture carries) leaves derived_status absent, so
	// those fixtures keep exercising the unchanged path.
	derivedStatus string
	// forge / forgeBaseURL / forgeBaseURLPreLoopOnly model the E45.46 / #3463
	// run-row fields. Empty forge leaves the key absent (the legacy fixtures
	// keep exercising the older-backend → github path). When
	// forgeBaseURLPreLoopOnly is set, forge_base_url is served only on GET
	// /v0/runs/{id} reads made BEFORE the loop's first /audit or /stages read
	// (loopStarted) — see TestDriveRun_ForgeTarget_ReadViaSingleRunGet.
	forge                   string
	forgeBaseURL            string
	forgeBaseURLPreLoopOnly bool
	loopStarted             bool
	// defaultBranch / defaultBranchUnresolvedReason model the #4660 single-run
	// base-branch fields (#4758); newDriveFake defaults defaultBranch to
	// "main" so every legacy fixture keeps resolving an omitted base_branch.
	defaultBranch                 string
	defaultBranchUnresolvedReason string
	// hostDispatchBaseBranch is the 200 marker's base_branch (#5299): the
	// server names a DEPENDENT decomposition child's consolidated base there.
	// Empty (every pre-existing fixture) leaves the key absent.
	hostDispatchBaseBranch string
	// requestLog records every request as "METHOD path" in arrival order, and
	// getRunCalls counts GET /v0/runs/{id} — the forge-target pins read them.
	requestLog  []string
	getRunCalls int
	stages      []Stage
	audit       []AuditEntry
	seq         int64

	recordActErr bool // /acts returns 500 when true
	gateErr      bool // /auto-drive returns 500 when true
	auditErr     bool // /audit returns 500 when true (drives the amendment-poll fail-closed path)

	// #1928 acceptance-admission fixtures. admissionShortCircuit drives the
	// short_circuited response (and flips the acceptance stage to succeeded on a
	// hit); admissionStatus (0 -> 200) drives the fail-open error branch;
	// admissionCalledN counts admission POSTs.
	admissionShortCircuit bool
	admissionStatus       int
	admissionCalledN      int
	// #1953 needs_target fixtures: on a non-short-circuit admission, serve
	// needs_target + hosts + head SHA so the drive's verb-side gate probes.
	admissionNeedsTarget     bool
	admissionTargetHosts     []string
	admissionExpectedHeadSHA string

	// auditErrCategory, when set, returns 500 only for /audit reads of that
	// category — so a run_auto_driven read can fail while the amendment-poll
	// reads (scope_amendment_requested/decided) still succeed.
	auditErrCategory string

	// #1912 host-dispatch marker fixtures. hostDispatchStatus (0 -> 200) drives
	// the fail-closed error branch the loop's marker call hits; on a 200 the route
	// CAS-flips the matching stage pending|awaiting_host_dispatch -> dispatched and
	// counts the call. hostDispatchCalledN counts marker POSTs so the auto-dispatch
	// test can assert the marker fired before the spawn.
	hostDispatchStatus  int
	hostDispatchCalledN int
	// hostDispatchQueued scripts the #3969 queued marker: while true, every
	// marker POST answers 409 concurrency_slot_queued (slotQueuedBody) and
	// leaves the stage untouched; admitQueued clears it, so the next POST (the
	// slot waiter's) takes the 200 CAS-flip arm below. hostDispatchQueuedN
	// counts the 409 answers.
	hostDispatchQueued  bool
	hostDispatchQueuedN int
	// hostDispatchCapacityWarning, when non-nil, rides every marker answer
	// as capacity_warning: on the 200 and in the queued 409's details
	// (#5615, ADR-094 A5).
	hostDispatchCapacityWarning *hostCapacityWarning
	// reapFailures records every POST .../reap-failure body (the slot
	// waiter's release after a failed prepare or spawn).
	reapFailures []reapFailureRequest

	onGate  func(f *driveFakeBackend) AutoDriveOutcome
	onSpawn func(f *driveFakeBackend, stageType string)
	// onAudit, when non-nil, fires under fb.mu on every /audit read with the
	// requested category BEFORE the items are built — the review-settlement
	// tests use it to land a second reviewer verdict mid-poll without wall-clock
	// sleeps (it mutates f.audit directly; the caller already holds fb.mu).
	onAudit func(f *driveFakeBackend, category string)
	// onStages, when non-nil, fires under fb.mu on every /stages read BEFORE the
	// snapshot is copied — the convergence test uses it to advance a polled
	// dispatched stage to running then succeeded across poll iterations without
	// wall-clock sleeps (it mutates f.stages/f.runState directly; the caller
	// already holds fb.mu).
	onStages func(f *driveFakeBackend)

	gateCalls    int
	recordedActs []RecordAutoDriveAct

	// E76.3 / #3766 hand-off fixtures. gateViewCaptain is the raw JSON of the
	// gate view's captain block ("" = key absent, the unwired/older-backend
	// shape); gateViewErr makes GET /gate-view return 500; gateViewCalls
	// counts gate-view reads.
	gateViewCaptain string
	gateViewErr     bool
	gateViewCalls   int
	// gateViewPrecedent is the raw JSON of the gate view's precedent block
	// (E75.4 / #3732; "" = key absent).
	gateViewPrecedent string
}

func newDriveFake(runState string, stages []Stage) *driveFakeBackend {
	// runner_kind defaults to "local" — the drive verb's local-only guard
	// requires it, so every happy-path fixture is a local run unless a test
	// overrides runnerKind to exercise the rejection path.
	return &driveFakeBackend{runID: uuid.New(), runState: runState, runnerKind: "local", stages: stages, defaultBranch: "main"}
}

// driveFakeGateRule mirrors the backend's action->delegated-condition mapping
// (backend/internal/server/autodrive.go dispatch sites) so the fake's
// supplementary gate rows carry the same delegation provenance the real
// endpoint attaches. The AUTHORITATIVE test of the real write path lives in
// backend/internal/server/autodrive_http_test.go
// (TestAutoDrive_ActedApprove_EndToEnd); this keeps the fake faithful.
func driveFakeGateRule(action string) string {
	switch action {
	case "approve":
		return "clean_dual_approval"
	case "route_fixup":
		return "convergent_concerns"
	case "retry":
		return "infra_flake"
	case driveActionMerge:
		return "gates_resolved_ci_green"
	}
	return ""
}

func (f *driveFakeBackend) stateOf(typ string) string {
	for i := range f.stages {
		if f.stages[i].Type == typ {
			return f.stages[i].State
		}
	}
	return ""
}

// setState deliberately takes NO lock: every call site is inside a hook body
// (onGate/onSpawn/onAudit/onStages), and the handler already holds f.mu across
// the hook invocation (handler(): the /auto-drive, /stages, /audit arms Lock
// then call the hook; driveSpawn Locks then calls onSpawn). sync.Mutex is not
// reentrant, so locking here would self-deadlock. The hook mutators that write
// f.stages/f.runState directly are unlocked for the same reason. Contrast the
// setOnX setters (drive_fake_hooks_test.go), which run on the TEST goroutine
// with no lock held and so MUST lock — that is the #2694 fix.
func (f *driveFakeBackend) setState(typ, state string) {
	for i := range f.stages {
		if f.stages[i].Type == typ {
			f.stages[i].State = state
			return
		}
	}
}

func (f *driveFakeBackend) allSucceeded(types ...string) bool {
	for _, t := range types {
		if f.stateOf(t) != "succeeded" {
			return false
		}
	}
	return true
}

func (f *driveFakeBackend) typeForStageID(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.stages {
		if f.stages[i].ID == id {
			return f.stages[i].Type
		}
	}
	return ""
}

func (f *driveFakeBackend) appendAuto(fields map[string]any) {
	f.appendAutoAt(fields, time.Now())
}

// appendAutoAt appends a run_auto_driven row with an explicit server-set
// Timestamp — the staleness-anchor input (#1905). appendAuto stamps time.Now()
// (fresh evidence); the stale-branch fixtures pass an old timestamp so a
// dispatch row can model spawn evidence past the liveness threshold.
func (f *driveFakeBackend) appendAutoAt(fields map[string]any, ts time.Time) {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID:        uuid.New().String(),
		Sequence:  f.seq,
		RunID:     f.runID.String(),
		Category:  CategoryRunAutoDriven,
		Payload:   fields,
		Timestamp: ts,
	})
}

// autoRows returns every run_auto_driven row's decoded payload, in order.
func (f *driveFakeBackend) autoRows() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, e := range f.audit {
		if e.Category != CategoryRunAutoDriven {
			continue
		}
		if m, ok := e.Payload.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (f *driveFakeBackend) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		f.mu.Lock()
		f.requestLog = append(f.requestLog, r.Method+" "+path)
		if strings.HasSuffix(path, "/audit") || strings.HasSuffix(path, "/stages") {
			f.loopStarted = true
		}
		f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/host-dispatch"):
			f.mu.Lock()
			defer f.mu.Unlock()
			f.hostDispatchCalledN++
			if f.hostDispatchQueued {
				f.hostDispatchQueuedN++
				w.WriteHeader(http.StatusConflict)
				if f.hostDispatchCapacityWarning != nil {
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
						"code": concurrencySlotQueuedCode, "message": "queued",
						"details": map[string]any{"group": "local-implement:h1", "limit": 1, "position": 1, "holders": []any{}, "capacity_warning": f.hostDispatchCapacityWarning},
					}})
					return
				}
				_, _ = w.Write([]byte(slotQueuedBody))
				return
			}
			if f.hostDispatchStatus != 0 && f.hostDispatchStatus != http.StatusOK {
				w.WriteHeader(f.hostDispatchStatus)
				_, _ = w.Write([]byte(`{"error":{"code":"dispatch_not_admissible","message":"host-dispatch boom"}}`))
				return
			}
			// Extract the stage id from .../stages/{stage_id}/host-dispatch and CAS-flip
			// pending|awaiting_host_dispatch -> dispatched (transitioned), else the
			// idempotent no-op for an already-dispatched stage.
			segs := strings.Split(strings.TrimSuffix(path, "/host-dispatch"), "/")
			stageID := segs[len(segs)-1]
			transitioned := false
			state := "dispatched"
			for i := range f.stages {
				if f.stages[i].ID != stageID {
					continue
				}
				switch f.stages[i].State {
				case "pending", "awaiting_host_dispatch":
					f.stages[i].State = "dispatched"
					transitioned = true
				}
				state = f.stages[i].State
			}
			_ = json.NewEncoder(w).Encode(HostDispatchResult{Transitioned: transitioned, StageState: state, BaseBranch: f.hostDispatchBaseBranch, CapacityWarning: f.hostDispatchCapacityWarning})

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/reap-failure"):
			f.mu.Lock()
			defer f.mu.Unlock()
			var body reapFailureRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.reapFailures = append(f.reapFailures, body)
			_ = json.NewEncoder(w).Encode(ReapFailureResult{Transitioned: true, StageState: "failed"})

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/acceptance-admission"):
			f.mu.Lock()
			defer f.mu.Unlock()
			f.admissionCalledN++
			sc := f.admissionShortCircuit
			status := f.admissionStatus
			if sc {
				f.setState("acceptance", "succeeded")
			}
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"admission boom"}}`))
				return
			}
			res := AcceptanceAdmissionResult{ShortCircuited: sc}
			if sc {
				res.Kind = "all_skip_with_basis"
				res.Basis = "all-skip-with-basis"
				res.CriteriaTotal = 2
			} else if f.admissionNeedsTarget {
				res.NeedsTarget = true
				res.TargetHosts = f.admissionTargetHosts
				res.ExpectedHeadSHA = f.admissionExpectedHeadSHA
			}
			_ = json.NewEncoder(w).Encode(res)

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/auto-drive/acts"):
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.recordActErr {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"auto_drive_record_failed","message":"boom"}}`))
				return
			}
			var body RecordAutoDriveAct
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.recordedActs = append(f.recordedActs, body)
			f.appendAuto(map[string]any{"act": "dispatch", "action": body.Action, "stage": body.Stage, "source": body.Source, "note": body.Note})
			_ = json.NewEncoder(w).Encode(RecordAutoDriveActResult{RunID: f.runID.String(), Category: CategoryRunAutoDriven, Act: "dispatch", Action: body.Action, Stage: body.Stage, Source: body.Source, Sequence: f.seq})

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/auto-drive"):
			f.mu.Lock()
			defer f.mu.Unlock()
			f.gateCalls++
			if f.gateErr {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"auto_drive_record_failed","message":"gate boom"}}`))
				return
			}
			out := f.onGate(f)
			if out.Acted {
				fields := map[string]any{"act": "gate", "action": out.Action, "source": "run_auto_drive_endpoint", "note": out.Note}
				// Mirror the real endpoint: the supplementary gate row carries the
				// delegated rule for provenance (backend appendRunAutoDrivenGate),
				// so the fake stays a faithful model of the surface under test.
				if rule := driveFakeGateRule(out.Action); rule != "" {
					fields["delegated_rule"] = rule
				}
				f.appendAuto(fields)
			}
			_ = json.NewEncoder(w).Encode(out)

		case strings.HasSuffix(path, "/gate-view"):
			f.mu.Lock()
			defer f.mu.Unlock()
			f.gateViewCalls++
			if f.gateViewErr {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"gate-view boom"}}`))
				return
			}
			body := `{"run_id":"` + f.runID.String() + `","open":[],"settled":[],"suppressed_relitigations":[],"history_incomplete":false`
			if f.gateViewCaptain != "" {
				body += `,"captain":` + f.gateViewCaptain
			}
			if f.gateViewPrecedent != "" {
				body += `,"precedent":` + f.gateViewPrecedent
			}
			_, _ = w.Write([]byte(body + `}`))

		case strings.HasSuffix(path, "/stages"):
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.onStages != nil {
				f.onStages(f)
			}
			cp := make([]Stage, len(f.stages))
			copy(cp, f.stages)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": cp})

		case strings.HasSuffix(path, "/audit"):
			f.mu.Lock()
			defer f.mu.Unlock()
			cat := r.URL.Query().Get("category")
			if f.onAudit != nil {
				f.onAudit(f, cat)
			}
			if f.auditErr || (f.auditErrCategory != "" && cat == f.auditErrCategory) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"audit boom"}}`))
				return
			}
			var items []AuditEntry
			for _, e := range f.audit {
				if cat == "" || e.Category == cat {
					items = append(items, e)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": ""})

		default: // GET /v0/runs/{id}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.getRunCalls++
			pr := "https://github.com/x/y/pull/7"
			baseURL := f.forgeBaseURL
			if f.forgeBaseURLPreLoopOnly && f.loopStarted {
				baseURL = ""
			}
			// Embed Run plus derived_status so runDriveView decodes both from one
			// body (#1961); a zero-value derivedStatus is omitted, so every legacy
			// fixture keeps exercising the no-derived-signal path.
			_ = json.NewEncoder(w).Encode(struct {
				Run
				DerivedStatus string `json:"derived_status,omitempty"`
			}{
				Run: Run{ID: f.runID.String(), Repo: "x/y", WorkflowID: "feature_change", State: f.runState, RunnerKind: f.runnerKind, WorkingDir: f.workingDir, PullRequestURL: &pr,
					Forge: f.forge, ForgeBaseURL: baseURL,
					DefaultBranch: f.defaultBranch, DefaultBranchUnresolvedReason: f.defaultBranchUnresolvedReason},
				DerivedStatus: f.derivedStatus,
			})
		}
	}
}

// spawnRecorder records the sequence of stage types the driver spawned, and
// the argv of each spawn (argvs[i] pairs with stages[i]).
type spawnRecorder struct {
	mu     sync.Mutex
	stages []string
	argvs  [][]string
	fail   bool
}

func (rec *spawnRecorder) add(typ string) {
	rec.addArgv(typ, nil)
}

func (rec *spawnRecorder) addArgv(typ string, argv []string) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.stages = append(rec.stages, typ)
	rec.argvs = append(rec.argvs, append([]string(nil), argv...))
}

// argvFor returns the argv of the first spawn of the given stage type.
func (rec *spawnRecorder) argvFor(typ string) []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for i, s := range rec.stages {
		if s == typ {
			return rec.argvs[i]
		}
	}
	return nil
}

func (rec *spawnRecorder) list() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	out := make([]string, len(rec.stages))
	copy(out, rec.stages)
	return out
}

// newDriveResolver wires a resolver against the fake backend with a recording
// spawner + sub-ms poll interval.
func newDriveResolver(t *testing.T, f *driveFakeBackend, rec *spawnRecorder) (*runResolver, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	r := &runResolver{
		api:               newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv:            func(string) string { return "" },
		drivePollInterval: time.Millisecond,
		driveSpawn: func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
			typ := f.typeForStageID(stageID)
			rec.addArgv(typ, argv)
			if rec.fail {
				return "", errStub("spawn boom")
			}
			f.mu.Lock()
			if f.onSpawn != nil {
				f.onSpawn(f, typ)
			}
			f.mu.Unlock()
			return "/tmp/log", nil
		},
	}
	return r, srv
}

type errStub string

func (e errStub) Error() string { return string(e) }

func stg(id, typ, state string, seq int) Stage {
	return Stage{ID: id, Type: typ, State: state, Sequence: seq, Executor: StageExecutor{Kind: "agent"}}
}

// --- (a) clean-path full-audit-trail --------------------------------------

func TestDriveRun_CleanPath_FullAuditTrail(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0),
		stg(driveImplID, "implement", "blocked", 1),
		stg(driveAccID, "acceptance", "blocked", 2),
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		switch typ {
		case "plan":
			f.setState("plan", "awaiting_approval")
		case "implement":
			f.setState("implement", "succeeded")
			f.setState("acceptance", "pending")
		case "acceptance":
			f.setState("acceptance", "succeeded")
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		switch {
		case f.stateOf("plan") == "awaiting_approval":
			f.setState("plan", "succeeded")
			f.setState("implement", "pending")
			return AutoDriveOutcome{Acted: true, Action: "approve", Note: "auto-approved"}
		case f.allSucceeded("plan", "implement", "acceptance"):
			f.runState = "succeeded" // webhook-settled on the next poll
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		default:
			return AutoDriveOutcome{Note: "observe-only"}
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged (steps: %+v; warnings: %v)", out.StoppedReason, out.StepsTaken, out.Warnings)
	}
	// Exactly the spawn sequence, no decision stop.
	if got := rec.list(); strings.Join(got, ",") != "plan,implement,acceptance" {
		t.Errorf("spawn sequence = %v, want [plan implement acceptance]", got)
	}
	// EXACTLY one act:dispatch row per driver dispatch and one act:gate row per
	// acted gate, in order (the binding constraint).
	rows := f.autoRows()
	var seq []string
	for _, m := range rows {
		seq = append(seq, m["act"].(string)+":"+actOrAction(m))
	}
	want := []string{"dispatch:plan", "gate:approve", "dispatch:implement", "dispatch:acceptance", "gate:merge"}
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Errorf("run_auto_driven rows = %v, want %v", seq, want)
	}
	// Every gate row carries the delegated rule the endpoint attaches for
	// provenance — approve under clean_dual_approval, merge under
	// gates_resolved_ci_green (faithful-fake shape; the real write path is
	// asserted in autodrive_http_test.go).
	for _, m := range rows {
		if m["act"] != "gate" {
			continue
		}
		if m["delegated_rule"] != driveFakeGateRule(m["action"].(string)) || m["delegated_rule"] == "" {
			t.Errorf("gate row %v missing/wrong delegated_rule; want %q", m, driveFakeGateRule(m["action"].(string)))
		}
	}
}

func actOrAction(m map[string]any) string {
	if m["act"] == "dispatch" {
		return m["stage"].(string)
	}
	return m["action"].(string)
}

// --- (a2) non-local runner_kind -> rejected, NEVER records or spawns --------

func TestDriveRun_NonLocalRunnerKind_Rejected(t *testing.T) {
	// The drive verb is local-only (ADR-024): it records + host-spawns a LOCAL
	// runner for every dispatchable stage. A run whose runner_kind is NOT 'local'
	// must be rejected BEFORE anything reaches the record-act / composeRunnerArgv
	// / spawn seam — otherwise a github_actions (or unset) run expands the host
	// code-execution surface. The plan stage is 'pending' (dispatchable), so a
	// missing guard would record + spawn it.
	for _, kind := range []string{"github_actions", ""} {
		t.Run("kind="+kind, func(t *testing.T) {
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "pending", 0),
				stg(driveImplID, "implement", "blocked", 1),
			})
			f.runnerKind = kind
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()

			_, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err == nil {
				t.Fatalf("driveRun on a runner_kind=%q run returned no error; want a local-only rejection", kind)
			}
			if !strings.Contains(err.Error(), "local-only") {
				t.Errorf("rejection error = %q, want it to name the local-only constraint", err.Error())
			}
			if got := rec.list(); len(got) != 0 {
				t.Fatalf("driver spawned a stage on a non-local run: %v", got)
			}
			f.mu.Lock()
			nActs := len(f.recordedActs)
			gateCalls := f.gateCalls
			f.mu.Unlock()
			if nActs != 0 {
				t.Errorf("driver recorded %d acts on a non-local run; want 0 (rejected before record)", nActs)
			}
			if gateCalls != 0 {
				t.Errorf("driver called the gate %d times on a non-local run; want 0", gateCalls)
			}
		})
	}
}

// --- (b) record-act failure -> unrecorded_act, NO spawn ---------------------

func TestDriveRun_RecordActFailure_NoSpawn(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "pending", 0)})
	f.recordActErr = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedUnrecordedAct {
		t.Fatalf("stopped_reason = %q, want unrecorded_act", out.StoppedReason)
	}
	if len(rec.list()) != 0 {
		t.Errorf("spawn happened after a failed record: %v", rec.list())
	}
	if f.gateCalls != 0 {
		t.Errorf("gate called %d times after unrecorded_act; want 0 (no further acting)", f.gateCalls)
	}
}

// --- (c) resume after a recorded-but-unspawned attempt ----------------------

func TestDriveRun_ResumeRecordedNotSpawned_RetryNote(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	// Pre-seed a run_auto_driven dispatch row for implement (a prior crashed
	// attempt): the resume must re-record with a retry note, dispatch once.
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 1 || got[0] != "implement" {
		t.Errorf("spawn sequence = %v, want exactly [implement] (no double-spawn)", got)
	}
	// The re-record carried the retry note.
	f.mu.Lock()
	defer f.mu.Unlock()
	var retryNoted bool
	for _, a := range f.recordedActs {
		if a.Stage == "implement" && a.Note == "retry" {
			retryNoted = true
		}
	}
	if !retryNoted {
		t.Errorf("no implement record carried note=retry; recorded acts: %+v", f.recordedActs)
	}
}

// --- (d) observe-only at the plan gate -> decision_required -----------------

func TestDriveRun_ObserveOnlyPlanGate_DecisionRequired(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0),
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "plan" {
			f.setState("plan", "awaiting_approval")
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "no delegated knob"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if !strings.HasPrefix(out.StoppedReason, "decision_required:") {
		t.Fatalf("stopped_reason = %q, want decision_required:*", out.StoppedReason)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Error("decision_required stop carried no next_actions")
	}
	if got := rec.list(); len(got) != 1 || got[0] != "plan" {
		t.Errorf("spawn sequence = %v, want [plan] then park", got)
	}
}

// --- (e) endpoint paged -> paged:<event>, loop halts unacted ----------------

func TestDriveRun_Paged_HaltsUnacted(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Paged: true, PageEvent: "reviewer_reject", Note: "must_page_human"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "paged:reviewer_reject" || out.PageEvent != "reviewer_reject" {
		t.Fatalf("out = %+v, want paged:reviewer_reject", out)
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a paged run: %v", rec.list())
	}
}

// --- (f) scope_amendment_requested -> decision within one poll --------------

func TestDriveRun_ScopeAmendmentPending_Decision(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "running", 1),
	})
	f.seq++
	f.audit = append(f.audit, AuditEntry{ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(), Category: "scope_amendment_requested", Payload: map[string]any{}})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:scope_amendment_requested" {
		t.Fatalf("stopped_reason = %q, want decision_required:scope_amendment_requested", out.StoppedReason)
	}
	if defaultDrivePollInterval > 30*time.Second {
		t.Errorf("default drive poll interval %v exceeds the ~15-minute amendment window budget of 30s", defaultDrivePollInterval)
	}
}

// --- (f1) a LAPSED scope amendment is resolved, not a decision (#4127) -----

// lapsedAmendmentDriveFake builds a running run the server PARKED on a failed
// acceptance stage (#4356) — a fixture whose only stop AFTER the amendment
// check (b) is acceptance_stage_failed — and seeds the given amendment audit
// categories. The (b) check runs first, so the stopped_reason discriminates
// whether the drive counted an amendment as pending.
func lapsedAmendmentDriveFake(categories ...string) *driveFakeBackend {
	accID := uuid.NewSHA1(uuid.Nil, []byte("acceptance")).String()
	acc := stg(accID, "acceptance", "failed", 2)
	cat := "C"
	acc.FailureCategory = &cat
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		acc,
		stg(uuid.NewSHA1(uuid.Nil, []byte("review")).String(), "review", "pending", 3),
	})
	for _, c := range categories {
		f.seq++
		f.audit = append(f.audit, AuditEntry{ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(), Category: c, Payload: map[string]any{}})
	}
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	return f
}

// TestDriveRun_LapsedScopeAmendmentIsNotADecision pins the #4127 pending count:
// a scope_amendment_lapsed entry RESOLVES its request like a decided one, so a
// run carrying one requested + one lapsed entry (zero decided) does NOT stop on
// decision_required:scope_amendment_requested — a lapsed row can never be
// decided (409 amendment_lapsed), so that stop could never clear. A second
// still-undecided request beside the lapsed one still stops on the decision.
//
// MECHANISM: with the lapsed term removed from driveScopeAmendmentPending,
// 1 requested > 0 decided reads as pending and the drive stops on the decision
// instead of reaching the acceptance_stage_failed stop.
func TestDriveRun_LapsedScopeAmendmentIsNotADecision(t *testing.T) {
	t.Run("requested_plus_lapsed_is_resolved", func(t *testing.T) {
		f := lapsedAmendmentDriveFake("scope_amendment_requested", "scope_amendment_lapsed")
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 300 * time.Millisecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedAcceptanceStageFailed {
			t.Fatalf("stopped_reason = %q, want %q (a lapsed request is not a pending decision)", out.StoppedReason, stoppedAcceptanceStageFailed)
		}
	})
	t.Run("second_undecided_request_still_stops", func(t *testing.T) {
		f := lapsedAmendmentDriveFake("scope_amendment_requested", "scope_amendment_lapsed", "scope_amendment_requested")
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 300 * time.Millisecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != "decision_required:scope_amendment_requested" {
			t.Fatalf("stopped_reason = %q, want decision_required:scope_amendment_requested (one request is still undecided)", out.StoppedReason)
		}
	})
}

// TestDriveRun_LapsedAmendmentReadError_FailsClosed pins the fail-closed arm of
// the #4127 lapsed read: the requested and decided reads succeed but the
// scope_amendment_lapsed read errors, so the drive cannot confirm no amendment
// is parked. It must HALT with amendment_check_failed and spawn nothing — not
// fall through to dispatch the pending plan stage.
func TestDriveRun_LapsedAmendmentReadError_FailsClosed(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0), // dispatchable — a fail-open would spawn this
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.seq++
	f.audit = append(f.audit, AuditEntry{ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(), Category: "scope_amendment_requested", Payload: map[string]any{}})
	f.auditErrCategory = "scope_amendment_lapsed"
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAmendmentCheckFailed {
		t.Fatalf("stopped_reason = %q, want %q", out.StoppedReason, stoppedAmendmentCheckFailed)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v past an unreadable lapsed-amendment state, want nothing", got)
	}
}

// --- (f2) scope-amendment poll ERROR -> fail-closed, never dispatch ---------

func TestDriveRun_ScopeAmendmentCheckError_FailsClosed(t *testing.T) {
	// The amendment audit read fails. A pending amendment is always a human
	// decision, so an unreadable amendment state must HALT the driver — it must
	// NOT downgrade to a warning and fall through to dispatch the pending stage
	// (which would run code execution past a possibly-parked amendment).
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0), // dispatchable — the fail-open bug would spawn this
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.auditErr = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAmendmentCheckFailed {
		t.Fatalf("stopped_reason = %q, want amendment_check_failed (fail-closed)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned a stage despite an unreadable amendment state: %v", got)
	}
	if out.NextActions == nil {
		t.Error("fail-closed amendment stop carried no next_actions")
	}
}

// --- (g) max_minutes exhaustion -> timeout ----------------------------------

func TestDriveRun_Timeout(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "blocked", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = time.Nanosecond // deadline already elapsed

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout", out.StoppedReason)
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened past the deadline: %v", rec.list())
	}
}

// --- (h) stall guard --------------------------------------------------------

func TestDriveRun_StallGuard(t *testing.T) {
	// A stage in a non-dispatchable, non-in-flight, non-gate state with an
	// endpoint that always observes-only: the loop must not spin forever.
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedStalled {
		t.Fatalf("stopped_reason = %q, want stalled", out.StoppedReason)
	}
}

// --- (i) spawner failure -> stage_failed ------------------------------------

func TestDriveRun_SpawnFailure_StageFailed(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "pending", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{fail: true}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedStageFailed {
		t.Fatalf("stopped_reason = %q, want stage_failed", out.StoppedReason)
	}
	checkDispatchText(t, strings.Join(out.Warnings, " "), "spawn boom", "fishhawk_get_run_status", "slot", drivePlanID)
	if got := f.stateOfLocked("plan"); got != "dispatched" || len(rec.list()) != 1 {
		t.Fatalf("stored=%s attempts=%v", got, rec.list())
	}
	f.mu.Lock()
	if len(f.reapFailures) != 0 || f.hostDispatchCalledN != 1 {
		t.Errorf("unexpected requests %v", f.requestLog)
	}
	f.mu.Unlock()
	// The record-before-dispatch row was still written (the driver recorded,
	// then the spawn failed) — an honest over-record, never an unaudited act.
	if len(f.autoRows()) != 1 {
		t.Errorf("run_auto_driven rows = %d, want 1 (the recorded-then-failed attempt)", len(f.autoRows()))
	}
}

// --- (j) acted:merge alone does NOT report merged ---------------------------

func TestDriveRun_MergeQueuedNotLanded(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "succeeded", 2),
	})
	// Merge is queued (acted) but the run NEVER settles to succeeded — the
	// webhook hasn't fired. The driver must keep polling, then time out; it
	// must NOT report merged off the acted:merge alone, and it must queue the
	// merge in memory: NO re-call of the gate on later polls (which would
	// duplicate the gate:merge row and re-enable auto-merge every interval).
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge; not landed"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason == stoppedMerged {
		t.Fatalf("stopped_reason = merged off an unsettled acted:merge; want timeout")
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout", out.StoppedReason)
	}
	// The gate was called EXACTLY once — the queued-merge memory stops the
	// driver re-acting each poll interval while branch protection settles.
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 1 {
		t.Errorf("gate called %d times; want exactly 1 (merge queued once, then poll-only)", gateCalls)
	}
	// EXACTLY one gate:merge row landed — the act was recorded once, not
	// duplicated on every poll.
	var mergeRows int
	for _, m := range f.autoRows() {
		if m["act"] == "gate" && m["action"] == "merge" {
			mergeRows++
		}
	}
	if mergeRows != 1 {
		t.Errorf("gate:merge rows = %d, want exactly 1 (no per-poll duplication)", mergeRows)
	}
}

// --- (k) gate endpoint fails loud -> gate_error, loop stops acting ----------

func TestDriveRun_GateError_HaltsActing(t *testing.T) {
	// The auto-drive endpoint fails loud (500, e.g. a supplementary-append
	// failure): binding approval condition 1 requires the loop to surface it
	// and STOP — no retry, no spawn, exactly one gate call.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.gateErr = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{} }) // unreached
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedGateError {
		t.Fatalf("stopped_reason = %q, want gate_error", out.StoppedReason)
	}
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 1 {
		t.Errorf("gate called %d times; want exactly 1 (stop on the fail-loud error, no retry)", gateCalls)
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("a spawn happened after gate_error: %v", got)
	}
}

// --- (k') gate returns decision_required -> park, NOT gate_error ------------

// TestDriveRun_DecisionRequired_FixupBudgetExhausted is the #2091 driver-layer
// pin: when the auto-drive endpoint returns a decision_required outcome (an
// exhausted fix-up budget on the delegated route_fixup arm), the loop STOPS at
// decision_required:fixup_budget_exhausted with next_actions naming
// fishhawk_fixup_stage(force_additional_pass) — and crucially NOT stoppedGateError
// (that is reserved for a genuine fail-loud gate error, pinned by
// TestDriveRun_GateError_HaltsActing). This is the branch a mistyped client.go
// json tag would silently route to the observe-only default instead (the wire
// decode is pinned separately in client_test.go).
func TestDriveRun_DecisionRequired_FixupBudgetExhausted(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    "fixup_budget_exhausted",
			Action:           "route_fixup",
			Note:             "fixup budget exhausted",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:fixup_budget_exhausted" {
		t.Fatalf("stopped_reason = %q, want decision_required:fixup_budget_exhausted", out.StoppedReason)
	}
	// Explicitly NOT the fail-loud gate_error path (condition 2 pairs this park
	// with the genuine-error gate_error stop in TestDriveRun_GateError_HaltsActing).
	if out.StoppedReason == stoppedGateError {
		t.Fatal("decision_required must not collapse into gate_error")
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("decision_required stop carried no next_actions")
	}
	var forced *SuggestedAction
	for i := range out.NextActions.Actions {
		if out.NextActions.Actions[i].Action == "fishhawk_fixup_stage" {
			forced = &out.NextActions.Actions[i]
		}
	}
	if forced == nil {
		t.Fatalf("next_actions did not name fishhawk_fixup_stage: %+v", out.NextActions.Actions)
	}
	if forced.Params["force_additional_pass"] != "true" {
		t.Errorf("fixup_stage action params = %v, want force_additional_pass=true", forced.Params)
	}
	// Pin the FULL budget-exhausted roster (medium/verification concern): the
	// forced fix-up pass PLUS the out-of-band concern dispositions must all be
	// present, so a regression that drops a required option (waive / defer /
	// cancel) is caught, not just one that mistypes the forced action.
	names := driveActionNames(out.NextActions.Actions)
	for _, want := range []string{"fishhawk_fixup_stage", "fishhawk_waive_concern", "fishhawk_defer_concern", "fishhawk_cancel_run"} {
		if !names[want] {
			t.Errorf("budget-exhausted roster missing %s; got %v", want, actionNameList(out.NextActions.Actions))
		}
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a decision_required stop: %v", rec.list())
	}
}

// TestDriveRun_HumanQuorumRequired_StopsWithApproveAction is the #2381 driver
// pin AND the client-decode + driver-stop half of the constant round trip: the
// gate returns decision_required/human_quorum_required, and the loop STOPS with
// that reason, carries a next_actions roster naming fishhawk_approve_plan
// (consuming the operator's now-free approval slot), and spawns nothing.
func TestDriveRun_HumanQuorumRequired_StopsWithApproveAction(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateHumanQuorumRequired,
			Action:           "approve",
			Note:             "human quorum required",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:"+operatorrole.DecisionStateHumanQuorumRequired {
		t.Fatalf("stopped_reason = %q, want decision_required:human_quorum_required", out.StoppedReason)
	}
	if out.StoppedReason == stoppedGateError {
		t.Fatal("human_quorum_required must not collapse into gate_error")
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("human_quorum_required stop carried no next_actions")
	}
	// fishhawk_approve_plan must be present and consume the (now-free) approval slot.
	var approve *SuggestedAction
	for i := range out.NextActions.Actions {
		if out.NextActions.Actions[i].Action == "fishhawk_approve_plan" {
			approve = &out.NextActions.Actions[i]
		}
	}
	if approve == nil {
		t.Fatalf("next_actions did not name fishhawk_approve_plan: %v", actionNameList(out.NextActions.Actions))
	}
	if approve.Consumes != consumesApprovalSlot {
		t.Errorf("fishhawk_approve_plan consumes = %q, want %q", approve.Consumes, consumesApprovalSlot)
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a human_quorum_required stop: %v", rec.list())
	}
}

// TestDriveDecisionActions_ServerCheckAwaitingHuman pins the #5477 arm
// directly: three actions in human-first order — read the gate view, PROPOSE a
// waive, and only then the non-delegated fix-up, whose precondition and reason
// say it is a HUMAN decision an agent caller must not take on its own
// authority (approval condition D1).
func TestDriveDecisionActions_ServerCheckAwaitingHuman(t *testing.T) {
	runID := uuid.New()
	na := driveDecisionActions(operatorrole.DecisionStateServerCheckAwaitingHuman, runID, "/tmp/checkout")
	if na == nil || na.State != operatorrole.DecisionStateServerCheckAwaitingHuman {
		t.Fatalf("next_actions = %+v, want state %s", na, operatorrole.DecisionStateServerCheckAwaitingHuman)
	}
	if got, want := strings.Join(actionNameList(na.Actions), ","), "fishhawk_get_gate_view,fishhawk_propose_waive,fishhawk_fixup_stage"; got != want {
		t.Fatalf("actions = %v, want %v (human-only moves first, the fix-up last)", got, want)
	}
	for _, a := range na.Actions {
		if a.Params["run_id"] != runID.String() {
			t.Errorf("%s params = %v, want run_id %s", a.Action, a.Params, runID)
		}
	}
	gate, propose, fixup := na.Actions[0], na.Actions[1], na.Actions[2]
	if gate.Consumes != consumesNone || propose.Consumes != consumesNone {
		t.Errorf("gate view consumes %q, propose_waive consumes %q; want both %q", gate.Consumes, propose.Consumes, consumesNone)
	}
	if fixup.Consumes != consumesFixupBudget {
		t.Errorf("fixup_stage consumes = %q, want %q", fixup.Consumes, consumesFixupBudget)
	}
	if fixup.Params["concern_ids"] == "" {
		t.Errorf("fixup_stage params = %v, want a concern_ids placeholder", fixup.Params)
	}
	if fixup.Params["force_additional_pass"] != "" {
		t.Errorf("fixup_stage params = %v: a server-check stop must not suggest a budget override", fixup.Params)
	}
	if propose.Params["judgement"] != concernJudgementPlaceholder {
		t.Errorf("propose_waive params = %v, want the judgement placeholder", propose.Params)
	}
	for _, want := range []string{"only on a human's explicit decision", "non-delegated", "must NOT take this on its own authority", "waive or defer from the Fishhawk Web UI", "fishhawk_propose_waive", "come first"} {
		if !strings.Contains(fixup.Precondition, want) {
			t.Errorf("fixup_stage precondition must contain %q: %s", want, fixup.Precondition)
		}
	}
	for _, want := range []string{"a HUMAN decision, not an agent's", "Fishhawk Web UI attention queue", "non-delegated", "re-invoke fishhawk_drive_run"} {
		if !strings.Contains(fixup.Reason, want) {
			t.Errorf("fixup_stage reason must contain %q: %s", want, fixup.Reason)
		}
	}
	if !strings.Contains(propose.Precondition, "may only PROPOSE") {
		t.Errorf("propose_waive precondition must say an agent may only PROPOSE: %s", propose.Precondition)
	}
	if !strings.Contains(propose.Reason, "Fishhawk Web UI attention queue") || !strings.Contains(propose.Reason, "re-invoke fishhawk_drive_run") {
		t.Errorf("propose_waive reason must name the Web UI confirm and the re-invoke: %s", propose.Reason)
	}
	if !strings.Contains(gate.Precondition, "server_check") || !strings.Contains(gate.Precondition, "HUMAN decision") {
		t.Errorf("gate view precondition must name the server_check rule: %s", gate.Precondition)
	}
}

// TestDriveRun_DecisionRequired_ServerCheckAwaitingHuman is the R3b
// cross-boundary pin (#5477) through the real driveRun loop: the gate returns
// decision_required/server_check_awaiting_human, and the loop STOPS with that
// reason (not gate_error), carries the human-first roster from
// driveDecisionActions, and spawns nothing. The stopped_reason comes from the
// pre-existing generic gate.DecisionRequired case (a regression pin); the
// action names are the new control.
func TestDriveRun_DecisionRequired_ServerCheckAwaitingHuman(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateServerCheckAwaitingHuman,
			Action:           "route_fixup",
			Note:             "1 open server-check concern awaits a human",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:"+operatorrole.DecisionStateServerCheckAwaitingHuman {
		t.Fatalf("stopped_reason = %q, want decision_required:server_check_awaiting_human", out.StoppedReason)
	}
	if out.StoppedReason == stoppedGateError {
		t.Fatal("server_check_awaiting_human must not collapse into gate_error")
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("server_check_awaiting_human stop carried no next_actions")
	}
	names := driveActionNames(out.NextActions.Actions)
	for _, want := range []string{"fishhawk_get_gate_view", "fishhawk_propose_waive", "fishhawk_fixup_stage"} {
		if !names[want] {
			t.Errorf("server-check roster missing %s; got %v", want, actionNameList(out.NextActions.Actions))
		}
	}
	var fixup *SuggestedAction
	for i := range out.NextActions.Actions {
		if out.NextActions.Actions[i].Action == "fishhawk_fixup_stage" {
			fixup = &out.NextActions.Actions[i]
		}
	}
	if fixup == nil {
		t.Fatalf("next_actions did not name fishhawk_fixup_stage: %v", actionNameList(out.NextActions.Actions))
	}
	if fixup.Consumes != consumesFixupBudget {
		t.Errorf("fishhawk_fixup_stage consumes = %q, want %q", fixup.Consumes, consumesFixupBudget)
	}
	if !strings.Contains(fixup.Precondition, "only on a human's explicit decision") {
		t.Errorf("fishhawk_fixup_stage precondition must require a human's decision: %s", fixup.Precondition)
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a server_check_awaiting_human stop: %v", rec.list())
	}
}

// TestDriveDecisionActions_ArchitecturalDecisionAwaitingCaptain pins the #5265
// arm directly: read the plan gate view first, then approve only on the
// captain's ruling, then reject. No action re-invokes the delegated driver.
func TestDriveDecisionActions_ArchitecturalDecisionAwaitingCaptain(t *testing.T) {
	runID := uuid.New()
	state := operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain
	na := driveDecisionActions(state, runID, "/tmp/checkout")
	if na == nil || na.State != state {
		t.Fatalf("next_actions = %+v, want state %s", na, state)
	}
	if got, want := strings.Join(actionNameList(na.Actions), ","), "fishhawk_get_gate_view,fishhawk_approve_plan,fishhawk_reject_plan"; got != want {
		t.Fatalf("actions = %v, want %v (read the declaration first)", got, want)
	}
	for _, a := range na.Actions {
		if a.Params["run_id"] != runID.String() {
			t.Errorf("%s params = %v, want run_id %s", a.Action, a.Params, runID)
		}
		if a.Action == "fishhawk_drive_run" || a.Action == "fishhawk_delegation" {
			t.Errorf("roster names the delegated auto-drive %s; the captain's ruling is not delegable", a.Action)
		}
	}
	gate, approve, reject := na.Actions[0], na.Actions[1], na.Actions[2]
	if gate.Params["stage_kind"] != "plan" {
		t.Errorf("gate view params = %v, want stage_kind plan", gate.Params)
	}
	if gate.Consumes != consumesNone {
		t.Errorf("gate view consumes %q, want %q", gate.Consumes, consumesNone)
	}
	if !strings.Contains(gate.Reason, "new_architectural_decision") || !strings.Contains(gate.Reason, "plan_warnings") {
		t.Errorf("gate view reason must name the declaration on plan_warnings: %s", gate.Reason)
	}
	if approve.Consumes != consumesApprovalSlot || reject.Consumes != consumesApprovalSlot {
		t.Errorf("approve consumes %q, reject consumes %q; want both %q", approve.Consumes, reject.Consumes, consumesApprovalSlot)
	}
	for _, want := range []string{"HUMAN", "captain", "must NOT approve on its own authority"} {
		if !strings.Contains(approve.Precondition, want) {
			t.Errorf("approve_plan precondition must contain %q: %s", want, approve.Precondition)
		}
	}
	if !strings.Contains(reject.Precondition, "needs an ADR") {
		t.Errorf("reject_plan precondition must name the ADR ruling: %s", reject.Precondition)
	}
}

// TestDriveRun_DecisionRequired_ArchitecturalDecisionAwaitingCaptain drives the
// real driveRun loop (#5265): a gate returning
// decision_required/architectural_decision_awaiting_captain stops the loop with
// that reason, carries the arm's roster, and spawns nothing.
func TestDriveRun_DecisionRequired_ArchitecturalDecisionAwaitingCaptain(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "awaiting_approval", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain,
			Action:           "approve",
			Note:             "the plan declares a new architectural decision",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:"+operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain {
		t.Fatalf("stopped_reason = %q, want decision_required:architectural_decision_awaiting_captain", out.StoppedReason)
	}
	if out.NextActions == nil {
		t.Fatal("architectural_decision_awaiting_captain stop carried no next_actions")
	}
	if got, want := strings.Join(actionNameList(out.NextActions.Actions), ","), "fishhawk_get_gate_view,fishhawk_approve_plan,fishhawk_reject_plan"; got != want {
		t.Errorf("actions = %v, want %v", got, want)
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on an architectural_decision_awaiting_captain stop: %v", rec.list())
	}
}

// assertFixupNoChangeRoster pins the #5390 fixup_no_changes_unaddressed roster:
// the order, the concern_ids value on the fix-up, resolve and waive actions,
// the operator_concern param, no budget override, and the E5 vouch-then-close
// text. Since #5496 the guard covers every no-change window, so the fix-up
// reason no longer cites the first-window-only limitation.
func assertFixupNoChangeRoster(t *testing.T, na *NextActions, runID uuid.UUID, wantIDs string) {
	t.Helper()
	if na == nil || na.State != operatorrole.DecisionStateFixupNoChangesUnaddressed {
		t.Fatalf("next_actions = %+v, want state %s", na, operatorrole.DecisionStateFixupNoChangesUnaddressed)
	}
	if got, want := strings.Join(actionNameList(na.Actions), ","),
		"fishhawk_fixup_stage,fishhawk_vouch_commit,fishhawk_resolve_concerns,fishhawk_waive_concerns,fishhawk_defer_concern,fishhawk_cancel_run"; got != want {
		t.Fatalf("actions = %v, want %v (the sharper fix-up first, not the default get_run_status arm)", got, want)
	}
	for _, a := range na.Actions {
		if a.Params["run_id"] != runID.String() {
			t.Errorf("%s params = %v, want run_id %s", a.Action, a.Params, runID)
		}
	}
	fixup, vouch, resolve, waive, deferA := na.Actions[0], na.Actions[1], na.Actions[2], na.Actions[3], na.Actions[4]
	for _, a := range []SuggestedAction{fixup, resolve, waive} {
		if a.Params["concern_ids"] != wantIDs {
			t.Errorf("%s concern_ids = %q, want %q", a.Action, a.Params["concern_ids"], wantIDs)
		}
	}
	if !strings.Contains(deferA.Params["concern_id"], wantIDs) {
		t.Errorf("fishhawk_defer_concern concern_id = %q, want one of %q", deferA.Params["concern_id"], wantIDs)
	}
	if fixup.Params["operator_concern"] == "" {
		t.Errorf("fishhawk_fixup_stage params = %v, want an operator_concern param", fixup.Params)
	}
	if _, ok := fixup.Params["force_additional_pass"]; ok {
		t.Errorf("fishhawk_fixup_stage params = %v: must not suggest force_additional_pass (it repeats the failed route)", fixup.Params)
	}
	if fixup.Consumes != consumesFixupBudget {
		t.Errorf("fishhawk_fixup_stage consumes = %q, want %q", fixup.Consumes, consumesFixupBudget)
	}
	for _, want := range []string{"ONE sharper concern", "operator_concern"} {
		if !strings.Contains(fixup.Reason, want) {
			t.Errorf("fishhawk_fixup_stage reason must contain %q: %s", want, fixup.Reason)
		}
	}
	for _, stale := range []string{"first-window-only limitation", "#5496"} {
		if strings.Contains(fixup.Reason, stale) {
			t.Errorf("fishhawk_fixup_stage reason must not cite the removed limitation %q: %s", stale, fixup.Reason)
		}
	}
	if !strings.Contains(fixup.Precondition, "produced no commit") {
		t.Errorf("fishhawk_fixup_stage precondition must say the last pass produced no commit: %s", fixup.Precondition)
	}
	if vouch.Params["sha"] == "" {
		t.Errorf("fishhawk_vouch_commit params = %v, want a sha placeholder", vouch.Params)
	}
	for _, want := range []string{"THEN close", "fishhawk_resolve_concerns", "no-change veto keeps them open"} {
		if !strings.Contains(vouch.Reason, want) {
			t.Errorf("fishhawk_vouch_commit reason must contain %q: %s", want, vouch.Reason)
		}
	}
	if resolve.Params["evidence"] == "" {
		t.Errorf("fishhawk_resolve_concerns params = %v, want an evidence placeholder", resolve.Params)
	}
	if waive.Params["reason"] == "" || waive.Params["judgement"] != concernJudgementPlaceholder {
		t.Errorf("fishhawk_waive_concerns params = %v, want reason and judgement placeholders", waive.Params)
	}
}

// TestDriveDecisionActions_FixupNoChangesUnaddressed pins the #5390 arm in
// driveDecisionActions directly: a caller without the outcome's ids gets the
// roster with the placeholder concern_ids, never the default get_run_status
// arm.
func TestDriveDecisionActions_FixupNoChangesUnaddressed(t *testing.T) {
	runID := uuid.New()
	na := driveDecisionActions(operatorrole.DecisionStateFixupNoChangesUnaddressed, runID, "/tmp/checkout")
	assertFixupNoChangeRoster(t, na, runID, "run.concerns.items[].id")
	if na.Actions[0].Params["working_dir"] != "/tmp/checkout" {
		t.Errorf("fishhawk_fixup_stage params = %v, want working_dir carried", na.Actions[0].Params)
	}
}

// TestDriveRun_DecisionRequired_FixupNoChangesUnaddressed is the #5390
// cross-boundary pin through the real driveRun loop: the gate returns
// decision_required/fixup_no_changes_unaddressed with ConcernIDs [a,b] (over
// the client's JSON decode), and the loop STOPS with that reason, carries the
// ids onto the fix-up, resolve and waive actions, and spawns nothing.
func TestDriveRun_DecisionRequired_FixupNoChangesUnaddressed(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    operatorrole.DecisionStateFixupNoChangesUnaddressed,
			Action:           "route_fixup",
			ConcernIDs:       []string{"a", "b"},
			Note:             "the last fix-up pass routed exactly the 2 open implement concern(s) [a, b] and produced no commit",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:"+operatorrole.DecisionStateFixupNoChangesUnaddressed {
		t.Fatalf("stopped_reason = %q, want decision_required:fixup_no_changes_unaddressed", out.StoppedReason)
	}
	assertFixupNoChangeRoster(t, out.NextActions, f.runID, "a,b")
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a fixup_no_changes_unaddressed stop: %v", rec.list())
	}
}

// TestAutoDriveOutcome_WireTagParity is the #2381 single test that spans the
// server-emit → client-decode seam binding condition 1 asked for. A runtime
// handler→client-model round trip in ONE process is architecturally
// impossible here: the server's autoDriveResponse lives in package
// internal/server, the client's AutoDriveOutcome lives in package main
// (cmd/fishhawk-mcp) and so cannot be imported by a server test, and the
// server's auto-drive harness is unexported test-only code over the large
// run.Repository, so a mcp-side test cannot drive the real handler to a
// human-quorum decline without reproducing it wholesale. The load-bearing
// handoff is a json struct TAG, which Go cannot express as a shared const
// symbol at all. So the two sides share the VALUE via the operatorrole
// constants (referenced by the server emitter AND the driver's compare) and
// share the FIELD NAME via this source-read parity test — condition 1's
// stated fallback when the two sides genuinely cannot share a symbol.
//
// It reads both struct definitions from source and asserts the decision_state
// and decision_required json field names are byte-identical across the two
// structs AND equal the wire literals the constant round trip rides on. This
// is the one failure the composition otherwise misses: population is already
// pinned server-side (TestAutoDriveHTTP_HumanQuorumGate_DecisionRequired
// decodes the REAL handler's body and asserts DecisionState ==
// operatorrole.DecisionStateHumanQuorumRequired — the handler leaving it empty
// fails there) and read is pinned client-side
// (TestDriveRun_HumanQuorumRequired_StopsWithApproveAction), but each side
// decodes through its OWN struct, so a tag rename on either side would ship
// green. It fails HERE.
func TestAutoDriveOutcome_WireTagParity(t *testing.T) {
	const (
		serverSrc = "../../internal/server/autodrive_http.go" // autoDriveResponse
		clientSrc = "client.go"                               // AutoDriveOutcome
	)
	for _, tc := range []struct {
		field     string
		wireField string
	}{
		{"DecisionRequired", "decision_required"},
		{"DecisionState", "decision_state"},
	} {
		serverTag := jsonFieldName(t, serverSrc, tc.field)
		clientTag := jsonFieldName(t, clientSrc, tc.field)
		if serverTag != clientTag {
			t.Errorf("%s json field name diverged across the emit/decode seam: server=%q client=%q — a wire-tag split silently drops the outcome to the decoder's zero value and the driver never stops", tc.field, serverTag, clientTag)
		}
		if serverTag != tc.wireField {
			t.Errorf("%s server json field name = %q, want wire literal %q", tc.field, serverTag, tc.wireField)
		}
		if clientTag != tc.wireField {
			t.Errorf("%s client json field name = %q, want wire literal %q", tc.field, clientTag, tc.wireField)
		}
	}
}

// jsonFieldName reads goSrc and returns the json field NAME (the part before
// any comma-separated option) declared on the struct field named field. It
// fails the test if the field or its json tag is absent, so a field renamed or
// stripped of its json tag surfaces here rather than as a silent empty string.
func jsonFieldName(t *testing.T, goSrc, field string) string {
	t.Helper()
	src, err := os.ReadFile(goSrc)
	if err != nil {
		t.Fatalf("read %s: %v", goSrc, err)
	}
	re := regexp.MustCompile("(?m)^\\s*" + regexp.QuoteMeta(field) + "\\s+\\S+\\s+`json:\"([^\",]+)")
	m := re.FindSubmatch(src)
	if m == nil {
		t.Fatalf("no json-tagged field %q found in %s", field, goSrc)
	}
	return string(m[1])
}

// TestDriveRun_RepeatedActedGate_BoundedByNoProgress pins FIX 2's driver leg: a
// gate that keeps returning acted:true on an UNCHANGING run/stage fixture (a
// repeated no-op act) is bounded — the loop stops at
// decision_required:delegated_act_no_progress after EXACTLY
// driveNoProgressThreshold gate calls, the direct pin on the ~160-act regression,
// instead of running to max_minutes.
func TestDriveRun_RepeatedActedGate_BoundedByNoProgress(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	// acted:true for the SAME action while the fixture never changes -> identical
	// signature across gate calls -> no progress.
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Acted: true, Action: "route_fixup", Note: "no-op act"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:"+driveDelegatedActNoProgress {
		t.Fatalf("stopped_reason = %q, want decision_required:delegated_act_no_progress", out.StoppedReason)
	}
	if f.gateCalls != driveNoProgressThreshold {
		t.Errorf("gate calls = %d, want exactly %d (the ~160-act regression pin)", f.gateCalls, driveNoProgressThreshold)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("no-progress stop carried no next_actions")
	}
}

// TestDriveRun_ActedGateThatChangesState_KeepsDriving is the non-firing control:
// an acted gate that genuinely CHANGES the run/stage signature (a legitimate
// route_fixup/retry) resets the no-progress counter and keeps driving past the
// threshold — it is NOT mistaken for a no-op act.
func TestDriveRun_ActedGateThatChangesState_KeepsDriving(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Acted: true, Action: "route_fixup", Note: "real progress"}
	})
	// Each poll flips the plan stage's recorded state (implement stays
	// awaiting_approval so the gate is still reached), so consecutive acted-gate
	// signatures DIFFER; after several acts the run settles terminal.
	f.setOnStages(func(f *driveFakeBackend) {
		// ALWAYS flip the plan stage's state by parity so consecutive acted-gate
		// signatures differ (the no-progress guard must reset each time); settle
		// the run terminal after several acts (seen at the next iteration's top).
		if f.gateCalls >= 4 {
			f.runState = "succeeded"
		}
		if f.gateCalls%2 == 1 {
			f.stages[0].State = "blocked"
		} else {
			f.stages[0].State = "succeeded"
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason == "decision_required:"+driveDelegatedActNoProgress {
		t.Fatalf("a state-changing acted gate was mislabeled no-progress after %d gate calls", f.gateCalls)
	}
	if f.gateCalls <= driveNoProgressThreshold {
		t.Errorf("gate calls = %d, want > %d (the loop kept driving past the threshold on changing signatures)", f.gateCalls, driveNoProgressThreshold)
	}
}

// driveActionNames indexes a next-actions roster by action name for membership
// checks.
func driveActionNames(actions []SuggestedAction) map[string]bool {
	names := make(map[string]bool, len(actions))
	for _, a := range actions {
		names[a.Action] = true
	}
	return names
}

// actionNameList renders the roster's action names for a failure message.
func actionNameList(actions []SuggestedAction) []string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = a.Action
	}
	return out
}

// TestDriveRun_DecisionRequired_FixupCeilingReached is the #2091 driver-layer
// pin for the HARD-ceiling arm (low/untested-path concern): when the auto-drive
// endpoint returns decision_required with decision_state=fixup_ceiling_reached,
// the loop STOPS at decision_required:fixup_ceiling_reached and its next_actions
// roster OMITS the forced fishhawk_fixup_stage option — force_additional_pass can
// never push past the absolute ceiling, so surfacing it would name an illegal
// action — while still carrying the out-of-band waive / defer / cancel
// dispositions. The budget arm (which DOES carry the forced pass) is pinned by
// TestDriveRun_DecisionRequired_FixupBudgetExhausted; this asserts the ceiling
// arm's distinct roster so a regression that re-surfaced the illegal forced pass
// (or emitted an empty roster) is caught at the driver layer.
func TestDriveRun_DecisionRequired_FixupCeilingReached(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_approval", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{
			DecisionRequired: true,
			DecisionState:    "fixup_ceiling_reached",
			Action:           "route_fixup",
			Note:             "fixup ceiling reached",
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:fixup_ceiling_reached" {
		t.Fatalf("stopped_reason = %q, want decision_required:fixup_ceiling_reached", out.StoppedReason)
	}
	if out.StoppedReason == stoppedGateError {
		t.Fatal("decision_required must not collapse into gate_error")
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("fixup_ceiling_reached stop carried no next_actions")
	}
	names := driveActionNames(out.NextActions.Actions)
	// The forced fix-up pass is ILLEGAL at the hard ceiling and MUST be dropped.
	if names["fishhawk_fixup_stage"] {
		t.Errorf("ceiling roster illegally surfaced fishhawk_fixup_stage; got %v", actionNameList(out.NextActions.Actions))
	}
	// The out-of-band dispositions MUST remain.
	for _, want := range []string{"fishhawk_waive_concern", "fishhawk_defer_concern", "fishhawk_cancel_run"} {
		if !names[want] {
			t.Errorf("ceiling roster missing %s; got %v", want, actionNameList(out.NextActions.Actions))
		}
	}
	if len(rec.list()) != 0 {
		t.Errorf("a spawn happened on a decision_required stop: %v", rec.list())
	}
}

// --- (l) resume of an in-flight 'dispatched' stage -> no double-spawn -------

func TestDriveRun_ResumeDispatchedInFlight_NoDoubleSpawn(t *testing.T) {
	// A prior invocation recorded + host-spawned the implement stage; it is now
	// in the 'dispatched' window (server advanced it; the prior runner is
	// starting). A fresh invocation's per-run `spawned` map cannot see that
	// spawn, and driveDispatchableStage treats 'dispatched' as dispatchable —
	// so the resume guard must treat it as in-flight and POLL, never host-spawn
	// a SECOND runner and never re-record. (Plan test (g) second half: a
	// re-invocation continues without double-spawning the in-flight stage.)
	//
	// A FRESH UpdatedAt models the live-runner case explicitly (#1890): a runner
	// flips dispatched->running within seconds, so a recently-updated 'dispatched'
	// stage is in-flight and must be polled, NEVER stopped stale.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now()
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// The prior invocation's dispatch row — the cross-invocation resume signal.
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond // the in-flight stage never advances in this harness

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// The stage stayed 'dispatched' (the prior runner reports elsewhere), so the
	// driver polled to the deadline — the point is it NEVER re-spawned.
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (polled the in-flight stage)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("resumed invocation re-spawned an in-flight 'dispatched' stage: %v", got)
	}
	// No NEW dispatch row was recorded — only the prior invocation's remains.
	if n := len(f.autoRows()); n != 1 {
		t.Errorf("run_auto_driven rows = %d, want 1 (no re-record on resume of an in-flight dispatched stage)", n)
	}
}

// --- (l2) manual dispatch in flight -> no double-spawn, no driver row -------

func TestDriveRun_ManualDispatchInFlight_NoDoubleSpawn(t *testing.T) {
	// A stage was dispatched by a MANUAL fishhawk_dispatch_stage, whose host-
	// dispatch marker CAS-flipped it to 'dispatched' stamping a FRESH updated_at
	// (#1912). It sits in the 'dispatched' window; a fresh drive invocation's
	// per-run `spawned` map cannot see it and driveDispatchableStage returns it —
	// the guard must STILL treat it as in-flight (a fresh spawn timestamp) and
	// POLL, never host-spawn a SECOND runner and never re-record. Post-#1912 the
	// staleness anchor is the stage's own max(updated_at, started_at), NOT a
	// dispatch-row timestamp; a fresh updated_at is what keeps it live.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now() // the marker flip stamped a fresh updated_at, so the anchor reads live
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// A manual-dispatch ATTRIBUTION row (source fishhawk_dispatch_stage) — kept for
	// provenance; post-#1912 it no longer anchors staleness (the stage's updated_at
	// does), so it must NOT trigger a re-record or double-spawn.
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_dispatch_stage", "note": "manual host dispatch"})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = 10 * time.Second // large threshold: the FRESH updated_at anchor reads live, so it polls
	r.driveMaxWallclock = 40 * time.Millisecond    // the in-flight stage never advances -> times out while polling

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (polled the in-flight manual dispatch)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("resumed invocation re-spawned a manually-dispatched in-flight stage: %v", got)
	}
	// Only the seeded manual row remains — no driver re-record.
	if n := len(f.autoRows()); n != 1 {
		t.Errorf("run_auto_driven rows = %d, want 1 (the seeded manual row; no driver re-record)", n)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("recorded %d acts for a manually-dispatched stage; want 0", nActs)
	}
}

// --- (l3) prior-dispatch-row read error -> fail-closed, never dispatch ------

func TestDriveRun_PriorDispatchRowCheckError_FailsClosed(t *testing.T) {
	// The run_auto_driven audit read that derives the crash-resume retry note
	// errors. The loop must NOT silently downgrade to "no prior row" and record
	// + spawn — an unreadable audit state on a resume could mean a prior
	// invocation already spawned this stage, so a spawn now would start a SECOND
	// concurrent runner. Fail closed: stop, never record, never spawn. The
	// amendment poll (a distinct category) still succeeds, so the stop is
	// dispatch_check_failed, not amendment_check_failed.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0),
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.auditErrCategory = CategoryRunAutoDriven
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchCheckFailed {
		t.Fatalf("stopped_reason = %q, want dispatch_check_failed (fail-closed)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned despite an unreadable prior-dispatch-row state: %v", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts despite the fail-closed read error; want 0", nActs)
	}
	if out.NextActions == nil {
		t.Error("fail-closed dispatch-check stop carried no next_actions")
	}
}

// --- fixup variant: re-dispatch after a delegated route_fixup ---------------

func TestDriveRun_FixupRedispatch(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	fixedUp := false
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ != "implement" {
			return
		}
		if !fixedUp {
			f.setState("implement", "awaiting_approval") // first pass parks at gate
		} else {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.stateOf("implement") == "awaiting_approval" && !fixedUp {
			fixedUp = true
			f.setState("implement", "pending") // route_fixup re-opens
			return AutoDriveOutcome{Acted: true, Action: "route_fixup", Note: "auto-routed fix-up"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 2 || got[0] != "implement" || got[1] != "implement" {
		t.Fatalf("spawn sequence = %v, want [implement implement] (dispatch + fixup re-dispatch)", got)
	}
	// The re-dispatch after route_fixup is recorded as fixup_redispatch.
	var sawImpl, sawFixup bool
	for _, m := range f.autoRows() {
		if m["act"] == "dispatch" && m["stage"] == "implement" {
			sawImpl = true
		}
		if m["act"] == "dispatch" && m["stage"] == "fixup_redispatch" {
			sawFixup = true
		}
	}
	if !sawImpl || !sawFixup {
		t.Errorf("dispatch rows: implement=%v fixup_redispatch=%v, want both", sawImpl, sawFixup)
	}
}

// --- (t1) fresh run, ALL stages pending -> ONLY plan dispatches --------------

func TestDriveRun_FreshRunAllPending_DispatchesOnlyPlan(t *testing.T) {
	// The real fresh-run shape from live run fdcc17cd (#1890): start_run creates
	// EVERY stage as a 'pending' row. The prior lowest-sequence-dispatchable rule
	// dispatched implement + acceptance the instant plan was spawned — both died
	// category-C on the lineage lock the plan runner held. The earliest-non-
	// terminal + gate-precondition rule must dispatch EXACTLY plan and nothing
	// else while plan is still running.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0),
		stg(driveImplID, "implement", "pending", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	// The plan spawn leaves plan NON-terminal (running) so it stays the earliest
	// non-terminal stage — implement/acceptance must never become dispatchable.
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "plan" {
			f.setState("plan", "running")
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond // plan never settles; poll to the deadline

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (plan runs, then poll to deadline)", out.StoppedReason)
	}
	// EXACTLY one spawn: plan. implement and acceptance never dispatch.
	if got := rec.list(); len(got) != 1 || got[0] != "plan" {
		t.Fatalf("spawn sequence = %v, want exactly [plan] (no premature implement/acceptance dispatch)", got)
	}
	// EXACTLY one dispatch record row (plan).
	rows := f.autoRows()
	var dispatchRows int
	for _, m := range rows {
		if m["act"] == "dispatch" {
			dispatchRows++
			if m["stage"] != "plan" {
				t.Errorf("dispatch row for %v; want only plan", m["stage"])
			}
		}
	}
	if dispatchRows != 1 {
		t.Errorf("dispatch rows = %d, want exactly 1 (plan only)", dispatchRows)
	}
}

// --- (t2) acceptance held while a review stage is non-terminal --------------

func TestDriveRun_AcceptanceHeldOnReview(t *testing.T) {
	// acceptance requires the implement stage succeeded AND every type=review
	// stage terminal (driveGatePreconditionsMet). A review stage placed at a
	// HIGHER sequence than acceptance makes acceptance the earliest non-terminal
	// stage, so ONLY the precondition can hold the dispatch — a direct test of
	// the belt-and-suspenders gate check.
	t.Run("review_non_terminal_holds", func(t *testing.T) {
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "succeeded", 1),
			stg(driveAccID, "acceptance", "pending", 2),
			stg(uuid.NewSHA1(uuid.Nil, []byte("review")).String(), "review", "running", 3),
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 40 * time.Millisecond // review never settles; poll to deadline

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q, want timeout (acceptance held on the pending review)", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("acceptance (or anything) spawned while a review stage was non-terminal: %v", got)
		}
	})

	t.Run("review_terminal_dispatches", func(t *testing.T) {
		// Same shape but the review stage is terminal: acceptance's preconditions
		// now hold, so it IS the earliest host-dispatchable stage and dispatches.
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "succeeded", 1),
			stg(driveAccID, "acceptance", "pending", 2),
			stg(uuid.NewSHA1(uuid.Nil, []byte("review")).String(), "review", "succeeded", 3),
		})
		f.setOnSpawn(func(f *driveFakeBackend, typ string) {
			if typ == "acceptance" {
				f.setState("acceptance", "succeeded")
				f.runState = "succeeded"
			}
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()

		_, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if got := rec.list(); len(got) != 1 || got[0] != "acceptance" {
			t.Fatalf("spawn sequence = %v, want [acceptance] once the review settled", got)
		}
	})
}

// --- (#1961) derived acceptance_pending unblocks a parked human review row ---

// driveAcceptancePendingStages is the production shape the fix targets: plan +
// implement succeeded, the human review row parked at awaiting_approval (LOWER
// sequence than acceptance, so it is the earliest non-terminal stage), and
// acceptance pending. Without the derived signal the driver picks the review
// stage as earliest and returns nil → the run stalls at a mislabeled review
// gate. The observed runs 99170a0e/73b492ae/27da3ecc reached exactly this state.
func driveAcceptancePendingStages() []Stage {
	return []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveReviewID, "review", "awaiting_approval", 2),
		stg(driveAccID, "acceptance", "pending", 3),
	}
}

// TestDriveRun_DerivedAcceptancePending_DispatchesAcceptance (#1961, done-means
// (a)): a review stage parked at awaiting_approval + derived acceptance_pending +
// acceptance pending → the driver treats the review row as non-blocking, records
// the acceptance dispatch act, fires the host-dispatch marker, spawns the
// acceptance runner, and drives on — no decision_required:review_gate_parked stop.
func TestDriveRun_DerivedAcceptancePending_DispatchesAcceptance(t *testing.T) {
	f := newDriveFake("running", driveAcceptancePendingStages())
	f.derivedStatus = "acceptance_pending"
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "acceptance" {
			f.setState("acceptance", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if strings.HasPrefix(out.StoppedReason, "decision_required") {
		t.Fatalf("stopped_reason = %q, want NO decision_required stop under derived acceptance_pending", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 1 || got[0] != "acceptance" {
		t.Fatalf("spawn sequence = %v, want [acceptance] (the mechanical dispatch the derived signal unblocks)", got)
	}
	f.mu.Lock()
	var accActs int
	for _, a := range f.recordedActs {
		if a.Stage == "acceptance" {
			accActs++
		}
	}
	hostN := f.hostDispatchCalledN
	f.mu.Unlock()
	if accActs != 1 {
		t.Errorf("recorded acceptance dispatch acts = %d, want 1 (record-before-spawn)", accActs)
	}
	if hostN < 1 {
		t.Errorf("host-dispatch marker calls = %d, want >= 1 (marker before spawn)", hostN)
	}
}

// TestDriveRun_DerivedAcceptancePending_ShortCircuit_NoSpawn (#1961, done-means
// (b)): the same unblocked fixture with an admission short-circuit takes the
// zero-cost server-side path — no spawn, no recorded act — and the loop continues
// to the terminal run. Proves the unblocked acceptance stage flows the existing
// #1928 admission short-circuit unchanged.
func TestDriveRun_DerivedAcceptancePending_ShortCircuit_NoSpawn(t *testing.T) {
	f := newDriveFake("running", driveAcceptancePendingStages())
	f.derivedStatus = "acceptance_pending"
	f.admissionShortCircuit = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.stateOf("acceptance") == "succeeded" {
			f.runState = "succeeded"
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged:\n%+v", out.StoppedReason, out)
	}
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			t.Errorf("a short-circuited acceptance stage must NOT spawn; spawned: %v", rec.list())
		}
	}
	f.mu.Lock()
	var accActs, admissionN int
	for _, a := range f.recordedActs {
		if a.Stage == "acceptance" {
			accActs++
		}
	}
	admissionN = f.admissionCalledN
	f.mu.Unlock()
	if accActs != 0 {
		t.Errorf("recorded acceptance acts = %d on the short-circuit path, want 0", accActs)
	}
	if admissionN < 1 {
		t.Errorf("admission calls = %d, want >= 1 (the derived signal still reached the acceptance dispatch path)", admissionN)
	}
}

// TestDriveRun_ReviewParked_NoDerivedStatus_StopsDecisionRequired (#1961,
// done-means (c) — the binding no-signal-no-change pin): the IDENTICAL stage
// fixture WITHOUT a derived_status stops decision_required:review_gate_parked
// byte-identically to today, so non-drive runs and every other derived value
// change nothing.
func TestDriveRun_ReviewParked_NoDerivedStatus_StopsDecisionRequired(t *testing.T) {
	f := newDriveFake("running", driveAcceptancePendingStages())
	// derivedStatus intentionally left empty — the legacy no-signal path.
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:review_gate_parked" {
		t.Fatalf("stopped_reason = %q, want decision_required:review_gate_parked (no derived signal → unchanged)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("nothing must spawn without the derived signal; spawned: %v", got)
	}
}

// TestDriveRun_DerivedAcceptancePending_ReviewInFlight_StillHeld (#1961,
// done-means (d)): the derived signal never overrides in-flight review evidence.
// A review stage 'running' (not awaiting_approval) still blocks acceptance even
// with derived acceptance_pending — the backend would not have stamped the signal
// with a review in flight, so the driver's guard is conservative.
func TestDriveRun_DerivedAcceptancePending_ReviewInFlight_StillHeld(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
		stg(driveReviewID, "review", "running", 3),
	})
	f.derivedStatus = "acceptance_pending" // present, but a review is genuinely in flight
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond // review never settles; poll to deadline

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (acceptance held on the in-flight review)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("acceptance (or anything) spawned while a review stage was running: %v", got)
	}
}

// TestDriveRun_DerivedAcceptancePending_ObserveOnlyFallThrough_PollsToStalled
// (#1961) directly exercises the modified observe-only gate-branch condition
// `state != "" && (!acceptancePendingDerived || state != driveReviewGateParkedState)`
// in its fall-through (poll, NOT stop) mode — the branch every other new test
// skips because the dispatch branch consumes the acceptance stage before it is
// reached. The production shape: acceptance has already SUCCEEDED (terminal, so
// nothing is dispatchable) but a checks_green stamp has not yet superseded the
// derived acceptance_pending signal, while the human review row still sits
// awaiting_approval. driveParkedGateState names review_gate_parked, but under the
// derived signal the branch condition is FALSE, so the loop must NOT compose
// decision_required:review_gate_parked — it falls through to the signature/stall
// logic and returns a driveStallThreshold-bounded 'stalled' stop carrying
// next_actions. A regression that inverted the condition would stop
// decision_required here instead of polling.
func TestDriveRun_DerivedAcceptancePending_ObserveOnlyFallThrough_PollsToStalled(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "succeeded", 2), // terminal → nothing dispatchable
		stg(driveReviewID, "review", "awaiting_approval", 3),
	})
	f.derivedStatus = "acceptance_pending" // still stamped; no checks_green stamp yet
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// The observe-only branch fell through to poll (NOT decision_required), and
	// the stall guard bounded it to a 'stalled' stop.
	if out.StoppedReason != stoppedStalled {
		t.Fatalf("stopped_reason = %q, want stalled (observe-only fall-through polled, not stopped decision_required)", out.StoppedReason)
	}
	if strings.HasPrefix(out.StoppedReason, "decision_required") {
		t.Fatalf("stopped_reason = %q; the derived signal must suppress decision_required:review_gate_parked here", out.StoppedReason)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Error("the stalled stop carried no next_actions")
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("nothing must spawn (acceptance already terminal); spawned: %v", got)
	}
}

// TestDriveRun_DerivedAcceptancePending_AgreementTable (#1961, done-means: the
// stop-taxonomy agreement pin, satisfying the binding condition's seam guard).
// It (1) pins the driver's derivedAcceptancePending literal EQUAL to the
// next_actions acceptance_pending state string the classifier emits — so
// producer and consumer cannot drift silently across the HTTP boundary — and
// (2) for each parked-gate fixture drives the loop to its stop AND classifies
// the equivalent inputs through the same-package nextActionsFor, asserting a
// decision_required:* stop occurs IFF the classifier names an operator-judgment
// action, and that the acceptance_pending fixture DISPATCHES rather than stops.
func TestDriveRun_DerivedAcceptancePending_AgreementTable(t *testing.T) {
	// (1) The literal-equality drift guard: the state acceptanceStageNextActions
	// emits for a non-terminal acceptance stage IS the driver's constant. Renaming
	// either side fails here.
	accNA := nextActionsFor(
		&Run{State: "running", RunnerKind: "local"},
		[]Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "succeeded", 1),
			stg(driveAccID, "acceptance", "pending", 2),
		},
		nil, nil, nil, nil, false, false, false, "", "", releaseSignals{})
	if accNA == nil || accNA.State != derivedAcceptancePending {
		t.Fatalf("next_actions acceptance state = %+v, want state == derivedAcceptancePending (%q) — producer/consumer literal drift", accNA, derivedAcceptancePending)
	}

	// isOperatorJudgment reports whether a classifier state names a move that
	// requires operator judgment (approve/reject/revise, scope amendment) rather
	// than a bare dispatch or poll.
	isOperatorJudgment := func(state string) bool {
		switch state {
		case "plan_gate_parked", "plan_awaiting_input",
			"scope_amendment_requested", "implement_concerns_open":
			return true
		}
		return false
	}

	// The table enumerates ALL FOUR parked-gate fixtures the plan's step 6 named,
	// so the [decision-stop-matches-operator-judgment] criterion is delivered as a
	// table rather than partially (2 rows) with the retained decision paths pinned
	// only as standalone stop-reason tests (#1961 review concerns). Each row pins
	// BOTH surfaces explicitly — the classifier's state (wantClassifierState) and
	// the driver's stop (wantDriverStopReason) — so a cross-surface taxonomy
	// disagreement on ANY of the four is caught, not only the two that AGREE.
	//
	// Two of the four are DELIBERATE, DOCUMENTED divergences (divergence:true): the
	// driver stops decision_required while the classifier — routing on impl.State +
	// implementReviewStatus and ignoring the review stage row / the scope-amendment
	// audit (verified in next_actions.go: implementStageNextActions) — names a
	// mechanical/poll state. A strict iff-agreement CANNOT hold there and asserting
	// one would be wrong: the driver is conservative BY DESIGN because it has
	// audit/parked-row visibility the classifier inputs lack.
	//   - review_parked_NO_derived_signal: without the derived acceptance_pending
	//     signal the driver cannot confirm the human-review evidence settled, so it
	//     treats the parked review as a genuine gate and stops
	//     decision_required:review_gate_parked; the classifier names acceptance_pending
	//     (it never gates on the parked review row). This is the SAME retained path
	//     TestDriveRun_ReviewParked_NoDerivedStatus_StopsDecisionRequired pins as a
	//     standalone stop; here it additionally gets the classifier cross-check.
	//   - pending_scope_amendment: a pending amendment is ALWAYS an operator decision
	//     (no delegation knob covers amendments), so the driver stops
	//     decision_required:scope_amendment_requested; the classifier models no
	//     amendment state and names implement_running for the in-flight implement.
	cases := []struct {
		name          string
		stages        []Stage
		derivedStatus string
		// seedAudit optionally seeds audit rows the driver reads (the scope
		// amendment fixture seeds a pending scope_amendment_requested row).
		seedAudit func(f *driveFakeBackend)
		// naStages builds the classifier-equivalent inputs for this parked gate.
		naStages       []Stage
		naReviewStatus *ReviewStatus
		// wantClassifierState pins the exact state nextActionsFor names for the
		// equivalent inputs — the producer half of the cross-surface pin.
		wantClassifierState string
		// wantDriverStopReason pins the exact driver stopped_reason for a
		// decision/amendment stop; "" means the loop must DISPATCH acceptance.
		wantDriverStopReason string
		// divergence:true documents a deliberate driver-conservative divergence
		// (driver stops decision_required, classifier names a non-judgment state);
		// false requires the two surfaces to AGREE (decision_required IFF the
		// classifier names an operator-judgment state).
		divergence bool
	}{
		{
			// A plan gate parked with its review settled: the classifier names
			// plan_gate_parked (approve/revise/reject — operator judgment) and the
			// loop stops decision_required. They AGREE.
			name: "plan_gate_parked_settled_reviews",
			stages: []Stage{
				stg(drivePlanID, "plan", "awaiting_approval", 0),
				stg(driveImplID, "implement", "blocked", 1),
			},
			naStages: []Stage{
				stg(drivePlanID, "plan", "awaiting_approval", 0),
				stg(driveImplID, "implement", "blocked", 1),
			},
			wantClassifierState:  "plan_gate_parked",
			wantDriverStopReason: "decision_required:plan_gate_parked",
		},
		{
			// The fix: a review row parked at awaiting_approval under derived
			// acceptance_pending. The classifier (implement succeeded + acceptance
			// pending, review settled) names acceptance_pending — a mechanical
			// dispatch, NOT operator judgment — and the loop now DISPATCHES
			// acceptance instead of stopping. They AGREE.
			name:          "review_parked_derived_acceptance_pending",
			stages:        driveAcceptancePendingStages(),
			derivedStatus: "acceptance_pending",
			naStages: []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "succeeded", 1),
				stg(driveAccID, "acceptance", "pending", 2),
			},
			wantClassifierState:  "acceptance_pending",
			wantDriverStopReason: "", // dispatches
		},
		{
			// The retained decision path (concern 3): the IDENTICAL review-parked
			// fixture WITHOUT the derived signal. The driver conservatively stops
			// decision_required:review_gate_parked; the classifier still names
			// acceptance_pending (non-judgment) — a documented, deliberate divergence.
			name:   "review_parked_no_derived_signal",
			stages: driveAcceptancePendingStages(),
			// derivedStatus intentionally empty — the legacy no-signal path.
			naStages: []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "succeeded", 1),
				stg(driveAccID, "acceptance", "pending", 2),
			},
			wantClassifierState:  "acceptance_pending",
			wantDriverStopReason: "decision_required:review_gate_parked",
			divergence:           true,
		},
		{
			// The other retained decision path (concern 3): a pending scope
			// amendment during a running implement stage. The driver stops
			// decision_required:scope_amendment_requested (branch (b), audit-derived);
			// the classifier names implement_running (non-judgment) — a documented,
			// deliberate divergence (the classifier models no amendment state).
			name: "pending_scope_amendment",
			stages: []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "running", 1),
			},
			seedAudit: func(f *driveFakeBackend) {
				f.seq++
				f.audit = append(f.audit, AuditEntry{
					ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
					Category: "scope_amendment_requested", Payload: map[string]any{},
				})
			},
			naStages: []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "running", 1),
			},
			wantClassifierState:  "implement_running",
			wantDriverStopReason: "decision_required:scope_amendment_requested",
			divergence:           true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Drive the classifier over the equivalent inputs and pin its state —
			// the producer half of the cross-surface taxonomy pin.
			na := nextActionsFor(&Run{State: "running", RunnerKind: "local"}, tc.naStages,
				nil, tc.naReviewStatus, nil, nil, false, false, false, "", "", releaseSignals{})
			if na == nil {
				t.Fatalf("nextActionsFor returned nil for %s", tc.name)
			}
			if na.State != tc.wantClassifierState {
				t.Fatalf("classifier state = %q, want %q (pinned)", na.State, tc.wantClassifierState)
			}
			classifierJudgment := isOperatorJudgment(na.State)

			f := newDriveFake("running", tc.stages)
			f.derivedStatus = tc.derivedStatus
			if tc.seedAudit != nil {
				tc.seedAudit(f)
			}
			f.setOnSpawn(func(f *driveFakeBackend, typ string) {
				if typ == "acceptance" {
					f.setState("acceptance", "succeeded")
					f.runState = "succeeded"
				}
			})
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			gotDecision := strings.HasPrefix(out.StoppedReason, "decision_required")
			// Pin the driver half of the cross-surface pin: the exact stop, and
			// that a decision stop always carries next_actions.
			if tc.wantDriverStopReason != "" {
				if out.StoppedReason != tc.wantDriverStopReason {
					t.Fatalf("stopped_reason = %q, want %q", out.StoppedReason, tc.wantDriverStopReason)
				}
				if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
					t.Fatalf("decision stop %q carried no next_actions", out.StoppedReason)
				}
			} else {
				// The acceptance_pending fixture must DISPATCH, not merely not-stop.
				if got := rec.list(); len(got) != 1 || got[0] != "acceptance" {
					t.Fatalf("spawn sequence = %v, want [acceptance] (dispatch, not stop)", got)
				}
			}
			if tc.divergence {
				// Documented deliberate divergence: the driver is conservative
				// (stops decision_required) while the classifier names a
				// non-operator-judgment state. Assert BOTH halves so the gap stays a
				// KNOWN, pinned divergence rather than silent drift — a change that
				// made these agree (either surface moving) fails here.
				if !gotDecision {
					t.Fatalf("%s: expected a driver decision_required stop, got %q", tc.name, out.StoppedReason)
				}
				if classifierJudgment {
					t.Fatalf("%s: documented divergence expects a NON-operator-judgment classifier state, got %q", tc.name, na.State)
				}
			} else {
				// Agreement invariant: decision_required IFF the classifier names an
				// operator-judgment state.
				if gotDecision != classifierJudgment {
					t.Fatalf("agreement broken: classifier state %q isOperatorJudgment=%v, driver decision_required=%v",
						na.State, classifierJudgment, gotDecision)
				}
			}
		})
	}
}

// --- (t3) resume of a runner-less STALE 'dispatched' stage -> distinct stop --

func TestDriveRun_ResumeDispatchedStale_StopsDistinct(t *testing.T) {
	// (T8) The genuine-stale branch (b): a stage sits in 'dispatched' with SPAWN
	// EVIDENCE — an hour-old dispatch-evidence row AND an hour-old UpdatedAt — and
	// no runner ever advanced it (a crashed/killed runner). Past the (lowered)
	// liveness threshold the driver must STOP dispatched_stale off the evidence
	// ANCHOR — never poll silently to timeout, and never auto-spawn — handing the
	// inspection to the operator via next_actions.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now().Add(-time.Hour)
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// An OLD dispatch-evidence row (past the threshold): the anchor is genuinely stale.
	f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Now().Add(-time.Hour))
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = time.Millisecond // lower the threshold so the hour-old stage trips it
	// #1955: inject an UNKNOWN-verdict probe so this test pins the DEGRADED
	// manual-stop contract (pgrep absent / unprobeable) rather than the real
	// pgrep (which would find no process → DEAD → auto-re-dispatch).
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerUnknown }

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchedStale {
		t.Fatalf("stopped_reason = %q, want dispatched_stale", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned a stale 'dispatched' stage: %v (must never auto-spawn)", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts on a stale-dispatched stop; want 0", nActs)
	}
	checkStaleInspection(t, f, out)
	assertDispatchedStaleWarning(t, out.Warnings)
}

func checkStaleInspection(t *testing.T, f *driveFakeBackend, out DriveRunOutput) {
	t.Helper()
	checkDriveInspection(t, out, f.runID)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostDispatchCalledN != 0 || len(f.recordedActs) != 0 {
		t.Fatalf("unexpected marker or attribution: %v", f.requestLog)
	}
	text := strings.Join(out.Warnings, " ")
	for _, a := range out.NextActions.Actions {
		text += " " + a.Action + " " + a.Reason
	}
	checkDispatchText(t, text, "fishhawk_get_run_status", "hosted jobs", "ownership", "log_path")
	for _, hint := range []string{"fishhawk_dispatch_stage", "fishhawk_reap_stage", "re-dispatch by hand", "it died", "re-invoke fishhawk_drive_run"} {
		if strings.Contains(text, hint) {
			t.Errorf("unsafe stale guidance %q in %q", hint, text)
		}
	}
}

func assertDispatchedStaleWarning(t *testing.T, warnings []string) {
	t.Helper()
	joined := strings.Join(warnings, "\n")
	if strings.Contains(joined, "no runner appears live") {
		t.Errorf("dispatched_stale warning still asserts the unprobed 'no runner appears live' fact:\n%s", joined)
	}
	for _, want := range []string{"pgrep -f fishhawk-runner", "log_path", "flipped it to 'running'", "Liveness is unknown", "fishhawk_get_run_status"} {
		if !strings.Contains(joined, want) {
			t.Errorf("dispatched_stale warning missing %q (verify-liveness-first instruction):\n%s", want, joined)
		}
	}
}

// --- (#2630) production-wiring pin: the spawn call site threads a NON-NIL probe ---

// TestDriveRun_ThreadsNonNilProbeToSpawn is the call-site wiring pin for the
// #2630 zero-exit strand probe at the drive_run spawn (concern
// medium/test-coverage). TestReapDetachedRunner_ZeroExitStrandMatrix pins the
// reaper's DECISION over an injected probe and TestDispatchStage_StageStateProbe
// pins the probe BUILDER, but neither asserts drive_run.go actually threads a
// non-nil detachedStageStateProbe into the spawn seam. A regression that reverts
// the call site to pass nil (dropping `probe := r.stageStateProbe(...)`) would
// keep every other test green while silently disabling the entire #2630 recovery
// — reapZeroExitStrand short-circuits on a nil probe — degrading fail-open to the
// pre-fix permanent-strand behavior with only the ~1h dispatch watchdog as
// backstop. This wraps the injectable spawn seam to observe the exact probe
// argument the call site passes, closing the gap without the reaper-goroutine
// race a full detached-spawn end-to-end would introduce.
//
// COUNTERFACTUAL (condition 5): reverting drive_run.go's spawn call to pass a nil
// probe reddens this on the probeNonNil assertion.
func TestDriveRun_ThreadsNonNilProbeToSpawn(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0),
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "plan" {
			f.setState("plan", "succeeded")
			f.runState = "succeeded"
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	// Wrap newDriveResolver's recording spawner (which discards the probe) to
	// observe the probe argument the drive spawn call site threads.
	var probeSeen, probeNonNil bool
	inner := r.driveSpawn
	r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		probeSeen = true
		probeNonNil = probe != nil
		return inner(binary, argv, env, runID, stageID, report, probe)
	}

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged", out.StoppedReason)
	}
	if !probeSeen {
		t.Fatal("drive never reached the spawn seam")
	}
	if !probeNonNil {
		t.Fatal("drive_run spawn call site threaded a NIL probe — the #2630 zero-exit strand recovery is silently disabled at this call site")
	}
}

// --- (#1955) dead probe -> auto-re-dispatch (primary done-means) --------------

func TestDriveRun_DispatchedStale_DeadProbe_AutoRedispatches(t *testing.T) {
	// The issue's primary behavior: an hour-old 'dispatched' implement this
	// invocation did not spawn crosses the liveness threshold; the driver's OWN
	// probe returns DEAD (no runner process), so it does NOT stop dispatched_stale
	// — it auto-recovers by falling through to the record-act -> host-dispatch
	// marker -> spawn path, attributes the record-act + DriveStep as a stale
	// re-dispatch, and drives on to merged. EXACTLY one spawn: dispatchedCount>0
	// after the respawn, so the stale guard cannot re-trip this invocation.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now().Add(-time.Hour) // past the threshold -> probed
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// A prior implement dispatch row (an earlier invocation spawned the now-dead
	// runner): it makes the fixup-attribution block RUN on the fall-through path
	// (priorRow=true) — with no newer stage_fixup_triggered row it does NOT rename
	// to fixup_redispatch, so recordName stays 'implement' and the stale note wins.
	f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Now().Add(-time.Hour))
	// The re-dispatched runner reaches its prompt fetch and settles the run.
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = time.Millisecond
	r.driveMaxWallclock = 5 * time.Second
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerDead }

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// No dispatched_stale stop — the dead probe auto-recovered and the run merged.
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged (dead probe -> auto-re-dispatch -> merged)", out.StoppedReason)
	}
	// SINGLE-SPAWN-PER-INVOCATION invariant (safety core): exactly one spawn.
	if got := rec.list(); len(got) != 1 || got[0] != "implement" {
		t.Fatalf("spawn sequence = %v, want exactly [implement] (one stale re-dispatch, guard cannot re-trip)", got)
	}
	f.mu.Lock()
	markerN := f.hostDispatchCalledN
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	// record-act -> host-dispatch marker -> spawn: the marker fired exactly once.
	if markerN != 1 {
		t.Errorf("host-dispatch marker calls = %d, want 1 (record -> marker -> spawn)", markerN)
	}
	if len(acts) != 1 {
		t.Fatalf("recorded acts = %d, want 1 (a single stale re-dispatch)", len(acts))
	}
	// The record-act note marks the stale re-dispatch; recordName stayed implement.
	if acts[0].Note != staleRedispatchNote {
		t.Errorf("record-act note = %q, want %q", acts[0].Note, staleRedispatchNote)
	}
	if acts[0].Stage != "implement" {
		t.Errorf("record-act stage = %q, want implement (fixup attribution ran but did not rename)", acts[0].Stage)
	}
	// A DriveStep notes the auto-recovery.
	var sawStaleStep bool
	for _, s := range out.StepsTaken {
		if s.Kind == "dispatch" && strings.Contains(s.Note, "stale re-dispatch") {
			sawStaleStep = true
		}
	}
	if !sawStaleStep {
		t.Errorf("no DriveStep noting the stale re-dispatch auto-recovery; steps: %+v", out.StepsTaken)
	}
	// A warning names the negative liveness probe.
	joined := strings.Join(out.Warnings, "\n")
	if !strings.Contains(joined, "found NO matching runner process") {
		t.Errorf("no warning naming the negative liveness probe; warnings: %v", out.Warnings)
	}
}

// --- (#1955) dead probe on a FIXUP-re-opened stage -> fixup_redispatch survives ---

func TestDriveRun_DispatchedStale_DeadProbe_FixupRedispatchAttribution(t *testing.T) {
	// The combination the fall-through preserves but the plain dead-probe test does
	// not exercise: a fix-up re-opened implement stage (a stage_fixup_triggered row
	// NEWER than the newest implement dispatch row, so the fixup-attribution block
	// renames recordName to fixup_redispatch) whose fresh runner then dies past the
	// liveness threshold. The dead probe sets staleRedispatch, so the stale note must
	// OVERWRITE the (blanked) fixup note WHILE the fixup_redispatch recordName is
	// preserved — the record lands stage="fixup_redispatch" AND note=staleRedispatchNote.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now().Add(-time.Hour) // past the threshold -> probed
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// A prior implement dispatch row (the fix-up's first dispatch that then died) —
	// makes priorRow=true so the fixup-attribution block runs on the fall-through.
	f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Now().Add(-time.Hour))
	// A stage_fixup_triggered row NEWER than that dispatch row -> fixupSeq >
	// newestDispatchSeq, so recordName renames to fixup_redispatch.
	f.seq++
	f.audit = append(f.audit, AuditEntry{ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(), Category: categoryStageFixupTriggered, Payload: map[string]any{}})
	// The re-dispatched runner reaches its prompt fetch and settles the run.
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = time.Millisecond
	r.driveMaxWallclock = 5 * time.Second
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerDead }

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged (dead probe -> fixup re-dispatch -> merged)", out.StoppedReason)
	}
	// SINGLE-SPAWN-PER-INVOCATION invariant: exactly one spawn.
	if got := rec.list(); len(got) != 1 || got[0] != "implement" {
		t.Fatalf("spawn sequence = %v, want exactly [implement] (one stale re-dispatch)", got)
	}
	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	if len(acts) != 1 {
		t.Fatalf("recorded acts = %d, want 1 (a single stale re-dispatch)", len(acts))
	}
	// The exact interaction: fixup_redispatch recordName survives AND the stale note
	// overwrites the blanked fixup note.
	if acts[0].Stage != "fixup_redispatch" {
		t.Errorf("record-act stage = %q, want fixup_redispatch (fixup attribution renamed and survived the stale note)", acts[0].Stage)
	}
	if acts[0].Note != staleRedispatchNote {
		t.Errorf("record-act note = %q, want %q (stale note overwrote the fixup note)", acts[0].Note, staleRedispatchNote)
	}
}

// --- (#1955) live probe -> stop dispatched_stale, NEVER spawn (safety core) ---

func TestDriveRun_DispatchedStale_LiveProbe_StopsWithoutSpawn(t *testing.T) {
	// LIVE-never-spawns invariant (the safety core): a 'dispatched' stage past the
	// threshold whose probe finds a LIVE process matching the stage id (yet it
	// never flipped 'running') is anomalous — the driver STOPS dispatched_stale,
	// spawns nothing, records nothing, and its warning names the live process +
	// log_path without instructing an immediate re-dispatch. A second runner into
	// the same lineage lock stays impossible by construction.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now().Add(-time.Hour)
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = time.Millisecond
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerLive }

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchedStale {
		t.Fatalf("stopped_reason = %q, want dispatched_stale (live probe)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned on a LIVE probe: %v (a second runner into the same lineage lock must be impossible)", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts on a live-probe stop; want 0", nActs)
	}
	joined := strings.Join(out.Warnings, "\n")
	for _, want := range []string{"IS live", "log_path"} {
		if !strings.Contains(joined, want) {
			t.Errorf("live-probe warning missing %q; warnings: %v", want, out.Warnings)
		}
	}
	// It must NOT instruct an immediate hand re-dispatch.
	if strings.Contains(joined, "re-dispatch by hand") {
		t.Errorf("live-probe warning wrongly instructs an immediate re-dispatch:\n%s", joined)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatal("live-probe dispatched_stale stop carried no next_actions")
	}
	checkStaleInspection(t, f, out)
	if got := out.NextActions.Actions[0].Action; got != "fishhawk_get_run_status" {
		t.Errorf("next_actions[0] = %q, want fishhawk_get_run_status (inspect-only, NOT re-dispatch)", got)
	}
	for _, a := range out.NextActions.Actions {
		if a.Action == "fishhawk_dispatch_stage" {
			t.Errorf("live-probe next_actions wrongly offers fishhawk_dispatch_stage (manual re-dispatch): %+v", a)
		}
		joined := a.Precondition + " " + a.Reason
		if strings.Contains(joined, "pgrep") || strings.Contains(joined, "re-dispatch by hand") {
			t.Errorf("live-probe next_action wrongly carries the manual pgrep/re-dispatch instruction: %+v", a)
		}
	}
}

// --- (#1955) pure pgrep exit-code -> verdict mapping --------------------------

func TestClassifyPgrepResult(t *testing.T) {
	// Pin the pgrep exit-code contract (procps-ng/BSD pgrep(1) EXIT STATUS) using
	// REAL *exec.ExitError values from `sh -c 'exit N'`, plus a fabricated
	// pgrep-absent error, a context-timeout error, and an arbitrary non-ExitError
	// exec failure — the last three all degrade to runnerUnknown (binding
	// condition 1). This is what fails if a platform's pgrep semantics diverge.
	tctx, tcancel := context.WithCancel(context.Background())
	tcancel() // pre-cancel so the exec is killed -> a context-timeout-shaped error
	timeoutErr := exec.CommandContext(tctx, "sleep", "5").Run()

	cases := []struct {
		name string
		err  error
		want runnerLivenessVerdict
	}{
		{"exit0_live", exec.Command("sh", "-c", "exit 0").Run(), runnerLive},
		{"exit1_dead", exec.Command("sh", "-c", "exit 1").Run(), runnerDead},
		{"exit2_syntax_unknown", exec.Command("sh", "-c", "exit 2").Run(), runnerUnknown},
		{"exit3_fatal_unknown", exec.Command("sh", "-c", "exit 3").Run(), runnerUnknown},
		{"pgrep_absent_unknown", exec.ErrNotFound, runnerUnknown},
		{"context_timeout_unknown", timeoutErr, runnerUnknown},
		{"arbitrary_error_unknown", errStub("boom"), runnerUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPgrepResult(tc.err); got != tc.want {
				t.Errorf("classifyPgrepResult(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// --- (#1955 binding condition 2) README staleness-bullet is a pass/fail doc ---

func TestDriveRunREADME_StalenessBulletDocumentsProbe(t *testing.T) {
	// The README "Anchor past the liveness threshold" bullet is a named
	// deliverable of #1955: it must document the driver's own host-liveness probe
	// and the three-way DEAD/LIVE/UNKNOWN outcome. Anchored on load-bearing
	// phrases (not full sentences) so a reword does not fail spuriously, but a
	// DROPPED rewrite does. This makes the doc change pass/fail per the operator's
	// binding approval condition.
	body, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(body)
	for _, anchor := range []string{
		"Anchor past the liveness threshold",
		"probes host liveness itself",
		"--stage-id",
		"auto-recovered in place",
		"stale re-dispatch: liveness probe found no runner process",
		"never spawns", // the LIVE-never-spawns safety-core statement
		"UNKNOWN",      // the pgrep-absent / exec-error degrade to the manual stop
	} {
		if !strings.Contains(readme, anchor) {
			t.Errorf("README drive_run staleness bullet missing %q (#1955 doc deliverable)", anchor)
		}
	}
}

// --- (t5) cross-invocation fixup re-open -> fixup_redispatch attribution -----

func TestDriveRun_CrossInvocationFixupRedispatch(t *testing.T) {
	// A fresh invocation observes implement 'pending' (dispatchedCount==0), the
	// audit carries a prior implement dispatch row AND a NEWER
	// stage_fixup_triggered row — a fix-up re-open from a prior invocation. The
	// re-record must be attributed fixup_redispatch, not a generic implement
	// retry.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	// Prior implement dispatch (seq 1), then a NEWER fixup trigger (seq 2).
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""})
	f.seq++
	f.audit = append(f.audit, AuditEntry{ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(), Category: categoryStageFixupTriggered, Payload: map[string]any{}})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged", out.StoppedReason)
	}
	// The re-record row is attributed fixup_redispatch, NOT implement.
	f.mu.Lock()
	defer f.mu.Unlock()
	var sawFixupRedispatch bool
	for _, a := range f.recordedActs {
		if a.Stage == "fixup_redispatch" {
			sawFixupRedispatch = true
		}
		if a.Stage == "implement" {
			t.Errorf("recorded an 'implement' act; want 'fixup_redispatch' for a cross-invocation fix-up re-open")
		}
	}
	if !sawFixupRedispatch {
		t.Errorf("no fixup_redispatch record row; recorded acts: %+v", f.recordedActs)
	}
}

// --- (t5b) fixup-attribution read error -> fail-closed, never dispatch -------

func TestDriveRun_FixupAttributionCheckError_FailsClosed(t *testing.T) {
	// The LATER audit read in the dispatch path — driveNewestFixupTriggeredSeq,
	// reached only when a fresh invocation (dispatchedCount==0) re-dispatches a
	// still-'pending' implement stage that a prior invocation already dispatched
	// (priorRow==true) — errors. Like the earlier prior-dispatch-row read, an
	// unreadable stage_fixup_triggered state precedes a record + host-spawn and
	// must NEVER be downgraded to "no fix-up trigger": halt fail-closed, never
	// record, never spawn.
	//
	// The error is scoped to categoryStageFixupTriggered ONLY: the
	// CategoryRunAutoDriven read (driveHasPriorDispatchRow) succeeds and returns
	// priorRow==true, so the loop reaches the NEW branch rather than halting at
	// driveHasPriorDispatchRow (the existing (l3) fixture errors
	// CategoryRunAutoDriven and stops earlier). This pins the branch (l3) cannot.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	// A prior implement dispatch row: makes driveHasPriorDispatchRow return
	// priorRow==true so the fixup-attribution branch is entered.
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""})
	f.auditErrCategory = categoryStageFixupTriggered // only the fix-up trigger read errors
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchCheckFailed {
		t.Fatalf("stopped_reason = %q, want dispatch_check_failed (fail-closed on the fixup-attribution read)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned despite an unreadable stage_fixup_triggered state: %v", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts despite the fail-closed fixup-attribution read error; want 0", nActs)
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "fixup-attribution poll failed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no fail-closed warning about the fixup-attribution read; warnings: %v", out.Warnings)
	}
	if out.NextActions == nil {
		t.Error("fail-closed fixup-attribution stop carried no next_actions")
	}
}

// --- (t5c) stale threshold crossed MID-invocation -> distinct stop -----------

func TestDriveRun_ResumeDispatchedStale_MidInvocation_StopsDistinct(t *testing.T) {
	// The dispatched-guard rework replaced the one-shot spawned[] mark with a
	// poll+continue that RE-EVALUATES the stale threshold every iteration. The
	// existing stale test seeds a stage already stale at loop start; this one
	// seeds a stage FRESH at loop start (UpdatedAt == now, threshold not yet
	// crossed) and lets the threshold trip DURING the poll loop — pinning the
	// "can also trip mid-invocation" property the comment advertises. The stage
	// never advances, so once time.Since(UpdatedAt) passes the (tiny, but
	// non-zero at start) threshold, the guard re-trips and stops dispatched_stale
	// rather than polling silently to the wall-clock deadline.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now() // FRESH at loop start: not stale on the first check
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// A FRESH dispatch-evidence row (spawn evidence, fresh anchor at loop start):
	// the anchor is live on the first check and only crosses the threshold as the
	// loop polls, so branch (b) trips MID-invocation rather than immediately.
	f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	// Threshold comfortably larger than the first check's sub-ms latency (so the
	// first iteration polls, not stops) yet far smaller than the wall-clock
	// budget (so the stale stop, not timeout, is what fires).
	r.driveDispatchedStaleAfter = timescale.D(40 * time.Millisecond)
	r.driveMaxWallclock = timescale.D(10 * time.Second)
	// #1955: an UNKNOWN probe keeps the mid-invocation trip a manual stop (the
	// point of this test is the threshold re-trip, not the probe branch).
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerUnknown }

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchedStale {
		t.Fatalf("stopped_reason = %q, want dispatched_stale (threshold crossed mid-invocation)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned a stage whose stale threshold tripped mid-invocation: %v (must never auto-spawn)", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts on a mid-invocation stale stop; want 0", nActs)
	}
	checkStaleInspection(t, f, out)
	assertDispatchedStaleWarning(t, out.Warnings)
}

// --- (t6) context cancelled -> distinct context_cancelled stop --------------

func TestDriveRun_ContextCancelled(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "blocked", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancelled

	_, out, err := r.driveRun(ctx, nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedContextCancelled {
		t.Fatalf("stopped_reason = %q, want context_cancelled (distinct from timeout)", out.StoppedReason)
	}
}

// --- (t7) queued-merge memory persists across a resume ----------------------

func TestDriveRun_MergeQueuedPersistsAcrossResume(t *testing.T) {
	// A prior invocation queued the merge (its act:gate merge row is in the
	// audit) but the run has not yet settled. On resume the driver must SEED
	// mergeQueued from that row and poll for the webhook-settle — it must NOT
	// re-call the gate (which would duplicate the gate:merge row and re-enable
	// auto-merge every interval).
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "succeeded", 2),
	})
	// The prior invocation's queued-merge row.
	f.appendAuto(map[string]any{"act": "gate", "action": "merge", "source": "run_auto_drive_endpoint", "note": "enabled auto-merge"})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		// Would re-queue the merge if reached — the test asserts it is NOT reached.
		return AutoDriveOutcome{Acted: true, Action: "merge", Note: "should not be called"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond // run never settles; poll to deadline

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (poll-only after the seeded queued merge)", out.StoppedReason)
	}
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 0 {
		t.Errorf("gate called %d times; want 0 (queued-merge memory seeded from the prior row)", gateCalls)
	}
	// EXACTLY the one seeded gate:merge row — no duplicate landed on resume.
	var mergeRows int
	for _, m := range f.autoRows() {
		if m["act"] == "gate" && m["action"] == "merge" {
			mergeRows++
		}
	}
	if mergeRows != 1 {
		t.Errorf("gate:merge rows = %d, want exactly 1 (no duplicate on resume)", mergeRows)
	}
}

// --- (t8) queued-merge seed read ERROR -> fail-OPEN, loop continues ----------

func TestDriveRun_MergeRowReadError_FailsOpen(t *testing.T) {
	// The loop-start queued-merge seed reads run_auto_driven and errors. Unlike
	// the dispatch-path read (fail-CLOSED, halts), this check opens no code-
	// execution surface — the worst case of a false negative is a benign
	// duplicate gate:merge row — so it must FAIL-OPEN: warn and continue with
	// today's behavior (mergeQueued=false), never halt.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "succeeded", 2),
	})
	f.auditErrCategory = CategoryRunAutoDriven // the seed's read (and any prior-dispatch read) errors
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		// The loop must REACH the gate (proving it did not halt on the read error);
		// acting merge here then engages the in-memory queued-merge guard.
		return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 40 * time.Millisecond // run never settles; poll to deadline

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// Not a fail-closed halt — the loop degraded to today's behavior and ran on.
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (fail-open, loop continues)", out.StoppedReason)
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "prior gate:merge poll failed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no fail-open warning about the merge-row read; warnings: %v", out.Warnings)
	}
	// The loop reached the gate (proving no halt) and queued the merge exactly
	// once via the in-memory guard.
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 1 {
		t.Errorf("gate called %d times; want exactly 1 (reached the gate, then in-memory queued-merge guard)", gateCalls)
	}
}

// driveReviewID is the fixed stage id for the human 'review' row a
// feature_change run creates pending at run creation.
var driveReviewID = uuid.NewSHA1(uuid.Nil, []byte("review")).String()

// seedPlanReviewStarted appends a plan_review_started row with the given
// configured-agent count (the #1127 count gate reviewStatusFor reads).
func (f *driveFakeBackend) seedPlanReviewStarted(configured int) {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
		Category: "plan_review_started", Payload: map[string]any{"configured_agents": configured},
	})
}

// seedPlanReviewed appends one plan_reviewed terminal verdict row.
func (f *driveFakeBackend) seedPlanReviewed(verdict string) {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
		Category: "plan_reviewed", Payload: map[string]any{"verdict": verdict},
	})
}

// seedImplementReviewStarted appends an implement_review_started row with the
// given configured-agent count — the implement-stage analog of
// seedPlanReviewStarted, feeding the #1127 count gate reviewStatusFor("implement")
// reads.
func (f *driveFakeBackend) seedImplementReviewStarted(configured int) {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
		Category: "implement_review_started", Payload: map[string]any{"configured_agents": configured},
	})
}

// seedImplementReviewed appends one implement_reviewed terminal verdict row.
func (f *driveFakeBackend) seedImplementReviewed(verdict string) {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
		Category: "implement_reviewed", Payload: map[string]any{"verdict": verdict},
	})
}

// --- (T1) the #1905 incident: plan parked + settled reviews on a fixture that
// INCLUDES the pending human review stage row -> decision_required, NOT a poll
// to timeout ----------------------------------------------------------------

func TestDriveRun_PlanGateParked_SettledReviews_DecisionRequired(t *testing.T) {
	// The exact #1905 shape: a feature_change run creates the human 'review'
	// stage row 'pending' at run creation. Once the plan stage parks
	// awaiting_approval, the OLD driveAnyInFlight treated that pending review as
	// in-flight forever (branch d), so the gate/decision branch (e) was
	// unreachable — a silent poll to the client timeout. With the reachability
	// fix the pending review (behind a non-terminal plan) is NOT in-flight, so
	// the loop reaches the parked gate, waits for the settled reviews, and
	// returns decision_required:plan_gate_parked.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "awaiting_approval", 0),
		stg(driveImplID, "implement", "pending", 1),
		stg(driveReviewID, "review", "pending", 2),
		stg(driveAccID, "acceptance", "pending", 3),
	})
	f.seedPlanReviewStarted(2)
	f.seedPlanReviewed("approve")
	f.seedPlanReviewed("approve_with_concerns")
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "no delegated knob"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	// Bounded: the pre-fix code would poll to this deadline (a timeout stop). The
	// fix must return decision_required well before it.
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:plan_gate_parked" {
		t.Fatalf("stopped_reason = %q, want decision_required:plan_gate_parked (NOT a poll-to-timeout)", out.StoppedReason)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Error("decision_required stop carried no next_actions")
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("no stage should have been dispatched at a parked plan gate: %v", got)
	}
}

// --- (T2) reviews still pending at a parked gate -> POLL with ZERO gate calls,
// then gate once the reviews settle ------------------------------------------

func TestDriveRun_PlanGateParked_ReviewsPending_PollsThenGates(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "awaiting_approval", 0),
		stg(driveImplID, "implement", "pending", 1),
		stg(driveReviewID, "review", "pending", 2),
		stg(driveAccID, "acceptance", "pending", 3),
	})
	f.seedPlanReviewStarted(2)
	f.seedPlanReviewed("approve") // only ONE of two verdicts landed -> pending
	// Land the SECOND verdict on the 2nd plan_reviewed read (the 2nd loop
	// iteration), so the first iteration observes 'pending' and must NOT gate.
	reads := 0
	f.setOnAudit(func(f *driveFakeBackend, category string) {
		if category != "plan_reviewed" {
			return
		}
		reads++
		if reads == 2 {
			f.seq++
			f.audit = append(f.audit, AuditEntry{
				ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
				Category: "plan_reviewed", Payload: map[string]any{"verdict": "approve"},
			})
		}
	})
	// LOAD-BEARING ordering check (concern: the fake's observe-only outcome would
	// otherwise mask a premature gate call — a regression gate-calling on the
	// first still-pending iteration returns the same decision_required with
	// gateCalls==1). At the instant the gate is called, the advisory reviews MUST
	// already be settled; record a violation if the driver gate-called while the
	// round was still pending.
	var gatedWhilePending bool
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		configured, verdicts := 0, 0
		for _, e := range f.audit {
			switch e.Category {
			case "plan_review_started":
				if m, ok := e.Payload.(map[string]any); ok {
					if c, ok := m["configured_agents"].(int); ok && c > configured {
						configured = c
					}
				}
			case "plan_reviewed":
				verdicts++
			}
		}
		if configured > 0 && verdicts < configured {
			gatedWhilePending = true
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:plan_gate_parked" {
		t.Fatalf("stopped_reason = %q, want decision_required:plan_gate_parked (settled then gated)", out.StoppedReason)
	}
	// The gate was called EXACTLY once — zero calls while the reviews were
	// pending (iteration 1), one after settlement (iteration 2).
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 1 {
		t.Errorf("gate called %d times; want exactly 1 (zero while reviews pending, one after settlement)", gateCalls)
	}
	// The single gate call happened AFTER the advisory round settled, proving the
	// review-settlement wait is load-bearing (not a decision_required the fake's
	// observe-only faked past a premature, still-pending gate call).
	if gatedWhilePending {
		t.Error("driver gate-called while the advisory reviews were still pending; the review-settlement wait did not hold zero gate calls during the pending round")
	}
}

// --- (T2b) the review->implement mapping branch: a parked REVIEW-type gate
// waits on the IMPLEMENT advisory round -> POLL with ZERO gate calls, then gate
// once that round settles. Pins driveReviewStageForParkedType("review") ->
// "implement" (drive_run.go:806-807), the branch T1-T3 never exercise (they
// park a PLAN gate). Concern deferred from #1908 / #1909. ---------------------

func TestDriveRun_ReviewGateParked_ImplementReviewsPending_PollsThenGates(t *testing.T) {
	// The production shape this branch was written for: a review-type stage
	// parked awaiting_approval behind succeeded plan/implement stages, whose
	// gate waits on the implement advisory round. Mirrors T2's choreography for
	// the review->implement mapping instead of plan->plan.
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveReviewID, "review", "awaiting_approval", 2),
		stg(driveAccID, "acceptance", "pending", 3),
	})
	f.seedImplementReviewStarted(2)
	f.seedImplementReviewed("approve") // only ONE of two verdicts landed -> pending
	// Land the SECOND verdict on the 2nd implement_reviewed read (the 2nd loop
	// iteration), so the first iteration observes 'pending' and must NOT gate.
	reads := 0
	f.setOnAudit(func(f *driveFakeBackend, category string) {
		if category != "implement_reviewed" {
			return
		}
		reads++
		if reads == 2 {
			f.seq++
			f.audit = append(f.audit, AuditEntry{
				ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
				Category: "implement_reviewed", Payload: map[string]any{"verdict": "approve"},
			})
		}
	})
	// LOAD-BEARING ordering check (same as T2, adapted to the implement round): at
	// the instant the gate is called, the implement advisory round MUST already be
	// settled. A regression that gate-calls on the first still-pending iteration
	// returns the same decision_required with gateCalls==1, so without this probe
	// the assertion would pass vacuously.
	var gatedWhilePending bool
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		configured, verdicts := 0, 0
		for _, e := range f.audit {
			switch e.Category {
			case "implement_review_started":
				if m, ok := e.Payload.(map[string]any); ok {
					if c, ok := m["configured_agents"].(int); ok && c > configured {
						configured = c
					}
				}
			case "implement_reviewed":
				verdicts++
			}
		}
		if configured > 0 && verdicts < configured {
			gatedWhilePending = true
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// The eventual decision return — NOT the silent poll-to-timeout hang the
	// concern describes (a regression to that shape fails on stoppedTimeout here).
	if out.StoppedReason != "decision_required:review_gate_parked" {
		t.Fatalf("stopped_reason = %q, want decision_required:review_gate_parked (settled then gated)", out.StoppedReason)
	}
	// Zero gate calls while the implement round was pending (iteration 1), exactly
	// one after settlement (iteration 2).
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 1 {
		t.Errorf("gate called %d times; want exactly 1 (zero while the implement round was pending, one after settlement)", gateCalls)
	}
	if gatedWhilePending {
		t.Error("driver gate-called while the implement advisory round was still pending; the review-settlement wait did not hold zero gate calls during the pending round")
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Error("decision_required stop carried no next_actions")
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("no stage should have been dispatched at a parked review gate: %v", got)
	}
}

// TestDriveRun_TerminalFailed_InFlightReview_StopsNotPolls pins the #1915
// division of labor from the drive_run vantage the operator named: the
// in-flight-review-aware keep-polling on a terminal run lives in the await
// primitives (fishhawk_await_audit / fishhawk_await_review), NOT in
// fishhawk_drive_run. Even with a review stage parked awaiting_approval whose
// advisory round is still pending (only one of two verdicts landed), a
// terminal-FAILED run makes drive_run bail immediately with stopped_reason
// run_failed — it does NOT inherit the await primitives' keep-polling. A
// regression that made drive_run also keep polling on a terminal run would blow
// past the terminal check and hit the wall-clock timeout (a DIFFERENT
// stopped_reason), so asserting run_failed here is load-bearing. No gate is
// called and no stage is spawned once the run is terminal.
func TestDriveRun_TerminalFailed_InFlightReview_StopsNotPolls(t *testing.T) {
	f := newDriveFake("failed", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveReviewID, "review", "awaiting_approval", 2),
	})
	// In-flight implement advisory round: two configured, only one verdict —
	// reviewCategoryInFlight("implement") would report pending. Irrelevant to a
	// terminal run's bail, which is exactly what this test pins.
	f.seedImplementReviewStarted(2)
	f.seedImplementReviewed("approve")

	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedRunFailed {
		t.Fatalf("stopped_reason = %q, want %q (terminal-failed run bails, does not keep polling for the in-flight verdict)", out.StoppedReason, stoppedRunFailed)
	}
	f.mu.Lock()
	gateCalls := f.gateCalls
	f.mu.Unlock()
	if gateCalls != 0 {
		t.Errorf("gate called %d times; want 0 on a terminal run", gateCalls)
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("no stage should be spawned on a terminal run: %v", got)
	}
}

// --- TestDriveReviewStageForParkedType pins the pure mapping table so a future
// edit to the switch cannot silently drop the review->implement branch. --------

func TestDriveReviewStageForParkedType(t *testing.T) {
	cases := []struct {
		parkedType string
		want       string
	}{
		{"plan", "plan"},        // a parked plan gate waits on the plan review
		{"review", "implement"}, // a parked review-type gate waits on the implement review
		{"implement", ""},       // everything else skips the wait -> falls through to the gate
		{"acceptance", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := driveReviewStageForParkedType(tc.parkedType); got != tc.want {
			t.Errorf("driveReviewStageForParkedType(%q) = %q, want %q", tc.parkedType, got, tc.want)
		}
	}
}

// --- (T3) review-status read error at a parked gate -> fail-toward-operator:
// decision_required + a warning (binding condition 2) -----------------------

func TestDriveRun_PlanGateParked_ReviewReadError_DecisionWithWarning(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "awaiting_approval", 0),
		stg(driveImplID, "implement", "pending", 1),
		stg(driveReviewID, "review", "pending", 2),
		stg(driveAccID, "acceptance", "pending", 3),
	})
	// Only the plan_reviewed read errors — the amendment poll
	// (scope_amendment_*) and the run_auto_driven reads still succeed, so the
	// stop is the review-read fall-through, not amendment_check_failed.
	f.auditErrCategory = "plan_reviewed"
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != "decision_required:plan_gate_parked" {
		t.Fatalf("stopped_reason = %q, want decision_required:plan_gate_parked (fail toward the operator)", out.StoppedReason)
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "review-status poll for the parked plan gate failed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no fail-toward-operator warning about the review-status read; warnings: %v", out.Warnings)
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("no stage should have been dispatched: %v", got)
	}
}

// --- (T4) reachability of the driveAnyInFlight change (both branches) --------

func TestDriveRun_ReviewReachability(t *testing.T) {
	t.Run("pending_review_behind_nonterminal_predecessor_not_in_flight", func(t *testing.T) {
		// A pending review whose lower-sequence plan gate is still parked
		// (non-terminal) is NOT reachable, so it must NOT count as in-flight —
		// otherwise the loop hangs (the #1905 incident). With no delegated knob the
		// loop reaches the gate and returns decision_required rather than polling
		// to the deadline.
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "awaiting_approval", 0),
			stg(driveReviewID, "review", "pending", 1),
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 5 * time.Second

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != "decision_required:plan_gate_parked" {
			t.Fatalf("stopped_reason = %q, want decision_required:plan_gate_parked (pending review behind a parked plan is NOT in-flight)", out.StoppedReason)
		}
	})

	t.Run("pending_review_with_predecessors_terminal_is_in_flight", func(t *testing.T) {
		// A pending review whose every lower-sequence stage is terminal IS
		// reachable — it counts as in-flight and the loop polls it (never gates,
		// never dispatches). Bounded to a timeout since it never settles.
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "succeeded", 1),
			stg(driveReviewID, "review", "pending", 2),
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Acted: true, Action: "approve"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 40 * time.Millisecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q, want timeout (reachable pending review polled as in-flight)", out.StoppedReason)
		}
		f.mu.Lock()
		gateCalls := f.gateCalls
		f.mu.Unlock()
		if gateCalls != 0 {
			t.Errorf("gate called %d times; want 0 (a reachable in-flight review is polled, not gated)", gateCalls)
		}
	})
}

// --- (T5) progress heartbeat at the REAL MCP boundary (binding condition 1) --

func TestDriveRun_ProgressHeartbeat_RealMCPBoundary(t *testing.T) {
	// Binding condition 1: exercise the supplied-progressToken heartbeat at the
	// REAL MCP boundary. No in-process run_stage progress harness exists to
	// reuse, so this stands one up: register fishhawk_drive_run on an MCP server,
	// connect an in-memory client with a ProgressNotificationHandler, CallTool
	// with a progressToken, and assert the driver extracted the request token and
	// emitted session progress notifications on the heartbeat cadence carrying
	// driveProgressMessage content.
	ctx := context.Background()
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "running", 0), // in-flight: the loop polls, emitting a heartbeat per iteration
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	// Deterministic iteration count (concern: a >=1 assertion accepts a single
	// notification for an otherwise multi-iteration drive, leaving the cadence
	// unpinned). The plan stage is polled as in-flight, so exactly one heartbeat
	// fires per loop iteration. Settle the run to succeeded on the 3rd stages read
	// so the loop runs EXACTLY wantHeartbeats heartbeat-emitting iterations — the
	// next GetRun observes terminal and exits before its heartbeat.
	const wantHeartbeats = 3
	stageReads := 0
	f.setOnStages(func(f *driveFakeBackend) {
		stageReads++
		if stageReads == wantHeartbeats {
			f.runState = "succeeded"
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second // safety net; the deterministic settle fires first

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerDriveRun(server, r)

	var mu sync.Mutex
	var notes []*mcp.ProgressNotificationParams
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes = append(notes, req.Params)
			mu.Unlock()
		},
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	params := &mcp.CallToolParams{
		Name:      "fishhawk_drive_run",
		Arguments: map[string]any{"run_id": f.runID.String(), "github_repo": "x/y"},
	}
	params.SetProgressToken("drive-tok-1")
	res, err := clientSession.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}

	// Notifications are delivered async; wait for all wantHeartbeats to flush.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(notes)
		mu.Unlock()
		if n >= wantHeartbeats {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	// EXACTLY one heartbeat per poll iteration — not merely "at least one". The
	// deterministic settle bounds the drive to wantHeartbeats iterations, so a
	// regression emitting a single (or per-drive) notification fails here.
	if len(notes) != wantHeartbeats {
		t.Fatalf("received %d progress notifications at the real MCP boundary; want exactly %d (one per poll iteration)", len(notes), wantHeartbeats)
	}
	for i, n := range notes {
		if n.ProgressToken != "drive-tok-1" {
			t.Errorf("notification progressToken = %v, want the request token drive-tok-1", n.ProgressToken)
		}
		if !strings.HasPrefix(n.Message, "drive: run ") {
			t.Errorf("notification message = %q, want driveProgressMessage content", n.Message)
		}
		// Progress increments once per iteration (drive_run.go: progress++ before
		// each emit), so the i-th notification carries progress i+1 — a monotone
		// per-iteration cadence a single lumped emission cannot satisfy.
		if n.Progress != float64(i+1) {
			t.Errorf("notification[%d] progress = %v, want %d (one increment per poll iteration)", i, n.Progress, i+1)
		}
	}
}

// --- (T5b) no progressToken -> no emission (opt-in) at the real MCP boundary --

func TestDriveRun_ProgressHeartbeat_NoToken_NoEmission(t *testing.T) {
	// MCP progress is opt-in: a real CallTool that supplies NO progressToken must
	// receive ZERO progress notifications — the same real-boundary harness as the
	// emission test, minus SetProgressToken, so the client's handler proves the
	// driver emitted nothing.
	ctx := context.Background()
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "running", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 60 * time.Millisecond

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerDriveRun(server, r)

	var mu sync.Mutex
	var notes int
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, _ *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			notes++
			mu.Unlock()
		},
	})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// No SetProgressToken: the opt-in is not exercised.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_drive_run",
		Arguments: map[string]any{"run_id": f.runID.String(), "github_repo": "x/y"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	// Give any (erroneous) notifications a moment to arrive, then assert none did.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if notes != 0 {
		t.Errorf("received %d progress notifications with no progressToken; want 0 (opt-in)", notes)
	}
}

// --- (T5c) driveProgressMessage pure-function table -------------------------

func TestDriveProgressMessage(t *testing.T) {
	run := &Run{State: "running"}
	cases := []struct {
		name   string
		stages []Stage
		steps  int
		want   string
	}{
		{
			name:   "earliest non-terminal stage summarized",
			stages: []Stage{stg(drivePlanID, "plan", "succeeded", 0), stg(driveImplID, "implement", "running", 1)},
			steps:  2,
			want:   "drive: run running; next implement:running; steps 2; elapsed 5s",
		},
		{
			name:   "all terminal -> no non-terminal stage",
			stages: []Stage{stg(drivePlanID, "plan", "succeeded", 0)},
			steps:  0,
			want:   "drive: run running; next no non-terminal stage; steps 0; elapsed 5s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := driveProgressMessage(run, tc.stages, tc.steps, 5*time.Second)
			if got != tc.want {
				t.Errorf("driveProgressMessage = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- (g) DONE-MEANS: the #1905 no-spawn-evidence inference arm is DELETED -----

func TestDriveRun_DispatchedInferenceArmDeleted_AnchorsOnStageTimestamp(t *testing.T) {
	// The behavioral done-means for the inference deletion (plan test (g)): the
	// #1905 "'dispatched' with no spawn evidence -> immediate parked-for-host-
	// dispatch handoff" arm is GONE. Post-#1912 'dispatched' means a spawn attempt
	// EXISTS, so a 'dispatched' stage this invocation did not spawn is classified
	// PURELY on the runner-liveness threshold, anchored on the stage's own
	// max(updated_at, started_at) — NOT on any inferred no-evidence signal. Two
	// rows prove the classification behavior CHANGED, not just the code:
	//
	//   - FRESH updated_at, NO dispatch row, nil started_at: under the old inference
	//     arm this was an IMMEDIATE dispatched_stale handoff; now it reads LIVE and
	//     POLLS. This is the shipped-behavior change the deletion produced.
	//   - STALE updated_at past the threshold: stops dispatched_stale via the
	//     surviving liveness arm (anchored on updated_at), NOT the deleted inference
	//     arm — and never auto-spawns.
	t.Run("fresh_updated_at_no_row_polls", func(t *testing.T) {
		impl := stg(driveImplID, "implement", "dispatched", 1)
		impl.UpdatedAt = time.Now() // fresh spawn timestamp (the marker flip stamped it)
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			impl,
		})
		// Deliberately NO dispatch row and nil StartedAt — the exact shape the
		// deleted inference arm treated as an immediate handoff.
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveDispatchedStaleAfter = 10 * time.Second // fresh anchor < threshold -> live
		r.driveMaxWallclock = 40 * time.Millisecond    // never advances -> times out while polling

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q, want timeout — a fresh-updated_at 'dispatched' stage is LIVE now (the inference-arm handoff is deleted), so it polls", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("driver spawned a fresh 'dispatched' stage: %v (must never auto-spawn)", got)
		}
	})

	t.Run("stale_updated_at_stops_dispatched_stale", func(t *testing.T) {
		impl := stg(driveImplID, "implement", "dispatched", 1)
		impl.UpdatedAt = time.Now().Add(-time.Hour) // past the threshold: a dead runner
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			impl,
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveDispatchedStaleAfter = time.Millisecond // the hour-old anchor is past it
		r.driveMaxWallclock = 5 * time.Second
		// #1955: UNKNOWN probe -> the anchor-past-threshold path keeps its manual
		// dispatched_stale stop (this test pins the anchor classification, not the
		// probe branches).
		r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerUnknown }

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedDispatchedStale {
			t.Fatalf("stopped_reason = %q, want dispatched_stale (stale updated_at anchor, dead runner)", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("driver spawned a stale 'dispatched' stage: %v (must never auto-spawn)", got)
		}
		// The rewritten message drops the parked-for-host-dispatch handoff framing
		// and identifies the ambiguous attempt.
		var msg string
		for _, w := range out.Warnings {
			if strings.Contains(w, "runner-liveness threshold") {
				msg = w
			}
		}
		if msg == "" {
			t.Fatalf("no dispatched_stale warning; warnings: %v", out.Warnings)
		}
		for _, want := range []string{
			"Liveness is unknown",
			"fishhawk_get_run_status",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("stale message missing %q; got: %q", want, msg)
			}
		}
		// The message must NOT resurrect the deleted parked-for-host-dispatch
		// handoff framing.
		if strings.Contains(msg, "plan approval parks") || strings.Contains(msg, "no spawn evidence") {
			t.Errorf("stale message resurrects the deleted inference-arm framing: %q", msg)
		}
		checkStaleInspection(t, f, out)
	})
}

// --- (g2) the dispatch-row timestamp is NO LONGER a staleness anchor ----------

func TestDriveRun_DispatchRowNoLongerAnchorsStaleness(t *testing.T) {
	// The #1905 dispatch-row timestamp max-in is REMOVED (#1912): staleness anchors
	// PURELY on the stage's own max(updated_at, started_at). A stale-updated_at
	// 'dispatched' stage with a FRESH dispatch-evidence row therefore now STOPS
	// dispatched_stale — the fresh row no longer rescues it (it is attribution
	// only). Asserted for BOTH source values, since the row match itself stays
	// source-agnostic for the retry/fixup attribution it still feeds.
	for _, source := range []string{"fishhawk_drive_run", "fishhawk_dispatch_stage"} {
		t.Run(source, func(t *testing.T) {
			impl := stg(driveImplID, "implement", "dispatched", 1)
			impl.UpdatedAt = time.Now().Add(-time.Hour) // stale; the fresh row must NOT rescue it now
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				impl,
			})
			// A FRESH dispatch-evidence row — under the OLD model this reset the
			// anchor and made it poll; post-#1912 it no longer does.
			f.appendAuto(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": source, "note": ""})
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.driveDispatchedStaleAfter = time.Millisecond // the hour-old updated_at anchor is past it
			r.driveMaxWallclock = 5 * time.Second
			// #1955: UNKNOWN probe -> the stale anchor still stops dispatched_stale
			// (this test pins that a fresh dispatch row no longer anchors staleness).
			r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerUnknown }

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if out.StoppedReason != stoppedDispatchedStale {
				t.Fatalf("stopped_reason = %q, want dispatched_stale (a fresh %s dispatch row no longer anchors staleness)", out.StoppedReason, source)
			}
			if got := rec.list(); len(got) != 0 {
				t.Fatalf("driver spawned a stale 'dispatched' stage with a fresh %s row: %v", source, got)
			}
		})
	}
}

// --- (2) DONE-MEANS: a parked implement (awaiting_host_dispatch) auto-dispatches

func TestDriveRun_AwaitingHostDispatch_AutoDispatched(t *testing.T) {
	// The primary #1912 done-means (plan test 2): a run whose implement stage is
	// awaiting_host_dispatch after a delegated plan approval is AUTO-DISPATCHED by
	// the loop — record-act, the host-dispatch marker call, then exactly ONE
	// spawn, with NO manual handoff and NO dispatched_stale stop. It fails on any
	// no-op touch of driveDispatchableStage (a parked implement that is not
	// spawnable would never reach the spawn seam).
	impl := stg(driveImplID, "implement", "awaiting_host_dispatch", 1)
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "running") // the spawned runner reached its prompt fetch
		}
	})
	converge := 0
	f.setOnStages(func(f *driveFakeBackend) {
		converge++
		if converge >= 2 && f.stateOf("implement") == "running" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged (the parked implement auto-dispatched and settled); no dispatched_stale", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 1 || got[0] != "implement" {
		t.Fatalf("spawned %v, want exactly [implement] (one auto-dispatch of the parked stage)", got)
	}
	f.mu.Lock()
	marker := f.hostDispatchCalledN
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	if marker != 1 {
		t.Errorf("host-dispatch marker called %d times, want 1 (once, before the spawn)", marker)
	}
	if len(acts) != 1 || acts[0].Stage != "implement" {
		t.Errorf("recorded acts = %+v, want exactly one implement dispatch (record-before-spawn)", acts)
	}
}

// --- (c) DONE-MEANS: the host-dispatch marker fails closed -> zero spawns ------

func TestDriveRun_HostDispatchMarkerFails_NoSpawn(t *testing.T) {
	forbidNewSlotWaiter(t)
	for _, tc := range []struct{ name, state, cause string }{
		{"refused", "awaiting_host_dispatch", "host-dispatch boom"},
		{"lost reply", "dispatched", "EOF"},
		{"post-commit error", "dispatched", "confirmation failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "succeeded", 0), stg(driveImplID, "implement", "awaiting_host_dispatch", 1)})
			f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.driveMaxWallclock = timescale.D(5 * time.Second)
			tr := new(hostToolTrace)
			backend := tr.wrap(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/host-dispatch") {
					if tc.state == "dispatched" {
						response := httptest.NewRecorder()
						srv.Config.Handler.ServeHTTP(response, req)
						var admission HostDispatchResult
						if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &admission) != nil || !admission.Transitioned {
							t.Errorf("expected completed true admission: %s", response.Body)
						}
						if tc.name == "lost reply" {
							panic(http.ErrAbortHandler)
						}
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"confirmation failed"}}`))
						return
					}
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"dispatch_not_admissible","message":"host-dispatch boom"}}`))
					return
				}
				srv.Config.Handler.ServeHTTP(w, req)
			}))
			r.api = newAPIClient(config{backendURL: backend.URL, apiToken: "tok"})
			var out DriveRunOutput
			res := callHostTool(t, r, "fishhawk_drive_run", map[string]any{"run_id": f.runID.String(), "github_repo": "x/y", "working_dir": t.TempDir()}, &out)
			if res.IsError {
				t.Fatal(toolResultText(t, res))
			}
			if out.StoppedReason != stoppedHostDispatchFailed || len(out.StepsTaken) != 0 || len(rec.list()) != 0 || f.stateOfLocked("implement") != tc.state {
				t.Fatalf("stop=%s steps=%v launches=%v stage=%s", out.StoppedReason, out.StepsTaken, rec.list(), f.stateOfLocked("implement"))
			}
			checkDriveInspection(t, out, f.runID)
			checkDispatchText(t, strings.Join(out.Warnings, " "), tc.cause, "NOT spawning", driveImplID, f.runID.String())
			base := "/v0/runs/" + f.runID.String()
			tr.check(t, -1, base+"/auto-drive/acts", base+"/stages/"+driveImplID+"/host-dispatch")
		})
	}
}

// --- (T8b) evidence-bearing 'dispatched' with a ZERO anchor -> degrade to poll

func TestDriveRun_DispatchedZeroAnchor_DegradesToPolling(t *testing.T) {
	// The zero-value-anchor degrade branch (drive_run.go: `!anchor.IsZero() && ...`).
	// The 'dispatched' stage carries no usable spawn timestamp: UpdatedAt is the
	// zero value (stg() leaves it unset) and StartedAt is nil. The anchor
	// max(UpdatedAt, StartedAt) is therefore zero, and both drive_run.go's comment
	// and the README promise "A zero-value anchor degrades to polling (fail toward
	// polling, never toward a stale stop or a spawn)". A regression that dropped
	// the !anchor.IsZero() guard would make time.Since(zero) enormous and trip an
	// instant stale stop (or worse, reorder the branch toward a spawn) — this test
	// fails loudly if it does.
	impl := stg(driveImplID, "implement", "dispatched", 1) // UpdatedAt zero, StartedAt nil by default
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// A dispatch-evidence row (attribution only, post-#1912) with a ZERO Timestamp:
	// it no longer feeds the anchor, so the anchor stays zero.
	f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Time{})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveDispatchedStaleAfter = time.Millisecond // tiny: a NON-zero anchor would trip instantly; the zero anchor must NOT
	r.driveMaxWallclock = 40 * time.Millisecond    // degrade-to-poll -> polls to the deadline

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q, want timeout (zero anchor degrades to polling, never a stale stop)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("driver spawned a zero-anchor 'dispatched' stage: %v (must never auto-spawn)", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d acts on a zero-anchor degrade; want 0", nActs)
	}
}

// --- (T11) MANDATED end-to-end stale-recovery convergence -------------------

func TestDriveRun_StaleRecoveryConvergence_EndToEnd(t *testing.T) {
	// A stale stop is not permission to replay. Supply a separate recovered
	// park explicitly. This fixture cannot guarantee that recovery produces one.
	impl := stg(driveImplID, "implement", "dispatched", 1)
	impl.UpdatedAt = time.Now().Add(-time.Hour)
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
	})
	// Old driver-sourced spawn evidence (past the threshold): the first drive is
	// genuinely stale.
	f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Now().Add(-time.Hour))
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	// Large enough that a FRESH manual row reads live, small enough that the
	// hour-old evidence is past it.
	r.driveDispatchedStaleAfter = 10 * time.Second
	r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerUnknown }

	// (1) First drive: genuinely stale + ambiguous probe -> dispatched_stale.
	_, out1, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun #1: %v", err)
	}
	if out1.StoppedReason != stoppedDispatchedStale {
		t.Fatalf("driveRun #1 stopped_reason = %q, want dispatched_stale", out1.StoppedReason)
	}

	checkStaleInspection(t, f, out1)
	withFakeRunner(t, "exit 0")
	starts := countingSpawn(t, nil)
	in := DispatchStageInput{RunID: f.runID.String(), Workflow: "feature_change", Stage: "implement", GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false)}
	if _, _, err := r.dispatchStage(t.Context(), nil, in); err == nil {
		t.Fatal("manual dispatch replayed the stale attempt")
	} else {
		checkDispatchText(t, err.Error(), "already dispatched", "fishhawk_get_run_status", driveImplID)
	}
	checkStaleInspection(t, f, out1)
	if *starts != 0 {
		t.Fatal("manual launch before recovery")
	}
	f.mu.Lock()
	f.setState("implement", "awaiting_host_dispatch")
	f.mu.Unlock()
	if _, _, err := r.dispatchStage(t.Context(), nil, in); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.hostDispatchCalledN != 1 || *starts != 1 || f.stateOf("implement") != "dispatched" {
		t.Errorf("expected one fresh transition and start: %v starts=%d", f.requestLog, *starts)
	}
	f.mu.Unlock()
	// The manual verb landed exactly one FRESH act row into the shared log.
	var manualRows int
	for _, m := range f.autoRows() {
		if m["source"] == "fishhawk_dispatch_stage" {
			manualRows++
		}
	}
	if manualRows != 1 {
		t.Fatalf("manual dispatch recorded %d fishhawk_dispatch_stage rows, want 1", manualRows)
	}

	// Advance the stage as the fresh runner from the manual re-dispatch would.
	// Post-#1912 the convergence mechanism is the runner's prompt-fetch flip
	// dispatched->running (#1924): the fresh runner reaches its prompt fetch and
	// the backend flips the stage to 'running', so drive #2 reads it as in-flight
	// and polls rather than re-reporting stale (it never re-anchors off a stale
	// updated_at). It then advances running -> succeeded (with the run settling) —
	// the convergence tail.
	converge := 0
	f.setOnStages(func(f *driveFakeBackend) {
		converge++
		switch converge {
		case 1:
			// The fresh runner reached its prompt fetch: dispatched -> running.
			f.setState("implement", "running")
		case 2:
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})

	// Drive #2 observes prompt progress, polls and settles.
	_, out2, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun #2: %v", err)
	}
	if out2.StoppedReason == stoppedDispatchedStale {
		t.Fatalf("driveRun #2 re-reported dispatched_stale after a fresh manual re-dispatch — the recovery loop did NOT converge")
	}
	if out2.StoppedReason != stoppedMerged {
		t.Fatalf("driveRun #2 stopped_reason = %q, want merged (polled to convergence)", out2.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("re-invoked drive spawned a stage it did not own: %v (must never auto-spawn)", got)
	}
}

// --- (T12) StartedAt is spawn evidence AND a valid staleness anchor ----------

func TestDriveRun_StartedAtStalenessAnchor(t *testing.T) {
	// Direct coverage for the StartedAt path in the dispatched-guard staleness
	// anchor (drive_run.go): the `disp.StartedAt.After(anchor)` max over
	// max(UpdatedAt, StartedAt). The zero-anchor and stale-updated_at cases drive
	// the UpdatedAt path — these exercise StartedAt as the freshest anchor.

	t.Run("fresh_started_at_no_dispatch_row_polls", func(t *testing.T) {
		// A 'dispatched' stage with a STALE UpdatedAt, a FRESH StartedAt, and NO
		// dispatch row. StartedAt is the freshest anchor (so the stale-threshold
		// stop must NOT fire): the driver must POLL. A regression dropping StartedAt
		// from the anchor max would trip the stale threshold off the hour-old
		// UpdatedAt — this timeout fails if it does.
		started := time.Now()
		impl := stg(driveImplID, "implement", "dispatched", 1)
		impl.UpdatedAt = time.Now().Add(-time.Hour)
		impl.StartedAt = &started
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			impl,
		})
		// Deliberately NO dispatch row: StartedAt is the only spawn evidence.
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveDispatchedStaleAfter = 10 * time.Second // fresh StartedAt < threshold -> live
		r.driveMaxWallclock = 40 * time.Millisecond    // never advances -> times out while polling

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q, want timeout (fresh StartedAt is live spawn evidence, so it polls)", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("driver spawned a stage whose fresh StartedAt marks it live: %v (must never auto-spawn)", got)
		}
		if n := len(f.autoRows()); n != 0 {
			t.Errorf("run_auto_driven rows = %d, want 0 (no dispatch row seeded, no driver re-record)", n)
		}
	})

	t.Run("started_at_wins_over_older_updated_at", func(t *testing.T) {
		// StartedAt must win the anchor max when it is newer than UpdatedAt. Old
		// UpdatedAt (and an old attribution dispatch row, which post-#1912 no longer
		// anchors), but a FRESH StartedAt: the anchor resolves to StartedAt and the
		// stage reads live -> polls. A regression that omitted StartedAt from the
		// max would take the older UpdatedAt anchor and stop dispatched_stale.
		started := time.Now()
		impl := stg(driveImplID, "implement", "dispatched", 1)
		impl.UpdatedAt = time.Now().Add(-time.Hour)
		impl.StartedAt = &started
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			impl,
		})
		// An OLD dispatch-evidence row (older than StartedAt): StartedAt must still win.
		f.appendAutoAt(map[string]any{"act": "dispatch", "action": "dispatch_stage", "stage": "implement", "source": "fishhawk_drive_run", "note": ""}, time.Now().Add(-time.Hour))
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveDispatchedStaleAfter = 10 * time.Second
		r.driveMaxWallclock = 40 * time.Millisecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q, want timeout (fresh StartedAt wins over the older audit-row anchor)", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("driver spawned a stage StartedAt marks live: %v (must never auto-spawn)", got)
		}
	})
}

// --- (#1928) acceptance-dispatch admission in the drive loop ------------------

// TestDriveRun_AcceptanceShortCircuit_NoSpawn_ContinuesToMerge: when the drive
// loop reaches a dispatchable acceptance stage whose admission short-circuits,
// it records NO act, spawns NO runner, appends a short-circuit DriveStep, and
// the loop continues to merge after the stage settles server-side.
func TestDriveRun_AcceptanceShortCircuit_NoSpawn_ContinuesToMerge(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionShortCircuit = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.allSucceeded("plan", "implement", "acceptance") {
			f.runState = "succeeded" // webhook-settled on the next poll
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged:\n%+v", out.StoppedReason, out)
	}
	// NO acceptance runner spawned.
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			t.Errorf("a short-circuited acceptance stage must NOT spawn a runner; spawned: %v", rec.list())
		}
	}
	// NO acceptance dispatch act recorded.
	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	admissionN := f.admissionCalledN
	f.mu.Unlock()
	for _, a := range acts {
		if a.Stage == "acceptance" {
			t.Errorf("a short-circuited acceptance stage must record NO dispatch act; acts: %+v", acts)
		}
	}
	if admissionN < 1 {
		t.Errorf("admission endpoint calls = %d, want >= 1", admissionN)
	}
	// A short-circuit DriveStep was appended, naming the recorded not_validated
	// verdict (#2347) and never the word "passed" (#2458): no short-circuit
	// path ever records a passed verdict.
	var noted bool
	for _, s := range out.StepsTaken {
		if s.Kind != "dispatch" || s.Stage != "acceptance" {
			continue
		}
		if !strings.Contains(s.Note, "short-circuited server-side") {
			continue
		}
		noted = true
		if !strings.Contains(s.Note, plan.AcceptanceVerdictNotValidated) {
			t.Errorf("short-circuit DriveStep note must name %q: %q", plan.AcceptanceVerdictNotValidated, s.Note)
		}
		if passedWordRe.MatchString(s.Note) {
			t.Errorf("short-circuit DriveStep note must not name a passed verdict (#2458): %q", s.Note)
		}
	}
	if !noted {
		t.Errorf("missing the acceptance short-circuit DriveStep; steps: %+v", out.StepsTaken)
	}
}

// TestDriveRun_AcceptanceNeedsTarget_StopsResumable (#1953): a needs_target
// admission whose declared target is unreachable STOPS the drive with
// acceptance_needs_target — no record-act, no spawn — leaving the stage
// awaiting_host_dispatch so a re-invocation dispatches cleanly.
func TestDriveRun_AcceptanceNeedsTarget_StopsResumable(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	targetHost := hostOf(target.URL)
	target.Close()

	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionNeedsTarget = true
	f.admissionTargetHosts = []string{targetHost}
	f.admissionExpectedHeadSHA = probeExpectedSHA
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAcceptanceNeedsTarget {
		t.Fatalf("stopped_reason = %q, want acceptance_needs_target:\n%+v", out.StoppedReason, out)
	}
	// No acceptance runner spawned.
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			t.Errorf("a needs_target refusal must NOT spawn a runner; spawned: %v", rec.list())
		}
	}
	// No acceptance dispatch act recorded.
	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	for _, a := range acts {
		if a.Stage == "acceptance" {
			t.Errorf("a needs_target refusal must record NO dispatch act; acts: %+v", acts)
		}
	}
	// A DriveStep note names the host + head SHA.
	var noted bool
	for _, s := range out.StepsTaken {
		if s.Kind == "dispatch" && s.Stage == "acceptance" &&
			strings.Contains(s.Note, targetHost) && strings.Contains(s.Note, probeExpectedSHA) {
			noted = true
		}
	}
	if !noted {
		t.Errorf("missing the needs_target DriveStep naming host+SHA; steps: %+v", out.StepsTaken)
	}
	if out.NextActions == nil || out.NextActions.State != stoppedAcceptanceNeedsTarget {
		t.Errorf("NextActions = %+v, want state=%s", out.NextActions, stoppedAcceptanceNeedsTarget)
	}
}

// TestDriveRun_AcceptanceNeedsTargetVerified_Dispatches (#1953): a needs_target
// admission whose target is VERIFIED proceeds to record + spawn the acceptance
// stage exactly as today.
func TestDriveRun_AcceptanceNeedsTargetVerified_Dispatches(t *testing.T) {
	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)

	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionNeedsTarget = true
	f.admissionTargetHosts = []string{hostOf(target.URL)}
	f.admissionExpectedHeadSHA = probeExpectedSHA
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.allSucceeded("plan", "implement", "acceptance") {
			f.runState = "succeeded"
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	// Advance the acceptance stage to succeeded once its runner spawns, so the
	// loop can proceed to merge.
	f.setOnSpawn(func(f *driveFakeBackend, stageType string) {
		if stageType == "acceptance" {
			f.setState("acceptance", "succeeded")
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason == stoppedAcceptanceNeedsTarget {
		t.Fatalf("a verified target must dispatch, got acceptance_needs_target:\n%+v", out)
	}
	var spawnedAcc bool
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			spawnedAcc = true
		}
	}
	if !spawnedAcc {
		t.Errorf("a verified target must spawn the acceptance runner; spawned: %v", rec.list())
	}
}

// TestDriveRun_AcceptanceAdmissionError_FailsOpen: an admission error appends a
// warning and the drive falls through to today's record + spawn for the
// acceptance stage.
func TestDriveRun_AcceptanceAdmissionError_FailsOpen(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionStatus = http.StatusInternalServerError
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "acceptance" {
			f.setState("acceptance", "succeeded")
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.allSucceeded("plan", "implement", "acceptance") {
			f.runState = "succeeded"
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	// The acceptance stage spawned as today (fail-open).
	var spawnedAcceptance bool
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			spawnedAcceptance = true
		}
	}
	if !spawnedAcceptance {
		t.Errorf("an admission error must fall through to spawn the acceptance stage; spawned: %v", rec.list())
	}
	var warned bool
	for _, w := range out.Warnings {
		if strings.Contains(w, "acceptance-admission pre-check failed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("missing the fail-open admission warning; warnings: %v", out.Warnings)
	}
}

// TestDriveRun_AcceptanceAdmissionAuthzRejection_FailsClosed pins the #1928 authz
// concern for the drive verb: a 4xx admission rejection (403 cross_run_admission)
// is NOT fail-open — the drive HALTS with an error and spawns NO acceptance runner
// rather than proceed after the run-subject authorization boundary rejected it.
func TestDriveRun_AcceptanceAdmissionAuthzRejection_FailsClosed(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionStatus = http.StatusForbidden
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err == nil {
		t.Fatal("a 4xx admission rejection must halt the drive with an error, got nil")
	}
	if !strings.Contains(err.Error(), "rejected the dispatch") {
		t.Errorf("error = %q, want it to name the admission rejection", err)
	}
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			t.Errorf("a fail-closed admission rejection must NOT spawn the acceptance runner; spawned: %v", rec.list())
		}
	}
	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	for _, a := range acts {
		if a.Stage == "acceptance" {
			t.Errorf("a fail-closed admission rejection must record NO acceptance dispatch act; acts: %+v", acts)
		}
	}
}

// --- #1970: bind the host runner-liveness pgrep pattern to the spawn argv ---

// TestProbeRunnerLiveness drives the real `pgrep -f` exec seam so the probe
// invocation is covered end to end (not just the pure classifyPgrepResult). A
// freshly minted stage id matches no live process, so a working pgrep returns
// exit 1 -> runnerDead; a host without pgrep on PATH degrades to runnerUnknown.
// Both are acceptable: the point is to exercise the exec path, not to assert a
// host-specific verdict. The one direction that must never occur — a LIVE verdict
// for an id no process carries — is excluded.
func TestProbeRunnerLiveness(t *testing.T) {
	got := probeRunnerLiveness(context.Background(), uuid.New().String())
	if got != runnerDead && got != runnerUnknown {
		t.Errorf("probeRunnerLiveness(unmatched id) = %v, want runnerDead or runnerUnknown", got)
	}
}

// TestStageIDPgrepPattern pins the pure derivation of the probe pattern from the
// shared stageIDArgFlag constant: the value is "stage-id <uuid>", it carries no
// leading '-' (so BSD/procps flag parsing never eats it as an option), and it is
// derived from stageIDArgFlag by trimming the leading '--'. This is the pattern
// probeRunnerLiveness feeds to `pgrep -f`; the direction it protects is the
// false-DEAD one — a LIVE runner must never be classified DEAD, because a
// false-DEAD auto-recovers by spawning a SECOND runner into the same lineage lock
// (drive_run.go classifyPgrepResult: exit 1 -> runnerDead).
func TestStageIDPgrepPattern(t *testing.T) {
	const id = "9da4b47e-87b6-4def-bff6-debb9f3ba856"
	got := stageIDPgrepPattern(id)
	if want := "stage-id " + id; got != want {
		t.Errorf("stageIDPgrepPattern(%q) = %q, want %q", id, got, want)
	}
	if strings.HasPrefix(got, "-") {
		t.Errorf("pattern %q must not begin with '-' (BSD/procps flag-parse safety)", got)
	}
	// Derived from the shared spawn-flag constant, not an independent literal:
	// trimming the flag's leading '--' and appending " <id>" reproduces it, so a
	// rename of stageIDArgFlag moves the pattern in lockstep.
	if want := strings.TrimPrefix(stageIDArgFlag, "--") + " " + id; got != want {
		t.Errorf("pattern %q is not derived from stageIDArgFlag %q", got, stageIDArgFlag)
	}
}

// TestProbePatternMatchesSpawnArgv is the load-bearing binding for the
// composeRunnerArgv (run_stage.go) spawn site: it drives r.runStage for an
// implement stage through the recording runStageCommand seam, joins the captured
// argv with single spaces the way pgrep -f reads /proc cmdline, and asserts the
// derived probe pattern is a substring. A future switch of composeRunnerArgv to
// the `=`-joined single-token `--stage-id=<uuid>` form renders "...--stage-id=<uuid>..."
// which the space-separated pattern no longer matches, turning this RED — the
// false-DEAD direction the probe must never silently take. The two-token
// adjacency (stageIDArgFlag immediately followed by the stage id) is asserted
// directly so the intended token shape is pinned explicitly.
func TestProbePatternMatchesSpawnArgv(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	var capturedArgs []string
	origCmd := runStageCommand
	runStageCommand = func(_ string, args ...string) *exec.Cmd {
		capturedArgs = args
		return exec.Command("sh", "-c", "exit 0")
	}
	runStageLookPath = func(_ string) (string, error) { return "/fake/fishhawk-runner", nil }
	t.Cleanup(func() {
		runStageCommand = origCmd
		runStageLookPath = exec.LookPath
	})

	runID := uuid.New()
	stageID := uuid.New()
	seedStageOfType(fb, runID, stageID, "implement", "pending")

	if _, _, err := r.runStage(context.Background(), nil, RunStageInput{
		RunID:      runID.String(),
		StageID:    stageID.String(),
		Workflow:   "feature_change",
		Stage:      "implement",
		GitHubRepo: "x/y",
	}); err != nil {
		t.Fatalf("runStage: %v", err)
	}
	assertProbeMatchesArgv(t, "composeRunnerArgv", capturedArgs, stageID.String())
}

// TestProbePatternMatchesChildSpawnArgv is the load-bearing binding for the
// SECOND spawn site — the run_children.go inline child argv producer. The shared
// stageIDArgFlag constant binds only the flag SPELLING (a rename compile-breaks),
// NOT its two-token SHAPE: a future CHILD-ONLY change to
// `stageIDArgFlag + "=" + d.stageID` (single token) would still compile and
// silently produce the same false-DEAD verdict for child runners. Capturing the
// child argv via the run_children spawn seam and asserting both the pattern
// substring and the two-token adjacency turns that child-only drift RED.
func TestProbePatternMatchesChildSpawnArgv(t *testing.T) {
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	parent := uuid.New()
	child := uuid.New()
	seedChildRun(fb, child, "pending")
	seedPlanDecomposed(fb, parent, []string{child.String()}, 1)

	fb.mu.Lock()
	childStageID := fb.stagesByRun[child][0].ID
	fb.mu.Unlock()

	var (
		captured []string
		mu       sync.Mutex
	)
	withFakeSpawn(t, func(_ context.Context, _ string, argv, _ []string, _ *mcp.CallToolRequest, _ any) ([]RunnerEvent, []string, int, error) {
		mu.Lock()
		captured = append([]string(nil), argv...)
		mu.Unlock()
		return completedEvents("ok"), nil, 0, nil
	})

	if _, _, err := r.runChildren(context.Background(), nil, RunChildrenInput{
		RunID:        parent.String(),
		Workflow:     "wf",
		GitHubRepo:   "x/y",
		RunnerBinary: "/fake/fishhawk-runner",
	}); err != nil {
		t.Fatalf("runChildren: %v", err)
	}
	mu.Lock()
	argv := captured
	mu.Unlock()
	if len(argv) == 0 {
		t.Fatal("child spawn recorded no argv")
	}
	assertProbeMatchesArgv(t, "run_children child argv", argv, childStageID)
}

// assertProbeMatchesArgv renders argv the way pgrep -f reads /proc cmdline
// (space-joined) and asserts stageIDPgrepPattern(stageID) is a substring, then
// asserts the two-token adjacency: stageIDArgFlag immediately followed by the
// stage id token. Shared by both spawn-site binding tests so a shape drift at
// EITHER producer turns its test RED.
func assertProbeMatchesArgv(t *testing.T, site string, argv []string, stageID string) {
	t.Helper()
	joined := strings.Join(argv, " ")
	if pat := stageIDPgrepPattern(stageID); !strings.Contains(joined, pat) {
		t.Errorf("%s: probe pattern %q is not a substring of the space-joined spawn argv\nargv: %s", site, pat, joined)
	}
	idx := -1
	for i, tok := range argv {
		if tok == stageIDArgFlag {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("%s: spawn argv does not contain the shared %q flag token\nargv: %v", site, stageIDArgFlag, argv)
	}
	if idx+1 >= len(argv) || argv[idx+1] != stageID {
		t.Errorf("%s: expected %q to be immediately followed by the stage id %q (two-token shape); argv: %v", site, stageIDArgFlag, stageID, argv)
	}
}

// --- #2479: transport-conditional working_dir resolution -------------------

// TestDriveRun_HTTPTransportRefusesOmittedWorkingDir drives the real handler on
// an httpTransport resolver with working_dir OMITTED and asserts the OUTCOME: an
// error naming working_dir, no runner spawned, and NO committed state — the
// fakeBackend recorded ZERO auto-drive acts (drive_run's earliest state-
// committing side effect is the record-act) and ZERO host-dispatch markers. The
// no-state assertion lands on state, not error identity, per the counterfactual
// rule's committed-state clause: a fired-then-rolled-back refusal returns a
// byte-identical error (#2479).
func TestDriveRun_HTTPTransportRefusesOmittedWorkingDir(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.httpTransport = true
	r.driveMaxWallclock = 5 * time.Second

	_, _, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err == nil {
		t.Fatal("expected a refusal error when working_dir is omitted over HTTP")
	}
	if !strings.Contains(err.Error(), "working_dir") {
		t.Errorf("error should name working_dir; got %v", err)
	}
	if got := rec.list(); len(got) != 0 {
		t.Errorf("driver spawned despite the refusal: %v", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	markers := f.hostDispatchCalledN
	f.mu.Unlock()
	if nActs != 0 {
		t.Errorf("driver recorded %d auto-drive acts despite the refusal; want 0 (must commit no state)", nActs)
	}
	if markers != 0 {
		t.Errorf("host-dispatch markers called %d times, want 0 (refusal must commit no state)", markers)
	}
}

// TestDriveRun_StdioTransportOmittedResolvesToAbsoluteCwd asserts the stdio
// default: an omitted working_dir resolves to the absolute process cwd and the
// spawned argv carries `--working-dir <cwd>`, never "." (#2479).
func TestDriveRun_StdioTransportOmittedResolvesToAbsoluteCwd(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	var mu sync.Mutex
	var gotArgv []string
	r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		mu.Lock()
		gotArgv = append([]string(nil), argv...)
		mu.Unlock()
		typ := f.typeForStageID(stageID)
		rec.add(typ)
		f.mu.Lock()
		if f.onSpawn != nil {
			f.onSpawn(f, typ)
		}
		f.mu.Unlock()
		return "/tmp/log", nil
	}

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	mu.Lock()
	joined := strings.Join(gotArgv, " ")
	mu.Unlock()
	if !strings.Contains(joined, "--working-dir "+cwd) {
		t.Errorf("argv missing --working-dir %q: %v", cwd, joined)
	}
	if strings.Contains(joined, "--working-dir .") {
		t.Errorf("argv carries the literal \".\": %v", joined)
	}
	if out.ResolvedWorkingDir != cwd {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, cwd)
	}
}

// TestDriveRun_ExplicitWorkingDirEchoedAndUnchanged passes an explicit absolute
// working_dir and asserts resolved_working_dir echoes it and the spawned argv
// still carries `--working-dir <that path>` (#2479).
func TestDriveRun_ExplicitWorkingDirEchoedAndUnchanged(t *testing.T) {
	dir := t.TempDir()
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.httpTransport = true
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{dir}
	var mu sync.Mutex
	var gotArgv []string
	r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		mu.Lock()
		gotArgv = append([]string(nil), argv...)
		mu.Unlock()
		typ := f.typeForStageID(stageID)
		rec.add(typ)
		f.mu.Lock()
		if f.onSpawn != nil {
			f.onSpawn(f, typ)
		}
		f.mu.Unlock()
		return "/tmp/log", nil
	}

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y", WorkingDir: dir})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.ResolvedWorkingDir != dir {
		t.Errorf("resolved_working_dir = %q, want %q", out.ResolvedWorkingDir, dir)
	}
	mu.Lock()
	joined := strings.Join(gotArgv, " ")
	mu.Unlock()
	if !strings.Contains(joined, "--working-dir "+dir) {
		t.Errorf("argv missing --working-dir %q: %v", dir, joined)
	}
}

// TestDriveRun_InheritsBoundWorkingDir (E66.42 / #2482): drive_run called over
// HTTP with working_dir OMITTED inherits the run's start_run binding — the
// spawned argv carries --working-dir <bound> (the INHERITED value folded onto
// `in` and reaching the spawn) and resolved_working_dir echoes it.
func TestDriveRun_InheritsBoundWorkingDir(t *testing.T) {
	bound := t.TempDir()
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "pending", 1),
	})
	f.workingDir = bound // the run's start_run binding
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.httpTransport = true
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so this ACCEPT case keeps pinning what it was written to pin instead of
	// tripping on the confinement fail-closed default.
	r.allowedRoots = []string{bound}
	var mu sync.Mutex
	var gotArgv []string
	r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		mu.Lock()
		gotArgv = append([]string(nil), argv...)
		mu.Unlock()
		typ := f.typeForStageID(stageID)
		rec.add(typ)
		f.mu.Lock()
		if f.onSpawn != nil {
			f.onSpawn(f, typ)
		}
		f.mu.Unlock()
		return "/tmp/log", nil
	}

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.ResolvedWorkingDir != bound {
		t.Errorf("resolved_working_dir = %q, want inherited %q", out.ResolvedWorkingDir, bound)
	}
	mu.Lock()
	joined := strings.Join(gotArgv, " ")
	mu.Unlock()
	if !strings.Contains(joined, "--working-dir "+bound) {
		t.Errorf("argv missing inherited --working-dir %q: %v", bound, joined)
	}
}

// TestDriveRun_AcceptanceNeedsTarget_StepNamesPreviewCommand pins the drive
// loop's half of #3321: its needs_target stop step now names the CONCRETE
// bring-up command, with NO FISHHAWK_ACCEPTANCE_PREVIEW_CMD configured (the
// drive loop carries no auto_preview flag, so this is the defaulted path). Its
// PROCEED behaviour is unchanged — TestDriveRun_AcceptanceNeedsTargetVerified_Dispatches
// and TestDriveRun_AcceptancePreviewCmdSet_Dispatches below re-run unchanged.
func TestDriveRun_AcceptanceNeedsTarget_StepNamesPreviewCommand(t *testing.T) {
	origAttempts := acceptanceQuickProbeAttempts
	acceptanceQuickProbeAttempts = 1
	t.Cleanup(func() { acceptanceQuickProbeAttempts = origAttempts })

	target := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)
	targetHost := hostOf(target.URL)
	target.Close()

	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		stg(driveAccID, "acceptance", "pending", 2),
	})
	f.admissionNeedsTarget = true
	f.admissionTargetHosts = []string{targetHost}
	f.admissionExpectedHeadSHA = probeExpectedSHA
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{Note: "observe-only"}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAcceptanceNeedsTarget {
		t.Fatalf("stopped_reason = %q, want acceptance_needs_target", out.StoppedReason)
	}
	// #3796: the refusal names the head and the provisioning, never a command.
	var found bool
	for _, s := range out.StepsTaken {
		if s.Kind == "dispatch" && s.Stage == "acceptance" && strings.Contains(s.Note, probeExpectedSHA) &&
			strings.Contains(s.Note, "target.provisioner") {
			found = true
			if strings.Contains(s.Note, "scripts/dev") {
				t.Errorf("drive step names scripts/dev: %q", s.Note)
			}
		}
	}
	if !found {
		t.Errorf("no drive step names the head and target.provisioner; steps: %+v", out.StepsTaken)
	}
	for _, a := range out.NextActions.Actions {
		if strings.Contains(a.Reason, "scripts/dev") {
			t.Errorf("next action %s names scripts/dev: %q", a.Action, a.Reason)
		}
	}
}

// TestDriveRun_AcceptanceDeclaredUnregistered_StopsWithoutProbe pins the drive
// loop's provisioning wire (#4659 / #3796): the acceptance stage row declares
// target.provisioner "sandbox" and nothing registers it, so the drive stops
// acceptance_needs_target on acceptance_provisioner_unregistered with NO probe,
// act or spawn. The target serves the EXPECTED sha: were the stage row's
// declaration not passed into the gate, the stage would resolve unconfigured
// (the drive carries no auto_preview), the probe would verify and the drive
// would spawn.
func TestDriveRun_AcceptanceDeclaredUnregistered_StopsWithoutProbe(t *testing.T) {
	shrinkProbeAttempts(t)
	targetHost, hits := countingHealthz(t, probeExpectedSHA)

	acc := stg(driveAccID, "acceptance", "pending", 2)
	acc.AcceptanceProvisioner = "sandbox"
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		acc,
	})
	f.admissionNeedsTarget = true
	f.admissionTargetHosts = []string{targetHost}
	f.admissionExpectedHeadSHA = probeExpectedSHA
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		if f.allSucceeded("plan", "implement", "acceptance") {
			f.runState = "succeeded"
			return AutoDriveOutcome{Acted: true, Action: "merge", Note: "enabled auto-merge"}
		}
		return AutoDriveOutcome{Note: "observe-only"}
	})
	f.setOnSpawn(func(f *driveFakeBackend, stageType string) {
		if stageType == "acceptance" {
			f.setState("acceptance", "succeeded")
		}
	})
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAcceptanceNeedsTarget {
		t.Fatalf("stopped_reason = %q, want acceptance_needs_target (declared provisioner not wired into the gate?):\n%+v", out.StoppedReason, out)
	}
	for _, typ := range rec.list() {
		if typ == "acceptance" {
			t.Errorf("an unregistered declaration must NOT spawn a runner; spawned: %v", rec.list())
		}
	}
	f.mu.Lock()
	acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
	f.mu.Unlock()
	for _, a := range acts {
		if a.Stage == "acceptance" {
			t.Errorf("an unregistered declaration must record NO dispatch act; acts: %+v", acts)
		}
	}
	var noted bool
	for _, s := range out.StepsTaken {
		if s.Kind == "dispatch" && s.Stage == "acceptance" &&
			strings.Contains(s.Note, acceptanceProvisionerUnregisteredCode) &&
			strings.Contains(s.Note, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("no drive step names %s and the registry variable; steps: %+v", acceptanceProvisionerUnregisteredCode, out.StepsTaken)
	}
	if n := atomic.LoadInt64(hits); n != 0 {
		t.Errorf("probe requests = %d, want 0 (the unregistered refusal fires before any probe)", n)
	}
}

// --- forge target (E45.46 / #3463) -------------------------------------------

// gitlabParkedImplementFake is the shared drive fixture for the forge pins: a
// gitlab run whose implement stage is parked awaiting_host_dispatch, converging
// to succeeded once spawned, so the loop performs exactly one implement spawn.
func gitlabParkedImplementFake(baseURL string) *driveFakeBackend {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
	})
	f.forge = "gitlab"
	f.forgeBaseURL = baseURL
	// A gitlab run reports forge_unsupported, as a post-#4660 fishhawkd does,
	// so every caller below that reaches the spawn passes base_branch (#4758).
	f.defaultBranch, f.defaultBranchUnresolvedReason = "", "forge_unsupported"
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "implement" {
			f.setState("implement", "running")
		}
	})
	converge := 0
	f.setOnStages(func(f *driveFakeBackend) {
		converge++
		if converge >= 2 && f.stateOf("implement") == "running" {
			f.setState("implement", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	return f
}

// TestDriveRun_GitLabRun_ImplementDispatchCarriesForgeFlags (approval condition
// 2): github_repo OMITTED on a gitlab run → the implement dispatch argv carries
// `--github-repo <run-row path_with_namespace>` plus `--forge gitlab
// --gitlab-base-url <url>`, and the github.com-only origin auto-detect is never
// consulted (the stub would refuse the GitLab origin and the drive would warn).
// Counterfactual: delete the `repo = forgeTarget.Repo` default in driveRun and
// this goes RED on --github-repo.
func TestDriveRun_GitLabRun_ImplementDispatchCarriesForgeFlags(t *testing.T) {
	withFakeGitRemote(t, "git@gitlab.example.com:x/y.git", nil)
	f := gitlabParkedImplementFake("https://gitlab.example.com")
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), BaseBranch: "main"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged; warnings=%v", out.StoppedReason, out.Warnings)
	}
	argv := rec.argvFor("implement")
	if argv == nil {
		t.Fatalf("no implement spawn recorded; spawned %v", rec.list())
	}
	if !argvHasPair(argv, "--github-repo", "x/y") {
		t.Errorf("implement argv should default --github-repo from the run row: %v", argv)
	}
	if !argvHasPair(argv, "--forge", "gitlab") || !argvHasPair(argv, "--gitlab-base-url", "https://gitlab.example.com") {
		t.Errorf("implement argv should carry the gitlab forge flags: %v", argv)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "origin auto-detect") {
			t.Errorf("origin auto-detect ran for a gitlab run: %q", w)
		}
	}
}

// TestDriveRun_ForgeTarget_ReadViaSingleRunGet pins that drive_run derives its
// forge target through resolveRunForgeTarget's OWN pre-loop GET /v0/runs/{id},
// not from the loop's per-iteration view.Run. Because fetchRunDriveView hits
// the SAME single-run route, the list-omission trick the other producers use
// cannot discriminate here; the pin is instead (a) a call-count assertion —
// GET /v0/runs/{id} is read exactly TWICE before the loop's first /audit read
// (resolveWorkingDirForRun's read + the helper's), so removing the helper call
// or moving the derivation into the loop turns 2 into 1 — and (b) the fake
// serving forge_base_url on PRE-LOOP reads only, so a derivation from any read
// the loop itself makes (view.Run) hits the empty-base-URL refusal and goes RED.
func TestDriveRun_ForgeTarget_ReadViaSingleRunGet(t *testing.T) {
	f := gitlabParkedImplementFake("https://gitlab.example.com")
	f.forgeBaseURLPreLoopOnly = true
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y", BaseBranch: "main"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged; warnings=%v", out.StoppedReason, out.Warnings)
	}
	if argv := rec.argvFor("implement"); !argvHasPair(argv, "--gitlab-base-url", "https://gitlab.example.com") {
		t.Fatalf("implement argv did not carry the first-GET base URL: %v", argv)
	}
	f.mu.Lock()
	log := append([]string(nil), f.requestLog...)
	f.mu.Unlock()
	preLoopGets := 0
	for _, entry := range log {
		if strings.HasSuffix(entry, "/audit") || strings.HasSuffix(entry, "/stages") {
			break
		}
		if strings.HasPrefix(entry, "GET /v0/runs/"+f.runID.String()) {
			preLoopGets++
		}
	}
	if preLoopGets != 2 {
		t.Fatalf("pre-loop GET /v0/runs/{id} count = %d, want 2 (resolveWorkingDirForRun + resolveRunForgeTarget); log=%v", preLoopGets, log)
	}
}

// TestDriveRun_GitLabRun_NoBaseURL_StopsWithoutSpawn: a gitlab run with no
// forge_base_url stops with forge_unresolved, a warning naming both remedies,
// and ZERO spawns / marker calls / recorded acts. Counterfactual: delete the
// empty-ForgeBaseURL refusal in resolveRunForgeTarget and this goes RED.
func TestDriveRun_GitLabRun_NoBaseURL_StopsWithoutSpawn(t *testing.T) {
	f := gitlabParkedImplementFake("")
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedForgeUnresolved {
		t.Fatalf("stopped_reason = %q, want forge_unresolved", out.StoppedReason)
	}
	joined := strings.Join(out.Warnings, " ")
	for _, want := range []string{"forge_base_url", "FISHHAWKD_GITLAB_BASE_URL", "--forge-base-url"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warning should name %q; got %v", want, out.Warnings)
		}
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v; want nothing on a forge refusal", got)
	}
	f.mu.Lock()
	marker, acts := f.hostDispatchCalledN, len(f.recordedActs)
	f.mu.Unlock()
	if marker != 0 || acts != 0 {
		t.Fatalf("marker calls = %d, recorded acts = %d; want 0/0 (the refusal precedes every state-committing step)", marker, acts)
	}
}

// TestDriveRun_RunReadFails_StopsWithoutSpawn: an unreadable run row stops the
// drive with forge_unresolved and no spawn — never a github default.
func TestDriveRun_RunReadFails_StopsWithoutSpawn(t *testing.T) {
	f := gitlabParkedImplementFake("https://gitlab.example.com")
	rec := &spawnRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v0/runs/"+f.runID.String() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"run read boom"}}`))
			return
		}
		f.handler()(w, r)
	}))
	defer srv.Close()
	r := &runResolver{
		api:               newAPIClient(config{backendURL: srv.URL, apiToken: "tok"}),
		getenv:            func(string) string { return "" },
		drivePollInterval: time.Millisecond,
		driveMaxWallclock: 5 * time.Second,
		driveSpawn: func(_ string, argv, _ []string, _, stageID string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
			rec.addArgv(f.typeForStageID(stageID), argv)
			return "/tmp/log", nil
		},
	}

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y", WorkingDir: t.TempDir(), BaseBranch: "main"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedForgeUnresolved {
		t.Fatalf("stopped_reason = %q, want forge_unresolved", out.StoppedReason)
	}
	if !strings.Contains(strings.Join(out.Warnings, " "), "could not read run") {
		t.Errorf("warning should name the read failure: %v", out.Warnings)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v on an unreadable run", got)
	}
}

// --- E76.3 / #3766: the hand-off names the captain --------------------------

// driveHandoffFixture is a run parked at a paged implement gate
// (paged=true) or an observe-only plan gate (decision_required).
func driveHandoffFixture(paged bool) *driveFakeBackend {
	if paged {
		f := newDriveFake("running", []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "awaiting_approval", 1),
		})
		f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
			return AutoDriveOutcome{Paged: true, PageEvent: "reviewer_reject", Note: "must_page_human"}
		})
		return f
	}
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "awaiting_approval", 0),
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "no delegated knob"} })
	return f
}

func driveHandoff(t *testing.T, f *driveFakeBackend) DriveRunOutput {
	t.Helper()
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	defer srv.Close()
	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	return out
}

const driveCaptainBlock = `{"subject":"github:alice","identity_verified":true,"vacant":false,` +
	`"non_captain_approvers":["github:bob"],"note":"approved by github:bob; captain is github:alice"}`

// TestDriveRun_HandoffCarriesCaptain: both hand-off stop kinds copy the gate
// view's captain block — the backend-composed note verbatim — onto the output,
// in ONE gate-view read, with no warning.
func TestDriveRun_HandoffCarriesCaptain(t *testing.T) {
	for _, paged := range []bool{true, false} {
		f := driveHandoffFixture(paged)
		f.gateViewCaptain = driveCaptainBlock
		out := driveHandoff(t, f)
		want := "decision_required:plan_gate_parked"
		if paged {
			want = "paged:reviewer_reject"
		}
		if out.StoppedReason != want {
			t.Fatalf("paged=%v: stopped_reason = %q, want %q", paged, out.StoppedReason, want)
		}
		if out.Captain == nil || out.Captain.Subject != "github:alice" ||
			out.Captain.Note != "approved by github:bob; captain is github:alice" {
			t.Errorf("paged=%v: captain = %+v, want the gate view's block verbatim", paged, out.Captain)
		}
		if f.gateViewCalls != 1 {
			t.Errorf("paged=%v: gate-view reads = %d, want exactly 1", paged, f.gateViewCalls)
		}
		for _, w := range out.Warnings {
			if strings.Contains(w, "gate-view") {
				t.Errorf("paged=%v: unexpected gate-view warning %q", paged, w)
			}
		}
	}
}

// TestDriveRun_HandoffVacantAndAbsent: a vacant block is carried as stated;
// a gate view with no block (unwired / older backend) leaves Captain nil with
// no warning.
func TestDriveRun_HandoffVacantAndAbsent(t *testing.T) {
	f := driveHandoffFixture(true)
	f.gateViewCaptain = `{"identity_verified":false,"vacant":true,"non_captain_approvers":[]}`
	if out := driveHandoff(t, f); out.Captain == nil || !out.Captain.Vacant || out.Captain.Note != "" {
		t.Errorf("vacant: captain = %+v, want a vacant block", out.Captain)
	}
	f = driveHandoffFixture(true)
	out := driveHandoff(t, f)
	if out.Captain != nil || len(out.Warnings) != 0 {
		t.Errorf("absent: captain = %+v warnings = %v, want nil and none", out.Captain, out.Warnings)
	}
}

// TestDriveRun_HandoffGateViewErrorDegrades (C10): a failed gate-view read on
// a hand-off stop leaves stopped_reason, page_event and next_actions EXACTLY
// as the same fixture produces with a healthy read, adds exactly one warning
// naming the failed read, and omits Captain.
func TestDriveRun_HandoffGateViewErrorDegrades(t *testing.T) {
	for _, paged := range []bool{true, false} {
		hf := driveHandoffFixture(paged)
		healthy := driveHandoff(t, hf)
		f := driveHandoffFixture(paged)
		f.runID = hf.runID // identical fixture: next_actions embed the run id
		f.gateViewErr = true
		out := driveHandoff(t, f)
		if out.StoppedReason == "" || out.StoppedReason != healthy.StoppedReason || out.PageEvent != healthy.PageEvent {
			t.Errorf("paged=%v: stop = %q/%q, want the healthy %q/%q", paged, out.StoppedReason, out.PageEvent, healthy.StoppedReason, healthy.PageEvent)
		}
		gotNA, _ := json.Marshal(out.NextActions)
		wantNA, _ := json.Marshal(healthy.NextActions)
		if out.NextActions == nil || string(gotNA) != string(wantNA) {
			t.Errorf("paged=%v: next_actions changed by a failed enrichment read:\n got  %s\n want %s", paged, gotNA, wantNA)
		}
		if out.Captain != nil {
			t.Errorf("paged=%v: captain = %+v, want nil on a failed read", paged, out.Captain)
		}
		var named int
		for _, w := range out.Warnings {
			if strings.Contains(w, "gate-view read for the captain hand-off failed") {
				named++
			}
		}
		if named != 1 || len(out.Warnings) != len(healthy.Warnings)+1 {
			t.Errorf("paged=%v: warnings = %v, want exactly one added naming the failed gate-view read", paged, out.Warnings)
		}
	}
}

// TestDriveRun_NonHandoffStopMakesNoGateViewRead: a stop that hands nothing
// to a human (here the stall guard) makes no gate-view read and carries no
// captain, even when the backend would serve one.
func TestDriveRun_NonHandoffStopMakesNoGateViewRead(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	f.gateViewCaptain = driveCaptainBlock
	out := driveHandoff(t, f)
	if out.StoppedReason != stoppedStalled {
		t.Fatalf("fixture: stopped_reason = %q, want stalled (a non-hand-off stop)", out.StoppedReason)
	}
	if f.gateViewCalls != 0 || out.Captain != nil {
		t.Errorf("stop %q: gate-view reads = %d captain = %+v, want 0 and nil", out.StoppedReason, f.gateViewCalls, out.Captain)
	}
}

// --- E75.4 / #3732: the hand-off carries the gate precedent -----------------

const drivePrecedentBlock = `{"decision_class":"plan_approval","stage_id":"s1","index_version":"precedent-rank-v1",` +
	`"fingerprint":"fp1","items":[{"source_sequence":41,"source_entry_hash":"h41","run_id":"r","repo":"x/y",` +
	`"decision_class":"plan_approval","outcome":"approved","delegated":false,"decided_at":"2026-09-01T00:00:00Z",` +
	`"reason_sequence":41,"reason_excerpt":"looks right","matched_keys":{"touched_path_prefixes":[],` +
	`"touched_path_prefixes_total":0,"escalation_keys":[],"escalation_keys_total":0},` +
	`"score":{"touched_paths":0,"escalation_keys":0,"concern_category":0,"severity":0,"total":0.5}}],` +
	`"summary":{"count":1,"human":1,"delegated":0,"modal_outcome":"approved","agreement_ratio":1,` +
	`"doctrine_versions":[],"hard_filter_only":0},"truncated":false,"degraded":[],` +
	`"full_query":{"endpoint":"GET /v0/precedent?decision_class=plan_approval","tool":"fishhawk_precedent",` +
	`"decision_class":"plan_approval","repo":"x/y","run_id":"r","stage_id":"s1"}}`

// TestDriveRun_HandoffCarriesPrecedent: both hand-off stop kinds copy the gate
// view's precedent block onto the output from the SAME single gate-view read
// that supplies the captain — no second HTTP call — with the reason excerpt
// intact (drive_run is not a compaction surface).
func TestDriveRun_HandoffCarriesPrecedent(t *testing.T) {
	for _, paged := range []bool{true, false} {
		f := driveHandoffFixture(paged)
		f.gateViewCaptain = driveCaptainBlock
		f.gateViewPrecedent = drivePrecedentBlock
		out := driveHandoff(t, f)
		if out.Precedent == nil || out.Precedent.DecisionClass != "plan_approval" ||
			len(out.Precedent.Items) != 1 || out.Precedent.Items[0].SourceSequence != 41 ||
			out.Precedent.Items[0].ReasonExcerpt != "looks right" ||
			out.Precedent.Summary.AgreementRatio != 1 || out.Precedent.FullQuery.Tool != "fishhawk_precedent" {
			t.Errorf("paged=%v: precedent = %+v, want the gate view's block verbatim", paged, out.Precedent)
		}
		if out.Captain == nil {
			t.Errorf("paged=%v: captain lost when precedent was added", paged)
		}
		if f.gateViewCalls != 1 {
			t.Errorf("paged=%v: gate-view reads = %d, want exactly 1 (captain + precedent share one read)", paged, f.gateViewCalls)
		}
	}
}

// TestDriveRun_HandoffPrecedentDegrades: a failed gate-view read leaves
// Precedent nil (with the one named warning); an absent block leaves it nil
// with no warning; a non-hand-off stop makes no read and carries none.
func TestDriveRun_HandoffPrecedentDegrades(t *testing.T) {
	f := driveHandoffFixture(true)
	f.gateViewPrecedent = drivePrecedentBlock
	f.gateViewErr = true
	out := driveHandoff(t, f)
	if out.Precedent != nil {
		t.Errorf("read failure: precedent = %+v, want nil", out.Precedent)
	}
	var named int
	for _, w := range out.Warnings {
		if strings.Contains(w, "captain and precedent omitted") {
			named++
		}
	}
	if named != 1 {
		t.Errorf("read failure: warnings = %v, want exactly one naming the omitted precedent", out.Warnings)
	}

	f = driveHandoffFixture(true)
	if out := driveHandoff(t, f); out.Precedent != nil || len(out.Warnings) != 0 {
		t.Errorf("absent: precedent = %+v warnings = %v, want nil and none", out.Precedent, out.Warnings)
	}

	f = newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	f.gateViewPrecedent = drivePrecedentBlock
	if out := driveHandoff(t, f); out.StoppedReason != stoppedStalled || out.Precedent != nil || f.gateViewCalls != 0 {
		t.Errorf("non-hand-off stop %q: precedent = %+v reads = %d, want nil and 0", out.StoppedReason, out.Precedent, f.gateViewCalls)
	}
}

// TestDriveRun_ImplementStageFailedStops pins the #4426 stop (T-DR-1): a
// running local run the server PARKED on a category-C implement failure
// (implement failed, acceptance and review pending) stops with
// implement_stage_failed and the implement_failed retry decision, marking no
// host dispatch, spawning nothing and recording no act. Mechanism: without the
// branch the pending acceptance stage is the earliest non-terminal stage but
// its implement-succeeded precondition fails, so nothing is dispatchable and
// the loop falls through to the observe-only gate call and stops stalled.
func TestDriveRun_ImplementStageFailedStops(t *testing.T) {
	impl := stg(driveImplID, "implement", "failed", 1)
	cat := "C"
	impl.FailureCategory = &cat
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
		stg(uuid.NewSHA1(uuid.Nil, []byte("acceptance")).String(), "acceptance", "pending", 2),
		stg(uuid.NewSHA1(uuid.Nil, []byte("review")).String(), "review", "pending", 3),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 300 * time.Millisecond

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedImplementStageFailed {
		t.Fatalf("stopped_reason = %q, want %q", out.StoppedReason, stoppedImplementStageFailed)
	}
	if out.NextActions == nil || out.NextActions.State != "implement_failed" || len(out.NextActions.Actions) == 0 ||
		out.NextActions.Actions[0].Action != "fishhawk_retry_stage" || out.NextActions.Actions[0].Params["stage_id"] != driveImplID {
		t.Fatalf("next_actions = %+v, want implement_failed leading with fishhawk_retry_stage{stage_id: %s}", out.NextActions, driveImplID)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v on a parked run, want nothing", got)
	}
	f.mu.Lock()
	nActs, nMarks := len(f.recordedActs), f.hostDispatchCalledN
	f.mu.Unlock()
	if nActs != 0 || nMarks != 0 {
		t.Fatalf("recorded %d acts and %d host-dispatch marks on a parked run, want 0 and 0", nActs, nMarks)
	}
}

// TestDriveRun_AcceptanceStageFailedStops pins the #4356 stop: a running run
// the server PARKED on a category-C acceptance failure (acceptance failed,
// review still pending) stops with acceptance_stage_failed and a retry
// decision, recording no act and spawning nothing. Mechanism: without the
// branch the pending review reads as in flight behind the failed (terminal)
// acceptance stage, so the loop polls to its short test deadline and returns
// timeout.
func TestDriveRun_AcceptanceStageFailedStops(t *testing.T) {
	accID := uuid.NewSHA1(uuid.Nil, []byte("acceptance")).String()
	acc := stg(accID, "acceptance", "failed", 2)
	cat := "C"
	acc.FailureCategory = &cat
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "succeeded", 1),
		acc,
		stg(uuid.NewSHA1(uuid.Nil, []byte("review")).String(), "review", "pending", 3),
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 300 * time.Millisecond

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedAcceptanceStageFailed {
		t.Fatalf("stopped_reason = %q, want %q", out.StoppedReason, stoppedAcceptanceStageFailed)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 ||
		out.NextActions.Actions[0].Action != "fishhawk_retry_stage" || out.NextActions.Actions[0].Params["stage_id"] != accID {
		t.Fatalf("next_actions = %+v, want fishhawk_retry_stage{stage_id: %s} first", out.NextActions, accID)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v on a parked run, want nothing", got)
	}
	f.mu.Lock()
	nActs := len(f.recordedActs)
	f.mu.Unlock()
	if nActs != 0 {
		t.Fatalf("recorded %d acts on a parked run, want 0", nActs)
	}
}

// --- base branch (#4758) -----------------------------------------------------

// TestDriveRun_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch: base_branch
// omitted on a github run whose forge default_branch is "trunk" → the implement
// dispatch argv carries --base-branch trunk and --check-base-ref trunk.
func TestDriveRun_OmittedBaseBranch_SpawnsAgainstRunDefaultBranch(t *testing.T) {
	f := gitlabParkedImplementFake("")
	// Re-point the shared parked-implement fixture at a github run whose
	// default branch resolves to trunk.
	f.forge, f.forgeBaseURL = "", ""
	f.defaultBranch, f.defaultBranchUnresolvedReason = "trunk", ""
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged; warnings=%v", out.StoppedReason, out.Warnings)
	}
	argv := rec.argvFor("implement")
	if argv == nil {
		t.Fatalf("no implement spawn recorded; spawned %v", rec.list())
	}
	if !argvHasPair(argv, "--base-branch", "trunk") || !argvHasPair(argv, "--check-base-ref", "trunk") {
		t.Fatalf("implement argv should carry --base-branch trunk and --check-base-ref trunk from the run's default_branch: %v", argv)
	}
}

// TestDriveRun_UnresolvedDefaultBranch_StopsWithoutSpawn: base_branch omitted
// on a run whose default branch is unresolved → stopped_reason
// base_branch_unresolved pre-loop, with a DISPATCHABLE pending plan stage left
// unspawned: zero spawns, zero host-dispatch markers, zero record-acts, and a
// warning naming the reason and the remedy.
func TestDriveRun_UnresolvedDefaultBranch_StopsWithoutSpawn(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "pending", 0), // dispatchable — a deleted control would spawn this
		stg(driveImplID, "implement", "blocked", 1),
	})
	f.defaultBranch, f.defaultBranchUnresolvedReason = "", "repository_not_visible"
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedBaseBranchUnresolved {
		t.Fatalf("stopped_reason = %q, want %q; warnings=%v", out.StoppedReason, stoppedBaseBranchUnresolved, out.Warnings)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v on an unresolved default branch, want nothing", got)
	}
	f.mu.Lock()
	marks, acts := f.hostDispatchCalledN, len(f.recordedActs)
	f.mu.Unlock()
	if marks != 0 || acts != 0 {
		t.Fatalf("host-dispatch markers = %d, record-acts = %d; the stop must commit nothing", marks, acts)
	}
	joined := strings.Join(out.Warnings, "\n")
	for _, want := range []string{"repository_not_visible", "Pass base_branch explicitly"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings should name %q: %v", want, out.Warnings)
		}
	}
}

// TestDriveFixupConcernActions_JudgementParam pins, beside its builder, the
// `judgement` placeholder the out-of-band concern roster carries (ADR-117 D1,
// #4840): the backend refuses a waive or a defer without a human judgement, so
// both entries name every allowed value (and that tradeoff needs
// tradeoff_cost), never the refused unlabelled. The cancel entry takes no
// judgement and must not carry one. The base params still flow through.
func TestDriveFixupConcernActions_JudgementParam(t *testing.T) {
	base := map[string]string{"run_id": "r-1"}
	actions := driveFixupConcernActions(base)
	byName := map[string]SuggestedAction{}
	for _, a := range actions {
		byName[a.Action] = a
	}
	for _, name := range []string{"fishhawk_waive_concern", "fishhawk_defer_concern"} {
		a, ok := byName[name]
		if !ok {
			t.Fatalf("roster has no %s entry: %+v", name, actions)
		}
		j, ok := a.Params["judgement"]
		if !ok {
			t.Errorf("%s params = %v, want a judgement placeholder", name, a.Params)
			continue
		}
		for _, v := range concernJudgementValues {
			if !strings.Contains(j, v) {
				t.Errorf("%s judgement placeholder %q does not name %q", name, j, v)
			}
		}
		for _, want := range []string{"REQUIRED", "tradeoff_cost"} {
			if !strings.Contains(j, want) {
				t.Errorf("%s judgement placeholder %q does not say %q", name, j, want)
			}
		}
		if strings.Contains(j, "unlabelled") {
			t.Errorf("%s judgement placeholder %q offers unlabelled, which the backend refuses", name, j)
		}
		if a.Params["run_id"] != "r-1" {
			t.Errorf("%s params = %v, want the base run_id folded in", name, a.Params)
		}
	}
	cancel, ok := byName["fishhawk_cancel_run"]
	if !ok {
		t.Fatalf("roster has no fishhawk_cancel_run entry: %+v", actions)
	}
	if _, present := cancel.Params["judgement"]; present {
		t.Errorf("fishhawk_cancel_run params = %v, want no judgement", cancel.Params)
	}
	if _, present := base["judgement"]; present {
		t.Errorf("the shared base params map was mutated: %v", base)
	}
}

// TestDriveRun_Description_ErrorIsStateSignal pins the #5214 rule 15 sentence:
// an error mid-drive is a state signal, so the caller re-reads the run status
// before ending the turn.
func TestDriveRun_Description_ErrorIsStateSignal(t *testing.T) {
	desc := listToolDescriptions(t)["fishhawk_drive_run"]
	for _, want := range []string{"STATE signal, not a stop condition", "fishhawk_get_run_status", "next_actions before ending the turn"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_drive_run description missing %q:\n%s", want, desc)
		}
	}
}

// --- queued dispatch (#3969 / ADR-094 D1) -----------------------------------

// admitQueued ends the scripted queue: the next marker POST takes the 200
// CAS-flip arm. It locks: it runs on the test goroutine with no lock held.
func (f *driveFakeBackend) admitQueued() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostDispatchQueued = false
}

// queuedDriveSeams prepares a queued fishhawk_drive_run. It shrinks the slot
// waiter's poll interval and cap BEFORE the drive call, because the queued arm
// reads them synchronously (approval condition Q6), and stubs
// dispatchSpawnDetached to a recorder that fails the test: the drive's waiter
// must spawn through the drive's OWN spawn closure, never the dispatch_stage
// seam. Its last cleanup, which runs first, waits for every waiter to exit
// before the seams are restored. It returns the dispatchSpawnDetached call
// counter.
func queuedDriveSeams(t *testing.T) *queuedSpawnLog {
	t.Helper()
	wrong := &queuedSpawnLog{}
	savedSpawn := dispatchSpawnDetached
	savedPoll, savedCap := concurrencySlotPollInterval, concurrencyWaiterCap
	dispatchSpawnDetached = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		t.Errorf("dispatchSpawnDetached called for stage %s: a queued drive's waiter must spawn through the drive's own spawn closure", stageID)
		return wrong.spawn(binary, argv, env, runID, stageID, report, probe)
	}
	concurrencySlotPollInterval = 5 * time.Millisecond
	concurrencyWaiterCap = 20 * time.Second
	t.Cleanup(func() {
		dispatchSpawnDetached = savedSpawn
		concurrencySlotPollInterval, concurrencyWaiterCap = savedPoll, savedCap
	})
	t.Cleanup(func() { waitSlotWaitersDrained(t) })
	return wrong
}

// driveRunnerBinEnv is an r.getenv that resolves FISHHAWK_RUNNER_BIN to bin():
// the queued arm's prepare re-resolves the runner binary at admission even
// under an injected driveSpawn seam (approval condition Q3).
func driveRunnerBinEnv(bin func() string) func(string) string {
	return func(k string) string {
		if k == "FISHHAWK_RUNNER_BIN" {
			return bin()
		}
		return ""
	}
}

// TestDriveRun_QueuedDispatchStopsAwaitingSlot (#3969): a 409
// concurrency_slot_queued marker answer at the drive's shared marker site is
// not a host_dispatch_failed stop, for a plan, implement or acceptance stage
// (approval condition Q5: the acceptance row is unconditional). The drive
// spawns nothing, stops awaiting_concurrency_slot with fishhawk_await_stage
// on the queued stage as its first next action, and on admission the slot
// waiter spawns the runner exactly ONCE through the drive's injected
// driveSpawn recorder: only the drive's own spawn closure reaches it, because
// dispatchSpawnDetached is stubbed to fail the test.
func TestDriveRun_QueuedDispatchStopsAwaitingSlot(t *testing.T) {
	reviewID := uuid.NewSHA1(uuid.Nil, []byte("review")).String()
	for _, tc := range []struct {
		stage   string
		stageID string
		stages  []Stage
	}{
		{stage: "plan", stageID: drivePlanID, stages: []Stage{
			stg(drivePlanID, "plan", "awaiting_host_dispatch", 0),
			stg(driveImplID, "implement", "blocked", 1),
		}},
		{stage: "implement", stageID: driveImplID, stages: []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
		}},
		{stage: "acceptance", stageID: driveAccID, stages: []Stage{
			stg(drivePlanID, "plan", "succeeded", 0),
			stg(driveImplID, "implement", "succeeded", 1),
			stg(driveAccID, "acceptance", "awaiting_host_dispatch", 2),
			stg(reviewID, "review", "succeeded", 3),
		}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			f := newDriveFake("running", tc.stages)
			f.hostDispatchQueued = true
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			// Cleanups run LIFO: admit (so a test that fails while queued
			// still lets its waiter exit), drain the waiters, restore the
			// seams, then close the fake.
			t.Cleanup(srv.Close)
			wrong := queuedDriveSeams(t)
			t.Cleanup(f.admitQueued)
			r.getenv = driveRunnerBinEnv(func() string { return "/fake/fishhawk-runner" })
			r.driveMaxWallclock = 5 * time.Second
			workingDir := t.TempDir()

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: workingDir, GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun on a queued marker: %v (a queued dispatch is not a failure)", err)
			}
			if out.StoppedReason != stoppedAwaitingConcurrencySlot || out.StoppedReason == stoppedHostDispatchFailed {
				t.Fatalf("stopped_reason = %q, want awaiting_concurrency_slot (not host_dispatch_failed); warnings: %v", out.StoppedReason, out.Warnings)
			}
			if got := rec.list(); len(got) != 0 {
				t.Fatalf("drive spawned %v at return, want nothing while the stage is queued", got)
			}
			na := out.NextActions
			if na == nil || na.State != stoppedAwaitingConcurrencySlot || len(na.Actions) != 2 {
				t.Fatalf("next_actions = %+v, want the awaiting_concurrency_slot pointer with two actions", na)
			}
			first, second := na.Actions[0], na.Actions[1]
			if first.Action != "fishhawk_await_stage" || first.Params["stage_id"] != tc.stageID || first.Params["run_id"] != f.runID.String() ||
				first.Params["stage"] != tc.stage || !strings.Contains(first.Precondition, "QUEUED") {
				t.Fatalf("first next action = %+v, want fishhawk_await_stage on the queued %s stage", first, tc.stage)
			}
			if second.Action != "fishhawk_drive_run" || second.Params["run_id"] != f.runID.String() || second.Params["working_dir"] != workingDir {
				t.Fatalf("second next action = %+v, want fishhawk_drive_run {run_id, working_dir} to resume", second)
			}
			if n := len(out.StepsTaken); n == 0 || out.StepsTaken[n-1].Kind != "dispatch" || out.StepsTaken[n-1].Stage != tc.stage ||
				!strings.Contains(out.StepsTaken[n-1].Note, "queued for the local concurrency slot") || !strings.Contains(out.StepsTaken[n-1].Note, slotWaiterStarted) {
				t.Fatalf("steps_taken = %+v, want a final dispatch step noting the queue and the started waiter", out.StepsTaken)
			}
			joined := strings.Join(out.Warnings, "\n")
			for _, want := range []string{"NO runner was spawned", "DETACHED", "re-invoke fishhawk_drive_run"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings missing %q: %s", want, joined)
				}
			}
			f.mu.Lock()
			acts := append([]RecordAutoDriveAct(nil), f.recordedActs...)
			queuedN := f.hostDispatchQueuedN
			f.mu.Unlock()
			if len(acts) != 1 || acts[0].Stage != tc.stage {
				t.Errorf("recorded acts = %+v, want exactly one %s dispatch (record-before-dispatch)", acts, tc.stage)
			}
			if queuedN < 1 {
				t.Errorf("queued marker answers = %d, want >= 1", queuedN)
			}
			if st := f.stateOfLocked(tc.stage); st != "awaiting_host_dispatch" {
				t.Fatalf("%s state = %q at return, want awaiting_host_dispatch while queued", tc.stage, st)
			}

			f.admitQueued()
			slotWaitFor(t, "the waiter's spawn after admission", func() bool { return len(rec.list()) > 0 })
			waitSlotWaitersDrained(t)
			if got := rec.list(); len(got) != 1 || got[0] != tc.stage {
				t.Fatalf("spawns after admission = %v, want exactly [%s] through the drive's spawn closure", got, tc.stage)
			}
			if argv := rec.argvFor(tc.stage); !argvHasPair(argv, "--stage-id", tc.stageID) || !argvHasPair(argv, "--stage", tc.stage) {
				t.Errorf("spawn argv = %v, want the %s stage's argv", argv, tc.stage)
			}
			if n := len(wrong.snapshot()); n != 0 {
				t.Fatalf("dispatchSpawnDetached calls = %d, want 0", n)
			}
			if st := f.stateOfLocked(tc.stage); st != "dispatched" {
				t.Fatalf("%s state = %q after admission, want dispatched", tc.stage, st)
			}
		})
	}
}

// stateOfLocked is stateOf for the test goroutine: it takes f.mu.
func (f *driveFakeBackend) stateOfLocked(typ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateOf(typ)
}

// TestDriveRun_LiveWaiterOwnsSpawnOnTransitionedFalse (#3969, concern
// 86b55541): the drive reads the implement stage awaiting_host_dispatch, then
// this process's slot waiter is admitted inside the window before the drive's
// own marker POST (the marker hook flips the stage to dispatched), so the
// drive's marker answers 200 transitioned:false. With a waiter held in the
// window — live through the marker, or spawned and exited inside it — the
// drive spawns NOTHING and stops awaiting_concurrency_slot. With no waiter,
// a competing winner must still prevent an ordinary launch.
func TestDriveRun_LiveWaiterOwnsSpawnOnTransitionedFalse(t *testing.T) {
	forbidNewSlotWaiter(t)
	for _, tc := range []struct {
		name               string
		hold, exitAtMarker bool
	}{
		{name: "waiter live through the marker", hold: true},
		{name: "waiter exits inside the window", hold: true, exitAtMarker: true},
		{name: "no-waiter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
			})
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			// Make an unexpected launch observable and stop the drive immediately.
			f.setOnSpawn(func(f *driveFakeBackend, typ string) { f.setState(typ, "failed") })
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			t.Cleanup(srv.Close)
			release := func() {}
			if tc.hold {
				release = holdSlotWaiter(t, uuid.MustParse(driveImplID))
			}
			inner := srv.Config.Handler
			tr := new(hostToolTrace)
			wrapped := tr.wrap(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/host-dispatch") {
					// The waiter's admission lands first: the drive's marker
					// then finds the stage already dispatched.
					f.mu.Lock()
					f.setState("implement", "dispatched")
					f.mu.Unlock()
					if tc.exitAtMarker {
						release()
					}
				}
				inner.ServeHTTP(w, req)
			}))

			r.api = newAPIClient(config{backendURL: wrapped.URL, apiToken: "tok"})
			r.getenv = driveRunnerBinEnv(func() string { return "/fake/fishhawk-runner" })
			r.driveMaxWallclock = timescale.D(2 * time.Second)
			var out DriveRunOutput
			res := callHostTool(t, r, "fishhawk_drive_run", map[string]any{"run_id": f.runID.String(), "working_dir": t.TempDir(), "github_repo": "x/y"}, &out)
			if res.IsError {
				t.Fatal(toolResultText(t, res))
			}
			base := "/v0/runs/" + f.runID.String()
			tr.check(t, -1, base+"/auto-drive/acts", base+"/stages/"+driveImplID+"/host-dispatch")
			if got := rec.list(); len(got) != 0 || f.stateOfLocked("implement") != "dispatched" {
				t.Fatalf("spawns=%v state=%s stopped=%s", got, f.stateOfLocked("implement"), out.StoppedReason)
			}
			if slotWaiters.heldSince(uuid.MustParse(driveImplID), slotWaiters.mark()) != (tc.hold && !tc.exitAtMarker) {
				t.Fatal("unexpected waiter after marker")
			}
			if !tc.hold {
				if out.StoppedReason != stoppedHostDispatchFailed || len(out.StepsTaken) != 0 {
					t.Fatalf("stop=%s steps=%v", out.StoppedReason, out.StepsTaken)
				}
				checkDispatchText(t, strings.Join(out.Warnings, " "), driveImplID, f.runID.String(), "transitioned")
				checkDriveInspection(t, out, f.runID)
				return
			}
			if out.StoppedReason != stoppedAwaitingConcurrencySlot {
				t.Fatalf("stopped_reason = %q, want awaiting_concurrency_slot; warnings: %v", out.StoppedReason, out.Warnings)
			}
			na := out.NextActions
			if na == nil || len(na.Actions) != 2 || na.Actions[0].Action != "fishhawk_await_stage" || na.Actions[0].Params["stage_id"] != driveImplID {
				t.Fatalf("next_actions = %+v, want fishhawk_await_stage on the implement stage first", na)
			}
			if n := len(out.StepsTaken); n == 0 || out.StepsTaken[n-1].Kind != "dispatch" || !strings.Contains(out.StepsTaken[n-1].Note, "the waiter may own the spawn") {
				t.Fatalf("steps_taken = %+v, want a final dispatch step naming the existing waiter", out.StepsTaken)
			}
			joined := strings.Join(out.Warnings, "\n")
			for _, want := range []string{"spawned NO runner", "fresh eligible local park", "fishhawk_get_run_status", "exited without admission", "re-invoke fishhawk_drive_run", "fishhawk_drive_run call are DROPPED"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings missing %q: %s", want, joined)
				}
			}
		})
	}
}

// TestDriveRun_QueuedPrepareUsesAdmissionTimeInputs (approval condition Q3,
// ADR-087): the drive's queued-arm prepare re-resolves the runner binary and
// rebuilds the env with the token CURRENT at admission. The binary and token
// change after the drive returns and before the waiter is admitted; the spawn
// through the drive's own closure carries the new values, not the
// queue-time ones.
func TestDriveRun_QueuedPrepareUsesAdmissionTimeInputs(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
	})
	f.hostDispatchQueued = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	t.Cleanup(srv.Close) // after the waiter drain (LIFO)
	queuedDriveSeams(t)
	runnerBin := "/old/fishhawk-runner"
	r.getenv = driveRunnerBinEnv(func() string { return runnerBin })
	type spawnCall struct {
		binary    string
		argv, env []string
	}
	var mu sync.Mutex
	var calls []spawnCall
	r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, spawnCall{binary: binary, argv: append([]string(nil), argv...), env: append([]string(nil), env...)})
		return "/tmp/log", nil
	}
	var captured []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		captured = append(captured, spec)
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil || out.StoppedReason != stoppedAwaitingConcurrencySlot || len(captured) != 1 {
		t.Fatalf("driveRun = %q, %v, waiter starts %d; want one queued waiter", out.StoppedReason, err, len(captured))
	}
	spec := captured[0]
	if spec.verb != "fishhawk_drive_run" || spec.stageID.String() != driveImplID || spec.runID != f.runID || len(spec.nonce) != 36 ||
		spec.poll != 5*time.Millisecond || spec.spawn == nil || spec.report == nil || spec.probe == nil {
		t.Fatalf("waiter spec = %+v, want the implement stage, a nonce, the shrunk poll and the spawn/report/probe", spec)
	}

	// Between queue and admission: a new runner binary and a rotated token.
	runnerBin = "/new/fishhawk-runner"
	r.api.token = "tok-rotated"
	f.admitQueued()
	_, done := slotWaiters.start(spec) // the real waiter, started after the change
	waitDone(t, done)
	mu.Lock()
	got := append([]spawnCall(nil), calls...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("spawns = %d, want exactly one on admission through the drive's spawn closure", len(got))
	}
	if got[0].binary != "/new/fishhawk-runner" {
		t.Errorf("spawned binary = %q, want the admission-time /new/fishhawk-runner", got[0].binary)
	}
	// Never print the env: the process environment may carry a real token.
	hasRotated, hasQueueTime := envHas(got[0].env, "FISHHAWK_API_TOKEN=tok-rotated"), envHas(got[0].env, "FISHHAWK_API_TOKEN=tok")
	if !hasRotated || hasQueueTime {
		t.Errorf("spawn env: admission-time token present = %v, queue-time token present = %v; want only the admission-time FISHHAWK_API_TOKEN=tok-rotated", hasRotated, hasQueueTime)
	}
	if !argvHasPair(got[0].argv, "--stage-id", driveImplID) {
		t.Errorf("spawn argv = %v, want the implement stage's argv", got[0].argv)
	}
}

// TestDriveRun_QueuedPrepareFailureReleasesSlot: when the runner binary no
// longer resolves at admission, the queued arm's prepare fails, so the waiter
// spawns NOTHING and releases the admitted slot through the reap-failure path
// (expected_state dispatched, category C).
func TestDriveRun_QueuedPrepareFailureReleasesSlot(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
	})
	f.hostDispatchQueued = true
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	t.Cleanup(srv.Close) // after the waiter drain (LIFO)
	queuedDriveSeams(t)
	t.Cleanup(f.admitQueued)
	var mu sync.Mutex
	runnerBin := "/fake/fishhawk-runner"
	r.getenv = driveRunnerBinEnv(func() string { mu.Lock(); defer mu.Unlock(); return runnerBin })
	savedLook, savedExe := runStageLookPath, runStageExecutable
	runStageLookPath = func(string) (string, error) { return "", errStub("not on PATH") }
	runStageExecutable = func() (string, error) { return "", errStub("no executable") }
	t.Cleanup(func() { runStageLookPath, runStageExecutable = savedLook, savedExe })

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil || out.StoppedReason != stoppedAwaitingConcurrencySlot {
		t.Fatalf("driveRun = %q, %v; want awaiting_concurrency_slot", out.StoppedReason, err)
	}
	mu.Lock()
	runnerBin = "" // the binary stops resolving while the stage is queued
	mu.Unlock()
	f.admitQueued()
	slotWaitFor(t, "the waiter's slot release", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.reapFailures) > 0
	})
	waitSlotWaitersDrained(t)
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none when prepare fails at admission", got)
	}
	f.mu.Lock()
	reaps := append([]reapFailureRequest(nil), f.reapFailures...)
	f.mu.Unlock()
	if len(reaps) != 1 || reaps[0].Category != "C" || reaps[0].ExpectedState == nil || *reaps[0].ExpectedState != "dispatched" ||
		!strings.Contains(reaps[0].Reason, "fishhawk-runner not on PATH") {
		t.Fatalf("reap-failure reports = %+v, want one category-C release pinned to dispatched naming the unresolved binary", reaps)
	}
}

// TestDriveRun_Description_QueuedDispatch pins the tool text and the
// stopped_reason schema for the queued arm (#3969).
func TestDriveRun_Description_QueuedDispatch(t *testing.T) {
	desc := strings.Join(strings.Fields(listToolDescriptions(t)["fishhawk_drive_run"]), " ")
	for _, want := range []string{
		"QUEUES for this host's local concurrency slot",
		"for a plan, implement or acceptance stage alike",
		"stops awaiting_concurrency_slot",
		"spawns its runner DETACHED exactly once through the drive's own spawn path",
		"next_actions lead with fishhawk_await_stage on the queued stage",
		"Any other marker failure still stops host_dispatch_failed",
		"transitioned=true", "hosted work", "cross-host or delayed", "no guaranteed return to a park", "#6234", "raw clients",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_drive_run description missing %q", want)
		}
	}
	schema, err := jsonschema.For[DriveRunOutput](nil)
	if err != nil {
		t.Fatalf("infer DriveRunOutput schema: %v", err)
	}
	if prop := schema.Properties["stopped_reason"]; prop == nil || !strings.Contains(prop.Description, "| awaiting_concurrency_slot |") {
		t.Errorf("stopped_reason schema does not list awaiting_concurrency_slot: %+v", prop)
	}
}

// --- #5298: feature_change acceptance before a pending review stage ---------

// driveFeatureChangeAcceptanceFake builds the #5298 layout: plan and implement
// succeeded (implement review_agents_configured = configured, nil = absent),
// acceptance pending at a LOWER sequence than the still-pending human review.
// dispatched marks the implement stage as runner-dispatched (dispatched_at
// set); false models a decomposed parent that reached succeeded via fan-in.
func driveFeatureChangeAcceptanceFake(configured *int, dispatched bool) *driveFakeBackend {
	impl := stg(driveImplID, "implement", "succeeded", 1)
	impl.ReviewAgentsConfigured = configured
	if dispatched {
		at := time.Now().Add(-time.Hour).UTC()
		impl.DispatchedAt = &at
	}
	return newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		impl,
		stg(driveAccID, "acceptance", "pending", 2),
		stg(driveReviewID, "review", "pending", 3),
	})
}

func driveIntPtr(n int) *int { return &n }

func driveSettleAcceptanceOnSpawn(f *driveFakeBackend) {
	f.setOnSpawn(func(f *driveFakeBackend, typ string) {
		if typ == "acceptance" {
			f.setState("acceptance", "succeeded")
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
}

func TestDriveRun_FeatureChangeAcceptance_DispatchesWithReviewStagePending(t *testing.T) {
	cases := []struct {
		name       string
		configured *int
		seed       func(f *driveFakeBackend)
	}{
		{"round_complete_clean", driveIntPtr(2), func(f *driveFakeBackend) {
			f.seedImplementReviewStarted(2)
			f.seedImplementReviewed("approve")
			f.seedImplementReviewed("approve")
		}},
		{"round_complete_with_concerns", driveIntPtr(2), func(f *driveFakeBackend) {
			f.seedImplementReviewStarted(2)
			f.seedImplementReviewed("approve")
			f.seedImplementReviewed("approve_with_concerns")
		}},
		{"no_reviewers_configured", driveIntPtr(0), func(*driveFakeBackend) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := driveFeatureChangeAcceptanceFake(tc.configured, true)
			tc.seed(f)
			driveSettleAcceptanceOnSpawn(f)
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.driveMaxWallclock = 2 * time.Second

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if got := rec.list(); len(got) != 1 || got[0] != "acceptance" {
				t.Fatalf("spawn sequence = %v (stopped %q); want [acceptance] with the later review stage pending", got, out.StoppedReason)
			}
		})
	}
}

func TestDriveRun_FeatureChangeAcceptance_HeldWhileImplementReviewInFlight(t *testing.T) {
	f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), true)
	f.seedImplementReviewStarted(2)
	f.seedImplementReviewed("approve") // 1 of 2: pending
	driveSettleAcceptanceOnSpawn(f)
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 60 * time.Millisecond

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q; want timeout (poll while the round is in flight, never stalled)", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v while the implement review round was in flight", got)
	}
	if !strings.Contains(strings.Join(out.Warnings, "\n"), hdRefuseImplementReviewInFlight) {
		t.Fatalf("warnings = %v; want the deadline to name %s", out.Warnings, hdRefuseImplementReviewInFlight)
	}
	if out.NextActions == nil || out.NextActions.State != "implement_review_pending" {
		t.Fatalf("next_actions = %+v; want implement_review_pending", out.NextActions)
	}
}

func TestDriveRun_DecomposedParentAcceptance_HeldUntilRoundStarts(t *testing.T) {
	t.Run("held_to_deadline", func(t *testing.T) {
		f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), false)
		driveSettleAcceptanceOnSpawn(f)
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 60 * time.Millisecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped_reason = %q; want timeout", out.StoppedReason)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("spawned %v before the consolidated round started", got)
		}
		if !strings.Contains(strings.Join(out.Warnings, "\n"), hdRefuseImplementReviewNotStarted) {
			t.Fatalf("warnings = %v; want the deadline to name %s", out.Warnings, hdRefuseImplementReviewNotStarted)
		}
		if out.NextActions == nil || out.NextActions.State != "implement_review_not_started" {
			t.Fatalf("next_actions = %+v; want implement_review_not_started", out.NextActions)
		}
		if !driveHasAction(out.NextActions.Actions, "fishhawk_rerun_review") {
			t.Fatalf("next_actions = %+v; want fishhawk_rerun_review for a decomposed parent", out.NextActions.Actions)
		}
	})
	t.Run("spawns_once_round_settles", func(t *testing.T) {
		f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), false)
		driveSettleAcceptanceOnSpawn(f)
		reads := 0
		f.setOnStages(func(f *driveFakeBackend) {
			reads++
			if reads == 3 { // the round starts and settles mid-drive
				f.seedImplementReviewStarted(2)
				f.seedImplementReviewed("approve")
				f.seedImplementReviewed("approve")
			}
		})
		rec := &spawnRecorder{}
		r, srv := newDriveResolver(t, f, rec)
		defer srv.Close()
		r.driveMaxWallclock = 2 * time.Second

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if got := rec.list(); len(got) != 1 || got[0] != "acceptance" {
			t.Fatalf("spawn sequence = %v (stopped %q); want [acceptance] once the round settled", got, out.StoppedReason)
		}
		if reads < 3 {
			t.Fatalf("stage reads = %d; acceptance spawned before the round was seeded", reads)
		}
	})
}

// #5298 (concern eb54866c): a hold the loop observed, then released by another
// actor (here a runner picks acceptance up elsewhere), must not be named at the
// deadline: the round-hold state is cleared on every step-(c) pass.
func TestDriveRun_FeatureChangeAcceptance_HoldReleasedElsewhereNotNamedAtDeadline(t *testing.T) {
	f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), true)
	f.seedImplementReviewStarted(2)
	f.seedImplementReviewed("approve") // 1 of 2: in flight, so the first passes hold
	reads := 0
	f.setOnStages(func(f *driveFakeBackend) {
		reads++
		if reads == 3 { // acceptance now runs elsewhere; it is no longer held
			f.setState("acceptance", "running")
		}
	})
	driveSettleAcceptanceOnSpawn(f)
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	synctest.Test(t, func(t *testing.T) {
		r.api.http.Transport = awaitChildrenTransport{handler: srv.Config.Handler}
		// driveSleep advances virtual time after each pass: reads at 0 and 2 ns
		// see the hold, the 4 ns read releases it, and the 6 ns read sees it running.
		// At 8 ns the After check exceeds the 7 ns deadline before a fifth read.
		// No fixture timestamp is compared with the virtual clock on this path.
		const tick = 2 * time.Nanosecond
		r.drivePollInterval = tick
		r.driveMaxWallclock = 4*tick - time.Nanosecond

		_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
		if err != nil {
			t.Fatalf("driveRun: %v", err)
		}
		if out.StoppedReason != stoppedTimeout {
			t.Fatalf("stopped reason = %q; want %q", out.StoppedReason, stoppedTimeout)
		}
		if reads < 4 {
			t.Fatalf("stage reads = %d; the loop never iterated past the release", reads)
		}
		if got := rec.list(); len(got) != 0 {
			t.Fatalf("spawned %v; acceptance ran elsewhere", got)
		}
		if w := strings.Join(out.Warnings, "\n"); strings.Contains(w, "held by the implement review round") {
			t.Fatalf("warnings = %v; a released hold must not be named at the deadline", out.Warnings)
		}
		if out.NextActions != nil && (out.NextActions.State == "implement_review_pending" || out.NextActions.State == "implement_review_not_started") {
			t.Fatalf("next_actions = %+v; a released hold must not set the round-hold arm", out.NextActions)
		}
	})
}

// seedPlanDecomposed appends a plan_decomposed row through the fake's own audit
// slice (W5): the positive decomposition signal the not-started arm resolves
// an unknown shape from.
func (f *driveFakeBackend) seedPlanDecomposed() {
	f.seq++
	f.audit = append(f.audit, AuditEntry{
		ID: uuid.New().String(), Sequence: f.seq, RunID: f.runID.String(),
		Category: "plan_decomposed", Payload: map[string]any{"child_run_ids": []any{uuid.New().String()}},
	})
}

// #5298 (concerns 8bbba318, 3b8b838d): a fan-in verify pass dispatches a
// decomposed parent's implement stage (stamping dispatched_at) before its first
// consolidated round, so dispatched_at alone cannot pick the not-started shape.
// The deadline resolves it from plan_decomposed: a parent keeps
// fishhawk_rerun_review, a positively non-decomposed run gets the hand
// acceptance dispatch, and an unreadable record never offers acceptance.
func TestDriveRun_NotStartedHold_DeadlineShapeFromPlanDecomposed(t *testing.T) {
	cases := []struct {
		name         string
		seed         func(f *driveFakeBackend)
		wantRerun    bool
		wantDispatch bool
	}{
		{"redispatched_parent", func(f *driveFakeBackend) { f.seedPlanDecomposed() }, true, false},
		{"non_decomposed", func(*driveFakeBackend) {}, false, true},
		{"plan_decomposed_unreadable", func(f *driveFakeBackend) { f.auditErrCategory = "plan_decomposed" }, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), true)
			tc.seed(f)
			driveSettleAcceptanceOnSpawn(f)
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.driveMaxWallclock = 60 * time.Millisecond

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if out.StoppedReason != stoppedTimeout {
				t.Fatalf("stopped_reason = %q; want timeout", out.StoppedReason)
			}
			if got := rec.list(); len(got) != 0 {
				t.Fatalf("spawned %v before the round started", got)
			}
			if out.NextActions == nil || out.NextActions.State != "implement_review_not_started" {
				t.Fatalf("next_actions = %+v; want implement_review_not_started", out.NextActions)
			}
			if got := driveHasAction(out.NextActions.Actions, "fishhawk_rerun_review"); got != tc.wantRerun {
				t.Fatalf("fishhawk_rerun_review offered = %v; want %v (actions %+v)", got, tc.wantRerun, out.NextActions.Actions)
			}
			if got := driveHasAction(out.NextActions.Actions, "fishhawk_dispatch_stage"); got != tc.wantDispatch {
				t.Fatalf("fishhawk_dispatch_stage offered = %v; want %v (actions %+v)", got, tc.wantDispatch, out.NextActions.Actions)
			}
		})
	}
}

// TestResolveImplementReviewNotStartedShape_ReadsOnlyWhenUnknown pins the
// fold's cost gate: an arm whose shape the stages already prove, or any other
// arm, makes no plan_decomposed read and is left unchanged.
func TestResolveImplementReviewNotStartedShape_ReadsOnlyWhenUnknown(t *testing.T) {
	f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), false) // DispatchedAt nil: a proven parent
	f.seedPlanDecomposed()
	pdReads := 0
	f.setOnAudit(func(_ *driveFakeBackend, category string) {
		if category == "plan_decomposed" {
			pdReads++
		}
	})
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	defer srv.Close()
	run := &Run{ID: f.runID.String(), RunnerKind: "local"}
	f.mu.Lock()
	stages := append([]Stage(nil), f.stages...)
	f.mu.Unlock()
	for _, na := range []*NextActions{
		implementReviewNotStartedNextActions(run, implementReviewShapeDecomposedParent, Stage{}),
		{State: "implement_review_pending"},
	} {
		beforeState, beforeActions := na.State, strings.Join(actionNames(na), ",")
		r.resolveImplementReviewNotStartedShape(context.Background(), f.runID, run, stages, na)
		if na.State != beforeState || strings.Join(actionNames(na), ",") != beforeActions {
			t.Fatalf("na changed from %s %s to %s %v", beforeState, beforeActions, na.State, actionNames(na))
		}
	}
	if pdReads != 0 {
		t.Fatalf("plan_decomposed reads = %d; want 0 when the shape is already proven", pdReads)
	}
}

func TestDriveRun_FeatureChangeAcceptance_ReviewStatusReadFailsClosed(t *testing.T) {
	f := driveFeatureChangeAcceptanceFake(driveIntPtr(2), true)
	f.auditErrCategory = "implement_review_started"
	driveSettleAcceptanceOnSpawn(f)
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 2 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedDispatchCheckFailed {
		t.Fatalf("stopped_reason = %q; want dispatch_check_failed", out.StoppedReason)
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("spawned %v on an unreadable implement review round", got)
	}
}

func TestImplementReviewRoundHold(t *testing.T) {
	implWith := func(c *int) []Stage {
		return []Stage{{Type: "implement", State: "succeeded", ReviewAgentsConfigured: c}}
	}
	cases := []struct {
		name   string
		status *ReviewStatus
		conf   *int
		want   string
	}{
		{"pending_configured_2", &ReviewStatus{Status: "pending"}, driveIntPtr(2), hdRefuseImplementReviewInFlight},
		{"pending_configured_0", &ReviewStatus{Status: "pending"}, driveIntPtr(0), hdRefuseImplementReviewInFlight},
		{"pending_configured_nil", &ReviewStatus{Status: "pending"}, nil, hdRefuseImplementReviewInFlight},
		{"none_configured_2", &ReviewStatus{Status: "none"}, driveIntPtr(2), hdRefuseImplementReviewNotStarted},
		{"none_configured_0", &ReviewStatus{Status: "none"}, driveIntPtr(0), ""},
		{"none_configured_nil", &ReviewStatus{Status: "none"}, nil, ""},
		{"nil_status_configured_2", nil, driveIntPtr(2), hdRefuseImplementReviewNotStarted},
		{"complete_configured_2", &ReviewStatus{Status: "complete"}, driveIntPtr(2), ""},
		{"skipped_configured_2", &ReviewStatus{Status: "skipped"}, driveIntPtr(2), ""},
		{"failed_configured_2", &ReviewStatus{Status: "failed"}, driveIntPtr(2), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := implementReviewRoundHold(tc.status, implWith(tc.conf)); got != tc.want {
				t.Fatalf("implementReviewRoundHold = %q; want %q", got, tc.want)
			}
		})
	}
}

func driveHasAction(actions []SuggestedAction, name string) bool {
	for _, a := range actions {
		if a.Action == name {
			return true
		}
	}
	return false
}

// --- #4676 (Z4): delegated merge_not_ready ----------------------------------

// driveNotReadyOutcome is an observe-only gate answer carrying the
// merge_not_ready object.
func driveNotReadyOutcome(state string, resumable, conflicting bool, note string) AutoDriveOutcome {
	return AutoDriveOutcome{Note: note, MergeNotReady: &autoDriveMergeNotReady{
		MergeableState: state, Resumable: resumable, Conflicting: conflicting, ClaimOutcome: "pre_claim",
	}}
}

// TestDriveRun_MergeNotReadyResumableKeepsPolling (Z4, C23/CC2): five
// identical resumable merge_not_ready answers never stall the driver (the
// stall guard would stop at three); it keeps polling until the run settles,
// recording ONE observe step for the repeated note, and calls the gate on
// alternate ticks only (CC10).
func TestDriveRun_MergeNotReadyResumableKeepsPolling(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
	ticks := 0
	f.setOnStages(func(f *driveFakeBackend) {
		ticks++
		if f.gateCalls >= 5 {
			f.runState = "succeeded"
		}
	})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return driveNotReadyOutcome("blocked", true, false, "not merge-ready: blocked; the next tick re-gates")
	})
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	defer srv.Close()

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q after %d gate calls, want merged (a resumable merge_not_ready never stalls)", out.StoppedReason, f.gateCalls)
	}
	if f.gateCalls < 5 {
		t.Fatalf("gate calls = %d, want >= 5", f.gateCalls)
	}
	observe := 0
	for _, st := range out.StepsTaken {
		if st.Kind == "gate" && st.Action == "observe" {
			observe++
		}
	}
	if observe != 1 {
		t.Errorf("observe steps = %d, want 1 for the repeated identical note: %+v", observe, out.StepsTaken)
	}
	// CC10: the gate is skipped on alternate ticks, so the stage reads (one
	// per tick) outnumber the gate calls.
	if ticks < 2*f.gateCalls-1 {
		t.Errorf("ticks = %d for %d gate calls, want the gate called on alternate ticks only", ticks, f.gateCalls)
	}
}

// TestDriveRun_MergeNotReadyResumableTimesOut: an always-resumable state ends
// at the max_minutes deadline, never stalled.
func TestDriveRun_MergeNotReadyResumableTimesOut(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
		return driveNotReadyOutcome("unknown", true, false, "not merge-ready: unknown")
	})
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	defer srv.Close()
	r.driveMaxWallclock = 80 * time.Millisecond

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedTimeout {
		t.Fatalf("stopped_reason = %q after %d gate calls, want timeout (never stalled)", out.StoppedReason, f.gateCalls)
	}
}

// TestDriveRun_MergeNotReadyNonResumableStops (Z4, C24): a non-resumable
// state stops decision_required:merge_not_ready after ONE gate call, with the
// note in the steps and warnings; behind offers fishhawk_rebase_run_branch
// first, and a conflict is non-resumable too.
func TestDriveRun_MergeNotReadyNonResumableStops(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       string
		conflicting bool
		first       string
	}{
		{name: "draft", state: "draft", first: "fishhawk_get_gate_view"},
		{name: "behind", state: "behind", first: "fishhawk_rebase_run_branch"},
		{name: "conflicting", state: "dirty", conflicting: true, first: "fishhawk_get_gate_view"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := "not merge-ready: " + tc.state + "; gh pr ready; waiting will not clear it"
			f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "weird_wedged", 0)})
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
				return driveNotReadyOutcome(tc.state, false, tc.conflicting, note)
			})
			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			defer srv.Close()

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if out.StoppedReason != "decision_required:"+driveMergeNotReadyState {
				t.Fatalf("stopped_reason = %q, want decision_required:merge_not_ready", out.StoppedReason)
			}
			if f.gateCalls != 1 {
				t.Errorf("gate calls = %d, want 1", f.gateCalls)
			}
			if n := len(out.StepsTaken); n == 0 || out.StepsTaken[n-1].Note != note {
				t.Errorf("steps = %+v, want the note on the last step", out.StepsTaken)
			}
			if !strings.Contains(strings.Join(out.Warnings, "\n"), note) {
				t.Errorf("warnings = %v, want the note", out.Warnings)
			}
			if out.NextActions == nil || len(out.NextActions.Actions) == 0 || out.NextActions.Actions[0].Action != tc.first {
				t.Fatalf("next_actions = %+v, want %s first", out.NextActions, tc.first)
			}
			names := ""
			for _, a := range out.NextActions.Actions {
				names += a.Action + " "
			}
			if !strings.Contains(names, "fishhawk_get_gate_view") || !strings.Contains(names, "fishhawk_merge_run") {
				t.Errorf("next_actions = %s, want fishhawk_get_gate_view and fishhawk_merge_run", names)
			}
		})
	}
}

// --- marker base for a dependent decomposition child (#5299) ---------------

// TestDriveRun_DependentChild_SpawnsOnMarkerBaseBranch: an IMMEDIATE admission
// whose 200 marker names the parent's consolidated branch spawns the implement
// against it, not the run's default branch "main"; the override warning rides
// out.Warnings, and the drive still reaches merged through the unchanged
// head-pinned merge path (#4676).
func TestDriveRun_DependentChild_SpawnsOnMarkerBaseBranch(t *testing.T) {
	f := gitlabParkedImplementFake("")
	f.forge, f.forgeBaseURL = "", ""
	f.defaultBranch, f.defaultBranchUnresolvedReason = "main", ""
	f.hostDispatchBaseBranch = markerBaseFixture
	rec := &spawnRecorder{}
	r, srv := newDriveResolver(t, f, rec)
	defer srv.Close()
	r.driveMaxWallclock = 5 * time.Second

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
	if err != nil {
		t.Fatalf("driveRun: %v", err)
	}
	if out.StoppedReason != stoppedMerged {
		t.Fatalf("stopped_reason = %q, want merged; warnings=%v", out.StoppedReason, out.Warnings)
	}
	argv := rec.argvFor("implement")
	if argv == nil {
		t.Fatalf("no implement spawn recorded; spawned %v", rec.list())
	}
	assertSpawnedOnMarkerBase(t, argv, "main")
	if joined := strings.Join(out.Warnings, "\n"); !strings.Contains(joined, "DEPENDENT decomposition child") || !strings.Contains(joined, markerBaseFixture) {
		t.Errorf("warnings = %q, want the marker-base override warning", out.Warnings)
	}
}

// TestDriveRun_DependentChild_QueuedSpawnsOnAdmittingBaseBranch: the drive's
// queued prepare (driveQueuedPrepare) takes the ADMITTING response's
// base_branch, so the waiter's spawn through the drive's own spawn closure
// carries the consolidated branch, not "main".
func TestDriveRun_DependentChild_QueuedSpawnsOnAdmittingBaseBranch(t *testing.T) {
	f := newDriveFake("running", []Stage{
		stg(drivePlanID, "plan", "succeeded", 0),
		stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
	})
	f.hostDispatchQueued = true
	f.hostDispatchBaseBranch = markerBaseFixture
	f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	t.Cleanup(srv.Close) // after the waiter drain (LIFO)
	queuedDriveSeams(t)
	r.getenv = driveRunnerBinEnv(func() string { return "/fake/fishhawk-runner" })
	var mu sync.Mutex
	var spawned [][]string
	r.driveSpawn = func(_ string, argv, _ []string, _, _ string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		spawned = append(spawned, append([]string(nil), argv...))
		return "/tmp/log", nil
	}
	var captured []slotWaiterSpec
	saved := startSlotWaiter
	startSlotWaiter = func(spec slotWaiterSpec) (string, <-chan struct{}) {
		captured = append(captured, spec)
		return slotWaiterStarted, nil
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
	if err != nil || out.StoppedReason != stoppedAwaitingConcurrencySlot || len(captured) != 1 {
		t.Fatalf("driveRun = %q, %v, waiter starts %d; want one queued waiter", out.StoppedReason, err, len(captured))
	}
	f.admitQueued()
	_, done := slotWaiters.start(captured[0])
	waitDone(t, done)
	mu.Lock()
	got := append([][]string(nil), spawned...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("spawns = %d, want exactly one on admission through the drive's spawn closure", len(got))
	}
	assertSpawnedOnMarkerBase(t, got[0], "main")
}

// --- the marker's capacity_warning (#5615, ADR-094 A5) ----------------------

// TestDriveRun_SurfacesCapacityWarning_Immediate: an immediate admission
// whose 200 carries capacity_warning surfaces it in the drive's warnings,
// prefixed with the stage record name; a warning-free 200 adds nothing.
func TestDriveRun_SurfacesCapacityWarning_Immediate(t *testing.T) {
	for _, withWarning := range []bool{true, false} {
		t.Run("warning="+strconv.FormatBool(withWarning), func(t *testing.T) {
			f := gitlabParkedImplementFake("")
			f.forge, f.forgeBaseURL = "", ""
			f.defaultBranch, f.defaultBranchUnresolvedReason = "main", ""
			if withWarning {
				f.hostDispatchCapacityWarning = &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}
			}
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.api.hostLabel = fixedHostLabel("h1")
			r.driveMaxWallclock = 5 * time.Second

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if rec.argvFor("implement") == nil {
				t.Fatalf("no implement spawn recorded; spawned %v", rec.list())
			}
			joined := strings.Join(out.Warnings, "\n")
			if got := strings.Contains(joined, "implement: capacity_warning: "+capacityWarningWant); got != withWarning {
				t.Errorf("warnings carry the stage-prefixed capacity_warning = %v, want %v: %q", got, withWarning, out.Warnings)
			}
			if !withWarning && strings.Contains(joined, "capacity_warning") {
				t.Errorf("warning-free answer added a capacity_warning line: %q", out.Warnings)
			}
		})
	}
}

// TestDriveRun_SurfacesCapacityWarning_Queued: a queued 409 whose details
// carry capacity_warning surfaces it in the drive's warnings on the
// awaiting_concurrency_slot stop; a warning-free 409 adds nothing.
func TestDriveRun_SurfacesCapacityWarning_Queued(t *testing.T) {
	for _, withWarning := range []bool{true, false} {
		t.Run("warning="+strconv.FormatBool(withWarning), func(t *testing.T) {
			f := newDriveFake("running", []Stage{
				stg(drivePlanID, "plan", "succeeded", 0),
				stg(driveImplID, "implement", "awaiting_host_dispatch", 1),
			})
			f.hostDispatchQueued = true
			if withWarning {
				f.hostDispatchCapacityWarning = &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: 3, Source: "default"}
			}
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome { return AutoDriveOutcome{Note: "observe-only"} })
			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			t.Cleanup(srv.Close)
			r.api.hostLabel = fixedHostLabel("h1")
			saved := startSlotWaiter
			startSlotWaiter = func(slotWaiterSpec) (string, <-chan struct{}) { return slotWaiterAlreadyWaiting, nil }
			t.Cleanup(func() { startSlotWaiter = saved })
			r.driveMaxWallclock = 5 * time.Second

			_, out, err := r.driveRun(context.Background(), nil, DriveRunInput{RunID: f.runID.String(), WorkingDir: t.TempDir(), GitHubRepo: "x/y"})
			if err != nil {
				t.Fatalf("driveRun: %v", err)
			}
			if out.StoppedReason != stoppedAwaitingConcurrencySlot {
				t.Fatalf("stopped_reason = %q, want awaiting_concurrency_slot; warnings=%v", out.StoppedReason, out.Warnings)
			}
			joined := strings.Join(out.Warnings, "\n")
			if got := strings.Contains(joined, "implement: capacity_warning: "+capacityWarningWant); got != withWarning {
				t.Errorf("warnings carry the stage-prefixed capacity_warning = %v, want %v: %q", got, withWarning, out.Warnings)
			}
			if !withWarning && strings.Contains(joined, "capacity_warning") {
				t.Errorf("warning-free answer added a capacity_warning line: %q", out.Warnings)
			}
		})
	}
}

func checkDriveInspection(t *testing.T, out DriveRunOutput, id uuid.UUID) {
	t.Helper()
	na := out.NextActions
	if na == nil || len(na.Actions) == 0 || na.Actions[0].Action != "fishhawk_get_run_status" || len(na.Actions[0].Params) != 1 || na.Actions[0].Params["run_id"] != id.String() {
		t.Fatalf("want status with run_id alone, got %+v", na)
	}
}

func (c *detachedSpecCase) drive(ctx context.Context, r *runResolver, noBinary bool) (DriveRunOutput, error) {
	if !noBinary {
		r.driveSpawn = c.rec.spawn
	}
	r.driveMaxWallclock = timescale.D(3 * time.Second)
	r.drivePollInterval = time.Millisecond
	_, out, err := r.driveRun(ctx, nil, DriveRunInput{RunID: c.in.RunID, WorkingDir: c.in.WorkingDir, GitHubRepo: c.in.GitHubRepo, BaseBranch: c.in.BaseBranch})
	return out, err
}

func TestDriveRun_MissingRunner(t *testing.T) {
	for _, stage := range []Stage{stg(drivePlanID, "plan", "awaiting_approval", 0), stg(driveImplID, "implement", "awaiting_host_dispatch", 1)} {
		t.Run(stage.Type, func(t *testing.T) {
			f := newDriveFake("running", []Stage{stage})
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
				f.setState("plan", "succeeded")
				f.runState = "succeeded"
				return AutoDriveOutcome{Acted: true, Action: "approve"}
			})
			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			defer srv.Close()
			r.driveSpawn = nil
			r.driveMaxWallclock = timescale.D(2 * time.Second)
			argv := captureArgv(t)
			oldExe, oldLook := runStageExecutable, runStageLookPath
			defer func() { runStageExecutable, runStageLookPath = oldExe, oldLook }()
			runStageExecutable = func() (string, error) { return "", os.ErrNotExist }
			runStageLookPath = func(string) (string, error) { return "", os.ErrNotExist }
			_, _, err := r.driveRun(t.Context(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			f.mu.Lock()
			defer f.mu.Unlock()
			if err == nil || !strings.Contains(err.Error(), "fishhawk-runner not on PATH") || f.gateCalls != 0 ||
				len(f.recordedActs) != 0 || f.hostDispatchCalledN != 0 || len(*argv) != 0 || f.stages[0].State != stage.State {
				t.Fatalf("err=%v gates=%d acts=%d markers=%d argv=%v state=%s", err, f.gateCalls, len(f.recordedActs), f.hostDispatchCalledN, *argv, f.stages[0].State)
			}
		})
	}
}

func TestDriveRun_MissingRunnerAcceptance(t *testing.T) {
	const missing = "fishhawk-runner not on PATH"
	for _, name := range []string{"round_hold", "dispatched", "settle_then_gate", "settle_then_launch"} {
		t.Run(name, func(t *testing.T) {
			f := driveFeatureChangeAcceptanceFake(nil, true)
			f.stages = f.stages[:3] // No pending review to keep the settled run polling.
			reads := 0
			var readAfterSettlement bool
			f.setOnStages(func(f *driveFakeBackend) {
				reads++
				readAfterSettlement = f.stateOf("acceptance") == "succeeded"
				if readAfterSettlement && name == "settle_then_launch" {
					f.setState("implement", "awaiting_host_dispatch")
				}
			})
			f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome {
				return AutoDriveOutcome{DecisionRequired: true, DecisionState: "merge"}
			})
			switch name {
			case "round_hold":
				f.seedImplementReviewStarted(2)
			case "dispatched":
				f.stages[2].State = "dispatched"
				f.stages[2].UpdatedAt = time.Now()
			default:
				f.admissionShortCircuit = true
			}

			r, srv := newDriveResolver(t, f, &spawnRecorder{})
			defer srv.Close()
			r.driveSpawn = nil
			r.driveMaxWallclock = timescale.D(250 * time.Millisecond)
			r.drivePollInterval = 10 * time.Millisecond
			calls := captureAllArgv(t)
			withFakeExecutable(t, t.TempDir(), false)
			withFakeRunnerMissing(t)
			_, out, err := r.driveRun(t.Context(), nil, DriveRunInput{RunID: f.runID.String(), GitHubRepo: "x/y"})
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.gateCalls != 0 || len(f.recordedActs) != 0 || f.hostDispatchCalledN != 0 || len(*calls) != 0 {
				t.Errorf("gates=%d acts=%d markers=%d launches=%d", f.gateCalls, len(f.recordedActs), f.hostDispatchCalledN, len(*calls))
			}
			if f.admissionShortCircuit {
				if f.admissionCalledN != 1 || !readAfterSettlement || len(out.StepsTaken) != 1 ||
					out.StepsTaken[0].Stage != "acceptance" || err == nil || !strings.Contains(err.Error(), missing) {
					t.Fatalf("expected retained lookup error after settlement (drive_run.go tool text and README.md admission): admissions=%d out=%+v err=%v", f.admissionCalledN, out, err)
				}
				return
			}
			warnings := strings.Join(out.Warnings, " ")
			if err != nil || reads < 2 || f.admissionCalledN != 0 || out.StoppedReason != stoppedTimeout ||
				!strings.Contains(warnings, missing) || name == "round_hold" && !strings.Contains(warnings, hdRefuseImplementReviewInFlight) {
				t.Fatalf("expected polling and missing runner warning (drive_run.go tool text and README.md admission): reads=%d admissions=%d out=%+v err=%v", reads, f.admissionCalledN, out, err)
			}
		})
	}
}

func TestDriveRun_UnboundStdioDecision(t *testing.T) {
	f := newDriveFake("running", []Stage{stg(drivePlanID, "plan", "awaiting_approval", 0)})
	f.setOnGate(func(*driveFakeBackend) AutoDriveOutcome {
		return AutoDriveOutcome{DecisionRequired: true, DecisionState: "plan_awaiting_approval"}
	})
	r, srv := newDriveResolver(t, f, &spawnRecorder{})
	defer srv.Close()
	dir := t.TempDir()
	r.getwd = func() (string, error) { return dir, nil }
	_, out, err := r.driveRun(t.Context(), nil, DriveRunInput{RunID: f.runID.String()})
	if err != nil || out.ResolvedWorkingDir != dir || out.NextActions == nil || len(out.NextActions.Actions) == 0 ||
		out.NextActions.Actions[0].Params["working_dir"] != dir || f.hostDispatchCalledN != 0 {
		t.Fatalf("stdio decision lost cwd %q: %+v err=%v", dir, out, err)
	}
}

func TestDriveRun_SpecProvisionDecisionReplay(t *testing.T) {
	t.Setenv(specProvisionersEnv, "1")
	dir := specProvisionCheckout(t, "x/y")
	t.Chdir(dir)
	for _, name := range []string{"implicit", "explicit", "audit_failure"} {
		t.Run(name, func(t *testing.T) {
			f := driveFeatureChangeAcceptanceFake(nil, true)
			f.setState("implement", "awaiting_approval")
			f.stages[2].AcceptanceProvisionEntitlement = "enabled"
			f.admissionNeedsTarget = true
			host, _ := countingHealthz(t, probeExpectedSHA)
			f.admissionTargetHosts = []string{host}
			f.admissionExpectedHeadSHA = probeExpectedSHA
			driveSettleAcceptanceOnSpawn(f)
			f.setOnGate(func(f *driveFakeBackend) AutoDriveOutcome {
				f.setState("implement", "succeeded") // Acceptance is due on the next pass.
				if name == "audit_failure" {
					f.auditErrCategory = CategoryRunAutoDriven
					return AutoDriveOutcome{Acted: true, Action: "approve"}
				}
				return AutoDriveOutcome{DecisionRequired: true, DecisionState: "implement_awaiting_approval"}
			})
			rec := &spawnRecorder{}
			r, srv := newDriveResolver(t, f, rec)
			defer srv.Close()
			r.driveMaxWallclock = timescale.D(2 * time.Second)
			in := DriveRunInput{RunID: f.runID.String()}
			if name == "explicit" {
				in.WorkingDir = dir
			}
			_, out, err := r.driveRun(t.Context(), nil, in)
			want := "decision_required:implement_awaiting_approval"
			if name == "audit_failure" {
				want = stoppedDispatchCheckFailed
			}
			if err != nil || out.StoppedReason != want || out.ResolvedWorkingDir != dir || out.NextActions == nil || len(out.NextActions.Actions) == 0 {
				t.Fatalf("expected ordinary stop: %+v err=%v", out, err)
			}
			for _, action := range out.NextActions.Actions {
				if got, ok := action.Params["working_dir"]; ok != (name == "explicit") || got != in.WorkingDir {
					t.Errorf("suggested directory lost provenance (README.md acceptance dispatch): %+v", action)
				}
			}
			if name == "audit_failure" {
				return
			}
			var replay DriveRunInput
			if err := json.Unmarshal(mustMarshal(t, out.NextActions.Actions[0].Params), &replay); err != nil {
				t.Fatal(err)
			}
			_, out, err = r.driveRun(t.Context(), nil, replay)
			if err != nil || f.admissionCalledN != 1 {
				t.Fatalf("replay failed to reach acceptance: %+v err=%v", out, err)
			}
			if name == "explicit" {
				if out.StoppedReason != stoppedMerged || len(f.recordedActs) != 1 || f.hostDispatchCalledN != 1 ||
					len(rec.list()) != 1 || !argvHasPair(rec.argvFor("acceptance"), "--working-dir", dir) {
					t.Errorf("explicit checkout lost on replay: %+v launches=%v", out, rec.list())
				}
			} else if out.StoppedReason != stoppedAcceptanceNeedsTarget || len(out.StepsTaken) != 1 ||
				!strings.Contains(out.StepsTaken[0].Note, "acceptance_provisioner_checkout_mismatch") ||
				len(f.recordedActs) != 0 || f.hostDispatchCalledN != 0 || len(rec.list()) != 0 {
				t.Errorf("replay promoted cwd: stop=%s acts=%d markers=%d launches=%v", out.StoppedReason, len(f.recordedActs), f.hostDispatchCalledN, rec.list())
			}
		})
	}
}

func TestDriveRun_SpecProvisionQueuedResume(t *testing.T) {
	t.Setenv(specProvisionersEnv, "1")
	dir := specProvisionCheckout(t, specDispatchRepo)
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	c := newDetachedSpecCase(t)
	id := uuid.MustParse(c.in.RunID)
	run := c.fb.getRunByID[id]
	run.WorkingDir, run.DefaultBranch = link, "main"
	c.fb.getRunByID[id] = run
	_, r := newQueuedMarkerResolver(t, c.srv)
	waiters := captureSlotWaiterStarts(t)
	out, err := c.drive(t.Context(), r, false)
	if err != nil || out.StoppedReason != stoppedAwaitingConcurrencySlot || len(*waiters) != 1 ||
		out.NextActions == nil || len(out.NextActions.Actions) != 2 {
		t.Fatalf("queue: %+v err=%v", out, err)
	}
	prepared, err := (*waiters)[0].prepare(nil)
	if err != nil || !argvHasPair(prepared.argv, "--working-dir", dir) {
		t.Fatalf("queued runner lost checked path %q: %v err=%v", dir, prepared.argv, err)
	}
	resume := out.NextActions.Actions[1]
	if out.ResolvedWorkingDir != link || resume.Action != "fishhawk_drive_run" || resume.Params["working_dir"] != link {
		t.Errorf("lost binding %q: dir=%q resume=%+v", link, out.ResolvedWorkingDir, resume)
	}
	c.fb.mu.Lock()
	c.fb.stagesByRun[id][1].State = "succeeded"
	c.fb.mu.Unlock()
	_, replay, err := r.driveRun(t.Context(), nil, DriveRunInput{RunID: resume.Params["run_id"], WorkingDir: resume.Params["working_dir"]})
	if err != nil || replay.StoppedReason != stoppedMerged || replay.ResolvedWorkingDir != link {
		t.Fatalf("replay: %+v err=%v", replay, err)
	}
}

func TestDriveRun_SpecProvision(t *testing.T) {
	detachedSpecChecks(t, true)
}

func checkDriveSpecResult(t *testing.T, out DriveRunOutput, code string, settle bool, dir string, omitted bool) {
	t.Helper()
	if len(out.StepsTaken) != 1 || out.StepsTaken[0].Stage != "acceptance" || out.StepsTaken[0].Kind != "dispatch" {
		t.Errorf("expected one acceptance step, got %+v", out)
		return
	}
	note := out.StepsTaken[0].Note
	if code == "" {
		if out.StoppedReason != stoppedMerged || settle && !strings.Contains(note, "No runner spawned, no act recorded") || !settle && out.ResolvedWorkingDir != dir {
			t.Errorf("settle=%t, drive=%+v", settle, out)
		}
		return
	}
	na := out.NextActions
	if out.StoppedReason != "acceptance_needs_target" || na == nil || na.State != out.StoppedReason || len(na.Actions) == 0 {
		t.Errorf("want acceptance_needs_target (%s), got %+v", code, out)
		return
	}
	dispatch := na.Actions[len(na.Actions)-1]
	if dispatch.Action != "fishhawk_dispatch_stage" || dispatch.Params["stage"] != "acceptance" || omitted && (dispatch.Params["working_dir"] != "" || out.ResolvedWorkingDir != "") {
		t.Errorf("wrong dispatch %+v dir=%q", dispatch, out.ResolvedWorkingDir)
	}
	if !strings.Contains(strings.Join(out.Warnings, " "), note) {
		t.Errorf("missing warning for %q", note)
	}
	texts := []string{note}
	for _, action := range na.Actions {
		texts = append(texts, action.Precondition, action.Reason)
	}
	for _, text := range texts {
		assertSpecProvisionSetup(t, text, specDispatchRepo)
		if !strings.Contains(text, code+":") || strings.Contains(text, "CANARY") || strings.Contains(text, "_CMD") || strings.Contains(text, "target.provisioner") {
			t.Errorf("wrong repair for %s: %s", code, text)
		}
	}
	if code == "spec_provisioner_capability_missing" || code == "acceptance_provisioner_not_enabled" {
		if len(na.Actions) != 2 || na.Actions[0].Action != "run_preview" || na.Actions[0].Params["provisioner_source"] != "spec_argv" {
			t.Errorf("missing preview before dispatch: %+v", na)
		}
	} else if len(na.Actions) != 1 {
		t.Errorf("preview despite both consents: %+v", na)
	}
}

func TestDriveRun_SpecProvisionQueuedPrepare(t *testing.T) {
	detachedSpecQueuedChecks(t, true)
}

func TestDriveRun_SpecProvisionSafeDetail(t *testing.T) {
	detachedSpecSafeDetail(t, true)
}

func TestDriveRun_SpecProvisionHeldDeadline(t *testing.T) {
	t.Setenv(specProvisionersEnv, "1")
	c := newDetachedSpecCase(t)
	id := uuid.MustParse(c.in.RunID)
	at := time.Now()
	stages := c.fb.stagesByRun[id]
	stages[0].DispatchedAt, stages[0].ReviewAgentsConfigured = &at, driveIntPtr(1)
	r := newResolver(c.srv, nil)
	r.driveSpawn = c.rec.spawn
	r.driveMaxWallclock = timescale.D(250 * time.Millisecond)
	r.drivePollInterval = 20 * time.Millisecond
	_, out, err := r.driveRun(t.Context(), nil, DriveRunInput{RunID: c.in.RunID, BaseBranch: "main"})
	na := out.NextActions
	if err != nil || out.StoppedReason != stoppedTimeout || na == nil || strings.Join(actionNames(na), ",") != "fishhawk_get_run_status,run_preview,fishhawk_dispatch_stage" {
		t.Fatalf("deadline lost held dispatch advice: %+v actions=%+v err=%v", out, na, err)
	}
	if na.Actions[1].Params["runner_supply"] != "unknown" || na.Actions[1].Params["acceptance_provision_entitlement"] != "enabled" ||
		len(c.fb.admissionCalledByID) != 0 || len(c.rec.snapshot()) != 0 || c.acts.Load() != 0 {
		t.Errorf("unexpected launcher inference or effects: %+v", na)
	}
	assertSpecProvisionSetup(t, na.Actions[2].Reason, specDispatchRepo)
}

func TestDriveRun_SpecProvisionAfterOrdinary(t *testing.T) {
	dir := specProvisionCheckout(t, specDispatchRepo)
	t.Chdir(dir)
	old := runStageGitRemoteOriginURL
	t.Cleanup(func() { runStageGitRemoteOriginURL = old })
	for _, name := range []string{"implicit", "explicit", "settled", "origin_refusal", "origin_settled"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(specProvisionersEnv, "1")
			c := newDetachedSpecCase(t)
			id := uuid.MustParse(c.in.RunID)
			stages := c.fb.stagesByRun[id]
			stages[0].State = "awaiting_host_dispatch"
			in := DriveRunInput{RunID: c.in.RunID, BaseBranch: "main"}
			if name == "explicit" {
				in.WorkingDir = dir
			}
			if name == "settled" || name == "origin_settled" {
				c.fb.admissionShortCircuit = true
			}
			r := newResolver(c.srv, nil)
			r.driveMaxWallclock = timescale.D(3 * time.Second)
			r.drivePollInterval = time.Millisecond
			detect := 0
			badOrigin := strings.HasPrefix(name, "origin_")
			runStageGitRemoteOriginURL = func(string) (string, error) {
				detect++
				if badOrigin {
					return "https://origin-canary.invalid/owner-canary/repo-canary.git", nil
				}
				return "https://github.com/Other/Auto.git", nil
			}
			r.driveSpawn = func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error) {
				c.fb.mu.Lock()
				defer c.fb.mu.Unlock()
				if stageID == stages[0].ID {
					stages[0].State = "succeeded"
				}
				return c.rec.spawn(binary, argv, env, runID, stageID, report, probe)
			}
			_, out, err := r.driveRun(t.Context(), nil, in)
			calls := c.rec.snapshot()
			if err != nil || len(calls) < 1 || detect != 1 || (!badOrigin && !argvHasPair(calls[0].argv, "--github-repo", "Other/Auto")) || !argvHasPair(calls[0].argv, "--working-dir", dir) ||
				c.fb.admissionCalledByID[uuid.MustParse(c.in.StageID)] != 1 {
				t.Fatalf("ordinary launch count=%d detects=%d drive=%+v err=%v", len(calls), detect, out, err)
			}
			switch name {
			case "origin_refusal":
				if out.StoppedReason != stoppedAcceptanceNeedsTarget || len(calls) != 1 {
					t.Fatalf("expected spec refusal: %+v", out)
				}
				hdoContainsNone(t, "drive result", string(mustMarshal(t, out)), "origin-canary", "owner-canary", "repo-canary", "origin auto-detect")
			case "origin_settled":
				if out.StoppedReason != stoppedMerged || !strings.Contains(strings.Join(out.Warnings, " "), "origin auto-detect failed") {
					t.Errorf("ordinary warning lost on settlement: %+v", out)
				}
			case "implicit":
				if len(calls) != 1 || len(out.StepsTaken) != 2 || out.StoppedReason != "acceptance_needs_target" || out.ResolvedWorkingDir != "" || strings.Contains(string(mustMarshal(t, out)), dir) ||
					!strings.Contains(out.StepsTaken[1].Note, "acceptance_provisioner_checkout_mismatch") {
					t.Errorf("promoted cwd: %+v", out)
				}
			case "explicit":
				if len(calls) != 2 || !argvHasPair(calls[1].argv, "--github-repo", specDispatchRepo) || !argvHasPair(calls[1].argv, "--working-dir", dir) {
					t.Error("spec dispatch inherited ordinary repository detection")
				}
			case "settled":
				if len(calls) != 1 || out.ResolvedWorkingDir != "" || out.StoppedReason != stoppedMerged || stages[1].State != "succeeded" {
					t.Errorf("failed to settle: %+v", out)
				}
			}
		})
	}
}
