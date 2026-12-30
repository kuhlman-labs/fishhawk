package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const allStopVerbRepo = "acme/frozen"

// serveAllStop calls one /v0/all-stop handler with id stamped on the request.
func serveAllStop(t *testing.T, s *Server, method, target, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	switch {
	case method == http.MethodGet:
		s.handleGetAllStop(w, req)
	case strings.HasSuffix(target, "/engage"):
		s.handleAllStopEngage(w, req)
	case strings.HasSuffix(target, "/release"):
		s.handleAllStopRelease(w, req)
	default:
		t.Fatalf("no all-stop handler for %s %s", method, target)
	}
	return w
}

func allStopHuman(subject, account string) Identity {
	return Identity{Subject: subject, TokenID: "tok-" + subject, AccountID: account, Scopes: []string{"read:runs", "write:runs"}}
}

// allStopSession is a browser session in account, bound to repoRuleUserID.
func allStopSession(subject, account string) Identity {
	id := *repoRuleSession(subject)
	id.AccountID = account
	return id
}

func engageBody(repo, reason string) string {
	return `{"repo":"` + repo + `","reason":"` + reason + `"}`
}

func releaseBody(repo, stopID string) string {
	return `{"repo":"` + repo + `","stop_id":"` + stopID + `","acknowledgment":"ack: understood"}`
}

func allStopErrCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	return env.Error.Code
}

func allStopEntryCount(f *fakeAllStopStore) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.entries)
}

func allStopEngagedIn(t *testing.T, store AllStopStore, scope *uuid.UUID, repo string) []allstop.Stop {
	t.Helper()
	st, err := store.ReadAdmission(context.Background(), allstop.AdmissionScope{AccountID: scope, Repo: repo})
	if err != nil {
		t.Fatalf("admission read: %v", err)
	}
	return st.Engaged
}

func newAllStopVerbServer(t *testing.T) (*Server, *fakeAllStopStore) {
	t.Helper()
	fake := newFakeAllStopStore()
	return New(Config{Addr: "127.0.0.1:0", AllStopStore: fake}), fake
}

// --- the credential ladder --------------------------------------------------

// TestAllStopEngage_RunBoundTokenRefused / TestAllStopRelease_RunBoundTokenRefused:
// an mcp:run: identity holding write:runs BY CONSTRUCTION is refused 403
// run_token_forbidden, and the store holds no new row.
func TestAllStopVerbs_RunBoundTokenRefused(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	before := allStopEntryCount(fake)
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t", Scopes: []string{"read:runs", "write:runs"}}
	for _, tc := range []struct{ path, body string }{
		{"/v0/all-stop/engage", engageBody(allStopVerbRepo, "x")},
		{"/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID)},
	} {
		w := serveAllStop(t, s, http.MethodPost, tc.path, tc.body, runBound)
		if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "run_token_forbidden" {
			t.Fatalf("%s = %d %s; want 403 run_token_forbidden", tc.path, w.Code, w.Body.String())
		}
	}
	if n := allStopEntryCount(fake); n != before {
		t.Fatalf("store rows = %d, want %d (nothing written)", n, before)
	}
	if got := allStopEngagedIn(t, fake, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("engaged = %d, want the seeded stop only", len(got))
	}
}

// TestAllStopGet_RunBoundRefusedBySubjectPrefix (R6): 'mcp:run:garbage'
// holding read:runs is refused by the prefix, not by a parseable run id.
func TestAllStopGet_RunBoundRefusedBySubjectPrefix(t *testing.T) {
	s, _ := newAllStopVerbServer(t)
	w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "",
		Identity{Subject: "mcp:run:garbage", TokenID: "t", Scopes: []string{"read:runs"}})
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "run_token_forbidden" {
		t.Fatalf("GET = %d %s; want 403 run_token_forbidden", w.Code, w.Body.String())
	}
}

// TestAllStopVerbs_AgentSubjectsRefused: operator-agent, first-officer
// seat, host-dispatcher and watch-seat subjects holding write:runs are 403
// all_stop_agent_forbidden on engage AND on release (of an engaged stop),
// and nothing lands.
func TestAllStopVerbs_AgentSubjectsRefused(t *testing.T) {
	for _, subject := range []string{
		"operator-agent/operator-role-v0",
		"first_officer/campaign/" + uuid.NewString(),
		"host-dispatcher/" + uuid.NewString(),
		"watch/" + allStopVerbRepo,
	} {
		t.Run(subject, func(t *testing.T) {
			s, fake := newAllStopVerbServer(t)
			w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "x"), allStopHuman(subject, ""))
			if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_agent_forbidden" {
				t.Fatalf("engage = %d %s; want 403 all_stop_agent_forbidden", w.Code, w.Body.String())
			}
			if n := allStopEntryCount(fake); n != 0 {
				t.Fatalf("store rows = %d, want 0", n)
			}
			stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
			w = serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman(subject, ""))
			if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_agent_forbidden" {
				t.Fatalf("release = %d %s; want 403 all_stop_agent_forbidden", w.Code, w.Body.String())
			}
			if n := allStopEntryCount(fake); n != 1 {
				t.Fatalf("store rows = %d, want only the seeded engage", n)
			}
		})
	}
}

// TestAllStopVerbs_CookieSessionWithoutAccountRefused: a cookie identity
// (SessionID set, TokenID empty, AccountID empty) is 403 account_unresolved
// on engage and on release, though each call is otherwise admissible (the
// release caller owns the stop).
func TestAllStopVerbs_CookieSessionWithoutAccountRefused(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:cookie", "maintenance")
	before := allStopEntryCount(fake)
	cookie := Identity{Subject: "github:cookie", SessionID: "sess-1"}
	for _, tc := range []struct{ path, body string }{
		{"/v0/all-stop/engage", engageBody(allStopVerbRepo, "x")},
		{"/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID)},
	} {
		w := serveAllStop(t, s, http.MethodPost, tc.path, tc.body, cookie)
		if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "account_unresolved" {
			t.Fatalf("%s = %d %s; want 403 account_unresolved", tc.path, w.Code, w.Body.String())
		}
	}
	if n := allStopEntryCount(fake); n != before {
		t.Fatalf("store rows = %d, want %d", n, before)
	}
}

// TestAllStopVerbs_AnonymousIs401: requireWriteScope answers an anonymous
// caller before anything else.
func TestAllStopVerbs_AnonymousIs401(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "x"), Identity{})
	if w.Code != http.StatusUnauthorized || allStopEntryCount(fake) != 0 {
		t.Fatalf("anonymous engage = %d %s rows=%d; want 401 and no row", w.Code, w.Body.String(), allStopEntryCount(fake))
	}
}

// --- engage -----------------------------------------------------------------

// TestAllStopEngage_AnyHumanCredentialEngages (V2): a caller in another
// account with no relation to the repository (Related false) engages; the
// stop is recorded in the engager's partition.
func TestAllStopEngage_AnyHumanCredentialEngages(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	fake.related = false
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "host restart"),
		allStopHuman("github:foreign", allStopAccountB.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("engage = %d %s; want 200", w.Code, w.Body.String())
	}
	var body allStopVerbResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Frozen || body.Stop.StopID == "" || body.Stop.Reason != "host restart" || body.AuditSequence == 0 {
		t.Fatalf("body = %+v; want frozen with the stop and its reason", body)
	}
	got := allStopEngagedIn(t, fake, uuidPtr(allStopAccountB), allStopVerbRepo)
	if len(got) != 1 || !allstop.SamePartition(got[0].Partition, uuidPtr(allStopAccountB)) {
		t.Fatalf("engaged = %+v; want one stop in partition B", got)
	}
}

