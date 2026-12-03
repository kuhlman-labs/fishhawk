package captainrequest

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The canonical schema has NO embedded mirror (docs/spec/captain-request-v1.md
// § No mirror): the Go validator is the runtime enforcement, and these tests
// pin the shipped docs/spec file against it.
const canonicalSchemaPath = "../../../docs/spec/captain-request-v1.schema.json"

var fixturePaths = []string{"testdata/raise-decision.json", "testdata/raise-action.json"}

func loadSchema(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(canonicalSchemaPath)
	if err != nil {
		t.Fatalf("read canonical schema: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse canonical schema: %v", err)
	}
	return doc
}

// walkSchema visits every object node with the key it sits under.
func walkSchema(node any, key string, visit func(key string, obj map[string]any)) {
	switch n := node.(type) {
	case map[string]any:
		visit(key, n)
		for k, v := range n {
			walkSchema(v, k, visit)
		}
	case []any:
		for _, v := range n {
			walkSchema(v, key, visit)
		}
	}
}

// authorityVocabulary is refused as a substring of any declared name, with no
// exemption list (ADR-159 D1: the schema declares no scope, delegation, gate,
// approval or verdict field).
var authorityVocabulary = []string{
	"scope", "delegation", "gate", "approval", "approve", "verdict",
	"waive", "authorize", "authority", "permission", "grant",
}

// TestSchema_DeclaresNoAuthorityVocabulary walks every property name, $defs
// name, required entry and enum or const value at every depth. Mutation: add
// an "approval" property anywhere -> red. The walk is pinned non-vacuous by
// the names it must see.
func TestSchema_DeclaresNoAuthorityVocabulary(t *testing.T) {
	names := map[string]bool{}
	walkSchema(loadSchema(t), "", func(_ string, obj map[string]any) {
		for _, key := range []string{"properties", "$defs"} {
			if m, ok := obj[key].(map[string]any); ok {
				for name := range m {
					names[name] = true
				}
			}
		}
		for _, key := range []string{"required", "enum"} {
			if list, ok := obj[key].([]any); ok {
				for _, v := range list {
					if s, ok := v.(string); ok {
						names[s] = true
					}
				}
			}
		}
		if s, ok := obj["const"].(string); ok {
			names[s] = true
		}
	})
	for _, must := range []string{"seat_label", "retire_when", "predicate", "recommended", "pull_request", "expires_at", "option"} {
		if !names[must] {
			t.Fatalf("walk did not see %q; it is not covering the schema", must)
		}
	}
	for name := range names {
		lower := strings.ToLower(name)
		for _, word := range authorityVocabulary {
			if strings.Contains(lower, word) {
				t.Errorf("schema declares %q, which contains authority vocabulary %q", name, word)
			}
		}
	}
}

// TestSchema_ClosedAtEveryLevel: every object-typed node carries
// additionalProperties:false, and a node that declares properties is either
// object-typed or a conditional arm (if/then/else/not) under one. Mutation:
// remove one additionalProperties:false -> red.
func TestSchema_ClosedAtEveryLevel(t *testing.T) {
	objects := 0
	walkSchema(loadSchema(t), "", func(key string, obj map[string]any) {
		if obj["type"] == "object" {
			objects++
			if ap, ok := obj["additionalProperties"].(bool); !ok || ap {
				t.Errorf("object node under %q is not closed (additionalProperties = %v)", key, obj["additionalProperties"])
			}
			return
		}
		if _, ok := obj["properties"]; ok {
			switch key {
			case "if", "then", "else", "not":
			default:
				t.Errorf("node under %q declares properties without type object", key)
			}
		}
	})
	// root, option, block, retire-predicate
	if objects != 4 {
		t.Fatalf("saw %d object nodes, want 4", objects)
	}
}

func jsonNames(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func schemaNames(t *testing.T, node any) []string {
	t.Helper()
	props, ok := node.(map[string]any)["properties"].(map[string]any)
	if !ok {
		t.Fatal("node has no properties")
	}
	var out []string
	for name := range props {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TestSchema_PropertiesMatchGoTypes: the schema's properties and the Go json
// tags agree, in both directions, at every level. Mutation: add a Go field
// absent from the schema (or a schema property absent from Go) -> red.
func TestSchema_PropertiesMatchGoTypes(t *testing.T) {
	doc := loadSchema(t)
	defs := doc["$defs"].(map[string]any)
	for _, c := range []struct {
		name string
		goT  reflect.Type
		node any
	}{
		{"root", reflect.TypeOf(RaiseInput{}), doc},
		{"option", reflect.TypeOf(Option{}), defs["option"]},
		{"block", reflect.TypeOf(Block{}), defs["block"]},
		{"retire-predicate", reflect.TypeOf(RetirePredicate{}), defs["retire-predicate"]},
	} {
		if got, want := jsonNames(c.goT), schemaNames(t, c.node); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: Go json names %v, schema properties %v", c.name, got, want)
		}
	}
}

// TestSchema_EnumsMatchGo: the closed sets agree with the Go constants.
// PredicateSuperseded is server-recorded and deliberately absent.
func TestSchema_EnumsMatchGo(t *testing.T) {
	doc := loadSchema(t)
	defs := doc["$defs"].(map[string]any)
	enum := func(node any, prop string) []string {
		p := node.(map[string]any)["properties"].(map[string]any)[prop].(map[string]any)
		var out []string
		for _, v := range p["enum"].([]any) {
			out = append(out, v.(string))
		}
		sort.Strings(out)
		return out
	}
	sorted := func(in ...string) []string { sort.Strings(in); return in }
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"kind", enum(doc, "kind"), sorted(string(KindDecision), string(KindAction))},
		{"block kind", enum(defs["block"], "kind"), sorted(string(BlockRun), string(BlockCampaign), string(BlockRequest), string(BlockIssue), string(BlockPullRequest))},
		{"predicate", enum(defs["retire-predicate"], "predicate"), sorted(string(PredicateRunMerged), string(PredicateRunTerminal), string(PredicateCampaignTerminal), string(PredicateRequestClosed), string(PredicateExpiresAt))},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: schema %v, Go %v", c.name, c.got, c.want)
		}
	}
}

