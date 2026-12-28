package receiptcutover

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// Walk source, including files excluded by the host's build tags. The private
// attempt and session types keep implementations of the trust contracts local.
func scanCutoverBoundary(tree fs.FS) (map[string]bool, error) {
	cutoverImport := reflect.TypeFor[driver]().PkgPath()
	seen := make(map[string]bool)
	err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", "testdata", "fixtures":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(tree, name)
		if err != nil {
			return err
		}
		local := path.Dir(name) == "internal/receiptcutover"
		mode := parser.SkipObjectResolution
		if !local {
			mode |= parser.ImportsOnly
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, mode)
		if err != nil {
			return err
		}
		seen[name] = true
		for _, spec := range file.Imports {
			pkg, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if pkg == cutoverImport {
				return fmt.Errorf("%s: production import of receiptcutover", name)
			}
		}
		if local {
			if err := checkCutoverDeclarations(file); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
	return seen, err
}

func checkCutoverDeclarations(file *ast.File) error {
	for _, decl := range file.Decls {
		fn, isFunc := decl.(*ast.FuncDecl)
		if isFunc {
			if fn.Name.Name == "init" {
				return errors.New("automatic init")
			}
			for _, contract := range []reflect.Type{reflect.TypeFor[deploymentAuthority](), reflect.TypeFor[ownerVerifier]()} {
				if _, required := contract.MethodByName(fn.Name.Name); required && fn.Recv != nil {
					return fmt.Errorf("production trust method %s", fn.Name)
				}
			}
		}
		for node := range ast.Preorder(decl) {
			switch n := node.(type) {
			case *ast.CallExpr:
				// Static data and error sentinels are the only initializers.
				if !isFunc && types.ExprString(n.Fun) != "errors.New" {
					return errors.New("automatic initializer call")
				}
			case *ast.SelectorExpr:
				if n.Sel.Name == "run" {
					return errors.New("production driver reference")
				}
			}
		}
	}
	return nil
}

func TestCutoverBoundary(t *testing.T) {
	t.Run("backend", func(t *testing.T) {
		t.Chdir(t.TempDir())
		seen, err := scanCutoverBoundary(os.DirFS(filepath.Join(pkgSrcDir, "..", "..")))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"cmd/fishhawkd/serve.go", "cmd/fishhawkd/migrate.go", "cmd/fishhawk-mcp/main.go",
			"internal/server/server.go", "internal/mcpserver/server.go", "internal/postgres/migrate.go",
			"internal/receiptcutover/driver.go", "internal/receiptcutover/attempt.go",
		} {
			if !seen[name] {
				t.Errorf("boundary scan missed %s", name)
			}
		}
	})

	const cutoverImport = "github.com/kuhlman-labs/fishhawk/backend/internal/receiptcutover"
	const local = "internal/receiptcutover/probe.go"
	for _, tc := range []struct{ name, file, src, want string }{
		{"import", "internal/other/a.go", "import \"" + cutoverImport + "\"", "production import of receiptcutover"},
		{"side-effect", "cmd/other/a.go", "import _ `" + cutoverImport + "`", "production import of receiptcutover"},
		{"alias", "internal/server/b.go", "import alias \"" + cutoverImport + "\"", "production import of receiptcutover"},
		{"init", local, "func init() {}", "automatic init"},
		{"initializer", local, "var _ = start()", "automatic initializer call"},
		{"driver", local, "func start() { d.run() }", "production driver reference"},
		{"claim", local, "func (a authority) Claim() {}", "production trust method Claim"},
		{"recheck", local, "func (a authority) Recheck() {}", "production trust method Recheck"},
		{"history", local, "func (o owner) History() {}", "production trust method History"},
		{"service", local, "func (o owner) VerifyService() {}", "production trust method VerifyService"},
		{"parse", "broken.go", "import (", "expected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := scanCutoverBoundary(fstest.MapFS{tc.file: {Data: []byte("package probe\n" + tc.src)}})
			if err == nil || !strings.Contains(err.Error(), tc.file+":") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("scan returned %v, want %s in %s", err, tc.want, tc.file)
			}
		})
	}
	t.Run("excluded", func(t *testing.T) {
		tree := fstest.MapFS{"a_test.go": {}, "testdata/a.go": {}, "fixtures/b.go": {}, "vendor/c.go": {}}
		if _, err := scanCutoverBoundary(tree); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("walk", func(t *testing.T) {
		if _, err := scanCutoverBoundary(os.DirFS(filepath.Join(t.TempDir(), "missing"))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("scan returned %v, want missing source directory", err)
		}
	})
	t.Run("read", func(t *testing.T) {
		tree := fstest.MapFS{"broken.go": {Mode: fs.ModeSymlink, Data: []byte("missing")}}
		if _, err := scanCutoverBoundary(tree); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("scan returned %v, want unreadable source file", err)
		}
	})
}
