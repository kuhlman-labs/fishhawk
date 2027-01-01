package server

// Slice 0 of #6198: the dispatch-hold projection is confined to the caller's
// visibility. Every fixture is seeded BY CONSTRUCTION: AccountID / Repo are
// set on the fake run rows directly, and the parent P's set row carries a
// unique reason marker and held_by github:hidden-holder. GET assertions are
// scoped to the dispatch_hold OBJECT plus the absence of the marker and the
// holder from the raw body. Since #6201 decomposed_from (P's id) is projected
// by the lineage viewer (run_lineage_redact.go, its arms in
// run_lineage_redact_test.go), so the #6201 arms below (seat verb, routed
// fault, own-hold delay_key) also assert P's uuid is absent from the raw body.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const (
	redactAcctA        = "00000000-0000-0000-0000-00000000aaa1"
	redactAcctB        = "00000000-0000-0000-0000-00000000bbb2"
	redactRepo         = "o/app"
	redactHiddenRepo   = "o/hidden"
	redactOtherRepo    = "o/other"
	redactReasonMarker = "redact-marker-7f3a1c"
	redactHolder       = "github:hidden-holder"
)

// redactFixture is fixture H: child C (account A, repo o/app, a pending
// host-dispatch plan stage) DecomposedFrom parent P, P held with the reason
// marker by github:hidden-holder.
type redactFixture struct {
	*runHoldFixture
	parent, child *run.Run
	stage         *run.Stage
}

// newRedactFixture seeds fixture H with P in (parentAcct, parentRepo). cfg,
// when non-nil, adjusts the server config before construction.
func newRedactFixture(t *testing.T, parentAcct, parentRepo string, cfg func(*Config)) *redactFixture {
	t.Helper()
	f := &redactFixture{runHoldFixture: newRunHoldFixture(t)}
	c := Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.aud}
	if cfg != nil {
		cfg(&c)
	}
	f.s = New(c)
	f.parent = f.rr.seedRun()
	f.child = f.childOf(f.parent.ID)
	f.rr.mu.Lock()
	f.parent.AccountID, f.parent.Repo = parentAcct, parentRepo
	f.child.AccountID, f.child.Repo = redactAcctA, redactRepo
	f.rr.mu.Unlock()
	f.stage = f.runHoldFixture.stage(f.child.ID, run.StageTypePlan, run.StageStatePending)
	f.aud.untilMergedSeedPayload(t, f.parent.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionSet, Reason: redactReasonMarker, Actor: redactHolder,
	})
	return f
}

// redactTokenA is an operator bearer token in account A (repo filter nil, so
// ownership is the only arm).
func redactTokenA() Identity {
	return Identity{Subject: "github:ops", TokenID: "tok-op", AccountID: redactAcctA, Scopes: []string{"read:runs", "write:runs"}}
}

// redactCookieA is a cookie session in account A (repo filter applies).
func redactCookieA() Identity {
	return Identity{Subject: "github:alice", UserID: "00000000-0000-0000-0000-0000000000a1",
		SessionID: "00000000-0000-0000-0000-0000000000a2", AccountID: redactAcctA}
}

// redactSeatA is the seat {A, o/app} and its watch identity.
func redactSeatA(t *testing.T) (Identity, watchseat.Seat) {
	t.Helper()
	subj, err := watchseat.SubjectFor(redactRepo)
	if err != nil {
		t.Fatal(err)
	}
	return Identity{Subject: subj, TokenID: "tok-seat", AccountID: redactAcctA, Scopes: []string{"read:runs"}},
		watchseat.Seat{ID: "seat-1", AccountID: redactAcctA, Repository: redactRepo}
}

func redactCtx(id Identity, seat *watchseat.Seat) func(*http.Request) *http.Request {
	return func(req *http.Request) *http.Request {
		ctx := context.WithValue(req.Context(), ctxKeyIdentity, id)
		return req.WithContext(withWatchSeat(ctx, seat))
	}
}

// getRunAs drives handleGetRun for runID with withID and returns the raw
// body and its dispatch_hold object (nil when absent).
func getRunAs(t *testing.T, s *Server, runID uuid.UUID, withID func(*http.Request) *http.Request) (string, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleGetRun(w, withID(req))
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	hold, ok := raw["dispatch_hold"]
	if !ok {
		return w.Body.String(), nil
	}
	var obj map[string]any
	if err := json.Unmarshal(hold, &obj); err != nil {
		t.Fatal(err)
	}
	return w.Body.String(), obj
}

