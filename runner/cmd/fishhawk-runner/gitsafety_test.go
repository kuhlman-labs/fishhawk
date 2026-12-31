package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/diffcov"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// Tests for the runner's concurrency-safe git wiring (ADR-115 D2, #4648): the
// process-wide maintenance pins run() installs, and the stage-keyed snapshot
// CommitAndPush is handed. Every test here that touches the process env is
// NON-parallel (t.Setenv), and every one that lets the REAL install run
// restores the GIT_CONFIG_COUNT/KEY_n/VALUE_n set afterwards
// (isolateGitConfigEnv), so no later test inherits pins it did not ask for.

// gitConfigEnvIndexSpan is how many GIT_CONFIG_KEY_n/VALUE_n indices
// isolateGitConfigEnv pre-registers for restore beyond any already present.
const gitConfigEnvIndexSpan = 16

// isolateGitConfigEnv clears every command-scope GIT_CONFIG_* entry from the
// test process env and restores the ORIGINAL set (present values, and absence)
// when t ends. It goes through t.Setenv for each name, so it also forbids
// t.Parallel on the calling test. Indices the install may ADD are registered
// too, so they are unset again afterwards.
func isolateGitConfigEnv(t *testing.T) {
	t.Helper()
	names := map[string]bool{"GIT_CONFIG_COUNT": true}
	for i := 0; i < gitConfigEnvIndexSpan; i++ {
		names["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = true
		names["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = true
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			names[name] = true
		}
	}
	for name := range names {
		v, _ := os.LookupEnv(name)
		t.Setenv(name, v) // registers the restore of the original state
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// swapInstallProcessGitConfig replaces run()'s install seam for t.
func swapInstallProcessGitConfig(t *testing.T, fn func() error) {
	t.Helper()
	orig := installProcessGitConfig
	installProcessGitConfig = fn
	t.Cleanup(func() { installProcessGitConfig = orig })
}

// maskedMaintenanceRepo is a repository whose LOCAL config turns auto
// maintenance ON (maintenance.auto=true, gc.auto=6700). The package TestMain
// pins maintenance.auto=false through GIT_CONFIG_GLOBAL, which repo-local
// config beats, so a child reads true/6700 here unless it carries the
// command-scope pins — the masking guard every maintenance assertion needs.
func maskedMaintenanceRepo(t *testing.T) string {
	t.Helper()
	repo := initRepo(t)
	for _, kv := range [][2]string{{"maintenance.auto", "true"}, {"gc.auto", "6700"}} {
		if out, err := exec.Command("git", "-C", repo, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v\n%s", kv[0], err, out)
		}
	}
	return repo
}

// inheritedGitConfig deliberately bypasses NewCommand so the constructor's
// own maintenance pins cannot mask a missing process install.
func inheritedGitConfig(t *testing.T, repo, key string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "config", "--get", key).Output()
	if err != nil {
		t.Fatalf("git config --get %s: %v", key, err)
	}
	return strings.TrimSpace(string(out))
}

// TestRun_InstallsProcessGitConfig: run() calls the install seam exactly once
// on both the stage path and the specialist-job subcommand. Each case FAILS
// (no flags) right after the point the install must precede — parseFlags'
// usage error, or runSpecialistJob's — so a count of 1 proves the install
// runs BEFORE it: an install placed after parseFlags or after the dispatch is
// never reached here and leaves the count at 0.
func TestRun_InstallsProcessGitConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"stage", nil},
		{"specialist-job", []string{"specialist-job"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			swapInstallProcessGitConfig(t, func() error { calls++; return nil })
			var log bytes.Buffer
			if code := run(tc.args, &log); code == exitOK {
				t.Fatalf("run(%q) = exitOK, want a usage failure past the install:\n%s", tc.args, log.String())
			}
			if calls != 1 {
				t.Fatalf("installProcessGitConfig calls = %d, want exactly 1", calls)
			}
		})
	}
	t.Run("version subcommand skips the install", func(t *testing.T) {
		calls := 0
		swapInstallProcessGitConfig(t, func() error { calls++; return nil })
		if code := run([]string{"version"}, &bytes.Buffer{}); code != exitOK {
			t.Fatalf("run(version) = %d, want exitOK", code)
		}
		if calls != 0 {
			t.Errorf("install calls = %d, want 0 for the version subcommand", calls)
		}
	})
}

