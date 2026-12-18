package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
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
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func defectOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func defectSQL(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	_, err := pool.Exec(t.Context(), sql, args...)
	defectOK(t, err)
}

type defectDB struct {
	pool            *pgxpool.Pool
	repo            run.Repository
	store           run.PlanDefectStore
	reads           run.PlanDefectReads
	owner, reporter *run.Run
	gate, active    *run.Stage
	artifact        uuid.UUID
	auth            run.PlanDefectAuthority
	targets         run.PlanDefectTargets
	policy          run.PlanDefectPolicy
}

func (f *defectDB) stage(t *testing.T, id uuid.UUID, seq int, kind run.StageType) *run.Stage {
	st, err := f.repo.CreateStage(t.Context(), run.CreateStageParams{RunID: id, Sequence: seq, Type: kind,
		ExecutorKind: run.ExecutorAgent, ExecutorRef: "test", RequiresApproval: kind == run.StageTypePlan})
	defectOK(t, err)
	return st
}

func (f *defectDB) move(t *testing.T, st *run.Stage, states ...run.StageState) *run.Stage {
	for _, state := range states {
		var err error
		st, err = f.repo.TransitionStage(t.Context(), st.ID, state, nil)
		defectOK(t, err)
	}
	return st
}

func (f *defectDB) event(t *testing.T, id uuid.UUID, e *audit.Entry) *audit.Entry {
	row, err := audit.NewPostgresRepository(f.pool).AppendChained(t.Context(), audit.ChainAppendParams{
		RunID: id, StageID: e.StageID, Timestamp: time.Now(), Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload})
	defectOK(t, err)
	return row
}

func (f *defectDB) mint(t *testing.T) {
	b := mcptoken.Binding{StageID: f.active.ID, StageAttempt: run.StageAttemptToken(f.active.DispatchedAt), BaseSHA: strings.Repeat("a", 40)}
	token, err := mcptoken.NewPostgresRepository(f.pool).Issue(t.Context(), mcptoken.IssueParams{
		RunID: f.reporter.ID, AccountID: f.reporter.AccountID, Binding: &b, Scopes: []string{"mcp:read", "write:plan-defects"}})
	defectOK(t, err)
	f.auth = run.PlanDefectAuthority{TokenID: token.ID, RunID: token.RunID, Subject: "mcp:run:" + token.RunID.String(),
		StageID: b.StageID, StageAttempt: b.StageAttempt, BaseSHA: b.BaseSHA}
}

func (f *defectDB) implement(t *testing.T, seq int) {
	f.active = f.move(t, f.stage(t, f.reporter.ID, seq, run.StageTypeImplement), run.StageStateDispatched, run.StageStateRunning)
	f.mint(t)
}

func (f *defectDB) submit(t *testing.T, v *approval.Approval) *approval.SubmitResult {
	res, err := approval.NewPostgresRepository(f.pool).Submit(t.Context(), approval.SubmitParams{StageID: f.gate.ID,
		ApproverSubject: v.ApproverSubject, Surface: v.Surface, Decision: v.Decision, Comment: v.Comment})
	defectOK(t, err)
	return res
}

// Materialize the pure proof fixture with real stage dispatches, submissions,
// and chained audit writes. Only values returned by Postgres enter the proof.
// Submit all peers before publishing any of their decisions.
func persistDefect(t *testing.T, pool *pgxpool.Pool, h *proofHistory) *defectDB {
	ctx := t.Context()
	repo := run.NewPostgresRepository(pool)
	f := &defectDB{pool: pool, repo: repo, store: repo.(run.PlanDefectStore), targets: h.refs}
	f.reads = run.PlanDefectReads{
		Parent: func(ctx context.Context, _ *run.Run, id uuid.UUID) (*run.Run, error) { return repo.GetRun(ctx, id) },
		Stages: repo.ListStagesForRun, Artifacts: artifact.NewPostgresRepository(pool).ListForStage,
		Approvals: approval.NewPostgresRepository(pool).ListForStage, Audit: audit.NewPostgresRepository(pool).ListForRun,
	}
	gate, refs := h.gate, h.refs
	f.policy = run.PlanDefectPolicy{Classify: h.policy.Classify,
		Gate: func(*run.Run, *plan.Plan) (run.PlanDefectGate, error) { return gate, nil },
		Validate: func(_ *run.Run, p *plan.Plan, _ []*audit.Entry, targets run.PlanDefectTargets) error {
			if p.Summary != "current" || targets != refs {
				return errors.New("target pins changed")
			}
			return nil
		},
	}
	account := h.owner.AccountID
	if account != "" {
		defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES($1,$2)", uuid.MustParse(account), account)
	}
	create := func(p run.CreateRunParams) *run.Run {
		row, err := repo.CreateRun(ctx, p)
		defectOK(t, err)
		if account != "" {
			defectSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", uuid.MustParse(account), row.ID)
		}
		row, err = repo.TransitionRun(ctx, row.ID, run.StateRunning)
		defectOK(t, err)
		return row
	}
	f.owner = create(run.CreateRunParams{Repo: h.owner.Repo, WorkflowID: h.owner.WorkflowID, WorkflowSHA: "deadbeef",
		WorkflowSpec: h.owner.WorkflowSpec, IssueContext: h.owner.IssueContext, TriggerSource: run.TriggerCLI})
	f.gate = f.stage(t, f.owner.ID, 1, run.StageTypePlan)
	generation := 0
	for _, e := range h.Entries {
		wrongStage := *e.StageID != h.stage.ID
		e.StageID = &f.gate.ID
		proofSet(e, "stage_id", f.gate.ID)
		if wrongStage {
			proofSet(e, "stage_id", uuid.New())
		}
		if e.Category == "plan_generated" {
			if generation > 0 {
				defectSQL(t, pool, "UPDATE stages SET state='pending' WHERE id=$1", f.gate.ID)
			}
			f.gate = f.move(t, f.gate, run.StageStateDispatched, run.StageStateRunning)
			src := h.Artifacts[generation]
			generation++
			a, err := artifact.NewPostgresRepository(pool).Create(ctx, artifact.CreateParams{StageID: f.gate.ID, Kind: src.Kind,
				SchemaVersion: src.SchemaVersion, Content: src.Content, ContentHash: src.ContentHash})
			defectOK(t, err)
			f.artifact = a.ID
			proofSet(e, "artifact_id", a.ID)
			proofSet(e, "run_id", f.owner.ID)
			f.event(t, f.owner.ID, e)
			f.gate = f.move(t, f.gate, run.StageStateAwaitingApproval)
			for _, v := range h.Approvals {
				old := v.SubmittedAt.Before(*h.stage.DispatchedAt)
				if (old && generation == 1) || (!old && generation == len(h.Artifacts)) {
					res := f.submit(t, v)
					if !res.Inserted || !res.Approval.SubmittedAt.After(a.CreatedAt) {
						t.Fatal("vote did not follow upload")
					}
				}
			}
			continue
		}
		f.event(t, f.owner.ID, e)
	}
	f.gate = f.move(t, f.gate, run.StageStateSucceeded)
	f.reporter = f.owner
	for i := len(h.Lineage) - 2; i >= 0; i-- {
		p := run.ChildParamsFrom(f.reporter)
		if idx := h.Lineage[i].Run.SliceIndex; idx != nil {
			p.DecomposedFrom, p.SliceIndex = &f.reporter.ID, idx
		}
		f.reporter = create(p)
	}
	f.implement(t, 3)
	return f
}

func freshDefect(t *testing.T, pool *pgxpool.Pool) *defectDB {
	return persistDefect(t, pool, newProofHistory("single"))
}

func (f *defectDB) snapshot(t *testing.T) run.PlanDefectSnapshot {
	row, err := f.repo.GetRun(t.Context(), f.reporter.ID)
	defectOK(t, err)
	s, err := run.LoadPlanDefectSnapshot(t.Context(), row, f.reads)
	defectOK(t, err)
	return s
}

func (f *defectDB) params(t *testing.T) run.PlanDefectAppendParams {
	t.Helper()
	proof, err := run.ProvePlanDefect(f.snapshot(t), f.auth, f.targets, f.policy)
	defectOK(t, err)
	if proof.ArtifactID() != f.artifact {
		t.Fatal("wrong artifact")
	}
	return run.PlanDefectAppendParams{Proof: proof, Report: defectReport()}
}

func defectReport() run.PlanDefectReport {
	return run.PlanDefectReport{Step: 1, CriterionID: "[redacted]", Remedy: "contract", Assumption: "sanitized",
		Evidence: []run.PlanDefectEvidence{{Kind: "command", Command: new("sample"), ExitStatus: new(int64(0)), OutputExcerpt: new("")},
			{Kind: "path", Path: new("file"), StartLine: new(int64(1)), EndLine: new(int64(2)), Lines: new("")}}}
}

func (f *defectDB) counts(t *testing.T, sources, indices int) {
	t.Helper()
	var n, m int
	defectOK(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='plan_defect'),
		(SELECT count(*) FROM plan_defects WHERE run_id=$1)`, f.reporter.ID).Scan(&n, &m))
	if n != sources || m != indices {
		t.Fatalf("committed reports/index %d/%d want %d/%d", n, m, sources, indices)
	}
}

func (f *defectDB) refuse(t *testing.T, p run.PlanDefectAppendParams, want error) {
	t.Helper()
	r, err := f.store.AppendPlanDefect(t.Context(), p)
	if r != nil || err == nil || (want != nil && !errors.Is(err, want)) {
		t.Fatalf("receipt=%t err=%v want %v", r != nil, err, want)
	}
	f.counts(t, 0, 0)
}

func defectHash(t *testing.T, e *audit.Entry) string {
	hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
		Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: e.PrevHash})
	defectOK(t, err)
	return hash
}

func (f *defectDB) chain(t *testing.T) []*audit.Entry {
	entries, err := f.reads.Audit(t.Context(), f.reporter.ID)
	defectOK(t, err)
	var prev *string
	for _, e := range entries {
		if !reflect.DeepEqual(prev, e.PrevHash) || e.EntryHash != defectHash(t, e) {
			t.Fatal("chain invalid")
		}
		prev = &e.EntryHash
	}
	return entries
}

func (f *defectDB) accept(t *testing.T, p run.PlanDefectAppendParams) *run.PlanDefectReceipt {
	t.Helper()
	r, err := f.store.AppendPlanDefect(t.Context(), p)
	defectOK(t, err)
	all := f.chain(t)
	e := all[len(all)-1]
	a := f.auth
	want := run.PlanDefectReceipt{Sequence: e.Sequence, StageID: a.StageID, StageAttempt: a.StageAttempt, PlanArtifactID: f.artifact, BaseSHA: a.BaseSHA}
	if r == nil || *r != want || e.Category != "plan_defect" || *e.ActorSubject != a.Subject || *e.ActorKind != audit.ActorAgent || *e.StageID != a.StageID {
		t.Fatal("receipt or source mismatch")
	}
	var payload struct{ Report run.PlanDefectReport }
	defectOK(t, json.Unmarshal(e.Payload, &payload))
	if !reflect.DeepEqual(payload.Report, p.Report) {
		t.Fatal("sanitized report changed")
	}
	var match bool
	defectOK(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM plan_defects WHERE source_sequence=$1 AND source_entry_hash=$2
		AND run_id=$3 AND stage_id=$4 AND stage_attempt=$5 AND plan_artifact_id=$6 AND base_sha=$7 AND coalesce(account_id::text,'')=$8)`,
		e.Sequence, e.EntryHash, a.RunID, a.StageID, a.StageAttempt, f.artifact, a.BaseSHA, f.reporter.AccountID).Scan(&match))
	st, err := f.repo.GetStage(t.Context(), a.StageID)
	defectOK(t, err)
	if !match || st.State != f.active.State || st.SelfRetryCount != f.active.SelfRetryCount || !a.MatchesAttempt(run.StageAttemptToken(st.DispatchedAt)) {
		t.Fatal("projection mismatch or stage changed")
	}
	return r
}

