package decisionrecord

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestTopicsPath(t *testing.T) {
	for index, want := range map[string]string{
		"docs/adr/index.json":             "docs/adr/topics.json",
		"governance/decisions/index.json": "governance/decisions/topics.json",
		"index.json":                      "topics.json",
	} {
		if got := TopicsPath(index); got != want {
			t.Errorf("TopicsPath(%q) = %q, want %q", index, got, want)
		}
	}
}

func TestParseTopics_Valid(t *testing.T) {
	// Reordered fields, escaped keys and values, shared ids across lists,
	// overlapping paths, and a surrogate pair must all survive decoding.
	raw := `{
		"stand\u0069ng":["ADR-1234","ADR-001"],
		"topics":[
			{"records":["ADR-002","ADR-001"],"paths":["z/**","\ud83d\ude80/*","z/**"],"name":"z-1"},
			{"name":"\u0030a","paths":["a/*"],"records":["ADR-00\u0031"]},
			{"name":"b","paths":["b"],"records":[]}
		],
		"schema_version":"adr-topics-v1"
	}`
	got, err := ParseTopics([]byte(raw))
	want := &TopicMap{
		SchemaVersion: TopicsSchemaVersion,
		Topics: []Topic{
			{"z-1", []string{"z/**", "🚀/*", "z/**"}, []string{"ADR-002", "ADR-001"}},
			{"0a", []string{"a/*"}, []string{"ADR-001"}},
			{"b", []string{"b"}, []string{}},
		},
		Standing: []string{"ADR-1234", "ADR-001"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseTopics = %#v, %v, want %#v", got, err, want)
	}
	empty, err := ParseTopics([]byte(`{"schema_version":"adr-topics-v1","topics":[],"standing":[]}`))
	if err != nil || empty.Topics == nil || empty.Standing == nil {
		t.Fatalf("empty lists = %#v, %v", empty, err)
	}
}

func requireTopicsError(t *testing.T, err error, class, ptr, detail string) {
	t.Helper()
	var e *TopicsError
	if !errors.Is(err, ErrInvalidTopics) || !errors.As(err, &e) || e != err ||
		e.Class != class || e.Pointer != ptr || !strings.Contains(e.Detail, detail) {
		t.Fatalf("got %v, want one %s at %q containing %q", err, class, ptr, detail)
	}
}

func TestParseTopics_FailsClosed(t *testing.T) {
	const (
		topic = `{"name":"a","paths":["src/**"],"records":["ADR-001"]}`
		doc   = `{"schema_version":"adr-topics-v1","topics":[` + topic + `],"standing":[]}`
		name  = "/topics/0/name"
		glob  = "/topics/0/paths/0"
		id    = "/topics/0/records/0"
	)
	replace := func(old, value string) string { return strings.Replace(doc, old, value, 1) }
	for _, tc := range []struct{ test, raw, ptr, detail string }{
		{"invalid UTF-8", replace("src", "\xff"), "", "UTF-8"},
		{"BOM", "\ufeff" + doc, "", ""},
		{"syntax", replace(`"a"`, `?`), "", ""},
		{"bad array syntax", replace("[]", "!"), "", ""},
		{"bad object end", replace(`"ADR-001"]}`, `"ADR-001"]]`), "", ""},
		{"bad array end", replace(`"ADR-001"]`, `"ADR-001"}`), "", ""},
		{"bad key syntax", replace(`"paths"`, `paths`), "", ""},
		{"trailing data", doc + ` {}`, "", "trailing"},
		{"trailing garbage", doc + "!", "", "trailing"},
		{"missing final brace", strings.TrimSuffix(doc, "}"), "", ""},
		{"empty document", "", "", "EOF"},
		{"non-object root", "[]", "", "expected"},
		{"NaN", replace(`"a"`, "NaN"), "", ""},
		{"Infinity", replace(`"a"`, "Infinity"), "", ""},
		{"negative Infinity", replace(`"a"`, "-Infinity"), "", ""},
		{"number", replace(`"a"`, "12"), name, "string"},
		{"large integer", replace(`"a"`, strings.Repeat("9", 4301)), name, "string"},
		{"large exponent", replace(`"a"`, "1e9999"), name, "string"},
		{"boolean", replace("[]", "false"), "/standing", "expected"},
		{"unexpected container", replace(`"a"`, "{}"), name, "string"},
		{"deep nesting", replace(`"a"`, strings.Repeat("[", 100000)+strings.Repeat("]", 100000)), name, "string"},
		{"null root", "null", "", "expected"},
		{"null version", replace(`"adr-topics-v1"`, "null"), "/schema_version", "string"},
		{"null topics", replace("["+topic+"]", "null"), "/topics", "expected"},
		{"null topic", replace(topic, "null"), "/topics/0", "expected"},
		{"null name", replace(`"a"`, "null"), name, "string"},
		{"null paths", replace(`["src/**"]`, "null"), "/topics/0/paths", "expected"},
		{"null glob", replace(`"src/**"`, "null"), glob, "string"},
		{"null records", replace(`["ADR-001"]`, "null"), "/topics/0/records", "expected"},
		{"null id", replace(`"ADR-001"`, "null"), id, "string"},
		{"null standing", replace("[]", "null"), "/standing", "expected"},
		{"null standing id", replace("[]", "[null]"), "/standing/0", "string"},
		{"unknown root key", replace("[]", `[],"extra":[]`), "", "unknown key"},
		{"unknown topic key", replace(`"a"`, `"a","extra":[]`), "/topics/0", "unknown key"},
		{"slash in key", replace("paths", "paths/~"), "/topics/0", "unknown key"},
		{"Standing alone", replace("standing", "Standing"), "", "unknown key"},
		{"Standing alongside", replace("[]", `[],"Standing":[]`), "", "unknown key"},
		{"Unicode fold", replace("standing", "ſtanding"), "", "unknown key"},
		{"topic case", replace("name", "Name"), "/topics/0", "unknown key"},
		{"duplicate root", replace("[]", `[],"standing":[]`), "", "duplicate key"},
		{"escaped duplicate root", replace("[]", `[],"stand\u0069ng":[]`), "", "duplicate key"},
		{"duplicate topic key", replace(`"a"`, `"a","name":"b"`), "/topics/0", "duplicate key"},
		{"escaped duplicate topic key", replace(`"a"`, `"a","na\u006de":"b"`), "/topics/0", "duplicate key"},
		{"surrogate key", replace("standing", `\udfff`), "", "Unicode"},
		{"replacement key", replace("name", "�"), "/topics/0", "Unicode"},
		{"missing version", replace(`"schema_version":"adr-topics-v1",`, ""), "", "missing key schema_version"},
		{"missing topics", replace(`"topics":[`+topic+`],`, ""), "", "missing key topics"},
		{"missing standing", replace(`,"standing":[]`, ""), "", "missing key standing"},
		{"missing name", replace(`"name":"a",`, ""), "/topics/0", "missing key name"},
		{"missing paths", replace(`"paths":["src/**"],`, ""), "/topics/0", "missing key paths"},
		{"missing records", replace(`,"records":["ADR-001"]`, ""), "/topics/0", "missing key records"},
		{"required order", "{}", "", "missing key schema_version"},
		{"wrong version", replace("v1", "v2"), "/schema_version", "expected adr-topics-v1"},
		{"uppercase", replace(`"a"`, `"Bad"`), name, "invalid topic name"},
		{"leading hyphen", replace(`"a"`, `"-a"`), name, "invalid topic name"},
		{"underscore", replace(`"a"`, `"a_b"`), name, "invalid topic name"},
		{"newline name", replace(`"a"`, `"a\n"`), name, "invalid topic name"},
		{"empty name", replace(`"a"`, `""`), name, "invalid topic name"},
		{"non-ASCII name", replace(`"a"`, `"é"`), name, "invalid topic name"},
		{"duplicate name", replace(topic, topic+","+topic), "/topics/1/name", "duplicate topic name"},
		{"empty paths", replace(`"src/**"`, ""), "/topics/0/paths", "at least one"},
		{"lone surrogate", replace("src", `\ud800`), glob, "Unicode"},
		{"replacement character", replace("src", "�"), glob, "Unicode"},
		{"short id", replace("ADR-001", "ADR-12"), id, "invalid record id"},
		{"lowercase id", replace("ADR-001", "adr-121"), id, "invalid record id"},
		{"non-ASCII digits", replace("ADR-001", "ADR-١٢١"), id, "invalid record id"},
		{"newline id", replace("ADR-001", `ADR-121\n`), id, "invalid record id"},
		{"invalid standing id", replace("[]", `["bad"]`), "/standing/0", "invalid record id"},
		{"duplicate records", replace(`"ADR-001"`, `"ADR-001","ADR-00\u0031"`), "/topics/0/records/1", "duplicate record id"},
		{"duplicate standing", replace("[]", `["ADR-001","ADR-001"]`), "/standing/1", "duplicate record id"},
		{"shape before glob", replace(topic, `{"name":"a","paths":["["],"records":[false]}`), id, "string"},
		{"first member wins", `{"standing":["bad"],"topics":null,"extra":[]}`, "/standing/0", "invalid record id"},
		{"first topic field wins", replace(topic, `{"paths":[],"name":"Bad","extra":[]}`), "/topics/0/paths", "at least one"},
	} {
		t.Run(tc.test, func(t *testing.T) {
			got, err := ParseTopics([]byte(tc.raw))
			requireTopicsError(t, err, "C-topics-shape", tc.ptr, tc.detail)
			if got != nil {
				t.Fatal("returned a partial map")
			}
		})
	}
	for _, pattern := range []string{"", "[", "{a", "a\\", "[]", "[!]", "}"} {
		t.Run("glob "+pattern, func(t *testing.T) {
			raw := replace(`"src/**"`, fmt.Sprintf(`"ok",%q`, pattern))
			got, err := ParseTopics([]byte(raw))
			requireTopicsError(t, err, "C-topics-glob", "/topics/0/paths/1", "glob")
			if got != nil {
				t.Fatal("returned a partial map")
			}
		})
	}
}

func TestTopicsError(t *testing.T) {
	e := &TopicsError{"C-topics-shape", "/topics/0", "bad\n\"key\"\u0085" + strings.Repeat("x", 10000)}
	want := fmt.Sprintf(`[C-topics-shape] at "/topics/0": %q`, string([]rune(e.Detail)[:160]))
	if got := e.Error(); got != want {
		t.Fatalf("unbounded or unescaped error: %.200q", got)
	}

	// The value itself is bounded even for callers inspecting Detail.
	long := strings.Repeat("9", 5000)
	_, keyErr := ParseTopics([]byte(`{"` + long + `":0}`))
	_, globErr := ParseTopics([]byte(`{"topics":[{"name":"t","paths":["[` + long + `"],"records":[]}],"schema_version":"adr-topics-v1","standing":[]}`))
	refErr := ValidateTopics(&TopicMap{Standing: []string{"ADR-" + long}}, &Index{})
	for _, err := range []error{keyErr, globErr, refErr} {
		var te *TopicsError
		if !errors.As(err, &te) || !strings.Contains(te.Detail, long[:60]) || strings.Contains(te.Detail, long[:65]) {
			t.Errorf("expected at most 64 quoted input characters, got %.200v", err)
		}
	}
	if _, err := Uncovered(&TopicMap{}, &Index{}, long); err == nil || !strings.Contains(err.Error(), long[:64]) || strings.Contains(err.Error(), long[:65]) {
		t.Errorf("expected bounded cutoff diagnostic, got %.200v", err)
	}
}

func TestValidateTopics_UnknownID(t *testing.T) {
	idx := &Index{Records: []Record{{ID: "ADR-001"}}}
	ids := []string{"ADR-001", "ADR-999"}
	t.Run("records", func(t *testing.T) {
		tm := &TopicMap{Topics: []Topic{{}, {Records: ids}}}
		requireTopicsError(t, ValidateTopics(tm, idx), "C-topics-ref", "/topics/1/records/1", "ADR-999")
	})
	t.Run("standing", func(t *testing.T) {
		tm := &TopicMap{Standing: ids}
		requireTopicsError(t, ValidateTopics(tm, idx), "C-topics-ref", "/standing/1", "ADR-999")
	})
}

func TestUncovered(t *testing.T) {
	idx := &Index{Records: []Record{
		{ID: "ADR-120"},
		{ID: "ADR-1234567890123456789012345"},
		{ID: "ADR-121"},
		{ID: "ADR-122", AppliesTo: []string{"cmd/**"}},
		{ID: "ADR-123"},
		{ID: "ADR-000124"},
	}}
	tm := &TopicMap{Topics: []Topic{{Records: []string{"ADR-123"}}}, Standing: []string{"ADR-121"}}
	if err := ValidateTopics(tm, idx); err != nil {
		t.Fatalf("uncovered records must not fail reference validation: %v", err)
	}
	for _, tc := range []struct {
		from string
		want []string
	}{
		{"ADR-121", []string{"ADR-1234567890123456789012345", "ADR-121", "ADR-000124"}},
		{"ADR-0124", []string{"ADR-1234567890123456789012345", "ADR-000124"}},
		{"ADR-9999999999999999999999999", nil},
	} {
		got, err := Uncovered(tm, idx, tc.from)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("Uncovered(%q) = %v, %v, want %v", tc.from, got, err, tc.want)
		}
	}
	if got, err := Uncovered(tm, idx, "121"); err == nil || !strings.Contains(err.Error(), "invalid coverage cutoff") || got != nil {
		t.Fatalf("malformed cutoff = %v, %v", got, err)
	}
}

