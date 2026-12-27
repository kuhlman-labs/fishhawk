package adrclause

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

func readRepoFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../..", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// readExample returns private file bytes keyed by pinned repository paths.
func readExample(t *testing.T) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	for _, name := range []string{"index.json", "001-store.md", "002-legacy.md", "003-pack.md", "004-tools.md",
		"clauses/001.json", "clauses/002.json", "clauses/003.json", "clauses/004.json"} {
		files["policy/log/"+name] = readRepoFile(t, "docs/spec/examples/adr-clauses-v1/"+name)
	}
	return files
}

const (
	emptyAffected    = "affected must name at least one clause"
	invalidAffected  = "invalid affected ID"
	qualifierShape   = "qualifies must be an explicit array, empty only for rules"
	invalidQualifier = "qualifies must name local rules"
)

const (
	ruleJSON       = `{"id":"ADR-001.a","kind":"rule","paths":["src/*.go"],"heading_path":["Decision"],"quote":"  exact ","qualifies":[]}`
	conditionJSON  = `{"id":"ADR-001.q","kind":"condition","paths":["src/**"],"heading_path":["Decision"],"quote":"when online","qualifies":["ADR-001.a"]}`
	relationJSON   = `{"id":"ADR-001.b","kind":"amends","from":"ADR-001.a","to":"ADR-002.c"}`
	deviationJSON  = `{"id":"ADR-001.d","affected":["ADR-001.a"],"owner_issue":7,"closure_check":"persist"}`
	inventory      = `{"schema_version":"adr-clauses-v1","adr_id":"ADR-001","scope":["src/**"],"clauses":[` + ruleJSON + `],"relationships":[` + relationJSON + `],"exclusions":["tools/**"],"deviations":[` + deviationJSON + `]}`
	emptyInventory = `{"schema_version":"adr-clauses-v1","adr_id":"ADR-001","scope":["src/**"],"clauses":[],"relationships":[],"exclusions":[],"deviations":[]}`
	exclusionOnly  = `{"schema_version":"adr-clauses-v1","adr_id":"ADR-001","scope":[],"clauses":[],"relationships":[],"exclusions":["tools/**"],"deviations":[]}`
)

var twoForwardRules = strings.Replace(inventory, ruleJSON,
	strings.Replace(conditionJSON, `["ADR-001.a"]`, `["ADR-001.a","ADR-001.z"]`, 1)+","+
		ruleJSON+","+strings.Replace(ruleJSON, "ADR-001.a", "ADR-001.z", 1), 1)

var validDeclarations = map[string]string{
	"two forward rules": twoForwardRules,
	"three digits":      inventory,
	"forward rule":      strings.Replace(inventory, ruleJSON, conditionJSON+","+ruleJSON, 1),
	"long owner":        strings.ReplaceAll(inventory, "ADR-001", "ADR-10012345"),
	"four digits":       strings.ReplaceAll(inventory, "ADR-001", "ADR-0001"),
	"long target":       strings.ReplaceAll(inventory, "ADR-002", "ADR-1001"),
	"numeric suffix":    strings.ReplaceAll(inventory, "ADR-001.a", "ADR-001.1-a"),
	"escaped pair":      strings.Replace(inventory, "exact", `\ud83d\udc1f`, 1),
	"escaped key":       strings.Replace(inventory, "scope", `sco\u0070e`, 1),
	"empty inventory":   emptyInventory,
	"pure exclusion":    exclusionOnly,
}

// Shape cases use independent JSON, including a missing and a null variant
// for every required key. The schema tests consume these without the parser.
type refusal struct{ raw, reason string }

