package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ADR-093 slice 1 (E87.4 / #4295): the merge-queue eligibility predicate,
// one behavioural row per leg and failure mode, over the real Postgres run,
// audit and concern repositories and the mcq fake GitHub.

// mqeSpecYAML is a v1 feature_change spec (plan, implement with a verify
// command, review) whose review approval gate lists github:alice.
const mqeSpecYAML = `version: "1.0"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          verify:
            command: "scripts/test verify"
            timeout: "5m"
        produces:
          - artifact: pull_request
      - id: review
        type: review
        executor:
          human: true
        inputs:
          - artifact: pull_request
            from_stage: implement
        gates:
          - type: approval
            approvals:
              count: 1
              members: ["github:alice"]
`

// mqeApprovedBy is a reviews listing whose only review is APPROVED by login.
func mqeApprovedBy(login string) string {
	return `[{"id":1,"user":{"login":"` + login + `"},"state":"APPROVED","submitted_at":"2026-01-01T00:00:00Z"}]`
}

func (f *mcqFixture) runRow(r *mcqRun) *run.Run {
	f.t.Helper()
	rr, err := f.repo.GetRun(context.Background(), r.id)
	if err != nil {
		f.t.Fatalf("get run: %v", err)
	}
	return rr
}

// raiseConcern persists one open concern on r with severity and provenance.
func (f *mcqFixture) raiseConcern(r *mcqRun, severity, provenance string) {
	f.t.Helper()
	if _, err := concern.NewPostgresRepository(f.pool).InsertRaised(context.Background(), concern.InsertRaisedParams{
		RunID: r.id, StageID: r.impl.ID, StageKind: concern.StageKindImplement, Provenance: provenance,
		OriginReviewSequence: 1, Concerns: []concern.RaisedConcern{{Severity: severity, Category: "correctness", Note: "n"}},
	}); err != nil {
		f.t.Fatalf("insert concern: %v", err)
	}
}

func requireReasons(t *testing.T, got mergeQueueEligibilityResult, want ...string) {
	t.Helper()
	if strings.Join(got.codes(), ",") != strings.Join(want, ",") {
		t.Fatalf("eligibility reasons = %v (%+v), want %v", got.codes(), got.Reasons, want)
	}
	if got.Eligible != (len(want) == 0) {
		t.Fatalf("eligible = %v with reasons %v", got.Eligible, got.codes())
	}
}

func TestMergeQueueEligibility_Legs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	gatedReviewers := strings.Replace(mqeSpecYAML,
		"        produces:\n          - artifact: pull_request\n",
		"        reviewers:\n          agent: 1\n          human: 0\n        produces:\n          - artifact: pull_request\n", 1)
	cases := []struct {
		name      string
		spec      string
		setup     func(f *mcqFixture, r *mcqRun)
		admission bool
		want      []string
		undet     bool
	}{
		{name: "approved", spec: mqeSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
		}},
		{name: "no live approval", spec: mqeSpecYAML, want: []string{mergeQueueReasonNotApproved}},
		{name: "approval by unlisted reviewer", spec: mqeSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("mallory") })
		}, want: []string{mergeQueueReasonNotApproved}},
		{name: "approval dismissed", spec: mqeSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() {
				f.gh.reviews[r.pr] = `[{"id":1,"user":{"login":"alice"},"state":"APPROVED"},{"id":2,"user":{"login":"alice"},"state":"DISMISSED"}]`
			})
		}, want: []string{mergeQueueReasonNotApproved}},
		{name: "spec without review stage passes leg a", spec: mcvUndelegatedSpecYAML},
		{name: "absent spec is undeterminable (C4)", spec: "", want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "unparseable spec is undeterminable (C4)", spec: "version: [", want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "agent review pending", spec: gatedReviewers, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
		}, want: []string{mergeQueueReasonReviewPending}},
		{name: "agent review terminal", spec: gatedReviewers, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
			// ADR-093 slice 2: leg (a) is bound to the latest round, so the
			// terminal row must follow a started row.
			f.mqeAppend(r, "implement_review_started", map[string]any{"configured_agents": 1})
			f.mqeAppend(r, "implement_reviewed", map[string]any{})
		}},
		{name: "required check red", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.checks["h0"] = strings.Replace(mcqGreenChecks, `"success"`, `"failure"`, 1) })
		}, want: []string{mergeQueueReasonChecksRed}},
		{name: "required check red refuses admission", spec: mcvUndelegatedSpecYAML, admission: true, setup: func(f *mcqFixture, r *mcqRun) {
			// A snapshot naming ci makes the red run REQUIRED, so it stays red
			// at admission (a nil snapshot downgrades it, the next row).
			f.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["ci"]}' WHERE id = $1`, r.id)
			f.gh.set(func() { f.gh.checks["h0"] = strings.Replace(mcqGreenChecks, `"success"`, `"failure"`, 1) })
		}, want: []string{mergeQueueReasonChecksRed}},
		{name: "nil snapshot optional red admits", spec: mcvUndelegatedSpecYAML, admission: true, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.checks["h0"] = strings.Replace(mcqGreenChecks, `"success"`, `"failure"`, 1) })
		}},
		{name: "required check pending", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() {
				f.gh.checks["h0"] = `[{"id":1,"name":"ci","status":"in_progress","started_at":"2026-01-01T00:00:00Z","check_suite":{"id":1}}]`
			})
		}, want: []string{mergeQueueReasonChecksNotGreen}},
		{name: "required check pending admits", spec: mcvUndelegatedSpecYAML, admission: true, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() {
				f.gh.checks["h0"] = `[{"id":1,"name":"ci","status":"in_progress","started_at":"2026-01-01T00:00:00Z","check_suite":{"id":1}}]`
			})
		}},
		{name: "zero check runs is undeterminable (C5)", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.checks["h0"] = `[]` })
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "zero check runs admits", spec: mcvUndelegatedSpecYAML, admission: true, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.checks["h0"] = `[]` })
		}},
		{name: "required snapshot check absent", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["build"]}' WHERE id = $1`, r.id)
		}, want: []string{mergeQueueReasonChecksNotGreen}},
		{name: "high concern open", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.raiseConcern(r, "high", "")
		}, want: []string{mergeQueueReasonBlockingConcernOpen}},
		{name: "first_officer concern open", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.raiseConcern(r, "low", concern.ProvenanceFirstOfficer)
		}, want: []string{mergeQueueReasonBlockingConcernOpen}},
		{name: "medium concern alone stays eligible", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.raiseConcern(r, "medium", "")
		}},
		{name: "reviews read error", spec: mqeSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviewsStatus[r.pr] = http.StatusInternalServerError })
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "check-runs read error", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.checksStatus["h0"] = http.StatusInternalServerError })
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "concern read error", spec: mcvUndelegatedSpecYAML, setup: func(f *mcqFixture, r *mcqRun) {
			f.srv.cfg.ConcernRepo = nil
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			var specBytes []byte
			if tc.spec != "" {
				specBytes = []byte(tc.spec)
			}
			r := f.seed("e", "h0", specBytes)
			if tc.setup != nil {
				tc.setup(f, r)
			}
			var got mergeQueueEligibilityResult
			if tc.admission {
				got = f.srv.mergeQueueAdmissionEligibility(ctx, f.runRow(r), "h0")
			} else {
				got = f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
			}
			requireReasons(t, got, tc.want...)
			if got.Undeterminable != tc.undet {
				t.Fatalf("undeterminable = %v, want %v (%+v)", got.Undeterminable, tc.undet, got.Reasons)
			}
		})
	}
}

