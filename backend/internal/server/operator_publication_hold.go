package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// The ADR-180 operator-publication merge hold (#5444). It is the reader half:
// operator_publication.go writes the rows it judges.
//
// The hold runs after the ADR-112 fold and only on a decision that would admit
// the merge, so it can turn "approved" into a refusal and never the reverse.
// It has two rules:
//
//   - Binding (ADR-180 point 5, last sentence): a pull request another run
//     published merges only through that run. It is judged for EVERY run, from
//     the audit log. A repository with no publication costs no forge read.
//   - Declared commits (points 5 and 6): for a run whose workflow has the
//     publication shape and whose pull request was not opened by a person,
//     every commit between the base branch and the head was declared and
//     vouched by one publication of this run, or is a clean recorded advance
//     from a declared head.
//
// A failed or incomplete read holds the merge under both rules.
//
// Two limits remain. The forge pins only the head of a merge, so a pull
// request retargeted after the hold read its base is not caught here. And the
// binding compares repository names, so it does not follow a rename.

const (
	// CategoryHumanLedPublicationStarted records the intent to publish an
	// operator's branch, before any vouch and before the forge is asked for a
	// pull request (ADR-180 point 4). Payload: operatorPublicationStarted.
	CategoryHumanLedPublicationStarted = "human_led_publication_started"
	// CategoryHumanLedPublicationSettled records how that attempt ended.
	// Payload: operatorPublicationSettled.
	CategoryHumanLedPublicationSettled = "human_led_publication_settled"
	// vouchPublicationSequenceField is the operator_commit_vouched payload
	// key that names the publication a vouch belongs to: the sequence of its
	// human_led_publication_started row. A vouch without it was recorded some
	// other way and does not satisfy the hold.
	vouchPublicationSequenceField = "publication_sequence"
)

// CategoryAutoMergeHeld records, once per reason in a row, that the hold kept a
// run from forge auto-merge. The review stage stays dispatched, so without the
// row nothing on the run says why. Operator-visible: it renders on the run's
// issue timeline with its next step.
const CategoryAutoMergeHeld = "auto_merge_held"

// Machine reasons the hold adds to 409 forge_approval_required. Only the
// undetermined one names a next step (retry_after): a retry alone clears none
// of the others.
const (
	publicationReasonUndetermined      = "publication_undetermined"
	publicationReasonBoundElsewhere    = "publication_bound_to_another_run"
	publicationReasonQuorumUnsupported = "publication_quorum_unsupported"
	publicationReasonBaseChanged       = "publication_base_changed"
	publicationReasonUndeclared        = "publication_commit_undeclared"
	publicationReasonRepoMismatch      = "publication_repository_mismatch"
	publicationReasonNotRequested      = "publication_merge_not_requested"
)

// operatorPublicationStarted is the human_led_publication_started payload the
// hold reads. The row's actor is the publishing operator.
type operatorPublicationStarted struct {
	Repo    string   `json:"repo"`
	Branch  string   `json:"branch"`
	BaseRef string   `json:"base_ref"`
	HeadSHA string   `json:"head_sha"`
	Commits []string `json:"commits"`
}

// operatorPublicationSettled is the human_led_publication_settled payload the
// hold reads. It settles exactly one attempt: Publication is the sequence of
// that attempt's started row, on the same run. The attempt counts as finished
// only when PRNumber names its pull request, or when Outcome is
// publicationOutcomeNotCreated because the forge is known to hold none. In any
// other case a pull request may exist and the attempt stays unfinished.
type operatorPublicationSettled struct {
	Publication int64  `json:"publication_sequence"`
	PRNumber    int    `json:"pr_number"`
	Outcome     string `json:"outcome"`
}

const publicationOutcomeNotCreated = "not_created"

// publicationHold is why a merge is held. retryable marks a read that may
// succeed next time.
type publicationHold struct {
	reason    string
	detail    string
	retryable bool
}

func publicationUndetermined(what string, err error) *publicationHold {
	if err != nil {
		what += ": " + err.Error()
	}
	return &publicationHold{reason: publicationReasonUndetermined, detail: what, retryable: true}
}

