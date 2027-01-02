// Package concern persists the durable review-concern lifecycle behind
// stable concern IDs (E22.X / #964). Every plan_reviewed /
// implement_reviewed verdict's concerns[] is recorded here with a
// server-minted UUID and the audit sequence of the originating review
// entry, so fix-up routing addresses concerns by stable ID instead of a
// flattened positional index (ambiguous once multiple heterogeneous
// review entries exist per stage). The audit payload remains the
// authoritative record; this store is a derived index over it —
// persistence is best-effort/warn-only around the audit appends.
//
// One lifecycle edge is deliberately NOT terminal: superseded ->
// addressed_pending (E45.83 / #3618). A retry discards the prior attempt's
// open implement-review concerns by superseding them, which is correct — they
// were raised against a tree that no longer exists — but the discarded rows
// must stay RECOVERABLE, because the defects they name may well survive the
// retry. So an operator fix-up may route a superseded implement-stage concern
// back into the open set with its reviewer, round and severity intact. It
// stays CLOSED until that happens (IsOpen() is false for superseded), so no
// open-concern surface, merge-gate count or auto-resolve path observes a
// difference until the operator deliberately routes the id.
//
// Mirrors scopeamendment's layout: domain types + Repository here,
// queries.sql + sqlc-generated ./db, postgres.go implementing the
// Repository against pgx.
package concern

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// State is one concern's lifecycle position. The full enum ships now —
// waived's production writer is the operator waive verb; superseded's is
// the plan-gate revise handler (fishhawk_revise_plan, #2065), which
// supersedes a plan stage's open plan-review concerns when a revise
// re-plans in place. Defining the full enum up front means each such
// writer needs no schema or enum change.
type State string

// States. Raised is the creation state. The open states (raised,
// addressed_pending, reopened) are the ones the run-status surface
// lists and fix-up routing accepts by default. waived, deferred, and
// addressed_by_condition are terminal: waived is the operator "this does
// not block" judgment, deferred
// the operator "file a follow-up and resolve" verb (E22.X / #1202) — a
// concern converted into a tracked work item, its state_reason naming the
// filed issue — and addressed_by_condition the condition-claim resolution
// (E48.9 / #1956): a plan-stage concern whose binding approval condition
// one implement review confirmed delivered, its state_reason naming the
// claiming approval and confirming review.
//
// superseded is CLOSED but NOT terminal (E45.83 / #3618). It is the
// re-review supersession — a prior-revision plan-review concern superseded
// when the plan-gate revise handler (fishhawk_revise_plan, #2065) re-plans a
// plan stage in place, or a prior attempt's open implement-review concerns
// discarded when a retry re-runs the stage (#3593). It has exactly ONE
// outgoing edge, superseded -> addressed_pending, so an operator fix-up can
// re-route a discarded concern back into the open set; every other exit is
// refused.
const (
	StateRaised               State = "raised"
	StateAddressedPending     State = "addressed_pending"
	StateAddressed            State = "addressed"
	StateReopened             State = "reopened"
	StateWaived               State = "waived"
	StateSuperseded           State = "superseded"
	StateDeferred             State = "deferred"
	StateAddressedByCondition State = "addressed_by_condition"
)

// StageKind values for the stage a concern originated from.
const (
	StageKindPlan      = "plan"
	StageKindImplement = "implement"
)

// Errors callers switch on.
var (
	// ErrNotFound means no concern row matches the lookup.
	ErrNotFound = errors.New("concern: not found")

	// ErrLabelConflict means ApplyLabel's optimistic guard matched no row: the
	// concern's judgement or duplicate_of changed between the caller's read
	// and the write (a concurrent relabel), so the label was NOT applied.
	ErrLabelConflict = errors.New("concern: label conflict: judgement or duplicate_of changed since it was read")

	// ErrDuplicateTargetNotInRun is the sentinel a duplicate_of refusal under
	// JudgementRuleDuplicateOfNotFound unwraps to (E94.8 / #4841, M1): the
	// target is missing OR belongs to another run, indistinguishably. It is
	// deliberately NOT ErrNotFound, so a target that vanishes between a
	// caller's pre-check and ApplyLabel maps to the same 400 duplicate_of rule
	// and never to the labelled concern's 404.
	ErrDuplicateTargetNotInRun = errors.New("concern: duplicate_of target is not a concern of this run")
)

// InvalidTransitionError reports a state-machine violation. It is a
// distinct type (not a sentinel) so callers can log the from/to pair —
// notably the deferred re-review threading, which must surface (never
// silently swallow) a confirm that arrives after a reopen.
type InvalidTransitionError struct {
	From State
	To   State
}

func (e InvalidTransitionError) Error() string {
	return fmt.Sprintf("concern: invalid transition %s -> %s", e.From, e.To)
}

// validTransitions is the concern state machine. It encodes REOPEN WINS
// OVER CONFIRM, order-independently:
//
//   - addressed -> reopened is VALID: a reopen applies even after a
//     confirm landed first;
//   - reopened -> addressed is ABSENT: a confirm arriving after a reopen
//     is rejected with InvalidTransitionError (the caller logs it), never
//     a silent downgrade — and a reopen is NEVER warn-dropped.
//
// addressed (confirm) is only reachable from addressed_pending. A
// reopened concern can be routed through another fix-up
// (reopened -> addressed_pending). waived/superseded/deferred are
// reachable from every open state (the operator waive and
// defer verbs' edges, and the revise/retry supersessions).
// addressed_by_condition (E48.9 / #1956) is likewise
// reachable from every open state — a plan-stage concern
// whose binding approval condition an implement review confirmed. It is
// deliberately NOT reachable from addressed: an already-confirmed concern
// needs no condition resolution.
//
// waived, deferred and addressed_by_condition are genuinely TERMINAL: no
// outgoing edge at all. superseded is the ONE closed state that is not
// (E45.83 / #3618): it carries exactly one edge, superseded ->
// addressed_pending, so an operator fix-up can re-route a retry-discarded
// concern back into the open set with its reviewer, round and severity
// intact, and the existing delta-verification machinery then tracks it to
// closure like any routed concern. Deliberately absent are
// superseded -> addressed (a discarded concern was never answered, so it
// cannot be confirmed), -> reopened (re-routing goes through
// addressed_pending, the state the fix-up machinery keys on), and
// -> waived / deferred / addressed_by_condition (a closed concern needs no
// second disposition). State.IsOpen() is UNCHANGED — superseded still
// reports false — so this edge is invisible to every open-concern surface
// until an operator deliberately routes the id.
var validTransitions = map[State]map[State]struct{}{
	StateRaised: {
		StateAddressedPending:     {},
		StateWaived:               {},
		StateSuperseded:           {},
		StateDeferred:             {},
		StateAddressedByCondition: {},
	},
	StateAddressedPending: {
		StateAddressed:            {},
		StateReopened:             {},
		StateWaived:               {},
		StateSuperseded:           {},
		StateDeferred:             {},
		StateAddressedByCondition: {},
	},
	StateAddressed: {
		StateReopened: {},
	},
	StateReopened: {
		StateAddressedPending:     {},
		StateWaived:               {},
		StateSuperseded:           {},
		StateDeferred:             {},
		StateAddressedByCondition: {},
	},
	StateWaived: {},
	// The ONE edge out of a closed state (E45.83 / #3618): an operator fix-up
	// re-routing a retry-discarded implement-review concern. Reachable only
	// through MarkAddressedPending, whose production caller already scopes ids
	// to implement-stage concerns of the fix-up's target stage.
	StateSuperseded: {
		StateAddressedPending: {},
	},
	StateDeferred:             {},
	StateAddressedByCondition: {},
}

