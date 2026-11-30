package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The #5683 slice-0 projections over the watch-status fixture (fakes for the
// run, audit, concurrency and merge-queue stores), so the merge-queue read and
// the watch status can be read on the SAME fixture and a stage-list or slot
// read error injected per run.

const headOfLineWireVerifyGroup = "host:h1:local-verify"

// headOfLineWireLive seeds a run whose newest implement stage is in state st
// and a LIVE entry for it with recorded phase recorded at anchored head h1.
func headOfLineWireLive(f *wstFixture, st run.StageState, recorded mergequeue.Phase) (*run.Run, *run.Stage, uuid.UUID) {
	r, impl := f.run("", false)
	impl.State = st
	base := mergequeue.Base{Repo: wstRepo, BaseRef: "main"}
	f.queue.bases = []mergequeue.Base{base}
	id := uuid.New()
	f.queue.entries[base] = []mergequeue.Entry{{ID: id, RunID: r.ID, Repo: wstRepo, BaseRef: "main",
		State: mergequeue.StateLive, Phase: recorded, EnqueuedAt: wsNow.Add(-time.Hour), AnchoredHeadSHA: "h1"}}
	return r, impl, id
}

// headOfLineWireQueueRead drives handleGetMergeQueue for wstRepo.
func headOfLineWireQueueRead(t *testing.T, f *wstFixture, id Identity) (mergeQueueReadResponse, string) {
	t.Helper()
	owner, name, _ := strings.Cut(wstRepo, "/")
	req := httptest.NewRequest(http.MethodGet, "/v0/repos/"+wstRepo+"/merge-queue", nil)
	req.SetPathValue("owner", owner)
	req.SetPathValue("name", name)
	w := httptest.NewRecorder()
	f.server().handleGetMergeQueue(w, withIdentity(req, id))
	if w.Code != http.StatusOK {
		t.Fatalf("merge-queue read = %d:\n%s", w.Code, w.Body.String())
	}
	var resp mergeQueueReadResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Bases) != 1 || len(resp.Bases[0].Entries) != 1 || resp.Bases[0].HeadOfLine == nil {
		t.Fatalf("merge-queue read = %s, want one base with one entry and a head of line", w.Body.String())
	}
	return resp, w.Body.String()
}

// headOfLineWirePhaseCase is one derived-phase fixture.
type headOfLineWirePhaseCase struct {
	name      string
	state     run.StageState
	slot      *concurrency.Status
	stagesErr bool
	unwired   bool
	wantPhase string
	wantGroup string
	wantPos   int
	wantNext  string
	wantStage bool
	// watchOmits: the watch overlay omits the phase (phase_unavailable)
	// while the queue read keeps the recorded one.
	watchOmits bool
}

func headOfLineWirePhaseCases() []headOfLineWirePhaseCase {
	return []headOfLineWirePhaseCase{
		{name: "1 pending no slot row", state: run.StageStatePending, wantPhase: watchQueuePhaseVerifyNotDispatched,
			wantNext: headOfLineWireVerifyNextStep, wantStage: true},
		{name: "2 fresh queued row at position 2", state: run.StageStatePending,
			slot:      &concurrency.Status{State: concurrency.SlotQueued, GroupKey: headOfLineWireVerifyGroup, Limit: 1, Position: 2, WaiterLive: true},
			wantPhase: watchQueuePhaseVerifyQueued, wantGroup: headOfLineWireVerifyGroup, wantPos: 2, wantStage: true},
		{name: "3 dispatched", state: run.StageStateDispatched, wantPhase: watchQueuePhaseVerifying, wantStage: true},
		{name: "4 queued row past QueueTTL", state: run.StageStatePending,
			slot:      &concurrency.Status{State: concurrency.SlotQueued, GroupKey: headOfLineWireVerifyGroup, Limit: 1, Position: 2},
			wantPhase: watchQueuePhaseVerifyNotDispatched, wantNext: headOfLineWireVerifyNextStep, wantStage: true},
		{name: "5 succeeded", state: run.StageStateSucceeded, wantPhase: watchQueuePhaseVerifySettled, wantStage: true},
		{name: "6 failed", state: run.StageStateFailed, wantPhase: watchQueuePhaseVerifySettled, wantStage: true},
		{name: "7 awaiting_scope_decision", state: run.StageStateAwaitingScopeDecision,
			wantPhase: watchQueuePhaseVerifyAwaitingScopeDecision, wantStage: true},
		{name: "8 stage-list read error", state: run.StageStatePending, stagesErr: true,
			wantPhase: watchQueuePhaseVerifying, watchOmits: true},
		{name: "9 awaiting_input", state: run.StageStateAwaitingInput, wantPhase: watchQueuePhaseVerifying, watchOmits: true},
		{name: "10 concurrency store unwired, pass pending", state: run.StageStatePending, unwired: true,
			wantPhase: watchQueuePhaseVerifying, watchOmits: true},
	}
}

