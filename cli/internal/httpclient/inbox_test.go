package httpclient

import (
	"encoding/json"
	"errors"
	"fmt"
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

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

type inboxFixture struct {
	Responses map[string]json.RawMessage   `json:"responses"`
	Bodies    map[string]string            `json:"bodies"`
	Header    struct{ Name, Value string } `json:"confirmation_header"`
}

func loadInboxFixture(t *testing.T) inboxFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/captain_request_inbox.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f inboxFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

type inboxExchange struct {
	method, uri, body string
	status            int
	response          string
}

// Always serve the scripted response, including on a mismatched request.
// An omitted qualifier or filter must fail on the observed request itself.
func inboxServer(t *testing.T, exchanges ...inboxExchange) *Client {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(exchanges) {
			t.Errorf("unexpected call %d: %s %s", i+1, r.Method, r.RequestURI)
			return
		}
		want := exchanges[i]
		if r.Method != want.method || r.RequestURI != want.uri {
			t.Errorf("call %d: got %s %s, want %s %s", i+1, r.Method, r.RequestURI, want.method, want.uri)
		}
		if r.Header.Get("Authorization") != "Bearer dummy" || r.Header.Get("Accept") != "application/json" {
			t.Error("missing bearer or wrong Accept header")
		}
		if r.Method == "POST" && r.Header.Get("Content-Type") != "application/json" {
			t.Error("expected a JSON POST")
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != want.body {
			t.Errorf("call %d: body %q, want %q (%v)", i+1, body, want.body, err)
		}
		w.WriteHeader(want.status)
		_, _ = io.WriteString(w, want.response)
	}))
	t.Cleanup(func() {
		srv.Close()
		if got := int(calls.Load()); got != len(exchanges) {
			t.Errorf("got %d calls, want %d", got, len(exchanges))
		}
	})
	return New(srv.URL, "dummy")
}

