package run_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Independent uploaded bytes. JSONB will change their spelling.
const defectPlan = `{
 "plan_version": "standard_v1",
 "ticket_reference": {"type":"github_issue","url":"https://github.com/example/widget/issues/1","id":"example/widget#1"},
 "generated_by":{"agent":"claude-code","model":"model","timestamp":"2026-01-01T09:00:00Z"},
 "summary":"Update the widget README.",
 "scope":{"files":[{"path":"README.md","operation":"modify"}]},
 "approach":[{"step":1,"description":"Edit README.md."},{"step":2,"description":"Review README.md."}],
 "verification":{"test_strategy":"Read the rendered page.","rollback_plan":"Revert the PR.",
 "acceptance_criteria":[{"id":"run-readable","statement":"Run is readable.","source":"explicit","source_ref":"example/widget#1","blocking":true,"verify_hint":"GET /v0/runs/{run_id} -> 200"}]},
 "predicted_runtime_minutes":5,"predicted_runtime_confidence":"high"
}`

const defectWorkflow = `version: "2"
workflows:
  feature_change:
    description: Update a widget.
    autonomy: low
    stages:
      - id: plan
        type: plan
        executor: {agent: claude-code}
        inputs: [{source: github_issue, required: true}]
        produces: [{artifact: plan, schema: standard_v1}]
        gates:
          - type: approval
            approvals: {count: 1, not: [author, agent]}
      - id: implement
        type: implement
        executor: {agent: claude-code}
        inputs: [{artifact: plan, from_stage: plan}]
        produces: [{artifact: pull_request}]
`

func defectOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func defectSQL(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	_, err := pool.Exec(t.Context(), query, args...)
	defectOK(t, err)
}

func defectJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func defectObject(b []byte) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		panic(err)
	}
	return obj
}

type defectFixture struct {
	pool            *pgxpool.Pool
	repo            run.Repository
	store           run.PlanDefectStore
	owner, reporter *run.Run
	gate, stage     *run.Stage
	artifact        *artifact.Artifact
	auth            run.PlanDefectAuthority
}

func defectPolicy() run.PlanDefectPolicy {
	return run.PlanDefectPolicy{
		Gate: func(r *run.Run) (run.PlanDefectGate, error) {
			if len(r.WorkflowSpec) == 0 {
				return run.PlanDefectGate{AllowComments: true}, nil
			}
			parsed, err := spec.ParseBytes(r.WorkflowSpec)
			if err != nil {
				return run.PlanDefectGate{}, err
			}
			for _, stage := range parsed.Workflows[r.WorkflowID].Stages {
				if string(stage.Type) == "plan" {
					for _, gate := range stage.Gates {
						if gate.Type == spec.GateTypeApproval {
							return run.PlanDefectGate{Approvals: gate.Approvals}, nil
						}
					}
				}
			}
			return run.PlanDefectGate{}, errors.New("missing gate")
		},
		Validate: func(_ *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
			if len(events) == 0 {
				return errors.New("missing decisions")
			}
			for _, step := range p.Approach {
				if int64(step.Step) == refs.Step {
					return nil
				}
			}
			return errors.New("missing step")
		},
	}
}

func (f *defectFixture) transition(t *testing.T, st *run.Stage, states ...run.StageState) *run.Stage {
	t.Helper()
	for _, state := range states {
		next, err := f.repo.TransitionStage(t.Context(), st.ID, state, nil)
		defectOK(t, err)
		st = next
	}
	return st
}

func (f *defectFixture) event(t *testing.T, st *run.Stage, cat string, kind audit.ActorKind, subject *string, payload any) *audit.Entry {
	t.Helper()
	entry, err := audit.NewPostgresRepository(f.pool).AppendChained(t.Context(), audit.ChainAppendParams{
		RunID: st.RunID, StageID: &st.ID, Timestamp: time.Now().UTC(), Category: cat, ActorKind: &kind, ActorSubject: subject, Payload: defectJSON(payload)})
	defectOK(t, err)
	return entry
}

func (f *defectFixture) upload(t *testing.T, body string) *artifact.Artifact {
	t.Helper()
	a, err := artifact.NewPostgresRepository(f.pool).Create(t.Context(), artifact.CreateParams{
		StageID: f.gate.ID, Kind: artifact.KindPlan, SchemaVersion: new("standard_v1"), Content: json.RawMessage(body), ContentHash: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))})
	defectOK(t, err)
	return a
}

func (f *defectFixture) dispatchAndUpload(t *testing.T, body string) {
	t.Helper()
	f.gate = f.transition(t, f.gate, run.StageStateDispatched, run.StageStateRunning)
	a := f.upload(t, body)
	f.artifact = a
	f.event(t, f.gate, "plan_generated", audit.ActorSystem, nil, map[string]any{"run_id": f.owner.ID, "stage_id": f.gate.ID, "artifact_id": a.ID, "schema_version": "standard_v1", "content_hash": a.ContentHash, "size_bytes": len(body)})
}

func (f *defectFixture) generate(t *testing.T, body string) {
	t.Helper()
	f.dispatchAndUpload(t, body)
	f.gate = f.transition(t, f.gate, run.StageStateAwaitingApproval)
}

func (f *defectFixture) vote(t *testing.T, subject string, required, eligible int, surface approval.Surface, delegated, old bool) {
	t.Helper()
	appendAudit := f.submitVote(t, subject, required, eligible, surface, delegated, old)
	appendAudit()
}

func (f *defectFixture) submitVote(t *testing.T, subject string, required, eligible int, surface approval.Surface, delegated, old bool) func() {
	t.Helper()
	var comment *string
	if surface == approval.SurfaceAPI {
		comment = new("Reviewed the widget plan.")
	}
	res, err := approval.NewPostgresRepository(f.pool).Submit(t.Context(), approval.SubmitParams{
		StageID: f.gate.ID, ApproverSubject: subject, Decision: approval.DecisionApprove, Surface: surface,
		Comment: comment,
	})
	defectOK(t, err)
	if !res.Inserted {
		t.Fatal("expected a distinct persisted vote")
	}
	kind, class, channel := audit.ActorUser, "eligible", "api"
	d := map[string]any{
		"stage_id": res.Approval.StageID, "approver": subject, "decision": res.Approval.Decision, "surface": surface,
	}
	if delegated {
		kind, class, channel = audit.ActorAgent, "agent", "delegated"
		d["delegated"] = "may_approve"
		d["on_behalf_of"] = "github:other"
	}
	if old {
		d["amend_acceptance_criteria"] = []any{map[string]any{"id": "old"}}
	}
	if surface == approval.SurfaceAPI {
		d["comment"] = res.Approval.Comment
		d["identity"] = map[string]any{"subject": subject, "provider": "github"}
		d["channel"] = channel
		if required > 0 {
			d["predicate_snapshot"] = map[string]any{"identity": d["identity"], "submitter_class": class, "channel": channel, "count_required": required, "count_eligible": eligible, "quorum_reached": eligible >= required && !delegated}
		}
	} else {
		f.gate = f.transition(t, f.gate, run.StageStateSucceeded)
	}
	return func() { f.event(t, f.gate, "approval_submitted", kind, &subject, d) }
}

func (f *defectFixture) issue(t *testing.T) {
	t.Helper()
	b := mcptoken.Binding{StageID: f.stage.ID, StageAttempt: run.StageAttemptToken(f.stage.DispatchedAt), BaseSHA: strings.Repeat("a", 40)}
	tokens := mcptoken.NewPostgresRepository(f.pool)
	tok, err := tokens.Issue(t.Context(), mcptoken.IssueParams{RunID: f.reporter.ID,
		AccountID: f.reporter.AccountID, Scopes: []string{"mcp:read", "write:plan-defects"}, Binding: &b})
	defectOK(t, err)
	verified, err := tokens.Authenticate(t.Context(), tok.PlainText)
	defectOK(t, err)
	if verified.ID != tok.ID || verified.RunID != f.reporter.ID || verified.Binding == nil || *verified.Binding != b {
		t.Fatal("authenticated grant differs from issued attempt")
	}
	f.auth = run.PlanDefectAuthority{RunID: f.reporter.ID, StageID: b.StageID, StageAttempt: b.StageAttempt, TokenID: tok.ID, BaseSHA: b.BaseSHA, Subject: "mcp:run:" + f.reporter.ID.String()}
}

