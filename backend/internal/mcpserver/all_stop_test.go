package mcpserver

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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The server-shaped bodies below use the LITERAL wire field names the
// backend's allStopBlock / hostDispatchResponse / runResponse / campaign
// status body and docs/api/v0.openapi.yaml fix (ADR-151 D5, #5710; operator
// ruling V6a). A renamed json tag on either side decodes to zero and fails
// these tests.
const (
	allStopTestStopID = "6f0c2b1a-6c3e-4a51-9d0e-0b5f1f2c7a11"
	// allStopTestBlock is the backend's all_stop block as a caller that may
	// read the prose sees it. RSN-7f3c / OWN-91ab are unique markers.
	allStopTestBlock            = `{"repo":"acme/widgets","stops":[{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expires_at":"2026-12-03T10:00:00Z","expired":false,"reason":"RSN-7f3c","owner_subject":"OWN-91ab","owner_kind":"human"}],"release_by":{"rule":"the human who engaged the stop","verb":"fishhawk_all_stop action=release","owner_subjects":["OWN-91ab"]},"next_step":"fishhawk_all_stop"}`
	allStopTestDispatchedBody   = `{"transitioned":false,"stage_state":"dispatched","all_stop":` + allStopTestBlock + `}`
	allStopTestUnavailableBody  = `{"transitioned":false,"stage_state":"dispatched","all_stop_unavailable":true}`
	allStopTestPlainNoopBody    = `{"transitioned":false,"stage_state":"dispatched"}`
	allStopTestTransitionedBody = `{"transitioned":true,"stage_state":"dispatched","all_stop":` + allStopTestBlock + `}`
)

// allStopFakeBackend serves the three /v0/all-stop routes, recording every
// request (method, path and body), and answers each route with a canned
// status and body.
type allStopFakeBackend struct {
	mu       sync.Mutex
	requests []allStopRecordedRequest
	status   int
	body     string
}

type allStopRecordedRequest struct {
	method, path, query string
	body                map[string]any
}

func newAllStopFakeBackend(t *testing.T, status int, body string) (*allStopFakeBackend, *runResolver) {
	t.Helper()
	f := &allStopFakeBackend{status: status, body: body}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &b)
		}
		f.mu.Lock()
		f.requests = append(f.requests, allStopRecordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: b})
		status, body := f.status, f.body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return f, newResolver(srv, nil)
}

func (f *allStopFakeBackend) recorded() []allStopRecordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]allStopRecordedRequest(nil), f.requests...)
}

// TestAllStopTool_ValidationBeforeHTTP: every malformed input is refused
// before any request reaches the backend. Deleting a validation lets the
// fake backend record a request (RED).
func TestAllStopTool_ValidationBeforeHTTP(t *testing.T) {
	stop := uuid.NewString()
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	long := strings.Repeat("x", allStopTextMax+1)
	cases := []struct {
		name string
		in   AllStopInput
		want string
	}{
		{"missing action", AllStopInput{Repo: "acme/widgets"}, "action is required"},
		{"bad action", AllStopInput{Action: "freeze", Repo: "acme/widgets"}, "is not valid"},
		{"missing repo", AllStopInput{Action: "status"}, "owner/name"},
		{"repo without owner", AllStopInput{Action: "status", Repo: "widgets"}, "owner/name"},
		{"repo with a dot-dot nested segment", AllStopInput{Action: "status", Repo: "a/b/.."}, "owner/name or group/sub/project"},
		{"repo with an empty nested segment", AllStopInput{Action: "status", Repo: "a//b"}, "owner/name or group/sub/project"},
		{"status with reason", AllStopInput{Action: "status", Repo: "acme/widgets", Reason: "r"}, "takes only repo"},
		{"engage missing reason", AllStopInput{Action: "engage", Repo: "acme/widgets"}, "reason is required"},
		{"engage blank reason", AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "   "}, "reason is required"},
		{"engage long reason", AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: long}, "at most 1000"},
		{"engage bad expiry", AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r", ExpiresAt: "tomorrow"}, "RFC 3339"},
		{"engage past expiry", AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r", ExpiresAt: past}, "not in the future"},
		{"engage with stop_id", AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r", StopID: stop}, "drop stop_id"},
		{"release missing stop_id", AllStopInput{Action: "release", Repo: "acme/widgets", Acknowledgment: "ok"}, "stop_id"},
		{"release bad stop_id", AllStopInput{Action: "release", Repo: "acme/widgets", StopID: "nope", Acknowledgment: "ok"}, "not a valid UUID"},
		{"release missing acknowledgment", AllStopInput{Action: "release", Repo: "acme/widgets", StopID: stop}, "acknowledgment is required"},
		{"release long acknowledgment", AllStopInput{Action: "release", Repo: "acme/widgets", StopID: stop, Acknowledgment: long}, "at most 1000"},
		{"release with expiry", AllStopInput{Action: "release", Repo: "acme/widgets", StopID: stop, Acknowledgment: "ok", ExpiresAt: future}, "drop reason and expires_at"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, r := newAllStopFakeBackend(t, http.StatusOK, `{}`)
			_, _, err := r.allStop(context.Background(), nil, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want a validation error containing %q", err, tc.want)
			}
			if got := f.recorded(); len(got) != 0 {
				t.Fatalf("backend received %d request(s) %+v; validation must refuse before any HTTP", len(got), got)
			}
		})
	}
}

