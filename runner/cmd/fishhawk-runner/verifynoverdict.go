package main

import (
	"encoding/json"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// The committed-tree verify no-verdict declaration (#5812).
//
// A committed-tree verify gate that reached NO verdict — it never executed
// (refused, unavailable, launch_failed), the runner's own deadline killed it
// (timed_out), it could not take the shared verify lock (lock_contended), or
// the container runtime attests its memory-bounded gate container was
// OOM-killed (oom_killed, ADR-102 A2, #5807) — says nothing about the tree. The runner already classifies every one of
// those dispositions category C at its gate sites; this declaration carries
// the SAME out-of-band disposition into the verify_run payload as
// `no_verdict`, so the composer can copy it into
// gate_evidence.verify_runs[].no_verdict and the backend's trace-time policy
// re-evaluation can tell a never-judged gate from a red one without parsing
// the untrusted output.
//
// CROSS-MODULE WIRE CONTRACT: the values below are a CLOSED vocabulary,
// mirrored by backend/internal/server/trace.go, and both sides are pinned to
// the shared golden testdata/wire/verify_no_verdict_values.json. Adding a
// value is a lockstep change on both sides plus the golden.
const (
	noVerdictRefused       = "refused"
	noVerdictUnavailable   = "unavailable"
	noVerdictLaunchFailed  = "launch_failed"
	noVerdictTimedOut      = "timed_out"
	noVerdictLockContended = "lock_contended"
	// noVerdictOOMKilled is the ADR-102 A2 runtime-attested out-of-memory
	// kill (#5807), produced by gateOOMKilled: the runtime's own
	// State.OOMKilled on the memory-bounded gate (or service) container,
	// never the output.
	noVerdictOOMKilled = "oom_killed"
)

// noVerdictWire maps a gate disposition to its no_verdict wire value, or ""
// when the disposition carries a verdict the runner must NOT declare away:
// gateExecuted (the exit code IS the verdict), gateCheckoutRefused (the
// checkout's own module metadata was refused — tree-attributable) and
// gateTempFail (exit 75, already routed by its exit code under the ADR-102
// exit-code contract). Every other disposition is a no-verdict outcome.
func noVerdictWire(d gateDisposition) string {
	switch d {
	case gateRefused:
		return noVerdictRefused
	case gateUnavailable:
		return noVerdictUnavailable
	case gateLaunchFailed:
		return noVerdictLaunchFailed
	case gateTimedOut:
		return noVerdictTimedOut
	case gateLockRefused:
		return noVerdictLockContended
	case gateOOMKilled:
		return noVerdictOOMKilled
	}
	return ""
}

// stampVerifyRunNoVerdict returns ev with `no_verdict` set on its verify_run
// payload when d is a no-verdict disposition (noVerdictWire non-empty) AND the
// payload's outcome is "failed". It is a POST-HOC stamper modelled on
// stampVerifyRunChangeID so verifyRunEvent's many call sites stay untouched;
// runVerifyCommittedTreeEnv is its only production caller.
//
// Every other input is returned unchanged, byte-for-byte: a non-verify_run
// event, a declared-verdict disposition, a non-failed outcome (a no-verdict
// declaration on a pass would contradict the verdict), and a payload that
// cannot be decoded or re-marshalled — a declaration is never worth
// corrupting the event that carries the gate verdict.
func stampVerifyRunNoVerdict(ev agent.Event, d gateDisposition) agent.Event {
	value := noVerdictWire(d)
	if ev.Kind != "verify_run" || value == "" || len(ev.Payload) == 0 {
		return ev
	}
	var fields map[string]any
	if err := json.Unmarshal(ev.Payload, &fields); err != nil || fields == nil {
		return ev
	}
	if outcome, _ := fields["outcome"].(string); outcome != "failed" {
		return ev
	}
	fields["no_verdict"] = value
	raw, err := json.Marshal(fields)
	if err != nil {
		return ev
	}
	ev.Payload = raw
	return ev
}
