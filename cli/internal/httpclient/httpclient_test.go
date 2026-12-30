package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestAPIError_RendersErrorRef is the CLI half of the cross-boundary redaction
// proof (E67.15 / #2587, FIX 3). It decodes a SERVER-PRODUCED 5xx envelope —
// captured into testdata/5xx_envelope.golden.json by the backend integration
// test's -update flag, NOT a hand-written mirror — through the same envelope
// path the client uses, and asserts the operator-visible APIError string
// surfaces the correlation handle and no raw cause. Go's internal-package rule
// bars cli/ from importing backend/internal/server, so this cannot be a live
// cross-module test; the golden is the server-produced artifact instead.
// Refresh: `go test ./backend/internal/server/ -run TestErrorRedaction_ServerToMCPConsumer -update`.
// Counterfactual: delete the error_ref rendering in APIError.Error() and this
// goes RED.
func TestAPIError_RendersErrorRef(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "5xx_envelope.golden.json"))
	if err != nil {
		t.Fatalf("read golden (refresh with backend -update): %v", err)
	}
	var env errorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode golden envelope: %v", err)
	}
	if env.Error.ErrorRef == "" {
		t.Fatal("server-produced golden carries no error_ref — the wire contract regressed")
	}
	apiErr := &APIError{
		StatusCode: http.StatusBadGateway,
		Code:       env.Error.Code,
		Message:    env.Error.Message,
		Details:    env.Error.Details,
		ErrorRef:   env.Error.ErrorRef,
	}
	got := apiErr.Error()
	if !strings.Contains(got, "error_ref="+env.Error.ErrorRef) {
		t.Errorf("APIError.Error() = %q, want it to surface error_ref=%s", got, env.Error.ErrorRef)
	}
	if !strings.Contains(got, "work_item_filing_failed") {
		t.Errorf("APIError.Error() = %q, want the code", got)
	}
	// The server-produced artifact itself must carry no raw cause.
	for _, planted := range []string{"ghe.internal.example.com", "SQLSTATE", "SECRET_PAYLOAD"} {
		if strings.Contains(string(raw), planted) {
			t.Errorf("golden envelope leaked a raw-cause fragment %q: %s", planted, raw)
		}
	}
}

// fakeBackend builds a httptest.Server with handlers shaped like
// the production endpoints. Tests can drive each one's behavior via
// fields on fakeBackend.
type fakeBackend struct {
	startStatus  int
	startResp    Run
	getStatus    int
	getResp      Run
	listResp     ListRunsResult
	listStatus   int
	cancelStatus int
	cancelResp   Run
	errBody      string

	gotAuthHeader string
	gotQuery      string
	gotStartBody  []byte
}

func newFakeBackend(t *testing.T) (*fakeBackend, *httptest.Server) {
	t.Helper()
	fb := &fakeBackend{
		startStatus:  http.StatusCreated,
		getStatus:    http.StatusOK,
		listStatus:   http.StatusOK,
		cancelStatus: http.StatusOK,
	}
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	writeErr := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}

	mux.HandleFunc("POST /v0/runs", func(w http.ResponseWriter, r *http.Request) {
		fb.gotAuthHeader = r.Header.Get("Authorization")
		fb.gotStartBody, _ = io.ReadAll(r.Body)
		if fb.startStatus >= 400 {
			writeErr(w, fb.startStatus, fb.errBody)
			return
		}
		writeJSON(w, fb.startStatus, fb.startResp)
	})
	mux.HandleFunc("GET /v0/runs/{run_id}", func(w http.ResponseWriter, r *http.Request) {
		if fb.getStatus >= 400 {
			writeErr(w, fb.getStatus, fb.errBody)
			return
		}
		writeJSON(w, fb.getStatus, fb.getResp)
	})
	mux.HandleFunc("GET /v0/runs", func(w http.ResponseWriter, r *http.Request) {
		fb.gotQuery = r.URL.RawQuery
		if fb.listStatus >= 400 {
			writeErr(w, fb.listStatus, fb.errBody)
			return
		}
		writeJSON(w, fb.listStatus, fb.listResp)
	})
	mux.HandleFunc("POST /v0/runs/{run_id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if fb.cancelStatus >= 400 {
			writeErr(w, fb.cancelStatus, fb.errBody)
			return
		}
		writeJSON(w, fb.cancelStatus, fb.cancelResp)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fb, srv
}

func TestStartRun_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.startResp = Run{
		ID: id, Repo: "x/y", WorkflowID: "w",
		WorkflowSHA: "abc", TriggerSource: "cli", State: "pending",
		CreatedAt: time.Now().UTC(),
	}
	c := New(srv.URL, "tok-123")
	got, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if got.ID != id {
		t.Errorf("ID round-trip: %s vs %s", got.ID, id)
	}
	if fb.gotAuthHeader != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want Bearer tok-123", fb.gotAuthHeader)
	}
}

// TestStartRun_BudgetOverride_Serializes asserts the --override-budget
// flag's value reaches the wire body as budget_override=true (#688),
// and that the field is omitted when false (omitempty).
func TestStartRun_BudgetOverride_Serializes(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startResp = Run{ID: uuid.New(), State: "pending"}
	c := New(srv.URL, "")

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
		BudgetOverride: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fb.gotStartBody), `"budget_override":true`) {
		t.Errorf("body missing budget_override:true: %s", fb.gotStartBody)
	}

	// Default (false) → omitted from the wire body.
	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fb.gotStartBody), "budget_override") {
		t.Errorf("budget_override present when false: %s", fb.gotStartBody)
	}
}

func TestStartRun_NoTokenOmitsAuthHeader(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startResp = Run{ID: uuid.New(), State: "pending"}
	c := New(srv.URL, "") // no token
	if _, err := c.StartRun(context.Background(), CreateRunInput{Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli"}); err != nil {
		t.Fatal(err)
	}
	if fb.gotAuthHeader != "" {
		t.Errorf("Authorization sent when token empty: %q", fb.gotAuthHeader)
	}
}

func TestStartRun_APIError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startStatus = http.StatusBadRequest
	fb.errBody = `{"error":{"code":"validation_failed","message":"repo is required","details":{"field":"repo"}}}`
	c := New(srv.URL, "")
	_, err := c.StartRun(context.Background(), CreateRunInput{})
	if err == nil {
		t.Fatal("expected APIError")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d", apiErr.StatusCode)
	}
	if apiErr.Code != "validation_failed" {
		t.Errorf("Code = %q", apiErr.Code)
	}
	if got, _ := apiErr.Details["field"].(string); got != "repo" {
		t.Errorf("Details.field = %v, want repo", apiErr.Details["field"])
	}
}