// Transition validates a state change against the lifecycle machine.
// Returns InvalidTransitionError when the edge does not exist.
func Transition(from, to State) error {
	if _, ok := validTransitions[from][to]; !ok {
		return InvalidTransitionError{From: from, To: to}
	}
	return nil
}

// IsOpen reports whether the state counts as unresolved: listed by the
// run-status surface and addressable by fix-up routing. The closed
// states (addressed, waived, superseded, deferred, addressed_by_condition)
// return false — a deferred concern has been converted into a follow-up
// work item, and an addressed_by_condition concern's binding approval
// condition has been confirmed delivered, so neither appears on the
// open-concerns surface.
//
// superseded returns false here even though it now carries one outgoing
// edge (E45.83 / #3618): a retry-discarded concern is NOT open, it is
// closed-and-recoverable. Widening IsOpen would put discarded concerns back
// on every open-concern surface and back into the merge-gate count, which is
// exactly the noise the supersede exists to remove; the recovery path is the
// operator explicitly naming the id in a fix-up, not a state reclassification.
// The run-status surface instead reports how many were discarded
// (concerns.superseded_implement) and the gate view's settled[] ledger carries
// their full rows.
func (s State) IsOpen() bool {
	switch s {
	case StateRaised, StateAddressedPending, StateReopened:
		return true
	}
	return false
}

