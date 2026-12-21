package upload

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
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
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// prFakeBackend mimics POST /v0/runs/{run_id}/pull-request with a
// configurable response. Separate from the trace/plan fake backends
// to keep per-test plumbing focused.
type prFakeBackend struct {
	mu sync.Mutex

	status     int
	body       string
	errCount   int
	idempotent bool

	receivedBody []byte
	receivedSig  string
	receivedPath string
	calls        int
}

func newPRFakeBackend(t *testing.T) (*prFakeBackend, *httptest.Server) {
	t.Helper()
	pf := &prFakeBackend{status: http.StatusCreated}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		pf.mu.Lock()
		pf.calls++
		if pf.errCount > 0 {
			pf.errCount--
			pf.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s := pf.status
		body := pf.body
		idem := pf.idempotent
		raw, _ := io.ReadAll(r.Body)
		pf.receivedBody = raw
		pf.receivedSig = r.Header.Get("X-Fishhawk-Signature")
		pf.receivedPath = r.URL.Path
		pf.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		if (s == http.StatusCreated || s == http.StatusOK) && body == "" {
			_ = json.NewEncoder(w).Encode(ShipPullRequestResult{
				ID:          "00000000-0000-0000-0000-000000000bbb",
				StageID:     r.URL.Query().Get("stage_id"),
				ContentHash: hex.EncodeToString(func() []byte { d := sha256.Sum256(raw); return d[:] }()),
				PRNumber:    42,
				PRURL:       "https://github.com/x/y/pull/42",
				HeadSHA:     "abc",
				Idempotent:  idem,
			})
		} else if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return pf, srv
}

func quickPRClient(srv *httptest.Server) *Client {
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond
	return c
}

func makePRKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func TestShipPullRequest_HappyPath_Created(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	c := quickPRClient(srv)
	priv := makePRKey(t)
	body := []byte(`{"pr_number":42,"pr_url":"https://x/p/42"}`)

	res, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:      "run-aaa",
		StageID:    "stage-bbb",
		Body:       body,
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if res.PRNumber != 42 {
		t.Errorf("PRNumber = %d", res.PRNumber)
	}
	if res.Idempotent {
		t.Error("expected Idempotent=false on 201")
	}
	if pf.calls != 1 {
		t.Errorf("calls = %d, want 1", pf.calls)
	}
	if pf.receivedPath != "/v0/runs/run-aaa/pull-request" {
		t.Errorf("path = %q", pf.receivedPath)
	}
	digest := sha256.Sum256(body)
	wantSig := hex.EncodeToString(ed25519.Sign(priv, digest[:]))
	if pf.receivedSig != wantSig {
		t.Error("signature mismatch")
	}
}

func TestShipPullRequest_Idempotent_200(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusOK
	pf.idempotent = true
	c := quickPRClient(srv)
	priv := makePRKey(t)

	res, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:      "r",
		StageID:    "s",
		Body:       []byte(`{"pr_number":1}`),
		PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if !res.Idempotent {
		t.Error("expected Idempotent=true on 200")
	}
}

func TestShipPullRequest_RetriesOn5xx(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.errCount = 2
	c := quickPRClient(srv)
	priv := makePRKey(t)

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Body:       []byte(`{"pr_number":1}`),
		PrivateKey: priv,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if pf.calls != 3 {
		t.Errorf("calls = %d, want 3 (2 retries + success)", pf.calls)
	}
}

func TestShipPullRequest_PRInvalid_400(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusBadRequest
	pf.body = `{"code":"pull_request_invalid","message":"missing pr_number"}`
	c := quickPRClient(srv)
	priv := makePRKey(t)

	_, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Body:       []byte(`{"foo":"bar"}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrPullRequestInvalid) {
		t.Errorf("err = %v, want ErrPullRequestInvalid", err)
	}
	if pf.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry on 400)", pf.calls)
	}
}

func TestShipPullRequest_SignatureRejected_401(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusUnauthorized
	c := quickPRClient(srv)
	priv := makePRKey(t)

	_, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Body:       []byte(`{}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Errorf("err = %v, want ErrSignatureRejected", err)
	}
}

func TestShipPullRequest_NotFound_404(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusNotFound
	c := quickPRClient(srv)
	priv := makePRKey(t)

	_, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Body:       []byte(`{}`),
		PrivateKey: priv,
	})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestShipPullRequest_RejectsBadInputs(t *testing.T) {
	c := New("http://example.com")
	priv := makePRKey(t)

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", Body: nil, PrivateKey: priv,
	}); err == nil || !strings.Contains(err.Error(), "empty pull-request") {
		t.Errorf("expected empty-body error, got %v", err)
	}
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s",
		Body:       []byte(`{}`),
		PrivateKey: ed25519.PrivateKey{1, 2, 3},
	}); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Errorf("expected key-length error, got %v", err)
	}
}

// serverBodyCap mirrors the backend's maxPullRequestBundleBytes /
// maxReapFailureBodyBytes (backend/internal/server/{pullrequest,reap_failure}.go)
// — the exact 32*1024 limit the production endpoints enforce (#1791).
const serverBodyCap = 32 * 1024

// verifyPRSig fails the test if sigHex is not a valid Ed25519 signature over
// sha256(raw) under pub — proving ShipPullRequest re-signed over the exact bytes
// it posted (load-bearing for the aggressive-retry re-sign, #1791).
func verifyPRSig(t *testing.T, pub ed25519.PublicKey, raw []byte, sigHex string) {
	t.Helper()
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	d := sha256.Sum256(raw)
	if !ed25519.Verify(pub, d[:], sig) {
		t.Errorf("signature does not cover the posted body bytes")
	}
}

// TestTruncateReason locks the head+tail elision contract (#1791): under cap the
// input is byte-identical; over cap the result fits max, keeps the head and tail,
// and carries a non-zero elided-bytes marker.
func TestTruncateReason(t *testing.T) {
	t.Run("under cap is byte-identical", func(t *testing.T) {
		s := "category-B: short reason"
		if got := TruncateReason(s, 1024); got != s {
			t.Errorf("TruncateReason(%q) = %q, want byte-identical", s, got)
		}
		exact := strings.Repeat("x", 100)
		if got := TruncateReason(exact, 100); got != exact {
			t.Errorf("at-cap input was mutated: len %d", len(got))
		}
	})
	t.Run("over cap elides middle, keeps head+tail, fits max", func(t *testing.T) {
		head := strings.Repeat("H", 500)
		tail := strings.Repeat("T", 500)
		s := head + strings.Repeat("M", 100*1024) + tail
		const max = 4096
		got := TruncateReason(s, max)
		if len(got) > max {
			t.Fatalf("len(got) = %d, want <= %d", len(got), max)
		}
		if !strings.Contains(got, "truncated") {
			t.Errorf("missing truncation marker: %q", got[:80])
		}
		if strings.Contains(got, "truncated 0 bytes") {
			t.Errorf("marker reports zero elided bytes: %q", got)
		}
		if !strings.HasPrefix(got, "HHHHH") {
			t.Errorf("head not preserved: %q", got[:10])
		}
		if !strings.HasSuffix(got, "TTTTT") {
			t.Errorf("tail not preserved: %q", got[len(got)-10:])
		}
	})
	t.Run("degenerate tiny cap hard-truncates to max", func(t *testing.T) {
		got := TruncateReason(strings.Repeat("x", 100), 5)
		if len(got) != 5 {
			t.Errorf("len(got) = %d, want 5", len(got))
		}
	})
	t.Run("non-positive cap returns empty", func(t *testing.T) {
		if got := TruncateReason("abc", 0); got != "" {
			t.Errorf("got %q, want empty for max=0", got)
		}
	})
}

// TestShipPullRequest_FailedOutcome_OversizedReason_FitsCap is proposal (a): a
// "failed" report whose reason far exceeds 32KB (the #1791 multi-module verify
// dump) is truncated so the POST body fits the cap on the FIRST attempt — no
// 413, no retry — and the shipped reason keeps its head classification + marker.
func TestShipPullRequest_FailedOutcome_OversizedReason_FitsCap(t *testing.T) {
	priv := makePRKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	var calls int
	var gotBody []byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		gotBody = raw
		verifyPRSig(t, pub, raw, r.Header.Get("X-Fishhawk-Signature"))
		if len(raw) > serverBodyCap {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"error":{"code":"body_too_large"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPullRequestResult{StageID: r.URL.Query().Get("stage_id")})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond

	reason := "category-B: verify failed\n" + strings.Repeat("x", 200*1024) + "\nFAIL summary tail"
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "run-aaa", StageID: "stage-bbb", PrivateKey: priv,
		Outcome: "failed", Category: "B", Reason: reason,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (truncated body fits on first POST)", calls)
	}
	if len(gotBody) > serverBodyCap {
		t.Fatalf("posted body %d bytes exceeds cap %d", len(gotBody), serverBodyCap)
	}
	var sent pullRequestFailureBody
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("unmarshal failure body: %v", err)
	}
	if sent.Outcome != "failed" || sent.Category != "B" {
		t.Errorf("sent = %+v, want outcome=failed category=B", sent)
	}
	if !strings.Contains(sent.Reason, "truncated") {
		t.Errorf("shipped reason lost the truncation marker (len %d)", len(sent.Reason))
	}
	if !strings.HasPrefix(sent.Reason, "category-B: verify failed") {
		t.Errorf("head classification lost: %q", sent.Reason[:40])
	}
}

// TestShipPullRequest_FailedOutcome_413ThenAggressiveRetry is proposal (b): a
// first POST that 413s drives EXACTLY ONE aggressive-cap retry whose body is
// strictly smaller, still under the cap, re-signed over its own bytes, and
// succeeds.
func TestShipPullRequest_FailedOutcome_413ThenAggressiveRetry(t *testing.T) {
	priv := makePRKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	var bodies [][]byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		verifyPRSig(t, pub, raw, r.Header.Get("X-Fishhawk-Signature"))
		bodies = append(bodies, raw)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"error":{"code":"body_too_large"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPullRequestResult{StageID: r.URL.Query().Get("stage_id")})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond

	reason := "category-B\n" + strings.Repeat("x", 200*1024)
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "failed", Category: "B", Reason: reason,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("calls = %d, want exactly 2 (413 then one aggressive retry)", len(bodies))
	}
	if len(bodies[1]) >= len(bodies[0]) {
		t.Errorf("aggressive body %d not smaller than first %d", len(bodies[1]), len(bodies[0]))
	}
	if len(bodies[1]) > serverBodyCap {
		t.Errorf("aggressive body %d exceeds cap %d", len(bodies[1]), serverBodyCap)
	}
	var sent pullRequestFailureBody
	if err := json.Unmarshal(bodies[1], &sent); err != nil {
		t.Fatalf("unmarshal aggressive body: %v", err)
	}
	if !strings.Contains(sent.Reason, "truncated") {
		t.Errorf("aggressive reason missing marker: len %d", len(sent.Reason))
	}
}

