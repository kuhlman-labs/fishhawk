package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

type approverRead struct {
	method, target, subject string
}

type recordingApproverProvider struct {
	fakeIdentityProvider
	reads []approverRead
}

func (p *recordingApproverProvider) PermissionLevel(ctx context.Context, repo, subject string) (identity.Permission, error) {
	p.reads = append(p.reads, approverRead{"permission", repo, subject})
	return p.fakeIdentityProvider.PermissionLevel(ctx, repo, subject)
}

func (p *recordingApproverProvider) ResolveMembership(ctx context.Context, group, subject string) (bool, error) {
	p.reads = append(p.reads, approverRead{"membership", group, subject})
	return p.fakeIdentityProvider.ResolveMembership(ctx, group, subject)
}

func TestEvaluateApprover_Forwarding(t *testing.T) {
	for _, path := range []string{"direct", "handler"} {
		t.Run(path, func(t *testing.T) {
			provider := &recordingApproverProvider{fakeIdentityProvider: fakeIdentityProvider{perm: identity.PermissionWrite, member: true}}
			s, _, rr, au := newApprovalServerWithIdentityMap(t, provider, nil)
			const subject = "github:carol"
			if path == "direct" {
				in := approverInput{
					Legs: approverAll, Author: "github:bob", ExcludeAuthor: true,
					escalatedApprovals: escalatedApprovals{minPermission: "write", memberOf: []string{"acme/reviewers"}},
				}
				got := s.evaluateApprover(t.Context(), "github", "acme/repo", subject, in)
				if !got.Admitted() {
					t.Errorf("direct evaluation = %+v, want admission", got)
				}
			} else {
				stage := seedQuorumStageSpec(rr, au, quorumPredicateSpec(1, "write", "acme/reviewers"))
				id := credentialIdentity(subject, "oauth")
				w := submitApprovalWithIdentity(t, s, stage.ID, &id, `{"decision":"approve"}`)
				if w.Code != 200 {
					t.Errorf("handler status = %d, want 200: %s", w.Code, w.Body)
				}
			}
			want := []approverRead{
				{"permission", "acme/repo", "github:carol"},
				{"membership", "acme/reviewers", "github:carol"},
			}
			if !slices.Equal(provider.reads, want) {
				t.Errorf("forge reads = %v, want %v", provider.reads, want)
			}
		})
	}
}

type evaluationWant struct {
	verdict                approverVerdict
	leg, reason            string
	permission             string
	member                 *bool
	permCalls, memberCalls int
}

func (want evaluationWant) check(t *testing.T, got approverEvaluation, provider *fakeIdentityProvider) {
	t.Helper()
	if got.Verdict != want.verdict || got.Leg != want.leg || got.Reason != want.reason || got.Admitted() != (want.verdict == approverAdmitted) {
		t.Errorf("verdict/leg/reason = %d/%s/%s (admitted=%t), want %d/%s/%s", got.Verdict, got.Leg, got.Reason, got.Admitted(), want.verdict, want.leg, want.reason)
	}
	res := &predicateResolution{ResolvedPermission: want.permission, MemberResolved: want.member}
	if !reflect.DeepEqual(got.Resolution, res) {
		t.Errorf("resolution = %+v, want %+v", got.Resolution, res)
	}
	if provider != nil && (provider.permCalls != want.permCalls || provider.memberCalls != want.memberCalls) {
		t.Errorf("permission/membership calls = %d/%d, want %d/%d", provider.permCalls, provider.memberCalls, want.permCalls, want.memberCalls)
	}
}

type approverCall struct {
	legs approverLegs
	want evaluationWant
}

