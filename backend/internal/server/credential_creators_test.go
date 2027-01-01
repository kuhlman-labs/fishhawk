package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// credentialCreators lists every function outside the storage packages that
// creates a stored credential, itself or through a function it calls, with the
// rule that decides who may. A new one fails TestCredentialCreators until
// somebody adds its rule here. Forge tokens that the server only passes on
// (the run's installation token) are not stored and so not listed.
var credentialCreators = map[string]string{
	"internal/server.Server.handleCreateToken":            "browser session: admin (requireCredentialRole); bearer: its own scopes",
	"internal/server.Server.handleTokenLoginMint":         "forge permission on the operator repository, and only active admin entries (requireLoginRole)",
	"internal/server.Server.handleOAuthConsent":           "browser session: admin, read in the writing transaction (ApproveAsAdmin)",
	"internal/server.Server.handleOAuthToken":             "through the two below",
	"internal/server.Server.tokenAuthorizationCode":       "the approving entry is unchanged and still admin (requireConsentRole)",
	"internal/server.Server.tokenRefresh":                 "the approving entry is unchanged and still admin (requireConsentRole)",
	"internal/server.Server.handleAttachFirstOfficerSeat": "the sitting captain; without one a browser session needs admin (requireSeatRole)",
	"internal/server.Server.handleAttachWatchSeat":        "the sitting captain with their own bearer; browser sessions are refused",
	"internal/server.Server.handleIssueMCPToken":          "adminWrite on the run, and the run's signing key",
	"internal/server.Server.handleIssueSigningKey":        "adminWrite on the run, direct requests from the server's own machine",
	"internal/server.Server.handleGitHubCallback":         "through handleForgeCallback",
	"internal/server.Server.handleGitLabCallback":         "through handleForgeCallback",
	"internal/server.Server.handleForgeCallback":          "sign-in: workspace admission",
	"cmd/fishhawkd.main":                                  "through runTokenIssue",
	"cmd/fishhawkd.run":                                   "through runTokenIssue",
	"cmd/fishhawkd.runToken":                              "through runTokenIssue",
	"cmd/fishhawkd.runTokenIssue":                         "operator with database access",

	// An Ed25519 key that signs the result of one job. Only an API token with
	// attest:specialist-jobs gets one (attesterFor): no browser session, no
	// agent. It does less than that token, which is needed with it to post the
	// result. It ends five minutes after that token's last heartbeat
	// (specialistjob.AttestationTTL).
	"internal/server.Server.handleAdmitSpecialistJob": "API token with attest:specialist-jobs (attesterFor)",
	"internal/specialistjob.Store.AdmitJob":           "through handleAdmitSpecialistJob",
	"internal/specialistjob.Store.admitTx":            "through handleAdmitSpecialistJob",
}

// Tables holding a credential are recognized by the column that verifies it.
// specialist_jobs is one of them, but gets its key by UPDATE: see keyUpdate.
var (
	createTable     = regexp.MustCompile(`(?is)CREATE TABLE (?:IF NOT EXISTS )?(?:public\.)?(\w+)\s*\((.*?)\n\);`)
	credentialField = regexp.MustCompile(`(?im)^\s*(?:(?:token|code|secret|key|password)_hash|public_key)\s`)
	insertInto      = regexp.MustCompile(`(?i)INSERT INTO (?:public\.)?(\w+)`)
	keyUpdate       = regexp.MustCompile(`(?i)\w*(?:(?:token|code|secret|key|password)_hash|public_key)\s*=\s*\$`)
	queryName       = regexp.MustCompile(`(?m)^-- name: (\w+) `)
)

func creates(sql string, tables map[string]bool) bool {
	for _, m := range insertInto.FindAllStringSubmatch(sql, -1) {
		if tables[m[1]] {
			return true
		}
	}
	// Setting a key to a parameter creates one; WHERE token_hash = $1 reads.
	_, set, ok := strings.Cut(sql, "SET")
	set, _, _ = strings.Cut(set, "WHERE")
	return ok && keyUpdate.MatchString(set)
}

