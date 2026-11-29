package github

// This file implements the optional workmgmt.GroomingMutator capability
// (E54.5 / #2237) on the GitHub Projects provider: execute ONE cleared
// grooming mutation against the tracker.
//
// It is the WRITE counterpart to reader.go. Every containment decision — the
// join, the operator verdict, the action-class mode, the destructive
// authorization, the idempotence diff, the manual-placement courtesy — has
// already been made by workmgmt.ApplyGrooming BEFORE a request reaches here,
// so this file does NOT re-litigate authorization. It re-checks exactly one
// thing as defence in depth, the expected-source set on a board move, because
// Transition already does and because that guard protects a human's manual
// placement (approval condition I2).
//
// NOTHING IN PRODUCTION CALLS THIS YET (see grooming_mutator.go): no HTTP
// route, MCP tool, CLI verb, env var or config field resolves a mutator.
//
// WHAT THE TESTS PROVE, AND WHAT THEY DO NOT (approval condition I4). The
// httptest fixtures in grooming_test.go and githubclient/client_test.go pin
// the REQUEST SHAPE this provider emits — method, path, exact serialized body,
// call count, and which calls are NOT made. They do NOT and cannot prove that
// GitHub ACCEPTS that shape: whether the forge honours the `duplicate` /
// `not_planned` state_reason values on a close is a server-side question no
// local fixture decides. That residual needs live validation against a real
// repository and is recorded as such in README.md rather than implied away.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// UnsupportedGroomingKindError is the TYPED refusal for a mutation kind this
// provider cannot execute. It exists because a silent no-op is the one outcome
// that must not be possible: an apply that reported "applied" while the
// tracker never changed would put a fabricated row in the audit trail. A kind
// added to workmgmt's closed vocabulary without a branch here therefore FAILS
// LOUD on the first dispatch rather than quietly succeeding.
type UnsupportedGroomingKindError struct {
	Kind   workmgmt.GroomingMutationKind
	Detail string
}

func (e *UnsupportedGroomingKindError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("workmgmt/github: cannot execute grooming mutation kind %q: %s", e.Kind, e.Detail)
	}
	return fmt.Sprintf("workmgmt/github: cannot execute grooming mutation kind %q", e.Kind)
}

// ParentEpicConflictError is the TYPED refusal for an epic link whose item
// already records a DIFFERENT parent epic (#2237 review).
//
// It exists because the alternative is the worst outcome available. The apply
// layer dispatches an epic link ONLY when its pre-dispatch read saw a parent
// marker that does not match the proposal — i.e. exactly when a CORRECTION is
// being requested — and reporting that correction as "already present" would
// tell the operator the tracker agrees with the report when it does not, and
// would keep telling them on every re-apply.
//
// It refuses rather than re-parents because this provider has no primitive to
// re-parent with: linkEpic's only edge write is AddSubIssue, which ADDS an
// edge, and there is no RemoveSubIssue and no replace-parent option on the
// client. Overwriting the marker while leaving the old sub-issue edge in place
// would make the body claim one parent while the graph holds another — a
// worse lie than the one this replaces. So the conflict is surfaced as a
// FAILED candidate naming both parents, and a human decides which is right.
type ParentEpicConflictError struct {
	Number   int
	Current  string
	Proposed string
}

func (e *ParentEpicConflictError) Error() string {
	return fmt.Sprintf(
		"workmgmt/github: #%d already records parent epic %s but %s was proposed; "+
			"re-parenting is not available through this provider (no sub-issue removal primitive) — resolve the parent by hand",
		e.Number, e.Current, e.Proposed)
}

// groomingFieldNames maps each VALUE-SET kind onto the project board field it
// writes. These are FIELD WRITES, not positional reordering (approval
// condition I3): this provider implements no positional primitive, so a
// rank_set writes the Rank field's value and the board's own item order does
// NOT move. E54.6 / #2238's campaign feed reads the Rank field back and sorts
// on it — see README.md.
var groomingFieldNames = map[workmgmt.GroomingMutationKind]string{
	// The missing_estimate hygiene defect is the only defect that maps to
	// field_set, so the field it writes is the Estimate field.
	workmgmt.GroomingKindFieldSet:    "Estimate",
	workmgmt.GroomingKindPrioritySet: "Priority",
	workmgmt.GroomingKindRankSet:     "Rank",
}

// closeStateReasons maps each destructive CLOSE kind onto the GitHub issue
// `state_reason` it closes with. Icebox is deliberately absent: it is a board
// move, not a close.
var closeStateReasons = map[workmgmt.GroomingMutationKind]string{
	workmgmt.GroomingKindCloseDuplicate:  "duplicate",
	workmgmt.GroomingKindCloseNotPlanned: "not_planned",
}

// labelAdder is the ADDITIVE label primitive, declared as an OPTIONAL
// extension of API rather than a member of it.
//
// Only this one mutation kind needs it. Promoting it into API would make it a
// compile-time obligation for EVERY API implementation — including the filing
// and board-sync fakes that never add a label to an existing issue — so each
// would have to grow a stub for a capability it cannot reach. The optional
// shape keeps the requirement where the requirement is.
//
// *githubclient.Client satisfies it (the signature matches
// Client.AddIssueLabels exactly), so the production provider takes the write
// path; an API that does not is refused with a typed
// ReasonNotImplemented UnavailableError rather than silently degrading to a
// wholesale UpdateIssue PATCH, which is the lost-update shape groomingSetLabels
// exists to avoid.
type labelAdder interface {
	AddIssueLabels(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int, labels []string) ([]string, error)
}

// groomingUnavailable builds the typed capability-unavailable error for the
// MUTATE capability, so a caller classifies a grooming degradation through the
// same errors.As chokepoint the read capability uses.
func groomingUnavailable(reason workmgmt.UnavailableReason, detail string, cause error) *workmgmt.UnavailableError {
	return &workmgmt.UnavailableError{
		Provider:   ProviderName,
		Capability: workmgmt.GroomingCapability,
		Reason:     reason,
		Detail:     detail,
		Cause:      cause,
	}
}