func TestStartRun_NonEnvelopedError(t *testing.T) {
	// A 500 with unparseable body should still produce APIError —
	// just without code/message populated. Status code is the only
	// reliable signal.
	fb, srv := newFakeBackend(t)
	fb.startStatus = http.StatusInternalServerError
	fb.errBody = "not json at all"
	c := New(srv.URL, "")
	_, err := c.StartRun(context.Background(), CreateRunInput{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode = %d", apiErr.StatusCode)
	}
}

func TestGetRun_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.getResp = Run{ID: id, State: "running"}
	c := New(srv.URL, "")
	got, err := c.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.State != "running" {
		t.Errorf("got %+v", got)
	}
}

// TestStartRun_Forge_Serializes pins the E45.46 / #3463 wire key: a set
// Forge reaches the body as the literal `forge` key the backend's
// createRunRequest decodes, and an empty Forge OMITS the key so the
// backend's registry ladder derives the forge (the CLI never sends
// `"forge":""`, which the backend would 400 as an invalid value).
func TestStartRun_Forge_Serializes(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startResp = Run{ID: uuid.New(), State: "pending"}
	c := New(srv.URL, "")

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "group/sub/proj", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
		Forge: "gitlab",
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fb.gotStartBody), `"forge":"gitlab"`) {
		t.Errorf("body missing forge:gitlab: %s", fb.gotStartBody)
	}

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fb.gotStartBody), `"forge"`) {
		t.Errorf("forge key present when empty (backend must derive): %s", fb.gotStartBody)
	}
}

// TestGetRun_DecodesForgeFields pins the raw-JSON → Run decode for the
// two E45.46 / #3463 response fields under the backend's literal keys
// (`forge`, `forge_base_url`) — the tags on the CLI struct are the wire
// contract with backend/internal/server's runResponse, and a tag drift
// would silently zero both and route a gitlab run at api.github.com.
func TestGetRun_DecodesForgeFields(t *testing.T) {
	id := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","repo":"group/sub/proj","workflow_id":"w","state":"running","runner_kind":"local","forge":"gitlab","forge_base_url":"https://gitlab.example.com"}`))
	}))
	t.Cleanup(srv.Close)
	got, err := New(srv.URL, "").GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Forge != "gitlab" {
		t.Errorf("Forge = %q, want gitlab", got.Forge)
	}
	if got.ForgeBaseURL != "https://gitlab.example.com" {
		t.Errorf("ForgeBaseURL = %q, want https://gitlab.example.com", got.ForgeBaseURL)
	}
	if got.Repo != "group/sub/proj" {
		t.Errorf("Repo = %q, want the nested path_with_namespace intact", got.Repo)
	}

	// An older backend without the fields decodes to empty strings —
	// the consumer-side github default lives in the callers, not here.
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","repo":"x/y","workflow_id":"w","state":"running","runner_kind":"local"}`))
	}))
	t.Cleanup(older.Close)
	got, err = New(older.URL, "").GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Forge != "" || got.ForgeBaseURL != "" {
		t.Errorf("older backend decoded to Forge=%q ForgeBaseURL=%q, want both empty", got.Forge, got.ForgeBaseURL)
	}
}

func TestGetRun_NotFound(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.getStatus = http.StatusNotFound
	fb.errBody = `{"error":{"code":"run_not_found","message":"no run with that id"}}`
	c := New(srv.URL, "")
	_, err := c.GetRun(context.Background(), uuid.New())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "run_not_found" {
		t.Errorf("err = %v, want APIError run_not_found", err)
	}
}

func TestListRuns_QueryStringEncoding(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.listResp = ListRunsResult{Items: []Run{{ID: uuid.New()}}}
	c := New(srv.URL, "")
	_, err := c.ListRuns(context.Background(), ListRunsFilter{
		Repo: "x/y", WorkflowID: "w", State: "running", Limit: 25, Cursor: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"repo=x%2Fy", "workflow_id=w", "state=running", "limit=25", "cursor=abc"} {
		if !strings.Contains(fb.gotQuery, want) {
			t.Errorf("query %q missing %q", fb.gotQuery, want)
		}
	}
}

func TestListRuns_EmptyFiltersDropped(t *testing.T) {
	fb, srv := newFakeBackend(t)
	c := New(srv.URL, "")
	_, _ = c.ListRuns(context.Background(), ListRunsFilter{})
	if fb.gotQuery != "" {
		t.Errorf("query = %q, want empty when no filters", fb.gotQuery)
	}
}

func TestCancelRun_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.cancelResp = Run{ID: id, State: "cancelled"}
	c := New(srv.URL, "")
	got, err := c.CancelRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "cancelled" {
		t.Errorf("State = %q", got.State)
	}
}

func TestDo_BadBaseURL(t *testing.T) {
	c := &Client{HTTP: &http.Client{Timeout: time.Second}}
	if _, err := c.GetRun(context.Background(), uuid.New()); err == nil {
		t.Fatal("expected error for empty BaseURL")
	}
}

func TestDo_NetworkError(t *testing.T) {
	c := New("http://127.0.0.1:1", "") // port 1 = "won't connect"
	c.HTTP.Timeout = 100 * time.Millisecond
	_, err := c.GetRun(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("expected network error")
	}
}

func TestShipLocalPullRequest_201(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	prID := uuid.New()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if !strings.Contains(r.URL.Path, runID.String()) {
			t.Errorf("path %q does not contain run_id %s", r.URL.Path, runID)
		}
		if got := r.URL.Query().Get("stage_id"); got != stageID.String() {
			t.Errorf("stage_id = %q, want %s", got, stageID)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		if sig := r.Header.Get("X-Fishhawk-Signature"); sig != "" {
			t.Errorf("X-Fishhawk-Signature present: %q", sig)
		}
		var in ShipLocalPullRequestInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if in.PRNumber != 42 || in.PRURL != "https://github.com/x/y/pull/42" {
			t.Errorf("body round-trip: %+v", in)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ShipLocalPullRequestResult{
			ID: prID, StageID: stageID, ContentHash: "abc123",
			PRNumber: 42, PRURL: "https://github.com/x/y/pull/42",
			HeadSHA: "deadbeef", Idempotent: false,
		})
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "test-token")
	got, err := c.ShipLocalPullRequest(context.Background(), runID, stageID, ShipLocalPullRequestInput{
		PRNumber: 42, PRURL: "https://github.com/x/y/pull/42",
		Branch: "feat/x", HeadSHA: "deadbeef", BaseSHA: "cafebabe",
		Title: "Add feature", Body: "desc", FilesChangedCount: 3,
	})
	if err != nil {
		t.Fatalf("ShipLocalPullRequest: %v", err)
	}
	if got.ID != prID {
		t.Errorf("ID = %s, want %s", got.ID, prID)
	}
	if got.Idempotent {
		t.Errorf("Idempotent = true, want false for 201")
	}
}

