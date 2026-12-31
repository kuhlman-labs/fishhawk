package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// markerAnswer is one scripted host-dispatch marker answer.
type markerAnswer struct {
	res *HostDispatchResult
	err error
}

// seqMarker is the in-file sequenced fake of slotMarker:
// HostDispatchStageWithNonce consumes answers in order (the last one
// repeats), and every call is recorded under mu (the waiter runs on its own
// goroutine).
type seqMarker struct {
	mu        sync.Mutex
	answers   []markerAnswer
	calls     int
	nonces    []string // the nonce each marker call carried
	reports   []string // expected_state|category|reason per ReportStageFailureFrom
	reportErr error
	// stageWait / stageWaitErr answer GetRunStageWait (the lost-response read).
	stageWait      *RunStageWait
	stageWaitErr   error
	stageWaitCalls int
	// block, when non-nil, makes HostDispatchStage wait on it and then answer
	// a transport error if its ctx is done (the cap-vs-in-flight pin).
	block <-chan struct{}
}

func (m *seqMarker) HostDispatchStageWithNonce(ctx context.Context, _, _ uuid.UUID, nonce string) (*HostDispatchResult, error) {
	if m.block != nil {
		<-m.block
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.calls
	m.calls++
	m.nonces = append(m.nonces, nonce)
	if i >= len(m.answers) {
		i = len(m.answers) - 1
	}
	a := m.answers[i]
	return a.res, a.err
}

func (m *seqMarker) ReportStageFailureFrom(_ context.Context, _, _ uuid.UUID, expectedState string, _ int, category, reason, _ string, _ int) (*ReapFailureResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reports = append(m.reports, expectedState+"|"+category+"|"+reason)
	if m.reportErr != nil {
		return nil, m.reportErr
	}
	return &ReapFailureResult{Transitioned: true, StageState: "failed"}, nil
}

func (m *seqMarker) GetRunStageWait(_ context.Context, _, _ uuid.UUID, _ int) (*RunStageWait, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stageWaitCalls++
	return m.stageWait, m.stageWaitErr
}

func (m *seqMarker) snapshot() (calls int, reports []string, stageWaitCalls int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls, append([]string(nil), m.reports...), m.stageWaitCalls
}

// slotSpawnRecorder records waiter spawns (the "fake runners").
type slotSpawnRecorder struct {
	mu       sync.Mutex
	binaries []string
	stages   []string
	argvs    [][]string // argvs[i] pairs with stages[i] (#4758)
	err      error
	errFor   map[string]bool // stage ids whose spawn fails
}

func (s *slotSpawnRecorder) spawn(binary string, argv, _ []string, _, stageID string, _ detachedFailureReporter, _ detachedStageStateProbe) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.errFor[stageID] {
		return "", errors.New("spawn boom")
	}
	s.binaries = append(s.binaries, binary)
	s.stages = append(s.stages, stageID)
	s.argvs = append(s.argvs, append([]string(nil), argv...))
	return "/dev/null", nil
}

// spawnedArgvs returns a copy of every recorded spawn's argv.
func (s *slotSpawnRecorder) spawnedArgvs() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.argvs...)
}

func (s *slotSpawnRecorder) spawned() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.stages...)
}

func queuedAnswer(enq time.Time) markerAnswer {
	return queuedAnswerContended(enq, false)
}

func queuedAnswerContended(enq time.Time, contended bool) markerAnswer {
	return markerAnswer{err: newConcurrencySlotQueuedError(&apiError{
		StatusCode: 409, Code: concurrencySlotQueuedCode,
		Details: map[string]any{
			"group": "local-implement:h1", "limit": 1, "position": 1,
			"holders": []any{}, "enqueued_at": enq.Format(time.RFC3339Nano),
			"contended": contended,
		},
	})}
}

var (
	admittedAnswer   = markerAnswer{res: &HostDispatchResult{Transitioned: true, StageState: "dispatched"}}
	otherWinsAnswer  = markerAnswer{res: &HostDispatchResult{Transitioned: false, StageState: "dispatched"}}
	transportAnswer  = markerAnswer{err: errors.New("dial tcp 127.0.0.1:8080: connect: connection refused")}
	unavailableAnswr = markerAnswer{err: &apiError{StatusCode: 503, Code: "internal_error"}}
	notAdmissibleAns = markerAnswer{err: &apiError{StatusCode: 409, Code: "dispatch_not_admissible"}}
)

// testSlotNonce is the admission nonce testSlotSpec gives its waiter.
const testSlotNonce = "nonce-own"

// testSlotSpec builds a fast waiter spec over m and rec.
func testSlotSpec(m *seqMarker, rec *slotSpawnRecorder) slotWaiterSpec {
	return slotWaiterSpec{
		runID:   uuid.New(),
		stageID: uuid.New(),
		nonce:   testSlotNonce,
		marker:  m,
		prepare: func(*HostDispatchResult) (slotSpawnInputs, error) { return slotSpawnInputs{binary: "/bin/runner"}, nil },
		spawn:   rec.spawn,
		cap:     time.Minute,
		poll:    time.Millisecond,
		logf:    func(string, ...any) {},
	}
}

// waitDone fails the test if done does not close within a bounded wait.
func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timescale.D(10 * time.Second)):
		t.Fatal("slot waiter did not exit")
	}
}

func TestSlotWaiter_SpawnsOnceOnAdmit(t *testing.T) {
	enq := time.Now()
	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq), queuedAnswer(enq), admittedAnswer}}
	rec := &slotSpawnRecorder{}
	status, done := slotWaiters.start(testSlotSpec(m, rec))
	if status != slotWaiterStarted {
		t.Fatalf("status = %q, want started", status)
	}
	waitDone(t, done)
	if got := rec.spawned(); len(got) != 1 {
		t.Fatalf("spawns = %v, want exactly one on admission", got)
	}
	if calls, reports, _ := m.snapshot(); calls != 3 || len(reports) != 0 {
		t.Fatalf("marker calls = %d (want 3), reports = %v (want none)", calls, reports)
	}
}

func TestSlotWaiter_NoSpawnWhenAnotherSessionWins(t *testing.T) {
	enq := time.Now()
	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq), otherWinsAnswer}}
	rec := &slotSpawnRecorder{}
	_, done := slotWaiters.start(testSlotSpec(m, rec))
	waitDone(t, done)
	if got := rec.spawned(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none: transitioned:false means another session admitted the stage", got)
	}
	if _, _, reads := m.snapshot(); reads != 0 {
		t.Fatalf("stage reads = %d, want 0: with no lost response there is nothing to disambiguate", reads)
	}
}

func TestSlotWaiter_RetriesTransient(t *testing.T) {
	for name, transient := range map[string]markerAnswer{"5xx": unavailableAnswr, "transport": transportAnswer, "500": {err: &apiError{StatusCode: 500, Code: "internal_error"}},
		"implement reopened": {err: &apiError{StatusCode: 409, Code: "dispatch_not_admissible", Details: map[string]any{"reason": "implement_not_finished"}}}} {
		t.Run(name, func(t *testing.T) {
			m := &seqMarker{answers: []markerAnswer{transient, transient, admittedAnswer}}
			rec := &slotSpawnRecorder{}
			_, done := slotWaiters.start(testSlotSpec(m, rec))
			waitDone(t, done)
			if got := rec.spawned(); len(got) != 1 {
				t.Fatalf("spawns = %v, want one after the transient failures", got)
			}
			if calls, _, _ := m.snapshot(); calls != 3 {
				t.Fatalf("marker calls = %d, want 3", calls)
			}
		})
	}
}

func TestSlotWaiter_StopsOnTerminal4xx(t *testing.T) {
	m := &seqMarker{answers: []markerAnswer{notAdmissibleAns, admittedAnswer}}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	_, done := slotWaiters.start(spec)
	waitDone(t, done)
	if calls, _, _ := m.snapshot(); calls != 1 {
		t.Fatalf("marker calls = %d, want 1 (a terminal 4xx stops the waiter)", calls)
	}
	if got := rec.spawned(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none", got)
	}
	// The registry entry was cleared: the same stage can start again.
	m2 := &seqMarker{answers: []markerAnswer{admittedAnswer}}
	spec.marker = m2
	status, done2 := slotWaiters.start(spec)
	if status != slotWaiterStarted {
		t.Fatalf("restart status = %q, want started (registry cleared on exit)", status)
	}
	waitDone(t, done2)
}