// TestMergeQueueEligibility_AcceptanceLeg pins leg (b): a pending acceptance
// stage is not merge-eligible.
func TestMergeQueueEligibility_AcceptanceLeg(t *testing.T) {
	t.Parallel()
	f := newMCQFixture(t)
	spec := `version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor: {agent: claude-code}
      - id: accept
        type: acceptance
        executor: {agent: claude-code}
`
	r := f.seed("acc", "h0", []byte(spec))
	if _, err := f.repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID: r.id, Sequence: 4, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	}); err != nil {
		t.Fatalf("create acceptance stage: %v", err)
	}
	got := f.srv.mergeQueueEligibility(context.Background(), f.runRow(r), "h0")
	requireReasons(t, got, mergeQueueReasonAcceptanceNotEligible)
}

// mqeErrAudit, mqeErrRuns and mqeErrConcerns fail the one read each leg
// makes, so a read error is pinned as undeterminable rather than a pass.
type mqeErrAudit struct{ audit.Repository }

func (mqeErrAudit) ListForRunByCategory(context.Context, uuid.UUID, string) ([]*audit.Entry, error) {
	return nil, errors.New("audit read failed")
}

type mqeErrRuns struct{ run.Repository }

func (mqeErrRuns) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, errors.New("stages read failed")
}

type mqeErrConcerns struct{ concern.Repository }

func (mqeErrConcerns) ListOpenByRun(context.Context, uuid.UUID) ([]*concern.Concern, error) {
	return nil, errors.New("concerns read failed")
}

// TestMergeQueueEligibility_ApprovalGateShapes pins leg (a)'s spec reads: an
// approval gate with no members needs any live approval, a review stage with
// no approval gate passes, and a spec missing the run's workflow is
// undeterminable.
func TestMergeQueueEligibility_ApprovalGateShapes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	noMembers := strings.Replace(mqeSpecYAML, "              members: [\"github:alice\"]\n", "", 1)
	noGate := mqeSpecYAML[:strings.Index(mqeSpecYAML, "        gates:\n")]
	otherWorkflow := strings.Replace(mqeSpecYAML, "  feature_change:\n", "  other_change:\n", 1)
	cases := []struct {
		name  string
		spec  string
		setup func(f *mcqFixture, r *mcqRun)
		want  []string
		undet bool
	}{
		{name: "membersless gate without approval", spec: noMembers, want: []string{mergeQueueReasonNotApproved}},
		{name: "membersless gate with any approval", spec: noMembers, setup: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("mallory") })
		}},
		{name: "review stage without approval gate", spec: noGate},
		{name: "workflow absent from spec", spec: otherWorkflow, want: []string{mergeQueueReasonUndeterminable}, undet: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("g", "h0", []byte(tc.spec))
			if tc.setup != nil {
				tc.setup(f, r)
			}
			got := f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
			requireReasons(t, got, tc.want...)
			if got.Undeterminable != tc.undet {
				t.Fatalf("undeterminable = %v, want %v (%+v)", got.Undeterminable, tc.undet, got.Reasons)
			}
		})
	}
}

// TestMergeQueueEligibility_UnreadableIsUndeterminable pins every leg's
// unwired or failing read as undeterminable (never eligible).
func TestMergeQueueEligibility_UnreadableIsUndeterminable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	gatedReviewers := strings.Replace(mcvUndelegatedSpecYAML,
		"        produces:\n          - artifact: pull_request\n",
		"        reviewers:\n          agent: 1\n          human: 0\n        produces:\n          - artifact: pull_request\n", 1)

	t.Run("nil run row", func(t *testing.T) {
		f := newMCQFixture(t)
		got := f.srv.mergeQueueEligibility(ctx, nil, "h0")
		requireReasons(t, got, mergeQueueReasonUndeterminable)
		if !got.Undeterminable || !strings.Contains(got.Reasons[0].Detail, "run: ") {
			t.Fatalf("got %+v, want an undeterminable run reason", got)
		}
	})

	evalCases := []struct {
		name string
		spec string
		mut  func(f *mcqFixture)
		leg  string
	}{
		{name: "no run repository", spec: mcvUndelegatedSpecYAML, mut: func(f *mcqFixture) { f.srv.cfg.RunRepo = nil }, leg: "acceptance: "},
		{name: "stages read error", spec: mcvUndelegatedSpecYAML, mut: func(f *mcqFixture) { f.srv.cfg.RunRepo = mqeErrRuns{f.repo} }, leg: "acceptance: "},
		{name: "no audit repository", spec: gatedReviewers, mut: func(f *mcqFixture) { f.srv.cfg.AuditRepo = nil }, leg: "review gate: "},
		{name: "terminal review read error", spec: gatedReviewers, mut: func(f *mcqFixture) { f.srv.cfg.AuditRepo = mqeErrAudit{f.audit} }, leg: "review gate: "},
		{name: "no GitHub client", spec: mcvUndelegatedSpecYAML, mut: func(f *mcqFixture) { f.srv.cfg.GitHub = nil }, leg: "required checks: "},
		{name: "open concerns read error", spec: mcvUndelegatedSpecYAML, mut: func(f *mcqFixture) {
			f.srv.cfg.ConcernRepo = mqeErrConcerns{concern.NewPostgresRepository(f.pool)}
		}, leg: "concerns: "},
	}
	for _, tc := range evalCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("u", "h0", []byte(tc.spec))
			row := f.runRow(r)
			tc.mut(f)
			got := f.srv.mergeQueueEligibility(ctx, row, "h0")
			if got.Eligible || !got.Undeterminable {
				t.Fatalf("got %+v, want undeterminable", got)
			}
			var found bool
			for _, x := range got.Reasons {
				if x.Code == mergeQueueReasonUndeterminable && strings.HasPrefix(x.Detail, tc.leg) {
					found = true
				}
			}
			if !found {
				t.Fatalf("reasons %+v carry no undeterminable %q reason", got.Reasons, tc.leg)
			}
		})
	}

	t.Run("checks leg without a head or with a malformed repo", func(t *testing.T) {
		f := newMCQFixture(t)
		r := f.seed("c", "h0", []byte(mcvUndelegatedSpecYAML))
		row := f.runRow(r)
		if _, _, err := f.srv.mergeQueueChecksLeg(ctx, row, "", mergeQueueVariantEntry); err == nil {
			t.Fatal("empty head sha: want an error")
		}
		row.Repo = "not-a-repo"
		if _, _, err := f.srv.mergeQueueChecksLeg(ctx, row, "h0", mergeQueueVariantEntry); err == nil {
			t.Fatal("malformed repo: want an error")
		}
	})
}

// ADR-093 slice 2 (D3, E87.5 / #4296): leg (a) bound to the latest
// implement-review round, changes_requested, the merge variant and the
// nil-snapshot downgrade. ADR-112 R3 (#4632): the intent-bearing admission
// variant evaluates no approval and checks only the fold's R2 veto (the D6
// transfer walk it used to run is gone).

// mqeAppend appends one chained row on r BY CONSTRUCTION.
func (f *mcqFixture) mqeAppend(r *mcqRun, category string, payload map[string]any) *audit.Entry {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("marshal %s: %v", category, err)
	}
	kind, subj := audit.ActorSystem, "test"
	e, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: r.id, Timestamp: time.Now().UTC(),
		Category: category, ActorKind: &kind, ActorSubject: &subj, Payload: raw})
	if err != nil {
		f.t.Fatalf("seed %s: %v", category, err)
	}
	return e
}

// mqeIntent records a merge_queue_entered row on mcqBase anchored at head and
// returns its anchor.
func (f *mcqFixture) mqeIntent(r *mcqRun, head string) mergeQueueIntentAnchor {
	e := f.mqeAppend(r, CategoryMergeQueueEntered, map[string]any{
		"base_ref": mcqBase, "anchored_head_sha": head, "verdict": "ship it at " + head})
	return mergeQueueIntentAnchor{Sequence: e.Sequence, BaseRef: mcqBase}
}

