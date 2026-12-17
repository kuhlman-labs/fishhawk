// Package catalog is the NAME-ONLY leaf of backend/internal/devfixtures
// (E72.2 / #3326): the closed set of seeded acceptance-preview scenario
// names plus a one-line description of each.
//
// It exists as its own package, importing nothing but the standard
// library, so a pure classifier such as backend/internal/plan can ask
// "is this token a known fixture scenario?" without dragging the
// DB-bearing devfixtures package (run/db, artifact/db, audit/db, pgx,
// yaml) into its import graph. devfixtures itself re-exports Names and
// the two-way test in that package pins this list to the embedded
// scenario files, so a name here without a YAML — or a YAML without a
// name here — fails in-loop.
package catalog

import "sort"

// descriptions is the single source of truth for the catalog: the key set
// IS the name set, and each value is the one-line description GET
// /v0/dev/fixtures renders. Kept as a map so a name cannot be added
// without a description (a nil-description row would be a confusing list
// entry for the acceptance agent that reads it).
var descriptions = map[string]string{
	"acceptance-dispatched":   "feature_change run: plan, implement and review succeeded, acceptance stage (agent) dispatched with a pull_request_opened head and an acceptance_dispatched anchor; carries an approved standard_v1 plan whose verification.acceptance_criteria declares two drivable criteria plus a pull_request artifact, so the acceptance prompt serves real criteria ids — ready to receive an acceptance transcript and verdict.",
	"acceptance-rebased-head": "three feature_change runs, each with plan, implement and review succeeded and the acceptance stage (agent) dispatched behind an approved standard_v1 plan (two drivable criteria) and a pull_request artifact: rebased-run (pull_request_opened then a clean branch_rebased), rebased-parent (integration_commit_recorded then a clean branch_rebased) and late-integration-parent (fixup_pushed then a later integration_commit_recorded), so the acceptance prompt names the advanced head and each parent the consolidated branch with no pull request number (#4874).",
	"acceptance-vouched-head": "five feature_change runs, each with plan, implement and review succeeded and the acceptance stage (agent) dispatched behind an approved standard_v1 plan (two drivable criteria) and a pull_request artifact, around operator_commit_vouched rows: vouched-run (a server-verified vouch S -> V before the anchor; the prompt names V), vouched-then-rebased-run (a verified vouch then a clean branch_rebased from it; names the merge commit), unverified-vouch-run (a legacy vouch with no advance keys; names S), vouched-parent (integration_commit_recorded then a verified vouch; names the vouched head on the consolidated branch) and vouched-after-dispatch-run (the verified vouch after the anchor; the prompt names V while a signed verdict binds S) (#4874).",
	"grooming-confirm-gate":   "backlog_grooming run: groom (plan, agent) succeeded with a grooming_report and one approval; confirm (review, human) parked at awaiting_approval; no implement stage.",
	"implement-running":       "Three feature_change runs. On target-run, a signed category C implement failure parks the first attempt for retry (#4426). Inspect stage_fixup_triggered on with-running-fixup (fixup-running, delegated convergent_concerns, 11 IDs) and with-queued-fixup (fixup-queued, pending, manual, 10 IDs). Only the audit rows carry concern IDs (#5762).",
	"plan-defect-ready":       "Three independent runs for implement plan reports. target-run has an approved plan, gateless-run has an unapproved plan and review-run has an executing review.",
	"plan-gate-criteria":      "feature_change run: plan stage parked at awaiting_approval carrying a valid standard_v1 plan whose verification.acceptance_criteria declares two drivable criteria, plus implement/review/acceptance stages at pending — drives the approve-time amend_acceptance_criteria channel (retire / restate / add) and renders the resulting acceptance prompt via the pending acceptance stage.",
	"plan-gate-parked":        "feature_change run: plan stage parked at awaiting_approval carrying a valid standard_v1 plan artifact.",
	"split-parent-linked":     "two feature_change runs on repo stub/parent-close (one per forge family), each carrying one split_children_filed linkage row (parent #100, contract child #103, parent_forge github / gitlab) so a stub-forge issues.closed delivery for #103 closes the parent through the E50.6 watcher.",
	"trace-upload-target":     "feature_change run: plan stage dispatched, with a four-row backdated cost_recorded spend baseline (aged 1h5m, 2h, 3h, 4h) so a trace upload can trip spend_alert.",
}

// Names is the sorted closed set of scenario names. It is a fresh slice on
// every call so a caller cannot mutate the catalog.
func Names() []string {
	names := make([]string, 0, len(descriptions))
	for n := range descriptions {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Known reports whether name is a catalog scenario. Exact, case-sensitive
// match: the classifier that consumes this lowercases its input first, and
// every catalog name is lowercase.
func Known(name string) bool {
	_, ok := descriptions[name]
	return ok
}

// Description returns the one-line description for name, or "" for a name
// the catalog does not carry.
func Description(name string) string {
	return descriptions[name]
}
