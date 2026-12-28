package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/githuboidc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// signRunBody returns the X-Fishhawk-Signature value for body.
func signRunBody(key ed25519.PrivateKey, body []byte) string {
	return hex.EncodeToString(ed25519.Sign(key, signing.ComputeMessage(body)))
}

// requestKeyFrom posts a signing-key request from remoteAddr with headers. A
// "Host" entry replaces the default local Host.
func requestKeyFrom(t *testing.T, s *Server, runID uuid.UUID, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/signing-key", nil)
	req.RemoteAddr, req.Host = remoteAddr, "localhost:8080"
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

// publicKeyFingerprint returns the public_key_sha256 of a base64 public key.
func publicKeyFingerprint(t *testing.T, encoded string) string {
	t.Helper()
	public, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:])
}

// signingKeyRows returns the payloads of the signing_key_issued rows.
func signingKeyRows(t *testing.T, au *auditFake) []map[string]any {
	t.Helper()
	au.mu.Lock()
	defer au.mu.Unlock()
	var rows []map[string]any
	for _, p := range au.appended {
		if p.Category != CategorySigningKeyIssued {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(p.Payload, &row); err != nil {
			t.Fatalf("decode audit payload: %v", err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestIssueSigningKey_NoVerifier_AdmitsOnlyDirectLocalPeers(t *testing.T) {
	const local = "127.0.0.1:5000"
	cases := []struct {
		name, remoteAddr string
		headers          map[string]string
		want             int
	}{
		{"ipv4 loopback", local, nil, http.StatusCreated},
		{"ipv4 loopback range", "127.8.9.10:5000", nil, http.StatusCreated},
		{"ipv6 loopback", "[::1]:5000", nil, http.StatusCreated},
		{"ipv4-mapped loopback", "[::ffff:127.0.0.1]:5000", nil, http.StatusCreated},
		{"ipv4-mapped remote", "[::ffff:192.0.2.1]:5000", nil, http.StatusForbidden},
		{"remote", "192.0.2.1:5000", nil, http.StatusForbidden},
		{"private network", "10.0.0.7:5000", nil, http.StatusForbidden},
		{"container bridge", "172.17.0.2:5000", nil, http.StatusForbidden},
		{"unspecified", "0.0.0.0:5000", nil, http.StatusForbidden},
		{"empty address", "", nil, http.StatusForbidden},
		{"no port", "127.0.0.1", nil, http.StatusForbidden},
		{"not an address", "localhost:5000", nil, http.StatusForbidden},
		{"unix socket", "@", nil, http.StatusForbidden},
		{"remote claiming loopback", "192.0.2.1:5000", map[string]string{"X-Forwarded-For": "127.0.0.1"}, http.StatusForbidden},
		{"proxied: Forwarded", local, map[string]string{"Forwarded": "for=192.0.2.1"}, http.StatusForbidden},
		{"proxied: Via", local, map[string]string{"Via": "1.1 proxy"}, http.StatusForbidden},
		{"proxied: X-Forwarded-For", local, map[string]string{"X-Forwarded-For": "192.0.2.1"}, http.StatusForbidden},
		{"proxied: X-Forwarded-For loopback", local, map[string]string{"X-Forwarded-For": "127.0.0.1"}, http.StatusForbidden},
		{"proxied: empty X-Forwarded-For", local, map[string]string{"X-Forwarded-For": ""}, http.StatusForbidden},
		{"proxied: X-Forwarded-Host", local, map[string]string{"X-Forwarded-Host": "example.com"}, http.StatusForbidden},
		{"proxied: X-Forwarded-Proto", local, map[string]string{"X-Forwarded-Proto": "https"}, http.StatusForbidden},
		{"proxied: X-Forwarded-Port", local, map[string]string{"X-Forwarded-Port": "443"}, http.StatusForbidden},
		{"proxied: X-Forwarded-Server", local, map[string]string{"X-Forwarded-Server": "proxy"}, http.StatusForbidden},
		{"proxied: X-Real-IP", local, map[string]string{"X-Real-IP": "192.0.2.1"}, http.StatusForbidden},
		// The headers the scripts/dev TLS front end (Caddy v2.11.9) sends.
		{"proxied: caddy", local, map[string]string{
			"Via": "1.1 Caddy", "X-Forwarded-For": "127.0.0.1",
			"X-Forwarded-Host": "localhost:8443", "X-Forwarded-Proto": "https",
		}, http.StatusForbidden},
		{"proxied: other X-Forwarded header", local, map[string]string{"X-Forwarded-Prefix": "/api"}, http.StatusForbidden},
		{"host: ipv4 loopback", local, map[string]string{"Host": "127.0.0.1:8080"}, http.StatusCreated},
		{"host: ipv6 loopback", local, map[string]string{"Host": "[::1]:8080"}, http.StatusCreated},
		{"host: no port", local, map[string]string{"Host": "localhost"}, http.StatusCreated},
		{"host: ipv6 without port", local, map[string]string{"Host": "[::1]"}, http.StatusCreated},
		{"host: rebound name", local, map[string]string{"Host": "attacker.example:8080"}, http.StatusForbidden},
		{"host: localhost prefix", local, map[string]string{"Host": "localhost.attacker.example:8080"}, http.StatusForbidden},
		{"host: container name", local, map[string]string{"Host": "host.docker.internal:8080"}, http.StatusForbidden},
		{"host: empty", local, map[string]string{"Host": ""}, http.StatusForbidden},
		{"browser: Origin", local, map[string]string{"Origin": "http://localhost:8080"}, http.StatusForbidden},
		{"browser: null Origin", local, map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"browser: Sec-Fetch-Site", local, map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusForbidden},
		{"remote with a bearer", "192.0.2.1:5000", map[string]string{"Authorization": "Bearer anything"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, au, runID := newFakeSigningRepo(), newAuditFake(), uuid.New()
			s := New(Config{Addr: "127.0.0.1:0", SigningRepo: repo, AuditRepo: au, RunRepo: &anyRunRepo{}})
			w := requestKeyFrom(t, s, runID, tc.remoteAddr, tc.headers)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.want, w.Body.String())
			}
			_, issued := repo.keys[runID]
			rows := signingKeyRows(t, au)
			if tc.want == http.StatusCreated {
				if !issued || len(rows) != 1 {
					t.Fatalf("issued = %v, audit rows = %d, want a key and 1 row", issued, len(rows))
				}
				return
			}
			if !strings.Contains(w.Body.String(), `"signing_key_local_only"`) {
				t.Errorf("body = %s, want signing_key_local_only", w.Body.String())
			}
			if issued || len(rows) != 0 {
				t.Errorf("refused request: issued = %v, audit rows = %d, want neither", issued, len(rows))
			}
		})
	}
}

// With a verifier the caller is identified, so its address does not matter.
func TestIssueSigningKey_Verifier_AdmitsRemoteAndRecordsOIDC(t *testing.T) {
	runID, au := uuid.New(), newAuditFake()
	verifier := &stubOIDCVerifier{claims: &githuboidc.Claims{
		Subject: "repo:x/y:ref:refs/heads/main", Repository: "x/y", Workflow: "w",
		EventName: "issues", Ref: "refs/heads/main", RunID: "77",
	}}
	s := New(Config{
		Addr: "127.0.0.1:0", SigningRepo: newFakeSigningRepo(), AuditRepo: au,
		RunRepo:      &fakeOIDCRunRepo{runRow: &run.Run{ID: runID, Repo: "x/y", WorkflowID: "w"}},
		OIDCVerifier: verifier, OIDCAudience: "https://fishhawk.example.com",
	})
	w := requestKeyFrom(t, s, runID, "192.0.2.1:5000", map[string]string{
		"Authorization": "Bearer jwt", "X-Forwarded-For": "192.0.2.9",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if verifier.callCount != 1 {
		t.Errorf("Verify calls = %d, want 1", verifier.callCount)
	}
	rows := signingKeyRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	for field, want := range map[string]string{
		"auth_method": "oidc", "remote_addr": "192.0.2.1:5000",
		"caller_kind": "github_oidc", "caller_subject": "repo:x/y:ref:refs/heads/main",
		"oidc_repository": "x/y", "oidc_workflow": "w", "oidc_event_name": "issues",
		"oidc_ref": "refs/heads/main", "oidc_run_id": "77",
	} {
		if rows[0][field] != want {
			t.Errorf("%s = %v, want %q", field, rows[0][field], want)
		}
	}

	// A local peer gets no exemption when a verifier is configured.
	if w := requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("local request without a token: status = %d, want 401", w.Code)
	}
	if n := len(signingKeyRows(t, au)); n != 1 {
		t.Errorf("audit rows after the refusal = %d, want 1", n)
	}
}

func TestIssueSigningKey_AuditRow(t *testing.T) {
	runID, au := uuid.New(), newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: newFakeSigningRepo(), AuditRepo: au, RunRepo: &anyRunRepo{}})
	w := requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	var key signingKeyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &key); err != nil {
		t.Fatal(err)
	}
	private, err := base64.StdEncoding.DecodeString(key.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	rows := signingKeyRows(t, au)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	for field, want := range map[string]string{
		"run_id":            runID.String(),
		"auth_method":       "local_unverified",
		"caller_kind":       identity.CredentialUnknown,
		"caller_subject":    "anonymous",
		"remote_addr":       "127.0.0.1:5000",
		"public_key_sha256": publicKeyFingerprint(t, key.PublicKey),
	} {
		if rows[0][field] != want {
			t.Errorf("%s = %v, want %q", field, rows[0][field], want)
		}
	}
	raw := au.appended[0].Payload
	for name, secret := range map[string]string{
		"base64 key": key.PrivateKey, "hex key": hex.EncodeToString(private), "hex seed": hex.EncodeToString(private[:32]),
	} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("the audit row carries the private key (%s)", name)
		}
	}
}