func TestAllStopEngage_Validation(t *testing.T) {
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	for name, tc := range map[string]struct{ body, field string }{
		"unknown key": {`{"repo":"` + allStopVerbRepo + `","reason":"r","extra":1}`, ""},
		"bad repo":    {`{"repo":"nope","reason":"r"}`, "repo"},
		"empty":       {`{"repo":"` + allStopVerbRepo + `","reason":"   "}`, "reason"},
		"too long":    {`{"repo":"` + allStopVerbRepo + `","reason":"` + strings.Repeat("a", 1001) + `"}`, "reason"},
		"past expiry": {`{"repo":"` + allStopVerbRepo + `","reason":"r","expires_at":"` + past + `"}`, "expires_at"},
	} {
		t.Run(name, func(t *testing.T) {
			s, fake := newAllStopVerbServer(t)
			w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", tc.body, allStopHuman("github:h", ""))
			if w.Code != http.StatusBadRequest || allStopErrCode(t, w) != "validation_failed" {
				t.Fatalf("= %d %s; want 400 validation_failed", w.Code, w.Body.String())
			}
			if tc.field != "" && !strings.Contains(w.Body.String(), `"field":"`+tc.field+`"`) {
				t.Fatalf("details.field missing %q: %s", tc.field, w.Body.String())
			}
			if allStopEntryCount(fake) != 0 {
				t.Fatal("a refused engage wrote a row")
			}
		})
	}
}

// requireAllStopUnconfirmed asserts act's 503: the shared code, act's own text,
// the repository, and neither the admission points' text nor the logged cause.
func requireAllStopUnconfirmed(t *testing.T, w *httptest.ResponseRecorder, act allStopAct, cause string) {
	t.Helper()
	code, details := decodeAllStopError(t, w)
	if w.Code != http.StatusServiceUnavailable || code != allStopUnavailableCode || details["repo"] != allStopVerbRepo {
		t.Fatalf("%s = %d %s; want 503 %s naming the repo", act, w.Code, w.Body.String(), allStopUnavailableCode)
	}
	want := map[allStopAct][]string{
		allStopActStatus:  {"it is unknown whether this repository is stopped", "Retry", "read the backend log", "do not rely on a stop"},
		allStopActEngage:  {"could not be confirmed", "do not assume that this repository is stopped", "action=status", "may already be in force", "Read the status", "Engaging again is safe", "second stop", "Each needs its own release", "the stop is still unconfirmed"},
		allStopActRelease: {"could not be confirmed", "do not assume that the all stop is released", "action=status", "may already be in force", "Read the status", "release again", "one stop_id never releases another stop", "the release is still unconfirmed"},
	}[act]
	for _, text := range want {
		if !strings.Contains(w.Body.String(), text) {
			t.Errorf("%s 503 = %s; want it to contain %q", act, w.Body.String(), text)
		}
	}
	if strings.Contains(w.Body.String(), "nothing is admitted") {
		t.Errorf("%s 503 carries the admission points' text: %s", act, w.Body.String())
	}
	if cause != "" && strings.Contains(w.Body.String(), cause) {
		t.Errorf("%s 503 renders its cause: %s", act, w.Body.String())
	}
}

// allStopRelatedErrStore fails only Related, the release's partition check.
type allStopRelatedErrStore struct {
	AllStopStore
	err error
}

func (s allStopRelatedErrStore) Related(context.Context, *uuid.UUID, string) (bool, error) {
	return false, s.err
}

// TestAllStopVerbs_UnconfirmedText (#6631): every path on which engage or
// release answers 503 repository_all_stop_unavailable says that the act is
// unconfirmed and what to do, and logs the cause without rendering it.
// Counterfactual: any path back on writeRepositoryAllStopUnavailable is RED.
func TestAllStopVerbs_UnconfirmedText(t *testing.T) {
	const cause = "SECRET-dsn-detail"
	owner, other := allStopHuman("github:owner", ""), allStopHuman("github:other", "")
	for name, tc := range map[string]struct {
		act    allStopAct
		id     Identity
		fail   func(*Server, *fakeAllStopStore)
		logged string
	}{
		"engage, no store":          {allStopActEngage, owner, func(s *Server, _ *fakeAllStopStore) { s.cfg.AllStopStore = nil }, errAllStopStoreMissing.Error()},
		"engage, apply fails":       {allStopActEngage, owner, func(_ *Server, f *fakeAllStopStore) { f.applyErr = errors.New(cause) }, cause},
		"release, no store":         {allStopActRelease, owner, func(s *Server, _ *fakeAllStopStore) { s.cfg.AllStopStore = nil }, errAllStopStoreMissing.Error()},
		"release, admission read":   {allStopActRelease, owner, func(_ *Server, f *fakeAllStopStore) { f.readErr = errors.New(cause) }, cause},
		"release, authority unread": {allStopActRelease, other, func(*Server, *fakeAllStopStore) {}, errAllStopCaptainUnavailable.Error()},
		"release, apply fails":      {allStopActRelease, owner, func(_ *Server, f *fakeAllStopStore) { f.applyErr = errors.New(cause) }, cause},
	} {
		t.Run(name, func(t *testing.T) {
			s, fake := newAllStopVerbServer(t)
			var logs bytes.Buffer
			s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
			tc.fail(s, fake)
			body := engageBody(allStopVerbRepo, "x")
			if tc.act == allStopActRelease {
				body = releaseBody(allStopVerbRepo, stop.StopID)
			}
			w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/"+string(tc.act), body, tc.id)
			requireAllStopUnconfirmed(t, w, tc.act, tc.logged)
			// The cause sits on the answer's own record, the one that carries
			// error_ref, not on a line of its own.
			var found bool
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				_, hasRef := rec["error_ref"]
				if rec["code"] == allStopUnavailableCode && rec["cause"] == tc.logged && hasRef {
					found = true
				}
			}
			if !found {
				t.Errorf("log = %s; want the answer's record with the cause %q", logs.String(), tc.logged)
			}
		})
	}
}

// TestAllStopRelease_PartitionCheckUnreadable503 (#6631): the release's
// partition check of a captain seated by a trivial claim fails to read.
func TestAllStopRelease_PartitionCheckUnreadable503(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedEntry(t, captain.CategoryClaimed, map[string]any{"repo": allStopVerbRepo, "subject": "github:ucap",
		"identity_verified": captain.IdentityVerified("github:ucap"), "claim_verified": false})
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	f.srv.cfg.AllStopStore = allStopRelatedErrStore{AllStopStore: f.srv.cfg.AllStopStore, err: errors.New("SECRET-dsn-detail")}
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:ucap", ""))
	requireAllStopUnconfirmed(t, w, allStopActRelease, "SECRET-dsn-detail")
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("stop not kept: %+v", got)
	}
}

// TestAllStopVerbs_NoStoreAndApplyError503: no store wired, and a store write
// failure, answer 503 repository_all_stop_unavailable.
func TestAllStopVerbs_NoStoreAndApplyError503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "x"), allStopHuman("github:h", ""))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != allStopUnavailableCode {
		t.Fatalf("no store engage = %d %s", w.Code, w.Body.String())
	}
	s2, fake := newAllStopVerbServer(t)
	fake.applyErr = context.DeadlineExceeded
	w = serveAllStop(t, s2, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "x"), allStopHuman("github:h", ""))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != allStopUnavailableCode {
		t.Fatalf("apply error engage = %d %s", w.Code, w.Body.String())
	}
}

