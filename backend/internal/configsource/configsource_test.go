package configsource

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// TestDefaultRegistry_Validates: the shipped table passes NewRegistry, so an
// invalid entry a D6 migration adds fails here and not at fishhawkd start.
// The panic arm pins that Default's validation is real: an invalid table
// panics instead of shipping a registry.
func TestDefaultRegistry_Validates(t *testing.T) {
	if _, err := NewRegistry(shipped...); err != nil {
		t.Fatalf("shipped registry is invalid: %v", err)
	}
	if got, want := Default().Entries(), mustNewRegistry(shipped).Entries(); !reflect.DeepEqual(got, want) {
		t.Errorf("Default().Entries() = %v, want the shipped table %v", got, want)
	}
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(r.(string), "invalid shipped registry") {
			t.Errorf("mustNewRegistry on an invalid table: recover() = %v, want an invalid-shipped-registry panic", r)
		}
	}()
	mustNewRegistry([]Entry{{Variable: "fishhawk_lower", Field: "x", Process: ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}}})
}

// TestNewRegistry_RejectsInvalidEntries has one case per validation rule.
// Each fixture is valid except for its one rule, so deleting that rule's
// check makes NewRegistry accept it.
func TestNewRegistry_RejectsInvalidEntries(t *testing.T) {
	impl := []run.StageType{run.StageTypeImplement}
	runner := func(v, f string) Entry { return Entry{Variable: v, Field: f, Process: ProcessRunner, StageKinds: impl} }
	daemon := func(v, f string) Entry { return Entry{Variable: v, Field: f, Process: ProcessFishhawkd} }
	cases := []struct {
		name    string
		entries []Entry
		wantErr string
	}{
		{"bad variable charset", []Entry{runner("FISHHAWK_gate-image", "verify.gate_image")}, "outside ^FISHHAWKD?_"},
		{"runner entry with FISHHAWKD_ prefix", []Entry{runner("FISHHAWKD_GATE_IMAGE", "verify.gate_image")}, "must start with FISHHAWK_"},
		{"fishhawkd entry with FISHHAWK_ prefix", []Entry{daemon("FISHHAWK_REVIEW_MODEL", "review.model")}, "must start with FISHHAWKD_"},
		{"empty field", []Entry{runner("FISHHAWK_GATE_IMAGE", "")}, "is empty or outside"},
		{"bad field charset", []Entry{runner("FISHHAWK_GATE_IMAGE", "Verify.GateImage")}, "is empty or outside"},
		{"duplicate variable", []Entry{runner("FISHHAWK_GATE_IMAGE", "verify.gate_image"), runner("FISHHAWK_GATE_IMAGE", "verify.other")}, "registered twice"},
		{"runner entry without stage kinds", []Entry{{Variable: "FISHHAWK_GATE_IMAGE", Field: "verify.gate_image", Process: ProcessRunner}}, "names no stage kind"},
		{"unknown stage kind", []Entry{{Variable: "FISHHAWK_GATE_IMAGE", Field: "verify.gate_image", Process: ProcessRunner, StageKinds: []run.StageType{"verify"}}}, "not a run.StageType"},
		{"fishhawkd entry with stage kinds", []Entry{{Variable: "FISHHAWKD_REVIEW_MODEL", Field: "review.model", Process: ProcessFishhawkd, StageKinds: impl}}, "names stage kinds"},
		{"duplicate runner field", []Entry{runner("FISHHAWK_GATE_IMAGE", "verify.gate_image"), runner("FISHHAWK_VERIFY_IMAGE", "verify.gate_image")}, "already registered"},
		{"unknown process", []Entry{{Variable: "FISHHAWK_GATE_IMAGE", Field: "verify.gate_image", Process: "ci"}}, "not runner or fishhawkd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := NewRegistry(tc.entries...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewRegistry = (%v, %v), want an error containing %q", reg, err, tc.wantErr)
			}
			if reg != nil {
				t.Errorf("NewRegistry returned a registry beside its error: %v", reg)
			}
		})
	}
	// The positive control: every rule's fixture shape is accepted when valid,
	// including a fishhawkd entry sharing a runner entry's field.
	reg, err := NewRegistry(
		runner("FISHHAWK_GATE_IMAGE", "stages[].verify.gate_image"),
		daemon("FISHHAWKD_GATE_IMAGE", "stages[].verify.gate_image"),
	)
	if err != nil || len(reg.Entries()) != 2 {
		t.Fatalf("NewRegistry(valid) = (%v, %v), want two entries and no error", reg, err)
	}
}

