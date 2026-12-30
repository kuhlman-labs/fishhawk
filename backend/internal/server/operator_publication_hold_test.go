package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ophSpec is the publication shape (ADR-180 point 1) with one listed member.
// It is named feature_change because the shared fixture seeds that workflow id.
func ophSpec(members, extra string) string {
	return `version: "2"
workflows:
  feature_change:
` + extra + `    stages:
      - id: review
        type: review
        executor:
          human: true
        inputs:
          - source: pull_request
            required: true
        gates:
          - type: approval
            approvals:
              count: 1
              members: [` + members + `]
              not: [author, agent]
`
}

const (
	ophAlice = `"github:alice"`
	ophBoth  = `"github:alice", "github:bob"`
	ophC1    = "c1"
	ophHead  = "c2"
)

var ophBot = mcqActor{Typename: "Bot", Login: "fishhawk-dev", ID: 77}

// ophFixture is one publication-shaped run whose app-opened pull request holds
// commits c1 and c2 and is approved at c2 by alice.
type ophFixture struct {
	*mcqFixture
	r *mcqRun
	// other approves in alice's place, for a gate with a second member.
	other string
}

func (o *ophFixture) snapshot(opener mcqActor, approver string) {
	if approver == "alice" && o.other != "" {
		approver = o.other
	}
	o.gh.setReviewSnapshot(o.r.pr, mcqReviewSnapshot{Author: opener,
		Reviews: []mcqReviewNode{faUser(1, "APPROVED", o.gh.prs[o.r.pr].head, approver, 10)}})
	o.gh.setPermission(approver, "admin", "admin")
}

func (o *ophFixture) commits(base, head string, total int, shas ...string) {
	parts := make([]string, len(shas))
	for i, c := range shas {
		parts[i] = fmt.Sprintf(`{"sha":%q}`, c)
	}
	o.gh.set(func() {
		if o.gh.compareBody == nil {
			o.gh.compareBody = map[string]string{}
		}
		o.gh.compareBody[base+"..."+head] = fmt.Sprintf(`{"total_commits":%d,"commits":[%s]}`, total, strings.Join(parts, ","))
	})
}

func newOPH(t *testing.T, doc string) *ophFixture {
	t.Helper()
	o := &ophFixture{mcqFixture: newMCQFixture(t)}
	o.r = o.seed("oph", ophHead, []byte(doc))
	o.gh.set(func() { o.gh.prs[o.r.pr].headRepo = "x/y" })
	o.snapshot(ophBot, "alice")
	o.commits(mcqBase, ophHead, 2, ophC1, ophHead)
	return o
}

func ophLast(t *testing.T, f *mcqFixture, r *mcqRun, category string) *audit.Entry {
	t.Helper()
	rows, err := f.audit.ListForRunByCategory(context.Background(), r.id, category)
	if err != nil || len(rows) == 0 {
		t.Fatalf("no %s row: %v", category, err)
	}
	last := rows[0]
	for _, e := range rows {
		if e.Sequence > last.Sequence {
			last = e
		}
	}
	return last
}

// ophPublish records a publication by subject and returns its sequence.
func ophPublish(t *testing.T, f *mcqFixture, r *mcqRun, subject, base string, commits ...string) int64 {
	t.Helper()
	faAppend(t, f, r, CategoryHumanLedPublicationStarted, audit.ActorUser, subject, map[string]any{
		"repo": "x/y", "branch": r.branch, "base_ref": base, "head_sha": commits[len(commits)-1], "commits": commits})
	return ophLast(t, f, r, CategoryHumanLedPublicationStarted).Sequence
}

func ophVouch(t *testing.T, f *mcqFixture, r *mcqRun, kind audit.ActorKind, subject string, publication int64, shas ...string) {
	t.Helper()
	for _, sha := range shas {
		p := map[string]any{"vouched_sha": sha, "reason": "mine"}
		if publication != 0 {
			p[vouchPublicationSequenceField] = publication
		}
		faAppend(t, f, r, CategoryOperatorCommitVouched, kind, subject, p)
	}
}

func (o *ophFixture) publishAll(t *testing.T) {
	t.Helper()
	seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
	ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
}

func (o *ophFixture) advance(t *testing.T, prior, next string, clean bool) {
	t.Helper()
	faCleanAdvance(t, o.mcqFixture, o.r, prior, next, clean)
	o.gh.set(func() { o.gh.prs[o.r.pr].head = next })
	o.snapshot(ophBot, "alice")
}

// ophSettle records how attempt ended.
func ophSettle(t *testing.T, f *mcqFixture, r *mcqRun, attempt int64, extra map[string]any) {
	t.Helper()
	p := map[string]any{"publication_sequence": attempt}
	for k, v := range extra {
		p[k] = v
	}
	faAppend(t, f, r, CategoryHumanLedPublicationSettled, audit.ActorUser, "github:alice", p)
}

// ophFailAudit fails reads of the publication hold: ListAll of the category
// all (any with "*"), at most failures times when that is set, and
// ListForRunByCategory of category.
type ophFailAudit struct {
	audit.Repository
	all      string
	failures *int
	category string
}

func (a ophFailAudit) ListAll(ctx context.Context, p audit.ListAllParams) ([]*audit.Entry, error) {
	if a.all != "" && p.Category != nil && (a.all == "*" || a.all == *p.Category) && (a.failures == nil || *a.failures > 0) {
		if a.failures != nil {
			*a.failures--
		}
		return nil, errors.New("audit down")
	}
	return a.Repository.ListAll(ctx, p)
}

// ophSequence counts, and can fail, the sequence reads of the hold.
type ophSequence struct {
	audit.SequenceReader
	reads int
	err   error
}

func (q *ophSequence) ReadAfterSequence(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	q.reads++
	if q.err != nil {
		return nil, q.err
	}
	return q.SequenceReader.ReadAfterSequence(ctx, p)
}

func (a ophFailAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == a.category {
		return nil, errors.New("audit down")
	}
	return a.Repository.ListForRunByCategory(ctx, id, category)
}

