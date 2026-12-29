package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// Literal replies avoid deriving the evidence from the decoder's own checks.
// Reorder the named groups to distinguish a name join from a positional zip.
const (
	doctorCap     = `{"kind":"capacity","group":"host:doc-pin:capacity","limit":4,"source":"declaration"}`
	doctorVerify  = `{"kind":"host_group","name":"verify","group":"local-verify:doc-pin","limit":3,"source":"declaration"}`
	doctorPreview = `{"kind":"host_group","name":"preview-target","group":"host:doc-pin:preview-target","limit":1,"source":"default"}`
	doctorAlpha   = `{"kind":"host_group","name":"alpha","group":"host:doc-pin:alpha","limit":2,"source":"fishhawkd_default"}`
	doctorImpl    = `{"kind":"implement","group":"local-implement:doc-pin","limit":2,"source":"fishhawkd_default"}`
	doctorFlag    = `"implement_ceiling_configured":true,`
	doctorReply   = `{"host_label":"doc-pin","heartbeat":"fresh",` + doctorFlag + `"groups":[` + doctorCap + "," + doctorAlpha + "," + doctorPreview + "," + doctorVerify + "," + doctorImpl + "]}"
)

type groupFixture struct {
	body             string
	status           int
	failure          error
	env              map[string]string
	remote, runBound bool
	runtime          *doctorGateRuntime
	label            string
}
type groupResult struct {
	*hostCapacityRung
	raw    string
	reads  []string
	probes int
}

type doctorFailureTransport struct {
	http.RoundTripper
	failure error
}

func (d doctorFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/capacity") {
		return nil, d.failure
	}
	return d.RoundTripper.RoundTrip(req)
}

func (f groupFixture) call(t *testing.T) groupResult {
	t.Helper()
	var got groupResult
	if f.body == "" {
		f.body = doctorReply
	}
	if f.label == "" {
		f.label = "doc-pin"
	}
	if f.status == 0 {
		f.status = http.StatusOK
	}
	fb, srv := newDoctorFakeBackend(t)
	fb.capStatus, fb.capBody = f.status, f.body
	if f.env == nil {
		f.env = map[string]string{}
	}
	f.env[hostDispatchStateDirEnv] = t.TempDir()
	r := newResolver(srv, f.env)
	var paths []string
	r.api.http.Transport = awaitChildrenTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/capacity") {
			paths = append(paths, req.Method+" "+req.URL.EscapedPath())
		}
		srv.Config.Handler.ServeHTTP(w, req)
	})}
	if f.failure != nil {
		r.api.http.Transport = doctorFailureTransport{r.api.http.Transport, f.failure}
	}
	r.api.hostLabel = fixedHostLabel(f.label)
	r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 7, Source: "env", Raw: "7"}, nil)
	r.localHostRungs, r.runBoundToken = !f.remote, f.runBound
	lookup := r.lookupEnv
	r.lookupEnv = func(k string) (string, bool) {
		got.reads = append(got.reads, k)
		return lookup(k)
	}
	r.gateProbe = func(context.Context) doctorGateRuntime {
		got.probes++
		if f.runtime != nil {
			return *f.runtime
		}
		return doctorGateRuntime{runtime: "docker", memoryBytes: 12 << 30, cpus: 8}
	}
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	m := buildServer(config{})
	registerDoctor(m, r)
	cs := toolSessionWithCapabilities(t, m, nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "fishhawk_doctor", Arguments: map[string]any{"repo": "x/y"}})
	if err != nil || res.IsError {
		t.Fatalf("doctor failed: %v %+v", err, res)
	}
	wire, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out DoctorOutput
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatal(err)
	}
	if out.Report.Repo != "x/y" || out.Report.App.InstallationID != 4242 || out.HostCapacity == nil {
		t.Fatalf("report or rung lost: %s", wire)
	}
	got.hostCapacityRung, got.raw = out.HostCapacity, string(wire)
	if f.failure == nil && (!slices.Equal(fb.capHosts, []string{f.label}) || !slices.Equal(paths, []string{"GET /v0/host-dispatchers/" + strings.ReplaceAll(f.label, "/", "%2F") + "/capacity"})) {
		t.Fatalf("capacity GETs: %v labels: %v", paths, fb.capHosts)
	}
	if !f.remote && !f.runBound && !slices.Equal(got.reads, []string{hostImplementLimitEnv, hostGroupLimitsEnv}) {
		t.Fatalf("local lookups: %v", got.reads)
	}
	return got
}

