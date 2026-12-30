package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
)

const (
	crTool       = "fishhawk_captain_request"
	crRepository = "team/fishhawk_group/include_app"
	crCollection = "/v0/captain-requests"
	crProbe      = "UNSAFE_PROBE"
)

type crMap = map[string]any

func crEncode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func crDecode(t *testing.T, raw string) crMap {
	t.Helper()
	var v crMap
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("decode %.300s: %v", raw, err)
	}
	return v
}

func crFixture(t *testing.T, n int, question, detail string, expanded bool) crMap {
	t.Helper()
	body := crMap{"repository": crRepository, "kind": "decision", "question": question,
		"options": []crMap{{"label": "Proceed", "recommended": true}, {"label": "Hold"}}}
	if detail != "" {
		body["detail"] = detail
	}
	input, err := captainrequest.ParseRaise([]byte(crEncode(body)))
	if err != nil {
		t.Fatal(err)
	}
	r := &captainrequest.Request{Raised: captainrequest.NewRaisedPayload(captainrequest.ID{Kind: input.Kind, Number: int64(n)}, input),
		RaisedBySubject: "operator-agent/bridge", RaisedAt: time.Unix(1730000000, 0).UTC(), State: captainrequest.StateOpen}
	return crMap{"request": crDecode(t, crEncode(captainrequest.View(r, expanded, r.RaisedAt, captainrequest.DefaultLimits())))}
}

type crDial struct {
	long               bool
	method, path       string
	query              url.Values
	auth, cookie, body string
}

type crTransport func(*http.Request) (*http.Response, error)

