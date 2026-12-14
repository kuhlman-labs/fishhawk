package server

// Slice 1 of #6201: run lineage ids are projected out of audit payloads at
// READ time on the non-chain run feed and the global feed. Every fixture is
// seeded BY CONSTRUCTION: run rows carry AccountID / links directly on the
// fake, and audit rows are appended straight to the fake chain (never through
// a verb). Hidden arms assert the hidden run's uuid is absent from the RAW
// body in either case, so a mutation that returns a stored payload leaks it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// lineageAuditRepo is an auditFake whose ListAll honours ListAllParams.RunID
// and whose ChainsByParent serves the run's own chain (the chain=true read).
type lineageAuditRepo struct{ *auditFake }

func (a *lineageAuditRepo) ListAll(ctx context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	all, err := a.auditFake.ListAll(ctx, p)
	if err != nil || p.RunID == nil {
		return all, err
	}
	var out []*audit.Entry
	for _, e := range all {
		if e.RunID != nil && *e.RunID == *p.RunID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (a *lineageAuditRepo) ChainsByParent(ctx context.Context, runID uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return a.ListForRun(ctx, runID)
}

// auditLineageFixture: parent P (account B unless visible) and its RECOVERED
// child C (account A, ParentRunID = P). C's chain carries the rows of every
// shape that names P.
type auditLineageFixture struct {
	s       *Server
	rr      *orchestratorRepo
	runs    *lineageCountingRunRepo
	aud     *lineageAuditRepo
	parent  *run.Run
	child   *run.Run
	payload map[string]json.RawMessage // category → stored bytes on C's chain
}

func newAuditLineageFixture(t *testing.T, parentAcct string) *auditLineageFixture {
	t.Helper()
	rr := newOrchestratorRepo()
	f := &auditLineageFixture{
		rr:      rr,
		runs:    &lineageCountingRunRepo{orchestratorRepo: rr, calls: map[uuid.UUID]int{}},
		aud:     &lineageAuditRepo{auditFake: &auditFake{stampSequence: true}},
		payload: map[string]json.RawMessage{},
	}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.runs, AuditRepo: f.aud})
	f.parent = rr.seedRun()
	f.child = rr.seedRun()
	rr.mu.Lock()
	p := f.parent.ID
	f.parent.AccountID, f.parent.Repo = parentAcct, redactRepo
	f.child.AccountID, f.child.Repo = redactAcctA, redactRepo
	f.child.ParentRunID = &p
	rr.mu.Unlock()
	ps := p.String()
	f.seed(t, f.child.ID, "plan_reused_from", map[string]any{"parent_run_id": ps, "plan_artifact_id": "art-1", "note": "kept"})
	f.seed(t, f.child.ID, "ci_failure_retry_dispatched", map[string]any{"parent_run_id": ps, "attempt": 2})
	f.seed(t, f.child.ID, "run_cancelled", map[string]any{"cascade": map[string]any{"parent_run_id": ps}, "reason": "parent cancelled"})
	f.seed(t, f.child.ID, "stage_fixup_triggered", map[string]any{"reason": "recovered from " + strings.ToUpper(ps) + " after a failure"})
	return f
}

// seed appends one row for runID BY CONSTRUCTION and records its bytes.
func (f *auditLineageFixture) seed(t *testing.T, runID uuid.UUID, category string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	f.seedRaw(t, runID, category, raw)
}

func (f *auditLineageFixture) seedRaw(t *testing.T, runID uuid.UUID, category string, raw []byte) {
	t.Helper()
	if _, err := f.aud.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: raw,
	}); err != nil {
		t.Fatal(err)
	}
	f.payload[category] = raw
}

// auditRead drives handler at target with identity id and returns the status
// and raw body.
func auditRead(t *testing.T, h http.HandlerFunc, target string, pathRunID *uuid.UUID, id Identity) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if pathRunID != nil {
		req.SetPathValue("run_id", pathRunID.String())
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	h(w, req)
	return w.Code, w.Body.String()
}