func TestShipLocalPullRequest_Idempotent(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(ShipLocalPullRequestResult{
			ID: uuid.New(), StageID: stageID,
			PRNumber: 7, PRURL: "https://github.com/x/y/pull/7",
			HeadSHA: "aabbcc", Idempotent: true,
		})
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "test-token")
	got, err := c.ShipLocalPullRequest(context.Background(), runID, stageID, ShipLocalPullRequestInput{
		PRNumber: 7, PRURL: "https://github.com/x/y/pull/7",
		Branch: "feat/y", HeadSHA: "aabbcc", BaseSHA: "001122",
		Title: "Redo feature", Body: "",
	})
	if err != nil {
		t.Fatalf("ShipLocalPullRequest idempotent: %v", err)
	}
	if !got.Idempotent {
		t.Errorf("Idempotent = false, want true for 200 idempotent response")
	}
}

func TestShipLocalPullRequest_APIError(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"signature_or_bearer_required","message":"provide a bearer token or a valid HMAC signature","details":null}}`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	_, err := c.ShipLocalPullRequest(context.Background(), runID, stageID, ShipLocalPullRequestInput{
		PRNumber: 1, PRURL: "https://github.com/x/y/pull/1",
		Branch: "b", HeadSHA: "h", BaseSHA: "s", Title: "t", Body: "b",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want 401", apiErr.StatusCode)
	}
	if apiErr.Code != "signature_or_bearer_required" {
		t.Errorf("Code = %q, want signature_or_bearer_required", apiErr.Code)
	}
}

func TestGetStage(t *testing.T) {
	stageID := uuid.New()
	runID := uuid.New()
	tests := []struct {
		name        string
		status      int
		body        string
		wantState   string
		wantErrCode string
	}{
		{
			name:   "200 decodes stage",
			status: http.StatusOK,
			body: `{"id":"` + stageID.String() + `","run_id":"` + runID.String() + `",` +
				`"sequence":1,"type":"plan","executor":{"kind":"local","ref":"v1"},` +
				`"state":"awaiting_approval","created_at":"2024-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z"}`,
			wantState: "awaiting_approval",
		},
		{
			name:        "404 returns APIError",
			status:      http.StatusNotFound,
			body:        `{"error":{"code":"stage_not_found","message":"no stage with that id"}}`,
			wantErrCode: "stage_not_found",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			c := New(srv.URL, "")
			got, err := c.GetStage(context.Background(), stageID)
			if tc.wantErrCode != "" {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.wantErrCode {
					t.Errorf("err = %v, want APIError %q", err, tc.wantErrCode)
				}
				if apiErr.StatusCode != tc.status {
					t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, tc.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetStage: %v", err)
			}
			if got.ID != stageID {
				t.Errorf("ID = %s, want %s", got.ID, stageID)
			}
			if got.State != tc.wantState {
				t.Errorf("State = %q, want %q", got.State, tc.wantState)
			}
		})
	}
}

// TestSubmitApproval_DecodesBothResponseShapes pins the #986 wire seam
// from the client side: a bare-Stage 200 (first submission) decodes to
// zero-valued duplicate fields, and a duplicate-labeled 200 surfaces
// duplicate_submission/prior_decision/prior_submitted_at.
func TestSubmitApproval_DecodesBothResponseShapes(t *testing.T) {
	stageID := uuid.New()
	runID := uuid.New()
	stageJSON := `"id":"` + stageID.String() + `","run_id":"` + runID.String() + `",` +
		`"sequence":1,"type":"plan","executor":{"kind":"agent","ref":"claude-code"},` +
		`"state":"succeeded","created_at":"2026-06-10T00:00:00Z","updated_at":"2026-06-10T00:00:00Z"`
	tests := []struct {
		name          string
		body          string
		wantDuplicate bool
		wantPrior     string
	}{
		{
			name: "first submission: bare Stage, zero duplicate fields",
			body: `{` + stageJSON + `}`,
		},
		{
			name: "duplicate: labeled fields decoded",
			body: `{` + stageJSON + `,"duplicate_submission":true,` +
				`"prior_decision":"approve","prior_submitted_at":"2026-06-10T12:00:00Z"}`,
			wantDuplicate: true,
			wantPrior:     "approve",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			c := New(srv.URL, "")
			got, err := c.SubmitApproval(context.Background(), stageID, SubmitApprovalInput{
				Decision: ApprovalApprove,
			})
			if err != nil {
				t.Fatalf("SubmitApproval: %v", err)
			}
			if got.ID != stageID || got.State != "succeeded" {
				t.Errorf("stage = (%s, %s), want (%s, succeeded)", got.ID, got.State, stageID)
			}
			if got.DuplicateSubmission != tc.wantDuplicate {
				t.Errorf("DuplicateSubmission = %v, want %v", got.DuplicateSubmission, tc.wantDuplicate)
			}
			if got.PriorDecision != tc.wantPrior {
				t.Errorf("PriorDecision = %q, want %q", got.PriorDecision, tc.wantPrior)
			}
			if tc.wantDuplicate && got.PriorSubmittedAt == "" {
				t.Errorf("PriorSubmittedAt empty on the duplicate path")
			}
		})
	}
}

// TestSubmitRevise_RequestShaping pins the wire shape of the #1099
// revise client method: the constraint + force flag ride the JSON body,
// the request lands on POST /v0/stages/{id}/revise, and the re-opened
// Stage decodes back.
func TestSubmitRevise_RequestShaping(t *testing.T) {
	stageID := uuid.New()
	runID := uuid.New()

	var gotMethod, gotPath string
	var gotBody struct {
		Constraint          string `json:"constraint"`
		ForceAdditionalPass bool   `json:"force_additional_pass"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"`+stageID.String()+`","run_id":"`+runID.String()+`",`+
			`"sequence":1,"type":"plan","executor":{"kind":"agent","ref":"claude-code"},`+
			`"state":"pending","created_at":"2026-06-15T00:00:00Z","updated_at":"2026-06-15T00:00:00Z",`+
			`"revision_base":{"original_bytes":63761,"cap_bytes":60000,"elided":true,"mode":"digest",`+
			`"rendered_bytes":41000,"elided_bytes":22761,`+
			`"elisions":[{"field":"summary","bytes_shown":2000,"bytes_dropped":3073}],`+
			`"elisions_omitted":2,"unrendered_keys":["generated_by","ticket_reference"]}}`)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	got, err := c.SubmitRevise(context.Background(), stageID, SubmitReviseInput{
		Constraint:          "use the existing retry helper",
		ForceAdditionalPass: true,
	})
	if err != nil {
		t.Fatalf("SubmitRevise: %v", err)
	}
	// #3442: every revision_base key decodes (the CLI mirror of the backend's
	// prompt.RevisionBaseAssessment is a convention copy — this pins it).
	rb := got.RevisionBase
	if rb == nil {
		t.Fatalf("revision_base did not decode: %+v", got)
	}
	if rb.OriginalBytes != 63761 || rb.CapBytes != 60000 || !rb.Elided || rb.Mode != RevisionBaseModeDigest ||
		rb.RenderedBytes != 41000 || rb.ElidedBytes != 22761 || rb.ElisionsOmitted != 2 {
		t.Errorf("revision_base scalars = %+v, want the fixture's", rb)
	}
	if len(rb.Elisions) != 1 || rb.Elisions[0].Field != "summary" || rb.Elisions[0].BytesShown != 2000 || rb.Elisions[0].BytesDropped != 3073 {
		t.Errorf("revision_base.elisions = %+v, want [{summary 2000 3073}]", rb.Elisions)
	}
	if len(rb.UnrenderedKeys) != 2 || rb.UnrenderedKeys[0] != "generated_by" {
		t.Errorf("revision_base.unrendered_keys = %v, want [generated_by ticket_reference]", rb.UnrenderedKeys)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if want := "/v0/stages/" + stageID.String() + "/revise"; gotPath != want {
		t.Errorf("path = %s, want %s", gotPath, want)
	}
	if gotBody.Constraint != "use the existing retry helper" {
		t.Errorf("body constraint = %q, want the threaded constraint", gotBody.Constraint)
	}
	if !gotBody.ForceAdditionalPass {
		t.Errorf("body force_additional_pass = false, want true")
	}
	if got.ID != stageID || got.State != "pending" {
		t.Errorf("stage = (%s, %s), want (%s, pending)", got.ID, got.State, stageID)
	}
}

// TestSubmitRevise_LegacyBody_NilRevisionBase: a pre-#3442 Stage-only 200
// body decodes with a nil RevisionBase (the older-backend degrade).
func TestSubmitRevise_LegacyBody_NilRevisionBase(t *testing.T) {
	stageID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"`+stageID.String()+`","run_id":"`+uuid.New().String()+`",`+
			`"sequence":1,"type":"plan","executor":{"kind":"agent","ref":"claude-code"},"state":"pending"}`)
	}))
	t.Cleanup(srv.Close)

	got, err := New(srv.URL, "").SubmitRevise(context.Background(), stageID, SubmitReviseInput{Constraint: "x"})
	if err != nil {
		t.Fatalf("SubmitRevise: %v", err)
	}
	if got.ID != stageID || got.RevisionBase != nil {
		t.Errorf("legacy body decoded (%s, %+v), want (%s, nil revision_base)", got.ID, got.RevisionBase, stageID)
	}
}