// TestOperatorPublicationHold_Commits drives the declared-commit rule through
// the production GitHub client, the real audit chain and the shared fold.
func TestOperatorPublicationHold_Commits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		doc   string
		setup func(t *testing.T, o *ophFixture)
		// want is the held reason, "" for an admitted merge.
		want string
		next string
	}{
		{name: "every commit declared", setup: func(t *testing.T, o *ophFixture) { o.publishAll(t) }},
		{name: "no publication", setup: func(*testing.T, *ophFixture) {}, want: publicationReasonUndeclared},
		{name: "vouched outside publication", setup: func(t *testing.T, o *ophFixture) {
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", 0, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "published, vouched outside it", setup: func(t *testing.T, o *ophFixture) {
			ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", 0, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "zero vouches", setup: func(t *testing.T, o *ophFixture) {
			ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "vouch missing at the head", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1)
		}, want: publicationReasonUndeclared},
		{name: "vouch missing below the head", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "commit vouched but not declared", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "vouched by someone else", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:carol", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "vouched by an agent row", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorAgent, "github:alice", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "new commit pushed", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.prs[o.r.pr].head = "c3" })
			o.snapshot(ophBot, "alice")
			o.commits(mcqBase, "c3", 3, ophC1, ophHead, "c3")
		}, want: publicationReasonUndeclared},
		{name: "clean recorded base update", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.advance(t, ophHead, "m1", true)
			o.commits(mcqBase, "m1", 3, ophC1, ophHead, "m1")
		}},
		{name: "two clean base updates", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.advance(t, ophHead, "m1", true)
			o.advance(t, "m1", "m2", true)
			o.commits(mcqBase, "m2", 4, ophC1, ophHead, "m1", "m2")
		}},
		{name: "unverified base update", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.advance(t, ophHead, "m1", false)
			o.commits(mcqBase, "m1", 3, ophC1, ophHead, "m1")
		}, want: publicationReasonUndeclared},
		{name: "clean update from an undeclared commit", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.advance(t, "x1", "m1", true)
			o.commits(mcqBase, "m1", 4, ophC1, ophHead, "x1", "m1")
		}, want: publicationReasonUndeclared},
		{name: "base branch changed", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.prs[o.r.pr].base = "release" })
			o.commits("release", ophHead, 2, ophC1, ophHead)
		}, want: publicationReasonBaseChanged},
		{name: "head branch in another repository", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.prs[o.r.pr].headRepo = "fork/y" })
		}, want: publicationReasonUndeclared},
		{name: "published against another base and this one", setup: func(t *testing.T, o *ophFixture) {
			ophPublish(t, o.mcqFixture, o.r, "github:alice", "release", ophC1, ophHead)
			ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "declared by a subject that is no GitHub user", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "anonymous", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "anonymous", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "declared by the ghost account", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:Ghost", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:Ghost", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "declared by a blank login", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github: ", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github: ", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "declared by a login GitHub does not allow", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice-", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice-", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "declared by a bot account", setup: func(t *testing.T, o *ophFixture) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:x[bot]", mcqBase, ophC1, ophHead)
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:x[bot]", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "published on another branch", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.prs[o.r.pr].branch = "elsewhere" })
		}, want: publicationReasonUndeclared},
		{name: "publication recorded by an agent", setup: func(t *testing.T, o *ophFixture) {
			faAppend(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted, audit.ActorAgent, "github:alice", map[string]any{
				"repo": "x/y", "branch": o.r.branch, "base_ref": mcqBase, "head_sha": ophHead, "commits": []string{ophC1, ophHead}})
			seq := ophLast(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted).Sequence
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "publication for another repository", setup: func(t *testing.T, o *ophFixture) {
			faAppend(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice", map[string]any{
				"repo": "other/repo", "branch": o.r.branch, "base_ref": mcqBase, "head_sha": ophHead, "commits": []string{ophC1, ophHead}})
			seq := ophLast(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted).Sequence
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "publication without a head", setup: func(t *testing.T, o *ophFixture) {
			faAppend(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice", map[string]any{
				"repo": "x/y", "branch": o.r.branch, "base_ref": mcqBase, "commits": []string{ophC1, ophHead}})
			seq := ophLast(t, o.mcqFixture, o.r, CategoryHumanLedPublicationStarted).Sequence
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
		}, want: publicationReasonUndeclared},
		{name: "publication head not vouched, commits vouched", setup: func(t *testing.T, o *ophFixture) {
			o.advance(t, ophC1, ophHead, true)
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophC1, "other")
			ophVouch(t, o.mcqFixture, o.r, audit.ActorUser, "github:alice", seq, ophC1)
		}, want: publicationReasonUndeclared},
		{name: "pull request in another repository", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.exec(`UPDATE runs SET pull_request_url = replace(pull_request_url, '/x/y/', '/x/z/') WHERE id = $1`, o.r.id)
		}, want: publicationReasonRepoMismatch},
		{name: "pull request in another repository, a person opened its namesake", setup: func(_ *testing.T, o *ophFixture) {
			o.snapshot(mcqActor{Typename: "User", Login: "dana", ID: 5}, "alice")
			o.exec(`UPDATE runs SET pull_request_url = replace(pull_request_url, '/x/y/', '/x/z/') WHERE id = $1`, o.r.id)
		}, want: publicationReasonRepoMismatch},
		{name: "opened by the ghost account", setup: func(_ *testing.T, o *ophFixture) {
			o.snapshot(mcqActor{Typename: "User", Login: "ghost", ID: 9}, "alice")
		}, want: publicationReasonUndeclared},
		{name: "raised quorum", doc: ophSpec(ophAlice, strings.Replace(faEscAddGroup, "member_of: acme/security", "count: 2", 1)),
			setup: func(t *testing.T, o *ophFixture) {
				o.publishAll(t)
				o.gh.setReviewSnapshot(o.r.pr, mcqReviewSnapshot{Author: ophBot, ReviewDecision: "APPROVED",
					Reviews: []mcqReviewNode{faUser(1, "APPROVED", ophHead, "alice", 10)}})
			}, want: "refused"},

		// Failed or incomplete reads hold.
		{name: "commit list fails", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() {
				delete(o.gh.compareBody, mcqBase+"..."+ophHead)
				o.gh.compareStatus[mcqBase] = http.StatusForbidden
			})
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "commit list truncated", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.commits(mcqBase, ophHead, 300, ophC1, ophHead)
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "commit list without a total", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.compareBody[mcqBase+"..."+ophHead] = `{"commits":[{"sha":"c1"},{"sha":"c2"}]}` })
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "commit list repeats a commit", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.commits(mcqBase, ophHead, 3, ophC1, ophHead, ophHead)
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "commit list without the head", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.commits(mcqBase, ophHead, 1, ophC1)
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "commit list empty", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.commits(mcqBase, ophHead, 0)
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "pull request read fails", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.gh.set(func() { o.gh.prStatus = http.StatusForbidden })
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "all publications unreadable", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, all: "*"}
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "own publication unreadable", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, category: CategoryHumanLedPublicationStarted}
		}, want: publicationReasonUndetermined, next: forgeApprovalNextRetryAfter},
		{name: "conflict rows unreadable", setup: func(t *testing.T, o *ophFixture) {
			o.publishAll(t)
			o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, category: CategoryConflictResolutionPushed}
		}, want: "refused"},
	} {
		judge := func(t *testing.T, o *ophFixture) {
			t.Helper()
			tc.setup(t, o)
			d := faFold(t, o.mcqFixture, o.r, o.gh.prs[o.r.pr].head)
			switch tc.want {
			case "":
				if !d.approved() || d.Result != forgeApprovalApproved {
					t.Fatalf("fold = %s/%s (%s), want approved", d.Result, d.Reason, d.Detail)
				}
			case "refused":
				if d.approved() {
					t.Fatal("fold approved, want a refusal")
				}
			default:
				if d.approved() || d.Reason != tc.want || d.NextStep != tc.next || d.Detail == "" {
					t.Fatalf("fold = %s/%s next %q (%s), want %s next %q", d.Result, d.Reason, d.NextStep, d.Detail, tc.want, tc.next)
				}
				if prose := forgeApprovalNextStepProse(d); prose != publicationHoldProse(tc.want) || prose == "" {
					t.Fatalf("prose = %q", prose)
				}
			}
		}
		doc := tc.doc
		if doc == "" {
			doc = ophSpec(ophAlice, "")
			// The same case with a second listed member, who approves.
			t.Run(tc.name+", two members", func(t *testing.T) {
				o := newOPH(t, ophSpec(ophBoth, ""))
				o.other = "bob"
				o.snapshot(ophBot, "alice")
				judge(t, o)
			})
		}
		t.Run(tc.name, func(t *testing.T) { judge(t, newOPH(t, doc)) })
	}
}

