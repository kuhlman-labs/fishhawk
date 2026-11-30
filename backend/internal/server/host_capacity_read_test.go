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

func onlyCapacityGroup(t *testing.T, body hostGoverningLimitsResponse) hostGoverningGroup {
	t.Helper()
	if len(body.Groups) != 1 || body.Groups[0].Kind != hostGoverningGroupKindCapacity {
		t.Fatalf("groups = %+v, want exactly one kind=capacity entry", body.Groups)
	}
	return body.Groups[0]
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
	for _, want := range []string{"host_implement_limit", "1..64", hcdT0.Format(time.RFC3339), "neither declared limit governs"} {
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
	acctA, acctB := uuid.NewString(), uuid.NewString()
	f.declare("h1", acctA, 4, 2)
	f.declare("h2", "", 5, 1)

	body, _ := f.read(readIdentityIn(acctA), "h1")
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
	for name, props := range map[string][]string{
		"HostGoverningLimits": {"host_label", "groups", "host_implement_limit", "heartbeat", "last_heartbeat_at", "dropped_declaration", "dropped_declaration_reason"},
		"HostGoverningGroup":  {"kind", "group", "limit", "source", "declaring_token_id"},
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
