package planreview

import (
	"encoding/json"
	"testing"
)

func TestPlanArtifactID_RoundTrip(t *testing.T) {
	got := WithPlanArtifactID(json.RawMessage(`{"verdict":"approve"}`), "p1")
	if PlanArtifactID(got) != "p1" || !json.Valid(got) {
		t.Errorf("payload = %s, want it to name p1", got)
	}
	for _, in := range []string{`{"a":1}`, `not json`, `null`} {
		id := "p1"
		if in == `{"a":1}` {
			id = ""
		}
		if out := WithPlanArtifactID(json.RawMessage(in), id); string(out) != in {
			t.Errorf("WithPlanArtifactID(%s, %q) = %s, want it unchanged", in, id, out)
		}
	}
	if id := PlanArtifactID(json.RawMessage(`{"verdict":"approve"}`)); id != "" {
		t.Errorf("a row without the key names %q", id)
	}
}