// findCredentialCreators works on names, without types. A same-named function
// can therefore add a caller to decide on, never hide one. It can't see a
// method passed as a value, except from a configured store (s.cfg.X.Issue).
func findCredentialCreators(t *testing.T, files map[string]string) (found, tables map[string]bool) {
	t.Helper()
	type function struct {
		pkg, name, id string
		uses          map[string]bool
	}
	found, tables = map[string]bool{}, map[string]bool{}
	for name, src := range files {
		if strings.HasSuffix(name, ".up.sql") {
			for _, m := range createTable.FindAllStringSubmatch(src, -1) {
				if credentialField.MatchString(m[2]) {
					tables[m[1]] = true
				}
			}
		}
	}
	// Per storage package: the queries that insert a credential, then every
	// function of that package that reaches one.
	storage := map[string]map[string]bool{}
	var functions []function
	for name, src := range files {
		pkg := path.Dir(name)
		switch {
		case strings.HasSuffix(name, "queries.sql"):
			queries := queryName.FindAllStringSubmatchIndex(src, -1)
			for i, q := range queries {
				end := len(src)
				if i+1 < len(queries) {
					end = queries[i+1][0]
				}
				if creates(src[q[1]:end], tables) {
					if storage[pkg] == nil {
						storage[pkg] = map[string]bool{}
					}
					storage[pkg][src[q[2]:q[3]]] = true
				}
			}
		case strings.HasSuffix(name, ".go") && path.Base(pkg) != "db":
			file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range file.Decls {
				f := function{pkg: pkg, uses: map[string]bool{}}
				switch d := d.(type) {
				case *ast.FuncDecl:
					f.name, f.id = d.Name.Name, pkg+"."+d.Name.Name
					if d.Recv != nil {
						recv := d.Recv.List[0].Type
						if star, ok := recv.(*ast.StarExpr); ok {
							recv = star.X
						}
						if name, ok := recv.(*ast.Ident); ok {
							f.id = pkg + "." + name.Name + "." + f.name
						}
					}
				case *ast.GenDecl:
					if d.Tok != token.VAR {
						continue
					}
					f.name = d.Specs[0].(*ast.ValueSpec).Names[0].Name
					f.id = pkg + "." + f.name
				default:
					continue
				}
				called := map[ast.Expr]bool{}
				ast.Inspect(d, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						called[n.Fun] = true
						// A creator takes at least a context or a request.
						if callee, ok := n.Fun.(*ast.Ident); ok && len(n.Args) > 0 {
							f.uses[callee.Name] = true
						} else if callee, ok := n.Fun.(*ast.SelectorExpr); ok && len(n.Args) > 0 {
							f.uses[callee.Sel.Name] = true
						}
					case *ast.SelectorExpr:
						// A method taken as a value from a configured store:
						// s.cfg.APITokenRepo.Issue. Other fields of the same
						// name, such as event.Issue, would only add noise.
						if store, ok := n.X.(*ast.SelectorExpr); ok && !called[n] {
							if cfg, ok := store.X.(*ast.SelectorExpr); ok && cfg.Sel.Name == "cfg" {
								f.uses[n.Sel.Name] = true
							}
						}
					case *ast.BasicLit:
						// A statement written in Go instead of queries.sql.
						if creates(n.Value, tables) {
							found[f.id] = true
						}
					}
					return true
				})
				functions = append(functions, f)
			}
		}
	}
	// reached: names per package through which a credential is created.
	reached := map[string]map[string]bool{}
	for pkg, names := range storage {
		reached[pkg] = maps.Clone(names)
	}
	for _, f := range functions {
		if found[f.id] {
			if reached[f.pkg] == nil {
				reached[f.pkg] = map[string]bool{}
			}
			reached[f.pkg][f.name] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, f := range functions {
			if found[f.id] || storage[f.pkg][f.name] {
				continue
			}
			for pkg, names := range reached {
				for name := range f.uses {
					if !names[name] || pkg == f.pkg && name == f.name || pkg != f.pkg && !ast.IsExported(name) {
						continue
					}
					if storage[f.pkg] != nil && pkg == f.pkg {
						storage[f.pkg][f.name] = true
					} else {
						found[f.id] = true
					}
					if reached[f.pkg] == nil {
						reached[f.pkg] = map[string]bool{}
					}
					reached[f.pkg][f.name], changed = true, true
				}
			}
		}
	}
	return found, tables
}