func requireDoctorText(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %q", part, text)
		}
	}
}

func checkDoctorRows(t *testing.T, r *hostCapacityRung, want ...string) {
	t.Helper()
	var got []string
	for _, row := range r.GroupChecks {
		v := hostGroupLimitsEnv
		if row.Name == "implement" {
			v = hostImplementLimitEnv
		}
		if row.Variable != v {
			t.Errorf("%s: variable %q want %s", row.Name, row.Variable, v)
		}
		got = append(got, fmt.Sprintf("%s/%s/%d/%s", row.Name, row.LocalSource, row.LocalLimit, row.Check))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("group_checks = %v, want %v", got, want)
	}
}

func TestDoctor_HostGroupDrift(t *testing.T) {
	env := map[string]string{hostImplementLimitEnv: "6", hostGroupLimitsEnv: "verify=5,preview-target=4,alpha=3"}
	got := (groupFixture{env: env}).call(t)
	v := got.Governing
	if v == nil || v.Capacity != 4 || v.Source != "declaration" || got.GoverningCheck != "mismatch" {
		t.Fatalf("governing capacity = %+v, want declaration 4 mismatch", v)
	}
	if c := v.ImplementCeiling; c == nil || !c.Configured || c.Limit != 2 || c.Source != "fishhawkd_default" || v.HostImplementLimit != nil {
		t.Fatalf("ceiling = %+v, want fishhawkd_default 2", c)
	}
	want := []hostGroupGoverningView{
		{Name: "alpha", Group: "host:doc-pin:alpha", Limit: 2, Source: "fishhawkd_default"},
		{Name: "preview-target", Group: "host:doc-pin:preview-target", Limit: 1, Source: "default"},
		{Name: "verify", Group: "local-verify:doc-pin", Limit: 3, Source: "declaration"},
	}
	if !reflect.DeepEqual(v.HostGroups, want) {
		t.Fatalf("served groups = %+v, want %+v", v.HostGroups, want)
	}
	checkDoctorRows(t, got.hostCapacityRung, "implement/env/6/mismatch", "verify/env/5/mismatch", "preview-target/env/4/mismatch", "alpha/env/3/mismatch")
	requireDoctorText(t, got.Warning, "FISHHAWK_HOST_CAPACITY=7", "governing 4", "capacity_warning", "FISHHAWK_GATE_IMAGE", "Align or unset FISHHAWK_HOST_GROUP_LIMITS", "Align or unset FISHHAWK_HOST_IMPLEMENT_LIMIT", "another account partition")
	for _, text := range []string{got.Note, got.Warning} {
		requireDoctorText(t, text, "local-implement:doc-pin host ceiling 2 (source fishhawkd_default)", "FISHHAWK_HOST_IMPLEMENT_LIMIT=6 here (mismatch)",
			"local-verify:doc-pin at 3 (source declaration), FISHHAWK_HOST_GROUP_LIMITS=5 here (mismatch)",
			"host:doc-pin:preview-target at 1 (source default), FISHHAWK_HOST_GROUP_LIMITS=4 here (mismatch)",
			"host:doc-pin:alpha at 2 (source fishhawkd_default), FISHHAWK_HOST_GROUP_LIMITS=3 here (mismatch)")
	}
	t.Run("local only", func(t *testing.T) {
		g := (groupFixture{env: map[string]string{hostGroupLimitsEnv: "zeta=5"}}).call(t)
		checkDoctorRows(t, g.hostCapacityRung, "implement/unset/0/not_set", "verify/unset/0/not_set", "preview-target/unset/0/not_set", "alpha/unset/0/not_set", "zeta/env/5/unverified")
		requireDoctorText(t, g.Warning, "zeta unverified, FISHHAWK_HOST_GROUP_LIMITS=5", "Check the dispatcher's FISHHAWK_HOST_GROUP_LIMITS")
		if len(g.Governing.HostGroups) != 3 || strings.Contains(g.raw, "host:doc-pin:zeta") {
			t.Fatal("invented a served zeta")
		}
	})
	t.Run("escaped GET", func(t *testing.T) {
		label := "two/parts"

		g := (groupFixture{label: label, body: strings.ReplaceAll(doctorReply, "doc-pin", label)}).call(t)
		if g.Governing == nil {
			t.Fatalf("escaped label: %s", g.GoverningError)
		}
	})
}