// ApplyGroomingMutation implements workmgmt.GroomingMutator: execute exactly
// one cleared mutation and report what it did.
//
// A failure of a retry-safe kind that came from an HTTP round trip is marked
// transient (#5225, see markGroomingTransient), so the core may re-settle it.
// Preflight errors are never marked: nothing reached the forge.
func (p *Provider) ApplyGroomingMutation(ctx context.Context, req workmgmt.GroomingMutationRequest) (*workmgmt.GroomingMutationResult, error) {
	repo, number, err := p.groomingPreflight(req)
	if err != nil {
		return nil, err
	}
	res, err := p.applyGroomingKind(ctx, req, repo, number)
	return res, markGroomingTransient(ctx, req.Kind, err)
}

// markGroomingTransient marks err transient for the core's bounded in-apply
// re-settle (#5225), and returns it UNCHANGED otherwise.
//
// THE KIND GATE IS HERE TOO, not only in the core: an epic_link, board or field
// error is never marked, whatever it says. Those kinds are multi-step or
// unobservable (workmgmt.GroomingMutationKind.TransientRetrySafe), so a
// re-settle could settle a half-written mutation as already_applied. Gating at
// both layers means neither alone has to be right. An epic_link whose
// AddSubIssue landed and then answered 502 therefore stays failed in-apply;
// it converges on the NEXT apply through the #2810 ledger instead, because
// groomingLinkEpic records the landed edge as steps_landed when a confirm read
// proves it (#5454).
func markGroomingTransient(applyCtx context.Context, kind workmgmt.GroomingMutationKind, err error) error {
	if err == nil || !kind.TransientRetrySafe() || !groomingErrorTransient(applyCtx, err) {
		return err
	}
	return workmgmt.MarkGroomingTransient(err)
}

// groomingErrorTransient reports whether err is a failure a re-attempt may
// succeed on. The arms run in this order:
//
//  1. THE APPLY BUDGET FIRST. When the APPLY ctx is done, nothing is transient:
//     the core's budget arm owns what happens next. This keys on applyCtx.Err(),
//     NEVER on errors.Is(err, context.DeadlineExceeded): net/http's per-request
//     client-timeout error satisfies that sentinel (its timeoutError.Is, Go
//     src/net/http/transport.go), so a request that timed out while the apply
//     budget is live must stay retryable.
//  2. THE DENY-LIST. A chain naming a deterministic refusal is never transient,
//     even when it also wraps a transport fault: ErrForbidden, ErrNotFound,
//     ErrValidation, and the provider's typed refusals. EVERY 403 is denied,
//     including GitHub's secondary-rate-limit 403. githubclient's classifyStatus
//     collapses every 401/403 into ErrForbidden and drops the response headers,
//     so the header-gated rate-limit 403 its retryTransport recognises cannot be
//     told apart from a permission 403 here.
//  3. POSITIVE ROUND-TRIP EVIDENCE ONLY (approval condition N1a). The error must
//     have come from an HTTP round trip: a classifyStatus 5xx or 429, or a
//     *url.Error / net.Error transport fault. githubclient's LOCAL errors — a
//     missing TokenProvider, a marshal or decode wrap, a malformed request URL,
//     an untyped provider read wrap — are not transient unless they wrap one of
//     those.
//
// Retry-After is NOT honoured by the in-apply re-settle, which waits a fixed
// n×backoff: the header does not survive classifyStatus.
func groomingErrorTransient(applyCtx context.Context, err error) bool {
	if applyCtx.Err() != nil {
		return false
	}
	if errors.Is(err, forge.ErrForbidden) || errors.Is(err, forge.ErrNotFound) ||
		errors.Is(err, forge.ErrValidation) {
		return false
	}
	var unsupported *UnsupportedGroomingKindError
	var conflict *ParentEpicConflictError
	var unavailable *workmgmt.UnavailableError
	var partial *workmgmt.PartialGroomingWriteError
	if errors.As(err, &unsupported) || errors.As(err, &conflict) ||
		errors.As(err, &unavailable) || errors.As(err, &partial) {
		return false
	}
	return groomingRoundTripTransient(err)
}

// groomingStatusRE matches githubclient's classifyStatus fallthrough message,
// `githubclient: <op>: <status>: <body>`, which is how a 5xx or 429 surfaces:
// classifyStatus types only 401/403, 404 and 422. It is matched against the
// START of each error on the chain, so a wrap prefix or response-body text
// elsewhere in the message cannot satisfy it.
var groomingStatusRE = regexp.MustCompile(`^githubclient: [a-z][a-z -]*: ([0-9]{3}):( |$)`)

// groomingRoundTripTransient is groomingErrorTransient's positive-evidence arm:
// a transport fault, or a classifyStatus 5xx/429, anywhere on err's chain.
func groomingRoundTripTransient(err error) bool {
	var ue *url.Error
	if errors.As(err, &ue) {
		// http.Client.Do reports every transport fault as a *url.Error whose Op is
		// the request method. url.Parse's own *url.Error (Op "parse") is a
		// request URL built locally and never sent.
		return ue.Op != "parse"
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return groomingChainAny(err, func(e error) bool {
		m := groomingStatusRE.FindStringSubmatch(e.Error())
		if m == nil {
			return false
		}
		code, _ := strconv.Atoi(m[1])
		return code >= 500 || code == 429
	})
}

// groomingChainAny reports whether pred holds for err or any error it wraps,
// through both single and multi-error Unwrap.
func groomingChainAny(err error, pred func(error) bool) bool {
	if err == nil {
		return false
	}
	if pred(err) {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return groomingChainAny(u.Unwrap(), pred)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if groomingChainAny(e, pred) {
				return true
			}
		}
	}
	return false
}

// applyGroomingKind dispatches one cleared mutation by kind.
//
// The kind switch is exhaustive over workmgmt's closed vocabulary and its
// default arm returns *UnsupportedGroomingKindError — never a nil-error
// no-op.
func (p *Provider) applyGroomingKind(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	switch req.Kind {
	case workmgmt.GroomingKindLabelSet:
		return p.groomingSetLabels(ctx, req, repo, number)
	case workmgmt.GroomingKindEpicLink:
		return p.groomingLinkEpic(ctx, req, repo, number)
	case workmgmt.GroomingKindDependsOnAdd:
		return p.groomingAddDependsOn(ctx, req, repo, number)
	case workmgmt.GroomingKindCloseDuplicate, workmgmt.GroomingKindCloseNotPlanned:
		return p.groomingCloseIssue(ctx, req, repo, number)
	case workmgmt.GroomingKindBoardPlace, workmgmt.GroomingKindIcebox:
		return p.groomingMoveCard(ctx, req, repo, number)
	case workmgmt.GroomingKindFieldSet, workmgmt.GroomingKindPrioritySet, workmgmt.GroomingKindRankSet:
		return p.groomingSetField(ctx, req, repo, number)
	default:
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind,
			Detail: "no GitHub primitive is wired for this kind; wire one or remove the kind from the closed vocabulary"}
	}
}

