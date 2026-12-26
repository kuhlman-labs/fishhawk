package server

import (
	"context"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

type approverLegs uint8

const (
	approverMembers approverLegs = 1 << iota
	approverEligibility
	approverPredicates
	approverAll = approverMembers | approverEligibility | approverPredicates
)

// The caller supplies the effective requirements and selects the checks.
// Stage gates keep credential checks between the members and predicate calls.
type approverInput struct {
	escalatedApprovals
	Legs          approverLegs
	ExcludeAuthor bool
	Author        string
}

type approverVerdict uint8

const (
	approverAdmitted approverVerdict = iota + 1
	approverRejected
	approverUnavailable
	approverUnconfigured
)

type approverEvaluation struct {
	Verdict    approverVerdict
	Leg        string
	Reason     string
	Resolution *predicateResolution
}

func (e approverEvaluation) Admitted() bool {
	return e.Verdict == approverAdmitted
}

// predicateSatisfied is zero. Map explicitly so an unset evaluation and
// unknown values in either direction fail as unavailable.
func verdictForOutcome(outcome predicateOutcome) approverVerdict {
	switch outcome {
	case predicateSatisfied:
		return approverAdmitted
	case predicateRejected:
		return approverRejected
	case predicateUnconfigured:
		return approverUnconfigured
	default:
		return approverUnavailable
	}
}

func outcomeForVerdict(verdict approverVerdict) predicateOutcome {
	switch verdict {
	case approverAdmitted:
		return predicateSatisfied
	case approverRejected:
		return predicateRejected
	case approverUnconfigured:
		return predicateUnconfigured
	default:
		return predicateUnavailable
	}
}

func canonicalApprover(forge, subject string) bool {
	if forge != identity.ProviderGitHub && forge != identity.ProviderGitLab {
		return false
	}
	if identity.ProviderOf(subject) != forge {
		return false
	}
	login := subject[len(forge)+1:]
	if login == "" || !utf8.ValidString(login) {
		return false
	}
	for _, r := range login {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// evaluateApprover checks one login without a run or stage. The future
// ratification caller (#6358) must supply the unraised declaration, all legs
// and the verified issue opener, and enforce ADR-169 items 1–3 separately,
// including immutable host/user continuity across login changes.
// Admission says nothing about how the credential was presented. Before
// counting it, #6358 must separately require a forge-verified OAuth
// credential (ADR-113 D2(a), ADR-123).
func (s *Server) evaluateApprover(ctx context.Context, forge, repo, subject string, approvals approverInput) approverEvaluation {
	legs := approvals.Legs
	empty := &predicateResolution{}
	if legs == 0 || legs&^approverAll != 0 {
		return approverEvaluation{Verdict: approverUnavailable, Reason: "invalid_legs", Resolution: empty}
	}
	if legs&approverMembers != 0 && len(approvals.members) > 0 && !identity.SubjectListed(approvals.members, subject, forge) {
		return approverEvaluation{Verdict: approverRejected, Leg: "members", Reason: "not_listed", Resolution: empty}
	}
	if legs&approverEligibility != 0 {
		if isAgentSubject(subject) {
			return approverEvaluation{Verdict: approverRejected, Leg: "agent", Reason: "agent_subject", Resolution: empty}
		}
		if !canonicalApprover(forge, subject) {
			return approverEvaluation{Verdict: approverRejected, Leg: "subject", Reason: "subject_not_forge_qualified", Resolution: empty}
		}
		if approvals.ExcludeAuthor && !canonicalApprover(forge, approvals.Author) {
			return approverEvaluation{Verdict: approverUnavailable, Leg: "author", Reason: "author_unresolved", Resolution: empty}
		}
		if !eligibleApprover(subject, approvals.Author, approvals.ExcludeAuthor) {
			return approverEvaluation{Verdict: approverRejected, Leg: "author", Reason: "change_author", Resolution: empty}
		}
	}
	if legs&approverPredicates != 0 {
		outcome, resolution, predicate := s.resolvePredicates(ctx, forge, repo, subject, approvals.escalatedApprovals)
		return approverEvaluation{Verdict: verdictForOutcome(outcome), Leg: predicate, Resolution: resolution}
	}
	return approverEvaluation{Verdict: approverAdmitted, Resolution: empty}
}