// mqeRebased records a performed branch_rebased advance prior -> next whose
// merge commit is mergeCommit (clean when mergeCommit == next). Like the
// production writer, a clean advance carries clean_verified true (ADR-112
// R1(a)(ii): its merge-commit parents verified).
func (f *mcqFixture) mqeRebased(r *mcqRun, prior, next, mergeCommit string, upToDate bool) {
	f.mqeAppend(r, CategoryBranchRebased, map[string]any{"base_ref": mcqBase,
		"prior_head_sha": prior, "new_head_sha": next, "merge_commit_sha": mergeCommit, "already_up_to_date": upToDate,
		"clean_verified": !upToDate && mergeCommit != "" && mergeCommit == next})
}

// mqeUnverifiedAdvance records a clean-shaped advance prior -> next whose
// merge-commit parents did NOT verify (clean_verified false): it carries no
// forge approval (ADR-112).
func (f *mcqFixture) mqeUnverifiedAdvance(r *mcqRun, prior, next string) {
	f.mqeAppend(r, CategoryBranchRebased, map[string]any{"base_ref": mcqBase,
		"prior_head_sha": prior, "new_head_sha": next, "merge_commit_sha": next, "already_up_to_date": false,
		"clean_verified": false})
}

// mqePassed records a passed merge-candidate verdict at head.
func (f *mcqFixture) mqePassed(r *mcqRun, head string) {
	f.mqeAppend(r, CategoryMergeCandidateVerified, map[string]any{"head_sha": head, "result": mergeCandidateStatePassed})
}

// mqeDismissed is a reviews listing whose only approval (alice's) was
// dismissed, as GitHub's dismiss-stale setting does on an advance.
const mqeDismissed = `[{"id":1,"user":{"login":"alice"},"state":"APPROVED"},{"id":2,"user":{"login":"alice"},"state":"DISMISSED"}]`

// mqeNoVerifySpecYAML is mqeSpecYAML with no verify command, so every head's
// merge-candidate verify state is not_required.
var mqeNoVerifySpecYAML = strings.Replace(mqeSpecYAML,
	"          verify:\n            command: \"scripts/test verify\"\n            timeout: \"5m\"\n", "", 1)

// mqeGatedReviewersSpec is mqeSpecYAML with one configured agent implement
// reviewer.
var mqeGatedReviewersSpec = strings.Replace(mqeSpecYAML,
	"        produces:\n          - artifact: pull_request\n",
	"        reviewers:\n          agent: 1\n          human: 0\n        produces:\n          - artifact: pull_request\n", 1)

func requireBasis(t *testing.T, got mergeQueueEligibilityResult, want string) {
	t.Helper()
	if got.ApprovalBasis != want {
		t.Fatalf("approval basis = %q, want %q (%+v)", got.ApprovalBasis, want, got)
	}
}

// TestMergeQueueEligibility_ReviewLegBoundToLatestRound pins leg (a) to the
// LATEST implement-review round: an earlier fully terminal round never
// satisfies a newer started round with zero terminals.
func TestMergeQueueEligibility_ReviewLegBoundToLatestRound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCQFixture(t)
	r := f.seed("round", "h0", []byte(mqeGatedReviewersSpec))
	f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
	f.mqeAppend(r, "implement_review_started", map[string]any{"configured_agents": 1})
	f.mqeAppend(r, "implement_reviewed", map[string]any{})
	requireReasons(t, f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0"))

	// A fix-up re-review dispatches a fresh round with no terminal entry yet.
	f.mqeAppend(r, "implement_review_started", map[string]any{"configured_agents": 1})
	got := f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
	requireReasons(t, got, mergeQueueReasonReviewPending)
	if !strings.Contains(got.Reasons[0].Detail, "0 of 1") {
		t.Fatalf("detail = %q, want the latest round's 0 of 1", got.Reasons[0].Detail)
	}

	f.mqeAppend(r, "implement_review_failed", map[string]any{})
	requireReasons(t, f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0"))
}

// mqeErrStartedAudit fails only the implement_review_started read.
type mqeErrStartedAudit struct{ audit.Repository }

func (a mqeErrStartedAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	if cat == "implement_review_started" {
		return nil, errors.New("started read failed")
	}
	return a.Repository.ListForRunByCategory(ctx, id, cat)
}

// TestMergeQueueEligibility_ReviewRoundUnreadableIsUndeterminable pins an
// unreadable round as undeterminable, never a pass or a pending.
func TestMergeQueueEligibility_ReviewRoundUnreadableIsUndeterminable(t *testing.T) {
	t.Parallel()
	f := newMCQFixture(t)
	r := f.seed("unr", "h0", []byte(mqeGatedReviewersSpec))
	f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
	f.mqeAppend(r, "implement_review_started", map[string]any{"configured_agents": 1})
	f.mqeAppend(r, "implement_reviewed", map[string]any{})
	row := f.runRow(r)
	f.srv.cfg.AuditRepo = mqeErrStartedAudit{f.audit}
	got := f.srv.mergeQueueEligibility(context.Background(), row, "h0")
	requireReasons(t, got, mergeQueueReasonUndeterminable)
	if !got.Undeterminable || !strings.HasPrefix(got.Reasons[0].Detail, "review gate: ") {
		t.Fatalf("got %+v, want an undeterminable review-gate reason", got)
	}
}

// TestMergeQueueEligibility_ChangesRequestedFailsLegA pins changes_requested
// on the entry and anchor-less admission variants when an approval gate is
// declared (even beside a listed live approval), and its absence when the
// review stage declares no approval gate (approval condition b). Neither the
// merge variant nor an intent-bearing admission reads the REST listing (the
// latter's veto is the fold's: TestMergeQueueEligibility_IntentAdmissionChecksOnlyTheVeto).
func TestMergeQueueEligibility_ChangesRequestedFailsLegA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const requested = `[{"id":1,"user":{"login":"alice"},"state":"APPROVED"},{"id":2,"user":{"login":"bob"},"state":"COMMENTED"},` +
		`{"id":3,"user":{"login":"bob"},"state":"CHANGES_REQUESTED"},{"id":4,"user":{"login":"bob"},"state":"COMMENTED"}]`

	t.Run("entry and anchor-less admission", func(t *testing.T) {
		f := newMCQFixture(t)
		r := f.seed("cr", "h0", []byte(mqeNoVerifySpecYAML))
		f.gh.set(func() { f.gh.reviews[r.pr] = requested })
		anchor := f.mqeIntent(r, "h0")
		row := f.runRow(r)
		for name, got := range map[string]mergeQueueEligibilityResult{
			"entry":                      f.srv.mergeQueueEligibility(ctx, row, "h0"),
			"admission":                  f.srv.mergeQueueAdmissionEligibility(ctx, row, "h0"),
			"admission at a zero anchor": f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h0", mergeQueueIntentAnchor{}),
		} {
			t.Run(name, func(t *testing.T) {
				requireReasons(t, got, mergeQueueReasonChangesRequested)
				if !strings.Contains(got.Reasons[0].Detail, "bob") {
					t.Fatalf("detail = %q, want it to name bob", got.Reasons[0].Detail)
				}
				requireBasis(t, got, "")
			})
		}
		// The REST CHANGES_REQUESTED is not in the fold's snapshot, so the
		// variants that read no REST listing pass.
		requireReasons(t, f.srv.mergeQueueMergeEligibility(ctx, row, "h0", anchor))
		requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h0", anchor))
	})

	t.Run("no approval gate declared", func(t *testing.T) {
		f := newMCQFixture(t)
		noGate := mqeSpecYAML[:strings.Index(mqeSpecYAML, "        gates:\n")]
		r := f.seed("crn", "h0", []byte(noGate))
		f.gh.set(func() { f.gh.reviews[r.pr] = requested })
		got := f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
		requireReasons(t, got)
		requireBasis(t, got, "")
		// An intent-bearing admission with no gate reads no snapshot either.
		requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, f.runRow(r), "h0", f.mqeIntent(r, "h0")))
		if n := f.gh.snapshotCalls(); n != 0 {
			t.Fatalf("snapshot calls = %d, want 0 with no approval gate declared", n)
		}
	})
}