func TestDoctor_HostGroupInputs(t *testing.T) {
	for _, tc := range []struct{ name, impl, groups, ic, vc, pc, ac string }{
		{"match", "2", "alpha=2,verify=3,preview-target=1", "env/2/match", "env/3/match", "env/1/match", "env/2/match"},
		{"unset", "-", "-", "unset/0/not_set", "unset/0/not_set", "unset/0/not_set", "unset/0/not_set"},
		{"both empty", "", "", "invalid/0/invalid", "invalid/0/invalid", "invalid/0/invalid", "invalid/0/invalid"},
		{"empty implement", "", "verify=3", "invalid/0/invalid", "env/3/match", "unset/0/not_set", "unset/0/not_set"},
		{"blank implement", " \t", "verify=3", "invalid/0/invalid", "env/3/match", "unset/0/not_set", "unset/0/not_set"},
		{"invalid implement", "SECRET-65", "verify=3", "invalid/0/invalid", "env/3/match", "unset/0/not_set", "unset/0/not_set"},
		{"empty groups", "2", "", "env/2/match", "invalid/0/invalid", "invalid/0/invalid", "invalid/0/invalid"},
		{"blank groups", "2", " \t", "env/2/match", "invalid/0/invalid", "invalid/0/invalid", "invalid/0/invalid"},
		{"invalid groups", "2", "verify=3,SECRET-65", "env/2/match", "invalid/0/invalid", "invalid/0/invalid", "invalid/0/invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{gateImageEnv: "pinned"}
			if tc.impl != "-" {
				env[hostImplementLimitEnv] = tc.impl
			}
			if tc.groups != "-" {
				env[hostGroupLimitsEnv] = tc.groups
			}
			g := (groupFixture{env: env}).call(t)
			checkDoctorRows(t, g.hostCapacityRung, "implement/"+tc.ic, "verify/"+tc.vc, "preview-target/"+tc.pc, "alpha/"+tc.ac)
			if strings.Contains(g.raw, "SECRET-65") {
				t.Fatal("raw invalid value leaked")
			}
			requireDoctorText(t, g.Note, "this MCP process only", "shim does not read FISHHAWK_HOST_IMPLEMENT_LIMIT or FISHHAWK_HOST_GROUP_LIMITS from a checkout .env", "dispatcher may still declare them")
			if strings.HasPrefix(tc.ic, "invalid") {
				requireDoctorText(t, g.Warning, "Invalid FISHHAWK_HOST_IMPLEMENT_LIMIT", "integer in 1..64 or unset")
			}
			if strings.HasPrefix(tc.vc, "invalid") {
				requireDoctorText(t, g.Warning, "Invalid FISHHAWK_HOST_GROUP_LIMITS", "16 comma-separated name=limit")
			}
		})
	}
}