// TestRegistry_Accessors: Entries is sorted by variable, Lookup finds an
// entry, RunnerEntriesFor filters by process and stage kind, and a nil
// registry is empty.
func TestRegistry_Accessors(t *testing.T) {
	reg, err := NewRegistry(
		Entry{Variable: "FISHHAWK_Z_VAR", Field: "z", Process: ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement, run.StageTypeAcceptance}},
		Entry{Variable: "FISHHAWKD_DAEMON", Field: "d", Process: ProcessFishhawkd},
		Entry{Variable: "FISHHAWK_A_VAR", Field: "a", Process: ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}},
	)
	if err != nil {
		t.Fatal(err)
	}
	var vars []string
	for _, e := range reg.Entries() {
		vars = append(vars, e.Variable)
	}
	if want := []string{"FISHHAWKD_DAEMON", "FISHHAWK_A_VAR", "FISHHAWK_Z_VAR"}; !reflect.DeepEqual(vars, want) {
		t.Errorf("Entries() variables = %v, want sorted %v", vars, want)
	}
	if e, ok := reg.Lookup("FISHHAWKD_DAEMON"); !ok || e.Field != "d" || e.Process != ProcessFishhawkd {
		t.Errorf("Lookup(FISHHAWKD_DAEMON) = (%+v, %v)", e, ok)
	}
	if _, ok := reg.Lookup("FISHHAWK_UNKNOWN"); ok {
		t.Error("Lookup(FISHHAWK_UNKNOWN) found an entry")
	}
	fields := func(es []Entry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Field)
		}
		return out
	}
	if got := fields(reg.RunnerEntriesFor(run.StageTypeImplement)); !reflect.DeepEqual(got, []string{"a", "z"}) {
		t.Errorf("RunnerEntriesFor(implement) = %v, want [a z]", got)
	}
	if got := fields(reg.RunnerEntriesFor(run.StageTypeAcceptance)); !reflect.DeepEqual(got, []string{"z"}) {
		t.Errorf("RunnerEntriesFor(acceptance) = %v, want [z]", got)
	}
	if got := reg.RunnerEntriesFor(run.StageTypePlan); got != nil {
		t.Errorf("RunnerEntriesFor(plan) = %v, want none", got)
	}
	// Seeded by construction past NewRegistry: a fishhawkd entry carrying a
	// stage kind is still never returned as a runner entry.
	seeded := &Registry{entries: []Entry{{Variable: "FISHHAWKD_DAEMON", Field: "d", Process: ProcessFishhawkd, StageKinds: []run.StageType{run.StageTypeImplement}}}}
	if got := seeded.RunnerEntriesFor(run.StageTypeImplement); got != nil {
		t.Errorf("RunnerEntriesFor returned a fishhawkd entry: %v", got)
	}
	var nilReg *Registry
	if nilReg.Entries() != nil || nilReg.RunnerEntriesFor(run.StageTypeImplement) != nil {
		t.Error("a nil registry is not empty")
	}
	if _, ok := nilReg.Lookup("FISHHAWK_A_VAR"); ok {
		t.Error("a nil registry found an entry")
	}
}

