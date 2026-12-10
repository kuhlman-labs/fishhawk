package audit

// MergeEvidenceCategories returns the per-run chain categories that record an
// observed merge of a run's pull request: pr_merged (the forge webhook),
// post_merge_observed (the post-merge observer) and merge_observation_recorded
// (the operator-attributed record-merge-observation verb, E64.32 / #3136).
//
// It is the ONE category set two readers share: the server's
// runPRObservablyMerged (the reconcile verb and the completion_blocked
// recovery discrimination) and captainrequest's run_merged retirement
// predicate (ADR-159 D4). Adding a category here widens both at once, so
// they can never disagree about whether a run merged. A run that succeeded
// with none of these entries on its own chain has NOT merged.
//
// Each call returns a fresh slice, so a caller cannot mutate the shared list.
func MergeEvidenceCategories() []string {
	return []string{"pr_merged", "post_merge_observed", "merge_observation_recorded"}
}