func TestInboxHTTP(t *testing.T) {
	f := loadInboxFixture(t)
	const base = "/v0/captain-requests"
	const repo = "Acme/Team/App"
	const qualified = "?repository=Acme%2FTeam%2FApp"
	const escaped = base + "/D7%2F%3F%23extra"
	t.Run("list", func(t *testing.T) {
		const first = base + "?limit=200&repository=Acme%2FTeam%2FApp&state=closed"
		const next = base + "?cursor=a%2Bb%2F%3D%3F%26%23+%25&limit=200&repository=Acme%2FTeam%2FApp&state=closed"
		const damaged = `{"request": {"kind":"decision","rendered":{"text":17}}}`
		c := inboxServer(t,
			inboxExchange{"GET", base + "?limit=200", "", 200, string(f.Responses["list"])},
			inboxExchange{"GET", first, "", 200, `{"items":[` + damaged + `,null,{"kind":false}],"next_cursor":"a+b/=?&# %","escalations_truncated":true}`},
			inboxExchange{"GET", next, "", 200, `{"items":[]}`},
		)
		page, err := c.ListCaptainRequests(t.Context(), ListCaptainRequestsFilter{})
		if err != nil || len(page.Items) != 3 || page.ClosedEscalationCount != 2 || page.EscalationCompletenessNotice == "" || page.EscalationsTruncated {
			t.Fatalf("mixed page: %+v (%v)", page, err)
		}
		var ref EscalationReference
		if err := json.Unmarshal(page.Items[1], &ref); err != nil || ref.SentSequence != 42 || ref.Anchor.IssueRef != "acme/app#17" ||
			ref.SenderRole != "planner" || ref.AgeSeconds == nil || *ref.AgeSeconds != 90 {
			t.Errorf("escalation: %+v (%v)", ref, err)
		}
		filter := ListCaptainRequestsFilter{Repository: repo, State: "closed"}
		page, err = c.ListCaptainRequests(t.Context(), filter)
		if err != nil || len(page.Items) != 3 || string(page.Items[0]) != damaged || string(page.Items[1]) != "null" ||
			string(page.Items[2]) != `{"kind":false}` || !page.EscalationsTruncated {
			t.Fatalf("raw items: %+v (%v)", page, err)
		}
		filter.Cursor = page.NextCursor
		page, err = c.ListCaptainRequests(t.Context(), filter)
		if err != nil || page.NextCursor != "" || len(page.Items) != 0 {
			t.Fatalf("last page: %+v (%v)", page, err)
		}
	})
	t.Run("read", func(t *testing.T) {
		c := inboxServer(t,
			inboxExchange{"GET", escaped + qualified, "", 200, string(f.Responses["decision"])},
			inboxExchange{"GET", base + "/A3" + qualified, "", 200, `{"confirmed":null}`},
		)
		got, err := c.GetCaptainRequest(t.Context(), repo, "D7/?#extra")
		if err != nil || got.Confirmed != nil || got.Request.Reference != "acme/app D7" || got.Request.Kind != "decision" ||
			got.Request.Repository != "acme/app" || got.Request.State != "open" || !strings.Contains(got.Request.Rendered.Text, "detail:") {
			t.Fatalf("expanded decision: %+v (%v)", got, err)
		}
		if got, err := c.GetCaptainRequest(t.Context(), repo, "A3"); err != nil || got.Confirmed != nil {
			t.Errorf("null confirmation: %+v (%v)", got, err)
		}
	})
	for name, in := range map[string]AnswerCaptainRequestInput{
		"key":          {Choice: "A"},
		"key_reason":   {Choice: "B", Reason: "Review tomorrow"},
		"other":        {Choice: "other", Text: "Stage first"},
		"other_reason": {Choice: "other", Text: "Stage first", Reason: "Watch metrics"},
		"done":         {Choice: "done"},
		"done_reason":  {Choice: "done", Reason: "Tag checked"},
		"declined":     {Choice: "declined", Reason: "Missing access"},
	} {
		t.Run(name, func(t *testing.T) {
			c := inboxServer(t, inboxExchange{"POST", escaped + "/answer" + qualified, f.Bodies[name], 200, string(f.Responses["answered"])})
			got, err := c.AnswerCaptainRequest(t.Context(), repo, "D7/?#extra", in, true)
			if err != nil || got.Request.State != "answered" || got.Confirmed == nil || !*got.Confirmed || got.CredentialKind != "static" ||
				got.Flags == nil || got.Flags.AnsweredByRaiser == nil || *got.Flags.AnsweredByRaiser ||
				got.Flags.NonSessionCredential == nil || !*got.Flags.NonSessionCredential || got.Flags.NotSittingCaptain == nil || !*got.Flags.NotSittingCaptain {
				t.Errorf("answer receipt: %+v (%v)", got, err)
			}
		})
	}
	for name, in := range map[string]DismissCaptainRequestInput{
		"dismiss":              {Reason: "moot", Note: "moot"},
		"dismiss_note":         {Reason: "duplicate", Note: "Already tracked"},
		"dismiss_elsewhere":    {Reason: "answered_elsewhere", Note: "answered_elsewhere"},
		"dismiss_misaddressed": {Reason: "misaddressed", Note: "misaddressed"},
	} {
		t.Run(name, func(t *testing.T) {
			c := inboxServer(t, inboxExchange{"POST", escaped + "/dismiss" + qualified, f.Bodies[name], 200, string(f.Responses["dismissed"])})
			got, err := c.DismissCaptainRequest(t.Context(), repo, "D7/?#extra", in, false)
			if err != nil || got.Request.State != "dismissed" || got.Confirmed == nil || *got.Confirmed || got.Request.ClosedAt == nil {
				t.Errorf("dismiss receipt: %+v (%v)", got, err)
			}
		})
	}
	t.Run("errors", func(t *testing.T) {
		const failure = `{"error":{"code":"captain_request_not_found","message":"missing"}}`
		c := inboxServer(t,
			inboxExchange{"GET", base + "?limit=200", "", 404, failure},
			inboxExchange{"GET", base + "/D7" + qualified, "", 404, failure},
			inboxExchange{"POST", base + "/D7/answer" + qualified, f.Bodies["key"], 404, failure},
			inboxExchange{"POST", base + "/A3/dismiss" + qualified, f.Bodies["dismiss"], 404, failure},
			inboxExchange{"POST", base + "/D7/answer" + qualified, f.Bodies["key"], 200, "{"},
		)
		check := func(noResult bool, err error) {
			t.Helper()
			var api *APIError
			if !noResult || !errors.As(err, &api) || api.StatusCode != 404 || api.Code != "captain_request_not_found" || api.Message != "missing" {
				t.Errorf("noResult=%t, want 404 captain_request_not_found, got %v", noResult, err)
			}
		}
		page, err := c.ListCaptainRequests(t.Context(), ListCaptainRequestsFilter{})
		check(page == nil, err)
		res, err := c.GetCaptainRequest(t.Context(), repo, "D7")
		check(res == nil, err)
		res, err = c.AnswerCaptainRequest(t.Context(), repo, "D7", AnswerCaptainRequestInput{Choice: "A"}, false)
		check(res == nil, err)
		res, err = c.DismissCaptainRequest(t.Context(), repo, "A3", DismissCaptainRequestInput{Reason: "moot", Note: "moot"}, false)
		check(res == nil, err)
		res, err = c.AnswerCaptainRequest(t.Context(), repo, "D7", AnswerCaptainRequestInput{Choice: "A"}, false)
		if res != nil || err == nil || !strings.Contains(err.Error(), "decode response") {
			t.Errorf("invalid reply returned %+v, %v", res, err)
		}
	})
	t.Run("marshal", func(t *testing.T) {
		c := inboxServer(t)
		res, err := c.replyCaptainRequest(t.Context(), base+"/D7/answer"+qualified, make(chan int), true)
		var unsupported *json.UnsupportedTypeError
		if res != nil || !errors.As(err, &unsupported) {
			t.Errorf("unencodable reply returned %+v, %v", res, err)
		}
	})
}

