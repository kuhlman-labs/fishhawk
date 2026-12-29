package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// fakeAllStopStore is the in-memory AllStopStore the server's all-stop tests
// share (this slice and the later admission, merge, review and verb slices).
// It folds with allstop.Derive and scopes with allstop.Binds /
// allstop.SamePartition, the same rules the postgres Store's SQL encodes, so
// a test seeds a stop by appending a chain entry, never by poking a derived
// field.
type fakeAllStopStore struct {
	// recordMu is the fake's record lock: Apply holds it for its whole body.
	recordMu sync.Mutex
	mu       sync.Mutex
	entries  []allstop.ChainEntry
	seq      int64

	// readErr fails Read, ReadAdmission and ReadVisible.
	readErr error
	// related / relatedErr are Related's settable answer.
	related    bool
	relatedErr error
	// applyErr fails Apply before decide runs.
	applyErr error
	// admissionReads counts ReadAdmission calls.
	admissionReads int
}

var _ AllStopStore = (*fakeAllStopStore)(nil)

func newFakeAllStopStore() *fakeAllStopStore { return &fakeAllStopStore{} }

func (f *fakeAllStopStore) filtered(keep func(e allstop.ChainEntry) bool) []allstop.ChainEntry {
	var out []allstop.ChainEntry
	for _, e := range f.entries {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeAllStopStore) Read(_ context.Context, partition *uuid.UUID, repo string) (allstop.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return allstop.State{}, f.readErr
	}
	return allstop.Derive(repo, f.filtered(func(e allstop.ChainEntry) bool {
		return allstop.SamePartition(e.AccountID, partition)
	})), nil
}

func (f *fakeAllStopStore) ReadAdmission(_ context.Context, scope allstop.AdmissionScope) (allstop.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admissionReads++
	if f.readErr != nil {
		return allstop.State{}, f.readErr
	}
	return allstop.Derive(scope.Repo, f.filtered(func(e allstop.ChainEntry) bool {
		return allstop.Binds(e.AccountID, scope.AccountID)
	})), nil
}

func (f *fakeAllStopStore) ReadVisible(ctx context.Context, accountID *uuid.UUID, repo string) (*allstop.Visible, error) {
	untenanted, err := f.ReadAdmission(ctx, allstop.AdmissionScope{Repo: repo})
	if err != nil {
		return nil, err
	}
	own := map[string]bool{}
	if accountID != nil {
		st, err := f.ReadAdmission(ctx, allstop.AdmissionScope{AccountID: accountID, Repo: repo})
		if err != nil {
			return nil, err
		}
		for _, s := range st.Engaged {
			own[s.StopID] = allstop.Binds(s.Partition, accountID)
		}
	}
	v := &allstop.Visible{Released: untenanted.Released}
	for _, s := range untenanted.Engaged {
		v.Stops = append(v.Stops, allstop.VisibleStop{Stop: s, BindsAccount: accountID != nil && own[s.StopID], BindsUntenanted: true})
	}
	return v, nil
}

func (f *fakeAllStopStore) Related(context.Context, *uuid.UUID, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.related, f.relatedErr
}