// apply turns an admitting decision into the held one. The result stays inside
// the fold's vocabulary (undetermined). In the queue a retryable hold waits at
// its head like any undetermined approval; the others yield at once
// (mergeOnPassFoldYield), because waiting clears none of them.
func (h *publicationHold) apply(d forgeApprovalDecision) forgeApprovalDecision {
	d.Declared = true
	d.Result, d.Reason, d.NextStep = forgeApprovalUndetermined, h.reason, ""
	if h.retryable {
		d.NextStep = forgeApprovalNextRetryAfter
	}
	d.Detail = sanitizeForgeReadDetail(h.reason, h.detail)
	return d
}

// publicationHoldPermanent reports a held reason that waiting cannot clear.
func publicationHoldPermanent(reason string) bool {
	switch reason {
	case publicationReasonBoundElsewhere, publicationReasonQuorumUnsupported, publicationReasonBaseChanged, publicationReasonUndeclared,
		publicationReasonRepoMismatch, publicationReasonNotRequested:
		return true
	}
	return false
}

// publicationHoldProse is the remedy sentence for a held reason, "" for any
// other.
func publicationHoldProse(reason string) string {
	switch reason {
	case publicationReasonUndetermined:
		return "Fishhawk could not establish which commits an operator declared for this pull request, or whether another run published it; re-invoke the merge after the failed read recovers."
	case publicationReasonBoundElsewhere:
		return "Another run published this pull request, so only that run can merge it (ADR-180)."
	case publicationReasonQuorumUnsupported:
		return "This route proves exactly one approval, and the review gate now asks for more. Merge it on the forge under the repository's own rules."
	case publicationReasonBaseChanged:
		return "The pull request no longer targets the base branch it was published against. Restore the base branch, then re-invoke the merge."
	case publicationReasonUndeclared:
		return "This run's workflow takes a person's change, and the pull request was not opened by a person. Fishhawk merges it only when an operator declared every commit through operator publication (ADR-180); fishhawk_vouch_commit does not replace that. Declare the current head with fishhawk_publish_pull_request if this run published the pull request; otherwise merge it on the forge under the repository's own rules."
	case publicationReasonRepoMismatch:
		return "The run's pull request URL is not a pull request link of the run's own repository, so Fishhawk merges nothing for it, whoever opened the pull request. If the repository was renamed or moved, start a new run under its current name; otherwise merge the pull request on the forge under the repository's own rules and cancel this run."
	case publicationReasonNotRequested:
		return "Nobody asked for a merge of this head. Withdraw the queued merge with fishhawk_withdraw_merge_intent, then request the merge again."
	}
	return ""
}

// operatorPublicationShape reports whether wf is the workflow ADR-180 point 1
// admits: exactly one stage, a human review with a required pull request input
// and exactly one approval gate with members, count 1 and not: author, agent.
// An omitted count is 1, its effective value.
func operatorPublicationShape(wf *spec.Workflow) bool {
	if wf == nil || len(wf.Stages) != 1 {
		return false
	}
	st := wf.Stages[0]
	if st.Type != spec.StageTypeReview || !st.Executor.Human || len(st.Gates) != 1 {
		return false
	}
	prInput := false
	for _, in := range st.Inputs {
		prInput = prInput || (in.Source == spec.InputSourcePullRequest && in.Required)
	}
	a := st.Gates[0].Approvals
	if !prInput || st.Gates[0].Type != spec.GateTypeApproval || a == nil || len(a.Members) == 0 || (a.Count != nil && *a.Count != 1) {
		return false
	}
	agent := false
	for _, n := range a.Not {
		agent = agent || n == "agent"
	}
	return agent && approvalsExcludeAuthor(a)
}

