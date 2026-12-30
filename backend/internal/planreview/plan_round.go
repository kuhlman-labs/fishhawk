package planreview

import "encoding/json"

// planArtifactIDKey is the payload key that names the plan a plan-review row is
// about. Rows written before the key existed have none.
const planArtifactIDKey = "plan_artifact_id"

// WithPlanArtifactID returns the review payload with the reviewed plan's
// artifact id added. An empty id or a payload that is no JSON object comes back
// unchanged.
func WithPlanArtifactID(payload json.RawMessage, id string) json.RawMessage {
	var m map[string]json.RawMessage
	if id == "" || json.Unmarshal(payload, &m) != nil || m == nil {
		return payload
	}
	m[planArtifactIDKey], _ = json.Marshal(id)
	out, err := json.Marshal(m)
	if err != nil {
		return payload
	}
	return out
}

// PlanArtifactID returns the artifact id of the plan a plan-review row is about,
// or "" for a row that names none.
func PlanArtifactID(payload json.RawMessage) string {
	var p struct {
		ID string `json:"plan_artifact_id"`
	}
	_ = json.Unmarshal(payload, &p)
	return p.ID
}
