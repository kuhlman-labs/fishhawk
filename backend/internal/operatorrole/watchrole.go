package operatorrole

import (
	"bytes"
	"encoding/json"
	"fmt"

	"go.yaml.in/yaml/v3"
)

// The officer-of-the-watch role spec (ADR-151, E116.10 / #5719): the product
// playbook for a watch seat, shipped as defaults/watch-role-default.yaml and
// validated against schemas/watch-role.schema.json. Both are embedded copies
// of the canonical files under docs/spec/, mirrored by scripts/sync-schemas.
// The spec is behavior, not authority: a watch token's authority is the grant
// fixed at attach and enforced by the server's route and /mcp tool
// allow-lists (backend/internal/watchseat). v0 has no repository overlay.
const (
	watchRoleSchemaPath  = "schemas/watch-role.schema.json"
	defaultWatchRolePath = "defaults/watch-role-default.yaml"
)

// Compiled and parsed once at package init, beside the operator role spec: a
// malformed embedded artifact crashes the process at start, not on first use.
var (
	watchRoleSchema  = mustCompileSchema(watchRoleSchemaPath)
	defaultWatchRole = mustParseWatchDefault()
)

// WatchRoleSpec is the typed form of a watch role spec document.
type WatchRoleSpec struct {
	Role        string                      `json:"role" yaml:"role"`
	SpecVersion string                      `json:"spec_version" yaml:"spec_version"`
	Mission     string                      `json:"mission" yaml:"mission"`
	Playbook    WatchPlaybook               `json:"playbook" yaml:"playbook"`
	GrantUse    map[string]WatchGrantRecipe `json:"grant_use" yaml:"grant_use"`
	Escalation  WatchEscalation             `json:"escalation" yaml:"escalation"`
	StaysHuman  []string                    `json:"stays_human" yaml:"stays_human"`
	Forbidden   []string                    `json:"forbidden" yaml:"forbidden"`
}

// WatchPlaybook holds the watch's duties as ordered procedure steps. The
// seven fields are the closed v0 set.
type WatchPlaybook struct {
	Observe      []string `json:"observe" yaml:"observe"`
	Clearance    []string `json:"clearance" yaml:"clearance"`
	Sequencing   []string `json:"sequencing" yaml:"sequencing"`
	Restarts     []string `json:"restarts" yaml:"restarts"`
	VerifyClaims []string `json:"verify_claims" yaml:"verify_claims"`
	Objections   []string `json:"objections" yaml:"objections"`
	Turnover     []string `json:"turnover" yaml:"turnover"`
}

// WatchGrantRecipe says when the watch uses one ADR-151 D2 grant, and the
// fallback when the grant is not held or its verb is refused. The schema
// closes GrantUse's key set to exactly the five grant names.
type WatchGrantRecipe struct {
	When     string `json:"when" yaml:"when"`
	Fallback string `json:"fallback" yaml:"fallback"`
}

// WatchEscalation describes how the watch pages the captain (ADR-151 D10).
type WatchEscalation struct {
	PageFormat string `json:"page_format" yaml:"page_format"`
	Batching   string `json:"batching" yaml:"batching"`
}

// DefaultWatchRole returns the shipped default watch role spec, parsed from
// the embedded copy and validated against the embedded watch role schema at
// package init. Callers must treat the returned value as read-only: the
// slices and map are shared.
func DefaultWatchRole() WatchRoleSpec { return defaultWatchRole }

// parseWatchRole decodes a watch role spec document, validates it against the
// embedded watch role schema, and decodes it strictly into the typed struct.
func parseWatchRole(data []byte) (WatchRoleSpec, error) {
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return WatchRoleSpec{}, fmt.Errorf("parse yaml: %w", err)
	}
	if err := watchRoleSchema.Validate(raw); err != nil {
		return WatchRoleSpec{}, fmt.Errorf("does not satisfy %s: %w", watchRoleSchemaPath, err)
	}
	return decodeWatchRole(raw)
}

// decodeWatchRole round-trips a decoded document through JSON into the typed
// struct, refusing any field the struct does not declare: a schema key the Go
// mirror lacks fails here rather than being silently dropped.
func decodeWatchRole(raw any) (WatchRoleSpec, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return WatchRoleSpec{}, fmt.Errorf("re-marshal: %w", err)
	}
	var spec WatchRoleSpec
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return WatchRoleSpec{}, fmt.Errorf("decode: %w", err)
	}
	return spec, nil
}

// mustParseWatchDefault is the package-init wrapper over parseWatchRole for
// the embedded default. Any failure is a build artifact bug, so it panics.
func mustParseWatchDefault() WatchRoleSpec {
	data, err := embedded.ReadFile(defaultWatchRolePath)
	if err == nil {
		var spec WatchRoleSpec
		if spec, err = parseWatchRole(data); err == nil {
			return spec
		}
	}
	panic(fmt.Sprintf("operatorrole: embedded watch role default %s: %v", defaultWatchRolePath, err))
}
