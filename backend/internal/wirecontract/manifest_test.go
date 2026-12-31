package wirecontract

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeGo writes a Go source fixture into dir and returns its path. Fixtures
// are temp-dir sources written by the test, never the real tree, so a RED lands
// on the behavioral assertion and not on fixture setup.
func writeGo(t *testing.T, dir, name, src string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// onePairCheck runs checkPair for a single pair against a fixture root (a temp
// dir treated as the repo root), so a unit test can drive one contract in
// isolation.
func onePairCheck(root string, p Pair) []error {
	return checkPair(root, p)
}

func hasErrContaining(errs []error, sub string) bool {
	for _, e := range errs {
		if strings.Contains(e.Error(), sub) {
			return true
		}
	}
	return false
}

// --- C1: consumer-only json name is a violation in both modes ---

func TestCheck_ConsumerOnlyNameIsViolation(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"`\n B string `json:\"b\"` }\n")
	for _, mode := range []Mode{ModeExact, ModeSubset} {
		p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: mode}
		errs := onePairCheck(dir, p)
		if len(errs) == 0 {
			t.Fatalf("mode %d: expected a violation for consumer-only name %q", mode, "b")
		}
		if mode == ModeSubset && !hasErrContaining(errs, "never emits") {
			t.Errorf("subset: expected a 'never emits' violation, got %v", errs)
		}
	}
}

// --- C2: undeclared emitter-only name is a violation under ModeSubset;
// an Allowance / EmitterOnlyUnchecked suppresses it ---

func TestCheck_UndeclaredEmitterOnlyNameIsViolation(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"`\n Extra string `json:\"extra\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset}
	errs := onePairCheck(dir, p)
	if !hasErrContaining(errs, "AllowedEmitterOnly") {
		t.Fatalf("expected an emitter-only violation naming AllowedEmitterOnly, got %v", errs)
	}
}

func TestCheck_AllowedEmitterOnlySuppresses(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"`\n Extra string `json:\"extra\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset,
		AllowedEmitterOnly: []Allowance{{JSONName: "extra", Reason: "SPA only"}}}
	if errs := onePairCheck(dir, p); len(errs) != 0 {
		t.Fatalf("an allowance must suppress the emitter-only violation, got %v", errs)
	}
}

func TestCheck_EmitterOnlyUncheckedSuppresses(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"`\n Extra string `json:\"extra\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset, EmitterOnlyUnchecked: true}
	if errs := onePairCheck(dir, p); len(errs) != 0 {
		t.Fatalf("EmitterOnlyUnchecked must suppress the emitter-only violation, got %v", errs)
	}
}

// --- C3: option (omitempty) drift is a violation under ModeExact, tolerated
// under ModeSubset (the deliberate asymmetry) ---

func TestCheck_ExactModeRejectsOptionDrift(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ X string `json:\"x,omitempty\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ X string `json:\"x\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeExact}
	if errs := onePairCheck(dir, p); !hasErrContaining(errs, "ModeExact tag mismatch") {
		t.Fatalf("ModeExact must reject omitempty drift, got %v", errs)
	}
}

func TestCheck_SubsetModeIgnoresOptionDrift(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ X string `json:\"x,omitempty\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ X string `json:\"x\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset}
	if errs := onePairCheck(dir, p); len(errs) != 0 {
		t.Fatalf("ModeSubset must tolerate omitempty drift (the deliberate asymmetry), got %v", errs)
	}
}

// --- CONDITION 3: any subset-mode option OTHER than omitempty fails closed ---

func TestCheck_SubsetModeRejectsStringOptionOnEmitter(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ X int `json:\"x,string\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ X int `json:\"x\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset}
	errs := onePairCheck(dir, p)
	if !hasErrContaining(errs, "unanalysed tag option") || !hasErrContaining(errs, "string") {
		t.Fatalf("subset mode must fail closed on a `,string` emitter option naming it, got %v", errs)
	}
}

