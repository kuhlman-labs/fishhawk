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
	"fmt"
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
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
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

// r1Case is one D108 R1 delay_key arm: the stored key for parent P (and a
// campaign id), the key the caller must read, and whether P must be absent.
type r1Case struct {
	name       string
	parentAcct string
	key        func(p, cid uuid.UUID) string
	want       func(p, cid uuid.UUID) string
	hidden     bool
}

func r1Cases() []r1Case {
	return []r1Case{
		{"hidden lineage root", redactAcctB,
			func(p, _ uuid.UUID) string { return "lineage:" + p.String() },
			func(uuid.UUID, uuid.UUID) string { return "lineage:" + redactedRunToken }, true},
		{"visible lineage root", redactAcctA,
			func(p, _ uuid.UUID) string { return "lineage:" + p.String() },
			func(p, _ uuid.UUID) string { return "lineage:" + p.String() }, false},
		{"campaign key", redactAcctB,
			func(_, cid uuid.UUID) string { return "campaign:" + cid.String() },
			func(_, cid uuid.UUID) string { return "campaign:" + cid.String() }, false},
	}
}

func r1OwnHold(key string) runDispatchHoldAuditPayload {
	return runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionSet, Reason: "own watch hold", Actor: "watch:seat",
		dispatchHoldSetFields: dispatchHoldSetFields{Setter: &dispatchHoldSetter{
			Kind: dispatchHoldSetterWatch, SeatID: "seat-1", DelayKey: key,
		}},
	}
}

// TestRunLineageRedaction_HoldDelayKeyEverySurface (D108 R1, 024fbc19,
// cd50c310): the SAME caller reads the same own watch-set hold on GET run
// and on the hold-verb echo. A visible lineage root renders verbatim on both
// (every site passes the request viewer's admits), a hidden root renders as
// the token, and a campaign key renders verbatim with no GetRun of the
// campaign id. Dropping admits at the verb echo over-redacts the visible
// root there (RED); dropping the lineage: prefix check rewrites the campaign
// key (RED).
func TestRunLineageRedaction_HoldDelayKeyEverySurface(t *testing.T) {
	for _, tc := range r1Cases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedactFixture(t, tc.parentAcct, redactRepo, nil)
			counting := &lineageCountingRunRepo{orchestratorRepo: f.rr, calls: map[uuid.UUID]int{}}
			f.s.cfg.RunRepo = counting
			cid := uuid.New()
			f.aud.untilMergedSeedPayload(t, f.child.ID, CategoryRunDispatchHoldSet, r1OwnHold(tc.key(f.parent.ID, cid)))
			want := tc.want(f.parent.ID, cid)
			body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
			if setter, _ := hold["setter"].(map[string]any); setter == nil || setter["delay_key"] != want {
				t.Fatalf("GET run setter = %v; want delay_key %q", hold["setter"], want)
			}
			w := f.postHold(t, f.child.ID.String(), `{"action":"clear","reason":"stale episode","episode_sequence":999999}`, redactCtx(redactTokenA(), nil))
			echo := rdhHoldObject(t, w)
			if setter, _ := echo["setter"].(map[string]any); setter == nil || setter["delay_key"] != want {
				t.Fatalf("hold echo setter = %v; want delay_key %q (%s)", echo["setter"], want, w.Body.String())
			}
			if tc.hidden {
				assertNoRunID(t, body, f.parent.ID)
				assertNoRunID(t, w.Body.String(), f.parent.ID)
			}
			if n := counting.count(cid); n != 0 {
				t.Fatalf("GetRun(campaign id) = %d; a campaign id is never looked up as a run", n)
			}
		})
	}
}

