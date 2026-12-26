package server

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// approverGateCase supplies only inputs. Evaluator parity tests can reuse
// these without inheriting the handler's credential, storage or HTTP verdicts.
type approverGateCase struct {
	name, subject, authMethod                    string
	count                                        int
	members                                      []string
	minPermission, memberOf                      string
	provider                                     fakeIdentityProvider
	unconfigured, emptyRepo                      bool
	runUnreadable, baselineUnreadable, duplicate bool
}

func approverGateCases() []approverGateCase {
	alice := []string{"github:alice"}
	read := fakeIdentityProvider{perm: identity.PermissionRead}
	cases := []approverGateCase{
		{name: "count-only-oauth"},
		{name: "members-listed-oauth", members: alice},
		{name: "members-unlisted-oauth", members: alice, subject: "github:mallory"},
		{name: "members-listed-static", members: alice, authMethod: "static"},
		{name: "members-listed-static-min-permission", members: alice, authMethod: "static", minPermission: "write"},
		{name: "members-unlisted-static", members: alice, subject: "github:mallory", authMethod: "static"},
		{name: "members-listed-min-permission-satisfied", members: alice, minPermission: "write"},
		{name: "min-permission-rejected", minPermission: "write", provider: read},
		{name: "member-of-unmet", memberOf: "acme/reviewers"},
		{name: "min-permission-rejected-member-of-declared", minPermission: "write", memberOf: "acme/reviewers", provider: read},
		{name: "unlisted-static-below-tier", members: alice, subject: "github:mallory", authMethod: "static", minPermission: "write", provider: read},
		{name: "members-listed-forge-rejected", members: alice, memberOf: "acme/reviewers"},
		{name: "permission-lookup-error", minPermission: "write", provider: fakeIdentityProvider{permErr: errors.New("permission lookup failed")}},
		{name: "membership-lookup-error", memberOf: "acme/reviewers", provider: fakeIdentityProvider{memberErr: errors.New("membership lookup failed")}},
		{name: "provider-unconfigured", memberOf: "acme/reviewers", unconfigured: true},
		{name: "empty-repo-shadows-unconfigured", minPermission: "write", unconfigured: true, emptyRepo: true},
		{name: "agent-subject-forge-only", subject: operatorrole.CampaignActorSubject, minPermission: "write"},
		{name: "run-row-unreadable-members", members: alice, runUnreadable: true},
		{name: "baseline-unreadable-escalation", baselineUnreadable: true},
		{name: "duplicate-approval", count: 2, duplicate: true},
		{name: "bare-subject-min-permission-satisfied", subject: "octocat", authMethod: "static", minPermission: "write"},
	}
	for i := range cases {
		c := &cases[i]
		if c.subject == "" {
			c.subject = "github:alice"
		}
		if c.authMethod == "" {
			c.authMethod = "oauth"
		}
		if c.count == 0 {
			c.count = 1
		}
		if c.provider.perm == "" {
			c.provider.perm = identity.PermissionWrite
		}
	}
	return cases
}

func (c approverGateCase) server(t *testing.T) (*Server, *fakeApprovalRepo, *approvalRunRepo, *approvalAuditFake, *fakeIdentityProvider) {
	t.Helper()
	if c.unconfigured {
		// No GitHub entry. A typed nil would still supply an interface.
		s, ar, rr, au := newApprovalServerWithIdentityMap(t, nil, nil)
		return s, ar, rr, au, nil
	}
	return newApprovalServerWithIdentity(t, &c.provider)
}

func (c approverGateCase) seed(t *testing.T, rr *approvalRunRepo, au *approvalAuditFake) *run.Stage {
	t.Helper()
	if c.baselineUnreadable {
		// The workflow-level raise fires, but the stage type has no baseline.
		stage := seedEscalationApprovalRun(t, rr, countOnlyEscalationSpecYAML(t))
		stage.Type = run.StageTypeAcceptance
		return stage
	}
	spec := quorumPredicateSpec(c.count, c.minPermission, c.memberOf)
	if len(c.members) > 0 {
		members, err := json.Marshal(c.members)
		if err != nil {
			t.Fatal(err)
		}
		spec = append(spec, "              members: "...)
		spec = append(spec, members...)
		spec = append(spec, '\n')
	}
	stage := seedQuorumStageSpec(rr, au, spec)
	if c.emptyRepo {
		rr.mu.Lock()
		rr.runs[stage.RunID].Repo = ""
		rr.mu.Unlock()
	}
	return stage
}

