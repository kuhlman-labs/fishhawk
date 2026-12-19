package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// seedStageWait seeds a stage of stageType for runID in the fake (so
// resolveStage finds it) plus its GET /v0/runs/{run}/stages/{stage} wait
// envelope with the given state + settledness flag. Returns the stage id the
// tests key their flip callbacks and read-count assertions on.
func seedStageWait(fb *fakeBackend, runID uuid.UUID, stageType, state string, terminal bool) uuid.UUID {
	stageID := uuid.New()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.stagesByRun[runID] = append(fb.stagesByRun[runID], Stage{
		ID:    stageID.String(),
		RunID: runID.String(),
		Type:  stageType,
		State: state,
	})
	fb.stageWaitByStageID[stageID] = RunStageWait{
		ID:       stageID.String(),
		RunID:    runID.String(),
		Type:     stageType,
		State:    state,
		Terminal: terminal,
	}
	return stageID
}

// settleStageWaitAt returns a stageWaitFlip callback that flips the seeded
// envelope to (state, terminal:true) the FIRST time the given stage id is read
// at read count == at. Runs under fb.mu (the handler holds it), so it mutates
// stageWaitByStageID directly.
func settleStageWaitAt(fb *fakeBackend, target uuid.UUID, at int, state string) func(uuid.UUID, int) {
	return func(sid uuid.UUID, reads int) {
		if sid == target && reads == at {
			env := fb.stageWaitByStageID[sid]
			env.State = state
			env.Terminal = true
			fb.stageWaitByStageID[sid] = env
		}
	}
}

func stageReads(fb *fakeBackend, stageID uuid.UUID) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.stageWaitReadsByStageID[stageID]
}

// --- happy paths ---

func TestAwaitStage_SettledOnFastPath(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "succeeded", true)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "implement",
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled", out.Status)
	}
	if out.State != "succeeded" || !out.Terminal {
		t.Errorf("State/Terminal = %q/%v, want succeeded/true", out.State, out.Terminal)
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want %s", out.StageID, stageID)
	}
	if got := stageReads(fb, stageID); got != 1 {
		t.Errorf("stage reads = %d, want 1 (fast path only, no poll)", got)
	}
}

func TestAwaitStage_SettlesMidPoll(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled after poll-land", out.Status)
	}
	if out.State != "succeeded" {
		t.Errorf("State = %q, want succeeded", out.State)
	}
	if got := stageReads(fb, stageID); got <= 1 {
		t.Errorf("stage reads = %d, want > 1 (the poll path was taken)", got)
	}
}

// TestAwaitStage_ParkedStageIsSettled is the settledness proof (and the
// counterfactual for keying on terminality instead of settledness): a stage
// parked at awaiting_approval — NOT a terminal state — resolves as settled
// because the endpoint's terminal flag is IsSettled, and its RAW state is
// carried out verbatim (never coerced to succeeded). If the verb keyed on
// stageStateIsTerminal(state) instead of the envelope's terminal flag, this
// stage would never resolve on the fast path and the wait would time out.
func TestAwaitStage_ParkedStageIsSettled(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "awaiting_approval", true)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "implement",
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled (a parked awaiting_approval IS settled)", out.Status)
	}
	if out.State != "awaiting_approval" {
		t.Errorf("State = %q, want awaiting_approval — the raw state must NOT be coerced to succeeded", out.State)
	}
	if !out.Terminal {
		t.Errorf("Terminal = false, want true (IsSettled covers the parked state)")
	}
}

func TestAwaitStage_DefaultsToImplement(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "succeeded", true)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// No Stage given → defaults to implement and resolves the implement stage.
	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String()})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Stage != "implement" || out.Status != "settled" {
		t.Errorf("Stage/Status = %q/%q, want implement/settled on the default", out.Stage, out.Status)
	}
}

// --- timeout ---

func TestAwaitStage_TimeoutIsResumable(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)

	// Nothing ever settles; drive the deadline deterministically by cancelling
	// the parent context from the read hook once the poll loop has begun (fast
	// path = read 1, first tick = read 2).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 2 {
			cancel()
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(ctx, nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout", out.Status)
	}
	if out.PollIntervalSeconds != suggestedStageWaitPollIntervalSeconds {
		t.Errorf("PollIntervalSeconds = %d, want %d", out.PollIntervalSeconds, suggestedStageWaitPollIntervalSeconds)
	}
	if !strings.Contains(out.Message, "re-call fishhawk_await_stage") || !strings.Contains(out.Message, "no-op") {
		t.Errorf("timeout message should frame the resumable no-op re-call: %q", out.Message)
	}
	// #3626: the timeout is discriminated. The parent ctx is cancelled here, so
	// the best-effort health probe cannot read anything — which is exactly the
	// unclassified fallback, and (per the binding condition) the message must
	// therefore say health is UNKNOWN rather than imply a healthy stage.
	if out.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
		t.Errorf("TimeoutKind = %q, want %q", out.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
	}
	if !strings.Contains(out.Message, "UNKNOWN") || !strings.Contains(out.Message, "fishhawk_get_run_status") {
		t.Errorf("an unread health must be reported UNKNOWN and routed to get_run_status: %q", out.Message)
	}
}

// TestAwaitStage_TimeoutClampTable pins the timeout cap AND the effective
// (clamped) timeout the wait uses, across the four #2490 regimes. The clamped
// timeout is observed through the timeout message ("did not settle within
// <clamped>s"), so deleting the clamp (raw passthrough) goes red on the
// over-cap-without-long_wait row (600 -> 99999).
func TestAwaitStage_TimeoutClampTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		timeoutSec  int
		longWait    bool
		token       bool
		wantCap     int
		wantClamped int
	}{
		{"default", 0, false, false, 600, 360},
		{"over-cap no long_wait", 99999, false, false, 600, 600},
		{"long_wait raises cap", 7000, true, false, 7200, 7000},
		{"progressToken raises cap", 99999, false, true, 7200, 7200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			stageID := seedStageWait(fb, runID, "implement", "running", false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
				if sid == stageID && reads == 2 {
					cancel()
				}
			}
			r := newResolver(srv, nil)
			r.reviewPollInterval = 100 * time.Microsecond

			var req *mcp.CallToolRequest
			if tc.token {
				req = &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "fishhawk_await_stage"}}
				req.Params.SetProgressToken("clamp-tok")
			}

			_, out, err := r.awaitStage(ctx, req, AwaitStageInput{
				RunID:          runID.String(),
				Stage:          "implement",
				TimeoutSeconds: tc.timeoutSec,
				LongWait:       tc.longWait,
			})
			if err != nil {
				t.Fatalf("awaitStage: %v", err)
			}
			if out.Status != "timeout" {
				t.Fatalf("Status = %q, want timeout", out.Status)
			}
			if out.TimeoutCapSeconds != tc.wantCap {
				t.Errorf("TimeoutCapSeconds = %d, want %d", out.TimeoutCapSeconds, tc.wantCap)
			}
			if want := fmt.Sprintf("within %ds", tc.wantClamped); !strings.Contains(out.Message, want) {
				t.Errorf("timeout message should report the CLAMPED timeout %q; got %q", want, out.Message)
			}
			if out.Heartbeat != tc.token {
				t.Errorf("Heartbeat = %v, want %v (true only when a progressToken was supplied)", out.Heartbeat, tc.token)
			}
			// #3626: every row here times out on the CLIENT's cap, so the
			// discriminator must say so on all four regimes.
			if out.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
				t.Errorf("TimeoutKind = %q, want %q", out.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
			}
		})
	}
}

// --- run-terminal backstop ---

func TestAwaitStage_RunTerminalBackstop(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Large timeout: if the backstop did NOT fire the test would hang on the
	// deadline, so a prompt return is the proof.
	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "run_terminal" {
		t.Fatalf("Status = %q, want run_terminal", out.Status)
	}
	if !strings.Contains(out.Message, "Do not re-arm blindly") {
		t.Errorf("run_terminal message should warn against blind re-arm: %q", out.Message)
	}
}

// TestAwaitStage_RunTerminalBackstop_FinalReadWins pins the backstop's
// final-read ordering: a stage that SETTLES on the backstop's final read (at/
// after the run's terminal transition) resolves as settled, not run_terminal.
// The run is terminal from the start; the stage settles on the SECOND stage
// read (fast path = read 1 found it unsettled; the pre-loop backstop's final
// read = read 2).
func TestAwaitStage_RunTerminalBackstop_FinalReadWins(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled (the backstop's final read must win)", out.Status)
	}
	if out.State != "succeeded" {
		t.Errorf("State = %q, want succeeded from the final read", out.State)
	}
}

// TestAwaitStage_BackstopReadFailureKeepsPolling proves the backstop's GetRun
// is best-effort: when GetRun fails (500), the poll/timeout path stays in
// charge and a mid-poll settlement still resolves. Without the best-effort
// swallow a GetRun error would fail the wait.
func TestAwaitStage_BackstopReadFailureKeepsPolling(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	// Every GetRun for this run returns 500, so the backstop can never resolve.
	fb.getStatusByID[runID] = 500
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 3, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage returned error despite a best-effort backstop read failure: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled (the poll path stayed in charge)", out.Status)
	}
}

// --- per-failure-mode / error branches ---

func TestAwaitStage_InvalidRunID(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	// "not-a-uuid" is non-parseable BY CONSTRUCTION, so the red lands on the
	// behavioral assertion, not fixture setup.
	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: "not-a-uuid", Stage: "implement"})
	if err == nil {
		t.Fatal("expected an error on a non-UUID run_id")
	}
	if !strings.Contains(err.Error(), "run_id") {
		t.Errorf("error should name the run_id field; got %q", err.Error())
	}
}

func TestAwaitStage_UnknownStageType(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Only a plan stage exists; awaiting implement finds zero matches.
	seedStageWait(fb, runID, "plan", "succeeded", true)
	r := newResolver(srv, nil)

	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement"})
	if err == nil {
		t.Fatal("expected a zero-match resolve error")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should be resolveStage's zero-match text; got %q", err.Error())
	}
}

func TestAwaitStage_AmbiguousStage(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	seedStageWait(fb, runID, "implement", "running", false)
	r := newResolver(srv, nil)

	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement"})
	if err == nil {
		t.Fatal("expected an ambiguous-stage resolve error")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should be resolveStage's ambiguous text; got %q", err.Error())
	}
}

func TestAwaitStage_ExplicitStageIDMismatch(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	r := newResolver(srv, nil)

	// A freshly generated unrelated UUID — definitionally not one of the run's
	// stages — so the resolveStage explicit-disagrees branch is what fires, not
	// a fixture built by calling the resolver.
	bogus := uuid.New().String()
	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:   runID.String(),
		Stage:   "implement",
		StageID: bogus,
	})
	if err == nil {
		t.Fatal("expected an explicit-stage-id-disagrees resolve error")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("error should be resolveStage's explicit-disagree text; got %q", err.Error())
	}
}

func TestAwaitStage_TransportErrorSurfaces(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	// The stage-wait read itself fails — a transport error must surface as a
	// tool error, never a fabricated status.
	fb.stageWaitStatusByStageID[stageID] = 500
	r := newResolver(srv, nil)

	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement"})
	if err == nil {
		t.Fatal("expected a transport error to surface")
	}
	if !strings.Contains(err.Error(), "read stage wait") {
		t.Errorf("error should name the failed stage-wait read; got %q", err.Error())
	}
}