// TestShipPullRequest_413NonFailedBody_NoRetry asserts the aggressive retry is
// scoped to the "failed" outcome: a 413 on a real PR artifact (empty Outcome)
// fails fast with NO retry — its body is not a truncatable reason.
func TestShipPullRequest_413NonFailedBody_NoRetry(t *testing.T) {
	var calls int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = io.WriteString(w, `{"error":{"code":"body_too_large"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond
	priv := makePRKey(t)

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", Body: []byte(`{"pr_number":1}`), PrivateKey: priv,
	}); err == nil {
		t.Fatal("expected an error for a 413 on a success body")
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (no aggressive retry for a non-failed body)", calls)
	}
}

// TestShipPullRequest_FailedOutcome_Persistent413_NoLoop asserts the retry is
// bounded: when even the aggressive body 413s, ShipPullRequest surfaces the
// error after EXACTLY ONE retry (initial + one aggressive attempt) — no loop.
func TestShipPullRequest_FailedOutcome_Persistent413_NoLoop(t *testing.T) {
	var calls int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = io.WriteString(w, `{"error":{"code":"body_too_large"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond
	priv := makePRKey(t)

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "failed", Category: "B", Reason: strings.Repeat("x", 200*1024),
	}); err == nil {
		t.Fatal("expected an error after a persistent 413")
	}
	if calls != 2 {
		t.Errorf("calls = %d, want exactly 2 (initial + one aggressive retry, no loop)", calls)
	}
}

// TestShipPullRequest_ChildPushOutcome_MarshalsPushBody confirms the #771
// child-push success report: Outcome=="pushed" causes ShipPullRequest to
// build the {outcome:"pushed", branch, head_sha, base_sha, files_changed_count}
// body from the args (ignoring the absent success Body) and sign over those
// bytes — no PR artifact.
func TestShipPullRequest_ChildPushOutcome_MarshalsPushBody(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusOK
	pf.body = `{"stage_id":"stage-bbb","outcome":"pushed","branch":"fishhawk/run-aaa","head_sha":"head-abc"}`
	c := quickPRClient(srv)
	priv := makePRKey(t)

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:             "run-aaa",
		StageID:           "stage-bbb",
		PrivateKey:        priv,
		Outcome:           "pushed",
		Branch:            "fishhawk/run-aaa",
		HeadSHA:           "head-abc",
		BaseSHA:           "base-def",
		FilesChangedCount: 3,
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}

	var sent pullRequestChildPushBody
	if err := json.Unmarshal(pf.receivedBody, &sent); err != nil {
		t.Fatalf("unmarshal received body: %v", err)
	}
	want := pullRequestChildPushBody{
		Outcome: "pushed", Branch: "fishhawk/run-aaa",
		HeadSHA: "head-abc", BaseSHA: "base-def", FilesChangedCount: 3,
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("sent body = %+v, want %+v", sent, want)
	}
	// #5192 byte identity: a pushed report without PRBody carries no `body` key.
	if strings.Contains(string(pf.receivedBody), `"body"`) {
		t.Errorf("pushed report without PRBody carries a body key: %s", pf.receivedBody)
	}
	// Signature must cover the marshalled push body, not the empty success Body.
	digest := sha256.Sum256(pf.receivedBody)
	wantSig := hex.EncodeToString(ed25519.Sign(priv, digest[:]))
	if pf.receivedSig != wantSig {
		t.Error("signature must cover the child-push body bytes")
	}
}

// childPushTestArgs is the "pushed" child-push report the #5192 body tests ship.
func childPushTestArgs(priv ed25519.PrivateKey, outcome, prBody string) ShipPullRequestArgs {
	return ShipPullRequestArgs{
		RunID:             "run-aaa",
		StageID:           "stage-bbb",
		PrivateKey:        priv,
		Outcome:           outcome,
		Branch:            "fishhawk/run-aaa/slice-0",
		HeadSHA:           "head-abc",
		BaseSHA:           "base-def",
		FilesChangedCount: 3,
		PRBody:            prBody,
	}
}