func TestPlanDefectQuorumHistories(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("unique-subject", func(t *testing.T) {
		f := freshDefect(t, pool)
		before := f.snapshot(t).Approvals
		again := f.submit(t, before[0])
		if again.Inserted || !reflect.DeepEqual(before[0], again.Approval) || len(f.snapshot(t).Approvals) != 1 {
			t.Fatal("duplicate counted")
		}
		f.accept(t, f.params(t))
	})
	for _, mode := range strings.Fields("group permission combined same-group same-permission count-group count-permission count-only") {
		for _, path := range strings.Fields("local inherited revised-scope-retry") {
			for _, variant := range strings.Fields("pair delegated agent reached-first discarded unknown all-counted prior-agent prior-delegated rejected impossible below one-fresh") {
				t.Run(mode+"/"+path+"/"+variant, func(t *testing.T) {
					h := newProofHistory(mode)
					if variant == "delegated" || variant == "agent" {
						subject := "github:delegate"
						if variant == "agent" {
							subject = "operator-agent/delegated"
						}
						e := h.vote(subject, 0)
						h.Entries = []*audit.Entry{h.Entries[0], e, h.Entries[1], h.Entries[2]}
						h.Approvals = []*approval.Approval{h.Approvals[2], h.Approvals[0], h.Approvals[1]}
					}
					if variant == "reached-first" {
						h.Entries[1], h.Entries[2] = h.Entries[2], h.Entries[1]
						for i, e := range h.Entries[1:] {
							proofSet(e, "amend_acceptance_criteria", []any{map[string]string{"action": "restate", "id": "original", "statement": fmt.Sprint(i)}})
						}
					}
					if path == "inherited" {
						h.inherit(3, true)
					}
					allow := true
					prior := ""
					switch variant {
					case "prior-agent":
						prior = "operator-agent/seat"
					case "prior-delegated":
						prior = "github:delegate"
					case "discarded", "unknown":
						prior = "github:x"
						allow = h.gate.CountOnly
					case "one-fresh":
						prior = "github:x"
						h.Approvals = h.Approvals[1:]
						h.Entries = slices.Delete(h.Entries, 1, 2)
						allow = false
					case "all-counted", "rejected", "impossible", "below":
						if variant == "all-counted" || variant == "rejected" {
							prior = "github:x"
						}
						count := 3
						if variant == "below" {
							count = 1
						}
						proofSet(h.Entries[2], "p.count_eligible", count)
						allow = variant == "all-counted"
					}
					if prior != "" || path == "revised-scope-retry" {
						h.prior(prior, path == "revised-scope-retry")
					}
					if variant == "unknown" || variant == "prior-agent" || variant == "rejected" {
						h.Entries = slices.Delete(h.Entries, 1, 2)
						if variant == "rejected" {
							h.Approvals[0].Decision = approval.DecisionReject
						}
					}
					f := persistDefect(t, pool, h)
					if !allow {
						f.denyHistory(t)
						return
					}
					calls := 0
					validate := f.policy.Validate
					f.policy.Validate = func(r *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
						calls++
						for _, e := range events {
							if *e.ActorSubject == prior {
								return errors.New("discarded amendment reached target fold")
							}
						}
						if variant == "reached-first" && (len(events) != 2 || *events[0].ActorSubject != "github:b" ||
							*events[1].ActorSubject != "github:a" || !reflect.DeepEqual(proofFields(events[1])["amend_acceptance_criteria"], []any{map[string]any{"action": "restate", "id": "original", "statement": "1"}})) {
							return errors.New("amendment order wrong")
						}
						return validate(r, p, events, refs)
					}
					f.accept(t, f.params(t))
					f.counts(t, 1, 1)
					if calls != 2 {
						t.Fatalf("validated %d times, want 2", calls)
					}
				})
			}
		}
	}

	for _, name := range strings.Fields("discarded unknown impossible count-only prior-agent prior-delegate prior-reject uncorroborated stale one-delegated duplicate-join conflicting-join delegated-reached delegated-channel delegated-class delegated-rule delegated-missing-snapshot") {
		for _, mode := range strings.Fields("group permission same-group same-permission combined") {
			t.Run(name+"/"+mode, func(t *testing.T) {
				h := newProofHistory(mode)
				allow := false
				switch name {
				case "discarded", "unknown", "impossible", "count-only", "prior-agent", "prior-delegate", "prior-reject", "uncorroborated":
					subject := "github:x"
					switch name {
					case "count-only":
						h = newProofHistory("count-" + strings.TrimPrefix(mode, "same-"))
						allow = true
					case "prior-agent":
						subject = "operator-agent/old"
						allow = true
					case "prior-delegate", "uncorroborated":
						subject = "github:delegate"
						allow = name == "prior-delegate"
					case "discarded":
						proofSet(h.Entries[2], "p.count_eligible", 3)
						allow = true
					case "prior-reject", "impossible":
						proofSet(h.Entries[2], "p.count_eligible", 3)
					}
					h.prior(subject, true)
					switch name {
					case "unknown", "uncorroborated":
						h.Entries = slices.Delete(h.Entries, 1, 2)
					case "prior-reject":
						h.Approvals[0].Decision = approval.DecisionReject
						proofSet(h.Entries[1], "decision", "reject")
						proofSet(h.Entries[1], "predicate_snapshot", "omit")
					case "impossible":
						proofSet(h.Entries[len(h.Entries)-1], "p.count_eligible", 4)
					}
				case "stale":
					h.Approvals = h.Approvals[1:]
					h.Entries = slices.Delete(h.Entries, 1, 2)
					h.prior("github:a", true)
				case "one-delegated":
					h.Approvals = h.Approvals[1:]
					h.Entries = slices.Delete(h.Entries, 1, 2)
					h.vote("github:delegate", 0)
				case "duplicate-join", "conflicting-join":
					dup := *h.Entries[1]
					if name == "conflicting-join" {
						proofSet(&dup, "decision", "reject")
					}
					h.Entries = append(h.Entries, &dup)
				default:
					e := h.vote("github:delegate", 0)
					switch name {
					case "delegated-reached":
						proofSet(e, "p.quorum_reached", true)
					case "delegated-channel":
						proofSet(e, "channel", "api")
					case "delegated-class":
						proofSet(e, "p.submitter_class", "agent")
					case "delegated-rule":
						proofSet(e, "delegated", "omit")
					case "delegated-missing-snapshot":
						proofSet(e, "predicate_snapshot", "omit")
					}
				}
				f := persistDefect(t, pool, h)
				if allow {
					f.accept(t, f.params(t))
					return
				}
				f.denyHistory(t)
			})
		}
	}
	for _, tc := range []struct {
		name, mode, key string
		value           any
	}{
		{"author", "group", "submitter_class", "author"}, {"unlisted", "members", "members_listed", false},
		{"resolution", "permission", "resolved_permission", "read"}, {"missing-resolution", "permission", "resolved_permission", "omit"},
		{"member", "group", "member_resolved", false}, {"missing-member", "group", "member_resolved", "omit"},
		{"reached", "group", "quorum_reached", false}, {"low", "group", "count_eligible", 1},
		{"threshold", "group", "count_required", 1}, {"min_permission", "combined", "min_permission", "read"},
		{"member_of", "combined", "member_of", "org/other"}, {"escalated_member_of", "combined", "escalated_member_of", []string{"org/review"}},
		{"escalated", "combined", "escalated", false}, {"no-listed", "members", "members_listed", "omit"},
		{"principal", "members", "members_principal", "github:b"}, {"credential", "members", "members_credential", "static"},
		{"members", "members", "members", []string{"a"}}, {"baseline-member", "baseline-group", "member_resolved", "omit"},
		{"group-result", "group", "predicate_result", "omit"}, {"members-result", "members", "predicate_result", "omit"},
		{"permission-result", "permission", "predicate_result", "omit"}, {"higher", "group", "count_required", 3},
		{"false-reached", "group", "quorum_reached", true}, {"zero-eligible", "group", "count_eligible", 0},
		{"missing-eligibility", "group", "count_eligible", "omit"}, {"failed", "group", "predicate_result", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProofHistory(tc.mode)
			pos := 1
			if tc.name == "reached" || tc.name == "low" {
				pos = 2
			}
			proofSet(h.Entries[pos], "p."+tc.key, tc.value)
			f := persistDefect(t, pool, h)
			f.denyHistory(t)
			// Audit rows are immutable. Supply a preflight copy with the
			// original peer and prove that the real locked read rejects it.
			s := f.snapshot(t)
			good := newProofHistory(tc.mode)
			proofSet(s.Entries[pos], "predicate_snapshot", proofFields(good.Entries[pos])["predicate_snapshot"])
			p, err := run.ProvePlanDefect(s, f.auth, f.targets, f.policy)
			defectOK(t, err)
			f.refuse(t, run.PlanDefectAppendParams{Proof: p, Report: defectReport()}, run.ErrPlanDefectPlanUnavailable)
		})
	}
	defectDelegatedVotes(t, pool)
	defectGateCases(t, pool)
	for _, mode := range strings.Fields("legacy single count-group count-permission slash reply reaction delegated-legacy ended-before-submission ended-after-report-dispatch") {
		t.Run(mode, func(t *testing.T) {
			h := newProofHistory(mode)
			switch mode {
			case "count-group", "count-permission":
				h.prior("github:x", true)
			case "slash", "reply", "reaction":
				h = newProofHistory("legacy")
				surface := approval.SurfaceGitHubComment
				if mode == "reply" {
					surface = approval.SurfaceGitHubReplyComment
				}
				h.Approvals[0].Surface = surface
				proofSet(h.Entries[1], "surface", surface)
				proofSet(h.Entries[1], "channel", "omit")
			case "delegated-legacy":
				h = newProofHistory("legacy")
				h.vote("github:delegate", 0)
			}
			f := persistDefect(t, pool, h)
			if strings.HasPrefix(mode, "ended-") {
				at := f.active.DispatchedAt.Add(time.Hour)
				if mode == "ended-before-submission" {
					at = f.gate.DispatchedAt.Add(-time.Hour)
				}
				defectSQL(t, pool, "UPDATE stages SET ended_at=$2 WHERE id=$1", f.gate.ID, at)
			}
			f.accept(t, f.params(t))
		})
	}
}

func (f *defectDB) denyHistory(t *testing.T) {
	t.Helper()
	got, err := run.ProvePlanDefect(f.snapshot(t), f.auth, f.targets, f.policy)
	if got != nil || err != run.ErrPlanDefectPlanUnavailable {
		t.Fatalf("unprovable history admitted, err=%v", err)
	}
	f.counts(t, 0, 0)
}