// mqeForgeReviews plants r's GraphQL review snapshot (a User opener) and
// grants every login in writers write permission (the fold's R1(c) floor).
func (f *mcqFixture) mqeForgeReviews(r *mcqRun, writers []string, nodes ...mcqReviewNode) {
	f.t.Helper()
	f.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Reviews: nodes, Author: mcqActor{Typename: "User", Login: "pr-opener", ID: 1}})
	for _, l := range writers {
		f.gh.setPermission(l, "write", "write")
	}
}

// TestMergeQueueEligibility_IntentAdmissionChecksOnlyTheVeto pins ADR-112 R3
// (#4632) on the intent-bearing admission variant: NO approval is evaluated
// and the R2 veto is the fold's, at the PR head. The REST listing answers 500
// in every row, so any REST approval read would surface as undeterminable.
// vetoed is forge_approval_vetoed naming the reviewer; veto_undetermined and a
// snapshot transport failure are undeterminable; every other fold result
// passes. The co-occurrence row (approval condition C5) carries the veto
// BESIDE a determined non-approval reason, so the admission caller can drop
// on row 1 rather than yield.
func TestMergeQueueEligibility_IntentAdmissionChecksOnlyTheVeto(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	veto := func(f *mcqFixture, r *mcqRun) {
		f.mqeForgeReviews(r, []string{"alice", "bob"}, mqmReview(1, "alice", "APPROVED", "h0"), mqmReview(2, "bob", "CHANGES_REQUESTED", "h0"))
	}
	cases := []struct {
		name   string
		plant  func(f *mcqFixture, r *mcqRun)
		want   []string
		undet  bool
		detail string
	}{
		{name: "no forge approval admits", plant: func(*mcqFixture, *mcqRun) {}},
		{name: "dismissed approval admits", plant: func(f *mcqFixture, r *mcqRun) {
			f.mqeForgeReviews(r, []string{"alice"}, mqmReview(1, "alice", "DISMISSED", "h0"))
		}},
		{name: "review required admits", plant: func(f *mcqFixture, r *mcqRun) {
			f.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Reviews: []mcqReviewNode{mqmReview(1, "alice", "APPROVED", "h0")},
				ReviewDecision: "REVIEW_REQUIRED", Author: mcqActor{Typename: "User", Login: "pr-opener", ID: 1}})
			f.gh.setPermission("alice", "write", "write")
		}},
		{name: "approval undetermined admits", plant: func(f *mcqFixture, r *mcqRun) {
			f.mqeForgeReviews(r, nil, mqmReview(1, "alice", "APPROVED", "h0"))
			f.gh.set(func() { f.gh.permStatus["alice"] = http.StatusInternalServerError })
		}},
		{name: "read-level changes requested is no veto", plant: func(f *mcqFixture, r *mcqRun) {
			f.mqeForgeReviews(r, nil, mqmReview(2, "bob", "CHANGES_REQUESTED", "h0"))
			f.gh.setPermission("bob", "read", "read")
		}},
		{name: "write-level changes requested is vetoed", plant: veto,
			want: []string{mergeQueueReasonForgeApprovalVetoed}, detail: "reviewer bob"},
		{name: "veto undetermined is undeterminable", plant: func(f *mcqFixture, r *mcqRun) {
			f.mqeForgeReviews(r, nil, mqmReview(2, "bob", "CHANGES_REQUESTED", "h0"))
			f.gh.set(func() { f.gh.permStatus["bob"] = http.StatusInternalServerError })
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "review gate: " + forgeApprovalReasonVetoUndetermined},
		{name: "snapshot transport failure is undeterminable", plant: func(f *mcqFixture, r *mcqRun) {
			f.gh.set(func() { f.gh.graphQLFail[r.pr] = 5 })
		}, want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "review gate: " + forgeApprovalReasonSnapshotUnreadable},
		{name: "veto beside a blocking concern carries both", plant: func(f *mcqFixture, r *mcqRun) {
			veto(f, r)
			f.raiseConcern(r, "high", "")
		}, want: []string{mergeQueueReasonForgeApprovalVetoed, mergeQueueReasonBlockingConcernOpen}, detail: "reviewer bob"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("iv", "h0", []byte(mqeNoVerifySpecYAML))
			f.gh.set(func() { f.gh.reviewsStatus[r.pr] = http.StatusInternalServerError })
			anchor := f.mqeIntent(r, "h0")
			tc.plant(f, r)
			got := f.srv.mergeQueueAdmissionEligibilityAt(ctx, f.runRow(r), "h0", anchor)
			requireReasons(t, got, tc.want...)
			if got.Undeterminable != tc.undet {
				t.Fatalf("undeterminable = %v, want %v (%+v)", got.Undeterminable, tc.undet, got.Reasons)
			}
			requireBasis(t, got, "")
			if tc.detail != "" && !strings.Contains(got.Reasons[0].Detail, tc.detail) {
				t.Fatalf("detail = %q, want it to contain %q", got.Reasons[0].Detail, tc.detail)
			}
			if n := f.gh.snapshotCalls(); n < 1 {
				t.Fatalf("snapshot calls = %d, want the fold's read", n)
			}
		})
	}
}

// TestMergeQueueEligibility_AnchorlessVariantsKeepApprovalRequirement pins
// that the entry variant and the anchor-less admission variant (a zero
// anchor: mergeQueueAnchorFor of an entry without intent) keep the live REST
// approval requirement and read no snapshot, while an intent-bearing
// admission of the SAME run admits with no approval at all, basis "".
func TestMergeQueueEligibility_AnchorlessVariantsKeepApprovalRequirement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCQFixture(t)
	r := f.seed("al", "h0", []byte(mqeSpecYAML))
	f.gh.set(func() { f.gh.reviews[r.pr] = mqeDismissed })
	anchor := f.mqeIntent(r, "h0")
	f.mqeRebased(r, "h0", "h1", "h1", false)
	f.gh.set(func() { f.gh.prs[r.pr].head = "h1" })
	row := f.runRow(r)

	requireReasons(t, f.srv.mergeQueueEligibility(ctx, row, "h1"), mergeQueueReasonNotApproved)
	requireReasons(t, f.srv.mergeQueueAdmissionEligibility(ctx, row, "h1"), mergeQueueReasonNotApproved)
	requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h1", mergeQueueIntentAnchor{}), mergeQueueReasonNotApproved)
	if n := f.gh.snapshotCalls(); n != 0 {
		t.Fatalf("snapshot calls = %d, want 0 on the anchor-less variants", n)
	}
	got := f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h1", anchor)
	requireReasons(t, got)
	requireBasis(t, got, "")

	f.gh.set(func() { f.gh.reviews[r.pr] = mqeApprovedBy("alice") })
	got = f.srv.mergeQueueEligibility(ctx, row, "h1")
	requireReasons(t, got)
	requireBasis(t, got, mergeQueueApprovalLive)
	requireBasis(t, f.srv.mergeQueueAdmissionEligibility(ctx, row, "h1"), mergeQueueApprovalLive)
}