// auditPayloads decodes the items' payloads keyed by category.
func auditPayloads(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var resp struct {
		Items []struct {
			Category string          `json:"category"`
			Payload  json.RawMessage `json:"payload"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	out := map[string]json.RawMessage{}
	for _, it := range resp.Items {
		out[it.Category] = it.Payload
	}
	return out
}

func asObj(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("payload %s: %v", raw, err)
	}
	return m
}

// assertHiddenChildFeed: 200, P absent in either case, the plan_reused_from
// marker set with its other keys intact, and every shape projected.
func assertHiddenChildFeed(t *testing.T, f *auditLineageFixture, code int, body string) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("read = %d %s", code, body)
	}
	assertNoRunID(t, body, f.parent.ID)
	got := auditPayloads(t, body)
	pr := asObj(t, got["plan_reused_from"])
	if pr["parent_run_id_redacted"] != true || pr["plan_artifact_id"] != "art-1" || pr["note"] != "kept" {
		t.Fatalf("plan_reused_from = %v; want parent_run_id_redacted with every other key intact", pr)
	}
	if _, ok := pr["parent_run_id"]; ok {
		t.Fatalf("plan_reused_from still carries parent_run_id: %v", pr)
	}
	ci := asObj(t, got["ci_failure_retry_dispatched"])
	if ci["parent_run_id_redacted"] != true || ci["attempt"] != float64(2) {
		t.Fatalf("ci_failure_retry_dispatched = %v", ci)
	}
	fx := asObj(t, got["stage_fixup_triggered"])
	if fx["reason"] != "recovered from "+redactedRunToken+" after a failure" {
		t.Fatalf("prose reason = %v; want the embedded uuid replaced by the token", fx["reason"])
	}
}

// TestRunLineageAuditRedaction_RunAuditHiddenAncestor (h, j): the recovered
// child's chain names its account-B parent under parent_run_id (plan_reused_
// from, ci retry), nested (the cancel cascade) and in upper-case prose.
// Deleting the projectAuditLineage call in handleListRunAudit serializes the
// stored bytes, so P's uuid lands in the body (RED); exact-match-only
// redaction keeps the prose uuid (RED on the reason assertion).
func TestRunLineageAuditRedaction_RunAuditHiddenAncestor(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctB)
	code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
	assertHiddenChildFeed(t, f, code, body)
}

// TestRunLineageAuditRedaction_GlobalFeedHiddenAncestor (i, C3 bound): the
// same rows through GET /v0/audit, run_id-filtered (the MCP recent_audit
// read) and unfiltered. Deleting the call in handleListGlobalAudit leaks P
// (RED). Four rows naming P cost exactly ONE GetRun of P and one of C per
// response (the viewer memo); a load that bypasses the memo goes RED on the
// count.
func TestRunLineageAuditRedaction_GlobalFeedHiddenAncestor(t *testing.T) {
	for _, target := range []string{"run_id", "unfiltered"} {
		t.Run(target, func(t *testing.T) {
			f := newAuditLineageFixture(t, redactAcctB)
			url := "/v0/audit"
			if target == "run_id" {
				url += "?run_id=" + f.child.ID.String()
			}
			code, body := auditRead(t, f.s.handleListGlobalAudit, url, nil, redactTokenA())
			assertHiddenChildFeed(t, f, code, body)
			if n := f.runs.count(f.parent.ID); n != 1 {
				t.Errorf("GetRun(parent) = %d per response; want exactly 1 (memoized)", n)
			}
			if n := f.runs.count(f.child.ID); n != 1 {
				t.Errorf("GetRun(child) = %d per response; want exactly 1 (memoized)", n)
			}
		})
	}
}

// TestRunLineageAuditRedaction_VisibleAncestorUnchanged (k): a parent in the
// caller's account is admitted, so every payload comes back byte-identical to
// the stored bytes on both feeds. Mutating the projection to redact every
// lineage id goes RED here.
func TestRunLineageAuditRedaction_VisibleAncestorUnchanged(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	for name, read := range map[string]func() (int, string){
		"run feed": func() (int, string) {
			return auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		},
		"global feed": func() (int, string) {
			return auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?run_id="+f.child.ID.String(), nil, redactTokenA())
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			got := auditPayloads(t, body)
			for cat, want := range f.payload {
				if string(got[cat]) != string(want) {
					t.Errorf("%s payload = %s; want the stored bytes %s", cat, got[cat], want)
				}
			}
		})
	}
}

// TestRunLineageAuditRedaction_ChainReadComplete (l): chain=true with a
// read:audit operator returns the stored payloads complete (P included);
// applying the projection to the chain read goes RED.
func TestRunLineageAuditRedaction_ChainReadComplete(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctB)
	op := Identity{Subject: "github:ops", TokenID: "tok-audit", AccountID: redactAcctA, Scopes: []string{"read:audit", "read:runs"}}
	code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit?chain=true", &f.child.ID, op)
	if code != http.StatusOK {
		t.Fatalf("chain read = %d %s", code, body)
	}
	got := auditPayloads(t, body)
	if string(got["plan_reused_from"]) != string(f.payload["plan_reused_from"]) {
		t.Fatalf("chain=true plan_reused_from = %s; want the stored bytes %s", got["plan_reused_from"], f.payload["plan_reused_from"])
	}
}

// TestRunLineageAuditRedaction_FailClosed (C2): each error path replaces the
// payload with the fixed envelope and never returns the original.
//   - run-load error: GetRun of the ENTRY's run C fails, on both feeds.
//     Restoring the fail-open (return the original payload on a run-load
//     error) serializes P's uuid (RED naming P).
//   - undecodable payload: a stored row naming P that is not valid JSON.
//     Returning the original bytes makes the response encode fail, so the
//     body is not the envelope (RED).
//   - re-marshal error: the injected marshal fails; returning the original
//     payload leaks P (RED).
func TestRunLineageAuditRedaction_FailClosed(t *testing.T) {
	assertEnveloped := func(t *testing.T, f *auditLineageFixture, code int, body string, cats ...string) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("read = %d %s", code, body)
		}
		assertNoRunID(t, body, f.parent.ID)
		got := auditPayloads(t, body)
		for _, cat := range cats {
			if string(got[cat]) != string(auditLineageEnvelope) {
				t.Errorf("%s payload = %s; want the envelope %s", cat, got[cat], auditLineageEnvelope)
			}
		}
	}
	for _, feed := range []string{"run feed", "global feed"} {
		t.Run("run-load error/"+feed, func(t *testing.T) {
			f := newAuditLineageFixture(t, redactAcctA) // P visible: only the load error can redact
			f.runs.failID = f.child.ID
			var code int
			var body string
			if feed == "run feed" {
				code, body = auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
			} else {
				code, body = auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?run_id="+f.child.ID.String(), nil, redactTokenA())
			}
			assertEnveloped(t, f, code, body, "plan_reused_from", "ci_failure_retry_dispatched", "run_cancelled", "stage_fixup_triggered")
		})
	}
	t.Run("undecodable payload", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctA)
		f.seedRaw(t, f.child.ID, "plan_decomposed", []byte(`{"parent_run_id":"`+f.parent.ID.String()+`"`))
		code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		if code != http.StatusOK {
			t.Fatalf("read = %d %s", code, body)
		}
		if got := auditPayloads(t, body)["plan_decomposed"]; string(got) != string(auditLineageEnvelope) {
			t.Fatalf("undecodable payload = %s; want the envelope", got)
		}
	})
	t.Run("re-marshal error", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctB)
		orig := auditLineageMarshal
		auditLineageMarshal = func(any) ([]byte, error) { return nil, errors.New("injected marshal failure") }
		t.Cleanup(func() { auditLineageMarshal = orig })
		code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		assertEnveloped(t, f, code, body, "plan_reused_from", "stage_fixup_triggered")
	})
	// cda8cc09: an unloadable entry run envelopes EVERY payload of the
	// entry, one naming no uuid and one naming only its own run included,
	// on both feeds. Restoring the skip-when-no-foreign-uuid shortcut
	// returns the stored bytes (RED).
	for _, feed := range []string{"run feed", "global feed"} {
		t.Run("own-id-only and uuid-free payloads/"+feed, func(t *testing.T) {
			f := newAuditLineageFixture(t, redactAcctA)
			f.runs.failID = f.child.ID
			f.seed(t, f.child.ID, "run_started", map[string]any{"run_id": f.child.ID.String()})
			f.seed(t, f.child.ID, "cost_recorded", map[string]any{"usd": "0.10"})
			var code int
			var body string
			if feed == "run feed" {
				code, body = auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
			} else {
				code, body = auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?run_id="+f.child.ID.String(), nil, redactTokenA())
			}
			assertEnveloped(t, f, code, body, "run_started", "cost_recorded")
		})
	}
}

// TestRunLineageAuditRedaction_AncestorWalkFailsClosed (D108 R2): the
// ancestor walk envelopes the entry when it cannot finish.
//   - hop>=1 load error: root R (account B, hidden) <- M (account A, its
//     GetRun fails) <- C. C's row names R as an exact value under a
//     NON-lineage key, which only the walk's hidden set catches. Restoring
//     "skip the failed ancestor" never reaches R and serializes it (RED).
//   - hop cap: C sits under auditLineageMaxHops+1 visible ancestors. Deleting
//     the cap check walks to the top and returns the stored bytes (RED).
func TestRunLineageAuditRedaction_AncestorWalkFailsClosed(t *testing.T) {
	t.Run("hop>=1 ancestor load error", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctA)
		root := f.rr.seedRun()
		f.rr.mu.Lock()
		root.AccountID, root.Repo = redactAcctB, redactRepo
		rid := root.ID
		f.parent.DecomposedFrom = &rid
		f.rr.mu.Unlock()
		f.runs.failID = f.parent.ID
		f.seed(t, f.child.ID, "lineage_hold_probe", map[string]any{"held_runs": []string{root.ID.String()}})
		for _, feed := range []string{"run feed", "global feed"} {
			t.Run(feed, func(t *testing.T) {
				var code int
				var body string
				if feed == "run feed" {
					code, body = auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
				} else {
					code, body = auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?run_id="+f.child.ID.String(), nil, redactTokenA())
				}
				if code != http.StatusOK {
					t.Fatalf("read = %d %s", code, body)
				}
				assertNoRunID(t, body, root.ID)
				if got := auditPayloads(t, body)["lineage_hold_probe"]; string(got) != string(auditLineageEnvelope) {
					t.Fatalf("hop>=1 load error payload = %s; want the envelope", got)
				}
			})
		}
	})
	t.Run("hop cap", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctA)
		f.rr.mu.Lock()
		cur := f.parent
		for i := 0; i < auditLineageMaxHops+1; i++ {
			up := &run.Run{ID: uuid.New(), AccountID: redactAcctA, Repo: redactRepo, State: run.StateRunning}
			f.rr.runs[up.ID] = up
			uid := up.ID
			cur.DecomposedFrom = &uid
			cur = up
		}
		f.rr.mu.Unlock()
		f.seed(t, f.child.ID, "cost_recorded", map[string]any{"usd": "0.10"})
		code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		if code != http.StatusOK {
			t.Fatalf("read = %d %s", code, body)
		}
		if got := auditPayloads(t, body)["cost_recorded"]; string(got) != string(auditLineageEnvelope) {
			t.Fatalf("frontier left at the hop cap: payload = %s; want the envelope", got)
		}
	})
}

// TestRunLineageAuditRedaction_DeletedParentOwnPage (D108 R2, 3b0befc3): the
// deleted parent's uuid in C's stage_fixup_triggered prose redacts when that
// row is read ALONE (a category filter, and a one-row page), so no other
// row's lineage key supplies the id. The old page-wide set keeps the prose
// uuid on a page without plan_reused_from (RED).
func TestRunLineageAuditRedaction_DeletedParentOwnPage(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	f.rr.mu.Lock()
	f.child.ParentRunID = nil
	delete(f.rr.runs, f.parent.ID)
	f.rr.mu.Unlock()
	for name, read := range map[string]func() (int, string){
		"run feed category filter": func() (int, string) {
			return auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit?category=stage_fixup_triggered", &f.child.ID, redactTokenA())
		},
		"global feed category filter": func() (int, string) {
			return auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?run_id="+f.child.ID.String()+"&category=stage_fixup_triggered", nil, redactTokenA())
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			got := auditPayloads(t, body)
			if _, ok := got["plan_reused_from"]; ok {
				t.Fatalf("filter returned plan_reused_from; the arm needs the prose row alone: %s", body)
			}
			assertNoRunID(t, body, f.parent.ID)
			if fx := asObj(t, got["stage_fixup_triggered"]); fx["reason"] != "recovered from "+redactedRunToken+" after a failure" {
				t.Fatalf("prose reason on its own page = %v", fx["reason"])
			}
		})
	}
}

// TestRunLineageAuditRedaction_OwnLineageValueFollowsVisibility (655dd2cf):
// on the global feed an ACCOUNT-LESS bearer receives a tenanted root's entry,
// but cannot GET that root directly, so the root's own lineage delay_key is
// redacted. Restoring the self exemption for lineage keys keeps it (RED). An
// account-A caller who can GET the root keeps the stored bytes.
func TestRunLineageAuditRedaction_OwnLineageValueFollowsVisibility(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	root := f.child
	f.seed(t, root.ID, "lineage_hold_probe", map[string]any{"setter": map[string]any{"delay_key": "lineage:" + root.ID.String()}})
	accountless := Identity{Subject: "github:ops", TokenID: "tok-accountless", Scopes: []string{"read:runs", "read:audit"}}
	_, body := auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?category=lineage_hold_probe", nil, accountless)
	got := auditPayloads(t, body)["lineage_hold_probe"]
	if got == nil {
		t.Fatalf("account-less bearer did not receive the tenanted entry: %s", body)
	}
	if strings.Contains(strings.ToLower(string(got)), root.ID.String()) {
		t.Fatalf("account-less bearer read the root's own lineage delay_key: %s", got)
	}
	_, body = auditRead(t, f.s.handleListGlobalAudit, "/v0/audit?category=lineage_hold_probe", nil, redactTokenA())
	if got := auditPayloads(t, body)["lineage_hold_probe"]; string(got) != string(f.payload["lineage_hold_probe"]) {
		t.Fatalf("visible root's own delay_key = %s; want the stored bytes", got)
	}
}

// TestRunLineageAuditRedaction_CampaignDelayKeyVerbatim (D108 R1): a
// campaign-keyed hold row ("campaign:<campaign id>" with campaign_id beside
// it) is byte-identical on both feeds and the campaign id is never looked up
// as a run. Dropping the lineage: prefix check rewrites delay_key to
// campaign:[redacted run] and campaign_id to campaign_id_redacted (RED).
func TestRunLineageAuditRedaction_CampaignDelayKeyVerbatim(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctB)
	cid := uuid.New()
	f.seed(t, f.child.ID, "lineage_hold_probe", map[string]any{"campaign_id": cid.String(),
		"setter": map[string]any{"delay_key": "campaign:" + cid.String(), "campaign_id": cid.String()}})
	for name, read := range map[string]func() (int, string){
		"run feed": func() (int, string) {
			return auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		},
		"global feed": func() (int, string) {
			return auditRead(t, f.s.handleListGlobalAudit, "/v0/audit", nil, redactTokenA())
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, body := read()
			if got := auditPayloads(t, body)["lineage_hold_probe"]; string(got) != string(f.payload["lineage_hold_probe"]) {
				t.Fatalf("campaign hold row = %s; want the stored bytes %s", got, f.payload["lineage_hold_probe"])
			}
		})
	}
	if n := f.runs.count(cid); n != 0 {
		t.Fatalf("GetRun(campaign id) = %d; a campaign id is never looked up as a run", n)
	}
}

// TestRunLineageAuditRedaction_ValueBasedKeys (C3): the hidden set is judged
// per VALUE, not from the row's current links.
//   - deleted parent: C's ParentRunID went NULL (ON DELETE SET NULL) and P is
//     gone; C's provenance row still names P under parent_run_id. Limiting
//     the hidden set to C's current links keeps P (RED).
//   - three generations: root R (account B, hidden) ← P (account A, visible)
//     ← C. P's own payload names R under decomposed_from (exact), under
//     delay_key ("lineage:<R>", upper case) and in prose; a direct-links-of-C
//     rule never sees R (RED).
func TestRunLineageAuditRedaction_ValueBasedKeys(t *testing.T) {
	t.Run("deleted parent", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctA)
		f.rr.mu.Lock()
		f.child.ParentRunID = nil
		delete(f.rr.runs, f.parent.ID)
		f.rr.mu.Unlock()
		code, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		if code != http.StatusOK {
			t.Fatalf("read = %d %s", code, body)
		}
		assertNoRunID(t, body, f.parent.ID)
		pr := asObj(t, auditPayloads(t, body)["plan_reused_from"])
		if pr["parent_run_id_redacted"] != true {
			t.Fatalf("deleted parent not redacted: %v", pr)
		}
	})
	t.Run("three generations", func(t *testing.T) {
		f := newAuditLineageFixture(t, redactAcctA)
		root := f.rr.seedRun()
		f.rr.mu.Lock()
		root.AccountID, root.Repo = redactAcctB, redactRepo
		rid := root.ID
		f.parent.DecomposedFrom = &rid
		f.rr.mu.Unlock()
		rs := root.ID.String()
		f.seed(t, f.parent.ID, "plan_decomposed", map[string]any{
			"decomposed_from": rs,
			"hold":            map[string]any{"delay_key": "lineage:" + strings.ToUpper(rs)},
			"summary":         "fan-out under " + rs,
			"child_count":     3,
		})
		for name, read := range map[string]func() (int, string){
			"run feed": func() (int, string) {
				return auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.parent.ID.String()+"/audit", &f.parent.ID, redactTokenA())
			},
			"global feed": func() (int, string) {
				return auditRead(t, f.s.handleListGlobalAudit, "/v0/audit", nil, redactTokenA())
			},
		} {
			t.Run(name, func(t *testing.T) {
				code, body := read()
				if code != http.StatusOK {
					t.Fatalf("read = %d %s", code, body)
				}
				assertNoRunID(t, body, root.ID)
				pd := asObj(t, auditPayloads(t, body)["plan_decomposed"])
				if pd["decomposed_from_redacted"] != true || pd["child_count"] != float64(3) {
					t.Fatalf("plan_decomposed = %v", pd)
				}
				if hold, _ := pd["hold"].(map[string]any); hold["delay_key"] != "lineage:"+redactedRunToken {
					t.Fatalf("delay_key = %v; want lineage:%s", pd["hold"], redactedRunToken)
				}
			})
		}
		// The visible middle generation is NOT redacted on the child's
		// rows: C's plan_reused_from names P, whom the caller admits.
		_, body := auditRead(t, f.s.handleListRunAudit, "/v0/runs/"+f.child.ID.String()+"/audit", &f.child.ID, redactTokenA())
		if pr := asObj(t, auditPayloads(t, body)["plan_reused_from"]); pr["parent_run_id"] != f.parent.ID.String() {
			t.Fatalf("visible middle generation redacted: %v", pr)
		}
	})
}

// TestOpenAPI_RunLineageRedactionDocumented (m): both Run booleans exist, the
// two id descriptions, override_run_id and both audit routes name the
// redaction, and the site api.md hand paragraph OUTSIDE the generated
// markers names both flags and the audit marker. Removing any one goes RED.
func TestOpenAPI_RunLineageRedactionDocumented(t *testing.T) {
	doc := untilMergedLoadOpenAPI(t)
	runSchema, ok := doc.Components.Schemas["Run"]
	if !ok {
		t.Fatal("Run schema missing")
	}
	for _, k := range []string{"parent_run_id_redacted", "decomposed_from_redacted"} {
		if p, ok := runSchema.Properties[k]; !ok || p.Type != "boolean" {
			t.Errorf("Run.%s is not a documented boolean", k)
		}
	}
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var descs struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Description string `yaml:"description"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &descs); err != nil {
		t.Fatal(err)
	}
	runProps := descs.Components.Schemas["Run"].Properties
	for _, k := range []string{"parent_run_id", "decomposed_from"} {
		if d := untilMergedFlatten(runProps[k].Description); !strings.Contains(d, k+"_redacted: true") {
			t.Errorf("Run.%s description does not name %s_redacted", k, k)
		}
	}
	var overrideDocumented bool
	for _, s := range descs.Components.Schemas {
		if d, ok := s.Properties["override_run_id"]; ok && strings.Contains(untilMergedFlatten(d.Description), "#6201") {
			overrideDocumented = true
		}
	}
	if !overrideDocumented {
		t.Error("override_run_id description does not name the lineage blanking (#6201)")
	}
	for _, path := range []string{"/v0/runs/{run_id}/audit", "/v0/audit"} {
		node, ok := doc.Paths[path]["get"]
		if !ok {
			t.Fatalf("%s get missing", path)
		}
		var op untilMergedOpenAPIOp
		if err := node.Decode(&op); err != nil {
			t.Fatal(err)
		}
		d := untilMergedFlatten(op.Description)
		for _, want := range []string{"Run lineage projection (#6201)", "<key>_redacted: true", "lineage_unverifiable"} {
			if !strings.Contains(d, want) {
				t.Errorf("%s description does not name %q", path, want)
			}
		}
	}
	site, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "site", "src", "content", "docs", "reference", "api.md"))
	if err != nil {
		t.Fatal(err)
	}
	hand, _, _ := strings.Cut(string(site), "<!-- BEGIN GENERATED api -->")
	for _, want := range []string{"parent_run_id_redacted", "decomposed_from_redacted", "<key>_redacted: true"} {
		if !strings.Contains(hand, want) {
			t.Errorf("site api.md hand-written section does not name %q", want)
		}
	}
}