// TestOperatorPublicationHold_Quorum pins point 6 below the fold's own
// judgement: a count above one holds even when the fold admitted it.
func TestOperatorPublicationHold_Quorum(t *testing.T) {
	o := newOPH(t, ophSpec(ophAlice, ""))
	o.publishAll(t)
	d := faFold(t, o.mcqFixture, o.r, ophHead)
	if !d.approved() || !d.VoucherException {
		t.Fatalf("fold = %s/%s exception=%v, want an approved voucher exception", d.Result, d.Reason, d.VoucherException)
	}
	d.vouchRows--
	if h := o.srv.operatorPublicationHold(context.Background(), o.runRow(o.r), d); h == nil || h.reason != publicationReasonUndetermined {
		t.Fatalf("a vouch the author exclusion did not see: hold = %+v, want %s", h, publicationReasonUndetermined)
	}
	d.vouchRows++
	d.approvals.count = 2
	h := o.srv.operatorPublicationHold(context.Background(), o.runRow(o.r), d)
	if h == nil || h.reason != publicationReasonQuorumUnsupported || h.retryable {
		t.Fatalf("hold = %+v, want %s", h, publicationReasonQuorumUnsupported)
	}
}

// TestOperatorPublicationHold_RaisedQuorumFold: two independent approvals
// satisfy the raised count, so only the hold refuses.
func TestOperatorPublicationHold_RaisedQuorumFold(t *testing.T) {
	doc := ophSpec(`"github:alice", "github:bob", "github:carol"`, strings.Replace(faEscAddGroup, "member_of: acme/security", "count: 2", 1))
	o := newOPH(t, doc)
	o.publishAll(t)
	o.gh.setReviewSnapshot(o.r.pr, mcqReviewSnapshot{Author: ophBot, ReviewDecision: "APPROVED", Reviews: []mcqReviewNode{
		faUser(1, "APPROVED", ophHead, "bob", 11), faUser(2, "APPROVED", ophHead, "carol", 12)}})
	o.gh.setPermission("bob", "admin", "admin")
	o.gh.setPermission("carol", "admin", "admin")
	if d, err := o.srv.approvalFold(context.Background(), o.runRow(o.r), ophHead); err != nil || !d.approved() || d.approvals.count != 2 {
		t.Fatalf("approval alone = %s/%s count %d (%v), want approved at 2", d.Result, d.Reason, d.approvals.count, err)
	}
	if d := faFold(t, o.mcqFixture, o.r, ophHead); d.approved() || d.Reason != publicationReasonQuorumUnsupported {
		t.Fatalf("fold = %s/%s, want %s", d.Result, d.Reason, publicationReasonQuorumUnsupported)
	}
}

// TestOperatorPublicationHold_NoDelegatedMerge: ADR-180 point 1 admits no
// delegated merge of an app-opened pull request, even fully declared.
func TestOperatorPublicationHold_NoDelegatedMerge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opener mcqActor
		want   mergeDispatchOutcome
		rows   int
	}{
		{"opened by the app", ophBot, mergeDispatchApprovalNotQualified, 0},
		{"opened by a person", mcqActor{Typename: "User", Login: "dana", ID: 5}, mergeDispatchMerged, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOPH(t, ophSpec(ophAlice, ""))
			o.publishAll(t)
			o.snapshot(tc.opener, "alice")
			if d := faFold(t, o.mcqFixture, o.r, ophHead); !d.approved() {
				t.Fatalf("fold = %s/%s, want approved", d.Result, d.Reason)
			}
			got, err := o.srv.delegatedForgeApproval(context.Background(), o.runRow(o.r), ophHead)
			if got != tc.want || err != nil {
				t.Fatalf("delegated = %v, %v; want %v", got, err, tc.want)
			}
			rows, err := o.audit.ListForRunByCategory(context.Background(), o.r.id, CategoryMergeQueueAuthorized)
			if err != nil || len(rows) != tc.rows {
				t.Fatalf("authorization rows = %d (%v), want %d", len(rows), err, tc.rows)
			}
		})
	}
}

// TestOperatorPublicationHold_SequenceReader: with the production reader one
// query serves every publication in the repository, and a refused read holds.
func TestOperatorPublicationHold_SequenceReader(t *testing.T) {
	o := newOPH(t, string(faSpec(faCount1, "")))
	q := &ophSequence{SequenceReader: audit.NewSequenceReader(o.pool)}
	o.srv.cfg.AuditSequence = q
	for i := range 3 {
		done := o.seed(fmt.Sprintf("done%d", i), fmt.Sprintf("d%d", i), nil)
		seq := ophPublish(t, o.mcqFixture, done, "github:alice", mcqBase, "d")
		ophSettle(t, o.mcqFixture, done, seq, map[string]any{"pr_number": done.pr})
	}
	if d := faFold(t, o.mcqFixture, o.r, ophHead); !d.approved() || q.reads != 1 || o.gh.prReads != 0 {
		t.Fatalf("fold = %s/%s, audit reads %d, pull request reads %d; want approved, 1, 0", d.Result, d.Reason, q.reads, o.gh.prReads)
	}
	pub := o.seed("pub", "p1", nil)
	seq := ophPublish(t, o.mcqFixture, pub, "github:alice", mcqBase, "p1")
	ophSettle(t, o.mcqFixture, pub, seq, map[string]any{"pr_number": o.r.pr})
	if d := faFold(t, o.mcqFixture, o.r, ophHead); d.Reason != publicationReasonBoundElsewhere {
		t.Fatalf("fold = %s/%s, want %s", d.Result, d.Reason, publicationReasonBoundElsewhere)
	}
	q.err = errors.New("row security")
	if d := faFold(t, o.mcqFixture, o.r, ophHead); d.Reason != publicationReasonUndetermined {
		t.Fatalf("fold = %s/%s, want %s", d.Result, d.Reason, publicationReasonUndetermined)
	}
}

// ophPages serves scripted rows the way the sequence reader pages them.
type ophPages struct{ rows []*audit.Entry }

func (p ophPages) ReadAfterSequence(_ context.Context, q audit.SequenceReadParams) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range p.rows {
		if e.Sequence > q.After && len(out) < q.Limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestPublicationRows_ReadsEveryPage(t *testing.T) {
	for _, n := range []int{0, audit.SequenceReadMaxLimit, audit.SequenceReadMaxLimit + 1} {
		p := ophPages{}
		for i := range n {
			p.rows = append(p.rows, &audit.Entry{Sequence: int64(i + 1)})
		}
		got, err := (&Server{cfg: Config{AuditSequence: p}}).publicationRows(context.Background())
		if err != nil || len(got) != n {
			t.Errorf("rows = %d (%v), want %d", len(got), err, n)
		}
	}
}

// TestOperatorPublicationHold_OrdinaryRunsUnchanged is the control for every
// run outside the publication shape: same decision, no pull request read and
// no commit read, with and without publications elsewhere.
func TestOperatorPublicationHold_OrdinaryRunsUnchanged(t *testing.T) {
	person := mcqActor{Typename: "User", Login: "dana", ID: 5}
	noGate := strings.Split(string(faSpec(faCount1, "")), "        gates:\n")[0]
	for _, tc := range []struct {
		name, doc string
		opener    mcqActor
	}{
		{"agent workflow, app opener", string(faSpec(faCount1, "")), ophBot},
		{"agent workflow with members and not", string(faSpec(faCount1+"              members: [\"github:alice\"]\n              not: [author, agent]\n", "")), ophBot},
		{"no approval gate", noGate, ophBot},
		{"publication shape, opened by a person", ophSpec(ophAlice, ""), person},
		{"human review without not: agent", strings.Replace(ophSpec(ophAlice, ""), "[author, agent]", "[author]", 1), ophBot},
		{"human review without members", strings.Replace(ophSpec(ophAlice, ""), "              members: ["+ophAlice+"]\n", "", 1), ophBot},
	} {
		for _, others := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/other publications %v", tc.name, others), func(t *testing.T) {
				o := newOPH(t, tc.doc)
				o.snapshot(tc.opener, "alice")
				if others {
					// A finished publication of another pull request here, and
					// one in another repository on the same branch name.
					done := o.seed("done", "d1", []byte(ophSpec(ophAlice, "")))
					seq := ophPublish(t, o.mcqFixture, done, "github:alice", mcqBase, "d1")
					ophSettle(t, o.mcqFixture, done, seq, map[string]any{"pr_number": done.pr})
					away := o.seed("away", "a1", []byte(ophSpec(ophAlice, "")))
					faAppend(t, o.mcqFixture, away, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice",
						map[string]any{"repo": "other/repo", "branch": o.r.branch, "base_ref": mcqBase, "head_sha": "a1", "commits": []string{"a1"}})
				}
				d := faFold(t, o.mcqFixture, o.r, ophHead)
				if !d.approved() || d.Result != forgeApprovalApproved {
					t.Fatalf("fold = %s/%s (%s), want approved", d.Result, d.Reason, d.Detail)
				}
				if o.gh.prReads != 0 || o.gh.compareCalls != 0 {
					t.Fatalf("pull request reads %d, commit reads %d; want none", o.gh.prReads, o.gh.compareCalls)
				}
			})
		}
	}
}