// TestAwaitStage_PollTransportErrorSurfaces covers the mid-poll transport-error
// branch: GetRunStageWait failing INSIDE the ticker loop while the poll deadline
// is still live must surface as a tool error ("poll stage wait"), NOT a
// fabricated status and NOT the fast-path "read stage wait" error. The fast-path
// read (read 1) succeeds unsettled; the flip arms a 500 on read 2 (the first
// poll read) so the failure lands mid-loop with pollCtx.Err()==nil (a large
// TimeoutSeconds keeps the deadline live), exercising the branch that
// TestAwaitStage_TransportErrorSurfaces (fast path) and
// TestAwaitStage_TimeoutIsResumable (deadline-hit disambiguation) do not.
func TestAwaitStage_PollTransportErrorSurfaces(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	// Arm the 500 on the SECOND read (the first poll read), not the first: the
	// flip runs under fb.mu before the handler reads the status, so setting the
	// override here makes read 2 fail while read 1 (fast path) already succeeded.
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 2 {
			fb.stageWaitStatusByStageID[sid] = 500
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// Large timeout so the deadline stays live when the mid-poll read fails —
	// this routes through the transport-error return, not the pollCtx.Err()
	// resumable-timeout branch.
	_, _, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err == nil {
		t.Fatal("expected a mid-poll transport error to surface")
	}
	if !strings.Contains(err.Error(), "poll stage wait") {
		t.Errorf("error should name the failed poll read (poll stage wait), not a fabricated status; got %q", err.Error())
	}
	if strings.Contains(err.Error(), "read stage wait") {
		t.Errorf("error should be the mid-poll error, not the fast-path read error; got %q", err.Error())
	}
}

// TestAwaitStage_PerCallWaitStaysUnderClientTimeout asserts the ?wait value
// observed ON THE WIRE never exceeds the INDEPENDENT LITERAL bound 15 — NOT
// awaitStagePerCallWaitSeconds, which would move the bound WITH the constant and
// make the comparison unfalsifiable (raise the constant to 30 and `w > constant`
// can never fire). The literal 15 is strictly under the apiClient short-client's
// 30s timeout, so a held long-poll can never race that deadline; raising the
// constant to 30 — the exact regression this guards — drives the wire value to
// 30 and fails `w > 15`. The test also asserts at least one poll read carried
// wait>0 (the long-poll path was taken), and separately pins the constant itself
// at 15. (The integration test at backend/internal/integration/mcp is the
// cross-package control that CANNOT reference the constant; this unit test now
// stands on the same independent literal so it holds on a host without Docker.)
func TestAwaitStage_PerCallWaitStaysUnderClientTimeout(t *testing.T) {
	t.Parallel()
	// Separately pin the constant so a change to it is loud here too — this is a
	// named pin, distinct from the wire-value bound below which does NOT depend
	// on it.
	if awaitStagePerCallWaitSeconds != 15 {
		t.Errorf("awaitStagePerCallWaitSeconds = %d, want 15 (must stay strictly under the apiClient's 30s client timeout)", awaitStagePerCallWaitSeconds)
	}

	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled", out.Status)
	}
	fb.mu.Lock()
	waits := append([]int(nil), fb.stageWaitWaitsByStageID[stageID]...)
	fb.mu.Unlock()
	if len(waits) < 2 {
		t.Fatalf("observed %d stage reads, want >= 2 (fast path + at least one poll)", len(waits))
	}
	sawPoll := false
	for i, w := range waits {
		// Bound against the LITERAL 15, not awaitStagePerCallWaitSeconds: an
		// independent literal is the only form that goes red when the constant is
		// raised to 30 (which would let a held long-poll race the apiClient's 30s
		// client timeout and surface as a transport error).
		if w > 15 {
			t.Errorf("read[%d] ?wait = %d on the wire, want <= 15 (strictly under the apiClient's 30s client timeout)", i, w)
		}
		if w > 0 {
			sawPoll = true
		}
	}
	if !sawPoll {
		t.Error("no read carried ?wait>0 — the long-poll path was never exercised")
	}
}

// --- heartbeat (opt-in) ---

// TestAwaitStage_NoHeartbeatWithoutToken is the MCP opt-in proof: a real
// CallTool with NO progressToken receives ZERO notifications and reports
// heartbeat=false, even though the wait polls (the stage settles mid-poll so
// ticks that COULD emit occur). Deleting the progressToken nil-guard so a
// heartbeat is emitted without a token fails the notes==0 assertion.
func TestAwaitStage_NoHeartbeatWithoutToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 4, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, r)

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

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fishhawk_await_stage",
		Arguments: map[string]any{"run_id": runID.String(), "stage": "implement", "timeout_seconds": 5},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	raw, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	}
	if !strings.Contains(string(raw), `"status":"settled"`) {
		t.Errorf("no-token result should still resolve settled; got %s", raw)
	}
	if !strings.Contains(string(raw), `"heartbeat":false`) {
		t.Errorf("no-token result should report heartbeat=false; got %s", raw)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if notes != 0 {
		t.Errorf("received %d progress notifications with no progressToken; want 0 (opt-in)", notes)
	}
}

// TestAwaitStage_HeartbeatFailureDoesNotFailWait proves a heartbeat whose
// NotifyProgress FAILS (a closed session) is swallowed — the wait still
// resolves settled.
func TestAwaitStage_HeartbeatFailureDoesNotFailWait(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 3, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	sess := errNotifySession(t)
	req := &mcp.CallToolRequest{
		Session: sess,
		Params:  &mcp.CallToolParamsRaw{Name: "fishhawk_await_stage"},
	}
	req.Params.SetProgressToken("err-tok")

	_, out, err := r.awaitStage(context.Background(), req, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage returned error despite a swallowed notify failure: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled — the wait must resolve despite notify errors", out.Status)
	}
}

// TestAwaitStage_SuppliedTokenRaisesCapAndEmits is the mode-1 heartbeat proof at
// the real MCP boundary: a call carrying a progressToken reports heartbeat=true
// + the raised 7200 cap and receives at least one keep-alive.
func TestAwaitStage_SuppliedTokenRaisesCapAndEmits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	var reads atomic.Int64
	fb.stageWaitFlip = func(sid uuid.UUID, _ int) {
		// Settle only after a few reads so heartbeats are emitted first.
		if sid == stageID && reads.Add(1) == 4 {
			env := fb.stageWaitByStageID[sid]
			env.State = "succeeded"
			env.Terminal = true
			fb.stageWaitByStageID[sid] = env
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, r)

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
		Name:      "fishhawk_await_stage",
		Arguments: map[string]any{"run_id": runID.String(), "stage": "implement", "timeout_seconds": 5},
	}
	params.SetProgressToken("stage-tok-1")
	res, err := clientSession.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	raw, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatalf("marshal StructuredContent: %v", merr)
	}
	if !strings.Contains(string(raw), `"heartbeat":true`) {
		t.Errorf("supplied-token result should report heartbeat=true; got %s", raw)
	}
	if !strings.Contains(string(raw), `"timeout_cap_seconds":7200`) {
		t.Errorf("supplied-token result should report timeout_cap_seconds=7200; got %s", raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) == 0 {
		t.Fatal("expected at least one keep-alive heartbeat with a supplied progressToken")
	}
	for i, n := range notes {
		if n.ProgressToken != "stage-tok-1" {
			t.Errorf("notification[%d] progressToken = %v, want stage-tok-1", i, n.ProgressToken)
		}
		if !strings.HasPrefix(n.Message, `await_stage: waiting for stage "implement"`) {
			t.Errorf("notification[%d] message = %q, want the awaitStageProgressMessage text", i, n.Message)
		}
	}
}

// --- second release condition: a pending mid-stage scope amendment (#2588) ---

// seedAmendment appends one scope-amendment row for (runID, stageID) with the
// given status to the fake's list fixture and returns its id.
func seedAmendment(fb *fakeBackend, runID, stageID uuid.UUID, status string, paths ...string) uuid.UUID {
	amendmentID := uuid.New()
	p := make([]ScopeAmendmentPath, 0, len(paths))
	for _, path := range paths {
		p = append(p, ScopeAmendmentPath{Path: path, Operation: "modify"})
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.amendmentsByRun[runID] = append(fb.amendmentsByRun[runID], ScopeAmendmentItem{
		ID:      amendmentID.String(),
		RunID:   runID.String(),
		StageID: stageID.String(),
		Paths:   p,
		Reason:  "the coupled registration table must change too",
		Status:  status,
	})
	return amendmentID
}

func amendmentReads(fb *fakeBackend, runID uuid.UUID) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.amendmentsReadsByRun[runID]
}

// TestAwaitStage_ReleasesOnPendingAmendmentMidPoll is the #2588 done-means: an
// implement stage that stays `running` (filing an amendment does NOT park it)
// files a mid-stage amendment, and the armed wait releases with
// amendment_pending — carrying the row and a pre-filled decide next_step — well
// inside the timeout, instead of holding until the agent's ~15-minute window has
// elapsed and the request has expired undecided. This is the assertion the
// pre-#2588 code fails.
func TestAwaitStage_ReleasesOnPendingAmendmentMidPoll(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	// The stage NEVER settles. The amendment appears at the second list read
	// (read 1 is the fast-path probe, read 2 the first poll tick), so the
	// release can only come from the poll-loop probe.
	var amendmentID uuid.UUID
	fb.amendmentsFlip = func(rid uuid.UUID, reads int) {
		if rid == runID && reads == 2 {
			amendmentID = uuid.New()
			fb.amendmentsByRun[rid] = append(fb.amendmentsByRun[rid], ScopeAmendmentItem{
				ID:      amendmentID.String(),
				RunID:   rid.String(),
				StageID: stageID.String(),
				Paths: []ScopeAmendmentPath{
					{Path: "backend/internal/mcpserver/tools_test.go", Operation: "modify"},
					{Path: "docs/new.md", Operation: "create"},
				},
				Reason: "the coupled registration table must change too",
				Status: "pending",
			})
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	// A large timeout: if the amendment did not release the wait this would run
	// to the deadline, so a prompt return IS the proof.
	started := time.Now()
	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending", out.Status)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("wait took %s; it must release well before the agent's ~15-minute amendment window", elapsed)
	}
	if out.Terminal {
		t.Error("Terminal = true, want false — the stage has NOT settled, only the wait released")
	}
	if out.State != "running" {
		t.Errorf("State = %q, want the raw running state", out.State)
	}
	if out.PendingAmendment == nil {
		t.Fatal("PendingAmendment = nil; the amendment row must ride out so no second lookup is needed")
	}
	if out.PendingAmendment.ID != amendmentID.String() {
		t.Errorf("PendingAmendment.ID = %q, want %s", out.PendingAmendment.ID, amendmentID)
	}
	if len(out.PendingAmendment.Paths) != 2 || out.PendingAmendment.Paths[1].Path != "docs/new.md" {
		t.Errorf("PendingAmendment.Paths = %+v, want the two requested paths", out.PendingAmendment.Paths)
	}
	if out.PendingAmendment.Reason != "the coupled registration table must change too" {
		t.Errorf("PendingAmendment.Reason = %q, want the agent's reason echoed", out.PendingAmendment.Reason)
	}
	if out.NextStep == nil {
		t.Fatal("NextStep = nil; the decide call must be pre-filled so the operator acts in one hop")
	}
	if out.NextStep.Action != "fishhawk_decide_scope_amendment" {
		t.Errorf("NextStep.Action = %q, want fishhawk_decide_scope_amendment", out.NextStep.Action)
	}
	if got := out.NextStep.Params["run_id"]; got != runID.String() {
		t.Errorf("NextStep.Params[run_id] = %q, want %s", got, runID)
	}
	if got := out.NextStep.Params["amendment_id"]; got != amendmentID.String() {
		t.Errorf("NextStep.Params[amendment_id] = %q, want %s", got, amendmentID)
	}
	// Post-#2601 contract: the message frames a lapsed window as an EXPIRY, not a
	// denial. Require the amendment id AND an expiry marker, and assert the
	// retired "as if denied" wording is ABSENT.
	if !strings.Contains(strings.ToLower(out.Message), "expire") || !strings.Contains(out.Message, amendmentID.String()) {
		t.Errorf("message should name the amendment id and the expiry framing; got %q", out.Message)
	}
	if strings.Contains(strings.ToLower(out.Message), "as if denied") {
		t.Errorf("message must not carry the retired proceed-as-denied wording; got %q", out.Message)
	}
}

// TestAwaitStage_ReleasesOnAmendmentAlreadyPendingAtArmTime covers the FAST
// PATH probe: an operator whose wait timed out re-arms it against an amendment
// that is ALREADY pending, and it must release immediately rather than after a
// poll interval. Proven by the ?wait values on the wire: every stage read
// carries wait=0 (the arm read + the settledness re-check), so no poll tick
// (which issues ?wait=15) was ever taken.
func TestAwaitStage_ReleasesOnAmendmentAlreadyPendingAtArmTime(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	amendmentID := seedAmendment(fb, runID, stageID, "pending", "backend/internal/mcpserver/onboarding.go")
	r := newResolver(srv, nil)
	// A poll interval long enough that a tick would never fire inside the test:
	// releasing at all is proof the FAST-PATH probe fired.
	r.reviewPollInterval = 30 * time.Second

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending on the fast path", out.Status)
	}
	if out.PendingAmendment == nil || out.PendingAmendment.ID != amendmentID.String() {
		t.Fatalf("PendingAmendment = %+v, want the seeded amendment %s", out.PendingAmendment, amendmentID)
	}
	fb.mu.Lock()
	waits := append([]int(nil), fb.stageWaitWaitsByStageID[stageID]...)
	fb.mu.Unlock()
	// Two stage reads: the arm read, then the settledness re-check the
	// amendment release performs before resolving. Neither is a poll tick.
	if len(waits) != 2 {
		t.Errorf("stage reads = %d (%v), want 2 (arm read + settledness re-check)", len(waits), waits)
	}
	for i, w := range waits {
		if w > 0 {
			t.Errorf("read[%d] ?wait = %d; a fast-path release must take no poll tick (which issues ?wait=15)", i, w)
		}
	}
	if got := amendmentReads(fb, runID); got != 1 {
		t.Errorf("amendment list reads = %d, want 1 (one probe, not a loop)", got)
	}
}

// TestAwaitStage_SettledStageWinsOverPendingAmendment pins the ORDERING: the
// settled check runs before the amendment probe, so a stage that has settled
// with an amendment still pending resolves `settled`, never amendment_pending.
//
// The status assertion alone does NOT discriminate the ordering — the release's
// own settledness re-check (see the interleaving test below) would recover
// `settled` even with the probe moved first. The ordering is pinned on the
// observable it uniquely controls: a settled stage costs ZERO amendment-list
// reads, because the wait short-circuits before the probe. Moving the probe
// above the sw.Terminal check drives that count to 1.
func TestAwaitStage_SettledStageWinsOverPendingAmendment(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "succeeded", true)
	seedAmendment(fb, runID, stageID, "pending", "docs/whatever.md")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled — settledness wins over a pending amendment", out.Status)
	}
	if out.PendingAmendment != nil {
		t.Errorf("PendingAmendment = %+v, want nil on the settled resolve", out.PendingAmendment)
	}
	if got := amendmentReads(fb, runID); got != 0 {
		t.Errorf("amendment list reads = %d, want 0 — a settled stage must short-circuit BEFORE the probe", got)
	}
}

