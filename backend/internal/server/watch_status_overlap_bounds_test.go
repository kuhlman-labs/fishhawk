package server

// watch_status_overlap_bounds_test.go pins the cross_campaign_overlap
// section's bounds (#6187, slice 2): foreign and hidden visibility, the
// resolve cap, the list bound, the per-composition read memo, the artifact
// byte budget and the nil-store 503. It uses the shared helpers slice 0 landed
// in watch_status_test.go (C5); its own helpers carry the
// watchClearanceStatusBoundsT prefix.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// watchClearanceStatusBoundsTForeignRuns returns foreign from EVERY pending
// list read, whatever the filter (a store that ignores the account filter).
type watchClearanceStatusBoundsTForeignRuns struct {
	*wstRunRepo
	foreign *run.Run
}

func (r *watchClearanceStatusBoundsTForeignRuns) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	rows, err := r.wstRunRepo.ListRuns(ctx, f)
	if err == nil && f.State == string(run.StatePending) {
		rows = append(rows, r.foreign)
	}
	return rows, err
}

// watchClearanceStatusBoundsTItems counts, while armed, the run ids
// ListCampaignItemsForRun (the campaign-ancestry read) is asked for.
type watchClearanceStatusBoundsTItems struct {
	campaign.Repository
	mu    sync.Mutex
	armed bool
	ids   map[uuid.UUID]int
}

func (c *watchClearanceStatusBoundsTItems) ListCampaignItemsForRun(ctx context.Context, id uuid.UUID) ([]*campaign.Item, error) {
	c.mu.Lock()
	if c.armed {
		c.ids[id]++
	}
	c.mu.Unlock()
	return c.Repository.ListCampaignItemsForRun(ctx, id)
}

// watchClearanceStatusBoundsTApprovals counts, while armed, the run ids an
// approval_submitted read is asked for.
type watchClearanceStatusBoundsTApprovals struct {
	audit.Repository
	mu    sync.Mutex
	armed bool
	ids   map[uuid.UUID]int
}

func (a *watchClearanceStatusBoundsTApprovals) ListForRunByCategory(ctx context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	a.mu.Lock()
	if a.armed && cat == "approval_submitted" {
		a.ids[id]++
	}
	a.mu.Unlock()
	return a.Repository.ListForRunByCategory(ctx, id, cat)
}

// watchClearanceStatusBoundsTPair is a pair's identity (run_a < run_b).
func watchClearanceStatusBoundsTPair(x, y *run.Run) [2]uuid.UUID {
	if y.ID.String() < x.ID.String() {
		x, y = y, x
	}
	return [2]uuid.UUID{x.ID, y.ID}
}

// watchClearanceStatusBoundsTPairs lists the section's pairs by identity.
func watchClearanceStatusBoundsTPairs(sec watchClearanceStatusSection) map[[2]uuid.UUID]string {
	out := map[[2]uuid.UUID]string{}
	for _, p := range sec.Pairs {
		out[[2]uuid.UUID{p.RunA, p.RunB}] = p.Class
	}
	return out
}