// groomingPreflight validates the shared preconditions and resolves the issue
// number. The api/repo checks are programming errors (File's actionable
// style); a missing installation scope is a TYPED ReasonNoInstallation so a
// caller can tell "we could not authenticate" from "the mutation was refused".
func (p *Provider) groomingPreflight(req workmgmt.GroomingMutationRequest) (forge.RepoRef, int, error) {
	if p.api == nil {
		return forge.RepoRef{}, 0, errors.New("workmgmt/github: provider missing API client")
	}
	if req.Target.Repo.Owner == "" || req.Target.Repo.Name == "" {
		return forge.RepoRef{}, 0, errors.New("workmgmt/github: target repo owner and name required")
	}
	if req.Target.Scope.IsZero() {
		return forge.RepoRef{}, 0, groomingUnavailable(workmgmt.ReasonNoInstallation,
			"no installation id available; grooming mutations are run-scoped in v0", nil)
	}
	number, err := parseIssueRef(req.ItemRef)
	if err != nil {
		return forge.RepoRef{}, 0, fmt.Errorf("workmgmt/github: grooming target %q: %w", req.ItemRef, err)
	}
	return forge.RepoRef{Owner: req.Target.Repo.Owner, Name: req.Target.Repo.Name}, number, nil
}

// groomingSetLabels adds the proposed labels to the item's set.
//
// IT DOES NOT SEND A UNION THROUGH UpdateIssue, and that is the point
// (#2237 review). GitHub's PATCH replaces `labels` WHOLESALE, so an
// add-a-label caller built on it must read the current set and PATCH the
// union — a read-modify-write whose window two concurrent applies can both
// enter: each reads the same pre-state, each computes a union missing the
// other's label, and the later PATCH replaces the earlier one's label away.
// No amount of local guarding closes that, because the losing write is a
// perfectly well-formed request.
//
// So the write goes through AddIssueLabels (POST .../labels), which merges
// SERVER-SIDE: the payload carries ONLY the labels being added, GitHub unions
// them into whatever the issue currently holds, and a concurrent add cannot be
// clobbered because no client ever transmits the full set. The race is removed
// structurally rather than guarded — the additive endpoint is also exactly the
// additive operation a hygiene label fix means.
//
// The pre-read survives for two NON-load-bearing reasons: it reports the
// pre-state as Observed, and it turns an already-present label into a
// provider-side SKIP rather than a wasted round trip. Neither is a correctness
// dependency — a stale read costs at most one redundant additive POST, which
// GitHub treats as a no-op.
func (p *Provider) groomingSetLabels(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	// Checked BEFORE the pre-read: an API without the additive primitive can
	// never complete this mutation, so refusing up front costs no round trip
	// and cannot report a partial observation for a write that never happens.
	adder, ok := p.api.(labelAdder)
	if !ok {
		return nil, groomingUnavailable(workmgmt.ReasonNotImplemented,
			"api client does not implement the additive AddIssueLabels primitive; a label mutation must not fall back to a wholesale UpdateIssue PATCH", nil)
	}
	issue, err := p.api.GetIssue(ctx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: read labels of #%d: %w", number, err)
	}
	have := map[string]struct{}{}
	for _, l := range issue.Labels {
		have[l] = struct{}{}
	}
	var add []string
	for _, l := range req.After.List {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if _, ok := have[l]; ok {
			continue
		}
		have[l] = struct{}{}
		add = append(add, l)
	}
	observed := workmgmt.GroomingValue{List: append([]string(nil), issue.Labels...)}
	if len(add) == 0 {
		return &workmgmt.GroomingMutationResult{Skipped: true, SkipReason: "labels already present",
			ProviderResponse: "no label added; the issue already carries every proposed label",
			Observed:         observed}, nil
	}
	if _, err := adder.AddIssueLabels(ctx, req.Target.Scope, repo, number, add); err != nil {
		return nil, fmt.Errorf("workmgmt/github: add labels to #%d: %w", number, err)
	}
	return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
		ProviderResponse: fmt.Sprintf("added labels %s to #%d", strings.Join(add, ", "), number)}, nil
}

