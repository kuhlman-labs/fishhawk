package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

func TestRedactEvents_ReplacesPayloadSecrets(t *testing.T) {
	secret := "ghp_" + strings.Repeat("z", 36)
	events := []agent.Event{
		{Kind: "system.init", Payload: json.RawMessage(`{}`)},
		{Kind: "raw", Payload: json.RawMessage(`{"text":"saw ` + secret + ` here"}`)},
	}
	got, hits := redactEvents(events)

	if len(got) != len(events) {
		t.Fatalf("len = %d, want %d", len(got), len(events))
	}
	if string(got[0].Payload) != string(events[0].Payload) {
		t.Errorf("system.init payload changed unnecessarily")
	}
	if strings.Contains(string(got[1].Payload), secret) {
		t.Errorf("secret survived in event payload: %s", got[1].Payload)
	}
	if !strings.Contains(string(got[1].Payload), "[REDACTED:github-pat-classic]") {
		t.Errorf("redaction marker missing in event payload: %s", got[1].Payload)
	}
	if findHitCount(hits, "github-pat-classic") != 1 {
		t.Errorf("expected 1 github-pat-classic hit, got %+v", hits)
	}
}

func TestRedactEvents_DoesNotMutateInput(t *testing.T) {
	secret := "sk-" + strings.Repeat("a", 48)
	original := json.RawMessage(`{"k":"` + secret + `"}`)
	events := []agent.Event{{Kind: "raw", Payload: original}}

	_, _ = redactEvents(events)
	if !strings.Contains(string(events[0].Payload), secret) {
		t.Errorf("input slice mutated; redactEvents must return a fresh slice")
	}
}

func TestRedactEvents_PassesThroughEmptyPayloads(t *testing.T) {
	events := []agent.Event{{Kind: "system.init"}}
	got, hits := redactEvents(events)
	if len(got) != 1 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0].Payload != nil {
		t.Errorf("nil payload should pass through")
	}
	if hits != nil {
		t.Errorf("expected nil hits when nothing matched, got %+v", hits)
	}
}

func TestRedactEvents_AggregatesAcrossPayloads(t *testing.T) {
	a := "ghp_" + strings.Repeat("a", 36)
	b := "ghp_" + strings.Repeat("b", 36)
	events := []agent.Event{
		{Kind: "raw", Payload: json.RawMessage(`{"x":"` + a + `"}`)},
		{Kind: "raw", Payload: json.RawMessage(`{"x":"` + b + `"}`)},
	}
	_, hits := redactEvents(events)
	if findHitCount(hits, "github-pat-classic") != 2 {
		t.Errorf("hits aggregation wrong: %+v", hits)
	}
}

func TestRedactString_RedactsManifestReason(t *testing.T) {
	secret := "sk-ant-api03-" + strings.Repeat("x", 60)
	got, hits := redactString("crashed with " + secret + " in argv")
	if strings.Contains(got, secret) {
		t.Errorf("secret survived in reason: %q", got)
	}
	if findHitCount(hits, "anthropic-api-key") != 1 {
		t.Errorf("hits = %+v", hits)
	}
}

func TestRedactString_EmptyPassesThrough(t *testing.T) {
	got, hits := redactString("")
	if got != "" || hits != nil {
		t.Errorf("empty input: got=%q hits=%+v", got, hits)
	}
}

func TestMergeHits_SumsByPattern(t *testing.T) {
	a := []redaction.Hit{{Pattern: "p1", Count: 2}, {Pattern: "p2", Count: 1}}
	b := []redaction.Hit{{Pattern: "p1", Count: 1}, {Pattern: "p3", Count: 5}}
	out := mergeHits(a, b)
	if findHitCount(out, "p1") != 3 ||
		findHitCount(out, "p2") != 1 ||
		findHitCount(out, "p3") != 5 {
		t.Errorf("merge wrong: %+v", out)
	}
	// Sort order: alphabetical.
	if out[0].Pattern != "p1" || out[1].Pattern != "p2" || out[2].Pattern != "p3" {
		t.Errorf("expected alpha sort, got %+v", out)
	}
}

func TestMergeHits_HandlesEmptySides(t *testing.T) {
	a := []redaction.Hit{{Pattern: "x", Count: 1}}
	if got := mergeHits(nil, a); len(got) != 1 || got[0].Count != 1 {
		t.Errorf("nil-left merge dropped data: %+v", got)
	}
	if got := mergeHits(a, nil); len(got) != 1 || got[0].Count != 1 {
		t.Errorf("nil-right merge dropped data: %+v", got)
	}
	if got := mergeHits(nil, nil); got != nil {
		t.Errorf("nil-both merge should be nil, got %+v", got)
	}
}

func findHitCount(hits []redaction.Hit, name string) int {
	for _, h := range hits {
		if h.Pattern == name {
			return h.Count
		}
	}
	return 0
}

