package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// The local concurrency-slot waiter (#3964 / ADR-087), the MCP half of the
// host-dispatch queue. When the host-dispatch marker answers 409
// concurrency_slot_queued, every host-spawn verb (fishhawk_dispatch_stage,
// fishhawk_run_stage, fishhawk_drive_run and fishhawk_run_children, #3969)
// spawns nothing and hands the dispatch to ONE in-process waiter per stage,
// through newQueuedSlotSpec and startQueuedSlotWaiter. The waiter re-POSTs the
// marker every concurrencySlotPollInterval ±20% (each POST refreshes the queue
// row's last_seen_at, which is what keeps the stage's place in the FIFO),
// retries once at once after a contended answer, and spawns the runner only
// when the marker admits it. Contract and residuals: README.md § "Local
// concurrency slot waiter".

// concurrencyWaiterCap bounds one waiter's lifetime: three full 60-minute
// implement budgets queued ahead. Package var so tests shrink it.
var concurrencyWaiterCap = 3 * time.Hour

// concurrencySlotPollInterval is the marker re-POST cadence before jitter; it
// mirrors the server's concurrency.WaiterPollInterval (the 409's
// poll_interval_seconds and Retry-After). Package var so tests shrink it.
var concurrencySlotPollInterval = 5 * time.Second

// slotPollJitter is the ± fraction applied to every poll wait, so two waiters
// whose polls collide on the group lock do not stay phase-aligned.
const slotPollJitter = 0.2

// jitteredPoll scales base by a factor in [1-slotPollJitter, 1+slotPollJitter)
// picked by r in [0, 1). Pure so a test pins the bounds.
func jitteredPoll(base time.Duration, r float64) time.Duration {
	return time.Duration(float64(base) * (1 - slotPollJitter + 2*slotPollJitter*r))
}

// randomJitteredPoll is the production slotWaiterSpec.jitter.
func randomJitteredPoll(base time.Duration) time.Duration {
	return jitteredPoll(base, rand.Float64())
}

// newAdmissionNonce mints a slot waiter's admission nonce: random, one per
// waiter, sent on every marker POST it makes.
func newAdmissionNonce() string { return uuid.NewString() }

// The StageConcurrency.Waiter values a queued dispatch reports.
const (
	slotWaiterStarted        = "started"
	slotWaiterAlreadyWaiting = "already_waiting"
)

// slotMarker is the narrow backend surface the waiter uses. *apiClient
// satisfies it; the unit tests use an in-file sequenced fake.
type slotMarker interface {
	HostDispatchStageWithNonce(ctx context.Context, runID, stageID uuid.UUID, nonce string) (*HostDispatchResult, error)
	ReportStageFailureFrom(ctx context.Context, runID, stageID uuid.UUID, expectedState string, expectedExecution int, category, reason, detail string, exitCode int) (*ReapFailureResult, error)
	GetRunStageWait(ctx context.Context, runID, stageID uuid.UUID, waitSeconds int) (*RunStageWait, error)
}

// slotSpawnInputs is what a prepare closure rebuilds at admission: the runner
// binary, argv and env (with the current token).
type slotSpawnInputs struct {
	binary string
	argv   []string
	env    []string
}

// stageExecutionEnv tells the runner which attempt it was started for. The
// runner's name for it is the same (runner/cmd/fishhawk-runner/main.go).
const stageExecutionEnv = "FISHHAWK_STAGE_EXECUTION"

// withStageExecution is env naming admit's attempt. An inherited entry is always
// removed: it names whatever started this process. An admission without a number
// (older backend) adds none.
func withStageExecution(env []string, admit *HostDispatchResult) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); name != stageExecutionEnv {
			out = append(out, kv)
		}
	}
	if n := admit.execution(); n > 0 {
		out = append(out, stageExecutionEnv+"="+strconv.Itoa(n))
	}
	return out
}

// detachedSpawnFunc is the dispatchSpawnDetached signature.
type detachedSpawnFunc func(binary string, argv, env []string, runID, stageID string, report detachedFailureReporter, probe detachedStageStateProbe) (string, error)

