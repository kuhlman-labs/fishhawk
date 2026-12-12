package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// watchClearanceAuditRead serves one audit read as id and returns the raw
// body. path is "/v0/audit" (the global feed, filtered to runID when runID
// is non-nil) or a per-run path; category names the category when set.
func watchClearanceAuditRead(t *testing.T, s *Server, id Identity, path string, runID uuid.UUID, category string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	q := req.URL.Query()
	if category != "" {
		q.Set("category", category)
	}
	if path == "/v0/audit" && runID != uuid.Nil {
		q.Set("run_id", runID.String())
	}
	req.URL.RawQuery = q.Encode()
	req.SetPathValue("run_id", runID.String())
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	if path == "/v0/audit" {
		s.handleListGlobalAudit(w, req)
	} else {
		s.handleListRunAudit(w, req)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("%s as %s = %d %s", path, id.Subject, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// watchClearanceAuditItems decodes a read's items.
func watchClearanceAuditItems(t *testing.T, body string) []auditEntryResponse {
	t.Helper()
	var out struct {
		Items []auditEntryResponse `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out.Items
}

func watchClearanceHasCategory(items []auditEntryResponse, category string) bool {
	for _, it := range items {
		if it.Category == category {
			return true
		}
	}
	return false
}

var (
	watchClearanceRunBoundOf = func(runID uuid.UUID) Identity {
		return Identity{Subject: "mcp:run:" + runID.String(), TokenID: "tok-run", Scopes: []string{"read:audit"}}
	}
	watchClearanceSeat     = Identity{Subject: "watch/acme/widgets", TokenID: "tok-seat", Scopes: []string{"read:audit"}}
	watchClearanceOperator = Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}}
)

// TestWatchClearanceAnswered_WithheldFromRunBound (R6f, V9): a seeded
// watch_clearance_answered row is omitted from every run-bound audit read
// (per-run, per-run category-named, global, global category-named) and
// returned to the watch seat and an operator.
//
// Counterfactual: delete CategoryWatchClearanceAnswered from
// withholdDispatchHoldDetailFromRunBound's list and the run-bound reads
// return the row: RED.
func TestWatchClearanceAnswered_WithheldFromRunBound(t *testing.T) {
	f := newRunHoldFixture(t)
	subject := f.rr.seedRun()
	payload := watchClearanceAnsweredFrom(subject.ID, watchClearanceTriggerPlanSubmitted, "", 1,
		watchClearancePairs{}, watchClearanceDecision{Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeClearance}, watchClearanceCommitResult{})
	f.aud.untilMergedSeedPayload(t, subject.ID, CategoryWatchClearanceAnswered, payload)
	f.aud.untilMergedSeedPayload(t, subject.ID, "run_started", map[string]any{})

	perRun := "/v0/runs/" + subject.ID.String() + "/audit"
	for _, read := range []struct{ name, path, category string }{
		{"per-run", perRun, ""},
		{"per-run category-named", perRun, CategoryWatchClearanceAnswered},
		{"global", "/v0/audit", ""},
		{"global category-named", "/v0/audit", CategoryWatchClearanceAnswered},
	} {
		t.Run(read.name, func(t *testing.T) {
			items := watchClearanceAuditItems(t, watchClearanceAuditRead(t, f.s, watchClearanceRunBoundOf(subject.ID), read.path, subject.ID, read.category))
			if watchClearanceHasCategory(items, CategoryWatchClearanceAnswered) {
				t.Fatalf("run-bound read returned %s; want it withheld", CategoryWatchClearanceAnswered)
			}
			if read.category == "" && !watchClearanceHasCategory(items, "run_started") {
				t.Fatalf("run-bound read lost run_started; the withhold must drop only its categories")
			}
			for name, id := range map[string]Identity{"watch seat": watchClearanceSeat, "operator": watchClearanceOperator} {
				items := watchClearanceAuditItems(t, watchClearanceAuditRead(t, f.s, id, read.path, subject.ID, read.category))
				if !watchClearanceHasCategory(items, CategoryWatchClearanceAnswered) {
					t.Fatalf("%s read omitted %s; want it readable", name, CategoryWatchClearanceAnswered)
				}
			}
		})
	}
}

// TestWatchClearanceAnswered_SeatReadableNoPathsNoUntenanted (R6j, S4, U5):
// the row is built by watchClearanceAnsweredFrom from REAL pairs whose code
// overlap shares a seeded path and whose untenanted peer shares it too. The
// watch seat's GET /v0/runs/{subject}/audit returns the row, naming the
// tenanted peer with a path count, and its raw JSON contains neither the
// path nor the untenanted peer's id. A run-bound read is still withheld.
//
// Counterfactuals: make the builder copy each pair's paths into
// code_overlaps (the path appears: RED); make watchClearancePairs list the
// untenanted peer instead of counting it (its id appears: RED).
func TestWatchClearanceAnswered_SeatReadableNoPathsNoUntenanted(t *testing.T) {
	const secret = "secret/clearance-shared.go"
	const secretTest = "secret/clearance-shared_test.go"
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan(secret, "a.go"))
	subject.AccountID = "acct-a"
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(secret, "b.go"))
	peer.AccountID = "acct-a"
	untenanted := f.seedPlannedRun(t, run.StateRunning, overlapPlan(secret))

	pairs := f.pairs(t, subject)
	// The coupled *_test.go sibling joins the shared set (#6192 final sibling
	// fold), so the pair carries two paths.
	if p := pairFor(pairs, peer.ID); p == nil || p.Class != watchClearancePairCode || strings.Join(p.Paths, ",") != secret+","+secretTest {
		t.Fatalf("fixture: pairs = %+v; want a code pair with the tenanted peer sharing %s and %s", pairs, secret, secretTest)
	}
	decision := watchClearanceDecision{
		Action: watchClearanceActionNone, Outcome: watchClearanceOutcomeHoldRecommended, Reason: watchClearanceReasonNoGrant,
		Evidence: pairs.Evidence, Targets: []uuid.UUID{peer.ID}, UntenantedPeers: pairs.UntenantedPeers,
		OverlapKey: "k1",
	}
	payload := watchClearanceAnsweredFrom(subject.ID, watchClearanceTriggerPlanSubmitted, "", 3, pairs, decision, watchClearanceCommitResult{})
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.au.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: subject.ID, Timestamp: time.Now().UTC(), Category: CategoryWatchClearanceAnswered, Payload: raw,
	}); err != nil {
		t.Fatal(err)
	}

	path := "/v0/runs/" + subject.ID.String() + "/audit"
	body := watchClearanceAuditRead(t, f.s, watchClearanceSeat, path, subject.ID, CategoryWatchClearanceAnswered)
	items := watchClearanceAuditItems(t, body)
	if len(items) != 1 || items[0].Category != CategoryWatchClearanceAnswered {
		t.Fatalf("seat read = %s; want the one answer row", body)
	}
	if strings.Contains(body, secret) || strings.Contains(body, secretTest) {
		t.Fatalf("seat read = %s; leaks the shared path %q or %q", body, secret, secretTest)
	}
	if strings.Contains(body, untenanted.ID.String()) {
		t.Fatalf("seat read = %s; leaks the untenanted peer id %s", body, untenanted.ID)
	}
	if !strings.Contains(body, peer.ID.String()) || !strings.Contains(body, `"path_count":2`) || !strings.Contains(body, `"untenanted_peers":1`) {
		t.Fatalf("seat read = %s; want the tenanted peer with path_count 2 and untenanted_peers 1", body)
	}

	items = watchClearanceAuditItems(t, watchClearanceAuditRead(t, f.s, watchClearanceRunBoundOf(subject.ID), path, subject.ID, ""))
	if watchClearanceHasCategory(items, CategoryWatchClearanceAnswered) {
		t.Fatalf("run-bound read returned %s; want it withheld", CategoryWatchClearanceAnswered)
	}
}

// TestWatchClearanceAnsweredFrom_ClosedEvidenceAndOutcomeSource pins the
// builder's two remaining rules: Evidence keeps only closed tokens (a path or
// free text offered as evidence is dropped), sorted and deduplicated; and the
// outcome, reason, clearance id and hold sequence come from a commit result
// that carries an outcome, else from the decision. Empty lists marshal as [].
//
// Counterfactual: drop the vocabulary check in watchClearanceClosedEvidence
// and the path survives into Evidence: RED.
func TestWatchClearanceAnsweredFrom_ClosedEvidenceAndOutcomeSource(t *testing.T) {
	subject, stale, excluded := uuid.New(), uuid.New(), uuid.New()
	decision := watchClearanceDecision{
		Action: watchClearanceActionHold, Outcome: watchClearanceOutcomeHoldRecommended, Reason: watchClearanceReasonNoGrant,
		Evidence:        []string{watchClearanceEvidenceScanTruncated, "secret/evidence-path.go", watchClearanceEvidenceScanTruncated},
		StaleTargets:    []uuid.UUID{stale, stale},
		ExcludedTargets: []uuid.UUID{excluded},
		Overflow:        2, OverlapKey: "k",
	}
	pairs := watchClearancePairs{Evidence: []string{watchClearanceEvidencePlanAbsent, "free text"}}

	got := watchClearanceAnsweredFrom(subject, watchClearanceTriggerAmendmentPending, "amd-1", 4, pairs, decision, watchClearanceCommitResult{})
	if strings.Join(got.Evidence, ",") != watchClearanceEvidencePlanAbsent+","+watchClearanceEvidenceScanTruncated {
		t.Fatalf("evidence = %v; want only the closed tokens, sorted and deduplicated", got.Evidence)
	}
	if got.Outcome != watchClearanceOutcomeHoldRecommended || got.Reason != watchClearanceReasonNoGrant || got.ClearanceID != "" || got.HoldSequence != 0 {
		t.Fatalf("no-result row = %+v; want the decision's outcome and no clearance fields", got)
	}
	if len(got.StaleTargets) != 1 || got.StaleTargets[0] != stale || len(got.ExcludedTargets) != 1 || got.ExcludedTargets[0] != excluded {
		t.Fatalf("targets stale=%v excluded=%v; want each once", got.StaleTargets, got.ExcludedTargets)
	}
	if got.RunID != subject || got.Trigger != watchClearanceTriggerAmendmentPending || got.AmendmentID != "amd-1" || got.SeatGeneration != 4 || got.Overflow != 2 || got.OverlapKey != "k" {
		t.Fatalf("row head = %+v; want the subject, trigger, amendment, generation, overflow and key carried", got)
	}

	result := watchClearanceCommitResult{Outcome: watchClearanceOutcomeHoldSet, ClearanceID: "c-1", HoldSequence: 9, Evidence: []string{watchClearanceEvidenceCommitFailed, "../x"}}
	got = watchClearanceAnsweredFrom(subject, watchClearanceTriggerPlanSubmitted, "", 4, pairs, decision, result)
	if got.Outcome != watchClearanceOutcomeHoldSet || got.Reason != "" || got.ClearanceID != "c-1" || got.HoldSequence != 9 {
		t.Fatalf("result row = %+v; want the commit result's outcome, reason, clearance id and sequence", got)
	}
	if strings.Contains(strings.Join(got.Evidence, ","), "../x") || !hasEvidence(got.Evidence, watchClearanceEvidenceCommitFailed) {
		t.Fatalf("evidence = %v; want the result's closed token and no path", got.Evidence)
	}

	raw, err := json.Marshal(watchClearanceAnsweredFrom(subject, watchClearanceTriggerPlanSubmitted, "", 1, watchClearancePairs{}, watchClearanceDecision{Outcome: watchClearanceOutcomeClearance}, watchClearanceCommitResult{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"evidence":[]`, `"code_overlaps":[]`, `"docs_only_overlaps":[]`, `"excluded_targets":[]`, `"stale_targets":[]`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("empty row = %s; want %s", raw, key)
		}
	}
}

// TestWatchClearanceGlobalFeed_RunBoundWithholdsRunlessCrew (V4, L5): the
// global feed GET /v0/audit read by a run-bound bearer returns no run-less
// crew_message_* row (sent, delivered, disposed, escalated; category-named
// read included), while the bearer's own run-anchored crew row is still
// returned. An operator and the watch seat still read the run-less rows.
//
// Counterfactuals: delete the reads.go call (the run-less rows are returned:
// RED); drop the RunID nil condition (the run-anchored row is withheld:
// RED); drop the isRunBoundSubject guard (the operator loses the rows: RED).
func TestWatchClearanceGlobalFeed_RunBoundWithholdsRunlessCrew(t *testing.T) {
	f := newRunHoldFixture(t)
	bearerRun := f.rr.seedRun()
	now := time.Now().UTC()
	runless := []string{crewmessage.CategorySent, CategoryCrewMessageDelivered, crewmessage.CategoryDisposed, crewmessage.CategoryEscalated}
	f.aud.mu.Lock()
	for _, c := range runless {
		f.aud.seeded = append(f.aud.seeded, &audit.Entry{ID: uuid.New(), Timestamp: now, Category: c,
			Payload: json.RawMessage(`{"anchor":{"kind":"repository","repository":"acme/widgets"},"body":"runless-crew-marker"}`)})
	}
	f.aud.mu.Unlock()
	f.aud.untilMergedSeedPayload(t, bearerRun.ID, crewmessage.CategorySent, map[string]any{"body": "own-run-crew-marker"})

	runBound := watchClearanceRunBoundOf(bearerRun.ID)
	t.Run("run-bound feed", func(t *testing.T) {
		body := watchClearanceAuditRead(t, f.s, runBound, "/v0/audit", uuid.Nil, "")
		if strings.Contains(body, "runless-crew-marker") {
			t.Fatalf("run-bound global feed = %s; want every run-less crew row withheld", body)
		}
		if !strings.Contains(body, "own-run-crew-marker") {
			t.Fatalf("run-bound global feed = %s; want the bearer's own run-anchored crew row kept", body)
		}
	})
	for _, c := range runless {
		t.Run("run-bound category-named "+c, func(t *testing.T) {
			body := watchClearanceAuditRead(t, f.s, runBound, "/v0/audit", uuid.Nil, c)
			if strings.Contains(body, "runless-crew-marker") {
				t.Fatalf("run-bound %s read = %s; want the run-less row withheld", c, body)
			}
		})
	}
	for name, id := range map[string]Identity{"operator": watchClearanceOperator, "watch seat": watchClearanceSeat} {
		t.Run(name, func(t *testing.T) {
			items := watchClearanceAuditItems(t, watchClearanceAuditRead(t, f.s, id, "/v0/audit", uuid.Nil, ""))
			n := 0
			for _, it := range items {
				if it.RunID == nil && strings.Contains(string(it.Payload), "runless-crew-marker") {
					n++
				}
			}
			if n != len(runless) {
				t.Fatalf("%s global feed returned %d run-less crew rows; want %d", name, n, len(runless))
			}
		})
	}
}