func TestPlanDefectLineageReads(t *testing.T) {
	for _, name := range strings.Fields(`local inherited eight cycle depth parent-id parent-error parent-nil tenant-null tenant-other repo edge slice negative missing-link
		origin zero-id empty-repo no-parent missing-parent zero-parent no-stages no-artifacts no-approvals no-audit local-invalid stage-owner nil-stage zero-stage stage-order nil-stages intervening
		stages parent-stages artifacts approvals audit empty-artifacts nil-artifact wrong-artifact empty-votes nil-vote wrong-vote empty-audit nil-event nil-run wrong-run wrong-owner`) {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			if name != "local" && name != "local-invalid" && name != "stage-order" {
				h.inherit(2, true)
			}
			origin := h.Lineage[0].Run
			fault := errors.New("reader fault")
			want := run.ErrPlanDefectPlanUnavailable
			trace := ""
			expected := "S"
			switch name {
			case "local":
				want = nil
				expected = "SAVC"
			case "inherited":
				want = nil
				expected = "SPSAVC"
			case "eight", "depth":
				h = newProofHistory("single")
				n := 8
				if name == "depth" {
					n++
				}
				h.inherit(n, true)
				origin = h.Lineage[0].Run
				expected = "S" + strings.Repeat("PS", 7)
				if n == 8 {
					want = nil
					expected += "AVC"
				}
			case "cycle":
				origin.ParentRunID = &origin.ID
				origin.DecomposedFrom = origin.ParentRunID
			case "origin":
				origin = nil
				expected = ""
			case "zero-id":
				origin.ID = uuid.Nil
				expected = ""
			case "empty-repo":
				origin.Repo = ""
				expected = ""
			case "missing-parent":
				origin.ParentRunID = nil
			case "zero-parent":
				origin.ParentRunID = new(uuid.Nil)
				origin.DecomposedFrom = origin.ParentRunID
			case "local-invalid":
				h.stage.RequiresApproval = false
			case "stage-owner":
				h.active.RunID = uuid.New()
			case "nil-stage":
				h.Lineage[0].Stages[0] = nil
			case "zero-stage":
				h.active.ID = uuid.Nil
			case "stage-order":
				h.active.Sequence = 0
				h.inherit(2, true)
				origin = h.Lineage[0].Run
				h.Lineage[0].Stages = append(h.Lineage[0].Stages, &run.Stage{ID: uuid.New(), RunID: origin.ID, Sequence: 0})
			case "edge":
				origin.DecomposedFrom = new(uuid.New())
			case "slice":
				origin.SliceIndex = nil
			case "negative":
				origin.SliceIndex = new(-1)
			case "missing-link":
				origin.DecomposedFrom = nil
			case "parent-id", "parent-nil":
				expected = "SP"
			case "parent-error":
				expected = "SP"
				want = fault
			case "tenant-null":
				origin.AccountID = uuid.NewString()
				expected = "SP"
			case "tenant-other":
				origin.AccountID = uuid.NewString()
				h.owner.AccountID = uuid.NewString()
				expected = "SP"
			case "repo":
				h.owner.Repo = "different/repo"
				expected = "SP"
			case "intervening":
				h.Lineage[1].Stages = []*run.Stage{}
				h.owner.ParentRunID = new(uuid.New())
				expected = "SPS"
			case "stages":
				want = fault
			case "parent-stages":
				expected = "SPS"
				want = fault
			case "artifacts", "empty-artifacts", "nil-artifact", "wrong-artifact":
				expected = "SPSA"
			case "approvals", "empty-votes", "nil-vote", "wrong-vote":
				expected = "SPSAV"
			case "audit", "empty-audit", "nil-event", "wrong-run", "nil-run", "wrong-owner":
				expected = "SPSAVC"
			case "no-stages", "no-artifacts", "no-approvals", "no-audit":
				expected = ""
			}
			if name == "artifacts" || name == "approvals" || name == "audit" {
				want = fault
			}
			idx := 0
			reads := run.PlanDefectReads{
				Parent: func(_ context.Context, root *run.Run, id uuid.UUID) (*run.Run, error) {
					trace += "P"
					idx++
					if root != origin || idx >= len(h.Lineage) || id != h.Lineage[idx].Run.ID {
						t.Fatal("unexpected parent read", trace)
					}
					switch name {
					case "parent-error":
						return h.owner, fault
					case "parent-nil":
						return nil, nil
					case "parent-id":
						return &run.Run{ID: uuid.New(), Repo: origin.Repo}, nil
					}
					return h.Lineage[idx].Run, nil
				},
				Stages: func(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
					trace += "S"
					hop := h.Lineage[idx]
					if id != hop.Run.ID {
						t.Fatal("wrong stage read")
					}
					if name == "nil-stages" {
						return nil, nil
					}
					if name == "stages" || name == "parent-stages" && idx == 1 {
						return hop.Stages, fault
					}
					return append([]*run.Stage{}, hop.Stages...), nil
				},
				Artifacts: func(_ context.Context, id uuid.UUID) ([]*artifact.Artifact, error) {
					trace += "A"
					if id != h.stage.ID {
						t.Fatal("wrong artifact read")
					}
					switch name {
					case "artifacts":
						return h.Artifacts, fault
					case "empty-artifacts":
						return nil, nil
					case "nil-artifact":
						return []*artifact.Artifact{nil}, nil
					case "wrong-artifact":
						h.final.StageID = uuid.New()
					}
					return h.Artifacts, nil
				},
				Approvals: func(_ context.Context, id uuid.UUID) ([]*approval.Approval, error) {
					trace += "V"
					if id != h.stage.ID {
						t.Fatal("wrong vote read")
					}
					switch name {
					case "approvals":
						return h.Approvals, fault
					case "empty-votes":
						return nil, nil
					case "nil-vote":
						return []*approval.Approval{nil}, nil
					case "wrong-vote":
						h.Approvals[0].StageID = uuid.New()
					}
					return h.Approvals, nil
				},
				Audit: func(_ context.Context, id uuid.UUID) ([]*audit.Entry, error) {
					trace += "C"
					if id != h.owner.ID {
						t.Fatal("wrong chain read")
					}
					switch name {
					case "audit":
						return h.Entries, fault
					case "empty-audit":
						return nil, nil
					case "nil-event":
						return []*audit.Entry{nil}, nil
					case "nil-run":
						h.Entries[0].RunID = nil
					case "wrong-run":
						h.Entries[0].RunID = new(uuid.New())
					case "wrong-owner":
						h.Entries[0].AccountID = new(uuid.New())
					}
					return h.Entries, nil
				},
			}
			switch name {
			case "no-parent":
				reads.Parent = nil
			case "no-stages":
				reads.Stages = nil
			case "no-artifacts":
				reads.Artifacts = nil
			case "no-approvals":
				reads.Approvals = nil
			case "no-audit":
				reads.Audit = nil
			}
			got, err := run.LoadPlanDefectSnapshot(t.Context(), origin, reads)
			if trace != expected || err != want || (err != nil && !reflect.DeepEqual(got, run.PlanDefectSnapshot{})) {
				t.Fatalf("read trace %q err=%v hops=%d want %q %v", trace, err, len(got.Lineage), expected, want)
			}
			if err == nil {
				_, err = run.ProvePlanDefect(got, h.auth, h.refs, h.policy)
				defectOK(t, err)
			}
		})
	}
}

// Trace the generated statement boundary on a dedicated writer pool. An
// independent pool remains available for barriers and post-commit checks.
type defectTrace func(context.Context, *pgx.Conn, pgx.TraceQueryStartData) context.Context

func (tr defectTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return tr(ctx, c, d)
}
func (defectTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func defectQuery(d pgx.TraceQueryStartData) string {
	if strings.HasPrefix(d.SQL, "-- name: ") {
		return strings.Fields(d.SQL)[2]
	}
	return d.SQL
}

func (f *defectDB) traced(t *testing.T, tr defectTrace) run.PlanDefectStore {
	cfg := f.pool.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	defectOK(t, err)
	t.Cleanup(pool.Close)
	return run.NewPostgresRepository(pool).(run.PlanDefectStore)
}

func (f *defectDB) redispatch(t *testing.T) {
	_, err := run.FailStage(t.Context(), f.repo, f.active.ID, run.FailureA, "test retry")
	defectOK(t, err)
	st, err := f.repo.RetryStage(t.Context(), f.active.ID, run.StageStatePending)
	defectOK(t, err)
	f.active = f.move(t, st, run.StageStateDispatched, run.StageStateRunning)
	if f.auth.MatchesAttempt(run.StageAttemptToken(f.active.DispatchedAt)) {
		t.Fatal("dispatch stamp unchanged")
	}
}

func (f *defectDB) capacity(t *testing.T, want bool) {
	t.Helper()
	got, err := f.store.PlanDefectExistsForStage(t.Context(), f.reporter.ID, f.active.ID, f.reporter.AccountID)
	defectOK(t, err)
	if got != want {
		t.Fatalf("occupancy=%t want %t", got, want)
	}
}

// Break exactly one generated query. Nothing after it except rollback
// is permitted, even if a later read would also refuse the write.
func (f *defectDB) fault(t *testing.T, name string, nth int) run.PlanDefectStore {
	calls := 0
	fired := false
	t.Cleanup(func() {
		if !fired {
			t.Errorf("missed fault %s #%d", name, nth)
		}
	})
	return f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		q := defectQuery(d)
		if fired && q != "rollback" {
			t.Errorf("continued after %s with %s", name, q)
		}
		if q == name {
			calls++
			if calls == nth {
				fired = true
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				return cancelled
			}
		}
		return ctx
	})
}