// The shared check refuses rather than passes when nothing can be verified.
func TestVerifyOIDC_NoVerifier_Refuses(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer anything")
	w := httptest.NewRecorder()
	if _, ok := s.verifyOIDC(w, req, uuid.New()); ok || w.Code != http.StatusUnauthorized {
		t.Errorf("ok = %v, status = %d, want refusal with 401", ok, w.Code)
	}
}

func TestIssueSigningKey_AuditFailureWithholdsKey(t *testing.T) {
	au := newAuditFake()
	au.appendErr = errors.New("chain unavailable")
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: newFakeSigningRepo(), AuditRepo: au, RunRepo: &anyRunRepo{}})
	w := requestKeyFrom(t, s, uuid.New(), "127.0.0.1:5000", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "private_key") {
		t.Error("the refused response carries the key")
	}
}

func TestIssueSigningKey_MissingRepo_503(t *testing.T) {
	for name, cfg := range map[string]Config{
		"audit": {RunRepo: &anyRunRepo{}},
		"run":   {AuditRepo: newAuditFake()},
	} {
		t.Run(name, func(t *testing.T) {
			repo, runID := newFakeSigningRepo(), uuid.New()
			cfg.Addr, cfg.SigningRepo = "127.0.0.1:0", repo
			w := requestKeyFrom(t, New(cfg), runID, "127.0.0.1:5000", nil)
			if _, issued := repo.keys[runID]; issued || w.Code != http.StatusServiceUnavailable {
				t.Errorf("status = %d, issued = %v, want 503 and no key", w.Code, issued)
			}
		})
	}
}