func TestCheck_SubsetModeRejectsStringOptionOnConsumer(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ X int `json:\"x\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ X int `json:\"x,string\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeSubset}
	errs := onePairCheck(dir, p)
	if !hasErrContaining(errs, "unanalysed tag option") || !hasErrContaining(errs, "string") {
		t.Fatalf("subset mode must fail closed on a `,string` consumer option naming it, got %v", errs)
	}
}

// --- C4: marker-bearing struct absent from manifest AND exemptions ---

func TestCompleteness_UncoveredMarkerDeclarationIsViolation(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "cov.go", "package p\n// CROSS-MODULE WIRE CONTRACT: pins something.\ntype Orphan struct{ A string `json:\"a\"` }\n")
	m := Manifest{CoveredFiles: []string{"cov.go"}}
	errs := checkCompleteness(dir, m)
	if !hasErrContaining(errs, "Orphan") || !hasErrContaining(errs, "marker") {
		t.Fatalf("an uncovered marker-bearing struct must be a violation naming it, got %v", errs)
	}
}

func TestCompleteness_ExemptionSuppresses(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "cov.go", "package p\n// CROSS-MODULE WIRE CONTRACT: pins something.\ntype Orphan struct{ A string `json:\"a\"` }\n")
	m := Manifest{CoveredFiles: []string{"cov.go"}, UnpairedExemptions: []Endpoint{{File: "cov.go", Type: "Orphan"}}}
	if errs := checkCompleteness(dir, m); len(errs) != 0 {
		t.Fatalf("an exemption must suppress the uncovered-declaration violation, got %v", errs)
	}
}

func TestCompleteness_FieldCommentMarkerIsDetected(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "cov.go", "package p\ntype Host struct{\n // CROSS-MODULE WIRE CONTRACT: this field's tag is load-bearing.\n A string `json:\"a\"` }\n")
	m := Manifest{CoveredFiles: []string{"cov.go"}}
	if errs := checkCompleteness(dir, m); !hasErrContaining(errs, "Host") {
		t.Fatalf("a marker in a FIELD comment must be detected on the enclosing struct, got %v", errs)
	}
}

// --- C5: endpoint resolution fails closed ---

func TestCheck_MissingFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "nope.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeExact}
	if errs := onePairCheck(dir, p); !hasErrContaining(errs, "nope.go") {
		t.Fatalf("a nonexistent file must fail closed naming it, got %v", errs)
	}
}

func TestCheck_MissingTypeFailsClosed(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"` }\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "Missing"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeExact}
	if errs := onePairCheck(dir, p); !hasErrContaining(errs, `type "Missing" not found`) {
		t.Fatalf("a nonexistent type must fail closed naming it, got %v", errs)
	}
}

func TestCheck_NonStructTypeFailsClosed(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "emit.go", "package p\ntype E = string\n")
	writeGo(t, dir, "cons.go", "package p\ntype C struct{ A string `json:\"a\"` }\n")
	p := Pair{Name: "t", Anchor: "x", Emitter: Endpoint{File: "emit.go", Type: "E"}, Consumer: Endpoint{File: "cons.go", Type: "C"}, Mode: ModeExact}
	if errs := onePairCheck(dir, p); !hasErrContaining(errs, "is not a struct") {
		t.Fatalf("a non-struct type must fail closed, got %v", errs)
	}
}

// --- C6: RepoRoot fails closed when no go.work exists above the start dir ---

func TestRepoRoot_NoGoWorkFailsClosed(t *testing.T) {
	dir := t.TempDir() // a temp dir outside the repo, with no go.work above it
	root, err := repoRootFrom(dir)
	if err == nil {
		t.Fatalf("repoRootFrom must fail closed with no go.work above %q, got root=%q", dir, root)
	}
	if !strings.Contains(err.Error(), "go.work") {
		t.Errorf("error must name the missing marker, got %v", err)
	}
}

// --- C7: unresolvable embedded type fails closed ---