// --- release (in-memory) ----------------------------------------------------

// TestAllStopRelease_OwnerReleases: the engager releases its own stop; the
// stop clears, the notice is addressed to it, and with no merge queue wired
// queue_resume_started is false.
func TestAllStopRelease_OwnerReleases(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:owner", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("release = %d %s", w.Code, w.Body.String())
	}
	var body allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Frozen || body.ReleaseBasis != string(allstop.BasisOwner) || body.NoticeTo != "github:owner" ||
		body.StopReason != "maintenance" || body.Acknowledgment != "ack: understood" ||
		body.QueueResumeStarted == nil || *body.QueueResumeStarted || body.CrossPartition == nil || *body.CrossPartition {
		t.Fatalf("body = %s", w.Body.String())
	}
	if got := allStopEngagedIn(t, fake, nil, allStopVerbRepo); len(got) != 0 {
		t.Fatalf("still engaged: %+v", got)
	}
	// The engager's GET lists the notice; another subject's does not.
	g := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:owner", ""))
	if !strings.Contains(g.Body.String(), `"acknowledgment":"ack: understood"`) {
		t.Fatalf("owner GET lacks the notice: %s", g.Body.String())
	}
	g = serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:third", ""))
	if strings.Contains(g.Body.String(), "ack: understood") {
		t.Fatalf("third subject's GET lists the notice: %s", g.Body.String())
	}
}

// TestAllStopRelease_CaptainBasisUnavailable503 (V3): a non-owner release
// whose captain basis cannot be read answers 503
// repository_all_stop_unavailable, never 403, and the stop stays engaged.
func TestAllStopRelease_CaptainBasisUnavailable503(t *testing.T) {
	s, fake := newAllStopVerbServer(t) // no CaptainStore: captainBasisUnavailable
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:other", ""))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != allStopUnavailableCode {
		t.Fatalf("release = %d %s; want 503 %s", w.Code, w.Body.String(), allStopUnavailableCode)
	}
	if got := allStopEngagedIn(t, fake, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("engaged = %d, want the stop kept", len(got))
	}
}

// TestAllStopRelease_UnrelatedTenantedPartitionNotFound: a stop in A does not
// bind a caller in B; the release is 404 (the same answer as an unknown
// stop) and the stop stays listed for A.
func TestAllStopRelease_UnrelatedTenantedPartitionNotFound(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	stop := engageAllStopForTest(t, fake, uuidPtr(allStopAccountA), allStopVerbRepo, "github:owner", "maintenance")
	for _, stopID := range []string{stop.StopID, uuid.NewString()} {
		w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stopID), allStopHuman("github:owner", allStopAccountB.String()))
		if w.Code != http.StatusNotFound || allStopErrCode(t, w) != "all_stop_not_found" {
			t.Fatalf("release %s = %d %s; want 404", stopID, w.Code, w.Body.String())
		}
	}
	if got := allStopEngagedIn(t, fake, uuidPtr(allStopAccountA), allStopVerbRepo); len(got) != 1 {
		t.Fatalf("A's stop not kept: %+v", got)
	}
}

func TestAllStopRelease_AlreadyReleasedAndValidation(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	owner := allStopHuman("github:owner", "")
	if w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), owner); w.Code != 200 {
		t.Fatalf("first release = %d %s", w.Code, w.Body.String())
	}
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), owner)
	if w.Code != http.StatusConflict || allStopErrCode(t, w) != "all_stop_already_released" {
		t.Fatalf("second release = %d %s; want 409", w.Code, w.Body.String())
	}
	for name, body := range map[string]string{
		"bad stop id": `{"repo":"` + allStopVerbRepo + `","stop_id":"nope","acknowledgment":"a"}`,
		"empty ack":   `{"repo":"` + allStopVerbRepo + `","stop_id":"` + stop.StopID + `","acknowledgment":" "}`,
		"unknown key": `{"repo":"` + allStopVerbRepo + `","stop_id":"` + stop.StopID + `","acknowledgment":"a","x":1}`,
	} {
		w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", body, owner)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s; want 400", name, w.Code, w.Body.String())
		}
	}
}

// --- GET --------------------------------------------------------------------

// TestAllStopGet_FrozenAgreesWithAdmission: caller A sees A's, B's and the
// NULL stop (every stop binds the untenanted runs it can see), tagged; B's
// and the NULL stop's prose are withheld (only A's own partition renders
// prose to A, 8a1b4dd3).
func TestAllStopGet_FrozenAgreesWithAdmission(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	sa := engageAllStopForTest(t, fake, uuidPtr(allStopAccountA), allStopVerbRepo, "github:a", "RSN-A")
	sb := engageAllStopForTest(t, fake, uuidPtr(allStopAccountB), allStopVerbRepo, "github:b", "RSN-B")
	sn := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:n", "RSN-N")
	w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:caller", allStopAccountA.String()))
	if w.Code != 200 {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	var body allStopStatusResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if !body.Frozen || len(body.Stops) != 3 {
		t.Fatalf("body = %s; want frozen with 3 stops", w.Body.String())
	}
	tags := map[string]allStopVisibleStopPayload{}
	for _, st := range body.Stops {
		tags[st.StopID] = st
	}
	if !tags[sa.StopID].BindsAccount || !tags[sn.StopID].BindsAccount || tags[sb.StopID].BindsAccount {
		t.Fatalf("binds_account tags wrong: %s", w.Body.String())
	}
	if tags[sa.StopID].Reason != "RSN-A" || tags[sn.StopID].Reason != "" || tags[sb.StopID].Reason != "" ||
		strings.Contains(w.Body.String(), "github:b") || strings.Contains(w.Body.String(), "github:n") {
		t.Fatalf("prose render wrong: %s", w.Body.String())
	}
}

func TestAllStopGet_ValidationAndReadError(t *testing.T) {
	s, fake := newAllStopVerbServer(t)
	if w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo=bad", "", allStopHuman("github:h", "")); w.Code != http.StatusBadRequest {
		t.Fatalf("bad repo = %d", w.Code)
	}
	fake.readErr = context.DeadlineExceeded
	w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:h", ""))
	requireAllStopUnconfirmed(t, w, allStopActStatus, context.DeadlineExceeded.Error())
	s.cfg.AllStopStore = nil
	w = serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:h", ""))
	requireAllStopUnconfirmed(t, w, allStopActStatus, errAllStopStoreMissing.Error())
	// An account id that is no uuid has no partition to read.
	w = serveAllStop(t, New(Config{Addr: "127.0.0.1:0", AllStopStore: newFakeAllStopStore()}), http.MethodGet,
		"/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:h", "not-a-uuid"))
	requireAllStopUnconfirmed(t, w, allStopActStatus, "not-a-uuid")
}

// --- the audit feed withholding ----------------------------------------------

