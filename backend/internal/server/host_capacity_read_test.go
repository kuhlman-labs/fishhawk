package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/puddle/v2"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// GET /v0/host-dispatchers/{host}/capacity (#5615, ADR-094 A5 item 3). Each
// test declares through the REAL heartbeat handler into a heartbeat
// repository, then calls the REAL read handler with an injected identity.

// hcrFixture is a Server over a heartbeat repository (nil: unwired) and a
// fixed clock.
type hcrFixture struct {
	t   *testing.T
	srv *Server
	now time.Time
}

func newHCR(t *testing.T, defaultCap int, repo dispatcherheartbeat.Repository) *hcrFixture {
	t.Helper()
	cfg := Config{Addr: "127.0.0.1:0", DefaultHostCapacity: defaultCap}
	if repo != nil {
		cfg.HostDispatcherHeartbeatRepo = repo
	}
	f := &hcrFixture{t: t, now: hcdT0}
	f.srv = New(cfg)
	f.srv.nowFunc = func() time.Time { return f.now }
	return f
}

// declare POSTs a heartbeat as host-dispatcher/<label> in account declaring
// capacity and impl (0: absent) through the real ingest handler.
func (f *hcrFixture) declare(label, account string, capacity, impl int) {
	f.t.Helper()
	f.declareGroups(label, account, capacity, impl, "")
}

// declareGroups is declare with groupsJSON (empty: absent) spliced in
// verbatim as host_group_limits, so a test can send what a Go map cannot
// hold (a duplicate key). It returns the 200 response.
func (f *hcrFixture) declareGroups(label, account string, capacity, impl int, groupsJSON string) hostdispatcher.HeartbeatResponse {
	f.t.Helper()
	hb := hostdispatcher.Heartbeat{
		IntervalSeconds: 30, StartedAt: f.now.Add(-time.Hour), LastTickAt: f.now,
		SpawnsDay: f.now.Format("2006-01-02"), DailyCap: 3,
	}
	if capacity != 0 {
		hb.HostCapacity = hcdIntp(capacity)
	}
	if impl != 0 {
		hb.HostImplementLimit = hcdIntp(impl)
	}
	raw, err := json.Marshal(hb)
	if err != nil {
		f.t.Fatal(err)
	}
	if groupsJSON != "" {
		raw = append(append(raw[:len(raw)-1], `,"host_group_limits":`+groupsJSON...), '}')
	}
	req := httptest.NewRequest(http.MethodPost, "/v0/host-dispatchers/heartbeat", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: hostdispatcher.SubjectPrefix + label, TokenID: "tok-hd-" + label,
		Scopes: []string{hostdispatcher.ScopeWriteRuns}, AccountID: account,
	}))
	w := httptest.NewRecorder()
	f.srv.handleHostDispatcherHeartbeat(w, req)
	if w.Code != http.StatusOK {
		f.t.Fatalf("heartbeat %s = %d, want 200:\n%s", label, w.Code, w.Body.String())
	}
	var resp hostdispatcher.HeartbeatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp
}

// callHostCapacity calls the read handler for host as id.
func callHostCapacity(s *Server, id Identity, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v0/host-dispatchers/x/capacity", nil)
	req.SetPathValue("host", host)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleGetHostCapacity(w, req)
	return w
}

// read is a 200 read as id, decoded both as the typed body and as a raw map
// (so a test asserts a key is OMITTED, not just zero).
func (f *hcrFixture) read(id Identity, host string) (hostGoverningLimitsResponse, map[string]any) {
	f.t.Helper()
	w := callHostCapacity(f.srv, id, host)
	if w.Code != http.StatusOK {
		f.t.Fatalf("read %s = %d, want 200:\n%s", host, w.Code, w.Body.String())
	}
	var body hostGoverningLimitsResponse
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		f.t.Fatal(err)
	}
	return body, raw
}

// onlyCapacityGroup returns groups[0], which must be the ONE kind=capacity
// entry; the A6 sequence may be followed by exactly one host ceiling.
func onlyCapacityGroup(t *testing.T, body hostGoverningLimitsResponse) hostGoverningGroup {
	t.Helper()
	if len(body.Groups) == 0 || body.Groups[0].Kind != hostGoverningGroupKindCapacity {
		t.Fatalf("groups = %+v, want a leading kind=capacity entry", body.Groups)
	}
	tail := body.Groups[1:]
	if body.ImplementCeilingConfigured {
		if len(tail) == 0 || tail[len(tail)-1].Kind != "implement" {
			t.Fatalf("missing trailing implement: %+v", body.Groups)
		}
		tail = tail[:len(tail)-1]
	}
	if len(tail) < 2 || tail[0].Name != "verify" || tail[1].Name != "preview-target" {
		t.Fatalf("A6 order: %+v", tail)
	}
	for i, g := range tail {
		if i > 2 && tail[i-1].Name >= g.Name {
			t.Fatalf("unsorted groups: %+v", tail)
		}
		if g.Kind != hostGoverningGroupKindHostGroup {
			t.Fatalf("groups = %+v, want exactly one kind=capacity entry, then kind=host_group entries", body.Groups)
		}
	}
	return body.Groups[0]
}