// This hand-written table specifies the expected evaluator calls independently
// of the HTTP expectations. A listed static credential passes call one.
func approverParityCalls() map[string][]approverCall {
	listed := approverCall{approverMembers, evaluationWant{verdict: approverAdmitted}}
	unlisted := approverCall{approverMembers, evaluationWant{verdict: approverRejected, leg: "members", reason: "not_listed"}}
	write := approverCall{approverPredicates, evaluationWant{verdict: approverAdmitted, permission: "write", permCalls: 1}}
	read := approverCall{approverPredicates, evaluationWant{verdict: approverRejected, leg: "min_permission", permission: "read", permCalls: 1}}
	unmet := approverCall{approverPredicates, evaluationWant{verdict: approverRejected, leg: "member_of", member: new(false), memberCalls: 1}}
	return map[string][]approverCall{
		"count-only-oauth":                           nil,
		"members-listed-oauth":                       {listed},
		"members-unlisted-oauth":                     {unlisted},
		"members-listed-static":                      {listed},
		"members-listed-static-min-permission":       {listed},
		"members-unlisted-static":                    {unlisted},
		"members-listed-min-permission-satisfied":    {listed, write},
		"min-permission-rejected":                    {read},
		"member-of-unmet":                            {unmet},
		"min-permission-rejected-member-of-declared": {read},
		"unlisted-static-below-tier":                 {unlisted},
		"members-listed-forge-rejected":              {listed, unmet},
		"permission-lookup-error":                    {{approverPredicates, evaluationWant{verdict: approverUnavailable, leg: "min_permission", permCalls: 1}}},
		"membership-lookup-error":                    {{approverPredicates, evaluationWant{verdict: approverUnavailable, leg: "member_of", memberCalls: 1}}},
		"provider-unconfigured":                      {{approverPredicates, evaluationWant{verdict: approverUnconfigured, leg: "member_of"}}},
		"empty-repo-shadows-unconfigured":            {{approverPredicates, evaluationWant{verdict: approverUnavailable, leg: "min_permission"}}},
		"agent-subject-forge-only":                   nil,
		"run-row-unreadable-members":                 nil,
		"baseline-unreadable-escalation":             nil,
		"duplicate-approval":                         nil,
		"bare-subject-min-permission-satisfied":      {write},
	}
}

func TestEvaluateApprover_GateParityCoversEveryRow(t *testing.T) {
	calls := approverParityCalls()
	for _, c := range approverGateCases() {
		if _, ok := calls[c.name]; !ok {
			t.Errorf("missing parity expectation or duplicate input for %q", c.name)
		}
		delete(calls, c.name)
	}
	for name := range calls {
		t.Errorf("parity expectation without gate input for %q", name)
	}
}

func TestEvaluateApprover_GateParity(t *testing.T) {
	calls := approverParityCalls()
	for _, c := range approverGateCases() {
		// TestApproverGateCharacterization pins the five no-call rows.
		// Keep them in the table for GateParityCoversEveryRow only.
		if calls[c.name] == nil {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			s, _, _, _, p := c.server(t)
			repo := "acme/repo"
			if c.emptyRepo {
				repo = ""
			}
			effective := effectiveApprovals(&spec.Approvals{
				Count: &c.count, Members: c.members, MinPermission: c.minPermission, MemberOf: c.memberOf,
			}, spec.ComposedRequirements{})
			// All matrix submissions are direct. T7 separately distinguishes
			// the delegated principal from the presenting subject.
			for _, call := range calls[c.name] {
				in := approverInput{escalatedApprovals: effective, Legs: call.legs}
				call.want.check(t, s.evaluateApprover(t.Context(), "github", repo, c.subject, in), p)
			}
		})
	}
}

// Exercise the run-free path with no repositories or credentials wired.
func checkApprover(t *testing.T, forge, subject string, in approverInput, want evaluationWant) {
	t.Helper()
	p := &fakeIdentityProvider{perm: identity.PermissionWrite, member: true}
	s := &Server{cfg: Config{IdentityProviders: map[string]identity.IdentityProvider{forge: p}}}
	want.check(t, s.evaluateApprover(t.Context(), forge, "acme/repo", subject, in), p)
}

func allApproverChecks() approverInput {
	return approverInput{
		escalatedApprovals: escalatedApprovals{members: []string{"alice"}, minPermission: "write", memberOf: []string{"acme/reviewers"}},
		Legs:               approverAll, Author: "github:bob", ExcludeAuthor: true,
	}
}