// assertRedactedHold: the dispatch_hold object is exactly {held, inherited},
// both true, and the body carries neither the reason marker nor the holder.
func assertRedactedHold(t *testing.T, body string, hold map[string]any) {
	t.Helper()
	if hold == nil {
		t.Fatalf("dispatch_hold absent; a hidden ancestor's hold must still render (redacted): %s", body)
	}
	if got := sortedKeys(hold); !reflect.DeepEqual(got, []string{"held", "inherited"}) || hold["held"] != true || hold["inherited"] != true {
		t.Fatalf("dispatch_hold = %v (keys %v); want exactly {held:true, inherited:true}", hold, got)
	}
	assertNoHiddenText(t, body)
}

func assertNoHiddenText(t *testing.T, body string) {
	t.Helper()
	for _, leak := range []string{redactReasonMarker, redactHolder} {
		if strings.Contains(body, leak) {
			t.Fatalf("body carries the hidden ancestor's %q: %s", leak, body)
		}
	}
}

// assertFullInheritedHold: today's visible inherited shape naming P.
func assertFullInheritedHold(t *testing.T, hold map[string]any, parent uuid.UUID, reason, heldBy string) {
	t.Helper()
	if hold == nil {
		t.Fatal("dispatch_hold absent on a held run")
	}
	if _, ok := hold["held"]; ok {
		t.Fatalf("visible dispatch_hold carries the redacted shape's held key: %v", hold)
	}
	if hold["held_run_id"] != parent.String() || hold["inherited"] != true || hold["reason"] != reason || hold["held_by"] != heldBy {
		t.Fatalf("dispatch_hold = %v; want the full inherited hold naming %s", hold, parent)
	}
	for _, k := range []string{"held_at", "audit_sequence"} {
		if _, ok := hold[k]; !ok {
			t.Fatalf("visible dispatch_hold lacks %q: %v", k, hold)
		}
	}
}

// Account-hidden: a token caller in A reads C, whose parent P is in B.
func TestRunDispatchHoldRedaction_GetRunHiddenAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
	assertRedactedHold(t, body, hold)
}

// Repository-hidden (approval condition 5): a cookie session that owns the
// account but cannot read P's repository gets the redacted shape.
func TestRunDispatchHoldRedaction_GetRunHiddenRepoAncestor(t *testing.T) {
	vis := newFakeRepoVisibility(map[string]bool{redactRepo: true})
	f := newRedactFixture(t, redactAcctA, redactHiddenRepo, func(c *Config) {
		c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
		c.RepoVisibility = vis
	})
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactCookieA(), nil))
	assertRedactedHold(t, body, hold)
}

// Visibility fault (approval condition 5): a repository-visibility
// evaluation error, and a role-resolution error, each redact; the read
// still answers 200.
func TestRunDispatchHoldRedaction_GetRunVisibilityFaultRedacts(t *testing.T) {
	t.Run("evaluation error", func(t *testing.T) {
		f := newRedactFixture(t, redactAcctA, redactHiddenRepo, func(c *Config) {
			c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
			c.RepoVisibility = fakeErrOnRepoVisibility{allowed: redactRepo, failing: redactHiddenRepo}
		})
		body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactCookieA(), nil))
		assertRedactedHold(t, body, hold)
	})
	t.Run("role resolution error", func(t *testing.T) {
		f := newRedactFixture(t, redactAcctA, redactRepo, func(c *Config) {
			c.AccountRoles = fakeAccountRoles{err: errors.New("roles down")}
			c.RepoVisibility = newFakeRepoVisibility(map[string]bool{redactRepo: true})
		})
		body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactCookieA(), nil))
		assertRedactedHold(t, body, hold)
	})
}

// No over-redaction: P in the caller's account, and P untenanted, render the
// full inherited hold.
func TestRunDispatchHoldRedaction_GetRunVisibleAncestor(t *testing.T) {
	for _, acct := range []string{redactAcctA, ""} {
		t.Run("parent account "+acct, func(t *testing.T) {
			f := newRedactFixture(t, acct, redactRepo, nil)
			_, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
			assertFullInheritedHold(t, hold, f.parent.ID, redactReasonMarker, redactHolder)
		})
	}
}