// TestRevisionBaseNotice_WordingAgreesWithMode pins approval condition 1 of
// #3442 on the CLI side: "step-complete digest" only for the digest modes, a
// distinct byte-cut sentence for mode cut, nothing for whole/nil.
func TestRevisionBaseNotice_WordingAgreesWithMode(t *testing.T) {
	base := RevisionBaseAssessment{OriginalBytes: 70000, CapBytes: 60000, Elided: true, RenderedBytes: 60000, ElidedBytes: 10000}
	for _, tc := range []struct{ mode, want, reject string }{
		{RevisionBaseModeDigest, "step-complete digest", "byte-cut"},
		{RevisionBaseModeDigestShrunk, "SHRUNKEN step-complete digest", "byte-cut"},
		{RevisionBaseModeCut, "byte-cut prefix", "step-complete"},
	} {
		a := base
		a.Mode = tc.mode
		got := RevisionBaseNotice(&a)
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.reject) || !strings.Contains(got, "70000") {
			t.Errorf("mode %q notice = %q, want %q and not %q", tc.mode, got, tc.want, tc.reject)
		}
	}
	whole := base
	whole.Elided, whole.Mode = false, RevisionBaseModeWhole
	if RevisionBaseNotice(&whole) != "" || RevisionBaseNotice(nil) != "" {
		t.Errorf("a whole/nil assessment produced a notice")
	}
}