func headOfLineWireSetup(t *testing.T, tc headOfLineWirePhaseCase) (*wstFixture, *run.Stage) {
	f := newWatchStatusFixture(t)
	r, impl, _ := headOfLineWireLive(f, tc.state, mergequeue.PhaseVerifying)
	if tc.slot != nil {
		f.conc.rows[impl.ID] = *tc.slot
	}
	if tc.stagesErr {
		f.runs.stagesErr[r.ID] = errors.New("stage list unreadable")
	}
	if tc.unwired {
		f.cfg.Concurrency = nil
	}
	return f, impl
}

// TestMergeQueueRead_HeadOfLineWireDerivedPhase (#5683 done-means 3): a LIVE
// entry with recorded phase verifying reads the phase its pass stage derives,
// on entries[] AND head_of_line, with verify_stage_id, the verify_queue_* slot
// fields and verify_next_step; where the watch overlay omits the phase the
// recorded verifying is kept with no verify_* field. next_step (the yield
// remedy) is never used. Counterfactuals: the projection keeps the recorded
// phase → 1, 2, 4, 5, 6, 7 RED; an omitted watch phase mapped to "" → 8, 9,
// 10 RED.
func TestMergeQueueRead_HeadOfLineWireDerivedPhase(t *testing.T) {
	for _, tc := range headOfLineWirePhaseCases() {
		t.Run(tc.name, func(t *testing.T) {
			f, impl := headOfLineWireSetup(t, tc)
			resp, raw := headOfLineWireQueueRead(t, f, wstIdentity(""))
			e, h := resp.Bases[0].Entries[0], resp.Bases[0].HeadOfLine
			for _, got := range []struct {
				where  string
				phase  string
				fields headOfLineWireFields
				next   string
			}{{"entries[0]", e.Phase, e.headOfLineWireFields, e.NextStep}, {"head_of_line", h.Phase, h.headOfLineWireFields, h.NextStep}} {
				if got.phase != tc.wantPhase {
					t.Errorf("%s phase = %q, want %q\n%s", got.where, got.phase, tc.wantPhase, raw)
				}
				wantStage := ""
				if tc.wantStage {
					wantStage = impl.ID.String()
				}
				if got.fields.VerifyStageID != wantStage {
					t.Errorf("%s verify_stage_id = %q, want %q", got.where, got.fields.VerifyStageID, wantStage)
				}
				if got.fields.VerifyQueueGroup != tc.wantGroup || got.fields.VerifyQueuePosition != tc.wantPos {
					t.Errorf("%s verify_queue = %q/%d, want %q/%d", got.where, got.fields.VerifyQueueGroup, got.fields.VerifyQueuePosition, tc.wantGroup, tc.wantPos)
				}
				if tc.wantGroup != "" && got.fields.VerifyQueueStatus != stageConcurrencyStatusQueued {
					t.Errorf("%s verify_queue_status = %q, want queued", got.where, got.fields.VerifyQueueStatus)
				}
				if got.fields.VerifyNextStep != tc.wantNext || got.next != "" {
					t.Errorf("%s verify_next_step = %q next_step = %q, want %q and none", got.where, got.fields.VerifyNextStep, got.next, tc.wantNext)
				}
			}
		})
	}
}

