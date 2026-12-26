package run_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

func TestSamePlanDefectStageIDs(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for _, name := range []string{"length", "first", "middle", "last", "reordered", "equal"} {
		t.Run(name, func(t *testing.T) {
			got := slices.Clone(ids)
			switch name {
			case "length":
				got = append(got, uuid.New())
			case "first":
				got[0] = uuid.New()
			case "middle":
				got[1] = uuid.New()
			case "last":
				got[2] = uuid.New()
			case "reordered":
				got[0], got[2] = got[2], got[0]
			}
			if run.SamePlanDefectStageIDs(ids, got) != (name == "equal") {
				t.Fatal("wrong ordered membership verdict")
			}
		})
	}
}

// These fixtures model the domain reads directly, including histories a
// uniqueness constraint prevents writing. No storage or HTTP setup required.
type proofHistory struct {
	run.PlanDefectSnapshot
	auth          run.PlanDefectAuthority
	refs          run.PlanDefectTargets
	policy        run.PlanDefectPolicy
	gate          run.PlanDefectGate
	owner         *run.Run
	stage, active *run.Stage
	final         *artifact.Artifact
	calls         int
	matched       []*audit.Entry
}

func proofJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func proofFields(e *audit.Entry) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal(e.Payload, &obj); err != nil {
		panic(err)
	}
	return obj
}

func proofSet(e *audit.Entry, key string, value any) {
	obj := proofFields(e)
	fields := obj
	if strings.HasPrefix(key, "p.") {
		fields = obj["predicate_snapshot"].(map[string]any)
		key = key[2:]
	}
	if value == "omit" {
		delete(fields, key)
	} else {
		fields[key] = value
	}
	e.Payload = proofJSON(obj)
}

func proofActor(subject string) audit.ActorKind {
	if strings.HasPrefix(subject, "operator-agent/") {
		return audit.ActorAgent
	}
	return audit.ActorUser
}

func proofGate(mode string) run.PlanDefectGate {
	g := run.PlanDefectGate{Forge: "github", EffectiveCount: 2, Approvals: &spec.Approvals{Count: new(2), Not: []string{"author"}}}
	switch mode {
	case "legacy":
		return run.PlanDefectGate{AllowComments: true}
	case "single":
		g.EffectiveCount, g.Approvals.Count = 1, new(1)
	case "baseline-group":
		g.Approvals.MemberOf = "org/review"
	case "members":
		g.Approvals.Members = []string{"a", "b"}
	case "group", "combined", "same-group", "count-group":
		g.Escalated = true
		g.EscalatedMemberOf = []string{"org/review"}
		if mode != "group" {
			g.Approvals.MemberOf = "org/review"
		}
		if mode == "combined" {
			g.MinPermission = "write"
			g.EscalatedMemberOf = append(g.EscalatedMemberOf, "org/infra")
		}
	case "permission", "same-permission", "count-permission":
		g.Escalated, g.MinPermission = true, "write"
		if mode != "permission" {
			g.Approvals.MinPermission = "write"
		}
	}
	if strings.HasPrefix(mode, "count-") {
		g.Escalated, g.CountOnly, g.Approvals.Count = true, true, new(1)
	}
	return g
}

func newProofHistory(mode string) *proofHistory {
	at := time.Unix(1900000000, 0).UTC()
	owner := &run.Run{ID: uuid.New(), Repo: "example/widget", State: run.StateRunning, WorkflowID: "widget", WorkflowSpec: []byte("cached spec"), IssueContext: &run.IssueContext{Labels: []string{"infra"}}}
	st := &run.Stage{ID: uuid.New(), RunID: owner.ID, Sequence: 1, Type: run.StageTypePlan, State: run.StageStateSucceeded, RequiresApproval: true,
		Gate: &run.Gate{Kind: run.GateKindApproval}, DispatchedAt: &at, EndedAt: new(at.Add(5 * time.Second))}
	impl := &run.Stage{ID: uuid.New(), RunID: owner.ID, Sequence: 3, Type: run.StageTypeImplement, State: run.StageStateRunning, DispatchedAt: new(at.Add(6 * time.Second))}
	h := &proofHistory{owner: owner, stage: st, active: impl, gate: proofGate(mode),
		refs: run.PlanDefectTargets{Step: 1, CriterionHash: sha256.Sum256([]byte("original"))},
		auth: run.PlanDefectAuthority{TokenID: uuid.New(), StageID: impl.ID, BaseSHA: strings.Repeat("b", 40), StageAttempt: run.StageAttemptToken(impl.DispatchedAt)}}
	h.Lineage = []run.PlanDefectRun{{Run: owner, Stages: []*run.Stage{st, impl}}}
	h.reportAs(owner)
	h.final = h.upload(at.Add(time.Second), "current")
	h.vote("github:a", 1)
	if h.gate.EffectiveCount == 2 {
		h.vote("github:b", 2)
	}
	h.policy = run.PlanDefectPolicy{
		Classify: proofActor,
		Gate: func(r *run.Run, p *plan.Plan) (run.PlanDefectGate, error) {
			if r != h.owner || p.Summary != "current" {
				return run.PlanDefectGate{}, errors.New("wrong policy source")
			}
			return h.gate, nil
		},
		Validate: func(r *run.Run, p *plan.Plan, events []*audit.Entry, refs run.PlanDefectTargets) error {
			h.calls++
			h.matched = events
			if r != h.owner || p.Summary != "current" || refs != h.refs {
				return errors.New("wrong target inputs")
			}
			return nil
		},
	}
	return h
}

func (h *proofHistory) reportAs(r *run.Run) {
	h.auth.RunID, h.active.RunID = r.ID, r.ID
	h.auth.Subject = "mcp:run:" + r.ID.String()
}

func (h *proofHistory) inherit(depth int, fanout bool) {
	h.owner.State = run.StateFailed
	h.Lineage[0].Stages = []*run.Stage{h.stage}
	for i := 1; i < depth; i++ {
		parent := h.Lineage[0].Run
		child := &run.Run{ID: uuid.New(), Repo: parent.Repo, ParentRunID: new(parent.ID), State: run.StateRunning}
		if i == 1 && fanout {
			child.SliceIndex, child.DecomposedFrom = new(1), new(parent.ID)
		}
		h.Lineage = slices.Insert(h.Lineage, 0, run.PlanDefectRun{Run: child})
	}
	h.Lineage[0].Stages = []*run.Stage{h.active}
	h.reportAs(h.Lineage[0].Run)
}

func (h *proofHistory) event(category string, kind audit.ActorKind, subject string, fields map[string]any) *audit.Entry {
	fields["stage_id"] = h.stage.ID
	e := &audit.Entry{ID: uuid.New(), RunID: new(h.owner.ID), StageID: new(h.stage.ID), Category: category,
		ActorKind: new(kind), Payload: proofJSON(fields), Sequence: int64(len(h.Entries)+1) * 10, EntryHash: uuid.NewString()}
	if subject != "" {
		e.ActorSubject = new(subject)
	}
	h.Entries = append(h.Entries, e)
	return e
}

