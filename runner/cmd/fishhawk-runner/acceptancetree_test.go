package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
)

// acceptanceTreeRepo builds a dispatch checkout whose main branch carries
// keep.txt AND deleted.txt, plus an out-of-worktree merge-candidate commit (on
// branch "mc", not checked out anywhere) that DELETES deleted.txt. It returns the
// dispatch dir and the merge-candidate SHA. This is the exact #1881 shape: the
// dispatch checkout sits on main (deleted.txt present) while the merge candidate
// removes it, so evaluating a "no live references remain" criterion against the
// dispatch tree false-fails and against the merge-candidate tree passes.
func acceptanceTreeRepo(t *testing.T) (dispatch, mcSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dispatch = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dispatch
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dispatch, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dispatch, "deleted.txt"), []byte("gone soon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "main: keep + deleted")

	// The merge candidate deletes deleted.txt, committed on a branch we then
	// leave — so no worktree has it checked out (the #1881 precondition).
	git("checkout", "-q", "-b", "mc")
	git("rm", "-q", "deleted.txt")
	git("commit", "-q", "-m", "mc: delete deleted.txt")
	mcSHA = git("rev-parse", "HEAD")
	git("checkout", "-q", "main")
	return dispatch, mcSHA
}

// redirectAcceptanceTreeDir points acceptanceTreeDir at a throwaway temp dir so
// the provisioned checkout never lands in the shared /tmp path.
func redirectAcceptanceTreeDir(t *testing.T) {
	t.Helper()
	orig := acceptanceTreeDir
	acceptanceTreeDir = t.TempDir()
	t.Cleanup(func() { acceptanceTreeDir = orig })
}

func worktreeRegistered(t *testing.T, repoDir, target string) bool {
	t.Helper()
	out, err := exec.Command("git", "-C", repoDir, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatalf("worktree list: %v", err)
	}
	// canonWorktreePath resolves a missing leaf through its parent, so an
	// already-removed target under a symlinked temp dir (macOS /var ->
	// /private/var) still matches the realpath git registered.
	ct := canonWorktreePath(target)
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			if canonWorktreePath(strings.TrimSpace(p)) == ct {
				return true
			}
		}
	}
	return false
}

// TestAcceptanceTreePath pins the run/stage-keyed checkout path literal — the
// runner side of the byte-identical lockstep pair the prompt's AcceptanceTreePath
// mirrors (backend/internal/prompt/prompt.go). A drift on either side is caught
// by the paired literal tests.
func TestAcceptanceTreePath(t *testing.T) {
	orig := acceptanceTreeDir
	acceptanceTreeDir = "/tmp"
	defer func() { acceptanceTreeDir = orig }()
	const runID = "11111111-2222-3333-4444-555555555555"
	const stageID = "66666666-7777-8888-9999-000000000000"
	want := "/tmp/fishhawk-acceptance-tree-" + runID + "-" + stageID
	if got := acceptanceTreePath(runID, stageID); got != want {
		t.Errorf("acceptanceTreePath(%q,%q) = %q, want %q (the prompt mirrors this exact format)",
			runID, stageID, got, want)
	}
}

// TestProvisionAcceptanceTree_HappyPath is the cross-boundary integration test:
// provision the merge-candidate checkout from the dispatch clone and assert the
// deleted file is ABSENT in the provisioned checkout while still PRESENT in the
// dispatch checkout's main tree (the exact #1881 grep shape, now evaluated
// correctly), then teardown removes the directory and unregisters the worktree.
func TestProvisionAcceptanceTree_HappyPath(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	calls := recordGitChildren(t)
	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", func() []string {
		t.Fatal("provider called for an object present locally")
		return nil
	}, &log)
	assertGitChild(t, calls(), "worktree add", false)
	target := acceptanceTreePath("run1", "stage1")

	if _, err := os.Stat(target); err != nil {
		t.Fatalf("provisioned checkout missing at %q: %v\nlog:\n%s", target, err, log.String())
	}
	// The merge-candidate tree does NOT carry deleted.txt...
	if _, err := os.Stat(filepath.Join(target, "deleted.txt")); !os.IsNotExist(err) {
		t.Errorf("deleted.txt must be ABSENT in the merge-candidate checkout (err=%v)", err)
	}
	// ...but keep.txt is present (it is a real checkout of the head).
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Errorf("keep.txt must be present in the merge-candidate checkout: %v", err)
	}
	// The dispatch checkout's main tree still carries deleted.txt — the wrong
	// tree the #1881 false failure grepped.
	if _, err := os.Stat(filepath.Join(dispatch, "deleted.txt")); err != nil {
		t.Errorf("deleted.txt must remain in the dispatch checkout's main tree: %v", err)
	}
	if !strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Errorf("missing acceptance_tree_provisioned event:\n%s", log.String())
	}
	if !worktreeRegistered(t, dispatch, target) {
		t.Error("provisioned checkout is not a registered worktree")
	}

	teardown()
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("teardown must remove the checkout dir (err=%v)", err)
	}
	if worktreeRegistered(t, dispatch, target) {
		t.Error("teardown must unregister the worktree")
	}
	if !strings.Contains(log.String(), `"event":"acceptance_tree_removed"`) {
		t.Errorf("missing acceptance_tree_removed event:\n%s", log.String())
	}
}