// TestRunLineageRedaction_HoldDelayKeyWatchStatus (D108 R1): the watch
// status read of the same own hold answers like GET run. Passing no admits
// at the watch site over-redacts the visible root (RED).
func TestRunLineageRedaction_HoldDelayKeyWatchStatus(t *testing.T) {
	for _, tc := range r1Cases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			acct := wstAcctB
			if tc.parentAcct == redactAcctA {
				acct = wstAcctA
			}
			p := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateRunning, wsNow.Add(-2*time.Hour))
			p.AccountID = acct
			c, _ := f.run(wstAcctA, true)
			f.runs.mu.Lock()
			c.DecomposedFrom = &p.ID
			f.runs.mu.Unlock()
			cid := uuid.New()
			untilMergedWstSeed(f.aud, c.ID, CategoryRunDispatchHoldSet, 5, r1OwnHold(tc.key(p.ID, cid)))
			raw, m := f.body(wstIdentity(wstAcctA))
			h := untilMergedWstRunHold(t, m, c.ID)
			want := tc.want(p.ID, cid)
			if setter, _ := h["setter"].(map[string]any); setter == nil || setter["delay_key"] != want {
				t.Fatalf("watch setter = %v; want delay_key %q", h["setter"], want)
			}
			if tc.hidden && strings.Contains(strings.ToLower(raw), p.ID.String()) {
				t.Fatalf("watch body names the hidden root %s", p.ID)
			}
		})
	}
}

// TestRunLineageRedaction_HoldDelayKeyCampaignStatus (D108 R1): the campaign
// status read of the item run's own hold answers like GET run. Passing no
// admits at campaign_item_awaiting over-redacts the visible root (RED).
func TestRunLineageRedaction_HoldDelayKeyCampaignStatus(t *testing.T) {
	caller := gateViewReadIdentity()
	caller.AccountID = cadrAcctA
	for _, tc := range r1Cases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newAwaitingFixture(t)
			acct := cadrAcctB
			if tc.parentAcct == redactAcctA {
				acct = cadrAcctA
			}
			root := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, nil, nil)
			root.AccountID = acct
			h := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, nil, nil)
			h.AccountID = cadrAcctA
			h.AutoDispatch, h.RunnerKind = true, run.RunnerKindLocal
			f.rr.seedStage(h.ID, 1, run.StageStatePending)
			cid := uuid.New()
			body, err := json.Marshal(r1OwnHold(tc.key(root.ID, cid)))
			if err != nil {
				t.Fatal(err)
			}
			f.au.mu.Lock()
			f.au.rows[h.ID] = append(f.au.rows[h.ID], &audit.Entry{Sequence: 9, Category: CategoryRunDispatchHoldSet,
				Timestamp: time.Unix(1_700_000_100, 0).UTC(), Payload: body})
			f.au.mu.Unlock()
			c := f.s.cfg.CampaignRepo.(*holdCampaignRepo).seedCampaignWithItems(cadrVisible, "issue:70", []*campaign.Item{
				{IssueRef: "issue:71", State: campaign.ItemStateRunning, RunID: idp(h.ID), Position: 0},
			})
			w := callCampaignStatusAs(f.s, c.ID, caller)
			blk := cadrRawAwaiting(t, w)["issue:71"]
			hold, _ := blk["dispatch_hold"].(map[string]any)
			want := tc.want(root.ID, cid)
			if setter, _ := hold["setter"].(map[string]any); setter == nil || setter["delay_key"] != want {
				t.Fatalf("campaign status setter = %v; want delay_key %q (%s)", hold["setter"], want, w.Body.String())
			}
			if tc.hidden {
				assertNoRunID(t, w.Body.String(), root.ID)
			}
		})
	}
}

// r3Viewer builds a viewer for redactTokenA over a counting repo seeded with
// a visible run V (account A) and a run F whose GetRun fails.
func r3Viewer(t *testing.T) (*runLineageViewer, *lineageCountingRunRepo, uuid.UUID, uuid.UUID) {
	t.Helper()
	rr := newOrchestratorRepo()
	v, fl := rr.seedRun(), rr.seedRun()
	rr.mu.Lock()
	v.AccountID, v.Repo = redactAcctA, redactRepo
	fl.AccountID, fl.Repo = redactAcctA, redactRepo
	rr.mu.Unlock()
	counting := &lineageCountingRunRepo{orchestratorRepo: rr, calls: map[uuid.UUID]int{}, failID: fl.ID}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: counting})
	ctx := context.WithValue(context.Background(), ctxKeyIdentity, redactTokenA())
	return s.newRunLineageViewer(ctx), counting, v.ID, fl.ID
}