// TestRun_RefusesMalformedGitConfigCount: an install failure is a config
// error — run() exits exitUsage with a runner_failed reason=config line naming
// the cause, and never reaches parseFlags. Driven through both an injected
// failure and the REAL install under a malformed inherited GIT_CONFIG_COUNT
// (git itself refuses every command under it).
func TestRun_RefusesMalformedGitConfigCount(t *testing.T) {
	t.Run("seam error", func(t *testing.T) {
		swapInstallProcessGitConfig(t, func() error { return errors.New("gitops: inherited GIT_CONFIG_COUNT=\"x\" is malformed") })
		var log bytes.Buffer
		if code := run(nil, &log); code != exitUsage {
			t.Fatalf("run = %d, want exitUsage (%d):\n%s", code, exitUsage, log.String())
		}
		got := log.String()
		if !strings.Contains(got, `"event":"runner_failed","reason":"config"`) || !strings.Contains(got, "GIT_CONFIG_COUNT") {
			t.Errorf("log = %q, want a runner_failed reason=config line naming GIT_CONFIG_COUNT", got)
		}
		if strings.Count(got, "\n") != 1 {
			t.Errorf("log = %q, want only the runner_failed line (parseFlags must not run)", got)
		}
	})
	t.Run("real install", func(t *testing.T) {
		isolateGitConfigEnv(t)
		swapInstallProcessGitConfig(t, gitops.InstallProcessGitConfig)
		t.Setenv("GIT_CONFIG_COUNT", "x")
		var log bytes.Buffer
		if code := run(nil, &log); code != exitUsage {
			t.Fatalf("run = %d, want exitUsage:\n%s", code, log.String())
		}
		got := log.String()
		if !strings.Contains(got, `"event":"runner_failed","reason":"config"`) || !strings.Contains(got, "GIT_CONFIG_COUNT") {
			t.Errorf("log = %q, want a runner_failed reason=config line naming GIT_CONFIG_COUNT", got)
		}
		if v := os.Getenv("GIT_CONFIG_COUNT"); v != "x" {
			t.Errorf("GIT_CONFIG_COUNT = %q after a refused install, want it unchanged", v)
		}
	})
}

// TestRun_RealInstallPinsInheritedGitChildren is the end-to-end proof of the
// process install: in the masked fixture an inherited-env git child reads the
// repo-local true/6700 BEFORE run() (precondition: the fixture is not masked
// by a pin some earlier test left behind), and false/0 after run() — even
// though run() itself then fails in parseFlags.
func TestRun_RealInstallPinsInheritedGitChildren(t *testing.T) {
	isolateGitConfigEnv(t)
	swapInstallProcessGitConfig(t, gitops.InstallProcessGitConfig)
	repo := maskedMaintenanceRepo(t)
	if got := inheritedGitConfig(t, repo, "maintenance.auto"); got != "true" {
		t.Fatalf("precondition: maintenance.auto = %q before run(), want the repo-local true", got)
	}
	_ = run(nil, &bytes.Buffer{})
	if got := inheritedGitConfig(t, repo, "maintenance.auto"); got != "false" {
		t.Errorf("maintenance.auto = %q in an inherited-env child after run(), want false", got)
	}
	if got := inheritedGitConfig(t, repo, "gc.auto"); got != "0" {
		t.Errorf("gc.auto = %q in an inherited-env child after run(), want 0", got)
	}
	// Presence plus GIT_CONFIG_COUNT consistency, not fixed indices.
	n, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil || n < 2 {
		t.Fatalf("GIT_CONFIG_COUNT = %q, want a count covering the pins", os.Getenv("GIT_CONFIG_COUNT"))
	}
	for i := 0; i < n; i++ {
		if _, ok := os.LookupEnv("GIT_CONFIG_KEY_" + strconv.Itoa(i)); !ok {
			t.Errorf("GIT_CONFIG_KEY_%d absent under GIT_CONFIG_COUNT=%d", i, n)
		}
	}
}