// auditFeedReads returns the run-feed and global-feed reads of runID's chain
// filtered to category ("" for no filter).
func auditFeedReads(t *testing.T, s *Server, runID uuid.UUID, category string) map[string]func() (int, string) {
	t.Helper()
	q := ""
	if category != "" {
		q = "allow_unknown=true&category=" + category
	}
	return map[string]func() (int, string){
		"run feed": func() (int, string) {
			target := "/v0/runs/" + runID.String() + "/audit"
			if q != "" {
				target += "?" + q
			}
			return auditRead(t, s.handleListRunAudit, target, &runID, redactTokenA())
		},
		"global feed": func() (int, string) {
			target := "/v0/audit?run_id=" + runID.String()
			if q != "" {
				target += "&" + q
			}
			return auditRead(t, s.handleListGlobalAudit, target, nil, redactTokenA())
		},
	}
}

// Only the final inspection ref in the failure reason echoes the row IDs
// (#5596). The same stage in ordinary prose still follows the lineage rule.
func TestRunLineageAuditRedaction_InspectionRef(t *testing.T) {
	const failed = "pull_request_failed"
	f := newAuditLineageFixture(t, redactAcctB)
	stage, other := uuid.New(), uuid.NewString()
	runID := f.child.ID.String()
	lead := "; inspection-only verify head " + strings.Repeat("a", 40) + " pinned at refs/fishhawk/checkpoints/"
	suffix := lead + runID + "/" + stage.String() + "-verify"
	masked := lead + runID + "/" + redactedRunToken + "-verify"
	for _, tc := range []struct {
		name, category string
		stageID        *uuid.UUID
		reason, want   string
	}{
		{"intact", failed, &stage, suffix, suffix},
		{"other prose", failed, &stage, " " + stage.String() + " " + other + " " + f.parent.ID.String() + suffix,
			" " + redactedRunToken + " " + redactedRunToken + " " + redactedRunToken + suffix},
		{"wrong run", failed, &stage, lead + other + "/" + stage.String() + "-verify",
			lead + redactedRunToken + "/" + redactedRunToken + "-verify"},
		{"wrong stage", failed, &stage, lead + runID + "/" + other + "-verify", masked},
		{"missing stage", failed, nil, suffix, masked},
		{"wrong category", "stage_failed", &stage, suffix, masked},
		{"malformed SHA", failed, &stage, strings.Replace(suffix, "aaaa", "zzz0", 1), strings.Replace(masked, "aaaa", "zzz0", 1)},
		{"trailing text", failed, &stage, suffix + " extra", masked + " extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aud := &lineageAuditRepo{auditFake: &auditFake{stampSequence: true}}
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: f.runs, AuditRepo: aud})
			raw, err := json.Marshal(map[string]string{"reason": "verify failed" + tc.reason, "detail": "copy" + suffix})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := aud.AppendChained(t.Context(), audit.ChainAppendParams{
				RunID: f.child.ID, StageID: tc.stageID, Timestamp: time.Now().UTC(), Category: tc.category, Payload: raw,
			}); err != nil {
				t.Fatal(err)
			}
			for feed, read := range auditFeedReads(t, s, f.child.ID, "") {
				code, body := read()
				if code != http.StatusOK {
					t.Fatalf("%s: %d %s", feed, code, body)
				}
				rows := auditPayloads(t, body)
				got := asObj(t, rows[tc.category])
				if want := "verify failed" + tc.want; got["reason"] != want || got["detail"] != "copy"+masked {
					t.Errorf("%s: got %v, want reason %q and redacted detail", feed, got, want)
				}
				if len(got) != 2 || rows[CategoryVerifyResumeCheckpoint] != nil {
					t.Errorf("%s: unexpected checkpoint metadata: %s", feed, body)
				}
			}
			if _, verdict := s.newestPushCheckpoint(t.Context(), f.child.ID, stage); verdict != checkpointNone {
				t.Errorf("inspection ref yielded %q, want no checkpoint", verdict)
			}
		})
	}
}