// TestRunLineageRedaction_ProjectTextPartialFailure (50af09d6): a text naming
// a VISIBLE run and a run whose read FAILS redacts BOTH foreign ids, in
// either order, and keeps the read run's own id. Deciding each id on its own
// keeps the visible one (RED).
func TestRunLineageRedaction_ProjectTextPartialFailure(t *testing.T) {
	self := uuid.New()
	for _, order := range []string{"visible first", "failing first"} {
		t.Run(order, func(t *testing.T) {
			viewer, _, vis, fail := r3Viewer(t)
			a, b := vis, fail
			if order == "failing first" {
				a, b = fail, vis
			}
			got := viewer.projectText("x "+a.String()+" y "+b.String()+" self "+self.String(), self)
			want := "x " + redactedRunToken + " y " + redactedRunToken + " self " + self.String()
			if got != want {
				t.Fatalf("projectText = %q; want %q", got, want)
			}
		})
	}
}

// TestRunLineageRedaction_ProjectTextBounded (1e08ae31, D108 R3): a text
// naming more than lineageTextMaxIDs distinct foreign ids redacts them all
// with ZERO reads; across texts a response spends at most
// lineageTextMaxLoads memo-miss reads, and an id past that budget redacts.
// Removing the per-text cap reads every id (RED on the zero count); removing
// the budget reads every id of every text (RED on the total).
func TestRunLineageRedaction_ProjectTextBounded(t *testing.T) {
	total := func(c *lineageCountingRunRepo) int {
		c.mu.Lock()
		defer c.mu.Unlock()
		n := 0
		for _, k := range c.calls {
			n += k
		}
		return n
	}
	t.Run("per-text cap", func(t *testing.T) {
		viewer, counting, _, _ := r3Viewer(t)
		var parts []string
		for i := 0; i <= lineageTextMaxIDs; i++ {
			parts = append(parts, uuid.NewString())
		}
		got := viewer.projectText(strings.Join(parts, " "), uuid.Nil)
		if strings.Count(got, redactedRunToken) != lineageTextMaxIDs+1 {
			t.Fatalf("over-cap text = %q; want every foreign id redacted", got)
		}
		if n := total(counting); n != 0 {
			t.Fatalf("over-cap text spent %d GetRun; want 0", n)
		}
	})
	t.Run("per-response budget", func(t *testing.T) {
		viewer, counting, _, _ := r3Viewer(t)
		for i := 0; i < 2*lineageTextMaxLoads/lineageTextMaxIDs+1; i++ {
			var parts []string
			for j := 0; j < lineageTextMaxIDs; j++ {
				parts = append(parts, uuid.NewString())
			}
			viewer.projectText(strings.Join(parts, " "), uuid.Nil)
		}
		if n := total(counting); n > lineageTextMaxLoads {
			t.Fatalf("one response spent %d GetRun on text; want at most %d", n, lineageTextMaxLoads)
		}
	})
}

// TestRunLineageRedaction_PendingAmendmentReasonReads (D108 R3): the reason
// on watch status pending_amendments and on the campaign pending-amendments
// read is projected like GET scope-amendments: a run id the caller cannot
// GET (a deleted parent) reads as the token, the row's own id is kept.
// Deleting either projection serializes the hidden id (RED).
func TestRunLineageRedaction_PendingAmendmentReasonReads(t *testing.T) {
	gone := uuid.New()
	t.Run("watch status", func(t *testing.T) {
		f := newWatchStatusFixture(t)
		c, impl := f.run("", true)
		f.amendment(c.ID, impl.ID, "a/b.go", "recovery of run "+gone.String()+" for "+c.ID.String())
		raw, _ := f.body(wstIdentity(""))
		if strings.Contains(raw, gone.String()) {
			t.Fatalf("watch pending reason names the hidden run:\n%s", raw)
		}
		if !strings.Contains(raw, "recovery of run "+redactedRunToken+" for "+c.ID.String()) {
			t.Fatalf("watch pending reason not projected (own id kept):\n%s", raw)
		}
	})
	t.Run("campaign pending amendments", func(t *testing.T) {
		s, rr, cr, ar := newPendingAmendServer()
		item := seedPARun(rr, "acme/widgets", nil, nil)
		st := seedPAImplement(rr, item.ID, run.StageStateRunning)
		if _, err := ar.Create(context.Background(), scopeamendment.CreateParams{
			RunID: item.ID, StageID: st.ID, Reason: "inherited from parent run " + gone.String(),
			Paths: []scopeamendment.PathEntry{{Path: "a/b.go", Operation: scopeamendment.OperationModify}},
		}); err != nil {
			t.Fatal(err)
		}
		cr.seedCampaignWithItems("acme/widgets", "issue:10", []*campaign.Item{
			{IssueRef: "issue:3", State: campaign.ItemStateRunning, RunID: idp(item.ID)},
		})
		w := callCampaignPendingAmendments(s, item.ID.String(), gateViewReadIdentity())
		got := decodePendingAmendments(t, w)
		if len(got.Items) != 1 || got.Items[0].Amendment.Reason != "inherited from parent run "+redactedRunToken {
			t.Fatalf("campaign pending items = %+v; want the reason projected", got.Items)
		}
		if strings.Contains(w.Body.String(), gone.String()) {
			t.Fatalf("campaign pending body names the hidden run: %s", w.Body.String())
		}
	})
}

