package bundle

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
)

// pkgSrcDir is this package's SOURCE directory, captured once at package
// initialization (#4179): `go test` runs the test binary from within the
// package's source directory (go help testflag), and package-level variables
// initialize before any test runs, so this holds even if a test later changes
// the process cwd. Fixtures anchor here, never on runtime.Caller, whose file
// name is module-relative under -trimpath and so misses every fixture. The
// repo-wide guard is backend/internal/testanchor.
var pkgSrcDir = mustGetwd()

// mustGetwd returns os.Getwd() and panics on an error, so an unresolvable
// package dir fails the test binary closed at init.
func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("pkgSrcDir: os.Getwd: %v", err))
	}
	return dir
}

// packLines builds a bundle-shaped *.jsonl.gz from the given lines.
// Tests use this rather than importing the runner's Pack to keep
// the read-side parser exercised end-to-end without crossing
// module boundaries.
func packLines(t *testing.T, lines []Line) []byte {
	t.Helper()
	var raw bytes.Buffer
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		raw.Write(b)
		raw.WriteByte('\n')
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

func makeDiffLine(t *testing.T, baseRef string, entries ...[2]string) Line {
	t.Helper()
	files := make([]gitDiffEntry, 0, len(entries))
	for _, e := range entries {
		files = append(files, gitDiffEntry{Path: e[0], Status: e[1]})
	}
	payload, err := json.Marshal(gitDiffPayload{
		Kind:     "name_status",
		BaseRef:  baseRef,
		Files:    files,
		NumFiles: len(files),
	})
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: 2, Kind: EventKindGitDiff, Data: payload}
}

// E8.5 (#163): the manifest carries the runner's category-A
// signal. ExtractManifest is the read-side surface the trace
// handler uses to branch on it.

func TestExtractManifest_HappyPath(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code",
			"agent_failed":true,
			"agent_failure_reason":"agent process exited 137 (OOM)"
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.RunID != "run-1" {
		t.Errorf("RunID = %q", got.RunID)
	}
	if !got.AgentFailed {
		t.Error("AgentFailed = false, want true")
	}
	if got.AgentFailureReason != "agent process exited 137 (OOM)" {
		t.Errorf("AgentFailureReason = %q", got.AgentFailureReason)
	}
}

func TestExtractManifest_OlderBundleParsesAgentFailedAsFalse(t *testing.T) {
	// Bundles packed before E8.5 don't carry the field at all.
	// omitempty on the runner side keeps them on-the-wire-clean;
	// the read side must default to AgentFailed=false.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code"
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.AgentFailed {
		t.Error("AgentFailed = true on a bundle without the field")
	}
}

func TestExtractManifest_CacheTokensRoundTrip(t *testing.T) {
	// ADR-044 / #1349 wire-flag lockstep: the read side must decode the exact
	// `cache_read_input_tokens` / `cache_write_input_tokens` json keys the
	// runner stamps, so the cost rollup prices the cache split. No schema-sync
	// CI guards this wire format, so this test pins the backend half.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code",
			"input_tokens":200,
			"output_tokens":80,
			"cache_read_input_tokens":400,
			"cache_write_input_tokens":150
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.CacheReadInputTokens != 400 || got.CacheWriteInputTokens != 150 {
		t.Errorf("cache split = (read %d, write %d), want (400, 150)",
			got.CacheReadInputTokens, got.CacheWriteInputTokens)
	}
	if got.InputTokens != 200 || got.OutputTokens != 80 {
		t.Errorf("token split = (%d,%d), want (200,80)", got.InputTokens, got.OutputTokens)
	}
}

func TestExtractManifest_OlderBundleParsesCacheTokensAsZero(t *testing.T) {
	// An older bundle omits the cache fields; the read side must default both
	// to 0 so the bundle is priced as no cache (#1349 back-compat).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code",
			"input_tokens":200,
			"output_tokens":80
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.CacheReadInputTokens != 0 || got.CacheWriteInputTokens != 0 {
		t.Errorf("cache split = (read %d, write %d) on a bundle without the fields, want (0, 0)",
			got.CacheReadInputTokens, got.CacheWriteInputTokens)
	}
}

func TestExtractManifest_PushFixupRoundTrips(t *testing.T) {
	// #794 wire-flag lockstep: the read side must decode the exact
	// `push_fixup` json key the runner stamps. No schema-sync CI guards this
	// wire format, so this test pins the backend half of the contract.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code",
			"push_fixup":true
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if !got.PushFixup {
		t.Error("PushFixup = false, want true")
	}
}

func TestExtractManifest_OlderBundleParsesPushFixupAsFalse(t *testing.T) {
	// An older bundle (and every non-fix-up stage) omits the field; the read
	// side must default to PushFixup=false so the prior trace-driven transition
	// is preserved.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code"
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.PushFixup {
		t.Error("PushFixup = true on a bundle without the field")
	}
}

func TestExtractManifest_RunnerKindRoundTrips(t *testing.T) {
	// #1346/ADR-045 wire-flag lockstep: the read side must decode the exact
	// `runner_kind` json key the runner stamps. No schema-sync CI guards this
	// wire format, so this test pins the backend half of the contract — the
	// reconciliation seam in handleShipTrace reads exactly this field.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code",
			"runner_kind":"local"
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.RunnerKind != "local" {
		t.Errorf("RunnerKind = %q, want %q", got.RunnerKind, "local")
	}
}

func TestExtractManifest_OlderBundleParsesRunnerKindAsEmpty(t *testing.T) {
	// A legacy bundle (older runner) omits the field; the read side must
	// default to RunnerKind="" so the trace handler treats it as no
	// self-report and skips reconciliation, preserving the creation-time hint.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{
			"bundle_schema":"v1",
			"run_id":"run-1",
			"stage_id":"stage-1",
			"agent":"claude-code"
		}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractManifest(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractManifest: %v", err)
	}
	if got.RunnerKind != "" {
		t.Errorf("RunnerKind = %q, want empty on a bundle without the field", got.RunnerKind)
	}
}

func TestExtractManifest_EmptyBundle(t *testing.T) {
	_, err := ExtractManifest(packLines(t, nil))
	if !errors.Is(err, ErrNoManifest) {
		t.Errorf("err = %v, want ErrNoManifest", err)
	}
}

func TestExtractManifest_FirstLineWrongKind(t *testing.T) {
	// First line was somehow not the manifest. Refuse cleanly so the
	// trace handler doesn't read garbage as the agent-failed flag.
	lines := []Line{
		{Seq: 1, Kind: "raw", Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	_, err := ExtractManifest(packLines(t, lines))
	if !errors.Is(err, ErrNoManifest) {
		t.Errorf("err = %v, want ErrNoManifest", err)
	}
}

func TestExtractManifest_BadJSON(t *testing.T) {
	// Hand-craft a bundle whose manifest line has an envelope that
	// parses but a `data` payload that doesn't. Going through
	// json.RawMessage on the test side won't work — Marshal
	// validates the bytes — so build the JSONL stream manually.
	var raw bytes.Buffer
	raw.WriteString(`{"seq":1,"kind":"manifest","data":{"bundle_schema": invalid}}`)
	raw.WriteByte('\n')
	raw.WriteString(`{"seq":2,"kind":"trailer","data":{}}`)
	raw.WriteByte('\n')

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	_, err := ExtractManifest(gz.Bytes())
	if err == nil {
		t.Fatal("ExtractManifest returned nil error on bad-JSON manifest")
	}
	if errors.Is(err, ErrNoManifest) || errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want a JSON parse error (not ErrNoManifest / ErrBadGzip)", err)
	}
}

func TestExtractDiff_HappyPath(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main",
			[2]string{"backend/main.go", "M"},
			[2]string{"backend/handlers.go", "A"},
		),
		{Seq: 3, Kind: "policy_event", Data: json.RawMessage(`{"check":"constraints","outcome":"valid"}`)},
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{"event_count":3,"content_hash":"abc"}`)},
	}
	bytes := packLines(t, lines)

	got, err := ExtractDiff(bytes)
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(got.ChangedFiles) != 2 {
		t.Fatalf("got %d files, want 2", len(got.ChangedFiles))
	}
	if got.ChangedFiles[0].Path != "backend/main.go" || got.ChangedFiles[0].Status != policy.StatusModified {
		t.Errorf("first file = %+v", got.ChangedFiles[0])
	}
	if got.ChangedFiles[1].Path != "backend/handlers.go" || got.ChangedFiles[1].Status != policy.StatusAdded {
		t.Errorf("second file = %+v", got.ChangedFiles[1])
	}
}

func TestExtractDiff_RoundTripsPatch(t *testing.T) {
	// The git_diff event's unified-diff patch text round-trips through
	// ExtractDiff into policy.Diff.Patch for the implement-review prompt
	// (#585). ChangedFiles is unaffected.
	patch := "diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+new\n"
	payload, err := json.Marshal(gitDiffPayload{
		Kind:           "name_status",
		BaseRef:        "origin/main",
		Files:          []gitDiffEntry{{Path: "a.go", Status: "M"}},
		NumFiles:       1,
		Patch:          patch,
		PatchTruncated: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGitDiff, Data: payload},
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if got.Patch != patch {
		t.Errorf("Patch = %q, want %q", got.Patch, patch)
	}
	// patch_truncated rides across the same wire (#2660): the
	// comment-only detector refuses a truncated patch outright, so
	// dropping the flag here would let a cut patch's comment-only prefix
	// vacuously satisfy tests_added_or_updated.
	if !got.PatchTruncated {
		t.Error("PatchTruncated = false, want true — the flag must round-trip into policy.Diff")
	}
	if len(got.ChangedFiles) != 1 || got.ChangedFiles[0].Path != "a.go" {
		t.Errorf("ChangedFiles = %+v, want single a.go", got.ChangedFiles)
	}
}

// sharedGitDiffRenameFixture reads the SHARED cross-module wire fixture
// (#2398 binding condition 3), anchored on this package's init-captured
// source dir (pkgSrcDir, #4179) — the same file the runner's
// TestMakeGitDiffEvent_RenameCarriesOldPath asserts it emits byte-for-byte.
// Decoding the runner's exact emitted bytes here (rather than a second
// hand-maintained literal) is what closes the wire seam: a runner
// serialization change the backend cannot decode fails THIS test.
func sharedGitDiffRenameFixture(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "git_diff_rename_event.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared wire fixture %s: %v", path, err)
	}
	return b
}

// TestExtractDiff_RenameOldPath is the BACKEND half of the #2398 wire seam.
// It decodes the SHARED fixture — the exact git_diff payload the runner
// emits — as a bundle's git_diff event and asserts the rename SOURCE
// (old_path) round-trips into policy.ChangedFile.OldPath, while the plain
// M row carries an empty OldPath.
func TestExtractDiff_RenameOldPath(t *testing.T) {
	fixture := sharedGitDiffRenameFixture(t)
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGitDiff, Data: json.RawMessage(fixture)},
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	want := []policy.ChangedFile{
		{Path: "internal/credstore/credstore.go", Status: policy.StatusRenamed, OldPath: "cli/internal/credstore/credstore.go"},
		{Path: "backend/internal/server/trace.go", Status: policy.StatusModified, OldPath: ""},
	}
	if len(got.ChangedFiles) != len(want) {
		t.Fatalf("got %d files, want %d: %+v", len(got.ChangedFiles), len(want), got.ChangedFiles)
	}
	for i, w := range want {
		if got.ChangedFiles[i] != w {
			t.Errorf("file %d = %+v, want %+v", i, got.ChangedFiles[i], w)
		}
	}
}

// TestExtractDiff_RenameWithoutOldPath is the legacy/consolidated case: an
// R row with NO old_path key (a pre-field bundle, or the forge-compare
// consolidated-review diff) decodes to an empty OldPath — no error, no
// fabricated default (#2398).
func TestExtractDiff_RenameWithoutOldPath(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		// R row with no old_path key at all.
		{Seq: 2, Kind: EventKindGitDiff, Data: json.RawMessage(
			`{"kind":"name_status","base_ref":"origin/main","files":[{"path":"moved.go","status":"R"}],"num_files":1}`)},
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(got.ChangedFiles) != 1 {
		t.Fatalf("got %d files, want 1: %+v", len(got.ChangedFiles), got.ChangedFiles)
	}
	if got.ChangedFiles[0].OldPath != "" {
		t.Errorf("OldPath = %q, want empty (no key → no default)", got.ChangedFiles[0].OldPath)
	}
	if got.ChangedFiles[0].Status != policy.StatusRenamed {
		t.Errorf("Status = %q, want R", got.ChangedFiles[0].Status)
	}
}

func TestExtractDiff_OlderBundleDecodesEmptyPatch(t *testing.T) {
	// A bundle WITHOUT the patch field (older runner) decodes to an
	// empty Patch — backward-compatible additive field (#585).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if got.Patch != "" {
		t.Errorf("Patch = %q, want empty for a bundle without the field", got.Patch)
	}
	// An older bundle omits patch_truncated too, which decodes to false
	// and — combined with the absent patch — lands on the detector's
	// patch_absent refusal (#2660).
	if got.PatchTruncated {
		t.Error("PatchTruncated = true, want false for a bundle without the field")
	}
	if len(got.ChangedFiles) != 1 {
		t.Errorf("ChangedFiles = %+v, want one file", got.ChangedFiles)
	}
}

func TestExtractDiff_NoDiffEvent(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "policy_event", Data: json.RawMessage(`{}`)},
	}
	_, err := ExtractDiff(packLines(t, lines))
	if !errors.Is(err, ErrNoDiffEvent) {
		t.Errorf("err = %v, want ErrNoDiffEvent", err)
	}
}

func TestExtractDiff_EmptyDiff(t *testing.T) {
	lines := []Line{
		makeDiffLine(t, "origin/main"),
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(got.ChangedFiles) != 0 {
		t.Errorf("expected empty diff, got %+v", got)
	}
}

func TestExtractDiff_LastDiffEventWins(t *testing.T) {
	// When two git_diff events appear, the LAST is authoritative (#870): the
	// runner re-emits a fresh scope-only diff after a verify-fix reinvoke, and
	// that reconciled diff is the committed tree the PR ships. Assert both the
	// file set AND the patch come from the last event, not the stale first.
	first, err := json.Marshal(gitDiffPayload{
		Kind: "name_status", BaseRef: "origin/main",
		Files:    []gitDiffEntry{{Path: "a.go", Status: "M"}},
		NumFiles: 1,
		Patch:    "diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+stale\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	last, err := json.Marshal(gitDiffPayload{
		Kind: "name_status", BaseRef: "origin/main",
		Files:    []gitDiffEntry{{Path: "b.go", Status: "M"}, {Path: "c.go", Status: "A"}},
		NumFiles: 2,
		Patch:    "diff --git a/b.go b/b.go\n@@ -1 +1 @@\n-old\n+reconciled\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := []Line{
		{Seq: 1, Kind: EventKindGitDiff, Data: first},
		{Seq: 2, Kind: EventKindGitDiff, Data: last},
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(got.ChangedFiles) != 2 || got.ChangedFiles[0].Path != "b.go" || got.ChangedFiles[1].Path != "c.go" {
		t.Errorf("expected the LAST event's file set, got %+v", got.ChangedFiles)
	}
	if got.Patch != "diff --git a/b.go b/b.go\n@@ -1 +1 @@\n-old\n+reconciled\n" {
		t.Errorf("expected the LAST event's patch, got %q", got.Patch)
	}
}

func TestExtractDiff_SingleEventBackCompat(t *testing.T) {
	// Every bundle without a reconciling reinvoke carries exactly one git_diff,
	// so last == first — last-write-wins must be identical to the old behavior.
	lines := []Line{
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if len(got.ChangedFiles) != 1 || got.ChangedFiles[0].Path != "a.go" {
		t.Errorf("single-event bundle = %+v, want one file a.go", got.ChangedFiles)
	}
}

func TestExtractDiff_BadGzip(t *testing.T) {
	_, err := ExtractDiff([]byte("not gzipped"))
	if !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
}

func TestExtractDiff_BadJSONLine(t *testing.T) {
	var raw bytes.Buffer
	raw.WriteString("not a json line\n")
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(raw.Bytes())
	_ = w.Close()

	_, err := ExtractDiff(gz.Bytes())
	if err == nil || !strings.Contains(err.Error(), "parse line") {
		t.Errorf("err = %v, want parse-line error", err)
	}
}

func TestExtractDiff_BadDiffPayload(t *testing.T) {
	// Payload is a JSON array, not the expected object shape →
	// json.Unmarshal into gitDiffPayload fails.
	lines := []Line{
		{Seq: 1, Kind: EventKindGitDiff, Data: json.RawMessage(`[1,2,3]`)},
	}
	_, err := ExtractDiff(packLines(t, lines))
	if err == nil || !strings.Contains(err.Error(), "parse git_diff payload") {
		t.Errorf("err = %v, want parse-payload error", err)
	}
}

func TestExtractScopeDrift_HappyPath(t *testing.T) {
	// The runner's scope_drift policy_event carries the undeclared paths
	// the operator may stage; ExtractScopeDrift round-trips them (#695).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		{Seq: 3, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["a_test.go","docs/x.md"]}`)},
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractScopeDrift(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractScopeDrift: %v", err)
	}
	want := []string{"a_test.go", "docs/x.md"}
	if len(got) != len(want) {
		t.Fatalf("got %d paths, want %d (%v)", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("path %d = %q, want %q", i, got[i], w)
		}
	}
}