func shapeRefusals(t *testing.T) map[string]refusal {
	t.Helper()
	cases := make(map[string]refusal)
	cases["root array"] = refusal{"[]", "array"}
	cases["null document"] = refusal{"null", "schema_version"}
	cases["pure exclusion missing scope"] = refusal{strings.Replace(exclusionOnly, `"scope":[],`, "", 1), "scope must be an explicit array"}
	cases["pure exclusion scalar scope"] = refusal{strings.Replace(exclusionOnly, `"scope":[]`, `"scope":true`, 1), "/scope"}
	for _, key := range []string{"clauses", "relationships", "exclusions", "deviations"} {
		cases["empty inventory missing "+key] = refusal{
			strings.Replace(emptyInventory, `,"`+key+`":[]`, "", 1), key + " must be an explicit array",
		}
	}
	cases["empty inventory short id"] = refusal{strings.Replace(emptyInventory, "ADR-001", "ADR-01", 1), "adr_id"}
	cases["non-digit owner"] = refusal{strings.Replace(emptyInventory, "ADR-001", "ADR-00x", 1), "adr_id"}
	cases["null second qualifier"] = refusal{strings.Replace(twoForwardRules, `"ADR-001.z"`, "null", 1), invalidQualifier}
	cases["record prefix"] = refusal{strings.Replace(emptyInventory, "ADR-001", "xADR-001", 1), "adr_id"}
	for name, obj := range map[string]string{"root": inventory, "clause": ruleJSON, "relationship": relationJSON, "deviation": deviationJSON} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(obj), &fields); err != nil {
			t.Fatal(err)
		}
		for key, val := range fields {
			member := `"` + key + `":` + string(val)
			omitted := strings.Replace(obj, member+",", "", 1)
			omitted = strings.Replace(omitted, ","+member, "", 1)
			reason := key
			switch {
			case name == "root" && val[0] == '[':
				reason = key + " must be an explicit array"
			case key == "affected":
				reason = emptyAffected
			case key == "qualifies":
				reason = qualifierShape
			case key == "id":
				reason = "invalid or foreign id"
			case key == "owner_issue":
				reason = "owner_issue must be positive"
			case key == "closure_check":
				reason = "invalid closure_check"
			}
			cases[name+" missing "+key] = refusal{strings.Replace(inventory, obj, omitted, 1), reason}
			cases[name+" null "+key] = refusal{strings.Replace(inventory, obj, strings.Replace(obj, member, `"`+key+`":null`, 1), 1), reason}
			wrongType := strings.Replace(obj, member, `"`+key+`":false`, 1)
			cases[name+" boolean "+key] = refusal{strings.Replace(inventory, obj, wrongType, 1), "/" + key}
			alias := strings.Replace(obj, member, `"`+strings.ToUpper(key)+`":`+string(val), 1)
			cases[name+" alias "+key] = refusal{strings.Replace(inventory, obj, alias, 1), "unknown"}
		}
		cases[name+" unknown"] = refusal{strings.Replace(inventory, obj, `{"extra":1,`+obj[1:], 1), "unknown"}
	}
	for _, row := range []struct{ name, old, new, reason string }{
		{"version", "adr-clauses-v1", "adr-clauses-v2", "schema_version"},
		{"root alias", `"scope"`, `"Scope"`, "unknown"},
		{"folded alias", `"scope"`, `"ſcope"`, "unknown"},
		{"nested alias", `"quote"`, `"Quote"`, "unknown"},
		{"relationship alias", `"from"`, `"From"`, "unknown"},
		{"deviation alias", `"owner_issue"`, `"Owner_Issue"`, "unknown"},
		{"extra root alias", `"scope":`, `"Scope":[],"scope":`, "unknown"},
		{"extra nested alias", `"quote":`, `"Quote":"old","quote":`, "unknown"},
		{"authority", `"adr_id"`, `"authority":true,"adr_id"`, "unknown"},
		{"receipt", `"paths"`, `"receipt":"url","paths"`, "unknown"},
		{"resolution", `"affected"`, `"resolved":true,"affected"`, "unknown"},
		{"two digits", `"ADR-001"`, `"ADR-01"`, "adr_id"},
		{"empty record id", `"ADR-001"`, `""`, "adr_id"},
		{"empty version", "adr-clauses-v1", "", "schema_version"},
		{"record newline", `"ADR-001"`, `"ADR-001\n"`, "adr_id"},
		{"empty id", "ADR-001.a", "", "foreign id"},
		{"blank id", "ADR-001.a", " ", "foreign id"},
		{"suffix", "ADR-001.a", "ADR-001.-a", "foreign id"},
		{"uppercase", "ADR-001.a", "ADR-001.A", "foreign id"},
		{"invalid suffix tail", "ADR-001.a", "ADR-001.a_b", "foreign id"},
		{"missing separator", "ADR-001.a", "ADR-001xa", "foreign id"},
		{"unqualified", "ADR-001.a", "a", "foreign id"},
		{"relationship id", "ADR-001.b", "b", "foreign id"},
		{"deviation id", "ADR-001.d", "d", "foreign id"},
		{"short target", "ADR-002.c", "ADR-02.c", "to"},
		{"target prefix", "ADR-002.c", "xADR-002.c", "to"},
		{"target newline", "ADR-002.c", `ADR-002.c\n`, "to"},
		{"target separator", "ADR-002.c", "ADR-002xc", "to"},
		{"target type", `"ADR-002.c"`, "7", "/to"},
		{"bare target", "ADR-002.c", "c", "to"},
		{"bare from", `"from":"ADR-001.a"`, `"from":"a"`, "from"},
		{"bare affected", `["ADR-001.a"]`, `["a"]`, invalidAffected},
		{"clause kind", `"rule"`, `"requirement"`, "kind"},
		{"relationship kind", `"amends"`, `"amended_by"`, "kind"},
		{"rule qualifies", `"qualifies":[]`, `"qualifies":["ADR-001.x"]`, qualifierShape},
		{"condition empty", `"rule"`, `"condition"`, qualifierShape},
		{"exception empty", `"rule"`, `"exception"`, qualifierShape},
		{"qualifier type", `"qualifies":[]`, `"qualifies":{}`, "/qualifies"},
		{"empty paths", `["src/*.go"]`, "[]", "paths"},
		{"empty glob", "src/*.go", "", "paths: blank path glob"},
		{"empty scope glob", "src/**", "", "scope: blank path glob"},
		{"empty exclusion glob", "tools/**", "", "exclusions: blank path glob"},
		{"null path", `"src/*.go"`, "null", "paths: blank path glob"},
		{"null scope item", `"src/**"`, "null", "scope: blank path glob"},
		{"null exclusion item", `"tools/**"`, "null", "exclusions: blank path glob"},
		{"null heading", `"Decision"`, "null", "heading_path"},
		{"array heading", `"Decision"`, "[]", "/heading_path"},
		{"array quote", `"  exact "`, "[]", "/quote"},
		{"array check", `"persist"`, "[]", "/closure_check"},
		{"array scope item", `"src/**"`, "[]", "/scope"},
		{"array exclusion item", `"tools/**"`, "[]", "/exclusions"},
		{"array path", `"src/*.go"`, "[]", "/paths"},
		{"scalar path", `"src/*.go"`, "1", "/paths"},
		{"null affected", `["ADR-001.a"]`, "[null]", invalidAffected},
		{"bad second affected", `["ADR-001.a"]`, `["ADR-001.a","x"]`, invalidAffected},
		{"scope type", `["src/**"]`, "true", "/scope"},
		{"clause object", ruleJSON, "true", "/clauses"},
		{"relationship object", relationJSON, "7", "/relationships"},
		{"deviation object", deviationJSON, "false", "/deviations"},
		{"null clause", ruleJSON, "null", "foreign id"},
		{"null relationship", relationJSON, "null", "foreign id"},
		{"null deviation", deviationJSON, "null", "foreign id"},
		{"heading type", `"Decision"`, "1", "/heading_path"},
		{"unicode blank", "exact", `\u00a0`, "quote"},
		{"heading replacement", "Decision", `\ufffd`, "heading_path"},
		{"path replacement", "src/*.go", `\ufffd`, "paths: blank path glob"},
		{"exclusion replacement", "tools/**", `\ufffd`, "exclusions: blank path glob"},
		{"glob replacement", "src/**", `\ufffd`, "scope: blank path glob"},
		{"check replacement", "persist", `\ufffd`, "invalid closure_check"},
		{"quote replacement", "exact", `foo\ufffd`, "quote"},
		{"empty heading path", `["Decision"]`, "[]", "heading_path"},
		{"heading array", `["Decision"]`, `"Decision"`, "/heading_path"},
		{"paths array", `["src/*.go"]`, `"src/*.go"`, "/paths"},
		{"affected array", `["ADR-001.a"]`, `"ADR-001.a"`, "/affected"},
		{"exclusions array", `["tools/**"]`, `"tools/**"`, "/exclusions"},
		{"empty heading", "Decision", "", "heading_path"},
		{"blank heading", "Decision", ` \t`, "heading_path"},
		{"empty quote", "  exact ", "", "quote"},
		{"blank quote", "exact", `\n`, "quote"},
		{"quote type", `"  exact "`, "4", "/quote"},
		{"empty affected", `["ADR-001.a"]`, "[]", emptyAffected},
		{"empty check", "persist", "", "invalid closure_check"},
		{"check type", `"persist"`, "true", "/closure_check"},
		{"blank check", "persist", "   ", "invalid closure_check"},
		{"zero issue", ":7", ":0", "owner_issue must be positive"},
		{"negative issue", ":7", ":-1", "owner_issue must be positive"},
		{"issue type", ":7", `:"7"`, "/owner_issue"},
		{"fractional issue", ":7", ":1.5", "/owner_issue"},
	} {
		cases[row.name] = refusal{strings.Replace(inventory, row.old, row.new, 1), row.reason}
	}
	cases["no scope or exclusion"] = refusal{strings.Replace(emptyInventory, `["src/**"]`, "[]", 1), "empty scope requires exclusions alone"}
	for field, entry := range map[string]string{"clauses": ruleJSON, "relationships": relationJSON, "deviations": deviationJSON} {
		cases["excluded with "+field] = refusal{strings.Replace(exclusionOnly, `"`+field+`":[]`, `"`+field+`":[`+entry+`]`, 1), "empty scope requires exclusions alone"}
	}
	qualifier := strings.Replace(inventory, `"rule"`, `"condition"`, 1)
	cases["null qualifier"] = refusal{strings.Replace(qualifier, `"qualifies":[]`, `"qualifies":[null]`, 1), invalidQualifier}
	cases["bare qualifier"] = refusal{strings.Replace(qualifier, `"qualifies":[]`, `"qualifies":["x"]`, 1), invalidQualifier}
	qualified := strings.Replace(qualifier, `"qualifies":[]`, `"qualifies":["ADR-001.x"]`, 1)
	cases["qualifier kind"] = refusal{strings.Replace(qualified, `"condition"`, `"limit"`, 1), "kind"}
	return cases
}

