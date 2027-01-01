package upload

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/runner/internal/reachability"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
)

// pkgSrcDir is this package's SOURCE directory, captured once at package
// initialization (#4179): `go test` runs the test binary from within the
// package's source directory (go help testflag), and package-level variables
// initialize before any test runs, so this holds even if a test later changes
// the process cwd. Fixtures anchor here, never on runtime.Caller, whose file
// name is module-relative under -trimpath and so misses every fixture.
var pkgSrcDir = mustGetwd()

// mustGetwd returns os.Getwd() and panics on an error, so an unresolvable
// package dir fails the test binary closed at init.
func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("pkgSrcDir: os.Getwd: %v", err))
	}
	return dir
}

// fakeBackend builds a httptest.Server with handlers that mimic the
// production endpoints' shape. Tests can drive each handler's
// behavior via fields on fakeBackend.
type fakeBackend struct {
	mu sync.Mutex

	// signing-key handler config
	issueStatus   int
	issueResponse signingKeyResponse
	issueErrCount int // forces N consecutive 500s before success

	// trace handler config
	shipStatus    int
	shipBody      string // optional response body override
	shipErrCount  int    // N consecutive 500s before success
	receivedBody  []byte
	receivedSig   string
	receivedQuery string
	calls         int

	// prompt handler config
	promptStatus       int
	promptBody         string // canned response body; if empty, default JSON is built
	promptErrCount     int
	promptReceivedSig  string
	promptReceivedPath string
	promptCalls        int
}

func newFakeBackend(t *testing.T) (*fakeBackend, *httptest.Server) {
	t.Helper()
	fb := &fakeBackend{
		issueStatus:  http.StatusCreated,
		shipStatus:   http.StatusAccepted,
		promptStatus: http.StatusOK,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/signing-key", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		if fb.issueErrCount > 0 {
			fb.issueErrCount--
			fb.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := fb.issueStatus
		resp := fb.issueResponse
		if resp.RunID == "" {
			resp.RunID = r.PathValue("run_id")
		}
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if s == http.StatusCreated {
			_ = json.NewEncoder(w).Encode(resp)
		}
	})
	mux.HandleFunc("POST /v0/runs/{run_id}/trace", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.calls++
		if fb.shipErrCount > 0 {
			fb.shipErrCount--
			fb.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := fb.shipStatus
		body := fb.shipBody
		fb.mu.Unlock()

		// Capture the request for assertions.
		raw, _ := io.ReadAll(r.Body)
		fb.mu.Lock()
		fb.receivedBody = raw
		fb.receivedSig = r.Header.Get("X-Fishhawk-Signature")
		fb.receivedQuery = r.URL.RawQuery
		fb.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if s == http.StatusAccepted && body == "" {
			_ = json.NewEncoder(w).Encode(ShipResult{
				RunID:       r.PathValue("run_id"),
				StageID:     r.URL.Query().Get("stage_id"),
				Variant:     r.URL.Query().Get("variant"),
				ContentHash: hex.EncodeToString(func() []byte { d := sha256.Sum256(raw); return d[:] }()),
			})
		} else if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	mux.HandleFunc("GET /v0/stages/{stage_id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.promptCalls++
		if fb.promptErrCount > 0 {
			fb.promptErrCount--
			fb.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := fb.promptStatus
		body := fb.promptBody
		fb.promptReceivedSig = r.Header.Get("X-Fishhawk-Signature")
		fb.promptReceivedPath = r.URL.Path
		fb.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if s == http.StatusOK && body == "" {
			stageID := r.PathValue("stage_id")
			_ = json.NewEncoder(w).Encode(FetchedPrompt{
				StageID:    stageID,
				StageType:  "implement",
				Prompt:     "test prompt body",
				PromptHash: hex.EncodeToString(func() []byte { d := sha256.Sum256([]byte("test prompt body")); return d[:] }()),
			})
		} else if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fb, srv
}

// quickClient returns a Client that retries fast so tests don't
// pay backoff time. The production defaults are unchanged.
func quickClient(srv *httptest.Server) *Client {
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond
	// The TERMINAL-egress budget (#2897) is a SEPARATE knob from MaxRetries /
	// Backoff, so shrink it to the same shape here: every pre-existing test in
	// this file keeps the attempt counts and the millisecond sleeps it was
	// written against, and the tests that care about the terminal budget set
	// their own values explicitly.
	c.TerminalMaxRetries = 3
	c.TerminalBackoff = time.Millisecond
	c.TerminalBackoffCap = time.Millisecond
	return c
}

// makeKey generates a fresh keypair and pre-loads it into the fake
// backend's issue response so IssueKey returns a usable pair.
func makeKey(t *testing.T, fb *fakeBackend) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	fb.issueResponse = signingKeyResponse{
		PublicKey:  base64.StdEncoding.EncodeToString(pub),
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
		IssuedAt:   now,
		ExpiresAt:  now.Add(30 * time.Minute),
	}
	return priv, pub
}

func TestIssueKey_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	_, pub := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.IssueKey(context.Background(), "run-abc", 0)
	if err != nil {
		t.Fatalf("IssueKey: %v", err)
	}
	if got.RunID != "run-abc" {
		t.Errorf("RunID = %q", got.RunID)
	}
	if !bytes.Equal(got.PublicKey, pub) {
		t.Error("PublicKey did not round-trip")
	}
	if len(got.PrivateKey) != ed25519.PrivateKeySize {
		t.Errorf("PrivateKey len = %d", len(got.PrivateKey))
	}
	// Signing with the returned private should verify under the
	// returned public — round-trip the bytes through a sign / verify.
	msg := []byte("hello fishhawk")
	sig := ed25519.Sign(got.PrivateKey, msg)
	if !ed25519.Verify(got.PublicKey, msg, sig) {
		t.Error("returned (priv, pub) pair did not round-trip a signature")
	}
}

func TestIssueKey_AlreadyIssued(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.issueStatus = http.StatusConflict
	c := quickClient(srv)
	_, err := c.IssueKey(context.Background(), "run-x", 0)
	if !errors.Is(err, ErrAlreadyIssued) {
		t.Errorf("err = %v, want ErrAlreadyIssued", err)
	}
}

func TestIssueKey_NotFound(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.issueStatus = http.StatusNotFound
	c := quickClient(srv)
	_, err := c.IssueKey(context.Background(), "run-x", 0)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// Only the backend's own code on its own status selects a fixed diagnostic,
// and a diagnostic carries nothing from the response.
func TestIssueKey_FixedDiagnostics(t *testing.T) {
	const canary = "response-canary"
	fixed := []error{ErrSigningKeyLocalOnly, ErrSigningKeyOIDCRequired}
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"local only", http.StatusForbidden, "signing_key_local_only", ErrSigningKeyLocalOnly},
		{"OIDC required", http.StatusUnauthorized, "oidc_missing", ErrSigningKeyOIDCRequired},
		{"other refusal", http.StatusForbidden, "account_forbidden", nil},
		{"local only, other status", http.StatusInternalServerError, "signing_key_local_only", nil},
		{"OIDC required, other status", http.StatusForbidden, "oidc_missing", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, tc.code, canary+strings.Repeat("x", 400))
			}))
			t.Cleanup(srv.Close)
			_, err := quickClient(srv).IssueKey(context.Background(), "run-x", 0)
			if err == nil {
				t.Fatal("err = nil")
			}
			for _, f := range fixed {
				if errors.Is(err, f) != (f == tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			}
			if tc.want != nil && (strings.Contains(err.Error(), canary) || !strings.Contains(err.Error(), "with or without OIDC")) {
				t.Errorf("diagnostic = %q", err)
			}
		})
	}
}

func TestIssueKey_TTLForwarded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	makeKey(t, fb)
	c := quickClient(srv)
	mux := http.NewServeMux()
	got := make(chan int, 1)
	mux.HandleFunc("POST /v0/runs/{run_id}/signing-key", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TTL int `json:"ttl_seconds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body.TTL
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fb.issueResponse)
	})
	customSrv := httptest.NewServer(mux)
	t.Cleanup(customSrv.Close)
	c.BaseURL = customSrv.URL

	if _, err := c.IssueKey(context.Background(), "run-y", 90*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v != 90 {
			t.Errorf("ttl_seconds = %d, want 90", v)
		}
	default:
		t.Fatal("server did not receive request")
	}
}

func TestShipTrace_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	bundle := []byte("gzip-bytes-pretend")
	res, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID:      "11111111-2222-3333-4444-555555555555",
		StageID:    "22222222-3333-4444-5555-666666666666",
		Variant:    "raw",
		Bundle:     bundle,
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipTrace: %v", err)
	}
	if res.Variant != "raw" {
		t.Errorf("Variant = %q", res.Variant)
	}
	// Backend echoed sha256 of body; compare against ours.
	expectHash := sha256.Sum256(bundle)
	if res.ContentHash != hex.EncodeToString(expectHash[:]) {
		t.Errorf("ContentHash = %q, want %x", res.ContentHash, expectHash)
	}
	// Sanity check: the captured signature decodes and verifies.
	sig, err := hex.DecodeString(fb.receivedSig)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	digest := sha256.Sum256(bundle)
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), digest[:], sig) {
		t.Error("captured signature did not verify against priv.Public()")
	}
	// Query string carried stage_id + variant.
	if !strings.Contains(fb.receivedQuery, "stage_id=22222222-3333-4444-5555-666666666666") {
		t.Errorf("query missing stage_id: %s", fb.receivedQuery)
	}
	if !strings.Contains(fb.receivedQuery, "variant=raw") {
		t.Errorf("query missing variant: %s", fb.receivedQuery)
	}
}

// TestShipTrace_DecodesTraceUploadResponseGolden is the runner end of the
// #5535 trace 202 seam: the backend's TestTraceUploadResponse_MatchesWireGolden
// marshals traceUploadResponse to testdata/wire/trace_upload_response.json,
// and ShipTrace must surface its stage_state and stage_failure_kind on
// ShipResult when the backend answers with those exact bytes.
func TestShipTrace_DecodesTraceUploadResponseGolden(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "trace_upload_response.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	fb, srv := newFakeBackend(t)
	fb.shipBody = string(golden)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)
	res, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID:      "8d3f6c2a-41b7-4e59-9a0c-7f15e2b3d904",
		StageID:    "c5e1a9b7-2f48-4d63-8b0e-19a7d4c6f203",
		Variant:    "raw",
		Bundle:     []byte("gzip-bytes-pretend"),
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipTrace: %v", err)
	}
	if res.StageState != "failed" || res.StageFailureKind != "trace_rejected" {
		t.Errorf("StageState/StageFailureKind = %q/%q, want failed/trace_rejected (golden %s)", res.StageState, res.StageFailureKind, golden)
	}
	// The whole golden round-trips through ShipResult: no field is dropped.
	var want, got map[string]any
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatalf("golden is not JSON: %v", err)
	}
	b, _ := json.Marshal(res)
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ShipResult round-trip = %s, want the golden %s", b, golden)
	}
}

// TestShipTrace_OlderBackendOmitsStageState pins the compatibility arm: a
// 202 without the #5535 fields decodes to empty StageState and
// StageFailureKind, which keep the runner's existing behaviour.
func TestShipTrace_OlderBackendOmitsStageState(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)
	res, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "11111111-2222-3333-4444-555555555555", StageID: "22222222-3333-4444-5555-666666666666",
		Variant: "raw", Bundle: []byte("gzip-bytes-pretend"), PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipTrace: %v", err)
	}
	if res.StageState != "" || res.StageFailureKind != "" {
		t.Errorf("StageState/StageFailureKind = %q/%q, want both empty from an older backend", res.StageState, res.StageFailureKind)
	}
}

func TestShipTrace_RetriesOn500(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.shipErrCount = 2 // 500, 500, then 202
	c := quickClient(srv)

	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipTrace: %v", err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.calls != 3 {
		t.Errorf("calls = %d, want 3 (2 fails + 1 success)", fb.calls)
	}
}

func TestShipTrace_ExhaustsRetries(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.shipErrCount = 100 // always 500
	c := quickClient(srv)

	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: priv,
	})
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	// ShipTrace is a TERMINAL-egress call (#2897), so its attempt cap comes
	// from the terminal budget, not from MaxRetries.
	want := c.TerminalMaxRetries + 1
	if fb.calls != want {
		t.Errorf("calls = %d, want %d", fb.calls, want)
	}
}

func TestShipTrace_401StopsImmediately(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.shipStatus = http.StatusUnauthorized
	fb.shipBody = `{"error":{"code":"signature_invalid","message":"no"}}`
	c := quickClient(srv)

	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Errorf("err = %v, want ErrSignatureRejected", err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retries on 401)", fb.calls)
	}
}

func TestShipTrace_404(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.shipStatus = http.StatusNotFound
	c := quickClient(srv)

	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestShipTrace_ContextCancellation(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.shipErrCount = 100
	c := quickClient(srv)
	c.TerminalBackoff = 50 * time.Millisecond
	c.TerminalBackoffCap = 50 * time.Millisecond
	c.TerminalMaxRetries = 5

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already done

	_, err := c.ShipTrace(ctx, ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: priv,
	})
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestShipTrace_RejectsEmptyBundle(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: nil, PrivateKey: make(ed25519.PrivateKey, ed25519.PrivateKeySize),
	})
	if err == nil || !strings.Contains(err.Error(), "empty bundle") {
		t.Errorf("err = %v, want empty bundle", err)
	}
}

func TestShipTrace_RejectsBadKey(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw",
		Bundle: []byte("b"), PrivateKey: ed25519.PrivateKey{0x01},
	})
	if err == nil || !strings.Contains(err.Error(), "private key") {
		t.Errorf("err = %v, want private key length error", err)
	}
}

func TestFetchPrompt_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.StageID != "stage-abc" {
		t.Errorf("StageID = %q", got.StageID)
	}
	if got.StageType != "implement" {
		t.Errorf("StageType = %q", got.StageType)
	}
	if got.Prompt == "" {
		t.Error("Prompt empty")
	}
	if len(got.PromptHash) != 64 {
		t.Errorf("PromptHash len = %d", len(got.PromptHash))
	}

	// Path was stage-bound; signature was sent.
	if fb.promptReceivedPath != "/v0/stages/stage-abc/prompt" {
		t.Errorf("path = %q", fb.promptReceivedPath)
	}
	if fb.promptReceivedSig == "" {
		t.Error("X-Fishhawk-Signature missing")
	}

	// Signature should verify against the canonical message bytes.
	digest := sha256.Sum256([]byte("prompt:stage-abc"))
	sigBytes, decErr := hex.DecodeString(fb.promptReceivedSig)
	if decErr != nil {
		t.Fatal(decErr)
	}
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), digest[:], sigBytes) {
		t.Error("signature does not verify against canonical message")
	}
}

// TestFetchPrompt_DecodesScopeFiles confirms the client decodes the
// backend's scope_files response field into FetchedPrompt.ScopeFiles
// (#581), preserving path + operation order.
func TestFetchPrompt_DecodesScopeFiles(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"scope_files": [
			{"path": "backend/internal/server/prompt.go", "operation": "modify"},
			{"path": "docs/api/v0.md", "operation": "modify"}
		]
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if len(got.ScopeFiles) != 2 {
		t.Fatalf("ScopeFiles len = %d, want 2: %+v", len(got.ScopeFiles), got.ScopeFiles)
	}
	if got.ScopeFiles[0].Path != "backend/internal/server/prompt.go" || got.ScopeFiles[0].Operation != "modify" {
		t.Errorf("ScopeFiles[0] = %+v", got.ScopeFiles[0])
	}
	if got.ScopeFiles[1].Path != "docs/api/v0.md" {
		t.Errorf("ScopeFiles[1] = %+v", got.ScopeFiles[1])
	}
}

// TestFetchPrompt_DecodesSliceIndex confirms the client decodes the backend's
// slice_index response field into FetchedPrompt.SliceIndex (ADR-041 / #1141) —
// the decode half of the cross-module slice_index seam. The runner threads
// FetchedPrompt.SliceIndex into cfg.sliceIndex (fetchPromptToFile) and routes
// the child onto fishhawk/run-<parent>/slice-<n>; that field->branch-name half
// is asserted by TestRun_ImplementStage_DecomposedChild_SliceTwo in the runner
// command package.
func TestFetchPrompt_DecodesSliceIndex(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"decomposed_from_run_id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		"slice_index": 2
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.SliceIndex != 2 {
		t.Errorf("SliceIndex = %d, want 2", got.SliceIndex)
	}
}

// TestFetchPrompt_SliceIndexOmittedWhenAbsent confirms SliceIndex decodes to 0
// when the backend omits the field (standalone run, or a slice-0 child where
// omitempty drops it) — the correct value the runner reads for slice 0.
func TestFetchPrompt_SliceIndexOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.SliceIndex != 0 {
		t.Errorf("SliceIndex = %d, want 0 when absent", got.SliceIndex)
	}
}

// TestFetchPrompt_DecodesCommitAuthor confirms the client decodes the
// backend's commit_author_name/commit_author_email response fields into
// FetchedPrompt so App-backed commits attribute to the App's bot (#722).
func TestFetchPrompt_DecodesCommitAuthor(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"commit_author_name": "fishhawk[bot]",
		"commit_author_email": "41898282+fishhawk[bot]@users.noreply.github.com"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.CommitAuthorName != "fishhawk[bot]" {
		t.Errorf("CommitAuthorName = %q, want fishhawk[bot]", got.CommitAuthorName)
	}
	if got.CommitAuthorEmail != "41898282+fishhawk[bot]@users.noreply.github.com" {
		t.Errorf("CommitAuthorEmail = %q", got.CommitAuthorEmail)
	}
}

// TestFetchPrompt_CommitAuthorOmittedWhenAbsent confirms the commit
// author fields decode to empty when the backend omits them (no
// resolvable App), so the runner falls back to its default bot identity.
func TestFetchPrompt_CommitAuthorOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.CommitAuthorName != "" || got.CommitAuthorEmail != "" {
		t.Errorf("commit author = (%q,%q), want empty when absent",
			got.CommitAuthorName, got.CommitAuthorEmail)
	}
}

// TestFetchPrompt_ScopeFilesOmittedWhenAbsent confirms ScopeFiles
// decodes to nil when the backend omits the field (plan_missing or a
// non-implement stage), so the runner falls back to `git add -A`.
func TestFetchPrompt_ScopeFilesOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ScopeFiles != nil {
		t.Errorf("ScopeFiles = %+v, want nil when absent", got.ScopeFiles)
	}
}

// TestFetchPrompt_DecodesBindingAssertions confirms the client decodes the
// backend's binding_assertions response field (#1171) into
// FetchedPrompt.BindingAssertions, preserving type/path/literal order.
func TestFetchPrompt_DecodesBindingAssertions(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"binding_assertions": [
			{"type": "file_contains", "path": "internal/foo/layout.yaml", "literal": "pad: 3"},
			{"type": "test_asserts", "path": "internal/foo/foo_test.go", "literal": "TestPadWidth"}
		]
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if len(got.BindingAssertions) != 2 {
		t.Fatalf("BindingAssertions len = %d, want 2: %+v", len(got.BindingAssertions), got.BindingAssertions)
	}
	if got.BindingAssertions[0] != (BindingAssertion{Type: "file_contains", Path: "internal/foo/layout.yaml", Literal: "pad: 3"}) {
		t.Errorf("BindingAssertions[0] = %+v", got.BindingAssertions[0])
	}
	if got.BindingAssertions[1] != (BindingAssertion{Type: "test_asserts", Path: "internal/foo/foo_test.go", Literal: "TestPadWidth"}) {
		t.Errorf("BindingAssertions[1] = %+v", got.BindingAssertions[1])
	}
}

// TestFetchPrompt_BindingAssertionsOmittedWhenAbsent confirms BindingAssertions
// decodes to nil when the backend omits the field (no declared assertions, or a
// non-implement stage), so the runner's binding-assertion gate is a no-op —
// byte-identical to behavior before #1171.
func TestFetchPrompt_BindingAssertionsOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.BindingAssertions != nil {
		t.Errorf("BindingAssertions = %+v, want nil when absent", got.BindingAssertions)
	}
}

// TestFetchPrompt_DecodesScopeExemptions confirms the client decodes the
// backend's scope_exemptions response field (#1229) into
// FetchedPrompt.ScopeExemptions, preserving path/reason order.
func TestFetchPrompt_DecodesScopeExemptions(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"scope_exemptions": [
			{"path": "backend/internal/server/recover.go", "reason": "interface unchanged, no edit needed"},
			{"path": "docs/api/v0.md", "reason": "prose already current"}
		]
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if len(got.ScopeExemptions) != 2 {
		t.Fatalf("ScopeExemptions len = %d, want 2: %+v", len(got.ScopeExemptions), got.ScopeExemptions)
	}
	if got.ScopeExemptions[0] != (ScopeExemption{Path: "backend/internal/server/recover.go", Reason: "interface unchanged, no edit needed"}) {
		t.Errorf("ScopeExemptions[0] = %+v", got.ScopeExemptions[0])
	}
	if got.ScopeExemptions[1] != (ScopeExemption{Path: "docs/api/v0.md", Reason: "prose already current"}) {
		t.Errorf("ScopeExemptions[1] = %+v", got.ScopeExemptions[1])
	}
}

// TestFetchPrompt_ScopeExemptionsOmittedWhenAbsent confirms ScopeExemptions
// decodes to nil when the backend omits the field (every non-recovery run), so
// the runner's scope-completeness gate keeps the strict #1151 default —
// byte-identical to behavior before #1229.
func TestFetchPrompt_ScopeExemptionsOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ScopeExemptions != nil {
		t.Errorf("ScopeExemptions = %+v, want nil when absent", got.ScopeExemptions)
	}
}

// TestFetchPrompt_DecodesImplementModel confirms the client decodes the
// backend's implement_model response field (#1013) into
// FetchedPrompt.ImplementModel, the wire value the runner pins onto the agent
// spawn as --model.
func TestFetchPrompt_DecodesImplementModel(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"implement_model": "claude-opus-4-8"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ImplementModel != "claude-opus-4-8" {
		t.Errorf("ImplementModel = %q, want %q", got.ImplementModel, "claude-opus-4-8")
	}
}

// TestFetchPrompt_ImplementModelOmittedWhenAbsent confirms ImplementModel
// decodes to the empty string when the backend omits the field (no rung of the
// implement-model ladder supplied a model — the common case), so the runner
// leaves agent.Invocation.Model unset and spawns on the adapter default —
// byte-identical to behavior before #1013 wired the routing.
func TestFetchPrompt_ImplementModelOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ImplementModel != "" {
		t.Errorf("ImplementModel = %q, want empty when absent", got.ImplementModel)
	}
}

// TestFetchPrompt_DecodesHeldCommitBaseSHA confirms the client decodes the
// backend's held_commit_base_sha exempt field (#2563) into
// FetchedPrompt.HeldCommitBaseSHA — the base SHA openHeldCommitPR ships as the
// artifact's base_sha. A tag drift here is exactly the cross-module wire break
// #2563 exists to close.
func TestFetchPrompt_DecodesHeldCommitBaseSHA(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"open_pr_from_held_commit": true,
		"held_commit_sha": "1111111111111111111111111111111111111111",
		"held_commit_branch": "fishhawk/run-abc/held",
		"held_commit_base_sha": "2222222222222222222222222222222222222222"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.HeldCommitBaseSHA != "2222222222222222222222222222222222222222" {
		t.Errorf("HeldCommitBaseSHA = %q, want the wire value", got.HeldCommitBaseSHA)
	}
}

// TestFetchPrompt_HeldCommitBaseSHAOmittedWhenAbsent confirms HeldCommitBaseSHA
// decodes to the empty string on a non-exempt prompt (the field omitted), so a
// normal implement dispatch is byte-identical and the runner never mistakes it
// for an exempt resume.
func TestFetchPrompt_HeldCommitBaseSHAOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.HeldCommitBaseSHA != "" {
		t.Errorf("HeldCommitBaseSHA = %q, want empty when absent", got.HeldCommitBaseSHA)
	}
}

// TestFetchPrompt_DecodesForgeWrites confirms the client decodes the
// backend's forge_writes policy (E72.13 / #3500) into
// FetchedPrompt.ForgeWrites — the value the pre-spawn forge-writes gate
// refuses the stage on. A tag drift here silently drops the deny and the gate
// falls open to the env-only source.
func TestFetchPrompt_DecodesForgeWrites(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "acceptance",
		"prompt": "p",
		"prompt_hash": "h",
		"forge_writes": "deny"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ForgeWrites != "deny" {
		t.Errorf("ForgeWrites = %q, want deny", got.ForgeWrites)
	}
}

// TestFetchPrompt_ForgeWritesOmittedWhenAbsent: a production backend omits
// the key and the field decodes empty, so the gate's backend source is inert.
func TestFetchPrompt_ForgeWritesOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.ForgeWrites != "" {
		t.Errorf("ForgeWrites = %q, want empty when absent", got.ForgeWrites)
	}
}

// TestFetchPrompt_DecodesHeldCommitResumeKind confirms the client decodes the
// backend's held_commit_resume_kind discriminator (#2169) into
// FetchedPrompt.HeldCommitResumeKind. That value is what selects the resume's
// remote-tip guard and repeatable-resume report over the legacy #1231 exempt
// behavior, so a tag drift here silently downgrades a checkpoint resume to an
// unguarded exempt open.
func TestFetchPrompt_DecodesHeldCommitResumeKind(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"open_pr_from_held_commit": true,
		"held_commit_sha": "1111111111111111111111111111111111111111",
		"held_commit_branch": "fishhawk/run-abc/held",
		"held_commit_base_sha": "2222222222222222222222222222222222222222",
		"held_commit_resume_kind": "pr_open"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.HeldCommitResumeKind != "pr_open" {
		t.Errorf("HeldCommitResumeKind = %q, want \"pr_open\"", got.HeldCommitResumeKind)
	}
}

// TestFetchPrompt_HeldCommitResumeKindOmittedWhenAbsent confirms the kind
// decodes to the empty string when the backend omits it — a legacy #1231
// exempt resolution and every ordinary dispatch — so the runner keeps its
// pre-#2169 behavior on both.
func TestFetchPrompt_HeldCommitResumeKindOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"open_pr_from_held_commit": true,
		"held_commit_sha": "1111111111111111111111111111111111111111",
		"held_commit_branch": "fishhawk/run-abc/held",
		"held_commit_base_sha": "2222222222222222222222222222222222222222"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.HeldCommitResumeKind != "" {
		t.Errorf("HeldCommitResumeKind = %q, want empty when the backend omits it", got.HeldCommitResumeKind)
	}
	if !got.OpenPRFromHeldCommit {
		t.Error("the legacy exempt trio must still decode")
	}
}

// TestFetchPrompt_DecodesPlanModel confirms the client decodes the backend's
// plan_model response field (#1416) into FetchedPrompt.PlanModel, the wire value
// the runner pins onto a plan-stage agent spawn as --model.
func TestFetchPrompt_DecodesPlanModel(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "plan",
		"prompt": "p",
		"prompt_hash": "h",
		"plan_model": "claude-opus-4-8"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.PlanModel != "claude-opus-4-8" {
		t.Errorf("PlanModel = %q, want %q", got.PlanModel, "claude-opus-4-8")
	}
}

// TestFetchPrompt_PlanModelOmittedWhenAbsent confirms PlanModel decodes to the
// empty string when the backend omits the field (no rung of the plan-model
// ladder supplied a model — the common case), so the runner leaves
// agent.Invocation.Model unset and spawns the plan agent on the adapter default
// — byte-identical to behavior before #1416 wired the routing.
func TestFetchPrompt_PlanModelOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.PlanModel != "" {
		t.Errorf("PlanModel = %q, want empty when absent", got.PlanModel)
	}
}

// TestBindingAssertions_BackendEmitRunnerDecodeRoundTrip pins the backend
// prompt-response binding_assertions JSON serialization against this package's
// FetchedPrompt decoder (#1171 approval condition 1), the binding-assertion
// analogue of the gateevidence↔bundle wire-contract test. The backend's
// server.bindingAssertion struct serializes with the json tags
// type/path/literal; backendBindingAssertion below replicates that exact shape
// (a runner test cannot import the backend module without inverting the
// dependency, so the tags are mirrored here and pinned). Marshalling the
// backend shape and decoding it through FetchedPrompt must reproduce the
// declaration field-for-field; a silent zero value means a tag drifted across
// the module boundary that per-side unit tests cannot catch.
//
// backendBindingAssertion below only RESTATES the backend's tags; it cannot fail
// if the REAL backend struct drifts, because it is a hand-mirror. That residual
// is now closed by backend/internal/wirecontract's TestCrossModuleWireParity,
// which parses the REAL server.bindingAssertion and this package's
// BindingAssertion and asserts their tags agree (the "binding_assertion"
// ModeExact manifest pair). This test still earns its place as the decode-side
// round-trip; the guard is what pins the tags the mirror only assumes.
func TestBindingAssertions_BackendEmitRunnerDecodeRoundTrip(t *testing.T) {
	// Mirror of backend server.bindingAssertion (json: type/path/literal).
	type backendBindingAssertion struct {
		Type    string `json:"type"`
		Path    string `json:"path"`
		Literal string `json:"literal"`
	}
	// Mirror of the relevant subset of the backend's promptResponse: the
	// binding_assertions field carries the slice with omitempty, exactly as
	// the runner's FetchedPrompt expects it.
	type backendPromptResponse struct {
		StageID           string                    `json:"stage_id"`
		StageType         string                    `json:"stage_type"`
		Prompt            string                    `json:"prompt"`
		PromptHash        string                    `json:"prompt_hash"`
		BindingAssertions []backendBindingAssertion `json:"binding_assertions,omitempty"`
	}

	emitted := backendPromptResponse{
		StageID:    "stage-xyz",
		StageType:  "implement",
		Prompt:     "p",
		PromptHash: "h",
		BindingAssertions: []backendBindingAssertion{
			{Type: "file_contains", Path: "docs/api/v0.md", Literal: "binding_assertions"},
			{Type: "test_asserts", Path: "backend/internal/server/approvals_test.go", Literal: "TestApprove_RecordsBindingAssertions"},
		},
	}
	wire, err := json.Marshal(emitted)
	if err != nil {
		t.Fatalf("marshal backend prompt-response: %v", err)
	}

	var decoded FetchedPrompt
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("decode into FetchedPrompt: %v", err)
	}
	if len(decoded.BindingAssertions) != len(emitted.BindingAssertions) {
		t.Fatalf("decoded %d assertions, want %d (wire: %s)",
			len(decoded.BindingAssertions), len(emitted.BindingAssertions), wire)
	}
	for i, want := range emitted.BindingAssertions {
		got := decoded.BindingAssertions[i]
		if got.Type != want.Type || got.Path != want.Path || got.Literal != want.Literal {
			t.Errorf("assertion[%d] = %+v, want {%s %s %s} — wire tag drift",
				i, got, want.Type, want.Path, want.Literal)
		}
	}

	// And the reverse: the runner's BindingAssertion must marshal back to the
	// same wire keys, so the contract holds in both directions.
	reMarshaled, err := json.Marshal(decoded.BindingAssertions[0])
	if err != nil {
		t.Fatalf("marshal runner BindingAssertion: %v", err)
	}
	var backFromRunner backendBindingAssertion
	if err := json.Unmarshal(reMarshaled, &backFromRunner); err != nil {
		t.Fatalf("decode runner-marshaled assertion into backend shape: %v", err)
	}
	if backFromRunner != emitted.BindingAssertions[0] {
		t.Errorf("runner→backend re-decode = %+v, want %+v", backFromRunner, emitted.BindingAssertions[0])
	}
}

// TestFetchPrompt_DecodesFixup confirms the client decodes the backend's
// fixup/fixup_branch response fields (#762) so the runner routes a fix-up
// pass's commit onto the existing PR branch.
func TestFetchPrompt_DecodesFixup(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"fixup": true,
		"fixup_branch": "fishhawk/run-aaaaaaaa/stage-bbbbbbbb",
		"fixup_expected_head_sha": "cafe000000000000000000000000000000000000"
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if !got.Fixup {
		t.Error("Fixup = false, want true")
	}
	if got.FixupBranch != "fishhawk/run-aaaaaaaa/stage-bbbbbbbb" {
		t.Errorf("FixupBranch = %q", got.FixupBranch)
	}
	if got.FixupExpectedHeadSHA != "cafe000000000000000000000000000000000000" {
		t.Errorf("FixupExpectedHeadSHA = %q, want the advertised recorded head (#967)", got.FixupExpectedHeadSHA)
	}
}

// TestFetchPrompt_FixupOmittedWhenAbsent confirms the fix-up fields decode
// to their zero values when the backend omits them (a normal implement
// stage), so branch routing falls through to the per-stage branch.
func TestFetchPrompt_FixupOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.Fixup || got.FixupBranch != "" || got.FixupExpectedHeadSHA != "" {
		t.Errorf("fixup = (%t,%q,%q), want (false,\"\",\"\") when absent",
			got.Fixup, got.FixupBranch, got.FixupExpectedHeadSHA)
	}
}

// TestFetchPrompt_DecodesApplyPatches asserts the runner consumes the #1165
// fixup_apply_patches apply-list — the consume end of the server-serves ->
// runner-applies seam.
func TestFetchPrompt_DecodesApplyPatches(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"fixup": true,
		"fixup_branch": "fishhawk/run-aaaaaaaa",
		"fixup_apply_patches": [{"patch": "diff-one"}, {"patch": "diff-two"}]
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if len(got.FixupApplyPatches) != 2 {
		t.Fatalf("FixupApplyPatches len = %d, want 2", len(got.FixupApplyPatches))
	}
	if got.FixupApplyPatches[0].Patch != "diff-one" || got.FixupApplyPatches[1].Patch != "diff-two" {
		t.Errorf("FixupApplyPatches = %+v, want the two diffs verbatim", got.FixupApplyPatches)
	}
}

// TestFetchPrompt_ApplyPatchesOmittedWhenAbsent confirms a non-eligible fix-up
// (or older backend) leaves the apply-list empty, so the runner takes the agent
// path — byte-identical to pre-#1165.
func TestFetchPrompt_ApplyPatchesOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h","fixup":true,"fixup_branch":"b"}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "stage-abc", PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if len(got.FixupApplyPatches) != 0 {
		t.Errorf("FixupApplyPatches = %+v, want empty when absent", got.FixupApplyPatches)
	}
}

func TestFetchPrompt_SignatureRejected(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptStatus = http.StatusUnauthorized
	fb.promptBody = `{"code":"signature_invalid"}`
	c := quickClient(srv)

	_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "s", PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Errorf("err = %v, want ErrSignatureRejected", err)
	}
}

func TestFetchPrompt_NotFound(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptStatus = http.StatusNotFound
	c := quickClient(srv)

	_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "s", PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestFetchPrompt_UnsupportedStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptStatus = http.StatusNotImplemented
	c := quickClient(srv)

	_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "s", PrivateKey: priv,
	})
	if !errors.Is(err, ErrUnsupportedStage) {
		t.Errorf("err = %v, want ErrUnsupportedStage", err)
	}
}

// TestFetchPrompt_ConflictIsTerminal pins what an OLDER runner does with the
// backend's 409 runner_capability_missing (#4183): the default arm returns an
// error after ONE request, never retrying, so run() exits before any agent
// spawn (TestRun_FetchPrompt_FetchFailure pins the no-spawn half).
func TestFetchPrompt_ConflictIsTerminal(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptStatus = http.StatusConflict
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "s", PrivateKey: priv,
	})
	if err == nil || got != nil {
		t.Fatalf("FetchPrompt = %+v, %v; want an error and no prompt on 409", got, err)
	}
	if fb.promptCalls != 1 {
		t.Errorf("prompt calls = %d, want exactly 1 (a 409 is not retried)", fb.promptCalls)
	}
}

func TestFetchPrompt_RetriesOn5xx(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptErrCount = 2 // two 500s, then OK
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "s", PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.Prompt == "" {
		t.Error("Prompt empty after retry success")
	}
	if fb.promptCalls != 3 {
		t.Errorf("expected 3 calls (2 retries + success), got %d", fb.promptCalls)
	}
}

func TestFetchPrompt_RejectsEmptyStageID(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "",
		PrivateKey: make(ed25519.PrivateKey, ed25519.PrivateKeySize),
	})
	if err == nil || !strings.Contains(err.Error(), "stage id") {
		t.Errorf("err = %v, want stage id error", err)
	}
}

func TestFetchPrompt_RejectsBadKey(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "s",
		PrivateKey: ed25519.PrivateKey{0x01},
	})
	if err == nil || !strings.Contains(err.Error(), "private key") {
		t.Errorf("err = %v, want private key length error", err)
	}
}

// --- FetchMCPToken (E19.8 / #348) ---

func TestFetchMCPToken_HappyPath(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	var receivedSig string
	var receivedBody []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/mcp-token", func(w http.ResponseWriter, r *http.Request) {
		receivedSig = r.Header.Get("X-Fishhawk-Signature")
		receivedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(FetchMCPTokenResult{
			Token:     "fhm_serverissued",
			TokenID:   "tok-123",
			RunID:     r.PathValue("run_id"),
			ExpiresAt: time.Now().Add(time.Hour),
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	got, err := c.FetchMCPToken(context.Background(), FetchMCPTokenArgs{
		RunID:      "run-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchMCPToken: %v", err)
	}
	if got.Token != "fhm_serverissued" {
		t.Errorf("Token = %q", got.Token)
	}
	if got.RunID != "run-abc" {
		t.Errorf("RunID = %q", got.RunID)
	}
	if receivedSig == "" {
		t.Error("server didn't see X-Fishhawk-Signature")
	}
	// Verify the signature against the body the server received.
	sigBytes, decErr := hex.DecodeString(receivedSig)
	if decErr != nil {
		t.Fatal(decErr)
	}
	digest := sha256.Sum256(receivedBody)
	if !ed25519.Verify(pub, digest[:], sigBytes) {
		t.Error("signature does not verify against received body digest")
	}
}

func TestFetchMCPToken_SignatureRejected(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/mcp-token", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"signature_invalid"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.FetchMCPToken(context.Background(), FetchMCPTokenArgs{
		RunID: "run-abc", PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Errorf("err = %v, want ErrSignatureRejected", err)
	}
}

func TestFetchMCPToken_NotFound(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/mcp-token", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.FetchMCPToken(context.Background(), FetchMCPTokenArgs{
		RunID: "run-abc", PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestFetchMCPToken_RejectsEmptyRunID(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.FetchMCPToken(context.Background(), FetchMCPTokenArgs{
		RunID: "", PrivateKey: make(ed25519.PrivateKey, ed25519.PrivateKeySize),
	})
	if err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Errorf("err = %v, want run_id error", err)
	}
}

func TestFetchMCPToken_RejectsBadKey(t *testing.T) {
	c := New("http://nowhere")
	_, err := c.FetchMCPToken(context.Background(), FetchMCPTokenArgs{
		RunID:      "run-abc",
		PrivateKey: ed25519.PrivateKey{0x01},
	})
	if err == nil || !strings.Contains(err.Error(), "private key") {
		t.Errorf("err = %v, want private key length error", err)
	}
}

// canonicalScopeAmendmentsJSON is the wire fixture for GET
// /v0/runs/{run_id}/scope-amendments, matching the backend's
// scopeAmendmentListResponse shape (backend/internal/server/
// scope_amendment.go). The runner e2e in cmd/fishhawk-runner/
// main_test.go serves the same canonical shape so the seam is pinned
// from both sides (#618 cross-boundary test rule).
const canonicalScopeAmendmentsJSON = `{
  "items": [
    {
      "id": "0b54f9f3-0c83-4f6e-9c6e-1a54a3b1a001",
      "run_id": "run-abc",
      "stage_id": "0b54f9f3-0c83-4f6e-9c6e-1a54a3b1a002",
      "paths": [
        {"path": "pkg/extra.go", "operation": "modify"},
        {"path": "pkg/newfile.go", "operation": "create"}
      ],
      "reason": "the seam needs these",
      "status": "approved",
      "decision_reason": "ok",
      "decided_by": "github:operator",
      "requested_at": "2026-06-10T12:00:00Z",
      "decided_at": "2026-06-10T12:01:00Z"
    },
    {
      "id": "0b54f9f3-0c83-4f6e-9c6e-1a54a3b1a003",
      "run_id": "run-abc",
      "stage_id": "0b54f9f3-0c83-4f6e-9c6e-1a54a3b1a002",
      "paths": [{"path": "pkg/denied.go", "operation": "modify"}],
      "reason": "nope",
      "status": "denied",
      "decision_reason": "out of bounds",
      "decided_by": "github:operator",
      "requested_at": "2026-06-10T12:02:00Z",
      "decided_at": "2026-06-10T12:03:00Z"
    }
  ]
}`

func TestFetchScopeAmendments_HappyPath(t *testing.T) {
	var receivedAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, canonicalScopeAmendmentsJSON)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	got, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{
		RunID:    "run-abc",
		MCPToken: "fhm_runnerheld",
	})
	if err != nil {
		t.Fatalf("FetchScopeAmendments: %v", err)
	}
	if receivedAuth != "Bearer fhm_runnerheld" {
		t.Errorf("Authorization = %q, want the run-bound fhm_ bearer", receivedAuth)
	}
	if len(got) != 2 {
		t.Fatalf("items = %d, want 2", len(got))
	}
	if got[0].Status != "approved" || len(got[0].Paths) != 2 ||
		got[0].Paths[1].Operation != "create" || got[0].Paths[1].Path != "pkg/newfile.go" {
		t.Errorf("approved item decoded wrong: %+v", got[0])
	}
	// The approved row's decision_reason must survive the decode — the runner
	// half of the #618 seam pin (#3322): an approval reason now binds the agent,
	// so it must reach the runner-side amendment shape, not only the denied row.
	if got[0].DecisionReason != "ok" {
		t.Errorf("approved item decision_reason = %q, want %q", got[0].DecisionReason, "ok")
	}
	if got[1].Status != "denied" || got[1].DecisionReason != "out of bounds" {
		t.Errorf("denied item decoded wrong: %+v", got[1])
	}
}

func TestFetchScopeAmendments_Non200(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"cross_run_scope_amendment"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{
		RunID: "run-abc", MCPToken: "fhm_x",
	})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want status error carrying 403", err)
	}
}

func TestFetchScopeAmendments_NotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{
		RunID: "run-abc", MCPToken: "fhm_x",
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestFetchScopeAmendments_RejectsMissingInputs(t *testing.T) {
	c := New("http://nowhere")
	if _, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{MCPToken: "fhm_x"}); err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Errorf("err = %v, want run_id error", err)
	}
	if _, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{RunID: "run-abc"}); err == nil || !strings.Contains(err.Error(), "mcp token") {
		t.Errorf("err = %v, want mcp token error", err)
	}
}

// ---------------------------------------------------------------------------
// #2748 — the REAL upload client against a real httptest.Server. The runner's
// end-to-end tests drive a fakeUploader and therefore cannot see a defect in
// this layer; these pin the wire contract itself.
// ---------------------------------------------------------------------------

// TestFetchScopeAmendments_WaitSecondsSerialization pins BOTH directions of the
// `?wait=N` parameter. The ABSENCE on a zero/negative value is the load-bearing
// half: it is what keeps the existing #961 refresh and #2601 undecided-detection
// requests byte-identical to their pre-#2748 shape.
func TestFetchScopeAmendments_WaitSecondsSerialization(t *testing.T) {
	cases := []struct {
		name     string
		wait     int
		wantURL  string
		wantWait string
	}{
		{name: "positive", wait: 30, wantURL: "/v0/runs/run-abc/scope-amendments?wait=30", wantWait: "30"},
		{name: "zero", wait: 0, wantURL: "/v0/runs/run-abc/scope-amendments", wantWait: ""},
		{name: "negative", wait: -5, wantURL: "/v0/runs/run-abc/scope-amendments", wantWait: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotURL, gotRawQuery string
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, r *http.Request) {
				gotURL = r.URL.String()
				gotRawQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"items":[]}`)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

			if _, err := c.FetchScopeAmendments(context.Background(), FetchScopeAmendmentsArgs{
				RunID: "run-abc", MCPToken: "fhm_x", WaitSeconds: tc.wait,
			}); err != nil {
				t.Fatalf("FetchScopeAmendments: %v", err)
			}
			if gotURL != tc.wantURL {
				t.Errorf("request URL = %q, want %q", gotURL, tc.wantURL)
			}
			if tc.wantWait == "" && gotRawQuery != "" {
				t.Errorf("a non-positive WaitSeconds must emit NO query string, got %q", gotRawQuery)
			}
		})
	}
}

func TestRequestScopeAmendment_HappyPath(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotContentType, gotBody string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"amd-1","run_id":"run-abc","stage_id":"stage-9","status":"pending","reason":"renumber","paths":[{"path":"m/0071_x.up.sql","operation":"create"}]}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	got, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{
		RunID:    "run-abc",
		MCPToken: "fhm_runnerheld",
		Paths: []ScopeAmendmentPath{
			{Path: "m/0071_x.up.sql", Operation: "create"},
			{Path: "m/0071_x.down.sql", Operation: "create"},
		},
		Reason: "migration renumbered 0070 -> 0071",
	})
	if err != nil {
		t.Fatalf("RequestScopeAmendment: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/v0/runs/run-abc/scope-amendments" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer fhm_runnerheld" {
		t.Errorf("Authorization = %q, want the run-bound fhm_ bearer", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q", gotContentType)
	}
	var body struct {
		Paths  []ScopeAmendmentPath `json:"paths"`
		Reason string               `json:"reason"`
	}
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatalf("decode request body %q: %v", gotBody, err)
	}
	if len(body.Paths) != 2 ||
		body.Paths[0].Path != "m/0071_x.up.sql" || body.Paths[0].Operation != "create" ||
		body.Paths[1].Path != "m/0071_x.down.sql" || body.Paths[1].Operation != "create" {
		t.Errorf("request paths = %+v, want both created paths with operation create", body.Paths)
	}
	if body.Reason != "migration renumbered 0070 -> 0071" {
		t.Errorf("request reason = %q", body.Reason)
	}
	if got == nil || got.ID != "amd-1" || got.Status != "pending" ||
		len(got.Paths) != 1 || got.Paths[0].Path != "m/0071_x.up.sql" {
		t.Errorf("decoded response = %+v", got)
	}
}

func TestRequestScopeAmendment_ErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"budget_exhausted", http.StatusUnprocessableEntity, `{"error":{"code":"amendment_budget_exhausted"}}`, ErrAmendmentBudgetExhausted},
		{"stage_not_implement", http.StatusConflict, `{"error":{"code":"stage_not_implement"}}`, ErrStageNotImplement},
		{"forbidden", http.StatusForbidden, `{"error":{"code":"insufficient_scope"}}`, ErrScopeAmendmentForbidden},
		{"not_found", http.StatusNotFound, ``, ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

			_, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{
				RunID: "run-abc", MCPToken: "fhm_x",
				Paths:  []ScopeAmendmentPath{{Path: "m/0071_x.up.sql", Operation: "create"}},
				Reason: "r",
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			// Each mapping must stay DISTINGUISHABLE from the other two.
			for _, other := range []error{ErrAmendmentBudgetExhausted, ErrStageNotImplement, ErrScopeAmendmentForbidden, ErrNotFound} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("err %v must not also match %v", err, other)
				}
			}
		})
	}
}

func TestRequestScopeAmendment_UnmappedStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"code":"internal_error"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{
		RunID: "run-abc", MCPToken: "fhm_x",
		Paths:  []ScopeAmendmentPath{{Path: "m/0071_x.up.sql", Operation: "create"}},
		Reason: "r",
	})
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want a status error carrying 500", err)
	}
}

func TestRequestScopeAmendment_RejectsMissingInputs(t *testing.T) {
	c := New("http://nowhere")
	paths := []ScopeAmendmentPath{{Path: "m/0071_x.up.sql", Operation: "create"}}
	if _, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{MCPToken: "fhm_x", Paths: paths, Reason: "r"}); err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Errorf("err = %v, want run_id error", err)
	}
	if _, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{RunID: "r", Paths: paths, Reason: "r"}); err == nil || !strings.Contains(err.Error(), "mcp token") {
		t.Errorf("err = %v, want mcp token error", err)
	}
	if _, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{RunID: "r", MCPToken: "fhm_x", Reason: "r"}); err == nil || !strings.Contains(err.Error(), "path") {
		t.Errorf("err = %v, want path error", err)
	}
	if _, err := c.RequestScopeAmendment(context.Background(), RequestScopeAmendmentArgs{RunID: "r", MCPToken: "fhm_x", Paths: paths, Reason: "  "}); err == nil || !strings.Contains(err.Error(), "reason") {
		t.Errorf("err = %v, want reason error", err)
	}
}

func TestReportStageProgress_HappyPath(t *testing.T) {
	var receivedAuth, receivedPath, receivedBody string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/progress", func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		receivedPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		receivedBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{
		RunID: "run-abc", StageID: "stage-xyz", MCPToken: "fhm_runnerheld",
		LastEvent: "assistant", TurnsThisAttempt: 9, TokensThisAttempt: 13402,
	})
	if err != nil {
		t.Fatalf("ReportStageProgress: %v", err)
	}
	if receivedAuth != "Bearer fhm_runnerheld" {
		t.Errorf("Authorization = %q, want the run-bound fhm_ bearer", receivedAuth)
	}
	if receivedPath != "/v0/runs/run-abc/stages/stage-xyz/progress" {
		t.Errorf("path = %q", receivedPath)
	}
	// The body carries the per-attempt counters and NO reported_at (server-stamped).
	for _, want := range []string{`"last_event":"assistant"`, `"turns_this_attempt":9`, `"tokens_this_attempt":13402`} {
		if !strings.Contains(receivedBody, want) {
			t.Errorf("body %q missing %q", receivedBody, want)
		}
	}
	if strings.Contains(receivedBody, "reported_at") {
		t.Errorf("body must not send reported_at (server-stamped): %q", receivedBody)
	}
}

func TestReportStageProgress_Non2xxIsError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/progress", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"stage_terminal"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{
		RunID: "run-abc", StageID: "stage-xyz", MCPToken: "fhm_x",
	})
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("err = %v, want status error carrying 409", err)
	}
}

func TestReportStageProgress_RejectsMissingInputs(t *testing.T) {
	c := New("http://nowhere")
	if err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{StageID: "s", MCPToken: "fhm_x"}); err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Errorf("err = %v, want run_id/stage_id error", err)
	}
	if err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{RunID: "r", StageID: "s"}); err == nil || !strings.Contains(err.Error(), "mcp token") {
		t.Errorf("err = %v, want mcp token error", err)
	}
}

// progressBodyCapture spins a progress ingest stub that records the raw POST
// body and answers 204.
func progressBodyCapture(t *testing.T) (*Client, *string) {
	t.Helper()
	var body string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/progress", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, HTTP: srv.Client()}, &body
}

// stageProgressPhaseGolden reads the SHARED cross-module golden
// testdata/wire/stage_progress_phase.json (#4023) — the SAME bytes the
// backend's ingest test POSTs through the real handler.
func stageProgressPhaseGolden(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "stage_progress_phase.json"))
	if err != nil {
		t.Fatalf("read shared stage-progress phase golden: %v", err)
	}
	return bytes.TrimSpace(b)
}

// TestReportStageProgress_PhaseFieldsMatchSharedGolden pins the runner's
// marshalled gate-phase heartbeat JSON-equal to the shared golden, so a tag
// drift on the emitter side fails here (the backend's twin test POSTs the same
// bytes through the real ingest handler).
func TestReportStageProgress_PhaseFieldsMatchSharedGolden(t *testing.T) {
	c, body := progressBodyCapture(t)
	intp := func(v int) *int { return &v }
	err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{
		RunID: "run-abc", StageID: "stage-xyz", MCPToken: "fhm_x",
		LastEvent: "gate:verify", TurnsThisAttempt: 9, TokensThisAttempt: 13402,
		Phase: "gate", PhaseElapsedSeconds: intp(312), GateBudgetSeconds: intp(5400),
		GateRemainingSeconds: intp(4980), GateVerifying: true,
	})
	if err != nil {
		t.Fatalf("ReportStageProgress: %v", err)
	}
	var got, want map[string]any
	if err := json.Unmarshal([]byte(*body), &got); err != nil {
		t.Fatalf("decode sent body %q: %v", *body, err)
	}
	if err := json.Unmarshal(stageProgressPhaseGolden(t), &want); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sent body not JSON-equal to testdata/wire/stage_progress_phase.json:\n got  %s\n want %s", *body, stageProgressPhaseGolden(t))
	}
}

// TestReportStageProgress_LegacyArgsOmitPhaseKeys pins the additive shape: a
// caller setting none of the #4023 phase args sends NONE of the five keys, so
// an old backend's DisallowUnknownFields decoder still accepts the heartbeat.
func TestReportStageProgress_LegacyArgsOmitPhaseKeys(t *testing.T) {
	c, body := progressBodyCapture(t)
	err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{
		RunID: "run-abc", StageID: "stage-xyz", MCPToken: "fhm_x",
		LastEvent: "assistant", TurnsThisAttempt: 9, TokensThisAttempt: 13402,
	})
	if err != nil {
		t.Fatalf("ReportStageProgress: %v", err)
	}
	if want := `{"last_event":"assistant","turns_this_attempt":9,"tokens_this_attempt":13402}`; *body != want {
		t.Errorf("legacy body = %s, want byte-identical pre-#4023 %s", *body, want)
	}
	for _, key := range []string{"phase", "phase_elapsed_seconds", "gate_budget_seconds", "gate_remaining_seconds", "gate_verifying"} {
		if strings.Contains(*body, `"`+key+`"`) {
			t.Errorf("legacy body carries %q: %s", key, *body)
		}
	}
}

// runLineageServer spins a httptest server whose GET /v0/runs/{run_id}
// returns body for any run id, and returns a Client pointed at it.
func runLineageServer(t *testing.T, status int, body string) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL)
}

func TestRunLineageComplete_True(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{"id":"r","lineage_complete":true}`)
	ok, err := c.RunLineageComplete(context.Background(), "run-abc")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Errorf("complete = false, want true")
	}
}

func TestRunLineageComplete_False(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{"id":"r","lineage_complete":false}`)
	ok, err := c.RunLineageComplete(context.Background(), "run-abc")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("complete = true, want false")
	}
}

// TestRunLineageComplete_FieldAbsent asserts an older backend that omits
// lineage_complete decodes to false (not reclaimable) rather than erroring.
func TestRunLineageComplete_FieldAbsent(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{"id":"r","state":"running"}`)
	ok, err := c.RunLineageComplete(context.Background(), "run-abc")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("complete = true, want false when field absent")
	}
}

func TestRunLineageComplete_NotFound(t *testing.T) {
	c := runLineageServer(t, http.StatusNotFound, `{"error":"run_not_found"}`)
	if _, err := c.RunLineageComplete(context.Background(), "run-abc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestRunLineageComplete_RejectsEmptyRunID(t *testing.T) {
	c := New("http://unused")
	if _, err := c.RunLineageComplete(context.Background(), ""); err == nil {
		t.Errorf("want error on empty run id")
	}
}

// TestShipPullRequest_ScopeCompletenessPark pins the #1231 park-report wire
// shape: Outcome=="scope_completeness_parked" signs and ships the held commit's
// branch/SHAs + the gate-verified tree + the missing declared paths so the
// backend can record the park payload and transition the implement stage to
// awaiting_scope_decision. Asserts the field-for-field body the runner owns and
// that the signature verifies against exactly those bytes.
func TestShipPullRequest_ScopeCompletenessPark(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	var receivedSig string
	var receivedBody []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		receivedSig = r.Header.Get("X-Fishhawk-Signature")
		receivedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPullRequestResult{ID: "art-1", StageID: r.URL.Query().Get("stage_id")})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}

	_, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:        "run-abc",
		StageID:      "stage-xyz",
		PrivateKey:   priv,
		Outcome:      "scope_park",
		Branch:       "fishhawk/run-abc/stage-xyz",
		HeadSHA:      "deadbeef",
		BaseSHA:      "feedface",
		TreeSHA:      "treesha1",
		MissingPaths: []string{"backend/internal/run/run.go", "docs/api/v0.md"},
	})
	if err != nil {
		t.Fatalf("ShipPullRequest park: %v", err)
	}
	var got pullRequestScopeParkBody
	if uerr := json.Unmarshal(receivedBody, &got); uerr != nil {
		t.Fatalf("decode park body: %v", uerr)
	}
	want := pullRequestScopeParkBody{
		Outcome:      "scope_park",
		Branch:       "fishhawk/run-abc/stage-xyz",
		HeadSHA:      "deadbeef",
		BaseSHA:      "feedface",
		TreeSHA:      "treesha1",
		MissingPaths: []string{"backend/internal/run/run.go", "docs/api/v0.md"},
	}
	if got.Outcome != want.Outcome || got.Branch != want.Branch || got.HeadSHA != want.HeadSHA ||
		got.BaseSHA != want.BaseSHA || got.TreeSHA != want.TreeSHA ||
		len(got.MissingPaths) != 2 || got.MissingPaths[0] != want.MissingPaths[0] || got.MissingPaths[1] != want.MissingPaths[1] {
		t.Errorf("park body = %+v, want %+v", got, want)
	}
	// Lock the parity-critical raw wire keys against the backend's scope_park
	// decode (slice 1): the outcome discriminator and the verified_tree_sha tag.
	// A drift to a different outcome string or to "tree_sha" would silently fail
	// the backend's park-report parse — exactly what per-side decode tests with a
	// shared struct miss.
	raw := string(receivedBody)
	if !strings.Contains(raw, `"outcome":"scope_park"`) {
		t.Errorf("wire body must carry outcome=scope_park: %s", raw)
	}
	if !strings.Contains(raw, `"verified_tree_sha":"treesha1"`) || strings.Contains(raw, `"tree_sha":`) {
		t.Errorf("wire body must carry verified_tree_sha (not tree_sha): %s", raw)
	}
	// The signature verifies against exactly the bytes the server received.
	sigBytes, decErr := hex.DecodeString(receivedSig)
	if decErr != nil {
		t.Fatal(decErr)
	}
	digest := sha256.Sum256(receivedBody)
	if !ed25519.Verify(pub, digest[:], sigBytes) {
		t.Error("signature does not verify against received park body digest")
	}
}

// TestFetchPrompt_DecodesOpenPRFromHeldCommit confirms the client decodes the
// backend's exempt-resolution fields (#1231) into the FetchedPrompt zero-re-run
// signal. The runner keys its agent-skip + open-PR-from-held-commit branch off
// these, so a tag drift across the module boundary must fail here.
func TestFetchPrompt_DecodesOpenPRFromHeldCommit(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"open_pr_from_held_commit": true,
		"held_commit_sha": "deadbeef",
		"held_commit_branch": "fishhawk/run-abc/stage-xyz"
	}`
	c := quickClient(srv)
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if !got.OpenPRFromHeldCommit || got.HeldCommitSHA != "deadbeef" || got.HeldCommitBranch != "fishhawk/run-abc/stage-xyz" {
		t.Errorf("held-commit fields = %t/%q/%q, want true/deadbeef/fishhawk/run-abc/stage-xyz",
			got.OpenPRFromHeldCommit, got.HeldCommitSHA, got.HeldCommitBranch)
	}
}

// TestFetchPrompt_OpenPRFromHeldCommitOmittedWhenAbsent confirms the exempt
// fields default to false/empty on every non-exempt dispatch (byte-identical to
// pre-#1231 behavior), so the runner never mistakes an ordinary implement
// dispatch for the zero-re-run path.
func TestFetchPrompt_OpenPRFromHeldCommitOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.OpenPRFromHeldCommit || got.HeldCommitSHA != "" || got.HeldCommitBranch != "" {
		t.Errorf("exempt fields must default false/empty, got %t/%q/%q",
			got.OpenPRFromHeldCommit, got.HeldCommitSHA, got.HeldCommitBranch)
	}
}

// acceptanceFakeBackend mounts a /v0/runs/{run_id}/acceptance handler
// with configurable response shape (E31.7 / #1535). Separate from
// fakeBackend so the per-test plumbing stays focused, mirroring
// planFakeBackend.
type acceptanceFakeBackend struct {
	mu sync.Mutex

	// status drives the response code once errCount is exhausted.
	status int
	// body overrides the response body. Empty + 201/200 synthesizes
	// a plausible ShipAcceptanceResult.
	body string
	// errCount forces N consecutive 500s before falling through to
	// status — for testing retry behavior.
	errCount int
	// idempotent is set on the synthesized body when status==200.
	idempotent bool

	receivedBody []byte
	receivedSig  string
	receivedPath string
	calls        int
}

func newAcceptanceFakeBackend(t *testing.T) (*acceptanceFakeBackend, *httptest.Server) {
	t.Helper()
	af := &acceptanceFakeBackend{status: http.StatusCreated}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/acceptance", func(w http.ResponseWriter, r *http.Request) {
		af.mu.Lock()
		af.calls++
		if af.errCount > 0 {
			af.errCount--
			af.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := af.status
		body := af.body
		idem := af.idempotent
		raw, _ := io.ReadAll(r.Body)
		af.receivedBody = raw
		af.receivedSig = r.Header.Get("X-Fishhawk-Signature")
		af.receivedPath = r.URL.Path
		af.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if (s == http.StatusCreated || s == http.StatusOK) && body == "" {
			var acc struct {
				Verdict     string `json:"verdict"`
				FailureMode string `json:"failure_mode"`
			}
			_ = json.Unmarshal(raw, &acc)
			_ = json.NewEncoder(w).Encode(ShipAcceptanceResult{
				ID:          "00000000-0000-0000-0000-000000000ccc",
				StageID:     r.URL.Query().Get("stage_id"),
				ContentHash: hex.EncodeToString(func() []byte { d := sha256.Sum256(raw); return d[:] }()),
				Verdict:     acc.Verdict,
				FailureMode: acc.FailureMode,
				Idempotent:  idem,
			})
		} else if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return af, srv
}

func TestShipAcceptance_HappyPath_Created(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	c := quickClient(srv)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`)

	res, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID:      "run-abc",
		StageID:    "stage-xyz",
		Body:       body,
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptance: %v", err)
	}
	if res.Verdict != "passed" {
		t.Errorf("verdict = %q, want passed", res.Verdict)
	}
	if res.Idempotent {
		t.Error("expected Idempotent=false on 201")
	}
	if !bytes.Equal(af.receivedBody, body) {
		t.Errorf("backend received body %q, want %q", af.receivedBody, body)
	}
	if af.receivedPath != "/v0/runs/run-abc/acceptance" {
		t.Errorf("path = %q", af.receivedPath)
	}
	// The signature must verify against sha256(body) with the run key —
	// the same message the backend's signing.ComputeMessage derives.
	sig, err := hex.DecodeString(af.receivedSig)
	if err != nil {
		t.Fatalf("signature not hex: %v", err)
	}
	digest := sha256.Sum256(body)
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), digest[:], sig) {
		t.Error("X-Fishhawk-Signature does not verify against sha256(body)")
	}
}

func TestShipAcceptance_Idempotent200(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusOK
	af.idempotent = true
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	res, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptance: %v", err)
	}
	if !res.Idempotent {
		t.Error("expected Idempotent=true on 200 replay")
	}
}

func TestShipAcceptance_AcceptanceInvalid_400(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusBadRequest
	af.body = `{"error":"acceptance_invalid","message":"acceptance body missing or malformed fields"}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"nope"}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrAcceptanceInvalid) {
		t.Fatalf("err = %v, want ErrAcceptanceInvalid", err)
	}
	if af.calls != 1 {
		t.Errorf("calls = %d, want 1 (400 is permanent, never retried)", af.calls)
	}
}

func TestShipAcceptance_PlainBadRequest_NotTyped(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusBadRequest
	af.body = `{"error":"validation_failed","message":"stage_id query parameter must be a valid UUID"}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "not-a-uuid",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if err == nil || errors.Is(err, ErrAcceptanceInvalid) {
		t.Fatalf("err = %v, want a plain (non-ErrAcceptanceInvalid) error", err)
	}
	_ = af
}

func TestShipAcceptance_SignatureRejected_401(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusUnauthorized
	af.body = `{"error":"signature_invalid","message":"X-Fishhawk-Signature did not verify"}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Fatalf("err = %v, want ErrSignatureRejected", err)
	}
	if af.calls != 1 {
		t.Errorf("calls = %d, want 1 (401 is permanent, never retried)", af.calls)
	}
}

func TestShipAcceptance_NotFound_404(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusNotFound
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if af.calls != 1 {
		t.Errorf("calls = %d, want 1 (404 is permanent, never retried)", af.calls)
	}
}

// ShipAcceptance rides the TERMINAL-egress budget (#4077), so its attempt cap
// is TerminalMaxRetries. The blip knob is set BELOW the outage on purpose: a
// ShipAcceptance on the blip budget would give up after MaxRetries+1 = 2
// attempts and fail here, so the test discriminates which budget is wired.
func TestShipAcceptance_RetriesOn5xxThenSucceeds(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.errCount = 2
	c := quickClient(srv)
	c.MaxRetries = 1
	c.TerminalMaxRetries = 3
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	res, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptance after transient 5xx: %v", err)
	}
	if res.Verdict != "passed" {
		t.Errorf("verdict = %q", res.Verdict)
	}
	if af.calls != 3 {
		t.Errorf("calls = %d, want 3 (two 500s then success)", af.calls)
	}
}

// The exhausted cap is the TERMINAL one (#4077). MaxRetries is set to a
// DIFFERENT value so a ShipAcceptance still on the blip budget makes
// MaxRetries+1 = 6 calls instead of 3 and fails the count assertion.
func TestShipAcceptance_5xxExhaustedIsError(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.errCount = 100 // more than TerminalMaxRetries+1
	c := quickClient(srv)
	c.TerminalMaxRetries = 2
	c.MaxRetries = 5
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if err == nil || !strings.Contains(err.Error(), "exhausted retries") {
		t.Fatalf("err = %v, want exhausted-retries error", err)
	}
	if af.calls != 3 {
		t.Errorf("calls = %d, want 3 (initial + TerminalMaxRetries=2 retries)", af.calls)
	}
}

func TestShipAcceptance_RejectsEmptyBodyAndBadKey(t *testing.T) {
	_, srv := newAcceptanceFakeBackend(t)
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	if _, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "r", StageID: "s", Body: nil, PrivateKey: priv,
	}); err == nil {
		t.Error("empty body must be rejected")
	}
	if _, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "r", StageID: "s", Body: []byte(`{"verdict":"passed"}`), PrivateKey: []byte("short"),
	}); err == nil {
		t.Error("bad key length must be rejected")
	}
}

// TestFetchPrompt_DecodesAcceptanceFields locks the E31.7 / #1535 wire
// contract: egress_target_hosts + acceptance_criteria_ids round-trip
// the acceptance-stage prompt response onto FetchedPrompt by tag, plus
// the E31.18 / #1569 acceptance_expected_head_sha merge-candidate
// identity the pre-spawn target gate consumes.
func TestFetchPrompt_DecodesAcceptanceFields(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "acceptance",
		"prompt": "validate the thing",
		"prompt_hash": "beef",
		"egress_target_hosts": ["staging.example.com", "staging.example.com:8443"],
		"acceptance_criteria_ids": ["AC1", "AC2"],
		"acceptance_expected_head_sha": "bbbb111111111111111111111111111111111111"
	}`
	c := quickClient(srv)
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	wantHosts := []string{"staging.example.com", "staging.example.com:8443"}
	if len(got.EgressTargetHosts) != 2 || got.EgressTargetHosts[0] != wantHosts[0] || got.EgressTargetHosts[1] != wantHosts[1] {
		t.Errorf("EgressTargetHosts = %v, want %v", got.EgressTargetHosts, wantHosts)
	}
	if len(got.AcceptanceCriteriaIDs) != 2 || got.AcceptanceCriteriaIDs[0] != "AC1" || got.AcceptanceCriteriaIDs[1] != "AC2" {
		t.Errorf("AcceptanceCriteriaIDs = %v, want [AC1 AC2]", got.AcceptanceCriteriaIDs)
	}
	if want := "bbbb111111111111111111111111111111111111"; got.AcceptanceExpectedHeadSHA != want {
		t.Errorf("AcceptanceExpectedHeadSHA = %q, want %q", got.AcceptanceExpectedHeadSHA, want)
	}
}

// TestFetchPrompt_AcceptanceExpectedHeadSHATagLockstep pins the wire tag by
// marshaling through the backend's field name: a response whose key is
// byte-identical to the backend's promptResponse.AcceptanceExpectedHeadSHA
// tag must land on the runner field, and a drifted key must NOT — the
// EgressTargetHosts lockstep discipline. A silent tag drift would drop the
// expectation and degrade the identity gate to unverifiable-warn forever.
func TestFetchPrompt_AcceptanceExpectedHeadSHATagLockstep(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	// Drifted key: decodes to empty, proving the field is bound by tag, not
	// by field-name luck.
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "acceptance",
		"prompt": "p",
		"prompt_hash": "beef",
		"acceptance_expected_head": "bbbb111111111111111111111111111111111111"
	}`
	c := quickClient(srv)
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.AcceptanceExpectedHeadSHA != "" {
		t.Errorf("drifted key must not populate AcceptanceExpectedHeadSHA, got %q", got.AcceptanceExpectedHeadSHA)
	}
}

// TestFetchPrompt_AcceptanceFieldsAbsentByDefault confirms the acceptance
// fields decode to nil/empty on every response that omits them — the
// byte-identical default for all existing stage types.
func TestFetchPrompt_AcceptanceFieldsAbsentByDefault(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.EgressTargetHosts != nil || got.AcceptanceCriteriaIDs != nil {
		t.Errorf("acceptance fields must default nil, got %v / %v",
			got.EgressTargetHosts, got.AcceptanceCriteriaIDs)
	}
	if got.AcceptanceExpectedHeadSHA != "" {
		t.Errorf("AcceptanceExpectedHeadSHA must default empty (older backend), got %q",
			got.AcceptanceExpectedHeadSHA)
	}
}

// --- Plan-reachability transport contract (#2056, E50.4) ---

// reachCaptureServer mounts a POST /v0/runs/{run_id}/plan handler that captures
// the advisory reachability header and returns a plausible 201, so the tests
// below can assert exactly what ShipPlan put on the wire. It is local to these
// tests so it does not perturb the shared planFakeBackend.
func reachCaptureServer(t *testing.T, gotHeader *string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/plan", func(w http.ResponseWriter, r *http.Request) {
		*gotHeader = r.Header.Get(ReachabilityHeader)
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPlanResult{
			ID:            "00000000-0000-0000-0000-000000000abc",
			StageID:       r.URL.Query().Get("stage_id"),
			ContentHash:   hex.EncodeToString(func() []byte { d := sha256.Sum256(raw); return d[:] }()),
			SchemaVersion: "standard_v1",
			Idempotent:    false,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestShipPlan_ReachabilityWireKeys_ExactTags is the exact-wire-key
// serialization test the operator required (SLICE 2): it pins the runner→server
// JSON transport contract against silent tag drift. It marshals a fully
// populated reachability.Result exactly as ShipPlan serializes it for the header
// and asserts the presence of EVERY wire key the server's mirroring decode
// struct depends on. A rename on either side that isn't mirrored breaks this
// test rather than silently failing the advisory open.
func TestShipPlan_ReachabilityWireKeys_ExactTags(t *testing.T) {
	res := &reachability.Result{
		Available:  true,
		SkipReason: "",
		Phases: []reachability.PhaseResult{
			{Index: 0, Title: "expand", DeclaredCount: 2, DerivedCount: 3},
		},
		Violations: []reachability.Violation{
			{
				Kind:     reachability.KindConstructionSite,
				Symbol:   "Widget",
				DefFile:  "pkg/a/widget.go",
				DefPhase: 0,
				UseFile:  "pkg/b/use.go",
				UsePhase: 1,
			},
		},
	}
	// reachabilityHeaderValue is exactly what ShipPlan puts on the wire.
	wire := reachabilityHeaderValue(res)
	if wire == "" {
		t.Fatal("reachabilityHeaderValue returned empty for a populated result")
	}

	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(wire), &m); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	for _, k := range []string{"available", "phases", "violations"} {
		if _, ok := m[k]; !ok {
			t.Errorf("top-level wire key %q missing", k)
		}
	}
	// skip_reason is omitempty — absent here (Available:true), which is itself
	// part of the contract.
	if _, ok := m["skip_reason"]; ok {
		t.Errorf("skip_reason must be omitted when empty")
	}

	var phase map[string]json.RawMessage
	if err := json.Unmarshal(mustFirstElem(t, m["phases"]), &phase); err != nil {
		t.Fatalf("unmarshal phase: %v", err)
	}
	for _, k := range []string{"index", "title", "declared_count", "derived_count"} {
		if _, ok := phase[k]; !ok {
			t.Errorf("phase wire key %q missing", k)
		}
	}

	var viol map[string]json.RawMessage
	if err := json.Unmarshal(mustFirstElem(t, m["violations"]), &viol); err != nil {
		t.Fatalf("unmarshal violation: %v", err)
	}
	for _, k := range []string{"kind", "symbol", "def_file", "def_phase", "use_file", "use_phase"} {
		if _, ok := viol[k]; !ok {
			t.Errorf("violation wire key %q missing", k)
		}
	}
}

// mustFirstElem returns the first element of a JSON array RawMessage.
func mustFirstElem(t *testing.T, arr json.RawMessage) json.RawMessage {
	t.Helper()
	var elems []json.RawMessage
	if err := json.Unmarshal(arr, &elems); err != nil {
		t.Fatalf("unmarshal array: %v", err)
	}
	if len(elems) == 0 {
		t.Fatal("expected at least one array element")
	}
	return elems[0]
}

// TestShipPlan_ReachabilityHeader_SentWhenPresent asserts ShipPlan attaches the
// serialized reachability result in the ReachabilityHeader header, and that the
// header round-trips to a value equal to reachabilityHeaderValue.
func TestShipPlan_ReachabilityHeader_SentWhenPresent(t *testing.T) {
	var got string
	srv := reachCaptureServer(t, &got)
	c := quickPlanClient(srv)
	priv, _ := makePlanKey(t)

	res := &reachability.Result{
		Available: true,
		Phases:    []reachability.PhaseResult{{Index: 0, Title: "p", DeclaredCount: 1, DerivedCount: 1}},
	}
	if _, err := c.ShipPlan(context.Background(), ShipPlanArgs{
		RunID:        "r",
		StageID:      "s",
		Plan:         []byte(`{"plan_version":"standard_v1"}`),
		PrivateKey:   priv,
		Reachability: res,
	}); err != nil {
		t.Fatalf("ShipPlan: %v", err)
	}
	if got == "" {
		t.Fatal("reachability header not sent")
	}
	if got != reachabilityHeaderValue(res) {
		t.Errorf("header value = %q, want %q", got, reachabilityHeaderValue(res))
	}
}

// TestShipPlan_ReachabilityHeader_AbsentWhenNil asserts a nil Reachability (the
// common non-decomposition case) sends NO header — the plan upload is
// byte-identical to a pre-#2056 runner.
func TestShipPlan_ReachabilityHeader_AbsentWhenNil(t *testing.T) {
	var got string
	srv := reachCaptureServer(t, &got)
	c := quickPlanClient(srv)
	priv, _ := makePlanKey(t)

	if _, err := c.ShipPlan(context.Background(), ShipPlanArgs{
		RunID:      "r",
		StageID:    "s",
		Plan:       []byte(`{"plan_version":"standard_v1"}`),
		PrivateKey: priv,
	}); err != nil {
		t.Fatalf("ShipPlan: %v", err)
	}
	if got != "" {
		t.Errorf("expected no reachability header, got %q", got)
	}
}

// TestShipPlan_ReachabilityHeader_ReducedWhenOversized asserts the
// maxReachabilityHeaderBytes handling (#2056 fixup): a VALID sweep whose
// violation list overflows the header budget is NOT discarded wholesale.
// Instead a REDUCED payload ships — the full per-phase counts plus the largest
// violation prefix that fits — so the operator still gets the per-phase counts
// and named cross-boundary violations for exactly the leaky partitions the
// advisory exists to flag. The plan upload still succeeds regardless.
func TestShipPlan_ReachabilityHeader_ReducedWhenOversized(t *testing.T) {
	var got string
	srv := reachCaptureServer(t, &got)
	c := quickPlanClient(srv)
	priv, _ := makePlanKey(t)

	// Build a result whose JSON exceeds maxReachabilityHeaderBytes via many
	// violations, but with real per-phase counts that MUST survive the trim.
	big := &reachability.Result{
		Available: true,
		Phases: []reachability.PhaseResult{
			{Index: 0, Title: "slice 1", DeclaredCount: 3, DerivedCount: 5},
			{Index: 1, Title: "slice 2", DeclaredCount: 4, DerivedCount: 4},
		},
	}
	for i := 0; i < 2000; i++ {
		big.Violations = append(big.Violations, reachability.Violation{
			Kind:    reachability.KindConstructionSite,
			Symbol:  strings.Repeat("S", 32),
			DefFile: "some/long/path/to/a/definition/file.go",
			UseFile: "another/long/path/to/a/use/site/file.go",
		})
	}

	wire := reachabilityHeaderValue(big)
	if wire == "" {
		t.Fatal("oversized result must ship a reduced header, not be discarded")
	}
	if len(wire) > maxReachabilityHeaderBytes {
		t.Fatalf("reduced header exceeds cap: %d > %d", len(wire), maxReachabilityHeaderBytes)
	}
	var decoded reachability.Result
	if err := json.Unmarshal([]byte(wire), &decoded); err != nil {
		t.Fatalf("reduced header is not valid JSON: %v", err)
	}
	if !decoded.Available {
		t.Error("reduced header dropped Available")
	}
	if len(decoded.Phases) != len(big.Phases) {
		t.Errorf("reduced header dropped per-phase counts: got %d phases, want %d",
			len(decoded.Phases), len(big.Phases))
	}
	if got, want := decoded.Phases[0].DerivedCount, big.Phases[0].DerivedCount; got != want {
		t.Errorf("reduced header altered a per-phase count: DerivedCount = %d, want %d", got, want)
	}
	if len(decoded.Violations) == 0 {
		t.Error("reduced header must retain at least one named violation")
	}
	if len(decoded.Violations) >= len(big.Violations) {
		t.Errorf("reduced header did not trim violations: got %d, want < %d",
			len(decoded.Violations), len(big.Violations))
	}

	res, err := c.ShipPlan(context.Background(), ShipPlanArgs{
		RunID:        "r",
		StageID:      "s",
		Plan:         []byte(`{"plan_version":"standard_v1"}`),
		PrivateKey:   priv,
		Reachability: big,
	})
	if err != nil {
		t.Fatalf("ShipPlan must still succeed with an oversized advisory: %v", err)
	}
	if res == nil {
		t.Fatal("expected a successful plan ship")
	}
	if got != wire {
		t.Errorf("shipped header = %q, want the reduced value %q", got, wire)
	}
}

// TestFetchPrompt_DecodesDiffCoverage is the wire-contract pin for the
// workflow-v1.6 `diff_coverage` config (#1888 condition 3). The body below
// spells the field names EXACTLY as the backend's promptResponse /
// diffCoverageConfig emit them, so a tag drift on either side fails here
// rather than at runtime.
//
// This failure mode is uniquely dangerous: a drift makes the runner decode
// nil, run no coverage command, and emit no evidence — and the gate then
// reports nothing wrong because it never ran. Every other test on both
// sides passes through that silence, which is why the contract is asserted
// against literal JSON rather than by handing structs across.
func TestFetchPrompt_DecodesDiffCoverage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"diff_coverage": {
			"command": "make coverage",
			"report_path": "coverage.lcov",
			"format": "lcov",
			"min_new_line_coverage": 85,
			"base_ref": "release"
		}
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID:    "stage-abc",
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.DiffCoverage == nil {
		t.Fatal("DiffCoverage = nil — the backend's json field names did not decode; the gate would silently never run")
	}
	want := DiffCoverageConfig{
		Command:            "make coverage",
		ReportPath:         "coverage.lcov",
		Format:             "lcov",
		MinNewLineCoverage: 85,
		BaseRef:            "release",
	}
	if *got.DiffCoverage != want {
		t.Errorf("DiffCoverage = %+v, want %+v", *got.DiffCoverage, want)
	}
}

// TestFetchPrompt_DiffCoverageOptionalFieldsDecode pins that a response
// omitting the two OPTIONAL members still decodes the constraint, with
// format empty (read as lcov) and base_ref empty (the runner resolves the
// run's base branch).
func TestFetchPrompt_DiffCoverageOptionalFieldsDecode(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{
		"stage_id": "stage-abc",
		"stage_type": "implement",
		"prompt": "p",
		"prompt_hash": "h",
		"diff_coverage": {
			"command": "make coverage",
			"report_path": "coverage.lcov",
			"min_new_line_coverage": 0
		}
	}`
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "stage-abc", PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.DiffCoverage == nil {
		t.Fatal("DiffCoverage = nil, want the declared constraint")
	}
	if got.DiffCoverage.Format != "" || got.DiffCoverage.BaseRef != "" {
		t.Errorf("optional fields = format %q base_ref %q, want both empty",
			got.DiffCoverage.Format, got.DiffCoverage.BaseRef)
	}
	if got.DiffCoverage.Command != "make coverage" {
		t.Errorf("Command = %q", got.DiffCoverage.Command)
	}
}

// TestFetchPrompt_DiffCoverageOmittedWhenAbsent confirms DiffCoverage
// decodes to nil when the backend omits the field — every non-declaring
// workflow — so the runner runs no coverage command and behavior is
// byte-identical to before #1888.
func TestFetchPrompt_DiffCoverageOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	c := quickClient(srv)

	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{
		StageID: "stage-abc", PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.DiffCoverage != nil {
		t.Errorf("DiffCoverage = %+v, want nil when absent", got.DiffCoverage)
	}
}

// gateContainerGolden reads the SHARED cross-module golden
// testdata/wire/gate_container_prompt.json (E51.3 / #2136) — the SAME file the
// backend's TestGetStagePrompt_GateContainerMatchesSharedGolden asserts the
// real /prompt handler's gate_container bytes against. Fails closed.
func gateContainerGolden(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "gate_container_prompt.json"))
	if err != nil {
		t.Fatalf("read shared gate_container golden: %v", err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(b, &members); err != nil {
		t.Fatalf("decode shared gate_container golden: %v", err)
	}
	return members
}

// TestFetchPrompt_DecodesGateContainerSharedGolden pins the DECODE side of the
// gate_container contract (E51.3 / #2136): each shared-golden member, served as
// the prompt's gate_container, decodes into GateContainerConfig with every
// field populated as the backend emitted it, and re-marshals BYTE-EQUAL to the
// member. A tag rename here loses the field on decode (re-marshal differs); a
// rename on the backend reddens the backend's emit test against the same bytes.
func TestFetchPrompt_DecodesGateContainerSharedGolden(t *testing.T) {
	golden := gateContainerGolden(t)
	want := map[string]GateContainerConfig{
		"stage_image": {
			Image:  "ghcr.io/kuhlman-labs/fishhawk-gate@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Source: "stage",
		},
		"workflow_build": {Dockerfile: "build/gate/Dockerfile", Context: "build/gate", Source: "workflow"},
	}
	if len(golden) != len(want) {
		t.Fatalf("golden members = %d, want %d (a member without a decode case is unpinned)", len(golden), len(want))
	}
	for member, wantCfg := range want {
		t.Run(member, func(t *testing.T) {
			raw, ok := golden[member]
			if !ok {
				t.Fatalf("golden has no member %q", member)
			}
			fb, srv := newFakeBackend(t)
			priv, _ := makeKey(t, fb)
			fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h","gate_container":` + string(raw) + `}`
			got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
			if err != nil {
				t.Fatalf("FetchPrompt: %v", err)
			}
			if got.GateContainer == nil {
				t.Fatal("GateContainer = nil — the backend's json field names did not decode; the declared image would be silently ignored")
			}
			if *got.GateContainer != wantCfg {
				t.Fatalf("GateContainer = %+v, want %+v", *got.GateContainer, wantCfg)
			}
			reenc, err := json.Marshal(got.GateContainer)
			if err != nil {
				t.Fatalf("re-marshal: %v", err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, raw); err != nil {
				t.Fatalf("compact golden member: %v", err)
			}
			if !bytes.Equal(reenc, compact.Bytes()) {
				t.Fatalf("re-marshalled GateContainer = %s\nwant shared golden %s", reenc, compact.Bytes())
			}
		})
	}
}

// TestFetchPrompt_GateContainerOmittedWhenAbsent confirms GateContainer
// decodes to nil when the backend omits the key — every workflow declaring no
// gate_container — so the runner keeps FISHHAWK_GATE_IMAGE and its fallback.
func TestFetchPrompt_GateContainerOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.GateContainer != nil {
		t.Errorf("GateContainer = %+v, want nil when absent", got.GateContainer)
	}
}

// TestShipPullRequest_ScopeParkGoldenBytes pins BOTH park wire shapes as GOLDEN
// BYTES (#2501). The scope-only case is the regression guard: adding the
// omitempty tag to MissingPaths plus a new UnsatisfiedAssertions field must
// leave a pre-#2501 park's signed body byte-identical. The assertion-only case
// pins the new shape: the lowercase type/path/literal keys, and NO missing_paths
// key at all (an accidental non-omitempty tag would ship `"missing_paths":null`
// and is caught here).
func TestShipPullRequest_ScopeParkGoldenBytes(t *testing.T) {
	shipPark := func(t *testing.T, args ShipPullRequestArgs) string {
		t.Helper()
		var receivedBody []byte
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
			receivedBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ShipPullRequestResult{ID: "art-1"})
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
		_, priv, _ := ed25519.GenerateKey(nil)
		args.PrivateKey = priv
		if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		return string(receivedBody)
	}

	// Scope-only park: byte-identical to the pre-#2501 body.
	scopeOnly := shipPark(t, ShipPullRequestArgs{
		RunID:        "run-abc",
		StageID:      "stage-xyz",
		Outcome:      "scope_park",
		Branch:       "fishhawk/run-abc/stage-xyz",
		HeadSHA:      "deadbeef",
		BaseSHA:      "feedface",
		TreeSHA:      "treesha1",
		MissingPaths: []string{"backend/internal/run/run.go"},
	})
	wantScopeOnly := `{"outcome":"scope_park","branch":"fishhawk/run-abc/stage-xyz","head_sha":"deadbeef","base_sha":"feedface","verified_tree_sha":"treesha1","missing_paths":["backend/internal/run/run.go"]}`
	if scopeOnly != wantScopeOnly {
		t.Errorf("scope-only park body drifted from the pre-#2501 bytes:\n got: %s\nwant: %s", scopeOnly, wantScopeOnly)
	}

	// Assertion-only park: unsatisfied_assertions present, missing_paths ABSENT.
	assertionOnly := shipPark(t, ShipPullRequestArgs{
		RunID:   "run-abc",
		StageID: "stage-xyz",
		Outcome: "scope_park",
		Branch:  "fishhawk/run-abc/stage-xyz",
		HeadSHA: "deadbeef",
		BaseSHA: "feedface",
		TreeSHA: "treesha1",
		UnsatisfiedAssertions: []BindingAssertionReport{
			{Type: "file_contains", Path: "backend/internal/run/run.go", Literal: "UnsatisfiedAssertion"},
		},
	})
	wantAssertionOnly := `{"outcome":"scope_park","branch":"fishhawk/run-abc/stage-xyz","head_sha":"deadbeef","base_sha":"feedface","verified_tree_sha":"treesha1","unsatisfied_assertions":[{"type":"file_contains","path":"backend/internal/run/run.go","literal":"UnsatisfiedAssertion"}]}`
	if assertionOnly != wantAssertionOnly {
		t.Errorf("assertion-only park body:\n got: %s\nwant: %s", assertionOnly, wantAssertionOnly)
	}
	if strings.Contains(assertionOnly, `"missing_paths"`) {
		t.Errorf("an assertion-only park must omit missing_paths entirely: %s", assertionOnly)
	}
}

// --- RunState (#2545) ---
//
// Mirrors the RunLineageComplete table above: every branch of the read the
// runner's lineage-lock reclaim depends on, including the two shapes that must
// degrade to "unknown → refuse" rather than to a wrong answer.

func TestRunState_ReturnsState(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{"id":"r","state":"cancelled"}`)
	state, err := c.RunState(context.Background(), "run-abc")
	if err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" {
		t.Errorf("state = %q, want cancelled", state)
	}
}

// TestRunState_FieldAbsent asserts a response with no `state` returns the empty
// string and NO error — the caller treats "" as UNKNOWN and refuses to evict,
// which is the fail-closed posture. Returning an error here would be
// indistinguishable from a transport failure and lose that distinction.
func TestRunState_FieldAbsent(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{"id":"r","lineage_complete":false}`)
	state, err := c.RunState(context.Background(), "run-abc")
	if err != nil {
		t.Fatal(err)
	}
	if state != "" {
		t.Errorf("state = %q, want empty when the field is absent", state)
	}
}

func TestRunState_UndecodableBody(t *testing.T) {
	c := runLineageServer(t, http.StatusOK, `{not json`)
	if _, err := c.RunState(context.Background(), "run-abc"); err == nil {
		t.Error("want a decode error on an undecodable body")
	}
}

func TestRunState_NotFound(t *testing.T) {
	c := runLineageServer(t, http.StatusNotFound, `{"error":"run_not_found"}`)
	if _, err := c.RunState(context.Background(), "run-abc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestRunState_NonSuccessStatus(t *testing.T) {
	c := runLineageServer(t, http.StatusInternalServerError, `{"error":"boom"}`)
	if _, err := c.RunState(context.Background(), "run-abc"); err == nil {
		t.Error("want an error on a 500")
	}
}

func TestRunState_RejectsEmptyRunID(t *testing.T) {
	c := New("http://unused")
	if _, err := c.RunState(context.Background(), ""); err == nil {
		t.Errorf("want error on empty run id")
	}
}

// TestShipPullRequest_BuildRequiredScopeParkGoldenBytes is the #2548 sibling of
// TestShipPullRequest_ScopeParkGoldenBytes. Two assertions, both load-bearing:
//
// (u1) a park WITHOUT build-required paths ships a body byte-identical to the
// pre-#2548 bytes — the omitempty pin. The park body is SIGNED, so a
// non-omitempty tag shipping `"build_required_paths":null` would change every
// existing signature and content hash.
//
// (u2) a build-required park round-trips the paths under the exact wire key the
// backend's scope_park decode struct expects; a tag drift silently empties the
// payload the operator reads before deciding.
func TestShipPullRequest_BuildRequiredScopeParkGoldenBytes(t *testing.T) {
	shipPark := func(t *testing.T, args ShipPullRequestArgs) string {
		t.Helper()
		var receivedBody []byte
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
			receivedBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ShipPullRequestResult{ID: "art-1"})
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
		_, priv, _ := ed25519.GenerateKey(nil)
		args.PrivateKey = priv
		if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		return string(receivedBody)
	}

	// (u1) No build-required paths → byte-identical to the pre-#2548 body.
	scopeOnly := shipPark(t, ShipPullRequestArgs{
		RunID:        "run-abc",
		StageID:      "stage-xyz",
		Outcome:      "scope_park",
		Branch:       "fishhawk/run-abc/stage-xyz",
		HeadSHA:      "deadbeef",
		BaseSHA:      "feedface",
		TreeSHA:      "treesha1",
		MissingPaths: []string{"backend/internal/run/run.go"},
	})
	wantScopeOnly := `{"outcome":"scope_park","branch":"fishhawk/run-abc/stage-xyz","head_sha":"deadbeef","base_sha":"feedface","verified_tree_sha":"treesha1","missing_paths":["backend/internal/run/run.go"]}`
	if scopeOnly != wantScopeOnly {
		t.Errorf("a park without build-required paths must be byte-identical to the pre-#2548 body:\n got: %s\nwant: %s", scopeOnly, wantScopeOnly)
	}
	if strings.Contains(scopeOnly, `"build_required_paths"`) {
		t.Errorf("omitempty violated — the key must be absent entirely: %s", scopeOnly)
	}

	// (u2) Build-required-only park: the new key present, the older two absent.
	buildRequired := shipPark(t, ShipPullRequestArgs{
		RunID:              "run-abc",
		StageID:            "stage-xyz",
		Outcome:            "scope_park",
		Branch:             "fishhawk/run-parent/slice-0",
		HeadSHA:            "deadbeef",
		BaseSHA:            "feedface",
		TreeSHA:            "treesha1",
		BuildRequiredPaths: []string{"backend/internal/server/prompt.go"},
	})
	wantBuildRequired := `{"outcome":"scope_park","branch":"fishhawk/run-parent/slice-0","head_sha":"deadbeef","base_sha":"feedface","verified_tree_sha":"treesha1","build_required_paths":["backend/internal/server/prompt.go"]}`
	if buildRequired != wantBuildRequired {
		t.Errorf("build-required park body:\n got: %s\nwant: %s", buildRequired, wantBuildRequired)
	}
	if strings.Contains(buildRequired, `"missing_paths"`) || strings.Contains(buildRequired, `"unsatisfied_assertions"`) {
		t.Errorf("a build-required-only park must omit the other two shortfall keys: %s", buildRequired)
	}
}

// TestShipAcceptance_UnknownEffectiveVerdictFieldIgnored pins the deployed-
// consumer compatibility claim for the backend's additive
// acceptanceResponse.effective_verdict (#2581): ShipAcceptance decodes the
// 201 body with a plain json.Decoder and does NOT call DisallowUnknownFields, so
// an unknown field is IGNORED and the known fields still decode. Without that
// property a deployed runner would fail category-B the moment the backend began
// recording a neutralized verdict. This is the test that fails if the decoder
// ever tightens.
func TestShipAcceptance_UnknownEffectiveVerdictFieldIgnored(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.body = `{"id":"00000000-0000-0000-0000-000000000ccc","stage_id":"stage-xyz",` +
		`"content_hash":"abc","verdict":"failed","failure_mode":"assertion_fail",` +
		`"effective_verdict":"passed","idempotent":false}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	res, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"failed","failure_mode":"assertion_fail"}`),
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptance rejected a body carrying the additive effective_verdict field: %v", err)
	}
	if res.Verdict != "failed" || res.FailureMode != "assertion_fail" {
		t.Errorf("decoded verdict/failure_mode = %q/%q, want failed/assertion_fail", res.Verdict, res.FailureMode)
	}
	if res.Idempotent {
		t.Error("Idempotent = true, want false")
	}
}

// --- Held-commit PR text on the park / checkpoint reports (#2570) ---
//
// The runner captures the agent-authored PR title + body at park / checkpoint
// time so a held-commit RESUME opens a real pull request instead of the
// `chore: fishhawk implement stage <id>` placeholder. Three things have to hold:
// the legacy bodies stay byte-identical when the text is absent, the text is
// clamped, and — the control this change adds — the MARSHALLED body stays under
// the backend's 32 KiB cap so the report can never 413 and strand the stage.

// shipAndCapture POSTs args through the real ShipPullRequest against a fake
// backend and returns the exact request bytes the backend received.
func shipAndCapture(t *testing.T, args ShipPullRequestArgs) string {
	t.Helper()
	var receivedBody []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		receivedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPullRequestResult{ID: "art-1"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	_, priv, _ := ed25519.GenerateKey(nil)
	args.PrivateKey = priv
	if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	return string(receivedBody)
}

// TestFailureBody_ByteIdenticalWithoutPRText pins m8: with the PR text absent —
// every pre-#2570 shape — the failure body marshals BYTE-IDENTICALLY to today,
// both on a pre-push failure (no checkpoint at all) and on a checkpoint-bearing
// one. Every signature and content hash over those bytes is therefore unchanged.
func TestFailureBody_ByteIdenticalWithoutPRText(t *testing.T) {
	prePush := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "failed", Category: "B", Reason: "verify gate failed",
	})
	wantPrePush := `{"outcome":"failed","category":"B","reason":"verify gate failed"}`
	if prePush != wantPrePush {
		t.Errorf("pre-push failure body drifted:\n got: %s\nwant: %s", prePush, wantPrePush)
	}

	checkpointed := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "failed", Category: "C", Reason: "open PR: 502",
		Branch: "fishhawk/run-abc/stage-xyz", HeadSHA: "deadbeef",
		BaseSHA: "feedface", TreeSHA: "treesha1",
	})
	wantCheckpointed := `{"outcome":"failed","category":"C","reason":"open PR: 502",` +
		`"branch":"fishhawk/run-abc/stage-xyz","head_sha":"deadbeef",` +
		`"base_sha":"feedface","verified_tree_sha":"treesha1"}`
	if checkpointed != wantCheckpointed {
		t.Errorf("checkpoint failure body drifted:\n got: %s\nwant: %s", checkpointed, wantCheckpointed)
	}
	for _, got := range []string{prePush, checkpointed} {
		if strings.Contains(got, `"title"`) || strings.Contains(got, `"body"`) {
			t.Errorf("a report with no PR text must omit both keys entirely: %s", got)
		}
	}
}

// TestParkBody_ByteIdenticalWithoutPRText is the park sibling of the above.
func TestParkBody_ByteIdenticalWithoutPRText(t *testing.T) {
	got := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "scope_park", Branch: "fishhawk/run-abc/stage-xyz",
		HeadSHA: "deadbeef", BaseSHA: "feedface", TreeSHA: "treesha1",
		MissingPaths: []string{"backend/internal/run/run.go"},
	})
	want := `{"outcome":"scope_park","branch":"fishhawk/run-abc/stage-xyz","head_sha":"deadbeef",` +
		`"base_sha":"feedface","verified_tree_sha":"treesha1",` +
		`"missing_paths":["backend/internal/run/run.go"]}`
	if got != want {
		t.Errorf("park body drifted from the pre-#2570 bytes:\n got: %s\nwant: %s", got, want)
	}
}

// TestShipPullRequest_CarriesPRText: the happy path — the text the runner
// captured reaches the backend on both report kinds, under the wire tags the
// backend's existing success-artifact decode already declares.
func TestShipPullRequest_CarriesPRText(t *testing.T) {
	park := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "scope_park", Branch: "b", HeadSHA: "h", BaseSHA: "base", TreeSHA: "t",
		MissingPaths: []string{"a.go"},
		PRTitle:      "feat(server): carry PR text across a resume",
		PRBody:       "## Summary\n\n- does the thing\n\nCloses #2570",
	})
	if !strings.Contains(park, `"title":"feat(server): carry PR text across a resume"`) {
		t.Errorf("park body lost the PR title: %s", park)
	}
	if !strings.Contains(park, `"body":"## Summary`) {
		t.Errorf("park body lost the PR body: %s", park)
	}

	failed := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "failed", Category: "C", Reason: "open PR: 502",
		Branch: "b", HeadSHA: "h", BaseSHA: "base", TreeSHA: "t",
		PRTitle: "feat(server): carry PR text across a resume",
		PRBody:  "## Summary\n\n- does the thing",
	})
	if !strings.Contains(failed, `"title":"feat(server): carry PR text across a resume"`) ||
		!strings.Contains(failed, `"body":"## Summary`) {
		t.Errorf("checkpoint failure body lost the PR text: %s", failed)
	}
}

// TestShipPullRequest_ClampsPRText: the two nominal clamps. Both fields are
// bounded even when the marshalled envelope would have fit anyway, so the wire
// shape does not depend on how large the reason happens to be.
func TestShipPullRequest_ClampsPRText(t *testing.T) {
	got := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "scope_park", Branch: "b", HeadSHA: "h", BaseSHA: "base", TreeSHA: "t",
		MissingPaths: []string{"a.go"},
		PRTitle:      strings.Repeat("t", MaxHeldCommitPRTitleBytes+500),
		PRBody:       strings.Repeat("b", MaxHeldCommitPRBodyBytes+5000),
	})
	var decoded struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("unmarshal park body: %v", err)
	}
	if len(decoded.Title) != MaxHeldCommitPRTitleBytes {
		t.Errorf("title len = %d, want the clamp %d", len(decoded.Title), MaxHeldCommitPRTitleBytes)
	}
	if len(decoded.Body) != MaxHeldCommitPRBodyBytes {
		t.Errorf("body len = %d, want the clamp %d", len(decoded.Body), MaxHeldCommitPRBodyBytes)
	}
}

// TestClampRunes_NeverSplitsARune: the clamp cuts back to a rune boundary, so
// truncation cannot emit invalid UTF-8 — which encoding/json would replace with
// a THREE-byte U+FFFD per bad byte, growing the payload the clamp bounds.
func TestClampRunes_NeverSplitsARune(t *testing.T) {
	// "☃" is three bytes; a 4-byte budget must keep exactly one snowman.
	s := strings.Repeat("☃", 4)
	got := clampRunes(s, 4)
	if got != "☃" {
		t.Errorf("clampRunes(4 snowmen, 4) = %q, want one snowman", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("clampRunes produced invalid UTF-8: %q", got)
	}
	if got := clampRunes("abc", 10); got != "abc" {
		t.Errorf("a string already under the cap must round-trip byte-identically, got %q", got)
	}
	if got := clampRunes("abc", 0); got != "" {
		t.Errorf("a non-positive cap must empty the string, got %q", got)
	}
}

// TestShipPullRequest_FailureBodyBudgetUnderCap is m5, and the counterfactual
// vehicle for the size-budget control.
//
// IT MUST CATCH THE ESCAPE-EXPANSION FAILURE MODE, so the fixtures are built
// from characters that GROW under Go's encoding/json — `<`, `>` and `&` each
// become a six-byte `<`-style escape, a backslash doubles, and a control
// character expands to `\uXXXX`. A strings.Repeat("a", …) fixture would prove
// nothing: it marshals one byte per byte, so a raw-length budget would pass it
// while still shipping a 4x-oversized body in production.
//
// The inputs are seeded BY CONSTRUCTION — sized past the cap directly, never by
// calling the clamp inside this test's own setup — so deleting the control lands
// the RED on the size assertion rather than on fixture setup.
func TestShipPullRequest_FailureBodyBudgetUnderCap(t *testing.T) {
	// Every rune here expands under encoding/json: 6 bytes for `<`, `>`, `&` and
	// the control character, 2 for the backslash.
	expanding := strings.Repeat("<>&\\\x01", 20*1024) // 100 KiB raw, ~520 KiB escaped
	rawReason := strings.Repeat("<&", 40*1024)        // 80 KiB raw, ~480 KiB escaped

	body := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "failed", Category: "B", Reason: rawReason,
		Branch: "fishhawk/run-abc/stage-xyz", HeadSHA: "deadbeef",
		BaseSHA: "feedface", TreeSHA: "treesha1",
		PRTitle: expanding, PRBody: expanding,
	})

	// THE assertion: the bytes that actually reached the backend fit the cap, so
	// the report cannot 413 body_too_large and strand the stage in `running`.
	if len(body) > MaxPullRequestReportBytes {
		t.Errorf("marshalled failure body = %d bytes, want <= %d (a 413 here strands the implement stage)",
			len(body), MaxPullRequestReportBytes)
	}
	// The report must still be a decodable, checkpoint-bearing failure — a body
	// shrunk into uselessness would pass the size check and lose the recovery.
	var decoded struct {
		Outcome  string `json:"outcome"`
		Category string `json:"category"`
		Reason   string `json:"reason"`
		HeadSHA  string `json:"head_sha"`
		Branch   string `json:"branch"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("shrunk failure body is not valid JSON: %v", err)
	}
	if decoded.Outcome != "failed" || decoded.Category != "B" {
		t.Errorf("shrunk body lost its discriminators: %+v", decoded)
	}
	if decoded.HeadSHA != "deadbeef" || decoded.Branch != "fishhawk/run-abc/stage-xyz" {
		t.Errorf("shrinking must never drop the checkpoint coordinates: %+v", decoded)
	}
	if decoded.Reason == "" {
		t.Error("shrinking must leave the operator some failure reason")
	}
}

// TestShipPullRequest_ParkBodyBudgetUnderCap is the park sibling of m5.
func TestShipPullRequest_ParkBodyBudgetUnderCap(t *testing.T) {
	expanding := strings.Repeat("<>&\\\x01", 20*1024)
	body := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "scope_park", Branch: "b", HeadSHA: "h", BaseSHA: "base", TreeSHA: "t",
		MissingPaths: []string{"backend/internal/run/run.go"},
		PRTitle:      expanding, PRBody: expanding,
	})
	if len(body) > MaxPullRequestReportBytes {
		t.Errorf("marshalled park body = %d bytes, want <= %d", len(body), MaxPullRequestReportBytes)
	}
	var decoded struct {
		Outcome      string   `json:"outcome"`
		MissingPaths []string `json:"missing_paths"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("shrunk park body is not valid JSON: %v", err)
	}
	if decoded.Outcome != "scope_park" || len(decoded.MissingPaths) != 1 {
		t.Errorf("shrinking must never drop the park's own payload: %+v", decoded)
	}
}

// TestShipPullRequest_EscapeHeavyBodyKeepsNarrative is the counterfactual vehicle
// for the truncate-before-dropping control (#2570 fix-up).
//
// THE FAILURE MODE IT CATCHES: an agent narrative whose ESCAPED form overshoots
// the request budget was dropped wholesale, so the resume fell back to a
// synthesized description even though a fitting prefix of the real `## Summary`
// was available. The fixture is deliberately escape-heavy — `<` and `&` each
// marshal to six bytes — so the clamped 8 KiB body is ~49 KiB on the wire and the
// truncation rung is the one that runs. Both halves are asserted: the bytes fit
// the 32 KiB cap AND the narrative survived.
func TestShipPullRequest_EscapeHeavyBodyKeepsNarrative(t *testing.T) {
	narrative := "## Summary\n\n- Rewrote " + strings.Repeat("<&", 6*1024)

	body := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Outcome: "failed", Category: "B", Reason: "verify failed",
		Branch: "fishhawk/run-abc/stage-xyz", HeadSHA: "deadbeef",
		BaseSHA: "feedface", TreeSHA: "treesha1",
		PRTitle: "feat(server): open a real PR on a resume", PRBody: narrative,
	})

	if len(body) > MaxPullRequestReportBytes {
		t.Errorf("marshalled failure body = %d bytes, want <= %d", len(body), MaxPullRequestReportBytes)
	}
	var decoded struct {
		Title  string `json:"title"`
		PRBody string `json:"body"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("shrunk failure body is not valid JSON: %v", err)
	}
	if !strings.HasPrefix(decoded.PRBody, "## Summary\n\n- Rewrote <&") {
		t.Errorf("escape-heavy narrative must survive as a prefix, not be dropped; got %.40q", decoded.PRBody)
	}
	if !strings.HasSuffix(decoded.PRBody, heldCommitPRBodyTruncationMarker) {
		t.Errorf("a truncated body must carry the marker, got %.60q", decoded.PRBody)
	}
	if decoded.Title == "" {
		t.Error("the recovered title must survive when only the body needed shrinking")
	}
}

// TestShrinkFailureBodyFields_Ladder walks the rungs the end-to-end tests above
// cannot reach individually, including the last two: shrinking the reason BELOW
// MinFailureReportReasonBytes, and the shrink-exhausted false return.
func TestShrinkFailureBodyFields_Ladder(t *testing.T) {
	t.Run("fits after the nominal clamps", func(t *testing.T) {
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B", Reason: "short",
			HeldCommitPRText: HeldCommitPRText{Title: "t", PRBody: "body"},
		}
		if !shrinkFailureBodyFields(b, MaxPullRequestReportBytes) {
			t.Fatal("a tiny body must fit")
		}
		if b.Reason != "short" || b.Title != "t" || b.PRBody != "body" {
			t.Errorf("a fitting body must not be shrunk: %+v", b)
		}
	})

	t.Run("reason yields to its floor before the PR text is dropped", func(t *testing.T) {
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B",
			Reason:           strings.Repeat("r", MaxFailureReportReasonBytes),
			HeldCommitPRText: HeldCommitPRText{Title: "keep-me", PRBody: strings.Repeat("b", MaxHeldCommitPRBodyBytes)},
		}
		if !shrinkFailureBodyFields(b, MaxPullRequestReportBytes) {
			t.Fatal("must fit by yielding the reason")
		}
		if b.Title != "keep-me" || b.PRBody == "" {
			t.Errorf("the reason must yield before the PR text is dropped: title=%q bodyLen=%d", b.Title, len(b.PRBody))
		}
		if len(b.Reason) < MinFailureReportReasonBytes {
			t.Errorf("reason shrank below its floor too early: %d", len(b.Reason))
		}
	})

	t.Run("PR body TRUNCATES before it is dropped", func(t *testing.T) {
		// An escaping reason at the floor plus an escaping PR body: the reason
		// cannot yield further, but a PREFIX of the narrative still fits, so the
		// body must be truncated rather than deleted (#2570 fix-up).
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B",
			Reason: strings.Repeat("<", MinFailureReportReasonBytes),
			HeldCommitPRText: HeldCommitPRText{
				Title:  strings.Repeat("<", MaxHeldCommitPRTitleBytes),
				PRBody: "## Summary\n\n" + strings.Repeat("<", MaxHeldCommitPRBodyBytes),
			},
		}
		if !shrinkFailureBodyFields(b, MaxPullRequestReportBytes) {
			t.Fatal("must fit by truncating the PR body")
		}
		if !strings.HasPrefix(b.PRBody, "## Summary") {
			t.Errorf("the agent narrative must survive as a prefix, got %.40q", b.PRBody)
		}
		if !strings.HasSuffix(b.PRBody, heldCommitPRBodyTruncationMarker) {
			t.Errorf("a truncated body must say so, got %.40q", b.PRBody)
		}
		if b.Reason == "" {
			t.Error("the reason must survive when truncating the PR body is enough")
		}
		if got, _ := json.Marshal(b); len(got) > MaxPullRequestReportBytes {
			t.Errorf("marshalled = %d bytes, want <= %d", len(got), MaxPullRequestReportBytes)
		}
	})

	t.Run("PR text is dropped when no fitting prefix remains", func(t *testing.T) {
		// The same shape against a cap that leaves less room than the retained-text
		// floor: truncation cannot help, so the body and then the title must go.
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B",
			Reason: strings.Repeat("<", MinFailureReportReasonBytes),
			HeldCommitPRText: HeldCommitPRText{
				Title:  strings.Repeat("<", MaxHeldCommitPRTitleBytes),
				PRBody: strings.Repeat("<", MaxHeldCommitPRBodyBytes),
			},
		}
		// The floor's own escaped cost (512 `<` → 3072 bytes) exceeds what this cap
		// leaves after the floored reason and the clamped title.
		if !shrinkFailureBodyFields(b, 27*1024) {
			t.Fatal("must fit by dropping the PR text")
		}
		if b.PRBody != "" {
			t.Errorf("the PR body must be dropped, got %d bytes", len(b.PRBody))
		}
		if b.Reason == "" {
			t.Error("the reason must survive when dropping the PR text is enough")
		}
	})

	t.Run("reason shrinks BELOW its floor when the cap demands it", func(t *testing.T) {
		// No PR text to drop and an escaping reason that is still over at the
		// floor, so the only remaining rung is to go below it.
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B",
			Reason: strings.Repeat("<", MinFailureReportReasonBytes*2),
		}
		if !shrinkFailureBodyFields(b, MinFailureReportReasonBytes) {
			t.Fatal("must fit by shrinking the reason below its floor")
		}
		if len(b.Reason) >= MinFailureReportReasonBytes {
			t.Errorf("reason = %d bytes, want below the %d floor", len(b.Reason), MinFailureReportReasonBytes)
		}
		if got, _ := json.Marshal(b); len(got) > MinFailureReportReasonBytes {
			t.Errorf("marshalled = %d bytes, want <= %d", len(got), MinFailureReportReasonBytes)
		}
	})

	t.Run("shrink exhausted returns false", func(t *testing.T) {
		// A cap smaller than the empty-field envelope itself: no rung can help, so
		// the ladder must report failure rather than silently claim a fit.
		b := &pullRequestFailureBody{
			Outcome: "failed", Category: "B", Reason: strings.Repeat("x", 100),
		}
		if shrinkFailureBodyFields(b, 4) {
			t.Fatal("a cap below the empty envelope must report shrink-exhausted")
		}
		if b.Reason != "" {
			t.Errorf("the exhausted ladder must have emptied every yielding field, reason = %q", b.Reason)
		}
	})
}

// TestShrinkHeldCommitPRBody covers the truncation helper's own edge branches:
// an envelope that already fits is left byte-identical, and one where not even
// the retained-text floor fits reports false with the original restored, so the
// caller's drop rung sees exactly what it was handed.
func TestShrinkHeldCommitPRBody(t *testing.T) {
	t.Run("already fits", func(t *testing.T) {
		b := &pullRequestFailureBody{Outcome: "failed", HeldCommitPRText: HeldCommitPRText{PRBody: "## Summary"}}
		if !shrinkHeldCommitPRBody(b, &b.PRBody, MaxPullRequestReportBytes) {
			t.Fatal("a tiny body must fit")
		}
		if b.PRBody != "## Summary" {
			t.Errorf("a fitting body must not be touched, got %q", b.PRBody)
		}
	})

	t.Run("no fitting prefix restores the original", func(t *testing.T) {
		original := strings.Repeat("<", 4*1024)
		b := &pullRequestFailureBody{Outcome: "failed", HeldCommitPRText: HeldCommitPRText{PRBody: original}}
		if shrinkHeldCommitPRBody(b, &b.PRBody, 64) {
			t.Fatal("a cap below the retained-text floor must report no fit")
		}
		if b.PRBody != original {
			t.Errorf("a failed truncation must restore the original for the caller's drop rung")
		}
	})
}

// TestShrinkParkBodyFields_Ladder is the park sibling, including its own
// exhausted-return rung.
func TestShrinkParkBodyFields_Ladder(t *testing.T) {
	b := &pullRequestScopeParkBody{
		Outcome: "scope_park", Branch: "b", HeadSHA: "h", BaseSHA: "base", TreeSHA: "t",
		MissingPaths:     []string{"a.go"},
		HeldCommitPRText: HeldCommitPRText{Title: strings.Repeat("<", 400), PRBody: strings.Repeat("<", 40*1024)},
	}
	if !shrinkParkBodyFields(b, MaxPullRequestReportBytes) {
		t.Fatal("must fit")
	}
	if len(b.Title) > MaxHeldCommitPRTitleBytes {
		t.Errorf("title not clamped: %d", len(b.Title))
	}
	// The park ladder truncates the body too — the shortfall lists are small, so a
	// large prefix of the narrative fits and must not be dropped.
	if b.PRBody == "" {
		t.Error("the park body must truncate to what fits, not be dropped wholesale")
	}

	// Exhausted: the shortfall payload alone exceeds the cap and is never dropped.
	over := &pullRequestScopeParkBody{
		Outcome: "scope_park", Branch: "b", HeadSHA: "h",
		MissingPaths:     []string{strings.Repeat("p", 200)},
		HeldCommitPRText: HeldCommitPRText{Title: "t", PRBody: "b"},
	}
	if shrinkParkBodyFields(over, 64) {
		t.Fatal("a cap below the park's own payload must report shrink-exhausted")
	}
	if over.Title != "" || over.PRBody != "" {
		t.Errorf("the exhausted ladder must have dropped the PR text: %+v", over)
	}
}

// TestFetchedPrompt_DecodesConflictResolutionFields feeds the BACKEND's literal
// json field names (#3202). The cross-module wire contract is by TAG, and a tag
// drift silently DISABLES the pass — the runner would decode false, take the
// ordinary implement path, and nothing would report that the pass never ran.
func TestFetchedPrompt_DecodesConflictResolutionFields(t *testing.T) {
	const body = `{
		"stage_id":"s1","stage_type":"implement","prompt":"p","prompt_hash":"h",
		"conflict_resolution":true,
		"conflict_resolution_branch":"fishhawk/run-1",
		"conflict_resolution_base_ref":"release/1.2",
		"conflict_resolution_expected_head_sha":"deadbeef"
	}`
	var got FetchedPrompt
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.ConflictResolution {
		t.Error("ConflictResolution = false, want true")
	}
	if got.ConflictResolutionBranch != "fishhawk/run-1" {
		t.Errorf("branch = %q", got.ConflictResolutionBranch)
	}
	if got.ConflictResolutionBaseRef != "release/1.2" {
		t.Errorf("base_ref = %q", got.ConflictResolutionBaseRef)
	}
	if got.ConflictResolutionExpectedHeadSHA != "deadbeef" {
		t.Errorf("expected_head_sha = %q", got.ConflictResolutionExpectedHeadSHA)
	}
}

// TestFetchedPrompt_ConflictResolutionAbsentIsOff pins the byte-identical
// default: a prompt response with none of the fields decodes to no pass.
func TestFetchedPrompt_ConflictResolutionAbsentIsOff(t *testing.T) {
	var got FetchedPrompt
	if err := json.Unmarshal([]byte(`{"stage_id":"s1","stage_type":"implement","prompt":"p","prompt_hash":"h"}`), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ConflictResolution || got.ConflictResolutionBranch != "" ||
		got.ConflictResolutionBaseRef != "" || got.ConflictResolutionExpectedHeadSHA != "" {
		t.Fatalf("absent instruction decoded as %+v, want the zero value", got)
	}
}

// TestShipPullRequest_ConflictResolutionPushedBody pins the SIGNED bytes of the
// terminal success report. The outcome string and every tag must be
// byte-identical to what the backend's closed allow-list accepts — an outcome
// outside that set is rejected, the stage never leaves `running`, and the run
// strands.
func TestShipPullRequest_ConflictResolutionPushedBody(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"a","stage_id":"s","content_hash":"c"}`))
	}))
	defer srv.Close()

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "conflict_resolution_pushed",
		Branch:  "fishhawk/run-1", HeadSHA: "merge1", BaseSHA: "pre1",
		FilesChangedCount: 2,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	for k, want := range map[string]any{
		"outcome":  "conflict_resolution_pushed",
		"branch":   "fishhawk/run-1",
		"head_sha": "merge1",
		"base_sha": "pre1",
	} {
		if got[k] != want {
			t.Errorf("body[%q] = %v, want %v", k, got[k], want)
		}
	}
	if got["files_changed_count"] != float64(2) {
		t.Errorf("files_changed_count = %v, want 2", got["files_changed_count"])
	}
}

// ---------------------------------------------------------------------------
// E72.4 / #3328: replay injection, scenario-corpus report bodies, prompt fields.
// ---------------------------------------------------------------------------

func TestInjectReplay_SetsTopLevelFieldOnly(t *testing.T) {
	body := []byte(`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"scenario:issue-101/crit-b","result":"failed"}],"notes":"n"}`)
	set := scenario.ReplaySet{Cap: 1, CorpusSize: 4, Served: 1, SampledOut: 3, Seed: "run-1",
		Scenarios: []scenario.ReplayedScenario{{ScenarioID: "scenario:issue-101/crit-b", OriginPR: 742, OriginIssue: 101, OriginRunID: "r", Path: "acceptance/scenarios/issue-101/crit-b.yaml"}}}
	out, err := InjectReplay(body, set)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &want); err != nil {
		t.Fatal(err)
	}
	replayRaw, _ := json.Marshal(set)
	var replay any
	_ = json.Unmarshal(replayRaw, &replay)
	want["replay"] = replay
	if !reflect.DeepEqual(got, want) {
		t.Errorf("InjectReplay changed more than the replay field:\n got %v\nwant %v", got, want)
	}
	// Refusals: an existing replay field, a non-object, trailing data, null.
	for name, in := range map[string][]byte{
		"already carries replay": out,
		"array":                  []byte(`[]`),
		"trailing":               []byte(`{"verdict":"passed"}{"verdict":"failed"}`),
		"null":                   []byte(`null`),
	} {
		if _, err := InjectReplay(in, set); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	// A nil Scenarios slice marshals as [] not null so the backend decodes a
	// list.
	out2, err := InjectReplay(body, scenario.ReplaySet{Cap: 0, Seed: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out2), `"scenarios":[]`) {
		t.Errorf("nil scenarios must marshal as []: %s", out2)
	}
}

// TestInjectReplay_GoldenRoundTrip: the shared golden's own body minus its
// replay field, re-injected with the golden's replay set, is JSON-equivalent
// to the golden — the runner-side half of the backend's attribution seam.
func TestInjectReplay_GoldenRoundTrip(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "acceptance_replay_verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(golden, &fields); err != nil {
		t.Fatal(err)
	}
	var set scenario.ReplaySet
	if err := json.Unmarshal(fields["replay"], &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Scenarios) != set.Served {
		t.Fatalf("golden inconsistent: %d entries, served=%d", len(set.Scenarios), set.Served)
	}
	delete(fields, "replay")
	stripped, _ := json.Marshal(fields)
	out, err := InjectReplay(stripped, set)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	_ = json.Unmarshal(out, &got)
	_ = json.Unmarshal(golden, &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("re-injected body != golden:\n got %s\nwant %s", out, golden)
	}
}

func TestShipPullRequest_AcceptanceScenarioBodies(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"x"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	retired := []scenario.RetiredEntry{{ID: "scenario:issue-101/crit-b", Reason: "behaviour replaced", RunID: "r1", PR: 742, RetiredAt: "2026-09-12T00:00:00Z"}}

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: OutcomeAcceptanceScenariosPushed,
		Branch:  "fishhawk/run-1", HeadSHA: "h", BaseSHA: "b",
		ScenarioIDs: []string{"scenario:issue-101/crit-a"}, RetiredScenarios: retired,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	for k, want := range map[string]any{"outcome": "acceptance_scenarios_pushed", "branch": "fishhawk/run-1", "head_sha": "h", "base_sha": "b"} {
		if got[k] != want {
			t.Errorf("body[%q] = %v, want %v", k, got[k], want)
		}
	}
	if ids, _ := got["scenario_ids"].([]any); len(ids) != 1 || ids[0] != "scenario:issue-101/crit-a" {
		t.Errorf("scenario_ids = %v", got["scenario_ids"])
	}
	r0, _ := got["retired"].([]any)
	if len(r0) != 1 || r0[0].(map[string]any)["reason"] != "behaviour replaced" || r0[0].(map[string]any)["pr"] != float64(742) {
		t.Errorf("retired = %v, want the full entry with its reason", got["retired"])
	}
	for _, absent := range []string{"pr_number", "title", "files_changed_count", "reason"} {
		if _, ok := got[absent]; ok {
			t.Errorf("pushed body must not carry %s", absent)
		}
	}

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: OutcomeAcceptanceScenarioRetirementDropped,
		Reason:  "persist_failed", RetiredScenarios: retired,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if got["outcome"] != "acceptance_scenario_retirement_dropped" || got["reason"] != "persist_failed" {
		t.Errorf("dropped body = %v", got)
	}
	if r0, _ := got["retired"].([]any); len(r0) != 1 || r0[0].(map[string]any)["reason"] != "behaviour replaced" {
		t.Errorf("dropped retired = %v", got["retired"])
	}
	for _, absent := range []string{"branch", "head_sha", "base_sha"} {
		if _, ok := got[absent]; ok {
			t.Errorf("dropped body must not carry %s", absent)
		}
	}
}

func TestFetchedPrompt_DecodesAcceptanceReplayFields(t *testing.T) {
	raw := `{"stage_id":"s","stage_type":"acceptance","prompt":"p","prompt_hash":"h","agent_timeout_seconds":1,
	"acceptance_run_branch":"fishhawk/run-x/stage-y","acceptance_pull_request_number":742,
	"acceptance_criteria":[{"id":"crit-a","statement":"s","verify_hint":"v","preconditions":["seed"],"drivable":true}],
	"acceptance_retired_scenarios":[{"id":"scenario:issue-101/crit-b","reason":"behaviour replaced","run_id":"r1","pr":742,"retired_at":"2026-09-12T00:00:00Z"}]}`
	var fp FetchedPrompt
	if err := json.Unmarshal([]byte(raw), &fp); err != nil {
		t.Fatal(err)
	}
	if fp.AcceptanceRunBranch != "fishhawk/run-x/stage-y" || fp.AcceptancePullRequestNumber != 742 {
		t.Errorf("branch/pr = %q/%d", fp.AcceptanceRunBranch, fp.AcceptancePullRequestNumber)
	}
	if len(fp.AcceptanceCriteria) != 1 || !fp.AcceptanceCriteria[0].Drivable || fp.AcceptanceCriteria[0].Preconditions[0] != "seed" {
		t.Errorf("criteria = %+v", fp.AcceptanceCriteria)
	}
	if len(fp.AcceptanceRetiredScenarios) != 1 || fp.AcceptanceRetiredScenarios[0].Reason != "behaviour replaced" || fp.AcceptanceRetiredScenarios[0].PR != 742 {
		t.Errorf("retired = %+v, want the full scenario.RetiredEntry", fp.AcceptanceRetiredScenarios)
	}
}

// ---- ShipAcceptanceTranscript / InjectTranscript (E72.5 / #3329) ----

type transcriptFakeBackend struct {
	mu           sync.Mutex
	status       int
	body         string
	idempotent   bool
	errCount     int
	calls        int
	receivedBody []byte
	receivedSig  string
	receivedPath string
	receivedQry  string
}

func newTranscriptFakeBackend(t *testing.T) (*transcriptFakeBackend, *httptest.Server) {
	t.Helper()
	tf := &transcriptFakeBackend{status: http.StatusCreated}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/acceptance/transcript", func(w http.ResponseWriter, r *http.Request) {
		tf.mu.Lock()
		tf.calls++
		if tf.errCount > 0 {
			tf.errCount--
			tf.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s, body, idem := tf.status, tf.body, tf.idempotent
		raw, _ := io.ReadAll(r.Body)
		tf.receivedBody = raw
		tf.receivedSig = r.Header.Get("X-Fishhawk-Signature")
		tf.receivedPath = r.URL.Path
		tf.receivedQry = r.URL.RawQuery
		tf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if (s == http.StatusCreated || s == http.StatusOK) && body == "" {
			d := sha256.Sum256(raw)
			_ = json.NewEncoder(w).Encode(ShipAcceptanceTranscriptResult{
				ID: "00000000-0000-0000-0000-000000000ddd", StageID: r.URL.Query().Get("stage_id"),
				ContentHash: hex.EncodeToString(d[:]), Idempotent: idem,
			})
		} else if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return tf, srv
}

const transcriptTestBody = `{"criteria":[{"id":"crit-a","requests":[{"method":"GET","path":"/healthz","status":200,"elapsed_ms":1}],"assertion":"200","outcome":"passed","wall_ms":1}]}`

func TestShipAcceptanceTranscript_HappyPath_Created(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	body := []byte(transcriptTestBody)
	res, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: body, PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptanceTranscript: %v", err)
	}
	if res.ID != "00000000-0000-0000-0000-000000000ddd" || res.Idempotent || res.StageID != "stage-xyz" {
		t.Errorf("result = %+v", res)
	}
	d := sha256.Sum256(body)
	if res.ContentHash != hex.EncodeToString(d[:]) {
		t.Errorf("content_hash = %q", res.ContentHash)
	}
	if !bytes.Equal(tf.receivedBody, body) || tf.receivedPath != "/v0/runs/run-abc/acceptance/transcript" || tf.receivedQry != "stage_id=stage-xyz" {
		t.Errorf("backend received path=%q query=%q body=%q", tf.receivedPath, tf.receivedQry, tf.receivedBody)
	}
	sig, err := hex.DecodeString(tf.receivedSig)
	if err != nil {
		t.Fatalf("signature not hex: %v", err)
	}
	if !ed25519.Verify(priv.Public().(ed25519.PublicKey), d[:], sig) {
		t.Error("X-Fishhawk-Signature does not verify against sha256(body)")
	}
}

func TestShipAcceptanceTranscript_Idempotent200(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.status = http.StatusOK
	tf.idempotent = true
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	res, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if err != nil || !res.Idempotent {
		t.Fatalf("res=%+v err=%v, want Idempotent=true on 200", res, err)
	}
}

func TestShipAcceptanceTranscript_Invalid400(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.status = http.StatusBadRequest
	tf.body = `{"error":{"code":"acceptance_transcript_invalid","message":"criteria[0].path: must match"}}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if !errors.Is(err, ErrAcceptanceTranscriptInvalid) {
		t.Fatalf("err = %v, want ErrAcceptanceTranscriptInvalid", err)
	}
	if tf.calls != 1 {
		t.Errorf("400 must not retry, calls = %d", tf.calls)
	}
}

func TestShipAcceptanceTranscript_PlainBadRequest_NotTyped(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.status = http.StatusBadRequest
	tf.body = `{"error":{"code":"validation_failed"}}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if err == nil || errors.Is(err, ErrAcceptanceTranscriptInvalid) {
		t.Fatalf("err = %v, want an untyped 400 error", err)
	}
}

func TestShipAcceptanceTranscript_SignatureRejected_401(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.status = http.StatusUnauthorized
	tf.body = `{"error":{"code":"signature_invalid"}}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Fatalf("err = %v, want ErrSignatureRejected", err)
	}
}

func TestShipAcceptanceTranscript_NotFound_404(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.status = http.StatusNotFound
	tf.body = `{"error":{"code":"stage_not_found"}}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestShipAcceptanceTranscript_RetriesOn5xxThenSucceeds(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.errCount = 2
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	}); err != nil {
		t.Fatalf("after transient 5xx: %v", err)
	}
	if tf.calls != 3 {
		t.Errorf("calls = %d, want 3", tf.calls)
	}
}

func TestShipAcceptanceTranscript_5xxExhaustedIsError(t *testing.T) {
	tf, srv := newTranscriptFakeBackend(t)
	tf.errCount = 100
	c := quickClient(srv)
	c.MaxRetries = 2
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(transcriptTestBody), PrivateKey: priv,
	})
	if err == nil || !strings.Contains(err.Error(), "exhausted retries") {
		t.Fatalf("err = %v", err)
	}
	if tf.calls != 3 {
		t.Errorf("calls = %d, want 3", tf.calls)
	}
}

func TestShipAcceptanceTranscript_RejectsEmptyBodyAndBadKey(t *testing.T) {
	_, srv := newTranscriptFakeBackend(t)
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{RunID: "r", StageID: "s", PrivateKey: priv}); err == nil {
		t.Error("empty body must be refused")
	}
	if _, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{RunID: "r", StageID: "s", Body: []byte("{}"), PrivateKey: []byte("short")}); err == nil {
		t.Error("bad key must be refused")
	}
}

func TestInjectTranscript_Injects(t *testing.T) {
	out, err := InjectTranscript([]byte(`{"verdict":"passed","criteria":[]}`), AcceptanceTranscriptRef{ArtifactID: "id-1", ContentHash: "h"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["transcript"]) != `{"artifact_id":"id-1","content_hash":"h"}` || string(fields["verdict"]) != `"passed"` {
		t.Errorf("out = %s", out)
	}
}

// TestInjectTranscript_RefusesExisting is the double-injection counterfactual
// vehicle: a body already carrying `transcript` is refused.
func TestInjectTranscript_RefusesExisting(t *testing.T) {
	_, err := InjectTranscript([]byte(`{"verdict":"passed","transcript":{}}`), AcceptanceTranscriptRef{ArtifactID: "id-1", ContentHash: "h"})
	if err == nil || !strings.Contains(err.Error(), "already carries a transcript field") {
		t.Fatalf("err = %v", err)
	}
}

func TestInjectTranscript_RefusesNonObjectNullAndEmptyRef(t *testing.T) {
	ref := AcceptanceTranscriptRef{ArtifactID: "id-1", ContentHash: "h"}
	for _, body := range []string{`[1]`, `null`, `{"a":1}{"b":2}`, `not json`} {
		if _, err := InjectTranscript([]byte(body), ref); err == nil {
			t.Errorf("body %q must be refused", body)
		}
	}
	if _, err := InjectTranscript([]byte(`{}`), AcceptanceTranscriptRef{}); err == nil {
		t.Error("an empty ref must be refused")
	}
}

// --- E72.11 / #3447: acceptance verdict bound + 413 classification ---------

// TestMaxAcceptanceVerdictBytesValue pins the runner's mirror of the backend
// cap. Both are plain consts in modules that cannot import each other; if this
// fails, update backend/internal/server/acceptance.go maxAcceptanceBundleBytes
// (and both READMEs) in the SAME change — the two must stay in lockstep.
func TestMaxAcceptanceVerdictBytesValue(t *testing.T) {
	if MaxAcceptanceVerdictBytes != 256*1024 {
		t.Fatalf("MaxAcceptanceVerdictBytes = %d, want 262144 — mirrors backend maxAcceptanceBundleBytes (backend/internal/server/acceptance.go); update both + runner/cmd/fishhawk-runner/README.md + backend/internal/server/README.md together", MaxAcceptanceVerdictBytes)
	}
	if AcceptanceEvidenceFieldBytes != 2048 || MinAcceptanceEvidenceFieldBytes != 128 {
		t.Fatalf("ladder consts = %d/%d, want 2048/128", AcceptanceEvidenceFieldBytes, MinAcceptanceEvidenceFieldBytes)
	}
}

// boundTestVerdict builds a verdict with n criteria rows whose prose fields
// each carry ~fieldBytes of text, plus a replay block and notes.
func boundTestVerdict(t *testing.T, n, fieldBytes int, prose string) []byte {
	t.Helper()
	type row struct {
		ID                string `json:"id"`
		Result            string `json:"result"`
		Observed          string `json:"observed"`
		Expected          string `json:"expected"`
		StepsTaken        string `json:"steps_taken"`
		ExpectationBasis  string `json:"expectation_basis"`
		ReproHandle       string `json:"repro_handle"`
		UndecidableReason string `json:"undecidable_reason,omitempty"`
	}
	fill := func() string {
		var b strings.Builder
		for b.Len() < fieldBytes {
			b.WriteString(prose)
		}
		return b.String()
	}
	rows := make([]row, n)
	for i := range rows {
		rows[i] = row{ID: fmt.Sprintf("AC%d", i+1), Result: "passed",
			Observed: fill(), Expected: fill(), StepsTaken: fill(), ExpectationBasis: fill(), ReproHandle: fill()}
		if i%5 == 0 {
			rows[i].Result = "undecidable"
			rows[i].UndecidableReason = "  could not reach " + fill()
		}
	}
	body, err := json.Marshal(map[string]any{
		"verdict":         "passed",
		"criteria":        rows,
		"target_url":      "https://preview.example.test",
		"evidence_hashes": []string{"sha256:abc"},
		"notes":           fill(),
		"replay":          scenario.ReplaySet{Scenarios: []scenario.ReplayedScenario{{ScenarioID: "scenario:issue-1/x", OriginIssue: 1, OriginRunID: "run-1", Path: "acceptance/scenarios/x.yaml"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestBoundAcceptanceVerdict_FitsIsByteIdentical(t *testing.T) {
	// Non-canonical spacing + key order: a re-marshal would change the bytes.
	body := []byte(`{"verdict": "passed",  "criteria": [{"id":"AC1","result":"passed","observed":"a & b <c>"}], "notes":"n"}`)
	out, rep, err := BoundAcceptanceVerdict(body, MaxAcceptanceVerdictBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, body) {
		t.Fatalf("under-cap body was re-marshalled:\n got %s\nwant %s", out, body)
	}
	if rep.Bounded || !rep.Fits || rep.OriginalBytes != len(body) || rep.ShippedBytes != len(body) {
		t.Fatalf("report = %+v, want Bounded=false Fits=true", rep)
	}
}

func TestBoundAcceptanceVerdict_OversizedIsBoundedUnderCap(t *testing.T) {
	body := boundTestVerdict(t, 125, 8*1024, "observed the thing & it <worked> ")
	if len(body) <= MaxAcceptanceVerdictBytes {
		t.Fatalf("fixture must be over the cap, got %d", len(body))
	}
	out, rep, err := BoundAcceptanceVerdict(body, MaxAcceptanceVerdictBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Bounded || !rep.Fits {
		t.Fatalf("report = %+v, want Bounded=true Fits=true", rep)
	}
	if len(out) > MaxAcceptanceVerdictBytes {
		t.Fatalf("bounded body = %d bytes, over cap %d", len(out), MaxAcceptanceVerdictBytes)
	}
	if rep.ShippedBytes != len(out) || rep.OriginalBytes != len(body) || rep.FieldsElided == 0 || rep.FieldCapBytes == 0 {
		t.Fatalf("report = %+v", rep)
	}
	var in, got struct {
		Verdict        string           `json:"verdict"`
		TargetURL      string           `json:"target_url"`
		EvidenceHashes []string         `json:"evidence_hashes"`
		Replay         json.RawMessage  `json:"replay"`
		Notes          string           `json:"notes"`
		Criteria       []map[string]any `json:"criteria"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bounded body is not JSON: %v", err)
	}
	if got.Verdict != in.Verdict || got.TargetURL != in.TargetURL || !reflect.DeepEqual(got.EvidenceHashes, in.EvidenceHashes) {
		t.Errorf("structural fields changed: %+v", got)
	}
	if !bytes.Equal(bytes.TrimSpace(got.Replay), bytes.TrimSpace(in.Replay)) {
		t.Errorf("replay block changed:\n got %s\nwant %s", got.Replay, in.Replay)
	}
	if len(got.Criteria) != len(in.Criteria) {
		t.Fatalf("criteria rows = %d, want %d", len(got.Criteria), len(in.Criteria))
	}
	for i, r := range got.Criteria {
		if r["id"] != in.Criteria[i]["id"] || r["result"] != in.Criteria[i]["result"] {
			t.Errorf("row %d id/result changed: %v", i, r)
		}
		obs, _ := r["observed"].(string)
		if !strings.Contains(obs, "[truncated ") {
			t.Errorf("row %d observed carries no truncation marker: %q", i, obs)
		}
		if len(obs) > rep.FieldCapBytes {
			t.Errorf("row %d observed = %d bytes, over field cap %d", i, len(obs), rep.FieldCapBytes)
		}
		if reason, ok := r["undecidable_reason"].(string); ok {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("row %d undecidable_reason elided to whitespace", i)
			}
			if !strings.HasPrefix(reason, "could not reach") {
				t.Errorf("row %d undecidable_reason head lost: %q", i, reason[:40])
			}
		} else if in.Criteria[i]["result"] == "undecidable" {
			t.Errorf("row %d lost its undecidable_reason", i)
		}
	}
	if !strings.Contains(got.Notes, "[truncated ") || len(got.Notes) > rep.FieldCapBytes {
		t.Errorf("notes not bounded: %d bytes", len(got.Notes))
	}
}

func TestBoundAcceptanceVerdict_RuneSafe(t *testing.T) {
	// Multi-byte payload (3-byte CJK + 4-byte emoji) so a byte-index cut would
	// split a rune at almost every candidate boundary.
	body := boundTestVerdict(t, 60, 8*1024, "観測した結果は🦅期待どおり ")
	out, rep, err := BoundAcceptanceVerdict(body, MaxAcceptanceVerdictBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Fits {
		t.Fatalf("report = %+v", rep)
	}
	var got struct {
		Notes    string              `json:"notes"`
		Criteria []map[string]string `json:"criteria"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	check := func(where, s string) {
		t.Helper()
		if !utf8.ValidString(s) {
			t.Errorf("%s is not valid UTF-8 after elision", where)
		}
		if strings.ContainsRune(s, utf8.RuneError) {
			t.Errorf("%s carries U+FFFD — a rune was split: %q", where, s)
		}
	}
	check("notes", got.Notes)
	for i, r := range got.Criteria {
		for _, k := range acceptanceProseKeys {
			if v, ok := r[k]; ok {
				check(fmt.Sprintf("row %d %s", i, k), v)
			}
		}
	}
	// The elision helper itself never splits a rune and never exceeds max.
	s := strings.Repeat("🦅観", 100)
	for max := 1; max < len(s); max += 7 {
		e := elideRunes(s, max)
		if len(e) > max || !utf8.ValidString(e) {
			t.Fatalf("elideRunes(max=%d) = %d bytes valid=%t", max, len(e), utf8.ValidString(e))
		}
	}
}

func TestBoundAcceptanceVerdict_UnfittableReportsFitsFalse(t *testing.T) {
	// 200 rows × 5 prose fields: at the 128-byte floor with notes dropped the
	// body is still over an 8 KiB cap — nil error, Fits=false, floor +
	// NotesDropped reported.
	const limit = 8 * 1024
	body := boundTestVerdict(t, 200, 300, "x ")
	out, rep, err := BoundAcceptanceVerdict(body, limit)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Bounded || rep.Fits || !rep.NotesDropped || rep.FieldCapBytes != MinAcceptanceEvidenceFieldBytes {
		t.Fatalf("report = %+v, want Bounded=true Fits=false NotesDropped=true cap=%d", rep, MinAcceptanceEvidenceFieldBytes)
	}
	if len(out) <= limit || rep.ShippedBytes != len(out) {
		t.Fatalf("unfittable body = %d bytes (report %d)", len(out), rep.ShippedBytes)
	}
	if bytes.Contains(out, []byte(`"notes"`)) {
		t.Error("notes survived the floor drop")
	}
}

func TestBoundAcceptanceVerdict_NonObjectErrors(t *testing.T) {
	for _, body := range []string{`[1,2]`, `null`, `{"verdict":"passed"} {"x":1}`, `"str"`, `{bad`} {
		if _, _, err := BoundAcceptanceVerdict([]byte(body), MaxAcceptanceVerdictBytes); err == nil {
			t.Errorf("BoundAcceptanceVerdict(%q) = nil error, want refusal", body)
		}
	}
	if _, _, err := BoundAcceptanceVerdict([]byte(`{"verdict":"passed"}`), 0); err == nil {
		t.Error("non-positive max must be refused")
	}
}

func TestShipAcceptance_BodyTooLarge_413_Typed(t *testing.T) {
	af, srv := newAcceptanceFakeBackend(t)
	af.status = http.StatusRequestEntityTooLarge
	af.body = `{"error":{"code":"body_too_large","message":"acceptance body exceeds size cap","details":{"limit_bytes":262144}}}`
	c := quickClient(srv)
	_, priv, _ := ed25519.GenerateKey(rand.Reader)

	_, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz",
		Body:       []byte(`{"verdict":"passed"}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrAcceptanceBodyTooLarge) {
		t.Fatalf("err = %v, want ErrAcceptanceBodyTooLarge", err)
	}
	var tooLarge *AcceptanceBodyTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("err = %T, want *AcceptanceBodyTooLargeError", err)
	}
	if tooLarge.LimitBytes != 262144 {
		t.Errorf("LimitBytes = %d, want 262144", tooLarge.LimitBytes)
	}
	if af.calls != 1 {
		t.Errorf("calls = %d, want 1 (413 is permanent, never retried)", af.calls)
	}

	// A 413 whose body carries no limit_bytes (older backend) is still typed,
	// with LimitBytes 0 so the ship site does not re-bound.
	af.body = `{"error":{"code":"body_too_large","message":"too big"}}`
	_, err = c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "run-abc", StageID: "stage-xyz", Body: []byte(`{"verdict":"passed"}`), PrivateKey: priv,
	})
	if !errors.As(err, &tooLarge) || tooLarge.LimitBytes != 0 {
		t.Fatalf("err = %v, want typed with LimitBytes 0", err)
	}
}

// reapSelfReportGolden reads the SHARED cross-module golden
// testdata/wire/reap_failure_self_report.json (#3598, operator condition 2) —
// the SAME file the backend's prompt-envelope test asserts stage_attempt
// against and its reap handler test drives through the real handler.
func reapSelfReportGolden(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "reap_failure_self_report.json"))
	if err != nil {
		t.Fatalf("read shared reap self-report golden: %v", err)
	}
	return bytes.TrimSpace(b)
}

// reapFailureCountingServer counts every reap-failure POST and answers status,
// recording the last request's auth, path and body.
type reapFailureCountingServer struct {
	mu               sync.Mutex
	hits             int
	auth, path, body string
	status           int
}

func newReapFailureServer(t *testing.T, status int) (*reapFailureCountingServer, *Client) {
	t.Helper()
	rs := &reapFailureCountingServer{status: status}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		rs.hits++
		rs.auth, rs.path, rs.body = r.Header.Get("Authorization"), r.URL.Path, string(b)
		rs.mu.Unlock()
		w.WriteHeader(rs.status)
		_, _ = io.WriteString(w, `{"transitioned":true,"stage_state":"failed"}`)
	}))
	t.Cleanup(srv.Close)
	return rs, &Client{
		BaseURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond,
		// ReportRunnerFailure runs on the TERMINAL budget (#2897); shrink it so
		// these tests keep their millisecond sleeps.
		TerminalMaxRetries: 3, TerminalBackoff: time.Millisecond, TerminalBackoffCap: time.Millisecond,
	}
}

func (rs *reapFailureCountingServer) snapshot() (int, string, string, string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.hits, rs.auth, rs.path, rs.body
}

// TestReportRunnerFailure_HappyPath: the attempt token is DECODED from a prompt
// envelope (FetchedPrompt.stage_attempt) carrying the golden's value, threaded
// into ReportRunnerFailure, and the marshalled body is byte-identical to the
// shared golden — emission → decode → send, pinned to one fixture.
func TestReportRunnerFailure_HappyPath(t *testing.T) {
	golden := reapSelfReportGolden(t)
	var want struct {
		Category        string `json:"category"`
		Reason          string `json:"reason"`
		Detail          string `json:"detail"`
		ExitCode        int    `json:"exit_code"`
		ExpectedAttempt string `json:"expected_attempt"`
	}
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	var fp FetchedPrompt
	if err := json.Unmarshal([]byte(`{"stage_id":"s","stage_attempt":"`+want.ExpectedAttempt+`"}`), &fp); err != nil {
		t.Fatalf("decode prompt envelope: %v", err)
	}
	rs, c := newReapFailureServer(t, http.StatusOK)
	err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "run-abc", StageID: "stage-xyz", MCPToken: "fhm_runnerheld",
		Category: want.Category, Reason: want.Reason, Detail: want.Detail, ExitCode: want.ExitCode,
		StageAttempt: fp.StageAttempt,
	})
	if err != nil {
		t.Fatalf("ReportRunnerFailure: %v", err)
	}
	hits, auth, path, body := rs.snapshot()
	if hits != 1 {
		t.Errorf("hits = %d, want 1", hits)
	}
	if auth != "Bearer fhm_runnerheld" {
		t.Errorf("Authorization = %q, want the run-bound fhm_ bearer", auth)
	}
	if path != "/v0/runs/run-abc/stages/stage-xyz/reap-failure" {
		t.Errorf("path = %q", path)
	}
	if body != string(golden) {
		t.Errorf("body not byte-identical to the shared golden:\n got %s\nwant %s", body, golden)
	}
}

// TestReportRunnerFailure_RejectsMissingInputs: every missing input is refused
// LOCALLY — the hit-counting server is never dialed.
func TestReportRunnerFailure_RejectsMissingInputs(t *testing.T) {
	full := ReportRunnerFailureArgs{RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C", Reason: "trace_upload", StageAttempt: "2026-09-22T17:08:46.123456Z"}
	for name, mutate := range map[string]func(*ReportRunnerFailureArgs){
		"run_id":        func(a *ReportRunnerFailureArgs) { a.RunID = "" },
		"stage_id":      func(a *ReportRunnerFailureArgs) { a.StageID = "" },
		"token":         func(a *ReportRunnerFailureArgs) { a.MCPToken = "" },
		"category":      func(a *ReportRunnerFailureArgs) { a.Category = "" },
		"reason":        func(a *ReportRunnerFailureArgs) { a.Reason = "" },
		"stage_attempt": func(a *ReportRunnerFailureArgs) { a.StageAttempt = "" },
	} {
		t.Run(name, func(t *testing.T) {
			rs, c := newReapFailureServer(t, http.StatusOK)
			args := full
			mutate(&args)
			if err := c.ReportRunnerFailure(context.Background(), args); err == nil {
				t.Error("err = nil, want a local input refusal")
			}
			if hits, _, _, _ := rs.snapshot(); hits != 0 {
				t.Errorf("hits = %d, want 0 (a local refusal must never dial)", hits)
			}
		})
	}
}

func TestReportRunnerFailure_RetriesOn5xxThenErrors(t *testing.T) {
	rs, c := newReapFailureServer(t, http.StatusServiceUnavailable)
	err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C", Reason: "trace_upload", StageAttempt: "a",
	})
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("err = %v, want exhausted-retries error carrying 503", err)
	}
	if hits, _, _, _ := rs.snapshot(); hits != c.reportRunnerFailureMaxAttempts() {
		t.Errorf("hits = %d, want %d (5xx retried to the cap)", hits, c.reportRunnerFailureMaxAttempts())
	}
}

func TestReportRunnerFailure_DoesNotRetry4xx(t *testing.T) {
	rs, c := newReapFailureServer(t, http.StatusConflict)
	err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C", Reason: "trace_upload", StageAttempt: "a",
	})
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("err = %v, want status error carrying 409", err)
	}
	if hits, _, _, _ := rs.snapshot(); hits != 1 {
		t.Errorf("hits = %d, want exactly 1 (a 4xx is terminal)", hits)
	}
}

func TestReportRunnerFailure_TruncatesOversizeReason(t *testing.T) {
	rs, c := newReapFailureServer(t, http.StatusOK)
	huge := strings.Repeat("x", 64*1024)
	err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C", Reason: huge, Detail: huge, StageAttempt: "a",
	})
	if err != nil {
		t.Fatalf("ReportRunnerFailure: %v", err)
	}
	if _, _, _, body := rs.snapshot(); len(body) > 32*1024 {
		t.Errorf("body = %d bytes, want <= 32 KiB (the backend's maxReapFailureBodyBytes)", len(body))
	}
}

// TestFetchPrompt_SendsRunnerCapabilities pins the RUNNER half of the E45.86 /
// #3621 handshake: the capability header rides EVERY prompt fetch. Its static
// token set is a build-time property, so there is no call shape that omits it —
// an old runner simply does not have this code. (The launch-time
// spec-provisioner token is pinned separately by
// TestFetchPrompt_SpecProvisionerAdvertisedOnlyWhenSwitchOn.)
func TestFetchPrompt_SendsRunnerCapabilities(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Fishhawk-Child-PR-Body") != "v1" {
			t.Error("missing child opt-in")
		}
		gotHeader = r.Header.Get(RunnerCapabilitiesHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"stage_id":"s","stage_type":"implement","prompt":"hi"}`))
	}))
	defer srv.Close()

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}
	if gotHeader != RunnerCapabilitiesValue() {
		t.Fatalf("capability header = %q, want %q", gotHeader, RunnerCapabilitiesValue())
	}
	if !strings.Contains(gotHeader, CapabilityPushResume) {
		t.Fatalf("capability header %q must advertise %q", gotHeader, CapabilityPushResume)
	}
	// #4183: without this token the backend refuses every merge-candidate
	// verify pass to this runner.
	if !strings.Contains(gotHeader, CapabilityMergeCandidateVerify) {
		t.Fatalf("capability header %q must advertise %q", gotHeader, CapabilityMergeCandidateVerify)
	}
	// E55.16 / #3916: without this token the backend declines every
	// decomposition-child push resume to this runner (an agent re-run).
	if !strings.Contains(gotHeader, CapabilityChildPushResume) {
		t.Fatalf("capability header %q must advertise %q", gotHeader, CapabilityChildPushResume)
	}
	// #4190: without this token the backend declines every reverify
	// checkpoint to this runner (an agent re-run).
	if !strings.Contains(gotHeader, CapabilityReverifyResume) {
		t.Fatalf("capability header %q must advertise %q", gotHeader, CapabilityReverifyResume)
	}
}

// TestRunnerCapabilityWireValues is the upload-side half of the cross-module
// capability pin: the child-push-resume token is asserted against the same
// literal backend/internal/server's TestResumeKindWireValues pins, and the
// FULL combined header value is pinned in list order (append-only — #3621's
// push-resume, then #4183's merge-candidate-verify, then E55.16 / #3916's
// child-push-resume, then #4190's reverify-resume, then ADR-140 (#5047) D9's
// review-obligation-resume), matching the reviewObligationRunnerCapabilities row
// of the backend's TestResumeKindWireValues.
func TestRunnerCapabilityWireValues(t *testing.T) {
	if CapabilityChildPushResume != "child-push-resume" {
		t.Errorf("CapabilityChildPushResume = %q, want %q", CapabilityChildPushResume, "child-push-resume")
	}
	if CapabilityReverifyResume != "reverify-resume" {
		t.Errorf("CapabilityReverifyResume = %q, want %q", CapabilityReverifyResume, "reverify-resume")
	}
	if CapabilityReviewObligationResume != "review-obligation-resume" {
		t.Errorf("CapabilityReviewObligationResume = %q, want %q", CapabilityReviewObligationResume, "review-obligation-resume")
	}
	if CapabilityMergeCandidateTrainVerify != "merge-candidate-train-verify" {
		t.Errorf("CapabilityMergeCandidateTrainVerify = %q, want %q", CapabilityMergeCandidateTrainVerify, "merge-candidate-train-verify")
	}
	if CapabilityStageEnvironment != "stage-environment" {
		t.Errorf("CapabilityStageEnvironment = %q, want %q", CapabilityStageEnvironment, "stage-environment")
	}
	const want = "push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify,stage-environment"
	if got := RunnerCapabilitiesValue(); got != want {
		t.Errorf("RunnerCapabilitiesValue() = %q, want %q", got, want)
	}
	// ADR-160 D7 (#5990): the spec-provisioner token is pinned against the same
	// literal backend TestResumeKindWireValues pins for capabilitySpecProvisioner,
	// and the switched-on value against the backend's provisionRunnerCapabilities
	// composition (stage-environment set + spec-provisioner). It stays OUT of the
	// static build-time value above: it is a launch-time supply switch.
	if CapabilitySpecProvisioner != "spec-provisioner" {
		t.Errorf("CapabilitySpecProvisioner = %q, want %q", CapabilitySpecProvisioner, "spec-provisioner")
	}
	const wantOn = "push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify,stage-environment,spec-provisioner"
	if got := (&Client{SpecProvisioners: true}).capabilitiesValue(); got != wantOn {
		t.Errorf("capabilitiesValue() with the switch on = %q, want %q", got, wantOn)
	}
	if got := (&Client{}).capabilitiesValue(); got != want {
		t.Errorf("capabilitiesValue() with the switch off = %q, want %q", got, want)
	}
}

// hasCapabilityToken reports whether the comma-separated header value carries
// token as a whole element.
func hasCapabilityToken(header, token string) bool {
	for _, tok := range strings.Split(header, ",") {
		if strings.TrimSpace(tok) == token {
			return true
		}
	}
	return false
}

// TestFetchPrompt_SpecProvisionerAdvertisedOnlyWhenSwitchOn pins ADR-160 D3 on
// the prompt fetch: the spec-provisioner token rides the capability header ONLY
// when the client's SpecProvisioners supply switch is on; off, the header is
// exactly the static build-time value.
func TestFetchPrompt_SpecProvisionerAdvertisedOnlyWhenSwitchOn(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("switch_%t", on), func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get(RunnerCapabilitiesHeader)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"stage_id":"s","stage_type":"acceptance","prompt":"hi"}`))
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), SpecProvisioners: on}
			if _, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv}); err != nil {
				t.Fatal(err)
			}
			if on {
				if want := RunnerCapabilitiesValue() + "," + CapabilitySpecProvisioner; gotHeader != want {
					t.Errorf("switch on: capability header = %q, want %q", gotHeader, want)
				}
				return
			}
			if hasCapabilityToken(gotHeader, CapabilitySpecProvisioner) {
				t.Errorf("switch off: capability header %q advertises %q", gotHeader, CapabilitySpecProvisioner)
			}
			if gotHeader != RunnerCapabilitiesValue() {
				t.Errorf("switch off: capability header = %q, want the static %q", gotHeader, RunnerCapabilitiesValue())
			}
		})
	}
}

// TestShipPullRequest_SpecProvisionerAdvertisedOnlyWhenSwitchOn is the ship
// half: every client of one runner advertises consistently, so a ship request
// carries spec-provisioner exactly when the prompt fetch did.
func TestShipPullRequest_SpecProvisionerAdvertisedOnlyWhenSwitchOn(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("switch_%t", on), func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get(RunnerCapabilitiesHeader)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"transitioned":true}`)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond, SpecProvisioners: on}
			if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
				RunID: "r", StageID: "s", PrivateKey: priv, Outcome: "failed", Category: "C", Reason: "boom",
			}); err != nil {
				t.Fatalf("ShipPullRequest: %v", err)
			}
			if on {
				if want := RunnerCapabilitiesValue() + "," + CapabilitySpecProvisioner; gotHeader != want {
					t.Errorf("switch on: ship capability header = %q, want %q", gotHeader, want)
				}
				return
			}
			if hasCapabilityToken(gotHeader, CapabilitySpecProvisioner) {
				t.Errorf("switch off: ship capability header %q advertises %q", gotHeader, CapabilitySpecProvisioner)
			}
			if gotHeader != RunnerCapabilitiesValue() {
				t.Errorf("switch off: ship capability header = %q, want the static %q", gotHeader, RunnerCapabilitiesValue())
			}
		})
	}
}

// TestFetchPrompt_OldBackendDecodesNoPushResume is the SKEW guard in the
// backend→runner direction: an old backend omits supports_push_resume and
// held_commit_verified_tree_sha, which must decode to the zero values. That
// false is what disables the pre-push arming, so the failure report stays
// byte-identical against the backend that cannot read it.
func TestFetchPrompt_OldBackendDecodesNoPushResume(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"stage_id":"s","stage_type":"implement","prompt":"hi"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv})
	if err != nil {
		t.Fatal(err)
	}
	if got.SupportsPushResume {
		t.Error("an old backend must decode SupportsPushResume=false")
	}
	if got.HeldCommitVerifiedTreeSHA != "" {
		t.Errorf("HeldCommitVerifiedTreeSHA = %q, want empty", got.HeldCommitVerifiedTreeSHA)
	}
}

// TestShipPullRequest_FailureBodyOmitsResumeKindOnLegacyPaths asserts the wire
// BYTES: with no ResumeKind set, the marshalled failure body carries no
// resume_kind key at all, so an old backend's DisallowUnknownFields decoder
// never sees one.
func TestShipPullRequest_FailureBodyOmitsResumeKindOnLegacyPaths(t *testing.T) {
	legacy, err := json.Marshal(pullRequestFailureBody{
		Outcome: "failed", Category: "C", Reason: "forge down",
		Branch: "b", HeadSHA: "h", BaseSHA: "base", VerifiedTreeSHA: "tree",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), "resume_kind") {
		t.Fatalf("a legacy failure body must carry no resume_kind key: %s", legacy)
	}
	withKind, err := json.Marshal(pullRequestFailureBody{
		Outcome: "failed", Category: "C", Reason: "forge down",
		Branch: "b", HeadSHA: "h", BaseSHA: "base", VerifiedTreeSHA: "tree",
		ResumeKind: "push",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(withKind), `"resume_kind":"push"`) {
		t.Fatalf("a push-kind body must carry resume_kind: %s", withKind)
	}
}

// TestShipPullRequest_ReverifyFailureBodyMatchesSharedFixture is the RUNNER half
// of the #4190 reverify failure-report golden: the backend's
// TestShipPullRequest_FailedReverifyRecordsVerifyResumeCheckpoint posts
// testdata/wire/reverify_failure_report.json through the real handler, and this
// test sends the SAME fields through the real ShipPullRequest and asserts the
// bytes on the wire are JSON-equal to that file. A tag rename, a dropped
// resume_kind, or a verified tree leaking onto a reverify report reddens it.
func TestShipPullRequest_ReverifyFailureBodyMatchesSharedFixture(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "reverify_failure_report.json"))
	if err != nil {
		t.Fatalf("read shared reverify failure-report golden: %v", err)
	}
	var want map[string]any
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	field := func(k string) string {
		v, _ := want[k].(string)
		return v
	}
	if field("resume_kind") != "reverify" {
		t.Fatalf("golden resume_kind = %q, want reverify (fixture drifted)", field("resume_kind"))
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"transitioned":true}`)
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond}
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome:    field("outcome"),
		Category:   field("category"),
		Reason:     field("reason"),
		Branch:     field("branch"),
		HeadSHA:    field("head_sha"),
		BaseSHA:    field("base_sha"),
		ResumeKind: field("resume_kind"),
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(gotBody, &got); err != nil {
		t.Fatalf("decode sent body %q: %v", gotBody, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent reverify failure body != shared golden\n got: %s\nwant: %s", gotBody, bytes.TrimSpace(golden))
	}
	if _, ok := got["verified_tree_sha"]; ok {
		t.Fatalf("a reverify failure body must carry no verified_tree_sha: %s", gotBody)
	}
}

// TestShipPullRequest_MergeCandidateLaunchGoldensMatchWire is the wire-bytes
// leg of the #5408 container launch-marker goldens (approval condition L2),
// the #5453 stale-gate-image golden (merge_candidate_toolchain_mismatch_report.json)
// and the #5807 OOM-kill golden (merge_candidate_oom_killed_report.json): the
// runner pass's TestMergeCandidateVerify_ContainerLaunchMarker /
// TestMergeCandidateVerify_OOMKilled_ReportGolden assert it ships each
// golden's merge-candidate fields, the backend's
// TestShipPullRequest_MergeCandidateVerified_ContainerLaunchGoldens posts each
// golden through the real handler, and THIS test sends the same fields
// through the real ShipPullRequest and asserts the request body is
// JSON-equal to the golden. A tag rename or a field leaking onto the
// merge-candidate body reddens it.
func TestShipPullRequest_MergeCandidateLaunchGoldensMatchWire(t *testing.T) {
	for _, name := range []string{
		"merge_candidate_launch_failed_report.json",
		"merge_candidate_post_launch_exit125_report.json",
		// #5453: a stale gate image's exit 75 (not_executed / verify_infra_tempfail).
		"merge_candidate_toolchain_mismatch_report.json",
		// #5807 (ADR-102 A2): a runtime-attested OOM kill of the bounded gate
		// container (not_executed / verify_gate_oom_killed).
		"merge_candidate_oom_killed_report.json",
	} {
		t.Run(name, func(t *testing.T) {
			golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", name))
			if err != nil {
				t.Fatalf("read shared golden: %v", err)
			}
			var want map[string]any
			if err := json.Unmarshal(golden, &want); err != nil {
				t.Fatalf("decode golden: %v", err)
			}
			field := func(k string) string {
				v, _ := want[k].(string)
				return v
			}
			if field("outcome") != OutcomeMergeCandidateVerified || field("merge_candidate_result") == "" {
				t.Fatalf("golden outcome/result = %q/%q (fixture drifted)", field("outcome"), field("merge_candidate_result"))
			}
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"transitioned":true}`)
			}))
			defer srv.Close()
			_, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond}
			if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
				RunID: "r", StageID: "s", PrivateKey: priv,
				Outcome:                  field("outcome"),
				Branch:                   field("branch"),
				HeadSHA:                  field("head_sha"),
				MergeCandidateResult:     field("merge_candidate_result"),
				MergeCandidateReason:     field("merge_candidate_reason"),
				MergeCandidateOutputTail: field("merge_candidate_output_tail"),
				MergeCandidateFailures:   field("merge_candidate_failures"),
			}); err != nil {
				t.Fatalf("ShipPullRequest: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(gotBody, &got); err != nil {
				t.Fatalf("decode sent body %q: %v", gotBody, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("sent merge-candidate body != shared golden\n got: %s\nwant: %s", gotBody, bytes.TrimSpace(golden))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TERMINAL-EGRESS retry budget (E68.7 / #2897)
// ---------------------------------------------------------------------------

// outageServer answers 503 for the first failFor requests and okStatus after
// that, counting every hit. The bad state is seeded BY CONSTRUCTION (an attempt
// counter), so a RED lands on the behavioral assertion and never on setup.
type outageServer struct {
	mu       sync.Mutex
	hits     int
	failFor  int
	okStatus int
	okBody   string
}

func newOutageServer(t *testing.T, failFor, okStatus int, okBody string) (*outageServer, *httptest.Server) {
	t.Helper()
	state := &outageServer{failFor: failFor, okStatus: okStatus, okBody: okBody}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		state.mu.Lock()
		state.hits++
		n := state.hits
		state.mu.Unlock()
		if n <= state.failFor {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"restarting"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(state.okStatus)
		_, _ = io.WriteString(w, state.okBody)
	}))
	t.Cleanup(srv.Close)
	return state, srv
}

func (o *outageServer) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hits
}

// restartSizedOutageFailures is the number of consecutive failures a
// restart-sized outage is modelled as. It OUTLASTS the short blip budget
// (DefaultMaxRetries+1 = 4 attempts) on purpose: a sub-budget blip would not
// discriminate, so these tests fail against the pre-#2897 policy and pass only
// with the terminal budget wired.
const restartSizedOutageFailures = 6

// TestShipTrace_TerminalBudget_RidesOutRestartSizedOutage is the primary
// discrimination test for #2897: six consecutive 503s (more than the four
// attempts the blip budget allows) followed by a 202, ridden out to success on
// the DEFAULT terminal attempt cap.
func TestShipTrace_TerminalBudget_RidesOutRestartSizedOutage(t *testing.T) {
	if restartSizedOutageFailures+1 <= DefaultMaxRetries+1 {
		t.Fatalf("fixture does not discriminate: %d attempts needed but the short budget allows %d",
			restartSizedOutageFailures+1, DefaultMaxRetries+1)
	}
	o, srv := newOutageServer(t, restartSizedOutageFailures, http.StatusAccepted,
		`{"content_hash":"abc","variant":"raw"}`)
	c := New(srv.URL)
	c.HTTP = srv.Client()
	// Shrink only the SLEEPS; the attempt cap stays the shipped default, so the
	// test measures the default budget rather than a value it chose.
	c.TerminalBackoff = time.Millisecond
	c.TerminalBackoffCap = time.Millisecond

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: priv,
	}); err != nil {
		t.Fatalf("ShipTrace should have ridden out a restart-sized outage: %v", err)
	}
	if got, want := o.count(), restartSizedOutageFailures+1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

// TestReportRunnerFailure_TerminalBudget_RidesOutRestartSizedOutage: the
// reap-failure channel is the ONLY backstop when the trace POST is what failed,
// so its 3-attempt budget was the innermost reason a restart stranded a stage.
func TestReportRunnerFailure_TerminalBudget_RidesOutRestartSizedOutage(t *testing.T) {
	o, srv := newOutageServer(t, restartSizedOutageFailures, http.StatusOK,
		`{"transitioned":true,"stage_state":"failed"}`)
	c := New(srv.URL)
	c.HTTP = srv.Client()
	c.TerminalBackoff = time.Millisecond
	c.TerminalBackoffCap = time.Millisecond

	if err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C",
		Reason: "trace_upload", StageAttempt: "2026-09-22T17:08:46.123456Z",
	}); err != nil {
		t.Fatalf("ReportRunnerFailure should have ridden out a restart-sized outage: %v", err)
	}
	if got, want := o.count(), restartSizedOutageFailures+1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

// TestShipAcceptance_TerminalBudget_RidesOutRestartSizedOutage is the #4077
// discriminator: the acceptance verdict is the acceptance stage's SETTLING
// upload, so a fishhawkd restart mid-upload must be ridden out. The outage is
// DefaultMaxRetries+2 consecutive 503s — derived from the blip cap, so it
// outlasts the blip budget's DefaultMaxRetries+1 attempts by construction —
// then a 201, on the DEFAULT attempt caps (only the sleeps are shrunk). Revert
// ShipAcceptance to retryPolicy() and it exhausts after DefaultMaxRetries+1
// requests and fails.
func TestShipAcceptance_TerminalBudget_RidesOutRestartSizedOutage(t *testing.T) {
	failFor := DefaultMaxRetries + 2
	if failFor+1 > DefaultTerminalMaxRetries+1 {
		t.Fatalf("fixture outage (%d failures) outlasts the terminal budget (%d attempts) too", failFor, DefaultTerminalMaxRetries+1)
	}
	o, srv := newOutageServer(t, failFor, http.StatusCreated,
		`{"id":"a1","stage_id":"s","content_hash":"abc","verdict":"passed","idempotent":false}`)
	c := New(srv.URL)
	c.HTTP = srv.Client()
	// Shrink only the SLEEPS of BOTH budgets; the attempt caps stay the shipped
	// defaults, so the test measures the default budget and a blip-budget
	// regression fails fast rather than sleeping its ~3.5s.
	c.Backoff = time.Millisecond
	c.TerminalBackoff = time.Millisecond
	c.TerminalBackoffCap = time.Millisecond

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "r", StageID: "s", Body: []byte(`{"verdict":"passed"}`), PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipAcceptance should have ridden out a restart-sized outage: %v (after %d requests)", err, o.count())
	}
	if res.Verdict != "passed" {
		t.Errorf("verdict = %q, want passed", res.Verdict)
	}
	if got, want := o.count(), failFor+1; got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
	// The landed verdict CLOSES the terminal-egress phase, so the ShipTrace that
	// follows later in the acceptance stage opens a fresh one instead of
	// inheriting this outage's (possibly spent) deadline.
	if armed := c.terminalEgressDeadline.Load(); armed != 0 {
		t.Errorf("terminalEgressDeadline = %d after a successful ShipAcceptance, want 0 (phase closed)", armed)
	}
}

// TestTerminalRetryPolicy_DefaultBudgetExceedsRestartWindow is the done-means
// test for the CONSTANT VALUES: a quiet shrink of any of the three goes red
// here without the test sleeping at all.
func TestTerminalRetryPolicy_DefaultBudgetExceedsRestartWindow(t *testing.T) {
	c := New("http://nowhere")
	maxRetries, backoff, backoffCap := c.terminalRetryPolicy()
	if maxRetries != DefaultTerminalMaxRetries || backoff != DefaultTerminalBackoff || backoffCap != DefaultTerminalBackoffCap {
		t.Fatalf("zero-valued Client must resolve the shipped defaults, got (%d, %v, %v)", maxRetries, backoff, backoffCap)
	}
	var total time.Duration
	d := backoff
	for i := 0; i < maxRetries; i++ {
		total += d
		d = capBackoff(d, backoffCap)
	}
	const minBudget = 60 * time.Second
	if total < minBudget {
		t.Errorf("terminal sleep budget = %v, want >= %v (a restart-sized outage must be ridden out)", total, minBudget)
	}
	// Bounded on purpose: #2897 explicitly rejects unbounded blocking.
	if total > 5*time.Minute {
		t.Errorf("terminal sleep budget = %v, want a bounded budget", total)
	}
	// The blip budget must stay strictly shorter, or the two tiers collapsed.
	shortRetries, shortBackoff := c.retryPolicy()
	var shortTotal time.Duration
	sd := shortBackoff
	for i := 0; i < shortRetries; i++ {
		shortTotal += sd
		sd *= 2
	}
	if shortTotal >= total {
		t.Errorf("short budget %v must stay strictly shorter than the terminal budget %v", shortTotal, total)
	}
}

// TestTerminalEgressBudget_BoundsCombinedWorstCase pins the SHARED-deadline
// arithmetic of approval condition 1 without sleeping: the phase budget must be
// well under the sum of two independent retry budgets (which is what "do not
// stack" means numerically), and the reserve must be a SPLIT of the phase — a
// tail withheld from the settling uploads, never time added on top of it.
func TestTerminalEgressBudget_BoundsCombinedWorstCase(t *testing.T) {
	c := New("http://nowhere")
	if c.TerminalEgressBudget != 0 || c.TerminalEgressReserve != 0 {
		t.Fatalf("New must leave the terminal-egress knobs zero-valued (meaning the defaults)")
	}
	maxRetries, backoff, backoffCap := c.terminalRetryPolicy()
	var one time.Duration
	d := backoff
	for i := 0; i < maxRetries; i++ {
		one += d
		d = capBackoff(d, backoffCap)
	}
	if DefaultTerminalEgressBudget >= 2*one {
		t.Errorf("DefaultTerminalEgressBudget = %v, want < 2x one call's retry budget (%v) — two budgets must not stack",
			DefaultTerminalEgressBudget, 2*one)
	}
	if DefaultTerminalEgressBudget <= one {
		t.Errorf("DefaultTerminalEgressBudget = %v, want > one call's retry budget (%v) so a settling call can still spend it",
			DefaultTerminalEgressBudget, one)
	}
	// A split, not an addition: the settling slice plus the reserve IS the
	// budget, so the COMBINED bound is the budget.
	if DefaultTerminalEgressReserve <= 0 || DefaultTerminalEgressReserve >= DefaultTerminalEgressBudget/2 {
		t.Errorf("DefaultTerminalEgressReserve = %v, want a positive tail strictly under half the budget (%v)",
			DefaultTerminalEgressReserve, DefaultTerminalEgressBudget)
	}
	// The reserve must be big enough for the last-word report to make more than
	// one attempt against a restart-sized outage.
	if DefaultTerminalEgressReserve < DefaultTerminalBackoff {
		t.Errorf("DefaultTerminalEgressReserve = %v, want at least one backoff step (%v)",
			DefaultTerminalEgressReserve, DefaultTerminalBackoff)
	}
	// The derived deadlines honour the split: the last-word context ends exactly
	// one reserve after the settling context, and both come off ONE phase.
	settleCtx, cancel := c.settlingEgressContext(context.Background())
	defer cancel()
	settleDeadline, ok := settleCtx.Deadline()
	if !ok {
		t.Fatal("settlingEgressContext must carry a deadline")
	}
	lastCtx, cancel2 := c.lastWordEgressContext(context.Background())
	defer cancel2()
	lastDeadline, ok := lastCtx.Deadline()
	if !ok {
		t.Fatal("lastWordEgressContext must carry a deadline")
	}
	if got := lastDeadline.Sub(settleDeadline); got != DefaultTerminalEgressReserve {
		t.Errorf("last-word deadline is %v past the settling deadline, want exactly the reserve %v",
			got, DefaultTerminalEgressReserve)
	}
}

// TestSettlingEgressContext_ReserveClampedToHalfBudget: a reserve at or above
// the whole budget would leave a settling upload NO time at all — the guard
// clamps it to half so ShipTrace always gets a usable slice.
func TestSettlingEgressContext_ReserveClampedToHalfBudget(t *testing.T) {
	c := New("http://nowhere")
	c.TerminalEgressBudget = 10 * time.Second
	c.TerminalEgressReserve = time.Hour // absurd: larger than the whole phase

	before := time.Now()
	ctx, cancel := c.settlingEgressContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("settlingEgressContext must carry a deadline")
	}
	remaining := deadline.Sub(before)
	// Clamped to half the 10s budget, so ~5s remains — never a past instant.
	if remaining <= 0 {
		t.Fatalf("settling deadline is already expired (%v remaining); the reserve clamp did not engage", remaining)
	}
	if remaining > 6*time.Second || remaining < 4*time.Second {
		t.Errorf("settling window = %v, want ~5s (half of the 10s budget)", remaining)
	}
}

// TestTerminalEgress_ShipTraceAndReportRunnerFailureShareOneDeadline is the
// test approval condition 1 asks for: BOTH uploads face a PERSISTENT outage and
// the total blocking time stays under the COMBINED bound instead of costing two
// full retry budgets.
//
// The fixture is tuned so each call's retry budget (40 x 100ms = 4s) far
// OUTLASTS the phase, which is what makes the deadline — not the attempt cap —
// the thing that stops each call. Three assertions, each a distinct failure
// mode:
//
//	(1) total blocking < the combined bound. With per-call budgets instead of
//	    one shared deadline this is ~2x the phase and goes red.
//	(2) the last-word report still got a REAL attempt. This is what the
//	    reserve buys; drop the reserve and ShipTrace hands the fallback an
//	    already-expired context and this goes red at zero requests.
//	(3) ShipTrace itself got real attempts — the phase is not born expired.
func TestTerminalEgress_ShipTraceAndReportRunnerFailureShareOneDeadline(t *testing.T) {
	const (
		phaseBudget = 1500 * time.Millisecond
		reserve     = 400 * time.Millisecond
		perSleep    = 100 * time.Millisecond
		attemptCap  = 40 // 4s of sleep: far more than the phase, so the DEADLINE stops each call
	)
	// Persistent outage on both endpoints: failFor is effectively unbounded.
	o, srv := newOutageServer(t, 1<<30, http.StatusOK, `{}`)
	c := New(srv.URL)
	c.HTTP = srv.Client()
	c.TerminalMaxRetries = attemptCap
	c.TerminalBackoff = perSleep
	c.TerminalBackoffCap = perSleep
	c.TerminalEgressBudget = phaseBudget
	c.TerminalEgressReserve = reserve

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if _, err := c.ShipTrace(context.Background(), ShipArgs{
		RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: priv,
	}); err == nil {
		t.Fatal("ShipTrace must fail against a persistent outage")
	}
	traceHits := o.count()
	// The fallback the runner reaches for when the trace POST is what failed.
	if err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C",
		Reason: "trace_upload", StageAttempt: "a",
	}); err == nil {
		t.Fatal("ReportRunnerFailure must fail against a persistent outage")
	}
	elapsed := time.Since(start)
	reapHits := o.count() - traceHits

	// (1) The combined bound. Two INDEPENDENT phase budgets would take ~2x
	// this (3s+); the slack over the 1.5s phase absorbs request + scheduling
	// time on a loaded host without reaching the stacked figure.
	const combinedBound = 2500 * time.Millisecond
	if elapsed >= combinedBound {
		t.Errorf("combined terminal-egress blocking = %v, want < %v (one shared %v phase, not two stacked budgets)",
			elapsed, combinedBound, phaseBudget)
	}
	// (2) The reserve did its job: the last-word channel got a real attempt.
	if reapHits < 1 {
		t.Errorf("ReportRunnerFailure made %d requests; want >= 1 — ShipTrace must not spend the reserve, "+
			"or the only channel that stops the stage sitting `running` is silenced", reapHits)
	}
	// (3) The phase is not born expired.
	if traceHits < 2 {
		t.Errorf("ShipTrace made %d requests; want >= 2 (its slice of the phase must be usable)", traceHits)
	}
	// (4) The sharpest discriminator, and a RATIO rather than an absolute time
	// so a loaded host cannot flip it: the fallback only ever had the reserve
	// (400ms) where ShipTrace had the settling slice (1100ms), so it must have
	// made STRICTLY FEWER requests. Give each call its own fresh phase instead
	// and the fallback gets the larger window and overtakes ShipTrace.
	if reapHits >= traceHits {
		t.Errorf("ReportRunnerFailure made %d requests vs ShipTrace's %d; want strictly fewer — "+
			"the fallback had only the %v reserve, so an equal-or-greater count means it got a fresh phase",
			reapHits, traceHits, reserve)
	}
	if reapHits >= attemptCap+1 {
		t.Errorf("ReportRunnerFailure made %d requests, reaching its own cap of %d — the budgets stacked",
			reapHits, attemptCap+1)
	}
}

// TestTerminalEgress_ShipAcceptanceAndReportRunnerFailureShareOneDeadline pins
// the SETTLING context #4077 wired into ShipAcceptance: against a persistent
// outage whose retry budget (40 x 100ms = 4s) far outlasts the phase, the
// DEADLINE — phase minus reserve — is what stops ShipAcceptance, and the
// last-word report the runner sends next (reportTerminalRunnerFailure) still
// gets the reserve. Four discriminators:
//
//	(1) ShipAcceptance fails with context.DeadlineExceeded, not "exhausted
//	    retries" — without settlingEgressContext nothing bounds the attempts
//	    and it spends its whole attempt cap.
//	(2) total blocking < the combined bound (one shared phase, not stacked).
//	(3) the last-word report got a REAL attempt — run ShipAcceptance on the
//	    FULL phase (lastWordEgressContext) and it hands the fallback an
//	    already-expired context: zero requests.
//	(4) the fallback made strictly fewer requests than ShipAcceptance, since it
//	    had only the reserve.
func TestTerminalEgress_ShipAcceptanceAndReportRunnerFailureShareOneDeadline(t *testing.T) {
	const (
		phaseBudget = 1500 * time.Millisecond
		reserve     = 400 * time.Millisecond
		perSleep    = 100 * time.Millisecond
		attemptCap  = 40 // 4s of sleep: far more than the phase, so the DEADLINE stops each call
	)
	o, srv := newOutageServer(t, 1<<30, http.StatusOK, `{}`)
	c := New(srv.URL)
	c.HTTP = srv.Client()
	c.TerminalMaxRetries = attemptCap
	c.TerminalBackoff = perSleep
	c.TerminalBackoffCap = perSleep
	c.TerminalEgressBudget = phaseBudget
	c.TerminalEgressReserve = reserve

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, accErr := c.ShipAcceptance(context.Background(), ShipAcceptanceArgs{
		RunID: "r", StageID: "s", Body: []byte(`{"verdict":"passed"}`), PrivateKey: priv,
	})
	accHits := o.count()
	if err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C",
		Reason: "acceptance_upload", StageAttempt: "a",
	}); err == nil {
		t.Fatal("ReportRunnerFailure must fail against a persistent outage")
	}
	elapsed := time.Since(start)
	reapHits := o.count() - accHits

	// (1) The settling deadline, not the attempt cap, stopped ShipAcceptance.
	if !errors.Is(accErr, context.DeadlineExceeded) {
		t.Errorf("ShipAcceptance err = %v after %d requests, want context.DeadlineExceeded — "+
			"the settling phase deadline must bound it, not its attempt cap", accErr, accHits)
	}
	// (2) The combined bound (slack absorbs request + scheduling time).
	const combinedBound = 2500 * time.Millisecond
	if elapsed >= combinedBound {
		t.Errorf("combined terminal-egress blocking = %v, want < %v (one shared %v phase)",
			elapsed, combinedBound, phaseBudget)
	}
	// (3) The reserve survived for the last-word report.
	if reapHits < 1 {
		t.Errorf("ReportRunnerFailure made %d requests; want >= 1 — ShipAcceptance must not spend the reserve", reapHits)
	}
	// (4) A ratio, so a loaded host cannot flip it.
	if accHits < 2 || reapHits >= accHits {
		t.Errorf("ShipAcceptance made %d requests and ReportRunnerFailure %d; want ShipAcceptance >= 2 and "+
			"the fallback strictly fewer (it had only the %v reserve)", accHits, reapHits, reserve)
	}
}

// TestTerminalEgressPhase_ReopensAfterASuccessfulUpload pins the phase
// LIFECYCLE, the half a shared deadline alone does not give: the phase is
// closed by a terminal call that SUCCEEDS, so a later terminal call opens a
// fresh one instead of inheriting a spent instant.
//
// Without that, a terminal call made after the settling window had elapsed
// since a SUCCESSFUL one — a plan stage whose ShipPlan lands instantly at T
// followed by a ShipTrace at T+80s, packing a large bundle in between — would
// receive an already-expired context and lose its upload with ZERO attempts
// against a perfectly healthy backend: the stranding this change exists to
// prevent, reintroduced on a happy path.
//
// Every request here succeeds, so the deadline is the ONLY thing that can fail
// the second call. Delete endTerminalEgressPhase's Store(0) and both subtests
// go red with context deadline exceeded.
func TestTerminalEgressPhase_ReopensAfterASuccessfulUpload(t *testing.T) {
	const (
		phaseBudget = 300 * time.Millisecond
		reserve     = 100 * time.Millisecond
		// Past the settling window (phase - reserve = 200ms) but still inside
		// the phase: the window the settling calls actually run against.
		pastSettling = 250 * time.Millisecond
		// Past the whole phase: the window the last-word report runs against.
		pastPhase = 350 * time.Millisecond
	)

	newClient := func(t *testing.T) (*Client, ed25519.PrivateKey) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/plan"):
				w.WriteHeader(http.StatusCreated)
			case strings.HasSuffix(r.URL.Path, "/trace"):
				w.WriteHeader(http.StatusAccepted)
			default: // reap-failure
				w.WriteHeader(http.StatusOK)
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		t.Cleanup(srv.Close)
		c := New(srv.URL)
		c.HTTP = srv.Client()
		c.TerminalEgressBudget = phaseBudget
		c.TerminalEgressReserve = reserve
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return c, priv
	}

	shipPlanOK := func(t *testing.T, c *Client, priv ed25519.PrivateKey) {
		t.Helper()
		if _, err := c.ShipPlan(context.Background(), ShipPlanArgs{
			RunID: "r", StageID: "s", Plan: []byte(`{"version":"standard_v1"}`), PrivateKey: priv,
		}); err != nil {
			t.Fatalf("ShipPlan against a healthy backend: %v", err)
		}
		// The success CLOSED the phase; a still-armed deadline is the defect.
		// Errorf, not Fatalf, so the BEHAVIORAL assertion below still runs and
		// the counterfactual RED lands on the lost upload too, not only on
		// this white-box state read.
		if armed := c.terminalEgressDeadline.Load(); armed != 0 {
			t.Errorf("terminalEgressDeadline = %d after a successful ShipPlan, want 0 (phase closed)", armed)
		}
	}

	t.Run("settling call after a successful settling call", func(t *testing.T) {
		c, priv := newClient(t)
		shipPlanOK(t, c, priv)
		time.Sleep(pastSettling)
		if _, err := c.ShipTrace(context.Background(), ShipArgs{
			RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: priv,
		}); err != nil {
			t.Fatalf("ShipTrace %v after a successful ShipPlan: %v — it inherited the closed phase's "+
				"expired settling deadline, so the trace is lost against a healthy backend", pastSettling, err)
		}
	})

	t.Run("last-word call after a successful settling call", func(t *testing.T) {
		c, priv := newClient(t)
		shipPlanOK(t, c, priv)
		time.Sleep(pastPhase)
		if err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
			RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C",
			Reason: "later_failure", StageAttempt: "a",
		}); err != nil {
			t.Fatalf("ReportRunnerFailure %v after a successful ShipPlan: %v — it inherited the closed "+
				"phase's expired deadline, so the stage sits `running` against a healthy backend", pastPhase, err)
		}
	})
}

// TestNonTerminalCalls_KeepShortBudget is the narrowness control: #2897 moved
// exactly three methods onto the terminal budget and #4077 a fourth
// (ShipAcceptance), and a global change would make every progress tick block
// for ~75s. FetchPrompt and the best-effort ShipAcceptanceTranscript must still
// give up on the SHORT budget and ReportStageProgress must still be
// single-attempt.
func TestNonTerminalCalls_KeepShortBudget(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("FetchPrompt", func(t *testing.T) {
		o, srv := newOutageServer(t, 1<<30, http.StatusOK, `{}`)
		c := New(srv.URL)
		c.HTTP = srv.Client()
		c.Backoff = time.Millisecond
		if _, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv}); err == nil {
			t.Fatal("FetchPrompt must fail against a persistent outage")
		}
		if got, want := o.count(), DefaultMaxRetries+1; got != want {
			t.Errorf("requests = %d, want %d (the SHORT blip budget, unchanged by #2897)", got, want)
		}
		if o.count() >= DefaultTerminalMaxRetries+1 {
			t.Errorf("FetchPrompt reached the terminal attempt cap (%d requests) — the change is not narrow", o.count())
		}
	})

	t.Run("ShipAcceptanceTranscript", func(t *testing.T) {
		// Best-effort (#3329): on failure the verdict ships without the ref, so
		// #4077 deliberately left it on the blip budget beside ShipAcceptance.
		o, srv := newOutageServer(t, 1<<30, http.StatusCreated, `{}`)
		c := New(srv.URL)
		c.HTTP = srv.Client()
		c.Backoff = time.Millisecond
		c.TerminalBackoff = time.Millisecond
		c.TerminalBackoffCap = time.Millisecond
		if _, err := c.ShipAcceptanceTranscript(context.Background(), ShipAcceptanceTranscriptArgs{
			RunID: "r", StageID: "s", Body: []byte(`{}`), PrivateKey: priv,
		}); err == nil {
			t.Fatal("ShipAcceptanceTranscript must fail against a persistent outage")
		}
		if got, want := o.count(), DefaultMaxRetries+1; got != want {
			t.Errorf("requests = %d, want %d (the SHORT blip budget, unchanged by #4077)", got, want)
		}
	})

	t.Run("ReportStageProgress", func(t *testing.T) {
		o, srv := newOutageServer(t, 1<<30, http.StatusOK, `{}`)
		c := New(srv.URL)
		c.HTTP = srv.Client()
		c.Backoff = time.Millisecond
		if err := c.ReportStageProgress(context.Background(), ReportStageProgressArgs{
			RunID: "r", StageID: "s", MCPToken: "fhm_x", LastEvent: "e",
		}); err == nil {
			t.Fatal("ReportStageProgress must surface a 503")
		}
		if got := o.count(); got != 1 {
			t.Errorf("requests = %d, want exactly 1 (a lost progress tick is superseded by the next one)", got)
		}
	})
}

// TestReportRunnerFailure_409_SingleAttempt: the pre-existing
// 4xx-terminal-after-ONE-attempt rule provably survives the longer budget.
// Retrying a 409 stage_attempt_superseded would retry exactly what the anchor
// refuses.
func TestReportRunnerFailure_409_SingleAttempt(t *testing.T) {
	rs, c := newReapFailureServer(t, http.StatusConflict)
	// The terminal budget in full: if the 4xx rule were gone this would make
	// DefaultTerminalMaxRetries+1 requests, not one.
	c.TerminalMaxRetries = 0
	c.TerminalBackoff = time.Millisecond
	c.TerminalBackoffCap = time.Millisecond
	err := c.ReportRunnerFailure(context.Background(), ReportRunnerFailureArgs{
		RunID: "r", StageID: "s", MCPToken: "fhm_x", Category: "C",
		Reason: "trace_upload", StageAttempt: "a",
	})
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("err = %v, want a status error carrying 409", err)
	}
	if hits, _, _, _ := rs.snapshot(); hits != 1 {
		t.Errorf("hits = %d, want exactly 1 (a 4xx stays terminal under the terminal budget)", hits)
	}
}

// TestFetchPrompt_DecodesReasoningEffort confirms the client decodes the
// backend's reasoning_effort / reasoning_effort_source response fields (#3896)
// by their literal backend json names into FetchedPrompt, and that both stay
// empty when the backend omits them (no effort declared — byte-identical
// spawn).
func TestFetchPrompt_DecodesReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantEffort string
		wantSource string
	}{
		{
			name: "present",
			body: `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h",` +
				`"reasoning_effort":"high","reasoning_effort_source":"spec"}`,
			wantEffort: "high",
			wantSource: "spec",
		},
		{
			name: "absent",
			body: `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			priv, _ := makeKey(t, fb)
			fb.promptBody = tc.body
			c := quickClient(srv)
			got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
			if err != nil {
				t.Fatalf("FetchPrompt: %v", err)
			}
			if got.ReasoningEffort != tc.wantEffort || got.ReasoningEffortSource != tc.wantSource {
				t.Errorf("ReasoningEffort/Source = %q/%q, want %q/%q", got.ReasoningEffort, got.ReasoningEffortSource, tc.wantEffort, tc.wantSource)
			}
		})
	}
}

// TestFetchedPrompt_DecodesMergeCandidateVerifyFields feeds the BACKEND's
// literal json field names (ADR-090 D3). A tag drift silently DISABLES the
// verify-only pass: the runner decodes false and takes the ordinary path.
func TestFetchedPrompt_DecodesMergeCandidateVerifyFields(t *testing.T) {
	const body = `{
		"stage_id":"s1","stage_type":"implement","prompt":"p","prompt_hash":"h",
		"merge_candidate_verify":true,
		"merge_candidate_verify_branch":"fishhawk/run-1",
		"merge_candidate_verify_expected_head_sha":"deadbeef",
		"merge_candidate_verify_cause":"base_advance"
	}`
	var got FetchedPrompt
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.MergeCandidateVerify || got.MergeCandidateVerifyBranch != "fishhawk/run-1" ||
		got.MergeCandidateVerifyExpectedHeadSHA != "deadbeef" || got.MergeCandidateVerifyCause != "base_advance" {
		t.Fatalf("decoded %+v", got)
	}
	var off FetchedPrompt
	if err := json.Unmarshal([]byte(`{"stage_id":"s1","stage_type":"implement","prompt":"p","prompt_hash":"h"}`), &off); err != nil {
		t.Fatal(err)
	}
	if off.MergeCandidateVerify || off.MergeCandidateVerifyBranch != "" ||
		off.MergeCandidateVerifyExpectedHeadSHA != "" || off.MergeCandidateVerifyCause != "" {
		t.Fatalf("absent instruction decoded as %+v, want the zero value", off)
	}
}

// TestShipPullRequest_MergeCandidateVerifiedBody pins the EXACT key set the
// backend's pullRequestBody decodes for the merge_candidate_verified outcome
// (the handler uses DisallowUnknownFields, so an extra key is a 400 that
// strands the stage), and the tail/reason bounds that keep the body under
// MaxPullRequestReportBytes whatever the verify command printed.
func TestShipPullRequest_MergeCandidateVerifiedBody(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"merge_candidate_verified"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ship := func(args ShipPullRequestArgs) map[string]any {
		t.Helper()
		args.RunID, args.StageID, args.PrivateKey = "r", "s", priv
		args.Outcome = OutcomeMergeCandidateVerified
		if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	got := ship(ShipPullRequestArgs{
		Branch: "fishhawk/run-1", HeadSHA: "h1", BaseSHA: "ignored", FilesChangedCount: 9,
		MergeCandidateResult: "failed", MergeCandidateReason: "verify red", MergeCandidateOutputTail: "FAIL x",
	})
	want := map[string]any{
		"outcome": "merge_candidate_verified", "branch": "fishhawk/run-1", "head_sha": "h1",
		"merge_candidate_result": "failed", "merge_candidate_reason": "verify red",
		"merge_candidate_output_tail": "FAIL x",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v\nwant %v (exactly the backend's merge_candidate_verified key set)", got, want)
	}

	// Bounds: the tail keeps its LAST bytes, the reason its FIRST.
	tail := strings.Repeat("a", 3*MaxMergeCandidateOutputTailBytes) + "END-OF-OUTPUT"
	reason := "START-OF-REASON" + strings.Repeat("r", 3*MaxMergeCandidateReasonBytes)
	got = ship(ShipPullRequestArgs{
		Branch: "b", HeadSHA: "h", MergeCandidateResult: "failed",
		MergeCandidateReason: reason, MergeCandidateOutputTail: tail,
	})
	gotTail, _ := got["merge_candidate_output_tail"].(string)
	if len(gotTail) != MaxMergeCandidateOutputTailBytes || !strings.HasSuffix(gotTail, "END-OF-OUTPUT") {
		t.Errorf("tail len = %d (suffix kept %v), want %d keeping the end", len(gotTail), strings.HasSuffix(gotTail, "END-OF-OUTPUT"), MaxMergeCandidateOutputTailBytes)
	}
	gotReason, _ := got["merge_candidate_reason"].(string)
	if len(gotReason) != MaxMergeCandidateReasonBytes || !strings.HasPrefix(gotReason, "START-OF-REASON") {
		t.Errorf("reason len = %d, want %d keeping the start", len(gotReason), MaxMergeCandidateReasonBytes)
	}
	if len(raw) > MaxPullRequestReportBytes {
		t.Errorf("body = %d bytes, over MaxPullRequestReportBytes", len(raw))
	}

	// A not_executed report with no tail omits the optional keys.
	got = ship(ShipPullRequestArgs{Branch: "b", HeadSHA: "h", MergeCandidateResult: "not_executed"})
	for _, absent := range []string{"merge_candidate_reason", "merge_candidate_output_tail", "base_sha", "pr_number"} {
		if _, ok := got[absent]; ok {
			t.Errorf("body carries %s, want it omitted", absent)
		}
	}
}

// TestShipPullRequest_MergeCandidateFailuresBody pins the #4250 additions: a
// failed report carries merge_candidate_failures (bounded to its HEAD, valid
// UTF-8) and merge_candidate_failure_summary; a report without them omits both
// keys, so a passed report from a new runner still decodes on an older
// fishhawkd (approval condition C5). The httptest server captures the real
// request body, so the bound is observed byte-for-byte.
func TestShipPullRequest_MergeCandidateFailuresBody(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"merge_candidate_verified"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ship := func(args ShipPullRequestArgs) map[string]any {
		t.Helper()
		args.RunID, args.StageID, args.PrivateKey = "r", "s", priv
		args.Outcome = OutcomeMergeCandidateVerified
		args.Branch, args.HeadSHA = "b", "h"
		if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	got := ship(ShipPullRequestArgs{
		MergeCandidateResult:   "failed",
		MergeCandidateFailures: "--- FAIL: TestEarlyThing (0.01s)\n    early_test.go:42: want 1, got 2\n",
		MergeCandidateFailureSummary: &MergeCandidateFailureSummary{
			Packages: []string{"example.com/m/early"}, Tests: []string{"TestEarlyThing"},
		},
	})
	if f, _ := got["merge_candidate_failures"].(string); !strings.Contains(f, "--- FAIL: TestEarlyThing") {
		t.Errorf("merge_candidate_failures = %q, want the excerpt", f)
	}
	wantSummary := map[string]any{"packages": []any{"example.com/m/early"}, "tests": []any{"TestEarlyThing"}, "lossy": false}
	if !reflect.DeepEqual(got["merge_candidate_failure_summary"], wantSummary) {
		t.Errorf("merge_candidate_failure_summary = %v, want %v", got["merge_candidate_failure_summary"], wantSummary)
	}

	// Bound: the excerpt keeps its FIRST bytes and is re-validated as UTF-8 —
	// a 3-byte rune straddles the cut.
	failures := "START-OF-FAILURES" + strings.Repeat("f", MaxMergeCandidateFailuresBytes-18) + "€" + strings.Repeat("z", 3*MaxMergeCandidateFailuresBytes)
	got = ship(ShipPullRequestArgs{MergeCandidateResult: "failed", MergeCandidateFailures: failures})
	gotF, _ := got["merge_candidate_failures"].(string)
	if len(gotF) > MaxMergeCandidateFailuresBytes || !strings.HasPrefix(gotF, "START-OF-FAILURES") {
		t.Errorf("failures len = %d (prefix kept %v), want <= %d keeping the start", len(gotF), strings.HasPrefix(gotF, "START-OF-FAILURES"), MaxMergeCandidateFailuresBytes)
	}
	if !utf8.ValidString(gotF) || strings.Contains(gotF, "z") {
		t.Errorf("failures must be valid UTF-8 cut at the head bound, got suffix %q", gotF[len(gotF)-8:])
	}
	if len(raw) > MaxPullRequestReportBytes {
		t.Errorf("body = %d bytes, over MaxPullRequestReportBytes", len(raw))
	}

	// Absent: neither key ships when empty (omitempty — C5 version skew).
	got = ship(ShipPullRequestArgs{MergeCandidateResult: "passed"})
	for _, absent := range []string{"merge_candidate_failures", "merge_candidate_failure_summary"} {
		if _, ok := got[absent]; ok {
			t.Errorf("passed body carries %s, want it omitted", absent)
		}
	}
}

// TestShipPullRequest_MergeCandidateEscapedBodyFitsCap pins the #4250
// post-marshal budget: an excerpt + tail made of JSON-escapable bytes (`<`
// and `\x01` encode to six bytes each) encodes far past
// MaxPullRequestReportBytes under the raw bounds alone, so without the shrink
// the backend 413s and the verdict is lost. The shipped body must fit the cap
// and still carry the verdict, with the excerpt yielding first (its HEAD kept)
// and the tail untouched.
func TestShipPullRequest_MergeCandidateEscapedBodyFitsCap(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		if len(raw) > MaxPullRequestReportBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"merge_candidate_verified"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	failures := "HEAD" + strings.Repeat("<", MaxMergeCandidateFailuresBytes)
	tail := strings.Repeat("\x01", MaxMergeCandidateOutputTailBytes)
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: OutcomeMergeCandidateVerified, Branch: "b", HeadSHA: "h",
		MergeCandidateResult:   "failed",
		MergeCandidateFailures: failures, MergeCandidateOutputTail: tail,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v (the verdict did not ship)", err)
	}
	if len(raw) > MaxPullRequestReportBytes {
		t.Fatalf("body = %d bytes, over MaxPullRequestReportBytes (%d)", len(raw), MaxPullRequestReportBytes)
	}
	var got pullRequestMergeCandidateBody
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.MergeCandidateResult != "failed" || got.HeadSHA != "h" {
		t.Errorf("verdict = %q head = %q, want failed/h", got.MergeCandidateResult, got.HeadSHA)
	}
	if !strings.HasPrefix(got.MergeCandidateFailures, "HEAD<") {
		t.Errorf("excerpt lost its head: %.16q", got.MergeCandidateFailures)
	}
	if got.MergeCandidateOutputTail != tail {
		t.Errorf("tail len = %d, want %d untouched (the excerpt yields first)", len(got.MergeCandidateOutputTail), len(tail))
	}
}

// TestShrinkMergeCandidateBodyFields_Ladder pins the rungs past the excerpt:
// the tail yields next, then the summary's tests / build_failed / packages
// lists drop (lossy, the caller's summary untouched), then the reason; an
// envelope over the cap on its own reports false.
func TestShrinkMergeCandidateBodyFields_Ladder(t *testing.T) {
	esc := func(n int) string { return strings.Repeat("<", n) }
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = esc(200)
		}
		return out
	}
	size := func(b *pullRequestMergeCandidateBody) int {
		m, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return len(m)
	}
	const capBytes = MaxPullRequestReportBytes

	t.Run("tail yields after the excerpt, keeping its end", func(t *testing.T) {
		b := &pullRequestMergeCandidateBody{MergeCandidateFailures: esc(8192), MergeCandidateOutputTail: esc(8192) + "END"}
		if !shrinkMergeCandidateBodyFields(b, capBytes) || size(b) > capBytes {
			t.Fatalf("fits = false or size %d > %d", size(b), capBytes)
		}
		if b.MergeCandidateFailures != "" || !strings.HasSuffix(b.MergeCandidateOutputTail, "<END") {
			t.Errorf("excerpt len %d (want emptied), tail suffix kept = %v", len(b.MergeCandidateFailures), strings.HasSuffix(b.MergeCandidateOutputTail, "<END"))
		}
	})
	t.Run("summary lists drop in order, lossy, caller copy untouched", func(t *testing.T) {
		in := &MergeCandidateFailureSummary{Packages: []string{"m/a"}, BuildFailed: names(10), Tests: names(40)}
		b := &pullRequestMergeCandidateBody{MergeCandidateFailureSummary: in}
		if !shrinkMergeCandidateBodyFields(b, capBytes) || size(b) > capBytes {
			t.Fatalf("fits = false or size %d > %d", size(b), capBytes)
		}
		s := b.MergeCandidateFailureSummary
		if s.Tests != nil || len(s.BuildFailed) != 10 || len(s.Packages) != 1 || !s.Lossy {
			t.Errorf("summary = tests %d build_failed %d packages %d lossy %v, want only tests dropped, lossy", len(s.Tests), len(s.BuildFailed), len(s.Packages), s.Lossy)
		}
		if len(in.Tests) != 40 || in.Lossy {
			t.Errorf("caller summary mutated: tests %d lossy %v", len(in.Tests), in.Lossy)
		}

		b = &pullRequestMergeCandidateBody{MergeCandidateFailureSummary: &MergeCandidateFailureSummary{Packages: names(40), BuildFailed: names(40)}}
		if !shrinkMergeCandidateBodyFields(b, capBytes) || size(b) > capBytes {
			t.Fatalf("fits = false or size %d > %d", size(b), capBytes)
		}
		if s := b.MergeCandidateFailureSummary; s.BuildFailed != nil || s.Packages != nil || !s.Lossy {
			t.Errorf("summary = %+v, want build_failed and packages dropped, lossy", s)
		}
	})
	t.Run("reason yields last, keeping its head", func(t *testing.T) {
		b := &pullRequestMergeCandidateBody{MergeCandidateReason: "CAUSE" + esc(capBytes)}
		if !shrinkMergeCandidateBodyFields(b, capBytes) || size(b) > capBytes {
			t.Fatalf("fits = false or size %d > %d", size(b), capBytes)
		}
		if !strings.HasPrefix(b.MergeCandidateReason, "CAUSE<") {
			t.Errorf("reason lost its head: %.16q", b.MergeCandidateReason)
		}
	})
	t.Run("an over-cap envelope reports false", func(t *testing.T) {
		b := &pullRequestMergeCandidateBody{Branch: esc(capBytes), MergeCandidateReason: "r"}
		if shrinkMergeCandidateBodyFields(b, capBytes) {
			t.Fatal("fits = true, want false for an unshrinkable envelope")
		}
		if b.MergeCandidateReason != "" || b.Branch != esc(capBytes) {
			t.Errorf("reason %q (want emptied), branch touched = %v", b.MergeCandidateReason, b.Branch != esc(capBytes))
		}
	})
}

// TestMergeCandidateFailuresBoundMirrorsBackend pins the runner-side excerpt
// bound to the backend's mergeCandidateFailuresMax
// (backend/internal/server/merge_candidate_verify.go): update both together.
func TestMergeCandidateFailuresBoundMirrorsBackend(t *testing.T) {
	if MaxMergeCandidateFailuresBytes != 8192 {
		t.Fatalf("MaxMergeCandidateFailuresBytes = %d; it mirrors backend mergeCandidateFailuresMax (8192) — update both", MaxMergeCandidateFailuresBytes)
	}
}

// TestMergeCandidateTailBoundsMirrorBackend pins the runner-side tail bound to
// the backend's mergeCandidateOutputTailMax
// (backend/internal/server/merge_candidate_verify.go): update both together.
func TestMergeCandidateTailBoundsMirrorBackend(t *testing.T) {
	if MaxMergeCandidateOutputTailBytes != 4096 {
		t.Fatalf("MaxMergeCandidateOutputTailBytes = %d; it mirrors backend mergeCandidateOutputTailMax (4096) — update both", MaxMergeCandidateOutputTailBytes)
	}
}

// TestFetchPrompt_DecodesCounterfactualSharedGolden pins the DECODE side of the
// counterfactual_spec contract (E85.3 / #4143): the SHARED golden
// testdata/wire/counterfactual_spec.json — the bytes the backend's
// TestPromptResponse_CarriesCounterfactuals asserts both prompt endpoints emit
// — served as the prompt body decodes into FetchedPrompt.Counterfactuals with
// every leaf preserved, including the patch form's and the deletion's empty
// replace, and re-marshals BYTE-EQUAL to the golden. A tag rename here loses
// the field on decode; a rename on the backend reddens its emit test against
// the same bytes.
func TestFetchPrompt_DecodesCounterfactualSharedGolden(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "counterfactual_spec.json"))
	if err != nil {
		t.Fatalf("read shared counterfactual spec golden: %v", err)
	}
	golden := bytes.TrimSuffix(b, []byte("\n"))
	var member struct {
		Counterfactuals json.RawMessage `json:"counterfactuals"`
	}
	if err := json.Unmarshal(golden, &member); err != nil || len(member.Counterfactuals) == 0 {
		t.Fatalf("decode shared golden: %v (counterfactuals %d bytes)", err, len(member.Counterfactuals))
	}

	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h","counterfactuals":` + string(member.Counterfactuals) + `}`
	got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	want := []CounterfactualSpec{
		{
			Index: 0, ControlPath: "backend/internal/plan/validate.go", MutationKind: CounterfactualMutationReplace,
			Find: "return ok", Replace: "return true",
			TestRun: "^TestValidate_Counterfactuals$", TestPackage: "./backend/internal/plan", Expect: "red",
		},
		{
			Index: 1, ControlPath: "backend/internal/server/prompt.go", MutationKind: CounterfactualMutationPatch,
			Patch: "--- a/backend/internal/server/prompt.go\n" +
				"+++ b/backend/internal/server/prompt.go\n" +
				"@@ -10,1 +10,1 @@\n" +
				"-\tif runRow.DecomposedFrom != nil || mergeCandidate != nil {\n" +
				"+\tif false {\n",
			TestRun: "^TestPromptResponse_CarriesCounterfactuals$", TestPackage: "./backend/internal/server", Expect: "red",
		},
		{
			Index: 2, ControlPath: "runner/internal/upload/upload.go", MutationKind: CounterfactualMutationReplace,
			Find: "defer cancel()", Replace: "",
			TestRun: "TestFetchPrompt", TestPackage: "./runner/internal/upload/...", Expect: "red",
		},
	}
	if !reflect.DeepEqual(got.Counterfactuals, want) {
		t.Fatalf("Counterfactuals = %#v\nwant %#v", got.Counterfactuals, want)
	}
	reencoded, err := json.Marshal(struct {
		Counterfactuals []CounterfactualSpec `json:"counterfactuals"`
	}{got.Counterfactuals})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reencoded, golden) {
		t.Fatalf("re-marshal drifted from the shared golden:\n got %s\nwant %s", reencoded, golden)
	}
}

// TestFetchPrompt_CounterfactualsAbsentDecodesNil pins the back-compat path: a
// prompt response without the key (every non-implement stage, and an implement
// stage whose approved plan declares none) decodes to a nil list, so the
// runner's counterfactual phase has nothing to execute.
func TestFetchPrompt_CounterfactualsAbsentDecodesNil(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h"}`
	got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.Counterfactuals != nil {
		t.Errorf("Counterfactuals = %#v, want nil when the key is absent", got.Counterfactuals)
	}
}

// ---- Specialist jobs (E85.9 / #4300) ----

func readSpecialistJobGolden(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "specialist_job.json"))
	if err != nil {
		t.Fatalf("read specialist_job golden: %v", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("decode specialist_job golden: %v", err)
	}
	return doc
}

// roundTripStrict decodes raw into v with DisallowUnknownFields, re-encodes it
// and requires semantic JSON equality with raw: a golden key the runner struct
// does not carry, or a tag that drops or renames a member, fails here.
func roundTripStrict(t *testing.T, name string, raw json.RawMessage, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("%s: strict decode: %v", name, err)
	}
	back, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: re-encode: %v", name, err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("%s: decode golden: %v", name, err)
	}
	if err := json.Unmarshal(back, &got); err != nil {
		t.Fatalf("%s: decode re-encoded: %v", name, err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s: round trip drifted\n golden: %s\nre-encoded: %s", name, raw, back)
	}
}

// TestSpecialistJobGoldenRoundTrip pins the runner's upload structs to the
// shared golden every module reads (the backend ParseCompletions the same
// completions): the job read, the admission answer, and every completion.
func TestSpecialistJobGoldenRoundTrip(t *testing.T) {
	doc := readSpecialistJobGolden(t)
	var job SpecialistJob
	roundTripStrict(t, "job", doc["job"], &job)
	if strings.Contains(string(doc["job"]), "execution_nonce") {
		t.Fatalf("the golden job read must never carry execution_nonce (approval condition C1)")
	}
	if job.JobID == "" || job.Kind == "" || len(job.Inputs) == 0 || job.Subject.HeadSHA == "" {
		t.Fatalf("golden job decoded empty members: %+v", job)
	}
	var adm SpecialistJobAdmission
	roundTripStrict(t, "admission", doc["admission"], &adm)
	if !adm.Admitted || adm.ExecutionNonce == "" || adm.Job.JobID != job.JobID {
		t.Fatalf("golden admission decoded wrong: %+v", adm)
	}
	if adm.AttestationKey != "" || adm.AttestationExpiresAt != nil {
		t.Fatalf("the plain golden admission must carry no attestation key: %+v", adm)
	}
	var attested SpecialistJobAdmission
	roundTripStrict(t, "admission_attested", doc["admission_attested"], &attested)
	if !attested.Admitted || attested.AttestationKey == "" || attested.AttestationExpiresAt == nil || attested.Job.JobID != job.JobID {
		t.Fatalf("golden attested admission decoded wrong: %+v", attested)
	}
	var completions map[string]json.RawMessage
	if err := json.Unmarshal(doc["completions"], &completions); err != nil {
		t.Fatalf("decode completions: %v", err)
	}
	for _, kind := range []string{"counterfactual_battery", "fanin_build", "overlap_scan", "plan_crosscheck", "inventory", "inconclusive"} {
		raw, ok := completions[kind]
		if !ok {
			t.Fatalf("golden is missing the %s completion", kind)
		}
		var c SpecialistJobCompletion
		roundTripStrict(t, "completion "+kind, raw, &c)
		if c.ExecutionNonce != adm.ExecutionNonce {
			t.Errorf("completion %s nonce %q, want the golden admission nonce %q", kind, c.ExecutionNonce, adm.ExecutionNonce)
		}
	}
}

type specialistJobRecorded struct {
	method, path, auth, body, sig string
	sigCount                      int
}

// specialistJobServer answers every request with status/body and records it.
func specialistJobServer(t *testing.T, statuses []int, body string) (*httptest.Server, *[]specialistJobRecorded) {
	t.Helper()
	var mu sync.Mutex
	var got []specialistJobRecorded
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, specialistJobRecorded{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b),
			r.Header.Get("X-Fishhawk-Signature"), len(r.Header.Values("X-Fishhawk-Signature"))})
		status := statuses[len(statuses)-1]
		if i < len(statuses) {
			status = statuses[i]
		}
		i++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func specialistJobClient(srv *httptest.Server) *Client {
	return &Client{
		BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 2, Backoff: time.Millisecond,
		TerminalMaxRetries: 2, TerminalBackoff: time.Millisecond, TerminalBackoffCap: time.Millisecond,
	}
}

func TestSpecialistJobMethods_PathMethodAndBearer(t *testing.T) {
	doc := readSpecialistJobGolden(t)
	const jobID = "7d1f4c2a-1b2c-4d3e-8f90-0a1b2c3d4e5f"
	cases := []struct {
		name, method, path, body string
		call                     func(c *Client) error
	}{
		{"fetch", http.MethodGet, "/v0/specialist-jobs/" + jobID, string(doc["job"]), func(c *Client) error {
			j, err := c.FetchSpecialistJob(context.Background(), "tok-1", jobID)
			if err == nil && j.JobID != jobID {
				return fmt.Errorf("job id %q", j.JobID)
			}
			return err
		}},
		{"admit", http.MethodPost, "/v0/specialist-jobs/" + jobID + "/admission", string(doc["admission"]), func(c *Client) error {
			a, err := c.AdmitSpecialistJob(context.Background(), "tok-1", jobID, SpecialistJobAdmissionRequest{Host: "h", Nonce: "n"})
			if err == nil && !a.Admitted {
				return errors.New("not admitted")
			}
			return err
		}},
		{"complete", http.MethodPost, "/v0/specialist-jobs/" + jobID + "/result", string(doc["job"]), func(c *Client) error {
			_, err := c.ShipSpecialistJobCompletion(context.Background(), "tok-1", jobID,
				SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "n", Kind: "inventory", Verdict: "inconclusive", Reason: "timeout"}, nil)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := specialistJobServer(t, []int{http.StatusOK}, tc.body)
			if err := tc.call(specialistJobClient(srv)); err != nil {
				t.Fatalf("call: %v", err)
			}
			if len(*got) != 1 {
				t.Fatalf("requests = %d, want 1", len(*got))
			}
			r := (*got)[0]
			if r.method != tc.method || r.path != tc.path || r.auth != "Bearer tok-1" {
				t.Fatalf("request = %+v, want %s %s with the bearer", r, tc.method, tc.path)
			}
		})
	}
}

func TestSpecialistJobMethods_StatusMapping(t *testing.T) {
	const jobID = "7d1f4c2a-1b2c-4d3e-8f90-0a1b2c3d4e5f"
	cases := []struct {
		name     string
		statuses []int
		body     string
		want     error
		requests int
	}{
		{"404 not found", []int{http.StatusNotFound}, `{}`, ErrSpecialistJobNotFound, 1},
		{"409 conflict carries the code", []int{http.StatusConflict}, `{"error":{"code":"specialist_job_already_running","message":"x"}}`, ErrSpecialistJobConflict, 1},
		{"400 is permanent", []int{http.StatusBadRequest}, `{"error":{"code":"validation_failed"}}`, ErrSpecialistJobRejected, 1},
		{"413 is permanent", []int{http.StatusRequestEntityTooLarge}, `{}`, ErrSpecialistJobRejected, 1},
		{"5xx retries then exhausts", []int{http.StatusBadGateway}, `{}`, nil, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := specialistJobServer(t, tc.statuses, tc.body)
			_, err := specialistJobClient(srv).AdmitSpecialistJob(context.Background(), "tok", jobID, SpecialistJobAdmissionRequest{Host: "h", Nonce: "n"})
			if err == nil {
				t.Fatal("want an error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && !strings.Contains(err.Error(), "exhausted retries") {
				t.Fatalf("err = %v, want exhausted retries", err)
			}
			if strings.Contains(tc.body, "already_running") && !strings.Contains(err.Error(), "specialist_job_already_running") {
				t.Fatalf("conflict error %v does not carry the code", err)
			}
			if len(*got) != tc.requests {
				t.Fatalf("requests = %d, want %d", len(*got), tc.requests)
			}
		})
	}
}

func TestSpecialistJobMethods_RetryThenSucceed(t *testing.T) {
	doc := readSpecialistJobGolden(t)
	srv, got := specialistJobServer(t, []int{http.StatusServiceUnavailable, http.StatusOK}, string(doc["job"]))
	j, err := specialistJobClient(srv).ShipSpecialistJobCompletion(context.Background(), "tok", "job-1",
		SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "n", Kind: "inventory", Verdict: "inconclusive", Reason: "timeout"}, nil)
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if j.JobID == "" || len(*got) != 2 {
		t.Fatalf("job=%+v requests=%d, want a decoded job after 2 requests", j, len(*got))
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte((*got)[1].body), &sent); err != nil || sent["reason"] != "timeout" || sent["execution_nonce"] != "n" {
		t.Fatalf("shipped body = %s (%v)", (*got)[1].body, err)
	}
}

func TestSpecialistJobMethods_RefuseMissingTokenOrJob(t *testing.T) {
	srv, got := specialistJobServer(t, []int{http.StatusOK}, `{}`)
	c := specialistJobClient(srv)
	if _, err := c.FetchSpecialistJob(context.Background(), "", "job"); err == nil || !strings.Contains(err.Error(), "bearer token required") {
		t.Fatalf("empty token: %v", err)
	}
	if _, err := c.FetchSpecialistJob(context.Background(), "tok", ""); err == nil || !strings.Contains(err.Error(), "job id required") {
		t.Fatalf("empty job id: %v", err)
	}
	if len(*got) != 0 {
		t.Fatalf("a refused call reached the network: %d requests", len(*got))
	}
}

// ---- Specialist-job result attestation (E85.15 / #4363) ----

type specialistJobAttestationVector struct {
	SeedHex      string `json:"seed_hex"`
	PublicKeyHex string `json:"public_key_hex"`
	JobID        string `json:"job_id"`
	Body         string `json:"body"`
	MessageHex   string `json:"message_hex"`
	SignatureHex string `json:"signature_hex"`
}

func readSpecialistJobAttestationVector(t *testing.T) specialistJobAttestationVector {
	t.Helper()
	var v specialistJobAttestationVector
	dec := json.NewDecoder(bytes.NewReader(readSpecialistJobGolden(t)["result_attestation"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode result_attestation vector: %v", err)
	}
	return v
}

func (v specialistJobAttestationVector) key(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	seed, err := hex.DecodeString(v.SeedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("seed_hex %q: %v", v.SeedHex, err)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// TestSpecialistJobResultMessage_MatchesGolden recomputes the shared
// testdata/wire/specialist_job.json result_attestation vector with the
// runner's twin; the backend's attestation_golden_test.go recomputes the same
// vector with specialistjob.ResultMessage, so the two constructions cannot
// drift apart. The admission_attested key is the vector's seed-derived key.
func TestSpecialistJobResultMessage_MatchesGolden(t *testing.T) {
	v := readSpecialistJobAttestationVector(t)
	priv := v.key(t)
	if got := hex.EncodeToString(priv.Public().(ed25519.PublicKey)); got != v.PublicKeyHex {
		t.Fatalf("public key = %s, want the golden %s", got, v.PublicKeyHex)
	}
	msg := SpecialistJobResultMessage(v.JobID, []byte(v.Body))
	if got := hex.EncodeToString(msg); got != v.MessageHex {
		t.Fatalf("SpecialistJobResultMessage = %s, want the shared golden %s", got, v.MessageHex)
	}
	if got := hex.EncodeToString(ed25519.Sign(priv, msg)); got != v.SignatureHex {
		t.Fatalf("signature = %s, want the shared golden %s", got, v.SignatureHex)
	}
	var attested SpecialistJobAdmission
	if err := json.Unmarshal(readSpecialistJobGolden(t)["admission_attested"], &attested); err != nil {
		t.Fatal(err)
	}
	if want := base64.StdEncoding.EncodeToString(priv); attested.AttestationKey != want {
		t.Fatalf("admission_attested.attestation_key = %s, want base64 std of the vector key", attested.AttestationKey)
	}
}

// TestShipSpecialistJobCompletion_SignsBodyWithJobKey: a key signs the EXACT
// shipped bytes over SpecialistJobResultMessage, and a retried attempt (503
// then 200) carries the same single signature header. With the header Set
// deleted the fake sees no signature and verification fails.
func TestShipSpecialistJobCompletion_SignsBodyWithJobKey(t *testing.T) {
	v := readSpecialistJobAttestationVector(t)
	priv := v.key(t)
	pub := priv.Public().(ed25519.PublicKey)
	doc := readSpecialistJobGolden(t)
	srv, got := specialistJobServer(t, []int{http.StatusServiceUnavailable, http.StatusOK}, string(doc["job"]))
	completion := SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "golden-execution-nonce",
		Kind: "inventory", Verdict: "inconclusive", Reason: "timeout", DurationMS: 1234}
	if _, err := specialistJobClient(srv).ShipSpecialistJobCompletion(context.Background(), "tok", v.JobID, completion, priv); err != nil {
		t.Fatalf("ship: %v", err)
	}
	if len(*got) != 2 {
		t.Fatalf("requests = %d, want 2 (one retry)", len(*got))
	}
	for i, r := range *got {
		if r.sigCount != 1 {
			t.Fatalf("attempt %d carried %d X-Fishhawk-Signature headers, want exactly 1", i, r.sigCount)
		}
		sig, err := hex.DecodeString(r.sig)
		if err != nil || !ed25519.Verify(pub, SpecialistJobResultMessage(v.JobID, []byte(r.body)), sig) {
			t.Fatalf("attempt %d signature %q does not verify over the shipped body (%v)", i, r.sig, err)
		}
	}
	// The shipped body for this completion IS the golden vector body, so the
	// header is byte-exactly the golden signature.
	if (*got)[1].body != v.Body || (*got)[1].sig != v.SignatureHex {
		t.Fatalf("shipped body/sig = %s / %s, want the golden vector", (*got)[1].body, (*got)[1].sig)
	}
}

// TestShipSpecialistJobCompletion_UnsignedWithoutKey: a nil key ships with no
// signature header at all (provenance bearer server-side).
func TestShipSpecialistJobCompletion_UnsignedWithoutKey(t *testing.T) {
	doc := readSpecialistJobGolden(t)
	srv, got := specialistJobServer(t, []int{http.StatusOK}, string(doc["job"]))
	if _, err := specialistJobClient(srv).ShipSpecialistJobCompletion(context.Background(), "tok", "job-1",
		SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "n", Kind: "inventory", Verdict: "inconclusive", Reason: "timeout"}, nil); err != nil {
		t.Fatalf("ship: %v", err)
	}
	if len(*got) != 1 || (*got)[0].sigCount != 0 {
		t.Fatalf("requests %d, signature headers %d; want 1 unsigned request", len(*got), (*got)[0].sigCount)
	}
}

// TestShipSpecialistJobCompletion_RefusesWrongLengthKey: a key that is not 64
// bytes is refused before any I/O instead of panicking in ed25519.Sign.
func TestShipSpecialistJobCompletion_RefusesWrongLengthKey(t *testing.T) {
	srv, got := specialistJobServer(t, []int{http.StatusOK}, `{}`)
	_, err := specialistJobClient(srv).ShipSpecialistJobCompletion(context.Background(), "tok", "job-1",
		SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "n", Kind: "inventory", Verdict: "inconclusive", Reason: "timeout"},
		ed25519.PrivateKey(make([]byte, 10)))
	if err == nil || !strings.Contains(err.Error(), "attestation key is 10 bytes") {
		t.Fatalf("err = %v, want the wrong-length refusal", err)
	}
	if len(*got) != 0 {
		t.Fatalf("a refused shipment reached the network: %d requests", len(*got))
	}
}

// TestShipSpecialistJobCompletion_AttestationRefusalIsPermanent: a 401
// specialist_job_attestation_invalid is ErrSpecialistJobRejected after ONE
// request — never retried, and the reason reaches the caller.
func TestShipSpecialistJobCompletion_AttestationRefusalIsPermanent(t *testing.T) {
	v := readSpecialistJobAttestationVector(t)
	srv, got := specialistJobServer(t, []int{http.StatusUnauthorized},
		`{"error":{"code":"specialist_job_attestation_invalid","message":"x","details":{"reason":"attestation_expired"}}}`)
	_, err := specialistJobClient(srv).ShipSpecialistJobCompletion(context.Background(), "tok", v.JobID,
		SpecialistJobCompletion{SchemaVersion: "specialist-job-v1", ExecutionNonce: "n", Kind: "inventory", Verdict: "inconclusive", Reason: "timeout"}, v.key(t))
	if !errors.Is(err, ErrSpecialistJobRejected) || !strings.Contains(err.Error(), "attestation_expired") {
		t.Fatalf("err = %v, want ErrSpecialistJobRejected naming the reason", err)
	}
	if len(*got) != 1 {
		t.Fatalf("requests = %d, want 1 (a refused attestation is permanent)", len(*got))
	}
}

// TestSpecialistJob_DecodesProvenance: the completed read's provenance and
// blocking_eligible decode (both absent on a job that is not completed).
func TestSpecialistJob_DecodesProvenance(t *testing.T) {
	for _, tc := range []struct {
		body       string
		provenance string
		eligible   bool
	}{
		{`{"job_id":"j","state":"completed","provenance":"runner_attested","blocking_eligible":true}`, "runner_attested", true},
		{`{"job_id":"j","state":"completed","provenance":"bearer","blocking_eligible":false}`, "bearer", false},
		{`{"job_id":"j","state":"running","blocking_eligible":false}`, "", false},
	} {
		var j SpecialistJob
		dec := json.NewDecoder(strings.NewReader(tc.body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&j); err != nil {
			t.Fatalf("%s: %v", tc.body, err)
		}
		if j.Provenance != tc.provenance || j.BlockingEligible != tc.eligible {
			t.Fatalf("%s decoded provenance=%q blocking_eligible=%v", tc.body, j.Provenance, j.BlockingEligible)
		}
	}
}

// reviewObligationWireSection reads one compact section of the shared golden
// testdata/wire/review_obligation_wire.json, the same bytes the backend's route
// and prompt tests post and compare.
func reviewObligationWireSection(t *testing.T, section string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "review_obligation_wire.json"))
	if err != nil {
		t.Fatalf("setup: read shared review-obligation golden: %v", err)
	}
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(b, &sections); err != nil {
		t.Fatalf("setup: decode shared review-obligation golden: %v", err)
	}
	raw, ok := sections[section]
	if !ok {
		t.Fatalf("setup: golden has no %q section", section)
	}
	return raw
}

// shipArgsFromGoldenFailureReport maps the golden failure report onto the args
// the real caller passes.
func shipArgsFromGoldenFailureReport(t *testing.T, priv ed25519.PrivateKey) ShipPullRequestArgs {
	t.Helper()
	var report struct {
		Outcome          string            `json:"outcome"`
		Category         string            `json:"category"`
		Reason           string            `json:"reason"`
		Branch           string            `json:"branch"`
		HeadSHA          string            `json:"head_sha"`
		BaseSHA          string            `json:"base_sha"`
		VerifiedTreeSHA  string            `json:"verified_tree_sha"`
		Title            string            `json:"title"`
		Body             string            `json:"body"`
		ReviewObligation *ReviewObligation `json:"review_obligation"`
	}
	if err := json.Unmarshal(reviewObligationWireSection(t, "failure_report"), &report); err != nil {
		t.Fatalf("setup: decode failure_report section: %v", err)
	}
	return ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: report.Outcome, Category: report.Category, Reason: report.Reason,
		Branch: report.Branch, HeadSHA: report.HeadSHA, BaseSHA: report.BaseSHA,
		TreeSHA: report.VerifiedTreeSHA, PRTitle: report.Title, PRBody: report.Body,
		ReviewObligation: report.ReviewObligation,
	}
}

// TestShipPullRequest_FailureReport_ObligationWire pins the marshalled report to
// the golden byte for byte, with review_obligation last after the held-commit text.
func TestShipPullRequest_FailureReport_ObligationWire(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	got := shipAndCapture(t, shipArgsFromGoldenFailureReport(t, priv))
	if want := string(reviewObligationWireSection(t, "failure_report")); got != want {
		t.Errorf("failure report bytes differ from the golden:\n got  %s\n want %s", got, want)
	}

	t.Run("no_obligation_keeps_legacy_bytes", func(t *testing.T) {
		args := shipArgsFromGoldenFailureReport(t, priv)
		args.ReviewObligation = nil
		if got := shipAndCapture(t, args); strings.Contains(got, "review_obligation") {
			t.Errorf("a report with no obligation must not carry the key: %s", got)
		}
	})
	t.Run("known_none_keeps_empty_list", func(t *testing.T) {
		args := shipArgsFromGoldenFailureReport(t, priv)
		args.ReviewObligation = &ReviewObligation{HeadSHA: args.HeadSHA, StageAttempt: "a", SupplementalScopeExemptions: []ScopeExemption{}}
		if got := shipAndCapture(t, args); !strings.Contains(got, `"supplemental_scope_exemptions":[]`) {
			t.Errorf("known none must marshal an empty list, not omit it: %s", got)
		}
	})
}

// TestShipPullRequest_FailureReport_ObligationNeverShrunk: the ladder yields the
// reason and PR text; the obligation has no rung and survives whole.
func TestShipPullRequest_FailureReport_ObligationNeverShrunk(t *testing.T) {
	obligation := &ReviewObligation{HeadSHA: "deadbeef", StageAttempt: "attempt-1"}
	for i := range 40 {
		obligation.SupplementalScopeExemptions = append(obligation.SupplementalScopeExemptions,
			ScopeExemption{Path: fmt.Sprintf("backend/internal/foo/file_%03d.go", i), Reason: strings.Repeat("r", 200)})
	}
	expanding := strings.Repeat("<>&\\\x01", 20*1024)
	got := shipAndCapture(t, ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Outcome: "failed", Category: "C", Reason: strings.Repeat("<&", 40*1024),
		Branch: "b", HeadSHA: "deadbeef", BaseSHA: "feedface", TreeSHA: "tree",
		PRTitle: expanding, PRBody: expanding,
		ReviewObligation: obligation,
	})
	if len(got) > MaxPullRequestReportBytes {
		t.Fatalf("report = %d bytes, want <= %d", len(got), MaxPullRequestReportBytes)
	}
	var decoded struct {
		HeadSHA          string            `json:"head_sha"`
		ReviewObligation *ReviewObligation `json:"review_obligation"`
	}
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.HeadSHA != "deadbeef" {
		t.Errorf("head = %q, the checkpoint must survive the ladder", decoded.HeadSHA)
	}
	if !reflect.DeepEqual(decoded.ReviewObligation, obligation) {
		t.Errorf("obligation was altered by the ladder: got %d paths, want %d",
			len(decoded.ReviewObligation.SupplementalScopeExemptions), len(obligation.SupplementalScopeExemptions))
	}
}

// oversizedObligation cannot fit the report cap, so the ladder reports false.
func oversizedObligation() *ReviewObligation {
	obligation := &ReviewObligation{HeadSHA: "deadbeef", StageAttempt: "attempt-1"}
	for i := range 400 {
		obligation.SupplementalScopeExemptions = append(obligation.SupplementalScopeExemptions,
			ScopeExemption{Path: fmt.Sprintf("backend/internal/foo/file_%03d.go", i), Reason: strings.Repeat("r", 200)})
	}
	return obligation
}

// assertNoFailureCheckpoint fails on any checkpoint coordinate, kind, PR text or
// obligation in a report's bytes.
func assertNoFailureCheckpoint(t *testing.T, body string) {
	t.Helper()
	for _, key := range []string{"branch", "head_sha", "base_sha", "verified_tree_sha", "resume_kind", "title", "body", "review_obligation"} {
		if strings.Contains(body, `"`+key+`"`) {
			t.Errorf("report still carries %q: %.200s", key, body)
		}
	}
}

// TestShipPullRequest_FailureReport_TooLarge_DropsWholeCheckpoint: a required set
// that cannot fit gives up every coordinate with it, so the report never reads as a
// resumable carrier owing nothing, and the diagnosis survives.
func TestShipPullRequest_FailureReport_TooLarge_DropsWholeCheckpoint(t *testing.T) {
	args := ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Outcome: "failed", Category: "C", Reason: "open pull request: forge returned 502",
		Branch: "b", HeadSHA: "deadbeef", BaseSHA: "feedface", TreeSHA: "tree", ResumeKind: "push",
		PRTitle: "title", PRBody: "body",
		ReviewObligation: oversizedObligation(),
	}
	t.Run("first_post", func(t *testing.T) {
		got := shipAndCapture(t, args)
		assertNoFailureCheckpoint(t, got)
		if len(got) > MaxPullRequestReportBytes {
			t.Errorf("report = %d bytes, want <= %d", len(got), MaxPullRequestReportBytes)
		}
		if !strings.Contains(got, "forge returned 502") {
			t.Errorf("the cleared report must keep its diagnosis: %.200s", got)
		}
	})
	t.Run("no_required_set_keeps_coordinates", func(t *testing.T) {
		// A report the ladder cannot fit for any other reason keeps today's shape:
		// only a non-empty required set costs the checkpoint.
		for name, obligation := range map[string]*ReviewObligation{
			"no_obligation": nil,
			"known_none":    {HeadSHA: "deadbeef", StageAttempt: "attempt-1", SupplementalScopeExemptions: []ScopeExemption{}},
		} {
			legacy := args
			legacy.Branch = strings.Repeat("b", MaxPullRequestReportBytes+1)
			legacy.ReviewObligation = obligation
			if got := shipAndCapture(t, legacy); !strings.Contains(got, `"head_sha":"deadbeef"`) {
				t.Errorf("%s: report lost its coordinates: %.200s", name, got)
			}
		}
	})
	t.Run("413_rung_does_not_restore_it", func(t *testing.T) {
		var bodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			if len(bodies) == 1 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{}`)
		}))
		defer srv.Close()
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		withKey := args
		withKey.PrivateKey = priv
		if _, err := quickClient(srv).ShipPullRequest(context.Background(), withKey); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		if len(bodies) != 2 {
			t.Fatalf("POSTs = %d, want 2", len(bodies))
		}
		assertNoFailureCheckpoint(t, bodies[1])
	})
}

// TestShipPullRequest_FailureReport_Aggressive413Rung_CarriesObligation: the
// aggressive rung may drop PR text but never the obligation beside its coordinates.
func TestShipPullRequest_FailureReport_Aggressive413Rung_CarriesObligation(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	args := shipArgsFromGoldenFailureReport(t, priv)
	if _, err := quickClient(srv).ShipPullRequest(context.Background(), args); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("POSTs = %d, want 2", len(bodies))
	}
	var decoded struct {
		HeadSHA          string            `json:"head_sha"`
		Title            string            `json:"title"`
		ReviewObligation *ReviewObligation `json:"review_obligation"`
	}
	if err := json.Unmarshal([]byte(bodies[1]), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.HeadSHA != args.HeadSHA || decoded.Title != "" {
		t.Errorf("the rung keeps coordinates and drops PR text: %+v", decoded)
	}
	if !reflect.DeepEqual(decoded.ReviewObligation, args.ReviewObligation) {
		t.Errorf("the 413 rung must carry the obligation: got %+v", decoded.ReviewObligation)
	}
}

// TestShipPullRequest_ParkBody_CarriesObligation pins the park report's key, last
// in the body, and its absence with no obligation.
func TestShipPullRequest_ParkBody_CarriesObligation(t *testing.T) {
	obligation := &ReviewObligation{
		HeadSHA: "deadbeef", StageAttempt: "attempt-1",
		SupplementalScopeExemptions: []ScopeExemption{{Path: "a.go", Reason: "r"}},
	}
	args := ShipPullRequestArgs{
		RunID: "r", StageID: "s", Outcome: "scope_park",
		Branch: "b", HeadSHA: "deadbeef", BaseSHA: "feedface", TreeSHA: "tree",
		MissingPaths: []string{"b.go"}, PRTitle: "t", PRBody: "p",
		ReviewObligation: obligation,
	}
	got := shipAndCapture(t, args)
	wantKey, err := json.Marshal(obligation)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, `,"review_obligation":`+string(wantKey)+`}`) {
		t.Errorf("park body must end with its obligation: %s", got)
	}
	args.ReviewObligation = nil
	if got := shipAndCapture(t, args); strings.Contains(got, "review_obligation") {
		t.Errorf("a park with no obligation must not carry the key: %s", got)
	}
}

// TestFetchPrompt_DecodesReviewObligation reads the golden's prompt fields, and
// keeps absent, null and empty lists apart.
func TestFetchPrompt_DecodesReviewObligation(t *testing.T) {
	envelope := func(fields string) string {
		return `{"stage_id":"s","stage_type":"implement","prompt":"hi"` + fields + `}`
	}
	golden := strings.TrimPrefix(string(reviewObligationWireSection(t, "prompt_fields")), "{")
	golden = "," + strings.TrimSuffix(golden, "}")
	for _, tc := range []struct {
		name       string
		body       string
		wantNil    bool
		wantListed bool
		wantLen    int
		wantFlag   bool
	}{
		{name: "golden", body: envelope(golden), wantListed: true, wantLen: 1, wantFlag: true},
		{name: "absent", body: envelope(""), wantNil: true},
		{name: "null_list", body: envelope(`,"held_commit_review_obligation":{"head_sha":"h","stage_attempt":"a","supplemental_scope_exemptions":null}`)},
		{name: "empty_list", body: envelope(`,"held_commit_review_obligation":{"head_sha":"h","stage_attempt":"a","supplemental_scope_exemptions":[]}`), wantListed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, priv, _ := ed25519.GenerateKey(rand.Reader)
			got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv})
			if err != nil {
				t.Fatalf("FetchPrompt: %v", err)
			}
			if got.SupportsReviewObligationResume != tc.wantFlag {
				t.Errorf("flag = %t, want %t", got.SupportsReviewObligationResume, tc.wantFlag)
			}
			if got.HeldCommitReviewObligation == nil {
				if !tc.wantNil {
					t.Fatal("obligation decoded nil")
				}
				return
			}
			if tc.wantNil {
				t.Fatalf("obligation = %+v, want nil", got.HeldCommitReviewObligation)
			}
			list := got.HeldCommitReviewObligation.SupplementalScopeExemptions
			if (list != nil) != tc.wantListed || len(list) != tc.wantLen {
				t.Errorf("list = %#v, want listed=%t len=%d", list, tc.wantListed, tc.wantLen)
			}
		})
	}
}

// liveScriptServer answers each POST through a per-test script. A held handler
// waits on release or its request context, so a client that stops ends the hold
// and t.Cleanup frees everything.
type liveScriptServer struct {
	mu      sync.Mutex
	bodies  [][]byte
	sigs    []string
	release chan struct{}
}

func (l *liveScriptServer) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.bodies)
}

func (l *liveScriptServer) hold(r *http.Request) {
	select {
	case <-l.release:
	case <-r.Context().Done():
	}
}

func newLiveScriptClient(t *testing.T, script func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request)) (*Client, *liveScriptServer) {
	t.Helper()
	l := &liveScriptServer{release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		l.bodies = append(l.bodies, b)
		l.sigs = append(l.sigs, r.Header.Get("X-Fishhawk-Signature"))
		n := len(l.bodies)
		l.mu.Unlock()
		script(l, n, w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(l.release) })
	c := New(srv.URL)
	c.HTTP = &http.Client{Timeout: 30 * time.Second}
	c.MaxRetries = 3
	c.Backoff = 10 * time.Millisecond
	c.LivePassSettleAllowance = 200 * time.Millisecond
	return c, l
}

// writeInFlight answers review_round_in_flight with the given header values; an
// empty value omits its header.
func writeInFlight(w http.ResponseWriter, remaining, retryAfter string) {
	writeLiveEnvelope(w, http.StatusServiceUnavailable, codeReviewRoundInFlight, remaining, retryAfter)
}

func writeLiveEnvelope(w http.ResponseWriter, status int, code, remaining, retryAfter string) {
	if remaining != "" {
		w.Header().Set(ReviewPassRemainingHeader, remaining)
	}
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"m"}}`, code)
}

func hijackClose(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("setup: hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func livePassArgs(t *testing.T) ShipPullRequestArgs {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return ShipPullRequestArgs{RunID: "r", StageID: "s", Body: []byte(`{"pr_number":1}`), PrivateKey: priv}
}

// shipBounded fails on the per-test clock rather than a global timeout: a mutant
// that loses a bound fails here with a named message.
func shipBounded(t *testing.T, c *Client, ctx context.Context, args ShipPullRequestArgs, within time.Duration) (*ShipPullRequestResult, error) {
	t.Helper()
	type result struct {
		out *ShipPullRequestResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := c.ShipPullRequest(ctx, args)
		done <- result{out, err}
	}()
	select {
	case got := <-done:
		return got.out, got.err
	case <-time.After(within):
		t.Fatalf("ShipPullRequest still running after %s: the bound did not govern this path", within)
		return nil, nil
	}
}

// liveBoundTolerance is the slack on a test's stated bound.
const liveBoundTolerance = 2 * time.Second

// TestShipPullRequest_LivePass_ExceedsBlipWindow_CompletesOnce: a pass outliving the
// client timeout and more answers than the blip budget still completes, re-posting
// identical signed bytes.
func TestShipPullRequest_LivePass_ExceedsBlipWindow_CompletesOnce(t *testing.T) {
	inFlightAnswers := DefaultMaxRetries + 2
	c, l := newLiveScriptClient(t, func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request) {
		switch {
		case n == 1:
			select {
			case <-time.After(600 * time.Millisecond):
			case <-l.release:
			}
		case n <= 1+inFlightAnswers:
			writeInFlight(w, "120", "1")
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"a","idempotent":true}`)
		}
	})
	c.HTTP = &http.Client{Timeout: 300 * time.Millisecond}
	c.MaxRetries = 0 // DefaultMaxRetries: the real blip budget
	out, err := shipBounded(t, c, context.Background(), livePassArgs(t), time.Duration(inFlightAnswers)*time.Second+10*time.Second)
	if err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if !out.Idempotent {
		t.Errorf("result = %+v, want the idempotent answer", out)
	}
	if got, want := l.count(), inFlightAnswers+2; got != want {
		t.Errorf("POSTs = %d, want %d", got, want)
	}
	for i := range l.bodies {
		if !bytes.Equal(l.bodies[i], l.bodies[0]) || l.sigs[i] != l.sigs[0] {
			t.Errorf("POST %d differs from the first: every continuation re-posts the same signed bytes", i)
		}
	}
}

func TestShipPullRequest_LivePass_Outcomes(t *testing.T) {
	t.Run("reject_settled_200", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				writeInFlight(w, "30", "1")
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"a","idempotent":true}`)
		})
		out, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second)
		if err != nil || !out.Idempotent {
			t.Fatalf("result = %+v, %v; a settled answer decides", out, err)
		}
		if l.count() != 2 {
			t.Errorf("POSTs = %d, want 2", l.count())
		}
	})
	t.Run("lost_409", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				writeInFlight(w, "30", "1")
				return
			}
			writeLiveEnvelope(w, http.StatusConflict, "review_round_interrupted", "", "")
		})
		_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second)
		if err == nil || errors.Is(err, ErrLivePassBudgetExhausted) || !strings.Contains(err.Error(), "409") {
			t.Fatalf("err = %v, want the 409 itself", err)
		}
		if l.count() != 2 {
			t.Errorf("POSTs = %d, want 2: a lost pass stops at once", l.count())
		}
	})
	t.Run("deadline", func(t *testing.T) {
		t.Parallel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "1", "1")
		})
		_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 1200*time.Millisecond+liveBoundTolerance)
		if !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want ErrLivePassBudgetExhausted", err)
		}
	})
	t.Run("not_extended", func(t *testing.T) {
		t.Parallel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, fmt.Sprint(1+(n-1)*100), "1")
		})
		_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 1200*time.Millisecond+liveBoundTolerance)
		if !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the first answer's bound to hold", err)
		}
	})
	t.Run("caller_cancel", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "120", "60")
			time.AfterFunc(100*time.Millisecond, cancel)
		})
		_, err := shipBounded(t, c, ctx, livePassArgs(t), liveBoundTolerance)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the caller's cancellation", err)
		}
	})
	t.Run("never_latched_keeps_caller_error", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			time.AfterFunc(50*time.Millisecond, cancel)
		})
		c.Backoff = time.Minute
		_, err := shipBounded(t, c, ctx, livePassArgs(t), liveBoundTolerance)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the plain cancellation with no bound latched", err)
		}
	})
	t.Run("caller_deadline", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "120", "60")
		})
		_, err := shipBounded(t, c, ctx, livePassArgs(t), liveBoundTolerance)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the caller's deadline", err)
		}
	})
}

// TestShipPullRequest_LivePass_OtherFiveHundreds_StayBlip: every answer short of the
// exact live one spends the ordinary budget, however close it looks.
func TestShipPullRequest_LivePass_OtherFiveHundreds_StayBlip(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"plain_503": func(w http.ResponseWriter) {
			w.Header().Set(ReviewPassRemainingHeader, "30")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "service unavailable")
		},
		"interrupted_with_live_headers": func(w http.ResponseWriter) {
			writeLiveEnvelope(w, http.StatusServiceUnavailable, "review_round_interrupted", "30", "1")
		},
		"no_remaining_header": func(w http.ResponseWriter) { writeInFlight(w, "", "1") },
		"zero":                func(w http.ResponseWriter) { writeInFlight(w, "0", "1") },
		"negative":            func(w http.ResponseWriter) { writeInFlight(w, "-5", "1") },
		"over_24h":            func(w http.ResponseWriter) { writeInFlight(w, "86401", "1") },
		"non_numeric":         func(w http.ResponseWriter) { writeInFlight(w, "soon", "1") },
		"no_envelope": func(w http.ResponseWriter) {
			w.Header().Set(ReviewPassRemainingHeader, "30")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, codeReviewRoundInFlight)
		},
		"in_flight_code_on_500": func(w http.ResponseWriter) {
			writeLiveEnvelope(w, http.StatusInternalServerError, codeReviewRoundInFlight, "30", "1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, l := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
				answer(w)
			})
			c.LivePassSettleAllowance = 1500 * time.Millisecond
			_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 30*time.Second)
			if err == nil || errors.Is(err, ErrLivePassBudgetExhausted) || !strings.Contains(err.Error(), "exhausted retries") {
				t.Fatalf("err = %v, want the ordinary exhausted-retries error", err)
			}
			if got, want := l.count(), c.MaxRetries+1; got != want {
				t.Errorf("POSTs = %d, want %d: this answer proves no live pass", got, want)
			}
		})
	}
}

func TestShipPullRequest_LivePass_BlipDuringContinuation(t *testing.T) {
	t.Run("network_error_does_not_end_it", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			switch n {
			case 1, 3:
				writeInFlight(w, "30", "1")
			case 2, 4:
				hijackClose(t, w)
			default:
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"a"}`)
			}
		})
		c.MaxRetries = 1
		out, err := shipBounded(t, c, context.Background(), livePassArgs(t), 15*time.Second)
		if err != nil || out.ID != "a" {
			t.Fatalf("result = %+v, %v: each live answer refills the blip budget", out, err)
		}
		if l.count() != 5 {
			t.Errorf("POSTs = %d, want 5", l.count())
		}
	})
	t.Run("live_resets_custom_backoff", func(t *testing.T) {
		t.Parallel()
		// Four ordinary 503s double a custom Backoff of 100ms to 1600ms. The live
		// answer then fixes a 2s bound and must restore 100ms; a kept 1600ms sleep
		// after the next ordinary 503 would outlast that bound.
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			switch {
			case n <= 4 || n == 6:
				w.WriteHeader(http.StatusServiceUnavailable)
			case n == 5:
				writeInFlight(w, "1", "1")
			default:
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"a"}`)
			}
		})
		c.MaxRetries = 5
		c.Backoff = 100 * time.Millisecond
		c.LivePassSettleAllowance = time.Second
		out, err := shipBounded(t, c, context.Background(), livePassArgs(t), 15*time.Second)
		if err != nil || out.ID != "a" {
			t.Fatalf("result = %+v, %v: the next POST must land inside the bound", out, err)
		}
		if l.count() != 7 {
			t.Errorf("POSTs = %d, want 7", l.count())
		}
	})
}

// TestShipPullRequest_LivePass_FailureReportNeverWaits: a runner's failure report
// must land while a pass is live, so it spends only the blip budget.
func TestShipPullRequest_LivePass_FailureReportNeverWaits(t *testing.T) {
	c, l := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
		writeInFlight(w, "120", "60")
	})
	args := livePassArgs(t)
	args.Outcome, args.Category, args.Reason = "failed", "C", "boom"
	_, err := shipBounded(t, c, context.Background(), args, liveBoundTolerance)
	if err == nil || errors.Is(err, ErrLivePassBudgetExhausted) {
		t.Fatalf("err = %v, want the ordinary exhausted-retries error", err)
	}
	if got, want := l.count(), c.MaxRetries+1; got != want {
		t.Errorf("POSTs = %d, want %d", got, want)
	}
}

// TestShipPullRequest_LivePass_TerminalEgressUntouched: the continuation never
// reads, arms, spends or resets the shared terminal-egress phase.
func TestShipPullRequest_LivePass_TerminalEgressUntouched(t *testing.T) {
	settles := func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			writeInFlight(w, "30", "1")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	}
	exhausts := func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
		writeInFlight(w, "1", "1")
	}
	t.Run("not_armed_stays_zero", func(t *testing.T) {
		t.Parallel()
		c, _ := newLiveScriptClient(t, settles)
		if _, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		if got := c.terminalEgressDeadline.Load(); got != 0 {
			t.Errorf("phase armed to %d by a pull-request upload", got)
		}
	})
	const armed = int64(4242424242)
	t.Run("armed_unchanged_after_success", func(t *testing.T) {
		t.Parallel()
		c, _ := newLiveScriptClient(t, settles)
		c.terminalEgressDeadline.Store(armed)
		if _, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		if got := c.terminalEgressDeadline.Load(); got != armed {
			t.Errorf("phase = %d, want it unchanged at %d", got, armed)
		}
	})
	t.Run("armed_unchanged_after_exhaustion", func(t *testing.T) {
		t.Parallel()
		c, _ := newLiveScriptClient(t, exhausts)
		c.terminalEgressDeadline.Store(armed)
		if _, err := shipBounded(t, c, context.Background(), livePassArgs(t), 1200*time.Millisecond+liveBoundTolerance); !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want ErrLivePassBudgetExhausted", err)
		}
		if got := c.terminalEgressDeadline.Load(); got != armed {
			t.Errorf("phase = %d, want it unchanged at %d", got, armed)
		}
	})
	t.Run("later_ship_trace_full_budget", func(t *testing.T) {
		t.Parallel()
		var traceCalls int
		var mu sync.Mutex
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "pull-request") {
				writeInFlight(w, "1", "1")
				return
			}
			mu.Lock()
			traceCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		})
		c.TerminalMaxRetries = 3
		c.TerminalBackoff = time.Millisecond
		c.TerminalBackoffCap = time.Millisecond
		args := livePassArgs(t)
		if _, err := shipBounded(t, c, context.Background(), args, 1200*time.Millisecond+liveBoundTolerance); !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want ErrLivePassBudgetExhausted", err)
		}
		if _, err := c.ShipTrace(context.Background(), ShipArgs{RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: args.PrivateKey}); err == nil {
			t.Fatal("ShipTrace against a failing server must fail")
		}
		mu.Lock()
		defer mu.Unlock()
		if want := c.TerminalMaxRetries + 1; traceCalls != want {
			t.Errorf("ShipTrace attempts = %d, want its full budget %d", traceCalls, want)
		}
	})
}

// TestShipPullRequest_LivePass_GoldenSection reads the backend's live answer from
// the shared golden, truncated exactly as the 5xx arm reads it.
func TestShipPullRequest_LivePass_GoldenSection(t *testing.T) {
	var section struct {
		Status   int               `json:"status"`
		Headers  map[string]string `json:"headers"`
		Envelope json.RawMessage   `json:"envelope"`
	}
	if err := json.Unmarshal(reviewObligationWireSection(t, "review_round_in_flight"), &section); err != nil {
		t.Fatalf("setup: decode section: %v", err)
	}
	resp := &http.Response{StatusCode: section.Status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(section.Envelope))}
	for k, v := range section.Headers {
		resp.Header.Set(k, v)
	}
	if resp.Header.Get(ReviewPassRemainingHeader) == "" {
		t.Fatalf("golden has no %s header: the wire name drifted", ReviewPassRemainingHeader)
	}
	now := time.Now()
	live := livePassContinuation{allowance: DefaultLivePassSettleAllowance}
	wait, isLive, latched, err := live.next(resp, readBriefBody(resp), "", now)
	if err != nil || !isLive || !latched {
		t.Fatalf("next = %s, %t, %t, %v; the golden answer is a live pass", wait, isLive, latched, err)
	}
	if wait != 15*time.Second {
		t.Errorf("wait = %s, want the golden's Retry-After", wait)
	}
	if want := now.Add(90*time.Second + DefaultLivePassSettleAllowance); !live.deadline.Equal(want) {
		t.Errorf("deadline = %s, want remaining plus allowance %s", live.deadline, want)
	}
}

type livePassRoundTripFunc func(*http.Request) (*http.Response, error)

func (f livePassRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type livePassObservedClose struct {
	io.ReadCloser
	afterClose func()
}

func (b livePassObservedClose) Close() error {
	err := b.ReadCloser.Close()
	b.afterClose()
	return err
}

// TestShipPullRequest_LivePass_BoundsWholeCall: the first live answer's bound
// governs every sleep, request, body read and retry of the remaining call. The kill
// is shipBounded's per-test clock, never a global timeout.
func TestShipPullRequest_LivePass_BoundsWholeCall(t *testing.T) {
	const within = 1200*time.Millisecond + liveBoundTolerance
	inFlightOnce := func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request, then func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request)) {
		if n == 1 {
			writeInFlight(w, "1", "1")
			return
		}
		then(l, n, w, r)
	}
	hang := func(l *liveScriptServer, _ int, _ http.ResponseWriter, r *http.Request) { l.hold(r) }
	stall := func(status int, partial string) func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request) {
		return func(l *liveScriptServer, _ int, w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, partial)
			w.(http.Flusher).Flush()
			l.hold(r)
		}
	}
	ordinary503 := func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	for _, tc := range []struct {
		name      string
		then      func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request)
		first     func(w http.ResponseWriter)
		backoff   time.Duration
		retries   int
		wantPosts int
	}{
		{
			name:      "retry_after_past_remainder",
			first:     func(w http.ResponseWriter) { writeInFlight(w, "1", "60") },
			then:      hang,
			wantPosts: 1,
		},
		{name: "next_request_hangs", then: hang},
		{name: "body_stall_200", then: stall(http.StatusOK, `{"id":"par`)},
		{name: "body_stall_503", then: stall(http.StatusServiceUnavailable, `{"error":{"code":"par`)},
		{name: "ordinary_503_after_live", then: ordinary503, backoff: 300 * time.Millisecond},
		{
			name: "transport_failure_after_live",
			then: func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
				hijackClose(t, w)
			},
			backoff: 300 * time.Millisecond,
		},
		{name: "retry_backoff_past_bound", then: ordinary503, backoff: 30 * time.Second, wantPosts: 2},
		{
			name: "final_attempt_hang_typed",
			then: func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request) {
				if n == 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				l.hold(r)
			},
			retries:   1,
			wantPosts: 3,
		},
		{
			name: "repeated_live_no_extension",
			then: func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
				writeInFlight(w, fmt.Sprint(n*100), "1")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, l := newLiveScriptClient(t, func(l *liveScriptServer, n int, w http.ResponseWriter, r *http.Request) {
				if n == 1 && tc.first != nil {
					tc.first(w)
					return
				}
				inFlightOnce(l, n, w, r, tc.then)
			})
			if tc.backoff != 0 {
				c.Backoff = tc.backoff
			}
			if tc.retries != 0 {
				c.MaxRetries = tc.retries
			}
			_, err := shipBounded(t, c, context.Background(), livePassArgs(t), within)
			if !errors.Is(err, ErrLivePassBudgetExhausted) {
				t.Fatalf("err = %v, want ErrLivePassBudgetExhausted", err)
			}
			if tc.wantPosts != 0 && l.count() != tc.wantPosts {
				t.Errorf("POSTs = %d, want %d", l.count(), tc.wantPosts)
			}
		})
	}

	t.Run("already_expired_before_next_iteration", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				writeInFlight(w, "1", "1")
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"service_unavailable"}}`)
		})
		// Keep enough room to receive the second response. Its exchange and body
		// read finish normally; Close crosses the REAL latched deadline before
		// returning, so the next loop iteration must begin already expired.
		c.LivePassSettleAllowance = time.Second
		c.HTTP.Timeout = 0 // the live-pass context, not Client.Timeout, owns this bound
		base := http.DefaultTransport
		attempts := 0
		expiredBeforeNext := false
		c.HTTP.Transport = livePassRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts > 2 {
				t.Errorf("POST attempted after expiry: attempt=%d, expired boundary reached=%t", attempts, expiredBeforeNext)
				return &http.Response{StatusCode: http.StatusConflict, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
			}
			resp, err := base.RoundTrip(req)
			if err != nil || attempts != 2 {
				return resp, err
			}
			deadline, ok := req.Context().Deadline()
			if !ok {
				t.Error("second request must carry the latched live-pass deadline")
				resp.StatusCode = http.StatusConflict // end a missing-bound mutant without a harness timeout
				return resp, nil
			}
			resp.Body = livePassObservedClose{ReadCloser: resp.Body, afterClose: func() {
				<-req.Context().Done()
				if !errors.Is(req.Context().Err(), context.DeadlineExceeded) || time.Now().Before(deadline) {
					t.Errorf("body Close must return after its latched deadline, got %v", req.Context().Err())
				}
				expiredBeforeNext = true
			}}
			return resp, nil
		})
		_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 2*time.Second+liveBoundTolerance)
		if !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Errorf("err = %v, want ErrLivePassBudgetExhausted", err)
		}
		if !expiredBeforeNext {
			t.Error("the completed response did not cross the latched deadline before the next iteration")
		}
		if attempts != 2 || l.count() != 2 {
			t.Errorf("HTTP attempts=%d, POSTs=%d, want two with none after the expired boundary", attempts, l.count())
		}
		t.Logf("expired boundary observed=%t; HTTP attempts=%d, POSTs=%d", expiredBeforeNext, attempts, l.count())
	})

	t.Run("earlier_caller_deadline", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "120", "60")
		})
		_, err := shipBounded(t, c, ctx, livePassArgs(t), within)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the caller's own deadline", err)
		}
	})
	t.Run("caller_cancel_during_wait", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c, _ := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "120", "60")
			time.AfterFunc(100*time.Millisecond, cancel)
		})
		_, err := shipBounded(t, c, ctx, livePassArgs(t), within)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the caller's own cancellation", err)
		}
	})
	// A long pass whose answer arrives inside the bound decides, on a wider bound so
	// the green path cannot race the fixture's one-second poll.
	longPass := func(t *testing.T, status int, body string) (*ShipPullRequestResult, *liveScriptServer, error) {
		t.Helper()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				writeInFlight(w, "30", "1")
				return
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
		out, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second)
		return out, l, err
	}
	t.Run("long_pass_approve", func(t *testing.T) {
		t.Parallel()
		out, _, err := longPass(t, http.StatusCreated, `{"id":"a"}`)
		if err != nil || out.ID != "a" {
			t.Fatalf("result = %+v, %v", out, err)
		}
	})
	t.Run("long_pass_reject", func(t *testing.T) {
		t.Parallel()
		out, _, err := longPass(t, http.StatusOK, `{"id":"a","idempotent":true}`)
		if err != nil || !out.Idempotent {
			t.Fatalf("result = %+v, %v", out, err)
		}
	})
	t.Run("long_pass_lost", func(t *testing.T) {
		t.Parallel()
		_, l, err := longPass(t, http.StatusConflict, `{"error":{"code":"review_round_interrupted"}}`)
		if err == nil || !strings.Contains(err.Error(), "409") || errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the 409", err)
		}
		if l.count() != 2 {
			t.Errorf("POSTs = %d, want 2", l.count())
		}
	})
	t.Run("ordinary_retries_no_reset", func(t *testing.T) {
		t.Parallel()
		// Only a live answer refills the budget, so ordinary 503s under a wide bound
		// exhaust it with the ordinary error: the bound has not passed.
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, n int, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				writeInFlight(w, "30", "1")
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		c.MaxRetries = 2
		_, err := shipBounded(t, c, context.Background(), livePassArgs(t), 10*time.Second)
		if err == nil || errors.Is(err, ErrLivePassBudgetExhausted) || !strings.Contains(err.Error(), "exhausted retries") {
			t.Fatalf("err = %v, want the ordinary exhausted-retries error", err)
		}
		if got, want := l.count(), 1+c.MaxRetries+1; got != want {
			t.Errorf("POSTs = %d, want %d: an ordinary 503 must not reset the budget", got, want)
		}
	})
	t.Run("failed_report_after_exhaustion_posts", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, r *http.Request) {
			writeInFlight(w, "1", "1")
		})
		args := livePassArgs(t)
		if _, err := shipBounded(t, c, context.Background(), args, within); !errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want ErrLivePassBudgetExhausted", err)
		}
		before := l.count()
		report := args
		report.Body, report.Outcome, report.Category, report.Reason = nil, "failed", "C", "budget exhausted"
		_, err := shipBounded(t, c, context.Background(), report, within)
		if err == nil {
			t.Fatal("the scripted server keeps answering 503; want an error")
		}
		if got := l.count() - before; got != c.MaxRetries+1 {
			t.Errorf("later report POSTs = %d, want %d: exhaustion must leave the Client usable", got, c.MaxRetries+1)
		}
	})
	t.Run("failed_report_never_arms", func(t *testing.T) {
		t.Parallel()
		c, l := newLiveScriptClient(t, func(_ *liveScriptServer, _ int, w http.ResponseWriter, _ *http.Request) {
			writeInFlight(w, "1", "60")
		})
		args := livePassArgs(t)
		args.Body, args.Outcome, args.Category, args.Reason = nil, "failed", "C", "boom"
		_, err := shipBounded(t, c, context.Background(), args, liveBoundTolerance)
		if err == nil || errors.Is(err, ErrLivePassBudgetExhausted) {
			t.Fatalf("err = %v, want the ordinary exhausted-retries error", err)
		}
		if got, want := l.count(), c.MaxRetries+1; got != want {
			t.Errorf("POSTs = %d, want %d", got, want)
		}
	})
}

// TestLivePassContinuation_Next is unit-boundary evidence with an injected clock:
// over HTTP opCtx ends first and masks the response-after-deadline line.
func TestLivePassContinuation_Next(t *testing.T) {
	envelope := `{"error":{"code":"review_round_in_flight","message":"m"}}`
	answer := func(remaining string) *http.Response {
		h := http.Header{}
		h.Set(ReviewPassRemainingHeader, remaining)
		h.Set("Retry-After", "5")
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: h}
	}
	now := time.Unix(1_000, 0)
	t.Run("first_latches", func(t *testing.T) {
		l := livePassContinuation{allowance: time.Second}
		wait, isLive, latched, err := l.next(answer("10"), envelope, "", now)
		if err != nil || !isLive || !latched || wait != 5*time.Second {
			t.Fatalf("next = %s, %t, %t, %v", wait, isLive, latched, err)
		}
		if want := now.Add(11 * time.Second); !l.deadline.Equal(want) {
			t.Errorf("deadline = %s, want %s", l.deadline, want)
		}
	})
	t.Run("later_keeps_deadline", func(t *testing.T) {
		l := livePassContinuation{allowance: time.Second}
		_, _, _, _ = l.next(answer("10"), envelope, "", now)
		first := l.deadline
		_, isLive, latched, err := l.next(answer("1000"), envelope, "", now.Add(time.Second))
		if err != nil || !isLive || latched {
			t.Fatalf("isLive=%t latched=%t err=%v", isLive, latched, err)
		}
		if !l.deadline.Equal(first) {
			t.Errorf("deadline moved to %s from %s", l.deadline, first)
		}
	})
	t.Run("response_after_deadline", func(t *testing.T) {
		l := livePassContinuation{allowance: time.Second}
		_, _, _, _ = l.next(answer("10"), envelope, "", now)
		_, isLive, _, err := l.next(answer("10"), envelope, "", now.Add(time.Hour))
		if !errors.Is(err, ErrLivePassBudgetExhausted) || isLive {
			t.Fatalf("isLive=%t err=%v, want ErrLivePassBudgetExhausted", isLive, err)
		}
	})
	t.Run("outcome_not_live", func(t *testing.T) {
		l := livePassContinuation{allowance: time.Second}
		_, isLive, latched, err := l.next(answer("10"), envelope, "failed", now)
		if err != nil || isLive || latched || !l.deadline.IsZero() {
			t.Fatalf("isLive=%t latched=%t err=%v deadline=%s", isLive, latched, err, l.deadline)
		}
	})
}

func TestParseLivePassSeconds_Range(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"1":     time.Second,
		"90":    90 * time.Second,
		"86400": 24 * time.Hour,
	} {
		if got, ok := parseLivePassSeconds(raw, maxLivePassRemaining); !ok || got != want {
			t.Errorf("parse(%q) = %s, %t; want %s", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "0", "-1", "+5", "86401", "soon", "1.5", "99999999999999999999"} {
		if got, ok := parseLivePassSeconds(raw, maxLivePassRemaining); ok {
			t.Errorf("parse(%q) = %s, want not ok", raw, got)
		}
	}
}

func TestLivePassWait_Clamp(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":     defaultLivePassWait,
		"soon": defaultLivePassWait,
		"-3":   defaultLivePassWait,
		"0":    minLivePassWait,
		"1":    time.Second,
		"30":   30 * time.Second,
		"60":   maxLivePassWait,
		"3600": maxLivePassWait,
	} {
		if got := livePassWait(raw); got != want {
			t.Errorf("livePassWait(%q) = %s, want %s", raw, got, want)
		}
	}
}

// TestSliceGateConfigGoldenDecode pins the DECODE side of the slice_gate
// contract (#5498): the shared golden testdata/wire/slice_gate_prompt.json's
// `config` and `unavailable` blocks, served as the prompt's slice_gate
// through the real FetchPrompt, decode into SliceGateConfig with every field
// populated and re-marshal BYTE-EQUAL to the block. The backend's
// TestSliceGateConfigMatchesSharedGolden asserts its emitted bytes against
// the same blocks, so a tag rename on either side reddens one of the two. A
// response without the key decodes nil (not offered).
func TestSliceGateConfigGoldenDecode(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "slice_gate_prompt.json"))
	if err != nil {
		t.Fatalf("read shared slice_gate golden: %v", err)
	}
	var golden struct {
		Config      json.RawMessage `json:"config"`
		Unavailable json.RawMessage `json:"unavailable"`
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatalf("decode shared slice_gate golden: %v", err)
	}
	for _, tc := range []struct {
		name string
		raw  json.RawMessage
		want SliceGateConfig
	}{
		{"config", golden.Config, SliceGateConfig{
			FullGatePaths: []string{".fishhawk/workflows.yaml", "Makefile", "build/**", "notes/**", "vendor-blobs/**"},
			InertPaths:    []string{"docs/**"},
		}},
		{"unavailable", golden.Unavailable, SliceGateConfig{UnavailableReason: "surface_incomplete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if len(tc.raw) == 0 {
				t.Fatalf("golden has no %q block", tc.name)
			}
			fb, srv := newFakeBackend(t)
			priv, _ := makeKey(t, fb)
			fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h","slice_gate":` + string(tc.raw) + `}`
			got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
			if err != nil {
				t.Fatalf("FetchPrompt: %v", err)
			}
			if got.SliceGate == nil || !reflect.DeepEqual(*got.SliceGate, tc.want) {
				t.Fatalf("SliceGate = %+v, want %+v", got.SliceGate, tc.want)
			}
			re, err := json.Marshal(got.SliceGate)
			if err != nil {
				t.Fatal(err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, tc.raw); err != nil {
				t.Fatal(err)
			}
			if string(re) != compact.String() {
				t.Errorf("re-marshal = %s, golden = %s", re, compact.String())
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		priv, _ := makeKey(t, fb)
		fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h"}`
		got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
		if err != nil {
			t.Fatalf("FetchPrompt: %v", err)
		}
		if got.SliceGate != nil {
			t.Errorf("SliceGate = %+v, want nil when the key is absent", got.SliceGate)
		}
	})
}

// --- ADR-150 D3 (#5647): the train candidate report ---

// shipMergeCandidateCapture ships args to an in-test backend and returns the
// raw body and the capability header it received.
func shipMergeCandidateCapture(t *testing.T, args ShipPullRequestArgs) ([]byte, string) {
	t.Helper()
	var gotBody []byte
	var gotCaps string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotCaps = r.Header.Get(RunnerCapabilitiesHeader)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"transitioned":true}`)
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	args.RunID, args.StageID, args.PrivateKey = "r", "s", priv
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond}
	if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	return gotBody, gotCaps
}

// TestShipPullRequest_MergeCandidateTrainReportGolden: the marshalled train
// report body is byte-equal to the shared golden the backend's
// TestMergeCandidateTrainReport_GoldenRecordsAnchoredVerdict ships through the
// real handler.
func TestShipPullRequest_MergeCandidateTrainReportGolden(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "merge_candidate_train_report.json"))
	if err != nil {
		t.Fatalf("read shared golden: %v", err)
	}
	body, _ := shipMergeCandidateCapture(t, ShipPullRequestArgs{
		Outcome: OutcomeMergeCandidateVerified, Branch: "fishhawk/run-mcv",
		HeadSHA:                   "1111111111111111111111111111111111111111",
		MergeCandidateResult:      "passed",
		MergeCandidateOutputTail:  "base=3333333333333333333333333333333333333333\n",
		MergeCandidateCandidateID: "cand-5647-a",
		MergeCandidateDiffBaseSHA: "3333333333333333333333333333333333333333",
	})
	if !bytes.Equal(bytes.TrimSpace(body), bytes.TrimSpace(golden)) {
		t.Errorf("train report body =\n%s\nwant the shared golden\n%s", body, golden)
	}
}

// TestShipPullRequest_MergeCandidateDepthOneBodyUnchanged: a depth-1 report
// (no anchors) carries no train key, so its body is byte-identical to today's.
func TestShipPullRequest_MergeCandidateDepthOneBodyUnchanged(t *testing.T) {
	body, _ := shipMergeCandidateCapture(t, ShipPullRequestArgs{
		Outcome: OutcomeMergeCandidateVerified, Branch: "b", HeadSHA: "h", MergeCandidateResult: "passed",
		MergeCandidateOutputTail: "ok",
	})
	const want = `{"outcome":"merge_candidate_verified","branch":"b","head_sha":"h","merge_candidate_result":"passed","merge_candidate_output_tail":"ok"}`
	if string(body) != want {
		t.Errorf("depth-1 body = %s, want %s", body, want)
	}
}

// TestShipPullRequest_MergeCandidateTrainAnchorsSurviveTheBudget: a body cut to
// fit MaxPullRequestReportBytes keeps both anchors (shrink never cuts them).
func TestShipPullRequest_MergeCandidateTrainAnchorsSurviveTheBudget(t *testing.T) {
	body, _ := shipMergeCandidateCapture(t, ShipPullRequestArgs{
		Outcome: OutcomeMergeCandidateVerified, Branch: "b", HeadSHA: "h", MergeCandidateResult: "failed",
		MergeCandidateOutputTail:  strings.Repeat("<", MaxMergeCandidateOutputTailBytes),
		MergeCandidateFailures:    strings.Repeat("<", MaxMergeCandidateFailuresBytes),
		MergeCandidateReason:      strings.Repeat("<", MaxMergeCandidateReasonBytes),
		MergeCandidateCandidateID: "cand-5647-a",
		MergeCandidateDiffBaseSHA: "3333333333333333333333333333333333333333",
	})
	var got pullRequestMergeCandidateBody
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.MergeCandidateCandidateID != "cand-5647-a" || got.MergeCandidateDiffBaseSHA != "3333333333333333333333333333333333333333" {
		t.Errorf("anchors after the budget = %q/%q, want both intact", got.MergeCandidateCandidateID, got.MergeCandidateDiffBaseSHA)
	}
}

// TestShipPullRequest_SendsRunnerCapabilities: every ship request carries the
// capability header (#5647), on a merge-candidate report and on an ordinary
// failure report alike.
func TestShipPullRequest_SendsRunnerCapabilities(t *testing.T) {
	for name, args := range map[string]ShipPullRequestArgs{
		"merge_candidate_verified": {Outcome: OutcomeMergeCandidateVerified, Branch: "b", HeadSHA: "h", MergeCandidateResult: "passed"},
		"failed":                   {Outcome: "failed", Category: "B", Reason: "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			_, caps := shipMergeCandidateCapture(t, args)
			if caps != RunnerCapabilitiesValue() {
				t.Errorf("ship capability header = %q, want %q", caps, RunnerCapabilitiesValue())
			}
		})
	}
}

// amendParkFixtureBytes reads the shared amendment-park report fixture the
// backend park handler tests POST (#5412).
func amendParkFixtureBytes(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "wire", "amendment_park_report.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return bytes.TrimSpace(raw)
}

// amendParkShip ships an OutcomeAmendmentPark report built from the fixture's
// fields against a server answering status/body, and returns what the server
// received, how many requests it served and the call's error.
func amendParkShip(t *testing.T, answers []func(w http.ResponseWriter)) ([]byte, ed25519.PublicKey, string, int, error) {
	t.Helper()
	var fx struct {
		PendingAmendmentIDs []string `json:"pending_amendment_ids"`
		CheckpointRef       string   `json:"checkpoint_ref"`
		CheckpointSHA       string   `json:"checkpoint_sha"`
	}
	if err := json.Unmarshal(amendParkFixtureBytes(t), &fx); err != nil {
		t.Fatal(err)
	}
	var (
		mu       sync.Mutex
		received []byte
		sig      string
		hits     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		received, _ = io.ReadAll(r.Body)
		sig = r.Header.Get("X-Fishhawk-Signature")
		answer := answers[min(hits, len(answers)-1)]
		hits++
		answer(w)
	}))
	t.Cleanup(srv.Close)
	pub, priv, _ := ed25519.GenerateKey(nil)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 2, Backoff: time.Millisecond}
	_, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:               "11111111-1111-4111-8111-111111111111",
		StageID:             "22222222-2222-4222-8222-222222222222",
		Outcome:             OutcomeAmendmentPark,
		PrivateKey:          priv,
		PendingAmendmentIDs: fx.PendingAmendmentIDs,
		CheckpointRef:       fx.CheckpointRef,
		CheckpointSHA:       fx.CheckpointSHA,
	})
	mu.Lock()
	defer mu.Unlock()
	return received, pub, sig, hits, err
}

func amendParkAnswer(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// TestShipPullRequest_AmendmentPark_MatchesWireFixture pins the runner's
// amendment-park report bytes to the shared fixture the backend handler tests
// POST (#5412), and proves the body is signed with the args key.
func TestShipPullRequest_AmendmentPark_MatchesWireFixture(t *testing.T) {
	got, pub, sig, hits, err := amendParkShip(t, []func(http.ResponseWriter){
		amendParkAnswer(http.StatusOK, `{"stage_id":"s","outcome":"amendment_park","resumed":false}`),
	})
	if err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
	if want := amendParkFixtureBytes(t); !bytes.Equal(got, want) {
		t.Fatalf("amendment-park body drifted from testdata/wire/amendment_park_report.json:\n got: %s\nwant: %s", got, want)
	}
	digest := sha256.Sum256(got)
	rawSig, _ := hex.DecodeString(sig)
	if !ed25519.Verify(pub, digest[:], rawSig) {
		t.Fatal("amendment-park body is not signed with the args private key")
	}

	// The pin is fail-open: without it both checkpoint keys are omitted.
	b, _ := json.Marshal(pullRequestAmendmentParkBody{Outcome: OutcomeAmendmentPark, PendingAmendmentIDs: []string{"a"}})
	if want := `{"outcome":"amendment_park","pending_amendment_ids":["a"]}`; string(b) != want {
		t.Fatalf("unpinned body = %s, want %s", b, want)
	}
}

// TestShipPullRequest_AmendmentParkNotPending409_IsTypedSentinel: only a 409
// whose error code is exactly amendment_park_not_pending maps to
// ErrAmendmentParkNotPending (#5412). Every other 409 keeps the generic error,
// even one whose message quotes the not-pending code, and no 409 is retried.
func TestShipPullRequest_AmendmentParkNotPending409_IsTypedSentinel(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		sentinel bool
	}{
		{"not_pending", `{"error":{"code":"amendment_park_not_pending","message":"nothing pending"}}`, true},
		{"lost", `{"error":{"code":"amendment_park_lost","message":"lost"}}`, false},
		{"ineligible", `{"error":{"code":"amendment_park_ineligible","message":"fix-up"}}`, false},
		{"other_code_quoting_not_pending", `{"error":{"code":"amendment_park_lost","message":"not amendment_park_not_pending"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, hits, err := amendParkShip(t, []func(http.ResponseWriter){amendParkAnswer(http.StatusConflict, tc.body)})
			if err == nil {
				t.Fatal("a 409 must be an error")
			}
			if got := errors.Is(err, ErrAmendmentParkNotPending); got != tc.sentinel {
				t.Fatalf("errors.Is(err, ErrAmendmentParkNotPending) = %v, want %v (err: %v)", got, tc.sentinel, err)
			}
			if hits != 1 {
				t.Fatalf("hits = %d, want 1: a 409 is not retried", hits)
			}
		})
	}
}

// TestShipPullRequest_AmendmentPark_RetriesOn5xx: the park report rides the
// existing backoff on a 5xx like every other outcome (#5412).
func TestShipPullRequest_AmendmentPark_RetriesOn5xx(t *testing.T) {
	_, _, _, hits, err := amendParkShip(t, []func(http.ResponseWriter){
		amendParkAnswer(http.StatusServiceUnavailable, `{"error":{"code":"internal_error"}}`),
		amendParkAnswer(http.StatusOK, `{"stage_id":"s","outcome":"amendment_park"}`),
	})
	if err != nil || hits != 2 {
		t.Fatalf("err = %v, hits = %d; want nil after one retry", err, hits)
	}
}

// TestFetchPrompt_DecodesSupportsAmendmentPark: the runner reads the backend's
// supports_amendment_park capability bit (#5412), and an old backend that omits
// it decodes false, which keeps today's path.
func TestFetchPrompt_DecodesSupportsAmendmentPark(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"advertised":  {`{"stage_id":"s","stage_type":"implement","prompt":"hi","supports_amendment_park":true}`, true},
		"old_backend": {`{"stage_id":"s","stage_type":"implement","prompt":"hi"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			_, priv, _ := ed25519.GenerateKey(nil)
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
			got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv})
			if err != nil {
				t.Fatal(err)
			}
			if got.SupportsAmendmentPark != tc.want {
				t.Fatalf("SupportsAmendmentPark = %v, want %v", got.SupportsAmendmentPark, tc.want)
			}
		})
	}
}

// TestFetchPrompt_DecodesSupportsPatchCoverageOutcome: the runner reads the
// backend's supports_patch_coverage_outcome capability bit (#5825), and an old
// backend that omits it decodes false, which keeps every report byte-identical.
func TestFetchPrompt_DecodesSupportsPatchCoverageOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"advertised":  {`{"stage_id":"s","stage_type":"implement","prompt":"hi","supports_patch_coverage_outcome":true}`, true},
		"old_backend": {`{"stage_id":"s","stage_type":"implement","prompt":"hi"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			_, priv, _ := ed25519.GenerateKey(nil)
			c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
			got, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv})
			if err != nil {
				t.Fatal(err)
			}
			if got.SupportsPatchCoverageOutcome != tc.want {
				t.Fatalf("SupportsPatchCoverageOutcome = %v, want %v", got.SupportsPatchCoverageOutcome, tc.want)
			}
		})
	}
}

// TestShipPullRequest_MergeCandidateVerifiedBody_PatchCoverageOutcome (#5825):
// a merge-candidate report carries patch_coverage_outcome when the caller set
// it, the body WITHOUT it is exactly today's key set (byte-identical for a
// backend that never advertised the capability), and the shrink ladder never
// cuts it from an over-cap body.
func TestShipPullRequest_MergeCandidateVerifiedBody_PatchCoverageOutcome(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"merge_candidate_verified"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ship := func(args ShipPullRequestArgs) map[string]any {
		t.Helper()
		args.RunID, args.StageID, args.PrivateKey = "r", "s", priv
		args.Outcome = OutcomeMergeCandidateVerified
		if _, err := c.ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	base := ShipPullRequestArgs{Branch: "fishhawk/run-1", HeadSHA: "h1", MergeCandidateResult: "passed"}
	want := map[string]any{
		"outcome": "merge_candidate_verified", "branch": "fishhawk/run-1", "head_sha": "h1",
		"merge_candidate_result": "passed",
	}
	if got := ship(base); !reflect.DeepEqual(got, want) {
		t.Fatalf("no outcome: body = %v\nwant %v (byte-identical to today)", got, want)
	}

	withOutcome := base
	withOutcome.PatchCoverageOutcome = "passed"
	want["patch_coverage_outcome"] = "passed"
	if got := ship(withOutcome); !reflect.DeepEqual(got, want) {
		t.Fatalf("with outcome: body = %v\nwant %v", got, want)
	}

	overCap := withOutcome
	overCap.MergeCandidateResult = "failed"
	overCap.MergeCandidateOutputTail = strings.Repeat("<", MaxMergeCandidateOutputTailBytes)
	overCap.MergeCandidateFailures = strings.Repeat("<", MaxMergeCandidateFailuresBytes)
	overCap.MergeCandidateReason = strings.Repeat("<", MaxMergeCandidateReasonBytes)
	overCap.MergeCandidateFailureSummary = &MergeCandidateFailureSummary{Tests: []string{strings.Repeat("<", 200)}}
	got := ship(overCap)
	if len(raw) > MaxPullRequestReportBytes {
		t.Fatalf("fixture: body %d bytes is over the cap %d", len(raw), MaxPullRequestReportBytes)
	}
	if got["patch_coverage_outcome"] != "passed" {
		t.Errorf("shrunk body lost patch_coverage_outcome: %v", got["patch_coverage_outcome"])
	}
}

// TestFetchedPrompt_DecodesAcceptanceProvisionGolden decodes the shared golden
// testdata/wire/acceptance_provision_prompt.json — the exact subset the
// backend's REAL signed /prompt serves for an entitled target.provision
// acceptance stage (ADR-160 / #5989) — into FetchedPrompt and asserts every
// AcceptanceProvision field, so a tag drift on either side goes RED here as
// well as in the backend's golden comparison.
func TestFetchedPrompt_DecodesAcceptanceProvisionGolden(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "acceptance_provision_prompt.json"))
	if err != nil {
		t.Fatalf("setup: read shared acceptance-provision golden: %v", err)
	}
	var got FetchedPrompt
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	if got.StageType != "acceptance" || got.StageID != "59890000-0000-4000-8000-000000000003" {
		t.Errorf("stage = %q/%q, want the golden's acceptance stage", got.StageID, got.StageType)
	}
	if want := []string{"localhost:8090"}; !reflect.DeepEqual(got.EgressTargetHosts, want) {
		t.Errorf("EgressTargetHosts = %v, want %v", got.EgressTargetHosts, want)
	}
	if got.AcceptanceProvisioner != "" {
		t.Errorf("AcceptanceProvisioner = %q, want empty on a target.provision stage", got.AcceptanceProvisioner)
	}
	ap := got.AcceptanceProvision
	if ap == nil {
		t.Fatal("AcceptanceProvision = nil, want the golden block")
	}
	if want := []string{"scripts/dev", "preview", "provision-argv-sentinel-5989"}; !reflect.DeepEqual(ap.Argv, want) {
		t.Errorf("Argv = %v, want %v", ap.Argv, want)
	}
	if want := []string{"scripts/dev", "preview-down"}; !reflect.DeepEqual(ap.TeardownArgv, want) {
		t.Errorf("TeardownArgv = %v, want %v", ap.TeardownArgv, want)
	}
	if ap.TimeoutSecs == nil || *ap.TimeoutSecs != 900 {
		t.Errorf("TimeoutSecs = %v, want 900", ap.TimeoutSecs)
	}
	if ap.ReadyTimeoutSecs == nil || *ap.ReadyTimeoutSecs != 120 {
		t.Errorf("ReadyTimeoutSecs = %v, want 120", ap.ReadyTimeoutSecs)
	}
	if ap.Repo != "kuhlman-labs/fishhawk" {
		t.Errorf("Repo = %q, want kuhlman-labs/fishhawk", ap.Repo)
	}
}

// TestFetchedPrompt_VerifyScopedPrepassDecodesSharedGolden decodes the shared
// golden testdata/wire/verify_scoped_prepass_prompt.json — the exact subset
// the backend's REAL /prompt and /prompt-render handlers emit for a pinned
// spec declaring executor.verify.scoped_prepass: never (E118.30 / #6000) —
// first directly into FetchedPrompt, then through the REAL FetchPrompt client
// against a fake backend serving those bytes. A tag drift on either side goes
// RED here as well as in the backend's golden comparison.
func TestFetchedPrompt_VerifyScopedPrepassDecodesSharedGolden(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "verify_scoped_prepass_prompt.json"))
	if err != nil {
		t.Fatalf("setup: read shared verify_scoped_prepass golden: %v", err)
	}
	check := func(where string, got *FetchedPrompt) {
		t.Helper()
		if got.VerifyScopedPrepass != "never" {
			t.Errorf("%s: VerifyScopedPrepass = %q, want never", where, got.VerifyScopedPrepass)
		}
		if got.StageType != "implement" || got.VerifyCommand != "scripts/test verify" {
			t.Errorf("%s: stage_type/verify_command = %q/%q, want implement/scripts/test verify", where, got.StageType, got.VerifyCommand)
		}
	}
	var direct FetchedPrompt
	if err := json.Unmarshal(b, &direct); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	check("json.Unmarshal", &direct)

	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = string(b)
	got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	check("FetchPrompt", got)
}

// TestFetchPrompt_VerifyScopedPrepassOmittedWhenAbsent: a backend that serves
// no verify_scoped_prepass (a silent spec, or a fishhawkd predating the
// field) decodes to "", which the runner treats as the spec being silent.
func TestFetchPrompt_VerifyScopedPrepassOmittedWhenAbsent(t *testing.T) {
	fb, srv := newFakeBackend(t)
	priv, _ := makeKey(t, fb)
	fb.promptBody = `{"stage_id":"stage-abc","stage_type":"implement","prompt":"p","prompt_hash":"h","verify_command":"scripts/test verify"}`
	got, err := quickClient(srv).FetchPrompt(context.Background(), FetchPromptArgs{StageID: "stage-abc", PrivateKey: priv})
	if err != nil {
		t.Fatalf("FetchPrompt: %v", err)
	}
	if got.VerifyScopedPrepass != "" {
		t.Errorf("VerifyScopedPrepass = %q, want empty when absent", got.VerifyScopedPrepass)
	}
}

const (
	mintStageID        = "531bc5cc-1b16-4a6e-a88d-f587a83045f0"
	mintBaseSHA        = "A0123456789B0123456789C0123456789D012345"
	mintSignedBody     = `{"stage_id":"` + mintStageID + `","stage_attempt":"pin","base_sha":"` + mintBaseSHA + `"}`
	legacyMintResponse = `{"token":"fhm_fixture","run_id":"example","token_id":"test","expires_at":"2026-12-01T00:00:00Z"}`
)

func TestNewMCPTokenBinding(t *testing.T) {
	for _, tc := range []struct{ name, id, attempt, base string }{
		{"stage-empty", "", "pin", mintBaseSHA},
		{"stage-invalid", "g" + mintStageID[1:], "pin", mintBaseSHA},
		{"stage-compact", strings.ReplaceAll(mintStageID, "-", ""), "pin", mintBaseSHA},
		{"stage-zero", "00000000-0000-0000-0000-000000000000", "pin", mintBaseSHA},
		{"attempt-empty", mintStageID, "", mintBaseSHA},
		{"attempt-space", mintStageID, " \t\u2003", mintBaseSHA},
		{"attempt-invalid", mintStageID, "\xff", mintBaseSHA},
		{"base-empty", mintStageID, "pin", ""},
		{"base-short", mintStageID, "pin", mintBaseSHA[1:]},
		{"base-long", mintStageID, "pin", mintBaseSHA + "0"},
		{"base-invalid", mintStageID, "pin", "g" + mintBaseSHA[1:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if NewMCPTokenBinding(tc.id, tc.attempt, tc.base) != nil {
				t.Error("unusable coordinates selected bound mint")
			}
		})
	}
}

func checkMintPost(t *testing.T, r *http.Request, pub ed25519.PublicKey, want string) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil || string(data) != want || r.ContentLength != int64(len(want)) || r.Method != "POST" || r.URL.Path != "/v0/runs/example/mcp-token" ||
		r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
		t.Error("unexpected mint method, endpoint, length, headers or signed bytes")
	}
	if r.Header.Values("Authorization") != nil || r.Header.Values("Cookie") != nil {
		t.Error("mint sent ambient credentials")
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
	sum := sha256.Sum256(data)
	other := sha256.Sum256(append(data, ' '))
	if err != nil || !ed25519.Verify(pub, sum[:], sig) || ed25519.Verify(pub, other[:], sig) {
		t.Error("signature did not bind exact received body")
	}
}

func TestFetchMCPToken_SignedBinding(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	for _, tc := range []struct {
		name    string
		binding *MCPTokenBinding
		want    string
	}{
		{"bound", NewMCPTokenBinding(mintStageID, "pin", mintBaseSHA), mintSignedBody},
		{"opaque", NewMCPTokenBinding(mintStageID, " pin<&> ", mintBaseSHA), strings.Replace(mintSignedBody, "pin", ` pin\u003c\u0026\u003e `, 1)},
		{"empty", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				checkMintPost(t, r, pub, tc.want)
				w.WriteHeader(201)
				_, _ = io.WriteString(w, legacyMintResponse)
			}))
			defer peer.Close()
			result, err := New(peer.URL).FetchMCPToken(t.Context(), FetchMCPTokenArgs{RunID: "example", PrivateKey: priv, Binding: tc.binding})
			if err != nil || calls.Load() != 1 || result.Token != "fhm_fixture" {
				t.Fatal("expected one successful signed mint")
			}
		})
	}
}

func TestPlanDefectMintMixedVersions(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkMintPost(t, r, pub, mintSignedBody)
		w.WriteHeader(201)
		_, _ = io.WriteString(w, legacyMintResponse)
	}))
	defer peer.Close()
	out, err := New(peer.URL).FetchMCPToken(t.Context(), FetchMCPTokenArgs{RunID: "example", PrivateKey: priv, Binding: NewMCPTokenBinding(mintStageID, "pin", mintBaseSHA)})
	if err != nil || out.Token != "fhm_fixture" || out.TokenID != "test" || out.RunID != "example" || out.ExpiresAt.IsZero() {
		t.Fatal("legacy ordinary 201 should remain usable")
	}
}

func TestFetchMCPToken_BoundStatus(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	const secret = "fhm_private-canary"
	for _, tc := range []struct {
		name                string
		status              int
		ordinary, permanent bool
		sentinel            error
	}{
		{"invalid", 400, false, true, nil}, {"stale", 409, false, true, nil}, {"unavailable", 503, false, false, nil},
		{"denied", 403, false, false, nil}, {"unsupported", 405, false, false, nil}, {"signature", 401, false, false, ErrSignatureRejected},
		{"missing", 404, false, false, ErrNotFound}, {"legacy-invalid", 400, true, false, nil}, {"legacy-conflict", 409, true, false, nil},
		{"malformed", 201, false, false, nil}, {"bad-expiry", 201, false, false, nil}, {"missing-token", 201, false, false, nil}, {"trailing", 201, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := FetchMCPTokenArgs{RunID: "example", PrivateKey: priv, Binding: NewMCPTokenBinding(mintStageID, "pin", mintBaseSHA)}
			want := mintSignedBody
			if tc.ordinary {
				args.Binding = nil
				want = ""
			}
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				checkMintPost(t, r, pub, want)
				w.WriteHeader(tc.status)
				body := secret
				switch tc.name {
				case "bad-expiry":
					body = `{"token":"x","expires_at":"` + secret + `"}`
				case "missing-token":
					body = `{"token_id":"` + secret + `"}`
				case "trailing":
					body = legacyMintResponse + `{}`
				case "malformed":
					body = `{"token":"` + secret + `",`
				}
				_, _ = io.WriteString(w, body)
			}))
			defer peer.Close()
			out, err := New(peer.URL).FetchMCPToken(t.Context(), args)
			if calls.Load() != 1 || out != nil || err == nil || strings.Contains(err.Error(), secret) {
				t.Fatal("missing safe single-attempt failure")
			}
			var refused *MCPTokenBindingError
			if errors.As(err, &refused) != tc.permanent || (tc.permanent && refused.StatusCode != tc.status) {
				t.Error("wrong binding refusal classification")
			}
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Error("lost mint sentinel")
			}
			if tc.status != 201 && tc.sentinel == nil && !strings.Contains(err.Error(), fmt.Sprint(tc.status)) {
				t.Error("missing HTTP status")
			}
		})
	}
}

func TestFetchMCPToken_BoundSingleAttempt(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	args := FetchMCPTokenArgs{RunID: "example", PrivateKey: priv, Binding: NewMCPTokenBinding(mintStageID, "pin", mintBaseSHA)}
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var starts, hops atomic.Int32
			recipient := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hops.Add(1)
				w.WriteHeader(201)
				_, _ = io.WriteString(w, legacyMintResponse)
			}))
			defer recipient.Close()
			redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				starts.Add(1)
				checkMintPost(t, r, pub, mintSignedBody)
				http.Redirect(w, r, recipient.URL, status)
			}))
			defer redirect.Close()
			c := New(redirect.URL)
			out, err := c.FetchMCPToken(t.Context(), args)
			if hops.Load() != 0 || starts.Load() != 1 || err == nil || out != nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || c.HTTP.CheckRedirect != nil {
				t.Errorf("redirect policy changed or followed, requests=%d hops=%d", starts.Load(), hops.Load())
			}
		})
	}
	// With GetBody nil the transport itself blocks 307/308. Exercise
	// the redirect policy independently with a replayable signed POST.
	for _, status := range []int{307, 308} {
		t.Run(fmt.Sprintf("rewindable-%d", status), func(t *testing.T) {
			var hops atomic.Int32
			recipient := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hops.Add(1)
				checkMintPost(t, r, pub, mintSignedBody)
				w.WriteHeader(201)
				_, _ = io.WriteString(w, legacyMintResponse)
			}))
			defer recipient.Close()
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checkMintPost(t, r, pub, mintSignedBody)
				http.Redirect(w, r, recipient.URL+r.URL.Path, status)
			}))
			defer peer.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, peer.URL+"/v0/runs/example/mcp-token", strings.NewReader(mintSignedBody))
			if err != nil || req.GetBody == nil {
				t.Fatal("expected replayable request")
			}
			digest := sha256.Sum256([]byte(mintSignedBody))
			req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(priv, digest[:])))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			resp, err := New(peer.URL).boundMintClient().Do(req)
			if err != nil {
				t.Fatal("redirect request failed")
			}
			defer resp.Body.Close()
			if hops.Load() != 0 || resp.StatusCode != status {
				t.Errorf("replayed signed POST, hops=%d status=%d", hops.Load(), resp.StatusCode)
			}
		})
	}
	t.Run("transport", func(t *testing.T) {
		c := New("http://example.invalid")
		calls := 0
		c.HTTP.Transport = livePassRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.GetBody != nil {
				t.Error("transport can replay bound request")
			}
			return nil, errors.New("fhm_transport-canary")
		})
		out, err := c.FetchMCPToken(t.Context(), args)
		if err == nil || out != nil || calls != 1 || strings.Contains(err.Error(), "canary") {
			t.Error("transport failure retried or leaked")
		}
	})
	for _, name := range []string{"missing-key", "invalid-key", "zero-binding", "invalid-url", "missing-run"} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer peer.Close()
			c := New(peer.URL)
			bad := args
			want := "private key"
			switch name {
			case "missing-key":
				bad.PrivateKey = nil
			case "invalid-key":
				bad.PrivateKey = priv[:1]
			case "zero-binding":
				bad.Binding = &MCPTokenBinding{}
				want = "empty mcp-token binding"
			case "invalid-url":
				c.BaseURL = "http://[canary"
				want = "cannot build"
			case "missing-run":
				bad.RunID = ""
				want = "run_id"
			}
			out, err := c.FetchMCPToken(t.Context(), bad)
			if calls.Load() != 0 || out != nil || err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "canary") {
				t.Fatal("missing safe pre-transport refusal")
			}
		})
	}
}

func TestPlanDefectRunnerBootstrapHeaders(t *testing.T) {
	t.Setenv("FISHHAWK_API_TOKEN", "fhk_ambient-canary")
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) {
			fb := &fakeBackend{}
			_, pub := makeKey(t, fb)
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if r.Header.Values("Authorization") != nil || r.Header.Values("Cookie") != nil {
					t.Error("unexpected ambient authentication")
				}
				switch r.URL.Path {
				case "/v0/runs/example/signing-key":
					body, _ := io.ReadAll(r.Body)
					if n != 1 || string(body) != "{}" || r.Header.Get("X-Fishhawk-Signature") != "" {
						t.Error("unexpected signing-key request")
					}
					if owned {
						w.WriteHeader(403)
						return
					}
					w.WriteHeader(201)
					_ = json.NewEncoder(w).Encode(fb.issueResponse)
				case "/v0/runs/example/mcp-token":
					if n != 2 {
						t.Error("unexpected mint order")
					}
					checkMintPost(t, r, pub, mintSignedBody)
					w.WriteHeader(201)
					_, _ = io.WriteString(w, legacyMintResponse)
				default:
					t.Error("unexpected bootstrap path")
				}
			}))
			defer peer.Close()
			c := New(peer.URL)
			key, err := c.IssueKey(t.Context(), "example", 0)
			if owned {
				if err == nil || key != nil || !strings.Contains(err.Error(), "403") || calls.Load() != 1 {
					t.Error("owned signing-key denial lost")
				}
				return
			}
			if err != nil {
				t.Fatal("local signing key failed")
			}
			_, err = c.FetchMCPToken(t.Context(), FetchMCPTokenArgs{RunID: "example", PrivateKey: key.PrivateKey, Binding: NewMCPTokenBinding(mintStageID, "pin", mintBaseSHA)})
			if err != nil || calls.Load() != 2 {
				t.Error("local signed bootstrap failed")
			}
		})
	}
}

// Shared, independently signed ADR-174 vectors. Expand only the fixture's
// documented ASCII run lengths, never parse/re-encode an expected request.
type childVectors struct {
	Legacy      string `json:"legacy_suffix"`
	Seed        string `json:"seed_hex"`
	Run         string `json:"run_id"`
	Stage       string `json:"stage_id"`
	A           string `json:"attempt_a"`
	B           string `json:"attempt_b"`
	C           string `json:"attempt_c"`
	Head        string `json:"head_sha"`
	Base        string `json:"base_sha"`
	Tree        string `json:"tree_sha"`
	Gzip        []byte `json:"bundle_gzip"`
	Baseline    []byte `json:"baseline_gzip"`
	TraceSig    string `json:"trace_signature"`
	BaseSig     string `json:"baseline_signature"`
	PromptSig   string `json:"prompt_signature"`
	BaseReceipt string `json:"baseline_receipt"`
	Served      string `json:"served_fields"`
	Cut         string `json:"cut_suffix"`
	Capability  struct {
		Fields   string            `json:"prompt_fields"`
		Path     string            `json:"head_path"`
		Request  map[string]string `json:"head_request"`
		Response map[string]string `json:"head_response"`
		Prompt   map[string]string `json:"prompt_request"`
	}
	Body, Branch, Receipt string
	Reports               map[string]struct{ JSON, Signature string }
	key                   ed25519.PrivateKey
}

func childMatrix(t *testing.T) childVectors {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/child_pr_handoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	data = regexp.MustCompile(`\{\{x:[0-9]+\}\}`).ReplaceAllFunc(data, func(in []byte) []byte {
		n, err := strconv.Atoi(string(in[4 : len(in)-2]))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Repeat([]byte("x"), n)
	})
	var v childVectors
	if err = json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	seed, err := hex.DecodeString(v.Seed)
	if err != nil {
		t.Fatal(err)
	}
	v.key = ed25519.NewKeyFromSeed(seed)
	return v
}

func (v childVectors) args() ShipPullRequestArgs {
	return ShipPullRequestArgs{RunID: v.Run, StageID: v.Stage, PrivateKey: v.key, Outcome: "pushed", Branch: v.Branch, HeadSHA: v.Head, BaseSHA: v.Base, FilesChangedCount: 1, PRBody: v.Body, ChildPR: &ChildPRDelivery{Supported: true, StageAttempt: v.A, Body: v.Body}}
}

func (v childVectors) trace(d *ChildPRDelivery) ShipArgs {
	return ShipArgs{RunID: v.Run, StageID: v.Stage, PrivateKey: v.key, Variant: "redacted", Bundle: v.Baseline, ChildBundle: v.Gzip, ChildPR: d}
}

func childClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRetries: 1, Backoff: time.Millisecond, TerminalMaxRetries: 1, TerminalBackoff: time.Millisecond, PushReportMaxRetries: 1, PushReportBackoff: time.Millisecond}
}

func (v childVectors) probe(t *testing.T, w http.ResponseWriter, r *http.Request, attempt string) {
	t.Helper()
	if r.Method != "HEAD" || r.URL.RequestURI() != v.Capability.Path || !strings.Contains(r.Header.Get("Cache-Control"), "no-store") {
		t.Error("wrong probe route or cache policy")
	}
	for k, value := range v.Capability.Request {
		if k == "X-Fishhawk-Stage-Attempt" {
			value = attempt
		}
		if r.Header.Get(k) != value {
			t.Errorf("probe missing %s", k)
		}
	}
	for k, value := range v.Capability.Response {
		w.Header().Set(k, value)
	}
}

func TestFetchPrompt_DecodesSupportsChildPRBodyStatus(t *testing.T) {
	v := childMatrix(t)
	for name, body := range map[string]string{"yes": v.Capability.Fields, "no": `{"supports_child_pr_body_status":false}`, "null": `{"supports_child_pr_body_status":null}`, "old": "{}", "held": v.Served} {
		t.Run(name, func(t *testing.T) {
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				for k, value := range v.Capability.Prompt {
					if r.Header.Get(k) != value {
						t.Error("prompt opt-in missing")
					}
				}
				if r.Header.Get("X-Fishhawk-Signature") != v.PromptSig {
					t.Error("prompt signature changed")
				}
				_, _ = io.WriteString(w, body)
			})
			out, err := c.FetchPrompt(t.Context(), FetchPromptArgs{StageID: v.Stage, PrivateKey: v.key})
			if err != nil || out.SupportsChildPRBodyStatus != (name == "yes" || name == "held") {
				t.Fatal("support decode", err)
			}
			if name == "held" && (out.HeldCommitPRBodyStatus != "truncated" || out.HeldCommitPRBodyRawBytes == nil || *out.HeldCommitPRBodyRawBytes != len(v.Body) || out.StageAttempt != v.B || out.HeldCommitPRBody != v.Body[:8192]) {
				t.Fatal("held input changed")
			}
		})
	}
}

func TestShipTrace_ChildPRRetryCapability(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"upgrade", "downgrade", "false", "attempt", "raw", "missing", "version", "duplicate", "denied", "transport", "timeout", "redirect", "postRedirect", "failed", "run", "stage", "variant", "hash", "staleReceipt", "error"} {
		t.Run(name, func(t *testing.T) {
			d := v.args().ChildPR
			args := v.trace(d)
			probes, posts, hops := 0, 0, 0
			retry := name == "upgrade" || name == "downgrade"
			skip := name == "false" || name == "attempt" || name == "raw"
			switch name {
			case "false":
				d.Supported = false
			case "attempt":
				d.StageAttempt = ""
			case "raw":
				args.Variant = "raw"
			}
			candidate := !skip && !slices.Contains([]string{"downgrade", "missing", "version", "duplicate", "denied", "transport", "timeout", "redirect"}, name)
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					hops++
					w.Header().Set(childPRHeader, "v1")
					return
				}
				if r.Method == "HEAD" {
					probes++
					v.probe(t, w, r, v.A)
					switch name {
					case "redirect":
						http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					case "timeout":
						<-r.Context().Done()
					case "transport":
						panic(http.ErrAbortHandler)
					case "denied":
						w.WriteHeader(403)
					case "duplicate":
						w.Header().Add(childPRHeader, "v2")
					case "version":
						w.Header().Set(childPRHeader, "v2")
					case "missing":
						w.Header().Del(childPRHeader)
					case "downgrade", "upgrade":
						if (posts == 0) == (name == "upgrade") {
							w.Header().Del(childPRHeader)
						}
					}
					return
				}
				posts++
				want, sig, receipt := v.Baseline, v.BaseSig, v.BaseReceipt
				if candidate != (retry && posts == 1) {
					want, sig, receipt = v.Gzip, v.TraceSig, v.Receipt
				}
				b, _ := io.ReadAll(r.Body)
				if !bytes.Equal(want, b) || r.Header.Get("X-Fishhawk-Signature") != sig || r.ContentLength != int64(len(want)) {
					t.Error("wrong trace variant, length or signature")
				}
				if retry && posts == 1 {
					w.WriteHeader(503)
					return
				}
				if name == "postRedirect" {
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				}
				if name == "error" {
					w.WriteHeader(401)
					return
				}
				var response map[string]any
				_ = json.Unmarshal([]byte(receipt), &response)
				switch name {
				case "failed":
					response["stage_state"] = "failed"
				case "run":
					response["run_id"] = v.Stage
				case "stage":
					response["stage_id"] = v.Run
				case "variant":
					response["variant"] = "raw"
				case "hash":
					response["content_hash"] = strings.Repeat("a", 64)
				}
				w.WriteHeader(202)
				_ = json.NewEncoder(w).Encode(response)
			})
			if name == "timeout" {
				c.TerminalEgressBudget = 2 * time.Second
				c.TerminalEgressReserve = time.Second
			}
			_, err := c.ShipTrace(t.Context(), args)
			if (err != nil) != (name == "error" || name == "postRedirect") {
				t.Fatalf("unexpected trace error %v", err)
			}
			wantPosts := 1
			if retry {
				wantPosts++
			}
			wantProbes := wantPosts
			if skip {
				wantProbes = 0
			}
			if probes != wantProbes || posts != wantPosts || hops != 0 {
				t.Fatalf("probes=%d posts=%d redirects=%d", probes, posts, hops)
			}
			if name == "staleReceipt" {
				d.StageAttempt = v.B
			}
			if d.CandidateSent != (candidate && name != "postRedirect" && name != "error") {
				t.Fatal("wrong accepted variant")
			}
			if d.Confirmed(v.Run, v.Stage) != (name == "upgrade") {
				t.Fatal("incorrect confirmation")
			}
		})
	}
}

func TestChildPRReceiptPinned(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"nil", "run", "stage", "changedTail", "replaceDuringPost", "invalidURL", "baseline", "stale", "refused", "none"} {
		t.Run(name, func(t *testing.T) {
			a := v.args()
			d := a.ChildPR
			args := v.trace(d)
			if name == "nil" {
				if verifiedChildPRReceipt(nil, v.Run, v.Stage, v.A, v.Body, sha256.Sum256(v.Gzip)) != nil {
					t.Fatal("nil receipt matched")
				}
				return
			}
			if name == "invalidURL" {
				if New("://").childSupported(t.Context(), v.Run, v.Stage, d) {
					t.Fatal("invalid probe URL accepted")
				}
				return
			}
			if name == "baseline" {
				args.ChildBundle = nil
			}
			if name == "none" {
				args.ChildPR = nil
			}
			probes := 0
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "HEAD" {
					probes++
					v.probe(t, w, r, v.A)
					return
				}

				w.WriteHeader(202)
				_, _ = io.WriteString(w, v.Receipt)
			})
			if name == "none" && c.childSupported(t.Context(), v.Run, v.Stage, nil) {
				t.Fatal("nil delivery was supported")
			}
			if name == "replaceDuringPost" {
				c.HTTP.Transport = childSwapTransport{c.HTTP.Transport, d, v.B}
			}
			if name == "stale" || name == "refused" {
				d.CandidateSent = true
				d.Receipt = &ChildPRReceipt{v.Run, v.Stage, v.A, "", fmt.Sprintf("%x", sha256.Sum256([]byte(v.Body)))}
				args.ChildBundle = nil
				if name == "refused" {
					args.Bundle = nil
					if _, err := c.ShipTrace(t.Context(), args); err == nil || d.CandidateSent || d.Receipt != nil {
						t.Fatal("refused upload left stale confirmation")
					}
					return
				}
			}
			if _, err := c.ShipTrace(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "run":
				a.RunID = v.Stage
			case "stage":
				a.StageID = v.Run
			case "changedTail":
				d.Body += "later"
			case "baseline", "stale", "none":
				if probes != 0 || d.CandidateSent {
					t.Fatal("probed without candidate")
				}
			}
			if d.Confirmed(a.RunID, a.StageID) {
				t.Fatal("receipt rebound to a different input")
			}
			if name == "changedTail" {
				got := v.childExchange(t, a, false, 0)
				var m pullRequestChildPushBody
				if err := json.Unmarshal(got, &m); err != nil || m.PRBodyCopy != "unavailable" || m.PRBodyBundleSHA256 != "" || m.PRBodySHA256 != "" {
					t.Fatal("same-prefix replacement reused proof")
				}
			}
		})
	}
}

type childSwapTransport struct {
	http.RoundTripper
	d    *ChildPRDelivery
	next string
}

func (c childSwapTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "POST" {
		c.d.Body += "later"
		c.d.StageAttempt = c.next
	}
	return c.RoundTripper.RoundTrip(r)
}

func TestShipPullRequest_MergeCandidateSavedPath(t *testing.T) {
	const path = "/tmp/logs/verify-v1-0123456789abcdef0123456789abcdef.log"
	var names []string
	for i := range 10 {
		names = append(names, strings.Repeat("<", 199)+strconv.Itoa(i))
	}
	args := ShipPullRequestArgs{
		Outcome: "merge_candidate_verified", Branch: "b", HeadSHA: "h",
		MergeCandidateResult: "failed", MergeCandidateReason: "verify_failed",
		MergeCandidateOutputTail:     strings.Repeat("<", 4096),
		MergeCandidateFailureSummary: &MergeCandidateFailureSummary{Tests: slices.Clone(names)},
		MergeCandidateCandidateID:    "cand-1", MergeCandidateDiffBaseSHA: strings.Repeat("3", 40),
		PatchCoverageOutcome: "failed",
	}
	want := pullRequestMergeCandidateBody{
		Outcome: "merge_candidate_verified", Branch: "b", HeadSHA: "h",
		MergeCandidateResult: "failed", MergeCandidateReason: "verify_failed",
		MergeCandidateOutputTail:     strings.Repeat("<", 3400),
		MergeCandidateFailureSummary: &MergeCandidateFailureSummary{Tests: names},
		MergeCandidateCandidateID:    "cand-1", MergeCandidateDiffBaseSHA: strings.Repeat("3", 40),
		PatchCoverageOutcome: "failed",
	}
	t.Run("pathless", func(t *testing.T) {
		args.MergeCandidateFailures = "ordinary excerpt"
		raw, _ := shipMergeCandidateCapture(t, args)
		legacy, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, legacy) {
			t.Fatalf("pathless POST differs from legacy bytes (%d vs %d)", len(raw), len(legacy))
		}
		t.Logf("legacy POST matches all %d bytes (no failures, 3400 tail bytes)", len(raw))
	})
	t.Run("saved", func(t *testing.T) {
		args.MergeCandidateFailures = path + "\nordinary excerpt"
		raw, _ := shipMergeCandidateCapture(t, args)
		var got pullRequestMergeCandidateBody
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.MergeCandidateFailures != path+"\n[failures truncated]" {
			t.Fatalf("failures = %q, want path and note", got.MergeCandidateFailures)
		}
		tail := got.MergeCandidateOutputTail
		if len(raw) > 32768 || tail == "" || len(tail) >= 4096 || !strings.HasSuffix(args.MergeCandidateOutputTail, tail) {
			t.Fatalf("POST = %d bytes, tail = %d", len(raw), len(tail))
		}
		want.MergeCandidateFailures = got.MergeCandidateFailures
		want.MergeCandidateOutputTail = tail
		if !reflect.DeepEqual(got, want) {
			t.Fatal("lost summary, reason, verdict, train anchors or patch coverage")
		}
	})
}

func TestShrinkMergeCandidateBodyFields_SavedPath(t *testing.T) {
	const leaf = "verify-v1-0123456789ABCDEF0123456789abcdef.log"
	const path = "/my logs/" + leaf
	const line = path + "\n"
	const marked = line + "[failures truncated]"
	type report = pullRequestMergeCandidateBody
	size := func(b report) int {
		t.Helper()
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	check := func(t *testing.T, in, want report, limit int) {
		t.Helper()
		if !shrinkMergeCandidateBodyFields(&in, limit) || size(in) > limit {
			t.Fatalf("POST %d exceeds %d", size(in), limit)
		}
		if !reflect.DeepEqual(in, want) {
			t.Fatalf("failures %.95q (%d bytes), tail %q, summary %+v, reason %q; want %.95q (%d bytes), %q, %+v, %q (update runner README)",
				in.MergeCandidateFailures, len(in.MergeCandidateFailures), in.MergeCandidateOutputTail, in.MergeCandidateFailureSummary, in.MergeCandidateReason,
				want.MergeCandidateFailures, len(want.MergeCandidateFailures), want.MergeCandidateOutputTail, want.MergeCandidateFailureSummary, want.MergeCandidateReason)
		}
	}
	for _, tc := range []struct{ name, failures, tail, wantFailures, wantTail string }{
		{"unchanged", line + "complete", "tail", line + "complete", "tail"},
		{"path only", path, "long tail", path, "tail"},
		{"path with LF", line, "long tail", line, "tail"},
		{"partial UTF8", line + "a€€" + strings.Repeat("x", 50), "tail", marked + "\na€", "tail"},
		{"marker alone", line + strings.Repeat("x", 50), "tail", marked, "tail"},
		{"tail suffix", line + strings.Repeat("x", 50), "long tail", marked, "tail"},
		{"no room for note", line + "details", "tail", line, ""},
		{"no room for LF", line + "details", "tail", path, ""},
		{"last resort", line + "details", "tail", "/my logs/verify-v1-", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := report{MergeCandidateFailures: tc.failures, MergeCandidateOutputTail: tc.tail}
			want := report{MergeCandidateFailures: tc.wantFailures, MergeCandidateOutputTail: tc.wantTail}
			limit := size(want)
			if tc.name == "partial UTF8" {
				limit += 2
			}
			check(t, in, want, limit)
			if tc.name == "no room for note" {
				t.Logf("retained %q at %d bytes", want.MergeCandidateFailures, limit)
			}
		})
	}
	t.Run("raw limit", func(t *testing.T) {
		in := report{MergeCandidateFailures: line + strings.Repeat("<", 8192-len(line))}
		want := report{MergeCandidateFailures: marked + "\n" + strings.Repeat("<", 8192-len(marked)-1)}
		check(t, in, want, size(in)-1)
	})
	for _, tc := range []struct {
		name    string
		summary MergeCandidateFailureSummary
		reason  string
	}{
		{"drop tests", MergeCandidateFailureSummary{Lossy: true, BuildFailed: []string{"build"}, Packages: []string{"pkg"}}, "reason"},
		{"drop builds", MergeCandidateFailureSummary{Lossy: true, Packages: []string{"pkg"}}, "reason"},
		{"drop packages", MergeCandidateFailureSummary{Lossy: true}, "reason"},
		{"reason prefix", MergeCandidateFailureSummary{Lossy: true}, "rea"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := MergeCandidateFailureSummary{Tests: []string{"test"}, BuildFailed: []string{"build"}, Packages: []string{"pkg"}}
			in := report{MergeCandidateFailures: line + "excerpt", MergeCandidateOutputTail: "tail", MergeCandidateReason: "reason", MergeCandidateFailureSummary: &s}
			want := report{MergeCandidateFailures: marked, MergeCandidateReason: tc.reason, MergeCandidateFailureSummary: &tc.summary}
			check(t, in, want, size(want))
			if s.Lossy || len(s.Tests) != 1 || len(s.BuildFailed) != 1 || len(s.Packages) != 1 {
				t.Errorf("caller summary mutated: %+v", s)
			}
		})
	}
	t.Run("impossible", func(t *testing.T) {
		base := report{Branch: "immutable", HeadSHA: "h", MergeCandidateResult: "failed", MergeCandidateCandidateID: "cand", MergeCandidateDiffBaseSHA: "base", PatchCoverageOutcome: "failed"}
		in := base
		in.MergeCandidateFailures = line + "excerpt"
		if shrinkMergeCandidateBodyFields(&in, size(base)-1) || in != base {
			t.Fatalf("impossible envelope: %+v", in)
		}
	})
	atLimit := "/" + strings.Repeat("d", 512-len(leaf)-2) + "/" + leaf
	t.Run("512 bytes", func(t *testing.T) {
		want := report{MergeCandidateFailures: atLimit + "\n[failures truncated]"}
		check(t, report{MergeCandidateFailures: atLimit + "\nexcerpt", MergeCandidateOutputTail: strings.Repeat("x", 100)}, want, size(want))
	})
	for name, first := range map[string]string{
		"relative": path[1:], "embedded": "prefix " + path, "second line": "first\n" + path,
		"wrong basename": "/tmp/pre" + leaf, "short": strings.Replace(path, "01", "0", 1),
		"long": strings.Replace(path, "01", "001", 1), "nonhex": strings.Replace(path, "0", "g", 1),
		"suffix": path + ".bak", "whitespace": path + " ", "CR": path + "\r", "513 bytes": "/d" + atLimit[1:],
	} {
		t.Run(name, func(t *testing.T) {
			in := report{MergeCandidateFailures: first + "\nexcerpt", MergeCandidateOutputTail: "long tail"}
			want := report{MergeCandidateOutputTail: "tail"}
			check(t, in, want, size(want))
		})
	}
}