// TestRunLineageRedaction_SliceDependsOnWithheld (R6 / 28e805ca): a fan-out
// child C (slice 1, account A) of parent P whose APPROVED plan declares
// slice 1 depends on slice 0. With P visible slice_depends_on is [0]; with
// P hidden (account B) it is withheld. Deleting the DecomposedFromRedacted
// guard in handleGetRun (and project's clear) renders [0] on the hidden arm
// (RED); the visible arm proves the fixture resolves.
func TestRunLineageRedaction_SliceDependsOnWithheld(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parentAcct string
		want       bool
	}{{"hidden", redactAcctB, false}, {"visible", redactAcctA, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, rr, art := newGuardServer(t)
			parentID := seedParentDecompPlan(t, rr, art, [][]int{nil, {0}})
			child := seedGuardChild(rr, parentID, 1, run.StateRunning)
			rr.mu.Lock()
			rr.runs[parentID].AccountID, rr.runs[parentID].Repo = tc.parentAcct, redactRepo
			rr.runs[child.ID].AccountID, rr.runs[child.ID].Repo = redactAcctA, redactRepo
			rr.mu.Unlock()
			code, body := lineageGet(t, s, child.ID, "", redactCtx(redactTokenA(), nil))
			if code != http.StatusOK {
				t.Fatalf("GET = %d %s", code, body)
			}
			if got := strings.Contains(body, `"slice_depends_on":[0]`); got != tc.want {
				t.Fatalf("slice_depends_on present = %v; want %v: %s", got, tc.want, body)
			}
			if !tc.want {
				assertNoRunID(t, body, parentID)
			}
		})
	}
}

// TestRunLineageRedaction_ProjectTextVisibilityStoreError (50af09d6, D108
// F2): a COOKIE caller whose repository-visibility store FAILS for one
// foreign run's repository: a text naming that run and a run in an allowed
// repository redacts BOTH foreign ids, in either order, and keeps the read
// run's own id. Collapsing the store error to hidden (lineageHidden) keeps
// the allowed run's id (RED).
func TestRunLineageRedaction_ProjectTextVisibilityStoreError(t *testing.T) {
	for _, order := range []string{"visible first", "failing first"} {
		t.Run(order, func(t *testing.T) {
			rr := newOrchestratorRepo()
			vis, fail, self := rr.seedRun(), rr.seedRun(), rr.seedRun()
			rr.mu.Lock()
			vis.AccountID, vis.Repo = redactAcctA, redactRepo
			fail.AccountID, fail.Repo = redactAcctA, redactHiddenRepo
			self.AccountID, self.Repo = redactAcctA, redactRepo
			rr.mu.Unlock()
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr,
				AccountRoles:   fakeAccountRoles{role: account.RoleMember},
				RepoVisibility: fakeErrOnRepoVisibility{allowed: redactRepo, failing: redactHiddenRepo}})
			ctx := context.WithValue(context.Background(), ctxKeyIdentity, redactCookieA())
			viewer := s.newRunLineageViewer(ctx)
			a, b := vis.ID, fail.ID
			if order == "failing first" {
				a, b = fail.ID, vis.ID
			}
			got := viewer.projectText("x "+a.String()+" y "+b.String()+" self "+self.ID.String(), self.ID)
			for _, id := range []uuid.UUID{vis.ID, fail.ID} {
				if strings.Contains(got, id.String()) {
					t.Fatalf("projectText = %q names foreign run %s beside a visibility store error", got, id)
				}
			}
			if want := "x " + redactedRunToken + " y " + redactedRunToken + " self " + self.ID.String(); got != want {
				t.Fatalf("projectText = %q; want %q", got, want)
			}
		})
	}
}