// TestAllStopTool_EngageWire: engage POSTs exactly {repo, reason,
// expires_at} to /v0/all-stop/engage and decodes the server-shaped 200.
func TestAllStopTool_EngageWire(t *testing.T) {
	body := `{"repo":"acme/widgets","stop":{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expired":false,"reason":"RSN-7f3c","owner_subject":"OWN-91ab","owner_kind":"human"},"stops":[{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expired":false}],"frozen":true,"audit_sequence":42}`
	f, r := newAllStopFakeBackend(t, http.StatusOK, body)
	exp := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	_, out, err := r.allStop(context.Background(), nil, AllStopInput{
		Action: "engage", Repo: "acme/widgets", Reason: "  RSN-7f3c  ", ExpiresAt: exp.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("allStop engage: %v", err)
	}
	reqs := f.recorded()
	if len(reqs) != 1 || reqs[0].method != http.MethodPost || reqs[0].path != "/v0/all-stop/engage" {
		t.Fatalf("requests = %+v, want one POST /v0/all-stop/engage", reqs)
	}
	b := reqs[0].body
	if len(b) != 3 || b["repo"] != "acme/widgets" || b["reason"] != "RSN-7f3c" || b["expires_at"] != exp.Format(time.RFC3339) {
		t.Fatalf("body = %v, want exactly {repo, reason (trimmed), expires_at}", b)
	}
	if out.Stop == nil || out.Stop.StopID != allStopTestStopID || out.Stop.Reason != "RSN-7f3c" || out.Stop.OwnerSubject != "OWN-91ab" {
		t.Fatalf("stop = %+v, want the decoded engage stop", out.Stop)
	}
	if !out.Frozen || out.AuditSequence != 42 || len(out.RemainingStops) != 1 || out.RemainingStops[0].StopID != allStopTestStopID {
		t.Fatalf("out = %+v, want frozen, audit_sequence 42 and one remaining stop", out)
	}
	if strings.Contains(out.NextStep, "RSN-7f3c") || !strings.Contains(out.NextStep, allStopTestStopID) {
		t.Fatalf("next_step = %q, want the stop id and never the reason", out.NextStep)
	}
}

// TestAllStopTool_ReleaseWire: release POSTs exactly {repo, stop_id,
// acknowledgment} and decodes every release field of the server-shaped 200.
func TestAllStopTool_ReleaseWire(t *testing.T) {
	body := `{"repo":"acme/widgets","stop":{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expired":false},"stops":[],"frozen":false,"audit_sequence":43,"stop_reason":"RSN-7f3c","acknowledgment":"ACK-55d1","release_basis":"strictest_gate_predicate","identity_verified":false,"cross_partition":true,"notice_to":"OWN-91ab","queue_resume_started":true}`
	f, r := newAllStopFakeBackend(t, http.StatusOK, body)
	_, out, err := r.allStop(context.Background(), nil, AllStopInput{
		Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "ACK-55d1",
	})
	if err != nil {
		t.Fatalf("allStop release: %v", err)
	}
	reqs := f.recorded()
	if len(reqs) != 1 || reqs[0].method != http.MethodPost || reqs[0].path != "/v0/all-stop/release" {
		t.Fatalf("requests = %+v, want one POST /v0/all-stop/release", reqs)
	}
	b := reqs[0].body
	if len(b) != 3 || b["repo"] != "acme/widgets" || b["stop_id"] != allStopTestStopID || b["acknowledgment"] != "ACK-55d1" {
		t.Fatalf("body = %v, want exactly {repo, stop_id, acknowledgment}", b)
	}
	if out.StopReason != "RSN-7f3c" || out.Acknowledgment != "ACK-55d1" || out.ReleaseBasis != "strictest_gate_predicate" || out.NoticeTo != "OWN-91ab" {
		t.Fatalf("out = %+v, want the decoded release fields", out)
	}
	if out.IdentityVerified == nil || *out.IdentityVerified || out.CrossPartition == nil || !*out.CrossPartition ||
		out.QueueResumeStarted == nil || !*out.QueueResumeStarted || out.Frozen || out.AuditSequence != 43 {
		t.Fatalf("out = %+v, want identity_verified false, cross_partition true, queue_resume_started true, not frozen", out)
	}
	checkDispatchText(t, out.NextStep, "fishhawk_get_run_status", "already dispatched", "only for a fresh eligible local park", "no competing work")
	for _, marker := range []string{"RSN-7f3c", "ACK-55d1"} {
		if strings.Contains(out.NextStep, marker) {
			t.Fatalf("next_step %q carries free text %q", out.NextStep, marker)
		}
	}
	if !strings.Contains(out.NextStep, "identity_verified false") || !strings.Contains(out.NextStep, "do NOT retry") {
		t.Fatalf("next_step = %q, want the unverified note and the no-retry warning", out.NextStep)
	}
}

// TestAllStopTool_StatusWire: status GETs /v0/all-stop?repo= and decodes the
// visible stops with their binds tags and the notices.
func TestAllStopTool_StatusWire(t *testing.T) {
	body := `{"repo":"acme/widgets","frozen":true,"stops":[{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expired":true,"binds_account":false,"binds_untenanted":true}],"notices":[{"stop_id":"` + uuid.NewString() + `","released_at":"2026-12-01T11:00:00Z","releaser_subject":"REL-1","release_basis":"captain","identity_verified":true,"cross_partition":false,"stop_reason":"RSN-old","acknowledgment":"ACK-old"}]}`
	f, r := newAllStopFakeBackend(t, http.StatusOK, body)
	_, out, err := r.allStop(context.Background(), nil, AllStopInput{Action: "status", Repo: "acme/widgets"})
	if err != nil {
		t.Fatalf("allStop status: %v", err)
	}
	reqs := f.recorded()
	if len(reqs) != 1 || reqs[0].method != http.MethodGet || reqs[0].path != "/v0/all-stop" || reqs[0].query != "repo=acme%2Fwidgets" {
		t.Fatalf("requests = %+v, want one GET /v0/all-stop?repo=acme%%2Fwidgets", reqs)
	}
	if !out.Frozen || len(out.Stops) != 1 || out.Stops[0].StopID != allStopTestStopID || !out.Stops[0].Expired ||
		out.Stops[0].BindsAccount || !out.Stops[0].BindsUntenanted {
		t.Fatalf("stops = %+v, want the decoded visible stop with its binds tags", out.Stops)
	}
	if len(out.Notices) != 1 || out.Notices[0].ReleaseBasis != "captain" || out.Notices[0].Acknowledgment != "ACK-old" || out.Notices[0].ReleaserSubject != "REL-1" {
		t.Fatalf("notices = %+v, want the decoded notice", out.Notices)
	}
	if !strings.Contains(out.NextStep, allStopTestStopID) {
		t.Fatalf("next_step = %q, want the stop id", out.NextStep)
	}
}

// TestAllStopTool_RefusalCodesPassThrough: each backend refusal reaches the
// caller as the *apiError with its code, plus the remedy hint.
func TestAllStopTool_RefusalCodesPassThrough(t *testing.T) {
	cases := []struct {
		code   string
		status int
		in     AllStopInput
		hint   string
	}{
		{"watch_grant_not_held", http.StatusForbidden, AllStopInput{Action: "status", Repo: "acme/widgets"}, "all_stop grant"},
		{"watch_repository_mismatch", http.StatusForbidden, AllStopInput{Action: "status", Repo: "acme/widgets"}, "exact repository bound"},
		{"run_token_forbidden", http.StatusForbidden, AllStopInput{Action: "status", Repo: "acme/widgets"}, "run-bound"},
		{"all_stop_agent_forbidden", http.StatusForbidden, AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r"}, "human credential"},
		{"account_unresolved", http.StatusForbidden, AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r"}, "sign in again"},
		{"all_stop_release_forbidden", http.StatusForbidden, AllStopInput{Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "a"}, "captain-tier"},
		{"all_stop_not_found", http.StatusNotFound, AllStopInput{Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "a"}, "action status"},
		{"all_stop_already_released", http.StatusConflict, AllStopInput{Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "a"}, "already released"},
		{"repository_all_stop_unavailable", http.StatusServiceUnavailable, AllStopInput{Action: "engage", Repo: "acme/widgets", Reason: "r"}, "do not assume that the repository is stopped"},
		{"repository_all_stop_unavailable", http.StatusServiceUnavailable, AllStopInput{Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "a"}, "do not assume that the stop is released"},
		{"repository_all_stop_unavailable", http.StatusServiceUnavailable, AllStopInput{Action: "status", Repo: "acme/widgets"}, "unknown whether the repository is stopped"},
	}
	for _, tc := range cases {
		t.Run(tc.code+"/"+tc.in.Action, func(t *testing.T) {
			f, r := newAllStopFakeBackend(t, tc.status, `{"error":{"code":"`+tc.code+`","message":"refused"}}`)
			_, _, err := r.allStop(context.Background(), nil, tc.in)
			var ae *apiError
			if !errors.As(err, &ae) || ae.Code != tc.code || ae.StatusCode != tc.status {
				t.Fatalf("err = %v, want *apiError %d %s", err, tc.status, tc.code)
			}
			if !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("err = %v, want the remedy hint containing %q", err, tc.hint)
			}
			if tc.in.Action == "status" {
				if got := f.recorded(); len(got) != 1 || got[0].method != "GET" || got[0].path != "/v0/all-stop" || got[0].query != "repo=acme%2Fwidgets" {
					t.Fatalf("unexpected status read: %+v", got)
				}
			}
			if tc.code == allStopUnavailableRefusalCode && tc.in.Action != "status" {
				want := []string{"may already be in force", "Read the status"}
				if tc.in.Action == "engage" {
					want = append(want, "Engaging again is safe", "second stop", "Each needs its own release")
				} else {
					want = append(want, "one stop_id never releases another stop")
				}
				for _, phrase := range want {
					if !strings.Contains(err.Error(), phrase) {
						t.Errorf("missing %q in %v", phrase, err)
					}
				}
			}
			if tc.code == allStopUnavailableRefusalCode && strings.Contains(err.Error(), "nothing was recorded") {
				t.Fatalf("err = %v claims that nothing was recorded; the outcome is unknown", err)
			}
		})
	}
}

// TestAllStopTool_ReleaseNeverTouchesPauseFile is a negative pin: the all
// stop and the host dispatcher's pause file are independent controls, so a
// release leaves a paused dispatcher paused.
func TestAllStopTool_ReleaseNeverTouchesPauseFile(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "hd")
	if err := SetHostDispatcherPaused(stateDir, true); err != nil {
		t.Fatalf("SetHostDispatcherPaused: %v", err)
	}
	body := `{"repo":"acme/widgets","stop":{"stop_id":"` + allStopTestStopID + `","engaged_at":"2026-12-01T10:00:00Z","expired":false},"stops":[],"frozen":false,"audit_sequence":1,"release_basis":"owner","identity_verified":true,"cross_partition":false,"queue_resume_started":true}`
	_, r := newAllStopFakeBackend(t, http.StatusOK, body)
	r.getenv = envFuncFromMap(map[string]string{hostDispatchStateDirEnv: stateDir})
	if _, _, err := r.allStop(context.Background(), nil, AllStopInput{
		Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "ack",
	}); err != nil {
		t.Fatalf("allStop release: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stateDir, hostDispatchPauseFile)); err != nil {
		t.Fatalf("pause file after a release: %v; the all stop must never touch the dispatcher pause file", err)
	}
}

// TestHostDispatchStage_TransitionedFalseWithAllStopIsError: the client
// turns the marker's idempotent arm carrying all_stop (or
// all_stop_unavailable) into the refusal every spawner fails closed on.
// Deleting the conversion returns a nil error (RED).
func TestHostDispatchStage_TransitionedFalseWithAllStopIsError(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantCode   string
		wantStatus int
	}{
		{"all_stop block", allStopTestDispatchedBody, allStopRefusalCode, http.StatusConflict},
		{"all_stop_unavailable", allStopTestUnavailableBody, allStopUnavailableRefusalCode, http.StatusServiceUnavailable},
		{"neither", allStopTestPlainNoopBody, "", 0},
		{"transitioned with a block", allStopTestTransitionedBody, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := newAPIClient(config{backendURL: srv.URL, apiToken: "tok"})
			res, err := c.HostDispatchStageWithNonce(context.Background(), uuid.New(), uuid.New(), "")
			if tc.wantCode == "" {
				if err != nil || res == nil {
					t.Fatalf("res, err = %+v, %v; want the plain result, as before #5710", res, err)
				}
				return
			}
			var ae *apiError
			if !errors.As(err, &ae) || ae.Code != tc.wantCode || ae.StatusCode != tc.wantStatus {
				t.Fatalf("err = %v, want *apiError %d %s", err, tc.wantStatus, tc.wantCode)
			}
			if res != nil {
				t.Fatalf("res = %+v, want nil alongside the refusal", res)
			}
			if tc.wantCode == allStopRefusalCode {
				stops, _ := ae.Details["stops"].([]any)
				first, _ := func() (map[string]any, bool) {
					if len(stops) == 0 {
						return nil, false
					}
					m, ok := stops[0].(map[string]any)
					return m, ok
				}()
				if first["stop_id"] != allStopTestStopID || ae.Details["next_step"] != "fishhawk_all_stop" || ae.Details["repo"] != "acme/widgets" {
					t.Fatalf("details = %v, want the 409's shape {repo, stops[].stop_id, release_by, next_step}", ae.Details)
				}
				if _, ok := ae.Details["release_by"].(map[string]any); !ok {
					t.Fatalf("details = %v, want release_by", ae.Details)
				}
			}
		})
	}
}