func TestAPIError_Error(t *testing.T) {
	tests := []struct {
		name string
		err  *APIError
		want string
	}{
		{"with code", &APIError{StatusCode: 400, Code: "x", Message: "y"}, "fishhawk: HTTP 400 (x): y"},
		{"no code", &APIError{StatusCode: 500}, "fishhawk: HTTP 500"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- scope amendments ---

func TestListScopeAmendments_WaitForwardedAndEnvelopeDecoded(t *testing.T) {
	runID := uuid.New()
	amendID := uuid.New()
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(scopeAmendmentListResult{Items: []ScopeAmendment{
			{
				ID: amendID, RunID: runID, StageID: uuid.New(), Status: "pending",
				Paths:  []ScopeAmendmentPath{{Path: "a/b_test.go", Operation: "create"}},
				Reason: "coupled test",
			},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	items, err := c.ListScopeAmendments(context.Background(), runID, 25)
	if err != nil {
		t.Fatalf("ListScopeAmendments: %v", err)
	}
	if !strings.Contains(gotQuery, "wait=25") {
		t.Errorf("query missing wait=25: %q", gotQuery)
	}
	if len(items) != 1 || items[0].ID != amendID {
		t.Fatalf("decode mismatch: %+v", items)
	}
	if items[0].Paths[0].Path != "a/b_test.go" || items[0].Paths[0].Operation != "create" {
		t.Errorf("path entry decode mismatch: %+v", items[0].Paths)
	}
}

func TestListScopeAmendments_WaitOmittedWhenNonPositive(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(scopeAmendmentListResult{Items: nil})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	if _, err := c.ListScopeAmendments(context.Background(), uuid.New(), 0); err != nil {
		t.Fatalf("ListScopeAmendments: %v", err)
	}
	if strings.Contains(gotQuery, "wait") {
		t.Errorf("wait should be omitted for <=0: %q", gotQuery)
	}
}

func TestGetRunStageWait_WaitForwardedAndEnvelopeDecoded(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	var gotPath, gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/stages/{stage_id}", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// The backend embeds the canonical stage shape (which also carries
		// a top-level `state`) AND the wait envelope's state/terminal plus
		// failure fields. Serve both to prove the projection reads the
		// envelope, not the embedded stage.
		_, _ = io.WriteString(w, `{"id":"`+stageID.String()+`","run_id":"`+runID.String()+`",`+
			`"type":"implement","failure_category":"category_b","failure_reason":"scope drift",`+
			`"state":"failed","terminal":true}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	got, err := c.GetRunStageWait(context.Background(), runID, stageID, 25)
	if err != nil {
		t.Fatalf("GetRunStageWait: %v", err)
	}
	if wantPath := "/v0/runs/" + runID.String() + "/stages/" + stageID.String(); gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
	if !strings.Contains(gotQuery, "wait=25") {
		t.Errorf("query missing wait=25: %q", gotQuery)
	}
	if got.ID != stageID || got.RunID != runID {
		t.Errorf("id/run_id mismatch: %+v", got)
	}
	if got.State != "failed" || !got.Terminal {
		t.Errorf("state/terminal decode mismatch: state=%q terminal=%v", got.State, got.Terminal)
	}
	if got.FailureCategory == nil || *got.FailureCategory != "category_b" {
		t.Errorf("failure_category decode mismatch: %v", got.FailureCategory)
	}
	if got.FailureReason == nil || *got.FailureReason != "scope drift" {
		t.Errorf("failure_reason decode mismatch: %v", got.FailureReason)
	}
}

func TestGetRunStageWait_WaitOmittedWhenNonPositive(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}/stages/{stage_id}", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"state":"running","terminal":false}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	got, err := c.GetRunStageWait(context.Background(), uuid.New(), uuid.New(), 0)
	if err != nil {
		t.Fatalf("GetRunStageWait: %v", err)
	}
	if strings.Contains(gotQuery, "wait") {
		t.Errorf("wait should be omitted for <=0: %q", gotQuery)
	}
	if got.State != "running" || got.Terminal {
		t.Errorf("non-terminal decode mismatch: %+v", got)
	}
	if got.FailureCategory != nil {
		t.Errorf("failure_category should be nil, got %v", got.FailureCategory)
	}
}

func TestListStageArtifacts_EnvelopeDecoded(t *testing.T) {
	stageID := uuid.New()
	schema := "standard_v1"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/stages/{stage_id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(listArtifactsResult{Items: []Artifact{
			{ID: uuid.New(), StageID: stageID, Kind: "plan", SchemaVersion: &schema,
				Content: json.RawMessage(`{"scope":{"files":[{"path":"a/b.go"}]}}`)},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	arts, err := c.ListStageArtifacts(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListStageArtifacts: %v", err)
	}
	if len(arts) != 1 || arts[0].Kind != "plan" || arts[0].SchemaVersion == nil || *arts[0].SchemaVersion != "standard_v1" {
		t.Fatalf("decode mismatch: %+v", arts)
	}
	if !strings.Contains(string(arts[0].Content), "a/b.go") {
		t.Errorf("content decode mismatch: %s", arts[0].Content)
	}
}

func TestRollbackDeployment_202Decoded(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/deployment/rollback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if got := r.PathValue("run_id"); got != runID.String() {
			t.Errorf("run_id = %q, want %s", got, runID)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer op-tok" {
			t.Errorf("Authorization = %q, want Bearer op-tok", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(RollbackDeploymentResult{
			RunID: runID, StageID: stageID, Target: "github_actions",
			GHARunID: 998877, ExternalRunURL: "https://github.com/x/y/actions/runs/998877",
			Message: "rollback re-dispatched",
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	got, err := c.RollbackDeployment(context.Background(), runID)
	if err != nil {
		t.Fatalf("RollbackDeployment: %v", err)
	}
	if got.StageID != stageID {
		t.Errorf("StageID = %s, want %s", got.StageID, stageID)
	}
	if got.Target != "github_actions" || got.GHARunID != 998877 {
		t.Errorf("handle round-trip mismatch: %+v", got)
	}
	if got.ExternalRunURL == "" || got.Message == "" {
		t.Errorf("expected external_run_url + message: %+v", got)
	}
}

func TestRollbackDeployment_APIErrorPassthrough(t *testing.T) {
	runID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/deployment/rollback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"deploy_not_settled","message":"deploy stage has not reached a terminal outcome; nothing to roll back","details":null}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	_, err := c.RollbackDeployment(context.Background(), runID)
	if err == nil {
		t.Fatal("expected error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusConflict {
		t.Errorf("StatusCode = %d, want 409", apiErr.StatusCode)
	}
	if apiErr.Code != "deploy_not_settled" {
		t.Errorf("Code = %q, want deploy_not_settled", apiErr.Code)
	}
}

// --- releases (E33.5 / #1590, ADR-051) ---

func TestPreviewReleaseNotes_ReadsMarkdownBody(t *testing.T) {
	var gotQuery, gotAccept, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/releases/notes/preview", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotAccept = r.Header.Get("Accept")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "# Release notes\n\nsuggested bump: minor (because ...)\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "op-tok")
	md, err := c.PreviewReleaseNotes(context.Background(), "acme/app", "v1.0.0", "HEAD")
	if err != nil {
		t.Fatalf("PreviewReleaseNotes: %v", err)
	}
	// The raw markdown body is returned verbatim — NOT JSON-decoded.
	if !strings.Contains(md, "suggested bump: minor") {
		t.Errorf("markdown mismatch: %q", md)
	}
	for _, want := range []string{"repo=acme%2Fapp", "from=v1.0.0", "to=HEAD"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if gotAccept != "text/markdown" {
		t.Errorf("Accept = %q, want text/markdown", gotAccept)
	}
	if gotAuth != "Bearer op-tok" {
		t.Errorf("Authorization = %q, want Bearer op-tok", gotAuth)
	}
}

func TestPreviewReleaseNotes_APIErrorEnvelope(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/releases/notes/preview", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"authentication_required","message":"an authenticated token is required","details":null}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	_, err := c.PreviewReleaseNotes(context.Background(), "acme/app", "a", "b")
	if err == nil {
		t.Fatal("expected error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != "authentication_required" {
		t.Errorf("envelope mismatch: %+v", apiErr)
	}
}

func TestPrepareReleaseNotes_BodyAndResponse(t *testing.T) {
	var gotBody []byte
	stageID := uuid.New()
	artifactID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/releases/notes", func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ReleaseNotesResult{
			ArtifactID: artifactID.String(), StageID: stageID.String(),
			Repo: "acme/app", From: "v1.0.0", To: "HEAD", ContentHash: "deadbeef", Markdown: "# Notes\n",
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "tok")
	got, err := c.PrepareReleaseNotes(context.Background(), PrepareReleaseNotesInput{
		Repo: "acme/app", From: "v1.0.0", To: "HEAD", StageID: stageID.String(),
	})
	if err != nil {
		t.Fatalf("PrepareReleaseNotes: %v", err)
	}
	if got.ArtifactID != artifactID.String() || got.ContentHash != "deadbeef" || got.Markdown != "# Notes\n" {
		t.Errorf("decoded mismatch: %+v", got)
	}
	for _, want := range []string{`"repo":"acme/app"`, `"from":"v1.0.0"`, `"to":"HEAD"`, `"stage_id":"` + stageID.String()} {
		if !strings.Contains(string(gotBody), want) {
			t.Errorf("body missing %q: %s", want, gotBody)
		}
	}
}

func TestCutRelease_BodyOmitsOptionalFields(t *testing.T) {
	var gotBody []byte
	artifactID := uuid.New()
	runID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/releases/cut", func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(CutReleaseResult{
			Version: "v1.4.0", ArtifactID: artifactID.String(), ContentHash: "abc", Recorded: true,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "tok")
	// StageID + BumpLevel omitted → omitempty must drop them from the wire body
	// (the backend decodes with DisallowUnknownFields, so an empty-but-present
	// key is fine, but omitting matches the "optional" contract).
	got, err := c.CutRelease(context.Background(), CutReleaseInput{
		Repo: "acme/app", RunID: runID.String(), ArtifactID: artifactID.String(), Version: "v1.4.0",
	})
	if err != nil {
		t.Fatalf("CutRelease: %v", err)
	}
	if got.Version != "v1.4.0" || !got.Recorded {
		t.Errorf("decoded mismatch: %+v", got)
	}
	if strings.Contains(string(gotBody), "stage_id") || strings.Contains(string(gotBody), "bump_level") {
		t.Errorf("optional fields should be omitted: %s", gotBody)
	}
	for _, want := range []string{`"repo":"acme/app"`, `"run_id":"` + runID.String(), `"version":"v1.4.0"`} {
		if !strings.Contains(string(gotBody), want) {
			t.Errorf("body missing %q: %s", want, gotBody)
		}
	}
}

func TestCutRelease_APIErrorPassthrough(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/releases/cut", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"artifact_wrong_kind","message":"artifact is not a release_notes artifact","details":null}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "tok")
	_, err := c.CutRelease(context.Background(), CutReleaseInput{
		Repo: "acme/app", RunID: uuid.New().String(), ArtifactID: uuid.New().String(), Version: "v1.0.0",
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusConflict || apiErr.Code != "artifact_wrong_kind" {
		t.Errorf("envelope mismatch: %+v", apiErr)
	}
}

func TestPublishRelease_BodyAndFlags(t *testing.T) {
	var gotBody []byte
	artifactID := uuid.New()
	runID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/releases/publish", func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"release_url":"https://github.com/acme/app/releases/tag/v1.4.0","tag":"v1.4.0",`+
			`"artifact_id":"`+artifactID.String()+`","content_hash":"abc","published":true,"idempotent":false,`+
			`"asset":false,"asset_skipped_reason":"release_immutable"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "tok")
	got, err := c.PublishRelease(context.Background(), PublishReleaseInput{
		Repo: "acme/app", Tag: "v1.4.0", RunID: runID.String(), ArtifactID: artifactID.String(),
	})
	if err != nil {
		t.Fatalf("PublishRelease: %v", err)
	}
	if got.ReleaseURL == "" || !got.Published || got.Idempotent {
		t.Errorf("decoded mismatch: %+v", got)
	}
	if got.Asset || got.AssetSkippedReason != "release_immutable" {
		t.Errorf("asset fields = %t/%q, want false/release_immutable", got.Asset, got.AssetSkippedReason)
	}
	if strings.Contains(string(gotBody), "stage_id") {
		t.Errorf("optional stage_id should be omitted: %s", gotBody)
	}
	for _, want := range []string{`"repo":"acme/app"`, `"tag":"v1.4.0"`, `"run_id":"` + runID.String(), `"artifact_id":"` + artifactID.String()} {
		if !strings.Contains(string(gotBody), want) {
			t.Errorf("body missing %q: %s", want, gotBody)
		}
	}
}

// --- campaigns (ADR-047 / #1437) ---

func TestCreateCampaign_BodyMarshalingAndOmitempty(t *testing.T) {
	var gotBody []byte
	id := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/campaigns", func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Campaign{ID: id, Repo: "x/y", EpicRef: "issue:1439", State: "pending", PausePolicy: "pause_item"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "tok")

	// With pause_policy → serialized.
	got, err := c.CreateCampaign(context.Background(), CreateCampaignInput{
		Repo: "x/y", EpicRef: "issue:1439", PausePolicy: "pause_item",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if got.ID != id || got.PausePolicy != "pause_item" {
		t.Errorf("decoded mismatch: %+v", got)
	}
	for _, want := range []string{`"repo":"x/y"`, `"epic_ref":"issue:1439"`, `"pause_policy":"pause_item"`} {
		if !strings.Contains(string(gotBody), want) {
			t.Errorf("body missing %q: %s", want, gotBody)
		}
	}

	// Without pause_policy → omitted (omitempty).
	if _, err := c.CreateCampaign(context.Background(), CreateCampaignInput{Repo: "x/y", EpicRef: "issue:1439"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gotBody), "pause_policy") {
		t.Errorf("pause_policy present when empty: %s", gotBody)
	}

	// Nil OperatorAgent → key omitted (json.RawMessage omitempty drops a
	// nil/zero-length value).
	if strings.Contains(string(gotBody), "operator_agent") {
		t.Errorf("operator_agent present when nil: %s", gotBody)
	}

	// Set OperatorAgent → forwarded verbatim.
	if _, err := c.CreateCampaign(context.Background(), CreateCampaignInput{
		Repo: "x/y", EpicRef: "issue:1439", OperatorAgent: json.RawMessage(`{"may_approve":"always"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBody), `"operator_agent":{"may_approve":"always"}`) {
		t.Errorf("operator_agent not forwarded verbatim: %s", gotBody)
	}

	// Explicit empty object → preserved on the wire (the wholesale-override
	// with no delegated knobs; distinct from omitted).
	if _, err := c.CreateCampaign(context.Background(), CreateCampaignInput{
		Repo: "x/y", EpicRef: "issue:1439", OperatorAgent: json.RawMessage("{}"),
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotBody), `"operator_agent":{}`) {
		t.Errorf("explicit empty operator_agent not preserved: %s", gotBody)
	}
}

func TestCreateCampaign_APIError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/campaigns", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_scope","message":"missing write:campaigns","details":{"required_scope":"write:campaigns"}}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")
	_, err := c.CreateCampaign(context.Background(), CreateCampaignInput{Repo: "x/y", EpicRef: "issue:1439"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "insufficient_scope" {
		t.Fatalf("err = %v, want APIError insufficient_scope", err)
	}
}

func TestGetCampaignStatus_DecodesNestedSurface(t *testing.T) {
	id := uuid.New()
	runID := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/campaigns/{campaign_id}/status", func(w http.ResponseWriter, r *http.Request) {
		if got := r.PathValue("campaign_id"); got != id.String() {
			t.Errorf("campaign_id = %q, want %s", got, id)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CampaignStatus{
			Campaign: Campaign{ID: id, Repo: "x/y", EpicRef: "issue:1439", State: "running", PausePolicy: "pause_campaign"},
			Items: []CampaignItem{
				{ID: uuid.New(), IssueRef: "issue:1441", State: "running", RunID: &runID, DependsOn: []string{}},
				{ID: uuid.New(), IssueRef: "issue:1442", State: "blocked", DependsOn: []string{"issue:1441"}},
			},
			Rollup:     CampaignRollup{Running: []string{"issue:1441"}, Blocked: []string{"issue:1442"}},
			NextAction: CampaignNextAction{Action: "wait", Detail: "items running or blocked"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")

	got, err := c.GetCampaignStatus(context.Background(), id)
	if err != nil {
		t.Fatalf("GetCampaignStatus: %v", err)
	}
	if got.Campaign.ID != id || got.Campaign.State != "running" {
		t.Errorf("campaign mismatch: %+v", got.Campaign)
	}
	if len(got.Items) != 2 || got.Items[0].RunID == nil || *got.Items[0].RunID != runID {
		t.Errorf("items mismatch: %+v", got.Items)
	}
	if got.Items[1].RunID != nil {
		t.Errorf("unlinked item should have nil RunID: %+v", got.Items[1])
	}
	if len(got.Rollup.Running) != 1 || got.NextAction.Action != "wait" {
		t.Errorf("rollup/next_action mismatch: %+v / %+v", got.Rollup, got.NextAction)
	}
}

func TestListCampaigns_QueryStringEncoding(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/campaigns", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ListCampaignsResult{
			Items:      []Campaign{{ID: uuid.New(), Repo: "x/y", EpicRef: "issue:1439", State: "running"}},
			NextCursor: "cursor-abc",
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")

	got, err := c.ListCampaigns(context.Background(), ListCampaignsFilter{
		Repo: "x/y", State: "running", Limit: 25, Cursor: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"repo=x%2Fy", "state=running", "limit=25", "cursor=abc"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if got.NextCursor != "cursor-abc" || len(got.Items) != 1 {
		t.Errorf("decode mismatch: %+v", got)
	}
}

func TestListCampaigns_EmptyFiltersDropped(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/campaigns", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ListCampaignsResult{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")
	if _, err := c.ListCampaigns(context.Background(), ListCampaignsFilter{}); err != nil {
		t.Fatal(err)
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want empty when no filters", gotQuery)
	}
}

func TestResumeCampaign_NoBodyPost(t *testing.T) {
	id := uuid.New()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/resume", func(w http.ResponseWriter, r *http.Request) {
		if got := r.PathValue("campaign_id"); got != id.String() {
			t.Errorf("campaign_id = %q, want %s", got, id)
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) != 0 {
			t.Errorf("expected no request body, got %q", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Campaign{ID: id, State: "running"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")

	got, err := c.ResumeCampaign(context.Background(), id)
	if err != nil {
		t.Fatalf("ResumeCampaign: %v", err)
	}
	if got.ID != id || got.State != "running" {
		t.Errorf("decode mismatch: %+v", got)
	}
}

func TestResumeCampaign_NotPaused409(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/resume", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"campaign_not_paused","message":"the campaign has no paused state to resume","details":null}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")
	_, err := c.ResumeCampaign(context.Background(), uuid.New())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusConflict || apiErr.Code != "campaign_not_paused" {
		t.Errorf("apiErr = %+v, want 409 campaign_not_paused", apiErr)
	}
}

// --- audit export (E9.4 / #1607) ---

// TestExportAudit_QueryEncodingAndHeaders asserts the JSON export
// method builds the shared query (repeatable run_id) and parses the
// continuation headers on a complete=false page.
func TestExportAudit_QueryEncodingAndHeaders(t *testing.T) {
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/audit/export", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("X-Fishhawk-Export-Complete", "false")
		w.Header().Set("X-Fishhawk-Export-Next-Cursor", "next-tok")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"schema":"v1"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	page, err := c.ExportAudit(context.Background(), ExportAuditParams{
		From:   "2026-01-01T00:00:00Z",
		To:     "2026-02-01T00:00:00Z",
		Repo:   "x/y",
		RunIDs: []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"},
		Limit:  5,
	})
	if err != nil {
		t.Fatalf("ExportAudit: %v", err)
	}
	// Repeatable run_id: both must be present as separate params.
	for _, want := range []string{
		"from=2026-01-01T00%3A00%3A00Z",
		"to=2026-02-01T00%3A00%3A00Z",
		"repo=x%2Fy",
		"run_id=11111111-1111-1111-1111-111111111111",
		"run_id=22222222-2222-2222-2222-222222222222",
		"limit=5",
	} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query missing %q: %s", want, gotQuery)
		}
	}
	if page.Complete {
		t.Error("Complete = true, want false")
	}
	if page.NextCursor != "next-tok" {
		t.Errorf("NextCursor = %q, want next-tok", page.NextCursor)
	}
	if string(page.Body) != `{"schema":"v1"}` {
		t.Errorf("Body = %q", page.Body)
	}
}

// TestExportAudit_CompleteTrueHeader asserts a complete=true page parses
// with an empty NextCursor and forwards the cursor param when set.
func TestExportAudit_CompleteTrueHeader(t *testing.T) {
	var gotCursor string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/audit/export", func(w http.ResponseWriter, r *http.Request) {
		gotCursor = r.URL.Query().Get("cursor")
		w.Header().Set("X-Fishhawk-Export-Complete", "true")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"schema":"v1","runs":{}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	page, err := c.ExportAudit(context.Background(), ExportAuditParams{Cursor: "resume-here"})
	if err != nil {
		t.Fatalf("ExportAudit: %v", err)
	}
	if gotCursor != "resume-here" {
		t.Errorf("forwarded cursor = %q, want resume-here", gotCursor)
	}
	if !page.Complete {
		t.Error("Complete = false, want true")
	}
	if page.NextCursor != "" {
		t.Errorf("NextCursor = %q, want empty on complete page", page.NextCursor)
	}
}

// TestExportAuditCSV_HeadersAndBody asserts the CSV method hits the .csv
// path and returns the body bytes verbatim with parsed headers.
func TestExportAuditCSV_HeadersAndBody(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/audit/export.csv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fishhawk-Export-Complete", "false")
		w.Header().Set("X-Fishhawk-Export-Next-Cursor", "csv-next")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ts,run_id\n2026-01-01,abc\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	page, err := c.ExportAuditCSV(context.Background(), ExportAuditParams{Limit: 1})
	if err != nil {
		t.Fatalf("ExportAuditCSV: %v", err)
	}
	if page.Complete || page.NextCursor != "csv-next" {
		t.Errorf("continuation = (%v,%q), want (false,csv-next)", page.Complete, page.NextCursor)
	}
	if string(page.Body) != "ts,run_id\n2026-01-01,abc\n" {
		t.Errorf("Body = %q", page.Body)
	}
}

// TestExportAudit_APIErrorPassThrough asserts a non-2xx surfaces the
// typed *APIError envelope (validation_failed on the mutual-exclusion
// path).
func TestExportAudit_APIErrorPassThrough(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/audit/export", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"validation_failed","message":"run_id cannot be combined with repo, from, or to","details":{"field":"run_id"}}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := New(srv.URL, "")
	_, err := c.ExportAudit(context.Background(), ExportAuditParams{
		Repo:   "x/y",
		RunIDs: []string{"11111111-1111-1111-1111-111111111111"},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != "validation_failed" {
		t.Errorf("apiErr = %+v, want 400 validation_failed", apiErr)
	}
}

// TestExportAudit_BadBaseURL asserts the BaseURL guard fires before any
// network call, mirroring TestDo_BadBaseURL.
func TestExportAudit_BadBaseURL(t *testing.T) {
	c := &Client{}
	if _, err := c.ExportAudit(context.Background(), ExportAuditParams{}); err == nil {
		t.Fatal("expected error for empty BaseURL")
	}
}

// --- W2: the applies_to wire fields serialize onto the request body (#2226) ---

// TestStartRun_W2_IssueLabels_Serialize asserts issue_context.labels reaches
// the wire under exactly that key. The backend decodes POST /v0/runs with
// DisallowUnknownFields and mirrors this struct by hand, so a renamed or
// dropped tag is silent here and fails closed on every labels-declaring
// workflow there (the #371-class wire-mirror trap).
func TestStartRun_W2_IssueLabels_Serialize(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startResp = Run{ID: uuid.New(), State: "pending"}
	c := New(srv.URL, "")

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "github_issue",
		IssueContext: &IssueContext{
			Title: "t", Body: "b", URL: "u", Number: 9,
			Labels: []string{"dependencies", "area:backend"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fb.gotStartBody), `"labels":["dependencies","area:backend"]`) {
		t.Errorf("body missing issue_context.labels: %s", fb.gotStartBody)
	}

	// An unlabelled issue omits the key, keeping a legacy payload identical.
	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "github_issue",
		IssueContext: &IssueContext{Title: "t", Body: "b", URL: "u", Number: 9},
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fb.gotStartBody), "labels") {
		t.Errorf("labels present for an unlabelled issue: %s", fb.gotStartBody)
	}
}

// TestStartRun_W2_AppliesToOverride_Serializes asserts the escape hatch
// reaches the wire, and is omitted when unset. An override the client drops
// leaves `run start --applies-to-override` silently inert — the operator
// believes they passed the escape hatch and the run is refused anyway.
func TestStartRun_W2_AppliesToOverride_Serializes(t *testing.T) {
	fb, srv := newFakeBackend(t)
	fb.startResp = Run{ID: uuid.New(), State: "pending"}
	c := New(srv.URL, "")

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
		AppliesToOverride: true, AppliesToOverrideReason: "one-off backport",
	}); err != nil {
		t.Fatal(err)
	}
	body := string(fb.gotStartBody)
	if !strings.Contains(body, `"applies_to_override":true`) {
		t.Errorf("body missing applies_to_override:true: %s", body)
	}
	if !strings.Contains(body, `"applies_to_override_reason":"one-off backport"`) {
		t.Errorf("body missing applies_to_override_reason: %s", body)
	}

	if _, err := c.StartRun(context.Background(), CreateRunInput{
		Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc", TriggerSource: "cli",
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fb.gotStartBody), "applies_to_override") {
		t.Errorf("applies_to_override present when unset: %s", fb.gotStartBody)
	}
}

// TestInboxConfirmationHeader uses a willing endpoint for both marks. Check
// the actual request even when the server would accept the wrong header.
func TestInboxConfirmationHeader(t *testing.T) {
	f := loadInboxFixture(t)
	h := f.Header
	for _, verb := range []string{"answer", "dismiss"} {
		t.Run(verb, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				values, present := r.Header[h.Name]
				if n == 1 {
					if len(values) != 1 || values[0] != h.Value {
						t.Errorf("prompt: %s = %q, want [%s]", h.Name, values, h.Value)
					}
				} else if present {
					t.Errorf("call %d (%s): unexpected %s = %q", n, r.Method, h.Name, values)
				}
				if n == 2 {
					if r.Method != "GET" {
						t.Errorf("ordinary call: got %s", r.Method)
					}
				} else {
					key := "key"
					if verb == "dismiss" {
						key = "dismiss"
					}
					body, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || string(body) != f.Bodies[key] {
						t.Errorf("want only reply fields, got %s %q (%v)", r.Method, body, err)
					}
				}
				_, _ = w.Write(f.Responses[verb+"ed"])
			}))
			defer srv.Close()
			c := New(srv.URL, "dummy")
			if _, err := inboxReply(t, c, verb, true); err != nil {
				t.Fatal(err)
			}
			if _, err := c.GetRun(t.Context(), uuid.Nil); err != nil {
				t.Fatal(err)
			}
			if _, err := inboxReply(t, c, verb, false); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 3 {
				t.Fatalf("got %d calls, want 3", calls.Load())
			}
		})
	}
}
