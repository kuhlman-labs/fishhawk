package main

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestTokenMigrateRuleFiles pins RULES in the token-migrate skill's script to
// the code (#6679). The script calls a build's promotion rules equal to a
// commit's when these files are equal, so a rule that moves to another file
// must fail here first. Then update RULES, this test and
// scripts/test-token-migrate together.
func TestTokenMigrateRuleFiles(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(cwd, "..", "..", "..")
	const (
		command  = "backend/cmd/fishhawkd/token.go"
		migrate  = "backend/internal/tokenmigrate/tokenmigrate.go"
		hostRule = "backend/internal/hostdispatcher/subject.go"
		seatRule = "backend/internal/watchseat/watchseat.go"
		module   = "github.com/kuhlman-labs/fishhawk/"
	)

	script, err := os.ReadFile(filepath.Join(root, ".agents/skills/token-migrate/token-migrate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(script), "\nRULES=\"")
	list, _, _ := strings.Cut(rest, "\"\n")
	if got, want := strings.Fields(list), []string{command, migrate, hostRule, seatRule}; !slices.Equal(got, want) {
		t.Errorf("RULES = %q, want %q", got, want)
	}

	fset := token.NewFileSet()
	parse := func(rel string) *ast.File {
		f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	sources := func(dir string) (out []string) {
		all, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range all {
			if !strings.HasSuffix(p, "_test.go") {
				out = append(out, dir+"/"+filepath.Base(p))
			}
		}
		return out
	}
	render := func(n ast.Node) string {
		var b strings.Builder
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}

	// The migration is one file and takes only IsSubject from elsewhere.
	if got := sources(filepath.Dir(migrate)); !slices.Equal(got, []string{migrate}) {
		t.Errorf("tokenmigrate sources = %q", got)
	}
	mf := parse(migrate)
	var internal []string
	for _, imp := range mf.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if rel, ok := strings.CutPrefix(path, module); ok {
			internal = append(internal, rel)
		}
	}
	if want := []string{filepath.Dir(hostRule), filepath.Dir(seatRule)}; !slices.Equal(internal, want) {
		t.Errorf("tokenmigrate imports %q, want %q", internal, want)
	}
	ast.Inspect(mf, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "hostdispatcher" || x.Name == "watchseat") && sel.Sel.Name != "IsSubject" {
				t.Errorf("tokenmigrate uses %s.%s", x.Name, sel.Sel.Name)
			}
		}
		return true
	})

	// Each subject rule is a prefix match on a literal in the listed file.
	for _, rel := range []string{hostRule, seatRule} {
		var body, prefix string
		for _, d := range parse(rel).Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "IsSubject" {
					body = render(d.Body)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if v, ok := s.(*ast.ValueSpec); ok && len(v.Values) == 1 && v.Names[0].Name == "SubjectPrefix" {
						if _, ok := v.Values[0].(*ast.BasicLit); ok {
							prefix = render(v.Values[0])
						}
					}
				}
			}
		}
		if body != "{ return strings.HasPrefix(subject, SubjectPrefix) }" || prefix == "" {
			t.Errorf("%s: IsSubject = %q, SubjectPrefix literal = %q", rel, body, prefix)
		}
	}

	// The target set is a list of literals in token.go, passed on unchanged and
	// assigned nowhere else.
	defined, calls := 0, 0
	for _, rel := range sources(filepath.Dir(command)) {
		ast.Inspect(parse(rel), func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				if n.Names[0].Name != "operatorDefaultScopes" {
					return true
				}
				defined++
				lit, ok := n.Values[0].(*ast.CompositeLit)
				if !ok || rel != command {
					t.Errorf("operatorDefaultScopes in %s is not the literal in %s", rel, command)
					return true
				}
				for _, e := range lit.Elts {
					if _, ok := e.(*ast.BasicLit); !ok {
						t.Errorf("operatorDefaultScopes holds %s, not a literal", render(e))
					}
				}
			case *ast.AssignStmt:
				for _, l := range n.Lhs {
					if strings.HasPrefix(render(l), "operatorDefaultScopes") {
						t.Errorf("%s assigns operatorDefaultScopes", rel)
					}
				}
			case *ast.CallExpr:
				if render(n.Fun) == "tokenmigrate.MigrateScopes" {
					calls++
					if len(n.Args) != 5 || render(n.Args[2]) != "operatorDefaultScopes" {
						t.Errorf("%s: %s", rel, render(n))
					}
				}
			}
			return true
		})
	}
	if defined != 1 || calls != 1 {
		t.Errorf("operatorDefaultScopes defined %d times, MigrateScopes called %d times; want 1 and 1", defined, calls)
	}
}