// TestProvisionAcceptanceTree_EmptyHeadSHA: an empty merge-candidate expectation
// (pre-#1569 backend or an unresolvable lineage ledger) skips provisioning with
// acceptance_tree_skipped and returns a no-op teardown.
func TestProvisionAcceptanceTree_EmptyHeadSHA(t *testing.T) {
	dispatch, _ := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), dispatch, "", "run1", "stage1", nil, &log)
	if !strings.Contains(log.String(), `"event":"acceptance_tree_skipped"`) {
		t.Errorf("empty head SHA must emit acceptance_tree_skipped:\n%s", log.String())
	}
	if _, err := os.Stat(acceptanceTreePath("run1", "stage1")); !os.IsNotExist(err) {
		t.Error("no checkout must be provisioned for an empty head SHA")
	}
	teardown() // must be a safe no-op
}

// TestProvisionAcceptanceTree_NotAGitWorkTree: a dispatch dir that is not a git
// work tree (e.g. a GHA runner without a local checkout) skips provisioning.
func TestProvisionAcceptanceTree_NotAGitWorkTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	redirectAcceptanceTreeDir(t)
	notARepo := t.TempDir()
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), notARepo, "deadbeef", "run1", "stage1", nil, &log)
	if !strings.Contains(log.String(), `"event":"acceptance_tree_skipped"`) {
		t.Errorf("non-work-tree dispatch dir must emit acceptance_tree_skipped:\n%s", log.String())
	}
	if _, err := os.Stat(acceptanceTreePath("run1", "stage1")); !os.IsNotExist(err) {
		t.Error("no checkout must be provisioned when the dispatch dir is not a git work tree")
	}
	teardown()
}

// TestProvisionAcceptanceTree_ObjectUnfetchable: the head SHA is neither present
// locally nor fetchable (no reachable remote), so `worktree add` fails and the
// function warns with acceptance_tree_failed and returns a no-op teardown — the
// agent-spawn path proceeds unprovisioned (warn-and-proceed).
func TestProvisionAcceptanceTree_ObjectUnfetchable(t *testing.T) {
	dispatch, _ := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	// A syntactically-valid but absent SHA; no origin remote is configured, so
	// the bare-SHA fetch cannot resolve it.
	const missing = "0123456789abcdef0123456789abcdef01234567"
	teardown := provisionAcceptanceTree(context.Background(), dispatch, missing, "run1", "stage1", nil, &log)
	if !strings.Contains(log.String(), `"event":"acceptance_tree_failed"`) {
		t.Errorf("unfetchable object must emit acceptance_tree_failed:\n%s", log.String())
	}
	if strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Error("no checkout must be provisioned for an unfetchable object")
	}
	if _, err := os.Stat(acceptanceTreePath("run1", "stage1")); !os.IsNotExist(err) {
		t.Error("no checkout dir must exist for an unfetchable object")
	}
	teardown() // no-op
}

