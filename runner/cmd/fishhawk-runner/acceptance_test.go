package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/acceptenv"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent/claudecode"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// --- captureAcceptanceVerdict -------------------------------------------

// absentPath returns a path in a fresh temp dir that does not exist — used as
// the never-present keyed or legacy argument in the capture tests.
func absentPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

func TestCaptureAcceptanceVerdict_StructuredOutputPreferred(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdict.json")
	mustWrite(t, path, `{"verdict":"failed","failure_mode":"error"}`)
	res := agent.Result{StructuredOutput: []byte(`{"verdict":"passed"}`)}

	got, err := captureAcceptanceVerdict(res, path, absentPath(t, "legacy.json"), nil)
	if err != nil {
		t.Fatalf("captureAcceptanceVerdict: %v", err)
	}
	if string(got) != `{"verdict":"passed"}` {
		t.Errorf("StructuredOutput must win when both transports exist, got %s", got)
	}
}

func TestCaptureAcceptanceVerdict_FileFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdict.json")
	mustWrite(t, path, `{"verdict":"passed"}`)

	got, err := captureAcceptanceVerdict(agent.Result{}, path, absentPath(t, "legacy.json"), nil)
	if err != nil {
		t.Fatalf("captureAcceptanceVerdict: %v", err)
	}
	if string(got) != `{"verdict":"passed"}` {
		t.Errorf("keyed file fallback bytes = %s", got)
	}
}

// TestCaptureAcceptanceVerdict_LegacyFallback covers binding condition 1 /
// condition 3: when the run/stage-keyed path is ABSENT and the LEGACY fixed path
// is present (the path today's acceptance prompt actually names), the verdict is
// read from the legacy path AND an acceptance_verdict_legacy_path deprecation
// event is emitted via warn.
func TestCaptureAcceptanceVerdict_LegacyFallback(t *testing.T) {
	legacy := filepath.Join(t.TempDir(), "legacy.json")
	mustWrite(t, legacy, `{"verdict":"passed"}`)
	var warned []string
	got, err := captureAcceptanceVerdict(agent.Result{}, absentPath(t, "keyed.json"), legacy,
		func(event, _ string) { warned = append(warned, event) })
	if err != nil {
		t.Fatalf("captureAcceptanceVerdict: %v", err)
	}
	if string(got) != `{"verdict":"passed"}` {
		t.Errorf("legacy file fallback bytes = %s", got)
	}
	found := false
	for _, e := range warned {
		if e == "acceptance_verdict_legacy_path" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected acceptance_verdict_legacy_path deprecation event, got %v", warned)
	}
}

func TestCaptureAcceptanceVerdict_MissingBoth(t *testing.T) {
	_, err := captureAcceptanceVerdict(agent.Result{}, absentPath(t, "keyed.json"), absentPath(t, "legacy.json"), nil)
	if !errors.Is(err, errAcceptanceVerdictMissing) {
		t.Fatalf("err = %v, want errAcceptanceVerdictMissing", err)
	}
}

func TestCaptureAcceptanceVerdict_EmptyFileIsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.json")
	mustWrite(t, path, "")
	_, err := captureAcceptanceVerdict(agent.Result{}, path, absentPath(t, "legacy.json"), nil)
	if !errors.Is(err, errAcceptanceVerdictMissing) {
		t.Fatalf("err = %v, want errAcceptanceVerdictMissing", err)
	}
}

// TestCaptureAcceptanceVerdict_ReadErrorNotMissing covers the
// non-os.IsNotExist read-error branch (#1535 fix-up): a keyed path that exists
// but cannot be read as a file (here a directory, EISDIR) must return the
// distinct wrapped "fallback read" error rather than errAcceptanceVerdictMissing,
// so a genuine read fault is not misattributed to a missing verdict.
func TestCaptureAcceptanceVerdict_ReadErrorNotMissing(t *testing.T) {
	dir := t.TempDir() // a directory: os.ReadFile fails with a non-not-exist error
	_, err := captureAcceptanceVerdict(agent.Result{}, dir, absentPath(t, "legacy.json"), nil)
	if err == nil {
		t.Fatal("expected a read error when the keyed path is a directory")
	}
	if errors.Is(err, errAcceptanceVerdictMissing) {
		t.Errorf("a non-not-exist read error must NOT be errAcceptanceVerdictMissing, got %v", err)
	}
	if !strings.Contains(err.Error(), "acceptance verdict fallback read") {
		t.Errorf("err = %v, want the wrapped fallback-read error", err)
	}
}

// TestCaptureAcceptanceVerdict_OversizeKeyed (E64.12 / #3106): a valid-but-
// oversize KEYED verdict returns a wrapped non-nil error that is NOT
// errAcceptanceVerdictMissing (the verdict is present-but-oversize, not
// missing), emits the acceptance_verdict_oversize warn, and the offending file
// is REMOVED (E64.36 / #3142). The removal assertion reads COMMITTED FILESYSTEM
// STATE after the call returns: the returned error is byte-identical with the
// removal deleted, so an error-identity assertion alone could not discriminate.
// With the ceiling deleted the padded-but-valid verdict is returned instead.
func TestCaptureAcceptanceVerdict_OversizeKeyed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdict.json")
	mustWrite(t, path, `{"verdict":"passed","notes":"`+oversizePad()+`"}`)

	var warned []string
	_, err := captureAcceptanceVerdict(agent.Result{}, path, absentPath(t, "legacy.json"),
		func(event, _ string) { warned = append(warned, event) })
	if err == nil {
		t.Fatal("expected a non-nil error for an oversize keyed verdict")
	}
	if errors.Is(err, errAcceptanceVerdictMissing) {
		t.Errorf("oversize verdict must NOT be errAcceptanceVerdictMissing, got %v", err)
	}
	if !errors.Is(err, errSidecarTooLarge) {
		t.Errorf("err = %v, want a wrapped errSidecarTooLarge", err)
	}
	if !slices.Contains(warned, "acceptance_verdict_oversize") {
		t.Errorf("expected acceptance_verdict_oversize warn, got %v", warned)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Errorf("oversize keyed verdict must be REMOVED, lstat err = %v", statErr)
	}
}

// TestCaptureAcceptanceVerdict_OversizeLegacy (E64.12 / #3106): with the keyed
// path ABSENT, a valid-but-oversize LEGACY verdict returns the same non-missing
// wrapped error, emits acceptance_verdict_oversize, and is REMOVED from disk —
// a DISTINCT removal site from the keyed branch, asserted on committed state.
func TestCaptureAcceptanceVerdict_OversizeLegacy(t *testing.T) {
	legacy := filepath.Join(t.TempDir(), "legacy.json")
	mustWrite(t, legacy, `{"verdict":"passed","notes":"`+oversizePad()+`"}`)

	var warned []string
	_, err := captureAcceptanceVerdict(agent.Result{}, absentPath(t, "keyed.json"), legacy,
		func(event, _ string) { warned = append(warned, event) })
	if err == nil {
		t.Fatal("expected a non-nil error for an oversize legacy verdict")
	}
	if errors.Is(err, errAcceptanceVerdictMissing) {
		t.Errorf("oversize legacy verdict must NOT be errAcceptanceVerdictMissing, got %v", err)
	}
	if !errors.Is(err, errSidecarTooLarge) {
		t.Errorf("err = %v, want a wrapped errSidecarTooLarge", err)
	}
	if !slices.Contains(warned, "acceptance_verdict_oversize") {
		t.Errorf("expected acceptance_verdict_oversize warn, got %v", warned)
	}
	if _, statErr := os.Lstat(legacy); !os.IsNotExist(statErr) {
		t.Errorf("oversize legacy verdict must be REMOVED, lstat err = %v", statErr)
	}
}

// TestCaptureAcceptanceVerdict_OversizeKeyedUnremovable (E64.36 / #3142): an
// oversize KEYED verdict whose parent directory denies write emits BOTH
// acceptance_verdict_oversize AND acceptance_verdict_unremovable — the second
// BESIDE the first, never instead of it — with the unremovable detail naming
// the keyed path, and the fail-closed error identities unchanged. The bad state
// is seeded BY CONSTRUCTION (mustDenyParentWrites, which self-SKIPs on a
// filesystem that does not enforce directory write permission), never by
// calling the control in the test's own setup.
func TestCaptureAcceptanceVerdict_OversizeKeyedUnremovable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdict.json")
	mustWrite(t, path, `{"verdict":"passed","notes":"`+oversizePad()+`"}`)
	mustDenyParentWrites(t, path)

	var events, details []string
	_, err := captureAcceptanceVerdict(agent.Result{}, path, absentPath(t, "legacy.json"),
		func(event, detail string) { events = append(events, event); details = append(details, detail) })
	if err == nil {
		t.Fatal("expected a non-nil error for an oversize keyed verdict")
	}
	if errors.Is(err, errAcceptanceVerdictMissing) {
		t.Errorf("oversize verdict must NOT be errAcceptanceVerdictMissing, got %v", err)
	}
	if !errors.Is(err, errSidecarTooLarge) {
		t.Errorf("err = %v, want a wrapped errSidecarTooLarge", err)
	}
	if !slices.Contains(events, "acceptance_verdict_oversize") {
		t.Errorf("expected acceptance_verdict_oversize warn, got %v", events)
	}
	if !slices.Contains(events, "acceptance_verdict_unremovable") {
		t.Errorf("a cleanup failure must be surfaced BESIDE the oversize event, got %v", events)
	}
	if !slices.ContainsFunc(details, func(d string) bool {
		return strings.Contains(d, "keyed verdict removal failed") && strings.Contains(d, path)
	}) {
		t.Errorf("expected an unremovable detail naming the keyed path %q, got %v", path, details)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Errorf("fixture invariant: the path was expected to survive, lstat err = %v", statErr)
	}
}

// TestCaptureAcceptanceVerdict_OversizeLegacyUnremovable (E64.36 / #3142): the
// LEGACY branch is a distinct removal site, so it earns its own case. With the
// keyed path ABSENT, an oversize legacy verdict whose parent denies write emits
// both events with the unremovable detail naming the LEGACY path.
func TestCaptureAcceptanceVerdict_OversizeLegacyUnremovable(t *testing.T) {
	legacy := filepath.Join(t.TempDir(), "legacy.json")
	mustWrite(t, legacy, `{"verdict":"passed","notes":"`+oversizePad()+`"}`)
	mustDenyParentWrites(t, legacy)

	var events, details []string
	_, err := captureAcceptanceVerdict(agent.Result{}, absentPath(t, "keyed.json"), legacy,
		func(event, detail string) { events = append(events, event); details = append(details, detail) })
	if err == nil {
		t.Fatal("expected a non-nil error for an oversize legacy verdict")
	}
	if errors.Is(err, errAcceptanceVerdictMissing) {
		t.Errorf("oversize legacy verdict must NOT be errAcceptanceVerdictMissing, got %v", err)
	}
	if !errors.Is(err, errSidecarTooLarge) {
		t.Errorf("err = %v, want a wrapped errSidecarTooLarge", err)
	}
	if !slices.Contains(events, "acceptance_verdict_oversize") {
		t.Errorf("expected acceptance_verdict_oversize warn, got %v", events)
	}
	if !slices.Contains(events, "acceptance_verdict_unremovable") {
		t.Errorf("a cleanup failure must be surfaced BESIDE the oversize event, got %v", events)
	}
	if !slices.ContainsFunc(details, func(d string) bool {
		return strings.Contains(d, "legacy verdict removal failed") && strings.Contains(d, legacy)
	}) {
		t.Errorf("expected an unremovable detail naming the legacy path %q, got %v", legacy, details)
	}
	if _, statErr := os.Lstat(legacy); statErr != nil {
		t.Errorf("fixture invariant: the path was expected to survive, lstat err = %v", statErr)
	}
}

// --- validateAcceptanceVerdict -------------------------------------------

func TestValidateAcceptanceVerdict_Table(t *testing.T) {
	served := []string{"AC1", "AC2"}
	cases := []struct {
		name    string
		raw     string
		served  []string
		wantErr string // substring; "" = valid
	}{
		{
			name:   "valid passed with criteria",
			raw:    `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","observed":"ok","expected":"ok","steps_taken":"GET /","expectation_basis":"criterion text","repro_handle":"curl /"}],"target_url":"http://localhost:8080","evidence_hashes":["abc"]}`,
			served: served,
		},
		{
			name:   "valid failed with failure_mode",
			raw:    `{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"AC2","result":"failed"}]}`,
			served: served,
		},
		{
			name:   "valid skipped result",
			raw:    `{"verdict":"passed","criteria":[{"id":"AC1","result":"skipped"}]}`,
			served: served,
		},
		{
			name:   "empty served set skips membership check",
			raw:    `{"verdict":"passed","criteria":[{"id":"anything","result":"passed"}]}`,
			served: nil,
		},
		{
			name:    "verdict missing",
			raw:     `{"criteria":[{"id":"AC1","result":"passed"}]}`,
			served:  served,
			wantErr: "verdict is required",
		},
		{
			name:    "bad verdict value",
			raw:     `{"verdict":"maybe"}`,
			served:  served,
			wantErr: "verdict must be passed or failed",
		},
		{
			name:    "failed without failure_mode",
			raw:     `{"verdict":"failed"}`,
			served:  served,
			wantErr: "failure_mode is required",
		},
		{
			name:    "bad failure_mode value",
			raw:     `{"verdict":"failed","failure_mode":"panic"}`,
			served:  served,
			wantErr: "failure_mode must be error or assertion_fail",
		},
		{
			name:    "failure_mode forbidden on passed",
			raw:     `{"verdict":"passed","failure_mode":"error"}`,
			served:  served,
			wantErr: "failure_mode must be omitted",
		},
		{
			name:    "criterion id missing",
			raw:     `{"verdict":"passed","criteria":[{"result":"passed"}]}`,
			served:  served,
			wantErr: "criteria[0].id is required",
		},
		{
			name:    "bad result value",
			raw:     `{"verdict":"passed","criteria":[{"id":"AC1","result":"meh"}]}`,
			served:  served,
			wantErr: "criteria[0].result must be passed/failed/skipped",
		},
		{
			name:    "criterion id not in served set",
			raw:     `{"verdict":"passed","criteria":[{"id":"AC9","result":"passed"}]}`,
			served:  served,
			wantErr: "not in the served acceptance_criteria_ids set",
		},
		{
			// a1 (#1567): a declared top-level notes overflow validates.
			name:   "top-level notes validates",
			raw:    `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}],"notes":"instance came up slowly but passed"}`,
			served: served,
		},
		{
			// a2 (#1567): an UNdeclared top-level field still fails closed
			// (the fail-closed direction is preserved — only notes is tolerated).
			name:    "undeclared top-level field still fails closed",
			raw:     `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}],"summary":"extra prose"}`,
			served:  served,
			wantErr: "could not be decoded",
		},
		{
			name:    "unknown field rejected (backend DisallowUnknownFields mirror)",
			raw:     `{"verdict":"passed","bogus":true}`,
			served:  served,
			wantErr: "could not be decoded",
		},
		{
			name:    "trailing object rejected",
			raw:     `{"verdict":"passed"}{"verdict":"failed"}`,
			served:  served,
			wantErr: "single JSON object",
		},
		{
			name:    "non-http target_url",
			raw:     `{"verdict":"passed","target_url":"ftp://x"}`,
			served:  served,
			wantErr: "target_url must be an http(s) URL",
		},
		{
			// Condition #1: a near-miss scheme a HasPrefix("http") check
			// would wrongly admit must fail closed.
			name:    "httpx target_url fails closed",
			raw:     `{"verdict":"passed","target_url":"httpx://host"}`,
			served:  served,
			wantErr: "target_url must be an http(s) URL",
		},
		{
			// Condition #1: another near-miss scheme (http+unix://).
			name:    "http+unix target_url fails closed",
			raw:     `{"verdict":"passed","target_url":"http+unix://host"}`,
			served:  served,
			wantErr: "target_url must be an http(s) URL",
		},
		{
			// Lossy evidence_hashes: an object-map value that is not a
			// string fails closed (no coercion).
			name:    "evidence_hashes map with non-string value fails closed",
			raw:     `{"verdict":"passed","evidence_hashes":{"a":123}}`,
			served:  served,
			wantErr: "object-map values must all be strings",
		},
		{
			// Lossy evidence_hashes: a nested-object map value fails closed.
			name:    "evidence_hashes map with nested value fails closed",
			raw:     `{"verdict":"passed","evidence_hashes":{"a":{"b":"c"}}}`,
			served:  served,
			wantErr: "object-map values must all be strings",
		},
		{
			// Lossy evidence_hashes: a scalar fails closed.
			name:    "evidence_hashes scalar fails closed",
			raw:     `{"verdict":"passed","evidence_hashes":"sha256:abc"}`,
			served:  served,
			wantErr: "flat array of strings or a string-valued object map",
		},
		{
			// #1574-class criteria: an object key that conflicts with the
			// element's explicit non-empty id fails closed.
			name:    "criteria object key id conflict fails closed",
			raw:     `{"verdict":"passed","criteria":{"AC1":{"id":"AC2","result":"passed"}}}`,
			served:  served,
			wantErr: "conflicts with element id",
		},
		{
			// #1574-class criteria: a keyed value that is not an object fails
			// closed (lossy coercion refused).
			name:    "criteria object non-object value fails closed",
			raw:     `{"verdict":"passed","criteria":{"AC1":"passed"}}`,
			served:  served,
			wantErr: "must be an object",
		},
		{
			// An unknown field INSIDE a criteria element still fails closed after
			// the RawMessage field-type change (the array path re-applies
			// DisallowUnknownFields the top-level decoder no longer descends into).
			name:    "criteria element unknown field fails closed",
			raw:     `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","bogus":true}]}`,
			served:  served,
			wantErr: "unknown field",
		},
		{
			// A scalar criteria fails closed.
			name:    "criteria scalar fails closed",
			raw:     `{"verdict":"passed","criteria":"nope"}`,
			served:  served,
			wantErr: "flat array or an object keyed by criterion id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateAcceptanceVerdict([]byte(tc.raw), tc.served, nil)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want valid, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestValidateAcceptanceVerdict_Coercions covers the two lossless #1574-class
// coercions: a string-valued object-map evidence_hashes collapses to a sorted
// []string, and a schemeless target_url gains an http:// prefix — each emits a
// warning through the warn seam and rewrites the returned bytes to the
// normalized shape.
func TestValidateAcceptanceVerdict_Coercions(t *testing.T) {
	t.Run("object-map evidence_hashes coerces to sorted slice", func(t *testing.T) {
		var events []string
		raw := `{"verdict":"passed","evidence_hashes":{"log":"sha256:cc","shot":"sha256:aa","trace":"sha256:bb"}}`
		out, err := validateAcceptanceVerdict([]byte(raw), nil, func(event, _ string) {
			events = append(events, event)
		})
		if err != nil {
			t.Fatalf("want valid, got %v", err)
		}
		var got acceptanceVerdict
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("normalized bytes do not decode: %v", err)
		}
		var hashes []string
		if err := json.Unmarshal(got.EvidenceHashes, &hashes); err != nil {
			t.Fatalf("evidence_hashes not an array after coercion: %s (%v)", got.EvidenceHashes, err)
		}
		want := []string{"sha256:aa", "sha256:bb", "sha256:cc"}
		if !reflect.DeepEqual(hashes, want) {
			t.Errorf("coerced evidence_hashes = %v, want sorted %v", hashes, want)
		}
		if !slices.Contains(events, "acceptance_verdict_evidence_hashes_coerced") {
			t.Errorf("missing evidence_hashes coercion warning, events = %v", events)
		}
		// The coerced bytes re-validate cleanly (idempotent — the backend twin
		// will re-run the same validate on ship).
		if _, err := validateAcceptanceVerdict(out, nil, nil); err != nil {
			t.Errorf("normalized verdict fails re-validation: %v", err)
		}
	})

	t.Run("schemeless target_url coerces to http://", func(t *testing.T) {
		var events []string
		raw := `{"verdict":"passed","target_url":"localhost:8090"}`
		out, err := validateAcceptanceVerdict([]byte(raw), nil, func(event, _ string) {
			events = append(events, event)
		})
		if err != nil {
			t.Fatalf("want valid, got %v", err)
		}
		var got acceptanceVerdict
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("normalized bytes do not decode: %v", err)
		}
		if got.TargetURL != "http://localhost:8090" {
			t.Errorf("coerced target_url = %q, want http://localhost:8090", got.TargetURL)
		}
		if !slices.Contains(events, "acceptance_verdict_target_url_coerced") {
			t.Errorf("missing target_url coercion warning, events = %v", events)
		}
	})

	t.Run("object-keyed criteria coerces to sorted flat array", func(t *testing.T) {
		var events []string
		// Keys deliberately out of sorted order (AC2 before AC1) so the sort is
		// observable; both keys are in the served set.
		raw := `{"verdict":"passed","criteria":{"AC2":{"result":"passed"},"AC1":{"result":"skipped"}}}`
		out, err := validateAcceptanceVerdict([]byte(raw), []string{"AC1", "AC2"}, func(event, _ string) {
			events = append(events, event)
		})
		if err != nil {
			t.Fatalf("want valid, got %v", err)
		}
		var got acceptanceVerdict
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("normalized bytes do not decode: %v", err)
		}
		var crits []acceptanceCriterionResult
		if err := json.Unmarshal(got.Criteria, &crits); err != nil {
			t.Fatalf("criteria not a flat array after coercion: %s (%v)", got.Criteria, err)
		}
		want := []acceptanceCriterionResult{{ID: "AC1", Result: "skipped"}, {ID: "AC2", Result: "passed"}}
		if !reflect.DeepEqual(crits, want) {
			t.Errorf("coerced criteria = %+v, want sorted-by-id %+v", crits, want)
		}
		if !slices.Contains(events, "acceptance_verdict_criteria_coerced") {
			t.Errorf("missing criteria coercion warning, events = %v", events)
		}
		// The coerced bytes re-validate cleanly (the backend twin re-runs on ship).
		if _, err := validateAcceptanceVerdict(out, []string{"AC1", "AC2"}, nil); err != nil {
			t.Errorf("normalized verdict fails re-validation: %v", err)
		}
	})

	t.Run("flat-array criteria passes through unchanged", func(t *testing.T) {
		var events []string
		raw := `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`
		out, err := validateAcceptanceVerdict([]byte(raw), []string{"AC1"}, func(event, _ string) {
			events = append(events, event)
		})
		if err != nil {
			t.Fatalf("want valid, got %v", err)
		}
		// No coercion → the original bytes are returned unchanged.
		if string(out) != raw {
			t.Errorf("flat-array criteria must return bytes unchanged:\n got %s\nwant %s", out, raw)
		}
		if len(events) != 0 {
			t.Errorf("no coercion expected, got events %v", events)
		}
	})

	t.Run("https target_url passes through with no coercion warning", func(t *testing.T) {
		var events []string
		raw := `{"verdict":"passed","target_url":"https://preview.example.test"}`
		out, err := validateAcceptanceVerdict([]byte(raw), nil, func(event, _ string) {
			events = append(events, event)
		})
		if err != nil {
			t.Fatalf("want valid, got %v", err)
		}
		// No coercion → the original bytes are returned unchanged.
		if string(out) != raw {
			t.Errorf("non-coerced verdict bytes changed:\n got %s\nwant %s", out, raw)
		}
		if len(events) != 0 {
			t.Errorf("no coercion expected, got events %v", events)
		}
	})
}

// TestAcceptanceVerdictSchema_NoDialectOrVendorKeys pins the strict-CLI
// compatibility of the hand-authored verdict schema (#1741 acceptance-side
// sibling): claude CLI 2.1.205's strict --json-schema validator resolves a
// "$schema" dialect URI (and hard-rejects unknown x-* keywords), so neither
// may appear anywhere in the constant. The plan path gets this from its
// derivation strip; this constant must hold the invariant by hand.
func TestAcceptanceVerdictSchema_NoDialectOrVendorKeys(t *testing.T) {
	var tree any
	if err := json.Unmarshal([]byte(acceptanceVerdictJSONSchema), &tree); err != nil {
		t.Fatalf("acceptanceVerdictJSONSchema does not parse: %v", err)
	}
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				if k == "$schema" || k == "$id" || strings.HasPrefix(k, "x-") {
					t.Errorf("verdict schema contains strict-CLI-rejected key %q (claude 2.1.205 --json-schema, #1741)", k)
				}
				walk(v)
			}
		case []any:
			for _, v := range n {
				walk(v)
			}
		}
	}
	walk(tree)
}