// childPushEnvelopeSize is the marshalled size of the child-push envelope
// childPushTestArgs ships carrying body, measured with encoding/json directly so
// the #5192 fixtures are built independently of fitChildPushPRBody.
func childPushEnvelopeSize(t *testing.T, body string) int {
	t.Helper()
	b, err := json.Marshal(pullRequestChildPushBody{
		Outcome: "pushed", Branch: "fishhawk/run-aaa/slice-0",
		HeadSHA: "head-abc", BaseSHA: "base-def", FilesChangedCount: 3, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// shipChildPush ships a child-push report and returns the decoded received
// body, failing the test unless the signature covers the received bytes and
// the received bytes fit the backend's request cap.
func shipChildPush(t *testing.T, outcome, prBody string) (pullRequestChildPushBody, []byte) {
	t.Helper()
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusOK
	pf.body = `{"stage_id":"stage-bbb","outcome":"` + outcome + `","branch":"fishhawk/run-aaa/slice-0","head_sha":"head-abc"}`
	priv := makePRKey(t)
	if _, err := quickPRClient(srv).ShipPullRequest(context.Background(), childPushTestArgs(priv, outcome, prBody)); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if len(pf.receivedBody) > MaxPullRequestReportBytes {
		t.Errorf("received %d bytes, over MaxPullRequestReportBytes %d (would 413)", len(pf.receivedBody), MaxPullRequestReportBytes)
	}
	digest := sha256.Sum256(pf.receivedBody)
	if pf.receivedSig != hex.EncodeToString(ed25519.Sign(priv, digest[:])) {
		t.Error("signature must cover the received child-push bytes")
	}
	var sent pullRequestChildPushBody
	if err := json.Unmarshal(pf.receivedBody, &sent); err != nil {
		t.Fatalf("unmarshal received body: %v", err)
	}
	if sent.Outcome != outcome || sent.Branch != "fishhawk/run-aaa/slice-0" || sent.HeadSHA != "head-abc" || sent.BaseSHA != "base-def" || sent.FilesChangedCount != 3 {
		t.Errorf("push coordinates not intact: %+v", sent)
	}
	return sent, pf.receivedBody
}

// assertSingleTrailingMarker asserts body is a CUT: within the 8 KiB text
// bound, ending with exactly one truncation marker (#5192 C2/C5).
func assertSingleTrailingMarker(t *testing.T, body string) {
	t.Helper()
	if len(body) > MaxHeldCommitPRBodyBytes {
		t.Errorf("body is %d bytes, over MaxHeldCommitPRBodyBytes %d", len(body), MaxHeldCommitPRBodyBytes)
	}
	if !strings.HasSuffix(body, heldCommitPRBodyTruncationMarker) {
		t.Errorf("cut body does not end with the truncation marker; tail %q", body[max(0, len(body)-80):])
	}
	if n := strings.Count(body, heldCommitPRBodyTruncationMarker); n != 1 {
		t.Errorf("truncation marker count = %d, want exactly 1", n)
	}
}

// TestShipPullRequest_ChildPushOutcome_CarriesPRBody (#5192 (a)): a "pushed"
// report with an agent PR body carries it verbatim under `body`.
// Counterfactual: delete the populate line -> no body key -> RED.
func TestShipPullRequest_ChildPushOutcome_CarriesPRBody(t *testing.T) {
	const prBody = "## Summary\n\n- slice\n\n## Test plan\n\n- [ ] ran X\n\n## Notes\n\n- note"
	sent, raw := shipChildPush(t, "pushed", prBody)
	if sent.Body != prBody {
		t.Errorf("sent body = %q, want %q", sent.Body, prBody)
	}
	if !strings.Contains(string(raw), `"body":`) {
		t.Errorf("received bytes carry no body key: %s", raw)
	}
}

// TestShipPullRequest_FixupPushedOutcome_NeverCarriesBody (#5192 (c)): every
// other push-shaped outcome ignores PRBody even when it is SET, so the
// Outcome=="pushed" gate is the only thing keeping it off.
// Counterfactual: delete the `args.Outcome == "pushed"` gate -> body appears -> RED.
func TestShipPullRequest_FixupPushedOutcome_NeverCarriesBody(t *testing.T) {
	for _, outcome := range []string{"fixup_pushed", "fixup_no_changes", "conflict_resolution_pushed"} {
		t.Run(outcome, func(t *testing.T) {
			_, raw := shipChildPush(t, outcome, "## Test plan\n- must not ship")
			if strings.Contains(string(raw), `"body"`) {
				t.Errorf("%s report carries a body key: %s", outcome, raw)
			}
		})
	}
}

// TestShipPullRequest_ChildPushOutcome_BodyClampedToHeldCommitCap (#5192 (d)):
// 20 KiB of plain letters (no escape expansion, so the 32 KiB envelope never
// binds) is clamped to the 8 KiB text bound with exactly one marker.
// Counterfactual: delete the raw clamp -> 20 KiB sent -> RED on size.
func TestShipPullRequest_ChildPushOutcome_BodyClampedToHeldCommitCap(t *testing.T) {
	raw := strings.Repeat("abcdefghij", 2048)
	if childPushEnvelopeSize(t, raw) > MaxPullRequestReportBytes {
		t.Fatal("fixture: the letters-only body must fit the envelope so only the raw clamp cuts")
	}
	sent, _ := shipChildPush(t, "pushed", raw)
	assertSingleTrailingMarker(t, sent.Body)
}

// TestShipPullRequest_ChildPushOutcome_SingleMarkerWhenClampStraddlesEnvelope
// (#5192 C5 (d2)): a 12 KiB body whose raw-clamped text ALONE fits the envelope
// but whose clamped text PLUS the marker does not. Built by construction:
// k leading `<` (six marshalled bytes each) then letters, k chosen so the
// marker's marshalled bytes straddle the cap.
// Counterfactual: set the pre-marker cut and hand it to shrinkHeldCommitPRBody
// (which returns early UNMARKED when the bare cut fits) -> zero markers -> RED.
func TestShipPullRequest_ChildPushOutcome_SingleMarkerWhenClampStraddlesEnvelope(t *testing.T) {
	budget := MaxHeldCommitPRBodyBytes - len(heldCommitPRBodyTruncationMarker)
	var raw string
	for k := 0; k <= budget; k += 5 {
		cand := strings.Repeat("<", k) + strings.Repeat("a", 12*1024-k)
		if childPushEnvelopeSize(t, cand[:budget]) <= MaxPullRequestReportBytes &&
			childPushEnvelopeSize(t, cand[:budget]+heldCommitPRBodyTruncationMarker) > MaxPullRequestReportBytes {
			raw = cand
			break
		}
	}
	if raw == "" {
		t.Fatal("fixture: no k straddles the envelope cap")
	}
	if alone := childPushEnvelopeSize(t, raw[:budget]); alone > MaxPullRequestReportBytes {
		t.Fatalf("fixture: clamped text alone marshals to %d, want <= %d", alone, MaxPullRequestReportBytes)
	}
	if marked := childPushEnvelopeSize(t, raw[:budget]+heldCommitPRBodyTruncationMarker); marked <= MaxPullRequestReportBytes {
		t.Fatalf("fixture: clamped text + marker marshals to %d, want > %d", marked, MaxPullRequestReportBytes)
	}
	sent, _ := shipChildPush(t, "pushed", raw)
	assertSingleTrailingMarker(t, sent.Body)
}

// TestShipPullRequest_ChildPushOutcome_EnvelopeCutReservesMarker (#5192 C2): an
// EXACTLY-8192-byte body — so the raw clamp never fires — whose ESCAPE-HEAVY
// tail makes the envelope barely overflow. The envelope fit is the only cut, and
// it must still reserve the marker's bytes: the result is at most 8192 bytes
// with exactly one trailing marker. Trailing `<` (six marshalled bytes each)
// let a marker-sized cut fit the envelope while overrunning the text bound.
// Counterfactual: search up to len(raw)-1 instead of reserving the marker ->
// ~8236 bytes -> RED on size.
func TestShipPullRequest_ChildPushOutcome_EnvelopeCutReservesMarker(t *testing.T) {
	var raw string
	for k := 0; k <= MaxHeldCommitPRBodyBytes; k++ {
		cand := strings.Repeat("a", MaxHeldCommitPRBodyBytes-k) + strings.Repeat("<", k)
		if childPushEnvelopeSize(t, cand) > MaxPullRequestReportBytes {
			raw = cand
			break
		}
	}
	if len(raw) != MaxHeldCommitPRBodyBytes {
		t.Fatalf("fixture: raw is %d bytes, want exactly %d", len(raw), MaxHeldCommitPRBodyBytes)
	}
	if over := childPushEnvelopeSize(t, raw) - MaxPullRequestReportBytes; over <= 0 || over > 6 {
		t.Fatalf("fixture: envelope overflow = %d bytes, want a bare overflow in (0, 6]", over)
	}
	sent, _ := shipChildPush(t, "pushed", raw)
	assertSingleTrailingMarker(t, sent.Body)
}

// TestShipPullRequest_ChildPushOutcome_BodyBudgetedToReportCap (#5192 (e)):
// exactly 8 KiB of `<` — the raw clamp does not fire, but each `<` marshals to
// a six-byte escape (~48 KiB) — is budgeted under the 32 KiB request cap with
// exactly one marker. Counterfactual: return the uncut body without the
// envelope search -> ~48 KiB -> RED on size.
func TestShipPullRequest_ChildPushOutcome_BodyBudgetedToReportCap(t *testing.T) {
	raw := strings.Repeat("<", MaxHeldCommitPRBodyBytes)
	if childPushEnvelopeSize(t, raw) <= MaxPullRequestReportBytes {
		t.Fatal("fixture: the escape-heavy body must overflow the envelope")
	}
	sent, _ := shipChildPush(t, "pushed", raw)
	assertSingleTrailingMarker(t, sent.Body)
}

// TestShipPullRequest_ChildPushOutcome_CutNeverMintsWrongClose (#5192 C4): a
// size cut that would land inside `Fixes #5121` backs off past the `#` plus
// digit run, so it never leaves `Fixes #51`; a newline within the final 512
// bytes is preferred as the cut point. One subtest per cut route through the
// child-push fit: the raw 8 KiB clamp and the envelope fit.
// Counterfactual: delete the `#`+digit back-off in cutChildPushPRBody -> the
// body carries `Fixes #51` -> RED.
func TestShipPullRequest_ChildPushOutcome_CutNeverMintsWrongClose(t *testing.T) {
	budget := MaxHeldCommitPRBodyBytes - len(heldCommitPRBodyTruncationMarker)
	const ref, partial = " Fixes #5121", " Fixes #51"

	t.Run("raw_clamp", func(t *testing.T) {
		prefix := strings.Repeat("a", budget-len(partial))
		raw := prefix + ref + strings.Repeat("b", 4000)
		sent, _ := shipChildPush(t, "pushed", raw)
		assertSingleTrailingMarker(t, sent.Body)
		if strings.Contains(sent.Body, "Fixes #5") {
			t.Errorf("raw clamp minted a partial reference; tail %q", sent.Body[len(sent.Body)-80:])
		}
		if want := prefix + " Fixes " + heldCommitPRBodyTruncationMarker; sent.Body != want {
			t.Errorf("raw clamp body tail = %q, want the cut backed off to before `#`", sent.Body[len(sent.Body)-80:])
		}
	})

	t.Run("envelope_fit", func(t *testing.T) {
		// After a `<` prefix every byte marshals to ONE byte, so the marked
		// envelope grows by exactly one byte per retained byte past the prefix
		// and the largest fitting retained length is computable by construction.
		const k = 5100
		lead := strings.Repeat("<", k)
		perByteBase := childPushEnvelopeSize(t, lead+heldCommitPRBodyTruncationMarker) - k
		maxN := MaxPullRequestReportBytes - perByteBase
		m := maxN - k - len(partial)
		if m <= 0 {
			t.Fatalf("fixture: filler length %d, want > 0", m)
		}
		prefix := lead + strings.Repeat("a", m)
		raw := prefix + ref + strings.Repeat("b", 200)
		if len(raw) > MaxHeldCommitPRBodyBytes || maxN >= budget {
			t.Fatalf("fixture: len(raw)=%d maxN=%d — the envelope fit must be the only cut", len(raw), maxN)
		}
		if childPushEnvelopeSize(t, raw) <= MaxPullRequestReportBytes {
			t.Fatal("fixture: the body must overflow the envelope")
		}
		if childPushEnvelopeSize(t, raw[:maxN]+heldCommitPRBodyTruncationMarker) > MaxPullRequestReportBytes ||
			childPushEnvelopeSize(t, raw[:maxN+1]+heldCommitPRBodyTruncationMarker) <= MaxPullRequestReportBytes {
			t.Fatal("fixture: the unbacked-off cut must land exactly after `#51`")
		}
		sent, _ := shipChildPush(t, "pushed", raw)
		assertSingleTrailingMarker(t, sent.Body)
		if strings.Contains(sent.Body, "Fixes #5") {
			t.Errorf("envelope fit minted a partial reference; tail %q", sent.Body[len(sent.Body)-80:])
		}
		if want := prefix + " Fixes " + heldCommitPRBodyTruncationMarker; sent.Body != want {
			t.Errorf("envelope fit body tail = %q, want the cut backed off to before `#`", sent.Body[len(sent.Body)-80:])
		}
	})

	t.Run("newline_within_backoff", func(t *testing.T) {
		head := strings.Repeat("a", budget-300)
		raw := head + "\n" + strings.Repeat("c", 290) + ref + strings.Repeat("b", 4000)
		sent, _ := shipChildPush(t, "pushed", raw)
		assertSingleTrailingMarker(t, sent.Body)
		if want := head + heldCommitPRBodyTruncationMarker; sent.Body != want {
			t.Errorf("cut did not back off to the newline; tail %q", sent.Body[len(sent.Body)-80:])
		}
	})

	t.Run("newline_beyond_backoff_ignored", func(t *testing.T) {
		raw := strings.Repeat("a", 100) + "\n" + strings.Repeat("c", budget+1000)
		sent, _ := shipChildPush(t, "pushed", raw)
		assertSingleTrailingMarker(t, sent.Body)
		if want := raw[:budget] + heldCommitPRBodyTruncationMarker; sent.Body != want {
			t.Errorf("a newline beyond the final %d bytes moved the cut; len %d", childPushPRBodyCutBackoff, len(sent.Body))
		}
	})
}

// TestShipPullRequest_ChildPushOutcome_UncutBodyHasNoMarker (#5192): a body
// that fits both bounds ships verbatim with no marker, and one too
// escape-heavy for even the floor to fit is dropped rather than risk a 413.
func TestShipPullRequest_ChildPushOutcome_UncutBodyHasNoMarker(t *testing.T) {
	const prBody = "## Test plan\n- Fixes #5121 evidence"
	sent, _ := shipChildPush(t, "pushed", prBody)
	if sent.Body != prBody || strings.Contains(sent.Body, heldCommitPRBodyTruncationMarker) {
		t.Errorf("uncut body = %q, want verbatim %q", sent.Body, prBody)
	}

	env := pullRequestChildPushBody{Outcome: "pushed", Branch: strings.Repeat("x", MaxPullRequestReportBytes-300)}
	if got := fitChildPushPRBody(env, strings.Repeat("<", 2000)); got != "" {
		t.Errorf("an envelope with no room for the floor kept a body of %d bytes, want it dropped", len(got))
	}
}

// TestShipPullRequest_FixupPushedOutcome_MarshalsApplyPath asserts the #1165/#1213
// apply provenance wire field: a fixup_pushed report with ApplyPath set carries
// apply_path in the marshalled body, while a "pushed" child-push that shares the
// same pullRequestChildPushBody but leaves ApplyPath unset omits the key entirely
// (omitempty) — keeping the child-push body byte-identical to its pre-#1213 shape.
func TestShipPullRequest_FixupPushedOutcome_MarshalsApplyPath(t *testing.T) {
	priv := makePRKey(t)

	// fixup_pushed with ApplyPath set: the key is present and carries the value.
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusOK
	pf.body = `{"stage_id":"stage-bbb","outcome":"fixup_pushed","branch":"fishhawk/run-aaa","head_sha":"head-abc"}`
	c := quickPRClient(srv)
	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:             "run-aaa",
		StageID:           "stage-bbb",
		PrivateKey:        priv,
		Outcome:           "fixup_pushed",
		Branch:            "fishhawk/run-aaa",
		HeadSHA:           "head-abc",
		BaseSHA:           "base-def",
		FilesChangedCount: 2,
		ApplyPath:         "applied",
	}); err != nil {
		t.Fatalf("ShipPullRequest (fixup_pushed): %v", err)
	}
	if !strings.Contains(string(pf.receivedBody), `"apply_path":"applied"`) {
		t.Errorf("fixup_pushed body must carry apply_path: %s", pf.receivedBody)
	}
	var sent pullRequestChildPushBody
	if err := json.Unmarshal(pf.receivedBody, &sent); err != nil {
		t.Fatalf("unmarshal fixup_pushed body: %v", err)
	}
	if sent.ApplyPath != "applied" {
		t.Errorf("decoded ApplyPath = %q, want applied", sent.ApplyPath)
	}

	// A "pushed" child-push with no ApplyPath: omitempty drops the key, so the
	// body stays byte-identical to the pre-#1213 child-push shape.
	pf2, srv2 := newPRFakeBackend(t)
	pf2.status = http.StatusOK
	pf2.body = `{"stage_id":"stage-bbb","outcome":"pushed","branch":"fishhawk/run-aaa","head_sha":"head-abc"}`
	c2 := quickPRClient(srv2)
	if _, err := c2.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID:             "run-aaa",
		StageID:           "stage-bbb",
		PrivateKey:        priv,
		Outcome:           "pushed",
		Branch:            "fishhawk/run-aaa",
		HeadSHA:           "head-abc",
		BaseSHA:           "base-def",
		FilesChangedCount: 3,
	}); err != nil {
		t.Fatalf("ShipPullRequest (pushed): %v", err)
	}
	if strings.Contains(string(pf2.receivedBody), "apply_path") {
		t.Errorf("child-push body must omit apply_path when unset (omitempty): %s", pf2.receivedBody)
	}
}

