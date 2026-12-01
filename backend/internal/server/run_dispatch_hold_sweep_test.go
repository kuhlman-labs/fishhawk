package server

// Tests for the until_merged merge sweep, the run-bound visibility of
// until_merged detail and the read-driven write gate (#4762): S1-S3, V1-V2
// and the GET /v0/runs/{id} account gate. Every test reads the COMMITTED
// chain after the call.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// untilMergedMergeMeta is a forge merge observation for target's PR.
func untilMergedMergeMeta(target *run.Run) reviewMergeMeta {
	url := ""
	if target.PullRequestURL != nil {
		url = *target.PullRequestURL
	}
	return reviewMergeMeta{prURL: url, actorLogin: "octocat", actorKind: audit.ActorUser, headSHA: "h", baseSHA: "b"}
}

// TestUntilMergedSweep_MergedArmClears (S1): resolveReviewStageOnMerge's
// merged arm, with NO later read of the held run, commits the held run's
// system auto-clear stamped for its set row.
func TestUntilMergedSweep_MergedArmClears(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 7, run.StateRunning, 0)
	setSeq := untilMergedSeedHold(t, f, held.ID, target)
	// A held run of ANOTHER ACCOUNT in the same repository naming the same
	// target id is out of the sweep's scope: the list's empty AccountID is no
	// constraint, so only the sweep's own predicate keeps it out.
	foreign := f.rr.seedRun()
	f.rr.mu.Lock()
	foreign.AccountID = "acct-other"
	f.rr.mu.Unlock()
	untilMergedSeedHold(t, f, foreign.ID, target)

	f.s.resolveReviewStageOnMerge(context.Background(), target, true, untilMergedMergeMeta(target))
	f.s.waitHoldNotices()

	rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared)
	if len(rows) != 1 {
		t.Fatalf("held run cleared rows = %d after the merge, want 1", len(rows))
	}
	var p runDispatchHoldAuditPayload
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil || p.Reason != runDispatchHoldReasonUntilMerged ||
		p.Actor != runDispatchHoldSystemActor || p.ClearsSetSequence != setSeq ||
		rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorSystem {
		t.Fatalf("cleared row = %+v (%+v); want the system until_merged_satisfied clear of set %d", p, rows[0], setSeq)
	}
	if n := len(f.aud.untilMergedRowsOf(foreign.ID, CategoryRunDispatchHoldCleared)); n != 0 {
		t.Fatalf("another account's held run was cleared (%d rows)", n)
	}
}

// TestUntilMergedSweep_ReviewlessClosedArmRaisesNotice (S2, S3): the
// closed-without-merge arm on a run with NO review stage (the early-return
// arm) commits one notice on the held run and fires the page; the
// server-written row projects as an unresolved
// dispatch_hold_until_merged_unsatisfiable page (the server -> issuecomment
// boundary).
func TestUntilMergedSweep_ReviewlessClosedArmRaisesNotice(t *testing.T) {
	f := newRunHoldFixture(t)
	pager := &pageClassRecorder{}
	f.s.issueNotifier = pager
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 8, run.StateRunning, 0)
	setSeq := untilMergedSeedHold(t, f, held.ID, target)

	f.s.resolveReviewStageOnMerge(context.Background(), target, false, untilMergedMergeMeta(target))
	f.s.waitHoldNotices()

	rows := f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable)
	var p untilMergedNoticePayload
	if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &p) != nil || p.SetSequence != setSeq ||
		p.TargetRunID != target.ID.String() || p.Reason != untilMergedReasonPRClosed {
		t.Fatalf("notices = %d (%+v); want one pr_closed_without_merge notice for set %d", len(rows), p, setSeq)
	}
	if len(pager.pageClass) != 1 || pager.pageClass[0] != held.ID {
		t.Fatalf("pages = %v; want one for the held run %s", pager.pageClass, held.ID)
	}
	if n := len(f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared)); n != 0 {
		t.Fatalf("a close cleared the hold (%d rows)", n)
	}

	// S3: the committed chain projects to the new page kind.
	entries, err := f.aud.ListForRun(context.Background(), held.ID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := issuecomment.UnresolvedPageClassEventKinds(entries, nil)
	found := false
	for _, k := range kinds {
		if k == "dispatch_hold_until_merged_unsatisfiable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unresolved page kinds = %v; want dispatch_hold_until_merged_unsatisfiable", kinds)
	}
}