// groomingLinkEpic links the item as a sub-issue of the proposed parent epic
// AND stamps the `Parent epic: #N` body marker, keying its skip/conflict ladder
// on the STRUCTURAL parent — the same question the write asks (#2952).
//
// WHY THE STRUCTURAL PARENT, NOT THE MARKER. The write's real effect is the
// sub-issue edge; the `Parent epic: #N` body marker is a RENDERING of it, and
// the two can DISAGREE. A body-marked-but-structurally-unlinked item
// (#819/#821/#930) keyed on the marker alone reported "already present" and
// wrote nothing, auditing a genuine REFUSAL as success — and that masked that
// E22 #389 sits at GitHub's hard 100 sub-issue cap. So this method reads the
// structural parent through the optional issueParentReader extension (the
// labelAdder pattern) and fails CLOSED with ReasonNotImplemented if the api
// lacks it, NEVER degrading to the marker.
//
// The marker is still WRITTEN (both writes on the link path) because the
// depends_on idempotence read still keys on a body marker and the repository's
// issue bodies carry the `Parent epic:` convention — but it is no longer what
// this method DIFFS on.
//
// THE FIVE-BRANCH LADDER, in precedence:
//  1. structural parent present, != proposal -> *ParentEpicConflictError naming
//     the structural parent; zero writes.
//  2. structural parent present, == proposal -> Skipped; zero writes. With
//     #2810 ledger evidence and NO marker this is instead the marker-only
//     RESUME; with evidence and a DIVERGENT marker it is a
//     *ParentEpicConflictError, never a resume (see the branch). The evidence
//     has three producers, all on this method: a failed marker PATCH after a
//     landed edge (branch 5), a failed resume PATCH (this branch), and an
//     ambiguous AddSubIssue failure whose confirm read shows the proposed
//     parent (branches 4 and 5, epicEdgeLandedAfterLinkError, #5454).
//  3. no structural parent, marker(s) present, none naming the proposal ->
//     *ParentEpicConflictError (a STATED RESIDUAL, #2237's invariant: never
//     leave the body claiming one parent while the graph holds another; the
//     issue's own fixtures all carry a MATCHING marker, so this case is
//     unaffected by #2952 and is preserved deliberately).
//  4. no structural parent, marker already naming the proposal -> TAKE THE
//     WRITE PATH (the #819/#821/#930 case): AddSubIssue runs, and the body PATCH
//     is SKIPPED because the marker is already correct.
//  5. no structural parent, no marker -> both writes.
//
// ORDER IS DELIBERATE on the write path: link first, marker second. A marker
// written before a failed link would claim a relationship that does not exist
// and would SUPPRESS the retry — the silent-wrong-state outcome. This way a
// failure between the two is loud (an error, candidate recorded failed). When
// the edge did NOT land, the next apply re-attempts the link; the residual is
// that the re-attempted AddSubIssue may be refused by GitHub (a duplicate edge,
// or the 100 sub-issue cap), which surfaces as a failed candidate rather than
// as a false "applied". When the edge DID land (the marker PATCH failed, or
// AddSubIssue's answer was lost and a confirm read shows the edge, #5454), the
// failure carries GroomingStepEpicEdgeAdded and the next apply never re-links:
// branch 2 resumes the marker alone.
func (p *Provider) groomingLinkEpic(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	parent := strings.TrimSpace(req.After.Scalar)
	want := renderParentEpicMarker(parent)
	if want == "" {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind, Detail: "no parent epic reference was proposed"}
	}
	wantRef := strings.TrimPrefix(want, "Parent epic: ")

	// THE IDEMPOTENCE QUESTION IS THE STRUCTURAL PARENT (#2952). Read it through
	// the optional extension, failing CLOSED rather than degrading to the marker.
	pr, ok := p.api.(issueParentReader)
	if !ok {
		return nil, groomingUnavailable(workmgmt.ReasonNotImplemented,
			"the api client does not implement the IssueParent primitive; an epic-link idempotence check must not fall back to the body marker", nil)
	}
	structural, err := pr.IssueParent(ctx, req.Target.Scope, repo, number)
	if err != nil {
		if errors.Is(err, forge.ErrForbidden) {
			return nil, groomingUnavailable(workmgmt.ReasonForbidden,
				"the forge refused the issue-parent read; the token needs read access to the repository's issues", err)
		}
		return nil, fmt.Errorf("workmgmt/github: resolve parent of #%d: %w", number, err)
	}
	structuralRef := ""
	if structural != nil {
		structuralRef = fmt.Sprintf("#%d", structural.Number)
	}

	issue, err := p.api.GetIssue(ctx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: read body of #%d: %w", number, err)
	}
	markers := parentEpicMarkerValues(issue.Body)
	// Observed mirrors the read side's both-surfaces shape (#2952): Scalar the
	// structural parent (the authority), List the body-marker refs (a rendering).
	var markerRefs []string
	for _, cur := range markers {
		if r := workmgmt.NormalizeIssueRef(cur); r != "" {
			markerRefs = append(markerRefs, r)
		}
	}
	observed := workmgmt.GroomingValue{Scalar: structuralRef, List: markerRefs}

	// Branches 1 & 2: a structural parent decides on its own.
	if structuralRef != "" {
		if renderParentEpicMarker(structuralRef) == want {
			// THE EPIC RESUME (#2810): the edge records the proposed parent but
			// no marker names it, AND the ledger proves THIS SYSTEM landed the
			// edge and failed the marker. Write ONLY the marker — no
			// IssueNodeID, no second AddSubIssue — and report Applied.
			//
			// Without that evidence this branch is byte-identical to its
			// pre-#2810 shape: skip, `parent epic already linked`. A marker a
			// human removed is indistinguishable from one we never wrote, and
			// settling is the fail-closed answer there.
			if req.ResumeAuthorized(workmgmt.GroomingStepEpicEdgeAdded) && !markerNames(markers, want) {
				// A DIVERGENT marker is not the half-write's shape and must not
				// be resumed over. `!markerNames` is true for BOTH an absent
				// marker and one naming a different parent, and the two need
				// opposite answers: ensureParentEpicMarker is idempotent on the
				// MARKER, not on the parent, so a body already carrying
				// `Parent epic: #other` comes back UNCHANGED — the PATCH would
				// write the same bytes and this branch would report Applied
				// while the body still claims a different parent. Refuse with
				// the same typed conflict branch 3 uses for the mirror-image
				// state, so #2237's invariant (never leave the body claiming one
				// parent while the graph holds another) holds on the resume path
				// too. The candidate is recorded FAILED with no steps_landed,
				// which also erases the stale evidence — the ledger proved we
				// landed the edge, not that this body is ours to overwrite.
				if len(markers) > 0 {
					return nil, &ParentEpicConflictError{Number: number,
						Current: strings.Join(markers, ", "), Proposed: wantRef}
				}
				updated := ensureParentEpicMarker(issue.Body, parent)
				if _, uerr := p.api.UpdateIssue(ctx, req.Target.Scope, repo, number,
					githubclient.UpdateIssueParams{Body: &updated}); uerr != nil {
					// A FAILED RESUME IS STILL A HALF-WRITE (the board arm
					// carries the mirror of this comment). A plain error would
					// settle the entry failed-WITHOUT-steps, and latest-record-
					// wins would erase the evidence that got us here — every
					// later apply would then read an empty ledger and take the
					// already-linked skip, never converging to a marker. The
					// edge is still recorded and the marker still absent, so the
					// honest record is the SAME landed step as before.
					return nil, &workmgmt.PartialGroomingWriteError{
						Steps: []workmgmt.GroomingMutationStep{workmgmt.GroomingStepEpicEdgeAdded},
						Cause: fmt.Errorf("workmgmt/github: record parent epic on #%d: %w", number, uerr),
					}
				}
				return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
					ProviderResponse: fmt.Sprintf("resumed the half-written epic link of #%d: stamped the %s marker (%s)",
						number, want, workmgmt.GroomingStepEpicEdgeAdded)}, nil
			}
			// The sub-issue edge already records the proposed parent, so
			// re-linking would be a duplicate dispatch.
			return &workmgmt.GroomingMutationResult{Skipped: true, SkipReason: "parent epic already linked",
				ProviderResponse: fmt.Sprintf("#%d is already a sub-issue of %s", number, structuralRef),
				Observed:         observed}, nil
		}
		// A CORRECTION was requested but the graph holds a different parent, and
		// this provider has no re-parent primitive (AddSubIssue only ADDS; there
		// is no removal). Surface both and let a human decide.
		return nil, &ParentEpicConflictError{Number: number, Current: structuralRef, Proposed: wantRef}
	}

	// No structural parent from here. Decide branches 3–5 from the marker.
	markerAlreadyCorrect := markerNames(markers, want)
	if len(markers) > 0 {
		if !markerAlreadyCorrect {
			// Branch 3 (stated residual): a divergent marker with no structural
			// parent is refused, not linked on the marker's authority — a marker
			// is not the relationship, and #2237's invariant forbids leaving the
			// body claiming one parent while the graph holds another.
			return nil, &ParentEpicConflictError{Number: number,
				Current: strings.Join(markers, ", "), Proposed: wantRef}
		}
	}

	// Branches 4 (marker already correct) and 5 (no marker) both WRITE the edge:
	// the structural link is genuinely absent, so this is the real fix.
	childNodeID, err := p.api.IssueNodeID(ctx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: resolve issue #%d: %w", number, err)
	}
	if err := p.linkEpic(ctx, req.Target.Scope, repo, parent, childNodeID); err != nil {
		if p.epicEdgeLandedAfterLinkError(ctx, pr, req, repo, number, want, err) {
			// THE LOST-RESPONSE HALF-WRITE (#5454): AddSubIssue failed
			// ambiguously and a fresh read shows the proposed edge, so the edge
			// landed and only its answer was lost. Record that as ledger
			// evidence and stay FAILED in this apply (the #5225 pin: no in-apply
			// re-settle, no marker written here). The next apply's branch-2
			// resume stamps the marker for branch 5; branch 4's marker is
			// already correct, so the next apply settles already_applied.
			// Cause stays the ORIGINAL link error so the audit row still names
			// the 502.
			return nil, &workmgmt.PartialGroomingWriteError{
				Steps: []workmgmt.GroomingMutationStep{workmgmt.GroomingStepEpicEdgeAdded},
				Cause: err,
			}
		}
		return nil, err
	}
	if !markerAlreadyCorrect {
		// Branch 5 only: the marker is absent, so stamp it. Branch 4's marker is
		// already correct, so the body PATCH is SKIPPED — the edge was the
		// missing half.
		updated := ensureParentEpicMarker(issue.Body, parent)
		if _, err := p.api.UpdateIssue(ctx, req.Target.Scope, repo, number,
			githubclient.UpdateIssueParams{Body: &updated}); err != nil {
			// HALF-WRITTEN (#2810): linkEpic SUCCEEDED above, so the structural
			// edge IS recorded and only the marker write failed. The typed error
			// carries that as ledger evidence, so the next apply resumes the
			// marker instead of settling the candidate as already-linked and
			// never converging to a marker-bearing body.
			return nil, &workmgmt.PartialGroomingWriteError{
				Steps: []workmgmt.GroomingMutationStep{workmgmt.GroomingStepEpicEdgeAdded},
				Cause: fmt.Errorf("workmgmt/github: record parent epic on #%d: %w", number, err),
			}
		}
	}
	return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
		ProviderResponse: fmt.Sprintf("linked #%d as a sub-issue of %s", number, parent)}, nil
}

