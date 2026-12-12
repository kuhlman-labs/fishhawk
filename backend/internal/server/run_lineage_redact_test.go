package server

// Slice 0 of #6201: a run's lineage links (parent_run_id, decomposed_from) are
// serialized only when the request's direct-GET predicate admits the linked
// run. Fixtures are seeded BY CONSTRUCTION on the fake rows (AccountID / Repo
// set directly), reusing the #6198 fixture H (newRedactFixture: child C in
// account A, repo o/app, DecomposedFrom parent P). Every hidden arm asserts the
// parent uuid is absent from the RAW body, so a mutation that serializes the
// stored id (or leaks it through any other field) goes RED.

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// lineageCountingRunRepo wraps the fixture repo: it counts GetRun per id and
// fails GetRun for failID (a persistent ancestor read error).
type lineageCountingRunRepo struct {
	*orchestratorRepo
	failID uuid.UUID
	mu     sync.Mutex
	calls  map[uuid.UUID]int
}

func (r *lineageCountingRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	r.mu.Lock()
	r.calls[id]++
	r.mu.Unlock()
	if id == r.failID {
		return nil, errors.New("ancestor store unavailable")
	}
	return r.orchestratorRepo.GetRun(ctx, id)
}

func (r *lineageCountingRunRepo) count(id uuid.UUID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[id]
}

// lineageGet drives handleGetRun with query and returns the status and body.
func lineageGet(t *testing.T, s *Server, runID uuid.UUID, query string, withID func(*http.Request) *http.Request) (int, string) {
	t.Helper()
	target := "/v0/runs/" + runID.String()
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleGetRun(w, withID(req))
	return w.Code, w.Body.String()
}

// assertLinkRedacted: 200, the flag true, the id key absent, and no parent
// uuid anywhere in the raw body (either case).
func assertLinkRedacted(t *testing.T, code int, body string, parent uuid.UUID, idKey, flagKey string) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s; a visibility rejection must answer 200", code, body)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatal(err)
	}
	if obj[flagKey] != true {
		t.Fatalf("%s = %v; want true: %s", flagKey, obj[flagKey], body)
	}
	if _, ok := obj[idKey]; ok {
		t.Fatalf("%s present on a redacted link: %s", idKey, body)
	}
	assertNoRunID(t, body, parent)
}

func assertNoRunID(t *testing.T, body string, id uuid.UUID) {
	t.Helper()
	if strings.Contains(strings.ToLower(body), id.String()) {
		t.Fatalf("body names the hidden run %s: %s", id, body)
	}
}