func TestDoctor_HostGroupReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		failure error
		remedy  string
	}{
		{"run bound", 403, `{"error":{"code":"run_token_forbidden"}}`, nil, "non-run-bound token holding read:audit"},
		{"scope", 403, `{"error":{"code":"insufficient_scope"}}`, nil, "read:audit"},
		{"older", 404, `{"error":{"code":"not_found"}}`, nil, "upgrade fishhawkd"},
		{"internal", 500, `{"error":{"code":"internal_error"}}`, nil, "FISHHAWK_BACKEND_URL"},
		{"unavailable", 503, `{"error":{"code":"service_unavailable"}}`, nil, "FISHHAWK_BACKEND_URL"},
		{"transport", 0, "", errors.New("bad\a" + strings.Repeat("x", 2000)), "FISHHAWK_BACKEND_URL"},
		{"timeout", 0, "", context.DeadlineExceeded, "slow or hung"},
		{"bad JSON", 200, "{", nil, "FISHHAWK_BACKEND_URL"},
		{"missing capacity", 200, strings.Replace(doctorReply, doctorCap+",", "", 1), nil, "no kind=capacity"},
		{"wrong label", 200, strings.Replace(doctorReply, "doc-pin", "different", 1), nil, "FISHHAWK_BACKEND_URL"},
		{"wrong key", 200, strings.Replace(doctorReply, "host:doc-pin:capacity", "host:other:capacity", 1), nil, "FISHHAWK_BACKEND_URL"},
		{"cleaned key", 200, strings.Replace(doctorReply, "host:doc-pin:capacity", `host:doc-pin:capacity\u0007`, 1), nil, "FISHHAWK_BACKEND_URL"},
		{"zero capacity", 200, strings.Replace(doctorReply, `"limit":4`, `"limit":0`, 1), nil, "FISHHAWK_BACKEND_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := (groupFixture{status: tc.status, body: tc.body, failure: tc.failure, env: map[string]string{hostImplementLimitEnv: "2", hostGroupLimitsEnv: "alpha=2,verify=3,preview-target=1"}}).call(t)
			if g.Governing != nil || strings.Contains(g.raw, `"governing":`) || g.GoverningCheck != "unverified" || g.GoverningError == "" || len(g.GoverningError) > hostdispatcher.MaxTextLen+len("…") || strings.ContainsRune(g.GoverningError, '\a') {
				t.Fatalf("invalid failure result: %+v", g.hostCapacityRung)
			}
			checkDoctorRows(t, g.hostCapacityRung, "implement/env/2/unverified", "verify/env/3/unverified", "preview-target/env/1/unverified")
			if g.probes != 0 || g.GateContainerBound.Reason != "implement_unverified" || strings.Contains(g.Warning, gateImageEnv) || strings.Contains(g.raw, `"check":"match"`) {
				t.Fatalf("inferred from failed read: %s", g.raw)
			}
			requireDoctorText(t, g.Warning, tc.remedy, "does not claim a match")
		})
	}
}

func TestDoctor_ImplementCompatibility(t *testing.T) {
	without := strings.Replace(doctorReply, ","+doctorImpl, "", 1)
	legacy := strings.Replace(without, doctorFlag, "", 1)
	uncapped := strings.Replace(without, ":true", ":false", 1)
	declared := strings.Replace(doctorReply, doctorImpl, strings.Replace(doctorImpl, "fishhawkd_default", "declaration", 1), 1)
	addLegacy := func(body string, limit int) string {
		return strings.Replace(body, "{", fmt.Sprintf(`{"host_implement_limit":%d,`, limit), 1)
	}
	for _, tc := range []struct{ name, body, check string }{
		{"absent", legacy, "unverified"},
		{"absent legacy", addLegacy(legacy, 2), "unverified"},
		{"invalid legacy", addLegacy(legacy, 65), "unverified"},
		{"zero legacy", addLegacy(legacy, 0), "unverified"},
		{"null", strings.Replace(without, ":true", ":null", 1), "unverified"},
		{"false", uncapped, "mismatch"},
		{"true", addLegacy(declared, 2), "match"},
		{"false entry", strings.Replace(doctorReply, ":true", ":false", 1), "unverified"},
		{"false declaration", addLegacy(uncapped, 2), "unverified"},
		{"missing", without, "unverified"},
		{"duplicate", strings.Replace(doctorReply, doctorImpl, doctorImpl+","+doctorImpl, 1), "unverified"},
		{"wrong key", strings.Replace(doctorReply, "local-implement:doc-pin", "local-implement:other", 1), "unverified"},
		{"wrong source", strings.Replace(doctorReply, doctorImpl, strings.Replace(doctorImpl, "fishhawkd_default", "default", 1), 1), "unverified"},
		{"conflict", addLegacy(declared, 3), "unverified"},
		{"default with declaration", addLegacy(doctorReply, 2), "unverified"},
		{"high", strings.Replace(doctorReply, doctorImpl, strings.Replace(doctorImpl, ":2", ":65", 1), 1), "unverified"},
		{"zero", strings.Replace(doctorReply, doctorImpl, strings.Replace(doctorImpl, ":2", ":0", 1), 1), "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := (groupFixture{body: tc.body, env: map[string]string{hostImplementLimitEnv: "2", hostGroupLimitsEnv: "verify=3,preview-target=1,alpha=2"}}).call(t)
			if g.Governing == nil || g.Governing.Capacity != 4 || len(g.Governing.HostGroups) != 3 {
				t.Fatalf("lost A6 evidence: %+v", g.Governing)
			}
			checkDoctorRows(t, g.hostCapacityRung, "implement/env/2/"+tc.check, "verify/env/3/match", "preview-target/env/1/match", "alpha/env/2/match")
			c := g.Governing.ImplementCeiling
			switch tc.check {
			case "unverified":
				if c != nil || strings.Contains(g.raw, `"implement_ceiling":`) || g.probes != 0 || g.GateContainerBound.Reason != "implement_unverified" {
					t.Fatalf("unverified implement reported as %+v, probes %d", c, g.probes)
				}
				requireDoctorText(t, g.Warning, "Upgrade fishhawkd")
			case "mismatch":
				if c == nil || c.Configured || !strings.Contains(g.raw, `"implement_ceiling":{"configured":false,"group":"local-implement:doc-pin"}`) || g.probes != 0 || g.GateContainerBound.Reason != "no_host_ceiling" {
					t.Fatalf("uncapped = %+v, probes %d", c, g.probes)
				}
				requireDoctorText(t, g.Warning, "no host ceiling configured", "FISHHAWK_HOST_IMPLEMENT_LIMIT=2", "Align or unset")
			case "match":
				if c == nil || !c.Configured || c.Limit != 2 || c.Source != "declaration" || g.probes != 1 {
					t.Fatalf("declared = %+v", c)
				}
			}
			if n := g.Governing.HostImplementLimit; (tc.name == "absent legacy" || tc.name == "true") != (n != nil) || n != nil && *n != 2 {
				t.Fatalf("legacy field = %v", n)
			}
		})
	}
}