// epicEdgeLandedAfterLinkError reports whether a FAILED linkEpic nonetheless
// landed the proposed sub-issue edge (#5454), so groomingLinkEpic can record
// GroomingStepEpicEdgeAdded as #2810 ledger evidence instead of leaving the
// next apply an evidence-less "linked, NO marker" item it must settle
// already_applied.
//
// WHAT THE EVIDENCE PROVES: this system issued the AddSubIssue, the answer was
// lost (a 5xx, a 429 or a transport fault while the apply ctx was live), and a
// fresh read made straight after shows the item's structural parent is THE
// PROPOSED parent. It is claimed ONLY in that case, in four gates:
//
//  1. THE PHASE. The error must have come from the AddSubIssue call itself
//     (linkEpic tags it *subIssueLinkError, provider.go), never from linkEpic's
//     earlier parent IssueNodeID lookup: a failed lookup never issued the
//     write, so an edge seen afterwards was written by someone else and is not
//     this system's half-write.
//  2. THE AMBIGUITY. groomingErrorTransient decides it. A deterministic refusal
//     (403/404/422, a GraphQL `errors` envelope wrapped as ErrValidation, the
//     provider's typed refusals) or an expired apply ctx means the outcome is
//     not in doubt, so no confirm read runs.
//  3. THE CONFIRM READ. A failed or empty IssueParent read fails closed to the
//     evidence-less failure.
//  4. THE PARENT. Only an edge naming the proposed parent counts.
//
// STATED RESIDUALS, each left evidence-less, so the next groom settles the
// item already_applied with no `Parent epic:` marker (#2810's fail-closed
// answer):
//   - a double fault: the confirm read fails too;
//   - an expired apply ctx, which gate 2 refuses before any read;
//   - an edge landed under a NON-ambiguous error (gate 2);
//   - a read-after-write race: the confirm read runs immediately, so an edge
//     that lands moments AFTER the 502 or timeout is missed;
//   - items already left edge-without-marker by failed rows written BEFORE this
//     fix carry no evidence and are NOT healed.
//
// A human linking the SAME parent inside the 502 window is indistinguishable
// from our own edge and is recorded as evidence; the only consequence is a
// marker that agrees with the graph.
func (*Provider) epicEdgeLandedAfterLinkError(ctx context.Context, pr issueParentReader, req workmgmt.GroomingMutationRequest, repo forge.RepoRef, number int, want string, linkErr error) bool {
	if !errors.As(linkErr, new(*subIssueLinkError)) {
		return false
	}
	if !groomingErrorTransient(ctx, linkErr) {
		return false
	}
	landed, err := pr.IssueParent(ctx, req.Target.Scope, repo, number)
	if err != nil || landed == nil {
		return false
	}
	return renderParentEpicMarker(fmt.Sprintf("#%d", landed.Number)) == want
}

// parentEpicMarkerRE matches the `Parent epic:` body marker line and captures
// the reference. Line-anchored and case-insensitive, like
// dependsOnMarkerRE, so the marker is found wherever it sits in the body. It
// is the single source of truth for the marker shape, paired with
// renderParentEpicMarker so the write and the read cannot drift.
var parentEpicMarkerRE = regexp.MustCompile(`(?im)^Parent epic:\s*(.+)$`)

