package server

import (
	"slices"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
)

// containCaptainRequestAuditEntries rewrites every captain_request_* entry's
// payload into the CAPTAIN REQUEST envelope (ADR-159 D6, E119.4 / #5936) for
// the generic GET /v0/audit feed: the payload becomes
// captainrequest.ContainAuditPayload's {repository, kind, number, id,
// reference, captain_request}, so no raiser or answer text reaches a reader as
// a structured member. It applies to EVERY caller (run-bound, seat,
// operator-agent and human-bound bearers, Web UI sessions), category-named
// reads included. It is the feed's ONE captain-request control (#5934, K3):
// no withhold is stacked on it, so an agent reader sees enveloped entries,
// never nothing (TestCaptainRequestAuditFeed_AgentBearerNoRawText). The
// envelope covers injection, not confidentiality: a run-bound reader still
// sees its account's enveloped entries. That agent-feed posture is INTERIM
// under ADR-106 until an agent-reader readability dimension is recorded
// (K8, E89 #4537).
//
// It returns a NEW slice and contains BY COPY: a contained entry is a fresh
// *audit.Entry, and every other entry is the same pointer, untouched. The
// input may be a repository's shared backing array, so nothing is written
// through it. The chain itself is never rewritten; entry_hash keeps hashing the
// stored payload, so the generic feed is not a verification surface (the
// compliance export is, and keeps raw payload bytes: docs/crew.md).
func containCaptainRequestAuditEntries(entries []*audit.Entry) []*audit.Entry {
	out := make([]*audit.Entry, len(entries))
	for i, e := range entries {
		if e == nil || !slices.Contains(captainrequest.AllCategories, e.Category) {
			out[i] = e
			continue
		}
		c := *e
		c.Payload = captainrequest.ContainAuditPayload(e.Payload)
		out[i] = &c
	}
	return out
}