// TestShipPullRequest_FailedBodyCarriesCheckpoint pins the PR-open checkpoint
// wire shape (#2169): a failed ship whose caller supplied the pushed
// coordinates POSTs a body carrying all four of them, so the backend can record
// a push_checkpoint and a later retry_stage can resume the PR open with no
// agent re-invocation.
func TestShipPullRequest_FailedBodyCarriesCheckpoint(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	priv := makePRKey(t)
	if _, err := quickPRClient(srv).ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "failed", Category: "C", Reason: "open PR: 503 from the forge",
		Branch: "fishhawk/run-2169/stage-abc", HeadSHA: "headsha2169", BaseSHA: "basesha2169",
		TreeSHA: "treesha2169",
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	var sent map[string]any
	if err := json.Unmarshal(pf.receivedBody, &sent); err != nil {
		t.Fatalf("unmarshal failure body: %v", err)
	}
	for key, want := range map[string]string{
		"outcome":           "failed",
		"category":          "C",
		"branch":            "fishhawk/run-2169/stage-abc",
		"head_sha":          "headsha2169",
		"base_sha":          "basesha2169",
		"verified_tree_sha": "treesha2169",
	} {
		if got, _ := sent[key].(string); got != want {
			t.Errorf("failure body %s = %q, want %q (full body: %s)", key, got, want, pf.receivedBody)
		}
	}
}

// TestShipPullRequest_FailedBodyByteIdenticalWithoutCheckpoint is the
// omitempty control (#2169): a failed ship carrying NONE of the checkpoint
// coordinates — every PRE-push failure — must marshal the EXACT legacy
// {outcome,category,reason} bytes. Asserted on the bytes rather than on a
// decoded struct, because the signed digest covers the bytes: a stray
// `"branch":""` would change every pre-push failure report's signature and its
// stored payload for no reason.
func TestShipPullRequest_FailedBodyByteIdenticalWithoutCheckpoint(t *testing.T) {
	pf, srv := newPRFakeBackend(t)
	priv := makePRKey(t)
	if _, err := quickPRClient(srv).ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "failed", Category: "B", Reason: "commit would not compile",
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	const want = `{"outcome":"failed","category":"B","reason":"commit would not compile"}`
	if got := string(pf.receivedBody); got != want {
		t.Errorf("pre-push failure body must be byte-identical to the legacy shape\n got: %s\nwant: %s", got, want)
	}
}

// TestShipPullRequest_AggressiveRetryPreservesCheckpoint pins the SECOND
// marshal site (#2169): the bounded post-4xx aggressive re-marshal rebuilds the
// failure body from scratch, so it must re-carry the checkpoint. Dropping it
// there would make a 413-retried failure report silently un-resumable and fall
// the retry back to a full agent re-run. Also verifies the re-marshalled bytes'
// signature, since the retry re-signs.
func TestShipPullRequest_AggressiveRetryPreservesCheckpoint(t *testing.T) {
	priv := makePRKey(t)
	pub := priv.Public().(ed25519.PublicKey)
	var bodies [][]byte
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		verifyPRSig(t, pub, raw, r.Header.Get("X-Fishhawk-Signature"))
		bodies = append(bodies, raw)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"error":{"code":"body_too_large"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipPullRequestResult{StageID: r.URL.Query().Get("stage_id")})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.MaxRetries = 3
	c.Backoff = time.Millisecond

	if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: priv,
		Outcome: "failed", Category: "C", Reason: "open PR: " + strings.Repeat("x", 200*1024),
		Branch: "fishhawk/run-2169/stage-abc", HeadSHA: "headsha2169", BaseSHA: "basesha2169",
		TreeSHA: "treesha2169",
	}); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("calls = %d, want exactly 2 (413 then one aggressive retry)", len(bodies))
	}
	var sent pullRequestFailureBody
	if err := json.Unmarshal(bodies[1], &sent); err != nil {
		t.Fatalf("unmarshal aggressive body: %v", err)
	}
	if sent.Branch != "fishhawk/run-2169/stage-abc" || sent.HeadSHA != "headsha2169" {
		t.Errorf("aggressive retry dropped the checkpoint: branch=%q head_sha=%q", sent.Branch, sent.HeadSHA)
	}
	if sent.BaseSHA != "basesha2169" || sent.VerifiedTreeSHA != "treesha2169" {
		t.Errorf("aggressive retry dropped base/tree: base_sha=%q verified_tree_sha=%q", sent.BaseSHA, sent.VerifiedTreeSHA)
	}
}

// pushReportOutcomes is exactly the set that rides the request-local budget.
var pushReportOutcomes = []string{"fixup_pushed", "conflict_resolution_pushed", OutcomeAcceptanceScenariosPushed}

// pushReportStub answers the pull-request route from a status script (the last
// entry repeats) and the trace route with a 202, counting both. A hanging stub
// holds each pull-request answer until the request's context ends or the test
// cleans up.
type pushReportStub struct {
	mu         sync.Mutex
	statuses   []int
	prCalls    int
	traceCalls int
	hang       bool
	dropConn   int           // the first dropConn pull-request attempts drop the connection
	onPR       func(int)     // called with the attempt number, before the answer
	release    chan struct{} // closed at cleanup so a hanging handler returns
}

func newPushReportStub(t *testing.T, statuses ...int) (*pushReportStub, *Client) {
	t.Helper()
	st := &pushReportStub{statuses: statuses, release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", func(w http.ResponseWriter, r *http.Request) {
		// Reading the body to EOF is what lets net/http notice the client's
		// disconnect and end r.Context() while the handler is still holding.
		_, _ = io.Copy(io.Discard, r.Body)
		st.mu.Lock()
		st.prCalls++
		attempt := st.prCalls
		status := http.StatusOK
		if len(st.statuses) > 0 {
			i := attempt - 1
			if i >= len(st.statuses) {
				i = len(st.statuses) - 1
			}
			status = st.statuses[i]
		}
		hang, drop, onPR := st.hang, attempt <= st.dropConn, st.onPR
		st.mu.Unlock()
		if onPR != nil {
			onPR(attempt)
		}
		if drop {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		if hang {
			select {
			case <-r.Context().Done():
			case <-st.release:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(ShipPullRequestResult{StageID: "s"})
		}
	})
	mux.HandleFunc("POST /v0/runs/{run_id}/trace", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		st.traceCalls++
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(ShipResult{RunID: "r", StageID: "s", Variant: "raw", ContentHash: "h"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(st.release) }) // runs first, so srv.Close cannot wait on a holder
	c := New(srv.URL)
	// The blip budget is four attempts here, deliberately fewer than the
	// push-report budget's six, so a report on the wrong budget is visible.
	c.MaxRetries = 3
	c.Backoff = time.Millisecond
	c.PushReportBackoff = time.Millisecond
	c.PushReportBackoffCap = time.Millisecond
	return st, c
}

func (s *pushReportStub) attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prCalls
}

func (s *pushReportStub) traces() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.traceCalls
}

func pushReportArgs(t *testing.T, outcome string) ShipPullRequestArgs {
	t.Helper()
	return ShipPullRequestArgs{
		RunID: "r", StageID: "s", PrivateKey: makePRKey(t), Outcome: outcome,
		Branch: "fishhawk/run-r", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40),
	}
}

func shipTraceArgs(t *testing.T) ShipArgs {
	t.Helper()
	return ShipArgs{RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: makePRKey(t)}
}

// isolationBudgets are the probe's values: a report runs at least 1.2s, longer
// than the 500ms settling window of the 1s terminal phase, so a report that
// armed that phase would leave a later ShipTrace born expired.
func isolationBudgets(c *Client) {
	c.TerminalEgressBudget = time.Second
	c.PushReportBackoff = 600 * time.Millisecond
	c.PushReportBackoffCap = 600 * time.Millisecond
	c.PushReportMaxRetries = 2
}

// TestShipPullRequest_ExhaustedPushReportThenShipTraceSucceeds is the
// client-level isolation probe for any later terminal-egress call (ADR-141 D4).
// It proves isolation and says nothing about run()'s order. Swapping the
// request-local context for the settling one arms the 1s phase, the report
// spends its 500ms settling window, and ShipTrace joins an expired phase and
// makes no request.
func TestShipPullRequest_ExhaustedPushReportThenShipTraceSucceeds(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusServiceUnavailable)
	isolationBudgets(c)

	_, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, "fixup_pushed"))
	if err == nil {
		t.Errorf("assert: report against a persistent 503 returned no error")
	}
	if got := st.attempts(); got != 3 {
		t.Errorf("assert: report attempts = %d, want 3", got)
	}
	if got := c.terminalEgressDeadline.Load(); got != 0 {
		t.Errorf("assert: terminal-egress deadline = %d after the report, want 0 (never armed)", got)
	}
	res, err := c.ShipTrace(context.Background(), shipTraceArgs(t))
	if err != nil {
		t.Errorf("assert: ShipTrace after an exhausted report: %v", err)
	} else if res.RunID != "r" {
		t.Errorf("assert: ShipTrace result = %+v, want the stub's", res)
	}
	if got := st.traces(); got != 1 {
		t.Errorf("assert: trace requests = %d, want 1", got)
	}
}

// TestShipPullRequest_PermanentFailedPushReportThenShipTraceSucceeds is the
// failed arm of the probe. A rejected report takes no time, so the pause runs
// the clock past the settling window a wrongly armed phase would have opened:
// without it the later ShipTrace would succeed either way.
func TestShipPullRequest_PermanentFailedPushReportThenShipTraceSucceeds(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusConflict)
	isolationBudgets(c)

	if _, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, "conflict_resolution_pushed")); err == nil {
		t.Errorf("assert: report answered 409 returned no error")
	}
	if got := st.attempts(); got != 1 {
		t.Errorf("assert: report attempts = %d, want 1", got)
	}
	if got := c.terminalEgressDeadline.Load(); got != 0 {
		t.Errorf("assert: terminal-egress deadline = %d after the report, want 0 (never armed)", got)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := c.ShipTrace(context.Background(), shipTraceArgs(t)); err != nil {
		t.Errorf("assert: ShipTrace after a rejected report: %v", err)
	}
	if got := st.traces(); got != 1 {
		t.Errorf("assert: trace requests = %d, want 1", got)
	}
}

// TestShipPullRequest_PushReports_RideLocalRetryBudget rides out more failures
// than the blip budget's four attempts, on the default six.
func TestShipPullRequest_PushReports_RideLocalRetryBudget(t *testing.T) {
	for _, outcome := range pushReportOutcomes {
		t.Run(outcome, func(t *testing.T) {
			u := http.StatusServiceUnavailable
			st, c := newPushReportStub(t, u, u, u, u, u, http.StatusOK)
			if _, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, outcome)); err != nil {
				t.Errorf("assert: report after five 503s: %v", err)
			}
			if got := st.attempts(); got != 6 {
				t.Errorf("assert: attempts = %d, want 6", got)
			}
		})
	}
	t.Run("network_errors_retry", func(t *testing.T) {
		st, c := newPushReportStub(t, http.StatusOK)
		st.dropConn = 5
		if _, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, "fixup_pushed")); err != nil {
			t.Errorf("assert: report after five dropped connections: %v", err)
		}
		if got := st.attempts(); got != 6 {
			t.Errorf("assert: attempts = %d, want 6", got)
		}
	})
}

func TestShipPullRequest_PushReports_SuccessOneAttempt(t *testing.T) {
	for _, outcome := range pushReportOutcomes {
		t.Run(outcome, func(t *testing.T) {
			st, c := newPushReportStub(t, http.StatusOK)
			res, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, outcome))
			if err != nil {
				t.Fatalf("assert: ShipPullRequest: %v", err)
			}
			if res.StageID != "s" {
				t.Errorf("assert: result = %+v, want the stub's", res)
			}
			if got := st.attempts(); got != 1 {
				t.Errorf("assert: attempts = %d, want 1", got)
			}
		})
	}
}

