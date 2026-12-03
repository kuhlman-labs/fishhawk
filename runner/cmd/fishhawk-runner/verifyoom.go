package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
)

// The ADR-102 Amendment A2 (#5807) vocabulary for a gate whose memory-bounded
// container the RUNTIME attests was OOM-killed (gateOOMKilled), held in ONE
// place like verifytimeout.go so every gate site renders the same lead,
// trailer, reasons and events.
//
// Classification never reads any of this text (#3448 discipline): every site
// decides on the out-of-band gateOOMKilled disposition / the
// errVerifyGateOOMKilled sentinel. The lead and the trailer are
// operator-facing TEXT only, so a test that prints them cannot steer its own
// red tree to category C. The bound named in every text is the runner's own
// trusted FISHHAWK_GATE_MEMORY configuration, never the tree's output.

// errVerifyGateOOMKilled is the sentinel a committed-tree gate site's error
// carries (alongside gitops.ErrVerifyInfraFailure) when the gate container
// was OOM-killed: distinguishable from a timeout, a refusal and a persistent
// infra signature with errors.Is.
var errVerifyGateOOMKilled = errors.New("verify gate OOM-killed")

// verifyGateOOMKilledLead is the literal every OOM-killed FailureReason /
// error text BEGINS with.
const verifyGateOOMKilledLead = "verify gate OOM-killed"

// diffCoverageNotMeasuredOutcome is the diff_coverage evidence outcome for a
// coverage command whose gate container was OOM-killed: runner-declared from
// the runtime attestation, never from output, and never `failed`.
const diffCoverageNotMeasuredOutcome = "not_measured"

// gateOOMKilledError is the committed-tree gate error for an OOM-attested
// verify. Error() is the message VERBATIM — it begins with
// verifyGateOOMKilledLead, so the recorded failure reason leads with the
// cause — while errors.Is resolves BOTH gitops.ErrVerifyInfraFailure (so
// committedGateFailureCategory / pushFailureCategory read category C) and
// errVerifyGateOOMKilled (so a site can tell it from a timeout).
type gateOOMKilledError struct{ msg string }

func (e *gateOOMKilledError) Error() string { return e.msg }

// Unwrap exposes both sentinels to errors.Is.
func (*gateOOMKilledError) Unwrap() []error {
	return []error{gitops.ErrVerifyInfraFailure, errVerifyGateOOMKilled}
}

// newGateOOMKilledError renders reason (gateOOMKilledReason) followed by the
// gate's output on the next line; an empty output appends nothing.
func newGateOOMKilledError(reason, out string) error {
	if out == "" {
		return &gateOOMKilledError{msg: reason}
	}
	return &gateOOMKilledError{msg: reason + "\n" + out}
}

// gateOOMMemory is the operator's FISHHAWK_GATE_MEMORY bound from the
// process-wide isolation state (nil-safe). gateOOMKilled is only reachable on
// a bounded runner, so `(unset)` is purely defensive.
func gateOOMMemory() string {
	if m := gateIsolation.gateResources().Memory; m != "" {
		return m
	}
	return "(unset)"
}

// gateOOMKilledTrailer renders the runner-authored end-of-output marker
// runGateInContainer appends to an OOM-attested exec's output. It names the
// killed container(s) and the bound and states only what is KNOWN: the output
// above is incomplete, FAIL lines above are real, and their ABSENCE proves
// nothing.
func gateOOMKilledTrailer(memory string, containers []string) string {
	if memory == "" {
		memory = "(unset)"
	}
	return fmt.Sprintf("\n--- fishhawk-runner: gate container OOM-killed, no verdict ---\n"+
		"The container runtime attests that the kernel's out-of-memory killer killed a process in the %s under the runner's memory bound FISHHAWK_GATE_MEMORY=%s (ADR-102 A2). "+
		"The output above is INCOMPLETE. NO verdict was reached: any FAIL/panic lines above are real, but the ABSENCE of FAIL lines proves nothing. "+
		"Recovery: raise or unset FISHHAWK_GATE_MEMORY on the runner host, then retry the stage in place (category C).\n",
		strings.Join(containers, " and "), memory)
}

// gateOOMKilledReason renders the FailureReason / error LEAD for an
// OOM-attested verify gate: it begins with verifyGateOOMKilledLead and names
// the command, the form, FISHHAWK_GATE_MEMORY=<value> and the remedy.
func gateOOMKilledReason(command, form string) string {
	return fmt.Sprintf("%s: %q (%s form) was killed by the kernel's out-of-memory killer inside its gate container under the runner's memory bound FISHHAWK_GATE_MEMORY=%s (the container runtime attested it, ADR-102 A2); the change was NOT judged — raise or unset FISHHAWK_GATE_MEMORY on the runner host, then retry the stage in place",
		verifyGateOOMKilledLead, command, form, gateOOMMemory())
}

// mergeCandidateOOMKilledDetail is the detail after the merge-candidate
// verify_gate_oom_killed reason token.
func mergeCandidateOOMKilledDetail() string {
	return fmt.Sprintf("the gate container was OOM-killed under FISHHAWK_GATE_MEMORY=%s (runtime-attested, ADR-102 A2); the merge candidate was NOT judged — raise or unset FISHHAWK_GATE_MEMORY on the runner host and re-run",
		gateOOMMemory())
}

// diffCoverageOOMKilledReason is the diff_coverage evidence reason for a
// coverage command whose gate container was OOM-killed (outcome
// diffCoverageNotMeasuredOutcome).
func diffCoverageOOMKilledReason(command string) string {
	return fmt.Sprintf("%s: diff-coverage command %q was killed by the kernel's out-of-memory killer inside its gate container under the runner's memory bound FISHHAWK_GATE_MEMORY=%s (runtime-attested, ADR-102 A2); coverage was NOT measured — raise or unset FISHHAWK_GATE_MEMORY on the runner host, then retry the stage in place",
		verifyGateOOMKilledLead, command, gateOOMMemory())
}

// logVerifyGateOOMKilled writes the verify_gate_oom_killed JSONL line a gate
// site emits when its verify execution was OOM-attested, and returns the
// matching trace event for the site to append (mirrors logVerifyGateTimedOut).
func logVerifyGateOOMKilled(logSink io.Writer, cfg config, iteration int, form string) agent.Event {
	memory := gateOOMMemory()
	_, _ = fmt.Fprintf(logSink,
		`{"event":"verify_gate_oom_killed","run_id":%q,"stage_id":%q,"iteration":%d,"form":%q,"memory":%q,"command":%q}`+"\n",
		cfg.runID, cfg.stageID, iteration, form, memory, cfg.verifyCmd)
	return agent.Event{
		Kind: "verify_gate_oom_killed",
		Payload: agent.MakePayload(map[string]any{
			"iteration": iteration,
			"form":      form,
			"memory":    memory,
			"command":   cfg.verifyCmd,
		}),
	}
}
