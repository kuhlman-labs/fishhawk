// Package configsource is the single registry of deprecated configuration
// variables and the workflow-spec fields that replace them (ADR-161 D6
// steps 1-2, #5996). The shipped table has one entry per variable
// for scoped verify pre-pass (#6000) and acceptance replay caps (#6001).
//
// Three readers share it: the fishhawk_doctor deprecated_config rung
// (backend/internal/mcpserver), fishhawkd's once-per-variable
// config_deprecated_source logger (DeprecationLog, here) and the trace
// ingest's unreported synthesis for runner fields. The runner module cannot
// import this package, so a runner call site names its field and variable in
// a runner/internal/demandsource Demand that must match an entry here.
//
// config_deprecated_source is a LOG event, never an audit category. No API in
// this package accepts a variable's value.
package configsource

import (
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Process names the process that reads a deprecated variable as a host
// fallback.
type Process string

// The two processes a registry entry can name.
const (
	// ProcessRunner is fishhawk-runner: the variable is read from the
	// runner's environment, per stage kind.
	ProcessRunner Process = "runner"
	// ProcessFishhawkd is the fishhawkd daemon: the variable is read from
	// fishhawkd's environment, outside any stage.
	ProcessFishhawkd Process = "fishhawkd"
)

// EventDeprecatedSource is the log event both processes emit, once per
// variable per process, when a registered variable supplied a value the spec
// did not. It is a log line, never an audit category.
const EventDeprecatedSource = "config_deprecated_source"

// The demand-source vocabulary (ADR-161 D6 step 1). A runner reports spec,
// host_fallback or default; the backend records unreported for a registered
// runner field the runner did not report or reported outside this set, and
// never records it as honoured.
const (
	SourceSpec         = "spec"
	SourceHostFallback = "host_fallback"
	SourceDefault      = "default"
	SourceUnreported   = "unreported"
)

// The spec levels a spec source names.
const (
	LevelStage    = "stage"
	LevelWorkflow = "workflow"
)

// Variable and field charsets. A variable is an upper-case FISHHAWK_ or
// FISHHAWKD_ name; a field is a spec path over lower-case letters, digits,
// '_', '.', '[' and ']'.
var (
	variablePattern = regexp.MustCompile(`^FISHHAWKD?_[A-Z0-9_]+$`)
	fieldPattern    = regexp.MustCompile(`^[a-z0-9_.\[\]]+$`)
)

// The per-process variable prefixes. FISHHAWKD_ does not start with
// FISHHAWK_, so the two never overlap.
const (
	runnerVariablePrefix    = "FISHHAWK_"
	fishhawkdVariablePrefix = "FISHHAWKD_"
)

// ValidVariable reports whether s is in the deprecated-variable charset
// (^FISHHAWKD?_[A-Z0-9_]+$).
func ValidVariable(s string) bool { return variablePattern.MatchString(s) }

// ValidField reports whether s is a non-empty spec path in the field charset
// ([a-z0-9_.[\]]).
func ValidField(s string) bool { return fieldPattern.MatchString(s) }

// knownStageKinds is the closed run.StageType set a runner entry may name.
var knownStageKinds = map[run.StageType]bool{
	run.StageTypePlan:       true,
	run.StageTypeImplement:  true,
	run.StageTypeReview:     true,
	run.StageTypeDeploy:     true,
	run.StageTypeAcceptance: true,
}

// Entry is one deprecated variable and the spec field that replaces it.
type Entry struct {
	// Variable is the deprecated environment variable: FISHHAWK_* for a
	// runner entry, FISHHAWKD_* for a fishhawkd entry.
	Variable string
	// Field is the replacing workflow-spec path.
	Field string
	// Process is the process that reads Variable as a host fallback.
	Process Process
	// StageKinds are the stage kinds whose runner resolves Field. A runner
	// entry names at least one; a fishhawkd entry names none.
	StageKinds []run.StageType
}

// clone returns e with its own StageKinds backing array.
func (e Entry) clone() Entry {
	if e.StageKinds != nil {
		e.StageKinds = append([]run.StageType(nil), e.StageKinds...)
	}
	return e
}

// Registry is a validated, immutable set of entries. The zero value and a
// nil *Registry are empty.
type Registry struct {
	entries    []Entry // sorted by Variable
	byVariable map[string]int
}

// NewRegistry validates entries fail-closed and returns the registry. It
// copies every entry before validating it, so a caller mutating its own slice
// afterwards cannot change what was validated. Any invalid entry fails the
// whole registry.
func NewRegistry(entries ...Entry) (*Registry, error) {
	reg := &Registry{byVariable: make(map[string]int, len(entries))}
	runnerFields := map[string]string{}
	for i, in := range entries {
		e := in.clone()
		if err := validateEntry(e); err != nil {
			return nil, fmt.Errorf("configsource: entry %d (%q): %w", i, e.Variable, err)
		}
		if _, dup := reg.byVariable[e.Variable]; dup {
			return nil, fmt.Errorf("configsource: entry %d: variable %q is registered twice", i, e.Variable)
		}
		if e.Process == ProcessRunner {
			if prev, dup := runnerFields[e.Field]; dup {
				return nil, fmt.Errorf("configsource: entry %d (%q): runner field %q is already registered for %q", i, e.Variable, e.Field, prev)
			}
			runnerFields[e.Field] = e.Variable
		}
		reg.byVariable[e.Variable] = -1
		reg.entries = append(reg.entries, e)
	}
	sort.Slice(reg.entries, func(i, j int) bool { return reg.entries[i].Variable < reg.entries[j].Variable })
	for i, e := range reg.entries {
		reg.byVariable[e.Variable] = i
	}
	return reg, nil
}

// validateEntry applies the per-entry rules.
func validateEntry(e Entry) error {
	if !ValidVariable(e.Variable) {
		return fmt.Errorf("variable %q is outside ^FISHHAWKD?_[A-Z0-9_]+$", e.Variable)
	}
	if !ValidField(e.Field) {
		return fmt.Errorf("field %q is empty or outside [a-z0-9_.[\\]]", e.Field)
	}
	switch e.Process {
	case ProcessRunner:
		if !strings.HasPrefix(e.Variable, runnerVariablePrefix) {
			return fmt.Errorf("runner variable %q must start with %s", e.Variable, runnerVariablePrefix)
		}
		if len(e.StageKinds) == 0 {
			return fmt.Errorf("runner entry names no stage kind")
		}
		for _, k := range e.StageKinds {
			if !knownStageKinds[k] {
				return fmt.Errorf("stage kind %q is not a run.StageType", k)
			}
		}
	case ProcessFishhawkd:
		if !strings.HasPrefix(e.Variable, fishhawkdVariablePrefix) {
			return fmt.Errorf("fishhawkd variable %q must start with %s", e.Variable, fishhawkdVariablePrefix)
		}
		if len(e.StageKinds) != 0 {
			return fmt.Errorf("fishhawkd entry names stage kinds %v; it reads outside any stage", e.StageKinds)
		}
	default:
		return fmt.Errorf("process %q is not runner or fishhawkd", e.Process)
	}
	return nil
}

// Entries returns a copy of every entry, sorted by variable.
func (r *Registry) Entries() []Entry {
	if r == nil || len(r.entries) == 0 {
		return nil
	}
	out := make([]Entry, len(r.entries))
	for i, e := range r.entries {
		out[i] = e.clone()
	}
	return out
}

// Lookup returns a copy of the entry registered for variable.
func (r *Registry) Lookup(variable string) (Entry, bool) {
	if r == nil {
		return Entry{}, false
	}
	i, ok := r.byVariable[variable]
	if !ok {
		return Entry{}, false
	}
	return r.entries[i].clone(), true
}

// RunnerEntriesFor returns a copy of every runner entry whose stage kinds
// include kind, sorted by variable.
func (r *Registry) RunnerEntriesFor(kind run.StageType) []Entry {
	if r == nil {
		return nil
	}
	var out []Entry
	for _, e := range r.entries {
		if e.Process != ProcessRunner {
			continue
		}
		for _, k := range e.StageKinds {
			if k == kind {
				out = append(out, e.clone())
				break
			}
		}
	}
	return out
}

// shipped is the D6 migration table. Add one entry per variable in the PR
// that moves its consumer onto the spec field. TestDefaultRegistry_Validates
// checks every entry before release.
var shipped = []Entry{
	// #6001: acceptance resolves both caps even without a verify gate.
	{
		Variable:   "FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS",
		Field:      "stages[].replay.max_scenarios",
		Process:    ProcessRunner,
		StageKinds: []run.StageType{run.StageTypeAcceptance},
	},
	{
		Variable:   "FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS",
		Field:      "stages[].replay.time_cap",
		Process:    ProcessRunner,
		StageKinds: []run.StageType{run.StageTypeAcceptance},
	},
	// #6000: the runner's scoped verify pre-pass mode (#5693). The runner's
	// demandsource call site (runner/cmd/fishhawk-runner/verifyscope.go
	// scopedPrepassDemand) names the same field and variable; the shared
	// fixture testdata/wire/scoped_prepass_demand.json pins both sides.
	// Implement only: the runner resolves it on verify-gated implement
	// stages, so a gate-less implement stage records unreported.
	{
		Variable:   "FISHHAWK_GATE_SCOPED_PREPASS",
		Field:      "stages[].executor.verify.scoped_prepass",
		Process:    ProcessRunner,
		StageKinds: []run.StageType{run.StageTypeImplement},
	},
}

var (
	defaultOnce sync.Once
	defaultReg  *Registry
)

// Default returns the shipped registry, validated once. It panics on an
// invalid shipped entry; TestDefaultRegistry_Validates keeps that from
// reaching a release.
func Default() *Registry {
	defaultOnce.Do(func() { defaultReg = mustNewRegistry(shipped) })
	return defaultReg
}

// mustNewRegistry is NewRegistry that panics on an invalid table.
func mustNewRegistry(entries []Entry) *Registry {
	reg, err := NewRegistry(entries...)
	if err != nil {
		panic("configsource: invalid shipped registry: " + err.Error())
	}
	return reg
}

// DeprecationLog is fishhawkd's config_deprecated_source logger. It emits
// ONE WARN record per registered fishhawkd variable per process, carrying
// only the variable, its replacing field and source=host_fallback. Its API
// takes no value, so no value can reach a record.
type DeprecationLog struct {
	reg    *Registry
	logger *slog.Logger

	mu     sync.Mutex
	logged map[string]bool
}

// NewDeprecationLog returns a logger over reg. A nil logger writes to
// slog.Default().
func NewDeprecationLog(reg *Registry, logger *slog.Logger) *DeprecationLog {
	if logger == nil {
		logger = slog.Default()
	}
	return &DeprecationLog{reg: reg, logger: logger, logged: map[string]bool{}}
}

// HostFallback records that fishhawkd used variable's host value because the
// spec did not declare its replacing field. It returns true when variable is
// a registered fishhawkd entry and logs config_deprecated_source on the first
// such call per variable only. An unregistered variable, a runner-process
// variable or a nil receiver logs nothing and returns false.
func (d *DeprecationLog) HostFallback(variable string) bool {
	if d == nil {
		return false
	}
	e, ok := d.reg.Lookup(variable)
	if !ok || e.Process != ProcessFishhawkd {
		return false
	}
	d.mu.Lock()
	first := !d.logged[e.Variable]
	d.logged[e.Variable] = true
	d.mu.Unlock()
	if first {
		d.logger.Warn(EventDeprecatedSource,
			slog.String("variable", e.Variable),
			slog.String("field", e.Field),
			slog.String("source", SourceHostFallback))
	}
	return true
}
