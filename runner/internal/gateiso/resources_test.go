package gateiso

import (
	"reflect"
	"strings"
	"testing"
)

// TestParseMemory: one row per accepted form and one per refusal mode. Every
// refusal names the offending value; the overflow rows assert the
// overflow-specific error, and 17179869185g (2^34+1 GiB) wraps a 64-bit
// product to exactly 1 GiB — positive and above the floor — so only the
// overflow guard refuses it.
func TestParseMemory(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		wantErr   string // substring beyond the value; "" = accept
	}{
		{"", "", ""},
		{"   ", "", ""},
		{"6g", "6g", ""},
		{" 512M ", "512m", ""},
		{"6291456", "6291456", ""},
		{"6m", "6m", ""},
		{"6291456b", "6291456b", ""},
		{"lots", "", "want a positive whole number"},
		{"1.5g", "", "want a positive whole number"},
		{"-1g", "", "want a positive whole number"},
		{"4x", "", "want a positive whole number"},
		{"4gb", "", "want a positive whole number"},
		{"0", "", "want a positive whole number"},
		{"5m", "", "below the runtime's 6m minimum"},
		{"6291455", "", "below the runtime's 6m minimum"},
		{"17179869185g", "", "overflows"},
		{"99999999999g", "", "overflows"},
		{"99999999999999999999", "", "overflows"},
	} {
		got, err := ParseMemory(tc.raw)
		if tc.wantErr == "" {
			if err != nil || got != tc.want {
				t.Errorf("ParseMemory(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("ParseMemory(%q) = %q, want a refusal", tc.raw, got)
			continue
		}
		for _, w := range []string{`"` + tc.raw + `"`, tc.wantErr} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("ParseMemory(%q) error %q does not name %q", tc.raw, err, w)
			}
		}
	}
}

// TestParseCPUs: accepted forms return the canonical value; each refusal
// names the value. The above-host row is checked against a PINNED host count
// (hostCPUs=4), and hostCPUs=0 disables the host check.
func TestParseCPUs(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		host     int
		want     string
		wantErrs []string // nil = accept
	}{
		{"", 4, "", nil},
		{"4", 4, "4", nil},
		{"1.5", 4, "1.5", nil},
		{"0.25", 4, "0.25", nil},
		{" 2 ", 4, "2", nil},
		{"4.00", 4, "4", nil},
		{"0.01", 4, "0.01", nil},
		{"64", 0, "64", nil},
		{"abc", 4, "", []string{`"abc"`, "want a decimal number"}},
		{"1.234", 4, "", []string{`"1.234"`, "want a decimal number"}},
		{"-1", 4, "", []string{`"-1"`, "want a decimal number"}},
		{"0", 4, "", []string{`"0"`, "below 0.01"}},
		{"0.00", 4, "", []string{`"0.00"`, "below 0.01"}},
		{"0.001", 4, "", []string{`"0.001"`}},
		{"4.5", 4, "", []string{`"4.5"`, "above the runner host's 4 CPUs"}},
		{"5", 4, "", []string{`"5"`, "above the runner host's 4 CPUs"}},
	} {
		got, err := ParseCPUs(tc.raw, tc.host)
		if tc.wantErrs == nil {
			if err != nil || got != tc.want {
				t.Errorf("ParseCPUs(%q, %d) = %q, %v; want %q", tc.raw, tc.host, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("ParseCPUs(%q, %d) = %q, want a refusal naming %v", tc.raw, tc.host, got, tc.wantErrs)
			continue
		}
		for _, w := range tc.wantErrs {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("ParseCPUs(%q, %d) error %q does not name %q", tc.raw, tc.host, err, w)
			}
		}
	}
}

func TestResources_Args(t *testing.T) {
	for _, tc := range []struct {
		r    Resources
		want []string
	}{
		{Resources{}, nil},
		{Resources{Memory: "6g"}, []string{"--memory=6g"}},
		{Resources{CPUs: "1.5"}, []string{"--cpus=1.5"}},
		{Resources{Memory: "6g", CPUs: "4"}, []string{"--memory=6g", "--cpus=4"}},
	} {
		if got := tc.r.Args(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v.Args() = %q, want %q", tc.r, got, tc.want)
		}
		if tc.r.Bounded() != (tc.want != nil) {
			t.Errorf("%+v.Bounded() = %t", tc.r, tc.r.Bounded())
		}
	}
}

