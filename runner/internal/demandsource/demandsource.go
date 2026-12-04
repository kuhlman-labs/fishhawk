// Package demandsource resolves where a repository demand value came from
// (ADR-161 D2 item 1, D6 steps 1-2, #5996): the workflow spec at stage or
// workflow level, a retained host fallback variable, or the field's built-in
// default. It records one Resolution per field for the runner's
// gate_evidence.demand_sources member and logs one config_deprecated_source
// JSON line per host fallback variable — naming the variable and the spec
// field, never the value.
//
// The single registry of deprecated variables and their replacement spec
// fields is backend/internal/configsource. The runner module cannot import it,
// so each call site names its field and variable in a Demand that must match
// that registry. See README.md.
package demandsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Source is the closed demand-source vocabulary (ADR-161 D2 item 1).
type Source string

const (
	// SourceSpec means the workflow spec declared the field and this runner
	// honoured it. Level says where.
	SourceSpec Source = "spec"
	// SourceHostFallback means the spec was silent (or this runner cannot
	// honour it) and the retained host variable supplied the value.
	SourceHostFallback Source = "host_fallback"
	// SourceDefault means neither the spec nor the host variable supplied a
	// value.
	SourceDefault Source = "default"
)

// Level is where a SourceSpec value was declared. It is empty on every other
// source.
type Level string

const (
	// LevelStage means the stage declared the field.
	LevelStage Level = "stage"
	// LevelWorkflow means the workflow declared the field and the stage did
	// not.
	LevelWorkflow Level = "workflow"
)

// configDeprecatedSourceEvent is the log event a host fallback writes, once
// per variable per Recorder. It is a LOG line, never an audit category.
const configDeprecatedSourceEvent = "config_deprecated_source"

// maxFieldBytes bounds a Demand's field. The backend ingest drops a reported
// field longer than this, so the runner refuses to record one.
const maxFieldBytes = 200

var (
	// fieldPattern is the spec-path charset the backend registry
	// (backend/internal/configsource) and its ingest accept.
	fieldPattern = regexp.MustCompile(`^[a-z0-9_.\[\]]+$`)
	// variablePattern admits only runner variables: a FISHHAWKD_ name is
	// fishhawkd's and never a runner demand's fallback.
	variablePattern = regexp.MustCompile(`^FISHHAWK_[A-Z0-9_]+$`)
)

// ErrMalformedDemand means the Demand's field or variable is empty or outside
// its charset. Nothing is recorded or logged.
var ErrMalformedDemand = errors.New("demandsource: malformed demand")

// ErrDeclaredFieldUnhonoured means the spec declared the field, this runner
// cannot honour it (ADR-160 D4), and the Demand did not opt into an
// unhonoured fallback. A requirement field (ADR-161 D2 item 3) must refuse rather than
// silently run on the host value or the default. Nothing is recorded or
// logged; the caller fails the stage.
var ErrDeclaredFieldUnhonoured = errors.New("demandsource: spec-declared field cannot be honoured by this runner")

// Demand names one migrated spec field and its retained host variable. Both
// must match the field's backend/internal/configsource registry entry.
type Demand struct {
	// Field is the replacement spec field path, e.g. stages[].gate_container.
	Field string
	// Variable is the deprecated host variable, e.g. FISHHAWK_GATE_IMAGE.
	Variable string
	// AllowUnhonoredFallback opts the field into a decided unhonoured-
	// declaration fallback (ADR-063's declared_unhonored is one): when the
	// spec declares the field and CanHonour is false, Resolve falls back to
	// the host variable or the default and marks DeclaredUnhonored. Without
	// it Resolve returns ErrDeclaredFieldUnhonoured. Only a field whose
	// fallback a decided record defines sets it.
	AllowUnhonoredFallback bool
}

// Input is one resolution's facts, supplied by the call site.
type Input struct {
	Demand Demand
	// StageDeclared / WorkflowDeclared: the fetched spec declares the field
	// at that level. Stage beats workflow.
	StageDeclared    bool
	WorkflowDeclared bool
	// CanHonour: this runner can apply the spec field (ADR-160 D4). When
	// false the spec is skipped and no config_deprecated_source line is
	// written.
	CanHonour bool
}

// Resolution is the classified source of one field. It never carries the
// host variable's value to the evidence: HostValue is returned to the caller
// of Resolve only.
type Resolution struct {
	Field             string
	Source            Source
	Level             Level
	Variable          string
	DeclaredUnhonored bool

	// hostValue is the trimmed host value the host_fallback classification
	// checked, returned so the caller applies exactly that value rather than
	// re-reading the environment. Recorded copies carry it empty.
	hostValue string
}