func TestPlanDefectStorePostgres(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range strings.Fields("local tenant inherited eight dispatched finished-parent") {
		t.Run("accepted/"+name, func(t *testing.T) {
			h := newProofHistory("single")
			switch name {
			case "tenant":
				h.owner.AccountID = uuid.NewString()
			case "inherited", "finished-parent":
				h.inherit(2, true)
			case "eight":
				h.inherit(8, true)
			}
			f := persistDefect(t, pool, h)
			if name == "finished-parent" {
				defectSQL(t, pool, "UPDATE runs SET state='succeeded' WHERE id=$1", f.owner.ID)
			}
			if name == "dispatched" {
				defectSQL(t, pool, "UPDATE stages SET state='dispatched' WHERE id=$1", f.active.ID)
				var err error
				f.active, err = f.repo.GetStage(t.Context(), f.active.ID)
				defectOK(t, err)
				f.mint(t)
			}
			f.capacity(t, false)
			p := f.params(t)
			f.reads = run.PlanDefectReads{Audit: f.reads.Audit}
			f.accept(t, p)
			f.capacity(t, true)
			f.counts(t, 1, 1)
		})
	}
	for _, name := range strings.Fields("empty zero-proof step criterion added-criterion invalid-utf8") {
		t.Run("target-pins/"+name, func(t *testing.T) {
			f := freshDefect(t, pool)
			if name == "added-criterion" {
				f.targets.CriterionHash = [32]byte{}
				f.policy.Validate = func(*run.Run, *plan.Plan, []*audit.Entry, run.PlanDefectTargets) error { return nil }
			}
			p := f.params(t)
			want := run.ErrPlanDefectPlanUnavailable
			switch name {
			case "empty":
				p.Proof = nil
			case "zero-proof":
				p.Proof = &run.PlanDefectProof{}
				p.Report = run.PlanDefectReport{}
			case "step":
				p.Report.Step++
			case "criterion":
				p.Report.CriterionID = ""
			case "invalid-utf8":
				p.Report.Assumption = "\xff"
				want = run.ErrPlanDefectInvalidSource
			}
			f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
				t.Error("unbound target reached transaction")
				return ctx
			})
			f.refuse(t, p, want)
		})
	}
	for _, name := range strings.Fields("terminal-run different-current type pending parked terminal missing-stamp unequal-attempt absent account repo moved-gate replaced-gate") {
		t.Run("guard/"+name, func(t *testing.T) {
			f := freshDefect(t, pool)
			p := f.params(t)
			want := run.ErrPlanDefectAttemptMismatch
			switch name {
			case "account", "repo":
				want = run.ErrPlanDefectPlanUnavailable
				if name == "account" {
					defectChangeOwner(t, pool, f.reporter.ID)
				} else {
					defectSQL(t, pool, "UPDATE runs SET repo='other/repo' WHERE id=$1", f.reporter.ID)
				}
			case "replaced-gate":
				want = run.ErrPlanDefectPlanUnavailable
				defectSQL(t, pool, "UPDATE stages SET stage_type='review' WHERE id=$1", f.gate.ID)
				other := f.stage(t, f.reporter.ID, 2, run.StageTypePlan)
				f.move(t, other, run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded)
			case "moved-gate":
				want = run.ErrPlanDefectPlanUnavailable
				defectSQL(t, pool, "UPDATE stages SET run_id=$2 WHERE id=$1", f.gate.ID, makeRun(t, f.repo).ID)
			case "terminal-run":
				defectSQL(t, pool, "UPDATE runs SET state='failed' WHERE id=$1", f.reporter.ID)
			case "different-current":
				f.move(t, f.stage(t, f.reporter.ID, 2, run.StageTypeReview), run.StageStateDispatched)
			case "type":
				defectSQL(t, pool, "UPDATE stages SET stage_type='review' WHERE id=$1", f.active.ID)
			case "pending", "parked", "terminal":
				state := map[string]string{"pending": "pending", "parked": "awaiting_input", "terminal": "succeeded"}[name]
				defectSQL(t, pool, "UPDATE stages SET state=$2 WHERE id=$1", f.active.ID, state)
			case "missing-stamp":
				defectSQL(t, pool, "UPDATE stages SET dispatched_at=NULL WHERE id=$1", f.active.ID)
			case "unequal-attempt":
				defectSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", f.active.ID)
			case "absent":
				defectSQL(t, pool, "DELETE FROM stages WHERE id=$1", f.active.ID)
			}
			f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
				q := defectQuery(d)
				if q == "LockPlanDefectToken" || (name == "account" || name == "repo") && q == "LockPlanDefectStages" {
					t.Error("read past stale authority", q)
				}
				return ctx
			})
			f.refuse(t, p, want)
		})
	}
	for _, name := range strings.Fields("id wrong-returned-id run scope stage attempt sha expired revoked missing legacy elapsed") {
		t.Run("token-at-write/"+name, func(t *testing.T) { defectTokenRace(t, pool, name) })
	}
	for _, q := range strings.Fields(`SetPlanDefectLockTimeout GetRun LockPlanDefectStages LockRunForUpdate GetRunAccountID ListStagesForRun
		LockPlanDefectToken PlanDefectExistsForStage LockStageForUpdate LockPlanDefectArtifact ListArtifactsForStage ListApprovalsForStage ListAuditEntriesForRun
		GetLastAuditEntryForRun AppendAuditEntry InsertPlanDefect`) {
		n := 1
		switch q {
		case "GetRun", "LockPlanDefectStages", "ListStagesForRun":
			n = 2
		case "LockRunForUpdate", "GetRunAccountID":
			n = 3
		}
		for i := 1; i <= n; i++ {
			t.Run(fmt.Sprintf("read/%s/%d", q, i), func(t *testing.T) {
				h := newProofHistory("single")
				h.inherit(2, true)
				f := persistDefect(t, pool, h)
				p := f.params(t)
				f.store = f.fault(t, q, i)
				f.refuse(t, p, context.Canceled)
			})
		}
	}
	for _, name := range strings.Fields("chain projection commit") {
		t.Run("rollback/"+name, func(t *testing.T) { defectRollback(t, pool, name) })
	}
	t.Run("elapsed", func(t *testing.T) { defectExpiryWait(t, pool) })
	t.Run("audit-transition", func(t *testing.T) { defectAuditTransition(t, pool) })
	t.Run("lock-order", func(t *testing.T) { defectOrder(t, pool) })
	for _, name := range strings.Fields("stage predecessor run parent token artifact approval-fk artifact-fk") {
		t.Run("serialization/"+name, func(t *testing.T) { defectLockProbe(t, pool, name) })
	}
	for _, name := range strings.Fields("membership-only ancestor-phantom repo-changed owner-changed") {
		t.Run(name, func(t *testing.T) { defectMembership(t, pool, name) })
	}
}

func defectChangeOwner(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	owner := uuid.New()
	defectSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES($1,$2)", owner, owner.String())
	defectSQL(t, pool, "UPDATE runs SET account_id=$2 WHERE id=$1", id, owner)
}

func defectTokenRace(t *testing.T, pool *pgxpool.Pool, name string) {
	f := freshDefect(t, pool)
	p := f.params(t)
	token := f.auth.TokenID
	want := run.ErrPlanDefectAttemptMismatch
	var expiry time.Time
	waited := false
	if name == "wrong-returned-id" {
		f.mint(t)
	}
	// Interleave after preflight and just before taking the token lock.
	f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		q := defectQuery(d)
		if q == "PlanDefectExistsForStage" && name != "elapsed" {
			t.Error("capacity reached with stale token")
		}
		if q == "LockStageForUpdate" && name == "elapsed" {
			waited = true
			time.Sleep(time.Until(expiry) + time.Millisecond)
		}
		if q != "LockPlanDefectToken" {
			return ctx
		}
		switch name {
		case "wrong-returned-id":
			d.Args[0] = f.auth.TokenID
		case "run":
			defectSQL(t, pool, "UPDATE mcp_tokens SET run_id=$2 WHERE id=$1", token, makeRun(t, f.repo).ID)
		case "id":
			d.Args[0] = uuid.New()
		case "scope", "legacy":
			defectSQL(t, pool, "UPDATE mcp_tokens SET scopes=ARRAY['mcp:read'],stage_id=NULL,stage_attempt=NULL,base_sha=NULL WHERE id=$1", token)
		case "stage":
			defectSQL(t, pool, "UPDATE mcp_tokens SET stage_id=$2 WHERE id=$1", token, uuid.New())
		case "attempt":
			defectSQL(t, pool, "UPDATE mcp_tokens SET stage_attempt=stage_attempt||' ' WHERE id=$1", token)
		case "sha":
			defectSQL(t, pool, "UPDATE mcp_tokens SET base_sha=repeat('e',40) WHERE id=$1", token)
		case "expired":
			defectSQL(t, pool, "UPDATE mcp_tokens SET expires_at=issued_at-interval '1 hour' WHERE id=$1", token)
		case "revoked":
			defectSQL(t, pool, "UPDATE mcp_tokens SET revoked_at=now() WHERE id=$1", token)
		case "missing":
			defectSQL(t, pool, "DELETE FROM mcp_tokens WHERE id=$1", token)
		case "elapsed":
			expiry = time.Now().Add(timescale.D(200 * time.Millisecond))
			defectSQL(t, pool, "UPDATE mcp_tokens SET expires_at=$2 WHERE id=$1", token, expiry)
		}
		return ctx
	})
	switch name {
	case "id", "missing", "revoked", "expired", "elapsed":
		want = run.ErrPlanDefectAuthentication
	case "wrong-returned-id", "run":
		want = run.ErrPlanDefectAuthority
	case "scope", "legacy":
		want = run.ErrPlanDefectScope
	}
	f.refuse(t, p, want)
	if name == "elapsed" && !waited {
		t.Fatal("expiry test missed locked interval")
	}
}

// A deferred trigger fails after both writes would otherwise be durable.
func defectBreakWrite(t *testing.T, pool *pgxpool.Pool, name string) func() {
	table, when := "plan_defects", ""
	if name == "chain" {
		table = "audit_entries"
	}
	if name == "commit" {
		when = "DEFERRABLE INITIALLY DEFERRED"
	}
	defectSQL(t, pool, `CREATE FUNCTION fail_defect() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'defect write fault'; END $$;
		CREATE CONSTRAINT TRIGGER fail_defect AFTER INSERT ON `+table+" "+when+` FOR EACH ROW EXECUTE FUNCTION fail_defect()`)
	return func() { defectSQL(t, pool, "DROP TRIGGER fail_defect ON "+table+"; DROP FUNCTION fail_defect()") }
}

func defectRollback(t *testing.T, pool *pgxpool.Pool, name string) {
	f := freshDefect(t, pool)
	p := f.params(t)
	restore := defectBreakWrite(t, pool, name)
	var queries []string
	writer := f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		queries = append(queries, defectQuery(d))
		return ctx
	})
	r, err := writer.AppendPlanDefect(t.Context(), p)
	restore()
	if r != nil || err == nil || !strings.Contains(err.Error(), "defect write fault") || !slices.Contains(queries, "AppendAuditEntry") ||
		slices.Contains(queries, "InsertPlanDefect") != (name != "chain") || slices.Contains(queries, "commit") != (name == "commit") {
		t.Fatalf("wrong rollback point, receipt=%t err=%v queries=%v", r != nil, err, queries)
	}
	f.counts(t, 0, 0)
	f.capacity(t, false)
	f.accept(t, p)
}

func defectOrder(t *testing.T, pool *pgxpool.Pool) {
	h := newProofHistory("single")
	h.inherit(3, true)
	f := persistDefect(t, pool, h)
	p := f.params(t)
	var trace, stages, runs []string
	var pid uint32
	f.store = f.traced(t, func(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		if pid != 0 && pid != c.PgConn().PID() {
			t.Error("changed transaction connection")
		}
		pid = c.PgConn().PID()
		q := defectQuery(d)
		trace = append(trace, q)
		switch q {
		case "LockPlanDefectStages":
			stages = append(stages, fmt.Sprint(d.Args[0]))
		case "LockRunForUpdate":
			runs = append(runs, fmt.Sprint(d.Args[0]))
		}
		return ctx
	})
	f.accept(t, p)
	want := strings.Fields(`begin SetPlanDefectLockTimeout GetRun LockPlanDefectStages GetRun LockPlanDefectStages GetRun LockPlanDefectStages
		LockRunForUpdate GetRunAccountID LockRunForUpdate GetRunAccountID LockRunForUpdate GetRunAccountID
		ListStagesForRun ListStagesForRun ListStagesForRun LockPlanDefectToken PlanDefectExistsForStage LockStageForUpdate
		LockPlanDefectArtifact ListArtifactsForStage ListApprovalsForStage ListAuditEntriesForRun LockRunForUpdate GetRunAccountID
		GetLastAuditEntryForRun AppendAuditEntry InsertPlanDefect commit`)
	if !slices.Equal(trace, want) || !slices.IsSorted(stages) || !slices.Equal(runs[:3], stages) {
		t.Fatalf("unexpected lock order %v %v %v", trace, stages, runs)
	}
}