// TestAwaitStage_SettledDuringAmendmentProbeWinsTheRace drives the
// INTERLEAVING the pre-seeded settled-wins test above cannot discriminate: the
// stage reads NON-TERMINAL when the wait checks it, and SETTLES while the
// amendment-list read is in flight. Ordering alone does not deliver
// "settledness always wins" here — the release must re-check settledness after
// the probe finds a pending amendment and prefer settled. Deleting that
// re-check makes this return amendment_pending for a stage that has in fact
// settled.
func TestAwaitStage_SettledDuringAmendmentProbeWinsTheRace(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedAmendment(fb, runID, stageID, "pending", "docs/whatever.md")
	// The stage settles DURING the first amendment-list read: the flip runs
	// under fb.mu inside that handler, after the wait's own stage read already
	// reported running. The list still returns the pending amendment.
	fb.amendmentsFlip = func(rid uuid.UUID, reads int) {
		if rid == runID && reads == 1 {
			env := fb.stageWaitByStageID[stageID]
			env.State = "succeeded"
			env.Terminal = true
			fb.stageWaitByStageID[stageID] = env
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled — a stage that settled while the amendment list was in flight must not surface as amendment_pending", out.Status)
	}
	if out.State != "succeeded" || !out.Terminal {
		t.Errorf("State/Terminal = %q/%v, want succeeded/true from the re-check read", out.State, out.Terminal)
	}
	if out.PendingAmendment != nil {
		t.Errorf("PendingAmendment = %+v, want nil on the settled resolve", out.PendingAmendment)
	}
}

// TestAwaitStage_AmendmentReleaseSurvivesReCheckReadFailure covers the
// settledness re-check's own failure branch: when the re-read fails, the
// amendment release still stands (a pending amendment is KNOWN to exist;
// settledness merely could not be confirmed) rather than failing the wait or
// dereferencing a nil envelope.
func TestAwaitStage_AmendmentReleaseSurvivesReCheckReadFailure(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	amendmentID := seedAmendment(fb, runID, stageID, "pending", "docs/whatever.md")
	// Arm a 500 on the settledness RE-CHECK read (stage read 2): the arm read
	// (read 1) already succeeded, so the failure lands only on the re-check.
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 2 {
			fb.stageWaitStatusByStageID[sid] = 500
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage returned an error despite a best-effort re-check failure: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending — a failed re-check leaves the amendment release in charge", out.Status)
	}
	if out.PendingAmendment == nil || out.PendingAmendment.ID != amendmentID.String() {
		t.Fatalf("PendingAmendment = %+v, want the seeded amendment %s", out.PendingAmendment, amendmentID)
	}
}

// TestAwaitStage_AmendmentMessageWithNoPaths covers the message's own degrade
// branch: a row carrying no paths must render "(no paths listed)" rather than a
// dangling "for ." — the message is what the operator reads to decide.
func TestAwaitStage_AmendmentMessageWithNoPaths(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	// Seeded with NO paths by construction (the variadic is empty), so the red
	// lands on the message assertion, not on fixture setup.
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedAmendment(fb, runID, stageID, "pending")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending", out.Status)
	}
	if !strings.Contains(out.Message, "(no paths listed)") {
		t.Errorf("message should degrade to the no-paths placeholder; got %q", out.Message)
	}
}

// TestAwaitStage_DecidedAmendmentDoesNotRelease pins the strict status
// predicate: already-decided (approved / denied) amendments are not actionable
// and must not release a re-armed wait. Deleting the Status=="pending" filter
// makes this release instead of timing out.
func TestAwaitStage_DecidedAmendmentDoesNotRelease(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedAmendment(fb, runID, stageID, "approved", "docs/a.md")
	seedAmendment(fb, runID, stageID, "denied", "docs/b.md")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 3 {
			cancel()
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(ctx, nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout — a DECIDED amendment must not release the wait", out.Status)
	}
}

// TestAwaitStage_LapsedAmendmentDoesNotRelease pins the strict status
// predicate against the #4127 lapsed status: a lapsed amendment on the awaited
// stage is terminal and never approvable (a decide is refused 409
// amendment_lapsed), so it must not release a re-armed wait as
// amendment_pending — the wait resolves on its own deadline instead. Widening
// the Status=="pending" filter to "not approved/denied" makes this release.
func TestAwaitStage_LapsedAmendmentDoesNotRelease(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedAmendment(fb, runID, stageID, "lapsed", "docs/lapsed.md")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 3 {
			cancel()
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(ctx, nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout — a LAPSED amendment must not release the wait", out.Status)
	}
	if out.PendingAmendment != nil {
		t.Errorf("PendingAmendment = %+v, want nil for a lapsed row", out.PendingAmendment)
	}
}

// TestAwaitStage_AmendmentForAnotherStageDoesNotRelease pins the strict
// stage_id predicate: a sibling stage's pending amendment on the SAME run must
// not release this stage's wait. Deleting the StageID equality filter makes
// this release instead of timing out.
func TestAwaitStage_AmendmentForAnotherStageDoesNotRelease(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	siblingID := seedStageWait(fb, runID, "acceptance", "running", false)
	seedAmendment(fb, runID, siblingID, "pending", "docs/sibling.md")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid == stageID && reads == 3 {
			cancel()
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(ctx, nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout — a SIBLING stage's amendment must not release this wait", out.Status)
	}
}

// TestAwaitStage_AmendmentListErrorDoesNotFailTheWait proves the probe is
// best-effort: a 500-ing scope-amendments endpoint must neither fail nor abort
// the wait — the stage still settles mid-poll. Replacing the nil-on-error
// return with a returned error fails this.
func TestAwaitStage_AmendmentListErrorDoesNotFailTheWait(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	fb.amendmentsStatus = 500
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 3, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage returned an error despite a best-effort amendment probe: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled (the poll path stayed in charge through a 500-ing probe)", out.Status)
	}
	if got := amendmentReads(fb, runID); got < 2 {
		t.Errorf("amendment list reads = %d, want >= 2 (the failing probe kept being attempted, not disabled)", got)
	}
}

// TestAwaitStage_RunTerminalStillWinsWhenNoAmendment is the regression pin that
// the ADR-036 backstop is unchanged when the probe finds nothing: the amendment
// probe is inserted BEFORE the backstop, so a probe that swallowed the
// no-amendment case incorrectly (or resolved on it) would shadow run_terminal.
func TestAwaitStage_RunTerminalStillWinsWhenNoAmendment(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "failed"}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "run_terminal" {
		t.Fatalf("Status = %q, want run_terminal (the backstop must still fire when no amendment is pending)", out.Status)
	}
}

// TestAwaitStageToolDescription_NamesAmendmentRelease pins the tool text: the
// verb must advertise its SECOND release condition, and must not imply the
// settled-state set is the only one.
func TestAwaitStageToolDescription_NamesAmendmentRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, srv := newFakeBackend(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, newResolver(srv, nil))

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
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

	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "fishhawk_await_stage" {
			desc = tool.Description
			break
		}
	}
	if desc == "" {
		t.Fatal("fishhawk_await_stage not registered")
	}
	lower := strings.ToLower(desc)
	for _, want := range []string{
		"two release conditions",
		"amendment_pending",
		"expires",
		"does not park the stage",
	} {
		if !strings.Contains(lower, want) {
			t.Errorf("await_stage description must carry %q; got:\n%s", want, desc)
		}
	}
	// The late-decision recovery is QUALIFIED, not removed (#4127): it holds
	// unless the stage succeeded, was cancelled or superseded, or the run
	// succeeded or was cancelled (a failed stage or failed run stays
	// recoverable), and a lapse is named with its 409. Whitespace is collapsed so the description's line wrapping does
	// not decide the match.
	flat := strings.Join(strings.Fields(lower), " ")
	for _, want := range []string{
		"a late decision is still honored on a fishhawk_retry_stage of the same stage unless the stage succeeded, was cancelled or superseded, or the run succeeded or was cancelled, which lapses it",
		"a failed stage or failed run stays recoverable",
		"amendment_lapsed",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("await_stage description must carry %q; got:\n%s", want, desc)
		}
	}
	// The retired proceed-as-denied wording must be gone from the operator-facing
	// tool description (#2601 / #2617).
	if strings.Contains(lower, "as if denied") {
		t.Errorf("await_stage description must not carry the retired 'as if denied' wording; got:\n%s", desc)
	}
}

// TestAwaitStageProgressMessage pins the pure heartbeat-message helper.
func TestAwaitStageProgressMessage(t *testing.T) {
	got := awaitStageProgressMessage("implement", 12*time.Second)
	if got != `await_stage: waiting for stage "implement" to settle; elapsed 12s` {
		t.Errorf("awaitStageProgressMessage = %q", got)
	}
}

// --- fix-up recovery marker on the settled response (E68.31 / #3081) ---

// TestAwaitStage_SettledCarriesFixupRecoveryMarker is the DONE-MEANS assertion
// on the shipped await_stage response: an implement stage whose latest fix-up
// pass FAILED and was recovered settles as `succeeded` — true of the stage,
// misleading about the fix-up — so the response must carry the marker on
// stage_wait_status AND repeat its advisory at the top level.
func TestAwaitStage_SettledCarriesFixupRecoveryMarker(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "succeeded", true)
	seedFixupTriggeredAudit(fb, runID, stageID)
	seedFixupRecoveredPayload(fb, runID, stageID, "A", "the fix-up agent exited non-zero")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "implement",
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" || out.State != "succeeded" {
		t.Fatalf("Status/State = %q/%q, want settled/succeeded", out.Status, out.State)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.FixupRecovered == nil {
		t.Fatalf("stage_wait_status.fixup_recovered is absent; want the #3081 marker (status=%+v)", out.StageWaitStatus)
	}
	rec := out.StageWaitStatus.FixupRecovered
	if rec.SourceFailureCategory != "A" {
		t.Errorf("source_failure_category = %q, want A", rec.SourceFailureCategory)
	}
	if rec.SourceFailureReason != "the fix-up agent exited non-zero" {
		t.Errorf("source_failure_reason = %q", rec.SourceFailureReason)
	}
	if !rec.DetailsAvailable {
		t.Error("details_available = false, want true")
	}
	if out.Message == "" {
		t.Error("top-level message is empty; a recovered fix-up must not settle silently")
	}
	if out.Message != rec.Message {
		t.Errorf("top-level message differs from the marker's:\n top: %s\n rec: %s", out.Message, rec.Message)
	}
}

// TestAwaitStage_SucceededFixupCarriesNoMarker is the CONTROL: a fix-up that
// genuinely LANDED writes no stage_fixup_recovered entry, so the settled
// response must be byte-identical to today — no marker, no message.
func TestAwaitStage_SucceededFixupCarriesNoMarker(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "succeeded", true)
	seedFixupTriggeredAudit(fb, runID, stageID)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "implement",
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.StageWaitStatus == nil {
		t.Fatal("stage_wait_status is nil")
	}
	if out.StageWaitStatus.FixupRecovered != nil {
		t.Errorf("fixup_recovered = %+v, want absent for a fix-up that landed", out.StageWaitStatus.FixupRecovered)
	}
	if out.Message != "" {
		t.Errorf("message = %q, want empty on an ordinary settled response", out.Message)
	}
}

// TestAwaitStage_NonImplementStageNeverProbes pins the cost gate: only an
// implement stage can carry a fix-up, so a plan wait must issue NO audit read
// at all. Asserted on the fake's per-category read counters, not on the output
// alone — an output-only assertion would pass even if the probe ran and found
// nothing.
func TestAwaitStage_NonImplementStageNeverProbes(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "plan", "succeeded", true)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "plan",
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.StageWaitStatus != nil && out.StageWaitStatus.FixupRecovered != nil {
		t.Errorf("fixup_recovered = %+v, want absent on a plan stage", out.StageWaitStatus.FixupRecovered)
	}
	fb.mu.Lock()
	triggerReads := fb.perRunAuditCategoryReads[categoryStageFixupTriggered]
	recoveredReads := fb.perRunAuditCategoryReads[categoryStageFixupRecovered]
	fb.mu.Unlock()
	if triggerReads != 0 || recoveredReads != 0 {
		t.Errorf("audit reads on a plan wait = %d trigger / %d recovered, want 0/0 (the probe is implement-only)", triggerReads, recoveredReads)
	}
}