// operatorPublicationHold judges an admitting decision d. nil means the merge
// is not held.
func (s *Server) operatorPublicationHold(ctx context.Context, runRow *run.Run, d forgeApprovalDecision) *publicationHold {
	if runRow == nil || observationForgeID(runRow.InstallationRef) != observationForgeGitHub {
		return nil // operator publication exists on GitHub only; this is how ForgeMerger picks the forge
	}
	// The hold shares the fold's one read deadline; a fold that read nothing
	// has not started it.
	deadline := d.readDeadline
	if deadline.IsZero() {
		deadline = time.Now().Add(forgeApprovalFoldTimeout)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	if h := s.publicationBindingHold(ctx, runRow); h != nil {
		return h
	}
	declared, gate, err := forgeApprovalGateFor(runRow)
	if err != nil {
		return publicationUndetermined("the run's workflow could not be read", err)
	}
	if !declared || !operatorPublicationShape(gate.workflow) {
		return nil
	}
	if _, h := s.publicationNumber(ctx, runRow); h != nil {
		return h // the fold read runRow.Repo, so it says nothing about another link
	}
	if forgeReviewIdentityValid(d.opener) {
		return nil // a person opened it: ADR-112 alone decides
	}
	if d.approvals.count != 1 {
		return &publicationHold{reason: publicationReasonQuorumUnsupported,
			detail: fmt.Sprintf("the review gate requires %d approvals", d.approvals.count)}
	}
	return s.publicationCommitsHold(ctx, runRow, d)
}

// publicationQueueFold adds to an approved fold the one rule only the queue
// needs on the publication route: a request must have named this very head.
// ADR-180 point 1 allows no delegated merge, so a head the queue itself moved
// to, or an intent the system re-entered, does not merge by itself.
func (s *Server) publicationQueueFold(ctx context.Context, runRow *run.Run, e mergequeue.Entry, d forgeApprovalDecision, head string) forgeApprovalDecision {
	if !d.approved() || !delegatedPublicationMerge(runRow, d) {
		return d
	}
	intent, found, err := s.mergeQueueIntentRow(ctx, e.RunID, mergeQueueIntentAnchor{Sequence: e.MergeIntentSequence, BaseRef: e.BaseRef})
	if err != nil {
		return publicationUndetermined("the queued merge request could not be read", err).apply(d)
	}
	if !found || intent.AnchoredHeadSHA != head || intent.Entry.ActorKind == nil || *intent.Entry.ActorKind != audit.ActorUser {
		return (&publicationHold{reason: publicationReasonNotRequested, detail: "no merge was requested for head " + shaOrUnrecorded(head)}).apply(d)
	}
	return d
}

// delegatedPublicationMerge reports whether d belongs to the operator
// publication route, which admits no delegated merge (ADR-180 point 1),
// whatever a workflow or campaign delegates.
func delegatedPublicationMerge(runRow *run.Run, d forgeApprovalDecision) bool {
	declared, gate, err := forgeApprovalGateFor(runRow)
	return err != nil || (declared && operatorPublicationShape(gate.workflow) && !forgeReviewIdentityValid(d.opener))
}

// AutoMergeHeld implements orchestrator.AutoMergeHold: the binding rule for the
// one merge path that does not run the fold, forge auto-merge on a check-gated
// review stage. A run with the publication shape has an approval gate and never
// takes that path. A failed read is retried here, because nothing advances the
// stage again by itself.
func (s *Server) AutoMergeHeld(ctx context.Context, runRow *run.Run) error {
	if runRow == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, forgeApprovalFoldTimeout)
	defer cancel()
	// Auto-merge reads the link's number alone, so the link is judged here even
	// when nothing was published.
	judge := func() *publicationHold {
		if _, h := s.publicationNumber(ctx, runRow); h != nil {
			return h
		}
		return s.publicationBindingHold(ctx, runRow)
	}
	h := judge()
	for i := 1; i < 3 && h != nil && h.retryable; i++ {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(i) * 250 * time.Millisecond):
		}
		h = judge()
	}
	if h != nil {
		s.recordAutoMergeHeld(ctx, runRow, h)
		return errors.New(sanitizeForgeReadDetail(h.reason, h.detail))
	}
	return nil
}