// TestUntilMergedSweep_SkipsTerminalAndUnnamed: a terminal held run and a
// live held run whose until_merged names a different target are not
// evaluated, so neither is cleared.
func TestUntilMergedSweep_SkipsTerminalAndUnnamed(t *testing.T) {
	f := newRunHoldFixture(t)
	target := untilMergedTargetRun(f, 9, run.StateRunning, 0)
	other := untilMergedTargetRun(f, 10, run.StateSucceeded, 0)
	untilMergedMark(t, f, other.ID, CategoryPRMerged)
	terminal := f.rr.seedRun()
	untilMergedSeedHold(t, f, terminal.ID, target)
	f.rr.mu.Lock()
	terminal.State = run.StateCancelled
	f.rr.mu.Unlock()
	unnamed := f.rr.seedRun()
	untilMergedSeedHold(t, f, unnamed.ID, other)

	f.s.resolveReviewStageOnMerge(context.Background(), target, true, untilMergedMergeMeta(target))
	for _, id := range []uuid.UUID{terminal.ID, unnamed.ID} {
		if n := len(f.aud.untilMergedRowsOf(id, CategoryRunDispatchHoldCleared)); n != 0 {
			t.Fatalf("run %s cleared by a sweep that must skip it (%d rows)", id, n)
		}
	}
}

// untilMergedGetRunAs reads GET /v0/runs/{id} as id through the handler.
func untilMergedGetRunAs(t *testing.T, f *runHoldFixture, runID uuid.UUID, id Identity) runResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	f.s.handleGetRun(w, withIdentity(req, id))
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

var untilMergedOperatorIdentity = Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:runs"}}

// TestGetRun_RunBoundUntilMergedRedacted (V1): a run-bound mcp:run: reader
// of its OWN held run (and of an inherited hold) sees no until_merged,
// until_merged_unsatisfiable or until_merged_satisfied; an operator sees them.
func TestGetRun_RunBoundUntilMergedRedacted(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	a := untilMergedTargetRun(f, 1, run.StateCancelled, 0)
	b := untilMergedTargetRun(f, 2, run.StateRunning, 0)
	untilMergedSeedHold(t, f, held.ID, a, b)
	child := f.childOf(held.ID)

	op := untilMergedGetRunAs(t, f, held.ID, untilMergedOperatorIdentity).DispatchHold
	if op == nil || len(op.UntilMerged) != 2 || len(op.UntilMergedUnsatisfiable) != 1 {
		t.Fatalf("operator dispatch_hold = %+v; want both targets and the unsatisfiable one", op)
	}
	for _, rid := range []uuid.UUID{held.ID, child.ID} {
		rb := untilMergedGetRunAs(t, f, rid, Identity{Subject: "mcp:run:" + rid.String(), TokenID: "tok-run", Scopes: []string{"read:runs"}}).DispatchHold
		if rb == nil || rb.HeldRunID != held.ID.String() || rb.UntilMerged != nil || rb.UntilMergedUnsatisfiable != nil || rb.UntilMergedSatisfied {
			t.Fatalf("run-bound dispatch_hold on %s = %+v; want held with no until_merged detail", rid, rb)
		}
	}
}

// TestGetRun_UntilMergedReadWritesOnlyForOwner (approval condition 4): GET
// /v0/runs/{id} commits a due auto-clear only for an authenticated
// non-run-bound caller of the run's own account; an anonymous, a run-bound
// and an other-account caller read the pure projection (until_merged_satisfied
// true, nothing written).
func TestGetRun_UntilMergedReadWritesOnlyForOwner(t *testing.T) {
	const acct = "acct-a"
	for _, tc := range []struct {
		name  string
		id    func(uuid.UUID) Identity
		write bool
	}{
		{"anonymous", func(uuid.UUID) Identity { return Identity{} }, false},
		{"run-bound", func(r uuid.UUID) Identity {
			return Identity{Subject: "mcp:run:" + r.String(), TokenID: "t", AccountID: acct}
		}, false},
		{"other account", func(uuid.UUID) Identity {
			return Identity{Subject: "github:x", TokenID: "t", AccountID: "acct-b"}
		}, false},
		{"owner", func(uuid.UUID) Identity { return Identity{Subject: "github:ops", TokenID: "t", AccountID: acct} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunHoldFixture(t)
			held := f.rr.seedRun()
			target := untilMergedTargetRun(f, 1, run.StateSucceeded, 0)
			f.rr.mu.Lock()
			held.AccountID, target.AccountID = acct, acct
			f.rr.mu.Unlock()
			untilMergedSeedHold(t, f, held.ID, target)
			untilMergedMark(t, f, target.ID, CategoryPRMerged)
			resp := untilMergedGetRunAs(t, f, held.ID, tc.id(held.ID))
			cleared := len(f.aud.untilMergedRowsOf(held.ID, CategoryRunDispatchHoldCleared))
			if tc.write {
				if cleared != 1 || resp.DispatchHold != nil {
					t.Fatalf("owner read: cleared rows = %d, dispatch_hold = %+v; want the release committed", cleared, resp.DispatchHold)
				}
				return
			}
			if cleared != 0 || resp.DispatchHold == nil {
				t.Fatalf("%s read: cleared rows = %d, dispatch_hold = %+v; want the pure projection, nothing written", tc.name, cleared, resp.DispatchHold)
			}
		})
	}
}