// An OWN hold renders in full even when the run also has a hidden held
// ancestor (the walk stops at the run's own episode).
func TestRunDispatchHoldRedaction_GetRunOwnHoldUnchanged(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	f.aud.untilMergedSeedPayload(t, f.child.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionSet, Reason: "own reason", Actor: "github:own-holder",
	})
	_, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
	want := []string{"audit_sequence", "held_at", "held_by", "held_run_id", "inherited", "reason"}
	if got := sortedKeys(hold); !reflect.DeepEqual(got, want) {
		t.Fatalf("own dispatch_hold keys = %v, want today's %v", got, want)
	}
	if hold["held_run_id"] != f.child.ID.String() || hold["inherited"] != false || hold["reason"] != "own reason" || hold["held_by"] != "github:own-holder" {
		t.Fatalf("own dispatch_hold = %v", hold)
	}
}

// A run-bound reader of a VISIBLE inherited hold keeps today's blanked shape
// (reason "" and held_by "" present); of a HIDDEN one, the redacted shape.
func TestRunDispatchHoldRedaction_RunBoundCallerVisibleAncestorBlanked(t *testing.T) {
	f := newRedactFixture(t, redactAcctA, redactRepo, nil)
	runBound := Identity{Subject: "mcp:run:" + f.child.ID.String(), TokenID: "tok-run", AccountID: redactAcctA, Scopes: []string{"read:runs"}}
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(runBound, nil))
	assertFullInheritedHold(t, hold, f.parent.ID, "", "")
	assertNoHiddenText(t, body)
}

func TestRunDispatchHoldRedaction_RunBoundCallerHiddenAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	runBound := Identity{Subject: "mcp:run:" + f.child.ID.String(), TokenID: "tok-run", AccountID: redactAcctA, Scopes: []string{"read:runs"}}
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(runBound, nil))
	assertRedactedHold(t, body, hold)
}

// Seat exact account (operator item 1): an UNTENANTED P in the seat's own
// repository is not the seat's (fenceWatchRun), so it renders redacted. The
// repository clause passes here, so only the exact-account clause redacts.
func TestRunDispatchHoldRedaction_GetRunSeatUntenantedAncestor(t *testing.T) {
	f := newRedactFixture(t, "", redactRepo, nil)
	id, seat := redactSeatA(t)
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(id, &seat))
	assertRedactedHold(t, body, hold)
}

// Seat repository: P in the seat's account but another repository. Only the
// repository clause redacts.
func TestRunDispatchHoldRedaction_GetRunSeatOtherRepoAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctA, redactOtherRepo, nil)
	id, seat := redactSeatA(t)
	body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(id, &seat))
	assertRedactedHold(t, body, hold)
}

func TestRunDispatchHoldRedaction_GetRunSeatVisibleAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctA, redactRepo, nil)
	id, seat := redactSeatA(t)
	_, hold := getRunAs(t, f.s, f.child.ID, redactCtx(id, &seat))
	assertFullInheritedHold(t, hold, f.parent.ID, redactReasonMarker, redactHolder)
}

// The marker still refuses a hidden ancestor's hold (the hold applies), with
// details exactly {run_id, stage_id, held, inherited}, a message and body
// free of P's id, the holder and the reason, and nothing committed: C's stage
// reads back pending.
func TestRunDispatchHoldRedaction_MarkerHiddenAncestorStillRefused(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, redactCtx(redactTokenA(), nil))
	code, details := decodeCampaignErrorDetails(t, w)
	if got := f.stageState(t, f.stage.ID); got != run.StageStatePending {
		t.Fatalf("child stage = %s after the marker, want pending (a hidden ancestor's hold still parks it)", got)
	}
	if w.Code != http.StatusConflict || code != runDispatchHoldCodeHeld {
		t.Fatalf("marker = %d %s, want 409 run_dispatch_held", w.Code, w.Body.String())
	}
	if got := sortedKeys(details); !reflect.DeepEqual(got, []string{"held", "inherited", "run_id", "stage_id"}) {
		t.Fatalf("details keys = %v, want exactly [held inherited run_id stage_id]: %s", got, w.Body.String())
	}
	if details["held"] != true || details["inherited"] != true || details["run_id"] != f.child.ID.String() || details["stage_id"] != f.stage.ID.String() {
		t.Fatalf("details = %v", details)
	}
	if strings.Contains(w.Body.String(), f.parent.ID.String()) {
		t.Fatalf("refusal names the hidden ancestor %s: %s", f.parent.ID, w.Body.String())
	}
	assertNoHiddenText(t, w.Body.String())
	if msg := decodeCampaignErrorMessage(t, w); msg != runDispatchHeldRedactedMessage {
		t.Fatalf("message = %q, want the redacted inherited wording", msg)
	}
}