// hostGroupsOf is groups[]'s kind=host_group entries, in order.
func hostGroupsOf(body hostGoverningLimitsResponse) []hostGoverningGroup {
	var out []hostGoverningGroup
	for _, g := range body.Groups {
		if g.Kind == hostGoverningGroupKindHostGroup {
			out = append(out, g)
		}
	}
	return out
}

// wantHostGroups compares the kind=host_group entries exactly, in order.
func wantHostGroups(t *testing.T, body hostGoverningLimitsResponse, want ...hostGoverningGroup) {
	t.Helper()
	got := hostGroupsOf(body)
	if len(got) != len(want) {
		t.Fatalf("host groups = %+v, want %+v. If the name set changes, update docs/api/v0.openapi.yaml, docs/api/v0.md and backend/internal/mcpserver/{onboard.go,README.md}", got, want)
	}
	for i := range want {
		want[i].Kind = hostGoverningGroupKindHostGroup
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("host group %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func readIdentityIn(account string) Identity {
	id := gateViewReadIdentity()
	id.AccountID = account
	return id
}

// TestGetHostCapacity_Authz pins R1: the campaignAmendmentsReadable ladder,
// one arm per refusal, and predicate parity on every arm. The run-bound arm
// WITH read:audit isolates the run-bound control (requireWriteScope would
// admit it); the token-without-read:audit arm is non-run-bound, so it
// isolates the scope control.
func TestGetHostCapacity_Authz(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	runBound := "mcp:run:" + uuid.NewString()
	for _, tc := range []struct {
		name       string
		id         Identity
		wantStatus int
		wantCode   string
	}{
		{"anonymous", anonIdentity(), http.StatusUnauthorized, "authentication_required"},
		{"run-bound with read:audit", Identity{Subject: runBound, TokenID: "t", Scopes: []string{scopeGateViewRead}}, http.StatusForbidden, "run_token_forbidden"},
		{"run-bound without read:audit", Identity{Subject: runBound, TokenID: "t", Scopes: []string{"read:runs"}}, http.StatusForbidden, "run_token_forbidden"},
		{"token without read:audit", Identity{Subject: "github:op", TokenID: "t", Scopes: []string{"read:runs", "write:runs"}}, http.StatusForbidden, "insufficient_scope"},
		{"token with read:audit", gateViewReadIdentity(), http.StatusOK, ""},
		{"session", testOperatorIdentity(), http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := callHostCapacity(f.srv, tc.id, "h1")
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantCode != "" {
				if got := hdErrCode(t, w); got != tc.wantCode {
					t.Errorf("code = %q, want %q", got, tc.wantCode)
				}
				if tc.wantCode == "insufficient_scope" && !strings.Contains(w.Body.String(), scopeGateViewRead) {
					t.Errorf("body = %s, want required_scope %s", w.Body.String(), scopeGateViewRead)
				}
			}
			if admitted := w.Code == http.StatusOK; admitted != campaignAmendmentsReadable(tc.id) {
				t.Errorf("admitted = %v, campaignAmendmentsReadable = %v: the read drifted from the predicate", admitted, !admitted)
			}
		})
	}
}

// TestGetHostCapacity_DeclaredReadAnswer pins R6/R10: a fresh 4/2
// declaration, then a heartbeat whose host_implement_limit is out of range.
func TestGetHostCapacity_DeclaredReadAnswer(t *testing.T) {
	f := newHCR(t, 2, dispatcherheartbeat.NewMemoryRepository())
	f.declare("h1", "", 4, 2)
	body, raw := f.read(gateViewReadIdentity(), "h1")
	g := onlyCapacityGroup(t, body)
	if g != (hostGoverningGroup{Kind: "capacity", Group: "host:h1:capacity", Limit: 4, Source: hostCapacitySourceDeclaration, DeclaringTokenID: "tok-hd-h1"}) {
		t.Errorf("capacity group = %+v, want {capacity host:h1:capacity 4 declaration tok-hd-h1}", g)
	}
	if body.HostLabel != "h1" || body.HostImplementLimit == nil || *body.HostImplementLimit != 2 || body.Heartbeat != hostGoverningHeartbeatFresh {
		t.Errorf("body = %+v, want host_label h1, host_implement_limit 2, heartbeat fresh", body)
	}
	if body.LastHeartbeatAt == nil || !body.LastHeartbeatAt.Equal(hcdT0) {
		t.Errorf("last_heartbeat_at = %v, want %v", body.LastHeartbeatAt, hcdT0)
	}
	if _, ok := raw["dropped_declaration"]; ok {
		t.Errorf("dropped_declaration present on an in-range declaration: %v", raw)
	}

	f.declare("h1", "", 4, 65)
	body, raw = f.read(gateViewReadIdentity(), "h1")
	g = onlyCapacityGroup(t, body)
	if body.DroppedDeclaration != hostdispatcher.DeclarationFieldHostImplementLimit {
		t.Errorf("dropped_declaration = %q, want host_implement_limit", body.DroppedDeclaration)
	}
	for _, want := range []string{"host_implement_limit", "was outside 1..64", hcdT0.Format(time.RFC3339), "(host_capacity, host_implement_limit and host_group_limits)", "no declared limit governs"} {
		if !strings.Contains(body.DroppedDeclarationReason, want) {
			t.Errorf("dropped_declaration_reason = %q, want it to contain %q", body.DroppedDeclarationReason, want)
		}
	}
	if g.Source == hostCapacitySourceDeclaration || g.Source != hostCapacitySourceFishhawkdDefault || g.Limit != 2 {
		t.Errorf("capacity group = %+v, want fishhawkd_default 2 after the dropped declaration", g)
	}
	for _, key := range []string{"host_implement_limit"} {
		if _, ok := raw[key]; ok {
			t.Errorf("%s present after a dropped declaration: %v", key, raw)
		}
	}
	if strings.Contains(mustJSON(t, raw["groups"]), "declaring_token_id") {
		t.Errorf("groups = %v, want no declaring_token_id off source declaration", raw["groups"])
	}
}

// TestGetHostCapacity_MarkerParity: the value the read reports is the value
// the REAL marker sizes host:<h>:capacity at, on the Postgres stores.
func TestGetHostCapacity_MarkerParity(t *testing.T) {
	f := newHCD(t, 2, nil)
	f.declare("h1", "", 4, 0)
	w := callHostCapacity(f.srv, gateViewReadIdentity(), "h1")
	if w.Code != http.StatusOK {
		t.Fatalf("read = %d:\n%s", w.Code, w.Body.String())
	}
	var body hostGoverningLimitsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	g := onlyCapacityGroup(t, body)
	if g.Limit != 4 || g.Source != hostCapacitySourceDeclaration {
		t.Fatalf("read capacity group = %+v, want 4 declaration", g)
	}
	f.admitPlans(4, f.plan, hostBody("h1"), "host:h1:capacity", g.Limit, nil)
	f.queuedOnCapacity(f.plan(), hostBody("h1"), "host:h1:capacity", g.Limit, g.Limit, nil)
}

// TestGetHostCapacity_StaleUsesFishhawkdDefault: a stale row and a
// future-dated row both report heartbeat stale and the fishhawkd default,
// with the row's last_heartbeat_at.
func TestGetHostCapacity_StaleUsesFishhawkdDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		move time.Duration
	}{
		{"stale", 2 * time.Minute},
		{"future-dated", -(hostdispatcher.FutureSkew + time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHCR(t, 2, dispatcherheartbeat.NewMemoryRepository())
			f.declare("h1", "", 4, 2)
			f.now = hcdT0.Add(tc.move)
			body, raw := f.read(gateViewReadIdentity(), "h1")
			g := onlyCapacityGroup(t, body)
			if g.Limit != 2 || g.Source != hostCapacitySourceFishhawkdDefault || g.DeclaringTokenID != "" {
				t.Errorf("capacity group = %+v, want fishhawkd_default 2 without declaring_token_id", g)
			}
			if body.Heartbeat != hostGoverningHeartbeatStale || body.LastHeartbeatAt == nil || !body.LastHeartbeatAt.Equal(hcdT0) {
				t.Errorf("body = %+v, want heartbeat stale with last_heartbeat_at %v", body, hcdT0)
			}
			if _, ok := raw["host_implement_limit"]; ok {
				t.Errorf("host_implement_limit present on a %s row: %v", tc.name, raw)
			}
		})
	}
}

