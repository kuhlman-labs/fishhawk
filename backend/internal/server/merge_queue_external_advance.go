package server

// ADR-152 D4 external-advance observer, as amended by ADR-156 D5 (#5721,
// slice 1): a GitHub push that advances a base the queue owns, or a base under
// an in-effect operator merge window, and is not a queue landing is recorded
// as merge_queue_external_advance. The store half is
// backend/internal/mergequeue/store_external_advance.go; the contract is
// mergequeue/README.md § "External advances" and docs/merge.md.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergeoutcome"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// CategoryMergeQueueExternalAdvance is the run-less global-chain row of one
// recorded external advance (audit/categories.go; withheld from run-bound and
// watch-seat readers by the interim server/reads.go deny-list entry).
const CategoryMergeQueueExternalAdvance = "merge_queue_external_advance"

// externalAdvancePrescanTimeout bounds EACH of the two pre-scan store reads
// the push route runs on the webhook goroutine before taking a slot (approval
// condition K6): each read gets its own deadline, so a slow first read cannot
// starve the second (#5721 concern c02a2b5d). They never influence the 202;
// an expiry is a read error. A package var only so tests can shorten it.
var externalAdvancePrescanTimeout = 2 * time.Second

// externalAdvanceAssociationLag is the look-back of a PR-less advance's
// dispatch evidence (#5721 concern 7625408f): a Fishhawk dispatch claim on
// the base this recent, or a standing occupancy, means the commit->PR
// association may still lag behind a Fishhawk landing, so the advance is
// unknown/pr_association_missing, never external.
const externalAdvanceAssociationLag = time.Hour

// externalAdvanceRecordReserve is the part of pushObserveTimeout kept back
// from forge and run evidence reads for the record write.
const externalAdvanceRecordReserve = 10 * time.Second

// externalAdvanceEvidenceBudget is the evidence deadline of one observation:
// an expiry records unknown/evidence_timeout. A package var only so tests can
// shorten it.
var externalAdvanceEvidenceBudget = pushObserveTimeout - externalAdvanceRecordReserve

// externalAdvanceRunsPageSize is one page of the confirmed PR's run lookup,
// which pages until exhausted (approval condition K3). A package var only so
// tests can shrink it.
var externalAdvanceRunsPageSize = 50

// externalAdvanceSlots is the external-advance observer's own bound on
// detached observations, separate from the revert observer's slots.
var externalAdvanceSlots = make(chan struct{}, maxConcurrentPushObservations)

// externalAdvanceWarned holds the once-per-process WARN reasons
// (externalAdvanceWarnOnce).
var externalAdvanceWarned sync.Map

// externalAdvanceWarnOnce logs msg at WARN once per process per reason.
func externalAdvanceWarnOnce(ctx context.Context, logger *slog.Logger, reason, msg string) {
	if _, seen := externalAdvanceWarned.LoadOrStore(reason, true); seen {
		return
	}
	logger.LogAttrs(ctx, slog.LevelWarn, msg, slog.String("reason", reason))
}

// externalAdvanceForge is the forge evidence the observer reads.
type externalAdvanceForge interface {
	ListPullRequestsForCommit(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, sha string) ([]forge.PullRequestRef, error)
	GetPullRequest(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int) (*forge.PullRequest, error)
}

// externalAdvanceRuns, externalAdvanceClaims and externalAdvanceSettled are
// the Fishhawk evidence reads: runs on the PR, each run's dispatch claim and
// its merge_dispatch_settled history.
type externalAdvanceRuns interface {
	ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error)
}

type externalAdvanceClaims interface {
	MergeDispatch(ctx context.Context, runID uuid.UUID) (mergequeue.DispatchClaim, bool, error)
}

type externalAdvanceSettled interface {
	ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error)
}

