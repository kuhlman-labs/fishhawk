package decisionrecord

import "sort"

// SelectWithTopics extends Select with the roots in a touched topic set
// (ADR-120 D2). Use NoTopics for absence, or TouchTopics on a map validated
// against idx. With no touched topics the embedded matches equal Select's.
func SelectWithTopics(idx *Index, touched TouchedSet, changePaths []string) ([]RankedMatch, error) {
	paths, err := Select(idx, changePaths)
	if err != nil {
		return nil, err
	}

	// Keep the entire path closure, but seed the union with only the direct
	// matches and their own counts. Topic roots contribute links, never paths.
	pathIDs := make(map[string]bool, len(paths))
	var roots []Match
	for _, m := range paths {
		pathIDs[m.Record.ID] = true
		if m.MatchedPaths > 0 {
			roots = append(roots, Match{Record: m.Record, MatchedPaths: m.MatchedPaths, RankPaths: m.MatchedPaths})
		}
	}

	// Walk each topic root independently in index order. A root participates
	// in its own walk and can also inherit a narrower topic from another root.
	best := make(map[string]TouchedTopic)
	for _, r := range idx.Records {
		if pathIDs[r.ID] {
			continue
		}
		topic, ok := touched.TopicOf(r.ID)
		if !ok {
			continue
		}
		root := Match{Record: r}
		roots = append(roots, root)
		reached, err := followLinks(idx, []Match{root})
		if err != nil {
			return nil, err
		}
		for _, m := range reached {
			id := m.Record.ID
			if pathIDs[id] {
				continue
			}
			if prev, found := best[id]; !found || topic.moreSpecificThan(prev) {
				best[id] = topic
			}
		}
	}

	// Via and AmendsVia include links from both kinds, even on path matches.
	matches, err := followLinks(idx, roots)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		ta, aTopic := best[a.Record.ID]
		tb, bTopic := best[b.Record.ID]
		if aTopic != bTopic {
			return !aTopic
		}
		if aTopic {
			// rankBefore prefers larger counts. Negate only on these copies
			// to prefer narrower topics while preserving its status and id rules.
			a.RankPaths, b.RankPaths = -ta.MatchedPaths, -tb.MatchedPaths
		}
		return rankBefore(a, b)
	})

	// A1 overrides kind order: a path-matched amendment follows even a
	// topic-matched record it amends. Assign ranks only after placement.
	matches = placeAmendmentsAfterAmended(matches)
	out := make([]RankedMatch, len(matches))
	for i, m := range matches {
		m.Rank = i + 1
		out[i] = RankedMatch{Match: m, Kind: MatchKindPath}
		if topic, ok := best[m.Record.ID]; ok {
			out[i].Kind = MatchKindTopic
			out[i].Topic = topic.Name
			out[i].TopicPaths = topic.MatchedPaths
		}
	}
	return out, nil
}