func TestExtract_UnresolvableEmbeddedFailsClosed(t *testing.T) {
	dir := t.TempDir()
	// Sibling is declared in ANOTHER file, so it cannot be resolved in this one.
	path := writeGo(t, dir, "emit.go", "package p\ntype E struct{ Sibling\n A string `json:\"a\"` }\n")
	_, err := ExtractStruct(path, "E")
	if err == nil {
		t.Fatal("an embedded type absent from the same file must fail closed")
	}
	if !strings.Contains(err.Error(), "Sibling") {
		t.Errorf("error must name the unresolvable embedded type, got %v", err)
	}
}

// --- Positive: embedded-field flattening, dash-skip, untagged naming ---

func TestExtract_FlattensEmbeddedStruct(t *testing.T) {
	dir := t.TempDir()
	path := writeGo(t, dir, "emit.go", "package p\ntype Inner struct{ Title string `json:\"title\"` }\ntype Outer struct{\n Outcome string `json:\"outcome\"`\n Inner }\n")
	fields, err := ExtractStruct(path, "Outer")
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	names := jsonNames(fields)
	if !contains(names, "outcome") || !contains(names, "title") {
		t.Fatalf("embedded fields must be flattened in place, got %v", names)
	}
}

func TestExtract_SkipsDashTag(t *testing.T) {
	dir := t.TempDir()
	path := writeGo(t, dir, "emit.go", "package p\ntype E struct{ A string `json:\"a\"`\n B string `json:\"-\"` }\n")
	fields, err := ExtractStruct(path, "E")
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if names := jsonNames(fields); contains(names, "-") || contains(names, "B") || len(names) != 1 {
		t.Fatalf("a json:\"-\" field must be skipped, got %v", names)
	}
}

func TestExtract_UntaggedFieldUsesGoName(t *testing.T) {
	dir := t.TempDir()
	path := writeGo(t, dir, "emit.go", "package p\ntype E struct{ Untagged string\n lower string }\n")
	fields, err := ExtractStruct(path, "E")
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	names := jsonNames(fields)
	if !contains(names, "Untagged") {
		t.Fatalf("an untagged exported field must take its Go name, got %v", names)
	}
	if contains(names, "lower") {
		t.Fatalf("an unexported field must be skipped, got %v", names)
	}
}

// --- Concern (high): an anonymous embedded field with an EMPTY-name json tag
// (`json:",omitempty"`) is flattened, NOT treated as a named field using the Go
// type name — matching encoding/json, where tag OPTIONS alone never make an
// embedded field named. This is the discriminating regression for the guard
// bug: before the fix "Inner" appeared as a named wire field and "title" (the
// promoted field) vanished. ---

func TestExtract_EmptyNameTaggedEmbeddedIsFlattened(t *testing.T) {
	dir := t.TempDir()
	path := writeGo(t, dir, "emit.go", "package p\ntype Inner struct{ Title string `json:\"title\"` }\ntype Outer struct{\n Outcome string `json:\"outcome\"`\n Inner `json:\",omitempty\"` }\n")
	fields, err := ExtractStruct(path, "Outer")
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	names := jsonNames(fields)
	if !contains(names, "title") {
		t.Fatalf("an empty-name-tagged embedded struct must be flattened, promoting %q; got %v", "title", names)
	}
	if contains(names, "Inner") {
		t.Fatalf("an empty json name must NOT make the embedded field named %q; got %v", "Inner", names)
	}
}

// The kept-behavior counterpart: a NON-EMPTY embedded tag name still makes it a
// named field (not flattened), so the fix narrows only the empty-name case.
func TestExtract_NonEmptyNameTaggedEmbeddedIsNamed(t *testing.T) {
	dir := t.TempDir()
	path := writeGo(t, dir, "emit.go", "package p\ntype Inner struct{ Title string `json:\"title\"` }\ntype Outer struct{ Inner `json:\"inner\"` }\n")
	fields, err := ExtractStruct(path, "Outer")
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	names := jsonNames(fields)
	if !contains(names, "inner") {
		t.Fatalf("a non-empty embedded tag name must make it a named field %q; got %v", "inner", names)
	}
	if contains(names, "title") {
		t.Fatalf("a named embedded field must NOT be flattened; got %v", names)
	}
}

