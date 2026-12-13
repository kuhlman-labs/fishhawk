package decisionrecord

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func checkNoTopics(t *testing.T, idx *Index, paths []string) int {
	t.Helper()
	want, err := Select(idx, paths)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SelectWithTopics(idx, NoTopics(), paths)
	if err != nil || len(got) != len(want) {
		t.Fatalf("%v: got %d matches, %v, want %d", paths, len(got), err, len(want))
	}
	for i, m := range want {
		if !reflect.DeepEqual(got[i], RankedMatch{Match: m, Kind: MatchKindPath}) {
			t.Errorf("%v: rank %d = %+v, want path match %+v", paths, i+1, got[i], m)
		}
	}
	return len(got)
}

func TestSelectWithTopics_NoTopicsEqualsSelect(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001", AppliesTo: []string{"**"}, SupersededBy: []string{"ADR-002"}},
		{ID: "ADR-002", AppliesTo: []string{"src/**"}, AmendedBy: []string{"ADR-003"}},
		{ID: "ADR-003", SupersededBy: []string{"ADR-001"}},
	}}
	checkNoTopics(t, idx, nil)
	checkNoTopics(t, idx, []string{"src/a", "src/a", "docs/b"})
}

// Every topic fixture uses the same two distinct paths. Check the complete
// order and final ranks before inspecting individual matches.
func selectForTopics(t *testing.T, idx *Index, tm *TopicMap, want ...string) []RankedMatch {
	t.Helper()
	paths := []string{"src/a", "docs/b"}
	touched, err := TouchTopics(tm, paths)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SelectWithTopics(idx, touched, paths)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for i, m := range got {
		order = append(order, m.Record.ID)
		if m.Rank != i+1 {
			t.Errorf("%s rank = %d, want %d", m.Record.ID, m.Rank, i+1)
		}
	}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	return got
}

func checkTopicMatch(t *testing.T, m RankedMatch, name string, count int) {
	t.Helper()
	if m.Kind != MatchKindTopic || m.Topic != name || m.TopicPaths != count || m.MatchedPaths != 0 || m.RankPaths != 0 {
		t.Errorf("%s = %s %q/%d, path counts %d/%d, want topic %q/%d and no path counts",
			m.Record.ID, m.Kind, m.Topic, m.TopicPaths, m.MatchedPaths, m.RankPaths, name, count)
	}
}