// TestRunMirror_AllStopFromServerJSON: the Run mirror decodes the backend's
// run.all_stop / run.all_stop_unavailable literal field names.
func TestRunMirror_AllStopFromServerJSON(t *testing.T) {
	var run Run
	if err := json.Unmarshal([]byte(`{"id":"`+uuid.NewString()+`","repo":"acme/widgets","state":"running","all_stop":`+allStopTestBlock+`}`), &run); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if run.AllStop == nil || len(run.AllStop.Stops) != 1 || run.AllStop.Stops[0].StopID != allStopTestStopID ||
		run.AllStop.Stops[0].Reason != "RSN-7f3c" || run.AllStop.Stops[0].OwnerKind != "human" ||
		run.AllStop.Stops[0].ExpiresAt == nil || run.AllStop.ReleaseBy.Rule == "" || run.AllStop.ReleaseBy.Verb == "" ||
		len(run.AllStop.ReleaseBy.OwnerSubjects) != 1 || run.AllStop.NextStep != "fishhawk_all_stop" || run.AllStop.Repo != "acme/widgets" {
		t.Fatalf("run.all_stop = %+v, want every field decoded", run.AllStop)
	}
	var unavailable Run
	if err := json.Unmarshal([]byte(`{"id":"`+uuid.NewString()+`","all_stop_unavailable":true}`), &unavailable); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !unavailable.AllStopUnavailable || unavailable.AllStop != nil {
		t.Fatalf("run = %+v, want all_stop_unavailable true and no block", unavailable)
	}
}

