// Package operatorrole parses and validates the operator role spec
// surface (ADR-040 D1). The base role spec is a product artifact: the
// shipped default (defaults/operator-role-default.yaml) and both
// schemas (schemas/) are embedded copies of the canonical files under
// docs/spec/, mirrored by scripts/sync-schemas and kept in lockstep by
// the schema-sync gate.
//
// Three surfaces:
//
//   - The full role spec (operator-role.schema.json) describes the
//     product-shipped role: mission, gate procedures, escalation,
//     conventions, forbidden actions, and the orchestration remit
//     (ADR-097 D1: the driver delegates evidence work to specialist jobs
//     instead of doing it inline). Default() returns the embedded
//     default, validated against the full schema at package init so the
//     shipped artifact can never drift from its own schema.
//   - The overlay (operator-role-overlay.schema.json) is the contract
//     for a repo's .fishhawk/operator.yaml: knob presets, local
//     conventions, and the work-management pointer ONLY. Procedure
//     fields (including the orchestration remit) are structurally
//     excluded — ValidateOverlay surfaces a violation as a
//     *ThinnessError naming the offending field.
//   - The watch role spec (watch-role.schema.json, watchrole.go) is the
//     officer of the watch's product playbook (ADR-151, #5719): behavior
//     only, since a watch seat's authority is its grant, enforced by the
//     server's allow-lists. DefaultWatchRole() returns the embedded
//     default, validated against its schema at package init. It has no
//     overlay.
package operatorrole

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

//go:embed schemas defaults
var embedded embed.FS

const (
	roleSchemaPath    = "schemas/operator-role.schema.json"
	overlaySchemaPath = "schemas/operator-role-overlay.schema.json"
	defaultSpecPath   = "defaults/operator-role-default.yaml"
)

// Compiled once at package init; if an embedded artifact is malformed
// we want to crash loudly at process start, not on the first call.
var (
	roleSchema         = mustCompileSchema(roleSchemaPath)
	overlaySchema      = mustCompileSchema(overlaySchemaPath)
	embeddedSchemaHash = computeSchemaHash()
	defaultSpec        = mustParseDefault()
)

// RoleSpec is the typed form of an operator role spec document.
type RoleSpec struct {
	Role           string            `json:"role" yaml:"role"`
	SpecVersion    string            `json:"spec_version" yaml:"spec_version"`
	Mission        string            `json:"mission" yaml:"mission"`
	GateProcedures GateProcedures    `json:"gate_procedures" yaml:"gate_procedures"`
	Escalation     Escalation        `json:"escalation" yaml:"escalation"`
	Conventions    map[string]string `json:"conventions,omitempty" yaml:"conventions,omitempty"`
	Forbidden      []string          `json:"forbidden" yaml:"forbidden"`
	// Orchestration is the orchestration remit (ADR-097 D1, #4301). It is
	// optional within operator-role-v0 (additive), so a spec without it
	// still validates; the shipped default always carries it.
	Orchestration *Orchestration `json:"orchestration,omitempty" yaml:"orchestration,omitempty"`
}

// Orchestration is the operator role's orchestration remit (ADR-097 D1):
// the driver reads gates, decides and dispositions, dispatches, merges and
// pages, and delegates evidence work to specialist jobs instead of doing it
// inline. It is procedure, so an overlay can neither add to nor remove it
// (thinness rule), and it is a remit, not a capability fence: the operator
// keeps its read scopes, so inline evidence work is a playbook deviation,
// never a permission error.
type Orchestration struct {
	// Remit lists the procedure steps: what the driver does, what it does
	// NOT do inline, and that the remit is playbook rather than a fence.
	Remit []string `json:"remit" yaml:"remit"`
	// Delegation is one recipe per specialist-job kind, keyed by the kind
	// name. The full role schema closes the key set to the six kinds.
	Delegation map[string]DelegationRecipe `json:"delegation" yaml:"delegation"`
	// ReadingResults covers the wait, the verdict, provenance and how to
	// cite a result.
	ReadingResults []string `json:"reading_results" yaml:"reading_results"`
}

// DelegationRecipe tells the driver when to request one specialist-job kind
// and how to read its result (ADR-097 D1).
type DelegationRecipe struct {
	When string `json:"when" yaml:"when"`
	Read string `json:"read" yaml:"read"`
}