// --- Concern (medium): the fail-closed parse-error branches in ExtractStruct
// and markerBearingStructs are exercised by malformed-source fixtures. The
// real-tree tests parse only valid committed files, so these hold the branches
// honest. ---

func TestExtract_MalformedSourceFailsClosed(t *testing.T) {
	dir := t.TempDir()
	// An illegal token (@) makes the file unparseable.
	path := writeGo(t, dir, "bad.go", "package p\nvar x = @\n")
	if _, err := ExtractStruct(path, "E"); err == nil {
		t.Fatal("a syntactically invalid source must fail closed in ExtractStruct")
	} else if !strings.Contains(err.Error(), "parse") {
		t.Errorf("error must name the parse failure, got %v", err)
	}
}

func TestCompleteness_MalformedSourceFailsClosed(t *testing.T) {
	dir := t.TempDir()
	writeGo(t, dir, "bad.go", "package p\nvar x = @\n")
	m := Manifest{CoveredFiles: []string{"bad.go"}}
	if errs := checkCompleteness(dir, m); !hasErrContaining(errs, "parse") {
		t.Fatalf("a syntactically invalid covered file must fail closed in the completeness sweep, got %v", errs)
	}
}

// --- Positive against the REAL tree: embedded flattening contributes the
// HeldCommitPRText names, so the subset check is not vacuously satisfied ---

func TestExtract_RunnerScopeParkBodyCarriesHeldCommitPRText(t *testing.T) {
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	path := filepath.Join(root, filepath.FromSlash(uploadFile))
	fields, err := ExtractStruct(path, "pullRequestScopeParkBody")
	if err != nil {
		t.Fatalf("extract pullRequestScopeParkBody: %v", err)
	}
	names := jsonNames(fields)
	if !contains(names, "title") || !contains(names, "body") {
		t.Fatalf("without embedded flattening, HeldCommitPRText's title/body vanish and the subset check passes vacuously; got %v", names)
	}
}

func jsonNames(fields []Field) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.JSONName)
	}
	return out
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// TestSeedManifest_RegistersReapFailureRequestPair pins the #3598 registration:
// reap_failure.go is a covered file and the runner's self-report body is paired
// EXACT with the server's reapFailureRequest, resolving to the expected_attempt
// field on both sides — so dropping the row, the covered file or the field
// fails here rather than leaving the contract unguarded.
func TestSeedManifest_RegistersReapFailureRequestPair(t *testing.T) {
	m := SeedManifest()
	covered := false
	for _, f := range m.CoveredFiles {
		if f == reapFailureGo {
			covered = true
		}
	}
	if !covered {
		t.Errorf("CoveredFiles missing %s", reapFailureGo)
	}
	var pair *Pair
	for i := range m.Pairs {
		if m.Pairs[i].Name == "reap_failure_request" {
			pair = &m.Pairs[i]
		}
	}
	if pair == nil {
		t.Fatal("seed manifest has no reap_failure_request pair")
	}
	if pair.Mode != ModeExact {
		t.Errorf("reap_failure_request mode = %v, want ModeExact", pair.Mode)
	}
	if pair.Emitter != (Endpoint{File: uploadFile, Type: "reapFailureRequestBody"}) ||
		pair.Consumer != (Endpoint{File: reapFailureGo, Type: "reapFailureRequest"}) {
		t.Errorf("reap_failure_request endpoints = %+v -> %+v", pair.Emitter, pair.Consumer)
	}
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, ep := range []Endpoint{pair.Emitter, pair.Consumer} {
		fields, err := ExtractStruct(filepath.Join(root, filepath.FromSlash(ep.File)), ep.Type)
		if err != nil {
			t.Fatalf("extract %s.%s: %v", ep.File, ep.Type, err)
		}
		found := false
		for _, f := range fields {
			if f.JSONName == "expected_attempt" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s.%s carries no expected_attempt wire field: %+v", ep.File, ep.Type, fields)
		}
	}
}