// watchClearanceStatusBoundsTSection reads the section as id (with the seat on
// the context when seat is true) and returns it with the raw section JSON.
func (f *wstFixture) watchClearanceStatusBoundsTSection(id Identity, seat bool) (watchClearanceStatusSection, string, map[string]any) {
	f.t.Helper()
	var w *httptest.ResponseRecorder
	if seat {
		w = f.getAs(id, wstRepo, wstSeat())
	} else {
		w = f.get(id)
	}
	if w.Code != http.StatusOK {
		f.t.Fatalf("watch status = %d %s", w.Code, w.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(m["cross_campaign_overlap"])
	if err != nil {
		f.t.Fatal(err)
	}
	return wstOverlapSection(f.t, w.Body.String()), string(raw), m
}

// TestWatchStatus_OverlapForeignRunNeverScanned (D68 item 6, CF1): a run
// store that ignores the account filter returns account A's run to caller B.
// listLiveRuns' visibility filter keeps it out of the scan, so its id is
// nowhere in the section and scanned_runs counts only B's two runs, which
// still pair.
func TestWatchStatus_OverlapForeignRunNeverScanned(t *testing.T) {
	f := newWatchStatusFixture(t)
	x, _ := f.wstPlanRun(wstAcctB, run.StateRunning, wsNow.Add(-3*time.Hour), "backend/x.go")
	y, _ := f.wstPlanRun(wstAcctB, run.StateRunning, wsNow.Add(-2*time.Hour), "backend/x.go")
	foreign, _ := f.wstPlanRun(wstAcctA, run.StatePending, wsNow.Add(-4*time.Hour), "backend/x.go")
	// Seeded runs live in the fake's map; remove the foreign one so only the
	// filter-ignoring wrapper returns it (exactly once).
	f.runs.mu.Lock()
	delete(f.runs.runs, foreign.ID)
	f.runs.mu.Unlock()
	f.cfg.RunRepo = &watchClearanceStatusBoundsTForeignRuns{wstRunRepo: f.runs, foreign: foreign}

	sec, raw, _ := f.watchClearanceStatusBoundsTSection(wstIdentity(wstAcctB), false)
	if strings.Contains(raw, foreign.ID.String()) {
		t.Errorf("the foreign run %s is in the section: %s", foreign.ID, raw)
	}
	if sec.ScannedRuns != 2 || sec.ScanTruncated {
		t.Errorf("scanned_runs %d scan_truncated %v, want 2 false (the foreign run is never scanned)", sec.ScannedRuns, sec.ScanTruncated)
	}
	if got := watchClearanceStatusBoundsTPairs(sec); len(got) != 1 || got[watchClearanceStatusBoundsTPair(x, y)] != watchClearanceStatusClassCode {
		t.Errorf("pairs = %+v, want only the visible code pair %s|%s", sec.Pairs, x.ID, y.ID)
	}
	if len(sec.Unknown) != 0 {
		t.Errorf("unknown = %+v, want none", sec.Unknown)
	}
}

// TestWatchStatus_OverlapHiddenUntenantedNeverCounted: a watch seat sees only
// its own account's rows, so an untenanted live run (visible to an operator
// of the same account) is never scanned, counted or paired for the seat. The
// operator read of the same world is the fixture-validity control: there the
// untenanted run is scanned and pairs.
func TestWatchStatus_OverlapHiddenUntenantedNeverCounted(t *testing.T) {
	f := newWatchStatusFixture(t)
	x, _ := f.wstPlanRun(wstAcctA, run.StateRunning, wsNow.Add(-3*time.Hour), "backend/x.go")
	y, _ := f.wstPlanRun(wstAcctA, run.StateRunning, wsNow.Add(-2*time.Hour), "backend/x.go")
	hidden, _ := f.wstPlanRun("", run.StatePending, wsNow.Add(-4*time.Hour), "backend/x.go")

	sec, raw, _ := f.watchClearanceStatusBoundsTSection(wstSeatIdentity(wstAcctA), true)
	if strings.Contains(raw, hidden.ID.String()) {
		t.Errorf("the seat's section names the untenanted run %s: %s", hidden.ID, raw)
	}
	if sec.ScannedRuns != 2 || sec.ScanTruncated || len(sec.Unknown) != 0 {
		t.Errorf("seat scanned_runs %d scan_truncated %v unknown %+v, want 2 false none", sec.ScannedRuns, sec.ScanTruncated, sec.Unknown)
	}
	if got := watchClearanceStatusBoundsTPairs(sec); len(got) != 1 || got[watchClearanceStatusBoundsTPair(x, y)] == "" {
		t.Errorf("seat pairs = %+v, want only %s|%s", sec.Pairs, x.ID, y.ID)
	}

	op, opRaw, _ := f.watchClearanceStatusBoundsTSection(wstIdentity(wstAcctA), false)
	if op.ScannedRuns != 3 || !strings.Contains(opRaw, hidden.ID.String()) || len(op.Pairs) != 3 {
		t.Fatalf("fixture invalid: the operator section (scanned_runs %d, pairs %d) does not scan and pair the untenanted run: %s",
			op.ScannedRuns, len(op.Pairs), opRaw)
	}
}

// TestWatchStatus_OverlapResolveCapFifty (CF2): 52 live runs stay under the
// 100-row list bound (runs_truncated false, so the cap is isolated). The 50
// oldest are resolved; runs 51-52 are unknown scan_truncated, and inside the
// watchClearanceStatusObserve bracket the section makes no plan-artifact,
// campaign-ancestry (ListCampaignItemsForRun) or approval_submitted read for
// either of them (D72 item 4). Each resolved run's reads are observed, so the
// recorders are live.
func TestWatchStatus_OverlapResolveCapFifty(t *testing.T) {
	f := newWatchStatusFixture(t)
	type seeded struct {
		r    *run.Run
		plan *run.Stage
	}
	var all []seeded
	for i := 0; i < watchClearanceStatusResolveCap+2; i++ {
		r, plan := f.wstPlanRun("", run.StateRunning, wsNow.Add(-100*time.Hour+time.Duration(i)*time.Minute),
			"docs/cap-"+uuid.NewString()[:8]+".md")
		all = append(all, seeded{r, plan})
	}
	arts := newWstCountingArtifactRepo(f.art)
	items := &watchClearanceStatusBoundsTItems{Repository: f.cfg.CampaignRepo, ids: map[uuid.UUID]int{}}
	approvals := &watchClearanceStatusBoundsTApprovals{Repository: f.cfg.AuditRepo, ids: map[uuid.UUID]int{}}
	f.cfg.ArtifactRepo, f.cfg.CampaignRepo, f.cfg.AuditRepo = arts, items, approvals
	wstObserveOverlap(t, nil, arts)
	armArts := watchClearanceStatusObserve
	watchClearanceStatusObserve = func(active bool) {
		armArts(active)
		items.mu.Lock()
		items.armed = active
		items.mu.Unlock()
		approvals.mu.Lock()
		approvals.armed = active
		approvals.mu.Unlock()
	}

	sec, _, m := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
	if m["runs_truncated"] != false {
		t.Fatalf("fixture invalid: runs_truncated = %v, want false (the cap must be isolated from the list bound)", m["runs_truncated"])
	}
	if sec.ScannedRuns != watchClearanceStatusResolveCap || !sec.ScanTruncated {
		t.Errorf("scanned_runs %d scan_truncated %v, want %d true", sec.ScannedRuns, sec.ScanTruncated, watchClearanceStatusResolveCap)
	}
	ev := map[uuid.UUID]string{}
	for _, u := range sec.Unknown {
		ev[u.RunID] = u.Evidence
	}
	arts.mu.Lock()
	defer arts.mu.Unlock()
	items.mu.Lock()
	defer items.mu.Unlock()
	approvals.mu.Lock()
	defer approvals.mu.Unlock()
	for i, s := range all {
		late := i >= watchClearanceStatusResolveCap
		plan, anc, appr := arts.list[s.plan.ID], items.ids[s.r.ID], approvals.ids[s.r.ID]
		switch {
		case late && (ev[s.r.ID] != watchClearanceEvidenceScanTruncated || plan != 0 || anc != 0 || appr != 0):
			t.Errorf("run %d (%s): evidence %q, plan reads %d, ListCampaignItemsForRun %d, approval_submitted %d; want scan_truncated and no read",
				i+1, s.r.ID, ev[s.r.ID], plan, anc, appr)
		case !late && (ev[s.r.ID] != "" || plan != 1 || anc == 0 || appr == 0):
			t.Errorf("run %d (%s): evidence %q, plan reads %d, ListCampaignItemsForRun %d, approval_submitted %d; want resolved with one plan read and the ancestry and approval reads observed",
				i+1, s.r.ID, ev[s.r.ID], plan, anc, appr)
		}
	}
	if len(sec.Unknown) != 2 {
		t.Errorf("unknown = %+v, want exactly runs 51-52", sec.Unknown)
	}
}

// TestWatchStatus_OverlapRenderedPairBound (D72 item 2): the sorted pairs are
// cut at the rendered bound (lowered through the t.Cleanup-restored seam), the
// kept pairs are the sorted list's prefix, pairs_truncated is set and the
// snapshot fingerprint moves with it. A bound exactly at the total keeps every
// pair untruncated. Four unrelated runs share backend/x.go and its coupled
// backend/x_test.go (#6192 sibling fold): six code pairs, 12+17 listed path
// bytes each.
func TestWatchStatus_OverlapRenderedPairBound(t *testing.T) {
	const pathBytes = len("backend/x.go") + len("backend/x_test.go")
	for _, tc := range []struct {
		name          string
		pairs, bytes  int
		keep          int
		wantTruncated bool
	}{
		{"pair_count_cut", 4, 1 << 20, 4, true},
		{"pair_count_at_total", 6, 1 << 20, 6, false},
		{"path_bytes_cut", 100, 3*pathBytes + pathBytes - 1, 3, true},
		{"path_bytes_at_total", 100, 6 * pathBytes, 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			for i := 0; i < 4; i++ {
				f.wstPlanRun("", run.StateRunning, wsNow.Add(-time.Duration(10-i)*time.Hour), "backend/x.go")
			}
			full, _, _ := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
			if len(full.Pairs) != 6 || full.PairsTruncated {
				t.Fatalf("fixture invalid: default bound gives %d pairs, pairs_truncated %v; want 6 false", len(full.Pairs), full.PairsTruncated)
			}
			wstSetPairBound(t, tc.pairs, tc.bytes)
			sec, _, _ := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
			if len(sec.Pairs) != tc.keep || sec.PairsTruncated != tc.wantTruncated {
				t.Errorf("pairs %d pairs_truncated %v, want %d %v", len(sec.Pairs), sec.PairsTruncated, tc.keep, tc.wantTruncated)
			}
			for i := range min(len(sec.Pairs), len(full.Pairs)) {
				if sec.Pairs[i].RunA != full.Pairs[i].RunA || sec.Pairs[i].RunB != full.Pairs[i].RunB {
					t.Errorf("pair %d = %s|%s, want the sorted list's %s|%s", i, sec.Pairs[i].RunA, sec.Pairs[i].RunB, full.Pairs[i].RunA, full.Pairs[i].RunB)
				}
			}
			snap, _ := f.server().watchEventSnapshots(context.Background(), watchReadScope{caller: "", repo: wstRepo}, wsNow)
			if snap == nil || snap.CrossCampaignOverlap == nil || snap.CrossCampaignOverlap.PairsTruncated != tc.wantTruncated {
				t.Fatalf("snapshot section = %+v, want pairs_truncated %v", snap, tc.wantTruncated)
			}
			cleared := *snap
			ov := *snap.CrossCampaignOverlap
			ov.PairsTruncated = false
			cleared.CrossCampaignOverlap = &ov
			if moved := watchSnapshotFingerprint(snap, nil) != watchSnapshotFingerprint(&cleared, nil); moved != tc.wantTruncated {
				t.Errorf("pairs_truncated moves the fingerprint = %v, want %v", moved, tc.wantTruncated)
			}
		})
	}
}

// TestWatchStatus_OverlapListBoundTruncates (D68 item 1, C1, CF-L). The fake
// list read sorts created_at DESC, id DESC and applies the limit like the SQL.
//
//	(a) seat: 51 own pending runs plus 50 NEWER untenanted pending runs. The
//	    100-row bound applies before the visibility filter, so the oldest own
//	    run is not listed; live holds 50 runs (the cap cannot fire), and
//	    scan_truncated is true only because runs_truncated is.
//	(b) 101 visible pending runs: runs_truncated and scan_truncated are true
//	    and scanned_runs is 50.
//	(c) C1's other direction: a FULL campaign list (campaigns_truncated) with
//	    a short run list keeps scan_truncated false.
//
// In (a) and (b) the unlisted run id is absent from the body AND from the
// marshalled watch events snapshot (C9).
func TestWatchStatus_OverlapListBoundTruncates(t *testing.T) {
	snapshot := func(t *testing.T, f *wstFixture, sc watchReadScope) (string, *watchSnapshots) {
		t.Helper()
		snap, _ := f.server().watchEventSnapshots(context.Background(), sc, wsNow)
		if snap == nil || snap.CrossCampaignOverlap == nil {
			t.Fatalf("snapshot lacks cross_campaign_overlap: %+v", snap)
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), snap
	}

	t.Run("a_seat_hidden_rows_fill_the_bound", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		var own []*run.Run
		for i := 0; i < 51; i++ {
			r, _ := f.wstPlanRun(wstAcctA, run.StatePending, wsNow.Add(-200*time.Hour+time.Duration(i)*time.Minute))
			own = append(own, r)
		}
		for i := 0; i < 50; i++ {
			f.wstPlanRun("", run.StatePending, wsNow.Add(-50*time.Hour+time.Duration(i)*time.Minute))
		}
		unlisted := own[0]
		sec, _, m := f.watchClearanceStatusBoundsTSection(wstSeatIdentity(wstAcctA), true)
		body, _ := json.Marshal(m)
		if m["runs_truncated"] != true || !sec.ScanTruncated {
			t.Errorf("runs_truncated %v scan_truncated %v, want both true", m["runs_truncated"], sec.ScanTruncated)
		}
		if sec.ScannedRuns != 50 {
			t.Errorf("scanned_runs = %d, want 50 (the listed own runs; the cap does not fire)", sec.ScannedRuns)
		}
		for _, u := range sec.Unknown {
			if u.Evidence == watchClearanceEvidenceScanTruncated {
				t.Errorf("unknown %+v: no listed run is past the cap, so scan_truncated comes from runs_truncated alone", u)
			}
		}
		if strings.Contains(string(body), unlisted.ID.String()) {
			t.Errorf("the unlisted run %s is in the body", unlisted.ID)
		}
		raw, snap := snapshot(t, f, watchReadScope{caller: wstAcctA, repo: wstRepo, seat: true})
		if strings.Contains(raw, unlisted.ID.String()) || !snap.CrossCampaignOverlap.ScanTruncated {
			t.Errorf("snapshot: names the unlisted run %v, scan_truncated %v; want absent and true",
				strings.Contains(raw, unlisted.ID.String()), snap.CrossCampaignOverlap.ScanTruncated)
		}
	})

	t.Run("b_visible_rows_fill_the_bound", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		var runs []*run.Run
		for i := 0; i < watchStatusRunLimit+1; i++ {
			r, _ := f.wstPlanRun("", run.StatePending, wsNow.Add(-200*time.Hour+time.Duration(i)*time.Minute))
			runs = append(runs, r)
		}
		unlisted := runs[0]
		sec, _, m := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
		body, _ := json.Marshal(m)
		if m["runs_truncated"] != true || !sec.ScanTruncated || sec.ScannedRuns != watchClearanceStatusResolveCap {
			t.Errorf("runs_truncated %v scan_truncated %v scanned_runs %d, want true true %d",
				m["runs_truncated"], sec.ScanTruncated, sec.ScannedRuns, watchClearanceStatusResolveCap)
		}
		if strings.Contains(string(body), unlisted.ID.String()) {
			t.Errorf("the unlisted run %s is in the body", unlisted.ID)
		}
		raw, snap := snapshot(t, f, watchReadScope{caller: "", repo: wstRepo})
		if strings.Contains(raw, unlisted.ID.String()) || !snap.CrossCampaignOverlap.ScanTruncated {
			t.Errorf("snapshot: names the unlisted run %v, scan_truncated %v; want absent and true",
				strings.Contains(raw, unlisted.ID.String()), snap.CrossCampaignOverlap.ScanTruncated)
		}
	})

	t.Run("c_full_campaign_list_short_run_list", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		f.wstPlanRun("", run.StateRunning, wsNow.Add(-3*time.Hour), "backend/x.go")
		f.wstPlanRun("", run.StateRunning, wsNow.Add(-2*time.Hour), "backend/x.go")
		for i := 0; i < watchStatusCampaignLimit; i++ {
			f.campaign("", campaign.StateRunning)
		}
		sec, _, m := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
		if m["campaigns_truncated"] != true || m["runs_truncated"] != false {
			t.Fatalf("fixture invalid: campaigns_truncated %v runs_truncated %v, want true false", m["campaigns_truncated"], m["runs_truncated"])
		}
		if sec.ScanTruncated || sec.ScannedRuns != 2 || len(sec.Pairs) != 1 {
			t.Errorf("scan_truncated %v scanned_runs %d pairs %d, want false 2 1 (campaign truncation never truncates the scan)",
				sec.ScanTruncated, sec.ScannedRuns, len(sec.Pairs))
		}
	})
}

