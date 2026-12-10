package main

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

/*
 * Trace-bundle redaction (E2.4 / closes the redacted-variant gap
 * #218 left). The runner ships every stage's bundle to S3 in two
 * variants:
 *
 *   - raw        — events as captured, gated by S3 Object Lock
 *                  for compliance. Verbatim with ONE exception
 *                  (E72.41 / #3793, ADR-086 decision 2): the values
 *                  bound into an acceptance agent are scrubbed by
 *                  value (scrubKnownEvents / scrubKnownString) from
 *                  the events and the manifest's agent_failure_reason
 *                  BEFORE either variant is packed, so they appear in
 *                  neither. Every other stage has no known set and
 *                  packs byte-identical raw events.
 *   - redacted   — same events with `redaction.RedactDefault`
 *                  applied to each payload (and to the manifest's
 *                  agent_failure_reason); the SPA's transcript
 *                  view reads this one.
 *
 * Redaction happens upstream of `bundle.PackBytes` so the redacted
 * variant is a clean re-pack of redacted source events. That keeps
 * the trailer's content_hash valid (it's computed by Pack from the
 * actual payload bytes), and avoids the post-hoc gunzip/rewrite
 * dance that operating on packed bytes would require.
 *
 * Per MVP_SPEC §4.4 the pattern set is intentionally conservative
 * (low false-positive risk on known credential formats) — the raw
 * bundle exists for the cases the redactor misses.
 */

// redactEvents applies RedactDefault to each event's payload and
// returns a new slice (in order) plus the aggregated hit counts
// across all events. The original slice is not mutated.
//
// Events whose payload is nil pass through untouched. Events whose
// payload is non-empty get the entire payload-bytes slice passed
// through Redact — secrets can appear in any field of the verbatim
// JSON we capture, so per-field redaction would miss anywhere we
// don't think to look.
//
// In addition, consecutive/grouped Antigravity `step_update`
// `agent_response` `text_delta` streams are reassembled per
// `(conversation_id, step_index)` and scanned across delta boundaries
// (#6133) so a secret split across incremental ~12-char chunks cannot
// pass through unredacted.
func redactEvents(events []agent.Event) ([]agent.Event, []redaction.Hit) {
	return redactEventStream(events, redaction.RedactDefault)
}

// redactString runs RedactDefault on a single string and returns the
// redacted form plus the aggregated hits. Used for the manifest's
// AgentFailureReason — process exit messages can carry tokens
// agents printed before crashing.
func redactString(s string) (string, []redaction.Hit) {
	if s == "" {
		return s, nil
	}
	red, hits := redaction.RedactDefault([]byte(s))
	return string(red), hits
}

// scrubKnownEvents replaces every acceptance-bound known value (in each
// encoded form redaction.KnownValues covers) in each event's payload and
// across incremental Antigravity `step_update` `agent_response` `text_delta`
// chunks (#6133), returning a FRESH slice plus the aggregated hits; the input
// slice and its payloads are never mutated. Events with a nil/empty payload
// pass through. A nil or empty kv returns the input slice itself and nil hits,
// so a stage with nothing bound packs byte-identical events.
func scrubKnownEvents(events []agent.Event, kv *redaction.KnownValues) ([]agent.Event, []redaction.Hit) {
	if kv.Len() == 0 || len(events) == 0 {
		return events, nil
	}
	return redactEventStream(events, kv.Redact)
}

type agyDeltaProbe struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string `json:"conversation_id"`
		StepIndex      *int   `json:"step_index"`
		State          string `json:"state"`
		StepType       string `json:"step_type"`
		TextDelta      string `json:"text_delta"`
	} `json:"step_update"`
}

type agyDeltaKey struct {
	conversationID string
	hasStepIndex   bool
	stepIndex      int
}

type agyDeltaPiece struct {
	eventIndex int
	text       string
}

type agyDeltaGroup struct {
	pieces []agyDeltaPiece
}

