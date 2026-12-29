package mcpserver

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type crSite struct{ file, decl, kind, value string }
type crInventory map[crSite]int

var crHumanRoute = regexp.MustCompile(`/(answer|dismiss)($|[?/#%])`)

func crInteresting(v string) bool {
	return strings.Contains(v, "captain-requests") || crHumanRoute.MatchString(v)
}

// Scan the complete production package, including functions unreachable from
// today's registry. Fold local constants across files and catch bare action
// names appended even to a dynamic path. Splitting a segment across runtime
// values or building it in another package remains a blind spot.
// REST refuses agent subjects on answer and dismiss (ADR-159 D3/D4).
// Other bearer subjects may be eligible.
func (inv crInventory) scan(files map[string]string) error {
	fs := token.NewFileSet()
	var parsed []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fs, name, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		parsed = append(parsed, f)
	}
	if len(parsed) == 0 {
		return fmt.Errorf("no production Go files")
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Types: map[ast.Expr]types.TypeAndValue{}}
	// No importer: local constants need no external dependencies. The
	// compiler checks imports and types when building these packages.
	cfg := types.Config{Error: func(error) {}}
	_, _ = cfg.Check(parsed[0].Name.Name, fs, parsed, info)
	for _, f := range parsed {
		name := fs.Position(f.Pos()).Filename
		for _, decl := range f.Decls {
			switch n := decl.(type) {
			case *ast.FuncDecl:
				label := n.Name.Name
				if n.Recv != nil {
					label = types.ExprString(n.Recv.List[0].Type) + "." + label
				}
				inv.inspect(name, label, n, info)
			case *ast.GenDecl:
				for _, spec := range n.Specs {
					label := n.Tok.String()
					if v, ok := spec.(*ast.ValueSpec); ok {
						label += " " + v.Names[0].Name
					}
					inv.inspect(name, label, spec, info)
				}
			}
		}
	}
	return nil
}

func (inv crInventory) inspect(file, decl string, n ast.Node, info *types.Info) {
	folded := func(expr ast.Expr) string {
		if v := info.Types[expr].Value; v != nil && v.Kind() == constant.String {
			return constant.StringVal(v)
		}
		return ""
	}
	ast.Inspect(n, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				v, _ := strconv.Unquote(x.Value)
				if crInteresting(v) {
					inv[crSite{file, decl, "literal", v}]++
				}
			}
		case *ast.Ident:
			if x.Name == "captainRequestPath" {
				inv[crSite{file, decl, "identifier", x.Name}]++
			}
			if c, ok := info.Defs[x].(*types.Const); ok && c.Val().Kind() == constant.String {
				if v := constant.StringVal(c.Val()); crInteresting(v) {
					inv[crSite{file, decl, "constant " + x.Name, v}]++
				}
			}
		case *ast.BinaryExpr:
			// An existing path use can grow a suffix without adding an
			// identifier or a literal containing the leading slash.
			if tail := folded(x.Y); x.Op == token.ADD && (tail == "answer" || tail == "dismiss") {
				inv[crSite{file, decl, "appended", tail}]++
			}
			// Catch an unnamed compile-time concatenation at the first
			// expression that forms a route. An operand already naming it
			// is counted at its own literal, declaration or identifier.
			if v := folded(x); crInteresting(v) && !crInteresting(folded(x.X)) && !crInteresting(folded(x.Y)) {
				inv[crSite{file, decl, "expression", v}]++
			}
		case *ast.AssignStmt:
			if decl == "*apiClient.AnswerDivergence" && len(x.Rhs) == 1 &&
				types.ExprString(x.Rhs[0]) == `"/v0/runs/" + runID.String() + "/divergence/" + strconv.FormatInt(sequence, 10) + "/answer"` {
				inv[crSite{file, decl, "runs/divergence", "/answer"}]++
			}
		}
		return true
	})
}