// Probe real conflicts during the protected interval. NOWAIT avoids
// relying on a goroutine being scheduled within a particular time window.
func defectLockProbe(t *testing.T, pool *pgxpool.Pool, name string) {
	h := newProofHistory("single")
	h.inherit(2, true)
	f := persistDefect(t, pool, h)
	prior := f.stage(t, f.reporter.ID, 2, run.StageTypeReview)
	p := f.params(t)
	probed := false
	f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		if defectQuery(d) != "ListArtifactsForStage" {
			return ctx
		}
		probed = true
		table, id := "stages", f.active.ID
		switch name {
		case "predecessor":
			id = prior.ID
		case "run":
			table, id = "runs", f.reporter.ID
		case "parent":
			table, id = "runs", f.owner.ID
		case "artifact":
			table, id = "artifacts", f.artifact
		case "token":
			table, id = "mcp_tokens", f.auth.TokenID
		}
		tx, err := pool.Begin(ctx)
		defectOK(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, "SET LOCAL lock_timeout='100ms'")
		defectOK(t, err)
		switch name {
		case "approval-fk":
			_, err = tx.Exec(ctx, "INSERT INTO approvals(id,stage_id,approver_subject,decision,surface) VALUES($1,$2,'github:rival','approve','api')", uuid.New(), f.gate.ID)
		case "artifact-fk":
			_, err = tx.Exec(ctx, "INSERT INTO artifacts(id,stage_id,kind,content,content_hash) VALUES($1,$2,'plan','{}','hash')", uuid.New(), f.gate.ID)
		default:
			_, err = tx.Exec(ctx, "SELECT id FROM "+table+" WHERE id=$1 FOR NO KEY UPDATE NOWAIT", id)
		}
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "55P03" {
			t.Errorf("rival %s did not conflict: %v", name, err)
		}
		return ctx
	})
	f.accept(t, p)
	if !probed {
		t.Fatal("missed lock probe")
	}
}

func defectMembership(t *testing.T, pool *pgxpool.Pool, name string) {
	h := newProofHistory("single")
	if name == "ancestor-phantom" {
		h.inherit(2, true)
	}
	f := persistDefect(t, pool, h)
	p := f.params(t)
	inserted := false
	f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		switch defectQuery(d) {
		case "LockRunForUpdate":
			if !inserted {
				inserted = true
				switch name {
				case "repo-changed":
					defectSQL(t, pool, "UPDATE runs SET repo='other/widget' WHERE id=$1", f.owner.ID)
				case "owner-changed":
					defectChangeOwner(t, pool, f.owner.ID)
				default:
					f.stage(t, f.owner.ID, 5, run.StageTypeReview)
				}
			}
		case "LockPlanDefectToken":
			t.Error("membership change reached token")
		case "ListStagesForRun":
			if name == "owner-changed" || name == "repo-changed" {
				t.Error("read stages after locked ownership changed")
			}
		}
		return ctx
	})
	want := run.ErrPlanDefectPlanUnavailable
	if name == "membership-only" {
		want = run.ErrPlanDefectAttemptMismatch
	}
	f.refuse(t, p, want)
	if !inserted {
		t.Fatal("missed concurrent change")
	}
}

type defectArgError struct{ err error }

func (e defectArgError) UUIDValue() (pgtype.UUID, error) { return pgtype.UUID{}, e.err }

type defectWriteResult struct {
	receipt *run.PlanDefectReceipt
	err     error
}

func defectWait[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timescale.D(8 * time.Second)):
		t.Fatal("missed transaction barrier")
	}
	var zero T
	return zero
}

func defectBlocked(t *testing.T, pool *pgxpool.Pool, pid uint32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	defer cancel()
	for {
		var waiting bool
		defectOK(t, pool.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1))>0", pid).Scan(&waiting))
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *defectDB) start(t *testing.T, store run.PlanDefectStore, p run.PlanDefectAppendParams) <-chan defectWriteResult {
	done := make(chan defectWriteResult, 1)
	ctx := t.Context()
	go func() {
		r, err := store.AppendPlanDefect(ctx, p)
		done <- defectWriteResult{r, err}
	}()
	return done
}

func (f *defectDB) observe(t *testing.T, query string, release <-chan struct{}) (run.PlanDefectStore, <-chan uint32) {
	at := make(chan uint32, 1)
	fired := false
	store := f.traced(t, func(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		if !fired && defectQuery(d) == query {
			fired = true
			at <- c.PgConn().PID()
			if release != nil {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		return ctx
	})
	return store, at
}

func TestPlanDefectRedispatchRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range strings.Fields("redispatch revocation deletion predecessor owner lock-timeout") {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := freshDefect(t, pool)
			p := f.params(t)
			tx, err := pool.Begin(ctx)
			defectOK(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			query := "LockPlanDefectStages"
			want := run.ErrPlanDefectAttemptMismatch
			switch name {
			case "redispatch", "lock-timeout":
				_, err = tx.Exec(ctx, "UPDATE stages SET state='pending' WHERE id=$1", f.active.ID)
				defectOK(t, err)
				_, err = tx.Exec(ctx, "UPDATE stages SET state='dispatched' WHERE id=$1", f.active.ID)
			case "revocation", "deletion":
				query = "LockPlanDefectToken"
				want = run.ErrPlanDefectAuthentication
				stmt := "UPDATE mcp_tokens SET revoked_at=now() WHERE id=$1"
				if name == "deletion" {
					stmt = "DELETE FROM mcp_tokens WHERE id=$1"
				}
				_, err = tx.Exec(ctx, stmt, f.auth.TokenID)
			case "predecessor":
				query = "LockRunForUpdate"
				_, err = tx.Exec(ctx, `INSERT INTO stages(id,run_id,sequence,stage_type,state,executor_kind,executor_ref)
					VALUES($1,$2,2,'review','running','agent','test')`, uuid.New(), f.reporter.ID)
			case "owner":
				query = "LockRunForUpdate"
				want = run.ErrPlanDefectPlanUnavailable
				id := uuid.New()
				_, err = tx.Exec(ctx, "INSERT INTO accounts(id,account_key) VALUES($1,$2)", id, id.String())
				defectOK(t, err)
				_, err = tx.Exec(ctx, "UPDATE runs SET account_id=$2 WHERE id=$1", f.reporter.ID, id)
			}
			defectOK(t, err)
			store, at := f.observe(t, query, nil)
			done := f.start(t, store, p)
			defectBlocked(t, pool, defectWait(t, at))
			if name == "lock-timeout" {
				want = run.ErrPlanDefectPlanUnavailable
			} else {
				defectOK(t, tx.Commit(ctx))
			}
			out := defectWait(t, done)
			if out.receipt != nil || out.err != want {
				t.Fatalf("race receipt=%t err=%v want %v", out.receipt != nil, out.err, want)
			}
			f.counts(t, 0, 0)
		})
	}
	for name, fail := range map[string]error{"deadline": context.DeadlineExceeded, "statement-timeout": &pgconn.PgError{Code: "57014"},
		"deadlock": &pgconn.PgError{Code: "40P01"}, "missing-row": pgx.ErrNoRows} {
		t.Run(name, func(t *testing.T) {
			f := freshDefect(t, pool)
			f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
				if defectQuery(d) == "LockStageForUpdate" {
					d.Args[0] = defectArgError{fail}
				}
				return ctx
			})
			f.refuse(t, f.params(t), run.ErrPlanDefectPlanUnavailable)
		})
	}
	t.Run("fk-opposite-run-lock", func(t *testing.T) {
		f := freshDefect(t, pool)
		p := f.params(t)
		ctx := t.Context()
		tx, err := pool.Begin(ctx)
		defectOK(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, "INSERT INTO artifacts(id,stage_id,kind,content,content_hash) VALUES($1,$2,'plan','{}','rival')", uuid.New(), f.gate.ID)
		defectOK(t, err)
		release := make(chan struct{})
		store, at := f.observe(t, "LockStageForUpdate", release)
		done := f.start(t, store, p)
		defectWait(t, at)
		pid := tx.Conn().PgConn().PID()
		rival := make(chan error, 1)
		go func() {
			_, err := tx.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", f.reporter.ID)
			rival <- err
		}()
		defectBlocked(t, pool, pid)
		close(release)
		// Either transaction can be selected as the deadlock victim.
		res := defectWait(t, done)
		err = defectWait(t, rival)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "40P01" {
			defectOK(t, res.err)
			if res.receipt == nil {
				t.Fatal("missing survivor receipt")
			}
			f.counts(t, 1, 1)
		} else {
			defectOK(t, err)
			if res.receipt != nil || res.err != run.ErrPlanDefectPlanUnavailable {
				t.Fatalf("unexpected lock refusal %v", res.err)
			}
			f.counts(t, 0, 0)
		}
	})
}

func TestPlanDefectCapacity(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range strings.Fields("race both-free post-wait") {
		t.Run(name, func(t *testing.T) {
			f := freshDefect(t, pool)
			first := f.params(t)
			f.capacity(t, false)
			f.mint(t)
			second := f.params(t)
			f.capacity(t, false)
			hold := make(chan struct{})
			writer, at := f.observe(t, "commit", hold)
			rival, started := f.observe(t, "LockPlanDefectStages", nil)
			a := f.start(t, writer, first)
			defectWait(t, at)
			b := f.start(t, rival, second)
			defectBlocked(t, pool, defectWait(t, started))
			close(hold)
			winner, loser := defectWait(t, a), defectWait(t, b)
			if winner.err != nil || winner.receipt == nil || loser.err != run.ErrPlanDefectBudgetExhausted || loser.receipt != nil {
				t.Fatalf("race winner=%v loser=%v", winner.err, loser.err)
			}
			f.counts(t, 1, 1)
			f.capacity(t, true)
			entries := f.chain(t)
			if entries[len(entries)-1].Sequence != winner.receipt.Sequence {
				t.Fatal("wrong winner")
			}
		})
	}
	for _, name := range strings.Fields("occupied remint ended-attempt child-failure fixup-failure index-loss rebuilt independent other-run other-category phantom-index different-body") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			if name == "child-failure" {
				h.inherit(2, true)
			}
			if name == "remint" {
				h.owner.AccountID = uuid.NewString()
			}
			f := persistDefect(t, pool, h)
			p := f.params(t)
			switch name {
			case "phantom-index":
				f.phantom(t)
				f.capacity(t, false)
				f.accept(t, p)
				f.counts(t, 1, 2)
				return
			case "other-category", "fixup-failure":
				f.event(t, f.reporter.ID, &audit.Entry{StageID: &f.active.ID, Category: "stage_fixup_triggered", Payload: proofJSON(map[string]any{})})
				f.capacity(t, false)
			}
			f.accept(t, p)
			old := p
			indices := 1
			switch name {
			case "remint":
				f.mint(t)
				p = f.params(t)
			case "different-body":
				p.Report.Assumption = "another"
			case "ended-attempt", "child-failure", "fixup-failure":
				f.redispatch(t)
				r, err := f.store.AppendPlanDefect(t.Context(), old)
				if err != run.ErrPlanDefectAttemptMismatch || r != nil {
					t.Fatalf("stale grant err=%v", err)
				}
				f.mint(t)
				p = f.params(t)
			case "independent":
				f.move(t, f.active, run.StageStateSucceeded)
				f.implement(t, 4)
				f.capacity(t, false)
				f.accept(t, f.params(t))
				f.counts(t, 2, 2)
				return
			case "other-run":
				other := freshDefect(t, pool)
				other.capacity(t, false)
				other.accept(t, other.params(t))
			case "index-loss", "rebuilt":
				defectSQL(t, pool, "DELETE FROM plan_defects WHERE run_id=$1", f.reporter.ID)
				indices = 0
				if name == "rebuilt" {
					defectOK(t, f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, ""))
					indices = 1
				}
			}
			f.capacity(t, true)
			blocked := f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
				if defectQuery(d) == "LockStageForUpdate" {
					t.Error("occupied slot reached evidence locks")
				}
				return ctx
			})
			r, err := blocked.AppendPlanDefect(t.Context(), p)
			if err != run.ErrPlanDefectBudgetExhausted || r != nil {
				t.Fatalf("occupied stage receipt=%t err=%v", r != nil, err)
			}
			f.counts(t, 1, indices)
			st, err := f.repo.GetStage(t.Context(), f.active.ID)
			defectOK(t, err)
			if st.SelfRetryCount != f.active.SelfRetryCount || st.State != f.active.State {
				t.Fatal("budget refusal changed stage")
			}
		})
	}
	t.Run("rollback", func(t *testing.T) { defectRollback(t, pool, "commit") })
	t.Run("probe-error", func(t *testing.T) {
		f := freshDefect(t, pool)
		bad := f.fault(t, "PlanDefectExistsForStage", 1)
		occupied, err := bad.PlanDefectExistsForStage(t.Context(), f.reporter.ID, f.active.ID, "")
		if occupied || !errors.Is(err, context.Canceled) {
			t.Fatalf("probe error lost %v", err)
		}
		f.accept(t, f.params(t))
	})
	t.Run("lookup-error", func(t *testing.T) {
		f := freshDefect(t, pool)
		f.store = f.fault(t, "PlanDefectExistsForStage", 1)
		f.refuse(t, f.params(t), context.Canceled)
	})
}

