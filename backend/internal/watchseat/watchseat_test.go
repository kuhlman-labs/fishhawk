package watchseat

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSubject_RoundTrip(t *testing.T) {
	for _, repo := range []string{
		"owner/name",
		"group/sub/project",
		"Kuhlman-Labs/fish.hawk_2",
		strings.Repeat("a", 127) + "/" + strings.Repeat("b", 127), // 255 bytes
	} {
		subj, err := SubjectFor(repo)
		if err != nil {
			t.Fatalf("SubjectFor(%q): %v", repo, err)
		}
		if subj != "watch/"+repo {
			t.Errorf("SubjectFor(%q) = %q", repo, subj)
		}
		got, err := ParseSubject(subj)
		if err != nil || got != repo {
			t.Errorf("ParseSubject(%q) = %q, %v; want %q (byte-exact round trip)", subj, got, err, repo)
		}
		if !IsSubject(subj) {
			t.Errorf("IsSubject(%q) = false", subj)
		}
	}
}

// TestParseSubject_Malformed pairs each malformed subject with ITSELF: the
// refusal is the grammar's, not a comparison against a different clean value.
func TestParseSubject_Malformed(t *testing.T) {
	for _, subj := range []string{
		"watch/",
		"watch/owner",
		"watch/a//b",
		"watch/a/../b",
		"watch/a/./b",
		"watch/../b",
		"watch/a/b/",
		"watch//a/b",
		"watch/" + strings.Repeat("a", 128) + "/" + strings.Repeat("b", 127), // 256 bytes
		"watch/a b/c",
		"watch/a/b%2fc",
		"watch/a/b\x00",
		"watch/ä/b",
		"Watch/a/b",
		"host-dispatcher/a/b",
	} {
		if repo, err := ParseSubject(subj); err == nil || !errors.Is(err, ErrInvalidSubject) {
			t.Errorf("ParseSubject(%q) = %q, %v; want ErrInvalidSubject", subj, repo, err)
		}
	}
}

// TestIsSubject_PrefixMatch: a malformed watch/ subject is still a watch (so
// it is classified as an agent and refused); nothing else is.
func TestIsSubject_PrefixMatch(t *testing.T) {
	for subj, want := range map[string]bool{
		"watch/":             true,
		"watch/owner":        true,
		"watch/a//b":         true,
		"watch/o/r":          true,
		"github:alice":       false,
		"Watch/o/r":          false,
		"watchers/o/r":       false,
		"host-dispatcher/x":  false,
		"first-officer/o/r":  false,
		"":                   false,
		" watch/o/r":         false,
		"mcp:run:watch/o/r":  false,
		"operator:watch/o/r": false,
	} {
		if got := IsSubject(subj); got != want {
			t.Errorf("IsSubject(%q) = %v, want %v", subj, got, want)
		}
	}
}

func TestValidateGrant(t *testing.T) {
	cases := []struct {
		name     string
		in       []string
		sentinel error
		grant    string
		requires string
	}{
		{name: "empty is a read-only seat", in: nil},
		{name: "empty slice", in: []string{}},
		{name: "all five", in: GrantNames()},
		{name: "maintenance_window with all_stop", in: []string{GrantMaintenanceWindow, GrantAllStop}},
		{name: "unknown", in: []string{GrantAllStop, "approve"}, sentinel: ErrUnknownGrant, grant: "approve"},
		{name: "empty name", in: []string{""}, sentinel: ErrUnknownGrant, grant: ""},
		{name: "case differs", in: []string{"Hold_Dispatch"}, sentinel: ErrUnknownGrant, grant: "Hold_Dispatch"},
		{name: "duplicate", in: []string{GrantPromotion, GrantPromotion}, sentinel: ErrDuplicateGrant, grant: GrantPromotion},
		{name: "maintenance_window without all_stop", in: []string{GrantMaintenanceWindow, GrantHoldDispatch},
			sentinel: ErrGrantDependencyUnmet, grant: GrantMaintenanceWindow, requires: GrantAllStop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGrant(tc.in)
			if tc.sentinel == nil {
				if err != nil {
					t.Fatalf("ValidateGrant(%v) = %v, want nil", tc.in, err)
				}
				return
			}
			var ge *GrantError
			if !errors.As(err, &ge) || !errors.Is(err, tc.sentinel) {
				t.Fatalf("ValidateGrant(%v) = %v, want a *GrantError wrapping %v", tc.in, err, tc.sentinel)
			}
			if ge.Grant != tc.grant || ge.Requires != tc.requires {
				t.Errorf("GrantError = {Grant %q Requires %q}, want {%q %q}", ge.Grant, ge.Requires, tc.grant, tc.requires)
			}
			if tc.requires != "" && (!strings.Contains(err.Error(), tc.grant) || !strings.Contains(err.Error(), tc.requires)) {
				t.Errorf("dependency error %q must name both %q and %q", err, tc.grant, tc.requires)
			}
		})
	}
	if Requires(GrantMaintenanceWindow) != GrantAllStop || Requires(GrantAllStop) != "" {
		t.Errorf("Requires table drifted")
	}
}

