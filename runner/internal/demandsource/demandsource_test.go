package demandsource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	testField    = "stages[].gate_container"
	testVariable = "FISHHAWK_GATE_IMAGE"
	sentinel     = "s3cr3t-sentinel"
)

func testDemand() Demand { return Demand{Field: testField, Variable: testVariable} }

// envWith returns a getenv seam answering value for testVariable only.
func envWith(value string) func(string) string {
	return func(k string) string {
		if k == testVariable {
			return value
		}
		return ""
	}
}

// logLines decodes every JSON line written to buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line %q is not a JSON object of strings: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

// TestRecorder_StageDeclaredResolvesSpecStage: with the host variable SET, a
// stage-declared field the runner can honour resolves spec/stage and logs
// nothing. Deleting the spec precedence returns host_fallback and logs.
func TestRecorder_StageDeclaredResolvesSpecStage(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log, envWith(sentinel))
	res, err := r.Resolve(Input{Demand: testDemand(), StageDeclared: true, WorkflowDeclared: true, CanHonour: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Source != SourceSpec || res.Level != LevelStage || res.Variable != "" || res.DeclaredUnhonored || res.HostValue() != "" {
		t.Fatalf("resolution = %+v, want spec/stage with no variable", res)
	}
	if log.Len() != 0 {
		t.Fatalf("a spec resolution logged: %s", log.String())
	}
}

// TestRecorder_WorkflowDeclaredResolvesSpecWorkflow: as above, at workflow
// level.
func TestRecorder_WorkflowDeclaredResolvesSpecWorkflow(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log, envWith(sentinel))
	res, err := r.Resolve(Input{Demand: testDemand(), WorkflowDeclared: true, CanHonour: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Source != SourceSpec || res.Level != LevelWorkflow || res.Variable != "" {
		t.Fatalf("resolution = %+v, want spec/workflow", res)
	}
	if log.Len() != 0 {
		t.Fatalf("a spec resolution logged: %s", log.String())
	}
}

// TestRecorder_HostFallbackLogsOnce: spec silent and the host variable set,
// resolved twice, gives host_fallback naming the variable and exactly ONE
// config_deprecated_source line naming variable and field, with the value
// absent from the log and from the recorded resolution.
func TestRecorder_HostFallbackLogsOnce(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log, envWith("  "+sentinel+"  "))
	for i := 0; i < 2; i++ {
		res, err := r.Resolve(Input{Demand: testDemand(), CanHonour: true})
		if err != nil {
			t.Fatalf("Resolve %d: %v", i, err)
		}
		if res.Source != SourceHostFallback || res.Variable != testVariable || res.Level != "" {
			t.Fatalf("resolution %d = %+v, want host_fallback naming %s", i, res, testVariable)
		}
		if res.HostValue() != sentinel {
			t.Fatalf("HostValue = %q, want the trimmed value the classification checked", res.HostValue())
		}
	}
	lines := logLines(t, &log)
	if len(lines) != 1 {
		t.Fatalf("config_deprecated_source lines = %d, want exactly 1:\n%s", len(lines), log.String())
	}
	want := map[string]string{"event": "config_deprecated_source", "variable": testVariable, "field": testField, "source": "host_fallback"}
	if fmt.Sprint(lines[0]) != fmt.Sprint(want) {
		t.Fatalf("log line = %v, want %v", lines[0], want)
	}
	if strings.Contains(log.String(), sentinel) {
		t.Fatalf("the host value leaked into the log: %s", log.String())
	}
	got := r.Resolutions()
	if len(got) != 1 || got[0].HostValue() != "" || strings.Contains(fmt.Sprintf("%#v", got), sentinel) {
		t.Fatalf("recorded resolutions carry the host value: %#v", got)
	}
}

// TestRecorder_DefaultWhenNothingSet: an unset or whitespace-only host
// variable with a silent spec resolves default and logs nothing.
func TestRecorder_DefaultWhenNothingSet(t *testing.T) {
	for _, v := range []string{"", "   \t"} {
		var log bytes.Buffer
		r := NewRecorder(&log, envWith(v))
		res, err := r.Resolve(Input{Demand: testDemand(), CanHonour: true})
		if err != nil {
			t.Fatalf("Resolve(%q): %v", v, err)
		}
		if res.Source != SourceDefault || res.Variable != "" || res.HostValue() != "" {
			t.Fatalf("host %q: resolution = %+v, want default", v, res)
		}
		if log.Len() != 0 {
			t.Fatalf("host %q: default logged: %s", v, log.String())
		}
	}
}

// TestRecorder_NoLogWhenCannotHonour: a stage-declared field this runner
// cannot honour, with an opted-in fallback and the host variable set,
// resolves host_fallback with DeclaredUnhonored and writes NO line (ADR-160
// D4). The fixture declares the spec AND sets the host variable, so deleting
// the CanHonour gate on the log writes a line and deleting the spec skip
// returns spec.
func TestRecorder_NoLogWhenCannotHonour(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log, envWith(sentinel))
	d := testDemand()
	d.AllowUnhonoredFallback = true
	res, err := r.Resolve(Input{Demand: d, StageDeclared: true, CanHonour: false})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Source != SourceHostFallback || res.Variable != testVariable || !res.DeclaredUnhonored || res.Level != "" {
		t.Fatalf("resolution = %+v, want host_fallback with declared_unhonored", res)
	}
	if log.Len() != 0 {
		t.Fatalf("a runner that cannot honour the field logged: %s", log.String())
	}

	// Unset host variable: the opted-in fallback lands on default, still
	// marked.
	res, err = NewRecorder(nil, envWith("")).Resolve(Input{Demand: d, WorkflowDeclared: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Source != SourceDefault || !res.DeclaredUnhonored {
		t.Fatalf("resolution = %+v, want default with declared_unhonored", res)
	}
}

// TestRecorder_RefusesUnhonouredWithoutOptIn (approval condition C6): a
// declared field the runner cannot honour, WITHOUT AllowUnhonoredFallback,
// returns ErrDeclaredFieldUnhonoured, records nothing and logs nothing, even
// with the host variable set. Deleting the opt-in gate resolves host_fallback.
func TestRecorder_RefusesUnhonouredWithoutOptIn(t *testing.T) {
	for _, in := range []Input{
		{Demand: testDemand(), StageDeclared: true},
		{Demand: testDemand(), WorkflowDeclared: true},
	} {
		var log bytes.Buffer
		r := NewRecorder(&log, envWith(sentinel))
		res, err := r.Resolve(in)
		if !errors.Is(err, ErrDeclaredFieldUnhonoured) {
			t.Fatalf("Resolve(%+v) err = %v (res %+v), want ErrDeclaredFieldUnhonoured", in, err, res)
		}
		if res != (Resolution{}) {
			t.Fatalf("refused resolve returned %+v, want the zero Resolution", res)
		}
		if got := r.Resolutions(); got != nil {
			t.Fatalf("refused resolve recorded %+v", got)
		}
		if log.Len() != 0 {
			t.Fatalf("refused resolve logged: %s", log.String())
		}
	}
	// A silent spec on a runner that cannot honour the field is not a
	// refusal: nothing was declared.
	if _, err := NewRecorder(nil, envWith(sentinel)).Resolve(Input{Demand: testDemand()}); err != nil {
		t.Fatalf("silent spec refused: %v", err)
	}
}

// TestRecorder_RejectsMalformedDemand: an empty, over-long or bad-charset
// field, or an empty, fishhawkd or bad-charset variable, returns
// ErrMalformedDemand and records nothing.
func TestRecorder_RejectsMalformedDemand(t *testing.T) {
	cases := map[string]Demand{
		"empty field":        {Field: "", Variable: testVariable},
		"bad-charset field":  {Field: "Stages.Gate", Variable: testVariable},
		"over-long field":    {Field: strings.Repeat("a", maxFieldBytes+1), Variable: testVariable},
		"empty variable":     {Field: testField, Variable: ""},
		"bad-charset var":    {Field: testField, Variable: "FISHHAWK_gate-image"},
		"fishhawkd variable": {Field: testField, Variable: "FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD"},
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			r := NewRecorder(&log, envWith(sentinel))
			if _, err := r.Resolve(Input{Demand: d, CanHonour: true}); !errors.Is(err, ErrMalformedDemand) {
				t.Fatalf("Resolve(%+v) err = %v, want ErrMalformedDemand", d, err)
			}
			if got := r.Resolutions(); got != nil {
				t.Fatalf("malformed demand recorded %+v", got)
			}
			if log.Len() != 0 {
				t.Fatalf("malformed demand logged: %s", log.String())
			}
		})
	}
	// The boundary: exactly maxFieldBytes is accepted.
	if _, err := NewRecorder(nil, envWith("")).Resolve(Input{Demand: Demand{Field: strings.Repeat("a", maxFieldBytes), Variable: testVariable}}); err != nil {
		t.Fatalf("a %d-byte field was refused: %v", maxFieldBytes, err)
	}
}

