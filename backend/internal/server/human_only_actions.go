package server

// This file is the ADR-143 D2 registry of human-only actions: the closed list
// of actions the D1 credential-kind test (`session` only) governs, plus the
// recorded exclusions with their reasons. The guards read it
// (humanOnlyActionEnforced) and two tests read it:
// TestHumanOnlyActions_EnforcedSetPinned pins the set of enforced entries, and
// TestHumanOnlyActions_CompletenessOverAgentRefusals checks that every
// function refusing a caller on isAgentSubject / operatorrole.IsTokenSubject /
// captainActorIsAgent, or on a delegated flag, is named here as a D2 site or
// an exclusion site (or in the test's own table of non-refusing classifiers).
//
// Mark rules (ADR-143 D2): every D2 action is listed from the first change and
// only its enforced mark varies. A mark is SET only by the action's enabling
// change and CLEARED only by an amendment of ADR-143. A later verb that clears
// a server-check concern MUST be added to serverCheckClearAction's verbs in
// the change that adds it, so it is enforced from that change. The list grows
// only by amendment.

// humanOnlyActionServerCheckClear is the id of the enforced D2 entry: clearing a
// server-check concern by any verb.
const humanOnlyActionServerCheckClear = "server_check_clear"

// humanOnlyAction is one ADR-143 D2 entry.
type humanOnlyAction struct {
	// ID is the stable registry id.
	ID string
	// Basis cites the records that reserve the action to a human.
	Basis string
	// Verbs are the clearing verbs the entry covers (the clearVerb* values
	// passed to refuseNonHumanServerCheckClear).
	Verbs []string
	// Sites are the production functions that enforce the entry.
	Sites []string
	// Enforced is the D1 mark: true once the enabling change has landed.
	Enforced bool
}

// humanOnlyExclusion is one ADR-143 D2 recorded exclusion: an action that
// keeps its present guard, with the clause, the reason and the production
// functions whose refusal it covers.
type humanOnlyExclusion struct {
	Clause string
	Reason string
	Sites  []string
}

// serverCheckClearAction is the server-check clearing D2 entry (ADR-143 D2; ADR-084 rule 5
// and Amendment A1). Its enabling change is #5228. ADR-143 Amendment A1
// (#5229) adds the two waive-proposal decisions, confirm and reject, enforced
// from the change that adds them. Neither has an MCP or CLI tool: only a human
// on a Web UI session decides a proposal. Proposing is NOT a D2 verb, because
// an agent may propose (it clears nothing).
var serverCheckClearAction = humanOnlyAction{
	ID:    humanOnlyActionServerCheckClear,
	Basis: "ADR-143 D2 and Amendment A1; ADR-084 rule 5 and Amendment A1",
	Verbs: []string{
		clearVerbWaive, clearVerbBulkWaive, clearVerbDefer, clearVerbResolve,
		clearVerbConfirmWaiveProposal, clearVerbRejectWaiveProposal,
	},
	Sites: []string{
		"server.refuseNonHumanServerCheckClear",
		"server.handleResolveConcerns",
	},
	Enforced: true,
}

// humanOnlyActionWatchSeatAttach is the id of the officer-of-the-watch seat
// attach entry.
const humanOnlyActionWatchSeatAttach = "watch_seat_attach"

// watchSeatAttachAction is the D2 entry for attaching an officer-of-the-watch
// seat (ADR-151 D1, E116.2 / #5711). It is not enforced: until ADR-148
// adoption step 1 the interim path admits the sitting captain's own
// write:approvals api token and refuses a cookie session, the reverse of D1.
var watchSeatAttachAction = humanOnlyAction{
	ID:       humanOnlyActionWatchSeatAttach,
	Basis:    "ADR-151 D1; ADR-143 D2",
	Sites:    []string{"server.handleAttachWatchSeat"},
	Enforced: false,
}

// humanOnlyActions is the D2 list.
var humanOnlyActions = []humanOnlyAction{serverCheckClearAction, watchSeatAttachAction}