// slotWaiterSpec is everything one waiter needs, captured SYNCHRONOUSLY by the
// dispatch call so the goroutine never reads a package seam a test may swap.
type slotWaiterSpec struct {
	runID, stageID uuid.UUID
	// nonce is this waiter's admission nonce (newAdmissionNonce), sent on
	// every marker POST and recorded by the server on the slot it admits. A
	// waiter claims a lost admission only when the holding row carries it;
	// an empty nonce never claims one.
	nonce string
	// contended reports the dispatch call's own queued answer was contended,
	// so the waiter's first poll is the one immediate retry.
	contended bool
	marker    slotMarker
	// prepare rebuilds the spawn inputs AT ADMISSION (never at queue time),
	// so a runner binary or token change while queued is picked up. admit is
	// the 200 marker response that admitted the stage (#3969): the
	// transitioned:true answer, or on the own-lost-admission arm the
	// transitioned:false answer that followed the lost request. Both carry
	// the server's base_branch, so a fan-out child spawns against the
	// ADMITTING response's per-wave re-base (#2363), not its queue-time one.
	prepare func(admit *HostDispatchResult) (slotSpawnInputs, error)
	spawn   detachedSpawnFunc
	// report builds the failure reporter for the attempt admit admitted; nil
	// disables reporting.
	report func(admit *HostDispatchResult) detachedFailureReporter
	probe  detachedStageStateProbe
	cap    time.Duration
	poll   time.Duration
	// jitter maps poll onto one wait (randomJitteredPoll when nil).
	jitter func(time.Duration) time.Duration
	// logf writes the waiter's one-line diagnostics (stderr in production).
	logf func(format string, args ...any)
	// verb is the host-spawn verb that queued the stage, named as the
	// recovery when the waiter stops without admission (startQueuedSlotWaiter
	// sets it). Empty names every host-spawn verb.
	verb string
}

// recoveryVerb names the call that re-queues the stage after this waiter
// stops without admission: the verb that queued it, or every host-spawn verb
// when it is unknown. A fan-out child is re-queued by re-invoking
// fishhawk_run_children, never by a bare fishhawk_dispatch_stage.
func (spec slotWaiterSpec) recoveryVerb() string {
	if spec.verb != "" {
		return "re-invoke " + spec.verb
	}
	return "re-invoke the host-spawn verb that queued it (fishhawk_dispatch_stage, fishhawk_run_stage or fishhawk_drive_run; fishhawk_run_children for a fan-out child)"
}

// newQueuedSlotSpec is the waiter spec every host-spawn verb's queued arm
// builds (#3969). It reads the package knobs (the waiter cap, the poll
// interval) SYNCHRONOUSLY, in the dispatch call, so the waiter goroutine never
// reads a package seam a test may swap; mints the waiter's admission nonce;
// and carries the queued answer's contended flag so the first poll is the one
// immediate retry. prepare runs at admission with the admitting response.
func newQueuedSlotSpec(runID, stageID uuid.UUID, q *concurrencySlotQueuedError, marker slotMarker,
	prepare func(admit *HostDispatchResult) (slotSpawnInputs, error), spawn detachedSpawnFunc,
	report func(admit *HostDispatchResult) detachedFailureReporter, probe detachedStageStateProbe) slotWaiterSpec {
	return slotWaiterSpec{
		runID:     runID,
		stageID:   stageID,
		nonce:     newAdmissionNonce(),
		contended: q.Contended,
		marker:    marker,
		prepare:   prepare,
		spawn:     spawn,
		report:    report,
		probe:     probe,
		cap:       concurrencyWaiterCap,
		poll:      concurrencySlotPollInterval,
		jitter:    randomJitteredPoll,
		logf:      stderrLogf,
	}
}

// startSlotWaiter is the slot-waiter start seam (#3964, shared by every
// host-spawn verb since #3969). Production points at the process-wide
// registry; a verb test stubs it so no waiter goroutine polls the fake
// backend. Read synchronously inside the dispatch call.
var startSlotWaiter = slotWaiters.start