// TestOpenPR_PassesStageSnapshotKey: the implement push hands CommitAndPush
// the stage id as its SnapshotKey, so the pre-commit snapshot lives at
// refs/fishhawk/stash/<stage> rather than on the shared refs/stash stack.
// Crosses the runner -> gitops seam through run().
func TestOpenPR_PassesStageSnapshotKey(t *testing.T) {
	swapInstallProcessGitConfig(t, func() error { return nil })
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
	fu := newFakeUploader(t)
	stageID := "22222222-3333-4444-5555-777777777777"
	fu.promptResp = &upload.FetchedPrompt{StageID: stageID, StageType: "implement", Prompt: "implement", PromptHash: "h"}
	withFakeUploader(t, fu)
	fp := &fakePusher{}
	withFakeGitOps(t, fp, &fakePROpener{})

	var stderr strings.Builder
	if got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change", "--stage", "implement",
		"--stage-id", stageID,
		"--fetch-prompt",
		"--upload-trace",
	}, &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if fp.gotArgs == nil {
		t.Fatal("CommitAndPush not called")
	}
	if fp.gotArgs.SnapshotKey != stageID {
		t.Errorf("CommitAndPushArgs.SnapshotKey = %q, want the stage id %q", fp.gotArgs.SnapshotKey, stageID)
	}
}

// gitChildCall is one recorded git invocation: its argv and selected environment entries.
type gitChildCall struct {
	argv string
	env  map[string]string
}

// recordGitChildren records fixture argv and only the selected keys. A real
// parent environment can contain credentials even under scripts/test.
func recordGitChildren(t *testing.T) func() []gitChildCall {
	t.Helper()
	dir := t.TempDir()
	dump := filepath.Join(dir, "calls")
	t.Setenv("FISHHAWK_GIT_TEST_CANARY", "runner-only")
	installGitRecorder(t, dir, `
{
  printf 'ARGV %s\n' "$*"
  printf 'LC_ALL=%s\nLANG=%s\n' "${LC_ALL-}" "${LANG-}"
  printf 'global=%s\nsystem=%s\n' "${GIT_CONFIG_GLOBAL-}" "${GIT_CONFIG_SYSTEM-}"
  printf 'canary=%s\n\036\n' "${FISHHAWK_GIT_TEST_CANARY+present}"
} >> "$dir/calls"`)
	return func() []gitChildCall {
		raw, err := os.ReadFile(dump)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		var calls []gitChildCall
		for _, rec := range strings.Split(string(raw), "\x1e\n") {
			lines := strings.Split(rec, "\n")
			argv, ok := strings.CutPrefix(lines[0], "ARGV ")
			if !ok {
				continue
			}
			c := gitChildCall{argv: argv, env: map[string]string{}}
			for _, l := range lines[1:] {
				if name, val, ok := strings.Cut(l, "="); ok {
					c.env[name] = val
				}
			}
			calls = append(calls, c)
		}
		return calls
	}
}

// assertLockRetryLocale asserts every recorded call whose argv contains match
// ran under LC_ALL=C and LANG=C, and returns how many matched.
func assertLockRetryLocale(t *testing.T, calls []gitChildCall, match string) int {
	t.Helper()
	n := 0
	for _, c := range calls {
		if !strings.Contains(c.argv, match) {
			continue
		}
		n++
		if c.env["LC_ALL"] != "C" || c.env["LANG"] != "C" {
			t.Errorf("git %s ran with LC_ALL=%q LANG=%q, want C/C (the lock classifier matches only the untranslated message)",
				c.argv, c.env["LC_ALL"], c.env["LANG"])
		}
	}
	return n
}

// pinHostLocale sets a non-C locale in the test process, so a git child that
// does NOT carry the lock-retry locale pin is observably different.
func pinHostLocale(t *testing.T) {
	t.Helper()
	t.Setenv("LC_ALL", "en_US.UTF-8")
	t.Setenv("LANG", "en_US.UTF-8")
}

// The independent pair table lives in TestGitCommandPolicy. Here check which
// policy the operation actually selected, including duplicate strict prefixes.
func assertGitChild(t *testing.T, calls []gitChildCall, op string, strict bool) {
	t.Helper()
	found := false
	for _, c := range calls {
		if !strings.Contains(" "+c.argv+" ", " "+op+" ") {
			continue
		}
		found = true
		if c.env["canary"] != "" {
			t.Errorf("%s inherited the runner environment (see runner/README.md, runner/cmd/fishhawk-runner/README.md, docs/ARCHITECTURE.md and backend/internal/mcpserver/{README.md,checkout_hygiene.go})", op)
		}
		for i, pair := range gitops.HardeningArgs() {
			if i%2 == 0 {
				continue
			}
			want := 1
			if !strict && pair == "credential.helper=" {
				want = 0
			}
			if n := strings.Count(c.argv+" ", "-c "+pair+" "); n != want {
				t.Errorf("%s: %s occurs %d times, want %d", op, pair, n, want)
			}
		}
	}
	if !found {
		t.Errorf("no Git child for %s", op)
	}
}

