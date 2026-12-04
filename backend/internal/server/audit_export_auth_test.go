package server

// audit_export_auth_test.go — the E9.5/#1608 authorization matrix for
// the bulk export surfaces (GET /v0/audit/export, /v0/audit/export.csv,
// /v0/reports/agent-changes and .md), plus the ADR-054 raw-bundle
// non-inlining invariant: exports carry content-hash POINTERS only,
// never trace bundle bytes.
//
// The matrix tests drive the FULL middleware chain (Handler()) so the
// bearerAuth token resolution → requireWriteScope path is exercised
// end-to-end; the cookie-session bypass is asserted at the handler
// layer with an injected TokenID=="" identity, the same convention the
// package's other scope tests use (see runs_fake_test.go).
//
// The agent refusal (#6009, Captain ruling D25 A): both EXPORT surfaces
// refuse every agent identity (isAgentSubject) with 403
// audit_export_requires_human before the scope check and any read, because
// the export returns captain_request_* payloads raw, outside the ADR-159 D6
// envelope. Humans keep the complete, verifiable chain; the agent-changes
// reports are not refused. The TestExportSurfaces_Agent* /
// TestAuditExport_AgentSubjectsRefusedBeforeAnyRead /
// TestExportSurfaces_HumanBearerCompleteChain tests below pin it.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// exportAuthSurfaces enumerates every route the read:audit-export scope
// gates. A surface added to the export family must be added here (and
// given the same guard) or the matrix goes stale.
var exportAuthSurfaces = []struct{ name, path string }{
	{"export-json", "/v0/audit/export"},
	{"export-csv", "/v0/audit/export.csv"},
	{"report-json", "/v0/reports/agent-changes"},
	{"report-md", "/v0/reports/agent-changes.md"},
}

// stubAPITokenRepo satisfies apitoken.Repository for the one method
// bearerAuth calls. Every other method panics through the embedded nil
// interface so an accidental call is loud.
type stubAPITokenRepo struct {
	apitoken.Repository
	tok *apitoken.Token
}

func (s *stubAPITokenRepo) Authenticate(_ context.Context, plaintext string) (*apitoken.Token, error) {
	if s.tok != nil && plaintext == s.tok.PlainText {
		return s.tok, nil
	}
	return nil, apitoken.ErrNotFound
}

func stubToken(scopes ...string) *stubAPITokenRepo {
	return &stubAPITokenRepo{tok: &apitoken.Token{
		ID:        uuid.New(),
		Subject:   "github:op",
		Scopes:    scopes,
		PlainText: "fhk_test_export_matrix",
	}}
}

func exportAuthGET(s *Server, path, bearer string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Anonymous callers are 401 on every export surface — before the
// configuration probe, so an unauthenticated caller cannot even learn
// whether export is configured.
func TestExportSurfaces_Anonymous_401(t *testing.T) {
	s := New(Config{})
	for _, sf := range exportAuthSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			rec := exportAuthGET(s, sf.path, "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "authentication_required") {
				t.Errorf("body = %s, want authentication_required", rec.Body.String())
			}
		})
	}
}

// A real bearer token resolved through the full middleware chain that
// lacks read:audit-export is 403 with the required scope named.
func TestExportSurfaces_TokenMissingScope_403(t *testing.T) {
	repo := stubToken("read:runs", "read:audit", "write:runs")
	s := New(Config{APITokenRepo: repo})
	for _, sf := range exportAuthSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			rec := exportAuthGET(s, sf.path, repo.tok.PlainText)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "insufficient_scope") {
				t.Errorf("body = %s, want insufficient_scope", body)
			}
			if !strings.Contains(body, `"required_scope":"read:audit-export"`) {
				t.Errorf("body = %s, want details.required_scope=read:audit-export", body)
			}
		})
	}
}

// A bearer token carrying read:audit-export passes the gate on every
// surface: on an unconfigured server the next stop is the 503 config
// probe, which proves the auth gate admitted the call (the gate sits
// in front of the probe).
func TestExportSurfaces_ScopedToken_PassesGate(t *testing.T) {
	repo := stubToken("read:audit-export")
	s := New(Config{APITokenRepo: repo})
	for _, sf := range exportAuthSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			rec := exportAuthGET(s, sf.path, repo.tok.PlainText)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 (past the auth gate); body %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "audit_export_unconfigured") {
				t.Errorf("body = %s, want audit_export_unconfigured", rec.Body.String())
			}
		})
	}
}

