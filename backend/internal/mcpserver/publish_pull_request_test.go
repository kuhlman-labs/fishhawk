package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPublishPullRequest_Tool(t *testing.T) {
	runID := uuid.New()
	status, calls := http.StatusCreated, 0
	var body map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/publish-pull-request", func(w http.ResponseWriter, r *http.Request) {
		calls++
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusCreated {
			_, _ = w.Write([]byte(`{"error":{"code":"publication_head_mismatch","message":"moved"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(PublishPullRequestResult{RunID: r.PathValue("run_id"), PRNumber: 7, Created: true})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r := newResolver(srv, nil)
	in := PublishPullRequestInput{RunID: runID.String(), Branch: "b", BaseRef: "main", HeadSHA: vouchFullSHA, Commits: []string{vouchFullSHA}, Reason: "mine", Title: "t"}

	_, out, err := r.publishPullRequest(context.Background(), nil, in)
	if err != nil || out.Result.RunID != runID.String() || out.Result.PRNumber != 7 || !strings.Contains(out.NextStep, "fishhawk_merge_run") {
		t.Fatalf("publish = %+v, %v", out, err)
	}
	// The backend refuses unknown fields, so the body carries exactly its own.
	if _, sent := body["run_id"]; sent || body["branch"] != "b" || body["base_ref"] != "main" || body["head_sha"] != vouchFullSHA ||
		body["reason"] != "mine" || body["title"] != "t" || len(body) != 6 {
		t.Fatalf("body = %v", body)
	}

	status = http.StatusConflict
	if _, _, err := r.publishPullRequest(context.Background(), nil, in); err == nil || !strings.Contains(err.Error(), "publication_head_mismatch") {
		t.Fatalf("refusal = %v", err)
	}

	calls = 0
	bad := in
	bad.RunID = "x"
	if _, _, err := r.publishPullRequest(context.Background(), nil, bad); err == nil {
		t.Fatal("a bad run id was sent")
	}
	bad = in
	bad.Commits = []string{"abc"}
	if _, _, err := r.publishPullRequest(context.Background(), nil, bad); err == nil || !strings.Contains(err.Error(), "rev-list") || calls != 0 {
		t.Fatalf("short commit = %v, calls %d", err, calls)
	}
}