// TestRunLineageRedaction_WatchStatusSharesOneViewer (1e08ae31, D108 F6):
// ONE watch-status response shares one lineage viewer (one lookup budget)
// across the top-level pending_amendments and every campaign's pending
// amendments. Three campaigns each hold a run whose two pending reasons name
// 16 distinct unknown uuids (48 in all): the response's viewer lookups stay
// within lineageTextMaxLoads. A per-campaign viewer spends 16 per campaign
// on top of the top-level budget (RED on the total).
func TestRunLineageRedaction_WatchStatusSharesOneViewer(t *testing.T) {
	f := newWatchStatusFixture(t)
	for i := 0; i < 3; i++ {
		r, impl := f.run("", true)
		for j := 0; j < 2; j++ {
			var parts []string
			for k := 0; k < lineageTextMaxIDs; k++ {
				parts = append(parts, uuid.NewString())
			}
			f.amendment(r.ID, impl.ID, fmt.Sprintf("a/f%d_%d.go", i, j), "names "+strings.Join(parts, " "))
		}
		rid := r.ID
		f.campaign("", campaign.StateRunning, &campaign.Item{IssueRef: fmt.Sprintf("issue:%d", 80+i), State: campaign.ItemStateRunning, RunID: &rid})
	}
	var mu sync.Mutex
	loads := 0
	owner, name, _ := strings.Cut(wstRepo, "/")
	req := httptest.NewRequest(http.MethodGet, "/v0/repos/"+wstRepo+"/watch-status", nil)
	req.SetPathValue("owner", owner)
	req.SetPathValue("name", name)
	req = withIdentity(req, wstIdentity(""))
	req = req.WithContext(withLineageViewerProbe(req.Context(), func(uuid.UUID) {
		mu.Lock()
		loads++
		mu.Unlock()
	}))
	w := httptest.NewRecorder()
	f.server().handleGetWatchStatus(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("watch status = %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"pending_amendments"`) || strings.Count(w.Body.String(), redactedRunToken) == 0 {
		t.Fatalf("fixture did not render projected pending amendments:\n%s", w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if loads > lineageTextMaxLoads {
		t.Fatalf("one watch-status response spent %d viewer GetRun lookups across 3 campaigns; want at most %d (one shared budget)", loads, lineageTextMaxLoads)
	}
}

// TestRunLineageRedaction_WatchPendingReasonVisibilityStoreError (D108 F2,
// watch composer): a cookie caller whose repository-visibility store FAILS
// for one foreign run's repository reads a pending reason naming that run
// and a visible run with BOTH redacted, the row's own id kept. Collapsing
// runRowVisibleErr's store error to hidden keeps the visible id (RED).
func TestRunLineageRedaction_WatchPendingReasonVisibilityStoreError(t *testing.T) {
	f := newWatchStatusFixture(t)
	f.cfg.RepoVisibility = fakeErrOnRepoVisibility{allowed: wstRepo, failing: "o/failing"}
	c, impl := f.run("", true)
	vis := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateSucceeded, wsNow.Add(-3*time.Hour))
	fail := seedRun(f.runs.fakeRepo, "o/failing", "feature_change", run.StateSucceeded, wsNow.Add(-3*time.Hour))
	f.amendment(c.ID, impl.ID, "a/b.go", "see "+vis.ID.String()+" and "+fail.ID.String()+" for "+c.ID.String())
	cookie := Identity{Subject: "github:alice", UserID: "00000000-0000-0000-0000-0000000000a1",
		SessionID: "00000000-0000-0000-0000-0000000000a2"}
	raw, _ := f.body(cookie)
	for _, id := range []uuid.UUID{vis.ID, fail.ID} {
		if strings.Contains(raw, id.String()) {
			t.Fatalf("watch pending reason names foreign run %s beside a visibility store error:\n%s", id, raw)
		}
	}
	if !strings.Contains(raw, "see "+redactedRunToken+" and "+redactedRunToken+" for "+c.ID.String()) {
		t.Fatalf("watch pending reason not projected (own id kept, both foreign redacted):\n%s", raw)
	}
}

// --- D115: free-text echoes of an ancestor run id ---

// d115Case is one D115 arm: the parent's account and whether the parent is
// hidden from redactTokenA.
type d115Case struct {
	name       string
	parentAcct string
	hidden     bool
}

func d115Cases() []d115Case {
	return []d115Case{{"hidden parent", redactAcctB, true}, {"visible parent", redactAcctA, false}}
}

// d115Want is text with p replaced by the redacted token on a hidden arm and
// verbatim on a visible one.
func d115Want(text string, p uuid.UUID, hidden bool) string {
	if hidden {
		return strings.ReplaceAll(text, p.String(), redactedRunToken)
	}
	return text
}

// TestRunLineageRedaction_OwnHoldReasonNamesAncestor (D115 H1): C carries
// its OWN watch-set hold whose operator-typed reason AND setter.delay_key
// both name its parent P. GET run, the hold-verb echo (a stale clear, and a
// fresh set whose typed reason names P) and the host-dispatch hold guard all
// render the reason through the request viewer: a hidden P reads as the
// redacted token with the surrounding text kept, a visible P verbatim.
// Mechanism: skipping the reason projection in projectHoldLineage leaves P
// in dispatch_hold.reason (and the guard's details.reason) on the hidden arm
// while the delay_key projection still redacts the setter (RED).
func TestRunLineageRedaction_OwnHoldReasonNamesAncestor(t *testing.T) {
	for _, tc := range d115Cases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedactFixture(t, tc.parentAcct, redactRepo, nil)
			reason := "parked until parent run " + f.parent.ID.String() + " lands"
			want := d115Want(reason, f.parent.ID, tc.hidden)
			payload := r1OwnHold("lineage:" + f.parent.ID.String())
			payload.Reason = reason
			f.aud.untilMergedSeedPayload(t, f.child.ID, CategoryRunDispatchHoldSet, payload)

			body, hold := getRunAs(t, f.s, f.child.ID, redactCtx(redactTokenA(), nil))
			if hold == nil || hold["inherited"] != false || hold["reason"] != want {
				t.Fatalf("GET run dispatch_hold = %v; want C's own hold with reason %q", hold, want)
			}
			w := f.postHold(t, f.child.ID.String(), `{"action":"clear","reason":"stale episode","episode_sequence":999999}`, redactCtx(redactTokenA(), nil))
			if w.Code != http.StatusOK {
				t.Fatalf("clear = %d %s", w.Code, w.Body.String())
			}
			if echo := rdhHoldObject(t, w); echo == nil || echo["reason"] != want {
				t.Fatalf("hold echo dispatch_hold = %v; want reason %q", echo, want)
			}
			req := redactCtx(redactTokenA(), nil)(httptest.NewRequest(http.MethodPost, "/", nil))
			ref := f.s.guardRunDispatchHold(req.Context(), f.child, f.stage)
			if ref == nil || ref.Details["reason"] != want {
				t.Fatalf("host-dispatch guard = %+v; want details.reason %q", ref, want)
			}
			guard, err := json.Marshal(ref)
			if err != nil {
				t.Fatal(err)
			}
			if tc.hidden {
				assertNoRunID(t, body, f.parent.ID)
				assertNoRunID(t, w.Body.String(), f.parent.ID)
				assertNoRunID(t, string(guard), f.parent.ID)
			}

			// A fresh operator set whose typed reason names P echoes it the
			// same way.
			g := newRedactFixture(t, tc.parentAcct, redactRepo, nil)
			typed := "hold: parent run " + g.parent.ID.String() + " is mid-migration"
			setBody, err := json.Marshal(map[string]string{"action": "set", "reason": typed})
			if err != nil {
				t.Fatal(err)
			}
			sw := g.postHold(t, g.child.ID.String(), string(setBody), redactCtx(redactTokenA(), nil))
			if sw.Code != http.StatusOK {
				t.Fatalf("set = %d %s", sw.Code, sw.Body.String())
			}
			if echo := rdhHoldObject(t, sw); echo == nil || echo["inherited"] != false ||
				echo["reason"] != d115Want(typed, g.parent.ID, tc.hidden) {
				t.Fatalf("set echo dispatch_hold = %v; want reason %q", echo, d115Want(typed, g.parent.ID, tc.hidden))
			}
			if tc.hidden {
				assertNoRunID(t, sw.Body.String(), g.parent.ID)
			}
		})
	}
}