// TestSlotWaiter_LostResponse pins approval condition 3: a transport error
// followed by 200 transitioned:false is resolved from the stage's holding
// block, by the admission nonce the server recorded — never by the host label,
// which two sessions on one host share.
func TestSlotWaiter_LostResponse(t *testing.T) {
	enq := time.Now().UTC()
	holding := func(nonce, state string) *RunStageWait {
		return &RunStageWait{State: state, Concurrency: &StageConcurrency{
			Status: concurrencyStatusHolding, Host: "h1", HeldDispatchedAt: &enq, AdmissionNonce: nonce,
		}}
	}
	cases := []struct {
		name      string
		stageWait *RunStageWait
		readErr   error
		wantSpawn int
	}{
		{"own admission spawns once", holding(testSlotNonce, "dispatched"), nil, 1},
		{"another session on the SAME host spawns nothing", holding("nonce-other-session", "dispatched"), nil, 0},
		{"a direct dispatch_stage admission (no nonce) spawns nothing", holding("", "dispatched"), nil, 0},
		{"a running stage already has a runner", holding(testSlotNonce, "running"), nil, 0},
		{"no holding block spawns nothing", &RunStageWait{State: "dispatched"}, nil, 0},
		{"a stage read error spawns nothing", nil, errors.New("read boom"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &seqMarker{
				answers:      []markerAnswer{queuedAnswer(enq), transportAnswer, otherWinsAnswer},
				stageWait:    tc.stageWait,
				stageWaitErr: tc.readErr,
			}
			rec := &slotSpawnRecorder{}
			_, done := slotWaiters.start(testSlotSpec(m, rec))
			waitDone(t, done)
			if got := rec.spawned(); len(got) != tc.wantSpawn {
				t.Fatalf("spawns = %v, want %d", got, tc.wantSpawn)
			}
			if _, _, reads := m.snapshot(); reads != 1 {
				t.Fatalf("stage reads = %d, want 1 (the lost-response disambiguation)", reads)
			}
		})
	}

	failure := markerAnswer{err: &apiError{StatusCode: 500, Code: "internal_error"}}
	for _, tc := range []struct {
		name    string
		answers []markerAnswer
		want    int
	}{
		{"500 then false", []markerAnswer{failure, otherWinsAnswer}, 0},
		{"loss then 500 then false", []markerAnswer{transportAnswer, failure, otherWinsAnswer}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &seqMarker{answers: tc.answers, stageWait: holding(testSlotNonce, "dispatched")}
			rec := &slotSpawnRecorder{}
			spec := testSlotSpec(m, rec)
			var log string
			spec.logf = func(f string, a ...any) { log = fmt.Sprintf(f, a...) }
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Second))
			defer cancel()
			runSlotWaiter(ctx, spec)
			calls, reports, reads := m.snapshot()
			if calls != len(tc.answers) || len(reports) != 0 || reads != tc.want || len(rec.spawned()) != tc.want {
				t.Fatalf("calls=%d reports=%v reads=%d spawns=%v", calls, reports, reads, rec.spawned())
			}
			if tc.want == 0 {
				checkDispatchText(t, log, "ownership unconfirmed", "slot", "fishhawk_get_run_status")
			}
		})
	}

	// A waiter with no nonce never claims a lost admission, not even one
	// whose recorded nonce is also empty (a direct dispatch's).
	t.Run("an empty nonce never claims", func(t *testing.T) {
		m := &seqMarker{
			answers:   []markerAnswer{transportAnswer, otherWinsAnswer},
			stageWait: holding("", "dispatched"),
		}
		rec := &slotSpawnRecorder{}
		spec := testSlotSpec(m, rec)
		spec.nonce = ""
		_, done := slotWaiters.start(spec)
		waitDone(t, done)
		if got := rec.spawned(); len(got) != 0 {
			t.Fatalf("spawns = %v, want none", got)
		}
	})

	// A definitive queued answer after the lost request clears it: a later
	// transitioned:false is another session's, even with an own-looking block.
	t.Run("queued after the loss clears it", func(t *testing.T) {
		m := &seqMarker{
			answers:   []markerAnswer{transportAnswer, queuedAnswer(enq), otherWinsAnswer},
			stageWait: holding(testSlotNonce, "dispatched"),
		}
		rec := &slotSpawnRecorder{}
		_, done := slotWaiters.start(testSlotSpec(m, rec))
		waitDone(t, done)
		if _, _, reads := m.snapshot(); reads != 0 {
			t.Errorf("queue did not clear lost evidence: reads=%d", reads)
		}
		if got := rec.spawned(); len(got) != 0 {
			t.Fatalf("spawns = %v, want none", got)
		}
	})
}

// TestSlotWaiter_SendsItsNonceOnEveryPoll: the nonce rides every marker POST,
// so whichever poll is admitted records it.
func TestSlotWaiter_SendsItsNonceOnEveryPoll(t *testing.T) {
	enq := time.Now()
	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq), transportAnswer, admittedAnswer}}
	rec := &slotSpawnRecorder{}
	_, done := slotWaiters.start(testSlotSpec(m, rec))
	waitDone(t, done)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.nonces) != 3 {
		t.Fatalf("marker calls = %d, want 3", len(m.nonces))
	}
	for i, n := range m.nonces {
		if n != testSlotNonce {
			t.Fatalf("poll %d carried nonce %q, want %q", i, n, testSlotNonce)
		}
	}
}

func TestNewAdmissionNonce(t *testing.T) {
	a, b := newAdmissionNonce(), newAdmissionNonce()
	if a == b || len(a) != 36 {
		t.Fatalf("nonces %q, %q; want two distinct UUIDs", a, b)
	}
}

// TestJitteredPoll pins the ±20% bounds of one poll wait.
func TestJitteredPoll(t *testing.T) {
	base := 5 * time.Second
	if got := jitteredPoll(base, 0); got != 4*time.Second {
		t.Fatalf("jitteredPoll(r=0) = %v, want 4s (-20%%)", got)
	}
	if got := jitteredPoll(base, 0.5); got != base {
		t.Fatalf("jitteredPoll(r=0.5) = %v, want 5s", got)
	}
	if got := jitteredPoll(base, 0.999999); got < 5999*time.Millisecond || got >= 6*time.Second {
		t.Fatalf("jitteredPoll(r→1) = %v, want just under 6s (+20%%)", got)
	}
	for i := 0; i < 100; i++ {
		if got := randomJitteredPoll(base); got < 4*time.Second || got >= 6*time.Second {
			t.Fatalf("randomJitteredPoll = %v, want within [4s, 6s)", got)
		}
	}
}

// seqJitter answers its waits in order, repeating the last.
func seqJitter(waits ...time.Duration) func(time.Duration) time.Duration {
	var mu sync.Mutex
	i := 0
	return func(time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		w := waits[min(i, len(waits)-1)]
		i++
		return w
	}
}

// TestSlotWaiter_ContendedAnswerRetriesOnceAtOnce: a contended queued answer
// is retried immediately, once; every other wait is a full jittered poll
// (here an hour, far past the cap, so only an immediate retry can poll again).
func TestSlotWaiter_ContendedAnswerRetriesOnceAtOnce(t *testing.T) {
	enq := time.Now()
	cases := []struct {
		name          string
		contendedSpec bool
		answers       []markerAnswer
		jitter        []time.Duration
		wantCalls     int
		wantSpawn     int
	}{
		{"a contended answer is retried at once", false,
			[]markerAnswer{queuedAnswerContended(enq, true), admittedAnswer}, []time.Duration{time.Millisecond, time.Hour}, 2, 1},
		{"the immediate retry is not retried again", false,
			[]markerAnswer{queuedAnswerContended(enq, true), queuedAnswerContended(enq, true), admittedAnswer}, []time.Duration{time.Millisecond, time.Hour}, 2, 0},
		{"an uncontended answer waits a full poll", false,
			[]markerAnswer{queuedAnswer(enq), admittedAnswer}, []time.Duration{time.Millisecond, time.Hour}, 1, 0},
		{"the dispatch call's contended answer makes the first poll immediate", true,
			[]markerAnswer{admittedAnswer}, []time.Duration{time.Hour}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &seqMarker{answers: tc.answers}
			rec := &slotSpawnRecorder{}
			spec := testSlotSpec(m, rec)
			spec.contended = tc.contendedSpec
			spec.jitter = seqJitter(tc.jitter...)
			spec.cap = timescale.D(300 * time.Millisecond)
			_, done := slotWaiters.start(spec)
			waitDone(t, done)
			if calls, _, _ := m.snapshot(); calls != tc.wantCalls {
				t.Fatalf("marker calls = %d, want %d", calls, tc.wantCalls)
			}
			if got := rec.spawned(); len(got) != tc.wantSpawn {
				t.Fatalf("spawns = %v, want %d", got, tc.wantSpawn)
			}
		})
	}
}

func TestSlotWaiter_RebuildsSpawnInputsAtAdmission(t *testing.T) {
	enq := time.Now()
	gate := make(chan struct{})
	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq), queuedAnswer(enq), admittedAnswer}}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	var mu sync.Mutex
	binary := "/old/fishhawk-runner"
	prepared := 0
	spec.prepare = func(*HostDispatchResult) (slotSpawnInputs, error) {
		mu.Lock()
		defer mu.Unlock()
		prepared++
		return slotSpawnInputs{binary: binary}, nil
	}
	// Hold the waiter before its first poll until the binary changed.
	inner := spec.marker
	spec.marker = gatedMarker{slotMarker: inner, gate: gate}
	_, done := slotWaiters.start(spec)
	mu.Lock()
	binary = "/new/fishhawk-runner"
	if prepared != 0 {
		t.Errorf("prepare ran %d times while queued, want 0", prepared)
	}
	mu.Unlock()
	close(gate)
	waitDone(t, done)
	if prepared != 1 {
		t.Fatalf("prepare ran %d times, want exactly 1 (at admission)", prepared)
	}
	if rec.binaries[0] != "/new/fishhawk-runner" {
		t.Fatalf("spawned binary = %q, want the binary current at admission", rec.binaries[0])
	}
}

// TestSlotWaiter_PrepareReceivesAdmittingResponse (#3969): prepare is handed
// the 200 marker response that ADMITTED the stage, so a fan-out child spawns
// against the admitting response's base_branch (#2363). The queue-time answer
// is a 409 with no base_branch, so only the admitting 200 can supply it: the
// transitioned:true answer, or on the own-lost-admission arm the
// transitioned:false answer that followed the lost request.
func TestSlotWaiter_PrepareReceivesAdmittingResponse(t *testing.T) {
	enq := time.Now().UTC()
	cases := []struct {
		name      string
		answers   []markerAnswer
		stageWait *RunStageWait
		wantBase  string
	}{
		{
			name:     "admitted",
			answers:  []markerAnswer{queuedAnswer(enq), {res: &HostDispatchResult{Transitioned: true, StageState: "dispatched", BaseBranch: "fan/consolidated"}}},
			wantBase: "fan/consolidated",
		},
		{
			name:    "own lost admission",
			answers: []markerAnswer{transportAnswer, {res: &HostDispatchResult{Transitioned: false, StageState: "dispatched", BaseBranch: "fan/b2"}}},
			stageWait: &RunStageWait{State: "dispatched", Concurrency: &StageConcurrency{
				Status: concurrencyStatusHolding, Host: "h1", HeldDispatchedAt: &enq, AdmissionNonce: testSlotNonce,
			}},
			wantBase: "fan/b2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &seqMarker{answers: tc.answers, stageWait: tc.stageWait}
			rec := &slotSpawnRecorder{}
			spec := testSlotSpec(m, rec)
			var mu sync.Mutex
			var got []string
			spec.prepare = func(admit *HostDispatchResult) (slotSpawnInputs, error) {
				mu.Lock()
				defer mu.Unlock()
				base := "<nil admit>"
				if admit != nil {
					base = admit.BaseBranch
				}
				got = append(got, base)
				return slotSpawnInputs{binary: "/bin/runner", argv: []string{"--base-branch", base}}, nil
			}
			_, done := slotWaiters.start(spec)
			waitDone(t, done)
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || got[0] != tc.wantBase {
				t.Fatalf("prepare saw base branches %q, want exactly [%q] (the admitting response's)", got, tc.wantBase)
			}
			if argvs := rec.spawnedArgvs(); len(argvs) != 1 || !argvHasPair(argvs[0], "--base-branch", tc.wantBase) {
				t.Fatalf("spawned argvs = %v, want one spawn against %s", argvs, tc.wantBase)
			}
		})
	}
}