// knownTestValue is a runtime-built bound value shaped to match NO
// DefaultPatterns regex, so only the known-value pass can remove it.
func knownTestValue() string {
	return "acc/Zq+" + strings.Repeat("x9", 6) + ":k"
}

func knownTestSet(t *testing.T, v string) *redaction.KnownValues {
	t.Helper()
	kv, below := redaction.NewKnownValues(redaction.KnownValue{Name: "ACC_TOKEN", Value: v})
	if len(below) != 0 || kv.Len() != 1 {
		t.Fatalf("fixture value must clear the floor: below=%v len=%d", below, kv.Len())
	}
	return kv
}

func TestScrubKnownEvents_NilSetReturnsInput(t *testing.T) {
	v := knownTestValue()
	events := []agent.Event{{Kind: "raw", Payload: json.RawMessage(`{"text":"` + v + `"}`)}}
	got, hits := scrubKnownEvents(events, nil)
	if &got[0] != &events[0] {
		t.Error("a nil known set must return the input slice itself")
	}
	if hits != nil {
		t.Errorf("hits = %+v, want nil", hits)
	}
	empty, _ := redaction.NewKnownValues()
	got, hits = scrubKnownEvents(events, empty)
	if &got[0] != &events[0] || hits != nil {
		t.Errorf("an empty known set must return the input slice and nil hits: %+v", hits)
	}
}

func TestScrubKnownEvents_ReplacesValueWithoutMutatingInput(t *testing.T) {
	v := knownTestValue()
	kv := knownTestSet(t, v)
	original := `{"text":"saw ` + v + ` twice ` + v + `"}`
	events := []agent.Event{
		{Kind: "system.init"},
		{Kind: "raw", Payload: json.RawMessage(original)},
	}
	got, hits := scrubKnownEvents(events, kv)
	if len(got) != 2 || &got[0] == &events[0] {
		t.Fatal("scrubKnownEvents must return a fresh slice of the same length")
	}
	if got[0].Payload != nil {
		t.Errorf("a nil payload must pass through: %s", got[0].Payload)
	}
	if strings.Contains(string(got[1].Payload), v) {
		t.Errorf("known value survived: %s", got[1].Payload)
	}
	if !strings.Contains(string(got[1].Payload), "[REDACTED:credential:ACC_TOKEN]") {
		t.Errorf("marker missing: %s", got[1].Payload)
	}
	if string(events[1].Payload) != original {
		t.Errorf("input payload mutated: %s", events[1].Payload)
	}
	if findHitCount(hits, "credential:ACC_TOKEN") != 2 {
		t.Errorf("hits = %+v, want 2 credential:ACC_TOKEN", hits)
	}
	for _, h := range hits {
		if strings.Contains(h.Pattern, v) {
			t.Errorf("hit carries the value: %+v", h)
		}
	}
}

func TestScrubKnownString(t *testing.T) {
	v := knownTestValue()
	kv := knownTestSet(t, v)
	if got, hits := scrubKnownString("agent printed "+v, nil); got != "agent printed "+v || hits != nil {
		t.Errorf("nil set must be identity: %q %+v", got, hits)
	}
	if got, hits := scrubKnownString("", kv); got != "" || hits != nil {
		t.Errorf("empty string must pass through: %q %+v", got, hits)
	}
	got, hits := scrubKnownString("agent printed "+v, kv)
	if got != "agent printed [REDACTED:credential:ACC_TOKEN]" {
		t.Errorf("scrubbed = %q", got)
	}
	if findHitCount(hits, "credential:ACC_TOKEN") != 1 {
		t.Errorf("hits = %+v", hits)
	}
}

func agyAgentResponseDeltaEvent(convID string, stepIdx int, state, delta string) agent.Event {
	step := map[string]any{
		"step_index": stepIdx,
		"state":      state,
		"step_type":  "agent_response",
	}
	if delta != "" {
		step["text_delta"] = delta
	}
	raw, err := json.Marshal(map[string]any{
		"event":           "step_update",
		"conversation_id": convID,
		"step_update":     step,
	})
	if err != nil {
		panic(err)
	}
	return agent.Event{Kind: "step_update", Payload: raw}
}