// TestAcceptanceVerdictSchema_LockstepWithValidator guards the
// three-way shape lockstep (JSON schema ↔ runner validator ↔ backend
// acceptanceBody): the schema must parse, its enums/required must match
// the rules validateAcceptanceVerdict enforces, and a maximal verdict
// exercising EVERY schema property must be validator-accepted — the
// backend validator mirrors the same rules
// (backend/internal/server/acceptance.go), so a drift in any copy
// surfaces here or in the backend's acceptance round-trip tests.
func TestAcceptanceVerdictSchema_LockstepWithValidator(t *testing.T) {
	var schema struct {
		Type                 string                     `json:"type"`
		AdditionalProperties bool                       `json:"additionalProperties"`
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(acceptanceVerdictJSONSchema), &schema); err != nil {
		t.Fatalf("acceptanceVerdictJSONSchema does not parse: %v", err)
	}
	if schema.AdditionalProperties {
		t.Error("schema must set additionalProperties:false (backend uses DisallowUnknownFields)")
	}
	if len(schema.Required) != 1 || schema.Required[0] != "verdict" {
		t.Errorf("schema required = %v, want [verdict] (the backend's only required field)", schema.Required)
	}
	wantProps := []string{"verdict", "failure_mode", "criteria", "target_url", "evidence_hashes", "notes"}
	if len(schema.Properties) != len(wantProps) {
		t.Errorf("schema has %d properties, want %d (%v)", len(schema.Properties), len(wantProps), wantProps)
	}
	for _, p := range wantProps {
		if _, ok := schema.Properties[p]; !ok {
			t.Errorf("schema missing property %q", p)
		}
	}
	var verdictProp struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(schema.Properties["verdict"], &verdictProp); err != nil ||
		len(verdictProp.Enum) != 2 || verdictProp.Enum[0] != "passed" || verdictProp.Enum[1] != "failed" {
		t.Errorf("verdict enum = %v (err %v), want [passed failed]", verdictProp.Enum, err)
	}
	var fmProp struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(schema.Properties["failure_mode"], &fmProp); err != nil ||
		len(fmProp.Enum) != 2 || fmProp.Enum[0] != "error" || fmProp.Enum[1] != "assertion_fail" {
		t.Errorf("failure_mode enum = %v (err %v), want [error assertion_fail]", fmProp.Enum, err)
	}
	var critProp struct {
		Items struct {
			AdditionalProperties bool                       `json:"additionalProperties"`
			Required             []string                   `json:"required"`
			Properties           map[string]json.RawMessage `json:"properties"`
		} `json:"items"`
	}
	if err := json.Unmarshal(schema.Properties["criteria"], &critProp); err != nil {
		t.Fatalf("criteria property does not parse: %v", err)
	}
	wantCritProps := []string{"id", "result", "undecidable_reason", "observed", "expected",
		"steps_taken", "expectation_basis", "repro_handle"}
	if len(critProp.Items.Properties) != len(wantCritProps) {
		t.Errorf("criteria item has %d properties, want %d (%v)",
			len(critProp.Items.Properties), len(wantCritProps), wantCritProps)
	}
	for _, p := range wantCritProps {
		if _, ok := critProp.Items.Properties[p]; !ok {
			t.Errorf("criteria item schema missing property %q", p)
		}
	}
	if len(critProp.Items.Required) != 2 || critProp.Items.Required[0] != "id" || critProp.Items.Required[1] != "result" {
		t.Errorf("criteria item required = %v, want [id result]", critProp.Items.Required)
	}
	// #2512: the per-criterion result enum carries undecidable; the TOP-LEVEL
	// verdict enum (asserted above) deliberately does NOT. The enum is a
	// config-shaped string constant no compiler checks, so this is the
	// done-means behavioral assertion for it.
	var resultProp struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(critProp.Items.Properties["result"], &resultProp); err != nil {
		t.Fatalf("criteria item result property does not parse: %v", err)
	}
	if want := []string{"passed", "failed", "skipped", "undecidable"}; !equalStringSlices(resultProp.Enum, want) {
		t.Errorf("criteria result enum = %v, want %v", resultProp.Enum, want)
	}

	// A maximal verdict exercising every schema property (top-level and
	// per-criterion) must pass the runner validator.
	maximal := `{
		"verdict": "failed",
		"failure_mode": "assertion_fail",
		"criteria": [{
			"id": "AC1",
			"result": "failed",
			"observed": "500 on POST /orders",
			"expected": "201 with an order id",
			"steps_taken": "POST /orders with a valid cart",
			"expectation_basis": "criterion AC1 statement",
			"repro_handle": "curl -X POST http://target/orders -d @cart.json"
		}],
		"target_url": "http://target.example.com",
		"evidence_hashes": ["deadbeef"],
		"notes": "overall the instance behaved but AC1 regressed"
	}`
	if _, err := validateAcceptanceVerdict([]byte(maximal), []string{"AC1"}, nil); err != nil {
		t.Errorf("maximal schema-shaped verdict rejected by validator: %v", err)
	}

	// #2512 lockstep: a row the SCHEMA admits (result=undecidable with an
	// undecidable_reason, under a top-level passed verdict) must also pass the
	// validator — the schema and the validator agree on the new vocabulary.
	undecidable := `{
		"verdict": "passed",
		"criteria": [{
			"id": "AC1",
			"result": "undecidable",
			"undecidable_reason": "the preview exposes no seam that distinguishes the two outcomes",
			"steps_taken": "drove POST /orders twice"
		}]
	}`
	if _, err := validateAcceptanceVerdict([]byte(undecidable), []string{"AC1"}, nil); err != nil {
		t.Errorf("schema-admitted undecidable row rejected by validator: %v", err)
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- #2512 undecidable vocabulary -----------------------------------------

// acceptanceVerdictCorpus is the shared docs/spec/acceptance-verdict-fixtures.json
// corpus, mirrored into this module's testdata by scripts/sync-schemas.
type acceptanceVerdictCorpus struct {
	Rows []struct {
		Name     string          `json:"name"`
		Body     json.RawMessage `json:"body"`
		Admitted bool            `json:"admitted"`
		Reason   string          `json:"reason"`
	} `json:"rows"`
}

func loadAcceptanceVerdictCorpus(t *testing.T) acceptanceVerdictCorpus {
	t.Helper()
	// Anchored to THIS package's SOURCE dir via the init-captured pkgSrcDir,
	// not the cwd: TestMain chdirs the whole package into a temp git repo, so a
	// cwd-relative testdata path would not resolve.
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "testdata", "acceptance-verdict-fixtures.json"))
	if err != nil {
		t.Fatalf("read acceptance verdict corpus (run scripts/sync-schemas): %v", err)
	}
	var c acceptanceVerdictCorpus
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("acceptance verdict corpus does not parse: %v", err)
	}
	if len(c.Rows) == 0 {
		t.Fatal("acceptance verdict corpus is empty")
	}
	return c
}

// TestValidateAcceptanceVerdict_Corpus runs the SHARED corpus through the
// runner's validator and asserts it admits exactly the rows marked admitted.
// Its backend twin (TestAcceptanceVerdictCorpus_BackendPartitionMatchesRunner)
// runs the SAME rows through acceptanceBody.validate. The claim the pair
// establishes is CORPUS AGREEMENT between two hand-maintained validators that
// cannot import each other — not byte-carrying, which is unimplementable across
// the module boundary (the runner module does not require the backend module,
// and validateAcceptanceVerdict is unexported in package main).
//
// The served-ids set is left EMPTY so the E31.7 membership check does not
// second-guess the corpus ids: the corpus pins the SHARED rules, and membership
// is a runner-only rule with no backend twin.
func TestValidateAcceptanceVerdict_Corpus(t *testing.T) {
	for _, row := range loadAcceptanceVerdictCorpus(t).Rows {
		t.Run(row.Name, func(t *testing.T) {
			_, err := validateAcceptanceVerdict(row.Body, nil, nil)
			if row.Admitted && err != nil {
				t.Fatalf("corpus row %q must be ADMITTED (%s) but was rejected: %v", row.Name, row.Reason, err)
			}
			if !row.Admitted && err == nil {
				t.Fatalf("corpus row %q must be REJECTED (%s) but was admitted", row.Name, row.Reason)
			}
		})
	}
}

// TestValidateAcceptanceVerdict_UndecidableReasonPresence pins BINDING
// CONDITION 1 directly at the runner validator: undecidable_reason is decided on
// field PRESENCE, never on emptiness or value. The present-and-EMPTY case is
// the one a plain-string decode silently admits, because Go's encoding/json
// cannot distinguish an absent field from a present empty one; the
// present-and-NULL cases are the ones a *string decode silently admits (#2787:
// null collapses onto nil). The null and non-string cases on an UNDECIDABLE
// row pin the raw-bytes decode: the four bytes `null` are never read as the
// text 'null', and a number is not a reason — both draw the 'must be a JSON
// string' message so the branch is distinguished from the absent one.
func TestValidateAcceptanceVerdict_UndecidableReasonPresence(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		// wantMsg, when set, must appear in the rejection so the branch that
		// fired is the named one and not a neighbour.
		wantMsg string
	}{
		{"absent-on-passed-row-accepted",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`, false, ""},
		{"present-and-EMPTY-on-passed-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","undecidable_reason":""}]}`, true, "must be omitted when result is"},
		{"present-and-non-empty-on-passed-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","undecidable_reason":"why"}]}`, true, "must be omitted when result is"},
		{"present-on-skipped-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"skipped","undecidable_reason":"why"}]}`, true, "must be omitted when result is"},
		{"present-and-NULL-on-passed-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","undecidable_reason":null}]}`, true, "must be omitted when result is"},
		{"present-and-NULL-on-failed-row-rejected",
			`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"AC1","result":"failed","undecidable_reason":null}]}`, true, "must be omitted when result is"},
		{"present-and-NULL-on-skipped-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"skipped","undecidable_reason":null}]}`, true, "must be omitted when result is"},
		{"present-non-string-on-passed-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","undecidable_reason":{}}]}`, true, "must be omitted when result is"},
		{"absent-on-undecidable-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"undecidable"}]}`, true, "is required and must be non-whitespace"},
		{"null-on-undecidable-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"undecidable","undecidable_reason":null}]}`, true, "must be a JSON string"},
		{"non-string-on-undecidable-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"undecidable","undecidable_reason":7}]}`, true, "must be a JSON string"},
		// \t and \n here are the two-character JSON ESCAPE sequences (a Go raw
		// string leaves them uninterpreted), so the decoder turns them into real
		// whitespace and the TrimSpace rule is what rejects the row. Embedding
		// LITERAL control characters instead makes the body malformed JSON —
		// encoding/json rejects it with "invalid character '\t' in string
		// literal" before the rule is ever reached, and the subtest then goes
		// green for the wrong reason, surviving deletion of the trim check.
		{"whitespace-only-on-undecidable-row-rejected",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"undecidable","undecidable_reason":"  \t\n "}]}`, true, "is required and must be non-whitespace"},
		{"non-empty-on-undecidable-row-accepted",
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"undecidable","undecidable_reason":"no seam"}]}`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateAcceptanceVerdict([]byte(tc.raw), nil, nil)
			if tc.wantErr && err == nil {
				t.Fatal("want rejection, got admitted")
			}
			if tc.wantErr && tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantMsg)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want admitted, got %v", err)
			}
		})
	}
}

// TestValidateAcceptanceVerdict_CoercedRemarshalOmitsAbsentReason is the
// byte-level pin that the object-keyed coercion's re-marshal cannot feed the
// now-strict backend twin a null (#2787). UndecidableReason is a
// json.RawMessage with omitempty: a row that carried no reason must re-emit NO
// undecidable_reason key at all (a `"undecidable_reason":null` would be
// REJECTED on ship by the backend's presence rule), and an undecidable row
// must carry its string verbatim.
func TestValidateAcceptanceVerdict_CoercedRemarshalOmitsAbsentReason(t *testing.T) {
	raw := `{"verdict":"passed","criteria":{"AC1":{"result":"passed"},"AC2":{"result":"undecidable","undecidable_reason":"no seam"}}}`
	out, err := validateAcceptanceVerdict([]byte(raw), []string{"AC1", "AC2"}, nil)
	if err != nil {
		t.Fatalf("want valid, got %v", err)
	}
	var got acceptanceVerdict
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("normalized bytes do not decode: %v", err)
	}
	crit := string(got.Criteria)
	if strings.Contains(crit, `"undecidable_reason":null`) {
		t.Fatalf("re-marshal emitted an explicit null for a reason-less row (the backend rejects it on ship): %s", crit)
	}
	if strings.Count(crit, `"undecidable_reason"`) != 1 {
		t.Fatalf("want exactly one undecidable_reason key (the undecidable row's), got: %s", crit)
	}
	if !strings.Contains(crit, `"undecidable_reason":"no seam"`) {
		t.Fatalf("undecidable row's reason not carried verbatim: %s", crit)
	}
	// The normalized bytes re-validate cleanly against this twin, the same
	// rule set the backend re-runs on ship.
	if _, err := validateAcceptanceVerdict(out, []string{"AC1", "AC2"}, nil); err != nil {
		t.Errorf("normalized verdict fails re-validation: %v", err)
	}
}

// --- redaction + evidence event -------------------------------------------

func TestRedactAcceptanceVerdict_RedactsCredential(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 36)
	raw := []byte(`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","observed":"token ` + secret + ` echoed"}]}`)
	red, hits := redactAcceptanceVerdict(raw, nil)
	if strings.Contains(string(red), secret) {
		t.Error("credential survived redaction")
	}
	if len(hits) == 0 {
		t.Error("expected at least one redaction hit")
	}
}

func TestComposeAcceptanceEvidence_Shape(t *testing.T) {
	ev := composeAcceptanceEvidence([]byte(`{"verdict":"passed"}`))
	if ev.Kind != "acceptance_evidence" {
		t.Errorf("kind = %q", ev.Kind)
	}
	var payload struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil || payload.Verdict != "passed" {
		t.Errorf("payload = %s (err %v)", ev.Payload, err)
	}
	if ev.Timestamp.IsZero() {
		t.Error("timestamp must be set")
	}
}

// --- run()-level per-failure-mode tests ------------------------------------

// acceptanceStageSetup wires the common run()-level acceptance harness:
// a real git repo as --working-dir (so worktree provisioning and the
// checkout-untouched assertions work), a fakeUploader serving an
// acceptance prompt with served criteria ids, and an overridden verdict
// fallback path so tests never touch the real shared /tmp file.
func acceptanceStageSetup(t *testing.T) (repo string, fu *fakeUploader, runArgs []string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, runGit := compileGateRepo(t)
	mustWrite(t, filepath.Join(repo, "README.md"), "hello\n")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	// Determinism (#3792): no env-carried model credential and the default
	// credential-isolation knob, so a runner host's exported key or a
	// `require` knob cannot change a row's outcome. A row expecting a
	// synthetic HOME re-pins exactly one credential after this.
	pinAcceptanceModelCredentials(t, "", "", "")

	fu = newFakeUploader(t)
	fu.promptResp = &upload.FetchedPrompt{
		StageID:               "22222222-3333-4444-5555-666666666666",
		StageType:             "acceptance",
		Prompt:                "Validate the running instance against the criteria.",
		PromptHash:            "deadbeef",
		AcceptanceCriteriaIDs: []string{"AC1", "AC2"},
	}
	withFakeUploader(t, fu)

	// Point the verdict file fallbacks (keyed dir + legacy fixed path) at
	// per-test temp paths so a stale real /tmp/fishhawk-acceptance.json can
	// never bleed into a test and the pre-spawn stale-clear never touches
	// production paths (#1777).
	origDir := acceptanceVerdictDir
	acceptanceVerdictDir = t.TempDir()
	origLegacy := legacyAcceptanceVerdictPath
	legacyAcceptanceVerdictPath = filepath.Join(t.TempDir(), "fishhawk-acceptance.json")
	t.Cleanup(func() {
		acceptanceVerdictDir = origDir
		legacyAcceptanceVerdictPath = origLegacy
	})

	runArgs = []string{
		"--run-id", acceptanceTestRunID,
		"--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change",
		"--stage", "acceptance",
		"--stage-id", acceptanceTestStageID,
		"--fetch-prompt",
		"--working-dir", repo,
		"--upload-trace",
	}
	return repo, fu, runArgs
}

// pinAcceptanceModelCredentials pins every input of the acceptance
// credential-isolation decision (#3792): the three env model credentials and
// FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION (reset to the default, auto). A
// row that needs another mode sets the knob AFTER calling this.
func pinAcceptanceModelCredentials(t *testing.T, anthropic, oauth, openai string) {
	t.Helper()
	t.Setenv(acceptenv.CodexChatGPTVar, "")
	t.Setenv("ANTHROPIC_API_KEY", anthropic)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", oauth)
	t.Setenv("OPENAI_API_KEY", openai)
	t.Setenv(acceptanceCredentialIsolationEnvVar, "")
}

// acceptanceTestRunID / acceptanceTestStageID are the fixed run/stage ids the
// acceptance run()-level harness dispatches with; the file-fallback tests build
// the run/stage-keyed verdict path from them (#1777).
const (
	acceptanceTestRunID   = "11111111-2222-3333-4444-555555555555"
	acceptanceTestStageID = "22222222-3333-4444-5555-666666666666"
)

// acceptanceKeyedVerdictPath is the run/stage-keyed verdict fallback path for the
// harness's fixed ids — the path the runner reads first (#1777).
func acceptanceKeyedVerdictPath() string {
	return acceptanceVerdictPath(acceptanceTestRunID, acceptanceTestStageID)
}

// TestRun_AcceptanceStage_ProxyStartFailure_FailsClosed: a malformed
// spec-declared egress host makes egressproxy.Start error; the stage
// fails category-C with NO agent invocation — the acceptance agent
// never runs uncontained.
func TestRun_AcceptanceStage_ProxyStartFailure_FailsClosed(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.promptResp.EgressTargetHosts = []string{"bad/host"}
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0 (never run uncontained)", invoker.callIdx)
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_egress_proxy"`) ||
		!strings.Contains(stderr.String(), `"category":"C"`) {
		t.Errorf("missing category-C acceptance_egress_proxy failure: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a proxy start failure")
	}
}

// TestRun_AcceptanceStage_VerdictMissing_CategoryB: the agent settled OK
// but produced neither StructuredOutput nor the fallback file — the
// stage demotes to category-B acceptance_verdict_missing and nothing
// ships.
func TestRun_AcceptanceStage_VerdictMissing_CategoryB(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_verdict_missing"`) {
		t.Errorf("missing acceptance_verdict_missing event: %s", out)
	}
	if !strings.Contains(out, `"category":"B"`) ||
		!strings.Contains(out, "acceptance_verdict_missing:") {
		t.Errorf("completion must be category-B with the acceptance_verdict_missing reason: %s", out)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called for a missing verdict")
	}
}

// TestRun_AcceptanceStage_VerdictInvalid_CategoryB: a structurally
// invalid verdict (failed without failure_mode) demotes to category-B
// acceptance_verdict_invalid; the invalid bytes never ship. The full
// invalid-shape matrix is TestValidateAcceptanceVerdict_Table; this
// locks the run()-level demotion wiring.
func TestRun_AcceptanceStage_VerdictInvalid_CategoryB(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(`{"verdict":"failed"}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_verdict_invalid"`) {
		t.Errorf("missing acceptance_verdict_invalid event: %s", out)
	}
	if !strings.Contains(out, `"category":"B"`) ||
		!strings.Contains(out, "acceptance_verdict_invalid:") {
		t.Errorf("completion must be category-B with the acceptance_verdict_invalid reason: %s", out)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called for an invalid verdict")
	}
}

// TestRun_AcceptanceStage_UnknownCriterionID_CategoryB: a criterion id
// outside the served acceptance_criteria_ids set fails closed at the
// runner (join-key validation), category-B.
func TestRun_AcceptanceStage_UnknownCriterionID_CategoryB(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(`{"verdict":"passed","criteria":[{"id":"AC9","result":"passed"}]}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not in the served acceptance_criteria_ids set") {
		t.Errorf("missing served-set membership failure: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called for an unknown criterion id")
	}
}

// TestRun_AcceptanceStage_FailedVerdict_ShipsAndStaysOK is the
// failed-verdict-is-not-a-runner-failure done-means test: a VALID
// verdict of failed keeps res.OK true (the validation completed —
// routing is E31.8's scope), ships the artifact, and exits 0.
func TestRun_AcceptanceStage_FailedVerdict_ShipsAndStaysOK(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK: true,
		StructuredOutput: []byte(
			`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"AC1","result":"failed","observed":"500","expected":"201"}]}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK (a failed verdict is NOT a runner failure):\n%s", got, stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("ShipAcceptance not called for a valid failed verdict")
	}
	var shipped acceptanceVerdict
	if err := json.Unmarshal(fu.gotAcceptanceArgs.Body, &shipped); err != nil {
		t.Fatalf("shipped body does not decode: %v", err)
	}
	if shipped.Verdict != "failed" || shipped.FailureMode != "assertion_fail" {
		t.Errorf("shipped verdict/failure_mode = %q/%q", shipped.Verdict, shipped.FailureMode)
	}
	if !strings.Contains(stderr.String(), `"outcome":"ok"`) {
		t.Errorf("runner_completed must report ok: %s", stderr.String())
	}
}

// TestRun_AcceptanceStage_ShipAcceptanceInvalid_CategoryB: the backend
// rejecting the verdict shape (400 acceptance_invalid →
// ErrAcceptanceInvalid) is category-B — the agent's output is bad.
func TestRun_AcceptanceStage_ShipAcceptanceInvalid_CategoryB(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.acceptanceErr = fmt.Errorf("%w: backend said no", upload.ErrAcceptanceInvalid)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_upload"`) {
		t.Errorf("missing acceptance_upload failure event: %s", out)
	}
	if !strings.Contains(out, `"category":"B"`) {
		t.Errorf("ErrAcceptanceInvalid must classify category-B: %s", out)
	}
}

// TestRun_AcceptanceStage_ShipInfraError_CategoryC: any other ship
// failure (network, 5xx-exhausted) is category-C infra.
func TestRun_AcceptanceStage_ShipInfraError_CategoryC(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.acceptanceErr = errors.New("upload: ship acceptance exhausted retries: 503")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(`{"verdict":"passed"}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_upload"`) ||
		!strings.Contains(out, `"category":"C"`) {
		t.Errorf("infra ship failure must classify category-C: %s", out)
	}
}

// TestRun_AcceptanceStage_RefusedPassthrough_LoggedAndAbsent: an
// operator (mis)declaring FISHHAWK_ACCEPTANCE_ENV_GITHUB_TOKEN is
// REFUSED by acceptenv (the deny set outranks the passthrough), the
// refusal is logged (acceptance_env_refused), and the var never reaches
// the invocation BaseEnv.
func TestRun_AcceptanceStage_RefusedPassthrough_LoggedAndAbsent(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	t.Setenv("FISHHAWK_ACCEPTANCE_ENV_GITHUB_TOKEN", "ghp_smuggled")
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(`{"verdict":"passed"}`),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_env_refused"`) ||
		!strings.Contains(stderr.String(), `GITHUB_TOKEN`) {
		t.Errorf("missing acceptance_env_refused log naming GITHUB_TOKEN: %s", stderr.String())
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			t.Errorf("refused passthrough leaked into BaseEnv: %s", kv)
		}
	}
}

// TestRun_AcceptanceStage_FileFallback_Ships is the codex path: no
// StructuredOutput (the backend ignores Invocation.JSONSchema), the
// agent wrote the verdict to the contracted fallback file instead — the
// runner picks it up and ships it.
func TestRun_AcceptanceStage_FileFallback_Ships(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true},
		onInvoke: func(_ int, _ agent.Invocation) {
			mustWrite(t, acceptanceKeyedVerdictPath(),
				`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`)
		},
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("ShipAcceptance not called on the file-fallback path")
	}
	var shipped acceptanceVerdict
	if err := json.Unmarshal(fu.gotAcceptanceArgs.Body, &shipped); err != nil || shipped.Verdict != "passed" {
		t.Errorf("shipped verdict = %+v (err %v)", shipped, err)
	}
}

// TestRun_AcceptanceStage_FileFallback_NotesShips is a4 (#1567): the
// FALLBACK FILE — the transport that bypasses --json-schema entirely, so
// no schema is in play at all — carries a top-level notes field, and the
// runner validates + ships it end-to-end. This is the exact run-f7a4b71b
// hole: on this path a benign top-level overflow field must validate
// (declared) rather than fail closed.
func TestRun_AcceptanceStage_FileFallback_NotesShips(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true},
		onInvoke: func(_ int, _ agent.Invocation) {
			mustWrite(t, acceptanceKeyedVerdictPath(),
				`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}],"notes":"preview was slow to boot but all criteria passed"}`)
		},
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK (notes on the schemaless file path must validate):\n%s", got, stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("ShipAcceptance not called on the notes-carrying file-fallback path")
	}
	var shipped acceptanceVerdict
	if err := json.Unmarshal(fu.gotAcceptanceArgs.Body, &shipped); err != nil {
		t.Fatalf("unmarshal shipped verdict: %v", err)
	}
	if shipped.Verdict != "passed" || shipped.Notes != "preview was slow to boot but all criteria passed" {
		t.Errorf("shipped verdict = %+v, want passed with notes preserved", shipped)
	}
}

