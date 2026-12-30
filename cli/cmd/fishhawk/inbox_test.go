package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/creack/pty"

	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
	"github.com/kuhlman-labs/fishhawk/credstore"
)

const inboxPath = "/v0/captain-requests"
const uncertain = "may have been recorded"

type inboxFixture struct {
	Header    struct{ Name, Value string } `json:"confirmation_header"`
	Bodies    map[string]string
	Responses map[string]json.RawMessage
}

func loadInbox(t *testing.T) inboxFixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/captain_request_inbox.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f inboxFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if f.Header.Name == "" || f.Header.Value == "" {
		t.Fatal("missing fixture header")
	}
	return f
}

func (f inboxFixture) response(name string) httpclient.CaptainRequestResponse {
	var r httpclient.CaptainRequestResponse
	if err := json.Unmarshal(f.Responses[name], &r); err != nil {
		panic(err)
	}
	return r
}

func inboxJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type inboxCall struct {
	Method, Host, Path string
	Query              url.Values
	Confirmation       []string
	Body               string
	State              string
}

// The destination accepts even a rewritten GET. Capture only synthetic
// values and the fixture's confirmation header, never bearer credentials.
type inboxRecorder struct {
	inboxFixture
	calls                 []inboxCall
	state                 string
	replies               []string
	status                int
	transportErr, bodyErr error
	logPath               string
	preview               string
	onPreview             func()
}

func (r *inboxRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	call := inboxCall{Method: req.Method, Host: req.URL.Host, Path: req.URL.Path, Query: req.URL.Query(), Confirmation: req.Header.Values(r.Header.Name)}
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		call.Body = string(b)
	}
	if call.Method == "GET" && r.onPreview != nil {
		r.onPreview()
	}
	status := http.StatusOK
	response := string(r.Responses["list"])
	var transportErr, bodyErr error
	if call.Host == "destination.test" {
		response = string(r.Responses["answered"])
	} else if call.Method == "GET" && r.preview != "" {
		response = r.preview
	} else if len(r.replies) > 0 {
		response, r.replies = r.replies[0], r.replies[1:]
		if len(r.replies) == 0 {
			if r.status != 0 {
				status = r.status
			}
			transportErr, bodyErr = r.transportErr, r.bodyErr
		}
	}
	if call.Method == "POST" && status < 300 && transportErr == nil {
		r.state = "answered"
		switch {
		case strings.HasSuffix(call.Path, "/dismiss"):
			r.state = "dismissed"
		case strings.Contains(call.Body, `"choice":"done"`):
			r.state = "done"
		case strings.Contains(call.Body, `"choice":"declined"`):
			r.state = "declined"
		}
	}
	call.State = r.state
	r.calls = append(r.calls, call)
	if r.logPath != "" {
		if err := os.WriteFile(r.logPath, []byte(inboxJSON(r.calls)), 0600); err != nil {
			return nil, err
		}
	}
	if transportErr != nil {
		return nil, transportErr
	}
	h := make(http.Header)
	if status >= 300 && status < 400 {
		h.Set("Location", "https://destination.test/accept")
	}
	var body io.Reader = strings.NewReader(response)
	if bodyErr != nil {
		body = iotest.ErrReader(bodyErr)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(body), Request: req}, nil
}

type inboxRun struct {
	*inboxRecorder
	inTTY, outTTY           bool
	input                   io.Reader
	reads, loads, refreshes int
	atRead                  string
	out, diag               bytes.Buffer
	writer                  io.Writer
	code                    int
}

func (r *inboxRun) Read(p []byte) (int, error) {
	if r.reads == 0 {
		r.atRead = r.out.String()
	}
	r.reads++
	return r.input.Read(p)
}

func newInboxRun(t *testing.T, replies ...string) *inboxRun {
	t.Helper()
	r := &inboxRun{inboxRecorder: &inboxRecorder{inboxFixture: loadInbox(t), state: "open", replies: replies}, input: strings.NewReader("yes\n")}
	r.writer = &r.out
	t.Setenv("FISHHAWK_BACKEND_URL", "https://source.test")
	t.Setenv("FISHHAWK_TOKEN", "dummy")
	oldHTTP, oldStdin, oldTTY := http.DefaultTransport, inboxStdin, inboxTTY
	t.Cleanup(func() { http.DefaultTransport, inboxStdin, inboxTTY = oldHTTP, oldStdin, oldTTY })
	http.DefaultTransport, inboxStdin = r.inboxRecorder, r
	inboxTTY = func(s any) bool {
		if s == r {
			return r.inTTY
		}
		return r.outTTY
	}
	withFakeCredLoad(t, func(string) (credstore.Credential, error) {
		r.loads++
		return cliExpiringRefreshable("https://source.test/refresh"), nil
	})
	withFakeCredRefresh(t, func(string) (credstore.Credential, error) {
		r.refreshes++
		return credstore.Credential{Token: "dummy"}, nil
	})
	return r
}