func allStopAuditServer(t *testing.T) *Server {
	t.Helper()
	au := audit.NewPostgresRepository(pgtest.NewPool(t))
	for cat, payload := range map[string]string{
		allstop.CategoryEngaged:   `{"repo":"` + allStopVerbRepo + `","reason":"` + allStopTestReason + `"}`,
		allstop.CategoryReleased:  `{"repo":"` + allStopVerbRepo + `","stop_reason":"` + allStopTestReason + `"}`,
		splitParentClosedCategory: `{"repo":"` + allStopVerbRepo + `"}`,
	} {
		if _, err := au.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
			Timestamp: time.Now().UTC(), Category: cat, Payload: json.RawMessage(payload),
		}); err != nil {
			t.Fatalf("seed %s: %v", cat, err)
		}
	}
	return New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
}

func listGlobalAuditAs(t *testing.T, s *Server, id Identity, query string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/audit"+query, nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleListGlobalAudit(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v0/audit = %d %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TestListGlobalAudit_RunBoundWithholdsAllStopRows and
// TestListGlobalAudit_AnonymousWithholdsAllStopRows (V4): both stop
// categories are withheld from a run-bound and from an anonymous caller,
// category-named read included; a human still sees them.
func TestListGlobalAudit_RunBoundWithholdsAllStopRows(t *testing.T) {
	s := allStopAuditServer(t)
	runBound := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t", Scopes: []string{"read:audit"}}
	for _, q := range []string{"", "?category=" + allstop.CategoryEngaged} {
		if got := listGlobalAuditAs(t, s, runBound, q); strings.Contains(got, "repository_all_stop") || strings.Contains(got, allStopTestReason) {
			t.Fatalf("run-bound read %q leaks stop rows: %s", q, got)
		}
	}
	human := allStopHuman("github:h", "")
	human.Scopes = append(human.Scopes, scopeGateViewRead)
	if got := listGlobalAuditAs(t, s, human, ""); !strings.Contains(got, allstop.CategoryEngaged) || !strings.Contains(got, allstop.CategoryReleased) {
		t.Fatalf("human read lacks stop rows: %s", got)
	}
}

func TestListGlobalAudit_AnonymousWithholdsAllStopRows(t *testing.T) {
	s := allStopAuditServer(t)
	for _, q := range []string{"", "?category=" + allstop.CategoryReleased} {
		got := listGlobalAuditAs(t, s, Identity{}, q)
		if strings.Contains(got, "repository_all_stop") || strings.Contains(got, allStopTestReason) {
			t.Fatalf("anonymous read %q leaks stop rows: %s", q, got)
		}
	}
	if got := listGlobalAuditAs(t, s, Identity{}, ""); !strings.Contains(got, splitParentClosedCategory) {
		t.Fatalf("anonymous read lost an unrelated row: %s", got)
	}
}

// --- release against postgres (captain tier) --------------------------------

type allStopPG struct {
	*captainPG
	store *allstop.Store
}

func newAllStopPG(t *testing.T, idp *fakeIdentityProvider) *allStopPG {
	t.Helper()
	cp := newCaptainPG(t, idp)
	store := allstop.NewStore(cp.pool)
	cp.srv.cfg.AllStopStore = store
	return &allStopPG{captainPG: cp, store: store}
}

// seedRuleIn is seedRule for a run in account.
func (f *allStopPG) seedRuleIn(t *testing.T, repo string, account *uuid.UUID, specBytes []byte) {
	t.Helper()
	f.seedRunIn(t, repo, account, nil)
	withRepoRule(f.srv, specBytes)
}

func (f *allStopPG) seedRunIn(t *testing.T, repo string, account *uuid.UUID, specBytes []byte) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'succeeded', 'local', $3, $4)`, uuid.New(), repo, specBytes, account); err != nil {
		t.Fatalf("seed run: %v", err)
	}
}

func (f *allStopPG) seedCampaignIn(t *testing.T, repo string, account *uuid.UUID) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO campaigns (id, repo, epic_ref, state, account_id) VALUES ($1, $2, 'issue:1', 'running', $3)`,
		uuid.New(), repo, account); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
}

func (f *allStopPG) seedAccount(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, "acct-"+id.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}
}

// TestAllStopRelease_NonOwnerNonCaptainRefused: the default branch's rule
// declares min_permission admin, the identity resolver rejects the caller,
// and no captain is seated: 403 all_stop_release_forbidden with next_step
// and release_by, and the stop is still listed.
func TestAllStopRelease_NonOwnerNonCaptainRefused(t *testing.T) {
	f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
	f.seedRule(t, allStopVerbRepo, captainApprovalSpec([2]string{"admin", ""}))
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopSession("github:other", allStopAccountA.String()))
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" ||
		!strings.Contains(w.Body.String(), `"next_step":"fishhawk_all_stop"`) || !strings.Contains(w.Body.String(), `"release_by"`) ||
		!strings.Contains(w.Body.String(), `"predicate_basis":"min_permission:admin"`) {
		t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("stop not kept: %+v", got)
	}
}

// TestAllStopRelease_SittingCaptainReleases: the sitting captain of the
// untenanted partition releases an account-A stop (bound side):
// basis captain, cross_partition true, the row lands in A.
func TestAllStopRelease_SittingCaptainReleases(t *testing.T) {
	f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
	f.seedAccount(t, allStopAccountA)
	f.seedRule(t, allStopVerbRepo, captainApprovalSpec([2]string{"admin", ""}))
	f.seedCaptain(t, allStopVerbRepo, "github:cap")
	stop := engageAllStopForTest(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:cap", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("release = %d %s", w.Code, w.Body.String())
	}
	var body allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.ReleaseBasis != string(allstop.BasisCaptain) || body.CrossPartition == nil || !*body.CrossPartition {
		t.Fatalf("body = %s; want captain, cross_partition", w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo); len(got) != 0 {
		t.Fatalf("A's stop still engaged: %+v", got)
	}
}

// TestAllStopRelease_TrivialPredicateRecordedUnverified: an untenanted
// caller meeting a trivial predicate releases, recorded identity_verified
// false on the read-back row.
func TestAllStopRelease_TrivialPredicateRecordedUnverified(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedRule(t, allStopVerbRepo, trivialSpec)
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:other", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("release = %d %s", w.Code, w.Body.String())
	}
	var raw []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT payload FROM audit_entries WHERE category = $1 AND payload->>'stop_id' = $2`,
		allstop.CategoryReleased, stop.StopID).Scan(&raw); err != nil {
		t.Fatalf("read release row: %v", err)
	}
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	if p["identity_verified"] != false || p["release_basis"] != string(allstop.BasisStrictestGatePredicate) || p["notice_to"] != "github:owner" {
		t.Fatalf("release row = %v; want strictest_gate_predicate, identity_verified false, notice_to the owner", p)
	}
}

// TestAllStopRelease_TrivialViaForeignNullRowRefused (V3): a NULL-partition
// stop; the caller is in B, which holds no run or campaign of the
// repository; the only run is untenanted and the rule is trivial, so B's PredicateUnverified rests on another partition's NULL-row visibility.
// 403 all_stop_release_forbidden and the stop stays engaged.
func TestAllStopRelease_TrivialViaForeignNullRowRefused(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedAccount(t, allStopAccountB)
	f.seedRule(t, allStopVerbRepo, trivialSpec)
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:b", allStopAccountB.String()))
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
		t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("stop not kept: %+v", got)
	}
	// (a) Provenance, not existence (f9656585): B now holds a campaign of the
	// repository but still no run, so the run that links B to it is
	// still the NULL-partition one. Still refused.
	f.seedCampaignIn(t, allStopVerbRepo, uuidPtr(allStopAccountB))
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:b", allStopAccountB.String()))
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
		t.Fatalf("campaign-only release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("stop not kept after the campaign-only release: %+v", got)
	}
	// (c) Positive pin: once B holds its own run of the repository (the
	// newest run B can see), the same trivial claim rests on B's own
	// partition and counts.
	f.seedRuleIn(t, allStopVerbRepo, uuidPtr(allStopAccountB), trivialSpec)
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:b", allStopAccountB.String()))
	if w.Code != http.StatusOK {
		t.Fatalf("related release = %d %s; want 200", w.Code, w.Body.String())
	}
}

// TestAllStopVerbs_PostgresRoundTrip: engage, GET, a cross-partition release
// and GET through the handlers over a pgtest allstop.Store.
func TestAllStopVerbs_PostgresRoundTrip(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedAccount(t, allStopAccountA)
	f.seedCaptain(t, allStopVerbRepo, "github:cap")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "RT reason"), allStopHuman("github:a", allStopAccountA.String()))
	if w.Code != 200 {
		t.Fatalf("engage = %d %s", w.Code, w.Body.String())
	}
	var eng allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &eng)
	g := serveAllStop(t, f.srv, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:cap", ""))
	if !strings.Contains(g.Body.String(), eng.Stop.StopID) || !strings.Contains(g.Body.String(), `"frozen":true`) {
		t.Fatalf("GET after engage = %s", g.Body.String())
	}
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, eng.Stop.StopID), allStopHuman("github:cap", ""))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cross_partition":true`) {
		t.Fatalf("release = %d %s", w.Code, w.Body.String())
	}
	// Operator ruling (0e239873): the untenanted captain is not in A's
	// partition, yet its release just succeeded, so the 200 body carries the
	// stop's reason and the notice addressee.
	if !strings.Contains(w.Body.String(), `"stop_reason":"RT reason"`) || !strings.Contains(w.Body.String(), `"notice_to":"github:a"`) {
		t.Fatalf("cross-partition release body = %s; want stop_reason and notice_to", w.Body.String())
	}
	g = serveAllStop(t, f.srv, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", allStopHuman("github:a", allStopAccountA.String()))
	if !strings.Contains(g.Body.String(), `"frozen":false`) || !strings.Contains(g.Body.String(), `"releaser_subject":"github:cap"`) {
		t.Fatalf("engager GET after release = %s; want unfrozen with the notice", g.Body.String())
	}
}

