package decisionrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Exercise the shipped, extensionless CLI. The fixtures use its positional
// ADR_DIR. Only TestShippedTopicMap uses the no-argument Records table gate.
func runCheckADR(t *testing.T, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(60*time.Second))
	defer cancel()
	argv := []string{"-I", filepath.Join(shippedRepoRoot, "scripts/check-adr")}
	cmd := exec.CommandContext(ctx, "python3", append(argv, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil && stderr.Len() == 0 {
		return string(out), 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 &&
		strings.HasPrefix(stderr.String(), "check-adr: ") && strings.Count(stderr.String(), "\n") == 1 {
		return string(out), 1
	}
	// A missing interpreter, timeout, traceback or I/O failure cannot count
	// as a validation error.
	t.Fatalf("check-adr %v: %v (context: %v), stderr %.500q, stdout %.500q", args, err, ctx.Err(), stderr.String(), out)
	return "", -1
}

func writeADRFile(t *testing.T, dir, name string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// Like scripts/test-adr, give the checker a hand-written index independent
// of --write-index. Both records predate the coverage rule.
func checkADRFixture(t *testing.T, dir string) *Index {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeADRFile(t, dir, "001-alpha.md", []byte(`---
id: ADR-001
title: "Alpha"
status: superseded
issue: https://example.invalid/issues/1
supersedes: []
superseded_by: ["ADR-002"]
applies_to: []
---
## Decision

Recorded Alpha.
`))
	writeADRFile(t, dir, "002-beta.md", []byte(`---
id: ADR-002
title: "Beta"
status: accepted
issue: https://example.invalid/issues/2
supersedes: ["ADR-001"]
superseded_by: []
applies_to: ["infra/**"]
---
## Decision

Accepted Beta for infra/.
`))
	raw := []byte(`{"schema_version":"adr-index-v1","records":[
		{"id":"ADR-001","title":"Alpha","path":"docs/adr/001-alpha.md","status":"superseded",
		 "supersedes":[],"superseded_by":["ADR-002"],"applies_to":[]},
		{"id":"ADR-002","title":"Beta","path":"docs/adr/002-beta.md","status":"accepted",
		 "supersedes":["ADR-001"],"superseded_by":[],"applies_to":["infra/**"]}
	]}`)
	writeADRFile(t, dir, "index.json", raw)
	idx, err := ParseIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func validMapLine(dir string, tm *TopicMap) string {
	return fmt.Sprintf("check-adr: %s: topic map valid (%d topic(s), %d standing record(s))\n",
		filepath.Join(dir, TopicsFileName), len(tm.Topics), len(tm.Standing))
}

func requireValidMap(t *testing.T, dir string, tm *TopicMap) {
	t.Helper()
	out, code := runCheckADR(t, dir)
	want := validMapLine(dir, tm) + "check-adr: "
	if code != 0 || !strings.HasPrefix(out, want) || strings.Count(out, "\n") != 2 {
		t.Fatalf("exit %d, output %.500q, want success starting %q", code, out, want)
	}
}

type topicDiagnostic struct{ class, pointer, detail string }

// Parse every stdout line, including for the exhaustive set. Ignoring lines
// that don't match would hide extra diagnostics and unescaped line breaks.
func topicFailures(t *testing.T, dir string) []topicDiagnostic {
	t.Helper()
	out, code := runCheckADR(t, dir)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d: %.500q", code, out)
	}
	prefix := "check-adr: " + filepath.Join(dir, TopicsFileName) + ": ["
	var failures []topicDiagnostic
	for line := range strings.Lines(out) {
		body, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), prefix)
		class, rest, hasClass := strings.Cut(body, "] at ")
		quoted, detail, hasDetail := strings.Cut(rest, ": ")
		var pointer string
		if !ok || !hasClass || !hasDetail || !strings.HasPrefix(quoted, `"`) ||
			json.Unmarshal([]byte(quoted), &pointer) != nil || len(detail) == 0 || len(detail) > 1024 {
			t.Fatalf("expected bounded diagnostic with JSON pointer, got %.250q", line)
		}
		failures = append(failures, topicDiagnostic{class, pointer, detail})
	}
	return failures
}

func TestCheckADRTopicsParity_Rungs(t *testing.T) {
	dir := t.TempDir()
	idx := checkADRFixture(t, dir)
	const (
		topic = `{"name":"a","paths":["src/**"],"records":["ADR-001"]}`
		doc   = `{"schema_version":"adr-topics-v1","topics":[` + topic + `],"standing":[]}`
		name  = "/topics/0/name"
		glob  = "/topics/0/paths/0"
		id    = "/topics/0/records/0"
	)
	replace := func(old, value string) string { return strings.Replace(doc, old, value, 1) }
	check := func(test, raw, class, ptr, detail string) {
		t.Run(test, func(t *testing.T) {
			data := []byte(raw)
			writeADRFile(t, dir, TopicsFileName, data)
			tm, err := ParseTopics(data)
			if err == nil {
				err = ValidateTopics(tm, idx)
			}
			if class == "" {
				if err != nil {
					t.Fatal(err)
				}
				requireValidMap(t, dir, tm)
				return
			}
			requireTopicsError(t, err, class, ptr, detail)
			got := topicFailures(t, dir)
			if len(got) != 1 || got[0].class != class || got[0].pointer != ptr ||
				!strings.Contains(got[0].detail, detail) {
				t.Fatalf("check-adr = %.500v, Go = %v, want one %s at %q containing %q", got, err, class, ptr, detail)
			}
		})
	}
	check("valid", doc, "", "", "")
	check("escaped key and surrogate pair", replace(topic, `{"records":[],"paths":["\ud83d\ude80/*"],"na\u006de":"z-1"}`), "", "", "")
	check("empty topics", replace(topic, ""), "", "", "")
	check("standing", replace("[]", `["ADR-002"]`), "", "", "")
	// The workspace's doublestar accepts a literal initial ] (also after
	// negation) only if a later ] closes the class. Contrast [] and [!] below.
	check("literal closing bracket", replace(`"src/**"`, `"a[]]","[!]]","[^]]"`), "", "", "")

	// An unfinished fraction or exponent fails inside Token. A second dot
	// or exponent below comes after the token's type error at the field.
	for _, number := range []string{"1.", "1e", "1E+", "1.5e"} {
		check("unfinished name "+number, replace(`"a"`, number), "C-topics-shape", "", "")
		check("unfinished standing "+number, replace("[]", number), "C-topics-shape", "", "")
	}

	// The CLI must identify the rejected value as well as its location.
	for _, tc := range []struct{ test, raw, ptr, goDetail, want string }{
		{"number", replace(`"a"`, "12"), name, "string", "expected a string, got 12"},
		{"long integer", replace(`"a"`, strings.Repeat("9", 5000)), name, "string", "expected a string, got " + strings.Repeat("9", 80) + "..."},
		{"float", replace(`"a"`, "1e9999"), name, "string", "expected a string, got 1e9999"},
		{"second dot", replace(`"a"`, "1.2.3"), name, "string", "expected a string, got 1.2"},
		{"second exponent", replace(`"a"`, "1e2e"), name, "string", "expected a string, got 1e2"},
		{"dot after exponent", replace(`"a"`, "1e3."), name, "string", "expected a string, got 1e3"},
		{"float standing", replace("[]", "1e9999"), "/standing", "expected", "expected an array, got 1e9999"},
		{"second dot standing", replace("[]", "1.2.3"), "/standing", "expected", "expected an array, got 1.2"},
		{"second exponent standing", replace("[]", "1e2e"), "/standing", "expected", "expected an array, got 1e2"},
		{"dot after exponent standing", replace("[]", "1e3."), "/standing", "expected", "expected an array, got 1e3"},
		{"null standing", replace("[]", "null"), "/standing", "expected", "expected an array, got null"},
		{"string for array", replace("[]", `"a\n\"b"`), "/standing", "expected", `expected an array, got "a\n\"b"`},
	} {
		t.Run(tc.test, func(t *testing.T) {
			data := []byte(tc.raw)
			writeADRFile(t, dir, TopicsFileName, data)
			_, err := ParseTopics(data)
			requireTopicsError(t, err, "C-topics-shape", tc.ptr, tc.goDetail)
			want := []topicDiagnostic{{"C-topics-shape", tc.ptr, tc.want}}
			if got := topicFailures(t, dir); !slices.Equal(got, want) {
				t.Fatalf("check-adr = %.500v, want %v (scripts/README.md, docs/spec/adr-topics-v1.md)", got, want)
			}
		})
	}

	for _, tc := range []struct{ test, raw, ptr, detail string }{
		{"invalid UTF-8", replace("src", "\xff"), "", ""},
		{"BOM", "\ufeff" + doc, "", ""},
		{"syntax", replace(`"a"`, "?"), "", ""},
		{"bad array syntax", replace("[]", "!"), "", ""},
		{"bad array end", replace(`"ADR-001"]`, `"ADR-001"}`), "", ""},
		{"bad object end", replace(`"ADR-001"]}`, `"ADR-001"]]`), "", ""},
		{"bad key syntax", replace(`"paths"`, "paths"), "", ""},
		{"non-string key", replace(`"paths"`, "true"), "", ""},
		{"missing colon", replace(`"name":`, `"name"`), "", ""},
		{"missing comma", replace(`,"paths"`, `"paths"`), "", ""},
		{"missing final brace", strings.TrimSuffix(doc, "}"), "", ""},
		{"empty document", "", "", ""},
		{"trailing data", doc + " {}", "", ""},
		{"trailing garbage", doc + "!", "", ""},
		{"name before trailing data", replace(`"a"`, `"Bad"`) + " x", name, "invalid topic name"},
		{"name before syntax error", strings.TrimSuffix(replace(`"a"`, `"Bad"`), "}"), name, "invalid topic name"},
		{"name before NaN", replace(`"a","paths":["src/**"]`, `"Bad","paths":[NaN]`), name, "invalid topic name"},
		{"container before syntax error", replace(`"a"`, "[?]"), name, "string"},
		{"deep nesting", replace(`"a"`, strings.Repeat("[", 100000)+strings.Repeat("]", 100000)), name, "string"},
		{"non-object", "[]", "", ""},
		{"NaN", replace(`"a"`, "NaN"), "", ""},
		{"Infinity", replace(`"a"`, "Infinity"), "", ""},
		{"negative Infinity", replace(`"a"`, "-Infinity"), "", ""},
		{"bool", replace("[]", "false"), "/standing", ""},
		{"unexpected container", replace(`"a"`, "{}"), name, ""},
		{"null root", "null", "", ""},
		{"null version", replace(`"adr-topics-v1"`, "null"), "/schema_version", ""},
		{"null topics", replace("["+topic+"]", "null"), "/topics", ""},
		{"null topic", replace(topic, "null"), "/topics/0", ""},
		{"null name", replace(`"a"`, "null"), name, ""},
		{"null paths", replace(`["src/**"]`, "null"), "/topics/0/paths", ""},
		{"null glob", replace(`"src/**"`, "null"), glob, ""},
		{"null records", replace(`["ADR-001"]`, "null"), "/topics/0/records", ""},
		{"null id", replace(`"ADR-001"`, "null"), id, ""},
		{"null standing id", replace("[]", "[null]"), "/standing/0", ""},
		{"unknown root", replace("[]", `[],"extra":[]`), "", "unknown key"},
		{"unknown topic key", replace(`"a"`, `"a","extra":[]`), "/topics/0", "unknown key"},
		{"slash in key", replace("paths", "paths/~"), "/topics/0", "unknown key"},
		{"Standing alone", replace("standing", "Standing"), "", "unknown key"},
		{"Standing alongside", replace("[]", `[],"Standing":[]`), "", "unknown key"},
		{"Unicode fold", replace("standing", "ſtanding"), "", "unknown key"},
		{"topic alias", replace("paths", "pathſ"), "/topics/0", "unknown key"},
		{"topic case", replace("name", "Name"), "/topics/0", "unknown key"},
		{"duplicate root", replace("[]", `[],"standing":[]`), "", "duplicate key"},
		{"escaped duplicate root", replace("[]", `[],"stand\u0069ng":[]`), "", "duplicate key"},
		{"duplicate topic key", replace(`"a"`, `"a","name":"b"`), "/topics/0", "duplicate key"},
		{"escaped duplicate topic key", replace(`"a"`, `"a","na\u006de":"b"`), "/topics/0", "duplicate key"},
		{"surrogate key", replace("standing", `\udfff`), "", "Unicode"},
		{"replacement key", replace("name", "�"), "/topics/0", "Unicode"},
		{"escaped detail", replace("standing", `bad\n\"key`+strings.Repeat("x", 5000)), "", `bad\n\"key`},
		{"missing version", replace(`"schema_version":"adr-topics-v1",`, ""), "", "missing key"},
		{"missing topics", replace(`"topics":[`+topic+`],`, ""), "", "missing key"},
		{"missing standing", replace(`,"standing":[]`, ""), "", "missing key"},
		{"missing name", replace(`"name":"a",`, ""), "/topics/0", "missing key"},
		{"missing paths", replace(`"paths":["src/**"],`, ""), "/topics/0", "missing key"},
		{"missing records", replace(`,"records":["ADR-001"]`, ""), "/topics/0", "missing key"},
		{"required order", "{}", "", "schema_version"},
		{"version", replace("v1", "v2"), "/schema_version", ""},
		{"uppercase", replace(`"a"`, `"Bad"`), name, ""},
		{"leading hyphen", replace(`"a"`, `"-a"`), name, ""},
		{"underscore", replace(`"a"`, `"a_b"`), name, ""},
		{"newline name", replace(`"a"`, `"a\n"`), name, ""},
		{"empty name", replace(`"a"`, `""`), name, ""},
		{"non-ASCII name", replace(`"a"`, `"é"`), name, ""},
		{"duplicate name", replace(topic, topic+","+topic), "/topics/1/name", "duplicate topic name"},
		{"empty paths", replace(`"src/**"`, ""), "/topics/0/paths", ""},
		{"lone surrogate", replace("src", `\ud800`), glob, "Unicode"},
		{"replacement character", replace("src", "�"), glob, "Unicode"},
		{"short id", replace("ADR-001", "ADR-12"), id, ""},
		{"lowercase id", replace("ADR-001", "adr-121"), id, ""},
		{"non-ASCII digits", replace("ADR-001", "ADR-١٢١"), id, ""},
		{"newline id", replace("ADR-001", `ADR-121\n`), id, ""},
		{"invalid standing id", replace("[]", `["bad"]`), "/standing/0", "invalid record id"},
		{"duplicate records", replace(`"ADR-001"`, `"ADR-001","ADR-00\u0031"`), "/topics/0/records/1", "duplicate"},
		{"duplicate standing", replace("[]", `["ADR-001","ADR-001"]`), "/standing/1", "duplicate"},
		{"first member", `{"standing":["bad"],"topics":null,"extra":[]}`, "/standing/0", ""},
		{"first topic field", replace(topic, `{"paths":[],"name":"Bad","extra":[]}`), "/topics/0/paths", ""},
		{"shape before semantics", replace(topic, `{"paths":["["],"records":["ADR-999"],"name":"Bad","extra":[]}`), name, ""},
	} {
		check(tc.test, tc.raw, "C-topics-shape", tc.ptr, tc.detail)
	}
	for _, pattern := range []string{"", "[", "{a", "a\\", "[]", "[!]", "}"} {
		check("glob "+pattern, replace(`"src/**"`, fmt.Sprintf(`"ok",%q`, pattern)), "C-topics-glob", "/topics/0/paths/1", "")
	}
	check("unknown topic id", replace("ADR-001", "ADR-999"), "C-topics-ref", id, "ADR-999")
	check("unknown standing id", replace("[]", `["ADR-999"]`), "C-topics-ref", "/standing/0", "ADR-999")
}

func writeTopicMap(t *testing.T, dir string, tm *TopicMap) []byte {
	t.Helper()
	raw, err := json.Marshal(tm)
	if err != nil {
		t.Fatal(err)
	}
	writeADRFile(t, dir, TopicsFileName, raw)
	return raw
}

func TestCheckADRTopicsParity_Globs(t *testing.T) {
	dir := t.TempDir()
	checkADRFixture(t, dir)
	tm := &TopicMap{SchemaVersion: TopicsSchemaVersion, Standing: []string{}}
	// One document, one topic per pattern. Count characters, not bytes.
	want := make(map[string]string)
	var visit func(string, int)
	visit = func(pattern string, remaining int) {
		i := len(tm.Topics)
		paths := []string{pattern}
		tm.Topics = append(tm.Topics, Topic{Name: fmt.Sprintf("t%d", i), Paths: paths, Records: []string{}})
		if err := (spec.Predicate{Paths: paths}).Validate(""); err != nil {
			want[fmt.Sprintf("/topics/%d/paths/0", i)] = pattern
		}
		if remaining > 0 {
			for _, char := range `a/*?[]{},\!^é` {
				visit(pattern+string(char), remaining-1)
			}
		}
	}
	visit("", 4)
	if len(tm.Topics) != 30941 {
		t.Fatalf("generated %d patterns, want 30941", len(tm.Topics))
	}
	writeTopicMap(t, dir, tm)
	for _, d := range topicFailures(t, dir) {
		if _, ok := want[d.pointer]; !ok || d.class != "C-topics-glob" {
			t.Fatalf("unexpected or duplicate check-adr failure: %+v", d)
		}
		delete(want, d.pointer)
	}
	for ptr, pattern := range want {
		t.Fatalf("check-adr missed %d Predicate rejections, including %q at %s", len(want), pattern, ptr)
	}
}

func topicRuleFrom(t *testing.T) string {
	t.Helper()
	match := regexp.MustCompile(`(?m)^TOPICS_RULE_FROM = ([0-9]+)$`).FindSubmatch(readShipped(t, "scripts/check-adr"))
	if match == nil {
		t.Fatal("missing TOPICS_RULE_FROM declaration in scripts/check-adr")
	}
	return "ADR-" + string(match[1])
}

func TestCheckADR_TopicRuleFromDeclared(t *testing.T) {
	if got := topicRuleFrom(t); got != "ADR-121" {
		t.Errorf("scripts/check-adr starts coverage at %s, ADR-120 D2 requires ADR-121; reconcile scripts/README.md, docs/adr/README.md and docs/spec/adr-topics-v1.md", got)
	}
}

func validatedTopics(t *testing.T, raw []byte, idx *Index) *TopicMap {
	t.Helper()
	tm, err := ParseTopics(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateTopics(tm, idx); err != nil {
		t.Fatal(err)
	}
	return tm
}

func uncoveredIDs(t *testing.T, tm *TopicMap, idx *Index) []string {
	t.Helper()
	ids, err := Uncovered(tm, idx, topicRuleFrom(t))
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestCheckADRTopicsParity_CoverageOnRealRecords(t *testing.T) {
	dir := t.TempDir()
	idx, raw := shippedIndex(t)
	writeADRFile(t, dir, "index.json", raw)
	for _, r := range idx.Records {
		writeADRFile(t, dir, filepath.Base(r.Path), readShipped(t, r.Path))
	}
	ids := uncoveredIDs(t, &TopicMap{}, idx)
	if len(ids) == 0 {
		t.Fatal("need a real record subject to ADR-120 D2 without applies_to")
	}
	tm := &TopicMap{
		SchemaVersion: TopicsSchemaVersion,
		Topics:        []Topic{{Name: "all", Paths: []string{"**"}, Records: ids}},
		Standing:      []string{ids[0]},
	}
	parsed := validatedTopics(t, writeTopicMap(t, dir, tm), idx)
	if got := uncoveredIDs(t, parsed, idx); len(got) != 0 {
		t.Fatalf("fully listed map leaves %v uncovered", got)
	}
	requireValidMap(t, dir, parsed)

	// Standing alone must not cover the removed id.
	tm.Topics[0].Records = ids[1:]
	parsed = validatedTopics(t, writeTopicMap(t, dir, tm), idx)
	if got := uncoveredIDs(t, parsed, idx); !slices.Equal(got, ids[:1]) {
		t.Fatalf("Uncovered = %v, want %v", got, ids[:1])
	}
	got := topicFailures(t, dir)
	if len(got) != 1 || got[0].class != "C-topics-coverage" || got[0].pointer != "" ||
		!strings.Contains(got[0].detail, fmt.Sprintf("%q", ids[0])) {
		t.Fatalf("check-adr = %.500v, want one coverage error at root naming %s", got, ids[0])
	}
}

func TestCheckADRTopicsParity_NonStandardDir(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "governance")
	dir := filepath.Join(parent, "decisions")
	idx := checkADRFixture(t, dir)
	writeADRFile(t, parent, TopicsFileName, []byte("invalid"))
	raw := []byte(`{"schema_version":"adr-topics-v1","topics":[],"standing":["ADR-001"]}`)
	writeADRFile(t, dir, TopicsFileName, raw)
	requireValidMap(t, dir, validatedTopics(t, raw, idx))
	if err := os.Remove(filepath.Join(dir, TopicsFileName)); err != nil {
		t.Fatal(err)
	}
	out, code := runCheckADR(t, dir)
	if code != 0 || strings.Contains(out, "topic map") || !strings.Contains(out, filepath.Join(dir, "index.json")) {
		t.Fatalf("expected only the nested index when the local map is absent, exit %d: %s", code, out)
	}
}

func TestShippedTopicMap(t *testing.T) {
	idx, _ := shippedIndex(t)
	dir, err := filepath.Abs(filepath.Join(shippedRepoRoot, "docs/adr"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("check-adr: %d record(s) consistent with %s; the Records table in %s agrees (%d row(s))\n",
		len(idx.Records), filepath.Join(dir, "index.json"), filepath.Join(dir, "README.md"), len(idx.Records))
	raw, err := os.ReadFile(filepath.Join(dir, TopicsFileName))
	if err == nil {
		tm := validatedTopics(t, raw, idx)
		if got := uncoveredIDs(t, tm, idx); len(got) != 0 {
			t.Fatalf("shipped topic map leaves %v uncovered", got)
		}
		want = validMapLine(dir, tm) + want
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if out, code := runCheckADR(t); code != 0 || out != want {
		t.Fatalf("shipped check-adr exit %d, got %q, want %q (scripts/README.md, docs/adr/README.md)", code, out, want)
	}
}