// TestSeedManifest_RegistersGateIsolationEvidencePair pins the #2135
// registration: both files are swept, and the runner's flat
// gateIsolationEvidence is paired EXACT with bundle.GateIsolationEvidence,
// resolving to the class and container_unavailable fields on both sides — so
// dropping the row, a covered file or a field fails here rather than leaving
// the contract unguarded.
func TestSeedManifest_RegistersGateIsolationEvidencePair(t *testing.T) {
	m := SeedManifest()
	covered := map[string]bool{}
	for _, f := range m.CoveredFiles {
		covered[f] = true
	}
	for _, f := range []string{runnerGateEvidenceGo, bundleGo} {
		if !covered[f] {
			t.Errorf("CoveredFiles missing %s", f)
		}
	}
	var pair *Pair
	for i := range m.Pairs {
		if m.Pairs[i].Name == "gate_isolation_evidence" {
			pair = &m.Pairs[i]
		}
	}
	if pair == nil {
		t.Fatal("seed manifest has no gate_isolation_evidence pair")
	}
	if pair.Mode != ModeExact {
		t.Errorf("gate_isolation_evidence mode = %v, want ModeExact", pair.Mode)
	}
	if pair.Emitter != (Endpoint{File: runnerGateEvidenceGo, Type: "gateIsolationEvidence"}) ||
		pair.Consumer != (Endpoint{File: bundleGo, Type: "GateIsolationEvidence"}) {
		t.Errorf("gate_isolation_evidence endpoints = %+v -> %+v", pair.Emitter, pair.Consumer)
	}
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, ep := range []Endpoint{pair.Emitter, pair.Consumer} {
		fields, err := ExtractStruct(filepath.Join(root, filepath.FromSlash(ep.File)), ep.Type)
		if err != nil {
			t.Fatalf("extract %s.%s: %v", ep.File, ep.Type, err)
		}
		names := map[string]bool{}
		for _, f := range fields {
			names[f.JSONName] = true
		}
		for _, want := range []string{"class", "path", "container_unavailable"} {
			if !names[want] {
				t.Errorf("%s.%s carries no %s wire field: %+v", ep.File, ep.Type, want, fields)
			}
		}
	}
}

// TestSeedManifest_RegistersVerifyFlakeAbsorbedEvidencePair pins the #4229
// registration: the runner's flat flakeAbsorbedEvidence is paired EXACT with
// bundle.FlakeAbsorbedEvidence, resolving to the tree_sha, tests and
// patch_coverage fields on both sides — so dropping the row or a field fails
// here rather than leaving the audit row's source unguarded.
func TestSeedManifest_RegistersVerifyFlakeAbsorbedEvidencePair(t *testing.T) {
	m := SeedManifest()
	var pair *Pair
	for i := range m.Pairs {
		if m.Pairs[i].Name == "verify_flake_absorbed_evidence" {
			pair = &m.Pairs[i]
		}
	}
	if pair == nil {
		t.Fatal("seed manifest has no verify_flake_absorbed_evidence pair")
	}
	if pair.Mode != ModeExact {
		t.Errorf("verify_flake_absorbed_evidence mode = %v, want ModeExact", pair.Mode)
	}
	if pair.Emitter != (Endpoint{File: runnerGateEvidenceGo, Type: "flakeAbsorbedEvidence"}) ||
		pair.Consumer != (Endpoint{File: bundleGo, Type: "FlakeAbsorbedEvidence"}) {
		t.Errorf("verify_flake_absorbed_evidence endpoints = %+v -> %+v", pair.Emitter, pair.Consumer)
	}
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, ep := range []Endpoint{pair.Emitter, pair.Consumer} {
		fields, err := ExtractStruct(filepath.Join(root, filepath.FromSlash(ep.File)), ep.Type)
		if err != nil {
			t.Fatalf("extract %s.%s: %v", ep.File, ep.Type, err)
		}
		names := map[string]bool{}
		for _, f := range fields {
			names[f.JSONName] = true
		}
		for _, want := range []string{"tree_sha", "tests", "patch_coverage"} {
			if !names[want] {
				t.Errorf("%s.%s carries no %s wire field: %+v", ep.File, ep.Type, want, fields)
			}
		}
	}
}