// renderParentEpicMarker renders the marker line for ref as
// `Parent epic: #N`, normalizing a bare `N` to `#N` so a suggested fix written
// either way persists in ONE shape. Returns "" for an empty ref.
func renderParentEpicMarker(ref string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "#"))
	if s == "" {
		return ""
	}
	return "Parent epic: #" + s
}

// ensureParentEpicMarker appends the marker line to body when body does not
// already carry one. Idempotent on the MARKER: a body that already has a
// `Parent epic:` line is returned UNCHANGED, so re-applying never
// double-stamps it.
//
// Its unchanged return is NOT an "already linked to this parent" signal and
// must not be read as one — it is marker-shaped, not parent-valued, so a body
// naming a DIFFERENT parent also comes back unchanged. groomingLinkEpic
// therefore discriminates on the marker VALUES (parentEpicMarkerValues) before
// calling this, and only reaches it once no marker exists.
func ensureParentEpicMarker(body, ref string) string {
	marker := renderParentEpicMarker(ref)
	if marker == "" {
		return body
	}
	if parentEpicMarkerRE.MatchString(body) {
		return body
	}
	if strings.TrimSpace(body) == "" {
		return marker
	}
	return strings.TrimRight(body, "\n") + "\n\n" + marker
}

// markerNames reports whether any of the body's `Parent epic:` marker values
// renders to the SAME marker line as want. It is the one marker-vs-proposal
// comparison, shared by the branch-4 discrimination and the branch-1 resume so
// the two cannot answer "is the marker already correct?" differently.
func markerNames(markers []string, want string) bool {
	for _, cur := range markers {
		if renderParentEpicMarker(cur) == want {
			return true
		}
	}
	return false
}

// parentEpicMarkerValues returns the reference on EVERY `Parent epic:` body
// line, in body order, or nil when the body carries none. groomingLinkEpic
// needs all of them, not just the first: a body carrying two marker lines is
// malformed but real, and an already-linked test that looked only at the first
// would refuse a link the body already records further down.
func parentEpicMarkerValues(body string) []string {
	var out []string
	for _, m := range parentEpicMarkerRE.FindAllStringSubmatch(body, -1) {
		if v := strings.TrimSpace(m[1]); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// groomingAddDependsOn records a depends_on edge on the item's body, MERGING it
// into any marker line the body already carries (#2860). It calls the amend
// path's appendDependsOnRef, NOT the filing path's ensureDependsOnMarker, whose
// coarser PRESENCE check refused every SECOND edge out of an item and reported
// that refusal as an ordinary no-op — the 0/8 apply rate this issue removes.
// The question is MEMBERSHIP (is THIS ref already recorded?), not presence (is
// there a marker at all?), which is what the layer above already asks.
//
// The `depends_on ref already present` skip below is reachable only when the
// CORE and the PROVIDER DISAGREE — ApplyGrooming's groomingSatisfied asks the
// same membership question BEFORE dispatch and short-circuits to
// `already_applied`, so a body would have to be mutated between that read and
// this write to reach here. It is defence in depth, and is pinned by a unit
// test on appendDependsOnRef rather than end to end through ApplyGrooming.
func (p *Provider) groomingAddDependsOn(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	dep := strings.TrimSpace(req.After.Scalar)
	if dep == "" {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind, Detail: "no depends_on reference was proposed"}
	}
	issue, err := p.api.GetIssue(ctx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: read body of #%d: %w", number, err)
	}
	updated, changed := appendDependsOnRef(issue.Body, dep)
	observed := workmgmt.GroomingValue{Scalar: dep}
	if !changed {
		return &workmgmt.GroomingMutationResult{Skipped: true, SkipReason: "depends_on ref already present",
			ProviderResponse: fmt.Sprintf("#%d already records depends_on %s", number, dep),
			Observed:         observed}, nil
	}
	if _, err := p.api.UpdateIssue(ctx, req.Target.Scope, repo, number,
		githubclient.UpdateIssueParams{Body: &updated}); err != nil {
		return nil, fmt.Errorf("workmgmt/github: record depends_on on #%d: %w", number, err)
	}
	return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
		ProviderResponse: fmt.Sprintf("recorded depends_on %s on #%d", dep, number)}, nil
}

// groomingCloseIssue closes the item with the kind's state_reason. The reason
// vocabulary is a map lookup rather than an inline conditional so a close kind
// added without a reason fails loud here instead of closing as `completed`,
// which would misreport a de-duplicated issue as delivered work.
func (p *Provider) groomingCloseIssue(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	reason, ok := closeStateReasons[req.Kind]
	if !ok {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind, Detail: "no close state_reason is mapped for this kind"}
	}
	state := "closed"
	if _, err := p.api.UpdateIssue(ctx, req.Target.Scope, repo, number,
		githubclient.UpdateIssueParams{State: &state, StateReason: &reason}); err != nil {
		return nil, fmt.Errorf("workmgmt/github: close #%d as %s: %w", number, reason, err)
	}
	return &workmgmt.GroomingMutationResult{Applied: true,
		Observed:         workmgmt.GroomingValue{Scalar: "closed"},
		ProviderResponse: fmt.Sprintf("closed #%d as %s", number, reason)}, nil
}