// TestGetHostCapacity_NoRowDefaultThree: no row and no fishhawkd default is
// the built-in 3, heartbeat absent.
func TestGetHostCapacity_NoRowDefaultThree(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	body, raw := f.read(testOperatorIdentity(), "h1")
	g := onlyCapacityGroup(t, body)
	if g.Limit != 3 || g.Source != hostCapacitySourceDefault || body.Heartbeat != hostGoverningHeartbeatAbsent {
		t.Errorf("body = %+v, want default 3 with heartbeat absent", body)
	}
	for _, key := range []string{"last_heartbeat_at", "host_implement_limit", "dropped_declaration", "dropped_declaration_reason"} {
		if _, ok := raw[key]; ok {
			t.Errorf("%s present with no row: %v", key, raw)
		}
	}
}

// TestGetHostCapacity_NotConfigured: an unwired heartbeat repository reports
// not_configured and the fishhawkd default.
func TestGetHostCapacity_NotConfigured(t *testing.T) {
	f := newHCR(t, 5, nil)
	body, _ := f.read(gateViewReadIdentity(), "unknown")
	g := onlyCapacityGroup(t, body)
	if g.Limit != 5 || g.Source != hostCapacitySourceFishhawkdDefault || g.Group != "host:unknown:capacity" || body.Heartbeat != hostGoverningHeartbeatNotConfigured {
		t.Errorf("body = %+v, want fishhawkd_default 5 on host:unknown:capacity, heartbeat not_configured", body)
	}
}