// TestRun_AcceptanceStage_StaleFallbackCleared: a stale verdict left at
// the run/stage-keyed fallback path by a PRIOR attempt must be removed
// BEFORE the acceptance agent runs. Here the agent produces neither
// StructuredOutput nor a fresh file; without the pre-run clear,
// captureAcceptanceVerdict would read and ship the stale bytes. With the
// clear (#1535 fix-up, keyed by #1777) the stage instead demotes to
// category-B acceptance_verdict_missing and nothing ships.
func TestRun_AcceptanceStage_StaleFallbackCleared(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	// Simulate a stale verdict from a previous attempt at the keyed path.
	mustWrite(t, acceptanceKeyedVerdictPath(),
		`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`)
	// The agent settles OK but writes NO fresh verdict (no StructuredOutput,
	// no onInvoke file write).
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure (stale verdict must not resurrect):\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_verdict_missing"`) {
		t.Errorf("stale fallback must be cleared → acceptance_verdict_missing, got: %s", out)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not ship a prior run's stale verdict")
	}
}

// TestRun_AcceptanceStage_StaleLegacyFallbackCleared (#1777, binding condition
// 2 / condition 3): a stale verdict left at the LEGACY fixed path by a foreign
// run must ALSO be removed before the agent runs — the pre-spawn stale-clear
// covers BOTH the keyed AND the legacy path, since captureAcceptanceVerdict
// falls back to reading the legacy path. Without the legacy arm of the clear,
// an agent that produces no fresh verdict would resurrect the foreign stale
// bytes via the legacy fallback read. With it, the stage demotes to category-B
// acceptance_verdict_missing and nothing ships.
func TestRun_AcceptanceStage_StaleLegacyFallbackCleared(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	// A stale verdict from a foreign run at the LEGACY shared path.
	mustWrite(t, legacyAcceptanceVerdictPath,
		`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`)
	// The agent settles OK but writes NO fresh verdict at either path.
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure (stale legacy verdict must not resurrect):\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_verdict_missing"`) {
		t.Errorf("stale legacy fallback must be cleared → acceptance_verdict_missing, got: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not ship a foreign run's stale legacy verdict")
	}
	// The stale-clear removed the legacy file before spawn.
	if _, statErr := os.Stat(legacyAcceptanceVerdictPath); !os.IsNotExist(statErr) {
		t.Errorf("legacy verdict path should have been cleared, stat err = %v", statErr)
	}
}

// TestRun_AcceptanceStage_LegacyFallbackRead (#1777, binding condition 1): the
// acceptance prompt still names the legacy fixed path, so an agent that writes
// its verdict there (keyed path absent) must be read via the legacy fallback and
// shipped — never stranded in verdict-missing. An acceptance_verdict_legacy_path
// deprecation event is emitted.
func TestRun_AcceptanceStage_LegacyFallbackRead(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true},
		onInvoke: func(_ int, _ agent.Invocation) {
			// Agent writes ONLY the legacy path (keyed path stays absent).
			mustWrite(t, legacyAcceptanceVerdictPath,
				`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`)
		},
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK (legacy-path verdict must ship):\n%s", got, stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("ShipAcceptance not called on the legacy-fallback path")
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_verdict_legacy_path"`) {
		t.Errorf("expected acceptance_verdict_legacy_path deprecation event, got: %s", stderr.String())
	}
}

// TestRun_AcceptanceStage_RedactionInShipAndBundle is the redaction
// done-means test: a credential-shaped string in criteria[].observed is
// redacted in BOTH the shipped body bytes and the acceptance_evidence
// event payload of BOTH bundle variants.
func TestRun_AcceptanceStage_RedactionInShipAndBundle(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	secret := "ghp_" + strings.Repeat("b", 36)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{
		OK: true,
		StructuredOutput: []byte(
			`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","observed":"instance echoed ` + secret + `"}]}`),
	}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("ShipAcceptance not called")
	}
	if strings.Contains(string(fu.gotAcceptanceArgs.Body), secret) {
		t.Error("credential survived into the shipped acceptance body")
	}
	if !strings.Contains(string(fu.gotAcceptanceArgs.Body), "[REDACTED:") {
		t.Error("shipped body carries no redaction marker")
	}
	// Both uploaded bundle variants must carry the redacted evidence.
	if len(fu.gotShipCalls) != 2 {
		t.Fatalf("ShipTrace calls = %d, want 2 (raw + redacted)", len(fu.gotShipCalls))
	}
	for _, call := range fu.gotShipCalls {
		plain, err := gunzip(call.Bundle)
		if err != nil {
			t.Fatalf("gunzip %s bundle: %v", call.Variant, err)
		}
		if !strings.Contains(string(plain), "acceptance_evidence") {
			t.Errorf("%s bundle missing acceptance_evidence event", call.Variant)
		}
		if strings.Contains(string(plain), secret) {
			t.Errorf("credential survived into the %s bundle", call.Variant)
		}
	}
}

// --- E72.11 / #3447: acceptance verdict bound + 413 re-bound at the ship site

// oversizedAcceptanceVerdict builds a served-criteria-valid verdict whose two
// rows carry ~perField bytes of prose each with a sentinel buried in the MIDDLE
// of every prose field, so an elided ship body loses the sentinel while the
// trace bundle's full acceptance_evidence event keeps it.
func oversizedAcceptanceVerdict(t *testing.T, perField int, sentinel string) []byte {
	t.Helper()
	prose := func(i int) string {
		half := strings.Repeat("observed the preview answer correctly. ", perField/2/40+1)
		return half + sentinel + fmt.Sprintf("-%d ", i) + half
	}
	body, err := json.Marshal(map[string]any{
		"verdict": "passed",
		"criteria": []map[string]any{
			{"id": "AC1", "result": "passed", "observed": prose(1), "expected": prose(2), "steps_taken": prose(3)},
			{"id": "AC2", "result": "undecidable", "undecidable_reason": prose(4), "observed": prose(5)},
		},
		"notes": prose(6),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestRun_AcceptanceStage_OversizedVerdict_ShipsBounded: a verdict over the
// 256 KiB mirror cap ships BOUNDED (acceptance_verdict_bounded logged, body
// under the cap, ids/results intact, sentinels elided) while the trace
// bundle's acceptance_evidence event still carries the FULL verdict.
func TestRun_AcceptanceStage_OversizedVerdict_ShipsBounded(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	const sentinel = "MIDDLE-SENTINEL-ELIDED"
	verdict := oversizedAcceptanceVerdict(t, 96*1024, sentinel)
	if len(verdict) <= upload.MaxAcceptanceVerdictBytes {
		t.Fatalf("fixture must exceed the cap: %d", len(verdict))
	}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: verdict}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_verdict_bounded"`) || !strings.Contains(out, `"attempt":1`) || !strings.Contains(out, `"fits":true`) {
		t.Errorf("missing acceptance_verdict_bounded attempt-1 event: %s", out)
	}
	if strings.Contains(out, `"event":"acceptance_verdict_unshipped"`) {
		t.Errorf("a bounded ship that succeeded must not log acceptance_verdict_unshipped: %s", out)
	}
	if len(fu.acceptanceBodies) != 1 {
		t.Fatalf("ShipAcceptance calls = %d, want 1", len(fu.acceptanceBodies))
	}
	shipped := fu.acceptanceBodies[0]
	if len(shipped) > upload.MaxAcceptanceVerdictBytes {
		t.Errorf("shipped body = %d bytes, over the %d cap", len(shipped), upload.MaxAcceptanceVerdictBytes)
	}
	if bytes.Contains(shipped, []byte(sentinel)) {
		t.Error("shipped body still carries the mid-field sentinel — prose was not elided")
	}
	var sb struct {
		Verdict  string              `json:"verdict"`
		Criteria []map[string]string `json:"criteria"`
	}
	if err := json.Unmarshal(shipped, &sb); err != nil {
		t.Fatalf("shipped body not JSON: %v", err)
	}
	if sb.Verdict != "passed" || len(sb.Criteria) != 2 || sb.Criteria[0]["id"] != "AC1" || sb.Criteria[1]["result"] != "undecidable" {
		t.Errorf("structural fields changed: %+v", sb)
	}
	if strings.TrimSpace(sb.Criteria[1]["undecidable_reason"]) == "" {
		t.Error("undecidable_reason elided to whitespace")
	}
	// The trace bundle keeps the FULL verdict on acceptance_evidence.
	if len(fu.gotShipCalls) != 2 {
		t.Fatalf("ShipTrace calls = %d, want 2", len(fu.gotShipCalls))
	}
	for _, call := range fu.gotShipCalls {
		plain, err := gunzip(call.Bundle)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(plain, []byte("acceptance_evidence")) || !bytes.Contains(plain, []byte(sentinel+"-1 ")) {
			t.Errorf("%s bundle's acceptance_evidence lost the full verdict", call.Variant)
		}
	}
}

// TestRun_AcceptanceStage_UnderCapVerdict_ShipsByteIdentical: the common case
// is untouched — no bounded event, and the shipped bytes are exactly the
// validated + redacted verdict. The expected bytes are computed INDEPENDENTLY
// of the ship (validateAcceptanceVerdict + redactAcceptanceVerdict over the
// canned verdict with the fixture's served ids AC1/AC2 and an empty replay set
// — the setup loads no corpus, so InjectReplay never runs), so the assertion
// is against an oracle the ship site cannot influence rather than a re-bound
// of the shipped capture compared with itself (E72.12 / #3458). The trace
// bundle's acceptance_evidence payload is NOT a byte-safe oracle: encoding/json
// compacts json.RawMessage on Marshal. Counterfactual: make the ship site alter
// the bytes (ship a re-bound body from a tiny cap) → RED on bytes.Equal.
func TestRun_AcceptanceStage_UnderCapVerdict_ShipsByteIdentical(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	verdict := []byte(`{"verdict":"passed",  "criteria":[{"id":"AC1","result":"passed","observed":"a <b> & c"}],"notes":"n"}`)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: verdict}})

	// Independent oracle, computed BEFORE run(): the same pure pipeline the
	// runner applies, over the same inputs the fixture serves.
	coerced, err := validateAcceptanceVerdict(verdict,
		acceptanceServedVerdictIDs([]string{"AC1", "AC2"}, scenario.ReplaySet{}), func(string, string) {})
	if err != nil {
		t.Fatalf("oracle validate: %v", err)
	}
	expected, _ := redactAcceptanceVerdict(coerced, nil)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if strings.Contains(stderr.String(), "acceptance_verdict_bounded") {
		t.Errorf("under-cap verdict must not log acceptance_verdict_bounded: %s", stderr.String())
	}
	if len(fu.acceptanceBodies) != 1 {
		t.Fatalf("ShipAcceptance calls = %d, want 1", len(fu.acceptanceBodies))
	}
	shipped := fu.acceptanceBodies[0]
	if !bytes.Equal(shipped, expected) {
		t.Fatalf("shipped body differs from the independently computed validated+redacted verdict:\n got: %s\nwant: %s", shipped, expected)
	}
	var v struct {
		Criteria []map[string]string `json:"criteria"`
		Notes    string              `json:"notes"`
	}
	if err := json.Unmarshal(shipped, &v); err != nil || v.Notes != "n" || v.Criteria[0]["observed"] != "a <b> & c" {
		t.Fatalf("shipped body altered: %s (%v)", shipped, err)
	}
}

// TestRun_AcceptanceStage_413ThenRebound_Succeeds: the backend declares a
// SMALLER limit than the runner's mirror (a skewed older backend). The first
// ship is refused 413 with limit_bytes; the site re-bounds ONCE to that limit
// and the second ship lands — exit OK, two ShipAcceptance calls, the second
// under the declared limit, attempt:2 bounded event, no unshipped event.
func TestRun_AcceptanceStage_413ThenRebound_Succeeds(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	// Below what the first 2 KiB-per-field pass yields (~12 KiB for six
	// prose fields) so the first ship is genuinely refused.
	const declared = 8 * 1024
	fu.acceptanceLimitBytes = declared
	verdict := oversizedAcceptanceVerdict(t, 96*1024, "MIDDLE-SENTINEL")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: verdict}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if len(fu.acceptanceBodies) != 2 {
		t.Fatalf("ShipAcceptance calls = %d, want 2 (413 then re-bound)", len(fu.acceptanceBodies))
	}
	if len(fu.acceptanceBodies[0]) <= declared {
		t.Errorf("first ship = %d bytes, should have exceeded the declared %d", len(fu.acceptanceBodies[0]), declared)
	}
	if len(fu.acceptanceBodies[1]) > declared {
		t.Errorf("re-bound ship = %d bytes, over the declared %d", len(fu.acceptanceBodies[1]), declared)
	}
	if !strings.Contains(out, `"event":"acceptance_verdict_bounded"`) || !strings.Contains(out, `"attempt":2`) {
		t.Errorf("missing attempt-2 bounded event: %s", out)
	}
	if strings.Contains(out, "acceptance_verdict_unshipped") || !strings.Contains(out, `"event":"acceptance_shipped"`) {
		t.Errorf("re-bound ship must land as acceptance_shipped: %s", out)
	}
}

// TestRun_AcceptanceStage_UnfittableLimit_CategoryC_Unshipped: the declared
// limit is below what even the floor of the ladder can reach; the re-bound
// ship is refused 413 again → category-C, the NAMED acceptance_verdict_unshipped
// event (body/limit bytes) precedes runner_failed acceptance_upload, and no
// third ship is attempted.
func TestRun_AcceptanceStage_UnfittableLimit_CategoryC_Unshipped(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.acceptanceLimitBytes = 512
	verdict := oversizedAcceptanceVerdict(t, 96*1024, "MIDDLE-SENTINEL")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: verdict}})

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if len(fu.acceptanceBodies) != 2 {
		t.Fatalf("ShipAcceptance calls = %d, want exactly 2 (one re-bound, never a third)", len(fu.acceptanceBodies))
	}
	unshipped := strings.Index(out, `"event":"acceptance_verdict_unshipped"`)
	failed := strings.Index(out, `"reason":"acceptance_upload"`)
	if unshipped < 0 || failed < 0 || unshipped > failed {
		t.Fatalf("want acceptance_verdict_unshipped BEFORE runner_failed acceptance_upload: %s", out)
	}
	if !strings.Contains(out, `"limit_bytes":512`) || !strings.Contains(out, `"body_bytes":`) {
		t.Errorf("unshipped event must carry body_bytes + limit_bytes: %s", out)
	}
	if !strings.Contains(out, `"category":"C"`) {
		t.Errorf("persistent 413 must stay category-C: %s", out)
	}
}

// TestRun_AcceptanceStage_413WithoutLimit_NoRebound: a 413 from a backend
// that declares NO limit_bytes (0) is not re-bounded — a second attempt could
// not change the answer — so exactly ONE ship happens, the stage fails
// category-C and the unshipped event reports limit_bytes 0.
func TestRun_AcceptanceStage_413WithoutLimit_NoRebound(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.acceptanceErr = &upload.AcceptanceBodyTooLargeError{LimitBytes: 0, Detail: "too big"}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if len(fu.acceptanceBodies) != 1 {
		t.Fatalf("ShipAcceptance calls = %d, want 1 (no declared limit → no re-bound)", len(fu.acceptanceBodies))
	}
	if !strings.Contains(out, `"event":"acceptance_verdict_unshipped"`) || !strings.Contains(out, `"limit_bytes":0`) ||
		!strings.Contains(out, `"reason":"acceptance_upload"`) || !strings.Contains(out, `"category":"C"`) {
		t.Errorf("want unshipped(limit 0) + acceptance_upload category-C: %s", out)
	}
}

// TestRun_AcceptanceStage_413LimitAlreadyMet_NoRebound: a 413 whose declared
// limit the shipped body ALREADY satisfies (a backend refusing for some other
// reason under the 413 code) is not re-bounded either — the bound would be a
// no-op and the re-ship a wasted identical request. One ship, category-C,
// named unshipped event.
func TestRun_AcceptanceStage_413LimitAlreadyMet_NoRebound(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.acceptanceErr = &upload.AcceptanceBodyTooLargeError{LimitBytes: 1 << 20, Detail: "refused"}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if len(fu.acceptanceBodies) != 1 {
		t.Fatalf("ShipAcceptance calls = %d, want 1 (limit already met → no re-bound)", len(fu.acceptanceBodies))
	}
	if out := stderr.String(); !strings.Contains(out, `"event":"acceptance_verdict_unshipped"`) || !strings.Contains(out, `"category":"C"`) {
		t.Errorf("want unshipped + category-C: %s", out)
	}
}

// --- E31.18 / #1569: pre-spawn target-identity gate wiring ------------------

// passedVerdict is a criteria-valid canned StructuredOutput for gate tests
// that reach the agent (acceptanceStageSetup serves AC1/AC2).
const passedVerdict = `{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"}]}`

// TestRun_AcceptanceStage_TargetStale_FailsPreSpawn: the declared target
// answers with a git_sha that is not the expected merge-candidate head —
// the stage fails category-C acceptance_target_stale BEFORE any agent
// spawn, with expected-vs-got in the detail.
func TestRun_AcceptanceStage_TargetStale_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"0000000"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_target_stale"`) ||
		!strings.Contains(out, `"category":"C"`) {
		t.Errorf("missing category-C acceptance_target_stale failure: %s", out)
	}
	if !strings.Contains(out, testExpectedSHA) || !strings.Contains(out, "0000000") {
		t.Errorf("failure detail must carry expected vs got: %s", out)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0 (stale target must never be validated)", invoker.callIdx)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a stale-target failure")
	}
}