func (f *defectDB) phantom(t *testing.T) {
	defectSQL(t, f.pool, `INSERT INTO plan_defects(source_sequence,source_entry_hash,account_id,run_id,stage_id,stage_attempt,plan_artifact_id,base_sha)
		SELECT -nextval('audit_entries_sequence_seq'), 'surplus',account_id,id,$2,'obsolete',$3,'old' FROM runs WHERE id=$1`, f.reporter.ID, f.active.ID, f.artifact)
}

func TestPlanDefectApprovalRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range strings.Fields("mixed delegated-mixed discarded unknown artifact-pin") {
		t.Run(name, func(t *testing.T) { defectBadHistory(t, pool, name) })
	}
	for _, name := range strings.Fields(`replacement revision late-vote duplicate-join conflicting-join workflow workflow-id policy-label forge-context trigger effective-predicate
		owner-account lineage cycle slice negative-slice valid-slice intervening repo gate-moved new-predecessor membership dispatch content artifact-hash old-generation earlier-upload
		generation-hash generation-order decision-hash decision-order amendment vote retarget change-after-proof`) {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			h.inherit(2, true)
			h.prior("", true)
			f := persistDefect(t, pool, h)
			ctx := t.Context()
			s := f.snapshot(t)
			events := s.Entries
			decision := events[len(events)-1]
			// Immutable rows cannot be updated in Postgres. For those races
			// give preflight a different, independently valid value, leaving
			// the actual locked history and its append-only triggers intact.
			switch name {
			case "generation-hash":
				events[0].EntryHash = "different"
			case "generation-order":
				for _, e := range events {
					e.Sequence++
				}
			case "decision-hash":
				decision.EntryHash = "different"
			case "decision-order":
				decision.Sequence++
			case "vote":
				s.Approvals[0].Comment = new("different")
			case "amendment":
				proofSet(decision, "amend_acceptance_criteria", []any{map[string]string{"action": "restate", "id": "original", "statement": "changed"}})
			}
			calls := 0
			validate := f.policy.Validate
			f.policy.Validate = func(r *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
				calls++
				if calls == 2 && name == "retarget" {
					return errors.New("no longer live")
				}
				return validate(r, p, events, refs)
			}
			if name == "effective-predicate" {
				f.policy.Gate = func(_ *run.Run, _ *plan.Plan) (run.PlanDefectGate, error) {
					g := proofGate("single")
					g.AllowComments = calls > 0
					return g, nil
				}
			}
			proof, err := run.ProvePlanDefect(s, f.auth, f.targets, f.policy)
			defectOK(t, err)
			p := run.PlanDefectAppendParams{Proof: proof, Report: defectReport()}
			switch name {
			case "replacement":
				a := s.Artifacts[len(s.Artifacts)-1]
				_, err = artifact.NewPostgresRepository(pool).Create(ctx, artifact.CreateParams{StageID: f.gate.ID, Kind: a.Kind, Content: a.Content, ContentHash: a.ContentHash, SchemaVersion: a.SchemaVersion})
				defectOK(t, err)
			case "revision":
				f.event(t, f.owner.ID, &audit.Entry{Category: "plan_revised", ActorKind: new(audit.ActorUser), StageID: &f.gate.ID, Payload: proofJSON(map[string]any{"stage_id": f.gate.ID})})
			case "late-vote":
				v := *s.Approvals[0]
				v.ApproverSubject = "github:late"
				if !f.submit(t, &v).Inserted {
					t.Fatal("late vote not inserted")
				}
			case "duplicate-join", "conflicting-join":
				if name == "conflicting-join" {
					proofSet(decision, "decision", "reject")
				}
				f.event(t, f.owner.ID, decision)
			case "workflow":
				defectSQL(t, pool, "UPDATE runs SET workflow_spec=$2 WHERE id=$1", f.owner.ID, []byte("changed"))
			case "workflow-id":
				defectSQL(t, pool, "UPDATE runs SET workflow_id='other' WHERE id=$1", f.owner.ID)
			case "policy-label":
				defectSQL(t, pool, "UPDATE runs SET issue_context=$2 WHERE id=$1", f.owner.ID, proofJSON(run.IssueContext{Labels: []string{"changed"}}))
			case "forge-context":
				defectSQL(t, pool, "UPDATE runs SET installation_id=123 WHERE id=$1", f.owner.ID)
			case "trigger":
				defectSQL(t, pool, "UPDATE runs SET trigger_ref='changed' WHERE id=$1", f.owner.ID)
			case "owner-account":
				defectChangeOwner(t, pool, f.owner.ID)
			case "lineage":
				defectSQL(t, pool, "UPDATE runs SET parent_run_id=NULL WHERE id=$1", f.reporter.ID)
			case "cycle":
				defectSQL(t, pool, "UPDATE runs SET parent_run_id=$2 WHERE id=$1", f.owner.ID, f.reporter.ID)
			case "slice", "valid-slice", "negative-slice":
				idx := map[string]int{"slice": 99, "valid-slice": 0, "negative-slice": -1}[name]
				defectSQL(t, pool, "UPDATE runs SET slice_index=$2 WHERE id=$1", f.reporter.ID, idx)
			case "intervening":
				f.stage(t, f.reporter.ID, 2, run.StageTypePlan)
			case "repo":
				defectSQL(t, pool, "UPDATE runs SET repo='other/repo' WHERE id=$1", f.owner.ID)
			case "gate-moved":
				defectSQL(t, pool, "UPDATE stages SET run_id=$2 WHERE id=$1", f.gate.ID, f.reporter.ID)
			case "new-predecessor":
				f.move(t, f.stage(t, f.reporter.ID, 2, run.StageTypeReview), run.StageStateDispatched)
				f.refuse(t, p, run.ErrPlanDefectAttemptMismatch)
				return
			case "membership":
				f.stage(t, f.owner.ID, 5, run.StageTypeReview)
			case "dispatch":
				defectSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at+interval '1 hour' WHERE id=$1", f.gate.ID)
			case "content", "earlier-upload":
				row := s.Artifacts[len(s.Artifacts)-1]
				if name == "earlier-upload" {
					row = s.Artifacts[1]
				}
				var obj map[string]any
				defectOK(t, json.Unmarshal(row.Content, &obj))
				obj["predicted_runtime_minutes"] = 25
				defectSQL(t, pool, "UPDATE artifacts SET content=$2 WHERE id=$1", row.ID, proofJSON(obj))
			case "artifact-hash":
				defectSQL(t, pool, "UPDATE artifacts SET content_hash=repeat('d',64) WHERE id=$1", f.artifact)
			case "old-generation":
				defectSQL(t, pool, "DELETE FROM artifacts WHERE id=$1", s.Artifacts[0].ID)
			case "change-after-proof":
				f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
					if defectQuery(d) == "LockPlanDefectStages" && d.Args[0] == f.owner.ID {
						defectSQL(t, pool, "UPDATE runs SET workflow_id='new' WHERE id=$1", f.owner.ID)
					}
					return ctx
				})
			}
			f.refuse(t, p, run.ErrPlanDefectPlanUnavailable)
			if name == "retarget" && calls != 2 {
				t.Fatal("locked target fold skipped")
			}
		})
	}
}