// externalAdvanceObserver observes one push for external advances. A nil
// forge, runs, claims or settled reader is unreadable evidence, never
// external.
type externalAdvanceObserver struct {
	store          mergequeue.ExternalAdvanceStore
	forge          externalAdvanceForge
	runs           externalAdvanceRuns
	claims         externalAdvanceClaims
	settled        externalAdvanceSettled
	logger         *slog.Logger
	slots          chan struct{}
	evidenceBudget time.Duration
	// record, when set, is the in-transaction Record callback of every write.
	record mergequeue.ExternalAdvanceRecordFunc
}

// observeExternalAdvancePush routes a GitHub push to the external-advance
// observer (ADR-152 D4, #5721). Best-effort: it never influences the 202.
// It sits outside the dispatcher's bot-sender skip, because a Fishhawk
// inline landing is a bot push. A same-GUID redelivery never reaches it
// (handleWebhook's delivery dedup).
func (s *Server) observeExternalAdvancePush(ctx context.Context, ev webhook.Event) {
	push, err := mergeoutcome.ParsePush(ev.RawBody)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "external advance: push payload undecodable; skipped",
			slog.String("delivery_id", ev.DeliveryID), slog.String("error", err.Error()))
		return
	}
	if !externalAdvancePushUsable(push) || s.cfg.MergeQueue == nil {
		return
	}
	store, ok := s.cfg.MergeQueue.(mergequeue.ExternalAdvanceStore)
	if !ok {
		externalAdvanceWarnOnce(ctx, s.cfg.Logger, "store_missing",
			"external advance: the merge-queue store keeps no external-advance record; base advances outside the queue are not recorded")
		return
	}
	if s.mergeWindows == nil {
		externalAdvanceWarnOnce(ctx, s.cfg.Logger, "merge_window_capability_unresolved",
			"external advance: the merge-window capability is unresolved (no in-transaction audit append on the queue pool); base advances outside the queue are not recorded")
		return
	}
	s.newExternalAdvanceObserver(store).route(ctx, push, ev.DeliveryID)
}

// newExternalAdvanceObserver wires the observer from the server config.
func (s *Server) newExternalAdvanceObserver(store mergequeue.ExternalAdvanceStore) *externalAdvanceObserver {
	o := &externalAdvanceObserver{
		store: store, claims: s.cfg.MergeQueue, logger: s.cfg.Logger,
		slots: externalAdvanceSlots, evidenceBudget: externalAdvanceEvidenceBudget,
		record: externalAdvanceAuditRecord,
	}
	if s.cfg.GitHub != nil { // a concrete nil must not become a non-nil interface
		o.forge = s.cfg.GitHub
	}
	if s.cfg.RunRepo != nil {
		o.runs = s.cfg.RunRepo
	}
	if s.cfg.AuditRepo != nil {
		o.settled = s.cfg.AuditRepo
	}
	return o
}

// externalAdvancePushUsable reports whether push advanced a branch from an
// existing tip in a repository and installation the forge can be asked
// about: a non-branch ref, a delete, a create, or an unusable repository or
// installation is a silent return.
func externalAdvancePushUsable(p *mergeoutcome.PushEvent) bool {
	if p == nil || p.Deleted || p.Created || p.BranchName() == "" || p.After == "" ||
		strings.Trim(p.After, "0") == "" || p.InstallationID <= 0 || p.HTMLURL == "" {
		return false
	}
	_, ok := externalAdvanceRepoRef(p.FullName)
	return ok
}

func externalAdvanceRepoRef(fullName string) (forge.RepoRef, bool) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return forge.RepoRef{}, false
	}
	return forge.RepoRef{Owner: owner, Name: name}, true
}

// externalAdvanceTarget is one in-scope base: owned by the queue, carrying an
// in-effect window (or one just closed at the tip), or both. prescanFailed
// names the pre-scan read that failed while the other established the base
// (approval condition K6).
type externalAdvanceTarget struct {
	base          mergequeue.Base
	owned         bool
	windows       []mergequeue.MergeWindow
	prescanFailed mergequeue.PrescanReadFailure
}