func (f crTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Accept every target, including invalid paths, without opening sockets.
type crRecorder struct {
	mu    sync.Mutex
	dials []crDial
	reply func(int, crDial) (int, string)
}

func (r *crRecorder) client(long bool) *http.Client {
	return &http.Client{Transport: crTransport(func(req *http.Request) (*http.Response, error) {
		d := crDial{long: long, method: req.Method, path: req.URL.EscapedPath(), query: req.URL.Query(), auth: req.Header.Get("Authorization"), cookie: req.Header.Get("Cookie")}
		if req.Body != nil {
			b, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			d.body = string(b)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.dials = append(r.dials, d)
		status, body := r.reply(len(r.dials)-1, d)
		if status == 0 {
			return nil, errors.New(crProbe)
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func (r *crRecorder) calls() []crDial {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]crDial(nil), r.dials...)
}

func (r *crRecorder) api() *apiClient {
	return &apiClient{baseURL: "https://" + crProbe + ".invalid", token: "original", http: r.client(false), httpLong: r.client(true)}
}

func (r *crRecorder) session(t *testing.T, budget int) *mcp.ClientSession {
	t.Helper()
	env := map[string]string{"GITHUB_REPOSITORY": "other/checkout"}
	if budget > 0 {
		env[mcpResponseBudgetEnvVar] = strconv.Itoa(budget)
	}
	s := buildServer(config{})
	registerCaptainRequest(s, &runResolver{api: r.api(), getenv: envFunc(env)})
	return toolSessionWithCapabilities(t, s, nil)
}

func crCall(t *testing.T, cs *mcp.ClientSession, args crMap) crMap {
	t.Helper()
	res := fixupCall(t, cs, crTool, args, false)
	visible := crDecode(t, rejectResultText(t, res))
	if !reflect.DeepEqual(visible, res.StructuredContent) {
		t.Fatalf("text and structured projections differ: %.300s", crEncode(res))
	}
	return visible
}

func crFailure(t *testing.T, cs *mcp.ClientSession, args crMap) string {
	t.Helper()
	res := fixupCall(t, cs, crTool, args, true)
	if res.StructuredContent != nil || len(res.Content) != 1 || strings.Contains(crEncode(res), crProbe) {
		t.Fatalf("unsafe error content: %.400s", crEncode(res))
	}
	return rejectResultText(t, res)
}

func crRead(action string) crMap {
	return crMap{"action": action, "repository": crRepository, "id": "D1"}
}

func TestCaptainRequestWire(t *testing.T) {
	view := crFixture(t, 1, "Release?", "", true)
	decision := crMap{"kind": "decision", "question": "Release?", "repository": crRepository,
		"options": []crMap{{"label": "yes", "recommended": true}, {"label": "no", "recommended": false}, {"label": "later"}},
		"detail":  "details\nnext", "blocks": []crMap{{"kind": "issue", "ref": "5"}},
		"retire_when": []crMap{{"predicate": "request_closed", "ref": "D3"}, {"predicate": "expires_at", "at": "2030-01-01T00:00:00Z"}},
		"topic":       "roadmap", "supersedes": "D2", "seat_label": "observer"}
	step := crMap{"kind": "action", "step": "check", "command": "echo visible", "repository": crRepository, "blocks": []any{}}
	actionView := crMap{"request": captainrequest.View(&captainrequest.Request{
		Raised: captainrequest.RaisedPayload{PayloadRef: captainrequest.PayloadRef{Repository: crRepository, Kind: "action", Number: 1}, Step: "check", Command: "echo visible"},
		State:  "open"}, true, time.Time{}, captainrequest.DefaultLimits()), "collapsed": true}
	replies := []crMap{view, actionView}
	for _, reason := range []string{"moot", "duplicate", "answered_elsewhere", "misaddressed"} {
		replies = append(replies, crMap{"request": captainrequest.View(&captainrequest.Request{
			Raised: captainrequest.RaisedPayload{PayloadRef: captainrequest.PayloadRef{Repository: crRepository, Kind: "decision", Number: 1}, Question: "Release?"},
			State:  "withdrawn", Terminal: &captainrequest.TerminalEntry{}, Withdrawn: &captainrequest.WithdrawnPayload{Reason: captainrequest.CloseReason(reason), Note: "quoted reply"}}, true, time.Time{}, captainrequest.DefaultLimits())})
	}
	rec := &crRecorder{reply: func(i int, _ crDial) (int, string) {
		if i == 0 {
			return 201, crEncode(view)
		}
		return 200, crEncode(replies[min(i, len(replies)-1)])
	}}
	cs := rec.session(t, 0)
	for i, body := range []crMap{decision, step, {"reason": "moot", "note": "quoted reply"}, {"reason": "duplicate", "note": "quoted reply"}, {"reason": "answered_elsewhere", "note": "quoted reply"}, {"reason": "misaddressed", "note": "quoted reply"}} {
		args := maps.Clone(body)
		args["action"] = "raise"
		path, q := crCollection, url.Values{}
		if i >= 2 {
			args["action"], args["id"], args["repository"] = "withdraw", "d1", "g/a+b &x=?#"
			path += "/d1/withdraw"
			q.Set("repository", "g/a+b &x=?#")
		}
		got := crCall(t, cs, args)
		if !reflect.DeepEqual(got, crDecode(t, crEncode(replies[i]))) {
			t.Errorf("response %d: %v", i, got)
		}
		calls := rec.calls()
		if len(calls) != i+1 {
			t.Fatalf("write count %d want %d", len(calls), i+1)
		}
		d := calls[i]
		if d.method != "POST" || d.path != path || d.auth != "Bearer original" || d.cookie != "" || d.long || !reflect.DeepEqual(d.query, q) || !reflect.DeepEqual(crDecode(t, d.body), crDecode(t, crEncode(body))) {
			t.Errorf("write %d: %+v", i, d)
		}
	}
}

func TestCaptainRequestAwait(t *testing.T) {
	view := crFixture(t, 1, "Release?", "", true)
	cases := []struct {
		action               string
		wait                 any
		query, state, status string
	}{
		{"read", nil, "", "open", ""},
		{"await", nil, "30", "open", "timeout"},
		{"await", 0, "0", "open", "timeout"},
		{"await", 1, "1", "answered", "terminal"},
		{"await", int64(1 << 62), "60", "done", "terminal"},
		{"await", 60, "60", "declined", "terminal"},
		{"await", 0, "0", "withdrawn", "terminal"},
		{"await", 1, "1", "dismissed", "terminal"},
		{"await", 2, "2", "retired", "terminal"},
	}
	rec := &crRecorder{reply: func(i int, _ crDial) (int, string) {
		if i >= len(cases) {
			return 503, `{"error":{"code":"service_unavailable"}}`
		}
		view["request"].(crMap)["state"] = cases[i].state
		return 200, crEncode(view)
	}}
	cs := rec.session(t, 0)
	for i, tc := range cases {
		args := crRead(tc.action)
		if tc.wait != nil {
			args["wait"] = tc.wait
		}
		out := crCall(t, cs, args)
		d := rec.calls()[i]
		want := url.Values{"repository": {crRepository}}
		if tc.query != "" {
			want.Set("wait", tc.query)
		}
		status, _ := out["await_status"].(string)
		if d.method != "GET" || d.path != crCollection+"/D1" || d.auth != "Bearer original" || d.cookie != "" || d.body != "" || !reflect.DeepEqual(d.query, want) || d.long != (tc.query != "" && tc.query != "0") || status != tc.status || out["request"].(crMap)["state"] != tc.state {
			t.Errorf("case %d: %+v status=%q want query %v status %q", i, d, status, want, tc.status)
		}
	}
	if msg := crFailure(t, cs, crRead("await")); !strings.Contains(msg, "HTTP 503") {
		t.Error(msg)
	}
	if len(rec.calls()) != len(cases)+1 {
		t.Error("unexpected retry")
	}
	api := rec.api()
	api.httpLong.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
		if req.Context().Err() == nil {
			return nil, fmt.Errorf("missing cancellation")
		}
		return nil, req.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := api.captainRequest(ctx, captainRequestCall{Action: "await", Repository: crRepository, ID: "D1"}, responseBudget{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("lost cancellation: %v", err)
	}
	t.Run("cancel held GET", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != crCollection+"/D1" || r.URL.Query().Get("wait") != "30" {
				t.Errorf("unexpected await: %s %s", r.Method, r.URL)
			}
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("held GET was not cancelled")
			}
		}))
		defer srv.Close()
		client := &apiClient{baseURL: srv.URL, http: srv.Client(), httpLong: srv.Client()}
		out, err := client.captainRequest(ctx, captainRequestCall{Action: "await", Repository: crRepository, ID: "D1"}, responseBudget{})
		if !errors.Is(err, context.Canceled) || out["await_status"] != nil || hits.Load() != 1 {
			t.Errorf("held GET: error=%v status=%v calls=%d", err, out["await_status"], hits.Load())
		}
	})
}
