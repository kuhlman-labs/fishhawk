package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

// This file is the E31.10 capstone cross-boundary seam test (#1538, per the
// #618→#624 lesson): the per-slice unit tests (acceptance_precheck_test.go,
// acceptance_test.go, acceptance_stats_test.go) each prove ONE layer against an
// isolated fake and none crosses a slice boundary, so a payload-shape or
// spec-shape DRIFT between the writers (precheck, orchestrator dispatch, ship
// handler + inline triage) and the readers (the living-anchor renderer, the
// triage classifier's plan-provenance join) would pass every unit test yet
// break in production.
//
// It drives the WHOLE acceptance seam over ONE shared in-memory audit store —
// wired into every writer AND every reader — starting from the COMMITTED
// workflow-v1 example (../../../docs/spec/examples/workflow-v1-acceptance.yaml),
// which it spec.Parse()s and builds the run from. That path welds the example's
// schema+semantic validity to this suite (there is no standalone
// example-validation harness): a schema-invalid or drifted example fails the
// test, satisfying binding condition (b) — the example and the seam cannot
// silently drift apart.

const acceptanceExampleRelPath = "../../../docs/spec/examples/workflow-v1-acceptance.yaml"

// readAcceptanceExampleSpec reads and parses the committed workflow-v1
// acceptance example. spec.ParseBytes runs the semantic validator (the
// type↔executor↔constraint↔artifact↔egress bindings), so a call that returns no
// error is proof the committed stanza the operator hand-applies is valid.
func readAcceptanceExampleSpec(t *testing.T) ([]byte, *spec.Spec) {
	t.Helper()
	raw, err := os.ReadFile(acceptanceExampleRelPath)
	if err != nil {
		t.Fatalf("read committed acceptance example %s: %v", acceptanceExampleRelPath, err)
	}
	parsed, err := spec.ParseBytes(raw)
	if err != nil {
		t.Fatalf("spec.ParseBytes(committed example): %v", err)
	}
	return raw, parsed
}

// exampleAcceptanceSeam bundles the fakes + ids of an example-derived run whose
// plan/implement/review stages are succeeded, its approved plan artifact
// (ac-create explicit, ac-list inferred) is seeded, and its acceptance stage is
// in acceptanceState. It is the shared scaffolding for the happy-path and
// failure-mode legs — ONE promptRunRepo (permissive transitions, the fake the
// triage tests drive) and ONE auditFake threaded through every leg.
type exampleAcceptanceSeam struct {
	s                                                  *Server
	rr                                                 *promptRunRepo
	ar                                                 *fakeArtifactRepo
	au                                                 *auditFake
	sf                                                 *signingFake
	runID, planID, implementID, reviewID, acceptanceID uuid.UUID
	priv                                               ed25519.PrivateKey
}

// buildExampleAcceptanceSeam wires the run from the COMMITTED example spec: the
// run's WorkflowSpec is the example bytes, so runAcceptancePrecheck's
// resolveAcceptanceStage and the whole dispatch path see the genuine parsed
// spec, not a hand-rolled fixture.
func buildExampleAcceptanceSeam(t *testing.T, exampleBytes []byte, acceptanceState run.StageState) *exampleAcceptanceSeam {
	t.Helper()
	runID := uuid.New()
	planID, implementID, reviewID, acceptanceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	rr := newPromptRunRepo()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()

	rr.getRuns[runID] = &run.Run{
		ID: runID, Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change",
		State: run.StateRunning, WorkflowSpec: exampleBytes,
	}
	planStage := &run.Stage{ID: planID, RunID: runID, Sequence: 1, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded}
	implementStage := &run.Stage{ID: implementID, RunID: runID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded}
	reviewStage := &run.Stage{ID: reviewID, RunID: runID, Sequence: 3, Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded}
	acceptanceStage := &run.Stage{ID: acceptanceID, RunID: runID, Sequence: 4, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: acceptanceState}
	for _, st := range []*run.Stage{planStage, implementStage, reviewStage, acceptanceStage} {
		rr.getStages[st.ID] = st
	}
	// Share the SAME pointers between getStages and stagesByRunID so a
	// TransitionStage mutation is visible to the orchestrator's/triage's
	// ListStagesForRun walk.
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage, implementStage, reviewStage, acceptanceStage}}

	v := "standard_v1"
	ar.all = append(ar.all, &artifact.Artifact{
		ID: uuid.New(), StageID: planID, Kind: artifact.KindPlan,
		SchemaVersion: &v, Content: acceptancePlanArtifactContent(t), CreatedAt: time.Now().UTC(),
	})

	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: ar, AuditRepo: au})
	priv, _ := sf.issue(t, runID)
	return &exampleAcceptanceSeam{s: s, rr: rr, ar: ar, au: au, sf: sf, runID: runID, planID: planID, implementID: implementID, reviewID: reviewID, acceptanceID: acceptanceID, priv: priv}
}

// TestAcceptanceExample_ParsesAndCarriesEveryMinor welds the committed example
// to the suite: it must parse (schema + semantic validator) AND exercise every
// v1 acceptance minor — the acceptance stage type (v1.1), the acceptance
// produces artifact (v1.2), and the egress allowance (v1.3) — so a future
// example edit that drops one, or a schema change that invalidates the stanza,
// fails here.
func TestAcceptanceExample_ParsesAndCarriesEveryMinor(t *testing.T) {
	_, parsed := readAcceptanceExampleSpec(t)

	if parsed.Version != "1.3" {
		t.Errorf("example version = %q, want 1.3 (must exercise the v1.3 egress minor)", parsed.Version)
	}
	wf, ok := parsed.Workflows["feature_change"]
	if !ok {
		t.Fatalf("example missing the feature_change workflow; got %v", keysOfWorkflows(parsed))
	}
	var acc *spec.Stage
	for i := range wf.Stages {
		if wf.Stages[i].Type == spec.StageTypeAcceptance {
			acc = &wf.Stages[i]
			break
		}
	}
	if acc == nil {
		t.Fatal("example has no acceptance stage — the operator companion stanza is missing")
	}
	// v1.1: acceptance rides the agent executor branch (never delegate).
	if acc.Executor.Agent == "" {
		t.Errorf("acceptance stage must use an agent executor; got %+v", acc.Executor)
	}
	// v1.3: the egress allowance (the single customer-declared allow-list slot).
	if acc.Egress == nil || len(acc.Egress.TargetHosts) == 0 {
		t.Errorf("acceptance stage must declare egress.target_hosts (v1.3); got %+v", acc.Egress)
	}
	// v1.2: the acceptance produces artifact.
	hasAcceptanceArtifact := false
	for _, p := range acc.Produces {
		if string(p.Artifact) == "acceptance" {
			hasAcceptanceArtifact = true
		}
	}
	if !hasAcceptanceArtifact {
		t.Errorf("acceptance stage must declare produces: acceptance (v1.2); got %+v", acc.Produces)
	}
}

func keysOfWorkflows(s *spec.Spec) []string {
	out := make([]string, 0, len(s.Workflows))
	for k := range s.Workflows {
		out = append(out, k)
	}
	return out
}

// TestAcceptanceSeam_ExampleDrivenHappyPath drives the full pass path over one
// shared audit store from the committed example: spec parse → plan
// acceptance-criteria pre-check → orchestrator dispatch emit → runner-shaped
// signed passed verdict → outcome ingest → living-anchor render.
func TestAcceptanceSeam_ExampleDrivenHappyPath(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStatePending)
	ctx := context.Background()

	// 1) Plan pre-check off the example-declared acceptance stage. The plan
	//    carries two well-formed blocking criteria (ac-create explicit /
	//    ac-list inferred), so the entry is checked-and-clean (empty findings).
	if got := seam.s.runAcceptancePrecheck(ctx, seam.runID, seam.planID, acceptancePlanArtifactContent(t)); got == nil {
		t.Fatal("precheck returned nil despite an example-declared acceptance stage")
	}
	pre := lastAcceptancePrecheckEntry(t, seam.au)
	if pre.CriteriaCount != 2 || pre.BlockingCount != 2 {
		t.Errorf("precheck counts = criteria %d / blocking %d, want 2 / 2", pre.CriteriaCount, pre.BlockingCount)
	}
	if len(pre.Findings) != 0 {
		t.Errorf("precheck findings = %+v, want empty (checked-and-clean)", pre.Findings)
	}

	// 1b) The run reported a head when its PR opened — the ordinary lineage a
	//     dispatched acceptance stage validates against. Without it
	//     acceptanceValidatedHeadSHA resolves "" and the #3091 unbound-head clamp
	//     records `undecidable`, which is correct for a genuinely unbound ship but
	//     not what this happy-path seam is about. Sequence 0 matches the auditFake's
	//     appended-entry sequence, so it sits at-or-before the dispatch anchor
	//     emitted in step 2.
	seedHeadEntry(seam.au, seam.runID, nil, "pull_request_opened", 0,
		map[string]any{"head_sha": "seamvalidatedhead"})

	// 2) Orchestrator advance dispatches the acceptance stage (nil GitHub → the
	//    workflow_dispatch is skipped but the transition + emit still happen).
	o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
	if _, err := o.Advance(ctx, seam.runID); err != nil {
		t.Fatalf("orchestrator advance to acceptance: %v", err)
	}
	if n := countByCategory(seam.au, CategoryAcceptanceDispatched); n != 1 {
		t.Fatalf("acceptance_dispatched entries = %d, want 1", n)
	}
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStateDispatched {
		t.Errorf("acceptance stage state after advance = %q, want dispatched", got)
	}

	// 3) The runner ran; ship a signed, passed, runner-wire-shape verdict.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	body, err := json.Marshal(acceptanceBody{
		Verdict: "passed",
		Criteria: critRaw(
			acceptanceCriterionResult{ID: "ac-create", Result: "passed", Observed: "201 returned"},
			acceptanceCriterionResult{ID: "ac-list", Result: "passed"},
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship passed verdict status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if len(seam.ar.all) != 2 { // plan artifact + acceptance artifact
		t.Fatalf("artifacts = %d, want 2 (plan + acceptance)", len(seam.ar.all))
	}
	if got := seam.ar.all[1].Kind; got != artifact.KindAcceptance {
		t.Errorf("shipped artifact Kind = %q, want acceptance", got)
	}
	if n := countByCategory(seam.au, CategoryAcceptanceOutcomeRecorded); n != 1 {
		t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
	}
	// A passed verdict triages nothing.
	if n := countAppendedByCategory(seam.au, CategoryAcceptanceTriageDecided); n != 0 {
		t.Errorf("acceptance_triage_decided entries = %d, want 0 on a passed verdict", n)
	}

	// 4) Living-anchor render reads the SAME store and surfaces the outcome.
	entries, _ := seam.au.ListForRun(ctx, seam.runID)
	rendered := issuecomment.RenderStatusBody(seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID], entries, "https://x", time.Now())
	if !strings.Contains(rendered, "Acceptance recorded — accepted (2/2 criteria passed)") {
		t.Errorf("status body missing acceptance outcome line:\n%s", rendered)
	}
}

// TestAcceptanceSeam_NotesCrossesSeam is a7 (#1567): a notes-carrying verdict
// crosses the full wire→domain→persist seam — HTTP ship → validate → artifact
// persist → acceptance_outcome_recorded audit — with the free-text overflow
// field stored verbatim rather than failing closed at the DisallowUnknownFields
// decode.
func TestAcceptanceSeam_NotesCrossesSeam(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	const notes = "preview took ~40s to boot; all criteria passed once up"
	body, err := json.Marshal(acceptanceBody{
		Verdict: "passed",
		Criteria: critRaw(
			acceptanceCriterionResult{ID: "ac-create", Result: "passed", Observed: "201 returned"},
			acceptanceCriterionResult{ID: "ac-list", Result: "passed"},
		),
		Notes: notes,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship notes-carrying verdict status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if len(seam.ar.all) != 2 { // plan artifact + acceptance artifact
		t.Fatalf("artifacts = %d, want 2 (plan + acceptance)", len(seam.ar.all))
	}
	if stored := string(seam.ar.all[1].Content); !strings.Contains(stored, `"notes":"`+notes+`"`) {
		t.Errorf("persisted acceptance artifact missing notes verbatim:\n%s", stored)
	}
	if n := countByCategory(seam.au, CategoryAcceptanceOutcomeRecorded); n != 1 {
		t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
	}
}

// TestAcceptanceSeam_LegacyShapesCoerceAcrossSeam is the #1574-class capstone:
// a verdict carrying BOTH historical field-shape variants — a string-valued
// object-map evidence_hashes AND a schemeless host:port target_url — crosses
// the full HTTP ship → validate/coerce → artifact persist → outcome-audit
// seam and returns 201 (rather than failing closed at the decode as it did for
// 7 of 10 historical acceptance runs). The single acceptance_outcome_recorded
// entry records the coerced http:// target_url and the sorted evidence_hashes
// slice — proof the coercion is what durably lands, not the raw legacy shape.
func TestAcceptanceSeam_LegacyShapesCoerceAcrossSeam(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)
	ctx := context.Background()

	// Both legacy shapes in one body: object-map evidence_hashes + schemeless
	// target_url. Built as raw bytes (not via json.Marshal of acceptanceBody)
	// so the object-map shape survives to the decoder.
	body := []byte(`{"verdict":"passed",` +
		`"criteria":[{"id":"ac-create","result":"passed","observed":"201 returned"},{"id":"ac-list","result":"passed"}],` +
		`"target_url":"localhost:8090",` +
		`"evidence_hashes":{"shot":"sha256:bb","log":"sha256:aa","trace":"sha256:cc"}}`)

	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship legacy-shape verdict status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if n := countByCategory(seam.au, CategoryAcceptanceOutcomeRecorded); n != 1 {
		t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
	}

	// The recorded outcome carries the coerced shapes.
	var payload []byte
	seam.au.mu.Lock()
	for _, e := range seam.au.appended {
		if e.Category == CategoryAcceptanceOutcomeRecorded {
			payload = e.Payload
		}
	}
	seam.au.mu.Unlock()
	if payload == nil {
		t.Fatal("no acceptance_outcome_recorded payload found")
	}
	var got struct {
		TargetURL      string   `json:"target_url"`
		EvidenceHashes []string `json:"evidence_hashes"`
	}
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("decode outcome payload: %v", err)
	}
	if got.TargetURL != "http://localhost:8090" {
		t.Errorf("recorded target_url = %q, want the coerced http://localhost:8090", got.TargetURL)
	}
	if want := []string{"sha256:aa", "sha256:bb", "sha256:cc"}; !reflectDeepEqualStrings(got.EvidenceHashes, want) {
		t.Errorf("recorded evidence_hashes = %v, want the sorted slice %v", got.EvidenceHashes, want)
	}
	_ = ctx
}