// TestRunLineageRedaction_GetRunHiddenAncestor: one arm per mode. Mechanism:
// the child row stores decomposed_from = P, so mutating project to always
// serialize the stored id puts P's uuid in the body (RED on assertNoRunID).
func TestRunLineageRedaction_GetRunHiddenAncestor(t *testing.T) {
	tokenA := redactCtx(redactTokenA(), nil)
	cookieA := redactCtx(redactCookieA(), nil)
	cases := []struct {
		name       string
		parentAcct string
		parentRepo string
		cfg        func(*Config)
		withID     func(t *testing.T) func(*http.Request) *http.Request
		mutate     func(f *redactFixture)
	}{
		{name: "account", parentAcct: redactAcctB, parentRepo: redactRepo,
			withID: func(*testing.T) func(*http.Request) *http.Request { return tokenA }},
		{name: "repository", parentAcct: redactAcctA, parentRepo: redactHiddenRepo,
			cfg: func(c *Config) {
				c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
				c.RepoVisibility = newFakeRepoVisibility(map[string]bool{redactRepo: true})
			},
			withID: func(*testing.T) func(*http.Request) *http.Request { return cookieA }},
		{name: "seat (untenanted parent)", parentAcct: "", parentRepo: redactRepo,
			withID: func(t *testing.T) func(*http.Request) *http.Request {
				id, seat := redactSeatA(t)
				return redactCtx(id, &seat)
			}},
		{name: "evaluation fault", parentAcct: redactAcctA, parentRepo: redactHiddenRepo,
			cfg: func(c *Config) {
				c.AccountRoles = fakeAccountRoles{role: account.RoleMember}
				c.RepoVisibility = fakeErrOnRepoVisibility{allowed: redactRepo, failing: redactHiddenRepo}
			},
			withID: func(*testing.T) func(*http.Request) *http.Request { return cookieA }},
		{name: "missing ancestor", parentAcct: redactAcctA, parentRepo: redactRepo,
			withID: func(*testing.T) func(*http.Request) *http.Request { return tokenA },
			mutate: func(f *redactFixture) {
				f.rr.mu.Lock()
				delete(f.rr.runs, f.parent.ID)
				f.rr.mu.Unlock()
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedactFixture(t, tc.parentAcct, tc.parentRepo, tc.cfg)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			code, body := lineageGet(t, f.s, f.child.ID, "", tc.withID(t))
			assertLinkRedacted(t, code, body, f.parent.ID, "decomposed_from", "decomposed_from_redacted")
		})
	}
	t.Run("ancestor read error", func(t *testing.T) {
		var wrap *lineageCountingRunRepo
		f := newRedactFixture(t, redactAcctA, redactRepo, func(c *Config) {
			wrap = &lineageCountingRunRepo{orchestratorRepo: c.RunRepo.(*orchestratorRepo), calls: map[uuid.UUID]int{}}
			c.RunRepo = wrap
		})
		wrap.failID = f.parent.ID
		code, body := lineageGet(t, f.s, f.child.ID, "", tokenA)
		assertLinkRedacted(t, code, body, f.parent.ID, "decomposed_from", "decomposed_from_redacted")
	})
	t.Run("recovered child parent_run_id", func(t *testing.T) {
		f := newRedactFixture(t, redactAcctB, redactRepo, nil)
		rec := f.followUpOf(f.parent.ID)
		f.rr.mu.Lock()
		rec.AccountID, rec.Repo = redactAcctA, redactRepo
		f.rr.mu.Unlock()
		code, body := lineageGet(t, f.s, rec.ID, "", tokenA)
		assertLinkRedacted(t, code, body, f.parent.ID, "parent_run_id", "parent_run_id_redacted")
	})
	t.Run("decomposition child carrying both links", func(t *testing.T) {
		f := newRedactFixture(t, redactAcctB, redactRepo, nil)
		f.rr.mu.Lock()
		p := f.parent.ID
		f.child.ParentRunID = &p
		f.rr.mu.Unlock()
		code, body := lineageGet(t, f.s, f.child.ID, "", tokenA)
		assertLinkRedacted(t, code, body, f.parent.ID, "decomposed_from", "decomposed_from_redacted")
		assertLinkRedacted(t, code, body, f.parent.ID, "parent_run_id", "parent_run_id_redacted")
	})
}

// TestRunLineageRedaction_GetRunVisibleAncestor: no over-redaction. A parent
// in the caller's account renders both stored ids and no flag; mutating
// project to always redact goes RED here.
func TestRunLineageRedaction_GetRunVisibleAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctA, redactRepo, nil)
	f.rr.mu.Lock()
	p := f.parent.ID
	f.child.ParentRunID = &p
	f.rr.mu.Unlock()
	code, body := lineageGet(t, f.s, f.child.ID, "", redactCtx(redactTokenA(), nil))
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, body)
	}
	var obj map[string]any
	_ = json.Unmarshal([]byte(body), &obj)
	if obj["decomposed_from"] != p.String() || obj["parent_run_id"] != p.String() {
		t.Fatalf("visible links not serialized: %s", body)
	}
	for _, k := range []string{"decomposed_from_redacted", "parent_run_id_redacted"} {
		if _, ok := obj[k]; ok {
			t.Fatalf("%s set on a visible link: %s", k, body)
		}
	}
}

// TestRunLineageRedaction_OwnHoldDelayKeyNamesHiddenAncestor (C1): the child C
// carries its OWN watch-set hold whose setter.delay_key is
// "lineage:<P>" with P in another account. The own hold passes forViewer's
// visibility check intact, so only projectHoldSetter keeps P's uuid out of
// the body: mutating it to return h unchanged puts "lineage:<P>" in the
// dispatch_hold object (RED). The visible arm keeps the key.
func TestRunLineageRedaction_OwnHoldDelayKeyNamesHiddenAncestor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parentAcct string
		wantKey    func(p uuid.UUID) string
	}{
		{"hidden", redactAcctB, func(uuid.UUID) string { return "lineage:" + redactedRunToken }},
		{"visible", redactAcctA, func(p uuid.UUID) string { return "lineage:" + p.String() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedactFixture(t, tc.parentAcct, redactRepo, nil)
			f.aud.untilMergedSeedPayload(t, f.child.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{
				Action: runDispatchHoldActionSet, Reason: "own watch hold", Actor: "watch:seat",
				dispatchHoldSetFields: dispatchHoldSetFields{Setter: &dispatchHoldSetter{
					Kind: dispatchHoldSetterWatch, SeatID: "seat-1", DelayKey: "lineage:" + f.parent.ID.String(),
				}},
			})
			body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
			if hold == nil || hold["inherited"] != false {
				t.Fatalf("want the child's OWN hold: %v", hold)
			}
			setter, _ := hold["setter"].(map[string]any)
			if setter == nil || setter["delay_key"] != tc.wantKey(f.parent.ID) {
				t.Fatalf("setter = %v; want delay_key %q", setter, tc.wantKey(f.parent.ID))
			}
			if tc.parentAcct == redactAcctB {
				assertNoRunID(t, body, f.parent.ID)
			}
		})
	}
}