// A visible ancestor's refusal is unchanged: it names P, the reason and the
// holder.
func TestRunDispatchHoldRedaction_MarkerVisibleAncestorUnchanged(t *testing.T) {
	f := newRedactFixture(t, redactAcctA, redactRepo, nil)
	w := postHostDispatch(t, f.s, f.child.ID, f.stage.ID, redactCtx(redactTokenA(), nil))
	code, details := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusConflict || code != runDispatchHoldCodeHeld {
		t.Fatalf("marker = %d %s, want 409 run_dispatch_held", w.Code, w.Body.String())
	}
	want := []string{"audit_sequence", "held_at", "held_by", "held_run_id", "inherited", "reason", "run_id", "stage_id"}
	if got := sortedKeys(details); !reflect.DeepEqual(got, want) {
		t.Fatalf("details keys = %v, want today's %v", got, want)
	}
	if details["held_run_id"] != f.parent.ID.String() || details["reason"] != redactReasonMarker || details["held_by"] != redactHolder {
		t.Fatalf("details = %v", details)
	}
	if msg := decodeCampaignErrorMessage(t, w); !strings.Contains(msg, "its ancestor run "+f.parent.ID.String()) {
		t.Fatalf("message = %q, want today's wording naming the ancestor", msg)
	}
	if got := f.stageState(t, f.stage.ID); got != run.StageStatePending {
		t.Fatalf("child stage = %s, want pending", got)
	}
}

// The verb's post-act dispatch_hold: a clear on C (no own episode) reports
// the hidden parent's hold redacted; a set on C reports C's own hold in full.
func TestRunDispatchHoldRedaction_VerbPostActHiddenAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	w := f.postHold(t, f.child.ID.String(), `{"action":"clear","reason":"redaction check"}`, redactCtx(redactTokenA(), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["changed"]) != "false" {
		t.Fatalf("changed = %s, want false: %s", raw["changed"], w.Body.String())
	}
	var hold map[string]any
	if h, ok := raw["dispatch_hold"]; ok {
		_ = json.Unmarshal(h, &hold)
	}
	assertRedactedHold(t, w.Body.String(), hold)
	if strings.Contains(w.Body.String(), f.parent.ID.String()) {
		t.Fatalf("verb response names the hidden ancestor: %s", w.Body.String())
	}
}