// recordAutoMergeHeld appends the auto_merge_held row unless the run's last one
// names the same reason. Best-effort: the merge is held either way. It keeps
// its own deadline, because a hold may have used up the caller's.
func (s *Server) recordAutoMergeHeld(ctx context.Context, runRow *run.Run, h *publicationHold) {
	if s.cfg.AuditRepo == nil {
		return
	}
	base := context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	unrecorded := func(err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "auto-merge held, but auto_merge_held could not be recorded",
			slog.String("run_id", runRow.ID.String()), slog.String("reason", h.reason), slog.String("error", err.Error()))
	}
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryAutoMergeHeld)
	if err != nil {
		unrecorded(err)
		return
	}
	var last *audit.Entry
	for _, e := range rows {
		if last == nil || e.Sequence > last.Sequence {
			last = e
		}
	}
	var p struct {
		Reason string `json:"reason"`
	}
	if last != nil && json.Unmarshal(last.Payload, &p) == nil && p.Reason == h.reason {
		return
	}
	_, next := issuecomment.AutoMergeHeldText(h.reason)
	payload, _ := json.Marshal(map[string]any{
		"reason": h.reason, "detail": sanitizeForgeReadDetail(h.reason, h.detail), "next_step": next})
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runRow.ID, Timestamp: time.Now().UTC(), Category: CategoryAutoMergeHeld,
		ActorKind: &kind, ActorSubject: &subject, Payload: payload,
	}); err != nil {
		unrecorded(err)
		return
	}
	nctx, ncancel := context.WithTimeout(base, 5*time.Second)
	defer ncancel()
	s.notifyOperatorVisible(nctx, runRow.ID, CategoryAutoMergeHeld)
}

// publicationRows reads every publication row, in one query per 1000 rows. The
// sequence reader fails closed under row-level security. fishhawkd always wires
// it together with the audit repository (serve.go); ListAll serves tests that
// wire only the repository. TestServeGo_WiresPublicationAuditReaders pins that
// serve.go assigns both, so a deployment never reaches it.
func (s *Server) publicationRows(ctx context.Context) ([]*audit.Entry, error) {
	categories := []string{CategoryHumanLedPublicationStarted, CategoryHumanLedPublicationRequested, CategoryHumanLedPublicationSettled}
	var out []*audit.Entry
	if s.cfg.AuditSequence != nil {
		for after := int64(0); ; {
			page, err := s.cfg.AuditSequence.ReadAfterSequence(ctx, audit.SequenceReadParams{Categories: categories, After: after, Limit: audit.SequenceReadMaxLimit})
			if err != nil {
				return nil, err
			}
			out = append(out, page...)
			if len(page) < audit.SequenceReadMaxLimit {
				return out, nil
			}
			after = page[len(page)-1].Sequence
		}
	}
	if s.cfg.AuditRepo == nil {
		return nil, errors.New("no audit repository is wired")
	}
	for i := range categories {
		rows, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &categories[i]})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// publicationRepoName is a plain owner/name. "." and ".." are no names.