// TestRunLineageRedaction_OwnHoldReasonWatchAndCampaignStatus (D115 H1): the
// watch status runs[].dispatch_hold and the campaign status awaiting block
// render the same own-hold reason through their request viewer. Skipping
// the reason projection in projectHoldLineage leaves the hidden root in the
// body (RED).
func TestRunLineageRedaction_OwnHoldReasonWatchAndCampaignStatus(t *testing.T) {
	for _, tc := range d115Cases() {
		t.Run("watch status/"+tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			acct := wstAcctB
			if !tc.hidden {
				acct = wstAcctA
			}
			p := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateRunning, wsNow.Add(-2*time.Hour))
			p.AccountID = acct
			c, _ := f.run(wstAcctA, true)
			f.runs.mu.Lock()
			c.DecomposedFrom = &p.ID
			f.runs.mu.Unlock()
			payload := r1OwnHold("lineage:" + p.ID.String())
			payload.Reason = "parked until parent run " + p.ID.String() + " lands"
			untilMergedWstSeed(f.aud, c.ID, CategoryRunDispatchHoldSet, 5, payload)
			raw, m := f.body(wstIdentity(wstAcctA))
			h := untilMergedWstRunHold(t, m, c.ID)
			// The watch status envelopes the reason as untrusted text.
			if got, _ := h["reason"].(string); !strings.Contains(got, "\n| "+d115Want(payload.Reason, p.ID, tc.hidden)+"\n") {
				t.Fatalf("watch dispatch_hold reason = %q; want the enveloped %q", got, d115Want(payload.Reason, p.ID, tc.hidden))
			}
			if tc.hidden && strings.Contains(strings.ToLower(raw), p.ID.String()) {
				t.Fatalf("watch body names the hidden root %s", p.ID)
			}
		})
		t.Run("campaign status/"+tc.name, func(t *testing.T) {
			caller := gateViewReadIdentity()
			caller.AccountID = cadrAcctA
			f := newAwaitingFixture(t)
			acct := cadrAcctB
			if !tc.hidden {
				acct = cadrAcctA
			}
			root := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, nil, nil)
			root.AccountID = acct
			h := seedPARun(f.rr.pendingAmendRunRepo, cadrVisible, nil, nil)
			h.AccountID = cadrAcctA
			h.AutoDispatch, h.RunnerKind = true, run.RunnerKindLocal
			f.rr.seedStage(h.ID, 1, run.StageStatePending)
			payload := r1OwnHold("lineage:" + root.ID.String())
			payload.Reason = "parked until parent run " + root.ID.String() + " lands"
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			f.au.mu.Lock()
			f.au.rows[h.ID] = append(f.au.rows[h.ID], &audit.Entry{Sequence: 9, Category: CategoryRunDispatchHoldSet,
				Timestamp: time.Unix(1_700_000_100, 0).UTC(), Payload: body})
			f.au.mu.Unlock()
			c := f.s.cfg.CampaignRepo.(*holdCampaignRepo).seedCampaignWithItems(cadrVisible, "issue:70", []*campaign.Item{
				{IssueRef: "issue:71", State: campaign.ItemStateRunning, RunID: idp(h.ID), Position: 0},
			})
			w := callCampaignStatusAs(f.s, c.ID, caller)
			hold, _ := cadrRawAwaiting(t, w)["issue:71"]["dispatch_hold"].(map[string]any)
			if want := d115Want(payload.Reason, root.ID, tc.hidden); hold == nil || hold["reason"] != want {
				t.Fatalf("campaign status dispatch_hold = %v; want reason %q (%s)", hold, want, w.Body.String())
			}
			if tc.hidden {
				assertNoRunID(t, w.Body.String(), root.ID)
			}
		})
	}
}