func (r *inboxRun) check(t *testing.T, code int, state string, methods string, args ...string) {
	t.Helper()
	r.code = run(append([]string{"inbox"}, args...), r.writer, &r.diag)
	t.Logf("stdout=%q stderr=%q status=%d calls=%+v reads=%d state=%s", r.out.String(), r.diag.String(), r.code, r.calls, r.reads, r.state)
	var got []string
	for _, call := range r.calls {
		got = append(got, call.Method)
		if call.Host != "source.test" || call.Method == "GET" && call.Confirmation != nil {
			t.Errorf("unexpected request %+v", call)
		}
	}
	if r.code != code || r.state != state || strings.Join(got, " ") != methods {
		t.Errorf("got status=%d state=%s calls=%s, want %d %s %s", r.code, r.state, strings.Join(got, " "), code, state, methods)
	}
	if code == exitUsage && (r.loads != 0 || r.refreshes != 0 || r.reads != 0) {
		t.Errorf("usage touched credentials or input: load=%d refresh=%d reads=%d", r.loads, r.refreshes, r.reads)
	}
	if strings.Contains(r.out.String()+r.diag.String(), "DECOY") {
		t.Error("rejected DECOY reached output")
	}
}

func (r *inboxRun) checkHeader(t *testing.T, confirmed bool) {
	t.Helper()
	var want []string
	if confirmed {
		want = []string{r.Header.Value}
	}
	if len(r.calls) == 0 || !reflect.DeepEqual(r.calls[len(r.calls)-1].Confirmation, want) {
		t.Errorf("want %s=%v on last request, calls=%+v", r.Header.Name, want, r.calls)
	}
}

func inboxContains(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("missing %q in %q", p, s)
		}
	}
}

func inboxPage(cursor string, truncated bool, rows ...any) string {
	if rows == nil {
		rows = []any{}
	}
	return inboxJSON(map[string]any{"items": rows, "next_cursor": cursor, "closed_escalation_count": 2, "escalation_completeness_notice": "Test notice", "escalations_truncated": truncated})
}

func inboxEsc(seq int, role string, anchor any, age any) map[string]any {
	return map[string]any{"sent_sequence": seq, "sender_role": role, "anchor": anchor, "age_seconds": age}
}

func inboxInner(text string) string {
	_, block, _ := strings.Cut(text, inboxBegin+"\n")
	return strings.TrimSuffix(block, inboxEnd+"\n")
}

func TestInboxList(t *testing.T) {
	f := loadInbox(t)
	d, a := f.response("decision"), f.response("action")
	var mixed httpclient.ListCaptainRequestsResult
	if err := json.Unmarshal(f.Responses["list"], &mixed); err != nil {
		t.Fatal(err)
	}
	var first, last httpclient.CaptainRequestResponse
	if err := json.Unmarshal(mixed.Items[0], &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mixed.Items[2], &last); err != nil {
		t.Fatal(err)
	}
	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed-%t", tty), func(t *testing.T) {
			r := newInboxRun(t, string(f.Responses["list"]))
			r.outTTY = tty
			r.check(t, 0, "open", "GET")
			left, right := first.Request.Rendered.Text, last.Request.Rendered.Text
			if tty {
				left, right = inboxInner(left), inboxInner(right)
			}
			if r.out.String() != left+"Escalation 42 · planner · acme/app#17 · 90s\n"+right {
				t.Error("mixed list lost server bytes or order")
			}
			if r.diag.String() != mixed.EscalationCompletenessNotice+"\nclosed_escalation_count=2\n" {
				t.Error("unexpected list diagnostics")
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		r := newInboxRun(t, inboxPage("", false))
		r.check(t, 0, "open", "GET")
		if r.out.Len() != 0 || r.diag.String() != "Test notice\nclosed_escalation_count=2\n" {
			t.Error("empty page metadata")
		}
	})
	t.Run("single", func(t *testing.T) {
		r := newInboxRun(t, inboxPage("", false, d))
		r.check(t, 0, "open", "GET")
		if r.out.String() != d.Request.Rendered.Text {
			t.Error("single request bytes changed")
		}
	})
	const cursor = "a/+?&= %"
	const runID = "2cd167ac-14a2-42bc-9055-f320959c211d"
	for i, state := range []string{"", "open", "closed", "all", "answered", "done", "declined", "withdrawn", "dismissed", "retired"} {
		t.Run("pages-"+state, func(t *testing.T) {
			r := newInboxRun(t, inboxPage(cursor, i%2 == 0, d, inboxEsc(3, "watch", map[string]string{"repository": "a/b/c"}, 0)),
				strings.Replace(inboxPage("", i%2 == 1, inboxEsc(5, "first_officer", map[string]string{"run_id": runID}, 7), a), `"closed_escalation_count":2`, `"closed_escalation_count":9`, 1))
			q := url.Values{"limit": {"200"}, "state": {"open"}}
			var args []string
			if state != "" {
				args = []string{"--repo", "a/b/c", "--state=" + state}
				q.Set("repository", "a/b/c")
				q.Set("state", state)
			}
			r.check(t, 0, "open", "GET GET", args...)
			for j, c := range r.calls {
				if j > 0 {
					q.Set("cursor", cursor)
				}
				if c.Path != inboxPath || !reflect.DeepEqual(c.Query, q) {
					t.Errorf("page %d query %+v, want %v", j, c, q)
				}
			}
			if r.out.String() != d.Request.Rendered.Text+"Escalation 3 · watch · a/b/c · 0s\nEscalation 5 · first_officer · "+runID+" · 7s\n"+a.Request.Rendered.Text {
				t.Error("moving pages lost entries")
			}
			if r.diag.String() != "Test notice\nclosed_escalation_count=2\nfishhawk inbox: escalation references truncated\n" {
				t.Error("wrong page metadata")
			}
		})
	}
	t.Run("cycle", func(t *testing.T) {
		r := newInboxRun(t, inboxPage(cursor, false, d), inboxPage(cursor, false, a), inboxPage("", false))
		r.check(t, 1, "open", "GET GET")
		inboxContains(t, r.diag.String(), "repeated pagination cursor")
	})
	t.Run("overlap", func(t *testing.T) {
		dup := f.response("answered")
		other := d
		other.Request.Repository, other.Request.Reference = "org/other", "org/other D7"
		other.Request.Rendered.Text = strings.ReplaceAll(d.Request.Rendered.Text, "acme/app", "org/other")
		unresolved := func(id string) httpclient.CaptainRequestResponse {
			u := d
			u.Request.Repository, u.Request.Reference, u.Request.ID = "", "", id
			u.Request.Rendered.Text = strings.ReplaceAll(strings.Replace(d.Request.Rendered.Text, "acme/app D7", "unresolved reference", 1), "D7", id)
			return u
		}
		u, v := unresolved("D8"), unresolved("D9")
		changed := u
		changed.Request.Rendered.Text = strings.ReplaceAll(u.Request.Rendered.Text, "Release", "DECOY")
		esc := func(seq, age int) any {
			return inboxEsc(seq, "planner", map[string]string{"issue_ref": "org/repo#7"}, age)
		}
		r := newInboxRun(t, inboxPage(cursor, false, d, esc(1, 0), u), inboxPage("", false, dup, esc(1, 27), other, changed, v, esc(2, 4), a))
		r.check(t, 0, "open", "GET GET")
		want := d.Request.Rendered.Text + "Escalation 1 · planner · org/repo#7 · 0s\n" + u.Request.Rendered.Text + other.Request.Rendered.Text + v.Request.Rendered.Text + "Escalation 2 · planner · org/repo#7 · 4s\n" + a.Request.Rendered.Text
		if r.out.String() != want || r.diag.String() != "Test notice\nclosed_escalation_count=2\n" {
			t.Error("overlap changed order, ages or first valid occurrence")
		}
	})
	t.Run("variants", testInboxVariants)
	t.Run("damaged", testInboxDamaged)
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("write-short-%t", short), func(t *testing.T) {
			r := newInboxRun(t, inboxPage("", false, d))
			r.writer = inboxFault{short}
			r.check(t, 1, "open", "GET")
			inboxContains(t, r.diag.String(), "cannot write list")
		})
	}
}