// Concern is one persisted reviewer concern.
type Concern struct {
	ID                   uuid.UUID
	RunID                uuid.UUID
	StageID              uuid.UUID
	StageKind            string
	OriginReviewSequence int64
	ReviewerModel        *string
	Severity             string
	Category             string
	Note                 string
	State                State
	StateReason          string
	// SuggestedPatch is the reviewer-emitted unified diff that mechanically
	// resolves the concern (#1165), empty when the reviewer left it absent.
	// Persisted verbatim; it is the input to the near-deterministic fix-up
	// apply path.
	SuggestedPatch string
	// NewEvidence is the reviewer's supporting evidence for the concern,
	// mirroring planreview.Concern.NewEvidence (#1913). Named for its
	// re-litigation-disarm role — a non-empty NewEvidence lets a re-raise of a
	// settled concern through the guard — but reviewers write substantive
	// backing here on first-round concerns too, which is why every operator
	// read surface renders it (E60.8 / #2353). Empty is the common case;
	// every row minted before migration 0069 reads ''.
	NewEvidence string
	// SettledRef is the stable id of the settled concern this one re-raises,
	// mirroring planreview.Concern.SettledRef (#1913). Empty for a concern
	// that re-raises nothing (the common case), and '' for every row minted
	// before migration 0069.
	SettledRef string
	// ReviewerRole names WHICH reviewer raised the concern (E55.10 / #3755):
	// a reviewer persona's name, ReviewerRoleStandard for the stage's standard
	// reviewer, or '' — UNATTRIBUTED — for every row minted before migration
	// 0092 and any concern written by a path that names no role. Stored
	// verbatim (no backfill: a legacy row's role is unknowable). Compare
	// identities through NormalizedReviewerRole, never on the raw value.
	ReviewerRole string
	// QuoteUnverified is true when the reviewer quoted a document passage the
	// server could NOT find in the text it injected into that invocation; the
	// concern was demoted to low at ingest (E55.10 / #3755). false for every
	// row minted before migration 0092.
	QuoteUnverified bool
	// SeverityClampedFrom is the reviewer's original severity when ingest
	// lowered it (persona severity_cap clamp or an unverified quote), '' when
	// untouched and for every row minted before migration 0092.
	SeverityClampedFrom string
	// Provenance records who minted the concern when it was NOT a model
	// reviewer's verdict (E80.3 / #3760): ProvenanceServerCheck for a concern
	// the server synthesized from a deterministic check, ProvenanceFirstOfficer
	// for a server-converted blocking first-officer finding (E85.6 / #4148),
	// '' for a row written by a reviewer verdict, an operator fix-up or a
	// captain's crew conversion — and for every row minted before migration
	// 0094. Read the server-check case through IsServerCheck.
	Provenance string
	// CheckKey is the server check's de-duplication key (E80.3 / #3760), so a
	// re-run of the same check across review rounds does not mint a duplicate
	// row. '' for every non-server_check row.
	CheckKey string
	// Outcome is the concern's recorded outcome (E94.1 / #4692, ADR-117 D1),
	// orthogonal to State: OutcomeCarried on a decomposition child's concern
	// copied into its parent's ledger, OutcomeOpenAtMerge on a concern still
	// open (or superseded) when its run merged, OutcomeFixed on a concern a
	// system writer closed (E94.2 / #4693), '' when none is recorded — every
	// row minted before migration 0112. The carried / open_at_merge writes
	// never touch State, StateReason or UpdatedAt; fixed is written WITH its
	// transition (ApplyDisposition, or ApplyHumanDisposition for a human
	// resolve) and cleared by a move back into an open state; waived and
	// deferred are written with their human verb's transition
	// (ApplyHumanDisposition, E94.7 / #4840). It is never rendered into a
	// review prompt.
	Outcome Outcome
	// RolledUpFrom is, on a parent copy imported at a decomposed parent's
	// fan-in (E94.1 / #4692, ADR-117 D2), the id of the child concern it was
	// copied from; nil on every other row.
	RolledUpFrom *uuid.UUID
	// Judgement is the stored HUMAN judgement of the concern (E94.2 / #4693,
	// ADR-117 D1), orthogonal to State and Outcome. Stored verbatim from the
	// tolerant judgement column; read it through NormalizeJudgement (or, for a
	// duplicate, ResolveJudgements). Every row minted before migration 0114,
	// and every row only a system writer has touched, reads JudgementUnlabelled:
	// system writers never write it. The four human verbs write it through
	// ApplyHumanDisposition (E94.7 / #4840); a later human verb overwrites it.
	// It is never rendered into a review prompt.
	Judgement Judgement
	// JudgementActorKind names who recorded Judgement (the user|agent kind the
	// verb's audit row carries), '' when nobody has.
	JudgementActorKind string
	// JudgementDelegated is true when the judgement was recorded under a
	// delegation.
	JudgementDelegated bool
	// JudgementBulk is true if and only if one human judgement covered more
	// than one concern in one request: a bulk waive or a resolve naming more
	// than one id (E94.7 / #4840, FO ruling D2 — COUNT-based, not verb-based).
	// A bulk verb called with one id is an individual judgement and records
	// false. The verb fact lives elsewhere: the concern_waived audit row's
	// bulk_waive:true marks a bulk-waive call whatever its count.
	JudgementBulk bool
	// JudgementBackfill is true when the judgement was recorded after the
	// fact rather than by the verb that dispositioned the concern; the human
	// verbs write false.
	JudgementBackfill bool
	// TradeoffCost is the stated cost of a JudgementTradeoff, '' otherwise.
	TradeoffCost string
	// DuplicateOf is the id of an earlier same-run concern this one duplicates,
	// nil otherwise. A duplicate's effective judgement is its chain root's
	// (ResolveJudgements) and its effective outcome duplicate_of:<id>
	// (EffectiveOutcome).
	DuplicateOf *uuid.UUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// EffectiveOutcome is the outcome a read surface reports (E94.2 / #4693,
// ADR-117 D1): DuplicateOutcomePrefix + the target id for a duplicate, the
// stored Outcome otherwise (” when none is recorded).
func (c Concern) EffectiveOutcome() string {
	if c.DuplicateOf != nil {
		return DuplicateOutcomePrefix + c.DuplicateOf.String()
	}
	return string(c.Outcome)
}

// Outcome is a concern's recorded outcome (E94.1 / #4692, ADR-117 D1). It is
// orthogonal to State: State is the lifecycle position the gates read, Outcome
// records what became of the concern. The empty string means no outcome is
// recorded. The column is tolerant TEXT with no CHECK.
type Outcome string

// The ADR-117 D1 outcome vocabulary. Written today: OutcomeCarried and
// OutcomeOpenAtMerge (E94.1 / #4692), OutcomeFixed (the system writers,
// E94.2 / #4693, and the human resolve-with-evidence verb), and OutcomeWaived
// and OutcomeDeferred (the human waive, bulk waive and defer verbs through
// ApplyHumanDisposition, ADR-117 D1 phase 2, E94.7 / #4840). A duplicate's
// outcome is never stored: EffectiveOutcome derives DuplicateOutcomePrefix +
// target id.
const (
	// OutcomeCarried marks a decomposition child's open HIGH/MEDIUM concern
	// that was copied into its parent's ledger at fan-in.
	OutcomeCarried Outcome = "carried"
	// OutcomeOpenAtMerge marks a concern still raised, addressed_pending,
	// reopened or superseded, with no outcome recorded, when its run merged.
	OutcomeOpenAtMerge Outcome = "open_at_merge"
	// OutcomeFixed marks a concern closed as delivered: a reviewer confirmed
	// it, a clean round auto-closed it, its binding approval condition was
	// confirmed delivered, or a human resolved it with evidence
	// (ApplyHumanDisposition). A transition back into an open state clears it
	// (UpdateReviewConcernState), so a reopened concern is stamped
	// open_at_merge like any other open one.
	OutcomeFixed Outcome = "fixed"
	// OutcomeWaived marks a concern the operator waived (single or bulk
	// waive, ApplyHumanDisposition).
	OutcomeWaived Outcome = "waived"
	// OutcomeDeferred marks a concern deferred to a follow-up
	// (ApplyHumanDisposition).
	OutcomeDeferred Outcome = "deferred"
)

// DuplicateOutcomePrefix prefixes a duplicate's effective outcome:
// "duplicate_of:<target concern id>".
const DuplicateOutcomePrefix = "duplicate_of:"

// Judgement is the HUMAN judgement of a concern (E94.2 / #4693, ADR-117 D1):
// what the operator decided the concern WAS, orthogonal to its lifecycle State
// and its Outcome. The vocabulary is closed; the column is tolerant TEXT, so
// read every stored value through NormalizeJudgement.
type Judgement string

// The closed judgement vocabulary.
const (
	JudgementDefect               Judgement = "defect"
	JudgementDefectPreExisting    Judgement = "defect_pre_existing"
	JudgementNoDefect             Judgement = "no_defect"
	JudgementTradeoff             Judgement = "tradeoff"
	JudgementPreference           Judgement = "preference"
	JudgementStale                Judgement = "stale"
	JudgementInsufficientEvidence Judgement = "insufficient_evidence"
	// JudgementUnlabelled is the judgement of a concern no human has judged:
	// the column default, and the read of any blank or unknown stored value.
	JudgementUnlabelled Judgement = "unlabelled"
)

// NormalizeJudgement maps a stored judgement onto the closed vocabulary: a
// value in the set reads as itself; blank or anything outside the set reads
// JudgementUnlabelled. It is the tolerant read of the CHECK-less column.
func NormalizeJudgement(stored string) Judgement {
	switch j := Judgement(stored); j {
	case JudgementDefect, JudgementDefectPreExisting, JudgementNoDefect, JudgementTradeoff,
		JudgementPreference, JudgementStale, JudgementInsufficientEvidence, JudgementUnlabelled:
		return j
	}
	return JudgementUnlabelled
}

// HumanJudgements returns the judgements a human verb may record (E94.7 /
// #4840): the closed vocabulary minus JudgementUnlabelled, which is the read
// of an UNjudged row and never a judgement a human makes. A fresh slice per
// call, in vocabulary order, for error details.
func HumanJudgements() []Judgement {
	return []Judgement{
		JudgementDefect, JudgementDefectPreExisting, JudgementNoDefect, JudgementTradeoff,
		JudgementPreference, JudgementStale, JudgementInsufficientEvidence,
	}
}

// The JudgementError rules (E94.7 / #4840). Each is a stable machine-readable
// name the REST layer returns in a 400 validation_failed's details.rule.
const (
	// JudgementRuleRequired: no judgement was sent and no recognised reason
	// prefix supplies one.
	JudgementRuleRequired = "judgement_required"
	// JudgementRuleUnknown: the judgement is outside the closed vocabulary.
	JudgementRuleUnknown = "judgement_unknown"
	// JudgementRuleUnlabelled: the judgement is unlabelled, which no human
	// verb may record.
	JudgementRuleUnlabelled = "judgement_unlabelled"
	// JudgementRuleConflictsReasonPrefix: an explicit judgement contradicts
	// the judgement a recognised waive-reason prefix maps to (FO ruling D1).
	JudgementRuleConflictsReasonPrefix = "judgement_conflicts_reason_prefix"
	// JudgementRuleTradeoffCostRequired: a tradeoff judgement carries no
	// tradeoff_cost.
	JudgementRuleTradeoffCostRequired = "tradeoff_cost_required"
	// JudgementRuleTradeoffCostWithoutTradeoff: a tradeoff_cost was sent with
	// a judgement other than tradeoff.
	JudgementRuleTradeoffCostWithoutTradeoff = "tradeoff_cost_without_tradeoff"
	// JudgementRuleTradeoffCostTooLong: the tradeoff_cost exceeds the REST
	// layer's byte cap; it is refused, never truncated (E94.8 / #4841).
	JudgementRuleTradeoffCostTooLong = "tradeoff_cost_too_long"
	// JudgementRuleDuplicateOfExcludesJudgement: a label sent duplicate_of
	// together with a judgement or a tradeoff_cost. A duplicate inherits its
	// chain root's judgement, so it records none of its own (E94.8 / #4841).
	JudgementRuleDuplicateOfExcludesJudgement = "duplicate_of_excludes_judgement"
	// JudgementRuleDuplicateOfNotFound: the duplicate_of target is not a
	// concern of the labelled concern's run. It covers a MISSING target and a
	// target of ANOTHER run with one rule and one message naming only the
	// labelled concern's own run (E94.8 / #4841, approval condition M1), so a
	// caller cannot probe another run's, or another account's, concern ids.
	JudgementRuleDuplicateOfNotFound = "duplicate_of_not_found"
	// JudgementRuleDuplicateOfNotEarlier: the same-run target does not sort
	// strictly before the labelled concern in the run ledger (LedgerBefore),
	// which also refuses a self-link (E94.8 / #4841).
	JudgementRuleDuplicateOfNotEarlier = "duplicate_of_not_earlier"
)

// JudgementError is a refused human judgement (E94.7 / #4840). Field names the
// request field at fault (judgement or tradeoff_cost), Rule one of the
// JudgementRule* names, Message the operator-facing sentence. Prefix is the
// recognised reason prefix, set ONLY on JudgementRuleConflictsReasonPrefix.
type JudgementError struct {
	Field   string
	Rule    string
	Message string
	Prefix  string
	// sentinel is what Unwrap returns: ErrDuplicateTargetNotInRun on a
	// JudgementRuleDuplicateOfNotFound refusal, nil otherwise.
	sentinel error
}

func (e JudgementError) Error() string {
	return "concern: " + e.Message
}

// Unwrap lets errors.Is match ErrDuplicateTargetNotInRun on a
// JudgementRuleDuplicateOfNotFound refusal; every other rule unwraps to nil.
func (e JudgementError) Unwrap() error {
	return e.sentinel
}

// reasonPrefixes are the Captain's interim waive-reason prefixes (FO ruling
// D1), each mapped to the judgement it states. Matched exactly, lowercase.
var reasonPrefixes = []struct {
	prefix    string
	judgement Judgement
}{
	{"false_positive:", JudgementNoDefect},
	{"accepted_tradeoff:", JudgementTradeoff},
	{"preference:", JudgementPreference},
}

// matchReasonPrefix reports the recognised reason prefix reason opens with
// after leading whitespace, and the judgement it maps to. The match is exact
// and case-sensitive: `False_Positive:` is no prefix.
func matchReasonPrefix(reason string) (prefix string, j Judgement, ok bool) {
	s := strings.TrimLeftFunc(reason, unicode.IsSpace)
	for _, p := range reasonPrefixes {
		if strings.HasPrefix(s, p.prefix) {
			return p.prefix, p.judgement, true
		}
	}
	return "", "", false
}

// JudgementFromReasonPrefix returns the judgement a recognised waive-reason
// prefix maps to (false_positive: -> no_defect, accepted_tradeoff: ->
// tradeoff, preference: -> preference), and false when reason opens with none.
func JudgementFromReasonPrefix(reason string) (Judgement, bool) {
	_, j, ok := matchReasonPrefix(reason)
	return j, ok
}

// ResolveHumanJudgement is the ONE validator of a human verb's judgement input
// (E94.7 / #4840, ADR-117 D1 phase 2). judgement and tradeoffCost are the
// request's fields; prefixSource is the waive reason for waive and bulk waive
// and "" for resolve and defer (the prefixes are a waive-reason convention).
// It returns the judgement to record, or a JudgementError. FO ruling D1:
//
//	(a) an explicit judgement with a MATCHING reason prefix -> the judgement;
//	(b) an explicit judgement with no prefix -> the judgement;
//	(c) a prefix alone -> the judgement the prefix maps to;
//	(d) an explicit judgement with a CONTRADICTING prefix -> refused,
//	    JudgementRuleConflictsReasonPrefix.
//
// An explicit unlabelled or unknown value is refused for THAT reason before
// the conflict check. A tradeoff (explicit or prefix-derived) requires a
// non-blank tradeoffCost, and a non-empty tradeoffCost with any other
// judgement is refused: no cost is inferred from the reason, and none is
// silently dropped.
func ResolveHumanJudgement(judgement, tradeoffCost, prefixSource string) (Judgement, error) {
	explicit := Judgement(judgement)
	prefix, derived, hasPrefix := matchReasonPrefix(prefixSource)
	if explicit != "" {
		if err := checkHumanJudgement(explicit); err != nil {
			return "", err
		}
	}
	if hasPrefix && explicit != "" && explicit != derived {
		return "", JudgementError{
			Field: "judgement",
			Rule:  JudgementRuleConflictsReasonPrefix,
			Message: fmt.Sprintf("judgement %q contradicts reason prefix %q, which maps to %q; send a matching judgement or drop the prefix",
				explicit, prefix, derived),
			Prefix: prefix,
		}
	}
	j := explicit
	if j == "" {
		if !hasPrefix {
			return "", checkHumanJudgement("")
		}
		j = derived
	}
	if err := checkTradeoffCost(j, tradeoffCost); err != nil {
		return "", err
	}
	return j, nil
}

// humanJudgementList renders HumanJudgements for an error message.
func humanJudgementList() string {
	hj := HumanJudgements()
	names := make([]string, len(hj))
	for i, j := range hj {
		names[i] = string(j)
	}
	return strings.Join(names, ", ")
}

// checkHumanJudgement refuses a judgement no human verb may record: blank
// (JudgementRuleRequired), unlabelled (JudgementRuleUnlabelled) or outside the
// closed vocabulary (JudgementRuleUnknown). Shared by ResolveHumanJudgement
// and HumanDisposition.Validate.
func checkHumanJudgement(j Judgement) error {
	switch j {
	case "":
		return JudgementError{Field: "judgement", Rule: JudgementRuleRequired,
			Message: "judgement is required: send one of " + humanJudgementList()}
	case JudgementUnlabelled:
		return JudgementError{Field: "judgement", Rule: JudgementRuleUnlabelled,
			Message: fmt.Sprintf("judgement %q is the read of an unjudged concern, not a human judgement: send one of %s", j, humanJudgementList())}
	}
	for _, h := range HumanJudgements() {
		if j == h {
			return nil
		}
	}
	return JudgementError{Field: "judgement", Rule: JudgementRuleUnknown,
		Message: fmt.Sprintf("judgement %q is not one of %s", j, humanJudgementList())}
}

// checkTradeoffCost is the tradeoff rule shared by ResolveHumanJudgement and
// HumanDisposition.Validate: a tradeoff requires a non-blank cost, and a cost
// with any other judgement is refused: Concern.TradeoffCost is the stated cost
// of a JudgementTradeoff and empty otherwise.
func checkTradeoffCost(j Judgement, tradeoffCost string) error {
	if j == JudgementTradeoff && strings.TrimSpace(tradeoffCost) == "" {
		return JudgementError{Field: "tradeoff_cost", Rule: JudgementRuleTradeoffCostRequired,
			Message: fmt.Sprintf("tradeoff_cost is required when judgement is %q: state what the accepted tradeoff costs", JudgementTradeoff)}
	}
	if j != JudgementTradeoff && tradeoffCost != "" {
		return JudgementError{Field: "tradeoff_cost", Rule: JudgementRuleTradeoffCostWithoutTradeoff,
			Message: fmt.Sprintf("tradeoff_cost is recorded only with judgement %q, got judgement %q: drop tradeoff_cost or send judgement %q",
				JudgementTradeoff, j, JudgementTradeoff)}
	}
	return nil
}

// LedgerBefore reports whether a sorts strictly before b in a run's concern
// ledger (E94.8 / #4841): origin_review_sequence, then created_at, then the id's
// 16 bytes — exactly ListReviewConcernsByRun's ORDER BY (PostgreSQL orders uuid
// by memcmp). It is a strict total order over immutable columns, so
// LedgerBefore(a, a) is false and no two rows precede each other.
func LedgerBefore(a, b *Concern) bool {
	if a.OriginReviewSequence != b.OriginReviewSequence {
		return a.OriginReviewSequence < b.OriginReviewSequence
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return bytes.Compare(a.ID[:], b.ID[:]) < 0
}

// CheckDuplicateTarget is the ONE duplicate_of guard (E94.8 / #4841, ADR-117
// D1): the REST handler calls it before any audit append and ApplyLabel calls
// it again before the write. target is the duplicate_of row, nil when no row
// has that id. It refuses, as a JudgementError on field duplicate_of:
//
//   - JudgementRuleDuplicateOfNotFound when target is nil OR belongs to another
//     run. Both cases return the IDENTICAL error, whose message and fields name
//     only c's own run (approval condition M1): never the target's run,
//     account or existence. It unwraps to ErrDuplicateTargetNotInRun.
//   - JudgementRuleDuplicateOfNotEarlier when target does not sort strictly
//     before c (LedgerBefore), which also refuses a self-link. Because the
//     ledger order is a strict total order, every admitted link points
//     strictly earlier, so a chain of admitted links can never form a cycle.
func CheckDuplicateTarget(c, target *Concern) error {
	if c == nil {
		return errors.New("concern: duplicate_of check: labelled concern required")
	}
	if target == nil || target.RunID != c.RunID {
		return duplicateOfNotFound(c)
	}
	if !LedgerBefore(target, c) {
		return JudgementError{Field: "duplicate_of", Rule: JudgementRuleDuplicateOfNotEarlier,
			Message: fmt.Sprintf("duplicate_of %s (origin review sequence %d) does not sort before concern %s (origin review sequence %d) in run %s's ledger: a duplicate must name an EARLIER concern of its run; label the other concern as the duplicate instead",
				target.ID, target.OriginReviewSequence, c.ID, c.OriginReviewSequence, c.RunID)}
	}
	return nil
}

// duplicateOfNotFound builds the one refusal for a missing or foreign
// duplicate_of target. It is computed from the labelled concern ONLY, so the
// two cases cannot differ by a byte.
func duplicateOfNotFound(c *Concern) error {
	return JudgementError{Field: "duplicate_of", Rule: JudgementRuleDuplicateOfNotFound,
		Message:  fmt.Sprintf("duplicate_of names no concern of run %s: a duplicate must name an earlier concern of the same run", c.RunID),
		sentinel: ErrDuplicateTargetNotInRun}
}

// Label is what ApplyLabel records (E94.8 / #4841, ADR-117 D1 phase 3): EITHER
// a human Judgement (with TradeoffCost only for a tradeoff) OR DuplicateOf, the
// id of an earlier same-run concern whose chain root's judgement this one
// inherits. ActorKind is the user|agent kind of the verb's audit row; Backfill
// records judgement_backfill. PriorJudgement and PriorDuplicateOf are the RAW
// values the caller read (and audited) before the write: the store applies the
// label only while the row still holds them, else ErrLabelConflict.
type Label struct {
	Judgement        Judgement
	TradeoffCost     string
	DuplicateOf      *uuid.UUID
	ActorKind        string
	Backfill         bool
	PriorJudgement   Judgement
	PriorDuplicateOf *uuid.UUID
}

// Validate refuses a Label the store must not record, before any read: exactly
// one of Judgement and DuplicateOf must be set. Both set refuses
// JudgementRuleDuplicateOfExcludesJudgement on field duplicate_of, and a
// TradeoffCost beside DuplicateOf refuses the same rule on field tradeoff_cost.
// Neither set refuses JudgementRuleRequired. A judgement must be a human one
// (checkHumanJudgement) with a consistent cost (checkTradeoffCost). A blank
// ActorKind is refused.
func (l Label) Validate() error {
	if l.DuplicateOf != nil {
		if l.Judgement != "" {
			return JudgementError{Field: "duplicate_of", Rule: JudgementRuleDuplicateOfExcludesJudgement,
				Message: "duplicate_of and judgement are exclusive: a duplicate inherits its chain root's judgement; send one or the other"}
		}
		if l.TradeoffCost != "" {
			return JudgementError{Field: "tradeoff_cost", Rule: JudgementRuleDuplicateOfExcludesJudgement,
				Message: "duplicate_of and tradeoff_cost are exclusive: a duplicate inherits its chain root's judgement and records no cost of its own"}
		}
	} else {
		if err := checkHumanJudgement(l.Judgement); err != nil {
			return err
		}
		if err := checkTradeoffCost(l.Judgement, l.TradeoffCost); err != nil {
			return err
		}
	}
	if strings.TrimSpace(l.ActorKind) == "" {
		return errors.New("concern: label: actor kind required")
	}
	return nil
}

// EffectiveJudgement is one concern's judgement as a read surface reports it.
// InheritedFrom names the chain root that supplied Judgement when the concern
// is a duplicate whose chain resolved; nil for a non-duplicate and for a
// duplicate whose chain did not resolve.
type EffectiveJudgement struct {
	Judgement     Judgement
	InheritedFrom *uuid.UUID
}

// ResolveJudgements resolves every row's effective judgement over ONE set of
// rows (a single run's ledger). A row with no DuplicateOf reads its own
// normalized judgement. A duplicate walks its DuplicateOf links WITHIN the set
// to the first non-duplicate row and inherits that root's normalized
// judgement, with InheritedFrom naming the root. A link to an id outside the
// set (a dangling id, or another run's concern), a revisited id (a cycle,
// including a self-link) or a walk longer than len(rows) steps reads
// JudgementUnlabelled with a nil InheritedFrom. The walk is bounded by a
// visited set AND the step cap, so it always terminates.
func ResolveJudgements(rows []*Concern) map[uuid.UUID]EffectiveJudgement {
	byID := make(map[uuid.UUID]*Concern, len(rows))
	for _, r := range rows {
		if r != nil {
			byID[r.ID] = r
		}
	}
	out := make(map[uuid.UUID]EffectiveJudgement, len(byID))
	for id, r := range byID {
		out[id] = resolveJudgement(r, byID)
	}
	return out
}

func resolveJudgement(r *Concern, byID map[uuid.UUID]*Concern) EffectiveJudgement {
	if r.DuplicateOf == nil {
		return EffectiveJudgement{Judgement: NormalizeJudgement(string(r.Judgement))}
	}
	unresolved := EffectiveJudgement{Judgement: JudgementUnlabelled}
	visited := map[uuid.UUID]struct{}{r.ID: {}}
	cur := r
	for steps := 0; cur.DuplicateOf != nil; steps++ {
		if steps >= len(byID) {
			return unresolved
		}
		next, ok := byID[*cur.DuplicateOf]
		if !ok {
			return unresolved
		}
		if _, seen := visited[next.ID]; seen {
			return unresolved
		}
		visited[next.ID] = struct{}{}
		cur = next
	}
	root := cur.ID
	return EffectiveJudgement{Judgement: NormalizeJudgement(string(cur.Judgement)), InheritedFrom: &root}
}

// RolledUpStateReason is the state_reason a parent copy carries (E94.1 /
// #4692): it names the child run and the child concern the copy was imported
// from, so an operator reading the parent ledger can walk back to the source.
func RolledUpStateReason(src *Concern) string {
	if src == nil {
		return "imported from a decomposition child's review ledger"
	}
	return fmt.Sprintf("imported from decomposition child run %s, concern %s", src.RunID, src.ID)
}

// RolledUpSupersededReason is the state_reason a parent copy carries when the
// retry sweep that discarded its child source supersedes it in the same pass
// (E94.1 / #4692, approval condition C1(b)): it names the child concern and
// the child supersession, so no parent copy outlives its source.
func RolledUpSupersededReason(src *Concern, childReason string) string {
	if src == nil {
		return "child source concern superseded: " + childReason
	}
	return fmt.Sprintf("child source concern %s on run %s superseded: %s", src.ID, src.RunID, childReason)
}

// ProvenanceServerCheck is the provenance of a concern the server synthesized
// itself from a deterministic check, with no model call (E80.3 / #3760, the
// diff secrets check). Such a concern can be cleared only by a HUMAN: the
// waive, bulk-waive and defer handlers refuse an agent token or a delegated
// request with 403 concern_requires_human.
const ProvenanceServerCheck = "server_check"

// ProvenanceFirstOfficer is the provenance of a concern the server converted
// from a first-officer seat finding that cited a runner-attested FAILING
// specialist-job completion on its anchor run (ADR-089 D4, E85.6 / #4148).
// While one is open it holds plan approval, review approval and merge (409
// first_officer_finding_open); it is dispositioned through the existing
// accept / waive-with-reason / defer surface. Its CheckKey is
// first_officer:job:<job_id>.
const ProvenanceFirstOfficer = "first_officer"

// IsServerCheck reports whether the concern was synthesized by a server check
// (Provenance == ProvenanceServerCheck) rather than raised by a reviewer. The
// comparison is exact: provenance is written only by server code, never
// decoded from a reviewer verdict, so there is no tolerant-decode variant to
// normalize.
func (c Concern) IsServerCheck() bool {
	return c.Provenance == ProvenanceServerCheck
}

// ReviewerRoleStandard is the reviewer_role recorded for a concern raised by a
// stage's standard (non-persona) reviewer (E55.10 / #3755). A persona-raised
// concern records the persona's name instead.
const ReviewerRoleStandard = "standard"

// NormalizedReviewerRole maps a stored reviewer_role to the role used for
// IDENTITY comparisons (E55.10 / #3755): the empty string (an unattributed legacy row, or a
// concern written by a path naming no role) reads as ReviewerRoleStandard,
// because every concern minted before reviewer personas existed was raised by
// the standard reviewer, so a legacy row keeps today's identity behaviour.
// Every other value — ReviewerRoleStandard or a persona name — is returned
// verbatim after trimming surrounding whitespace.
//
// It is for comparisons ONLY: the stored value stays empty so the three-state
// reading (empty = unattributed / standard / persona name) survives on the row.
func NormalizedReviewerRole(role string) string {
	if r := strings.TrimSpace(role); r != "" {
		return r
	}
	return ReviewerRoleStandard
}

// MissingNoteMarker leads every synthesized stand-in for a blank reviewer
// note (#2555). It is deliberately a literal an operator can grep for: a
// note carrying it was NOT authored by the reviewer.
const MissingNoteMarker = "[no reviewer note recorded]"

// missingNoteUnknownReviewer renders in place of a blank/absent reviewer model.
const missingNoteUnknownReviewer = "an unknown reviewer"

// MissingNotePointer builds the deterministic stand-in text for a concern
// whose reviewer note is blank (#2555): the marker plus a pointer to the
// originating *_reviewed audit entry, which IS the authoritative record of
// what the reviewer emitted. It fabricates no substance — it only guarantees
// the operator, a fix-up agent, and a later re-review get a non-blank field
// naming exactly where to read next.
//
// It is exported because the write-side backfill (server's persistReviewConcerns)
// synthesizes the same text when a blank-note concern arrives with no free_form
// to recover from, so the stored row and this read-side fallback speak ONE
// vocabulary rather than two near-identical ones.
func MissingNotePointer(stageKind, reviewerModel string, originSequence int64) string {
	reviewer := strings.TrimSpace(reviewerModel)
	if reviewer == "" {
		reviewer = missingNoteUnknownReviewer
	}
	kind := strings.TrimSpace(stageKind)
	if kind == "" {
		kind = "unknown"
	}
	return fmt.Sprintf("%s — raised by %s in the %s-stage review recorded at audit sequence %d. "+
		"Read that *_reviewed audit entry for the reviewer's own output; this concern's note was empty.",
		MissingNoteMarker, reviewer, kind, originSequence)
}

// DisplayNote returns the note every operator-facing and prompt-facing surface
// should render for this concern (#2555). It returns c.Note verbatim whenever
// the stored note carries anything but whitespace; when the stored note is
// blank — the legacy rows minted BEFORE the write-side backfill landed — it
// returns MissingNotePointer built from the row itself.
//
// The contract is narrow on purpose: it never fabricates substance and never
// rewrites an authored note. It guarantees only that no surface renders an
// empty field where a concern's substance belongs, and that the empty field is
// replaced by a pointer to where the reviewer's actual output lives.
func (c Concern) DisplayNote() string {
	if strings.TrimSpace(c.Note) != "" {
		return c.Note
	}
	model := ""
	if c.ReviewerModel != nil {
		model = *c.ReviewerModel
	}
	return MissingNotePointer(c.StageKind, model, c.OriginReviewSequence)
}

// RaisedConcern is one concern as decoded from a review verdict, before
// persistence mints its ID. Severity/category are stored verbatim
// (tolerant-decode posture — no enum check at this boundary).
type RaisedConcern struct {
	Severity string
	Category string
	Note     string
	// SuggestedPatch is the reviewer-emitted unified diff carried through
	// from the decoded verdict (#1165); empty when absent.
	SuggestedPatch string
	// NewEvidence and SettledRef mirror planreview.Concern's fields of the
	// same names (#1913), carried through from the decoded verdict so the
	// persisted row — and every surface reading it — keeps the reviewer's
	// supporting evidence and re-raise lineage (E60.8 / #2353). Empty is the
	// common case for both.
	NewEvidence string
	SettledRef  string
	// QuoteUnverified and SeverityClampedFrom carry the server's ingest
	// markers (E55.10 / #3755) from the decoded-and-ingested verdict concern
	// onto the persisted row: an unverified document quote, and the original
	// severity when ingest lowered it. Zero values for an untouched concern.
	QuoteUnverified     bool
	SeverityClampedFrom string
	// CheckKey is the server check's de-duplication key (E80.3 / #3760),
	// persisted verbatim; '' for a reviewer-raised concern.
	CheckKey string
}

// InsertRaisedParams bundles the inputs to InsertRaised: every concern
// from ONE *_reviewed audit entry, stamped with the sequence
// AppendChained returned for that entry.
type InsertRaisedParams struct {
	RunID         uuid.UUID
	StageID       uuid.UUID
	StageKind     string // StageKindPlan or StageKindImplement
	ReviewerModel string // empty -> stored NULL
	// ReviewerRole is stamped on every concern of the entry (E55.10 / #3755):
	// a persona name or ReviewerRoleStandard. Stored VERBATIM — '' is allowed
	// and stored as '' (unattributed), never defaulted to standard here.
	ReviewerRole string
	// Provenance is stamped on every concern of the entry (E80.3 / #3760):
	// ProvenanceServerCheck for a server-synthesized entry,
	// ProvenanceFirstOfficer for a blocking first-officer finding's automatic
	// conversion, '' for a reviewer verdict, an operator fix-up or a captain's
	// crew conversion. Stored VERBATIM.
	Provenance           string
	OriginReviewSequence int64
	Concerns             []RaisedConcern
}

// SucceededServerCheck carries just the run context needed by the attention queue.
type SucceededServerCheck struct {
	Concern                      *Concern
	Repo, IssueTitle, TriggerRef string
}

// Repository persists concerns.
type Repository interface {
	// InsertRaised persists one review entry's concerns in state
	// raised, minting a UUID per concern. Returns the created rows in
	// input order.
	InsertRaised(ctx context.Context, p InsertRaisedParams) ([]*Concern, error)

	// GetByIDs returns the concerns matching the given IDs, in input
	// order. ErrNotFound (wrapped with the missing ID) when any ID has
	// no row.
	GetByIDs(ctx context.Context, ids []uuid.UUID) ([]*Concern, error)

	// ListByRun returns every concern for the run, origin-sequence
	// order (oldest review first).
	ListByRun(ctx context.Context, runID uuid.UUID) ([]*Concern, error)

	// ListOpenByRun returns the run's concerns in an open state
	// (raised, addressed_pending, reopened), origin-sequence order.
	ListOpenByRun(ctx context.Context, runID uuid.UUID) ([]*Concern, error)

	// ListSucceededServerChecks returns the oldest open checks on succeeded runs
	// with a PR and no recorded merge. Only an empty account selects all accounts.
	ListSucceededServerChecks(ctx context.Context, accountID string, limit int32) ([]SucceededServerCheck, error)

	// MarkAddressedPending transitions the given concerns to
	// addressed_pending (the fix-up routed them back to the agent),
	// recording reason as state_reason. Idempotent for rows already in
	// addressed_pending (skipped); any other invalid transition fails
	// with InvalidTransitionError.
	//
	// This is the sole path along the superseded -> addressed_pending edge
	// (E45.83 / #3618): a SUPERSEDED row re-enters the open set here, keeping
	// its reviewer, origin round and severity, with reason as its new
	// state_reason. A waived / deferred / addressed_by_condition row still
	// fails InvalidTransitionError, in the Go machine and in the store's
	// from-state-guarded UPDATE alike.
	MarkAddressedPending(ctx context.Context, ids []uuid.UUID, reason string) error

	// ApplyResolution transitions one concern to the given state after
	// validating the lifecycle machine — the entry point the deferred
	// re-review delta threading will confirm/reopen through. A confirm
	// (addressed) arriving after a reopen fails with
	// InvalidTransitionError for the caller to log; it never downgrades
	// the reopened state.
	ApplyResolution(ctx context.Context, id uuid.UUID, to State, reason string) (*Concern, error)

	// ApplyDisposition is ApplyResolution that ALSO records d.Outcome, in the
	// same from-state-guarded UPDATE (E94.2 / #4693, ADR-117 D1): the same
	// state-machine validation, the same InvalidTransitionError on a refused
	// edge. It is the system writers' close path (a reviewer confirm, the
	// clean-round auto-close, a condition claim), which record OutcomeFixed.
	// It NEVER touches a judgement column, so a never-judged row keeps reading
	// unlabelled and an earlier human judgement survives an automated close.
	// An empty d.Outcome is refused with an error before any write: a caller
	// with no outcome to record uses ApplyResolution.
	ApplyDisposition(ctx context.Context, id uuid.UUID, to State, reason string, d Disposition) (*Concern, error)

	// ApplyHumanDisposition is the HUMAN verbs' close path (E94.7 / #4840,
	// ADR-117 D1 phase 2): waive and bulk waive (OutcomeWaived), resolve with
	// evidence (OutcomeFixed) and defer (OutcomeDeferred). It is
	// ApplyResolution that ALSO records d's outcome, judgement, actor kind,
	// delegated and bulk flags and tradeoff cost in the SAME from-state-guarded
	// UPDATE, writes judgement_backfill false and never touches duplicate_of.
	// d.Validate() runs before any read or write, so an invalid disposition is
	// refused with nothing written; a refused edge is InvalidTransitionError as
	// for ApplyResolution. A later human verb overwrites an earlier judgement.
	ApplyHumanDisposition(ctx context.Context, id uuid.UUID, to State, reason string, d HumanDisposition) (*Concern, error)

	// ImportRolledUp copies each source concern into the parent run's ledger
	// as a raised implement-stage row on ParentStageID (E94.1 / #4692, ADR-117
	// D2), in ONE transaction. The copy keeps the source's origin review
	// sequence, reviewer model and role, severity, category, note, evidence,
	// ingest markers, provenance and check_key verbatim, carries
	// RolledUpStateReason as its state_reason and links back through
	// RolledUpFrom. Every source with a copy has its outcome set to
	// OutcomeCarried — also when its copy already existed, so a pass
	// interrupted between the two writes heals on retry. A source already
	// imported into this parent is skipped silently: the (run_id,
	// rolled_up_from) unique index is the idempotence authority. A source no
	// longer OPEN when its copy is written is skipped too, with no copy and no
	// carried outcome: the copy statement locks the source and re-checks its
	// state, so a concurrent retry sweep's supersession either lands first
	// (no copy) or waits for this transaction (and the sweep's parent scan
	// sees the copy). Returns ONLY the newly inserted copies.
	ImportRolledUp(ctx context.Context, p ImportRolledUpParams) ([]*Concern, error)

	// ApplyLabel records a human relabel (E94.8 / #4841, ADR-117 D1 phase 3):
	// l.Validate() runs before any read; then the concern is read (ErrNotFound
	// when absent) and, for a duplicate label, its target is read and
	// CheckDuplicateTarget applied — a target with no row is refused exactly
	// like a foreign one (JudgementRuleDuplicateOfNotFound, unwrapping to
	// ErrDuplicateTargetNotInRun, never ErrNotFound). ONE UPDATE then writes
	// judgement (unlabelled for a duplicate label), judgement_actor_kind,
	// judgement_delegated = judgement_bulk = false, judgement_backfill,
	// tradeoff_cost ('' for a duplicate) and duplicate_of (NULL for a judgement
	// label, clearing a prior link), guarded on l.PriorJudgement and
	// l.PriorDuplicateOf: a row that no longer holds them is ErrLabelConflict
	// with nothing written. It NEVER touches state, state_reason, outcome or
	// updated_at: a label is not a lifecycle event.
	ApplyLabel(ctx context.Context, id uuid.UUID, l Label) (*Concern, error)

	// StampOpenAtMerge sets OutcomeOpenAtMerge on every concern of the given
	// runs whose state is raised, addressed_pending, reopened or superseded
	// and whose outcome is still '' (E94.1 / #4692, ADR-117 D1). It never
	// touches state, state_reason or updated_at, and never overwrites a
	// recorded outcome, so it is idempotent. Returns the rows stamped; an
	// empty runIDs slice stamps nothing and runs no query.
	StampOpenAtMerge(ctx context.Context, runIDs []uuid.UUID) (int64, error)
}

// ImportRolledUpParams bundles the inputs to ImportRolledUp.
type ImportRolledUpParams struct {
	ParentRunID   uuid.UUID
	ParentStageID uuid.UUID
	Sources       []*Concern
}

// Disposition is what ApplyDisposition records beside the state transition.
// It carries ONLY an outcome (E94.2 phase 1 / #4693): a system writer cannot
// express a judgement through it.
type Disposition struct {
	Outcome Outcome
}

// HumanDisposition is what ApplyHumanDisposition records beside the state
// transition (E94.7 / #4840): the verb's outcome and the human judgement.
// ActorKind is the user|agent kind the verb's audit row carries; Delegated is
// true for a judgement made under a delegation; JudgementBulk follows the
// COUNT rule on Concern.JudgementBulk; TradeoffCost is set only with
// JudgementTradeoff.
type HumanDisposition struct {
	Outcome                  Outcome
	Judgement                Judgement
	ActorKind                string
	Delegated, JudgementBulk bool
	TradeoffCost             string
}

// Validate refuses a HumanDisposition the store must not record: an outcome
// other than waived, fixed or deferred; a blank, unlabelled or unknown
// judgement (a JudgementError); a blank actor kind; or an inconsistent
// tradeoff cost (a JudgementError, the same rule ResolveHumanJudgement
// applies). It takes no reason, so it never re-checks a waive-reason prefix.
func (d HumanDisposition) Validate() error {
	switch d.Outcome {
	case OutcomeWaived, OutcomeFixed, OutcomeDeferred:
	default:
		return fmt.Errorf("concern: human disposition: outcome %q is not %s, %s or %s",
			d.Outcome, OutcomeWaived, OutcomeFixed, OutcomeDeferred)
	}
	if err := checkHumanJudgement(d.Judgement); err != nil {
		return err
	}
	if strings.TrimSpace(d.ActorKind) == "" {
		return errors.New("concern: human disposition: actor kind required")
	}
	return checkTradeoffCost(d.Judgement, d.TradeoffCost)
}