// TestWatchStatus_OverlapReadsMemoizedPerComposition (D68 item 5, C3, CF-M,
// CF-FC). A TERMINAL decomposed parent P is outside the live loop, so its
// reads are cold. Two live children inherit P's plan; two other runs are
// present. The counting wrappers are armed only while the section runs
// (watchClearanceStatusObserve), so they count the reads INCREMENTAL to the
// section, not projectRunDispatchHold, latestHoldClear or the live loop.
//
//	success: GetRun(P) and ListStagesForRun(P) at most once each, and P's
//	         plan stage ListForStage exactly once; both children pair with x.
//	failure: ListStagesForRun(P) fails; both children are scope_read_failed
//	         and the store sees that read exactly once (failures are memoized).
func TestWatchStatus_OverlapReadsMemoizedPerComposition(t *testing.T) {
	type world struct {
		f            *wstFixture
		p, c1, c2, x *run.Run
		pplan        *run.Stage
		runs         *wstCountingRunRepo
		arts         *wstCountingArtifactRepo
	}
	build := func(t *testing.T) world {
		f := newWatchStatusFixture(t)
		p, pplan := f.wstPlanRun("", run.StateSucceeded, wsNow.Add(-10*time.Hour), "backend/p.go")
		c1, _ := f.wstPlanRun("", run.StateRunning, wsNow.Add(-9*time.Hour))
		c1.ParentRunID, c1.DecomposedFrom = &p.ID, &p.ID
		c2, _ := f.wstPlanRun("", run.StateRunning, wsNow.Add(-8*time.Hour))
		c2.ParentRunID, c2.DecomposedFrom = &p.ID, &p.ID
		x, _ := f.wstPlanRun("", run.StateRunning, wsNow.Add(-7*time.Hour), "backend/p.go")
		f.wstPlanRun("", run.StateRunning, wsNow.Add(-6*time.Hour), "backend/y.go")
		runs := newWstCountingRunRepo(f.runs)
		arts := newWstCountingArtifactRepo(f.art)
		f.cfg.RunRepo, f.cfg.ArtifactRepo = runs, arts
		wstObserveOverlap(t, runs, arts)
		return world{f: f, p: p, c1: c1, c2: c2, x: x, pplan: pplan, runs: runs, arts: arts}
	}

	t.Run("success", func(t *testing.T) {
		w := build(t)
		sec, _, _ := w.f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
		pairs := watchClearanceStatusBoundsTPairs(sec)
		if len(pairs) != 2 || pairs[watchClearanceStatusBoundsTPair(w.c1, w.x)] == "" || pairs[watchClearanceStatusBoundsTPair(w.c2, w.x)] == "" {
			t.Errorf("pairs = %+v, want each child with x through P's inherited plan", sec.Pairs)
		}
		w.runs.mu.Lock()
		getP, stagesP := w.runs.getRun[w.p.ID], w.runs.stages[w.p.ID]
		w.runs.mu.Unlock()
		w.arts.mu.Lock()
		listP := w.arts.list[w.pplan.ID]
		w.arts.mu.Unlock()
		if getP > 1 || stagesP > 1 || listP != 1 {
			t.Errorf("section reads of P: GetRun %d, ListStagesForRun %d, ListForStage(plan) %d; want <=1, <=1, exactly 1",
				getP, stagesP, listP)
		}
	})

	t.Run("failure_memoized", func(t *testing.T) {
		w := build(t)
		w.runs.listErr[w.p.ID] = errors.New("stage store down")
		sec, _, _ := w.f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
		ev := map[uuid.UUID]string{}
		for _, u := range sec.Unknown {
			ev[u.RunID] = u.Evidence
		}
		if ev[w.c1.ID] != watchClearanceEvidenceScopeReadFailed || ev[w.c2.ID] != watchClearanceEvidenceScopeReadFailed {
			t.Errorf("unknown = %+v, want both children scope_read_failed", sec.Unknown)
		}
		for _, p := range sec.Pairs {
			if p.RunA == w.c1.ID || p.RunB == w.c1.ID || p.RunA == w.c2.ID || p.RunB == w.c2.ID {
				t.Errorf("an unknown child is in a pair: %+v", p)
			}
		}
		w.runs.mu.Lock()
		stagesP := w.runs.stages[w.p.ID]
		w.runs.mu.Unlock()
		if stagesP != 1 {
			t.Errorf("the failing ListStagesForRun(P) reached the store %d times in the section, want exactly 1", stagesP)
		}
	})
}

