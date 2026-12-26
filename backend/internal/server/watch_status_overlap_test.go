package server

// Slice 1 of #6187: the cross_campaign_overlap section's classification,
// unknown contract, path cap, campaign ids, reader parity and hidden-parent
// arms. Shared fixtures live in watch_status_test.go (C5); helpers declared
// here carry the watchClearanceStatusOverlapT prefix.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// watchClearanceStatusOverlapTAt is a creation time h hours before wsNow.
func watchClearanceStatusOverlapTAt(h int) time.Time {
	return wsNow.Add(-time.Duration(h) * time.Hour)
}

// watchClearanceStatusOverlapTCampaign seeds a campaign in repo, owned by
// acct ("" = untenanted), in state.
func watchClearanceStatusOverlapTCampaign(f *wstFixture, repo, acct string, state campaign.State) *campaign.Campaign {
	c := &campaign.Campaign{ID: uuid.New(), Repo: repo, EpicRef: "issue:2", State: state, CreatedAt: wsNow.Add(-2 * time.Hour)}
	f.camps.mu.Lock()
	defer f.camps.mu.Unlock()
	f.camps.campaigns[c.ID] = c
	if acct != "" {
		f.camps.accounts[c.ID] = acct
	}
	return c
}

// watchClearanceStatusOverlapTPairs projects the section's pairs.
func watchClearanceStatusOverlapTPairs(sec watchClearanceStatusSection) []wstS0Pair {
	out := make([]wstS0Pair, 0, len(sec.Pairs))
	for _, p := range sec.Pairs {
		out = append(out, wstS0Pair{p.RunA, p.RunB, p.Class})
	}
	return out
}

// watchClearanceStatusOverlapTSorted orders pairs by class (code first),
// run_a, run_b: the section's order.
func watchClearanceStatusOverlapTSorted(ps ...wstS0Pair) []wstS0Pair {
	slices.SortFunc(ps, func(p, q wstS0Pair) int {
		if p.class != q.class {
			if p.class == watchClearanceStatusClassCode {
				return -1
			}
			return 1
		}
		if c := strings.Compare(p.a.String(), q.a.String()); c != 0 {
			return c
		}
		return strings.Compare(p.b.String(), q.b.String())
	})
	return ps
}

// watchClearanceStatusOverlapTInPair reports whether id is in any pair.
func watchClearanceStatusOverlapTInPair(sec watchClearanceStatusSection, id uuid.UUID) bool {
	for _, p := range sec.Pairs {
		if p.RunA == id || p.RunB == id {
			return true
		}
	}
	return false
}

// watchClearanceStatusOverlapTEvidence returns id's unknown evidence ("" when
// id is not in unknown[]) and how many entries name it.
func watchClearanceStatusOverlapTEvidence(sec watchClearanceStatusSection, id uuid.UUID) (string, int) {
	ev, n := "", 0
	for _, u := range sec.Unknown {
		if u.RunID == id {
			ev, n = u.Evidence, n+1
		}
	}
	return ev, n
}

// watchClearanceStatusOverlapTRead reads the section through the handler as
// an unscoped caller and returns it with the raw body.
func watchClearanceStatusOverlapTRead(f *wstFixture) (watchClearanceStatusSection, string) {
	f.t.Helper()
	w := f.get(wstIdentity(""))
	if w.Code != http.StatusOK {
		f.t.Fatalf("watch status = %d %s", w.Code, w.Body.String())
	}
	return wstOverlapSection(f.t, w.Body.String()), w.Body.String()
}

// watchClearanceStatusOverlapTSeedRaw stores a standard_v1 plan artifact
// with content as-is on a new plan stage of r.
func watchClearanceStatusOverlapTSeedRaw(f *wstFixture, r *run.Run, content string) *run.Stage {
	st := &run.Stage{ID: uuid.New(), RunID: r.ID, Sequence: 1, Type: run.StageTypePlan, State: run.StageStateSucceeded, UpdatedAt: r.CreatedAt}
	f.runs.mu.Lock()
	f.runs.stagesByRun[r.ID] = []*run.Stage{st}
	f.runs.mu.Unlock()
	art := f.wstWithArtifacts()
	v := "standard_v1"
	art.mu.Lock()
	defer art.mu.Unlock()
	art.all = append(art.all, &artifact.Artifact{ID: uuid.New(), StageID: st.ID, Kind: artifact.KindPlan,
		SchemaVersion: &v, Content: []byte(content), CreatedAt: r.CreatedAt})
	return st
}

// watchClearanceStatusOverlapTPairBase seeds the unaffected pair every
// run-specific unknown arm keeps listed: a and b in two listed campaigns
// sharing backend/x.go.
func watchClearanceStatusOverlapTPairBase(f *wstFixture) (a, b *run.Run) {
	a, _ = f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "backend/x.go", "docs/a.md")
	b, _ = f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), "backend/x.go", "backend/y.go")
	f.wstLinkRun(f.campaign("", campaign.StateRunning), a)
	f.wstLinkRun(f.campaign("", campaign.StateRunning), b)
	return a, b
}