// Cookie-session operators (TokenID == "", GitHub OAuth, no scope list)
// bypass scope enforcement per requireWriteScope's established
// contract. Asserted at the handler layer with an injected identity.
func TestExportSurfaces_CookieSession_BypassesScope(t *testing.T) {
	s := New(Config{})
	session := Identity{Subject: "github:op", UserID: "user-1", SessionID: "sess-1"}
	handlers := map[string]http.HandlerFunc{
		"/v0/audit/export":             s.handleAuditExport,
		"/v0/audit/export.csv":         s.handleAuditExportCSV,
		"/v0/reports/agent-changes":    s.handleAgentChangesReport,
		"/v0/reports/agent-changes.md": s.handleAgentChangesReportMarkdown,
	}
	for path, h := range handlers {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, session))
		h(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want 503 (cookie session past the auth gate); body %s",
				path, rec.Code, rec.Body.String())
		}
	}
}

// exportTraceStoreProbe is a tracestore.Storage whose read methods
// record being called and whose bundle bytes are distinctive. The
// export surfaces must never read the store (they serialize audit-chain
// POINTER entries only), so any Get/Stat/List call is itself a failure.
type exportTraceStoreProbe struct {
	rawBody   string
	readCalls int
}

func (p *exportTraceStoreProbe) Put(_ context.Context, _ tracestore.BundleRef, body io.Reader) error {
	_, err := io.Copy(io.Discard, body)
	return err
}

func (p *exportTraceStoreProbe) Get(_ context.Context, _ tracestore.BundleRef) (io.ReadCloser, error) {
	p.readCalls++
	return io.NopCloser(strings.NewReader(p.rawBody)), nil
}

func (p *exportTraceStoreProbe) Stat(_ context.Context, _ tracestore.BundleRef) (tracestore.Stat, error) {
	p.readCalls++
	return tracestore.Stat{Size: int64(len(p.rawBody))}, nil
}

func (p *exportTraceStoreProbe) List(_ context.Context, _ uuid.UUID) ([]tracestore.BundleRef, error) {
	p.readCalls++
	return nil, nil
}

// tracePointerEntries builds a chained pair of trace_uploaded entries
// (raw + redacted) whose payloads carry the production pointer shape
// ({variant, content_hash, size_bytes}) — the exact rows a real run
// with raw traces present exports.
func tracePointerEntries(t *testing.T, runID uuid.UUID, rawHash, redactedHash string) []*audit.Entry {
	t.Helper()
	actor := audit.ActorSystem
	subject := "system@fishhawk"
	var out []*audit.Entry
	var prev *string
	for i, variantHash := range []struct{ variant, hash string }{
		{"raw", rawHash}, {"redacted", redactedHash},
	} {
		ts := time.Date(2026, 6, 1, 10, i, 0, 0, time.UTC)
		payload := json.RawMessage(fmt.Sprintf(
			`{"variant":%q,"content_hash":%q,"size_bytes":64}`, variantHash.variant, variantHash.hash))
		h, err := audit.ComputeEntryHash(audit.HashInputs{
			RunID:        &runID,
			Timestamp:    ts,
			Category:     "trace_uploaded",
			ActorKind:    &actor,
			ActorSubject: &subject,
			Payload:      payload,
			PrevHash:     prev,
		})
		if err != nil {
			t.Fatalf("compute hash: %v", err)
		}
		out = append(out, &audit.Entry{
			ID:           uuid.New(),
			Sequence:     int64(i + 1),
			RunID:        &runID,
			Timestamp:    ts,
			Category:     "trace_uploaded",
			ActorKind:    &actor,
			ActorSubject: &subject,
			Payload:      payload,
			PrevHash:     prev,
			EntryHash:    h,
		})
		hh := h
		prev = &hh
	}
	return out
}