// --- the queue resume (R2) --------------------------------------------------

// TestAllStopRelease_ResumesHeldQueueAdmission: engage over HTTP, a held
// entry stays held through one pump, the release pumps the base and the entry
// is admitted exactly once. No periodic pump runs in the test, so without
// the release handler's resume call the entry stays held.
// TestAllStopRelease_FirstOfTwoStopsKeepsQueueHeld is the two-stop leg.
func TestAllStopRelease_ResumesHeldQueueAdmission(t *testing.T) {
	f, fake := allStopQueueFixture(t)
	a := f.seed("a", "a0", []byte(mqeSpecYAML))
	f.gh.set(func() { f.gh.reviews[a.pr] = mqeApprovedBy("alice") })
	owner := allStopHuman("github:owner", "")
	engage := func(reason string) string {
		w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopTestBase.Repo, reason), owner)
		if w.Code != 200 {
			t.Fatalf("engage = %d %s", w.Code, w.Body.String())
		}
		var b allStopVerbResponse
		_ = json.Unmarshal(w.Body.Bytes(), &b)
		return b.Stop.StopID
	}
	release := func(stopID string) {
		w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopTestBase.Repo, stopID), owner)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"queue_resume_started":true`) {
			t.Fatalf("release = %d %s", w.Code, w.Body.String())
		}
		f.srv.bgMergeQueuePump.Wait()
	}
	first, second := engage("first"), engage("second")
	f.enqueueDirect(a, "a0")
	f.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	f.requireState(a, mergequeue.StateHeld, "")

	release(first)
	f.requireState(a, mergequeue.StateHeld, "")
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 0 {
		t.Fatalf("admitted under the remaining stop = %d, want 0", n)
	}

	release(second)
	f.requireState(a, mergequeue.StateLive, "")
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 1 {
		t.Fatalf("admitted rows = %d, want 1", n)
	}
	if got := allStopEngagedIn(t, fake, nil, allStopTestBase.Repo); len(got) != 0 {
		t.Fatalf("stops left: %+v", got)
	}

	// TestAllStopRelease_QueueResumeIdempotent: more resumes and a pump admit
	// nothing further.
	f.srv.resumeMergeQueueAfterAllStopRelease(context.Background(), allStopTestBase.Repo)
	f.srv.resumeMergeQueueAfterAllStopRelease(context.Background(), allStopTestBase.Repo)
	f.srv.bgMergeQueuePump.Wait()
	f.srv.pumpMergeCandidateQueue(context.Background(), allStopTestBase)
	if n := len(f.rows(a, CategoryMergeCandidateQueueAdmitted)); n != 1 {
		t.Fatalf("admitted rows after repeat resumes = %d, want 1", n)
	}
}

// --- the repository-visibility mirror (R6) -----------------------------------

// allStopMirrorServer wires a mirror that denies allStopVerbRepo to a member
// cookie session, the posture in which repo filtering applies.
func allStopMirrorServer(t *testing.T) (*Server, *fakeAllStopStore) {
	t.Helper()
	fake := newFakeAllStopStore()
	s := visibilityServer(newFakeRepoVisibility(map[string]bool{allStopVerbRepo: false}), nil)
	s.cfg.AllStopStore = fake
	return s, fake
}

// TestAllStopVerbs_NoRepoMirrorOnMutations (R6), a negative pin: the mirror
// denies the repository to the caller, yet engage and release answer 200
// (the mirror must never decide a mutation, repovisibility.go).
func TestAllStopVerbs_NoRepoMirrorOnMutations(t *testing.T) {
	s, fake := allStopMirrorServer(t)
	member := memberIdentity()
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "mirror"), member)
	if w.Code != http.StatusOK {
		t.Fatalf("engage under a denying mirror = %d %s; want 200", w.Code, w.Body.String())
	}
	var body allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	w = serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, body.Stop.StopID), member)
	if w.Code != http.StatusOK {
		t.Fatalf("release under a denying mirror = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := allStopEntryCount(fake); n != 2 {
		t.Fatalf("store rows = %d, want engage + release", n)
	}
}

// TestAllStopGet_VisibilityFiltered (R6): GET is the one verb the mirror
// gates; a denied repository answers 403 repo_forbidden and names no stop.
func TestAllStopGet_VisibilityFiltered(t *testing.T) {
	s, fake := allStopMirrorServer(t)
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", memberIdentity())
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "repo_forbidden" || strings.Contains(w.Body.String(), stop.StopID) {
		t.Fatalf("GET under a denying mirror = %d %s; want 403 repo_forbidden", w.Code, w.Body.String())
	}
}

// TestAllStopRelease_TrivialClaimCaptainViaForeignNullRowRefused (V3): the
// sitting captain of (B, repo) was seated by a trivial claim
// (claim_verified false), and B holds no run or campaign of the repository,
// so the claim rests on another partition's NULL-row visibility and does not
// count: 403 and the stop is kept. Once B holds its own run, the same seat
// releases with basis captain.
func TestAllStopRelease_TrivialClaimCaptainViaForeignNullRowRefused(t *testing.T) {
	f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
	f.seedAccount(t, allStopAccountB)
	f.seedRule(t, allStopVerbRepo, captainApprovalSpec([2]string{"admin", ""}))
	unverified := false
	raw, _ := json.Marshal(map[string]any{"repo": allStopVerbRepo, "subject": "github:bcap",
		"identity_verified": captain.IdentityVerified("github:bcap"), "claim_verified": unverified})
	kind, subject, acct := audit.ActorUser, "github:bcap", allStopAccountB
	if _, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: captain.CategoryClaimed, ActorKind: &kind, ActorSubject: &subject,
		Payload: raw, AccountID: &acct,
	}); err != nil {
		t.Fatalf("seed trivial claim: %v", err)
	}
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	caller := allStopHuman("github:bcap", allStopAccountB.String())
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
		t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
		t.Fatalf("stop not kept: %+v", got)
	}
	f.seedRuleIn(t, allStopVerbRepo, uuidPtr(allStopAccountB), captainApprovalSpec([2]string{"admin", ""}))
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"release_basis":"captain"`) {
		t.Fatalf("related captain release = %d %s; want 200 basis captain", w.Code, w.Body.String())
	}
}