// TestAcceptanceSeam_ObjectKeyedCriteriaCoerceAcrossSeam is the E38.1 binding-
// condition e2e (#1655, the third #1574-class shape variant): a verdict whose
// `criteria` field is a JSON OBJECT keyed by criterion id crosses the full HTTP
// ship → decode → validate/coerce → handler → outcome-record + triage seam and
// is ACCEPTED (201, not a category-B 400). It proves the object-keyed shape
// survives end-to-end exactly as #1646's target_url/evidence_hashes coercions
// did:
//   - the acceptance_outcome_recorded outcome reflects the coerced FLAT-ARRAY
//     form — its criteria tally counts BOTH folded criteria; and
//   - each object key folded into an element id, deterministically SORTED — the
//     class-1 triage decision's criterion_ids echo the two folded ids in sorted
//     order (a before b) even though the body lists them b-before-a. (Folding is
//     load-bearing: an unfolded element would carry an empty id and validate()
//     would 400 it category-B, so reaching 201 with both ids present is itself
//     proof each key folded into a valid element.)
func TestAcceptanceSeam_ObjectKeyedCriteriaCoerceAcrossSeam(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	// Object-keyed criteria with the distinctive ids, keys deliberately out of
	// sorted order (b before a) so the sort is observable. failure_mode=error
	// routes to class-1 triage, whose criterion_ids echo the folded, sorted ids.
	body := []byte(`{"verdict":"failed","failure_mode":"error","criteria":{` +
		`"e2e-obj-crit-b":{"result":"failed","observed":"500 on b"},` +
		`"e2e-obj-crit-a":{"result":"failed","observed":"500 on a"}}}`)

	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship object-keyed criteria status = %d, want 201 (accepted, not category-B):\n%s", w.Code, w.Body.String())
	}

	// (2a) The acceptance_outcome_recorded outcome reflects the coerced flat-array
	//      form — the tally counts BOTH folded criteria.
	if n := countByCategory(seam.au, CategoryAcceptanceOutcomeRecorded); n != 1 {
		t.Fatalf("acceptance_outcome_recorded entries = %d, want 1", n)
	}
	outcome := findAppendedByCategory(t, seam.au, CategoryAcceptanceOutcomeRecorded)
	for _, want := range []string{`"verdict":"failed"`, `"outcome":"rejected"`, `"criteria_failed":2`, `"criteria_total":2`} {
		if !strings.Contains(string(outcome.Payload), want) {
			t.Errorf("outcome payload missing %s:\n%s", want, outcome.Payload)
		}
	}

	// (2b) Each object key folded into an element id AND the flat array is
	//      deterministically sorted: the class-1 triage decision records the two
	//      folded ids in sorted order (a before b, despite b-before-a in the body).
	payload := triagePayload(t, seam.au)
	if !strings.Contains(payload, `"criterion_ids":["e2e-obj-crit-a","e2e-obj-crit-b"]`) {
		t.Errorf("triage criterion_ids must be the folded, deterministically sorted ids [a,b]:\n%s", payload)
	}
	for _, want := range []string{`"class":"1"`, `"disposition":"fixup_dispatched"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("triage payload missing %s:\n%s", want, payload)
		}
	}
}

// TestAcceptanceSeam_OutOfScopeZeroCriteria_AutoTerminal is the E38.3 (#1657)
// cross-boundary capstone: it crosses the orchestrator state machine → the audit
// store → the audit-completeness rule engine — the seam the per-layer units
// (plan predicate, orchestrator advance, auditcomplete rule, next_actions) cannot
// cover alone. The orchestrator auto-terminates an out_of_scope / zero-criteria
// acceptance stage and emits the skip marker; auditcomplete.Compute reads that
// marker from the SAME store and exempts the traceless acceptance stage, reaching
// StatePass. Both legs carry a negative control proving the behavior is gated
// (criteria present → still dispatched; no marker → still trace_missing).
//
// It uses the functional orchestratorRepo (real TransitionStage/TransitionRun so
// the run can reach succeeded) + the hash-chaining auditCompleteAuditFake (so
// verifyChain accepts the store — the promptRunRepo/auditFake seam used by the
// happy-path legs above cannot reach StatePass) + a fakeArtifactRepo holding the
// approved plan.
func TestAcceptanceSeam_OutOfScopeZeroCriteria_AutoTerminal(t *testing.T) {
	ctx := context.Background()

	// build seeds a plan(succ)+implement(succ)+review(succ)+acceptance(pending)
	// run with the approved plan artifact under the plan stage.
	build := func(t *testing.T, planJSON string) (runID, implID, accID uuid.UUID, rr *orchestratorRepo, ar *fakeArtifactRepo, au *auditCompleteAuditFake) {
		t.Helper()
		rr = newOrchestratorRepo()
		r := rr.seedRun()
		planS := rr.seedStage(r.ID, 0, run.StageStateSucceeded)
		planS.Type = run.StageTypePlan
		impl := rr.seedStage(r.ID, 1, run.StageStateSucceeded)
		impl.Type = run.StageTypeImplement
		rev := rr.seedStage(r.ID, 2, run.StageStateSucceeded)
		rev.Type = run.StageTypeReview
		acc := rr.seedStage(r.ID, 3, run.StageStatePending)
		acc.Type = run.StageTypeAcceptance

		ar = newFakeArtifactRepo()
		v := "standard_v1"
		ar.all = append(ar.all, &artifact.Artifact{
			ID: uuid.New(), StageID: planS.ID, Kind: artifact.KindPlan,
			SchemaVersion: &v, Content: json.RawMessage(planJSON), CreatedAt: time.Now().UTC(),
		})
		au = newAuditCompleteAuditFake()
		return r.ID, impl.ID, acc.ID, rr, ar, au
	}
	countCat := func(t *testing.T, au *auditCompleteAuditFake, runID uuid.UUID, cat string) int {
		t.Helper()
		es, err := au.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			t.Fatalf("ListForRunByCategory: %v", err)
		}
		return len(es)
	}
	seedTraceEvidence := func(t *testing.T, au *auditCompleteAuditFake, ar *fakeArtifactRepo, runID, planID, implID uuid.UUID) {
		t.Helper()
		au.appendTrace(t, runID, planID, "raw")
		au.appendTrace(t, runID, planID, "redacted")
		au.appendTrace(t, runID, implID, "raw")
		au.appendTrace(t, runID, implID, "redacted")
		ar.all = append(ar.all, &artifact.Artifact{
			ID: uuid.New(), StageID: implID, Kind: artifact.KindPullRequest,
			Content: json.RawMessage(`{}`), CreatedAt: time.Now().UTC(),
		})
	}

	const skipPlan = `{"plan_version":"standard_v1","summary":"x","verification":{"test_strategy":"unit","rollback_plan":"revert","out_of_scope":["deletion deferred to a follow-up"]}}`
	const criteriaPlan = `{"plan_version":"standard_v1","summary":"x","verification":{"test_strategy":"unit","rollback_plan":"revert","out_of_scope":["deletion deferred"],"acceptance_criteria":[{"id":"ac-1","statement":"POST returns 201","source":"explicit","source_ref":"#1","blocking":true}]}}`

	// --- Orchestrator leg: the skip path drives acceptance → succeeded and the
	//     run → succeeded, emitting the skip marker (and NO acceptance_dispatched).
	runID, implID, accID, rr, ar, au := build(t, skipPlan)
	o := &orchestrator.Orchestrator{Runs: rr, Audit: au, Artifacts: ar}
	out, err := o.Advance(ctx, runID)
	if err != nil {
		t.Fatalf("advance (skip): %v", err)
	}
	if out != orchestrator.OutcomeRunCompleted {
		t.Errorf("advance outcome = %q, want run_completed", out)
	}
	if got := rr.stagesByID[accID].State; got != run.StageStateSucceeded {
		t.Errorf("acceptance stage state = %q, want succeeded (auto-terminated, NOT dispatched)", got)
	}
	if got := rr.runs[runID].State; got != run.StateSucceeded {
		t.Errorf("run state = %q, want succeeded", got)
	}
	if n := countCat(t, au, runID, CategoryAcceptanceSkippedOutOfScope); n != 1 {
		t.Fatalf("acceptance_skipped_out_of_scope entries = %d, want 1", n)
	}
	if n := countCat(t, au, runID, CategoryAcceptanceDispatched); n != 0 {
		t.Errorf("acceptance_dispatched entries = %d, want 0 on the skip path", n)
	}

	// --- Server-gate leg (E38.3 / #1877): acceptanceGateState classifies the
	//     REAL orchestrator-written skip marker as merge-eligible, crossing the
	//     orchestrator-write -> server-gate-read boundary the unit tables fake.
	//     A synthetic run row carries the acceptance-declaring spec so
	//     resolveAcceptanceStageSpec's off-switch is satisfied; the gate reads the
	//     marker from the SAME audit store the orchestrator wrote to (au).
	gateSrv := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
	gateRun := &run.Run{ID: runID, WorkflowID: "feature_change", WorkflowSpec: specWithAcceptanceStage, State: run.StateSucceeded}
	gateStages := []*run.Stage{{ID: accID, RunID: runID, Type: run.StageTypeAcceptance, State: run.StageStateSucceeded}}
	gotGate, gerr := gateSrv.acceptanceGateState(ctx, gateRun, gateStages)
	if gerr != nil {
		t.Fatalf("acceptanceGateState (skip marker): %v", gerr)
	}
	if gotGate != acceptanceGateSkippedOutOfScope {
		t.Errorf("acceptanceGateState = %q, want %q (the real orchestrator skip marker is merge-eligible)", gotGate, acceptanceGateSkippedOutOfScope)
	}

	// --- Orchestrator control: a plan with a blocking criterion still DISPATCHES
	//     the acceptance stage (predicate false → operator-dispatched path).
	cRunID, _, cAccID, cRR, cAR, cAU := build(t, criteriaPlan)
	cO := &orchestrator.Orchestrator{Runs: cRR, Audit: cAU, Artifacts: cAR}
	if _, err := cO.Advance(ctx, cRunID); err != nil {
		t.Fatalf("advance (control): %v", err)
	}
	if got := cRR.stagesByID[cAccID].State; got != run.StageStateDispatched {
		t.Errorf("control acceptance stage state = %q, want dispatched (a criterion is present)", got)
	}
	if n := countCat(t, cAU, cRunID, CategoryAcceptanceDispatched); n != 1 {
		t.Errorf("control acceptance_dispatched entries = %d, want 1", n)
	}
	if n := countCat(t, cAU, cRunID, CategoryAcceptanceSkippedOutOfScope); n != 0 {
		t.Errorf("control acceptance_skipped_out_of_scope entries = %d, want 0", n)
	}

	// --- auditcomplete leg: seed the plan+implement trace evidence + the PR
	//     artifact, then Compute over the SAME store the orchestrator wrote the
	//     skip marker to. StatePass despite the acceptance stage having no trace.
	planStageID := rr.stagesByRunID[runID][0].ID
	seedTraceEvidence(t, au, ar, runID, planStageID, implID)
	state, missing, err := auditcomplete.Compute(ctx, runID, auditcomplete.Deps{Runs: rr, Artifacts: ar, Audit: au})
	if err != nil {
		t.Fatalf("auditcomplete.Compute (skip): %v", err)
	}
	if state != stagecheck.StatePass {
		t.Fatalf("auditcomplete state = %s, want pass (the skip marker exempts the traceless acceptance stage); missing=%+v", state, missing)
	}

	// --- auditcomplete control: the identical run WITHOUT the skip marker still
	//     fails trace_missing for the traceless acceptance stage (marker-gated,
	//     not blanket).
	ctrlRunID, ctrlImplID, ctrlAccID, ctrlRR, ctrlAR, ctrlAU := build(t, skipPlan)
	ctrlRR.stagesByID[ctrlAccID].State = run.StageStateSucceeded // succeeded, but NO skip marker emitted
	ctrlPlanID := ctrlRR.stagesByRunID[ctrlRunID][0].ID
	seedTraceEvidence(t, ctrlAU, ctrlAR, ctrlRunID, ctrlPlanID, ctrlImplID)
	cState, cMissing, err := auditcomplete.Compute(ctx, ctrlRunID, auditcomplete.Deps{Runs: ctrlRR, Artifacts: ctrlAR, Audit: ctrlAU})
	if err != nil {
		t.Fatalf("auditcomplete.Compute (control): %v", err)
	}
	if cState != stagecheck.StateFail {
		t.Fatalf("auditcomplete control state = %s, want fail (an unmarked acceptance stage still needs its trace); missing=%+v", cState, cMissing)
	}
	sawAcceptanceTraceMiss := false
	for _, m := range cMissing {
		if m.Kind == auditcomplete.MissingTrace && strings.Contains(m.Detail, "acceptance") {
			sawAcceptanceTraceMiss = true
		}
	}
	if !sawAcceptanceTraceMiss {
		t.Errorf("want a trace_missing item naming the acceptance stage; got %+v", cMissing)
	}
}

// reflectDeepEqualStrings is a tiny local slice-equality helper (the
// integration file avoids a reflect import for one assertion).
func reflectDeepEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAcceptanceSeam_Class1Error_FixupAndAnchor: a failed{error} verdict
// re-opens implement+review+acceptance to pending (class 1 → fixup_dispatched)
// and the triage decision anchor-renders from the shared store.
func TestAcceptanceSeam_Class1Error_FixupAndAnchor(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body := failedAcceptanceBytes(t, "error", []acceptanceCriterionResult{
		{ID: "ac-create", Result: "failed", Observed: "500 returned", Expected: "201 returned"},
	})
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	for name, id := range map[string]uuid.UUID{"implement": seam.implementID, "review": seam.reviewID, "acceptance": seam.acceptanceID} {
		if got := seam.rr.getStages[id].State; got != run.StageStatePending {
			t.Errorf("%s state = %q, want pending (class-1 fix-up reopen)", name, got)
		}
	}
	payload := triagePayload(t, seam.au)
	for _, want := range []string{`"class":"1"`, `"disposition":"fixup_dispatched"`, `"failure_mode":"error"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("triage payload missing %s:\n%s", want, payload)
		}
	}
	if n := countAppendedByCategory(seam.au, CategoryStageFixupTriggered); n != 1 {
		t.Errorf("stage_fixup_triggered entries = %d, want 1", n)
	}

	// The triage decision renders on the living anchor.
	entries, _ := seam.au.ListForRun(context.Background(), seam.runID)
	rendered := issuecomment.RenderStatusBody(seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID], entries, "https://x", time.Now())
	if !strings.Contains(rendered, "Acceptance triage — class-1: fixup_dispatched") {
		t.Errorf("status body missing acceptance triage line:\n%s", rendered)
	}
}

// TestAcceptanceSeam_Class2Skip_ReopensAcceptance: a no-failed-but-skipped
// (flake) verdict REOPENS the succeeded acceptance stage (class 2 →
// retry_dispatched) without touching implement/review.
func TestAcceptanceSeam_Class2Skip_ReopensAcceptance(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body := failedAcceptanceBytes(t, "assertion_fail", []acceptanceCriterionResult{
		{ID: "ac-create", Result: "passed"},
		{ID: "ac-list", Result: "skipped"},
	})
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStatePending {
		t.Errorf("acceptance state = %q, want pending (class-2 reopen)", got)
	}
	if got := seam.rr.getStages[seam.implementID].State; got != run.StageStateSucceeded {
		t.Errorf("implement state = %q, want unchanged (succeeded)", got)
	}
	if got := seam.rr.getStages[seam.reviewID].State; got != run.StageStateSucceeded {
		t.Errorf("review state = %q, want unchanged (succeeded)", got)
	}
	if n := countAppendedByCategory(seam.au, CategoryStageFixupTriggered); n != 0 {
		t.Errorf("stage_fixup_triggered entries = %d, want 0 (class-2 is a reopen, not a fixup)", n)
	}
	payload := triagePayload(t, seam.au)
	for _, want := range []string{`"class":"2"`, `"disposition":"retry_dispatched"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("triage payload missing %s:\n%s", want, payload)
		}
	}
}

// TestAcceptanceSeam_Class5_ExternallyUnvalidatable_Terminal is the #1671
// end-to-end done-means, crossing ship→classify→route→stage-state: an all-skip
// verdict whose every skip carries expectation_basis leaves the acceptance
// stage terminal/succeeded (no re-open, no re-dispatch) and writes an
// acceptance_triage_decided entry with disposition externally_unvalidatable_paged
// and class "5" — proving the merge gate is no longer wedged by a futile
// class-2 retry loop and fishhawk_audit_complete can clear.
func TestAcceptanceSeam_Class5_ExternallyUnvalidatable_Terminal(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body := failedAcceptanceBytes(t, "assertion_fail", []acceptanceCriterionResult{
		{ID: "ac-create", Result: "skipped", ExpectationBasis: "closing the issue needs GitHub; the egress sandbox is default-deny"},
		{ID: "ac-list", Result: "skipped", ExpectationBasis: "webhook trigger unreachable from the localhost preview"},
	})
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// The stage stays terminal/succeeded — NOT re-opened to pending. This is
	// the anti-wedge regression: fishhawk_audit_complete can clear.
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStateSucceeded {
		t.Errorf("acceptance state = %q, want unchanged (succeeded) — class 5 must NOT re-open the stage", got)
	}
	for name, id := range map[string]uuid.UUID{"implement": seam.implementID, "review": seam.reviewID} {
		if got := seam.rr.getStages[id].State; got != run.StageStateSucceeded {
			t.Errorf("%s state = %q, want unchanged (succeeded)", name, got)
		}
	}
	if n := countAppendedByCategory(seam.au, CategoryStageFixupTriggered); n != 0 {
		t.Errorf("stage_fixup_triggered entries = %d, want 0 (no re-dispatch on class-5)", n)
	}
	payload := triagePayload(t, seam.au)
	for _, want := range []string{`"class":"5"`, `"disposition":"externally_unvalidatable_paged"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("triage payload missing %s:\n%s", want, payload)
		}
	}
}

