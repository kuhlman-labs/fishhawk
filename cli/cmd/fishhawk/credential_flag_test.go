package main

import (
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/cli/internal/cmdinfo"
)

// credentialEnvRE matches the names of variables that hold a credential, or an
// account email used with one. Extend it for a name that ends differently.
// Lifetimes (_TOKEN_TTL), endpoints (_TOKEN_URL) and file paths (_KEY_FILE) end
// differently and do not match.
var credentialEnvRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*(SECRETS?|TOKENS?|KEYS?|PASSWORD|PASSPHRASE|CREDENTIALS?|PAT|PEM|EMAIL|DSN|DATABASE_URL)$`)

const credentialMarker = "flag-default-marker"

// credentialEnvs reads this package's non-test sources. It returns every
// credential variable named in a string literal, so a
// new one is covered without an edit here.
func credentialEnvs(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	envs := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && credentialEnvRE.MatchString(s) {
					envs[s] = true
				}
			}
			return true
		})
	}
	return envs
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

// No command prints a configured credential, neither in -h output nor after a
// mistyped flag. TestInventoryCoversDispatch keeps the inventory complete.
func TestCredentialsAreNotPrintedAsFlagDefaults(t *testing.T) {
	envs := credentialEnvs(t)
	if !envs["FISHHAWK_TOKEN"] {
		t.Fatal("the source scan did not find FISHHAWK_TOKEN")
	}
	setCredentialMarkers(t, envs)
	for _, args := range [][]string{{"help"}, {"-h"}, {"--short", "--help"}, {"--no-such-flag"}, {"--token", "explicit-marker", "--help"}, {"--token=explicit-marker", "--no-such-flag"}} {
		t.Run("root "+strings.Join(args, " "), func(t *testing.T) {
			var out, diag strings.Builder
			code := run(args, &out, &diag)
			text := out.String() + diag.String()
			assertNoMarker(t, envs, text)
			if !flagLineRE.MatchString(text) || !strings.Contains(text, "-token") || strings.Contains(text, "explicit-marker") {
				t.Error("root usage missing or printed a credential")
			}
			if (code == exitUsage) != (args[len(args)-1] == "--no-such-flag") {
				t.Error("unexpected status", code)
			}
		})
	}
	for _, c := range cmdinfo.Commands() {
		for _, last := range []string{"-h", "--no-such-flag"} {
			t.Run(c.Key+" "+last, func(t *testing.T) {
				var out strings.Builder
				if code := run(append(strings.Fields(c.Key), last), &out, &out); code == exitOK && last != "-h" {
					t.Error("a mistyped flag was accepted")
				}
				assertNoMarker(t, envs, out.String())
				// Guards against a pass because the usage was never printed.
				if len(c.Flags) > 0 && !flagLineRE.MatchString(out.String()) {
					t.Error("the flag usage was not printed")
				}
			})
		}
	}
}

// The token from the environment still reaches the client, and --token wins.
func TestBindCommonFlags_TokenPrecedence(t *testing.T) {
	t.Setenv("FISHHAWK_TOKEN", "from-env")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "from-env"},
		{[]string{"--token", "from-flag"}, "from-flag"},
		{[]string{"--token="}, ""},
	} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		common := bindCommonFlags(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		if *common.token != tc.want {
			t.Errorf("args %q: token = %q, want %q", tc.args, *common.token, tc.want)
		}
	}
}