func (f *defectFixture) implement(t *testing.T, seq int) {
	t.Helper()
	st, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{RunID: f.reporter.ID, Sequence: seq, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
	defectOK(t, err)
	f.stage = f.transition(t, st, run.StageStateDispatched, run.StageStateRunning)
	f.issue(t)
}

func newDefect(t *testing.T, pool *pgxpool.Pool, mode string) *defectFixture {
	t.Helper()
	ctx := t.Context()
	repo := run.NewPostgresRepository(pool)
	f := &defectFixture{pool: pool, repo: repo, store: repo.(run.PlanDefectStore)}
	workflow := defectWorkflow
	required := 1
	surface := approval.SurfaceAPI
	switch mode {
	case "legacy", "delegated-legacy", "slash", "reply", "reaction":
		workflow = ""
		required = 0
		if mode == "slash" || mode == "reaction" {
			surface = approval.SurfaceGitHubComment
		}
		if mode == "reply" {
			surface = approval.SurfaceGitHubReplyComment
		}
	case "two", "reached-first", "mixed", "revised-two", "delegated-mixed":
		workflow = strings.Replace(workflow, "count: 1", "count: 2", 1)
		required = 2
	}
	row, err := repo.CreateRun(ctx, run.CreateRunParams{Repo: "example/widget", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", WorkflowSpec: []byte(workflow), TriggerSource: run.TriggerCLI})
	defectOK(t, err)
	if mode == "tenant" {
		account := uuid.New()
		defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES ($1,$2)", account, "acct-"+account.String()[:8])
		defectSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", account, row.ID)
	}
	f.owner, err = repo.TransitionRun(ctx, row.ID, run.StateRunning)
	defectOK(t, err)
	f.gate, err = repo.CreateStage(ctx, run.CreateStageParams{RunID: row.ID, Sequence: 1, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code", RequiresApproval: true})
	defectOK(t, err)
	if mode == "revised" || mode == "mixed" || mode == "revised-two" || mode == "revised-scope-retry" {
		f.generate(t, strings.Replace(defectPlan, "Update the widget", "Update the old widget", 1))
		f.vote(t, "github:discarded", 2, 1, surface, false, true)
		f.event(t, f.gate, "plan_revised", audit.ActorUser, new("github:editor"), map[string]any{"stage_id": f.gate.ID})
		f.gate = f.transition(t, f.gate, run.StageStatePending)
	}
	if mode == "revised-scope-retry" {
		// Scope refusal follows plan_generated but precedes awaiting approval.
		f.dispatchAndUpload(t, strings.ReplaceAll(defectPlan, "README.md", "other.md"))
		f.event(t, f.gate, "plan_scope_retry", audit.ActorSystem, nil, map[string]any{"stage_id": f.gate.ID})
		_, err = run.FailStage(ctx, repo, f.gate.ID, run.FailureA, "plan_scope_regression_retry")
		defectOK(t, err)
		f.gate, err = repo.RetryStage(ctx, f.gate.ID, run.StageStatePending)
		defectOK(t, err)
	}
	body := defectPlan
	if mode == "fanout" || mode == "retry-fanout" {
		obj := defectObject([]byte(body))
		obj["decomposition"] = planfixture.Decomposed()["decomposition"]
		body = string(defectJSON(obj))
	}
	f.generate(t, body)
	var delayedAudit func()
	if mode == "reached-first" {
		// The first voter observes one vote, then pauses before audit append.
		delayedAudit = f.submitVote(t, "github:first", 2, 1, surface, false, false)
	}
	if mode == "two" || mode == "revised-two" {
		f.vote(t, "github:first", 2, 1, surface, false, false)
	}
	if mode == "delegated-first" || mode == "delegated-mixed" {
		f.vote(t, "agent:delegated", required, 0, surface, true, false)
	}
	f.vote(t, "github:reviewer", required, required, surface, mode == "delegated-legacy", false)
	if delayedAudit != nil {
		delayedAudit()
	}
	if surface == approval.SurfaceAPI {
		f.gate = f.transition(t, f.gate, run.StageStateSucceeded)
	}
	f.reporter = f.owner
	if mode == "inherited" || mode == "fanout" || mode == "retry-fanout" {
		f.owner, err = repo.TransitionRun(ctx, row.ID, run.StateFailed)
		defectOK(t, err)
		params := run.ChildParamsFrom(f.owner)
		if mode != "inherited" {
			params.DecomposedFrom, params.SliceIndex = &f.owner.ID, new(1)
		}
		child, err := repo.CreateRun(ctx, params)
		defectOK(t, err)
		if mode == "retry-fanout" {
			child, err = repo.CreateRun(ctx, run.ChildParamsFrom(child))
			defectOK(t, err)
		}
		f.reporter, err = repo.TransitionRun(ctx, child.ID, run.StateRunning)
		defectOK(t, err)
	}
	f.implement(t, 3)
	return f
}

func (f *defectFixture) snapshot(t *testing.T) run.PlanDefectSnapshot {
	t.Helper()
	var s run.PlanDefectSnapshot
	ctx := t.Context()
	ids := []uuid.UUID{f.reporter.ID}
	if f.owner.ID != f.reporter.ID {
		if *f.reporter.ParentRunID != f.owner.ID {
			ids = append(ids, *f.reporter.ParentRunID)
		}
		ids = append(ids, f.owner.ID)
	}
	for _, id := range ids {
		r, err := f.repo.GetRun(ctx, id)
		defectOK(t, err)
		stages, err := f.repo.ListStagesForRun(ctx, id)
		defectOK(t, err)
		s.Lineage = append(s.Lineage, run.PlanDefectRun{Run: r, Stages: stages})
	}
	var err error
	s.Artifacts, err = artifact.NewPostgresRepository(f.pool).ListForStage(ctx, f.gate.ID)
	defectOK(t, err)
	s.Approvals, err = approval.NewPostgresRepository(f.pool).ListForStage(ctx, f.gate.ID)
	defectOK(t, err)
	s.Entries, err = audit.NewPostgresRepository(f.pool).ListForRun(ctx, f.owner.ID)
	defectOK(t, err)
	return s
}

func (f *defectFixture) params(t *testing.T) run.PlanDefectAppendParams {
	t.Helper()
	return f.prove(t, f.snapshot(t), defectPolicy(), 1)
}

func (f *defectFixture) prove(t *testing.T, s run.PlanDefectSnapshot, policy run.PlanDefectPolicy, step int64) run.PlanDefectAppendParams {
	t.Helper()
	p, err := run.ProvePlanDefect(s, f.auth, run.PlanDefectTargets{Step: step}, policy)
	defectOK(t, err)
	if p.ArtifactID() != f.artifact.ID {
		t.Fatal("selected a different generation")
	}
	return run.PlanDefectAppendParams{Proof: p, Report: run.PlanDefectReport{Step: step, Assumption: "widget readme", Remedy: "contract",
		Evidence: []run.PlanDefectEvidence{{Kind: "command", Command: "true", ExitStatus: new(int64(0)), OutputExcerpt: new("")}}}}
}

func (f *defectFixture) counts(t *testing.T, sources, indices int) {
	t.Helper()
	var gotSources, gotIndices int
	defectOK(t, f.pool.QueryRow(t.Context(), `SELECT
  (SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='plan_defect'),
  (SELECT count(*) FROM plan_defects WHERE run_id=$1)`, f.reporter.ID).Scan(&gotSources, &gotIndices))
	if gotSources != sources || gotIndices != indices {
		t.Errorf("committed sources/index = %d/%d, want %d/%d", gotSources, gotIndices, sources, indices)
	}
}

func (f *defectFixture) refuse(t *testing.T, p run.PlanDefectAppendParams, want error) {
	t.Helper()
	receipt, err := f.store.AppendPlanDefect(t.Context(), p)
	if receipt != nil || !errors.Is(err, want) {
		t.Errorf("receipt=%t error=%v, want no receipt and %v", receipt != nil, err, want)
	}
	f.counts(t, 0, 0)
}

func (f *defectFixture) accept(t *testing.T, p run.PlanDefectAppendParams) *run.PlanDefectReceipt {
	t.Helper()
	r, err := f.store.AppendPlanDefect(t.Context(), p)
	defectOK(t, err)
	if r == nil || r.Sequence <= 0 || r.StageID != f.stage.ID || r.PlanArtifactID != f.artifact.ID || r.BaseSHA != f.auth.BaseSHA || r.StageAttempt != f.auth.StageAttempt {
		t.Fatal("missing or misbound receipt")
	}
	return r
}

func TestPlanDefectApprovalProof(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("boundary", func(t *testing.T) { defectProofBoundaries(t, pool) })
	t.Run("refuse", func(t *testing.T) { defectProofRefusals(t, pool) })
	t.Run("lineage", func(t *testing.T) { defectLineageRefusals(t, pool) })
	t.Run("escalated-quorum", func(t *testing.T) {
		f := newDefect(t, pool, "revised-two")
		for _, predicate := range []string{"escalated_member_of", "min_permission"} {
			t.Run(predicate, func(t *testing.T) {
				s := f.snapshot(t)
				// The first fresh voter qualified at submission. At the
				// second count the discarded voter could have replaced them.
				for _, e := range s.Entries[4:6] {
					p := defectObject(e.Payload)["predicate_snapshot"].(map[string]any)
					p["escalated"], p["predicate_result"] = true, "satisfied"
					if predicate == "escalated_member_of" {
						p[predicate], p["member_resolved"] = []string{"example/reviewers"}, true
					} else {
						p[predicate], p["resolved_permission"] = "write", "write"
					}
					defectField(e, "predicate_snapshot", p)
				}
				t.Log("If escalated quorum proof changes, update Refusals in docs/api/v0.md")
				defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)

				// Three eligible subjects force both fresh votes to count.
				reached := s.Entries[5]
				p := defectObject(reached.Payload)["predicate_snapshot"].(map[string]any)
				p["count_eligible"] = 3
				defectField(reached, "predicate_snapshot", p)
				f.prove(t, s, defectPolicy(), 1)

				// An older rejection cannot explain a fourth approval.
				rejected := *s.Approvals[0]
				rejected.ID, rejected.ApproverSubject, rejected.Decision = uuid.New(), "github:other", approval.DecisionReject
				s.Approvals = append(s.Approvals, &rejected)
				p["count_eligible"] = 4
				defectField(reached, "predicate_snapshot", p)
				defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
			})
		}
	})
	t.Run("revised-scope-retry", func(t *testing.T) {
		t.Log("If retry proof changes, update the Refusals guidance in docs/api/v0.md")
		f := newDefect(t, pool, "revised-scope-retry")
		s := f.snapshot(t)
		f.accept(t, f.prove(t, s, defectPolicy(), 1))
		f.counts(t, 1, 1)

		// The refused upload must still match its pre-dispatch artifact.
		defectField(s.Entries[3], "content_hash", f.artifact.ContentHash)
		defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
	})
	for _, mode := range []string{"api", "revised", "inherited", "fanout", "retry-fanout"} {
		for _, offset := range []time.Duration{-time.Hour, time.Hour} {
			t.Run(mode+"/skew/"+offset.String(), func(t *testing.T) {
				f := newDefect(t, pool, mode)
				stamp := f.stage.DispatchedAt.Add(offset)
				if offset < 0 {
					stamp = f.gate.DispatchedAt.Add(offset)
				}
				defectSQL(t, pool, "UPDATE stages SET ended_at=$1 WHERE id=$2", stamp, f.gate.ID)
				f.accept(t, f.params(t))
				f.counts(t, 1, 1)
			})
		}
	}
	for _, mode := range []string{"api", "legacy", "two", "reached-first", "mixed", "revised-two", "delegated-mixed", "delegated-first", "delegated-legacy", "slash", "reply", "reaction", "revised", "inherited", "ended-before-submission", "ended-after-report-dispatch"} {
		t.Run(mode, func(t *testing.T) {
			f := newDefect(t, pool, mode)
			if strings.HasPrefix(mode, "ended-") {
				stamp := f.stage.DispatchedAt.Add(time.Hour)
				if mode == "ended-before-submission" {
					stamp = f.gate.DispatchedAt.Add(-time.Hour)
				}
				defectSQL(t, pool, "UPDATE stages SET ended_at=$1 WHERE id=$2", stamp, f.gate.ID)
			}
			s := f.snapshot(t)
			if mode == "api" && fmt.Sprintf("%x", sha256.Sum256(s.Artifacts[0].Content)) == s.Artifacts[0].ContentHash {
				t.Fatal("expected JSONB spelling to differ from original upload")
			}
			if mode == "mixed" || mode == "delegated-mixed" {
				p, err := run.ProvePlanDefect(s, f.auth, run.PlanDefectTargets{Step: 1}, defectPolicy())
				if p != nil || !errors.Is(err, run.ErrPlanDefectPlanUnavailable) {
					t.Error("reached 2-of-2 with only one fresh eligible subject was accepted")
				}
				f.counts(t, 0, 0)
				return
			}
			policy := defectPolicy()
			validate := policy.Validate
			policy.Validate = func(owner *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
				for _, e := range events {
					if defectObject(e.Payload)["amend_acceptance_criteria"] != nil {
						return errors.New("included earlier amendment")
					}
				}
				if mode == "two" || mode == "reached-first" || mode == "revised-two" || mode == "delegated-first" {
					if len(events) != 2 || events[0].Sequence >= events[1].Sequence {
						return errors.New("lost ordered decisions")
					}
				}
				return validate(owner, p, events, refs)
			}
			f.accept(t, f.prove(t, s, policy, 1))
			f.counts(t, 1, 1)
		})
	}
}

func (f *defectFixture) chain(t *testing.T) []*audit.Entry {
	t.Helper()
	entries, err := audit.NewPostgresRepository(f.pool).ListForRun(t.Context(), f.reporter.ID)
	defectOK(t, err)
	var prev *string
	for _, e := range entries {
		hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp, Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: prev})
		defectOK(t, err)
		if !reflect.DeepEqual(e.PrevHash, prev) || e.EntryHash != hash {
			t.Errorf("invalid hash link at sequence %d", e.Sequence)
		}
		prev = &e.EntryHash
	}
	return entries
}

func defectDenyProof(t *testing.T, s run.PlanDefectSnapshot, a run.PlanDefectAuthority, want error) {
	t.Helper()
	proof, err := run.ProvePlanDefect(s, a, run.PlanDefectTargets{Step: 1}, defectPolicy())
	if proof != nil || !errors.Is(err, want) {
		t.Errorf("proof=%t err=%v, want refusal %v", proof != nil, err, want)
	}
}

func defectLineageRefusals(t *testing.T, pool *pgxpool.Pool) {
	f := newDefect(t, pool, "fanout")
	t.Run("parent-pin", func(t *testing.T) {
		s := f.snapshot(t)
		child := s.Lineage[0].Run
		child.ParentRunID = new(uuid.New())
		child.DecomposedFrom = child.ParentRunID
		defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
	})
	for _, name := range []string{"missing", "foreign", "repo", "account", "cycle", "parent", "missing-index", "missing-link", "foreign-link", "negative", "overflow", "no-decomposition", "local-trap", "depth", "ambiguous"} {
		t.Run(name, func(t *testing.T) {
			s := f.snapshot(t)
			child, parent := s.Lineage[0].Run, s.Lineage[1].Run
			switch name {
			case "missing":
				s.Lineage[1].Run = nil
			case "foreign":
				parent.ID = uuid.New()
			case "repo":
				parent.Repo = "other/widget"
			case "account":
				child.AccountID = uuid.NewString()
			case "cycle":
				parent.ParentRunID = &child.ID
			case "parent":
				child.ParentRunID = nil
			case "missing-index":
				child.SliceIndex = nil
			case "missing-link":
				child.DecomposedFrom = nil
			case "foreign-link":
				child.DecomposedFrom = new(uuid.New())
			case "negative":
				child.SliceIndex = new(-1)
			case "overflow":
				child.SliceIndex = new(2)
			case "no-decomposition":
				s.Artifacts[0].Content = []byte(defectPlan)
			case "local-trap":
				gate := *f.gate
				gate.ID, gate.RunID = uuid.New(), child.ID
				s.Lineage[0].Stages = append([]*run.Stage{&gate}, s.Lineage[0].Stages...)
			case "depth", "ambiguous":
				count := 7
				if name == "ambiguous" {
					count = 1
				}
				for range count {
					hop := &run.Run{ID: uuid.New(), ParentRunID: child.ParentRunID, Repo: child.Repo}
					child.ParentRunID = &hop.ID
					if name == "depth" {
						child.DecomposedFrom, child.SliceIndex = nil, nil
					} else {
						child.DecomposedFrom = &hop.ID
					}
					s.Lineage = append([]run.PlanDefectRun{s.Lineage[0], {Run: hop}}, s.Lineage[1:]...)
				}
			}
			defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
		})
	}
}

func defectProofRefusals(t *testing.T, pool *pgxpool.Pool) {
	f := newDefect(t, pool, "api")
	for _, name := range []string{"unknown-prior-submission", "unknown-prior-creation"} {
		t.Run(name, func(t *testing.T) {
			s := f.snapshot(t)
			if name == "unknown-prior-submission" {
				v := *s.Approvals[0]
				v.ID, v.SubmittedAt, v.ApproverSubject = uuid.New(), time.Time{}, "github:undated"
				s.Approvals = append(s.Approvals, &v)
			} else {
				a := *s.Artifacts[0]
				a.ID, a.CreatedAt = uuid.New(), time.Time{}
				s.Artifacts = append(s.Artifacts, &a)
			}
			defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
		})
	}
	t.Run("legacy-malformed-spec", func(t *testing.T) {
		legacy := newDefect(t, pool, "legacy")
		s := legacy.snapshot(t)
		s.Lineage[0].Run.WorkflowSpec = []byte("bad: [")
		defectDenyProof(t, s, legacy.auth, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("row-surface", func(t *testing.T) {
		s := f.snapshot(t)
		s.Approvals[0].Surface = approval.SurfaceUI
		defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("insufficient-count", func(t *testing.T) {
		two := newDefect(t, pool, "two")
		s := two.snapshot(t)
		d := s.Entries[2]
		snap := defectObject(d.Payload)["predicate_snapshot"].(map[string]any)
		snap["count_eligible"] = 1
		defectField(d, "predicate_snapshot", snap)
		defectDenyProof(t, s, two.auth, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("reached-first-membership-mismatch", func(t *testing.T) {
		two := newDefect(t, pool, "reached-first")
		s := two.snapshot(t)
		reached := s.Entries[1]
		snap := defectObject(reached.Payload)["predicate_snapshot"].(map[string]any)
		snap["min_permission"], snap["predicate_result"] = "write", "satisfied"
		defectField(reached, "predicate_snapshot", snap)
		defectDenyProof(t, s, two.auth, run.ErrPlanDefectPlanUnavailable)
	})
	// Each arm gets a private, fully joined snapshot. Keep the other
	// generation identifiers equal even for a noncanonical upload hash.
	for _, name := range []string{
		"gate-missing", "duplicate-gate", "gate-type", "ungated", "wrong-type", "gate-state", "gate-run", "dispatch-missing", "dispatch-zero", "ended-missing", "spec-unreadable",
		"missing-artifact", "artifact-id", "artifact-stage", "artifact-kind", "artifact-schema", "nil-schema", "content", "before-dispatch", "dispatch-tie", "missing-creation", "creation-tie", "report-tie", "early-vote", "late-vote", "tied-candidates", "before-vote", "after-vote", "after-success",
		"no-generation", "duplicate-generation", "malformed-generation", "actor", "generation-run", "generation-stage", "generation-account", "generation-subject", "generation-envelope", "hash-prefix", "hash-case", "artifact-hash", "empty-hash",
		"no-vote", "pr-only", "reject", "conflict", "old-vote", "vote-stage", "missing-submission", "vote-id", "duplicate-subject", "missing-decision", "event-only", "extra-vote", "duplicate-decision", "decision-run", "decision-stage", "decision-actor", "decision-actor-missing", "identity-null", "identity", "decision-malformed", "surface", "comment", "delegated", "missing-snapshot", "malformed-snapshot", "reversed", "duplicate-sequence", "unsorted", "late-revision", "stale-copy",
	} {
		t.Run(name, func(t *testing.T) {
			s := f.snapshot(t)
			g, st := s.Lineage[0].Stages[0], s.Lineage[0].Stages[1]
			a, v := s.Artifacts[0], s.Approvals[0]
			gen, d := s.Entries[0], s.Entries[1]
			switch name {
			case "gate-missing":
				s.Lineage[0].Stages = s.Lineage[0].Stages[1:]
			case "duplicate-gate":
				other := *g
				other.ID, g.Sequence = uuid.New(), 2
				s.Lineage[0].Stages = []*run.Stage{&other, g, st}
			case "gate-type":
				g.Gate = &run.Gate{Kind: run.GateKindCheck}
			case "ungated":
				g.RequiresApproval = false
			case "wrong-type":
				g.Type = run.StageTypeReview
			case "gate-state":
				g.State = run.StageStateAwaitingApproval
			case "gate-run":
				g.RunID = uuid.New()
			case "dispatch-missing":
				g.DispatchedAt = nil
			case "dispatch-zero":
				g.DispatchedAt = new(time.Time)
			case "ended-missing":
				g.EndedAt = nil
			case "spec-unreadable":
				s.Lineage[0].Run.WorkflowSpec = []byte("bad: [")
			case "missing-artifact":
				s.Artifacts = nil
			case "artifact-id":
				a.ID = uuid.Nil
				defectField(gen, "artifact_id", a.ID)
			case "artifact-stage":
				a.StageID = uuid.New()
			case "artifact-kind":
				a.Kind = artifact.Kind("pull_request")
			case "artifact-schema":
				a.SchemaVersion = new("other")
			case "nil-schema":
				a.SchemaVersion = nil
			case "content":
				a.Content = []byte("{}")
			case "before-dispatch":
				a.CreatedAt = g.DispatchedAt.Add(-time.Second)
			case "dispatch-tie":
				a.CreatedAt = *g.DispatchedAt
			case "missing-creation":
				a.CreatedAt = time.Time{}
			case "creation-tie":
				v.SubmittedAt = a.CreatedAt
			case "report-tie":
				v.SubmittedAt = *st.DispatchedAt
			case "early-vote":
				v.SubmittedAt = a.CreatedAt.Add(-time.Nanosecond)
			case "late-vote":
				v.SubmittedAt = st.DispatchedAt.Add(time.Second)
			case "tied-candidates", "before-vote", "after-vote", "after-success":
				other := *a
				other.ID = uuid.New()
				switch name {
				case "before-vote":
					other.CreatedAt = v.SubmittedAt.Add(-time.Nanosecond)
				case "after-vote":
					other.CreatedAt = v.SubmittedAt.Add(time.Nanosecond)
				case "after-success":
					other.CreatedAt = st.DispatchedAt.Add(time.Hour)
				}
				s.Artifacts = append([]*artifact.Artifact{&other}, a)
			case "no-generation":
				s.Entries = s.Entries[1:]
			case "duplicate-generation":
				dup := *gen
				dup.Sequence = d.Sequence
				d.Sequence++
				s.Entries = []*audit.Entry{gen, &dup, d}
			case "malformed-generation":
				gen.Payload = []byte("{")
			case "actor":
				gen.ActorKind = new(audit.ActorUser)
			case "generation-run":
				gen.RunID = new(uuid.New())
			case "generation-stage":
				gen.StageID = new(uuid.New())
			case "generation-account":
				gen.AccountID = new(uuid.New())
			case "generation-subject":
				gen.ActorKind = nil
			case "generation-envelope":
				gen.StageID = nil
			case "hash-prefix", "hash-case", "artifact-hash":
				bad := map[string]string{"hash-prefix": "sha256:" + a.ContentHash, "hash-case": strings.ToUpper(a.ContentHash), "artifact-hash": "invalid"}[name]
				a.ContentHash = bad
				defectField(gen, "content_hash", bad)
			case "empty-hash":
				gen.EntryHash = ""
			case "no-vote", "pr-only":
				s.Approvals = nil
				if name == "pr-only" {
					d.Category = "pull_request_reviewed"
				} else {
					s.Entries = s.Entries[:1]
				}
			case "reject":
				v.Decision = approval.DecisionReject
				defectField(d, "decision", "reject")
			case "conflict", "extra-vote", "duplicate-subject":
				other := *v
				other.ID = uuid.New()
				if name != "duplicate-subject" {
					other.ApproverSubject = "github:other"
				}
				if name == "conflict" {
					other.Decision = approval.DecisionReject
				}
				s.Approvals = append(s.Approvals, &other)
			case "old-vote":
				v.SubmittedAt = g.DispatchedAt.Add(-time.Second)
			case "vote-stage":
				v.StageID = uuid.New()
			case "missing-submission":
				v.SubmittedAt = time.Time{}
			case "vote-id":
				v.ID = uuid.Nil
			case "missing-decision":
				s.Entries = s.Entries[:1]
			case "event-only":
				s.Approvals = nil
			case "duplicate-decision":
				dup := *d
				dup.Sequence++
				s.Entries = append(s.Entries, &dup)
			case "decision-run":
				d.RunID = new(uuid.New())
			case "decision-stage":
				d.StageID = new(uuid.New())
			case "decision-actor":
				d.ActorSubject = new("github:other")
			case "decision-actor-missing":
				d.ActorSubject = nil
			case "identity-null":
				defectField(d, "identity", nil)
			case "identity":
				defectField(d, "identity", map[string]any{"subject": "github:other"})
			case "decision-malformed":
				d.Payload = []byte("{")
			case "surface", "comment":
				v.Surface = approval.SurfaceUI
				if name == "comment" {
					v.Surface = approval.SurfaceGitHubComment
				}
				defectField(d, "surface", v.Surface)
			case "delegated":
				defectField(d, "delegated", "may_approve")
			case "missing-snapshot":
				obj := defectObject(d.Payload)
				delete(obj, "predicate_snapshot")
				d.Payload = defectJSON(obj)
			case "malformed-snapshot":
				defectField(d, "predicate_snapshot", false)
			case "reversed":
				d.Sequence, gen.Sequence = gen.Sequence, d.Sequence
				s.Entries = []*audit.Entry{d, gen}
			case "duplicate-sequence":
				d.Sequence = gen.Sequence
			case "unsorted":
				d.Sequence = gen.Sequence - 1
			case "late-revision", "stale-copy":
				revision := *d
				revision.Sequence++
				revision.Category = "plan_revised"
				s.Entries = append(s.Entries, &revision)
				if name == "stale-copy" {
					g2, d2 := *gen, *d
					g2.Sequence, d2.Sequence = revision.Sequence+1, revision.Sequence+2
					s.Entries = append(s.Entries, &g2, &d2)
				}
			}
			defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
		})
	}
	for _, tc := range []struct {
		name  string
		index int
		keys  map[string]any
	}{
		{"generation", 0, map[string]any{"run_id": uuid.New(), "stage_id": uuid.New(), "artifact_id": uuid.New(), "schema_version": "other", "content_hash": strings.Repeat("f", 64)}},
		{"decision", 1, map[string]any{"stage_id": uuid.New(), "approver": "github:other", "decision": "reject", "surface": "ui"}},
		{"snapshot", 1, map[string]any{"identity": map[string]any{"subject": "github:other"}, "count_required": 0, "count_eligible": 0, "quorum_reached": false, "submitter_class": "agent", "channel": "delegated", "members_listed": false, "member_resolved": false, "predicate_result": "refused"}},
	} {
		for key, bad := range tc.keys {
			for _, change := range []string{"mismatch", "missing", "malformed"} {
				if (key == "channel" || key == "predicate_result" || key == "members_listed" || key == "member_resolved") && change == "missing" {
					continue
				}
				t.Run(tc.name+"/"+key+"/"+change, func(t *testing.T) {
					s := f.snapshot(t)
					event := s.Entries[tc.index]
					obj := defectObject(event.Payload)
					fields := obj
					if tc.name == "snapshot" {
						fields = obj["predicate_snapshot"].(map[string]any)
					}
					switch change {
					case "mismatch":
						fields[key] = bad
					case "missing":
						delete(fields, key)
					case "malformed":
						fields[key] = []int{1}
					}
					event.Payload = defectJSON(obj)
					defectDenyProof(t, s, f.auth, run.ErrPlanDefectPlanUnavailable)
				})
			}
		}
	}
}

func defectField(e *audit.Entry, key string, value any) {
	obj := defectObject(e.Payload)
	obj[key] = value
	e.Payload = defectJSON(obj)
}

type defectIndex struct {
	Sequence       int64
	Hash           string
	Account        *uuid.UUID
	RunID, StageID uuid.UUID
	Attempt        string
	ArtifactID     uuid.UUID
	Base           string
}

func (f *defectFixture) index(t *testing.T) []defectIndex {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT source_sequence,source_entry_hash,account_id,run_id,stage_id,stage_attempt,plan_artifact_id,base_sha
 FROM plan_defects WHERE run_id=$1 ORDER BY source_sequence`, f.reporter.ID)
	defectOK(t, err)
	result, err := pgx.CollectRows(rows, pgx.RowToStructByPos[defectIndex])
	defectOK(t, err)
	return result
}

func (f *defectFixture) checkRecord(t *testing.T, p run.PlanDefectAppendParams, receipt *run.PlanDefectReceipt) {
	t.Helper()
	chain := f.chain(t)
	entry := chain[len(chain)-1]
	if entry.Category != "plan_defect" || entry.ActorKind == nil || *entry.ActorKind != audit.ActorAgent || entry.ActorSubject == nil ||
		*entry.ActorSubject != f.auth.Subject || entry.RunID == nil || *entry.RunID != f.reporter.ID || entry.StageID == nil || *entry.StageID != f.stage.ID || receipt.Sequence != entry.Sequence {
		t.Fatal("defect envelope differs from authority")
	}
	expected := defectJSON(map[string]any{"run_id": f.reporter.ID, "stage_id": f.stage.ID, "stage_attempt": f.auth.StageAttempt,
		"plan_artifact_id": f.artifact.ID, "base_sha": f.auth.BaseSHA, "report": p.Report})
	if !reflect.DeepEqual(defectObject(expected), defectObject(entry.Payload)) {
		t.Error("stored payload differs from sanitized report and pins")
	}
	var account *uuid.UUID
	if f.reporter.AccountID != "" {
		account = new(uuid.MustParse(f.reporter.AccountID))
	}
	if !reflect.DeepEqual(account, entry.AccountID) {
		t.Error("wrong source account")
	}
	want := defectIndex{entry.Sequence, entry.EntryHash, account, f.reporter.ID, f.stage.ID, f.auth.StageAttempt, f.artifact.ID, f.auth.BaseSHA}
	got := f.index(t)
	if len(got) == 0 || !reflect.DeepEqual(got[len(got)-1], want) {
		t.Error("missing or incorrect projection")
	}
	current, err := f.repo.GetStage(t.Context(), f.stage.ID)
	defectOK(t, err)
	if !reflect.DeepEqual(current, f.stage) {
		t.Error("report changed the implementing stage")
	}
}

func TestPlanDefectStorePostgres(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("targets", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		p := f.params(t)
		p.Report.Step = 2
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		p.Report.Step = 1
		p.Report.CriterionID = "not-vetted"
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		p.Proof = nil
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		policy := defectPolicy()
		refs := run.PlanDefectTargets{Step: 1, CriterionHash: sha256.Sum256([]byte("run-readable"))}
		policy.Validate = func(_ *run.Run, _ *plan.Plan, _ []*audit.Entry, got run.PlanDefectTargets) error {
			if got != refs {
				return errors.New("target pins changed")
			}
			return nil
		}
		var err error
		p.Proof, err = run.ProvePlanDefect(f.snapshot(t), f.auth, refs, policy)
		defectOK(t, err)
		p.Report.CriterionID = ""
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		p.Report.CriterionID = "[REDACTED]"
		f.checkRecord(t, p, f.accept(t, p))
	})
	t.Run("serialization", func(t *testing.T) { defectSerialization(t, pool, "stage") })
	t.Run("lock-order", func(t *testing.T) { defectLockOrder(t, pool) })
	for _, name := range []string{"predecessor", "run", "owner", "parent", "token", "artifact"} {
		t.Run("authority-race/"+name, func(t *testing.T) { defectSerialization(t, pool, name) })
	}
	for _, name := range []string{"GetRun", "LockPlanDefectStages", "LockRunForUpdate", "GetRunAccountID", "ListStagesForRun", "LockPlanDefectToken", "LockStageForUpdate", "LockPlanDefectArtifact", "ListArtifactsForStage", "ListApprovalsForStage", "ListAuditEntriesForRun"} {
		t.Run("read/"+name, func(t *testing.T) { defectReadFailure(t, pool, name) })
	}
	t.Run("accepted", func(t *testing.T) {
		f := newDefect(t, pool, "tenant")
		p := f.params(t)
		f.checkRecord(t, p, f.accept(t, p))
		f.counts(t, 1, 1)
		f.rebuildTwice(t)
	})
	t.Run("guard", func(t *testing.T) {
		t.Run("empty", func(t *testing.T) {
			if (run.PlanDefectAuthority{}).MatchesAttempt(run.StageAttemptToken(nil)) {
				t.Error("empty attempts compared equal")
			}
		})
		for _, name := range []string{"run", "account", "terminal-run", "different-current", "type", "pending", "parked", "terminal", "missing-stamp", "unequal-attempt", "redispatch", "absent"} {
			t.Run(name, func(t *testing.T) {
				f := newDefect(t, pool, "api")
				p := f.params(t)
				want := run.ErrPlanDefectAttemptMismatch
				switch name {
				case "run":
					defectSQL(t, pool, "UPDATE stages SET run_id=$1 WHERE id=$2", makeRun(t, f.repo).ID, f.stage.ID)
				case "account":
					id := uuid.New()
					defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES ($1,$2)", id, id.String()[:8])
					defectSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", id, f.reporter.ID)
					want = run.ErrPlanDefectPlanUnavailable
				case "terminal-run":
					_, err := f.repo.TransitionRun(t.Context(), f.reporter.ID, run.StateFailed)
					defectOK(t, err)
				case "different-current":
					defectSQL(t, pool, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state,dispatched_at)
      SELECT $1,run_id,2,stage_type,executor_kind,executor_ref,state,dispatched_at FROM stages WHERE id=$2`, uuid.New(), f.stage.ID)
				case "type":
					defectSQL(t, pool, "UPDATE stages SET stage_type='review' WHERE id=$1", f.stage.ID)
				case "pending", "parked", "terminal":
					state := map[string]string{"pending": "pending", "parked": "awaiting_scope_decision", "terminal": "succeeded"}[name]
					defectSQL(t, pool, "UPDATE stages SET state=$1 WHERE id=$2", state, f.stage.ID)
				case "missing-stamp":
					defectSQL(t, pool, "UPDATE stages SET dispatched_at=NULL WHERE id=$1", f.stage.ID)
				case "unequal-attempt":
					defectSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", f.stage.ID)
				case "redispatch":
					f.redispatch(t)
				case "absent":
					defectSQL(t, pool, "DELETE FROM stages WHERE id=$1", f.stage.ID)
				}
				f.refuse(t, p, want)
			})
		}
	})
	t.Run("token-at-write", func(t *testing.T) {
		t.Run("elapsed", func(t *testing.T) {
			ctx := defectContext(t)
			f := newDefect(t, pool, "api")
			p := f.params(t)
			b := newDefectBarrier(t, "PlanDefectExistsForStage")
			store := f.traced(t, b.trace, 0)
			defer b.release()
			expiry := time.Now().Add(timescale.D(500 * time.Millisecond))
			defectSQL(t, pool, "UPDATE mcp_tokens SET expires_at=$2 WHERE id=$1", f.auth.TokenID, expiry)
			done := defectWrite(ctx, store, p)
			defectWait(t, ctx, b.at)
			defectWait(t, ctx, time.After(time.Until(expiry)))
			b.release()
			got := defectWait(t, ctx, done)
			if got.receipt != nil || got.err != run.ErrPlanDefectAuthentication {
				t.Error("credential expired during proof was accepted")
			}
			f.counts(t, 0, 0)
		})
		for _, name := range []string{"id", "wrong-returned-id", "run", "scope", "stage", "attempt", "sha", "expired", "revoked", "missing", "legacy"} {
			t.Run(name, func(t *testing.T) {
				f := newDefect(t, pool, "api")
				p := f.params(t)
				id := f.auth.TokenID
				want := run.ErrPlanDefectAttemptMismatch
				switch name {
				case "wrong-returned-id":
					f.issue(t)
					f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
						if defectQuery(d, "LockPlanDefectToken") {
							d.Args[0] = f.auth.TokenID
						}
					}, 0)
					want = run.ErrPlanDefectAuthority
				case "id", "missing":
					if name == "missing" {
						defectSQL(t, pool, "DELETE FROM mcp_tokens WHERE id=$1", id)
					} else {
						defectSQL(t, pool, "UPDATE mcp_tokens SET id=$2 WHERE id=$1", id, uuid.New())
					}
					want = run.ErrPlanDefectAuthentication
				case "run":
					defectSQL(t, pool, "UPDATE mcp_tokens SET run_id=$2 WHERE id=$1", id, makeRun(t, f.repo).ID)
					want = run.ErrPlanDefectAuthority
				case "scope", "legacy":
					// Hold every other coordinate fixed, including the grant on
					// the otherwise-impossible unbound row.
					defectSQL(t, pool, "ALTER TABLE mcp_tokens DROP CONSTRAINT mcp_tokens_plan_defect_grant")
					if name == "scope" {
						defectSQL(t, pool, "UPDATE mcp_tokens SET scopes=ARRAY['mcp:read'] WHERE id=$1", id)
						want = run.ErrPlanDefectScope
					} else {
						defectSQL(t, pool, "UPDATE mcp_tokens SET stage_id=NULL,stage_attempt=NULL,base_sha=NULL WHERE id=$1", id)
					}
				case "stage":
					defectSQL(t, pool, "UPDATE mcp_tokens SET stage_id=$2 WHERE id=$1", id, f.gate.ID)
				case "attempt":
					defectSQL(t, pool, "UPDATE mcp_tokens SET stage_attempt='another' WHERE id=$1", id)
				case "sha":
					defectSQL(t, pool, "UPDATE mcp_tokens SET base_sha=repeat('f',40) WHERE id=$1", id)
				case "expired":
					defectSQL(t, pool, "UPDATE mcp_tokens SET issued_at=now()-interval '2 days',expires_at=now()-interval '1 day' WHERE id=$1", id)
					f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
						if defectQuery(d, "LockStageForUpdate") {
							t.Error("expired token reached gate upgrade")
						}
					}, 0)
					want = run.ErrPlanDefectAuthentication
				case "revoked":
					_, err := mcptoken.NewPostgresRepository(pool).Revoke(t.Context(), id)
					defectOK(t, err)
					want = run.ErrPlanDefectAuthentication
				}
				f.refuse(t, p, want)
				if name == "scope" || name == "legacy" {
					defectSQL(t, pool, "DELETE FROM mcp_tokens WHERE id=$1", id)
					defectSQL(t, pool, "ALTER TABLE mcp_tokens ADD CONSTRAINT mcp_tokens_plan_defect_grant CHECK ((array_position(scopes,'write:plan-defects') IS NOT NULL)=(stage_id IS NOT NULL))")
				}
			})
		}
	})
	for _, name := range []string{"append-failure", "projection-failure", "commit-failure"} {
		t.Run(name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			f := newDefect(t, pool, "api")
			p := f.params(t)
			switch name {
			case "append-failure":
				defectSQL(t, pool, `ALTER TABLE audit_entries ADD CONSTRAINT fail_report CHECK(category<>'plan_defect')`)
			case "projection-failure":
				defectSQL(t, pool, `ALTER TABLE plan_defects ADD CONSTRAINT fail_report CHECK(false)`)
			case "commit-failure":
				defectSQL(t, pool, `CREATE TABLE missing_sequence(id bigint PRIMARY KEY);
    ALTER TABLE plan_defects ADD CONSTRAINT fail_report FOREIGN KEY(source_sequence) REFERENCES missing_sequence(id) DEFERRABLE INITIALLY DEFERRED`)
			}
			r, err := f.store.AppendPlanDefect(t.Context(), p)
			if r != nil || err == nil || !strings.Contains(err.Error(), "fail_report") {
				t.Errorf("receipt=%t, want forced %s and no receipt", r != nil, name)
			}
			f.counts(t, 0, 0)
		})
	}
}