func TestValidateParameters(t *testing.T) {
	cap0, cap5 := 0.0, 5.5
	neg := -0.01
	d14, d15, d240, d10080, d10081 := 14, 15, 240, 10080, 10081
	cases := []struct {
		name     string
		grants   []string
		cap      *float64
		delay    *int
		sentinel error
		param    string
	}{
		{name: "read-only seat, no parameters", grants: nil},
		{name: "verification_jobs with cap 0", grants: []string{GrantVerificationJobs}, cap: &cap0},
		{name: "verification_jobs with cap", grants: []string{GrantVerificationJobs}, cap: &cap5},
		{name: "hold_dispatch at the default", grants: []string{GrantHoldDispatch}, delay: &d240},
		{name: "hold_dispatch at the floor", grants: []string{GrantHoldDispatch}, delay: &d15},
		{name: "hold_dispatch at the ceiling", grants: []string{GrantHoldDispatch}, delay: &d10080},
		{name: "cap missing", grants: []string{GrantVerificationJobs}, sentinel: ErrParameterRequired, param: ParamSpendCapUSD},
		{name: "cap without the grant", grants: []string{GrantHoldDispatch}, cap: &cap5, delay: &d240, sentinel: ErrParameterNotGranted, param: ParamSpendCapUSD},
		{name: "cap negative", grants: []string{GrantVerificationJobs}, cap: &neg, sentinel: ErrParameterOutOfRange, param: ParamSpendCapUSD},
		{name: "delay missing", grants: []string{GrantHoldDispatch}, sentinel: ErrParameterRequired, param: ParamDelayThresholdMinutes},
		{name: "delay without the grant", grants: []string{GrantAllStop}, delay: &d240, sentinel: ErrParameterNotGranted, param: ParamDelayThresholdMinutes},
		{name: "delay below the floor", grants: []string{GrantHoldDispatch}, delay: &d14, sentinel: ErrParameterOutOfRange, param: ParamDelayThresholdMinutes},
		{name: "delay above the ceiling", grants: []string{GrantHoldDispatch}, delay: &d10081, sentinel: ErrParameterOutOfRange, param: ParamDelayThresholdMinutes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateParameters(tc.grants, tc.cap, tc.delay)
			if tc.sentinel == nil {
				if err != nil {
					t.Fatalf("ValidateParameters = %v, want nil", err)
				}
				return
			}
			var pe *ParameterError
			if !errors.As(err, &pe) || !errors.Is(err, tc.sentinel) || pe.Parameter != tc.param {
				t.Fatalf("ValidateParameters = %v, want a *ParameterError wrapping %v for %s", err, tc.sentinel, tc.param)
			}
		})
	}
	if DefaultDelayThresholdMinutes != 240 || MinDelayThresholdMinutes != 15 || MaxDelayThresholdMinutes != 10080 {
		t.Errorf("delay threshold default/bounds drifted from 240 in 15..10080 (approval condition C9)")
	}
}