// TestGetCampaignStatus_AllStopFromServerJSON: fishhawk_get_campaign_status
// passes the server-shaped all_stop block and all_stop_unavailable flag
// through. Deleting the copy into GetCampaignStatusOutput leaves them zero
// (RED).
func TestGetCampaignStatus_AllStopFromServerJSON(t *testing.T) {
	id := uuid.New()
	base := `{"campaign":{"id":"` + id.String() + `","repo":"acme/widgets","epic_ref":"#1","state":"running","pause_policy":"pause_campaign"},"items":[],"rollup":{"eligible":[],"blocked":[],"running":[],"done":[],"failed":[],"cancelled":[],"paused":[]},"next_action":{"action":"wait"}`
	for _, tc := range []struct {
		name string
		tail string
	}{
		{"block", `,"all_stop":` + allStopTestBlock + `}`},
		{"unavailable", `,"all_stop_unavailable":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v0/campaigns/"+id.String()+"/status" {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no"}}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(base + tc.tail))
			}))
			defer srv.Close()
			r := newResolver(srv, nil)
			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus: %v", err)
			}
			if tc.name == "block" {
				if out.AllStop == nil || len(out.AllStop.Stops) != 1 || out.AllStop.Stops[0].StopID != allStopTestStopID || out.AllStopUnavailable {
					t.Fatalf("all_stop = %+v (unavailable %v), want the decoded block", out.AllStop, out.AllStopUnavailable)
				}
				return
			}
			if !out.AllStopUnavailable || out.AllStop != nil {
				t.Fatalf("all_stop = %+v (unavailable %v), want all_stop_unavailable true", out.AllStop, out.AllStopUnavailable)
			}
		})
	}
}

// Both manual verbs select a park. The stop on a competing admission
// must win over the generic no-transition refusal.
func TestDispatchStage_DeadRunnerRedispatchRefusedUnderAllStop(t *testing.T) {
	for code, body := range map[string]string{allStopRefusalCode: allStopTestDispatchedBody, allStopUnavailableRefusalCode: allStopTestUnavailableBody} {
		t.Run(code, func(t *testing.T) {
			f, r := newSlotDispatchFake(t, http.StatusOK, body)
			spawns := countingSpawn(t, nil)
			_, _, err := r.dispatchStage(context.Background(), nil, f.input())
			var ae *apiError
			if !errors.As(err, &ae) || ae.Code != code {
				t.Errorf("err = %v, want %s", err, code)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.markers != 1 || len(f.reaps) != 0 {
				t.Errorf("markers=%d reaps=%v", f.markers, f.reaps)
			}
			if *spawns != 0 {
				t.Fatalf("spawn seam called %d time(s) under a repository all stop; want 0", *spawns)
			}
		})
	}
}

func TestRunStage_DeadRunnerRedispatchRefusedUnderAllStop(t *testing.T) {
	for code, body := range map[string]string{allStopRefusalCode: allStopTestDispatchedBody, allStopUnavailableRefusalCode: allStopTestUnavailableBody} {
		t.Run(code, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			sentinel := filepath.Join(t.TempDir(), "spawned")
			withFakeRunner(t, `touch "`+sentinel+`"`)
			runID, stageID := uuid.New(), uuid.New()
			seedStageOfType(fb, runID, stageID, "implement", "pending")
			fb.mu.Lock()
			fb.hostDispatchOKBody = body
			fb.mu.Unlock()

			_, _, err := r.runStage(context.Background(), nil, RunStageInput{
				RunID: runID.String(), Workflow: "feature_change", Stage: "implement",
				GitHubRepo: "x/y", PushAndOpenPR: boolPtr(false),
			})
			var ae *apiError
			if !errors.As(err, &ae) || ae.Code != code {
				t.Errorf("err = %v, want %s", err, code)
			}
			if _, serr := os.Stat(sentinel); serr == nil {
				t.Fatal("the stub runner ran under a repository all stop; want no spawn")
			}
			fb.mu.Lock()
			n := fb.hostDispatchCalledByID[stageID]
			fb.mu.Unlock()
			if n != 1 {
				t.Fatalf("marker called %d times, want 1", n)
			}
		})
	}
}

// TestAllStopNextStep_NeverCarriesFreeText: the pure next_step builder never
// embeds the reason or acknowledgment, on any action.
func TestAllStopNextStep_NeverCarriesFreeText(t *testing.T) {
	f := false
	stop := &AllStopStop{StopID: allStopTestStopID, Reason: "RSN-7f3c", OwnerSubject: "OWN-91ab"}
	outs := []AllStopOutput{
		{Action: "engage", Repo: "acme/widgets", Stop: stop, Frozen: true},
		{Action: "release", Repo: "acme/widgets", Stop: stop, StopReason: "RSN-7f3c", Acknowledgment: "ACK-55d1", IdentityVerified: &f, QueueResumeStarted: &f},
		{Action: "release", Repo: "acme/widgets", Stop: stop, StopReason: "RSN-7f3c", Frozen: true, RemainingStops: []AllStopStop{*stop}},
		{Action: "status", Repo: "acme/widgets", Frozen: true, Stops: []allStopVisibleStop{{AllStopStop: *stop}}},
		{Action: "status", Repo: "acme/widgets"},
	}
	for _, o := range outs {
		ns := allStopNextStep(o)
		if ns == "" {
			t.Fatalf("empty next_step for %+v", o)
		}
		for _, marker := range []string{"RSN-7f3c", "ACK-55d1", "OWN-91ab"} {
			if strings.Contains(ns, marker) {
				t.Fatalf("next_step %q carries free text %q", ns, marker)
			}
		}
	}
}

// The three server-authored release_by rules (backend
// server/repository_all_stop.go allStopReleaseRule, allStopReleaseRuleWatch,
// allStopReleaseRuleOwnerWithheld), copied verbatim: the MCP relays whichever
// the backend sends, unchanged.
const (
	allStopTestRuleHuman = "the human who engaged the stop, from the stop's own partition; " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
	allStopTestRuleWatch = allStopTestRuleHuman + "; for a stop the officer of the watch engaged: " +
		"the watch seat whose current grant generation engaged it, from the stop's own partition, " +
		"in place of the human who engaged it, but only if there is no applicable active charter lease"
	allStopTestRuleOwnerWithheld = "the owner who engaged the stop, from the stop's own partition " +
		"(a human, or, if there is no applicable active charter lease, " +
		"the watch seat whose current grant generation engaged it); " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
)

// TestAllStopTool_StatusRelaysReleaseBy (#6185): the status result carries
// release_by exactly as the backend sent it, for each of the three rules:
// the rule text, the verb and owner_subjects in the backend's order (a
// reversed order stays reversed; a withheld render names only the visible
// owner). An unfrozen body carries no release_by and the result has none.
// Counterfactual: dropping the out.ReleaseBy relay turns every frozen case
// RED.
func TestAllStopTool_StatusRelaysReleaseBy(t *testing.T) {
	stopA, stopB := uuid.NewString(), uuid.NewString()
	stops := `[{"stop_id":"` + stopA + `","engaged_at":"2026-12-01T10:00:00Z","expired":false,"binds_account":true,"binds_untenanted":true},` +
		`{"stop_id":"` + stopB + `","engaged_at":"2026-12-01T11:00:00Z","expired":false,"binds_account":false,"binds_untenanted":true}]`
	for _, tc := range []struct {
		name   string
		rule   string
		owners []string
	}{
		{"human rule", allStopTestRuleHuman, []string{"github:alice"}},
		{"watch rule, human then watch", allStopTestRuleWatch, []string{"github:alice", "watch/acme/widgets"}},
		{"watch rule, watch then human", allStopTestRuleWatch, []string{"watch/acme/widgets", "github:alice"}},
		{"owner withheld, only the visible human", allStopTestRuleOwnerWithheld, []string{"github:alice"}},
		{"owner withheld, no visible owner", allStopTestRuleOwnerWithheld, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The backend's allStopReleaseBy field order: rule, verb,
			// owner_subjects (omitempty).
			const verb = "fishhawk_all_stop action=release (POST /v0/all-stop/release) with the stop_id and an acknowledgment of its reason"
			rbJSON, _ := json.Marshal(struct {
				Rule          string   `json:"rule"`
				Verb          string   `json:"verb"`
				OwnerSubjects []string `json:"owner_subjects,omitempty"`
			}{tc.rule, verb, tc.owners})
			body := `{"repo":"acme/widgets","frozen":true,"stops":` + stops + `,"release_by":` + string(rbJSON) + `,"notices":[]}`
			_, r := newAllStopFakeBackend(t, http.StatusOK, body)
			_, out, err := r.allStop(context.Background(), nil, AllStopInput{Action: "status", Repo: "acme/widgets"})
			if err != nil {
				t.Fatalf("allStop status: %v", err)
			}
			if out.ReleaseBy == nil {
				t.Fatalf("release_by = nil, want the backend's %s", rbJSON)
			}
			if out.ReleaseBy.Rule != tc.rule || out.ReleaseBy.Verb != verb || !slicesEqualStrings(out.ReleaseBy.OwnerSubjects, tc.owners) {
				t.Fatalf("release_by = %+v, want exactly %s", out.ReleaseBy, rbJSON)
			}
			got, _ := json.Marshal(out.ReleaseBy)
			if string(got) != string(rbJSON) {
				t.Fatalf("release_by re-encodes as %s, want the backend's bytes %s", got, rbJSON)
			}
		})
	}
	t.Run("not frozen", func(t *testing.T) {
		_, r := newAllStopFakeBackend(t, http.StatusOK, `{"repo":"acme/widgets","frozen":false,"stops":[],"notices":[]}`)
		_, out, err := r.allStop(context.Background(), nil, AllStopInput{Action: "status", Repo: "acme/widgets"})
		if err != nil {
			t.Fatalf("allStop status: %v", err)
		}
		if out.ReleaseBy != nil {
			t.Fatalf("release_by = %+v on an unfrozen read, want absent", out.ReleaseBy)
		}
		if b, _ := json.Marshal(out); strings.Contains(string(b), "release_by") {
			t.Fatalf("output %s carries release_by on an unfrozen read", b)
		}
	})
}

// slicesEqualStrings is slices.Equal treating nil and empty alike.
func slicesEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAllStopNextStep_NamesReleaseRule (#6185): a frozen status next_step
// names release_by.rule (server-authored, naming no subject) and never an
// owner subject; without release_by (an older backend) it keeps the human
// rule. Counterfactual: dropping the release_by branch turns the watch and
// withheld cases RED.
func TestAllStopNextStep_NamesReleaseRule(t *testing.T) {
	stop := allStopVisibleStop{AllStopStop: AllStopStop{StopID: allStopTestStopID}}
	for _, rule := range []string{allStopTestRuleHuman, allStopTestRuleWatch, allStopTestRuleOwnerWithheld} {
		ns := allStopNextStep(AllStopOutput{
			Action: "status", Repo: "acme/widgets", Frozen: true, Stops: []allStopVisibleStop{stop},
			ReleaseBy: &AllStopReleaseBy{Rule: rule, Verb: "v", OwnerSubjects: []string{"OWN-91ab"}},
		})
		if !strings.Contains(ns, "release_by.rule: "+rule) {
			t.Errorf("next_step = %q, want it to name release_by.rule %q", ns, rule)
		}
		if strings.Contains(ns, "OWN-91ab") {
			t.Errorf("next_step = %q carries an owner subject", ns)
		}
	}
	legacy := allStopNextStep(AllStopOutput{Action: "status", Repo: "acme/widgets", Frozen: true, Stops: []allStopVisibleStop{stop}})
	if !strings.Contains(legacy, "the human who engaged it, or a captain-tier human") || strings.Contains(legacy, "release_by.rule") {
		t.Errorf("next_step without release_by = %q, want the human rule", legacy)
	}
}

// TestAllStopRepoValid_MirrorsBackend (#6185, approval conditions 7 and 14):
// allStopRepoValid answers the backend's per-input-shape table
// (server/repository_all_stop_verbs.go allStopValidRepo): a TWO-segment input
// is decided by the owner/name rule, so `group/..` stays admitted; every
// other input by the watch-seat grammar, so group/sub/project is admitted and
// `a/b/..`, `a//b`, `a/./b` are refused. The production code mirrors the
// grammar locally (no watchseat import); this test pins
// allStopNestedRepoValid to watchseat.ValidateRepository over a corpus, so a
// grammar change on either side fails here. Counterfactuals: replacing the
// nested rule with a segment count (`strings.Count(repo, "/") >= 2`) admits
// `a/b/..` (RED); dropping the '..' segment check from the mirror diverges
// from watchseat (RED).
func TestAllStopRepoValid_MirrorsBackend(t *testing.T) {
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"acme/widgets", true},
		{"group/sub/project", true},
		{"group/sub/deeper/project", true},
		{"Group.1/sub_2/pro-ject", true},
		{"group/..", true}, // two segments: the owner/name rule decides, as today
		{"group/.", true},
		{"../x", true},
		{"a/b/..", false},
		{"a/../b", false},
		{"a//b", false},
		{"a/./b", false},
		{"a/b/", false},
		{"/a/b", false},
		{"a/b c/d", false},
		{"a/b/c d", false},
		{"widgets", false},
		{"", false},
		{"/", false},
		{"a/", false},
		{"/b", false},
		{"ac me/widgets", false}, // stricter than the backend's exact-text rule: never wider
		{"a/" + strings.Repeat("b", 254) + "/c", false},
	} {
		if got := allStopRepoValid(tc.repo); got != tc.want {
			t.Errorf("allStopRepoValid(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
	corpus := []string{
		"", "a", "a/b", "a/b/c", "a/b/c/d", "a//b", "a/b/", "/a/b", "a/./b", "a/../b", "a/b/..", "a/b/.",
		"./a/b", "../a/b", "group/..", "a/.../b", "a/..b/c", "a/b./c", "a/b c/d", "a/b\tc/d", "a/b+c/d",
		"a/b%2Fc/d", "a/é/b", "A-Z/0-9/._-", "a/b/c/" + strings.Repeat("x", 249), "a/b/c/" + strings.Repeat("x", 250),
		strings.Repeat("a/", 127) + "a", strings.Repeat("a/", 128) + "a",
	}
	for _, repo := range corpus {
		if got, want := allStopNestedRepoValid(repo), watchseat.ValidateRepository(repo) == nil; got != want {
			t.Errorf("allStopNestedRepoValid(%q) = %v, watchseat.ValidateRepository admits = %v: the local mirror drifted from the backend grammar", repo, got, want)
		}
	}
	if allStopNestedRepoMaxLen != watchseat.MaxRepositoryLen {
		t.Errorf("allStopNestedRepoMaxLen = %d, want watchseat.MaxRepositoryLen %d", allStopNestedRepoMaxLen, watchseat.MaxRepositoryLen)
	}
}

// TestAllStopRefusalHint_WatchCodes (#6185): every watch all-stop refusal
// the backend serves has a remedy hint, and all_stop_release_forbidden names
// the watch owner path. Counterfactual: deleting any case returns "" (RED).
func TestAllStopRefusalHint_WatchCodes(t *testing.T) {
	for code, want := range map[string]string{
		"watch_all_stop_expiry_required":     "details.latest_expires_at",
		"watch_all_stop_expiry_too_far":      "never clamped",
		"watch_all_stop_not_owned":           "current grant generation",
		"watch_notice_audience_unverifiable": "recorded nothing",
		"watch_all_stop_bound_invalid":       "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY",
		"all_stop_release_forbidden":         "the watch seat whose current grant generation engaged it if no applicable charter lease is active",
		"validation_failed":                  "group/sub/project",
	} {
		if hint := allStopRefusalHint(code, allStopActionEngage); !strings.Contains(hint, want) {
			t.Errorf("allStopRefusalHint(%q) = %q, want it to contain %q", code, hint, want)
		}
	}
	// Use a generic response message so only the tool can supply the remedy.
	for _, tc := range []struct {
		status     int
		code, hint string
	}{
		{400, "watch_all_stop_expiry_too_far", "never clamped"},
		{403, "watch_grant_not_held", "all_stop grant"},
		{403, "watch_repository_mismatch", "exact repository bound"},
		{403, "watch_all_stop_release_charter_lease", "authorized human with captain tier"},
		{503, "charter_lease_unverifiable", "check lease status before retrying"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f, r := newAllStopFakeBackend(t, tc.status, `{"error":{"code":"`+tc.code+`","message":"refused"}}`)
			in := AllStopInput{Action: "release", Repo: "acme/widgets", StopID: allStopTestStopID, Acknowledgment: "understood"}
			if tc.status == 400 {
				in = AllStopInput{Action: "engage", Repo: in.Repo, Reason: "r", ExpiresAt: time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)}
			}
			_, _, err := r.allStop(t.Context(), nil, in)
			var ae *apiError
			if !errors.As(err, &ae) || ae.Code != tc.code || ae.StatusCode != tc.status || !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("err = %v, want %d %s with %q", err, tc.status, tc.code, tc.hint)
			}
			if got := f.recorded(); len(got) != 1 || got[0].method != "POST" || got[0].path != "/v0/all-stop/"+in.Action {
				t.Fatalf("unexpected requests: %+v", got)
			}
		})
	}
}

func TestAllStopTool_ReleaseGuidance(t *testing.T) {
	delayed := false
	out := AllStopOutput{Action: allStopActionRelease, QueueResumeStarted: &delayed}
	checkDispatchText(t, allStopNextStep(out), "one-minute periodic pump", "already dispatched", "fresh eligible local park")
	out.Frozen = true
	out.RemainingStops = []AllStopStop{{StopID: allStopTestStopID}}
	msg := allStopNextStep(out)
	checkDispatchText(t, msg, "still bind", allStopTestStopID)
	if strings.Contains(msg, "fishhawk_dispatch_stage") {
		t.Error(msg)
	}
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_all_stop")), " ")
	checkDispatchText(t, desc, "LAST binding stop", "fishhawk_get_run_status", "already dispatched", "only for a fresh eligible local park")
}

// Serve a real status read to the same human credential used by the listing.
// An untenanted watch owner's subject and reason must stay off this wire.
type allStopListingStore struct{ server.AllStopStore }

func (allStopListingStore) ReadVisible(_ context.Context, _ *uuid.UUID, repo string) (*allstop.Visible, error) {
	return &allstop.Visible{Stops: []allstop.VisibleStop{{Stop: allstop.Stop{
		Repo: repo, StopID: allStopTestStopID, EngagedAt: time.Now().UTC(),
		OwnerSubject: "watch/" + repo, OwnerSeatID: "seat", OwnerSeatGeneration: 1, Reason: "private reason",
	}, BindsAccount: true, BindsUntenanted: true}}}, nil
}

func TestAllStopTool_WatchLiveDescription(t *testing.T) {
	token := &apitoken.Token{ID: uuid.New(), AccountID: wsmAcct, Subject: "github:operator",
		Scopes: []string{"read:runs", "write:runs"}, PlainText: wsmBearer}
	cs := wsmSessionFor(t, server.New(server.Config{
		APITokenRepo: &stubMCPAPITokens{tok: token}, AllStopStore: allStopListingStore{},
	}).Handler())
	const name = "fishhawk_all_stop"
	var desc string
	for tool, err := range cs.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name == name {
			desc = strings.Join(strings.Fields(tool.Description), " ")
			break
		}
	}
	if desc == "" || strings.Contains(strings.ToLower(desc), "pending") || strings.Contains(desc, "watch_verb_unavailable") {
		t.Fatalf("missing or pending %s description: %s", name, desc)
	}
	for _, phrase := range []string{
		"status: read:runs", "engage and release: write:runs", "status, engage and release require the all_stop grant",
		"seat's own repository", "current grant generation", "future expires_at within",
		"FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY", "--watch-all-stop-max-expiry", "default 24h",
		"watch_all_stop_expiry_required", "watch_all_stop_expiry_too_far", "never clamped",
		"pages the captain on engagement", "again at expiry if still engaged", "Expiry never releases", "still blocks admission",
		"applicable active charter lease", "Without a reader the check is inactive", "watch_all_stop_release_charter_lease",
		"authorized human with captain tier", "charter_lease_unverifiable", "check lease status before retrying",
		"reason by reference", "tenanted recipient of an untenanted watch stop", "cannot read the referenced act's audit row",
		"timeout or a lost connection", "read the all-stop status first", "decide whether to repeat",
	} {
		if !strings.Contains(desc, phrase) {
			t.Errorf("%s description missing %q (check all_stop.go, MCP README and all-stop API guidance)", name, phrase)
		}
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{"action": "status", "repo": wsmRepo}})
	if err != nil || res.IsError {
		t.Fatalf("authorized status: %v %+v", err, res)
	}
	raw, err := json.Marshal(res.StructuredContent)
	var out AllStopOutput
	if err != nil || json.Unmarshal(raw, &out) != nil || !out.Frozen || len(out.Stops) != 1 ||
		out.Stops[0].StopID != allStopTestStopID || out.ReleaseBy == nil || out.ReleaseBy.Rule != allStopTestRuleOwnerWithheld ||
		len(out.ReleaseBy.OwnerSubjects) != 0 || strings.Contains(string(raw), "watch/"+wsmRepo) || strings.Contains(string(raw), "private reason") {
		t.Fatalf("expected conditional guidance without owner or reason: %s", raw)
	}
}