// startQueuedSlotWaiter starts spec's waiter through startSlotWaiter (or
// finds the one already running for the stage) and returns the queued
// answer's StageConcurrency projection with Waiter set, plus the queued
// warning. verb is the host-spawn verb that queued the stage: the warning
// names it as the call to re-invoke if this MCP process exits, and the waiter
// names it if it stops at its cap.
func startQueuedSlotWaiter(q *concurrencySlotQueuedError, spec slotWaiterSpec, verb string) (*StageConcurrency, string) {
	spec.verb = verb
	waiter, _ := startSlotWaiter(spec)
	slot := q.stageConcurrency()
	slot.Waiter = waiter
	warning := fmt.Sprintf(
		"stage queued for this host's local concurrency slot (group %q, limit %d, position %d): %s. NO runner was spawned: "+
			"this session's slot waiter (%s) re-POSTs the host-dispatch marker every %s and spawns the runner DETACHED when the stage is admitted, "+
			"for up to %s. The waiter lives in this MCP process — if it exits the queue row can go stale "+
			"after 60s. Check fishhawk_get_run_status and ownership first. Only for a fresh eligible local park without competing work, re-invoke %s.",
		q.Group, q.Limit, q.Position, q.holderSummary(), waiter, spec.poll, spec.cap, verb)
	if waiter == slotWaiterAlreadyWaiting {
		warning += " " + slotWaiterInputsDroppedNote(verb)
	}
	return slot, warning
}

// slotWaiterInputsDroppedNote is the already_waiting disclosure (#3969): one
// registry serves every host-spawn verb, so the waiter already running for
// the stage spawns it with the FIRST queuing call's prepare closure and spawn
// path, and verb's inputs on this call are dropped.
func slotWaiterInputsDroppedNote(verb string) string {
	return "A slot waiter was ALREADY waiting for this stage in this MCP process, so ITS spawn inputs govern: the stage is spawned on admission " +
		"with the first queuing call's prepare closure and spawn path (its push_and_open_pr, run_children's --parallel-isolate and admitting base branch), " +
		"and the inputs of this " + verb + " call are DROPPED."
}

// liveWaiterHeldNote is the warning a verb returns when liveWaiterOwnsSpawn
// refuses its spawn (#3969). It says the waiter MAY own the spawn, because the
// guard keys on the waiter's hold, not its admission, and names the recovery
// for a waiter that exited without admission.
func liveWaiterHeldNote(verb string) string {
	return "the host-dispatch marker answered transitioned:false while a slot waiter in this MCP process held the stage, so this " + verb + " call spawned NO runner. " +
		"That waiter may own the spawn, but it may also have exited without admission (cap expiry, a terminal refusal, or another session dispatched the stage). " +
		"Check fishhawk_get_run_status and ownership after the waiter exits. Only for a fresh eligible local park without competing work, re-invoke " + verb + ". If the waiter was admitted, ITS spawn inputs govern and the inputs of this " + verb + " call are DROPPED."
}

// slotWaiterRegistry dedupes one waiter per stage per process. It also
// records each stage's last waiter exit against a monotonic exit sequence, so
// heldSince can tell a verb whether a waiter was live at any point in a
// window, including one that spawned and exited inside it (#3969).
type slotWaiterRegistry struct {
	mu     sync.Mutex
	active map[uuid.UUID]chan struct{}
	// seq counts waiter exits; exited maps a stage to the seq of its last
	// waiter exit. One entry per stage ever queued in this process.
	seq    uint64
	exited map[uuid.UUID]uint64
}

// slotWaiters is the process-wide registry.
var slotWaiters = &slotWaiterRegistry{active: map[uuid.UUID]chan struct{}{}, exited: map[uuid.UUID]uint64{}}

// mark opens a heldSince window: it returns the exit sequence now.
func (reg *slotWaiterRegistry) mark() uint64 {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.seq
}

// heldSince reports whether a waiter for stageID is live now, or exited after
// mark, so it was live at some point in the window mark opened.
func (reg *slotWaiterRegistry) heldSince(stageID uuid.UUID, mark uint64) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if _, ok := reg.active[stageID]; ok {
		return true
	}
	return reg.exited[stageID] > mark
}

// exit clears stageID's registry entry, records the exit and closes ch. Every
// waiter exit runs it, so a later start succeeds.
func (reg *slotWaiterRegistry) exit(stageID uuid.UUID, ch chan struct{}) {
	reg.mu.Lock()
	delete(reg.active, stageID)
	reg.seq++
	if reg.exited == nil {
		reg.exited = map[uuid.UUID]uint64{}
	}
	reg.exited[stageID] = reg.seq
	reg.mu.Unlock()
	close(ch)
}

// liveWaiterOwnsSpawn is the double-spawn guard on a verb's marker site
// (#3969): the marker answered 200 and did NOT transition the stage, and a
// slot waiter in this process held the stage at some point since mark. The
// guard keys on that hold, NOT on the waiter's admission: the waiter may own
// the spawn (its admission dispatched the stage), but it may also have exited
// without admission (cap expiry, a terminal refusal, or another session
// dispatched the stage). Without a waiter the caller still needs independent
// authority to spawn (fresh admission or drive's stale recovery).
func liveWaiterOwnsSpawn(res *HostDispatchResult, stageID uuid.UUID, mark uint64) bool {
	if res != nil && res.Transitioned {
		return false
	}
	return slotWaiters.heldSince(stageID, mark)
}