func testInboxVariants(t *testing.T) {
	f := loadInbox(t)
	d := f.response("decision")
	decoy := f.response("action").Request
	decoy.Rendered.Text = strings.ReplaceAll(decoy.Rendered.Text, "Check the release tag.", "DECOY")
	unknown := decoy
	unknown.Kind = "future"
	anchor := map[string]any{"repository": "org/DECOY"}
	competing := inboxEsc(50, "planner", anchor, 5)
	competing["kind"] = nil
	bad := []any{nil, 42, []string{"DECOY"}, map[string]any{"future": "DECOY"}, decoy,
		map[string]any{"request": unknown}, map[string]any{"request": nil},
		map[string]any{"request": decoy, "kind": nil}, map[string]any{"request": decoy, "sent_sequence": 1}, competing,
		inboxEsc(0, "planner", anchor, 3), inboxEsc(-1, "planner", anchor, 3),
		inboxEsc(3, "", anchor, 3), inboxEsc(4, " ", anchor, 3), inboxEsc(5, "operator", anchor, 3),
		inboxEsc(6, "DECOY", anchor, 3), inboxEsc(7, "planner\nDECOY", anchor, 3), inboxEsc(8, "planner", anchor, -1),
		inboxEsc(9, "planner", map[string]any{"repository": "org/DECOY", "run_id": nil}, 1),
		inboxEsc(10, "planner", map[string]any{"repository": "org/DECOY", "issue_ref": "org/DECOY#1"}, 3)}
	for _, key := range []string{"age_seconds", "sender_role", "sent_sequence", "anchor"} {
		for _, v := range []any{nil, "DECOY", false, "missing"} {
			row := inboxEsc(11, "planner", anchor, 3)
			if v == "missing" {
				delete(row, key)
			} else {
				row[key] = v
			}
			bad = append(bad, row)
		}
	}
	for _, a := range []any{map[string]string{}, map[string]string{"future": "DECOY"}, map[string]string{"run_id": "DECOY"},
		map[string]string{"repository": "org/DECOY\nx"}, map[string]string{"repository": "org/DECOY\x1b"},
		map[string]string{"repository": "DECOY"}, map[string]string{"issue_ref": "org/DECOY#1\n"},
		map[string]string{"issue_ref": "a/b/DECOY#1"}, map[string]string{"issue_ref": "org/DECOY#0"},
		map[string]string{"issue_ref": "org/DECOY#01"}, map[string]string{"issue_ref": "org/DECOY#9223372036854775808"}} {
		bad = append(bad, inboxEsc(99, "planner", a, 4))
	}
	for _, tty := range []bool{false, true} {
		r := newInboxRun(t, inboxPage("next", false, bad[:10]...), inboxPage("", false, append(bad[10:], d, inboxEsc(11, "reviewer", map[string]string{"repository": "o/r"}, 0))...))
		r.outTTY = tty
		r.check(t, 0, "open", "GET GET")
		want := d.Request.Rendered.Text
		if tty {
			want = inboxInner(want)
		}
		if r.out.String() != want+"Escalation 11 · reviewer · o/r · 0s\n" || r.diag.String() != fmt.Sprintf("Test notice\nclosed_escalation_count=2\nfishhawk inbox: skipped %d unsupported rows\n", len(bad)) {
			t.Errorf("wanted %d skipped rows and only valid output", len(bad))
		}
	}
	r := newInboxRun(t, inboxPage("", false, bad...))
	r.check(t, 0, "open", "GET")
	if r.out.Len() != 0 {
		t.Error("unsupported rows alone produced output")
	}
}

