package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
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
	for _, key := range []string{`"evidence":[]`, `"code_overlaps":[]`, `"docs_only_overlaps":[]`, `"live_targets":[]`, `"excluded_targets":[]`, `"stale_targets":[]`} {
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

// The run-less escalation page rows (#5769) are seeded by their PERSISTED
// category strings, never through reads.go's set or the emitters' constants:
// the withhold must hold on what is on the chain, including rows written
// before a revert of the page feature (approval condition 1), and seeding
// from the withheld set would make removing a category from it vacuous.
const (
	runlessPageTestEscalationPage = "crew_escalation_page"
	runlessPageTestPushSent       = "push_notification_sent"
	runlessPageTestPushFailed     = "push_notification_failed"
	runlessPageTestMarker         = "runless-page-marker"
	runlessPageTestOwnRunMarker   = "own-run-push-marker"
	runlessPageTestUnrelated      = "runless-unrelated-marker"
)

var runlessPageTestCategories = []string{runlessPageTestEscalationPage, runlessPageTestPushSent, runlessPageTestPushFailed}

// runlessPageAuditFake serves GET /v0/audit from seeded rows (category and
// run_id filters honoured, as audit.ListAll does) and keeps foAuditFake's
// appends, so the watch fence's watch_action_refused rows still land.
type runlessPageAuditFake struct {
	*foAuditFake
	entries []*audit.Entry
}

func (a runlessPageAuditFake) ListAll(_ context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range a.entries {
		if p.Category != nil && e.Category != *p.Category {
			continue
		}
		if p.RunID != nil && (e.RunID == nil || *e.RunID != *p.RunID) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// runlessPageTestRows returns one run-less row per page category (payload
// naming the captain and the repository, as the page rows do), the bearer
// run's run-ANCHORED push_notification_sent row, and one unrelated run-less
// row that no withhold touches (its category is in runlessOpenCategories).
func runlessPageTestRows(bearerRun uuid.UUID) []*audit.Entry {
	now := time.Now().UTC()
	var rows []*audit.Entry
	for i, c := range runlessPageTestCategories {
		rows = append(rows, &audit.Entry{ID: uuid.New(), Sequence: int64(100 + i), Timestamp: now, Category: c,
			Payload: json.RawMessage(`{"source_sequence":41,"repository":"acme/widgets","captain_subject":"github:captain","note":"` + runlessPageTestMarker + `"}`)})
	}
	rows = append(rows,
		&audit.Entry{ID: uuid.New(), RunID: &bearerRun, Sequence: 110, Timestamp: now, Category: runlessPageTestPushSent,
			Payload: json.RawMessage(`{"source_sequence":7,"note":"` + runlessPageTestOwnRunMarker + `"}`)},
		&audit.Entry{ID: uuid.New(), Sequence: 111, Timestamp: now, Category: splitParentClosedCategory,
			Payload: json.RawMessage(`{"note":"` + runlessPageTestUnrelated + `"}`)})
	return rows
}

// runlessPageTestFixture is a watchFixture (real token store, real
// s.Handler(): bearer auth and the watch fence run) whose audit feed serves
// runlessPageTestRows for a run seeded in the fixture.
func runlessPageTestFixture(t *testing.T) (*watchFixture, uuid.UUID) {
	t.Helper()
	f := newWatchFixture(t)
	bearerRun := f.seedRun(watchTestRepo, "")
	f.s.cfg.AuditRepo = runlessPageAuditFake{foAuditFake: f.aud, entries: runlessPageTestRows(bearerRun)}
	return f, bearerRun
}

// runlessPageTestGet reads GET /v0/audit (category-named when category is
// set) through the public route and requires 200.
func runlessPageTestGet(t *testing.T, f *watchFixture, bearer, category string) string {
	t.Helper()
	path := "/v0/audit"
	if category != "" {
		path += "?category=" + category
	}
	w := f.do(http.MethodGet, path, bearer, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s; want 200", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TestRunBoundWithholdsRunlessEscalationPageAndPushRows (#5769, approval
// conditions 2-3 of the plan's slice 2): through the PUBLIC route, a
// run-bound (mcp:run:) bearer's global feed and every category-named read
// omit the run-less crew_escalation_page, push_notification_sent and
// push_notification_failed rows and keep its own run-ANCHORED push row; an
// operator bearer reads all three run-less rows; a watch bearer on GET
// /v0/audit is refused 403 watch_route_forbidden by fenceWatchSeat (the
// route is not on the watch allow-list) with one watch_action_refused row.
// The direct handler call as the watch seat identity is supplementary.
//
// Counterfactuals: remove the three categories from
// runlessWithheldCategories (the run-less markers return: RED); drop the
// RunID == nil condition (the run-anchored push row is withheld: RED).
func TestRunBoundWithholdsRunlessEscalationPageAndPushRows(t *testing.T) {
	f, bearerRun := runlessPageTestFixture(t)
	runBound, _ := f.mintWatch("mcp:run:"+bearerRun.String(), "", "read:audit", "read:runs")
	operator, _ := f.mintWatch("github:ops", "", "read:audit", "read:runs")

	t.Run("run-bound feed", func(t *testing.T) {
		body := runlessPageTestGet(t, f, runBound, "")
		if strings.Contains(body, runlessPageTestMarker) {
			t.Fatalf("run-bound GET /v0/audit = %s; want every run-less page row withheld", body)
		}
		if !strings.Contains(body, runlessPageTestOwnRunMarker) {
			t.Fatalf("run-bound GET /v0/audit = %s; want its own run-anchored push row kept", body)
		}
		if !strings.Contains(body, runlessPageTestUnrelated) {
			t.Fatalf("run-bound GET /v0/audit = %s; want the unrelated run-less row kept", body)
		}
	})
	for _, c := range runlessPageTestCategories {
		t.Run("run-bound category-named "+c, func(t *testing.T) {
			body := runlessPageTestGet(t, f, runBound, c)
			if strings.Contains(body, runlessPageTestMarker) {
				t.Fatalf("run-bound GET /v0/audit?category=%s = %s; want the run-less row withheld", c, body)
			}
			if c == runlessPageTestPushSent && !strings.Contains(body, runlessPageTestOwnRunMarker) {
				t.Fatalf("run-bound GET /v0/audit?category=%s = %s; want its own run-anchored push row kept", c, body)
			}
		})
	}
	t.Run("operator feed", func(t *testing.T) {
		items := watchClearanceAuditItems(t, runlessPageTestGet(t, f, operator, ""))
		got := map[string]bool{}
		for _, it := range items {
			if it.RunID == nil && strings.Contains(string(it.Payload), runlessPageTestMarker) {
				got[it.Category] = true
			}
		}
		for _, c := range runlessPageTestCategories {
			if !got[c] {
				t.Errorf("operator GET /v0/audit lacks the run-less %s row: %v", c, got)
			}
		}
	})
	t.Run("watch bearer refused", func(t *testing.T) {
		watchBearer, _ := f.attach("")
		before := len(f.refusals())
		requireWatchRefusal(t, f, before, f.do(http.MethodGet, "/v0/audit", watchBearer, ""), http.StatusForbidden, "watch_route_forbidden")
	})
	t.Run("watch seat identity, direct handler (supplementary)", func(t *testing.T) {
		body := watchClearanceAuditRead(t, f.s, watchClearanceSeat, "/v0/audit", uuid.Nil, "")
		if n := strings.Count(body, runlessPageTestMarker); n != len(runlessPageTestCategories) {
			t.Fatalf("watch seat identity read %d run-less page rows; want %d", n, len(runlessPageTestCategories))
		}
	})
}

// TestRunlessEscalationPageRows_WithheldWithoutReadAudit (#5769, approval
// condition 4): an anonymous caller (no bearer) and a bearer lacking
// read:audit reach GET /v0/audit (the dev-forge anonymous read) and get none
// of the three run-less page rows, category-named reads included, through
// the public route; each keeps the run-anchored push row and the unrelated
// run-less row (its category is on the allow list).
//
// Counterfactual: delete the isRunlessClosedEntry clause from
// withholdRestrictedAuditWithoutScope (the run-less markers return: RED).
func TestRunlessEscalationPageRows_WithheldWithoutReadAudit(t *testing.T) {
	f, _ := runlessPageTestFixture(t)
	scopeless, _ := f.mintWatch("github:dev", "", "read:runs")
	for name, bearer := range map[string]string{"anonymous": "", "bearer without read:audit": scopeless} {
		for _, category := range append([]string{""}, runlessPageTestCategories...) {
			t.Run(name+" category="+category, func(t *testing.T) {
				body := runlessPageTestGet(t, f, bearer, category)
				if strings.Contains(body, runlessPageTestMarker) {
					t.Fatalf("%s GET /v0/audit category=%q = %s; want every run-less page row withheld", name, category, body)
				}
				if (category == "" || category == runlessPageTestPushSent) && !strings.Contains(body, runlessPageTestOwnRunMarker) {
					t.Fatalf("%s GET /v0/audit category=%q = %s; want the run-anchored push row kept", name, category, body)
				}
				if category == "" && !strings.Contains(body, runlessPageTestUnrelated) {
					t.Fatalf("%s GET /v0/audit = %s; want the unrelated run-less row kept", name, body)
				}
			})
		}
	}
}

// TestRunlessEscalationPageRows_WithheldAfterSimulatedRevert (#5769,
// approval condition 1): the withhold outlives a revert of the page feature.
// What makes it survive is that reads.go names the PERSISTED category
// strings (runlessCrewEscalationPageCategory is a literal, the push
// categories predate the feature), so neither withhold depends on any
// page-feature declaration a revert deletes; this test seeds the pre-revert
// rows by the same literal strings. The page writers are unwired below as a
// revert leaves them, but the handler reads none of those fields: the
// property rests on the literal strings, not on the unwiring. Every reader the withholds cover reads none of them
// through the public route, the global feed and every category-named read:
// a run-bound bearer (runlessWithheldCategories), an anonymous caller and a
// bearer lacking read:audit (withholdRestrictedAuditWithoutScope); an
// operator still reads them.
//
// Counterfactuals: remove the three categories from
// runlessWithheldCategories (the run-bound reads return the rows: RED);
// delete the isRunlessClosedEntry clause from
// withholdRestrictedAuditWithoutScope (the anonymous and scopeless reads
// return them: RED).
func TestRunlessEscalationPageRows_WithheldAfterSimulatedRevert(t *testing.T) {
	f, bearerRun := runlessPageTestFixture(t)
	f.s.issueNotifier = nil
	f.s.watchCaptainRead = nil
	f.s.cfg.CrewMailbox = nil
	runBound, _ := f.mintWatch("mcp:run:"+bearerRun.String(), "", "read:audit", "read:runs")
	scopeless, _ := f.mintWatch("github:dev", "", "read:runs")
	operator, _ := f.mintWatch("github:ops", "", "read:audit", "read:runs")
	for name, bearer := range map[string]string{"run-bound": runBound, "anonymous": "", "bearer without read:audit": scopeless} {
		for _, category := range append([]string{""}, runlessPageTestCategories...) {
			if body := runlessPageTestGet(t, f, bearer, category); strings.Contains(body, runlessPageTestMarker) {
				t.Errorf("after the revert, %s GET /v0/audit category=%q = %s; want the pre-revert run-less page rows withheld", name, category, body)
			}
		}
	}
	if n := strings.Count(runlessPageTestGet(t, f, operator, ""), runlessPageTestMarker); n != len(runlessPageTestCategories) {
		t.Fatalf("after the revert, the operator read %d pre-revert run-less page rows; want %d", n, len(runlessPageTestCategories))
	}
}

// TestRunlessCrewRows_WithheldWithoutReadAudit: through the public route, a
// run-less row of each crew message kind reaches a bearer holding read:audit
// and a signed-in session, and no caller without a login, without the scope
// or bound to a run, category-named reads included. The run-anchored row of
// the same kind stays readable to all of them.
//
// Counterfactual: delete the isRunlessClosedEntry clause from
// withholdRestrictedAuditWithoutScope (the anonymous and scopeless reads
// return the rows: RED).
func TestRunlessCrewRows_WithheldWithoutReadAudit(t *testing.T) {
	kinds := []string{"crew_message_sent", "crew_message_delivered", "crew_message_disposed", "crew_message_escalated", "crew_work_request_filed"}
	f := newWatchFixture(t)
	bearerRun := f.seedRun(watchTestRepo, "")
	var rows []*audit.Entry
	for i, c := range kinds {
		rows = append(rows,
			&audit.Entry{ID: uuid.New(), Sequence: int64(100 + i), Timestamp: time.Now().UTC(), Category: c,
				Payload: json.RawMessage(`{"body":"runless-crew-marker"}`)},
			&audit.Entry{ID: uuid.New(), RunID: &bearerRun, Sequence: int64(200 + i), Timestamp: time.Now().UTC(), Category: c,
				Payload: json.RawMessage(`{"body":"run-crew-marker"}`)})
	}
	f.s.cfg.AuditRepo = runlessPageAuditFake{foAuditFake: f.aud, entries: rows}
	scopeless, _ := f.mintWatch("github:dev", "", "read:runs")
	scoped, _ := f.mintWatch("github:ops", "", "read:audit")
	runBound, _ := f.mintWatch("mcp:run:"+bearerRun.String(), "", "read:audit")
	runBoundScopeless, _ := f.mintWatch("mcp:run:"+bearerRun.String(), "", "read:runs")

	check := func(t *testing.T, category, body string, visible bool) {
		t.Helper()
		all := len(kinds)
		if category != "" {
			all = 1
		}
		want := 0
		if visible {
			want = all
		}
		if n := strings.Count(body, "runless-crew-marker"); n != want {
			t.Errorf("category %q: %d run-less crew rows, want %d", category, n, want)
		}
		if n := strings.Count(body, `"run-crew-marker"`); n != all {
			t.Errorf("category %q: %d run-anchored crew rows, want %d", category, n, all)
		}
	}
	for name, c := range map[string]struct {
		bearer  string
		visible bool
	}{
		"no login":                     {"", false},
		"without read:audit":           {scopeless, false},
		"with read:audit":              {scoped, true},
		"run-bound with read:audit":    {runBound, false},
		"run-bound without read:audit": {runBoundScopeless, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, category := range append([]string{""}, kinds...) {
				check(t, category, runlessPageTestGet(t, f, c.bearer, category), c.visible)
			}
		})
	}
	// The direct handler call carries no repository filter; with one, a
	// non-admin session reads no run-less row at all (auditEntryVisible).
	t.Run("signed-in session without a repository filter", func(t *testing.T) {
		for _, category := range append([]string{""}, kinds...) {
			check(t, category, watchClearanceAuditRead(t, f.s, Identity{Subject: "github:web"}, "/v0/audit", uuid.Nil, category), true)
		}
	})
}

// TestRunlessCrewRows_TenantReadsOwnPartitionOnly: a caller signed in to an
// account, by bearer or session, reads its account's run-less crew and page
// rows and none that belongs to no account; an untenanted caller holding
// read:audit reads both. Run-anchored untenanted rows are unaffected.
//
// Counterfactual: delete the withholdUntenantedRunlessFromTenanted call.
func TestRunlessCrewRows_TenantReadsOwnPartitionOnly(t *testing.T) {
	acct, runID := uuid.New(), uuid.New()
	kinds := []string{"crew_message_sent", "crew_message_delivered", "crew_message_disposed", "crew_message_escalated",
		"crew_work_request_filed", "crew_escalation_page", "push_notification_sent", "push_notification_failed"}
	// Rows are found by id: a run-anchored payload is redacted here, as the
	// fixture wires no run repository.
	marker := map[uuid.UUID]string{}
	var rows []*audit.Entry
	for i, c := range kinds {
		for j, r := range []struct {
			marker  string
			run     *uuid.UUID
			account *uuid.UUID
		}{{"no-account", nil, nil}, {"own-account", nil, &acct}, {"run-anchored", &runID, nil}} {
			rows = append(rows, &audit.Entry{ID: uuid.New(), RunID: r.run, AccountID: r.account, Sequence: int64(10*i + j),
				Timestamp: time.Now().UTC(), Category: c, Payload: json.RawMessage(`{}`)})
			marker[rows[len(rows)-1].ID] = r.marker
		}
	}
	a := newAuditReadFake()
	a.listAllFn = accountScopedListAll(rows)
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: a})
	for name, c := range map[string]struct {
		id        Identity
		noAccount int
	}{
		"tenant bearer":     {Identity{Subject: "github:b", TokenID: "t", AccountID: acct.String(), Scopes: []string{scopeGateViewRead}}, 0},
		"tenant session":    {Identity{Subject: "github:b", UserID: "u", SessionID: "s", AccountID: acct.String()}, 0},
		"untenanted bearer": {Identity{Subject: "github:root", TokenID: "t", Scopes: []string{scopeGateViewRead}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			for _, category := range append([]string{""}, kinds...) {
				query, each := "", len(kinds)
				if category != "" {
					query, each = "?category="+category, 1
				}
				got := map[string]int{}
				_, items := readGlobalAuditAs(t, s, c.id, query)
				for _, it := range items {
					got[marker[it.ID]]++
				}
				for m, want := range map[string]int{"no-account": c.noAccount * each, "own-account": each, "run-anchored": each} {
					if got[m] != want {
						t.Errorf("category %q: %d %s rows, want %d", category, got[m], m, want)
					}
				}
			}
		})
	}
}

// TestRunlessEntries_ClosedByDefaultWithoutReadAudit: a caller without a
// login or without read:audit reads a RUN-LESS entry of no category except
// the ones spelled out here. It walks every registered category plus one that
// is not registered, so a category added later is closed without anybody
// listing it, and opening one fails here until this list changes on purpose.
// A caller holding read:audit still reads them.
//
// Counterfactuals: delete the isRunlessClosedEntry clause from
// withholdRestrictedAuditWithoutScope (RED); add a category to
// runlessOpenCategories (RED); empty runlessOpenCategories (RED); drop the
// RunID == nil condition (the run-anchored row is lost: RED).
func TestRunlessEntries_ClosedByDefaultWithoutReadAudit(t *testing.T) {
	open := map[string]bool{"split_parent_closed": true}
	if !maps.Equal(runlessOpenCategories, open) {
		t.Errorf("runlessOpenCategories = %v, want %v; opening a category needs a reader without a credential", runlessOpenCategories, open)
	}
	names := map[uuid.UUID]string{}
	rid := uuid.New()
	anchored := &audit.Entry{ID: uuid.New(), RunID: &rid, Sequence: 1, Timestamp: time.Now().UTC(), Category: "trace_uploaded", Payload: json.RawMessage(`{}`)}
	rows := []*audit.Entry{anchored}
	add := func(category string) {
		e := &audit.Entry{ID: uuid.New(), Sequence: int64(len(rows) + 1), Timestamp: time.Now().UTC(), Category: category, Payload: json.RawMessage(`{}`)}
		names[e.ID] = category
		rows = append(rows, e)
	}
	for category := range audit.KnownCategories {
		add(category)
	}
	add("not_a_registered_category")
	a := newAuditReadFake()
	a.all = rows
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: a})

	for name, id := range map[string]Identity{
		"no login":                     {},
		"token without read:audit":     {Subject: "github:dev", TokenID: "t", Scopes: []string{"read:runs"}},
		"run-bound token as issued":    {Subject: "mcp:run:" + rid.String(), TokenID: "t", Scopes: []string{"mcp:read"}},
		"tenanted, without read:audit": {Subject: "github:dev", TokenID: "t", Scopes: []string{"read:runs"}, AccountID: uuid.NewString()},
	} {
		t.Run(name, func(t *testing.T) {
			_, items := readGlobalAuditAs(t, s, id, "?limit=500")
			got := map[string]bool{}
			for _, it := range items {
				if it.RunID == nil {
					got[names[it.ID]] = true
				}
			}
			for category := range got {
				if !open[category] {
					t.Errorf("reads a run-less %s entry; run-less entries are closed to it unless listed in this test", category)
				}
			}
			for category := range open {
				if !got[category] {
					t.Errorf("lost the run-less %s entry", category)
				}
			}
			if !auditItemsHaveID(items, anchored.ID) {
				t.Error("lost the run-anchored trace_uploaded entry")
			}
		})
	}
	t.Run("with read:audit", func(t *testing.T) {
		operator := Identity{Subject: "github:ops", TokenID: "t", Scopes: []string{"read:audit"}}
		if got := withholdRestrictedAuditWithoutScope(rows, operator); len(got) != len(rows) {
			t.Errorf("an operator keeps %d of %d entries, want all", len(got), len(rows))
		}
	})
}