func TestDoctor_NamedGroupEvidence(t *testing.T) {
	for _, tc := range []struct{ name, old, replacement string }{
		{"missing", doctorVerify + ",", ""},
		{"duplicate", doctorVerify, doctorVerify + "," + doctorVerify},
		{"name", `"name":"verify"`, `"name":"Verify"`},
		{"key", "local-verify:doc-pin", "local-verify:wrong"},
		{"control key", "local-verify:doc-pin", `local-verify:doc-pin\u0007`},
		{"zero", `"limit":3`, `"limit":0`},
		{"too high", `"limit":3`, `"limit":65`},
		{"source", doctorVerify, strings.Replace(doctorVerify, "declaration", "", 1)},
		{"blank source", doctorVerify, strings.Replace(doctorVerify, "declaration", ` \u0007`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := (groupFixture{body: strings.Replace(doctorReply, tc.old, tc.replacement, 1)}).call(t)
			if g.Governing == nil || len(g.Governing.HostGroups) != 2 || g.probes != 0 || g.GateContainerBound.Reason != "verify_unverified" || strings.Contains(g.Warning, gateImageEnv) {
				t.Fatalf("invalid verify accepted: %+v, probes %d", g.Governing, g.probes)
			}
			checkDoctorRows(t, g.hostCapacityRung, "implement/unset/0/not_set", "verify/unset/0/unverified", "preview-target/unset/0/not_set", "alpha/unset/0/not_set")
		})
	}
	g := (groupFixture{}).call(t)
	for _, e := range g.Governing.HostGroups {
		key, err := concurrency.ScopedGroupKey(concurrency.ScopeHost, "doc-pin", e.Name)
		if err != nil || e.Group != key {
			t.Fatalf("group key %q want %q (%v)", e.Group, key, err)
		}
	}
	extra := strings.Replace(doctorAlpha, "alpha", "BAD", 2)
	bad := (groupFixture{body: strings.Replace(doctorReply, doctorAlpha, extra, 1)}).call(t)
	if strings.Contains(bad.raw, "BAD") {
		t.Fatal("invalid name with self-consistent key accepted")
	}
	var extras []string
	for i := range 36 {
		extras = append(extras, strings.ReplaceAll(doctorAlpha, "alpha", fmt.Sprintf("g%02d", i)))
	}
	many := (groupFixture{body: strings.Replace(doctorReply, doctorAlpha, strings.Join(extras, ","), 1)}).call(t)
	if len(many.Governing.HostGroups) != 34 || len(many.GroupChecks) != 37 || strings.Contains(many.raw, "g34") {
		t.Fatalf("unbounded groups = %d, rows %d", len(many.Governing.HostGroups), len(many.GroupChecks))
	}
}

