package main

import (
	"bytes"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// credentialEnvRE matches the names of variables that hold a credential, or an
// account email used with one. Extend it for a name that ends differently.
// Lifetimes (_TOKEN_TTL), endpoints (_TOKEN_URL) and file paths (_KEY_FILE) end
// differently and do not match.
var credentialEnvRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*(SECRETS?|TOKENS?|KEYS?|PASSWORD|PASSPHRASE|CREDENTIALS?|PAT|PEM|EMAIL|DSN|DATABASE_URL)$`)

const credentialMarker = "flag-default-marker"

// sourceNames reads this package's non-test sources. It returns every
// credential variable named in a string literal, and the name given to every
// flag.NewFlagSet call, so a new variable or subcommand is covered without an
// edit here.
func sourceNames(t *testing.T) (envs, flagSets map[string]bool) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	envs, flagSets = map[string]bool{}, map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if s, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING && credentialEnvRE.MatchString(s) {
					envs[s] = true
				}
			case *ast.CallExpr:
				sel, ok := n.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "NewFlagSet" || len(n.Args) == 0 {
					return true
				}
				arg := n.Args[0]
				if bin, ok := arg.(*ast.BinaryExpr); ok { // "name " + mode
					arg = bin.X
				}
				lit, ok := arg.(*ast.BasicLit)
				if !ok {
					t.Errorf("%s: a flag set's name is not a literal; extend this scan", name)
					return true
				}
				s, _ := strconv.Unquote(lit.Value)
				flagSets[strings.TrimSpace(s)] = true
			}
			return true
		})
	}
	return envs, flagSets
}

// setCredentialMarkers gives every credential variable an invented value that
// names the variable, so a failure can say which one was printed.
func setCredentialMarkers(t *testing.T, envs map[string]bool) {
	t.Helper()
	for env := range envs {
		t.Setenv(env, credentialMarker+"-"+env+"-end")
	}
}

// assertNoMarker reports the variables whose value is in out. It never prints
// out itself.
func assertNoMarker(t *testing.T, envs map[string]bool, out string) {
	t.Helper()
	for env := range envs {
		if strings.Contains(out, credentialMarker+"-"+env+"-end") {
			t.Errorf("the output contains the value of %s; register its flag with credentialFlag", env)
		}
	}
}

// The printed default is the only thing credentialFlag changes: the
// environment applies, and a flag wins over it, also an empty one.
func TestCredentialFlag_ValueAndPrecedence(t *testing.T) {
	const env = "FISHHAWK_TEST_FLAG_SECRET"
	for _, tc := range []struct {
		name, env string
		args      []string
		want      string
	}{
		{"environment", "from-env", nil, "from-env"},
		{"flag wins", "from-env", []string{"--credential", "from-flag"}, "from-flag"},
		{"explicit empty flag wins", "from-env", []string{"--credential="}, ""},
		{"neither", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(env, tc.env)
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			var out strings.Builder
			fs.SetOutput(&out)
			got := credentialFlag(fs, "credential", env, "a credential")
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			if *got != tc.want {
				t.Errorf("value = %q, want %q", *got, tc.want)
			}
			fs.PrintDefaults()
			if strings.Contains(out.String(), "from-env") {
				t.Error("the usage shows the configured value")
			}
			if !strings.Contains(out.String(), env) {
				t.Errorf("the usage does not name %s: %q", env, out.String())
			}
		})
	}
}

// No subcommand prints a configured credential, neither in -h output nor after
// a mistyped flag. serve writes its usage to the server log.
func TestCredentialsAreNotPrintedAsFlagDefaults(t *testing.T) {
	envs, flagSets := sourceNames(t)
	for _, env := range []string{"FISHHAWKD_DATABASE_URL", "FISHHAWKD_HANDOFF_SECRET", "FISHHAWKD_MODEL_API_KEY", "FISHHAWKD_GITLAB_TOKEN", "FISHHAWKD_JIRA_EMAIL"} {
		if !envs[env] {
			t.Fatalf("the source scan did not find %s", env)
		}
	}
	// An account_key is the public name of a tenant, not a credential.
	delete(envs, "FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY")
	setCredentialMarkers(t, envs)
	covered := map[string]bool{}
	for _, cmd := range []struct{ args, flagSet string }{
		{"serve", "fishhawkd serve"},
		{"migrate up", "fishhawkd migrate"},
		{"audit-rehash", "fishhawkd audit-rehash"},
		{"decision-index backfill", "fishhawkd decision-index"},
		{"decision-index check", "fishhawkd decision-index"},
		{"precedent-tuning", "fishhawkd precedent-tuning"},
		{"approver-members", "fishhawkd approver-members"},
		{"reconcile-orphan-children", "fishhawkd reconcile-orphan-children"},
		{"sweep-stale-runs", "fishhawkd sweep-stale-runs"},
		{"repo backfill", "repo backfill"},
		{"ops-probe", "fishhawkd ops-probe"},
		{"token issue", "fishhawkd token issue"},
		{"token migrate", "fishhawkd token migrate"},
		{"account create", "fishhawkd account create"},
		{"account list", "fishhawkd account list"},
		{"installation register", "fishhawkd installation register"},
		{"installation list", "fishhawkd installation list"},
		{"member invite", "fishhawkd member invite"},
		{"member list", "fishhawkd member list"},
		{"oauth client register", "fishhawkd oauth client register"},
		{"oauth client list", "fishhawkd oauth client list"},
		{"oauth client remove", "fishhawkd oauth client remove"},
		{"oauth token revoke", "fishhawkd oauth token revoke"},
	} {
		covered[cmd.flagSet] = true
		for _, last := range []string{"-h", "--no-such-flag"} {
			t.Run(cmd.args+" "+last, func(t *testing.T) {
				var out bytes.Buffer
				if run(append(strings.Fields(cmd.args), last), &out) == exitOK && last != "-h" {
					t.Error("a mistyped flag was accepted")
				}
				assertNoMarker(t, envs, out.String())
				// Guards against a pass because the usage was never printed.
				// repo backfill prints its own text instead of the flag list.
				if cmd.args != "repo backfill" && !strings.Contains(out.String(), "Usage of "+cmd.flagSet) {
					t.Errorf("the flag usage of %q was not printed", cmd.flagSet)
				}
			})
		}
	}
	for name := range flagSets {
		if !covered[name] {
			t.Errorf("flag set %q is not in this test's table", name)
		}
	}
}