func TestScopes_ProfileClampAndOutside(t *testing.T) {
	if got, want := Scopes(), []string{"read:runs", "read:audit", "write:messages", "write:runs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Scopes() = %v, want %v", got, want)
	}
	s := Scopes()
	s[0] = "write:approvals"
	if Scopes()[0] != "read:runs" {
		t.Fatal("Scopes() shares its backing array; a caller widened the profile")
	}
	in := []string{"write:approvals", "read:audit", "write:messages", "read:runs", "read:audit", "write:runs", "write:deploy"}
	if got, want := ClampScopes(in), []string{"read:audit", "write:messages", "read:runs", "write:runs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ClampScopes(%v) = %v, want %v", in, got, want)
	}
	if got, want := OutsideProfile(in), []string{"write:approvals", "write:deploy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("OutsideProfile(%v) = %v, want %v", in, got, want)
	}
	if got := OutsideProfile(Scopes()); len(got) != 0 {
		t.Errorf("OutsideProfile(Scopes()) = %v, want none", got)
	}
}

// wantRoutes is the literal allow-list. Widening it, or flipping an entry
// live, must change this pin in the same reviewed change (the hostdispatcher
// hdWantAllowlist pattern).
var wantRoutes = []Route{
	{"GET", "/v0/runs/{run_id}", "", StatusLive, BindingRunPath},
	{"GET", "/v0/runs/{run_id}/stages", "", StatusLive, BindingRunPath},
	{"GET", "/v0/runs/{run_id}/audit", "", StatusLive, BindingRunPath},
	{"GET", "/v0/watch-seats", "", StatusLive, BindingRepositoryQuery},
	{"GET", "/v0/repos/{owner}/{name}/watch-status", "", StatusLive, BindingRepositoryPath},
	{"GET", "/v0/repos/{owner}/{name}/watch-events", "", StatusLive, BindingRepositoryPath},
	{"POST", "/mcp", "", StatusLive, BindingTransport},
	{"POST", "/v0/crew-messages", "", StatusLive, BindingPayload},
	{"GET", "/v0/crew-messages", "", StatusLive, BindingRepositoryQuery},
	{"GET", "/v0/crew-messages/{sequence}", "", StatusLive, BindingPayload},
	{"POST", "/v0/runs/{run_id}/dispatch-hold", "hold_dispatch", StatusLive, BindingRunPath},
	{"POST", "/v0/stages/{stage_id}/concurrency/promote", "promotion", StatusLive, BindingPayload},
	{"POST", "/v0/runs/{run_id}/merge-queue/promote", "promotion", StatusLive, BindingRunPath},
	{"GET", "/v0/all-stop", "all_stop", StatusPending, BindingPayload},
	{"POST", "/v0/all-stop/engage", "all_stop", StatusPending, BindingPayload},
	{"POST", "/v0/all-stop/release", "all_stop", StatusPending, BindingPayload},
	{"POST", "/v0/specialist-jobs", "verification_jobs", StatusPending, BindingPayload},
}

var wantTools = []Tool{
	{"fishhawk_list_audit", "", StatusLive},
	{"fishhawk_get_watch_status", "", StatusLive},
	{"fishhawk_await_watch_events", "", StatusLive},
	{"fishhawk_send_crew_message", "", StatusLive},
	{"fishhawk_read_crew_messages", "", StatusLive},
	{"fishhawk_hold_dispatch", "hold_dispatch", StatusLive},
	{"fishhawk_promote_queued_stage", "promotion", StatusLive},
	{"fishhawk_promote_merge_queue_entry", "promotion", StatusLive},
	{"fishhawk_all_stop", "all_stop", StatusPending},
}