// TestMergeQueueRead_HeadOfLineWireAgreesWithWatch (#5683 constraint 1b): on
// the same fixture the merge-queue read and the watch overlay report the same
// phase on every successfully-read state; where watch omits the phase
// (phase_unavailable) the queue read keeps verifying, the one documented
// difference. Counterfactual: a local switch that leaves a succeeded pass
// verifying → fixture 5 RED.
func TestMergeQueueRead_HeadOfLineWireAgreesWithWatch(t *testing.T) {
	for _, tc := range headOfLineWirePhaseCases() {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := headOfLineWireSetup(t, tc)
			resp, _ := headOfLineWireQueueRead(t, f, wstIdentity(""))
			raw, m := f.body(wstIdentity(""))
			q, _ := m["merge_queue"].([]any)
			if len(q) != 1 {
				t.Fatalf("watch merge_queue = %v, want one base:\n%s", q, raw)
			}
			entries, _ := q[0].(map[string]any)["entries"].([]any)
			if len(entries) != 1 {
				t.Fatalf("watch entries = %v, want one", entries)
			}
			we := entries[0].(map[string]any)
			watchPhase, hasPhase := we["phase"].(string)
			if tc.watchOmits {
				if hasPhase || we["phase_unavailable"] != true {
					t.Fatalf("watch entry = %v, want the phase omitted with phase_unavailable", we)
				}
				if resp.Bases[0].Entries[0].Phase != watchQueuePhaseVerifying {
					t.Fatalf("queue read phase = %q, want the recorded verifying kept", resp.Bases[0].Entries[0].Phase)
				}
				return
			}
			if watchPhase != resp.Bases[0].Entries[0].Phase {
				t.Fatalf("watch phase %q != queue read phase %q", watchPhase, resp.Bases[0].Entries[0].Phase)
			}
		})
	}
}

// TestMergeQueueRead_HeadOfLineWireRecordedPhasesUnprojected: a held entry,
// and a live entry whose recorded phase is not verifying, keep their recorded
// phase with no verify_* field.
func TestMergeQueueRead_HeadOfLineWireRecordedPhasesUnprojected(t *testing.T) {
	f := newWatchStatusFixture(t)
	headOfLineWireLive(f, run.StageStatePending, mergequeue.PhaseAdvancing)
	resp, _ := headOfLineWireQueueRead(t, f, wstIdentity(""))
	if e := resp.Bases[0].Entries[0]; e.Phase != string(mergequeue.PhaseAdvancing) || e.headOfLineWireFields != (headOfLineWireFields{}) {
		t.Fatalf("advancing entry = %+v, want the recorded phase and no projection", e)
	}
}

// headOfLineWireRefusalRow builds a merge_queue_overlap_refused row.
func headOfLineWireRefusalRow(seq int64, head string, blocking, undetermined int, firstPaths int) *audit.Entry {
	bs := make([]mergeOverlapBlocker, 0, blocking)
	for i := 0; i < blocking; i++ {
		n := 1
		if i == 0 {
			n = firstPaths
		}
		paths := make([]string, 0, n)
		for j := 0; j < n; j++ {
			paths = append(paths, fmt.Sprintf("pkg/b%02d/f%02d.go", i, j))
		}
		bs = append(bs, mergeOverlapBlocker{RunID: fmt.Sprintf("run-%02d", i), IssueRef: "issue:7", StageID: fmt.Sprintf("stage-%02d", i),
			StageType: "implement", StageState: "running", Paths: paths})
	}
	payload, _ := json.Marshal(map[string]any{
		"head_sha": head, "refused_code": mergeCodeOverlappingImplement, "refused_reason": "",
		"blocking_count": blocking, "undetermined_count": undetermined, "blocking": bs, "undetermined": []mergeOverlapBlocker{},
	})
	return &audit.Entry{ID: uuid.New(), Category: CategoryMergeQueueOverlapRefused, Sequence: seq, Timestamp: wsNow, Payload: payload}
}