// GateProcedures holds the playbook: ordered procedure steps per gate
// of the run lifecycle. The five fields are the closed v0 set.
type GateProcedures struct {
	PreFlight           []string `json:"pre_flight" yaml:"pre_flight"`
	PlanGate            []string `json:"plan_gate" yaml:"plan_gate"`
	ImplementReviewGate []string `json:"implement_review_gate" yaml:"implement_review_gate"`
	MergeRitual         []string `json:"merge_ritual" yaml:"merge_ritual"`
	Recovery            []string `json:"recovery" yaml:"recovery"`
}

// Escalation describes when and how the role pages the human.
type Escalation struct {
	AlwaysPage StringList `json:"always_page" yaml:"always_page"`
	PageFormat string     `json:"page_format" yaml:"page_format"`
}

// StringList accepts either a single string or a list of strings, per
// the schema's string_or_list shape (always_page is a passthrough
// reference or an explicit condition list).
type StringList []string

// UnmarshalJSON decodes a string or a list of strings into a StringList.
func (s *StringList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = StringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*s = StringList(many)
	return nil
}

// Default returns the shipped default operator role spec, parsed from
// the embedded copy and validated against the embedded full schema at
// package init. Callers must treat the returned value as read-only:
// the slices and map are shared.
func Default() RoleSpec { return defaultSpec }

// TokenSubjectPrefix is the subject convention for API tokens issued to
// an operator-agent role instance (ADR-040 D4, #1027). The suffix names
// the role-spec version the instance runs under, so audit attribution
// can tie a delegated action back to a concrete role contract:
// "operator-agent/operator-role-v0".
const TokenSubjectPrefix = "operator-agent/"

// recognizedTokenVersions is the closed set of role-spec versions a
// token subject may name — the same single-value set the schema's
// spec_version enum pins. Grows when a new spec version ships.
var recognizedTokenVersions = map[string]bool{
	"operator-role-v0": true,
}

// IsTokenSubject reports whether subject follows the operator-agent
// token convention. It matches on the prefix only — validation of the
// version suffix is issuance-time work (ValidateTokenSubject); read
// paths classify any prefixed subject as the role instance acting.
func IsTokenSubject(subject string) bool {
	return strings.HasPrefix(subject, TokenSubjectPrefix)
}

// ValidateTokenSubject enforces the operator-agent subject convention
// at token issuance. Subjects carrying the prefix (or the bare string
// "operator-agent") must name a recognized role-spec version as the
// suffix; any other subject passes untouched — the convention is
// opt-in and existing subject shapes are unaffected.
func ValidateTokenSubject(subject string) error {
	if subject != "operator-agent" && !IsTokenSubject(subject) {
		return nil
	}
	version := strings.TrimPrefix(subject, TokenSubjectPrefix)
	if subject == "operator-agent" || version == "" {
		return fmt.Errorf(
			"operator-agent subject must be %q followed by a role-spec version (e.g. %q); recognized versions: %s",
			TokenSubjectPrefix, TokenSubjectPrefix+"operator-role-v0", recognizedVersionList())
	}
	if !recognizedTokenVersions[version] {
		return fmt.Errorf(
			"operator-agent subject names unrecognized role-spec version %q; recognized versions: %s",
			version, recognizedVersionList())
	}
	return nil
}

func recognizedVersionList() string {
	versions := make([]string, 0, len(recognizedTokenVersions))
	for v := range recognizedTokenVersions {
		versions = append(versions, v)
	}
	sort.Strings(versions)
	return strings.Join(versions, ", ")
}

// CampaignActorSubject is the stable audit subject the campaign
// auto-driver (E25.6 / ADR-047) acts under when it takes a delegated
// gate action in-process. It carries the operator-agent token prefix,
// so IsTokenSubject (and the server's actorKindForSubject built on it)
// classify it as the role instance acting — audit.ActorAgent — tying
// every auto-action back to the operator_agent contract.
//
// The suffix names the campaign driver, not a role-spec version: the
// in-process actor is the product acting on the contract, not a
// token-issued role instance, so this subject is NEVER presented as a
// real token subject (ValidateTokenSubject still gates token issuance to
// a recognized role-spec version). It is audit attribution only.
const CampaignActorSubject = TokenSubjectPrefix + "campaign"