// TestRecorder_ResolutionsOneEntryPerField: the same field resolved twice
// yields one entry, the latest, and fields keep first-resolved order.
func TestRecorder_ResolutionsOneEntryPerField(t *testing.T) {
	r := NewRecorder(nil, envWith(sentinel))
	other := Demand{Field: "stages[].verify.timeout_seconds", Variable: "FISHHAWK_VERIFY_TIMEOUT"}
	mustResolve := func(in Input) {
		t.Helper()
		if _, err := r.Resolve(in); err != nil {
			t.Fatalf("Resolve(%+v): %v", in, err)
		}
	}
	mustResolve(Input{Demand: testDemand(), CanHonour: true})
	mustResolve(Input{Demand: other, CanHonour: true})
	mustResolve(Input{Demand: testDemand(), StageDeclared: true, CanHonour: true})
	got := r.Resolutions()
	if len(got) != 2 {
		t.Fatalf("resolutions = %+v, want 2 (one per field)", got)
	}
	if got[0].Field != testField || got[0].Source != SourceSpec || got[0].Level != LevelStage {
		t.Fatalf("first = %+v, want the LATEST %s resolution (spec/stage)", got[0], testField)
	}
	if got[1].Field != other.Field || got[1].Source != SourceDefault {
		t.Fatalf("second = %+v, want %s default", got[1], other.Field)
	}
}