// TestResources_GateEnv pins the derivation: GOMAXPROCS=ceil(C) and
// FISHHAWK_TEST_P=clamp(floor(C/2), 1, DefaultTestParallelism). Row 14 pins
// the clamp, row 0.25 the floor of 1, row 1.5 the ceiling.
func TestResources_GateEnv(t *testing.T) {
	for _, tc := range []struct {
		cpus         string
		procs, testP string
	}{
		{"0.25", "1", "1"},
		{"1", "1", "1"},
		{"1.5", "2", "1"},
		{"2", "2", "1"},
		{"4", "4", "2"},
		{"6", "6", "3"},
		{"8", "8", "4"},
		{"14", "14", "4"},
	} {
		got := Resources{CPUs: tc.cpus}.GateEnv()
		want := []string{"GOMAXPROCS=" + tc.procs, "FISHHAWK_TEST_P=" + tc.testP}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("cpus %s: GateEnv = %q, want %q", tc.cpus, got, want)
		}
	}
	for _, r := range []Resources{{}, {Memory: "6g"}, {CPUs: "abc"}, {CPUs: "NaN"}, {CPUs: "0"}} {
		if got := r.GateEnv(); got != nil {
			t.Errorf("%+v.GateEnv() = %q, want nil (only a positive CPU bound derives anything)", r, got)
		}
	}
}

func envCount(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			n++
		}
	}
	return n
}

// TestWithResourceEnv: each derived key occurs exactly once, LAST; a value
// above the derived one is lowered, a value below it is kept (approval G2:
// the bound never raises an operator's setting), a malformed or non-positive
// one takes the derived value, and the input is never mutated.
func TestWithResourceEnv(t *testing.T) {
	bound := Resources{Memory: "6g", CPUs: "4"}
	for _, tc := range []struct {
		name         string
		in           []string
		procs, testP string
	}{
		{"above derived is lowered", []string{"GOMAXPROCS=64", "A=1", "FISHHAWK_TEST_P=16", "B=2"}, "4", "2"},
		{"below derived is kept", []string{"GOMAXPROCS=3", "A=1", "FISHHAWK_TEST_P=1", "B=2"}, "3", "1"},
		{"equal to derived", []string{"GOMAXPROCS=4", "FISHHAWK_TEST_P=2"}, "4", "2"},
		{"absent takes derived", []string{"A=1"}, "4", "2"},
		{"malformed takes derived", []string{"GOMAXPROCS=two", "FISHHAWK_TEST_P= 1"}, "4", "2"},
		{"non-positive takes derived", []string{"GOMAXPROCS=0", "FISHHAWK_TEST_P=-1"}, "4", "2"},
		{"last occurrence decides", []string{"GOMAXPROCS=1", "GOMAXPROCS=64"}, "4", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]string(nil), tc.in...)
			got := WithResourceEnv(in, bound)
			if !reflect.DeepEqual(in, tc.in) {
				t.Fatalf("input mutated: %q", in)
			}
			if envCount(got, "GOMAXPROCS") != 1 || envCount(got, TestParallelismEnvKey) != 1 {
				t.Fatalf("env %q: want exactly one GOMAXPROCS and one %s", got, TestParallelismEnvKey)
			}
			tail := got[len(got)-2:]
			want := []string{"GOMAXPROCS=" + tc.procs, TestParallelismEnvKey + "=" + tc.testP}
			if !reflect.DeepEqual(tail, want) {
				t.Errorf("env tail = %q, want %q (full %q)", tail, want, got)
			}
		})
	}
	t.Run("unbounded and memory-only return an equal copy", func(t *testing.T) {
		in := []string{"GOMAXPROCS=64", "FISHHAWK_TEST_P=16"}
		for _, r := range []Resources{{}, {Memory: "6g"}} {
			got := WithResourceEnv(in, r)
			if !reflect.DeepEqual(got, in) {
				t.Errorf("%+v: env = %q, want %q unchanged", r, got, in)
			}
			if len(got) > 0 && &got[0] == &in[0] {
				t.Errorf("%+v: returned the input slice, want a copy", r)
			}
		}
	})
}

// TestResources_ValidateRefusesHandBuilt: validate re-applies the grammars
// and floors and requires the normalized form, so a hand-built value cannot
// render a token ParseMemory / ParseCPUs would not have produced.
func TestResources_ValidateRefusesHandBuilt(t *testing.T) {
	for _, r := range []Resources{
		{Memory: "1g,--privileged"},
		{Memory: "5m"},
		{Memory: "6G"},
		{Memory: " 6g"},
		{CPUs: "0"},
		{CPUs: "4.00"},
		{CPUs: "4 --privileged"},
	} {
		if err := r.validate(); err == nil {
			t.Errorf("%+v.validate() = nil, want a refusal", r)
		}
	}
	for _, r := range []Resources{{}, {Memory: "6g", CPUs: "4"}, {CPUs: "64"}} {
		if err := r.validate(); err != nil {
			t.Errorf("%+v.validate() = %v, want nil (no host check)", r, err)
		}
	}
}