func (f *defectFixture) redispatch(t *testing.T) {
	t.Helper()
	defectSQL(t, f.pool, "UPDATE stages SET state='dispatched' WHERE id=$1", f.stage.ID)
	f.stage = f.transition(t, f.stage, run.StageStateRunning)
	if run.StageAttemptToken(f.stage.DispatchedAt) == f.auth.StageAttempt {
		t.Fatal("redispatch failed to change attempt")
	}
}

func (f *defectFixture) rebuildTwice(t *testing.T) {
	t.Helper()
	before, entries := f.index(t), f.chain(t)
	defectSQL(t, f.pool, "DELETE FROM plan_defects WHERE run_id=$1", f.reporter.ID)
	for range 2 {
		defectOK(t, f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, f.reporter.AccountID))
		if !reflect.DeepEqual(f.index(t), before) || !reflect.DeepEqual(f.chain(t), entries) {
			t.Error("replay changed projection or chain")
		}
	}
}

// Query barriers observe the real pgx transaction. They never inspect
// bearer data or install a production-side callback.
type defectTrace func(context.Context, *pgx.Conn, pgx.TraceQueryStartData)

func (tr defectTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr(ctx, c, d)
	return ctx
}
func (defectTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (f *defectFixture) traced(t *testing.T, tr defectTrace, lockTimeout time.Duration) run.PlanDefectStore {
	t.Helper()
	cfg := f.pool.Config()
	cfg.ConnConfig.Tracer = tr
	if lockTimeout != 0 {
		cfg.ConnConfig.RuntimeParams["lock_timeout"] = fmt.Sprint(lockTimeout.Milliseconds())
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	defectOK(t, err)
	t.Cleanup(pool.Close)
	return run.NewPostgresRepository(pool).(run.PlanDefectStore)
}

func defectQuery(d pgx.TraceQueryStartData, name string) bool {
	return strings.HasPrefix(d.SQL, "-- name: "+name+" ")
}

type defectBarrier struct {
	at      chan uint32
	release func()
	trace   defectTrace
}

func newDefectBarrier(t *testing.T, query string) defectBarrier {
	t.Helper()
	at, resume := make(chan uint32, 2), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	return defectBarrier{at, release, func(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) {
		if defectQuery(d, query) {
			select {
			case at <- c.PgConn().PID():
			case <-ctx.Done():
				return
			}
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	}}
}

func defectContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	t.Cleanup(cancel)
	return ctx
}

func defectWait[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("barrier not reached: %v", ctx.Err())
	}
	panic("unreachable")
}

type defectResult struct {
	receipt *run.PlanDefectReceipt
	err     error
}

func defectWrite(ctx context.Context, store run.PlanDefectStore, p run.PlanDefectAppendParams) <-chan defectResult {
	ch := make(chan defectResult, 1)
	go func() {
		r, err := store.AppendPlanDefect(ctx, p)
		ch <- defectResult{r, err}
	}()
	return ch
}

func defectBlocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pid uint32, done <-chan error) {
	t.Helper()
	for {
		var waiting bool
		defectOK(t, pool.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1))>0", pid).Scan(&waiting))
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("competing statement completed before lock release, err=%v", err)
		case <-ctx.Done():
			t.Fatal("competing statement never blocked")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

const defectInsertArtifact = `INSERT INTO artifacts(id,stage_id,kind,schema_version,content,content_hash)
 VALUES(gen_random_uuid(),$1,'plan','standard_v1','{}',repeat('f',64))`
const defectInsertVote = `INSERT INTO approvals(id,stage_id,approver_subject,decision,surface)
 VALUES(gen_random_uuid(),$1,'github:late','approve','api')`

func defectSerialization(t *testing.T, pool *pgxpool.Pool, what string) {
	t.Helper()
	ctx := defectContext(t)
	f := newDefect(t, pool, "inherited")
	stmt, id := "UPDATE stages SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", f.stage.ID
	switch what {
	case "run":
		stmt, id = "UPDATE runs SET state='failed' WHERE id=$1", f.reporter.ID
	case "parent":
		stmt, id = "UPDATE runs SET parent_run_id=NULL WHERE id=$1", f.reporter.ID
	case "owner":
		stmt, id = "UPDATE runs SET repo='other/widget' WHERE id=$1", f.owner.ID
	case "token":
		stmt, id = "UPDATE mcp_tokens SET revoked_at=now() WHERE id=$1", f.auth.TokenID
	case "artifact":
		stmt, id = "UPDATE artifacts SET content_hash=repeat('b',64) WHERE id=$1", f.artifact.ID
	case "approval-fk":
		stmt, id = defectInsertVote, f.gate.ID
	case "artifact-fk":
		stmt, id = defectInsertArtifact, f.gate.ID
	case "predecessor":
		older, err := f.repo.CreateStage(ctx, run.CreateStageParams{RunID: f.reporter.ID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test"})
		defectOK(t, err)
		stmt, id = "UPDATE stages SET state='dispatched' WHERE id=$1", older.ID
	}
	p := f.params(t)
	barrier := newDefectBarrier(t, "PlanDefectExistsForStage")
	store := f.traced(t, barrier.trace, 0)
	defer barrier.release()
	result := defectWrite(ctx, store, p)
	defectWait(t, ctx, barrier.at)
	conn, err := pool.Acquire(ctx)
	defectOK(t, err)
	pid := conn.Conn().PgConn().PID()
	done := make(chan error, 1)
	go func() {
		defer conn.Release()
		tag, err := conn.Exec(ctx, stmt, id)
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New("competitor affected no rows")
		}
		done <- err
	}()
	defectBlocked(t, ctx, pool, pid, done)
	barrier.release()
	got := defectWait(t, ctx, result)
	defectOK(t, got.err)
	if got.receipt == nil || got.receipt.StageAttempt != f.auth.StageAttempt {
		t.Fatal("writer lost pinned attempt")
	}
	defectOK(t, defectWait(t, ctx, done))
	f.counts(t, 1, 1)
	f.chain(t)
}

func defectLockOrder(t *testing.T, pool *pgxpool.Pool) {
	for _, name := range []string{"deadlock", "deadline", "statement-timeout", "missing-row"} {
		t.Run(name, func(t *testing.T) {
			f := newDefect(t, pool, "api")
			p := f.params(t)
			err := map[string]error{
				"deadlock":          &pgconn.PgError{Code: "40P01"},
				"deadline":          context.DeadlineExceeded,
				"statement-timeout": &pgconn.PgError{Code: "57014"},
				"missing-row":       pgx.ErrNoRows,
			}[name]
			f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
				if defectQuery(d, "LockStageForUpdate") {
					d.Args[0] = badDefectArg{err}
				}
			}, 0)
			f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		})
	}
	t.Run("fk-opposite-run-lock", func(t *testing.T) {
		ctx := defectContext(t)
		f := newDefect(t, pool, "api")
		p := f.params(t)
		tx, err := pool.Begin(ctx)
		defectOK(t, err)
		defer tx.Rollback(context.Background())
		// The FK holder waits first. Reserve half the detector interval
		// for observing that wait and releasing the writer's barrier.
		var detectorMS int64
		defectOK(t, tx.QueryRow(ctx, "SELECT setting::bigint FROM pg_settings WHERE name='deadlock_timeout' AND unit='ms'").Scan(&detectorMS))
		if detectorMS < 2 {
			t.Fatalf("cannot set a positive lock_timeout below deadlock_timeout=%dms", detectorMS)
		}
		_, err = tx.Exec(ctx, defectInsertArtifact, f.gate.ID)
		defectOK(t, err)
		gate := newDefectBarrier(t, "LockStageForUpdate")
		lockTimeout := min(timescale.D(600*time.Millisecond), time.Duration(detectorMS/2)*time.Millisecond)
		store := f.traced(t, gate.trace, lockTimeout)
		defer gate.release()
		result := defectWrite(ctx, store, p)
		defectWait(t, ctx, gate.at)
		// The independent transaction has the artifact FK's key-share on the
		// gate and wants the run. Release the gate upgrade only once it waits.
		pid := tx.Conn().PgConn().PID()
		done := make(chan error, 1)
		go func() {
			_, err := tx.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", f.reporter.ID)
			done <- err
		}()
		defectBlocked(t, ctx, pool, pid, done)
		gate.release()
		got := defectWait(t, ctx, result)
		if got.receipt != nil || got.err != run.ErrPlanDefectPlanUnavailable {
			t.Error("lock conflict did not return fixed proof-unavailable refusal")
		}
		defectOK(t, defectWait(t, ctx, done))
		defectOK(t, tx.Rollback(ctx))
		f.counts(t, 0, 0)
		f.chain(t)
	})
	t.Run("audit-transition", func(t *testing.T) {
		ctx := defectContext(t)
		f := newDefect(t, pool, "api")
		p := f.params(t)
		tx, err := pool.Begin(ctx)
		defectOK(t, err)
		defer tx.Rollback(context.Background())
		_, err = tx.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", f.reporter.ID)
		defectOK(t, err)
		b := newDefectBarrier(t, "LockRunForUpdate")
		store := f.traced(t, b.trace, 0)
		defer b.release()
		result := defectWrite(ctx, store, p)
		defectWait(t, ctx, b.at)
		// Chained append already holding the run lock can acquire the FK
		// key-share even while a report holds NO KEY UPDATE on the stage.
		_, err = audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{RunID: f.reporter.ID, StageID: &f.stage.ID, Category: "stage_started", Timestamp: time.Now(), Payload: []byte("{}")})
		defectOK(t, err)
		done := make(chan error, 1)
		go func() { _, err := f.repo.TransitionStage(ctx, f.stage.ID, run.StageStateSucceeded, nil); done <- err }()
		b.release()
		defectOK(t, tx.Commit(ctx))
		got := defectWait(t, ctx, result)
		defectOK(t, got.err)
		defectOK(t, defectWait(t, ctx, done))
		f.counts(t, 1, 1)
		f.chain(t)
	})
}