// The done-means invariant (E9.5/#1608, ADR-054): over a run WITH raw
// traces present, no export render path inlines a raw bundle — the
// responses carry the content-hash pointers and the trace store is
// never read.
func TestExportSurfaces_NeverInlineRawBundle(t *testing.T) {
	const (
		rawHash      = "raw0hash0deadbeef0raw0hash0deadbeef0raw0hash0deadbeef0raw0hash00"
		redactedHash = "red0hash0cafef00d0red0hash0cafef00d0red0hash0cafef00d0red0hash00"
		rawMarker    = "RAW-BUNDLE-BYTES-MUST-NEVER-LEAVE-THE-STORE"
	)
	probe := &exportTraceStoreProbe{rawBody: rawMarker}

	fr := newFakeRepo()
	runID := seedExportRun(fr, "acme/app", time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))
	af := &exportAuditFake{perRun: map[uuid.UUID][]*audit.Entry{
		runID: tracePointerEntries(t, runID, rawHash, redactedHash),
	}}
	s := New(Config{
		AuditRepo:   af,
		RunRepo:     fr,
		SigningRepo: &exportSigningFake{},
		TraceStore:  probe,
	})

	responses := map[string]*httptest.ResponseRecorder{
		"export-json": doExport(s, ""),
		"export-csv":  doExportCSV(s, ""),
		"report-json": doReport(s, ""),
		"report-md":   doReportMarkdown(s, ""),
	}
	for name, rec := range responses {
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200; body %s", name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), rawMarker) {
			t.Errorf("%s: response inlines raw bundle bytes — the export must carry pointers only", name)
		}
	}
	// The pointer rows themselves are exported (hashes present in both
	// export renders) — pointers out, bytes never.
	for _, name := range []string{"export-json", "export-csv"} {
		if !strings.Contains(responses[name].Body.String(), rawHash) {
			t.Errorf("%s: raw-variant content-hash pointer missing from the exported chain", name)
		}
	}
	if probe.readCalls != 0 {
		t.Errorf("trace store read %d time(s) by export surfaces; want 0 (pointer-only contract)", probe.readCalls)
	}
}

// ---------------------------------------------------------------------
// Agent refusal on the compliance export (#6009, Captain ruling D25 A).
// ---------------------------------------------------------------------

// captainRequestProbeCategories are the five ADR-159 captain_request_*
// categories whose payloads carry untrusted question / answer text.
var captainRequestProbeCategories = []string{
	"captain_request_raised", "captain_request_answered", "captain_request_withdrawn",
	"captain_request_dismissed", "captain_request_retired",
}

// captainRequestProbe is the unique marker carried as the FIRST JSON member
// of the category's payload, so it survives the CSV's payload_summary cap.
func captainRequestProbe(category string) string {
	return "PROBE-6009-" + strings.TrimPrefix(category, "captain_request_")
}

// captainRequestGlobalChain builds a genuinely hash-chained run-less chain
// (audit.ComputeEntryHash, exactly as chainEntries does) of the five
// captain_request_* categories plus one unrelated token_issued entry. Every
// captain_request_* payload opens with its unique probe.
func captainRequestGlobalChain(t *testing.T) []*audit.Entry {
	t.Helper()
	actor := audit.ActorUser
	subject := "github:op"
	var out []*audit.Entry
	var prev *string
	cats := append(append([]string(nil), captainRequestProbeCategories...), "token_issued")
	for i, cat := range cats {
		ts := time.Date(2026, 12, 1, 9, i, 0, 0, time.UTC)
		var payload json.RawMessage
		if cat == "token_issued" {
			payload = json.RawMessage(`{"token_id":"tok-unrelated"}`)
		} else {
			payload = json.RawMessage(fmt.Sprintf(`{"question":%q,"request_id":"req-%d"}`, captainRequestProbe(cat), i))
		}
		h, err := audit.ComputeEntryHash(audit.HashInputs{
			Timestamp:    ts,
			Category:     cat,
			ActorKind:    &actor,
			ActorSubject: &subject,
			Payload:      payload,
			PrevHash:     prev,
		})
		if err != nil {
			t.Fatalf("compute hash: %v", err)
		}
		out = append(out, &audit.Entry{
			ID:           uuid.New(),
			Sequence:     int64(i + 1),
			Timestamp:    ts,
			Category:     cat,
			ActorKind:    &actor,
			ActorSubject: &subject,
			Payload:      payload,
			PrevHash:     prev,
			EntryHash:    h,
		})
		hh := h
		prev = &hh
	}
	return out
}

// multiTokenAPIRepo resolves several apitoken bearers through one server, so
// a human and an operator-agent token holding the same scopes are compared
// on the same configuration. Unused methods panic via the nil embed.
type multiTokenAPIRepo struct {
	apitoken.Repository
	byPlain map[string]*apitoken.Token
}

