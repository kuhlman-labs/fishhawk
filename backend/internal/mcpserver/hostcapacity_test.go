package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
)

// The test binary never reads the developer's real FISHHAWK_HOST_CAPACITY:
// NewServer-driven tests reach the host-dispatch marker, and a value set in
// the shell would change every marker body or fail it closed. Config.internal
// still wires the processHostCapacity variable, which is what
// TestConfigInternal_WiresLazyProcessHostCapacity pins.
func init() {
	processHostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: defaultHostCapacity, Source: hostCapacitySourceDefault}, nil)
}

// fixedHostCapacity is a resolver answering res and err.
func fixedHostCapacity(res hostCapacityResolution, err error) func() (hostCapacityResolution, error) {
	return func() (hostCapacityResolution, error) { return res, err }
}

// envLookup is a lookupEnv seam answering FISHHAWK_HOST_CAPACITY=value when
// set is true, and unset otherwise.
func envLookup(value string, set bool) func(string) (string, bool) {
	return func(key string) (string, bool) {
		if key == hostCapacityEnv && set {
			return value, true
		}
		return "", false
	}
}

// TestResolveHostCapacity pins every env state: unset is the default (sent as
// nothing), an integer in 1..64 (trimmed, sign allowed) is source env, and
// every other value, including set-but-empty, is an error wrapping
// errInvalidHostCapacity that names the variable and the value.
func TestResolveHostCapacity(t *testing.T) {
	ok := []struct {
		name, raw string
		set       bool
		want      int
		source    string
	}{
		{"unset", "", false, 3, hostCapacitySourceDefault},
		{"two", "2", true, 2, hostCapacitySourceEnv},
		{"padded", " 2 ", true, 2, hostCapacitySourceEnv},
		{"plus sign", "+2", true, 2, hostCapacitySourceEnv},
		{"lower bound", "1", true, 1, hostCapacitySourceEnv},
		{"upper bound", "64", true, 64, hostCapacitySourceEnv},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			res, err := resolveHostCapacity(envLookup(tc.raw, tc.set))
			if err != nil {
				t.Fatalf("resolveHostCapacity: %v", err)
			}
			if res.Capacity != tc.want || res.Source != tc.source {
				t.Errorf("resolution = %+v, want capacity %d source %s", res, tc.want, tc.source)
			}
			n, sent := res.declared()
			if wantSent := tc.source == hostCapacitySourceEnv; sent != wantSent || (sent && n != tc.want) {
				t.Errorf("declared() = %d, %v; want sent=%v", n, sent, wantSent)
			}
		})
	}
	for _, raw := range []string{"", "  ", "0", "-1", "65", "abc", "2.5", "0x2", "1e1"} {
		t.Run("invalid "+raw, func(t *testing.T) {
			res, err := resolveHostCapacity(envLookup(raw, true))
			if !errors.Is(err, errInvalidHostCapacity) {
				t.Fatalf("err = %v, want errInvalidHostCapacity", err)
			}
			if !strings.Contains(err.Error(), hostCapacityEnv) || !strings.Contains(err.Error(), `"`+raw+`"`) || !strings.Contains(err.Error(), "1..64") {
				t.Errorf("err = %q, want it to name %s, the value %q and the range 1..64", err, hostCapacityEnv, raw)
			}
			if res.Source != hostCapacitySourceInvalid {
				t.Errorf("source = %q, want invalid", res.Source)
			}
			if _, sent := res.declared(); sent {
				t.Error("an invalid value declares a capacity")
			}
		})
	}
}

// TestValidateHostCapacityEnv is the startup entry point: nil for unset and
// valid values, the resolver's error otherwise.
func TestValidateHostCapacityEnv(t *testing.T) {
	if err := ValidateHostCapacityEnv(envLookup("", false)); err != nil {
		t.Errorf("unset: %v", err)
	}
	if err := ValidateHostCapacityEnv(envLookup("4", true)); err != nil {
		t.Errorf("4: %v", err)
	}
	if err := ValidateHostCapacityEnv(envLookup("0", true)); !errors.Is(err, errInvalidHostCapacity) {
		t.Errorf("0: err = %v, want errInvalidHostCapacity", err)
	}
}