// TestShipPullRequest_PushReports_PermanentFailureNoRetry: the new budget changes
// no status class. 409 is a mismatch refusal, so a retry could not change it.
func TestShipPullRequest_PushReports_PermanentFailureNoRetry(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{status: http.StatusConflict},
		{status: http.StatusBadRequest},
		{status: http.StatusUnauthorized, want: ErrSignatureRejected},
		{status: http.StatusNotFound, want: ErrNotFound},
	} {
		for _, outcome := range pushReportOutcomes {
			t.Run(http.StatusText(tc.status)+"/"+outcome, func(t *testing.T) {
				st, c := newPushReportStub(t, tc.status)
				_, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, outcome))
				if err == nil {
					t.Fatalf("assert: status %d returned no error", tc.status)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("assert: err = %v, want %v", err, tc.want)
				}
				if got := st.attempts(); got != 1 {
					t.Errorf("assert: attempts = %d, want 1", got)
				}
			})
		}
	}
}

// TestShipPullRequest_PushReports_ExhaustionIsBounded pins N+1 attempts, the
// wrapped last error and the backoff cap: the uncapped series would sleep 3s
// where the capped one sleeps 800ms.
func TestShipPullRequest_PushReports_ExhaustionIsBounded(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusServiceUnavailable)
	c.PushReportMaxRetries = 4
	c.PushReportBackoff = 200 * time.Millisecond
	c.PushReportBackoffCap = 200 * time.Millisecond

	start := time.Now()
	_, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, "fixup_pushed"))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("assert: a persistent 503 returned no error")
	}
	if got := st.attempts(); got != 5 {
		t.Errorf("assert: attempts = %d, want 5", got)
	}
	if !strings.Contains(err.Error(), "exhausted retries") || !strings.Contains(err.Error(), "503") {
		t.Errorf("assert: err = %v, want exhausted retries wrapping the 503", err)
	}
	if elapsed > 2500*time.Millisecond {
		t.Errorf("assert: elapsed = %v, want the capped 800ms of sleep", elapsed)
	}
}

// TestShipPullRequest_PushReports_ContextCancelled cancels the caller during a
// backoff far longer than the test. Detaching the local context from the caller
// would hold that backoff until the 2s budget and answer DeadlineExceeded.
func TestShipPullRequest_PushReports_ContextCancelled(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusServiceUnavailable)
	c.PushReportBackoff = time.Minute
	c.PushReportBackoffCap = time.Minute
	c.PushReportBudget = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.onPR = func(int) { time.AfterFunc(50*time.Millisecond, cancel) }

	_, err := c.ShipPullRequest(ctx, pushReportArgs(t, "fixup_pushed"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("assert: err = %v, want context.Canceled", err)
	}
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("assert: err = %v, want the last 503 kept beside the cancellation", err)
	}
	if got := st.attempts(); got != 1 {
		t.Errorf("assert: attempts = %d, want 1", got)
	}
}

// TestShipPullRequest_PushReports_LocalDeadlineBounds: the budget itself stops a
// hanging request while the caller's context stays live.
func TestShipPullRequest_PushReports_LocalDeadlineBounds(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusOK)
	st.hang = true
	c.PushReportBudget = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	args := pushReportArgs(t, "acceptance_scenarios_pushed")
	done := make(chan error, 1)
	go func() {
		_, err := c.ShipPullRequest(ctx, args)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("assert: err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("assert: a 50ms budget did not bound a hanging report within 3s")
	}
	if err := ctx.Err(); err != nil {
		t.Errorf("assert: caller context = %v, want it still live", err)
	}
}

// TestShipPullRequest_PushReports_CallerEarlierDeadlineWins: a 100ms caller
// deadline beats the 45s budget, on this test's own 3s bound.
func TestShipPullRequest_PushReports_CallerEarlierDeadlineWins(t *testing.T) {
	st, c := newPushReportStub(t, http.StatusOK)
	st.hang = true
	c.PushReportBudget = 45 * time.Second
	c.PushReportMaxRetries = 1
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	args := pushReportArgs(t, "conflict_resolution_pushed")
	done := make(chan error, 1)
	go func() {
		_, err := c.ShipPullRequest(ctx, args)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("assert: err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("assert: the caller's 100ms deadline did not bound the report within 3s")
	}
}

// TestShipPullRequest_PushReport_LeavesArmedPhaseUntouched: a landed push report
// neither closes nor moves a phase another terminal call opened.
func TestShipPullRequest_PushReport_LeavesArmedPhaseUntouched(t *testing.T) {
	_, c := newPushReportStub(t, http.StatusOK)
	armed := c.terminalEgressPhaseDeadline().UnixNano()
	if _, err := c.ShipPullRequest(context.Background(), pushReportArgs(t, "fixup_pushed")); err != nil {
		t.Fatalf("setup: report: %v", err)
	}
	if got := c.terminalEgressDeadline.Load(); got != armed {
		t.Errorf("assert: terminal-egress deadline = %d, want %d unchanged", got, armed)
	}
}

// TestShipPullRequest_OtherOutcomes_KeepShortBudget is the narrowness control.
// The push-report values are set so a widened budget changes both the attempt
// count (seven) and the sleep (a 10ms cap would give 30ms, not the blip's 70ms).
func TestShipPullRequest_OtherOutcomes_KeepShortBudget(t *testing.T) {
	for _, outcome := range []string{"", "pushed", "failed", "fixup_no_changes", OutcomeAcceptanceScenarioRetirementDropped, OutcomeAcceptanceScenariosNotPushed} {
		t.Run("outcome="+outcome, func(t *testing.T) {
			st, c := newPushReportStub(t, http.StatusServiceUnavailable)
			c.Backoff = 10 * time.Millisecond
			c.PushReportMaxRetries = 6
			c.PushReportBackoff = 10 * time.Millisecond
			c.PushReportBackoffCap = 10 * time.Millisecond
			args := pushReportArgs(t, outcome)
			args.Body = []byte(`{"pr_number":1}`)

			start := time.Now()
			_, err := c.ShipPullRequest(context.Background(), args)
			elapsed := time.Since(start)
			if err == nil {
				t.Errorf("assert: a persistent 503 returned no error")
			}
			if got := st.attempts(); got != 4 {
				t.Errorf("assert: attempts = %d, want the blip budget's 4", got)
			}
			if elapsed < 70*time.Millisecond {
				t.Errorf("assert: elapsed = %v, want at least the doubling series' 70ms", elapsed)
			}
		})
	}
}

// TestPushReportBudget_DefaultSeriesFitsBudget is a sleep-free check on the
// shipped constants: 1,2,4,8,15 is 30s of sleep across 6 attempts, inside 45s,
// so a quiet change to any of them goes red here.
func TestPushReportBudget_DefaultSeriesFitsBudget(t *testing.T) {
	maxRetries, backoff, backoffCap := New("http://unused").pushReportRetryPolicy()
	if maxRetries != 5 || backoff != time.Second || backoffCap != 15*time.Second {
		t.Fatalf("assert: policy = %d/%v/%v, want 5/1s/15s", maxRetries, backoff, backoffCap)
	}
	var sleep time.Duration
	for i := 0; i < maxRetries; i++ {
		sleep += backoff
		backoff = capBackoff(backoff, backoffCap)
	}
	if sleep != 30*time.Second {
		t.Errorf("assert: total sleep = %v, want 30s", sleep)
	}
	if DefaultPushReportBudget != 45*time.Second {
		t.Errorf("assert: budget = %v, want 45s", DefaultPushReportBudget)
	}
	if sleep >= DefaultPushReportBudget {
		t.Errorf("assert: sleep %v leaves the attempts no time inside %v", sleep, DefaultPushReportBudget)
	}
}

// shipConflictSummary ships a conflict_resolution_pushed report whose args
// mut populates, returning the decoded and raw received body.
func shipConflictSummary(t *testing.T, outcome string, mut func(*ShipPullRequestArgs)) (pullRequestChildPushBody, []byte) {
	t.Helper()
	pf, srv := newPRFakeBackend(t)
	pf.status = http.StatusOK
	pf.body = `{"stage_id":"stage-bbb","outcome":"` + outcome + `","branch":"fishhawk/run-aaa/slice-0","head_sha":"head-abc"}`
	priv := makePRKey(t)
	args := childPushTestArgs(priv, outcome, "")
	mut(&args)
	if _, err := quickPRClient(srv).ShipPullRequest(context.Background(), args); err != nil {
		t.Fatalf("ShipPullRequest: %v", err)
	}
	var sent pullRequestChildPushBody
	if err := json.Unmarshal(pf.receivedBody, &sent); err != nil {
		t.Fatalf("unmarshal received body: %v", err)
	}
	return sent, pf.receivedBody
}

// TestShipPullRequest_ConflictResolutionLegacyBodyUnchanged: a
// conflict_resolution_pushed report with no summary (the capability was not
// advertised) is byte-identical to the pre-#4795 body, and a summary set on any
// other push-shaped outcome is never carried.
func TestShipPullRequest_ConflictResolutionLegacyBodyUnchanged(t *testing.T) {
	_, raw := shipConflictSummary(t, "conflict_resolution_pushed", func(*ShipPullRequestArgs) {})
	const want = `{"outcome":"conflict_resolution_pushed","branch":"fishhawk/run-aaa/slice-0","head_sha":"head-abc","base_sha":"base-def","files_changed_count":3}`
	if string(raw) != want {
		t.Errorf("legacy body = %s, want %s", raw, want)
	}
	_, raw = shipConflictSummary(t, "fixup_pushed", func(a *ShipPullRequestArgs) {
		a.ResolvedPaths = []string{"x.go"}
		a.ResolutionPatch = "diff"
	})
	if strings.Contains(string(raw), "resol") {
		t.Errorf("fixup_pushed report carries resolution fields: %s", raw)
	}
}

// TestShipPullRequest_ConflictResolutionSummaryFitsCap is the #4795 shrink
// ladder, budgeted on MARSHALLED bytes: truncate the patch first, then drop it
// with reason resolution_patch_exceeds_report_cap, and only then cut paths.
func TestShipPullRequest_ConflictResolutionSummaryFitsCap(t *testing.T) {
	t.Run("fits_untouched", func(t *testing.T) {
		sent, _ := shipConflictSummary(t, "conflict_resolution_pushed", func(a *ShipPullRequestArgs) {
			a.ResolvedPaths = []string{"a.go", "b.go"}
			a.ResolutionPatch = "diff --git a/a.go b/a.go\n-<<<<<<< x\n+y\n"
		})
		if fmt.Sprint(sent.ResolvedPaths) != "[a.go b.go]" || sent.ResolutionPatch == "" || sent.ResolutionPatchTruncated || sent.ResolvedPathsTruncated {
			t.Errorf("small summary not shipped verbatim: %+v", sent)
		}
	})
	t.Run("long_patch_truncated", func(t *testing.T) {
		patch := strings.Repeat("é", 30*1024) // 60 KiB, 2-byte runes
		sent, raw := shipConflictSummary(t, "conflict_resolution_pushed", func(a *ShipPullRequestArgs) {
			a.ResolvedPaths = []string{"a.go"}
			a.ResolutionPatch = patch
		})
		if len(raw) > MaxPullRequestReportBytes {
			t.Errorf("body %d bytes > cap %d", len(raw), MaxPullRequestReportBytes)
		}
		if sent.ResolutionPatch == "" || !strings.HasPrefix(patch, sent.ResolutionPatch) || !utf8.ValidString(sent.ResolutionPatch) || !sent.ResolutionPatchTruncated {
			t.Errorf("patch = %d bytes (truncated %t), want a rune-safe head cut with the flag", len(sent.ResolutionPatch), sent.ResolutionPatchTruncated)
		}
		if sent.ResolutionPatchUnavailableReason != "" || sent.ResolvedPathsTruncated {
			t.Errorf("truncation should not drop the patch or cut paths: %+v", sent.ResolutionPatchUnavailableReason)
		}
	})
	// 20 KiB raw is under the 32 KiB cap, but `<`, `>` and `&` marshal to six
	// bytes each (~120 KiB): only a MARSHALLED budget catches it.
	t.Run("escaped_patch_budgeted_marshalled", func(t *testing.T) {
		patch := strings.Repeat("<>&", 20*1024/3)
		if len(patch) >= MaxPullRequestReportBytes {
			t.Fatalf("fixture: raw patch %d bytes must be under the cap", len(patch))
		}
		sent, raw := shipConflictSummary(t, "conflict_resolution_pushed", func(a *ShipPullRequestArgs) {
			a.ResolvedPaths = []string{"a.go"}
			a.ResolutionPatch = patch
		})
		if len(raw) > MaxPullRequestReportBytes {
			t.Errorf("body %d bytes > cap %d", len(raw), MaxPullRequestReportBytes)
		}
		if !sent.ResolutionPatchTruncated || sent.ResolutionPatch == "" || len(sent.ResolutionPatch) >= len(patch) {
			t.Errorf("escaped patch not truncated: %d bytes, flag %t", len(sent.ResolutionPatch), sent.ResolutionPatchTruncated)
		}
	})
	// A single path larger than the cap cannot be cut further (the backend
	// requires a non-empty list beside any summary field), so every summary
	// field is cleared and the legacy body ships rather than a 413.
	t.Run("single_oversized_path_ships_legacy", func(t *testing.T) {
		sent, raw := shipConflictSummary(t, "conflict_resolution_pushed", func(a *ShipPullRequestArgs) {
			a.ResolvedPaths = []string{strings.Repeat("p", 40*1024)}
			a.ResolutionPatchUnavailableReason = "remerge_diff_failed"
		})
		if len(raw) > MaxPullRequestReportBytes {
			t.Errorf("body %d bytes > cap %d", len(raw), MaxPullRequestReportBytes)
		}
		if sent.ResolvedPaths != nil || sent.ResolvedPathsTruncated || sent.ResolutionPatchUnavailableReason != "" {
			t.Errorf("oversized summary not cleared: paths=%d reason=%q", len(sent.ResolvedPaths), sent.ResolutionPatchUnavailableReason)
		}
	})
	// 400 paths of 300 bytes are ~120 KiB on their own: no patch cut can fit, so
	// the patch is dropped with the reason, and then the list is cut.
	t.Run("paths_overflow_drops_patch_then_cuts_paths", func(t *testing.T) {
		paths := make([]string, 400)
		for i := range paths {
			paths[i] = fmt.Sprintf("dir/%03d-%s.go", i, strings.Repeat("p", 290))
		}
		sent, raw := shipConflictSummary(t, "conflict_resolution_pushed", func(a *ShipPullRequestArgs) {
			a.ResolvedPaths = paths
			a.ResolutionPatch = strings.Repeat("x", 60*1024)
			a.ResolutionPatchTruncated = true
		})
		if len(raw) > MaxPullRequestReportBytes {
			t.Errorf("body %d bytes > cap %d", len(raw), MaxPullRequestReportBytes)
		}
		if sent.ResolutionPatch != "" || sent.ResolutionPatchTruncated ||
			sent.ResolutionPatchUnavailableReason != ResolutionPatchExceedsReportCap || sent.ResolutionPatchUnavailableDetail != "" {
			t.Errorf("patch = %d bytes truncated=%t reason=%q detail=%q, want dropped with %q",
				len(sent.ResolutionPatch), sent.ResolutionPatchTruncated, sent.ResolutionPatchUnavailableReason,
				sent.ResolutionPatchUnavailableDetail, ResolutionPatchExceedsReportCap)
		}
		if len(sent.ResolvedPaths) == 0 || len(sent.ResolvedPaths) >= len(paths) || !sent.ResolvedPathsTruncated || sent.ResolvedPaths[0] != paths[0] {
			t.Errorf("paths = %d (truncated %t), want a non-empty head cut with the flag", len(sent.ResolvedPaths), sent.ResolvedPathsTruncated)
		}
	})
}

// TestShipPullRequest_AcceptanceScenariosNotPushed_WireBody pins the exact
// wire keys of the not-pushed persist report (#5307) against an httptest
// server's captured body: outcome, persist_outcome, push_attempted, reason and
// branch, with branch and push_attempted omitted when empty or false. The
// backend's pullRequestBody decodes it with DisallowUnknownFields, so a key
// drift here is a 400 there (the ship_acceptance_scenarios_not_pushed pair).
func TestShipPullRequest_AcceptanceScenariosNotPushed_WireBody(t *testing.T) {
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stage_id":"s","outcome":"acceptance_scenarios_not_pushed"}`))
	}))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("setup: keygen: %v", err)
	}
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	keys := func(t *testing.T) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("assert: body %q is not JSON: %v", raw, err)
		}
		return got
	}

	t.Run("full", func(t *testing.T) {
		if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
			RunID: "r", StageID: "s", PrivateKey: priv,
			Outcome: OutcomeAcceptanceScenariosNotPushed, PersistOutcome: "persist_failed",
			PushAttempted: true, Reason: "push: gitops: confirm pushed tip", Branch: "fishhawk/run-1",
		}); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		got := keys(t)
		want := map[string]any{
			"outcome": "acceptance_scenarios_not_pushed", "persist_outcome": "persist_failed",
			"push_attempted": true, "reason": "push: gitops: confirm pushed tip", "branch": "fishhawk/run-1",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("assert: body = %v, want exactly %v", got, want)
		}
	})
	t.Run("omits_empty_branch_and_false_push_attempted", func(t *testing.T) {
		if _, err := c.ShipPullRequest(context.Background(), ShipPullRequestArgs{
			RunID: "r", StageID: "s", PrivateKey: priv,
			Outcome: OutcomeAcceptanceScenariosNotPushed, PersistOutcome: "persist_skipped",
			Reason: "no_run_branch",
		}); err != nil {
			t.Fatalf("ShipPullRequest: %v", err)
		}
		got := keys(t)
		want := map[string]any{
			"outcome": "acceptance_scenarios_not_pushed", "persist_outcome": "persist_skipped", "reason": "no_run_branch",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("assert: body = %v, want exactly %v (branch and push_attempted omitted)", got, want)
		}
	})
}