func (h *proofHistory) upload(at time.Time, summary string) *artifact.Artifact {
	body := planfixture.Decomposed()
	body["summary"] = summary
	raw := proofJSON(body)
	row := &artifact.Artifact{ID: uuid.New(), StageID: h.stage.ID, Kind: artifact.KindPlan, SchemaVersion: new("standard_v1"),
		CreatedAt: at, Content: raw, ContentHash: fmt.Sprintf("%x", sha256.Sum256(append(slices.Clone(raw), '\n')))}
	h.Artifacts = append(h.Artifacts, row)
	h.event("plan_generated", audit.ActorSystem, "", map[string]any{"run_id": h.owner.ID, "artifact_id": row.ID, "schema_version": "standard_v1", "content_hash": row.ContentHash})
	return row
}

func (h *proofHistory) vote(subject string, count int) *audit.Entry {
	v := &approval.Approval{ID: uuid.New(), StageID: h.stage.ID, ApproverSubject: subject, Surface: approval.SurfaceAPI,
		Decision: approval.DecisionApprove, SubmittedAt: h.stage.DispatchedAt.Add(2*time.Second + time.Duration(len(h.Approvals))*time.Millisecond), Comment: new("reviewed")}
	h.Approvals = append(h.Approvals, v)
	who := map[string]any{"subject": subject, "provider": identity.ProviderOf(subject)}
	channel, class := "api", "eligible"
	agent := proofActor(subject) == audit.ActorAgent
	delegated := subject == "github:delegate" || subject == "operator-agent/delegated"
	if agent {
		class = "agent"
	}
	if delegated || agent {
		channel = "delegated"
	}
	d := map[string]any{"identity": who, "approver": subject, "surface": v.Surface, "decision": v.Decision, "channel": channel}
	if delegated {
		d["delegated"] = "clean_dual_approval"
	}
	g := h.gate
	if a := g.Approvals; a != nil {
		p := map[string]any{"identity": who, "submitter_class": class, "channel": channel,
			"count_required": g.EffectiveCount, "count_eligible": count, "quorum_reached": count >= g.EffectiveCount && !agent && !delegated}
		if g.Escalated {
			p["escalated"] = true
		}
		if len(g.EscalatedMemberOf) > 0 {
			p["escalated_member_of"] = g.EscalatedMemberOf
		}
		if g.MinPermission != "" {
			p["min_permission"] = g.MinPermission
		}
		if a.MemberOf != "" {
			p["member_of"] = a.MemberOf
		}
		if !agent && !delegated {
			if g.MinPermission != "" {
				p["resolved_permission"], p["predicate_result"] = "maintain", "satisfied"
			}
			if a.MemberOf != "" || len(g.EscalatedMemberOf) > 0 {
				p["member_resolved"], p["predicate_result"] = true, "satisfied"
			}
			if len(a.Members) > 0 {
				p["members"], p["members_principal"], p["members_listed"] = a.Members, subject, true
				p["members_credential"], p["predicate_result"] = "oauth", "satisfied"
			}
		}
		d["predicate_snapshot"] = p
	}
	return h.event("approval_submitted", proofActor(subject), subject, d)
}

func (h *proofHistory) resequence() {
	for i, e := range h.Entries {
		e.Sequence = int64(i+1) * 10
	}
}

// prepend a discarded generation, optionally with a scope retry that never
// reached its gate. Keep the discarded decision separate from current edits.
func (h *proofHistory) prior(subject string, retry bool) {
	current := h.PlanDefectSnapshot
	h.Artifacts, h.Approvals, h.Entries = nil, nil, nil
	h.upload(h.stage.DispatchedAt.Add(-5*time.Second), "old")
	if subject != "" {
		old := h.vote(subject, 0)
		h.Approvals[0].SubmittedAt = h.stage.DispatchedAt.Add(-4 * time.Second)
		proofSet(old, "amend_acceptance_criteria", []string{"discarded"})
	}
	h.event("plan_revised", audit.ActorUser, "github:editor", map[string]any{})
	if retry {
		h.upload(h.stage.DispatchedAt.Add(-time.Second), "retry")
	}
	h.Artifacts = append(h.Artifacts, current.Artifacts...)
	h.Approvals = append(h.Approvals, current.Approvals...)
	h.Entries = append(h.Entries, current.Entries...)
	h.resequence()
}

func (h *proofHistory) expect(t *testing.T, want error) *run.PlanDefectProof {
	t.Helper()
	h.calls = 0
	h.matched = nil
	got, err := run.ProvePlanDefect(h.PlanDefectSnapshot, h.auth, h.refs, h.policy)
	wantCalls := 0
	if want == nil {
		wantCalls = 1
	}
	if err != want || (got != nil) != (want == nil) || h.calls != wantCalls {
		t.Fatalf("proof=%t target calls=%d err=%v, want %v", got != nil, h.calls, err, want)
	}
	if got != nil && got.ArtifactID() != h.final.ID {
		t.Fatal("wrong generation selected")
	}
	return got
}

func TestPlanDefectApprovalProof(t *testing.T) {
	t.Run("boundary", proofBoundaries)
	t.Run("refuse", proofRefusals)
	t.Run("lineage", proofLineage)
	t.Run("revised-scope-retry", proofRevisions)
	t.Run("legacy", proofLegacy)
	t.Run("pins", proofPins)
	t.Run("provenance", proofProvenance)
}