// TestWatchStatus_OverlapCodePairListed: two runs in two listed campaigns
// sharing one code path are one code pair with path_count 1, the enveloped
// shared path only (never a path one run holds alone), and both campaign ids.
func TestWatchStatus_OverlapCodePairListed(t *testing.T) {
	f := newWatchStatusFixture(t)
	a, b := watchClearanceStatusOverlapTPairBase(f)
	ca := watchClearanceStatusOverlapTCampaignOf(t, f, a.ID)
	cb := watchClearanceStatusOverlapTCampaignOf(t, f, b.ID)

	sec, body := watchClearanceStatusOverlapTRead(f)
	if sec.ScannedRuns != 2 || sec.ScanTruncated || len(sec.Unknown) != 0 {
		t.Errorf("scanned_runs %d scan_truncated %v unknown %+v, want 2 false []", sec.ScannedRuns, sec.ScanTruncated, sec.Unknown)
	}
	if got, want := watchClearanceStatusOverlapTPairs(sec), []wstS0Pair{wstS0PairOf(a, b, watchClearanceStatusClassCode)}; !slices.Equal(got, want) {
		t.Fatalf("pairs = %+v, want %+v", got, want)
	}
	p := sec.Pairs[0]
	if p.PathCount != 2 || !slices.Equal(p.Paths, []string{watchEnvelope("backend/x.go"), watchEnvelope("backend/x_test.go")}) {
		t.Errorf("path_count %d paths %q, want 2 [enveloped backend/x.go, its coupled backend/x_test.go (#6192)]", p.PathCount, p.Paths)
	}
	campOf := map[uuid.UUID]uuid.UUID{a.ID: ca, b.ID: cb}
	if p.CampaignA == nil || *p.CampaignA != campOf[p.RunA] || p.CampaignB == nil || *p.CampaignB != campOf[p.RunB] {
		t.Errorf("campaign_a %v campaign_b %v, want %s %s", p.CampaignA, p.CampaignB, campOf[p.RunA], campOf[p.RunB])
	}
	for _, alone := range []string{"docs/a.md", "backend/y.go"} {
		if strings.Contains(body, alone) {
			t.Errorf("a path only one run holds (%s) is in the body", alone)
		}
	}
}

// watchClearanceStatusOverlapTCampaignOf returns the campaign id of runID's
// seeded item.
func watchClearanceStatusOverlapTCampaignOf(t *testing.T, f *wstFixture, runID uuid.UUID) uuid.UUID {
	t.Helper()
	items, err := f.camps.ListCampaignItemsForRun(context.Background(), runID)
	if err != nil || len(items) != 1 {
		t.Fatalf("items for run %s = %v, %v; want one", runID, items, err)
	}
	return items[0].CampaignID
}

// TestWatchStatus_OverlapDocsOnlyPair: a share of documentation paths only
// is docs_only; a share mixing a doc and a code path is code, and the code
// pair sorts first.
func TestWatchStatus_OverlapDocsOnlyPair(t *testing.T) {
	f := newWatchStatusFixture(t)
	d1, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "docs/a.md", "README.md", "backend/d1.go")
	d2, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), "docs/a.md", "README.md", "backend/d2.go")
	m1, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(8), "docs/m.md", "backend/m.go")
	m2, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(7), "docs/m.md", "backend/m.go")
	for _, r := range []*run.Run{d1, d2, m1, m2} {
		f.wstLinkRun(f.campaign("", campaign.StateRunning), r)
	}

	sec, _ := watchClearanceStatusOverlapTRead(f)
	want := []wstS0Pair{wstS0PairOf(m1, m2, watchClearanceStatusClassCode), wstS0PairOf(d1, d2, watchClearanceStatusClassDocsOnly)}
	if got := watchClearanceStatusOverlapTPairs(sec); !slices.Equal(got, want) {
		t.Fatalf("pairs = %+v, want %+v (code first)", got, want)
	}
	if p := sec.Pairs[1]; p.PathCount != 2 || !slices.Equal(p.Paths, []string{watchEnvelope("README.md"), watchEnvelope("docs/a.md")}) {
		t.Errorf("docs_only pair path_count %d paths %q, want 2 [README.md docs/a.md]", p.PathCount, p.Paths)
	}
	if p := sec.Pairs[0]; p.PathCount != 3 {
		t.Errorf("mixed pair path_count %d, want 3 (docs/m.md, backend/m.go and its coupled backend/m_test.go)", p.PathCount)
	}
}

// TestWatchStatus_OverlapSameCampaignNotPaired: runs sharing a key never
// pair. Arm same_campaign: two runs linked to ONE campaign. Arms
// decomposition_lineage and decomposition_campaign: a live decomposed parent
// and two live children inheriting its plan (lineage key, or the parent's
// campaign through the ancestry walk). In every arm an outsider in another
// campaign shares the path and DOES pair with each, so the fixture is live.
func TestWatchStatus_OverlapSameCampaignNotPaired(t *testing.T) {
	t.Run("same_campaign", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		s1, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "backend/s.go")
		s2, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), "backend/s.go")
		x, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(8), "backend/s.go")
		c := f.campaign("", campaign.StateRunning)
		f.wstLinkRun(c, s1)
		f.wstLinkRun(c, s2)
		f.wstLinkRun(f.campaign("", campaign.StateRunning), x)
		sec, _ := watchClearanceStatusOverlapTRead(f)
		want := watchClearanceStatusOverlapTSorted(wstS0PairOf(s1, x, watchClearanceStatusClassCode), wstS0PairOf(s2, x, watchClearanceStatusClassCode))
		if got := watchClearanceStatusOverlapTPairs(sec); !slices.Equal(got, want) {
			t.Errorf("pairs = %+v, want only the outsider pairs %+v", got, want)
		}
		if len(sec.Unknown) != 0 {
			t.Errorf("unknown = %+v, want none", sec.Unknown)
		}
	})
	for _, linked := range []bool{false, true} {
		name := "decomposition_lineage"
		if linked {
			name = "decomposition_campaign"
		}
		t.Run(name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			p, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "backend/p.go")
			var kids []*run.Run
			for i := 0; i < 2; i++ {
				k, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9-i))
				k.DecomposedFrom, k.ParentRunID = &p.ID, &p.ID
				kids = append(kids, k)
			}
			y, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5), "backend/p.go")
			if linked {
				f.wstLinkRun(f.campaign("", campaign.StateRunning), p)
			}
			f.wstLinkRun(f.campaign("", campaign.StateRunning), y)
			sec, _ := watchClearanceStatusOverlapTRead(f)
			want := watchClearanceStatusOverlapTSorted(wstS0PairOf(p, y, watchClearanceStatusClassCode),
				wstS0PairOf(kids[0], y, watchClearanceStatusClassCode), wstS0PairOf(kids[1], y, watchClearanceStatusClassCode))
			if got := watchClearanceStatusOverlapTPairs(sec); !slices.Equal(got, want) {
				t.Errorf("pairs = %+v, want only the outsider pairs %+v (never parent-child or sibling)", got, want)
			}
			if sec.ScannedRuns != 4 || len(sec.Unknown) != 0 {
				t.Errorf("scanned_runs %d unknown %+v, want 4 and none", sec.ScannedRuns, sec.Unknown)
			}
		})
	}
}