// TestOperatorPublicationHold_Binding drives the binding rule against ordinary
// gated and ungated runs: only the publishing run merges its pull request.
func TestOperatorPublicationHold_Binding(t *testing.T) {
	gated := string(faSpec(faCount1, ""))
	ungated := strings.Split(gated, "        gates:\n")[0]
	settle := func(t *testing.T, o *ophFixture, pub *mcqRun, number int) {
		ophSettle(t, o.mcqFixture, pub, ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence, map[string]any{"pr_number": number})
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, o *ophFixture, pub *mcqRun)
		want  string
	}{
		{"published elsewhere", func(t *testing.T, o *ophFixture, pub *mcqRun) { settle(t, o, pub, o.r.pr) }, publicationReasonBoundElsewhere},
		{"stopped before the result, same branch", func(*testing.T, *ophFixture, *mcqRun) {}, publicationReasonUndetermined},
		{"settled without a number, same branch", func(t *testing.T, o *ophFixture, pub *mcqRun) { settle(t, o, pub, 0) }, publicationReasonUndetermined},
		{"settled as not created, same branch", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			ophSettle(t, o.mcqFixture, pub, ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence, map[string]any{"outcome": publicationOutcomeNotCreated})
		}, ""},
		{"an earlier attempt settled, this one did not", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, 900)
			ophPublish(t, o.mcqFixture, pub, "github:alice", mcqBase, ophHead)
			// Same branch as the pull request under test.
			o.gh.set(func() { o.gh.prs[o.r.pr].branch = pub.branch })
		}, publicationReasonUndetermined},
		{"published here, then reported as not created", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, o.r.pr)
			ophSettle(t, o.mcqFixture, pub, ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence, map[string]any{"outcome": publicationOutcomeNotCreated})
		}, publicationReasonBoundElsewhere},
		{"reported as not created, then published here", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			ophSettle(t, o.mcqFixture, pub, ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence, map[string]any{"outcome": publicationOutcomeNotCreated})
			settle(t, o, pub, o.r.pr)
		}, publicationReasonBoundElsewhere},
		{"two numbers for one attempt", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, o.r.pr)
			settle(t, o, pub, 900)
		}, publicationReasonBoundElsewhere},
		{"number in an unreadable result, then not created", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			seq := ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence
			ophSettle(t, o.mcqFixture, pub, seq, map[string]any{"pr_number": o.r.pr, "outcome": map[string]any{}})
			ophSettle(t, o.mcqFixture, pub, seq, map[string]any{"outcome": publicationOutcomeNotCreated})
		}, publicationReasonBoundElsewhere},
		{"pull request URL with trailing space", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, o.r.pr)
			o.exec(`UPDATE runs SET pull_request_url = pull_request_url || ' ' WHERE id = $1`, o.r.id)
		}, "refused"},
		{"result names no attempt but this number", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			ophSettle(t, o.mcqFixture, pub, 0, map[string]any{"publication_sequence": nil, "pr_number": o.r.pr})
			settle(t, o, pub, 900)
		}, publicationReasonBoundElsewhere},
		{"result names no attempt, the attempt settled elsewhere", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, 900)
			ophSettle(t, o.mcqFixture, pub, 0, map[string]any{"publication_sequence": "one", "outcome": publicationOutcomeNotCreated})
		}, publicationReasonUndetermined},
		{"result without a sequence, the attempt settled elsewhere", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, 900)
			faAppend(t, o.mcqFixture, pub, CategoryHumanLedPublicationSettled, audit.ActorUser, "github:alice", map[string]any{"pr_number": 900})
		}, publicationReasonUndetermined},
		{"pull request's branch is no branch name", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.gh.set(func() { o.gh.prs[o.r.pr].branch = "elsewhere.lock" })
		}, publicationReasonUndetermined},
		{"runner kind of another forge", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, o.r.pr)
			o.exec(`UPDATE runs SET runner_kind = 'gitlab_ci' WHERE id = $1`, o.r.id)
		}, "refused"},
		{"head repository unreadable, same branch", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.gh.set(func() { o.gh.prs[o.r.pr].headRepo = "unknown" })
		}, publicationReasonUndetermined},
		{"result names no attempt", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			ophSettle(t, o.mcqFixture, pub, 0, map[string]any{"pr_number": 900})
		}, publicationReasonUndetermined},
		{"result unreadable as a payload", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			ophSettle(t, o.mcqFixture, pub, ophLast(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted).Sequence, map[string]any{"pr_number": "900"})
		}, publicationReasonUndetermined},
		{"attempt without a branch", func(t *testing.T, o *ophFixture, pub *mcqRun) {
			settle(t, o, pub, 900)
			faAppend(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice", map[string]any{"repo": "x/y"})
		}, publicationReasonUndetermined},
		{"same branch name in a fork", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.gh.set(func() { o.gh.prs[o.r.pr].headRepo = "fork/y" })
		}, ""},
		{"this run published it", func(t *testing.T, o *ophFixture, _ *mcqRun) {
			seq := ophPublish(t, o.mcqFixture, o.r, "github:alice", mcqBase, ophHead)
			ophSettle(t, o.mcqFixture, o.r, seq, map[string]any{"pr_number": o.r.pr})
		}, ""},
		{"stopped before the result, other branch", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.gh.set(func() { o.gh.prs[o.r.pr].branch = "elsewhere" })
		}, ""},
		{"settled for another pull request", func(t *testing.T, o *ophFixture, pub *mcqRun) { settle(t, o, pub, 900) }, ""},
		{"publications unreadable", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, all: "*"}
		}, publicationReasonUndetermined},
		{"result unreadable", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, all: CategoryHumanLedPublicationSettled}
		}, publicationReasonUndetermined},
		{"branch unreadable", func(_ *testing.T, o *ophFixture, _ *mcqRun) {
			o.gh.set(func() { o.gh.prStatus = http.StatusForbidden })
		}, publicationReasonUndetermined},
	} {
		for _, wf := range []struct{ name, doc string }{{"gated", gated}, {"ungated", ungated}} {
			t.Run(tc.name+"/"+wf.name, func(t *testing.T) {
				o := newOPH(t, wf.doc)
				pub := o.seed("pub", "p1", []byte(ophSpec(ophAlice, "")))
				faAppend(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice",
					map[string]any{"repo": "X/Y", "branch": o.r.branch, "base_ref": mcqBase, "head_sha": ophHead, "commits": []string{ophHead}})
				tc.setup(t, o, pub)
				d := faFold(t, o.mcqFixture, o.r, ophHead)
				held := o.srv.AutoMergeHeld(context.Background(), o.runRow(o.r))
				if tc.want == "" {
					if !d.approved() || held != nil {
						t.Fatalf("fold = %s/%s (%s), auto-merge %v; want admitted", d.Result, d.Reason, d.Detail, held)
					}
					return
				}
				if tc.want == "refused" { // the gated run may be refused by the approval itself
					if d.approved() || held == nil {
						t.Fatalf("fold = %s/%s, auto-merge %v; want both refused", d.Result, d.Reason, held)
					}
					return
				}
				if d.approved() || d.Reason != tc.want {
					t.Fatalf("fold = %s/%s (%s), want %s", d.Result, d.Reason, d.Detail, tc.want)
				}
				if held == nil || !strings.Contains(held.Error(), tc.want) {
					t.Fatalf("auto-merge hold = %v, want %s", held, tc.want)
				}
			})
		}
	}
}