// TestWatchStatus_OverlapArtifactByteBudget (D68 item 4, C8, CF-BUD). The
// budget is 100 KiB (set under a t.Cleanup restore). A (oldest) and B each
// retain about 60 KiB and share backend/x.go with C (newer). A is read and
// retained; B's read crosses the budget and is dropped; C is refused without
// a store read. B and C are scope_read_failed and there is no pair.
func TestWatchStatus_OverlapArtifactByteBudget(t *testing.T) {
	f := newWatchStatusFixture(t)
	wstSetArtifactBudget(t, 100<<10)
	pad := func(stageID uuid.UUID) {
		f.art.mu.Lock()
		defer f.art.mu.Unlock()
		f.art.all = append(f.art.all, &artifact.Artifact{ID: uuid.New(), StageID: stageID, Kind: artifact.KindReleaseNotes,
			Content: json.RawMessage(`"` + strings.Repeat("p", 60<<10) + `"`), CreatedAt: wsNow.Add(-time.Hour)})
	}
	a, aplan := f.wstPlanRun("", run.StateRunning, wsNow.Add(-3*time.Hour), "backend/x.go")
	b, bplan := f.wstPlanRun("", run.StateRunning, wsNow.Add(-2*time.Hour), "backend/x.go")
	c, cplan := f.wstPlanRun("", run.StateRunning, wsNow.Add(-time.Hour), "backend/x.go")
	pad(aplan.ID)
	pad(bplan.ID)
	arts := newWstCountingArtifactRepo(f.art)
	f.cfg.ArtifactRepo = arts
	wstObserveOverlap(t, nil, arts)

	sec, raw, _ := f.watchClearanceStatusBoundsTSection(wstIdentity(""), false)
	if len(sec.Pairs) != 0 {
		t.Errorf("pairs = %+v, want none (only A resolved)", sec.Pairs)
	}
	ev := map[uuid.UUID]string{}
	for _, u := range sec.Unknown {
		ev[u.RunID] = u.Evidence
	}
	if len(sec.Unknown) != 2 || ev[b.ID] != watchClearanceEvidenceScopeReadFailed || ev[c.ID] != watchClearanceEvidenceScopeReadFailed {
		t.Errorf("unknown = %+v, want B %s and C %s scope_read_failed", sec.Unknown, b.ID, c.ID)
	}
	if strings.Contains(raw, a.ID.String()) {
		t.Errorf("A %s resolved and paired with nothing, so it must not appear: %s", a.ID, raw)
	}
	arts.mu.Lock()
	defer arts.mu.Unlock()
	if arts.list[aplan.ID] != 1 || arts.list[bplan.ID] != 1 || arts.list[cplan.ID] != 0 {
		t.Errorf("store ListForStage reads A %d B %d C %d, want 1 1 0 (C refused without a store read)",
			arts.list[aplan.ID], arts.list[bplan.ID], arts.list[cplan.ID])
	}
}