func (m *multiTokenAPIRepo) Authenticate(_ context.Context, plaintext string) (*apitoken.Token, error) {
	if tok, ok := m.byPlain[plaintext]; ok {
		return tok, nil
	}
	return nil, apitoken.ErrNotFound
}

// countingExportAudit counts every audit-repository read the export
// handlers make, so "refused before any read" is asserted from state.
type countingExportAudit struct {
	*exportAuditFake
	reads int
}

func (c *countingExportAudit) ListForRun(ctx context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	c.reads++
	return c.exportAuditFake.ListForRun(ctx, runID)
}

func (c *countingExportAudit) ListGlobal(ctx context.Context) ([]*audit.Entry, error) {
	c.reads++
	return c.exportAuditFake.ListGlobal(ctx)
}

func (c *countingExportAudit) ListGlobalByAccount(ctx context.Context, accountID *uuid.UUID) ([]*audit.Entry, error) {
	c.reads++
	return c.exportAuditFake.ListGlobalByAccount(ctx, accountID)
}

const (
	humanExportBearer    = "fhk_test_export_human"
	agentExportBearer    = "fhk_test_export_operator_agent"
	agentExportSubject   = "operator-agent/operator-role-v0"
	runBoundScopedBearer = mcptoken.TokenPrefix + "test-export-run-scoped"
	runBoundBareBearer   = mcptoken.TokenPrefix + "test-export-run-bare"
)

// agentRefusalFixture is a CONFIGURED export server whose global chain holds
// the five captain_request_* probes, reachable by a human bearer, an
// operator-agent bearer (both holding read:audit-export) and two run-bound
// fhm_ bearers (one with read:audit-export, one without).
type agentRefusalFixture struct {
	s     *Server
	audit *countingExportAudit
	runID uuid.UUID
}