// TestAwaitStage_AuditErrorStillReturnsTheSettledResponse is the operator's
// BINDING CONDITION 3 case, at the boundary where the wait actually happens:
// the audit read fails while the stage settles normally. The whole reason the
// probe is best-effort is that a multi-hour wait must never fail on an
// advisory, so the settled response must come back INTACT with the marker
// simply absent — not an error, not a degraded status.
func TestAwaitStage_AuditErrorStillReturnsTheSettledResponse(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "succeeded", true)
	seedFixupTriggeredAudit(fb, runID, stageID)
	seedFixupRecoveredPayload(fb, runID, stageID, "C", "commit/push onto PR branch failed")
	// The audit endpoint now 500s: the probe cannot read the recovery it would
	// otherwise report.
	fb.mu.Lock()
	fb.perRunAuditStatus = 500
	fb.mu.Unlock()
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(),
		Stage: "implement",
	})
	if err != nil {
		t.Fatalf("awaitStage returned an error on a failing audit read: %v (the probe must be best-effort)", err)
	}
	if out.Status != "settled" || out.State != "succeeded" || !out.Terminal {
		t.Fatalf("settled response degraded: Status/State/Terminal = %q/%q/%v, want settled/succeeded/true", out.Status, out.State, out.Terminal)
	}
	if out.StageID != stageID.String() {
		t.Errorf("StageID = %q, want %s (the settled response must be intact)", out.StageID, stageID)
	}
	if out.StageWaitStatus == nil {
		t.Fatal("stage_wait_status is nil; the settled response must be intact")
	}
	if out.StageWaitStatus.FixupRecovered != nil {
		t.Errorf("fixup_recovered = %+v, want absent when the audit read failed", out.StageWaitStatus.FixupRecovered)
	}
	if out.Message != "" {
		t.Errorf("message = %q, want empty when the marker could not be resolved", out.Message)
	}
}

// TestAwaitStage_MarkerSurvivesTheMidPollSettlePath proves the decoration is
// wired on the POLL path too, not just the fast path: the three settled call
// sites all route through awaitStageSettled, so a stage that settles mid-poll
// carries the marker as well.
func TestAwaitStage_MarkerSurvivesTheMidPollSettlePath(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedFixupTriggeredAudit(fb, runID, stageID)
	seedFixupRecoveredPayload(fb, runID, stageID, "B", "scope drift refused")
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled", out.Status)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.FixupRecovered == nil {
		t.Fatal("fixup_recovered is absent on the mid-poll settle path")
	}
	if out.StageWaitStatus.FixupRecovered.SourceFailureCategory != "B" {
		t.Errorf("source_failure_category = %q, want B", out.StageWaitStatus.FixupRecovered.SourceFailureCategory)
	}
}

// TestAwaitStage_MarkerSurvivesTheBackstopFinalReadPath is the third of the
// four settled call sites: a stage that settles on the run-terminal backstop's
// FINAL read resolves through awaitStageSettled too, so it must carry the
// marker. Without a behavioural case here, a refactor of the backstop back to
// the pure awaitStageSettledOutput would drop the marker silently while patch
// coverage stayed green.
func TestAwaitStage_MarkerSurvivesTheBackstopFinalReadPath(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedFixupTriggeredAudit(fb, runID, stageID)
	seedFixupRecoveredPayload(fb, runID, stageID, "C", "commit/push onto PR branch failed")
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "succeeded"}
	// Read 1 is the fast path (unsettled); read 2 is the backstop's final read,
	// where the stage settles — so the backstop resolves settled, not
	// run_terminal.
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled (the backstop's final read must win)", out.Status)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.FixupRecovered == nil {
		t.Fatal("fixup_recovered is absent on the run-terminal backstop settle path")
	}
	if got := out.StageWaitStatus.FixupRecovered.SourceFailureCategory; got != "C" {
		t.Errorf("source_failure_category = %q, want C", got)
	}
	if out.Message != out.StageWaitStatus.FixupRecovered.Message {
		t.Errorf("top-level message differs from the marker's:\n top: %s\n rec: %s", out.Message, out.StageWaitStatus.FixupRecovered.Message)
	}
}

// TestAwaitStage_MarkerSurvivesTheAmendmentReleaseSettlePath is the fourth
// settled call site: the amendment release's settledness re-check wins the race
// and resolves through awaitStageSettled, so the marker must ride out on that
// path too.
func TestAwaitStage_MarkerSurvivesTheAmendmentReleaseSettlePath(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedFixupTriggeredAudit(fb, runID, stageID)
	seedFixupRecoveredPayload(fb, runID, stageID, "A", "the fix-up agent exited non-zero")
	seedAmendment(fb, runID, stageID, "pending", "docs/whatever.md")
	// The stage settles while the amendment list is in flight, so the release's
	// re-check read finds it terminal and resolves settled.
	fb.amendmentsFlip = func(rid uuid.UUID, reads int) {
		if rid == runID && reads == 1 {
			env := fb.stageWaitByStageID[stageID]
			env.State = "succeeded"
			env.Terminal = true
			fb.stageWaitByStageID[stageID] = env
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled", out.Status)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.FixupRecovered == nil {
		t.Fatal("fixup_recovered is absent on the amendment-release settle path")
	}
	if got := out.StageWaitStatus.FixupRecovered.SourceFailureCategory; got != "A" {
		t.Errorf("source_failure_category = %q, want A", got)
	}
}

// TestDecorateSettledWithFixupRecovery_PairsBlockAndMessage pins the pairing
// rule the four settled call sites share: the structured block and the
// top-level prose are ONE advisory, attached together or not at all. The
// nil-block arm is unreachable through awaitStageSettled today (its builder
// always populates StageWaitStatus), which is exactly why the rule is a pure
// function — a test can hand it the shape the builder cannot produce, so a
// future refactor that makes the field optional is caught rather than silently
// emitting a warning with no block to act on.
func TestDecorateSettledWithFixupRecovery_PairsBlockAndMessage(t *testing.T) {
	t.Parallel()
	rec := &FixupRecovery{Message: "the fix-up pass FAILED", DetailsAvailable: true}

	// No block to attach to: neither half is written.
	bare := decorateSettledWithFixupRecovery(AwaitStageOutput{Status: "settled"}, rec)
	if bare.Message != "" {
		t.Errorf("Message = %q, want empty — the prose must not ship without the block it describes", bare.Message)
	}
	if bare.StageWaitStatus != nil {
		t.Errorf("StageWaitStatus = %+v, want nil (unchanged)", bare.StageWaitStatus)
	}

	// No marker: the settled response is returned untouched.
	none := decorateSettledWithFixupRecovery(AwaitStageOutput{Status: "settled", StageWaitStatus: &StageWaitStatus{}}, nil)
	if none.Message != "" || none.StageWaitStatus.FixupRecovered != nil {
		t.Errorf("a nil marker decorated the response: %+v", none)
	}

	// Both present: both halves are written, and they agree.
	full := decorateSettledWithFixupRecovery(AwaitStageOutput{Status: "settled", StageWaitStatus: &StageWaitStatus{}}, rec)
	if full.StageWaitStatus.FixupRecovered != rec {
		t.Errorf("fixup_recovered = %+v, want the marker", full.StageWaitStatus.FixupRecovered)
	}
	if full.Message != rec.Message {
		t.Errorf("Message = %q, want %q", full.Message, rec.Message)
	}
}

// --- discriminated timeout (E45.91 / #3626) ---

// setStageBudget stamps the per-attempt agent budget fixtures onto an
// ALREADY-SEEDED stage in the fake's stage list — the two fields
// stageWaitStatusFor derives deadline_seconds_remaining from
// (agent_timeout_seconds and the #3335 per-attempt dispatch clock). The
// timestamps are authored inside the fake backend's OWN response payload, so
// there is no Go-vs-Postgres cross-clock comparison here (#3048 does not apply).
func setStageBudget(fb *fakeBackend, runID, stageID uuid.UUID, agentTimeoutSeconds int, dispatchedAt time.Time) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	stages := fb.stagesByRun[runID]
	for i := range stages {
		if stages[i].ID == stageID.String() {
			at := dispatchedAt
			stages[i].AgentTimeoutSeconds = agentTimeoutSeconds
			stages[i].DispatchedAt = &at
			stages[i].StartedAt = &at
		}
	}
	fb.stagesByRun[runID] = stages
}

// TestAwaitStageTimeoutKind_Table pins the PURE classifier over all four inputs
// (#3626). The pointer is exactly the #2540 known-vs-unknown discriminator:
// stageDeadlineRemaining returns nil when the budget could not be resolved and
// CLAMPS an overrun to 0, so only a non-nil ZERO means "exhausted" and nil must
// never be laundered into it.
func TestAwaitStageTimeoutKind_Table(t *testing.T) {
	t.Parallel()
	zero := 0
	remaining := 1800
	cases := []struct {
		name string
		sw   *StageWaitStatus
		want string
	}{
		{"nil block (health read failed)", nil, awaitStageTimeoutKindClientWaitCap},
		{"unknown budget (nil remaining)", &StageWaitStatus{Stage: "implement", Status: "running"}, awaitStageTimeoutKindClientWaitCap},
		{"budget exhausted (remaining 0)", &StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &zero}, awaitStageTimeoutKindStageDeadlineExceeded},
		{"budget remaining", &StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &remaining}, awaitStageTimeoutKindClientWaitCap},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := awaitStageTimeoutKind(tc.sw); got != tc.want {
				t.Errorf("awaitStageTimeoutKind = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAwaitStageTimeoutOutput_MessageVariants pins the SHIPPED response bytes
// for all three timeout messages (#3626). It is the done-means test: a
// comment-only touch of await_stage.go fails it where a presence gate would
// pass.
//
// The binding operator condition is what makes the two client_wait_cap variants
// distinct rather than one message: client_wait_cap must NOT claim the stage is
// healthy. A positive health statement is allowed ONLY where health was actually
// read and showed remaining budget; where the read failed or the budget is
// unresolved the message must say health is UNKNOWN and point at
// fishhawk_get_run_status. A failed read also cannot establish that the STAGE's
// own deadline has not expired, so the UNKNOWN variant must not carry the
// "not the stage's own deadline" denial the health-known variant earns.
func TestAwaitStageTimeoutOutput_MessageVariants(t *testing.T) {
	t.Parallel()
	stageID := uuid.New()
	start := time.Now()
	zero := 0
	remaining := 1800

	exceeded := awaitStageTimeoutOutput("implement", stageID, 600, start, false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &zero})
	healthy := awaitStageTimeoutOutput("implement", stageID, 600, start, false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &remaining})
	unknown := awaitStageTimeoutOutput("implement", stageID, 600, start, false, 600, "", nil)

	for _, out := range []AwaitStageOutput{exceeded, healthy, unknown} {
		if out.Status != "timeout" {
			t.Fatalf("Status = %q, want timeout (the token is deliberately unchanged)", out.Status)
		}
		if !strings.Contains(out.Message, "within 600s") {
			t.Errorf("every variant must report the clamped wait cap: %q", out.Message)
		}
	}

	// stage_deadline_exceeded: names the EXHAUSTED per-attempt agent budget and
	// routes AWAY from a blind re-arm.
	if exceeded.TimeoutKind != awaitStageTimeoutKindStageDeadlineExceeded {
		t.Errorf("TimeoutKind = %q, want %q", exceeded.TimeoutKind, awaitStageTimeoutKindStageDeadlineExceeded)
	}
	for _, want := range []string{"agent budget", "EXHAUSTED", "3600", "fishhawk_get_run_status", "fishhawk_reap_stage", "routing", "ownership", "hosted jobs", "quiescent"} {
		if !strings.Contains(exceeded.Message, want) {
			t.Errorf("stage_deadline_exceeded message missing %q: %q", want, exceeded.Message)
		}
	}
	for _, banned := range []string{"re-call fishhawk_await_stage", "no-op"} {
		if strings.Contains(exceeded.Message, banned) {
			t.Errorf("stage_deadline_exceeded message must NOT tell the operator to simply re-arm (found %q): %q", banned, exceeded.Message)
		}
	}

	// client_wait_cap with health READ: the only variant allowed to state the
	// stage is within its deadline, and it names the budget it observed.
	if healthy.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
		t.Errorf("TimeoutKind = %q, want %q", healthy.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
	}
	for _, want := range []string{"YOUR wait cap expired", "1800", "within its deadline", "re-call fishhawk_await_stage", "no-op"} {
		if !strings.Contains(healthy.Message, want) {
			t.Errorf("client_wait_cap (health known) message missing %q: %q", want, healthy.Message)
		}
	}

	// client_wait_cap with health UNREAD: says UNKNOWN in those words, routes to
	// get_run_status, and makes NO positive health claim.
	if unknown.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
		t.Errorf("TimeoutKind = %q, want %q", unknown.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
	}
	for _, want := range []string{
		"YOUR wait cap expired",
		"stage's OWN\ndeadline also expired is UNKNOWN",
		"does NOT claim the stage is healthy",
		"does NOT rule out that its own deadline has passed",
		"fishhawk_get_run_status",
		"re-call fishhawk_await_stage",
		"no-op",
	} {
		// The message is one line; the want above spans the source wrap, so
		// compare against the unwrapped literal.
		want = strings.ReplaceAll(want, "\n", " ")
		if !strings.Contains(unknown.Message, want) {
			t.Errorf("client_wait_cap (health unknown) message missing %q: %q", want, unknown.Message)
		}
	}
	// "not the stage's own deadline" is the DENIAL the health-known variant
	// earns by reading a positive budget. An unread health cannot establish it,
	// so it must be absent here — this is the assertion the #3626 fix-up adds.
	for _, banned := range []string{"within its deadline", "has NOT failed", "not the stage's own deadline"} {
		if strings.Contains(unknown.Message, banned) {
			t.Errorf("an unread health must make NO positive health claim and NO denial about the stage's own deadline (found %q): %q", banned, unknown.Message)
		}
	}

	if exceeded.Message == healthy.Message || healthy.Message == unknown.Message || exceeded.Message == unknown.Message {
		t.Errorf("the three timeout messages must not be byte-equal:\n exceeded=%q\n healthy=%q\n unknown=%q",
			exceeded.Message, healthy.Message, unknown.Message)
	}
}