// TestWatchStatus_OverlapUnknownContract (D68 item 3). RUN-SPECIFIC arms: one
// victim run fails on one branch and is unknown with that branch's evidence,
// never in a pair, while the unaffected pair a|b stays listed. Every victim
// that holds a plan lists backend/x.go, so a victim read as clear would
// pair. GLOBAL arms: an unwired artifact, audit or scope amendment store
// names cross_campaign_overlap unconfigured and renders EVERY scanned run
// unknown scope_unresolved with no pair.
func TestWatchStatus_OverlapUnknownContract(t *testing.T) {
	boom := errors.New("store unavailable")
	for _, tc := range []struct {
		name     string
		evidence string
		seed     func(f *wstFixture) *run.Run
	}{
		{"plan_absent", watchClearanceEvidencePlanAbsent, func(f *wstFixture) *run.Run {
			v, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5))
			return v
		}},
		{"malformed_plan", watchClearanceEvidenceScopeReadFailed, func(f *wstFixture) *run.Run {
			v, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5))
			watchClearanceStatusOverlapTSeedRaw(f, v, `{"scope": {"files": [{"path": "backend/x.go"`)
			return v
		}},
		{"plan_artifact_read_failed", watchClearanceEvidenceScopeReadFailed, func(f *wstFixture) *run.Run {
			v, plan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5), "backend/x.go")
			arts := newWstCountingArtifactRepo(f.art)
			arts.listErr[plan.ID] = boom
			f.cfg.ArtifactRepo = arts
			return v
		}},
		{"approval_read_failed", watchClearanceEvidenceScopeReadFailed, func(f *wstFixture) *run.Run {
			v, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5), "backend/x.go")
			f.cfg.AuditRepo = &wstRecordingAudit{wstAudit: f.aud, err: map[uuid.UUID]error{v.ID: boom}}
			return v
		}},
		{"campaign_items_read_failed", watchClearanceEvidenceLineageUnresolved, func(f *wstFixture) *run.Run {
			v, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5), "backend/x.go")
			f.camps.itemsForRunErr = map[uuid.UUID]error{v.ID: boom}
			return v
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			a, b := watchClearanceStatusOverlapTPairBase(f)
			v := tc.seed(f)
			sec, _ := watchClearanceStatusOverlapTRead(f)
			if ev, n := watchClearanceStatusOverlapTEvidence(sec, v.ID); n != 1 || ev != tc.evidence {
				t.Errorf("victim unknown evidence %q (%d entries), want exactly one %s; unknown = %+v", ev, n, tc.evidence, sec.Unknown)
			}
			if watchClearanceStatusOverlapTInPair(sec, v.ID) {
				t.Errorf("the unknown victim is in a pair: %+v", sec.Pairs)
			}
			if got, want := watchClearanceStatusOverlapTPairs(sec), []wstS0Pair{wstS0PairOf(a, b, watchClearanceStatusClassCode)}; !slices.Equal(got, want) {
				t.Errorf("pairs = %+v, want the unaffected pair %+v", got, want)
			}
			if sec.ScannedRuns != 3 || len(sec.Unknown) != 1 {
				t.Errorf("scanned_runs %d unknown %+v, want 3 and only the victim", sec.ScannedRuns, sec.Unknown)
			}
		})
	}

	for _, store := range []string{"artifact", "audit", "scope_amendment"} {
		t.Run("global_nil_"+store, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			a, b := watchClearanceStatusOverlapTPairBase(f)
			c, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(5), "backend/x.go")
			switch store {
			case "artifact":
				f.cfg.ArtifactRepo = nil
			case "audit":
				f.cfg.AuditRepo = nil
			case "scope_amendment":
				f.cfg.ScopeAmendmentRepo = nil
			}
			w := f.get(wstIdentity(""))
			if w.Code != http.StatusOK {
				t.Fatalf("watch status = %d %s", w.Code, w.Body.String())
			}
			sec := wstOverlapSection(t, w.Body.String())
			if len(sec.Pairs) != 0 {
				t.Errorf("pairs = %+v, want none with the %s store unwired", sec.Pairs, store)
			}
			for _, r := range []*run.Run{a, b, c} {
				if ev, n := watchClearanceStatusOverlapTEvidence(sec, r.ID); n != 1 || ev != watchClearanceEvidenceScopeUnresolved {
					t.Errorf("run %s evidence %q (%d), want scope_unresolved", r.ID, ev, n)
				}
			}
			if sec.ScannedRuns != 3 || len(sec.Unknown) != 3 {
				t.Errorf("scanned_runs %d unknown %d, want 3 3", sec.ScannedRuns, len(sec.Unknown))
			}
			var m map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
				t.Fatal(err)
			}
			if !wstUnavailable(m, watchSourceCrossCampaignOverlap, watchReasonUnconfigured) {
				t.Errorf("unavailable does not name %s unconfigured: %v", watchSourceCrossCampaignOverlap, m["unavailable"])
			}
		})
	}
}