// TestAllStopRelease_QueueResumeListErrorReportsFalse: when listing the
// merge-queue bases fails, the release still commits (200, the stop clears)
// and reports queue_resume_started false; the periodic pump is the backstop.
func TestAllStopRelease_QueueResumeListErrorReportsFalse(t *testing.T) {
	fake := newFakeAllStopStore()
	fs := &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) {
		return nil, context.DeadlineExceeded
	}}
	s := New(Config{Addr: "127.0.0.1:0", AllStopStore: fake, MergeQueue: fs})
	stop := engageAllStopForTest(t, fake, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:owner", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"queue_resume_started":false`) {
		t.Fatalf("release = %d %s; want 200 queue_resume_started false", w.Code, w.Body.String())
	}
	if fs.called("ActiveBases") != 1 {
		t.Fatalf("ActiveBases calls = %d, want 1", fs.called("ActiveBases"))
	}
	if got := allStopEngagedIn(t, fake, nil, allStopVerbRepo); len(got) != 0 {
		t.Fatalf("stop not released: %+v", got)
	}
}

// TestAllStopRelease_UntenantedTrivialViaTenantedRunRefused (c39e4b80): an
// untenanted caller's newest visible run spans every partition; the only run
// is account A's and its spec is trivial, so the caller's PredicateUnverified
// is derived from A's row and does not count: 403, A's stop stays engaged.
// Once the untenanted partition holds the newest run, the claim counts.
func TestAllStopRelease_UntenantedTrivialViaTenantedRunRefused(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedAccount(t, allStopAccountA)
	f.seedRuleIn(t, allStopVerbRepo, uuidPtr(allStopAccountA), trivialSpec)
	stop := engageAllStopForTest(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo, "github:owner", "maintenance")
	caller := allStopHuman("github:u", "")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
		t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo); len(got) != 1 {
		t.Fatalf("A's stop not kept: %+v", got)
	}
	f.seedRule(t, allStopVerbRepo, trivialSpec) // untenanted, newest
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusOK {
		t.Fatalf("own-partition trivial release = %d %s; want 200", w.Code, w.Body.String())
	}
}