func TestAllowLists_Pinned(t *testing.T) {
	if got := Routes(); !reflect.DeepEqual(got, wantRoutes) {
		t.Errorf("Routes() drifted from the reviewed allow-list:\n got  %v\n want %v", got, wantRoutes)
	}
	if got := Tools(); !reflect.DeepEqual(got, wantTools) {
		t.Errorf("Tools() drifted from the reviewed allow-list:\n got  %v\n want %v", got, wantTools)
	}
	// The aliasing arm mutates a tool and a route found by name: indices move
	// as entries are added.
	toolIdx := slices.IndexFunc(Tools(), func(tool Tool) bool { return tool.Name == "fishhawk_promote_queued_stage" })
	if toolIdx < 0 || Tools()[toolIdx].Status != StatusLive {
		t.Fatalf("fishhawk_promote_queued_stage is not a live tool entry: %v", Tools())
	}
	r := Routes()
	r[0].Status = StatusPending
	tl := Tools()
	tl[toolIdx].Status = StatusPending
	if Routes()[0].Status != StatusLive || Tools()[toolIdx].Status != StatusLive {
		t.Fatal("Routes()/Tools() share their backing array")
	}
	// Every entry is internally consistent: a known grant (or none), a
	// pending entry always names a grant, and the always-routes are live.
	// The live grant routes are hold_dispatch's (E116.5 / #5714) and
	// promotion's (#6019); verification_jobs stays pending.
	for _, rt := range Routes() {
		if rt.Grant != "" && !Holds(GrantNames(), rt.Grant) {
			t.Errorf("route %s names unknown grant %q", rt, rt.Grant)
		}
		if rt.Status == StatusPending && rt.Grant == "" {
			t.Errorf("route %s is pending with no grant; an always-route is live", rt)
		}
		if rt.Grant != "" && rt.Status == StatusLive && rt.Grant != GrantHoldDispatch && rt.Grant != GrantPromotion {
			t.Errorf("route %s: grant %q is live; today only hold_dispatch's and promotion's routes are", rt, rt.Grant)
		}
	}
	if _, ok := MatchTool("fishhawk_request_specialist_job"); ok {
		t.Error("fishhawk_request_specialist_job is on the watch tool list; it spawns a runner on the daemon host")
	}
	for _, name := range []string{"fishhawk_get_run_status", "fishhawk_approve_plan", "fishhawk_merge_run", "", "FISHHAWK_LIST_AUDIT", "fishhawk_list_audit "} {
		if _, ok := MatchTool(name); ok {
			t.Errorf("MatchTool(%q) matched; want refused", name)
		}
	}
	if tool, ok := MatchTool("fishhawk_hold_dispatch"); !ok || tool.Grant != GrantHoldDispatch || tool.Status != StatusLive {
		t.Errorf("MatchTool(fishhawk_hold_dispatch) = %+v, %v", tool, ok)
	}
}

// concrete renders a pattern with a value per {param}.
func concrete(pattern string) string {
	segs := strings.Split(pattern, "/")
	for i, s := range segs {
		if strings.HasPrefix(s, "{") {
			segs[i] = "0b6a3b8e-0d2f-4a38-9a66-1f5bfb3c2d10"
		}
	}
	return strings.Join(segs, "/")
}

// declared reports whether the allow-list has an entry for method + pattern.
func declared(method, pattern string) bool {
	for _, rt := range Routes() {
		if rt.Method == method && rt.Pattern == pattern {
			return true
		}
	}
	return false
}

func TestMatchRoute(t *testing.T) {
	for _, rt := range Routes() {
		path := concrete(rt.Pattern)
		m, ok := MatchRoute(rt.Method, path)
		if !ok || m.Route != rt {
			t.Errorf("MatchRoute(%s %s) = %+v, %v; want its own entry", rt.Method, path, m.Route, ok)
			continue
		}
		if strings.Contains(rt.Pattern, "{run_id}") && m.PathValue("run_id") != "0b6a3b8e-0d2f-4a38-9a66-1f5bfb3c2d10" {
			t.Errorf("%s: PathValue(run_id) = %q", rt, m.PathValue("run_id"))
		}
		if rt.Binding == BindingRepositoryPath && (m.PathValue("owner") != "0b6a3b8e-0d2f-4a38-9a66-1f5bfb3c2d10" || m.PathValue("name") != "0b6a3b8e-0d2f-4a38-9a66-1f5bfb3c2d10") {
			t.Errorf("%s: PathValue(owner) = %q, PathValue(name) = %q", rt, m.PathValue("owner"), m.PathValue("name"))
		}
		other := "GET"
		if rt.Method == "GET" {
			other = "POST"
		}
		// A method mismatch misses this entry; it matches only a sibling entry
		// the allow-list declares for the other method on the same pattern
		// (POST and GET /v0/crew-messages).
		if m, ok := MatchRoute(other, path); ok && (m.Route.Method != other || m.Route.Pattern != rt.Pattern || !declared(other, rt.Pattern)) {
			t.Errorf("MatchRoute(%s %s) = %s; want a method mismatch to miss", other, path, m.Route)
		}
		if _, ok := MatchRoute("HEAD", path); ok && rt.Method == "GET" {
			t.Errorf("MatchRoute(HEAD %s) matched; HEAD is not GET", path)
		}
		if _, ok := MatchRoute(rt.Method, path+"/"); ok {
			t.Errorf("MatchRoute(%s %s/) matched; want a trailing slash to miss", rt.Method, path)
		}
	}
	const run = "/v0/runs/0b6a3b8e-0d2f-4a38-9a66-1f5bfb3c2d10"
	for _, p := range []string{
		run + "/./stages",
		run + "/../x/stages",
		// A dot segment in a {param} position: only the dot rule refuses it.
		"/v0/runs/./stages",
		"/v0/runs/../stages",
		"/v0/runs/%2e%2e/audit",
		"/v0/runs/a%2Fb/stages",
		"/v0/runs/%zz",
		"/v0/runs//stages",
		"v0/runs/x",
		"",
		"/v0/runs",
		run + "/stages/x",
		"/v0/watch-seats/x",
		"/mcp/",
	} {
		if m, ok := MatchRoute("GET", p); ok {
			t.Errorf("MatchRoute(GET %q) = %s; want a miss", p, m.Route)
		}
	}
	// An escaped literal segment is unescaped before comparison, as ServeMux.
	if _, ok := MatchRoute("GET", "/v0/runs/x/st%61ges"); !ok {
		t.Error("MatchRoute(GET /v0/runs/x/st%61ges) missed; an escaped literal unescapes to stages")
	}
}

