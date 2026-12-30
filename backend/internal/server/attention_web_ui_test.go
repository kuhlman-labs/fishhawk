package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// TestAttention_WebUISession shares the reply bodies with request.test.tsx.
// Only the confirmation value differs from the CLI's fixture.
func TestAttention_WebUISession(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire/captain_request_inbox.json"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Header struct{ Name string } `json:"confirmation_header"`
		Bodies map[string]string     `json:"bodies"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Header.Name != "X-Fishhawk-Confirmation" || CSRFHeaderName != "X-CSRF-Token" {
		t.Fatal("session header names changed")
	}
	for _, tc := range []struct {
		body, state string
		confirmed   bool
	}{
		{"key", "answered", true}, {"key_reason", "answered", true},
		{"other", "answered", true}, {"other_reason", "answered", true},
		{"done", "done", true}, {"done_reason", "done", true}, {"declined", "declined", true},
		{"dismiss", "dismissed", true}, {"dismiss_note", "dismissed", true},
		{"dismiss_elsewhere", "dismissed", true}, {"dismiss_misaddressed", "dismissed", true},
		{"key", "answered", false}, {"dismiss", "dismissed", false},
	} {
		name := tc.body
		if !tc.confirmed {
			name += "_unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			testWebUIReply(t, wire.Bodies[tc.body], tc.state, tc.confirmed, "github:alice")
		})
	}
	t.Run("different_raiser", func(t *testing.T) {
		testWebUIReply(t, wire.Bodies["key"], "answered", true, "github:bob")
	})
}

func testWebUIReply(t *testing.T, body, state string, confirmed bool, raiser string) {
	const repo = "group/team/app"
	const actor = "github:alice"
	f := newCRPG(t, captainrequest.Limits{}, nil, func(c *Config, pool *pgxpool.Pool) {
		c.AuthRepo = auth.NewPostgresRepository(pool)
	})
	_, session, err := f.srv.cfg.AuthRepo.SignIn(t.Context(), "github", auth.GitHubProfile{ID: 4343, Login: "alice"}, f.account)
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := generateCSRFToken()
	if err != nil {
		t.Fatal(err)
	}
	handler := f.srv.Handler()
	serve := func(req *http.Request) *httptest.ResponseRecorder {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: session.PlainText})
		req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrf})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	get := func(path string) *httptest.ResponseRecorder {
		return serve(httptest.NewRequest(http.MethodGet, path, nil))
	}

	seq := f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, time.Now().UTC())
	raise := crDecision(repo, "Release?")
	if state == "done" || state == "declined" {
		raise = `{"kind":"action","repository":"group/team/app","step":"Check the tag"}`
	}
	raised := f.do(t, "raise", "", "", raise, f.bearer(raiser, crAllScopes...), nil)
	if raised.Code != http.StatusCreated {
		t.Fatal(raised.Body)
	}
	id := crRequestID(t, raised.Body.Bytes())
	path := "/v0/captain-requests/" + id
	query := "?repository=" + url.QueryEscape(repo)
	attention := func(open bool) {
		t.Helper()
		items := inboxMetadata(t, get("/v0/attention?limit=500"), false, false, false, 0).Items
		var request, reference bool
		for _, item := range items {
			if row, ok := item.Context.CaptainRequest.(map[string]any); ok {
				request = item.ID == "captain_request:"+id && row["repository"] == repo && row["id"] == id && row["state"] == "open"
			}
			if ref := item.Context.CrewEscalation; ref != nil {
				reference = ref.SentSequence == seq
			}
		}
		if !reference || request != open || len(items) != map[bool]int{true: 2, false: 1}[open] {
			t.Fatalf("attention (open=%v): %+v", open, items)
		}
	}
	detail := func(want string) map[string]any {
		t.Helper()
		w := get(path + query)
		row := inboxObject(t, w.Body.Bytes())
		if w.Code != http.StatusOK || row["id"] != id || row["repository"] != repo || row["state"] != want || string(f.chainState(t, repo, id)) != want {
			t.Fatalf("want %s in detail and folded state, got %d %s", want, w.Code, w.Body)
		}
		return row
	}
	attention(true)
	open := detail("open")
	if w := get(path + "?repository=acme%2Fapp"); w.Code != http.StatusNotFound || crCode(t, w) != "captain_request_not_found" {
		t.Fatalf("wrong qualifier: %d %s", w.Code, w.Body)
	}

	verb, field, category, opposite := "answer", "answer", "captain_request_answered", "captain_request_dismissed"
	if state == "dismissed" {
		verb, field, category, opposite = "dismiss", "dismissal", opposite, category
	}
	post := func(query, token string, confirm bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path+"/"+verb+query, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-CSRF-Token", token)
		}
		if confirm {
			req.Header.Set("X-Fishhawk-Confirmation", "web_ui")
		}
		return serve(req)
	}
	before, heads := f.total(t), f.crHeads(t)
	if raiser != actor {
		w := post("?repository=acme%2Fapp", csrf, true)
		if w.Code != http.StatusNotFound || crCode(t, w) != "captain_request_not_found" || !reflect.DeepEqual(heads, f.crHeads(t)) {
			t.Fatalf("wrong repository POST: %d %s, want 404 and unchanged heads", w.Code, w.Body)
		}
	}
	if confirmed {
		mismatch, err := generateCSRFToken()
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{"", mismatch} {
			w := post(query, token, true)
			if w.Code != http.StatusForbidden || crCode(t, w) != "csrf_required" {
				t.Fatalf("%s CSRF (missing=%v): %d %s", verb, token == "", w.Code, w.Body)
			}
			if !reflect.DeepEqual(heads, f.crHeads(t)) || !reflect.DeepEqual(open, detail("open")) {
				t.Fatal("CSRF refusal changed chain, projection or detail")
			}
		}
	}

	w := post(query, csrf, confirmed)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", verb, w.Code, crCode(t, w))
	}
	receipt := inboxObject(t, w.Body.Bytes())
	closed := detail(state)
	attention(false)
	if f.total(t) != before+1 || f.count(t, category) != 1 || f.count(t, opposite) != 0 {
		t.Fatalf("expected exactly one %s and no %s", category, opposite)
	}
	parsed, err := captainrequest.ParseID(id)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	err = f.pool.QueryRow(t.Context(), `SELECT payload FROM audit_entries
		WHERE category=$1 AND actor_subject=$2 AND actor_kind='user'
		AND payload->>'repository'=$3 AND payload->>'kind'=$4 AND payload->>'number'=$5`,
		category, actor, repo, string(parsed.Kind), fmt.Sprint(parsed.Number)).Scan(&stored)
	if err != nil {
		t.Fatal(err)
	}
	want := inboxObject(t, []byte(body))
	want["repository"], want["kind"], want["number"] = repo, string(parsed.Kind), float64(parsed.Number)
	want["credential_kind"], want["confirmed"] = "session", confirmed
	want["flags"] = map[string]any{"answered_by_raiser": raiser == actor, "non_session_credential": false, "not_sitting_captain": true}
	if verb == "dismiss" {
		want["route"] = "dismiss"
	}
	for source, got := range map[string]any{"receipt": receipt[field], "detail": closed[field], "stored": stored} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s: got %v, want %v", verb, source, got, want)
		}
	}
	if receipt["state"] != state || receipt["closed_by"] != actor || closed["closed_by"] != actor {
		t.Errorf("unexpected closure: %v", receipt)
	}
	heads = f.crHeads(t)
	if repeat := post(query, csrf, confirmed); repeat.Code != http.StatusConflict || crCode(t, repeat) != "captain_request_closed" {
		t.Fatalf("repeat: %d %s", repeat.Code, repeat.Body)
	}
	if !reflect.DeepEqual(heads, f.crHeads(t)) || !reflect.DeepEqual(closed, detail(state)) {
		t.Fatal("repeat changed chain, projection or detail")
	}
}