func TestRunnerGitWorktreePolicies(t *testing.T) {
	repo, tree, origin, head := persistRepo(t, nil)
	calls := recordGitChildren(t)
	ctx := t.Context()
	if _, err := provisionLineageWorktree(ctx, repo, "fixture", "", io.Discard); err != nil {
		t.Fatal(err)
	}
	lineage := calls()
	assertGitChild(t, lineage, "worktree add", false)
	assertGitChild(t, lineage, "worktree list", false)
	conflict := filepath.Join(t.TempDir(), "conflict")
	if _, err := gitOutRaw(ctx, repo, "worktree", "add", "--detach", conflict, head); err != nil {
		t.Fatal(err)
	}
	if err := gitRun(ctx, conflict, "reset", "--hard", head); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutStdin(ctx, conflict, []byte("content"), "hash-object", "--stdin"); err != nil {
		t.Fatal(err)
	}
	strict := calls()[len(lineage):]
	assertGitChild(t, strict, "worktree add", true)
	assertGitChild(t, strict, "reset --hard", true)
	assertGitChild(t, strict, "hash-object --stdin", true)
	res := persistAcceptanceScenarios(ctx, acceptancePersistInputs{
		treeDir: tree, runBranch: "fishhawk/run-test", remoteURL: origin,
		issue: 101, prNumber: 742, headSHA: head, runID: "test",
		criteria: []upload.AcceptanceCriterionEntry{{ID: "crit-b", Statement: "check the run", Drivable: true}},
		verdict:  passedVerdictFor("crit-b"),
	}, &gitops.Pusher{}, io.Discard)
	if res.outcome != persistPushed {
		t.Fatalf("acceptance push: %s %s", res.outcome, res.reason)
	}
	assertGitChild(t, calls(), "commit --signoff", true)
	assertGitChild(t, calls(), "push", true)
}

func TestRunnerGitGatePreparation(t *testing.T) {
	repo := initRepo(t)
	head := gitHead(t, repo)
	src := filepath.Join(t.TempDir(), "source")
	tgit(t, repo, "worktree", "add", "--detach", src, head)
	for _, key := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		path := filepath.Join(t.TempDir(), key)
		mustWrite(t, path, "[maintenance]\n auto = false\n[core]\n hooksPath = /fixture/hostile\n[commit]\n gpgSign = true\n")
		t.Setenv(key, path)
	}
	calls := recordGitChildren(t)
	ctx := t.Context()
	tree, err := materializeGateCheckout(ctx, src, head, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := signerFile(t, filepath.Join(tree, "seed.txt")); got != "seed\n" {
		t.Fatalf("clone content = %q", got)
	}
	var out bytes.Buffer
	if err := gateiso.ExecGit(src)(ctx, strings.NewReader(head+":seed.txt\n"), &out, "cat-file", "--batch"); err != nil || !strings.HasSuffix(out.String(), " blob 5\nseed\n\n") {
		t.Fatalf("build object read = %q, %v", out.String(), err)
	}
	for _, op := range []string{"clone", "fetch", "checkout", "--literal-pathspecs cat-file --batch"} {
		assertGitChild(t, calls(), op, false)
	}
	for _, c := range calls() {
		if c.env["global"] != os.DevNull || c.env["system"] != os.DevNull || c.env["canary"] != "" {
			t.Errorf("clone/build child missing config isolation or inherited runner canary: %s", c.argv)
		}
	}
	mustWrite(t, filepath.Join(src, "new.txt"), "new line\n")
	diff, err := diffcov.ExecGit(src)(ctx, "diff", "-U0", "--no-color", "--no-index", "--", os.DevNull, "new.txt")
	if err != nil || !strings.Contains(diff, "+new line\n") {
		t.Fatalf("diff exit 1 should return the patch: %q, %v", diff, err)
	}
	assertGitChild(t, calls(), "diff -U0 --no-color --no-index", false)
}