func proofBoundaries(t *testing.T) {
	for _, name := range strings.Fields("empty zero-run zero-token wrong-subject nil-report wrong-reporter run-state base nil-stage missing-attempt invalid-attempt stamp stage-id type pending predecessor missing-policy missing-classifier missing-validator spec-unreadable unreadable-pin unapproved-step blank-stamp") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			want := run.ErrPlanDefectAttemptMismatch
			switch name {
			case "empty":
				h.Lineage = nil
				want = run.ErrPlanDefectPlanUnavailable
			case "zero-run":
				h.auth.RunID = uuid.Nil
				h.auth.Subject = "mcp:run:" + uuid.Nil.String()
				want = run.ErrPlanDefectAuthority
			case "zero-token":
				h.auth.TokenID = uuid.Nil
				want = run.ErrPlanDefectAuthority
			case "wrong-subject":
				h.auth.Subject = "mcp:run:" + uuid.NewString()
				want = run.ErrPlanDefectAuthority
			case "nil-report":
				h.Lineage[0].Run = nil
			case "wrong-reporter":
				h.auth.RunID = uuid.New()
				h.auth.Subject = "mcp:run:" + h.auth.RunID.String()
			case "run-state":
				h.owner.State = run.StateFailed
			case "base":
				h.auth.BaseSHA = strings.Repeat("A", 40)
			case "nil-stage":
				h.Lineage[0].Stages[0] = nil
			case "missing-attempt":
				h.active.DispatchedAt = nil
			case "invalid-attempt":
				zero := time.Time{}
				h.stage.DispatchedAt = new(zero.Add(-3 * time.Second))
				h.final.CreatedAt = zero.Add(-2 * time.Second)
				h.Approvals[0].SubmittedAt = zero.Add(-time.Second)
				h.active.DispatchedAt = &zero
				h.auth.StageAttempt = run.StageAttemptToken(&zero)
			case "stamp":
				h.auth.StageAttempt += " "
			case "stage-id":
				h.auth.StageID = uuid.New()
			case "type":
				h.active.Type = run.StageTypeReview
			case "pending":
				h.active.State = run.StageStatePending
			case "predecessor":
				first := *h.active
				first.Sequence, first.ID, first.State = 2, uuid.New(), run.StageStateDispatched
				h.Lineage[0].Stages = slices.Insert(h.Lineage[0].Stages, 1, &first)
			case "missing-policy":
				h.policy.Gate = nil
				want = run.ErrPlanDefectPlanUnavailable
			case "missing-classifier":
				h.policy.Classify = nil
				want = run.ErrPlanDefectPlanUnavailable
			case "missing-validator":
				h.policy.Validate = nil
				want = run.ErrPlanDefectPlanUnavailable
			case "spec-unreadable":
				h.policy.Gate = func(*run.Run, *plan.Plan) (run.PlanDefectGate, error) { return h.gate, errors.New("bad spec") }
				want = run.ErrPlanDefectPlanUnavailable
			case "unreadable-pin":
				h.owner.WorkflowID = "\xff"
				want = run.ErrPlanDefectPlanUnavailable
			case "unapproved-step":
				want = errors.New("invalid target")
				h.policy.Validate = func(*run.Run, *plan.Plan, []*audit.Entry, run.PlanDefectTargets) error { return want }
			case "blank-stamp":
				h.auth.StageAttempt = "\u2003"
				if h.auth.MatchesAttempt(h.auth.StageAttempt) {
					t.Fatal("blank attempt matched itself")
				}
				return
			}
			h.expect(t, want)
		})
	}
	for _, mode := range []string{"local", "retry", "child", "retry-fanout", "revised"} {
		for _, offset := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
			t.Run(mode+"/skew/"+offset.String(), func(t *testing.T) {
				h := newProofHistory("single")
				switch mode {
				case "retry":
					h.inherit(2, false)
				case "child":
					h.inherit(2, true)
				case "retry-fanout":
					h.inherit(3, true)
				case "revised":
					h.prior("github:x", false)
				}
				h.active.State = run.StageStateDispatched
				h.stage.EndedAt = new(h.active.DispatchedAt.Add(offset))
				h.Entries[0].Timestamp = h.active.DispatchedAt.Add(48 * time.Hour)
				h.expect(t, nil)
			})
		}
	}
}

func proofLineage(t *testing.T) {
	for _, name := range strings.Fields("eight depth cycle missing-parent parent-id zero-parent zero-id tenant-null tenant-other repo edge slice stray negative overflow no-decomposition local-trap invalid-intervening ambiguous stage-owner stage-order stage-nil fanout-owner owned") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			depth := 2
			switch name {
			case "eight":
				depth = 8
			case "depth":
				depth = 9
			case "ambiguous", "invalid-intervening":
				depth = 3
			}
			h.inherit(depth, true)
			child := h.Lineage[0].Run
			want := run.ErrPlanDefectPlanUnavailable
			switch name {
			case "eight":
				want = nil
			case "cycle":
				h.owner.ParentRunID = new(child.ID)
			case "missing-parent":
				h.Lineage[1].Run = nil
			case "parent-id":
				child.ParentRunID = new(uuid.New())
				child.DecomposedFrom = child.ParentRunID
			case "zero-parent":
				h.owner.ParentRunID = new(uuid.Nil)
			case "zero-id":
				child.ParentRunID = nil
				child.DecomposedFrom = nil
				child.SliceIndex = nil
				h.owner.ID, h.stage.RunID = uuid.Nil, uuid.Nil
				for _, e := range h.Entries {
					e.RunID = new(uuid.Nil)
				}
				proofSet(h.Entries[0], "run_id", uuid.Nil)
			case "tenant-null":
				child.AccountID = uuid.NewString()
			case "tenant-other", "owned":
				account := uuid.New()
				child.AccountID, h.owner.AccountID = account.String(), account.String()
				for _, e := range h.Entries {
					e.AccountID = new(account)
				}
				if name == "owned" {
					want = nil
				} else {
					child.AccountID = uuid.NewString()
				}
			case "repo":
				child.Repo = "other/repo"
			case "edge":
				child.DecomposedFrom = new(uuid.New())
			case "slice":
				child.SliceIndex = nil
			case "stray":
				child.DecomposedFrom = nil
			case "negative":
				child.SliceIndex = new(-1)
			case "overflow":
				child.SliceIndex = new(2)
			case "no-decomposition":
				m := planfixture.Valid()
				m["summary"] = "current"
				h.final.Content = proofJSON(m)
			case "local-trap", "invalid-intervening":
				i := depth - 2
				other := *h.stage
				other.ID, other.RunID = uuid.New(), h.Lineage[i].Run.ID
				if i > 0 {
					other.RequiresApproval = false
				}
				h.Lineage[i].Stages = slices.Insert(h.Lineage[i].Stages, 0, &other)
			case "ambiguous":
				child.DecomposedFrom, child.SliceIndex = child.ParentRunID, new(0)
			case "stage-owner":
				h.stage.RunID = child.ID
			case "stage-order":
				h.Lineage[1].Stages = append(h.Lineage[1].Stages, &run.Stage{ID: uuid.New(), RunID: h.owner.ID, Sequence: 1})
			case "stage-nil":
				h.Lineage[1].Stages = append(h.Lineage[1].Stages, nil)
			case "fanout-owner":
				h.owner.ParentRunID = new(uuid.New())
				h.owner.DecomposedFrom = h.owner.ParentRunID
				h.owner.SliceIndex = new(0)
			}
			h.expect(t, want)
		})
	}
}