// pushAttrs names the push in every WARN.
func externalAdvancePushAttrs(p *mergeoutcome.PushEvent, deliveryID string) []slog.Attr {
	return []slog.Attr{slog.String("repo", p.FullName), slog.String("ref", p.BranchName()),
		slog.String("tip", p.After), slog.String("delivery_id", deliveryID)}
}

func (o *externalAdvanceObserver) warn(ctx context.Context, msg string, p *mergeoutcome.PushEvent, deliveryID string, extra ...slog.Attr) {
	o.logger.LogAttrs(ctx, slog.LevelWarn, msg, append(externalAdvancePushAttrs(p, deliveryID), extra...)...)
}

// route runs the bounded pre-scan on the caller's goroutine and, only when a
// base is in scope, starts the detached observation.
func (o *externalAdvanceObserver) route(ctx context.Context, push *mergeoutcome.PushEvent, deliveryID string) {
	targets := o.prescan(ctx, push, deliveryID)
	if len(targets) == 0 {
		return
	}
	started := runDetachedPushObservation(ctx, o.logger, o.slots, deliveryID, func(detached context.Context) {
		o.observe(detached, push, deliveryID, targets)
	})
	if !started {
		o.warn(ctx, "external advance: concurrent observations saturated, advance not recorded", push, deliveryID)
	}
}

// prescan reads the bases the advance is in scope for (approval condition
// K6). A read error is logged; a base established by the other read is still
// observed, carrying the failed read as an evidence field. Each read runs
// under its OWN externalAdvancePrescanTimeout (concern c02a2b5d).
func (o *externalAdvanceObserver) prescan(ctx context.Context, push *mergeoutcome.PushEvent, deliveryID string) []externalAdvanceTarget {
	repo, ref, tip := push.FullName, push.BranchName(), push.After
	var owned []mergequeue.Base
	var ownErr error
	externalAdvancePrescanRead(ctx, func(rctx context.Context) {
		owned, ownErr = o.store.OwnedBasesForRef(rctx, repo, ref)
	})
	var windows []mergequeue.MergeWindow
	var winErr error
	externalAdvancePrescanRead(ctx, func(rctx context.Context) {
		windows, winErr = o.store.MergeWindowsForAdvance(rctx, repo, ref, tip)
	})
	if ownErr != nil {
		o.warn(ctx, "external advance: queue ownership read failed", push, deliveryID, slog.String("error", ownErr.Error()))
	}
	if winErr != nil {
		o.warn(ctx, "external advance: merge window read failed", push, deliveryID, slog.String("error", winErr.Error()))
	}
	var targets []externalAdvanceTarget
	index := map[mergequeue.Base]int{}
	add := func(b mergequeue.Base) *externalAdvanceTarget {
		if i, ok := index[b]; ok {
			return &targets[i]
		}
		index[b] = len(targets)
		targets = append(targets, externalAdvanceTarget{base: b})
		return &targets[len(targets)-1]
	}
	if ownErr == nil {
		for _, b := range owned {
			t := add(b)
			t.owned = true
			if winErr != nil {
				t.prescanFailed = mergequeue.PrescanMergeWindowsReadFailed
			}
		}
	}
	if winErr == nil {
		for _, w := range windows {
			t := add(w.Base())
			t.windows = append(t.windows, w)
			if ownErr != nil {
				t.prescanFailed = mergequeue.PrescanOwnershipReadFailed
			}
		}
	}
	if len(targets) == 0 && (ownErr != nil || winErr != nil) {
		o.warn(ctx, "external advance: pre-scan read failed and no base is known; advance not recorded", push, deliveryID)
	}
	return targets
}

// externalAdvancePrescanRead runs one pre-scan read under its own deadline.
func externalAdvancePrescanRead(ctx context.Context, read func(context.Context)) {
	rctx, cancel := context.WithTimeout(ctx, externalAdvancePrescanTimeout)
	defer cancel()
	read(rctx)
}

// externalAdvancePREvidence is the push's shared pull-request evidence.
type externalAdvancePREvidence struct {
	pr         *forge.PullRequest // the confirmed PR, nil when none
	number     int
	unreadable bool
	timedOut   bool
}