// TestNewRegistry_CopiesEntries: the registry keeps the copy it validated,
// so mutating the caller's slice afterwards changes nothing, and an accessor
// result cannot write back into the registry.
func TestNewRegistry_CopiesEntries(t *testing.T) {
	kinds := []run.StageType{run.StageTypeImplement}
	reg, err := NewRegistry(Entry{Variable: "FISHHAWK_A_VAR", Field: "a", Process: ProcessRunner, StageKinds: kinds})
	if err != nil {
		t.Fatal(err)
	}
	kinds[0] = "not-a-stage-kind"
	if got := reg.RunnerEntriesFor(run.StageTypeImplement); len(got) != 1 {
		t.Fatalf("after mutating the caller's slice, RunnerEntriesFor(implement) = %v, want the validated entry", got)
	}
	got := reg.Entries()
	got[0].StageKinds[0] = "not-a-stage-kind"
	if e, _ := reg.Lookup("FISHHAWK_A_VAR"); e.StageKinds[0] != run.StageTypeImplement {
		t.Errorf("an Entries() result wrote back into the registry: %v", e.StageKinds)
	}
}

// captureLog returns a JSON slog logger writing into a buffer.
func captureLog() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, nil)), &buf
}

// TestDeprecationLog_HostFallbackLogsOnce: two HostFallback calls for one
// registered fishhawkd variable emit exactly ONE config_deprecated_source
// record naming the variable and field. The variable is set to a sentinel in
// the environment, and the sentinel never reaches the record.
func TestDeprecationLog_HostFallbackLogsOnce(t *testing.T) {
	const sentinel = "s3cr3t-sentinel"
	t.Setenv("FISHHAWKD_REVIEW_MODEL", sentinel)
	reg, err := NewRegistry(Entry{Variable: "FISHHAWKD_REVIEW_MODEL", Field: "review.model", Process: ProcessFishhawkd})
	if err != nil {
		t.Fatal(err)
	}
	logger, buf := captureLog()
	dl := NewDeprecationLog(reg, logger)
	for i := 0; i < 2; i++ {
		if !dl.HostFallback("FISHHAWKD_REVIEW_MODEL") {
			t.Fatalf("call %d: HostFallback = false for a registered fishhawkd variable", i)
		}
	}
	out := buf.String()
	if n := strings.Count(out, EventDeprecatedSource); n != 1 {
		t.Fatalf("got %d config_deprecated_source records, want exactly 1:\n%s", n, out)
	}
	for _, want := range []string{`"level":"WARN"`, `"msg":"config_deprecated_source"`, `"variable":"FISHHAWKD_REVIEW_MODEL"`, `"field":"review.model"`, `"source":"host_fallback"`} {
		if !strings.Contains(out, want) {
			t.Errorf("record lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, sentinel) {
		t.Errorf("record carries the variable's value:\n%s", out)
	}
}

// TestDeprecationLog_RefusesUnregisteredAndRunnerVariables: an unregistered
// variable and a runner-process entry return false and emit nothing, and a
// nil log is a no-op.
func TestDeprecationLog_RefusesUnregisteredAndRunnerVariables(t *testing.T) {
	reg, err := NewRegistry(Entry{Variable: "FISHHAWK_GATE_IMAGE", Field: "verify.gate_image", Process: ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}})
	if err != nil {
		t.Fatal(err)
	}
	logger, buf := captureLog()
	dl := NewDeprecationLog(reg, logger)
	for _, v := range []string{"FISHHAWKD_UNREGISTERED", "FISHHAWK_GATE_IMAGE"} {
		if dl.HostFallback(v) {
			t.Errorf("HostFallback(%s) = true, want false", v)
		}
	}
	if buf.Len() != 0 {
		t.Errorf("emitted records for refused variables:\n%s", buf.String())
	}
	var nilLog *DeprecationLog
	if nilLog.HostFallback("FISHHAWK_GATE_IMAGE") {
		t.Error("a nil DeprecationLog returned true")
	}
}

// TestValidVariableAndField pins the shared charsets the ingest reuses.
func TestValidVariableAndField(t *testing.T) {
	for v, want := range map[string]bool{"FISHHAWK_GATE_IMAGE": true, "FISHHAWKD_X1": true, "FISHHAWK_": false, "fishhawk_x": false, "OTHER_X": false, "FISHHAWK_X Y": false} {
		if got := ValidVariable(v); got != want {
			t.Errorf("ValidVariable(%q) = %v, want %v", v, got, want)
		}
	}
	for f, want := range map[string]bool{"stages[].verify.gate_image": true, "a": true, "": false, "A": false, "a-b": false, "a b": false} {
		if got := ValidField(f); got != want {
			t.Errorf("ValidField(%q) = %v, want %v", f, got, want)
		}
	}
}

// TestDefaultRegistry_ScopedPrepassEntry pins the first shipped entry
// (E118.30 / #6000) against the shared cross-module fixture
// testdata/wire/scoped_prepass_demand.json, which the runner's
// demandsource.Demand for the same field is also pinned to: the runner module
// cannot import this package, so the fixture is the only check that the two
// name the same field and variable. The entry is a runner entry for implement
// only, so a plan-stage upload synthesizes nothing for it.
func TestDefaultRegistry_ScopedPrepassEntry(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "scoped_prepass_demand.json"))
	if err != nil {
		t.Fatalf("read shared scoped_prepass demand fixture: %v", err)
	}
	var want struct {
		Field    string `json:"field"`
		Variable string `json:"variable"`
	}
	if err := json.Unmarshal(b, &want); err != nil || want.Field == "" || want.Variable == "" {
		t.Fatalf("decode fixture: %v (%+v)", err, want)
	}
	e, ok := Default().Lookup(want.Variable)
	if !ok {
		t.Fatalf("Default().Lookup(%q) found no entry, want the shipped #6000 entry", want.Variable)
	}
	if e.Variable != want.Variable || e.Field != want.Field || e.Process != ProcessRunner ||
		!reflect.DeepEqual(e.StageKinds, []run.StageType{run.StageTypeImplement}) {
		t.Errorf("entry = %+v, want {%s %s runner [implement]}", e, want.Variable, want.Field)
	}
	has := func(kind run.StageType) bool {
		for _, r := range Default().RunnerEntriesFor(kind) {
			if r.Variable == want.Variable && r.Field == want.Field {
				return true
			}
		}
		return false
	}
	if !has(run.StageTypeImplement) {
		t.Errorf("RunnerEntriesFor(implement) lacks %s", want.Field)
	}
	for _, kind := range []run.StageType{run.StageTypePlan, run.StageTypeReview, run.StageTypeAcceptance, run.StageTypeDeploy} {
		if has(kind) {
			t.Errorf("RunnerEntriesFor(%s) includes %s, want implement only", kind, want.Field)
		}
	}
}

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

