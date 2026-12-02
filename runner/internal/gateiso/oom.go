package gateiso

import (
	"fmt"
	"regexp"
	"strings"
)

// ADR-102 Amendment A2 (#5807): the runtime-attested out-of-memory kill.
//
// A memory-bounded gate container (RetainOnExit) is inspected after a
// launched, non-timed-out, non-zero exit for the runtime's OWN
// State.OOMKilled flag — out of band of the gate's untrusted output (#3448).
// This file renders that read and parses its answer; it executes nothing.

// gateContainerNamePattern is the only shape a GATE container name takes
// (NewContainerName). A Postgres service container matches serviceNamePattern.
var gateContainerNamePattern = regexp.MustCompile(`^fishhawk-gate-[0-9a-f]{12}$`)

// OOMKilledInspectArgv renders
//
//	<runtime> <endpoint…> container inspect --format {{.State.OOMKilled}} <name>
//
// bound to the validated socket like every other runtime call. It refuses
// (ErrContainerSpec) a name that is neither a gate container name nor a gate
// service name, so no flag, other container or empty name can ride in.
func OOMKilledInspectArgv(rt Runtime, name string) ([]string, error) {
	if !gateContainerNamePattern.MatchString(name) && !serviceNamePattern.MatchString(name) {
		return nil, fmt.Errorf("%w: container name %q is neither a gate container (%s) nor a gate service (%s)",
			ErrContainerSpec, name, gateContainerNamePattern, serviceNamePattern)
	}
	bin := rt.Kind.Binary()
	if bin == "" {
		return nil, fmt.Errorf("%w: runtime kind %q", ErrContainerSpec, rt.Kind)
	}
	endpoint, err := rt.EndpointArgs()
	if err != nil {
		return nil, err
	}
	argv := append([]string{bin}, endpoint...)
	return append(argv, "container", "inspect", "--format", "{{.State.OOMKilled}}", name), nil
}

// ParseOOMKilled reads the inspect's answer. The runner's aux exec returns
// stdout and stderr combined, so a CLI warning can PRECEDE the value: the
// LAST non-empty trimmed line is the answer and must be exactly `true` or
// `false`. Anything else — empty output, `<no value>`, a different case, two
// tokens, or a warning AFTER the value — is an error, which the caller treats
// as not attested (ADR-102 A2.3: a failed read keeps today's classification).
func ParseOOMKilled(out string) (bool, error) {
	lines := strings.Split(out, "\n")
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			last = t
			break
		}
	}
	switch last {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("unparsable OOMKilled inspect output: last line %q is neither true nor false", last)
}