// redactEventStream runs redactFn over every event payload individually and
// then scans reassembled Antigravity `step_update` `agent_response`
// `text_delta` streams per `(conversation_id, step_index)` so secrets split
// across streaming chunks are redacted with zero surviving fragments (#6133).
// When no cross-delta hit occurs, the per-event outputs stay byte-identical.
func redactEventStream(events []agent.Event, redactFn func([]byte) ([]byte, []redaction.Hit)) ([]agent.Event, []redaction.Hit) {
	if len(events) == 0 {
		return events, nil
	}
	out := make([]agent.Event, len(events))
	totals := map[string]int{}
	for i, e := range events {
		out[i] = e
		if len(e.Payload) == 0 {
			continue
		}
		redacted, hits := redactFn([]byte(e.Payload))
		out[i].Payload = json.RawMessage(redacted)
		for _, h := range hits {
			totals[h.Pattern] += h.Count
		}
	}

	active := map[agyDeltaKey]*agyDeltaGroup{}
	var groups []*agyDeltaGroup
	for i, e := range out {
		if len(e.Payload) == 0 {
			continue
		}
		var probe agyDeltaProbe
		if err := json.Unmarshal(e.Payload, &probe); err != nil {
			continue
		}
		if probe.StepUpdate == nil || probe.StepUpdate.StepType != "agent_response" {
			continue
		}
		if probe.Event != "step_update" && e.Kind != "step_update" {
			continue
		}
		convID := probe.StepUpdate.ConversationID
		if convID == "" {
			convID = probe.ConversationID
		}
		key := agyDeltaKey{conversationID: convID}
		if probe.StepUpdate.StepIndex != nil {
			key.hasStepIndex = true
			key.stepIndex = *probe.StepUpdate.StepIndex
		}
		g, ok := active[key]
		if !ok {
			g = &agyDeltaGroup{}
			active[key] = g
			groups = append(groups, g)
		}
		if probe.StepUpdate.TextDelta != "" {
			g.pieces = append(g.pieces, agyDeltaPiece{
				eventIndex: i,
				text:       probe.StepUpdate.TextDelta,
			})
		}
		if strings.EqualFold(probe.StepUpdate.State, "DONE") {
			delete(active, key)
		}
	}

	for _, g := range groups {
		if len(g.pieces) < 2 {
			continue
		}
		var combined strings.Builder
		for _, p := range g.pieces {
			combined.WriteString(p.text)
		}
		redactedCombined, crossHits := redactFn([]byte(combined.String()))
		if len(crossHits) == 0 {
			continue
		}
		for _, h := range crossHits {
			totals[h.Pattern] += h.Count
		}
		// Place the complete redacted text on the first delta event and strip
		// text_delta from the remaining split events so zero secret fragments
		// survive anywhere in the bundle while preserving step metadata
		// (state, usage, duration_seconds) and coalesced transcript text.
		if updated, ok := rewriteAgyTextDelta(out[g.pieces[0].eventIndex].Payload, string(redactedCombined), true); ok {
			out[g.pieces[0].eventIndex].Payload = updated
		}
		for _, p := range g.pieces[1:] {
			if updated, ok := rewriteAgyTextDelta(out[p.eventIndex].Payload, "", false); ok {
				out[p.eventIndex].Payload = updated
			}
		}
	}

	return out, hitsFromMap(totals)
}

// rewriteAgyTextDelta updates or removes `step_update.text_delta` inside a
// JSON event payload while preserving every other field verbatim.
func rewriteAgyTextDelta(payload json.RawMessage, text string, keep bool) (json.RawMessage, bool) {
	var top map[string]any
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil, false
	}
	step, ok := top["step_update"].(map[string]any)
	if !ok {
		return nil, false
	}
	if keep {
		step["text_delta"] = text
	} else {
		delete(step, "text_delta")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(top); err != nil {
		return nil, false
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), true
}

// scrubKnownString is scrubKnownEvents for one string — the manifest's
// agent_failure_reason, which can carry a bound value an agent printed
// before failing. A nil or empty kv returns s unchanged (KnownValues.Redact
// is nil-safe and returns its input with nil hits).
func scrubKnownString(s string, kv *redaction.KnownValues) (string, []redaction.Hit) {
	scrubbed, hits := kv.Redact([]byte(s))
	return string(scrubbed), hits
}

// hitsFromMap normalizes a counts-by-pattern map into the sorted
// []Hit shape redaction.Redact returns. Sort order is alphabetical
// by pattern name so the resulting telemetry is stable across runs.
func hitsFromMap(m map[string]int) []redaction.Hit {
	if len(m) == 0 {
		return nil
	}
	out := make([]redaction.Hit, 0, len(m))
	for name, n := range m {
		out = append(out, redaction.Hit{Pattern: name, Count: n})
	}
	// Same ordering as redaction.Redact's own output so the two
	// telemetry paths produce comparable lines.
	sort.Slice(out, func(i, j int) bool { return out[i].Pattern < out[j].Pattern })
	return out
}

// mergeHits combines two []Hit slices by summing counts per pattern.
// Used to report a single per-stage redaction line covering both the
// events loop and the manifest-reason call.
func mergeHits(a, b []redaction.Hit) []redaction.Hit {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	totals := map[string]int{}
	for _, h := range a {
		totals[h.Pattern] += h.Count
	}
	for _, h := range b {
		totals[h.Pattern] += h.Count
	}
	return hitsFromMap(totals)
}