// TestMergeQueueEligibility_IntentAdmissionReadsNoTransferWalk converts the
// ADR-093 D6 transfer pins (#4632): with no forge approval, an intent-bearing
// admission admits at a head reached through a conflict-resolution push, a
// non-clean advance or an undecodable advance (none of which ever carried an
// approval), and reads none of the walk's audit rows — each unreadable in
// turn still admits.
func TestMergeQueueEligibility_IntentAdmissionReadsNoTransferWalk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, advance := range map[string]func(f *mcqFixture, r *mcqRun){
		"conflict-resolution head": func(f *mcqFixture, r *mcqRun) {
			f.mqeAppend(r, CategoryConflictResolutionPushed, map[string]any{"head_sha": "h1"})
		},
		"non-clean advance": func(f *mcqFixture, r *mcqRun) { f.mqeRebased(r, "h0", "h1", "m1", false) },
		"undecodable advance": func(f *mcqFixture, r *mcqRun) {
			f.mqeAppend(r, CategoryBranchRebased, map[string]any{"prior_head_sha": "h0", "new_head_sha": "h1",
				"merge_commit_sha": "h1", "already_up_to_date": "no"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("tw", "h0", []byte(mqeNoVerifySpecYAML))
			f.gh.set(func() { f.gh.reviews[r.pr] = mqeDismissed })
			anchor := f.mqeIntent(r, "h0")
			advance(f, r)
			f.gh.set(func() { f.gh.prs[r.pr].head = "h1" })
			requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, f.runRow(r), "h1", anchor))
		})
	}
	for _, cat := range []string{CategoryMergeQueueEntered, CategoryBranchRebased, CategoryConflictResolutionPushed} {
		t.Run(cat+" unreadable", func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("tu", "h0", []byte(mqeNoVerifySpecYAML))
			anchor := f.mqeIntent(r, "h0")
			f.mqeRebased(r, "h0", "h1", "h1", false)
			f.gh.set(func() { f.gh.prs[r.pr].head = "h1" })
			row := f.runRow(r)
			f.srv.cfg.AuditRepo = mqeErrCategoryAudit{Repository: f.audit, category: cat}
			requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h1", anchor))
		})
	}
}

// TestMergeQueueEligibility_MergeVariantMakesNoForgeReviewRead pins ADR-112's
// variant restriction (#4619): the merge variant makes ZERO REST review
// listings and ZERO GraphQL snapshots (a 500 listing and a dismissed-only
// listing both pass it, basis ""); the entry and anchor-less admission
// variants keep their REST legs and make zero GraphQL calls; the
// intent-bearing admission (#4632) makes no REST listing and exactly one
// snapshot read, for its veto.
func TestMergeQueueEligibility_MergeVariantMakesNoForgeReviewRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCQFixture(t)
	r := f.seed("mv", "h0", []byte(mqeNoVerifySpecYAML))
	f.gh.set(func() { f.gh.reviews[r.pr] = mqeDismissed })
	anchor := f.mqeIntent(r, "h0")
	row := f.runRow(r)
	got := f.srv.mergeQueueMergeEligibility(ctx, row, "h0", anchor)
	requireReasons(t, got)
	requireBasis(t, got, "")
	f.gh.set(func() { f.gh.reviewsStatus[r.pr] = 500 })
	requireReasons(t, f.srv.mergeQueueMergeEligibility(ctx, row, "h0", anchor))
	if got := f.srv.mergeQueueEligibility(ctx, row, "h0"); !got.Undeterminable {
		t.Fatalf("entry variant = %+v, want undeterminable on the 500 listing (its REST leg is kept)", got)
	}
	f.gh.set(func() { delete(f.gh.reviewsStatus, r.pr) })
	requireReasons(t, f.srv.mergeQueueEligibility(ctx, row, "h0"), mergeQueueReasonNotApproved)
	requireReasons(t, f.srv.mergeQueueAdmissionEligibility(ctx, row, "h0"), mergeQueueReasonNotApproved)
	if n := f.gh.snapshotCalls(); n != 0 {
		t.Fatalf("GraphQL snapshot calls = %d, want 0 on the merge, entry and anchor-less admission variants", n)
	}
	f.gh.set(func() { f.gh.reviewsStatus[r.pr] = 500 })
	requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h0", anchor))
	if n := f.gh.snapshotCalls(); n != 1 {
		t.Fatalf("GraphQL snapshot calls = %d, want exactly the intent-bearing admission's one", n)
	}
}

// mqeErrCategoryAudit fails the read of one category.
type mqeErrCategoryAudit struct {
	audit.Repository
	category string
}

func (a mqeErrCategoryAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	if cat == a.category {
		return nil, errors.New(cat + " read failed")
	}
	return a.Repository.ListForRunByCategory(ctx, id, cat)
}

// TestMergeQueueEligibility_IntentRowSelectedByRecordedSequence pins
// mergeQueueIntentRow (merge-on-pass reads the intent's verdict through it):
// the row AT the anchor's recorded sequence, a newer orphan row naming another
// head ignored; a legacy anchor (sequence 0) falls back to the newest row
// naming the base; an anchor naming no row or another base finds nothing; an
// unreadable or unwired audit repository is an error.
func TestMergeQueueEligibility_IntentRowSelectedByRecordedSequence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCQFixture(t)
	r := f.seed("seq", "h0", []byte(mqeNoVerifySpecYAML))
	anchor := f.mqeIntent(r, "h0")
	orphan := f.mqeIntent(r, "hX")

	rec, found, err := f.srv.mergeQueueIntentRow(ctx, r.id, anchor)
	if err != nil || !found || rec.Sequence != anchor.Sequence || rec.AnchoredHeadSHA != "h0" || rec.Verdict != "ship it at h0" || rec.Entry == nil {
		t.Fatalf("intent row = %+v found=%v err=%v, want the row at %d", rec, found, err, anchor.Sequence)
	}
	legacy, found, err := f.srv.mergeQueueIntentRow(ctx, r.id, mergeQueueIntentAnchor{BaseRef: mcqBase})
	if err != nil || !found || legacy.Sequence != orphan.Sequence || legacy.AnchoredHeadSHA != "hX" {
		t.Fatalf("legacy intent row = %+v found=%v err=%v, want the newest row %d", legacy, found, err, orphan.Sequence)
	}
	for name, a := range map[string]mergeQueueIntentAnchor{
		"names no row":       {Sequence: anchor.Sequence + 1000, BaseRef: mcqBase},
		"names another base": {Sequence: anchor.Sequence, BaseRef: "release"},
	} {
		if rec, found, err := f.srv.mergeQueueIntentRow(ctx, r.id, a); err != nil || found {
			t.Fatalf("anchor %s: intent row = %+v found=%v err=%v, want not found", name, rec, found, err)
		}
	}
	f.srv.cfg.AuditRepo = mqeErrCategoryAudit{Repository: f.audit, category: CategoryMergeQueueEntered}
	if _, _, err := f.srv.mergeQueueIntentRow(ctx, r.id, anchor); err == nil {
		t.Fatal("want an error on an unreadable merge_queue_entered listing")
	}
	f.srv.cfg.AuditRepo = nil
	if _, _, err := f.srv.mergeQueueIntentRow(ctx, uuid.New(), mergeQueueIntentAnchor{Sequence: 1, BaseRef: mcqBase}); err == nil {
		t.Fatal("want an error with no audit repository")
	}
}

// TestMergeQueueEligibility_NilSnapshotOptionalRedHoldsAtAdmission pins leg
// (c) with no required-checks snapshot: an observed red is not green, not
// red, for the queue variants — admission passes and merge holds — while the
// entry variant and a snapshot-named red stay checks_red.
func TestMergeQueueEligibility_NilSnapshotOptionalRedHoldsAtAdmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	red := strings.Replace(mcqGreenChecks, `"success"`, `"failure"`, 1)
	f := newMCQFixture(t)
	r := f.seed("ns", "h0", []byte(mcvUndelegatedSpecYAML))
	f.gh.set(func() { f.gh.checks["h0"] = red })
	row := f.runRow(r)
	requireReasons(t, f.srv.mergeQueueAdmissionEligibility(ctx, row, "h0"))
	requireReasons(t, f.srv.mergeQueueAdmissionEligibilityAt(ctx, row, "h0", mergeQueueIntentAnchor{Sequence: 1, BaseRef: mcqBase}))
	merge := f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{})
	requireReasons(t, merge, mergeQueueReasonChecksNotGreen)
	if !strings.Contains(merge.Reasons[0].Detail, "no required-checks snapshot") {
		t.Fatalf("detail = %q", merge.Reasons[0].Detail)
	}
	requireReasons(t, f.srv.mergeQueueEligibility(ctx, row, "h0"), mergeQueueReasonChecksRed)

	f.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["ci"]}' WHERE id = $1`, r.id)
	row = f.runRow(r)
	requireReasons(t, f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{}), mergeQueueReasonChecksRed)
	requireReasons(t, f.srv.mergeQueueAdmissionEligibility(ctx, row, "h0"), mergeQueueReasonChecksRed)
}