// TestWatchStatus_OverlapPathCapTwenty: a share of 25 .go paths and their 25
// coupled *_test.go siblings reports path_count 50 and lists only the first watchClearanceStatusPathCap sorted
// paths, enveloped.
func TestWatchStatus_OverlapPathCapTwenty(t *testing.T) {
	f := newWatchStatusFixture(t)
	var shared []string
	for i := 24; i >= 0; i-- {
		shared = append(shared, fmt.Sprintf("backend/cap/f%02d.go", i))
	}
	a, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), append([]string{"backend/a.go"}, shared...)...)
	b, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), append([]string{"backend/b.go"}, shared...)...)
	f.wstLinkRun(f.campaign("", campaign.StateRunning), a)
	f.wstLinkRun(f.campaign("", campaign.StateRunning), b)

	sec, _ := watchClearanceStatusOverlapTRead(f)
	if len(sec.Pairs) != 1 {
		t.Fatalf("pairs = %+v, want one", sec.Pairs)
	}
	// Each shared .go path brings its coupled *_test.go sibling (#6192), so
	// the share is 50 paths.
	for i := 0; i < 25; i++ {
		shared = append(shared, fmt.Sprintf("backend/cap/f%02d_test.go", i))
	}
	sort.Strings(shared)
	var want []string
	for _, p := range shared[:watchClearanceStatusPathCap] {
		want = append(want, watchEnvelope(p))
	}
	p := sec.Pairs[0]
	if p.PathCount != 50 {
		t.Errorf("path_count = %d, want 50 (the total)", p.PathCount)
	}
	if len(p.Paths) != watchClearanceStatusPathCap || !slices.Equal(p.Paths, want) {
		t.Errorf("paths (%d) = %q\nwant the first %d sorted %q", len(p.Paths), p.Paths, watchClearanceStatusPathCap, want)
	}
}

// TestWatchStatus_OverlapCampaignIDsOnlyListed: a campaign id appears only
// when that campaign is in the read's campaigns[]. Run o links to an
// untenanted campaign in ANOTHER repository and run h to a campaign another
// account owns; neither is listed, so their ids are omitted from the pairs
// (and the body) while the pairs are still listed. Run l links to a listed
// campaign and carries its id.
func TestWatchStatus_OverlapCampaignIDsOnlyListed(t *testing.T) {
	f := newWatchStatusFixture(t)
	l, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "backend/x.go")
	o, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), "backend/x.go")
	h, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(8), "backend/x.go")
	cl := f.campaign("", campaign.StateRunning)
	co := watchClearanceStatusOverlapTCampaign(f, wstOtherRepo, "", campaign.StateRunning)
	ch := watchClearanceStatusOverlapTCampaign(f, wstRepo, wstAcctB, campaign.StateRunning)
	f.wstLinkRun(cl, l)
	f.wstLinkRun(co, o)
	f.wstLinkRun(ch, h)

	sec, body := watchClearanceStatusOverlapTRead(f)
	want := watchClearanceStatusOverlapTSorted(wstS0PairOf(l, o, watchClearanceStatusClassCode),
		wstS0PairOf(l, h, watchClearanceStatusClassCode), wstS0PairOf(o, h, watchClearanceStatusClassCode))
	if got := watchClearanceStatusOverlapTPairs(sec); !slices.Equal(got, want) {
		t.Fatalf("pairs = %+v, want %+v", got, want)
	}
	wantCamp := map[uuid.UUID]*uuid.UUID{l.ID: &cl.ID, o.ID: nil, h.ID: nil}
	eq := func(got, want *uuid.UUID) bool {
		return (got == nil && want == nil) || (got != nil && want != nil && *got == *want)
	}
	for _, p := range sec.Pairs {
		if !eq(p.CampaignA, wantCamp[p.RunA]) || !eq(p.CampaignB, wantCamp[p.RunB]) {
			t.Errorf("pair %s|%s campaign_a %v campaign_b %v, want %v %v", p.RunA, p.RunB, p.CampaignA, p.CampaignB,
				wantCamp[p.RunA], wantCamp[p.RunB])
		}
	}
	for _, id := range []uuid.UUID{co.ID, ch.ID} {
		if strings.Contains(body, id.String()) {
			t.Errorf("unlisted campaign id %s is in the body", id)
		}
	}
}

// watchClearanceStatusOverlapTComposer is a composition for an unscoped
// caller on f's current config (the reader's parent).
func watchClearanceStatusOverlapTComposer(f *wstFixture) *watchComposer {
	return &watchComposer{s: &Server{cfg: f.cfg}, ctx: context.Background(), caller: "", repo: wstRepo,
		runs: map[uuid.UUID]*run.Run{}, stages: map[uuid.UUID][]*run.Stage{}, unavSeen: map[watchUnavailable]bool{}}
}