// TestParseTestOverlap (#5819): surrounding space is trimmed like ParseCPUs;
// empty or whitespace-only is the RUNNER's default "0" (the sequential loop;
// operator decision, unlike standalone scripts/test's lanes-on default);
// after trimming exactly "0" or "1" is accepted and every other value is
// refused with an error naming it. The default is pinned as the literal "0",
// so flipping DefaultTestOverlap back to "1" fails here.
func TestParseTestOverlap(t *testing.T) {
	if DefaultTestOverlap != "0" {
		t.Errorf("DefaultTestOverlap = %q, want \"0\": verify gates run the sequential loop unless the operator opts in", DefaultTestOverlap)
	}
	for _, tc := range []struct{ raw, want string }{
		{"", "0"},
		{"   ", "0"},
		{"\t\n", "0"},
		{" 1 ", "1"},
		{"\t0\n", "0"},
		{"0", "0"},
		{"1", "1"},
	} {
		got, err := ParseTestOverlap(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseTestOverlap(%q) = %q, %v; want %q, nil", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"2", "yes", "on", "true", "01", "-1", "0 1", "off", "false"} {
		got, err := ParseTestOverlap(raw)
		if err == nil {
			t.Errorf("ParseTestOverlap(%q) = %q, nil; want a refusal", raw, got)
			continue
		}
		if got != "" {
			t.Errorf("ParseTestOverlap(%q) returned %q with its error; want \"\"", raw, got)
		}
		if msg := err.Error(); !strings.Contains(msg, `"`+raw+`"`) || !strings.Contains(msg, "want 0 or 1") {
			t.Errorf("ParseTestOverlap(%q) error %q: want it to name the value and \"want 0 or 1\"", raw, msg)
		}
	}
}

// TestWithTestOverlapEnv: the key occurs exactly once, last, with the given
// value (a prior value is dropped, not kept); an empty v returns an equal
// copy; the input is never mutated.
func TestWithTestOverlapEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		v    string
	}{
		{"absent", []string{"A=1", "B=2"}, "0"},
		{"prior value replaced", []string{"FISHHAWK_TEST_OVERLAP=1", "A=1", "FISHHAWK_TEST_OVERLAP=junk", "B=2"}, "0"},
		{"prior equal value", []string{"FISHHAWK_TEST_OVERLAP=1", "A=1"}, "1"},
		{"nil env", nil, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]string(nil), tc.in...)
			got := WithTestOverlapEnv(in, tc.v)
			if !reflect.DeepEqual(in, tc.in) {
				t.Fatalf("input mutated: %q", in)
			}
			if n := envCount(got, TestOverlapEnvKey); n != 1 {
				t.Fatalf("env %q: %d %s entries, want exactly 1", got, n, TestOverlapEnvKey)
			}
			if last := got[len(got)-1]; last != TestOverlapEnvKey+"="+tc.v {
				t.Errorf("last entry = %q, want %s=%s (full %q)", last, TestOverlapEnvKey, tc.v, got)
			}
			if len(got) != len(tc.in)-envCount(tc.in, TestOverlapEnvKey)+1 {
				t.Errorf("env %q: other entries were added or dropped", got)
			}
		})
	}
	t.Run("empty value returns an equal copy", func(t *testing.T) {
		in := []string{"FISHHAWK_TEST_OVERLAP=0", "A=1"}
		got := WithTestOverlapEnv(in, "")
		if !reflect.DeepEqual(got, in) {
			t.Errorf("env = %q, want %q unchanged", got, in)
		}
		if &got[0] == &in[0] {
			t.Error("returned the input slice, want a copy")
		}
	})
}

// TestContainerEnv_FishhawkTestKeysDenied (#5819): ContainerEnv's allow-list
// is called DIRECTLY on a constructed sanitized slice (isolated from
// sanitizeEnv), so an ambient FISHHAWK_TEST_* key — the overlap switch
// included — never crosses into a gate container (negative control). The
// runner's own pin arrives as an extra and does cross (positive control).
func TestContainerEnv_FishhawkTestKeysDenied(t *testing.T) {
	sanitized := []string{"FISHHAWK_TEST_FOO=1", "FISHHAWK_TEST_P=9", "FISHHAWK_TEST_OVERLAP=0", "TZ=UTC"}
	got := ContainerEnv(sanitized, nil)
	for _, kv := range got {
		if strings.HasPrefix(kv, "FISHHAWK_TEST_") {
			t.Errorf("ambient %q crossed into the container env %q", kv, got)
		}
	}
	if envCount(got, "TZ") != 1 {
		t.Errorf("env %q: allowed TZ dropped; the fixture no longer exercises the allow-list", got)
	}
	got = ContainerEnv(sanitized, []string{TestOverlapEnvKey + "=1"})
	if n := envCount(got, TestOverlapEnvKey); n != 1 || !containsEnv(got, TestOverlapEnvKey+"=1") {
		t.Errorf("env %q: want exactly one %s=1 from the extra", got, TestOverlapEnvKey)
	}
	for _, kv := range got {
		if strings.HasPrefix(kv, "FISHHAWK_TEST_") && kv != TestOverlapEnvKey+"=1" {
			t.Errorf("unexpected %q in the container env %q", kv, got)
		}
	}
}