// externalAdvanceRunEvidence is one in-account run's Fishhawk evidence.
type externalAdvanceRunEvidence struct {
	runID       uuid.UUID
	claim       *mergequeue.DispatchClaim
	claimErr    bool
	settledRows int
	settledErr  bool
	timedOut    bool
}

// externalAdvanceInput is one base's attribution input. The dispatch fields
// are read only when no PR is confirmed: whether a Fishhawk dispatch claim
// stands on the base within externalAdvanceAssociationLag.
type externalAdvanceInput struct {
	pr               externalAdvancePREvidence
	runsErr          bool
	runsTimedOut     bool
	runs             []externalAdvanceRunEvidence
	dispatchOnBase   bool
	dispatchErr      bool
	dispatchTimedOut bool
	sender           string
}

// externalAdvanceDecision is one base's attribution.
type externalAdvanceDecision struct {
	landing     bool
	attribution mergequeue.Attribution
	basis       mergequeue.AttributionBasis
	runID       *uuid.UUID
	actor       string
}

func externalAdvanceUnknown(basis mergequeue.AttributionBasis, actor string) externalAdvanceDecision {
	return externalAdvanceDecision{attribution: mergequeue.AttributionUnknown, basis: basis, actor: actor}
}

// attributeBaseAdvance attributes one base's advance (ADR-152 D4). Precedence:
// a queue landing (write nothing) > fishhawk > unknown > external. Unreadable
// evidence is unknown, never external. With no confirmed PR the advance is
// external/push_sender only on positive evidence it is not a Fishhawk
// landing: no dispatch claim on the base within the association-lag
// look-back (concern 7625408f); otherwise unknown/pr_association_missing.
func attributeBaseAdvance(in externalAdvanceInput) externalAdvanceDecision {
	switch {
	case in.pr.timedOut:
		return externalAdvanceUnknown(mergequeue.BasisEvidenceTimeout, in.sender)
	case in.pr.unreadable:
		return externalAdvanceUnknown(mergequeue.BasisPREvidenceUnreadable, in.sender)
	case in.pr.pr == nil: // no confirmed PR: a direct push or a lagging association
		switch {
		case in.dispatchTimedOut:
			return externalAdvanceUnknown(mergequeue.BasisEvidenceTimeout, in.sender)
		case in.dispatchErr:
			return externalAdvanceUnknown(mergequeue.BasisClaimUnreadable, in.sender)
		case in.dispatchOnBase:
			return externalAdvanceUnknown(mergequeue.BasisPRAssociationMissing, in.sender)
		case in.sender == "":
			return externalAdvanceUnknown(mergequeue.BasisNoActor, "")
		}
		return externalAdvanceDecision{attribution: mergequeue.AttributionExternal, basis: mergequeue.BasisPushSender, actor: in.sender}
	}
	pr := in.pr.pr
	actor := pr.MergedBy
	if actor == "" {
		actor = in.sender
	}
	var unknownBasis mergequeue.AttributionBasis
	switch {
	case in.runsTimedOut:
		unknownBasis = mergequeue.BasisEvidenceTimeout
	case in.runsErr:
		unknownBasis = mergequeue.BasisRunsUnreadable
	}
	setUnknown := func(b mergequeue.AttributionBasis) {
		if unknownBasis == "" {
			unknownBasis = b
		}
	}
	var fish *externalAdvanceDecision
	setFish := func(b mergequeue.AttributionBasis, id uuid.UUID) {
		if fish == nil {
			fish = &externalAdvanceDecision{attribution: mergequeue.AttributionFishhawk, basis: b, runID: &id, actor: actor}
		}
	}
	for _, r := range in.runs {
		switch {
		case r.timedOut:
			setUnknown(mergequeue.BasisEvidenceTimeout)
		case r.claimErr:
			setUnknown(mergequeue.BasisClaimUnreadable)
		case r.claim != nil && r.claim.Path == mergequeue.DispatchPathQueue:
			switch {
			case r.claim.State == mergequeue.DispatchDispatched && mergeDispatchClaimNamesHead(*r.claim, pr.HeadSHA):
				return externalAdvanceDecision{landing: true}
			case r.claim.State == mergequeue.DispatchDispatched:
				setFish(mergequeue.BasisQueueClaimOtherHead, r.runID)
			case r.claim.State == mergequeue.DispatchFailed:
				setFish(mergequeue.BasisQueueClaimDispatchFailed, r.runID)
			default:
				setFish(mergequeue.BasisDispatchClaim, r.runID)
			}
		case r.claim != nil:
			setFish(mergequeue.BasisDispatchClaim, r.runID)
		case r.settledErr:
			setUnknown(mergequeue.BasisSettledUnreadable)
		case r.settledRows > 0:
			setFish(mergequeue.BasisDispatchSettled, r.runID)
		}
	}
	switch {
	case fish != nil:
		return *fish
	case unknownBasis != "":
		return externalAdvanceUnknown(unknownBasis, actor)
	case pr.MergedBy != "":
		return externalAdvanceDecision{attribution: mergequeue.AttributionExternal, basis: mergequeue.BasisMergedBy, actor: pr.MergedBy}
	case in.sender != "":
		return externalAdvanceDecision{attribution: mergequeue.AttributionExternal, basis: mergequeue.BasisPushSender, actor: in.sender}
	}
	return externalAdvanceUnknown(mergequeue.BasisNoActor, "")
}

