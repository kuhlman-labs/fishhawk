package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ensureCommitFixture builds a bare origin with one commit on main and a
// local clone of it, returning (local, bare, mainTip).
func ensureCommitFixture(t *testing.T) (local, bare, tip string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	seed := initRepo(t)
	bare = filepath.Join(dir, "origin.git")
	mustGit(t, dir, "clone", "--bare", "--quiet", seed, bare)
	local = filepath.Join(dir, "local")
	mustGit(t, dir, "clone", "--quiet", bare, local)
	return local, bare, mustGitOut(t, local, "rev-parse", "HEAD")
}

// commitExists reads the clone's object store directly: the committed state
// EnsureCommit is meant to change.
func commitExists(dir, sha string) bool {
	cmd := exec.Command("git", "cat-file", "-e", sha+"^{commit}")
	cmd.Dir = dir
	return cmd.Run() == nil
}

// TestEnsureCommit_RefusesNonObjectID pins the object-id validation. Every
// refused value RESOLVES in the fixture (main and the abbreviated or uppercase
// tip all name the local commit), so with the validation deleted the
// presence probe succeeds and EnsureCommit returns nil; the option-shaped
// value would reach `git fetch` as --upload-pack and create the marker.
func TestEnsureCommit_RefusesNonObjectID(t *testing.T) {
	local, _, tip := ensureCommitFixture(t)
	marker := filepath.Join(t.TempDir(), "upload-pack-ran")
	for name, sha := range map[string]string{
		"ref name":      "main",
		"abbreviated":   tip[:7],
		"uppercase":     strings.ToUpper(tip),
		"option-shaped": "--upload-pack=touch " + marker,
		"empty":         "",
	} {
		t.Run(name, func(t *testing.T) {
			err := EnsureCommit(context.Background(), local, "origin", sha, "")
			if err == nil || !strings.Contains(err.Error(), "not a full lowercase hex object id") {
				t.Fatalf("EnsureCommit(%q) = %v, want the object-id refusal", sha, err)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatalf("marker %s exists: an option-shaped value reached git", marker)
			}
		})
	}
}

// TestEnsureCommit_PresentLocallyMakesNoFetch: a commit already present
// returns nil and runs no `git fetch`. git itself skips connecting to the
// remote when every wanted oid is already local, so a failing remote cannot
// observe the fetch; GIT_TRACE (inherited by every gitops child) records each
// git command run, and the assertion reads that trace.
func TestEnsureCommit_PresentLocallyMakesNoFetch(t *testing.T) {
	local, _, tip := ensureCommitFixture(t)
	mustGit(t, local, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "no-such-remote.git"))
	trace := filepath.Join(t.TempDir(), "git-trace")
	t.Setenv("GIT_TRACE", trace)
	if err := EnsureCommit(context.Background(), local, "origin", tip, ""); err != nil {
		t.Fatalf("EnsureCommit(present) = %v, want nil with no fetch", err)
	}
	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("read GIT_TRACE: %v", err)
	}
	if !strings.Contains(string(raw), "cat-file") {
		t.Fatalf("PRECONDITION: the trace records no cat-file probe, so it observes nothing:\n%s", raw)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "built-in: git") && strings.Contains(line, " fetch ") {
			t.Errorf("EnsureCommit ran a fetch for a commit already present: %s", line)
		}
	}
}

// TestEnsureCommit_FetchesCommitBySHA: the commit exists ONLY on origin, on a
// branch pushed after the local clone was made, so only the by-SHA fetch can
// bring it. The assertion reads the local object store after the call, and
// no ref or FETCH_HEAD is written.
func TestEnsureCommit_FetchesCommitBySHA(t *testing.T) {
	local, bare, _ := ensureCommitFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, filepath.Dir(other), "clone", "--quiet", bare, other)
	mustGit(t, other, "config", "user.name", "other")
	mustGit(t, other, "config", "user.email", "other@example.com")
	mustGit(t, other, "checkout", "--quiet", "-b", "later")
	if err := os.WriteFile(filepath.Join(other, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, other, "add", "-A")
	mustGit(t, other, "commit", "--quiet", "-m", "later")
	want := mustGitOut(t, other, "rev-parse", "HEAD")
	mustGit(t, other, "push", "--quiet", "origin", "later")
	if commitExists(local, want) {
		t.Fatalf("PRECONDITION: %s is already in the local clone", want)
	}

	if err := EnsureCommit(context.Background(), local, "", want, ""); err != nil {
		t.Fatalf("EnsureCommit(origin-only) = %v, want nil", err)
	}
	if !commitExists(local, want) {
		t.Fatalf("commit %s absent from the local clone after EnsureCommit", want)
	}
	if out := mustGitOut(t, local, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/later"); out != "" {
		t.Errorf("EnsureCommit wrote a tracking ref %q; it must write no ref", out)
	}
	if _, err := os.Stat(filepath.Join(local, ".git", "FETCH_HEAD")); err == nil {
		t.Errorf("EnsureCommit wrote FETCH_HEAD; it must pass --no-write-fetch-head")
	}
}

// TestEnsureCommit_AbsentEverywhereErrors: a well-formed id present nowhere is
// a wrapped error naming the sha, never nil.
func TestEnsureCommit_AbsentEverywhereErrors(t *testing.T) {
	local, _, _ := ensureCommitFixture(t)
	absent := strings.Repeat("ab", 20)
	err := EnsureCommit(context.Background(), local, "origin", absent, "")
	if err == nil || !strings.Contains(err.Error(), absent) {
		t.Fatalf("EnsureCommit(absent) = %v, want an error naming %s", err, absent)
	}
	if commitExists(local, absent) {
		t.Fatalf("PRECONDITION broken: %s resolves", absent)
	}
}