var publicationRepoName = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9._-]+$`)

func publicationRepoValid(name string) bool {
	return publicationRepoName.MatchString(name) && !strings.HasSuffix(name, "/.") && !strings.HasSuffix(name, "/..")
}

// publicationNumber reads the run's pull request number with the reading the
// mergers use (gitHubPullRequestTarget), so both mean the same pull request. A
// link that names another repository, or is not exactly a pull request link of
// the run's own, merges nowhere and is held.
func (s *Server) publicationNumber(ctx context.Context, runRow *run.Run) (int, *publicationHold) {
	if runRow.PullRequestURL == nil {
		return 0, publicationUndetermined("the run carries no pull request link", nil)
	}
	webHost, err := s.gitHubWebHost(ctx, runRow)
	if err != nil {
		return 0, publicationUndetermined("the run's forge host could not be resolved", err)
	}
	_, number, refusal := gitHubPullRequestTarget(runRow, *runRow.PullRequestURL, webHost)
	if refusal != "" {
		return 0, &publicationHold{reason: publicationReasonRepoMismatch, detail: refusal}
	}
	return number, nil
}

// readPublicationResult decodes a settled row. readable is false when a field is
// malformed, null or spelled differently (the decoder ignores case and nulls),
// or when the sequence cannot name an earlier row. named is every pull request
// number the row gives, readable or not.
func readPublicationResult(e *audit.Entry) (p operatorPublicationSettled, named []int, readable bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(e.Payload, &fields) != nil {
		return p, nil, false
	}
	readable = json.Unmarshal(e.Payload, &p) == nil && p.PRNumber >= 0 && p.Publication > 0 && p.Publication < e.Sequence
	for name, raw := range fields {
		for _, known := range []string{"publication_sequence", "pr_number", "outcome"} {
			if strings.EqualFold(name, known) && (name != known || string(raw) == "null") {
				readable = false
			}
		}
		n := 0
		if strings.EqualFold(name, "pr_number") && json.Unmarshal(raw, &n) == nil && n > 0 {
			named = append(named, n)
		}
	}
	return p, named, readable
}

// publicationBindingHold holds a pull request another run published. Every
// attempt is judged on its own. A finished one is compared by pull request
// number. An unfinished one may have opened a pull request before it stopped,
// so its branch is compared with the head branch of this one; that forge read
// happens only when this repository has such an attempt and this run did not
// itself publish the pull request.
func (s *Server) publicationBindingHold(ctx context.Context, runRow *run.Run) *publicationHold {
	rows, err := s.publicationRows(ctx)
	if err != nil {
		return publicationUndetermined("the publication records could not be read", err)
	}
	type attempt struct {
		run      uuid.UUID
		sequence int64
	}
	attempts, started := map[attempt]bool{}, map[uuid.UUID]bool{}
	for _, e := range rows {
		if e != nil && e.RunID != nil && e.Category == CategoryHumanLedPublicationStarted {
			attempts[attempt{*e.RunID, e.Sequence}], started[*e.RunID] = true, true
		}
	}
	// Every number recorded for an attempt counts, whatever a later row says.
	// notCreated finishes an attempt only when no row names a number. A result
	// that is malformed or names no attempt of its run leaves every attempt of
	// that run unfinished, and a number it names counts for the whole run.
	numbers, runNumbers := map[attempt][]int{}, map[uuid.UUID][]int{}
	notCreated, unreadable := map[attempt]bool{}, map[uuid.UUID]bool{}
	for _, e := range rows {
		if e == nil || e.RunID == nil || e.Category != CategoryHumanLedPublicationSettled {
			continue
		}
		p, named, readable := readPublicationResult(e)
		key := attempt{*e.RunID, p.Publication}
		if !readable || !attempts[key] {
			unreadable[key.run] = true
			if len(named) > 0 {
				runNumbers[key.run] = append(runNumbers[key.run], named...)
			}
			continue
		}
		if len(named) > 0 {
			numbers[key] = append(numbers[key], named...)
		} else if p.Outcome == publicationOutcomeNotCreated {
			notCreated[key] = true
		}
	}

	number := 0 // read once, when a publication of this repository exists
	// A run with results and no started row has only its own repository to go by.
	for id, named := range runNumbers {
		if started[id] || id == runRow.ID {
			continue
		}
		if s.cfg.RunRepo == nil {
			return publicationUndetermined("a publishing run could not be read", nil)
		}
		owner, gerr := s.cfg.RunRepo.GetRun(ctx, id)
		if gerr != nil {
			return publicationUndetermined("a publishing run could not be read", gerr)
		}
		if !strings.EqualFold(owner.Repo, runRow.Repo) {
			continue
		}
		if number == 0 {
			var h *publicationHold
			if number, h = s.publicationNumber(ctx, runRow); h != nil {
				return h
			}
		}
		if slices.Contains(named, number) {
			return &publicationHold{reason: publicationReasonBoundElsewhere, detail: fmt.Sprintf("pull request #%d was published by another run", number)}
		}
	}
	own := false
	var unfinished []string
	for _, e := range rows {
		if e == nil || e.Category != CategoryHumanLedPublicationStarted {
			continue
		}
		key := attempt{sequence: e.Sequence}
		if e.RunID != nil {
			key.run = *e.RunID
		}
		var p operatorPublicationStarted
		if json.Unmarshal(e.Payload, &p) != nil {
			p = operatorPublicationStarted{}
		}
		if !publicationRepoValid(p.Repo) {
			// A row that does not name its repository still belongs to a run
			// that does, so it cannot hold another repository's merges.
			if s.cfg.RunRepo == nil || e.RunID == nil {
				return publicationUndetermined("a publication record names no repository", nil)
			}
			owner, gerr := s.cfg.RunRepo.GetRun(ctx, key.run)
			if gerr != nil {
				return publicationUndetermined("a publishing run could not be read", gerr)
			}
			p.Repo = owner.Repo
		}
		if !strings.EqualFold(p.Repo, runRow.Repo) {
			continue
		}
		if number == 0 {
			var h *publicationHold
			if number, h = s.publicationNumber(ctx, runRow); h != nil {
				return h
			}
		}
		published := slices.Contains(numbers[key], number)
		switch {
		case key.run == runRow.ID:
			own = own || published
		case published || slices.Contains(runNumbers[key.run], number):
			return &publicationHold{reason: publicationReasonBoundElsewhere, detail: fmt.Sprintf("pull request #%d was published by another run", number)}
		case unreadable[key.run] || (len(numbers[key]) == 0 && !notCreated[key]):
			unfinished = append(unfinished, p.Branch)
		}
	}
	if own || len(unfinished) == 0 {
		return nil
	}
	pr, h := s.publicationPullRequest(ctx, runRow)
	if h != nil {
		return h
	}
	if publicationRepoValid(pr.HeadRepoFullName) && !strings.EqualFold(pr.HeadRepoFullName, runRow.Repo) {
		return nil // a published branch is in the pull request's own repository
	}
	for _, name := range unfinished {
		if !validPersistBranch(name) || name == pr.HeadRef {
			return publicationUndetermined("another run started a publication of this branch and recorded no result, so it may have opened this pull request", nil)
		}
	}
	return nil
}

// publicationPullRequest reads the run's pull request with the run's own
// credentials. The branch fields the hold compares must be present.
func (s *Server) publicationPullRequest(ctx context.Context, runRow *run.Run) (*forge.PullRequest, *publicationHold) {
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return nil, publicationUndetermined("the pull request's repository is unparseable", nil)
	}
	number, h := s.publicationNumber(ctx, runRow)
	if h != nil {
		return nil, h
	}
	if s.cfg.GitHub == nil || runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return nil, publicationUndetermined("the run's pull request cannot be addressed", nil)
	}
	pr, err := s.cfg.GitHub.GetPullRequest(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, number)
	if err != nil {
		return nil, publicationUndetermined("the pull request could not be read", err)
	}
	// A name git refuses cannot be told apart from a recorded one.
	if pr == nil || !validPersistBranch(pr.HeadRef) || !validPersistBranch(pr.BaseRef) || pr.HeadSHA == "" {
		return nil, publicationUndetermined("the pull request read was incomplete", nil)
	}
	return pr, nil
}

// publicationCommitsHold holds unless every commit between the pull request's
// base branch and head was declared by a publication of this run or is a clean
// advance from a declared head.
func (s *Server) publicationCommitsHold(ctx context.Context, runRow *run.Run, d forgeApprovalDecision) *publicationHold {
	head := d.VerifiedHead
	read := func(category string) ([]*audit.Entry, *publicationHold) {
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, category)
		if err != nil {
			return nil, publicationUndetermined("the run's "+category+" rows could not be read", err)
		}
		return rows, nil
	}
	started, h := read(CategoryHumanLedPublicationStarted)
	if h != nil {
		return h
	}
	if len(started) == 0 {
		return &publicationHold{reason: publicationReasonUndeclared, detail: "no operator publication is recorded on this run"}
	}
	vouches, h := read(CategoryOperatorCommitVouched)
	if h != nil {
		return h
	}
	// The fold excluded authors by the vouches it read. A vouch recorded since
	// then names an author it did not exclude.
	if len(vouches) != d.vouchRows {
		return publicationUndetermined("a commit was vouched while the approval was judged", nil)
	}
	var advances []*audit.Entry
	for _, category := range []string{CategoryBranchRebased, CategoryConflictResolutionPushed} {
		rows, h := read(category)
		if h != nil {
			return h
		}
		advances = append(advances, rows...)
	}

	pr, h := s.publicationPullRequest(ctx, runRow)
	if h != nil {
		return h
	}
	if pr.HeadSHA != head {
		return publicationUndetermined("the pull request head moved to "+pr.HeadSHA, nil)
	}
	if !strings.EqualFold(pr.HeadRepoFullName, runRow.Repo) {
		return &publicationHold{reason: publicationReasonUndeclared, detail: "the pull request's branch is not in the run's own repository"}
	}
	declared, heads, baseChanged := declaredPublicationCommits(started, vouches, runRow.Repo, pr.HeadRef, pr.BaseRef)
	if baseChanged {
		return &publicationHold{reason: publicationReasonBaseChanged, detail: "no publication of this branch names the base branch " + pr.BaseRef}
	}

	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return publicationUndetermined("the run repo is unparseable", nil)
	}
	commits, complete, err := s.cfg.GitHub.CompareCommitsComplete(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, pr.BaseRef, head)
	if err != nil {
		return publicationUndetermined("the pull request's commits could not be read", err)
	}
	if !complete {
		return publicationUndetermined("the forge returned an incomplete commit list", nil)
	}
	sawHead := false
	for _, c := range commits {
		sawHead = sawHead || c == head
		if declared[c] {
			continue
		}
		clean := false
		for h := range heads {
			if ok, _ := cleanChainReaches(advances, h, c); ok {
				clean = true
				break
			}
		}
		if !clean {
			return &publicationHold{reason: publicationReasonUndeclared, detail: "commit " + shaOrUnrecorded(c) + " was not declared through operator publication"}
		}
	}
	if !sawHead {
		return publicationUndetermined("the forge's commit list does not contain the pull request head", nil)
	}
	return nil
}

// declaredPublicationCommits folds the run's publications of branch into the
// commits that count as declared and the declared heads. A commit counts when
// a publication against baseRef lists it AND a later vouch by the same person
// names that publication and the commit. A publication whose own head is not
// declared that way counts for nothing. baseChanged reports that the branch was
// published, and never against baseRef.
func declaredPublicationCommits(started, vouches []*audit.Entry, repo, branch, baseRef string) (declared, heads map[string]bool, baseChanged bool) {
	declared, heads = map[string]bool{}, map[string]bool{}
	thisBase, otherBase := false, false
	for _, e := range started {
		var p operatorPublicationStarted
		if e == nil || json.Unmarshal(e.Payload, &p) != nil || !publicationByPerson(e) ||
			!strings.EqualFold(p.Repo, repo) || p.Branch == "" || p.Branch != branch {
			continue
		}
		if p.BaseRef != baseRef {
			otherBase = true
			continue
		}
		thisBase = true
		vouched := map[string]bool{}
		for _, v := range vouches {
			var vp struct {
				SHA         string `json:"vouched_sha"`
				Publication int64  `json:"publication_sequence"`
			}
			if v != nil && json.Unmarshal(v.Payload, &vp) == nil && publicationByPerson(v) &&
				vp.Publication == e.Sequence && v.Sequence > e.Sequence && *v.ActorSubject == *e.ActorSubject {
				vouched[vp.SHA] = true
			}
		}
		if p.HeadSHA == "" || !vouched[p.HeadSHA] || !slices.Contains(p.Commits, p.HeadSHA) {
			continue
		}
		heads[p.HeadSHA] = true
		for _, c := range p.Commits {
			if c != "" && vouched[c] {
				declared[c] = true
			}
		}
	}
	return declared, heads, otherBase && !thisBase
}

// publicationLogin is a GitHub user login: letters and digits with single
// hyphens between them, and "_<short code>" on an enterprise-managed account.
// It excludes "[bot]" accounts.
var publicationLogin = regexp.MustCompile(`^[A-Za-z0-9]+(-[A-Za-z0-9]+)*(_[A-Za-z0-9]+)?$`)

const publicationLoginMaxLen = 39

// publicationByPerson reports whether an operator bound to a GitHub identity
// wrote the row (ADR-180 point 2), never an agent or a placeholder.
func publicationByPerson(e *audit.Entry) bool {
	if e.ActorKind == nil || *e.ActorKind != audit.ActorUser || e.ActorSubject == nil {
		return false
	}
	login, ok := strings.CutPrefix(*e.ActorSubject, "github:")
	return ok && publicationLoginValid(login) && !isAgentSubject(*e.ActorSubject)
}

func publicationLoginValid(login string) bool {
	return len(login) <= publicationLoginMaxLen && publicationLogin.MatchString(login) && !strings.EqualFold(login, "ghost")
}