// TestMatchRoute_WithheldVerbsMiss pins that no withheld verb route matches:
// the fence refuses each watch_route_forbidden before its handler.
func TestMatchRoute_WithheldVerbsMiss(t *testing.T) {
	const run, stage = "/v0/runs/r1", "/v0/stages/s1"
	for _, rq := range []string{
		"POST " + stage + "/approvals", // approve and reject
		"POST " + run + "/merge",
		"POST " + run + "/concerns/waive",
		"POST /v0/concerns/c1/waive",
		"POST " + run + "/scope-amendments/a1/decision",
		"POST /v0/runs",
		"POST " + run + "/cancel",
		"POST " + stage + "/retry",
		"POST " + run + "/stages/s1/reap-failure",
		"POST " + run + "/stages/s1/host-dispatch",
		"POST " + run + "/auto-drive/acts",
		"POST /v0/work-items",
		"POST /v0/tokens",
		"GET /v0/tokens",
		// The crew-message lane is live for send, list and read-one only.
		"POST /v0/crew-messages/1/respond",
		"POST /v0/crew-messages/1/escalation-decision",
		"POST /v0/crew-messages/1/convert-to-concern",
		"GET /v0/crew-messages/1/respond",
		"GET /v0/runs",
		"GET /v0/audit",
		"GET /mcp",
		"POST /v0/watch-seats",
		"POST /v0/watch-seats/retire",
		"POST /v0/captain/relinquish",
		"GET " + run + "/gate-view",
	} {
		method, path, _ := strings.Cut(rq, " ")
		if m, ok := MatchRoute(method, path); ok {
			t.Errorf("withheld %s matched allow-list entry %s", rq, m.Route)
		}
	}
}

// TestMatchRoute_CrewMessageRoutesLive pins the watch crew-message lane
// (E116.4 / #5713): the send and the read-one are live, grant-less and bound
// by their handlers; the list is live, grant-less and bound to
// ?repository=<seat repository> by the fence. A pending entry would be
// refused watch_verb_unavailable for every seat.
func TestMatchRoute_CrewMessageRoutesLive(t *testing.T) {
	for _, c := range []struct {
		method, path string
		binding      Binding
	}{
		{"POST", "/v0/crew-messages", BindingPayload},
		{"GET", "/v0/crew-messages", BindingRepositoryQuery},
		{"GET", "/v0/crew-messages/42", BindingPayload},
	} {
		m, ok := MatchRoute(c.method, c.path)
		if !ok {
			t.Errorf("MatchRoute(%s %s) missed; want the live crew-message entry", c.method, c.path)
			continue
		}
		if m.Route.Status != StatusLive || m.Route.Grant != "" || m.Route.Binding != c.binding {
			t.Errorf("MatchRoute(%s %s) = %+v; want live, grant-less, %s-bound", c.method, c.path, m.Route, c.binding)
		}
	}
	if m, _ := MatchRoute("GET", "/v0/crew-messages/42"); m.PathValue("sequence") != "42" {
		t.Errorf("PathValue(sequence) = %q, want 42", m.PathValue("sequence"))
	}
}