// TestProvisionAcceptanceTree_StaleLeftoverSwept: a leftover directory at the
// keyed path from a crashed prior run is swept, then the checkout is provisioned
// successfully.
func TestProvisionAcceptanceTree_StaleLeftoverSwept(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	target := acceptanceTreePath("run1", "stage1")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "stale.txt"), []byte("crash residue\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	defer teardown()
	if !strings.Contains(log.String(), `"event":"acceptance_tree_stale_swept"`) {
		t.Errorf("stale leftover must emit acceptance_tree_stale_swept:\n%s", log.String())
	}
	if !strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Errorf("checkout must be provisioned after the sweep:\n%s", log.String())
	}
	// The stale residue is gone and the real checkout content is present.
	if _, err := os.Stat(filepath.Join(target, "stale.txt")); !os.IsNotExist(err) {
		t.Errorf("stale residue must be swept (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Errorf("provisioned checkout content missing after sweep: %v", err)
	}
}

// TestProvisionAcceptanceTree_RegisteredMissingLeftoverReclaimed: the leftover
// is a REGISTERED worktree of the dispatch repo whose directory is gone (the
// runner was killed, then /tmp was cleaned). No directory exists for the
// os.Stat sweep to see, so only the unconditional targeted deregistration
// clears the registration; without it `git worktree add` refuses "missing but
// already registered worktree" and the agent runs unprovisioned.
func TestProvisionAcceptanceTree_RegisteredMissingLeftoverReclaimed(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	target := acceptanceTreePath("run1", "stage1")
	if out, err := exec.Command("git", "-C", dispatch, "worktree", "add", "--detach", target, mcSHA).CombinedOutput(); err != nil {
		t.Fatalf("seed leftover worktree: %v\n%s", err, out)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	if !worktreeRegistered(t, dispatch, target) {
		t.Fatal("fixture: the leftover must still be registered with its directory gone")
	}

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	defer teardown()
	if !strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Fatalf("a registered-but-missing leftover must be reclaimed before the add:\n%s", log.String())
	}
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Errorf("provisioned checkout content missing: %v", err)
	}
}

// TestProvisionAcceptanceTree_TeardownRemoveFallback: when `git worktree remove`
// fails (here forced by locking the worktree so a single --force is refused),
// teardown falls back to os.RemoveAll + the targeted deregisterWorktree
// (`git worktree remove --force --force <target>`) — the directory is removed
// AND the locked registration is unregistered (double force clears a locked
// entry), the rm_deregister variant is logged, and the stage outcome is never
// affected.
func TestProvisionAcceptanceTree_TeardownRemoveFallback(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	target := acceptanceTreePath("run1", "stage1")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("provision failed: %v\n%s", err, log.String())
	}
	// Lock the worktree so `git worktree remove --force` (single --force) is
	// refused, forcing the rm+deregister fallback.
	if out, err := exec.Command("git", "-C", dispatch, "worktree", "lock", target).CombinedOutput(); err != nil {
		t.Fatalf("git worktree lock: %v\n%s", err, out)
	}

	teardown()
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("fallback must remove the checkout dir despite the lock (err=%v)", err)
	}
	if !strings.Contains(log.String(), `"fallback":"rm_deregister"`) {
		t.Errorf("teardown remove failure must take the rm_deregister fallback:\n%s", log.String())
	}
	// The fallback must ALSO unregister the locked worktree — otherwise the
	// registration would persist in the dispatch repo's admin area and
	// acceptance_tree_removed would overclaim.
	if worktreeRegistered(t, dispatch, target) {
		t.Error("fallback must unregister the locked worktree, not leave a stranded registration")
	}
}

// TestProvisionAcceptanceTree_StaleSweepSparesHiddenForeignWorktree (#4281): the
// stale-leftover sweep deregisters only the keyed path, so a foreign worktree of
// the dispatch repo that is invisible while the sweep runs keeps its
// registration.
func TestProvisionAcceptanceTree_StaleSweepSparesHiddenForeignWorktree(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	ext, hide, restore := hiddenForeignWorktree(t, dispatch)
	var log strings.Builder

	target := acceptanceTreePath("run1", "stage1")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "stale.txt"), []byte("crash residue\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hide()
	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	restore()
	defer teardown()

	if !strings.Contains(log.String(), `"event":"acceptance_tree_stale_swept"`) {
		t.Fatalf("the sweep branch must run:\n%s", log.String())
	}
	assertForeignWorktreeSurvives(t, dispatch, ext)
}