// groomingMoveCard executes a board move (board_place and icebox alike),
// re-checking the expected-source set PROVIDER-SIDE as defence in depth before
// writing — the same never-fight-the-human courtesy Transition applies, and
// the reason icebox is routed through this method rather than a bespoke one
// (approval condition I2).
//
// The card write itself reuses placeIssueOnBoard, the shared add-item +
// set-single-select routine File uses. That resolves the project fields a
// second time (this method already resolved them for the pre-check); the
// duplicate round trip is accepted deliberately in exchange for having ONE
// board-write routine rather than a second copy that could drift from it.
func (p *Provider) groomingMoveCard(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	column := strings.TrimSpace(req.After.Scalar)
	if column == "" {
		// For icebox this is the no-icebox-column case ApplyGrooming already
		// refuses upstream (GroomingSkipIceboxColumnUnavailable). Reaching it
		// here means a caller bypassed that, so it is a typed refusal, never a
		// misroute to some other column (approval condition I5).
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind,
			Detail: "no target board column was resolved; an icebox move needs an icebox column configured in the conventions"}
	}
	proj := req.Target.Project
	if proj == nil {
		return nil, groomingUnavailable(workmgmt.ReasonNoProjectConfigured,
			"a board move was requested but the target carries no project connection; configure work_management.project in the repo conventions", nil)
	}
	boardCtx := ctx
	if proj.OwnerType == "user" {
		// User-owned Projects v2 cannot be written with an App installation
		// token (#1114). Transition degrades to a best-effort skip there; a
		// MUTATION must not silently do nothing, so fail typed.
		if !p.api.ProjectsTokenConfigured() {
			return nil, groomingUnavailable(workmgmt.ReasonNoProjectsToken,
				"the project board is user-owned, which a GitHub App installation token cannot reach; set FISHHAWKD_PROJECTS_TOKEN to a project-scoped token", nil)
		}
		boardCtx = githubclient.WithProjectsToken(ctx)
	}

	coord := githubclient.ProjectCoord{Owner: proj.Owner, OwnerType: proj.OwnerType, Number: proj.Number}
	meta, err := p.api.ProjectFields(boardCtx, req.Target.Scope, coord, statusFieldName)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: resolve project fields: %w", err)
	}
	// THE ONE COLUMN VALIDATION, and it is deliberately the ONLY one: the
	// resolved option id is BOUND here and reused by the resume write below,
	// rather than looked up a second time at that write. A second lookup could
	// go unguarded (and did, until this was hoisted), sending an EMPTY optionId
	// to SetProjectItemSingleSelect against a board whose option was renamed
	// away — the induction the live-validation walk in README.md recommends.
	// Binding once makes that unrepresentable instead of merely checked twice.
	optionID, ok := meta.StatusOptions[column]
	if !ok {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind,
			Detail: fmt.Sprintf("target column %q is not a %s option on the project; available: %s",
				column, statusFieldName, strings.Join(sortedKeys(meta.StatusOptions), ", "))}
	}
	nodeID, err := p.api.IssueNodeID(boardCtx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: resolve issue #%d: %w", number, err)
	}
	item, err := p.api.ProjectItemStatus(boardCtx, req.Target.Scope, nodeID, meta.ProjectID, statusFieldName)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: read project item status for #%d: %w", number, err)
	}
	observed := workmgmt.GroomingValue{Scalar: item.Status}
	// THE RESUME MIRROR (#2810). groomingSourceAllows itself is NOT edited — the
	// icebox arm and the never-fight-the-human arm stay byte-identical — and the
	// resume is OR-ed in alongside it, so a refusal is widened only by POSITIVE
	// ledger evidence that this system left the card half-placed.
	resuming := groomingResumeAllows(req, item)
	if !groomingSourceAllows(req.ExpectedFrom, item, req.States) && !resuming {
		// REFUSED, not skipped (#2860): a board move the provider DECLINED to
		// perform because a human placed the card elsewhere. That is not an
		// idempotent no-op and must not read as one in the audit.
		return &workmgmt.GroomingMutationResult{Refused: true, RefuseReason: "manual_placement_preserved",
			ProviderResponse: fmt.Sprintf("#%d sits at %q, outside the expected source set", number, labelOrUnset(item.Status)),
			Observed:         observed}, nil
	}
	if item.OnBoard && item.Status == column {
		return &workmgmt.GroomingMutationResult{Skipped: true, SkipReason: "already at target column",
			ProviderResponse: fmt.Sprintf("#%d is already at %q", number, column), Observed: observed}, nil
	}
	// The ORIGINAL ctx, not boardCtx, and that is correct: placeIssueOnBoard
	// OWNS the projects-token routing for its own calls — it re-applies
	// githubclient.WithProjectsToken itself for a user-owned board, because a
	// GitHub App installation token cannot write user-owned Projects v2
	// (#1114). Wrapping here would be redundant, not safer. Recorded at the
	// call site because the asymmetry with groomingSetField (which threads its
	// own wrapped ctx into its own write) reads as a bug from a diff, and has
	// been raised as one. TestApplyGroomingMutation_BoardWriteUsesTheProjectsToken
	// asserts the write actually receives the opt-in, so this is a covered
	// claim rather than a comment asserting its own correctness.
	if resuming {
		// THE RESUME WRITE: set the column DIRECTLY against the item id the
		// pre-write ProjectItemStatus read already returned — the same primitive
		// groomingSetField uses in production — instead of re-entering
		// placeIssueOnBoard.
		//
		// WHY NOT RE-ADD. The card is already on the board, so re-adding it is
		// both unnecessary and a NEW third-party semantic claim (that
		// addProjectV2ItemById is idempotent for an already-added card) that
		// #2810 deliberately does not make. The convergence test asserts NO
		// AddItem call is made on the resuming apply, so that is a covered
		// property rather than a comment asserting its own correctness.
		//
		// optionID is the one the pre-write validation above already resolved
		// and PROVED present, so this write can never carry an empty option id.
		if err := p.api.SetProjectItemSingleSelect(boardCtx, req.Target.Scope, meta.ProjectID, item.ItemID, meta.FieldID, optionID); err != nil {
			// A FAILED RESUME IS STILL A HALF-WRITE, and must say so. Returning
			// a plain error here would settle the entry with a
			// failed-WITHOUT-steps record, and under the latest-record-wins
			// bound that erases the very evidence this resume depends on —
			// every later apply would then see an empty ledger and fall back to
			// the permanent manual_placement_preserved refusal, reintroducing
			// the non-convergence #2810 exists to fix. The shape on the forge is
			// UNCHANGED (still on-board, still column-unset), so the honest
			// record is the SAME landed step the first failure recorded.
			return nil, &workmgmt.PartialGroomingWriteError{
				Steps: []workmgmt.GroomingMutationStep{workmgmt.GroomingStepBoardItemAdded},
				Cause: fmt.Errorf("workmgmt/github: resume column write on #%d: %w", number, err),
			}
		}
		return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
			ProviderResponse: fmt.Sprintf("resumed the half-written board placement of #%d: set the column to %q (%s)",
				number, column, workmgmt.GroomingStepBoardItemAdded)}, nil
	}
	if err := placeIssueOnBoard(ctx, p.api, req.Target.Scope, proj, column,
		&githubclient.CreatedIssue{Number: number, NodeID: nodeID}); err != nil {
		// CONVERT the board half-write into the provider-neutral ledger
		// evidence the apply layer stamps onto the audit row (#2810). Any other
		// error is returned UNCHANGED.
		var step *boardPlacementStepError
		if errors.As(err, &step) {
			return nil, &workmgmt.PartialGroomingWriteError{
				Steps: []workmgmt.GroomingMutationStep{step.Landed},
				Cause: step.Cause,
			}
		}
		return nil, err
	}
	return &workmgmt.GroomingMutationResult{Applied: true, Observed: observed,
		ProviderResponse: fmt.Sprintf("moved #%d to %q", number, column)}, nil
}