// flakyRunRepo fails its first lookup, the one the route wrapper makes, and
// then answers with a run that belongs to an account.
type flakyRunRepo struct {
	fakeOIDCRunRepo
	calls int
}

func (f *flakyRunRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	f.calls++
	if f.calls == 1 {
		return nil, errors.New("lookup failed")
	}
	return &run.Run{ID: id, AccountID: "acct-1"}, nil
}

func TestIssueSigningKey_RunLookupDecides(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs run.Repository
		want int
		code string
	}{
		{"lookup failure", &fakeOIDCRunRepo{getErr: errors.New("lookup failed")}, http.StatusServiceUnavailable, "service_unavailable"},
		{"unknown run", &fakeOIDCRunRepo{}, http.StatusNotFound, "run_not_found"},
		{"wrapper lookup failed, run owned", &flakyRunRepo{}, http.StatusForbidden, "account_forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, au, runID := newFakeSigningRepo(), newAuditFake(), uuid.New()
			s := New(Config{Addr: "127.0.0.1:0", SigningRepo: repo, AuditRepo: au, RunRepo: tc.runs})
			w := requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil)
			if w.Code != tc.want || !strings.Contains(w.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("status = %d, want %d %s:\n%s", w.Code, tc.want, tc.code, w.Body.String())
			}
			if _, issued := repo.keys[runID]; issued || len(signingKeyRows(t, au)) != 0 {
				t.Error("a refused request left a key or an audit row")
			}
		})
	}
}