// Cause a pgx parameter-encoding failure before the statement is sent.
// The transaction remains usable, so ignoring the error can actually write.
type badDefectArg struct{ err error }

var errDefectArg = errors.New("injected query argument failure")

func (a badDefectArg) UUIDValue() (pgtype.UUID, error) { return pgtype.UUID{}, a.err }

func defectReadFailure(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	f := newDefect(t, pool, "api")
	p := f.params(t)
	injected, continued, appended := false, false, false
	store := f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
		if injected && strings.HasPrefix(d.SQL, "-- name:") {
			continued = true
		}
		if defectQuery(d, "AppendAuditEntry") {
			appended = true
		}
		// A second GetRunAccountID in audit.AppendChainedTx must not
		// mask a lost error at the original authorization read.
		if !injected && defectQuery(d, name) {
			injected = true
			d.Args[0] = badDefectArg{errDefectArg}
		}
	}, 0)
	receipt, err := store.AppendPlanDefect(t.Context(), p)
	if !errors.Is(err, errDefectArg) || receipt != nil || continued || appended {
		t.Errorf("injected %s failure: matched=%t receipt=%t append=%t continued=%t", name, errors.Is(err, errDefectArg), receipt != nil, appended, continued)
	}
	f.counts(t, 0, 0)
}

func TestPlanDefectApprovalRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("mixed", func(t *testing.T) {
		f := newDefect(t, pool, "mixed")
		s := f.snapshot(t)
		// Supply a preflight copy in which the first vote also belongs
		// to the new dispatch. The locked history must fail the quorum
		// join itself, before target validation or identity comparison.
		s.Approvals[0].SubmittedAt = s.Approvals[1].SubmittedAt.Add(-time.Nanosecond)
		early, late := s.Entries[1], s.Entries[4]
		early.Sequence = late.Sequence
		late.Sequence++
		s.Entries = []*audit.Entry{s.Entries[0], s.Entries[2], s.Entries[3], early, late}
		policy := defectPolicy()
		calls := 0
		validate := policy.Validate
		policy.Validate = func(r *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
			calls++
			return validate(r, p, events, refs)
		}
		p := f.prove(t, s, policy, 1)
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
		if calls != 1 {
			t.Error("mixed-generation quorum reached locked target validation")
		}
	})
	t.Run("artifact-pin", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		s := f.snapshot(t)
		s.Artifacts[0].ID = uuid.New()
		defectField(s.Entries[0], "artifact_id", s.Artifacts[0].ID)
		p := f.params(t)
		proof, err := run.ProvePlanDefect(s, f.auth, run.PlanDefectTargets{Step: 1}, defectPolicy())
		defectOK(t, err)
		p.Proof = proof
		f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
			if defectQuery(d, "ListArtifactsForStage") {
				t.Error("missing artifact escaped locked lookup")
			}
		}, 0)
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("gate-moved", func(t *testing.T) {
		f := newDefect(t, pool, "inherited")
		p := f.params(t)
		defectSQL(t, pool, "UPDATE stages SET run_id=$1 WHERE id=$2", makeRun(t, f.repo).ID, f.gate.ID)
		f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
			if defectQuery(d, "LockStageForUpdate") {
				t.Error("attempted to lock a gate outside cleared lineage")
			}
		}, 0)
		f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
	})
	for _, name := range []string{"ancestor-phantom", "repo-changed"} {
		t.Run(name, func(t *testing.T) {
			f := newDefect(t, pool, "inherited")
			ctx := defectContext(t)
			p := f.params(t)
			b := newDefectBarrier(t, "LockRunForUpdate")
			var upgraded atomic.Bool
			store := f.traced(t, func(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) {
				if defectQuery(d, "LockStageForUpdate") {
					upgraded.Store(true)
				}
				b.trace(ctx, c, d)
			}, 0)
			defer b.release()
			result := defectWrite(ctx, store, p)
			defectWait(t, ctx, b.at)
			if name == "ancestor-phantom" {
				_, err := f.repo.CreateStage(ctx, run.CreateStageParams{RunID: f.owner.ID, Sequence: 2, Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test"})
				defectOK(t, err)
			} else {
				defectSQL(t, pool, "UPDATE runs SET repo='other/widget' WHERE id=$1", f.owner.ID)
			}
			b.release()
			got := defectWait(t, ctx, result)
			if got.receipt != nil || got.err != run.ErrPlanDefectPlanUnavailable || upgraded.Load() {
				t.Error("changed ancestor reached gate upgrade or wrong refusal")
			}
			f.counts(t, 0, 0)
		})
	}
	for _, name := range []string{"artifact-fk", "approval-fk"} {
		t.Run(name, func(t *testing.T) { defectSerialization(t, pool, name) })
	}
	for _, name := range []string{"replacement", "revision", "late-vote", "workflow", "owner-account", "lineage", "content", "generation-hash", "generation-order", "decision-hash", "decision-order", "amendment", "vote", "artifact-hash", "dispatch", "changed-target"} {
		t.Run(name, func(t *testing.T) {
			if name == "generation-order" {
				defectSQL(t, pool, "SELECT nextval(pg_get_serial_sequence('audit_entries','sequence'))")
			}
			mode := "api"
			if name == "owner-account" {
				mode = "inherited"
			}
			if name == "lineage" {
				mode = "fanout"
			}
			f := newDefect(t, pool, mode)
			s := f.snapshot(t)
			policy := defectPolicy()
			var calls int
			validate := policy.Validate
			policy.Validate = func(r *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
				calls++
				return validate(r, p, events, refs)
			}
			// For immutable evidence supply a different, equally valid preflight
			// read. The same step exists in both. Only exact pin equality decides.
			switch name {
			case "generation-hash":
				s.Entries[0].EntryHash = strings.Repeat("c", 64)
			case "generation-order":
				s.Entries[0].Sequence--
			case "decision-hash":
				s.Entries[1].EntryHash = strings.Repeat("c", 64)
			case "decision-order":
				s.Entries[1].Sequence++
			case "amendment":
				defectField(s.Entries[1], "amend_acceptance_criteria", []any{map[string]any{"id": "new"}})
			case "vote":
				s.Approvals[0].ID = uuid.New()
			case "artifact-hash":
				s.Artifacts[0].ContentHash = strings.Repeat("f", 64)
				defectField(s.Entries[0], "content_hash", s.Artifacts[0].ContentHash)
			}
			p := f.prove(t, s, policy, 1)
			switch name {
			case "replacement":
				f.upload(t, strings.Replace(defectPlan, "Update", "Replace", 1))
			case "revision":
				f.event(t, f.gate, "plan_revised", audit.ActorUser, new("github:editor"), map[string]any{"stage_id": f.gate.ID})
			case "late-vote":
				defectSQL(t, pool, defectInsertVote, f.gate.ID)
			case "workflow":
				defectSQL(t, pool, "UPDATE runs SET workflow_spec=$1 WHERE id=$2", []byte(defectWorkflow+"\n"), f.owner.ID)
			case "owner-account":
				id := uuid.New()
				defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES ($1,$2)", id, id.String()[:8])
				defectSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", id, f.owner.ID)
				f.store = f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
					if defectQuery(d, "LockPlanDefectStages") && d.Args[0] == f.owner.ID {
						t.Error("read foreign ancestor stages")
					}
				}, 0)
			case "lineage":
				defectSQL(t, pool, "UPDATE runs SET slice_index=0 WHERE id=$1", f.reporter.ID)
			case "content":
				defectSQL(t, pool, `UPDATE artifacts SET content=jsonb_set(content,'{summary}','"Same targets, different plan"') WHERE id=$1`, f.artifact.ID)
			case "changed-target":
				defectSQL(t, pool, `UPDATE artifacts SET content=jsonb_set(content,'{approach,0,step}','3') WHERE id=$1`, f.artifact.ID)
			case "dispatch":
				defectSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at-interval '1 minute' WHERE id=$1", f.gate.ID)
			}
			f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
			if name != "replacement" && name != "revision" && name != "late-vote" && name != "owner-account" && calls != 2 {
				t.Errorf("wanted two valid resolutions before comparison, saw %d", calls)
			}
			f.chain(t)
		})
	}
	t.Run("new-predecessor", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		ctx := defectContext(t)
		p := f.params(t)
		b := newDefectBarrier(t, "LockRunForUpdate")
		store := f.traced(t, b.trace, 0)
		defer b.release()
		result := defectWrite(ctx, store, p)
		defectWait(t, ctx, b.at)
		// An inactive predecessor keeps the same selected implement. Only
		// membership revalidation catches the phantom.
		_, err := f.repo.CreateStage(ctx, run.CreateStageParams{RunID: f.reporter.ID, Sequence: 2, Type: run.StageTypeReview, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test"})
		defectOK(t, err)
		b.release()
		got := defectWait(t, ctx, result)
		if got.receipt != nil || got.err != run.ErrPlanDefectAttemptMismatch {
			t.Error("new stage escaped membership recheck")
		}
		f.counts(t, 0, 0)
	})
}