// Apply mirrors the postgres Store's order under the record lock (recordMu,
// which serializes every Apply as the advisory lock does): fold, then
// p.InLock (called with a nil tx: the fake has no transaction), then decide
// on the state folded BEFORE InLock, then append. An InLock error is returned
// wrapped, as the Store does, with nothing appended. InLock runs without
// f.mu held, so it may read the fake (Read, ReadAdmission) without
// deadlocking.
func (f *fakeAllStopStore) Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error) {
	f.recordMu.Lock()
	defer f.recordMu.Unlock()
	inPartition := func(e allstop.ChainEntry) bool { return allstop.SamePartition(e.AccountID, p.Partition) }
	f.mu.Lock()
	applyErr := f.applyErr
	st := allstop.Derive(p.Repo, f.filtered(inPartition))
	f.mu.Unlock()
	if applyErr != nil {
		return nil, applyErr
	}
	if p.InLock != nil {
		if err := p.InLock(ctx, nil); err != nil {
			return nil, fmt.Errorf("allstop: in-lock step: %w", err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ev, err := decide(st)
	if err != nil {
		return nil, err
	}
	if ev.Repo != p.Repo {
		return nil, allstop.ErrEventRepoMismatch
	}
	if !allstop.SamePartition(ev.Partition, p.Partition) {
		return nil, allstop.ErrEventPartitionMismatch
	}
	payload, err := ev.Payload()
	if err != nil {
		return nil, err
	}
	f.seq++
	ts := p.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	var acct *uuid.UUID
	if p.Partition != nil {
		v := *p.Partition
		acct = &v
	}
	f.entries = append(f.entries, allstop.ChainEntry{
		Sequence: f.seq, EntryHash: "h", Category: ev.Kind, Timestamp: ts, AccountID: acct, Payload: payload,
	})
	kind, subj := p.ActorKind, p.Actor
	return &allstop.Applied{
		Event: ev,
		Entry: &audit.Entry{Sequence: f.seq, Timestamp: ts, Category: ev.Kind, ActorKind: &kind, ActorSubject: &subj, Payload: payload},
		State: allstop.Derive(p.Repo, f.filtered(inPartition)),
	}, nil
}

// engageAllStopForTest engages a stop on repo in partition as subject with
// reason, through the store's Apply and the real allstop.Engage verb, and
// returns the stop as folded.
func engageAllStopForTest(t *testing.T, store AllStopStore, partition *uuid.UUID, repo, subject, reason string) allstop.Stop {
	t.Helper()
	now := time.Now().UTC()
	applied, err := store.Apply(context.Background(), allstop.ApplyParams{
		Partition: partition, Repo: repo, Actor: subject, ActorKind: audit.ActorUser, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{
			Repo: repo, Actor: subject, ActorKind: string(audit.ActorUser), Partition: partition, Reason: reason, Now: now,
		})
	})
	if err != nil {
		t.Fatalf("engage all stop on %s: %v", repo, err)
	}
	for _, s := range applied.State.Engaged {
		if s.StopID == applied.Event.StopID {
			return s
		}
	}
	t.Fatalf("engaged stop %s not in the folded state", applied.Event.StopID)
	return allstop.Stop{}
}

// Unique marker strings: a render that leaks prose is caught by substring.
const (
	allStopTestReason = "RSN-allstop-5e1d"
	allStopTestOwner  = "github:OWN-allstop-77c2"
)

var (
	allStopAccountA = uuid.MustParse("00000000-0000-0000-0000-0000000005a1")
	allStopAccountB = uuid.MustParse("00000000-0000-0000-0000-0000000005b2")
)

func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

// --- repositoryAllStop ------------------------------------------------------

func TestRepositoryAllStop_NoStoreInert(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	stops, err := s.repositoryAllStop(context.Background(), "", "o/r")
	if err != nil || stops != nil {
		t.Fatalf("no store: stops=%v err=%v; want nil, nil", stops, err)
	}
}

func TestRepositoryAllStop_ReadErrorIsError(t *testing.T) {
	fake := newFakeAllStopStore()
	engageAllStopForTest(t, fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	fake.readErr = errors.New("db down")
	s := New(Config{Addr: "127.0.0.1:0", AllStopStore: fake})
	stops, err := s.repositoryAllStop(context.Background(), "", "o/r")
	if err == nil {
		t.Fatalf("read error: stops=%v err=nil; want an error so callers fail closed", stops)
	}
}

// TestRepositoryAllStop_UnparseableAccountIsError: a NULL-partition stop
// binds every scope, so reading the untenanted scope for a garbled account
// would answer with a nil error; the parse check must error instead.
func TestRepositoryAllStop_UnparseableAccountIsError(t *testing.T) {
	fake := newFakeAllStopStore()
	engageAllStopForTest(t, fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	s := New(Config{Addr: "127.0.0.1:0", AllStopStore: fake})
	stops, err := s.repositoryAllStop(context.Background(), "not-a-uuid", "o/r")
	if err == nil {
		t.Fatalf("unparseable account: stops=%v err=nil; want an error", stops)
	}
	if fake.admissionReads != 0 {
		t.Fatalf("unparseable account read the store %d times; want 0", fake.admissionReads)
	}
}

// TestRepositoryAllStop_AdmissionScope: an untenanted scope sees an A stop;
// a B scope does not.
func TestRepositoryAllStop_AdmissionScope(t *testing.T) {
	fake := newFakeAllStopStore()
	engageAllStopForTest(t, fake, uuidPtr(allStopAccountA), "o/r", allStopTestOwner, allStopTestReason)
	s := New(Config{Addr: "127.0.0.1:0", AllStopStore: fake})
	if stops, err := s.repositoryAllStop(context.Background(), "", "o/r"); err != nil || len(stops) != 1 {
		t.Fatalf("untenanted scope: stops=%v err=%v; want the A stop", stops, err)
	}
	if stops, err := s.repositoryAllStop(context.Background(), allStopAccountB.String(), "o/r"); err != nil || len(stops) != 0 {
		t.Fatalf("B scope: stops=%v err=%v; want none", stops, err)
	}
}

// --- the caller-aware render ------------------------------------------------

func humanIn(account string) Identity {
	return Identity{Subject: "github:caller", TokenID: "tok", AccountID: account, Scopes: []string{"read:runs"}}
}

func renderJSON(t *testing.T, b any) string {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func assertNoProse(t *testing.T, where, got string) {
	t.Helper()
	if strings.Contains(got, allStopTestReason) || strings.Contains(got, allStopTestOwner) {
		t.Fatalf("%s leaks stop prose: %s", where, got)
	}
}

func assertProse(t *testing.T, where, got string) {
	t.Helper()
	if !strings.Contains(got, allStopTestReason) || !strings.Contains(got, allStopTestOwner) {
		t.Fatalf("%s is missing the stop's reason and owner: %s", where, got)
	}
}

func seededStop(t *testing.T, partition *uuid.UUID) allstop.Stop {
	t.Helper()
	return engageAllStopForTest(t, newFakeAllStopStore(), partition, "o/r", allStopTestOwner, allStopTestReason)
}

func TestAllStopRender_SamePartitionHumanSeesProse(t *testing.T) {
	stop := seededStop(t, uuidPtr(allStopAccountA))
	got := renderJSON(t, renderAllStopBlock(humanIn(allStopAccountA.String()), "o/r", []allstop.Stop{stop}, time.Now()))
	assertProse(t, "same-partition human render", got)
	if !strings.Contains(got, stop.StopID) {
		t.Fatalf("render is missing stop_id: %s", got)
	}
}

func TestAllStopRender_WithholdsReasonFromRunBound(t *testing.T) {
	stop := seededStop(t, nil)
	for _, subject := range []string{"mcp:run:" + uuid.NewString(), "mcp:run:garbage"} {
		id := Identity{Subject: subject, TokenID: "tok", Scopes: []string{"read:runs"}}
		got := renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{stop}, time.Now()))
		assertNoProse(t, "run-bound "+subject+" render", got)
		if !strings.Contains(got, stop.StopID) || !strings.Contains(got, `"release_by"`) {
			t.Fatalf("run-bound render must keep stop_id and release_by: %s", got)
		}
	}
}

// TestAllStopRender_WithholdsFromAnonymous (V4): an anonymous caller reads
// no prose, and release_by names no subject.
func TestAllStopRender_WithholdsFromAnonymous(t *testing.T) {
	stop := seededStop(t, nil)
	for _, id := range []Identity{{}, {Subject: "anonymous"}} {
		got := renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{stop}, time.Now()))
		assertNoProse(t, "anonymous render", got)
		if strings.Contains(got, "owner_subjects") {
			t.Fatalf("anonymous render names a releaser subject: %s", got)
		}
	}
}

func TestAllStopRender_WithholdsForeignPartitionReason(t *testing.T) {
	stop := seededStop(t, uuidPtr(allStopAccountA))
	for _, acct := range []string{allStopAccountB.String(), "", "not-a-uuid"} {
		got := renderJSON(t, renderAllStopBlock(humanIn(acct), "o/r", []allstop.Stop{stop}, time.Now()))
		assertNoProse(t, "caller in "+acct+" render of an A stop", got)
	}
}

// TestAllStopRender_ProseBySamePartitionForHumansAndAgents (8a1b4dd3,
// operator ruling 0e239873/9dfa2801): prose renders iff the caller is
// neither anonymous nor run-bound and the stop is in the caller's own
// partition, the same rule for a human and an agent subject. A NULL stop
// binds every account's runs, but its prose renders only for an untenanted
// caller; a tenanted caller (human or agent) reads stop_id only. A stop in
// A renders its prose for a same-partition agent and for no foreign-
// partition caller. A withheld render names no releaser subject.
func TestAllStopRender_ProseBySamePartitionForHumansAndAgents(t *testing.T) {
	agents := []string{
		"operator-agent/operator-role-v0",
		"first_officer/campaign/" + uuid.NewString(),
		"host-dispatcher/" + uuid.NewString(),
		"watch/o/r",
	}
	callers := func(account string) []Identity {
		ids := []Identity{humanIn(account)}
		for _, subject := range agents {
			ids = append(ids, Identity{Subject: subject, TokenID: "tok", AccountID: account, Scopes: []string{"read:runs"}})
		}
		return ids
	}
	withheld := func(where, got, stopID string) {
		t.Helper()
		assertNoProse(t, where, got)
		if strings.Contains(got, "owner_subjects") || !strings.Contains(got, stopID) {
			t.Fatalf("%s must keep stop_id and name no releaser subject: %s", where, got)
		}
	}
	null := seededStop(t, nil)
	own := seededStop(t, uuidPtr(allStopAccountA))
	for _, id := range callers("") {
		assertProse(t, "untenanted "+id.Subject+" render of a NULL stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{null}, time.Now())))
		withheld("untenanted "+id.Subject+" render of an A stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{own}, time.Now())), own.StopID)
	}
	for _, id := range callers(allStopAccountA.String()) {
		assertProse(t, "same-partition "+id.Subject+" render of an A stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{own}, time.Now())))
		withheld("A "+id.Subject+" render of a NULL stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{null}, time.Now())), null.StopID)
	}
	for _, id := range callers(allStopAccountB.String()) {
		withheld("B "+id.Subject+" render of an A stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{own}, time.Now())), own.StopID)
		withheld("B "+id.Subject+" render of a NULL stop",
			renderJSON(t, renderAllStopBlock(id, "o/r", []allstop.Stop{null}, time.Now())), null.StopID)
	}
}

func TestAllStopRender_IDsOnlyOption(t *testing.T) {
	stop := seededStop(t, uuidPtr(allStopAccountA))
	got := renderJSON(t, renderAllStopBlock(humanIn(allStopAccountA.String()), "o/r", []allstop.Stop{stop}, time.Now(), renderIDsOnly))
	assertNoProse(t, "renderIDsOnly render", got)
	if !strings.Contains(got, stop.StopID) {
		t.Fatalf("renderIDsOnly render is missing stop_id: %s", got)
	}
}

func TestAllStopRender_Expired(t *testing.T) {
	stop := seededStop(t, nil)
	past := time.Now().Add(-time.Minute)
	stop.ExpiresAt = &past
	b := renderAllStopBlock(humanIn(""), "o/r", []allstop.Stop{stop}, time.Now())
	if !b.Stops[0].Expired {
		t.Fatalf("a stop past its expiry renders expired=false: %+v", b.Stops[0])
	}
}

// --- the writers -------------------------------------------------------------

func decodeAllStopError(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Details
}

func TestAllStopWriter_CarriesReleaseBy(t *testing.T) {
	stop := seededStop(t, nil)
	s := New(Config{Addr: "127.0.0.1:0"})
	cases := []struct {
		name      string
		id        Identity
		wantOwner bool
	}{
		{name: "human", id: humanIn(""), wantOwner: true},
		{name: "run-bound", id: Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok"}, wantOwner: false},
		{name: "anonymous", id: Identity{}, wantOwner: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := withIdentity(httptest.NewRequest(http.MethodPost, "/x", nil), tc.id)
			w := httptest.NewRecorder()
			s.writeRepositoryAllStop(w, req, "o/r", []allstop.Stop{stop})
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409", w.Code)
			}
			code, details := decodeAllStopError(t, w)
			if code != allStopCode || details["next_step"] != allStopNextStep || details["repo"] != "o/r" {
				t.Fatalf("code=%q details=%v; want repository_all_stop with repo and next_step fishhawk_all_stop", code, details)
			}
			rb, ok := details["release_by"].(map[string]any)
			if !ok || rb["rule"] == "" || rb["verb"] == "" {
				t.Fatalf("release_by = %v; want rule and verb", details["release_by"])
			}
			raw := w.Body.String()
			if tc.wantOwner {
				assertProse(t, tc.name+" 409", raw)
				if subs, _ := rb["owner_subjects"].([]any); len(subs) != 1 || subs[0] != allStopTestOwner {
					t.Fatalf("release_by.owner_subjects = %v; want [%s]", rb["owner_subjects"], allStopTestOwner)
				}
			} else {
				assertNoProse(t, tc.name+" 409", raw)
				if _, has := rb["owner_subjects"]; has {
					t.Fatalf("%s release_by carries a subject: %v", tc.name, rb)
				}
			}
			if !strings.Contains(raw, stop.StopID) {
				t.Fatalf("409 is missing the stop id: %s", raw)
			}
		})
	}
}

func TestAllStopWriter_IDsOnly(t *testing.T) {
	stop := seededStop(t, uuidPtr(allStopAccountA))
	s := New(Config{Addr: "127.0.0.1:0"})
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/x", nil), humanIn(allStopAccountA.String()))
	w := httptest.NewRecorder()
	s.writeRepositoryAllStop(w, req, "o/r", []allstop.Stop{stop}, renderIDsOnly)
	assertNoProse(t, "renderIDsOnly 409", w.Body.String())
	_, details := decodeAllStopError(t, w)
	if rb, _ := details["release_by"].(map[string]any); rb == nil || rb["owner_subjects"] != nil {
		t.Fatalf("renderIDsOnly release_by = %v; want rule and verb with no subject", details["release_by"])
	}
}

func TestAllStopUnavailableWriter(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/x", nil), humanIn(""))
	w := httptest.NewRecorder()
	s.writeRepositoryAllStopUnavailable(w, req, "o/r", errors.New("SECRET-dsn-detail"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	code, details := decodeAllStopError(t, w)
	if code != allStopUnavailableCode || details["repo"] != "o/r" {
		t.Fatalf("code=%q details=%v; want repository_all_stop_unavailable naming the repo", code, details)
	}
	if strings.Contains(w.Body.String(), "SECRET-dsn-detail") {
		t.Fatalf("503 renders the read error: %s", w.Body.String())
	}
	// The admission points fail closed, so their text stays (#6631).
	if !strings.Contains(w.Body.String(), "so nothing is admitted; retry, or read the stop") {
		t.Fatalf("admission 503 = %s; want its own text", w.Body.String())
	}
}

// --- GET /v0/runs/{id} --------------------------------------------------------

type allStopRunFixture struct {
	s    *Server
	rr   *orchestratorRepo
	fake *fakeAllStopStore
}

func newAllStopRunFixture(t *testing.T) *allStopRunFixture {
	t.Helper()
	f := &allStopRunFixture{rr: newOrchestratorRepo(), fake: newFakeAllStopStore()}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: newHoldAudit(), AllStopStore: f.fake})
	return f
}

func (f *allStopRunFixture) getRun(t *testing.T, runID uuid.UUID, id Identity) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	f.s.handleGetRun(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET run = %d %s; want 200", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode run: %v", err)
	}
	return body
}

func allStopStopIDs(t *testing.T, block any) []string {
	t.Helper()
	m, ok := block.(map[string]any)
	if !ok {
		t.Fatalf("all_stop = %v; want an object", block)
	}
	stops, _ := m["stops"].([]any)
	var ids []string
	for _, s := range stops {
		ids = append(ids, s.(map[string]any)["stop_id"].(string))
	}
	return ids
}

func TestGetRun_AllStopBlock_ReasonWithheldForRunBound(t *testing.T) {
	f := newAllStopRunFixture(t)
	rn := f.rr.seedRun()
	stop := engageAllStopForTest(t, f.fake, nil, rn.Repo, allStopTestOwner, allStopTestReason)

	human := f.getRun(t, rn.ID, humanIn(""))
	if ids := allStopStopIDs(t, human["all_stop"]); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("human all_stop stop ids = %v; want [%s]", ids, stop.StopID)
	}
	assertProse(t, "human run read", renderJSON(t, human["all_stop"]))

	for _, id := range []Identity{
		{Subject: "mcp:run:" + rn.ID.String(), TokenID: "tok", Scopes: []string{"read:runs"}},
		{}, // anonymous (V4)
	} {
		body := f.getRun(t, rn.ID, id)
		if ids := allStopStopIDs(t, body["all_stop"]); len(ids) != 1 || ids[0] != stop.StopID {
			t.Fatalf("%q all_stop stop ids = %v; want [%s]", id.Subject, ids, stop.StopID)
		}
		assertNoProse(t, "run read by "+id.Subject, renderJSON(t, body["all_stop"]))
	}
}

func TestGetRun_AllStopAbsentWhenNoStopOrTerminal(t *testing.T) {
	f := newAllStopRunFixture(t)
	rn := f.rr.seedRun()
	if body := f.getRun(t, rn.ID, humanIn("")); body["all_stop"] != nil || body["all_stop_unavailable"] != nil {
		t.Fatalf("no stop: all_stop=%v all_stop_unavailable=%v; want both omitted", body["all_stop"], body["all_stop_unavailable"])
	}
	engageAllStopForTest(t, f.fake, nil, rn.Repo, allStopTestOwner, allStopTestReason)
	f.rr.mu.Lock()
	rn.State = run.StateSucceeded
	f.rr.mu.Unlock()
	if body := f.getRun(t, rn.ID, humanIn("")); body["all_stop"] != nil {
		t.Fatalf("terminal run carries all_stop %v; want omitted", body["all_stop"])
	}
}

func TestGetRun_AllStopUnavailableOnReadError(t *testing.T) {
	f := newAllStopRunFixture(t)
	rn := f.rr.seedRun()
	engageAllStopForTest(t, f.fake, nil, rn.Repo, allStopTestOwner, allStopTestReason)
	f.fake.readErr = errors.New("db down")
	body := f.getRun(t, rn.ID, humanIn(""))
	if body["all_stop_unavailable"] != true || body["all_stop"] != nil {
		t.Fatalf("read error: all_stop=%v all_stop_unavailable=%v; want unavailable true and no block", body["all_stop"], body["all_stop_unavailable"])
	}
}

// TestGetRun_AllStopKeyedOnRunAccount: an untenanted run reports a stop in
// account A (every stop binds the untenanted runs); an account-B run does not.
func TestGetRun_AllStopKeyedOnRunAccount(t *testing.T) {
	f := newAllStopRunFixture(t)
	untenanted := f.rr.seedRun()
	inB := f.rr.seedRun()
	f.rr.mu.Lock()
	inB.AccountID = allStopAccountB.String()
	f.rr.mu.Unlock()
	engageAllStopForTest(t, f.fake, uuidPtr(allStopAccountA), untenanted.Repo, allStopTestOwner, allStopTestReason)
	if body := f.getRun(t, untenanted.ID, humanIn("")); body["all_stop"] == nil {
		t.Fatal("untenanted run: no all_stop; an A stop binds the untenanted runs")
	}
	if body := f.getRun(t, inB.ID, humanIn("")); body["all_stop"] != nil {
		t.Fatalf("B run: all_stop %v; an A stop does not bind B", body["all_stop"])
	}
}

// --- GET /v0/campaigns/{id}/status -------------------------------------------

type allStopCampaignFixture struct {
	s    *Server
	cr   *fakeCampaignRepo
	fake *fakeAllStopStore
	c    *campaign.Campaign
}

func newAllStopCampaignFixture(t *testing.T) *allStopCampaignFixture {
	t.Helper()
	f := &allStopCampaignFixture{cr: newFakeCampaignRepo(), fake: newFakeAllStopStore()}
	f.c = f.cr.seedCampaignWithItems("o/r", "issue:1", nil)
	f.s = New(Config{Addr: "127.0.0.1:0", CampaignRepo: f.cr, AllStopStore: f.fake})
	return f
}

func (f *allStopCampaignFixture) status(t *testing.T, id Identity) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+f.c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", f.c.ID.String())
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	f.s.handleGetCampaignStatus(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("campaign status = %d %s; want 200", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode campaign status: %v", err)
	}
	return body
}

func TestCampaignStatus_AllStopBlock(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	if body := f.status(t, humanIn("")); body["all_stop"] != nil || body["all_stop_unavailable"] != nil {
		t.Fatalf("no stop: all_stop=%v unavailable=%v; want both omitted", body["all_stop"], body["all_stop_unavailable"])
	}
	stop := engageAllStopForTest(t, f.fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	body := f.status(t, humanIn(""))
	if ids := allStopStopIDs(t, body["all_stop"]); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("all_stop stop ids = %v; want [%s]", ids, stop.StopID)
	}
	assertProse(t, "human campaign status", renderJSON(t, body["all_stop"]))
}

func TestCampaignStatus_RunBoundCallerSeesStopIDsOnly(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	stop := engageAllStopForTest(t, f.fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	body := f.status(t, Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok", Scopes: []string{"read:runs"}})
	if ids := allStopStopIDs(t, body["all_stop"]); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("run-bound all_stop stop ids = %v; want [%s]", ids, stop.StopID)
	}
	assertNoProse(t, "run-bound campaign status", renderJSON(t, body["all_stop"]))
}

// TestCampaignStatus_AnonymousSeesStopIDsOnly (V4).
func TestCampaignStatus_AnonymousSeesStopIDsOnly(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	stop := engageAllStopForTest(t, f.fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	body := f.status(t, Identity{})
	if ids := allStopStopIDs(t, body["all_stop"]); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("anonymous all_stop stop ids = %v; want [%s]", ids, stop.StopID)
	}
	assertNoProse(t, "anonymous campaign status", renderJSON(t, body["all_stop"]))
}

func TestCampaignStatus_AllStopUnavailableOnReadError(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	engageAllStopForTest(t, f.fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	f.fake.readErr = errors.New("db down")
	body := f.status(t, humanIn(""))
	if body["all_stop_unavailable"] != true || body["all_stop"] != nil {
		t.Fatalf("read error: all_stop=%v unavailable=%v; want unavailable true and no block", body["all_stop"], body["all_stop_unavailable"])
	}
}

// TestCampaignStatus_AllStopKeyedOnCampaignAccount: a campaign in account B
// is not bound by an A stop, so the read must use the campaign's account.
func TestCampaignStatus_AllStopKeyedOnCampaignAccount(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	f.cr.mu.Lock()
	f.cr.accounts[f.c.ID] = allStopAccountB.String()
	f.cr.mu.Unlock()
	engageAllStopForTest(t, f.fake, uuidPtr(allStopAccountA), "o/r", allStopTestOwner, allStopTestReason)
	if body := f.status(t, humanIn(allStopAccountB.String())); body["all_stop"] != nil {
		t.Fatalf("B campaign: all_stop %v; an A stop does not bind B", body["all_stop"])
	}
}

// allStopAcctErrCampaignRepo fails only the campaign account read.
type allStopAcctErrCampaignRepo struct{ *fakeCampaignRepo }

func (allStopAcctErrCampaignRepo) GetCampaignAccountID(context.Context, uuid.UUID) (string, error) {
	return "", errors.New("account read down")
}

// TestCampaignStatus_AllStopUnavailableOnAccountReadError: without the
// campaign's account the admission scope is unknown, so the status read
// reports all_stop_unavailable rather than guessing a scope.
func TestCampaignStatus_AllStopUnavailableOnAccountReadError(t *testing.T) {
	f := newAllStopCampaignFixture(t)
	engageAllStopForTest(t, f.fake, nil, "o/r", allStopTestOwner, allStopTestReason)
	f.s = New(Config{Addr: "127.0.0.1:0", CampaignRepo: allStopAcctErrCampaignRepo{f.cr}, AllStopStore: f.fake})
	body := f.status(t, humanIn(""))
	if body["all_stop_unavailable"] != true || body["all_stop"] != nil {
		t.Fatalf("account read error: all_stop=%v unavailable=%v; want unavailable true and no block", body["all_stop"], body["all_stop_unavailable"])
	}
}

// TestOpenAPI_RepositoryAllStopDocumented is the wire pin (V6(a)): it ties
// docs/api/v0.openapi.yaml to the repository all stop's wire. It pins the
// three /v0/all-stop routes, the AllStopBlock / AllStopStop /
// AllStopReleaseBy schemas to the json tags of the Go types every render
// marshals (allStopBlock, allStopStopPayload, allStopReleaseBy), the
// all_stop / all_stop_unavailable fields on Run, CampaignStatus and the
// host-dispatch marker's 200, and both refusal codes on every admission
// route. The mcpserver decode tests assert the same literal field names.
func TestOpenAPI_RepositoryAllStopDocumented(t *testing.T) {
	doc, _ := escapeOpenAPIDoc(t)
	for _, route := range []struct{ path, method, opID string }{
		{"/v0/all-stop", "get", "getRepositoryAllStop"},
		{"/v0/all-stop/engage", "post", "engageRepositoryAllStop"},
		{"/v0/all-stop/release", "post", "releaseRepositoryAllStop"},
	} {
		op := escapeMapAt(t, doc, "paths", route.path, route.method)
		if op["operationId"] != route.opID {
			t.Errorf("docs/api/v0.openapi.yaml %s %s operationId = %v, want %s", route.method, route.path, op["operationId"], route.opID)
		}
	}
	schemas := escapeMapAt(t, doc, "components", "schemas")
	for schema, goType := range map[string]any{
		"AllStopBlock":     allStopBlock{},
		"AllStopStop":      allStopStopPayload{},
		"AllStopReleaseBy": allStopReleaseBy{},
	} {
		props := escapeMapAt(t, schemas, schema, "properties")
		rt := reflect.TypeOf(goType)
		for i := range rt.NumField() {
			name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			if _, ok := props[name]; !ok {
				t.Errorf("docs/api/v0.openapi.yaml %s is missing %q (%s)", schema, name, rt.Name())
			}
		}
	}
	for _, at := range [][]string{
		{"components", "schemas", "Run", "properties"},
		{"components", "schemas", "CampaignStatus", "properties"},
		{"paths", "/v0/runs/{run_id}/stages/{stage_id}/host-dispatch", "post", "responses", "200", "content", "application/json", "schema", "properties"},
	} {
		props := escapeMapAt(t, doc, at...)
		for _, field := range []string{"all_stop", "all_stop_unavailable"} {
			if _, ok := props[field]; !ok {
				t.Errorf("docs/api/v0.openapi.yaml %s is missing %q", strings.Join(at, "."), field)
			}
		}
	}
	for _, path := range []string{
		"/v0/runs/{run_id}/stages/{stage_id}/host-dispatch",
		"/v0/runs/{run_id}/merge",
		"/v0/specialist-jobs",
		"/v0/specialist-jobs/{job_id}/admission",
		"/v0/runs/{run_id}/reviews/rerun",
	} {
		opYAML, _ := yaml.Marshal(escapeMapAt(t, doc, "paths", path, "post"))
		for _, code := range []string{allStopCode, allStopUnavailableCode} {
			if !strings.Contains(string(opYAML), code) {
				t.Errorf("docs/api/v0.openapi.yaml POST %s does not name %q", path, code)
			}
		}
	}
}

// --- release_by rules (#6185) -----------------------------------------------

const allStopTestWatchOwner = "watch/o/r"

// seededWatchStop engages a watch-owned stop on o/r in partition through the
// fake store and the real allstop.Engage watch arm.
func seededWatchStop(t *testing.T, store AllStopStore, partition *uuid.UUID) allstop.Stop {
	t.Helper()
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	applied, err := store.Apply(context.Background(), allstop.ApplyParams{
		Partition: partition, Repo: "o/r", Actor: allStopTestWatchOwner, ActorKind: audit.ActorAgent, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{
			Repo: "o/r", Actor: allStopTestWatchOwner, ActorKind: string(audit.ActorAgent), Agent: true, Partition: partition,
			Reason: allStopTestReason, ExpiresAt: &exp, Now: now,
			Watch: &allstop.WatchOwner{SeatID: "seat-1", Generation: 1}, WatchMaxExpiry: allstop.DefaultWatchMaxExpiry,
		})
	})
	if err != nil {
		t.Fatalf("watch engage: %v", err)
	}
	for _, s := range applied.State.Engaged {
		if s.StopID == applied.Event.StopID {
			if !s.WatchOwned() {
				t.Fatalf("seeded watch stop folds as not watch-owned: %+v", s)
			}
			return s
		}
	}
	t.Fatalf("engaged watch stop %s not in the folded state", applied.Event.StopID)
	return allstop.Stop{}
}

// TestRenderAllStopBlock_ReleaseByRules (#6185 step 7): the rule is
// OwnerWithheld when the render is ids-only or ANY stop's prose is withheld,
// else Watch when any visible stop is watch-owned, else the human rule
// (byte-identical to before). owner_subjects lists only visible owners, in
// stop order, in BOTH stop orders. Counterfactual (h): gate the withheld arm
// on idsOnly alone -> the visible-human + withheld-watch rows read the Watch
// rule and name the withheld watch owner; let a visible watch stop win over
// a withheld one -> the visible-watch + withheld-human rows read the Watch
// rule.
func TestRenderAllStopBlock_ReleaseByRules(t *testing.T) {
	store := newFakeAllStopStore()
	humanA := engageAllStopForTest(t, store, uuidPtr(allStopAccountA), "o/r", allStopTestOwner, allStopTestReason)
	watchA := seededWatchStop(t, store, uuidPtr(allStopAccountA))
	watchNull := seededWatchStop(t, newFakeAllStopStore(), nil)
	humanNull := seededStop(t, nil)
	callerA := humanIn(allStopAccountA.String())
	cases := []struct {
		name     string
		id       Identity
		stops    []allstop.Stop
		opts     []allStopRenderOption
		rule     string
		subjects []string
	}{
		{"visible human only", callerA, []allstop.Stop{humanA}, nil, allStopReleaseRule, []string{allStopTestOwner}},
		{"visible watch only", callerA, []allstop.Stop{watchA}, nil, allStopReleaseRuleWatch, []string{allStopTestWatchOwner}},
		{"visible human then watch", callerA, []allstop.Stop{humanA, watchA}, nil, allStopReleaseRuleWatch, []string{allStopTestOwner, allStopTestWatchOwner}},
		{"visible watch then human", callerA, []allstop.Stop{watchA, humanA}, nil, allStopReleaseRuleWatch, []string{allStopTestWatchOwner, allStopTestOwner}},
		{"visible human then withheld watch", callerA, []allstop.Stop{humanA, watchNull}, nil, allStopReleaseRuleOwnerWithheld, []string{allStopTestOwner}},
		{"withheld watch then visible human", callerA, []allstop.Stop{watchNull, humanA}, nil, allStopReleaseRuleOwnerWithheld, []string{allStopTestOwner}},
		{"visible watch then withheld human", callerA, []allstop.Stop{watchA, humanNull}, nil, allStopReleaseRuleOwnerWithheld, []string{allStopTestWatchOwner}},
		{"withheld human then visible watch", callerA, []allstop.Stop{humanNull, watchA}, nil, allStopReleaseRuleOwnerWithheld, []string{allStopTestWatchOwner}},
		{"ids-only watch", callerA, []allstop.Stop{watchA}, []allStopRenderOption{renderIDsOnly}, allStopReleaseRuleOwnerWithheld, nil},
		{"ids-only human", callerA, []allstop.Stop{humanA}, []allStopRenderOption{renderIDsOnly}, allStopReleaseRuleOwnerWithheld, nil},
		{"withheld human only", callerA, []allstop.Stop{humanNull}, nil, allStopReleaseRuleOwnerWithheld, nil},
		{"run-bound caller", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok"}, []allstop.Stop{watchNull}, nil, allStopReleaseRuleOwnerWithheld, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := renderAllStopBlock(tc.id, "o/r", tc.stops, time.Now(), tc.opts...)
			if b.ReleaseBy.Rule != tc.rule {
				t.Fatalf("rule = %q\nwant %q", b.ReleaseBy.Rule, tc.rule)
			}
			if b.ReleaseBy.Verb != allStopReleaseVerb {
				t.Fatalf("verb = %q, want %q", b.ReleaseBy.Verb, allStopReleaseVerb)
			}
			if !reflect.DeepEqual(b.ReleaseBy.OwnerSubjects, tc.subjects) {
				t.Fatalf("owner_subjects = %v, want %v", b.ReleaseBy.OwnerSubjects, tc.subjects)
			}
			if got := allStopReleaseByFor(tc.id, tc.stops, len(tc.opts) > 0); !reflect.DeepEqual(got, b.ReleaseBy) {
				t.Fatalf("allStopReleaseByFor = %+v, render = %+v; want the same", got, b.ReleaseBy)
			}
		})
	}
	// A prose-visible human-only render is byte-identical to the pre-#6185
	// release_by (the literal shape the MCP mirror decodes).
	got := renderJSON(t, renderAllStopBlock(callerA, "o/r", []allstop.Stop{humanA}, time.Now()).ReleaseBy)
	want := `{"rule":"the human who engaged the stop, from the stop's own partition; or a captain-tier human (the sitting captain, or a human meeting the repository's strictest human gate predicate) in a partition the stop binds","verb":"fishhawk_all_stop action=release (POST /v0/all-stop/release) with the stop_id and an acknowledgment of its reason","owner_subjects":["` + allStopTestOwner + `"]}`
	if got != want {
		t.Fatalf("visible human release_by changed:\n got %s\nwant %s", got, want)
	}
}

// TestRenderAllStopBlock_WithheldRuleDisclosesNoOwnerKind: a caller who may
// not read a stop's prose gets a byte-identical release_by and stop shape
// for a withheld HUMAN stop and a withheld WATCH stop, so neither the rule
// nor the block reveals the owner kind. Counterfactual: pick the Watch rule
// before the withheld check -> the two renders differ.
func TestRenderAllStopBlock_WithheldRuleDisclosesNoOwnerKind(t *testing.T) {
	human := seededStop(t, nil)
	watch := seededWatchStop(t, newFakeAllStopStore(), nil)
	for _, id := range []Identity{humanIn(allStopAccountB.String()), {}, {Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok"}} {
		hb := renderAllStopBlock(id, "o/r", []allstop.Stop{human}, time.Now())
		wb := renderAllStopBlock(id, "o/r", []allstop.Stop{watch}, time.Now())
		if h, w := renderJSON(t, hb.ReleaseBy), renderJSON(t, wb.ReleaseBy); h != w {
			t.Fatalf("caller %q: withheld release_by differs by owner kind:\nhuman %s\nwatch %s", id.Subject, h, w)
		}
		raw := renderJSON(t, wb)
		if strings.Contains(raw, allStopTestWatchOwner) || strings.Contains(raw, `"owner_kind"`) || strings.Contains(raw, allStopTestReason) {
			t.Fatalf("caller %q: withheld watch render discloses its owner: %s", id.Subject, raw)
		}
		if hb.ReleaseBy.Rule != allStopReleaseRuleOwnerWithheld {
			t.Fatalf("caller %q: rule = %q, want the owner-withheld rule", id.Subject, hb.ReleaseBy.Rule)
		}
	}
}

// TestAllStopReleaseRules_NameNoSubject: the three server-authored rules are
// distinct and name no subject or owner kind token a render withholds.
func TestAllStopReleaseRules_NameNoSubject(t *testing.T) {
	rules := []string{allStopReleaseRule, allStopReleaseRuleWatch, allStopReleaseRuleOwnerWithheld}
	seen := map[string]bool{}
	for _, r := range rules {
		if seen[r] {
			t.Fatalf("release rules are not distinct: %q", r)
		}
		seen[r] = true
		for _, bad := range []string{"watch/", "github:", "mcp:run:", "owner_kind"} {
			if strings.Contains(r, bad) {
				t.Fatalf("rule %q names %q", r, bad)
			}
		}
	}
	if !strings.HasPrefix(allStopReleaseRuleWatch, allStopReleaseRule+"; ") {
		t.Fatalf("the watch rule must extend the human rule: %q", allStopReleaseRuleWatch)
	}
}

// TestFakeAllStopStore_ApplyHonoursInLock (#6185 step 7): the fake runs
// InLock under its record lock after the fold and before decide; an InLock
// error is returned wrapped (errors.Is finds it) with decide never called and
// nothing appended. Counterfactual: drop the InLock call -> the error case
// appends a stop and the order case records no in_lock step.
func TestFakeAllStopStore_ApplyHonoursInLock(t *testing.T) {
	store := newFakeAllStopStore()
	sentinel := errors.New("audience unverifiable")
	decided := false
	_, err := store.Apply(context.Background(), allstop.ApplyParams{
		Repo: "o/r", Actor: allStopTestOwner, ActorKind: audit.ActorUser,
		InLock: func(context.Context, pgx.Tx) error { return sentinel },
	}, func(st allstop.State) (allstop.Event, error) {
		decided = true
		return allstop.Engage(st, allstop.EngageInput{Repo: "o/r", Actor: allStopTestOwner, Reason: allStopTestReason, Now: time.Now()})
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Apply err = %v, want the InLock error wrapped", err)
	}
	if decided {
		t.Fatal("decide ran after an InLock error")
	}
	if st, _ := store.Read(context.Background(), nil, "o/r"); len(st.Engaged) != 0 || len(store.entries) != 0 {
		t.Fatalf("an InLock error appended: engaged=%v entries=%d", st.Engaged, len(store.entries))
	}
	var order []string
	applied, err := store.Apply(context.Background(), allstop.ApplyParams{
		Repo: "o/r", Actor: allStopTestOwner, ActorKind: audit.ActorUser,
		InLock: func(ctx context.Context, tx pgx.Tx) error {
			order = append(order, "in_lock")
			// InLock may read the store (it runs without the fake's data lock).
			if _, rerr := store.ReadAdmission(ctx, allstop.AdmissionScope{Repo: "o/r"}); rerr != nil {
				return rerr
			}
			return nil
		},
	}, func(st allstop.State) (allstop.Event, error) {
		order = append(order, "decide")
		return allstop.Engage(st, allstop.EngageInput{Repo: "o/r", Actor: allStopTestOwner, Reason: allStopTestReason, Now: time.Now()})
	})
	if err != nil || applied == nil {
		t.Fatalf("Apply = %v, %v; want the engage applied", applied, err)
	}
	if !reflect.DeepEqual(order, []string{"in_lock", "decide"}) {
		t.Fatalf("order = %v, want [in_lock decide]", order)
	}
}