func TestExtractScopeDrift_NoEvent(t *testing.T) {
	// No scope_drift event is the ordinary no-drift case — (nil, nil),
	// not an error. A non-drift policy_event is skipped, not mistaken.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		{Seq: 3, Kind: EventKindPolicyEvent, Data: json.RawMessage(`{"check":"constraints","outcome":"valid"}`)},
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractScopeDrift(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractScopeDrift: %v", err)
	}
	if got != nil {
		t.Errorf("got %v, want nil for a bundle with no scope_drift event", got)
	}
}

func TestExtractScopeDrift_BadGzip(t *testing.T) {
	_, err := ExtractScopeDrift([]byte("not gzipped"))
	if !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
}

func TestExtractScopeDrift_BadPayload(t *testing.T) {
	// A scope_drift policy_event whose `undeclared` is a string, not an
	// array → json.Unmarshal into scopeDriftPayload fails. The trace
	// handler WARN-degrades to nil drift, but this branch must still
	// surface the error rather than silently returning empty (#695
	// implement-review finding — distinct from the bad-gzip ReadEvents path).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":"not-an-array"}`)},
	}
	_, err := ExtractScopeDrift(packLines(t, lines))
	if err == nil || !strings.Contains(err.Error(), "parse policy_event payload") {
		t.Errorf("err = %v, want a parse-payload error", err)
	}
}

func TestExtractScopeAmendmentsFolded_HappyPath(t *testing.T) {
	// The runner's scope_amendments_folded policy_event carries the paths it
	// folded into the effective scope for this commit; ExtractScopeAmendmentsFolded
	// round-trips them (#1317). A co-present scope_drift event must NOT be
	// mistaken for the fold record (discriminated by `check`).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		{Seq: 3, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["folded.go","real_drift.go"]}`)},
		{Seq: 4, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_amendments_folded","added":["folded.go"]}`)},
		{Seq: 5, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractScopeAmendmentsFolded: %v", err)
	}
	want := []string{"folded.go"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestExtractScopeAmendmentsFolded_NoEvent(t *testing.T) {
	// No scope_amendments_folded event is the ordinary no-amendment case —
	// (nil, nil), not an error. A non-folded policy_event (scope_drift) is
	// skipped, not mistaken for the fold record.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		{Seq: 3, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["a_test.go"]}`)},
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractScopeAmendmentsFolded: %v", err)
	}
	if got != nil {
		t.Errorf("got %v, want nil for a bundle with no scope_amendments_folded event", got)
	}
}

func TestExtractScopeAmendmentsFolded_BadGzip(t *testing.T) {
	_, err := ExtractScopeAmendmentsFolded([]byte("not gzipped"))
	if !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
}

func TestExtractScopeAmendmentsFolded_BadPayload(t *testing.T) {
	// A scope_amendments_folded policy_event whose `added` is a string, not
	// an array → json.Unmarshal into scopeAmendmentsFoldedPayload fails. The
	// trace handler WARN-degrades to no subtraction, but this branch must
	// still surface the error rather than silently returning empty.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_amendments_folded","added":"not-an-array"}`)},
	}
	_, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err == nil || !strings.Contains(err.Error(), "parse policy_event payload") {
		t.Errorf("err = %v, want a parse-payload error", err)
	}
}

func TestExtractScopeAmendmentsFolded_RawAndRedactedVariantsAgree(t *testing.T) {
	// The runner packs the same events into both the raw and the redacted
	// bundle variant; the folded `added` set is a repo-relative path list that
	// redaction never rewrites, so both variants must yield the identical
	// fold record (mirrors the dual-variant idempotency property for
	// ExtractScopeDrift). Modeled here as two packs of the same lines.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_amendments_folded","added":["x.go","y.go"]}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	rawGot, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err != nil {
		t.Fatalf("raw variant: %v", err)
	}
	redGot, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err != nil {
		t.Fatalf("redacted variant: %v", err)
	}
	if len(rawGot) != len(redGot) {
		t.Fatalf("variant mismatch: raw %v vs redacted %v", rawGot, redGot)
	}
	for i := range rawGot {
		if rawGot[i] != redGot[i] {
			t.Errorf("path %d: raw %q vs redacted %q", i, rawGot[i], redGot[i])
		}
	}
}

func TestExtractScopeAmendmentsFolded_UnionsEveryFoldEvent(t *testing.T) {
	// The runner emits one scope_amendments_folded policy_event PER FOLD
	// (#3434): pre-loop and again for each verify-fix iteration whose re-fold
	// grew the scope. The extractor must return the UNION in bundle order,
	// deduped by path (first occurrence wins) — the pre-#3434 first-event
	// early return would drop mod/third.go and the reviewer would read a
	// landed path as drift. A co-present scope_drift event is skipped.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["mod/other.go","mod/third.go","real_drift.go"]}`)},
		{Seq: 3, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_amendments_folded","added":["mod/other.go"]}`)},
		{Seq: 4, Kind: "verify_run", Data: json.RawMessage(`{"head_sha":"abc"}`)},
		{Seq: 5, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_amendments_folded","added":["mod/third.go","mod/other.go"]}`)},
		{Seq: 6, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractScopeAmendmentsFolded(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractScopeAmendmentsFolded: %v", err)
	}
	want := []string{"mod/other.go", "mod/third.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want the deduped union in bundle order %v", got, want)
	}
}

// refoldRunnerBundleBase64 is the REAL bundle emitted by the runner e2e
// TestRun_ScopeAmendmentsApprovedAcrossTwoFixIterations_BothFolded
// (runner/cmd/fishhawk-runner/scopeamendrefold_test.go): a verify-fix loop
// with max_iterations 2 in which the operator approved mod/other.go during
// fix iteration 1 and mod/third.go during fix iteration 2, so the bundle
// carries a pre-fold scope_drift naming both paths and TWO
// scope_amendments_folded policy_events across two iterations. Captured with
// FISHHAWK_REFOLD_FIXTURE_OUT (see that test's doc comment for the
// regeneration command). Base64 of the gzipped JSONL, not a testdata file, so
// the producer→consumer proof lives beside the consumer it pins.
const refoldRunnerBundleBase64 = "" +
	"H4sIAAAAAAAA/+yY32/juBHH3/tXsCwKJI3sUCRF/QAW2OvDFQX6uE8XBQJFDm0iEuVKVDZpkP+9oC3HijeJs+n9AK6nBwOS" +
	"OGPOl6OZD/mAB/g3LuII+wEXmBIqFiRfxOILyQvOiyRb8jyP459whG+s07jArXTWwOBxhLX0EhcPuB6dbqAa1BpaiQt8G+MI" +
	"96OrbDCIp2tBKaULxhhbcM75IpldOMKDlyvYWdDpOhq8ELMLR1iuwHlcYNXIUcNCdRpwhFfgoJcedCX9GyGR9KfdJB301RRa" +
	"0ynZ4AhvxmFdSaerbgOu2vS48P0Ij49/muSip+SiM72su+2U9LZz1eBl7/GTG3bKDZu52XSNVfcV3IaYD9KrNagbXOBBdRuo" +
	"dG9NeNuNXnUt4ALDnWpGDRpHeHQaVCN70Li4wm2nLzu/hn656nC0vfVr2+twez0fXCnpYdX19j9bwwe8kX4d8uC5g2nUPS7w" +
	"38P87LDpBhvCxgX+2o2Nroy0TdV0o8aP0TM3T3/8vW6uD2vCT4mZzMRcWV9pa8xMyOmNky2EdfLjgCNcywGqHgwucCYIyROm" +
	"OMs5pAIoo1LUuq5zU/M0USThudEkxxE2toHhWKoeVrsIJ+cF/uFYhh5WlYfBfzvuOsJubKvJMY2ClQpmIQi0WKysR/Ly8Deo" +
	"nt2UzsFXFGxR22lAMSGC89JZp+EOkd21XJKEG5LEpVssFuhSw+2lG5umdBcXF0fuPn9GCxIRdBFHCfr8uXQXG6lu5Grrv3QX" +
	"pbu4lT3qYWUH39+jT6iVm6vB99atrq3zD4+7QWZ0Cv0D/NkN2r08R9Z59IB68GPvnhxc3Vyjx9K9FOter8MM90/eGTUQmQsm" +
	"3o764HMWev5K6LbddL1HJQ5G1q1KPIv2Cww+ROzR36bXyy/n6CGM8NZsxSjxXYnP0Z8/IU6nN6X3yx+ll405K3EYc3eOPqG/" +
	"6gh9lc4jTksczWzPt0ZB5MfS4QhbN0AfPqEBFzE/fDLJiU9mXsVuobfmvupHNy8+XdvK7WulgwCoHAmhYveLVh0KMaLl5XK5" +
	"xBGGO+urbZEO/WYNUlfDOrQLnnJjlIY6pSqLeaIMFUDSNFZxzSgzeSJkrmrxrLCFKrAta93oN2Oo9GEFf/zhn/8q9iqjM7Ik" +
	"ZDgvHUIIzdaxSAv0JCM5qOiC+fTr4U62mwaWqmtDHpSeLHnGh/0gHGHfA0whaMMpy7WiYChnSSIgz1LIdK0kSZjIucmMiCHG" +
	"B/XFKfXf10TS73HzShORWr/QFK6jo+4iW3C6BeeHynRNMDlEk52aBvuVkokQydOay7pmRss4i3maKV1LQ0QaUy2YjlOhM34i" +
	"mf6CjtYfXR09WIb5XJdu+aRYwQoWFyi0TmMd6AINAPqVfEJX9WgbjXZ/ff1yWsUJp3EGIFNQrE4U0UqQWjDIIdW0lsAkmJjQ" +
	"2ULkpxaCvyutYnLKT/KdeTWni/fnVXwKTan4xRKLPEssynSSiVzGqdRAmBQZpKY2VOk4TWksc2GMTlj+LLE2chieJ1Z3g9CL" +
	"xYXmbDhefyM4YUblStRKQSYo4XWdUhbrVNE0SYkiLK/VvKzEp+CUpr8bwcTPItgpDKfZt4INY9vK/n4mmvVh17FrsizCrbyr" +
	"5o/oC0HO5nCKXp/N4Teg1xnov8mvH0fcV3cEr3Mwf4OD9xOeIG5/+04qpCQBztQbVHhwOENC9goSbtHPOuvPzrd0O2Htltau" +
	"0adtmzg7f41x/+D5P3j+wPPfqLb/VKbw9rfv1EtzSWst39Dr4PC9mT6l87O15xR9uxmhZFYCT+1G2BxcVtJDBbdWg1Mwq4OH" +
	"frYrYf8LVL6Ahx/btHxkn7BvgJWXtvmVNzeh6I4b6AfY4tv27Cv6JbX8Dmb/CBwfa/nbsP3PrSp5EZs+xl8fIahjVd8E2//j" +
	"4MWw5ZYjcCweXgrgFEQ+RtOWyUgViuUDfjqlPTDR9iB9/mB2lhsQa/g9Hf8e+sep8xQ+7x++D59mP+sc271rpbrR+R2Pq875" +
	"8GgthzBRlVGTM6nrJK7jXGVMcm6EkIznROQkY0bUKuHScM4MpIqnoHOAWMcs4wxUoP3/BgAA///LRLu7bhkAAA=="

// TestExtractScopeAmendmentsFolded_UnionsRealRunnerBundle is the
// producer→consumer proof for #3434 (approval condition 1): over the runner's
// REAL emitted bundle — not a hand-constructed event — ExtractScopeDrift
// yields both out-of-scope paths, ExtractScopeAmendmentsFolded yields both
// folded paths as a union, and the review-surface subtraction (the same set
// difference server.subtractPaths applies in the trace handler, mirrored
// here because that helper is server-private and importing it would cycle)
// removes BOTH from the drift. With the first-event early return restored
// mod/third.go survives the subtraction — RED.
func TestExtractScopeAmendmentsFolded_UnionsRealRunnerBundle(t *testing.T) {
	bundleBytes, err := base64.StdEncoding.DecodeString(refoldRunnerBundleBase64)
	if err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	drift, err := ExtractScopeDrift(bundleBytes)
	if err != nil {
		t.Fatalf("ExtractScopeDrift: %v", err)
	}
	if strings.Join(drift, ",") != "mod/other.go,mod/third.go" {
		t.Fatalf("scope_drift undeclared = %v, want [mod/other.go mod/third.go] (the fixture's pre-fold snapshot)", drift)
	}
	folded, err := ExtractScopeAmendmentsFolded(bundleBytes)
	if err != nil {
		t.Fatalf("ExtractScopeAmendmentsFolded: %v", err)
	}
	if strings.Join(folded, ",") != "mod/other.go,mod/third.go" {
		t.Fatalf("folded union = %v, want [mod/other.go mod/third.go] across the two fold events", folded)
	}
	// The fixture really carries TWO fold events (one per iteration).
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		t.Fatal(err)
	}
	foldEvents := 0
	for _, l := range lines {
		if l.Kind == EventKindPolicyEvent && strings.Contains(string(l.Data), `"scope_amendments_folded"`) {
			foldEvents++
		}
	}
	if foldEvents != 2 {
		t.Fatalf("fixture carries %d scope_amendments_folded events, want 2", foldEvents)
	}
	// The review-surface subtraction: every folded path leaves the drift.
	remove := make(map[string]struct{}, len(folded))
	for _, p := range folded {
		remove[p] = struct{}{}
	}
	var reviewDrift []string
	for _, p := range drift {
		if _, ok := remove[p]; ok {
			continue
		}
		reviewDrift = append(reviewDrift, p)
	}
	if len(reviewDrift) != 0 {
		t.Fatalf("review-surface drift after subtracting the fold union = %v, want empty (both folded paths subtracted)", reviewDrift)
	}
}

func TestReadEvents_AllLinesReturned(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "git_diff", Data: json.RawMessage(`{"kind":"name_status","files":[]}`)},
		{Seq: 3, Kind: "policy_event", Data: json.RawMessage(`{}`)},
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ReadEvents(packLines(t, lines))
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(got) != 4 {
		t.Errorf("len = %d, want 4", len(got))
	}
	for i, want := range []string{"manifest", "git_diff", "policy_event", "trailer"} {
		if got[i].Kind != want {
			t.Errorf("got[%d].Kind = %q, want %q", i, got[i].Kind, want)
		}
	}
}