// TestRunLineageRedaction_DerivedFieldsWithheld: lineage_complete is derived
// from the parent's child graph. On the visible arm the parent is terminal
// with every child terminal, so lineage_complete renders; on the hidden arm
// it is withheld. Deleting the DecomposedFromRedacted skip in handleGetRun
// (and project's clear) renders it on the hidden arm (RED).
func TestRunLineageRedaction_DerivedFieldsWithheld(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parentAcct string
		want       bool
	}{{"hidden", redactAcctB, false}, {"visible", redactAcctA, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedactFixture(t, tc.parentAcct, redactRepo, nil)
			f.rr.mu.Lock()
			f.parent.State, f.child.State = run.StateSucceeded, run.StateSucceeded
			f.rr.mu.Unlock()
			code, body := lineageGet(t, f.s, f.child.ID, "", redactCtx(redactTokenA(), nil))
			if code != http.StatusOK {
				t.Fatalf("GET = %d %s", code, body)
			}
			var obj map[string]any
			_ = json.Unmarshal([]byte(body), &obj)
			_, got := obj["lineage_complete"]
			if got != tc.want {
				t.Fatalf("lineage_complete present = %v; want %v: %s", got, tc.want, body)
			}
		})
	}
}

// TestRunLineageRedaction_IncludeErrorContract (C4): a visibility REJECTION
// with include=campaign_link answers 200 with the link redacted; a persistent
// ancestor READ ERROR that reaches the campaign_link include keeps its
// fail-closed 503 (campaign_link_unavailable). Neither body names the
// ancestor. Removing the 503 branch (serving the include best-effort) turns
// the error arm's status assertion RED.
func TestRunLineageRedaction_IncludeErrorContract(t *testing.T) {
	cmp := func(c *Config) { c.CampaignRepo = &holdCampaignRepo{fakeCampaignRepo: newFakeCampaignRepo()} }
	t.Run("rejection answers 200 redacted", func(t *testing.T) {
		f := newRedactFixture(t, redactAcctB, redactRepo, cmp)
		code, body := lineageGet(t, f.s, f.child.ID, "include=campaign_link", redactCtx(redactTokenA(), nil))
		assertLinkRedacted(t, code, body, f.parent.ID, "decomposed_from", "decomposed_from_redacted")
	})
	t.Run("read error answers 503", func(t *testing.T) {
		var wrap *lineageCountingRunRepo
		f := newRedactFixture(t, redactAcctA, redactRepo, func(c *Config) {
			cmp(c)
			wrap = &lineageCountingRunRepo{orchestratorRepo: c.RunRepo.(*orchestratorRepo), calls: map[uuid.UUID]int{}}
			c.RunRepo = wrap
		})
		wrap.failID = f.parent.ID
		code, body := lineageGet(t, f.s, f.child.ID, "include=campaign_link", redactCtx(redactTokenA(), nil))
		if code != http.StatusServiceUnavailable || !strings.Contains(body, "campaign_link_unavailable") {
			t.Fatalf("GET = %d %s; want 503 campaign_link_unavailable", code, body)
		}
		assertNoRunID(t, body, f.parent.ID)
	})
}

// TestRunLineageRedaction_ListHiddenAncestor: the list projects per row.
// Reverting the list loop to toRunResponse serializes P's id on C's row (RED).
// The parent row itself stays listed (page membership is the list's own rule,
// unchanged), while the child's link to it is redacted.
func TestRunLineageRedaction_ListHiddenAncestor(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs", nil)
	w := httptest.NewRecorder()
	f.s.handleListRuns(w, redactCtx(redactTokenA(), nil)(req))
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page)
	var sawParent, sawChild bool
	for _, it := range page.Items {
		switch it["id"] {
		case f.parent.ID.String():
			sawParent = true
		case f.child.ID.String():
			sawChild = true
			if it["decomposed_from_redacted"] != true || it["decomposed_from"] != nil {
				t.Fatalf("child row link not redacted: %v", it)
			}
		}
	}
	if !sawParent || !sawChild {
		t.Fatalf("page membership changed (parent %v, child %v): %s", sawParent, sawChild, w.Body.String())
	}
}