// TestMergeQueueRead_HeadOfLineWireMergeRefusalCapped (#5683 constraint 3):
// a recorded refusal with 11 blockers, the first with 12 paths, plus 3
// undetermined, projects blocking length 8, blocking_count 11,
// undetermined_count 3, blocking[0].paths length 8 and path_count 12, in
// recorded order. Counterfactuals: drop the blocker cap (11), the path cap
// (12), or set blocking_count from the capped length (8) → RED.
func TestMergeQueueRead_HeadOfLineWireMergeRefusalCapped(t *testing.T) {
	f := newWatchStatusFixture(t)
	r, _, _ := headOfLineWireLive(f, run.StageStateSucceeded, mergequeue.PhasePassed)
	f.aud.rows = map[uuid.UUID]map[string][]*audit.Entry{r.ID: {CategoryMergeQueueOverlapRefused: {headOfLineWireRefusalRow(5, "h1", 11, 3, 12)}}}
	resp, raw := headOfLineWireQueueRead(t, f, wstIdentity(""))
	for where, mr := range map[string]*headOfLineWireRefusal{"entries[0]": resp.Bases[0].Entries[0].MergeRefusal, "head_of_line": resp.Bases[0].HeadOfLine.MergeRefusal} {
		if mr == nil {
			t.Fatalf("%s merge_refusal absent:\n%s", where, raw)
		}
		if len(mr.Blocking) != 8 || mr.BlockingCount != 11 || mr.UndeterminedCount != 3 || mr.RefusedCode != mergeCodeOverlappingImplement {
			t.Fatalf("%s merge_refusal = %d blockers, counts %d/%d, code %q; want 8, 11/3, %s", where, len(mr.Blocking), mr.BlockingCount, mr.UndeterminedCount, mr.RefusedCode, mergeCodeOverlappingImplement)
		}
		if b := mr.Blocking[0]; len(b.Paths) != 8 || b.PathCount != 12 || b.Paths[0] != "pkg/b00/f00.go" || b.Paths[7] != "pkg/b00/f07.go" {
			t.Fatalf("%s blocking[0] = %+v, want 8 paths in recorded order and path_count 12", where, b)
		}
		if mr.Blocking[7].RunID != "run-07" || mr.Blocking[7].PathCount != 1 {
			t.Fatalf("%s blocking[7] = %+v, want run-07 in recorded order", where, mr.Blocking[7])
		}
	}
}

// TestHeadOfLineWireRefusalFrom is the pure projection table: the NEWEST row
// by sequence decides, it projects only at the anchored head, and an
// undecodable newest row is an error (the caller omits the block).
func TestHeadOfLineWireRefusalFrom(t *testing.T) {
	older, newer := headOfLineWireRefusalRow(3, "h1", 1, 0, 1), headOfLineWireRefusalRow(9, "h2", 2, 0, 1)
	bad := &audit.Entry{Sequence: 10, Payload: json.RawMessage(`{`)}
	cases := []struct {
		name    string
		rows    []*audit.Entry
		head    string
		want    int // blocking_count, -1 absent
		wantErr bool
	}{
		{"no rows", nil, "h1", -1, false},
		{"newest at the head", []*audit.Entry{older, newer}, "h2", 2, false},
		{"newest at another head hides an older match", []*audit.Entry{newer, older}, "h1", -1, false},
		{"older row at the head is superseded", []*audit.Entry{older}, "h1", 1, false},
		{"empty anchored head", []*audit.Entry{older}, "", -1, false},
		{"undecodable newest", []*audit.Entry{older, bad}, "h1", -1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := headOfLineWireRefusalFrom(tc.rows, tc.head)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if tc.want < 0 {
				if got != nil {
					t.Fatalf("got %+v, want absent", got)
				}
				return
			}
			if got == nil || got.BlockingCount != tc.want {
				t.Fatalf("got %+v, want blocking_count %d", got, tc.want)
			}
		})
	}
}

