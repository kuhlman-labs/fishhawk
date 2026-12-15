package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

/*
 * Acceptance-agent verdict handling (E31.7 / #1535, ADR-049 decisions
 * #3/#5). The acceptance stage drives an agent against the running
 * target instance and captures its structured verdict:
 *
 *   capture   — Result.StructuredOutput (claudecode --json-schema) wins;
 *               the /tmp/fishhawk-acceptance.json file is the fallback
 *               transport for backends that ignore Invocation.JSONSchema
 *               (codex). Neither present is a category-B
 *               acceptance_verdict_missing.
 *   validate  — a runner-side mirror of the backend acceptanceBody
 *               validator (backend/internal/server/acceptance.go), plus
 *               the served-criteria-ids membership check, so a bad shape
 *               fails in-loop instead of at the signed ship.
 *   redact    — redaction.RedactDefaultKnown over the verdict bytes
 *               BEFORE they are embedded in the trace bundle or shipped:
 *               the values bound into the agent (acceptanceKnownValueSource,
 *               E72.41 / #3793) first, then the DefaultPatterns shapes. The
 *               observed/steps_taken prose comes from a potentially
 *               prompt-injected instance, so it is treated as hostile.
 *   evidence  — the redacted verdict rides into the trace bundle as an
 *               acceptance_evidence event, appended before PackBytes so
 *               both variants receive it. Oversized evidence may be
 *               elided independently of the target-loss policy event.
 *
 * A VALID verdict of "failed" is NOT a runner failure: the validation
 * completed and produced evidence; routing the failure is E31.8's scope.
 */

// acceptanceVerdictDir is the directory the run/stage-keyed acceptance verdict
// fallback lives in (#1777). var (not const) so tests can redirect it to a
// t.TempDir path and avoid /tmp pollution / parallel-test races.
var acceptanceVerdictDir = "/tmp"

// acceptanceVerdictPath is the run/stage-keyed file-fallback transport for the
// verdict (the codex path — Invocation.JSONSchema is a claudecode-only feature,
// so StructuredOutput stays nil there). Keyed by the FULL run id + stage id
// (#1777) so parallel acceptance runners on one host no longer share a single
// fixed path. The acceptance prompt now NAMES this run/stage-keyed path
// (backend/internal/prompt/prompt.go AcceptanceVerdictPath is keyed as of #1780,
// because the acceptance Trigger threads AcceptanceRunID/AcceptanceStageID), so
// the runner's keyed-first read matches the prompt's keyed write on the happy
// path. The legacy fixed path is retained as the fallback (binding condition 1)
// — a trigger missing ids (rendered via the legacy path) is therefore never
// stranded in verdict-missing. MUST stay byte-identical to the prompt's keyed
// AcceptanceVerdictPath format string.
func acceptanceVerdictPath(runID, stageID string) string {
	return filepath.Join(acceptanceVerdictDir, fmt.Sprintf("fishhawk-acceptance-%s-%s.json", runID, stageID))
}

// legacyAcceptanceVerdictPath is the fixed shared path the acceptance prompt
// named before #1780 keyed it (prompt.LegacyAcceptanceVerdictPath). The runner
// reads the keyed path first and falls back to THIS legacy path (binding
// condition 1), so a trigger that threads no ids — rendered via the legacy path
// — still lands its verdict. MUST stay byte-identical to
// prompt.LegacyAcceptanceVerdictPath. var (not const) so tests can redirect it.
var legacyAcceptanceVerdictPath = "/tmp/fishhawk-acceptance.json"