// DelegatedApprovalActorSubject is the DISTINCT agent-kind subject a
// fishhawk_drive_run / auto-drive DELEGATED approval is recorded under, rather
// than the calling operator's own subject (#2381). It carries the operator-agent
// token prefix, so IsTokenSubject (and the server's actorKindForSubject built on
// it) classify it audit.ActorAgent — a delegated approval is #1709's
// recorded-but-never-counted vote — while keeping the operator's own subject free
// to cast a real, counting human approval afterward. Without the distinct
// identity, a delegated vote would occupy the only eligible approver's slot and
// the operator's later real approve would collide with it as a #986 duplicate,
// wedging a human-quorum gate that has no un-approve verb.
//
// Like CampaignActorSubject it is approval/audit ATTRIBUTION ONLY, never an
// issuable token subject: the suffix "delegated" names the recording identity,
// not a role-spec version, so ValidateTokenSubject still refuses it at token
// issuance ("delegated" is not in recognizedTokenVersions). The remap itself
// lives in the server (effectiveApprovalSubject); this package owns only the
// stable subject constant, beside CampaignActorSubject.
const DelegatedApprovalActorSubject = TokenSubjectPrefix + "delegated"

// DecisionStateHumanQuorumRequired and DecisionStateDelegatedApprovalNoProgress
// are the two auto-drive decision-required states the delegated-approval path
// (#2381) hands back to the operator. They are the ENTIRE operator handoff of
// that path, so they are defined ONCE here — the leaf package that already owns
// the delegated-approval identity above, that the server emitter
// (backend/internal/server/autodrive.go) already imports, and that the local
// driver's decode/compare (backend/cmd/fishhawk-mcp/drive_run.go) can import
// cheaply. Both sides reference these symbols, so a spelling divergence across
// the HTTP decode boundary — the failure mode where the server emits one string
// and the driver decodes another, silently NOT stopping and re-firing the
// livelock this issue closes — becomes a COMPILE error rather than a test's
// responsibility (binding condition 1, the same eliminate-the-seam move as
// requiring the escalation resolver at construction on #2227).
//
//   - human_quorum_required: the may_approve arm declined because a delegated
//     approve could never advance THIS gate (a human-quorum block, or a firing /
//     unevaluable escalation, or an unreadable block).
//   - delegated_approval_no_progress: a delegated approve came back a duplicate,
//     so the act made no progress; reported instead of a no-op acted:true.
//   - server_check_awaiting_human: the route_fixup arm found the settled
//     implement-review round's open concerns are ALL server-check rows
//     (provenance server_check), which delegation never routes (ADR-084 rule 5 /
//     ADR-143); a human waives, defers or deliberately routes them (#5477).
//   - fixup_no_changes_unaddressed: the #5390 route_fixup state, meaning the
//     last fix-up pass routed exactly the routable open set and produced no
//     commit, so the delegated arm declines to re-route it unchanged.
//   - architectural_decision_awaiting_captain: the may_approve arm declined
//     because the gated plan declares a new_architectural_decision (or its plan
//     artifact could not be read, fail-closed); the captain decides whether the
//     direction needs an ADR (#5265).
//   - exclusivity_refused: the gated plan carries both a decomposition and a
//     split_proposal, which are mutually exclusive; there is no override and
//     the remedy is to reject the plan and re-plan with exactly one (#5392,
//     #5684). Neither exclusivity state starts with "plan_" so drive_run's
//     decision-action mapper never suggests fishhawk_approve_plan.
//   - exclusivity_unverifiable: the decomposition / split_proposal exclusivity
//     check could not read or decode the gated plan, so it fails closed (#5392,
//     #5684).
//   - plan_violates_scope_cap: the gated plan's effective scope exceeds the
//     implement stage's max_files_changed cap; delegated approval never
//     self-grants --override-scope-cap (#5684).
//   - plan_violates_budget: the gated plan's predicted runtime exceeds the
//     resolved implement-stage budget without a decomposition; delegated
//     approval never self-grants --override-budget (#5684).
const (
	DecisionStateHumanQuorumRequired                  = "human_quorum_required"
	DecisionStateDelegatedApprovalNoProgress          = "delegated_approval_no_progress"
	DecisionStateServerCheckAwaitingHuman             = "server_check_awaiting_human"
	DecisionStateFixupNoChangesUnaddressed            = "fixup_no_changes_unaddressed"
	DecisionStateArchitecturalDecisionAwaitingCaptain = "architectural_decision_awaiting_captain"
	DecisionStateExclusivityRefused                   = "exclusivity_refused"
	DecisionStateExclusivityUnverifiable              = "exclusivity_unverifiable"
	DecisionStatePlanViolatesScopeCap                 = "plan_violates_scope_cap"
	DecisionStatePlanViolatesBudget                   = "plan_violates_budget"
)