// TestProvisionAcceptanceTree_TeardownFallbackSparesHiddenForeignWorktree
// (#4281): the lock-forced teardown fallback removes and deregisters the
// acceptance tree while a hidden foreign worktree keeps its registration.
func TestProvisionAcceptanceTree_TeardownFallbackSparesHiddenForeignWorktree(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	ext, hide, restore := hiddenForeignWorktree(t, dispatch)
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	target := acceptanceTreePath("run1", "stage1")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("provision failed: %v\n%s", err, log.String())
	}
	if out, err := exec.Command("git", "-C", dispatch, "worktree", "lock", target).CombinedOutput(); err != nil {
		t.Fatalf("git worktree lock: %v\n%s", err, out)
	}

	hide()
	teardown()
	restore()

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("fallback must remove the checkout dir (err=%v)", err)
	}
	if worktreeRegistered(t, dispatch, target) {
		t.Error("fallback must deregister the locked acceptance tree")
	}
	if !strings.Contains(log.String(), `"fallback":"rm_deregister"`) {
		t.Errorf("teardown must log the rm_deregister fallback:\n%s", log.String())
	}
	assertForeignWorktreeSurvives(t, dispatch, ext)
}

// stubAcceptanceTreeGitRemoveFails makes every `git worktree remove` the
// acceptance tree issues fail, passing every other command through to real git,
// so the teardown's deregistration sees the tree still registered.
func stubAcceptanceTreeGitRemoveFails(t *testing.T) {
	t.Helper()
	orig := acceptanceTreeGit
	acceptanceTreeGit = func(repoDir string) gitAdminRunner {
		passthrough := orig(repoDir)
		return func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "worktree" && args[1] == "remove" {
				return []byte("fatal: stub refuses remove"), exec.ErrNotFound
			}
			return passthrough(ctx, args...)
		}
	}
	t.Cleanup(func() { acceptanceTreeGit = orig })
}

// assertTeardownDeregisterFailed checks the teardown reported the stranded
// registration instead of overclaiming acceptance_tree_removed.
func assertTeardownDeregisterFailed(t *testing.T, log string) {
	t.Helper()
	if !strings.Contains(log, `"event":"acceptance_tree_teardown_failed"`) {
		t.Errorf("a failed deregistration must emit acceptance_tree_teardown_failed:\n%s", log)
	}
	if !strings.Contains(log, "; deregister: ") {
		t.Errorf("teardown_failed detail must carry the deregister error:\n%s", log)
	}
	if strings.Contains(log, `"event":"acceptance_tree_removed"`) {
		t.Errorf("teardown must not claim acceptance_tree_removed over a stranded registration:\n%s", log)
	}
}

// TestProvisionAcceptanceTree_TeardownDeregisterFailureReported (DD1c): when
// both removes fail and the listing still names the tree, the teardown emits
// acceptance_tree_teardown_failed with the "; deregister:" detail.
func TestProvisionAcceptanceTree_TeardownDeregisterFailureReported(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig := acceptanceTreeDir
	acceptanceTreeDir = resolved
	t.Cleanup(func() { acceptanceTreeDir = orig })
	stubAcceptanceTreeGitRemoveFails(t)
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	if !strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Fatalf("provision failed:\n%s", log.String())
	}
	teardown()
	assertTeardownDeregisterFailed(t, log.String())
}

// TestProvisionAcceptanceTree_TeardownDeregisterFailureReportedAliasPath
// (DD1b/c): the same stranded registration, with the tree named through a
// symlink alias whose leaf is gone after the RemoveAll. git registered the
// resolved path, so only parent-resolving canonicalization sees the match.
func TestProvisionAcceptanceTree_TeardownDeregisterFailureReportedAliasPath(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	_, alias := symlinkAlias(t)
	orig := acceptanceTreeDir
	acceptanceTreeDir = alias
	t.Cleanup(func() { acceptanceTreeDir = orig })
	stubAcceptanceTreeGitRemoveFails(t)
	var log strings.Builder

	teardown := provisionAcceptanceTree(context.Background(), dispatch, mcSHA, "run1", "stage1", nil, &log)
	if !strings.Contains(log.String(), `"event":"acceptance_tree_provisioned"`) {
		t.Fatalf("provision failed:\n%s", log.String())
	}
	teardown()
	assertTeardownDeregisterFailed(t, log.String())
}

