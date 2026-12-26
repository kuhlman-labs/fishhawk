package decisionrecord

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestMatchKindString(t *testing.T) {
	if MatchKindPath != 0 || MatchKindPath.String() != "path" ||
		MatchKindTopic.String() != "topic" || MatchKind(99).String() != "unknown" {
		t.Fatalf("path = %d (%s), topic = %s, invalid = %s", MatchKindPath, MatchKindPath, MatchKindTopic, MatchKind(99))
	}
}

func TestNoTopicsIsEmpty(t *testing.T) {
	set := NoTopics()
	if _, ok := set.TopicOf("ADR-001"); ok || set.Len() != 0 || len(set.Topics()) != 0 {
		t.Fatalf("NoTopics returned a nonempty set: %+v", set.Topics())
	}
}

func TestTouchTopics_CountsDistinctPaths(t *testing.T) {
	tm := &TopicMap{Topics: []Topic{
		{Name: "source", Paths: []string{"src/**", "**/*.go"}, Records: []string{"ADR-002", "ADR-001"}},
		{Name: "api", Paths: []string{"src/api/**"}},
	}}
	set, err := TouchTopics(tm, []string{"src/api/a.go", "src/api/a.go", "src/b.txt", "README.md"})
	want := []TouchedTopic{
		{Name: "source", MatchedPaths: 2, Records: []string{"ADR-002", "ADR-001"}},
		{Name: "api", MatchedPaths: 1},
	}
	if err != nil || set.Len() != len(want) || !reflect.DeepEqual(set.Topics(), want) {
		t.Fatalf("touched = %+v, %v, want %+v", set.Topics(), err, want)
	}
}

func TestTouchTopics_UntouchedOmitted(t *testing.T) {
	tm := &TopicMap{
		Topics: []Topic{
			{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-001"}},
			{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-002"}},
		},
		Standing: []string{"ADR-003"},
	}
	set, err := TouchTopics(tm, []string{"src/main.go"})
	_, untouched := set.TopicOf("ADR-001")
	_, standing := set.TopicOf("ADR-003")
	if err != nil || set.Len() != 1 || untouched || standing {
		t.Fatalf("touched = %+v, %v, want only src without standing", set.Topics(), err)
	}
}

func TestTouchTopics_NilMapRefused(t *testing.T) {
	set, err := TouchTopics(nil, nil)
	requireTopicsError(t, err, "C-topics-shape", "", "NoTopics()")
	if set.Len() != 0 {
		t.Fatalf("nil map returned %+v", set.Topics())
	}
}

func TestTouchTopics_MatchErrorFailsClosed(t *testing.T) {
	// Bypass ParseTopics. Even a matching glob before the broken one must
	// leave no partial result from the first topic.
	tm := &TopicMap{Topics: []Topic{
		{Name: "good", Paths: []string{"src/**"}, Records: []string{"ADR-001"}},
		{Name: "broken", Paths: []string{"src/**", "[" + strings.Repeat("x", 5000)}},
	}}
	set, err := TouchTopics(tm, []string{"src/main.go"})
	requireTopicsError(t, err, "C-topics-glob", "/topics/1/paths", "broken")
	var te *TopicsError
	if !errors.As(err, &te) || len(te.Detail) > 160 || !strings.Contains(te.Detail, "[xxx") {
		t.Fatalf("expected bounded glob detail in TopicsError (decisionrecord/README.md), got %.200v", err)
	}
	if set.Len() != 0 {
		t.Fatalf("match error leaked %+v", set.Topics())
	}
}

func TestTouchedSet_TopicOfMostSpecific(t *testing.T) {
	tm := &TopicMap{Topics: []Topic{
		{Name: "all", Paths: []string{"**"}, Records: []string{"ADR-001", "ADR-003"}},
		{Name: "src", Paths: []string{"src/**"}, Records: []string{"ADR-001", "ADR-002"}},
		{Name: "docs", Paths: []string{"docs/**"}, Records: []string{"ADR-002"}},
		{Name: "manual", Paths: []string{"docs/*.md"}, Records: []string{"ADR-002"}},
	}}
	set, err := TouchTopics(tm, []string{"src/main.go", "docs/index.md"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, name string
		count    int
	}{
		{"ADR-001", "src", 1},  // narrower topic listed second
		{"ADR-002", "docs", 1}, // equal counts, smallest name in the middle
		{"ADR-003", "all", 2},  // no narrower topic lists this id
	} {
		if got, ok := set.TopicOf(tc.id); !ok || got.Name != tc.name || got.MatchedPaths != tc.count {
			t.Errorf("TopicOf(%s) = %+v, %t, want %s with %d paths", tc.id, got, ok, tc.name, tc.count)
		}
	}
}

func TestTouchedSet_TopicsIsACopy(t *testing.T) {
	tm := &TopicMap{Topics: []Topic{
		{Name: "api", Paths: []string{"api/**"}, Records: []string{"ADR-001"}},
	}}
	set, err := TouchTopics(tm, []string{"api/app.go"})
	if err != nil {
		t.Fatal(err)
	}
	topics := set.Topics()
	topic, ok := set.TopicOf("ADR-001")
	if !ok || len(topic.Records) != 1 || len(topics) != 1 || len(topics[0].Records) != 1 {
		t.Fatalf("missing topic or records: %+v, %+v", topics, topic)
	}
	tm.Topics[0].Records[0] = "ADR-002"
	topics[0].Name = "edited"
	topics[0].Records[0] = "ADR-003"
	topic.Records[0] = "ADR-004"
	want := []TouchedTopic{{Name: "api", MatchedPaths: 1, Records: []string{"ADR-001"}}}
	if got := set.Topics(); !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot changed: %+v, want %+v", got, want)
	}
}