// TestRun_AcceptanceStage_TargetUnreachable_FailsPreSpawn: nothing answers
// at the declared target on either scheme — category-C
// acceptance_target_unreachable, no spawn.
func TestRun_AcceptanceStage_TargetUnreachable_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.promptResp.EgressTargetHosts = []string{closedPortHost(t)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_target_unreachable"`) ||
		!strings.Contains(stderr.String(), `"category":"C"`) {
		t.Errorf("missing category-C acceptance_target_unreachable failure: %s", stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_ProvisionFailure_FailsPreSpawn: the operator's
// preview provision hook exits non-zero — category-C
// acceptance_preview_provision_failed carrying the exit state and output
// tail, no spawn.
func TestRun_AcceptanceStage_ProvisionFailure_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.promptResp.EgressTargetHosts = []string{closedPortHost(t)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	t.Setenv(previewCmdEnv, "echo provision-broke; exit 7")
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_preview_provision_failed"`) ||
		!strings.Contains(out, `"category":"C"`) {
		t.Errorf("missing category-C acceptance_preview_provision_failed failure: %s", out)
	}
	if !strings.Contains(out, "exit status 7") || !strings.Contains(out, "provision-broke") {
		t.Errorf("detail must carry exit code and output tail: %s", out)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_PostProvisionFailure_TeardownRuns (binding
// approval condition 2): a failure AFTER a successful provision — here a
// stale-target gate failure — must still run the preview teardown before
// the stage failure returns, so no preview instance is left behind.
func TestRun_AcceptanceStage_PostProvisionFailure_TeardownRuns(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"0000000"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewCmdEnv, "true")
	t.Setenv(previewTeardownCmdEnv, "echo torn > "+marker)
	t.Setenv(previewReadyTimeoutSecsEnv, "1")
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_target_stale"`) {
		t.Errorf("missing acceptance_target_stale failure: %s", stderr.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("teardown must run on a post-provision gate failure (no preview left behind): %v", err)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_ReadinessTimeout_TeardownRuns (binding approval
// condition 2, second enumerated path): provision succeeds but the preview
// never becomes ready — the stage fails category-C and the teardown still
// runs before the failure returns.
func TestRun_AcceptanceStage_ReadinessTimeout_TeardownRuns(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.promptResp.EgressTargetHosts = []string{closedPortHost(t)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewCmdEnv, "true")
	t.Setenv(previewTeardownCmdEnv, "echo torn > "+marker)
	t.Setenv(previewReadyTimeoutSecsEnv, "1")
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_target_unreachable"`) ||
		!strings.Contains(out, "not ready within") {
		t.Errorf("missing not-ready acceptance_target_unreachable failure: %s", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("teardown must run on a readiness timeout (no preview left behind): %v", err)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_TargetUnverifiable_WarnsAndSpawns: the target is
// reachable but exposes no git_sha build identifier — the gate warns
// acceptance_target_unverified and the agent still spawns (mixed-version
// compat posture).
func TestRun_AcceptanceStage_TargetUnverifiable_WarnsAndSpawns(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"status":"ok"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_target_unverified"`) {
		t.Errorf("missing acceptance_target_unverified warn: %s", stderr.String())
	}
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1 (unverifiable proceeds)", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_NoTargetHosts_SkipsProbe: a spec with no
// declared egress target hosts preserves the existing behavior — no
// probe, no gate events, agent spawns.
func TestRun_AcceptanceStage_NoTargetHosts_SkipsProbe(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA // expectation without hosts
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if strings.Contains(stderr.String(), "acceptance_target_") {
		t.Errorf("no-hosts stage must skip the probe entirely: %s", stderr.String())
	}
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_TargetVerified_SpawnsAndTearsDownAfterVerdict:
// the happy path — the target serves the expected head SHA, the gate logs
// acceptance_target_verified, the agent runs, the verdict ships, and the
// teardown has run by the time run() returns. WHEN it runs relative to the
// terminal egress (#4308: after the agent, before the trace/verdict ship) is
// pinned by TestRun_AcceptanceStage_TeardownCompletesBeforeTerminalEgress.
func TestRun_AcceptanceStage_TargetVerified_SpawnsAndTearsDownAfterVerdict(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewTeardownCmdEnv, "echo torn > "+marker)
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_target_verified"`) ||
		!strings.Contains(stderr.String(), `"git_sha":"abc1234"`) {
		t.Errorf("missing acceptance_target_verified{git_sha}: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("verdict must ship on the verified path")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("teardown must have run by stage end: %v", err)
	}
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1", invoker.callIdx)
	}
}

// --- #4308: the preview teardown completes before the first terminal egress --

// tornLines counts the `torn` lines a `echo torn >> marker` teardown appended:
// 0 when the marker is absent.
func tornLines(t *testing.T, marker string) int {
	t.Helper()
	b, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("read teardown marker: %v", err)
	}
	return strings.Count(string(b), "torn\n")
}

// markerAtShip installs a beforeShip hook recording, per terminal egress call,
// whether the teardown marker existed at that instant ("trace:true", ...).
func markerAtShip(fu *fakeUploader, marker string) *[]string {
	seen := &[]string{}
	fu.beforeShip = func(kind string) {
		_, err := os.Stat(marker)
		*seen = append(*seen, fmt.Sprintf("%s:%t", kind, err == nil))
	}
	return seen
}

// releasedOutcome returns the outcome of the acceptance_preview_released
// runner-log event, or "" when it was not logged.
func releasedOutcome(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, `"event":"`+acceptanceEventPreviewReleased+`"`) {
			continue
		}
		var ev struct {
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &ev) == nil {
			return ev.Outcome
		}
	}
	return ""
}

// TestRun_AcceptanceStage_TeardownCompletesBeforeTerminalEgress (#4308): on the
// verified-target happy path the preview teardown has COMPLETED by the instant
// of the first trace ship and of the verdict ship — either can settle the stage
// and free the shared local-acceptance slot, so the next acceptance's provision
// must find the shared preview path already clean. With only the deferred
// teardown the marker is absent at both ship calls.
func TestRun_AcceptanceStage_TeardownCompletesBeforeTerminalEgress(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewTeardownCmdEnv, "echo torn >> "+marker)
	seen := markerAtShip(fu, marker)
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if len(*seen) == 0 || (*seen)[0] != "trace:true" {
		t.Errorf("teardown must complete before the FIRST trace ship; ship calls saw marker: %v", *seen)
	}
	if !slices.Contains(*seen, "acceptance:true") || slices.Contains(*seen, "acceptance:false") {
		t.Errorf("teardown must complete before the verdict ship; ship calls saw marker: %v", *seen)
	}
	if o := releasedOutcome(stderr.String()); o != previewReleaseOK {
		t.Errorf("acceptance_preview_released outcome = %q, want %q:\n%s", o, previewReleaseOK, stderr.String())
	}
}

// TestRun_AcceptanceStage_AgentFailure_TeardownCompletesBeforeTraceShip
// (#4308): on an agent failure the trace upload ALONE settles the stage (its
// agent_failed manifest), so the release must precede it, not just the
// verdict ship.
func TestRun_AcceptanceStage_AgentFailure_TeardownCompletesBeforeTraceShip(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewTeardownCmdEnv, "echo torn >> "+marker)
	seen := markerAtShip(fu, marker)
	invoker := &fakeInvoker{canned: agent.Result{
		OK:              false,
		FailureCategory: "A",
		FailureReason:   "agent crashed",
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if len(fu.gotShipCalls) == 0 {
		t.Fatalf("the trace must still ship on an agent failure:\n%s", stderr.String())
	}
	if len(*seen) == 0 || (*seen)[0] != "trace:true" {
		t.Errorf("teardown must complete before the trace ship that settles the failed stage; ship calls saw marker: %v", *seen)
	}
	if o := releasedOutcome(stderr.String()); o != previewReleaseOK {
		t.Errorf("acceptance_preview_released outcome = %q, want %q:\n%s", o, previewReleaseOK, stderr.String())
	}
}

// TestRun_AcceptanceStage_TeardownRunsExactlyOnce (#4308): the synchronous
// release plus the retained deferred fallback fork the teardown command ONCE —
// the closure is idempotent.
func TestRun_AcceptanceStage_TeardownRunsExactlyOnce(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewTeardownCmdEnv, "echo torn >> "+marker)
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if n := tornLines(t, marker); n != 1 {
		t.Errorf("teardown ran %d times, want exactly 1 (explicit release + deferred fallback must not double-fork)", n)
	}
}

// shrinkPreviewWaitDelay sets previewCommandWaitDelay for one test, restored
// on cleanup (run() tests are never parallel: they t.Setenv).
func shrinkPreviewWaitDelay(t *testing.T, d time.Duration) {
	t.Helper()
	orig := previewCommandWaitDelay
	previewCommandWaitDelay = d
	t.Cleanup(func() { previewCommandWaitDelay = orig })
}

// sleeperPid reads the pid a teardown fixture wrote with `echo $! > file`, and
// registers a cleanup SIGKILL so a surviving sleeper never outlives the test.
func sleeperPid(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("teardown fixture wrote no sleeper pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad sleeper pid %q: %v", b, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// TestRun_AcceptanceStage_TeardownPipeHolder_BoundedByWaitDelay (#4308 C1): the
// teardown now gates the verdict, so a teardown that exits but leaves a
// backgrounded grandchild holding its output pipe must NOT hold the release
// until that grandchild exits. WaitDelay closes the pipe: the release returns
// within timeout+WaitDelay (outcome failed — the hook left a pipe holder), and
// the verdict still ships. Without WaitDelay the release blocks for the
// sleeper's whole lifetime.
func TestRun_AcceptanceStage_TeardownPipeHolder_BoundedByWaitDelay(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	waitDelay := scaledD(300 * time.Millisecond)
	timeout := scaledD(5 * time.Second)
	sleeper := scaledD(30 * time.Second)
	shrinkPreviewWaitDelay(t, waitDelay)
	t.Setenv(previewProvisionTimeoutSecsEnv, strconv.Itoa(int(timeout/time.Second)))
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "sleeper.pid")
	t.Setenv(previewTeardownCmdEnv, fmt.Sprintf("sleep %d & echo $! > %s; echo torn",
		int(sleeper/time.Second), pidFile))
	var agentDone, traceAt time.Time
	fu.beforeShip = func(kind string) {
		if kind == "trace" && traceAt.IsZero() {
			traceAt = time.Now()
		}
	}
	invoker := &fakeInvoker{
		canned:   agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)},
		onInvoke: func(int, agent.Invocation) { agentDone = time.Now() },
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	sleeperPid(t, pidFile)
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("the verdict must still ship after a pipe-holding teardown")
	}
	if agentDone.IsZero() || traceAt.IsZero() {
		t.Fatalf("missing stamps (agentDone=%v traceAt=%v)", agentDone, traceAt)
	}
	if el, bound := traceAt.Sub(agentDone), timeout+waitDelay; el >= bound {
		t.Errorf("release held the trace ship %s after the agent exited, want < timeout+WaitDelay = %s (sleeper lives %s)", el, bound, sleeper)
	}
	if o := releasedOutcome(stderr.String()); o != previewReleaseFailed {
		t.Errorf("acceptance_preview_released outcome = %q, want %q (hook left a pipe holder):\n%s", o, previewReleaseFailed, stderr.String())
	}
}

// TestRun_AcceptanceStage_TeardownWedged_GroupKilledAtTimeout (#4308 C1): a
// teardown that never exits (it waits on a backgrounded sleeper) is SIGKILLed
// as a PROCESS GROUP at its timeout — the sleeper grandchild dies with the
// shell, the release returns within timeout+WaitDelay with outcome timed_out,
// and the verdict still ships. Killing only the shell would leave the sleeper
// alive.
func TestRun_AcceptanceStage_TeardownWedged_GroupKilledAtTimeout(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	waitDelay := scaledD(300 * time.Millisecond)
	timeout := scaledD(1 * time.Second)
	sleeper := scaledD(30 * time.Second)
	shrinkPreviewWaitDelay(t, waitDelay)
	t.Setenv(previewProvisionTimeoutSecsEnv, strconv.Itoa(int(timeout/time.Second)))
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "sleeper.pid")
	t.Setenv(previewTeardownCmdEnv, fmt.Sprintf("sleep %d & echo $! > %s; wait",
		int(sleeper/time.Second), pidFile))
	var agentDone, traceAt time.Time
	fu.beforeShip = func(kind string) {
		if kind == "trace" && traceAt.IsZero() {
			traceAt = time.Now()
		}
	}
	invoker := &fakeInvoker{
		canned:   agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)},
		onInvoke: func(int, agent.Invocation) { agentDone = time.Now() },
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	pid := sleeperPid(t, pidFile)
	if fu.gotAcceptanceArgs == nil {
		t.Fatal("the verdict must still ship after a timed-out teardown")
	}
	if el, bound := traceAt.Sub(agentDone), timeout+waitDelay+scaledD(2*time.Second); el >= bound {
		t.Errorf("release held the trace ship %s after the agent exited, want < %s", el, bound)
	}
	if o := releasedOutcome(stderr.String()); o != previewReleaseTimedOut {
		t.Errorf("acceptance_preview_released outcome = %q, want %q:\n%s", o, previewReleaseTimedOut, stderr.String())
	}
	// The sleeper shares the hook's process group: the group SIGKILL must
	// have reached it. Poll briefly — a killed orphan is reaped by init
	// asynchronously and answers kill(pid, 0) until it is.
	deadline := time.Now().Add(scaledD(3 * time.Second))
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("sleeper grandchild %d still alive after the teardown timed out: the process group was not killed", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRun_AcceptanceStage_PreviewEnvExcludedFromAgent: the
// FISHHAWK_ACCEPTANCE_PREVIEW_* variables are runner-process config —
// acceptenv's default-deny allow-list must drop them from the agent
// invocation env by omission (no acceptenv change was needed for #1569).
func TestRun_AcceptanceStage_PreviewEnvExcludedFromAgent(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	t.Setenv(previewCmdEnv, "true")
	t.Setenv(previewTeardownCmdEnv, "true")
	t.Setenv(previewProvisionTimeoutSecsEnv, "30")
	t.Setenv(previewReadyTimeoutSecsEnv, "5")
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, "FISHHAWK_ACCEPTANCE_PREVIEW") {
			t.Errorf("preview config leaked into the agent env: %s", kv)
		}
	}
}

// TestAcceptenv_ExcludesPreviewVars pins the exclusion at the acceptenv
// layer directly: every FISHHAWK_ACCEPTANCE_PREVIEW_* knob is dropped by
// the default-deny allow-list (they carry no passthrough prefix).
func TestAcceptenv_ExcludesPreviewVars(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		previewCmdEnv + "=scripts/dev preview",
		previewTeardownCmdEnv + "=scripts/dev preview-down",
		previewProvisionTimeoutSecsEnv + "=300",
		previewReadyTimeoutSecsEnv + "=60",
		acceptanceNetSandboxEnvVar + "=off",
		// The named-provisioner registry (#3796) is runner-process config
		// too, dropped by the same omission.
		provisionerRegistryVar("dev_preview", provisionerCmdSuffix) + "=scripts/dev preview",
		provisionerRegistryVar("dev_preview", provisionerTeardownCmdSuffix) + "=scripts/dev preview-down",
		provisionerRegistryVar("dev_preview", provisionerTimeoutSecsSuffix) + "=300",
		provisionerRegistryVar("dev_preview", provisionerReadyTimeoutSecsSuffix) + "=60",
	}
	env, refused := acceptenv.Env(base, "http://127.0.0.1:9")
	if len(refused) != 0 {
		t.Errorf("refused = %v, want none (excluded by omission, not by deny)", refused)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "FISHHAWK_ACCEPTANCE_PREVIEW") {
			t.Errorf("preview var survived acceptenv: %s", kv)
		}
		if strings.HasPrefix(kv, provisionerRegistryPrefix) {
			t.Errorf("provisioner registry var survived acceptenv: %s", kv)
		}
		// The net-sandbox policy var is runner-process config too (#3393):
		// it must never reach the sandboxed agent, where a nested process
		// could read it to learn the kill switch exists.
		if strings.HasPrefix(kv, acceptanceNetSandboxEnvVar+"=") {
			t.Errorf("net-sandbox policy var survived acceptenv: %s", kv)
		}
	}
}

// --- Named-provisioner registry (ADR-086 decision 4 / #3796) ----------------

// gateEventLine returns the single runner-log line carrying event, failing the
// test when none is present.
func gateEventLine(t *testing.T, out, event string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"event":"`+event+`"`) {
			return line
		}
	}
	t.Fatalf("no %s event in the runner log:\n%s", event, out)
	return ""
}

// assertProvisionerResolved decodes the acceptance_provisioner_resolved event
// and pins its provisioner name and source.
func assertProvisionerResolved(t *testing.T, out, provisioner, source string) string {
	t.Helper()
	line := gateEventLine(t, out, acceptanceEventProvisionerResolved)
	var ev struct {
		Provisioner string `json:"provisioner"`
		Source      string `json:"source"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("decode %s: %v: %s", acceptanceEventProvisionerResolved, err, line)
	}
	if ev.Provisioner != provisioner || ev.Source != source {
		t.Errorf("resolved = {provisioner %q, source %q}, want {%q, %q}: %s",
			ev.Provisioner, ev.Source, provisioner, source, line)
	}
	return line
}

// setProvisioner registers one FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME><suffix>
// variable for the test's duration.
func setProvisioner(t *testing.T, name, suffix, value string) {
	t.Helper()
	t.Setenv(provisionerRegistryVar(name, suffix), value)
}

// clearLegacyPreviewEnv pins the legacy FISHHAWK_ACCEPTANCE_PREVIEW_* knobs
// empty so a runner host's exported value cannot change a row's outcome.
func clearLegacyPreviewEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{previewCmdEnv, previewTeardownCmdEnv, previewProvisionTimeoutSecsEnv, previewReadyTimeoutSecsEnv} {
		t.Setenv(name, "")
	}
}

// TestPreviewGateConfigFor pins the pure resolution table (#3796): a declared
// name reads ONLY its registry, `none` reads nothing, an undeclared stage
// keeps the legacy values, and an unregistered, malformed or reserved-suffix
// name sets unregisteredVar — the malformed and reserved-suffix rows register
// exactly the variable the name would select, so only the name check refuses
// them.
func TestPreviewGateConfigFor(t *testing.T) {
	legacy := map[string]string{
		previewCmdEnv:                  "legacy-provision",
		previewTeardownCmdEnv:          "legacy-teardown",
		previewProvisionTimeoutSecsEnv: "11",
		previewReadyTimeoutSecsEnv:     "12",
	}
	sandbox := map[string]string{
		"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD":                "sandbox-provision",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_TEARDOWN_CMD":       "sandbox-teardown",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_TIMEOUT_SECS":       "21",
		"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_READY_TIMEOUT_SECS": "22",
	}
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	base := func() previewGateConfig {
		return previewGateConfig{
			provisionTimeout: defaultPreviewProvisionTimeout,
			readyTimeout:     defaultPreviewReadyTimeout,
			pollInterval:     defaultPreviewPollInterval,
			quickInterval:    defaultPreviewQuickPollInterval,
			quickAttempts:    defaultPreviewQuickProbeAttempts,
		}
	}
	bothLegacy := []string{previewCmdEnv, previewTeardownCmdEnv}
	long33 := strings.Repeat("a", 33)

	cases := []struct {
		name     string
		env      map[string]string
		declared string
		want     func() previewGateConfig
	}{
		{"declared name reads its registry, legacy ignored", merge(legacy, sandbox), "sandbox", func() previewGateConfig {
			g := base()
			g.provisionCmd, g.teardownCmd = "sandbox-provision", "sandbox-teardown"
			g.provisionTimeout, g.readyTimeout = 21*time.Second, 22*time.Second
			g.provisioner, g.provisionerSource, g.legacyIgnored = "sandbox", provisionerSourceSpec, bothLegacy
			return g
		}},
		{"declared name with only _CMD keeps default timeouts", map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD": "sandbox-provision"}, "sandbox", func() previewGateConfig {
			g := base()
			g.provisionCmd = "sandbox-provision"
			g.provisioner, g.provisionerSource = "sandbox", provisionerSourceSpec
			return g
		}},
		{"declared name unregistered names the exact variable", legacy, "sandbox", func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource, g.legacyIgnored = "sandbox", provisionerSourceSpec, bothLegacy
			g.unregisteredVar = "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD"
			return g
		}},
		{"none reads neither legacy nor NONE_*", merge(legacy, map[string]string{
			"FISHHAWK_ACCEPTANCE_PROVISIONER_NONE_CMD":          "none-provision",
			"FISHHAWK_ACCEPTANCE_PROVISIONER_NONE_TEARDOWN_CMD": "none-teardown",
		}), provisionerNone, func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource, g.legacyIgnored = provisionerNone, provisionerSourceNone, bothLegacy
			return g
		}},
		{"undeclared keeps the legacy values", merge(legacy, sandbox), "", func() previewGateConfig {
			g := base()
			g.provisionCmd, g.teardownCmd = "legacy-provision", "legacy-teardown"
			g.provisionTimeout, g.readyTimeout = 11*time.Second, 12*time.Second
			g.provisionerSource = provisionerSourceLegacyEnv
			return g
		}},
		{"undeclared with nothing set is unconfigured", sandbox, "", func() previewGateConfig {
			g := base()
			g.provisionerSource = provisionerSourceUnconfigured
			return g
		}},
		{"malformed: uppercase first letter", sandbox, "Sandbox", func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource = "Sandbox", provisionerSourceSpec
			g.unregisteredVar, g.invalidProvisioner = "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD", true
			return g
		}},
		{"malformed: digit first", map[string]string{"FISHHAWK_ACCEPTANCE_PROVISIONER_1SANDBOX_CMD": "x"}, "1sandbox", func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource = "1sandbox", provisionerSourceSpec
			g.unregisteredVar, g.invalidProvisioner = "FISHHAWK_ACCEPTANCE_PROVISIONER_1SANDBOX_CMD", true
			return g
		}},
		{"malformed: 33 characters", map[string]string{provisionerRegistryVar(long33, provisionerCmdSuffix): "x"}, long33, func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource = long33, provisionerSourceSpec
			g.unregisteredVar, g.invalidProvisioner = provisionerRegistryVar(long33, provisionerCmdSuffix), true
			return g
		}},
		// H2: `sandbox_teardown`'s _CMD IS sandbox's _TEARDOWN_CMD (registered
		// above); only the reserved-suffix check stops it running sandbox's
		// teardown as a provision command.
		{"reserved suffix _teardown aliases another teardown", sandbox, "sandbox_teardown", func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource = "sandbox_teardown", provisionerSourceSpec
			g.unregisteredVar, g.invalidProvisioner = "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_TEARDOWN_CMD", true
			return g
		}},
		// H2: `sandbox_ready`'s _TIMEOUT_SECS IS sandbox's _READY_TIMEOUT_SECS.
		// Its own _CMD is registered so only the suffix check refuses it.
		{"reserved suffix _ready aliases another readiness budget", merge(sandbox, map[string]string{
			"FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_READY_CMD": "ready-provision",
		}), "sandbox_ready", func() previewGateConfig {
			g := base()
			g.provisioner, g.provisionerSource = "sandbox_ready", provisionerSourceSpec
			g.unregisteredVar, g.invalidProvisioner = "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_READY_CMD", true
			return g
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			got := previewGateConfigFor(func(k string) string { return env[k] }, tc.declared)
			if want := tc.want(); !reflect.DeepEqual(got, want) {
				t.Errorf("previewGateConfigFor(%q)\n got  %+v\n want %+v", tc.declared, got, want)
			}
		})
	}
}

// TestAcceptanceTargetGate_ResolvedSourceDerivedForHandBuiltConfig: a config
// built without previewGateConfigFor (empty provisionerSource) still logs a
// concrete source, derived from whether a provision command is set.
func TestAcceptanceTargetGate_ResolvedSourceDerivedForHandBuiltConfig(t *testing.T) {
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	for _, tc := range []struct {
		provisionCmd, source string
	}{
		{"true", provisionerSourceLegacyEnv},
		{"", provisionerSourceUnconfigured},
	} {
		gcfg := fastGateConfig()
		gcfg.provisionCmd = tc.provisionCmd
		var log strings.Builder
		_, _, reason, detail := acceptanceTargetGate(context.Background(), gcfg, []string{hostOf(ts)}, testExpectedSHA, "run-1", &log)
		if reason != "" {
			t.Fatalf("reason = %q (%s), want proceed", reason, detail)
		}
		assertProvisionerResolved(t, log.String(), "", tc.source)
	}
}

// TestRun_AcceptanceStage_NamedProvisioner_RunsRegisteredHooks (#3796): the
// prompt's acceptance_provisioner selects the registered sandbox pair, which
// runs via sh -c in the dispatch working_dir with the preview env, while the
// legacy FISHHAWK_ACCEPTANCE_PREVIEW_* pair (writing a DIFFERENT marker) is
// not run and acceptance_provisioner_legacy_ignored names it — by variable
// name only.
func TestRun_AcceptanceStage_NamedProvisioner_RunsRegisteredHooks(t *testing.T) {
	repo, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = "sandbox"
	provisioned, torn, legacy := markerPath(t), markerPath(t), markerPath(t)
	record := `printf '%s %s %s' "$FISHHAWK_PREVIEW_SHA" "$FISHHAWK_PREVIEW_TARGET_HOST" "$(pwd -P)" > `
	setProvisioner(t, "sandbox", provisionerCmdSuffix, record+provisioned)
	setProvisioner(t, "sandbox", provisionerTeardownCmdSuffix, record+torn)
	setProvisioner(t, "sandbox", provisionerReadyTimeoutSecsSuffix, "5")
	t.Setenv(previewCmdEnv, "echo legacy-provision >> "+legacy)
	t.Setenv(previewTeardownCmdEnv, "echo legacy-teardown >> "+legacy)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := testExpectedSHA + " " + hostOf(ts) + " " + realRepo
	for name, marker := range map[string]string{"provision": provisioned, "teardown": torn} {
		b, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("registered %s hook did not run: %v\n%s", name, err, out)
		}
		if string(b) != want {
			t.Errorf("registered %s hook saw %q, want %q (sha, host, dispatch working_dir)", name, b, want)
		}
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("a declared provisioner must not run the legacy commands (legacy marker present: %v)", err)
	}
	assertProvisionerResolved(t, out, "sandbox", provisionerSourceSpec)
	ignored := gateEventLine(t, out, acceptanceEventProvisionerLegacyIgnored)
	if !strings.Contains(ignored, previewCmdEnv) || !strings.Contains(ignored, previewTeardownCmdEnv) {
		t.Errorf("legacy_ignored must name the shadowed variables: %s", ignored)
	}
	if strings.Contains(ignored, "legacy-provision") || strings.Contains(ignored, "legacy-teardown") {
		t.Errorf("legacy_ignored must name variables, never their values: %s", ignored)
	}
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_ProvisionerUnregistered_FailsPreSpawn (#3796): a
// declared name with no registered _CMD fails category-C
// acceptance_provisioner_unregistered naming the exact variable, with zero
// agent invocations. The target serves the EXPECTED sha, so without the
// refusal the gate would verify and spawn; the legacy command is set, so a
// silent fallback to it would leave its marker.
func TestRun_AcceptanceStage_ProvisionerUnregistered_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = "sandbox"
	setProvisioner(t, "sandbox", provisionerCmdSuffix, "")
	legacy := markerPath(t)
	t.Setenv(previewCmdEnv, "echo legacy > "+legacy)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	failed := gateEventLine(t, out, "runner_failed")
	if !strings.Contains(failed, `"reason":"`+acceptanceReasonProvisionerUnregistered+`"`) ||
		!strings.Contains(failed, `"category":"C"`) ||
		!strings.Contains(failed, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD") {
		t.Errorf("want category-C acceptance_provisioner_unregistered naming FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD: %s", failed)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on an unregistered provisioner")
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("an unregistered declaration must never fall back to the legacy command (marker present: %v)", err)
	}
}