// TestRunLineageAuditRedaction_DeletedParentBareUUIDReason (90c222df, D108
// F3): a reason that is ONLY the deleted parent's uuid, read ALONE by a
// category filter on both feeds, reads as the token. The old whole-uuid
// shortcut judged it by the entry's hidden set only, which no longer holds
// the parent once its link is nulled (RED naming the parent).
func TestRunLineageAuditRedaction_DeletedParentBareUUIDReason(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	f.seed(t, f.child.ID, "scope_amendment_requested", map[string]any{"reason": f.parent.ID.String()})
	f.rr.mu.Lock()
	f.child.ParentRunID = nil
	delete(f.rr.runs, f.parent.ID)
	f.rr.mu.Unlock()
	for name, read := range auditFeedReads(t, f.s, f.child.ID, "scope_amendment_requested") {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			assertNoRunID(t, body, f.parent.ID)
			if got := asObj(t, auditPayloads(t, body)["scope_amendment_requested"]); got["reason"] != redactedRunToken {
				t.Fatalf("bare-uuid reason = %v; want %q", got["reason"], redactedRunToken)
			}
		})
	}
}

// TestRunLineageAuditRedaction_MalformedUUIDFreePayload (daca3bff, D108 F4):
// after a SUCCESSFUL ancestor walk (P visible), a malformed payload holding
// no uuid gets the fixed envelope on both feeds. Returning the stored bytes
// before decoding leaves invalid JSON in the response (RED: the body is not
// the envelope).
func TestRunLineageAuditRedaction_MalformedUUIDFreePayload(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	f.seedRaw(t, f.child.ID, "malformed_row", []byte(`{"note": "no id here"`))
	for name, read := range auditFeedReads(t, f.s, f.child.ID, "malformed_row") {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			if !strings.Contains(body, `"items"`) {
				t.Fatalf("body is not a feed page (malformed payload escaped the envelope): %q", body)
			}
			if got := auditPayloads(t, body)["malformed_row"]; string(got) != string(auditLineageEnvelope) {
				t.Fatalf("malformed uuid-free payload = %s; want the envelope %s", got, auditLineageEnvelope)
			}
		})
	}
}