// TestMergeQueueEligibility_MergeVariantRequiresGreen pins the merge variant's
// leg (c): pending and zero check runs are not green. Zero runs is the
// determined checks_not_green on this variant (docs/adr/112 A3.1(b)), never
// undeterminable.
func TestMergeQueueEligibility_MergeVariantRequiresGreen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCQFixture(t)
	r := f.seed("mg", "h0", []byte(mcvUndelegatedSpecYAML))
	row := f.runRow(r)
	requireReasons(t, f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{}))
	f.gh.set(func() {
		f.gh.checks["h0"] = `[{"id":1,"name":"ci","status":"in_progress","started_at":"2026-01-01T00:00:00Z","check_suite":{"id":1}}]`
	})
	requireReasons(t, f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{}), mergeQueueReasonChecksNotGreen)
	f.gh.set(func() { f.gh.checks["h0"] = `[]` })
	got := f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{})
	requireReasons(t, got, mergeQueueReasonChecksNotGreen)
	if got.Undeterminable {
		t.Fatalf("zero check runs: got %+v, want determined checks_not_green", got)
	}
}

// docs/adr/112 A3.1 (#4780): leg (c) is the PR-head merge-gate leg, judged by
// mergeoutcome.ClassifyMergeGateCI on every variant.

// mqeTruncatedChecksClient is base re-pointed at a server whose check-runs
// listing reports more runs than it serves, so ListCheckRunsForRef answers
// truncated.
func mqeTruncatedChecksClient(t *testing.T, base *githubclient.Client) *githubclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/check-runs") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"total_count":500,"check_runs":%s}`, mcqGreenChecks)
	}))
	t.Cleanup(srv.Close)
	c := *base
	c.BaseURL, c.ResolveBaseURL = srv.URL, nil
	return &c
}

// mqeChecks builds a check_runs JSON array of `name` attempts, each
// "id:suite:status[:conclusion]".
func mqeChecks(name string, attempts ...string) string {
	var out []string
	for _, a := range attempts {
		p := strings.Split(a, ":")
		rr := `{"id":` + p[0] + `,"name":"` + name + `","status":"` + p[2] + `","started_at":"2026-01-01T00:00:00Z","check_suite":{"id":` + p[1] + `}`
		if len(p) > 3 {
			rr += `,"conclusion":"` + p[3] + `","completed_at":"2026-01-01T00:01:00Z"`
		}
		out = append(out, rr+`}`)
	}
	return "[" + strings.Join(out, ",") + "]"
}

// TestMergeQueueChecksLeg_A31 pins leg (c) per variant (docs/adr/112 A3.1,
// A3.2 "Bound", A3.3 "Unchanged"). The MERGE variant answers every
// checks-read failure and zero runs as the determined checks_not_green (never
// undeterminable, never eligible); the ENTRY variant keeps them
// undeterminable and refuses a completed-cancelled latest attempt as
// checks_red; the ADMISSION variant passes empty and pending listings,
// refuses a cancelled latest attempt as checks_red, and keeps a read failure
// undeterminable.
func TestMergeQueueChecksLeg_A31(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const snapCI = `UPDATE runs SET required_checks_snapshot = '{"contexts":["ci"]}' WHERE id = $1`
	listing500 := func(f *mcqFixture) { f.gh.set(func() { f.gh.checksStatus["h0"] = http.StatusInternalServerError }) }
	truncated := func(f *mcqFixture) {
		f.gh.set(func() { f.gh.checks["h0"] = mqeChecks("ci", "10:1:completed:success", "10:1:completed:success") })
	}
	empty := func(f *mcqFixture) { f.gh.set(func() { f.gh.checks["h0"] = `[]` }) }
	cancelledLatest := func(f *mcqFixture) {
		f.gh.set(func() { f.gh.checks["h0"] = mqeChecks("ci", "10:1:completed:success", "11:1:completed:cancelled") })
	}
	newerPending := func(f *mcqFixture) {
		f.gh.set(func() { f.gh.checks["h0"] = mqeChecks("ci", "10:1:completed:success", "11:1:in_progress") })
	}
	cases := []struct {
		name     string
		variant  mergeQueueEligibilityVariant
		snapshot bool // a required-checks snapshot naming ci
		setup    func(f *mcqFixture)
		want     []string
		undet    bool
		detail   string
	}{
		{name: "merge: check-runs 500 is checks_not_green", variant: mergeQueueVariantMerge, setup: listing500,
			want: []string{mergeQueueReasonChecksNotGreen}, detail: "required checks could not be read at h0"},
		{name: "merge: truncated listing is checks_not_green", variant: mergeQueueVariantMerge,
			setup: func(f *mcqFixture) { f.srv.cfg.GitHub = mqeTruncatedChecksClient(f.t, f.srv.cfg.GitHub) },
			want:  []string{mergeQueueReasonChecksNotGreen}, detail: "truncated"},
		{name: "merge: empty listing is checks_not_green", variant: mergeQueueVariantMerge, setup: empty,
			want: []string{mergeQueueReasonChecksNotGreen}, detail: "no check runs are reported at h0"},
		{name: "merge: no GitHub client is checks_not_green", variant: mergeQueueVariantMerge,
			setup: func(f *mcqFixture) { f.srv.cfg.GitHub = nil },
			want:  []string{mergeQueueReasonChecksNotGreen}, detail: "no GitHub client is wired"},
		{name: "merge: newer in_progress attempt is checks_not_green", variant: mergeQueueVariantMerge, snapshot: true, setup: newerPending,
			want: []string{mergeQueueReasonChecksNotGreen}, detail: "required_check_pending"},
		{name: "merge: cancelled latest attempt is checks_red", variant: mergeQueueVariantMerge, snapshot: true, setup: cancelledLatest,
			want: []string{mergeQueueReasonChecksRed}, detail: "cancelled"},
		{name: "merge: green", variant: mergeQueueVariantMerge, snapshot: true},
		{name: "entry: check-runs 500 is undeterminable", variant: mergeQueueVariantEntry, setup: listing500,
			want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "required checks: "},
		{name: "entry: truncated listing is undeterminable", variant: mergeQueueVariantEntry, snapshot: true, setup: truncated,
			want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "required checks: the check-runs listing was truncated"},
		{name: "entry: empty listing is undeterminable", variant: mergeQueueVariantEntry, setup: empty,
			want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "no check runs are reported"},
		{name: "entry: cancelled latest attempt is checks_red", variant: mergeQueueVariantEntry, snapshot: true, setup: cancelledLatest,
			want: []string{mergeQueueReasonChecksRed}},
		{name: "entry: newer in_progress attempt is checks_not_green", variant: mergeQueueVariantEntry, snapshot: true, setup: newerPending,
			want: []string{mergeQueueReasonChecksNotGreen}},
		{name: "admission: empty listing passes", variant: mergeQueueVariantAdmission, snapshot: true, setup: empty},
		{name: "admission: pending passes", variant: mergeQueueVariantAdmission, snapshot: true, setup: newerPending},
		{name: "admission: cancelled latest attempt is checks_red", variant: mergeQueueVariantAdmission, snapshot: true, setup: cancelledLatest,
			want: []string{mergeQueueReasonChecksRed}},
		{name: "admission: check-runs 500 stays undeterminable", variant: mergeQueueVariantAdmission, setup: listing500,
			want: []string{mergeQueueReasonUndeterminable}, undet: true},
		{name: "admission: truncated listing stays undeterminable", variant: mergeQueueVariantAdmission, snapshot: true, setup: truncated,
			want: []string{mergeQueueReasonUndeterminable}, undet: true, detail: "required checks: the check-runs listing was truncated"},
		{name: "nil snapshot cancelled: merge is checks_not_green", variant: mergeQueueVariantMerge, setup: cancelledLatest,
			want: []string{mergeQueueReasonChecksNotGreen}, detail: "no required-checks snapshot"},
		{name: "nil snapshot cancelled: admission passes", variant: mergeQueueVariantAdmission, setup: cancelledLatest},
		{name: "nil snapshot cancelled: entry is checks_red", variant: mergeQueueVariantEntry, setup: cancelledLatest,
			want: []string{mergeQueueReasonChecksRed}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("a31", "h0", []byte(mcvUndelegatedSpecYAML))
			if tc.snapshot {
				f.exec(snapCI, r.id)
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			row := f.runRow(r)
			var got mergeQueueEligibilityResult
			switch tc.variant {
			case mergeQueueVariantMerge:
				got = f.srv.mergeQueueMergeEligibility(ctx, row, "h0", mergeQueueIntentAnchor{})
			case mergeQueueVariantEntry:
				got = f.srv.mergeQueueEligibility(ctx, row, "h0")
			default:
				got = f.srv.mergeQueueAdmissionEligibility(ctx, row, "h0")
			}
			requireReasons(t, got, tc.want...)
			if got.Undeterminable != tc.undet {
				t.Fatalf("undeterminable = %v, want %v (%+v)", got.Undeterminable, tc.undet, got.Reasons)
			}
			if tc.detail != "" && !strings.Contains(got.Reasons[0].Detail, tc.detail) {
				t.Fatalf("detail = %q, want it to contain %q", got.Reasons[0].Detail, tc.detail)
			}
		})
	}

	// The merge variant's remaining read failures (no head, an unparseable
	// repo) answer checks_not_green with no error; the entry variant errors.
	t.Run("merge: no head and malformed repo are checks_not_green", func(t *testing.T) {
		f := newMCQFixture(t)
		r := f.seed("a31r", "h0", []byte(mcvUndelegatedSpecYAML))
		row := f.runRow(r)
		for name, call := range map[string]func() (string, string, error){
			"no head": func() (string, string, error) { return f.srv.mergeQueueChecksLeg(ctx, row, "", mergeQueueVariantMerge) },
			"malformed repo": func() (string, string, error) {
				bad := *row
				bad.Repo = "not-a-repo"
				return f.srv.mergeQueueChecksLeg(ctx, &bad, "h0", mergeQueueVariantMerge)
			},
		} {
			code, detail, err := call()
			if err != nil || code != mergeQueueReasonChecksNotGreen || !strings.Contains(detail, "could not be read") {
				t.Fatalf("%s: code=%q detail=%q err=%v, want checks_not_green naming the read failure", name, code, detail, err)
			}
		}
	})
}