// TestRun_AcceptanceStage_ProvisionerReservedSuffix_FailsPreSpawn (H2): a
// declared `sandbox_teardown` would select FISHHAWK_ACCEPTANCE_PROVISIONER_
// SANDBOX_TEARDOWN_CMD — sandbox's registered teardown — as its provision
// command. The runner refuses the name pre-spawn; that teardown never runs.
func TestRun_AcceptanceStage_ProvisionerReservedSuffix_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	clearLegacyPreviewEnv(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = "sandbox_teardown"
	aliased := markerPath(t)
	setProvisioner(t, "sandbox", provisionerCmdSuffix, "true")
	setProvisioner(t, "sandbox", provisionerTeardownCmdSuffix, "echo aliased > "+aliased)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	failed := gateEventLine(t, stderr.String(), "runner_failed")
	if !strings.Contains(failed, `"reason":"`+acceptanceReasonProvisionerUnregistered+`"`) ||
		!strings.Contains(failed, "not a valid provisioner name") {
		t.Errorf("want acceptance_provisioner_unregistered for the reserved suffix: %s", failed)
	}
	if _, err := os.Stat(aliased); !os.IsNotExist(err) {
		t.Errorf("sandbox's teardown ran as sandbox_teardown's provision command (marker present: %v)", err)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_ProvisionerNone_SkipsProvisioningStillGates
// (#3796): `none` runs no provision command — neither the legacy one nor a
// FISHHAWK_ACCEPTANCE_PROVISIONER_NONE_CMD — but the identity gate still runs:
// a target serving a WRONG sha fails acceptance_target_stale with no spawn.
func TestRun_AcceptanceStage_ProvisionerNone_SkipsProvisioningStillGates(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"0000000"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = provisionerNone
	legacy, registeredNone := markerPath(t), markerPath(t)
	t.Setenv(previewCmdEnv, "echo legacy > "+legacy)
	t.Setenv(previewReadyTimeoutSecsEnv, "1")
	setProvisioner(t, provisionerNone, provisionerCmdSuffix, "echo none > "+registeredNone)
	setProvisioner(t, provisionerNone, provisionerReadyTimeoutSecsSuffix, "1")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(gateEventLine(t, out, "runner_failed"), `"reason":"acceptance_target_stale"`) {
		t.Errorf("`none` must still run the identity gate (want acceptance_target_stale): %s", out)
	}
	for name, marker := range map[string]string{"legacy": legacy, "NONE_CMD": registeredNone} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("`none` must provision nothing, but the %s command ran (%v)", name, err)
		}
	}
	assertProvisionerResolved(t, out, provisionerNone, provisionerSourceNone)
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// fhCommandSentinel is embedded in every configured hook command so a test
// can prove no command text reaches the runner log.
const fhCommandSentinel = "fh-cmd-sentinel-7f3a9c"

// TestRun_AcceptanceStage_ProvisionerResolvedEvent_NoCommandText (#3796 audit
// criterion, H3): for every source the acceptance_provisioner_resolved event
// carries the provisioner name and source, and the sentinel embedded in every
// configured command appears NOWHERE in the runner log. The hook_fails row is
// the documented residual: a FAILING registered hook's own output tail echoes
// its command into the runner_failed record, and the resolution event still
// carries none of it.
func TestRun_AcceptanceStage_ProvisionerResolvedEvent_NoCommandText(t *testing.T) {
	quiet := ": " + fhCommandSentinel + "; true"
	for _, tc := range []struct {
		name, declared, wantSource string
		env                        map[string]string
		hookFails                  bool
	}{
		{name: "spec", declared: "sandbox", wantSource: provisionerSourceSpec, env: map[string]string{
			provisionerRegistryVar("sandbox", provisionerCmdSuffix):         quiet,
			provisionerRegistryVar("sandbox", provisionerTeardownCmdSuffix): quiet,
			previewCmdEnv: quiet, previewTeardownCmdEnv: quiet,
		}},
		{name: "legacy_env", wantSource: provisionerSourceLegacyEnv, env: map[string]string{
			previewCmdEnv: quiet, previewTeardownCmdEnv: quiet,
			provisionerRegistryVar("other", provisionerCmdSuffix): quiet,
		}},
		{name: "none", declared: provisionerNone, wantSource: provisionerSourceNone, env: map[string]string{
			previewCmdEnv: quiet, previewTeardownCmdEnv: quiet,
			provisionerRegistryVar(provisionerNone, provisionerCmdSuffix): quiet,
		}},
		{name: "unconfigured", wantSource: provisionerSourceUnconfigured, env: map[string]string{
			provisionerRegistryVar("other", provisionerCmdSuffix): quiet,
		}},
		{name: "spec_hook_fails", declared: "sandbox", wantSource: provisionerSourceSpec, hookFails: true, env: map[string]string{
			provisionerRegistryVar("sandbox", provisionerCmdSuffix):         fhCommandSentinel + "-not-a-command",
			provisionerRegistryVar("sandbox", provisionerTeardownCmdSuffix): quiet,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fu, args := acceptanceStageSetup(t)
			clearLegacyPreviewEnv(t)
			ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
			fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
			fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
			fu.promptResp.AcceptanceProvisioner = tc.declared
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})

			var stderr strings.Builder
			got := run(args, &stderr)
			out := stderr.String()
			line := assertProvisionerResolved(t, out, tc.declared, tc.wantSource)
			if strings.Contains(line, fhCommandSentinel) {
				t.Errorf("the resolution event carries command text: %s", line)
			}
			if !tc.hookFails {
				if got != exitOK {
					t.Fatalf("run = %d, want exitOK:\n%s", got, out)
				}
				if strings.Contains(out, fhCommandSentinel) {
					t.Errorf("command text reached the runner log:\n%s", out)
				}
				return
			}
			if got != exitFailure {
				t.Fatalf("run = %d, want exitFailure (provision hook fails):\n%s", got, out)
			}
			failed := gateEventLine(t, out, "runner_failed")
			if !strings.Contains(failed, `"reason":"`+acceptanceReasonProvisionFailed+`"`) {
				t.Errorf("want acceptance_preview_provision_failed: %s", failed)
			}
			// The documented residual: the failing hook's own output tail
			// names its command. This is what makes the per-line check above
			// meaningful on this row — the sentinel IS in the log.
			if !strings.Contains(failed, fhCommandSentinel) {
				t.Errorf("fixture no longer exercises the residual (hook output tail lacks the command): %s", failed)
			}
		})
	}
}

// TestRun_AcceptanceStage_ProvisionerEnvExcludedFromAgent (#3796): the
// FISHHAWK_ACCEPTANCE_PROVISIONER_* registry is runner-process config; none of
// it reaches the acceptance agent's env.
func TestRun_AcceptanceStage_ProvisionerEnvExcludedFromAgent(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = "sandbox"
	setProvisioner(t, "sandbox", provisionerCmdSuffix, "true")
	setProvisioner(t, "sandbox", provisionerTeardownCmdSuffix, "true")
	setProvisioner(t, "sandbox", provisionerTimeoutSecsSuffix, "30")
	setProvisioner(t, "sandbox", provisionerReadyTimeoutSecsSuffix, "5")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, provisionerRegistryPrefix) {
			t.Errorf("provisioner registry leaked into the agent env: %s", kv)
		}
	}
}

// TestRun_AcceptanceStage_AcceptanceProvisionerSeam_JSONToGate (#3796): the
// acceptance_provisioner field travels from raw prompt JSON through the
// production upload.FetchPrompt decode into the gate. The name is
// unregistered, so the gate refuses naming its variable; a decode miss would
// read as undeclared, and the target (serving the expected sha) would verify
// and spawn instead.
func TestRun_AcceptanceStage_AcceptanceProvisionerSeam_JSONToGate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, runGit := compileGateRepo(t)
	mustWrite(t, filepath.Join(repo, "README.md"), "hello\n")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	pinAcceptanceModelCredentials(t, "", "", "")
	clearLegacyPreviewEnv(t)
	setProvisioner(t, "seamprov", provisionerCmdSuffix, "")

	healthz, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	promptJSON := `{
		"stage_id": "22222222-3333-4444-5555-666666666666",
		"stage_type": "acceptance",
		"prompt": "Validate the running instance against the criteria.",
		"prompt_hash": "deadbeef",
		"acceptance_criteria_ids": ["AC1"],
		"egress_target_hosts": ["` + hostOf(healthz) + `"],
		"acceptance_expected_head_sha": "` + testExpectedSHA + `",
		"acceptance_provisioner": "seamprov"
	}`
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/signing-key"):
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Error(err)
				http.Error(w, "keygen", 500)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id":      "11111111-2222-3333-4444-555555555555",
				"public_key":  base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
				"private_key": base64.StdEncoding.EncodeToString(priv),
				"issued_at":   time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC),
				"expires_at":  time.Date(2026, 7, 2, 12, 30, 0, 0, time.UTC),
			})
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(promptJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)
	origClient := newUploadClient
	newUploadClient = func(string) uploadClient { return upload.New(backend.URL) }
	t.Cleanup(func() { newUploadClient = origClient })

	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", backend.URL,
		"--workflow", "feature_change",
		"--stage", "acceptance",
		"--stage-id", "22222222-3333-4444-5555-666666666666",
		"--fetch-prompt",
		"--working-dir", repo,
		"--upload-trace",
	}, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure (unregistered provisioner):\n%s", got, stderr.String())
	}
	failed := gateEventLine(t, stderr.String(), "runner_failed")
	if !strings.Contains(failed, `"reason":"`+acceptanceReasonProvisionerUnregistered+`"`) ||
		!strings.Contains(failed, "FISHHAWK_ACCEPTANCE_PROVISIONER_SEAMPROV_CMD") {
		t.Errorf("the wire-decoded provisioner must reach the gate: %s", failed)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_DeclaredDevPreviewUnchanged (#3796): this
// repository's own preview hooks registered as `dev_preview` run exactly as
// the legacy FISHHAWK_ACCEPTANCE_PREVIEW_* pair runs them today — same env,
// same working dir, provision before teardown. Stub scripts stand in for
// `scripts/dev preview` / `scripts/dev preview-down`.
func TestRun_AcceptanceStage_DeclaredDevPreviewUnchanged(t *testing.T) {
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "dev")
	mustWrite(t, stub, `#!/bin/sh
printf '%s %s %s %s\n' "$1" "$FISHHAWK_PREVIEW_SHA" "$FISHHAWK_PREVIEW_TARGET_HOST" "$(pwd -P)" >> "$FH_STUB_LOG"
`)
	leg := func(t *testing.T, declared bool) string {
		repo, fu, args := acceptanceStageSetup(t)
		clearLegacyPreviewEnv(t)
		ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
		fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
		fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
		logPath := filepath.Join(t.TempDir(), "stub.log")
		provision := "FH_STUB_LOG=" + logPath + " sh " + stub + " preview"
		teardown := "FH_STUB_LOG=" + logPath + " sh " + stub + " preview-down"
		if declared {
			fu.promptResp.AcceptanceProvisioner = "dev_preview"
			setProvisioner(t, "dev_preview", provisionerCmdSuffix, provision)
			setProvisioner(t, "dev_preview", provisionerTeardownCmdSuffix, teardown)
		} else {
			t.Setenv(previewCmdEnv, provision)
			t.Setenv(previewTeardownCmdEnv, teardown)
		}
		withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})
		// Supply switch pinned off so the deprecation line's runner-side
		// precondition is deterministic (ADR-160 D4, #5990).
		t.Setenv(specProvisionersEnv, "")
		var stderr strings.Builder
		if got := run(args, &stderr); got != exitOK {
			t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
		}
		// A resolution through either deprecated source, on a runner dispatched
		// with a working_dir (--working-dir above), names target.provision as
		// the replacement and the supply switch as the precondition — names
		// only, never the hook commands.
		wantSource := provisionerSourceLegacyEnv
		if declared {
			wantSource = provisionerSourceSpec
		}
		dep := gateEventLine(t, stderr.String(), acceptanceEventProvisionerDeprecatedSource)
		var depEv struct {
			Source       string `json:"source"`
			Replacement  string `json:"replacement"`
			Precondition string `json:"precondition"`
		}
		if err := json.Unmarshal([]byte(dep), &depEv); err != nil {
			t.Fatalf("decode %s: %v: %s", acceptanceEventProvisionerDeprecatedSource, err, dep)
		}
		if depEv.Source != wantSource || depEv.Replacement != specProvisionReplacement ||
			depEv.Precondition != specProvisionersEnv+"="+specProvisionersEnabledValue {
			t.Errorf("deprecated_source = %+v, want source %q, replacement %q, precondition %s=%s: %s",
				depEv, wantSource, specProvisionReplacement, specProvisionersEnv, specProvisionersEnabledValue, dep)
		}
		if strings.Contains(dep, stub) || strings.Contains(dep, logPath) {
			t.Errorf("deprecated_source must never carry a hook command: %s", dep)
		}
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("stub hooks did not run: %v\n%s", err, stderr.String())
		}
		realRepo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer(realRepo, "<dispatch-dir>", hostOf(ts), "<host>").Replace(string(b))
	}
	var legacy, declared string
	t.Run("legacy_env", func(t *testing.T) { legacy = leg(t, false) })
	t.Run("declared", func(t *testing.T) { declared = leg(t, true) })
	want := "preview " + testExpectedSHA + " <host> <dispatch-dir>\npreview-down " + testExpectedSHA + " <host> <dispatch-dir>\n"
	if legacy != want {
		t.Errorf("legacy hooks ran as %q, want %q", legacy, want)
	}
	if declared != legacy {
		t.Errorf("declared dev_preview hooks ran as %q, legacy as %q: they must be identical", declared, legacy)
	}
}

// TestRun_AcceptanceStage_DeclaredProvisionWithoutTeardown_NamesRegistryVar:
// the advisory teardown-missing reason for a declared provisioner names that
// provisioner's registry teardown variable, not the legacy one or a tool.
func TestRun_AcceptanceStage_DeclaredProvisionWithoutTeardown_NamesRegistryVar(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	clearLegacyPreviewEnv(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	fu.promptResp.AcceptanceProvisioner = "sandbox"
	setProvisioner(t, "sandbox", provisionerCmdSuffix, "true")
	setProvisioner(t, "sandbox", provisionerTeardownCmdSuffix, "")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK (advisory):\n%s", got, stderr.String())
	}
	line := gateEventLine(t, stderr.String(), acceptanceEventTeardownMissing)
	if !strings.Contains(line, "FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_CMD is set but FISHHAWK_ACCEPTANCE_PROVISIONER_SANDBOX_TEARDOWN_CMD is not") {
		t.Errorf("teardown-missing must name the registry pair: %s", line)
	}
	if strings.Contains(line, previewCmdEnv) || strings.Contains(line, "scripts/dev") {
		t.Errorf("teardown-missing for a declared provisioner must not name the legacy variable or a tool: %s", line)
	}
}

// --- Spec-declared provisioner (ADR-160 D2/D3/D4/D7, #5990) run()-level ----

// specProvisionPromptJSON is a raw acceptance prompt body carrying an
// acceptance_provision block, as the backend serves it (#5989).
func specProvisionPromptJSON(host, headSHA string, argv []string, repo string) string {
	b, err := json.Marshal(map[string]any{
		"stage_id":                     "22222222-3333-4444-5555-666666666666",
		"stage_type":                   "acceptance",
		"prompt":                       "Validate the running instance against the criteria.",
		"prompt_hash":                  "deadbeef",
		"acceptance_criteria_ids":      []string{"AC1"},
		"egress_target_hosts":          []string{host},
		"acceptance_expected_head_sha": headSHA,
		"acceptance_provision":         map[string]any{"argv": argv, "repo": repo},
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// specProvisionBackend is an httptest backend serving a signing key and
// promptJSON on /prompt. It records the RunnerCapabilitiesHeader of every
// request by path; every other path answers 404.
type specProvisionBackend struct {
	srv  *httptest.Server
	mu   sync.Mutex
	caps map[string][]string
}

func newSpecProvisionBackend(t *testing.T, promptJSON string) *specProvisionBackend {
	t.Helper()
	b := &specProvisionBackend{caps: map[string][]string{}}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.caps[r.URL.Path] = append(b.caps[r.URL.Path], r.Header.Get(upload.RunnerCapabilitiesHeader))
		b.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/signing-key"):
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Error(err)
				http.Error(w, "keygen", 500)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id":      "11111111-2222-3333-4444-555555555555",
				"public_key":  base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
				"private_key": base64.StdEncoding.EncodeToString(priv),
				"issued_at":   time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC),
				"expires_at":  time.Date(2026, 7, 2, 12, 30, 0, 0, time.UTC),
			})
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(promptJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// promptCaps returns the capability header of every /prompt fetch.
func (b *specProvisionBackend) promptCaps() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for path, caps := range b.caps {
		if strings.HasSuffix(path, "/prompt") {
			out = append(out, caps...)
		}
	}
	return out
}

// allCaps returns the non-empty capability header of every request.
func (b *specProvisionBackend) allCaps() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, caps := range b.caps {
		for _, c := range caps {
			if c != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

// runSpecProvisionRun runs an acceptance stage against backend through the
// PRODUCTION newUploadClient (not overridden), so the client the runner itself
// constructs is the one that advertises and decodes.
func runSpecProvisionRun(t *testing.T, backendURL, repo string, invoker *fakeInvoker) (int, string) {
	t.Helper()
	withFakeInvoker(t, invoker)
	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", backendURL,
		"--workflow", "feature_change",
		"--stage", "acceptance",
		"--stage-id", "22222222-3333-4444-5555-666666666666",
		"--fetch-prompt",
		"--working-dir", repo,
		"--upload-trace",
	}, &stderr)
	return got, stderr.String()
}

// specProvisionRunRepo is a committed git repository for a run()-level spec
// provisioner test, with origin set when non-empty, and its HEAD. The tests
// expect the HEAD as the merge-candidate head, so the acceptance-tree object
// is local and nothing is ever fetched.
func specProvisionRunRepo(t *testing.T, origin string) (repo, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, runGit := compileGateRepo(t)
	mustWrite(t, filepath.Join(repo, "README.md"), "hello\n")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	if origin != "" {
		runGit("remote", "add", "origin", origin)
	}
	return repo, gitHead(t, repo)
}

// TestRun_SpecProvisionerCapability_HeaderFollowsSwitch: the PRODUCTION
// newUploadClient advertises spec-provisioner on the prompt fetch exactly when
// FISHHAWK_RUNNER_SPEC_PROVISIONERS is "1" (ADR-160 D3), and every request the
// run sends carries the same capability value (one runner, one answer).
func TestRun_SpecProvisionerCapability_HeaderFollowsSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"switch_on", "1", true},
		{"switch_unset", "", false},
		{"switch_true_is_not_on", "true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinAcceptanceModelCredentials(t, "", "", "")
			clearLegacyPreviewEnv(t)
			t.Setenv(specProvisionersEnv, tc.value)
			repo, head := specProvisionRunRepo(t, "")
			healthz, _ := healthzServer(t, 200, `{"git_sha":"`+head+`"}`)
			// The repo has no origin, so with the switch on the stage stops at
			// the checkout check, and with it off at the supply refusal: both
			// pre-spawn, so the run ends fast either way.
			backend := newSpecProvisionBackend(t, specProvisionPromptJSON(hostOf(healthz), head, []string{"/bin/true"}, specTestRepo))
			invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
			_, out := runSpecProvisionRun(t, backend.srv.URL, repo, invoker)

			prompt := backend.promptCaps()
			if len(prompt) == 0 {
				t.Fatalf("no prompt fetch reached the backend:\n%s", out)
			}
			for _, caps := range prompt {
				if got := slices.Contains(strings.Split(caps, ","), upload.CapabilitySpecProvisioner); got != tc.want {
					t.Errorf("prompt fetch capability header %q: advertises %s = %t, want %t", caps, upload.CapabilitySpecProvisioner, got, tc.want)
				}
			}
			for _, caps := range backend.allCaps() {
				if caps != prompt[0] {
					t.Errorf("capability header %q differs from the prompt fetch's %q: every client must advertise consistently", caps, prompt[0])
				}
			}
			if invoker.callIdx != 0 {
				t.Errorf("agent invoked %d times, want 0 (pre-spawn stop)", invoker.callIdx)
			}
		})
	}
}

// TestRun_AcceptanceStage_SpecProvision_JSONToGate: acceptance_provision
// travels from raw prompt JSON through the production client's decode,
// acceptanceReplayInputs and the gate-config selection into the gate. With
// the supply switch unset the runner refuses spec_provisioner_capability_missing
// itself (even though this backend served the block), the agent never runs,
// and the legacy pair — set to a marker-writing sentinel — never runs either.
func TestRun_AcceptanceStage_SpecProvision_JSONToGate(t *testing.T) {
	pinAcceptanceModelCredentials(t, "", "", "")
	t.Setenv(specProvisionersEnv, "")
	repo, head := specProvisionRunRepo(t, specTestOrigin)
	marker := filepath.Join(t.TempDir(), "legacy-ran")
	clearLegacyPreviewEnv(t)
	t.Setenv(previewCmdEnv, "echo legacy >> '"+marker+"'")
	t.Setenv(previewTeardownCmdEnv, "echo legacy-teardown >> '"+marker+"'")
	healthz, _ := healthzServer(t, 200, `{"git_sha":"`+head+`"}`)
	backend := newSpecProvisionBackend(t, specProvisionPromptJSON(hostOf(healthz), head, []string{"./bin/provision"}, specTestRepo))
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}

	got, out := runSpecProvisionRun(t, backend.srv.URL, repo, invoker)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure (supply switch off):\n%s", got, out)
	}
	failed := gateEventLine(t, out, "runner_failed")
	if !strings.Contains(failed, `"reason":"`+acceptanceReasonSpecProvisionerSupplyOff+`","category":"C"`) ||
		!strings.Contains(failed, specProvisionersEnv+"=1") {
		t.Errorf("runner_failed must be category-C %s naming %s=1: %s", acceptanceReasonSpecProvisionerSupplyOff, specProvisionersEnv, failed)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if _, err := os.Stat(marker); err == nil {
		b, _ := os.ReadFile(marker)
		t.Errorf("the legacy pair ran on a target.provision stage (fallback): %q", b)
	}
	if strings.Contains(out, acceptanceEventProvisionerDeprecatedSource) {
		t.Errorf("a target.provision stage must not resolve through a deprecated source:\n%s", out)
	}
}

// TestRun_AcceptanceStage_SpecProvision_ExecutesArgvAndTearsDown: with the
// switch on and a dispatch checkout whose origin names the served repository
// (case-folded), run() executes the served argv directly in the checkout,
// verifies the target, spawns the agent, then runs teardown_argv. The legacy
// pair (a sentinel) is shadowed, and no argv element reaches the runner log.
func TestRun_AcceptanceStage_SpecProvision_ExecutesArgvAndTearsDown(t *testing.T) {
	repo, fu, args := acceptanceStageSetup(t)
	fixtureGit(t, repo, "remote", "add", "origin", specTestOrigin)
	head := gitHead(t, repo)
	t.Setenv(specProvisionersEnv, "1")
	clearLegacyPreviewEnv(t)
	sentinel := filepath.Join(t.TempDir(), "legacy-ran")
	t.Setenv(previewCmdEnv, "echo legacy >> '"+sentinel+"'")

	record := filepath.Join(t.TempDir(), "record")
	writeExec(t, filepath.Join(repo, "bin", "prov-SENTINELA"),
		`printf 'provision [%s] [%s] [%s] %s %s\n' "$1" "$2" "$3" "$FISHHAWK_PREVIEW_SHA" "$(pwd -P)" >> '`+record+`'`)
	writeExec(t, filepath.Join(repo, "bin", "down-SENTINELB"),
		`printf 'teardown [%s] %s\n' "$1" "$(pwd -P)" >> '`+record+`'`)
	ts, _ := healthzServer(t, 200, `{"git_sha":"`+head+`"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = head
	fu.promptResp.AcceptanceProvision = &upload.AcceptanceProvision{
		Argv:         []string{"./bin/prov-SENTINELA", "lit eral-SENTINELC", "$(touch PWNED-SENTINELD)", "*"},
		TeardownArgv: []string{"./bin/down-SENTINELB", "x-SENTINELE"},
		Repo:         specTestRepo,
	}
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1", invoker.callIdx)
	}
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := "provision [lit eral-SENTINELC] [$(touch PWNED-SENTINELD)] [*] " + head + " " + realRepo + "\n" +
		"teardown [x-SENTINELE] " + realRepo + "\n"
	if got := readMarker(t, record); got != want {
		t.Errorf("hooks ran as %q, want %q (literal argv, cwd = dispatch checkout, provision before teardown)", got, want)
	}
	if _, err := os.Stat(filepath.Join(realRepo, "PWNED-SENTINELD")); err == nil {
		t.Error("an argv element was shell-interpreted")
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Error("the legacy pair ran on a target.provision stage")
	}
	assertProvisionerResolved(t, out, "", provisionerSourceSpecArgv)
	gateEventLine(t, out, "acceptance_target_verified")
	if strings.Contains(out, "SENTINEL") {
		t.Errorf("an argv element reached the runner log:\n%s", out)
	}
	if strings.Contains(out, acceptanceEventProvisionerDeprecatedSource) {
		t.Errorf("spec_argv is not a deprecated source:\n%s", out)
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("ShipAcceptance was not called on the verified path")
	}
}

// TestRun_AcceptanceStage_SpecProvision_CheckoutMismatch_FailsPreSpawn: with
// the switch on, a dispatch checkout whose origin names another repository
// fails category-C acceptance_provisioner_checkout_mismatch before either hook
// or the agent runs, although the target would verify.
func TestRun_AcceptanceStage_SpecProvision_CheckoutMismatch_FailsPreSpawn(t *testing.T) {
	repo, fu, args := acceptanceStageSetup(t)
	fixtureGit(t, repo, "remote", "add", "origin", "https://example.invalid/other/widgets.git")
	head := gitHead(t, repo)
	t.Setenv(specProvisionersEnv, "1")
	clearLegacyPreviewEnv(t)
	marker := filepath.Join(t.TempDir(), "provisioned")
	stub := filepath.Join(t.TempDir(), "provision")
	appendMarkerScript(t, stub, marker, "provision")
	ts, _ := healthzServer(t, 200, `{"git_sha":"`+head+`"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = head
	fu.promptResp.AcceptanceProvision = &upload.AcceptanceProvision{Argv: []string{stub}, TeardownArgv: []string{stub}, Repo: specTestRepo}
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	failed := gateEventLine(t, stderr.String(), "runner_failed")
	if !strings.Contains(failed, `"reason":"`+acceptanceReasonProvisionerCheckoutMismatch+`","category":"C"`) ||
		!strings.Contains(failed, specTestRepo) {
		t.Errorf("runner_failed must be category-C %s naming the run's repository: %s", acceptanceReasonProvisionerCheckoutMismatch, failed)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook ran despite the checkout mismatch")
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a pre-spawn refusal")
	}
}

// --- net sandbox (#3393) run()-level cases ---------------------------------

// withNetSandboxProbe swaps the host probe seam for the test's duration.
func withNetSandboxProbe(t *testing.T, available bool, reason string) {
	t.Helper()
	orig := probeNetSandbox
	probeNetSandbox = func(context.Context) (bool, string) { return available, reason }
	t.Cleanup(func() { probeNetSandbox = orig })
}

// TestRun_AcceptanceStage_NetSandboxRequired_Unavailable_FailsPreSpawn:
// mode require with the sandbox unavailable fails category-C with NO agent
// invocation and no ShipAcceptance — the stage never runs env-only when the
// operator demanded OS-level confinement.
func TestRun_AcceptanceStage_NetSandboxRequired_Unavailable_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	t.Setenv(acceptanceNetSandboxEnvVar, "require")
	withNetSandboxProbe(t, false, "net-sandbox unavailable: test-injected")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0 (never run env-only under require)", invoker.callIdx)
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_net_sandbox_required"`) ||
		!strings.Contains(out, `"reason":"acceptance_net_sandbox_required","category":"C"`) ||
		!strings.Contains(out, "test-injected") {
		t.Errorf("missing category-C acceptance_net_sandbox_required naming the reason: %s", out)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called when the required sandbox is unavailable")
	}
}

// TestRun_AcceptanceStage_NetSandboxAuto_Unavailable_ProceedsLoudly: the
// default mode with the sandbox unavailable proceeds env-only — but LOUDLY
// (acceptance_net_sandbox_unavailable naming the reason) and with no wrapper
// on the invocation.
func TestRun_AcceptanceStage_NetSandboxAuto_Unavailable_ProceedsLoudly(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	// No env var set: the DEFAULT must be auto.
	withNetSandboxProbe(t, false, "net-sandbox unavailable: test-injected")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_net_sandbox_unavailable"`) ||
		!strings.Contains(out, `"mode":"auto"`) ||
		!strings.Contains(out, "test-injected") ||
		!strings.Contains(out, `"enforcement":"env-only"`) {
		t.Errorf("missing loud acceptance_net_sandbox_unavailable{mode:auto,reason,enforcement}: %s", out)
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	if len(invoker.gotInv.ExecWrapper) != 0 {
		t.Errorf("ExecWrapper = %q, want none when unavailable", invoker.gotInv.ExecWrapper)
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("verdict must ship on the auto+unavailable path")
	}
}

// TestRun_AcceptanceStage_NetSandboxAuto_Available_WrapsSpawn: with the
// sandbox available the invocation carries the sandbox-exec wrapper whose
// profile admits the LIVE proxy's actual port and denies everything else;
// the fakeInvoker is what receives it, so this pins the main.go wiring
// (deleting `inv.ExecWrapper = sandboxWrapper` reddens it).
func TestRun_AcceptanceStage_NetSandboxAuto_Available_WrapsSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	withNetSandboxProbe(t, true, "")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"event":"acceptance_net_sandbox_applied"`) ||
		!strings.Contains(out, `"mechanism":"seatbelt"`) {
		t.Errorf("missing acceptance_net_sandbox_applied{seatbelt}: %s", out)
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	w := invoker.gotInv.ExecWrapper
	if len(w) != 3 || w[0] != "sandbox-exec" || w[1] != "-p" {
		t.Fatalf("ExecWrapper = %q, want sandbox-exec -p <profile>", w)
	}
	// The profile must admit the port the LIVE proxy actually bound — read
	// it back from the HTTPS_PROXY acceptenv pointed the agent at.
	var proxyPort string
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, "HTTPS_PROXY=http://") {
			_, proxyPort, _ = net.SplitHostPort(strings.TrimPrefix(kv, "HTTPS_PROXY=http://"))
		}
	}
	if proxyPort == "" {
		t.Fatalf("no HTTPS_PROXY in BaseEnv: %q", invoker.gotInv.BaseEnv)
	}
	if !strings.Contains(w[2], `(allow network-outbound (remote ip "localhost:`+proxyPort+`"))`) {
		t.Errorf("profile does not admit the live proxy port %s:\n%s", proxyPort, w[2])
	}
	if !strings.Contains(w[2], `(deny network-outbound (remote ip "*:*"))`) {
		t.Errorf("profile lacks the deny clause:\n%s", w[2])
	}
	if strings.Contains(w[2], "anthropic") || strings.Contains(w[2], "fishhawk.test") {
		t.Errorf("profile admits a non-loopback host direct:\n%s", w[2])
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("verdict must ship on the applied path")
	}
}

// TestRun_AcceptanceStage_NetSandboxOff_NoWrapper: the kill switch logs
// acceptance_net_sandbox_disabled, never probes, and hands the agent an
// unwrapped invocation.
func TestRun_AcceptanceStage_NetSandboxOff_NoWrapper(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	t.Setenv(acceptanceNetSandboxEnvVar, "off")
	orig := probeNetSandbox
	probeNetSandbox = func(context.Context) (bool, string) {
		t.Error("probe must not run under mode off")
		return true, ""
	}
	t.Cleanup(func() { probeNetSandbox = orig })
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"event":"acceptance_net_sandbox_disabled"`) {
		t.Errorf("missing acceptance_net_sandbox_disabled: %s", stderr.String())
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	if len(invoker.gotInv.ExecWrapper) != 0 {
		t.Errorf("ExecWrapper = %q, want none under off", invoker.gotInv.ExecWrapper)
	}
	// The policy var itself never reaches the agent.
	for _, kv := range invoker.gotInv.BaseEnv {
		if strings.HasPrefix(kv, acceptanceNetSandboxEnvVar+"=") {
			t.Errorf("policy var leaked into BaseEnv: %s", kv)
		}
	}
}

// TestRun_AcceptanceStage_NetSandboxInvalidMode_FailsPreSpawn: a
// misspelled policy value fails category-C before any spawn rather than
// silently degrading to some mode the operator did not choose.
func TestRun_AcceptanceStage_NetSandboxInvalidMode_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	t.Setenv(acceptanceNetSandboxEnvVar, "strict")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_net_sandbox_config","category":"C"`) {
		t.Errorf("missing category-C acceptance_net_sandbox_config: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a config failure")
	}
}