type inboxFault struct{ short bool }

func (w inboxFault) Write(b []byte) (int, error) {
	if w.short {
		return len(b) - 1, nil
	}
	return 0, io.ErrClosedPipe
}

func inboxArgs(verb string) []string {
	if verb == "answer" {
		return []string{"answer", "D7", "A"}
	}
	return []string{"dismiss", "A3", "--reason", "moot"}
}

func inboxEcho(f inboxFixture, id, state string, confirmed bool) httpclient.CaptainRequestResponse {
	name, original := "answered", "D7"
	if id[0] == 'A' {
		name, original = "dismissed", "A3"
	}
	r := f.response(name)
	r.Request.ID = id
	r.Request.Reference = "acme/app " + id
	r.Request.State = state
	r.Request.Rendered.Text = strings.ReplaceAll(r.Request.Rendered.Text, original, id)
	r.Confirmed = &confirmed
	return r
}

func inboxPair(f inboxFixture, verb string, terminal bool) []string {
	preview, id, state := "decision", "D7", "answered"
	if verb == "dismiss" {
		preview, id, state = "action", "A3", "dismissed"
	}
	receipt := inboxJSON(inboxEcho(f, id, state, terminal))
	if terminal {
		return []string{string(f.Responses[preview]), receipt}
	}
	return []string{receipt}
}

func TestInboxReplyGrammar(t *testing.T) {
	f := loadInbox(t)
	for _, tc := range []struct {
		name, id, state string
		args            []string
	}{
		{"key", "D7", "answered", []string{"answer", "d7", "a", "--yes", "--repo=acme/app"}},
		{"key_reason", "D7", "answered", []string{"answer", "--repo", "acme/app", "D7", "--reason=Review tomorrow", "B", "--yes"}},
		{"other", "D7", "answered", []string{"answer", "--yes=true", "d7", "OTHER", "--text", "Stage first", "--repo", "acme/app"}},
		{"other_reason", "D7", "answered", []string{"answer", "D7", "--text=Stage first", "Other", "--reason", "Watch metrics", "--yes", "--repo", "acme/app"}},
		{"done", "A3", "done", []string{"answer", "--repo=acme/app", "--yes", "--", "a3", "Done"}},
		{"done_reason", "A3", "done", []string{"answer", "A3", "DONE", "--reason", "Tag checked", "--yes", "--repo=acme/app"}},
		{"declined", "A3", "declined", []string{"answer", "--reason=Missing access", "a3", "DeCLined", "--yes", "--repo=acme/app"}},
		{"dismiss", "A3", "dismissed", []string{"dismiss", "--reason", "moot", "a3", "--yes", "--repo=acme/app"}},
		{"dismiss_note", "D7", "dismissed", []string{"dismiss", "--yes", "--repo=acme/app", "D7", "--note=Already tracked", "--reason=duplicate"}},
		{"dismiss_elsewhere", "A3", "dismissed", []string{"dismiss", "A3", "--yes", "--reason", "answered_elsewhere", "--repo=acme/app"}},
		{"dismiss_misaddressed", "D7", "dismissed", []string{"dismiss", "d7", "--reason=misaddressed", "--yes", "--repo=acme/app"}},
		{"dash", "D123456789012345678", "answered", []string{"answer", "--text", "-flag", "--reason", "--", "--yes", "--repo=acme/app", "d123456789012345678", "other"}},
		{"spaces", "A3", "dismissed", []string{"dismiss", "--note", "  keep me  ", "--yes", "--reason=moot", "--repo=acme/app", "A3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInboxRun(t, inboxJSON(inboxEcho(f, tc.id, tc.state, false)))
			r.check(t, 0, tc.state, "POST", tc.args...)
			r.checkHeader(t, false)
			body := f.Bodies[tc.name]
			switch tc.name {
			case "dash":
				body = `{"choice":"other","text":"-flag","reason":"--"}`
			case "spaces":
				body = `{"reason":"moot","note":"  keep me  "}`
			}
			for _, call := range r.calls {
				if call.Path != inboxPath+"/"+tc.id+"/"+tc.args[0] || call.Body != body || call.Query.Encode() != "repository=acme%2Fapp" {
					t.Errorf("wrong POST %+v, want body %s", call, body)
				}
			}
		})
	}
}