// TestRecorder_LogsOncePerVariable: two variables each log once; the once
// guard is per variable, not per Recorder.
func TestRecorder_LogsOncePerVariable(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log, func(string) string { return sentinel })
	other := Demand{Field: "stages[].verify.timeout_seconds", Variable: "FISHHAWK_VERIFY_TIMEOUT"}
	for _, d := range []Demand{testDemand(), other, testDemand(), other} {
		if _, err := r.Resolve(Input{Demand: d, CanHonour: true}); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
	}
	lines := logLines(t, &log)
	if len(lines) != 2 || lines[0]["variable"] != testVariable || lines[1]["variable"] != other.Variable {
		t.Fatalf("lines = %v, want one per variable in order", lines)
	}
}

// TestRecorder_NilSafe: a nil Recorder resolves (reading os.Getenv), returns
// no resolutions and does not panic.
func TestRecorder_NilSafe(t *testing.T) {
	t.Setenv("FISHHAWK_DEMANDSOURCE_NILSAFE_TEST", "set")
	var r *Recorder
	res, err := r.Resolve(Input{Demand: Demand{Field: "x", Variable: "FISHHAWK_DEMANDSOURCE_NILSAFE_TEST"}, CanHonour: true})
	if err != nil {
		t.Fatalf("nil Resolve: %v", err)
	}
	if res.Source != SourceHostFallback || res.HostValue() != "set" {
		t.Fatalf("nil Resolve = %+v, want host_fallback from os.Getenv", res)
	}
	if got := r.Resolutions(); got != nil {
		t.Fatalf("nil Resolutions = %+v, want nil", got)
	}
	if _, err := r.Resolve(Input{Demand: Demand{Field: "", Variable: testVariable}}); !errors.Is(err, ErrMalformedDemand) {
		t.Fatalf("nil Resolve of a malformed demand err = %v, want ErrMalformedDemand", err)
	}
}