func TestPlanDefectCapacity(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("lookup-sql-error", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		f.event(t, f.stage, "stage_started", audit.ActorSystem, nil, map[string]any{})
		p := f.params(t)
		cfg := pool.Config()
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			// Fail only the presence query. Unlike the local encoding
			// failure below this puts PostgreSQL in the aborted state.
			_, err := c.Exec(ctx, `CREATE TEMP VIEW audit_entries AS SELECT id,sequence,run_id,stage_id,ts,
			 CASE WHEN current_query() LIKE '%PlanDefectExistsForStage%' THEN current_setting('defect.unavailable') ELSE category END AS category,
			 actor_kind,actor_subject,payload,prev_hash,entry_hash,account_id FROM public.audit_entries`)
			return err
		}
		db, err := pgxpool.NewWithConfig(t.Context(), cfg)
		defectOK(t, err)
		defer db.Close()
		r, err := run.NewPostgresRepository(db).(run.PlanDefectStore).AppendPlanDefect(t.Context(), p)
		var pg *pgconn.PgError
		if r != nil || !errors.As(err, &pg) || pg.Code != "42704" || !strings.Contains(pg.Message, "defect.unavailable") {
			t.Errorf("missing capacity SQL failure or received a receipt: %T, receipt=%t", err, r != nil)
		}
		f.counts(t, 0, 0)
	})
	t.Run("lookup-error", func(t *testing.T) { defectReadFailure(t, pool, "PlanDefectExistsForStage") })
	t.Run("race", func(t *testing.T) {
		ctx := defectContext(t)
		f := newDefect(t, pool, "api")
		p1 := f.params(t)
		firstToken := f.auth.TokenID
		f.issue(t)
		p2 := f.params(t)
		if firstToken == f.auth.TokenID {
			t.Fatal("independent credentials required")
		}
		b := newDefectBarrier(t, "LockPlanDefectStages")
		store := f.traced(t, b.trace, 0)
		defer b.release()
		a, both := defectWrite(ctx, store, p1), defectWrite(ctx, store, p2)
		pid1, pid2 := defectWait(t, ctx, b.at), defectWait(t, ctx, b.at)
		if pid1 == pid2 {
			t.Fatal("expected two transactions")
		}
		b.release()
		first, second := defectWait(t, ctx, a), defectWait(t, ctx, both)
		if first.err != nil {
			first, second = second, first
		}
		if first.err != nil || first.receipt == nil || second.receipt != nil || second.err != run.ErrPlanDefectBudgetExhausted {
			t.Errorf("capacity winners=%t/%t, occupied=%t, want one winner and one occupied refusal", first.receipt != nil, second.receipt != nil, second.err == run.ErrPlanDefectBudgetExhausted)
		}
		f.counts(t, 1, 1)
		if first.receipt != nil {
			f.checkRecord(t, p1, first.receipt)
		}
	})
	for _, name := range []string{"first", "duplicate", "different-body", "new-token", "same-stage-redispatched", "new-stage", "other-run", "other-category", "index-lost", "phantom-index", "rollback", "rebuilt"} {
		t.Run(name, func(t *testing.T) {
			f := newDefect(t, pool, "api")
			p := f.params(t)
			ctx := t.Context()
			switch name {
			case "other-category":
				f.event(t, f.stage, "stage_started", audit.ActorSystem, nil, map[string]any{})
			case "phantom-index":
				f.phantom(t)
			case "other-run":
				other := newDefect(t, pool, "api")
				other.accept(t, other.params(t))
				other.counts(t, 1, 1)
			case "rollback":
				defectSQL(t, pool, "ALTER TABLE plan_defects ADD CONSTRAINT reject_new CHECK(false) NOT VALID")
				if r, err := f.store.AppendPlanDefect(ctx, p); r != nil || err == nil || !strings.Contains(err.Error(), "reject_new") {
					t.Error("forced rollback did not fail at projection")
				}
				f.counts(t, 0, 0)
				defectSQL(t, pool, "ALTER TABLE plan_defects DROP CONSTRAINT reject_new")
			}
			f.checkRecord(t, p, f.accept(t, p))
			count := 1
			if name == "phantom-index" {
				count = 2
			}
			f.counts(t, 1, count)
			switch name {
			case "first", "other-category", "other-run", "phantom-index", "rollback":
				return
			case "index-lost":
				defectSQL(t, pool, "DELETE FROM plan_defects WHERE run_id=$1", f.reporter.ID)
				count = 0
			case "rebuilt":
				f.rebuildTwice(t)
			case "different-body":
				p.Report.Assumption = "another assumption"
			case "new-token":
				f.issue(t)
				p = f.params(t)
			case "same-stage-redispatched":
				f.redispatch(t)
				f.issue(t)
				p = f.params(t)
			case "new-stage":
				f.transition(t, f.stage, run.StageStateSucceeded)
				f.implement(t, 4)
				p = f.params(t)
				f.checkRecord(t, p, f.accept(t, p))
				f.counts(t, 2, 2)
				return
			}
			chain, index := f.chain(t), f.index(t)
			r, err := f.store.AppendPlanDefect(ctx, p)
			if r != nil || err != run.ErrPlanDefectBudgetExhausted {
				t.Errorf("receipt=%t occupied=%t, want no receipt and occupied refusal", r != nil, err == run.ErrPlanDefectBudgetExhausted)
			}
			f.counts(t, 1, count)
			if !reflect.DeepEqual(chain, f.chain(t)) || !reflect.DeepEqual(index, f.index(t)) {
				t.Error("occupied stage changed durable data")
			}
		})
	}
}