// TestMatchRoute_DispatchHoldLiveUnderGrantOnly pins the E116.5 enablement
// (#5714, ADR-151 D2(a)): POST /v0/runs/{run_id}/dispatch-hold and
// fishhawk_hold_dispatch are live under the hold_dispatch grant and nothing
// else, run-path bound; write:runs is in the profile; every other grant entry
// but promotion's (#6019) stays pending, so the verification_jobs verb is
// still refused watch_verb_unavailable.
func TestMatchRoute_DispatchHoldLiveUnderGrantOnly(t *testing.T) {
	m, ok := MatchRoute("POST", "/v0/runs/r1/dispatch-hold")
	if !ok || m.Route.Status != StatusLive || m.Route.Grant != GrantHoldDispatch || m.Route.Binding != BindingRunPath {
		t.Fatalf("MatchRoute(POST dispatch-hold) = %+v, %v; want live, hold_dispatch, run-path bound", m.Route, ok)
	}
	if m.PathValue("run_id") != "r1" {
		t.Errorf("PathValue(run_id) = %q, want r1", m.PathValue("run_id"))
	}
	if tool, ok := MatchTool("fishhawk_hold_dispatch"); !ok || tool.Status != StatusLive || tool.Grant != GrantHoldDispatch {
		t.Errorf("MatchTool(fishhawk_hold_dispatch) = %+v, %v; want live under hold_dispatch", tool, ok)
	}
	if !Holds(Scopes(), ScopeWriteRuns) {
		t.Errorf("Scopes() = %v lacks %s; the dispatch-hold verb needs it", Scopes(), ScopeWriteRuns)
	}
	for _, rt := range Routes() {
		if rt.Grant != "" && rt.Grant != GrantHoldDispatch && rt.Grant != GrantPromotion && rt.Status != StatusPending {
			t.Errorf("route %s (grant %s) is %s; only hold_dispatch's and promotion's routes are live", rt, rt.Grant, rt.Status)
		}
		if rt.Method != "GET" && rt.Status == StatusLive && rt.Grant == "" &&
			rt.Pattern != "/mcp" && rt.Pattern != "/v0/crew-messages" {
			t.Errorf("grant-less write route %s is live; only the transport and the crew-message send are", rt)
		}
	}
	for _, tl := range Tools() {
		if tl.Grant != "" && tl.Grant != GrantHoldDispatch && tl.Grant != GrantPromotion && tl.Status != StatusPending {
			t.Errorf("tool %s (grant %s) is %s; only the hold_dispatch and promotion tools are live", tl.Name, tl.Grant, tl.Status)
		}
	}
}

// TestMatchRoute_WatchReadsRepositoryPath pins the watch's own D3 reads
// (#5845): both are live, grant-less and bound to the path's owner/name,
// whose values the match carries unescaped for the fence's byte-exact
// comparison. An escaped slash never smuggles a third segment into a match,
// and a nested-group path (three segments) misses.
func TestMatchRoute_WatchReadsRepositoryPath(t *testing.T) {
	for _, suffix := range []string{"watch-status", "watch-events"} {
		m, ok := MatchRoute("GET", "/v0/repos/kuhlman-labs/fishhawk/"+suffix)
		if !ok || m.Route.Status != StatusLive || m.Route.Grant != "" || m.Route.Binding != BindingRepositoryPath {
			t.Fatalf("MatchRoute(GET %s) = %+v, %v; want live, grant-less, repository_path-bound", suffix, m.Route, ok)
		}
		if m.PathValue("owner") != "kuhlman-labs" || m.PathValue("name") != "fishhawk" {
			t.Errorf("%s: owner %q name %q, want kuhlman-labs fishhawk", suffix, m.PathValue("owner"), m.PathValue("name"))
		}
		for _, p := range []string{
			"/v0/repos/kuhlman-labs%2Ffishhawk/x/" + suffix,
			"/v0/repos/group/sub/project/" + suffix,
			"/v0/repos/kuhlman-labs/" + suffix,
		} {
			if m, ok := MatchRoute("GET", p); ok {
				t.Errorf("MatchRoute(GET %s) = %s; want a miss", p, m.Route)
			}
		}
		if _, ok := MatchRoute("POST", "/v0/repos/kuhlman-labs/fishhawk/"+suffix); ok {
			t.Errorf("MatchRoute(POST %s) matched; the reads are GET only", suffix)
		}
	}
}