// humanOnlyExclusions are ADR-143 D2's recorded exclusions (i)–(vii). A site
// is the package-qualified function name ("pkg.Func"; methods drop the
// receiver). Exclusion (i) lists the shared evaluator. Only its ratification
// eligibility leg refuses agents. Exclusion (v) carries the
// repository all stop's credential ladder (server.allStopVerbGuard), which
// the operator ruled at #5710's plan gate falls under it: ADR-151 D5 states
// the credential rule for engage and release. It also carries the watch-hold
// clear and renew authority (server.dispatchHoldClearAuthority): ADR-151
// D2(a) states its credential rule.
// It also carries the compliance export's agent refusal
// (server.refuseAgentAuditExport, #6009): Captain ruling D25 A states the
// credential rule; the guard admits human api tokens, so it is not D1's
// session-only test, and it refuses more than (iv)'s run-bound and
// operator-agent tokens.
// It also carries the captain-request answer and dismiss agent refusal
// (server.refuseAgentCaptainRequestReply, #5934): ADR-159 D3's decided record
// states the credential kind and the channel of a reply, and the guard admits
// a human api token as well as a session, so it is not D1's session-only
// test.
// #5920 first fan-in repair exception (Captain ruling 2026-12-24 on #5920: every agent identity refused the exception, a non-agent operator admitted; ordinary fix-ups unchanged)
// First Officer condition C5 on run f2a0a6bf admits a nondelegated non-agent
// operator and refuses every agent identity the exception. Ordinary fix-ups
// by agents and delegated callers are unchanged.
var humanOnlyExclusions = []humanOnlyExclusion{
	{
		Clause: "(i)",
		Reason: "ADR ratification: ADR-113 D2(a) admits only an oauth api token and refuses a cookie session, the reverse of D1; D2(b) admits an SSH signature whatever credential submits it (ADR-139 keeps both). Only the shared evaluator's ratification eligibility leg refuses agents.",
		Sites:  []string{"server.evaluateApprover"},
	},
	{
		Clause: "(ii)",
		Reason: "stage approval gates, including the human-executor review gate: ADR-123 sets the credential rule for a gate that declares approvals.members",
		Sites:  []string{"server.refuseAgentOnHumanReviewGate"},
	},
	{
		Clause: "(iii)",
		Reason: "the escape-closure attestation: ADR-117 A1.3 decides its credential kinds",
		Sites:  []string{"server.escapeClose"},
	},
	{
		Clause: "(iv)",
		Reason: "actions whose guard refuses only run-bound and operator-agent tokens (grooming, upkeep and comms dispositions; campaign hotfix; review rerun): whether D1 applies to them is a separate decision",
		Sites: []string{
			"server.requireOperatorCapture",
			"server.handleCampaignHotfix",
			"server.handleRerunReview",
			"server.refuseAgentCrewEscalationDecision", // #5927: the crew-escalation ruling verb
		},
	},
	{
		Clause: "(v)",
		Reason: "actions whose own decided record states a credential kind or a channel (ADR-126 D5 security dispositions, ADR-139 human acts, ADR-151 D2(a) watch-hold clear and renew authority, ADR-151 D5 repository all stop engage and release), and the compliance export's agent refusal (#6009, Captain ruling D25 A: every agent identity refused, a human token or session admitted), and the captain-request answer and dismiss agent refusal (ADR-159 D3 states the credential kind and channel of a reply: every agent identity refused, a human token or session admitted; #5934). #5920 first fan-in repair exception (Captain ruling 2026-12-24 on #5920: every agent identity refused the exception, a non-agent operator admitted; ordinary fix-ups unchanged). Only a nondelegated non-agent operator is admitted to the exception. Every agent identity is refused the exception. Ordinary fix-ups by agents and delegated callers are unchanged. Operator publication (ADR-180 point 2 states the credential kinds: a device-login or OAuth token bound to a GitHub identity, for now a device-login token only; #5444).",
		Sites: []string{
			"server.dispatchHoldClearAuthority", "server.allStopVerbGuard", "server.refuseAgentAuditExport",
			"server.refuseAgentCaptainRequestReply", "server.handleFixupStage", "server.publicationCaller",
		},
	},
	{
		Clause: "(vi)",
		Reason: "labelling a concern's judgement, and resolving with operator evidence a concern that is not a server-check concern: ADR-117 D1 sets no credential rule and Amendment A1 reaches only server-check concerns",
		Sites:  []string{"server.handleLabelConcern"},
	},
	{
		Clause: "(vii)",
		Reason: "the captain seat verbs, delegation confirm and lower, first-officer seat attach and retire, and watch-seat retire: ADR-083 decides captain identity and must be amended (after its record is backfilled) before D1 applies",
		Sites: []string{
			"server.captainActorIsAgent",
			"server.handleCaptainVerb",
			"server.handleDelegationConfirm",
			"server.handleDelegationLower",
			"server.authorizeSeatCaptainAct",
			"server.handleAttachFirstOfficerSeat",
			"server.handleRetireFirstOfficerSeat",
			"server.handleRetireWatchSeat",
			"captain.guardActor",
			"delegationconfirm.GuardActor",
		},
	},
}

// humanOnlyActionEnforced reports whether the D2 entry id carries the D1
// enforced mark. An unknown id is not enforced.
func humanOnlyActionEnforced(id string) bool {
	for _, a := range humanOnlyActions {
		if a.ID == id {
			return a.Enforced
		}
	}
	return false
}