func (f *defectDB) index(t *testing.T) string {
	t.Helper()
	var result string
	defectOK(t, f.pool.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(p ORDER BY source_sequence)::text,'[]') FROM plan_defects p WHERE run_id=$1`, f.reporter.ID).Scan(&result))
	return result
}

func (f *defectDB) damageIndex(t *testing.T) string {
	t.Helper()
	defectSQL(t, f.pool, "UPDATE plan_defects SET stage_attempt='stale',source_entry_hash='wrong' WHERE run_id=$1", f.reporter.ID)
	f.phantom(t)
	return f.index(t)
}

func TestPlanDefectRebuildFromChain(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := t.Context()
	controlHistory := newProofHistory("single")
	controlHistory.owner.AccountID = uuid.NewString()
	control := persistDefect(t, pool, controlHistory)
	control.accept(t, control.params(t))
	other := control.index(t)
	defer func() {
		if other != control.index(t) {
			t.Error("unrelated tenant changed")
		}
	}()
	for _, mode := range strings.Fields("tenant null-tenant surplus-only") {
		t.Run(mode, func(t *testing.T) {
			h := newProofHistory("single")
			if mode == "tenant" {
				h.owner.AccountID = uuid.NewString()
			}
			f := persistDefect(t, pool, h)
			if mode != "surplus-only" {
				f.accept(t, f.params(t))
				f.move(t, f.active, run.StageStateSucceeded)
				f.implement(t, 4)
				f.accept(t, f.params(t))
			}
			want, before := f.index(t), f.chain(t)
			defectSQL(t, pool, "DELETE FROM mcp_tokens WHERE run_id=$1", f.reporter.ID)
			defectSQL(t, pool, "DELETE FROM plan_defects WHERE run_id=$1 AND stage_id=$2", f.reporter.ID, f.active.ID)
			if f.damageIndex(t) == want {
				t.Fatal("old projection indistinguishable")
			}
			for range 2 {
				defectOK(t, f.store.RebuildPlanDefectsForRun(ctx, f.reporter.ID, f.reporter.AccountID))
				if f.index(t) != want || !reflect.DeepEqual(before, f.chain(t)) || control.index(t) != other {
					t.Fatal("incorrect replay or history changed")
				}
			}
		})
	}
	for name, query := range map[string]string{"source-read": "ListPlanDefectSources", "delete": "DeletePlanDefectsForRun", "insert": "InsertPlanDefect",
		"timeout": "SetPlanDefectLockTimeout", "lock": "LockRunForUpdate", "account": "GetRunAccountID", "commit": "", "wrong-tenant": "", "source-account": "", "source-run": ""} {
		t.Run(name, func(t *testing.T) {
			f := freshDefect(t, pool)
			f.accept(t, f.params(t))
			before, chain := f.damageIndex(t), f.chain(t)
			account := ""
			want := error(context.Canceled)
			switch name {
			case "wrong-tenant":
				account = control.reporter.AccountID
				want = run.ErrPlanDefectPlanUnavailable
			case "commit":
				defer defectBreakWrite(t, pool, "commit")()
				want = nil
			case "source-account", "source-run":
				want = run.ErrPlanDefectInvalidSource
				foreign := makeRun(t, f.repo)
				if name == "source-run" {
					e := chain[len(chain)-1]
					f.event(t, foreign.ID, e)
				}
				if name == "source-account" {
					defectChangeOwner(t, pool, f.reporter.ID)
					var err error
					account, err = f.repo.GetRunAccountID(ctx, f.reporter.ID)
					defectOK(t, err)
					defectSQL(t, pool, "UPDATE plan_defects SET account_id=$2 WHERE run_id=$1", f.reporter.ID, uuid.MustParse(account))
					before = f.index(t)
				}
				f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
					if defectQuery(d) == "ListPlanDefectSources" {
						if name == "source-account" {
							d.Args[1] = (*uuid.UUID)(nil)
						} else {
							d.Args[0] = foreign.ID
						}
					}
					return ctx
				})
			default:
				f.store = f.fault(t, query, 1)
			}
			err := f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, account)
			if err == nil || want != nil && !errors.Is(err, want) || want == nil && !strings.Contains(err.Error(), "defect write fault") {
				t.Fatalf("replay err=%v want %v", err, want)
			}
			if before != f.index(t) || !reflect.DeepEqual(chain, f.chain(t)) || other != control.index(t) {
				t.Fatal("failed replay committed changes")
			}
		})
	}
	t.Run("concurrent-append", func(t *testing.T) {
		f := freshDefect(t, pool)
		p := f.params(t)
		f.phantom(t)
		hold := make(chan struct{})
		rebuild, at := f.observe(t, "DeletePlanDefectsForRun", hold)
		writer, started := f.observe(t, "LockRunForUpdate", nil)
		done := make(chan error, 1)
		go func() { done <- rebuild.RebuildPlanDefectsForRun(ctx, f.reporter.ID, "") }()
		defectWait(t, at)
		result := f.start(t, writer, p)
		defectBlocked(t, pool, defectWait(t, started))
		close(hold)
		defectOK(t, defectWait(t, done))
		out := defectWait(t, result)
		defectOK(t, out.err)
		f.counts(t, 1, 1)
		if out.receipt == nil || !strings.Contains(f.index(t), out.receipt.StageAttempt) {
			t.Fatal("concurrent source lost")
		}
	})
	for _, name := range strings.Fields(`sequence actor nil-actor subject nil-subject nil-stage run stage artifact attempt base envelope report hash hash-error
		negative-step no-target assumption remedy evidence kind command status output command-path command-start command-end command-lines
		command-empty-path command-zero-start command-zero-end path-empty-command
		missing-command missing-path missing-start missing-end path start end lines path-command path-status path-output`) {
		t.Run("source-mismatch/"+name, func(t *testing.T) {
			f := freshDefect(t, pool)
			f.accept(t, f.params(t))
			before := f.damageIndex(t)
			f.malformedSource(t, name)
			if err := f.store.RebuildPlanDefectsForRun(t.Context(), f.reporter.ID, ""); err != run.ErrPlanDefectInvalidSource {
				t.Fatalf("invalid source replay err=%v", err)
			}
			if before != f.index(t) {
				t.Fatal("replay did not restore old projection")
			}
		})
	}
}

// Insert an independently hashed source, so the hash check cannot mask a
// missing semantic check. No update or relaxation of append-only triggers.
func (f *defectDB) malformedSource(t *testing.T, name string) {
	all := f.chain(t)
	e := *all[len(all)-1]
	e.PrevHash = new(e.EntryHash)
	obj := proofFields(&e)
	report := obj["report"].(map[string]any)
	items := report["evidence"].([]any)
	cmd, path := items[0].(map[string]any), items[1].(map[string]any)
	switch name {
	case "actor":
		e.ActorKind = new(audit.ActorUser)
	case "nil-actor":
		e.ActorKind = nil
	case "subject":
		e.ActorSubject = new("mcp:run:" + uuid.NewString())
	case "nil-subject":
		e.ActorSubject = nil
	case "nil-stage":
		e.StageID = nil
	case "run":
		obj["run_id"] = uuid.New()
	case "stage":
		obj["stage_id"] = uuid.New()
	case "artifact":
		obj["plan_artifact_id"] = uuid.Nil
	case "attempt":
		obj["stage_attempt"] = "  "
	case "base":
		obj["base_sha"] = "invalid"
	case "envelope":
		obj["unrecognized_member_sorted_after_metadata"] = true
	case "report":
		delete(obj, "report")
	case "negative-step":
		report["step"] = -1
	case "no-target":
		delete(report, "step")
		delete(report, "criterion_id")
	case "assumption":
		report["assumption"] = " "
	case "remedy":
		report["remedy"] = "other"
	case "evidence":
		report["evidence"] = []any{}
	case "kind":
		cmd["kind"] = "other"
	case "command":
		cmd["command"] = " "
	case "status":
		delete(cmd, "exit_status")
	case "output":
		delete(cmd, "output_excerpt")
	case "missing-command":
		delete(cmd, "command")
	case "missing-path":
		delete(path, "path")
	case "missing-start":
		delete(path, "start_line")
	case "missing-end":
		delete(path, "end_line")
	case "command-empty-path":
		cmd["path"] = ""
	case "command-zero-start":
		cmd["start_line"] = 0
	case "command-zero-end":
		cmd["end_line"] = 0
	case "path-empty-command":
		path["command"] = ""
	case "command-path":
		cmd["path"] = "path"
	case "command-start":
		cmd["start_line"] = 1
	case "command-end":
		cmd["end_line"] = 1
	case "command-lines":
		cmd["lines"] = ""
	case "path":
		path["path"] = ""
	case "start":
		path["start_line"] = 0
	case "end":
		path["start_line"] = 3
	case "lines":
		delete(path, "lines")
	case "path-command":
		path["command"] = "test"
	case "path-status":
		path["exit_status"] = 0
	case "path-output":
		path["output_excerpt"] = ""
	}
	e.Payload = proofJSON(obj)
	hash := defectHash(t, &e)
	if name == "hash-error" {
		// Postgres accepts a wider year range than the audit hash codec.
		// Match its empty result on error so the digest comparison cannot mask failure.
		e.Timestamp = time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
		hash = ""
	}
	if name == "hash" {
		hash = strings.Repeat("0", 64)
	}
	if name == "sequence" {
		defectSQL(t, f.pool, `INSERT INTO audit_entries(id,sequence,run_id,stage_id,ts,category,actor_kind,actor_subject,payload,prev_hash,entry_hash)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, uuid.New(), e.Sequence, e.RunID, e.StageID, e.Timestamp, e.Category, e.ActorKind, e.ActorSubject, e.Payload, e.PrevHash, hash)
		return
	}
	_, err := audit.NewPostgresRepository(f.pool).Append(t.Context(), audit.AppendParams{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
		Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: e.PrevHash, EntryHash: hash})
	defectOK(t, err)
	if name != "hash" && name != "hash-error" {
		f.chain(t)
	}
}