// These host calls operate outside the agent worktree policy. The container
// worktree preflight is gate argv, not a direct host Git invocation.
var directGitSites = map[string]allowedSpawnSite{
	"cmd/fishhawk-runner/counterfactual.go:cfGitApply":          {1, "fresh GIT_DIR and sanitizedGateEnv after untrusted execution (#4360)"},
	"cmd/fishhawk-runner/specprovision.go:provisionCheckoutGit": {1, "pre-provision identity check drops Git redirection and config injection"},
	"cmd/fishhawk-runner/specialistjob.go:hostJobGitRun":        {1, "untainted specialist scratch clones under jobGit guards, identity, config pins and HardeningArgs"},
}

// Reuse the import-resolved dynamic binary, factory and exec.Cmd inventory.
// Unlike the agent sweep we also visit the three agent adapters.
func dynamicGitSites() map[string]allowedSpawnSite {
	allow := maps.Clone(agentSpawnSiteAllowlist)
	for _, adapter := range []string{"antigravity", "claudecode", "codex"} {
		method := "Invoke"
		if adapter == "claudecode" {
			method = "invokeOnce"
		}
		allow["internal/agent/"+adapter+"/"+adapter+".go:Invoker."+method] = allowedSpawnSite{1, "agent adapter command factory"}
	}
	return allow
}

// gitSourceSites supplements execSites (which deliberately ignores literal
// non-agent programs). Keep dynamic and literal counts separate so a Git
// call cannot replace a classified factory. For NewCommand results reject
// even a seemingly filtered Env replacement: composition belongs in gitops.
func gitSourceSites(f *ast.File) (direct, overwritten []execSite) {
	imports, _ := spawnImports(f)
	visit := func(owner string, root ast.Node) {
		built := map[string]bool{}
		for n := range ast.Preorder(root) {
			switch x := n.(type) {
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok || imports[id.Name] != "os/exec" || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
					continue
				}
				i := 0
				if sel.Sel.Name == "CommandContext" {
					i++
				}
				if i < len(x.Args) {
					if lit, ok := x.Args[i].(*ast.BasicLit); ok {
						prog, _ := strconv.Unquote(lit.Value)
						if base := filepath.Base(prog); base == "git" || base == "git.exe" {
							direct = append(direct, execSite{owner: owner, pos: x.Pos()})
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					if i >= len(x.Rhs) {
						continue
					}
					if id, ok := lhs.(*ast.Ident); ok {
						built[id.Name] = isGitCommand(x.Rhs[i], built)
					}
					if field, ok := lhs.(*ast.SelectorExpr); ok && field.Sel.Name == "Env" && isGitCommand(field.X, built) {
						overwritten = append(overwritten, execSite{owner: owner, pos: x.Pos()})
					}
				}
			case *ast.ValueSpec:
				for i, id := range x.Names {
					if i < len(x.Values) {
						built[id.Name] = isGitCommand(x.Values[i], built)
					}
				}
			}
		}
	}
	for _, d := range f.Decls {
		switch decl := d.(type) {
		case *ast.FuncDecl:
			owner := decl.Name.Name
			if decl.Recv != nil {
				owner = receiverOwner(decl)
			}
			visit(owner, decl)
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok && len(v.Names) > 0 {
					visit(v.Names[0].Name, v)
				}
			}
		}
	}
	return direct, overwritten
}

func isGitCommand(e ast.Expr, built map[string]bool) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return built[x.Name]
	case *ast.CallExpr:
		switch fn := x.Fun.(type) {
		case *ast.SelectorExpr:
			// Pusher.command is gitops' internal wrapper for NewCommand.
			return fn.Sel.Name == "NewCommand" || fn.Sel.Name == "command"
		case *ast.Ident:
			return fn.Name == "NewCommand"
		}
	}
	return false
}

func gitScanProblems(files map[string]*ast.File, directAllow, dynamicAllow map[string]allowedSpawnSite) []string {
	dynamic := map[string][]execSite{}
	counts := map[string]int{}
	var problems []string
	for rel, f := range files {
		for _, s := range execSites(f) {
			key := rel + ":" + s.owner
			dynamic[key] = append(dynamic[key], s)
		}
		direct, env := gitSourceSites(f)
		for _, s := range direct {
			counts[rel+":"+s.owner]++
		}
		for _, s := range env {
			problems = append(problems, rel+":"+s.owner+": replaced NewCommand Env")
		}
	}
	for key, n := range counts {
		if entry, ok := directAllow[key]; !ok || entry.sites != n || entry.why == "" {
			problems = append(problems, fmt.Sprintf("%s: %d direct Git site(s), use gitops.NewCommand", key, n))
		}
	}
	for key := range directAllow {
		if counts[key] == 0 {
			problems = append(problems, "stale direct Git exception "+key)
		}
	}
	return append(problems, ratchetProblems(dynamic, dynamicAllow)...)
}