// d115DecideIdentity is redactTokenA holding write:stages (the decide verb's
// scope).
func d115DecideIdentity() Identity {
	id := redactTokenA()
	id.Scopes = append(id.Scopes, "write:stages")
	return id
}

// TestRunLineageRedaction_AmendmentDecisionEcho (D115 H2): a pending
// amendment on C whose stored reason names P, denied with a decision reason
// naming P. The 200 decision echo projects reason and decision_reason like
// GET scope-amendments does (projectAmendmentText): a hidden P reads as the
// token with the text kept, a visible P verbatim. Removing the projection at
// the decide 200 leaves P in the body on the hidden arm (RED).
func TestRunLineageRedaction_AmendmentDecisionEcho(t *testing.T) {
	for _, tc := range d115Cases() {
		t.Run(tc.name, func(t *testing.T) {
			ar := newFakeScopeAmendmentRepo()
			f := newRedactFixture(t, tc.parentAcct, redactRepo, func(c *Config) { c.ScopeAmendmentRepo = ar })
			reason := "needs a/b.go; inherited from parent run " + f.parent.ID.String()
			a, err := ar.Create(context.Background(), scopeamendment.CreateParams{
				RunID: f.child.ID, StageID: f.stage.ID, Reason: reason,
				Paths: []scopeamendment.PathEntry{{Path: "a/b.go", Operation: "modify"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			decision := "denied; parent run " + f.parent.ID.String() + " owns a/b.go"
			reqBody, err := json.Marshal(map[string]string{"decision": "deny", "reason": decision})
			if err != nil {
				t.Fatal(err)
			}
			w := postDecision(t, f.s, f.child.ID, a.ID, string(reqBody), redactCtx(d115DecideIdentity(), nil))
			if w.Code != http.StatusOK {
				t.Fatalf("decide = %d %s", w.Code, w.Body.String())
			}
			var resp struct {
				Status         string  `json:"status"`
				Reason         string  `json:"reason"`
				DecisionReason *string `json:"decision_reason"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Status != string(scopeamendment.StatusDenied) {
				t.Fatalf("status = %q; want denied (the decision result stands): %s", resp.Status, w.Body.String())
			}
			if want := d115Want(reason, f.parent.ID, tc.hidden); resp.Reason != want {
				t.Fatalf("reason = %q; want %q", resp.Reason, want)
			}
			if want := d115Want(decision, f.parent.ID, tc.hidden); resp.DecisionReason == nil || *resp.DecisionReason != want {
				t.Fatalf("decision_reason = %v; want %q", resp.DecisionReason, want)
			}
			if tc.hidden {
				assertNoRunID(t, w.Body.String(), f.parent.ID)
			}
		})
	}
}

// TestRunLineageRedaction_AmendmentLapsedDetails (D115 H2): a lapsed
// amendment whose decision_reason names P answers 409 amendment_lapsed with
// details.decision_reason projected (projectAmendmentText). Removing the
// projection from lapsedDecisionReason leaves P in the details on the hidden
// arm (RED).
func TestRunLineageRedaction_AmendmentLapsedDetails(t *testing.T) {
	for _, tc := range d115Cases() {
		t.Run(tc.name, func(t *testing.T) {
			ar := newFakeScopeAmendmentRepo()
			f := newRedactFixture(t, tc.parentAcct, redactRepo, func(c *Config) { c.ScopeAmendmentRepo = ar })
			a, err := ar.Create(context.Background(), scopeamendment.CreateParams{
				RunID: f.child.ID, StageID: f.stage.ID, Reason: "needs a/b.go",
				Paths: []scopeamendment.PathEntry{{Path: "a/b.go", Operation: "modify"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			lapsed := "lapsed undecided: superseded by parent run " + f.parent.ID.String()
			ar.mu.Lock()
			ar.rows[a.ID].Status = scopeamendment.StatusLapsed
			ar.rows[a.ID].DecisionReason = &lapsed
			ar.mu.Unlock()
			w := postDecision(t, f.s, f.child.ID, a.ID, `{"decision":"deny","reason":"late"}`, redactCtx(d115DecideIdentity(), nil))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "amendment_lapsed") {
				t.Fatalf("decide = %d %s; want 409 amendment_lapsed", w.Code, w.Body.String())
			}
			var body struct {
				Error struct {
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if want := d115Want(lapsed, f.parent.ID, tc.hidden); body.Error.Details["decision_reason"] != want {
				t.Fatalf("details.decision_reason = %v; want %q", body.Error.Details["decision_reason"], want)
			}
			if tc.hidden {
				assertNoRunID(t, w.Body.String(), f.parent.ID)
			}
		})
	}
}