// observe is the detached observation: the replay pre-check for every base
// BEFORE any forge call (approval condition K5), shared PR evidence under
// the evidence deadline, per-base account-scoped Fishhawk evidence, then one
// record per base that is not a queue landing.
func (o *externalAdvanceObserver) observe(ctx context.Context, push *mergeoutcome.PushEvent, deliveryID string, targets []externalAdvanceTarget) {
	tip := push.After
	pending := make([]externalAdvanceTarget, 0, len(targets))
	for _, t := range targets {
		done, err := o.store.ExternalAdvanceRecorded(ctx, t.base, tip)
		if err != nil { // not a drop: ON CONFLICT stays the dedup
			o.warn(ctx, "external advance: replay pre-check failed; observing anyway", push, deliveryID,
				slog.String("account_id", t.base.AccountID), slog.String("error", err.Error()))
		}
		if err == nil && done {
			continue
		}
		pending = append(pending, t)
	}
	if len(pending) == 0 {
		return
	}
	evidenceCtx, cancel := context.WithTimeout(ctx, o.evidenceBudget)
	defer cancel()
	repo, _ := externalAdvanceRepoRef(push.FullName)
	scope := forge.FromGitHubInstallationID(push.InstallationID)
	prEv := o.prEvidence(evidenceCtx, scope, repo, push)
	sender := push.SenderLogin
	if sender == "" {
		sender = push.PusherName
	}
	sender = sanitizeForgeReadDetail("", sender)
	for _, t := range pending {
		in := externalAdvanceInput{pr: prEv, sender: sender}
		prURL := ""
		switch {
		case prEv.pr != nil:
			prURL = push.HTMLURL + "/pull/" + strconv.Itoa(prEv.number)
			in.runs, in.runsErr, in.runsTimedOut = o.runEvidence(evidenceCtx, t.base, push.FullName, prURL)
		case !prEv.unreadable && !prEv.timedOut:
			in.dispatchOnBase, in.dispatchErr, in.dispatchTimedOut = o.dispatchEvidence(evidenceCtx, t.base)
		}
		dec := attributeBaseAdvance(in)
		if dec.landing {
			continue
		}
		req := mergequeue.ExternalAdvanceRequest{
			Base: t.base, ObservedTipSHA: tip, PriorTipSHA: push.Before,
			Actor: sanitizeForgeReadDetail("", dec.actor), Attribution: dec.attribution, Basis: dec.basis,
			AttributedRunID: dec.runID, PrescanReadFailed: t.prescanFailed, DeliveryID: deliveryID, Record: o.record,
		}
		if prEv.pr != nil {
			req.PRNumber, req.PRURL = int64(prEv.number), prURL
			for _, w := range t.windows { // ADR-156 D5: the window's OWN named PR carries its id
				if w.PRNumber == req.PRNumber {
					id := w.ID
					req.WindowID = &id
					break
				}
			}
		} else {
			req.PushedCommitSHA = tip
		}
		if _, _, err := o.store.RecordExternalAdvance(ctx, req); err != nil {
			o.warn(ctx, "external advance: record failed; advance not recorded", push, deliveryID,
				slog.String("account_id", t.base.AccountID), slog.String("error", err.Error()))
		}
	}
}