func TestRetireReasons(t *testing.T) {
	want := []string{"captain_assigned", "captain_claimed", "captain_relinquished", "captain_changed", "retired_by_human", "attach_withdrawn"}
	if got := RetireReasons(); !reflect.DeepEqual(got, want) {
		t.Fatalf("RetireReasons() = %v, want %v (the watch_seats_retired_reason_check set)", got, want)
	}
	for _, r := range want {
		if !ValidRetireReason(r) {
			t.Errorf("ValidRetireReason(%q) = false", r)
		}
	}
	for _, r := range []string{"", "captain", "Retired_By_Human"} {
		if ValidRetireReason(r) {
			t.Errorf("ValidRetireReason(%q) = true", r)
		}
	}
}

func TestSubjectFor_RefusesInvalidRepository(t *testing.T) {
	if got, err := SubjectFor("no-slash"); !errors.Is(err, ErrInvalidSubject) || got != "" {
		t.Errorf("SubjectFor(no-slash) = %q, %v; want ErrInvalidSubject", got, err)
	}
}

func TestValidationErrorMessages(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&GrantError{Err: ErrUnknownGrant, Grant: "warp"}, `watchseat: unknown grant: "warp"`},
		{&GrantError{Err: ErrGrantDependencyUnmet, Grant: GrantMaintenanceWindow, Requires: GrantAllStop},
			`watchseat: grant dependency unmet: "maintenance_window" requires "all_stop"`},
		{&ParameterError{Err: ErrParameterRequired, Parameter: ParamSpendCapUSD, Grant: GrantVerificationJobs},
			`watchseat: parameter required by grant: spend_cap_usd (grant "verification_jobs")`},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
}

func TestRoute_String(t *testing.T) {
	if got := (Route{Method: "GET", Pattern: "/v0/runs/{run_id}"}).String(); got != "GET /v0/runs/{run_id}" {
		t.Errorf("Route.String() = %q", got)
	}
}

// TestMatchRoute_PromotionLiveUnderGrantOnly pins the E5715.1 enablement
// (#6019, ADR-151 D2(c)): both promotion routes and both promotion tools are
// live under the promotion grant only; the stage route is payload bound (its
// handler binds the stage's run) and the merge-queue route run-path bound;
// the verification_jobs route stays pending.
func TestMatchRoute_PromotionLiveUnderGrantOnly(t *testing.T) {
	for _, c := range []struct {
		path, param string
		binding     Binding
	}{
		{"/v0/stages/s1/concurrency/promote", "stage_id", BindingPayload},
		{"/v0/runs/r1/merge-queue/promote", "run_id", BindingRunPath},
	} {
		m, ok := MatchRoute("POST", c.path)
		if !ok || m.Route.Status != StatusLive || m.Route.Grant != GrantPromotion || m.Route.Binding != c.binding {
			t.Fatalf("MatchRoute(POST %s) = %+v, %v; want live under promotion, %s bound", c.path, m.Route, ok, c.binding)
		}
		if m.PathValue(c.param) == "" {
			t.Errorf("POST %s: PathValue(%s) empty", c.path, c.param)
		}
	}
	for _, name := range []string{"fishhawk_promote_queued_stage", "fishhawk_promote_merge_queue_entry"} {
		if tool, ok := MatchTool(name); !ok || tool.Status != StatusLive || tool.Grant != GrantPromotion {
			t.Errorf("MatchTool(%s) = %+v, %v; want live under promotion", name, tool, ok)
		}
	}
	if m, ok := MatchRoute("POST", "/v0/specialist-jobs"); !ok || m.Route.Status != StatusPending {
		t.Errorf("MatchRoute(POST specialist-jobs) = %+v, %v; want still pending", m.Route, ok)
	}
	if !Holds(Scopes(), ScopeWriteRuns) {
		t.Errorf("Scopes() = %v lacks %s; both promote routes need it", Scopes(), ScopeWriteRuns)
	}
}