func TestInboxInvalidReply(t *testing.T) {
	reject := func(args []string, why string) {
		t.Helper()
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			r := newInboxRun(t)
			t.Setenv("FISHHAWK_TOKEN", "")
			r.check(t, 2, "open", "", args...)
			inboxContains(t, r.diag.String(), why)
			if r.out.Len() != 0 {
				t.Error("usage wrote stdout")
			}
		})
	}
	for _, verb := range []string{"", "answer", "dismiss"} {
		base, why := []string{"--repo=acme/app"}, "no arguments"
		if verb != "" {
			base = append(inboxArgs(verb), "--repo=acme/app", "--yes")
			why = verb + " requires"
		}
		for _, extra := range [][]string{{"-"}, {"--", "-x"}, {"--", "extra"}, {"extra"}, {""}} {
			reject(append(base, extra...), why)
		}
		reject(append(base, "--unknown"), "flag provided but not defined")
		reject(append(base, "--repo"), "flag needs an argument")
		if verb != "" {
			reject(append(base, "--yes=false"), "--yes")
		}
	}
	reject([]string{"withdraw"}, "no arguments")
	reject([]string{"--repo="}, "--repo")
	for _, id := range []string{"", "x3", "a0", "D01", "D-1", "A1b", "D1234567890123456789", "D1\n"} {
		reject([]string{"answer", "--repo=acme/app", "--yes", id, "A"}, "ID")
		reject([]string{"dismiss", "--repo=acme/app", "--yes", "--reason=moot", id}, "ID")
	}
	for _, tc := range []struct {
		why  string
		args []string
	}{
		{"answer requires", []string{"answer"}}, {"answer requires", []string{"answer", "D7"}},
		{"dismiss requires", []string{"dismiss", "--reason=moot"}},
		{"single letter", []string{"answer", "D7", ""}}, {"single letter", []string{"answer", "D7", "aa"}},
		{"single letter", []string{"answer", "D7", "1"}}, {"single letter", []string{"answer", "D7", "K"}},
		{"single letter", []string{"answer", "D7", "\xff"}},
		{"action ID", []string{"answer", "D7", "done"}}, {"action ID", []string{"answer", "D7", "declined", "--reason=x"}},
		{"decision ID", []string{"answer", "A3", "b"}}, {"decision ID", []string{"answer", "A3", "other", "--text=x"}},
		{"--text", []string{"answer", "D7", "A", "--text="}}, {"--text", []string{"answer", "D7", "A", "--text=x"}},
		{"--text", []string{"answer", "A3", "done", "--text=x"}}, {"--text", []string{"answer", "A3", "declined", "--text=x", "--reason=x"}},
		{"--text", []string{"answer", "D7", "other"}}, {"--reason", []string{"answer", "A3", "declined"}},
		{"--reason", []string{"dismiss", "A3"}}, {"--reason", []string{"dismiss", "A3", "--reason=Moot"}},
		{"UTF-8", []string{"answer", "D7", "other", "--text=\xff"}}, {"UTF-8", []string{"answer", "D7", "A", "--reason=\xff"}},
		{"UTF-8", []string{"dismiss", "D7", "--reason=moot", "--note=\xff"}}, {"UTF-8", []string{"dismiss", "D7", "--reason=\xff"}},
	} {
		reject(append(tc.args, "--yes", "--repo=acme/app"), tc.why)
	}
	for _, blank := range []string{"", " \t"} {
		reject([]string{"answer", "D7", "other", "--text=" + blank, "--yes", "--repo=acme/app"}, "--text")
		reject([]string{"answer", "A3", "declined", "--reason=" + blank, "--yes", "--repo=acme/app"}, "--reason")
		reject([]string{"dismiss", "D7", "--reason=moot", "--note=" + blank, "--yes", "--repo=acme/app"}, "--note")
	}
}

func TestInboxTerminalMatrix(t *testing.T) {
	f := loadInbox(t)
	for _, verb := range []string{"answer", "dismiss"} {
		for i := 0; i < 8; i++ {
			in, out, yes := i&1 != 0, i&2 != 0, i&4 != 0
			t.Run(fmt.Sprintf("%s/in=%t/out=%t/yes=%t", verb, in, out, yes), func(t *testing.T) {
				interactive := in && out
				r := newInboxRun(t, inboxPair(f, verb, false)...)
				pair := inboxPair(f, verb, true)
				r.preview = pair[0]
				if interactive {
					r.replies[0] = pair[1]
				}
				r.inTTY, r.outTTY = in, out
				t.Setenv("FISHHAWK_TOKEN", "")
				args := append(inboxArgs(verb), "--repo=acme/app", fmt.Sprintf("--yes=%t", yes))
				if !interactive && !yes {
					r.check(t, 2, "open", "", args...)
					inboxContains(t, r.diag.String(), "--yes")
					if r.out.Len() != 0 {
						t.Error("prompted without terminals")
					}
					return
				}
				methods, state := "POST", "answered"
				if interactive {
					methods = "GET POST"
				}
				if verb == "dismiss" {
					state = "dismissed"
				}
				r.check(t, 0, state, methods, args...)
				r.checkHeader(t, interactive)
				if strings.Contains(r.out.String(), "Send reply?") != interactive || (r.reads > 0) != interactive {
					t.Error("wrong prompt or read")
				}
				inboxContains(t, r.out.String()+r.diag.String(), fmt.Sprintf("confirmed=%t", interactive))
				if interactive && r.calls[0].Query.Encode() != "repository=acme%2Fapp" {
					t.Error("preview qualifier or wait")
				}
			})
		}
	}
}