// externalAdvanceMergeSubjectRE and externalAdvanceSquashSubjectRE are the
// commit-message PR pointers: GitHub's merge-commit subject and a squash
// subject's trailing (#N). Each is only a candidate the forge must confirm.
var (
	externalAdvanceMergeSubjectRE  = regexp.MustCompile(`^Merge pull request #([0-9]+)\b`)
	externalAdvanceSquashSubjectRE = regexp.MustCompile(`\(#([0-9]+)\)\s*$`)
)

// externalAdvanceMessagePRNumbers reads the PR pointers from a head commit
// message's subject line.
func externalAdvanceMessagePRNumbers(message string) []int {
	subject, _, _ := strings.Cut(message, "\n")
	var out []int
	for _, re := range []*regexp.Regexp{externalAdvanceMergeSubjectRE, externalAdvanceSquashSubjectRE} {
		if m := re.FindStringSubmatch(strings.TrimSpace(subject)); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				out = append(out, n)
			}
		}
	}
	return out
}

// prEvidence finds the PR the tip merged: commit->PR association plus the
// commit-message fallback, each confirmed by merged && merge_commit_sha ==
// tip. A read error with no confirmed PR is unreadable (or a timeout when the
// evidence deadline expired), never a direct push.
func (o *externalAdvanceObserver) prEvidence(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, push *mergeoutcome.PushEvent) externalAdvancePREvidence {
	if o.forge == nil {
		return externalAdvancePREvidence{unreadable: true}
	}
	tip := push.After
	var readErr error
	var cands []int
	seen := map[int]bool{}
	addCand := func(n int) {
		if n > 0 && !seen[n] {
			seen[n] = true
			cands = append(cands, n)
		}
	}
	refs, err := o.forge.ListPullRequestsForCommit(ctx, scope, repo, tip)
	if err != nil {
		readErr = err
	}
	for _, r := range refs {
		addCand(r.Number)
	}
	for _, n := range externalAdvanceMessagePRNumbers(push.HeadCommitMessage) {
		addCand(n)
	}
	for _, n := range cands {
		pull, err := o.forge.GetPullRequest(ctx, scope, repo, n)
		if err != nil {
			if readErr == nil {
				readErr = err
			}
			continue
		}
		if externalAdvanceConfirmed(pull, tip) {
			return externalAdvancePREvidence{pr: pull, number: n}
		}
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return externalAdvancePREvidence{timedOut: true}
		}
		return externalAdvancePREvidence{unreadable: true}
	}
	return externalAdvancePREvidence{}
}

// externalAdvanceConfirmed is the forge confirmation every PR candidate must
// pass: merged, at a merge commit that IS the observed tip.
func externalAdvanceConfirmed(pull *forge.PullRequest, tip string) bool {
	return pull != nil && pull.Merged && pull.MergeCommitSHA == tip
}