// HostValue is the trimmed host variable value a SourceHostFallback
// resolution applied, read once by Resolve. It is empty on every other
// source and on every entry Resolutions returns.
func (r Resolution) HostValue() string { return r.hostValue }

// Recorder resolves demands for one stage process and records the latest
// Resolution per field. A nil *Recorder resolves (reading os.Getenv) without
// recording or logging.
type Recorder struct {
	log    io.Writer
	getenv func(string) string

	mu     sync.Mutex
	logged map[string]bool
	order  []string
	byKey  map[string]Resolution
}

// NewRecorder returns a Recorder writing config_deprecated_source lines to
// log and reading host variables through getenv. A nil log discards; a nil
// getenv reads os.Getenv.
func NewRecorder(log io.Writer, getenv func(string) string) *Recorder {
	if log == nil {
		log = io.Discard
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return &Recorder{log: log, getenv: getenv, logged: map[string]bool{}, byKey: map[string]Resolution{}}
}

// Resolve classifies in's demand. Precedence when CanHonour is true: a
// stage-declared spec value, a workflow-declared one, a non-empty (after
// TrimSpace) host variable, the default. When CanHonour is false the spec is
// skipped: a declared field then needs Demand.AllowUnhonoredFallback (else
// ErrDeclaredFieldUnhonoured) and is marked DeclaredUnhonored. A host
// fallback the runner can honour logs config_deprecated_source once per
// variable. A malformed Demand returns ErrMalformedDemand. On any error
// nothing is recorded or logged.
func (r *Recorder) Resolve(in Input) (Resolution, error) {
	if err := validateDemand(in.Demand); err != nil {
		return Resolution{}, err
	}
	res := Resolution{Field: in.Demand.Field}
	declared := in.StageDeclared || in.WorkflowDeclared
	switch {
	case in.CanHonour && in.StageDeclared:
		res.Source, res.Level = SourceSpec, LevelStage
	case in.CanHonour && in.WorkflowDeclared:
		res.Source, res.Level = SourceSpec, LevelWorkflow
	default:
		if declared && !in.CanHonour {
			if !in.Demand.AllowUnhonoredFallback {
				return Resolution{}, fmt.Errorf("%w: field %s (fallback variable %s)", ErrDeclaredFieldUnhonoured, in.Demand.Field, in.Demand.Variable)
			}
			res.DeclaredUnhonored = true
		}
		getenv := os.Getenv
		if r != nil {
			getenv = r.getenv
		}
		if v := strings.TrimSpace(getenv(in.Demand.Variable)); v != "" {
			res.Source, res.Variable, res.hostValue = SourceHostFallback, in.Demand.Variable, v
		} else {
			res.Source = SourceDefault
		}
	}
	if r == nil {
		return res, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if res.Source == SourceHostFallback && in.CanHonour && !r.logged[res.Variable] {
		r.logged[res.Variable] = true
		r.writeDeprecated(res.Variable, res.Field)
	}
	recorded := res
	recorded.hostValue = ""
	if _, seen := r.byKey[res.Field]; !seen {
		r.order = append(r.order, res.Field)
	}
	r.byKey[res.Field] = recorded
	return res, nil
}

// Resolutions returns one entry per resolved field, the latest resolution
// winning, in first-resolved order. Nil when nothing was resolved or r is nil.
func (r *Recorder) Resolutions() []Resolution {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.order) == 0 {
		return nil
	}
	out := make([]Resolution, 0, len(r.order))
	for _, f := range r.order {
		out = append(out, r.byKey[f])
	}
	return out
}

// writeDeprecated writes one config_deprecated_source JSON line. Its only
// inputs are the validated variable NAME and field, so no value can reach it.
func (r *Recorder) writeDeprecated(variable, field string) {
	line, err := json.Marshal(struct {
		Event    string `json:"event"`
		Variable string `json:"variable"`
		Field    string `json:"field"`
		Source   Source `json:"source"`
	}{configDeprecatedSourceEvent, variable, field, SourceHostFallback})
	if err != nil {
		return
	}
	_, _ = r.log.Write(append(line, '\n'))
}

func validateDemand(d Demand) error {
	if d.Field == "" || len(d.Field) > maxFieldBytes || !fieldPattern.MatchString(d.Field) {
		return fmt.Errorf("%w: field %q must be 1-%d bytes of [a-z0-9_.[]]", ErrMalformedDemand, d.Field, maxFieldBytes)
	}
	if !variablePattern.MatchString(d.Variable) {
		return fmt.Errorf("%w: variable %q must match %s", ErrMalformedDemand, d.Variable, variablePattern)
	}
	return nil
}