// TestSeedManifest_RegistersDemandSourceEvidencePair pins the ADR-161 D6 /
// #5996 registration: the runner's flat demandSourceEvidence is paired EXACT
// with bundle.DemandSourceEvidence, resolving every wire field on both sides —
// so dropping the row or a field fails here, and a one-sided json-tag edit
// reddens here and in the manifest-wide TestCrossModuleWireParity.
func TestSeedManifest_RegistersDemandSourceEvidencePair(t *testing.T) {
	m := SeedManifest()
	var pair *Pair
	for i := range m.Pairs {
		if m.Pairs[i].Name == "demand_source_evidence" {
			pair = &m.Pairs[i]
		}
	}
	if pair == nil {
		t.Fatal("seed manifest has no demand_source_evidence pair")
	}
	if pair.Mode != ModeExact || pair.Anchor != "#5996" {
		t.Errorf("demand_source_evidence mode/anchor = %v/%s, want ModeExact/#5996", pair.Mode, pair.Anchor)
	}
	if pair.Emitter != (Endpoint{File: runnerGateEvidenceGo, Type: "demandSourceEvidence"}) ||
		pair.Consumer != (Endpoint{File: bundleGo, Type: "DemandSourceEvidence"}) {
		t.Errorf("demand_source_evidence endpoints = %+v -> %+v", pair.Emitter, pair.Consumer)
	}
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, ep := range []Endpoint{pair.Emitter, pair.Consumer} {
		fields, err := ExtractStruct(filepath.Join(root, filepath.FromSlash(ep.File)), ep.Type)
		if err != nil {
			t.Fatalf("extract %s.%s: %v", ep.File, ep.Type, err)
		}
		names := map[string]bool{}
		for _, f := range fields {
			names[f.JSONName] = true
		}
		for _, want := range []string{"field", "source", "level", "variable", "declared_unhonored"} {
			if !names[want] {
				t.Errorf("%s.%s carries no %s wire field: %+v", ep.File, ep.Type, want, fields)
			}
		}
	}
	if violations := Check(root, Manifest{Pairs: []Pair{*pair}}); len(violations) != 0 {
		t.Errorf("demand_source_evidence pair has tag drift: %v", violations)
	}
}

// TestSeedManifest_RegistersStageProgressReportPair pins the #4023
// registration: stage_progress.go is a covered file and the runner's progress
// heartbeat body is paired EXACT with the server's stageProgressReport,
// resolving the legacy fields and all five phase fields on both sides — so
// dropping the row, the covered file or a field fails here rather than leaving
// the contract unguarded.
func TestSeedManifest_RegistersStageProgressReportPair(t *testing.T) {
	m := SeedManifest()
	covered := map[string]bool{}
	for _, f := range m.CoveredFiles {
		covered[f] = true
	}
	for _, f := range []string{uploadFile, stageProgressGo} {
		if !covered[f] {
			t.Errorf("CoveredFiles missing %s", f)
		}
	}
	var pair *Pair
	for i := range m.Pairs {
		if m.Pairs[i].Name == "stage_progress_report" {
			pair = &m.Pairs[i]
		}
	}
	if pair == nil {
		t.Fatal("seed manifest has no stage_progress_report pair")
	}
	if pair.Mode != ModeExact {
		t.Errorf("stage_progress_report mode = %v, want ModeExact", pair.Mode)
	}
	if pair.Emitter != (Endpoint{File: uploadFile, Type: "reportStageProgressBody"}) ||
		pair.Consumer != (Endpoint{File: stageProgressGo, Type: "stageProgressReport"}) {
		t.Errorf("stage_progress_report endpoints = %+v -> %+v", pair.Emitter, pair.Consumer)
	}
	root, err := RepoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, ep := range []Endpoint{pair.Emitter, pair.Consumer} {
		fields, err := ExtractStruct(filepath.Join(root, filepath.FromSlash(ep.File)), ep.Type)
		if err != nil {
			t.Fatalf("extract %s.%s: %v", ep.File, ep.Type, err)
		}
		names := map[string]bool{}
		for _, f := range fields {
			names[f.JSONName] = true
		}
		for _, want := range []string{
			"last_event", "turns_this_attempt", "tokens_this_attempt",
			"phase", "phase_elapsed_seconds", "gate_budget_seconds",
			"gate_remaining_seconds", "gate_verifying",
		} {
			if !names[want] {
				t.Errorf("%s.%s carries no %s wire field: %+v", ep.File, ep.Type, want, fields)
			}
		}
	}
}