// CampaignActorScopes returns the write scopes the campaign auto-driver's
// in-process gate actions require, matching the per-handler scope checks
// the HTTP path enforces: write:approvals (the approve gate),
// write:stages (accepted by both the fixup and retry gates), plus the
// gate-specific write:fixups and write:retries. A fresh slice is returned
// on every call so a caller cannot mutate a shared backing array.
func CampaignActorScopes() []string {
	return []string{
		"write:approvals",
		"write:stages",
		"write:fixups",
		"write:retries",
	}
}

// EmbeddedSchemaHash returns the hex-encoded SHA-256 of the canonical
// JSON bytes of the embedded operator-role-v0 schema (the full role
// schema; the overlay schema derives from it). Callers use this to
// detect schema drift between components at startup, matching the
// spec and plan packages' convention.
func EmbeddedSchemaHash() string { return embeddedSchemaHash }

// procedureFields are the overlay's structurally excluded top-level
// keys: setting any of them in .fishhawk/operator.yaml violates the
// thinness rule (ADR-040 D1). orchestration is the ADR-097 D1 remit: an
// overlay can neither override it nor null it out.
var procedureFields = map[string]bool{
	"mission":         true,
	"gate_procedures": true,
	"escalation":      true,
	"forbidden":       true,
	"orchestration":   true,
}

// ThinnessError is returned by ValidateOverlay when an overlay sets a
// procedure field. Per-repo procedure is definitionally a product gap;
// the fix is to file an issue, not to extend the overlay.
type ThinnessError struct {
	Field string
}

func (e *ThinnessError) Error() string {
	return fmt.Sprintf(
		"operatorrole: overlay: %q is a procedure field and cannot be set in .fishhawk/operator.yaml — overlay may only set knob presets, local conventions, and the work-management pointer; procedure belongs in the product — file an issue (thinness rule, ADR-040 D1)",
		e.Field,
	)
}

// YAMLError is returned when the overlay input is not parseable as
// YAML or is empty.
type YAMLError struct {
	Msg   string
	Cause error
}

func (e *YAMLError) Error() string {
	if e.Msg != "" {
		return "operatorrole: yaml: " + e.Msg
	}
	if e.Cause != nil {
		return "operatorrole: yaml: " + e.Cause.Error()
	}
	return "operatorrole: yaml: unknown error"
}

// Unwrap exposes the underlying error so callers can errors.As against
// yaml package error types when they need line/column information.
func (e *YAMLError) Unwrap() error { return e.Cause }

// SchemaError is returned when the overlay parses but doesn't satisfy
// the overlay schema for a reason other than the thinness rule. Path
// is a JSON Pointer (RFC 6901) pointing at the offending instance
// location; Message is the schema's reported reason.
type SchemaError struct {
	Path    string
	Message string
}

func (e *SchemaError) Error() string {
	return fmt.Sprintf("operatorrole: schema: %s: %s", e.Path, e.Message)
}

// ValidateOverlay reads a .fishhawk/operator.yaml document from r and
// validates it against the embedded overlay schema. The input must be
// a single YAML document: a multi-document stream is rejected with a
// *YAMLError, since trailing documents would otherwise bypass
// validation entirely. A procedure field in the overlay returns a
// *ThinnessError naming the field; other structural violations return
// a *SchemaError; unparseable input returns a *YAMLError. Use
// errors.As to distinguish them.
func ValidateOverlay(r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &YAMLError{Msg: "empty document"}
	}

	var raw any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(false) // permissive at YAML layer; schema is the gate
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return &YAMLError{Msg: "empty document"}
		}
		return &YAMLError{Msg: err.Error(), Cause: err}
	}

	// Only the first document is validated below, so any trailing
	// document would escape the schema (and the thinness rule)
	// entirely. Reject the stream outright instead.
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return &YAMLError{Msg: "multiple YAML documents in input: .fishhawk/operator.yaml must be a single document"}
	}

	if err := overlaySchema.Validate(raw); err != nil {
		var verr *jsonschema.ValidationError
		if errors.As(err, &verr) {
			if thin := findThinness(verr); thin != nil {
				return thin
			}
			return schemaErrorFrom(verr)
		}
		return &SchemaError{Path: "/", Message: err.Error()}
	}
	return nil
}

