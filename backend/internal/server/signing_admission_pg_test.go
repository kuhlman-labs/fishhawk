package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// TestLocalRun_KeyThenInstallationToken drives a local run's bootstrap over a
// real loopback connection and the real signing and audit stores, with no OIDC
// verifier: the runner gets its key, and the key gets the installation token.
func TestLocalRun_KeyThenInstallationToken(t *testing.T) {
	d := newMintDatabase(t, pgtest.NewPool(t), "")
	installationID := int64(42)
	row, err := d.runs.CreateRun(t.Context(), run.CreateRunParams{
		Repo: "sample/widget", WorkflowID: "build", WorkflowSHA: "deadbeef",
		TriggerSource: run.TriggerCLI, RunnerKind: run.RunnerKindLocal, InstallationID: &installationID,
	})
	if err != nil {
		t.Fatal(err)
	}
	stage, err := d.runs.CreateStage(t.Context(), run.CreateStageParams{
		RunID: row.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{
		Logger: slog.New(slog.DiscardHandler), RunRepo: d.runs, SigningRepo: d.keys, AuditRepo: d.events,
		GitHubTokens: &fakeTokenProvider{tok: "ghs_local"},
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	post := func(path string, body []byte, signature string, out any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v0/runs/"+row.ID.String()+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if signature != "" {
			req.Header.Set("X-Fishhawk-Signature", signature)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST %s: status = %d, want 201:\n%s", path, resp.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}

	var key signingKeyResponse
	post("/signing-key", []byte(`{}`), "", &key)
	private, err := base64.StdEncoding.DecodeString(key.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{}`)
	var token installationTokenResponse
	post("/installation-token?stage_id="+stage.ID.String(), body, signRunBody(private, body), &token)
	if token.Token != "ghs_local" {
		t.Errorf("token = %q, want ghs_local", token.Token)
	}

	var second signingKeyResponse
	post("/signing-key", []byte(`{}`), "", &second)

	for category, want := range map[string]struct {
		method       string
		fingerprints []string
	}{
		CategorySigningKeyIssued:        {"local_unverified", []string{publicKeyFingerprint(t, key.PublicKey), publicKeyFingerprint(t, second.PublicKey)}},
		categoryInstallationTokenIssued: {"ed25519", []string{""}},
	} {
		rows, err := d.events.ListForRunByCategory(t.Context(), row.ID, category)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != len(want.fingerprints) {
			t.Fatalf("%s rows = %d, want %d", category, len(rows), len(want.fingerprints))
		}
		for i, row := range rows {
			var payload map[string]any
			if err := json.Unmarshal(row.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload["auth_method"] != want.method {
				t.Errorf("%s auth_method = %v, want %q", category, payload["auth_method"], want.method)
			}
			if fp := want.fingerprints[i]; fp != "" && payload["public_key_sha256"] != fp {
				t.Errorf("%s row %d public_key_sha256 = %v, want %s", category, i, payload["public_key_sha256"], fp)
			}
		}
	}
}