// acceptanceVerdictJSONSchema is the structured-output schema for the
// claudecode --json-schema flag (Invocation.JSONSchema). Hand-authored
// to match the backend's acceptanceBody wire shape EXACTLY
// (backend/internal/server/acceptance.go) — the lockstep is guarded by
// TestAcceptanceVerdictSchema_LockstepWithValidator: a verdict this
// schema admits must pass validateAcceptanceVerdict, whose rules mirror
// the backend validator.
//
// Deliberately carries NO "$schema" dialect declaration: claude CLI
// 2.1.205's strict --json-schema validator tries to RESOLVE the dialect
// URI and fails ("no schema with key or ref ..."), killing the stage
// pre-spawn — the acceptance-side sibling of the #1741/#1742 plan-stage
// outage. The plan path strips $schema in its derivation
// (structuredOutputDroppedKeywords); this hand-authored constant must
// stay dialect-free for the same reason, pinned by
// TestAcceptanceVerdictSchema_NoDialectOrVendorKeys.
const acceptanceVerdictJSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict"],
  "properties": {
    "verdict": {"type": "string", "enum": ["passed", "failed"]},
    "failure_mode": {"type": "string", "enum": ["error", "assertion_fail"]},
    "criteria": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["id", "result"],
        "properties": {
          "id": {"type": "string"},
          "result": {"type": "string", "enum": ["passed", "failed", "skipped", "undecidable"]},
          "undecidable_reason": {"type": "string"},
          "observed": {"type": "string"},
          "expected": {"type": "string"},
          "steps_taken": {"type": "string"},
          "expectation_basis": {"type": "string"},
          "repro_handle": {"type": "string"}
        }
      }
    },
    "target_url": {"type": "string"},
    "evidence_hashes": {"type": "array", "items": {"type": "string"}},
    "notes": {"type": "string"}
  }
}`

// errAcceptanceVerdictMissing is the sentinel for "the agent produced
// no verdict on either transport" — no StructuredOutput and no fallback
// file. Category-B at the call site (acceptance_verdict_missing).
var errAcceptanceVerdictMissing = errors.New(
	"acceptance verdict missing: no structured output and no fallback file")

// acceptanceCriterionResult mirrors the backend's per-criterion entry
// by json tag (the runner↔backend wire-contract convention, same as
// upload.ScopeExemption / #1229).
type acceptanceCriterionResult struct {
	ID     string `json:"id"`
	Result string `json:"result"`
	// UndecidableReason is a json.RawMessage so PRESENCE is decided on the raw
	// bytes (#2512 / E48.78 binding condition 1, tightened by #2787 on the
	// #2699 pattern): absent = nil raw; every PRESENT value — a string, the
	// empty string, an explicit JSON `null`, a number, an object — keeps its raw
	// bytes. Go's encoding/json makes an ABSENT field indistinguishable from a
	// PRESENT empty string when the target is a plain string, and a *string
	// (the previous type) collapses an explicit `null` onto nil, so
	// `{"result":"passed","undecidable_reason":null}` was admitted as if the
	// key were absent while violating the rule that the field belongs ONLY on
	// an undecidable row. Absent, null and empty are THREE states, and only
	// absent is admitted on a non-undecidable row. decodeUndecidableReason is
	// the single reader; the backend twin carries a byte-identical copy, and
	// the shared corpus pins their agreement. omitempty drops a nil raw on the
	// coerced-criteria re-marshal, so a reason-less row never re-emits
	// `"undecidable_reason":null` into the strict backend.
	UndecidableReason json.RawMessage `json:"undecidable_reason,omitempty"`
	Observed          string          `json:"observed,omitempty"`
	Expected          string          `json:"expected,omitempty"`
	StepsTaken        string          `json:"steps_taken,omitempty"`
	ExpectationBasis  string          `json:"expectation_basis,omitempty"`
	ReproHandle       string          `json:"repro_handle,omitempty"`
}

// acceptanceVerdict mirrors the backend's acceptanceBody by json tag.
// EvidenceHashes and Criteria are both json.RawMessage (not typed) so
// validateAcceptanceVerdict can losslessly coerce the historical
// #1574-class shape variants before the fail-closed reject — a
// string-valued object-map evidence_hashes, and a criteria object keyed by
// criterion id — the backend twin decodes the same way. The strict decode
// that rejects unknown fields INSIDE a criteria element is re-applied by
// coerceAcceptanceCriteria's array path (the top-level DisallowUnknownFields
// decoder does not descend into a RawMessage field).
type acceptanceVerdict struct {
	Verdict        string          `json:"verdict"`
	FailureMode    string          `json:"failure_mode,omitempty"`
	Criteria       json.RawMessage `json:"criteria,omitempty"`
	TargetURL      string          `json:"target_url,omitempty"`
	EvidenceHashes json.RawMessage `json:"evidence_hashes,omitempty"`
	// Notes is a declared home for the agent's free-text overflow (#1567):
	// a top-level remark that would otherwise fail closed against
	// DisallowUnknownFields. Declaring it makes a benign aside validate
	// while every UNdeclared field still fails the stage. Load-bearing on
	// the file-fallback transport, which carries no JSON schema at all.
	Notes string `json:"notes,omitempty"`
}

// captureAcceptanceVerdict returns the agent's verdict bytes.
// Result.StructuredOutput (the claudecode --json-schema capture) is preferred;
// the file fallback reads the run/stage-KEYED path first and, when it is absent,
// falls back to the LEGACY fixed path (#1777, binding condition 1). The
// acceptance prompt's output contract still names the legacy fixed path (it
// threads no run/stage ids), so the legacy fallback is the path the verdict
// actually lands on today — reading keyed-first means keying the prompt later
// needs no change here, and a fixed-path render is never stranded in
// verdict-missing. A legacy read emits an acceptance_verdict_legacy_path
// deprecation event via warn (nil-tolerant). Returns errAcceptanceVerdictMissing
// when neither transport produced anything.
//
// The keyed and legacy reads are bounded by readSidecarBounded (E64.12 / #3106):
// the verdict is an agent-authored file, so its size is agent-controlled input.
// An oversize keyed or legacy verdict returns a wrapped non-nil error — NOT
// errAcceptanceVerdictMissing, since the verdict is present-but-oversize, and
// conflating the two would let the stage report the wrong failure — and emits
// the named acceptance_verdict_oversize event through warn. Both oversize
// branches also REMOVE the offending file, with the CHECKED-removal shape the
// rest of the sidecar family adopted in the #3106 fix-up (E64.36 / #3142): the
// os.Remove result is captured and, when it fails, a named
// acceptance_verdict_unremovable event is emitted BESIDE the oversize event —
// never instead of it, since an over-ceiling path and an unremovable path are
// two distinct facts an operator needs both of. Removal here does NOT conflict
// with sweepStaleAcceptanceVerdict's ownership: the sweep runs PRE-invoke
// (main.go, before the agent spawns) and its unlink-failure verdict already
// failed the stage category-C by the time this post-invoke capture runs, so a
// removal here cannot mask a sweep failure. Removing an oversize LEGACY verdict
// is the same fixed-path clearing that pre-invoke sweep already performs, so it
// introduces no new concurrent-run hazard — and the file it clears is already
// over the ceiling and therefore unreadable by any consumer. Only the
// fail-closed oversize branches gain this side effect: the successful-read,
// empty-file, not-exist and generic-read-error paths are unchanged readers.
func captureAcceptanceVerdict(res agent.Result, keyedPath, legacyPath string, warn func(event, detail string)) ([]byte, error) {
	if len(res.StructuredOutput) > 0 {
		return res.StructuredOutput, nil
	}
	b, err := readSidecarBounded(keyedPath)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			// Removal is CHECKED: a readable-but-unremovable oversize verdict
			// would otherwise survive silently, so a failed removal gets its own
			// acceptance_verdict_unremovable event BESIDE the oversize one.
			rmErr := os.Remove(keyedPath)
			if warn != nil {
				warn("acceptance_verdict_oversize",
					"keyed verdict exceeds size ceiling: "+keyedPath)
				if rmErr != nil {
					warn("acceptance_verdict_unremovable",
						"keyed verdict removal failed: "+keyedPath+": "+rmErr.Error())
				}
			}
			return nil, fmt.Errorf("acceptance verdict keyed oversize: %w", err)
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("acceptance verdict fallback read: %w", err)
		}
		// Keyed path absent: fall back to the legacy fixed path the prompt names.
		lb, lerr := readSidecarBounded(legacyPath)
		if lerr != nil {
			if errors.Is(lerr, errSidecarTooLarge) {
				// Distinct removal site from the keyed branch above, same
				// checked-removal shape naming the LEGACY path.
				rmErr := os.Remove(legacyPath)
				if warn != nil {
					warn("acceptance_verdict_oversize",
						"legacy verdict exceeds size ceiling: "+legacyPath)
					if rmErr != nil {
						warn("acceptance_verdict_unremovable",
							"legacy verdict removal failed: "+legacyPath+": "+rmErr.Error())
					}
				}
				return nil, fmt.Errorf("acceptance verdict legacy oversize: %w", lerr)
			}
			if os.IsNotExist(lerr) {
				return nil, errAcceptanceVerdictMissing
			}
			return nil, fmt.Errorf("acceptance verdict legacy fallback read: %w", lerr)
		}
		if len(lb) == 0 {
			return nil, errAcceptanceVerdictMissing
		}
		if warn != nil {
			warn("acceptance_verdict_legacy_path",
				"read verdict from legacy fixed path "+legacyPath)
		}
		return lb, nil
	}
	if len(b) == 0 {
		return nil, errAcceptanceVerdictMissing
	}
	return b, nil
}

// validateAcceptanceVerdict decodes + validates the verdict bytes,
// MIRRORING the backend acceptanceBody validator
// (backend/internal/server/acceptance.go: DisallowUnknownFields,
// single-object body, verdict/failure_mode/criteria-result rules) so a
// runner-accepted verdict is backend-acceptable. On top of the mirror
// it enforces the served-criteria-ids join-key membership (E31.7): when
// servedCriteriaIDs is non-empty, every criteria[].id must be a member —
// an unknown id fails closed rather than pinning evidence to a
// criterion the approved plan never declared. An empty served set skips
// the membership check (no approved plan / no declared criteria).
//
// It also applies the two lossless coercions of the #1574 class BEFORE
// the fail-closed rejections — a string-valued object-map evidence_hashes
// collapses to its sorted values, and a schemeless host[:port] target_url
// gains an http:// prefix — mirroring the backend twin so the shapes that
// wedged historical runs decode instead of failing. Anything lossy still
// fails closed. On success it returns the NORMALIZED verdict bytes: when a
// coercion fired the bytes are re-marshaled to the canonical shape so the
// downstream redact + ship carry the normalized form; otherwise the
// original bytes are returned unchanged. warn (nil-tolerant) receives an
// (event, detail) pair per coercion for the runner log seam.
func validateAcceptanceVerdict(raw []byte, servedCriteriaIDs []string, warn func(event, detail string)) ([]byte, error) {
	var v acceptanceVerdict
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("acceptance verdict could not be decoded: %w", err)
	}
	if dec.More() {
		return nil, errors.New("acceptance verdict must be a single JSON object")
	}

	switch v.Verdict {
	case "passed":
		if v.FailureMode != "" {
			return nil, fmt.Errorf("failure_mode must be omitted on a passed verdict, got %q", v.FailureMode)
		}
	case "failed":
		switch v.FailureMode {
		case "error", "assertion_fail":
			// ok
		case "":
			return nil, errors.New("failure_mode is required when verdict is failed (error | assertion_fail)")
		default:
			return nil, fmt.Errorf("failure_mode must be error or assertion_fail, got %q", v.FailureMode)
		}
	case "":
		return nil, errors.New("verdict is required")
	default:
		return nil, fmt.Errorf("verdict must be passed or failed, got %q", v.Verdict)
	}

	// Coerce criteria before the per-criterion fail-closed checks: an object
	// keyed by criterion id folds into the schema-required flat array with each
	// key written into the element id (the #1574 class); a non-object keyed
	// value, a key/element-id conflict, or a scalar fails closed. A flat array
	// passes through (strict-decoded so an unknown element field still fails
	// closed).
	criteria, coercedCriteria, err := coerceAcceptanceCriteria(v.Criteria)
	if err != nil {
		return nil, err
	}

	served := make(map[string]struct{}, len(servedCriteriaIDs))
	for _, id := range servedCriteriaIDs {
		served[id] = struct{}{}
	}
	for i, c := range criteria {
		if c.ID == "" {
			return nil, fmt.Errorf("criteria[%d].id is required (the plan-criterion join key)", i)
		}
		switch c.Result {
		case "undecidable":
			// #2512: a criterion the validator attempted but genuinely could not
			// decide. The reason is REQUIRED and must carry non-whitespace text —
			// an undecidable row with no reason is indistinguishable from a
			// silently dropped criterion. Mirrors the backend twin exactly; the
			// shared docs/spec/acceptance-verdict-fixtures.json corpus pins the
			// agreement (sharply, the whitespace-only row).
			present, text, derr := decodeUndecidableReason(c.UndecidableReason)
			if !present {
				return nil, fmt.Errorf(
					"criteria[%d].undecidable_reason is required and must be non-whitespace when result is undecidable", i)
			}
			// #2787: the raw bytes must be a JSON STRING. An explicit `null` and
			// every non-string shape (a number, an object) reject here, on a
			// message distinct from the absent branch — `null` is never read as
			// the four-character text 'null'.
			if derr != nil {
				return nil, fmt.Errorf(
					"criteria[%d].undecidable_reason must be a JSON string when result is undecidable, got %s",
					i, string(bytes.TrimSpace(c.UndecidableReason)))
			}
			if strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf(
					"criteria[%d].undecidable_reason is required and must be non-whitespace when result is undecidable", i)
			}
		case "passed", "failed", "skipped":
			// The field is rejected on PRESENCE, not on emptiness or value
			// (binding condition 1, #2787): `"undecidable_reason": ""` and
			// `"undecidable_reason": null` on a passed row are producer errors
			// exactly as a non-empty one is — the shapes a plain-string and a
			// *string decode respectively would silently admit.
			if present, _, _ := decodeUndecidableReason(c.UndecidableReason); present {
				return nil, fmt.Errorf(
					"criteria[%d].undecidable_reason must be omitted when result is %q", i, c.Result)
			}
		default:
			return nil, fmt.Errorf("criteria[%d].result must be passed/failed/skipped/undecidable, got %q", i, c.Result)
		}
		if len(served) > 0 {
			if _, ok := served[c.ID]; !ok {
				return nil, fmt.Errorf("criteria[%d].id %q is not in the served acceptance_criteria_ids set", i, c.ID)
			}
		}
	}
	if coercedCriteria {
		normalized, merr := json.Marshal(criteria)
		if merr != nil {
			return nil, fmt.Errorf("re-marshal coerced criteria: %w", merr)
		}
		v.Criteria = normalized
		if warn != nil {
			warn("acceptance_verdict_criteria_coerced",
				fmt.Sprintf("coerced object-keyed criteria to %d sorted flat-array elements", len(criteria)))
		}
	}

	// Coerce evidence_hashes before the fail-closed reject: a string-valued
	// object map collapses to its sorted values (lossless); a non-string/
	// nested value or a scalar fails closed.
	hashes, coercedHashes, err := coerceAcceptanceEvidenceHashes(v.EvidenceHashes)
	if err != nil {
		return nil, err
	}
	if coercedHashes {
		normalized, merr := json.Marshal(hashes)
		if merr != nil {
			return nil, fmt.Errorf("re-marshal coerced evidence_hashes: %w", merr)
		}
		v.EvidenceHashes = normalized
		if warn != nil {
			warn("acceptance_verdict_evidence_hashes_coerced",
				fmt.Sprintf("coerced string-valued object-map evidence_hashes to %d sorted values", len(hashes)))
		}
	}

	// Coerce target_url before the fail-closed reject: a schemeless host[:port]
	// gains an http:// prefix; a foreign scheme (anything with "://" that is
	// not exactly http:// or https://) fails closed.
	coercedURL, err := coerceAcceptanceTargetURL(&v.TargetURL)
	if err != nil {
		return nil, err
	}
	if coercedURL && warn != nil {
		warn("acceptance_verdict_target_url_coerced",
			fmt.Sprintf("coerced schemeless target_url to %s", v.TargetURL))
	}

	// Re-marshal to the canonical shape only when a coercion fired, so the
	// common path preserves the original bytes byte-for-byte.
	if coercedHashes || coercedURL || coercedCriteria {
		out, merr := json.Marshal(v)
		if merr != nil {
			return nil, fmt.Errorf("re-marshal coerced acceptance verdict: %w", merr)
		}
		return out, nil
	}
	return raw, nil
}

// demoteOnTargetLoss runs on normalized bytes before any runner-owned
// fields are injected. Replaceable so run can exercise a rewrite failure
// even when the agent supplied a perfectly valid pass.
var demoteOnTargetLoss = func(normalized []byte, servedIDs []string, loss *acceptanceTargetLoss) ([]byte, int, error) {
	if loss == nil {
		return normalized, 0, nil
	}
	var v acceptanceVerdict
	dec := json.NewDecoder(bytes.NewReader(normalized))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, 0, fmt.Errorf("decode verdict for target loss: %w", err)
	}
	rows, _, err := coerceAcceptanceCriteria(v.Criteria)
	if err != nil {
		return nil, 0, err
	}

	// Read presence from the same bytes, including only the effective
	// criteria array. A second decode into a reused slice could merge
	// fields from an earlier, shadowed array into the selected rows.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(normalized, &raw); err != nil {
		return nil, 0, fmt.Errorf("read verdict fields: %w", err)
	}
	body := acceptanceStringFields(raw, map[string]string{
		"verdict": v.Verdict, "failure_mode": v.FailureMode, "target_url": v.TargetURL, "notes": v.Notes,
	})
	if v.EvidenceHashes != nil {
		body["evidence_hashes"] = v.EvidenceHashes
	}
	count := 0
	if v.Criteria != nil {
		var originals []map[string]json.RawMessage
		if err := json.Unmarshal(v.Criteria, &originals); err != nil {
			return nil, 0, fmt.Errorf("read normalized criteria array: %w", err)
		}
		var rewritten []map[string]any
		if rows != nil {
			rewritten = make([]map[string]any, len(rows))
		}
		// Only watch constants enter the reason. Even the longest pair
		// fits upload.MinAcceptanceEvidenceFieldBytes after JSON decoding.
		reason := agent.MakePayload(fmt.Sprintf("Runner-confirmed target loss (%s, %s). Restore preview and revalidate.",
			loss.diagnosticPhase(), loss.outcome))
		for i, row := range rows {
			fields := acceptanceStringFields(originals[i], map[string]string{
				"id": row.ID, "result": row.Result, "observed": row.Observed, "expected": row.Expected,
				"steps_taken": row.StepsTaken, "expectation_basis": row.ExpectationBasis, "repro_handle": row.ReproHandle,
			})
			if row.Result == "passed" {
				fields["result"] = "undecidable"
				row.UndecidableReason = reason
				count++
			}
			if row.UndecidableReason != nil {
				fields["undecidable_reason"] = row.UndecidableReason
			}
			rewritten[i] = fields
		}
		body["criteria"] = rewritten
	}
	return encodeDemotedVerdict(body, count, servedIDs)
}

func encodeDemotedVerdict(body map[string]any, count int, servedIDs []string) ([]byte, int, error) {
	out, err := json.Marshal(body)
	if err != nil {
		return nil, 0, fmt.Errorf("rewrite verdict for target loss: %w", err)
	}
	checked, err := validateAcceptanceVerdict(out, servedIDs, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("revalidate verdict after target loss: %w", err)
	}
	return checked, count, nil
}

// Use the typed decoder's ordered, case-insensitive values (a later null
// does not clear a string). Keep explicit empty fields and emit each key
// just once, even with zero passes, before upload can sort conflicting keys.
func acceptanceStringFields(raw map[string]json.RawMessage, values map[string]string) map[string]any {
	fields := make(map[string]any, len(raw))
	for key, value := range values {
		for name, data := range raw {
			if !strings.EqualFold(name, key) {
				continue
			}
			if value == "" && string(data) == "null" {
				fields[key] = nil
				continue
			}
			fields[key] = value
			break
		}
	}
	return fields
}

// Keep the free-form phase field on the same closed vocabulary as the
// probe outcome, even if a future watch adds diagnostic detail.
func (loss *acceptanceTargetLoss) diagnosticPhase() string {
	switch loss.phase {
	case "periodic", "final":
		return loss.phase
	default:
		return "unknown"
	}
}

// A small non-violation policy_event survives either pack even if the
// ordinary evidence line is elided. The watch retains no probe detail.
func composeAcceptanceTargetLoss(runID, stageID string, loss *acceptanceTargetLoss, count int) *agent.Event {
	if loss == nil {
		return nil
	}
	return &agent.Event{
		Kind:      "policy_event",
		Timestamp: loss.time.UTC(),
		Payload: agent.MakePayload(map[string]any{
			"check": "acceptance_target_lost",
			// Dispatched IDs are UUIDs. Bound arbitrary local CLI inputs too.
			"run_id": clampUTF8(runID, 128), "stage_id": clampUTF8(stageID, 128),
			"time": loss.time.UTC().Format(time.RFC3339Nano), "phase": loss.diagnosticPhase(),
			"outcome": loss.outcome.String(), "demoted_count": count,
		}),
	}
}

// coerceAcceptanceEvidenceHashes normalizes the verdict's evidence_hashes
// field. It returns the flat slice, whether a coercion occurred, and an
// error on any lossy shape. The twin of the backend coerceEvidenceHashes
// (backend/internal/server/acceptance.go) — the two must stay identical or a
// runner-accepted verdict could be backend-rejected on ship. Accepted:
//   - absent / null / empty → nil, no coercion.
//   - a JSON array of strings → the array verbatim, no coercion (a non-string
//     element fails closed).
//   - a string-valued JSON object map (the #1574 variant) → its values,
//     SORTED, marked coerced; a non-string/nested value fails closed.
//   - anything else (a scalar) → fails closed.
func coerceAcceptanceEvidenceHashes(raw json.RawMessage) ([]string, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false, nil
	}
	switch trimmed[0] {
	case '[':
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, false, fmt.Errorf("evidence_hashes must be a flat array of strings: %w", err)
		}
		return arr, false, nil
	case '{':
		var m map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, false, fmt.Errorf("evidence_hashes object could not be decoded: %w", err)
		}
		vals := make([]string, 0, len(m))
		for _, rv := range m {
			var s string
			if err := json.Unmarshal(rv, &s); err != nil {
				return nil, false, errors.New("evidence_hashes object-map values must all be strings (lossy coercion refused)")
			}
			vals = append(vals, s)
		}
		sort.Strings(vals)
		return vals, true, nil
	default:
		return nil, false, errors.New("evidence_hashes must be a flat array of strings or a string-valued object map")
	}
}

// decodeUndecidableReason reads a criterion row's undecidable_reason from its
// raw bytes (#2787, the #2699 pattern). present is false ONLY when the field
// was absent from the wire (nil / zero-length raw); every present value —
// including an explicit JSON `null` — reports present=true. When present, the
// bytes must decode to a JSON string: text carries it and err is nil;
// otherwise err names the shape (a `null` decodes to a nil string pointer and
// is rejected explicitly, so it is never reported as the text 'null'). The
// backend twin carries a byte-identical copy; the shared corpus pins agreement.
func decodeUndecidableReason(raw json.RawMessage) (present bool, text string, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, "", nil
	}
	var decoded *string
	if uerr := json.Unmarshal(trimmed, &decoded); uerr != nil {
		return true, "", fmt.Errorf("undecidable_reason must be a JSON string: %w", uerr)
	}
	if decoded == nil {
		return true, "", errors.New("undecidable_reason must be a JSON string, got null")
	}
	return true, *decoded, nil
}

// coerceAcceptanceCriteria normalizes the verdict's criteria field. It returns
// the flat typed slice, whether a coercion occurred, and an error on any lossy
// or invalid shape. The twin of the backend coerceAcceptanceCriteria
// (backend/internal/server/acceptance.go) — the two must stay identical or a
// runner-accepted verdict could be backend-rejected on ship. Accepted:
//   - absent / null / empty → nil, no coercion.
//   - a JSON array → STRICT-decoded (DisallowUnknownFields) into the typed slice
//     verbatim, no coercion. The strict decode re-applies the unknown-field
//     rejection the top-level decoder no longer performs on this now-RawMessage
//     field (an unknown element field fails closed).
//   - a JSON object keyed by criterion id (the #1574 variant) → each value
//     strict-decoded into an element with the object key folded into its id,
//     the elements SORTED by id, marked coerced. A value that is not an object,
//     or a value carrying a non-empty explicit id that conflicts with its key,
//     fails closed.
//   - anything else (a scalar) → fails closed.
func coerceAcceptanceCriteria(raw json.RawMessage) ([]acceptanceCriterionResult, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false, nil
	}
	switch trimmed[0] {
	case '[':
		arr, err := strictDecodeCriteriaArray(trimmed)
		if err != nil {
			return nil, false, err
		}
		return arr, false, nil
	case '{':
		var m map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, false, fmt.Errorf("criteria object could not be decoded: %w", err)
		}
		out := make([]acceptanceCriterionResult, 0, len(m))
		for key, rv := range m {
			vt := bytes.TrimSpace(rv)
			if len(vt) == 0 || vt[0] != '{' {
				return nil, false, fmt.Errorf("criteria object value for %q must be an object (lossy coercion refused)", key)
			}
			c, err := strictDecodeCriterion(vt)
			if err != nil {
				return nil, false, err
			}
			if c.ID != "" && c.ID != key {
				return nil, false, fmt.Errorf("criteria object key %q conflicts with element id %q", key, c.ID)
			}
			c.ID = key
			out = append(out, c)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out, true, nil
	default:
		return nil, false, errors.New("criteria must be a flat array or an object keyed by criterion id")
	}
}

// strictDecodeCriteriaArray decodes a criteria JSON array with
// DisallowUnknownFields so an unknown field inside an element fails closed —
// the strictness the top-level RawMessage field no longer enforces.
func strictDecodeCriteriaArray(raw json.RawMessage) ([]acceptanceCriterionResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var arr []acceptanceCriterionResult
	if err := dec.Decode(&arr); err != nil {
		return nil, fmt.Errorf("criteria array could not be decoded: %w", err)
	}
	return arr, nil
}

// strictDecodeCriterion decodes a single criteria object value with
// DisallowUnknownFields (the object-keyed variant path).
func strictDecodeCriterion(raw json.RawMessage) (acceptanceCriterionResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c acceptanceCriterionResult
	if err := dec.Decode(&c); err != nil {
		return acceptanceCriterionResult{}, fmt.Errorf("criteria object value could not be decoded: %w", err)
	}
	return c, nil
}

// coerceAcceptanceTargetURL normalizes the verdict's target_url in place. A
// schemeless host[:port] gains an http:// prefix (coerced=true). A value
// already carrying an exact http:// or https:// prefix passes through. ANY
// other value containing "://" (a foreign or near-miss scheme such as ftp://,
// httpx://, or http+unix://) fails closed — the check matches ONLY the two
// exact prefixes, never HasPrefix("http"). The twin of the backend helper of
// the same name.
func coerceAcceptanceTargetURL(target *string) (bool, error) {
	v := *target
	if v == "" {
		return false, nil
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return false, nil
	}
	if strings.Contains(v, "://") {
		return false, fmt.Errorf("target_url must be an http(s) URL when set, got %q", v)
	}
	*target = "http://" + v
	return true, nil
}

// acceptanceKnownValueSource returns the credential values bound into the
// acceptance agent through a declared credential binding (ADR-086 decision 2),
// as {binding name, value} pairs. run() compiles them into the known-value set
// that scrubs every acceptance evidence surface: the shipped verdict, the
// shipped transcript, and the events + manifest agent_failure_reason of BOTH
// trace-bundle variants (E72.41 / #3793). It returns nil until the
// credential-binding slice (#3795) supplies values, so today's acceptance
// stage is byte-identical to before the seam existed. A var so tests can
// override it.
var acceptanceKnownValueSource = func() []redaction.KnownValue { return nil }

// redactAcceptanceVerdict runs RedactDefaultKnown over the verdict bytes:
// known (acceptance-bound) values first, then DefaultPatterns. Called BEFORE
// the bytes are embedded in the trace bundle or shipped: the verdict's prose
// fields carry text observed from the target instance, which is treated as
// potentially prompt-injected/hostile. A nil known set is exactly
// RedactDefault.
//
// The redaction runs AFTER validation, so a bound value inside a
// grammar-constrained string field (target_url userinfo,
// `https://user:<value>@host`) becomes `[REDACTED:credential:<NAME>]` in a
// shape the validator never saw; the backend may refuse that verdict on ship.
// That is the exposure DefaultPatterns already had, not a regression, and it
// is pinned by TestRedactAcceptanceVerdict_KnownValueInTargetURL.
func redactAcceptanceVerdict(raw []byte, known *redaction.KnownValues) ([]byte, []redaction.Hit) {
	return redaction.RedactDefaultKnown(raw, known)
}

// composeAcceptanceEvidence wraps the (already redacted) verdict bytes
// in the acceptance_evidence trace event. Appended to res.Events before
// PackBytes so both variants receive it, subject to bundle elision.
func composeAcceptanceEvidence(redactedVerdict []byte) agent.Event {
	return agent.Event{
		Kind:      "acceptance_evidence",
		Timestamp: time.Now().UTC(),
		Payload:   json.RawMessage(redactedVerdict),
	}
}