func TestInboxRepository(t *testing.T) {
	f := loadInbox(t)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	t.Chdir(dir)
	reject := func(args ...string) {
		t.Helper()
		r := newInboxRun(t)
		t.Setenv("FISHHAWK_TOKEN", "")
		r.check(t, 2, "open", "", append([]string{"answer", "D7", "A", "--yes"}, args...)...)
		inboxContains(t, r.diag.String(), "--repo")
	}
	reject()
	gitIn(t, dir, "remote", "add", "origin", "https://host/DECOY?secret")
	reject()
	for _, tc := range []struct{ origin, explicit, want string }{
		{"git@forge.test:Group/Sub/Project.git", "", "Group/Sub/Project"},
		{"https://forge.test/Org/Team/Repo.git", "", "Org/Team/Repo"},
		{"https://forge.test/Org/Team/Repo.git", "A/B", "A/B"},
		{"git@forge.test:Group/Sub/Project.git", "a/" + strings.Repeat("b", 253), "a/" + strings.Repeat("b", 253)},
	} {
		t.Run(tc.want, func(t *testing.T) {
			gitIn(t, dir, "remote", "set-url", "origin", tc.origin)
			replies := inboxPair(f, "answer", true)
			for i := range replies {
				replies[i] = strings.ReplaceAll(replies[i], "acme/app", tc.want)
			}
			r := newInboxRun(t, replies...)
			r.inTTY, r.outTTY = true, true
			orig := gitRemoteOriginURL
			t.Cleanup(func() { gitRemoteOriginURL = orig })
			lookups := 0
			gitRemoteOriginURL = func(dir string) (string, error) {
				lookups++
				if lookups > 1 {
					return "git@forge.test:changed/repo.git", nil
				}
				return orig(dir)
			}
			args := []string{"answer", "d7", "a", "--yes"}
			if tc.explicit != "" {
				args = append(args, "--repo", tc.explicit)
			}
			r.check(t, 0, "answered", "GET POST", args...)
			if lookups > 1 || (tc.explicit != "" && lookups != 0) {
				t.Errorf("origin read %d times", lookups)
			}
			for _, c := range r.calls {
				if c.Query.Encode() != "repository="+url.QueryEscape(tc.want) {
					t.Error("changed qualifier")
				}
			}
		})
	}
	for _, bad := range []string{"", "x", "org//repo", "x/~", "-bad", "x/" + strings.Repeat("a", 254)} {
		reject("--repo", bad)
	}
}

func openInboxPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v (lost real terminal coverage)", err)
	}
	t.Cleanup(func() { master.Close(); slave.Close() })
	return master, slave
}

func TestInboxDescriptors(t *testing.T) {
	t.Run("pipe", func(t *testing.T) {
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer rd.Close()
		defer wr.Close()
		if isInboxTerminal(rd) || isInboxTerminal(wr) {
			t.Fatal("pipe is not a terminal")
		}
	})
	t.Run("devnull", func(t *testing.T) {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if isInboxTerminal(f) {
			t.Fatal("DevNull is not a terminal")
		}
	})
	t.Run("non-file", func(t *testing.T) {
		if isInboxTerminal(strings.NewReader("")) || isInboxTerminal(io.Discard) {
			t.Fatal("non-file counted as terminal")
		}
	})
	t.Run("pty", func(t *testing.T) {
		_, slave := openInboxPTY(t)
		if !isInboxTerminal(slave) {
			t.Fatal("pseudo-terminal missed")
		}
	})
}

// Re-exec the actual main with real fd 0 and fd 1. The transport records
// state before returning so even a signal death cannot obscure a commit.
func TestInboxProcessHelper(t *testing.T) {
	logPath := os.Getenv("INBOX_TEST_LOG")
	if logPath == "" {
		return
	}
	verb := os.Getenv("INBOX_TEST_VERB")
	terminal := os.Getenv("INBOX_TEST_PTY") == "true"
	f := loadInbox(t)
	rec := &inboxRecorder{inboxFixture: f, logPath: logPath, state: "open", replies: inboxPair(f, verb, terminal)}
	if os.Getenv("INBOX_TEST_EARLY") == "true" {
		rec.onPreview = func() {
			fmt.Println("GET pending")
			release := os.NewFile(3, "release preview")
			if _, err := release.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			release.Close()
		}
	}
	http.DefaultTransport = rec
	os.Args = append([]string{"fishhawk", "inbox"}, inboxArgs(verb)...)
	os.Args = append(os.Args, "--repo=acme/app", "--token=dummy", "--backend-url=https://source.test")
	if !terminal {
		os.Args = append(os.Args, "--yes")
	}
	main()
}