func proofRefusals(t *testing.T) {
	for _, name := range strings.Fields(`gate-missing duplicate-gate gate-type ungated wrong-type gate-state gate-run dispatch-missing dispatch-zero ended-missing
		inverted late-gate zero-stage repeated-stage nil-artifact missing-artifact artifact-id artifact-stage artifact-kind artifact-schema nil-schema content before-dispatch dispatch-tie missing-creation creation-tie report-tie early-vote late-vote
		tied-candidates before-vote after-vote after-success no-generation duplicate-generation malformed-generation actor generation-run generation-stage generation-account generation-subject generation-envelope hash-prefix hash-case artifact-hash empty-hash
		no-vote pr-only reject conflict old-vote vote-stage missing-submission vote-id nil-vote blank-subject malformed-decision row-surface missing-decision event-only extra-vote duplicate-decision decision-run decision-stage decision-actor decision-actor-missing actor-kind decision-malformed surface comment
		nil-entry reversed duplicate-sequence unsorted late-revision stale-copy unrelated-review unknown-prior-creation unknown-prior-submission`) {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			g, impl, a, v, gen, d := h.stage, h.active, h.final, h.Approvals[0], h.Entries[0], h.Entries[1]
			want := run.ErrPlanDefectPlanUnavailable
			switch name {
			case "gate-missing":
				h.Lineage[0].Stages = []*run.Stage{impl}
			case "duplicate-gate":
				other := *g
				other.ID, other.Sequence = uuid.New(), 0
				h.Lineage[0].Stages = slices.Insert(h.Lineage[0].Stages, 0, &other)
			case "gate-type":
				g.Gate.Kind = run.GateKindCheck
			case "ungated":
				g.RequiresApproval = false
			case "wrong-type":
				g.Type = run.StageTypeReview
			case "gate-state":
				g.State = run.StageStateFailed
			case "gate-run":
				g.RunID = uuid.New()
			case "dispatch-missing":
				g.DispatchedAt = nil
			case "dispatch-zero":
				g.DispatchedAt = new(time.Time)
			case "ended-missing":
				g.EndedAt = nil
			case "inverted":
				g.Sequence = impl.Sequence
			case "late-gate":
				g.Sequence = 4
				h.Lineage[0].Stages = []*run.Stage{impl, g}
			case "zero-stage":
				impl.ID, h.auth.StageID = uuid.Nil, uuid.Nil
			case "repeated-stage":
				impl.ID, h.auth.StageID = g.ID, g.ID
			case "nil-artifact":
				h.Artifacts = append(h.Artifacts, nil)
			case "missing-artifact":
				h.Artifacts = nil
			case "artifact-id":
				a.ID = uuid.Nil
				proofSet(gen, "artifact_id", a.ID)
			case "artifact-stage":
				a.StageID = uuid.New()
			case "artifact-kind":
				a.Kind = artifact.KindPullRequest
			case "artifact-schema":
				a.SchemaVersion = new("other")
			case "nil-schema":
				a.SchemaVersion = nil
			case "content":
				a.Content = []byte("{}")
				h.policy.Gate = func(*run.Run, *plan.Plan) (run.PlanDefectGate, error) {
					t.Fatal("policy evaluated before plan validation")
					return h.gate, nil
				}
			case "before-dispatch":
				a.CreatedAt = g.DispatchedAt.Add(-time.Second)
			case "dispatch-tie":
				a.CreatedAt = *g.DispatchedAt
			case "missing-creation":
				a.CreatedAt = time.Time{}
			case "creation-tie":
				v.SubmittedAt = a.CreatedAt
			case "report-tie":
				v.SubmittedAt = *impl.DispatchedAt
			case "early-vote":
				v.SubmittedAt = a.CreatedAt.Add(-time.Nanosecond)
			case "late-vote":
				v.SubmittedAt = impl.DispatchedAt.Add(time.Second)
			case "tied-candidates", "before-vote", "after-vote", "after-success":
				at := map[string]time.Time{"tied-candidates": a.CreatedAt, "before-vote": v.SubmittedAt.Add(-time.Nanosecond), "after-vote": v.SubmittedAt.Add(time.Nanosecond), "after-success": impl.DispatchedAt.Add(time.Hour)}[name]
				h.upload(at, "another")
				h.Artifacts[0], h.Artifacts[1] = h.Artifacts[1], a
				h.Entries = []*audit.Entry{h.Entries[2], gen, d}
				h.resequence()
			case "no-generation":
				h.Entries = h.Entries[1:]
			case "duplicate-generation":
				dup := *gen
				h.Entries = []*audit.Entry{gen, &dup, d}
				h.resequence()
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
				a.ContentHash = map[string]string{"hash-prefix": "sha256:" + a.ContentHash, "hash-case": strings.ToUpper(a.ContentHash), "artifact-hash": "bad"}[name]
				proofSet(gen, "content_hash", a.ContentHash)
			case "empty-hash":
				gen.EntryHash = ""
			case "no-vote":
				h.Approvals = nil
				h.Entries = h.Entries[:1]
			case "pr-only":
				d.Category = "pull_request_reviewed"
			case "reject":
				v.Decision = approval.DecisionReject
				proofSet(d, "decision", "reject")
				proofSet(d, "predicate_snapshot", "omit")
			case "conflict", "extra-vote":
				other := *v
				other.ID, other.ApproverSubject = uuid.New(), "github:other"
				if name == "conflict" {
					other.Decision = approval.DecisionReject
				}
				h.Approvals = append(h.Approvals, &other)
			case "old-vote":
				v.SubmittedAt = g.DispatchedAt.Add(-time.Second)
			case "vote-stage":
				v.StageID = uuid.New()
			case "missing-submission":
				v.SubmittedAt = time.Time{}
			case "vote-id":
				v.ID = uuid.Nil
			case "nil-vote":
				h.Approvals = append(h.Approvals, nil)
			case "blank-subject":
				h.Approvals = nil
				h.Entries = h.Entries[:1]
				h.vote(" ", 1)
			case "malformed-decision":
				v.Decision = "other"
				proofSet(d, "decision", "other")
			case "row-surface":
				v.Surface = approval.SurfaceUI
			case "missing-decision":
				h.Entries = h.Entries[:1]
			case "event-only":
				h.Approvals = nil
			case "duplicate-decision":
				dup := *d
				dup.Sequence++
				h.Entries = append(h.Entries, &dup)
			case "decision-run":
				d.RunID = nil
			case "decision-stage":
				d.StageID = new(uuid.New())
			case "decision-actor":
				d.ActorSubject = new("github:x")
			case "decision-actor-missing":
				d.ActorSubject = nil
			case "actor-kind":
				d.ActorKind = new(audit.ActorAgent)
			case "decision-malformed":
				d.Payload = []byte("{")
			case "surface", "comment":
				v.Surface = approval.SurfaceUI
				if name == "comment" {
					v.Surface = approval.SurfaceGitHubComment
				}
				proofSet(d, "surface", v.Surface)
			case "nil-entry":
				h.Entries = append(h.Entries, nil)
			case "reversed":
				h.Entries = []*audit.Entry{d, gen}
				h.resequence()
			case "duplicate-sequence":
				d.Sequence = gen.Sequence
			case "unsorted":
				d.Sequence = gen.Sequence - 1
			case "late-revision", "stale-copy":
				h.event("plan_revised", audit.ActorUser, "github:x", map[string]any{})
				if name == "stale-copy" {
					g2, d2 := *gen, *d
					h.Entries = append(h.Entries, &g2, &d2)
					h.resequence()
				}
			case "unrelated-review":
				review := *d
				review.StageID = new(uuid.New())
				review.Sequence++
				proofSet(&review, "stage_id", review.StageID)
				proofSet(&review, "amend_acceptance_criteria", false)
				h.Entries = append(h.Entries, &review)
				want = nil
			case "unknown-prior-creation":
				h.prior("", true)
				h.Artifacts[1].CreatedAt = time.Time{}
			case "unknown-prior-submission":
				h.prior("github:x", false)
				h.Approvals[0].SubmittedAt = time.Time{}
				h.Entries = slices.Delete(h.Entries, 1, 2)
			}
			h.expect(t, want)
		})
	}
	proofFieldCases(t)
}