// TestWatchStatus_OverlapReaderParity (D66 one resolver, D68 item 7c, C7).
// Visible-world arm: for visible runs on every branch above (resolved, a
// child inheriting a VISIBLE parent's plan, an own-plan-stage approval,
// plan_absent, malformed plan, artifact read failure, approval read failure,
// campaign items read failure), the reader's key and scope (evidence and
// path set) equal the unconfined c.s.clearanceResolveScope and
// watchClearanceCampaignKey. Confinement arms: an approval naming a plan
// stage of ANOTHER visible run, or of a hidden run, resolves unconfined but
// is scope_unresolved on the reader (C7 GetStage confinement). Id-provenance
// arm: recording wrappers on AuditRepo and ScopeAmendmentRepo see only
// visible live run ids over a full composition with a hidden parent.
func TestWatchStatus_OverlapReaderParity(t *testing.T) {
	boom := errors.New("store unavailable")
	ctx := context.Background()

	t.Run("visible_branches", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		ok1, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(20), "backend/x.go")
		f.wstLinkRun(f.campaign("", campaign.StateRunning), ok1)
		parent, _ := f.wstPlanRun("", run.StateSucceeded, watchClearanceStatusOverlapTAt(19), "backend/p.go")
		kid, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(18))
		kid.ParentRunID = &parent.ID
		own, ownPlan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(17), "backend/o.go")
		f.wstS0Approve(own, ownPlan.ID, "backend/added.go")
		absent, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(16))
		bad, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(15))
		watchClearanceStatusOverlapTSeedRaw(f, bad, `{"scope":`)
		artFail, artFailPlan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(14), "backend/x.go")
		audFail, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(13), "backend/x.go")
		itemFail, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(12), "backend/x.go")
		arts := newWstCountingArtifactRepo(f.art)
		arts.listErr[artFailPlan.ID] = boom
		f.cfg.ArtifactRepo = arts
		f.cfg.AuditRepo = &wstRecordingAudit{wstAudit: f.aud, err: map[uuid.UUID]error{audFail.ID: boom}}
		f.camps.itemsForRunErr = map[uuid.UUID]error{itemFail.ID: boom}

		c := watchClearanceStatusOverlapTComposer(f)
		rd, reads := c.watchClearanceStatusReader(watchClearanceStatusArtifactBudget)
		direct := &Server{cfg: f.cfg}
		wantEv := map[uuid.UUID]string{ok1.ID: "", kid.ID: "", own.ID: "", absent.ID: watchClearanceEvidencePlanAbsent,
			bad.ID: watchClearanceEvidenceScopeReadFailed, artFail.ID: watchClearanceEvidenceScopeReadFailed,
			audFail.ID: watchClearanceEvidenceScopeReadFailed, itemFail.ID: ""}
		for _, r := range []*run.Run{ok1, kid, own, absent, bad, artFail, audFail, itemFail} {
			reads.scan(r.ID)
			rk, rev := rd.watchClearanceCampaignKey(ctx, r)
			dk, dev := direct.watchClearanceCampaignKey(ctx, r)
			if rk != dk || rev != dev {
				t.Errorf("run %s key: reader (%q, %q) != direct (%q, %q)", r.ID, rk, rev, dk, dev)
			}
			rp, rsev := rd.clearanceResolveScope(ctx, r)
			dp, dsev := direct.clearanceResolveScope(ctx, r)
			if rsev != dsev || !maps.Equal(rp, dp) {
				t.Errorf("run %s scope: reader (%v, %q) != direct (%v, %q)", r.ID, rp, rsev, dp, dsev)
			}
			if rsev != wantEv[r.ID] {
				t.Errorf("run %s scope evidence %q, want %q (branch not reached)", r.ID, rsev, wantEv[r.ID])
			}
		}
		if _, ev := direct.watchClearanceCampaignKey(ctx, itemFail); ev != watchClearanceEvidenceLineageUnresolved {
			t.Errorf("campaign-items branch not reached: evidence %q", ev)
		}
		if p, _ := direct.clearanceResolveScope(ctx, own); !maps.Equal(p, map[string]struct{}{"backend/o.go": {}, "backend/o_test.go": {}, "backend/added.go": {}, "backend/added_test.go": {}}) {
			t.Errorf("own-stage approval branch not reached: scope %v", p)
		}
		if p, _ := direct.clearanceResolveScope(ctx, kid); !maps.Equal(p, map[string]struct{}{"backend/p.go": {}, "backend/p_test.go": {}}) {
			t.Errorf("inherited-plan branch not reached: scope %v", p)
		}
	})

	t.Run("getstage_confinement", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		other, otherPlan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(20), "backend/other.go")
		_, hiddenPlan := f.wstPlanRun(wstAcctB, run.StateRunning, watchClearanceStatusOverlapTAt(19), "backend/hidden.go")
		qo, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(18), "backend/q.go")
		qh, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(17), "backend/q.go")
		f.wstS0Approve(qo, otherPlan.ID, "backend/widened.go")
		f.wstS0Approve(qh, hiddenPlan.ID, "backend/widened.go")

		c := watchClearanceStatusOverlapTComposer(f)
		rd, reads := c.watchClearanceStatusReader(watchClearanceStatusArtifactBudget)
		direct := &Server{cfg: f.cfg}
		for _, r := range []*run.Run{other, qo, qh} {
			reads.scan(r.ID)
			rp, rev := rd.clearanceResolveScope(ctx, r)
			dp, dev := direct.clearanceResolveScope(ctx, r)
			if r == other {
				if rev != "" || dev != "" || !maps.Equal(rp, dp) {
					t.Errorf("the stage owner resolves differently: reader (%v, %q) direct (%v, %q)", rp, rev, dp, dev)
				}
				continue
			}
			if dev != "" || !maps.Equal(dp, map[string]struct{}{"backend/q.go": {}, "backend/q_test.go": {}, "backend/widened.go": {}, "backend/widened_test.go": {}}) {
				t.Errorf("run %s: unconfined resolver (%v, %q), want the widened scope (fixture validity)", r.ID, dp, dev)
			}
			if rev != watchClearanceEvidenceScopeUnresolved || rp != nil {
				t.Errorf("run %s: reader (%v, %q), want scope_unresolved for another run's approval stage", r.ID, rp, rev)
			}
		}
	})

	t.Run("id_provenance_hidden_parent", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		hidden, _ := f.wstPlanRun(wstAcctB, run.StateSucceeded, watchClearanceStatusOverlapTAt(20), "backend/x.go")
		k1, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(19))
		k1.ParentRunID = &hidden.ID
		k2, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(18))
		k2.ParentRunID = &hidden.ID
		f.wstLinkRun(f.campaign("", campaign.StateRunning), k2)
		x, xPlan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(17), "backend/x.go")
		f.wstS0Approve(x, xPlan.ID, "backend/x2.go")
		f.wstLinkRun(f.campaign("", campaign.StateRunning), x)
		foreign, _ := f.wstPlanRun(wstAcctB, run.StateRunning, watchClearanceStatusOverlapTAt(16), "backend/x.go")
		aud := &wstRecordingAudit{wstAudit: f.aud}
		sar := &wstRecordingAmendments{Repository: f.sar}
		f.cfg.AuditRepo, f.cfg.ScopeAmendmentRepo = aud, sar
		// C3: only the reads INCREMENTAL to the section are attributed to it;
		// the observe seam brackets them (the dispatch-hold projection and
		// latestHoldClear read outside the bracket).
		var audFrom, audTo, sarFrom, sarTo int
		prev := watchClearanceStatusObserve
		watchClearanceStatusObserve = func(active bool) {
			aud.mu.Lock()
			sar.mu.Lock()
			defer aud.mu.Unlock()
			defer sar.mu.Unlock()
			if active {
				audFrom, sarFrom = len(aud.ids), len(sar.ids)
			} else {
				audTo, sarTo = len(aud.ids), len(sar.ids)
			}
		}
		t.Cleanup(func() { watchClearanceStatusObserve = prev })

		sec, _ := watchClearanceStatusOverlapTRead(f)
		visible := map[uuid.UUID]bool{k1.ID: true, k2.ID: true, x.ID: true}
		aud.mu.Lock()
		gotAud := append([]uuid.UUID(nil), aud.ids[audFrom:audTo]...)
		aud.mu.Unlock()
		sar.mu.Lock()
		gotSar := append([]uuid.UUID(nil), sar.ids[sarFrom:sarTo]...)
		sar.mu.Unlock()
		for name, ids := range map[string][]uuid.UUID{"AuditRepo.ListForRunByCategory": gotAud, "ScopeAmendmentRepo.ListByRun": gotSar} {
			for _, id := range ids {
				if !visible[id] {
					t.Errorf("%s read run %s, outside the visible scanned runs (hidden parent %s, foreign %s)", name, id, hidden.ID, foreign.ID)
				}
			}
		}
		if !slices.Contains(gotSar, x.ID) || !slices.Contains(gotAud, x.ID) {
			t.Errorf("the resolved run %s was never read (audit %v, amendments %v): fixture is vacuous", x.ID, gotAud, gotSar)
		}
		if sec.ScannedRuns != 3 {
			t.Errorf("scanned_runs = %d, want 3", sec.ScannedRuns)
		}
	})
}