func TestDefaultRegistry_AcceptanceReplay(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "acceptance_replay_validation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Fields []Entry `json:"fields"`
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	acceptance := fixture.Fields
	for i := range acceptance {
		acceptance[i].Process = ProcessRunner
		acceptance[i].StageKinds = []run.StageType{run.StageTypeAcceptance}
	}
	implement := []Entry{{
		Variable: "FISHHAWK_GATE_SCOPED_PREPASS", Field: "stages[].executor.verify.scoped_prepass",
		Process: ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement},
	}}
	reg := Default()
	if len(acceptance) != 2 || len(reg.Entries()) != 3 {
		t.Errorf("want two replay fields and three shipped entries, got %v and %v. Update configsource/README.md, mcpserver/README.md and docs/ARCHITECTURE.md §10 when changing the inventory", acceptance, reg.Entries())
	}
	for _, kind := range []run.StageType{run.StageTypeAcceptance, run.StageTypeImplement, run.StageTypePlan, run.StageTypeReview, run.StageTypeDeploy} {
		var want []Entry
		switch kind {
		case run.StageTypeAcceptance:
			want = acceptance
		case run.StageTypeImplement:
			want = implement
		}
		if got := reg.RunnerEntriesFor(kind); !reflect.DeepEqual(got, want) {
			t.Errorf("RunnerEntriesFor(%s) = %+v, want %+v", kind, got, want)
		}
	}
}