// TestResolveProcessHostCapacity runs the PRODUCTION read (#3969 carry-forward
// item 3): resolveProcessHostCapacity over the real process environment, which
// processHostCapacity wraps in sync.OnceValues. The test binary's init pins
// processHostCapacity, so this is the only test that reaches os.LookupEnv.
func TestResolveProcessHostCapacity(t *testing.T) {
	t.Run("set valid", func(t *testing.T) {
		t.Setenv(hostCapacityEnv, "5")
		res, err := resolveProcessHostCapacity()
		if err != nil || res.Capacity != 5 || res.Source != hostCapacitySourceEnv || res.Raw != "5" {
			t.Fatalf("resolveProcessHostCapacity() = %+v, %v; want capacity 5 from the env", res, err)
		}
	})
	t.Run("set invalid", func(t *testing.T) {
		t.Setenv(hostCapacityEnv, "0")
		res, err := resolveProcessHostCapacity()
		if !errors.Is(err, errInvalidHostCapacity) || res.Source != hostCapacitySourceInvalid {
			t.Fatalf("resolveProcessHostCapacity() = %+v, %v; want the invalid-capacity error", res, err)
		}
	})
	t.Run("unset", func(t *testing.T) {
		t.Setenv(hostCapacityEnv, "") // restores the caller's value on cleanup
		if err := os.Unsetenv(hostCapacityEnv); err != nil {
			t.Fatalf("unsetenv: %v", err)
		}
		res, err := resolveProcessHostCapacity()
		if err != nil || res.Capacity != defaultHostCapacity || res.Source != hostCapacitySourceDefault {
			t.Fatalf("resolveProcessHostCapacity() = %+v, %v; want the default %d", res, err, defaultHostCapacity)
		}
	})
}

// TestHostCapacityParity pins the mirrored constants to
// backend/internal/concurrency's.
func TestHostCapacityParity(t *testing.T) {
	if defaultHostCapacity != concurrency.DefaultHostCapacity {
		t.Errorf("defaultHostCapacity = %d, want concurrency.DefaultHostCapacity %d", defaultHostCapacity, concurrency.DefaultHostCapacity)
	}
	if maxHostCapacity != concurrency.MaxLimit {
		t.Errorf("maxHostCapacity = %d, want concurrency.MaxLimit %d", maxHostCapacity, concurrency.MaxLimit)
	}
	if capacityGroupName != concurrency.CapacityGroupName {
		t.Errorf("capacityGroupName = %q, want %q", capacityGroupName, concurrency.CapacityGroupName)
	}
	for _, label := range []string{"h1", ""} {
		if got, want := capacityGroupKeyFor(label), concurrency.CapacityGroupKey(label); got != want {
			t.Errorf("capacityGroupKeyFor(%q) = %q, want concurrency.CapacityGroupKey's %q", label, got, want)
		}
	}
}

// TestConfigInternal_WiresLazyProcessHostCapacity: the NewServer path wires
// processHostCapacity, and a config{} literal (nil resolver) sends no capacity.
func TestConfigInternal_WiresLazyProcessHostCapacity(t *testing.T) {
	c := Config{BackendURL: "http://x"}.internal()
	if c.hostCapacity == nil {
		t.Fatal("Config.internal().hostCapacity is nil, want the lazy processHostCapacity")
	}
	saved := processHostCapacity
	t.Cleanup(func() { processHostCapacity = saved })
	processHostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 7, Source: hostCapacitySourceEnv}, nil)
	if res, _ := newAPIClient(Config{BackendURL: "http://x"}.internal()).hostCapacityResolution(); res.Capacity != 7 {
		t.Errorf("NewServer-path client capacity = %+v, want the process value 7", res)
	}
	bare := newAPIClient(config{backendURL: "http://x"})
	if res, err := bare.hostCapacityResolution(); err != nil || res.Source != hostCapacitySourceDefault || res.Capacity != defaultHostCapacity {
		t.Errorf("nil resolver = %+v, %v; want the default, sent as nothing", res, err)
	}
}

// TestNewServer_DoesNotResolveHostCapacity pins the laziness: building the
// tool registry (fishhawkd's /mcp route does so per request) never reads the
// variable.
func TestNewServer_DoesNotResolveHostCapacity(t *testing.T) {
	saved := processHostCapacity
	t.Cleanup(func() { processHostCapacity = saved })
	calls := 0
	processHostCapacity = func() (hostCapacityResolution, error) {
		calls++
		return hostCapacityResolution{Source: hostCapacitySourceDefault, Capacity: defaultHostCapacity}, nil
	}
	_ = NewServer(Config{BackendURL: "http://x", APIToken: "tok"})
	if calls != 0 {
		t.Errorf("NewServer resolved the host capacity %d times, want 0 (lazy)", calls)
	}
}