// Compare the validation keywords directly with the canonical schema.
// Include property sets as well as required keys so an optional knob fails.
func TestTopicsSchemaParity(t *testing.T) {
	type schema struct {
		Type                 string
		AdditionalProperties *bool
		Required             []string
		Properties           map[string]schema
		Items                *schema
		Const, Pattern       string
		MinItems, MinLength  int
		UniqueItems          bool
	}
	const file = "docs/spec/adr-topics-v1.schema.json"
	var got schema
	if err := json.Unmarshal(readShipped(t, file), &got); err != nil {
		t.Fatal(err)
	}
	ids := schema{Type: "array", UniqueItems: true, Items: &schema{Type: "string", Pattern: idPattern.String()}}
	topic := schema{
		Type: "object", AdditionalProperties: new(false), Required: topicKeys,
		Properties: map[string]schema{
			"name":    {Type: "string", Pattern: topicNamePattern.String()},
			"paths":   {Type: "array", MinItems: 1, Items: &schema{Type: "string", MinLength: 1}},
			"records": ids,
		},
	}
	want := schema{
		Type: "object", AdditionalProperties: new(false), Required: topicMapKeys,
		Properties: map[string]schema{
			"schema_version": {Type: "string", Const: TopicsSchemaVersion},
			"topics":         {Type: "array", Items: &topic},
			"standing":       ids,
		},
	}
	if !reflect.DeepEqual(got, want) {
		actual, _ := json.Marshal(got)
		expected, _ := json.Marshal(want)
		t.Errorf("reconcile %s, docs/spec/adr-topics-v1.md and topics.go:\ngot %s\nwant %s", file, actual, expected)
	}
}