// Without a verifier a bearer proves nothing: it must neither mint a token
// nor displace the run-key signature.
func TestIssueInstallationToken_NoVerifier_IgnoresBearer(t *testing.T) {
	for _, bearer := range []string{"anything", "a.b.c", "fhk_unknown"} {
		t.Run(bearer, func(t *testing.T) {
			runID, stageID := uuid.New(), uuid.New()
			s, _, au, _, tp := newInstTokenServer(t, runID, stageID, ptrInt64(1))
			w := issueTokenOIDCRequest(t, s, runID, stageID, bearer)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401:\n%s", w.Code, w.Body.String())
			}
			if tp.calls != 0 || len(au.appended) != 0 {
				t.Errorf("token calls = %d, audit rows = %d, want none", tp.calls, len(au.appended))
			}
		})
	}

	send := func(t *testing.T, sign bool) (*httptest.ResponseRecorder, *auditFake) {
		runID, stageID := uuid.New(), uuid.New()
		s, sf, au, _, _ := newInstTokenServer(t, runID, stageID, ptrInt64(1))
		priv, _ := sf.issue(t, runID)
		body := []byte(`{}`)
		sig := strings.Repeat("00", 64)
		if sign {
			sig = signRunBody(priv, body)
		}
		req := httptest.NewRequest(http.MethodPost,
			"/v0/runs/"+runID.String()+"/installation-token?stage_id="+stageID.String(), bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer anything")
		req.Header.Set("X-Fishhawk-Signature", sig)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w, au
	}
	t.Run("valid signature still works", func(t *testing.T) {
		w, au := send(t, true)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		if len(au.appended) != 1 || !strings.Contains(string(au.appended[0].Payload), `"ed25519"`) {
			t.Errorf("audit rows = %v, want one ed25519 row", au.appended)
		}
	})
	t.Run("invalid signature is refused", func(t *testing.T) {
		if w, _ := send(t, false); w.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", w.Code)
		}
	})
}

// The dual-auth ship routes take their bearer from the resolved identity, so
// a bearer no store recognises is the anonymous caller.
func TestShipRoutes_UnknownBearer_401(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	pr, _, _, _, _ := newPRServer(t, runID, stageID)
	deployment, _, _, _, _ := newDeploymentServer(t, runID, stageID)
	acceptance, _, _, _, _ := newAcceptanceServer(t, runID, stageID)
	for _, tc := range []struct {
		route string
		s     *Server
		body  []byte
	}{
		{"pull-request", pr, validPRBytes(t)},
		{"deployment", deployment, validDeploymentBytes(t)},
		{"acceptance", acceptance, validAcceptanceBytes(t)},
	} {
		t.Run(tc.route, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost,
				"/v0/runs/"+runID.String()+"/"+tc.route+"?stage_id="+stageID.String(), bytes.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer anything")
			w := httptest.NewRecorder()
			tc.s.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "signature_or_bearer_required") {
				t.Errorf("status = %d, want 401 signature_or_bearer_required:\n%s", w.Code, w.Body.String())
			}
		})
	}
}

// lastReadFailsRepo answers the wrapper's and the handler's run lookups and
// fails any later one, so a key can only take its TTL from the authorized row.
type lastReadFailsRepo struct {
	fakeOIDCRunRepo
	calls int
}

func (f *lastReadFailsRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	f.calls++
	if f.calls > 2 {
		return nil, errors.New("lookup failed")
	}
	return f.fakeOIDCRunRepo.GetRun(ctx, id)
}

func TestIssueSigningKey_TTLNeverSilentlyShortened(t *testing.T) {
	runID := uuid.New()
	base := fakeOIDCRunRepo{
		runRow: &run.Run{ID: runID, WorkflowID: "feature_change", WorkflowSpec: signingTTLSpec60m},
		stages: []*run.Stage{{ID: uuid.New(), RunID: runID, Type: run.StageTypePlan, State: run.StageStateRunning}},
	}
	issue := func(runs run.Repository) (*httptest.ResponseRecorder, *fakeSigningRepo) {
		repo := newFakeSigningRepo()
		s := New(Config{Addr: "127.0.0.1:0", SigningRepo: repo, AuditRepo: newAuditFake(), RunRepo: runs})
		return requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil), repo
	}

	w, _ := issue(&lastReadFailsRepo{fakeOIDCRunRepo: base})
	var key signingKeyResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &key) != nil {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if ttl := key.ExpiresAt.Sub(key.IssuedAt); ttl != 65*time.Minute {
		t.Errorf("TTL = %v, want 65m", ttl)
	}

	failing := base
	failing.stagesErr = errors.New("lookup failed")
	w, repo := issue(&failing)
	if _, issued := repo.keys[runID]; issued || w.Code != http.StatusServiceUnavailable {
		t.Errorf("stage lookup failure: status = %d, issued = %v, want 503 and no key", w.Code, issued)
	}
}

// checkCauseLoggedOnly checks that the operator's log names the cause of a 503
// and the response does not.
func checkCauseLoggedOnly(t *testing.T, log, body string) {
	t.Helper()
	if !strings.Contains(log, "cause-canary") || strings.Contains(body, "cause-canary") {
		t.Errorf("cause must be logged and not returned:\nlog: %s\nbody: %s", log, body)
	}
}

