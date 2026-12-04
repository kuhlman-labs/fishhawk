package audit

import (
	"reflect"
	"testing"
)

// TestMergeEvidenceCategories pins the shared merge-evidence set: exactly
// pr_merged, post_merge_observed and merge_observation_recorded, in that
// order, each a registered category, and each call a fresh slice.
// COUNTERFACTUAL: drop one category from MergeEvidenceCategories -> the
// equality fails -> red (and server's
// TestRunPRObservablyMerged_EachSharedCategory sub-test for that category
// goes red too).
func TestMergeEvidenceCategories(t *testing.T) {
	want := []string{"pr_merged", "post_merge_observed", "merge_observation_recorded"}
	got := MergeEvidenceCategories()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeEvidenceCategories() = %v, want %v", got, want)
	}
	for _, c := range got {
		if !IsKnownCategory(c) {
			t.Errorf("%q is not a registered audit category", c)
		}
	}
	got[0] = "mutated"
	if again := MergeEvidenceCategories(); again[0] != "pr_merged" {
		t.Errorf("MergeEvidenceCategories shares its backing array: a caller's write leaked (%v)", again)
	}
}
