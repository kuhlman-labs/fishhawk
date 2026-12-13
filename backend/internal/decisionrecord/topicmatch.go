package decisionrecord

import (
	"fmt"
	"slices"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// MatchKind identifies the root of a match, including a followed successor
// or amendment. A record reachable both ways keeps the path kind.
type MatchKind int

// Match kinds in ADR-120 D2 ranking order.
const (
	MatchKindPath MatchKind = iota
	MatchKindTopic
)

func (k MatchKind) String() string {
	switch k {
	case MatchKindPath:
		return "path"
	case MatchKindTopic:
		return "topic"
	default:
		return "unknown"
	}
}

// RankedMatch keeps path counts in Match and topic specificity separate.
// Via and AmendsVia describe links across the full selection.
type RankedMatch struct {
	Match
	Kind       MatchKind
	Topic      string
	TopicPaths int
}

// TouchedTopic counts the distinct change paths matched by a topic's globs.
type TouchedTopic struct {
	Name         string
	MatchedPaths int
	Records      []string
}

// TouchedSet holds a snapshot of the touched topics in map order.
type TouchedSet struct {
	topics []TouchedTopic
}

// NoTopics returns the empty set for an absent topic map.
func NoTopics() TouchedSet { return TouchedSet{} }

// TouchTopics matches a parsed map against the change. Standing alone never
// contributes a record. A predicate error invalidates the entire set.
func TouchTopics(tm *TopicMap, changePaths []string) (TouchedSet, error) {
	if tm == nil {
		return TouchedSet{}, topicShape("", "nil topic map, use NoTopics() for an absent map")
	}
	distinct := dedupe(changePaths)
	var set TouchedSet
	for i, topic := range tm.Topics {
		pred := spec.Predicate{Paths: topic.Paths}
		count := 0
		for _, path := range distinct {
			ok, err := pred.Match(spec.Change{Paths: []string{path}})
			if err != nil {
				return TouchedSet{}, &TopicsError{
					Class: "C-topics-glob", Pointer: fmt.Sprintf("/topics/%d/paths", i),
					Detail: fmt.Sprintf("topic %.64q: %.64s", topic.Name, err),
				}
			}
			if ok {
				count++
			}
		}
		if count > 0 {
			set.topics = append(set.topics, TouchedTopic{
				Name: topic.Name, MatchedPaths: count, Records: slices.Clone(topic.Records),
			})
		}
	}
	return set, nil
}

// Len returns the number of touched topics.
func (s TouchedSet) Len() int { return len(s.topics) }

// Topics returns a copy in map order, including a copy of each record list.
func (s TouchedSet) Topics() []TouchedTopic {
	out := slices.Clone(s.topics)
	for i := range out {
		out[i].Records = slices.Clone(out[i].Records)
	}
	return out
}

// TopicOf returns the most specific touched topic listing id, if any.
// Fewer matched paths win, then the lexically smaller name.
func (s TouchedSet) TopicOf(id string) (TouchedTopic, bool) {
	var best TouchedTopic
	found := false
	for _, topic := range s.topics {
		if !slices.Contains(topic.Records, id) {
			continue
		}
		if !found || topic.moreSpecificThan(best) {
			best, found = topic, true
		}
	}
	best.Records = slices.Clone(best.Records)
	return best, found
}

func (t TouchedTopic) moreSpecificThan(other TouchedTopic) bool {
	return t.MatchedPaths < other.MatchedPaths ||
		(t.MatchedPaths == other.MatchedPaths && t.Name < other.Name)
}
