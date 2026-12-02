package issuecomment

import (
	"encoding/json"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// Merge-base occupancy overdue page (ADR-152 D2, #4832). The stall watch
// (server/stall_watch_merge_base.go, --enable-stall-watch) appends
// merge_base_occupancy_overdue on the OCCUPYING run's chain when its merge
// dispatch has held the base past the ADR-112 approval wait. The single
// occupancy ender appends merge_base_occupancy_ended, in the delete's own
// transaction and only for a paged instant, so a later ended row naming the
// same occupied_since IS the occupancy being gone. The category literals are
// duplicated here because this package cannot import server.
const categoryMergeBaseOccupancyEnded = "merge_base_occupancy_ended"

// mergeBaseRemedyText is the closed remedy set the server writes, each with
// its server-owned sentence. A token outside it renders the generic line, so
// no payload string reaches the comment body.
var mergeBaseRemedyText = map[string]string{
	"await_crash_sweep":  " — the crash-left sweep marks a lost inline dispatch dispatch_failed; otherwise merge or close the pull request.",
	"reconcile_merge":    " — run `fishhawk_reconcile_merge` to settle the dispatch claim, or merge or close the pull request.",
	"rearm_and_reinvoke": " — the dispatch claim is dispatch_failed: re-arm it (mergequeue README § Merge-dispatch ledger) and re-invoke `fishhawk_merge_run`, or merge or close the pull request.",
	"merge_or_close":     " — no dispatch claim stands: merge or close the pull request.",
}

// mergeBaseOverduePageEvent builds the overdue page. It emits an event only
// when the payload decodes with a non-empty occupied_since, which becomes the
// event's episodeKey (the resolution key). The message is built ONLY from
// server-owned text chosen by the closed remedy token and the uncertain
// flag; repo, base_ref, pr_url, failure_class and every other payload key
// never reach the body.
func mergeBaseOverduePageEvent(e *audit.Entry) (pageEvent, bool) {
	if len(e.Payload) == 0 {
		return pageEvent{}, false
	}
	var p struct {
		OccupiedSince string `json:"occupied_since"`
		Remedy        string `json:"remedy"`
		Uncertain     bool   `json:"uncertain"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil || p.OccupiedSince == "" {
		return pageEvent{}, false
	}
	msg := "⏳ This run's merge dispatch has held its base branch past the merge-queue approval wait, so no other queue entry on that base can be admitted"
	if p.Uncertain {
		msg += " (the dispatch outcome is uncertain)"
	}
	if text, ok := mergeBaseRemedyText[p.Remedy]; ok {
		msg += text
	} else {
		msg += " — open the run for the remedy."
	}
	return pageEvent{
		sequence:   e.Sequence,
		kind:       pageKindMergeBaseOverdue,
		message:    msg,
		episodeKey: p.OccupiedSince,
	}, true
}

// mergeBaseOverduePageResolved reports whether the page's occupancy has
// ended: a LATER merge_base_occupancy_ended row names the same
// occupied_since. An ended row for another instant (an earlier or later
// occupancy of the same run) does not resolve it, and the run's own state
// (cancelled, succeeded) does not either: the occupancy outlives the run's
// state until an ending observes the pull request.
func mergeBaseOverduePageResolved(ev pageEvent, entries []*audit.Entry) bool {
	for _, e := range entries {
		if e == nil || e.Sequence <= ev.sequence || e.Category != categoryMergeBaseOccupancyEnded {
			continue
		}
		var p struct {
			OccupiedSince string `json:"occupied_since"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && p.OccupiedSince == ev.episodeKey {
			return true
		}
	}
	return false
}