// TestSchema_BoundsMatchDefaultLimits: the schema's bounds are the README
// defaults. Mutation: change a DefaultLimits value or a schema bound -> red.
func TestSchema_BoundsMatchDefaultLimits(t *testing.T) {
	doc := loadSchema(t)
	props := doc["properties"].(map[string]any)
	defs := doc["$defs"].(map[string]any)
	num := func(node any, key string) int {
		v, ok := node.(map[string]any)[key].(float64)
		if !ok {
			t.Fatalf("missing %s", key)
		}
		return int(v)
	}
	l := DefaultLimits()
	optionProps := defs["option"].(map[string]any)["properties"].(map[string]any)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"repository maxLength", num(props["repository"], "maxLength"), repositoryMax},
		{"question maxLength", num(props["question"], "maxLength"), l.LineMax},
		{"step maxLength", num(props["step"], "maxLength"), l.LineMax},
		{"command maxLength", num(props["command"], "maxLength"), l.LineMax},
		{"options minItems", num(props["options"], "minItems"), minOptions},
		{"options maxItems", num(props["options"], "maxItems"), l.OptionsMax},
		{"label maxLength", num(optionProps["label"], "maxLength"), l.OptionLabelMax},
		{"detail maxLength", num(props["detail"], "maxLength"), l.DetailMax},
		{"blocks maxItems", num(props["blocks"], "maxItems"), l.BlocksMax},
		{"retire_when maxItems", num(props["retire_when"], "maxItems"), l.RetireWhenMax},
		{"topic maxLength", num(props["topic"], "maxLength"), l.TopicMax},
		{"seat_label maxLength", num(props["seat_label"], "maxLength"), l.SeatLabelMax},
	} {
		if c.got != c.want {
			t.Errorf("%s: schema %d, DefaultLimits %d", c.name, c.got, c.want)
		}
	}
}

func compileCanonical(t *testing.T) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	const resource = "https://fishhawk.dev/spec/captain-request-v1.schema.json"
	if err := c.AddResource(resource, loadSchema(t)); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(resource)
	if err != nil {
		t.Fatalf("compile canonical schema: %v", err)
	}
	return s
}

// TestSchema_FixturesValidate: each fixture passes the canonical schema
// (formats asserted) and ParseRaise, and the schema refuses what the Go
// layer refuses for the shape rules it can express.
func TestSchema_FixturesValidate(t *testing.T) {
	s := compileCanonical(t)
	for _, p := range fixturePaths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(doc); err != nil {
			t.Errorf("%s: canonical schema refused: %v", p, err)
		}
		if _, err := ParseRaise(data); err != nil {
			t.Errorf("%s: ParseRaise refused: %v", p, err)
		}
	}
	for name, body := range map[string]string{
		"id":                `{"id":"D1","kind":"action","repository":"o/r","step":"s"}`,
		"approval":          `{"approval":true,"kind":"action","repository":"o/r","step":"s"}`,
		"decision step":     `{"kind":"decision","repository":"o/r","question":"q","step":"s","options":[{"label":"a","recommended":true},{"label":"b"}]}`,
		"action options":    `{"kind":"action","repository":"o/r","step":"s","options":[]}`,
		"empty topic":       `{"kind":"action","repository":"o/r","step":"s","topic":""}`,
		"null command":      `{"kind":"action","repository":"o/r","step":"s","command":null}`,
		"option key":        `{"kind":"decision","repository":"o/r","question":"q","options":[{"key":"A","label":"a","recommended":true},{"label":"b"}]}`,
		"run ref not uuid":  `{"kind":"action","repository":"o/r","step":"s","blocks":[{"kind":"run","ref":"x"}]}`,
		"request ref D0":    `{"kind":"action","repository":"o/r","step":"s","blocks":[{"kind":"request","ref":"D0"}]}`,
		"issue zero":        `{"kind":"action","repository":"o/r","step":"s","blocks":[{"kind":"issue","ref":"0"}]}`,
		"expires_at ref":    `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"expires_at","ref":"D1","at":"2099-01-01T00:00:00Z"}]}`,
		"expires_at bad at": `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"expires_at","at":"tomorrow"}]}`,
		"run_merged at":     `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"run_merged","ref":"` + testUUID + `","at":"2099-01-01T00:00:00Z"}]}`,
		"superseded":        `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"superseded","ref":"D1"}]}`,
		"newline in step":   `{"kind":"action","repository":"o/r","step":"a\nb"}`,
		// Case variants: encoding/json would match each name, the schema and
		// the walk compare exactly.
		"ID":               `{"ID":"D1","kind":"action","repository":"o/r","step":"s"}`,
		"Question":         `{"kind":"decision","repository":"o/r","question":"first","Question":"second","options":[{"label":"a","recommended":true},{"label":"b"}]}`,
		"Options":          `{"kind":"action","repository":"o/r","step":"s","Options":[]}`,
		"Kind":             `{"kind":"action","Kind":"decision","repository":"o/r","step":"s"}`,
		"capitalised body": `{"Kind":"action","Repository":"o/r","Step":"s"}`,
	} {
		var doc any
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if s.Validate(doc) == nil {
			t.Errorf("%s: canonical schema accepted", name)
		}
		if _, err := ParseRaise([]byte(body)); err == nil {
			t.Errorf("%s: ParseRaise accepted", name)
		}
	}
}