// TestStartQueuedSlotWaiter_NamesTheVerb: the shared queued-dispatch helper
// (#3969) starts the waiter through the startSlotWaiter seam, projects the
// queued answer with the waiter status, and names the verb that queued the
// stage in its warning and in the waiter's cap-expiry log, so a fan-out child
// is recovered by fishhawk_run_children rather than a bare dispatch_stage.
func TestStartQueuedSlotWaiter_NamesTheVerb(t *testing.T) {
	enq := time.Now()
	q, ok := asConcurrencySlotQueued(queuedAnswerContended(enq, true).err)
	if !ok {
		t.Fatal("queuedAnswer is not a typed queued error")
	}
	savedPoll, savedCap := concurrencySlotPollInterval, concurrencyWaiterCap
	concurrencySlotPollInterval, concurrencyWaiterCap = 7*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { concurrencySlotPollInterval, concurrencyWaiterCap = savedPoll, savedCap })

	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq)}}
	rec := &slotSpawnRecorder{}
	spec := newQueuedSlotSpec(uuid.New(), uuid.New(), q, m, func(*HostDispatchResult) (slotSpawnInputs, error) {
		return slotSpawnInputs{binary: "/bin/runner"}, nil
	}, rec.spawn, nil, nil)
	if len(spec.nonce) != 36 || !spec.contended || spec.poll != 7*time.Millisecond || spec.cap != 50*time.Millisecond ||
		spec.jitter == nil || spec.logf == nil || spec.marker != m {
		t.Fatalf("spec = %+v, want a fresh nonce, the contended flag and the knobs read synchronously", spec)
	}
	var lmu sync.Mutex
	var logged []string
	spec.logf = func(f string, a ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, fmt.Sprintf(f, a...))
	}
	var started []slotWaiterSpec
	var done <-chan struct{}
	saved := startSlotWaiter
	startSlotWaiter = func(s slotWaiterSpec) (string, <-chan struct{}) {
		started = append(started, s)
		var status string
		status, done = slotWaiters.start(s)
		return status, done
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	slot, warning := startQueuedSlotWaiter(q, spec, "fishhawk_run_children")
	if len(started) != 1 || started[0].verb != "fishhawk_run_children" {
		t.Fatalf("started = %+v, want one waiter carrying the verb", started)
	}
	if slot == nil || slot.Status != concurrencyStatusAwaitingSlot || slot.Waiter != slotWaiterStarted || slot.Group != "local-implement:h1" {
		t.Fatalf("slot = %+v, want the queued projection with waiter started", slot)
	}
	for _, want := range []string{"NO runner was spawned", "DETACHED", "re-invoke fishhawk_run_children"} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning missing %q: %s", want, warning)
		}
	}
	waitDone(t, done)
	lmu.Lock()
	defer lmu.Unlock()
	if len(logged) != 1 || !strings.Contains(logged[0], "cap") || !strings.Contains(logged[0], "re-invoke fishhawk_run_children") {
		t.Fatalf("cap-expiry log = %q, want one line naming fishhawk_run_children as the recovery", logged)
	}
	for _, msg := range []string{warning, logged[0]} {
		checkDispatchText(t, msg, "fishhawk_get_run_status", "fresh eligible local park", "without competing work")
	}
	if got := rec.spawned(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none (always queued)", got)
	}
	// A spec with no verb names every host-spawn verb.
	if got := (slotWaiterSpec{}).recoveryVerb(); !strings.Contains(got, "fishhawk_run_children for a fan-out child") {
		t.Errorf("recoveryVerb() = %q, want every host-spawn verb named", got)
	}
}

// TestStartQueuedSlotWaiter_AlreadyWaitingKeepsFirstCallersInputs (#3969,
// the cross-verb dedupe residual): one per-stage registry serves every
// host-spawn verb, so a second verb queuing a stage that already has a waiter
// gets already_waiting, its warning says the FIRST caller's spawn inputs
// govern and this call's are dropped, and on admission only the first
// caller's prepare and spawn run.
func TestStartQueuedSlotWaiter_AlreadyWaitingKeepsFirstCallersInputs(t *testing.T) {
	q, ok := asConcurrencySlotQueued(queuedAnswer(time.Now()).err)
	if !ok {
		t.Fatal("queuedAnswer is not a typed queued error")
	}
	gate := make(chan struct{})
	m := &seqMarker{answers: []markerAnswer{admittedAnswer}}
	first, second := &slotSpawnRecorder{}, &slotSpawnRecorder{}
	specA := testSlotSpec(m, first)
	specA.marker = gatedMarker{slotMarker: m, gate: gate}
	specA.prepare = func(*HostDispatchResult) (slotSpawnInputs, error) {
		return slotSpawnInputs{binary: "/first/runner"}, nil
	}
	specB := specA
	specB.prepare = func(*HostDispatchResult) (slotSpawnInputs, error) {
		return slotSpawnInputs{binary: "/second/runner"}, nil
	}
	specB.spawn = second.spawn
	var done <-chan struct{}
	saved := startSlotWaiter
	startSlotWaiter = func(s slotWaiterSpec) (string, <-chan struct{}) {
		var status string
		status, done = slotWaiters.start(s)
		return status, done
	}
	t.Cleanup(func() { startSlotWaiter = saved })

	slotA, warnA := startQueuedSlotWaiter(q, specA, "fishhawk_run_stage")
	slotB, warnB := startQueuedSlotWaiter(q, specB, "fishhawk_drive_run")
	if slotA.Waiter != slotWaiterStarted || slotB.Waiter != slotWaiterAlreadyWaiting {
		t.Fatalf("waiters = %q, %q; want started, already_waiting", slotA.Waiter, slotB.Waiter)
	}
	if strings.Contains(warnA, "DROPPED") {
		t.Errorf("started warning claims dropped inputs: %s", warnA)
	}
	for _, want := range []string{"ALREADY waiting", "ITS spawn inputs govern", "push_and_open_pr", "--parallel-isolate", "fishhawk_drive_run call are DROPPED"} {
		if !strings.Contains(warnB, want) {
			t.Errorf("already_waiting warning missing %q: %s", want, warnB)
		}
	}
	close(gate)
	waitDone(t, done)
	first.mu.Lock()
	binaries := append([]string(nil), first.binaries...)
	first.mu.Unlock()
	if len(binaries) != 1 || binaries[0] != "/first/runner" {
		t.Fatalf("first caller's spawns = %v, want exactly one with its own /first/runner", binaries)
	}
	if got := second.spawned(); len(got) != 0 {
		t.Fatalf("second caller's spawns = %v, want none: its inputs are dropped", got)
	}
}

// holdSlotWaiter registers a live waiter for stageID in the process-wide
// registry, as slotWaiters.start does, with no poll goroutine. release exits
// it through the production exit path; it is idempotent and also runs at
// cleanup.
func holdSlotWaiter(t *testing.T, stageID uuid.UUID) (release func()) {
	t.Helper()
	ch := make(chan struct{})
	slotWaiters.mu.Lock()
	if _, ok := slotWaiters.active[stageID]; ok {
		slotWaiters.mu.Unlock()
		t.Fatalf("stage %s already has a live waiter", stageID)
	}
	slotWaiters.active[stageID] = ch
	slotWaiters.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { slotWaiters.exit(stageID, ch) }) }
	t.Cleanup(release)
	return release
}

// TestSlotWaiterRegistry_HeldSince (#3969): heldSince is true while a waiter
// is live and, for a window opened before it exited, after it exits; a window
// opened after the exit sees nothing.
func TestSlotWaiterRegistry_HeldSince(t *testing.T) {
	stageID := uuid.New()
	before := slotWaiters.mark()
	if slotWaiters.heldSince(stageID, before) {
		t.Fatal("heldSince = true with no waiter ever registered")
	}
	release := holdSlotWaiter(t, stageID)
	if !slotWaiters.heldSince(stageID, before) || !slotWaiters.heldSince(stageID, slotWaiters.mark()) {
		t.Fatal("heldSince = false while the waiter is live")
	}
	release()
	if !slotWaiters.heldSince(stageID, before) {
		t.Fatal("heldSince = false for a window opened before the waiter exited")
	}
	if slotWaiters.heldSince(stageID, slotWaiters.mark()) {
		t.Fatal("heldSince = true for a window opened after the waiter exited")
	}
	if liveWaiterOwnsSpawn(&HostDispatchResult{Transitioned: true}, stageID, before) {
		t.Fatal("liveWaiterOwnsSpawn = true on transitioned:true: the verb's own admission spawns")
	}
	if !liveWaiterOwnsSpawn(&HostDispatchResult{Transitioned: false}, stageID, before) {
		t.Fatal("liveWaiterOwnsSpawn = false on transitioned:false with a waiter held in the window")
	}
}

// gatedMarker holds every marker call until gate closes.
type gatedMarker struct {
	slotMarker
	gate <-chan struct{}
}

func (g gatedMarker) HostDispatchStageWithNonce(ctx context.Context, runID, stageID uuid.UUID, nonce string) (*HostDispatchResult, error) {
	<-g.gate
	return g.slotMarker.HostDispatchStageWithNonce(ctx, runID, stageID, nonce)
}

func TestSlotWaiter_CapExpiryStops(t *testing.T) {
	enq := time.Now()
	m := &seqMarker{answers: []markerAnswer{queuedAnswer(enq)}}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	spec.cap = 50 * time.Millisecond
	var logged []string
	var lmu sync.Mutex
	spec.logf = func(f string, a ...any) {
		lmu.Lock()
		defer lmu.Unlock()
		logged = append(logged, f)
	}
	_, done := slotWaiters.start(spec)
	waitDone(t, done)
	if got := rec.spawned(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none (always queued)", got)
	}
	lmu.Lock()
	if len(logged) != 1 || !strings.Contains(logged[0], "cap") {
		t.Errorf("cap-expiry log = %q, want one line naming the cap", logged)
	}
	lmu.Unlock()
	spec.marker = &seqMarker{answers: []markerAnswer{admittedAnswer}}
	status, done2 := slotWaiters.start(spec)
	if status != slotWaiterStarted {
		t.Fatalf("start after cap expiry = %q, want started", status)
	}
	waitDone(t, done2)
}