// The table pins the pre-lock vocabulary independently of the constants.
// Even a decision carrying a complete act must produce only advice.
func TestWatchClearanceAdvisory(t *testing.T) {
	for _, tc := range []struct {
		name, action, outcome, reason string
		evidence                      []string
		wantOutcome, wantReason       string
	}{
		{"clear", "none", "clearance", "", nil, "clearance", "no_code_overlap"},
		{"releasable episode", "release", "clearance", "", nil, "clearance", "no_code_overlap"},
		{"stale", "none", "clearance_stale", "", nil, "clearance_stale", "targets_stale"},
		{"admitted set", "hold", "hold_recommended", "", nil, "hold_recommended", "automatic_holds_unavailable"},
		{"grant", "none", "hold_recommended", "no_grant", nil, "hold_recommended", "no_grant"},
		{"cap", "none", "hold_recommended", "target_overflow", nil, "hold_recommended", "target_overflow"},
		{"reciprocal", "none", "hold_recommended", "reciprocal_hold_present", nil, "hold_recommended", "reciprocal_hold_present"},
		{"anonymous", "none", "hold_withheld", "untenanted_peer_only", nil, "hold_withheld", "untenanted_peer_only"},
		{"hotfix", "none", "hold_withheld", "hotfix_lineage", nil, "hold_withheld", "hotfix_lineage"},
		{"seat", "none", "hold_withheld", "seat_unverifiable", nil, "hold_withheld", "seat_unverifiable"},
		{"timeout first", "none", "unknown", "", []string{"hold_state_unknown", "admission_refused", "check_timeout"}, "unknown", "check_timeout"},
		{"hold first", "none", "unknown", "", []string{"admission_refused", "hold_state_unknown"}, "unknown", "hold_state_unknown"},
		{"sorted failure", "none", "unknown", "", []string{"scope_unresolved", "plan_absent", "plan_absent"}, "unknown", "plan_absent"},
		{"count alone", "none", "unknown", "", []string{"untenanted_peer_present"}, "unknown", "scope_unresolved"},
		{"free text", "none", "unknown", "private prose", []string{"private/path.go"}, "unknown", "scope_unresolved"},
		{"missing", "", "", "", nil, "unknown", "scope_unresolved"},
		{"invalid outcome", "none", "private prose", "", nil, "unknown", "scope_unresolved"},
		{"commit only", "hold", "hold_set", "", nil, "unknown", "scope_unresolved"},
		{"wrong clear reason", "none", "clearance", "no_grant", nil, "unknown", "scope_unresolved"},
		{"wrong stale reason", "none", "clearance_stale", "private prose", nil, "unknown", "scope_unresolved"},
		{"wrong withheld reason", "none", "hold_withheld", "no_grant", nil, "unknown", "scope_unresolved"},
		{"wrong recommendation", "none", "hold_recommended", "hotfix_lineage", nil, "unknown", "scope_unresolved"},
		{"missing reason", "none", "hold_recommended", "", nil, "unknown", "scope_unresolved"},
		{"reserved hold", "none", "hold_withheld", "already_held", nil, "unknown", "scope_unresolved"},
		{"reserved new target", "none", "hold_recommended", "satisfied_hold_new_overlap", nil, "unknown", "scope_unresolved"},
		{"invalid clear act", "hold", "clearance", "", nil, "unknown", "scope_unresolved"},
		{"invalid stale act", "release", "clearance_stale", "", nil, "unknown", "scope_unresolved"},
		{"invalid withheld act", "hold", "hold_withheld", "seat_unverifiable", nil, "unknown", "scope_unresolved"},
		{"invalid set outcome", "hold", "clearance_stale", "", nil, "unknown", "scope_unresolved"},
		{"invalid set reason", "hold", "hold_recommended", "no_grant", nil, "unknown", "scope_unresolved"},
		{"invalid recommendation act", "release", "hold_recommended", "no_grant", nil, "unknown", "scope_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := watchClearanceDecision{
				Action: tc.action, Outcome: tc.outcome, Reason: tc.reason, Evidence: tc.evidence,
				Setter: &dispatchHoldSetter{Subject: "private setter"}, Reciprocity: []uuid.UUID{uuid.New()},
				EpisodeSetSequence: 52, EpisodeClearanceID: "private episode", OverlapKey: "private key",
			}
			got := watchClearanceAdvisory(d)
			if got.Action != "none" || got.Setter != nil || got.EpisodeSetSequence != 0 || got.EpisodeClearanceID != "" ||
				got.OverlapKey != "" || len(got.Reciprocity) != 0 || slices.Contains(got.Evidence, "private/path.go") {
				t.Fatalf("unsafe advisory decision %+v", got)
			}
			row := watchClearanceAnsweredFrom(uuid.New(), "plan_submitted", "", 3, watchClearancePairs{}, got, watchClearanceCommitResult{})
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			if row.Outcome != tc.wantOutcome || row.Reason != tc.wantReason || strings.Contains(string(raw), "private") {
				t.Fatalf("answer %q/%q, want %q/%q (row %s)", row.Outcome, row.Reason, tc.wantOutcome, tc.wantReason, raw)
			}
		})
	}

	t.Run("wire diagnostics", func(t *testing.T) {
		subject, code, docs, stale, excluded := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		first, last := uuid.UUID{1}, uuid.UUID{2}
		pairs := watchClearancePairs{Pairs: []watchClearancePair{
			{RunID: code, Class: "code", Paths: []string{"private.go", "private_test.go"}},
			{RunID: docs, Class: "docs_only", Paths: []string{"private.md"}},
		}}.finish()
		d := watchClearanceAdvisory(watchClearanceDecision{
			Action: "none", Outcome: "unknown", Reason: "private error", OverlapKey: "private digest",
			Evidence: []string{"scope_read_failed", "private error", "plan_absent", "plan_absent"},
			Targets:  []uuid.UUID{last, first, last}, StaleTargets: []uuid.UUID{stale}, ExcludedTargets: []uuid.UUID{excluded},
			Overflow: 2, UntenantedPeers: 1,
		})
		row := watchClearanceAnsweredFrom(subject, "scope_amendment_pending", "amd-1", 7, pairs, d, watchClearanceCommitResult{})
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf(`{"run_id":"%s","trigger":"scope_amendment_pending","amendment_id":"amd-1",
			"outcome":"unknown","reason":"plan_absent","evidence":["plan_absent","scope_read_failed"],
			"code_overlaps":[{"run_id":"%s","path_count":2}],"docs_only_overlaps":[{"run_id":"%s","path_count":1}],
			"live_targets":["%s","%s"],"stale_targets":["%s"],"excluded_targets":["%s"],
			"overflow":2,"untenanted_peers":1,"seat_generation":7}`, subject, code, docs, first, last, stale, excluded)
		if !jsonValueEqual(t, raw, []byte(want)) {
			t.Fatalf("advisory wire = %s, want %s", raw, want)
		}
	})
}