// TestRunLineageAuditRedaction_BudgetCrossEntry (51691c63, D108 F5): the
// response-wide text lookup budget is spent MID-PAGE. Run S's chain holds
// e1 (prose naming visible V1 and hidden H1), five rows of eight unknown
// uuids each (40 lookups), and e9 (prose naming visible V2 and hidden H2).
// The entry projected BEFORE the budget is spent keeps its visible id; the
// entry projected AFTER redacts it (budget-dependent retention); both hidden
// ids redact in either position (per-entry confidentiality). Making an
// exhausted budget reveal (lineageVisible) serializes the late hidden id
// (RED naming it); removing the budget keeps the late visible id (RED).
func TestRunLineageAuditRedaction_BudgetCrossEntry(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctA)
	mk := func(acct string) *run.Run {
		r := f.rr.seedRun()
		f.rr.mu.Lock()
		r.AccountID, r.Repo = acct, redactRepo
		f.rr.mu.Unlock()
		return r
	}
	s, v1, v2, h1, h2 := mk(redactAcctA), mk(redactAcctA), mk(redactAcctA), mk(redactAcctB), mk(redactAcctB)
	f.seed(t, s.ID, "e1", map[string]any{"reason": "see " + v1.ID.String() + " and " + h1.ID.String()})
	for i := 0; i < 5; i++ {
		var parts []string
		for j := 0; j < lineageTextMaxIDs; j++ {
			parts = append(parts, uuid.NewString())
		}
		f.seed(t, s.ID, fmt.Sprintf("f%d", i), map[string]any{"reason": "names " + strings.Join(parts, " ")})
	}
	f.seed(t, s.ID, "e9", map[string]any{"reason": "see " + v2.ID.String() + " and " + h2.ID.String()})
	for name, read := range auditFeedReads(t, f.s, s.ID, "") {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			assertNoRunID(t, body, h1.ID)
			assertNoRunID(t, body, h2.ID)
			var resp struct {
				Items []struct {
					Category string `json:"category"`
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatal(err)
			}
			pos := map[string]int{}
			for i, it := range resp.Items {
				pos[it.Category] = i
			}
			first, late := "e1", "e9"
			early, lateVis := v1.ID, v2.ID
			if pos["e9"] < pos["e1"] {
				first, late, early, lateVis = "e9", "e1", v2.ID, v1.ID
			}
			got := auditPayloads(t, body)
			if r := asObj(t, got[first])["reason"]; r != "see "+early.String()+" and "+redactedRunToken {
				t.Fatalf("%s (before the budget is spent) reason = %v; want the visible id kept, the hidden one redacted", first, r)
			}
			if r := asObj(t, got[late])["reason"]; r != "see "+redactedRunToken+" and "+redactedRunToken {
				t.Fatalf("%s (after the budget is spent) reason = %v; want every foreign id redacted", late, r)
			}
			assertNoRunID(t, body, lateVis)
		})
	}
}