// TestSlotWaiter_CapDoesNotCancelInFlightAdmission: the cap stops polling but
// never cancels an in-flight marker POST, whose admission would otherwise be
// lost with no spawn.
func TestSlotWaiter_CapDoesNotCancelInFlightAdmission(t *testing.T) {
	block := make(chan struct{})
	m := &seqMarker{answers: []markerAnswer{admittedAnswer}, block: block}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	spec.cap = 20 * time.Millisecond
	_, done := slotWaiters.start(spec)
	time.Sleep(timescale.D(200 * time.Millisecond)) // the cap expires mid-request
	close(block)
	waitDone(t, done)
	if got := rec.spawned(); len(got) != 1 {
		t.Fatalf("spawns = %v, want 1: an admission answered after the cap still spawns", got)
	}
}

func TestSlotWaiter_DedupesPerStage(t *testing.T) {
	gate := make(chan struct{})
	m := &seqMarker{answers: []markerAnswer{admittedAnswer}}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	spec.marker = gatedMarker{slotMarker: m, gate: gate}
	status1, done1 := slotWaiters.start(spec)
	status2, done2 := slotWaiters.start(spec)
	if status1 != slotWaiterStarted || status2 != slotWaiterAlreadyWaiting {
		t.Fatalf("statuses = %q, %q; want started, already_waiting", status1, status2)
	}
	if done1 != done2 {
		t.Error("already_waiting must hand back the running waiter's done channel")
	}
	close(gate)
	waitDone(t, done1)
	if calls, _, _ := m.snapshot(); calls != 1 {
		t.Fatalf("marker calls = %d, want 1 (one poller)", calls)
	}
	if got := rec.spawned(); len(got) != 1 {
		t.Fatalf("spawns = %v, want 1", got)
	}
}

func TestSlotWaiter_SpawnFailureReleasesSlot(t *testing.T) {
	for name, mutate := range map[string]func(*slotWaiterSpec, *slotSpawnRecorder){
		"spawn error": func(_ *slotWaiterSpec, rec *slotSpawnRecorder) { rec.err = errors.New("boom") },
		"prepare error": func(s *slotWaiterSpec, _ *slotSpawnRecorder) {
			s.prepare = func(*HostDispatchResult) (slotSpawnInputs, error) { return slotSpawnInputs{}, errors.New("no runner") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &seqMarker{answers: []markerAnswer{admittedAnswer}}
			rec := &slotSpawnRecorder{}
			spec := testSlotSpec(m, rec)
			mutate(&spec, rec)
			var log string
			spec.logf = func(f string, a ...any) { log = fmt.Sprintf(f, a...) }
			_, done := slotWaiters.start(spec)
			waitDone(t, done)
			checkDispatchText(t, log, "submitted", "conditional category C", "fishhawk_get_run_status", "slot")
			if strings.Contains(log, "slot released") {
				t.Fatalf("unverified release: %s", log)
			}
			_, reports, _ := m.snapshot()
			if len(reports) != 1 || !strings.HasPrefix(reports[0], "dispatched|C|concurrency slot waiter: spawn failed after admission: ") {
				t.Fatalf("reap reports = %q, want one pinned to dispatched, category C", reports)
			}
		})
	}
	// A failed release is logged, not retried forever.
	m := &seqMarker{answers: []markerAnswer{admittedAnswer}, reportErr: errors.New("reap boom")}
	rec := &slotSpawnRecorder{err: errors.New("boom")}
	spec := testSlotSpec(m, rec)
	var logged string
	spec.logf = func(f string, a ...any) { logged = fmt.Sprintf(f, a...) }
	_, done := slotWaiters.start(spec)
	waitDone(t, done)
	checkDispatchText(t, logged, "reap boom", "fishhawk_get_run_status", "slot")
	if !strings.Contains(logged, "report failed") {
		t.Fatalf("log = %q, want the failed release named", logged)
	}
}

// --- END-TO-END: the real server over pgtest Postgres --------------------

// e2eSlotFixture is a real server.New over pgtest Postgres with the Postgres
// concurrency store, a real operator token, and a resolver against it.
type e2eSlotFixture struct {
	ctx     context.Context
	runRepo runpkg.Repository
	r       *runResolver
	rec     *slotSpawnRecorder
	// baseURL / bearer let a test open a SECOND session's client against the
	// same server (another MCP process on the same host).
	baseURL, bearer string
	// pool reads stage_concurrency_slots rows back (#4241).
	pool *pgxpool.Pool
}

func newE2ESlotFixture(t *testing.T) *e2eSlotFixture {
	t.Helper()
	return newE2ESlotFixtureWith(t, nil)
}

// newE2ESlotFixtureWith is newE2ESlotFixture with the server's Postgres
// concurrency store passed through wrap (nil: unwrapped), the seam a test uses
// to act INSIDE an in-flight admission. The server resolves every run's
// default branch to "main" (a defaultbranch.Static source, #4758).
func newE2ESlotFixtureWith(t *testing.T, wrap func(concurrency.Store) concurrency.Store) *e2eSlotFixture {
	t.Helper()
	return newE2ESlotFixtureWithDefaultBranch(t, wrap, defaultbranch.Static("main"))
}

// newE2ESlotFixtureWithDefaultBranch is newE2ESlotFixtureWith with the real
// server's default-branch source passed explicitly (#4758): src reaches
// server.Config.DefaultBranch, so GET /v0/runs/{run_id} carries
// default_branch (or default_branch_unresolved_reason) exactly as fishhawkd
// would. A nil src is an UNCONFIGURED resolver: every run then reports
// resolver_unconfigured.
func newE2ESlotFixtureWithDefaultBranch(t *testing.T, wrap func(concurrency.Store) concurrency.Store, src defaultbranch.Source) *e2eSlotFixture {
	t.Helper()
	return newSlotFixtureWithHostChecks(t, wrap, src, false)
}