func TestCredentialCreators(t *testing.T) {
	root := filepath.Join("..", "..")
	files := map[string]string{}
	if err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".sql") && !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		files[filepath.ToSlash(rel)] = string(src)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	found, tables := findCredentialCreators(t, files)
	for _, want := range []string{"api_tokens", "mcp_tokens", "sessions", "signing_keys", "oauth_authorization_codes", "oauth_access_tokens", "oauth_refresh_tokens"} {
		if !tables[want] {
			t.Errorf("credential table %s wasn't recognized, got %v", want, slices.Sorted(maps.Keys(tables)))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if credentialCreators[name] == "" {
			t.Errorf("%s creates a credential without a decision who may: give it a rule and list it in credentialCreators", name)
		}
	}
	for name := range credentialCreators {
		if !found[name] {
			t.Errorf("%s no longer creates a credential: remove it from credentialCreators", name)
		}
	}
}

// Each way to add a creator is found, and reading a credential is not one.
func TestFindCredentialCreators(t *testing.T) {
	files := map[string]string{
		"db/1.up.sql": "CREATE TABLE api_tokens (\n  id UUID,\n  token_hash TEXT NOT NULL\n);\nCREATE TABLE notes (\n  id UUID\n);",
		"internal/tok/queries.sql": "-- name: CreateToken :one\nWITH n AS (INSERT INTO notes VALUES ($1)) INSERT INTO api_tokens VALUES ($1);\n" +
			"-- name: GetToken :one\nSELECT * FROM api_tokens WHERE token_hash = $1;\n-- name: Touch :exec\nUPDATE api_tokens SET used_at = now() WHERE token_hash = $1;",
		"internal/tok/repo.go": "package tok\nfunc (r *Repo) Issue(c ctx) { r.q.CreateToken(c) }\nfunc (r *Repo) Find(c ctx) { r.q.GetToken(c); r.q.Touch(c) }",
		"internal/helper/h.go": "package helper\nfunc Make(c ctx) { repo.Issue(c) }",
		"internal/server/a.go": "package server\n" +
			"func (s *Server) direct(c ctx) { s.cfg.Repo.Issue(c) }\n" +
			"func (s *Server) throughHelper(c ctx) { helper.Make(c) }\n" +
			"func (s *Server) throughMethod(c ctx) { s.direct(c) }\n" +
			"func (s *Server) asValue(c ctx) { issue := s.cfg.Repo.Issue; issue(c) }\n" +
			"func (s *Server) Issue(c ctx) { s.cfg.Repo.Issue(c) }\n" +
			"var inVariable = func(c ctx) { repo.Issue(c) }\n" +
			"func (a *A) same(c ctx) { repo.Issue(c) }\nfunc (b *B) same(c ctx) { repo.Issue(c) }\n" +
			"func insert(c ctx) { db.Exec(c, `INSERT INTO api_tokens VALUES ($1)`) }\n" +
			"func setKey(c ctx) { db.Exec(c, `UPDATE jobs SET state = 'on', result_public_key = $2 WHERE id = $1`) }\n" +
			"func reads(c ctx) { repo.Find(c); repo.Revoke(c); db.Exec(c, `UPDATE jobs SET state = $2 WHERE public_key = $1`) }\n" +
			"func event(e Event) { use(e.Issue) }",
	}
	found, _ := findCredentialCreators(t, files)
	want := []string{"internal/helper.Make", "internal/server.A.same", "internal/server.B.same", "internal/server.Server.Issue", "internal/server.Server.asValue",
		"internal/server.Server.direct", "internal/server.Server.throughHelper", "internal/server.Server.throughMethod",
		"internal/server.inVariable", "internal/server.insert", "internal/server.setKey"}
	if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, want) {
		t.Errorf("found\n%v\nwant\n%v", got, want)
	}
}