// TestRunLineageRedaction_ListMemoizesAncestor: three children of one OFF-page
// parent (repo filter o/app excludes it) cost exactly one parent GetRun.
// Making load bypass the memo reads the parent three times (RED).
func TestRunLineageRedaction_ListMemoizesAncestor(t *testing.T) {
	var wrap *lineageCountingRunRepo
	f := newRedactFixture(t, redactAcctB, redactHiddenRepo, func(c *Config) {
		wrap = &lineageCountingRunRepo{orchestratorRepo: c.RunRepo.(*orchestratorRepo), calls: map[uuid.UUID]int{}}
		c.RunRepo = wrap
	})
	for i := 0; i < 2; i++ {
		c := f.childOf(f.parent.ID)
		f.rr.mu.Lock()
		c.AccountID, c.Repo = redactAcctA, redactRepo
		f.rr.mu.Unlock()
	}
	req := httptest.NewRequest(http.MethodGet, "/v0/runs?repo="+redactRepo, nil)
	w := httptest.NewRecorder()
	f.s.handleListRuns(w, redactCtx(redactTokenA(), nil)(req))
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body.String())
	}
	assertNoRunID(t, w.Body.String(), f.parent.ID)
	if n := wrap.count(f.parent.ID); n != 1 {
		t.Fatalf("parent GetRun calls = %d; want exactly 1 (memoized)", n)
	}
}

// TestRunLineageRedaction_WriteEchoes: the cancel echo (runs.go) renders
// through the viewer; reverting it to toRunResponse serializes the hidden
// parent's id (RED). The other echo sites (create replay, create, recover
// :301/:424/:770, redrive, revive, campaign start-item) are GUARD-ONLY: they
// mint or re-open a run whose lineage the verb itself wrote under the
// caller's own write authority, and their fixtures are not constructible
// with a rejected ancestor cheaply; TestRunLineageRedaction_EveryRunResponseProjected
// pins that each renders through the viewer.
func TestRunLineageRedaction_WriteEchoes(t *testing.T) {
	f := newRedactFixture(t, redactAcctB, redactRepo, nil)
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+f.child.ID.String()+"/cancel", nil)
	req.SetPathValue("run_id", f.child.ID.String())
	w := httptest.NewRecorder()
	f.s.handleCancelRun(w, redactCtx(redactTokenA(), nil)(req))
	assertLinkRedacted(t, w.Code, w.Body.String(), f.parent.ID, "decomposed_from", "decomposed_from_redacted")
}

// TestRunLineageRedaction_EveryRunResponseProjected is a go/parser source
// guard over the package's NON-TEST .go files only (_test.go files are
// skipped, since tests call toRunResponse directly to pin its shape):
// toRunResponse must be called from exactly one function, the viewer's
// response method. Reverting any render site to toRunResponse goes RED.
func TestRunLineageRedaction_EveryRunResponseProjected(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var callers []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "toRunResponse" {
					callers = append(callers, name+":"+fn.Name.Name)
				}
				return true
			})
		}
	}
	if len(callers) != 1 || callers[0] != "run_lineage_redact.go:response" {
		t.Fatalf("toRunResponse callers = %v; want exactly [run_lineage_redact.go:response] (route every run render through runLineageViewer)", callers)
	}
}

// --- scope-amendment reason projection (C5; amendment 3c3eb7fc) ---