// start launches a waiter for spec.stageID, or reports already_waiting when
// one is live in this process. done closes when the (new or existing) waiter
// exits. Every exit clears the registry entry, so a later start succeeds.
func (reg *slotWaiterRegistry) start(spec slotWaiterSpec) (status string, done <-chan struct{}) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if ch, ok := reg.active[spec.stageID]; ok {
		return slotWaiterAlreadyWaiting, ch
	}
	ch := make(chan struct{})
	reg.active[spec.stageID] = ch
	// DETACHED from the tool call's context: the call returns at once and the
	// waiter outlives it, bounded only by its own cap.
	ctx, cancel := context.WithTimeout(context.Background(), spec.cap)
	go func() {
		defer func() {
			cancel()
			reg.exit(spec.stageID, ch)
		}()
		runSlotWaiter(ctx, spec)
	}()
	return slotWaiterStarted, ch
}

// slotPollOutcome classifies one marker answer.
type slotPollOutcome int

const (
	slotKeepWaiting    slotPollOutcome = iota // queued, or a transient failure
	slotAdmitted                              // 200 transitioned:true — spawn
	slotOtherAdmission                        // 200 transitioned:false — no fresh admission
	slotTerminal                              // any other 4xx — stop, no spawn
)

// classifySlotPoll maps a marker answer onto an outcome. lost reports a
// TRANSPORT error (no HTTP answer at all): the request may have been
// processed and its response lost, so a following transitioned:false must be
// checked against this waiter's own admission. A 5xx is transient but not
// lost. Admission may already have committed before confirmation failed.
// A received 5xx neither creates nor clears evidence of transport loss.
func classifySlotPoll(res *HostDispatchResult, err error) (out slotPollOutcome, lost bool, queued *concurrencySlotQueuedError) {
	if err == nil {
		if res != nil && res.Transitioned {
			return slotAdmitted, false, nil
		}
		return slotOtherAdmission, false, nil
	}
	if q, ok := asConcurrencySlotQueued(err); ok {
		return slotKeepWaiting, false, q
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return slotKeepWaiting, true, nil
	}
	if ae.StatusCode >= 500 || ae.Details["reason"] == "implement_not_finished" {
		return slotKeepWaiting, false, nil // the implement stage was reopened: the stage's turn comes after it
	}
	return slotTerminal, false, nil
}

// runSlotWaiter is the poll loop. ctx carries the cap; each request runs on
// context.WithoutCancel(ctx), so the cap stops POLLING but never cancels an
// in-flight marker POST (whose admission would otherwise be lost with no
// spawn). The apiClient's own timeout bounds each request.
//
// Each wait is spec.poll ±20% (spec.jitter). A CONTENDED queued answer — the
// group lock was held by another admission, so this poll queued without
// deciding — is retried once at once, unless it answered that immediate
// retry itself: the colliding winner's transaction has normally committed by
// then, so a waiter at the head of the queue is admitted instead of losing
// the round (concurrency README § "Admit, step by step", step 7).
func runSlotWaiter(ctx context.Context, spec slotWaiterSpec) {
	reqCtx := context.WithoutCancel(ctx)
	jitter := spec.jitter
	if jitter == nil {
		jitter = randomJitteredPoll
	}
	wait := jitter(spec.poll)
	// retried reports the next (or last) poll is the one immediate retry.
	retried := spec.contended
	if retried {
		wait = 0
	}
	lost := false
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			spec.logf("fishhawk: concurrency slot waiter for run %s stage %s stopped after its %s cap without a confirmed launch. Check fishhawk_get_run_status, ownership and any held slot. Only for a fresh eligible local park without competing work, %s\n",
				spec.runID, spec.stageID, spec.cap, spec.recoveryVerb())
			return
		case <-timer.C:
		}
		res, err := spec.marker.HostDispatchStageWithNonce(reqCtx, spec.runID, spec.stageID, spec.nonce)
		out, wasLost, queued := classifySlotPoll(res, err)
		wait = jitter(spec.poll)
		immediate := queued != nil && queued.Contended && !retried
		retried = immediate
		if immediate {
			wait = 0
		}
		switch out {
		case slotKeepWaiting:
			if queued != nil {
				// A definitive queued answer: the stage was not admitted, so
				// any earlier lost request did not admit it either.
				lost = false
			}
			if wasLost {
				lost = true
			}
			continue
		case slotAdmitted:
			spawnOrRelease(reqCtx, spec, res)
			return
		case slotOtherAdmission:
			if lost && ownLostAdmission(reqCtx, spec) {
				// res is the transitioned:false answer that followed the lost
				// request: the server's idempotent arm carries base_branch too.
				spawnOrRelease(reqCtx, spec, res)
				return
			}
			spec.logf("fishhawk: concurrency slot waiter for run %s stage %s: transitioned:false, ownership unconfirmed, not spawning. Admission may have committed before a 5xx and the slot may still be held. Check fishhawk_get_run_status, routing and liveness\n",
				spec.runID, spec.stageID)
			return
		default:
			spec.logf("fishhawk: concurrency slot waiter for run %s stage %s stopped without spawning: %v\n",
				spec.runID, spec.stageID, err)
			return
		}
	}
}