func TestExtractTiming_HappyPath(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(12 * time.Minute)
	lines := []Line{
		{Seq: 1, Kind: EventKindManifest, Timestamp: t0.Add(-1 * time.Second), Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "agent_start", Timestamp: t0, Data: json.RawMessage(`{}`)},
		{Seq: 3, Kind: "agent_event", Timestamp: t0.Add(6 * time.Minute), Data: json.RawMessage(`{}`)},
		{Seq: 4, Kind: "agent_end", Timestamp: t1, Data: json.RawMessage(`{}`)},
		{Seq: 5, Kind: "trailer", Timestamp: t1.Add(time.Second), Data: json.RawMessage(`{}`)},
	}
	startedAt, endedAt, ok := ExtractTiming(packLines(t, lines))
	if !ok {
		t.Fatal("ok = false, want true")
	}
	if !startedAt.Equal(t0) {
		t.Errorf("startedAt = %v, want %v", startedAt, t0)
	}
	if !endedAt.Equal(t1) {
		t.Errorf("endedAt = %v, want %v", endedAt, t1)
	}
}

func TestExtractTiming_ManifestAndTrailerOnly_ReturnsFalse(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: EventKindManifest, Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	_, _, ok := ExtractTiming(packLines(t, lines))
	if ok {
		t.Error("ok = true, want false for manifest+trailer-only bundle")
	}
}