func inboxProcess(t *testing.T, verb string, terminal, early bool) ([]inboxCall, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "calls.json")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInboxProcessHelper$")
	cmd.Env = append(os.Environ(), "INBOX_TEST_LOG="+logPath, "INBOX_TEST_VERB="+verb, fmt.Sprintf("INBOX_TEST_PTY=%t", terminal), fmt.Sprintf("INBOX_TEST_EARLY=%t", early))
	var diag bytes.Buffer
	cmd.Stderr = &diag
	var master, slave, release *os.File
	want := 1
	if terminal {
		master, slave = openInboxPTY(t)
		cmd.Stdin, cmd.Stdout = slave, slave
		want = 0
		if early {
			rd, wr, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer rd.Close()
			defer wr.Close()
			cmd.ExtraFiles, release = []*os.File{rd}, wr
			want = 1
		}
	} else {
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := rd.Close(); err != nil {
			t.Fatal(err)
		}
		defer wr.Close()
		cmd.Stdout = wr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if terminal {
		// Close our slave so a child exit also unblocks the master reader.
		slave.Close()
		reader := bufio.NewReader(master)
		await := func(delim byte, suffix string) {
			t.Helper()
			got, err := reader.ReadString(delim)
			if err != nil || !strings.HasSuffix(strings.TrimSpace(got), suffix) {
				t.Errorf("waiting for %q: got %q, err=%v", suffix, got, err)
				cancel()
			}
		}
		input := "yes\n"
		if early {
			await('\n', "GET pending")
			if _, err := master.WriteString(input); err != nil {
				t.Error(err)
			}
			await('\n', "yes") // Echo proves the line reached the terminal before GET returned.
			if _, err := release.WriteString("1"); err != nil {
				t.Error(err)
			}
			input = "no\n"
		}
		await(']', "Send reply? [y/N]")
		if _, err := master.WriteString(input); err != nil {
			t.Error(err)
		}
	}
	err := cmd.Wait()
	if cmd.ProcessState.ExitCode() != want || !cmd.ProcessState.Exited() {
		t.Errorf("expected normal exit %d, got %v: %v stderr=%q", want, cmd.ProcessState, err, diag.String())
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var calls []inboxCall
	if err := json.Unmarshal(b, &calls); err != nil {
		t.Fatal(err)
	}
	t.Logf("exit=%d calls=%+v stderr=%q", cmd.ProcessState.ExitCode(), calls, diag.String())
	return calls, diag.String()
}

func TestInboxRealTerminal(t *testing.T) {
	f := loadInbox(t)
	t.Run("early", func(t *testing.T) {
		calls, diag := inboxProcess(t, "answer", true, true)
		if len(calls) != 1 || calls[0].Method != "GET" || calls[0].State != "open" || !strings.Contains(diag, "cancelled") {
			t.Fatalf("early input must not send a reply: %+v stderr=%q", calls, diag)
		}
	})
	calls, diag := inboxProcess(t, "answer", true, false)
	if len(calls) != 2 || calls[0].Method != "GET" || calls[0].Confirmation != nil || calls[0].State != "open" ||
		calls[1].Method != "POST" || calls[1].State != "answered" || calls[1].Body != f.Bodies["key"] ||
		!reflect.DeepEqual(calls[1].Confirmation, []string{f.Header.Value}) || diag != "" {
		t.Fatalf("expected one %s-tagged answer, got %+v stderr=%q", f.Header.Name, calls, diag)
	}
}

func TestInboxClosedPipe(t *testing.T) {
	for _, verb := range []string{"answer", "dismiss"} {
		t.Run(verb, func(t *testing.T) {
			calls, diag := inboxProcess(t, verb, false, false)
			inboxContains(t, diag, uncertain, "Inspect history", "acme/app")
			if len(calls) != 1 || calls[0].Method != "POST" || calls[0].State != verb+"ed" || calls[0].Confirmation != nil {
				t.Fatalf("expected one recorded %s, got %+v", verb, calls)
			}
		})
	}
}

// Exercise the HTTP client's own body reader and timeout, not injected errors.
func testInboxHTTPFailure(t *testing.T, verb string, status int) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Method != "POST" || !strings.HasSuffix(req.URL.Path, "/"+verb) {
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
		}
		if status == 0 {
			_, _ = io.Copy(io.Discard, req.Body)
			select {
			case <-req.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("client did not cancel the request")
			}
			return
		}
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "DECOY")
	}))
	defer srv.Close()
	args := append(inboxArgs(verb), "--repo=acme/app", "--yes", "--token=dummy", "--backend-url="+srv.URL)
	want := "response unreadable"
	switch status {
	case 0:
		args = append(args, "--timeout=500ms")
		want = "request timed out"
	case 403:
		want = "HTTP 403"
	}
	var out, diag bytes.Buffer
	code := run(append([]string{"inbox"}, args...), &out, &diag)
	inboxContains(t, diag.String(), want)
	if code != 1 || calls.Load() != 1 || out.Len() != 0 || strings.Contains(diag.String(), "DECOY") ||
		strings.Contains(diag.String(), uncertain) != (status != 403) {
		t.Errorf("exit=%d calls=%d stdout=%q stderr=%q", code, calls.Load(), out.String(), diag.String())
	}
}