// TestHostDispatchStage_NilCapacityResolverIsOldClient: a client with no
// capacity resolver is byte-identical to a pre-#4241 client.
func TestHostDispatchStage_NilCapacityResolverIsOldClient(t *testing.T) {
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`{"transitioned":true,"stage_state":"dispatched"}`))
	}))
	defer ts.Close()
	c := newAPIClient(config{backendURL: ts.URL, apiToken: "tok", hostLabel: fixedHostLabel("h1")})
	if _, err := c.HostDispatchStage(context.Background(), uuid.New(), uuid.New()); err != nil {
		t.Fatalf("HostDispatchStage: %v", err)
	}
	if gotBody != `{"host":"h1"}` {
		t.Errorf("body = %q, want the pre-#4241 {\"host\":\"h1\"}", gotBody)
	}
}

// declEnv is a lookupEnv seam over a fixed map.
func declEnv(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

// TestResolveHostImplementLimit (#5616 test 2): FISHHAWK_HOST_CAPACITY's parse
// rules. Unset is not set and no error; every invalid value, including
// set-but-empty, wraps errInvalidHostImplementLimit and names the variable,
// the value and 1..64.
func TestResolveHostImplementLimit(t *testing.T) {
	if n, set, err := resolveHostImplementLimit(declEnv(nil)); err != nil || set || n != 0 {
		t.Fatalf("unset = %d, %v, %v; want 0, false, nil", n, set, err)
	}
	for raw, want := range map[string]int{"2": 2, " 2 ": 2, "1": 1, "64": 64, "+3": 3} {
		n, set, err := resolveHostImplementLimit(declEnv(map[string]string{hostImplementLimitEnv: raw}))
		if err != nil || !set || n != want {
			t.Errorf("%q = %d, %v, %v; want %d, true, nil", raw, n, set, err, want)
		}
	}
	for _, raw := range []string{"0", "65", "", "  ", "x", "-1", "2.5"} {
		_, set, err := resolveHostImplementLimit(declEnv(map[string]string{hostImplementLimitEnv: raw}))
		if !errors.Is(err, errInvalidHostImplementLimit) || set {
			t.Errorf("%q: set=%v err=%v; want errInvalidHostImplementLimit", raw, set, err)
			continue
		}
		if !strings.Contains(err.Error(), hostImplementLimitEnv) || !strings.Contains(err.Error(), `"`+raw+`"`) || !strings.Contains(err.Error(), "1..64") {
			t.Errorf("%q: err = %q; want it to name %s, the value and 1..64", raw, err, hostImplementLimitEnv)
		}
	}
}

// TestResolveHostGroupLimits (#5662, ADR-104 A4 item 1): unset is (nil, nil);
// a valid list parses with whitespace around entries ignored; every named
// refusal mode wraps errInvalidHostGroupLimits, returns no map and names the
// variable and the offending entry (for too many entries, the bound; for a
// set-but-empty value, the dedicated "set but empty" wording, which is what
// pins that branch: the shared parser would refuse the empty entry anyway).
func TestResolveHostGroupLimits(t *testing.T) {
	if got, err := resolveHostGroupLimits(declEnv(nil)); err != nil || got != nil {
		t.Fatalf("unset = %v, %v; want nil, nil", got, err)
	}
	sixteen, wantSixteen := hdGroupLimitEntries(16)
	for raw, want := range map[string]map[string]int{
		"verify=2":                      {"verify": 2},
		" verify=2 , preview-target=3 ": {"verify": 2, "preview-target": 3},
		"verify=64":                     {"verify": 64},
		sixteen:                         wantSixteen,
	} {
		got, err := resolveHostGroupLimits(declEnv(map[string]string{hostGroupLimitsEnv: raw}))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q = %v, %v; want %v, nil", raw, got, err, want)
		}
	}
	for _, c := range hdInvalidGroupLimits() {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveHostGroupLimits(declEnv(map[string]string{hostGroupLimitsEnv: c.raw}))
			if !errors.Is(err, errInvalidHostGroupLimits) || got != nil {
				t.Fatalf("%q = %v, %v; want nil and errInvalidHostGroupLimits", c.raw, got, err)
			}
			for _, want := range []string{hostGroupLimitsEnv, c.names} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q: err = %q; want it to contain %q", c.raw, err, want)
				}
			}
		})
	}
}

// hdGroupLimitEntries builds a list of n distinct valid entries g0=1,g1=1,...
// and the map it parses to.
func hdGroupLimitEntries(n int) (string, map[string]int) {
	entries := make([]string, 0, n)
	want := make(map[string]int, n)
	for i := range n {
		name := "g" + strconv.Itoa(i)
		entries = append(entries, name+"=1")
		want[name] = 1
	}
	return strings.Join(entries, ","), want
}