// TestAcceptanceSeam_Class3Inferred_PagedWithPlanReviewMiss: a failed
// inferred-source criterion (ac-list) pages the human (class 3) with no state
// transition and joins the plan criterion's provenance into a plan_review_miss
// record — the plan→verdict provenance seam.
func TestAcceptanceSeam_Class3Inferred_PagedWithPlanReviewMiss(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body := failedAcceptanceBytes(t, "assertion_fail", []acceptanceCriterionResult{
		{ID: "ac-create", Result: "passed"},
		{ID: "ac-list", Result: "failed", Observed: "returned an unpaginated array",
			Expected: "a widget list", StepsTaken: "GET /widgets", ReproHandle: "curl $TARGET/widgets"},
	})
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// No stage transitioned (paged is a human hand-off, not auto-routing).
	for name, id := range map[string]uuid.UUID{"implement": seam.implementID, "review": seam.reviewID, "acceptance": seam.acceptanceID} {
		if got := seam.rr.getStages[id].State; got != run.StageStateSucceeded {
			t.Errorf("%s state = %q, want unchanged (succeeded) on a paged class-3", name, got)
		}
	}
	payload := triagePayload(t, seam.au)
	for _, want := range []string{`"class":"3"`, `"disposition":"paged"`, `"ac-list"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("triage payload missing %s:\n%s", want, payload)
		}
	}
	misses := decodePlanReviewMisses(t, payload)
	if len(misses) != 1 {
		t.Fatalf("plan_review_miss entries = %d, want 1", len(misses))
	}
	m := misses[0]
	// Plan-side provenance joined from the seeded plan artifact's ac-list.
	if m.CriterionID != "ac-list" || m.Source != "inferred" || m.Statement != "GET /widgets lists widgets" || m.Rationale != "listing implied" {
		t.Errorf("plan provenance not joined into the miss: %+v", m)
	}
	// Verdict-side observed behavior joined from the shipped criterion.
	if m.Observed != "returned an unpaginated array" || m.Result != "failed" {
		t.Errorf("verdict evidence not joined into the miss: %+v", m)
	}
}

// TestAcceptanceSeam_CriteriaLessBehavioralPlan_PrecheckFlags is the issue's
// "precheck blocks a criteria-less behavioral plan" done-means: a behavioral
// plan shipped with NO acceptance_criteria and empty out_of_scope surfaces a
// no_blocking_criterion finding first-and-high at the plan gate — driven off
// the SAME example-declared acceptance stage.
func TestAcceptanceSeam_CriteriaLessBehavioralPlan_PrecheckFlags(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStatePending)

	body := acceptancePlanBody(t, nil, nil) // no criteria, no out_of_scope
	got := seam.s.runAcceptancePrecheck(context.Background(), seam.runID, seam.planID, body)
	if got == nil {
		t.Fatal("precheck returned nil despite an example-declared acceptance stage")
	}
	entry := lastAcceptancePrecheckEntry(t, seam.au)
	if hasAcceptanceFinding(entry, acceptanceRuleNoBlockingCriterion) == nil {
		t.Fatalf("want a no_blocking_criterion finding for a criteria-less behavioral plan; got %+v", entry.Findings)
	}
}

// --- acceptance arbitration cross-boundary walk (E66.37 / #2474) ------------

// seqAuditRepo stamps a MONOTONIC sequence on every appended entry. The shared
// auditFake rebuilds entries on read without one, so every appended row reads
// back at sequence 0 — which would make the arbitration's outcome_sequence
// binding vacuous and hide the invalidation this walk exists to prove. The
// wrapper is deliberately thin: it delegates all writes to the underlying fake
// (so triagePayload / countAppendedByCategory keep working) and only re-derives
// the read projection with sequences attached.
//
// Lock order is r.mu → auditFake.mu everywhere, so the wrapper cannot deadlock
// against the fake it wraps.
type seqAuditRepo struct {
	*auditFake
	mu   sync.Mutex
	next int64
	seqs []int64 // seqs[i] is the sequence assigned to auditFake.appended[i]
}

func newSeqAuditRepo(au *auditFake) *seqAuditRepo { return &seqAuditRepo{auditFake: au, next: 1000} }

func (r *seqAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, err := r.auditFake.AppendChained(ctx, p)
	if err != nil {
		return nil, err
	}
	r.next++
	r.seqs = append(r.seqs, r.next)
	e.Sequence = r.next
	return e, nil
}

func (r *seqAuditRepo) entriesFor(runID uuid.UUID) []*audit.Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auditFake.mu.Lock()
	defer r.auditFake.mu.Unlock()
	var out []*audit.Entry
	for _, e := range r.seeded {
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	for i := range r.appended {
		ap := r.appended[i]
		if ap.RunID != runID {
			continue
		}
		rid := ap.RunID
		seq := int64(0)
		if i < len(r.seqs) {
			seq = r.seqs[i]
		}
		out = append(out, &audit.Entry{
			RunID: &rid, StageID: ap.StageID, Timestamp: ap.Timestamp,
			Category: ap.Category, Payload: ap.Payload, Sequence: seq,
		})
	}
	return out
}

func (r *seqAuditRepo) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	return r.entriesFor(runID), nil
}

func (r *seqAuditRepo) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range r.entriesFor(runID) {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

// arbitrationSeamServer rebuilds the seam's Server with a merge seam wired and
// the sequencing audit repo in place, and gives the run a PR so the merge verb
// has something to queue. Every repo except the audit projection is shared with
// the seam, so one store carries the whole walk.
func arbitrationSeamServer(t *testing.T, seam *exampleAcceptanceSeam) (*Server, *seqAuditRepo, *fakeMerger) {
	t.Helper()
	pr := "https://github.com/kuhlman-labs/fishhawk/pull/2474"
	seam.rr.getRuns[seam.runID].PullRequestURL = &pr
	sa := newSeqAuditRepo(seam.au)
	merger := &fakeMerger{}
	s := New(Config{
		Addr: "127.0.0.1:0", RunRepo: seam.rr, SigningRepo: seam.sf,
		ArtifactRepo: seam.ar, AuditRepo: sa, GateMerger: merger,
	})
	return s, sa, merger
}

// allSkipVerdictBytes builds a class-5 all-skip failed verdict. The optional
// marker makes a RE-shipped verdict content-hash-distinct so the ship handler
// takes the fresh-create path rather than its idempotent replay.
func allSkipVerdictBytes(t *testing.T, marker string) []byte {
	t.Helper()
	return failedAcceptanceBytes(t, "assertion_fail", []acceptanceCriterionResult{
		{ID: "ac-create", Result: "skipped", ExpectationBasis: "closing the issue needs GitHub; the egress sandbox is default-deny" + marker},
		{ID: "ac-list", Result: "skipped", ExpectationBasis: "webhook trigger unreachable from the localhost preview" + marker},
	})
}

// gateStateOf reads the acceptance gate exactly as the merge surfaces do.
func gateStateOf(t *testing.T, s *Server, seam *exampleAcceptanceSeam) string {
	t.Helper()
	runRow := seam.rr.getRuns[seam.runID]
	stages := seam.rr.stagesByRunID[seam.runID]
	state, err := s.acceptanceGateState(context.Background(), runRow, stages)
	if err != nil {
		t.Fatalf("acceptanceGateState: %v", err)
	}
	return state
}

// TestAcceptanceSeam_ArbitrationDischargesPagedTriageAndAdmitsMerge is the
// issue's DONE-MEANS walked end to end over one shared audit store, crossing
// ship → triage → gate → arbitration endpoint → merge endpoint:
//
//	class-5 all-skip verdict → externally_unvalidatable_paged →
//	gate acceptance_triage → POST /merge 409 acceptance_gate_not_passed →
//	POST /acceptance-arbitration 200 → gate acceptance_arbitrated →
//	POST /merge 200 with merge_verdict_recorded on the chain (the gate-less
//	twin; the gated example answers 409 forge_approval_required since
//	ADR-112, its seam having no forge to read approvals from).
//
// It fails on a no-op or partial implementation where each per-layer unit test
// would still pass, and it asserts the SHIPPED observable behavior — including
// the audit entry whose loss (to a hand-merge) is the whole reason #2474 exists.
func TestAcceptanceSeam_ArbitrationDischargesPagedTriageAndAdmitsMerge(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	// ADR-112 (#4619): the committed example's review stage declares an
	// approval gate, and this seam wires no GitHub client (an ungated ADR-090
	// D7 admit, so no verified head), so the in-lock forge-approval fold
	// fails closed on the post-arbitration merge. The gated walk pins that
	// refusal; the gate-less twin pins the arbitration-discharges-and-admits
	// path.
	t.Run("gated example refuses forge_approval_required", func(t *testing.T) {
		arbitrationDischargeWalk(t, exampleBytes, true)
	})
	t.Run("gate-less twin admits the merge", func(t *testing.T) {
		gate := "            from_stage: implement\n        gates:\n          - type: approval\n            approvers:\n              any_of: [founder]\n"
		if strings.Count(string(exampleBytes), gate) != 1 {
			t.Fatalf("the committed example's review approval gate moved; update the gate-less twin's strip")
		}
		gateless := []byte(strings.Replace(string(exampleBytes), gate, "            from_stage: implement\n", 1))
		arbitrationDischargeWalk(t, gateless, false)
	})
}

// arbitrationDischargeWalk is the arbitration walk on specBytes; gated says
// whether its review stage declares an approval gate (ADR-112 fold).
func arbitrationDischargeWalk(t *testing.T, specBytes []byte, gated bool) {
	t.Helper()
	seam := buildExampleAcceptanceSeam(t, specBytes, run.StageStateSucceeded)
	s, sa, merger := arbitrationSeamServer(t, seam)

	// #2536: this cross-boundary seam deliberately exercises the endpoint's
	// NON-CAPABLE FALLBACK leg. seqAuditRepo is an in-memory projection and does
	// not implement audit.AnchoredChainAppender, so the handler takes the prior
	// non-atomic re-read-then-append path — which is exactly what keeps this
	// walk (and the ~20 hand-written full-interface fakes elsewhere) working
	// without the capability being on audit.Repository. Asserted rather than
	// assumed: if a future change put the capability on the interface, this walk
	// would silently stop covering the fallback.
	if _, capable := audit.Repository(sa).(audit.AnchoredChainAppender); capable {
		t.Fatal("the in-memory seam repo now implements audit.AnchoredChainAppender; this walk no longer covers the handler's non-capable fallback leg")
	}

	w := shipAcceptanceRequest(t, s, seam.runID, seam.acceptanceID, seam.priv, allSkipVerdictBytes(t, ""), "")
	if w.Code != 201 {
		t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	payload := triagePayload(t, seam.au)
	for _, want := range []string{`"class":"5"`, `"disposition":"externally_unvalidatable_paged"`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("triage payload missing %s:\n%s", want, payload)
		}
	}
	if got := gateStateOf(t, s, seam); got != acceptanceGateTriage {
		t.Fatalf("gate = %q, want %q before arbitration", got, acceptanceGateTriage)
	}

	// The wedge this issue documents: the blessed merge verb refuses.
	blocked := postMergeRun(t, s, seam.runID, mergeRunRequest{Verdict: "ship it"}, withMergeOperator)
	if blocked.Code != 409 || !strings.Contains(blocked.Body.String(), "acceptance_gate_not_passed") {
		t.Fatalf("pre-arbitration merge = %d %s, want 409 acceptance_gate_not_passed", blocked.Code, blocked.Body.String())
	}
	if merger.called != 0 {
		t.Fatalf("merger called %d times before arbitration, want 0", merger.called)
	}

	// The discharge.
	arb := postArbitration(t, s, seam.runID,
		acceptanceArbitrationRequest{Reason: "every criterion needs an external trigger the sandbox cannot produce"},
		withMergeOperator)
	if arb.Code != 200 {
		t.Fatalf("arbitration status = %d, want 200:\n%s", arb.Code, arb.Body.String())
	}
	var arbResp acceptanceArbitrationResponse
	if err := json.Unmarshal(arb.Body.Bytes(), &arbResp); err != nil {
		t.Fatalf("unmarshal arbitration: %v", err)
	}
	if arbResp.OutcomeSequence == 0 {
		t.Fatal("outcome_sequence = 0 — the arbitration must BIND to a real recorded outcome")
	}
	if n := countAppendedByCategory(seam.au, CategoryAcceptanceTriageArbitrated); n != 1 {
		t.Fatalf("acceptance_triage_arbitrated entries = %d, want 1", n)
	}

	if got := gateStateOf(t, s, seam); got != acceptanceGateArbitrated {
		t.Fatalf("gate = %q, want %q after arbitration", got, acceptanceGateArbitrated)
	}

	merged := postMergeRun(t, s, seam.runID, mergeRunRequest{Verdict: "merging on an arbitrated acceptance failure"}, withMergeOperator)
	if gated {
		var env struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(merged.Body.Bytes(), &env)
		if merged.Code != 409 || env.Error.Code != mergeCodeForgeApprovalRequired ||
			env.Error.Details["fold"] != forgeApprovalUndetermined || env.Error.Details["reason"] != forgeApprovalReasonHeadUnknown {
			t.Fatalf("gated post-arbitration merge = %d %s, want 409 forge_approval_required (undetermined, head_unknown)", merged.Code, merged.Body.String())
		}
		if merger.called != 0 {
			t.Errorf("merger called %d times on the refused gated merge, want 0", merger.called)
		}
		if n := countAppendedByCategory(seam.au, CategoryMergeVerdictRecorded); n != 0 {
			t.Errorf("merge_verdict_recorded entries = %d on the refused gated merge, want 0", n)
		}
		return
	}
	if merged.Code != 200 {
		t.Fatalf("post-arbitration merge = %d:\n%s", merged.Code, merged.Body.String())
	}
	if merger.called != 1 {
		t.Errorf("merger called %d times after arbitration, want 1", merger.called)
	}
	if n := countAppendedByCategory(seam.au, CategoryMergeVerdictRecorded); n != 1 {
		t.Errorf("merge_verdict_recorded entries = %d, want 1 — the audited merge verdict a hand-merge would have lost", n)
	}

}

// TestAcceptanceSeam_ArbitrationInvalidatedByAcceptanceRerun is the invalidation
// half of the done-means: after a discharge, a NEW acceptance verdict lands at a
// HIGHER sequence that no arbitration names, so the gate re-wedges at
// acceptance_triage and the merge verb refuses again. That is what makes the
// arbitration a decision about ONE verdict rather than a standing waiver.
func TestAcceptanceSeam_ArbitrationInvalidatedByAcceptanceRerun(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)
	s, _, merger := arbitrationSeamServer(t, seam)

	if w := shipAcceptanceRequest(t, s, seam.runID, seam.acceptanceID, seam.priv, allSkipVerdictBytes(t, ""), ""); w.Code != 201 {
		t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if arb := postArbitration(t, s, seam.runID,
		acceptanceArbitrationRequest{Reason: "externally unvalidatable"}, withMergeOperator); arb.Code != 200 {
		t.Fatalf("arbitration status = %d, want 200:\n%s", arb.Code, arb.Body.String())
	}
	if got := gateStateOf(t, s, seam); got != acceptanceGateArbitrated {
		t.Fatalf("gate = %q, want %q after arbitration", got, acceptanceGateArbitrated)
	}

	// A fresh acceptance run records a NEW verdict (content-hash-distinct, so
	// the ship handler takes the fresh-create path).
	if w := shipAcceptanceRequest(t, s, seam.runID, seam.acceptanceID, seam.priv,
		allSkipVerdictBytes(t, " (re-run)"), ""); w.Code != 201 {
		t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	if got := gateStateOf(t, s, seam); got != acceptanceGateTriage {
		t.Fatalf("gate = %q, want %q — a re-run must invalidate the prior arbitration", got, acceptanceGateTriage)
	}
	blocked := postMergeRun(t, s, seam.runID, mergeRunRequest{Verdict: "ship it"}, withMergeOperator)
	if blocked.Code != 409 {
		t.Fatalf("merge after re-run = %d, want 409:\n%s", blocked.Code, blocked.Body.String())
	}
	if merger.called != 0 {
		t.Errorf("merger called %d times, want 0 (a superseded arbitration must not admit a merge)", merger.called)
	}
}

// --- #2512 / E48.78: the undecidable disposition, walked across the layers ---

// outcomePayloadOf decodes the newest acceptance_outcome_recorded payload from
// the seam's SHARED audit store. Reading the COMMITTED STATE (rather than the
// HTTP status) is what makes these tests valid counterfactual vehicles: the ship
// endpoint returns 201 whether or not a rewrite fired, so a status-code
// assertion would pass with the control deleted.
func outcomePayloadOf(t *testing.T, seam *exampleAcceptanceSeam) map[string]any {
	t.Helper()
	entries, err := seam.au.ListForRun(context.Background(), seam.runID)
	if err != nil {
		t.Fatalf("list audit entries: %v", err)
	}
	var newest json.RawMessage
	for _, e := range entries {
		if e.Category == CategoryAcceptanceOutcomeRecorded {
			newest = e.Payload
		}
	}
	if newest == nil {
		t.Fatal("no acceptance_outcome_recorded entry on the chain")
	}
	var m map[string]any
	if err := json.Unmarshal(newest, &m); err != nil {
		t.Fatalf("decode acceptance_outcome_recorded payload: %v", err)
	}
	return m
}

func undecidableRow(id, reason string) acceptanceCriterionResult {
	return acceptanceCriterionResult{ID: id, Result: acceptanceResultUndecidable, UndecidableReason: rawReason(reason)}
}

// TestAcceptanceSeam_AllUndecidableCrossesToMergeEligible is the #2512 DONE-MEANS
// walked end to end over ONE shared store, crossing every layer this slice
// touches — the #618 layer-crossing rule, because per-layer units pass while the
// seam breaks:
//
//	ship an ALL-UNDECIDABLE verdict (top-level `passed`, every row undecidable)
//	  -> acceptance_outcome_recorded carries verdict=undecidable, outcome=undecidable,
//	     criteria_undecidable=2, verdict_reported=passed
//	  -> acceptanceGateState resolves acceptance_undecidable
//	  -> acceptanceGateAdmitsMerge admits it
//	  -> NO acceptance_triage_decided is routed (an undecidable row is not a defect)
//
// This is the arm where NOTHING was verified — the case an operator most needs
// described correctly, and the one a "verified some, could not evaluate others"
// framing would misreport.
func TestAcceptanceSeam_AllUndecidableCrossesToMergeEligible(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body, err := json.Marshal(acceptanceBody{
		Verdict: "passed",
		Criteria: critRaw(
			undecidableRow("ac-create", "the preview returns 201 for every payload, so the criterion's two outcomes are indistinguishable"),
			undecidableRow("ac-list", "listing requires a seeded fixture the sandbox cannot create"),
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, "")
	if w.Code != 201 {
		t.Fatalf("ship all-undecidable verdict status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	// (a) The recorded outcome.
	got := outcomePayloadOf(t, seam)
	if got["verdict"] != acceptanceVerdictUndecidable {
		t.Errorf("recorded verdict = %v, want %q — an undecidable row must NEVER be recorded as a pass",
			got["verdict"], acceptanceVerdictUndecidable)
	}
	if got["outcome"] != plan.AcceptanceOutcomeUndecidable {
		t.Errorf("recorded outcome = %v, want %q", got["outcome"], plan.AcceptanceOutcomeUndecidable)
	}
	if got["criteria_undecidable"] != float64(2) {
		t.Errorf("criteria_undecidable = %v, want 2", got["criteria_undecidable"])
	}
	if got["criteria_passed"] != float64(0) || got["criteria_total"] != float64(2) {
		t.Errorf("raw tallies = passed %v of %v, want 0 of 2 (the agent's evidence, unrewritten)",
			got["criteria_passed"], got["criteria_total"])
	}
	if got["verdict_reported"] != acceptanceVerdictPassed {
		t.Errorf("verdict_reported = %v, want %q (what the agent shipped)", got["verdict_reported"], acceptanceVerdictPassed)
	}
	// A ladder-only difference must NOT fabricate a retirement basis.
	if _, ok := got["downgrade_basis"]; ok {
		t.Error("downgrade_basis present on a ladder-only difference; it belongs to the #2581 retirement path only")
	}

	// (b) + (c) The gate resolves the new state and the SHARED merge predicate
	// admits it — one predicate, so all three merge consumers admit it at once.
	if state := gateStateOf(t, seam.s, seam); state != acceptanceGateUndecidable {
		t.Fatalf("acceptanceGateState = %q, want %q", state, acceptanceGateUndecidable)
	}
	if !acceptanceGateAdmitsMerge(acceptanceGateUndecidable) {
		t.Error("acceptanceGateAdmitsMerge(acceptance_undecidable) = false, want true")
	}

	// (d) No triage: an undecidable row is not a triageable defect.
	if n := countAppendedByCategory(seam.au, CategoryAcceptanceTriageDecided); n != 0 {
		t.Errorf("acceptance_triage_decided entries = %d, want 0 on an undecidable outcome", n)
	}
}

// TestAcceptanceSeam_MixedFailedAndUndecidable_RecordsFailed asserts that a
// single failed row keeps the run in triage exactly as today, with an
// undecidable row beside it.
//
// HONEST SCOPE (observed, not reasoned): this test is NOT a counterfactual
// vehicle for the ladder's failed arm. Deleting `case acceptanceResultFailed:
// return acceptanceVerdictFailed` from aggregateAcceptanceResults leaves it
// GREEN, because this body ships top-level `failed` and the severity-monotone
// floor preserves that verdict whatever the ladder derives. The controls that
// actually defend the failed arm are
// TestAggregateAcceptanceResults/any-failed-outranks-undecidable (the unit) and
// TestAcceptanceSeam_ShippedPassed_FailedRow_NowRecordsFailed (the seam, where
// the shipped verdict does NOT already carry the floor). This test's value is
// the gate-state assertion below — that an undecidable row cannot soften a
// failed run out of triage.
func TestAcceptanceSeam_MixedFailedAndUndecidable_RecordsFailed(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body, err := json.Marshal(acceptanceBody{
		Verdict:     "failed",
		FailureMode: "assertion_fail",
		Criteria: critRaw(
			acceptanceCriterionResult{ID: "ac-create", Result: "failed", Observed: "500 returned"},
			undecidableRow("ac-list", "could not seed the fixture"),
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, ""); w.Code != 201 {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	got := outcomePayloadOf(t, seam)
	if got["verdict"] != acceptanceVerdictFailed {
		t.Errorf("recorded verdict = %v, want failed (failed outranks undecidable)", got["verdict"])
	}
	if state := gateStateOf(t, seam.s, seam); state != acceptanceGateTriage {
		t.Errorf("acceptanceGateState = %q, want %q — a real defect stays in triage", state, acceptanceGateTriage)
	}
}

// TestAcceptanceSeam_ShippedFailed_AllUndecidableRows_StaysFailed pins the
// SEVERITY-MONOTONE floor: the derived verdict is a lower bound, never a
// replacement. A shipped `failed` whose rows are all undecidable stays failed —
// the recorded verdict is never softened below what either source claims.
//
// Counterfactual: delete acceptanceVerdictAtLeast's max() so the derived verdict
// simply overwrites, and this test goes RED (recorded becomes undecidable).
func TestAcceptanceSeam_ShippedFailed_AllUndecidableRows_StaysFailed(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body, err := json.Marshal(acceptanceBody{
		Verdict:     "failed",
		FailureMode: "error",
		Criteria: critRaw(
			undecidableRow("ac-create", "the target crashed before the assertion could run"),
			undecidableRow("ac-list", "the target crashed before the assertion could run"),
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, ""); w.Code != 201 {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	got := outcomePayloadOf(t, seam)
	if got["verdict"] != acceptanceVerdictFailed {
		t.Fatalf("recorded verdict = %v, want failed — a derived undecidable must NOT soften a shipped failed verdict",
			got["verdict"])
	}
	if _, ok := got["verdict_reported"]; ok {
		t.Error("verdict_reported present although the recorded verdict equals the shipped one")
	}
}

// TestAcceptanceSeam_ShippedPassed_FailedRow_NowRecordsFailed pins BINDING
// CONDITION 3 explicitly. This is a PRE-EXISTING wire shape carrying no
// undecidable data whose classification CHANGES: an already-valid body shipping
// top-level `passed` with a failed criterion row recorded `passed` before #2512
// and records `failed` now, because the ladder is severity-monotone over ALL
// rows and not gated on the presence of undecidable evidence.
//
// The change is deliberate and is stated plainly in the PR's compatibility note
// rather than papered over: recording a pass over a row the agent itself
// reported failed was the dishonest direction.
func TestAcceptanceSeam_ShippedPassed_FailedRow_NowRecordsFailed(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body, err := json.Marshal(acceptanceBody{
		Verdict: "passed",
		Criteria: critRaw(
			acceptanceCriterionResult{ID: "ac-create", Result: "passed"},
			acceptanceCriterionResult{ID: "ac-list", Result: "failed", Observed: "empty list"},
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, ""); w.Code != 201 {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	got := outcomePayloadOf(t, seam)
	if got["verdict"] != acceptanceVerdictFailed {
		t.Errorf("recorded verdict = %v, want failed (the ladder's top arm over a self-contradictory body)", got["verdict"])
	}
	if got["verdict_reported"] != acceptanceVerdictPassed {
		t.Errorf("verdict_reported = %v, want passed — the agent's own claim stays on the chain", got["verdict_reported"])
	}
	if state := gateStateOf(t, seam.s, seam); state != acceptanceGateTriage {
		t.Errorf("acceptanceGateState = %q, want %q", state, acceptanceGateTriage)
	}
	// Triage stays keyed on the AGENT's failed claim, which this body does not
	// make: the run routes to operator arbitration rather than through a
	// deterministic classifier fed an empty failure_mode.
	if n := countAppendedByCategory(seam.au, CategoryAcceptanceTriageDecided); n != 0 {
		t.Errorf("acceptance_triage_decided entries = %d, want 0 (no agent-reported failure_mode to classify)", n)
	}
}

// TestAcceptanceSeam_NoCriteriaRows_ShippedVerdictRecordedUnchanged pins the
// caller-side len(rows) > 0 GUARD that makes aggregateAcceptanceResults' total
// empty-set `passed` answer safe. A failed verdict with NO itemized rows must
// record failed: if the guard were dropped, the empty-set answer would soften it
// to a pass — exactly the hazard #2512 exists to remove.
func TestAcceptanceSeam_NoCriteriaRows_ShippedVerdictRecordedUnchanged(t *testing.T) {
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildExampleAcceptanceSeam(t, exampleBytes, run.StageStateSucceeded)

	body, err := json.Marshal(acceptanceBody{Verdict: "failed", FailureMode: "error"})
	if err != nil {
		t.Fatal(err)
	}
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, body, ""); w.Code != 201 {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	got := outcomePayloadOf(t, seam)
	if got["verdict"] != acceptanceVerdictFailed {
		t.Fatalf("recorded verdict = %v, want failed — an EMPTY row set must never soften the shipped verdict",
			got["verdict"])
	}
	if got["criteria_undecidable"] != float64(0) || got["criteria_total"] != float64(0) {
		t.Errorf("tallies = %v undecidable of %v, want 0 of 0", got["criteria_undecidable"], got["criteria_total"])
	}
}

// ---------------------------------------------------------------------------
// E64.53 / #3174: the LOCAL fix-up re-dispatch seam.
// ---------------------------------------------------------------------------

// orderedAuditFake wraps auditFake with MONOTONIC audit sequences. The plain fake
// stamps every appended entry at sequence 0, which cannot express the ordering
// this seam turns on: an anchor written by the host-dispatch marker must land
// at a HIGHER sequence than the fixup_pushed head that preceded it, so
// acceptanceValidatedHeadSHA's `e.Sequence <= dispatchSeq` bound admits the new
// head. Reads come from this fake's own sequenced store; the embedded fake
// still owns error injection and the `appended` record every other helper reads.
type orderedAuditFake struct {
	*auditFake
	seqMu   sync.Mutex
	seq     int64
	entries []*audit.Entry
}

func newOrderedAuditFake() *orderedAuditFake { return &orderedAuditFake{auditFake: newAuditFake()} }

// record stores one entry at the next sequence and returns that sequence.
func (a *orderedAuditFake) record(runID uuid.UUID, stageID *uuid.UUID, category string, payload []byte) int64 {
	a.seqMu.Lock()
	defer a.seqMu.Unlock()
	a.seq++
	rid := runID
	a.entries = append(a.entries, &audit.Entry{
		RunID: &rid, StageID: stageID, Category: category,
		Sequence: a.seq, Timestamp: time.Now().UTC(), Payload: payload,
	})
	return a.seq
}

// seedEntry appends a pre-existing entry (a head report, say) at the next
// sequence, so seeds and appends share ONE monotonic ordering.
func (a *orderedAuditFake) seedEntry(runID uuid.UUID, category string, payload map[string]any) int64 {
	p, _ := json.Marshal(payload)
	return a.record(runID, nil, category, p)
}

func (a *orderedAuditFake) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	e, err := a.auditFake.AppendChained(ctx, p)
	if err != nil {
		return nil, err
	}
	a.record(p.RunID, p.StageID, p.Category, p.Payload)
	return e, nil
}

func (a *orderedAuditFake) snapshot(runID uuid.UUID, category string) []*audit.Entry {
	a.seqMu.Lock()
	defer a.seqMu.Unlock()
	var out []*audit.Entry
	for _, e := range a.entries {
		if e.RunID == nil || *e.RunID != runID {
			continue
		}
		if category != "" && e.Category != category {
			continue
		}
		out = append(out, e)
	}
	return out
}

func (a *orderedAuditFake) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	return a.snapshot(runID, ""), nil
}

func (a *orderedAuditFake) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if a.listByCategoryErr != nil {
		return nil, a.listByCategoryErr
	}
	if a.listByCategoryErrCategory != "" && category == a.listByCategoryErrCategory {
		return nil, errors.New("orderedAuditFake: injected ListForRunByCategory error for " + category)
	}
	return a.snapshot(runID, category), nil
}

// localAcceptanceSeam is the LOCAL sibling of exampleAcceptanceSeam: the same
// committed-example-derived run, but LOCKED to runner_kind=local (so
// orchestrator.Advance PARKS the acceptance stage at awaiting_host_dispatch
// rather than dispatching it) and wired to a sequencing audit fake.
type localAcceptanceSeam struct {
	s                                                  *Server
	rr                                                 *promptRunRepo
	ar                                                 *fakeArtifactRepo
	au                                                 *orderedAuditFake
	runID, planID, implementID, reviewID, acceptanceID uuid.UUID
	priv                                               ed25519.PrivateKey
}

func buildLocalAcceptanceSeam(t *testing.T, exampleBytes []byte) *localAcceptanceSeam {
	t.Helper()
	runID := uuid.New()
	planID, implementID, reviewID, acceptanceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	rr := newPromptRunRepo()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newOrderedAuditFake()

	rr.getRuns[runID] = &run.Run{
		ID: runID, Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change",
		State: run.StateRunning, WorkflowSpec: exampleBytes,
		RunnerKind: run.RunnerKindLocal, RunnerKindResolved: true,
	}
	planStage := &run.Stage{ID: planID, RunID: runID, Sequence: 1, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded}
	implementStage := &run.Stage{ID: implementID, RunID: runID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, State: run.StageStateSucceeded}
	reviewStage := &run.Stage{ID: reviewID, RunID: runID, Sequence: 3, Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStateSucceeded}
	acceptanceStage := &run.Stage{ID: acceptanceID, RunID: runID, Sequence: 4, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, State: run.StageStatePending}
	for _, st := range []*run.Stage{planStage, implementStage, reviewStage, acceptanceStage} {
		rr.getStages[st.ID] = st
	}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {planStage, implementStage, reviewStage, acceptanceStage}}

	v := "standard_v1"
	ar.all = append(ar.all, &artifact.Artifact{
		ID: uuid.New(), StageID: planID, Kind: artifact.KindPlan,
		SchemaVersion: &v, Content: acceptancePlanArtifactContent(t), CreatedAt: time.Now().UTC(),
	})

	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, SigningRepo: sf, ArtifactRepo: ar, AuditRepo: au})
	priv, _ := sf.issue(t, runID)
	return &localAcceptanceSeam{s: s, rr: rr, ar: ar, au: au, runID: runID, planID: planID,
		implementID: implementID, reviewID: reviewID, acceptanceID: acceptanceID, priv: priv}
}

// lastOutcomePayload decodes the NEWEST acceptance_outcome_recorded payload.
func lastOutcomePayload(t *testing.T, au *orderedAuditFake, runID uuid.UUID) map[string]any {
	t.Helper()
	entries := au.snapshot(runID, CategoryAcceptanceOutcomeRecorded)
	if len(entries) == 0 {
		t.Fatal("no acceptance_outcome_recorded entry recorded")
	}
	var p map[string]any
	if err := json.Unmarshal(entries[len(entries)-1].Payload, &p); err != nil {
		t.Fatalf("unmarshal outcome payload: %v", err)
	}
	return p
}

// TestAcceptanceSeam_LocalFixupRedispatch_BindsPostFixupHead is the E64.53 /
// #3174 done-means, end to end across orchestrator dispatch → the server
// host-dispatch marker → the audit ledger → the acceptance ship handler, on ONE
// sequenced audit store.
//
// It drives the exact production shape from the issue: a LOCAL run's acceptance
// stage is parked by Advance, marked by the host-dispatch marker, ships a passed
// verdict bound to the OLD head; a fix-up then pushes a NEW head,
// reopenAcceptanceOnFixupPush re-opens the settled stage (WITHOUT calling
// Advance — the bypass that left the anchor stale), the marker marks the
// re-dispatch, and the second verdict must bind to the NEW head.
//
// The fix-up leg is MANDATORY: without it the old and new heads are identical
// and the test passes vacuously either way.
//
// Counterfactual (c1): deleting the marker's acceptance_dispatched emit makes
// the second head_sha assertion go RED with the PRE-fix-up head.
// Counterfactual (c2): deleting the `!parked` gate in orchestrator.Advance
// makes the dispatch-count assertion go RED with 3 entries instead of 2.
func TestAcceptanceSeam_LocalFixupRedispatch_BindsPostFixupHead(t *testing.T) {
	const oldHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildLocalAcceptanceSeam(t, exampleBytes)
	ctx := context.Background()

	// 1) The PR opened at the OLD head — the head the first acceptance episode
	//    validates.
	seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": oldHead})

	// 2) Advance PARKS the acceptance stage (runner_kind is locked local): no
	//    spawn has happened, so no anchor is written.
	o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
	if _, err := o.Advance(ctx, seam.runID); err != nil {
		t.Fatalf("orchestrator advance to acceptance: %v", err)
	}
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("acceptance stage state after advance = %q, want awaiting_host_dispatch (the local park)", got)
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)); n != 0 {
		t.Errorf("acceptance_dispatched entries after the park = %d, want 0 (a parked stage was never spawned)", n)
	}

	// 3) The host-dispatch marker records the spawn: anchor #1.
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("first host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	anchors := seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
	if len(anchors) != 1 {
		// Errorf, not Fatalf: the head_sha assertions at steps 4 and 8 are the
		// real done-means, and a counterfactual that removes an anchor must be
		// able to report the WRONG HEAD it causes, not just the count.
		t.Errorf("acceptance_dispatched entries after the first marker = %d, want 1", len(anchors))
	}

	// 4) The runner ran; ship a passed verdict. It binds to the OLD head.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "first episode"), ""); w.Code != 201 {
		t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != oldHead {
		t.Errorf("first verdict head_sha = %v, want the PR-open head %q", got, oldHead)
	}

	// 5) A fix-up lands a NEW head AFTER the first episode settled.
	seam.au.seedEntry(seam.runID, "fixup_pushed", map[string]any{"head_sha": newHead})

	// 6) The fix-up invalidation re-opens the settled acceptance stage. It calls
	//    run.ReopenAcceptanceStage DIRECTLY — never Advance — which is precisely
	//    why the orchestrator emit could not anchor the re-dispatch.
	seam.s.reopenAcceptanceOnFixupPush(ctx, seam.runID, newHead)
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStatePending {
		t.Fatalf("acceptance stage state after the fix-up reopen = %q, want pending", got)
	}

	// 7) The operator re-dispatches: the marker writes anchor #2, at a sequence
	//    ABOVE the fixup_pushed head.
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("re-dispatch host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	anchors = seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
	if len(anchors) != 2 {
		t.Errorf("acceptance_dispatched entries after the re-dispatch = %d, want 2 (one per spawn; a third would mean Advance also anchored the park)", len(anchors))
	}
	if len(anchors) == 2 {
		if anchors[1].Sequence <= anchors[0].Sequence {
			t.Errorf("re-dispatch anchor sequence %d is not above the first anchor's %d", anchors[1].Sequence, anchors[0].Sequence)
		}
		// The resolver's anchor must be the LATER entry (the issue's explicit
		// second case).
		gotSeq, ok := seam.s.latestAcceptanceDispatchSeq(ctx, seam.runID, seam.acceptanceID)
		if !ok || gotSeq != anchors[1].Sequence {
			t.Errorf("latestAcceptanceDispatchSeq = (%d, %v), want (%d, true) — the LATER anchor wins", gotSeq, ok, anchors[1].Sequence)
		}
	}

	// 8) The re-validated verdict binds to the POST-fix-up head. This is the
	//    #3174 done-means: before the fix, the stale anchor bounded the head walk
	//    below the fixup_pushed entry and this recorded the OLD head.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "second episode, post fix-up"), ""); w.Code != 201 {
		t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	payload := lastOutcomePayload(t, seam.au, seam.runID)
	if got := payload["head_sha"]; got != newHead {
		t.Errorf("second verdict head_sha = %v, want the POST-fix-up head %q (a stale anchor binds the verdict to a tree the fix-up replaced)", got, newHead)
	}
	if got := payload["verdict"]; got != "passed" {
		t.Errorf("second verdict = %v, want passed (the head resolved, so the #3091 clamp must not fire)", got)
	}
}

// TestAcceptanceSeam_LocalRedispatchAnchorAppendFailure_ClampsUndecidable is the
// E64.54 / #3176 end-to-end done-means: the SAME production shape as the #3174
// seam test, but the RE-dispatch's acceptance_dispatched anchor append is
// injected to fail. The re-open still wrote its acceptance_reopened marker, so
// the resolver's episode-restart staleness guard sees the newest anchor (the
// PRIOR episode's #1) sitting BELOW that marker and treats the validated head as
// unresolvable — clamping the second verdict to undecidable/head_unresolved
// rather than binding it to the pre-fix-up (old) head, which is #3174's original
// wrong-head-passed symptom. The paired control leg removes ONLY the injection,
// so the two legs differ solely in the injected append failure.
//
// Counterfactual: DELETE the step-2 staleness branch in acceptanceValidatedHeadSHA
// and the injected leg goes RED reporting verdict=passed / head_sha=oldHead — the
// #3174 symptom itself, and what distinguishes this from m2's ANCHORLESS first
// dispatch (here a stale anchor DOES resolve, so the m2 no-anchor clamp does not
// cover it).
func TestAcceptanceSeam_LocalRedispatchAnchorAppendFailure_ClampsUndecidable(t *testing.T) {
	const oldHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	for _, tt := range []struct {
		name             string
		injectAppendFail bool
		wantVerdict      string
		wantBasis        any
		wantHeadSHA      string
	}{
		{name: "redispatch_anchor_append_fails", injectAppendFail: true,
			wantVerdict: acceptanceVerdictUndecidable,
			wantBasis:   acceptanceUndecidableBasisHeadUnresolved, wantHeadSHA: ""},
		{name: "control_no_injection", injectAppendFail: false,
			wantVerdict: "passed", wantBasis: nil, wantHeadSHA: newHead},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exampleBytes, _ := readAcceptanceExampleSpec(t)
			seam := buildLocalAcceptanceSeam(t, exampleBytes)
			ctx := context.Background()

			// 1) PR opened at the OLD head.
			seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": oldHead})

			// 2) Advance PARKS the local acceptance stage (no spawn, no anchor).
			o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
			if _, err := o.Advance(ctx, seam.runID); err != nil {
				t.Fatalf("orchestrator advance to acceptance: %v", err)
			}

			// 3) First host-dispatch marker: anchor #1.
			if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
				t.Fatalf("first host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
			}

			// 4) Ship a passed verdict bound to the OLD head.
			seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
			if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
				localSeamAcceptanceBody(t, "first episode"), ""); w.Code != 201 {
				t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != oldHead {
				t.Fatalf("first verdict head_sha = %v, want the PR-open head %q", got, oldHead)
			}

			// 5) A fix-up lands a NEW head.
			seam.au.seedEntry(seam.runID, "fixup_pushed", map[string]any{"head_sha": newHead})

			// 6) The fix-up invalidation re-opens the stage and writes the
			//    acceptance_reopened marker — the marker the staleness guard keys on.
			seam.s.reopenAcceptanceOnFixupPush(ctx, seam.runID, newHead)
			if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStatePending {
				t.Fatalf("acceptance stage state after the fix-up reopen = %q, want pending", got)
			}

			// 7) Inject the re-dispatch anchor-append failure (ONLY this category),
			//    then re-dispatch. The emit is best-effort: the marker must still
			//    return 200 and transition the stage, and NO new anchor lands.
			if tt.injectAppendFail {
				seam.au.appendErrCategory = CategoryAcceptanceDispatched
			}
			if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
				t.Fatalf("re-dispatch host-dispatch status = %d, want 200 (the emit must not unwind the dispatch):\n%s", w.Code, w.Body.String())
			}
			seam.au.appendErrCategory = "" // stop injecting so the outcome append below lands
			wantAnchors := 2
			if tt.injectAppendFail {
				wantAnchors = 1 // the re-dispatch anchor never landed; only anchor #1 exists
			}
			if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)); n != wantAnchors {
				t.Fatalf("acceptance_dispatched entries after the re-dispatch = %d, want %d", n, wantAnchors)
			}

			// 8) Ship the second verdict. In the injected leg the newest anchor (#1)
			//    predates the acceptance_reopened marker, so the guard clamps it to
			//    undecidable; in the control leg the re-anchored episode binds to the
			//    post-fix-up head.
			seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
			if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
				localSeamAcceptanceBody(t, "second episode, post fix-up"), ""); w.Code != 201 {
				t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			payload := lastOutcomePayload(t, seam.au, seam.runID)
			if got := payload["verdict"]; got != tt.wantVerdict {
				t.Errorf("second verdict = %v, want %v", got, tt.wantVerdict)
			}
			if got := payload["undecidable_basis"]; got != tt.wantBasis {
				t.Errorf("second undecidable_basis = %v, want %v", got, tt.wantBasis)
			}
			if got := payload["head_sha"]; got != tt.wantHeadSHA {
				t.Errorf("second verdict head_sha = %v, want %q", got, tt.wantHeadSHA)
			}
		})
	}
}