func proofFieldCases(t *testing.T) {
	for _, family := range []struct {
		name   string
		fields map[string]any
	}{
		{"generation", map[string]any{"run_id": uuid.New(), "stage_id": uuid.New(), "artifact_id": uuid.New(), "schema_version": "other", "content_hash": strings.Repeat("a", 64)}},
		{"decision", map[string]any{"stage_id": uuid.New(), "approver": "other", "surface": "cli", "decision": "reject", "identity": map[string]any{"subject": "github:a", "provider": "gitlab"}, "channel": "delegated", "predicate_snapshot": false}},
		{"snapshot", map[string]any{"identity": map[string]any{"subject": "github:b", "provider": "github"}, "count_required": 0, "count_eligible": 0, "quorum_reached": false, "submitter_class": "agent", "channel": "delegated", "members_listed": false, "member_resolved": false, "predicate_result": "refused"}},
	} {
		for key, bad := range family.fields {
			for _, change := range []string{"mismatch", "missing", "malformed", "null"} {
				if (change == "missing" || change == "null") && slices.Contains([]string{"predicate_result", "member_resolved", "members_listed"}, key) {
					continue
				}
				t.Run(family.name+"/"+key+"/"+change, func(t *testing.T) {
					h := newProofHistory("single")
					e := h.Entries[1]
					field := key
					switch family.name {
					case "generation":
						e = h.Entries[0]
					case "snapshot":
						field = "p." + key
					}
					value := map[string]any{"mismatch": bad, "missing": "omit", "malformed": []int{1}, "null": nil}[change]
					proofSet(e, field, value)
					h.expect(t, run.ErrPlanDefectPlanUnavailable)
				})
			}
		}
	}
}

func proofRevisions(t *testing.T) {
	for _, name := range strings.Fields("valid prior-epoch missing same-time later duplicated wrong-hash wrong-schema wrong-stage wrong-artifact old-kind old-unpaired old-duplicate late-generation missing-revision-base double-revision vote-before-upload vote-before-final vote-after-final old-vote-tie") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			h.prior("github:x", true)
			earlier, gen := h.Artifacts[1], h.Entries[3]
			current := h.Entries[5]
			want := run.ErrPlanDefectPlanUnavailable
			switch name {
			case "valid":
				want = nil
			case "prior-epoch":
				h.Entries = slices.Delete(h.Entries, 2, 3)
				want = nil
			case "missing":
				h.Artifacts = slices.Delete(h.Artifacts, 1, 2)
			case "same-time":
				earlier.CreatedAt = *h.stage.DispatchedAt
			case "later":
				earlier.CreatedAt = h.stage.DispatchedAt.Add(time.Millisecond)
			case "duplicated":
				copyRow := *earlier
				h.Artifacts = append(h.Artifacts, &copyRow)
			case "wrong-hash":
				proofSet(gen, "content_hash", h.final.ContentHash)
			case "wrong-schema":
				proofSet(gen, "schema_version", "invalid")
			case "wrong-stage":
				earlier.StageID = uuid.New()
			case "wrong-artifact":
				proofSet(gen, "artifact_id", uuid.New())
			case "old-kind":
				earlier.Kind = artifact.KindPullRequest
			case "old-unpaired":
				h.Entries = slices.Delete(h.Entries, 3, 4)
			case "old-duplicate":
				dup := *gen
				h.Entries = slices.Insert(h.Entries, 3, &dup)
				h.resequence()
			case "late-generation":
				h.Entries[3], h.Entries[4] = h.Entries[4], h.Entries[3]
				h.resequence()
			case "double-revision":
				dup := *h.Entries[2]
				h.Entries = slices.Insert(h.Entries, 3, &dup)
				h.resequence()
			case "missing-revision-base":
				h.Entries = h.Entries[2:]
				h.Artifacts = h.Artifacts[1:]
			case "vote-before-upload":
				h.Entries[0], h.Entries[1] = h.Entries[1], h.Entries[0]
				h.resequence()
			case "vote-before-final":
				h.Entries[4], h.Entries[5] = h.Entries[5], h.Entries[4]
				h.resequence()
			case "vote-after-final":
				old := h.Entries[1]
				h.Entries = slices.Insert(slices.Delete(h.Entries, 1, 2), 4, old)
				h.resequence()
			case "old-vote-tie":
				h.Approvals[0].SubmittedAt = h.Artifacts[0].CreatedAt
			}
			h.expect(t, want)
			if want == nil && !slices.Equal(h.matched, []*audit.Entry{current}) {
				t.Fatal("wrong revision reached amendment fold")
			}
		})
	}
}

func proofLegacy(t *testing.T) {
	for _, name := range strings.Fields("api old-api delegated-legacy slash reply reaction v2-comment unexpected-snapshot unsupported-surface channel actor delegated-comment wrong-rule malformed-spec legacy-escalation") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("legacy")
			h.stage.Gate = nil
			e := h.Entries[1]
			want := run.ErrPlanDefectPlanUnavailable
			surface := approval.SurfaceAPI
			switch name {
			case "api":
				want = nil
			case "old-api":
				proofSet(e, "identity", "omit")
				proofSet(e, "channel", "omit")
				want = nil
			case "delegated-legacy":
				proofSet(e, "delegated", "clean_dual_approval")
				proofSet(e, "channel", "delegated")
				want = nil
			case "slash", "reply", "reaction", "v2-comment", "actor", "delegated-comment":
				surface = approval.SurfaceGitHubComment
				if name == "reply" {
					surface = approval.SurfaceGitHubReplyComment
				}
				proofSet(e, "identity", "omit")
				proofSet(e, "channel", "omit")
				switch name {
				case "v2-comment":
					h.gate.AllowComments = false
				case "actor":
					e.ActorKind = new(audit.ActorAgent)
					h.policy.Classify = func(string) audit.ActorKind { return audit.ActorAgent }
				case "delegated-comment":
					proofSet(e, "delegated", "clean_dual_approval")
				default:
					want = nil
				}
			case "unexpected-snapshot":
				proofSet(e, "predicate_snapshot", map[string]any{})
			case "unsupported-surface":
				surface = approval.SurfaceCLI
			case "channel":
				proofSet(e, "channel", "wrong")
			case "wrong-rule":
				proofSet(e, "channel", "delegated")
				proofSet(e, "delegated", "infra_flake")
			case "malformed-spec":
				h.policy.Gate = func(*run.Run, *plan.Plan) (run.PlanDefectGate, error) { return h.gate, errors.New("unreadable spec") }
			case "legacy-escalation":
				h.gate.Escalated = true
			}
			h.Approvals[0].Surface = surface
			proofSet(e, "surface", surface)
			h.expect(t, want)
		})
	}
}