// Feed the shared projector envelopes the replay selector normally excludes.
// Change only the selected coordinate and recompute the actual insert hash.
func TestPlanDefectProjectionEnvelope(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range strings.Fields("category nil-run other-run zero-stage") {
		t.Run(name, func(t *testing.T) {
			f := freshDefect(t, pool)
			p := f.params(t)
			other := makeRun(t, f.repo)
			if name == "zero-stage" {
				defectSQL(t, pool, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref)
					VALUES($1,$2,1,'implement','agent','test')`, uuid.Nil, other.ID)
			}
			changed := false
			f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
				if defectQuery(d) != "AppendAuditEntry" {
					return ctx
				}
				changed = true
				args := d.Args
				switch name {
				case "category":
					args[4] = "other"
				case "nil-run":
					args[1] = (*uuid.UUID)(nil)
				case "other-run":
					args[1] = &other.ID
				case "zero-stage":
					args[2] = new(uuid.Nil)
					e := &audit.Entry{Payload: args[7].([]byte)}
					proofSet(e, "stage_id", uuid.Nil)
					args[7] = []byte(e.Payload)
				}
				args[9] = defectHash(t, &audit.Entry{RunID: args[1].(*uuid.UUID), StageID: args[2].(*uuid.UUID), Timestamp: args[3].(pgtype.Timestamptz).Time,
					Category: args[4].(string), ActorKind: (*audit.ActorKind)(args[5].(*string)), ActorSubject: args[6].(*string), Payload: args[7].([]byte), PrevHash: args[8].(*string)})
				return ctx
			})
			f.refuse(t, p, run.ErrPlanDefectInvalidSource)
			if !changed {
				t.Fatal("source not changed")
			}
		})
	}
}

func TestPlanDefectFrozenPayload(t *testing.T) {
	f := freshDefect(t, pgtest.NewPool(t))
	p := f.params(t)
	shared := p.Report.Evidence
	f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
		if defectQuery(d) == "LockPlanDefectStages" {
			*shared[0].Command = "later"
			*shared[1].Lines = "later"
		}
		return ctx
	})
	r, err := f.store.AppendPlanDefect(t.Context(), p)
	defectOK(t, err)
	all := f.chain(t)
	var payload struct{ Report run.PlanDefectReport }
	defectOK(t, json.Unmarshal(all[len(all)-1].Payload, &payload))
	if r == nil || *shared[0].Command != "later" || !reflect.DeepEqual(payload.Report, defectReport()) {
		t.Fatal("report was not frozen before waiting")
	}
}

// A discarded human can only leave the possible set with a complete,
// corroborated decision. Every case retains both fresh eligible votes.
func defectDelegatedVotes(t *testing.T, pool *pgxpool.Pool) {
	for _, name := range strings.Fields(`channel-only rule-only class-only missing-audit missing-snapshot wrong-rule wrong-actor wrong-subject wrong-channel wrong-class
		negative-count missing-count missing-reached reached permission member result listed inflated ambiguous conflicting stage surface agent-class agent-no-rule
		agent-vote human-author legacy-prior-reject prior-reject-snapshot prior-reject-rule below-floor prior-no-required`) {
		t.Run("delegation/"+name, func(t *testing.T) {
			h := newProofHistory("permission")
			allow := false
			var e *audit.Entry
			if strings.HasPrefix(name, "agent-") {
				e = h.vote("operator-agent/seat", 0)
			} else {
				h.prior("github:delegate", false)
				e = h.Entries[1]
			}
			if strings.Contains(name, "reject") {
				h.Approvals[0].Decision = approval.DecisionReject
				proofSet(e, "decision", "reject")
				proofSet(e, "channel", "api")
				proofSet(e, "delegated", "omit")
				if name != "prior-reject-snapshot" {
					proofSet(e, "predicate_snapshot", "omit")
				}
			}
			switch name {
			case "channel-only":
				proofSet(e, "delegated", "omit")
			case "rule-only", "class-only", "agent-vote":
				proofSet(e, "channel", "api")
				proofSet(e, "p.channel", "api")
				if name == "class-only" {
					proofSet(e, "delegated", "omit")
					proofSet(e, "p.submitter_class", "agent")
				}
			case "missing-audit":
				h.Entries = slices.Delete(h.Entries, 1, 2)
			case "wrong-actor":
				e.ActorKind = new(audit.ActorAgent)
			case "wrong-subject":
				e.ActorSubject = new("github:a")
			case "agent-no-rule", "legacy-prior-reject":
				allow = true
			case "human-author":
				proofSet(e, "p.submitter_class", "author")
				allow = true
			case "stage":
				e.StageID = new(uuid.New())
			case "inflated":
				proofSet(h.Entries[5], "p.count_eligible", 3)
			case "ambiguous", "conflicting":
				dup := *e
				if name == "conflicting" {
					proofSet(&dup, "decision", "reject")
				}
				h.Entries = slices.Insert(h.Entries, 2, &dup)
			case "prior-reject-snapshot": // Already carries an incompatible snapshot.
			default:
				change := map[string]struct {
					field string
					value any
				}{
					"missing-snapshot": {"predicate_snapshot", "omit"}, "wrong-rule": {"delegated", "solo_low"},
					"wrong-channel": {"p.channel", "api"}, "wrong-class": {"p.submitter_class", "agent"},
					"negative-count": {"p.count_eligible", -1}, "missing-count": {"p.count_eligible", "omit"},
					"missing-reached": {"p.quorum_reached", "omit"}, "reached": {"p.quorum_reached", true},
					"permission": {"p.resolved_permission", "admin"}, "member": {"p.member_resolved", true},
					"result": {"p.predicate_result", "refused"}, "listed": {"p.members_listed", false},
					"surface": {"surface", "ui"}, "prior-reject-rule": {"delegated", "clean_dual_approval"},
					"below-floor": {"p.count_required", 1}, "prior-no-required": {"p.count_required", "omit"},
					"agent-class": {"p.submitter_class", "eligible"},
				}[name]
				proofSet(e, change.field, change.value)
			}
			f := persistDefect(t, pool, h)
			if allow {
				f.accept(t, f.params(t))
				return
			}
			f.denyHistory(t)
		})
	}
}

func defectGateCases(t *testing.T, pool *pgxpool.Pool) {
	for _, name := range strings.Fields(`floor zero-floor raised unproved baseline-permission baseline-group downgrade count-group count-permission count-absent`) {
		t.Run("gate/"+name, func(t *testing.T) {
			h := newProofHistory("two")
			g := &h.gate
			switch name {
			case "floor":
				g.Escalated = true
				g.Approvals.Count = new(3)
			case "zero-floor":
				g.Escalated = true
				g.Approvals.Count = new(0)
			case "raised":
				g.Approvals.Count = new(1)
			case "unproved":
				g.EffectiveCount = 0
			case "baseline-permission", "downgrade", "count-permission":
				g.MinPermission = "write"
				g.Approvals.MinPermission = "read"
				g.Escalated = name != "baseline-permission"
				g.CountOnly = name == "count-permission"
				if name == "downgrade" {
					g.Approvals.MinPermission = "admin"
				}
			case "baseline-group":
				g.EscalatedMemberOf = []string{"org/review"}
			case "count-group", "count-absent":
				g.Escalated = true
				g.CountOnly = name == "count-group"
				g.Approvals.MemberOf = "org/review"
			}
			h.Approvals = nil
			h.Entries = h.Entries[:1]
			h.vote("github:a", 1)
			h.vote("github:b", 2)
			persistDefect(t, pool, h).denyHistory(t)
		})
	}
	for _, name := range strings.Fields(`members-ok unlisted permitted-author unknown-class interactive channel actor no-witness multiple-witness uncertain malformed-self
		members listed-untrue missing-result other-principal permission-none permission-invalid lower-bound all-eligible early-witness`) {
		t.Run("corroboration/"+name, func(t *testing.T) {
			h := newProofHistory("two")
			a, b := h.Entries[1], h.Entries[2]
			allow := false
			switch name {
			case "members-ok", "unlisted":
				h = newProofHistory("members")
				allow = name == "members-ok"
				if !allow {
					h.gate.Approvals.Members = []string{"x", "b"}
					for _, e := range h.Entries[1:] {
						proofSet(e, "p.members", h.gate.Approvals.Members)
					}
				}
			case "permitted-author", "unknown-class":
				h.gate.Approvals.Not = nil
				allow = name == "permitted-author"
				proofSet(a, "p.submitter_class", map[bool]string{true: "author", false: "other"}[allow])
			case "interactive", "channel":
				allow = name == "interactive"
				proofSet(a, "channel", name)
				proofSet(a, "p.channel", name)
			case "actor":
				h.policy.Classify = func(string) audit.ActorKind { return audit.ActorSystem }
				a.ActorKind, b.ActorKind = new(audit.ActorSystem), new(audit.ActorSystem)
			case "no-witness":
				proofSet(b, "p.count_eligible", 1)
				proofSet(b, "p.quorum_reached", false)
			case "multiple-witness":
				proofSet(a, "p.count_eligible", 2)
				proofSet(a, "p.quorum_reached", true)
				allow = true
			case "uncertain":
				h = newProofHistory("count-group")
				h.gate.CountOnly = false
				h.prior("github:x", false)
			case "malformed-self":
				who := map[string]string{"subject": "github:a", "provider": "gitlab"}
				proofSet(a, "identity", who)
				proofSet(a, "p.identity", who)
			case "members", "listed-untrue", "missing-result", "other-principal":
				h = newProofHistory("members")
				e := h.vote("operator-agent/delegated", 2)
				proofSet(e, "p.members", h.gate.Approvals.Members)
				proofSet(e, "p.members_listed", name != "listed-untrue")
				proofSet(e, "p.members_principal", "github:a")
				if name != "missing-result" {
					proofSet(e, "p.predicate_result", "satisfied")
				}
				if name == "other-principal" {
					proofSet(e, "p.members_principal", "github:z")
				}
				allow = name == "members"
			case "permission-none", "permission-invalid":
				h = newProofHistory("permission")
				h.gate.MinPermission = "none"
				for _, e := range h.Entries[1:] {
					proofSet(e, "p.min_permission", "none")
				}
				allow = name == "permission-none"
				if !allow {
					proofSet(h.Entries[1], "p.resolved_permission", "invalid")
				}
			case "lower-bound", "all-eligible", "early-witness":
				h = newProofHistory("group")
				h.prior("github:x", false)
				proofSet(h.Entries[4], "p.count_eligible", 2)
				proofSet(h.Entries[4], "p.quorum_reached", true)
				allow = name != "lower-bound"
				if name == "early-witness" {
					proofSet(h.Entries[4], "p.count_eligible", 3)
				}
				if name == "all-eligible" {
					proofSet(h.Entries[5], "p.count_eligible", 3)
				}
			}
			f := persistDefect(t, pool, h)
			if allow {
				f.accept(t, f.params(t))
				return
			}
			f.denyHistory(t)
		})
	}
}

// Let preflight see an otherwise sufficient history. The stored snapshot
// either lacks the pinned artifact or cannot establish both fresh votes.
// Refusal must happen before the locked target fold, not just at SamePins.
func defectBadHistory(t *testing.T, pool *pgxpool.Pool, name string) {
	h := newProofHistory("group")
	switch name {
	case "mixed", "delegated-mixed":
		h.Approvals = h.Approvals[1:]
		h.Entries = slices.Delete(h.Entries, 1, 2)
		if name == "delegated-mixed" {
			h.vote("github:delegate", 0)
		}
		h.prior("github:a", false)
	case "discarded", "unknown":
		h.prior("github:x", true)
		if name == "unknown" {
			h.Entries = slices.Delete(h.Entries, 1, 2)
		}
	}
	f := persistDefect(t, pool, h)
	s := f.snapshot(t)
	if name != "artifact-pin" {
		f.denyHistory(t)
	}
	switch name {
	case "mixed", "delegated-mixed":
		// Place the first approval after the final upload. The original
		// DB row still precedes the gate's final dispatch.
		s.Approvals[0].SubmittedAt = s.Approvals[1].SubmittedAt
		prior := s.Entries[1]
		proofSet(prior, "p.count_eligible", 1)
		s.Entries = slices.Delete(s.Entries, 1, 2)
		prior.Sequence = s.Entries[len(s.Entries)-1].Sequence + 1
		s.Entries = append(s.Entries, prior)
	case "discarded", "unknown":
		proofSet(s.Entries[len(s.Entries)-1], "p.count_eligible", 3)
	case "artifact-pin":
		s.Artifacts[0].ID = uuid.New()
		proofSet(s.Entries[0], "artifact_id", s.Artifacts[0].ID)
		f.store = f.traced(t, func(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
			if defectQuery(d) == "ListArtifactsForStage" {
				t.Error("missing pinned artifact reached list")
			}
			return ctx
		})
	}
	calls := 0
	validate := f.policy.Validate
	f.policy.Validate = func(r *run.Run, p *plan.Plan, e []*audit.Entry, targets run.PlanDefectTargets) error {
		calls++
		return validate(r, p, e, targets)
	}
	proof, err := run.ProvePlanDefect(s, f.auth, f.targets, f.policy)
	defectOK(t, err)
	f.refuse(t, run.PlanDefectAppendParams{Proof: proof, Report: defectReport()}, run.ErrPlanDefectPlanUnavailable)
	if calls != 1 {
		t.Fatal("unprovable history reached locked target fold")
	}
}

func defectExpiryWait(t *testing.T, pool *pgxpool.Pool) {
	f := freshDefect(t, pool)
	p := f.params(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	defectOK(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SELECT id FROM artifacts WHERE id=$1 FOR UPDATE", f.artifact)
	defectOK(t, err)
	writer, at := f.observe(t, "LockPlanDefectArtifact", nil)
	expiry := time.Now().Add(min(timescale.D(500*time.Millisecond), time.Second))
	defectSQL(t, pool, "UPDATE mcp_tokens SET expires_at=$2 WHERE id=$1", f.auth.TokenID, expiry)
	done := f.start(t, writer, p)
	defectBlocked(t, pool, defectWait(t, at))
	time.Sleep(time.Until(expiry) + time.Millisecond)
	defectOK(t, tx.Commit(ctx))
	out := defectWait(t, done)
	if out.receipt != nil || out.err != run.ErrPlanDefectAuthentication {
		t.Fatalf("expired during lock wait, err=%v", out.err)
	}
	f.counts(t, 0, 0)
}

func defectAuditTransition(t *testing.T, pool *pgxpool.Pool) {
	f := freshDefect(t, pool)
	p := f.params(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	defectOK(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", f.reporter.ID)
	defectOK(t, err)
	writer, at := f.observe(t, "LockRunForUpdate", nil)
	done := f.start(t, writer, p)
	defectBlocked(t, pool, defectWait(t, at))
	// The stage NO KEY UPDATE lock must permit this writer's FK key share.
	_, err = audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{RunID: f.reporter.ID, StageID: &f.active.ID,
		Timestamp: time.Now(), Category: "stage_started", Payload: []byte("{}")})
	defectOK(t, err)
	transition := make(chan error, 1)
	go func() {
		_, err := f.repo.TransitionStage(ctx, f.active.ID, run.StageStateSucceeded, nil)
		transition <- err
	}()
	defectOK(t, tx.Commit(ctx))
	res := defectWait(t, done)
	defectOK(t, res.err)
	defectOK(t, defectWait(t, transition))
	f.counts(t, 1, 1)
	f.chain(t)
}