// TestShipPullRequest_FixupPushedOutcome_MarshalsPatchCoverageOutcome (#5825):
// the fixup_pushed report carries patch_coverage_outcome when the caller set
// it and omits it when unset, and every OTHER outcome sharing
// pullRequestChildPushBody drops it even when the caller set it, so those
// signed bodies stay byte-identical. Counterfactual: drop the fixup_pushed
// gate and the pushed / fixup_no_changes / conflict_resolution_pushed bodies
// carry the key.
func TestShipPullRequest_FixupPushedOutcome_MarshalsPatchCoverageOutcome(t *testing.T) {
	priv := makePRKey(t)
	ship := func(t *testing.T, outcome, patchCoverage string) []byte {
		t.Helper()
		pf, srv := newPRFakeBackend(t)
		pf.status = http.StatusOK
		pf.body = `{"stage_id":"stage-bbb","outcome":"` + outcome + `","branch":"fishhawk/run-aaa","head_sha":"head-abc"}`
		args := ShipPullRequestArgs{
			RunID: "run-aaa", StageID: "stage-bbb", PrivateKey: priv,
			Outcome: outcome, Branch: "fishhawk/run-aaa", HeadSHA: "head-abc", BaseSHA: "base-def",
			FilesChangedCount: 2, PatchCoverageOutcome: patchCoverage,
		}
		if outcome == "conflict_resolution_pushed" {
			args.ResolvedPaths = []string{"a.go"}
		}
		if _, err := quickPRClient(srv).ShipPullRequest(context.Background(), args); err != nil {
			t.Fatalf("ShipPullRequest (%s): %v", outcome, err)
		}
		return pf.receivedBody
	}

	var sent pullRequestChildPushBody
	if err := json.Unmarshal(ship(t, "fixup_pushed", "passed"), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.PatchCoverageOutcome != "passed" {
		t.Errorf("fixup_pushed PatchCoverageOutcome = %q, want passed", sent.PatchCoverageOutcome)
	}
	if body := ship(t, "fixup_pushed", ""); strings.Contains(string(body), "patch_coverage_outcome") {
		t.Errorf("fixup_pushed body without an outcome must omit the key: %s", body)
	}
	for _, other := range []string{"pushed", "fixup_no_changes", "conflict_resolution_pushed"} {
		if body := ship(t, other, "passed"); strings.Contains(string(body), "patch_coverage_outcome") {
			t.Errorf("%s body carries patch_coverage_outcome; only fixup_pushed may: %s", other, body)
		}
	}
}

// childExchange runs both real upload loops. Its trace response is useful
// only after the client's actual candidate request has been checked.
func (v childVectors) childExchange(t *testing.T, args ShipPullRequestArgs, upload bool, retry int, baselineOnly ...bool) []byte {
	t.Helper()
	probes, posts := 0, 0
	var got []byte
	c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			probes++
			v.probe(t, w, r, args.ChildPR.StageAttempt)
			if retry == 2 && posts == 1 {
				w.Header().Del(childPRHeader)
			}
			return
		}
		b, _ := io.ReadAll(r.Body)
		sig, _ := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
		digest := sha256.Sum256(b)
		if !ed25519.Verify(v.key.Public().(ed25519.PublicKey), digest[:], sig) || r.ContentLength != int64(len(b)) {
			t.Error("wrong signature or content length")
		}
		if strings.HasSuffix(r.URL.Path, "/trace") {
			if string(b) != string(v.Gzip) {
				t.Error("trace not enriched")
			}
			w.WriteHeader(202)
			_, _ = io.WriteString(w, v.Receipt)
			return
		}
		posts++
		if len(b) > 32768 {
			t.Error("report exceeds envelope")
		}
		if posts == 1 && retry != 0 {
			if string(b) != v.Reports["checkpoint"].JSON {
				t.Error("pre-retry checkpoint mismatch")
			}
			w.WriteHeader(413)
			return
		}
		got = b
		_, _ = io.WriteString(w, "{}")
	})
	if upload {
		if _, err := c.ShipTrace(t.Context(), v.trace(args.ChildPR)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.ShipPullRequest(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	want := posts
	if upload {
		want++
	}
	if !args.ChildPR.Supported || len(baselineOnly) > 0 && baselineOnly[0] {
		want = 0
	}
	if probes != want {
		t.Fatalf("probes=%d want %d", probes, want)
	}
	return got
}

func (v childVectors) checkpointArgs() ShipPullRequestArgs {
	a := v.args()
	a.Outcome, a.Category, a.Reason, a.ResumeKind = "failed", "B", "push failed", "push"
	a.TreeSHA, a.PRTitle = v.Tree, "fix(runner): retain child text"
	return a
}

func (v childVectors) compare(t *testing.T, name string, b []byte) {
	t.Helper()
	sum := sha256.Sum256(b)
	if string(b) != v.Reports[name].JSON || hex.EncodeToString(ed25519.Sign(v.key, sum[:])) != v.Reports[name].Signature {
		t.Fatalf("%s signed bytes differ (length %d want %d)", name, len(b), len(v.Reports[name].JSON))
	}
}

func TestShipPullRequest_ChildPushFitMatrix(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"absent", "withheld", "recorded", "truncated", "omitted", "missing_comparison", "dropped_over_cap", "legacy", "resumed", "resume_after_retry", "resume_after_rearm"} {
		t.Run(name, func(t *testing.T) {
			a := v.args()
			d := a.ChildPR
			switch name {
			case "absent":
				d.Body = ""
			case "withheld":
				d.Withheld = true
			case "recorded":
				d.Body = "## Notes\r\nCafé <&>  "
				d.Unavailable = true
			case "omitted":
				d.Unavailable = true
			case "dropped_over_cap":
				a.Branch = strings.Repeat("x", 31920)
			case "legacy":
				d.Supported = false
			case "resumed", "resume_after_retry", "resume_after_rearm":
				n := len(v.Body)
				d.Resumed, d.StageAttempt, d.Body, d.PriorStatus, d.PriorBytes = true, v.B, v.Body[:8192], "truncated", &n
				if name == "resume_after_retry" {
					d.Body, d.PriorStatus = "", "dropped_over_cap"
				}
				if name == "resume_after_rearm" {
					d.StageAttempt = v.C
				}
			}
			got := v.childExchange(t, a, name == "truncated" || name == "dropped_over_cap", 0)
			v.compare(t, name, got)
			if name == "absent" {
				b, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/child_push_absent.json"))
				if err != nil || string(b) != string(got) {
					t.Fatal("absent standalone bytes changed")
				}
			}
			if name != "legacy" && d.Fit.Status == "" {
				t.Fatal("missing fit result")
			}
		})
	}
	room := 8192 - len(v.Cut)
	for _, tc := range []struct{ name, body, want, status string }{
		{"blank", " \t\r\n", "", "absent"},
		{"invalid", string([]byte{0xff}), "", "withheld"},
		{"exact", strings.Repeat("a", 8192), strings.Repeat("a", 8192), "recorded"},
		{"rune", strings.Repeat("a", room-1) + "🐟" + strings.Repeat("z", 512), strings.Repeat("a", room-1) + v.Cut, "truncated"},
		{"close", strings.Repeat("a", room-3) + "#1234" + strings.Repeat("z", 512), strings.Repeat("a", room-3) + v.Cut, "truncated"},
		{"newline", strings.Repeat("a", room-512) + "\n" + strings.Repeat("z", 1024), strings.Repeat("a", room-512) + v.Cut, "truncated"},
		{"escape", strings.Repeat("<", 8192), "", "truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := v.args()
			a.ChildPR.Body = tc.body
			got := v.childExchange(t, a, false, 0)
			var m pullRequestChildPushBody
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatal(err)
			}
			if m.PRBodyStatus != tc.status || !utf8.Valid(got) {
				t.Fatal("bad disposition or UTF-8")
			}
			if tc.name == "escape" {
				if len(got) < 32763 || !strings.HasSuffix(m.Body, v.Cut) {
					t.Fatal("escaped cut not maximal")
				}
			} else if m.Body != tc.want {
				t.Fatal("retained text or cut boundary changed")
			}
		})
	}
}