func proofPins(t *testing.T) {
	for _, name := range strings.Fields("same token target step parent slice repo tenant workflow workflow-id trigger trigger-ref labels forge installation policy spec gate gate-sequence dispatch stage-membership upload content earlier earlier-time revision decision sequence hash vote comment discarded-vote") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("single")
			h.prior("github:x", true)
			h.inherit(2, true)
			h.owner.ParentRunID = new(uuid.New())
			h.owner.InstallationRef = new("github:1")
			before := h.expect(t, nil)
			switch name {
			case "token":
				h.auth.TokenID = uuid.New()
			case "target":
				h.refs.CriterionHash[0]++
			case "step":
				h.refs.Step++
			case "repo":
				h.owner.Repo, h.Lineage[0].Run.Repo = "org/other", "org/other"
			case "tenant":
				account := uuid.New()
				h.owner.AccountID, h.Lineage[0].Run.AccountID = account.String(), account.String()
				for _, e := range h.Entries {
					e.AccountID = new(account)
				}
			case "trigger-ref":
				h.owner.TriggerRef = new("issue:5")
			case "gate-sequence":
				h.stage.Sequence++
			case "parent":
				*h.owner.ParentRunID = uuid.New()
			case "slice":
				*h.Lineage[0].Run.SliceIndex = 0
			case "workflow":
				h.owner.WorkflowSpec[0]++
			case "workflow-id":
				h.owner.WorkflowID = "other"
			case "trigger":
				h.owner.TriggerSource = run.TriggerCLI
			case "labels":
				h.owner.IssueContext.Labels[0] = "docs"
			case "forge":
				*h.owner.InstallationRef = "gitlab:1"
			case "installation":
				h.owner.InstallationID = new(int64(1))
			case "policy":
				h.gate.Forge = "gitlab"
			case "spec":
				h.gate.Approvals.Not[0] = "agent"
			case "gate":
				h.stage.Gate.Approvers = &run.GateApprovers{AnyOf: []string{"team"}}
			case "dispatch":
				*h.stage.DispatchedAt = h.stage.DispatchedAt.Add(time.Millisecond)
			case "stage-membership":
				h.Lineage[0].Stages = append(h.Lineage[0].Stages, &run.Stage{ID: uuid.New(), Sequence: 5, RunID: h.auth.RunID, Type: run.StageTypeReview})
			case "upload":
				h.final.ContentHash = strings.Repeat("1", 64)
				proofSet(h.Entries[4], "content_hash", h.final.ContentHash)
			case "content":
				h.final.Content = append(h.final.Content, ' ')
			case "earlier":
				h.Artifacts[1].Content = append(h.Artifacts[1].Content, ' ')
			case "earlier-time":
				h.Artifacts[1].CreatedAt = h.Artifacts[1].CreatedAt.Add(time.Millisecond)
			case "revision":
				proofSet(h.Entries[2], "conditions", "different")
			case "decision":
				proofSet(h.Entries[5], "comment", "different")
			case "sequence":
				h.Entries[5].Sequence++
			case "hash":
				h.Entries[5].EntryHash = "other"
			case "vote":
				h.Approvals[1].ID = uuid.New()
			case "comment":
				*h.Approvals[1].Comment = "changed"
			case "discarded-vote":
				*h.Approvals[0].Comment = "changed"
			}
			after := h.expect(t, nil)
			if before.SamePins(after) != (name == "same") {
				t.Fatal("immutable proof comparison lost a pin")
			}
		})
	}
}

func TestPlanDefectQuorumProof(t *testing.T) {
	for _, mode := range []string{"group", "permission", "combined", "same-group", "same-permission", "count-group", "count-permission", "count-only"} {
		t.Run(mode, func(t *testing.T) {
			for _, path := range []string{"local", "inherited", "revised-scope-retry"} {
				for _, name := range strings.Fields("two delegated agent reached-first discarded unknown all-counted prior-agent prior-delegated rejected impossible below one-fresh") {
					t.Run(path+"/"+name, func(t *testing.T) {
						h := newProofHistory(mode)
						a, b := h.Entries[1], h.Entries[2]
						want := error(nil)
						prior := ""
						switch name {
						case "delegated", "agent":
							subject := "github:delegate"
							if name == "agent" {
								subject = "operator-agent/delegated"
							}
							delegated := h.vote(subject, 0)
							h.Entries[1], h.Entries[2], h.Entries[3] = delegated, a, b
							h.Approvals[2].SubmittedAt = h.Approvals[0].SubmittedAt.Add(-time.Millisecond)
							h.resequence()
						case "reached-first":
							proofSet(a, "amend_acceptance_criteria", []any{map[string]any{"action": "restate", "id": "result", "statement": "after"}})
							proofSet(b, "amend_acceptance_criteria", []any{map[string]any{"action": "restate", "id": "result", "statement": "before"}})
							h.Entries[1], h.Entries[2] = b, a
							h.resequence()
						case "discarded", "unknown", "all-counted", "one-fresh":
							prior = "github:x"
							if name == "all-counted" {
								proofSet(b, "p.count_eligible", 3)
							} else if !h.gate.CountOnly {
								want = run.ErrPlanDefectPlanUnavailable
							}
							if name == "one-fresh" {
								h.Entries = slices.Delete(h.Entries, 1, 2)
								h.Approvals = h.Approvals[1:]
								want = run.ErrPlanDefectPlanUnavailable
							}
						case "prior-agent":
							prior = "operator-agent/seat"
						case "prior-delegated":
							prior = "github:delegate"
						case "rejected":
							prior = "github:x"
							proofSet(b, "p.count_eligible", 3)
							want = run.ErrPlanDefectPlanUnavailable
						case "impossible":
							proofSet(b, "p.count_eligible", 3)
							want = run.ErrPlanDefectPlanUnavailable
						case "below":
							proofSet(b, "p.count_eligible", 1)
							want = run.ErrPlanDefectPlanUnavailable
						}
						if path == "inherited" {
							h.inherit(3, true)
						}
						if path == "revised-scope-retry" || prior != "" {
							h.prior(prior, path == "revised-scope-retry")
						}
						switch name {
						case "unknown", "prior-agent", "rejected":
							h.Entries = slices.Delete(h.Entries, 1, 2)
							if name == "rejected" {
								h.Approvals[0].Decision = approval.DecisionReject
							}
						}
						h.expect(t, want)
						if want == nil {
							var expected []*audit.Entry
							for _, e := range h.Entries {
								if e.Category == "approval_submitted" && *e.ActorSubject != prior {
									expected = append(expected, e)
								}
							}
							if !slices.Equal(expected, h.matched) {
								t.Fatal("lost current decisions or changed amendment order")
							}
						}
					})
				}
			}
		})
	}
	t.Run("duplicate-subject", func(t *testing.T) {
		h := newProofHistory("group")
		duplicate := *h.Approvals[0]
		duplicate.ID = uuid.New()
		h.Approvals = append(h.Approvals, &duplicate)
		h.expect(t, run.ErrPlanDefectPlanUnavailable)
	})
	t.Run("delegation", proofDelegation)
	t.Run("predicate", proofPredicates)
	t.Run("gate", proofRequirements)
	t.Run("corroboration", proofCorroboration)
}