// awaitStageTimeoutFixtureSeconds is the CLIENT wait cap the end-to-end #3626
// timeout fixtures arm. It is the smallest value clampAwaitTimeoutHeartbeat
// accepts, and it is deliberately NOT scaled: it is the deadline whose EXPIRY is
// the expected verdict, not a budget anything must complete inside, so a loaded
// host cannot make it flaky. The durations that must DISCRIMINATE — the
// per-attempt dispatch offsets below — go through timescale.D per #1984.
const awaitStageTimeoutFixtureSeconds = 1

// TestAwaitStage_TimeoutKindStageDeadlineExceededEndToEnd drives the REAL
// handler against the fake backend with a stage whose per-attempt agent budget
// is spent while it is still unsettled (#3626). It also catches the subtlest
// available defect: threading the EXPIRED pollCtx into the health probe instead
// of the parent ctx would fail the probe by construction and fall back to
// client_wait_cap with a nil block.
func TestAwaitStage_TimeoutKindStageDeadlineExceededEndToEnd(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	// Exhausted BY CONSTRUCTION: a 1s agent budget dispatched an hour ago, so
	// stageDeadlineRemaining clamps the negative remainder to 0.
	setStageBudget(fb, runID, stageID, 1, time.Now().UTC().Add(-timescale.D(time.Hour)))
	r := newResolver(srv, nil)
	r.reviewPollInterval = timescale.D(25 * time.Millisecond)

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: awaitStageTimeoutFixtureSeconds,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout", out.Status)
	}
	if out.TimeoutKind != awaitStageTimeoutKindStageDeadlineExceeded {
		t.Fatalf("TimeoutKind = %q, want %q (the probe must run on the PARENT ctx, not the expired pollCtx)",
			out.TimeoutKind, awaitStageTimeoutKindStageDeadlineExceeded)
	}
	if out.StageWaitStatus == nil {
		t.Fatalf("StageWaitStatus = nil, want the classified health block")
	}
	if out.StageWaitStatus.DeadlineSecondsRemaining == nil || *out.StageWaitStatus.DeadlineSecondsRemaining != 0 {
		t.Errorf("deadline_seconds_remaining = %v, want a non-nil 0", out.StageWaitStatus.DeadlineSecondsRemaining)
	}
	if out.State != "running" {
		t.Errorf("State = %q, want running (the raw, still-unsettled state)", out.State)
	}
}

// TestAwaitStage_TimeoutKindClientWaitCapEndToEnd is the sibling: the same wait,
// the same expired CLIENT cap, but plenty of per-attempt agent budget left. This
// is the case that is allowed to state the stage is within its deadline, because
// health was actually read.
func TestAwaitStage_TimeoutKindClientWaitCapEndToEnd(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	setStageBudget(fb, runID, stageID, 3600, time.Now().UTC())
	r := newResolver(srv, nil)
	r.reviewPollInterval = timescale.D(25 * time.Millisecond)

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID:          runID.String(),
		Stage:          "implement",
		TimeoutSeconds: awaitStageTimeoutFixtureSeconds,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" || out.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
		t.Fatalf("Status/TimeoutKind = %q/%q, want timeout/%s", out.Status, out.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
	}
	if out.State != "running" {
		t.Errorf("State = %q, want running", out.State)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.DeadlineSecondsRemaining == nil {
		t.Fatalf("StageWaitStatus/deadline_seconds_remaining = %+v, want a known remaining budget", out.StageWaitStatus)
	}
	if *out.StageWaitStatus.DeadlineSecondsRemaining <= 0 {
		t.Errorf("deadline_seconds_remaining = %d, want > 0", *out.StageWaitStatus.DeadlineSecondsRemaining)
	}
	if !strings.Contains(out.Message, "within its deadline") {
		t.Errorf("a READ health showing remaining budget may state the stage is within its deadline: %q", out.Message)
	}
}

// TestAwaitStage_TimeoutHealthProbeFailsOpen is the per-failure-mode table for
// the four degradation branches the #3626 probe introduces. Every one must
// return the RESUMABLE timeout with NO error: a wait held for up to two hours
// must never die on a classification read.
func TestAwaitStage_TimeoutHealthProbeFailsOpen(t *testing.T) {
	cases := []struct {
		name string
		// seed runs after the stage is seeded; it arms the degradation.
		seed func(fb *fakeBackend, runID, stageID uuid.UUID)
		// wantBlock is true when the probe still resolves a classified block
		// (the unresolved-budget row) and false when it yields nothing.
		wantBlock bool
	}{
		{
			name: "ListRunStages 500 at timeout time",
			seed: func(fb *fakeBackend, runID, stageID uuid.UUID) {
				// Fail the SECOND stages read (the probe); the first is
				// resolveStage's and must succeed or the wait never arms.
				fb.stagesFlip = func(id uuid.UUID, callNum int) {
					if id == runID && callNum == 1 {
						fb.stagesStatusByRun[id] = http.StatusInternalServerError
					}
				}
			},
		},
		{
			name: "GetRun 500 at timeout time",
			seed: func(fb *fakeBackend, runID, stageID uuid.UUID) {
				fb.getStatusByID[runID] = http.StatusInternalServerError
			},
		},
		{
			name: "run carries no stage of the awaited type",
			seed: func(fb *fakeBackend, runID, stageID uuid.UUID) {
				fb.stagesFlip = func(id uuid.UUID, callNum int) {
					if id == runID && callNum == 1 {
						fb.stagesByRun[id] = nil
					}
				}
			},
		},
		{
			name: "agent_timeout_seconds unresolved (budget unknown)",
			seed: func(fb *fakeBackend, runID, stageID uuid.UUID) {
				setStageBudget(fb, runID, stageID, 0, time.Now().UTC())
			},
			wantBlock: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			stageID := seedStageWait(fb, runID, "implement", "running", false)
			tc.seed(fb, runID, stageID)
			r := newResolver(srv, nil)
			r.reviewPollInterval = timescale.D(25 * time.Millisecond)

			_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
				RunID:          runID.String(),
				Stage:          "implement",
				TimeoutSeconds: awaitStageTimeoutFixtureSeconds,
			})
			if err != nil {
				t.Fatalf("awaitStage returned an error, want the resumable timeout: %v", err)
			}
			if out.Status != "timeout" {
				t.Fatalf("Status = %q, want timeout", out.Status)
			}
			if out.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
				t.Errorf("TimeoutKind = %q, want %q — an UNKNOWN budget must never be reported as an exceeded deadline",
					out.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
			}
			if tc.wantBlock {
				if out.StageWaitStatus == nil || out.StageWaitStatus.DeadlineSecondsRemaining != nil {
					t.Errorf("StageWaitStatus = %+v, want a block with an UNKNOWN (nil) remaining budget", out.StageWaitStatus)
				}
			} else if out.StageWaitStatus != nil {
				t.Errorf("StageWaitStatus = %+v, want nil (the health read degraded)", out.StageWaitStatus)
			}
			// The binding condition: an unread or unknown health is reported as
			// UNKNOWN and routed at get_run_status, never as a healthy stage.
			for _, want := range []string{"UNKNOWN", "does NOT claim the stage is healthy", "fishhawk_get_run_status"} {
				if !strings.Contains(out.Message, want) {
					t.Errorf("degraded timeout message missing %q: %q", want, out.Message)
				}
			}
		})
	}
}

// TestAwaitStageToolDescription_NamesDiscriminatedTimeout pins the correction on
// the surface an agent reads BEFORE branching (#3626): the tool description must
// say the timeout is the CLIENT's cap, name both kinds, and state that a stage
// blowing its OWN agent deadline arrives settled/failed instead.
func TestAwaitStageToolDescription_NamesDiscriminatedTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, srv := newFakeBackend(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, newResolver(srv, nil))

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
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

	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "fishhawk_await_stage" {
			desc = tool.Description
			break
		}
	}
	if desc == "" {
		t.Fatal("fishhawk_await_stage not registered")
	}
	for _, want := range []string{
		"timeout_kind",
		awaitStageTimeoutKindClientWaitCap,
		awaitStageTimeoutKindStageDeadlineExceeded,
		"KILLED by the runner",
		"not a health claim",
		// The failed-read branch leaves the STAGE's deadline status open (#3626
		// fix-up): the description must not tell an agent the stage's own
		// deadline is intact when nothing read it.
		"deadline status is UNKNOWN",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_await_stage description missing %q", want)
		}
	}
	// The unconditional denial is banned on this surface too: a health read the
	// verb may never have made cannot rule out the stage's own deadline (#3626).
	if strings.Contains(desc, "never the stage's") {
		t.Errorf("fishhawk_await_stage description must not deny the stage's own deadline unconditionally: %q", desc)
	}
}

// --- local concurrency queue (#3964 / ADR-087) ---

// queuedSlotBlock is a server-shaped queued concurrency block; live sets
// waiter_live (nil = the key absent).
func queuedSlotBlock(live *bool) *StageConcurrency {
	return &StageConcurrency{
		Status:     concurrencyStatusAwaitingSlot,
		Group:      "local-implement:h1",
		Limit:      1,
		Position:   1,
		Holders:    []ConcurrencyHolder{{RunID: uuid.NewString(), StageID: uuid.NewString(), Since: time.Now().UTC()}},
		WaiterLive: live,
	}
}

// seedQueuedStageWait seeds an implement stage parked at awaiting_host_dispatch
// (settled per the endpoint) carrying a queued concurrency block.
func seedQueuedStageWait(fb *fakeBackend, runID uuid.UUID, live *bool) uuid.UUID {
	stageID := seedStageWait(fb, runID, "implement", "awaiting_host_dispatch", true)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	env := fb.stageWaitByStageID[stageID]
	env.Concurrency = queuedSlotBlock(live)
	fb.stageWaitByStageID[stageID] = env
	return stageID
}

// TestStageWaitHeldForSlot_Table isolates every conjunct of the hold
// predicate: only a SETTLED awaiting_host_dispatch read whose block is queued
// with waiter_live true holds.
func TestStageWaitHeldForSlot_Table(t *testing.T) {
	t.Parallel()
	holding := queuedSlotBlock(boolPtr(true))
	holding.Status = concurrencyStatusHolding
	cases := []struct {
		name string
		sw   RunStageWait
		want bool
	}{
		{"queued + live holds", RunStageWait{State: "awaiting_host_dispatch", Terminal: true, Concurrency: queuedSlotBlock(boolPtr(true))}, true},
		{"waiter_live false releases", RunStageWait{State: "awaiting_host_dispatch", Terminal: true, Concurrency: queuedSlotBlock(boolPtr(false))}, false},
		{"waiter_live absent releases", RunStageWait{State: "awaiting_host_dispatch", Terminal: true, Concurrency: queuedSlotBlock(nil)}, false},
		{"no block releases", RunStageWait{State: "awaiting_host_dispatch", Terminal: true}, false},
		{"holding block releases", RunStageWait{State: "awaiting_host_dispatch", Terminal: true, Concurrency: holding}, false},
		{"another parked state releases", RunStageWait{State: "awaiting_approval", Terminal: true, Concurrency: queuedSlotBlock(boolPtr(true))}, false},
		{"unsettled read is not held", RunStageWait{State: "awaiting_host_dispatch", Terminal: false, Concurrency: queuedSlotBlock(boolPtr(true))}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sw := tc.sw
			if got := stageWaitHeldForSlot(&sw); got != tc.want {
				t.Errorf("stageWaitHeldForSlot = %v, want %v", got, tc.want)
			}
			if got, want := stageWaitSettled(&sw), sw.Terminal && !tc.want; got != want {
				t.Errorf("stageWaitSettled = %v, want %v", got, want)
			}
		})
	}
}

// TestAwaitStage_HoldsWhileQueuedWithLiveWaiter is the three-phase read
// sequence: queued with a live waiter (settled per the endpoint, but HELD),
// then dispatched once the waiter's admission landed, then succeeded. The wait
// releases only on succeeded. Deleting the hold releases on the first read with
// awaiting_host_dispatch.
func TestAwaitStage_HoldsWhileQueuedWithLiveWaiter(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedQueuedStageWait(fb, runID, boolPtr(true))
	fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
		if sid != stageID {
			return
		}
		env := fb.stageWaitByStageID[sid]
		switch reads {
		case 3:
			env.State, env.Terminal = "dispatched", false
			env.Concurrency = &StageConcurrency{Status: concurrencyStatusHolding, Group: "local-implement:h1", Limit: 1}
		case 5:
			env.State, env.Terminal, env.Concurrency = "succeeded", true, nil
		}
		fb.stageWaitByStageID[sid] = env
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" || out.State != "succeeded" {
		t.Fatalf("Status/State = %q/%q, want settled/succeeded (held through the queue)", out.Status, out.State)
	}
	if got := stageReads(fb, stageID); got < 5 {
		t.Errorf("stage reads = %d, want >= 5 (held through the queued phase)", got)
	}
	if out.Concurrency != nil || out.Message != "" {
		t.Errorf("succeeded release carries Concurrency=%+v Message=%q, want neither", out.Concurrency, out.Message)
	}
}