// TestWatchStatus_OverlapHiddenParentPlanNotInherited (D68 item 2): a visible
// child of a hidden parent never inherits the hidden plan. The hidden parent
// (another account, terminal) plans backend/x.go, which visible run x in a
// listed campaign also plans. Arm (a), the child has no campaign item of its
// own: the ancestry walk reaches the refused parent first (lineage_unresolved).
// Arm (b), the child has its own item: the plan walk is refused
// (scope_unresolved). Either code is accepted; the child is unknown and in no
// pair, x is clear and unpaired, and the hidden parent's id is absent.
func TestWatchStatus_OverlapHiddenParentPlanNotInherited(t *testing.T) {
	for _, ownItem := range []bool{false, true} {
		name := "a_no_own_item"
		if ownItem {
			name = "b_own_item"
		}
		t.Run(name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			hidden, _ := f.wstPlanRun(wstAcctB, run.StateSucceeded, watchClearanceStatusOverlapTAt(20), "backend/x.go")
			child, _ := f.wstPlanRun("", run.StatePending, watchClearanceStatusOverlapTAt(10))
			child.ParentRunID = &hidden.ID
			x, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(9), "backend/x.go")
			f.wstLinkRun(f.campaign("", campaign.StateRunning), x)
			if ownItem {
				f.wstLinkRun(f.campaign("", campaign.StateRunning), child)
			}

			sec, body := watchClearanceStatusOverlapTRead(f)
			ev, n := watchClearanceStatusOverlapTEvidence(sec, child.ID)
			if n != 1 || (ev != watchClearanceEvidenceLineageUnresolved && ev != watchClearanceEvidenceScopeUnresolved) {
				t.Errorf("child evidence %q (%d entries), want one lineage_unresolved or scope_unresolved; unknown = %+v", ev, n, sec.Unknown)
			}
			t.Logf("child evidence: %s", ev)
			if watchClearanceStatusOverlapTInPair(sec, child.ID) || len(sec.Pairs) != 0 {
				t.Errorf("pairs = %+v, want none (the child inherited the hidden plan)", sec.Pairs)
			}
			if _, n := watchClearanceStatusOverlapTEvidence(sec, x.ID); n != 0 {
				t.Errorf("x is unknown: %+v", sec.Unknown)
			}
			if sec.ScannedRuns != 2 {
				t.Errorf("scanned_runs = %d, want 2", sec.ScannedRuns)
			}
			if strings.Contains(body, hidden.ID.String()) {
				t.Errorf("the hidden parent's id is in the body")
			}
		})
	}
}

// --- #6192: inherited scope, superset, seat and provenance arms ---

// watchClearanceStatusOverlapTFanOut seeds a run of acct in state, created h
// hours before wsNow, whose plan's top-level scope is top and whose sub_plans
// are subs (clearanceScopePlan).
func watchClearanceStatusOverlapTFanOut(f *wstFixture, acct string, state run.State, h int, top []string, subs ...[]string) *run.Run {
	f.t.Helper()
	r, _ := f.wstPlanRun(acct, state, watchClearanceStatusOverlapTAt(h))
	body, err := json.Marshal(clearanceScopePlan(top, subs...))
	if err != nil {
		f.t.Fatal(err)
	}
	watchClearanceStatusOverlapTSeedRaw(f, r, string(body))
	return r
}