// TestRun_AcceptanceStage_ProvisionWithoutTeardown_WarnsMissingTeardown
// (E36.2 / #1640): a provision command with NO teardown command emits the
// advisory acceptance_preview_teardown_missing warning — and, because the
// warning is advisory-only (never fail-closed), the stage still provisions,
// verifies, spawns, and ships its verdict (run == exitOK). This locks BOTH
// the diagnostic branch and that it does not block provisioning.
func TestRun_AcceptanceStage_ProvisionWithoutTeardown_WarnsMissingTeardown(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	t.Setenv(previewCmdEnv, "true")     // provision set...
	t.Setenv(previewTeardownCmdEnv, "") // ...teardown explicitly empty (unset).
	invoker := &fakeInvoker{canned: agent.Result{
		OK:               true,
		StructuredOutput: []byte(passedVerdict),
	}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK (teardown-missing is advisory, not fail-closed):\n%s", got, stderr.String())
	}
	out := stderr.String()
	line := gateEventLine(t, out, acceptanceEventTeardownMissing)
	if !strings.Contains(line, previewCmdEnv+" is set but "+previewTeardownCmdEnv+" is not") ||
		!strings.Contains(line, "set "+previewTeardownCmdEnv+" on the runner host") ||
		!strings.Contains(line, "a provision command never receives a default teardown") {
		t.Errorf("acceptance_preview_teardown_missing must name the legacy teardown variable as the remedy: %s", line)
	}
	// Tool-neutral (#4659): no built-in default exists any more, so the
	// remedy names neither a repository tool nor an auto_preview injection.
	for _, stale := range []string{"scripts/dev", "auto_preview", "injects"} {
		if strings.Contains(line, stale) {
			t.Errorf("teardown-missing reason must be tool-neutral, found %q: %s", stale, line)
		}
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("verdict must still ship (advisory warning does not block the stage)")
	}
	if invoker.callIdx != 1 {
		t.Errorf("agent invoked %d times, want 1 (provisioning proceeds after the warning)", invoker.callIdx)
	}
}

// TestRun_AcceptanceStage_Cancelled_TeardownRuns is the end-to-end pin for the
// issue's "tear down on every exit path" ask on the CANCELLED path (#3394),
// across main.go's defer ordering: the target is verified and the preview
// provisioned, the runner ctx is then cancelled while the agent is running
// (the SIGTERM chain from the MCP verb, via the newRunnerContext seam), and the
// deferred gate teardown must STILL fork `sh -c <teardown>` even though ctx is
// already done — exec.CommandContext would refuse to Start it under the parent
// ctx, which is exactly how the leak observed on #3328 arose. The marker file
// is the committed-state read; reverting the closure to the parent ctx reddens
// this.
func TestRun_AcceptanceStage_Cancelled_TeardownRuns(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	ts, _ := healthzServer(t, 200, `{"git_sha":"abc1234"}`)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = testExpectedSHA
	marker := markerPath(t)
	t.Setenv(previewCmdEnv, "true")
	t.Setenv(previewTeardownCmdEnv, "echo torn > "+marker)

	cancel := withCancelableRunnerContext(t)
	// Cancel from INSIDE the agent invocation — i.e. deterministically AFTER
	// the gate provisioned and verified the target, so the teardown has
	// something to tear down (a timed cancel can land before the gate runs).
	invoker := &fakeInvoker{
		canned:    agent.Result{OK: false, FailureCategory: "A", FailureReason: "cancelled mid-stage"},
		returnErr: context.Canceled,
		onInvoke:  func(_ int, _ agent.Invocation) { cancel() },
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	out := stderr.String()
	if got != exitCancelled {
		t.Fatalf("run = %d, want exitCancelled:\n%s", got, out)
	}
	if !strings.Contains(out, `"event":"runner_cancelled"`) {
		t.Errorf("missing runner_cancelled: %s", out)
	}
	if !strings.Contains(out, `"event":"acceptance_target_verified"`) {
		t.Fatalf("the gate must have verified (and provisioned) BEFORE the cancel landed, else this test proves nothing: %s", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("teardown must run on a CANCELLED stage (marker missing: %v) — the preview instance leaked:\n%s", err, out)
	}
	if strings.Contains(out, `"event":"acceptance_preview_teardown_failed"`) {
		t.Errorf("teardown reported a failure on the cancelled path: %s", out)
	}
}

// TestRun_NonAcceptanceStage_PreviewEnvSet_GateNeverRuns (E36.2 / #1640):
// a NON-acceptance stage (implement) with the full FISHHAWK_ACCEPTANCE_PREVIEW_*
// env set to marker-writing commands must NEVER invoke the preview gate — no
// acceptance_preview_/acceptance_target_ event is logged and neither the
// provision nor the teardown marker file is written. This is the
// no-dangling-teardown guarantee asserted on observable output: the gate and
// its hooks are structurally skipped for stages that are not acceptance.
func TestRun_NonAcceptanceStage_PreviewEnvSet_GateNeverRuns(t *testing.T) {
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	provisionMarker := markerPath(t)
	teardownMarker := markerPath(t)
	t.Setenv(previewCmdEnv, "echo provisioned > "+provisionMarker)
	t.Setenv(previewTeardownCmdEnv, "echo torn > "+teardownMarker)

	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
	fu := newFakeUploader(t)
	stageID := "22222222-3333-4444-5555-666666666666"
	fu.promptResp = &upload.FetchedPrompt{
		StageID:    stageID,
		StageType:  "implement",
		Prompt:     "implement",
		PromptHash: "h",
	}
	withFakeUploader(t, fu)
	withFakeGitOps(t, &fakePusher{}, &fakePROpener{})

	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change", "--stage", "implement",
		"--stage-id", stageID,
		"--fetch-prompt",
		"--upload-trace",
	}, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if strings.Contains(out, "acceptance_preview_") || strings.Contains(out, "acceptance_target_") {
		t.Errorf("non-acceptance stage must fire NO preview/target gate event: %s", out)
	}
	if _, err := os.Stat(provisionMarker); err == nil {
		t.Error("provision hook must not run on a non-acceptance stage")
	}
	if _, err := os.Stat(teardownMarker); err == nil {
		t.Error("teardown hook must not run on a non-acceptance stage (no dangling teardown)")
	}
}

// TestRun_AcceptanceStage_ExpectedHeadSHASeam_JSONToGate (binding approval
// condition 1 — the seam through-test): the expected head SHA travels from
// the backend's fetched-prompt JSON, through the runner's real prompt
// decode (upload.FetchPrompt against an httptest backend — no fake
// uploader struct), INTO the pre-spawn gate consumer, whose stale failure
// detail must echo that exact SHA. A wiring break anywhere between decode
// and gate use fails this test.
func TestRun_AcceptanceStage_ExpectedHeadSHASeam_JSONToGate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, runGit := compileGateRepo(t)
	mustWrite(t, filepath.Join(repo, "README.md"), "hello\n")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	// This row builds its own args rather than acceptanceStageSetup, so it
	// pins the credential-isolation inputs itself (#3792).
	pinAcceptanceModelCredentials(t, "", "", "")

	const seamSHA = "feedf00dfeedf00dfeedf00dfeedf00dfeedf00d"
	healthz, _ := healthzServer(t, 200, `{"git_sha":"1234567"}`) // stale vs seamSHA

	promptJSON := `{
		"stage_id": "22222222-3333-4444-5555-666666666666",
		"stage_type": "acceptance",
		"prompt": "Validate the running instance against the criteria.",
		"prompt_hash": "deadbeef",
		"acceptance_criteria_ids": ["AC1"],
		"egress_target_hosts": ["` + hostOf(healthz) + `"],
		"acceptance_expected_head_sha": "` + seamSHA + `"
	}`

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/signing-key"):
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Error(err)
				http.Error(w, "keygen", 500)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id":      "11111111-2222-3333-4444-555555555555",
				"public_key":  base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
				"private_key": base64.StdEncoding.EncodeToString(priv),
				"issued_at":   time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC),
				"expires_at":  time.Date(2026, 7, 2, 12, 30, 0, 0, time.UTC),
			})
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(promptJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)

	// REAL wire client — the prompt JSON above goes through the production
	// upload.FetchPrompt decode, not a canned struct.
	origClient := newUploadClient
	newUploadClient = func(string) uploadClient { return upload.New(backend.URL) }
	t.Cleanup(func() { newUploadClient = origClient })

	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", backend.URL,
		"--workflow", "feature_change",
		"--stage", "acceptance",
		"--stage-id", "22222222-3333-4444-5555-666666666666",
		"--fetch-prompt",
		"--working-dir", repo,
		"--upload-trace",
	}, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure (stale gate):\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_target_stale"`) ||
		!strings.Contains(out, `"category":"C"`) {
		t.Fatalf("missing category-C acceptance_target_stale failure: %s", out)
	}
	// The load-bearing seam assertion: the gate's failure detail carries
	// the exact SHA that entered as fetched-prompt JSON.
	if !strings.Contains(out, seamSHA) {
		t.Errorf("gate detail must echo the wire-decoded expected head SHA %s: %s", seamSHA, out)
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
}

// --- Replayable scenario corpus, cross-run (E72.4 / #3328, slice C) --------

// TestAcceptanceReplay_RetirementCrossesRuns (two-run test, ONE shared git
// repo): run 1 serves a FULL retirement {id, reason, run_id, pr, retired_at}
// for crit-c → persist commits retired.yaml onto the run branch; the committed
// file carries the reason byte-identical. main then advances to that commit
// (run 1 merged), a run-2 branch deletes the retired scenario file and adds a
// sibling; run 2 (different run id, NO served retirements) neither
// category-Bs (the deletion is ledgered) nor lists the retired id, while the
// sibling IS listed, and the ledger run 2 read at its head still carries the
// reason byte-identical.
func TestAcceptanceReplay_RetirementCrossesRuns(t *testing.T) {
	repo, origin, fu, args := acceptanceReplayStageSetup(t)
	const reason = "behaviour replaced by #3327"
	fu.promptResp.AcceptanceRetiredScenarios = []scenario.RetiredEntry{{ID: "scenario:issue-7/crit-c", Reason: reason, RunID: acceptanceTestRunID, PR: 742, RetiredAt: "2026-09-12T00:00:00Z"}}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(okVerdict)}})
	var stderr1 strings.Builder
	if got := run(args, &stderr1); got != exitOK {
		t.Fatalf("run 1 = %d, want exitOK:\n%s", got, stderr1.String())
	}
	pr := pushedReport(fu)
	if pr == nil || pr.Branch != "fishhawk/run-x" {
		t.Fatalf("run 1 pushed report = %+v\n%s", pr, stderr1.String())
	}
	// The committed ledger on origin carries the reason byte-identical.
	ledgerDir := t.TempDir()
	mustWrite(t, filepath.Join(ledgerDir, scenario.RetiredFile), tgit(t, origin, "show", pr.HeadSHA+":acceptance/scenarios/retired.yaml")+"\n")
	committed, err := scenario.LoadRetired(ledgerDir)
	if err != nil || len(committed) != 1 || committed[0].Reason != reason || committed[0].PR != 742 || committed[0].RunID != acceptanceTestRunID {
		t.Fatalf("run 1 committed ledger = %+v (%v), want the full entry with reason %q", committed, err, reason)
	}

	// Run 1 merges: main advances to the persisted commit. A run-2 branch
	// deletes the retired scenario (ledgered → sanctioned) and adds a sibling.
	tgit(t, repo, "fetch", "-q", origin, "fishhawk/run-x")
	tgit(t, repo, "checkout", "-q", "-B", "main", pr.HeadSHA)
	tgit(t, repo, "push", "-q", "-f", origin, "main:main")
	tgit(t, repo, "checkout", "-q", "-b", "fishhawk/run-y")
	tgit(t, repo, "rm", "-q", "acceptance/scenarios/issue-7/crit-c.yaml")
	if err := os.MkdirAll(filepath.Join(repo, "acceptance/scenarios/issue-7"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(repo, "acceptance/scenarios/issue-7/crit-e.yaml"), scenarioYAML("scenario:issue-7/crit-e", 7, 700, "r0", time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)))
	tgit(t, repo, "add", "-A")
	tgit(t, repo, "commit", "-q", "-m", "retire crit-c (ledgered), add crit-e")
	tgit(t, repo, "push", "-q", origin, "fishhawk/run-y:fishhawk/run-y")
	run2Head := gitHead(t, repo)

	const run2ID = "aaaaaaaa-2222-3333-4444-555555555555"
	const run2Stage = "bbbbbbbb-3333-4444-5555-666666666666"
	fu.promptResp.StageID = run2Stage
	fu.promptResp.AcceptanceExpectedHeadSHA = run2Head
	fu.promptResp.AcceptanceRunBranch = "fishhawk/run-y"
	fu.promptResp.AcceptanceRetiredScenarios = nil
	var prompt2 string
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(
		`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed"},{"id":"AC2","result":"passed"},{"id":"scenario:issue-7/crit-e","result":"passed"}]}`)},
		onInvoke: func(_ int, inv agent.Invocation) { prompt2 = inv.Prompt }})
	args2 := append([]string(nil), args...)
	for i := range args2 {
		switch args2[i] {
		case acceptanceTestRunID:
			args2[i] = run2ID
		case acceptanceTestStageID:
			args2[i] = run2Stage
		}
	}
	var stderr2 strings.Builder
	if got := run(args2, &stderr2); got != exitOK {
		t.Fatalf("run 2 = %d, want exitOK (no category-B on a ledgered deletion):\n%s", got, stderr2.String())
	}
	out2 := stderr2.String()
	if strings.Contains(out2, `"category":"B"`) || !strings.Contains(out2, `"event":"acceptance_scenario_guard_passed"`) || !strings.Contains(out2, `"ledgered_ids":"scenario:issue-7/crit-c"`) {
		t.Errorf("run 2 guard must pass on the ledgered deletion and name the ledger entry:\n%s", out2)
	}
	if strings.Contains(prompt2, "scenario:issue-7/crit-c") || !strings.Contains(prompt2, "- scenario: scenario:issue-7/crit-e") {
		t.Errorf("run 2 prompt must list crit-e and not the retired crit-c:\n%s", prompt2)
	}
	if dropReport(fu) != nil {
		t.Errorf("no drop report expected across both runs: %+v", dropReport(fu))
	}
	// The ledger run 2 read (retired.yaml at its merge-candidate head) still
	// carries run 1's reason byte-identical.
	ledgerDir2 := t.TempDir()
	mustWrite(t, filepath.Join(ledgerDir2, scenario.RetiredFile), tgit(t, repo, "show", run2Head+":acceptance/scenarios/retired.yaml")+"\n")
	loaded, err := scenario.LoadRetired(ledgerDir2)
	if err != nil || len(loaded) != 1 || loaded[0] != committed[0] {
		t.Fatalf("run 2 loaded ledger = %+v (%v), want byte-identical to run 1's committed entry %+v", loaded, err, committed[0])
	}
}

// TestAcceptanceReplay_RecordThenReplayEndToEnd: run 1 (issue 101, PR 742)
// passes crit-b with steps_taken → the REAL Compose/Write/commit records the
// YAML on the run branch. Run 2 (run id …202) runs with newUploadClient
// overridden to a REAL upload.Client against an httptest backend: REAL loader
// (cap 1 over a corpus of 4 — the recorded scenario is the newest), REAL
// renderer (the prompt names scenario:issue-101/crit-b and origin PR #742),
// the fake invoker (the only stand-in) fails that row, REAL
// validateAcceptanceVerdict (served ids ∪ scenario ids), REAL InjectReplay,
// REAL upload serialization — and the captured body is JSON-equivalent to the
// SAME golden testdata/wire/acceptance_replay_verdict.json the backend
// attribution test ingests, INCLUDING replay.cap/corpus_size/sampled_out.
func TestAcceptanceReplay_RecordThenReplayEndToEnd(t *testing.T) {
	repo, origin, fu, args := acceptanceReplayStageSetup(t)
	const run1ID = "2b7c1d4e-0000-4000-8000-000000000101"
	const run2ID = "2b7c1d4e-0000-4000-8000-000000000202"
	const stage1 = "2b7c1d4e-0000-4000-8000-00000000a101"
	const stage2 = "2b7c1d4e-0000-4000-8000-00000000a202"
	fu.promptResp.StageID = stage1
	fu.promptResp.AcceptanceRetiredScenarios = nil
	fu.promptResp.AcceptanceCriteriaIDs = []string{"crit-b"}
	fu.promptResp.AcceptanceCriteria = []upload.AcceptanceCriterionEntry{{ID: "crit-b", Statement: "the run row lists the acceptance stage", Drivable: true}}
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(
		`{"verdict":"passed","criteria":[{"id":"crit-b","result":"passed","observed":"the run row lists the acceptance stage","expected":"the run row lists the acceptance stage","steps_taken":"GET /runs/<id> on the preview","repro_handle":"curl -s http://127.0.0.1:8080/v0/runs/` + run1ID + `"}],"target_url":"http://127.0.0.1:8080"}`)}})
	args1 := append([]string(nil), args...)
	for i := range args1 {
		switch args1[i] {
		case acceptanceTestRunID:
			args1[i] = run1ID
		case acceptanceTestStageID:
			args1[i] = stage1
		}
	}
	var stderr1 strings.Builder
	if got := run(args1, &stderr1); got != exitOK {
		t.Fatalf("run 1 = %d, want exitOK:\n%s", got, stderr1.String())
	}
	pr := pushedReport(fu)
	if pr == nil || len(pr.ScenarioIDs) != 1 || pr.ScenarioIDs[0] != "scenario:issue-101/crit-b" {
		t.Fatalf("run 1 pushed report = %+v\n%s", pr, stderr1.String())
	}
	recorded := tgit(t, origin, "show", pr.HeadSHA+":acceptance/scenarios/issue-101/crit-b.yaml")
	if !strings.Contains(recorded, "issue: 101") || !strings.Contains(recorded, "pr: 742") || !strings.Contains(recorded, "run_id: "+run1ID) {
		t.Fatalf("recorded YAML wrong:\n%s", recorded)
	}

	// Run 1 merges; main gains 2 OLDER scenarios (the setup already seeded
	// issue-7/crit-c) so the corpus is 4 with the recorded one newest. Run
	// 2's merge candidate is main's tip.
	tgit(t, repo, "fetch", "-q", origin, "fishhawk/run-x")
	tgit(t, repo, "checkout", "-q", "-B", "main", pr.HeadSHA)
	older := filepath.Join(repo, "acceptance/scenarios/issue-9")
	if err := os.MkdirAll(older, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		mustWrite(t, filepath.Join(older, fmt.Sprintf("c%d.yaml", i)), scenarioYAML(fmt.Sprintf("scenario:issue-9/c%d", i), 9, 900, "r0", time.Date(2020, 1, 1+i, 0, 0, 0, 0, time.UTC)))
	}
	tgit(t, repo, "add", "-A")
	tgit(t, repo, "commit", "-q", "-m", "older corpus")
	run2Head := gitHead(t, repo)
	t.Setenv("FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS", "1")

	// REAL wire client against an httptest backend: signing key, prompt
	// (acceptance stage, crit-a served, no run branch → persist skipped),
	// trace, and the acceptance ship whose body is captured.
	var captured []byte
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/signing-key"):
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Error(err)
				http.Error(w, "keygen", 500)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run_id": run2ID, "public_key": base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
				"private_key": base64.StdEncoding.EncodeToString(priv),
				"issued_at":   time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC), "expires_at": time.Date(2026, 9, 12, 12, 30, 0, 0, time.UTC),
			})
		case strings.HasSuffix(r.URL.Path, "/prompt"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stage_id": stage2, "stage_type": "acceptance", "prompt": "Validate the running instance against the criteria.",
				"prompt_hash": "deadbeef", "acceptance_criteria_ids": []string{"crit-a"},
				"acceptance_expected_head_sha": run2Head, "acceptance_issue_number": 101, "acceptance_pull_request_number": 743,
			})
		case strings.HasSuffix(r.URL.Path, "/trace"):
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": run2ID, "stage_id": stage2, "variant": r.URL.Query().Get("variant"), "content_hash": "deadbeef"})
		case strings.HasSuffix(r.URL.Path, "/acceptance"):
			b, _ := io.ReadAll(r.Body)
			captured = b
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "00000000-0000-0000-0000-000000000ccc", "stage_id": stage2, "content_hash": "feedface", "verdict": "failed"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)
	origClient := newUploadClient
	newUploadClient = func(string) uploadClient { return upload.New(backend.URL) }
	t.Cleanup(func() { newUploadClient = origClient })

	var prompt2 string
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(
		`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[` +
			`{"id":"crit-a","result":"passed","observed":"the preview lists the seeded run","expected":"the preview lists the seeded run","steps_taken":"GET /runs on the preview","repro_handle":"curl -s http://127.0.0.1:8080/v0/runs"},` +
			`{"id":"scenario:issue-101/crit-b","result":"failed","observed":"the run row omitted the acceptance stage","expected":"the run row lists the acceptance stage","steps_taken":"GET /runs/<id> on the preview","expectation_basis":"scenario:issue-101/crit-b assertions.expected","repro_handle":"curl -s http://127.0.0.1:8080/v0/runs/` + run1ID + `"}],` +
			`"target_url":"http://127.0.0.1:8080"}`)},
		onInvoke: func(_ int, inv agent.Invocation) { prompt2 = inv.Prompt }})
	var stderr2 strings.Builder
	if got := run([]string{
		"--run-id", run2ID, "--backend-url", backend.URL, "--workflow", "feature_change",
		"--stage", "acceptance", "--stage-id", stage2, "--fetch-prompt", "--working-dir", repo, "--upload-trace",
	}, &stderr2); got != exitOK {
		t.Fatalf("run 2 = %d, want exitOK:\n%s", got, stderr2.String())
	}
	for _, want := range []string{"### Regression corpus", "- scenario: scenario:issue-101/crit-b", "origin PR #742"} {
		if !strings.Contains(prompt2, want) {
			t.Errorf("run 2 prompt missing %q:\n%s", want, prompt2)
		}
	}
	if strings.Count(prompt2, "- scenario: ") != 1 {
		t.Errorf("cap 1 must serve exactly one scenario:\n%s", prompt2)
	}
	if !strings.Contains(stderr2.String(), `"corpus_size":"4"`) || !strings.Contains(stderr2.String(), `"sampled_out":"3"`) {
		t.Errorf("corpus_loaded event must report corpus 4 / sampled_out 3:\n%s", stderr2.String())
	}
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "acceptance_replay_verdict.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(captured, &got); err != nil {
		t.Fatalf("captured body: %v\n%s", err, captured)
	}
	if err := json.Unmarshal(golden, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("shipped body != shared golden:\n got %s\nwant %s", captured, golden)
	}
}