func inboxReply(t *testing.T, c *Client, verb string, confirmed bool) (*CaptainRequestResponse, error) {
	t.Helper()
	if verb == "answer" {
		return c.AnswerCaptainRequest(t.Context(), "acme/app", "D7", AnswerCaptainRequestInput{Choice: "A"}, confirmed)
	}
	return c.DismissCaptainRequest(t.Context(), "acme/app", "A3", DismissCaptainRequestInput{Reason: "moot", Note: "moot"}, confirmed)
}

type inboxTransport struct {
	http.RoundTripper
	calls atomic.Int32
}

func (tr *inboxTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	return tr.RoundTripper.RoundTrip(req)
}

func TestInboxHTTPRedirects(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) {
		// A 3xx returned to do without a Location retains its old decoding
		// behavior. Only the two reply POSTs reject every such response.
		c := inboxServer(t, inboxExchange{"GET", "/v0/runs/" + uuid.Nil.String(), "", 300, `{"state":"pending"}`})
		if run, err := c.GetRun(t.Context(), uuid.Nil); err != nil || run.State != "pending" {
			t.Errorf("ordinary 300: got %+v, %v", run, err)
		}
	})
	f := loadInboxFixture(t)
	for _, verb := range []string{"answer", "dismiss"} {
		for _, confirmed := range []bool{false, true} {
			for _, status := range []int{301, 302, 303, 307, 308, 300, 399} {
				t.Run(fmt.Sprintf("%s/%t/%d", verb, confirmed, status), func(t *testing.T) {
					receipt := f.Responses[verb+"ed"]
					var posts, hits, redirects atomic.Int32
					target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						hits.Add(1)
						_, _ = w.Write(receipt)
					}))
					defer target.Close()
					source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet {
							// Ordinary requests must retain the original redirect policy.
							w.Header().Set("Location", target.URL)
							w.WriteHeader(302)
							return
						}
						posts.Add(1)
						if r.Method != http.MethodPost {
							t.Errorf("got method %s, want POST", r.Method)
						}
						if status != 300 && status != 399 {
							w.Header().Set("Location", target.URL)
						}
						w.WriteHeader(status)
						_, _ = w.Write(receipt)
					}))
					defer source.Close()
					c := New(source.URL, "dummy")
					tr := &inboxTransport{RoundTripper: source.Client().Transport}
					original := &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
						redirects.Add(1)
						return nil
					}}
					c.HTTP = original
					got, err := inboxReply(t, c, verb, confirmed)
					var api *APIError
					if got != nil || !errors.As(err, &api) || api.StatusCode != status || posts.Load() != 1 || hits.Load() != 0 || redirects.Load() != 0 || tr.calls.Load() != 1 {
						t.Errorf("HTTP %d: success=%t err=%v posts=%d target=%d redirects=%d transport=%d", status, got != nil, err, posts.Load(), hits.Load(), redirects.Load(), tr.calls.Load())
					}
					_, err = c.GetRun(t.Context(), uuid.Nil)
					if err != nil || c.HTTP != original || c.HTTP.Transport != tr || c.HTTP.Timeout != 30*time.Second ||
						redirects.Load() != 1 || hits.Load() != 1 || tr.calls.Load() != 3 {
						t.Errorf("ordinary GET after reply: err=%v redirects=%d target=%d transport=%d", err, redirects.Load(), hits.Load(), tr.calls.Load())
					}
				})
			}
		}
	}
}