// TestSeedManifest_Inbox pins both endpoints, including markers. The ordinary
// completeness sweep alone cannot notice a missing marker or an unswept file.
func TestSeedManifest_Inbox(t *testing.T) {
	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	m := SeedManifest()
	for _, want := range []struct {
		name, file, emitter, consumer string
		mode                          Mode
	}{
		{"captain_request_list", captainRequestGo, "captainRequestListResponse", "ListCaptainRequestsResult", ModeExact},
		{"captain_request_response", captainRequestGo, "captainRequestAgentResponse", "CaptainRequestResponse", ModeExact},
		{"escalation_reference", captainRequestGo, "escalationReference", "EscalationReference", ModeExact},
		{"escalation_anchor", captainRequestGo, "escalationAnchor", "EscalationAnchor", ModeExact},
		{"captain_request_view", captainViewGo, "AgentView", "CaptainRequestView", ModeExact},
		{"captain_request_rendered", captainRenderGo, "Rendered", "CaptainRequestRendered", ModeSubset},
		{"captain_request_flags", captainChainGo, "Flags", "CaptainRequestFlags", ModeExact},
	} {
		t.Run(want.name, func(t *testing.T) {
			i := slices.IndexFunc(m.Pairs, func(p Pair) bool { return p.Name == want.name })
			if i < 0 {
				t.Fatalf("missing inbox pair %s", want.name)
			}
			p := m.Pairs[i]
			if p.Emitter != (Endpoint{want.file, want.emitter}) || p.Consumer != (Endpoint{inboxGo, want.consumer}) ||
				p.Anchor != "#5939" || p.Mode != want.mode || p.EmitterOnlyUnchecked {
				t.Fatalf("wrong inbox pair: %+v", p)
			}
			a := p.AllowedEmitterOnly
			if want.mode == ModeSubset {
				if len(a) != 1 || a[0].JSONName != "markdown" || strings.TrimSpace(a[0].Reason) == "" {
					t.Errorf("want only a reasoned markdown allowance, got %+v", a)
				}
			} else if len(a) != 0 {
				t.Errorf("unexpected allowances: %+v", a)
			}
			for _, ep := range []Endpoint{p.Emitter, p.Consumer} {
				if !slices.Contains(m.CoveredFiles, ep.File) {
					t.Errorf("CoveredFiles missing %s", ep.File)
				}
				types, err := markerBearingStructs(filepath.Join(root, ep.File), ep.File)
				if err != nil || !slices.Contains(types, ep.Type) {
					t.Errorf("missing marker for %s.%s: %v", ep.File, ep.Type, err)
				}
			}
		})
	}
}

func TestSeedManifest_StageReadEntitlement(t *testing.T) {
	for _, p := range SeedManifest().Pairs {
		if p.Name != "stage_read_api" {
			continue
		}
		if p.Emitter != (Endpoint{"backend/internal/server/reads.go", "stageResponse"}) ||
			p.Consumer != (Endpoint{"backend/internal/mcpserver/client.go", "Stage"}) ||
			p.Mode != ModeSubset || p.EmitterOnlyUnchecked {
			t.Fatalf("wrong stage_read_api pair: %+v", p)
		}
		var names []string
		for _, a := range p.AllowedEmitterOnly {
			names = append(names, a.JSONName)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"gate", "resolved_model"}) {
			t.Fatalf("stage_read_api emitter-only = %v, want gate and resolved_model only (update wirecontract/README.md if changed)", names)
		}
		return
	}
	t.Fatal("missing stage_read_api pair")
}