func newAgentRefusalFixture(t *testing.T) agentRefusalFixture {
	t.Helper()
	fr := newFakeRepo()
	runID := seedExportRun(fr, "acme/app", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	af := &countingExportAudit{exportAuditFake: &exportAuditFake{
		perRun: map[uuid.UUID][]*audit.Entry{},
		global: captainRequestGlobalChain(t),
	}}
	api := &multiTokenAPIRepo{byPlain: map[string]*apitoken.Token{
		humanExportBearer: {ID: uuid.New(), Subject: "github:op",
			Scopes: []string{"read:audit-export"}, PlainText: humanExportBearer},
		agentExportBearer: {ID: uuid.New(), Subject: agentExportSubject,
			Scopes: []string{"read:audit-export"}, PlainText: agentExportBearer},
	}}
	mcp := newFakeMCPTokenRepo()
	for plain, scopes := range map[string][]string{
		runBoundScopedBearer: {"read:runs", "read:audit-export"},
		runBoundBareBearer:   {"read:runs"},
	} {
		tok := &mcptoken.Token{ID: uuid.New(), RunID: runID, Scopes: scopes, PlainText: plain,
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
		mcp.tokens[tok.ID] = tok
		mcp.byPlain[plain] = tok
	}
	s := New(Config{
		AuditRepo:    af,
		RunRepo:      fr,
		SigningRepo:  &exportSigningFake{},
		APITokenRepo: api,
		MCPTokenRepo: mcp,
	})
	return agentRefusalFixture{s: s, audit: af, runID: runID}
}

// assertAuditExportRefusal asserts the 403 audit_export_requires_human
// envelope: the code, details.subject naming the caller, a message and
// remedy naming a human token and GET /v0/audit, and no chain bytes.
func assertAuditExportRefusal(t *testing.T, rec *httptest.ResponseRecorder, wantSubject string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 audit_export_requires_human; body %s", rec.Code, body)
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode refusal: %v; body %s", err, body)
	}
	if env.Error.Code != "audit_export_requires_human" {
		t.Errorf("error.code = %q, want exactly audit_export_requires_human; body %s", env.Error.Code, body)
	}
	if got, _ := env.Error.Details["subject"].(string); got != wantSubject {
		t.Errorf("details.subject = %q, want %q", got, wantSubject)
	}
	remedy, _ := env.Error.Details["remedy"].(string)
	for _, text := range []string{env.Error.Message, remedy} {
		for _, want := range []string{"human token", "GET /v0/audit"} {
			if !strings.Contains(text, want) {
				t.Errorf("refusal text %q does not name %q", text, want)
			}
		}
	}
	for _, cat := range captainRequestProbeCategories {
		if strings.Contains(body, captainRequestProbe(cat)) {
			t.Errorf("refusal body leaks %s", captainRequestProbe(cat))
		}
	}
	for _, key := range []string{`"runs"`, "audit_entries"} {
		if strings.Contains(body, key) {
			t.Errorf("refusal body carries export key %s: %s", key, body)
		}
	}
}

// TestExportSurfaces_AgentBearerRefused crosses bearerAuth, the mux, both
// export handlers and the JSON error wire: an operator-agent token HOLDING
// read:audit-export and a run-bound fhm_ token with and without the scope are
// all refused 403 audit_export_requires_human on both export paths. The
// bare run-bound arm gets the named code, not insufficient_scope, which pins
// that the refusal precedes the scope check.
func TestExportSurfaces_AgentBearerRefused(t *testing.T) {
	f := newAgentRefusalFixture(t)
	runSubject := "mcp:run:" + f.runID.String()
	callers := []struct{ name, bearer, subject string }{
		{"operator-agent-scoped", agentExportBearer, agentExportSubject},
		{"run-bound-scoped", runBoundScopedBearer, runSubject},
		{"run-bound-without-scope", runBoundBareBearer, runSubject},
	}
	for _, c := range callers {
		for _, sf := range exportAuthSurfaces[:2] {
			t.Run(c.name+"/"+sf.name, func(t *testing.T) {
				rec := exportAuthGET(f.s, sf.path, c.bearer)
				assertAuditExportRefusal(t, rec, c.subject)
			})
		}
	}
}

// TestAuditExport_AgentSubjectsRefusedBeforeAnyRead covers every
// isAgentSubject family at the handler layer (the watch-seat and
// host-dispatcher route fences refuse those identities before any handler on
// the real mux, so this layer is the one that reaches the guard for them).
// Each identity HOLDS read:audit-export; the counting decorator proves the
// refusal lands before any audit-repository read.
func TestAuditExport_AgentSubjectsRefusedBeforeAnyRead(t *testing.T) {
	host, err := hostdispatcher.SubjectFor("host-a")
	if err != nil {
		t.Fatalf("host dispatcher subject: %v", err)
	}
	subjects := []struct{ name, subject string }{
		{"operator-agent", agentExportSubject},
		{"run-bound", "mcp:run:" + uuid.NewString()},
		{"first-officer-seat", firstofficer.SubjectPrefix + "run/" + uuid.NewString()},
		{"host-dispatcher", host},
		{"watch-seat", watchseat.SubjectPrefix + "acme/app"},
	}
	for _, sub := range subjects {
		f := newAgentRefusalFixture(t)
		handlers := []struct {
			name string
			path string
			h    http.HandlerFunc
		}{
			{"json", "/v0/audit/export", f.s.handleAuditExport},
			{"csv", "/v0/audit/export.csv", f.s.handleAuditExportCSV},
		}
		for _, hh := range handlers {
			t.Run(sub.name+"/"+hh.name, func(t *testing.T) {
				before := f.audit.reads
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, hh.path, nil)
				id := Identity{Subject: sub.subject, TokenID: "tok-agent", Scopes: []string{"read:audit-export"}}
				req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
				hh.h(rec, req)
				assertAuditExportRefusal(t, rec, sub.subject)
				if got := f.audit.reads - before; got != 0 {
					t.Errorf("audit repository read %d time(s) before the refusal; want 0", got)
				}
			})
		}
	}
}