func proofDelegation(t *testing.T) {
	for _, name := range strings.Fields("one-human channel-only rule-only class-only missing-audit missing-snapshot wrong-rule wrong-actor wrong-subject wrong-channel wrong-class negative-count missing-count missing-reached reached permission member result listed inflated ambiguous conflicting stage surface agent-class agent-no-rule agent-vote human-author legacy-prior-reject prior-reject-snapshot prior-reject-rule prior-bad-surface prior-bad-decision") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("permission")
			want := run.ErrPlanDefectPlanUnavailable
			if strings.HasPrefix(name, "agent-") {
				e := h.vote("operator-agent/seat", 0)
				switch name {
				case "agent-no-rule":
					want = nil
				case "agent-class":
					proofSet(e, "p.submitter_class", "eligible")
				case "agent-vote":
					proofSet(e, "channel", "api")
					proofSet(e, "p.channel", "api")
				}
				h.expect(t, want)
				return
			}
			if name == "one-human" {
				h.Entries = slices.Delete(h.Entries, 1, 2)
				h.Approvals = h.Approvals[1:]
				h.vote("github:delegate", 0)
				h.expect(t, want)
				return
			}
			h.prior("github:delegate", false)
			e := h.Entries[1]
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
			case "rule-only":
				proofSet(e, "channel", "api")
				proofSet(e, "p.channel", "api")
			case "class-only":
				proofSet(e, "delegated", "omit")
				proofSet(e, "channel", "api")
				proofSet(e, "p.channel", "api")
				proofSet(e, "p.submitter_class", "agent")
			case "missing-audit":
				h.Entries = slices.Delete(h.Entries, 1, 2)
			case "missing-snapshot":
				proofSet(e, "predicate_snapshot", "omit")
			case "wrong-rule":
				proofSet(e, "delegated", "solo_low")
			case "wrong-actor":
				e.ActorKind = new(audit.ActorAgent)
			case "wrong-subject":
				e.ActorSubject = new("other")
			case "wrong-channel":
				proofSet(e, "p.channel", "api")
			case "wrong-class":
				proofSet(e, "p.submitter_class", "agent")
			case "negative-count":
				proofSet(e, "p.count_eligible", -1)
			case "missing-count":
				proofSet(e, "p.count_required", "omit")
			case "missing-reached":
				proofSet(e, "p.quorum_reached", "omit")
			case "reached":
				proofSet(e, "p.quorum_reached", true)
			case "permission":
				proofSet(e, "p.resolved_permission", "admin")
			case "member":
				proofSet(e, "p.member_resolved", true)
			case "result":
				proofSet(e, "p.predicate_result", "refused")
			case "listed":
				proofSet(e, "p.members_listed", false)
			case "inflated":
				proofSet(h.Entries[5], "p.count_eligible", 3)
			case "ambiguous", "conflicting":
				other := *e
				if name == "conflicting" {
					proofSet(&other, "decision", "reject")
				}
				h.Entries = slices.Insert(h.Entries, 2, &other)
				h.resequence()
			case "stage":
				e.StageID = new(uuid.New())
			case "surface":
				proofSet(e, "surface", "ui")
			case "human-author":
				proofSet(e, "p.submitter_class", "author")
				want = nil
			case "legacy-prior-reject":
				want = nil
			case "prior-reject-rule":
				proofSet(e, "delegated", "clean_dual_approval")
			case "prior-bad-surface":
				h.Approvals[0].Surface = "other"
				h.Entries = slices.Delete(h.Entries, 1, 2)
				proofSet(h.Entries[4], "p.count_eligible", 3)
			case "prior-bad-decision":
				h.Approvals[0].Decision = "other"
				h.Entries = slices.Delete(h.Entries, 1, 2)
			}
			h.expect(t, want)
		})
	}
}

func proofPredicates(t *testing.T) {
	for _, tc := range []struct {
		name, mode, key string
		value           any
	}{
		{"min_permission", "combined", "min_permission", "read"},
		{"member_of", "combined", "member_of", "org/other"},
		{"escalated_member_of", "combined", "escalated_member_of", []string{"org/review"}},
		{"escalated", "combined", "escalated", false},
		{"listed", "members", "members_listed", false},
		{"missing-listed", "members", "members_listed", "omit"},
		{"principal", "members", "members_principal", "github:b"},
		{"credential", "members", "members_credential", "static"},
		{"members", "members", "members", []string{"a"}},
		{"member", "group", "member_resolved", false},
		{"no-member", "group", "member_resolved", "omit"},
		{"baseline-no-member", "baseline-group", "member_resolved", "omit"},
		{"group-result", "group", "predicate_result", "omit"},
		{"members-result", "members", "predicate_result", "omit"},
		{"permission", "permission", "resolved_permission", "read"},
		{"no-permission", "permission", "resolved_permission", "omit"},
		{"failed-resolution", "combined", "predicate_result", "rejected"},
		{"missing-result", "permission", "predicate_result", "omit"},
		{"author", "combined", "submitter_class", "author"},
		{"lowered", "group", "count_required", 1},
		{"threshold", "group", "count_required", 3},
		{"false-reached", "group", "quorum_reached", true},
		{"zero-eligible", "group", "count_eligible", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProofHistory(tc.mode)
			proofSet(h.Entries[1], "p."+tc.key, tc.value)
			h.expect(t, run.ErrPlanDefectPlanUnavailable)
		})
	}
	for _, name := range strings.Fields("members-ok unlisted permitted-author unknown-class interactive channel actor no-witness reached-false multiple-witness uncertain duplicate-event conflict raw-duplicate malformed-self") {
		t.Run(name, func(t *testing.T) {
			mode := "two"
			if name == "members-ok" || name == "unlisted" {
				mode = "members"
			}
			if name == "uncertain" {
				mode = "count-group"
			}
			h := newProofHistory(mode)
			a, b := h.Entries[1], h.Entries[2]
			want := run.ErrPlanDefectPlanUnavailable
			switch name {
			case "members-ok":
				want = nil
			case "unlisted":
				h.gate.Approvals.Members = []string{"x", "b"}
				for _, e := range []*audit.Entry{a, b} {
					proofSet(e, "p.members", h.gate.Approvals.Members)
				}
			case "unknown-class":
				h.gate.Approvals.Not = nil
				proofSet(a, "p.submitter_class", "other")
			case "permitted-author":
				h.gate.Approvals.Not = nil
				proofSet(a, "p.submitter_class", "author")
				want = nil
			case "interactive":
				proofSet(a, "channel", "interactive")
				proofSet(a, "p.channel", "interactive")
				want = nil
			case "channel":
				proofSet(a, "channel", "other")
				proofSet(a, "p.channel", "other")
			case "actor":
				h.policy.Classify = func(string) audit.ActorKind { return audit.ActorSystem }
				a.ActorKind, b.ActorKind = new(audit.ActorSystem), new(audit.ActorSystem)
			case "no-witness":
				proofSet(b, "p.count_eligible", 1)
				proofSet(b, "p.quorum_reached", false)
			case "reached-false":
				proofSet(b, "p.quorum_reached", false)
			case "multiple-witness":
				proofSet(a, "p.count_eligible", 2)
				proofSet(a, "p.quorum_reached", true)
				want = nil
			case "uncertain":
				h.gate.CountOnly = false
				h.prior("github:x", false)
			case "duplicate-event", "conflict":
				dup := *a
				dup.Sequence = b.Sequence + 1
				if name == "conflict" {
					proofSet(&dup, "decision", "reject")
				}
				h.Entries = append(h.Entries, &dup)
			case "raw-duplicate":
				a.Payload = append([]byte(`{"approver":"wrong",`), a.Payload[1:]...)
			case "malformed-self":
				proofSet(a, "identity", map[string]any{"subject": "github:a", "provider": "gitlab"})
				proofSet(a, "p.identity", proofFields(a)["identity"])
			}
			h.expect(t, want)
		})
	}
}