// TestOperatorPublicationHold_RowWithoutRepository: a row that names no
// repository is judged by its run's repository, so it cannot hold others.
func TestOperatorPublicationHold_RowWithoutRepository(t *testing.T) {
	for _, tc := range []struct {
		repo string
		held bool
	}{{"x/y", true}, {"other/repo", false}} {
		o := newOPH(t, string(faSpec(faCount1, "")))
		pub := o.seed("pub", "p1", nil)
		o.exec(`UPDATE runs SET repo = $1 WHERE id = $2`, tc.repo, pub.id)
		faAppend(t, o.mcqFixture, pub, CategoryHumanLedPublicationStarted, audit.ActorUser, "github:alice", map[string]any{})
		if d := faFold(t, o.mcqFixture, o.r, ophHead); d.approved() == tc.held {
			t.Errorf("repo %s: fold = %s/%s, want held %v", tc.repo, d.Result, d.Reason, tc.held)
		}
	}
}

// TestPublicationBinding_MalformedResult: a result that cannot be read in full
// never finishes an attempt, and a number it names binds even when its run has
// no started row.
func TestPublicationBinding_MalformedResult(t *testing.T) {
	const undetermined, bound = publicationReasonUndetermined, publicationReasonBoundElsewhere
	for _, tc := range []struct {
		name, repo string
		started    bool
		results    []string
		want       string
	}{
		{"finished", "x/y", true, []string{`{"publication_sequence":10,"outcome":"not_created"}`}, ""},
		{"second result names a row that is no attempt", "x/y", true, []string{
			`{"publication_sequence":10,"outcome":"not_created"}`, `{"publication_sequence":9,"outcome":"not_created"}`}, undetermined},
		{"one of two spellings is malformed", "x/y", true, []string{
			`{"PUBLICATION_SEQUENCE":"bad","publication_sequence":10,"outcome":"not_created"}`}, undetermined},
		{"null under another spelling", "x/y", true, []string{
			`{"PUBLICATION_SEQUENCE":null,"publication_sequence":10,"outcome":"not_created"}`}, undetermined},
		{"null number", "x/y", true, []string{`{"publication_sequence":10,"pr_number":null,"outcome":"not_created"}`}, undetermined},
		{"two spellings of the number", "x/y", true, []string{`{"publication_sequence":10,"PR_NUMBER":900,"pr_number":PR}`}, bound},
		{"two spellings of the number, reversed", "x/y", true, []string{`{"publication_sequence":10,"pr_number":900,"PR_NUMBER":PR}`}, bound},
		{"negative number", "x/y", true, []string{`{"publication_sequence":10,"pr_number":-1,"outcome":"not_created"}`}, undetermined},
		{"no started row, this number", "x/y", false, []string{`{"publication_sequence":10,"pr_number":PR}`}, bound},
		{"no started row, another number", "x/y", false, []string{`{"publication_sequence":10,"pr_number":900}`}, ""},
		{"no started row, another repository", "other/repo", false, []string{`{"publication_sequence":10,"pr_number":PR}`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOPH(t, string(faSpec(faCount1, "")))
			pub := o.seed("pub", "p1", nil)
			o.exec(`UPDATE runs SET repo = $1 WHERE id = $2`, tc.repo, pub.id)
			var rows []*audit.Entry
			if tc.started {
				rows = append(rows, &audit.Entry{Sequence: 10, Category: CategoryHumanLedPublicationStarted, RunID: &pub.id,
					Payload: []byte(`{"repo":"x/y","branch":"` + o.r.branch + `"}`)})
			}
			for i, r := range tc.results {
				rows = append(rows, &audit.Entry{Sequence: int64(11 + i), Category: CategoryHumanLedPublicationSettled, RunID: &pub.id,
					Payload: []byte(strings.Replace(r, "PR}", fmt.Sprintf("%d}", o.r.pr), 1))})
			}
			o.srv.cfg.AuditSequence = ophPages{rows: rows}
			if d := faFold(t, o.mcqFixture, o.r, ophHead); d.approved() != (tc.want == "") || (tc.want != "" && d.Reason != tc.want) {
				t.Fatalf("fold = %s/%s (%s), want %q", d.Result, d.Reason, d.Detail, tc.want)
			}
		})
	}
}