// TestAwaitStage_ReleasesWhenWaiterGone: a queued stage with NO live waiter
// releases on the fast path as settled, with the raw state, the concurrency
// block and the re-dispatch message; the same goes for a waiter that dies
// mid-hold (live, then stale). A parked awaiting_host_dispatch stage with no
// block keeps today's bare settled release.
func TestAwaitStage_ReleasesWhenWaiterGone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		live      *bool
		staleAt   int // flip waiter_live to false at this read (0 = never)
		block     bool
		wantMsg   bool
		wantReads int
	}{
		{"waiter_live false on the fast path", boolPtr(false), 0, true, true, 1},
		{"waiter_live absent on the fast path", nil, 0, true, true, 1},
		{"waiter dies mid-hold", boolPtr(true), 3, true, true, 3},
		{"no block is a bare parked release", nil, 0, false, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			var stageID uuid.UUID
			if tc.block {
				stageID = seedQueuedStageWait(fb, runID, tc.live)
			} else {
				stageID = seedStageWait(fb, runID, "implement", "awaiting_host_dispatch", true)
			}
			if tc.staleAt > 0 {
				fb.stageWaitFlip = func(sid uuid.UUID, reads int) {
					if sid == stageID && reads == tc.staleAt {
						env := fb.stageWaitByStageID[sid]
						env.Concurrency.WaiterLive = boolPtr(false)
						fb.stageWaitByStageID[sid] = env
					}
				}
			}
			r := newResolver(srv, nil)
			r.reviewPollInterval = 100 * time.Microsecond

			_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
				RunID: runID.String(), Stage: "implement", TimeoutSeconds: 5,
			})
			if err != nil {
				t.Fatalf("awaitStage: %v", err)
			}
			if out.Status != "settled" || out.State != "awaiting_host_dispatch" || !out.Terminal {
				t.Fatalf("Status/State/Terminal = %q/%q/%v, want settled/awaiting_host_dispatch/true", out.Status, out.State, out.Terminal)
			}
			if got := stageReads(fb, stageID); got != tc.wantReads {
				t.Errorf("stage reads = %d, want %d", got, tc.wantReads)
			}
			if !tc.block {
				if out.Concurrency != nil || out.Message != "" {
					t.Errorf("no-block release carries Concurrency=%+v Message=%q, want neither", out.Concurrency, out.Message)
				}
				return
			}
			if out.Concurrency == nil || out.Concurrency.Group != "local-implement:h1" || out.Concurrency.Position != 1 {
				t.Errorf("Concurrency = %+v, want the queued block", out.Concurrency)
			}
			// #3969: the waiter may come from any host-spawn verb, so the
			// message names the fan-out recovery (re-invoke
			// fishhawk_run_children), not only a bare re-dispatch.
			for _, want := range []string{"NO live waiter", "fishhawk_get_run_status", "ownership", "fresh eligible local park", "without competing work", "fishhawk_dispatch_stage", "re-invoke fishhawk_run_children", "fishhawk_run_stage", "fishhawk_drive_run", `"local-implement:h1"`, "position 1"} {
				if tc.wantMsg && !strings.Contains(out.Message, want) {
					t.Errorf("Message missing %q: %q", want, out.Message)
				}
			}
		})
	}
}

// TestAwaitStage_QueuedWithLiveWaiterOnTerminalRunIsRunTerminal: the
// run-terminal backstop's final read goes through the same predicate, so a
// held queued stage on a terminal run resolves run_terminal (it will never be
// admitted) rather than settled.
func TestAwaitStage_QueuedWithLiveWaiterOnTerminalRunIsRunTerminal(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedQueuedStageWait(fb, runID, boolPtr(true))
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "cancelled"}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "run_terminal" {
		t.Fatalf("Status = %q, want run_terminal", out.Status)
	}
}

// TestAwaitStage_HeldQueueDoesNotWinTheAmendmentReCheck: the amendment
// release's settledness re-read goes through the same predicate, so a held
// queued stage does NOT turn a pending amendment into a "settled" release.
func TestAwaitStage_HeldQueueDoesNotWinTheAmendmentReCheck(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedQueuedStageWait(fb, runID, boolPtr(true))
	seedAmendment(fb, runID, stageID, "pending", "backend/internal/mcpserver/onboarding.go")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 30 * time.Second

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending (a held queue is not settled)", out.Status)
	}
}

// TestAwaitStage_HeldQueueTimesOutWithBlockVisible: a queue that never frees
// inside the caller's cap times out resumably, and the timeout's health read
// carries the queue block on stage_wait_status.
func TestAwaitStage_HeldQueueTimesOutWithBlockVisible(t *testing.T) {
	// Sequential (#5817): needs >= 2 stage reads on later poll ticks before a 1s tool-side timeout_seconds deadline.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedQueuedStageWait(fb, runID, boolPtr(true))
	fb.mu.Lock()
	for i := range fb.stagesByRun[runID] {
		fb.stagesByRun[runID][i].Concurrency = queuedSlotBlock(boolPtr(true))
	}
	fb.mu.Unlock()
	fb.getRunByID[runID] = Run{ID: runID.String(), State: "running"}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout (held through the whole cap)", out.Status)
	}
	if got := stageReads(fb, stageID); got < 2 {
		t.Errorf("stage reads = %d, want > 1 (polled while held)", got)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.Concurrency == nil ||
		out.StageWaitStatus.Concurrency.Status != concurrencyStatusAwaitingSlot {
		t.Errorf("timeout StageWaitStatus = %+v, want the queued concurrency block", out.StageWaitStatus)
	}
}

// TestAwaitStageToolDescription_NamesConcurrencyHold pins the #3964 sentence
// in the tool description, and the #3969 widening: the waiter may come from
// any host-spawn verb, and a fan-out child's recovery is re-invoking
// fishhawk_run_children. The old "fishhawk_dispatch_stage started one" claim
// is gone.
func TestAwaitStageToolDescription_NamesConcurrencyHold(t *testing.T) {
	t.Parallel()
	// Collapse the description's line wraps so a phrase is pinned, not its
	// wrap point.
	desc := strings.Join(strings.Fields(awaitStageToolDescription(t)), " ")
	for _, want := range []string{
		"awaiting_concurrency_slot", "waiter_live", "re-dispatch with fishhawk_dispatch_stage",
		"any host-spawn verb", "fishhawk_run_children for a fan-out child", "fresh eligible local park", "ownership",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_await_stage description missing %q", want)
		}
	}
	for _, gone := range []string{"fishhawk_dispatch_stage started one", "a local implement stage that could not get"} {
		if strings.Contains(desc, gone) {
			t.Errorf("fishhawk_await_stage description still carries the pre-#3969 claim %q", gone)
		}
	}
}

// awaitStageToolDescription lists the registered fishhawk_await_stage tool
// over an in-memory MCP session and returns its description.
func awaitStageToolDescription(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	_, srv := newFakeBackend(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, newResolver(srv, nil))
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name == "fishhawk_await_stage" {
			return tool.Description
		}
	}
	t.Fatal("fishhawk_await_stage not registered")
	return ""
}

// --- E72.56 / #4072: the acceptance verdict hold ---

// seedSettledAcceptance seeds a SUCCEEDED acceptance stage whose wait envelope
// carries the given ended_at, plus its stage-scoped acceptance_dispatched
// anchor (seq 10) in the recent-audit window — the shape a fresh settle has
// before the runner's verdict ship lands.
func seedSettledAcceptance(fb *fakeBackend, runID uuid.UUID, endedAt time.Time) uuid.UUID {
	stageID := seedStageWait(fb, runID, "acceptance", "succeeded", true)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	env := fb.stageWaitByStageID[stageID]
	env.EndedAt = &endedAt
	fb.stageWaitByStageID[stageID] = env
	fb.auditByRun[runID] = append(fb.auditByRun[runID], avDispatched(10, stageID.String()))
	return stageID
}

func recentAuditReads(fb *fakeBackend, runID uuid.UUID) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.auditCalledByID[runID]
}

// TestAwaitStage_AcceptanceHoldsForVerdict is the #4072 done-means test: the
// stage settles on the FAST path, but its verdict exists only from audit read
// #3 on, so a wait that released on the settle alone would carry no verdict.
// Counterfactual (run): return the settled output without the hold -> RED
// (acceptance_verdict "", 0 audit reads).
func TestAwaitStage_AcceptanceHoldsForVerdict(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedSettledAcceptance(fb, runID, time.Now().UTC())
	fb.recentAuditFlip = func(id uuid.UUID, reads int) {
		if id == runID && reads == 3 {
			fb.auditByRun[runID] = append([]AuditEntry{avOutcome(11, stageID.String(), "passed")}, fb.auditByRun[runID]...)
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance"})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" || out.State != "succeeded" {
		t.Fatalf("Status/State = %q/%q, want settled/succeeded", out.Status, out.State)
	}
	if out.AcceptanceVerdict != "passed" {
		t.Errorf("acceptance_verdict = %q, want passed (the wait must hold until the verdict lands)", out.AcceptanceVerdict)
	}
	if out.VerdictPending || out.StageWaitStatus.VerdictPending {
		t.Errorf("verdict_pending = %v/%v, want false once the verdict landed", out.VerdictPending, out.StageWaitStatus.VerdictPending)
	}
	if got := recentAuditReads(fb, runID); got < 3 {
		t.Errorf("audit reads = %d, want >= 3 (the hold re-probed until the verdict landed)", got)
	}
}

// TestAwaitStage_AcceptanceVerdictPendingOnCallerCap pins the caller-deadline
// release (binding condition C3, FAST path): the hold is bounded by start + the
// CLAMPED timeout, so a 1s wait inside a 1h window releases at ~1s with
// verdict_pending. Counterfactuals (run): Pending=false on the before-holdUntil
// branch -> RED on the flag; deadline = start + capSeconds -> RED on the
// elapsed bound (the hold runs to the parent ctx's timeout instead).
func TestAwaitStage_AcceptanceVerdictPendingOnCallerCap(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedSettledAcceptance(fb, runID, time.Now().UTC())
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
	defer cancel()
	begin := time.Now()
	_, out, err := r.awaitStage(ctx, nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 1})
	elapsed := time.Since(begin)
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" {
		t.Fatalf("Status = %q, want settled", out.Status)
	}
	if !out.VerdictPending || out.StageWaitStatus == nil || !out.StageWaitStatus.VerdictPending {
		t.Errorf("verdict_pending top/block = %v/%+v, want true/true", out.VerdictPending, out.StageWaitStatus)
	}
	if out.AcceptanceVerdict != "" {
		t.Errorf("acceptance_verdict = %q, want empty", out.AcceptanceVerdict)
	}
	if !strings.Contains(out.Message, "do NOT fishhawk_retry_stage") {
		t.Errorf("message = %q, want the do-not-retry advisory", out.Message)
	}
	if bound := timescale.D(5 * time.Second); elapsed >= bound {
		t.Errorf("await took %v, want < %v (the hold is bounded by the caller's 1s deadline)", elapsed, bound)
	}
}

// TestAwaitStage_AcceptancePollPathCancelReleasesPending is the POLL-path twin
// (binding condition C3): the stage settles mid-poll, so the hold runs under
// pollCtx, which the same caller deadline cancels. The release must be the
// verdict_pending one, never an error or a timeout status.
func TestAwaitStage_AcceptancePollPathCancelReleasesPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "acceptance", "running", false)
	ended := time.Now().UTC()
	fb.mu.Lock()
	env := fb.stageWaitByStageID[stageID]
	env.EndedAt = &ended
	fb.stageWaitByStageID[stageID] = env
	fb.auditByRun[runID] = []AuditEntry{avDispatched(10, stageID.String())}
	fb.mu.Unlock()
	fb.stageWaitFlip = settleStageWaitAt(fb, stageID, 2, "succeeded")
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = time.Hour

	begin := time.Now()
	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 1})
	elapsed := time.Since(begin)
	if err != nil {
		t.Fatalf("awaitStage returned an error on the poll-path hold: %v", err)
	}
	if out.Status != "settled" || out.State != "succeeded" {
		t.Fatalf("Status/State = %q/%q, want settled/succeeded", out.Status, out.State)
	}
	if got := stageReads(fb, stageID); got < 2 {
		t.Fatalf("stage reads = %d, want >= 2 (the stage must settle on the POLL path)", got)
	}
	if !out.VerdictPending {
		t.Errorf("verdict_pending = false, want true on a poll-path release at the caller's deadline")
	}
	if bound := timescale.D(5 * time.Second); elapsed >= bound {
		t.Errorf("await took %v, want < %v", elapsed, bound)
	}
}