// TestGetHostCapacity_AccountExact pins the caller's EXACT account (the
// marker's Get, never List, approval condition E4). The control arm reads
// A's row as A; (a) B, (b) the untenanted caller and (c) a tenanted caller
// against an untenanted row each read nothing.
func TestGetHostCapacity_AccountExact(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	f.srv.cfg.DefaultHostImplementLimit = 6
	acctA, acctB := uuid.NewString(), uuid.NewString()
	f.declare("h1", acctA, 4, 2)
	f.declare("h2", "", 5, 1)

	body, rawA := f.read(readIdentityIn(acctA), "h1")
	checkCeiling(t, body, rawA, 2, "declaration")
	if g := onlyCapacityGroup(t, body); g.Limit != 4 || g.Source != hostCapacitySourceDeclaration || body.Heartbeat != hostGoverningHeartbeatFresh {
		t.Fatalf("A reading A's row = %+v, want declaration 4 fresh", body)
	}

	for _, tc := range []struct {
		name    string
		account string
		host    string
	}{
		{"(a) account B reads A's row", acctB, "h1"},
		{"(b) untenanted caller reads a tenanted row", "", "h1"},
		{"(c) tenanted caller never reads an untenanted row", acctA, "h2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, raw := f.read(readIdentityIn(tc.account), tc.host)
			checkCeiling(t, body, raw, 6, "fishhawkd_default")
			g := onlyCapacityGroup(t, body)
			if g.Source == hostCapacitySourceDeclaration || body.Heartbeat != hostGoverningHeartbeatAbsent {
				t.Errorf("body = %+v, want a non-declaration source and heartbeat absent", body)
			}
			for _, key := range []string{"host_implement_limit", "last_heartbeat_at", "dropped_declaration"} {
				if _, ok := raw[key]; ok {
					t.Errorf("%s present for another partition's row: %v", key, raw)
				}
			}
			if strings.Contains(mustJSON(t, raw["groups"]), "declaring_token_id") {
				t.Errorf("groups = %v, want declaring_token_id omitted", raw["groups"])
			}
		})
	}
}

// TestGetHostCapacity_InvalidHost400: a label outside the marker's class is
// a 400 naming the host field, before any read.
func TestGetHostCapacity_InvalidHost400(t *testing.T) {
	mem := dispatcherheartbeat.NewMemoryRepository()
	mem.GetErr = errors.New("must not be read")
	f := newHCR(t, 0, mem)
	for _, host := range []string{"bad*host", strings.Repeat("a", 254), ""} {
		w := callHostCapacity(f.srv, gateViewReadIdentity(), host)
		if w.Code != http.StatusBadRequest || hdErrCode(t, w) != "validation_failed" || !strings.Contains(w.Body.String(), `"field":"host"`) {
			t.Errorf("host %q = %d %s, want 400 validation_failed field host", host, w.Code, w.Body.String())
		}
	}
}

// TestGetHostCapacity_ReadError: an unavailable database is a 503, any other
// read error a 500; neither claims a governing value.
func TestGetHostCapacity_ReadError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"unavailable", fmt.Errorf("acquire: %w", puddle.ErrClosedPool), http.StatusServiceUnavailable, "service_unavailable"},
		{"other", errors.New("heartbeat store broke"), http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := dispatcherheartbeat.NewMemoryRepository()
			mem.GetErr = tc.err
			f := newHCR(t, 2, mem)
			w := callHostCapacity(f.srv, gateViewReadIdentity(), "h1")
			if w.Code != tc.wantStatus || hdErrCode(t, w) != tc.wantCode {
				t.Errorf("read = %d %s, want %d %s", w.Code, w.Body.String(), tc.wantStatus, tc.wantCode)
			}
			if strings.Contains(w.Body.String(), `"groups"`) {
				t.Errorf("error body carries groups: %s", w.Body.String())
			}
		})
	}
}

