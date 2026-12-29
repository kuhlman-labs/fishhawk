package run

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/testanchor"
)

const (
	receiptLockSource = "backend/internal/run/receipt_locks.go"
	receiptLockRemedy = "WithReceiptLocks encoding needs a Captain-ratified ADR first. The first writer must name that ADR and remove this guard in the same change."
)

type receiptLockScan struct {
	files        map[string]int
	declarations int
	findings     []string
}

func TestReceiptLockDormant(t *testing.T) {
	scan, err := scanReceiptLocks(gateRepoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("non-test files by module %v, declarations %d", scan.files, scan.declarations)
	for _, finding := range scan.findings {
		t.Error(finding)
	}
}

// Parse the workspace independent of build selection, including generated
// db files. Attribute nested workspace modules to their own use entry.
func scanReceiptLocks(root string) (receiptLockScan, error) {
	scan := receiptLockScan{files: make(map[string]int)}
	modules, err := testanchor.Modules(root)
	if err != nil {
		return scan, err
	}
	moduleDir := func(mod string) string {
		if filepath.IsAbs(mod) {
			return mod
		}
		return filepath.Join(root, mod)
	}
	dirs := make(map[string]bool)
	for _, mod := range modules {
		dirs[moduleDir(mod)] = true
	}
	for _, mod := range modules {
		dir := moduleDir(mod)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			base := d.Name()
			if d.IsDir() {
				if path != dir && (dirs[path] || base == "testdata" || base == "vendor" || base == "node_modules" || base == ".git") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return fmt.Errorf("parse %s: %w", rel, err)
			}
			scan.files[mod]++
			scan.inspect(filepath.ToSlash(rel), fset, file)
			return nil
		})
		if err != nil {
			return scan, fmt.Errorf("scan module %s: %w", mod, err)
		}
		if scan.files[mod] == 0 {
			return scan, fmt.Errorf("module %s scanned zero non-test Go files", mod)
		}
	}
	if scan.declarations != 1 {
		return scan, fmt.Errorf("%s: found %d WithReceiptLocks declarations, want one", receiptLockSource, scan.declarations)
	}
	return scan, nil
}

func (scan *receiptLockScan) inspect(rel string, fset *token.FileSet, file *ast.File) {
	local := filepath.ToSlash(filepath.Dir(rel)) == "backend/internal/run" && file.Name.Name == "run"
	private := local && rel != receiptLockSource && rel != "backend/internal/run/receipt_lock_keys.go"
	names := make(map[string]bool)
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != runPkgPath {
			continue
		}
		if imp.Name == nil {
			names["run"] = true
		} else if imp.Name.Name != "_" {
			names[imp.Name.Name] = true
		}
	}
	if !local && len(names) == 0 {
		return
	}

	// Inspect references, including values that escape without a call.
	// Exempt only the declaration's name, never the body or its siblings.
	ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		parent := stack[len(stack)-1]
		sel, selector := parent.(*ast.SelectorExpr)
		qualified := selector && sel.Sel == id
		switch id.Name {
		case "WithReceiptLocks":
			if fn, ok := parent.(*ast.FuncDecl); ok && fn.Name == id && fn.Recv == nil && local && rel == receiptLockSource {
				scan.declarations++
				return true
			}
			if qualified {
				pkg, ok := ast.Unparen(sel.X).(*ast.Ident)
				if !ok || !names[pkg.Name] {
					return true
				}
			} else if !local && !names["."] {
				return true
			}
		case "prepareReceiptLocks", "executeReceiptLocks", "tryReceiptLock":
			if !private || qualified {
				return true
			}
		default:
			return true
		}
		line := fset.PositionFor(id.Pos(), false).Line
		scan.findings = append(scan.findings, fmt.Sprintf("%s:%d: %s: %s", rel, line, id.Name, receiptLockRemedy))
		return true
	})
}