type approverGateWant struct {
	status                 int
	permCalls, memberCalls int
	state                  run.StageState
	code, message          string
	details, snapshot      map[string]any
}

// Pin decoded JSON, including the distinction between absent and null.
// Only the stage ID and prior submission time come from the live fixture.
func approverGateExpectations() map[string]approverGateWant {
	submitted := func(count, eligible int, reached bool, subject, provider, class, method, channel string) map[string]any {
		return map[string]any{
			"count_required": float64(count), "count_eligible": float64(eligible), "quorum_reached": reached,
			"identity":        map[string]any{"provider": provider, "subject": subject},
			"submitter_class": class, "auth_method": method, "channel": channel,
		}
	}
	withMembers := func(snapshot map[string]any, principal string, listed bool, credential string) map[string]any {
		snapshot["members"] = []any{"github:alice"}
		snapshot["members_principal"] = principal
		snapshot["members_listed"] = listed
		snapshot["members_credential"] = credential
		return snapshot
	}
	alice := func() map[string]any {
		return submitted(1, 1, true, "github:alice", "github", "eligible", "oauth", "api")
	}
	listedWrite := withMembers(alice(), "github:alice", true, "oauth")
	bareWrite := submitted(1, 1, true, "octocat", "", "eligible", "static", "api")
	for _, snapshot := range []map[string]any{listedWrite, bareWrite} {
		snapshot["min_permission"] = "write"
		snapshot["resolved_permission"] = "write"
		snapshot["predicate_result"] = "satisfied"
	}
	listed := withMembers(alice(), "github:alice", true, "oauth")
	listed["predicate_result"] = "satisfied"
	agent := submitted(1, 0, false, "operator-agent/campaign", "", "agent", "oauth", "delegated")
	agent["min_permission"] = "write"

	unlisted := func(credential string) approverGateWant {
		return approverGateWant{
			status: 403, code: "approver_predicate_unmet", state: run.StageStateAwaitingApproval,
			message: "the approver is not on the gate's approvals.members allow-list",
			details: map[string]any{
				"subject": "github:mallory", "members": []any{"github:alice"}, "members_principal": "github:mallory",
				"predicate": "members", "escalated": false, "result": "rejected",
				"next_actions": []any{
					"Approve with a listed forge identity through a forge-verified credential (a `fishhawk token login` device-flow token, an OAuth authorization-server token, or a browser session from the forge sign-in); a static API token cannot satisfy a members leg even when its subject is listed, and an agent subject is never listed",
					"Or ask the workflow owner to add the principal to the gate's approvals.members list",
				},
			},
			snapshot: withMembers(map[string]any{"result": "rejected"}, "github:mallory", false, credential),
		}
	}
	belowTier := unlisted("static")
	belowTier.snapshot["min_permission"] = "write"
	belowTier.snapshot["resolved_permission"] = ""

	forgeRejected := func(required, resolved string, group, member any, snapshot map[string]any) approverGateWant {
		return approverGateWant{
			status: 403, code: "approver_predicate_unmet", state: run.StageStateAwaitingApproval,
			message: "the approver does not meet the gate's forge predicate (permission tier or membership)",
			details: map[string]any{
				"subject": "github:alice", "required_permission": required, "resolved_permission": resolved,
				"member_of": group, "member_resolved": member, "escalated": false, "result": "rejected",
			},
			snapshot: snapshot,
		}
	}
	low := forgeRejected("write", "read", nil, nil, map[string]any{
		"result": "rejected", "min_permission": "write", "resolved_permission": "read",
	})
	low.permCalls = 1
	lowWithGroup := forgeRejected("write", "read", "acme/reviewers", nil, map[string]any{
		"result": "rejected", "min_permission": "write", "resolved_permission": "read",
		"member_of": "acme/reviewers", "member_resolved": nil,
	})
	lowWithGroup.permCalls = 1
	unmet := forgeRejected("", "", "acme/reviewers", false, map[string]any{
		"result": "rejected", "member_of": "acme/reviewers", "member_resolved": false,
	})
	unmet.memberCalls = 1
	listedUnmet := unmet
	listedUnmet.snapshot = withMembers(maps.Clone(unmet.snapshot), "github:alice", true, "oauth")

	unavailable := func(predicate string, ref any, permCalls, memberCalls int) approverGateWant {
		return approverGateWant{
			status: 503, code: "forge_unavailable", state: run.StageStateAwaitingApproval,
			permCalls: permCalls, memberCalls: memberCalls,
			message: "the forge permission/membership API was unavailable; the approval gate failed closed",
			details: map[string]any{
				"retryable": true, "predicate": predicate, "ref": ref,
				"next_actions": []any{"Retry the approval once the forge is reachable; the forge permission/membership API was unavailable"},
			},
		}
	}
	wants := map[string]approverGateWant{
		"count-only-oauth":       {status: 200, state: run.StageStateSucceeded, snapshot: alice()},
		"members-listed-oauth":   {status: 200, state: run.StageStateSucceeded, snapshot: listed},
		"members-unlisted-oauth": unlisted("oauth"),
		"members-listed-static": {
			status: 403, code: "approver_predicate_unmet", state: run.StageStateAwaitingApproval,
			message: "the approver is on the gate's approvals.members allow-list, but the credential that authenticated this request is not forge-verified",
			details: map[string]any{
				"subject": "github:alice", "members": []any{"github:alice"}, "members_principal": "github:alice",
				"predicate": "members", "escalated": false, "result": "rejected",
				"reason": "credential_not_forge_verified", "credential_kind": "static",
				"forge_verified_kinds": []any{"session", "oauth", "oauth_as"},
				"next_actions": []any{
					"Re-approve as the same principal with a forge-verified credential: a `fishhawk token login` device-flow token (oauth), an OAuth authorization-server token (oauth_as), or a browser session from the forge sign-in (session)",
					"A static API token, whether minted by `fishhawkd token issue` or as a child token through POST /v0/tokens, cannot satisfy a members leg; it keeps working for non-approval calls",
				},
			},
			snapshot: withMembers(map[string]any{"result": "rejected"}, "github:alice", true, "static"),
		},
		"members-unlisted-static":                    unlisted("static"),
		"members-listed-min-permission-satisfied":    {status: 200, state: run.StageStateSucceeded, permCalls: 1, snapshot: listedWrite},
		"min-permission-rejected":                    low,
		"member-of-unmet":                            unmet,
		"min-permission-rejected-member-of-declared": lowWithGroup,
		"unlisted-static-below-tier":                 belowTier,
		"members-listed-forge-rejected":              listedUnmet,
		"permission-lookup-error":                    unavailable("min_permission", nil, 1, 0),
		"membership-lookup-error":                    unavailable("member_of", "acme/reviewers", 0, 1),
		"provider-unconfigured": {
			status: 503, code: "forge_unavailable", state: run.StageStateAwaitingApproval,
			message: "no identity provider is configured for the run's forge, so the gate's permission/membership predicate cannot be evaluated; the approval gate failed closed",
			details: map[string]any{
				"retryable": false, "reason": "identity_provider_unconfigured", "forge": "github",
				"predicate": "member_of", "ref": "acme/reviewers",
				"next_actions": []any{"Set FISHHAWKD_OAUTH_CLIENT_ID (plus GitHub App credentials for authenticated permission reads) so fishhawkd constructs the GitHub identity provider"},
			},
		},
		"empty-repo-shadows-unconfigured": unavailable("min_permission", nil, 0, 0),
		"agent-subject-forge-only":        {status: 200, state: run.StageStateAwaitingApproval, snapshot: agent},
		"run-row-unreadable-members": {
			status: 503, code: "forge_unavailable", state: run.StageStateAwaitingApproval,
			message: "the run row could not be read, so the run's forge is unknown and the gate's approvals.members allow-list could not be evaluated; the approval gate failed closed",
			details: map[string]any{
				"retryable": true, "reason": "run_row_unreadable", "predicate": "members", "ref": nil,
				"next_actions": []any{"Retry the approval; the run row read failed transiently, so the run's forge could not be determined"},
			},
		},
		"baseline-unreadable-escalation": {
			status: 503, code: "escalation_unevaluable", state: run.StageStateAwaitingApproval,
			message: "the gate's baseline approvals block could not be read while an escalation is firing, so the effective (baseline plus escalation) requirement is unknowable; the approval gate failed closed rather than enforcing a partially-known requirement",
			details: map[string]any{
				"retryable": true, "reason": "baseline_unreadable",
				"next_actions": []any{"Retry the approval; if it persists, check that the run's cached workflow spec declares this stage type"},
			},
		},
		"duplicate-approval": {
			status: 200, state: run.StageStateAwaitingApproval,
			snapshot: submitted(2, 1, false, "github:alice", "github", "eligible", "oauth", "api"),
		},
		"bare-subject-min-permission-satisfied": {status: 200, state: run.StageStateSucceeded, permCalls: 1, snapshot: bareWrite},
	}
	staticWrite := wants["members-listed-static"]
	staticWrite.snapshot = maps.Clone(staticWrite.snapshot)
	staticWrite.snapshot["min_permission"] = "write"
	staticWrite.snapshot["resolved_permission"] = ""
	wants["members-listed-static-min-permission"] = staticWrite
	return wants
}