func TestEvaluateApprover_AllLegs(t *testing.T) {
	in := allApproverChecks()
	checkApprover(t, "github", "github:alice", in, evaluationWant{
		verdict: approverAdmitted, permission: "write", member: new(true), permCalls: 1, memberCalls: 1,
	})
	// Listing wins even over an agent refusal. A listed author stops before reads.
	checkApprover(t, "github", "operator-agent/driver", in, evaluationWant{verdict: approverRejected, leg: "members", reason: "not_listed"})
	checkApprover(t, "github", "github:bob", in, evaluationWant{verdict: approverRejected, leg: "members", reason: "not_listed"})
	in.Author = "github:alice"
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverRejected, leg: "author", reason: "change_author"})
	in.Author = ""
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverUnavailable, leg: "author", reason: "author_unresolved"})
	in.members = nil
	checkApprover(t, "github", "alice", in, evaluationWant{verdict: approverRejected, leg: "subject", reason: "subject_not_forge_qualified"})
	in.Author = "github:bob"
	in.minPermission = "admin"
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverRejected, leg: "min_permission", permission: "write", permCalls: 1})
}

func TestEvaluateApprover_EligibilityAgentKinds(t *testing.T) {
	in := approverInput{Legs: approverEligibility}
	for _, forge := range []string{"github", "gitlab"} {
		checkApprover(t, forge, forge+":alice", in, evaluationWant{verdict: approverAdmitted})
	}
	for _, subject := range []string{"operator-agent/driver", "mcp:run:123", "first_officer/run", "host-dispatcher/local", "watch/acme/repo"} {
		t.Run(subject, func(t *testing.T) {
			checkApprover(t, "github", subject, in, evaluationWant{verdict: approverRejected, leg: "agent", reason: "agent_subject"})
		})
	}
}

func noncanonicalApprovers() map[string]string {
	return map[string]string{
		"empty": "", "bare": "octocat", "foreign": "gitlab:octocat", "empty-login": "github:",
		"space": "github:octo cat", "nbsp": "github:octo\u00a0cat", "invalid-utf8": "github:octo\xffcat",
		"control": "github:octo\x01cat", "format": "github:octo\u200bcat",
	}
}

func TestEvaluateApprover_SubjectNotCanonical(t *testing.T) {
	in := approverInput{Legs: approverEligibility}
	want := evaluationWant{verdict: approverRejected, leg: "subject", reason: "subject_not_forge_qualified"}
	for name, subject := range noncanonicalApprovers() {
		t.Run(name, func(t *testing.T) { checkApprover(t, "github", subject, in, want) })
	}
	t.Run("unsupported-forge", func(t *testing.T) { checkApprover(t, "other", "other:octocat", in, want) })
}

func TestEvaluateApprover_AuthorUnresolvedFailsClosed(t *testing.T) {
	for name, author := range noncanonicalApprovers() {
		t.Run(name, func(t *testing.T) {
			in := approverInput{Legs: approverEligibility, Author: author, ExcludeAuthor: true}
			checkApprover(t, "github", "github:octocat", in, evaluationWant{verdict: approverUnavailable, leg: "author", reason: "author_unresolved"})
		})
	}
}

func TestEvaluateApprover_AuthorExcluded(t *testing.T) {
	in := approverInput{Legs: approverEligibility, Author: "github:alice", ExcludeAuthor: true}
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverRejected, leg: "author", reason: "change_author"})
	// Byte-exact exclusion fails open on a case change or rename.
	// #6358 must compare immutable IDs first.
	in.Author = "github:Alice"
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverAdmitted})
}

func TestEvaluateApprover_AuthorIgnoredWithoutExclusion(t *testing.T) {
	for _, author := range []string{"github:alice", ""} {
		checkApprover(t, "github", "github:alice", approverInput{Legs: approverEligibility, Author: author}, evaluationWant{verdict: approverAdmitted})
	}
}

func TestEvaluateApprover_InvalidMaskNeverAdmits(t *testing.T) {
	if approverMembers != 1 || approverEligibility != 2 || approverPredicates != 4 || approverAll != 7 {
		t.Fatal("expected members/eligibility/predicates/all masks 1/2/4/7")
	}
	for _, legs := range []approverLegs{0, 8, 0x80, 0xf8, approverMembers | 8, approverAll | 8} {
		t.Run(fmt.Sprintf("%#x", legs), func(t *testing.T) {
			in := allApproverChecks()
			in.Legs = legs
			checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverUnavailable, reason: "invalid_legs"})
		})
	}
}

func TestEvaluateApprover_ZeroValueNeverAdmits(t *testing.T) {
	var unset approverEvaluation
	if unset.Admitted() {
		t.Error("unset evaluation admitted")
	}
}