// watchClearanceStatusOverlapTSliceChild seeds slice idx of parent (no plan
// stage), of acct in state, created h hours before wsNow.
func watchClearanceStatusOverlapTSliceChild(f *wstFixture, parent *run.Run, acct string, state run.State, h, idx int) *run.Run {
	f.t.Helper()
	r, _ := f.wstPlanRun(acct, state, watchClearanceStatusOverlapTAt(h))
	r.DecomposedFrom, r.ParentRunID, r.SliceIndex = &parent.ID, &parent.ID, &idx
	return r
}

// watchClearanceStatusOverlapTAmend seeds an APPROVED amendment of r on
// stageID adding paths (modify).
func watchClearanceStatusOverlapTAmend(f *wstFixture, r *run.Run, stageID uuid.UUID, paths ...string) {
	f.t.Helper()
	var entries []scopeamendment.PathEntry
	for _, p := range paths {
		entries = append(entries, scopeamendment.PathEntry{Path: p, Operation: scopeamendment.OperationModify})
	}
	a, err := f.sar.Create(context.Background(), scopeamendment.CreateParams{RunID: r.ID, StageID: stageID, Paths: entries, Reason: "r"})
	if err != nil {
		f.t.Fatal(err)
	}
	f.sar.mu.Lock()
	f.sar.rows[a.ID].Status = scopeamendment.StatusApproved
	f.sar.mu.Unlock()
}

// TestWatchStatus_OverlapSupersetOnlyPathPairs (#6192, condition 11): the
// resolver may report a lifetime superset of served scope; it is never
// narrower. Run a plans pkg/sup/a.yaml; its FIRST implement stage s1 holds an
// approved amendment adding pkg/sup/shared.yaml, while its current dispatch
// (implement stage s2) serves the top-level scope plus s2's own amendments
// (none), so pkg/sup/shared.yaml is resolved but not served on the current
// dispatch. Peer b in another campaign plans pkg/sup/shared.yaml: the
// superset-only path yields a code pair, never a clear.
func TestWatchStatus_OverlapSupersetOnlyPathPairs(t *testing.T) {
	f := newWatchStatusFixture(t)
	a, aPlan := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(10), "pkg/sup/a.yaml")
	s1 := &run.Stage{ID: uuid.New(), RunID: a.ID, Sequence: 2, Type: run.StageTypeImplement, State: run.StageStateSucceeded, UpdatedAt: watchClearanceStatusOverlapTAt(9)}
	s2 := &run.Stage{ID: uuid.New(), RunID: a.ID, Sequence: 3, Type: run.StageTypeImplement, State: run.StageStateRunning, UpdatedAt: watchClearanceStatusOverlapTAt(8)}
	f.runs.mu.Lock()
	f.runs.stagesByRun[a.ID] = []*run.Stage{aPlan, s1, s2}
	f.runs.mu.Unlock()
	watchClearanceStatusOverlapTAmend(f, a, s1.ID, "pkg/sup/shared.yaml")
	b, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(7), "pkg/sup/shared.yaml", "pkg/sup/b.yaml")
	f.wstLinkRun(f.campaign("", campaign.StateRunning), a)
	f.wstLinkRun(f.campaign("", campaign.StateRunning), b)

	sec, _ := watchClearanceStatusOverlapTRead(f)
	want := []wstS0Pair{wstS0PairOf(a, b, watchClearanceStatusClassCode)}
	if got := watchClearanceStatusOverlapTPairs(sec); !slices.Equal(got, want) {
		t.Fatalf("pairs = %+v, want %+v (the superset-only pkg/sup/shared.yaml cleared the pair)", got, want)
	}
	if p := sec.Pairs[0]; p.PathCount != 1 || !slices.Equal(p.Paths, []string{watchEnvelope("pkg/sup/shared.yaml")}) {
		t.Errorf("path_count %d paths %q, want 1 [enveloped pkg/sup/shared.yaml]", p.PathCount, p.Paths)
	}
	for _, r := range []*run.Run{a, b} {
		if _, n := watchClearanceStatusOverlapTEvidence(sec, r.ID); n != 0 {
			t.Errorf("run %s is unknown: %+v", r.ID, sec.Unknown)
		}
	}
}

// TestWatchStatus_OverlapSeatRefusesUntenantedParent (#6192, condition 9):
// the resolver's own inherited-read rule is overlapSameTenant, which admits an
// untenanted parent in the same repository, but the watch seat's confined
// reader keeps its exact-match accountVisible and refuses it; the two rules
// are not conflated. A child of account A inherits its plan from an
// untenanted parent: the unconfined resolver and an operator read of account
// A resolve the parent's plan, and the seat read is scope_unresolved.
func TestWatchStatus_OverlapSeatRefusesUntenantedParent(t *testing.T) {
	ctx := context.Background()
	f := newWatchStatusFixture(t)
	parent, _ := f.wstPlanRun("", run.StateSucceeded, watchClearanceStatusOverlapTAt(20), "pkg/u/u.yaml")
	child, _ := f.wstPlanRun(wstAcctA, run.StateRunning, watchClearanceStatusOverlapTAt(19))
	child.ParentRunID = &parent.ID
	want := map[string]struct{}{"pkg/u/u.yaml": {}}
	if p, ev := (&Server{cfg: f.cfg}).clearanceResolveScope(ctx, child); ev != "" || !maps.Equal(p, want) {
		t.Fatalf("unconfined resolver (%v, %q), want %v (overlapSameTenant admits the untenanted parent)", p, ev, want)
	}
	for _, tc := range []struct {
		name   string
		seat   bool
		wantEv string
		want   map[string]struct{}
	}{
		{"operator", false, "", want},
		{"watch seat", true, watchClearanceEvidenceScopeUnresolved, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := watchClearanceStatusOverlapTComposer(f)
			c.caller, c.seat = wstAcctA, tc.seat
			rd, reads := c.watchClearanceStatusReader(watchClearanceStatusArtifactBudget)
			reads.scan(child.ID)
			p, ev := rd.clearanceResolveScope(ctx, child)
			if ev != tc.wantEv || !maps.Equal(p, tc.want) {
				t.Errorf("reader (%v, %q), want (%v, %q)", p, ev, tc.want, tc.wantEv)
			}
		})
	}
}