// hdInvalidGroupLimits is one row per FISHHAWK_HOST_GROUP_LIMITS refusal mode;
// names is the text the refusal must carry besides the variable.
func hdInvalidGroupLimits() []struct{ name, raw, names string } {
	seventeen, _ := hdGroupLimitEntries(17)
	return []struct{ name, raw, names string }{
		{"duplicate", "verify=2,verify=3", `entry "verify=3" duplicates`},
		{"reserved capacity", "capacity=2", `entry "capacity=2" names the reserved group`},
		{"reserved implement", "verify=2,implement=2", `entry "implement=2" names the reserved group`},
		{"uppercase name", "Verify=2", `entry "Verify=2" has an invalid name`},
		{"leading dash name", "-x=2", `entry "-x=2" has an invalid name`},
		{"value zero", "verify=0", `entry "verify=0" has an invalid value`},
		{"value 65", "verify=65", `entry "verify=65" has an invalid value`},
		{"non-integer", "verify=x", `entry "verify=x" has an invalid value`},
		{"missing equals", "verify", `entry "verify" is not <name>=<n>`},
		{"trailing comma", "verify=2,", `entry "" is empty`},
		{"seventeen entries", seventeen, "holds 17 entries; at most 16 are allowed"},
		{"set but empty", "", `="" is set but empty`},
		{"whitespace only", "  ", `="  " is set but empty`},
	}
}

// TestResolveHostDeclaration (#5616 condition C1b): unset, capacity only,
// implement only, group limits only (#5662) and combinations. An unset value is
// a nil pointer or map, and an unset FISHHAWK_HOST_CAPACITY never declares the
// default 3. An invalid value of any variable is an error.
func TestResolveHostDeclaration(t *testing.T) {
	deref := func(p *int) string {
		if p == nil {
			return "nil"
		}
		return strconv.Itoa(*p)
	}
	for _, c := range []struct {
		name            string
		env             map[string]string
		wantCap, wantIm string
		wantGroups      map[string]int
		configured      bool
	}{
		{name: "unset", env: nil, wantCap: "nil", wantIm: "nil"},
		{name: "capacity only", env: map[string]string{hostCapacityEnv: "4"}, wantCap: "4", wantIm: "nil", configured: true},
		{name: "implement only", env: map[string]string{hostImplementLimitEnv: "2"}, wantCap: "nil", wantIm: "2", configured: true},
		{name: "both", env: map[string]string{hostCapacityEnv: "4", hostImplementLimitEnv: "2"}, wantCap: "4", wantIm: "2", configured: true},
		{name: "group limits only", env: map[string]string{hostGroupLimitsEnv: "verify=2"}, wantCap: "nil", wantIm: "nil", wantGroups: map[string]int{"verify": 2}, configured: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, err := resolveHostDeclaration(declEnv(c.env))
			if err != nil {
				t.Fatalf("resolveHostDeclaration: %v", err)
			}
			if deref(d.Capacity) != c.wantCap || deref(d.ImplementLimit) != c.wantIm || !reflect.DeepEqual(d.GroupLimits, c.wantGroups) || d.configured() != c.configured {
				t.Fatalf("declaration = capacity %s implement %s groups %v configured %v; want %s, %s, %v, %v",
					deref(d.Capacity), deref(d.ImplementLimit), d.GroupLimits, d.configured(), c.wantCap, c.wantIm, c.wantGroups, c.configured)
			}
		})
	}
	for name, env := range map[string]map[string]string{
		"invalid capacity":     {hostCapacityEnv: "0", hostImplementLimitEnv: "2"},
		"invalid implement":    {hostCapacityEnv: "4", hostImplementLimitEnv: "65"},
		"invalid group limits": {hostCapacityEnv: "4", hostGroupLimitsEnv: "capacity=2"},
	} {
		if d, err := resolveHostDeclaration(declEnv(env)); err == nil || d.configured() {
			t.Errorf("%s: declaration %+v err %v; want an error and no declaration", name, d, err)
		}
	}
}

// TestQueueTTLParity (#5616 test 11) pins the dispatcher's QueueTTL mirror,
// and so HostDispatchMaxInterval, to concurrency.QueueTTL.
func TestQueueTTLParity(t *testing.T) {
	if hostDispatchQueueTTL != concurrency.QueueTTL {
		t.Fatalf("hostDispatchQueueTTL = %s; want concurrency.QueueTTL %s", hostDispatchQueueTTL, concurrency.QueueTTL)
	}
	if HostDispatchMaxInterval != concurrency.QueueTTL/2 {
		t.Fatalf("HostDispatchMaxInterval = %s; want half of concurrency.QueueTTL (%s)", HostDispatchMaxInterval, concurrency.QueueTTL/2)
	}
}