func newSlotFixtureWithHostChecks(t *testing.T, wrap func(concurrency.Store) concurrency.Store, src defaultbranch.Source, doctor bool) *e2eSlotFixture {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	runRepo := runpkg.NewPostgresRepository(pool)
	var store concurrency.Store = concurrency.NewPostgresStore(pool)
	if wrap != nil {
		store = wrap(store)
	}
	const bearer = "fhk_slot_waiter_e2e"
	scopes := []string{"read:runs", "write:runs", "write:approvals"}
	var capacity, ceiling int
	if doctor {
		scopes = append(scopes, "read:audit")
		capacity, ceiling = 8, 2
	}
	s := server.New(server.Config{
		DefaultHostCapacity: capacity, DefaultHostImplementLimit: ceiling,
		RunRepo:       runRepo,
		AuditRepo:     audit.NewPostgresRepository(pool),
		Concurrency:   store,
		DefaultBranch: src,
		APITokenRepo: &stubMCPAPITokens{tok: &apitoken.Token{
			ID: uuid.New(), Subject: "github:op", Scopes: scopes, PlainText: bearer,
		}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	api := newAPIClient(config{backendURL: ts.URL, apiToken: bearer})
	api.hostLabel = fixedHostLabel("e2e-host")
	r := &runResolver{api: api, getenv: func(string) string { return "" }}

	// The two (or more) fake runners: a recorder behind the detached-spawn
	// seam. Swapped serially (no t.Parallel) and restored after every waiter
	// started here has exited.
	rec := &slotSpawnRecorder{errFor: map[string]bool{}}
	savedSpawn, savedLook := dispatchSpawnDetached, runStageLookPath
	savedPoll, savedCap := concurrencySlotPollInterval, concurrencyWaiterCap
	dispatchSpawnDetached = rec.spawn
	runStageLookPath = func(string) (string, error) { return "/fake/fishhawk-runner", nil }
	concurrencySlotPollInterval = 20 * time.Millisecond
	concurrencyWaiterCap = timescale.D(20 * time.Second)
	t.Cleanup(func() {
		dispatchSpawnDetached, runStageLookPath = savedSpawn, savedLook
		concurrencySlotPollInterval, concurrencyWaiterCap = savedPoll, savedCap
	})
	// Runs FIRST (LIFO): a waiter left running by a failed assertion exits by
	// its cap before the seams are restored and the server closes.
	t.Cleanup(func() {
		deadline := time.Now().Add(concurrencyWaiterCap + time.Second)
		for time.Now().Before(deadline) {
			slotWaiters.mu.Lock()
			n := len(slotWaiters.active)
			slotWaiters.mu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return &e2eSlotFixture{ctx: ctx, runRepo: runRepo, r: r, rec: rec, baseURL: ts.URL, bearer: bearer, pool: pool}
}

// session opens another MCP session's client on the SAME host label.
func (f *e2eSlotFixture) session() *apiClient {
	api := newAPIClient(config{backendURL: f.baseURL, apiToken: f.bearer})
	api.hostLabel = f.r.api.hostLabel
	return api
}

// waiterSpec is a waiter for st over marker with nonce, spawning into f.rec.
func (f *e2eSlotFixture) waiterSpec(st *runpkg.Stage, marker slotMarker, nonce string) slotWaiterSpec {
	return slotWaiterSpec{
		runID: st.RunID, stageID: st.ID, nonce: nonce, marker: marker,
		prepare: func(*HostDispatchResult) (slotSpawnInputs, error) {
			return slotSpawnInputs{binary: "/fake/fishhawk-runner"}, nil
		},
		spawn: f.rec.spawn,
		cap:   concurrencyWaiterCap,
		poll:  concurrencySlotPollInterval,
		logf:  func(string, ...any) {},
	}
}

// lossyMarker loses the RESPONSE of its loseAt-th call (1-based): it forwards
// that request to the real server only when send is true (the server then
// processes it), runs during() — another session acting inside the loss — and
// answers a transport error either way. Every other call is forwarded.
type lossyMarker struct {
	slotMarker
	mu     sync.Mutex
	calls  int
	loseAt int
	send   bool
	during func()
}

func (l *lossyMarker) HostDispatchStageWithNonce(ctx context.Context, runID, stageID uuid.UUID, nonce string) (*HostDispatchResult, error) {
	l.mu.Lock()
	l.calls++
	n := l.calls
	l.mu.Unlock()
	if n != l.loseAt {
		return l.slotMarker.HostDispatchStageWithNonce(ctx, runID, stageID, nonce)
	}
	if l.send {
		_, _ = l.slotMarker.HostDispatchStageWithNonce(ctx, runID, stageID, nonce)
	}
	if l.during != nil {
		l.during()
	}
	return nil, errors.New("read tcp 127.0.0.1:8080: connection reset by peer")
}

// runWaiter runs spec's poll loop synchronously under its cap.
func (f *e2eSlotFixture) runWaiter(spec slotWaiterSpec) {
	ctx, cancel := context.WithTimeout(f.ctx, spec.cap)
	defer cancel()
	runSlotWaiter(ctx, spec)
}

func (f *e2eSlotFixture) spawnCount(st *runpkg.Stage) int {
	n := 0
	for _, id := range f.rec.spawned() {
		if id == st.ID.String() {
			n++
		}
	}
	return n
}

// park creates a run with one implement stage at awaiting_host_dispatch.
func (f *e2eSlotFixture) park(t *testing.T, workflowSpec []byte) *runpkg.Stage {
	t.Helper()
	return f.parkType(t, workflowSpec, runpkg.StageTypeImplement)
}

// parkType creates a run with one agent stage of typ at awaiting_host_dispatch.
func (f *e2eSlotFixture) parkType(t *testing.T, workflowSpec []byte, typ runpkg.StageType) *runpkg.Stage {
	t.Helper()
	row, err := f.runRepo.CreateRun(f.ctx, runpkg.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: runpkg.TriggerCLI,
		WorkflowSpec: workflowSpec,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	st, err := f.runRepo.CreateStage(f.ctx, runpkg.CreateStageParams{
		RunID: row.ID, Sequence: 1, Type: typ,
		ExecutorKind: runpkg.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	if st, err = f.runRepo.TransitionStage(f.ctx, st.ID, runpkg.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park stage: %v", err)
	}
	return st
}

func (f *e2eSlotFixture) dispatch(t *testing.T, st *runpkg.Stage) DispatchStageOutput {
	t.Helper()
	_, out, err := f.r.dispatchStage(f.ctx, nil, DispatchStageInput{
		RunID: st.RunID.String(), StageID: st.ID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("dispatchStage(%s): %v", st.ID, err)
	}
	return out
}

// settle moves a dispatched stage through running to succeeded.
func (f *e2eSlotFixture) settle(t *testing.T, st *runpkg.Stage) {
	t.Helper()
	for _, to := range []runpkg.StageState{runpkg.StageStateRunning, runpkg.StageStateSucceeded} {
		if _, err := f.runRepo.TransitionStage(f.ctx, st.ID, to, nil); err != nil {
			t.Fatalf("settle %s -> %s: %v", st.ID, to, err)
		}
	}
}

func (f *e2eSlotFixture) stageState(t *testing.T, st *runpkg.Stage) string {
	t.Helper()
	got, err := f.runRepo.GetStage(f.ctx, st.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	return string(got.State)
}

// slotWaitFor polls cond within a timescale-derived bound.
func slotWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timescale.D(15 * time.Second))
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func slotContains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// TestConcurrencySlot_E2E_TwoFakeRunners drives fishhawk_dispatch_stage
// against the real marker: A spawns, B queues (no spawn) behind A with a live
// waiter, and B spawns when A settles. Then C queues behind B, C's spawn fails
// at admission, C is failed category C and its slot released, so a fresh D is
// admitted at once.
func TestConcurrencySlot_E2E_TwoFakeRunners(t *testing.T) {
	f := newE2ESlotFixture(t)
	a, b := f.park(t, nil), f.park(t, nil)

	outA := f.dispatch(t, a)
	if outA.ConcurrencySlot == nil || outA.ConcurrencySlot.Group != "local-implement:e2e-host" || !slotContains(f.rec.spawned(), a.ID.String()) {
		t.Fatalf("A = %+v (slot %+v), spawns %v; want an admitted spawn in local-implement:e2e-host", outA, outA.ConcurrencySlot, f.rec.spawned())
	}

	outB := f.dispatch(t, b)
	slot := outB.ConcurrencySlot
	if slot == nil || slot.Status != concurrencyStatusAwaitingSlot || slot.Position != 1 || slot.Waiter != slotWaiterStarted ||
		len(slot.Holders) != 1 || slot.Holders[0].StageID != a.ID.String() {
		t.Fatalf("B slot = %+v, want queued at 1 behind A with a started waiter", slot)
	}
	if slotContains(f.rec.spawned(), b.ID.String()) {
		t.Fatal("B spawned while queued")
	}
	if outB.NextStep == nil || outB.NextStep.Action != "fishhawk_await_stage" || !strings.Contains(outB.NextStep.Precondition, "QUEUED") {
		t.Fatalf("B next_step = %+v, want fishhawk_await_stage naming the queue", outB.NextStep)
	}
	if f.stageState(t, b) != "awaiting_host_dispatch" {
		t.Fatalf("B state = %s, want awaiting_host_dispatch while queued", f.stageState(t, b))
	}

	// get_run_status's projection carries B's queue block with a live waiter.
	stagesB, err := f.r.api.ListRunStages(f.ctx, b.RunID)
	if err != nil {
		t.Fatalf("ListRunStages(B): %v", err)
	}
	if ws := stageWaitStatusFor(stagesB, "implement", "running", 0, time.Now().UTC()); ws == nil || ws.Concurrency == nil ||
		ws.Concurrency.Status != concurrencyStatusAwaitingSlot || !ws.Concurrency.waiterLive() {
		t.Fatalf("B wait status = %+v, want the queued block with waiter_live", ws)
	}
	// fishhawk_await_stage holds through the queue: the wait envelope reads
	// settled awaiting_host_dispatch but is held for the slot.
	sw, err := f.r.api.GetRunStageWait(f.ctx, b.RunID, b.ID, 0)
	if err != nil || !stageWaitHeldForSlot(sw) {
		t.Fatalf("B wait envelope = %+v, %v; want held for the slot", sw, err)
	}

	// A settles: B's waiter is admitted and spawns B's fake runner.
	f.settle(t, a)
	slotWaitFor(t, "B's spawn after A settled", func() bool { return slotContains(f.rec.spawned(), b.ID.String()) })
	if got := f.stageState(t, b); got != "dispatched" {
		t.Fatalf("B state = %s, want dispatched", got)
	}

	// Spawn-failure arm: C queues behind B; its spawn fails at admission.
	c := f.park(t, nil)
	f.rec.mu.Lock()
	f.rec.errFor[c.ID.String()] = true
	f.rec.mu.Unlock()
	if out := f.dispatch(t, c); out.ConcurrencySlot == nil || out.ConcurrencySlot.Status != concurrencyStatusAwaitingSlot {
		t.Fatalf("C slot = %+v, want queued behind B", out.ConcurrencySlot)
	}
	f.settle(t, b)
	slotWaitFor(t, "C failed after its spawn failure", func() bool { return f.stageState(t, c) == "failed" })
	gotC, err := f.runRepo.GetStage(f.ctx, c.ID)
	if err != nil || gotC.FailureCategory == nil || string(*gotC.FailureCategory) != "C" {
		t.Fatalf("C = %+v, %v; want failed category C", gotC, err)
	}
	// C's slot was released: a fresh D is admitted at once.
	d := f.park(t, nil)
	outD := f.dispatch(t, d)
	if outD.ConcurrencySlot == nil || outD.ConcurrencySlot.Status == concurrencyStatusAwaitingSlot || !slotContains(f.rec.spawned(), d.ID.String()) {
		t.Fatalf("D slot = %+v, spawns %v; want an immediate admission and spawn", outD.ConcurrencySlot, f.rec.spawned())
	}
	slotWaitFor(t, "every waiter exited", func() bool {
		slotWaiters.mu.Lock()
		defer slotWaiters.mu.Unlock()
		return len(slotWaiters.active) == 0
	})
}

// TestConcurrencySlot_E2E_RunStageQueuesThenSpawnsDetached is the
// cross-boundary proof for #3969 on fishhawk_run_stage: the MCP verb, the
// client wire, the real server.New marker handler, the Postgres concurrency
// store and the stage rows. A is admitted through dispatch_stage; run_stage on
// B is QUEUED and returns early with outcome awaiting_concurrency_slot, a
// started waiter and an await_stage next step, spawning nothing (the blocking
// runStageCommand fails the test if it is ever called). When A settles, B's
// waiter is admitted and spawns B exactly once through the detached seam, and
// B reads dispatched from the store.
func TestConcurrencySlot_E2E_RunStageQueuesThenSpawnsDetached(t *testing.T) {
	f := newE2ESlotFixture(t)
	a, b := f.park(t, nil), f.park(t, nil)
	if f.dispatch(t, a); !slotContains(f.rec.spawned(), a.ID.String()) {
		t.Fatalf("A spawns = %v, want A admitted and spawned", f.rec.spawned())
	}
	var blocking atomic.Int32
	savedCmd := runStageCommand
	runStageCommand = func(name string, args ...string) *exec.Cmd {
		blocking.Add(1)
		t.Errorf("runStageCommand(%s) called: a queued fishhawk_run_stage must never spawn the blocking runner", name)
		return exec.Command("sh", "-c", "exit 0")
	}
	t.Cleanup(func() { runStageCommand = savedCmd })

	_, out, err := f.r.runStage(f.ctx, nil, RunStageInput{
		RunID: b.RunID.String(), StageID: b.ID.String(), Workflow: "feature_change", Stage: "implement",
		WorkingDir: t.TempDir(), GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("runStage(B): %v (a queued dispatch is not a failure)", err)
	}
	slot := out.ConcurrencySlot
	if out.Outcome != "awaiting_concurrency_slot" || slot == nil || slot.Status != concurrencyStatusAwaitingSlot ||
		slot.Waiter != slotWaiterStarted || len(slot.Holders) != 1 || slot.Holders[0].StageID != a.ID.String() {
		t.Fatalf("B = outcome %q slot %+v, want queued behind A with a started waiter", out.Outcome, slot)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_await_stage" || out.NextStep.Params["stage_id"] != b.ID.String() {
		t.Fatalf("B next_step = %+v, want fishhawk_await_stage on B", out.NextStep)
	}
	if f.spawnCount(b) != 0 {
		t.Fatal("B spawned while queued")
	}
	if got := f.stageState(t, b); got != "awaiting_host_dispatch" {
		t.Fatalf("B committed state = %s, want awaiting_host_dispatch while queued", got)
	}

	f.settle(t, a)
	slotWaitFor(t, "B's detached spawn after A settled", func() bool { return f.spawnCount(b) > 0 })
	slotWaitFor(t, "every waiter exited", func() bool {
		slotWaiters.mu.Lock()
		defer slotWaiters.mu.Unlock()
		return len(slotWaiters.active) == 0
	})
	if n := f.spawnCount(b); n != 1 {
		t.Fatalf("B spawns = %d, want exactly 1", n)
	}
	if got := f.stageState(t, b); got != "dispatched" {
		t.Fatalf("B committed state = %s, want dispatched", got)
	}
	if n := blocking.Load(); n != 0 {
		t.Fatalf("runStageCommand calls = %d, want 0", n)
	}
}

// TestConcurrencySlot_E2E_PersistedLabelSharesOneGroup is the cross-boundary
// proof for #4212: two MCP sessions on one machine whose hostname changed
// between them (`Bretts-MacBook-Pro.local`, then `Mac`) each carry their OWN
// resolver over ONE host-id file, so both send the persisted label and land in
// ONE local-implement group. At the default limit 1 the second is QUEUED, not
// admitted into a second group (the doubled-limit bug), read from the stage's
// committed state after the call.
func TestConcurrencySlot_E2E_PersistedLabelSharesOneGroup(t *testing.T) {
	f := newE2ESlotFixture(t)
	path := filepath.Join(t.TempDir(), "fishhawk", "host-id")
	f.r.api.hostLabel = func() hostLabelResolution {
		return resolveHostLabel(testHostLabelDeps("Bretts-MacBook-Pro.local", path))
	}
	session2 := newAPIClient(config{backendURL: f.baseURL, apiToken: f.bearer, hostLabel: func() hostLabelResolution {
		return resolveHostLabel(testHostLabelDeps("Mac", path))
	}})
	const group = "local-implement:Bretts-MacBook-Pro.local"
	a, b := f.park(t, nil), f.park(t, nil)

	outA := f.dispatch(t, a)
	if outA.ConcurrencySlot == nil || outA.ConcurrencySlot.Group != group || !slotContains(f.rec.spawned(), a.ID.String()) {
		t.Fatalf("A = %+v (slot %+v), spawns %v; want an admitted spawn in %s", outA, outA.ConcurrencySlot, f.rec.spawned(), group)
	}

	_, err := session2.HostDispatchStage(f.ctx, b.RunID, b.ID)
	if got := f.stageState(t, b); got != "awaiting_host_dispatch" {
		t.Fatalf("B state = %s after session 2's marker (err %v), want awaiting_host_dispatch: B was admitted into a second group", got, err)
	}
	q, ok := asConcurrencySlotQueued(err)
	if !ok {
		t.Fatalf("session 2 marker err = %v, want the typed queued error", err)
	}
	if q.Group != group || q.Position != 1 || len(q.Holders) != 1 || q.Holders[0].StageID != a.ID.String() {
		t.Fatalf("queued = %+v, want position 1 behind A in %s", q, group)
	}
	if n := f.spawnCount(b); n != 0 {
		t.Errorf("B spawned %d times while queued, want 0", n)
	}
	if c, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(c)) != "Bretts-MacBook-Pro.local" {
		t.Errorf("host-id file = %q, %v; want the first session's hostname seed", c, err)
	}
}

// TestConcurrencySlot_E2E_LostResponseOwnership pins approval condition 3
// against the REAL marker and slot store: waiter W's marker POST is lost (a
// transport error), the stage is admitted during the loss, and W's next POST
// answers 200 transitioned:false. Every arm spawns the stage EXACTLY once. W
// spawns only when the server recorded W's own nonce; another session on the
// SAME host label, or a direct fishhawk_dispatch_stage, is told apart by the
// recorded nonce although the host label is identical.
func TestConcurrencySlot_E2E_LostResponseOwnership(t *testing.T) {
	const wNonce = "nonce-waiter-w"
	cases := []struct {
		name string
		// send forwards W's lost request (the admission was W's own).
		send bool
		// during is the other actor inside the loss (nil: none).
		during      func(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage)
		wantNonce   string
		wantSpawner string
	}{
		{name: "own lost admission spawns once", send: true, wantNonce: wNonce, wantSpawner: "W"},
		{name: "another session on the same host admits: W spawns nothing",
			during: func(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage) {
				f.runWaiter(f.waiterSpec(st, f.session(), "nonce-session-2"))
			},
			wantNonce: "nonce-session-2", wantSpawner: "session 2"},
		{name: "a manual direct re-dispatch admits: W spawns nothing",
			during: func(t *testing.T, f *e2eSlotFixture, st *runpkg.Stage) {
				f.dispatch(t, st)
			},
			wantNonce: "", wantSpawner: "the direct dispatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2ESlotFixture(t)
			st := f.park(t, nil)
			lossy := &lossyMarker{slotMarker: f.r.api, loseAt: 1, send: tc.send}
			if tc.during != nil {
				lossy.during = func() { tc.during(t, f, st) }
			}
			f.runWaiter(f.waiterSpec(st, lossy, wNonce))

			if n := f.spawnCount(st); n != 1 {
				t.Fatalf("spawns of the stage = %d, want exactly 1 (by %s)", n, tc.wantSpawner)
			}
			sw, err := f.r.api.GetRunStageWait(f.ctx, st.RunID, st.ID, 0)
			if err != nil || sw.State != "dispatched" || sw.Concurrency == nil || sw.Concurrency.Status != concurrencyStatusHolding {
				t.Fatalf("stage = %+v, %v; want dispatched holding", sw, err)
			}
			if c := sw.Concurrency; c.Host != "e2e-host" || c.AdmissionNonce != tc.wantNonce {
				t.Fatalf("holding block host=%q nonce=%q, want host e2e-host (shared by every session) and nonce %q", c.Host, c.AdmissionNonce, tc.wantNonce)
			}
			if lossy.calls != 2 {
				t.Fatalf("W marker calls = %d, want 2 (the lost POST, then transitioned:false)", lossy.calls)
			}
		})
	}
}

// TestConcurrencySlot_E2E_TerminalRunStopsWaiter: B is queued behind A with a
// live waiter, then B's run goes terminal (cancelled, or separately failed).
// When A settles and the slot frees, the marker refuses B's waiter (409
// dispatch_not_admissible) instead of admitting a dead run's stage: B never
// spawns, stays awaiting_host_dispatch, and the waiter registry is cleared.
func TestConcurrencySlot_E2E_TerminalRunStopsWaiter(t *testing.T) {
	for _, terminal := range []runpkg.State{runpkg.StateCancelled, runpkg.StateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			f := newE2ESlotFixture(t)
			a, b := f.park(t, nil), f.park(t, nil)
			f.dispatch(t, a)
			if out := f.dispatch(t, b); out.ConcurrencySlot == nil || out.ConcurrencySlot.Waiter != slotWaiterStarted {
				t.Fatalf("B slot = %+v, want queued with a started waiter", out.ConcurrencySlot)
			}
			slotWaiters.mu.Lock()
			done, ok := slotWaiters.active[b.ID]
			slotWaiters.mu.Unlock()
			if !ok {
				t.Fatal("no live waiter registered for B")
			}
			if _, err := f.runRepo.TransitionRun(f.ctx, b.RunID, terminal); err != nil {
				t.Fatalf("transition B's run to %s: %v", terminal, err)
			}
			f.settle(t, a) // the slot frees: only the terminal-run refusal keeps B out
			waitDone(t, done)
			if n := f.spawnCount(b); n != 0 {
				t.Fatalf("B spawned %d time(s) for a %s run, want none", n, terminal)
			}
			if got := f.stageState(t, b); got != "awaiting_host_dispatch" {
				t.Fatalf("B state = %s, want awaiting_host_dispatch (never admitted)", got)
			}
			slotWaiters.mu.Lock()
			_, still := slotWaiters.active[b.ID]
			slotWaiters.mu.Unlock()
			if still {
				t.Fatal("B's waiter is still registered after it stopped")
			}
		})
	}
}

// admissionSeamStore runs hook INSIDE one in-flight admission: armed with a
// stage id, the FIRST Admit for exactly that stage (an atomic one-shot — no
// other stage's Admit, and no second Admit of the same stage, can trip it)
// runs hook before delegating to the real store. By then the handler has
// already read the run, so hook acts between the terminal-run pre-read and
// the admission CAS. Hook errors run on the HTTP handler goroutine, so they
// are recorded for the test goroutine rather than failing there.
type admissionSeamStore struct {
	concurrency.Store
	target atomic.Pointer[uuid.UUID]
	hook   func(ctx context.Context) error
	fired  atomic.Int32
	mu     sync.Mutex
	errs   []error
}

func (s *admissionSeamStore) Admit(ctx context.Context, req concurrency.Request) (concurrency.Admission, error) {
	if t := s.target.Load(); t != nil && req.StageID == *t && s.target.CompareAndSwap(t, nil) {
		s.fired.Add(1)
		if err := s.hook(ctx); err != nil {
			s.mu.Lock()
			s.errs = append(s.errs, err)
			s.mu.Unlock()
		}
	}
	return s.Store.Admit(ctx, req)
}

// TestConcurrencySlot_E2E_RunTerminalBetweenGuardAndAdmission reproduces the
// #4035 flake sequence deterministically: B is queued behind A with a live
// waiter; INSIDE B's next in-flight admission — after the handler's
// terminal-run pre-read saw B's run live — B's run goes terminal and A
// settles, freeing the slot. Only the admission's in-transaction run-liveness
// check can refuse B now: the waiter must stop on the 409 without spawning,
// and B must stay awaiting_host_dispatch.
func TestConcurrencySlot_E2E_RunTerminalBetweenGuardAndAdmission(t *testing.T) {
	for _, terminal := range []runpkg.State{runpkg.StateCancelled, runpkg.StateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			var seam *admissionSeamStore
			f := newE2ESlotFixtureWith(t, func(s concurrency.Store) concurrency.Store {
				seam = &admissionSeamStore{Store: s}
				return seam
			})
			a, b := f.park(t, nil), f.park(t, nil)
			f.dispatch(t, a)
			if out := f.dispatch(t, b); out.ConcurrencySlot == nil || out.ConcurrencySlot.Waiter != slotWaiterStarted {
				t.Fatalf("B slot = %+v, want queued with a started waiter", out.ConcurrencySlot)
			}
			slotWaiters.mu.Lock()
			done, ok := slotWaiters.active[b.ID]
			slotWaiters.mu.Unlock()
			if !ok {
				t.Fatal("no live waiter registered for B")
			}
			seam.hook = func(context.Context) error {
				if _, err := f.runRepo.TransitionRun(f.ctx, b.RunID, terminal); err != nil {
					return fmt.Errorf("transition B's run to %s: %w", terminal, err)
				}
				for _, to := range []runpkg.StageState{runpkg.StageStateRunning, runpkg.StageStateSucceeded} {
					if _, err := f.runRepo.TransitionStage(f.ctx, a.ID, to, nil); err != nil {
						return fmt.Errorf("settle A -> %s: %w", to, err)
					}
				}
				return nil
			}
			bID := b.ID
			seam.target.Store(&bID) // armed: B's waiter's next poll trips it
			waitDone(t, done)

			seam.mu.Lock()
			errs := seam.errs
			seam.mu.Unlock()
			for _, err := range errs {
				t.Errorf("seam hook: %v", err)
			}
			if n := seam.fired.Load(); n != 1 {
				t.Fatalf("seam fired %d time(s), want exactly 1 (the waiter must reach the admission)", n)
			}
			if n := f.spawnCount(b); n != 0 {
				t.Fatalf("B spawned %d time(s) for a %s run, want none", n, terminal)
			}
			if got := f.stageState(t, b); got != "awaiting_host_dispatch" {
				t.Fatalf("B state = %s, want awaiting_host_dispatch (never admitted)", got)
			}
			slotWaiters.mu.Lock()
			_, still := slotWaiters.active[b.ID]
			slotWaiters.mu.Unlock()
			if still {
				t.Fatal("B's waiter is still registered after it stopped")
			}
		})
	}
}

// TestConcurrencySlot_E2E_SpecLimitTwo: a workflow spec declaring implement
// concurrency {limit: 2} admits both dispatches at once.
func TestConcurrencySlot_E2E_SpecLimitTwo(t *testing.T) {
	spec := []byte(`version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        concurrency:
          limit: 2
`)
	f := newE2ESlotFixture(t)
	a, b := f.park(t, spec), f.park(t, spec)
	for _, st := range []*runpkg.Stage{a, b} {
		out := f.dispatch(t, st)
		if out.ConcurrencySlot == nil || out.ConcurrencySlot.Status == concurrencyStatusAwaitingSlot || out.ConcurrencySlot.Limit != 2 {
			t.Fatalf("stage %s slot = %+v, want an admission at limit 2", st.ID, out.ConcurrencySlot)
		}
	}
	if got := f.rec.spawned(); len(got) != 2 {
		t.Fatalf("spawns = %v, want both fake runners spawned immediately", got)
	}
}

// --- host capacity group (ADR-094 D4 / #4241), end to end ----------------

// slotRows counts the stage_concurrency_slots rows of key in state.
func (f *e2eSlotFixture) slotRows(t *testing.T, key, state string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM stage_concurrency_slots WHERE group_key = $1 AND state = $2`, key, state).Scan(&n); err != nil {
		t.Fatalf("count %s rows of %s: %v", state, key, err)
	}
	return n
}

// capacityClient is an MCP client on label whose capacity resolver reads
// lookupEnv through the production resolveHostCapacity, or a nil resolver
// (a pre-#4241 client) when lookupEnv is nil.
func (f *e2eSlotFixture) capacityClient(label string, lookupEnv func(string) (string, bool)) *apiClient {
	api := newAPIClient(config{backendURL: f.baseURL, apiToken: f.bearer, hostLabel: fixedHostLabel(label)})
	if lookupEnv != nil {
		api.hostCapacity = func() (hostCapacityResolution, error) { return resolveHostCapacity(lookupEnv) }
	}
	return api
}

// queuedOnCapacity asserts err is the 409 concurrency_slot_queued answer
// whose binding group and details.groups both name capKey at limit.
func queuedOnCapacity(t *testing.T, err error, capKey string, limit int) {
	t.Helper()
	q, ok := asConcurrencySlotQueued(err)
	if !ok {
		t.Fatalf("err = %v, want 409 concurrency_slot_queued", err)
	}
	if q.Group != capKey || q.Limit != limit {
		t.Errorf("queued binding group = %s at %d, want %s at %d", q.Group, q.Limit, capKey, limit)
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("err %v carries no *apiError", err)
	}
	details := ae.Details
	groups, _ := details["groups"].([]any)
	for _, g := range groups {
		m, _ := g.(map[string]any)
		if m["group"] == capKey && m["limit"] == float64(limit) {
			return
		}
	}
	t.Errorf("details.groups = %v, want an entry for %s at limit %d", details["groups"], capKey, limit)
}

// TestConcurrencySlot_E2E_RequestCapacityIgnored crosses every boundary of
// the request capacity under ADR-094 A5: FISHHAWK_HOST_CAPACITY=2 in the MCP
// process env (a fake lookupEnv through the real resolver) still reaches the
// wire, but the real server sizes host:<label>:capacity from its governing
// value — here the server default 3 (no dispatcher declaration, no fishhawkd
// default) — through the Postgres slot store and its rows. Three plan stages
// are admitted at limit 3; the fourth queues naming host:<label>:capacity at
// limit 3, its 409 details carrying capacity_warning {2, 3, default}, which
// proves the client sent 2 and the client decodes the additive fields.
// Honouring the request value would queue the third at 2.
func TestConcurrencySlot_E2E_RequestCapacityIgnored(t *testing.T) {
	f := newE2ESlotFixture(t)
	const label = "e2e-cap-two"
	capKey := concurrency.CapacityGroupKey(label)
	api := f.capacityClient(label, func(key string) (string, bool) {
		if key == "FISHHAWK_HOST_CAPACITY" {
			return "2", true
		}
		return "", false
	})
	wantWarning := &hostCapacityWarning{RequestCapacity: 2, GoverningCapacity: concurrency.DefaultHostCapacity, Source: "default"}
	for i := range concurrency.DefaultHostCapacity {
		st := f.parkType(t, nil, runpkg.StageTypePlan)
		res, err := api.HostDispatchStage(f.ctx, st.RunID, st.ID)
		if err != nil || res == nil || !res.Transitioned {
			t.Fatalf("plan %d: HostDispatchStage = %+v, %v; want an admission", i+1, res, err)
		}
		if res.Concurrency == nil || res.Concurrency.Group != capKey || res.Concurrency.Limit != concurrency.DefaultHostCapacity {
			t.Errorf("plan %d admission block = %+v, want %s at %d", i+1, res.Concurrency, capKey, concurrency.DefaultHostCapacity)
		}
		// #5615: the 200's capacity_warning decodes through the real client.
		if !reflect.DeepEqual(res.CapacityWarning, wantWarning) {
			t.Errorf("plan %d CapacityWarning = %+v, want %+v", i+1, res.CapacityWarning, wantWarning)
		}
	}
	fourth := f.parkType(t, nil, runpkg.StageTypePlan)
	_, err := api.HostDispatchStage(f.ctx, fourth.RunID, fourth.ID)
	queuedOnCapacity(t, err, capKey, concurrency.DefaultHostCapacity)
	if q, ok := asConcurrencySlotQueued(err); !ok || !reflect.DeepEqual(q.CapacityWarning, wantWarning) {
		t.Errorf("queued CapacityWarning = %+v (queued %v), want %+v", q, ok, wantWarning)
	}
	var ae *apiError
	if errors.As(err, &ae) {
		w, _ := ae.Details["capacity_warning"].(map[string]any)
		if w["request_capacity"] != float64(2) || w["governing_capacity"] != float64(concurrency.DefaultHostCapacity) || w["source"] != "default" {
			t.Errorf("details.capacity_warning = %v, want {request_capacity 2, governing_capacity %d, source default}", ae.Details["capacity_warning"], concurrency.DefaultHostCapacity)
		}
	}
	if got := f.stageState(t, fourth); got != string(runpkg.StageStateAwaitingHostDispatch) {
		t.Errorf("queued plan state = %s, want awaiting_host_dispatch", got)
	}
	if held, queued := f.slotRows(t, capKey, "held"), f.slotRows(t, capKey, "queued"); held != 3 || queued != 1 {
		t.Errorf("%s rows: %d held, %d queued; want 3 held, 1 queued", capKey, held, queued)
	}
}

// TestConcurrencySlot_E2E_NoCapacityWarningWhenUnset (#5615): with
// FISHHAWK_HOST_CAPACITY unset nothing is sent, so the real marker attaches no
// capacity_warning: the decoded 200 and the queued 409 both carry nil.
func TestConcurrencySlot_E2E_NoCapacityWarningWhenUnset(t *testing.T) {
	f := newE2ESlotFixture(t)
	const label = "e2e-cap-unset"
	capKey := concurrency.CapacityGroupKey(label)
	api := f.capacityClient(label, func(string) (string, bool) { return "", false })
	for i := range concurrency.DefaultHostCapacity {
		st := f.parkType(t, nil, runpkg.StageTypePlan)
		res, err := api.HostDispatchStage(f.ctx, st.RunID, st.ID)
		if err != nil || res == nil || !res.Transitioned || res.Concurrency == nil {
			t.Fatalf("plan %d: HostDispatchStage = %+v, %v; want a grouped admission", i+1, res, err)
		}
		if res.CapacityWarning != nil {
			t.Errorf("plan %d CapacityWarning = %+v, want nil (nothing sent)", i+1, res.CapacityWarning)
		}
	}
	fourth := f.parkType(t, nil, runpkg.StageTypePlan)
	_, err := api.HostDispatchStage(f.ctx, fourth.RunID, fourth.ID)
	queuedOnCapacity(t, err, capKey, concurrency.DefaultHostCapacity)
	q, ok := asConcurrencySlotQueued(err)
	if !ok || q.CapacityWarning != nil {
		t.Errorf("queued = %+v (queued %v), want a queued answer with no capacity_warning", q, ok)
	}
}

// TestConcurrencySlot_E2E_OldClientGetsThree: a client with no capacity
// resolver (pre-#4241, so no capacity on the wire) admits three plan stages
// on a fresh label at the server default 3, and the fourth queues naming
// host:<label>:capacity at limit 3.
func TestConcurrencySlot_E2E_OldClientGetsThree(t *testing.T) {
	f := newE2ESlotFixture(t)
	const label = "e2e-cap-old"
	capKey := concurrency.CapacityGroupKey(label)
	api := f.capacityClient(label, nil)
	for i := 0; i < 3; i++ {
		st := f.parkType(t, nil, runpkg.StageTypePlan)
		res, err := api.HostDispatchStage(f.ctx, st.RunID, st.ID)
		if err != nil || res == nil || !res.Transitioned {
			t.Fatalf("plan %d: HostDispatchStage = %+v, %v; want an admission", i+1, res, err)
		}
		if res.Concurrency == nil || res.Concurrency.Group != capKey || res.Concurrency.Limit != concurrency.DefaultHostCapacity {
			t.Errorf("plan %d admission block = %+v, want %s at %d", i+1, res.Concurrency, capKey, concurrency.DefaultHostCapacity)
		}
	}
	fourth := f.parkType(t, nil, runpkg.StageTypePlan)
	_, err := api.HostDispatchStage(f.ctx, fourth.RunID, fourth.ID)
	queuedOnCapacity(t, err, capKey, concurrency.DefaultHostCapacity)
	if held := f.slotRows(t, capKey, "held"); held != 3 {
		t.Errorf("%s held rows = %d, want 3", capKey, held)
	}
}

// TestConcurrencySlot_E2E_InvalidCapacityMarksNothing: an invalid
// FISHHAWK_HOST_CAPACITY fails the marker closed at the client, so against
// the real server the stage stays awaiting_host_dispatch and no slot row is
// written.
func TestConcurrencySlot_E2E_InvalidCapacityMarksNothing(t *testing.T) {
	f := newE2ESlotFixture(t)
	const label = "e2e-cap-bad"
	api := f.capacityClient(label, func(string) (string, bool) { return "0", true })
	st := f.parkType(t, nil, runpkg.StageTypePlan)
	if _, err := api.HostDispatchStage(f.ctx, st.RunID, st.ID); !errors.Is(err, errInvalidHostCapacity) {
		t.Fatalf("err = %v, want errInvalidHostCapacity", err)
	}
	if got := f.stageState(t, st); got != string(runpkg.StageStateAwaitingHostDispatch) {
		t.Errorf("stage state = %s, want awaiting_host_dispatch (nothing marked)", got)
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM stage_concurrency_slots WHERE stage_id = $1`, st.ID).Scan(&n); err != nil {
		t.Fatalf("count slot rows: %v", err)
	}
	if n != 0 {
		t.Errorf("slot rows for the stage = %d, want 0", n)
	}
}

// E110.50 / #5486 (s): a queued slot waiter re-POSTing the marker stops on a
// plain 409 run_dispatch_held after ONE marker call and spawns nothing, so an
// operator dispatch hold dequeues a waiter (#4826's "the waiter honours a
// hold" alternative). Existing terminal-4xx behaviour, pinned for the code.
func TestSlotWaiter_StopsOnRunDispatchHeld(t *testing.T) {
	held := markerAnswer{err: &apiError{StatusCode: 409, Code: "run_dispatch_held", Message: "an operator dispatch hold on this run parks new host dispatches"}}
	m := &seqMarker{answers: []markerAnswer{held, admittedAnswer}}
	rec := &slotSpawnRecorder{}
	spec := testSlotSpec(m, rec)
	_, done := slotWaiters.start(spec)
	waitDone(t, done)
	if calls, _, _ := m.snapshot(); calls != 1 {
		t.Fatalf("marker calls = %d, want 1 (run_dispatch_held stops the waiter)", calls)
	}
	if got := rec.spawned(); len(got) != 0 {
		t.Fatalf("spawns = %v, want none under a dispatch hold", got)
	}
}

// Only this controlled fixture proves absence. The sole client admits via
// HTTP and deliberately starts no runner, waiter or hosted work. A real
// operator must establish those facts independently before considering reap.
func TestConcurrencySlot_E2E_ConfirmedAbandonmentThenFreshAdmission(t *testing.T) {
	f := newE2ESlotFixture(t)
	st := f.park(t, nil)
	admitted, err := f.r.api.HostDispatchStage(f.ctx, st.RunID, st.ID)
	if err != nil || admitted == nil || !admitted.Transitioned {
		t.Fatalf("initial marker %+v: %v", admitted, err)
	}
	check := func(state string, held bool) {
		t.Helper()
		row, err := f.r.api.GetRun(f.ctx, st.RunID)
		if err != nil || !row.RunnerKindResolved || row.RunnerKind != "local" {
			t.Fatalf("local confirmation: %v, %v", row, err)
		}
		sw, err := f.r.api.GetRunStageWait(f.ctx, st.RunID, st.ID, 0)
		if err != nil || sw.State != state || (sw.Concurrency != nil && sw.Concurrency.Status == concurrencyStatusHolding) != held {
			t.Fatalf("want %s holding=%v, got %+v, %v", state, held, sw, err)
		}
		if state == "failed" && (sw.FailureCategory == nil || *sw.FailureCategory != "C") {
			t.Fatalf("expected category C: %+v", sw)
		}
	}
	check("dispatched", true)
	if f.spawnCount(st) != 0 || slotWaiters.heldSince(st.ID, slotWaiters.mark()) {
		t.Fatal("unexpected launch or waiter")
	}
	f.r.driveProbeRunnerLiveness = func(context.Context, string) runnerLivenessVerdict { return runnerDead }
	_, reaped, err := f.r.reapStage(f.ctx, nil, ReapStageInput{RunID: st.RunID.String(), StageID: st.ID.String()})
	if err != nil || reaped.RunnerLiveness != "dead" || !reaped.Transitioned || reaped.StageState != "failed" {
		t.Fatalf("reap %+v, %v", reaped, err)
	}
	check("failed", false)

	// Supply retry authority and a local orchestrator on the same database.
	// Other routing or a failed handoff need not return a local park.
	repo := runpkg.NewPostgresRepository(f.pool)
	au := audit.NewPostgresRepository(f.pool)
	retry := server.New(server.Config{RunRepo: repo, AuditRepo: au, Concurrency: concurrency.NewPostgresStore(f.pool),
		Orchestrator: &orchestrator.Orchestrator{Runs: repo, Audit: au},
		APITokenRepo: &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:runs", "write:stages"}, PlainText: f.bearer}}})
	ts := httptest.NewServer(retry.Handler())
	defer ts.Close()
	r := &runResolver{api: newAPIClient(config{backendURL: ts.URL, apiToken: f.bearer}), getenv: f.r.getenv}
	_, retried, err := r.retryStage(f.ctx, nil, RetryStageInput{StageID: st.ID.String()})
	if err != nil || !retried.Parked || retried.Stage.ID != st.ID.String() || retried.Stage.State != "awaiting_host_dispatch" {
		t.Fatalf("retry %+v, %v", retried, err)
	}
	check("awaiting_host_dispatch", false)
	out := f.dispatch(t, st)
	if out.ConcurrencySlot == nil || f.spawnCount(st) != 1 {
		t.Fatalf("want exactly one admitted launch: %+v spawns=%d", out, f.spawnCount(st))
	}
	check("dispatched", true)
}

// The same current host decision must coexist with two different recorded
// stage decisions. Use markers directly so the waiter never spawns a runner.
func TestConcurrencySlot_E2E_DoctorOneCeiling(t *testing.T) {
	f := newSlotFixtureWithHostChecks(t, nil, defaultbranch.Static("main"), true)
	const key = "local-implement:e2e-host"
	park := func(n int) *runpkg.Stage {
		return f.park(t, fmt.Appendf(nil, `version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        concurrency:
          limit: %d
`, n))
	}
	a, b := park(3), park(1)
	assertDoctor := func() {
		t.Helper()
		rung := f.r.hostCapacityRung(f.ctx, "e2e-host")
		wire, err := json.Marshal(rung)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(wire), `"implement_ceiling":`) != 1 || rung.Governing == nil || rung.Governing.Capacity != 8 {
			t.Fatalf("doctor: %s", wire)
		}
		requireDoctorText(t, string(wire), `"implement_ceiling":{"configured":true,"group":"local-implement:e2e-host","limit":2,"source":"fishhawkd_default"}`)
	}
	assertDoctor()
	api := f.r.api
	if _, err := api.HostDispatchStage(f.ctx, a.RunID, a.ID); err != nil {
		t.Fatalf("admit: %v", err)
	}
	_, err := api.HostDispatchStage(f.ctx, b.RunID, b.ID)
	if q, ok := asConcurrencySlotQueued(err); !ok || q.Group != key || q.Limit != 1 {
		t.Fatalf("want waiter at 1, got %v", err)
	}
	for _, tc := range []struct {
		stage  *runpkg.Stage
		limit  int
		source string
	}{{a, 2, "fishhawkd_default"}, {b, 1, "spec"}} {
		stages, err := api.ListRunStages(f.ctx, tc.stage.RunID)
		if err != nil || len(stages) != 1 || stages[0].ID != tc.stage.ID.String() || stages[0].Concurrency == nil {
			t.Fatalf("ListRunStages: %+v %v", stages, err)
		}
		var seen int
		for _, g := range stages[0].Concurrency.Groups {
			if g.Group == key {
				seen++
				if g.Limit != tc.limit || g.Source != tc.source {
					t.Fatalf("stage group %+v, want %d %s", g, tc.limit, tc.source)
				}
			}
		}
		if seen != 1 {
			t.Fatalf("found %d implement groups", seen)
		}
	}
	assertDoctor()
}