// TestWatchStatus_OverlapInheritedReadProvenance (#6192, plan step 9 and
// condition 9): over a full composition, a VISIBLE inheriting parent's id
// reaches AuditRepo.ListForRunByCategory (the approval fallback) and a hidden
// one's never; a visible fan-out child's id reaches
// ScopeAmendmentRepo.ListByRun and a foreign child's never, its parent being
// unknown scope_unresolved instead.
func TestWatchStatus_OverlapInheritedReadProvenance(t *testing.T) {
	f := newWatchStatusFixture(t)
	vp, vpPlan := f.wstPlanRun("", run.StateSucceeded, watchClearanceStatusOverlapTAt(20), "pkg/v/v.yaml")
	f.wstS0Approve(vp, vpPlan.ID, "pkg/v/add.yaml")
	k, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(19))
	k.ParentRunID = &vp.ID
	f.wstLinkRun(f.campaign("", campaign.StateRunning), k)
	hp, _ := f.wstPlanRun(wstAcctB, run.StateSucceeded, watchClearanceStatusOverlapTAt(18), "pkg/h/h.yaml")
	kh, _ := f.wstPlanRun("", run.StateRunning, watchClearanceStatusOverlapTAt(17))
	kh.ParentRunID = &hp.ID
	f.wstLinkRun(f.campaign("", campaign.StateRunning), kh)
	fp := watchClearanceStatusOverlapTFanOut(f, "", run.StateRunning, 16, []string{"pkg/fp/top.yaml"}, []string{"pkg/fp/a.yaml"})
	f.wstLinkRun(f.campaign("", campaign.StateRunning), fp)
	vc := watchClearanceStatusOverlapTSliceChild(f, fp, "", run.StateSucceeded, 15, 0)
	watchClearanceStatusOverlapTAmend(f, vc, uuid.New(), "pkg/fp/child.yaml")
	fq := watchClearanceStatusOverlapTFanOut(f, "", run.StateRunning, 14, []string{"pkg/fq/top.yaml"}, []string{"pkg/fq/a.yaml"})
	f.wstLinkRun(f.campaign("", campaign.StateRunning), fq)
	fc := watchClearanceStatusOverlapTSliceChild(f, fq, wstAcctB, run.StateSucceeded, 13, 0)
	watchClearanceStatusOverlapTAmend(f, fc, uuid.New(), "pkg/fq/child.yaml")

	aud := &wstRecordingAudit{wstAudit: f.aud}
	sar := &wstRecordingAmendments{Repository: f.sar}
	f.cfg.AuditRepo, f.cfg.ScopeAmendmentRepo = aud, sar
	var audFrom, audTo, sarFrom, sarTo int
	prev := watchClearanceStatusObserve
	watchClearanceStatusObserve = func(active bool) {
		aud.mu.Lock()
		sar.mu.Lock()
		defer aud.mu.Unlock()
		defer sar.mu.Unlock()
		if active {
			audFrom, sarFrom = len(aud.ids), len(sar.ids)
		} else {
			audTo, sarTo = len(aud.ids), len(sar.ids)
		}
	}
	t.Cleanup(func() { watchClearanceStatusObserve = prev })

	sec, _ := watchClearanceStatusOverlapTRead(f)
	aud.mu.Lock()
	gotAud := append([]uuid.UUID(nil), aud.ids[audFrom:audTo]...)
	aud.mu.Unlock()
	sar.mu.Lock()
	gotSar := append([]uuid.UUID(nil), sar.ids[sarFrom:sarTo]...)
	sar.mu.Unlock()

	if !slices.Contains(gotAud, vp.ID) {
		t.Errorf("the visible parent %s never reached AuditRepo.ListForRunByCategory (%v)", vp.ID, gotAud)
	}
	if !slices.Contains(gotSar, vc.ID) {
		t.Errorf("the visible fan-out child %s never reached ScopeAmendmentRepo.ListByRun (%v)", vc.ID, gotSar)
	}
	for name, ids := range map[string][]uuid.UUID{"AuditRepo.ListForRunByCategory": gotAud, "ScopeAmendmentRepo.ListByRun": gotSar} {
		for _, hidden := range []uuid.UUID{hp.ID, fc.ID} {
			if slices.Contains(ids, hidden) {
				t.Errorf("%s read hidden or foreign run %s", name, hidden)
			}
		}
	}
	for _, r := range []*run.Run{k, fp} {
		if ev, n := watchClearanceStatusOverlapTEvidence(sec, r.ID); n != 0 {
			t.Errorf("run %s is unknown %q, want resolved", r.ID, ev)
		}
	}
	if ev, n := watchClearanceStatusOverlapTEvidence(sec, fq.ID); n != 1 || ev != watchClearanceEvidenceScopeUnresolved {
		t.Errorf("parent of a foreign child: evidence %q (%d), want scope_unresolved", ev, n)
	}
	if ev, n := watchClearanceStatusOverlapTEvidence(sec, kh.ID); n != 1 || (ev != watchClearanceEvidenceScopeUnresolved && ev != watchClearanceEvidenceLineageUnresolved) {
		t.Errorf("child of a hidden parent: evidence %q (%d), want unknown", ev, n)
	}
}