// TestWatchStatus_NilCampaignRepoIs503OverHTTP (CF5): with no campaign
// repository the read answers 503 watch_status_unconfigured before
// composition, through s.Handler() with a real bearer so the recovery
// middleware is in the path (without the guard, listCampaigns would call the
// nil interface and recovery would answer 500).
func TestWatchStatus_NilCampaignRepoIs503OverHTTP(t *testing.T) {
	f := newWatchStatusFixture(t)
	tok := stubToken("read:runs", "read:audit")
	f.cfg.APITokenRepo = tok
	f.cfg.CampaignRepo = nil
	f.wstPlanRun("", run.StateRunning, wsNow.Add(-time.Hour), "backend/x.go")

	req := httptest.NewRequest(http.MethodGet, "/v0/repos/"+wstRepo+"/watch-status", nil)
	req.Header.Set("Authorization", "Bearer "+tok.tok.PlainText)
	w := httptest.NewRecorder()
	f.server().Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || hdErrCode(t, w) != "watch_status_unconfigured" {
		t.Fatalf("nil campaign repository = %d %s, want 503 watch_status_unconfigured", w.Code, w.Body.String())
	}
}

// TestWatchStatus_OverlapChildAmendmentReadOnce (#6192, condition 7): a
// scanned fan-out parent reads each child's amendments and a child that is
// also scanned reads its own; the composition's ScopeAmendmentRepo.ListByRun
// memo issues ONE store read per run id.
func TestWatchStatus_OverlapChildAmendmentReadOnce(t *testing.T) {
	f := newWatchStatusFixture(t)
	fp := watchClearanceStatusOverlapTFanOut(f, "", run.StateRunning, 10, []string{"pkg/fp/top.yaml"},
		[]string{"pkg/fp/a.yaml"}, []string{"pkg/fp/b.yaml"})
	c0 := watchClearanceStatusOverlapTSliceChild(f, fp, "", run.StateRunning, 9, 0)
	c1 := watchClearanceStatusOverlapTSliceChild(f, fp, "", run.StateRunning, 8, 1)
	for _, r := range []*run.Run{fp, c0, c1} {
		f.wstLinkRun(f.campaign("", campaign.StateRunning), r)
	}
	sar := &wstRecordingAmendments{Repository: f.sar}
	f.cfg.ScopeAmendmentRepo = sar
	var from, to int
	prev := watchClearanceStatusObserve
	watchClearanceStatusObserve = func(active bool) {
		sar.mu.Lock()
		defer sar.mu.Unlock()
		if active {
			from = len(sar.ids)
		} else {
			to = len(sar.ids)
		}
	}
	t.Cleanup(func() { watchClearanceStatusObserve = prev })

	sec, _ := watchClearanceStatusOverlapTRead(f)
	if sec.ScannedRuns != 3 || len(sec.Unknown) != 0 {
		t.Fatalf("scanned_runs %d unknown %+v, want 3 resolved runs (fixture validity)", sec.ScannedRuns, sec.Unknown)
	}
	count := map[uuid.UUID]int{}
	sar.mu.Lock()
	for _, id := range sar.ids[from:to] {
		count[id]++
	}
	sar.mu.Unlock()
	for _, r := range []*run.Run{fp, c0, c1} {
		if count[r.ID] != 1 {
			t.Errorf("ScopeAmendmentRepo.ListByRun(%s) issued %d times, want 1 (memoized per composition)", r.ID, count[r.ID])
		}
	}
}