func proofRequirements(t *testing.T) {
	for _, name := range strings.Fields("floor zero-floor raised unproved baseline-permission baseline-group downgrade count-group count-permission count-absent") {
		t.Run(name, func(t *testing.T) {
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
			case "baseline-permission", "count-permission", "downgrade":
				g.Approvals.MinPermission = "read"
				g.MinPermission = "write"
				if name != "baseline-permission" {
					g.Escalated = true
					g.CountOnly = name == "count-permission"
				}
				if name == "downgrade" {
					g.Approvals.MinPermission = "admin"
				}
			case "baseline-group":
				g.EscalatedMemberOf = []string{"group"}
			case "count-group", "count-absent":
				g.Escalated = true
				g.CountOnly = name == "count-group"
				g.Approvals.MemberOf = "org/review"
			}
			h.Approvals = nil
			h.Entries = h.Entries[:1]
			h.vote("github:a", 1)
			h.vote("github:b", 2)
			h.expect(t, run.ErrPlanDefectPlanUnavailable)
		})
	}
}

func proofProvenance(t *testing.T) {
	for _, name := range strings.Fields("intervening-only forged-system missing-source after-final legacy-reject comment-channel delegated-no-channel mismatched-kind foreign-parent no-parent invalid-comment delayed-peer empty-parent partial-identity partial-decision partial-snapshot") {
		t.Run(name, func(t *testing.T) {
			h := newProofHistory("legacy")
			d := h.Entries[1]
			switch name {
			case "intervening-only":
				h.inherit(2, false)
				h.Lineage[1].Stages = nil
				h.stage.RunID = h.auth.RunID
				h.Lineage[0].Stages = slices.Insert(h.Lineage[0].Stages, 0, h.stage)
			case "forged-system":
				h.Entries[0].ActorSubject = new("github:a")
			case "missing-source":
				h.prior("", true)
				h.Artifacts = slices.Delete(h.Artifacts, 1, 2)
				proofSet(h.Entries[2], "content_hash", "")
			case "after-final":
				h.upload(h.stage.DispatchedAt.Add(-time.Second), "earlier")
			case "legacy-reject":
				h.Approvals[0].Decision = approval.DecisionReject
				proofSet(d, "decision", "reject")
			case "comment-channel":
				h.Approvals[0].Surface = approval.SurfaceGitHubComment
				proofSet(d, "surface", "github_comment")
			case "delegated-no-channel":
				proofSet(d, "delegated", "clean_dual_approval")
			case "mismatched-kind":
				d.ActorKind = new(audit.ActorAgent)
			case "foreign-parent":
				h.inherit(2, false)
				h.owner.ID = uuid.New()
			case "no-parent":
				h.inherit(2, false)
				h.Lineage[0].Run.ParentRunID = nil
			case "empty-parent":
				h.inherit(2, false)
				h.Lineage = h.Lineage[:1]
			case "partial-identity":
				h.Approvals = nil
				h.Entries = h.Entries[:1]
				d = h.vote("local", 1)
				proofSet(d, "identity", json.RawMessage(`{"subject":"local","provider":false}`))
			case "partial-decision":
				d.Payload = append(d.Payload[:len(d.Payload)-1], `,"delegated":false}`...)
			case "partial-snapshot":
				h = newProofHistory("single")
				d = h.Entries[1]
				raw := proofJSON(proofFields(d)["predicate_snapshot"])
				proofSet(d, "predicate_snapshot", json.RawMessage(append(raw[:len(raw)-1], `,"members_credential":false}`...)))
			case "invalid-comment":
				proofSet(d, "identity", false)
			case "delayed-peer":
				h = newProofHistory("combined")
				h.Entries[1], h.Entries[2] = h.Entries[2], h.Entries[1]
				h.resequence()
				proofSet(h.Entries[1], "p.min_permission", "read")
			}
			h.expect(t, run.ErrPlanDefectPlanUnavailable)
		})
	}
}

func proofCorroboration(t *testing.T) {
	for _, name := range strings.Fields("members listed-untrue missing-result other-principal below-floor prior-no-required permission-none permission-invalid lower-bound all-eligible early-witness") {
		t.Run(name, func(t *testing.T) {
			want := run.ErrPlanDefectPlanUnavailable
			h := newProofHistory("group")
			switch name {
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
				if name == "members" {
					want = nil
				}
			case "below-floor":
				h.prior("github:delegate", false)
				proofSet(h.Entries[1], "p.count_required", 1)
			case "prior-no-required":
				h.prior("github:x", false)
				proofSet(h.Entries[1], "p.count_required", "omit")
				proofSet(h.Entries[5], "p.count_eligible", 3)
			case "permission-none", "permission-invalid":
				h = newProofHistory("permission")
				h.gate.MinPermission = "none"
				for _, e := range h.Entries[1:] {
					proofSet(e, "p.min_permission", "none")
				}
				if name == "permission-none" {
					want = nil
				} else {
					proofSet(h.Entries[1], "p.resolved_permission", "bogus")
				}
			case "lower-bound", "all-eligible", "early-witness":
				h.prior("github:x", false)
				proofSet(h.Entries[4], "p.count_eligible", 2)
				proofSet(h.Entries[4], "p.quorum_reached", true)
				if name != "lower-bound" {
					witness := 5
					if name == "early-witness" {
						witness = 4
					}
					proofSet(h.Entries[witness], "p.count_eligible", 3)
					want = nil
				}
			}
			h.expect(t, want)
		})
	}
}