func TestExtractTiming_SingleIntermediateEvent_ReturnsFalse(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: EventKindManifest, Data: json.RawMessage(`{}`)},
		{Seq: 2, Kind: "agent_start", Data: json.RawMessage(`{}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	_, _, ok := ExtractTiming(packLines(t, lines))
	if ok {
		t.Error("ok = true, want false for single intermediate event")
	}
}

func TestExtractTiming_BadBundle_ReturnsFalse(t *testing.T) {
	_, _, ok := ExtractTiming([]byte("not-gzip"))
	if ok {
		t.Error("ok = true, want false for bad bundle bytes")
	}
}

func TestExtractDiff_StatusValuesRoundTrip(t *testing.T) {
	lines := []Line{
		makeDiffLine(t, "origin/main",
			[2]string{"a.go", "A"},
			[2]string{"b.go", "M"},
			[2]string{"c.go", "D"},
			[2]string{"d.go", "R"},
		),
	}
	got, err := ExtractDiff(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	want := []policy.Status{
		policy.StatusAdded,
		policy.StatusModified,
		policy.StatusDeleted,
		policy.StatusRenamed,
	}
	if len(got.ChangedFiles) != len(want) {
		t.Fatalf("got %d files, want %d", len(got.ChangedFiles), len(want))
	}
	for i, w := range want {
		if got.ChangedFiles[i].Status != w {
			t.Errorf("file %d status = %q, want %q", i, got.ChangedFiles[i].Status, w)
		}
	}
}

// makeVerifyRunLine builds a verify_run event line carrying the given
// head_sha (#797). Mirrors the runner's verifyRunEvent payload shape.
func makeVerifyRunLine(t *testing.T, seq int, headSHA string) Line {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"command":   "go build ./...",
		"head_sha":  headSHA,
		"exit_code": 0,
		"output":    "",
		"outcome":   "passed",
	})
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: seq, Kind: EventKindVerifyRun, Data: payload}
}

func TestExtractHeadSHA_HappyPath(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		makeVerifyRunLine(t, 3, "deadbeefcafe"),
	}
	got, err := ExtractHeadSHA(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractHeadSHA: %v", err)
	}
	if got != "deadbeefcafe" {
		t.Errorf("head_sha = %q, want deadbeefcafe", got)
	}
}

func TestExtractHeadSHA_NoVerifyRun(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
	}
	got, err := ExtractHeadSHA(packLines(t, lines))
	if !errors.Is(err, ErrNoHeadSHA) {
		t.Errorf("err = %v, want ErrNoHeadSHA", err)
	}
	if got != "" {
		t.Errorf("head_sha = %q, want empty", got)
	}
}

// A gate-skipped / infra-failure verify_run carries an empty head_sha; when
// it precedes a real verify_run, ExtractHeadSHA must skip the empty one and
// return the first NON-EMPTY SHA (binding approval refinement on step 1).
func TestExtractHeadSHA_SkipsEmptyReturnsFirstNonEmpty(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunLine(t, 2, ""),        // gate-skipped: empty head_sha
		makeVerifyRunLine(t, 3, "realsha"), // later real verify
	}
	got, err := ExtractHeadSHA(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractHeadSHA: %v", err)
	}
	if got != "realsha" {
		t.Errorf("head_sha = %q, want realsha", got)
	}
}

// A bundle whose only verify_run events carry empty head_shas is treated as
// head_sha-less → ErrNoHeadSHA (fail open to the variant gate).
func TestExtractHeadSHA_OnlyEmptyReturnsErrNoHeadSHA(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunLine(t, 2, ""),
	}
	_, err := ExtractHeadSHA(packLines(t, lines))
	if !errors.Is(err, ErrNoHeadSHA) {
		t.Errorf("err = %v, want ErrNoHeadSHA", err)
	}
}

func TestExtractHeadSHA_BadGzip(t *testing.T) {
	_, err := ExtractHeadSHA([]byte("not gzipped"))
	if !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
}

func TestExtractHeadSHA_BadPayload(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: EventKindVerifyRun, Data: json.RawMessage(`[1,2,3]`)},
	}
	_, err := ExtractHeadSHA(packLines(t, lines))
	if err == nil || !strings.Contains(err.Error(), "parse verify_run payload") {
		t.Errorf("err = %v, want parse-payload error", err)
	}
}

// The raw and redacted variants of one pack carry the IDENTICAL verify_run
// head_sha — the discrimination the (stage_id, head_sha) dedup key relies on
// (#797). Redaction strips secrets from event output, never the git SHA, so
// both variants of the same pack return the same value here.
func TestExtractHeadSHA_RawAndRedactedVariantsMatch(t *testing.T) {
	raw := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunLine(t, 2, "samesha123"),
	}
	// Redacted variant: same head_sha, output field redacted.
	redactedPayload, err := json.Marshal(map[string]any{
		"command":   "go build ./...",
		"head_sha":  "samesha123",
		"exit_code": 0,
		"output":    "[redacted]",
		"outcome":   "passed",
	})
	if err != nil {
		t.Fatal(err)
	}
	redacted := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindVerifyRun, Data: redactedPayload},
	}
	gotRaw, err := ExtractHeadSHA(packLines(t, raw))
	if err != nil {
		t.Fatalf("ExtractHeadSHA(raw): %v", err)
	}
	gotRedacted, err := ExtractHeadSHA(packLines(t, redacted))
	if err != nil {
		t.Fatalf("ExtractHeadSHA(redacted): %v", err)
	}
	if gotRaw != gotRedacted {
		t.Errorf("raw head_sha %q != redacted head_sha %q", gotRaw, gotRedacted)
	}
}

// gateEvidenceLine builds a runner-shaped gate_evidence event line (#963):
// the exact JSON the runner's composeGateEvidence packs, so these tests pin
// the lockstep wire contract field-by-field.
func gateEvidenceLine(t *testing.T, seq int) Line {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"verify_runs": []map[string]any{
			{
				"command":        "scripts/test",
				"head_sha":       "abc123",
				"tree_sha":       "def456",
				"exit_code":      2,
				"outcome":        "failed",
				"output_tail":    "FAIL\tgithub.com/kuhlman-labs/fishhawk/backend/internal/foo [build failed]",
				"tail_truncated": true,
				// Absorbed-then-passed iteration the verify-fix loop superseded
				// (#1205); the `superseded` json tag is the runner↔backend wire
				// contract pinned by the happy-path round-trip below.
				"superseded": true,
			},
			{
				"command":   "scripts/test",
				"exit_code": -1,
				"outcome":   "skipped",
				// Skip paths carry the reason in the tail.
				"output_tail": "stage_scoped: worktree busy",
			},
		},
		"verify_summary": map[string]any{
			"outcome":        "failed",
			"iterations":     2,
			"max_iterations": 3,
			"detail":         "budget exhausted",
		},
		"flake_retries": 1,
		"scope_facts": map[string]any{
			"declared_files":   5,
			"staged_files":     4,
			"undeclared_paths": []string{"backend/internal/foo/foo_test.go"},
			"undeclared_categorized": []map[string]any{
				{"path": "backend/internal/foo/foo_test.go", "category": "A", "disposition": "excluded_from_commit"},
			},
		},
		"policy_violations": []map[string]any{
			{
				"check":      "constraints",
				"constraint": "forbidden_paths",
				"detail":     "path matches forbidden glob",
				"files":      []string{".github/workflows/ci.yml"},
			},
		},
		"binding_assertions": []map[string]any{
			{"type": "file_contains", "path": "docs/api/v0.md", "literal": "binding_assertions", "satisfied": true},
			{"type": "test_asserts", "path": "x_test.go", "literal": "TestX", "satisfied": false},
		},
		"scope_exemptions": []map[string]any{
			{"path": "backend/internal/foo/foo.go", "reason": "already correct, no change needed"},
		},
		"fixup_selfreport_divergence": map[string]any{
			"claimed_verify_status": "passed",
			"actual_verify_status":  "failed",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: seq, Kind: EventKindGateEvidence, Data: payload}
}

func TestExtractGateEvidence_HappyPath(t *testing.T) {
	// Round-trip a runner-shaped gate_evidence payload (#963). Every json
	// tag asserted here is the lockstep runner↔backend wire contract —
	// a silent zero value below means the tags diverged from the composer.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		gateEvidenceLine(t, 3),
		{Seq: 4, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(got.VerifyRuns) != 2 {
		t.Fatalf("got %d verify runs, want 2", len(got.VerifyRuns))
	}
	vr := got.VerifyRuns[0]
	if vr.Command != "scripts/test" || vr.ExitCode != 2 || vr.Outcome != "failed" {
		t.Errorf("verify run 0 = %+v, want command=scripts/test exit=2 outcome=failed", vr)
	}
	if vr.HeadSHA != "abc123" || vr.TreeSHA != "def456" {
		t.Errorf("verify run 0 SHAs = %q/%q, want abc123/def456", vr.HeadSHA, vr.TreeSHA)
	}
	if !strings.Contains(vr.OutputTail, "[build failed]") {
		t.Errorf("verify run 0 tail %q missing [build failed]", vr.OutputTail)
	}
	if !vr.TailTruncated {
		t.Error("verify run 0 TailTruncated = false, want true")
	}
	// Superseded round-trips across the JSONL wire (#1205): the absorbed
	// run decodes true, the terminal run false — a silent zero here means the
	// `superseded` json tag diverged from the runner composer.
	if !vr.Superseded {
		t.Error("verify run 0 Superseded = false, want true (absorbed iteration)")
	}
	if got.VerifyRuns[1].Outcome != "skipped" || got.VerifyRuns[1].OutputTail != "stage_scoped: worktree busy" {
		t.Errorf("verify run 1 = %+v, want skipped with skip reason in tail", got.VerifyRuns[1])
	}
	if got.VerifyRuns[1].Superseded {
		t.Error("verify run 1 Superseded = true, want false (terminal run)")
	}
	if got.VerifySummary == nil {
		t.Fatal("VerifySummary = nil, want populated")
	}
	if got.VerifySummary.Outcome != "failed" || got.VerifySummary.Iterations != 2 ||
		got.VerifySummary.MaxIterations != 3 || got.VerifySummary.Detail != "budget exhausted" {
		t.Errorf("VerifySummary = %+v, want failed 2/3 with detail", got.VerifySummary)
	}
	if got.FlakeRetries != 1 {
		t.Errorf("FlakeRetries = %d, want 1", got.FlakeRetries)
	}
	if got.ScopeFacts == nil {
		t.Fatal("ScopeFacts = nil, want populated")
	}
	if got.ScopeFacts.DeclaredFiles != 5 {
		t.Errorf("ScopeFacts.DeclaredFiles = %d, want 5", got.ScopeFacts.DeclaredFiles)
	}
	if got.ScopeFacts.StagedFiles == nil || *got.ScopeFacts.StagedFiles != 4 {
		t.Errorf("ScopeFacts.StagedFiles = %v, want pointer to 4", got.ScopeFacts.StagedFiles)
	}
	if len(got.ScopeFacts.UndeclaredPaths) != 1 || got.ScopeFacts.UndeclaredPaths[0] != "backend/internal/foo/foo_test.go" {
		t.Errorf("ScopeFacts.UndeclaredPaths = %v, want the drifted test path", got.ScopeFacts.UndeclaredPaths)
	}
	wantDP := DriftPathEvidence{
		Path: "backend/internal/foo/foo_test.go", Category: "A", Disposition: "excluded_from_commit",
	}
	if len(got.ScopeFacts.UndeclaredCategorized) != 1 || got.ScopeFacts.UndeclaredCategorized[0] != wantDP {
		t.Errorf("ScopeFacts.UndeclaredCategorized = %+v, want [%+v]", got.ScopeFacts.UndeclaredCategorized, wantDP)
	}
	if len(got.PolicyViolations) != 1 {
		t.Fatalf("got %d policy violations, want 1", len(got.PolicyViolations))
	}
	pv := got.PolicyViolations[0]
	if pv.Check != "constraints" || pv.Constraint != "forbidden_paths" ||
		pv.Detail != "path matches forbidden glob" ||
		len(pv.Files) != 1 || pv.Files[0] != ".github/workflows/ci.yml" {
		t.Errorf("PolicyViolations[0] = %+v, want the forbidden_paths entry", pv)
	}
	// Binding-assertion evidence (#1171) round-trips the runner's
	// binding_assertions digest field-for-field — a silent zero value here
	// means the runner↔backend wire tags diverged.
	if len(got.BindingAssertions) != 2 {
		t.Fatalf("got %d binding assertions, want 2", len(got.BindingAssertions))
	}
	wantBA := BindingAssertionEvidence{Type: "file_contains", Path: "docs/api/v0.md", Literal: "binding_assertions", Satisfied: true}
	if got.BindingAssertions[0] != wantBA {
		t.Errorf("BindingAssertions[0] = %+v, want %+v", got.BindingAssertions[0], wantBA)
	}
	if got.BindingAssertions[1].Type != "test_asserts" || got.BindingAssertions[1].Satisfied {
		t.Errorf("BindingAssertions[1] = %+v, want test_asserts satisfied=false", got.BindingAssertions[1])
	}
	// Scope-exemption evidence (#1153) round-trips the runner's scope_exemptions
	// digest field-for-field through PackBytes — a silent zero value here means
	// the runner↔backend wire tags diverged.
	if len(got.ScopeExemptions) != 1 {
		t.Fatalf("got %d scope exemptions, want 1", len(got.ScopeExemptions))
	}
	wantEx := ScopeExemptionEvidence{Path: "backend/internal/foo/foo.go", Reason: "already correct, no change needed"}
	if got.ScopeExemptions[0] != wantEx {
		t.Errorf("ScopeExemptions[0] = %+v, want %+v", got.ScopeExemptions[0], wantEx)
	}
	// Fix-up self-report divergence (#1210) round-trips the runner's
	// fixup_selfreport_divergence digest field-for-field — a silent zero here
	// means the runner↔backend wire tags diverged.
	if got.FixupSelfReportDivergence == nil {
		t.Fatal("FixupSelfReportDivergence = nil, want populated")
	}
	wantDiv := FixupSelfReportDivergenceEvidence{ClaimedVerifyStatus: "passed", ActualVerifyStatus: "failed"}
	if *got.FixupSelfReportDivergence != wantDiv {
		t.Errorf("FixupSelfReportDivergence = %+v, want %+v", *got.FixupSelfReportDivergence, wantDiv)
	}
}

func TestExtractGateEvidence_OlderBundleWithoutFixupSelfReportDivergence(t *testing.T) {
	// #1210 additive/omitempty proof: a gate_evidence payload with NO
	// fixup_selfreport_divergence field (an older runner, or a non-fix-up stage)
	// decodes to a nil FixupSelfReportDivergence — the section is then omitted.
	payload, err := json.Marshal(map[string]any{
		"verify_summary": map[string]any{"outcome": "passed", "iterations": 1, "max_iterations": 1},
		"scope_facts":    map[string]any{"declared_files": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.FixupSelfReportDivergence != nil {
		t.Errorf("FixupSelfReportDivergence = %+v, want nil for an older/non-fix-up bundle", got.FixupSelfReportDivergence)
	}
}

// sharedVerifyRunFailuresGolden reads the SHARED golden
// testdata/wire/gate_verify_run_failures.json the runner marshals byte-equal
// (#5529): one verify run carrying the non-passed run's failure-signal lines.
func sharedVerifyRunFailuresGolden(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "gate_verify_run_failures.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	return bytes.TrimSpace(b)
}

// TestExtractGateEvidence_DecodesVerifyRunFailures is the BACKEND half of the
// #5529 wire seam: the runner's verify run, carrying `failures`, decodes with
// the failing harness row in Failures — a row its OutputTail lost — and
// re-encodes to the SAME members (a renamed or dropped tag would lose them).
func TestExtractGateEvidence_DecodesVerifyRunFailures(t *testing.T) {
	golden := sharedVerifyRunFailuresGolden(t)
	got, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[`+string(golden)+`]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(got.VerifyRuns) != 1 {
		t.Fatalf("verify_runs = %d, want 1", len(got.VerifyRuns))
	}
	vr := got.VerifyRuns[0]
	if !strings.Contains(vr.Failures, "FAIL: case alpha should hold") {
		t.Errorf("Failures = %q, want the harness FAIL row", vr.Failures)
	}
	if strings.Contains(vr.OutputTail, "FAIL: case alpha") || !vr.TailTruncated {
		t.Errorf("fixture lost its shape: tail=%q truncated=%v", vr.OutputTail, vr.TailTruncated)
	}
	re, err := json.Marshal(vr)
	if err != nil {
		t.Fatal(err)
	}
	// Member ORDER differs between the runner's and the backend's struct, so
	// the round trip is compared as decoded objects: a dropped or renamed tag
	// still loses a key.
	var gotObj, wantObj map[string]any
	if err := json.Unmarshal(re, &gotObj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(golden, &wantObj); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Errorf("round trip drifted from the shared golden:\n got %s\nwant %s", re, golden)
	}
}

// TestExtractGateEvidence_DecodesVerifyRunNoVerdict is the BACKEND half of the
// #5812 wire seam: the runner's refused committed-tree verify run, carrying
// the runner-declared `no_verdict`, decodes with NoVerdict "refused" and
// re-encodes to the SAME members (a renamed or dropped tag would lose it). An
// older runner's run with no key decodes "" (no declaration).
func TestExtractGateEvidence_DecodesVerifyRunNoVerdict(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "gate_verify_run_no_verdict.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	golden := bytes.TrimSpace(b)
	got, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[`+string(golden)+`]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(got.VerifyRuns) != 1 {
		t.Fatalf("verify_runs = %d, want 1", len(got.VerifyRuns))
	}
	vr := got.VerifyRuns[0]
	if vr.NoVerdict != "refused" || vr.ExitCode != -1 || vr.Outcome != "failed" || vr.HeadSHA == "" {
		t.Errorf("VerifyRun = %+v, want a failed exit -1 run with NoVerdict refused and a head", vr)
	}
	re, err := json.Marshal(vr)
	if err != nil {
		t.Fatal(err)
	}
	var gotObj, wantObj map[string]any
	if err := json.Unmarshal(re, &gotObj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(golden, &wantObj); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Errorf("round trip drifted from the shared golden:\n got %s\nwant %s", re, golden)
	}

	older, err := ExtractGateEvidence(gateEvidenceBundle(t,
		`{"verify_runs":[{"command":"scripts/verify-change","exit_code":-1,"outcome":"failed","head_sha":"h"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(older.VerifyRuns) != 1 || older.VerifyRuns[0].NoVerdict != "" {
		t.Errorf("older run VerifyRuns = %+v, want one run with NoVerdict empty", older.VerifyRuns)
	}
}

// TestExtractGateEvidence_OlderBundleWithoutVerifyRunFailures: a verify run
// from an older runner (no `failures` key) decodes Failures "" — the field is
// additive/omitempty.
func TestExtractGateEvidence_OlderBundleWithoutVerifyRunFailures(t *testing.T) {
	got, err := ExtractGateEvidence(gateEvidenceBundle(t,
		`{"verify_runs":[{"command":"scripts/test verify","exit_code":1,"outcome":"failed","output_tail":"tail"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(got.VerifyRuns) != 1 || got.VerifyRuns[0].Failures != "" || got.VerifyRuns[0].OutputTail != "tail" {
		t.Errorf("VerifyRuns = %+v, want one run with Failures empty", got.VerifyRuns)
	}
}

func TestExtractGateEvidence_OlderBundleWithoutCategorizedDrift(t *testing.T) {
	// Tolerant-decode contract (#991): a bundle from an older runner
	// whose scope_facts has undeclared_paths but no undeclared_categorized
	// key decodes with a nil categorized slice — UndeclaredPaths stays
	// the authoritative list and downstream renders the uncategorized
	// lines exactly as before.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(
			`{"scope_facts":{"declared_files":3,"staged_files":2,"undeclared_paths":["stray.go"]}}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.ScopeFacts == nil {
		t.Fatal("ScopeFacts = nil, want populated")
	}
	if len(got.ScopeFacts.UndeclaredPaths) != 1 || got.ScopeFacts.UndeclaredPaths[0] != "stray.go" {
		t.Errorf("UndeclaredPaths = %v, want [stray.go]", got.ScopeFacts.UndeclaredPaths)
	}
	if got.ScopeFacts.UndeclaredCategorized != nil {
		t.Errorf("UndeclaredCategorized = %+v, want nil on an older bundle", got.ScopeFacts.UndeclaredCategorized)
	}
}

func TestExtractGateEvidence_NoEvent(t *testing.T) {
	// A pre-#963 fixture bundle — manifest, git_diff, a raw verify_run,
	// a scope_drift policy_event, but NO gate_evidence — is the ordinary
	// older-bundle / no-gate case: zero value + ErrNoGateEvidence, never
	// a hard error (fail-open, mirrors ErrNoHeadSHA).
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		makeVerifyRunLine(t, 3, "abc123"),
		{Seq: 4, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["a_test.go"]}`)},
		{Seq: 5, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	_, err := ExtractGateEvidence(packLines(t, lines))
	if !errors.Is(err, ErrNoGateEvidence) {
		t.Errorf("err = %v, want ErrNoGateEvidence", err)
	}
}

func TestExtractGateEvidence_BadGzip(t *testing.T) {
	_, err := ExtractGateEvidence([]byte("not gzipped"))
	if !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
}

func TestExtractGateEvidence_BadPayload(t *testing.T) {
	// A gate_evidence payload whose verify_runs is a string, not an array
	// → unmarshal fails. The trace handler WARN-degrades to nil evidence,
	// but the extractor must surface the error rather than silently
	// returning an empty digest.
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(`{"verify_runs":"not-an-array"}`)},
	}
	_, err := ExtractGateEvidence(packLines(t, lines))
	if err == nil || !strings.Contains(err.Error(), "parse gate_evidence payload") {
		t.Errorf("err = %v, want a parse-payload error", err)
	}
}

func TestGateEvidenceEvent_DoesNotPerturbOtherExtractors(t *testing.T) {
	// Additive wire-format property (#963): every pre-change extractor
	// filters by Kind, so a bundle that ALSO carries a gate_evidence event
	// must return identical results from ExtractDiff / ExtractScopeDrift /
	// ExtractHeadSHA / ExtractManifest as the same bundle without it.
	base := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}),
		makeVerifyRunLine(t, 3, "abc123"),
		{Seq: 4, Kind: EventKindPolicyEvent, Data: json.RawMessage(
			`{"check":"scope_drift","outcome":"excluded","undeclared":["a_test.go"]}`)},
		{Seq: 5, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	withEvidence := append(append([]Line{}, base[:4]...), gateEvidenceLine(t, 5), base[4])

	packedBase := packLines(t, base)
	packedEvidence := packLines(t, withEvidence)

	diffBase, err := ExtractDiff(packedBase)
	if err != nil {
		t.Fatalf("ExtractDiff(base): %v", err)
	}
	diffEv, err := ExtractDiff(packedEvidence)
	if err != nil {
		t.Fatalf("ExtractDiff(withEvidence): %v", err)
	}
	if len(diffEv.ChangedFiles) != len(diffBase.ChangedFiles) {
		t.Errorf("ExtractDiff perturbed: %d files vs %d", len(diffEv.ChangedFiles), len(diffBase.ChangedFiles))
	}

	driftBase, _ := ExtractScopeDrift(packedBase)
	driftEv, err := ExtractScopeDrift(packedEvidence)
	if err != nil {
		t.Fatalf("ExtractScopeDrift(withEvidence): %v", err)
	}
	if len(driftEv) != len(driftBase) || driftEv[0] != driftBase[0] {
		t.Errorf("ExtractScopeDrift perturbed: %v vs %v", driftEv, driftBase)
	}

	shaBase, _ := ExtractHeadSHA(packedBase)
	shaEv, err := ExtractHeadSHA(packedEvidence)
	if err != nil {
		t.Fatalf("ExtractHeadSHA(withEvidence): %v", err)
	}
	if shaEv != shaBase {
		t.Errorf("ExtractHeadSHA perturbed: %q vs %q", shaEv, shaBase)
	}

	mBase, _ := ExtractManifest(packedBase)
	mEv, err := ExtractManifest(packedEvidence)
	if err != nil {
		t.Fatalf("ExtractManifest(withEvidence): %v", err)
	}
	if mEv != mBase {
		t.Errorf("ExtractManifest perturbed: %+v vs %+v", mEv, mBase)
	}
}

// packGateEvidenceBundle packs a minimal bundle whose single event is a
// gate_evidence line carrying payload verbatim.
func packGateEvidenceBundle(t *testing.T, payload json.RawMessage) []byte {
	t.Helper()
	return packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	})
}

// TestExtractGateEvidence_DiffCoverage round-trips the runner's
// diff_coverage digest (#1888) field-for-field through PackBytes, spelling
// the payload with the RUNNER's literal json field names. A silent zero
// value here means the runner↔backend wire tags diverged — the drift that
// disables the gate without any layer reporting a problem.
func TestExtractGateEvidence_DiffCoverage(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"diff_coverage": map[string]any{
			"outcome":           "measured",
			"command":           "make coverage",
			"exit_code":         0,
			"report_path":       "coverage.lcov",
			"base_ref":          "main",
			"new_lines":         4,
			"covered_new_lines": 3,
			"percent":           75.0,
			"uncovered_files":   []string{"src/app.go"},
			"reason":            "3 of 4 new lines covered",
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	b := packGateEvidenceBundle(t, payload)

	got, err := ExtractGateEvidence(b)
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.DiffCoverage == nil {
		t.Fatal("DiffCoverage = nil, want the runner's measurement")
	}
	dc := got.DiffCoverage
	if dc.Outcome != "measured" || dc.Command != "make coverage" || dc.ExitCode != 0 ||
		dc.ReportPath != "coverage.lcov" || dc.BaseRef != "main" {
		t.Errorf("DiffCoverage identity = %+v", *dc)
	}
	if dc.NewLines != 4 || dc.CoveredNewLines != 3 || dc.Percent != 75 {
		t.Errorf("DiffCoverage counts = %+v, want 3/4 at 75%%", *dc)
	}
	if len(dc.UncoveredFiles) != 1 || dc.UncoveredFiles[0] != "src/app.go" {
		t.Errorf("UncoveredFiles = %v", dc.UncoveredFiles)
	}
	if dc.Reason != "3 of 4 new lines covered" {
		t.Errorf("Reason = %q", dc.Reason)
	}
}

// TestExtractGateEvidence_DiffCoverageZeroCountsSurvive pins that the
// measured-with-zero signal is DISTINGUISHABLE from an absent one: the
// counts decode as real zeros on a non-nil record. Collapsing the two
// would fail a legitimately vacuous stage, since an absent record is a
// violation.
func TestExtractGateEvidence_DiffCoverageZeroCountsSurvive(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"diff_coverage": map[string]any{
			"outcome":           "measured",
			"new_lines":         0,
			"covered_new_lines": 0,
			"percent":           0,
			"reason":            "no added lines against \"main\"; nothing to measure",
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := ExtractGateEvidence(packGateEvidenceBundle(t, payload))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.DiffCoverage == nil {
		t.Fatal("DiffCoverage = nil — a measured-zero record must decode as present")
	}
	if got.DiffCoverage.Outcome != "measured" || got.DiffCoverage.NewLines != 0 {
		t.Errorf("DiffCoverage = %+v, want measured with zero new lines", *got.DiffCoverage)
	}
}

// TestExtractGateEvidence_OlderBundleWithoutDiffCoverage is the additive
// /omitempty proof: a gate_evidence payload with NO diff_coverage field
// (an older runner, or a non-declaring workflow) decodes to nil, which the
// policy engine reads as "no measurement" — a violation only for a stage
// that DECLARED the constraint.
func TestExtractGateEvidence_OlderBundleWithoutDiffCoverage(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"verify_summary": map[string]any{"outcome": "passed"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := ExtractGateEvidence(packGateEvidenceBundle(t, payload))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.DiffCoverage != nil {
		t.Errorf("DiffCoverage = %+v, want nil for a bundle without the field", got.DiffCoverage)
	}
}

// fixupReportingObligationsWireFixture is the SHARED literal JSON that pins the
// runner↔backend gate-evidence wire contract for #2737. Its byte-for-byte twin
// lives in runner/cmd/fishhawk-runner/gateevidence_test.go, where the composer
// is asserted to EMIT exactly this; here the backend is asserted to DECODE
// exactly this. No import can cross the module seam, so a one-sided json-tag
// edit fails on the other side.
const fixupReportingObligationsWireFixture = `"fixup_reporting_obligations":[` +
	`{"id":"ob-1","status":"met"},` +
	`{"id":"ob-2","status":"declined"}]`

// TestExtractGateEvidence_DecodesFixupReportingObligations is the backend half
// of the #2737 lockstep pair: the shared literal decodes field-for-field.
func TestExtractGateEvidence_DecodesFixupReportingObligations(t *testing.T) {
	payload := json.RawMessage(`{"scope_facts":{"declared_files":1},` + fixupReportingObligationsWireFixture + `}`)
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	want := []FixupReportingObligationEvidence{
		{ID: "ob-1", Status: "met"},
		{ID: "ob-2", Status: "declined"},
	}
	if len(got.FixupReportingObligations) != len(want) {
		t.Fatalf("FixupReportingObligations = %+v, want %+v", got.FixupReportingObligations, want)
	}
	for i := range want {
		if got.FixupReportingObligations[i] != want[i] {
			t.Errorf("FixupReportingObligations[%d] = %+v, want %+v — the runner↔backend json tags diverged",
				i, got.FixupReportingObligations[i], want[i])
		}
	}
}

// TestExtractGateEvidence_OlderBundleWithoutFixupReportingObligations: the
// additive/omitempty proof — a payload without the key decodes to nil.
func TestExtractGateEvidence_OlderBundleWithoutFixupReportingObligations(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(`{"scope_facts":{"declared_files":1}}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.FixupReportingObligations != nil {
		t.Errorf("FixupReportingObligations = %+v, want nil for an older/non-fix-up bundle", got.FixupReportingObligations)
	}
}

// TestExtractGateEvidence_FixupReportingObligationCarriesNoAgentText pins the
// #2737 security fix-up at the DECODE boundary: the gate-evidence mirror has no
// free-text field, so agent-authored attestation/decline text on the wire — from
// an older runner, or a compromised one that composed the payload by hand —
// cannot reach the backend at all.
//
// The assertion is on COMMITTED STATE (the decoded struct compared by value),
// not on an error: a decoder that silently kept the text would compare unequal.
// Counterfactual: re-add a `record` field to FixupReportingObligationEvidence
// and this goes RED, because the extra key then populates it.
func TestExtractGateEvidence_FixupReportingObligationCarriesNoAgentText(t *testing.T) {
	const smuggled = "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG"
	payload := json.RawMessage(`{"fixup_reporting_obligations":[` +
		`{"id":"ob-1","status":"declined","record":"` + smuggled + `","reason":"` + smuggled + `"}]}`)
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if len(got.FixupReportingObligations) != 1 {
		t.Fatalf("FixupReportingObligations = %+v, want exactly one entry", got.FixupReportingObligations)
	}
	want := FixupReportingObligationEvidence{ID: "ob-1", Status: "declined"}
	if got.FixupReportingObligations[0] != want {
		t.Errorf("FixupReportingObligations[0] = %+v, want %+v — agent-authored text crossed the decode boundary",
			got.FixupReportingObligations[0], want)
	}
}

// fixupCounterfactualsWireFixture is the SHARED literal JSON that pins the
// runner↔backend gate-evidence wire contract for #3042. Its byte-for-byte twin
// lives in runner/cmd/fishhawk-runner/gateevidence_test.go, where the REAL
// composer is asserted to EMIT exactly this from the agent's raw self-report
// JSON; here the backend is asserted to DECODE exactly this. No import can
// cross the module seam, so a one-sided json-tag edit fails on the other side.
// The second entry's path is a `_test.go` path so the shared literal carries
// BOTH runner-derived kinds (#3107); member order (control_path, kind, observed,
// restored) is encoding/json's struct-field order.
const fixupCounterfactualsWireFixture = `"fixup_counterfactuals":[` +
	`{"control_path":"runner/cmd/fishhawk-runner/main.go","kind":"production","observed":"red","restored":true},` +
	`{"control_path":"backend/internal/prompt/prompt_test.go","kind":"test","observed":"green","restored":false}]`

// TestExtractGateEvidence_DecodesFixupCounterfactuals is the backend half of the
// #3042 lockstep pair: the shared literal decodes field-for-field, including the
// explicit `"restored": false`, which must survive as false rather than being
// collapsed with an absent key.
func TestExtractGateEvidence_DecodesFixupCounterfactuals(t *testing.T) {
	payload := json.RawMessage(`{"scope_facts":{"declared_files":1},` + fixupCounterfactualsWireFixture + `}`)
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	want := []FixupCounterfactualEvidence{
		{ControlPath: "runner/cmd/fishhawk-runner/main.go", Kind: "production", Observed: "red", Restored: true},
		{ControlPath: "backend/internal/prompt/prompt_test.go", Kind: "test", Observed: "green", Restored: false},
	}
	if len(got.FixupCounterfactuals) != len(want) {
		t.Fatalf("FixupCounterfactuals = %+v, want %+v", got.FixupCounterfactuals, want)
	}
	for i := range want {
		if got.FixupCounterfactuals[i] != want[i] {
			t.Errorf("FixupCounterfactuals[%d] = %+v, want %+v — the runner↔backend json tags diverged",
				i, got.FixupCounterfactuals[i], want[i])
		}
	}
}

// TestExtractGateEvidence_OlderBundleWithoutFixupCounterfactuals: the
// additive/omitempty proof — a payload without the key decodes to nil.
func TestExtractGateEvidence_OlderBundleWithoutFixupCounterfactuals(t *testing.T) {
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(`{"scope_facts":{"declared_files":1}}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if got.FixupCounterfactuals != nil {
		t.Errorf("FixupCounterfactuals = %+v, want nil for an older/non-fix-up bundle", got.FixupCounterfactuals)
	}
}

// approvalConditionResponsesWireFixture is the SHARED literal JSON that pins
// the runner↔backend gate-evidence wire contract for #3400. Its byte-for-byte
// twin lives in runner/cmd/fishhawk-runner/gateevidence_test.go, where the
// REAL composer is asserted to EMIT exactly this; here the backend is asserted
// to DECODE exactly this. No import can cross the module seam, so a one-sided
// json-tag edit fails on the other side. Member order (source, text,
// truncated) is encoding/json's struct-field order.
const approvalConditionResponsesWireFixture = `"approval_condition_responses":` +
	`{"source":"implement_commitmsg","text":"- condition 1: added the drift test\n- condition 2: no action required because the path is a permission","truncated":true}`

// TestExtractGateEvidence_DecodesApprovalConditionResponses is the backend
// half of the #3400 lockstep pair: the shared literal decodes with EVERY field
// populated, and a payload without the key decodes to nil (older runner).
func TestExtractGateEvidence_DecodesApprovalConditionResponses(t *testing.T) {
	payload := json.RawMessage(`{"scope_facts":{"declared_files":1},` + approvalConditionResponsesWireFixture + `}`)
	lines := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: payload},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	got, err := ExtractGateEvidence(packLines(t, lines))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	want := &ApprovalConditionResponsesEvidence{
		Source:    "implement_commitmsg",
		Text:      "- condition 1: added the drift test\n- condition 2: no action required because the path is a permission",
		Truncated: true,
	}
	if got.ApprovalConditionResponses == nil || *got.ApprovalConditionResponses != *want {
		t.Errorf("ApprovalConditionResponses = %+v, want %+v — the runner↔backend json tags diverged",
			got.ApprovalConditionResponses, want)
	}

	older := []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(`{"scope_facts":{"declared_files":1}}`)},
		{Seq: 3, Kind: "trailer", Data: json.RawMessage(`{}`)},
	}
	if got, err := ExtractGateEvidence(packLines(t, older)); err != nil || got.ApprovalConditionResponses != nil {
		t.Errorf("older bundle: err=%v ApprovalConditionResponses=%+v, want nil", err, got.ApprovalConditionResponses)
	}
}

// makeVerifyRunTreeLine builds a verify_run event line carrying BOTH head_sha
// and tree_sha (#3655), mirroring the runner's verify_run payload shape.
func makeVerifyRunTreeLine(t *testing.T, seq int, headSHA, treeSHA, outcome string) Line {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"command":   "scripts/test verify",
		"head_sha":  headSHA,
		"tree_sha":  treeSHA,
		"exit_code": 0,
		"output":    "",
		"outcome":   outcome,
	})
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: seq, Kind: EventKindVerifyRun, Data: payload}
}

// multiIterationVerifyBundle is a runVerifyFixLoop-shaped bundle: an absorbed
// FAILING first iteration (head Ha / tree Ta), a gate-skipped verify_run with
// neither SHA, then the terminal PASSING iteration (head Hb / tree Tb).
func multiIterationVerifyBundle(t *testing.T) []byte {
	t.Helper()
	return packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunTreeLine(t, 2, "head-a", "tree-a", "failed"),
		makeVerifyRunTreeLine(t, 3, "head-b", "tree-b", "passed"),
		makeVerifyRunTreeLine(t, 4, "", "", "skipped"),
	})
}

// B1 (#3655): the AUTHORITATIVE verify tree is the LAST non-empty tree_sha —
// an absorbed failing iteration's tree must never be returned, and a trailing
// empty (gate-skipped) event must not erase the terminal tree.
func TestExtractVerifyTreeSHA_LastNonEmptyWins(t *testing.T) {
	got, err := ExtractVerifyTreeSHA(multiIterationVerifyBundle(t))
	if err != nil {
		t.Fatalf("ExtractVerifyTreeSHA: %v", err)
	}
	if got != "tree-b" {
		t.Errorf("tree_sha = %q, want tree-b (the terminal iteration's tree, not the superseded tree-a)", got)
	}
}

// B2 (#3655): a bundle whose verify_run events carry no tree_sha (or no
// verify_run at all) returns ErrNoVerifyTreeSHA so the caller fails open.
func TestExtractVerifyTreeSHA_NoTreeReturnsSentinel(t *testing.T) {
	cases := map[string][]Line{
		"no verify_run": {
			{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		},
		"verify_run without tree_sha": {
			{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
			makeVerifyRunLine(t, 2, "realsha"),
		},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ExtractVerifyTreeSHA(packLines(t, lines))
			if !errors.Is(err, ErrNoVerifyTreeSHA) {
				t.Errorf("err = %v, want ErrNoVerifyTreeSHA", err)
			}
			if got != "" {
				t.Errorf("tree_sha = %q, want empty", got)
			}
		})
	}
}

func TestExtractVerifyTreeSHA_BadInput(t *testing.T) {
	if _, err := ExtractVerifyTreeSHA([]byte("not gzipped")); !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
	lines := []Line{{Seq: 1, Kind: EventKindVerifyRun, Data: json.RawMessage(`[1,2,3]`)}}
	if _, err := ExtractVerifyTreeSHA(packLines(t, lines)); err == nil || !strings.Contains(err.Error(), "parse verify_run payload") {
		t.Errorf("err = %v, want parse-payload error", err)
	}
}

// makeVerifyRunIdentityLine builds a verify_run event line carrying head_sha,
// tree_sha AND change_id (#3665), mirroring the shape the runner's
// stampVerifyRunChangeID produces. An empty changeID omits the key, reproducing
// an older runner / degraded iteration.
func makeVerifyRunIdentityLine(t *testing.T, seq int, headSHA, treeSHA, changeID, outcome string) Line {
	t.Helper()
	fields := map[string]any{
		"command":   "scripts/test verify",
		"head_sha":  headSHA,
		"tree_sha":  treeSHA,
		"exit_code": 0,
		"output":    "",
		"outcome":   outcome,
	}
	if changeID != "" {
		fields["change_id"] = changeID
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: seq, Kind: EventKindVerifyRun, Data: payload}
}

// TestExtractVerifyIdentity_ChangeIDComesFromTheAuthoritativeEvent is the #3665
// same-event pairing control, and the vehicle for its counterfactual. The
// fixture is built so the two candidate implementations DISAGREE by
// construction: iteration 1 carries tree-a WITH change-a, while the
// AUTHORITATIVE (last non-empty tree) iteration 2 carries tree-b with NO
// change_id. The paired read must return (tree-b, "") — undecidable, no row —
// where an independent last-non-empty scan over change_id would return
// (tree-b, change-a) and manufacture a verdict from two different commits.
func TestExtractVerifyIdentity_ChangeIDComesFromTheAuthoritativeEvent(t *testing.T) {
	b := packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunIdentityLine(t, 2, "head-a", "tree-a", "change-a", "failed"),
		makeVerifyRunIdentityLine(t, 3, "head-b", "tree-b", "", "passed"),
	})
	tree, change, err := ExtractVerifyIdentity(b)
	if err != nil {
		t.Fatalf("ExtractVerifyIdentity: %v", err)
	}
	if tree != "tree-b" {
		t.Errorf("tree = %q, want tree-b (the authoritative iteration)", tree)
	}
	if change != "" {
		t.Errorf("change_id = %q, want empty — it MUST come from the same event as tree-b, not from iteration 1's change-a", change)
	}
}

// TestExtractVerifyIdentity_PairsBothFromTheSameEvent is the positive arm: when
// the authoritative event carries both, both are returned, and an earlier
// iteration's change id never wins.
func TestExtractVerifyIdentity_PairsBothFromTheSameEvent(t *testing.T) {
	b := packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunIdentityLine(t, 2, "head-a", "tree-a", "change-a", "failed"),
		makeVerifyRunIdentityLine(t, 3, "head-b", "tree-b", "change-b", "passed"),
		makeVerifyRunIdentityLine(t, 4, "", "", "", "skipped"),
	})
	tree, change, err := ExtractVerifyIdentity(b)
	if err != nil {
		t.Fatalf("ExtractVerifyIdentity: %v", err)
	}
	if tree != "tree-b" || change != "change-b" {
		t.Errorf("(tree, change) = (%q, %q), want (tree-b, change-b)", tree, change)
	}
}

// TestExtractVerifyIdentity_TreeWithoutChangeIDYieldsEmptyChangeID pins the
// older-runner degrade: a pre-#3665 bundle carries tree_sha and no change_id, so
// the tree still resolves (the #3655 reader is unchanged) while the change id is
// empty and the ship-side check reads it as undecidable.
func TestExtractVerifyIdentity_TreeWithoutChangeIDYieldsEmptyChangeID(t *testing.T) {
	tree, change, err := ExtractVerifyIdentity(multiIterationVerifyBundle(t))
	if err != nil {
		t.Fatalf("ExtractVerifyIdentity: %v", err)
	}
	if tree != "tree-b" {
		t.Errorf("tree = %q, want tree-b", tree)
	}
	if change != "" {
		t.Errorf("change_id = %q, want empty for a pre-#3665 bundle", change)
	}
}

// TestExtractVerifyIdentity_ErrNoVerifyTreeSHAUnchanged pins that the sentinel
// contract carries over to the pair reader, including on a bundle whose only
// verify_run carries a change_id but no tree_sha: with no authoritative tree
// there is no event to pair against, so both values are empty.
func TestExtractVerifyIdentity_ErrNoVerifyTreeSHAUnchanged(t *testing.T) {
	cases := map[string][]Line{
		"no verify_run": {
			{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		},
		"change_id but no tree_sha": {
			{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
			makeVerifyRunIdentityLine(t, 2, "head-a", "", "change-a", "skipped"),
		},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			tree, change, err := ExtractVerifyIdentity(packLines(t, lines))
			if !errors.Is(err, ErrNoVerifyTreeSHA) {
				t.Errorf("err = %v, want ErrNoVerifyTreeSHA", err)
			}
			if tree != "" || change != "" {
				t.Errorf("(tree, change) = (%q, %q), want both empty", tree, change)
			}
		})
	}
}

// TestExtractVerifyIdentity_BadInput pins that the pair reader propagates the
// same two hard errors as its ExtractVerifyTreeSHA wrapper.
func TestExtractVerifyIdentity_BadInput(t *testing.T) {
	if _, _, err := ExtractVerifyIdentity([]byte("not gzipped")); !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
	lines := []Line{{Seq: 1, Kind: EventKindVerifyRun, Data: json.RawMessage(`[1,2,3]`)}}
	if _, _, err := ExtractVerifyIdentity(packLines(t, lines)); err == nil || !strings.Contains(err.Error(), "parse verify_run payload") {
		t.Errorf("err = %v, want parse-payload error", err)
	}
}

// TestExtractVerifyHead_AuthoritativeLastEvent pins ADR-117 A1.7's reviewed
// head (E94.3 / #4694): ExtractVerifyHead returns the head_sha of the SAME last
// event with a non-empty tree_sha that ExtractVerifyIdentity reads — never the
// first non-empty head (ExtractHeadSHA's #797 dedup key) and never a later
// tree-less event's head.
func TestExtractVerifyHead_AuthoritativeLastEvent(t *testing.T) {
	b := packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		makeVerifyRunIdentityLine(t, 2, "head-a", "tree-a", "change-a", "failed"),
		makeVerifyRunIdentityLine(t, 3, "head-b", "tree-b", "change-b", "passed"),
		makeVerifyRunIdentityLine(t, 4, "head-c", "", "", "skipped"),
	})
	head, err := ExtractVerifyHead(b)
	if err != nil {
		t.Fatalf("ExtractVerifyHead: %v", err)
	}
	if head != "head-b" {
		t.Errorf("verify head = %q, want head-b (the authoritative event's head)", head)
	}
	if first, _ := ExtractHeadSHA(b); first != "head-a" {
		t.Errorf("ExtractHeadSHA = %q, want head-a — the two readers must differ on this fixture", first)
	}

	// The authoritative event carrying no head_sha yields "" with a nil error;
	// an earlier iteration's head never fills it in.
	b = packLines(t, []Line{
		makeVerifyRunIdentityLine(t, 1, "head-a", "tree-a", "", "failed"),
		makeVerifyRunIdentityLine(t, 2, "", "tree-b", "", "passed"),
	})
	head, err = ExtractVerifyHead(b)
	if err != nil || head != "" {
		t.Errorf("ExtractVerifyHead = (%q, %v), want (\"\", nil)", head, err)
	}
}

// TestExtractVerifyHead_NoVerifyTree pins the sentinel and the hard errors:
// with no authoritative tree there is no event to read a head from.
func TestExtractVerifyHead_NoVerifyTree(t *testing.T) {
	cases := map[string][]Line{
		"no verify_run": {
			{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		},
		"head but no tree_sha": {
			makeVerifyRunIdentityLine(t, 1, "head-a", "", "", "skipped"),
		},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			head, err := ExtractVerifyHead(packLines(t, lines))
			if !errors.Is(err, ErrNoVerifyTreeSHA) || head != "" {
				t.Errorf("ExtractVerifyHead = (%q, %v), want (\"\", ErrNoVerifyTreeSHA)", head, err)
			}
		})
	}
	if _, err := ExtractVerifyHead([]byte("not gzipped")); !errors.Is(err, ErrBadGzip) {
		t.Errorf("err = %v, want ErrBadGzip", err)
	}
	bad := []Line{{Seq: 1, Kind: EventKindVerifyRun, Data: json.RawMessage(`[1,2,3]`)}}
	if _, err := ExtractVerifyHead(packLines(t, bad)); err == nil || !strings.Contains(err.Error(), "parse verify_run payload") {
		t.Errorf("err = %v, want parse-payload error", err)
	}
}

// B3 (#3655): ExtractHeadSHA's first-non-empty rule is UNCHANGED on the same
// multi-iteration fixture — the two extractors deliberately differ.
func TestExtractHeadSHA_FirstNonEmptyUnchangedOnMultiIterationBundle(t *testing.T) {
	got, err := ExtractHeadSHA(multiIterationVerifyBundle(t))
	if err != nil {
		t.Fatalf("ExtractHeadSHA: %v", err)
	}
	if got != "head-a" {
		t.Errorf("head_sha = %q, want head-a (first non-empty — the #797 dedup key rule)", got)
	}
}

// sharedGateIsolationGolden reads the per-class members of the SHARED golden
// testdata/wire/gate_isolation_evidence.json the runner marshals byte-equal
// (#2135).
func sharedGateIsolationGolden(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "gate_isolation_evidence.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode shared wire fixture: %v", err)
	}
	return m
}

// gateEvidenceBundle packs one gate_evidence event with the given payload.
func gateEvidenceBundle(t *testing.T, payload string) []byte {
	t.Helper()
	return packLines(t, []Line{
		{Seq: 1, Kind: "manifest", Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		{Seq: 2, Kind: EventKindGateEvidence, Data: json.RawMessage(payload)},
	})
}

// TestExtractGateEvidence_GateIsolationSharedGolden is the BACKEND half of the
// #2135 wire seam: every class in the shared golden decodes into
// GateIsolationEvidence with the class, path and container_unavailable the
// runner wrote, and re-encodes to the SAME bytes (a dropped or renamed field
// would lose bytes on the round trip).
func TestExtractGateEvidence_GateIsolationSharedGolden(t *testing.T) {
	golden := sharedGateIsolationGolden(t)
	want := map[string]struct{ path, unavailable, credentials string }{
		"fallback":  {"clone", "no gate image configured (FISHHAWK_GATE_IMAGE is empty)", ""},
		"refused":   {"refused", "docker is not a safe runtime", ""},
		"container": {"container", "", "anonymous"},
	}
	for class, w := range want {
		t.Run(class, func(t *testing.T) {
			member, ok := golden[class]
			if !ok {
				t.Fatalf("shared golden has no %q variant", class)
			}
			ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}],"gate_isolation":`+string(member)+`}`))
			if err != nil {
				t.Fatalf("ExtractGateEvidence: %v", err)
			}
			gi := ge.GateIsolation
			if gi == nil {
				t.Fatal("gate_isolation member not decoded")
			}
			if gi.Class != class || gi.Path != w.path {
				t.Errorf("class/path = %q/%q, want %q/%q", gi.Class, gi.Path, class, w.path)
			}
			if w.unavailable == "" && gi.ContainerUnavailable != "" || !strings.Contains(gi.ContainerUnavailable, w.unavailable) {
				t.Errorf("container_unavailable = %q, want %q", gi.ContainerUnavailable, w.unavailable)
			}
			if gi.Credentials != w.credentials {
				t.Errorf("credentials = %q, want %q (E51.26 / #4046: only the container path carries a posture)", gi.Credentials, w.credentials)
			}
			re, err := json.Marshal(gi)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(re, member) {
				t.Errorf("round trip lost bytes:\n got %s\nwant %s", re, member)
			}
		})
	}
}

// TestExtractGateEvidence_GateIsolationDeclaredSharedGolden extends the #2135
// backend half to the E51.3 / #2136 gate_container members: each decodes with
// the image source, the final deciding gate's image identity and the
// unhonoured marker the runner wrote, plus the E51.26 / #4046 credential
// posture, and re-encodes to the SAME bytes — a new field missing from
// GateIsolationEvidence loses bytes on the round trip.
func TestExtractGateEvidence_GateIsolationDeclaredSharedGolden(t *testing.T) {
	golden := sharedGateIsolationGolden(t)
	type want struct {
		class, source, digest, imageID, ctxDigest, dockerfile, buildCtx, warning, unhonored, credentials string
		distinct                                                                                         int
	}
	cases := map[string]want{
		"container_declared": {class: "container", source: "stage", digest: "sha256:9b2e6d1c", imageID: "sha256:3c1f8a6e", warning: "is not digest-pinned",
			credentials: "operator_config"},
		"container_build": {class: "container", source: "workflow", imageID: "sha256:3c1f8a6e", ctxDigest: "sha256:e7a4c1f9",
			dockerfile: "build/gate/Dockerfile", buildCtx: "build/gate", distinct: 2, credentials: "anonymous"},
		"fallback_declared_unhonored": {class: "fallback", source: "stage", unhonored: "gate_container declared (stage) but not honoured"},
	}
	prefix := func(got, want string) bool { return (want == "") == (got == "") && strings.HasPrefix(got, want) }
	for member, w := range cases {
		t.Run(member, func(t *testing.T) {
			raw, ok := golden[member]
			if !ok {
				t.Fatalf("shared golden has no %q variant", member)
			}
			ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}],"gate_isolation":`+string(raw)+`}`))
			if err != nil {
				t.Fatalf("ExtractGateEvidence: %v", err)
			}
			gi := ge.GateIsolation
			if gi == nil {
				t.Fatal("gate_isolation member not decoded")
			}
			if gi.Class != w.class || gi.ImageSource != w.source || gi.DistinctImagesCount != w.distinct ||
				!prefix(gi.ImageDigest, w.digest) || !prefix(gi.ImageID, w.imageID) || !prefix(gi.BuildContextDigest, w.ctxDigest) ||
				gi.BuildDockerfile != w.dockerfile || gi.BuildContext != w.buildCtx ||
				!strings.Contains(gi.PolicyWarning, w.warning) || (w.warning == "") != (gi.PolicyWarning == "") ||
				!strings.Contains(gi.DeclaredUnhonored, w.unhonored) || (w.unhonored == "") != (gi.DeclaredUnhonored == "") ||
				gi.Credentials != w.credentials {
				t.Errorf("decoded = %+v, want %+v", *gi, w)
			}
			re, err := json.Marshal(gi)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(re, raw) {
				t.Errorf("round trip lost bytes:\n got %s\nwant %s", re, raw)
			}
		})
	}
}

// TestExtractGateEvidence_GateIsolationAbsent: an older bundle (or a stage
// where no gate reached the runner's seam) decodes to a nil member.
func TestExtractGateEvidence_GateIsolationAbsent(t *testing.T) {
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.GateIsolation != nil {
		t.Errorf("gate_isolation = %+v, want nil", ge.GateIsolation)
	}
}

// TestExtractGateEvidence_IsolationOnlyCarriesNoVerdict (approval condition 5,
// bundle half): a refusal where no other gate event exists decodes with the
// isolation member and NO verify run, summary or violation — the decoded
// struct offers nothing a consumer could read as "gates ran and passed".
func TestExtractGateEvidence_IsolationOnlyCarriesNoVerdict(t *testing.T) {
	member := sharedGateIsolationGolden(t)["refused"]
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"scope_facts":{"declared_files":2},"gate_isolation":`+string(member)+`}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.GateIsolation == nil || ge.GateIsolation.Class != "refused" {
		t.Fatalf("gate_isolation = %+v, want class refused", ge.GateIsolation)
	}
	if len(ge.VerifyRuns) != 0 || ge.VerifySummary != nil || len(ge.PolicyViolations) != 0 || ge.DiffCoverage != nil {
		t.Errorf("isolation-only evidence decoded a gate verdict: %+v", ge)
	}
}

// TestExtractGateEvidence_CounterfactualObservationsSharedGolden is the
// BACKEND half of the E85.3 / #4143 observation wire seam: the shared golden
// testdata/wire/counterfactual_observation.json — the bytes the runner's
// composeGateEvidence marshals — is itself a valid gate_evidence payload, and
// decodes through ExtractGateEvidence into CounterfactualObservationEvidence
// with every observed verdict preserved (the timeout stays timeout, the error
// keeps its reason), then re-encodes to the SAME bytes (a dropped or renamed
// field would lose bytes on the round trip).
func TestExtractGateEvidence_CounterfactualObservationsSharedGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "counterfactual_observation.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	golden := strings.TrimSuffix(string(raw), "\n")
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, golden))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	want := []struct {
		index             int
		observed, reason  string
		baseline, mutHash string
	}{
		{0, "green", "", "green", "5d41402abc4b2a76b9719d911017c592ae2b6c8e1f4a7d0c3b6e9f2a5d8c1b4e"},
		{1, "red", "", "green", "9e107d9d372bb6826bd81d3542a419d6c4e7f1a0b3d6c9e2f5a8b1d4e7c0f3a6"},
		{2, "timeout", "", "green", "e4d909c290d0fb1ca068ffaddf22cbd0b7c2e5f8a1d4c7b0e3f6a9c2d5b8e1f4"},
		{3, "error", "build_failed", "green", "c3fcd3d76192e4007dfb496cca67e13b7d0a3c6f9e2b5d8a1c4f7e0b3d6a9c2f"},
	}
	obs := ge.CounterfactualObservations
	if len(obs) != len(want) {
		t.Fatalf("observations = %d, want %d", len(obs), len(want))
	}
	for i, w := range want {
		o := obs[i]
		if o.Index != w.index || o.Observed != w.observed || o.Reason != w.reason || o.Baseline != w.baseline || o.MutationSHA256 != w.mutHash {
			t.Errorf("observation %d = %+v, want index %d observed %q reason %q baseline %q mutation %q",
				i, o, w.index, w.observed, w.reason, w.baseline, w.mutHash)
		}
		if o.HeadSHA != "3f9a1c7e5b2d8046a1f3c9e7b5d2a8f6c4e1b9d7" || o.TreeSHA != "a7c4e1f9b6d3a0c8e5f2b9d6a3c0e7f4b1d8a5c2" || o.TimeoutSeconds != 300 || o.DurationMS == 0 {
			t.Errorf("observation %d identity/bounds = %+v", i, o)
		}
	}
	reencoded, err := json.Marshal(struct {
		CounterfactualObservations []CounterfactualObservationEvidence `json:"counterfactual_observations"`
	}{obs})
	if err != nil {
		t.Fatal(err)
	}
	if string(reencoded) != golden {
		t.Fatalf("re-encode drifted from the shared golden:\n got %s\nwant %s", reencoded, golden)
	}
}

// TestExtractGateEvidence_DemandSourcesGolden is the BACKEND half of the
// ADR-161 D6 / #5996 demand_source_evidence seam: the shared golden
// testdata/wire/demand_sources_evidence.json — the bytes the runner's
// composeGateEvidence marshals from a real demandsource.Recorder — decodes
// through ExtractGateEvidence field by field (spec/stage, spec/workflow,
// host_fallback with its variable, default, host_fallback with
// declared_unhonored), then re-encodes to the SAME bytes, so a dropped or
// renamed field loses bytes on the round trip.
func TestExtractGateEvidence_DemandSourcesGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "demand_sources_evidence.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	golden := strings.TrimSuffix(string(raw), "\n")
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, golden))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	want := []DemandSourceEvidence{
		{Field: "stages[].verify.max_iterations", Source: "spec", Level: "stage"},
		{Field: "verify.timeout_seconds", Source: "spec", Level: "workflow"},
		{Field: "stages[].gate_bounds.memory", Source: "host_fallback", Variable: "FISHHAWK_GATE_MEMORY"},
		{Field: "stages[].agent_timeout_seconds", Source: "default"},
		{Field: "stages[].gate_container", Source: "host_fallback", Variable: "FISHHAWK_GATE_IMAGE", DeclaredUnhonored: true},
	}
	if len(ge.DemandSources) != len(want) {
		t.Fatalf("demand_sources = %+v, want %d entries", ge.DemandSources, len(want))
	}
	for i, w := range want {
		if ge.DemandSources[i] != w {
			t.Errorf("demand_sources[%d] = %+v, want %+v", i, ge.DemandSources[i], w)
		}
	}
	reencoded, err := json.Marshal(struct {
		DemandSources []DemandSourceEvidence `json:"demand_sources"`
	}{ge.DemandSources})
	if err != nil {
		t.Fatal(err)
	}
	if string(reencoded) != golden {
		t.Fatalf("re-encode drifted from the shared golden:\n got %s\nwant %s", reencoded, golden)
	}
}

// TestExtractGateEvidence_NoDemandSourcesIsNil: an older bundle's
// gate_evidence (no demand_sources key) decodes to a nil list.
func TestExtractGateEvidence_NoDemandSourcesIsNil(t *testing.T) {
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.DemandSources != nil {
		t.Errorf("DemandSources = %+v, want nil", ge.DemandSources)
	}
}

// TestExtractGateEvidence_NoCounterfactualObservationsIsNil: an older bundle's
// gate_evidence (no counterfactual_observations key) decodes to a nil list.
func TestExtractGateEvidence_NoCounterfactualObservationsIsNil(t *testing.T) {
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.CounterfactualObservations != nil {
		t.Errorf("CounterfactualObservations = %+v, want nil", ge.CounterfactualObservations)
	}
}

// TestGateEvidence_DecodesFlakeAbsorbedGolden is the BACKEND half of the #4229
// verify_flake_absorbed_evidence seam: the shared golden
// testdata/wire/verify_flake_absorbed_evidence.json — the bytes the runner's
// composeGateEvidence marshals — decodes through ExtractGateEvidence into
// FlakeAbsorbedEvidence with every field the runner wrote, and re-encodes to
// the SAME bytes (a dropped or renamed field would lose bytes on the trip).
func TestGateEvidence_DecodesFlakeAbsorbedGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "verify_flake_absorbed_evidence.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	golden := strings.TrimSuffix(string(raw), "\n")
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, golden))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	fa := ge.FlakeAbsorbed
	if fa == nil {
		t.Fatal("FlakeAbsorbed = nil, want the golden member")
	}
	want := FlakeAbsorbedEvidence{
		Iteration: 2,
		TreeSHA:   "c1e8a4f7b2d9e6a3c0f5b8d1e4a7c2f9b6d3e0a5",
		Packages: []string{
			"github.com/kuhlman-labs/fishhawk/backend/internal/run",
			"github.com/kuhlman-labs/fishhawk/runner/internal/upload",
		},
		PackageDirs:   []string{"backend/internal/run", "runner/internal/upload"},
		Tests:         []string{"TestDispatchLiveness_HeartbeatWindow", "TestShipTrace_TerminalEgressBudget"},
		FailedModules: []string{"backend", "runner"},
		PatchCoverage: "pass",
	}
	if fmt.Sprintf("%+v", *fa) != fmt.Sprintf("%+v", want) {
		t.Fatalf("FlakeAbsorbed = %+v\nwant %+v", *fa, want)
	}
	reencoded, err := json.Marshal(struct {
		FlakeAbsorbed *FlakeAbsorbedEvidence `json:"flake_absorbed"`
	}{fa})
	if err != nil {
		t.Fatal(err)
	}
	if string(reencoded) != golden {
		t.Fatalf("re-encode drifted from the shared golden:\n got %s\nwant %s", reencoded, golden)
	}
}

// TestExtractGateEvidence_NoFlakeAbsorbedIsNil: an older bundle's
// gate_evidence (no flake_absorbed key) decodes to a nil member.
func TestExtractGateEvidence_NoFlakeAbsorbedIsNil(t *testing.T) {
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.FlakeAbsorbed != nil {
		t.Errorf("FlakeAbsorbed = %+v, want nil", ge.FlakeAbsorbed)
	}
}

// TestGateEvidence_DecodesFixupCommitClaimsGolden is the BACKEND half of the
// #4337 fixup_commit_claims seam: the shared golden
// testdata/wire/fixup_commit_claims.json — the bytes the runner's
// composeGateEvidence marshals for the incident's commit message — decodes
// through ExtractGateEvidence into FixupCommitClaimsEvidence and re-encodes to
// the SAME bytes (a dropped or renamed field would lose bytes on the trip).
func TestGateEvidence_DecodesFixupCommitClaimsGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "fixup_commit_claims.json"))
	if err != nil {
		t.Fatalf("read shared wire fixture: %v", err)
	}
	golden := strings.TrimSuffix(string(raw), "\n")
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, golden))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	fcc := ge.FixupCommitClaims
	if fcc == nil {
		t.Fatal("FixupCommitClaims = nil, want the golden member")
	}
	want := FixupCommitClaimsEvidence{Claims: []FixupCommitClaimEvidence{{Marker: "Item 3", FileRefs: []string{"injection_test.go"}}}}
	if fmt.Sprintf("%+v", *fcc) != fmt.Sprintf("%+v", want) {
		t.Fatalf("FixupCommitClaims = %+v\nwant %+v", *fcc, want)
	}
	reencoded, err := json.Marshal(struct {
		FixupCommitClaims *FixupCommitClaimsEvidence `json:"fixup_commit_claims_unbacked"`
	}{fcc})
	if err != nil {
		t.Fatal(err)
	}
	if string(reencoded) != golden {
		t.Fatalf("re-encode drifted from the shared golden:\n got %s\nwant %s", reencoded, golden)
	}
}

// TestExtractGateEvidence_NoFixupCommitClaimsIsNil: an older bundle's
// gate_evidence (no fixup_commit_claims_unbacked key) decodes to a nil member.
func TestExtractGateEvidence_NoFixupCommitClaimsIsNil(t *testing.T) {
	ge, err := ExtractGateEvidence(gateEvidenceBundle(t, `{"verify_runs":[{"command":"true","exit_code":0,"outcome":"passed"}]}`))
	if err != nil {
		t.Fatalf("ExtractGateEvidence: %v", err)
	}
	if ge.FixupCommitClaims != nil {
		t.Errorf("FixupCommitClaims = %+v, want nil", ge.FixupCommitClaims)
	}
}

// gzipRaw gzips raw verbatim so a test controls every byte of the
// decompressed stream (line endings, an unterminated last line).
func gzipRaw(t *testing.T, raw []byte) []byte {
	t.Helper()
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

// oversizedEventLine is a valid event Line whose JSON encoding is ~5 MiB:
// above the old 4 MiB bufio.Scanner cap and below MaxLineBytes by
// construction (#5535).
func oversizedEventLine(t *testing.T) Line {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"text": strings.Repeat("x", 5*1024*1024)})
	if err != nil {
		t.Fatal(err)
	}
	return Line{Seq: 2, Kind: "agent_output", Data: payload}
}

// TestReadEvents_LineOverOldScannerCap pins #5535: a bundle whose single
// event line exceeds the old 4 MiB Scanner cap still yields every line,
// and its git_diff, instead of making the whole bundle unreadable.
func TestReadEvents_LineOverOldScannerCap(t *testing.T) {
	big := oversizedEventLine(t)
	// Above the old 4 MiB cap by construction; below the 16 MiB
	// MaxLineBytes, which the reader itself enforces.
	if n := len(big.Data); n <= 4*1024*1024 {
		t.Fatalf("fixture line = %d bytes, want over the old 4 MiB cap", n)
	}
	diff := makeDiffLine(t, "origin/main", [2]string{"a.go", "M"}, [2]string{"b.go", "A"})
	diff.Seq = 3
	b := packLines(t, []Line{
		{Seq: 1, Kind: EventKindManifest, Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		big,
		diff,
	})
	lines, err := ReadEvents(b)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(lines))
	}
	if !bytes.Equal(lines[1].Data, big.Data) {
		t.Errorf("oversized line data was not carried intact")
	}
	d, err := ExtractDiff(b)
	if err != nil {
		t.Fatalf("ExtractDiff = %v, want nil", err)
	}
	if len(d.ChangedFiles) != 2 {
		t.Errorf("ChangedFiles = %d, want 2", len(d.ChangedFiles))
	}
}

// TestReadBundleLine_EnforcesCap pins the per-line bound: a line one byte
// over max is ErrLineTooLong and a line exactly at max is accepted, both
// when it is newline-terminated and when it is the final unterminated
// line. A buffer smaller than the line exercises the ErrBufferFull
// accumulation.
func TestReadBundleLine_EnforcesCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"at cap terminated", strings.Repeat("a", 16) + "\n", false},
		{"at cap unterminated", strings.Repeat("a", 16), false},
		{"over cap terminated", strings.Repeat("a", 17) + "\n", true},
		{"over cap unterminated", strings.Repeat("a", 17), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReaderSize(strings.NewReader(tc.in), 16)
			got, err := readBundleLine(br, 16)
			if tc.wantErr {
				if !errors.Is(err, ErrLineTooLong) {
					t.Fatalf("err = %v, want ErrLineTooLong", err)
				}
				return
			}
			if err != nil || string(got) != strings.Repeat("a", 16) {
				t.Fatalf("got %q, %v; want the 16-byte line", got, err)
			}
		})
	}
}

// TestReadEvents_LineCapIsUnreadable pins the real MaxLineBytes through
// ReadEvents and ExtractDiff: one line over it makes the bundle
// unreadable (ErrLineTooLong), never a no-diff bundle.
func TestReadEvents_LineCapIsUnreadable(t *testing.T) {
	if MaxLineBytes != 16*1024*1024 {
		t.Fatalf("MaxLineBytes = %d, want 16 MiB (#5535 approval condition B4)", MaxLineBytes)
	}
	raw := []byte(`{"seq":1,"kind":"manifest","data":{}}` + "\n" + strings.Repeat("y", MaxLineBytes+1) + "\n")
	_, err := ExtractDiff(gzipRaw(t, raw))
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("ExtractDiff err = %v, want ErrLineTooLong", err)
	}
	if errors.Is(err, ErrNoDiffEvent) {
		t.Fatalf("an over-cap line must not read as ErrNoDiffEvent")
	}
}

// TestReadEvents_DecompressedTotalCap pins the total decompressed bound:
// a stream one byte over maxTotal fails with ErrDecompressedTooLarge and a
// stream exactly at it reads. The real constant is pinned by value; the
// behavior is exercised at a small bound so the test stays cheap.
func TestReadEvents_DecompressedTotalCap(t *testing.T) {
	if MaxDecompressedBytes != 256*1024*1024 {
		t.Fatalf("MaxDecompressedBytes = %d, want 256 MiB (#5535 approval condition B4)", MaxDecompressedBytes)
	}
	line := `{"seq":1,"kind":"manifest","data":{}}` + "\n"
	raw := []byte(line + line)
	b := gzipRaw(t, raw)

	lines, err := readEvents(b, MaxLineBytes, int64(len(raw)))
	if err != nil || len(lines) != 2 {
		t.Fatalf("at the bound: lines = %d, err = %v; want 2, nil", len(lines), err)
	}
	_, err = readEvents(b, MaxLineBytes, int64(len(raw)-1))
	if !errors.Is(err, ErrDecompressedTooLarge) {
		t.Fatalf("over the bound: err = %v, want ErrDecompressedTooLarge", err)
	}
}

// TestReadEvents_ScannerParity pins bufio.ScanLines parity for the new
// reader: CRLF endings are stripped, a final unterminated line is
// returned, a trailing newline yields no extra line, and an empty line is
// still a parse error.
func TestReadEvents_ScannerParity(t *testing.T) {
	l1 := `{"seq":1,"kind":"manifest","data":{}}`
	l2 := `{"seq":2,"kind":"x"}`
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{"crlf", l1 + "\r\n" + l2 + "\r\n", 2},
		{"unterminated final line", l1 + "\n" + l2, 2},
		{"trailing newline", l1 + "\n" + l2 + "\n", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := ReadEvents(gzipRaw(t, []byte(tc.raw)))
			if err != nil {
				t.Fatalf("ReadEvents = %v", err)
			}
			if len(lines) != tc.want || lines[1].Kind != "x" {
				t.Fatalf("lines = %+v, want %d with the second kind x", lines, tc.want)
			}
		})
	}
	_, err := ReadEvents(gzipRaw(t, []byte(l1+"\n\n"+l2+"\n")))
	if err == nil || !strings.Contains(err.Error(), "parse line") {
		t.Fatalf("empty line: err = %v, want a parse-line error", err)
	}
}

// TestReadEvents_TruncatedGzipIsReadError pins that a gzip stream cut
// mid-body is a read error, and that ExtractDiff never reports it as the
// genuine ErrNoDiffEvent no-changes case.
func TestReadEvents_TruncatedGzipIsReadError(t *testing.T) {
	diff := makeDiffLine(t, "origin/main", [2]string{"a.go", "M"})
	b := packLines(t, []Line{
		{Seq: 1, Kind: EventKindManifest, Data: json.RawMessage(`{"bundle_schema":"v1"}`)},
		diff,
	})
	cut := b[:len(b)-12]
	_, err := ExtractDiff(cut)
	if err == nil {
		t.Fatal("ExtractDiff on a truncated gzip = nil, want a read error")
	}
	if errors.Is(err, ErrNoDiffEvent) {
		t.Fatalf("truncated gzip read as ErrNoDiffEvent: %v", err)
	}
	if !strings.Contains(err.Error(), "bundle: read:") {
		t.Errorf("err = %v, want a `bundle: read:` error", err)
	}
}

// --- PeekManifest (#5535) ---

// peekPinnedManifestLine is a manifest line declaring a verify pin.
const peekPinnedManifestLine = `{"seq":1,"kind":"manifest","data":{"bundle_schema":"v1","run_id":"r","stage_id":"s","agent":"claude-code","generated_at":"2026-11-27T12:00:00Z","verify_pin_head_sha":"0123456789abcdef0123456789abcdef01234567"}}`

// TestPeekManifest_ReadsLineOnePastMalformedLaterLine pins the reason
// PeekManifest exists: a malformed line 2 makes ReadEvents (and so
// ExtractManifest) fail, but PeekManifest still returns the line-1 manifest
// and its declared verify pin.
func TestPeekManifest_ReadsLineOnePastMalformedLaterLine(t *testing.T) {
	b := gzipRaw(t, []byte(peekPinnedManifestLine+"\n{not json\n"))
	if _, err := ExtractManifest(b); err == nil {
		t.Fatal("fixture: ExtractManifest must fail on the malformed line 2, or this test isolates nothing")
	}
	m, err := PeekManifest(b)
	if err != nil {
		t.Fatalf("PeekManifest: %v", err)
	}
	if m.VerifyPinHeadSHA != "0123456789abcdef0123456789abcdef01234567" || m.Agent != "claude-code" {
		t.Errorf("PeekManifest = %+v, want the line-1 manifest with its verify pin", m)
	}
}

// TestPeekManifest_DoesNotReadPastLineOne pins that the later lines are not
// read: at a line bound equal to line 1, line 2 is over the bound and fails
// readEvents with ErrLineTooLong, yet the peek succeeds.
func TestPeekManifest_DoesNotReadPastLineOne(t *testing.T) {
	bound := len(peekPinnedManifestLine)
	raw := []byte(peekPinnedManifestLine + "\n" + strings.Repeat("y", bound+1) + "\n")
	b := gzipRaw(t, raw)
	if _, err := readEvents(b, bound, MaxDecompressedBytes); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("fixture: readEvents err = %v, want ErrLineTooLong on line 2", err)
	}
	m, err := peekManifest(b, bound)
	if err != nil || m.VerifyPinHeadSHA == "" {
		t.Fatalf("peekManifest at a line bound equal to line 1 = %+v, %v; want the manifest", m, err)
	}
}

func TestPeekManifest_Errors(t *testing.T) {
	t.Run("corrupt gzip header", func(t *testing.T) {
		_, err := PeekManifest([]byte("not gzip"))
		if !errors.Is(err, ErrBadGzip) {
			t.Fatalf("err = %v, want ErrBadGzip", err)
		}
	})
	t.Run("non-manifest line 1", func(t *testing.T) {
		_, err := PeekManifest(gzipRaw(t, []byte(`{"seq":1,"kind":"raw","data":{}}`+"\n"+peekPinnedManifestLine+"\n")))
		if !errors.Is(err, ErrNoManifest) {
			t.Fatalf("err = %v, want ErrNoManifest", err)
		}
	})
	t.Run("empty bundle", func(t *testing.T) {
		_, err := PeekManifest(gzipRaw(t, nil))
		if !errors.Is(err, ErrNoManifest) {
			t.Fatalf("err = %v, want ErrNoManifest", err)
		}
	})
	t.Run("line 1 over the bound", func(t *testing.T) {
		_, err := peekManifest(gzipRaw(t, []byte(peekPinnedManifestLine+"\n")), len(peekPinnedManifestLine)-1)
		if !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("err = %v, want ErrLineTooLong", err)
		}
	})
	t.Run("malformed manifest payload", func(t *testing.T) {
		_, err := PeekManifest(gzipRaw(t, []byte(`{"seq":1,"kind":"manifest","data":{"verify_pin_head_sha":7}}`+"\n")))
		if err == nil || errors.Is(err, ErrNoManifest) || !strings.Contains(err.Error(), "bundle: parse manifest") {
			t.Fatalf("err = %v, want a `bundle: parse manifest` error", err)
		}
	})
}

// TestManifest_DecodesVerifyPinGolden is the backend end of the shared
// manifest golden (#5535): runner/internal/bundle's test packs a fixed
// PackInputs and asserts its manifest data equals
// testdata/wire/bundle_manifest_verify_pin.json; this decodes the same
// bytes into Manifest and reads verify_pin_head_sha, through PeekManifest
// and ExtractManifest alike.
func TestManifest_DecodesVerifyPinGolden(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "bundle_manifest_verify_pin.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(golden, &m); err != nil {
		t.Fatalf("decode golden into Manifest: %v", err)
	}
	const want = "0123456789abcdef0123456789abcdef01234567"
	if m.VerifyPinHeadSHA != want {
		t.Fatalf("Manifest.VerifyPinHeadSHA = %q, want %q: the json tag drifted from the runner's", m.VerifyPinHeadSHA, want)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, golden); err != nil {
		t.Fatal(err)
	}
	b := packLines(t, []Line{
		{Seq: 1, Kind: EventKindManifest, Data: compact.Bytes()},
		{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
	})
	for name, read := range map[string]func([]byte) (Manifest, error){"PeekManifest": PeekManifest, "ExtractManifest": ExtractManifest} {
		got, err := read(b)
		if err != nil || got.VerifyPinHeadSHA != want || !got.PushAndOpenPR {
			t.Errorf("%s = %+v, %v; want the golden's verify pin and push_and_open_pr", name, got, err)
		}
	}
}

// TestExtractManifest_AmendmentParkFlags is the backend end of the shared
// golden testdata/wire/amendment_park_manifest_flags.json (#5412): the runner
// bundle test packs each case and asserts its manifest data equals the golden;
// this decodes the same bytes into Manifest through ExtractManifest and
// PeekManifest and reads amendment_park_pending and agent_failure_category.
func TestExtractManifest_AmendmentParkFlags(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "amendment_park_manifest_flags.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var golden map[string]json.RawMessage
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("golden: %v", err)
	}
	want := map[string]struct {
		park     bool
		failed   bool
		category string
	}{
		"park_pending":        {park: true},
		"wait_expired_failed": {failed: true, category: "C"},
	}
	if len(golden) != len(want) {
		t.Fatalf("golden has %d cases, want %d", len(golden), len(want))
	}
	for name, w := range want {
		t.Run(name, func(t *testing.T) {
			var compact bytes.Buffer
			if err := json.Compact(&compact, golden[name]); err != nil {
				t.Fatal(err)
			}
			b := packLines(t, []Line{
				{Seq: 1, Kind: EventKindManifest, Data: compact.Bytes()},
				{Seq: 2, Kind: "trailer", Data: json.RawMessage(`{}`)},
			})
			for reader, read := range map[string]func([]byte) (Manifest, error){"ExtractManifest": ExtractManifest, "PeekManifest": PeekManifest} {
				m, err := read(b)
				if err != nil {
					t.Fatalf("%s: %v", reader, err)
				}
				if m.AmendmentParkPending != w.park || m.AgentFailed != w.failed || m.AgentFailureCategory != w.category {
					t.Fatalf("%s = park %v failed %v category %q; want %v %v %q: a json tag drifted from the runner's",
						reader, m.AmendmentParkPending, m.AgentFailed, m.AgentFailureCategory, w.park, w.failed, w.category)
				}
			}
		})
	}
}
