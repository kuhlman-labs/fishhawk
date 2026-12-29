package receiptcutover

import (
	"bytes"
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
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

const cutoverDir = "internal/receiptcutover"

type cutoverScan struct {
	seen    map[string]bool
	entries map[string]int
}

func observerFiles() []string {
	return []string{"observer.go", "observer_binding.go", "observer_time.go",
		"observer_session.go", "observer_locks.go", "observer_readback.go"}
}

func (s cutoverScan) checkInventory() error {
	for entry, count := range s.entries {
		if count != 1 {
			return fmt.Errorf("found %d declarations of %s", count, entry)
		}
	}
	for _, name := range observerFiles() {
		if !s.seen[cutoverDir+"/"+name] {
			return fmt.Errorf("boundary scan missed %s", name)
		}
	}
	return nil
}

// Match identifiers, including captures and method expressions. Exempt
// only the actual declaration node, never its signature or body.
func (s cutoverScan) checkObserver(name string, file *ast.File) error {
	allowed := path.Dir(name) == cutoverDir && slices.Contains(observerFiles(), path.Base(name))
	definitions := make(map[*ast.Ident]bool)
	if allowed {
		for _, decl := range file.Decls {
			var names []*ast.Ident
			switch d := decl.(type) {
			case *ast.FuncDecl:
				names = append(names, d.Name)
				if name == cutoverDir+"/observer.go" && d.Recv == nil {
					definitions[d.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch v := spec.(type) {
					case *ast.TypeSpec:
						names = append(names, v.Name)
					case *ast.ValueSpec:
						names = append(names, v.Names...)
					}
				}
			}
			for _, id := range names {
				if _, entry := s.entries[id.Name]; !entry && !strings.HasPrefix(id.Name, "receiptObs") {
					return fmt.Errorf("unprefixed observer declaration %s", id)
				}
			}
		}
	}
	for node := range ast.Preorder(file) {
		id, ok := node.(*ast.Ident)
		if !ok {
			continue
		}
		if _, entry := s.entries[id.Name]; entry {
			if !definitions[id] {
				return fmt.Errorf("production observer reference %s", id)
			}
			s.entries[id.Name]++
		}
		if !allowed && strings.HasPrefix(id.Name, "receiptObs") {
			return fmt.Errorf("observer helper outside observer files: %s", id)
		}
	}
	return nil
}

// Walk source, including files excluded by the host's build tags. The private
// attempt and session types keep implementations of the trust contracts local.
func scanCutoverBoundary(tree fs.FS) (cutoverScan, error) {
	cutoverImport := reflect.TypeFor[driver]().PkgPath()
	scan := cutoverScan{make(map[string]bool), map[string]int{
		"openReceiptObserver": 0, "sampleReceiptObserver": 0,
		"finishReceiptObserver": 0, "closeReceiptObserver": 0,
	}}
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
		local := path.Dir(name) == cutoverDir
		mode := parser.SkipObjectResolution
		// Outside the package, parse bodies only when they could
		// contain a protected identifier. Build constraints never apply.
		if !local && !bytes.Contains(src, []byte("ReceiptObserver")) && !bytes.Contains(src, []byte("receiptObs")) {
			mode |= parser.ImportsOnly
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, mode)
		if err != nil {
			return err
		}
		scan.seen[name] = true
		for _, spec := range file.Imports {
			pkg, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if pkg == cutoverImport {
				return fmt.Errorf("%s: production import of receiptcutover", name)
			}
		}
		if err := scan.checkObserver(name, file); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if local {
			if err := checkCutoverDeclarations(file); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
	return scan, err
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
		scan, err := scanCutoverBoundary(os.DirFS(filepath.Join(pkgSrcDir, "..", "..")))
		if err != nil {
			t.Fatal(err)
		}
		if err := scan.checkInventory(); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"cmd/fishhawkd/serve.go", "cmd/fishhawkd/migrate.go", "cmd/fishhawk-mcp/main.go",
			"internal/server/server.go", "internal/mcpserver/server.go", "internal/postgres/migrate.go",
			"internal/receiptcutover/driver.go", "internal/receiptcutover/attempt.go",
		} {
			if !scan.seen[name] {
				t.Errorf("boundary scan missed %s", name)
			}
		}
	})

	t.Run("observer", testObserverBoundary)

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

func testObserverBoundary(t *testing.T) {
	const dir = "internal/receiptcutover/"
	const header = "//go:build never\n\npackage receiptcutover\n"
	reject := func(t *testing.T, file, body, want string) {
		t.Helper()
		_, err := scanCutoverBoundary(fstest.MapFS{dir + file: {Data: []byte(header + body)}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s %q: scan returned %v, want %s", file, body, err, want)
		}
	}
	entries := []string{"openReceiptObserver", "sampleReceiptObserver", "finishReceiptObserver", "closeReceiptObserver"}
	tree := fstest.MapFS{}
	for _, name := range []string{"observer.go", "observer_binding.go", "observer_time.go", "observer_session.go", "observer_locks.go", "observer_readback.go"} {
		tree[dir+name] = &fstest.MapFile{Data: []byte(header + "func receiptObsHelper() { receiptObsOther() }\n")}
	}
	tree[dir+"driver.go"] = &fstest.MapFile{Data: []byte(header + "func unchanged() { s.open(); s.close() }")}
	for _, name := range entries {
		def := "func " + name + "() {}"
		tree[dir+"observer.go"].Data = append(tree[dir+"observer.go"].Data, def+"\n"...)
		t.Run(name, func(t *testing.T) {
			want := "production observer reference " + name
			for _, expr := range []string{name + "()", name, "x." + name + "()", "x." + name, "T." + name, "(*T)." + name} {
				t.Run(expr, func(t *testing.T) {
					reject(t, "driver.go", "func f(){ _ = "+expr+" }", want)
				})
			}
			reject(t, "observer.go", "func "+name+"(){ "+name+"() }", want)
			reject(t, "observer.go", "func (x T) "+name+"() {}", want)
			reject(t, "observer_time.go", def, want)
		})
	}
	for _, src := range []string{
		"func wrapper() { receiptObsHelper() }",
		"func (o *receiptObserver) wrapper() { o.receiptObsCheck() }",
		"type wrapper = receiptObserver",
		"var receiptObsOK, wrapper int",
		"const wrapper = 1",
	} {
		reject(t, "observer.go", src, "unprefixed observer declaration wrapper")
	}
	for _, src := range []string{"func receiptObsHelper() {}", "func f(){ _ = x.receiptObsHelper }"} {
		reject(t, "driver.go", src, "observer helper outside observer files")
	}
	for _, file := range []string{"observer.go", "internal/other/observer.go"} {
		for _, src := range []string{"func openReceiptObserver() {}", "func f(){ _ = receiptObsOther }"} {
			_, err := scanCutoverBoundary(fstest.MapFS{file: {Data: []byte(header + src)}})
			if err == nil || !strings.Contains(err.Error(), ": production observer reference") && !strings.Contains(err.Error(), ": observer helper outside") {
				t.Errorf("admitted %s source %q: %v", file, src, err)
			}
		}
	}
	scan, err := scanCutoverBoundary(tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := scan.checkInventory(); err != nil {
		t.Fatal(err)
	}
	for _, name := range entries {
		for _, count := range []int{0, 2} {
			scan.entries[name] = count
			if err := scan.checkInventory(); err == nil {
				t.Errorf("accepted %d declarations of %s", count, name)
			}
		}
		scan.entries[name] = 1
	}
	for name := range tree {
		if name == dir+"driver.go" {
			continue
		}
		delete(scan.seen, name)
		if err := scan.checkInventory(); err == nil {
			t.Errorf("accepted missing %s", name)
		}
		scan.seen[name] = true
	}
}