// runEvidence reads the confirmed PR's runs in base's account, paging until
// exhausted (approval condition K3), with the exact account post-filter on
// every page: ListRunsFilter.AccountID also keeps untenanted rows. Only runs
// that pass it have their claim and settled history read.
func (o *externalAdvanceObserver) runEvidence(ctx context.Context, base mergequeue.Base, repo, prURL string) (out []externalAdvanceRunEvidence, failed, timedOut bool) {
	if o.runs == nil {
		return nil, true, false
	}
	size := externalAdvanceRunsPageSize
	for offset := 0; ; offset += size {
		page, err := o.runs.ListRuns(ctx, run.ListRunsFilter{Repo: repo, PullRequestURL: &prURL,
			AccountID: base.AccountID, Limit: size, Offset: offset})
		if err != nil {
			return out, true, ctx.Err() != nil
		}
		for _, r := range page {
			if r == nil || r.AccountID != base.AccountID {
				continue
			}
			out = append(out, o.runFishhawkEvidence(ctx, r.ID))
		}
		if len(page) < size {
			return out, false, false
		}
	}
}

// dispatchEvidence reads whether a Fishhawk dispatch claim stands on base
// within externalAdvanceAssociationLag: the PR-less advance's positive "not
// the queue" evidence (concern 7625408f). A read error is never "none".
func (o *externalAdvanceObserver) dispatchEvidence(ctx context.Context, base mergequeue.Base) (onBase, failed, timedOut bool) {
	onBase, err := o.store.ExternalAdvanceDispatchWithin(ctx, base, externalAdvanceAssociationLag)
	if err != nil {
		return false, true, ctx.Err() != nil
	}
	return onBase, false, false
}

// runFishhawkEvidence reads one in-account run's dispatch claim and, with no
// claim, its merge_dispatch_settled history (ADR-109 A2 late landing).
func (o *externalAdvanceObserver) runFishhawkEvidence(ctx context.Context, runID uuid.UUID) externalAdvanceRunEvidence {
	ev := externalAdvanceRunEvidence{runID: runID}
	if o.claims == nil {
		ev.claimErr = true
		return ev
	}
	claim, found, err := o.claims.MergeDispatch(ctx, runID)
	if err != nil {
		ev.claimErr, ev.timedOut = true, ctx.Err() != nil
		return ev
	}
	if found {
		ev.claim = &claim
		return ev
	}
	if o.settled == nil {
		ev.settledErr = true
		return ev
	}
	rows, err := o.settled.ListForRunByCategory(ctx, runID, categoryMergeDispatchSettled)
	if err != nil {
		ev.settledErr, ev.timedOut = true, ctx.Err() != nil
		return ev
	}
	ev.settledRows = len(rows)
	return ev
}

// externalAdvanceAuditRecord appends merge_queue_external_advance on the
// record's account chain (audit.AppendGlobalChainedTx) inside the store's
// transaction, so the row commits with the record (system actor).
func externalAdvanceAuditRecord(ctx context.Context, tx pgx.Tx, adv mergequeue.ExternalAdvance) error {
	p := map[string]any{
		"external_advance_id": adv.ID.String(), "repo": adv.Repo, "base_ref": adv.BaseRef,
		"observed_tip_sha": adv.ObservedTipSHA, "attribution": string(adv.Attribution),
		"attribution_basis": string(adv.Basis),
	}
	for k, v := range map[string]string{"prior_tip_sha": adv.PriorTipSHA, "pr_url": adv.PRURL,
		"pushed_commit_sha": adv.PushedCommitSHA, "actor": adv.Actor, "delivery_id": adv.DeliveryID,
		"prescan_read_failed": string(adv.PrescanReadFailed)} {
		if v != "" {
			p[k] = v
		}
	}
	if adv.PRNumber > 0 {
		p["pr_number"] = adv.PRNumber
	}
	if adv.AttributedRunID != nil {
		p["attributed_run_id"] = adv.AttributedRunID.String()
	}
	if adv.WindowID != nil {
		p["window_id"] = adv.WindowID.String()
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	var account *uuid.UUID
	if adv.AccountID != "" {
		id, perr := uuid.Parse(adv.AccountID)
		if perr != nil {
			return fmt.Errorf("external advance %s: account id %q is not a uuid: %w", adv.ID, adv.AccountID, perr)
		}
		account = &id
	}
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	_, err = audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: CategoryMergeQueueExternalAdvance,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw, AccountID: account,
	})
	return err
}