// listAmendmentsAs seeds one amendment on runID with reason / decision
// reason and returns the listed item's reason and decision_reason.
func listAmendmentsAs(t *testing.T, s *Server, ar *fakeScopeAmendmentRepo, runID uuid.UUID, reason string, decision *string) (string, string) {
	t.Helper()
	a, err := ar.Create(context.Background(), scopeamendment.CreateParams{
		RunID: runID, StageID: uuid.New(), Reason: reason,
		Paths: []scopeamendment.PathEntry{{Path: "a/b.go", Operation: "modify"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ar.mu.Lock()
	ar.rows[a.ID].DecisionReason = decision
	ar.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String()+"/scope-amendments", nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleListScopeAmendments(w, redactCtx(redactTokenA(), nil)(req))
	if w.Code != http.StatusOK {
		t.Fatalf("list amendments = %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Items []struct {
			Reason         string  `json:"reason"`
			DecisionReason *string `json:"decision_reason"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Items) != 1 {
		t.Fatalf("decode: %v %s", err, w.Body.String())
	}
	dr := ""
	if out.Items[0].DecisionReason != nil {
		dr = *out.Items[0].DecisionReason
	}
	return out.Items[0].Reason, dr
}

// TestRunLineageRedaction_ScopeAmendmentReason: four exact-string arms over
// the recover.go reason shape. Counterfactuals: deleting the projection loop
// in handleListScopeAmendments leaves the hidden uuid in arms 1 and 4 (RED);
// making projectText redact every uuid turns arms 2 and 3 RED; dropping the
// self exemption makes arm 3 look the read run up (probe RED) — the read run
// is in account A, so only the probe observes it.
func TestRunLineageRedaction_ScopeAmendmentReason(t *testing.T) {
	newF := func(t *testing.T, parentAcct string, cfg func(*Config)) (*redactFixture, *fakeScopeAmendmentRepo) {
		ar := newFakeScopeAmendmentRepo()
		f := newRedactFixture(t, parentAcct, redactRepo, func(c *Config) {
			c.ScopeAmendmentRepo = ar
			if cfg != nil {
				cfg(c)
			}
		})
		return f, ar
	}
	t.Run("hidden parent is redacted", func(t *testing.T) {
		f, ar := newF(t, redactAcctB, nil)
		got, _ := listAmendmentsAs(t, f.s, ar, f.child.ID,
			"operator-named scope amendment at category-B recovery of run "+f.parent.ID.String(), nil)
		if want := "operator-named scope amendment at category-B recovery of run [redacted run]"; got != want {
			t.Fatalf("reason = %q; want %q", got, want)
		}
	})
	t.Run("visible parent is kept", func(t *testing.T) {
		f, ar := newF(t, redactAcctA, nil)
		want := "inherited APPROVED scope amendment from parent run " + f.parent.ID.String()
		if got, _ := listAmendmentsAs(t, f.s, ar, f.child.ID, want, nil); got != want {
			t.Fatalf("reason = %q; want %q", got, want)
		}
	})
	t.Run("own run id is kept and never looked up", func(t *testing.T) {
		f, ar := newF(t, redactAcctB, nil)
		var mu sync.Mutex
		looked := map[uuid.UUID]int{}
		probe := func(id uuid.UUID) { mu.Lock(); looked[id]++; mu.Unlock() }
		a, _ := ar.Create(context.Background(), scopeamendment.CreateParams{
			RunID: f.child.ID, StageID: uuid.New(), Reason: "self " + f.child.ID.String(),
			Paths: []scopeamendment.PathEntry{{Path: "a/b.go", Operation: "modify"}},
		})
		_ = a
		req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+f.child.ID.String()+"/scope-amendments", nil)
		req.SetPathValue("run_id", f.child.ID.String())
		req = redactCtx(redactTokenA(), nil)(req)
		req = req.WithContext(withLineageViewerProbe(req.Context(), probe))
		w := httptest.NewRecorder()
		f.s.handleListScopeAmendments(w, req)
		want := `"reason":"self ` + f.child.ID.String() + `"`
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("body = %s; want %s", w.Body.String(), want)
		}
		if looked[f.child.ID] != 0 {
			t.Fatalf("the read run's own id was looked up %d times; want 0", looked[f.child.ID])
		}
	})
	t.Run("viewer error redacts (fail closed, either case)", func(t *testing.T) {
		var wrap *lineageCountingRunRepo
		f, ar := newF(t, redactAcctA, func(c *Config) {
			wrap = &lineageCountingRunRepo{orchestratorRepo: c.RunRepo.(*orchestratorRepo), calls: map[uuid.UUID]int{}}
			c.RunRepo = wrap
		})
		wrap.failID = f.parent.ID
		dec := "approved; see run " + strings.ToUpper(f.parent.ID.String())
		got, gotDec := listAmendmentsAs(t, f.s, ar, f.child.ID, "recovery of run "+f.parent.ID.String(), &dec)
		if got != "recovery of run [redacted run]" || gotDec != "approved; see run [redacted run]" {
			t.Fatalf("reason = %q, decision_reason = %q; want both redacted", got, gotDec)
		}
	})
}