// TestExportSurfaces_HumanBearerCompleteChain pins that the refusal keeps
// the human path whole: a human bearer through the full middleware and a
// cookie session at the handler layer each get 200, the JSON passes the
// verifier-mirror strict decode and chain walk with all six global entries
// and every probe byte-identical (raw, not enveloped), and the CSV carries
// all five captain_request_* rows.
func TestExportSurfaces_HumanBearerCompleteChain(t *testing.T) {
	f := newAgentRefusalFixture(t)
	want := captainRequestGlobalChain(t)

	assertJSON := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		ex := strictDecodeAndVerify(t, rec.Body.Bytes())
		global := ex.Runs[exportGlobalChainKey].AuditEntries
		if len(global) != len(want) {
			t.Fatalf("global partition holds %d entries, want %d (no row withheld)", len(global), len(want))
		}
		for i, e := range global {
			if e.Category != want[i].Category || string(e.Payload) != string(want[i].Payload) {
				t.Errorf("global entry %d = %s %s, want %s %s (raw, byte-identical)",
					i, e.Category, e.Payload, want[i].Category, want[i].Payload)
			}
		}
		for _, cat := range captainRequestProbeCategories {
			if !strings.Contains(rec.Body.String(), captainRequestProbe(cat)) {
				t.Errorf("export missing %s", captainRequestProbe(cat))
			}
		}
	}
	assertCSV := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		_, rows := parseCSV(t, rec.Body.Bytes())
		body := rec.Body.String()
		for _, cat := range captainRequestProbeCategories {
			found := false
			for _, row := range rows {
				for _, cell := range row {
					if cell == cat {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("CSV has no %s row", cat)
			}
			if !strings.Contains(body, captainRequestProbe(cat)) {
				t.Errorf("CSV missing %s", captainRequestProbe(cat))
			}
		}
	}
	session := Identity{Subject: "github:op", UserID: "user-1", SessionID: "sess-1"}
	sessionGET := func(h http.HandlerFunc, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, session))
		h(rec, req)
		return rec
	}

	t.Run("json", func(t *testing.T) {
		assertJSON(t, exportAuthGET(f.s, "/v0/audit/export", humanExportBearer))
	})
	t.Run("csv", func(t *testing.T) {
		assertCSV(t, exportAuthGET(f.s, "/v0/audit/export.csv", humanExportBearer))
	})
	t.Run("cookie-session-json", func(t *testing.T) {
		assertJSON(t, sessionGET(f.s.handleAuditExport, "/v0/audit/export"))
	})
	t.Run("cookie-session-csv", func(t *testing.T) {
		assertCSV(t, sessionGET(f.s.handleAuditExportCSV, "/v0/audit/export.csv"))
	})
}

// TestExportSurfaces_AgentRefusalLeavesReportsOpen pins the scope boundary
// of #6009: the agent-changes reports read selected approval, PR and
// acceptance fields, never captain_request text, so an operator-agent bearer
// holding read:audit-export passes their gate (503 on an unconfigured
// server), not the export refusal.
func TestExportSurfaces_AgentRefusalLeavesReportsOpen(t *testing.T) {
	repo := &stubAPITokenRepo{tok: &apitoken.Token{ID: uuid.New(), Subject: agentExportSubject,
		Scopes: []string{"read:audit-export"}, PlainText: agentExportBearer}}
	s := New(Config{APITokenRepo: repo})
	for _, sf := range exportAuthSurfaces[2:] {
		t.Run(sf.name, func(t *testing.T) {
			rec := exportAuthGET(s, sf.path, agentExportBearer)
			if rec.Code != http.StatusServiceUnavailable || !bodyHasCode(rec, "audit_export_unconfigured") {
				t.Fatalf("status = %d, want 503 audit_export_unconfigured (report not refused); body %s",
					rec.Code, rec.Body.String())
			}
		})
	}
}

// TestOpenAPI_AuditExportAgentRefusalDocumented pins the contract docs: both
// export operations name audit_export_requires_human, and so does v0.md.
func TestOpenAPI_AuditExportAgentRefusalDocumented(t *testing.T) {
	doc, _ := escapeOpenAPIDoc(t)
	for path, opID := range map[string]string{
		"/v0/audit/export":     "exportAudit",
		"/v0/audit/export.csv": "exportAuditCSV",
	} {
		op := escapeMapAt(t, doc, "paths", path, "get")
		if op["operationId"] != opID {
			t.Errorf("docs/api/v0.openapi.yaml: %s operationId = %v, want %s", path, op["operationId"], opID)
		}
		raw, err := yaml.Marshal(op)
		if err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		if !strings.Contains(string(raw), errCodeAuditExportRequiresHuman) {
			t.Errorf("docs/api/v0.openapi.yaml: %s (%s) does not name %s", path, opID, errCodeAuditExportRequiresHuman)
		}
	}
	md, err := os.ReadFile("../../../docs/api/v0.md")
	if err != nil {
		t.Fatalf("read docs/api/v0.md: %v", err)
	}
	if !strings.Contains(string(md), errCodeAuditExportRequiresHuman) {
		t.Errorf("docs/api/v0.md does not name %s", errCodeAuditExportRequiresHuman)
	}
}