// TestMatchRoute_AllStopPendingUnderGrant pins the watch all-stop entries
// (#6185, ADR-151 D2(b)/D5): the three routes and fishhawk_all_stop are
// PENDING under all_stop and payload bound (the handlers' watch arm binds the
// repo to the seat's repository), so a watch seat is refused
// watch_verb_unavailable (watch_grant_not_held without the grant) until #6186
// flips them live together. A neighbouring path never matches. Counterfactual:
// flipping any of the four entries to StatusLive turns this RED.
func TestMatchRoute_AllStopPendingUnderGrant(t *testing.T) {
	for _, rq := range []string{"GET /v0/all-stop", "POST /v0/all-stop/engage", "POST /v0/all-stop/release"} {
		method, path, _ := strings.Cut(rq, " ")
		m, ok := MatchRoute(method, path)
		if !ok || m.Route.Status != StatusPending || m.Route.Grant != GrantAllStop || m.Route.Binding != BindingPayload {
			t.Errorf("MatchRoute(%s) = %+v, %v; want pending under all_stop, payload bound", rq, m.Route, ok)
		}
	}
	for _, rq := range []string{"POST /v0/all-stop", "GET /v0/all-stop/engage", "GET /v0/all-stop/release", "POST /v0/all-stop/engage/", "DELETE /v0/all-stop"} {
		method, path, _ := strings.Cut(rq, " ")
		if m, ok := MatchRoute(method, path); ok {
			t.Errorf("MatchRoute(%s) matched %s; want refused watch_route_forbidden", rq, m.Route)
		}
	}
	if tool, ok := MatchTool("fishhawk_all_stop"); !ok || tool.Status != StatusPending || tool.Grant != GrantAllStop {
		t.Errorf("MatchTool(fishhawk_all_stop) = %+v, %v; want pending under all_stop", tool, ok)
	}
}

// TestPresentPendingToolForTest (approval condition L1): the seam presents a
// PENDING grant-tagged tool through Tools() and MatchTool until restore, and
// refuses an unknown grant, an empty name and a name already listed (so it
// can never shadow or re-status a real entry).
func TestPresentPendingToolForTest(t *testing.T) {
	const name = "fishhawk_watchseat_seam_probe"
	restore, err := PresentPendingToolForTest(name, GrantAllStop)
	if err != nil {
		t.Fatalf("PresentPendingToolForTest: %v", err)
	}
	if tool, ok := MatchTool(name); !ok || tool.Status != StatusPending || tool.Grant != GrantAllStop {
		t.Fatalf("MatchTool(%s) = %+v, %v; want the presented pending entry", name, tool, ok)
	}
	if got := Tools(); len(got) != len(wantTools)+1 || got[len(got)-1].Name != name {
		t.Fatalf("Tools() = %v; want the reviewed list plus the presented entry", got)
	}
	restore()
	if _, ok := MatchTool(name); ok {
		t.Fatal("the presented tool outlived restore")
	}
	if got := Tools(); !reflect.DeepEqual(got, wantTools) {
		t.Fatalf("Tools() after restore = %v, want the reviewed list", got)
	}
	for _, c := range []struct{ name, grant string }{
		{"fishhawk_hold_dispatch", GrantHoldDispatch}, // already listed: would shadow a live entry
		{"fishhawk_list_audit", GrantAllStop},
		{"fishhawk_all_stop", GrantAllStop}, // already listed pending: never re-presented
		{name, "no_such_grant"},
		{name, ""},
		{"", GrantAllStop},
	} {
		if r, err := PresentPendingToolForTest(c.name, c.grant); !errors.Is(err, ErrPendingToolSeam) || r != nil {
			t.Errorf("PresentPendingToolForTest(%q, %q) = %v; want ErrPendingToolSeam", c.name, c.grant, err)
		}
	}
	if tool, _ := MatchTool("fishhawk_hold_dispatch"); tool.Status != StatusLive {
		t.Fatalf("fishhawk_hold_dispatch = %+v after a refused seam call, want live", tool)
	}
}