func TestShipPullRequest_ChildPushDropReason(t *testing.T) {
	v := childMatrix(t)
	a := v.args()
	a.Branch = strings.Repeat("p", 31700)
	a.ChildPR.Body = strings.Repeat("<", 8192)
	// Independent construction proves both sides of the 512-byte floor.
	meta := map[string]any{"outcome": "pushed", "branch": a.Branch, "head_sha": v.Head, "base_sha": v.Base, "files_changed_count": 1, "pr_body_status": "dropped_over_cap", "pr_body_raw_bytes": 8192, "pr_body_copy": "unknown", "pr_body_run_id": v.Run, "pr_body_stage_id": v.Stage, "pr_body_report_attempt": v.A}
	b, _ := json.Marshal(meta)
	meta["body"] = strings.Repeat("<", 512) + v.Cut
	meta["pr_body_status"] = "truncated"
	floor, _ := json.Marshal(meta)
	if len(b) > 32268 || len(floor) <= 32768 {
		t.Fatal("bad drop fixture")
	}
	got := v.childExchange(t, a, false, 0)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["body"]; ok || m["pr_body_status"] != "dropped_over_cap" || m["pr_body_raw_bytes"] != float64(8192) {
		t.Fatal("signed delivery lost dropped_over_cap reason or count")
	}
}

func TestShipPullRequest_ChildCheckpointFit(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"checkpoint", "checkpoint_omitted", "aggressive_retry", "legacy_retry", "rearm", "escaped", "drop", "withheld", "refit"} {
		t.Run(name, func(t *testing.T) {
			a := v.checkpointArgs()
			d := a.ChildPR
			retry := 0
			switch name {
			case "checkpoint_omitted":
				d.Unavailable = true
			case "aggressive_retry":
				retry = 1
			case "legacy_retry":
				retry = 2
			case "rearm":
				n := len(v.Body)
				d.Resumed, d.StageAttempt, d.Body, d.PriorStatus, d.PriorBytes = true, v.B, v.Body[:8192], "truncated", &n
			case "refit":
				// A one-byte longer disposition crosses an exact fit.
				d.Body = strings.Repeat("<", 8000)
				a.Branch += "xxx"
			case "escaped":
				d.Body = strings.Repeat("<", 8000)
			case "drop":
				a.Branch = strings.Repeat("y", 31700)
				d.Body = strings.Repeat("<", 8000)
			case "withheld":
				d.Withheld = true
			}
			got := v.childExchange(t, a, name == "checkpoint" || retry != 0, retry)
			switch name {
			case "escaped", "drop", "withheld", "refit":
				var m pullRequestFailureBody
				if err := json.Unmarshal(got, &m); err != nil {
					t.Fatal(err)
				}
				if m.ResumeKind != "push" || m.VerifiedTreeSHA != v.Tree {
					t.Fatal("lost mandatory checkpoint")
				}
				if (name == "escaped" || name == "refit") && (m.PRBodyStatus != "truncated" || !strings.HasSuffix(m.PRBody, v.Legacy) || len(got) < 32763) {
					t.Fatal("escaped checkpoint cut lost")
				}
				if name == "refit" && d.Fit.Status != "truncated" {
					t.Fatal("refit result lost")
				}
				if name == "drop" && (m.PRBodyStatus != "dropped_over_cap" || m.PRBody != "" || *m.PRBodyRawBytes != 8000) {
					t.Fatal("checkpoint drop lost")
				}
				if name == "withheld" && (m.PRBodyStatus != "withheld" || m.PRBody != "" || m.PRBodyRawBytes != nil) {
					t.Fatal("invented withheld details")
				}
			default:
				v.compare(t, name, got)
			}
		})
	}
}

func TestShipPullRequest_ChildPushStatusCompatibility(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"old", "unknown", "last", "invalidJSON", "baseline400", "wrongCode", "unrelated", "otherField", "unsigned", "exhausted", "lost", "upgrade", "downgrade", "checkpoint", "resume", "rearm", "fixup_pushed", "fixup_no_changes", "conflict_resolution_pushed", "ordinary", "artifact", "redirect"} {
		t.Run(name, func(t *testing.T) {
			a := v.args()
			wantPosts, wantProbes := 1, 1
			const unknown = `{"error":{"code":"pull_request_invalid","details":{"error":"json: unknown field \"pr_body_status\""}}}`
			rejected := ""
			success := true
			switch name {
			case "old":
				a.ChildPR.Supported = false
				wantProbes = 0
			case "unknown":
				wantPosts = 2
				rejected = unknown
			case "unrelated":
				success = false
				rejected = `{"error":{"code":"pull_request_invalid"}}`
			case "otherField":
				success = false
				rejected = strings.Replace(unknown, "pr_body_status", "pr_body_fallback_reason", 1)
			case "baseline400":
				a.ChildPR.Supported = false
				wantProbes = 0
				rejected = unknown
				success = false
			case "invalidJSON":
				rejected = unknown + "{"
				success = false
			case "last":
				wantPosts, wantProbes = 2, 2
				success = false
			case "wrongCode":
				success = false
				rejected = strings.Replace(unknown, "pull_request_invalid", "other", 1)
			case "unsigned", "redirect":
				success = false
			case "exhausted", "lost", "upgrade", "downgrade", "checkpoint", "resume", "rearm":
				wantPosts, wantProbes = 2, 2
				if name == "checkpoint" || name == "rearm" {
					a = v.checkpointArgs()
				}
				if name == "resume" || name == "rearm" {
					a.ChildPR.Resumed = true
					a.ChildPR.Body = v.Body[:8192]
					a.ChildPR.StageAttempt = v.B
				}
				success = name != "exhausted"
			case "artifact":
				a.Outcome = ""
				a.Body = []byte(`{"title":"pr"}`)
				wantProbes = 0
			case "ordinary":
				a.Outcome = "failed"
				a.Reason = "failed"
				a.Category = "B"
				wantProbes = 0
			default:
				a.Outcome = name
				wantProbes = 0
			}
			probes, posts, hops := 0, 0, 0
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/next" {
					hops++
					return
				}
				if r.Method == "HEAD" {
					probes++
					v.probe(t, w, r, a.ChildPR.StageAttempt)
					if (name == "upgrade" && probes == 1) || (probes == 2 && name != "upgrade" && name != "last") {
						w.Header().Del(childPRHeader)
						if name == "lost" {
							w.WriteHeader(409)
						}
					}
					return
				}
				posts++
				b, _ := io.ReadAll(r.Body)
				sig, _ := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
				sum := sha256.Sum256(b)
				if !ed25519.Verify(v.key.Public().(ed25519.PublicKey), sum[:], sig) || r.ContentLength != int64(len(b)) {
					t.Error("retry signature or length changed")
				}
				enriched := name == "last" || wantProbes > 0 && ((posts == 1) != (name == "upgrade"))
				if strings.Contains(string(b), `"pr_body_status"`) != enriched {
					t.Error("wrong report version")
				}
				if !enriched {
					var legacy struct {
						Outcome, Branch, Title, Body, Category, Reason string
						Head                                           string `json:"head_sha"`
						Base                                           string `json:"base_sha"`
						Tree                                           string `json:"verified_tree_sha"`
						Kind                                           string `json:"resume_kind"`
						Count                                          int    `json:"files_changed_count"`
					}
					dec := json.NewDecoder(strings.NewReader(string(b)))
					dec.DisallowUnknownFields()
					if err := dec.Decode(&legacy); err != nil {
						t.Error("strict old peer rejected baseline")
					}
					if a.Outcome == "pushed" && string(b) != v.Reports["legacy"].JSON {
						t.Error("legacy bytes changed")
					}
				}
				if posts == 1 {
					switch name {
					case "lost":
						panic(http.ErrAbortHandler)
					case "upgrade", "downgrade", "checkpoint", "resume", "rearm", "exhausted", "last":
						w.WriteHeader(503)
						return
					case "unsigned":
						w.WriteHeader(401)
						return
					case "redirect":
						http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
						return
					}
					if rejected != "" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, rejected)
						return
					}
				}
				if name == "last" {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, unknown)
					return
				}
				if name == "exhausted" {
					w.WriteHeader(503)
					return
				}
				_, _ = io.WriteString(w, "{}")
			})
			_, err := c.ShipPullRequest(t.Context(), a)
			if (err == nil) != success || posts != wantPosts || probes != wantProbes || hops != 0 {
				t.Fatalf("delivery success=%t requests=%d probes=%d hops=%d", err == nil, posts, probes, hops)
			}
			if name == "last" && (err == nil || !strings.Contains(err.Error(), "pull_request_invalid") || strings.Contains(err.Error(), "exhausted retries")) {
				t.Fatal("lost final invalid response")
			}
			if name == "unsigned" && !errors.Is(err, ErrSignatureRejected) {
				t.Fatal("signature rejection changed")
			}
		})
	}
}