// TestGetHostCapacity_HostDispatcherTokenRefused: through the real
// middleware, a host-dispatcher/<host> token is refused by the route clamp
// (the read is not in hostdispatcher.Routes()), while an operator token with
// read:audit reaches the registered route.
func TestGetHostCapacity_HostDispatcherTokenRefused(t *testing.T) {
	f := newHDFixture(t)
	dispatcher := f.mint(hdSubject, append(hostdispatcher.Scopes(), scopeGateViewRead)...)
	w := f.do(http.MethodGet, "/v0/host-dispatchers/devbox/capacity", dispatcher, "")
	if w.Code != http.StatusForbidden || hdErrCode(t, w) != "host_dispatcher_route_forbidden" {
		t.Errorf("dispatcher read = %d %s, want 403 host_dispatcher_route_forbidden", w.Code, w.Body.String())
	}
	operator := f.mint("github:op", scopeGateViewRead)
	w = f.do(http.MethodGet, "/v0/host-dispatchers/devbox/capacity", operator, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"group":"host:devbox:capacity"`) {
		t.Errorf("operator read = %d %s, want 200 naming host:devbox:capacity", w.Code, w.Body.String())
	}
}

// TestOpenAPI_HostCapacityReadDocumented pins the contract: path,
// operationId, the refusal codes, the schemas and the account residual.
func TestOpenAPI_HostCapacityReadDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Summary     string         `yaml:"summary"`
			OperationID string         `yaml:"operationId"`
			Description string         `yaml:"description"`
			Responses   map[string]any `yaml:"responses"`
		} `yaml:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required   []string       `yaml:"required"`
				Properties map[string]any `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	op, ok := doc.Paths["/v0/host-dispatchers/{host}/capacity"]["get"]
	if !ok || op.OperationID != "getHostCapacity" {
		t.Fatalf("route get = %+v (present %v), want operationId getHostCapacity", op, ok)
	}
	for _, code := range []string{"200", "400", "401", "403", "500", "503"} {
		if _, ok := op.Responses[code]; !ok {
			t.Errorf("response %s missing", code)
		}
	}
	desc := strings.Join(strings.Fields(op.Description), " ")
	for _, want := range []string{"run_token_forbidden", "read:audit", "a match is not a guarantee for runs in another account partition", "#5746"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description lacks %q", want)
		}
	}
	limits := doc.Components.Schemas["HostGoverningLimits"]
	const flag = "implement_ceiling_configured"
	prop, _ := limits.Properties[flag].(map[string]any)
	if slices.Contains(limits.Required, flag) || prop["type"] != "boolean" ||
		!strings.Contains(op.Summary, "implement ceiling") || !strings.Contains(desc, "kind: implement") ||
		!strings.Contains(mustJSON(t, doc.Components.Schemas["HostGoverningGroup"].Properties["kind"]), "implement") {
		t.Error("document optional implement flag, kind and ceiling in v0.openapi.yaml, v0.md and generated reference/api.md")
	}
	for name, props := range map[string][]string{
		"HostGoverningLimits": {"host_label", "groups", "ignored_implement_limit", "host_implement_limit", "heartbeat", "last_heartbeat_at", "dropped_declaration", "dropped_declaration_reason"},
		"HostGoverningGroup":  {"kind", "name", "group", "limit", "source", "declaring_token_id", "ignored_declaration"},
	} {
		sch, ok := doc.Components.Schemas[name]
		if !ok {
			t.Errorf("schema %s missing", name)
			continue
		}
		for _, p := range props {
			if _, ok := sch.Properties[p]; !ok {
				t.Errorf("%s.%s missing", name, p)
			}
		}
	}
}

// TestHostGoverningLimitsBody_UnknownDroppedFieldOmitted: only the two
// closed declaration fields are reported as dropped; a row carrying any
// other value (written around ingest) reports neither key.
func TestHostGoverningLimitsBody_UnknownDroppedFieldOmitted(t *testing.T) {
	read := hostLimitsRead{configured: true, found: true, fresh: true,
		rec: dispatcherheartbeat.Record{HostLabel: "h1", ReceivedAt: hcdT0, DroppedDeclaration: "host_capacity\x07<script>"}}
	body := hostGoverningLimitsBody("h1", hostLimits{capacity: 3, source: hostCapacitySourceDefault}, read)
	if body.DroppedDeclaration != "" || body.DroppedDeclarationReason != "" {
		t.Errorf("body = %+v, want no dropped_declaration for an off-grammar field", body)
	}
	read.rec.DroppedDeclaration = hostdispatcher.DeclarationFieldHostCapacity
	if body := hostGoverningLimitsBody("h1", hostLimits{capacity: 3, source: hostCapacitySourceDefault}, read); body.DroppedDeclaration != hostdispatcher.DeclarationFieldHostCapacity {
		t.Errorf("body = %+v, want dropped_declaration host_capacity", body)
	}
}

// TestGetHostCapacity_HostGroupsBuiltinDefault (ADR-094 A6 item 5): with no
// row and no fishhawkd default, verify and preview-target are still listed,
// each at the built-in 1, source default, after the capacity entry.
func TestGetHostCapacity_HostGroupsBuiltinDefault(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	body, _ := f.read(gateViewReadIdentity(), "h1")
	onlyCapacityGroup(t, body)
	wantHostGroups(t, body,
		hostGoverningGroup{Name: "verify", Group: "local-verify:h1", Limit: 1, Source: hostCapacitySourceDefault},
		hostGoverningGroup{Name: "preview-target", Group: "host:h1:preview-target", Limit: 1, Source: hostCapacitySourceDefault},
	)
}

// TestGetHostCapacity_HostGroupsFishhawkdDefault: fishhawkd's
// --default-host-group-limit entries are rung (b), source
// fishhawkd_default; a name only the default carries is listed after
// verify and preview-target.
func TestGetHostCapacity_HostGroupsFishhawkdDefault(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	f.srv.cfg.DefaultHostGroupLimits = map[string]int{"verify": 2, "alpha": 3}
	body, _ := f.read(gateViewReadIdentity(), "h1")
	wantHostGroups(t, body,
		hostGoverningGroup{Name: "verify", Group: "local-verify:h1", Limit: 2, Source: hostCapacitySourceFishhawkdDefault},
		hostGoverningGroup{Name: "preview-target", Group: "host:h1:preview-target", Limit: 1, Source: hostCapacitySourceDefault},
		hostGoverningGroup{Name: "alpha", Group: "host:h1:alpha", Limit: 3, Source: hostCapacitySourceFishhawkdDefault},
	)
}

// TestGetHostCapacity_HostGroupsDeclaration: a fresh declaration is rung
// (a), source declaration with the declaring token; names from the
// declaration and the default are merged and sorted after verify and
// preview-target. A stale row still contributes names and ignored values
// for its own account only.
func TestGetHostCapacity_HostGroupsDeclaration(t *testing.T) {
	f := newHCR(t, 0, dispatcherheartbeat.NewMemoryRepository())
	f.srv.cfg.DefaultHostGroupLimits = map[string]int{"verify": 2, "alpha": 3}
	acct := uuid.NewString()
	if resp := f.declareGroups("h1", acct, 0, 0, `{"zeta":5,"verify":4,"preview-target":2}`); resp.DroppedDeclaration != "" {
		t.Fatalf("declaration dropped %q, want kept", resp.DroppedDeclaration)
	}
	body, _ := f.read(readIdentityIn(acct), "h1")
	onlyCapacityGroup(t, body)
	wantHostGroups(t, body,
		hostGoverningGroup{Name: "verify", Group: "local-verify:h1", Limit: 4, Source: hostCapacitySourceDeclaration, DeclaringTokenID: "tok-hd-h1"},
		hostGoverningGroup{Name: "preview-target", Group: "host:h1:preview-target", Limit: 2, Source: hostCapacitySourceDeclaration, DeclaringTokenID: "tok-hd-h1"},
		hostGoverningGroup{Name: "alpha", Group: "host:h1:alpha", Limit: 3, Source: hostCapacitySourceFishhawkdDefault},
		hostGoverningGroup{Name: "zeta", Group: "host:h1:zeta", Limit: 5, Source: hostCapacitySourceDeclaration, DeclaringTokenID: "tok-hd-h1"},
	)
	fallback := []hostGoverningGroup{
		{Name: "verify", Group: "local-verify:h1", Limit: 2, Source: hostCapacitySourceFishhawkdDefault},
		{Name: "preview-target", Group: "host:h1:preview-target", Limit: 1, Source: hostCapacitySourceDefault},
		{Name: "alpha", Group: "host:h1:alpha", Limit: 3, Source: hostCapacitySourceFishhawkdDefault},
	}
	other := readIdentityIn(uuid.NewString())
	body, _ = f.read(other, "h1")
	wantHostGroups(t, body, append([]hostGoverningGroup(nil), fallback...)...)
	f.now = hcdT0.Add(2 * time.Minute)
	body, _ = f.read(other, "h1")
	wantHostGroups(t, body, append([]hostGoverningGroup(nil), fallback...)...)
	body, _ = f.read(readIdentityIn(acct), "h1")
	if body.Heartbeat != hostGoverningHeartbeatStale {
		t.Fatalf("heartbeat = %q, want stale", body.Heartbeat)
	}
	fallback[0].IgnoredDeclaration = &concurrencyIgnoredDeclaration{Reason: "stale", Limit: 4}
	fallback[1].IgnoredDeclaration = &concurrencyIgnoredDeclaration{Reason: "stale", Limit: 2}
	wantHostGroups(t, body, append(fallback, hostGoverningGroup{
		Name: "zeta", Group: "host:h1:zeta", Limit: 1, Source: hostCapacitySourceDefault,
		IgnoredDeclaration: &concurrencyIgnoredDeclaration{Reason: "stale", Limit: 5},
	})...)
}

// TestGetHostCapacity_DroppedHostGroupLimits (approval condition F3): each
// host_group_limits drop, declared through the REAL ingest handler, renders
// the offending field and a reason stating the ACTUAL cause, naming all
// three declaration parts; no declared limit governs afterwards.
func TestGetHostCapacity_DroppedHostGroupLimits(t *testing.T) {
	var many []string
	for i := 0; i <= hostdispatcher.MaxHostGroupLimits; i++ {
		many = append(many, fmt.Sprintf(`"g%02d":1`, i))
	}
	for _, tc := range []struct {
		name      string
		groups    string
		wantField string
		wantCause string
	}{
		{"reserved capacity", `{"capacity":4}`, "host_group_limits.capacity", "names a reserved key"},
		{"invalid key echoed", `{"Verify":2}`, "host_group_limits.Verify", "has an invalid key"},
		{"invalid key not echo-safe", `{"bad key":2}`, "host_group_limits", "has an invalid key"},
		{"out of range", `{"verify":65}`, "host_group_limits.verify", "was outside 1..64"},
		{"duplicate key", `{"verify":2,"verify":3}`, "host_group_limits.verify", "has a duplicate key"},
		{"17 entries", "{" + strings.Join(many, ",") + "}", "host_group_limits", "held more than 16 entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHCR(t, 2, dispatcherheartbeat.NewMemoryRepository())
			f.declareGroups("h1", "", 4, 2, `{"verify":3}`)
			if resp := f.declareGroups("h1", "", 4, 2, tc.groups); resp.DroppedDeclaration != tc.wantField {
				t.Fatalf("heartbeat dropped_declaration = %q, want %q", resp.DroppedDeclaration, tc.wantField)
			}
			body, raw := f.read(gateViewReadIdentity(), "h1")
			if body.DroppedDeclaration != tc.wantField {
				t.Errorf("dropped_declaration = %q, want %q", body.DroppedDeclaration, tc.wantField)
			}
			for _, want := range []string{tc.wantField + " in the last heartbeat", tc.wantCause, "(host_capacity, host_implement_limit and host_group_limits)", "no declared limit governs"} {
				if !strings.Contains(body.DroppedDeclarationReason, want) {
					t.Errorf("dropped_declaration_reason = %q, want it to contain %q", body.DroppedDeclarationReason, want)
				}
			}
			if g := onlyCapacityGroup(t, body); g.Source != hostCapacitySourceFishhawkdDefault || g.Limit != 2 {
				t.Errorf("capacity group = %+v, want fishhawkd_default 2 after the drop", g)
			}
			if _, ok := raw["host_implement_limit"]; ok {
				t.Errorf("host_implement_limit present after the drop: %v", raw)
			}
			for _, g := range hostGroupsOf(body) {
				if g.Source == hostCapacitySourceDeclaration {
					t.Errorf("host group %+v still governs from the dropped declaration", g)
				}
			}
		})
	}
}

// TestHostGoverningLimitsBody_DroppedHostGroupLimitsRendering: a stored
// dropped_declaration is re-validated with the ECHO-SAFE grammar (approval
// condition F3), so host_group_limits.capacity and .Verify render in full;
// an unsafe stored key renders bare host_group_limits; a row with no
// recorded cause still gets a reason; an off-set cause is not trusted.
func TestHostGoverningLimitsBody_DroppedHostGroupLimitsRendering(t *testing.T) {
	limits := hostLimits{capacity: 3, source: hostCapacitySourceDefault}
	for _, tc := range []struct {
		name      string
		field     string
		cause     hostdispatcher.DeclarationDropCause
		wantField string
		wantIn    string
		wantOut   string
	}{
		{"reserved renders in full", "host_group_limits.capacity", hostdispatcher.DropCauseReservedKey, "host_group_limits.capacity", "names a reserved key", ""},
		{"upper-case renders in full", "host_group_limits.Verify", hostdispatcher.DropCauseInvalidKey, "host_group_limits.Verify", "has an invalid key", ""},
		{"unsafe key renders bare", "host_group_limits.bad key\x07<script>", hostdispatcher.DropCauseInvalidKey, "host_group_limits", "has an invalid key", "<script>"},
		{"no cause on an older row", "host_group_limits.verify", "", "host_group_limits.verify", "was invalid (a reserved, invalid or duplicate key", ""},
		{"off-set cause not trusted", "host_group_limits.verify", "bogus\x07", "host_group_limits.verify", "was invalid (", "bogus"},
		{"A5 field with no cause is out of range", "host_capacity", "", "host_capacity", "was outside 1..64", ""},
		{"A5 field ignores a group cause", "host_implement_limit", hostdispatcher.DropCauseDuplicateKey, "host_implement_limit", "was outside 1..64", "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := hostLimitsRead{configured: true, found: true, fresh: true,
				rec: dispatcherheartbeat.Record{HostLabel: "h1", ReceivedAt: hcdT0, DroppedDeclaration: tc.field, DroppedDeclarationCause: tc.cause}}
			body := hostGoverningLimitsBody("h1", limits, read)
			if body.DroppedDeclaration != tc.wantField {
				t.Errorf("dropped_declaration = %q, want %q", body.DroppedDeclaration, tc.wantField)
			}
			if !strings.Contains(body.DroppedDeclarationReason, tc.wantField+" in the last heartbeat") || !strings.Contains(body.DroppedDeclarationReason, tc.wantIn) {
				t.Errorf("dropped_declaration_reason = %q, want %q and %q", body.DroppedDeclarationReason, tc.wantField, tc.wantIn)
			}
			if tc.wantOut != "" && strings.Contains(body.DroppedDeclarationReason, tc.wantOut) {
				t.Errorf("dropped_declaration_reason = %q, carries %q", body.DroppedDeclarationReason, tc.wantOut)
			}
		})
	}
}

func checkCeiling(t *testing.T, body hostGoverningLimitsResponse, raw map[string]any, limit int, source string) {
	t.Helper()
	onlyCapacityGroup(t, body)
	if raw["implement_ceiling_configured"] != (limit > 0) || body.ImplementCeilingConfigured != (limit > 0) {
		t.Fatalf("ceiling flag = %v, want limit %d", raw["implement_ceiling_configured"], limit)
	}
	declared := source == "declaration"
	if _, ok := raw["host_implement_limit"]; ok != declared || (body.HostImplementLimit != nil) != declared || declared && *body.HostImplementLimit != limit {
		t.Fatalf("declaration-only field: %v", raw)
	}
	if limit == 0 {
		return
	}
	i := len(body.Groups) - 1
	e := body.Groups[i]
	if e.Name != "" || e.Group != "local-implement:"+body.HostLabel || e.Limit != limit || e.Source != source {
		t.Fatalf("ceiling = %+v, want %d %s", e, limit, source)
	}
	if _, ok := raw["groups"].([]any)[i].(map[string]any)["declaring_token_id"]; ok != declared || declared && e.DeclaringTokenID != "tok-hd-"+body.HostLabel {
		t.Fatalf("token provenance: %v", raw)
	}
}

func TestGetHostCapacity_ImplementCeiling(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		fallback, capacity, impl int
		move                     time.Duration
		heartbeat                string
		want                     int
		source, ignored          string
		previous                 int
	}{
		{"declared", 2, 6, 4, 0, "fresh", 4, "declaration", "", 0},
		{"implement only", 0, 0, 4, 0, "fresh", 4, "declaration", "", 0},
		{"capacity only", 2, 6, 0, 0, "fresh", 2, "fishhawkd_default", "", 0},
		{"no ceiling", 0, 6, 0, 0, "fresh", 0, "", "", 0},
		{"absent", 2, 0, 0, 0, "absent", 2, "fishhawkd_default", "", 0},
		{"another label", 0, 6, 4, 0, "absent", 0, "", "", 0},
		{"unwired", 2, 0, 0, 0, "not_configured", 2, "fishhawkd_default", "", 0},
		{"stale", 2, 6, 4, 2 * time.Minute, "stale", 2, "fishhawkd_default", "stale", 4},
		{"stale absent", 2, 6, 0, 2 * time.Minute, "stale", 2, "fishhawkd_default", "", 0},
		{"stale uncapped", 0, 6, 4, 2 * time.Minute, "stale", 0, "", "stale", 4},
		{"future", 2, 6, 4, -hostdispatcher.FutureSkew - time.Minute, "stale", 2, "fishhawkd_default", "stale", 4},
		{"dropped", 2, 65, 4, 0, "fresh", 2, "fishhawkd_default", "dropped", 0},
		{"dropped uncapped", 0, 65, 4, 0, "fresh", 0, "", "dropped", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var repo dispatcherheartbeat.Repository
			if tc.name != "unwired" {
				repo = dispatcherheartbeat.NewMemoryRepository()
			}
			f := newHCR(t, 3, repo)
			f.srv.cfg.DefaultHostImplementLimit = tc.fallback
			if tc.capacity != 0 || tc.impl != 0 {
				label := "h1"
				if tc.name == "another label" {
					label = "h2"
				}
				f.declareGroups(label, "", tc.capacity, tc.impl, "")
			}
			f.now = f.now.Add(tc.move)
			body, raw := f.read(gateViewReadIdentity(), "h1")
			checkCeiling(t, body, raw, tc.want, tc.source)
			if body.Heartbeat != tc.heartbeat || (body.DroppedDeclarationReason != "") != (tc.ignored == "dropped") {
				t.Fatalf("heartbeat evidence: %+v", body)
			}
			if tc.heartbeat == "stale" && (body.Groups[0].IgnoredDeclaration == nil || body.Groups[0].IgnoredDeclaration.Limit != 6 || body.LastHeartbeatAt == nil || !body.LastHeartbeatAt.Equal(hcdT0)) {
				t.Fatalf("lost stale capacity: %+v", body)
			}
			if tc.want == 0 {
				if tc.ignored == "dropped" && body.DroppedDeclaration != "host_capacity" {
					t.Fatalf("missing uncapped drop field: %+v", body)
				}
				if body.IgnoredImplementLimit != tc.previous {
					t.Fatalf("ignored uncapped: %+v", body)
				}
				return
			}
			var want *concurrencyIgnoredDeclaration
			if tc.ignored != "" {
				want = &concurrencyIgnoredDeclaration{Reason: tc.ignored, Limit: tc.previous}
			}
			if got := body.Groups[len(body.Groups)-1].IgnoredDeclaration; !reflect.DeepEqual(got, want) {
				t.Fatalf("ignored implement = %+v, want %+v", got, want)
			}
		})
	}
}