func TestRunnerGitUsesConstructor(t *testing.T) {
	root := filepath.Join(pkgSrcDir, "..", "..")
	files := map[string]*ast.File{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range gitScanProblems(files, directGitSites, dynamicGitSites()) {
		t.Error(p)
	}

	const rel = "cmd/fishhawk-runner/fixupland.go"
	src := signerFile(t, filepath.Join(root, rel))
	src = strings.Replace(src, "import (", "import (\n\"os/exec\"", 1)
	src = strings.Replace(src, "gitops.NewCommand(ctx, gitops.CommandOptions{},", `exec.CommandContext(ctx, "git",`, 1)
	files[rel], err = parser.ParseFile(token.NewFileSet(), rel, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitScanProblems(files, directGitSites, dynamicGitSites()); len(got) != 1 || got[0] != rel+":gitStashList: 1 direct Git site(s), use gitops.NewCommand" {
		t.Fatalf("missed raw stash regression: %v", got)
	}
}

func TestRunnerGitScanFixtures(t *testing.T) {
	const key = "test.go:launch"
	allow := map[string]allowedSpawnSite{key: {1, "fixture"}}
	for _, tc := range []struct {
		name, body string
		allowed    bool
		want       string
	}{
		{"literal", `x.Command("git")`, false, "direct Git"},
		{"other", `other.Command("git")`, false, ""},
		{"path", `x.CommandContext(ctx,"/usr/bin/git")`, false, "direct Git"},
		{"dynamic", `x.Command(binary)`, false, "non-literal program"},
		{"factory", `build := x.CommandContext; build(ctx,"git")`, false, "used as a value"},
		{"nil", `cmd := gitops.NewCommand(ctx,opts); cmd.Env=nil`, false, "replaced NewCommand Env"},
		{"ambient", `cmd := NewCommand(ctx,opts); cmd.Env=os.Environ()`, false, "replaced NewCommand Env"},
		{"pusher", `cmd := p.command(ctx,dir,env); cmd.Env=os.Environ()`, false, "replaced NewCommand Env"},
		{"alias", `var cmd = g.NewCommand(ctx,opts); alias := cmd; alias.Env=os.Environ()`, false, "replaced NewCommand Env"},
		{"allowed", `x.Command("git")`, true, ""},
		{"extra", `x.Command("git"); x.Command("git")`, true, "2 direct Git"},
		{"stale", `x.Command("go")`, true, "stale"},
		{"clean", `cmd := gitops.NewCommand(ctx,opts); cmd.Run(); x.Command("go")`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := `package fixture; import x "os/exec"; func launch(){` + tc.body + "}"
			f, err := parser.ParseFile(token.NewFileSet(), "test.go", src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			var exceptions map[string]allowedSpawnSite
			if tc.allowed {
				exceptions = allow
			}
			got := gitScanProblems(map[string]*ast.File{"test.go": f}, exceptions, nil)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if tc.want == "" || len(got) != 1 || !strings.Contains(got[0], key) || !strings.Contains(got[0], tc.want) {
				t.Fatalf("got %v, want %q for %s", got, tc.want, key)
			}
		})
	}
}

func gitLoopback(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("requires IPv4 loopback sockets for the HTTPS Git endpoint and CONNECT proxy: %v", err)
	}
	server := &httptest.Server{Listener: ln, Config: &http.Server{Handler: handler}}
	t.Cleanup(server.Close)
	return server
}

// Only tunnel to the actual TLS listener, never to a client-chosen target.
func gitConnectProxy(t *testing.T, target string, hits *atomic.Int32) string {
	t.Helper()
	proxy := gitLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != target {
			http.Error(w, "unexpected CONNECT target", http.StatusForbidden)
			return
		}
		var dial net.Dialer
		up, err := dial.DialContext(r.Context(), "tcp", target)
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture unavailable", http.StatusBadGateway)
			return
		}
		defer up.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		hits.Add(1)
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		go func() { _, _ = io.Copy(up, rw.Reader); _ = up.Close() }()
		_, _ = io.Copy(client, up)
	})
	proxy.Start()
	return proxy.URL
}