func TestApproverVerdictMapping_UnknownNeverAdmits(t *testing.T) {
	for _, pair := range []struct {
		outcome predicateOutcome
		verdict approverVerdict
	}{
		{predicateSatisfied, approverAdmitted},
		{predicateRejected, approverRejected},
		{predicateUnavailable, approverUnavailable},
		{predicateUnconfigured, approverUnconfigured},
	} {
		if got := verdictForOutcome(pair.outcome); got != pair.verdict {
			t.Errorf("outcome %d mapped to verdict %d, want %d", pair.outcome, got, pair.verdict)
		}
		if got := outcomeForVerdict(pair.verdict); got != pair.outcome {
			t.Errorf("verdict %d mapped to outcome %d, want %d", pair.verdict, got, pair.outcome)
		}
	}
	if got := verdictForOutcome(99); got != approverUnavailable {
		t.Errorf("unknown outcome mapped to verdict %d, want unavailable", got)
	}
	for _, v := range []approverVerdict{0, 99} {
		if got := outcomeForVerdict(v); got != predicateUnavailable {
			t.Errorf("verdict %d mapped to outcome %d, want unavailable", v, got)
		}
		if (approverEvaluation{Verdict: v}).Admitted() {
			t.Errorf("verdict %d admitted", v)
		}
	}
}

func TestEvaluateApprover_MembersUnlisted(t *testing.T) {
	in := approverInput{Legs: approverMembers, escalatedApprovals: escalatedApprovals{members: []string{"alice"}}}
	checkApprover(t, "github", "github:mallory", in, evaluationWant{verdict: approverRejected, leg: "members", reason: "not_listed"})
}

func TestEvaluateApprover_MembersEmptyListNoRestriction(t *testing.T) {
	checkApprover(t, "github", "github:alice", approverInput{Legs: approverMembers}, evaluationWant{verdict: approverAdmitted})
}

func TestEvaluateApprover_PredicateOutcomes(t *testing.T) {
	errLookup := errors.New("lookup failed")
	for _, tc := range []struct {
		name     string
		provider *fakeIdentityProvider
		want     evaluationWant
	}{
		{"below-tier", &fakeIdentityProvider{perm: identity.PermissionRead}, evaluationWant{verdict: approverRejected, leg: "min_permission", permission: "read", permCalls: 1}},
		{"nonmember", &fakeIdentityProvider{perm: identity.PermissionWrite}, evaluationWant{verdict: approverRejected, leg: "member_of", permission: "write", member: new(false), permCalls: 1, memberCalls: 1}},
		{"permission-error", &fakeIdentityProvider{permErr: errLookup}, evaluationWant{verdict: approverUnavailable, leg: "min_permission", permCalls: 1}},
		{"membership-error", &fakeIdentityProvider{perm: identity.PermissionWrite, memberErr: errLookup}, evaluationWant{verdict: approverUnavailable, leg: "member_of", permission: "write", permCalls: 1, memberCalls: 1}},
		{"unconfigured", nil, evaluationWant{verdict: approverUnconfigured, leg: "min_permission"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			if tc.provider != nil {
				s.cfg.IdentityProviders = map[string]identity.IdentityProvider{"github": tc.provider}
			}
			in := allApproverChecks()
			in.Legs = approverPredicates
			tc.want.check(t, s.evaluateApprover(t.Context(), "github", "acme/repo", "github:alice", in), tc.provider)
		})
	}
}

func TestEvaluateApprover_LegOrder(t *testing.T) {
	in := allApproverChecks()
	in.members = nil
	checkApprover(t, "github", "operator-agent/driver", in, evaluationWant{verdict: approverRejected, leg: "agent", reason: "agent_subject"})
}

func TestEvaluateApprover_UnrequestedLegNeverRuns(t *testing.T) {
	in := allApproverChecks()
	in.memberOf = nil
	in.Legs = approverMembers
	checkApprover(t, "github", "github:alice", in, evaluationWant{verdict: approverAdmitted})
	in.Legs = approverEligibility
	checkApprover(t, "github", "github:mallory", in, evaluationWant{verdict: approverAdmitted})
	in.Legs = approverPredicates
	in.members = nil
	checkApprover(t, "github", "octocat", in, evaluationWant{verdict: approverAdmitted, permission: "write", permCalls: 1})
}