// ownLostAdmission decides, after a lost response followed by 200
// transitioned:false, whether the stage's admission was THIS waiter's (#3964
// approval condition 3). It reads the stage once and requires all of:
//
//   - state dispatched — a running stage already has a runner, so spawning
//     would double-spawn;
//   - a holding concurrency block whose admission_nonce is this waiter's
//     nonce. The server records the admitting request's nonce on the held
//     row, so another session's admission (on this host or any other) and a
//     direct fishhawk_dispatch_stage admission (which sends no nonce) never
//     match. The host label is NOT used: two sessions on one host share it.
//
// Any read error, missing field or empty nonce answers false. The stage
// can remain dispatched with a held slot. Inspect it before any recovery.
func ownLostAdmission(ctx context.Context, spec slotWaiterSpec) bool {
	if spec.nonce == "" {
		return false
	}
	sw, err := spec.marker.GetRunStageWait(ctx, spec.runID, spec.stageID, 0)
	if err != nil || sw == nil {
		return false
	}
	c := sw.Concurrency
	return sw.State == "dispatched" &&
		c != nil &&
		c.Status == concurrencyStatusHolding &&
		c.AdmissionNonce == spec.nonce
}

// spawnOrRelease rebuilds the spawn inputs from admit, the marker response
// that admitted the stage, and spawns the runner for it. On a prepare or spawn
// failure it submits a conditional category C report. Only a successful
// transition releases the slot through this path.
func spawnOrRelease(ctx context.Context, spec slotWaiterSpec, admit *HostDispatchResult) {
	in, err := spec.prepare(admit)
	if err == nil {
		var report detachedFailureReporter
		if spec.report != nil {
			report = spec.report(admit)
		}
		_, err = spec.spawn(in.binary, in.argv, withStageExecution(in.env, admit), spec.runID.String(), spec.stageID.String(), report, spec.probe)
	}
	if err == nil {
		return
	}
	if rerr := releaseSlotAfterSpawnFailure(ctx, spec.marker, spec.runID, spec.stageID, admit.execution(), "concurrency slot waiter", err); rerr != nil {
		spec.logf("fishhawk: concurrency slot waiter for run %s stage %s: spawn failed after admission (%v) and the conditional category C report failed: %v. Check fishhawk_get_run_status and the slot\n",
			spec.runID, spec.stageID, err, rerr)
		return
	}
	spec.logf("fishhawk: concurrency slot waiter for run %s stage %s: spawn failed after admission (%v); submitted a conditional category C report. Check fishhawk_get_run_status and the slot\n",
		spec.runID, spec.stageID, err)
}

// releaseSlotAfterSpawnFailure submits a report pinned to dispatched. A
// successful HTTP reply can also be a no-op, so callers must verify state.
func releaseSlotAfterSpawnFailure(ctx context.Context, marker slotMarker, runID, stageID uuid.UUID, execution int, source string, spawnErr error) error {
	_, err := marker.ReportStageFailureFrom(ctx, runID, stageID, "dispatched", execution, "C",
		source+": spawn failed after admission: "+spawnErr.Error(), "", 0)
	return err
}

// stderrLogf is the production slotWaiterSpec.logf.
func stderrLogf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format, args...)
}