// TestPublicationBinding_MalformedStartedRow: a started row that cannot be
// read in full holds what it may concern and nothing it cannot.
func TestPublicationBinding_MalformedStartedRow(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		run           bool
		held          bool
	}{
		{"no run", `{"repo":"x/y","branch":"BRANCH"}`, false, true},
		{"no run, other repository", `{"repo":"other/repo","branch":"BRANCH"}`, false, false},
		{"no run and no repository", `{"branch":"BRANCH"}`, false, true},
		{"repository that is a path", `{"repo":"x/..","branch":"BRANCH"}`, true, true},
		{"repository with a query", `{"repo":"x/y?","branch":"BRANCH"}`, true, true},
		{"branch with a space", `{"repo":"x/y","branch":"BRANCH "}`, true, true},
		{"branch with two dots", `{"repo":"x/y","branch":"topic..fix"}`, true, true},
		{"branch ending in .lock", `{"repo":"x/y","branch":"topic.lock"}`, true, true},
		{"branch ending in a slash", `{"repo":"x/y","branch":"topic/"}`, true, true},
		{"another branch", `{"repo":"x/y","branch":"topic"}`, true, false},
		{"repository with a space", `{"repo":"x/y ","branch":"BRANCH"}`, true, true},
		{"result before its attempt", `{"repo":"x/y","branch":"BRANCH"}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOPH(t, string(faSpec(faCount1, "")))
			pub := o.seed("pub", "p1", nil)
			e := &audit.Entry{Sequence: 10, Category: CategoryHumanLedPublicationStarted,
				Payload: []byte(strings.Replace(tc.payload, "BRANCH", o.r.branch, 1))}
			if tc.run {
				e.RunID = &pub.id
			}
			early := &audit.Entry{Sequence: 9, Category: CategoryHumanLedPublicationSettled, RunID: &pub.id,
				Payload: []byte(`{"publication_sequence":10,"outcome":"not_created"}`)}
			o.srv.cfg.AuditSequence = ophPages{rows: []*audit.Entry{early, e}}
			if d := faFold(t, o.mcqFixture, o.r, ophHead); d.approved() == tc.held || (tc.held && d.Reason != publicationReasonUndetermined) {
				t.Fatalf("fold = %s/%s (%s), want held %v", d.Result, d.Reason, d.Detail, tc.held)
			}
		})
	}
}

// TestOperatorPublicationHold_InlineMerge crosses the merge endpoint: a held
// merge records and dispatches nothing, a declared one merges, and an ungated
// run cannot merge another run's publication.
func TestOperatorPublicationHold_InlineMerge(t *testing.T) {
	setup := func(t *testing.T, doc string) (*mqmWorld, *mqeMerger, *mcqRun) {
		w, m := newMQEWorld(t)
		r := w.seed("oph", ophHead, []byte(doc))
		w.gh.set(func() {
			w.gh.prs[r.pr].headRepo = "x/y"
			w.gh.compareBody = map[string]string{mcqBase + "..." + ophHead: `{"total_commits":2,"commits":[{"sha":"c1"},{"sha":"c2"}]}`}
		})
		w.gh.setPermission("alice", "admin", "admin")
		w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Author: ophBot, Reviews: []mcqReviewNode{faUser(1, "APPROVED", ophHead, "alice", 10)}})
		return w, m, r
	}
	t.Run("undeclared", func(t *testing.T) {
		w, m, r := setup(t, ophSpec(ophAlice, ""))
		resp := w.mergeRun(r)
		if resp.Code != http.StatusConflict {
			t.Fatalf("merge = %d %s, want 409", resp.Code, resp.Body.String())
		}
		if d := faeRefusal(t, resp.Body.Bytes()); d["reason"] != publicationReasonUndeclared || d["next_step"] != "" {
			t.Fatalf("details = %v", d)
		}
		w.requireNothingRecorded(r, m)
	})
	t.Run("declared", func(t *testing.T) {
		w, _, r := setup(t, ophSpec(ophAlice, ""))
		seq := ophPublish(t, w.mcqFixture, r, "github:alice", mcqBase, ophC1, ophHead)
		ophVouch(t, w.mcqFixture, r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
		if resp := w.mergeRun(r); resp.Code != http.StatusOK {
			t.Fatalf("merge = %d %s, want 200", resp.Code, resp.Body.String())
		}
		rows := w.rows(r, CategoryMergeQueueAuthorized)
		if len(rows) != 1 || w.payload(rows[0])["voucher_exception"] != true {
			t.Fatalf("authorization rows = %d, want one recording the voucher exception", len(rows))
		}
	})
	t.Run("ungated run, published elsewhere", func(t *testing.T) {
		w, m, r := setup(t, strings.Split(string(faSpec(faCount1, "")), "        gates:\n")[0])
		pub := w.seed("pub", "p1", []byte(ophSpec(ophAlice, "")))
		seq := ophPublish(t, w.mcqFixture, pub, "github:alice", mcqBase, "p1")
		ophSettle(t, w.mcqFixture, pub, seq, map[string]any{"pr_number": r.pr})
		resp := w.mergeRun(r)
		if resp.Code != http.StatusConflict {
			t.Fatalf("merge = %d %s, want 409", resp.Code, resp.Body.String())
		}
		if d := faeRefusal(t, resp.Body.Bytes()); d["reason"] != publicationReasonBoundElsewhere {
			t.Fatalf("details = %v", d)
		}
		w.requireNothingRecorded(r, m)
	})
	t.Run("ungated run, one failed read", func(t *testing.T) {
		w, m, r := setup(t, strings.Split(string(faSpec(faCount1, "")), "        gates:\n")[0])
		once := 1
		w.srv.cfg.AuditRepo = ophFailAudit{Repository: w.srv.cfg.AuditRepo, all: "*", failures: &once}
		resp := w.mergeRun(r)
		if resp.Code != http.StatusConflict || once != 0 {
			t.Fatalf("merge = %d %s (failures left %d), want 409: a later success must not replace the failed read", resp.Code, resp.Body.String(), once)
		}
		if d := faeRefusal(t, resp.Body.Bytes()); d["reason"] != publicationReasonUndetermined || d["next_step"] != forgeApprovalNextRetryAfter {
			t.Fatalf("details = %v", d)
		}
		w.requireNothingRecorded(r, m)
	})
}

// TestOperatorPublicationHold_QueueYieldsAtOnce: a hold waiting cannot clear
// does not keep the head of the line for the approval window.
func TestOperatorPublicationHold_QueueYieldsAtOnce(t *testing.T) {
	for _, tc := range []struct {
		reason    string
		yield     string
		immediate bool
	}{
		{publicationReasonBoundElsewhere, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonQuorumUnsupported, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonBaseChanged, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonUndeclared, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonRepoMismatch, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonNotRequested, mergeQueueYieldOperatorPublicationHeld, true},
		{publicationReasonUndetermined, mergeCandidateQueueReasonForgeApprovalUndetermined, false},
	} {
		h := publicationHold{reason: tc.reason, detail: "d", retryable: !tc.immediate}
		y, immediate := mergeOnPassFoldYield(h.apply(forgeApprovalDecision{Result: forgeApprovalApproved}))
		if y.Reason != tc.yield || immediate != tc.immediate {
			t.Errorf("%s: yield %s immediate=%v, want %s immediate=%v", tc.reason, y.Reason, immediate, tc.yield, tc.immediate)
		}
	}
}

// TestOperatorPublicationHold_MergeOnPass crosses the queue: an undeclared
// publication yields with nothing merged.
func TestOperatorPublicationHold_MergeOnPass(t *testing.T) {
	w := newMQELineWorld(t)
	r := w.seed("oph", ophHead, []byte(ophSpec(ophAlice, "")))
	w.gh.set(func() { w.gh.prs[r.pr].headRepo = "x/y" })
	w.gh.setPermission("alice", "admin", "admin")
	w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Author: ophBot, Reviews: []mcqReviewNode{faUser(1, "APPROVED", ophHead, "alice", 10)}})
	w.mqpHeldIntent(r, ophHead, false)
	w.pumpBase(r)
	w.srv.bgMergeQueuePump.Wait()
	w.requirePuts()
	if e := w.active(r); e.YieldedAt == nil || e.YieldReason != mergeQueueYieldOperatorPublicationHeld {
		t.Fatalf("entry = %s yielded_at=%v reason %q, want yielded %s", e.State, e.YieldedAt, e.YieldReason, mergeQueueYieldOperatorPublicationHeld)
	}
}

// TestOperatorPublicationHold_QueueNeedsARequestForThisHead: a declared and
// approved publication leaves the queue only for a head a caller asked for.
func TestOperatorPublicationHold_QueueNeedsARequestForThisHead(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind audit.ActorKind
		head string
		want string
	}{
		{"requested", audit.ActorUser, ophHead, ""},
		{"requested for an older head", audit.ActorUser, ophC1, publicationReasonNotRequested},
		{"re-entered by the system", audit.ActorSystem, ophHead, publicationReasonNotRequested},
		{"no request", "", "", publicationReasonNotRequested},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOPH(t, ophSpec(ophAlice, ""))
			o.publishAll(t)
			e := mergequeue.Entry{RunID: o.r.id, BaseRef: mcqBase}
			if tc.head != "" {
				faAppend(t, o.mcqFixture, o.r, CategoryMergeQueueEntered, tc.kind, "github:ops",
					map[string]any{"base_ref": mcqBase, "anchored_head_sha": tc.head, "verdict": "ship"})
				e.MergeIntentSequence = ophLast(t, o.mcqFixture, o.r, CategoryMergeQueueEntered).Sequence
			}
			d := faFold(t, o.mcqFixture, o.r, ophHead)
			if !d.approved() {
				t.Fatalf("fold = %s/%s, want approved", d.Result, d.Reason)
			}
			got := o.srv.publicationQueueFold(context.Background(), o.runRow(o.r), e, d, ophHead)
			if got.approved() != (tc.want == "") || (tc.want != "" && got.Reason != tc.want) {
				t.Fatalf("queue fold = %s/%s, want %q", got.Result, got.Reason, tc.want)
			}
			// The same queue state holds back no ordinary pull request.
			o.snapshot(mcqActor{Typename: "User", Login: "dana", ID: 5}, "alice")
			d = faFold(t, o.mcqFixture, o.r, ophHead)
			if got := o.srv.publicationQueueFold(context.Background(), o.runRow(o.r), e, d, ophHead); !got.approved() {
				t.Fatalf("person-opened: queue fold = %s/%s, want approved", got.Result, got.Reason)
			}
		})
	}
}

// TestOperatorPublicationHold_QueueUnrequestedHeadYields crosses the queue: a
// declared, approved head merges when requested, and yields and stays yielded
// when the request named an older one.
func TestOperatorPublicationHold_QueueUnrequestedHeadYields(t *testing.T) {
	for _, requested := range []string{ophHead, ophC1} {
		t.Run(requested, func(t *testing.T) {
			w := newMQELineWorld(t)
			r := w.seed("oph", ophHead, []byte(ophSpec(ophAlice, "")))
			w.gh.set(func() {
				w.gh.prs[r.pr].headRepo = "x/y"
				w.gh.compareBody = map[string]string{mcqBase + "..." + ophHead: `{"total_commits":2,"commits":[{"sha":"c1"},{"sha":"c2"}]}`}
			})
			w.gh.setPermission("alice", "admin", "admin")
			w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Author: ophBot, Reviews: []mcqReviewNode{faUser(1, "APPROVED", ophHead, "alice", 10)}})
			seq := ophPublish(t, w.mcqFixture, r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, w.mcqFixture, r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
			w.mqeRebased(r, "pre", ophHead, ophHead, false)
			w.mqePassed(r, ophHead)
			faAppend(t, w.mcqFixture, r, CategoryMergeQueueEntered, audit.ActorUser, "github:ops",
				map[string]any{"base_ref": mcqBase, "anchored_head_sha": requested, "verdict": "ship", "credential_kind": "static"})
			intent := ophLast(t, w.mcqFixture, r, CategoryMergeQueueEntered)
			if _, err := w.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: r.id, BaseRef: mcqBase, HeadSHA: ophHead,
				MergeIntent: true, IntentSequence: intent.Sequence}); err != nil {
				t.Fatal(err)
			}
			w.pumpBase(r)
			w.srv.bgMergeQueuePump.Wait()
			if requested == ophHead {
				w.requirePuts(ophHead)
				rows := w.rows(r, CategoryMergeVerdictRecorded)
				if len(rows) != 1 || w.payload(rows[0])["credential_kind"] != "static" {
					t.Fatalf("verdict rows = %d, want one naming the requester's credential", len(rows))
				}
				return
			}
			w.requirePuts()
			e := w.active(r)
			if e.YieldedAt == nil || e.YieldReason != mergeQueueYieldOperatorPublicationHeld {
				t.Fatalf("entry = %s reason %q, want yielded %s", e.State, e.YieldReason, mergeQueueYieldOperatorPublicationHeld)
			}
			if got := w.srv.reprobeMergeQueueYield(context.Background(), e, true); got != reprobeUnchanged {
				t.Fatalf("re-probe = %v, want unchanged", got)
			}
		})
	}
}

// TestOperatorPublicationHold_AgentRequest: an agent credential may ask for
// the merge of a declared publication, but supplies no approval, and the
// verdict row names its credential.
func TestOperatorPublicationHold_AgentRequest(t *testing.T) {
	agent := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: operatorrole.TokenSubjectPrefix + "driver", TokenID: "tok-driver", AuthMethod: "static", Scopes: []string{"write:approvals"}}))
	}
	for _, tc := range []struct {
		name    string
		reviews []mcqReviewNode
		code    int
	}{
		{"no approval", nil, http.StatusConflict},
		{"approval of an older head", []mcqReviewNode{faUser(1, "APPROVED", ophC1, "alice", 10)}, http.StatusConflict},
		{"approval by someone not listed", []mcqReviewNode{faUser(1, "APPROVED", ophHead, "mallory", 66)}, http.StatusConflict},
		{"listed person approved this head", []mcqReviewNode{faUser(1, "APPROVED", ophHead, "alice", 10)}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, m := newMQEWorld(t)
			r := w.seed("oph", ophHead, []byte(ophSpec(ophAlice, "")))
			w.gh.set(func() {
				w.gh.prs[r.pr].headRepo = "x/y"
				w.gh.compareBody = map[string]string{mcqBase + "..." + ophHead: `{"total_commits":2,"commits":[{"sha":"c1"},{"sha":"c2"}]}`}
			})
			for _, u := range []string{"alice", "mallory"} {
				w.gh.setPermission(u, "admin", "admin")
			}
			w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Author: ophBot, Reviews: tc.reviews})
			seq := ophPublish(t, w.mcqFixture, r, "github:alice", mcqBase, ophC1, ophHead)
			ophVouch(t, w.mcqFixture, r, audit.ActorUser, "github:alice", seq, ophC1, ophHead)
			resp := postMergeRun(t, w.srv, r.id, mergeRunRequest{Verdict: "ship"}, agent)
			if resp.Code != tc.code {
				t.Fatalf("merge = %d %s, want %d", resp.Code, resp.Body.String(), tc.code)
			}
			if tc.code != http.StatusOK {
				w.requireNothingRecorded(r, m)
				return
			}
			rows := w.rows(r, CategoryMergeVerdictRecorded)
			if len(rows) != 1 || w.payload(rows[0])["credential_kind"] != "static" || *rows[0].ActorSubject != operatorrole.TokenSubjectPrefix+"driver" {
				t.Fatalf("verdict rows = %d, want one naming the agent and its credential", len(rows))
			}
		})
	}
}

// TestAutoMergeHeld_RetriesAndReadsItsOwnTarget: one failed read does not hold
// an ordinary run, a lasting one does, and the pull request read is the one
// auto-merge would merge.
func TestAutoMergeHeld_RetriesAndReadsItsOwnTarget(t *testing.T) {
	o := newOPH(t, string(faSpec(faCount1, "")))
	for failures, held := range map[int]bool{2: false, 3: true} {
		left := failures
		o.srv.cfg.AuditRepo = ophFailAudit{Repository: o.audit, all: CategoryHumanLedPublicationStarted, failures: &left}
		if err := o.srv.AutoMergeHeld(context.Background(), o.runRow(o.r)); (err != nil) != held {
			t.Errorf("%d failed reads: held = %v, want %v", failures, err, held)
		}
	}
	o.srv.cfg.AuditRepo = o.audit
	pub := o.seed("pub", "p1", nil)
	seq := ophPublish(t, o.mcqFixture, pub, "github:alice", mcqBase, "p1")
	ophSettle(t, o.mcqFixture, pub, seq, map[string]any{"pr_number": o.r.pr})
	o.exec(`UPDATE runs SET pull_request_url = replace(pull_request_url, '/x/y/', '/x/z/') WHERE id = $1`, o.r.id)
	if err := o.srv.AutoMergeHeld(context.Background(), o.runRow(o.r)); err == nil || !strings.Contains(err.Error(), publicationReasonRepoMismatch) {
		t.Fatalf("held = %v, want %s", err, publicationReasonRepoMismatch)
	}
	// Auto-merge reads only the number, so the link holds without a publication.
	o.srv.cfg.AuditSequence = ophPages{}
	if err := o.srv.AutoMergeHeld(context.Background(), o.runRow(o.r)); err == nil || !strings.Contains(err.Error(), publicationReasonRepoMismatch) {
		t.Fatalf("held = %v without a publication, want %s", err, publicationReasonRepoMismatch)
	}
	// The run says why: one row for the failed reads, one for the link, which
	// held twice.
	rows, err := o.audit.ListForRunByCategory(context.Background(), o.r.id, CategoryAutoMergeHeld)
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d %s rows, %v; want 2", len(rows), CategoryAutoMergeHeld, err)
	}
	var p map[string]string
	if err := json.Unmarshal(ophLast(t, o.mcqFixture, o.r, CategoryAutoMergeHeld).Payload, &p); err != nil ||
		p["reason"] != publicationReasonRepoMismatch || p["detail"] == "" || !strings.Contains(p["next_step"], "start a new run") {
		t.Fatalf("last row = %v, %v", p, err)
	}
}

// TestPublicationByPerson_Login pins the login syntax: GitHub's own, with the
// short code of an enterprise-managed account.
func TestPublicationByPerson_Login(t *testing.T) {
	kind := audit.ActorUser
	for login, want := range map[string]bool{
		"alice": true, "a": true, "Al-ice-9": true, "octo-cat_acme": true, strings.Repeat("a", 39): true,
		"": false, "-alice": false, "alice-": false, "al--ice": false, "alice_": false, "_acme": false, "a_b_c": false,
		"x[bot]": false, "alice ": false, "alice\n": false, strings.Repeat("a", 40): false, "Ghost": false,
	} {
		subject := "github:" + login
		if got := publicationByPerson(&audit.Entry{ActorKind: &kind, ActorSubject: &subject}); got != want {
			t.Errorf("%q: person = %v, want %v", login, got, want)
		}
	}
}

// TestPublicationBinding_PullRequestNumber: the link is read as the mergers
// read it, and one they refuse holds.
func TestPublicationBinding_PullRequestNumber(t *testing.T) {
	id, other := uuid.New(), uuid.New()
	s := &Server{cfg: Config{AuditSequence: ophPages{rows: []*audit.Entry{
		{Sequence: 10, Category: CategoryHumanLedPublicationStarted, RunID: &other, Payload: []byte(`{"repo":"x/y","branch":"b"}`)},
		{Sequence: 11, Category: CategoryHumanLedPublicationSettled, RunID: &other, Payload: []byte(`{"publication_sequence":10,"pr_number":42}`)},
	}}}}
	for url, want := range map[string]string{
		"https://github.com/x/y/pull/42":    publicationReasonBoundElsewhere,
		"https://github.com/x/y/pull/42 ":   publicationReasonRepoMismatch,
		"https://github.com/x/y/pull/4 2":   publicationReasonRepoMismatch,
		"https://github.com/x/z/pull/43":    publicationReasonRepoMismatch,
		"https://other.example/x/y/pull/43": publicationReasonRepoMismatch,
		"https://github.com/x/y/pull/43":    "",
	} {
		got := ""
		if h := s.publicationBindingHold(context.Background(), &run.Run{ID: id, Repo: "x/y", PullRequestURL: &url}); h != nil {
			got = h.reason
		}
		if got != want {
			t.Errorf("%q: hold %q, want %q", url, got, want)
		}
	}
}

// TestOperatorPublicationHold_AdmissionVetoLegReadsNoPublication: the leg
// reads only the veto, so it asks the publication records nothing.
func TestOperatorPublicationHold_AdmissionVetoLegReadsNoPublication(t *testing.T) {
	o := newOPH(t, ophSpec(ophAlice, ""))
	q := &ophSequence{err: errors.New("unused")}
	o.srv.cfg.AuditSequence = q
	code, _, err := o.srv.mergeQueueAdmissionVetoLeg(context.Background(), o.runRow(o.r), ophHead)
	if code != "" || err != nil || q.reads != 0 || o.gh.compareCalls != 0 {
		t.Fatalf("leg = %q, %v; publication reads %d, commit reads %d; want none", code, err, q.reads, o.gh.compareCalls)
	}
}

// TestVouchCommit_CannotClaimPublication: the public vouch route never writes
// the key that ties a vouch to a publication, in the row it records.
func TestVouchCommit_CannotClaimPublication(t *testing.T) {
	s, au, runID := seedVouchServer(t)
	w := postVouchCommitRaw(t, s, runID, []byte(`{"sha":"`+vouchedSHA+`","reason":"r","publication_sequence":7}`), withVouchOperator)
	a := vouchAudit(au)
	if (w.Code == http.StatusOK) != (a != nil) {
		t.Fatalf("status %d with row %v", w.Code, a)
	}
	if a != nil && strings.Contains(string(a.Payload), vouchPublicationSequenceField) {
		t.Fatalf("the vouch row carries %s: %s", vouchPublicationSequenceField, a.Payload)
	}
}

// TestDeclaredPublicationCommits_VouchFollowsPublication: a vouch recorded
// before the publication it names does not count.
func TestDeclaredPublicationCommits_VouchFollowsPublication(t *testing.T) {
	user, alice := audit.ActorUser, "github:alice"
	pub := &audit.Entry{Sequence: 10, ActorKind: &user, ActorSubject: &alice,
		Payload: []byte(`{"repo":"x/y","branch":"b","base_ref":"main","head_sha":"c1","commits":["c1"]}`)}
	for _, tc := range []struct {
		seq  int64
		want bool
	}{{11, true}, {9, false}} {
		v := &audit.Entry{Sequence: tc.seq, ActorKind: &user, ActorSubject: &alice, Payload: []byte(`{"vouched_sha":"c1","publication_sequence":10}`)}
		declared, heads, otherBase := declaredPublicationCommits([]*audit.Entry{pub}, []*audit.Entry{v}, "x/y", "b", "main")
		if declared["c1"] != tc.want || heads["c1"] != tc.want || otherBase {
			t.Errorf("vouch at %d: declared=%v heads=%v otherBase=%v, want %v", tc.seq, declared, heads, otherBase, tc.want)
		}
	}
}

// TestOperatorPublicationShape_RepositoryWorkflows pins which of this
// repository's own workflows the hold covers.
func TestOperatorPublicationShape_RepositoryWorkflows(t *testing.T) {
	raw, err := os.ReadFile("../../../.fishhawk/workflows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := spec.ParseBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	for name, wf := range parsed.Workflows {
		if got, want := operatorPublicationShape(&wf), name == "human_led_change"; got != want {
			t.Errorf("%s: in the hold's scope = %v, want %v", name, got, want)
		}
	}
	if operatorPublicationShape(nil) {
		t.Error("a nil workflow is inside the hold")
	}
}

func TestServerNew_WiresAutoMergeHold(t *testing.T) {
	o := &orchestrator.Orchestrator{}
	s := New(Config{Addr: "127.0.0.1:0", Orchestrator: o})
	if o.AutoMergeHold != s {
		t.Fatalf("Orchestrator.AutoMergeHold = %v, want the *Server", o.AutoMergeHold)
	}
	link := "https://github.com/x/y/pull/1"
	if err := s.AutoMergeHeld(context.Background(), &run.Run{ID: uuid.New(), Repo: "x/y", PullRequestURL: &link}); err == nil || !strings.Contains(err.Error(), "no audit repository") {
		t.Fatalf("held = %v, want the missing audit repository to hold", err)
	}
}