// TestAwaitAcceptanceVerdict_CancelledCtxReleasesPending pins the cancelled-
// probe shape directly: a ctx cancelled while the hold is mid-wait (the
// pollCtx-at-the-cap case, with a deadline that would otherwise hold for an
// hour) releases Pending=true promptly. Counterfactual (run): drop the
// ctx.Err() break -> the hold re-probes until the 1h release and the bound
// below fires RED.
func TestAwaitAcceptanceVerdict_CancelledCtxReleasesPending(t *testing.T) {
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := uuid.New()
	fb.auditByRun[runID] = []AuditEntry{avDispatched(10, stageID.String())}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan acceptanceVerdictHold, 1)
	go func() {
		done <- r.awaitAcceptanceVerdict(ctx, runID, stageID, nil, time.Now().Add(time.Hour))
	}()
	select {
	case hold := <-done:
		if !hold.Pending || hold.Verdict != "" || hold.Disposition != "" {
			t.Errorf("hold = %+v, want Pending=true with no verdict on a cancelled ctx", hold)
		}
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("awaitAcceptanceVerdict did not release after its ctx was cancelled")
	}
}

// TestAwaitStage_AcceptanceVerdictMissingAfterWindow pins the confirmed-absence
// release: the stage settled long ago, so the window has closed and ONE probe
// that finds only the anchor releases verdict_pending:false with the
// settled-outcome-unknown recovery. Counterfactuals (run): make
// acceptanceVerdictHoldUntil ignore endedAt -> RED on the read count; force
// Pending=true -> RED on the flag.
func TestAwaitStage_AcceptanceVerdictMissingAfterWindow(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedSettledAcceptance(fb, runID, time.Now().UTC().Add(-time.Hour))
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = 200 * time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.VerdictPending {
		t.Errorf("verdict_pending = true, want false on a confirmed absence past the window")
	}
	li, ri := strings.Index(out.Message, "fishhawk_list_audit"), strings.Index(out.Message, "fishhawk_retry_stage")
	if li < 0 || ri < 0 || li > ri {
		t.Errorf("message = %q, want fishhawk_list_audit then fishhawk_retry_stage", out.Message)
	}
	if got := recentAuditReads(fb, runID); got != 1 {
		t.Errorf("audit reads = %d, want exactly 1 (the window had already closed)", got)
	}
}

// TestAwaitStage_AcceptanceStalePriorAttemptVerdictNotReported pins attempt
// anchoring end to end: a PRIOR attempt's failed outcome sits below the latest
// attempt's dispatch anchor, so it must not be reported as this attempt's
// verdict. Counterfactual (run): anchor case -> continue -> RED (failed).
func TestAwaitStage_AcceptanceStalePriorAttemptVerdictNotReported(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "acceptance", "succeeded", true)
	ended := time.Now().UTC().Add(-time.Hour)
	fb.mu.Lock()
	env := fb.stageWaitByStageID[stageID]
	env.EndedAt = &ended
	fb.stageWaitByStageID[stageID] = env
	fb.auditByRun[runID] = []AuditEntry{avDispatched(12, stageID.String()), avOutcome(11, stageID.String(), "failed")}
	fb.mu.Unlock()
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = 200 * time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.AcceptanceVerdict != "" {
		t.Errorf("acceptance_verdict = %q, want empty (the failed verdict belongs to a PRIOR attempt)", out.AcceptanceVerdict)
	}
}

// TestAwaitStage_AcceptanceNamedDispositionsReleaseImmediately pins that a live
// unshipped or skip marker releases on the FIRST probe with a message naming
// it, even inside a 1h window. Counterfactual (run): treat a Disposition as
// no-verdict -> the wait holds to the 2s cap, reads > 1 and pending -> RED.
func TestAwaitStage_AcceptanceNamedDispositionsReleaseImmediately(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, category string
	}{
		{"unshipped", auditCategoryAcceptanceVerdictUnshipped},
		{"skipped out of scope", auditCategoryAcceptanceSkippedOutOfScope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			stageID := seedSettledAcceptance(fb, runID, time.Now().UTC())
			fb.mu.Lock()
			fb.auditByRun[runID] = append([]AuditEntry{avEntry(tc.category, 11, stageID.String(), map[string]any{})}, fb.auditByRun[runID]...)
			fb.mu.Unlock()
			r := newResolver(srv, nil)
			r.reviewPollInterval = 20 * time.Millisecond
			r.acceptanceVerdictWindow = time.Hour

			_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 2})
			if err != nil {
				t.Fatalf("awaitStage: %v", err)
			}
			if got := recentAuditReads(fb, runID); got != 1 {
				t.Errorf("audit reads = %d, want 1 (a named disposition releases at once)", got)
			}
			if out.VerdictPending {
				t.Error("verdict_pending = true, want false on a named disposition")
			}
			if !strings.Contains(out.Message, tc.category) {
				t.Errorf("message = %q, want it to name %s", out.Message, tc.category)
			}
		})
	}
}

// TestAwaitStage_AcceptanceAuditReadErrorFailsSafe pins the best-effort probe:
// a 500 on the audit read never fails the wait, and an undetermined release is
// verdict_pending (never a claimed outcome-unknown). Counterfactual (run): map
// undetermined to Pending=false -> RED. (There is no error-propagation
// mutation to run: awaitStageSettled has no error return BY CONSTRUCTION.)
func TestAwaitStage_AcceptanceAuditReadErrorFailsSafe(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedSettledAcceptance(fb, runID, time.Now().UTC().Add(-time.Hour))
	fb.mu.Lock()
	fb.auditStatus = http.StatusInternalServerError
	fb.mu.Unlock()
	r := newResolver(srv, nil)
	r.reviewPollInterval = 20 * time.Millisecond
	r.acceptanceVerdictWindow = 200 * time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("awaitStage returned an error on a failing audit read: %v (the probe must be best-effort)", err)
	}
	if out.Status != "settled" || out.State != "succeeded" {
		t.Fatalf("Status/State = %q/%q, want settled/succeeded", out.Status, out.State)
	}
	if !out.VerdictPending {
		t.Error("verdict_pending = false, want true when the audit read could not decide")
	}
}

// TestAwaitStage_NonAcceptanceSettledMakesNoVerdictRead is the cost guard: a
// settled plan / review wait pays ZERO recent-audit reads. Counterfactual
// (run): drop the stageType condition -> the plan wait probes -> RED. (An
// implement stage is caught by the earlier implement case of the switch, so
// it cannot isolate this condition; plan and review can.)
func TestAwaitStage_NonAcceptanceSettledMakesNoVerdictRead(t *testing.T) {
	t.Parallel()
	for _, stageType := range []string{"plan", "review", "implement"} {
		t.Run(stageType, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			runID := uuid.New()
			seedStageWait(fb, runID, stageType, "succeeded", true)
			r := newResolver(srv, nil)
			r.reviewPollInterval = time.Millisecond
			_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: stageType, TimeoutSeconds: 1})
			if err != nil {
				t.Fatalf("awaitStage: %v", err)
			}
			if got := recentAuditReads(fb, runID); got != 0 {
				t.Errorf("recent-audit reads = %d, want 0 on a %s wait", got, stageType)
			}
			if out.VerdictPending || out.AcceptanceVerdict != "" {
				t.Errorf("verdict fields = %v/%q, want absent on a %s wait", out.VerdictPending, out.AcceptanceVerdict, stageType)
			}
		})
	}
}

// TestAwaitStage_AcceptanceFailedMakesNoVerdictRead: only a SUCCEEDED
// acceptance stage holds — a failed one has no verdict to wait for.
// Counterfactual (run): drop the state condition -> RED.
func TestAwaitStage_AcceptanceFailedMakesNoVerdictRead(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "acceptance", "failed", true)
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond
	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if got := recentAuditReads(fb, runID); got != 0 {
		t.Errorf("recent-audit reads = %d, want 0 on a failed acceptance stage", got)
	}
	if out.VerdictPending {
		t.Error("verdict_pending = true, want absent on a failed acceptance stage")
	}
}

// TestAwaitStageToolDescription_NamesAcceptanceVerdictHold pins the operator-
// facing contract in the tool description.
func TestAwaitStageToolDescription_NamesAcceptanceVerdictHold(t *testing.T) {
	t.Parallel()
	desc := awaitStageToolDescription(t)
	for _, want := range []string{"verdict_pending", "acceptance_verdict", "do\nNOT fishhawk_retry_stage"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_await_stage description does not mention %q", want)
		}
	}
}

// TestAwaitStageTimeoutOutput_GatePhaseDeadlineExceededNamesGateBudget pins the
// #4023 gate-phase stage_deadline_exceeded message: it names the GATE budget
// (not the agent budget), says the agent phase already finished, and keeps the
// get_run_status / reap routing with no blind re-arm.
func TestAwaitStageTimeoutOutput_GatePhaseDeadlineExceededNamesGateBudget(t *testing.T) {
	t.Parallel()
	zero := 0
	out := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600,
			Phase: "gate", GateBudgetSeconds: 5400, GateSecondsRemaining: &zero, DeadlineSecondsRemaining: &zero})
	if out.TimeoutKind != awaitStageTimeoutKindStageDeadlineExceeded {
		t.Fatalf("TimeoutKind = %q, want %q", out.TimeoutKind, awaitStageTimeoutKindStageDeadlineExceeded)
	}
	for _, want := range []string{"GATE phase", "agent phase already finished", "gate budget", "5400", "EXHAUSTED",
		"within 600s", "fishhawk_get_run_status", "fishhawk_reap_stage", "routing", "ownership", "hosted jobs", "quiescent"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("gate-phase stage_deadline_exceeded message missing %q: %q", want, out.Message)
		}
	}
	for _, banned := range []string{"agent budget (3600s)", "re-call fishhawk_await_stage", "no-op"} {
		if strings.Contains(out.Message, banned) {
			t.Errorf("gate-phase stage_deadline_exceeded message must not carry %q: %q", banned, out.Message)
		}
	}
}

// TestAwaitStageTimeoutOutput_GatePhaseClientWaitCapNamesPhase pins the healthy
// client_wait_cap message in each phase: the gate phase names the gate budget
// and its remaining; the agent phase names the agent phase; neither claims the
// other budget.
func TestAwaitStageTimeoutOutput_GatePhaseClientWaitCapNamesPhase(t *testing.T) {
	t.Parallel()
	gateRem := 4970
	gate := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600,
			Phase: "gate", GateBudgetSeconds: 5400, GateSecondsRemaining: &gateRem, DeadlineSecondsRemaining: &gateRem})
	if gate.TimeoutKind != awaitStageTimeoutKindClientWaitCap {
		t.Fatalf("gate TimeoutKind = %q, want %q", gate.TimeoutKind, awaitStageTimeoutKindClientWaitCap)
	}
	for _, want := range []string{"GATE phase", "4970s of its gate budget remaining", "within its deadline",
		"YOUR wait cap expired", "re-call fishhawk_await_stage"} {
		if !strings.Contains(gate.Message, want) {
			t.Errorf("gate-phase client_wait_cap message missing %q: %q", want, gate.Message)
		}
	}
	if strings.Contains(gate.Message, "agent budget") {
		t.Errorf("gate-phase client_wait_cap message names the agent budget: %q", gate.Message)
	}

	agentRem := 3000
	agent := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600,
			Phase: "agent", AgentSecondsRemaining: &agentRem, DeadlineSecondsRemaining: &agentRem})
	for _, want := range []string{"it in its agent phase with 3000s of its per-attempt agent budget remaining", "within its deadline"} {
		if !strings.Contains(agent.Message, want) {
			t.Errorf("agent-phase client_wait_cap message missing %q: %q", want, agent.Message)
		}
	}

	zero := 0
	agentExceeded := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600,
			Phase: "agent", AgentSecondsRemaining: &zero, DeadlineSecondsRemaining: &zero})
	if !strings.Contains(agentExceeded.Message, "shows it in its agent phase and its per-attempt agent budget (3600s) is EXHAUSTED") {
		t.Errorf("agent-phase stage_deadline_exceeded message does not name the phase: %q", agentExceeded.Message)
	}
}

// TestAwaitStageTimeoutOutput_LegacyMessagesUnchanged pins that a status with no
// reported phase keeps the pre-#4023 message bytes (no phase wording added).
func TestAwaitStageTimeoutOutput_LegacyMessagesUnchanged(t *testing.T) {
	t.Parallel()
	zero, rem := 0, 1800
	exceeded := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &zero})
	if !strings.Contains(exceeded.Message, "a stage-health read shows its per-attempt agent budget (3600s) is EXHAUSTED") {
		t.Errorf("legacy exceeded message changed: %q", exceeded.Message)
	}
	healthy := awaitStageTimeoutOutput("implement", uuid.New(), 600, time.Now(), false, 600, "running",
		&StageWaitStatus{Stage: "implement", Status: "running", AgentTimeoutSeconds: 3600, DeadlineSecondsRemaining: &rem})
	if !strings.Contains(healthy.Message, "A stage-health read shows 1800s of its per-attempt agent budget remaining (state \"running\")") {
		t.Errorf("legacy healthy message changed: %q", healthy.Message)
	}
	for _, m := range []string{exceeded.Message, healthy.Message} {
		if strings.Contains(m, "phase") {
			t.Errorf("legacy message names a phase: %q", m)
		}
	}
}

// --- campaign-wide amendment release (E86.85 / #4486) ---