func TestInboxErrors(t *testing.T) {
	f := loadInbox(t)
	api := func(code string) string { return `{"error":{"code":"` + code + `","message":"refused"}}` }
	t.Run("not-found", func(t *testing.T) {
		const repo = "MiX/Case/Repo"
		stubOrigin(t, "git@host:"+repo+".git", nil)
		for _, explicit := range []bool{true, false} {
			for _, verb := range []string{"answer", "dismiss"} {
				for _, preview := range []bool{true, false} {
					r := newInboxRun(t, api("captain_request_not_found"))
					r.status = 404
					r.inTTY, r.outTTY = preview, preview
					args := append(inboxArgs(verb), "--yes")
					if explicit {
						args = append(args, "--repo", repo)
					}
					method := "POST"
					if preview {
						method = "GET"
					}
					r.check(t, 1, "open", method, args...)
					inboxContains(t, r.diag.String(), "captain_request_not_found", repo, "--repo", "spelling and case matching exactly")
					if r.reads != 0 || r.out.Len() != 0 || strings.Contains(r.diag.String(), uncertain) {
						t.Error("definite 404 treated as success or uncertain")
					}
				}
			}
		}
	})
	t.Run("later-page", func(t *testing.T) {
		r := newInboxRun(t, inboxPage("next", false, f.response("decision")), api("page_failed"))
		r.status = 503
		r.check(t, 1, "open", "GET GET")
		inboxContains(t, r.diag.String(), "page_failed")
		if r.out.String() != f.response("decision").Request.Rendered.Text {
			t.Error("lost first page")
		}
	})
	t.Run("bad-state", func(t *testing.T) {
		r := newInboxRun(t, api("bad_state"))
		r.status = 400
		r.check(t, 1, "open", "GET", "--state=bad")
		inboxContains(t, r.diag.String(), "bad_state")
	})
	t.Run("truncated-list", func(t *testing.T) {
		r := newInboxRun(t, "")
		r.status, r.bodyErr = 403, io.ErrUnexpectedEOF
		r.check(t, 1, "open", "GET")
		inboxContains(t, r.diag.String(), "response unreadable")
	})
	t.Run("bad-json", func(t *testing.T) {
		r := newInboxRun(t, "DECOY")
		r.check(t, 1, "open", "GET")
		inboxContains(t, r.diag.String(), "response unreadable")
	})
	t.Run("credential", func(t *testing.T) {
		r := newInboxRun(t)
		t.Setenv("FISHHAWK_TOKEN", "")
		withFakeCredRefresh(t, func(string) (credstore.Credential, error) { return credstore.Credential{}, errors.New("DECOY") })
		r.check(t, 1, "open", "")
		r.check(t, 1, "open", "", "answer", "D7", "A", "--yes", "--repo=acme/app")
		inboxContains(t, r.diag.String(), "fishhawk token login")
		if strings.Contains(r.diag.String(), uncertain) {
			t.Error("unsent request marked uncertain")
		}
	})
	for _, verb := range []string{"answer", "dismiss"} {
		for _, status := range []int{403, 200, 500} {
			t.Run(fmt.Sprintf("%s/truncated-%d", verb, status), func(t *testing.T) {
				testInboxHTTPFailure(t, verb, status)
			})
		}
		t.Run(verb+"/client-timeout", func(t *testing.T) {
			testInboxHTTPFailure(t, verb, 0)
		})
		t.Run(verb+"/redirected-agent", func(t *testing.T) {
			r := newInboxRun(t, api("captain_request_requires_human"))
			r.status = 403
			r.check(t, 1, "open", "POST", append(inboxArgs(verb), "--repo=acme/app", "--yes")...)
			r.checkHeader(t, false)
			if r.out.Len() != 0 || r.diag.String() != "fishhawk: HTTP 403 (captain_request_requires_human): refused\n" {
				t.Error("expected only the human-required refusal")
			}
		})
		for _, tc := range []struct {
			status int
			code   string
		}{
			{403, "captain_request_requires_human"}, {403, "captain_request_identity_refused"}, {409, "captain_request_closed"},
			{404, "other_not_found"}, {422, "invalid_answer"}, {503, "captain_unavailable"},
		} {
			t.Run(verb+"/"+tc.code, func(t *testing.T) {
				pair := inboxPair(f, verb, true)
				r := newInboxRun(t, pair[0], api(tc.code))
				r.status = tc.status
				r.inTTY, r.outTTY = true, true
				r.check(t, 1, "open", "GET POST", append(inboxArgs(verb), "--repo=acme/app")...)
				inboxContains(t, r.diag.String(), tc.code)
				if strings.Contains(r.diag.String(), uncertain) != (tc.status >= 500) || strings.Contains(r.diag.String(), "--repo") || strings.Contains(r.out.String(), "confirmed=") {
					t.Error("wrong result or repository hint")
				}
			})
		}
		for _, fault := range []string{"timeout", "certificate", "dial", "reset", "read", "decode", "redirect", "damaged", "pipe"} {
			t.Run(verb+"/"+fault, func(t *testing.T) {
				r := newInboxRun(t, inboxPair(f, verb, false)...)
				state, want := verb+"ed", "response unreadable"
				switch fault {
				case "timeout":
					r.transportErr = context.DeadlineExceeded
					state, want = "open", "timed out"
				case "certificate":
					r.transportErr = &tls.CertificateVerificationError{Err: errors.New("DECOY")}
					state, want = "open", "certificate not trusted"
				case "dial":
					r.transportErr = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("DECOY")}
					state, want = "open", "connection failed"
				case "reset":
					r.transportErr = syscall.ECONNRESET
					state = "open"
				case "read":
					r.bodyErr = errors.New("DECOY")
				case "decode":
					r.replies[0] = `{"request":{"raised_at":"DECOY"}}`
				case "redirect":
					r.status = 307
					state, want = "open", "HTTP 307"
				case "damaged":
					r.replies[0] = `{"request":{"rendered":{"text":"DECOY"}}}`
					want = "damaged reply"
				case "pipe":
					r.writer = inboxFault{}
					want = "cannot write reply"
				}
				r.check(t, 1, state, "POST", append(inboxArgs(verb), "--repo=acme/app", "--yes")...)
				inboxContains(t, r.diag.String(), uncertain, "Inspect history for acme/app", want)
				if r.out.Len() != 0 || strings.Contains(r.diag.String(), "confirmed=") {
					t.Error("uncertain reply reported success")
				}
			})
		}
	}
}

func TestInboxRedirects(t *testing.T) {
	f := loadInbox(t)
	for _, verb := range []string{"answer", "dismiss"} {
		for _, tty := range []bool{false, true} {
			for _, status := range []int{301, 302, 303, 307, 308} {
				t.Run(fmt.Sprintf("%s/%t/%d", verb, tty, status), func(t *testing.T) {
					r := newInboxRun(t, inboxPair(f, verb, tty)...)
					r.inTTY, r.outTTY, r.status = tty, tty, status
					want := "POST"
					if tty {
						want = "GET POST"
					}
					r.check(t, 1, "open", want, append(inboxArgs(verb), "--repo=acme/app", "--yes")...)
					r.checkHeader(t, tty)
					inboxContains(t, r.diag.String(), fmt.Sprintf("HTTP %d", status), uncertain)
					if strings.Contains(r.out.String()+r.diag.String(), "confirmed=") || strings.Contains(r.out.String(), "Outcome:") || !tty && r.out.Len() != 0 {
						t.Error("accepted redirected receipt")
					}
				})
			}
		}
	}
}