// TestApproverGateCharacterization drives handleSubmitApproval directly,
// bypassing middleware. Check the repositories after the handler returns.
func TestApproverGateCharacterization(t *testing.T) {
	wants := approverGateExpectations()
	for _, c := range approverGateCases() {
		want, ok := wants[c.name]
		if !ok {
			t.Fatalf("missing expectation or duplicate input for %q", c.name)
		}
		delete(wants, c.name)
		t.Run(c.name, func(t *testing.T) {
			s, ar, rr, au, provider := c.server(t)
			stage := c.seed(t, rr, au)
			var fault *callerScopedGetRunFailRepo
			if c.runUnreadable {
				fault = &callerScopedGetRunFailRepo{approvalRunRepo: rr, fn: checkApprovalPredicatesFn, err: errors.New("injected run read failure")}
				s.cfg.RunRepo = fault
			}
			id := credentialIdentity(c.subject, c.authMethod)
			const body = `{"decision":"approve"}`
			w := submitApprovalWithIdentity(t, s, stage.ID, &id, body)
			check := func(label string, got, want any) {
				t.Helper()
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %#v, want %#v", label, got, want)
				}
			}
			check("status", w.Code, want.status)
			if fault != nil {
				check("GetRun fault fired", fault.Fired() >= 1, true)
			}
			if c.unconfigured {
				_, configured := s.cfg.IdentityProviders["github"]
				check("GitHub provider present", configured, false)
			}
			if c.duplicate {
				first := decodeApprovalBodyMap(t, w)
				_, duplicate := first["duplicate_submission"]
				check("first response has duplicate_submission", duplicate, false)
				rows, err := ar.ListForStage(t.Context(), stage.ID)
				if err != nil || len(rows) != 1 {
					t.Fatalf("first approval rows = %v, err = %v, want one row", rows, err)
				}
				priorTime := rows[0].SubmittedAt.UTC().Format(time.RFC3339)
				check("first submission audit count", countAppendedCategory(au, "approval_submitted"), 1)
				w = submitApprovalWithIdentity(t, s, stage.ID, &id, body)
				check("duplicate status", w.Code, 200)
				dup := decodeApprovalBodyMap(t, w)
				for key, value := range map[string]any{
					"duplicate_submission": true, "prior_decision": "approve",
					"prior_submitted_at": priorTime, "approver_subject": "github:alice",
				} {
					check(key, dup[key], value)
				}
			}
			if provider != nil {
				check("permission calls", provider.permCalls, want.permCalls)
				check("membership calls", provider.memberCalls, want.memberCalls)
			}
			check("stage state", membersStageState(rr, stage), want.state)
			if want.status != 200 {
				details := maps.Clone(want.details)
				details["stage_id"] = stage.ID.String()
				check("error response", decodeApprovalBodyMap(t, w), map[string]any{
					"error": map[string]any{"code": want.code, "message": want.message, "details": details},
				})
			}
			submissions, rejections := 0, 0
			switch want.status {
			case 200:
				submissions = 1
			case 403:
				rejections = 1
			}
			check("approval rows", approvalRowCount(t, ar, stage), submissions)
			check("approval_submitted", countAppendedCategory(au, "approval_submitted"), submissions)
			check("approval_predicate_rejected", countAppendedCategory(au, "approval_predicate_rejected"), rejections)
			switch want.status {
			case 200:
				check("submitted snapshot", approvalPayloadFor(t, au, c.subject)["predicate_snapshot"], want.snapshot)
			case 403:
				check("rejected snapshot", predicateRejectionSnapshot(t, au, c.subject), want.snapshot)
			}
		})
	}
	for name := range wants {
		t.Errorf("missing input for %q", name)
	}
}