// groomingResumeAllows is the PROVIDER-SIDE mirror of the core's board resume
// arm (#2810): the same four conditions, asked of the provider's own read.
//
// It is defence in depth, not a second decision: the core has already decided,
// and mirroring rather than re-deriving is what keeps the two layers from
// disagreeing about the same question. It fails CLOSED on every degenerate
// input, and — critically — requires POSITIVE ledger evidence in ResumeSteps, so
// a direct ApplyGroomingMutation call that bypasses the core cannot resume.
func groomingResumeAllows(req workmgmt.GroomingMutationRequest, item *githubclient.ProjectItemStatus) bool {
	if item == nil || !req.Kind.BoardPlacement() {
		return false
	}
	if len(req.ExpectedFrom) != 0 {
		// The icebox arm: a single-step move of an already-boarded card, which
		// has no partial-write shape to resume. Never rerouted.
		return false
	}
	if !item.OnBoard || strings.TrimSpace(item.Status) != "" {
		return false
	}
	return req.ResumeAuthorized(workmgmt.GroomingStepBoardItemAdded)
}

// groomingSourceAllows is the provider-side expected-source re-check, applied
// to EVERY board-placement kind including icebox. It mirrors
// workmgmt.groomingPlacementAllowed exactly: an EMPTY expected-source set is a
// placement of an OFF-BOARD item, which proceeds only while the item is
// genuinely off-board; a non-empty set requires the card's current column to
// reverse-map to a canonical state in the set.
//
// It is deliberately NOT sourceAllows (Transition's helper), which treats an
// unset status as Backlog so a fresh card still advances. A grooming apply
// must not infer a state that was never set: an icebox move is destructive,
// and inferring Backlog for an unset column would park a card whose real state
// nobody has declared.
func groomingSourceAllows(expectedFrom []string, item *githubclient.ProjectItemStatus, states map[string]string) bool {
	if item == nil {
		return false
	}
	if len(expectedFrom) == 0 {
		return !item.OnBoard
	}
	if !item.OnBoard {
		return false
	}
	current := workmgmt.CanonicalStateForOption(states, item.Status)
	for _, s := range expectedFrom {
		if s == current {
			return true
		}
	}
	return false
}

// groomingSetField writes a board FIELD VALUE for the three value-set kinds.
//
// It is a FIELD WRITE, not a positional reorder (approval condition I3): this
// provider exposes no positional primitive, so a rank_set changes the Rank
// field's value and leaves the board's own item order untouched. The value
// must be one of the field's configured single-select options; anything else
// is a typed refusal rather than a guess at the nearest option.
func (p *Provider) groomingSetField(ctx context.Context, req workmgmt.GroomingMutationRequest,
	repo forge.RepoRef, number int) (*workmgmt.GroomingMutationResult, error) {
	fieldName, ok := groomingFieldNames[req.Kind]
	if !ok {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind, Detail: "no board field is mapped for this kind"}
	}
	value := strings.TrimSpace(req.After.Scalar)
	if value == "" {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind,
			Detail: fmt.Sprintf("no %s value was proposed", fieldName)}
	}
	proj := req.Target.Project
	if proj == nil {
		return nil, groomingUnavailable(workmgmt.ReasonNoProjectConfigured,
			"a board field write was requested but the target carries no project connection; configure work_management.project in the repo conventions", nil)
	}
	if proj.OwnerType == "user" {
		if !p.api.ProjectsTokenConfigured() {
			return nil, groomingUnavailable(workmgmt.ReasonNoProjectsToken,
				"the project board is user-owned, which a GitHub App installation token cannot reach; set FISHHAWKD_PROJECTS_TOKEN to a project-scoped token", nil)
		}
		ctx = githubclient.WithProjectsToken(ctx)
	}
	coord := githubclient.ProjectCoord{Owner: proj.Owner, OwnerType: proj.OwnerType, Number: proj.Number}
	meta, err := p.api.ProjectFields(ctx, req.Target.Scope, coord, fieldName)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: resolve %s field: %w", fieldName, err)
	}
	optionID, ok := meta.StatusOptions[value]
	if !ok {
		return nil, &UnsupportedGroomingKindError{Kind: req.Kind,
			Detail: fmt.Sprintf("value %q is not a %s option on the project; available: %s",
				value, fieldName, strings.Join(sortedKeys(meta.StatusOptions), ", "))}
	}
	nodeID, err := p.api.IssueNodeID(ctx, req.Target.Scope, repo, number)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: resolve issue #%d: %w", number, err)
	}
	item, err := p.api.ProjectItemStatus(ctx, req.Target.Scope, nodeID, meta.ProjectID, fieldName)
	if err != nil {
		return nil, fmt.Errorf("workmgmt/github: read project item for #%d: %w", number, err)
	}
	if !item.OnBoard {
		// REFUSED, not skipped (#2860): the requested field write did not
		// happen and the value was not already correct — there is no card to
		// write it to. An operator reading `skipped` would read that as
		// already-satisfied.
		return &workmgmt.GroomingMutationResult{Refused: true, RefuseReason: "not on board",
			ProviderResponse: fmt.Sprintf("#%d carries no card on the project, so there is no %s field to write", number, fieldName)}, nil
	}
	if err := p.api.SetProjectItemSingleSelect(ctx, req.Target.Scope, meta.ProjectID, item.ItemID, meta.FieldID, optionID); err != nil {
		return nil, fmt.Errorf("workmgmt/github: set %s field on #%d: %w", fieldName, number, err)
	}
	return &workmgmt.GroomingMutationResult{Applied: true,
		Observed:         workmgmt.GroomingValue{Scalar: item.Status},
		ProviderResponse: fmt.Sprintf("set %s on #%d to %q", fieldName, number, value)}, nil
}
