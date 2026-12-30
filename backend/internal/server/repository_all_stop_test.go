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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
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
	if p.CheckLocked != nil {
		if err := p.CheckLocked(st); err != nil {
			return nil, err
		}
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
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	f.fake.readErr = errors.New("SECRET-dsn-detail")
	w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	code, details := decodeAllStopError(t, w)
	if code != allStopUnavailableCode || details["repo"] != "x/y" {
		t.Fatalf("code=%q details=%v; want repository_all_stop_unavailable naming the repo", code, details)
	}
	if strings.Contains(w.Body.String(), "SECRET-dsn-detail") {
		t.Fatalf("503 renders the read error: %s", w.Body.String())
	}
	// The admission points fail closed, so their text stays (#6631).
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Error.Message !=
		"could not read the repository all stop record, so nothing is admitted; retry, or read the stop with fishhawk_all_stop action=status" {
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
	return seedWatchStopAt(t, store, partition, time.Now().UTC())
}

func seedWatchStopAt(t *testing.T, store AllStopStore, partition *uuid.UUID, now time.Time) allstop.Stop {
	t.Helper()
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

// Literal wire contracts independent of the renderer and the MCP fixtures.
const (
	wantHumanReleaseRule = "the human who engaged the stop, from the stop's own partition; " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
	wantWatchReleaseRule = wantHumanReleaseRule + "; for a stop the officer of the watch engaged: " +
		"the watch seat whose current grant generation engaged it, from the stop's own partition, " +
		"in place of the human who engaged it, but only if there is no applicable active charter lease"
	wantWithheldReleaseRule = "the owner who engaged the stop, from the stop's own partition " +
		"(a human, or, if there is no applicable active charter lease, " +
		"the watch seat whose current grant generation engaged it); " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
)

func TestAllStopStatus_SharedClock(t *testing.T) {
	f := newAllStopMarkerFixture(t)
	st := f.implStage(run.StageStateAwaitingHostDispatch)
	f.rr.mu.Lock()
	f.rr.runs[st.RunID].Repo = "o/r"
	f.rr.mu.Unlock()
	cr := newFakeCampaignRepo()
	f.s.cfg.CampaignRepo = cr
	camp := allStopCampaignFixture{s: f.s, cr: cr, fake: f.fake, c: cr.seedCampaignWithItems("o/r", "issue:1", nil)}
	runs := allStopRunFixture{s: f.s, rr: f.rr, fake: f.fake}
	now := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	f.s.nowFunc = func() time.Time { return now }
	stop := seedWatchStopAt(t, f.fake, nil, now)
	for _, expired := range []bool{false, true} {
		if expired {
			now = *stop.ExpiresAt
		}
		w := postHostDispatch(t, f.s, st.RunID, st.ID, withHostDispatchOperator)
		var env errorEnvelope
		if w.Code != 409 || json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Error.Code != allStopCode ||
			env.Error.Message != "a repository all stop is engaged on this repository; nothing new is admitted until every binding stop is released" {
			t.Fatalf("admission at %v: %d %s", now, w.Code, w.Body)
		}
		for name, raw := range map[string]any{
			"run":       runs.getRun(t, st.RunID, humanIn(""))["all_stop"],
			"campaign":  camp.status(t, humanIn(""))["all_stop"],
			"admission": env.Error.Details,
		} {
			var b allStopBlock
			if err := json.Unmarshal([]byte(renderJSON(t, raw)), &b); err != nil || len(b.Stops) != 1 ||
				b.Stops[0].StopID != stop.StopID || b.Stops[0].Expired != expired || b.ReleaseBy.Rule != wantWatchReleaseRule {
				t.Errorf("%s at %v: want watch stop with expired=%t, got %+v (%v)", name, now, expired, b, err)
			}
		}
	}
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
	s := New(Config{})
	cases := []struct {
		name     string
		id       Identity
		stops    []allstop.Stop
		opts     []allStopRenderOption
		rule     string
		subjects []string
	}{
		{"visible human only", callerA, []allstop.Stop{humanA}, nil, wantHumanReleaseRule, []string{allStopTestOwner}},
		{"visible watch only", callerA, []allstop.Stop{watchA}, nil, wantWatchReleaseRule, []string{allStopTestWatchOwner}},
		{"visible human then watch", callerA, []allstop.Stop{humanA, watchA}, nil, wantWatchReleaseRule, []string{allStopTestOwner, allStopTestWatchOwner}},
		{"visible watch then human", callerA, []allstop.Stop{watchA, humanA}, nil, wantWatchReleaseRule, []string{allStopTestWatchOwner, allStopTestOwner}},
		{"visible human then withheld watch", callerA, []allstop.Stop{humanA, watchNull}, nil, wantWithheldReleaseRule, []string{allStopTestOwner}},
		{"withheld watch then visible human", callerA, []allstop.Stop{watchNull, humanA}, nil, wantWithheldReleaseRule, []string{allStopTestOwner}},
		{"visible watch then withheld human", callerA, []allstop.Stop{watchA, humanNull}, nil, wantWithheldReleaseRule, []string{allStopTestWatchOwner}},
		{"withheld human then visible watch", callerA, []allstop.Stop{humanNull, watchA}, nil, wantWithheldReleaseRule, []string{allStopTestWatchOwner}},
		{"ids-only watch", callerA, []allstop.Stop{watchA}, []allStopRenderOption{renderIDsOnly}, wantWithheldReleaseRule, nil},
		{"ids-only human", callerA, []allstop.Stop{humanA}, []allStopRenderOption{renderIDsOnly}, wantWithheldReleaseRule, nil},
		{"withheld human only", callerA, []allstop.Stop{humanNull}, nil, wantWithheldReleaseRule, nil},
		{"run-bound caller", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok"}, []allstop.Stop{watchNull}, nil, wantWithheldReleaseRule, nil},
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
			w := httptest.NewRecorder()
			req := withIdentity(httptest.NewRequest(http.MethodPost, "/x", nil), tc.id)
			s.writeRepositoryAllStop(w, req, "o/r", tc.stops, tc.opts...)
			_, details := decodeAllStopError(t, w)
			var rb allStopReleaseBy
			if w.Code != 409 || json.Unmarshal([]byte(renderJSON(t, details["release_by"])), &rb) != nil || !reflect.DeepEqual(rb, b.ReleaseBy) {
				t.Fatalf("admission release_by differs: %s", w.Body)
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
		if hb.ReleaseBy.Rule != wantWithheldReleaseRule {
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

// Pause the real seat transaction before Apply. Reserve both probe backends
// before the act so neither can reuse its connection, even after rollback.
type stopSeatBarrier struct {
	*watchLeasePG
	seat    watchseat.Seat
	row     *pgxpool.Conn
	entered chan uint32
	resume  chan struct{}
	pid     uint32
	gate    int64
	seatErr error // seat context at callback return, before middleware cancellation
}

func (f *watchLeasePG) pauseSeat(seat watchseat.Seat) *stopSeatBarrier {
	f.t.Helper()
	row, err := f.pool.Acquire(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(row.Release)
	b := &stopSeatBarrier{watchLeasePG: f, seat: seat, row: row, entered: make(chan uint32, 1), resume: make(chan struct{})}
	f.s.cfg.WatchSeatRepo = leaseSeatRepo{f.seats, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
		if live.ID == seat.ID {
			defer func() { b.seatErr = ctx.Err() }()
			b.entered <- tx.Conn().PgConn().PID()
			select {
			case <-b.resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return fn(ctx, tx, live)
	}}
	return b
}

func (b *stopSeatBarrier) await(ctx context.Context, done <-chan *httptest.ResponseRecorder) {
	b.t.Helper()
	select {
	case b.pid = <-b.entered:
	case w := <-done:
		b.t.Fatalf("act missed seat barrier: %d %s", w.Code, w.Body)
	case <-ctx.Done():
		b.t.Fatal(ctx.Err())
	}
	key := leaseLockKey("watch-seat", parseAccountUUID(b.seat.AccountID), b.seat.Repository)
	err := b.observer.QueryRow(ctx, "SELECT (classid::bigint << 32) | objid::bigint"+leaseLocksSQL+
		" AND granted AND mode='ShareLock'", b.pid, key).Scan(&b.gate)
	if err != nil || b.gate != key {
		b.t.Fatalf("missing shared seat gate %d on PID %d: %v", key, b.pid, err)
	}
	b.probe(false, false)
}

// An unavailable gate and a NOWAIT conflict are independent observations.
// Only the matching seat ID counts as a free row, including after retirement.
func (b *stopSeatBarrier) probe(wantGate, wantRow bool) {
	b.t.Helper()
	begin := func(conn *pgxpool.Conn) pgx.Tx {
		tx, err := conn.Begin(b.ctx)
		if err != nil {
			b.t.Fatal(err)
		}
		if err := postgres.SetTenant(b.ctx, tx, b.seat.AccountID); err != nil {
			_ = tx.Rollback(b.ctx)
			b.t.Fatal(err)
		}
		return tx
	}
	gate := begin(b.observer)
	var free bool
	err := gate.QueryRow(b.ctx, "SELECT pg_try_advisory_xact_lock($1)", b.gate).Scan(&free)
	if rb := gate.Rollback(b.ctx); err != nil || rb != nil || free != wantGate {
		b.t.Errorf("exclusive seat gate available=%t want %t: %v rollback %v", free, wantGate, err, rb)
	}
	row := begin(b.row)
	var id string
	err = row.QueryRow(b.ctx, "SELECT id::text FROM watch_seats WHERE id=$1 FOR UPDATE NOWAIT", b.seat.ID).Scan(&id)
	if rb := row.Rollback(b.ctx); rb != nil {
		b.t.Error(rb)
	}
	var pgErr *pgconn.PgError
	if wantRow {
		if err != nil || id != b.seat.ID {
			b.t.Errorf("seat row not free: got id=%q want %q: %v", id, b.seat.ID, err)
		}
	} else if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		b.t.Errorf("expected held seat row (55P03), got %q: %v", id, err)
	}
}

// Discover the exclusive waiter's PID from its exact bigint lock and verify
// that the acting backend is its blocker. No other retirement runs here.
func (f *watchLeasePG) exclusiveWaiter(holder uint32, key int64) uint32 {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(3*time.Second))
	defer cancel()
	for {
		var pid uint32
		err := f.observer.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype='advisory' AND objsubid=1
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND ((classid::bigint << 32) | objid::bigint)=$1 AND mode='ExclusiveLock' AND NOT granted
			AND $2::int=ANY(pg_blocking_pids(pid))`, key, holder).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			f.t.Fatalf("no exclusive waiter behind PID %d on %d: %v", holder, key, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (b *stopSeatBarrier) queueRetire(ctx context.Context, wg *sync.WaitGroup) func() {
	b.t.Helper()
	done := make(chan error, 1)
	wg.Go(func() {
		_, err := b.seats.Retire(ctx, b.seat.AccountID, b.seat.ID,
			watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"})
		done <- err
	})
	pid := b.exclusiveWaiter(b.pid, b.gate)
	return func() {
		b.t.Helper()
		select {
		case err := <-done:
			if err != nil || b.count("SELECT count(*) FROM watch_seats WHERE id=$1 AND retired_at IS NOT NULL", b.seat.ID) != 1 {
				b.t.Fatalf("retirement PID %d did not retire seat %s: %v", pid, b.seat.ID, err)
			}
		case <-ctx.Done():
			b.t.Fatalf("retirement PID %d did not finish: %v", pid, ctx.Err())
		}
	}
}

func (f *watchLeasePG) holdRecord(key int64) pgx.Tx {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(f.ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

// Retain the real chained appender for the live notice audience. Count
// refusal attempts even when the HTTP caller's own deadline has expired.
type stopTimeoutAudit struct {
	audit.Repository
	audit.GuardedChainAppender
	attempts int
	bounded  bool
}

func (a *stopTimeoutAudit) AppendGlobalChained(ctx context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	if p.Category == auditWatchActionRefused {
		a.attempts++
		end, ok := ctx.Deadline()
		a.bounded = ok && ctx.Err() == nil && time.Until(end) <= watchAllStopRefusalTimeout
	}
	return a.Repository.AppendGlobalChained(ctx, p)
}

func TestWatchAllStopPG_WaitAndRetire(t *testing.T) {
	for _, tc := range []struct {
		name             string
		act              allStopAct
		tenant, ordering bool
	}{
		{"A-engage", allStopActEngage, true, false},
		{"A-release", allStopActRelease, true, false},
		{"A-release-ordering", allStopActRelease, true, true},
		{"NULL-engage", allStopActEngage, false, false},
		{"NULL-release", allStopActRelease, false, false},
	} {
		for _, limit := range []string{"outer", "caller", "apply", "retire", "post-lock"} {
			if limit == "post-lock" && tc.ordering {
				continue // stall after acquiring the record, once per verb
			}
			t.Run(tc.name+"/"+limit, func(t *testing.T) {
				f := newWatchLeasePG(t)
				var part *uuid.UUID
				if tc.tenant {
					part = &f.a
				}
				key := leaseLockKey("allstop", part, allStopVerbRepo)
				if tc.ordering {
					key = leaseOrderKey(allStopVerbRepo)
				}
				f.testSeatTimeout(part, key, tc.act, limit)
			})
		}
	}
}

func (f *watchLeasePG) testSeatTimeout(part *uuid.UUID, key int64, act allStopAct, limit string) {
	t := f.t
	seat := f.attach(part, allStopVerbRepo)
	stop, body := "", watchEngageBody(seat.Repository, inHours(1))
	if act == allStopActRelease {
		stop = f.seed(seat)
		body = releaseBody(seat.Repository, stop)
	}
	var logs bytes.Buffer
	f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	b := f.pauseSeat(seat)
	rec := &stopTimeoutAudit{Repository: f.s.cfg.AuditRepo, GuardedChainAppender: f.s.cfg.AuditRepo.(audit.GuardedChainAppender)}
	f.s.cfg.AuditRepo = rec
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(8*time.Second))
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	caller := ctx
	short := timescale.D(800 * time.Millisecond)
	outer := short
	apply := &humanWaitStore{Store: f.store}
	if limit == "caller" || limit == "apply" {
		outer = timescale.D(5 * time.Second)
		if limit == "caller" {
			var stopCaller context.CancelFunc
			caller, stopCaller = context.WithTimeout(ctx, short)
			defer stopCaller()
		} else {
			f.s.cfg.AllStopStore = apply
		}
	}
	setVar(t, &watchAllStopActTimeout, outer)
	var holder pgx.Tx
	stalled := make(chan struct{})
	code := allStopUnavailableCode
	if limit == "post-lock" {
		code = "watch_notice_audience_unverifiable"
		setVar(t, &watchAllStopAudience, func(c context.Context, tx pgx.Tx, p *uuid.UUID, repo string) (watchAudience, error) {
			if repo == seat.Repository {
				close(stalled)
				select {
				case <-c.Done():
					return watchAudience{}, errWatchAudienceUnverifiable
				case <-time.After(timescale.D(3 * time.Second)):
				}
			}
			return watchAllStopAudienceTx(c, tx, p, repo)
		})
	} else {
		holder = f.holdRecord(key)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	wg.Go(func() { done <- f.serve(caller, seat, act, body) })
	b.await(ctx, done)
	var checkSingle func()
	if act == allStopActEngage && part != nil && (limit == "outer" || limit == "caller") {
		checkSingle = b.holdSingle(limit == "outer")
	}
	close(b.resume)
	if holder != nil {
		f.waitBlocked(b.pid, holder.Conn().PgConn().PID(), key)
	} else {
		select {
		case <-stalled:
			if !f.lockMode(b.pid, key, "ExclusiveLock") {
				t.Fatal("post-lock stall did not hold the record")
			}
		case <-ctx.Done():
			t.Fatal("did not reach post-lock stall")
		}
	}
	var retired func()
	if limit == "retire" {
		retired = b.queueRetire(ctx, &wg)
	}
	// If the deadline disappears, let the working act commit before the
	// longer safety deadline. Never unblock the normal timeout path here.
	var w *httptest.ResponseRecorder
	select {
	case w = <-done:
	case <-time.After(timescale.D(3 * time.Second)):
		if holder != nil {
			_ = holder.Rollback(f.ctx)
		}
		w = <-done
		t.Fatalf("missed %s deadline: late unblock returned %d %s", limit, w.Code, w.Body)
	}
	f.check(seat, stop, w, 503, code)
	if rec.attempts != 1 || !rec.bounded {
		t.Errorf("got %d watch refusal attempts, bounded=%t", rec.attempts, rec.bounded)
	}
	if holder != nil && act == allStopActEngage {
		found := false
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var event struct {
				Path, Code, Cause string
				Details           struct{ Repo string }
			}
			if json.Unmarshal([]byte(line), &event) == nil && event.Code == allStopUnavailableCode &&
				event.Path == "/v0/all-stop/engage" && event.Details.Repo == seat.Repository && strings.Contains(event.Cause, "record lock") {
				found = true
			}
		}
		if !found {
			t.Errorf("missing engage lock failure for %s in %s", seat.Repository, logs.String())
		}
	}
	if limit != "apply" && !errors.Is(b.seatErr, context.DeadlineExceeded) {
		t.Errorf("expected seat deadline, got %v", b.seatErr)
	}
	if limit == "apply" && (!errors.Is(apply.err, context.DeadlineExceeded) || apply.decided || b.seatErr != nil) {
		t.Fatalf("expected acquisition timeout before decide with live outer request: %v decided=%t", apply.err, apply.decided)
	}
	if limit == "caller" && !errors.Is(caller.Err(), context.DeadlineExceeded) {
		t.Fatal("earlier caller deadline did not fire")
	}
	if retired != nil {
		retired()
	} else if live, err := f.seats.GetLive(f.ctx, seat.AccountID, seat.Repository); err != nil || live.ID != seat.ID {
		t.Fatalf("lost live seat: %+v %v", live, err)
	}
	// pgx can close a cancelled connection asynchronously.
	until := time.Now().Add(timescale.D(3 * time.Second))
	for f.lockMode(b.pid, b.gate, "ShareLock") {
		if time.Now().After(until) {
			t.Fatal("timed-out backend retained its seat gate")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if checkSingle != nil {
		checkSingle()
	}
	b.probe(true, true)
	f.s.cfg.AllStopStore = f.store
	f.s.cfg.WatchSeatRepo = f.seats
	other := f.attach(part, "acme/other")
	if w := f.serve(ctx, other, allStopActEngage, watchEngageBody(other.Repository, inHours(1))); w.Code != 200 {
		t.Fatalf("other repository blocked: %d %s", w.Code, w.Body)
	}
	if holder != nil {
		if !f.lockMode(holder.Conn().PgConn().PID(), key, "ExclusiveLock") {
			t.Fatal("controller freed the record before cleanup completed")
		}
		if err := holder.Rollback(f.ctx); err != nil {
			t.Fatal(err)
		}
		if retired == nil {
			if w := f.serve(ctx, seat, act, body); w.Code != 200 {
				t.Fatalf("unblocked %s: %d %s", act, w.Code, w.Body)
			}
		}
	}
}

// Hold just one lock across timeout. After the acting backend exits,
// only that lock's probe should still report a conflict.
func (b *stopSeatBarrier) holdSingle(gate bool) func() {
	tx, err := b.pool.Begin(b.ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err = postgres.SetTenant(b.ctx, tx, b.seat.AccountID); err != nil {
		b.t.Fatal(err)
	}
	if gate {
		_, err = tx.Exec(b.ctx, "SELECT pg_advisory_xact_lock_shared($1)", b.gate)
	} else {
		var id string
		err = tx.QueryRow(b.ctx, "SELECT id::text FROM watch_seats WHERE id=$1 FOR SHARE", b.seat.ID).Scan(&id)
	}
	if err != nil {
		b.t.Fatal(err)
	}
	return func() {
		b.probe(!gate, gate)
		if err := tx.Rollback(b.ctx); err != nil {
			b.t.Fatal(err)
		}
	}
}

// B either holds both ordered locks, waits for its account while sharing
// ordering, or waits for ordering behind an exclusive NULL holder. Test the
// actual release handler and the future activation path in the same states.
func TestWatchAllStopPG_AccountIndependence(t *testing.T) {
	for _, peer := range []string{"release", "activation"} {
		for _, position := range []string{"holding", "waiting-B", "waiting-ordering"} {
			t.Run(peer+"/"+position, func(t *testing.T) {
				f := newWatchLeasePG(t)
				f.testAccountIndependence(peer, position)
			})
		}
	}
}

func (f *watchLeasePG) humanAct(ctx context.Context, account, repo string, act allStopAct, stop string) *httptest.ResponseRecorder {
	id := allStopHuman(allStopTestOwner, account)
	body := engageBody(repo, "emergency")
	if act == allStopActRelease {
		body = releaseBody(repo, stop)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.WithValue(ctx, ctxKeyIdentity, id), http.MethodPost, "/v0/all-stop/"+string(act), strings.NewReader(body))
	f.handler.ServeHTTP(w, req)
	return w
}

// Compare the HTTP result with a committed row on the observer connection
// and the repository fold. A success response alone cannot prove progress.
func (f *watchLeasePG) checkAccountAct(part *uuid.UUID, w *httptest.ResponseRecorder, actor, target string) {
	f.t.Helper()
	category := allstop.CategoryEngaged
	if target != "" {
		category = allstop.CategoryReleased
	}
	var out allStopVerbResponse
	err := json.Unmarshal(w.Body.Bytes(), &out)
	// Select by the request, independently of any response fields.
	var rows int
	var seq int64
	var id string
	readErr := f.observer.QueryRow(f.ctx, `SELECT count(*),coalesce(max(sequence),0),coalesce(max(payload->>'stop_id'),'')
		FROM audit_entries WHERE category=$1 AND account_id IS NOT DISTINCT FROM $2 AND actor_subject=$3 AND payload->>'repo'=$4
		AND (($5::text='' AND payload->>'reason' IN ('emergency','watch hold')) OR payload->>'stop_id'=$5)`,
		category, part, actor, allStopVerbRepo, target).Scan(&rows, &seq, &id)
	if readErr != nil {
		f.t.Fatal(readErr)
	}
	if err != nil || w.Code != 200 || rows != 1 || seq != out.AuditSequence || id != out.Stop.StopID {
		f.t.Fatalf("A %s by %s while B outstanding: HTTP %d committed rows=%d %s", category, actor, w.Code, rows, w.Body)
	}
	st, err := f.store.Read(f.ctx, part, allStopVerbRepo)
	if err != nil {
		f.t.Fatal(err)
	}
	if target == "" {
		for _, stop := range st.Engaged {
			if stop.StopID == out.Stop.StopID && stop.OwnerSubject == actor {
				return
			}
		}
	} else {
		for _, rel := range st.Released {
			if rel.Stop.StopID == target {
				return
			}
		}
	}
	f.t.Fatalf("A fold missing %s %s", category, out.Stop.StopID)
}

func (f *watchLeasePG) testAccountIndependence(peer, position string) {
	t := f.t
	const repo = allStopVerbRepo
	a, b := f.attach(&f.a, repo), f.attach(&f.b, repo)
	unscoped := engageAllStopForTest(t, f.store, nil, repo, allStopTestOwner, "seeded emergency")
	human := engageAllStopForTest(t, f.store, &f.a, repo, allStopTestOwner, "seeded emergency")
	bStop := f.seed(b)
	barrier := f.pauseSeat(a)
	ordering, own := leaseOrderKey(repo), leaseLockKey("allstop", &f.b, repo)
	waitKey := own
	if position == "waiting-ordering" {
		waitKey = ordering
	}
	var blocker pgx.Tx
	if position != "holding" {
		blocker = f.holdRecord(waitKey)
	}

	long, cancel := context.WithTimeout(f.ctx, timescale.D(12*time.Second))
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	started, locked, resume := make(chan uint32, 1), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	pause := func(ctx context.Context) error {
		close(locked)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if peer == "activation" {
		writer := f.beginActivation(&f.b, repo)
		wg.Go(func() {
			started <- writer.Conn().PgConn().PID()
			err := publishLease(long, writer, &f.b, repo)
			if err == nil {
				err = pause(long)
			}
			if err == nil {
				err = writer.Commit(long)
			}
			done <- err
		})
	} else {
		f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
			if p.Partition == nil || *p.Partition != f.b {
				return
			}
			started <- p.Tx.Conn().PgConn().PID()
			next := p.InLock
			p.InLock = func(c context.Context, tx pgx.Tx) error {
				if err := pause(c); err != nil {
					return err
				}
				return next(c, tx)
			}
		}}
		wg.Go(func() {
			w := f.serve(long, b, allStopActRelease, releaseBody(repo, bStop))
			if w.Code != 200 {
				done <- fmt.Errorf("B release: %d %s", w.Code, w.Body)
				return
			}
			done <- nil
		})
	}
	var pid uint32
	select {
	case pid = <-started:
	case err := <-done:
		t.Fatalf("B did not start: %v", err)
	case <-long.Done():
		t.Fatal(long.Err())
	}
	if blocker == nil {
		select {
		case <-locked:
		case err := <-done:
			t.Fatalf("B never held the record: %v", err)
		case <-long.Done():
			t.Fatal(long.Err())
		}
	}
	checkB := func() {
		t.Helper()
		if blocker != nil {
			f.waitBlocked(pid, blocker.Conn().PgConn().PID(), waitKey)
		}
		if f.lockMode(pid, ordering, "ShareLock") != (position != "waiting-ordering") || f.lockMode(pid, own, "ExclusiveLock") != (position == "holding") {
			t.Fatalf("PID %d lost expected B locks while %s", pid, position)
		}
	}
	checkB()
	short, finish := context.WithTimeout(long, timescale.D(3*time.Second))
	defer finish()
	f.checkAccountAct(&f.a, f.humanAct(short, a.AccountID, repo, allStopActEngage, ""), allStopTestOwner, "")
	f.checkAccountAct(&f.a, f.humanAct(short, a.AccountID, repo, allStopActRelease, human.StopID), allStopTestOwner, human.StopID)
	f.checkAccountAct(nil, f.humanAct(short, "", repo, allStopActEngage, ""), allStopTestOwner, "")
	f.checkAccountAct(nil, f.humanAct(short, "", repo, allStopActRelease, unscoped.StopID), allStopTestOwner, unscoped.StopID)
	if w := f.humanAct(short, a.AccountID, "acme/other", allStopActEngage, ""); w.Code != 200 {
		t.Fatalf("other repo: %d %s", w.Code, w.Body)
	}
	// A watch engagement must hold its own live seat until commit, and
	// retirement must finish while B is still in the observed state.
	engaged := make(chan *httptest.ResponseRecorder, 1)
	wg.Go(func() { engaged <- f.serve(short, a, allStopActEngage, watchEngageBody(repo, inHours(1))) })
	barrier.await(short, engaged)
	retired := barrier.queueRetire(short, &wg)
	close(barrier.resume)
	f.checkAccountAct(&f.a, <-engaged, a.Subject(), "")
	retired()
	barrier.probe(true, true)
	checkB()

	// The shared ordering key also admits a release from another account.
	if position != "waiting-ordering" {
		next := f.attach(&f.a, repo)
		aStop := f.seed(next)
		f.checkAccountAct(&f.a, f.serve(short, next, allStopActRelease, releaseBody(repo, aStop)), next.Subject(), aStop)
		checkB()
	}
	close(resume)
	if blocker != nil {
		if err := blocker.Rollback(long); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Queue both human verbs behind a holder after several watches have
// started. Release one target in the holder to make the pre-read stale.
func TestWatchAllStopPG_HumanPriority(t *testing.T) {
	for _, tenant := range []bool{false, true} {
		t.Run(fmt.Sprintf("tenant=%t", tenant), func(t *testing.T) {
			f := newWatchLeasePG(t)
			var part *uuid.UUID
			if tenant {
				part = &f.a
			}
			seat := f.attach(part, allStopVerbRepo)
			human := engageAllStopForTest(t, f.store, part, seat.Repository, allStopTestOwner, "seeded emergency")
			targets := []string{f.seed(seat), f.seed(seat), f.seed(seat)}
			key := leaseLockKey("allstop", part, seat.Repository)
			holder := f.holdRecord(key)
			pid := holder.Conn().PgConn().PID()
			if err := postgres.SetTenant(f.ctx, holder, seat.AccountID); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(f.ctx, timescale.D(8*time.Second))
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			started := make(chan uint32, len(targets))
			f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
				if p.OrderWithCharter {
					started <- p.Tx.Conn().PgConn().PID()
				}
			}}
			results := make([]*httptest.ResponseRecorder, len(targets))
			var first uint32
			for i, id := range targets {
				wg.Go(func() { results[i] = f.requestAct(ctx, seat, allStopActRelease, releaseBody(seat.Repository, id)) })
				select {
				case watch := <-started:
					if i == 0 {
						first = watch
					}
					if !tenant && i > 0 {
						f.waitBlocked(watch, first, leaseOrderKey(seat.Repository))
					} else {
						f.waitBlocked(watch, pid, key)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			var engage, release *httptest.ResponseRecorder
			wg.Go(func() { engage = f.humanAct(ctx, seat.AccountID, seat.Repository, allStopActEngage, "") })
			f.exclusiveWaiter(pid, key)
			wg.Go(func() { release = f.humanAct(ctx, seat.AccountID, seat.Repository, allStopActRelease, human.StopID) })
			for f.count("SELECT count(*) FROM pg_locks WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND locktype='advisory' AND objsubid=1 AND NOT granted AND ((classid::bigint << 32) | objid::bigint)=$1", key) != 2 {
				select {
				case <-ctx.Done():
					t.Fatal("expected only two human waiters")
				case <-time.After(10 * time.Millisecond):
				}
			}
			_, err := f.store.Apply(ctx, allstop.ApplyParams{Tx: holder, Partition: part, Repo: seat.Repository, Actor: "github:cap", ActorKind: audit.ActorUser, Timestamp: time.Now()}, func(st allstop.State) (allstop.Event, error) {
				return allstop.Release(st, allstop.ReleaseInput{Repo: seat.Repository, StopID: targets[0], Partition: part, Actor: "github:cap", ActorKind: "user", Authority: allstop.AuthoritySittingCaptain, Acknowledgment: "cleared"})
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			drainWatchAllStop(f.s)
			f.checkAccountAct(part, engage, allStopTestOwner, "")
			f.checkAccountAct(part, release, allStopTestOwner, human.StopID)
			if results[0].Code != 409 || allStopErrCode(t, results[0]) != "all_stop_already_released" ||
				f.count("SELECT count(*) FROM audit_entries WHERE category=$1 AND payload->>'stop_id'=$2", allstop.CategoryReleased, targets[0]) != 1 {
				t.Fatalf("stale target: %d %s", results[0].Code, results[0].Body)
			}
			for i := 1; i < len(targets); i++ {
				f.checkAccountAct(part, results[i], seat.Subject(), targets[i])
			}
			if f.count(`SELECT count(*) FROM audit_entries WHERE category=$1 AND actor_subject=$2
				AND sequence > (SELECT max(sequence) FROM audit_entries WHERE actor_subject=$3 AND category=ANY($4))`,
				allstop.CategoryReleased, seat.Subject(), allStopTestOwner, allstop.Categories()) != 2 {
				t.Fatal("watch release overtook a queued human")
			}
		})
	}
}

func TestWatchAllStopPG_WaitingHumanDoesNotBlockRetirement(t *testing.T) {
	for _, tenant := range []bool{false, true} {
		t.Run(fmt.Sprintf("tenant=%t", tenant), func(t *testing.T) {
			f := newWatchLeasePG(t)
			var part *uuid.UUID
			account := ""
			if tenant {
				part = &f.a
				account = part.String()
			}
			seat := f.attach(&f.b, allStopVerbRepo)
			id := f.seed(seat)
			b := f.pauseSeat(seat)
			key := leaseLockKey("allstop", part, seat.Repository)
			holder := f.holdRecord(key)
			ctx, cancel := context.WithTimeout(f.ctx, timescale.D(5*time.Second))
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			human, watch := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
			wg.Go(func() { human <- f.humanAct(ctx, account, seat.Repository, allStopActEngage, "") })
			waiter := f.exclusiveWaiter(holder.Conn().PgConn().PID(), key)
			wg.Go(func() { watch <- f.serve(ctx, seat, allStopActRelease, releaseBody(seat.Repository, id)) })
			b.await(ctx, watch)
			retired := b.queueRetire(ctx, &wg)
			close(b.resume)
			f.checkAccountAct(&f.b, <-watch, seat.Subject(), id)
			retired()
			if f.count("SELECT count(*)"+leaseLocksSQL+" AND NOT granted", waiter, key) != 1 {
				t.Fatal("human no longer waiting")
			}
			if err := holder.Rollback(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.checkAccountAct(part, <-human, allStopTestOwner, "")
		})
	}
}

func TestWatchAllStopPG_ReleasedBeforeLeaseCheck(t *testing.T) {
	f := newWatchLeasePG(t)
	seat := f.attach(&f.a, allStopVerbRepo)
	stop := f.seed(seat)
	key := leaseLockKey("allstop", &f.a, seat.Repository)
	human := f.holdRecord(key)
	if err := postgres.SetTenant(f.ctx, human, seat.AccountID); err != nil {
		t.Fatal(err)
	}
	started := make(chan uint32, 1)
	f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
		started <- p.Tx.Conn().PgConn().PID()
	}}
	f.s.cfg.CharterLeases = leaseReadFunc(func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) {
		t.Error("stale target reached active lease")
		return true, nil
	})
	setVar(t, &watchAllStopAudience, func(context.Context, pgx.Tx, *uuid.UUID, string) (watchAudience, error) {
		t.Error("stale target scanned audience")
		return watchAudience{}, nil
	})
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(8*time.Second))
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	done := make(chan *httptest.ResponseRecorder, 1)
	wg.Go(func() { done <- f.requestAct(ctx, seat, allStopActRelease, releaseBody(seat.Repository, stop)) })
	select {
	case pid := <-started:
		f.waitBlocked(pid, human.Conn().PgConn().PID(), key)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := f.store.Apply(ctx, allstop.ApplyParams{Tx: human, Partition: &f.a, Repo: seat.Repository, Actor: "github:cap", ActorKind: audit.ActorUser, Timestamp: time.Now()}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, allstop.ReleaseInput{Repo: seat.Repository, StopID: stop, Partition: &f.a, Actor: "github:cap", ActorKind: "user", Authority: allstop.AuthoritySittingCaptain, Acknowledgment: "cleared"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := human.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	w := <-done
	if w.Code != 409 || allStopErrCode(t, w) != "all_stop_already_released" ||
		f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryReleased) != 1 ||
		f.count("SELECT count(*) FROM audit_entries WHERE category=$1 AND actor_subject=$2", allstop.CategoryReleased, seat.Subject()) != 0 {
		t.Fatalf("expected only the human release, watch got %d %s", w.Code, w.Body)
	}
}