func TestRedactEvents_RedactsSplitAntigravityGoogleAPIKey(t *testing.T) {
	// Construct the synthetic key at runtime so no literal secret token lives
	// in source (diffsecrets / push protection).
	p1 := "AI" + "zaSyD123"
	p2 := "4567890abcdefghij"
	p3 := "klmnopqrstuvwxyz12"
	full := p1 + p2 + p3
	if len(full) != 45 {
		t.Fatalf("fixture sanity: len(full) = %d", len(full))
	}

	donePayload := json.RawMessage(`{"event":"step_update","conversation_id":"c1","step_update":{"step_index":5,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":120,"output_tokens":30}}}`)
	events := []agent.Event{
		agyAgentResponseDeltaEvent("c1", 5, "ACTIVE", "ran `echo "+p1),
		agyAgentResponseDeltaEvent("c1", 5, "ACTIVE", p2),
		agyAgentResponseDeltaEvent("c1", 5, "ACTIVE", p3+"` cleanly"),
		{Kind: "step_update", Payload: donePayload},
	}
	origFirst := string(events[0].Payload)

	got, hits := redactEvents(events)
	if len(got) != len(events) {
		t.Fatalf("len = %d, want %d", len(got), len(events))
	}
	if string(events[0].Payload) != origFirst {
		t.Errorf("input slice mutated")
	}
	if findHitCount(hits, "google-api-key") != 1 {
		t.Errorf("hits = %+v, want 1 google-api-key", hits)
	}
	for i, ev := range got {
		s := string(ev.Payload)
		for _, frag := range []string{full, p1, p2, p3} {
			if strings.Contains(s, frag) {
				t.Errorf("event[%d] leaked fragment %q: %s", i, frag, s)
			}
		}
	}
	if !strings.Contains(string(got[0].Payload), "ran `echo [REDACTED:google-api-key]") {
		t.Errorf("event[0] missing coalesced redacted text: %s", got[0].Payload)
	}
	if !strings.Contains(string(got[3].Payload), `"input_tokens":120`) {
		t.Errorf("DONE event usage metadata lost: %s", got[3].Payload)
	}
}

func TestRedactEvents_RedactsSplitAntigravityOpenAIKeyWithInterleavedStderr(t *testing.T) {
	head := "sk" + "-" + strings.Repeat("a", 16)
	tail := strings.Repeat("b", 32)
	events := []agent.Event{
		agyAgentResponseDeltaEvent("c2", 0, "ACTIVE", "key="+head),
		{Kind: "stderr", Payload: json.RawMessage(`{"text":"diagnostic note"}`)},
		agyAgentResponseDeltaEvent("c2", 0, "DONE", tail+" ok"),
	}

	got, hits := redactEvents(events)
	if findHitCount(hits, "openai-api-key") != 1 {
		t.Errorf("hits = %+v, want 1 openai-api-key", hits)
	}
	for i, ev := range got {
		s := string(ev.Payload)
		for _, frag := range []string{head, tail} {
			if strings.Contains(s, frag) {
				t.Errorf("event[%d] leaked fragment %q: %s", i, frag, s)
			}
		}
	}
	if string(got[1].Payload) != `{"text":"diagnostic note"}` {
		t.Errorf("interleaved stderr altered: %s", got[1].Payload)
	}
	if !strings.Contains(string(got[0].Payload), "key=[REDACTED:openai-api-key] ok") {
		t.Errorf("event[0] missing redacted key text: %s", got[0].Payload)
	}
}

func TestRedactEvents_LeavesCleanAntigravityDeltasByteIdentical(t *testing.T) {
	events := []agent.Event{
		agyAgentResponseDeltaEvent("c3", 1, "ACTIVE", "Hello "),
		agyAgentResponseDeltaEvent("c3", 1, "ACTIVE", "world!"),
		agyAgentResponseDeltaEvent("c3", 1, "DONE", ""),
	}
	got, hits := redactEvents(events)
	if hits != nil {
		t.Errorf("hits = %+v, want nil", hits)
	}
	for i := range events {
		if string(got[i].Payload) != string(events[i].Payload) {
			t.Errorf("clean event[%d] payload changed:\n got: %s\nwant: %s", i, got[i].Payload, events[i].Payload)
		}
	}
}

func TestScrubKnownEvents_RedactsSplitAntigravityKnownValue(t *testing.T) {
	v := knownTestValue()
	kv := knownTestSet(t, v)
	mid := len(v) / 2
	part1, part2 := v[:mid], v[mid:]

	events := []agent.Event{
		agyAgentResponseDeltaEvent("c4", 2, "ACTIVE", "bound="+part1),
		agyAgentResponseDeltaEvent("c4", 2, "ACTIVE", part2+" end"),
	}
	orig0 := string(events[0].Payload)

	got, hits := scrubKnownEvents(events, kv)
	if string(events[0].Payload) != orig0 {
		t.Errorf("input slice mutated")
	}
	if findHitCount(hits, "credential:ACC_TOKEN") != 1 {
		t.Errorf("hits = %+v, want 1 credential:ACC_TOKEN", hits)
	}
	for i, ev := range got {
		s := string(ev.Payload)
		for _, frag := range []string{v, part1, part2} {
			if strings.Contains(s, frag) {
				t.Errorf("event[%d] leaked bound fragment %q: %s", i, frag, s)
			}
		}
	}
	if !strings.Contains(string(got[0].Payload), "bound=[REDACTED:credential:ACC_TOKEN] end") {
		t.Errorf("event[0] missing scrubbed text: %s", got[0].Payload)
	}
}