// This fixture needs Git with the smart HTTP backend, HTTPS transport and
// upload-pack, a POSIX shell, and loopback sockets. All requests stay local.
func TestRunnerGitRemoteTransport(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires Git on PATH")
	}
	helpers, err := exec.Command(git, "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	for _, name := range []string{"git-http-backend", "git-remote-https", "git-receive-pack", "git-upload-pack"} {
		if _, err := exec.LookPath(filepath.Join(strings.TrimSpace(string(helpers)), name)); err != nil {
			t.Skipf("requires Git with %s: %v", name, err)
		}
	}
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("requires /bin/sh for pre-push, credential helper and SSH shim")
	}
	isolateGitConfigEnv(t)
	for _, k := range strings.Fields(`GIT_CONFIG_PARAMETERS GIT_SSL_NO_VERIFY GIT_SSL_CAINFO GIT_SSL_CAPATH
		SSL_CERT_FILE SSL_CERT_DIR CURL_CA_BUNDLE GIT_SSL_CERT GIT_SSL_KEY
		ALL_PROXY all_proxy NO_PROXY no_proxy HTTP_PROXY http_proxy HTTPS_PROXY https_proxy`) {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GH_TOKEN", "synthetic-parent-only")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file:https:ssh")
	root := t.TempDir()
	// Reset any platform helper (including Apple Git's keychain) before
	// installing each repo's sole helper. Keep TestMain's global config.
	setHelper := func(t *testing.T, repo, helper string) {
		t.Helper()
		tgit(t, repo, "config", "credential.helper", "")
		tgit(t, repo, "config", "--add", "credential.helper", helper)
	}
	bare := filepath.Join(root, "remote.git")
	seed := initRepo(t)
	seedTip := gitHead(t, seed)
	seedBranch := tgit(t, seed, "symbolic-ref", "--short", "HEAD")
	tgit(t, root, "clone", "--bare", seed, bare)
	tgit(t, bare, "config", "http.receivepack", "true")
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=" + os.Getenv("GIT_CONFIG_GLOBAL"), "GIT_CONFIG_SYSTEM=" + os.DevNull,
	}}
	const tokenValue = "synthetic-push-6704"
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tokenValue))
	var fresh, challenged, stored atomic.Int32
	server := gitLoopback(t, func(w http.ResponseWriter, r *http.Request) {
		headers := r.Header.Values("Authorization")
		if strings.HasPrefix(r.URL.Path, "/ambient/") {
			if len(headers) == 0 {
				challenged.Add(1)
				w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			user, pass, ok := r.BasicAuth()
			if !ok || user != "stored" || pass != "synthetic" || len(headers) != 1 {
				t.Error("ambient request did not use stored helper credentials")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			stored.Add(1)
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/ambient")
		} else {
			if len(headers) != 1 || headers[0] != "basic "+encoded {
				t.Errorf("want exactly one fresh Authorization, got %d header(s)", len(headers))
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fresh.Add(1)
		}
		backend.ServeHTTP(w, r)
	})
	server.StartTLS()
	var hits atomic.Int32
	t.Setenv("https_proxy", gitConnectProxy(t, server.Listener.Addr().String(), &hits))
	ca := filepath.Join(root, "ca.pem")
	mustWrite(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	remote := server.URL + "/remote.git"
	ctx := t.Context()

	// Independent repositories ensure the ambient challenge has no header
	// overlay, stale config or hook from the authenticated case.
	push := func(t *testing.T, repo, branch, url, token string) {
		t.Helper()
		mustWrite(t, filepath.Join(repo, "edit"), branch+"\n")
		var sawPush bool
		check := func(data string) {
			if strings.Contains(data, tokenValue) || strings.Contains(data, encoded) {
				t.Error("push credential exposed in argv or persisted config")
			}
		}
		p := &gitops.Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			check(strings.Join(args, " "))
			if slices.Contains(args, "push") {
				sawPush = true
				if slices.Contains(args, "credential.helper=") || slices.Contains(args, "core.hooksPath=/dev/null") {
					t.Error("ordinary push disabled helpers or pre-push")
				}
			}
			return exec.CommandContext(ctx, name, args...)
		}}
		before := hits.Load()
		res, err := p.CommitAndPush(ctx, gitops.CommitAndPushArgs{RepoDir: repo, Branch: branch, RemoteURL: url, PushToken: token, CommitMessage: "publish fixture"})
		if hits.Load() == before {
			t.Error("push bypassed the CONNECT proxy")
		}
		if err != nil {
			t.Fatal(err)
		}
		if !sawPush || res.HeadSHA == "" || tgit(t, bare, "rev-parse", "refs/heads/"+branch) != res.HeadSHA {
			t.Error("expected branch tip not published")
		}
		for _, path := range []string{repo + "/.git/config", bare + "/config", os.Getenv("GIT_CONFIG_GLOBAL")} {
			check(signerFile(t, path))
		}
	}
	t.Run("authenticated", func(t *testing.T) {
		repo := initRepo(t)
		key := "http." + server.URL + "/.extraheader"
		tgit(t, repo, "config", key, "Authorization: stale-local")
		helper := filepath.Join(root, "objects-helper")
		signerScript(t, helper, `
test "$1" = get
while read -r line; do
  if test "$line" = host=objects.invalid; then
    test -z "${GH_TOKEN+present}"
    echo used > "$0.called"
    printf 'username=object\npassword=synthetic\n'
    exit 0
  fi
done
exit 1`)
		setHelper(t, repo, helper)
		marker := helper + ".hook"
		signerScript(t, repo+"/.git/hooks/pre-push", fmt.Sprintf(`
case "$(git config --get %q)" in
  'AUTHORIZATION: basic '*) echo seen > %q ;;
esac
result=$(printf 'protocol=https\nhost=objects.invalid\n\n' | git credential fill)
case "$result" in *password=synthetic*) exit 0 ;; *) exit 1 ;; esac`, key, marker))
		t.Setenv("GIT_CONFIG_PARAMETERS", "'"+key+"'='Authorization: stale-parameters'")
		t.Setenv("GIT_SSL_CAINFO", ca)
		push(t, repo, "authenticated", remote, tokenValue)
		if fresh.Load() == 0 {
			t.Error("no authenticated request")
		}
		if signerFile(t, marker) != "seen\n" {
			t.Error("pre-push did not see the push setting")
		}
		if signerFile(t, helper+".called") != "used\n" {
			t.Error("pre-push did not use the second host's helper")
		}
	})
	t.Run("untrusted", func(t *testing.T) {
		before := hits.Load()
		_, err := gitops.RemoteBranchTipURL(ctx, initRepo(t), remote, "authenticated", tokenValue)
		if hits.Load() == before {
			t.Error("untrusted request bypassed the CONNECT proxy")
		}
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "certificate") {
			t.Fatalf("want TLS certificate rejection through the same proxy without fixture CA, got %v", err)
		}
	})
	t.Run("ambient", func(t *testing.T) {
		repo := initRepo(t)
		helper := filepath.Join(root, "stored-helper")
		signerScript(t, helper, `
if test "$1" = get; then
  test -z "${GH_TOKEN+present}"
  test "$LC_ALL" = C
  echo filtered > "$0.called"
  printf 'username=stored\npassword=synthetic\n'
fi`)
		setHelper(t, repo, helper)
		t.Setenv("GIT_SSL_CAINFO", ca)
		push(t, repo, "ambient", server.URL+"/ambient/remote.git", "")
		if challenged.Load() == 0 || stored.Load() == 0 || signerFile(t, helper+".called") != "filtered\n" {
			t.Error("expected challenge, helper without GH_TOKEN and stored authentication")
		}
	})
	t.Run("SSH", func(t *testing.T) {
		shim := filepath.Join(root, "ssh")
		signerScript(t, shim, fmt.Sprintf("echo used > \"$0.called\"\nexec git upload-pack %q", bare))
		t.Setenv("GIT_SSH_COMMAND", shim)
		t.Setenv("GIT_SSH_VARIANT", "ssh")
		tip, err := gitops.RemoteBranchTipURL(ctx, initRepo(t), "ssh://127.0.0.1:1/remote.git", seedBranch, "")
		if err != nil || tip != seedTip || signerFile(t, shim+".called") != "used\n" {
			t.Fatalf("SSH shim did not serve the published tip: %v", err)
		}
	})
}