// TestAllStopRelease_UntenantedTrivialClaimCaptainUnrelatedRefused
// (c39e4b80): the sitting captain of the untenanted partition was seated by
// a trivial claim and the untenanted partition holds no run or campaign of
// the repository (only account A does), so Store.Related, now run for the
// nil partition too, disqualifies it: 403. Once the untenanted partition
// holds a campaign, the seat releases with basis captain.
func TestAllStopRelease_UntenantedTrivialClaimCaptainUnrelatedRefused(t *testing.T) {
	f := newAllStopPG(t, nil)
	f.seedAccount(t, allStopAccountA)
	f.seedRuleIn(t, allStopVerbRepo, uuidPtr(allStopAccountA), trivialSpec)
	f.seedEntry(t, captain.CategoryClaimed, map[string]any{"repo": allStopVerbRepo, "subject": "github:ucap",
		"identity_verified": captain.IdentityVerified("github:ucap"), "claim_verified": false})
	stop := engageAllStopForTest(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo, "github:owner", "maintenance")
	caller := allStopHuman("github:ucap", "")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
		t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, uuidPtr(allStopAccountA), allStopVerbRepo); len(got) != 1 {
		t.Fatalf("A's stop not kept: %+v", got)
	}
	f.seedCampaignIn(t, allStopVerbRepo, nil)
	w = serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), caller)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"release_basis":"captain"`) {
		t.Fatalf("related captain release = %d %s; want 200 basis captain", w.Code, w.Body.String())
	}
}

// TestAllStopRelease_PredicateUnreadable503 (7cd24409, V3): a non-owner
// release whose strictest-gate predicate could not be READ (the run list
// failed, the default branch could not be read, or the identity resolver is
// unavailable) answers 503
// repository_all_stop_unavailable, not 403, and the stop stays engaged.
func TestAllStopRelease_PredicateUnreadable503(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) *allStopPG{
		"run list fails": func(t *testing.T) *allStopPG {
			f := newAllStopPG(t, nil)
			f.srv.cfg.RunRepo = &captainRunRepo{err: errors.New("db down")}
			return f
		},
		"identity resolver fails": func(t *testing.T) *allStopPG {
			f := newAllStopPG(t, &fakeIdentityProvider{permErr: errors.New("forge down")})
			f.seedRule(t, allStopVerbRepo, captainApprovalSpec([2]string{"admin", ""}))
			return f
		},
		"default branch read fails": func(t *testing.T) *allStopPG {
			f := newAllStopPG(t, nil)
			f.seedRule(t, allStopVerbRepo, trivialSpec)
			f.srv.readRepoRule = func(context.Context, string) ([]byte, string, error) { return nil, "", errors.New("forge down") }
			return f
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
			w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopSession("github:other", allStopAccountA.String()))
			if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != allStopUnavailableCode {
				t.Fatalf("release = %d %s; want 503 %s", w.Code, w.Body.String(), allStopUnavailableCode)
			}
			if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 1 {
				t.Fatalf("stop not kept: %+v", got)
			}
		})
	}
}

// TestAllStopRelease_AccountCaptainReleasesNullStop: the verified sitting
// captain of (A, repo) releases a NULL-partition stop (every stop binds the
// caller's admission scope's NULL rows): basis captain, cross_partition
// true, and the 200 body carries stop_reason and notice_to to the releaser
// (operator ruling 0e239873), though GET withholds the NULL stop's prose
// from the A caller.
func TestAllStopRelease_AccountCaptainReleasesNullStop(t *testing.T) {
	f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
	f.seedAccountCaptain(t, allStopAccountA, allStopVerbRepo, "github:acap")
	stop := engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:owner", "maintenance")
	w := serveAllStop(t, f.srv, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), allStopHuman("github:acap", allStopAccountA.String()))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"release_basis":"captain"`) || !strings.Contains(w.Body.String(), `"cross_partition":true`) {
		t.Fatalf("release = %d %s; want 200 basis captain, cross_partition", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"stop_reason":"maintenance"`) || !strings.Contains(w.Body.String(), `"notice_to":"github:owner"`) {
		t.Fatalf("release body = %s; want stop_reason and notice_to for the cross-partition releaser", w.Body.String())
	}
	if got := allStopEngagedIn(t, f.store, nil, allStopVerbRepo); len(got) != 0 {
		t.Fatalf("NULL stop still engaged: %+v", got)
	}
}

// allStopSeqRunRepo answers ListRuns call i with rows[i] (the last entry
// repeats), and fails call failAt (1-based; 0 never), recording each filter.
type allStopSeqRunRepo struct {
	run.BaseFake
	rows    []*run.Run
	failAt  int
	calls   int
	filters []run.ListRunsFilter
}

func (r *allStopSeqRunRepo) ListRuns(_ context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	r.calls++
	r.filters = append(r.filters, f)
	if r.calls == r.failAt {
		return nil, errors.New("db down")
	}
	i := r.calls - 1
	if i >= len(r.rows) {
		i = len(r.rows) - 1
	}
	return []*run.Run{r.rows[i]}, nil
}

// TestAllStopClassifyPredicate_ProvenancePinnedByBracketReads (1332dc8e):
// the release classifies through classifyRepoPredicate itself and pins the
// trivial predicate's provenance by reading the newest run before and after
// it. (a) A stable newest run reports its partition. (b) A newest run that
// changes across the classification is errAllStopNewestRunMoved (the release
// treats it as foreign), though both rows are the caller's own. (c) A failed
// bracketing read is undeterminable:list_runs_failed (503). (d) Every
// bracketing read uses the classification's own filter (a change to
// classifyRepoPredicate's read turns this RED).
func TestAllStopClassifyPredicate_ProvenancePinnedByBracketReads(t *testing.T) {
	trivial := captainApprovalSpec([2]string{})
	row := func(account *uuid.UUID) *run.Run {
		r := captainRunRow(nil)
		r.ID = uuid.New()
		if account != nil {
			r.AccountID = account.String()
		}
		return r
	}
	caller := allStopHuman("github:claimant", allStopAccountA.String())
	ctx := context.WithValue(context.Background(), ctxKeyIdentity, caller)
	a1, a2 := row(uuidPtr(allStopAccountA)), row(uuidPtr(allStopAccountA))

	stable := &allStopSeqRunRepo{rows: []*run.Run{a1}}
	s := withRepoRule(New(Config{RunRepo: stable}), trivial)
	got, basis, deriving, derr := s.allStopClassifyPredicate(ctx, captainUnitRepo, caller)
	if got != captain.PredicateTrivial || basis != captainTrivialBasis || derr != nil || !allstop.SamePartition(deriving, uuidPtr(allStopAccountA)) {
		t.Fatalf("stable = (%d, %q, %v, %v), want trivial from A", got, basis, deriving, derr)
	}
	if stable.calls != 3 {
		t.Fatalf("ListRuns calls = %d, want 3 (before, classification, after)", stable.calls)
	}
	for i, f := range stable.filters {
		if !reflect.DeepEqual(f, stable.filters[1]) {
			t.Fatalf("read %d filter = %+v, want the classification's own %+v", i, f, stable.filters[1])
		}
	}

	moved := &allStopSeqRunRepo{rows: []*run.Run{a1, a1, a2}}
	got, _, deriving, derr = withRepoRule(New(Config{RunRepo: moved}), trivial).allStopClassifyPredicate(ctx, captainUnitRepo, caller)
	if got != captain.PredicateTrivial || !errors.Is(derr, errAllStopNewestRunMoved) || deriving != nil {
		t.Fatalf("moved = (%d, %v, %v), want trivial with errAllStopNewestRunMoved", got, deriving, derr)
	}

	for _, failAt := range []int{1, 3} {
		failing := &allStopSeqRunRepo{rows: []*run.Run{a1}, failAt: failAt}
		got, basis, _, _ = withRepoRule(New(Config{RunRepo: failing}), trivial).allStopClassifyPredicate(ctx, captainUnitRepo, caller)
		if got != captain.PredicateUndeterminable || basis != "undeterminable:list_runs_failed" {
			t.Fatalf("bracket read %d failing = (%d, %q), want undeterminable:list_runs_failed", failAt, got, basis)
		}
	}
}

// TestAllStopRoutes_RegisteredOnRouter (b99ad3de): the three routes are
// reached through the real router (s.Handler()), not only by calling the
// handlers: each answers the handler's own anonymous refusal (401
// authentication_required), where an unregistered sibling path is the mux's
// 404 and a method the route does not register is 405.
func TestAllStopRoutes_RegisteredOnRouter(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", AllStopStore: newFakeAllStopStore()})
	serve := func(method, target, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
		return w
	}
	for _, tc := range []struct{ method, target, body string }{
		{http.MethodGet, "/v0/all-stop?repo=" + allStopVerbRepo, ""},
		{http.MethodPost, "/v0/all-stop/engage", engageBody(allStopVerbRepo, "x")},
		{http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, uuid.NewString())},
	} {
		w := serve(tc.method, tc.target, tc.body)
		if w.Code != http.StatusUnauthorized || allStopErrCode(t, w) != "authentication_required" {
			t.Fatalf("%s %s through the router = %d %s; want the handler's 401 authentication_required", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
	if w := serve(http.MethodPost, "/v0/all-stop/unknown", "{}"); w.Code != http.StatusNotFound {
		t.Fatalf("unregistered sibling = %d, want 404", w.Code)
	}
	if w := serve(http.MethodGet, "/v0/all-stop/engage", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on the engage route = %d, want 405", w.Code)
	}
}

// TestAllStop_EndToEnd_EngageMarkerRelease: two stops engaged through the
// engage verb freeze the host-dispatch marker; releasing ONE through the
// release verb leaves the marker answering 409 naming only the other, and
// releasing the second admits the stage (200 transitioned:true, dispatched).
func TestAllStop_EndToEnd_EngageMarkerRelease(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	owner := allStopHuman("github:owner", "")
	engage := func(reason string) string {
		w := serveAllStop(t, f.s, http.MethodPost, "/v0/all-stop/engage", engageBody("x/y", reason), owner)
		if w.Code != http.StatusOK {
			t.Fatalf("engage = %d %s", w.Code, w.Body.String())
		}
		var b allStopVerbResponse
		_ = json.Unmarshal(w.Body.Bytes(), &b)
		return b.Stop.StopID
	}
	release := func(stopID string) {
		w := serveAllStop(t, f.s, http.MethodPost, "/v0/all-stop/release", releaseBody("x/y", stopID), owner)
		if w.Code != http.StatusOK {
			t.Fatalf("release = %d %s", w.Code, w.Body.String())
		}
	}
	markerStops := func() []string {
		w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
		code, details := decodeAllStopError(t, w)
		if w.Code != http.StatusConflict || code != allStopCode {
			t.Fatalf("marker = %d %s; want 409 repository_all_stop", w.Code, w.Body.String())
		}
		return allStopStopIDs(t, details)
	}
	first, second := engage("first"), engage("second")
	if got := markerStops(); len(got) != 2 {
		t.Fatalf("marker stops = %v, want both", got)
	}
	release(first)
	if got := markerStops(); len(got) != 1 || got[0] != second {
		t.Fatalf("marker stops after releasing one = %v, want [%s]", got, second)
	}
	if got := f.stageState(t, st.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage reads %s under the remaining stop, want awaiting_host_dispatch", got)
	}
	release(second)
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusOK || !decodeHostDispatch(t, w).Transitioned {
		t.Fatalf("marker after both releases = %d %s; want 200 transitioned:true", w.Code, w.Body.String())
	}
	if got := f.stageState(t, st.ID); got != run.StageStateDispatched {
		t.Fatalf("stage reads %s after both releases, want dispatched", got)
	}
}

func TestAllStopVerbs_LeaseErrorMapping(t *testing.T) {
	s, _ := newAllStopVerbServer(t)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{errWatchAllStopCharterLease, http.StatusForbidden, "watch_all_stop_release_charter_lease"},
		{errCharterLeaseUnverifiable, http.StatusServiceUnavailable, "charter_lease_unverifiable"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v0/all-stop/release", nil)
			w := httptest.NewRecorder()
			private := fmt.Sprintf("private-account-%d lease-123 db-detail", tc.status)
			s.writeAllStopVerbError(w, r, allStopVerbRepo, allStopActRelease, fmt.Errorf("%s: %w", private, tc.err), "", nil)
			if w.Code != tc.status || allStopErrCode(t, w) != tc.code {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, tc.status, tc.code)
			}
			for _, detail := range strings.Fields(private) {
				if strings.Contains(w.Body.String(), detail) {
					t.Errorf("lease detail %q in response: %s", detail, w.Body)
				}
			}
		})
	}
}

// Shorten only the real Apply call. The handler retains a live request
// context for the error response, including its correlation reference.
type humanWaitStore struct {
	*allstop.Store
	err     error
	decided bool
}

func (s *humanWaitStore) Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error) {
	wait, cancel := context.WithTimeout(ctx, timescale.D(300*time.Millisecond))
	defer cancel()
	result, err := s.Store.Apply(wait, p, func(state allstop.State) (allstop.Event, error) {
		s.decided = true
		return decide(state)
	})
	s.err = err
	return result, err
}

func TestAllStopVerbs_HumanLockWait503(t *testing.T) {
	pool := pgtest.NewPool(t)
	store := allstop.NewStore(pool)
	owner := allStopHuman("github:owner", "")
	for _, act := range []allStopAct{allStopActEngage, allStopActRelease} {
		t.Run(string(act), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
			defer cancel()
			body := engageBody(allStopVerbRepo, "maintenance")
			if act == allStopActRelease {
				stop := engageAllStopForTest(t, store, nil, allStopVerbRepo, owner.Subject, "release target")
				body = releaseBody(allStopVerbRepo, stop.StopID)
			}
			wait := &humanWaitStore{Store: store}
			queue := &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) { return nil, nil }}
			s := New(Config{Addr: "127.0.0.1:0", AllStopStore: wait, MergeQueue: queue})
			handler := s.handleAllStopEngage
			if act == allStopActRelease {
				handler = s.handleAllStopRelease
			}
			post := func() *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(context.WithValue(ctx, ctxKeyIdentity, owner),
					http.MethodPost, "/v0/all-stop/"+string(act), strings.NewReader(body))
				w := httptest.NewRecorder()
				requestID(http.HandlerFunc(handler)).ServeHTTP(w, r)
				return w
			}
			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }()
			if err := allstop.LockRecord(ctx, holder, nil, allStopVerbRepo); err != nil {
				t.Fatal(err)
			}
			count := func() int {
				var n int
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM audit_entries WHERE category = ANY($1)", allstop.Categories()).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := count()
			w := post()
			requireAllStopUnconfirmed(t, w, act, "record lock")
			if !errors.Is(wait.err, context.DeadlineExceeded) || !strings.Contains(wait.err.Error(), "record lock") || wait.decided {
				t.Fatalf("expected a lock deadline before decide, got %v decided=%t", wait.err, wait.decided)
			}
			ref := w.Header().Get("X-Request-ID")
			if ref == "" || !strings.Contains(w.Body.String(), `"error_ref":"`+ref+`"`) ||
				strings.Contains(w.Body.String(), "deadline exceeded") || strings.Contains(w.Body.String(), "SQLSTATE") {
				t.Fatalf("missing reference or leaked database cause: %s", w.Body)
			}
			if err := holder.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if n := count(); n != before || queue.called("ActiveBases") != 0 {
				t.Fatalf("lock timeout wrote %d acts and resumed %d times", n-before, queue.called("ActiveBases"))
			}
			w = post()
			if w.Code != http.StatusOK || !wait.decided || count() != before+1 || (act == allStopActRelease && queue.called("ActiveBases") != 1) {
				t.Fatalf("unblocked %s: %d %s", act, w.Code, w.Body)
			}
		})
	}
}

func TestAllStopGet_ExpiredClock(t *testing.T) {
	s, store := newAllStopVerbServer(t)
	now := time.Date(2091, 4, 2, 3, 4, 5, 123000000, time.UTC)
	s.nowFunc = func() time.Time { return now }
	id := allStopHuman("github:owner", "")
	post := func(act allStopAct, body string) allStopVerbResponse {
		w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/"+string(act), body, id)
		var out allStopVerbResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", act, w.Code, w.Body)
		}
		return out
	}
	get := func(expired bool) {
		w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", id)
		var out allStopStatusResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.Frozen || len(out.Stops) != 1 || out.Stops[0].Expired != expired {
			t.Fatalf("GET at %v: %d %s, want frozen and expired=%t", now, w.Code, w.Body, expired)
		}
	}
	// Longer than the watch bound. A human may also omit expiry entirely.
	expiry := now.Add(48 * time.Hour)
	first := post(allStopActEngage, fmt.Sprintf(`{"repo":%q,"reason":"pause","expires_at":%q}`, allStopVerbRepo, expiry.Format(time.RFC3339Nano)))
	if !first.Stop.EngagedAt.Equal(now) || first.Stop.Expired || first.Stop.ExpiresAt == nil || !first.Stop.ExpiresAt.Equal(expiry) {
		t.Fatalf("engage at %v: %+v", now, first.Stop)
	}
	get(false)
	now = expiry
	get(true)
	second := post(allStopActEngage, engageBody(allStopVerbRepo, "second"))
	if len(second.Stops) != 2 || !second.Stops[0].Expired || second.Stop.Expired || second.Stop.ExpiresAt != nil {
		t.Fatalf("remaining stops at equality: %+v", second)
	}
	released := post(allStopActRelease, releaseBody(allStopVerbRepo, first.Stop.StopID))
	if !released.Stop.Expired || !released.Frozen || len(released.Stops) != 1 || released.Stops[0].Expired {
		t.Fatalf("release at equality: %+v", released)
	}
	state, err := store.Read(t.Context(), nil, allStopVerbRepo)
	if err != nil || len(state.Released) != 1 || !state.Released[0].ReleasedAt.Equal(now) {
		t.Fatalf("release stamp at %v: %+v, %v", now, state.Released, err)
	}
	w := httptest.NewRecorder()
	s.writeAllStopVerbError(w, httptest.NewRequest(http.MethodPost, "/v0/all-stop/engage", nil), allStopVerbRepo, allStopActEngage, allstop.ErrWatchExpiryTooFar, "", nil)
	code, details := decodeAllStopError(t, w)
	if want := now.Add(s.watchAllStopMaxExpiry()).Format(time.RFC3339Nano); code != "watch_all_stop_expiry_too_far" || details["latest_expires_at"] != want {
		t.Fatalf("expiry hint %s, want %s", w.Body, want)
	}
}