// TestAwaitStage_ReleasesOnCampaignAmendmentMidPoll is counterfactual (6)'s
// vehicle: the awaited stage stays running and the run non-terminal, and the
// campaign route returns another run's live amendment only from its SECOND read
// (read 1 is the fast-path probe), so only the tick arm can release it.
func TestAwaitStage_ReleasesOnCampaignAmendmentMidPoll(t *testing.T) {
	// Sequential (#5817): releases only on campaign read 2, a later poll tick before a 3s tool-side timeout_seconds deadline.
	fb, srv := newFakeBackend(t)
	runID, filing := uuid.New(), uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	campaignID := uuid.NewString()
	entry := campaignAmendmentEntry(filing, uuid.New(), "acme/widgets#2", true)
	fb.campaignAmendmentsFunc = func(anchor uuid.UUID, reads int) (runCampaignPendingAmendments, bool) {
		if anchor != runID {
			return runCampaignPendingAmendments{}, false
		}
		cid := campaignID
		resp := runCampaignPendingAmendments{RunID: anchor.String(), CampaignID: &cid}
		if reads >= 2 {
			resp.Items = []campaignPendingAmendment{entry}
		}
		return resp, true
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 3,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" {
		t.Fatalf("Status = %q, want amendment_pending — another campaign run's live amendment must release the wait", out.Status)
	}
	if out.Terminal || out.State != "running" {
		t.Errorf("Terminal/State = %v/%q, want false/running (the awaited stage has not settled)", out.Terminal, out.State)
	}
	if out.PendingAmendment == nil || out.PendingAmendment.ID != entry.Amendment.ID {
		t.Fatalf("PendingAmendment = %+v, want %s", out.PendingAmendment, entry.Amendment.ID)
	}
	if out.PendingAmendmentRunID != filing.String() {
		t.Errorf("pending_amendment_run_id = %q, want the FILING run %s", out.PendingAmendmentRunID, filing)
	}
	if out.PendingAmendmentCampaignID != campaignID {
		t.Errorf("pending_amendment_campaign_id = %q, want %s", out.PendingAmendmentCampaignID, campaignID)
	}
	if out.PendingAmendmentIssueRef != "acme/widgets#2" {
		t.Errorf("pending_amendment_issue_ref = %q, want acme/widgets#2", out.PendingAmendmentIssueRef)
	}
	if out.NextStep == nil || out.NextStep.Action != "fishhawk_decide_scope_amendment" {
		t.Fatalf("NextStep = %+v, want fishhawk_decide_scope_amendment", out.NextStep)
	}
	if out.NextStep.Params["run_id"] != filing.String() || out.NextStep.Params["amendment_id"] != entry.Amendment.ID {
		t.Errorf("NextStep params = %v, want the FILING run %s + amendment %s", out.NextStep.Params, filing, entry.Amendment.ID)
	}
	if !strings.Contains(out.Message, "has NOT released for its own reasons") || !strings.Contains(out.Message, campaignID) {
		t.Errorf("message must say the awaited stage did not release for its own reasons and name the campaign; got %q", out.Message)
	}
	if got := campaignAmendmentReads(fb, runID); got < 2 {
		t.Errorf("campaign reads = %d, want >= 2 (fast path + a tick)", got)
	}
}

// TestAwaitStage_ReleasesOnCampaignAmendmentAtArmTime: the fast-path call
// releases with no poll tick (every stage read carries wait=0).
func TestAwaitStage_ReleasesOnCampaignAmendmentAtArmTime(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID, filing := uuid.New(), uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	entry := campaignAmendmentEntry(filing, uuid.New(), "acme/widgets#2", true)
	seedCampaignAmendments(fb, runID, uuid.NewString(), entry)
	r := newResolver(srv, nil)
	r.reviewPollInterval = 30 * time.Second

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{
		RunID: runID.String(), Stage: "implement", TimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" || out.PendingAmendmentRunID != filing.String() {
		t.Fatalf("Status/run = %q/%q, want amendment_pending on the filing run %s at arm time", out.Status, out.PendingAmendmentRunID, filing)
	}
	fb.mu.Lock()
	waits := append([]int(nil), fb.stageWaitWaitsByStageID[stageID]...)
	fb.mu.Unlock()
	if len(waits) != 2 {
		t.Errorf("stage reads = %d (%v), want 2 (arm read + settledness re-read)", len(waits), waits)
	}
	for i, w := range waits {
		if w > 0 {
			t.Errorf("read[%d] ?wait = %d; a fast-path release takes no poll tick", i, w)
		}
	}
}

// TestAwaitStage_OwnStageAmendmentWinsOverCampaign: the awaited stage's own
// request releases first, with no campaign fields and the awaited run as
// pending_amendment_run_id; the campaign route is never read.
func TestAwaitStage_OwnStageAmendmentWinsOverCampaign(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	ownID := seedAmendment(fb, runID, stageID, "pending", "pkg/own.go")
	seedCampaignAmendments(fb, runID, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true))
	r := newResolver(srv, nil)
	r.reviewPollInterval = 30 * time.Second

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 600})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "amendment_pending" || out.PendingAmendment == nil || out.PendingAmendment.ID != ownID.String() {
		t.Fatalf("Status/amendment = %q/%+v, want amendment_pending on the OWN amendment %s", out.Status, out.PendingAmendment, ownID)
	}
	if out.PendingAmendmentCampaignID != "" || out.PendingAmendmentIssueRef != "" {
		t.Errorf("campaign fields = %q/%q, want empty on the own-stage release", out.PendingAmendmentCampaignID, out.PendingAmendmentIssueRef)
	}
	if out.PendingAmendmentRunID != runID.String() {
		t.Errorf("pending_amendment_run_id = %q, want the awaited run %s", out.PendingAmendmentRunID, runID)
	}
	if got := campaignAmendmentReads(fb, runID); got != 0 {
		t.Errorf("campaign reads = %d, want 0 — the own-stage arm resolves first", got)
	}
}

// TestAwaitStage_CampaignAmendmentOnAwaitedStageIsSkipped: the campaign list
// also carries the awaited stage's own row; the campaign arm skips it because
// the own arm owns it (and keeps its settled-wins re-read), so that row never
// releases through the campaign arm.
func TestAwaitStage_CampaignAmendmentOnAwaitedStageIsSkipped(t *testing.T) {
	// Sequential (#5817): needs >= 2 campaign reads on later poll ticks before a 1s tool-side timeout_seconds deadline.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	seedCampaignAmendments(fb, runID, uuid.NewString(), campaignAmendmentEntry(runID, stageID, "acme/widgets#1", true))
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout — the awaited stage's own row is the own arm's, never the campaign arm's", out.Status)
	}
	if got := campaignAmendmentReads(fb, runID); got < 2 {
		t.Errorf("campaign reads = %d, want >= 2 (the probe ran and found only a skipped row)", got)
	}
}

// TestAwaitStage_SettledWinsOverCampaignAmendment: the stage settles while the
// campaign read is in flight; the re-read prefers settled.
func TestAwaitStage_SettledWinsOverCampaignAmendment(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedStageWait(fb, runID, "implement", "running", false)
	entry := campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true)
	campaignID := uuid.NewString()
	fb.campaignAmendmentsFunc = func(anchor uuid.UUID, reads int) (runCampaignPendingAmendments, bool) {
		if anchor == runID && reads == 1 {
			env := fb.stageWaitByStageID[stageID]
			env.State = "succeeded"
			env.Terminal = true
			fb.stageWaitByStageID[stageID] = env
		}
		cid := campaignID
		return runCampaignPendingAmendments{RunID: anchor.String(), CampaignID: &cid, Items: []campaignPendingAmendment{entry}}, true
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = 100 * time.Microsecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "settled" || out.State != "succeeded" || !out.Terminal {
		t.Fatalf("Status/State/Terminal = %q/%q/%v, want settled/succeeded/true — settledness wins the race", out.Status, out.State, out.Terminal)
	}
	if out.PendingAmendment != nil || out.PendingAmendmentCampaignID != "" {
		t.Errorf("settled release carried amendment fields %+v / %q", out.PendingAmendment, out.PendingAmendmentCampaignID)
	}
}

// TestAwaitStage_NotLiveCampaignAmendmentDoesNotRelease: a pending request on
// a settled stage of another run is listed but never releases.
func TestAwaitStage_NotLiveCampaignAmendmentDoesNotRelease(t *testing.T) {
	// Sequential (#5817): asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	seedCampaignAmendments(fb, runID, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", false))
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout — a not-live amendment must not release", out.Status)
	}
}

// TestAwaitStage_CampaignProbeErrorDoesNotFailTheWait: a 500 from the route
// leaves a resumable timeout, never an error.
func TestAwaitStage_CampaignProbeErrorDoesNotFailTheWait(t *testing.T) {
	// Sequential (#5817): needs >= 2 campaign reads on later poll ticks before a 1s tool-side timeout_seconds deadline.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	seedCampaignAmendments(fb, runID, uuid.NewString(), campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true))
	fb.campaignAmendmentsStatus = http.StatusInternalServerError
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitStage returned an error on a best-effort campaign probe: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want the resumable timeout", out.Status)
	}
	if got := campaignAmendmentReads(fb, runID); got < 2 {
		t.Errorf("campaign reads = %d, want >= 2 (the failing probe kept being attempted)", got)
	}
}

// TestAwaitStage_NotInCampaignDoesNotRelease: campaign_id null keeps the wait.
func TestAwaitStage_NotInCampaignDoesNotRelease(t *testing.T) {
	// Sequential (#5817): asserts the timeout of a 1s tool-side timeout_seconds poll deadline.
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	seedStageWait(fb, runID, "implement", "running", false)
	fb.mu.Lock()
	fb.campaignAmendmentsByAnchor[runID] = runCampaignPendingAmendments{RunID: runID.String()}
	fb.mu.Unlock()
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "implement", TimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.Status != "timeout" {
		t.Fatalf("Status = %q, want timeout for a run in no campaign", out.Status)
	}
}

// TestAwaitStageToolDescription_NamesCampaignAmendmentRelease pins the tool
// text for the #4486 release.
func TestAwaitStageToolDescription_NamesCampaignAmendmentRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, srv := newFakeBackend(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0"}, nil)
	registerAwaitStage(server, newResolver(srv, nil))
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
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
	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "fishhawk_await_stage" {
			desc = tool.Description
		}
	}
	flat := strings.Join(strings.Fields(strings.ToLower(desc)), " ")
	if strings.Contains(flat, "fishhawk_await_review, fishhawk_await_audit and fishhawk_run_stage do not carry") {
		t.Error("obsolete audit/review exclusion in await_stage; update tool descriptions, onboarding, runbook, MCP and runner READMEs and driving-a-run")
	}
	for _, want := range []string{
		"campaign-wide amendment release (#4486)",
		"pending_amendment_campaign_id",
		"pending_amendment_run_id names the filing run",
		"decision_live",
		"settledness still wins",
		"fishhawk_await_review", "fishhawk_await_audit", "workspace runs",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("await_stage description must carry %q; got:\n%s", want, desc)
		}
	}
}

// TestAwaitStage_AcceptanceHoldsForScenarioPersist is the tool-level (l): the
// REAL awaitStage over the fake settles on the fast path, the runner verdict is
// visible from probe 1, and the acceptance_scenarios_pushed row lands only from
// probe 2. The release must carry scenarios_persist on BOTH the top level and
// stage_wait_status with the pushed head, plus the static head-advanced
// advisory. Counterfactual (run): restore the 'Verdict != ""' early return ->
// RED (scenarios_persist absent).
func TestAwaitStage_AcceptanceHoldsForScenarioPersist(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runID := uuid.New()
	stageID := seedSettledAcceptance(fb, runID, time.Now().UTC())
	sid := stageID.String()
	fb.mu.Lock()
	fb.auditByRun[runID] = append([]AuditEntry{avRunnerOutcome(11, sid, "passed", time.Now().UTC())}, fb.auditByRun[runID]...)
	fb.mu.Unlock()
	fb.recentAuditFlip = func(id uuid.UUID, reads int) {
		if id == runID && reads == 2 {
			fb.auditByRun[runID] = append([]AuditEntry{avPushed(12, sid, "ed25519")}, fb.auditByRun[runID]...)
		}
	}
	r := newResolver(srv, nil)
	r.reviewPollInterval = time.Millisecond
	r.acceptancePersistWindow = time.Hour

	_, out, err := r.awaitStage(context.Background(), nil, AwaitStageInput{RunID: runID.String(), Stage: "acceptance"})
	if err != nil {
		t.Fatalf("awaitStage: %v", err)
	}
	if out.AcceptanceVerdict != "passed" {
		t.Fatalf("acceptance_verdict = %q, want passed", out.AcceptanceVerdict)
	}
	if out.ScenariosPersist == nil || out.ScenariosPersist.Outcome != scenariosPersistPushed || out.ScenariosPersist.HeadSHA != "head-after-corpus" {
		t.Errorf("scenarios_persist = %+v, want persist_pushed with the pushed head", out.ScenariosPersist)
	}
	if out.StageWaitStatus == nil || out.StageWaitStatus.ScenariosPersist == nil || out.StageWaitStatus.ScenariosPersist.HeadSHA != "head-after-corpus" {
		t.Errorf("stage_wait_status.scenarios_persist = %+v, want the mirrored block", out.StageWaitStatus)
	}
	if !strings.Contains(out.Message, "ADVANCED") {
		t.Errorf("message = %q, want the head-advanced advisory", out.Message)
	}
	if got := recentAuditReads(fb, runID); got < 2 {
		t.Errorf("audit reads = %d, want >= 2 (the hold re-probed for the persist row)", got)
	}
}