// findThinness walks the validation error tree looking for a failure
// rooted at one of the overlay's excluded procedure fields (those
// properties carry only an always-failing subschema, so any error
// under them is a thinness violation).
func findThinness(v *jsonschema.ValidationError) *ThinnessError {
	if len(v.InstanceLocation) > 0 && procedureFields[v.InstanceLocation[0]] {
		return &ThinnessError{Field: v.InstanceLocation[0]}
	}
	for _, c := range v.Causes {
		if t := findThinness(c); t != nil {
			return t
		}
	}
	return nil
}

func mustCompileSchema(path string) *jsonschema.Schema {
	data, err := embedded.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: read embedded schema %s: %v", path, err))
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(fmt.Sprintf("operatorrole: parse embedded schema %s: %v", path, err))
	}
	name := strings.TrimPrefix(path, "schemas/")
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name, raw); err != nil {
		panic(fmt.Sprintf("operatorrole: register embedded schema %s: %v", path, err))
	}
	s, err := c.Compile(name)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: compile embedded schema %s: %v", path, err))
	}
	return s
}

func computeSchemaHash() string {
	data, err := embedded.ReadFile(roleSchemaPath)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: read embedded schema for hash %s: %v", roleSchemaPath, err))
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(fmt.Sprintf("operatorrole: parse embedded schema for hash %s: %v", roleSchemaPath, err))
	}
	canonical, err := json.Marshal(raw)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: re-marshal embedded schema for hash %s: %v", roleSchemaPath, err))
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// mustParseDefault parses and validates the embedded default role spec
// against the embedded full schema. Any failure is a build artifact
// bug, so it panics at package init.
func mustParseDefault() RoleSpec {
	data, err := embedded.ReadFile(defaultSpecPath)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: read embedded default %s: %v", defaultSpecPath, err))
	}

	var raw any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(false)
	if err := dec.Decode(&raw); err != nil {
		panic(fmt.Sprintf("operatorrole: parse embedded default %s: %v", defaultSpecPath, err))
	}

	if err := roleSchema.Validate(raw); err != nil {
		panic(fmt.Sprintf("operatorrole: embedded default %s does not satisfy %s: %v", defaultSpecPath, roleSchemaPath, err))
	}

	// Round-trip through JSON to populate the typed struct. The schema
	// has already enforced shapes/enums, so this only fails on internal
	// bugs.
	jsonBytes, err := json.Marshal(raw)
	if err != nil {
		panic(fmt.Sprintf("operatorrole: re-marshal embedded default %s: %v", defaultSpecPath, err))
	}
	var spec RoleSpec
	dec2 := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec2.DisallowUnknownFields()
	if err := dec2.Decode(&spec); err != nil {
		panic(fmt.Sprintf("operatorrole: decode embedded default %s: %v", defaultSpecPath, err))
	}
	return spec
}

// schemaErrorFrom collapses a jsonschema.ValidationError tree to the
// most actionable leaf for callers, mirroring the spec package's
// convention.
func schemaErrorFrom(verr *jsonschema.ValidationError) *SchemaError {
	leaf := deepestLeaf(verr)
	loc := leaf.InstanceLocation
	if len(loc) == 0 {
		loc = []string{""}
	}
	return &SchemaError{
		Path:    "/" + strings.Join(loc, "/"),
		Message: kindMessage(leaf),
	}
}

// kindMessage returns a human-readable description of a single
// validation failure. The library's ErrorKind.LocalizedString takes a
// non-nil *message.Printer (passing nil panics inside x/text), so
// instead we lean on the leaf's Error() output and trim its prefix so
// the caller-formatted Path isn't repeated.
func kindMessage(v *jsonschema.ValidationError) string {
	full := v.Error()
	if idx := strings.LastIndex(full, ": "); idx >= 0 {
		return full[idx+2:]
	}
	return full
}

// deepestLeaf walks the validation error tree to the most specific
// failure; the v6 library wraps each rule violation, so the deepest
// node is closest to the offending field.
func deepestLeaf(v *jsonschema.ValidationError) *jsonschema.ValidationError {
	for _, c := range v.Causes {
		if len(c.InstanceLocation) >= len(v.InstanceLocation) {
			return deepestLeaf(c)
		}
	}
	return v
}