// --- credential isolation (E72.40 / #3792) run()-level cases ----------------

// Sentinels planted in the fake operator home the credential-isolation
// cross-boundary test points the RUNNER's HOME at.
const (
	credSentinelGH     = "GHHOSTSSENTINEL"
	credSentinelStore  = "GITCREDSSENTINEL"
	credSentinelGlobal = "GLOBALSENTINEL"
	credSentinelModel  = "sk-ant-model-sentinel"
)

// fakeOperatorHome builds a home holding the credential files an acceptance
// agent must not reach: gh's hosts.yml, a git credential store, and a
// .gitconfig whose credential helper is a BENIGN store (so the runner's own
// git never fails for the wrong reason) and whose user.email is a sentinel.
func fakeOperatorHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".config", "gh"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(home, ".config", "gh", "hosts.yml"),
		"github.com:\n    oauth_token: "+credSentinelGH+"\n")
	mustWrite(t, filepath.Join(home, ".git-credentials"), "https://x:"+credSentinelStore+"@github.com\n")
	mustWrite(t, filepath.Join(home, ".gitconfig"),
		"[user]\n\temail = "+credSentinelGlobal+"\n[credential]\n\thelper = store --file="+
			filepath.Join(home, ".git-credentials")+"\n")
	return home
}

// acceptanceTempEntries lists the fishhawk-acceptance-* entries directly
// under dir (the working dir and the synthetic HOME both match).
func acceptanceTempEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "fishhawk-acceptance-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// baseEnvValues returns every value env carries for key, in order.
func baseEnvValues(env []string, key string) []string {
	var out []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			out = append(out, v)
		}
	}
	return out
}

// acceptanceCredsProbeScript is the `claude` binary stand-in for
// TestRun_AcceptanceStage_ChildCannotReadHostCredentials: a REAL `sh` child
// (not a re-exec of this test binary, whose TestMain would re-pin
// GIT_CONFIG_GLOBAL and mask the git assertions). It records $HOME and its
// entry count FIRST, then its reads via $HOME and git's NORMAL config
// loading, into files under $1 (a dir outside every HOME), and emits a passed
// verdict as structured output.
const acceptanceCredsProbeScript = `out="$1"
printf '%s' "$HOME" > "$out/home"
if [ -d "$HOME" ]; then ls -A "$HOME" | wc -l > "$out/home-entries"; else echo missing > "$out/home-entries"; fi
cat "$HOME/.config/gh/hosts.yml" > "$out/read-gh" 2>&1
cat "$HOME/.git-credentials" > "$out/read-creds" 2>&1
cat "$HOME/.gitconfig" > "$out/read-gitconfig" 2>&1
git config --list --show-origin > "$out/git-list" 2>&1
git config --global --list > "$out/git-global" 2>&1
printf '%s\n' '{"type":"result","structured_output":` + passedVerdict + `,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// TestRun_AcceptanceStage_ChildCannotReadHostCredentials is the
// cross-boundary assertion for #3792: main.go's credential isolation ->
// Invocation.BaseEnv -> the REAL claudecode adapter -> a REAL child. The
// runner's HOME is a fake operator home holding credential sentinels (set
// AFTER the repo fixture is built); with an env-carried model credential the
// child must see an empty runner-created HOME, reach no sentinel via $HOME,
// and load no git config from the fake home. It also pins the success-path
// cleanup: the working dir and the synthetic HOME exist during the invoke
// and are gone after run() returns.
func TestRun_AcceptanceStage_ChildCannotReadHostCredentials(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	fake := fakeOperatorHome(t)
	t.Setenv("HOME", fake)
	// The runner's own git must not read the fake .gitconfig; acceptenv drops
	// this from the child, so only IsolateCredentials' pin protects it.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	t.Setenv(acceptanceNetSandboxEnvVar, "off")

	probeOut := t.TempDir()
	capture := &capturingInvoker{}
	origNewInvoker := newInvoker
	newInvoker = func(apiKey, _ string) agent.Invoker {
		cc := claudecode.New(apiKey)
		// The real adapter, with only the child binary replaced. The builder
		// leaves cmd.Env nil so the adapter seeds it from BaseEnv.
		cc.Cmd = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
			return exec.CommandContext(ctx, "/bin/sh", "-c", acceptanceCredsProbeScript, "sh", probeOut)
		}
		capture.inner = cc
		return capture
	}
	t.Cleanup(func() { newInvoker = origNewInvoker })
	readProbe := func(name string) string {
		b, err := os.ReadFile(filepath.Join(probeOut, name))
		if err != nil {
			t.Fatalf("probe output %s: %v (the child never ran?)", name, err)
		}
		return string(b)
	}

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if capture.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	childHome := readProbe("home")
	if childHome == fake || strings.HasPrefix(childHome, fake+string(filepath.Separator)) {
		t.Errorf("child HOME = %q is the runner's (fake operator) home", childHome)
	}
	if !strings.HasPrefix(filepath.Base(childHome), "fishhawk-acceptance-home-") {
		t.Errorf("child HOME = %q, want the runner-created synthetic home", childHome)
	}
	if n := strings.TrimSpace(readProbe("home-entries")); n != "0" {
		t.Errorf("child HOME at start has %q entries, want an existing empty dir", n)
	}
	reads := readProbe("read-gh") + readProbe("read-creds") + readProbe("read-gitconfig")
	gitList, gitGlobal := readProbe("git-list"), readProbe("git-global")
	for _, s := range []string{credSentinelGH, credSentinelStore, credSentinelGlobal} {
		if strings.Contains(reads+gitList+gitGlobal, s) {
			t.Errorf("child reached host credential sentinel %s:\nreads: %s\ngit list: %s\ngit global: %s",
				s, reads, gitList, gitGlobal)
		}
	}
	if strings.Contains(gitList, "file:"+fake) {
		t.Errorf("child git loaded config from the operator home:\n%s", gitList)
	}
	if strings.TrimSpace(gitGlobal) != "" {
		t.Errorf("child `git config --global --list` = %q, want empty", gitGlobal)
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("a passed verdict must ship")
	}

	// Cleanup on the success path: both temp dirs are gone.
	for _, dir := range []string{capture.gotInv.WorkingDir, childHome} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("acceptance temp dir %s survived run() (stat err %v)", dir, err)
		}
	}
}

// TestRun_AcceptanceStage_CredentialIsolationOff_RestoresTodaysPosture is the
// kill-switch pin: with a credential set (so auto WOULD isolate), off keeps
// the runner's HOME, adds no git pins, honours the SSH_AUTH_SOCK passthrough
// with no refusal, logs every isolation boolean false, and never creates a
// synthetic HOME.
func TestRun_AcceptanceStage_CredentialIsolationOff_RestoresTodaysPosture(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	t.Setenv(acceptanceCredentialIsolationEnvVar, "off")
	t.Setenv("FISHHAWK_ACCEPTANCE_ENV_SSH_AUTH_SOCK", "/x/agent.sock")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	withNetSandboxProbe(t, false, "net-sandbox unavailable: test-injected")
	var homesDuringInvoke []string
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)},
		onInvoke: func(_ int, _ agent.Invocation) {
			for _, e := range acceptanceTempEntries(t, tmp) {
				if strings.HasPrefix(e, "fishhawk-acceptance-home-") {
					homesDuringInvoke = append(homesDuringInvoke, e)
				}
			}
		},
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if invoker.gotInv == nil {
		t.Fatal("invocation not captured")
	}
	env := invoker.gotInv.BaseEnv
	if h := baseEnvValues(env, "HOME"); len(h) != 1 || h[0] != os.Getenv("HOME") {
		t.Errorf("HOME = %q, want exactly the runner's %q", h, os.Getenv("HOME"))
	}
	for _, pin := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		if v := baseEnvValues(env, pin); len(v) != 0 {
			t.Errorf("%s = %q under off, want absent", pin, v)
		}
	}
	if v := baseEnvValues(env, "SSH_AUTH_SOCK"); len(v) != 1 || v[0] != "/x/agent.sock" {
		t.Errorf("SSH_AUTH_SOCK = %q under off, want the passthrough /x/agent.sock", v)
	}
	out := stderr.String()
	if strings.Contains(out, `"event":"acceptance_env_refused"`) {
		t.Errorf("a passthrough was refused under off: %s", out)
	}
	if !strings.Contains(out, `"event":"acceptance_net_sandbox_unavailable"`) || !strings.Contains(out, fieldsOff) {
		t.Errorf("sandbox event lacks the off isolation fields %s: %s", fieldsOff, out)
	}
	if len(homesDuringInvoke) != 0 {
		t.Errorf("a synthetic HOME was created under off: %q", homesDuringInvoke)
	}
}

// TestRun_AcceptanceStage_CredentialIsolationAuto_NoCredential_DegradesLoudly:
// the harness default (no env-carried credential, auto) keeps the runner's
// HOME but still pins git and refuses the SSH_AUTH_SOCK passthrough, and says
// so on the sandbox event (home_isolation_skipped). It is also the
// determinism vehicle: an ambient ANTHROPIC_API_KEY leaking past
// acceptanceStageSetup's pin would flip home_isolated to true.
func TestRun_AcceptanceStage_CredentialIsolationAuto_NoCredential_DegradesLoudly(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	t.Setenv("FISHHAWK_ACCEPTANCE_ENV_SSH_AUTH_SOCK", "/x/agent.sock")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	withNetSandboxProbe(t, false, "net-sandbox unavailable: test-injected")
	var homesDuringInvoke []string
	invoker := &fakeInvoker{
		canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)},
		onInvoke: func(_ int, _ agent.Invocation) {
			for _, e := range acceptanceTempEntries(t, tmp) {
				if strings.HasPrefix(e, "fishhawk-acceptance-home-") {
					homesDuringInvoke = append(homesDuringInvoke, e)
				}
			}
		},
	}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, fieldsNoCredEnvOnly) {
		t.Errorf("sandbox event lacks the loud degradation fields %s: %s", fieldsNoCredEnvOnly, out)
	}
	env := invoker.gotInv.BaseEnv
	if h := baseEnvValues(env, "HOME"); len(h) != 1 || h[0] != os.Getenv("HOME") {
		t.Errorf("HOME = %q, want the runner's %q (auto without a credential keeps it)", h, os.Getenv("HOME"))
	}
	if v := baseEnvValues(env, "GIT_CONFIG_GLOBAL"); len(v) != 1 || v[0] != os.DevNull {
		t.Errorf("GIT_CONFIG_GLOBAL = %q, want the /dev/null pin", v)
	}
	if v := baseEnvValues(env, "GIT_CONFIG_NOSYSTEM"); len(v) != 1 || v[0] != "1" {
		t.Errorf("GIT_CONFIG_NOSYSTEM = %q, want the 1 pin", v)
	}
	if v := baseEnvValues(env, "SSH_AUTH_SOCK"); len(v) != 0 {
		t.Errorf("SSH_AUTH_SOCK = %q, want the passthrough refused", v)
	}
	if !strings.Contains(out, `"event":"acceptance_env_refused"`) || !strings.Contains(out, `"SSH_AUTH_SOCK"`) {
		t.Errorf("missing acceptance_env_refused naming SSH_AUTH_SOCK: %s", out)
	}
	if len(homesDuringInvoke) != 0 {
		t.Errorf("a synthetic HOME was created without a credential: %q", homesDuringInvoke)
	}
	if fu.gotAcceptanceArgs == nil {
		t.Error("verdict must ship on the degraded path")
	}
}

// TestRun_AcceptanceStage_CredentialIsolation_ProfileCarriesDenies pins the
// main.go hand-off of the decision into configureAcceptanceNetSandbox: with
// a credential and the sandbox available, the spawn's profile carries the
// keychain mach-lookup deny and the event says so.
func TestRun_AcceptanceStage_CredentialIsolation_ProfileCarriesDenies(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, "", credSentinelModel, "")
	withNetSandboxProbe(t, true, "")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"home_isolated":true,"keychain_denied":true,"ssh_agent_denied":true,"credential_files_denied":true`) {
		t.Errorf("applied event lacks the credential denies: %s", stderr.String())
	}
	w := invoker.gotInv.ExecWrapper
	if len(w) != 3 || !strings.Contains(w[2], machLookupClause) {
		t.Errorf("profile lacks the keychain deny %s: %q", machLookupClause, w)
	}
}

// TestRun_AcceptanceStage_CredentialIsolationInvalidMode_FailsPreSpawn: a
// misspelled knob fails category-C before any spawn.
func TestRun_AcceptanceStage_CredentialIsolationInvalidMode_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	t.Setenv(acceptanceCredentialIsolationEnvVar, "strict")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_credential_isolation_config","category":"C"`) {
		t.Errorf("missing category-C acceptance_credential_isolation_config: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a config failure")
	}
	if left := acceptanceTempEntries(t, tmp); len(left) != 0 {
		t.Errorf("pre-spawn failure leaked acceptance temp dirs: %q", left)
	}
}

// TestRun_AcceptanceStage_CredentialIsolationRequire_NoCredential_FailsPreSpawn:
// require with no env-carried model credential fails category-C naming the
// `claude setup-token` remediation, before any spawn.
func TestRun_AcceptanceStage_CredentialIsolationRequire_NoCredential_FailsPreSpawn(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	t.Setenv(acceptanceCredentialIsolationEnvVar, "require")
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	out := stderr.String()
	if !strings.Contains(out, `"reason":"acceptance_credential_isolation_required","category":"C"`) ||
		!strings.Contains(out, "claude setup-token") || !strings.Contains(out, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Errorf("missing category-C acceptance_credential_isolation_required naming the remediation: %s", out)
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called on a require failure")
	}
}

// TestRun_AcceptanceStage_HomeCreateError_FailsAndRemovesWorkdir: a failure
// creating ONLY the synthetic HOME (the working dir was already made) fails
// category-C acceptance_home before any spawn, and the working dir is
// removed.
func TestRun_AcceptanceStage_HomeCreateError_FailsAndRemovesWorkdir(t *testing.T) {
	_, fu, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	var workdirsAtHomeCreate []string
	orig := acceptanceHomeMkdirTemp
	acceptanceHomeMkdirTemp = func(string, string) (string, error) {
		workdirsAtHomeCreate = acceptanceTempEntries(t, tmp)
		return "", errors.New("mkdir: injected home-create failure")
	}
	t.Cleanup(func() { acceptanceHomeMkdirTemp = orig })
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	got := run(args, &stderr)
	if got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 {
		t.Errorf("agent invoked %d times, want 0", invoker.callIdx)
	}
	if !strings.Contains(stderr.String(), `"reason":"acceptance_home","category":"C"`) ||
		!strings.Contains(stderr.String(), "injected home-create failure") {
		t.Errorf("missing category-C acceptance_home: %s", stderr.String())
	}
	if fu.gotAcceptanceArgs != nil {
		t.Error("ShipAcceptance must not be called when the home cannot be created")
	}
	if len(workdirsAtHomeCreate) != 1 {
		t.Fatalf("precondition: want the working dir created before the HOME, saw %q", workdirsAtHomeCreate)
	}
	if left := acceptanceTempEntries(t, tmp); len(left) != 0 {
		t.Errorf("the working dir survived the acceptance_home failure: %q", left)
	}
}

// withRecordedAcceptanceHome wraps the synthetic-HOME seam so a test learns
// the path the runner created.
func withRecordedAcceptanceHome(t *testing.T) *string {
	t.Helper()
	var created string
	orig := acceptanceHomeMkdirTemp
	acceptanceHomeMkdirTemp = func(dir, pattern string) (string, error) {
		p, err := orig(dir, pattern)
		created = p
		return p, err
	}
	t.Cleanup(func() { acceptanceHomeMkdirTemp = orig })
	return &created
}