// The forge reports two successful checks and a matching total. Only the
// second ID changes when the listing becomes complete.
func TestMergeQueue_IncompleteCheckListing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repeated := mqeChecks("ci", "10:1:completed:success", "10:1:completed:success")
	distinct := mqeChecks("ci", "10:1:completed:success", "11:1:completed:success")

	t.Run("Merge", func(t *testing.T) {
		w := newMQELineWorld(t)
		a := w.seed("a", "a1", []byte(mcvUndelegatedSpecYAML))
		w.mqmRequireCI(a)
		w.mqpHeldIntent(a, "a1", false)
		w.mqeA3OnVerified(func() { w.gh.set(func() { w.gh.checks["a1"] = repeated }) })
		w.pumpBase(a)
		w.requirePuts()
		e := w.active(a)
		if e.State != mergequeue.StateLive || e.GateWaitStartedAt == nil || e.ApprovalWaitStartedAt != nil || e.YieldedAt != nil {
			t.Fatalf("entry = %+v, want live waiting only on the merge gate", e)
		}

		w.exec(`UPDATE merge_candidate_queue_entries SET gate_wait_started_at = gate_wait_started_at - interval '2 hours' WHERE id = $1`, e.ID)
		w.pumpBase(a)
		w.requirePuts()
		y := w.requireYielded(a, "merge_checks_pending", "retry_after", mergeQueueYieldSiteMergeOnPass)
		if y.MergeIntentAt == nil || y.ApprovalWaitStartedAt != nil ||
			!strings.Contains(y.YieldDetail, "checks_not_green: required checks could not be read at a1: the check-runs listing was truncated") {
			t.Fatalf("yield = %+v, want retained intent and the truncation cause without an approval wait", y)
		}

		w.gh.set(func() { w.gh.checks["a1"] = distinct })
		if !w.srv.ReprobeMergeQueueYield(ctx, a.id, false) {
			t.Fatal("complete listing did not clear the yield")
		}
		w.srv.bgMergeQueuePump.Wait()
		w.requirePuts("a1")
		w.requireState(a, mergequeue.StateMerged, mergeCandidateQueueReasonMergedByQueue)
	})

	t.Run("Admission", func(t *testing.T) {
		f := newMCQFixture(t)
		a := f.seed("a", "a0", []byte(mqeSpecYAML))
		b := f.seed("b", "b0", []byte(mqeSpecYAML))
		f.gh.set(func() {
			f.gh.reviews[a.pr] = mqeApprovedBy("alice")
			f.gh.reviews[b.pr] = mqeApprovedBy("alice")
			f.gh.checks["a0"] = repeated
		})
		f.enqueueDirect(a, "a0")
		f.enqueueDirect(b, "b0")
		f.srv.PumpMergeCandidateQueues(ctx)
		f.requireState(a, mergequeue.StateHeld, "")
		f.requireState(b, mergequeue.StateHeld, "")
		if st, found, err := f.store.ActiveForRun(ctx, a.id); err != nil || !found || st.Position != 1 {
			t.Fatalf("A status = %+v found=%v err=%v, want held at position 1", st, found, err)
		}

		f.gh.set(func() { f.gh.checks["a0"] = distinct })
		f.srv.PumpMergeCandidateQueues(ctx)
		f.requireState(a, mergequeue.StateLive, "")
		f.requireState(b, mergequeue.StateHeld, "")
	})

	t.Run("Entry", func(t *testing.T) {
		f, r, merger := mqMergeFixture(t, true)
		f.gh.set(func() { f.gh.checks["m0"] = repeated })
		w := f.mergeRun(r)
		f.srv.bgMergeQueuePump.Wait()
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"merge_queue_ineligible":["undeterminable"]`) {
			t.Fatalf("merge = %d %s, want 409 with merge_queue_ineligible [undeterminable]", w.Code, w.Body.String())
		}
		if entries, intents := f.entries(r), f.rows(r, CategoryMergeQueueEntered); len(entries) != 0 || len(intents) != 0 || merger.called != 0 {
			t.Fatalf("entries=%d intents=%d merges=%d, want none", len(entries), len(intents), merger.called)
		}

		f.gh.set(func() { f.gh.checks["m0"] = distinct })
		w = f.mergeRun(r)
		f.srv.bgMergeQueuePump.Wait()
		if w.Code != http.StatusAccepted || len(f.rows(r, CategoryMergeQueueEntered)) != 1 {
			t.Fatalf("retry = %d %s, want 202 with one recorded intent", w.Code, w.Body.String())
		}
	})
}

// TestMergeGateLegsOf pins the ONE mapping of reason codes onto A3.1's
// merge-gate legs (docs/adr/112 A3.1), over every reason code.
func TestMergeGateLegsOf(t *testing.T) {
	t.Parallel()
	cases := map[string]mergeGateLegs{
		mergeQueueReasonChecksRed:                {Red: true},
		mergeQueueReasonChecksNotGreen:           {Pending: true},
		mergeQueueReasonReviewPending:            {Review: true},
		mergeQueueReasonReviewCoverageIncomplete: {Review: true},
		mergeQueueReasonForgeApprovalVetoed:      {Veto: true},
		mergeQueueReasonUndeterminable:           {Undeterminable: true},
		mergeQueueReasonNotApproved:              {Other: true},
		mergeQueueReasonChangesRequested:         {Other: true},
		mergeQueueReasonAcceptanceNotEligible:    {Other: true},
		mergeQueueReasonAcceptanceStale:          {Other: true},
		mergeQueueReasonBlockingConcernOpen:      {Other: true},
	}
	for code, want := range cases {
		got := mergeGateLegsOf(mergeQueueEligibilityResult{Reasons: []mergeQueueIneligibility{{Code: code}}})
		if got != want {
			t.Errorf("%s: legs = %+v, want %+v", code, got, want)
		}
	}
	if got := mergeGateLegsOf(mergeQueueEligibilityResult{Eligible: true}); got != (mergeGateLegs{}) {
		t.Fatalf("eligible: legs = %+v, want none", got)
	}
	// Combined: every leg read, and the result's own Undeterminable carried.
	got := mergeGateLegsOf(mergeQueueEligibilityResult{Undeterminable: true, Reasons: []mergeQueueIneligibility{
		{Code: mergeQueueReasonChecksRed}, {Code: mergeQueueReasonReviewPending}, {Code: mergeQueueReasonBlockingConcernOpen},
		{Code: mergeQueueReasonForgeApprovalVetoed},
	}})
	if want := (mergeGateLegs{Red: true, Review: true, Other: true, Veto: true, Undeterminable: true}); got != want {
		t.Fatalf("combined: legs = %+v, want %+v", got, want)
	}
}

// mqeFailingImport fails ImportRolledUp only, so the reconcile's one write is
// the failure and every read still answers.
type mqeFailingImport struct{ concern.Repository }

func (mqeFailingImport) ImportRolledUp(context.Context, concern.ImportRolledUpParams) ([]*concern.Concern, error) {
	return nil, errors.New("import store down")
}

// mqeSeedLostImport seeds a decomposition child of r that has SUCCEEDED and
// holds an open HIGH with NO copy on the parent, and returns the source.
func mqeSeedLostImport(t *testing.T, f *mcqFixture, r *mcqRun) *concern.Concern {
	t.Helper()
	ctx := context.Background()
	child, err := f.repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI, DecomposedFrom: &r.id,
	})
	if err != nil {
		t.Fatalf("create child run: %v", err)
	}
	f.exec(`UPDATE runs SET state = 'succeeded' WHERE id = $1`, child.ID)
	childImpl, err := f.repo.CreateStage(ctx, run.CreateStageParams{
		RunID: child.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatalf("create child stage: %v", err)
	}
	seeded, err := concern.NewPostgresRepository(f.pool).InsertRaised(ctx, concern.InsertRaisedParams{
		RunID: child.ID, StageID: childImpl.ID, StageKind: concern.StageKindImplement, ReviewerModel: "gpt-6-astra", OriginReviewSequence: 1,
		Concerns: []concern.RaisedConcern{{Severity: "high", Category: "correctness", Note: "late high"}},
	})
	if err != nil {
		t.Fatalf("seed child concern: %v", err)
	}
	open, err := concern.NewPostgresRepository(f.pool).ListOpenByRun(ctx, r.id)
	if err != nil || len(open) != 0 {
		t.Fatalf("precondition: parent open concerns = %d / %v, want 0 (the import was lost)", len(open), err)
	}
	return seeded[0]
}

// mqeParentConcerns lists every concern row on r (parent copies included).
func mqeParentConcerns(t *testing.T, f *mcqFixture, r *mcqRun) []*concern.Concern {
	t.Helper()
	rows, err := concern.NewPostgresRepository(f.pool).ListByRun(context.Background(), r.id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestMergeQueueEligibility_ReconcilesChildSliceConcerns crosses eligibility
// predicate -> child-slice reconcile -> concern store -> audit chain on the real
// Postgres run, concern and audit repositories (#4823). A SUCCEEDED
// decomposition child holds an open HIGH the parent never copied (a lost late
// import); leg (d) must import it before reading the parent ledger, on both the
// entry and the admission variant, exactly once, and fail closed when the
// import itself fails.
func TestMergeQueueEligibility_ReconcilesChildSliceConcerns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rolledUp := func(f *mcqFixture, r *mcqRun) []*audit.Entry {
		t.Helper()
		entries, err := f.audit.ListForRunByCategory(ctx, r.id, CategoryConcernRolledUp)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	for _, variant := range []struct {
		name string
		eval func(f *mcqFixture, r *mcqRun) mergeQueueEligibilityResult
	}{
		{"entry", func(f *mcqFixture, r *mcqRun) mergeQueueEligibilityResult {
			return f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
		}},
		{"admission", func(f *mcqFixture, r *mcqRun) mergeQueueEligibilityResult {
			return f.srv.mergeQueueAdmissionEligibility(ctx, f.runRow(r), "h0")
		}},
	} {
		t.Run(variant.name+" variant blocks once and adds nothing on a repeat", func(t *testing.T) {
			f := newMCQFixture(t)
			r := f.seed("rc-"+variant.name, "h0", []byte(mcvUndelegatedSpecYAML))
			src := mqeSeedLostImport(t, f, r)

			requireReasons(t, variant.eval(f, r), mergeQueueReasonBlockingConcernOpen)
			copies := mqeParentConcerns(t, f, r)
			if len(copies) != 1 || copies[0].RolledUpFrom == nil || *copies[0].RolledUpFrom != src.ID || copies[0].StageID != r.impl.ID {
				t.Fatalf("parent rows after the first evaluation = %+v, want exactly one copy of %s on the parent implement stage", copies, src.ID)
			}
			entries := rolledUp(f, r)
			if len(entries) != 1 {
				t.Fatalf("concern_rolled_up rows = %d, want 1", len(entries))
			}
			var payload concernRolledUpPayload
			if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Site != concernRollupSiteMergeReconcile || payload.Count != 1 || payload.High != 1 || payload.ParentStageID != r.impl.ID.String() {
				t.Errorf("concern_rolled_up payload = %+v, want site merge_reconcile, count 1, high 1 on the parent implement stage", payload)
			}

			requireReasons(t, variant.eval(f, r), mergeQueueReasonBlockingConcernOpen)
			if n := len(mqeParentConcerns(t, f, r)); n != 1 {
				t.Errorf("parent rows after the second evaluation = %d, want 1 (idempotent)", n)
			}
			if n := len(rolledUp(f, r)); n != 1 {
				t.Errorf("concern_rolled_up rows after the second evaluation = %d, want 1", n)
			}
		})
	}

	t.Run("a failing import is undeterminable", func(t *testing.T) {
		f := newMCQFixture(t)
		r := f.seed("rc-fail", "h0", []byte(mcvUndelegatedSpecYAML))
		mqeSeedLostImport(t, f, r)
		f.srv.cfg.ConcernRepo = mqeFailingImport{concern.NewPostgresRepository(f.pool)}

		got := f.srv.mergeQueueEligibility(ctx, f.runRow(r), "h0")
		requireReasons(t, got, mergeQueueReasonUndeterminable)
		if !got.Undeterminable || !strings.Contains(got.Reasons[0].Detail, "concerns: reconcile child-slice concerns") {
			t.Fatalf("got %+v, want undeterminable naming the concern leg's reconcile", got)
		}
		if n := len(mqeParentConcerns(t, f, r)); n != 0 {
			t.Errorf("parent rows = %d, want 0 after a failed import", n)
		}
		if n := len(rolledUp(f, r)); n != 0 {
			t.Errorf("concern_rolled_up rows = %d, want 0 after a failed import", n)
		}
	})
}