// TestProvisionAcceptanceTree_TeardownSurvivesCancelledContext (DD2): the
// teardown runs on a detached context, so a stage context cancelled before the
// teardown still removes and deregisters the tree.
func TestProvisionAcceptanceTree_TeardownSurvivesCancelledContext(t *testing.T) {
	dispatch, mcSHA := acceptanceTreeRepo(t)
	redirectAcceptanceTreeDir(t)
	var log strings.Builder
	ctx, cancel := context.WithCancel(context.Background())

	teardown := provisionAcceptanceTree(ctx, dispatch, mcSHA, "run1", "stage1", nil, &log)
	target := acceptanceTreePath("run1", "stage1")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("provision failed: %v\n%s", err, log.String())
	}
	cancel()
	teardown()

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("teardown on a cancelled stage must still remove the tree (err=%v)\n%s", err, log.String())
	}
	if worktreeRegistered(t, dispatch, target) {
		t.Errorf("teardown on a cancelled stage must still deregister the tree:\n%s", log.String())
	}
}

// TestProvisionAcceptanceTree_FetchAuthEnv is the #1951 acceptance-tree object
// fetch auth test: when the merge-candidate object is ABSENT locally, the fetch
// runs and must carry the provider-supplied env-scoped auth — exactly one fresh
// Authorization header — despite a STALE persisted extraheader on the dispatch
// config. The dispatch checkout's origin points at a recording dumb-HTTP server;
// the merge-candidate SHA is absent, so the object-fetch path (git fetch origin
// <sha>) runs and issues a /info/refs GET whose auth is asserted.
func TestProvisionAcceptanceTree_FetchAuthEnv(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	const token = "ghs-acceptance-fetch-1951"
	wireAuth := "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	staleValue := "AUTHORIZATION: basic " +
		base64.StdEncoding.EncodeToString([]byte("x-access-token:stale-persisted"))
	redirectAcceptanceTreeDir(t)

	dir := t.TempDir()
	git := func(workdir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", workdir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Bare remote served over dumb HTTP by a recording server.
	seed := filepath.Join(dir, "seed")
	bare := filepath.Join(dir, "remote.git")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(seed, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(seed, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", "-A")
	git(seed, "commit", "-m", "seed")
	git(seed, "init", "--bare", bare)
	git(seed, "push", bare, "main")
	git(bare, "update-server-info")

	type recReq struct {
		path string
		auth []string
	}
	var mu sync.Mutex
	var requests []recReq
	fileSrv := http.FileServer(http.Dir(bare))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, recReq{path: r.URL.Path, auth: r.Header.Values("Authorization")})
		mu.Unlock()
		fileSrv.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// Dispatch checkout: a SEPARATE repo (not a clone), so the merge-candidate
	// object is absent locally and the fetch path runs. Its origin is the server.
	dispatch := filepath.Join(dir, "dispatch")
	if err := os.Mkdir(dispatch, 0o755); err != nil {
		t.Fatal(err)
	}
	git(dispatch, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dispatch, "local.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(dispatch, "add", "-A")
	git(dispatch, "commit", "-m", "dispatch initial")
	git(dispatch, "remote", "add", "origin", srv.URL)

	// Pre-plant a STALE extraheader on the dispatch config keyed to the server.
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	key := "http." + u.Scheme + "://" + u.Host + "/.extraheader"
	git(dispatch, "config", "--local", key, staleValue)

	// A syntactically-valid but absent SHA forces the object-fetch path.
	const missing = "0123456789abcdef0123456789abcdef01234567"
	var log strings.Builder
	calls := recordGitChildren(t)
	providers := 0
	teardown := provisionAcceptanceTree(context.Background(), dispatch, missing, "run1", "stage1",
		func() []string {
			providers++
			return gitops.AuthEnvForRemote(context.Background(), dispatch, gitops.DefaultRemote, token)
		}, &log)
	defer teardown()
	if providers != 1 {
		t.Errorf("provider called %d times on miss, want once", providers)
	}
	assertGitChild(t, calls(), "fetch origin "+missing, false)

	// The object fetch issued at least one /info/refs GET, and every one carried
	// EXACTLY the fresh token — the stale pre-planted header was reset, not sent
	// (a duplicate) nor left as the sole (wrong) credential.
	mu.Lock()
	reqs := append([]recReq(nil), requests...)
	mu.Unlock()
	var authed int
	for i, rq := range reqs {
		if !strings.HasSuffix(rq.path, "/info/refs") {
			continue
		}
		if len(rq.auth) == 0 {
			t.Errorf("request %d (%s) was UNauthenticated — the provider env did not reach the object fetch", i, rq.path)
			continue
		}
		authed++
		if len(rq.auth) != 1 {
			t.Errorf("request %d (%s) carried %d Authorization headers, want exactly 1 (stale header not reset → duplicate)", i, rq.path, len(rq.auth))
			continue
		}
		if rq.auth[0] != wireAuth {
			t.Errorf("request %d (%s) did not carry the fresh header", i, rq.path)
		}
	}
	if authed == 0 {
		t.Fatalf("object fetch issued no authenticated /info/refs request — provider env did not reach the fetch:\n%s", log.String())
	}
}

// TestProvisionAcceptanceTree_CredentialChallengeFailsFast is the DONE-MEANS
// arm for the non-interactive pin on the acceptance fetch through NewCommand
// (E45.80 / #3613): the object fetch meets a
// listener that CHALLENGES for credentials (401 + WWW-Authenticate) with NO
// credential supplied, and must return promptly with
// acceptance_tree_fetch_failed carrying git's `terminal prompts disabled`
// wording — warn-and-proceed preserved, never a stage failure and never a
// blocked prompt.
//
// The credential challenge is load-bearing: a connection REFUSAL would fail
// identically with or without the pin (operator approval condition 1).
//
// SAFETY: this is NOT a counterfactual vehicle. With the pin deleted on a
// tty-bearing host git PROMPTS, the test's process group takes SIGTTIN and
// `go test` STOPS rather than fails — the defect itself. The deterministic
// vehicle is gitops' TestRunOutEnv_PinsNonInteractive.
func TestProvisionAcceptanceTree_CredentialChallengeFailsFast(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Neutralize the credential HELPER only (osxkeychain lives in the SYSTEM
	// config on macOS). GIT_CONFIG_GLOBAL is left as runTestMain set it (the
	// #3503 maintenance pin); GIT_TERMINAL_PROMPT is deliberately NOT set
	// here — the production pin is the control under test.
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	redirectAcceptanceTreeDir(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	dir := t.TempDir()
	dispatch := filepath.Join(dir, "dispatch")
	if err := os.Mkdir(dispatch, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dispatch}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dispatch, "local.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-m", "dispatch initial")
	git("remote", "add", "origin", srv.URL)

	// A syntactically-valid but absent SHA forces the object-fetch path.
	const missing = "0123456789abcdef0123456789abcdef01234567"
	// The bound is RETURNING-AT-ALL, not a latency assertion (#1984).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var log strings.Builder
	// A nil provider means no credential at all — the challenge is
	// unsatisfiable, so only the env pin can stop git prompting for one.
	teardown := provisionAcceptanceTree(ctx, dispatch, missing, "run1", "stage1", nil, &log)
	defer teardown()
	if ctx.Err() != nil {
		t.Fatalf("the object fetch did not return within the bound — it blocked rather than failing:\n%s", log.String())
	}

	logged := log.String()
	if !strings.Contains(logged, `"event":"acceptance_tree_fetch_failed"`) {
		t.Fatalf("want acceptance_tree_fetch_failed in:\n%s", logged)
	}
	if !strings.Contains(logged, "terminal prompts disabled") {
		t.Errorf("fetch detail must carry git's `terminal prompts disabled` wording (emitted only under GIT_TERMINAL_PROMPT=0):\n%s", logged)
	}
	// Warn-and-proceed: the fetch failure flows into the worktree-add failure,
	// which warns and returns a no-op teardown — never a stage failure.
	if !strings.Contains(logged, `"event":"acceptance_tree_failed"`) {
		t.Errorf("want the warn-and-proceed acceptance_tree_failed line in:\n%s", logged)
	}
}

// TestProvisionAcceptanceTree_RebasedHead_ExcludesRetiredScenarios is the
// runner half of #4874 over a real git repository: base commit B retires
// scenario X in retired.yaml, and M merges the run head S with B (the commit a
// Fishhawk rebase records). Provisioning the tree at M and loading the replay
// corpus excludes X (RetiredExcluded 1); provisioning at the un-advanced seed
// S does not (RetiredExcluded 0, the incident's retired_excluded 0). The pair
// is discriminating: only the head the server now serves sees the retirement.
func TestProvisionAcceptanceTree_RebasedHead_ExcludesRetiredScenarios(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const scenarioID = "scenario:issue-7/x"
	retiredRel := scenario.CorpusDir + "/" + scenario.RetiredFile
	git("init", "-q", "--initial-branch=main")
	write("acceptance/scenarios/issue-7/x.yaml", scenarioYAML(scenarioID, 7, 70, "r0", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)))
	write(retiredRel, "retired: []\n")
	git("add", "-A")
	git("commit", "-q", "-m", "root: corpus with scenario X")

	// The run head S, on its own branch.
	git("checkout", "-q", "-b", "run")
	write("feature.txt", "run change\n")
	git("add", "-A")
	git("commit", "-q", "-m", "S: run change")
	seedS := git("rev-parse", "HEAD")

	// The base advance B retires X.
	git("checkout", "-q", "main")
	write(retiredRel, "retired:\n  - id: "+scenarioID+"\n    reason: behaviour replaced\n    run_id: r0\n    pr: 70\n    retired_at: \"2026-09-02T00:00:00Z\"\n")
	git("add", "-A")
	git("commit", "-q", "-m", "B: retire X")

	// M merges S with B, the commit a clean branch_rebased row names.
	git("checkout", "-q", "run")
	git("merge", "-q", "--no-ff", "-m", "M: merge main into run", "main")
	mergeM := git("rev-parse", "HEAD")
	if got := git("rev-parse", mergeM+"^1"); got != seedS {
		t.Fatalf("assert: M's first parent = %s, want S %s", got, seedS)
	}
	git("checkout", "-q", "main")

	redirectAcceptanceTreeDir(t)
	excludedAt := func(head, stageID string) int {
		t.Helper()
		var log strings.Builder
		teardown := provisionAcceptanceTree(context.Background(), repo, head, "run1", stageID, nil, &log)
		defer teardown()
		target := acceptanceTreePath("run1", stageID)
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("provisioned tree missing at %q: %v\nlog:\n%s", target, err, log.String())
		}
		set, _, err := loadReplayCorpus(target, nil, replayCorpusConfig{maxScenarios: 10}, "run1", &log)
		if err != nil {
			t.Fatalf("loadReplayCorpus at %s: %v\nlog:\n%s", head, err, log.String())
		}
		if set.CorpusSize+set.RetiredExcluded == 0 {
			t.Fatalf("loadReplayCorpus at %s found no scenario at all: %+v", head, set)
		}
		return set.RetiredExcluded
	}
	if got := excludedAt(mergeM, "stage-m"); got != 1 {
		t.Errorf("RetiredExcluded at the rebased head M = %d, want 1 (B's retirement is in M's tree)", got)
	}
	if got := excludedAt(seedS, "stage-s"); got != 0 {
		t.Errorf("RetiredExcluded at the seed S = %d, want 0 (the un-advanced tree lacks B's retirement)", got)
	}
}

// A credential helper still runs on this fetch and sees the runner's header.
func TestProvisionAcceptanceTree_HidesFetchCredential(t *testing.T) {
	redirectAcceptanceTreeDir(t)
	const token = "synthetic-token-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	repo, _, _ := verifiedTreeRepo(t)
	tgit(t, repo, "remote", "set-url", "origin", srv.URL)
	tgit(t, repo, "config", "credential.helper", "!echo helper-ran >&2; git config --get-all http."+srv.URL+"/.extraheader >&2; :")
	var log strings.Builder
	provisionAcceptanceTree(t.Context(), repo, "0123456789abcdef0123456789abcdef01234567", "run1", "stage1", func() []string {
		return gitops.AuthEnvForRemote(t.Context(), repo, gitops.DefaultRemote, token)
	}, &log)()
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	if got := log.String(); !strings.Contains(got, "helper-ran") || !strings.Contains(got, "[REDACTED:push-credential]") || strings.Contains(got, b64) {
		t.Fatal("fetch log lacks the helper's output or the redaction, or shows the credential")
	}
}