func TestDoctor_IgnoredDeclaration(t *testing.T) {
	t.Run("stale custom group", func(t *testing.T) {
		const zeta = `{"kind":"host_group","name":"zeta","group":"host:doc-pin:zeta","limit":1,"source":"default","ignored_declaration":{"reason":"stale","limit":5}}`
		body := strings.ReplaceAll(doctorReply, "declaration", "fishhawkd_default")
		body = strings.Replace(body, "fresh", "stale", 1)
		g := (groupFixture{body: strings.Replace(body, doctorAlpha, zeta, 1)}).call(t)
		want := hostGroupGoverningView{Name: "zeta", Group: "host:doc-pin:zeta", Limit: 1, Source: "default",
			IgnoredDeclaration: &concurrencyIgnoredDeclaration{Reason: "stale", Limit: 5}}
		if groups := g.Governing.HostGroups; len(groups) == 0 || !reflect.DeepEqual(groups[0], want) {
			t.Fatalf("missing stale zeta and its fallback: %+v", groups)
		}
		requireDoctorText(t, g.Note, "host:doc-pin:zeta at 1 (source default) (ignored stale declaration 5)")
	})
	t.Run("dropped uncapped", func(t *testing.T) {
		const body = `{"host_label":"doc-pin","heartbeat":"fresh","dropped_declaration":"host_capacity","implement_ceiling_configured":false,
			"groups":[{"kind":"capacity","group":"host:doc-pin:capacity","limit":3,"source":"default","ignored_declaration":{"reason":"dropped"}}]}`
		g := (groupFixture{body: body}).call(t)
		if c := g.Governing.ImplementCeiling; c == nil || c.Configured || !reflect.DeepEqual(c.IgnoredDeclaration, &concurrencyIgnoredDeclaration{Reason: "dropped"}) {
			t.Fatalf("uncapped drop: %+v", c)
		}
		requireDoctorText(t, g.Note, "no host ceiling configured (declaration dropped)")
		for _, bad := range []string{strings.Replace(body, "fresh", "stale", 1), strings.Replace(body, "host_capacity", "unknown", 1)} {
			got := (groupFixture{body: bad}).call(t)
			if c := got.Governing.ImplementCeiling; c == nil || c.IgnoredDeclaration != nil {
				t.Fatalf("treated a historical or invalid drop as fresh: %+v", c)
			}
		}
	})
	for _, tc := range []struct{ name, ignored, want string }{
		{"absent", "", ""},
		{"stale", `,"ignored_declaration":{"reason":"stale","limit":4}`, "ignored stale declaration 4"},
		{"dropped", `,"ignored_declaration":{"reason":"dropped"}`, "declaration dropped"},
		{"zero", `,"ignored_declaration":{"reason":"stale","limit":0}`, ""},
		{"invalid", `,"ignored_declaration":{"reason":"stale","limit":65}`, ""},
		{"unknown", `,"ignored_declaration":{"reason":"unsafe"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.ReplaceAll(doctorReply, "declaration", "fishhawkd_default")
			heartbeat := `"heartbeat":"stale","last_heartbeat_at":"2026-11-28T12:00:00Z"`
			if tc.name == "dropped" {
				heartbeat = `"heartbeat":"fresh","dropped_declaration":"host_capacity","dropped_declaration_reason":"outside 1..64"`
			}
			body = strings.Replace(body, `"heartbeat":"fresh"`, heartbeat, 1)
			body = strings.Replace(body, `"group":"local-implement:doc-pin"`, `"group":"local-implement:doc-pin"`+tc.ignored, 1)
			if tc.name != "dropped" {
				body = strings.Replace(body, `"limit":4`, `"limit":4,"ignored_declaration":{"reason":"stale","limit":8}`, 1)
				body = strings.Replace(body, `"limit":3`, `"limit":3,"ignored_declaration":{"reason":"stale","limit":7}`, 1)
			}
			g := (groupFixture{body: body, env: map[string]string{hostImplementLimitEnv: "6"}}).call(t)
			c := g.Governing.ImplementCeiling
			if c == nil || c.Limit != 2 || (c.IgnoredDeclaration != nil) != (tc.want != "") {
				t.Fatalf("ignored declaration = %+v", c)
			}
			requireDoctorText(t, g.Warning, "capacity_warning", "FISHHAWK_GATE_IMAGE", "host ceiling 2", "FISHHAWK_HOST_IMPLEMENT_LIMIT=6")
			if tc.want != "" {
				requireDoctorText(t, g.Note, tc.want)
			}
			if tc.name == "dropped" {
				requireDoctorText(t, g.Warning, "outside 1..64", "fix the dispatcher's FISHHAWK_HOST_CAPACITY")
			} else {
				requireDoctorText(t, g.Warning, "2026-11-28T12:00:00Z is stale")
				requireDoctorText(t, g.Note, "ignored stale declaration 8", "ignored stale declaration 7")
			}
		})
	}
	body := strings.Replace(doctorReply, ","+doctorImpl, "", 1)
	body = strings.Replace(body, ":true", `:false,"ignored_implement_limit":4`, 1)
	body = strings.Replace(body, "fresh", "stale", 1)
	g := (groupFixture{body: body}).call(t)
	requireDoctorText(t, g.Note, "no host ceiling configured (ignored stale declaration 4)")
	for _, bad := range []string{strings.Replace(body, "stale", "fresh", 1), strings.Replace(body, `"ignored_implement_limit":4`, `"ignored_implement_limit":65`, 1), strings.Replace(body, `"ignored_implement_limit":4`, `"ignored_implement_limit":-1`, 1)} {
		got := (groupFixture{body: bad}).call(t)
		if c := got.Governing.ImplementCeiling; c == nil || c.IgnoredDeclaration != nil {
			t.Fatalf("invalid stale evidence on uncapped host: %+v", c)
		}
	}
	declared := strings.Replace(doctorReply, `"limit":3`, `"limit":3,"ignored_declaration":{"reason":"stale","limit":7}`, 1)
	fresh := (groupFixture{body: declared}).call(t)
	if strings.Contains(fresh.raw, "ignored_declaration") {
		t.Fatal("attached stale declaration to fresh declared group")
	}

}

func TestDoctor_GateContainerBound(t *testing.T) {
	base := strings.Replace(doctorReply, `"limit":4`, `"limit":7`, 1)
	base = strings.Replace(base, doctorVerify, strings.Replace(doctorVerify, ":3", ":1", 1), 1)
	env := map[string]string{hostImplementLimitEnv: "4", hostGroupLimitsEnv: "verify=5"}
	for _, source := range []string{"declaration", "fishhawkd_default", "default"} {
		t.Run(source, func(t *testing.T) {
			body := strings.Replace(base, `"limit":1,"source":"declaration"`, `"limit":1,"source":"`+source+`"`, 1)
			implSource := "fishhawkd_default"
			if source == "declaration" {
				implSource = source
				body = strings.Replace(body, doctorImpl, strings.Replace(doctorImpl, "fishhawkd_default", source, 1), 1)
			}
			g := (groupFixture{body: body, env: env, runtime: &doctorGateRuntime{runtime: "podman", diagnostic: "docker timed out", memoryBytes: 12 << 30, cpus: 8}}).call(t)
			b := g.GateContainerBound
			if strings.Contains(g.Warning, "capacity_warning") || !strings.Contains(g.Warning, "another account partition") {
				t.Fatalf("group-only drift warning = %q", g.Warning)
			}
			if g.probes != 1 || b.Status != "suggested" || b.Reason != "" || b.Runtime != "podman" || b.MemoryBytes != 12<<30 || b.CPUs != 8 || b.Slots != 3 || b.Memory != "4294967296" || b.CPUShare != "2.66" || b.Verify != 1 || b.VerifySource != source || b.Implement != 2 || b.ImplementSource != implSource {
				t.Fatalf("probes %d bound %+v", g.probes, b)
			}
			requireDoctorText(t, b.Note, "podman", "docker timed out", "12884901888 bytes and 8 CPUs", "verify 1 ("+source+")", "implement 2 ("+implSource+")", "--memory 4294967296", "--cpus 2.66", "FISHHAWK_GATE_MEMORY", "FISHHAWK_GATE_CPUS", "set where the runner runs", "changes nothing", "Postgres gate service adds another full independent bound", "may be remote", "runner checks safety", "Docker then Podman", "different runtime or no container path")
		})
	}
	for _, tc := range []struct{ name, body, reason string }{
		{"legacy", strings.Replace(base, doctorFlag, "", 1), "implement_unverified"},
		{"uncapped", strings.Replace(strings.Replace(base, ","+doctorImpl, "", 1), ":true", ":false", 1), "no_host_ceiling"},
		{"verify missing", strings.Replace(base, `"name":"verify"`, `"name":"missing"`, 1), "verify_unverified"},
		{"remote", base, "not_local_stdio_process"},
		{"run bound", base, "run_bound_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gated := tc.name == "remote" || tc.name == "run bound"
			g := (groupFixture{env: env, body: tc.body, remote: tc.name == "remote", runBound: tc.name == "run bound"}).call(t)
			if gated {
				checkDoctorRows(t, g.hostCapacityRung, "implement//0/not_applicable", "verify//0/not_applicable", "preview-target//0/not_applicable", "alpha//0/not_applicable")
				if len(g.reads) != 0 {
					t.Fatalf("posture leaked local reads: %v", g.reads)
				}
				if g.Governing == nil || g.Governing.ImplementCeiling == nil || g.Governing.ImplementCeiling.Limit != 2 || strings.Contains(g.raw, `"local_source"`) {
					t.Fatalf("wrong posture output: %s", g.raw)
				}
				requireDoctorText(t, g.Note, "were not read", tc.reason)
				requireDoctorText(t, g.GateContainerBound.Note, tc.reason)
			}
			if g.probes != 0 || g.GateContainerBound.Reason != tc.reason || g.GateContainerBound.Status != "unavailable" {
				t.Fatalf("probes %d reason %q, want 0 %s", g.probes, g.GateContainerBound.Reason, tc.reason)
			}
		})
	}
	for _, cause := range []string{"CLI unavailable", "timed out", "command failed (permission denied)", "output exceeded 1024 bytes", "invalid allotment", "canceled"} {
		t.Run(cause, func(t *testing.T) {
			g := (groupFixture{body: base, runtime: &doctorGateRuntime{diagnostic: "docker " + cause + "; podman CLI unavailable"}}).call(t)
			b := g.GateContainerBound
			if g.probes != 1 || b.Status != "unavailable" || b.Reason != "runtime_unavailable" || strings.Contains(g.raw, `"suggested_`) || b.MemoryBytes != 0 || b.Slots != 0 || g.Governing.ImplementCeiling.Limit != 2 {
				t.Fatalf("failure: %+v", b)
			}
			requireDoctorText(t, b.Note, "docker "+cause, "podman CLI unavailable")
		})
	}
	for _, tc := range []struct {
		name, body string
		mem        uint64
	}{
		{"memory_below_minimum", base, 1},
		{"cpus_below_minimum", strings.Replace(strings.Replace(base, doctorImpl, strings.Replace(doctorImpl, ":2", ":64", 1), 1), `"limit":1,"source":"declaration"`, `"limit":64,"source":"declaration"`, 1), 12 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := (groupFixture{body: tc.body, runtime: &doctorGateRuntime{runtime: "docker", memoryBytes: tc.mem, cpus: 1}}).call(t)
			if b := g.GateContainerBound; b.Status != "unavailable" || b.Reason != tc.name || strings.Contains(g.raw, `"suggested_`) {
				t.Fatalf("below minimum: %+v", b)
			}
		})
	}
}