func TestIssueSigningKey_LookupFailureCause(t *testing.T) {
	runID := uuid.New()
	for name, runs := range map[string]*fakeOIDCRunRepo{
		"run": {getErr: errors.New("cause-canary")},
		"stages": {runRow: &run.Run{ID: runID, WorkflowID: "feature_change", WorkflowSpec: signingTTLSpec60m},
			stagesErr: errors.New("cause-canary")},
	} {
		t.Run(name, func(t *testing.T) {
			var logBuf bytes.Buffer
			s := New(Config{Addr: "127.0.0.1:0", SigningRepo: newFakeSigningRepo(), AuditRepo: newAuditFake(),
				RunRepo: runs, Logger: slog.New(slog.NewJSONHandler(&logBuf, nil))})
			w := requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil)
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", w.Code)
			}
			checkCauseLoggedOnly(t, logBuf.String(), w.Body.String())
		})
	}
}

func TestVerifyOIDC_RunLookupFailure_503(t *testing.T) {
	var logBuf bytes.Buffer
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: &fakeOIDCRunRepo{getErr: errors.New("cause-canary")},
		Logger:       slog.New(slog.NewJSONHandler(&logBuf, nil)),
		OIDCVerifier: &stubOIDCVerifier{}, OIDCAudience: "https://fishhawk.example.com",
	})
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer x")
	w := httptest.NewRecorder()
	if _, ok := s.verifyOIDC(w, req, uuid.New()); ok || w.Code != http.StatusServiceUnavailable {
		t.Errorf("ok = %v, status = %d, want refusal with 503", ok, w.Code)
	}
	checkCauseLoggedOnly(t, logBuf.String(), w.Body.String())
}

// The row names the caller and its address: no run-bound subject reads it,
// whatever its scopes, and an operator holding read:audit does. The caller
// without read:audit is covered by
// TestAuditReads_WithoutReadAuditScopeWithholdCrossRunAndRefuseChain.
func TestSigningKeyIssuedAudit_WithheldFromRunBound(t *testing.T) {
	f := newRunBoundWithholdFixture(t, CategorySigningKeyIssued)
	reads := map[string]func(string, Identity) *httptest.ResponseRecorder{
		"run": func(q string, id Identity) *httptest.ResponseRecorder {
			return f.listRunAudit(strings.Replace(q, "&", "?", 1), id)
		},
		"global": f.listGlobalAudit,
	}
	for name, read := range reads {
		for _, subject := range scopeOverlapWithholdSubjects(f.runB) {
			id := Identity{Subject: subject, TokenID: "tok-run", Scopes: []string{"mcp:read", scopeGateViewRead}}
			for _, query := range []string{"", "&category=" + CategorySigningKeyIssued} {
				w := read(query, id)
				if countAuditItemsInCategory(readAuditItems(t, w), CategorySigningKeyIssued) != 0 ||
					strings.Contains(w.Body.String(), scopeOverlapWithholdMarker) {
					t.Errorf("%s read %q by %s shows the row", name, query, subject)
				}
			}
		}
		op := Identity{Subject: "github:op", TokenID: "tok-op", Scopes: []string{scopeGateViewRead}}
		if n := countAuditItemsInCategory(readAuditItems(t, read("", op)), CategorySigningKeyIssued); n != 1 {
			t.Errorf("%s read by an operator: %d rows, want 1", name, n)
		}
	}
}

// Every key has its own row, rotated keys included: the runner asks for a
// further key before its terminal uploads.
func TestIssueSigningKey_OneAuditRowPerKey(t *testing.T) {
	runID, au := uuid.New(), newAuditFake()
	s := New(Config{Addr: "127.0.0.1:0", SigningRepo: newFakeSigningRepo(), AuditRepo: au, RunRepo: &anyRunRepo{}})
	var want []string
	for range 2 {
		w := requestKeyFrom(t, s, runID, "127.0.0.1:5000", nil)
		var key signingKeyResponse
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &key) != nil {
			t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
		}
		want = append(want, publicKeyFingerprint(t, key.PublicKey))
	}
	rows := signingKeyRows(t, au)
	if len(rows) != 2 || want[0] == want[1] {
		t.Fatalf("audit rows = %d, fingerprints = %v, want 2 rows and 2 keys", len(rows), want)
	}
	for i, row := range rows {
		if row["public_key_sha256"] != want[i] {
			t.Errorf("row %d public_key_sha256 = %v, want %s", i, row["public_key_sha256"], want[i])
		}
	}
}