// TestRun_AcceptanceStage_TempDirsRemoved_VerdictMissing: the category-B
// return path removes the working dir and the synthetic HOME.
func TestRun_AcceptanceStage_TempDirsRemoved_VerdictMissing(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	home := withRecordedAcceptanceHome(t)
	var workdir string
	withFakeInvoker(t, &fakeInvoker{
		canned:   agent.Result{OK: true},
		onInvoke: func(_ int, inv agent.Invocation) { workdir = inv.WorkingDir },
	})

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"category":"B"`) {
		t.Fatalf("precondition: want the category-B verdict-missing path: %s", stderr.String())
	}
	if workdir == "" || *home == "" {
		t.Fatalf("precondition: workdir %q / home %q not created", workdir, *home)
	}
	for _, dir := range []string{workdir, *home} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("acceptance temp dir %s survived the category-B return (stat err %v)", dir, err)
		}
	}
}

// TestRun_AcceptanceStage_TempDirsRemoved_Cancelled: a cancel landing while
// the agent runs (the SIGTERM chain) still removes both temp dirs.
func TestRun_AcceptanceStage_TempDirsRemoved_Cancelled(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	home := withRecordedAcceptanceHome(t)
	cancel := withCancelableRunnerContext(t)
	var workdir string
	var existedDuringInvoke bool
	withFakeInvoker(t, &fakeInvoker{
		canned:    agent.Result{OK: false, FailureCategory: "A", FailureReason: "cancelled mid-stage"},
		returnErr: context.Canceled,
		onInvoke: func(_ int, inv agent.Invocation) {
			workdir = inv.WorkingDir
			_, werr := os.Stat(workdir)
			_, herr := os.Stat(*home)
			existedDuringInvoke = werr == nil && herr == nil
			cancel()
		},
	})

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitCancelled {
		t.Fatalf("run = %d, want exitCancelled:\n%s", got, stderr.String())
	}
	if !existedDuringInvoke {
		t.Fatalf("precondition: workdir %q / home %q must exist during the invoke", workdir, *home)
	}
	for _, dir := range []string{workdir, *home} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("acceptance temp dir %s survived the cancelled return (stat err %v)", dir, err)
		}
	}
}

// TestRun_AcceptanceStage_TempDirsRemoved_PreSpawnFailure: a failure AFTER
// both temp dirs exist but before any spawn (net sandbox require +
// unavailable) leaves no fishhawk-acceptance-* entry behind.
func TestRun_AcceptanceStage_TempDirsRemoved_PreSpawnFailure(t *testing.T) {
	_, _, args := acceptanceStageSetup(t)
	pinAcceptanceModelCredentials(t, credSentinelModel, "", "")
	t.Setenv(acceptanceNetSandboxEnvVar, "require")
	withNetSandboxProbe(t, false, "net-sandbox unavailable: test-injected")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	home := withRecordedAcceptanceHome(t)
	invoker := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
	withFakeInvoker(t, invoker)

	var stderr strings.Builder
	if got := run(args, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if invoker.callIdx != 0 || !strings.Contains(stderr.String(), `"reason":"acceptance_net_sandbox_required"`) {
		t.Fatalf("precondition: want the pre-spawn net-sandbox failure: %s", stderr.String())
	}
	if *home == "" || filepath.Dir(*home) != tmp {
		t.Fatalf("precondition: the synthetic HOME %q was not created under %s", *home, tmp)
	}
	if left := acceptanceTempEntries(t, tmp); len(left) != 0 {
		t.Errorf("pre-spawn failure leaked acceptance temp dirs: %q", left)
	}
}

const watchDocs = "check docs/acceptance-preview.md, runner/README.md, runner/cmd/fishhawk-runner/README.md and docs/ARCHITECTURE.md"

// Exercise the real classifier and worker. The gate gets one match. After
// that the target supplies no identity until the test restores it. Advancing
// one interval waits for the complete cycle (including confirmation).
type runWatchFixture struct {
	hits        atomic.Int64
	healthy     atomic.Bool
	tick, ready chan struct{}
	onConfirm   func()
	watches     []*acceptanceTargetWatch
	torn        string
	ships       *[]string
}

func newRunWatchFixture(t *testing.T, fu *fakeUploader, head string) *runWatchFixture {
	t.Helper()
	clearLegacyPreviewEnv(t)
	oldDir := acceptanceTreeDir
	acceptanceTreeDir = t.TempDir()
	t.Cleanup(func() { acceptanceTreeDir = oldDir })
	f := &runWatchFixture{tick: make(chan struct{}), ready: make(chan struct{}, 1), torn: markerPath(t)}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(f.torn); !os.IsNotExist(err) {
			t.Error("probe after teardown")
		}
		if f.hits.Add(1) == 1 || f.healthy.Load() {
			_, _ = fmt.Fprintf(w, `{"git_sha":%q}`, head)
		} else {
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(ts.Close)
	fu.promptResp.EgressTargetHosts = []string{hostOf(ts)}
	fu.promptResp.AcceptanceExpectedHeadSHA = head
	t.Setenv(previewTeardownCmdEnv, "echo torn >> "+f.torn)
	f.ships = markerAtShip(fu, f.torn)

	old := startAcceptanceTargetWatch
	t.Cleanup(func() { startAcceptanceTargetWatch = old })
	startAcceptanceTargetWatch = func(ctx context.Context, seed targetWatchSeed, probe targetWatchProbe) *acceptanceTargetWatch {
		if seed.authority != hostOf(ts) || seed.expectedSHA != head || !seed.everVerified || f.hits.Load() != 1 {
			t.Errorf("watch started with %+v after %d requests, want gate match only", seed, f.hits.Load())
		}
		wait := func(ctx context.Context, d time.Duration) bool {
			if d != targetWatchInterval {
				if f.onConfirm != nil {
					f.onConfirm()
				}
				return ctx.Err() == nil // confirmation
			}
			f.ready <- struct{}{}
			select {
			case <-f.tick:
				return true
			case <-ctx.Done():
				if _, err := os.Stat(f.torn); !os.IsNotExist(err) {
					t.Error("worker still running after teardown")
				}
				return false
			}
		}
		w := newAcceptanceTargetWatch(ctx, seed, probe, time.Now, wait)
		f.watches = append(f.watches, w)
		t.Cleanup(func() { w.stop(false) })
		f.waitReady(t)
		return w
	}
	return f
}

func (f *runWatchFixture) waitReady(t *testing.T) {
	t.Helper()
	select {
	case <-f.ready:
	case <-time.After(scaledD(5 * time.Second)):
		t.Fatal("watch did not arm its interval")
	}
}

func (f *runWatchFixture) cycle(t *testing.T) {
	t.Helper()
	select {
	case f.tick <- struct{}{}:
	case <-time.After(scaledD(5 * time.Second)):
		t.Fatal("no watch waiting for an interval")
	}
	f.waitReady(t)
}

func (f *runWatchFixture) check(t *testing.T, starts int, hits int64, teardown bool) {
	t.Helper()
	if len(f.watches) != starts || f.hits.Load() != hits {
		t.Errorf("watch starts/probes = %d/%d, want %d/%d (%s)", len(f.watches), f.hits.Load(), starts, hits, watchDocs)
	}
	for _, w := range f.watches {
		select {
		case <-w.done:
		default:
			t.Error("watch still live when run returned", watchDocs)
		}
	}
	want := ""
	if teardown {
		want = "torn\n"
		if len(*f.ships) > 0 && (*f.ships)[0] != "trace:true" {
			t.Errorf("teardown incomplete at first ship: %v (%s)", *f.ships, watchDocs)
		}
	}
	if got := readMarker(t, f.torn); got != want {
		t.Errorf("teardown marker %q, want %q", got, want)
	}
}

// Inspect both uploaded packs even on failure. A model result event is
// history, never a substitute for the runner's acceptance_evidence.
func checkRunWatchTraces(t *testing.T, fu *fakeUploader, log, phase string, count int, agentFailed bool, evidence func(string, []byte)) {
	t.Helper()
	const lost = "acceptance_target_lost"
	var want map[string]any
	n := 0
	if phase != "" {
		n = 1
	}
	lines := logLines(log, lost)
	if len(lines) != n {
		t.Errorf("loss logs = %d, want %d", len(lines), n)
	}
	if len(lines) == 1 {
		var fields map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &fields); err != nil {
			t.Error(err)
		}
		stamp, _ := fields["time"].(string)
		when, err := time.Parse(time.RFC3339Nano, stamp)
		want = map[string]any{"event": lost, "time": stamp, "phase": phase, "outcome": "unverifiable",
			"run_id": acceptanceTestRunID, "stage_id": acceptanceTestStageID, "demoted_count": float64(count)}
		if err != nil || when.IsZero() || !strings.HasSuffix(stamp, "Z") || !reflect.DeepEqual(fields, want) {
			t.Errorf("loss log %v, want %v", fields, want)
		}
		delete(want, "event")
		want["check"] = lost
	}
	if len(fu.gotShipCalls) != 2 {
		t.Errorf("trace calls = %d, want raw and redacted", len(fu.gotShipCalls))
	}
	for i, call := range fu.gotShipCalls {
		if (i == 0 && call.Variant != "raw") || (i == 1 && call.Variant != "redacted") {
			t.Errorf("trace %d variant %s", i, call.Variant)
		}
		m, events, _, err := openBundleForTest(call.Bundle)
		if err != nil {
			t.Errorf("open %s: %v", call.Variant, err)
			continue
		}
		if m.AgentFailed != agentFailed || m.AgentFailureCategory != "" || (!agentFailed && m.AgentFailureReason != "") {
			t.Errorf("%s agent_failed=%t reason=%q override=%q, want agent_failed=%t", call.Variant, m.AgentFailed, m.AgentFailureReason, m.AgentFailureCategory, agentFailed)
		}
		losses, reports := 0, 0
		for _, e := range events {
			switch e.Kind {
			case "policy_event":
				var fields map[string]any
				if json.Unmarshal(e.Data, &fields) == nil && fields["check"] == lost {
					losses++
					if !reflect.DeepEqual(fields, want) || e.Timestamp.UTC().Format(time.RFC3339Nano) != fields["time"] {
						t.Errorf("%s loss = %s, want %v", call.Variant, e.Data, want)
					}
				}
			case "acceptance_evidence":
				reports++
				if evidence != nil {
					evidence(call.Variant, e.Data)
				}
			}
		}
		if losses != n || reports > 1 || (reports == 1) != (evidence != nil) {
			t.Errorf("%s loss events=%d (want %d), acceptance_evidence=%d (wanted=%t) (%s)", call.Variant, losses, n, reports, evidence != nil, watchDocs)
		}
	}
}

func checkWatchRow(t *testing.T, where string, body []byte, id, result string) {
	t.Helper()
	var v struct {
		Verdict  string
		Criteria []acceptanceCriterionResult
	}
	if json.Unmarshal(body, &v) != nil || v.Verdict != "passed" || len(v.Criteria) == 0 ||
		v.Criteria[0].ID != id || v.Criteria[0].Result != result ||
		(result == "undecidable" && !bytes.Contains(v.Criteria[0].UndecidableReason, []byte("Runner-confirmed target loss"))) {
		t.Errorf("%s want passed envelope with %s %s, got %.300s (%s)", where, id, result, body, watchDocs)
	}
}

func TestRun_AcceptanceStage_TargetWatch(t *testing.T) {
	for _, name := range []string{
		"noTarget", "preSpawnRefusal", "earlyReturn", "finalOnly", "periodicRecovered",
		"cancelled", "agentFailure", "shortFailure", "zeroPass", "healthy", "redaction", "smallerLimit",
	} {
		t.Run(name, func(t *testing.T) {
			repo, fu, args := acceptanceStageSetup(t)
			f := newRunWatchFixture(t, fu, gitHead(t, repo))
			inv := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
			wantExit, starts, invokes, ships := exitOK, 1, 1, 1
			hits, teardown := int64(3), true
			phase, count, result := "final", 1, "undecidable"
			secret := "ghp_" + strings.Repeat("b", 36)
			const middle = "middle-evidence-sentinel"
			switch name {
			case "noTarget":
				fu.promptResp.EgressTargetHosts = nil
				starts, hits, teardown = 0, 0, false
				phase, count, result = "", 0, "passed"
			case "preSpawnRefusal":
				fu.promptResp.AcceptanceExpectedHeadSHA = "not-the-admitted-head"
				wantExit, starts, hits, invokes, ships = exitFailure, 0, 1, 0, 0
			case "earlyReturn":
				if err := os.MkdirAll(filepath.Join(acceptanceKeyedVerdictPath(), "child"), 0700); err != nil {
					t.Fatal(err)
				}
				wantExit, hits, invokes, ships = exitFailure, 1, 0, 0
			case "periodicRecovered":
				inv.onInvoke = func(int, agent.Invocation) {
					f.cycle(t)
					f.healthy.Store(true)
					f.cycle(t)
				}
				phase, hits = "periodic", 4
			case "cancelled":
				cancel := withCancelableRunnerContext(t)
				inv.onInvoke = func(int, agent.Invocation) { cancel() }
				inv.canned = agent.Result{FailureCategory: "A", FailureReason: "cancelled"}
				inv.returnErr = context.Canceled
				wantExit, hits, ships, phase, count = exitCancelled, 1, 0, "", 0
			case "agentFailure", "shortFailure":
				if name == "agentFailure" {
					inv.onInvoke = func(int, agent.Invocation) { f.cycle(t) }
					phase = "periodic"
				} else {
					hits, phase = 1, ""
				}
				inv.canned = agent.Result{FailureCategory: "A", FailureReason: "agent failed"}
				inv.returnErr = agent.ErrAgentFailed
				wantExit, ships, count = exitFailure, 0, 0
			case "zeroPass":
				inv.canned.StructuredOutput = []byte(`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","Result":"skipped"}]}`)
				count, result = 0, "skipped"
			case "healthy":
				f.healthy.Store(true)
				phase, count, result, hits = "", 0, "passed", 2
			case "redaction":
				withKnownValues(t, redaction.KnownValue{Name: "ACC_TOKEN", Value: knownTestValue()})
				inv.canned.StructuredOutput = []byte(`{"verdict":"passed","criteria":[{"id":"AC1","result":"passed","observed":"` + secret + " " + knownTestValue() + `"}]}`)
			case "smallerLimit":
				t.Setenv(previewTeardownCmdEnv, "")
				teardown = false
				inv.canned.StructuredOutput = oversizedAcceptanceVerdict(t, 54000, middle)
				fu.acceptanceLimitBytes = 4000
				ships = 2
			}
			withFakeInvoker(t, inv)
			var log strings.Builder
			code := run(args, &log)
			if code != wantExit || inv.callIdx != invokes || len(fu.acceptanceBodies) != ships {
				t.Errorf("exit/invocations/verdicts = %d/%d/%d, want %d/%d/%d\n%s", code, inv.callIdx, len(fu.acceptanceBodies), wantExit, invokes, ships, log.String())
			}
			f.check(t, starts, hits, teardown)
			if invokes == 0 {
				reason := acceptanceReasonTargetStale
				if name == "earlyReturn" {
					reason = "acceptance_stale_verdict_clear"
				}
				assertRunnerFailed(t, log.String(), reason)
				return
			}
			if ships == 0 {
				checkRunWatchTraces(t, fu, log.String(), phase, count, true, nil)
				return
			}
			check := func(where string, body []byte) {
				checkWatchRow(t, where, body, "AC1", result)
				if name == "zeroPass" && (bytes.Contains(body, []byte(`"Result"`)) || bytes.Contains(body, []byte(`"result":"passed"`))) {
					t.Errorf("%s retained shadow pass: %s", where, body)
				}
				if name == "redaction" && (bytes.Contains(body, []byte(secret)) || bytes.Contains(body, []byte(knownTestValue())) ||
					!bytes.Contains(body, []byte(knownMarker)) || bytes.Count(body, []byte("[REDACTED:")) < 2) {
					t.Errorf("%s missing scrubbed observation", where)
				}
				if name == "smallerLimit" && bytes.Contains(body, []byte(middle)) != (where != "wire") {
					t.Errorf("%s expected full evidence only in packs", where)
				}
			}
			checkRunWatchTraces(t, fu, log.String(), phase, count, false, check)
			for i, body := range fu.acceptanceBodies {
				check("wire", body)
				if name == "smallerLimit" && ((len(body) > fu.acceptanceLimitBytes) != (i == 0) || len(body) > upload.MaxAcceptanceVerdictBytes || !bytes.Contains(body, []byte("truncated"))) {
					t.Errorf("unexpected bounded attempt %d size %d", i+1, len(body))
				}
			}
		})
	}
}

// Keep the report eligible for persistence and supply a real transcript.
// A fall-through on error can therefore change both deliveries and the ref.
const (
	watchPass       = `{"verdict":"passed","criteria":{"run-readable":{"result":"passed","steps_taken":"GET /runs/101","expected":"widget run","observed":"widget run 101"}}}`
	watchTranscript = `{"criteria":[{"id":"run-readable","requests":[{"method":"GET","path":"/runs/101","status":200,"elapsed_ms":13}],"assertion":"run exists","outcome":"passed","wall_ms":19}]}`
	watchLedger     = "acceptance/scenarios/retired.yaml"
)

func watchRetirementSetup(t *testing.T, report string) (string, *fakeUploader, []string, *runWatchFixture) {
	t.Helper()
	_, origin, fu, args := acceptanceReplayStageSetup(t)
	p := fu.promptResp
	p.AcceptanceCriteriaIDs = []string{"run-readable"}
	p.AcceptanceCriteria = []upload.AcceptanceCriterionEntry{{ID: "run-readable", Statement: "Read the widget run", Drivable: true}}
	f := newRunWatchFixture(t, fu, p.AcceptanceExpectedHeadSHA)
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}, onInvoke: func(int, agent.Invocation) {
		if report != "" {
			mustWrite(t, acceptanceKeyedVerdictPath(), report)
		}
		mustWrite(t, acceptanceTranscriptPath(acceptanceTestRunID, acceptanceTestStageID), watchTranscript)
	}})
	return origin, fu, args, f
}

// Only record deliveries the real upload client could make with this context.
type watchContextUploader struct{ *fakeUploader }

func (u watchContextUploader) ShipTrace(ctx context.Context, args upload.ShipArgs) (*upload.ShipResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.fakeUploader.ShipTrace(ctx, args)
}

func (u watchContextUploader) ShipAcceptance(ctx context.Context, args upload.ShipAcceptanceArgs) (*upload.ShipAcceptanceResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.fakeUploader.ShipAcceptance(ctx, args)
}

func TestRun_AcceptanceStage_CancelDuringFinalConfirmation(t *testing.T) {
	origin, fu, args, f := watchRetirementSetup(t, watchPass)
	// No periodic tick is released. Only a successful invocation starts
	// the final probe, whose first miss enters the confirmation wait.
	f.onConfirm = withCancelableRunnerContext(t)
	newUploadClient = func(string) uploadClient { return watchContextUploader{fu} }

	var log strings.Builder
	code := run(args, &log)
	f.check(t, 1, 2, true)
	if code != exitCancelled || len(logLines(log.String(), "runner_cancelled")) != 1 || len(logLines(log.String(), "acceptance_target_lost")) != 0 {
		t.Errorf("want cancellation without confirmed loss, exit=%d\n%s", code, log.String())
	}
	if len(fu.gotShipCalls) != 0 || len(fu.shipCallOrder) != 0 || pushedReport(fu) != nil {
		t.Errorf("delivery after cancellation: traces=%d evidence=%v pushed=%t", len(fu.gotShipCalls), fu.shipCallOrder, pushedReport(fu) != nil)
	}
	if head := tgit(t, origin, "rev-parse", fu.promptResp.AcceptanceRunBranch); head != fu.promptResp.AcceptanceExpectedHeadSHA {
		t.Errorf("cancellation changed scenario branch to %s", head)
	}
}

func TestRun_AcceptanceStage_DemotionFailure(t *testing.T) {
	for _, fault := range []string{"decode", "rewrite", "revalidation", "partialResult"} {
		t.Run(fault, func(t *testing.T) {
			checkTargetLossFailure(t, watchPass, "acceptance_verdict_demotion_failed", fault)
		})
	}
}

func TestRun_AcceptanceStage_TargetLossInvalid(t *testing.T) {
	for _, tc := range []struct{ name, report, reason string }{
		{"missing", "", "acceptance_verdict_missing"},
		{"malformed", `{"verdict":`, "acceptance_verdict_invalid"},
		{"unknownID", `{"verdict":"passed","criteria":[{"id":"not-served","result":"passed"}]}`, "acceptance_verdict_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkTargetLossFailure(t, tc.report, tc.reason, "") })
	}
}

func checkTargetLossFailure(t *testing.T, report, reason, fault string) {
	t.Helper()
	origin, fu, args, f := watchRetirementSetup(t, report)
	p := fu.promptResp
	branch := p.AcceptanceRunBranch
	tree := tgit(t, origin, "ls-tree", "-r", branch)
	old := demoteOnTargetLoss
	t.Cleanup(func() { demoteOnTargetLoss = old })
	calls := 0
	demoteOnTargetLoss = func(body []byte, ids []string, loss *acceptanceTargetLoss) ([]byte, int, error) {
		calls++
		const normalized = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"passed","observed":"widget run 101","expected":"widget run","steps_taken":"GET /runs/101"}]}`
		if string(body) != normalized || !slices.Equal(ids, []string{"run-readable"}) || loss == nil || loss.phase != "final" || loss.outcome != probeUnverifiable {
			t.Errorf("expected normalized pass before replay and confirmed loss, got %s ids=%v loss=%+v", body, ids, loss)
		}
		var out []byte
		var count int
		var err error
		var want string
		switch fault {
		case "decode":
			want = "decode verdict for target loss"
			out, count, err = old(body[:len(body)-1], ids, loss)
		case "rewrite":
			want = "rewrite verdict for target loss"
			rewritten, n, inner := old(body, ids, loss)
			var fields map[string]any
			if inner != nil || n != 1 || json.Unmarshal(rewritten, &fields) != nil {
				t.Fatalf("expected one demoted pass before marshal fault: n=%d err=%v", n, inner)
			}
			fields["criteria"] = json.RawMessage("[")
			out, count, err = encodeDemotedVerdict(fields, n, ids)
		case "revalidation":
			want = "revalidate verdict after target loss"
			out, count, err = old(body, []string{"disjoint"}, loss)
		case "partialResult":
			return body, 7, errors.New("untrusted-demotion-detail")
		default:
			t.Error("demoter reached on invalid evidence")
			return old(body, ids, loss)
		}
		if out != nil || count != 0 || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s fault returned %s count=%d err=%v, want %s and no output", fault, out, count, err, want)
		}
		return out, count, fmt.Errorf("untrusted-demotion-detail: %w", err)
	}
	var log strings.Builder
	code := run(args, &log)
	out := log.String()
	if code != exitFailure {
		t.Errorf("run exit %d, want exitFailure", code)
	}
	if (fault != "" && calls != 1) || (fault == "" && calls != 0) {
		t.Errorf("demoter calls=%d for fault %q", calls, fault)
	}
	var completed struct {
		Outcome, Category, Reason string
		ErrClass                  string `json:"err_class"`
	}
	lines := logLines(out, "runner_completed")
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &completed) != nil ||
		completed.Outcome != "failed" || completed.Category != "B" || completed.ErrClass != "other" ||
		!strings.HasPrefix(completed.Reason, reason) {
		t.Errorf("want failed category B %s, got %v (%s)", reason, lines, watchDocs)
	}
	if len(logLines(out, reason)) != 1 || strings.Contains(out, "untrusted-demotion-detail") {
		t.Errorf("missing or unsafe %s diagnostic:\n%s", reason, out)
	}
	f.check(t, 1, 3, true)
	checkRunWatchTraces(t, fu, out, "final", 0, false, nil)
	if len(fu.shipCallOrder) != 0 || fu.gotTranscriptArgs != nil || fu.gotAcceptanceArgs != nil || strings.Contains(out, `"event":"acceptance_transcript_`) {
		t.Errorf("unexpected capture or delivery after %s: %v", reason, fu.shipCallOrder)
	}
	if dr := dropReport(fu); len(fu.gotPRCalls) != 1 || dr == nil || dr.Reason != reason || !slices.Equal(dr.RetiredScenarios, p.AcceptanceRetiredScenarios) || pushedReport(fu) != nil {
		t.Errorf("expected only retirement drop %q, got %d reports, pushed=%t", reason, len(fu.gotPRCalls), pushedReport(fu) != nil)
	}
	head := tgit(t, origin, "rev-parse", branch)
	after := tgit(t, origin, "ls-tree", "-r", branch)
	if head != p.AcceptanceExpectedHeadSHA || after != tree || strings.Contains(after, watchLedger) {
		t.Errorf("private ref/tree changed: %s\n%s", head, after)
	}
}

func TestRun_AcceptanceStage_TargetLossPersistence(t *testing.T) {
	for _, name := range []string{"healthy", "retirementOnly", "replay"} {
		t.Run(name, func(t *testing.T) {
			report := watchPass
			if name == "replay" {
				report = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"passed"},{"id":"scenario:issue-7/crit-c","result":"passed"}]}`
			}
			origin, fu, args, f := watchRetirementSetup(t, report)
			p := fu.promptResp
			phase, count, result := "final", 1, "undecidable"
			hits := int64(3)
			if name == "healthy" {
				f.healthy.Store(true)
				phase, count, result, hits = "", 0, "passed", 2
				old := demoteOnTargetLoss
				t.Cleanup(func() { demoteOnTargetLoss = old })
				demoteOnTargetLoss = func(b []byte, ids []string, l *acceptanceTargetLoss) ([]byte, int, error) {
					t.Error("healthy target reached demoter")
					return old(b, ids, l)
				}
			}
			if name == "replay" {
				p.AcceptanceRetiredScenarios = nil
				count = 2
			}
			var log strings.Builder
			if code := run(args, &log); code != exitOK {
				t.Errorf("run=%d\n%s", code, log.String())
			}
			f.check(t, 1, hits, true)
			check := func(where string, body []byte) {
				checkWatchRow(t, where, body, "run-readable", result)
				var v struct {
					Criteria   []acceptanceCriterionResult
					Replay     scenario.ReplaySet
					Transcript *upload.AcceptanceTranscriptRef
				}
				if json.Unmarshal(body, &v) != nil || (v.Transcript != nil) != (where == "wire") || (name == "replay" && (v.Replay.CorpusSize != 1 || v.Replay.Served != 1)) ||
					(name != "replay" && (v.Replay.CorpusSize != 0 || v.Replay.RetiredExcluded != 1)) {
					t.Errorf("%s missing replay or wrong transcript reference: %s", where, body)
				}
				if name == "replay" && (len(v.Criteria) != 2 || v.Criteria[1].ID != "scenario:issue-7/crit-c" || v.Criteria[1].Result != "undecidable" || len(v.Criteria[1].UndecidableReason) == 0 ||
					len(v.Replay.Scenarios) != 1 || v.Replay.Scenarios[0].ScenarioID != v.Criteria[1].ID) {
					t.Errorf("%s missed replay demotion or attribution: %s", where, body)
				}
			}
			checkRunWatchTraces(t, fu, log.String(), phase, count, false, check)
			if !slices.Equal(fu.shipCallOrder, []string{"transcript", "acceptance"}) || fu.gotTranscriptArgs == nil || !bytes.Contains(fu.gotTranscriptArgs.Body, []byte(`"outcome":"passed"`)) {
				t.Errorf("want original passing transcript then verdict, deliveries=%v", fu.shipCallOrder)
			}
			for _, body := range fu.acceptanceBodies {
				check("wire", body)
			}
			head := tgit(t, origin, "rev-parse", p.AcceptanceRunBranch)
			if name == "replay" {
				if head != p.AcceptanceExpectedHeadSHA || pushedReport(fu) != nil {
					t.Error("withdrawn replay changed corpus")
				}
				return
			}
			var wantIDs []string
			files := watchLedger
			if name == "healthy" {
				wantIDs = []string{"scenario:issue-101/run-readable"}
				files = "acceptance/scenarios/issue-101/run-readable.yaml\n" + files
			}
			if pr := pushedReport(fu); pr == nil || dropReport(fu) != nil || !slices.Equal(pr.ScenarioIDs, wantIDs) ||
				!slices.Equal(pr.RetiredScenarios, p.AcceptanceRetiredScenarios) || pr.HeadSHA != head || pr.BaseSHA != p.AcceptanceExpectedHeadSHA {
				t.Errorf("want push of %v and retirement at %s\n%s", wantIDs, head, log.String())
			}
			ledger, err := ledgerAt(t.Context(), origin, head, watchLedger)
			changed := tgit(t, origin, "diff", "--name-only", p.AcceptanceExpectedHeadSHA, head)
			if err != nil || !slices.Equal(ledger, p.AcceptanceRetiredScenarios) || changed != files {
				t.Errorf("private origin changed %q, want %q, ledger=%v err=%v", changed, files, ledger, err)
			}
		})
	}
}

// The log is serialized separately from the event. Local CLI IDs are not
// limited to the UUIDs the backend dispatches. Exercise each bound without
// exceeding the filesystem's limit for a keyed verdict filename.
func TestRun_AcceptanceStage_TargetLossLogBounds(t *testing.T) {
	for flag, key := range map[string]string{"--run-id": "run_id", "--stage-id": "stage_id"} {
		t.Run(key, func(t *testing.T) {
			repo, fu, args := acceptanceStageSetup(t)
			f := newRunWatchFixture(t, fu, gitHead(t, repo))
			// Keep the lineage directory's eight-byte short ID ASCII.
			long := "123456789" + strings.Repeat("界", 42)
			args[slices.Index(args, flag)+1] = long
			if key == "stage_id" {
				fu.promptResp.StageID = long
			}
			withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}})
			var log strings.Builder
			if code := run(args, &log); code != exitOK {
				t.Fatalf("run=%d\n%s", code, log.String())
			}
			f.check(t, 1, 3, true)
			line := gateEventLine(t, log.String(), "acceptance_target_lost")
			var fields map[string]any
			if json.Unmarshal([]byte(line), &fields) != nil || fields[key] != long[:126] {
				t.Errorf("loss log must bound %s on rune boundaries: %s", key, line)
			}
		})
	}
}