func TestDoctor_GroupScopeDocumentation(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(strings.Join(strings.Fields(string(b)), " "), "`", "")
	for _, part := range []string{"this MCP process only", "shim does not read FISHHAWK_HOST_IMPLEMENT_LIMIT or FISHHAWK_HOST_GROUP_LIMITS from a checkout .env", "dispatcher may still declare them"} {
		if !strings.Contains(doc, part) {
			t.Errorf("missing %q in mcpserver/README.md. Update doctor description, cmd/fishhawk-mcp/README.md, .env.example and scripts/README.md together", part)
		}
	}
}

func TestDoctor_NilHostSeams(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.capStatus, fb.capBody = http.StatusOK, doctorReply
	r := newResolver(srv, nil)
	r.localHostRungs = true
	r.lookupEnv, r.gateProbe = nil, nil
	hc := r.hostCapacityRung(t.Context(), "doc-pin")
	if hc.GateContainerBound.Reason != "runtime_unavailable" || !strings.Contains(hc.GateContainerBound.Note, "No runtime probe") {
		t.Fatalf("nil probe: %+v", hc)
	}
	checkDoctorRows(t, hc, "implement/unset/0/not_set", "verify/unset/0/not_set", "preview-target/unset/0/not_set", "alpha/unset/0/not_set")
}