// TestAuditReads_RunBoundWithholdsHoldSetAndNotice (V2): the per-run audit
// read, a category=run_dispatch_hold_set read and the global feed, read as a
// run-bound mcp:run: subject, omit run_dispatch_hold_set and the until_merged
// notice; run_dispatch_hold_cleared stays visible to it; a watch seat and an
// operator see all three.
func TestAuditReads_RunBoundWithholdsHoldSetAndNotice(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	target := untilMergedTargetRun(f, 3, run.StateCancelled, 0)
	setSeq := untilMergedSeedHold(t, f, held.ID, target)
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldUntilMergedUnsatisfiable,
		untilMergedNoticePayload{SetSequence: setSeq, TargetRunID: target.ID.String(), TargetRef: "#3", Reason: untilMergedReasonRunCancelled})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldCleared,
		runDispatchHoldAuditPayload{Action: "clear", Reason: "r", Actor: "github:ops", ClearsSetSequence: setSeq})

	categories := func(t *testing.T, id Identity, path, category string) map[string]bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if category != "" {
			q := req.URL.Query()
			q.Set("category", category)
			req.URL.RawQuery = q.Encode()
		}
		req.SetPathValue("run_id", held.ID.String())
		w := httptest.NewRecorder()
		req = withIdentity(req, id)
		if path == "/v0/audit" {
			q := req.URL.Query()
			q.Set("run_id", held.ID.String())
			req.URL.RawQuery = q.Encode()
			f.s.handleListGlobalAudit(w, req)
		} else {
			f.s.handleListRunAudit(w, req)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
		}
		var body struct {
			Items []struct {
				Category string `json:"category"`
			} `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, it := range body.Items {
			out[it.Category] = true
		}
		return out
	}
	runBound := Identity{Subject: "mcp:run:" + held.ID.String(), TokenID: "tok-run", Scopes: []string{"read:audit"}}
	seat := Identity{Subject: "watch/x/y", TokenID: "tok-seat", Scopes: []string{"read:audit"}}
	op := Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}}
	perRun := "/v0/runs/" + held.ID.String() + "/audit"
	for _, read := range []struct{ name, path, category string }{
		{"per-run", perRun, ""},
		{"per-run category-named", perRun, CategoryRunDispatchHoldSet},
		{"global", "/v0/audit", ""},
		{"global category-named", "/v0/audit", CategoryRunDispatchHoldSet},
	} {
		t.Run(read.name, func(t *testing.T) {
			got := categories(t, runBound, read.path, read.category)
			if got[CategoryRunDispatchHoldSet] || got[CategoryRunDispatchHoldUntilMergedUnsatisfiable] {
				t.Fatalf("run-bound read sees %v; want run_dispatch_hold_set and the notice withheld", got)
			}
			if read.category == "" && !got[CategoryRunDispatchHoldCleared] {
				t.Fatalf("run-bound read sees %v; want run_dispatch_hold_cleared kept", got)
			}
			for name, id := range map[string]Identity{"watch seat": seat, "operator": op} {
				got := categories(t, id, read.path, read.category)
				if !got[CategoryRunDispatchHoldSet] || (read.category == "" && (!got[CategoryRunDispatchHoldUntilMergedUnsatisfiable] || !got[CategoryRunDispatchHoldCleared])) {
					t.Fatalf("%s read sees %v; want every hold category", name, got)
				}
			}
		})
	}
}