// TestRunLineageAuditRedaction_IdentifierKeysKeepHiddenSetRule (D108 F3
// scope): only a FREE-TEXT key value-checks a bare uuid. On both feeds, a
// concern id under duplicate_of and a non-ancestor run id under a nested
// run_id (a watch-clearance code_overlaps peer) stay verbatim, a hidden
// ancestor under stage_id is still redacted, and the same non-run uuid under
// reason reads as the token. Value-checking every key but a non-run *_id
// rewrites duplicate_of and run_id to the token (RED).
func TestRunLineageAuditRedaction_IdentifierKeysKeepHiddenSetRule(t *testing.T) {
	f := newAuditLineageFixture(t, redactAcctB)
	concernID, peerID := uuid.New(), uuid.New()
	f.seed(t, f.child.ID, "identifier_fields", map[string]any{
		"duplicate_of":  concernID.String(),
		"code_overlaps": []any{map[string]any{"run_id": peerID.String(), "path_count": 2}},
		"stage_id":      f.parent.ID.String(),
		"reason":        concernID.String(),
	})
	for name, read := range auditFeedReads(t, f.s, f.child.ID, "identifier_fields") {
		t.Run(name, func(t *testing.T) {
			code, body := read()
			if code != http.StatusOK {
				t.Fatalf("read = %d %s", code, body)
			}
			assertNoRunID(t, body, f.parent.ID)
			got := asObj(t, auditPayloads(t, body)["identifier_fields"])
			if got["duplicate_of"] != concernID.String() {
				t.Fatalf("duplicate_of = %v; want the concern id %s verbatim", got["duplicate_of"], concernID)
			}
			overlaps, _ := got["code_overlaps"].([]any)
			if len(overlaps) != 1 {
				t.Fatalf("code_overlaps = %v", got["code_overlaps"])
			}
			if o, _ := overlaps[0].(map[string]any); o["run_id"] != peerID.String() {
				t.Fatalf("code_overlaps[0].run_id = %v; want %s verbatim", o["run_id"], peerID)
			}
			if got["stage_id_redacted"] != true {
				t.Fatalf("hidden ancestor under stage_id not redacted: %v", got)
			}
			if got["reason"] != redactedRunToken {
				t.Fatalf("bare-uuid reason = %v; want %q", got["reason"], redactedRunToken)
			}
		})
	}
}

// TestAuditFreeTextKey pins the free-text key matcher.
func TestAuditFreeTextKey(t *testing.T) {
	for k, want := range map[string]bool{
		"": true, "reason": true, "Reason": true, "decision_reason": true, "reasons": true,
		"details": true, "error": true, "operator_note": true, "summary": true,
		"run_id": false, "stage_id": false, "duplicate_of": false, "concern_ids": false,
		"id": false, "excluded_targets": false, "treason": false,
	} {
		if got := auditFreeTextKey(k); got != want {
			t.Errorf("auditFreeTextKey(%q) = %v; want %v", k, got, want)
		}
	}
}