func TestSelectWithTopics_PathOutranksTopic(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001", Status: StatusProposed, AppliesTo: []string{"src/**"}},
		{ID: "ADR-002", Status: StatusAccepted},
	}}
	tm := &TopicMap{Topics: []Topic{{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-002"}}}}
	got := selectForTopics(t, idx, tm, "ADR-001", "ADR-002")
	checkTopicMatch(t, got[1], "docs", 1)
}

func TestSelectWithTopics_TopicSpecificityOrder(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001", Status: StatusAccepted},
		{ID: "ADR-002", Status: StatusAccepted},
		{ID: "ADR-003", Status: StatusProposed},
		{ID: "ADR-0002", Status: StatusAccepted},
		{ID: "ADR-004", Status: StatusAccepted},
	}}
	tm := &TopicMap{Topics: []Topic{
		{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-002", "ADR-0002", "ADR-004"}},
		{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-001", "ADR-003"}},
	}}
	got := selectForTopics(t, idx, tm, "ADR-001", "ADR-004", "ADR-0002", "ADR-002", "ADR-003")
	checkTopicMatch(t, got[0], "src", 1)
	checkTopicMatch(t, got[1], "all", 2)
}

func TestSelectWithTopics_FollowedRecordTakesRootKind(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001", SupersededBy: []string{"ADR-002"}},
		{ID: "ADR-002", AmendedBy: []string{"ADR-003"}},
		{ID: "ADR-003"},
	}}
	tm := &TopicMap{Topics: []Topic{{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-001"}}}}
	got := selectForTopics(t, idx, tm, "ADR-002", "ADR-003", "ADR-001")
	for _, m := range got {
		checkTopicMatch(t, m, "all", 2)
	}
	if !slices.Equal(got[0].Via, []string{"ADR-001"}) || !slices.Equal(got[1].AmendsVia, []string{"ADR-002"}) {
		t.Fatalf("missing successor or amendment provenance: %+v", got)
	}
}

func TestSelectWithTopics_ReachedFromBothKindsIsPath(t *testing.T) {
	// The first root in index order is a topic. Both roots reach ADR-003,
	// also listed alongside ADR-002. ADR-004 matches one path and inherits two.
	idx := &Index{Records: []Record{
		{ID: "ADR-001", SupersededBy: []string{"ADR-003"}, AmendedBy: []string{"ADR-004"}},
		{ID: "ADR-002", AppliesTo: []string{"**"}, SupersededBy: []string{"ADR-003", "ADR-004"}},
		{ID: "ADR-003"},
		{ID: "ADR-004", AppliesTo: []string{"src/**"}},
	}}
	tm := &TopicMap{Topics: []Topic{{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-001", "ADR-002", "ADR-003"}}}}
	got := selectForTopics(t, idx, tm, "ADR-003", "ADR-002", "ADR-001", "ADR-004")
	for _, i := range []int{0, 1, 3} {
		m := got[i]
		if m.Kind != MatchKindPath || m.Topic != "" || m.TopicPaths != 0 || m.RankPaths != 2 {
			t.Errorf("lost path match: %+v", m)
		}
	}
	if got[0].MatchedPaths != 0 || got[1].MatchedPaths != 2 || got[3].MatchedPaths != 1 ||
		!slices.Equal(got[0].Via, []string{"ADR-001", "ADR-002"}) ||
		!slices.Equal(got[3].Via, []string{"ADR-002"}) || !slices.Equal(got[3].AmendsVia, []string{"ADR-001"}) {
		t.Errorf("want direct counts and both roots' links: %+v", got)
	}
}

func TestSelectWithTopics_AmendmentFollowsAmendedAcrossKinds(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001"},
		{ID: "ADR-002", AppliesTo: []string{"src/**"}, Amends: []string{"ADR-001"}},
	}}
	tm := &TopicMap{Topics: []Topic{{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-001"}}}}
	got := selectForTopics(t, idx, tm, "ADR-001", "ADR-002")
	checkTopicMatch(t, got[0], "docs", 1)
	if got[1].Kind != MatchKindPath || !slices.Equal(got[1].AmendsVia, []string{"ADR-001"}) {
		t.Errorf("want a path amendment of ADR-001, got %+v", got[1])
	}
}

func TestSelectWithTopics_RecordInTwoTopicsTakesNarrower(t *testing.T) {
	idx := &Index{Records: []Record{{ID: "ADR-001"}}}
	tm := &TopicMap{Topics: []Topic{
		{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-001"}},
		{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-001"}},
	}}
	got := selectForTopics(t, idx, tm, "ADR-001")
	checkTopicMatch(t, got[0], "src", 1)
}

func TestSelectWithTopics_ConvergingRoots(t *testing.T) {
	// S6: ADR-001 is walked first. First-root-wins would leave the unlisted
	// successor ADR-003 with all/2 even after src/1 reaches it via ADR-002.
	idx := &Index{Records: []Record{
		{ID: "ADR-001", Status: StatusSuperseded, SupersededBy: []string{"ADR-003"}},
		{ID: "ADR-002", Status: StatusSuperseded, SupersededBy: []string{"ADR-003"}},
		{ID: "ADR-003", Status: StatusAccepted},
	}}
	tm := &TopicMap{Topics: []Topic{
		{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-001"}},
		{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-002"}},
	}}
	got := selectForTopics(t, idx, tm, "ADR-003", "ADR-002", "ADR-001")
	checkTopicMatch(t, got[0], "src", 1)
	if !slices.Equal(got[0].Via, []string{"ADR-001", "ADR-002"}) {
		t.Errorf("shared successor Via = %v", got[0].Via)
	}
}

func TestSelectWithTopics_RootReachedByOtherRoots(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-001"},
		{ID: "ADR-002", SupersededBy: []string{"ADR-001"}},
		{ID: "ADR-003", SupersededBy: []string{"ADR-001"}},
	}}
	tm := &TopicMap{Topics: []Topic{
		{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-001"}},
		{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-002"}},
		{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-003"}},
	}}
	got := selectForTopics(t, idx, tm, "ADR-003", "ADR-002", "ADR-001")
	checkTopicMatch(t, got[2], "docs", 1)
	slices.Reverse(idx.Records)
	got = selectForTopics(t, idx, tm, "ADR-003", "ADR-002", "ADR-001")
	checkTopicMatch(t, got[2], "docs", 1)
}

func TestSelectWithTopics_StandingIsNotSelected(t *testing.T) {
	idx := &Index{Records: []Record{{ID: "ADR-001"}, {ID: "ADR-002"}}}
	tm := &TopicMap{Topics: []Topic{{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-001"}}}, Standing: []string{"ADR-002"}}
	selectForTopics(t, idx, tm, "ADR-001")
}

func TestSelectWithTopics_UntouchedTopicContributesNothing(t *testing.T) {
	idx := &Index{Records: []Record{{ID: "ADR-001"}, {ID: "ADR-002", AppliesTo: []string{"src/**"}}}}
	tm := &TopicMap{Topics: []Topic{{Name: "lib", Paths: []string{"lib/**"}, Records: []string{"ADR-001"}}}}
	selectForTopics(t, idx, tm, "ADR-002")
}

func TestSelectWithTopics_InvalidIndex(t *testing.T) {
	tm := &TopicMap{Topics: []Topic{{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-001"}}}}
	paths := []string{"src/a"}
	set, err := TouchTopics(tm, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		record Record
		detail string
	}{
		{"path", Record{ID: "ADR-001", AppliesTo: []string{"["}}, `path predicate: malformed glob "["`},
		{"successor", Record{ID: "ADR-001", SupersededBy: []string{"ADR-999"}}, `superseded_by "ADR-999"`},
		{"amendment", Record{ID: "ADR-001", AmendedBy: []string{"ADR-999"}}, `amended_by "ADR-999"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &Index{Records: []Record{tc.record, {ID: "ADR-002", AppliesTo: []string{"src/**"}}}}
			got, err := SelectWithTopics(idx, set, paths)
			if got != nil || !errors.Is(err, ErrInvalidIndex) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("got %+v, %v, want no matches and ErrInvalidIndex naming %s", got, err, tc.detail)
			}
		})
	}
}