func TestDeclarationShape(t *testing.T) {
	for name, raw := range validDeclarations {
		t.Run(name, func(t *testing.T) {
			d, err := ParseDeclaration([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if name == "four digits" && (d.ADRID != "ADR-0001" || d.Clauses[0].ID != "ADR-0001.a") {
				t.Fatal("lost ID digits")
			}
		})
	}
	for file, raw := range readExample(t) {
		if strings.Contains(file, "/clauses/") {
			t.Run(file, func(t *testing.T) {
				if _, err := ParseDeclaration(raw); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	t.Run("exact bytes", func(t *testing.T) {
		raw := []byte(" \n" + inventory + "\t")
		d, err := ParseDeclaration(raw)
		if err != nil {
			t.Fatal(err)
		}
		clear(raw)
		if string(d.Raw) != " \n"+inventory+"\t" || d.Clauses[0].Quote != "  exact " {
			t.Fatal("lost private preimage or literal quote")
		}
	})
	cases := shapeRefusals(t)
	for _, row := range []struct{ name, old, new, reason string }{
		{"root duplicate", `"scope":`, `"scope":[],"scope":`, "duplicate"},
		{"nested duplicate", `"quote":`, `"quote":"old","quote":`, "duplicate"},
		{"escaped root duplicate", `"scope":`, `"sco\u0070e":[],"scope":`, "duplicate"},
		{"escaped nested duplicate", `"quote":`, `"quo\u0074e":"old","quote":`, "duplicate"},
		{"escaped relationship duplicate", `"to":`, `"t\u006f":"ADR-002.c","to":`, "duplicate"},
		{"escaped deviation duplicate", `"affected":`, `"affect\u0065d":[],"affected":`, "duplicate"},
		{"relationship duplicate", `"to":`, `"to":"ADR-002.c","to":`, "duplicate"},
		{"deviation duplicate", `"affected":`, `"affected":[],"affected":`, "duplicate"},
		{"invalid utf8", "exact", "\xff", "UTF-8"},
		{"high surrogate", "exact", `\ud800`, "surrogate"},
		{"low surrogate", "exact", `\udcff`, "surrogate"},
		{"foreign clause", "ADR-001.a", "ADR-011.a", "foreign id"},
		{"foreign relationship", "ADR-001.b", "ADR-011.b", "foreign id"},
		{"foreign deviation", "ADR-001.d", "ADR-011.d", "foreign id"},
		{"foreign from", `"from":"ADR-001.a"`, `"from":"ADR-011.a"`, "from"},
		{"prefix only", "ADR-001.a", "ADR-0010.a", "foreign id"},
		{"duplicate clause id", ruleJSON, ruleJSON + "," + ruleJSON, "duplicate id"},
		{"duplicate relationship id", "ADR-001.b", "ADR-001.a", "duplicate id"},
		{"duplicate deviation id", "ADR-001.d", "ADR-001.b", "duplicate id"},
		{"repeated relationship", relationJSON, relationJSON + "," + relationJSON, "duplicate id"},
		{"repeated deviation", deviationJSON, deviationJSON + "," + deviationJSON, "duplicate id"},
		{"blank scope", "src/**", ` \t`, "scope: blank path glob"},
		{"blank paths", "src/*.go", ` \u00a0`, "paths: blank path glob"},
		{"blank exclusions", "tools/**", ` \n`, "exclusions: blank path glob"},
		{"scope glob", "src/**", "[", "scope/paths/0: malformed path glob"},
		{"clause glob", "src/*.go", "[", "paths/paths/0: malformed path glob"},
		{"exclusion glob", "tools/**", "[", "exclusions/paths/0: malformed path glob"},
	} {
		cases[row.name] = refusal{strings.Replace(inventory, row.old, row.new, 1), row.reason}
	}
	cases["truncated"] = refusal{inventory[:len(inventory)-1], "unexpected EOF"}
	cases["prefix qualifier"] = refusal{strings.Replace(validDeclarations["forward rule"], `"qualifies":["ADR-001.a"]`, `"qualifies":["ADR-0010.a"]`, 1), invalidQualifier}
	cases["second foreign qualifier"] = refusal{strings.Replace(validDeclarations["forward rule"], `"qualifies":["ADR-001.a"]`, `"qualifies":["ADR-001.a","ADR-002.a"]`, 1), invalidQualifier}
	cases["trailing"] = refusal{inventory + " {}", "after top-level"}
	cases["trailing garbage"] = refusal{inventory + "!", "after top-level"}
	cases["issue overflow"] = refusal{strings.Replace(inventory, ":7", ":9223372036854775808", 1), "/owner_issue"}
	cases["foreign qualifier"] = refusal{strings.Replace(strings.Replace(inventory, `"rule"`, `"exception"`, 1), `"qualifies":[]`, `"qualifies":["ADR-002.a"]`, 1), invalidQualifier}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseDeclaration([]byte(tc.raw))
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("want refusal containing %q, got %v", tc.reason, err)
			}
		})
	}
}

func TestDeclarationScope(t *testing.T) {
	t.Run("all applicable clauses", func(t *testing.T) {
		d, err := ParseDeclaration(readExample(t)["policy/log/clauses/001.json"])
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.Match("src/db.go")
		want := []string{"ADR-001.store", "ADR-001.online", "ADR-001.offline", "ADR-001.format"}
		if err != nil || !got.InScope || got.Excluded || !slices.Equal(got.Clauses, want) {
			t.Errorf("expected all matching clauses in declaration order, got %+v, %v", got, err)
		}
	})
	for name, d := range map[string]Declaration{
		"bad scope":     {Scope: []string{"["}},
		"bad exclusion": {Exclusions: []string{"["}},
		"bad clause":    {Scope: []string{"src/**"}, Clauses: []Clause{{Paths: []string{"["}}}},
		"bad after hit": {Scope: []string{"src/**"}, Clauses: []Clause{
			{ID: "ADR-001.a", Paths: []string{"src/**"}}, {ID: "ADR-001.b", Paths: []string{"["}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := d.Match("src/db.go")
			if err == nil || !strings.Contains(err.Error(), `malformed glob "["`) || got.InScope || got.Excluded || got.Clauses != nil {
				t.Errorf("want glob refusal, got %+v, %v", got, err)
			}
		})
	}
	overlap := strings.Replace(inventory, "tools/**", "src/**", 1)
	wider := strings.Replace(inventory, "src/*.go", "**/*.go", 1)
	for _, tc := range []struct {
		name, raw, path          string
		positive, excluded, rule bool
	}{
		{"both", inventory, "src/db.go", true, false, true},
		{"positive only", inventory, "src/db.txt", true, false, false},
		{"clause only", wider, "tools/db.go", false, true, false},
		{"neither", inventory, "docs/db.go", false, false, false},
		{"overlap", overlap, "src/db.go", true, false, true},
		{"overlap without clause", overlap, "src/db.txt", true, false, false},
		{"empty inventory", emptyInventory, "src/db.go", true, false, false},
		{"empty exclusions", emptyInventory, "other", false, false, false},
		{"exclusion only", exclusionOnly, "tools/db.go", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ParseDeclaration([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			got, err := d.Match(tc.path)
			var ids []string
			if tc.rule {
				ids = []string{"ADR-001.a"}
			}
			if err != nil || got.InScope != tc.positive || got.Excluded != tc.excluded || !slices.Equal(got.Clauses, ids) {
				t.Errorf("%s: match = %+v, %v", tc.path, got, err)
			}
		})
	}
}

func TestExampleFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	files := readExample(t)
	if len(files) != 9 {
		t.Fatalf("expected four records, four declarations and the index, got %d files", len(files))
	}
	const line = `- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: []`
	pack := files["policy/log/003-pack.md"]
	if !bytes.Contains(pack, []byte("\n"+line+"\n")) || bytes.Count(pack, []byte("Record metadata")) != 1 {
		t.Fatal("restore the single 003 D3 line described in docs/spec/adr-clauses-v1.md")
	}
	for _, name := range []string{"002-legacy.md", "004-tools.md"} {
		if bytes.Contains(files["policy/log/"+name], []byte("Record metadata")) {
			t.Errorf("%s should lack D3 metadata per docs/spec/adr-clauses-v1.md", name)
		}
	}
	if !bytes.Contains(files["policy/log/002-legacy.md"], []byte("- Write one file per record.\n- Keep the original timestamp.\n")) {
		t.Fatal("restore both older rules in 002-legacy.md")
	}
	store, err := ParseDeclaration(files["policy/log/clauses/001.json"])
	if err != nil {
		t.Fatal(err)
	}
	wantDeviations := []Deviation{
		{ID: "ADR-001.import", Affected: []string{"ADR-001.store"}, OwnerIssue: 201, ClosureCheck: "Verify all imported records persist"},
		{ID: "ADR-001.retry", Affected: []string{"ADR-001.store"}, OwnerIssue: 201, ClosureCheck: "Verify retries persist queued records"},
	}
	if !reflect.DeepEqual(store.Deviations, wantDeviations) {
		t.Errorf("expected both issue 201 checks from docs/spec/adr-clauses-v1.md, got %+v", store.Deviations)
	}
	var tools struct{ Scope, Exclusions []string }
	if err := json.Unmarshal(files["policy/log/clauses/004.json"], &tools); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tools.Scope, []string{"tools/**"}) || !slices.Equal(tools.Exclusions, []string{"src/**"}) {
		t.Fatal("expected tools scope and residual src exclusion in 004")
	}
	for path, raw := range files {
		want := readRepoFile(t, "docs/spec/examples/adr-clauses-v1/"+strings.TrimPrefix(path, "policy/log/"))
		if len(raw) == 0 || !bytes.Equal(raw, want) {
			t.Fatalf("wrong bytes at %s", path)
		}
		raw[0] = '!'
	}
	for path, raw := range readExample(t) {
		if raw[0] == '!' {
			t.Errorf("shared %s", path)
		}
	}
}