func TestRunDispatchHoldRedaction_VerbSetOwnHoldFull(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	w := f.postHold(t, f.child.ID.String(), `{"action":"set","reason":"redaction check"}`, redactCtx(redactTokenA(), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	resp := decodeHoldResponse(t, w)
	if !resp.Changed || resp.DispatchHold == nil || resp.DispatchHold.Inherited ||
		resp.DispatchHold.HeldRunID != f.child.ID.String() || resp.DispatchHold.Reason != "redaction check" {
		t.Fatalf("set response = %+v / %+v; want C's own full hold", resp, resp.DispatchHold)
	}
}

// countingRoles counts role resolutions (one per repoFilterFor call that
// reaches the role lookup).
type countingRoles struct {
	AccountRoles
	mu    sync.Mutex
	calls int
	role  string
	err   error
}

func (c *countingRoles) MemberRole(context.Context, string, string, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.role, c.err
}

func (c *countingRoles) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// TestRequestHoldViewer_Modes is the predicate table: one row per mode.
func TestRequestHoldViewer_Modes(t *testing.T) {
	rn := func(acct, repo string) *run.Run { return &run.Run{ID: uuid.New(), AccountID: acct, Repo: repo} }
	seatID, seat := redactSeatA(t)
	member := func(vis RepoVisibility, roles AccountRoles) *Server {
		return New(Config{Addr: "127.0.0.1:0", AccountRoles: roles, RepoVisibility: vis})
	}
	plain := New(Config{Addr: "127.0.0.1:0"})
	memberRoles := fakeAccountRoles{role: account.RoleMember}
	for _, tc := range []struct {
		name string
		s    *Server
		id   Identity
		seat *watchseat.Seat
		r    *run.Run
		want bool
	}{
		{"nil run", plain, redactTokenA(), nil, nil, false},
		{"non-seat own account", plain, redactTokenA(), nil, rn(redactAcctA, redactRepo), true},
		{"non-seat untenanted", plain, redactTokenA(), nil, rn("", redactRepo), true},
		{"non-seat other account", plain, redactTokenA(), nil, rn(redactAcctB, redactRepo), false},
		{"non-seat repo allowed", member(newFakeRepoVisibility(map[string]bool{redactRepo: true}), memberRoles), redactCookieA(), nil, rn(redactAcctA, redactRepo), true},
		{"non-seat repo denied", member(newFakeRepoVisibility(map[string]bool{redactRepo: true}), memberRoles), redactCookieA(), nil, rn(redactAcctA, redactHiddenRepo), false},
		{"non-seat filter evaluation error", member(fakeErrOnRepoVisibility{allowed: redactRepo, failing: redactHiddenRepo}, memberRoles), redactCookieA(), nil, rn(redactAcctA, redactHiddenRepo), false},
		{"non-seat filter resolution error", member(newFakeRepoVisibility(map[string]bool{redactRepo: true}), fakeAccountRoles{err: errors.New("roles down")}), redactCookieA(), nil, rn(redactAcctA, redactRepo), false},
		{"seat nil run", plain, seatID, &seat, nil, false},
		{"seat exact account and repo", plain, seatID, &seat, rn(redactAcctA, redactRepo), true},
		{"seat untenanted run", plain, seatID, &seat, rn("", redactRepo), false},
		{"seat other account", plain, seatID, &seat, rn(redactAcctB, redactRepo), false},
		{"seat repo mismatch", plain, seatID, &seat, rn(redactAcctA, redactOtherRepo), false},
		// The run is visible under the non-seat rule (untenanted, nil filter)
		// AND matches a zero seat, so only the seat branch's no-seat guard
		// hides it.
		{"seat subject with no seat on ctx", plain, seatID, nil, rn("", ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withWatchSeat(context.WithValue(context.Background(), ctxKeyIdentity, tc.id), tc.seat)
			if got := tc.s.requestHoldViewer(ctx)(tc.r); got != tc.want {
				t.Fatalf("visible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRequestHoldViewer_ResolvesFilterOncePerViewer: the repo filter is
// resolved lazily (no resolution until a run passes ownership) and once per
// predicate, however many runs it decides (approval condition 6's per-request
// contract at the primitive).
func TestRequestHoldViewer_ResolvesFilterOncePerViewer(t *testing.T) {
	roles := &countingRoles{role: account.RoleMember}
	s := New(Config{Addr: "127.0.0.1:0", AccountRoles: roles,
		RepoVisibility: newFakeRepoVisibility(map[string]bool{redactRepo: true})})
	visible := s.requestHoldViewer(context.WithValue(context.Background(), ctxKeyIdentity, redactCookieA()))
	if n := roles.count(); n != 0 {
		t.Fatalf("role resolutions after building the viewer = %d, want 0 (lazy)", n)
	}
	if visible(&run.Run{ID: uuid.New(), AccountID: redactAcctB, Repo: redactRepo}) {
		t.Fatal("other-account run visible")
	}
	if n := roles.count(); n != 0 {
		t.Fatalf("role resolutions after an ownership-hidden run = %d, want 0", n)
	}
	for i, repo := range []string{redactRepo, redactHiddenRepo, redactRepo, redactOtherRepo} {
		visible(&run.Run{ID: uuid.New(), AccountID: redactAcctA, Repo: repo})
		if n := roles.count(); n != 1 {
			t.Fatalf("role resolutions after %d owned runs = %d, want 1", i+1, n)
		}
	}
}

// TestRunDispatchHoldRedaction_ForViewerAndMarshal pins the primitive: an
// unknown held run redacts even under an always-true predicate; own and nil
// pass through; a visible inherited hold is returned as is and marshals
// byte-identically to the plain field tags; a redacted payload with stray
// fields marshals to exactly two keys; a non-nil hold never becomes nil.
func TestRunDispatchHoldRedaction_ForViewerAndMarshal(t *testing.T) {
	always := func(*run.Run) bool { return true }
	never := func(*run.Run) bool { return false }
	parent := &run.Run{ID: uuid.New()}

	unknown := &runDispatchHoldPayload{HeldRunID: parent.ID.String(), Inherited: true, Reason: redactReasonMarker}
	if got := unknown.forViewer(always); got == nil || !got.redacted {
		t.Fatalf("inherited hold with an unknown held run under an always-true predicate = %+v, want redacted", got)
	}
	visibleHold := &runDispatchHoldPayload{HeldRunID: parent.ID.String(), Inherited: true, Reason: redactReasonMarker, HeldBy: redactHolder, AuditSequence: 7, heldRun: parent}
	if got := visibleHold.forViewer(always); got != visibleHold {
		t.Fatalf("visible inherited hold = %+v, want the same payload", got)
	}
	for name, pred := range map[string]func(*run.Run) bool{"hidden": never, "nil predicate": nil} {
		if got := visibleHold.forViewer(pred); got == nil || !got.redacted {
			t.Fatalf("%s: inherited hold = %+v, want redacted (never nil)", name, got)
		}
	}
	own := &runDispatchHoldPayload{HeldRunID: parent.ID.String(), Reason: "own", heldRun: parent}
	if got := own.forViewer(never); got != own {
		t.Fatalf("own hold under a never predicate = %+v, want the same payload", got)
	}
	var none *runDispatchHoldPayload
	if got := none.forViewer(never); got != nil {
		t.Fatalf("nil hold = %+v, want nil", got)
	}

	stray := redactedInheritedDispatchHold()
	stray.HeldRunID, stray.Reason, stray.HeldBy, stray.AuditSequence = parent.ID.String(), redactReasonMarker, redactHolder, 9
	stray.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, Subject: "watch/o/app"}
	for _, v := range []any{stray, *stray} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != `{"held":true,"inherited":true}` {
			t.Fatalf("redacted payload marshals to %s, want exactly {\"held\":true,\"inherited\":true}", raw)
		}
	}

	type plainPayload runDispatchHoldPayload
	for _, h := range []*runDispatchHoldPayload{visibleHold, own, {HeldRunID: "x", Inherited: true}} {
		got, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(plainPayload(*h))
		if string(got) != string(want) {
			t.Fatalf("visible payload marshals to %s, want the plain field tags' %s", got, want)
		}
	}
}

// rdhSeatWriter is redactSeatA's watch identity holding write:runs, so the
// hold verb's scope gate admits it (#6201 C6: the seat-verb arm must reach
// the post-act render).
func rdhSeatWriter(t *testing.T) (Identity, watchseat.Seat) {
	t.Helper()
	id, seat := redactSeatA(t)
	id.Scopes = []string{"read:runs", "write:runs"}
	return id, seat
}

// rdhHoldObject decodes the verb response's dispatch_hold object (nil when
// absent).
func rdhHoldObject(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	var hold map[string]any
	if h, ok := raw["dispatch_hold"]; ok {
		if err := json.Unmarshal(h, &hold); err != nil {
			t.Fatal(err)
		}
	}
	return hold
}

// TestRunDispatchHoldRedaction_VerbSeatPostActUntenantedAncestor (carried
// #6198 item 1): a watch seat {A, o/app} holding write:runs clears C with a
// POSITIVE episode_sequence (a watch clear must name one), so the verb passes
// parse and the seat's episode check and, with C holding no own episode,
// answers 200 changed:false through the post-act render. C's held ancestor P
// is UNTENANTED in the seat's own repository: the seat rule's exact account
// match hides it, so dispatch_hold is exactly {held:true, inherited:true}.
// Mechanism: removing the verb's post-act forViewer call (rendering
// `effective` as is) gives the seat P's full hold, naming P, the reason
// marker and the holder (RED).
func TestRunDispatchHoldRedaction_VerbSeatPostActUntenantedAncestor(t *testing.T) {
	f := newRedactFixture(t, "", redactRepo, nil)
	id, seat := rdhSeatWriter(t)
	w := f.postHold(t, f.child.ID.String(), `{"action":"clear","reason":"seat redaction check","episode_sequence":1}`, redactCtx(id, &seat))
	if w.Code != http.StatusOK {
		t.Fatalf("seat clear = %d %s; want 200 (write:runs and a positive episode_sequence reach the post-act render)", w.Code, w.Body.String())
	}
	resp := decodeHoldResponse(t, w)
	if resp.Changed {
		t.Fatalf("seat clear changed = true; C has no own episode: %s", w.Body.String())
	}
	assertRedactedHold(t, w.Body.String(), rdhHoldObject(t, w))
	assertNoRunID(t, w.Body.String(), f.parent.ID)
}

// TestRunDispatchHoldRedaction_RoutedRoleFaultRedacts (carried #6198 item 3):
// the GET is ROUTED through s.Handler() with a real session cookie, so
// requireRunAccount's readAccess runs: the session's account owns C and its
// repository visibility admits C's repository, so the read is admitted. The
// same filter ERRORS on P's repository, so the ancestor evaluation fails
// inside requestRunViewer: the read still answers 200 with the redacted hold
// (a visibility fault on a successful read redacts, #6201 C4) and the body
// names neither P nor its hold. Mechanism: mutating requestRunViewer to
// return true on a filter evaluation error renders P's full hold (RED on
// assertRedactedHold) and serializes P as decomposed_from (RED on
// assertNoRunID).
func TestRunDispatchHoldRedaction_RoutedRoleFaultRedacts(t *testing.T) {
	authRepo := newFakeAuthRepo()
	_, sess, err := authRepo.SignIn(context.Background(), "github", auth.GitHubProfile{ID: 4242, Login: "routed-member", Name: "r"},
		uuid.MustParse(redactAcctA))
	if err != nil {
		t.Fatal(err)
	}
	f := newRedactFixture(t, redactAcctA, redactHiddenRepo, func(c *Config) {
		c.AuthRepo = authRepo
		c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
		c.RepoVisibility = fakeErrOnRepoVisibility{allowed: redactRepo, failing: redactHiddenRepo}
	})
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+f.child.ID.String(), nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sess.PlainText})
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("routed GET = %d %s; want 200 (the child is readable, only the ancestor evaluation faults)", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	var hold map[string]any
	if h, ok := raw["dispatch_hold"]; ok {
		_ = json.Unmarshal(h, &hold)
	}
	assertRedactedHold(t, w.Body.String(), hold)
	assertNoRunID(t, w.Body.String(), f.parent.ID)
}

// TestRunDispatchHoldRedaction_VerbEchoOwnHoldDelayKeyHidden (#6201 C1, the
// hold-verb echo): C (account A) carries its OWN watch-set hold whose
// setter.delay_key is "lineage:<P>" with P in account B. An operator clear
// naming a STALE episode_sequence answers 200 changed:false and renders C's
// own hold. An own hold passes forViewer's visibility check intact, so only
// the setter projection (projectHoldSetter) keeps P out: the verb's lineage
// admits (D108 R1) rejects P, so P renders as the redacted token.
// Mechanism: mutating projectHoldSetter to return h unchanged puts
// "lineage:<P>" in the echo (RED on assertNoRunID).
func TestRunDispatchHoldRedaction_VerbEchoOwnHoldDelayKeyHidden(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	f.aud.untilMergedSeedPayload(t, f.child.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionSet, Reason: "own watch hold", Actor: "watch:seat",
		dispatchHoldSetFields: dispatchHoldSetFields{Setter: &dispatchHoldSetter{
			Kind: dispatchHoldSetterWatch, SeatID: "seat-1", DelayKey: "lineage:" + f.parent.ID.String(),
		}},
	})
	w := f.postHold(t, f.child.ID.String(), `{"action":"clear","reason":"stale episode","episode_sequence":999999}`, redactCtx(redactTokenA(), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", w.Code, w.Body.String())
	}
	hold := rdhHoldObject(t, w)
	if hold == nil || hold["inherited"] != false || hold["held_run_id"] != f.child.ID.String() {
		t.Fatalf("echo dispatch_hold = %v; want C's OWN hold", hold)
	}
	setter, _ := hold["setter"].(map[string]any)
	if setter == nil || setter["delay_key"] != "lineage:"+redactedRunToken {
		t.Fatalf("echo setter = %v; want delay_key %q", setter, "lineage:"+redactedRunToken)
	}
	assertNoRunID(t, w.Body.String(), f.parent.ID)
}