// localSeamAcceptanceBody builds a passed verdict for the committed example's
// two criteria. The notes field varies per call so the ship handler's
// (stage_id, content_hash) dedup treats the second episode as a fresh record
// rather than an idempotent replay of the first.
func localSeamAcceptanceBody(t *testing.T, notes string) []byte {
	t.Helper()
	body, err := json.Marshal(acceptanceBody{
		Verdict: "passed",
		Criteria: critRaw(
			acceptanceCriterionResult{ID: "ac-create", Result: "passed", Observed: "201 returned"},
			acceptanceCriterionResult{ID: "ac-list", Result: "passed"},
		),
		Notes: notes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestAcceptanceReplayRoundTrip is the cross-boundary E72.4 / #3328 seam on ONE
// server: an approved retire_scenario (recorded on the approval chain with its
// reason) reaches the acceptance prompt as a FULL entry with pr filled from the
// pull_request_opened ledger (742); the SHARED replay golden ships through the
// real ingest and records a regression attributed to PR #742 (never issue
// 101). The golden's only failed row is the scenario, so since #4873 triage
// pages it class 4; this harness's acceptance stage is still running and it
// has no implement stage, so the page records unsettled_paged. The runner's
// acceptance_scenarios_pushed report then
// lands as a reported-head ledger row, so LatestReportedHeadSHA moves to the
// scenario head while acceptance_outcome_recorded.head_sha stays the
// pre-scenario head, the acceptance stage is not reopened, and the run stays
// merge-eligible.
func TestAcceptanceReplayRoundTrip(t *testing.T) {
	s, runID, acceptanceStageID, priv, _ := newAcceptancePromptServer(t)
	ordered := newOrderedAuditFake()
	s.cfg.AuditRepo = ordered
	au := ordered.auditFake // retain append-only assertions against the same store
	rr := s.cfg.RunRepo.(*promptRunRepo)
	planStageID := rr.stagesByRunID[runID][0].ID
	const preHead = "1111111111111111111111111111111111111111"
	const scenarioHead = "3333333333333333333333333333333333333333"
	ordered.seedEntry(runID, "pull_request_opened", map[string]any{"head_sha": preHead, "branch": "fishhawk/run-x/stage-y", "pr_number": 742})
	dispatch, _ := json.Marshal(map[string]any{"stage_id": acceptanceStageID.String()})
	ordered.record(runID, &acceptanceStageID, CategoryAcceptanceDispatched, dispatch)
	approval, _ := json.Marshal(map[string]any{
		"stage_id": planStageID.String(), "decision": "approve",
		"retired_scenarios": []retiredScenarioEntry{{ID: "scenario:issue-101/crit-b", Reason: "behaviour replaced", RunID: runID.String(), RetiredAt: "2026-09-12T00:00:00Z"}},
	})
	ordered.record(runID, &planStageID, "approval_submitted", approval)

	// 1. Prompt fetch: the full entry + PR 742 + run branch.
	w := promptRequest(t, s, runID, acceptanceStageID, priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AcceptancePullRequestNumber != 742 || resp.AcceptanceRunBranch != "fishhawk/run-x/stage-y" ||
		len(resp.AcceptanceRetiredScenarios) != 1 || resp.AcceptanceRetiredScenarios[0].Reason != "behaviour replaced" || resp.AcceptanceRetiredScenarios[0].PR != 742 {
		t.Fatalf("prompt replay fields = pr %d branch %q retired %+v", resp.AcceptancePullRequestNumber, resp.AcceptanceRunBranch, resp.AcceptanceRetiredScenarios)
	}

	// 2. Ship the shared golden through the real ingest.
	golden := wireGoldenAcceptanceReplayBytes(t)
	w = shipAcceptanceRequest(t, s, runID, acceptanceStageID, priv, golden, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("acceptance status = %d:\n%s", w.Code, w.Body.String())
	}
	outcome := findAppendedByCategory(t, au, CategoryAcceptanceOutcomeRecorded)
	var op map[string]any
	_ = json.Unmarshal(outcome.Payload, &op)
	if op["head_sha"] != preHead {
		t.Errorf("outcome head_sha = %v, want the pre-scenario head", op["head_sha"])
	}
	replay, _ := op["replay"].(map[string]any)
	if replay["cap"] != float64(1) || replay["corpus_size"] != float64(4) || replay["sampled_out"] != float64(3) || replay["served"] != float64(1) {
		t.Errorf("outcome replay header = %v, want the golden's cap 1 / corpus_size 4 / sampled_out 3 / served 1", replay)
	}
	reg := findAppendedByCategory(t, au, CategoryAcceptanceScenarioRegression)
	var rp map[string]any
	_ = json.Unmarshal(reg.Payload, &rp)
	if rp["origin_pr"] != float64(742) || rp["origin_pr"] == float64(101) {
		t.Errorf("regression origin_pr = %v, want 742", rp["origin_pr"])
	}
	triage := findAppendedByCategory(t, au, CategoryAcceptanceTriageDecided)
	if !strings.Contains(string(triage.Payload), `"class":"4"`) || !strings.Contains(string(triage.Payload), `"disposition":"unsettled_paged"`) {
		t.Errorf("triage payload = %s, want class 4 / unsettled_paged (a scenario-only failure pages, #4873)", triage.Payload)
	}

	// 3. The runner's scenario-corpus push report lands as a ledger row.
	pushed := []byte(`{"outcome":"acceptance_scenarios_pushed","branch":"fishhawk/run-x/stage-y","head_sha":"` + scenarioHead + `","base_sha":"` + preHead + `","scenario_ids":["scenario:issue-101/crit-a"],"retired":[{"id":"scenario:issue-101/crit-b","reason":"behaviour replaced","run_id":"` + runID.String() + `","pr":742,"retired_at":"2026-09-12T00:00:00Z"}]}`)
	w = shipPRRequest(t, s, runID, acceptanceStageID, priv, pushed, "")
	if w.Code != http.StatusOK {
		t.Fatalf("scenarios-pushed status = %d:\n%s", w.Code, w.Body.String())
	}
	latest, ok, err := s.latestRunHeadSHA(context.Background(), runID)
	if err != nil || !ok || latest != scenarioHead {
		t.Errorf("LatestReportedHeadSHA = %q/%v/%v, want the scenario head", latest, ok, err)
	}
	if n := countByCategory(au, CategoryAcceptanceReopened); n != 0 {
		t.Errorf("acceptance_reopened = %d, want 0", n)
	}
	// The recorded outcome is untouched by the push: still bound to preHead.
	outcome2 := findAppendedByCategory(t, au, CategoryAcceptanceOutcomeRecorded)
	if !strings.Contains(string(outcome2.Payload), `"head_sha":"`+preHead+`"`) {
		t.Errorf("outcome rebound after the scenario push: %s", outcome2.Payload)
	}
	if !strings.Contains(string(findAppendedByCategory(t, au, CategoryAcceptanceScenariosPushed).Payload), `"reason":"behaviour replaced"`) {
		t.Errorf("scenarios_pushed entry lost the retirement reason")
	}
}

func acceptanceExampleWithoutVerify(t *testing.T) []byte {
	t.Helper()
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	// Strip the implement verify stanza so the rebase records no merge-candidate
	// trigger (which would re-open implement); fail loudly if it is not there.
	const verifyStanza = "          verify:\n            command: \"scripts/test verify\"\n            timeout: \"15m\"\n            max_iterations: 1\n"
	stripped := strings.Replace(string(exampleBytes), verifyStanza, "", 1)
	if stripped == string(exampleBytes) {
		t.Fatal("precondition: the committed example's implement verify stanza was not found")
	}
	if _, err := spec.ParseBytes([]byte(stripped)); err != nil {
		t.Fatalf("precondition: the stripped example does not parse: %v", err)
	}
	return []byte(stripped)
}

// TestAcceptanceE2E_RebaseThenRedispatch_BindsNewHead drives the REAL run,
// audit and handler flow across the #4874 boundary: a verdict at S through the
// real ship; Option C refuses at S; the REAL rebase handler records a clean
// branch_rebased S -> M; Option C now admits and re-opens; the host-dispatch
// marker writes a new anchor; the REST prompt serves M; a real verdict binds M;
// Option C at M refuses again. Nothing re-opens without the operator retry.
func TestAcceptanceE2E_RebaseThenRedispatch_BindsNewHead(t *testing.T) {
	seam := buildLocalAcceptanceSeam(t, acceptanceExampleWithoutVerify(t))
	prURL := rebasePRURL
	seam.rr.getRuns[seam.runID].PullRequestURL = &prURL
	seam.rr.getRuns[seam.runID].InstallationID = instID(99)
	seam.s.cfg.GitHub = newRebaseGitHubClient(t, cleanRebaseStub())
	seam.s.postMergeHeadReadBackoff = testPostMergeHeadReadBackoff()
	ctx := context.Background()

	// 1) PR opened at S; Advance parks acceptance; the marker writes anchor #1.
	seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": rebasePriorHeadSHA})
	o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
	if _, err := o.Advance(ctx, seam.runID); err != nil {
		t.Fatalf("orchestrator advance to acceptance: %v", err)
	}
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("first host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// 2) A signed verdict at S through the real ship.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "first episode"), ""); w.Code != 201 {
		t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != rebasePriorHeadSHA {
		t.Fatalf("first verdict head_sha = %v, want S %q", got, rebasePriorHeadSHA)
	}

	// 3) Option C at S: the verdict is current, so the retry refuses.
	if w := postRetry(t, seam.s, seam.acceptanceID); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("retry at S status = %d, want 422:\n%s", w.Code, w.Body.String())
	}

	// 4) The REAL rebase handler records a clean branch_rebased S -> M.
	if w := postRebaseBranch(t, seam.s, seam.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator); w.Code != http.StatusOK {
		t.Fatalf("rebase status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	rebased := seam.au.snapshot(seam.runID, CategoryBranchRebased)
	if len(rebased) != 1 {
		t.Fatalf("branch_rebased rows = %d, want 1", len(rebased))
	}
	var adv branchRebasedAdvance
	if err := json.Unmarshal(rebased[0].Payload, &adv); err != nil || !isCleanAdvance(adv) || adv.MergeCommitSHA != rebaseNewHeadSHA {
		t.Fatalf("precondition: branch_rebased = %+v (err %v), want a clean advance to %s", adv, err, rebaseNewHeadSHA)
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Fatalf("precondition: merge-candidate triggers = %d, want 0 (no pass may re-open implement)", n)
	}
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStateSucceeded {
		t.Fatalf("acceptance state after the rebase = %q, want succeeded (a rebase alone re-opens nothing)", got)
	}

	// 5) Option C now admits: the verdict at S is stale against M.
	if w := postRetry(t, seam.s, seam.acceptanceID); w.Code != http.StatusOK {
		t.Fatalf("retry after the rebase status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 1 {
		t.Fatalf("acceptance_reopened rows = %d, want 1", n)
	}

	// 6) The real host-dispatch marker writes a new anchor above the rebase.
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("re-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// 7) The REST prompt serves M.
	w := promptRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt: %v", err)
	}
	if resp.AcceptanceExpectedHeadSHA != rebaseNewHeadSHA {
		t.Errorf("acceptance_expected_head_sha = %q, want the merge commit %q", resp.AcceptanceExpectedHeadSHA, rebaseNewHeadSHA)
	}

	// 8) A real signed verdict binds M.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "second episode, post rebase"), ""); w.Code != 201 {
		t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != rebaseNewHeadSHA {
		t.Errorf("second verdict head_sha = %v, want the merge commit %q", got, rebaseNewHeadSHA)
	}

	// 9) Option C at M refuses.
	if w := postRetry(t, seam.s, seam.acceptanceID); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("retry at M status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
}

// TestAcceptanceE2E_VouchThenRedispatch_BindsVouchedHead drives the #4874 vouch
// half across the real boundary: the REAL vouch-commit handler runs #4856's
// forge probe against an httptest GitHub (PR read + the two compares) and
// appends operator_commit_vouched to the audit chain; the host-dispatch marker
// writes the anchor; the REST prompt serves acceptance_expected_head_sha
// through the shared walk; and a real signed verdict records head_sha through
// the dispatch-bounded binding. Arms:
//
//   - verified_before_dispatch: a verified fast-forward vouch S -> V before the
//     anchor. The prompt names V and the verdict binds V.
//   - verified_after_dispatch: the same vouch AFTER the anchor. The unbounded
//     prompt names V, but the verdict binds S: a vouch after dispatch never
//     re-binds that dispatch's verdict.
//   - not_fast_forward: the forge reports S carries a commit V lacks, so the
//     row is recorded membership-only and both the prompt and the verdict stay
//     on S.
//
// Counterfactual: dropping CategoryOperatorCommitVouched from
// acceptanceBaseMergeCategories serves and binds S in verified_before_dispatch.
func TestAcceptanceE2E_VouchThenRedispatch_BindsVouchedHead(t *testing.T) {
	const (
		headS   = "5e00000000000000000000000000000000000005" // the PR-open head
		headV   = "7e00000000000000000000000000000000000007" // the operator-pushed tip
		foreign = "eeee000000000000000000000000000000000001" // a commit on S that V lacks
	)
	arms := []struct {
		name          string
		vouchAfter    bool
		fastForward   bool
		wantAdvanced  bool
		wantPrompt    string
		wantVerdictAt string
	}{
		{"verified_before_dispatch", false, true, true, headV, headV},
		{"verified_after_dispatch", true, true, true, headV, headS},
		{"not_fast_forward", false, false, false, headS, headS},
	}
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			exampleBytes, _ := readAcceptanceExampleSpec(t)
			seam := buildLocalAcceptanceSeam(t, exampleBytes)
			prURL := "https://github.com/kuhlman-labs/fishhawk/pull/77"
			seam.rr.getRuns[seam.runID].PullRequestURL = &prURL
			seam.rr.getRuns[seam.runID].InstallationID = instID(99)
			forge := &vouchProbeForge{compares: map[string][]string{}, statuses: map[string]int{}}
			forge.setPRHead(headV)
			if arm.fastForward {
				forge.set(headV, headS)
			} else {
				forge.set(headV, headS, foreign)
			}
			forge.set(headS, headV, headV)
			seam.s.cfg.GitHub = newVouchProbeGitHubClient(t, forge)
			ctx := context.Background()

			vouch := func() {
				t.Helper()
				w := postVouchCommit(t, seam.s, seam.runID, vouchCommitRequest{SHA: headV, Reason: "operator remediation commit"}, withVouchOperator)
				if w.Code != http.StatusOK {
					t.Fatalf("vouch status = %d, want 200:\n%s", w.Code, w.Body.String())
				}
				var resp vouchCommitResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode vouch response: %v", err)
				}
				if resp.RecordedHeadAdvanced != arm.wantAdvanced {
					t.Fatalf("precondition: recorded_head_advanced = %v, want %v (note %q)", resp.RecordedHeadAdvanced, arm.wantAdvanced, resp.RecordedHeadAdvanceNote)
				}
				if n := len(seam.au.snapshot(seam.runID, CategoryOperatorCommitVouched)); n != 1 {
					t.Fatalf("operator_commit_vouched rows = %d, want 1", n)
				}
			}

			// 1) PR opened at S; Advance parks acceptance.
			seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": headS})
			o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
			if _, err := o.Advance(ctx, seam.runID); err != nil {
				t.Fatalf("orchestrator advance to acceptance: %v", err)
			}
			// 2) The vouch through the REAL handler, before or after the anchor.
			if !arm.vouchAfter {
				vouch()
			}
			if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
				t.Fatalf("host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if arm.vouchAfter {
				vouch()
			}

			// 3) The REST prompt serves the walked head.
			w := promptRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, "")
			if w.Code != http.StatusOK {
				t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			var resp promptResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode prompt: %v", err)
			}
			if resp.AcceptanceExpectedHeadSHA != arm.wantPrompt {
				t.Errorf("acceptance_expected_head_sha = %q, want %q", resp.AcceptanceExpectedHeadSHA, arm.wantPrompt)
			}

			// 4) A real signed verdict binds the dispatch-bounded head.
			seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
			if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
				localSeamAcceptanceBody(t, "vouch episode"), ""); w.Code != 201 {
				t.Fatalf("ship status = %d, want 201:\n%s", w.Code, w.Body.String())
			}
			if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != arm.wantVerdictAt {
				t.Errorf("verdict head_sha = %v, want %q", got, arm.wantVerdictAt)
			}
		})
	}
}

// The local stage, parent graph and real advance writes share one sequenced
// audit store. Keep the forge wired for the decomposed-child coverage check.
func handMergeAcceptanceSeam(t *testing.T, g *vouchProofGraph) *localAcceptanceSeam {
	t.Helper()
	seam := buildLocalAcceptanceSeam(t, acceptanceExampleWithoutVerify(t))
	parent := seam.rr.getRuns[seam.runID]
	parent.Repo, parent.PullRequestURL, parent.InstallationID = g.run.Repo, g.run.PullRequestURL, g.run.InstallationID
	g.run, g.child.DecomposedFrom = parent, &parent.ID
	seam.rr.getRuns[g.child.ID] = g.child
	g.runs.promptRunRepo = seam.rr
	g.head = orchestrator.ConsolidatedBranch(parent.ID)
	g.first.HeadRef, g.last.HeadRef = g.head, g.head
	g.witness = g.wave()
	g.audit.orderedAuditFake = seam.au
	seam.ar.all[0].Content = admissionPlanBytes(t, nil, []map[string]any{
		allSkipWithBasisCriteria[0],
		{"id": "get-returns-200", "statement": "GET returns 200", "source": "explicit", "source_ref": "#1", "blocking": true},
	})
	seam.s.cfg.AuditRepo, seam.s.cfg.GitHub = g.audit, g.client()
	seam.s.cfg.Orchestrator = &orchestrator.Orchestrator{
		Runs: seam.rr, Audit: g.audit, Artifacts: seam.ar, GitHub: seam.s.cfg.GitHub,
	}
	return seam
}

func (seam *localAcceptanceSeam) admitAndDispatch(t *testing.T, want string) {
	t.Helper()
	if _, err := seam.s.cfg.Orchestrator.Advance(t.Context(), seam.runID); err != nil {
		t.Fatal(err)
	}
	w := postAdmission(t, seam.s, seam.acceptanceID, testOperatorIdentity())
	var resp acceptanceAdmissionResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
		resp.ShortCircuited || !resp.NeedsTarget || !reflect.DeepEqual(resp.TargetHosts, []string{"localhost:8080"}) ||
		resp.ExpectedHeadSHA != want {
		t.Errorf("admission HTTP %d %s, want live localhost target at %s", w.Code, w.Body, want)
	}
	dispatch := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator)
	anchors := seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
	if dispatch.Code != http.StatusOK || len(anchors) != 1 || anchors[0].StageID == nil || *anchors[0].StageID != seam.acceptanceID {
		t.Fatalf("host dispatch HTTP %d %s, want one stage anchor, got %d", dispatch.Code, dispatch.Body, len(anchors))
	}
	t.Logf("admission HTTP %d %s dispatch HTTP %d anchor=%d", w.Code, w.Body, dispatch.Code, anchors[0].Sequence)
}

// A fan-in-only parent has no strict fix-up seed. A membership-only vouch
// cannot bridge P to V even when both subsequent rebases verify cleanly.
func TestAcceptanceE2E_HandBaseMergeThenRebases(t *testing.T) {
	for _, tc := range []struct {
		name, refusal    string
		stop, dispatchAt int
	}{
		{"after-second", "", finalVouchRead, 2},
		{"between", "", finalVouchRead, 1},
		{"foreign-parent", "second parent is not proved on the pinned base", proofBaseRead, 2},
		{"missing-base", "incomplete or malformed", proofCommitRead, 2},
		{"partial-evidence", "incomplete or malformed", proofCommitRead, 2},
		{"retargeted", "fork or retarget", proofCommitRead, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			seam := handMergeAcceptanceSeam(t, g)
			switch tc.name {
			case "foreign-parent":
				g.base.ids = []string{proofA, proofT}
			case "missing-base":
				// Keep the child coverage even when the wave lacks base evidence.
				delete(g.witness, "base_ref")
				delete(g.witness, "base_sha")
			case "partial-evidence":
				delete(g.witness, "base_sha")
			case "retargeted":
				g.first.BaseRef, g.last.BaseRef = "release/X", "release/X"
			}
			seedHandVouch(t, g, false)
			s := seam.s
			verified := tc.refusal == ""
			want := g.prior
			checkHandWalks(t, s, g, want, false)
			resp := postHandVouch(t, s, g, verified, withVouchOperator)
			checkHandCalls(t, g, tc.stop)
			if verified {
				want = g.vouched
			} else if !strings.Contains(resp.RecordedHeadAdvanceNote, tc.refusal) {
				t.Errorf("want refusal %q, got %s", tc.refusal, resp.RecordedHeadAdvanceNote)
			}
			checkHandWalks(t, s, g, want, false)
			var dispatched string
			advanceHandRebases(t, s, g, func(step int, head string) {
				if verified {
					want = head
				}
				checkHandWalks(t, s, g, want, false)
				if step == tc.dispatchAt {
					dispatched = want
					seam.admitAndDispatch(t, dispatched)
				}
			})

			// After R2 the signed prompt is current, even for the R1 episode.
			w := promptRequest(t, s, seam.runID, seam.acceptanceID, seam.priv, "")
			var prompt promptResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &prompt) != nil || prompt.AcceptanceExpectedHeadSHA != want {
				t.Errorf("signed prompt HTTP %d head=%s, want 200 at %s", w.Code, prompt.AcceptanceExpectedHeadSHA, want)
			}
			seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
			body := acceptanceBody{Verdict: "passed", Criteria: critRaw(
				acceptanceCriterionResult{ID: "webhook-fires", Result: "skipped", ExpectationBasis: "validated in webhook_integration_test.go with a fake"},
				acceptanceCriterionResult{ID: "get-returns-200", Result: "passed", Observed: "GET returned 200"},
			)}
			ship := shipAcceptanceRequest(t, s, seam.runID, seam.acceptanceID, seam.priv, []byte(mustJSON(t, body)), "")
			if ship.Code != http.StatusCreated {
				t.Fatalf("signed ship HTTP %d: %s", ship.Code, ship.Body)
			}
			out := lastOutcomePayload(t, seam.au, seam.runID)
			t.Logf("signed prompt HTTP %d head=%s ship HTTP %d verdict=%v head=%v", w.Code, prompt.AcceptanceExpectedHeadSHA, ship.Code, out["verdict"], out["head_sha"])
			if out["head_sha"] != dispatched || out["verdict"] != "passed" {
				t.Errorf("stored verdict=%v head=%v, want passed at dispatch head %s", out["verdict"], out["head_sha"], dispatched)
			}
			for category, count := range map[string]int{
				CategoryAcceptanceDispatched:               1,
				CategoryAcceptanceReopened:                 0,
				CategoryStageMergeCandidateVerifyTriggered: 0,
				lineageIntegrationCommitCategory:           1,
			} {
				if n := len(seam.au.snapshot(seam.runID, category)); n != count {
					t.Errorf("%s rows = %d, want %d", category, n, count)
				}
			}
		})
	}
}