// TestHeadOfLineWireRefusalVisible pins the visibility predicate per caller:
// overlapDetailsVisible minus anonymous callers and watch seats. A run-bound
// subject holding read:audit is withheld by the run-bound arm alone; a watch
// seat holding read:audit by the watch-seat arm alone; a cookie session SEES
// the block. Counterfactual: delete any arm → its row RED.
func TestHeadOfLineWireRefusalVisible(t *testing.T) {
	cases := []struct {
		name string
		id   Identity
		want bool
	}{
		{"anonymous", Identity{Subject: "anonymous"}, false},
		{"run-bound with read:audit", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t1", Scopes: []string{"read:audit", "read:runs"}}, false},
		{"watch seat with read:audit", Identity{Subject: watchseat.SubjectPrefix + wstRepo, TokenID: "t2", Scopes: []string{watchseat.ScopeReadAudit, "read:runs"}}, false},
		{"operator token without read:audit", Identity{Subject: "github:op", TokenID: "t3", Scopes: []string{"read:runs"}}, false},
		{"operator token with read:audit", Identity{Subject: "github:op", TokenID: "t4", Scopes: []string{"read:runs", "read:audit"}}, true},
		{"cookie-session operator", Identity{Subject: "github:op", UserID: "u1", SessionID: "s1"}, true},
	}
	for _, tc := range cases {
		if got := headOfLineWireRefusalVisible(tc.id); got != tc.want {
			t.Errorf("%s: visible = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestMergeQueueRead_HeadOfLineWireWatchSeatWithheld (r4 case f): a watch-seat
// token reaching the queue read (it holds read:audit) sees no merge_refusal,
// while an operator token on the same fixture does. Counterfactual: delete
// the watch-seat arm of headOfLineWireRefusalVisible → RED.
func TestMergeQueueRead_HeadOfLineWireWatchSeatWithheld(t *testing.T) {
	f := newWatchStatusFixture(t)
	r, _, _ := headOfLineWireLive(f, run.StageStateSucceeded, mergequeue.PhasePassed)
	f.aud.rows = map[uuid.UUID]map[string][]*audit.Entry{r.ID: {CategoryMergeQueueOverlapRefused: {headOfLineWireRefusalRow(5, "h1", 1, 0, 1)}}}
	if resp, _ := headOfLineWireQueueRead(t, f, wstIdentity("")); resp.Bases[0].Entries[0].MergeRefusal == nil {
		t.Fatal("operator token: merge_refusal absent, want present (the fixture must carry a projectable refusal)")
	}
	seat := Identity{Subject: watchseat.SubjectPrefix + wstRepo, TokenID: "tok-seat", Scopes: []string{watchseat.ScopeReadAudit, "read:runs"}}
	resp, raw := headOfLineWireQueueRead(t, f, seat)
	if resp.Bases[0].Entries[0].MergeRefusal != nil || resp.Bases[0].HeadOfLine.MergeRefusal != nil || strings.Contains(raw, "merge_refusal") {
		t.Fatalf("watch seat sees merge_refusal:\n%s", raw)
	}
}

// TestMergeQueueRead_HeadOfLineWireRefusalReadErrorOmits: an audit read error
// omits merge_refusal and the read still answers 200 (best-effort).
func TestMergeQueueRead_HeadOfLineWireRefusalReadErrorOmits(t *testing.T) {
	f := newWatchStatusFixture(t)
	headOfLineWireLive(f, run.StageStateSucceeded, mergequeue.PhasePassed)
	f.aud.readErr = errors.New("audit unreadable")
	resp, _ := headOfLineWireQueueRead(t, f, wstIdentity(""))
	if resp.Bases[0].Entries[0].MergeRefusal != nil {
		t.Fatal("merge_refusal present on an audit read error, want omitted")
	}
}

// TestMergeQueueRead_HeadOfLineWireNoRunRepoKeepsRecorded: with no run
// repository wired the derived phase fails open to the recorded verifying
// (no verify_* field) rather than panicking.
func TestMergeQueueRead_HeadOfLineWireNoRunRepoKeepsRecorded(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	p := s.headOfLineWirePhaseFor(t.Context(), uuid.NewString(), string(mergequeue.StateLive), string(mergequeue.PhaseVerifying))
	if p.Phase != watchQueuePhaseVerifying || p.Fields != (headOfLineWireFields{}) {
		t.Fatalf("projection = %+v, want the recorded verifying and no fields", p)
	}
}
