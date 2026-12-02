package gateiso

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Gate container resource bounds (E114.9 / #5663). An operator may bound each
// gate container — and each Postgres gate service, under the same values
// (ADR-088 invariant 2's runner ceiling) — with the runtime's cgroup flags
// --memory and --cpus. The flags are the control. The GOMAXPROCS and
// FISHHAWK_TEST_P values the runner derives from a CPU bound (GateEnv) are
// DEFAULTS sized to that bound: code inside the gate can still override them,
// and they never raise a lower value already in the container env
// (WithResourceEnv). Everything here is pure: no exec and no env reads.

// Resources is one exec's optional runtime bounds. The zero value means
// unbounded, and then every argv and the container env stay byte-identical to
// a runner without bounds. Both fields hold the NORMALIZED values ParseMemory
// and ParseCPUs return; BuildArgv and the service argv refuse anything else
// (validate).
type Resources struct {
	// Memory is the --memory value: a positive whole number with an optional
	// lowercase b, k, m or g suffix, at least MinMemoryBytes.
	Memory string
	// CPUs is the --cpus value in canonical decimal form (at most two
	// fractional digits), at least 0.01.
	CPUs string
}

const (
	// MinMemoryBytes is the runtime's smallest accepted --memory (docker's
	// documented 6 MB minimum).
	MinMemoryBytes = 6 * 1024 * 1024
	// DefaultTestParallelism mirrors scripts/test's `${FISHHAWK_TEST_P:-4}`
	// default. A CPU bound's derived FISHHAWK_TEST_P never exceeds it, so a
	// bound only ever LOWERS the gate's `go test -p`. A change to the
	// scripts/test default must change this constant too.
	DefaultTestParallelism = 4
	// TestParallelismEnvKey is the scripts/test variable that sets
	// `go test -p` (the number of test binaries run at once).
	TestParallelismEnvKey = "FISHHAWK_TEST_P"
	// TestOverlapEnvKey is the scripts/test module-lane switch (#5819): "1"
	// runs backend at -p FISHHAWK_TEST_P beside one -p 1 lane of the other
	// go.work modules, "0" runs every module one after another. The runner
	// pins the operator's validated value into every gate (ParseTestOverlap,
	// WithTestOverlapEnv), so an ambient or caller-supplied value never
	// reaches scripts/test.
	TestOverlapEnvKey = "FISHHAWK_TEST_OVERLAP"
	// DefaultTestOverlap is the RUNNER's default, "0": a verify gate runs the
	// sequential loop unless the operator opts in with "1" (operator decision
	// on #5819 after a wall-clock flake in the first overlapped gate and a
	// measured ~10.3 GiB container peak). It deliberately differs from
	// standalone scripts/test, whose lanes stay on unless the value is
	// exactly "0".
	DefaultTestOverlap = "0"
	// goMaxProcsEnvKey is the Go runtime's processor-count variable.
	goMaxProcsEnvKey = "GOMAXPROCS"
	// minCPUs is the smallest accepted --cpus (two fractional digits).
	minCPUs = 0.01
)

// memoryForm and cpusForm are the operator-facing grammar descriptions every
// refusal names.
const (
	memoryForm = "a positive whole number with an optional b, k, m or g suffix, at least 6m, e.g. 6g"
	cpusForm   = "a decimal number of CPUs with at most two fractional digits, at least 0.01, e.g. 4 or 1.5"
)

var (
	memoryPattern = regexp.MustCompile(`^([1-9][0-9]*)([bkmg]?)$`)
	cpusPattern   = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,2})?$`)
)

// memoryUnits maps a memory suffix to its byte multiplier.
var memoryUnits = map[string]uint64{"": 1, "b": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30}

// ParseMemory parses a FISHHAWK_GATE_MEMORY value. Surrounding space is
// trimmed and the suffix lowercased; empty means unbounded ("", nil). A value
// outside the grammar, below MinMemoryBytes, or whose byte count overflows a
// signed 64-bit integer (what the runtime parses it into) is refused with an
// error naming the value and the valid form. It returns the normalized value.
func ParseMemory(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	m := memoryPattern.FindStringSubmatch(v)
	if m == nil {
		return "", fmt.Errorf("memory bound %q refused: want %s", raw, memoryForm)
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return "", fmt.Errorf("memory bound %q refused: the byte count overflows: want %s", raw, memoryForm)
	}
	unit := memoryUnits[m[2]]
	if n > math.MaxInt64/unit {
		return "", fmt.Errorf("memory bound %q refused: the byte count overflows: want %s", raw, memoryForm)
	}
	if n*unit < MinMemoryBytes {
		return "", fmt.Errorf("memory bound %q refused: below the runtime's 6m minimum: want %s", raw, memoryForm)
	}
	return v, nil
}

// ParseCPUs parses a FISHHAWK_GATE_CPUS value. Surrounding space is trimmed;
// empty means unbounded ("", nil). A value outside the grammar or below 0.01
// is refused, and so — when hostCPUs > 0 — is a value above hostCPUs, naming
// both numbers. hostCPUs is the RUNNER host's CPU count, which can exceed a
// container VM's (Docker Desktop): the runtime then refuses the run itself.
// It returns the canonical form (strconv 'f', shortest: "4.00" → "4").
func ParseCPUs(raw string, hostCPUs int) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if !cpusPattern.MatchString(v) {
		return "", fmt.Errorf("cpu bound %q refused: want %s", raw, cpusForm)
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return "", fmt.Errorf("cpu bound %q refused: want %s", raw, cpusForm)
	}
	if f < minCPUs {
		return "", fmt.Errorf("cpu bound %q refused: below 0.01: want %s", raw, cpusForm)
	}
	if hostCPUs > 0 && f > float64(hostCPUs) {
		return "", fmt.Errorf("cpu bound %q refused: above the runner host's %d CPUs", raw, hostCPUs)
	}
	return strconv.FormatFloat(f, 'f', -1, 64), nil
}

// Bounded reports whether either bound is set.
func (r Resources) Bounded() bool {
	return r.Memory != "" || r.CPUs != ""
}

// validate re-applies both grammars and floors (not the host check) to a
// possibly hand-built value, and requires each set field to already be in its
// normalized form, so the value rendered is exactly the value checked.
func (r Resources) validate() error {
	if r.Memory != "" {
		norm, err := ParseMemory(r.Memory)
		if err != nil {
			return err
		}
		if norm != r.Memory {
			return fmt.Errorf("memory bound %q refused: not in normalized form %q", r.Memory, norm)
		}
	}
	if r.CPUs != "" {
		norm, err := ParseCPUs(r.CPUs, 0)
		if err != nil {
			return err
		}
		if norm != r.CPUs {
			return fmt.Errorf("cpu bound %q refused: not in canonical form %q", r.CPUs, norm)
		}
	}
	return nil
}

// Args renders the runtime flags: --memory=<m> then --cpus=<c>, each only when
// set, each one `=` token. Nil when unbounded.
func (r Resources) Args() []string {
	var out []string
	if r.Memory != "" {
		out = append(out, "--memory="+r.Memory)
	}
	if r.CPUs != "" {
		out = append(out, "--cpus="+r.CPUs)
	}
	return out
}

// ParseTestOverlap parses a FISHHAWK_TEST_OVERLAP value (#5819). Surrounding
// space is trimmed, as in ParseCPUs; unset, empty or whitespace-only means
// DefaultTestOverlap ("0", the sequential loop). After trimming, exactly "0" or "1" is returned as
// itself and anything else is refused with an error naming the value, so a
// typo fails runner startup instead of silently picking a loop shape.
func ParseTestOverlap(raw string) (string, error) {
	switch v := strings.TrimSpace(raw); v {
	case "":
		return DefaultTestOverlap, nil
	case "0", "1":
		return v, nil
	default:
		return "", fmt.Errorf("test overlap %q refused: want 0 or 1", raw)
	}
}

// WithTestOverlapEnv returns a copy of env with TestOverlapEnvKey=v applied
// drop-then-append, so the key occurs exactly once, last, and the runner's
// value wins over any inherited or extra value. An empty v returns an
// unchanged copy. It never mutates env.
func WithTestOverlapEnv(env []string, v string) []string {
	out := append([]string(nil), env...)
	if v == "" {
		return out
	}
	return dropThenAppend(out, TestOverlapEnvKey+"="+v)
}

// GateEnv derives the gate container's defaults from the CPU bound: nil when
// CPUs is empty, unparseable or not positive (a memory-only bound derives
// nothing).
// Otherwise:
//
//   - GOMAXPROCS=ceil(C): the Go runtime otherwise sizes its schedulers to
//     every host CPU, which a CFS quota of C CPUs then throttles. The ceiling
//     of a positive C is at least 1.
//   - FISHHAWK_TEST_P=min(DefaultTestParallelism, max(1, floor(C/2))): `go
//     test -p` bounds how many -race test binaries run at once. The
//     2026-10-08 canary's container verify peaked at about 4.2 GiB and about
//     12 cores at -p 4, so about 1 GiB and 3 cores per concurrent binary;
//     halving C keeps the binaries inside the quota and limits CFS
//     throttling of timing-sensitive tests. The clamp means the bound only
//     ever LOWERS scripts/test's default. With module lanes on (the
//     operator's FISHHAWK_TEST_OVERLAP=1 opt-in, #5819; the runner's default
//     is 0) the peak is TEST_P + 1 concurrent -race binaries — backend at
//     -p TEST_P plus one -p 1 lane. The first overlapped gate measured a
//     whole-container peak of about 10.3 GiB at TEST_P + 1 (cgroup memory
//     peak, page cache possibly included), so size an opted-in gate to that
//     measurement, not to a per-binary estimate.
//
// These are defaults, not enforcement: the cgroup flags (Args) are the bound.
func (r Resources) GateEnv() []string {
	// An empty CPUs fails the parse too; !(c > 0) also rejects NaN.
	c, err := strconv.ParseFloat(r.CPUs, 64)
	if err != nil || !(c > 0) {
		return nil
	}
	procs := int(math.Ceil(c))
	testP := min(DefaultTestParallelism, max(1, int(math.Floor(c/2))))
	return []string{
		goMaxProcsEnvKey + "=" + strconv.Itoa(procs),
		TestParallelismEnvKey + "=" + strconv.Itoa(testP),
	}
}

// WithResourceEnv returns a copy of env with each GateEnv entry applied
// drop-then-append, so each key occurs exactly once, last. A value already in
// env (the sanitized runner env or an extra) that is a positive integer BELOW
// the derived one is kept: the bound never raises an operator's own setting,
// it only lowers one above it. A missing, malformed or non-positive value
// takes the derived one. An unbounded (or memory-only) r returns an unchanged
// copy. It never mutates env.
func WithResourceEnv(env []string, r Resources) []string {
	out := append([]string(nil), env...)
	for _, kv := range r.GateEnv() {
		key, derivedRaw, _ := strings.Cut(kv, "=")
		derived, _ := strconv.Atoi(derivedRaw)
		value := derived
		if prev, ok := gitEnvValue(out, key); ok {
			if n, err := strconv.Atoi(prev); err == nil && n >= 1 && n < derived {
				value = n
			}
		}
		out = dropThenAppend(out, key+"="+strconv.Itoa(value))
	}
	return out
}
