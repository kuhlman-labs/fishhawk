package issuecomment

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Channel is the notification-delivery seam introduced by ADR-015 (#79)
// option B: the externally-invoked notification surface, abstracted away
// from any single delivery medium. The method set is exactly the public
// comment-back surface the server and webhook dispatcher invoke today —
// every live surface in docs/issue-comment-surfaces.md (sticky status,
// plan-on-issue, CI-retry, budget alert, slash-command replies,
// run-rejected) plus the nil-safe ArtifactListerWired wiring introspector.
//
// The (audit category, kind) taxonomy documented in
// docs/issue-comment-surfaces.md is the routing key: a channel decides
// what to deliver (and how to dedup) from that taxonomy. In v0 the only
// channel is the GitHub-comment channel — *Notifier — so every Notify*
// call reaches the identical code path it did before the abstraction
// existed. A future Slack adapter (v0.x) is a new Channel appended to the
// Router with no change to this core (ADR-015 done-means #2).
type Channel interface {
	// NotifyStatusUpdateForRun rebuilds and edits the run's living-anchor
	// status comment and fires any page-class pings the new audit state
	// crossed (E20.4 / #330, anchor redrive #1054).
	NotifyStatusUpdateForRun(ctx context.Context, runID uuid.UUID) error
	// NotifyPageClassForRun fires any page-class pings the current audit
	// state crossed WITHOUT rebuilding the anchor — the pings-only immediate
	// sibling invoked at each batched page-class append site so a page posts
	// within the event's own window instead of the next transition (#1786).
	NotifyPageClassForRun(ctx context.Context, runID uuid.UUID) error
	// NotifyPlanReady fires the plan-ready hook after the plan stage
	// transitions terminally (#234); in the living-anchor world it routes
	// to the same anchor rebuild as every other transition.
	NotifyPlanReady(ctx context.Context, runID uuid.UUID, planStage *run.Stage, planArtifact *plan.Plan) error
	// NotifyCIRetry posts the CI-failure auto-retry comment (#279 / E16).
	NotifyCIRetry(ctx context.Context, runID uuid.UUID, parentRunID uuid.UUID, checkName string, attempt, max int) error
	// NotifyBudgetAlert posts the advisory periodic-budget warning comment
	// (ADR-030 / #688). posted reports whether a comment actually landed,
	// driving the cross-run budget_alert_sent dedup marker (#758).
	NotifyBudgetAlert(ctx context.Context, runID uuid.UUID, p BudgetAlertPayload) (posted bool, err error)
	// NotifySlashApprovalReply posts a reply to a /fishhawk approve|reject
	// command (#238).
	NotifySlashApprovalReply(ctx context.Context, p SlashApprovalReply) error
	// NotifyRunRejected posts the missing-plan-reviewer refusal comment
	// (#577 / #599) before any run row exists.
	NotifyRunRejected(ctx context.Context, repo string, scope forge.CredentialScope, issueNumber int, workflowID, stageID string) error
	// NotifyRunNotApplicable posts the applies_to routing-refusal comment
	// (E53.10 / #2361) before any run row exists.
	NotifyRunNotApplicable(ctx context.Context, repo string, scope forge.CredentialScope, issueNumber int, workflowID, message string) error
	// ArtifactListerWired reports whether this channel renders the living
	// anchor's plan section (the #1069 constructor-seam introspector). It
	// posts nothing; non-GitHub channels return false.
	ArtifactListerWired() bool
}

// Router is the notification core: it holds a set of channels and
// implements Channel itself by fanning every call out to each registered
// channel. It is the single point a future Slack adapter plugs into — add
// the adapter to the channel set and every Notify* surface reaches it with
// no change to the call sites or to the existing GitHub-comment channel
// (ADR-015 #79 option B).
//
// In v0 the Router wraps exactly one channel — the GitHub-comment
// *Notifier — so fan-out is a pass-through and there is no behavior
// change relative to calling the Notifier directly.
//
// Nil-safe to match the existing Notifier posture: a nil *Router and any
// nil channel entry are skipped, so call sites need no nil checks.
type Router struct {
	channels []Channel
}

// NewRouter returns a Router fanning out to the given channels (in order).
// nil entries are retained but skipped at dispatch time, so callers can
// pass issuecomment.New(...)'s result without nil-checking it.
func NewRouter(channels ...Channel) *Router {
	return &Router{channels: channels}
}

// each calls fn for every non-nil channel, joining the returned errors.
// Nil receiver / nil entries are skipped so the Router degrades to a
// no-op exactly like a nil *Notifier would.
func (r *Router) each(fn func(Channel) error) error {
	if r == nil {
		return nil
	}
	var errs []error
	for _, c := range r.channels {
		if c == nil {
			continue
		}
		if err := fn(c); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// NotifyStatusUpdateForRun fans the anchor rebuild out to every channel.
func (r *Router) NotifyStatusUpdateForRun(ctx context.Context, runID uuid.UUID) error {
	return r.each(func(c Channel) error { return c.NotifyStatusUpdateForRun(ctx, runID) })
}

// NotifyPageClassForRun fans the pings-only immediate hook out to every channel.
func (r *Router) NotifyPageClassForRun(ctx context.Context, runID uuid.UUID) error {
	return r.each(func(c Channel) error { return c.NotifyPageClassForRun(ctx, runID) })
}

// NotifyPlanReady fans the plan-ready hook out to every channel.
func (r *Router) NotifyPlanReady(ctx context.Context, runID uuid.UUID, planStage *run.Stage, planArtifact *plan.Plan) error {
	return r.each(func(c Channel) error { return c.NotifyPlanReady(ctx, runID, planStage, planArtifact) })
}

// NotifyCIRetry fans the CI-retry comment out to every channel.
func (r *Router) NotifyCIRetry(ctx context.Context, runID uuid.UUID, parentRunID uuid.UUID, checkName string, attempt, max int) error {
	return r.each(func(c Channel) error { return c.NotifyCIRetry(ctx, runID, parentRunID, checkName, attempt, max) })
}

// NotifyBudgetAlert fans the budget-alert comment out to every channel.
// posted is the OR across channels (true if ANY channel posted) and the
// error is the joined per-channel error. For v0's single GitHub channel
// the OR is the channel's own value, so the #758 cross-run dedup marker
// keys identically to the pre-abstraction path. Per-channel dedup for
// multiple channels (so a Slack post doesn't suppress a GitHub post, and
// vice versa) is a deferred v0.x concern to design when the Slack adapter
// lands — see ADR-015 (#79).
func (r *Router) NotifyBudgetAlert(ctx context.Context, runID uuid.UUID, p BudgetAlertPayload) (posted bool, err error) {
	if r == nil {
		return false, nil
	}
	var errs []error
	for _, c := range r.channels {
		if c == nil {
			continue
		}
		cposted, perr := c.NotifyBudgetAlert(ctx, runID, p)
		if cposted {
			posted = true
		}
		if perr != nil {
			errs = append(errs, perr)
		}
	}
	return posted, errors.Join(errs...)
}

// NotifySlashApprovalReply fans the slash-command reply out to every channel.
func (r *Router) NotifySlashApprovalReply(ctx context.Context, p SlashApprovalReply) error {
	return r.each(func(c Channel) error { return c.NotifySlashApprovalReply(ctx, p) })
}

// NotifyRunRejected fans the run-rejected refusal comment out to every channel.
func (r *Router) NotifyRunRejected(ctx context.Context, repo string, scope forge.CredentialScope, issueNumber int, workflowID, stageID string) error {
	return r.each(func(c Channel) error {
		return c.NotifyRunRejected(ctx, repo, scope, issueNumber, workflowID, stageID)
	})
}

// NotifyRunNotApplicable fans the applies_to routing-refusal comment out to
// every channel.
func (r *Router) NotifyRunNotApplicable(ctx context.Context, repo string, scope forge.CredentialScope, issueNumber int, workflowID, message string) error {
	return r.each(func(c Channel) error {
		return c.NotifyRunNotApplicable(ctx, repo, scope, issueNumber, workflowID, message)
	})
}

// ArtifactListerWired reports whether ANY channel renders the living
// anchor's plan section (OR across channels). Posts nothing.
func (r *Router) ArtifactListerWired() bool {
	if r == nil {
		return false
	}
	for _, c := range r.channels {
		if c == nil {
			continue
		}
		if c.ArtifactListerWired() {
			return true
		}
	}
	return false
}

// RepositoryPage is one run-less page: a ROOT crew escalation anchored on a
// repository and addressed to the sitting captain (ADR-151 D10, #5769). It
// carries no run, so a pager chains its delivery rows on the account's
// GLOBAL chain partition.
type RepositoryPage struct {
	// AccountID is the tenant account partition the escalation chained in;
	// nil selects the untenanted partition.
	AccountID *uuid.UUID
	// Repository is the escalation's repository anchor (`owner/name`).
	Repository string
	// SourceSequence is the escalation's crew_message_sent sequence: the
	// page's dedup key and its `global:<source_sequence>` delivery id.
	SourceSequence int64
	// Event is the page-class kind token (crew_escalation_sent).
	Event string
	// CaptainSubject is the sitting captain the page addresses.
	CaptainSubject string
	// Decision is the one-line ask. It deliberately omits the repository:
	// renderers append `on <repository>`, so it is named exactly once.
	Decision   string
	OccurredAt time.Time
}

// RepositoryPageResult reports what a RepositoryPage committed. Sinks names
// the sink kinds the page was handed to (empty unless it was enqueued);
// ClaimSequences are the audit sequences of the push_notification_sent claim
// rows the page appended — present on success AND on a queue-full drop,
// because the claim row is committed before the enqueue is attempted.
type RepositoryPageResult struct {
	Sinks          []string
	ClaimSequences []int64
}

var (
	// ErrRepositoryPageClaimFailed reports that the claim row could not be
	// appended, so NOTHING was sent (fail toward silence) and nothing was committed.
	ErrRepositoryPageClaimFailed = errors.New("repository page: claim row append failed; nothing sent")
	// ErrRepositoryPageQueueFull reports that the claim row was committed,
	// then the dispatcher queue was full and the page was dropped; a
	// push_notification_failed row (sink "*", queue_full) records the drop.
	// The result still carries the committed claim sequence.
	ErrRepositoryPageQueueFull = errors.New("repository page: claimed, then dropped on a full dispatcher queue")
)

// RepositoryPager is the OPTIONAL run-less page seam (#5769). It is kept
// separate from Channel, so no existing Channel implementation changes: a
// channel opts in by implementing it, and the Router fans out only to the
// channels that do. The push channel implements it; the GitHub-comment
// *Notifier deliberately does not — a repository anchor has no issue thread
// to post on.
type RepositoryPager interface {
	// RepositoryPageSinks names the sink kinds a page would reach; empty
	// means no page channel is configured.
	RepositoryPageSinks() []string
	// PageRepository hands p to the channel. It returns the committed result
	// or a typed error (ErrRepositoryPageClaimFailed /
	// ErrRepositoryPageQueueFull), never an always-nil error.
	PageRepository(ctx context.Context, p RepositoryPage) (RepositoryPageResult, error)
}

// pagers returns the non-nil channels that implement RepositoryPager.
func (r *Router) pagers() []RepositoryPager {
	if r == nil {
		return nil
	}
	var out []RepositoryPager
	for _, c := range r.channels {
		if c == nil {
			continue
		}
		if p, ok := c.(RepositoryPager); ok {
			out = append(out, p)
		}
	}
	return out
}

// RepositoryPageSinks is the sorted, de-duplicated union of the sink kinds
// across the Router's RepositoryPager channels. nil for a nil Router or a
// Router with no pager.
func (r *Router) RepositoryPageSinks() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, p := range r.pagers() {
		for _, s := range p.RepositoryPageSinks() {
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// PageRepository fans p out to the RepositoryPager channels only. The
// result's Sinks are the union over pagers that returned nil; its
// ClaimSequences are the union over EVERY pager's committed claims — a
// queue-full pager's claim sequence is propagated beside its
// ErrRepositoryPageQueueFull, so the caller can cite the committed claim.
// The error joins every pager's failure (errors.Is sees each sentinel). A
// nil Router, or one without a pager, returns a zero result and nil.
func (r *Router) PageRepository(ctx context.Context, p RepositoryPage) (RepositoryPageResult, error) {
	var (
		out  RepositoryPageResult
		errs []error
		seen = map[string]struct{}{}
	)
	for _, pg := range r.pagers() {
		res, err := pg.PageRepository(ctx, p)
		out.ClaimSequences = append(out.ClaimSequences, res.ClaimSequences...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, s := range res.Sinks {
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out.Sinks = append(out.Sinks, s)
		}
	}
	sort.Strings(out.Sinks)
	return out, errors.Join(errs...)
}

// Compile-time assertions: both the GitHub-comment channel and the Router
// satisfy Channel; the Router and the push channel satisfy RepositoryPager.
var (
	_ Channel         = (*Notifier)(nil)
	_ Channel         = (*Router)(nil)
	_ RepositoryPager = (*Router)(nil)
	_ RepositoryPager = (*PushChannel)(nil)
)