func (f *defectFixture) phantom(t *testing.T) {
	t.Helper()
	defectSQL(t, f.pool, `INSERT INTO plan_defects(source_sequence,source_entry_hash,account_id,run_id,stage_id,stage_attempt,plan_artifact_id,base_sha)
 SELECT -nextval(pg_get_serial_sequence('audit_entries','sequence')),repeat('c',64),account_id,id,$2,'phantom',$3,repeat('a',40) FROM runs WHERE id=$1`,
		f.reporter.ID, f.stage.ID, f.artifact.ID)
}

func TestPlanDefectRebuildFromChain(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("surplus-only", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		f.phantom(t)
		f.counts(t, 0, 1)
		defectOK(t, f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, ""))
		f.counts(t, 0, 0)
	})
	t.Run("source-mismatch/account", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		f.accept(t, f.params(t))
		id := uuid.New()
		defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES ($1,$2)", id, id.String()[:8])
		defectSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", id, f.reporter.ID)
		defectSQL(t, pool, "UPDATE plan_defects SET account_id=$1 WHERE run_id=$2", id, f.reporter.ID)
		before := f.index(t)
		// Supply a real source with matching run, envelope and hash but
		// the wrong account. The generated selector normally excludes it.
		store := f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
			if defectQuery(d, "ListPlanDefectSources") {
				d.Args[1] = (*uuid.UUID)(nil)
			}
		}, 0)
		err := store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, id.String())
		if err != run.ErrPlanDefectInvalidSource || !reflect.DeepEqual(before, f.index(t)) {
			t.Error("wrong-account source admitted or projection changed")
		}
	})
	for _, mode := range []string{"tenant", "null-tenant"} {
		t.Run(mode, func(t *testing.T) {
			f := newDefect(t, pool, mode)
			control := newDefect(t, pool, "tenant")
			control.accept(t, control.params(t))
			untouched := control.index(t)
			p := f.params(t)
			first := f.accept(t, p)
			f.event(t, f.stage, "stage_started", audit.ActorSystem, nil, map[string]any{})
			f.transition(t, f.stage, run.StageStateSucceeded)
			f.implement(t, 4)
			p = f.prove(t, f.snapshot(t), defectPolicy(), 2)
			second := f.accept(t, p)
			f.checkRecord(t, p, second)
			before := f.index(t)
			if len(before) != 2 || before[0].Sequence != first.Sequence || before[1].Sequence != second.Sequence ||
				before[0].StageID == before[1].StageID || before[0].Attempt == before[1].Attempt {
				t.Fatal("expected distinct source metadata")
			}
			// Direct historical sources can exceed today's cap. Replay retains
			// every one, even after revocation and terminal transition.
			entries := f.chain(t)
			repeated := f.event(t, f.stage, "plan_defect", audit.ActorAgent, &f.auth.Subject, entries[len(entries)-1].Payload)
			third := before[1]
			third.Sequence, third.Hash = repeated.Sequence, repeated.EntryHash
			before = append(before, third)
			entries = f.chain(t)
			_, err := mcptoken.NewPostgresRepository(pool).RevokeForRun(t.Context(), f.reporter.ID)
			defectOK(t, err)
			f.transition(t, f.stage, run.StageStateSucceeded)
			_, err = f.repo.TransitionRun(t.Context(), f.reporter.ID, run.StateSucceeded)
			defectOK(t, err)
			defectSQL(t, pool, "DELETE FROM plan_defects WHERE source_sequence=$1", first.Sequence)
			defectSQL(t, pool, "UPDATE plan_defects SET source_entry_hash='corrupt',stage_attempt='bad' WHERE source_sequence=$1", second.Sequence)
			f.phantom(t)
			for range 2 {
				defectOK(t, f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, f.reporter.AccountID))
				if !reflect.DeepEqual(before, f.index(t)) || !reflect.DeepEqual(entries, f.chain(t)) {
					t.Error("rebuild did not restore the complete ordered projection or rewrote history")
				}
				if !reflect.DeepEqual(untouched, control.index(t)) {
					t.Error("rebuild changed another run")
				}
				f.counts(t, 3, 3)
			}
		})
	}
	t.Run("foreign", func(t *testing.T) {
		for _, mode := range []string{"tenant", "null-tenant"} {
			f := newDefect(t, pool, mode)
			f.accept(t, f.params(t))
			f.phantom(t)
			index := f.index(t)
			for _, account := range []string{"", uuid.NewString()} {
				if account == f.reporter.AccountID {
					continue
				}
				err := f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, account)
				if err != run.ErrPlanDefectPlanUnavailable || !reflect.DeepEqual(index, f.index(t)) {
					t.Errorf("%s wrong owner accepted or changed projection", mode)
				}
				f.counts(t, 1, 2)
			}
		}
	})
	t.Run("projection-error", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		f.accept(t, f.params(t))
		f.phantom(t)
		before, entries := f.index(t), f.chain(t)
		defectSQL(t, pool, "ALTER TABLE plan_defects ADD CONSTRAINT replay_failure CHECK(false) NOT VALID")
		err := f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, "")
		defectSQL(t, pool, "ALTER TABLE plan_defects DROP CONSTRAINT replay_failure")
		if err == nil || !strings.Contains(err.Error(), "replay_failure") || !reflect.DeepEqual(before, f.index(t)) || !reflect.DeepEqual(entries, f.chain(t)) {
			t.Error("failed replay lost existing rows or rewrote the chain")
		}
	})
	for _, name := range []string{"ListPlanDefectSources", "DeletePlanDefectsForRun", "LockRunForUpdate", "GetRunAccountID"} {
		t.Run("read/"+name, func(t *testing.T) {
			f := newDefect(t, pool, "api")
			f.accept(t, f.params(t))
			f.phantom(t)
			before := f.index(t)
			store := f.traced(t, func(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) {
				if defectQuery(d, name) {
					d.Args[0] = badDefectArg{errDefectArg}
				}
			}, 0)
			err := store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, "")
			if !errors.Is(err, errDefectArg) || !reflect.DeepEqual(before, f.index(t)) {
				t.Error("lost replay read error or changed projection")
			}
		})
	}
	for _, name := range []string{"malformed-source", "source-mismatch/run", "source-mismatch/stage", "source-mismatch/actor", "source-mismatch/subject", "source-mismatch/artifact", "source-mismatch/attempt", "source-mismatch/base", "source-mismatch/report", "source-mismatch/envelope", "source-mismatch/hash", "source-mismatch/order"} {
		t.Run(name, func(t *testing.T) {
			f := newDefect(t, pool, "api")
			f.accept(t, f.params(t))
			f.phantom(t)
			entries := f.chain(t)
			obj := defectObject(entries[len(entries)-1].Payload)
			kind, subject := audit.ActorAgent, f.auth.Subject
			st := f.stage
			switch name {
			case "malformed-source":
				obj["stage_id"] = 123
			case "source-mismatch/run":
				obj["run_id"] = uuid.New()
			case "source-mismatch/stage":
				obj["stage_id"] = uuid.New()
			case "source-mismatch/artifact":
				obj["plan_artifact_id"] = uuid.Nil
			case "source-mismatch/attempt":
				obj["stage_attempt"] = "  "
			case "source-mismatch/base":
				obj["base_sha"] = strings.Repeat("A", 40)
			case "source-mismatch/report":
				delete(obj, "report")
			case "source-mismatch/actor":
				kind = audit.ActorSystem
			case "source-mismatch/subject":
				subject = "mcp:run:" + uuid.NewString()
			case "source-mismatch/envelope":
				st = f.gate
			}
			f.event(t, st, "plan_defect", kind, &subject, obj)
			store := f.store
			if name == "source-mismatch/hash" || name == "source-mismatch/order" {
				// Use a connection-private snapshot copy. Never UPDATE or disable
				// the immutable audit table, even in a throwaway database.
				cfg := pool.Config()
				cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
					_, err := c.Exec(ctx, "CREATE TEMP TABLE audit_entries AS SELECT * FROM public.audit_entries")
					if err != nil {
						return err
					}
					edit := "UPDATE pg_temp.audit_entries SET entry_hash=repeat('c',64)"
					if name == "source-mismatch/order" {
						edit = "UPDATE pg_temp.audit_entries SET sequence=0 WHERE sequence=(SELECT max(sequence) FROM pg_temp.audit_entries)"
					}
					_, err = c.Exec(ctx, edit)
					return err
				}
				copyPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
				defectOK(t, err)
				t.Cleanup(copyPool.Close)
				store = run.NewPostgresRepository(copyPool).(run.PlanDefectStore)
			}
			index, chain := f.index(t), f.chain(t)
			err := store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, "")
			if err != run.ErrPlanDefectInvalidSource {
				t.Errorf("invalid source refusal=%t want true", err == run.ErrPlanDefectInvalidSource)
			}
			if !reflect.DeepEqual(index, f.index(t)) || !reflect.DeepEqual(chain, f.chain(t)) {
				t.Error("malformed source changed previously committed rows")
			}
		})
	}
	t.Run("concurrent-append", func(t *testing.T) {
		f := newDefect(t, pool, "api")
		p := f.params(t)
		ctx := defectContext(t)
		b := newDefectBarrier(t, "DeletePlanDefectsForRun")
		store := f.traced(t, b.trace, 0)
		defer b.release()
		rebuilt := make(chan error, 1)
		go func() { rebuilt <- store.RebuildPlanDefectsForRun(ctx, f.reporter.ID, "") }()
		defectWait(t, ctx, b.at)
		pid := make(chan uint32, 1)
		writer := f.traced(t, func(_ context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) {
			if defectQuery(d, "LockPlanDefectStages") {
				pid <- c.PgConn().PID()
			}
		}, 0)
		done := make(chan error, 1)
		go func() { _, err := writer.AppendPlanDefect(ctx, p); done <- err }()
		defectBlocked(t, ctx, pool, defectWait(t, ctx, pid), done)
		b.release()
		defectOK(t, defectWait(t, ctx, rebuilt))
		defectOK(t, defectWait(t, ctx, done))
		f.counts(t, 1, 1)
		f.chain(t)
	})
}