func TestReceiptLockDormantFixtures(t *testing.T) {
	const work = "go 1.27.0\nuse (\n ./backend\n)\nuse ./other\n"
	const decl = "package run\nfunc WithReceiptLocks() {}\n"
	const sibling = "backend/internal/run/writer.go"
	const external = "other/db/tagged.go"
	const imported = "package db\nimport \"" + runPkgPath + "\"\n"
	write := func(t *testing.T, root, path, data string) {
		t.Helper()
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func(t *testing.T) string {
		root := t.TempDir()
		write(t, root, "go.work", work)
		write(t, root, receiptLockSource, decl)
		write(t, root, sibling, "package run\n// WithReceiptLocks\nconst s = \"WithReceiptLocks\"\n")
		write(t, root, "backend/internal/run/writer_test.go", "package run\nvar f = WithReceiptLocks")
		write(t, root, external, "package db\nfunc WithReceiptLocks() {}\nvar f = WithReceiptLocks")
		write(t, root, "other/testdata/fixture.go", "invalid")
		return root
	}
	t.Run("clean", func(t *testing.T) {
		scan, err := scanReceiptLocks(fixture(t))
		if err != nil || len(scan.findings) != 0 || scan.files["backend"] != 2 || scan.files["other"] != 1 || scan.declarations != 1 {
			t.Fatalf("scan %+v, error %v", scan, err)
		}
	})
	for _, tc := range []struct {
		name, path, src string
		line            int
		symbol          string
	}{
		{"direct", external, imported + "func f(){run.WithReceiptLocks()}", 3, "WithReceiptLocks"},
		{"argument", external, imported + "func f(){pass(run.WithReceiptLocks)}", 3, "WithReceiptLocks"},
		{"alias", external, imported + "var f = run.WithReceiptLocks\nfunc g(){f()}", 3, "WithReceiptLocks"},
		{"renamed", external, "//go:build future\n\n// Code generated by fixture. DO NOT EDIT.\npackage db\nimport r \"" + runPkgPath + "\"\nvar f = r.WithReceiptLocks", 6, "WithReceiptLocks"},
		{"wrapper", external, imported + "func wrap(){\nrun.WithReceiptLocks()\n}", 4, "WithReceiptLocks"},
		{"dot", external, "package db\nimport . \"" + runPkgPath + "\"\nvar f = WithReceiptLocks", 3, "WithReceiptLocks"},
		{"recursive", receiptLockSource, "package run\nfunc WithReceiptLocks(){WithReceiptLocks()}", 2, "WithReceiptLocks"},
		{"same-file", receiptLockSource, decl + "var f = WithReceiptLocks", 3, "WithReceiptLocks"},
		{"sibling", sibling, "package run\nvar f = WithReceiptLocks", 2, "WithReceiptLocks"},
		{"method", receiptLockSource, decl + "func (x T) WithReceiptLocks(){}", 3, "WithReceiptLocks"},
		{"prepare", sibling, "package run\nvar f = prepareReceiptLocks", 2, "prepareReceiptLocks"},
		{"execute", sibling, "package run\nvar f = executeReceiptLocks", 2, "executeReceiptLocks"},
		{"try", sibling, "package run\nvar f = tryReceiptLock", 2, "tryReceiptLock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fixture(t)
			write(t, root, tc.path, tc.src)
			scan, err := scanReceiptLocks(root)
			want := fmt.Sprintf("%s:%d: %s: WithReceiptLocks encoding needs a Captain-ratified ADR first. The first writer must name that ADR and remove this guard in the same change.", tc.path, tc.line, tc.symbol)
			if err != nil || !slices.Equal(scan.findings, []string{want}) {
				t.Fatalf("findings %v, err %v, want [%s]", scan.findings, err, want)
			}
		})
	}
	for _, tc := range []struct{ name, path, src, want string }{
		{"no-modules", "go.work", "go 1.27.0", "no `use` modules"},
		{"missing", "go.work", work + "use ./missing", "not an existing directory"},
		{"empty", "go.work", work + "use ./empty", "module empty scanned zero"},
		{"parse", external, "invalid", external},
		{"read", external, "", external},
		{"no-declaration", receiptLockSource, "package run", "found 0"},
		{"duplicate", receiptLockSource, decl + "func WithReceiptLocks(){}", "found 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fixture(t)
			write(t, root, "empty/only_test.go", "package empty")
			// Skipping a bad file must not trip the separate empty-module check.
			write(t, root, "other/valid.go", "package other")
			if tc.name == "read" {
				// A dangling link fails even when running as root.
				if err := os.Remove(filepath.Join(root, external)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", filepath.Join(root, external)); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, root, tc.path, tc.src)
			}
			if _, err := scanReceiptLocks(root); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}