func TestCaptainRequestRouteInventory(t *testing.T) {
	reg, err := connectInMemory(t).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, tool := range reg.Tools {
		if tool.Name == crTool {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("missing or duplicate %s", crTool)
	}

	got := crInventory{}
	for name, dir := range map[string]string{"mcpserver": pkgSrcDir, "fishhawk-mcp": filepath.Join(pkgSrcDir, "../../cmd/fishhawk-mcp")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		src := map[string]string{}
		for _, entry := range entries {
			base := entry.Name()
			if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, base))
			if err != nil {
				t.Fatal(err)
			}
			src[name+"/"+base] = string(b)
		}
		if err := got.scan(src); err != nil {
			t.Fatal(err)
		}
	}
	const client = "mcpserver/captain_request_client.go"
	const pathDecl = "const captainRequestPath"
	const divergence = "*apiClient.AnswerDivergence"
	want := crInventory{
		{client, pathDecl, "literal", crCollection}:                                                 1,
		{client, pathDecl, "constant captainRequestPath", crCollection}:                             1,
		{client, pathDecl, "identifier", "captainRequestPath"}:                                      1,
		{client, "*apiClient.captainRequest", "identifier", "captainRequestPath"}:                   2,
		{client, "*apiClient.captainRequestList", "identifier", "captainRequestPath"}:               1,
		{"mcpserver/captain_request.go", "boundCaptainRequest", "identifier", "captainRequestPath"}: 1,
		{"mcpserver/client.go", divergence, "literal", "/answer"}:                                   1,
		{"mcpserver/client.go", divergence, "runs/divergence", "/answer"}:                           1,
	}
	for site, n := range got {
		if want[site] != n {
			t.Errorf("unexpected captain route site %+v: count %d want %d", site, n, want[site])
		}
	}
	for site, n := range want {
		if got[site] < n {
			t.Errorf("missing captain route site %+v", site)
		}
	}

	for _, files := range []map[string]string{nil, {"bad.go": "package bad; func ("}} {
		if err := (crInventory{}).scan(files); err == nil {
			t.Error("accepted missing or malformed production source")
		}
	}
	for _, tc := range []struct {
		body, kind, value string
		count             int
	}{
		{`func ok(){ post("/withdraw") }`, "", "", 0},
		{`func prose(){ log("answers/dismissals") }`, "", "", 0},
		{`func alias(){ register("unrelated", "/v0/captain-requests/%s") }`, "literal", "/v0/captain-requests/%s", 1},
		{`func helper(){ post("/dismiss") }`, "literal", "/dismiss", 1},
		{`func alias(){ post("/ans\x77er");post("/answer") }`, "literal", "/answer", 2},
		{`const route=part+"requests"`, "constant route", "captain-requests", 1},
		{`func local(){ const route="/dis"+"miss" }`, "constant route", "/dismiss", 1},
		{`func unnamed() string { return "/ans"+"wer" }`, "expression", "/answer", 1},
		{`func bare(){ post(captainRequestPath + "/" + "answer") }`, "identifier", "captainRequestPath", 1},
	} {
		found := crInventory{}
		if err := found.scan(map[string]string{"fixture.go": "package example\n" + tc.body, "part.go": `package example; const part="captain-"`}); err != nil {
			t.Fatal(err)
		}
		var n int
		for site, v := range found {
			if site.kind == tc.kind && site.value == tc.value {
				n += v
			}
		}
		if n != tc.count || tc.count == 0 && len(found) > 0 {
			t.Errorf("%s findings %v", tc.body, found)
		}
	}
	src, err := os.ReadFile(filepath.Join(pkgSrcDir, "captain_request_client.go"))
	if err != nil {
		t.Fatal(err)
	}
	scan := func(s string) crInventory {
		inv := crInventory{}
		if err := inv.scan(map[string]string{client: s}); err != nil {
			t.Fatal(err)
		}
		return inv
	}
	base := scan(string(src))
	const item = `captainRequestPath+"/"+in.ID`
	extended := scan(strings.Replace(string(src), item, item+`+"/"+"answer"`, 1))
	appended := crSite{client, "*apiClient.captainRequest", "appended", "answer"}
	if extended[appended] != 1 {
		t.Error("missed bare answer appended to the existing item path")
	}
	delete(extended, appended)
	if !maps.Equal(base, extended) {
		t.Error("bare answer fixture changed other route pins")
	}
	for _, suffix := range []string{"/answer", "/dismiss", "/answer?", "/dismiss?repository=", "%s/answer?%s", "/dismiss/more", "/answer%s", "/dismiss#section"} {
		delta := scan(strings.Replace(string(src), `"/withdraw"`, strconv.Quote(suffix), 1))
		extra := crSite{client, "*apiClient.captainRequest", "literal", suffix}
		if delta[extra] != 1 {
			t.Errorf("withdraw substitution %s missed", suffix)
		}
		delete(delta, extra)
		if !maps.Equal(base, delta) {
			t.Error("unexpected inventory change")
		}
	}
}