func TestShipPullRequest_ChildMetadataBudget(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"proof", "copy", "count", "prior", "coordinates", "checkpoint", "obligation", "exactEnvelope", "marker"} {
		t.Run(name, func(t *testing.T) {
			a := v.args()
			var meta map[string]any
			if err := json.Unmarshal([]byte(v.Reports["dropped_over_cap"].JSON), &meta); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"pr_body_trace_attempt", "pr_body_bundle_sha256", "pr_body_sha256"} {
				delete(meta, k)
			}
			meta["pr_body_copy"] = "unknown"
			switch name {
			case "copy", "count", "prior", "coordinates":
				delete(meta, "pr_body_copy")
			case "checkpoint", "obligation", "marker":
				a = v.checkpointArgs()
				a.ChildPR.Body = strings.Repeat("<", 8192)
				if name == "marker" {
					a.ChildPR.Body = strings.Repeat("x", 8080) + strings.Repeat("<", 112)
					a.Branch = strings.Repeat("y", 23487)
				} else {
					a.Branch = strings.Repeat("y", 32300)
					if name == "obligation" {
						a.ReviewObligation = &ReviewObligation{SupplementalScopeExemptions: []ScopeExemption{{Path: strings.Repeat("z", 900)}}}
					}
				}
			case "exactEnvelope":
				a.ChildPR.Body = "y"
				meta["pr_body_status"] = "recorded"
				meta["body"] = "y"
				meta["pr_body_raw_bytes"] = 1
			}
			if name == "count" || name == "prior" || name == "coordinates" {
				delete(meta, "pr_body_raw_bytes")
			}
			if name == "prior" {
				a.ChildPR.Resumed = true
				a.ChildPR.PriorStatus = "truncated"
				meta["pr_body_resumed"] = true
			}
			if name == "coordinates" {
				for k := range meta {
					if strings.HasPrefix(k, "pr_body_") {
						delete(meta, k)
					}
				}
			}
			if a.Outcome == "pushed" {
				meta["branch"] = ""
				b, _ := json.Marshal(meta)
				a.Branch = strings.Repeat("p", 32768-len(b))
			}
			got := v.childExchange(t, a, name == "proof", 0, name == "coordinates" || name == "obligation")
			var sent map[string]any
			if err := json.Unmarshal(got, &sent); err != nil {
				t.Fatal(err)
			}
			if a.Outcome == "pushed" {
				meta["branch"] = a.Branch
				expected, _ := json.Marshal(meta)
				actual, _ := json.Marshal(sent)
				if string(expected) != string(actual) || len(got) != 32768 {
					t.Fatalf("metadata rung or exact budget changed, length %d", len(got))
				}
			} else if name == "obligation" {
				if sent["resume_kind"] != nil || sent["branch"] != nil || sent["pr_body_status"] != nil {
					t.Fatal("checkpoint regained without review")
				}
			} else if name == "marker" {
				text, _ := sent["body"].(string)
				if len(text) != 8192 || !strings.HasSuffix(text, v.Legacy) {
					t.Fatalf("checkpoint marker outside clamp length=%d", len(text))
				}
			} else if sent["resume_kind"] != "push" || sent["reason"] == "" || sent["verified_tree_sha"] != v.Tree || sent["pr_body_status"] != "dropped_over_cap" {
				t.Fatal("metadata displaced checkpoint")
			}
		})
	}
}

// Keep the failure reason mandatory even when a metadata-rich checkpoint
// fits the wire cap only by emptying it. The baseline has room for both.
func TestChildCheckpointReason(t *testing.T) {
	v := childMatrix(t)
	a := v.checkpointArgs()
	a.ChildPR.Body = ""
	a.PRBody, a.PRTitle, a.Reason = "", "", "x"
	empty := map[string]any{
		"outcome": "failed", "category": "B", "reason": "", "branch": "",
		"head_sha": v.Head, "base_sha": v.Base, "verified_tree_sha": v.Tree, "resume_kind": "push",
		"pr_body_status": "absent", "pr_body_raw_bytes": 0, "pr_body_report_attempt": v.A,
		"pr_body_run_id": v.Run, "pr_body_stage_id": v.Stage,
	}
	b, _ := json.Marshal(empty)
	a.Branch = strings.Repeat("z", 32768-len(b))
	got := v.childExchange(t, a, false, 0)
	var p pullRequestFailureBody
	if err := json.Unmarshal(got, &p); err != nil || p.Reason != "x" || p.PRBodyStatus != "absent" || p.PRBodyRawBytes != nil || p.Branch != a.Branch {
		t.Fatal("optional count displaced failure reason or coordinates")
	}
}

// A stricter previous controller can stop at any one of these keys. Only
// retry its precise decoder refusal, with the original signed shape.
func TestChildReportFieldFallback(t *testing.T) {
	v := childMatrix(t)
	for _, field := range []string{"pr_body_status", "pr_body_raw_bytes", "pr_body_copy", "pr_body_prior_status", "pr_body_prior_bytes", "pr_body_run_id", "pr_body_stage_id", "pr_body_report_attempt", "pr_body_trace_attempt", "pr_body_bundle_sha256", "pr_body_sha256", "pr_body_resumed"} {
		t.Run(field, func(t *testing.T) {
			a := v.args()
			posts, heads := 0, 0
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					heads++
					v.probe(t, w, r, v.A)
					return
				}
				posts++
				data, _ := io.ReadAll(r.Body)
				if posts == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "pull_request_invalid", "details": map[string]string{"error": fmt.Sprintf("json: unknown field %q", field)}}})
					return
				}
				if string(data) != v.Reports["legacy"].JSON || r.Header.Get("X-Fishhawk-Signature") != v.Reports["legacy"].Signature {
					t.Error("retry did not restore legacy bytes and signature")
				}
				_, _ = io.WriteString(w, "{}")
			})
			a.ChildPR.Fit.Status = "prior"
			_, err := c.ShipPullRequest(t.Context(), a)
			if err != nil || posts != 2 || heads != 1 || a.ChildPR.Fit.Status != "" {
				t.Fatal("failed to fall back once without retaining prior fit")
			}
		})
	}
}

func TestChildBlankCount(t *testing.T) {
	v := childMatrix(t)
	a := v.args()
	a.ChildPR.Body = " \t\r\n"
	got := v.childExchange(t, a, false, 0)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil || m["pr_body_raw_bytes"] != float64(0) || m["pr_body_copy"] != nil || m["body"] != nil {
		t.Fatal("empty handoff not encoded as known zero without copy")
	}
}

func TestChildResumeWhitespacePrefix(t *testing.T) {
	v := childMatrix(t)
	a := v.checkpointArgs()
	held := strings.Repeat(" ", MaxHeldCommitPRBodyBytes)
	a.ChildPR.Body = held + "tail"
	var cp pullRequestFailureBody
	if err := json.Unmarshal(v.childExchange(t, a, false, 0), &cp); err != nil || cp.PRBody != held || cp.PRBodyStatus != "truncated" {
		t.Fatal("checkpoint lost raw prefix")
	}
	b := v.args()
	b.ChildPR.Resumed, b.ChildPR.Body, b.ChildPR.StageAttempt = true, cp.PRBody, v.B
	b.ChildPR.PriorStatus, b.ChildPR.PriorBytes = cp.PRBodyStatus, cp.PRBodyRawBytes
	var push pullRequestChildPushBody
	if err := json.Unmarshal(v.childExchange(t, b, false, 0), &push); err != nil || push.Body != held || push.PRBodyStatus != "recorded" || push.PRBodyRawBytes == nil || *push.PRBodyRawBytes != len(held) || push.PRBodyPriorStatus != "truncated" {
		t.Fatal("resume discarded held whitespace or prior loss")
	}
}

func TestChildCheckpointDispositionCycle(t *testing.T) {
	a := childMatrix(t).checkpointArgs()
	p := pullRequestFailureBody{Outcome: a.Outcome, Category: a.Category, Branch: a.Branch, HeadSHA: a.HeadSHA, BaseSHA: a.BaseSHA, VerifiedTreeSHA: a.TreeSHA, ResumeKind: a.ResumeKind,
		Reason: strings.Repeat("x", 2967) + "<" + strings.Repeat("x", 2032)}
	// The recorded envelope overflows by 903 bytes. Cutting the reason
	// to 4097 retains the escape, but cutting to 4096 removes it.
	a.ChildPR.Body = strings.Repeat("<", 4600)
	m, raw := newChildReport(a)
	m.checkpoint(&p)
	p.PRBody = raw
	b, _ := json.Marshal(p)
	padding := MaxPullRequestReportBytes + 903 - len(b)
	a.ChildPR.Body += strings.Repeat("x", padding)
	got, fit := fitChildCheckpoint(a, p, false)
	var out pullRequestFailureBody
	if err := json.Unmarshal(got, &out); err != nil || len(got) > MaxPullRequestReportBytes || out.Reason == "" || out.VerifiedTreeSHA != a.TreeSHA || out.PRBodyStatus != fit.Status || (fit.Status == "recorded") != (out.PRBody == a.ChildPR.Body) {
		t.Fatal("inconsistent checkpoint after reason refit")
	}
}

func TestChildProbeCredential(t *testing.T) {
	v := childMatrix(t)
	for _, name := range []string{"present", "empty", "missing"} {
		t.Run(name, func(t *testing.T) {
			d := v.args().ChildPR
			var want string
			switch name {
			case "present":
				d.ProbeToken = func() string { return "run-token" }
				want = "Bearer run-token"
			case "empty":
				d.ProbeToken = func() string { return "" }
			}
			c := childClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != want {
					t.Error("probe did not use the available run credential")
				}
				if want == "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				v.probe(t, w, r, d.StageAttempt)
			})
			if c.childSupported(t.Context(), v.Run, v.Stage, d) != (want != "") {
				t.Fatal("unexpected authenticated probe result")
			}
		})
	}
}