func defectProofBoundaries(t *testing.T, pool *pgxpool.Pool) {
	f := newDefect(t, pool, "api")
	for _, name := range []string{"zero-token", "wrong-subject", "base", "wrong-reporter", "nil-stage", "nil-report", "nil-entry", "empty", "inverted", "zero-stage", "nil-artifact", "nil-vote", "blank-subject", "missing-policy", "missing-validator", "unapproved-step", "missing-attempt", "invalid-attempt", "not-reached", "author", "agent", "effective-raise", "lower-than-declared", "no-count", "no-membership", "no-forge-resolution"} {
		t.Run(name, func(t *testing.T) {
			s, a, policy := f.snapshot(t), f.auth, defectPolicy()
			want := run.ErrPlanDefectPlanUnavailable
			refs := run.PlanDefectTargets{Step: 1}
			d := s.Entries[1]
			snapshot := defectObject(d.Payload)["predicate_snapshot"].(map[string]any)
			predicate := &spec.Approvals{Count: new(1), Not: []string{"author", "agent"}}
			policy.Gate = func(*run.Run) (run.PlanDefectGate, error) { return run.PlanDefectGate{Approvals: predicate}, nil }
			switch name {
			case "zero-token":
				a.TokenID = uuid.Nil
				want = run.ErrPlanDefectAuthority
			case "wrong-subject":
				a.Subject = "mcp:run:" + uuid.NewString()
				want = run.ErrPlanDefectAuthority
			case "base":
				a.BaseSHA = "bad"
				want = run.ErrPlanDefectAttemptMismatch
			case "wrong-reporter":
				s.Lineage[0].Run.ID = uuid.New()
				want = run.ErrPlanDefectAttemptMismatch
			case "nil-stage":
				s.Lineage[0].Stages[0] = nil
				want = run.ErrPlanDefectAttemptMismatch
			case "nil-report":
				s.Lineage[0].Run = nil
				want = run.ErrPlanDefectAttemptMismatch
			case "nil-entry":
				s.Entries[0] = nil
			case "empty":
				s.Lineage = nil
			case "inverted":
				s.Lineage[0].Stages[0].Sequence = 4
			case "zero-stage":
				s.Lineage[0].Stages[1].ID = uuid.Nil
				a.StageID = uuid.Nil
			case "nil-artifact":
				s.Artifacts[0] = nil
			case "nil-vote":
				s.Approvals[0] = nil
			case "blank-subject":
				s.Approvals[0].ApproverSubject = ""
				d.ActorSubject = new("")
				defectField(d, "approver", "")
				identity := map[string]any{"subject": ""}
				defectField(d, "identity", identity)
				snapshot["identity"] = identity
			case "missing-policy":
				policy.Gate = nil
			case "missing-validator":
				policy.Validate = nil
			case "unapproved-step":
				refs.Step = 3
				want = errors.New("invalid step")
				policy.Validate = func(_ *run.Run, _ *plan.Plan, _ []*audit.Entry, _ run.PlanDefectTargets) error { return want }
			case "missing-attempt":
				a.StageAttempt = ""
				s.Lineage[0].Stages[1].DispatchedAt = nil
				want = run.ErrPlanDefectAttemptMismatch
			case "invalid-attempt":
				// Keep every strict database inequality true even with
				// a zero stamp, so the clock check cannot mask this guard.
				zero := time.Time{}
				s.Lineage[0].Stages[0].DispatchedAt = new(zero.Add(-3 * time.Second))
				s.Artifacts[0].CreatedAt = zero.Add(-2 * time.Second)
				s.Approvals[0].SubmittedAt = zero.Add(-time.Second)
				s.Lineage[0].Stages[1].DispatchedAt = new(time.Time)
				a.StageAttempt = run.StageAttemptToken(new(time.Time))
				want = run.ErrPlanDefectAttemptMismatch
			case "not-reached":
				snapshot["quorum_reached"] = false
			case "author":
				snapshot["submitter_class"] = "author"
			case "agent":
				d.ActorKind = new(audit.ActorAgent)
			case "effective-raise":
				snapshot["count_required"], snapshot["count_eligible"] = 2, 2
			case "lower-than-declared":
				predicate.Count = new(2)
			case "no-count":
				predicate.Count = nil
				snapshot["count_required"] = 0
			case "no-membership":
				predicate.Members = []string{"github:reviewer"}
			case "no-forge-resolution":
				predicate.MinPermission = "write"
			}
			defectField(d, "predicate_snapshot", snapshot)
			proof, err := run.ProvePlanDefect(s, a, refs, policy)
			if proof != nil || err != want {
				t.Errorf("proof=%t err=%v, want %v", proof != nil, err, want)
			}
		})
	}
	t.Run("unrelated-review", func(t *testing.T) {
		s := f.snapshot(t)
		review := *s.Entries[1]
		review.Sequence++
		review.StageID = new(uuid.New())
		defectField(&review, "stage_id", review.StageID)
		defectField(&review, "amend_acceptance_criteria", false)
		s.Entries = append(s.Entries, &review)
		f.prove(t, s, defectPolicy(), 1)
	})
	t.Run("prior-epoch", func(t *testing.T) {
		other := newDefect(t, pool, "revised")
		s := other.snapshot(t)
		// A prior failed dispatch can also precede the current dispatch
		// without an explicit revision. Both old joins remain unambiguous.
		s.Entries = append(s.Entries[:2], s.Entries[3:]...)
		p := other.prove(t, s, defectPolicy(), 1)
		if p.Proof.ArtifactID() == s.Artifacts[0].ID {
			t.Error("prior generation selected")
		}
		s.Approvals = s.Approvals[:1]
		s.Entries = s.Entries[:3]
		defectDenyProof(t, s, other.auth, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("legacy", func(t *testing.T) {
		legacy := newDefect(t, pool, "slash")
		for _, name := range []string{"unexpected-snapshot", "unsupported-surface", "v2-comment"} {
			t.Run(name, func(t *testing.T) {
				s := legacy.snapshot(t)
				policy := defectPolicy()
				switch name {
				case "unexpected-snapshot":
					defectField(s.Entries[1], "predicate_snapshot", map[string]any{})
				case "unsupported-surface":
					s.Approvals[0].Surface = approval.SurfaceCLI
					defectField(s.Entries[1], "surface", approval.SurfaceCLI)
				case "v2-comment":
					policy.Gate = func(*run.Run) (run.PlanDefectGate, error) { return run.PlanDefectGate{}, nil }
				}
				if _, err := run.ProvePlanDefect(s, legacy.auth, run.PlanDefectTargets{Step: 1}, policy); err != run.ErrPlanDefectPlanUnavailable {
					t.Error("inconsistent legacy decision admitted")
				}
			})
		}
	})
}