// TestAcceptanceE2E_ScenarioCommitThenFixup_SecondVerdictBindsFixupHead is the
// #4673 cross-layer regression: acceptance -> the stage's own scenario-corpus
// commit S1 -> a fix-up F -> acceptance again. It runs on ONE sequenced audit
// store across orchestrator Advance, the host-dispatch marker (dispatch
// anchors), the REAL acceptance_scenarios_pushed report handler, the
// production fix-up reopen, the REST prompt (the served
// acceptance_expected_head_sha), the signed ship handler (the persisted
// verdict head_sha) and the merge-readiness predicates (acceptanceStaleRefusal
// and acceptanceGateState).
//
// The ordering S1 < F < anchor #2 is the precondition that makes the binder
// observable: a resolver that ranks acceptance_scenarios_pushed above
// fixup_pushed (the pre-#5160 Check Run ordering)
// answers S1, while the chain-sequence seed answers F. Without the fix-up leg,
// or with S1 after F, both orderings agree and the test would pass vacuously.
// The head assertions use t.Errorf so a counterfactual reports the wrong head.
//
// COVERAGE LIMITS. The fixup_pushed row and the re-open are seeded, not driven
// through the report handler: the real succeedFixupPushStage needs an implement
// stage running under a guarded-edge repo, review-obligation rows and a fix-up
// trigger, none of which this seam models. The fix-up leg therefore seeds
// fixup_pushed F and calls reopenAcceptanceOnFixupPush, the same production
// reopen the handler calls at pullrequest.go:1812. The handler-to-reopen call
// site (pullrequest.go:1791-1812) is NOT covered by this test. The scenario
// pushes ARE the real report handler, with no GitHub client wired so the
// ADR-141 report verifier admits, as TestAcceptanceReplayRoundTrip does.
//
// Counterfactual: making newestReportedHeadBySequence rank
// acceptance_scenarios_pushed rows above every other category goes RED on the
// served-head and second-verdict head assertions, naming S1.
func TestAcceptanceE2E_ScenarioCommitThenFixup_SecondVerdictBindsFixupHead(t *testing.T) {
	const (
		headH  = "1a00000000000000000000000000000000000001" // the implement (PR-open) head
		headS1 = "5100000000000000000000000000000000000051" // the first episode's corpus commit
		headF  = "f100000000000000000000000000000000000f01" // the fix-up head
		headS2 = "5200000000000000000000000000000000000052" // the second episode's corpus commit
		branch = "fishhawk/run-x/stage-y"
	)
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildLocalAcceptanceSeam(t, exampleBytes)
	ctx := context.Background()
	scenarioPush := func(head, base string) []byte {
		return []byte(`{"outcome":"acceptance_scenarios_pushed","branch":"` + branch + `","head_sha":"` + head +
			`","base_sha":"` + base + `","scenario_ids":["scenario:issue-101/crit-a"]}`)
	}
	staleRefusal := func() *mergeReadinessRefusal {
		t.Helper()
		ref, err := seam.s.acceptanceStaleRefusal(ctx, seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID])
		if err != nil {
			t.Fatalf("acceptanceStaleRefusal: %v", err)
		}
		return ref
	}

	// 1) The PR opened at H; Advance parks acceptance; the marker writes anchor #1.
	seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": headH, "branch": branch})
	o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
	if _, err := o.Advance(ctx, seam.runID); err != nil {
		t.Fatalf("orchestrator advance to acceptance: %v", err)
	}
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("first host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// 2) Verdict #1 binds H.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "first episode"), ""); w.Code != 201 {
		t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headH {
		t.Fatalf("first verdict head_sha = %v, want the PR-open head %q", got, headH)
	}

	// 3) The stage's own corpus commit S1 through the REAL report handler: a
	//    post-verdict lineage row, no re-open, verdict #1 still bound to H.
	if w := shipPRRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, scenarioPush(headS1, headH), ""); w.Code != http.StatusOK {
		t.Fatalf("first scenarios-pushed status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 0 {
		t.Errorf("acceptance_reopened rows after the corpus commit = %d, want 0 (the stage's own corpus commit never re-opens acceptance)", n)
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headH {
		t.Errorf("verdict #1 head_sha after the corpus commit = %v, want it still bound to %q", got, headH)
	}
	if ref := staleRefusal(); ref != nil {
		t.Errorf("acceptanceStaleRefusal after the corpus commit = %q, want nil (admit)", ref.Code)
	}

	// 4) A fix-up lands F after S1, and the production reopen invalidates verdict #1.
	seam.au.seedEntry(seam.runID, "fixup_pushed", map[string]any{"head_sha": headF, "branch": branch})
	seam.s.reopenAcceptanceOnFixupPush(ctx, seam.runID, headF)
	if got := seam.rr.getStages[seam.acceptanceID].State; got != run.StageStatePending {
		t.Fatalf("acceptance stage state after the fix-up reopen = %q, want pending", got)
	}

	// 5) Between the fix-up and the re-run, merge readiness refuses acceptance_stale.
	ref := staleRefusal()
	if ref == nil {
		t.Fatal("acceptanceStaleRefusal after the fix-up = nil, want acceptance_stale")
	}
	if ref.Code != mergeCodeAcceptanceStale || ref.Details["verified_head_sha"] != headH || ref.Details["current_head_sha"] != headF {
		t.Errorf("refusal = %s verified %v current %v, want %s verified %s current %s",
			ref.Code, ref.Details["verified_head_sha"], ref.Details["current_head_sha"], mergeCodeAcceptanceStale, headH, headF)
	}

	// 6) Re-dispatch (anchor #2, above F). The ordering S1 < F < anchor #2 is
	//    the precondition that distinguishes the binders.
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("re-dispatch host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	scen := seam.au.snapshot(seam.runID, CategoryAcceptanceScenariosPushed)
	fix := seam.au.snapshot(seam.runID, "fixup_pushed")
	anchors := seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
	if len(scen) != 1 || len(fix) != 1 || len(anchors) != 2 {
		t.Fatalf("precondition: scenario/fix-up/anchor rows = %d/%d/%d, want 1/1/2", len(scen), len(fix), len(anchors))
	}
	if scen[0].Sequence >= fix[0].Sequence || fix[0].Sequence >= anchors[1].Sequence {
		t.Fatalf("precondition: sequences S1 %d, F %d, anchor #2 %d must ascend", scen[0].Sequence, fix[0].Sequence, anchors[1].Sequence)
	}

	// The REST prompt serves F: the tree the runner checks out (criterion 1).
	w := promptRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt: %v", err)
	}
	if resp.AcceptanceExpectedHeadSHA != headF {
		t.Errorf("acceptance_expected_head_sha = %q, want the fix-up head %q, not the prior episode's corpus commit %q",
			resp.AcceptanceExpectedHeadSHA, headF, headS1)
	}

	// 7) Verdict #2 binds F, never S1.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "second episode, post fix-up"), ""); w.Code != 201 {
		t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headF {
		t.Errorf("second verdict head_sha = %v, want the fix-up head %q it verified, not the prior episode's corpus commit %q", got, headF, headS1)
	}

	if got, ok, err := seam.s.latestRunHeadSHA(ctx, seam.runID); err != nil || !ok || got != headF {
		t.Errorf("physical head before S2 = (%q, %v, %v), want F %q", got, ok, err, headF)
	}

	// 8) The second episode's own corpus commit S2 is a post-verdict descendant:
	//    verdict #2 stays bound to F and the gate admits.
	if w := shipPRRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, scenarioPush(headS2, headF), ""); w.Code != http.StatusOK {
		t.Fatalf("second scenarios-pushed status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got, ok, err := seam.s.latestRunHeadSHA(ctx, seam.runID); err != nil || !ok || got != headS2 {
		t.Errorf("physical head after S2 = (%q, %v, %v), want S2 %q", got, ok, err, headS2)
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headF {
		t.Errorf("verdict #2 head_sha after its own corpus commit = %v, want it still bound to %q", got, headF)
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 1 {
		t.Errorf("acceptance_reopened rows = %d, want 1 (only the fix-up's; the corpus commits re-open nothing)", n)
	}
	if ref := staleRefusal(); ref != nil {
		t.Errorf("acceptanceStaleRefusal after verdict #2 and S2 = %q, want nil (admit)", ref.Code)
	}
	state, err := seam.s.acceptanceGateState(ctx, seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID])
	if err != nil {
		t.Fatalf("acceptanceGateState: %v", err)
	}
	if state != acceptanceGatePassed {
		t.Errorf("acceptanceGateState = %q, want %q", state, acceptanceGatePassed)
	}
	// 9) Operator retry must see the pass at F as current despite the physical
	// tip S2. Without corpus attribution this returns 200 and adds a reopen.
	outcomes := seam.au.snapshot(seam.runID, CategoryAcceptanceOutcomeRecorded)
	reports := seam.au.snapshot(seam.runID, CategoryAcceptanceScenariosPushed)
	reopens := seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)
	if len(outcomes) != 2 || len(reports) != 2 || len(reopens) != 1 {
		t.Fatalf("precondition: outcomes/reports/reopens = %d/%d/%d, want 2/2/1", len(outcomes), len(reports), len(reopens))
	}
	var report map[string]any
	if err := json.Unmarshal(reports[1].Payload, &report); err != nil {
		t.Fatal(err)
	}
	if reports[1].StageID == nil || *reports[1].StageID != seam.acceptanceID ||
		report["head_sha"] != headS2 || report["base_sha"] != headF || headS2 == headF ||
		anchors[1].Sequence >= outcomes[1].Sequence || outcomes[1].Sequence >= reports[1].Sequence {
		t.Fatalf("precondition: want dispatch #2 < verdict F < own S2 based on F, got report %+v", report)
	}
	stage, err := seam.rr.GetStage(ctx, seam.acceptanceID)
	if err != nil || stage.State != run.StageStateSucceeded || seam.rr.getRuns[seam.runID].State != run.StateRunning {
		t.Fatalf("precondition: want succeeded acceptance on a running run, got stage %+v, err %v", stage, err)
	}
	// Freeze values too. snapshot returns pointers, so comparing the slices
	// alone would miss a rewrite of an existing verdict or dispatch anchor.
	history := func() string {
		t.Helper()
		b, err := json.Marshal(seam.au.snapshot(seam.runID, ""))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	beforeRetry := history()
	w = postRetry(t, seam.s, seam.acceptanceID)
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("corpus-only retry status = %d, want 422 per server/docs/{acceptance,review}.md and docs/api/{v0.openapi.yaml,v0.md}: %s", w.Code, w.Body.String())
	} else {
		if code := decodeErrorCode(t, w); code != "retry_not_applicable" {
			t.Errorf("corpus-only retry code = %q, want retry_not_applicable", code)
		}
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Error.Details["stage_id"] != seam.acceptanceID.String() {
			t.Errorf("corpus-only retry stage_id = %v, decode err %v", env.Error.Details["stage_id"], err)
		}
	}
	stage, err = seam.rr.GetStage(ctx, seam.acceptanceID)
	if err != nil || stage.ID != seam.acceptanceID || stage.State != run.StageStateSucceeded {
		t.Errorf("after corpus-only retry: stage = %+v, err %v, want succeeded", stage, err)
	}
	if history() != beforeRetry {
		t.Error("corpus-only retry changed the audit history")
	}
	for _, before := range [][]*audit.Entry{outcomes, reports, reopens, anchors} {
		category := before[0].Category
		after := seam.au.snapshot(seam.runID, category)
		if !reflect.DeepEqual(after, before) {
			t.Errorf("after corpus-only retry: %s rows = %d, want %d with identical entries", category, len(after), len(before))
		}
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headF {
		t.Errorf("after corpus-only retry: verdict head = %v, want %s", got, headF)
	}
	if state, err := seam.s.acceptanceGateState(ctx, seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID]); err != nil || state != acceptanceGatePassed {
		t.Errorf("after corpus-only retry: gate = %q, err %v, want passed", state, err)
	}
	if ref := staleRefusal(); ref != nil {
		t.Errorf("after corpus-only retry: stale refusal = %+v, want nil", ref)
	}
}

// TestAcceptanceE2E_FixupDuringInFlightEpisode_VerdictStaleUntilReRun is the
// #5163 cross-layer regression: a fix-up F lands while the first acceptance
// episode is in flight, so reopenAcceptanceOnFixupPush (which re-opens only a
// SUCCEEDED stage) writes no acceptance_reopened row, and the episode's verdict
// binds the dispatch-anchored pre-fix-up head H. It runs on ONE sequenced audit
// store across orchestrator Advance, the REAL host-dispatch marker, the REAL
// production reopenAcceptanceOnFixupPush, the signed ship handler, the REAL
// retry handler (Option C), the REST prompt and the merge-readiness predicates
// (acceptanceStaleRefusal and acceptanceGateState).
//
// The precondition that makes the refusal observable: at step 4 the gate alone
// reads `passed` and NO acceptance_reopened row exists, so only the
// fixup_in_episode basis can refuse. Counterfactual: replacing
// acceptanceStaleRefusal's final `return s.acceptanceFixupInEpisodeRefusal(...)`
// with `return nil, nil` goes RED at step 4.
//
// COVERAGE LIMIT, as in the sibling #4673 e2e: the fixup_pushed row is seeded
// and the production reopen called directly; the pullrequest.go
// handler-to-reopen call site is pinned by the
// TestShipPullRequest_FixupPushAfterSettledAcceptance_* tests.
func TestAcceptanceE2E_FixupDuringInFlightEpisode_VerdictStaleUntilReRun(t *testing.T) {
	const (
		headH  = "1a00000000000000000000000000000000000001" // the implement (PR-open) head
		headF  = "f100000000000000000000000000000000000f01" // the fix-up head
		branch = "fishhawk/run-x/stage-y"
	)
	exampleBytes, _ := readAcceptanceExampleSpec(t)
	seam := buildLocalAcceptanceSeam(t, exampleBytes)
	ctx := context.Background()
	staleRefusal := func() *mergeReadinessRefusal {
		t.Helper()
		ref, err := seam.s.acceptanceStaleRefusal(ctx, seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID])
		if err != nil {
			t.Fatalf("acceptanceStaleRefusal: %v", err)
		}
		return ref
	}
	gateState := func() string {
		t.Helper()
		state, err := seam.s.acceptanceGateState(ctx, seam.rr.getRuns[seam.runID], seam.rr.stagesByRunID[seam.runID])
		if err != nil {
			t.Fatalf("acceptanceGateState: %v", err)
		}
		return state
	}

	// 1) The PR opened at H; Advance parks acceptance; the marker writes anchor #1.
	seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": headH, "branch": branch})
	o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
	if _, err := o.Advance(ctx, seam.runID); err != nil {
		t.Fatalf("orchestrator advance to acceptance: %v", err)
	}
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("first host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// 2) The fix-up lands F during the in-flight episode. The production reopen
	//    no-ops on a not-yet-succeeded stage: the #5163 residual's precondition.
	seam.au.seedEntry(seam.runID, "fixup_pushed", map[string]any{"head_sha": headF, "branch": branch})
	seam.s.reopenAcceptanceOnFixupPush(ctx, seam.runID, headF)
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 0 {
		t.Fatalf("precondition: acceptance_reopened rows after the in-flight fix-up = %d, want 0", n)
	}
	if got := seam.rr.getStages[seam.acceptanceID].State; got == run.StageStateSucceeded {
		t.Fatalf("precondition: acceptance stage state after the in-flight fix-up = %q, want not succeeded", got)
	}

	// 3) Verdict #1 ships and binds H (anchor #1, below F): not clamped, but stale.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "first episode, fix-up landed mid-flight"), ""); w.Code != 201 {
		t.Fatalf("first ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headH {
		t.Fatalf("first verdict head_sha = %v, want the dispatch-anchored head %q", got, headH)
	}

	// 4) The gate alone admits, but merge readiness refuses on the
	//    fixup_in_episode basis.
	if state := gateState(); state != acceptanceGatePassed {
		t.Errorf("acceptanceGateState after verdict #1 = %q, want %q (the gate alone admits)", state, acceptanceGatePassed)
	}
	ref := staleRefusal()
	if ref == nil {
		t.Fatal("acceptanceStaleRefusal after the in-flight fix-up = nil, want acceptance_stale (fixup_in_episode)")
	}
	if ref.Code != mergeCodeAcceptanceStale || ref.Details["stale_basis"] != staleBasisFixupInEpisode ||
		ref.Details["verified_head_sha"] != headH || ref.Details["current_head_sha"] != headF ||
		ref.Details["next_step"] != "fishhawk_retry_stage" {
		t.Errorf("refusal = %s basis %v verified %v current %v next %v, want %s %s %s %s fishhawk_retry_stage",
			ref.Code, ref.Details["stale_basis"], ref.Details["verified_head_sha"], ref.Details["current_head_sha"], ref.Details["next_step"],
			mergeCodeAcceptanceStale, staleBasisFixupInEpisode, headH, headF)
	}

	// 5) The named clearing verb works: Option C admits (recorded H != current F)
	//    and writes the re-open; the refusal now rests on that row.
	if w := postRetry(t, seam.s, seam.acceptanceID); w.Code != http.StatusOK {
		t.Fatalf("retry after the in-flight fix-up status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 1 {
		t.Fatalf("acceptance_reopened rows after the retry = %d, want 1", n)
	}
	if ref := staleRefusal(); ref == nil || ref.Details["stale_basis"] != staleBasisAcceptanceReopened {
		t.Errorf("acceptanceStaleRefusal after the retry = %+v, want acceptance_stale on the acceptance_reopened basis", ref)
	}

	// 6) Re-dispatch (anchor #2, above F); the REST prompt serves F.
	if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != 200 {
		t.Fatalf("re-dispatch host-dispatch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	fix := seam.au.snapshot(seam.runID, "fixup_pushed")
	anchors := seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
	if len(fix) != 1 || len(anchors) != 2 || fix[0].Sequence >= anchors[1].Sequence {
		t.Fatalf("precondition: want one fix-up below anchor #2; fix-up rows %d, anchor rows %d", len(fix), len(anchors))
	}
	w := promptRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, "")
	if w.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp promptResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompt: %v", err)
	}
	if resp.AcceptanceExpectedHeadSHA != headF {
		t.Errorf("acceptance_expected_head_sha = %q, want the fix-up head %q", resp.AcceptanceExpectedHeadSHA, headF)
	}

	// 7) Verdict #2 binds F; merge readiness and the gate admit.
	seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
	if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
		localSeamAcceptanceBody(t, "second episode, post fix-up"), ""); w.Code != 201 {
		t.Fatalf("second ship status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != headF {
		t.Errorf("second verdict head_sha = %v, want the fix-up head %q", got, headF)
	}
	if ref := staleRefusal(); ref != nil {
		t.Errorf("acceptanceStaleRefusal after verdict #2 = %q (%v), want nil (admit)", ref.Code, ref.Details["stale_basis"])
	}
	if state := gateState(); state != acceptanceGatePassed {
		t.Errorf("acceptanceGateState after verdict #2 = %q, want %q", state, acceptanceGatePassed)
	}
}

func TestAcceptanceE2E_CorpusReportsAroundHeadAdvance(t *testing.T) {
	const f, s2, s3, g = ahF, ahC, ahS, ahV
	const branch = "fishhawk/run-x/stage-y"
	for _, tc := range []struct {
		name    string
		advance string
		reset   bool
	}{
		{name: "reports_only"},
		{name: "verified_vouch_between_reports", advance: CategoryOperatorCommitVouched},
		{name: "clean_rebase_between_reports", advance: CategoryBranchRebased},
		{name: "vouch_reset", advance: CategoryOperatorCommitVouched, reset: true},
		{name: "rebase_reset", advance: CategoryBranchRebased, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			exampleBytes, _ := readAcceptanceExampleSpec(t)
			seam := buildLocalAcceptanceSeam(t, exampleBytes)
			fSeq := seam.au.seedEntry(seam.runID, "pull_request_opened", map[string]any{"head_sha": f, "branch": branch})
			o := &orchestrator.Orchestrator{Runs: seam.rr, Audit: seam.au}
			if _, err := o.Advance(ctx, seam.runID); err != nil {
				t.Fatalf("advance to acceptance: %v", err)
			}
			if w := postHostDispatch(t, seam.s, seam.runID, seam.acceptanceID, withHostDispatchOperator); w.Code != http.StatusOK {
				t.Fatalf("host dispatch status = %d: %s", w.Code, w.Body)
			}
			seam.rr.getStages[seam.acceptanceID].State = run.StageStateSucceeded
			if w := shipAcceptanceRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv,
				localSeamAcceptanceBody(t, "passed at F"), ""); w.Code != http.StatusCreated {
				t.Fatalf("ship acceptance status = %d: %s", w.Code, w.Body)
			}

			push := func(head, base string) {
				t.Helper()
				payload, err := json.Marshal(map[string]any{
					"outcome": CategoryAcceptanceScenariosPushed, "branch": branch, "head_sha": head,
					"base_sha": base, "scenario_ids": []string{"scenario:issue-101/crit-a"},
				})
				if err != nil {
					t.Fatal(err)
				}
				if w := shipPRRequest(t, seam.s, seam.runID, seam.acceptanceID, seam.priv, payload, ""); w.Code != http.StatusOK {
					t.Fatalf("scenarios-pushed %s status = %d: %s", head, w.Code, w.Body)
				}
			}
			push(s2, f)
			push(s2, f)
			first := seam.au.snapshot(seam.runID, CategoryAcceptanceScenariosPushed)
			if len(first) != 1 {
				t.Fatalf("after S2 replay: report count = %d, want 1", len(first))
			}

			base := s2
			var steps []int64
			switch tc.advance {
			case CategoryOperatorCommitVouched:
				row := ahVerifiedVouch(seam.runID, 0, s2, g)
				steps = append(steps, seam.au.record(seam.runID, nil, row.Category, row.Payload))
				base = g
			case CategoryBranchRebased:
				row := ahClean(seam.runID, 0, 0, s2, g)
				steps = append(steps, seam.au.record(seam.runID, nil, row.Category, row.Payload))
				base = g
			}
			if tc.reset {
				row := ahReset(seam.runID, 0, g, s2)
				steps = append(steps, seam.au.record(seam.runID, nil, row.Category, row.Payload))
				base = s2
			}
			push(s3, base)
			outcomes := seam.au.snapshot(seam.runID, CategoryAcceptanceOutcomeRecorded)
			anchors := seam.au.snapshot(seam.runID, CategoryAcceptanceDispatched)
			reports := seam.au.snapshot(seam.runID, CategoryAcceptanceScenariosPushed)
			if len(outcomes) != 1 || len(anchors) != 1 || len(reports) != 2 {
				t.Fatalf("precondition: outcomes/anchors/reports = %d/%d/%d, want 1/1/2", len(outcomes), len(anchors), len(reports))
			}
			if got := lastOutcomePayload(t, seam.au, seam.runID)["head_sha"]; got != f {
				t.Fatalf("precondition: verdict head = %v, want %s", got, f)
			}
			if n := len(seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)); n != 0 {
				t.Fatalf("precondition: automatic reopen count = %d, want 0", n)
			}
			for i, want := range []struct{ head, base string }{{s2, f}, {s3, base}} {
				var payload map[string]any
				e := reports[i]
				if err := json.Unmarshal(e.Payload, &payload); err != nil || e.StageID == nil || *e.StageID != seam.acceptanceID ||
					payload["head_sha"] != want.head || payload["base_sha"] != want.base {
					t.Fatalf("precondition: report %d = %+v, stage %v, err %v, want %s based on %s", i, payload, e.StageID, err, want.head, want.base)
				}
			}
			seqs := []int64{fSeq, anchors[0].Sequence, outcomes[0].Sequence, reports[0].Sequence}
			seqs = append(seqs, steps...)
			seqs = append(seqs, reports[1].Sequence)
			for i := 1; i < len(seqs); i++ {
				if seqs[i-1] >= seqs[i] {
					t.Fatalf("precondition: audit rows out of order: %v", seqs)
				}
			}

			wantStatus, wantState, wantReopens := http.StatusUnprocessableEntity, run.StageStateSucceeded, 0
			if tc.advance != "" && !tc.reset {
				wantStatus, wantState, wantReopens = http.StatusOK, run.StageStatePending, 1
			}
			w := postRetry(t, seam.s, seam.acceptanceID)
			if w.Code != wantStatus {
				t.Errorf("retry status = %d, want %d: %s", w.Code, wantStatus, w.Body)
			}
			if w.Code == http.StatusUnprocessableEntity {
				if code := decodeErrorCode(t, w); code != "retry_not_applicable" {
					t.Errorf("retry code = %q, want retry_not_applicable", code)
				}
			}
			stage, err := seam.rr.GetStage(ctx, seam.acceptanceID)
			if err != nil || stage.State != wantState {
				t.Errorf("stage state = %v, err %v, want %q", stage, err, wantState)
			}
			reopens := seam.au.snapshot(seam.runID, CategoryAcceptanceReopened)
			if len(reopens) != wantReopens {
				t.Errorf("reopen rows = %d, want %d", len(reopens), wantReopens)
			}
			for _, entry := range reopens {
				if entry.StageID == nil || *entry.StageID != seam.acceptanceID || entry.Sequence <= reports[1].Sequence {
					t.Errorf("reopen is not scoped to acceptance after S3: %+v", entry)
				}
			}
			for _, before := range [][]*audit.Entry{outcomes, reports, anchors} {
				if after := seam.au.snapshot(seam.runID, before[0].Category); !reflect.DeepEqual(after, before) {
					t.Errorf("after retry: %s rows = %d, want %d with identical entries", before[0].Category, len(after), len(before))
				}
			}
		})
	}
}
