package gitops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// runReal initializes a git repo on disk and exercises CommitAndPush
// end-to-end, with origin pointed at a bare local repo so push
// actually completes. HTTPS auth is the calling environment's
// concern (actions/checkout's extraheader in production); these
// tests only exercise the local-bare-repo path.
func TestCommitAndPush_RealRepo_HappyPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	// Bare remote so `push` works without network.
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	// Agent-style modification.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/test/branch",
		CommitMessage: "Test commit\n\nMulti-line body.",
		RemoteURL:     bare,
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	if res.NoChanges {
		t.Error("expected NoChanges=false on dirty tree")
	}
	if res.HeadSHA == "" {
		t.Error("HeadSHA empty")
	}
	if res.BaseSHA == "" {
		t.Error("BaseSHA empty")
	}
	if res.HeadSHA == res.BaseSHA {
		t.Error("HeadSHA should differ from BaseSHA after a commit")
	}
	// TreeSHA is the pushed commit's tree object hash (#960).
	if res.TreeSHA == "" {
		t.Error("TreeSHA empty")
	}
	if got := mustGitOut(t, repo, "rev-parse", res.HeadSHA+"^{tree}"); got != res.TreeSHA {
		t.Errorf("TreeSHA = %q, want rev-parse %s^{tree} = %q", res.TreeSHA, res.HeadSHA, got)
	}

	// Verify the branch landed in the bare remote.
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/test/branch").Output()
	if err != nil {
		t.Fatalf("verify branch in bare: %v", err)
	}
	if strings.TrimSpace(string(out)) != res.HeadSHA {
		t.Errorf("bare branch sha = %q, want %q", strings.TrimSpace(string(out)), res.HeadSHA)
	}
}

// TestCommitAndPush_AppBotAuthorIdentity is the consumer→git boundary of
// the #722 seam: when the backend-resolved App bot identity is threaded
// through AuthorName/AuthorEmail, the produced commit must carry exactly
// that author name and the `<id>+<slug>[bot]@users.noreply.github.com`
// email, so App-backed commits attribute to the App's bot account.
func TestCommitAndPush_AppBotAuthorIdentity(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const (
		wantName  = "fishhawk[bot]"
		wantEmail = "41898282+fishhawk[bot]@users.noreply.github.com"
	)
	p := &Pusher{}
	if _, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/test/identity",
		CommitMessage: "Identity commit",
		RemoteURL:     bare,
		AuthorName:    wantName,
		AuthorEmail:   wantEmail,
	}); err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}

	gotName := mustGitOut(t, repo, "log", "-1", "--format=%an")
	gotEmail := mustGitOut(t, repo, "log", "-1", "--format=%ae")
	if gotName != wantName {
		t.Errorf("commit author name = %q, want %q", gotName, wantName)
	}
	if gotEmail != wantEmail {
		t.Errorf("commit author email = %q, want %q", gotEmail, wantEmail)
	}
}

func TestCommitAndPush_NoChangesShortCircuits(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	p := &Pusher{}
	// Working tree is clean; CommitAndPush should short-circuit
	// without trying to push (which would fail without a remote).
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/should-not-be-created",
		CommitMessage: "x",
		RemoteURL:     "https://example.com/x/y",
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	if !res.NoChanges {
		t.Error("expected NoChanges=true on clean tree")
	}
	if res.HeadSHA != "" {
		t.Errorf("HeadSHA = %q, want empty when no changes", res.HeadSHA)
	}
	if res.TreeSHA != "" {
		t.Errorf("TreeSHA = %q, want empty when no changes", res.TreeSHA)
	}
	if res.BaseSHA == "" {
		t.Error("BaseSHA should still be populated even on no-changes")
	}

	// Branch should NOT exist in the local repo (we short-circuited
	// before checkout).
	out, _ := exec.Command("git", "-C", repo, "branch", "--list", "fishhawk/should-not-be-created").Output()
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("branch was created on no-changes path: %q", out)
	}
}

// TestTreeSHA_MetadataIndependent guards the verified-SHA invariant's core
// git assumption (#960): `git rev-parse <rev>^{tree}` peels a commit to its
// tree object hash (gitrevisions(7)), and that hash is content-addressed —
// it depends only on the snapshot (content + modes + paths), never on commit
// message, author, or timestamp. Two commits with identical content but
// different metadata must yield EQUAL ^{tree} hashes (so the gates' verdict
// transfers from the throwaway commit to the differently-authored real
// commit), and a content change must yield a DIFFERENT hash.
func TestTreeSHA_MetadataIndependent(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "one")
	mustGit(t, repo, "config", "user.email", "one@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("same content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "first message")
	treeA := mustGitOut(t, repo, "rev-parse", "HEAD^{tree}")

	// Same snapshot, entirely different commit metadata.
	mustGit(t, repo, "checkout", "--orphan", "other")
	mustGit(t, repo, "config", "user.name", "two")
	mustGit(t, repo, "config", "user.email", "two@example.com")
	mustGit(t, repo, "add", "-A")
	cmd := exec.Command("git", "-C", repo, "commit", "-m", "completely different message")
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_DATE=2005-04-07T22:13:13Z",
		"GIT_COMMITTER_DATE=2005-04-07T22:13:13Z")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("orphan commit: %v\n%s", err, out)
	}
	treeB := mustGitOut(t, repo, "rev-parse", "HEAD^{tree}")
	if treeA != treeB {
		t.Errorf("identical content must yield equal tree hashes: %q vs %q", treeA, treeB)
	}

	// A content change must move the tree hash.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("different content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "content change")
	if treeC := mustGitOut(t, repo, "rev-parse", "HEAD^{tree}"); treeC == treeA {
		t.Errorf("changed content must yield a different tree hash, both %q", treeC)
	}
}

func TestCommitAndPush_RejectsBadInputs(t *testing.T) {
	cases := map[string]CommitAndPushArgs{
		"missing repo dir":   {Branch: "b", RemoteURL: "https://x/y/z"},
		"missing branch":     {RepoDir: ".", RemoteURL: "https://x/y/z"},
		"missing remote URL": {RepoDir: ".", Branch: "b"},
	}
	p := &Pusher{}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := p.CommitAndPush(context.Background(), args)
			if err == nil {
				t.Error("expected error")
			}
		})
	}
}

// TestStageScoped_StagesDeclaredExcludesStray is the #581 gating test:
// given one declared file plus one undeclared stray file, scope-bounded
// staging stages exactly the declared path and reports the stray as
// drift without staging it. Fails if per-path staging pulled in the
// stray or if drift exclusion regressed.
func TestStageScoped_StagesDeclaredExcludesStray(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// Declared modification + an undeclared untracked stray.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"README.md"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}

	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	if staged != "README.md" {
		t.Errorf("staged files = %q, want only README.md", staged)
	}
	if len(drift) != 1 || drift[0] != "stray.pid" {
		t.Errorf("drift = %v, want [stray.pid]", drift)
	}
}

// TestStageScoped_StagesFileInBrandNewDir is the #691 gating test: when a
// declared file lives inside an entirely-untracked new directory, plain
// `git status --porcelain` collapses the directory to one entry that
// matches no file-level scope path, so the declared file never stages and
// the stage fails as a false category-B. The -uall flag enumerates the
// untracked files individually so the declared one matches and stages
// while its undeclared sibling is still surfaced as drift.
func TestStageScoped_StagesFileInBrandNewDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// A brand-new, entirely-untracked directory with two files: one
	// declared in scope, one undeclared sibling.
	newDir := filepath.Join(repo, "pkg", "budget")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "budget.go"), []byte("package budget\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "extra.go"), []byte("package budget\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"pkg/budget/budget.go"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}

	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	if staged != "pkg/budget/budget.go" {
		t.Errorf("staged files = %q, want only pkg/budget/budget.go", staged)
	}
	if len(drift) != 1 || drift[0] != "pkg/budget/extra.go" {
		t.Errorf("drift = %v, want [pkg/budget/extra.go]", drift)
	}
}

// TestStageScoped_DirPrefixStagesFolderContents is the #824 gating test: a
// trailing-slash scope entry is a folded DIRECTORY whose created files should
// all stage, so a directory the operator names via add_scope_files actually
// reaches the commit. A file created OUTSIDE the prefix is still drift, and
// the exact-match entries keep their precise behavior.
func TestStageScoped_DirPrefixStagesFolderContents(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// Two created files under a folded directory plus an out-of-prefix stray.
	newDir := filepath.Join(repo, "testdata", "corpus", "newcase")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "input.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "expected.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"testdata/corpus/newcase/"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}

	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	want := "testdata/corpus/newcase/expected.json\ntestdata/corpus/newcase/input.json"
	if staged != want {
		t.Errorf("staged files = %q, want %q", staged, want)
	}
	if len(drift) != 1 || drift[0] != "stray.pid" {
		t.Errorf("drift = %v, want [stray.pid]", drift)
	}
}

// TestStageScoped_ExactEntryDoesNotPrefixMatch pins the #824 condition that the
// trailing-slash directory matching must NOT bleed into exact-path entries: a
// plain (non-slash) scope entry stays exact-match, so a declared file must not
// prefix-match a sibling that shares its name as a prefix (foo/bar.go must not
// stage foo/bar.go.bak).
func TestStageScoped_ExactEntryDoesNotPrefixMatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	dir := filepath.Join(repo, "foo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bar.go"), []byte("package foo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bar.go.bak"), []byte("backup\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"foo/bar.go"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}

	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	if staged != "foo/bar.go" {
		t.Errorf("staged files = %q, want only foo/bar.go", staged)
	}
	if len(drift) != 1 || drift[0] != "foo/bar.go.bak" {
		t.Errorf("drift = %v, want [foo/bar.go.bak] (sibling must not prefix-match)", drift)
	}
}

// TestUntrackedPaths_IsolatesCreatedFromModified is the #818 gate seam:
// UntrackedPaths must return only the brand-new (untracked) candidates, not
// a modified-but-tracked one — that distinction is what lets the fix-up gate
// hard-fail on a created out-of-scope file while leaving modified-out-of-scope
// drift flag-only (ADR-027).
func TestUntrackedPaths_IsolatesCreatedFromModified(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// Modify the tracked README (out-of-scope, but tracked → modified) and
	// create a brand-new untracked out-of-scope file.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "newfile.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	created, err := UntrackedPaths(context.Background(), repo, []string{"README.md", "newfile.go"})
	if err != nil {
		t.Fatalf("UntrackedPaths: %v", err)
	}
	if len(created) != 1 || created[0] != "newfile.go" {
		t.Errorf("created = %v, want [newfile.go] (modified-tracked README excluded)", created)
	}

	// No candidate untracked → empty.
	none, err := UntrackedPaths(context.Background(), repo, []string{"README.md"})
	if err != nil {
		t.Fatalf("UntrackedPaths (none): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("created = %v, want empty when no candidate is untracked", none)
	}

	// Empty candidates → empty, no git invocation needed.
	if got, err := UntrackedPaths(context.Background(), repo, nil); err != nil || len(got) != 0 {
		t.Errorf("UntrackedPaths(nil) = %v, %v; want empty, nil", got, err)
	}
}

// TestErrFixupCreatedOutOfScope_WrapsGeneralSentinel pins the error-wrapping
// relationship the runner's category-B classification relies on (#825):
// ErrFixupCreatedOutOfScope is a specialization that wraps ErrCreatedOutOfScope,
// so a single errors.Is(err, ErrCreatedOutOfScope) check matches both the
// open-PR and fix-up wrapped errors. The reverse must NOT hold — the general
// sentinel is not the fix-up specialization.
func TestErrFixupCreatedOutOfScope_WrapsGeneralSentinel(t *testing.T) {
	if !errors.Is(ErrFixupCreatedOutOfScope, ErrCreatedOutOfScope) {
		t.Error("ErrFixupCreatedOutOfScope must wrap ErrCreatedOutOfScope")
	}
	if errors.Is(ErrCreatedOutOfScope, ErrFixupCreatedOutOfScope) {
		t.Error("ErrCreatedOutOfScope must NOT match the fix-up specialization")
	}
}

// TestCommitAndPush_ScopeBounded_CommitsOnlyDeclared exercises the full
// commit boundary: the stray file is excluded from the commit and
// surfaced as ScopeDrift while still left dirty in the working tree.
func TestCommitAndPush_ScopeBounded_CommitsOnlyDeclared(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/scope/branch",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	if res.NoChanges {
		t.Error("expected NoChanges=false (README.md is in scope and dirty)")
	}
	if len(res.ScopeDrift) != 1 || res.ScopeDrift[0] != "stray.pid" {
		t.Errorf("ScopeDrift = %v, want [stray.pid]", res.ScopeDrift)
	}
	// The commit touched exactly the declared path.
	committed := mustGitOut(t, repo, "diff", "--name-only", res.BaseSHA, res.HeadSHA)
	if committed != "README.md" {
		t.Errorf("committed files = %q, want only README.md", committed)
	}
	// The stray file stays dirty in the working tree (excluded, not lost).
	status := mustGitOut(t, repo, "status", "--porcelain")
	if !strings.Contains(status, "stray.pid") {
		t.Errorf("stray.pid should still be dirty in the working tree; status = %q", status)
	}
}

// TestCommitAndPush_ScopeBounded_AllStrayIsNoChanges covers the case
// where every dirty file is out of scope: nothing is staged, so the
// commit is short-circuited as NoChanges rather than failing, and the
// strays are reported as drift.
func TestCommitAndPush_ScopeBounded_AllStrayIsNoChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/scope/none",
		CommitMessage: "should not commit",
		RemoteURL:     "https://example.com/x/y",
		ScopeFiles:    []string{"README.md"},
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	if !res.NoChanges {
		t.Error("expected NoChanges=true when all dirty files are out of scope")
	}
	if len(res.ScopeDrift) != 1 || res.ScopeDrift[0] != "stray.pid" {
		t.Errorf("ScopeDrift = %v, want [stray.pid]", res.ScopeDrift)
	}
}

// TestCommitAndPush_PreStagedOutOfScopeBinaryExcluded is the #980 regression
// test reproducing the incident shape (run 4c2c6374): an in-scope edit plus an
// out-of-scope untracked binary that the agent PRE-STAGED with its own
// `git add`. Before the StageScoped mixed reset, the binary stayed in the
// index — `git commit` commits the index — so it landed in the commit while
// ScopeDrift reported it as excluded. The commit's diff-tree path set must
// exactly equal the in-scope paths, the drift must name the binary, and the
// two must agree (report == commit content). Fails on pre-#980 code.
func TestCommitAndPush_PreStagedOutOfScopeBinaryExcluded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	// In-scope edit + an out-of-scope "binary" the agent built AND staged.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := "cmd/tool/tool"
	if err := os.MkdirAll(filepath.Join(repo, "cmd", "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, binPath), []byte("\x7fELF fake binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", binPath)

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/scope/prestaged",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}

	// The commit's content is exactly the in-scope set — the pre-staged
	// binary must NOT have ridden into it.
	committed := mustGitOut(t, repo, "diff-tree", "-r", "--no-commit-id", "--name-only", res.HeadSHA)
	if committed != "README.md" {
		t.Errorf("committed paths = %q, want exactly README.md (pre-staged binary excluded)", committed)
	}
	// The exclusion report names the binary…
	if len(res.ScopeDrift) != 1 || res.ScopeDrift[0] != binPath {
		t.Errorf("ScopeDrift = %v, want [%s]", res.ScopeDrift, binPath)
	}
	// …and report and commit content agree: nothing reported excluded is in
	// the commit (the #980 disagreement).
	for _, d := range res.ScopeDrift {
		if strings.Contains(committed, d) {
			t.Errorf("drift path %q reported excluded but present in commit content %q", d, committed)
		}
	}
	// The binary survives in the working tree as untracked again — excluded,
	// not lost, and visible to the #818 gate's `git ls-files --others`.
	status := mustGitOut(t, repo, "status", "--porcelain", "-uall")
	if !strings.Contains(status, "?? "+binPath) {
		t.Errorf("binary should be untracked after the commit; status = %q", status)
	}
}

// TestStageScoped_PreStagedUndeclaredIsUnstaged pins the StageScoped half of
// #980 in isolation: a file the agent pre-staged with its own `git add` but
// did not declare must be absent from the index after StageScoped (mixed
// reset → index == HEAD + declared set) and present in the drift report.
func TestStageScoped_PreStagedUndeclaredIsUnstaged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "artifact.bin"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "artifact.bin")

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"README.md"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}

	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	if staged != "README.md" {
		t.Errorf("staged files = %q, want only README.md (pre-staged artifact.bin unstaged)", staged)
	}
	if len(drift) != 1 || drift[0] != "artifact.bin" {
		t.Errorf("drift = %v, want [artifact.bin]", drift)
	}
}

// TestStageScoped_PostSoftResetStagedEntry exercises the verify-fix-loop
// entry condition (#980 approval condition 1): runVerifyFixLoop's iterations
// call StageScoped, make a THROWAWAY commit, and undo it with `git reset
// --soft HEAD~1` — which leaves the scope files STAGED. The next StageScoped
// call (next iteration, or the real CommitAndPush) therefore enters with a
// staged index, not a clean one; the mixed reset must be idempotent there:
// re-partition and re-stage the declared set, keep classifying the stray as
// drift, and produce a commit containing exactly the declared paths.
func TestStageScoped_PostSoftResetStagedEntry(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	// Iteration 1: stage scope-only, throwaway commit, soft reset — the
	// verify-fix loop's exact sequence (StageScoped → commitVerifyWIP →
	// gitResetSoftHEAD1).
	if _, err := p.StageScoped(context.Background(), repo, []string{"README.md"}); err != nil {
		t.Fatalf("StageScoped (iteration 1): %v", err)
	}
	mustGit(t, repo, "commit", "--no-verify", "-m", "WIP verify throwaway")
	mustGit(t, repo, "reset", "--soft", "HEAD~1")

	// Entry state for iteration 2: README.md is STAGED (soft reset preserves
	// the index), stray.pid untracked.
	if staged := mustGitOut(t, repo, "diff", "--cached", "--name-only"); staged != "README.md" {
		t.Fatalf("precondition: staged = %q, want README.md staged after reset --soft", staged)
	}

	// Iteration 2 entry: StageScoped from the STAGED state must be idempotent.
	drift, err := p.StageScoped(context.Background(), repo, []string{"README.md"})
	if err != nil {
		t.Fatalf("StageScoped (post-soft-reset entry): %v", err)
	}
	staged := mustGitOut(t, repo, "diff", "--cached", "--name-only")
	if staged != "README.md" {
		t.Errorf("staged files = %q, want only README.md after re-entry", staged)
	}
	if len(drift) != 1 || drift[0] != "stray.pid" {
		t.Errorf("drift = %v, want [stray.pid] on re-entry", drift)
	}

	// The re-staged index commits exactly the declared path.
	mustGit(t, repo, "commit", "--no-verify", "-m", "real commit")
	committed := mustGitOut(t, repo, "diff-tree", "-r", "--no-commit-id", "--name-only", "HEAD")
	if committed != "README.md" {
		t.Errorf("committed paths = %q, want exactly README.md", committed)
	}
}

// TestAssertCommitInScope_NamesViolatingPath drives the post-commit
// out-of-scope assertion (#980) directly against a raw-git crafted commit
// that bypasses StageScoped — the only way to produce the violation the
// assertion guards against. The crafted commit is PARENTED (initRepo's
// initial commit is the parent), matching the commit shape the staging path
// produces, so the diff-tree invocation is confirmed against the real shape.
// The returned error must wrap ErrCommitOutOfScope and name the violating
// path; a fully-declared commit must pass.
func TestAssertCommitInScope_NamesViolatingPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "undeclared.bin"), []byte("oops"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "crafted out-of-scope commit")
	head := mustGitOut(t, repo, "rev-parse", "HEAD")

	p := &Pusher{}
	err := p.assertCommitInScope(context.Background(), repo, head, []string{"README.md"})
	if !errors.Is(err, ErrCommitOutOfScope) {
		t.Fatalf("assertCommitInScope = %v, want ErrCommitOutOfScope", err)
	}
	if !strings.Contains(err.Error(), "undeclared.bin") {
		t.Errorf("error %q must name the violating path undeclared.bin", err.Error())
	}
	if strings.Contains(err.Error(), "README.md") {
		t.Errorf("error %q must not name the declared in-scope path", err.Error())
	}

	// A commit whose every path is declared passes.
	if err := p.assertCommitInScope(context.Background(), repo, head, []string{"README.md", "undeclared.bin"}); err != nil {
		t.Errorf("assertCommitInScope (all declared) = %v, want nil", err)
	}
}

// TestUntrackedPaths_SeesPreStagedFileAfterStageScoped pins the #818-reach
// half of #980: `git ls-files --others` excludes index-resident files, so a
// net-new out-of-scope file the agent pre-staged was invisible to the
// created-out-of-scope gate (the run died later on the #960 tree-mismatch
// path instead of ErrCreatedOutOfScope naming the file). After StageScoped's
// mixed reset the file is untracked again and the gate sees it. Passes
// trivially without StageScoped's reset only if the file was never staged —
// the pre-staging here is what makes it the regression.
func TestUntrackedPaths_SeesPreStagedFileAfterStageScoped(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "newfile.bin"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "newfile.bin")

	// Pre-staged → in the index → invisible to ls-files --others (the gap).
	before, err := UntrackedPaths(context.Background(), repo, []string{"newfile.bin"})
	if err != nil {
		t.Fatalf("UntrackedPaths (before): %v", err)
	}
	if len(before) != 0 {
		t.Fatalf("precondition: pre-staged file should be invisible to UntrackedPaths, got %v", before)
	}

	p := &Pusher{}
	drift, err := p.StageScoped(context.Background(), repo, []string{"README.md"})
	if err != nil {
		t.Fatalf("StageScoped: %v", err)
	}
	if len(drift) != 1 || drift[0] != "newfile.bin" {
		t.Errorf("drift = %v, want [newfile.bin]", drift)
	}

	after, err := UntrackedPaths(context.Background(), repo, []string{"newfile.bin"})
	if err != nil {
		t.Fatalf("UntrackedPaths (after): %v", err)
	}
	if len(after) != 1 || after[0] != "newfile.bin" {
		t.Errorf("UntrackedPaths after StageScoped = %v, want [newfile.bin] (gate reach restored)", after)
	}
}

// TestMissingScopeFiles covers the pre-push scope-completeness (shortfall)
// gate (#1151): every declared concrete path the commit did NOT touch is
// returned, the committed set is returned alongside, trailing-slash directory
// prefixes are never reported, and a declared delete the commit performs counts
// as touched.
func TestMissingScopeFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	t.Run("all declared paths committed -> empty", func(t *testing.T) {
		repo := initRepo(t)
		// Modify the pre-existing README.md and create a net-new file.
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "pkg/new.go"), []byte("package pkg\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "touch both declared paths")
		head := mustGitOut(t, repo, "rev-parse", "HEAD")

		missing, committed, err := MissingScopeFiles(context.Background(), repo, head, []string{"README.md", "pkg/new.go"})
		if err != nil {
			t.Fatalf("MissingScopeFiles: %v", err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %v, want empty (every declared path committed)", missing)
		}
		if !contains(committed, "README.md") || !contains(committed, "pkg/new.go") {
			t.Errorf("committed = %v, want both README.md and pkg/new.go", committed)
		}
	})

	t.Run("declared modify path not committed -> missing", func(t *testing.T) {
		repo := initRepo(t)
		// Only README.md is touched; the declared docs/extra.md is dropped (the
		// #1148 subset-PR class).
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "touch only one declared path")
		head := mustGitOut(t, repo, "rev-parse", "HEAD")

		missing, committed, err := MissingScopeFiles(context.Background(), repo, head, []string{"README.md", "docs/extra.md"})
		if err != nil {
			t.Fatalf("MissingScopeFiles: %v", err)
		}
		if len(missing) != 1 || missing[0] != "docs/extra.md" {
			t.Errorf("missing = %v, want [docs/extra.md]", missing)
		}
		if !contains(committed, "README.md") {
			t.Errorf("committed = %v, want it to contain README.md", committed)
		}
		if contains(committed, "docs/extra.md") {
			t.Errorf("committed = %v must not contain the untouched declared path", committed)
		}
	})

	t.Run("trailing-slash dir prefix never reported missing", func(t *testing.T) {
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "touch README only")
		head := mustGitOut(t, repo, "rev-parse", "HEAD")

		// corpus/ is a folded directory prefix; no file beneath it changed, but
		// a folded dir cannot require any specific touched path -> not missing.
		missing, _, err := MissingScopeFiles(context.Background(), repo, head, []string{"README.md", "corpus/"})
		if err != nil {
			t.Fatalf("MissingScopeFiles: %v", err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %v, want empty (dir prefix is never required)", missing)
		}
	})

	t.Run("declared delete the commit performs counts as touched", func(t *testing.T) {
		repo := initRepo(t)
		// Create a second file in the base so the run can delete it.
		if err := os.WriteFile(filepath.Join(repo, "gone.txt"), []byte("temp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "add gone.txt to base")

		// The run deletes the declared file and modifies README.md.
		if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "delete gone.txt, modify README")
		head := mustGitOut(t, repo, "rev-parse", "HEAD")

		missing, committed, err := MissingScopeFiles(context.Background(), repo, head, []string{"README.md", "gone.txt"})
		if err != nil {
			t.Fatalf("MissingScopeFiles: %v", err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %v, want empty (a declared delete is a touched path)", missing)
		}
		if !contains(committed, "gone.txt") {
			t.Errorf("committed = %v, want it to list the deleted path gone.txt", committed)
		}
	})

	t.Run("non-repo-relative declared path skipped, never missing", func(t *testing.T) {
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "touch README only")
		head := mustGitOut(t, repo, "rev-parse", "HEAD")

		// An absolute /tmp path (and a '..'-traversal path) can never appear in a
		// repo-relative diff-tree file set, so they must be skipped rather than
		// reported as a shortfall — guarding against a #730 prose-fold injection
		// false-tripping the #1151 category-B gate (#1155).
		missing, _, err := MissingScopeFiles(context.Background(), repo, head,
			[]string{"README.md", "/tmp/fishhawk-scope-justifications.json", "../etc/secrets.yaml"})
		if err != nil {
			t.Fatalf("MissingScopeFiles: %v", err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %v, want empty (non-repo-relative declared paths are skipped)", missing)
		}
	})
}

func contains(s []string, v string) bool {
	for _, e := range s {
		if e == v {
			return true
		}
	}
	return false
}

func TestPorcelainPath(t *testing.T) {
	cases := map[string]string{
		" M README.md":        "README.md",
		"?? stray.pid":        "stray.pid",
		"A  pkg/new.go":       "pkg/new.go",
		"R  old.go -> new.go": "new.go",
		`?? "with space"`:     "with space",
		"":                    "",
		"X":                   "",
	}
	for line, want := range cases {
		if got := porcelainPath(line); got != want {
			t.Errorf("porcelainPath(%q) = %q, want %q", line, got, want)
		}
	}
}

// initRepo creates a git repo with one committed README.md and returns
// its path. No remote — callers that push add their own bare repo.
func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	return repo
}

// TestCheckoutRemoteBranch_EstablishesFixupBase is the #967 fix-up
// base-establishment seam against a real repo pair: the local working
// tree starts on a DIFFERENT branch (main, the operator's incidental
// checkout) with no local copy of the PR branch, and CheckoutRemoteBranch
// must fetch the remote branch tip, update the remote-tracking ref via
// the explicit refspec, check the tree out onto it, and return the tip
// SHA. This is the concrete test for the explicit-refspec fetch
// semantics the helper relies on — it fails if the tracking ref is not
// deterministically updated.
func TestCheckoutRemoteBranch_EstablishesFixupBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// Create the PR branch with a commit and push it, then return the local
	// tree to main and ERASE every local trace of the branch (local ref +
	// tracking ref) — the operator's checkout knows nothing about the run
	// branch, the shape #967 fixes.
	const branch = "fishhawk/run-12345678/stage-87654321"
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "fix-up target")
	mustGit(t, repo, "push", "origin", branch)
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "checkout", "main")
	mustGit(t, repo, "branch", "-D", branch)
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/"+branch)

	tip, err := CheckoutRemoteBranch(context.Background(), repo, "origin", branch, "", nil)
	if err != nil {
		t.Fatalf("CheckoutRemoteBranch: %v", err)
	}
	if tip != remoteTip {
		t.Errorf("returned tip = %q, want the remote branch tip %q", tip, remoteTip)
	}
	// The working tree is now ON the branch at the fetched tip.
	if got := mustGitOut(t, repo, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Errorf("HEAD = %q, want %q", got, branch)
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != remoteTip {
		t.Errorf("HEAD sha = %q, want %q", got, remoteTip)
	}
	// The explicit refspec updated the remote-tracking ref.
	if got := mustGitOut(t, repo, "rev-parse", "refs/remotes/origin/"+branch); got != remoteTip {
		t.Errorf("tracking ref = %q, want %q", got, remoteTip)
	}
	// The agent's edits land on the run branch from here.
	if err := os.WriteFile(filepath.Join(repo, "fix.txt"), []byte("fix v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// strandedFixupRepo builds the #2128 reproduction: a src repo on main with a
// bare origin, a run branch carrying create-operation files under a subdir
// pushed to origin, then the working tree switched back to main with those
// created files WRITTEN BACK as untracked leftovers (the shape a prior
// reset-to-main strands) plus an unrelated untracked operator file. It returns
// the repo dir, the run branch name, its pushed tip, and the relative created
// paths. The stranded copies carry DIFFERENT bytes than the branch versions so
// an un-pruned `checkout -B` would abort on "untracked working tree files would
// be overwritten".
func strandedFixupRepo(t *testing.T) (repo, branch, remoteTip string, createdRel []string) {
	t.Helper()
	dir := t.TempDir()
	repo = filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	branch = "fishhawk/run-2128abcd/stage-2128wxyz"
	createdRel = []string{"pkg/created_one.go", "created_two.txt"}
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range createdRel {
		if err := os.WriteFile(filepath.Join(repo, rel), []byte("branch content: "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "create files on run branch")
	mustGit(t, repo, "push", "origin", branch)
	remoteTip = mustGitOut(t, repo, "rev-parse", "HEAD")

	// Back to main and erase every local trace of the branch, then strand the
	// created files as untracked leftovers with DIFFERENT bytes.
	mustGit(t, repo, "checkout", "main")
	mustGit(t, repo, "branch", "-D", branch)
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/"+branch)
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range createdRel {
		if err := os.WriteFile(filepath.Join(repo, rel), []byte("stranded leftover: "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo, branch, remoteTip, createdRel
}

// TestCheckoutRemoteBranch_ClearsStrandedCreatedFiles is the #2128 happy path:
// the run's create-operation files sit in the working tree as untracked
// leftovers from a prior reset-to-main, and CheckoutRemoteBranch — handed those
// paths in createdPaths — prunes them so the on-branch checkout establishes the
// fix-up base cleanly. An unrelated untracked operator file is left untouched
// (the double-bounding safety property), and a createdPaths entry whose file is
// NOT tracked by the target ref survives the prune (the cat-file guard).
func TestCheckoutRemoteBranch_ClearsStrandedCreatedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, branch, remoteTip, createdRel := strandedFixupRepo(t)

	// Unrelated untracked operator file — never in the run's create set, never
	// in the target ref; must survive byte-intact.
	const operatorRel = "operator-scratch.txt"
	operatorBytes := []byte("operator local scratch — do not touch\n")
	if err := os.WriteFile(filepath.Join(repo, operatorRel), operatorBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// An untracked file at a createdPaths path that the target ref does NOT
	// track (cat-file guard must SKIP it → survives).
	const notInRefRel = "pkg/not_in_target_ref.go"
	notInRefBytes := []byte("not tracked by the branch tip\n")
	if err := os.WriteFile(filepath.Join(repo, notInRefRel), notInRefBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	createdPaths := append(append([]string{}, createdRel...), notInRefRel)
	tip, err := CheckoutRemoteBranch(context.Background(), repo, "origin", branch, "", createdPaths)
	if err != nil {
		t.Fatalf("CheckoutRemoteBranch with stranded created files: %v", err)
	}
	if tip != remoteTip {
		t.Errorf("returned tip = %q, want the remote branch tip %q", tip, remoteTip)
	}
	if got := mustGitOut(t, repo, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Errorf("HEAD = %q, want %q", got, branch)
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != remoteTip {
		t.Errorf("HEAD sha = %q, want %q", got, remoteTip)
	}
	// The pruned created files now carry the BRANCH content the checkout wrote.
	for _, rel := range createdRel {
		got, rerr := os.ReadFile(filepath.Join(repo, rel))
		if rerr != nil {
			t.Fatalf("read created file %q after checkout: %v", rel, rerr)
		}
		if want := "branch content: " + rel + "\n"; string(got) != want {
			t.Errorf("created file %q = %q, want branch content %q", rel, got, want)
		}
	}
	// Safety: the unrelated operator file survives byte-intact.
	if got, rerr := os.ReadFile(filepath.Join(repo, operatorRel)); rerr != nil {
		t.Errorf("operator file was removed — the prune must never touch a file outside the created set: %v", rerr)
	} else if string(got) != string(operatorBytes) {
		t.Errorf("operator file = %q, want it untouched %q", got, operatorBytes)
	}
	// Fail-safe guard: a createdPaths file NOT in the target ref survives (the
	// branch does not carry it, so the checkout never overwrites it either).
	if got, rerr := os.ReadFile(filepath.Join(repo, notInRefRel)); rerr != nil {
		t.Errorf("not-in-target-ref file was removed — the cat-file guard must SKIP a path absent from the target ref: %v", rerr)
	} else if string(got) != string(notInRefBytes) {
		t.Errorf("not-in-target-ref file = %q, want it untouched %q", got, notInRefBytes)
	}
}

// TestCheckoutRemoteBranch_WithoutCreatedPaths_StillAbortsOnStranded is the
// negative control: with NO createdPaths threaded (nil), the stranded untracked
// leftovers are not pruned and the on-branch `checkout -B` aborts exactly as it
// did before the #2128 fix. This pins the reproduced failure the prune fixes.
func TestCheckoutRemoteBranch_WithoutCreatedPaths_StillAbortsOnStranded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, branch, _, _ := strandedFixupRepo(t)

	if _, err := CheckoutRemoteBranch(context.Background(), repo, "origin", branch, "", nil); err == nil {
		t.Fatal("CheckoutRemoteBranch with nil createdPaths must still abort on stranded untracked files, got nil error")
	}
}

// TestPruneStrandedCreatedFiles_SafeSet exercises pruneStrandedCreatedFiles
// directly across every bound of its safe set, asserting removal happens ONLY
// for a positively-untracked path the target ref tracks and that every other
// shape FAILS SAFE (is left in place):
//
//   - untracked + in target ref            → REMOVED (the only remove case)
//   - untracked + NOT in target ref        → survives (cat-file guard)
//   - TRACKED with a local modification     → survives (positive-untracked check
//     returns false; the invariant "never remove a tracked working-tree file"
//     holds even though the path IS in the target ref — closes gpt-5.6-sol's
//     HIGH: a git-predicate error/ambiguity must never delete a tracked file)
//   - "../escape" traversal path            → survives (pathspec errors → skip,
//     and the cat-file guard cannot name a blob outside the tree — closes
//     claude-fable-5's path-containment concern)
//   - absolute path                         → survives (off-repo, unresolvable)
//   - absent on disk                        → no-op (Lstat skip)
func TestPruneStrandedCreatedFiles_SafeSet(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	parent := t.TempDir()
	repo := filepath.Join(parent, "src")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	// tracked-common.go is committed on main AND the branch — a genuinely
	// tracked path we will list in createdPaths to prove the untracked check
	// protects it.
	const trackedRel = "tracked-common.go"
	if err := os.WriteFile(filepath.Join(repo, trackedRel), []byte("package p // committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial + tracked-common")

	const branch = "fishhawk/run-2128prune/stage-2128prune"
	const createdInRef = "pkg/created_in_ref.go"
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, createdInRef), []byte("branch: created_in_ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "create in-ref file on branch")
	mustGit(t, repo, "checkout", "main")

	// Working-tree fixture on main:
	// (a) untracked leftover at an in-ref path → will be REMOVED.
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, createdInRef), []byte("stranded leftover\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// (b) untracked, NOT in the target ref → survives.
	const notInRef = "pkg/operator_untracked.go"
	notInRefBytes := []byte("operator untracked, absent from branch\n")
	if err := os.WriteFile(filepath.Join(repo, notInRef), notInRefBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// (c) tracked-common.go modified locally → survives with its modification.
	trackedModified := []byte("package p // committed\n// local modification\n")
	if err := os.WriteFile(filepath.Join(repo, trackedRel), trackedModified, 0o644); err != nil {
		t.Fatal(err)
	}
	// (d) an "../escape" traversal: a real file in the parent dir.
	const escapeRel = "../escape.txt"
	escapeBytes := []byte("outside the repo\n")
	if err := os.WriteFile(filepath.Join(repo, escapeRel), escapeBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// (e) an absolute path to a real file outside the repo.
	absFile := filepath.Join(parent, "absolute-outside.txt")
	absBytes := []byte("absolute outside\n")
	if err := os.WriteFile(absFile, absBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// (f) absent on disk — a create path never written back.
	const ghostRel = "pkg/ghost.go"

	// An empty string entry must be skipped (the guard against a blank scope
	// path) without disturbing any other row.
	createdPaths := []string{"", createdInRef, notInRef, trackedRel, escapeRel, absFile, ghostRel}
	if err := pruneStrandedCreatedFiles(context.Background(), &Pusher{}, repo, branch, createdPaths); err != nil {
		t.Fatalf("pruneStrandedCreatedFiles: %v", err)
	}

	// (a) the only remove case.
	if _, err := os.Lstat(filepath.Join(repo, createdInRef)); !os.IsNotExist(err) {
		t.Errorf("in-ref untracked leftover %q must be removed; Lstat err = %v", createdInRef, err)
	}
	// (b) untracked-but-not-in-ref survives.
	if got, err := os.ReadFile(filepath.Join(repo, notInRef)); err != nil {
		t.Errorf("not-in-ref untracked file removed — cat-file guard must skip it: %v", err)
	} else if string(got) != string(notInRefBytes) {
		t.Errorf("not-in-ref file = %q, want untouched %q", got, notInRefBytes)
	}
	// (c) tracked-with-local-modification survives — the safety invariant.
	if got, err := os.ReadFile(filepath.Join(repo, trackedRel)); err != nil {
		t.Errorf("tracked file removed — the untracked check must protect a tracked path even in createdPaths: %v", err)
	} else if string(got) != string(trackedModified) {
		t.Errorf("tracked file = %q, want its local modification preserved %q", got, trackedModified)
	}
	// (d) "../escape" survives.
	if got, err := os.ReadFile(filepath.Join(repo, escapeRel)); err != nil {
		t.Errorf("../escape path removed — containment must bound the prune to the repo/target ref: %v", err)
	} else if string(got) != string(escapeBytes) {
		t.Errorf("escape file = %q, want untouched %q", got, escapeBytes)
	}
	// (e) absolute path survives.
	if got, err := os.ReadFile(absFile); err != nil {
		t.Errorf("absolute path removed — containment must bound the prune to the repo/target ref: %v", err)
	} else if string(got) != string(absBytes) {
		t.Errorf("absolute file = %q, want untouched %q", got, absBytes)
	}
	// (f) absent path is a clean no-op (already asserted err == nil above).
	if _, err := os.Lstat(filepath.Join(repo, ghostRel)); !os.IsNotExist(err) {
		t.Errorf("ghost path should not exist; Lstat err = %v", err)
	}
}

// TestCheckoutRemoteBranch_RemoteNameLockstep proves the fetch source and
// the tracking/checkout ref are derived from the SAME remote name — never
// a hard-coded "origin" — by running against a remote named "upstream"
// and asserting refs/remotes/upstream/<branch> is what gets updated and
// checked out. It also covers the stale-local-branch shape: a local
// branch of the same name pointing at an OLD commit is reset to the
// fetched tip by checkout -B.
func TestCheckoutRemoteBranch_RemoteNameLockstep(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "upstream.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "upstream", bare)

	// Local PR branch with one commit — the STALE local state.
	const branch = "fishhawk/run-aaaabbbb/stage-ccccdddd"
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "fix.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "v1")
	staleTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "upstream", branch)

	// Advance the branch in the remote only (a fixup_pushed head the local
	// clone never fetched), then rewind the local branch to the stale tip.
	if err := os.WriteFile(filepath.Join(repo, "fix.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "v2")
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "upstream", branch)
	mustGit(t, repo, "reset", "--hard", staleTip)
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/upstream/"+branch)
	mustGit(t, repo, "checkout", "main")

	tip, err := CheckoutRemoteBranch(context.Background(), repo, "upstream", branch, "", nil)
	if err != nil {
		t.Fatalf("CheckoutRemoteBranch: %v", err)
	}
	if tip != remoteTip {
		t.Errorf("returned tip = %q, want remote tip %q (not the stale local %q)", tip, remoteTip, staleTip)
	}
	// Lockstep invariant: the UPSTREAM tracking ref was updated; no origin
	// ref was invented.
	if got := mustGitOut(t, repo, "rev-parse", "refs/remotes/upstream/"+branch); got != remoteTip {
		t.Errorf("refs/remotes/upstream/%s = %q, want %q", branch, got, remoteTip)
	}
	if out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch).Output(); err == nil {
		t.Errorf("refs/remotes/origin/%s unexpectedly exists (= %q): tracking ref must derive from the fetch remote", branch, strings.TrimSpace(string(out)))
	}
	// The stale local branch was reset to the fetched tip.
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != remoteTip {
		t.Errorf("HEAD sha = %q, want fetched tip %q", got, remoteTip)
	}
	if got := mustGitOut(t, repo, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Errorf("HEAD = %q, want %q", got, branch)
	}
}

// TestCheckoutRemoteBranch_RejectsEmptyBranch pins the input contract.
func TestCheckoutRemoteBranch_RejectsEmptyBranch(t *testing.T) {
	if _, err := CheckoutRemoteBranch(context.Background(), t.TempDir(), "origin", "", "", nil); err == nil {
		t.Fatal("expected error for empty branch")
	}
}

// TestCheckoutRemoteBranchDetached_NoBranchCollisionWithSiblingWorktree is the
// core #1361 done-means AND the #1549 competing-checkout done-means: it
// reproduces the exact collision (the operator's primary checkout holds `main`
// in a linked worktree) and proves TWO things. (1) The on-branch `-B` checkout
// FAILS — since #1549 via the CheckoutRemoteBranch preflight with the distinct,
// self-diagnosing ErrBranchCheckedOutElsewhere (naming the competing worktree
// path and the recovery), NOT the raw git-128 `already used by worktree` it
// used to surface. (2) The detached child-base checkout SUCCEEDS in the same
// setup. A single branch may not be checked out in more than one linked
// worktree of the same gitdir (git-worktree(1)); a detached HEAD claims no
// branch name and so is immune (and needs no preflight).
func TestCheckoutRemoteBranchDetached_NoBranchCollisionWithSiblingWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	mainTip := mustGitOut(t, repo, "rev-parse", "HEAD")

	// The operator's PRIMARY checkout holds `main`. Move the source repo OFF
	// main (so `main` is free in this worktree) and add a SECOND linked
	// worktree that checks out `main` — now `main` is claimed gitdir-globally
	// by that sibling, exactly the #1361 shape.
	mustGit(t, repo, "checkout", "--detach", "HEAD")
	primary := filepath.Join(dir, "primary")
	mustGit(t, repo, "worktree", "add", primary, "main")

	// The decomposed child runs from a THIRD linked worktree.
	child := filepath.Join(dir, "child")
	mustGit(t, repo, "worktree", "add", "--detach", child, mainTip)

	// The on-branch -B variant must FAIL — proving the detach is what fixes the
	// collision. Since #1549 CheckoutRemoteBranch fails FIRST at its preflight
	// (worktreeHoldingBranch detects the sibling `primary` worktree already
	// holding `main`) with the distinct ErrBranchCheckedOutElsewhere sentinel,
	// naming the competing worktree path and the `git checkout main` recovery —
	// not the raw git-128 `already used by worktree` it used to surface.
	if _, err := CheckoutRemoteBranch(context.Background(), child, "origin", "main", "", nil); err == nil {
		t.Fatal("CheckoutRemoteBranch (-B main) unexpectedly succeeded with `main` held by a sibling worktree; the collision the detach fixes is gone")
	} else if !errors.Is(err, ErrBranchCheckedOutElsewhere) {
		t.Fatalf("CheckoutRemoteBranch (-B main) failed with %v, want errors.Is ErrBranchCheckedOutElsewhere", err)
	} else if !strings.Contains(err.Error(), canonWorktreePath(primary)) && !strings.Contains(err.Error(), primary) {
		t.Fatalf("CheckoutRemoteBranch (-B main) error %v must name the competing worktree path %q", err, primary)
	} else if !strings.Contains(err.Error(), "git checkout main") {
		t.Fatalf("CheckoutRemoteBranch (-B main) error %v must name the recovery (git checkout main)", err)
	}

	// The detached variant SUCCEEDS in the same setup.
	tip, err := CheckoutRemoteBranchDetached(context.Background(), child, "origin", "main", "")
	if err != nil {
		t.Fatalf("CheckoutRemoteBranchDetached: %v (must not collide with the sibling `main` worktree)", err)
	}
	if tip != mainTip {
		t.Errorf("returned tip = %q, want main tip %q", tip, mainTip)
	}
	// HEAD is DETACHED at the fetched tip: symbolic-ref exits non-zero AND
	// rev-parse HEAD == tip.
	if out, err := exec.Command("git", "-C", child, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
		t.Errorf("HEAD is on a branch (%q); want a detached HEAD", strings.TrimSpace(string(out)))
	}
	if got := mustGitOut(t, child, "rev-parse", "HEAD"); got != mainTip {
		t.Errorf("detached HEAD sha = %q, want fetched tip %q", got, mainTip)
	}
}

// TestWorktreeHoldingBranch drives every branch of the #1549 preflight
// detector: it returns the competing sibling's path when the branch is held in
// another linked worktree, "" when the branch is checked out nowhere else, and
// "" when only the CURRENT worktree holds it (the exclusion — resetting the
// branch in the current tree via `checkout -B` is legal and must not be
// flagged).
func TestWorktreeHoldingBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	const branch = "fishhawk/run-aaaabbbb/stage-ccccdddd"
	ctx := context.Background()
	p := &Pusher{}

	// Branch checked out nowhere: no competing worktree.
	if got, err := worktreeHoldingBranch(ctx, p, repo, branch); err != nil {
		t.Fatalf("worktreeHoldingBranch (branch absent): %v", err)
	} else if got != "" {
		t.Errorf("worktreeHoldingBranch (branch absent) = %q, want \"\"", got)
	}

	// A sibling linked worktree holds the branch: it must be detected.
	sibling := filepath.Join(dir, "sibling")
	mustGit(t, repo, "worktree", "add", "-b", branch, sibling)
	got, err := worktreeHoldingBranch(ctx, p, repo, branch)
	if err != nil {
		t.Fatalf("worktreeHoldingBranch (sibling holds branch): %v", err)
	}
	if canonWorktreePath(got) != canonWorktreePath(sibling) {
		t.Errorf("worktreeHoldingBranch (sibling holds branch) = %q, want the sibling path %q", got, sibling)
	}

	// Queried FROM the sibling itself (the current worktree holds the branch):
	// the current-worktree exclusion means no competitor is reported.
	if got, err := worktreeHoldingBranch(ctx, p, sibling, branch); err != nil {
		t.Fatalf("worktreeHoldingBranch (current worktree holds branch): %v", err)
	} else if got != "" {
		t.Errorf("worktreeHoldingBranch (current worktree holds branch) = %q, want \"\" (self excluded)", got)
	}
}

// TestCheckoutRemoteBranchDetached_DetachesAndReturnsTip is the happy path
// without a sibling worktree: the function fetches the tip, leaves HEAD
// detached at it, updates the remote-tracking ref, and a commit can proceed
// from the detached HEAD — proving the decomposed-child commit seam
// (CommitAndPush's freshFetchBase/childSliceBranch routing) does not require
// being ON the base branch.
func TestCheckoutRemoteBranchDetached_DetachesAndReturnsTip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// Advance main in the remote only (a tip the local clone never fetched),
	// then drop the local tracking ref so the function must fetch it.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "v2")
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "origin", "main")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/main")

	tip, err := CheckoutRemoteBranchDetached(context.Background(), repo, "origin", "main", "")
	if err != nil {
		t.Fatalf("CheckoutRemoteBranchDetached: %v", err)
	}
	if tip != remoteTip {
		t.Errorf("returned tip = %q, want fetched remote tip %q", tip, remoteTip)
	}
	// HEAD is detached at the fetched tip.
	if out, err := exec.Command("git", "-C", repo, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
		t.Errorf("HEAD is on a branch (%q); want a detached HEAD", strings.TrimSpace(string(out)))
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != remoteTip {
		t.Errorf("detached HEAD sha = %q, want fetched tip %q", got, remoteTip)
	}
	// The publish step wrote the (deleted) remote-tracking ref.
	if got := mustGitOut(t, repo, "rev-parse", "refs/remotes/origin/main"); got != remoteTip {
		t.Errorf("tracking ref = %q, want %q", got, remoteTip)
	}
	// A commit can proceed from the detached HEAD — the child's per-slice
	// sole-writer branch is cut from here without ever being ON main.
	mustGit(t, repo, "checkout", "-b", "fishhawk/run-aaaabbbb/slice-1")
	if err := os.WriteFile(filepath.Join(repo, "slice.txt"), []byte("slice\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "slice work")
}

// TestCheckoutRemoteBranchDetached_RejectsEmptyBranch pins the input contract.
func TestCheckoutRemoteBranchDetached_RejectsEmptyBranch(t *testing.T) {
	if _, err := CheckoutRemoteBranchDetached(context.Background(), t.TempDir(), "origin", "", ""); err == nil {
		t.Fatal("expected error for empty branch")
	}
}

// TestFetchBaseTip_ReturnsTipAndUpdatesTrackingRef is the #1975 re-anchor
// primitive against a real repo pair: the remote advances its base branch to a
// tip the local clone never fetched, and FetchBaseTip must fetch that tip
// through its private ref, publish it to the remote-tracking ref, return its
// SHA, and — the distinguishing property vs. the checkout variants — leave the
// working tree / HEAD untouched. The tracking ref is deleted before the call so
// the assertion below proves the publish step created it (#4835).
func TestFetchBaseTip_ReturnsTipAndUpdatesTrackingRef(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// Advance main in the remote only (a tip the local clone never fetched),
	// then rewind the local branch + drop the tracking ref so FetchBaseTip must
	// fetch it.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "v2")
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "origin", "main")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	localHeadBefore := mustGitOut(t, repo, "rev-parse", "HEAD")

	tip, err := FetchBaseTip(context.Background(), repo, "origin", "main", "")
	if err != nil {
		t.Fatalf("FetchBaseTip: %v", err)
	}
	if tip != remoteTip {
		t.Errorf("returned tip = %q, want fetched remote tip %q", tip, remoteTip)
	}
	// The publish step wrote the (deleted) remote-tracking ref.
	if got := mustGitOut(t, repo, "rev-parse", "refs/remotes/origin/main"); got != remoteTip {
		t.Errorf("tracking ref = %q, want %q", got, remoteTip)
	}
	// The working tree / HEAD was NOT moved — the fetch-only contract that keeps
	// the fix-up agent's edits in place.
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != localHeadBefore {
		t.Errorf("HEAD moved to %q; FetchBaseTip must not touch the working tree (was %q)", got, localHeadBefore)
	}
	if got := mustGitOut(t, repo, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Errorf("HEAD = %q, want the working tree to stay on main", got)
	}
}

// TestFetchBaseTip_MissingBranchErrors pins the error surface: a branch absent
// on an otherwise-reachable remote fails loud (the fetch has nothing to resolve)
// so resolveDiffBaseRef's caller degrades through the diff_base_refresh_degraded
// fall-through rather than silently anchoring wrong.
func TestFetchBaseTip_MissingBranchErrors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	if _, err := FetchBaseTip(context.Background(), repo, "origin", "nonexistent-branch", ""); err == nil {
		t.Fatal("expected an error fetching a branch absent on the remote")
	}
}

// TestFetchBaseTip_RejectsEmptyBranch pins the input contract.
func TestFetchBaseTip_RejectsEmptyBranch(t *testing.T) {
	if _, err := FetchBaseTip(context.Background(), t.TempDir(), "origin", "", ""); err == nil {
		t.Fatal("expected error for empty branch")
	}
}

// TestRemoteHasBranch is the #1363 primary done-means / regression test: it
// pins the remote-vs-local-tracking distinction the bug turned on. The wave-N
// child bases on the consolidated branch, which is created on GitHub via the
// API and never fetched into local tracking refs, so the old `git show-ref`
// guard (local refs only) always returned false. RemoteHasBranch queries the
// remote directly via `git ls-remote`, so it sees the branch.
func TestRemoteHasBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// Create a branch, push it to origin, then return local to main and ERASE
	// every local trace (local ref + tracking ref) — the API-created
	// consolidated-branch shape: present on the remote, absent from local
	// tracking refs. This is the exact state the old show-ref guard mis-read.
	const branch = "fishhawk/run-aaaaaaaa/consolidated"
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "slice.txt"), []byte("slice\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "predecessor slice")
	mustGit(t, repo, "push", "origin", branch)
	mustGit(t, repo, "checkout", "main")
	mustGit(t, repo, "branch", "-D", branch)
	mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/"+branch)

	// (a) THE REGRESSION ASSERTION: present on origin, absent from local
	// tracking refs. RemoteHasBranch reports true; `git show-ref --verify
	// refs/remotes/origin/<branch>` (the old local-tracking guard) is non-zero.
	t.Run("present_on_remote_only", func(t *testing.T) {
		got, err := RemoteHasBranch(context.Background(), repo, "origin", branch, "")
		if err != nil {
			t.Fatalf("RemoteHasBranch: %v", err)
		}
		if !got {
			t.Errorf("RemoteHasBranch = false, want true (branch is on origin); the show-ref guard's exact blind spot (#1363)")
		}
		// Prove the local-tracking guard the new helper replaces would FAIL here.
		showRef := exec.Command("git", "show-ref", "--verify", "refs/remotes/origin/"+branch)
		showRef.Dir = repo
		if showRef.Run() == nil {
			t.Errorf("git show-ref --verify found refs/remotes/origin/%s — fixture invalid; the regression requires the branch absent from local tracking refs", branch)
		}
	})

	// (b) Branch absent on origin: ls-remote exits 0 with EMPTY output (a
	// no-match is not an error), so existence must be derived from the output,
	// not the exit code. Fails if the helper keys on exit code alone.
	t.Run("absent_on_remote", func(t *testing.T) {
		got, err := RemoteHasBranch(context.Background(), repo, "origin", "never/pushed", "")
		if err != nil {
			t.Fatalf("RemoteHasBranch (absent): %v", err)
		}
		if got {
			t.Errorf("RemoteHasBranch = true for an absent branch, want false")
		}
	})

	// (c) No reachable origin: ls-remote errors, so the helper returns an error
	// the runner seam surfaces (fail-loud distinction, #1363) rather than a
	// silent false. A repo with no origin remote is the simplest such state.
	t.Run("no_origin_errors", func(t *testing.T) {
		noremote := filepath.Join(dir, "noremote")
		if err := os.Mkdir(noremote, 0o755); err != nil {
			t.Fatal(err)
		}
		mustGit(t, noremote, "init", "--initial-branch=main")
		if _, err := RemoteHasBranch(context.Background(), noremote, "origin", "main", ""); err == nil {
			t.Error("RemoteHasBranch returned nil error with no reachable origin; the runner seam needs the error to fail loud rather than skip")
		}
	})

	// Empty branch is rejected at the input guard.
	t.Run("rejects_empty_branch", func(t *testing.T) {
		if _, err := RemoteHasBranch(context.Background(), repo, "origin", "", ""); err == nil {
			t.Error("expected error for empty branch")
		}
	})
}

// TestRemoteConfigured pins the not-wired-vs-transient discriminator (#1363):
// a configured remote reports true, an unconfigured one (a bare checkout with
// no origin — the local-runner E2E shape whose ls-remote errors) reports false
// so the runner degrades to a graceful skip instead of failing loud.
func TestRemoteConfigured(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()

	// (a) Configured remote → true. A bare repo as origin is enough; no push or
	// fetch is needed because `git remote get-url` only reads local config.
	t.Run("configured", func(t *testing.T) {
		repo := filepath.Join(dir, "wired")
		bare := filepath.Join(dir, "wired-origin.git")
		mustGit(t, dir, "init", repo)
		mustGit(t, dir, "init", "--bare", bare)
		mustGit(t, repo, "remote", "add", "origin", bare)
		if !RemoteConfigured(context.Background(), repo, "origin") {
			t.Error("RemoteConfigured = false for a configured origin, want true")
		}
	})

	// (b) No origin remote → false (the GitHub-not-wired degrade state), not an
	// error the caller would mistake for a transient failure.
	t.Run("not_configured", func(t *testing.T) {
		repo := filepath.Join(dir, "bare")
		mustGit(t, dir, "init", repo)
		if RemoteConfigured(context.Background(), repo, "origin") {
			t.Error("RemoteConfigured = true for a repo with no origin, want false")
		}
	})
}

func mustGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// gitSubcommand returns the git subcommand of an argv, skipping the leading
// `-c <key=value>` pairs a command-scope config prefix puts ahead of it (the
// URL-push guard, #4767). Empty when argv holds no subcommand.
func gitSubcommand(args []string) string {
	args = gitOperands(args)
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

func gitOperands(args []string) []string {
	for len(args) >= 2 && args[0] == "-c" {
		args = args[2:]
	}
	return args
}

// TestCommitAndPush_VerifyCommit_AbortsBeforePush is the #728 gate seam:
// the VerifyCommit hook runs AFTER the scope-only commit exists but
// BEFORE the push, receives the committed HEAD SHA and the scope drift,
// and a non-nil error aborts the push — so the bare remote never
// receives the ref and the error surfaces via errors.Is.
func TestCommitAndPush_VerifyCommit_AbortsBeforePush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	// README.md is in scope; stray.pid is drift (excluded from the commit).
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.pid"), []byte("12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var gotSHA string
	var gotDrift []string
	called := false
	p := &Pusher{}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/verify/branch",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
		VerifyCommit: func(_ context.Context, headSHA string, drift []string) error {
			called = true
			gotSHA = headSHA
			gotDrift = drift
			// The commit must already exist when the hook runs.
			if headSHA == "" {
				t.Error("VerifyCommit got empty headSHA")
			}
			return ErrCommitWouldNotCompile
		},
	})
	if !called {
		t.Fatal("VerifyCommit was never invoked")
	}
	if !errors.Is(err, ErrCommitWouldNotCompile) {
		t.Fatalf("CommitAndPush error = %v, want errors.Is ErrCommitWouldNotCompile", err)
	}
	// The hook saw the real committed HEAD SHA.
	localHead := mustGitOut(t, repo, "rev-parse", "HEAD")
	if gotSHA != localHead {
		t.Errorf("VerifyCommit headSHA = %q, want committed HEAD %q", gotSHA, localHead)
	}
	// The hook saw the scope drift.
	if len(gotDrift) != 1 || gotDrift[0] != "stray.pid" {
		t.Errorf("VerifyCommit drift = %v, want [stray.pid]", gotDrift)
	}
	// The push was aborted: the bare remote has no such branch.
	check := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/verify/branch")
	if out, err := check.CombinedOutput(); err == nil {
		t.Errorf("bare remote unexpectedly has the branch (push not aborted): %s", out)
	}
}

// scopeParkRepo sets up a working repo + bare remote with one in-scope dirty
// file, returning both paths. Mirrors the inline setup the other VerifyCommit
// tests use, factored for the #1231 scope-completeness park trio.
func scopeParkRepo(t *testing.T) (repo, bare string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo = filepath.Join(dir, "src")
	bare = filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, bare
}

// TestCommitAndPush_ParkOnScopeShortfall_PushesAndReportsShortfall pins the
// #1231 park mechanism: when VerifyCommit returns a *ScopeFilesMissingError —
// the runner's signal that missing-declared-scope-file was the SOLE gate failure
// — AND ParkOnScopeShortfall is set, CommitAndPush PUSHES the verified commit to
// the run branch anyway (so the held commit survives for an exempt resolution)
// and surfaces the missing paths via ScopeShortfall instead of aborting.
func TestCommitAndPush_ParkOnScopeShortfall_PushesAndReportsShortfall(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:              repo,
		Branch:               "fishhawk/park/branch",
		CommitMessage:        "Scoped commit",
		RemoteURL:            bare,
		ScopeFiles:           []string{"README.md"},
		ParkOnScopeShortfall: true,
		VerifyCommit: func(_ context.Context, headSHA string, _ []string) error {
			if headSHA == "" {
				t.Error("VerifyCommit got empty headSHA")
			}
			return &ScopeFilesMissingError{Missing: []string{"b.txt", "c.txt"}, Message: "gitops: commit did not touch every declared scope file: detail"}
		},
	})
	if err != nil {
		t.Fatalf("park must NOT return an error (it pushes + reports the shortfall), got: %v", err)
	}
	if len(res.ScopeShortfall) != 2 || res.ScopeShortfall[0] != "b.txt" || res.ScopeShortfall[1] != "c.txt" {
		t.Errorf("ScopeShortfall = %v, want [b.txt c.txt]", res.ScopeShortfall)
	}
	if res.HeadSHA == "" || res.TreeSHA == "" {
		t.Errorf("park must populate HeadSHA/TreeSHA for the held commit, got %+v", res)
	}
	// The verified commit reached the bare remote (held for an exempt resolution).
	out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/branch").Output()
	if gerr != nil {
		t.Fatalf("park must push the held commit to the run branch: %v", gerr)
	}
	if strings.TrimSpace(string(out)) != res.HeadSHA {
		t.Errorf("pushed branch sha = %q, want held HeadSHA %q", strings.TrimSpace(string(out)), res.HeadSHA)
	}
}

// TestCommitAndPush_ParkOnScopeShortfall_FalseAborts pins that the SAME typed
// *ScopeFilesMissingError aborts the push (category-B, origin untouched) when
// ParkOnScopeShortfall is NOT set — the strict #1151 behavior for fix-ups and
// decomposed children stays byte-identical, and the error still unwraps to the
// ErrScopeFilesMissing sentinel the runner classifies category-B.
func TestCommitAndPush_ParkOnScopeShortfall_FalseAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/park/noflag",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
		// ParkOnScopeShortfall deliberately false.
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return &ScopeFilesMissingError{Missing: []string{"b.txt"}, Message: "shortfall"}
		},
	})
	if !errors.Is(err, ErrScopeFilesMissing) {
		t.Fatalf("without ParkOnScopeShortfall the typed error must abort category-B, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/noflag").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted push, but the branch exists: %s", out)
	}
}

// TestCommitAndPush_ParkOnScopeShortfall_NonScopeErrorAborts pins that a NON
// missing-scope VerifyCommit error still aborts the push even with
// ParkOnScopeShortfall set: the park is reserved for the typed
// *ScopeFilesMissingError, so a compile-gate (or any other) failure keeps its
// category-B abort, and no shortfall is surfaced.
func TestCommitAndPush_ParkOnScopeShortfall_NonScopeErrorAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:              repo,
		Branch:               "fishhawk/park/compile",
		CommitMessage:        "Scoped commit",
		RemoteURL:            bare,
		ScopeFiles:           []string{"README.md"},
		ParkOnScopeShortfall: true,
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return ErrCommitWouldNotCompile
		},
	})
	if !errors.Is(err, ErrCommitWouldNotCompile) {
		t.Fatalf("a non-scope error must abort even with ParkOnScopeShortfall, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/compile").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted compile-gate push: %s", out)
	}
}

// TestCommitAndPush_VerifyCommit_PassThroughPushes confirms the happy
// path: a VerifyCommit that returns nil does not block the push.
func TestCommitAndPush_VerifyCommit_PassThroughPushes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/verify/ok",
		CommitMessage: "Verified commit",
		RemoteURL:     bare,
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	// The branch landed in the bare remote.
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/verify/ok").Output()
	if err != nil {
		t.Fatalf("verify branch in bare: %v", err)
	}
	if strings.TrimSpace(string(out)) != res.HeadSHA {
		t.Errorf("bare branch sha = %q, want %q", strings.TrimSpace(string(out)), res.HeadSHA)
	}
}

// TestCommitAndPush_UpdateTrackingRef_MaterializesRemoteRef pins #770: a
// URL push (git push <url> HEAD:<branch>) does not update the local
// remote-tracking ref refs/remotes/origin/<branch> (on git >= 2.56 because the
// push carries urlPushNoTrackingArgs, #4767; older git never does), so the decomposition
// fan-out's remoteBranchExists read sees the shared branch as absent and
// mis-routes the next child. With UpdateTrackingRef:true the ref is
// materialized to the pushed HEAD; with it false the ref stays absent
// (the exact bug condition).
func TestCommitAndPush_UpdateTrackingRef_MaterializesRemoteRef(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-abc123"

	// setup builds a real repo + bare remote with one initial commit and a
	// pending agent-style modification, returning the repo dir.
	setup := func(t *testing.T) (repo, bare string) {
		t.Helper()
		dir := t.TempDir()
		repo = filepath.Join(dir, "src")
		bare = filepath.Join(dir, "origin.git")
		if err := os.Mkdir(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "--initial-branch=main")
		mustGit(t, repo, "config", "user.name", "init")
		mustGit(t, repo, "config", "user.email", "init@example.com")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "initial")
		mustGit(t, repo, "init", "--bare", bare)
		mustGit(t, repo, "remote", "add", "origin", bare)
		if err := os.WriteFile(filepath.Join(repo, "child.txt"), []byte("child\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return repo, bare
	}

	t.Run("true materializes the tracking ref", func(t *testing.T) {
		repo, bare := setup(t)
		p := &Pusher{}
		res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:           repo,
			Branch:            branch,
			CommitMessage:     "child commit",
			RemoteURL:         bare,
			UpdateTrackingRef: true,
		})
		if err != nil {
			t.Fatalf("CommitAndPush: %v", err)
		}
		// The tracking ref resolves and equals the pushed HEAD.
		got := mustGitOut(t, repo, "show-ref", "--verify", "-s", "refs/remotes/origin/"+branch)
		if got != res.HeadSHA {
			t.Errorf("tracking ref = %q, want HeadSHA %q", got, res.HeadSHA)
		}
	})

	t.Run("false leaves the tracking ref absent (the #770 bug condition)", func(t *testing.T) {
		repo, bare := setup(t)
		p := &Pusher{}
		if _, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:           repo,
			Branch:            branch,
			CommitMessage:     "child commit",
			RemoteURL:         bare,
			UpdateTrackingRef: false,
		}); err != nil {
			t.Fatalf("CommitAndPush: %v", err)
		}
		// show-ref --verify exits non-zero when the ref is absent.
		cmd := exec.Command("git", "show-ref", "--verify", "refs/remotes/origin/"+branch)
		cmd.Dir = repo
		if err := cmd.Run(); err == nil {
			t.Error("tracking ref unexpectedly present after URL push with UpdateTrackingRef:false")
		}
	})
}

// TestCommitAndPush_UpdateTrackingRef_KeepsForceWithLeaseFresh pins #767:
// in a local fan-out, child A pushes the shared branch via a URL push with
// UpdateTrackingRef:true; child B then commits through the SAME real Pusher
// against the SAME bare remote with RebaseFromRemote+ForceWithLease. Because
// the maintained tracking ref lets CommitAndPush pass an *explicit*
// --force-with-lease=<branch>:<sha> (a bare lease can't be associated with a
// URL push and always rejects with `(stale info)`), child B's push SUCCEEDS
// instead of rejecting. The only residual stale-lease path is an out-of-band
// branch advance (an operator fold-in mid-fan-out), which is operator
// discipline, not a runner bug. Same git-state-staleness family as #770.
func TestCommitAndPush_UpdateTrackingRef_KeepsForceWithLeaseFresh(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-shared01"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	p := &Pusher{}

	// Child A: first child of the fan-out. Not subsequent → checkout -b
	// path. ForceWithLease + UpdateTrackingRef as the runner sets for
	// decomposed children.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "child A",
		RemoteURL:         bare,
		ForceWithLease:    true,
		UpdateTrackingRef: true,
	}); err != nil {
		t.Fatalf("child A CommitAndPush: %v", err)
	}

	// Child B: subsequent child. RebaseFromRemote + ForceWithLease. Without
	// child A having materialized refs/remotes/origin/<branch>, CommitAndPush
	// would fall back to a bare --force-with-lease, which a URL push rejects
	// with `(stale info)`. The maintained ref lets it pass an explicit lease,
	// so this push succeeds.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resB, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "child B",
		RemoteURL:         bare,
		RebaseFromRemote:  true,
		ForceWithLease:    true,
		UpdateTrackingRef: true,
	})
	if err != nil {
		t.Fatalf("child B CommitAndPush (stale-lease regression #767): %v", err)
	}

	// The bare remote's shared branch now points at child B's HEAD.
	got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch)
	if got != resB.HeadSHA {
		t.Errorf("bare branch sha = %q, want child B HeadSHA %q", got, resB.HeadSHA)
	}
}

// TestCommitAndPush_FreshFetchBase_ForceWithLease_OverwritesStaleSelfRef is the
// done-means test for bug 2 of incident bdf94763 (#1872): a standalone
// sole-writer run whose OWN branch carries a stale head from a partial prior
// ship must, on a FreshFetchBase re-run with ForceWithLease, overwrite that
// stale ref. There is NO local tracking ref (FreshFetchBase cuts fresh from the
// fetched base), so the pre-fix code fell back to a bare --force-with-lease that
// a URL push rejects non-fast-forward. The fix observes the remote head via
// ls-remote and binds the lease to it, so the push succeeds and the remote head
// becomes the new commit. Fails non-fast-forward on the old code.
func TestCommitAndPush_FreshFetchBase_ForceWithLease_OverwritesStaleSelfRef(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-1872/stage-ship"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	authoritativeTip := mustGitOut(t, repo, "rev-parse", "HEAD")

	// Simulate a partial prior ship: a diverged commit lands on the run branch
	// on the bare remote via a URL push, which does NOT create a local tracking
	// ref (so the subsequent FreshFetchBase re-run has none). The push carries
	// the runner's URL-push guard, as a runner push does: a raw URL push writes
	// the tracking ref on git >= 2.56 (#4767).
	if err := os.WriteFile(filepath.Join(repo, "stale.txt"), []byte("stale partial ship\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "stale partial ship")
	staleSHA := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, append(urlPushNoTrackingArgs(bare), "push", bare, "HEAD:"+branch)...)

	// Confirm no local tracking ref for the run branch exists (the FreshFetchBase
	// case this test pins).
	trackCmd := exec.Command("git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	trackCmd.Dir = repo
	if err := trackCmd.Run(); err == nil {
		t.Fatalf("precondition: expected NO tracking ref for %s", branch)
	}

	// Reset ambient HEAD back to the authoritative main tip; the run's fresh
	// branch bases on the fetched main, diverging from the stale ship commit.
	mustGit(t, repo, "reset", "--hard", authoritativeTip)
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "standalone re-ship",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		ForceWithLease: true,
	})
	if err != nil {
		t.Fatalf("CommitAndPush (FreshFetchBase+ForceWithLease over stale self-ref): %v", err)
	}

	// The stale ship commit must be overwritten: the bare branch now points at
	// the new HEAD, and the stale commit is NOT its ancestor.
	got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch)
	if got != res.HeadSHA {
		t.Errorf("bare branch sha = %q, want new HeadSHA %q", got, res.HeadSHA)
	}
	if isAncestor(t, repo, staleSHA, res.HeadSHA) {
		t.Errorf("stale ship commit %s must NOT be an ancestor of the re-shipped HEAD", staleSHA)
	}
}

// TestCommitAndPush_FreshFetchBase_ForceWithLease_AbsentRefPlainPush covers the
// absent-ref branch of the #1872 lease fix: when the run branch does NOT yet
// exist on the remote, observeRemoteHead returns "" and the push proceeds with
// NO lease flag (creating a ref cannot be non-fast-forward). The branch is
// created at the new HEAD.
func TestCommitAndPush_FreshFetchBase_ForceWithLease_AbsentRefPlainPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-1872/stage-fresh"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Capture the actual push invocation. The branch-created outcome alone does
	// NOT establish the plain-push contract — it would pass even if a bare
	// --force-with-lease had been added (a create cannot be non-fast-forward, so
	// git accepts the push either way). The load-bearing assertion is on the push
	// FLAGS: an absent remote ref must be pushed PLAIN, because observeRemoteHead
	// returns "" and binding a lease to a to-be-created ref is meaningless.
	var commands []*exec.Cmd
	var pushArgs []string
	p := &Pusher{
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if gitSubcommand(args) == "push" {
				pushArgs = append([]string(nil), args...)
			}
			return recordRemoteCommands(&commands)(ctx, name, args...)
		},
	}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "fresh ship",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		ForceWithLease: true,
	})
	if err != nil {
		t.Fatalf("CommitAndPush (FreshFetchBase+ForceWithLease, absent ref): %v", err)
	}

	assertRemotePolicies(t, commands, false)
	// The push must have run and carried NO --force-with-lease flag.
	if pushArgs == nil {
		t.Fatal("push was never invoked")
	}
	for _, a := range pushArgs {
		if strings.HasPrefix(a, "--force-with-lease") {
			t.Errorf("absent-ref push must be plain; got lease flag %q in push args %v", a, pushArgs)
		}
	}

	got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch)
	if got != res.HeadSHA {
		t.Errorf("bare branch sha = %q, want new HeadSHA %q (branch created by plain push)", got, res.HeadSHA)
	}
}

// TestCommitAndPush_FreshFetchBase_ForceWithLease_MovedRefFailsLease pins the
// load-bearing safety property of the #1872 lease binding: the lease is bound to
// the SHA observeRemoteHead observed, so a remote ref that MOVED between the
// ls-remote observation and the push (the live remote head no longer equals the
// observed value) must FAIL the lease and the push must fail loud rather than
// blindly overwriting. Without it the sole-writer overwrite silently degrades to
// an unconditional --force, and a regression weakening the lease to a plain
// --force would pass every other test in this suite. The move is simulated (per
// the concern's own suggestion) by intercepting the ls-remote observation to
// report a STALE SHA differing from the branch's real remote head; git then
// rejects --force-with-lease=<branch>:<staleObserved> because the live ref does
// not match. A plain-force regression would let this push succeed and overwrite
// the remote head, tripping this test.
func TestCommitAndPush_FreshFetchBase_ForceWithLease_MovedRefFailsLease(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-1872/stage-moved"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	authoritativeTip := mustGitOut(t, repo, "rev-parse", "HEAD")

	// The run branch's REAL current head on the remote (a prior partial ship),
	// pushed via URL so no local tracking ref exists (the FreshFetchBase case
	// that routes through observeRemoteHead).
	if err := os.WriteFile(filepath.Join(repo, "stale.txt"), []byte("prior ship\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "prior ship")
	realRemoteHead := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, append(urlPushNoTrackingArgs(bare), "push", bare, "HEAD:"+branch)...)

	// Precondition: no tracking ref for the run branch, or the lease would bind
	// to it instead of routing through observeRemoteHead and the test would no
	// longer exercise the moved-ref path (a raw URL push writes one on git >=
	// 2.56, #4767).
	trackCmd := exec.Command("git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	trackCmd.Dir = repo
	if err := trackCmd.Run(); err == nil {
		t.Fatalf("precondition: expected NO tracking ref for %s", branch)
	}

	// Return to the authoritative base and make the agent edit.
	mustGit(t, repo, "reset", "--hard", authoritativeTip)
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate the ref moving after observation: the lease observation reports a
	// STALE SHA (authoritativeTip, a real but different commit) that no longer
	// equals the branch's live remote head (realRemoteHead), so the bound
	// --force-with-lease must reject. observeRemoteHead parses the leading field,
	// so a space-separated `<sha> refs/heads/<branch>` line is sufficient.
	p := &Pusher{
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if gitSubcommand(args) == "ls-remote" {
				return exec.CommandContext(ctx, "printf", "%s refs/heads/%s\n", authoritativeTip, branch)
			}
			return exec.CommandContext(ctx, name, args...)
		},
	}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "standalone re-ship over a moved ref",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		ForceWithLease: true,
	})

	// The push must fail loud — the lease bound to the stale observed value
	// rejects because the live remote head moved.
	if err == nil {
		t.Fatal("CommitAndPush must fail: a lease bound to a stale observed SHA must reject a moved remote ref")
	}
	if !strings.Contains(err.Error(), "push") {
		t.Errorf("error %q must surface the failed push", err.Error())
	}

	// The remote head must be UNCHANGED — the rejected push overwrote nothing.
	got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch)
	if got != realRemoteHead {
		t.Errorf("remote branch sha = %q, want unchanged %q (lease must block the overwrite)", got, realRemoteHead)
	}
}

// TestCommitAndPush_RebaseFromRemote_FetchesViaRemoteURL pins #772: the
// RebaseFromRemote path must fetch the shared branch over args.RemoteURL (the
// run's authenticated HTTPS URL), NOT the named `origin` remote, which in the
// operator's checkout is typically an SSH URL whose auth depends on an SSH
// agent that may be unavailable. The test wires `origin` to a deliberately
// unreachable SSH-style URL while passing a good bare repo as RemoteURL; the
// rebase path must still succeed and advance the bare branch to the new HEAD.
// On the old code (fetch+pull against `origin`) this fails exit 128.
func TestCommitAndPush_RebaseFromRemote_FetchesViaRemoteURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-shared772"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)

	p := &Pusher{}

	// Child A: first child establishes the shared branch on the bare remote
	// via the checkout -b path (origin still points at the good bare repo).
	mustGit(t, repo, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "child A",
		RemoteURL:         bare,
		UpdateTrackingRef: true,
	}); err != nil {
		t.Fatalf("child A CommitAndPush: %v", err)
	}

	// Now break `origin`: repoint it at an unreachable SSH URL, reproducing
	// the operator checkout whose SSH agent is unavailable. The fixed code
	// fetches args.RemoteURL (the good bare repo), so this must not matter.
	mustGit(t, repo, "remote", "set-url", "origin", "git@example.invalid:kuhlman-labs/fishhawk.git")

	// Child B: subsequent child takes the RebaseFromRemote path. The fetch
	// targets RemoteURL=bare, sidestepping the broken origin.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resB, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "child B",
		RemoteURL:         bare,
		RebaseFromRemote:  true,
		UpdateTrackingRef: true,
	})
	if err != nil {
		t.Fatalf("child B CommitAndPush (#772 SSH-origin regression): %v", err)
	}

	// The bare remote's shared branch advanced to child B's HEAD, and the
	// reapplied stash (b.txt) is part of that commit.
	got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch)
	if got != resB.HeadSHA {
		t.Errorf("bare branch sha = %q, want child B HeadSHA %q", got, resB.HeadSHA)
	}
	tree := mustGitOut(t, repo, "--git-dir="+bare, "ls-tree", "--name-only", branch)
	if !strings.Contains(tree, "b.txt") {
		t.Errorf("bare branch tree missing reapplied edit b.txt; got %q", tree)
	}
}

// TestCommitAndPush_FreshFetchBase_CutsFromFetchedTipNotAmbientHEAD pins #861
// (ADR-035 prevention): a standalone run branch must be cut from the freshly-
// FETCHED authoritative base (origin/main), NOT the ambient local HEAD, so a
// foreign commit another writer made in the same shared checkout (the #797
// shape) cannot ride in as the run branch base. The test advances the local
// ambient HEAD with a foreign commit that is NEVER pushed to the bare remote,
// writes an agent working-tree edit, then calls CommitAndPush with
// FreshFetchBase="main". It asserts: (a) the foreign commit is NOT an ancestor
// of the run-branch HEAD; (b) the run branch's parent and result.BaseSHA both
// equal the fetched origin/main tip (not the foreign ambient HEAD); (c) the
// agent edit is present in the committed tree (stash/pop preserved it across
// the base reset).
func TestCommitAndPush_FreshFetchBase_CutsFromFetchedTipNotAmbientHEAD(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-861/stage-x"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	// Establish the bare remote with main at the authoritative tip and push it.
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	authoritativeTip := mustGitOut(t, repo, "rev-parse", "HEAD")

	// A FOREIGN writer advances the local ambient HEAD with a commit that is
	// NEVER pushed to the bare remote — the 509a62c analogue from #797. On the
	// old code (checkout -b from ambient HEAD) this commit would become the run
	// branch base.
	if err := os.WriteFile(filepath.Join(repo, "foreign.txt"), []byte("foreign\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "foreign writer commit (never pushed)")
	foreignSHA := mustGitOut(t, repo, "rev-parse", "HEAD")

	// The agent's uncommitted working-tree edit, which must survive the base
	// reset via stash/pop.
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})
	if err != nil {
		t.Fatalf("CommitAndPush (FreshFetchBase): %v", err)
	}

	// (a) The foreign ambient-HEAD commit must NOT be an ancestor of the run
	// branch HEAD — it was laundered out by cutting from the fetched base.
	if isAncestor(t, repo, foreignSHA, "HEAD") {
		t.Errorf("foreign commit %s is an ancestor of run-branch HEAD; it leaked into the branch base", foreignSHA)
	}

	// (b) The run branch's first parent and result.BaseSHA both equal the
	// fetched origin/main tip, not the foreign ambient HEAD.
	parent := mustGitOut(t, repo, "rev-parse", "HEAD^")
	if parent != authoritativeTip {
		t.Errorf("run branch parent = %q, want fetched origin/main tip %q", parent, authoritativeTip)
	}
	if res.BaseSHA != authoritativeTip {
		t.Errorf("result.BaseSHA = %q, want fetched origin/main tip %q", res.BaseSHA, authoritativeTip)
	}
	if res.BaseSHA == foreignSHA {
		t.Errorf("result.BaseSHA = foreign ambient HEAD %q; must be the fetched tip", foreignSHA)
	}

	// (c) The agent edit is present in the committed tree (stash/pop preserved
	// it across the checkout -B FETCH_HEAD base reset).
	tree := mustGitOut(t, repo, "ls-tree", "--name-only", "-r", "HEAD")
	if !strings.Contains(tree, "agent.txt") {
		t.Errorf("committed tree missing agent edit agent.txt; got %q", tree)
	}
	// And the foreign file is NOT in the tree (it was never on the fetched base
	// and the agent didn't create it).
	if strings.Contains(tree, "foreign.txt") {
		t.Errorf("committed tree unexpectedly contains foreign.txt; got %q", tree)
	}
}

// TestCommitAndPush_FreshFetchBase_StashPopConflict drives the #866 hardened
// pop-conflict path end-to-end against a real bare remote. origin/main advances
// a line that the agent's uncommitted working-tree edit ALSO changes
// (divergent edit to the same line), so reapplying the stashed edit onto the
// freshly-fetched base conflicts. It asserts: (a) the error is
// ErrBaseRebaseConflict; (b) the stash entry survives; (c) the working tree is
// clean with no unmerged paths after the reset --hard abort; (d) nothing was
// pushed to the bare remote.
func TestCommitAndPush_FreshFetchBase_StashPopConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-866/stage-x"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	// Bare remote with main at the initial tip.
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// origin/main advances the shared line, then the local checkout is reset
	// back to the initial commit so the advance only exists on the remote tip
	// (the fresh fetch will pull it in). This mirrors the authoritative base
	// moving ahead of the ambient checkout.
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("remote-advanced line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "remote advances shared line")
	mustGit(t, repo, "push", "origin", "main")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")

	// The agent's uncommitted edit to the SAME line — divergent from the remote
	// advance, so reapplying it onto the fetched tip conflicts.
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("agent-edited line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})

	// (a) The error is the dedicated rebase-conflict sentinel.
	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("CommitAndPush error = %v, want ErrBaseRebaseConflict", err)
	}

	// (a2) The error is the typed *BaseRebaseConflictError carrying the
	// conflict context for the runner's bounded re-invoke (#989): the
	// conflicted path, the conflict-marker hunks captured before the abort,
	// and the agent's stashed patch captured after it.
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) {
		t.Fatalf("CommitAndPush error = %v, want *BaseRebaseConflictError via errors.As", err)
	}
	if len(bre.ConflictPaths) != 1 || bre.ConflictPaths[0] != "shared.txt" {
		t.Errorf("ConflictPaths = %v, want [shared.txt]", bre.ConflictPaths)
	}
	if !strings.Contains(bre.ConflictHunks, "<<<<<<<") {
		t.Errorf("ConflictHunks must contain conflict markers, got: %q", bre.ConflictHunks)
	}
	if !strings.Contains(bre.StashPatch, "agent-edited line") {
		t.Errorf("StashPatch must contain the agent's stashed edit, got: %q", bre.StashPatch)
	}

	// (b) The snapshot commit survives the conflicted restore — recoverable by
	// the SHA the typed error names, with refs/stash untouched (#4648).
	assertConflictSnapshotRetained(t, repo, bre)

	// (c) The working tree is clean with no unmerged paths after reset --hard.
	if unmerged := mustGitOut(t, repo, "ls-files", "--unmerged"); strings.TrimSpace(unmerged) != "" {
		t.Errorf("ls-files --unmerged not empty after abort: %q", unmerged)
	}
	if status := mustGitOut(t, repo, "status", "--porcelain"); strings.Contains(status, "UU") {
		t.Errorf("working tree has conflict markers (UU) after abort: %q", status)
	}

	// (d) Nothing was pushed — the run branch does not exist on the bare remote.
	out, lsErr := exec.Command("git", "--git-dir="+bare, "ls-remote", bare, branch).Output()
	if lsErr != nil {
		t.Fatalf("ls-remote: %v", lsErr)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("run branch %q was pushed to the bare remote on a conflicted pop: %q", branch, string(out))
	}
}

// assertConflictSnapshotRetained pins the ADR-115 D2 (#4648) recovery channel
// for a conflicted restore: the typed error names a snapshot commit
// (SnapshotSHA) and carries the `git stash apply <sha>` recovery in its text,
// a refs/fishhawk/stash/ ref still resolves to that commit, and the shared
// refs/stash stack was never written.
func assertConflictSnapshotRetained(t *testing.T, repo string, bre *BaseRebaseConflictError) {
	t.Helper()
	if bre.SnapshotSHA == "" {
		t.Fatalf("BaseRebaseConflictError names no snapshot commit: %v", bre)
	}
	if !strings.Contains(bre.Error(), "git stash apply "+bre.SnapshotSHA) {
		t.Errorf("conflict error %q does not carry the `git stash apply %s` recovery", bre.Error(), bre.SnapshotSHA)
	}
	refs := mustGitOut(t, repo, "for-each-ref", "--format=%(objectname)", "refs/fishhawk/stash/")
	if !strings.Contains(refs, bre.SnapshotSHA) {
		t.Errorf("no refs/fishhawk/stash/ ref retains snapshot %s after the conflict (refs: %q)", bre.SnapshotSHA, refs)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q; the shared refs/stash stack must never be written", list)
	}
}

// TestCommitAndPush_RebaseFromRemote_SiblingAppendConflict_CapturesContext pins
// the exact #989 regression shape (run 8342436e / child 4e595927): a shared
// decomposition branch carries an earlier sibling's commit that APPENDED at an
// anchor line, and the current child's uncommitted working tree appends a
// different line at the SAME anchor — a trivially-resolvable keep-both
// conflict. The stash-reapply onto the fetched shared-branch tip conflicts,
// and the typed error must carry BOTH sides of the conflict (the sibling's
// committed addition in the hunks, the child's own addition in the stash
// patch) so the re-invoke prompt can instruct a keep-both re-land.
func TestCommitAndPush_RebaseFromRemote_SiblingAppendConflict_CapturesContext(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-989shared"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "registry.txt"), []byte("header\nanchor\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	// Child 1's commit lands on the shared branch on the remote: an append at
	// the anchor. The local checkout is reset back so the addition only exists
	// on the remote tip (the RebaseFromRemote fetch pulls it in).
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "registry.txt"), []byte("header\nanchor\nchild-one addition\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "child 1 appends at anchor")
	mustGit(t, repo, "push", "origin", branch)
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")

	// Child 2's uncommitted append at the SAME anchor.
	if err := os.WriteFile(filepath.Join(repo, "registry.txt"), []byte("header\nanchor\nchild-two addition\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &Pusher{}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:          repo,
		Branch:           branch,
		CommitMessage:    "child 2",
		RemoteURL:        bare,
		RebaseFromRemote: true,
	})

	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("CommitAndPush error = %v, want ErrBaseRebaseConflict", err)
	}
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) {
		t.Fatalf("CommitAndPush error = %v, want *BaseRebaseConflictError via errors.As", err)
	}
	if len(bre.ConflictPaths) != 1 || bre.ConflictPaths[0] != "registry.txt" {
		t.Errorf("ConflictPaths = %v, want [registry.txt]", bre.ConflictPaths)
	}
	// Both-sides context: the hunks carry the conflict markers plus the
	// sibling's committed addition AND the child's own addition (the
	// half-applied working tree holds both between the markers); the stash
	// patch carries the child's un-landed slice.
	if !strings.Contains(bre.ConflictHunks, "<<<<<<<") {
		t.Errorf("ConflictHunks must contain conflict markers, got: %q", bre.ConflictHunks)
	}
	if !strings.Contains(bre.ConflictHunks, "child-one addition") ||
		!strings.Contains(bre.ConflictHunks, "child-two addition") {
		t.Errorf("ConflictHunks must carry both sides of the append conflict, got: %q", bre.ConflictHunks)
	}
	if !strings.Contains(bre.StashPatch, "child-two addition") {
		t.Errorf("StashPatch must contain the child's own stashed addition, got: %q", bre.StashPatch)
	}

	// Clean-abort invariants hold unchanged (#866): snapshot retained, tree
	// clean, remote tip untouched.
	assertConflictSnapshotRetained(t, repo, bre)
	if unmerged := mustGitOut(t, repo, "ls-files", "--unmerged"); strings.TrimSpace(unmerged) != "" {
		t.Errorf("ls-files --unmerged not empty after abort: %q", unmerged)
	}
	if got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch); got != remoteTip {
		t.Errorf("remote branch tip = %q, want unchanged %q (no push on conflicted pop)", got, remoteTip)
	}
}

// TestCommitAndPush_FreshFetchBase_ConflictCaptureFailure pins the #989
// degradation contract: when the CONFIRMED-conflict context captures fail (the
// `git diff` hunk read and the `git stash show -p` patch read both error), the
// error keeps full ErrBaseRebaseConflict semantics — typed, unwrapping to the
// sentinel, conflicted paths intact from the already-read unmerged listing —
// with the failed captures degraded to empty fields, and the #866 clean-abort
// invariants (stash preserved, tree reset, no push) still hold.
func TestCommitAndPush_FreshFetchBase_ConflictCaptureFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-989degraded"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("remote-advanced line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "remote advances shared line")
	mustGit(t, repo, "push", "origin", "main")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")

	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("agent-edited line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cmd override: delegate to real git EXCEPT the two best-effort context
	// captures — the bare `git diff` hunk read and the `git stash show`
	// patch read — which are rewritten to an unknown flag so they exit
	// non-zero, while the conflict probe, the abort, and everything else run
	// normally against the real repo.
	p := &Pusher{
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			op := gitOperands(args)
			if len(op) > 0 && op[0] == "diff" && !slices.Contains(op, "--cached") {
				return exec.CommandContext(ctx, name, "diff", "--fishhawk-no-such-flag")
			}
			if len(op) >= 2 && op[0] == "stash" && op[1] == "show" {
				return exec.CommandContext(ctx, name, "stash", "show", "--fishhawk-no-such-flag")
			}
			return exec.CommandContext(ctx, name, args...)
		},
	}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})

	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("CommitAndPush error = %v, want ErrBaseRebaseConflict despite capture failures", err)
	}
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) {
		t.Fatalf("CommitAndPush error = %v, want *BaseRebaseConflictError via errors.As", err)
	}
	if len(bre.ConflictPaths) != 1 || bre.ConflictPaths[0] != "shared.txt" {
		t.Errorf("ConflictPaths = %v, want [shared.txt] (from the already-read unmerged listing)", bre.ConflictPaths)
	}
	if bre.ConflictHunks != "" {
		t.Errorf("ConflictHunks must degrade to empty on a failed capture, got: %q", bre.ConflictHunks)
	}
	if bre.StashPatch != "" {
		t.Errorf("StashPatch must degrade to empty on a failed capture, got: %q", bre.StashPatch)
	}

	// Clean-abort invariants hold unchanged.
	assertConflictSnapshotRetained(t, repo, bre)
	if unmerged := mustGitOut(t, repo, "ls-files", "--unmerged"); strings.TrimSpace(unmerged) != "" {
		t.Errorf("ls-files --unmerged not empty after abort: %q", unmerged)
	}
	out, lsErr := exec.Command("git", "--git-dir="+bare, "ls-remote", bare, branch).Output()
	if lsErr != nil {
		t.Fatalf("ls-remote: %v", lsErr)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("run branch %q was pushed to the bare remote on a conflicted pop: %q", branch, string(out))
	}
}

// TestCommitAndPush_FreshFetchBase_LsFilesProbeFailure drives the #893 double-
// failure branch of popStash: `git stash pop` fails AND the subsequent
// `git ls-files --unmerged` conflict-detection probe also fails. The pop is made
// to conflict by the same divergent-edit setup as the conflict test, but a
// Pusher.Cmd override rewrites ONLY the `ls-files --unmerged` invocation to an
// unknown flag so it exits non-zero (lsErr != nil) while every other git call
// runs normally against the real repo. It asserts: (a) the error is non-nil and
// surfaces both the pop failure and the ls-files detection failure, but is NOT
// ErrBaseRebaseConflict (the conflict was never confirmed); (b) the best-effort
// reset --hard ran — no unmerged entries and no UU markers remain; (c) nothing
// was pushed to the bare remote.
func TestCommitAndPush_FreshFetchBase_LsFilesProbeFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-893/stage-x"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")

	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// origin/main advances the shared line; the local checkout is reset back so
	// the advance only exists on the remote tip (the fresh fetch pulls it in).
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("remote-advanced line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "remote advances shared line")
	mustGit(t, repo, "push", "origin", "main")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")

	// The agent's uncommitted divergent edit to the SAME line, so reapplying the
	// stash onto the fetched tip conflicts.
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("agent-edited line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cmd override: delegate to real git for everything EXCEPT the
	// `ls-files --unmerged` conflict-detection probe, which is rewritten to an
	// unknown flag so it exits non-zero (lsErr != nil) — forcing the
	// double-failure branch while reset --hard still runs against the real repo.
	p := &Pusher{
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if op := gitOperands(args); len(op) >= 2 && op[0] == "ls-files" && op[1] == "--unmerged" {
				return exec.CommandContext(ctx, name, "ls-files", "--fishhawk-no-such-flag")
			}
			return exec.CommandContext(ctx, name, args...)
		},
	}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})

	// (a) Non-nil error that surfaces the pop failure and the ls-files detection
	// failure, but NOT ErrBaseRebaseConflict (conflict never confirmed).
	if err == nil {
		t.Fatal("CommitAndPush error = nil, want non-nil double-failure error")
	}
	if errors.Is(err, ErrBaseRebaseConflict) {
		t.Errorf("CommitAndPush error = %v, must NOT be ErrBaseRebaseConflict (conflict unconfirmed)", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "ls-files") || !strings.Contains(msg, "stash apply") {
		t.Errorf("error %q must surface both the snapshot-restore failure and the ls-files detection failure", msg)
	}

	// (b) The best-effort reset --hard ran — the tree is clean.
	if unmerged := mustGitOut(t, repo, "ls-files", "--unmerged"); strings.TrimSpace(unmerged) != "" {
		t.Errorf("ls-files --unmerged not empty after reset: %q", unmerged)
	}
	if status := mustGitOut(t, repo, "status", "--porcelain"); strings.Contains(status, "UU") {
		t.Errorf("working tree has conflict markers (UU) after reset: %q", status)
	}

	// (c) Nothing was pushed — the run branch does not exist on the bare remote.
	out, lsErr := exec.Command("git", "--git-dir="+bare, "ls-remote", bare, branch).Output()
	if lsErr != nil {
		t.Fatalf("ls-remote: %v", lsErr)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("run branch %q was pushed to the bare remote on a double-failure pop: %q", branch, string(out))
	}
}

// TestCommitAndPush_RebaseFromRemote_StashPopConflict pins the #866 hardened
// pop-conflict path for the decomposed-child shared-branch route, which routes
// through the SAME popStash helper as FreshFetchBase. The shared branch advances
// on the remote (another writer changes a line) while the agent's uncommitted
// edit changes the same line divergently, so reapplying the stash onto the
// freshly-fetched branch tip conflicts. It asserts the same contract: (a) the
// error is ErrBaseRebaseConflict; (b) the stash entry survives; (c) the working
// tree is clean with no unmerged paths after the reset --hard abort; (d) the
// remote branch was NOT advanced by a child-B push (no push on a conflicted pop).
func TestCommitAndPush_RebaseFromRemote_StashPopConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const branch = "fishhawk/run-shared866"

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	p := &Pusher{}

	// Child A establishes the shared branch on the bare remote with shared.txt
	// still at "base line" (the dirty change is an unrelated file).
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "child A",
		RemoteURL:         bare,
		UpdateTrackingRef: true,
	}); err != nil {
		t.Fatalf("child A CommitAndPush: %v", err)
	}

	// Another writer advances the shared branch on the remote, changing the
	// shared line. The local checkout is reset back so the advance only exists
	// on the remote tip (the RebaseFromRemote fetch pulls it in).
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("remote-advanced line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "remote advances shared line")
	mustGit(t, repo, "push", "origin", branch)
	remoteTip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "reset", "--hard", "HEAD~1")

	// The agent's uncommitted divergent edit to the SAME line.
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("agent-edited line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:          repo,
		Branch:           branch,
		CommitMessage:    "child B",
		RemoteURL:        bare,
		RebaseFromRemote: true,
	})

	// (a) The error is the dedicated rebase-conflict sentinel.
	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("CommitAndPush error = %v, want ErrBaseRebaseConflict", err)
	}

	// (b) The snapshot commit survives the conflicted restore — recoverable.
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) {
		t.Fatalf("CommitAndPush error = %v, want *BaseRebaseConflictError via errors.As", err)
	}
	assertConflictSnapshotRetained(t, repo, bre)

	// (c) The working tree is clean with no unmerged paths after reset --hard.
	if unmerged := mustGitOut(t, repo, "ls-files", "--unmerged"); strings.TrimSpace(unmerged) != "" {
		t.Errorf("ls-files --unmerged not empty after abort: %q", unmerged)
	}
	if status := mustGitOut(t, repo, "status", "--porcelain"); strings.Contains(status, "UU") {
		t.Errorf("working tree has conflict markers (UU) after abort: %q", status)
	}

	// (d) The remote shared branch was NOT advanced by a child-B push — its tip
	// is unchanged from the other writer's commit.
	if got := mustGitOut(t, repo, "--git-dir="+bare, "rev-parse", branch); got != remoteTip {
		t.Errorf("remote branch tip = %q, want unchanged %q (no push on conflicted pop)", got, remoteTip)
	}
}

// TestCaptureHead_AttachedReturnsBranchName asserts that on a normal attached
// HEAD, CaptureHead returns the short branch name and detached=false (#911) —
// the restore target the runner force-checks-out after the run-branch switch.
func TestCaptureHead_AttachedReturnsBranchName(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	ref, detached, err := CaptureHead(context.Background(), repo)
	if err != nil {
		t.Fatalf("CaptureHead: %v", err)
	}
	if detached {
		t.Errorf("detached = true, want false on an attached HEAD")
	}
	if ref != "main" {
		t.Errorf("ref = %q, want %q", ref, "main")
	}
}

// TestCaptureHead_DetachedReturnsSHA asserts the hosted actions/checkout shape:
// on a detached HEAD, `git symbolic-ref` exits non-zero and CaptureHead falls
// back to the commit SHA with detached=true (#911).
func TestCaptureHead_DetachedReturnsSHA(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	sha := mustGitOut(t, repo, "rev-parse", "HEAD")
	// Detach HEAD at the current commit (the actions/checkout shape).
	mustGit(t, repo, "checkout", "--detach", sha)

	ref, detached, err := CaptureHead(context.Background(), repo)
	if err != nil {
		t.Fatalf("CaptureHead: %v", err)
	}
	if !detached {
		t.Errorf("detached = false, want true on a detached HEAD")
	}
	if ref != sha {
		t.Errorf("ref = %q, want SHA %q", ref, sha)
	}
}

// TestRestoreHead_SwitchesOffDirtyRunBranch is the load-bearing #911 seam:
// from a run branch carrying staged-modified tracked files, RestoreHead
// force-switches back to the original branch, leaves the tree CLEAN, and
// leaves the run-branch commit reachable via its branch ref (no committed work
// lost — HEAD just moved off the branch).
func TestRestoreHead_SwitchesOffDirtyRunBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	const runBranch = "fishhawk/run-x/stage-y"

	// Simulate a run: switch to the run branch, commit an edit (the pushed
	// run-branch commit), then leave a staged-modified tracked file dirty (the
	// failed-pass tree shape).
	mustGit(t, repo, "checkout", "-b", runBranch)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# run-branch commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "config", "user.name", "run")
	mustGit(t, repo, "config", "user.email", "run@example.com")
	mustGit(t, repo, "commit", "-am", "run-branch work")
	runCommit := mustGitOut(t, repo, "rev-parse", "HEAD")
	// Now dirty the tree with a staged-modified tracked file — checkout would
	// refuse this without --force.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "README.md")

	if err := RestoreHead(context.Background(), repo, "main"); err != nil {
		t.Fatalf("RestoreHead: %v", err)
	}

	// Back on the original branch.
	if got := mustGitOut(t, repo, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Errorf("HEAD branch = %q, want %q", got, "main")
	}
	// Tree is clean — the staged-modified tracked file was discarded by --force.
	if got := mustGitOut(t, repo, "status", "--porcelain"); got != "" {
		t.Errorf("status --porcelain = %q, want clean", got)
	}
	// The run-branch commit survives: its branch ref still points at it.
	if got := mustGitOut(t, repo, "rev-parse", runBranch); got != runCommit {
		t.Errorf("run branch tip = %q, want preserved %q", got, runCommit)
	}
}

// isAncestor reports whether maybeAncestor is an ancestor of ref via
// `git merge-base --is-ancestor` (exit 0 = ancestor, exit 1 = not).
func isAncestor(t *testing.T, dir, maybeAncestor, ref string) bool {
	t.Helper()
	cmd := exec.Command("git", "merge-base", "--is-ancestor", maybeAncestor, ref)
	cmd.Dir = dir
	return cmd.Run() == nil
}

// TestAuthConfigEnv covers each branch of authConfigEnv, the process-scoped
// auth builder that replaced the persistent configureExtraheader write (#1933).
// It asserts (1) an http/https RemoteURL with a non-empty PushToken yields the
// maintenance pins, then the EMPTY extraheader reset and the Basic header
// derived from base64(x-access-token:token), scoped to the host key;
// (2) an empty token yields nil (ambient auth); (3) a file-path / SSH RemoteURL
// yields nil even with a token; and (4) an http:// URL scopes the env to the
// http host key. This is a pure function so it needs no git binary or repo.
func TestAuthConfigEnv(t *testing.T) {
	const (
		token    = "ghs-test-token"
		httpsURL = "https://github.com/kuhlman-labs/fishhawk.git"
		httpsKey = "http.https://github.com/.extraheader"
	)
	wantHeader := "AUTHORIZATION: basic " +
		base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))

	// https + token: the 9-entry env — the maintenance pins at indices 0-1
	// (ADR-115 D2, #4648), then the empty reset entry BEFORE the Basic
	// header, both scoped to the https host key.
	env, err := authConfigEnv(httpsURL, token)
	if err != nil {
		t.Fatalf("authConfigEnv(https+token): %v", err)
	}
	want := []string{
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=maintenance.auto",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto",
		"GIT_CONFIG_VALUE_1=0",
		"GIT_CONFIG_KEY_2=" + httpsKey,
		"GIT_CONFIG_VALUE_2=",
		"GIT_CONFIG_KEY_3=" + httpsKey,
		"GIT_CONFIG_VALUE_3=" + wantHeader,
	}
	if !slices.Equal(env, want) {
		t.Errorf("authConfigEnv(https+token) =\n  %v\nwant\n  %v", env, want)
	}

	// Empty token → nil env (ambient-auth path).
	if env, err := authConfigEnv(httpsURL, ""); err != nil || env != nil {
		t.Errorf("authConfigEnv(empty token) = (%v, %v), want (nil, nil)", env, err)
	}

	// File-path and SSH RemoteURLs → nil even with a token (the #772 branch).
	for _, u := range []string{"/tmp/origin.git", "git@github.com:kuhlman-labs/fishhawk.git"} {
		if env, err := authConfigEnv(u, token); err != nil || env != nil {
			t.Errorf("authConfigEnv(%q, token) = (%v, %v), want (nil, nil)", u, env, err)
		}
	}

	// http:// (not https) → env scoped to the http host key.
	httpEnv, err := authConfigEnv("http://127.0.0.1:8080/repo.git", token)
	if err != nil {
		t.Fatalf("authConfigEnv(http+token): %v", err)
	}
	const httpKey = "http.http://127.0.0.1:8080/.extraheader"
	wantHTTP := []string{
		"GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_0=maintenance.auto",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto",
		"GIT_CONFIG_VALUE_1=0",
		"GIT_CONFIG_KEY_2=" + httpKey,
		"GIT_CONFIG_VALUE_2=",
		"GIT_CONFIG_KEY_3=" + httpKey,
		"GIT_CONFIG_VALUE_3=" + wantHeader,
	}
	if !slices.Equal(httpEnv, wantHTTP) {
		t.Errorf("authConfigEnv(http+token) =\n  %v\nwant\n  %v", httpEnv, wantHTTP)
	}
}

// TestCommitAndPush_DumbHTTP_NoHeaderPersistence_WireAuth is the #1933
// end-to-end no-persistence + wire-auth test. It drives CommitAndPush through a
// REAL git fetch and ls-remote over git's dumb HTTP protocol (plain GETs served
// by an httptest.Server rooted at a bare repo; no network beyond httptest) and a
// push that fails BY CONSTRUCTION (dumb HTTP is fetch-only), making the run an
// ERROR exit path. The FreshFetchBase+ForceWithLease routing exercises BOTH the
// base fetch AND observeRemoteHead's ls-remote against the recording server, and
// the recorder captures EVERY request's path + Authorization values so auth is
// asserted PER call site — both the fetch's and the ls-remote's /info/refs GET
// must authenticate — not merely in aggregate (binding condition 1). It asserts:
//
//   - (wire auth + stale reset) NO /info/refs request arrived unauthenticated and
//     at least two did WITH auth (the fetch and the ls-remote each issue one), and
//     every authenticated request carried EXACTLY ONE Authorization header equal to
//     the FRESH token's Basic value — with a stale persisted
//     `http.<url>.extraheader` pre-planted, a duplicate would appear if the
//     empty-value reset entry did not clear it (#199/#200), a missing header if the
//     GIT_CONFIG_* env never reached git (git < 2.31), and an unauthenticated
//     /info/refs if authEnv were dropped from the fetch or the ls-remote call site;
//   - (no persistence on an error exit) after CommitAndPush returns its push
//     error, the config FILE carries only the pre-planted value (or nothing) —
//     the run added no extraheader, so the #1933 pollution is impossible.
//
// The companion no-pre-plant variant proves the key is entirely absent afterward.
func TestCommitAndPush_DumbHTTP_NoHeaderPersistence_WireAuth(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const (
		token  = "ghs-fresh-token-1933"
		branch = "fishhawk/run-1933/stage-x"
	)
	wireAuth := "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	staleValue := "AUTHORIZATION: basic " +
		base64.StdEncoding.EncodeToString([]byte("x-access-token:stale-persisted"))

	for _, tc := range []struct {
		name     string
		prePlant bool
	}{
		{"stale persisted header pre-planted", true},
		{"no pre-planted header", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()

			// Bare remote seeded with an initial commit on main, prepared for
			// dumb HTTP with `git update-server-info` (writes info/refs +
			// objects/info/packs so plain-GET fetch/ls-remote resolve).
			seed := filepath.Join(dir, "seed")
			bare := filepath.Join(dir, "remote.git")
			if err := os.Mkdir(seed, 0o755); err != nil {
				t.Fatal(err)
			}
			mustGit(t, seed, "init", "--initial-branch=main")
			mustGit(t, seed, "config", "user.name", "seed")
			mustGit(t, seed, "config", "user.email", "seed@example.com")
			if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGit(t, seed, "add", "-A")
			mustGit(t, seed, "commit", "-m", "seed")
			mustGit(t, seed, "init", "--bare", bare)
			mustGit(t, seed, "push", bare, "main")
			mustGit(t, bare, "update-server-info")

			// Recording dumb-HTTP server: capture EVERY request's path and its
			// Authorization header values (not only the authenticated ones), then
			// serve static files. Recording all requests is what lets the auth be
			// asserted per call site — an UNauthenticated ls-remote /info/refs (the
			// regression binding condition 1 targets) is invisible to an auth-only
			// recorder.
			var mu sync.Mutex
			type recordedReq struct {
				path string
				auth []string
			}
			var requests []recordedReq
			fileSrv := http.FileServer(http.Dir(bare))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, recordedReq{path: r.URL.Path, auth: r.Header.Values("Authorization")})
				mu.Unlock()
				fileSrv.ServeHTTP(w, r)
			}))
			defer srv.Close()

			// Local repo the run operates in. Its own history is irrelevant —
			// FreshFetchBase fetches main from the server and checks the run
			// branch out from FETCH_HEAD; only the agent's uncommitted edit rides.
			local := filepath.Join(dir, "local")
			if err := os.Mkdir(local, 0o755); err != nil {
				t.Fatal(err)
			}
			mustGit(t, local, "init", "--initial-branch=main")
			mustGit(t, local, "config", "user.name", "init")
			mustGit(t, local, "config", "user.email", "init@example.com")
			if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("# local\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGit(t, local, "add", "-A")
			mustGit(t, local, "commit", "-m", "local initial")

			hostKey, err := pushHost(srv.URL)
			if err != nil {
				t.Fatalf("pushHost(%q): %v", srv.URL, err)
			}
			key := "http." + hostKey + ".extraheader"
			if tc.prePlant {
				// The actions/checkout / legacy-runner pollution shape: a stale
				// URL-scoped extraheader persisted in the (shared) config file.
				mustGit(t, local, "config", "--local", key, staleValue)
			}

			// Agent edit.
			if err := os.WriteFile(filepath.Join(local, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			p := &Pusher{}
			_, err = p.CommitAndPush(context.Background(), CommitAndPushArgs{
				RepoDir:        local,
				Branch:         branch,
				CommitMessage:  "agent change",
				RemoteURL:      srv.URL,
				FreshFetchBase: "main",
				ForceWithLease: true,
				PushToken:      token,
			})
			// The push over dumb HTTP is fetch-only, so CommitAndPush MUST fail at
			// the push — this is the error-exit fixture for the no-persistence check.
			if err == nil {
				t.Fatal("expected CommitAndPush to fail at the dumb-HTTP push (fetch-only)")
			}

			// (a) Wire auth. The FreshFetchBase fetch AND observeRemoteHead's
			// ls-remote each issue a dumb-HTTP GET on /info/refs. Assert auth PER
			// call site: no /info/refs arrived unauthenticated, and at least two did
			// WITH auth (one for the fetch, one for the ls-remote). If a regression
			// dropped authEnv from observeRemoteHead, its /info/refs would arrive
			// unauthenticated while the fetch's stayed authenticated — green under
			// an aggregate assertion, caught here (binding condition 1).
			mu.Lock()
			reqs := append([]recordedReq(nil), requests...)
			mu.Unlock()
			var infoRefsAuthed, infoRefsUnauthed int
			for _, rq := range reqs {
				if !strings.HasSuffix(rq.path, "/info/refs") {
					continue
				}
				if len(rq.auth) == 0 {
					infoRefsUnauthed++
				} else {
					infoRefsAuthed++
				}
			}
			if infoRefsUnauthed != 0 {
				t.Errorf("saw %d UNauthenticated /info/refs request(s); the fetch and the ls-remote must each authenticate (authEnv dropped from a call site?)", infoRefsUnauthed)
			}
			if infoRefsAuthed < 2 {
				t.Errorf("saw %d authenticated /info/refs request(s), want >= 2 (the FreshFetchBase fetch AND observeRemoteHead's ls-remote)", infoRefsAuthed)
			}

			// Every request that carried auth carried EXACTLY ONE Authorization
			// header equal to the fresh token — a stale pre-planted header the
			// empty-value reset entry failed to clear would show as a duplicate
			// (#199/#200), a missing GIT_CONFIG_* env as none (git < 2.31).
			var authed int
			for i, rq := range reqs {
				if len(rq.auth) == 0 {
					continue
				}
				authed++
				if len(rq.auth) != 1 {
					t.Errorf("request %d (%s) carried %d Authorization headers %v, want exactly 1 (stale-header reset failed → duplicate)", i, rq.path, len(rq.auth), rq.auth)
					continue
				}
				if rq.auth[0] != wireAuth {
					t.Errorf("request %d (%s) Authorization = %q, want fresh %q", i, rq.path, rq.auth[0], wireAuth)
				}
			}
			if authed == 0 {
				t.Fatal("server received no authenticated requests — wire auth was not exercised")
			}

			// (b) No persistence on the error exit path: the config FILE carries
			// only the pre-planted value (or nothing) — the run added nothing.
			got := gitConfigGetAll(t, local, key)
			if tc.prePlant {
				if want := []string{staleValue}; !slices.Equal(got, want) {
					t.Errorf("post-run config --get-all = %v, want only the pre-planted %v (run persisted a header!)", got, want)
				}
			} else if len(got) != 0 {
				t.Errorf("post-run config --get-all = %v, want none (run persisted a header!)", got)
			}
		})
	}
}

// wireReq records one dumb-HTTP request's path and its Authorization header
// values, so the base-establishment wire tests below can assert auth PER call
// site (an UNauthenticated /info/refs is invisible to an auth-only recorder).
type wireReq struct {
	path string
	auth []string
}

// dumbHTTPBranchRemote stands up a bare remote seeded with main plus a pushed
// run branch, served over git's dumb HTTP protocol by a RECORDING httptest
// server, and a fresh local repo whose `origin` points at that server. It is
// the base-establishment analogue of the CommitAndPush wire fixture (#1951): it
// pre-plants a STALE `http.<host>.extraheader` in the local config (when
// prePlant) so the env-scoped reset entry is exercised, and returns the local
// repo path, the extraheader config key for the server host, the pushed
// run-branch tip SHA, an accessor for the recorded requests, and a server
// closer the caller defers.
func dumbHTTPBranchRemote(t *testing.T, branch string, prePlant bool, staleValue string) (local, key, remoteTip string, reqs func() []wireReq, closeSrv func()) {
	t.Helper()
	dir := t.TempDir()

	seed := filepath.Join(dir, "seed")
	bare := filepath.Join(dir, "remote.git")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "init", "--initial-branch=main")
	mustGit(t, seed, "config", "user.name", "seed")
	mustGit(t, seed, "config", "user.email", "seed@example.com")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "seed")
	// The run branch the base-establishment fetch targets.
	mustGit(t, seed, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(seed, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "run-branch tip")
	remoteTip = mustGitOut(t, seed, "rev-parse", "HEAD")
	mustGit(t, seed, "init", "--bare", bare)
	mustGit(t, seed, "push", bare, "main")
	mustGit(t, seed, "push", bare, branch)
	mustGit(t, bare, "update-server-info")

	var mu sync.Mutex
	var requests []wireReq
	fileSrv := http.FileServer(http.Dir(bare))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, wireReq{path: r.URL.Path, auth: r.Header.Values("Authorization")})
		mu.Unlock()
		fileSrv.ServeHTTP(w, r)
	}))

	local = filepath.Join(dir, "local")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, local, "init", "--initial-branch=main")
	mustGit(t, local, "config", "user.name", "init")
	mustGit(t, local, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("# local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, local, "add", "-A")
	mustGit(t, local, "commit", "-m", "local initial")
	// `origin` names the recording server by URL — the base-establishment
	// helpers fetch/ls-remote by remote NAME and AuthEnvForRemote resolves it.
	mustGit(t, local, "remote", "add", "origin", srv.URL)

	hostKey, err := pushHost(srv.URL)
	if err != nil {
		srv.Close()
		t.Fatalf("pushHost(%q): %v", srv.URL, err)
	}
	key = "http." + hostKey + ".extraheader"
	if prePlant {
		mustGit(t, local, "config", "--local", key, staleValue)
	}

	return local, key, remoteTip, func() []wireReq {
		mu.Lock()
		defer mu.Unlock()
		return append([]wireReq(nil), requests...)
	}, srv.Close
}

// assertInfoRefsFreshAuth asserts every /info/refs request authenticated with
// EXACTLY the fresh token (no unauthenticated request, no duplicate from a
// stale header that the reset entry failed to clear), and at least one did.
func assertInfoRefsFreshAuth(t *testing.T, reqs []wireReq, wireAuth string) {
	t.Helper()
	var authed, unauthed int
	for i, rq := range reqs {
		if !strings.HasSuffix(rq.path, "/info/refs") {
			continue
		}
		if len(rq.auth) == 0 {
			unauthed++
			continue
		}
		authed++
		if len(rq.auth) != 1 {
			t.Errorf("request %d (%s) carried %d Authorization headers %v, want exactly 1 (stale-header reset failed → duplicate)", i, rq.path, len(rq.auth), rq.auth)
			continue
		}
		if rq.auth[0] != wireAuth {
			t.Errorf("request %d (%s) Authorization = %q, want fresh %q", i, rq.path, rq.auth[0], wireAuth)
		}
	}
	if unauthed != 0 {
		t.Errorf("saw %d UNauthenticated /info/refs request(s); the base-establishment fetch/ls-remote must authenticate (authEnv dropped from the call site?)", unauthed)
	}
	if authed == 0 {
		t.Fatal("server received no authenticated /info/refs request — env-scoped auth was not exercised")
	}
}

// TestCheckoutRemoteBranch_DumbHTTP_EnvScopedAuth is the #1951 end-to-end
// regression reproducing the run-0ae81e43 fix-up_base_checkout failure: a stale
// persisted `http.<host>.extraheader` in the shared config would ride along as a
// duplicate/wrong Authorization header (or, once the base fetch stopped reading
// ambient config, break outright). It drives CheckoutRemoteBranch (and its
// detached sibling) through a REAL git fetch over dumb HTTP against a recording
// server, with the stale header pre-planted, and asserts:
//
//   - (token path) the fetch's /info/refs carried EXACTLY the fresh token — the
//     env-scoped reset neutralized the stale header — the checkout SUCCEEDED and
//     returned the run-branch tip, HEAD is on the branch, and afterwards the
//     config FILE still carries only the pre-planted value (nothing persisted);
//   - (empty-token path) auth is ambient byte-identical: the request carries
//     ONLY the stale header (no reset without a token — protects the GHA
//     actions/checkout ambient flow).
func TestCheckoutRemoteBranch_DumbHTTP_EnvScopedAuth(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	const (
		token  = "ghs-fresh-checkout-1951"
		branch = "fishhawk/run-1951/stage-x"
	)
	wireAuth := "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	staleValue := "AUTHORIZATION: basic " +
		base64.StdEncoding.EncodeToString([]byte("x-access-token:stale-persisted"))

	t.Run("on-branch token wins over stale header", func(t *testing.T) {
		local, key, remoteTip, reqs, closeSrv := dumbHTTPBranchRemote(t, branch, true, staleValue)
		defer closeSrv()

		tip, err := CheckoutRemoteBranch(context.Background(), local, "origin", branch, token, nil)
		if err != nil {
			t.Fatalf("CheckoutRemoteBranch: %v", err)
		}
		if tip != remoteTip {
			t.Errorf("returned tip = %q, want the remote run-branch tip %q", tip, remoteTip)
		}
		if got := mustGitOut(t, local, "symbolic-ref", "--short", "HEAD"); got != branch {
			t.Errorf("HEAD = %q, want on the run branch %q", got, branch)
		}
		if got := mustGitOut(t, local, "rev-parse", "HEAD"); got != remoteTip {
			t.Errorf("HEAD sha = %q, want %q", got, remoteTip)
		}
		assertInfoRefsFreshAuth(t, reqs(), wireAuth)
		if got := gitConfigGetAll(t, local, key); !slices.Equal(got, []string{staleValue}) {
			t.Errorf("post-run config --get-all = %v, want only the pre-planted %v (run persisted a header!)", got, []string{staleValue})
		}
	})

	t.Run("detached token wins over stale header", func(t *testing.T) {
		local, key, remoteTip, reqs, closeSrv := dumbHTTPBranchRemote(t, branch, true, staleValue)
		defer closeSrv()

		tip, err := CheckoutRemoteBranchDetached(context.Background(), local, "origin", branch, token)
		if err != nil {
			t.Fatalf("CheckoutRemoteBranchDetached: %v", err)
		}
		if tip != remoteTip {
			t.Errorf("returned tip = %q, want the remote run-branch tip %q", tip, remoteTip)
		}
		// A detached HEAD claims no branch name; symbolic-ref exits non-zero.
		if _, err := exec.Command("git", "-C", local, "symbolic-ref", "--quiet", "HEAD").Output(); err == nil {
			t.Error("HEAD is on a branch, want DETACHED after CheckoutRemoteBranchDetached")
		}
		if got := mustGitOut(t, local, "rev-parse", "HEAD"); got != remoteTip {
			t.Errorf("HEAD sha = %q, want %q", got, remoteTip)
		}
		assertInfoRefsFreshAuth(t, reqs(), wireAuth)
		if got := gitConfigGetAll(t, local, key); !slices.Equal(got, []string{staleValue}) {
			t.Errorf("post-run config --get-all = %v, want only the pre-planted %v (run persisted a header!)", got, []string{staleValue})
		}
	})

	t.Run("empty token keeps ambient stale header", func(t *testing.T) {
		local, _, _, reqs, closeSrv := dumbHTTPBranchRemote(t, branch, true, staleValue)
		defer closeSrv()

		if _, err := CheckoutRemoteBranch(context.Background(), local, "origin", branch, "", nil); err != nil {
			t.Fatalf("CheckoutRemoteBranch (empty token): %v", err)
		}
		// No token → no reset entry → the fetch carries the ambient stale header
		// exactly (the GHA actions/checkout ambient flow, unchanged). The fresh
		// token never appears; the stale value is what git sends.
		staleWire := strings.TrimPrefix(staleValue, "AUTHORIZATION: ")
		var sawStale, sawFresh bool
		for _, rq := range reqs() {
			if !strings.HasSuffix(rq.path, "/info/refs") {
				continue
			}
			for _, a := range rq.auth {
				if a == staleWire {
					sawStale = true
				}
				if a == wireAuth {
					sawFresh = true
				}
			}
		}
		if !sawStale {
			t.Error("empty-token fetch did not carry the ambient stale header — the no-token path must not reset ambient auth (GHA regression)")
		}
		if sawFresh {
			t.Error("empty-token fetch carried the fresh token — no token was supplied")
		}
	})
}

// TestRemoteHasBranch_DumbHTTP_EnvScopedAuth pins the wave-base ls-remote guard
// (#1363) against the same #1951 env-scoped auth fixture: with a stale header
// pre-planted and a token supplied, the ls-remote authenticates with exactly the
// fresh token and returns the correct existence answer.
func TestRemoteHasBranch_DumbHTTP_EnvScopedAuth(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	const (
		token  = "ghs-fresh-lsremote-1951"
		branch = "fishhawk/run-1951/consolidated"
	)
	wireAuth := "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	staleValue := "AUTHORIZATION: basic " +
		base64.StdEncoding.EncodeToString([]byte("x-access-token:stale-persisted"))

	local, _, _, reqs, closeSrv := dumbHTTPBranchRemote(t, branch, true, staleValue)
	defer closeSrv()

	exists, err := RemoteHasBranch(context.Background(), local, "origin", branch, token)
	if err != nil {
		t.Fatalf("RemoteHasBranch: %v", err)
	}
	if !exists {
		t.Errorf("RemoteHasBranch = false, want true (the run branch was pushed to the remote)")
	}
	assertInfoRefsFreshAuth(t, reqs(), wireAuth)

	// A genuinely-absent branch on the same authenticated remote is a clean
	// (false, nil), still authenticating with the fresh token.
	absent, err := RemoteHasBranch(context.Background(), local, "origin", "never/pushed", token)
	if err != nil {
		t.Fatalf("RemoteHasBranch(absent): %v", err)
	}
	if absent {
		t.Error("RemoteHasBranch = true for a branch never pushed, want false")
	}
}

// TestAuthEnvForRemote is the unit table for the base-establishment auth-env
// resolver (#1951): an https remote yields the 9 GIT_CONFIG entries (the
// maintenance pins, then the reset+set pair keyed to the remote host); ssh/file remotes, an unconfigured remote name, and an empty token
// all degrade to nil (ambient auth).
func TestAuthEnvForRemote(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	const token = "ghs-auth-env-1951"

	newRepoWithRemote := func(t *testing.T, remoteURL string) string {
		t.Helper()
		repo := t.TempDir()
		mustGit(t, repo, "init", "--initial-branch=main")
		if remoteURL != "" {
			mustGit(t, repo, "remote", "add", "origin", remoteURL)
		}
		return repo
	}

	t.Run("https remote yields keyed entries", func(t *testing.T) {
		repo := newRepoWithRemote(t, "https://github.com/kuhlman-labs/fishhawk.git")
		got := AuthEnvForRemote(context.Background(), repo, "origin", token)
		header := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
		want := []string{
			"GIT_CONFIG_COUNT=4",
			"GIT_CONFIG_KEY_0=maintenance.auto",
			"GIT_CONFIG_VALUE_0=false",
			"GIT_CONFIG_KEY_1=gc.auto",
			"GIT_CONFIG_VALUE_1=0",
			"GIT_CONFIG_KEY_2=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_2=",
			"GIT_CONFIG_KEY_3=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_3=" + header,
		}
		if !slices.Equal(got, want) {
			t.Errorf("AuthEnvForRemote(https) = %v, want %v", got, want)
		}
	})

	t.Run("ssh remote → nil", func(t *testing.T) {
		repo := newRepoWithRemote(t, "git@github.com:kuhlman-labs/fishhawk.git")
		if got := AuthEnvForRemote(context.Background(), repo, "origin", token); got != nil {
			t.Errorf("AuthEnvForRemote(ssh) = %v, want nil", got)
		}
	})

	t.Run("file remote → nil", func(t *testing.T) {
		repo := newRepoWithRemote(t, filepath.Join(t.TempDir(), "bare.git"))
		if got := AuthEnvForRemote(context.Background(), repo, "origin", token); got != nil {
			t.Errorf("AuthEnvForRemote(file) = %v, want nil", got)
		}
	})

	t.Run("unconfigured remote → nil", func(t *testing.T) {
		repo := newRepoWithRemote(t, "")
		if got := AuthEnvForRemote(context.Background(), repo, "origin", token); got != nil {
			t.Errorf("AuthEnvForRemote(no remote) = %v, want nil", got)
		}
	})

	t.Run("empty token → nil", func(t *testing.T) {
		repo := newRepoWithRemote(t, "https://github.com/kuhlman-labs/fishhawk.git")
		if got := AuthEnvForRemote(context.Background(), repo, "origin", ""); got != nil {
			t.Errorf("AuthEnvForRemote(empty token) = %v, want nil", got)
		}
	})
}

// TestCommitAndPush_FileRemote_TokenBearing_NoPersistence_NoArgvLeak pins two
// properties of a SUCCESSFUL token-bearing CommitAndPush over a file remote
// (authConfigEnv no-ops on the non-http scheme, so the happy path is reachable
// without a network): (binding condition 2) the config file carries ZERO
// extraheader entries afterward — a successful run persists no credential — and
// (plan step 6) the token never appears on any git argv, the discipline the
// env-scoped config exists to preserve (a `-c` flag would leak it to `ps`).
func TestCommitAndPush_FileRemote_TokenBearing_NoPersistence_NoArgvLeak(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const token = "ghs-file-token-1933"
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)

	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var commands []*exec.Cmd
	var recorded [][]string
	p := &Pusher{
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			recorded = append(recorded, append([]string{name}, args...))
			return recordRemoteCommands(&commands)(ctx, name, args...)
		},
	}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/file/branch",
		CommitMessage: "agent change",
		RemoteURL:     bare,
		PushToken:     token,
	})
	if err != nil {
		t.Fatalf("CommitAndPush (file remote + token): %v", err)
	}
	assertRemotePolicies(t, commands, false)
	if res.NoChanges {
		t.Fatal("expected NoChanges=false on a dirty tree")
	}

	// (binding condition 2) A successful token-bearing run persisted no
	// extraheader anywhere in the config file.
	if extra := gitConfigExtraheaders(t, repo); len(extra) != 0 {
		t.Errorf("successful token-bearing CommitAndPush persisted extraheader(s) %v, want none", extra)
	}

	// (plan step 6) The token never reached git's argv.
	tokenB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	for _, inv := range recorded {
		for _, a := range inv {
			if strings.Contains(a, token) || strings.Contains(a, tokenB64) {
				t.Errorf("token leaked onto git argv: %v", inv)
			}
		}
	}
}

// TestCommitAndPush_PushEnvCarriesAuthConfig asserts, at the Cmd recording seam,
// that the PUSH invocation carries the process-scoped GIT_CONFIG_* auth entries
// (binding condition 1's env-propagation requirement — dumb HTTP cannot serve a
// push, so the push's auth is verified here rather than on the wire). It uses an
// unreachable https RemoteURL so the plain-path push is CONSTRUCTED (env set)
// then fails at connect; the env is captured on the recorded *exec.Cmd, and the
// token is additionally asserted absent from every git argv.
func TestCommitAndPush_PushEnvCarriesAuthConfig(t *testing.T) {
	withOperatorConfig(t, func(t *testing.T, expected [][2]string) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available")
		}

		const (
			token    = "ghs-env-token-1933"
			httpsURL = "https://127.0.0.1:1/kuhlman-labs/fishhawk.git"
		)
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var pushCmd *exec.Cmd
		var recorded [][]string
		p := &Pusher{
			Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				c := exec.CommandContext(ctx, name, args...)
				recorded = append(recorded, append([]string{name}, args...))
				if gitSubcommand(args) == "push" {
					pushCmd = c
				}
				return c
			},
		}
		_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:       repo,
			Branch:        "fishhawk/env/branch",
			CommitMessage: "agent change",
			RemoteURL:     httpsURL,
			PushToken:     token,
		})
		if err == nil {
			t.Fatal("expected push to the unreachable https remote to fail")
		}
		if pushCmd == nil {
			t.Fatal("push command was never constructed")
		}

		host, err := pushHost(httpsURL)
		if err != nil {
			t.Fatalf("pushHost(%q): %v", httpsURL, err)
		}
		key := "http." + host + ".extraheader"
		header := "AUTHORIZATION: basic " +
			base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))

		assertEffectiveConfig(t, pushCmd.Env, append(expected, [2]string{key, ""}, [2]string{key, header}))
		if slices.Contains(pushCmd.Args, "credential.helper=") {
			t.Fatal("authenticated push disabled helpers")
		}

		// The token stays off argv even though it is threaded via env.
		tokenB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		for _, inv := range recorded {
			for _, a := range inv {
				if strings.Contains(a, token) || strings.Contains(a, tokenB64) {
					t.Errorf("token leaked onto git argv: %v", inv)
				}
			}
		}
	})
}

// TestCommitAndPush_RebaseFetchEnvCarriesAuthConfig asserts, at the Cmd recording
// seam, that the RebaseFromRemote base fetch carries the process-scoped
// GIT_CONFIG_* auth entries — the shared-branch decomposed-child fetch path
// (#772/#1933). The dumb-HTTP wire test routes via FreshFetchBase, so without this
// the RebaseFromRemote fetch's authEnv threading is asserted by no test at either
// seam; a regression dropping env from that one call site would surface only in
// production operator-checkout fetches. It uses an unreachable https RemoteURL so
// the fetch is CONSTRUCTED (env set) then fails at connect; the env is captured on
// the recorded *exec.Cmd, and the token is asserted absent from every git argv.
func TestCommitAndPush_RebaseFetchEnvCarriesAuthConfig(t *testing.T) {
	withOperatorConfig(t, func(t *testing.T, expected [][2]string) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available")
		}

		const (
			token    = "ghs-rebase-token-1933"
			httpsURL = "https://127.0.0.1:1/kuhlman-labs/fishhawk.git"
		)
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var fetchCmd *exec.Cmd
		var recorded [][]string
		p := &Pusher{
			Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				c := exec.CommandContext(ctx, name, args...)
				recorded = append(recorded, append([]string{name}, args...))
				if gitSubcommand(args) == "fetch" {
					fetchCmd = c
				}
				return c
			},
		}
		_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:          repo,
			Branch:           "fishhawk/rebase/branch",
			CommitMessage:    "agent change",
			RemoteURL:        httpsURL,
			PushToken:        token,
			RebaseFromRemote: true,
		})
		if err == nil {
			t.Fatal("expected the RebaseFromRemote fetch to the unreachable https remote to fail")
		}
		if fetchCmd == nil {
			t.Fatal("RebaseFromRemote fetch command was never constructed")
		}

		host, err := pushHost(httpsURL)
		if err != nil {
			t.Fatalf("pushHost(%q): %v", httpsURL, err)
		}
		key := "http." + host + ".extraheader"
		header := "AUTHORIZATION: basic " +
			base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))

		assertEffectiveConfig(t, fetchCmd.Env, append(expected, [2]string{key, ""}, [2]string{key, header}))
		if slices.Contains(fetchCmd.Args, "credential.helper=") {
			t.Fatal("authenticated fetch disabled helpers")
		}
		// Approval condition C1 (#4648): the base fetch's stderr is classified by
		// IsLockContention, so it runs under the C locale — the EFFECTIVE (last)
		// LC_ALL/LANG of the child env must be C.
		for _, name := range []string{"LC_ALL", "LANG"} {
			if got, _ := lookupEnv(fetchCmd.Env, name); got != "C" {
				t.Errorf("RebaseFromRemote fetch effective %s = %q, want C (lock-retry classified op must run under the C locale)", name, got)
			}
		}

		// The token stays off argv even though it is threaded via env.
		tokenB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		for _, inv := range recorded {
			for _, a := range inv {
				if strings.Contains(a, token) || strings.Contains(a, tokenB64) {
					t.Errorf("token leaked onto git argv: %v", inv)
				}
			}
		}
	})
}

// gitConfigGetAll returns every local value of a git config key in config
// order, or nil when the key is absent (`git config --get-all` exits 1 for a
// missing key). The no-persistence assertions run it WITHOUT the GIT_CONFIG_*
// env, so it sees only what was written to the config FILE — which the #1933
// fix guarantees is nothing the run added.
func gitConfigGetAll(t *testing.T, dir, key string) []string {
	t.Helper()
	cmd := exec.Command("git", "config", "--local", "--get-all", key)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		// ONLY exit 1 is the documented "key absent" signal. Any other failure
		// (bad cwd, corrupt config, git missing → non-1 exit or a non-ExitError)
		// must fail loud, not degrade to "absent" and let the no-persistence
		// assertions pass vacuously.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil
		}
		t.Fatalf("git config --get-all %s: %v (stderr: %s)", key, err, gitConfigProbeStderr(err))
	}
	var vals []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line != "" {
			vals = append(vals, line)
		}
	}
	return vals
}

// gitConfigExtraheaders returns every local `http.<url>.extraheader` config
// entry (as "key value" lines), or nil when none exist. It is the success-path
// no-persistence probe: a token-bearing CommitAndPush must leave the config
// file with zero extraheader entries (#1933).
func gitConfigExtraheaders(t *testing.T, dir string) []string {
	t.Helper()
	cmd := exec.Command("git", "config", "--local", "--get-regexp", `^http\..*\.extraheader$`)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		// ONLY exit 1 is "no match". Any other failure must fail loud so the
		// success-path no-persistence assertion cannot pass vacuously.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil
		}
		t.Fatalf("git config --get-regexp extraheader: %v (stderr: %s)", err, gitConfigProbeStderr(err))
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// gitConfigProbeStderr surfaces the captured stderr from a `git config` probe
// that failed for a non-exit-1 reason, so the fail-loud message in the config
// helpers names WHY the probe broke. cmd.Output() populates *exec.ExitError's
// Stderr when the command's Stderr was left nil, which is the case here.
func gitConfigProbeStderr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return ""
}

// TestDirtyPaths_EnumeratesModifiedAndUntracked: DirtyPaths reports tracked
// modifications, tracked deletions, and untracked files — including files
// inside a brand-new directory listed individually (-uall, the #691
// rationale) — and an empty list on a clean tree.
func TestDirtyPaths_EnumeratesModifiedAndUntracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	clean, err := DirtyPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyPaths (clean): %v", err)
	}
	if len(clean) != 0 {
		t.Fatalf("DirtyPaths on a clean tree = %v, want empty", clean)
	}

	if err := os.WriteFile(filepath.Join(repo, "tracked-del.txt"), []byte("doomed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "add tracked-del")

	// Tracked modification, tracked deletion, untracked file, and an
	// untracked file inside a brand-new directory.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "tracked-del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "stray.txt"), []byte("stray\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "newdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "newdir", "inner.txt"), []byte("inner\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dirty, err := DirtyPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyPaths: %v", err)
	}
	got := make(map[string]bool, len(dirty))
	for _, p := range dirty {
		got[p] = true
	}
	for _, want := range []string{"README.md", "tracked-del.txt", "stray.txt", "newdir/inner.txt"} {
		if !got[want] {
			t.Errorf("DirtyPaths missing %q; got %v", want, dirty)
		}
	}
	if len(dirty) != 4 {
		t.Errorf("DirtyPaths = %v, want exactly 4 paths", dirty)
	}
}

// TestStagedPaths_IndexColumnOnly: StagedPaths reads the INDEX column of
// `git status --porcelain -uall` (#3434). A staged add, a staged modify and a
// partially-staged `MM` file are returned; an unstaged modify, a tracked
// delete not yet added, and an untracked file are NOT; a clean tree returns
// empty. This is the discrimination the not_staged unused-grant disposition
// rests on: DirtyPaths lists every one of these, StagedPaths only the ones
// whose content the verified commit carried.
func TestStagedPaths_IndexColumnOnly(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	clean, err := StagedPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("StagedPaths (clean): %v", err)
	}
	if len(clean) != 0 {
		t.Fatalf("StagedPaths on a clean tree = %v, want empty", clean)
	}

	for _, name := range []string{"staged-mod.txt", "partial.txt", "unstaged-mod.txt", "tracked-del.txt"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "seed tracked files")

	// Staged add (A ), staged modify (M ), partially staged (MM).
	if err := os.WriteFile(filepath.Join(repo, "staged-add.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "staged-mod.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "partial.txt"), []byte("staged half\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "staged-add.txt", "staged-mod.txt", "partial.txt")
	if err := os.WriteFile(filepath.Join(repo, "partial.txt"), []byte("staged half + unstaged half\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Unstaged modify ( M), tracked delete not added ( D), untracked (??).
	if err := os.WriteFile(filepath.Join(repo, "unstaged-mod.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "tracked-del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("stray\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mustGitOut(t, repo, "status", "--porcelain", "-uall"); !strings.Contains(got, "MM partial.txt") {
		t.Fatalf("fixture did not produce an MM entry:\n%s", got)
	}

	staged, err := StagedPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("StagedPaths: %v", err)
	}
	got := make(map[string]bool, len(staged))
	for _, p := range staged {
		got[p] = true
	}
	for _, want := range []string{"staged-add.txt", "staged-mod.txt", "partial.txt"} {
		if !got[want] {
			t.Errorf("StagedPaths missing %q; got %v", want, staged)
		}
	}
	for _, absent := range []string{"unstaged-mod.txt", "tracked-del.txt", "untracked.txt"} {
		if got[absent] {
			t.Errorf("StagedPaths must not report %q (not in the index); got %v", absent, staged)
		}
	}
	if len(staged) != 3 {
		t.Errorf("StagedPaths = %v, want exactly 3 paths", staged)
	}
	// DirtyPaths, by contrast, sees all six — the set difference is the
	// not_staged disposition's input.
	dirty, err := DirtyPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyPaths: %v", err)
	}
	if len(dirty) != 6 {
		t.Errorf("DirtyPaths = %v, want exactly 6 paths", dirty)
	}
}

// TestCleanDriftPaths_RevertsNamedLeavesUndeclared: one CleanDriftPaths call
// reverts a tracked modification, a tracked deletion, and an untracked file
// while an undeclared dirty path is untouched — the concrete test for the
// pathspec-scoped snapshot semantics the helper relies on (#4648: tracked and
// untracked drift saved and reverted in one step). The snapshot ref is
// dropped, and the shared stash stack is never written.
func TestCleanDriftPaths_RevertsNamedLeavesUndeclared(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "tracked-del.txt"), []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "add tracked-del")

	// Drift: tracked modification, tracked deletion, untracked creation.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# drift\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "tracked-del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "drift-new.txt"), []byte("net new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Undeclared dirty path that must survive untouched.
	if err := os.WriteFile(filepath.Join(repo, "operator.txt"), []byte("operator edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := CleanDriftPaths(context.Background(), repo,
		[]string{"README.md", "tracked-del.txt", "drift-new.txt"})
	if err != nil {
		t.Fatalf("CleanDriftPaths: %v", err)
	}

	if got, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(got) != "# initial\n" {
		t.Errorf("README.md = %q, want reverted to HEAD content", got)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "tracked-del.txt")); string(got) != "keep me\n" {
		t.Errorf("tracked-del.txt = %q, want the deletion reverted", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "drift-new.txt")); !os.IsNotExist(err) {
		t.Errorf("drift-new.txt still exists; untracked drift must be removed")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "operator.txt")); string(got) != "operator edit\n" {
		t.Errorf("operator.txt = %q, want the undeclared path left alone", got)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want empty (the shared stash stack is never written)", list)
	}
	assertNoSnapshotRefs(t, repo)
}

// assertNoSnapshotRefs asserts no refs/fishhawk/stash/ ref is left behind.
func assertNoSnapshotRefs(t *testing.T, repo string) {
	t.Helper()
	if refs := mustGitOut(t, repo, "for-each-ref", "--format=%(refname)", "refs/fishhawk/stash/"); refs != "" {
		t.Errorf("snapshot refs left behind: %q", refs)
	}
}

// TestCleanDriftPaths_NoSharedStash pins ADR-115 D2 (#4648) for the drift
// cleanup: with an operator's entry already on the shared stash stack, a
// CleanDriftPaths that reverts real drift leaves that entry as the stack's
// only entry at the same SHA, reverts the drift, and leaves no snapshot ref.
func TestCleanDriftPaths_NoSharedStash(t *testing.T) {
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# operator stash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "stash", "push", "-m", "operator wip")
	operatorSHA := mustGitOut(t, repo, "rev-parse", "refs/stash")

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# drift\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "drift-new.txt"), []byte("net new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CleanDriftPaths(context.Background(), repo, []string{"README.md", "drift-new.txt"}); err != nil {
		t.Fatalf("CleanDriftPaths: %v", err)
	}

	if got, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(got) != "# initial\n" {
		t.Errorf("README.md = %q, want the drift reverted", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "drift-new.txt")); !os.IsNotExist(err) {
		t.Errorf("drift-new.txt still exists; untracked drift must be removed")
	}
	if got := mustGitOut(t, repo, "rev-parse", "refs/stash"); got != operatorSHA {
		t.Errorf("refs/stash = %s, want the operator's entry %s untouched", got, operatorSHA)
	}
	if n := mustGitOut(t, repo, "rev-list", "--walk-reflogs", "--count", "refs/stash"); n != "1" {
		t.Errorf("stash stack holds %s entries, want exactly the operator's 1", n)
	}
	assertNoSnapshotRefs(t, repo)
}

// TestCleanDriftPaths_NoOpKeepsOperatorStash pins the entry-created guard: a
// CleanDriftPaths call whose named paths are already clean is a "No local
// changes" stash no-op (exit 0, no entry created), and the follow-up drop
// must NOT fire — a pre-existing operator stash entry survives. Without the
// refs/stash before/after probe, the blind drop would destroy it.
func TestCleanDriftPaths_NoOpKeepsOperatorStash(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)

	// The operator's own stash entry, created before the runner's cleanup.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# operator stash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "stash", "push", "-m", "operator wip")

	// Named paths are clean (README.md was just stashed) → no-op success.
	if err := CleanDriftPaths(context.Background(), repo, []string{"README.md"}); err != nil {
		t.Fatalf("CleanDriftPaths (clean paths): %v", err)
	}
	list := mustGitOut(t, repo, "stash", "list")
	if !strings.Contains(list, "operator wip") {
		t.Errorf("stash list = %q, want the operator's pre-existing entry preserved", list)
	}

	// Empty path list short-circuits without touching git at all.
	if err := CleanDriftPaths(context.Background(), repo, nil); err != nil {
		t.Fatalf("CleanDriftPaths (empty): %v", err)
	}
}

// TestRestoreHeadPreserving_RoundTripsOperatorEdit: an operator's uncommitted
// edit named in preserve survives the forced branch switch byte-identical —
// the carve-out RestoreHead's `checkout --force` would otherwise discard.
func TestRestoreHeadPreserving_RoundTripsOperatorEdit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	mustGit(t, repo, "checkout", "-b", "fishhawk/run-943/stage-x")

	// The operator's pre-existing edit, carried onto the run branch.
	const operatorEdit = "# operator pre-existing edit\n"
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(operatorEdit), 0o644); err != nil {
		t.Fatal(err)
	}
	// Agent leftovers a plain RestoreHead would discard too — NOT preserved,
	// so the forced checkout must drop this one.
	if err := os.WriteFile(filepath.Join(repo, "agent-junk.txt"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "agent-junk.txt")
	mustGit(t, repo, "commit", "-m", "track agent junk")
	if err := os.WriteFile(filepath.Join(repo, "agent-junk.txt"), []byte("dirty junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := RestoreHeadPreserving(context.Background(), repo, "main", []string{"README.md"})
	if err != nil {
		t.Fatalf("RestoreHeadPreserving: %v", err)
	}

	if branch := mustGitOut(t, repo, "branch", "--show-current"); branch != "main" {
		t.Errorf("branch = %q, want %q", branch, "main")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(got) != operatorEdit {
		t.Errorf("README.md = %q, want the operator edit byte-identical across the restore", got)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want empty (the shared stash stack is never written)", list)
	}
	assertNoSnapshotRefs(t, repo)
}

// TestRestoreHeadPreserving_EmptyPreserveDelegates: an empty preserve set is
// exactly RestoreHead — the forced checkout discards tracked modifications
// and moves HEAD, with no stash machinery involved.
func TestRestoreHeadPreserving_EmptyPreserveDelegates(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	mustGit(t, repo, "checkout", "-b", "fishhawk/run-943/stage-y")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# discarded\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RestoreHeadPreserving(context.Background(), repo, "main", nil); err != nil {
		t.Fatalf("RestoreHeadPreserving (empty preserve): %v", err)
	}
	if branch := mustGitOut(t, repo, "branch", "--show-current"); branch != "main" {
		t.Errorf("branch = %q, want %q", branch, "main")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(got) != "# initial\n" {
		t.Errorf("README.md = %q, want tracked modification discarded (plain RestoreHead semantics)", got)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want empty (no stash on the delegate path)", list)
	}
}

// TestRestoreHeadPreserving_ConflictRetainsSnapshot: when reapplying the
// preserved edit onto the restored ref conflicts, the RestoreSnapshot (#989)
// machinery aborts cleanly — the checkout stands, the working tree is clean,
// and the operator's content stays recoverable in the RETAINED snapshot
// commit the error names (#4648), while an operator entry already on the
// shared stash stack is untouched. Never silently destroyed.
func TestRestoreHeadPreserving_ConflictRetainsSnapshot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	// An operator entry already on the shared stash stack.
	if err := os.WriteFile(filepath.Join(repo, "operator-stash.txt"), []byte("operator stash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "stash", "push", "--include-untracked", "-m", "operator wip")
	operatorSHA := mustGitOut(t, repo, "rev-parse", "refs/stash")

	// A branch whose README diverges from main's, so a stash taken on it
	// cannot reapply onto main without a conflict.
	mustGit(t, repo, "checkout", "-b", "diverged")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# diverged committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "diverge README")
	// The operator's uncommitted edit on the diverged branch.
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# operator edit on diverged\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := RestoreHeadPreserving(context.Background(), repo, "main", []string{"README.md"})
	if err == nil {
		t.Fatal("RestoreHeadPreserving = nil, want a pop-conflict error")
	}
	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Errorf("err = %v, want errors.Is ErrBaseRebaseConflict (popStash's typed conflict)", err)
	}
	if branch := mustGitOut(t, repo, "branch", "--show-current"); branch != "main" {
		t.Errorf("branch = %q, want %q (the checkout stands; only the reapply failed)", branch, "main")
	}
	if status := mustGitOut(t, repo, "status", "--porcelain"); status != "" {
		t.Errorf("status = %q, want a clean tree after the conflict abort", status)
	}
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) || bre.SnapshotSHA == "" {
		t.Fatalf("err = %v, want a *BaseRebaseConflictError naming the snapshot commit", err)
	}
	if !strings.Contains(err.Error(), "git stash apply "+bre.SnapshotSHA) {
		t.Errorf("err %q does not carry the `git stash apply %s` recovery", err.Error(), bre.SnapshotSHA)
	}
	refs := mustGitOut(t, repo, "for-each-ref", "--format=%(objectname)", "refs/fishhawk/stash/")
	if refs != bre.SnapshotSHA {
		t.Errorf("refs/fishhawk/stash/ = %q, want exactly the retained snapshot %s", refs, bre.SnapshotSHA)
	}
	if got := mustGitOut(t, repo, "show", bre.SnapshotSHA+":README.md"); got != "# operator edit on diverged" {
		t.Errorf("snapshot README.md = %q, want the operator's preserved edit", got)
	}
	if got := mustGitOut(t, repo, "rev-parse", "refs/stash"); got != operatorSHA {
		t.Errorf("refs/stash = %s, want the operator's entry %s untouched", got, operatorSHA)
	}
}

// TestDriftCleanup_EndToEnd_PreservesOperatorEdit is the #943 cross-layer
// integration test (#618 rule: the change spans the gitops primitives and the
// runner's partition orchestration, so per-layer units are not sufficient).
// Against a real repo + bare remote: the operator has a pre-existing
// uncommitted edit, the agent then modifies an in-scope file, modifies an
// out-of-scope tracked file, and creates an out-of-scope untracked file.
// CommitAndPush (ScopeFiles + FreshFetchBase, the standalone implement shape)
// pushes the scoped commit and reports the other three paths as drift; the
// runner-side sequence — partition against the pre-agent DirtyPaths snapshot,
// CleanDriftPaths the agent-introduced subset, RestoreHeadPreserving the rest
// — must end with: scoped commit on the remote, agent drift (tracked and
// untracked) gone from the working tree, and the operator's pre-existing edit
// byte-identical on the restored original ref.
func TestDriftCleanup_EndToEnd_PreservesOperatorEdit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	for name, content := range map[string]string{
		"scoped.txt":        "scoped base\n",
		"operator.txt":      "operator base\n",
		"drift-tracked.txt": "drift base\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	// The operator's pre-existing uncommitted edit, present BEFORE the agent.
	const operatorEdit = "operator pre-existing edit\n"
	if err := os.WriteFile(filepath.Join(repo, "operator.txt"), []byte(operatorEdit), 0o644); err != nil {
		t.Fatal(err)
	}

	// The pre-agent snapshot run() captures (#943).
	preDirty, err := DirtyPaths(context.Background(), repo)
	if err != nil {
		t.Fatalf("DirtyPaths (pre-agent): %v", err)
	}
	if len(preDirty) != 1 || preDirty[0] != "operator.txt" {
		t.Fatalf("pre-agent dirty = %v, want exactly [operator.txt]", preDirty)
	}

	// The agent's edits: in-scope, out-of-scope tracked, out-of-scope untracked.
	if err := os.WriteFile(filepath.Join(repo, "scoped.txt"), []byte("agent scoped edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "drift-tracked.txt"), []byte("agent drift edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "drift-new.txt"), []byte("agent net-new drift\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const branch = "fishhawk/run-943/stage-e2e"
	res, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "scoped implement commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		ScopeFiles:     []string{"scoped.txt"},
	})
	if err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	driftSet := make(map[string]bool, len(res.ScopeDrift))
	for _, p := range res.ScopeDrift {
		driftSet[p] = true
	}
	for _, want := range []string{"operator.txt", "drift-tracked.txt", "drift-new.txt"} {
		if !driftSet[want] {
			t.Fatalf("ScopeDrift = %v, want it to contain %q (path identity stable across the #866 stash cycle)", res.ScopeDrift, want)
		}
	}

	// The runner's partition (openPRAndShipArtifact): pre-agent-dirty paths
	// are preserved, the rest of the drift is agent-introduced and cleaned.
	preSet := make(map[string]bool, len(preDirty))
	for _, p := range preDirty {
		preSet[p] = true
	}
	var agentDrift, preserved []string
	for _, p := range res.ScopeDrift {
		if preSet[p] {
			preserved = append(preserved, p)
		} else {
			agentDrift = append(agentDrift, p)
		}
	}
	if err := CleanDriftPaths(context.Background(), repo, agentDrift); err != nil {
		t.Fatalf("CleanDriftPaths: %v", err)
	}
	if err := RestoreHeadPreserving(context.Background(), repo, "main", preserved); err != nil {
		t.Fatalf("RestoreHeadPreserving: %v", err)
	}

	// Final state: the scoped commit is on the remote with ONLY scoped.txt.
	if got := mustGitOut(t, bare, "show", branch+":scoped.txt"); got != "agent scoped edit" {
		t.Errorf("remote scoped.txt = %q, want the agent's in-scope edit pushed", got)
	}
	committed := mustGitOut(t, bare, "diff-tree", "-r", "--no-commit-id", "--name-only", branch)
	if committed != "scoped.txt" {
		t.Errorf("committed paths = %q, want only scoped.txt", committed)
	}
	// The operator is back on main with the pre-existing edit byte-identical.
	if got := mustGitOut(t, repo, "branch", "--show-current"); got != "main" {
		t.Errorf("branch = %q, want main", got)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "operator.txt")); string(got) != operatorEdit {
		t.Errorf("operator.txt = %q, want the pre-existing edit byte-identical", got)
	}
	// Agent drift — tracked and untracked — is gone from the working tree.
	if got, _ := os.ReadFile(filepath.Join(repo, "drift-tracked.txt")); string(got) != "drift base\n" {
		t.Errorf("drift-tracked.txt = %q, want the agent's tracked drift reverted", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "drift-new.txt")); !os.IsNotExist(err) {
		t.Error("drift-new.txt still exists; agent untracked drift must not accumulate")
	}
	// Nothing left dangling on the stash stack.
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want empty", list)
	}
	// The only dirt left is the operator's own edit.
	status := strings.TrimSpace(mustGitOut(t, repo, "status", "--porcelain", "-uall"))
	if !strings.Contains(status, "operator.txt") || strings.Contains(status, "\n") {
		t.Errorf("status = %q, want exactly one dirty path: the operator's edit", status)
	}
}

// Make sure `errors` is used so a refactor that drops the import
// stays caught by go vet/imports tooling.
var _ = errors.New

// TestCommitAndPush_ParkOnAssertionShortfall_PushesAndReportsShortfall pins the
// #2501 park mechanism: when VerifyCommit returns a
// *BindingAssertionsUnsatisfiedError — the runner's signal that the
// binding-assertion gate was the SOLE gate failure — AND
// ParkOnAssertionShortfall is set, CommitAndPush PUSHES the verified commit to
// the run branch anyway (so the held commit survives for an exempt resolution)
// and surfaces the unsatisfied assertions via AssertionShortfall instead of
// aborting.
func TestCommitAndPush_ParkOnAssertionShortfall_PushesAndReportsShortfall(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:                  repo,
		Branch:                   "fishhawk/park/assert",
		CommitMessage:            "Scoped commit",
		RemoteURL:                bare,
		ScopeFiles:               []string{"README.md"},
		ParkOnAssertionShortfall: true,
		VerifyCommit: func(_ context.Context, headSHA string, _ []string) error {
			if headSHA == "" {
				t.Error("VerifyCommit got empty headSHA")
			}
			return &BindingAssertionsUnsatisfiedError{
				Unsatisfied: []BindingAssertionResult{{Type: "file_contains", Path: "a.go", Literal: "ALPHA"}},
				Message:     "gitops: declared binding assertion(s) not satisfied by the committed tree: detail",
			}
		},
	})
	if err != nil {
		t.Fatalf("park must NOT return an error (it pushes + reports the shortfall), got: %v", err)
	}
	if len(res.AssertionShortfall) != 1 || res.AssertionShortfall[0].Path != "a.go" ||
		res.AssertionShortfall[0].Literal != "ALPHA" || res.AssertionShortfall[0].Type != "file_contains" {
		t.Errorf("AssertionShortfall = %+v, want the single declared assertion", res.AssertionShortfall)
	}
	if len(res.ScopeShortfall) != 0 {
		t.Errorf("an assertion-only park must leave ScopeShortfall empty, got %v", res.ScopeShortfall)
	}
	if res.HeadSHA == "" || res.TreeSHA == "" {
		t.Errorf("park must populate HeadSHA/TreeSHA for the held commit, got %+v", res)
	}
	out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/assert").Output()
	if gerr != nil {
		t.Fatalf("park must push the held commit to the run branch: %v", gerr)
	}
	if strings.TrimSpace(string(out)) != res.HeadSHA {
		t.Errorf("pushed branch sha = %q, want held HeadSHA %q", strings.TrimSpace(string(out)), res.HeadSHA)
	}
}

// TestCommitAndPush_ParkOnAssertionShortfall_FalseAborts pins that the SAME
// typed *BindingAssertionsUnsatisfiedError aborts the push (category-B, origin
// untouched) when ParkOnAssertionShortfall is NOT set — the strict #1171
// behavior for fix-ups and decomposed children stays byte-identical. It reads
// the REMOTE REF after the call, because the control's effect is committed
// state: the error identity alone would be byte-identical whether or not the
// guard fired.
func TestCommitAndPush_ParkOnAssertionShortfall_FalseAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/park/assertnoflag",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
		// ParkOnAssertionShortfall deliberately false.
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return &BindingAssertionsUnsatisfiedError{
				Unsatisfied: []BindingAssertionResult{{Type: "file_contains", Path: "a.go", Literal: "ALPHA"}},
				Message:     "shortfall",
			}
		},
	})
	if !errors.Is(err, ErrBindingAssertionUnsatisfied) {
		t.Fatalf("without ParkOnAssertionShortfall the typed error must abort category-B, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/assertnoflag").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted push, but the branch exists: %s", out)
	}
}

// TestCommitAndPush_ParkOnAssertionShortfall_PlainWrapAborts pins the
// typed-value-ONLY park property (#2501): a plain fmt.Errorf("%w: …") wrap of
// the ErrBindingAssertionUnsatisfied sentinel is NOT the typed value, so it
// still aborts the push before origin is touched even with the park flag set.
// This is what makes the runner's COMPOUND arm (an untyped sentinel wrap) fail
// category-B structurally rather than by promise.
func TestCommitAndPush_ParkOnAssertionShortfall_PlainWrapAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:                  repo,
		Branch:                   "fishhawk/park/assertplain",
		CommitMessage:            "Scoped commit",
		RemoteURL:                bare,
		ScopeFiles:               []string{"README.md"},
		ParkOnAssertionShortfall: true,
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return fmt.Errorf("%w: plain wrap, not the typed value", ErrBindingAssertionUnsatisfied)
		},
	})
	if !errors.Is(err, ErrBindingAssertionUnsatisfied) {
		t.Fatalf("a plain sentinel wrap must abort category-B, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/assertplain").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted push, but the branch exists: %s", out)
	}
}

// remoteBranchTipRepo builds the on-disk fixture the RemoteBranchTip tests
// share: a work repo with an `origin` bare remote carrying `main` plus one
// extra branch, returning the repo dir, the branch name, and that branch's
// exact tip SHA. Same shape as TestRemoteHasBranch's fixture — a REAL git
// remote, so the ls-remote exit-code/empty-stdout semantics the contract
// depends on are exercised for real rather than stubbed.
func remoteBranchTipRepo(t *testing.T) (repo, branch, tip string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo = filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")

	branch = "fishhawk/run-2169/stage-checkpoint"
	mustGit(t, repo, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, "held.txt"), []byte("held commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "held commit")
	mustGit(t, repo, "push", "origin", branch)

	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	tip = strings.TrimSpace(string(out))
	mustGit(t, repo, "checkout", "main")
	return repo, branch, tip
}

// TestRemoteBranchTip_ExistingBranch pins the happy path (#2169): an existing
// remote branch resolves to its exact 40-hex tip SHA, which is what the
// checkpoint resume compares the checkpointed head against.
func TestRemoteBranchTip_ExistingBranch(t *testing.T) {
	repo, branch, want := remoteBranchTipRepo(t)
	got, err := RemoteBranchTip(context.Background(), repo, "origin", branch, "")
	if err != nil {
		t.Fatalf("RemoteBranchTip: %v", err)
	}
	if got != want {
		t.Errorf("RemoteBranchTip = %q, want the branch tip %q", got, want)
	}
	if len(got) != 40 {
		t.Errorf("tip %q is not a 40-hex SHA", got)
	}
}

// TestRemoteBranchTip_AbsentBranchReturnsEmptyNoError pins the load-bearing
// contract distinction (#2169 risk 1): `git ls-remote` exits 0 with EMPTY
// stdout for a no-match, so an ABSENT branch must be ("", nil) — NOT an error.
// The resume guard reads the empty tip as "branch gone" and refuses, which is a
// different verdict from "the probe failed".
func TestRemoteBranchTip_AbsentBranchReturnsEmptyNoError(t *testing.T) {
	repo, _, _ := remoteBranchTipRepo(t)
	got, err := RemoteBranchTip(context.Background(), repo, "origin", "fishhawk/never-created", "")
	if err != nil {
		t.Fatalf("an absent branch must NOT error (ls-remote exits 0 with empty stdout), got: %v", err)
	}
	if got != "" {
		t.Errorf("an absent branch must return an empty tip, got %q", got)
	}
}

// TestRemoteBranchTip_LsRemoteErrorReturnsError pins the other side of that
// contract: an ls-remote FAILURE (here an unreachable remote) returns a
// non-nil error and an empty SHA, so the caller can fail loud instead of
// mistaking a transient fault for a moved branch.
func TestRemoteBranchTip_LsRemoteErrorReturnsError(t *testing.T) {
	repo, branch, _ := remoteBranchTipRepo(t)
	// Point a second remote at a path that is not a repository.
	mustGit(t, repo, "remote", "add", "broken", filepath.Join(t.TempDir(), "does-not-exist.git"))
	got, err := RemoteBranchTip(context.Background(), repo, "broken", branch, "")
	if err == nil {
		t.Fatal("an unreachable remote must return an error")
	}
	if got != "" {
		t.Errorf("an errored probe must return an empty tip, got %q", got)
	}
}

// TestRemoteBranchTip_EmptyBranchRejected pins the argument guard: an empty
// branch name errors rather than running an ls-remote for "refs/heads/", which
// would match nothing and be indistinguishable from an absent branch.
func TestRemoteBranchTip_EmptyBranchRejected(t *testing.T) {
	repo, _, _ := remoteBranchTipRepo(t)
	if _, err := RemoteBranchTip(context.Background(), repo, "origin", "", ""); err == nil {
		t.Fatal("an empty branch must be rejected")
	}
}

// TestRemoteBranchTipURL_ExistingBranch pins the happy path (#2884): the
// URL-addressed sibling resolves an existing remote branch to its exact 40-hex
// tip SHA, probing the bare repo by PATH (as a URL) rather than a remote name.
func TestRemoteBranchTipURL_ExistingBranch(t *testing.T) {
	repo, branch, want := remoteBranchTipRepo(t)
	bare := mustGitOut(t, repo, "remote", "get-url", "origin")
	got, err := RemoteBranchTipURL(context.Background(), repo, bare, branch, "")
	if err != nil {
		t.Fatalf("RemoteBranchTipURL: %v", err)
	}
	if got != want {
		t.Errorf("RemoteBranchTipURL = %q, want the branch tip %q", got, want)
	}
	if len(got) != 40 {
		t.Errorf("tip %q is not a 40-hex SHA", got)
	}
}

// TestRemoteBranchTipURL_AbsentBranchReturnsEmptyNoError pins the load-bearing
// contract distinction (#2884): `git ls-remote` exits 0 with EMPTY stdout for a
// no-match, so an ABSENT branch must be ("", nil) — NOT an error. The fix-up
// landing check reads the empty tip as "push did not land" (category B), a
// different verdict from "the probe failed" (category C).
func TestRemoteBranchTipURL_AbsentBranchReturnsEmptyNoError(t *testing.T) {
	repo, _, _ := remoteBranchTipRepo(t)
	bare := mustGitOut(t, repo, "remote", "get-url", "origin")
	got, err := RemoteBranchTipURL(context.Background(), repo, bare, "fishhawk/never-created", "")
	if err != nil {
		t.Fatalf("an absent branch must NOT error (ls-remote exits 0 with empty stdout), got: %v", err)
	}
	if got != "" {
		t.Errorf("an absent branch must return an empty tip, got %q", got)
	}
}

// TestRemoteBranchTipURL_UnreadableRemoteReturnsError pins the other side of
// that contract: an ls-remote FAILURE (here a URL that is not a repository)
// returns a non-nil error and an empty SHA, so the caller fails infra
// (category C) instead of mistaking an unreadable remote for a moved branch.
func TestRemoteBranchTipURL_UnreadableRemoteReturnsError(t *testing.T) {
	repo, branch, _ := remoteBranchTipRepo(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist.git")
	got, err := RemoteBranchTipURL(context.Background(), repo, missing, branch, "")
	if err == nil {
		t.Fatal("an unreadable remote URL must return an error")
	}
	if got != "" {
		t.Errorf("an errored probe must return an empty tip, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// #2548 — build-required scope drift, the THIRD scope-completeness park class
// (decomposed children only).
// ---------------------------------------------------------------------------

// TestBuildRequiredDriftError_UnwrapsToCommittedTestsFailed pins the load-bearing
// property of the typed carrier: it unwraps to the ErrCommittedTestsFailed
// sentinel, so EVERY existing errors.Is(err, ErrCommittedTestsFailed)
// classification site — the runner's category-B mapping and its test_gate_failed
// event selection — keeps its current verdict with no edit. It also pins
// Error()'s one rule (Message verbatim, sentinel text when empty) and that
// errors.As extracts through the pointer receiver.
func TestBuildRequiredDriftError_UnwrapsToCommittedTestsFailed(t *testing.T) {
	paths := []string{"backend/internal/server/prompt.go"}
	withMsg := &BuildRequiredDriftError{Paths: paths, Message: "full narrative"}
	if !errors.Is(withMsg, ErrCommittedTestsFailed) {
		t.Fatal("BuildRequiredDriftError must unwrap to ErrCommittedTestsFailed; every existing classification site depends on it")
	}
	if withMsg.Error() != "full narrative" {
		t.Errorf("Error() = %q, want the Message verbatim", withMsg.Error())
	}
	empty := &BuildRequiredDriftError{Paths: paths}
	if empty.Error() != ErrCommittedTestsFailed.Error() {
		t.Errorf("Error() with empty Message = %q, want the sentinel text %q", empty.Error(), ErrCommittedTestsFailed.Error())
	}
	// Wrapped one level deep, errors.As still extracts it (the CommitAndPush arm).
	var extracted *BuildRequiredDriftError
	if !errors.As(fmt.Errorf("wrapped: %w", withMsg), &extracted) {
		t.Fatal("errors.As must extract *BuildRequiredDriftError through a wrap")
	}
	if len(extracted.Paths) != 1 || extracted.Paths[0] != paths[0] {
		t.Errorf("extracted Paths = %v, want %v", extracted.Paths, paths)
	}
}

// TestCommitAndPush_ParksOnBuildRequiredDrift is the #2548 park mechanism: with
// ParkOnBuildRequiredDrift set, a *BuildRequiredDriftError PUSHES the verified
// commit to the child's slice branch (so the slice's work survives the runner
// exit instead of being discarded) and surfaces BuildRequiredShortfall instead
// of aborting. Asserts COMMITTED STATE — the remote ref actually moved.
func TestCommitAndPush_ParksOnBuildRequiredDrift(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:                  repo,
		Branch:                   "fishhawk/run-parent/slice-0",
		CommitMessage:            "Scoped commit",
		RemoteURL:                bare,
		ScopeFiles:               []string{"README.md"},
		ParkOnBuildRequiredDrift: true,
		VerifyCommit: func(_ context.Context, headSHA string, _ []string) error {
			if headSHA == "" {
				t.Error("VerifyCommit got empty headSHA")
			}
			return &BuildRequiredDriftError{
				Paths:   []string{"backend/internal/server/prompt.go", "backend/internal/server/reads.go"},
				Message: "gitops: committed tree tests failed: detail",
			}
		},
	})
	if err != nil {
		t.Fatalf("park must NOT return an error (it pushes + reports the shortfall), got: %v", err)
	}
	want := []string{"backend/internal/server/prompt.go", "backend/internal/server/reads.go"}
	if len(res.BuildRequiredShortfall) != len(want) {
		t.Fatalf("BuildRequiredShortfall = %v, want %v", res.BuildRequiredShortfall, want)
	}
	for i := range want {
		if res.BuildRequiredShortfall[i] != want[i] {
			t.Errorf("BuildRequiredShortfall[%d] = %q, want %q", i, res.BuildRequiredShortfall[i], want[i])
		}
	}
	if len(res.ScopeShortfall) != 0 || len(res.AssertionShortfall) != 0 {
		t.Errorf("the other two shortfall classes must stay empty, got scope=%v assertions=%v", res.ScopeShortfall, res.AssertionShortfall)
	}
	if res.HeadSHA == "" || res.TreeSHA == "" {
		t.Errorf("park must populate HeadSHA/TreeSHA for the held commit, got %+v", res)
	}
	out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/run-parent/slice-0").Output()
	if gerr != nil {
		t.Fatalf("park must push the held commit to the slice branch: %v", gerr)
	}
	if strings.TrimSpace(string(out)) != res.HeadSHA {
		t.Errorf("pushed branch sha = %q, want held HeadSHA %q", strings.TrimSpace(string(out)), res.HeadSHA)
	}
}

// TestCommitAndPush_BuildRequiredDriftFlagOffAborts pins the flag guard: the
// SAME typed error with ParkOnBuildRequiredDrift NOT set aborts the push
// category-B with origin untouched — the byte-identical pre-#2548 behavior for
// standalone runs and fix-up passes.
func TestCommitAndPush_BuildRequiredDriftFlagOffAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/park/br-noflag",
		CommitMessage: "Scoped commit",
		RemoteURL:     bare,
		ScopeFiles:    []string{"README.md"},
		// ParkOnBuildRequiredDrift deliberately false.
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return &BuildRequiredDriftError{Paths: []string{"a.go"}, Message: "shortfall"}
		},
	})
	if !errors.Is(err, ErrCommittedTestsFailed) {
		t.Fatalf("without ParkOnBuildRequiredDrift the typed error must abort category-B, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/br-noflag").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted push, but the branch exists: %s", out)
	}
}

// TestCommitAndPush_UntypedCommittedTestsWrapAborts is the DEFAULT-ARM-STAYS-LAST
// pin: a plain fmt.Errorf("%w: ...", ErrCommittedTestsFailed) wrap — which is
// what the runner's terminal resolver returns for a COMPOUND failure — is NOT
// the typed carrier, so even with ParkOnBuildRequiredDrift set it falls through
// to `default: return nil, err` and aborts before origin is touched.
func TestCommitAndPush_UntypedCommittedTestsWrapAborts(t *testing.T) {
	repo, bare := scopeParkRepo(t)
	p := &Pusher{}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:                  repo,
		Branch:                   "fishhawk/park/br-untyped",
		CommitMessage:            "Scoped commit",
		RemoteURL:                bare,
		ScopeFiles:               []string{"README.md"},
		ParkOnBuildRequiredDrift: true,
		VerifyCommit: func(_ context.Context, _ string, _ []string) error {
			return fmt.Errorf("%w: compound committed-tree gate failure", ErrCommittedTestsFailed)
		},
	})
	if !errors.Is(err, ErrCommittedTestsFailed) {
		t.Fatalf("an untyped sentinel wrap must abort even with the park flag on, got: %v", err)
	}
	if res != nil {
		t.Errorf("aborted push must return a nil result, got %+v", res)
	}
	if out, gerr := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/park/br-untyped").CombinedOutput(); gerr == nil {
		t.Errorf("origin must be untouched on the aborted push, but the branch exists: %s", out)
	}
}

// --- PushCommittedBranch (#3202) ---

// pushCommittedFixture builds a real repo with one commit on an unpushed
// branch plus a bare local remote, and returns (repo, bare, headSHA).
func pushCommittedFixture(t *testing.T) (string, string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "src")
	bare := filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	return repo, bare, mustGitOut(t, repo, "rev-parse", "HEAD")
}

// TestPushCommittedBranch_AdvancesRemoteTip is the publish half of the
// conflict-resolution pass: an already-committed tip must reach the remote and
// the call must CONFIRM it did. The assertion reads the BARE REPO back — the
// committed state — rather than trusting the returned struct.
func TestPushCommittedBranch_AdvancesRemoteTip(t *testing.T) {
	repo, bare, head := pushCommittedFixture(t)

	res, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir:   repo,
		Branch:    "fishhawk/run-x",
		RemoteURL: bare,
		HeadSHA:   head,
	})
	if err != nil {
		t.Fatalf("PushCommittedBranch: %v", err)
	}
	if res.RemoteHeadSHA != head {
		t.Errorf("RemoteHeadSHA = %q, want %q", res.RemoteHeadSHA, head)
	}
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "fishhawk/run-x").Output()
	if err != nil {
		t.Fatalf("read bare tip: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != head {
		t.Errorf("bare tip = %q, want %q", got, head)
	}
}

// bareBranchTip reads a branch out of a bare repo, reporting "" when the
// branch does not exist. Every PushCommittedBranch assertion below reads the
// REMOTE STATE through this rather than the returned struct or error: the
// publish is a committed side effect, and a control that fires only after the
// write returns a byte-identical error to one that prevented it.
func bareBranchTip(t *testing.T, bare, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir="+bare, "rev-parse", "--verify", "--quiet",
		"refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// TestPushCommittedBranch_PublishesAuthorizedSHAWhenLocalHeadMoves pins the
// PINNED-REFSPEC control. The gate authorizes ONE commit, but the push happens
// afterwards, and .git is outside the working tree the conflict-resolution
// agent's contract confines it to — an agent-spawned background process
// outlives the agent's turn and can move HEAD in that window. Publishing
// `HEAD:refs/heads/<branch>` would resolve that moved HEAD and write the
// unauthorized commit to the run branch, with the mismatch reported only
// afterwards; publishing `<HeadSHA>:refs/heads/<branch>` cannot.
//
// The assertion is therefore the REMOTE TIP read back after the call returns,
// and it is checked whether or not the call errored: an unpinned build DOES
// return an error (the confirmation catches the mismatch), so asserting on the
// error would stay green with the unauthorized commit already published.
func TestPushCommittedBranch_PublishesAuthorizedSHAWhenLocalHeadMoves(t *testing.T) {
	repo, bare, authorized := pushCommittedFixture(t)

	// The window between authorization and publication: local HEAD moves to a
	// commit no gate ever saw.
	if err := os.WriteFile(filepath.Join(repo, "smuggled.txt"), []byte("unauthorized\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "moved by a background process")
	moved := mustGitOut(t, repo, "rev-parse", "HEAD")
	if moved == authorized {
		t.Fatalf("fixture did not move HEAD: still %s", authorized)
	}

	_, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir:   repo,
		Branch:    "fishhawk/run-x",
		RemoteURL: bare,
		HeadSHA:   authorized,
	})

	switch tip := bareBranchTip(t, bare, "fishhawk/run-x"); tip {
	case moved:
		t.Fatalf("the UNAUTHORIZED commit %s reached the run branch: the push resolved local HEAD instead of the gate-authorized %s", moved, authorized)
	case authorized:
		// The only acceptable published state.
	default:
		t.Fatalf("run branch tip = %q, want the authorized %s", tip, authorized)
	}
	if err != nil {
		t.Fatalf("PushCommittedBranch: %v", err)
	}
}

// TestPushCommittedBranch_RefusesSymbolicHeadSHA pins the companion guard that
// makes the pinned refspec meaningful: a source git can RE-RESOLVE at push
// time reintroduces exactly the moved-HEAD hole, so only a full object id is
// accepted. The assertion is again remote state — no branch may exist — so a
// build that dropped the guard and let git resolve "HEAD" fails on the write
// it performed rather than on a message.
func TestPushCommittedBranch_RefusesSymbolicHeadSHA(t *testing.T) {
	for _, tc := range []struct {
		name string
		sha  string
	}{
		{"symbolic_head", "HEAD"},
		{"branch_name", "main"},
		{"revision_expression", "HEAD~1"},
		{"abbreviated", "abc1234"},
		{"uppercase_hex", strings.ToUpper(strings.Repeat("ab", 20))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bare, _ := pushCommittedFixture(t)

			_, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
				RepoDir:   repo,
				Branch:    "fishhawk/run-x",
				RemoteURL: bare,
				HeadSHA:   tc.sha,
			})

			if tip := bareBranchTip(t, bare, "fishhawk/run-x"); tip != "" {
				t.Fatalf("a push happened for HeadSHA %q: run branch is at %s, want no branch at all", tc.sha, tip)
			}
			if err == nil || !strings.Contains(err.Error(), "not a full object id") {
				t.Fatalf("err = %v, want the non-object-id refusal", err)
			}
		})
	}
}

// TestPushCommittedBranch_RefusesWhenRemoteTipDiffers is the counterfactual
// vehicle for the confirmation control, which pinning the refspec does NOT
// subsume: `git push` exiting 0 is not proof the ref carries the commit the
// caller is about to report as terminal success. The mismatch is produced the
// way the doc comment names it — a server-side hook that rewrites the ref
// after accepting the push — because a bogus local HeadSHA now fails at the
// pinned refspec instead, which would exercise a different control.
func TestPushCommittedBranch_RefusesWhenRemoteTipDiffers(t *testing.T) {
	repo, bare, head := pushCommittedFixture(t)

	// A second commit, published to the bare repo under an unrelated ref so
	// the object exists there for the hook to point at.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "second")
	other := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", bare, other+":refs/heads/decoy")

	if err := os.WriteFile(filepath.Join(bare, "hooks", "post-receive"),
		[]byte("#!/bin/sh\ngit update-ref refs/heads/fishhawk/run-x "+other+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir:   repo,
		Branch:    "fishhawk/run-x",
		RemoteURL: bare,
		HeadSHA:   head,
	})
	if err == nil {
		t.Fatal("PushCommittedBranch = nil error, want a remote-tip mismatch refusal")
	}
	if !strings.Contains(err.Error(), "did not land the expected commit") {
		t.Errorf("error = %v, want the remote-tip mismatch refusal", err)
	}
	// Guard the fixture itself: the mismatch must come from the rewrite, not
	// from a push that never landed.
	if tip := bareBranchTip(t, bare, "fishhawk/run-x"); tip != other {
		t.Fatalf("fixture did not rewrite the ref: run branch tip = %q, want %s", tip, other)
	}
}

// TestPushCommittedBranch_RequiredArgs pins each required-field guard by its
// own message, so a guard deleted individually is caught individually.
func TestPushCommittedBranch_RequiredArgs(t *testing.T) {
	full := PushCommittedBranchArgs{RepoDir: "r", Branch: "b", RemoteURL: "u", HeadSHA: "h"}
	cases := []struct {
		name  string
		mut   func(*PushCommittedBranchArgs)
		wants string
	}{
		{"repo_dir", func(a *PushCommittedBranchArgs) { a.RepoDir = "" }, "RepoDir required"},
		{"branch", func(a *PushCommittedBranchArgs) { a.Branch = "" }, "Branch required"},
		{"remote_url", func(a *PushCommittedBranchArgs) { a.RemoteURL = "" }, "RemoteURL required"},
		{"head_sha", func(a *PushCommittedBranchArgs) { a.HeadSHA = "" }, "HeadSHA required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := full
			tc.mut(&args)
			_, err := (&Pusher{}).PushCommittedBranch(context.Background(), args)
			if err == nil || !strings.Contains(err.Error(), tc.wants) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wants)
			}
		})
	}
}

// TestPushCommittedBranch_NeutralizesPrePushHook pins the credential half of
// the conflict-resolution threat model (#3202). A push can carry a freshly
// minted installation token in its environment, and it normally runs the repository's `pre-push` hook — which the
// agent can write, since .git/hooks is outside the working tree its contract
// confines it to. The hook here records that it ran; the assertion is its
// ABSENCE, read off the filesystem after the push returns, because a hook that
// fired changes nothing about the returned error.
func TestPushCommittedBranch_NeutralizesPrePushHook(t *testing.T) {
	repo, bare, head := pushCommittedFixture(t)
	sentinel := filepath.Join(t.TempDir(), "pre-push-ran")

	hooks := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"),
		[]byte("#!/bin/sh\ntouch "+sentinel+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var seen []string
	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		op := gitSubcommand(args)
		seen = append(seen, op)
		// The two destination probes and write were strict before #6704.
		// The final network ls-remote is the ordinary confirmation read.
		strict := op != "ls-remote" || slices.Contains(args, "--get-url")
		if slices.Contains(args, "credential.helper=") != strict || !slices.Contains(args, "core.hooksPath=/dev/null") {
			t.Errorf("wrong publication policy: %q", args)
		}
		return exec.CommandContext(ctx, name, args...)
	}}
	if _, err := p.PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir:   repo,
		Branch:    "fishhawk/run-x",
		RemoteURL: bare,
		HeadSHA:   head,
	}); err != nil {
		t.Fatalf("PushCommittedBranch: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Errorf("the repository's pre-push hook RAN during the authorized push (stat err = %v)", err)
	}
	if !slices.Equal(seen, []string{"ls-remote", "config", "push", "ls-remote"}) || bareBranchTip(t, bare, "fishhawk/run-x") != head {
		t.Fatalf("missing pinned publication or destination checks, calls %q", seen)
	}
}

// TestHardeningArgs pins every key in the deny-list, one assertion per
// execution vector, because the set is the control: a key silently dropped
// from it re-opens exactly the bypass it was added for, and the keys whose
// effect is hard to observe end to end need a direct check.
func TestHardeningArgs(t *testing.T) {
	args := HardeningArgs()
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"core.hooksPath=" + InertHooksPath, // hooks: pre-commit / prepare-commit-msg / pre-push
		"core.fsmonitor=false",             // a command run on index refresh, falsifying the observation
		"core.editor=true",                 // editor spawn
		"sequence.editor=true",             // editor spawn
		"core.pager=cat",                   // pager spawn
		"commit.gpgsign=false",             // gpg.program spawn
		"credential.helper=",               // credential-helper binary, with a push token in scope
		// Not a command-executing key: it changes how git PARSES the message
		// the conflict-resolution gate compares, so without it the runner-side
		// normalization is a guess about the repository's configuration.
		"core.commentChar=#",
		"log.showSignature=false", // signature program spawn
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("HardeningArgs missing %q: %v", want, args)
		}
	}
	for i := 0; i < len(args); i += 2 {
		if args[i] != "-c" {
			t.Fatalf("HardeningArgs[%d] = %q, want every entry to be a -c pair: %v", i, args[i], args)
		}
	}
	// An EMPTY hooksPath resolves hooks relative to the current directory,
	// which an agent CAN write — the neutralization must not degrade to it.
	if InertHooksPath == "" {
		t.Error("InertHooksPath is empty, which makes git resolve hooks relative to the working directory")
	}
}

// --- push-destination guard (#3338) ---

// pushDecoyFixture is pushCommittedFixture plus a SECOND, real, REACHABLE bare
// repository in the same temp dir, standing in for the destination an
// agent-poisoned `url.<base>.insteadOf` would redirect to.
//
// Reachability is what makes the counterfactual honest: with the guard deleted
// the push must SUCCEED into the decoy, so the red is the branch APPEARING
// there. Pointing the decoy at an unreachable address would fail the push for a
// reason that is not the control's, and the test would stay green with the
// control gone.
func pushDecoyFixture(t *testing.T) (repo, origin, decoy, head string) {
	t.Helper()
	repo, origin, head = pushCommittedFixture(t)
	decoy = filepath.Join(filepath.Dir(origin), "decoy.git")
	mustGit(t, repo, "init", "--bare", decoy)
	return repo, origin, decoy, head
}

// TestPushCommittedBranch_RefusesRewrittenDestination pins both halves of the
// destination guard against a REAL redirect, one case per rewrite mechanism.
//
// `insteadOf` is caught by check (a): git's own `ls-remote --get-url` resolution
// returns the decoy, which is not the authorized remote. `pushInsteadOf` is
// caught ONLY by check (b): `--get-url` applies FETCH rewriting, so it reports
// the supplied URL unchanged and (a) structurally cannot see the redirect.
//
// Every assertion reads COMMITTED REMOTE STATE. A control that fires after the
// write returns a byte-identical error to one that prevented it, so the branch
// must be absent from BOTH bare repos — the decoy (the exfiltration) and the
// origin (which the guard also declines to write).
func TestPushCommittedBranch_RefusesRewrittenDestination(t *testing.T) {
	cases := []struct{ name, key string }{
		{"instead_of", "insteadOf"},
		{"push_instead_of", "pushInsteadOf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, origin, decoy, head := pushDecoyFixture(t)
			mustGit(t, repo, "config", "url."+decoy+"."+tc.key, origin)

			_, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
				RepoDir: repo, Branch: "fishhawk/run-x", RemoteURL: origin, HeadSHA: head,
			})
			// Error, not Fatal: the COMMITTED-STATE assertions below are what
			// discriminate. A control that fires after the write returns a
			// byte-identical error to one that prevented it, so the test must
			// reach the bare-repo reads even when the error is missing.
			if err == nil {
				t.Error("PushCommittedBranch published to a rewritten destination")
			}
			if tip := bareBranchTip(t, decoy, "fishhawk/run-x"); tip != "" {
				t.Errorf("the branch landed in the DECOY remote (%s) — the redirect was not refused", tip)
			}
			if tip := bareBranchTip(t, origin, "fishhawk/run-x"); tip != "" {
				t.Errorf("the branch was published despite the refusal: origin tip = %s", tip)
			}
		})
	}
}

// TestPushCommittedBranch_AllowsBenignRewrite is the test that keeps check (b)
// NARROW. This repository carries a benign `url.https://github.com/.insteadOf =
// git@github.com:` in LOCAL scope — a fetch-rewrite in the harmless direction
// that leaves the URL the runner supplies UNCHANGED. A check (b) widened to the
// whole `url.` namespace would refuse it, making the conflict-resolution pass
// permanently unusable in its own development environment; this case goes RED if
// that widening is ever reintroduced.
//
// The fixture mirrors that real shape: the key rewrites a DIFFERENT prefix TO
// the one the caller passes, so `ls-remote --get-url` returns the supplied URL
// byte-for-byte and check (a) is satisfied on the merits, not by luck.
func TestPushCommittedBranch_AllowsBenignRewrite(t *testing.T) {
	repo, origin, decoy, head := pushDecoyFixture(t)
	mustGit(t, repo, "config", "url."+origin+".insteadOf", decoy)

	res, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir: repo, Branch: "fishhawk/run-x", RemoteURL: origin, HeadSHA: head,
	})
	if err != nil {
		t.Fatalf("a benign insteadOf rewrite was refused: %v", err)
	}
	if res.RemoteHeadSHA != head {
		t.Errorf("RemoteHeadSHA = %q, want %q", res.RemoteHeadSHA, head)
	}
	if tip := bareBranchTip(t, origin, "fishhawk/run-x"); tip != head {
		t.Errorf("origin tip = %q, want %q — the authorized push did not land", tip, head)
	}
}

// failingProbeCmd builds a p.Cmd seam that delegates to exec.CommandContext for
// EVERY git invocation except the one whose argv contains every string in
// `match`, which it replaces with a command that exits non-zero.
//
// The seam is what makes the fail-closed assertion unambiguous. A non-git
// RepoDir does NOT reliably exercise the guard — `ls-remote --get-url` resolves
// a literal URL outside a repository and `config --get-regexp` still reads
// global config there — so a LATER push failure could satisfy an error-only
// assertion while proving nothing. Here the push itself would still SUCCEED if
// the guard let it through, so "the branch is absent from origin" can only be
// satisfied by a guard that refused before the write.
func failingProbeCmd(match ...string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, name string, args ...string) *exec.Cmd {
		joined := strings.Join(args, " ")
		hit := true
		for _, m := range match {
			if !strings.Contains(joined, m) {
				hit = false
				break
			}
		}
		if hit {
			return exec.CommandContext(ctx, "sh", "-c", "exit 3")
		}
		return exec.CommandContext(ctx, name, args...)
	}
}

// TestPushCommittedBranch_ProbeFailureFailsClosed pins each probe's OWN
// unverifiable-destination branch. An unverifiable destination is not an
// approved one, so both fail closed.
//
// Exit 3 (not 1) on the `--get-regexp` case is deliberate: exit 1 with no output
// is git's documented "pattern matched nothing", which is the PASS case, so the
// unexpected-exit branch needs a different code to be reached at all.
func TestPushCommittedBranch_ProbeFailureFailsClosed(t *testing.T) {
	cases := []struct {
		name  string
		match []string
	}{
		{"identity_probe", []string{"ls-remote", "--get-url"}},
		{"push_rewrite_probe", []string{"--get-regexp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, origin, _, head := pushDecoyFixture(t)

			p := &Pusher{Cmd: failingProbeCmd(tc.match...)}
			if _, err := p.PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
				RepoDir: repo, Branch: "fishhawk/run-x", RemoteURL: origin, HeadSHA: head,
			}); err == nil {
				// Error, not Fatal — the origin-tip read below is the
				// discriminating assertion. See above.
				t.Error("PushCommittedBranch published with an unverifiable destination")
			}
			if tip := bareBranchTip(t, origin, "fishhawk/run-x"); tip != "" {
				t.Errorf("the branch was published despite the failed probe: origin tip = %s", tip)
			}
		})
	}
}

// TestPushCommittedBranch_EmptyRegexpProbeFailsClosed pins check (b)'s
// unexpected-SHAPE branch, the sibling of the unexpected-EXIT one above:
// `git config --get-regexp` exiting 0 with NO output is not a shape git
// produces, so it is unverifiable, not a pass.
//
// git will not produce it, which is exactly why the assertion goes through the
// p.Cmd seam — the branch is a fail-closed default for a git that behaves
// differently than documented, and prose alone would leave it untested. The
// push itself would still succeed if the guard let it through.
func TestPushCommittedBranch_EmptyRegexpProbeFailsClosed(t *testing.T) {
	repo, origin, _, head := pushDecoyFixture(t)

	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if strings.Contains(strings.Join(args, " "), "--get-regexp") {
			return exec.CommandContext(ctx, "sh", "-c", "exit 0")
		}
		return exec.CommandContext(ctx, name, args...)
	}}
	if _, err := p.PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
		RepoDir: repo, Branch: "fishhawk/run-x", RemoteURL: origin, HeadSHA: head,
	}); err == nil {
		t.Error("PushCommittedBranch published on an undocumented probe shape")
	}
	if tip := bareBranchTip(t, origin, "fishhawk/run-x"); tip != "" {
		t.Errorf("the branch was published despite the unverifiable probe: origin tip = %s", tip)
	}
}

// TestPushCommittedBranch_RefusalRedactsHostileConfigKey drives the redaction
// THROUGH THE GUARD rather than through its helper, which is the point: the
// helper tests hand redactConfigKeyName a key that is already correctly framed,
// so they cannot see a PARSING step that mis-frames it first. Both fixtures
// below are keys git accepts and a line-oriented parse mangles.
//
//   - whitespace_subsection: a git config subsection may contain whitespace, so
//     `url.https://user:<token>@host path/.pushinsteadof` truncated at the first
//     whitespace-separated field leaves a TWO-component key whose second half is
//     the credential — which redactConfigKeyName then emits verbatim, because a
//     two-component key has no subsection to replace.
//   - newline_in_value: a config VALUE may contain a newline, and without `-z`
//     git prints the value on the same logical record, so a line-split reads the
//     value's continuation lines as key names.
//
// Every case asserts the refusal FIRED (the config is hostile), that the branch
// reached NEITHER bare repo, and that no planted secret appears anywhere in the
// error text.
func TestPushCommittedBranch_RefusalRedactsHostileConfigKey(t *testing.T) {
	const token = "s3cr3t-token"
	const valueSecret = "v4lue-s3cr3t"
	cases := []struct{ name, key, value string }{
		{
			"whitespace_subsection",
			"url.https://user:" + token + "@host path/.pushInsteadOf",
			"https://example.com/",
		},
		{
			"newline_in_value",
			"url.https://example.com/.pushInsteadOf",
			"https://example.com/\nsecret." + valueSecret,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, origin, decoy, head := pushDecoyFixture(t)
			mustGit(t, repo, "config", tc.key, tc.value)

			_, err := (&Pusher{}).PushCommittedBranch(context.Background(), PushCommittedBranchArgs{
				RepoDir: repo, Branch: "fishhawk/run-x", RemoteURL: origin, HeadSHA: head,
			})
			if err == nil {
				t.Fatal("PushCommittedBranch published with a push-rewrite key configured")
			}
			for _, secret := range []string{token, valueSecret, "user:", "host path"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the refusal leaked %q: %v", secret, err)
				}
			}
			if want := "url." + pushDestinationRedaction + ".pushinsteadof"; !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal must still name the redacted key shape %q: %v", want, err)
			}
			if tip := bareBranchTip(t, decoy, "fishhawk/run-x"); tip != "" {
				t.Errorf("the branch landed in the DECOY remote (%s)", tip)
			}
			if tip := bareBranchTip(t, origin, "fishhawk/run-x"); tip != "" {
				t.Errorf("the branch was published despite the refusal: origin tip = %s", tip)
			}
		})
	}
}

// TestRedactURLUserinfo pins the three shapes plus the fail-safe. The URL this
// runs on is one an ATTACKER shaped — a poisoned insteadOf can rewrite the
// runner's remote into a `user:token@host` form that then flows into the
// operator-visible refusal — so every case asserts the credential is ABSENT.
func TestRedactURLUserinfo(t *testing.T) {
	const token = "s3cr3t-token"
	cases := []struct{ name, in, want string }{
		{"https with userinfo", "https://user:" + token + "@host/p", "https://host/p"},
		{"https without userinfo", "https://host/p", "https://host/p"},
		{"scp-like", "git@host:org/repo.git", "<redacted>@host:org/repo.git"},
		{"scp-like with password", "user:" + token + "@host:org/repo.git", "<redacted>@host:org/repo.git"},
		{"neither shape", "user:" + token + "@ nonsense", "<redacted>"},
		{"scp-like, @ in password", "user:p@" + token + "@host:org/repo.git", "<redacted>@host:org/repo.git"},
		{"scp-like, @ and : in password", "user:p@x:" + token + "@host:org/repo.git", "<redacted>@host:org/repo.git"},
		{"https, @ in password", "https://user:p@" + token + "@host/p", "https://host/p"},
		{"https, / in password", "https://user:12/" + token + "@host/p", "<redacted>"},
		{"https, / and ? in password", "https://user:12/" + token + "?x@host/p", "<redacted>"},
		{"https, / and # in password", "https://user:12/" + token + "#x@host/p", "<redacted>"},
		{"https, / and escaped @ in the query", "https://user:12/" + token + "?x%40host/p", "<redacted>"},
		{"https, escaped @ in the path", "https://user:12/a%40" + token + "/p", "<redacted>"},
		{"https, unparseable", "https://user:x y@" + token + "@host:1/p", "<redacted>"},
		{"https, token in query", "https://host/p?private_token=" + token, "https://host/p"},
		{"https, token in fragment", "https://host/p#" + token, "https://host/p"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactURLUserinfo(tc.in)
			if got != tc.want {
				t.Errorf("redactURLUserinfo(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if strings.Contains(got, token) {
				t.Errorf("redactURLUserinfo(%q) leaked the credential: %q", tc.in, got)
			}
		})
	}
}

// TestConfigRecordKey pins the FRAMING the push-rewrite probe parses. git's
// `--get-regexp -z` emits `key\nvalue\0`: the record is NUL-terminated and the
// key/value separator inside it is a NEWLINE. A parser that took the first
// whitespace-separated field instead would truncate a whitespace-bearing
// subsection, and one that split on `\n` per line would read a newline-bearing
// VALUE's continuation as a key — both are how attacker-shaped text reaches a
// refusal that is otherwise redacted.
func TestConfigRecordKey(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"key and value", "url.https://x/.pushinsteadof\nhttps://y/",
			"url.https://x/.pushinsteadof"},
		{"subsection with whitespace", "url.https://host path/.pushinsteadof\nhttps://y/",
			"url.https://host path/.pushinsteadof"},
		{"value carries a newline", "url.https://x/.pushinsteadof\nhttps://y/\nsecret.token",
			"url.https://x/.pushinsteadof"},
		{"valueless record", "url.https://x/.pushinsteadof", "url.https://x/.pushinsteadof"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := configRecordKey(tc.in); got != tc.want {
				t.Errorf("configRecordKey(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRedactConfigKeyName pins the positive redaction the push-rewrite refusal
// reports through: the subsection of a `url.<base>.pushInsteadOf` key is an
// arbitrary URL and may carry a credential, so the middle is REPLACED rather
// than filtered.
func TestRedactConfigKeyName(t *testing.T) {
	const token = "s3cr3t-token"
	cases := []struct{ in, want string }{
		{"url.https://user:" + token + "@example.com/.pushinsteadof", "url.<redacted>.pushinsteadof"},
		{"user.name", "user.name"},
		{"bare", "<redacted>"},
		// A part that is not git-shaped (alphanumerics and `-`) can only arrive
		// from a caller that mis-framed the key — the whitespace-truncation
		// shape below is exactly that. Emitting it verbatim is the disclosure
		// the enforcement exists to prevent, so it collapses too.
		{"url.https://user:" + token + "@host", "url.<redacted>"},
		{"url.<sub>.https://user:" + token + "@host", "url.<redacted>.<redacted>"},
		{"user.", "user.<redacted>"},
	}
	for _, tc := range cases {
		got := redactConfigKeyName(tc.in)
		if got != tc.want {
			t.Errorf("redactConfigKeyName(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, token) {
			t.Errorf("redactConfigKeyName(%q) leaked the credential: %q", tc.in, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Post-verify push-token refresh + auth-rejected retry (E68.67 / #3443).
//
// The fault: the runner mints the push token BEFORE CommitAndPush's
// VerifyCommit hook, which on the pushed-tree re-verify path runs 25-30 min —
// long enough for a token the backend served with ~5 min of life to expire —
// so the very first post-verify authenticated op (the lease ls-remote) failed
// `remote: Invalid username or token`. These tests drive the REAL
// CommitAndPush through real git over dumb HTTP against a RECORDING httptest
// server that can 401 a chosen token once `expired` is set — the VerifyCommit
// hook flips it, modelling the token dying DURING the re-verify — and assert
// which token every /info/refs carried and what status it drew, PER call site.
// ---------------------------------------------------------------------------

// refreshWireReq records one request's path, its ?service= probe (git sends
// git-upload-pack for fetch/ls-remote and git-receive-pack for the push's
// probe, so the PUSH's auth is observable separately from the ls-remote's),
// its Authorization values and the status the fixture served.
type refreshWireReq struct {
	path    string
	service string
	auth    []string
	status  int
}

// refreshWireFixture is the recording dumb-HTTP remote + local repo the #3443
// tests share. Once expire() is called, a request carrying rejectAuth draws a
// 401 — on every path when rejectService is empty, or ONLY on the /info/refs
// probe for that service (so the push's git-receive-pack probe can be
// rejected while the ls-remote's git-upload-pack probe succeeds).
type refreshWireFixture struct {
	mu            sync.Mutex
	reqs          []refreshWireReq
	expired       bool
	rejectAuth    string
	rejectService string

	local string
	url   string
}

// wireAuthFor is the Basic value authConfigEnv puts on the wire for token.
func wireAuthFor(token string) string {
	return "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
}

// gitNoPromptEnv pins the test's git so a 401 can never block on a tty
// prompt, run an askpass program, or consult the operator's credential
// helper (osxkeychain lives in the SYSTEM config on macOS): the failure is
// the deterministic `could not read Username … terminal prompts disabled`.
//
// GIT_CONFIG_GLOBAL points at gitMaintenancePinPath (the runTestMain pin
// file, #3507) rather than "/dev/null": newRefreshWireFixture pushes into a
// TempDir bare origin (commit_test.go), so a plain "/dev/null" override
// here would defeat the TestMain maintenance.auto=false pin for the
// duration of any test calling this. The pin file carries no
// credential.helper/askpass/gpgsign keys, so the no-prompt intent below is
// unchanged. Falls back to "/dev/null" if gitMaintenancePinPath was never
// set (e.g. runTestMain's temp-dir write failed).
func gitNoPromptEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	globalConfig := gitMaintenancePinPath
	if globalConfig == "" {
		globalConfig = "/dev/null"
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")
}

func newRefreshWireFixture(t *testing.T, rejectToken, rejectService string) *refreshWireFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	gitNoPromptEnv(t)
	dir := t.TempDir()

	seed := filepath.Join(dir, "seed")
	bare := filepath.Join(dir, "remote.git")
	if err := os.Mkdir(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "init", "--initial-branch=main")
	mustGit(t, seed, "config", "user.name", "seed")
	mustGit(t, seed, "config", "user.email", "seed@example.com")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "-A")
	mustGit(t, seed, "commit", "-m", "seed")
	mustGit(t, seed, "init", "--bare", bare)
	mustGit(t, seed, "push", bare, "main")
	mustGit(t, bare, "update-server-info")

	f := &refreshWireFixture{rejectAuth: wireAuthFor(rejectToken), rejectService: rejectService}
	fileSrv := http.FileServer(http.Dir(bare))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		reject := f.expired && r.Header.Get("Authorization") == f.rejectAuth &&
			(f.rejectService == "" || (strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") == f.rejectService))
		rec := refreshWireReq{path: r.URL.Path, service: r.URL.Query().Get("service"), auth: r.Header.Values("Authorization"), status: http.StatusOK}
		if reject {
			rec.status = http.StatusUnauthorized
		}
		f.reqs = append(f.reqs, rec)
		f.mu.Unlock()
		if reject {
			// GitHub's 401 body for a dead installation token, verbatim.
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, "Invalid username or token. Password authentication is not supported for Git operations.")
			return
		}
		fileSrv.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL

	local := filepath.Join(dir, "local")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, local, "init", "--initial-branch=main")
	mustGit(t, local, "config", "user.name", "init")
	mustGit(t, local, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("# local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, local, "add", "-A")
	mustGit(t, local, "commit", "-m", "local initial")
	// The agent edit CommitAndPush commits.
	if err := os.WriteFile(filepath.Join(local, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.local = local
	return f
}

// expire flips the fixture into rejecting rejectAuth — called from the
// VerifyCommit hook to model the token dying during the re-verify.
func (f *refreshWireFixture) expire() {
	f.mu.Lock()
	f.expired = true
	f.mu.Unlock()
}

// infoRefs returns the recorded /info/refs probes in order, optionally
// filtered to one ?service= value.
func (f *refreshWireFixture) infoRefs(service string) []refreshWireReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []refreshWireReq
	for _, r := range f.reqs {
		if !strings.HasSuffix(r.path, "/info/refs") {
			continue
		}
		if service != "" && r.service != service {
			continue
		}
		out = append(out, r)
	}
	return out
}

// authOf renders one probe's Authorization as the token name it carried
// (given the two candidate tokens), so table assertions read as [old→401,
// new→200] rather than base64.
func authOf(r refreshWireReq, tokens map[string]string) string {
	if len(r.auth) == 0 {
		return "<unauthenticated>"
	}
	if len(r.auth) != 1 {
		return fmt.Sprintf("<%d headers>", len(r.auth))
	}
	if name, ok := tokens[r.auth[0]]; ok {
		return name
	}
	return "<unknown>"
}

// probeSeq renders probes as "token→status" strings for exact comparison.
func probeSeq(rs []refreshWireReq, tokens map[string]string) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, fmt.Sprintf("%s→%d", authOf(r, tokens), r.status))
	}
	return out
}

// seqHook returns a RefreshPushToken hook serving seq in order (the last
// entry repeats; a "" entry with wantErr returns an error instead) and a
// counter of how many times it was called.
func seqHook(seq []string, errAt int) (func(context.Context) (string, error), *int) {
	calls := 0
	return func(context.Context) (string, error) {
		calls++
		if errAt > 0 && calls == errAt {
			return "", errors.New("backend blip: installation-token endpoint unavailable")
		}
		i := calls - 1
		if i >= len(seq) {
			i = len(seq) - 1
		}
		return seq[i], nil
	}, &calls
}

const (
	refreshOldToken = "ghs_old_minted_before_verify"
	refreshNewToken = "ghs_new_minted_after_verify"
)

func refreshTokenNames() map[string]string {
	return map[string]string{wireAuthFor(refreshOldToken): "old", wireAuthFor(refreshNewToken): "new"}
}

// TestCommitAndPush_RefreshPushToken_AfterVerify_LeaseAndPushUseFreshToken is
// the #3443 done-means at the gitops seam. PushToken=old; the VerifyCommit
// hook expires old on the server (the token dies DURING the re-verify) and
// asserts the refresh has NOT yet run (verify → refresh ordering); the hook
// returns new. Every /info/refs after the hook — the lease ls-remote AND the
// push's git-receive-pack probe — must carry EXACTLY the new token, the
// server must have served NO 401, and the only failure is the dumb-HTTP push
// by construction, which is NOT an auth rejection.
//
// Counterfactual: delete the post-verify refresh in CommitAndPush → the
// ls-remote carries old, draws a 401 (and the retry then refreshes), so both
// the no-401 and the every-post-verify-probe-is-new assertions go RED.
func TestCommitAndPush_RefreshPushToken_AfterVerify_LeaseAndPushUseFreshToken(t *testing.T) {
	f := newRefreshWireFixture(t, refreshOldToken, "")
	hook, calls := seqHook([]string{refreshNewToken}, 0)
	var preHookProbes int
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir: f.local, Branch: "fishhawk/run-3443/stage-a", CommitMessage: "agent change",
		RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
		PushToken:        refreshOldToken,
		RefreshPushToken: hook,
		VerifyCommit: func(context.Context, string, []string) error {
			if *calls != 0 {
				t.Errorf("RefreshPushToken was called %d time(s) BEFORE the VerifyCommit hook; the refresh must come AFTER verify", *calls)
			}
			preHookProbes = len(f.infoRefs(""))
			f.expire()
			return nil
		},
	})
	if err == nil {
		t.Fatal("expected CommitAndPush to fail at the dumb-HTTP push (fetch-only)")
	}
	if isRemoteAuthRejected(err) {
		t.Fatalf("the push-by-construction failure must NOT classify as an auth rejection: %v", err)
	}
	if *calls != 1 {
		t.Errorf("RefreshPushToken calls = %d, want exactly 1 (the post-verify refresh; no retry needed)", *calls)
	}

	names := refreshTokenNames()
	probes := f.infoRefs("")
	if preHookProbes < 1 || probes[0].auth[0] != wireAuthFor(refreshOldToken) {
		t.Errorf("the pre-verify FreshFetchBase fetch must carry the INITIAL token; probes = %v", probeSeq(probes, names))
	}
	post := probes[preHookProbes:]
	if len(post) < 2 {
		t.Fatalf("want >= 2 post-verify /info/refs probes (lease ls-remote + push service probe), got %v", probeSeq(post, names))
	}
	for i, r := range post {
		if got := authOf(r, names); got != "new" {
			t.Errorf("post-verify probe %d (%s service=%s) carried %s, want new", i, r.path, r.service, got)
		}
		if r.status != http.StatusOK {
			t.Errorf("post-verify probe %d drew %d, want 200 (a 401 means the stale token reached the wire)", i, r.status)
		}
	}
	if got := probeSeq(f.infoRefs("git-receive-pack"), names); !slices.Equal(got, []string{"new→200"}) {
		t.Errorf("push service probes = %v, want [new→200]", got)
	}
}

// TestCommitAndPush_NilRefreshPushToken_SingleTokenUnchanged pins the nil-hook
// contract: with no RefreshPushToken every op carries the ORIGINAL token
// (there is nothing to refresh to), and an auth rejection is returned AS-IS —
// exactly one attempt, no `after push-token refresh` retry annotation.
func TestCommitAndPush_NilRefreshPushToken_SingleTokenUnchanged(t *testing.T) {
	names := refreshTokenNames()
	t.Run("token stays valid: every probe carries the original token", func(t *testing.T) {
		f := newRefreshWireFixture(t, refreshOldToken, "")
		_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir: f.local, Branch: "fishhawk/run-3443/stage-b", CommitMessage: "agent change",
			RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
			PushToken: refreshOldToken,
		})
		if err == nil || isRemoteAuthRejected(err) {
			t.Fatalf("want the dumb-HTTP push failure, got %v", err)
		}
		probes := f.infoRefs("")
		if len(probes) < 3 {
			t.Fatalf("want >= 3 /info/refs probes (fetch, ls-remote, push probe), got %v", probeSeq(probes, names))
		}
		for i, r := range probes {
			if got := authOf(r, names); got != "old" || r.status != http.StatusOK {
				t.Errorf("probe %d = %s→%d, want old→200", i, got, r.status)
			}
		}
	})
	t.Run("token expires during verify: the rejection returns as-is with one attempt", func(t *testing.T) {
		f := newRefreshWireFixture(t, refreshOldToken, "")
		_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir: f.local, Branch: "fishhawk/run-3443/stage-c", CommitMessage: "agent change",
			RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
			PushToken:    refreshOldToken,
			VerifyCommit: func(context.Context, string, []string) error { f.expire(); return nil },
		})
		if !isRemoteAuthRejected(err) {
			t.Fatalf("want the auth rejection returned verbatim, got %v", err)
		}
		if strings.Contains(err.Error(), "after push-token refresh") || strings.Contains(err.Error(), "push-token refresh after auth rejection") {
			t.Errorf("a nil hook must never retry or mention a refresh: %v", err)
		}
		if got := probeSeq(f.infoRefs("")[1:], names); !slices.Equal(got, []string{"old→401"}) {
			t.Errorf("post-fetch probes = %v, want exactly [old→401] (one attempt, no retry without a hook)", got)
		}
	})
}

// TestCommitAndPush_AuthRejectedLeaseLsRemote_RefreshesAndRetriesOnce drives
// the exactly-once auth-rejected retry on the LEASE LS-REMOTE. In every row
// the post-verify refresh returns the SAME dead token (the backend cache
// serving a token it still considers live), so the ls-remote is rejected and
// the retry is what decides the outcome.
//
// Counterfactual: delete the retry in authedRemoteOp → row 1 RED (the
// ls-remote is attempted once, fails auth, refresh count 1).
func TestCommitAndPush_AuthRejectedLeaseLsRemote_RefreshesAndRetriesOnce(t *testing.T) {
	names := refreshTokenNames()
	for _, tc := range []struct {
		name         string
		seq          []string
		errAt        int
		wantProbes   []string // /info/refs after the FreshFetchBase fetch, upload-pack only
		wantCalls    int
		wantAuthErr  bool
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:       "retry with a fresh token succeeds",
			seq:        []string{refreshOldToken, refreshNewToken},
			wantProbes: []string{"old→401", "new→200"},
			wantCalls:  2,
			// The run then proceeds to the dumb-HTTP push failure — not auth.
			wantAuthErr: false,
			wantAbsent:  []string{"after push-token refresh"},
		},
		{
			name:         "second consecutive rejection is bounded to two attempts",
			seq:          []string{refreshOldToken, refreshOldToken},
			wantProbes:   []string{"old→401", "old→401"},
			wantCalls:    2,
			wantAuthErr:  true,
			wantContains: []string{"after push-token refresh", "could not read Username"},
		},
		{
			name:         "refresh fails on the retry: error names both faults",
			seq:          []string{refreshOldToken},
			errAt:        2,
			wantProbes:   []string{"old→401"},
			wantCalls:    2,
			wantAuthErr:  true,
			wantContains: []string{"could not read Username", "push-token refresh after auth rejection also failed", "backend blip"},
			wantAbsent:   []string{"after push-token refresh:"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshWireFixture(t, refreshOldToken, "")
			hook, calls := seqHook(tc.seq, tc.errAt)
			var commands []*exec.Cmd
			p := &Pusher{Cmd: recordRemoteCommands(&commands)}
			_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
				RepoDir: f.local, Branch: "fishhawk/run-3443/stage-d", CommitMessage: "agent change",
				RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
				PushToken:        refreshOldToken,
				RefreshPushToken: hook,
				VerifyCommit:     func(context.Context, string, []string) error { f.expire(); return nil },
			})
			assertRemotePolicies(t, commands, true)
			if err == nil {
				t.Fatal("expected an error (the dumb-HTTP push fails by construction even on the success row)")
			}
			if got := isRemoteAuthRejected(err); got != tc.wantAuthErr {
				t.Errorf("isRemoteAuthRejected = %v, want %v: %v", got, tc.wantAuthErr, err)
			}
			for _, s := range tc.wantContains {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error missing %q: %v", s, err)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error must not contain %q: %v", s, err)
				}
			}
			if *calls != tc.wantCalls {
				t.Errorf("RefreshPushToken calls = %d, want %d (post-verify + exactly one retry)", *calls, tc.wantCalls)
			}
			// The ls-remote probes are the upload-pack /info/refs after the fetch's.
			upload := f.infoRefs("git-upload-pack")
			if len(upload) < 1 || authOf(upload[0], names) != "old" || upload[0].status != http.StatusOK {
				t.Fatalf("the FreshFetchBase fetch must carry old→200 first; got %v", probeSeq(upload, names))
			}
			if got := probeSeq(upload[1:], names); !slices.Equal(got, tc.wantProbes) {
				t.Errorf("ls-remote probes = %v, want %v (never a third attempt)", got, tc.wantProbes)
			}
		})
	}
}

// TestCommitAndPush_AuthRejectedPush_RefreshesAndRetriesOnce is the
// approval-condition-1 sibling: the auth-rejected retry on the PUSH op. The
// fixture 401s ONLY the push's git-receive-pack /info/refs probe for the old
// token, so the ls-remote (upload-pack) succeeds on old and the push is the
// first op rejected. Asserts the recorded push probes exactly, the refresh
// count (post-verify + exactly one more), and that a second consecutive 401
// yields the `after push-token refresh` error with exactly two attempts.
func TestCommitAndPush_AuthRejectedPush_RefreshesAndRetriesOnce(t *testing.T) {
	names := refreshTokenNames()
	for _, tc := range []struct {
		name         string
		seq          []string
		errAt        int
		wantProbes   []string
		wantCalls    int
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:       "push retry with a fresh token reaches the remote",
			seq:        []string{refreshOldToken, refreshNewToken},
			wantProbes: []string{"old→401", "new→200"},
			wantCalls:  2,
			// The retried push then fails by construction (dumb HTTP) — its
			// error must not be misread as an auth rejection.
			wantContains: []string{"after push-token refresh"},
			wantAbsent:   []string{"could not read Username"},
		},
		{
			name:         "second consecutive push rejection is bounded to two attempts",
			seq:          []string{refreshOldToken, refreshOldToken},
			wantProbes:   []string{"old→401", "old→401"},
			wantCalls:    2,
			wantContains: []string{"after push-token refresh", "could not read Username"},
		},
		{
			name:         "refresh fails on the push retry: error names both faults",
			seq:          []string{refreshOldToken},
			errAt:        2,
			wantProbes:   []string{"old→401"},
			wantCalls:    2,
			wantContains: []string{"could not read Username", "push-token refresh after auth rejection also failed", "backend blip"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshWireFixture(t, refreshOldToken, "git-receive-pack")
			hook, calls := seqHook(tc.seq, tc.errAt)
			var commands []*exec.Cmd
			p := &Pusher{Cmd: recordRemoteCommands(&commands)}
			_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
				RepoDir: f.local, Branch: "fishhawk/run-3443/stage-e", CommitMessage: "agent change",
				RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
				PushToken:        refreshOldToken,
				RefreshPushToken: hook,
				VerifyCommit:     func(context.Context, string, []string) error { f.expire(); return nil },
			})
			assertRemotePolicies(t, commands, true)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.HasPrefix(err.Error(), "gitops: push ") {
				t.Errorf("the rejection must surface on the PUSH op, got %v", err)
			}
			for _, s := range tc.wantContains {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error missing %q: %v", s, err)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error must not contain %q: %v", s, err)
				}
			}
			if *calls != tc.wantCalls {
				t.Errorf("RefreshPushToken calls = %d, want %d (post-verify + exactly one more)", *calls, tc.wantCalls)
			}
			// The ls-remote (upload-pack) succeeded on old, so the push probe is
			// the first rejected op.
			if got := probeSeq(f.infoRefs("git-upload-pack"), names); !slices.Equal(got, []string{"old→200", "old→200"}) {
				t.Errorf("upload-pack probes (fetch, ls-remote) = %v, want [old→200 old→200]", got)
			}
			if got := probeSeq(f.infoRefs("git-receive-pack"), names); !slices.Equal(got, tc.wantProbes) {
				t.Errorf("push probes = %v, want %v (never a third attempt)", got, tc.wantProbes)
			}
		})
	}
}

// TestCommitAndPush_RefreshPushTokenEmpty_IsRefreshFailure pins approval
// condition 2 at the gitops layer: a non-erroring RefreshPushToken that
// returns "" is a REFRESH FAILURE — the held authEnv is kept (an empty token
// would build authConfigEnv's nil and send the op UNauthenticated) and the
// failure is recorded so a later auth rejection names it.
//
// Counterfactual: delete the empty-token guard in pushAuth.refresh → the
// ls-remote arrives with NO Authorization header → RED on the
// never-unauthenticated assertion in both rows.
func TestCommitAndPush_RefreshPushTokenEmpty_IsRefreshFailure(t *testing.T) {
	names := refreshTokenNames()
	t.Run("held token still valid: the op runs on the HELD token, never unauthenticated", func(t *testing.T) {
		f := newRefreshWireFixture(t, refreshOldToken, "")
		hook, calls := seqHook([]string{""}, 0)
		_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir: f.local, Branch: "fishhawk/run-3443/stage-f", CommitMessage: "agent change",
			RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
			PushToken:        refreshOldToken,
			RefreshPushToken: hook,
		})
		if err == nil || isRemoteAuthRejected(err) {
			t.Fatalf("want the dumb-HTTP push failure on the held token, got %v", err)
		}
		if *calls != 1 {
			t.Errorf("RefreshPushToken calls = %d, want 1 (no auth rejection, so no retry)", *calls)
		}
		for i, r := range f.infoRefs("") {
			if got := authOf(r, names); got != "old" || r.status != http.StatusOK {
				t.Errorf("probe %d = %s→%d, want old→200 (an empty refresh must keep the held credential)", i, got, r.status)
			}
		}
	})
	t.Run("held token expired: the rejection names the empty-token refresh failure", func(t *testing.T) {
		f := newRefreshWireFixture(t, refreshOldToken, "")
		hook, calls := seqHook([]string{""}, 0)
		_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir: f.local, Branch: "fishhawk/run-3443/stage-g", CommitMessage: "agent change",
			RemoteURL: f.url, FreshFetchBase: "main", ForceWithLease: true,
			PushToken:        refreshOldToken,
			RefreshPushToken: hook,
			VerifyCommit:     func(context.Context, string, []string) error { f.expire(); return nil },
		})
		if !isRemoteAuthRejected(err) {
			t.Fatalf("want an auth rejection, got %v", err)
		}
		for _, s := range []string{"returned an empty token", "the post-verify push-token refresh had already failed", "push-token refresh after auth rejection also failed"} {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("error missing %q: %v", s, err)
			}
		}
		if *calls != 2 {
			t.Errorf("RefreshPushToken calls = %d, want 2 (post-verify + the one retry, both empty)", *calls)
		}
		if got := probeSeq(f.infoRefs("")[1:], names); !slices.Equal(got, []string{"old→401"}) {
			t.Errorf("post-fetch probes = %v, want exactly [old→401] on the HELD token (never unauthenticated, never a third)", got)
		}
	})
}

// TestAuthedRemoteOp_PinsPromptAndLocale pins approval condition 3: every git
// invocation authedRemoteOp runs carries GIT_TERMINAL_PROMPT=0, LC_ALL=C and
// LANG=C AFTER the held auth entries (later entries win in exec's env), so the
// classifier's English client-side wording is stable and a rejected credential
// never blocks on a tty prompt. Counterfactual: delete the pins → RED.
func TestAuthedRemoteOp_PinsPromptAndLocale(t *testing.T) {
	authEnv := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.x.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic zz"}
	var seen []string
	err := (&Pusher{}).authedRemoteOp(context.Background(), CommitAndPushArgs{}, &pushAuth{env: authEnv}, func(env []string) error {
		seen = env
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]string(nil), authEnv...), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C")
	if !slices.Equal(seen, want) {
		t.Errorf("op env = %v, want auth entries then the three pins %v", seen, want)
	}
	// Non-auth failures pass through as the SAME error value with no retry.
	nonAuth := errors.New("git push: exit status 1 (stderr: ! [rejected] main -> main (non-fast-forward))")
	calls := 0
	hook := func(context.Context) (string, error) { calls++; return "t", nil }
	got := (&Pusher{}).authedRemoteOp(context.Background(), CommitAndPushArgs{RemoteURL: "https://x/y", RefreshPushToken: hook}, &pushAuth{}, func([]string) error {
		return nonAuth
	})
	if got != nonAuth || calls != 0 {
		t.Errorf("non-auth failure: err = %v (same value? %v), refresh calls = %d; want identical error and 0 refreshes", got, got == nonAuth, calls)
	}
}

// TestIsRemoteAuthRejected classifies the four stderr shapes plus negatives,
// AND the REAL git stderr the 401 fixture produces (so a git wording change
// fails here rather than silently disarming the retry).
func TestIsRemoteAuthRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"github remote line (#3443 verbatim)", errors.New("git ls-remote https://github.com/o/r refs/heads/b: exit status 128 (stderr: remote: Invalid username or token)"), true},
		{"git http 401 wording", errors.New("git push: exit status 128 (stderr: fatal: Authentication failed for 'https://github.com/o/r/')"), true},
		{"no credential under GIT_TERMINAL_PROMPT=0", errors.New("git ls-remote: exit status 128 (stderr: fatal: could not read Username for 'https://github.com': terminal prompts disabled)"), true},
		{"literal 401", errors.New("git fetch: exit status 128 (stderr: error: The requested URL returned error: 401)"), true},
		{"non-fast-forward", errors.New("git push: exit status 1 (stderr: ! [rejected] HEAD -> b (non-fast-forward))"), false},
		{"stale lease", errors.New("git push: exit status 1 (stderr: ! [rejected] HEAD -> b (stale info))"), false},
		{"connection refused", errors.New("git ls-remote: exit status 128 (stderr: fatal: unable to access 'http://127.0.0.1:1/': Failed to connect to 127.0.0.1 port 1: Connection refused)"), false},
		{"403 forbidden body", errors.New("git push: exit status 128 (stderr: remote: Permission to o/r.git denied to bot. fatal: unable to access 'https://github.com/o/r/': The requested URL returned error: 403)"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRemoteAuthRejected(tc.err); got != tc.want {
				t.Errorf("isRemoteAuthRejected(%v) = %v, want %v", tc.err, got, tc.want)
			}
			// The exported form (#5212) must agree with the internal
			// classifier on every fixture: the runner's fix-up base-checkout
			// reason mapping reads it.
			if got := IsRemoteAuthRejected(tc.err); got != tc.want {
				t.Errorf("IsRemoteAuthRejected(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	t.Run("real git stderr from a 401", func(t *testing.T) {
		f := newRefreshWireFixture(t, refreshOldToken, "")
		f.expire()
		auth, err := authConfigEnv(f.url, refreshOldToken)
		if err != nil {
			t.Fatal(err)
		}
		_, lsErr := (&Pusher{}).observeRemoteHead(context.Background(), f.local, f.url, "main", (&pushAuth{env: auth}).pinnedEnv())
		if lsErr == nil {
			t.Fatal("expected the 401 fixture to reject the ls-remote")
		}
		if !isRemoteAuthRejected(lsErr) {
			t.Errorf("the classifier does not match git's real 401 stderr — update remoteAuthRejectedMarkers: %v", lsErr)
		}
		if !IsRemoteAuthRejected(lsErr) {
			t.Errorf("IsRemoteAuthRejected does not match git's real 401 stderr: %v", lsErr)
		}
	})
}

// --- non-interactive git env pin (E45.80 / #3613) ----------------------------

// TestRunOutEnv_PinsNonInteractive is the COUNTERFACTUAL VEHICLE for the
// non-interactive pin: it captures the *exec.Cmd through the p.Cmd seam and
// asserts both pinned variables reach cmd.Env, with a nil caller env and with
// a non-empty one — the nil case is the hole this closes, where cmd.Env was
// left nil and the child inherited the parent environment unpinned.
//
// The two pins are NOT of equal weight, and both presences are asserted so a
// silent drop of either is RED:
//
//   - GIT_TERMINAL_PROMPT=0 is LOAD-BEARING. Its absence reopens the run
//     f199dcf1 wedge even with a working /bin/false.
//   - GIT_ASKPASS=/bin/false is DEFENCE IN DEPTH. Its absence — or a host or
//     image with no /bin/false at all — still leaves git refusing at the
//     terminal-prompt step, which GIT_TERMINAL_PROMPT=0 rejects.
//
// It is deterministic (an env capture, no real credential challenge and no
// dependence on whether the host has a tty), which is exactly why the
// deletion counterfactual is run HERE and not against the two behavioural
// tests below.
func TestRunOutEnv_PinsNonInteractive(t *testing.T) {
	withOperatorConfig(t, func(t *testing.T, expected [][2]string) {
		t.Setenv("GIT_TERMINAL_PROMPT", "1")
		t.Setenv("GIT_ASKPASS", "unexpected")
		for _, op := range []string{"nil", "caller", "probe"} {
			t.Run(op, func(t *testing.T) {
				var cmd *exec.Cmd
				p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
					cmd = exec.CommandContext(ctx, name, args...)
					return cmd
				}}
				want := expected
				var err error
				if op == "probe" {
					_, _, err = p.probeOut(t.Context(), t.TempDir(), "version")
				} else {
					var env []string
					if op == "caller" {
						env = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.x.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic zz"}
						want = append(want, [2]string{"http.x.extraheader", "AUTHORIZATION: basic zz"})
					}
					_, err = p.runOutEnv(t.Context(), t.TempDir(), env, "version")
				}
				if err != nil {
					t.Fatal(err)
				}
				assertEffectiveConfig(t, cmd.Env, want)
			})
		}
	})
}

// TestRunOutEnv_NoCredential_FailsFastNotPrompt is the DONE-MEANS test for the
// non-interactive half: a REAL git ls-remote meets a listener that CHALLENGES
// for credentials (401 + WWW-Authenticate) with no usable credential, and must
// RETURN a non-zero failure carrying git's `terminal prompts disabled` wording
// — the error identity emitted only under GIT_TERMINAL_PROMPT=0 — rather than
// opening a prompt.
//
// The credential challenge is the load-bearing half of the fixture: a
// connection REFUSAL would fail identically with or without the pins and could
// not establish anything (operator approval condition 1).
//
// SAFETY: this is NOT a counterfactual vehicle. With the pin deleted on a
// tty-bearing host git PROMPTS, the test's process group takes SIGTTIN and
// `go test` STOPS rather than fails — which is the defect itself. Run the
// deletion counterfactual against TestRunOutEnv_PinsNonInteractive instead.
//
// The bound is RETURNING-AT-ALL, not a latency assertion (#1984): the context
// deadline is generous, and the assertion is that the call came back before it
// rather than that it came back quickly.
func TestRunOutEnv_NoCredential_FailsFastNotPrompt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Neutralize only the credential HELPER (osxkeychain lives in the SYSTEM
	// config on macOS), deliberately WITHOUT calling gitNoPromptEnv — it sets
	// GIT_TERMINAL_PROMPT itself and would mask the control under test.
	// GIT_CONFIG_GLOBAL points at the runTestMain pin file, not /dev/null, per
	// the #3507 coupling.
	globalConfig := gitMaintenancePinPath
	if globalConfig == "" {
		globalConfig = "/dev/null"
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// An EMPTY push token means authConfigEnv returns nil: no credential is
	// supplied at all, so the challenge cannot be satisfied.
	got, err := RemoteBranchTipURL(ctx, t.TempDir(), srv.URL, "main", "")
	if ctx.Err() != nil {
		t.Fatalf("the git op did not return within the bound — it blocked rather than failing (err=%v)", err)
	}
	if err == nil {
		t.Fatalf("RemoteBranchTipURL = %q, nil; want a credential failure against a 401 listener", got)
	}
	if !strings.Contains(err.Error(), "terminal prompts disabled") {
		t.Errorf("error = %v\nwant git's `terminal prompts disabled` wording, which is emitted only under GIT_TERMINAL_PROMPT=0", err)
	}
}

// TestCommitAndPush_PushTransportFailureNamesErrPushFailed pins the E45.86 /
// #3621 sentinel at the seam that matters: when the gate-verified commit is
// made and only `git push` fails, the caller must be able to tell that apart
// from every pre-commit failure, because that is the difference between a
// resumable tree and no tree at all.
//
// The message is asserted too: the sentinel is joined via a multi-error Unwrap
// precisely so the "gitops: push <remote>:" prefix stays byte-identical and no
// existing assertion on it moves.
func TestCommitAndPush_PushTransportFailureNamesErrPushFailed(t *testing.T) {
	repo := t.TempDir()
	runGitT(t, repo, "init", "--initial-branch=main")
	runGitT(t, repo, "config", "user.name", "t")
	runGitT(t, repo, "config", "user.email", "t@example.com")
	runGitT(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitT(t, repo, "add", "-A")
	runGitT(t, repo, "commit", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("agent edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A remote URL that exists as a path but is NOT a repository: the commit is
	// made, the lease observation finds no ref, and the PUSH is what fails.
	notARepo := t.TempDir()
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/run-3621/stage-1",
		CommitMessage: "held commit",
		RemoteURL:     notARepo,
	})
	if err == nil {
		t.Fatal("want a push failure")
	}
	if !errors.Is(err, ErrPushFailed) {
		t.Fatalf("push transport failure must satisfy errors.Is(err, ErrPushFailed): %v", err)
	}
	if !strings.HasPrefix(err.Error(), "gitops: push ") {
		t.Errorf("the push error text must be unchanged, got %q", err.Error())
	}
	// The commit IS local — that is what makes the failure resumable at all.
	if out, gerr := exec.Command("git", "-C", repo, "rev-parse", "HEAD^{tree}").Output(); gerr != nil || len(out) == 0 {
		t.Fatalf("the gate-verified commit must exist locally after a push failure: %v", gerr)
	}
}

// TestCommitAndPush_NonPushFailureIsNotErrPushFailed is the other half: a
// failure that is NOT the push transport must NOT claim the sentinel, or a
// pre-commit abort would let a retry claim a resumable branch that does not
// exist. A non-existent RepoDir cannot reach the push at all.
func TestCommitAndPush_NonPushFailureIsNotErrPushFailed(t *testing.T) {
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       filepath.Join(t.TempDir(), "does-not-exist"),
		Branch:        "fishhawk/run-3621/stage-1",
		CommitMessage: "held commit",
		RemoteURL:     t.TempDir(),
	})
	if err == nil {
		t.Fatal("want a failure")
	}
	if errors.Is(err, ErrPushFailed) {
		t.Fatalf("a pre-push failure must NOT satisfy errors.Is(err, ErrPushFailed): %v", err)
	}
}

func runGitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// baseFetchFailureRepo builds the #4079 fixture: a work repo with one commit, a
// bare origin carrying only `main`, and an agent edit to a TRACKED file plus a
// new UNTRACKED file sitting uncommitted in the work tree. Returns the work
// repo, the bare origin, and the pre-call HEAD.
func baseFetchFailureRepo(t *testing.T) (repo, bare, headBefore string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo = filepath.Join(dir, "src")
	bare = filepath.Join(dir, "origin.git")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	headBefore = mustGitOut(t, repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# the verified slice edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("new agent file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, bare, headBefore
}

// assertBaseFetchError pins the #4079 contract on one CommitAndPush error: the
// sentinel matches, the typed error names a stash-shaped snapshot commit that
// EXISTS and holds BOTH agent edits (the tracked one in its tree, the
// untracked one in its third parent), HEAD did not move, the work tree is
// clean, the original error text survives as the prefix, and the
// push-transport sentinel does NOT match (a base-fetch failure has no commit
// to resume from). Since #4648 the snapshot is RETAINED at a
// refs/fishhawk/stash/ ref and the shared refs/stash stack is never written.
func assertBaseFetchError(t *testing.T, repo, headBefore, wantPrefix, wantRef string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("CommitAndPush succeeded; want a base-fetch failure")
	}
	if !errors.Is(err, ErrBaseFetchFailed) {
		t.Fatalf("errors.Is(err, ErrBaseFetchFailed) = false; err = %v", err)
	}
	if errors.Is(err, ErrPushFailed) {
		t.Errorf("a base-fetch failure must not claim ErrPushFailed: %v", err)
	}
	var bfe *BaseFetchError
	if !errors.As(err, &bfe) {
		t.Fatalf("errors.As(*BaseFetchError) = false; err = %v", err)
	}
	if bfe.Ref != wantRef {
		t.Errorf("BaseFetchError.Ref = %q, want %q", bfe.Ref, wantRef)
	}
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Errorf("error text = %q, want the unchanged %q prefix", err.Error(), wantPrefix)
	}
	if bfe.StashSHA == "" {
		t.Fatalf("BaseFetchError.StashSHA is empty; the edits would be unaddressable: %v", err)
	}
	if !strings.Contains(err.Error(), bfe.StashSHA) {
		t.Errorf("error text %q does not name the stash commit %s", err.Error(), bfe.StashSHA)
	}
	mustGit(t, repo, "cat-file", "-e", bfe.StashSHA+"^{commit}")
	if got := mustGitOut(t, repo, "show", bfe.StashSHA+":README.md"); got != "# the verified slice edit" {
		t.Errorf("stash tree README.md = %q, want the agent edit", got)
	}
	if got := mustGitOut(t, repo, "show", bfe.StashSHA+"^3:agent.txt"); got != "new agent file" {
		t.Errorf("stash untracked parent agent.txt = %q, want the agent's new file", got)
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved to %s on a base-fetch failure; want it unchanged at %s", got, headBefore)
	}
	if st := mustGitOut(t, repo, "status", "--porcelain"); st != "" {
		t.Errorf("work tree not clean after the snapshot (it must not be restored): %q", st)
	}
	if refs := mustGitOut(t, repo, "for-each-ref", "--format=%(objectname)", "refs/fishhawk/stash/"); refs != bfe.StashSHA {
		t.Errorf("refs/fishhawk/stash/ = %q, want exactly the retained snapshot %s", refs, bfe.StashSHA)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q; the shared refs/stash stack must never be written", list)
	}
}

// TestCommitAndPush_FreshFetchBase_FetchFailure_WrapsBaseFetchError is the
// #4079 incident shape: the base ref (a consolidated branch that never
// resolved) is absent on the remote, so the real `git fetch` fails AFTER the
// agent's edits were stashed.
func TestCommitAndPush_FreshFetchBase_FetchFailure_WrapsBaseFetchError(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const base = "fishhawk/run-deadbeef-consolidated"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         "fishhawk/run-deadbeef/slice-0",
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: base,
	})
	assertBaseFetchError(t, repo, headBefore, "gitops: fetch "+base+":", base, err)
}

// TestCommitAndPush_RebaseFromRemote_FetchFailure_WrapsBaseFetchError covers
// the sibling arm: the shared branch the subsequent child rebases from is
// absent on the remote.
func TestCommitAndPush_RebaseFromRemote_FetchFailure_WrapsBaseFetchError(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const branch = "fishhawk/run-deadbeef/never-pushed"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:          repo,
		Branch:           branch,
		CommitMessage:    "child",
		RemoteURL:        bare,
		RebaseFromRemote: true,
	})
	assertBaseFetchError(t, repo, headBefore, "gitops: fetch "+branch+":", branch, err)
}

// TestCommitAndPush_FreshFetchBase_CheckoutFailure_WrapsBaseFetchError pins the
// second half of the arm: the fetch SUCCEEDS but `checkout -B <branch>
// FETCH_HEAD` fails. The injection is a held ref lock on the branch, so the
// branch update cannot be written on ANY git version. (Refusing to reset a
// branch another worktree has checked out is NOT version-independent: that
// rule landed in git 2.44, and the gate image's bookworm git 2.39 lets the
// checkout succeed.) FETCH_HEAD is main, the tree HEAD already holds, so the
// work-tree half of the checkout is a no-op: HEAD stays put and the edits are
// only in the stash.
func TestCommitAndPush_FreshFetchBase_CheckoutFailure_WrapsBaseFetchError(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const branch = "fishhawk/run-deadbeef/slice-1"
	lock := filepath.Join(repo, ".git", "refs", "heads", filepath.FromSlash(branch)+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})
	assertBaseFetchError(t, repo, headBefore, "gitops: checkout "+branch+":", "main", err)
}

// pinnedAdvanceFixture builds the #3973 mid-stage base-advance shape: a work
// repo whose HEAD is the pin P (origin/main's tip when the stage started), an
// agent edit to shared.txt sitting uncommitted in the work tree, and a bare
// origin whose main has since ADVANCED past P with a commit that edits the SAME
// line of shared.txt — a PR merged into main while the agent ran. The advance
// is pushed from a second clone so the work repo never sees it. Returns the
// work repo, the bare origin, the pin and the advanced tip.
func pinnedAdvanceFixture(t *testing.T) (repo, bare, pin, advanced string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo = filepath.Join(dir, "src")
	bare = filepath.Join(dir, "origin.git")
	other := filepath.Join(dir, "other")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "--initial-branch=main")
	mustGit(t, repo, "config", "user.name", "init")
	mustGit(t, repo, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "initial")
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "push", "origin", "main")
	pin = mustGitOut(t, repo, "rev-parse", "HEAD")

	// The mid-stage merge, made in a SEPARATE clone.
	mustGit(t, dir, "clone", "--branch", "main", bare, other)
	mustGit(t, other, "config", "user.name", "merger")
	mustGit(t, other, "config", "user.email", "merger@example.com")
	if err := os.WriteFile(filepath.Join(other, "shared.txt"), []byte("merged mid-stage line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, other, "commit", "-am", "a PR merged into main mid-stage")
	mustGit(t, other, "push", "origin", "main")
	advanced = mustGitOut(t, other, "rev-parse", "HEAD")

	// The agent's edit, made on the pin, to the line the merge also changed.
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("agent-edited line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, bare, pin, advanced
}

// TestCommitAndPush_PinnedBase_MidStageBaseAdvance_NoConflict is the #3973
// done-means at the gitops seam: with the stage's base pinned, a commit merged
// into origin/main mid-stage that edits the same line as the agent no longer
// turns into a commit-time stash-pop category-B conflict. The branch is cut
// from the pin, BaseSHA records the pin, and the pushed branch's first parent
// is the pin — never the moved tip.
func TestCommitAndPush_PinnedBase_MidStageBaseAdvance_NoConflict(t *testing.T) {
	repo, bare, pin, advanced := pinnedAdvanceFixture(t)
	const branch = "fishhawk/run-3973/stage-pin"
	res, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  pin,
	})
	if err != nil {
		t.Fatalf("CommitAndPush (pinned) = %v; want success (errors.Is ErrBaseRebaseConflict = %v)", err, errors.Is(err, ErrBaseRebaseConflict))
	}
	if res.BaseSHA != pin {
		t.Errorf("result.BaseSHA = %s, want the pin %s (advanced tip is %s)", res.BaseSHA, pin, advanced)
	}
	if got := mustGitOut(t, bare, "rev-parse", branch+"^"); got != pin {
		t.Errorf("pushed branch first parent = %s, want the pin %s (advanced tip is %s)", got, pin, advanced)
	}
	if got := mustGitOut(t, bare, "show", branch+":shared.txt"); got != "agent-edited line" {
		t.Errorf("pushed shared.txt = %q, want the agent edit", got)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want empty after the pinned reapply", list)
	}
}

// TestCommitAndPush_UnpinnedControl_MidStageBaseAdvance_Conflicts proves the
// fixture above really conflicts: the SAME shape with PinnedBaseSHA empty takes
// the unchanged fetch path, reapplies the edit onto the moved tip, and fails
// ErrBaseRebaseConflict with nothing pushed.
func TestCommitAndPush_UnpinnedControl_MidStageBaseAdvance_Conflicts(t *testing.T) {
	repo, bare, _, _ := pinnedAdvanceFixture(t)
	const branch = "fishhawk/run-3973/stage-unpinned"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "agent stage commit",
		RemoteURL:      bare,
		FreshFetchBase: "main",
	})
	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("unpinned CommitAndPush = %v; want ErrBaseRebaseConflict (the fixture must conflict)", err)
	}
	if out := mustGitOut(t, bare, "for-each-ref", "refs/heads/"+branch); out != "" {
		t.Errorf("branch %s pushed on a conflicted pop: %q", branch, out)
	}
}

// existingSliceBranchFixture builds the #3991 resume shape: origin carries the
// declared base `main` at B and the child's slice branch at S, a commit on top
// of B (a prior attempt's published work). The work repo sits DETACHED at S —
// where the runner's own-slice-branch checkout puts a resumed child — with a
// new agent edit uncommitted on top. Returns the repo, the bare origin, the
// slice branch and S.
func existingSliceBranchFixture(t *testing.T) (repo, bare, slice, sliceTip string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	slice = "fishhawk/run-3991/slice-0"
	repo, bare, _ = baseFetchFailureRepo(t)
	// Discard baseFetchFailureRepo's pending edits; this fixture adds its own.
	mustGit(t, repo, "checkout", "--", "README.md")
	if err := os.Remove(filepath.Join(repo, "agent.txt")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "checkout", "-b", slice)
	if err := os.WriteFile(filepath.Join(repo, "prior.txt"), []byte("prior attempt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "prior attempt's published slice work")
	mustGit(t, repo, "push", "origin", slice)
	sliceTip = mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "checkout", "--detach", sliceTip)
	mustGit(t, repo, "branch", "-D", slice)
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("resumed agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, bare, slice, sliceTip
}

// TestCommitAndPush_PinnedBase_ExistingSliceBranch_FastForwards is the #3991
// shape: a resumed child pinned to its own slice branch tip S pushes its new
// commit as a FAST-FORWARD onto that branch with a plain (non-force) push. The
// unpinned arm re-cuts the branch from the declared base B, so the same push
// is rejected non-fast-forward.
func TestCommitAndPush_PinnedBase_ExistingSliceBranch_FastForwards(t *testing.T) {
	t.Run("pinned", func(t *testing.T) {
		repo, bare, slice, sliceTip := existingSliceBranchFixture(t)
		res, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:        repo,
			Branch:         slice,
			CommitMessage:  "resumed slice",
			RemoteURL:      bare,
			FreshFetchBase: "main",
			PinnedBaseSHA:  sliceTip,
		})
		if err != nil {
			t.Fatalf("pinned CommitAndPush onto the existing slice branch = %v; want a fast-forward push", err)
		}
		if got := mustGitOut(t, bare, "rev-parse", slice); got != res.HeadSHA {
			t.Errorf("remote %s = %s, want the pushed head %s", slice, got, res.HeadSHA)
		}
		if got := mustGitOut(t, bare, "rev-parse", slice+"^"); got != sliceTip {
			t.Errorf("remote %s^ = %s, want the prior slice tip %s (a fast-forward)", slice, got, sliceTip)
		}
		if res.BaseSHA != sliceTip {
			t.Errorf("result.BaseSHA = %s, want the pinned slice tip %s", res.BaseSHA, sliceTip)
		}
	})
	t.Run("unpinned control", func(t *testing.T) {
		repo, bare, slice, sliceTip := existingSliceBranchFixture(t)
		_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
			RepoDir:        repo,
			Branch:         slice,
			CommitMessage:  "resumed slice",
			RemoteURL:      bare,
			FreshFetchBase: "main",
		})
		if !errors.Is(err, ErrPushFailed) {
			t.Fatalf("unpinned CommitAndPush = %v; want the push rejected (ErrPushFailed)", err)
		}
		if !strings.Contains(err.Error(), "non-fast-forward") && !strings.Contains(err.Error(), "fetch first") {
			t.Errorf("push error = %q, want a non-fast-forward rejection", err.Error())
		}
		if got := mustGitOut(t, bare, "rev-parse", slice); got != sliceTip {
			t.Errorf("remote %s moved to %s; want it untouched at %s", slice, got, sliceTip)
		}
	})
}

// TestCommitAndPush_PinnedBase_AbsentObject_FailsClosedBeforeStash pins the
// pre-stash object guard: a pin naming no commit in the repository fails
// closed BEFORE anything is stashed, so the agent's edits stay in the working
// tree, the stash stack is untouched, HEAD does not move, nothing is pushed,
// and the error names the SHA. It is NOT a BaseFetchError — there is no stash
// to name — and it never falls back to fetching the moved base.
func TestCommitAndPush_PinnedBase_AbsentObject_FailsClosedBeforeStash(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const absent = "0123456789abcdef0123456789abcdef01234567"
	const branch = "fishhawk/run-3973/slice-absent"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  absent,
	})
	if err == nil {
		t.Fatal("CommitAndPush succeeded with an absent pinned base; want a fail-closed error")
	}
	if !strings.Contains(err.Error(), absent) {
		t.Errorf("error %q does not name the absent pin %s", err.Error(), absent)
	}
	var bfe *BaseFetchError
	if errors.As(err, &bfe) || errors.Is(err, ErrBaseFetchFailed) {
		t.Errorf("an absent pin is refused before the stash and must NOT be a BaseFetchError: %v", err)
	}
	if errors.Is(err, ErrPushFailed) {
		t.Errorf("an absent pin must not claim ErrPushFailed: %v", err)
	}
	if list := mustGitOut(t, repo, "stash", "list"); list != "" {
		t.Errorf("stash list = %q; the guard must refuse before stashing", list)
	}
	if got := mustGitOut(t, repo, "show", ":README.md"); got != "# initial" {
		t.Errorf("index README.md = %q, want the untouched base", got)
	}
	if data, rerr := os.ReadFile(filepath.Join(repo, "README.md")); rerr != nil || string(data) != "# the verified slice edit\n" {
		t.Errorf("work-tree README.md = %q (%v), want the agent edit still in place", data, rerr)
	}
	if data, rerr := os.ReadFile(filepath.Join(repo, "agent.txt")); rerr != nil || string(data) != "new agent file\n" {
		t.Errorf("work-tree agent.txt = %q (%v), want the agent's new file still in place", data, rerr)
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved to %s, want it unchanged at %s", got, headBefore)
	}
	if out := mustGitOut(t, bare, "for-each-ref", "refs/heads/"+branch); out != "" {
		t.Errorf("branch %s pushed despite the absent pin: %q", branch, out)
	}
}

// TestCommitAndPush_PinnedBase_PushTransportFailure_NamesErrPushFailed mirrors
// TestCommitAndPush_PushTransportFailureNamesErrPushFailed on the pinned arm:
// the pin leaves the push tail untouched, so a transport failure still
// satisfies ErrPushFailed (category C, a resumable checkpoint) and NOT
// ErrBaseFetchFailed, and the local commit's parent is the pin — the #3621 /
// #4079 arming precondition sees the pinned base. The RemoteURL is not a
// repository, so an arm that fetched would fail at the fetch instead.
func TestCommitAndPush_PinnedBase_PushTransportFailure_NamesErrPushFailed(t *testing.T) {
	repo, _, headBefore := baseFetchFailureRepo(t)
	notARepo := t.TempDir()
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         "fishhawk/run-3973/stage-push",
		CommitMessage:  "held commit",
		RemoteURL:      notARepo,
		FreshFetchBase: "main",
		PinnedBaseSHA:  headBefore,
	})
	if err == nil {
		t.Fatal("want a push failure")
	}
	if !errors.Is(err, ErrPushFailed) {
		t.Fatalf("pinned push transport failure must satisfy errors.Is(err, ErrPushFailed): %v", err)
	}
	if errors.Is(err, ErrBaseFetchFailed) {
		t.Errorf("pinned push transport failure must NOT claim ErrBaseFetchFailed: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "gitops: push ") {
		t.Errorf("the push error text must be unchanged, got %q", err.Error())
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD^"); got != headBefore {
		t.Errorf("local HEAD^ = %s, want the pin %s", got, headBefore)
	}
}

// TestCommitAndPush_PinnedBase_CheckoutFailure_WrapsBaseFetchError mirrors
// TestCommitAndPush_FreshFetchBase_CheckoutFailure_WrapsBaseFetchError on the
// pinned arm: the pin exists, the stash succeeds, and `checkout -B <branch>
// <pin>` then fails on a held branch-ref lock. The arm returns #4079's typed
// error — Ref is the declared base, the stash commit holding both edits is
// named, HEAD has not moved, the stash is not popped, and the message carries
// the `git stash apply <sha>` recovery.
func TestCommitAndPush_PinnedBase_CheckoutFailure_WrapsBaseFetchError(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const branch = "fishhawk/run-3973/slice-1"
	lock := filepath.Join(repo, ".git", "refs", "heads", filepath.FromSlash(branch)+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  headBefore,
	})
	assertBaseFetchError(t, repo, headBefore, "gitops: checkout "+branch+":", "main", err)
	var bfe *BaseFetchError
	if errors.As(err, &bfe) && !strings.Contains(err.Error(), "git stash apply "+bfe.StashSHA) {
		t.Errorf("error %q does not carry the `git stash apply %s` recovery", err.Error(), bfe.StashSHA)
	}
}

// TestCommitAndPush_PinnedBase_SnapshotFailure_FailsBeforeCheckout pins the
// pinned arm's snapshot-failure branch: the pin exists, the snapshot's
// `commit-tree` fails, and the arm returns the plain snapshot error — NOT a
// BaseFetchError, because nothing was saved — with HEAD unmoved, the agent's
// edits still in the working tree, no snapshot ref, and nothing pushed.
func TestCommitAndPush_PinnedBase_SnapshotFailure_FailsBeforeCheckout(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const branch = "fishhawk/run-3973/slice-stash"
	p := &Pusher{Cmd: failingProbeCmd("commit-tree")}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  headBefore,
	})
	if err == nil || !strings.HasPrefix(err.Error(), "gitops: snapshot agent edits:") {
		t.Fatalf("CommitAndPush = %v; want the pinned arm's snapshot error", err)
	}
	var bfe *BaseFetchError
	if errors.As(err, &bfe) || errors.Is(err, ErrBaseFetchFailed) {
		t.Errorf("a failed snapshot has nothing to name and must NOT be a BaseFetchError: %v", err)
	}
	if st := mustGitOut(t, repo, "status", "--porcelain"); !strings.Contains(st, "README.md") || !strings.Contains(st, "agent.txt") {
		t.Errorf("status = %q; a failed snapshot must leave the agent's edits in the working tree", st)
	}
	assertNoSnapshotRefs(t, repo)
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved to %s, want it unchanged at %s", got, headBefore)
	}
	if out := mustGitOut(t, bare, "for-each-ref", "refs/heads/"+branch); out != "" {
		t.Errorf("branch %s pushed despite the failed stash: %q", branch, out)
	}
}

// TestCommitAndPush_PinnedBase_PopConflict_SurfacesErrBaseRebaseConflict pins
// the pinned arm's reapply-failure branch: when the pin is NOT the commit the
// edits were made on (here the advanced tip, which edits the agent's line),
// popStash's unchanged conflict machinery surfaces ErrBaseRebaseConflict and
// nothing is pushed.
func TestCommitAndPush_PinnedBase_PopConflict_SurfacesErrBaseRebaseConflict(t *testing.T) {
	repo, bare, _, advanced := pinnedAdvanceFixture(t)
	// Make the advanced tip's object local so the pre-stash guard passes.
	mustGit(t, repo, "fetch", "origin", "main")
	const branch = "fishhawk/run-3973/slice-conflict"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  advanced,
	})
	if !errors.Is(err, ErrBaseRebaseConflict) {
		t.Fatalf("CommitAndPush = %v; want ErrBaseRebaseConflict from the pinned reapply", err)
	}
	if out := mustGitOut(t, bare, "for-each-ref", "refs/heads/"+branch); out != "" {
		t.Errorf("branch %s pushed on a conflicted pinned pop: %q", branch, out)
	}
}

// TestCommitAndPush_PinnedBase_RevParseFailure_FailsClosed pins the pinned
// arm's post-reapply `rev-parse HEAD` failure: the error names the pinned base
// read and nothing is pushed. Only the FIRST `rev-parse HEAD` after the
// snapshot restore fails, so every earlier probe runs for real.
func TestCommitAndPush_PinnedBase_RevParseFailure_FailsClosed(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	const branch = "fishhawk/run-3973/slice-revparse"
	popped, failed := false, false
	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		joined := strings.Join(gitOperands(args), " ")
		if strings.HasPrefix(joined, "stash apply ") {
			popped = true
		}
		if popped && !failed && joined == "rev-parse HEAD" {
			failed = true
			return exec.CommandContext(ctx, "sh", "-c", "exit 3")
		}
		return exec.CommandContext(ctx, name, args...)
	}}
	_, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         branch,
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		PinnedBaseSHA:  headBefore,
	})
	if !failed {
		t.Fatal("the post-pop rev-parse HEAD was never reached")
	}
	if err == nil || !strings.HasPrefix(err.Error(), "gitops: rev-parse pinned base:") {
		t.Fatalf("CommitAndPush = %v; want the pinned-base rev-parse error", err)
	}
	if out := mustGitOut(t, bare, "for-each-ref", "refs/heads/"+branch); out != "" {
		t.Errorf("branch %s pushed despite the failed pinned-base read: %q", branch, out)
	}
}

// TestOutOfScopePaths pins the exported read of the #980 post-commit scope
// assertion (#4190): the reverify resume's precheck and the push path share
// outOfScopePaths, so they cannot disagree on what "in scope" means. Every row
// commits a real change set and asserts the returned path LIST, so a body that
// returned nil would redden the out-of-scope row.
func TestOutOfScopePaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	commit := func(t *testing.T, repo string, files map[string]string) string {
		t.Helper()
		for p, body := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, p)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, p), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustGit(t, repo, "add", "-A")
		mustGit(t, repo, "commit", "-m", "change")
		return mustGitOut(t, repo, "rev-parse", "HEAD")
	}
	ctx := context.Background()

	t.Run("exact in-scope commit -> nil", func(t *testing.T) {
		repo := initRepo(t)
		head := commit(t, repo, map[string]string{"README.md": "# changed\n", "pkg/a.go": "package pkg\n"})
		got, err := OutOfScopePaths(ctx, repo, head, []string{"README.md", "pkg/a.go"})
		if err != nil || got != nil {
			t.Errorf("OutOfScopePaths = %v, %v; want nil, nil", got, err)
		}
	})
	t.Run("file under a trailing-slash dir entry is in scope", func(t *testing.T) {
		repo := initRepo(t)
		head := commit(t, repo, map[string]string{"corpus/case1/x.json": "{}\n"})
		got, err := OutOfScopePaths(ctx, repo, head, []string{"corpus/"})
		if err != nil || got != nil {
			t.Errorf("OutOfScopePaths = %v, %v; want nil, nil (folded directory)", got, err)
		}
	})
	t.Run("out-of-scope path is listed", func(t *testing.T) {
		repo := initRepo(t)
		head := commit(t, repo, map[string]string{"README.md": "# changed\n", "stray.go": "package x\n", "pkg/a.go.bak": "x\n"})
		got, err := OutOfScopePaths(ctx, repo, head, []string{"README.md", "pkg/a.go"})
		if err != nil {
			t.Fatal(err)
		}
		// pkg/a.go.bak pins the exact-match semantics: a declared regular file
		// never prefix-matches a sibling.
		if strings.Join(got, ",") != "pkg/a.go.bak,stray.go" {
			t.Errorf("OutOfScopePaths = %v, want [pkg/a.go.bak stray.go]", got)
		}
	})
	t.Run("unknown sha errors", func(t *testing.T) {
		repo := initRepo(t)
		if got, err := OutOfScopePaths(ctx, repo, strings.Repeat("ab", 20), []string{"README.md"}); err == nil {
			t.Errorf("OutOfScopePaths on an unknown sha = %v, nil; want an error", got)
		}
	})
}

// TestGitChildrenCarryMaintenancePins pins the maintenance pins on gitops' exec
// choke points (ADR-115 D2, #4648): in a fixture whose LOCAL config turns
// auto-maintenance on (masking the TestMain global pin), a runOut/probeOut
// child reads maintenance.auto=false and gc.auto=0 — command scope beats
// repo-local — and would read true/6700 with the pins absent.
func TestGitChildrenCarryMaintenancePins(t *testing.T) {
	repo := maskedMaintenanceRepo(t)
	p := &Pusher{}
	for key, want := range map[string]string{"maintenance.auto": "false", "gc.auto": "0"} {
		got, err := p.runOut(context.Background(), repo, "config", "--get", key)
		if err != nil {
			t.Fatalf("runOut config --get %s: %v", key, err)
		}
		if strings.TrimSpace(got) != want {
			t.Errorf("runOut child reads %s = %q, want %q (maintenance pin missing)", key, strings.TrimSpace(got), want)
		}
		got, _, err = p.probeOut(context.Background(), repo, "config", "--get", key)
		if err != nil {
			t.Fatalf("probeOut config --get %s: %v", key, err)
		}
		if strings.TrimSpace(got) != want {
			t.Errorf("probeOut child reads %s = %q, want %q (maintenance pin missing)", key, strings.TrimSpace(got), want)
		}
	}
}

// TestAuthConfigEnvCarriesMaintenancePins pins the authenticated-op env: a
// child run with authConfigEnv's entries through runOutEnv reads the
// maintenance pins after any operator entries and sees the extraheader reset before the
// set entry, the set entry last.
func TestAuthConfigEnvCarriesMaintenancePins(t *testing.T) {
	repo := maskedMaintenanceRepo(t)
	const remote = "https://forge.example.invalid/owner/repo.git"
	env, err := authConfigEnv(remote, "tok")
	if err != nil {
		t.Fatalf("authConfigEnv: %v", err)
	}
	p := &Pusher{}
	for key, want := range map[string]string{"maintenance.auto": "false", "gc.auto": "0"} {
		got, err := p.runOutEnv(context.Background(), repo, env, "config", "--get", key)
		if err != nil {
			t.Fatalf("config --get %s: %v", key, err)
		}
		if strings.TrimSpace(got) != want {
			t.Errorf("authenticated child reads %s = %q, want %q", key, strings.TrimSpace(got), want)
		}
	}
	out, err := p.runOutEnv(context.Background(), repo, env, "config", "--get-all", "http.https://forge.example.invalid/.extraheader")
	if err != nil {
		t.Fatalf("config --get-all extraheader: %v", err)
	}
	vals := strings.Split(strings.TrimRight(out, "\n"), "\n")
	wantHeader := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:tok"))
	if len(vals) != 2 || vals[0] != "" || vals[1] != wantHeader {
		t.Errorf("extraheader values = %q, want [\"\" (reset), %q (set, last)]", vals, wantHeader)
	}
}

// TestRunOutEnv_RefusesMalformedGitConfigCount pins the fail-closed branch of
// the maintenance-pin merge: an inherited non-decimal GIT_CONFIG_COUNT is
// returned as the git error naming the variable, WITHOUT spawning (git itself
// would refuse to run under it), on every execution path. Not parallel: it
// uses t.Setenv.
func TestRunOutEnv_RefusesMalformedGitConfigCount(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "x")
	spawned := 0
	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		spawned++
		return exec.CommandContext(ctx, name, args...)
	}}
	dir := t.TempDir()
	if _, err := p.runOutEnv(context.Background(), dir, nil, "version"); err == nil || !strings.Contains(err.Error(), "GIT_CONFIG_COUNT") {
		t.Errorf("runOutEnv under GIT_CONFIG_COUNT=x = %v, want an error naming GIT_CONFIG_COUNT", err)
	}
	_, code, err := p.probeOut(context.Background(), dir, "version")
	if err == nil || !strings.Contains(err.Error(), "GIT_CONFIG_COUNT") || code != -1 {
		t.Errorf("probeOut under GIT_CONFIG_COUNT=x = (code %d, %v), want code -1 and an error naming GIT_CONFIG_COUNT", code, err)
	}
	if _, err := p.runStdinEnv(t.Context(), dir, nil, "", "version"); err == nil || !strings.Contains(err.Error(), "GIT_CONFIG_COUNT") {
		t.Errorf("stdin count error = %v", err)
	}
	if err := NewCommand(t.Context(), CommandOptions{Cmd: p.Cmd}, "version").Run(); err == nil || !strings.Contains(err.Error(), "GIT_CONFIG_COUNT") {
		t.Errorf("constructor count error = %v", err)
	}
	if spawned != 0 {
		t.Errorf("invalid count reached factory %d times, want 0", spawned)
	}
}

// TestCommitAndPush_NoAutoMaintenanceChild is the behavioural maintenance pin
// (the #3503 GIT_TRACE2_EVENT pattern): with repo-local maintenance.auto=true
// and gc.auto=1 plus loose objects, a CommitAndPush spawns no `maintenance` or
// `gc` child. The trace must carry the commit's own start record before the
// negative assertion is trusted. Not parallel: it uses t.Setenv.
func TestCommitAndPush_NoAutoMaintenanceChild(t *testing.T) {
	repo := initRepo(t)
	mustGit(t, repo, "config", "maintenance.auto", "true")
	mustGit(t, repo, "config", "gc.auto", "1")
	for i := 0; i < 8; i++ {
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("loose-%d.txt", i)), []byte(fmt.Sprintf("loose %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bare := filepath.Join(t.TempDir(), "origin.git")
	mustGit(t, repo, "init", "-q", "--bare", "--initial-branch=main", bare)
	// The ORIGIN's receive-pack is the remote side of a file-path push, not
	// the runner's git: an older git (the gate image's 2.39) spawns
	// `git gc --auto --quiet` from it directly under receive.autogc (default
	// true), which maintenance.auto does not gate and the scrubbed file
	// transport's GIT_CONFIG_* cannot reach. Off here so only the work
	// repo's own children are judged.
	mustGit(t, bare, "config", "receive.autogc", "false")

	tracePath := filepath.Join(t.TempDir(), "trace2.json")
	traceGit(t, "GIT_TRACE2_EVENT", tracePath)
	if _, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:       repo,
		Branch:        "fishhawk/run-4648/maint",
		CommitMessage: "agent change",
		RemoteURL:     bare,
	}); err != nil {
		t.Fatalf("CommitAndPush: %v", err)
	}
	traceBytes, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var sawCommit bool
	var spawned []string
	for _, line := range strings.Split(strings.TrimSpace(string(traceBytes)), "\n") {
		var evt trace2Event
		if json.Unmarshal([]byte(line), &evt) != nil {
			continue
		}
		if evt.Event == "start" && slices.Contains(evt.Argv, "commit") {
			sawCommit = true
		}
		if evt.Event == "child_start" {
			for _, arg := range evt.Argv {
				if arg == "maintenance" || arg == "gc" {
					spawned = append(spawned, strings.Join(evt.Argv, " "))
				}
			}
		}
	}
	if !sawCommit {
		t.Fatalf("trace2 carries no start record for the commit — trace unexercised:\n%s", traceBytes)
	}
	if len(spawned) > 0 {
		t.Errorf("CommitAndPush spawned auto-maintenance children %q; the maintenance pins did not reach the runner's git", spawned)
	}
}

// TestCommitAndPush_TrackingRefRetriesLockContention pins the ref-lock retry on
// the UpdateTrackingRef `update-ref` (ADR-115 D2, #4648): the tracking ref's
// lockfile is held when the first update-ref is constructed and released
// 300 ms later (past git's own 100 ms lock wait), and CommitAndPush still
// succeeds with the tracking ref at the pushed HEAD after more than one
// attempt. Approval condition C1: the classified child runs under the C locale.
func TestCommitAndPush_TrackingRefRetriesLockContention(t *testing.T) {
	repo := initRepo(t)
	bare := filepath.Join(t.TempDir(), "origin.git")
	mustGit(t, repo, "init", "-q", "--bare", "--initial-branch=main", bare)
	const branch = "fishhawk/run-4648/tracking"
	trackingRef := "refs/remotes/origin/" + branch
	lock := filepath.Join(repo, ".git", filepath.FromSlash(trackingRef)+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "agent.txt"), []byte("agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The seam runs on the calling goroutine (RetryLockContention retries
	// synchronously), so the attempt bookkeeping needs no lock.
	var attempts []*exec.Cmd
	released := make(chan struct{})
	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, name, args...)
		if op := gitOperands(args); len(op) >= 2 && op[0] == "update-ref" && op[1] == trackingRef {
			attempts = append(attempts, c)
			if len(attempts) == 1 {
				go func() {
					time.Sleep(lockRetryTestD(300 * time.Millisecond))
					_ = os.Remove(lock)
					close(released)
				}()
			}
		}
		return c
	}}
	res, err := p.CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:           repo,
		Branch:            branch,
		CommitMessage:     "agent change",
		RemoteURL:         bare,
		UpdateTrackingRef: true,
	})
	if err != nil {
		t.Fatalf("CommitAndPush with a briefly-held tracking-ref lock: %v", err)
	}
	<-released
	if len(attempts) < 2 {
		t.Errorf("update-ref ran %d time(s), want > 1 (the held lock must have been retried)", len(attempts))
	}
	if got := mustGitOut(t, repo, "rev-parse", trackingRef); got != res.HeadSHA {
		t.Errorf("%s = %s, want the pushed HEAD %s", trackingRef, got, res.HeadSHA)
	}
	// cmd.Env is assigned after the seam returns, so it is read from the
	// recorded commands now the call has completed: every classified attempt's
	// EFFECTIVE (last) LC_ALL/LANG must be C (approval condition C1).
	for i, c := range attempts {
		for _, name := range []string{"LC_ALL", "LANG"} {
			if got, _ := lookupEnv(c.Env, name); got != "C" {
				t.Errorf("update-ref attempt %d effective %s = %q, want C", i+1, name, got)
			}
		}
	}
}

// seedOperatorStashEntry puts an operator entry on repo's shared stash stack
// without touching the working tree (a reflog-backed refs/stash at HEAD) and
// returns its SHA.
func seedOperatorStashEntry(t *testing.T, repo string) string {
	t.Helper()
	mustGit(t, repo, "update-ref", "--create-reflog", "-m", "operator wip", "refs/stash", "HEAD")
	return mustGitOut(t, repo, "rev-parse", "refs/stash")
}

// assertOperatorStashUntouched asserts refs/stash still names exactly the
// operator's one entry.
func assertOperatorStashUntouched(t *testing.T, repo, operatorSHA string) {
	t.Helper()
	if got := mustGitOut(t, repo, "rev-parse", "refs/stash"); got != operatorSHA {
		t.Errorf("refs/stash = %s, want the operator's entry %s untouched", got, operatorSHA)
	}
	if n := mustGitOut(t, repo, "rev-list", "--walk-reflogs", "--count", "refs/stash"); n != "1" {
		t.Errorf("stash stack holds %s entries, want exactly the operator's 1", n)
	}
}

// TestCommitAndPush_FetchFailureNamesSnapshot pins #4079 under ADR-115 D2
// (#4648) with a stage SnapshotKey: the base-fetch failure's StashSHA is the
// snapshot retained at refs/fishhawk/stash/<key> (README.md edit in its tree,
// agent.txt in its untracked parent), and an operator entry already on the
// shared stash stack is untouched.
func TestCommitAndPush_FetchFailureNamesSnapshot(t *testing.T) {
	repo, bare, headBefore := baseFetchFailureRepo(t)
	operator := seedOperatorStashEntry(t, repo)
	const base = "fishhawk/run-deadbeef-consolidated"
	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         "fishhawk/run-deadbeef/slice-9",
		CommitMessage:  "slice",
		RemoteURL:      bare,
		FreshFetchBase: base,
		SnapshotKey:    "stage-4648",
	})
	var bfe *BaseFetchError
	if !errors.As(err, &bfe) {
		t.Fatalf("CommitAndPush = %v, want a *BaseFetchError", err)
	}
	if got := mustGitOut(t, repo, "rev-parse", SnapshotRef("stage-4648")); got != bfe.StashSHA {
		t.Errorf("%s = %s, want the named snapshot %s", SnapshotRef("stage-4648"), got, bfe.StashSHA)
	}
	if got := mustGitOut(t, repo, "show", bfe.StashSHA+":README.md"); got != "# the verified slice edit" {
		t.Errorf("snapshot README.md = %q, want the agent edit", got)
	}
	if got := mustGitOut(t, repo, "show", bfe.StashSHA+"^3:agent.txt"); got != "new agent file" {
		t.Errorf("snapshot untracked parent agent.txt = %q, want the agent's new file", got)
	}
	if got := mustGitOut(t, repo, "rev-parse", "HEAD"); got != headBefore {
		t.Errorf("HEAD moved to %s, want %s", got, headBefore)
	}
	assertOperatorStashUntouched(t, repo, operator)
}

// TestCommitAndPush_StashConflictNamesSnapshot pins the conflict half: a
// restore conflict on the FreshFetchBase arm returns a *BaseRebaseConflictError
// whose SnapshotSHA is the commit still at refs/fishhawk/stash/<key> and whose
// Error() names it with the `git stash apply <sha>` recovery, with the
// operator's shared stash entry untouched.
func TestCommitAndPush_StashConflictNamesSnapshot(t *testing.T) {
	repo := initRepo(t)
	bare := filepath.Join(t.TempDir(), "origin.git")
	mustGit(t, repo, "init", "-q", "--bare", "--initial-branch=main", bare)
	mustGit(t, repo, "push", "-q", bare, "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# remote advanced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "commit", "-q", "-am", "advance")
	mustGit(t, repo, "push", "-q", bare, "main")
	mustGit(t, repo, "reset", "-q", "--hard", "HEAD~1")
	operator := seedOperatorStashEntry(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# agent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := (&Pusher{}).CommitAndPush(context.Background(), CommitAndPushArgs{
		RepoDir:        repo,
		Branch:         "fishhawk/run-4648/conflict",
		CommitMessage:  "agent change",
		RemoteURL:      bare,
		FreshFetchBase: "main",
		SnapshotKey:    "stage-conflict",
	})
	var bre *BaseRebaseConflictError
	if !errors.As(err, &bre) {
		t.Fatalf("CommitAndPush = %v, want a *BaseRebaseConflictError", err)
	}
	retained := mustGitOut(t, repo, "rev-parse", SnapshotRef("stage-conflict"))
	if bre.SnapshotSHA != retained {
		t.Errorf("SnapshotSHA = %q, want the retained snapshot %s", bre.SnapshotSHA, retained)
	}
	if want := "edits preserved in snapshot commit " + retained + " (recover with `git stash apply " + retained + "`)"; !strings.Contains(err.Error(), want) {
		t.Errorf("Error() = %q, want it to contain %q", err.Error(), want)
	}
	if got := mustGitOut(t, repo, "show", retained+":README.md"); got != "# agent edit" {
		t.Errorf("retained snapshot README.md = %q, want the agent edit", got)
	}
	assertOperatorStashUntouched(t, repo, operator)
}

// TestBaseRebaseConflictError_NoSnapshotWording pins Error()'s fallback when no
// call site named a snapshot: it never invents a SHA and never points at the
// shared stash stack.
func TestBaseRebaseConflictError_NoSnapshotWording(t *testing.T) {
	msg := (&BaseRebaseConflictError{ConflictPaths: []string{"a.txt"}}).Error()
	if !strings.Contains(msg, "retained snapshot commit") || strings.Contains(msg, "git stash list") || strings.Contains(msg, "git stash apply") {
		t.Errorf("Error() = %q, want the retained-snapshot fallback wording with no stash-stack or apply hint", msg)
	}
}

// TestRestoreAgentEdits_NothingSavedIsNoOp pins restoreAgentEdits' saved=false
// guard: with nothing snapshotted it runs no git at all — never a
// `stash apply` of an empty SHA or of anything on the shared stack.
func TestRestoreAgentEdits_NothingSavedIsNoOp(t *testing.T) {
	spawned := 0
	p := &Pusher{Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		spawned++
		return exec.CommandContext(ctx, name, args...)
	}}
	if err := p.restoreAgentEdits(context.Background(), t.TempDir(), Snapshot{}, false); err != nil {
		t.Errorf("restoreAgentEdits(saved=false) = %v, want nil", err)
	}
	if spawned != 0 {
		t.Errorf("restoreAgentEdits(saved=false) spawned %d git children, want 0", spawned)
	}
}

// TestPerCallSnapshotKey_Unique pins that two calls never share a snapshot
// ref: concurrent CleanDriftPaths / RestoreHeadPreserving / keyless
// CommitAndPush calls in sibling worktrees each get their own key.
func TestPerCallSnapshotKey_Unique(t *testing.T) {
	a, b := perCallSnapshotKey("drift"), perCallSnapshotKey("drift")
	if a == b || !strings.HasPrefix(a, "drift-") || len(a) <= len("drift-") {
		t.Errorf("perCallSnapshotKey = %q, %q; want two distinct drift-<suffix> keys", a, b)
	}
}

// TestRestoreHeadPreserving_CheckoutFailureNamesSnapshot pins the forced-
// checkout failure branch: the preserved operator edit is already saved, so the
// error names the retained snapshot commit and its `git stash apply <sha>`
// recovery, and the ref still holds the edit — operator content is never
// silently destroyed.
func TestRestoreHeadPreserving_CheckoutFailureNamesSnapshot(t *testing.T) {
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# operator edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := RestoreHeadPreserving(context.Background(), repo, "no-such-ref", []string{"README.md"})
	if err == nil {
		t.Fatal("RestoreHeadPreserving(no-such-ref) = nil, want the checkout failure")
	}
	sha := mustGitOut(t, repo, "for-each-ref", "--format=%(objectname)", "refs/fishhawk/stash/")
	if sha == "" || strings.Contains(sha, "\n") {
		t.Fatalf("refs/fishhawk/stash/ = %q, want exactly one retained snapshot", sha)
	}
	if !strings.Contains(err.Error(), "git stash apply "+sha) {
		t.Errorf("err %q does not name the retained snapshot %s with its recovery", err.Error(), sha)
	}
	if got := mustGitOut(t, repo, "show", sha+":README.md"); got != "# operator edit" {
		t.Errorf("snapshot README.md = %q, want the operator edit", got)
	}
}

// TestDriftHelpers_SnapshotFailure pins the snapshot-failure branches of
// CleanDriftPaths and RestoreHeadPreserving: outside a repository the snapshot
// cannot be taken, and each returns its own annotated error rather than
// proceeding to a drop or a forced checkout.
func TestDriftHelpers_SnapshotFailure(t *testing.T) {
	notRepo := t.TempDir()
	if err := CleanDriftPaths(context.Background(), notRepo, []string{"a.txt"}); err == nil || !strings.HasPrefix(err.Error(), "gitops: snapshot drift paths:") {
		t.Errorf("CleanDriftPaths(not a repo) = %v, want the snapshot drift paths error", err)
	}
	if err := RestoreHeadPreserving(context.Background(), notRepo, "main", []string{"a.txt"}); err == nil || !strings.HasPrefix(err.Error(), "gitops: snapshot operator edits:") {
		t.Errorf("RestoreHeadPreserving(not a repo) = %v, want the snapshot operator edits error", err)
	}
}

func gitFixtureScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func traceGit(t *testing.T, key, path string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	gitFixtureScript(t, bin+"/git", fmt.Sprintf("export %s=%q\nexec %q \"$@\"", key, path, git))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestStageScoped_DisablesConfiguredPrograms(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	gitFixtureScript(t, dir+"/watch", `echo called >> "$0.called"; echo token`)
	gitFixtureScript(t, dir+"/post-index-change", `echo called >> "$0.called"`)
	mustGit(t, repo, "config", "core.fsmonitor", dir+"/watch")
	mustGit(t, repo, "config", "core.hooksPath", dir)
	mustGit(t, repo, "status", "--porcelain")
	snapWriteFile(t, repo, "README.md", "changed\n")
	mustGit(t, repo, "add", "README.md")
	for _, name := range []string{"watch", "post-index-change"} {
		if err := os.Remove(dir + "/" + name + ".called"); err != nil {
			t.Fatalf("unprotected %s did not run: %v", name, err)
		}
	}
	snapWriteFile(t, repo, "fresh", "staged content\n")
	if _, err := (&Pusher{}).StageScoped(t.Context(), repo, []string{"fresh"}); err != nil {
		t.Fatal(err)
	}
	if got := mustGitOut(t, repo, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "show", ":fresh"); got != "staged content" {
		t.Fatalf("staged blob=%q", got)
	}
	for _, name := range []string{"watch", "post-index-change"} {
		if _, err := os.Stat(dir + "/" + name + ".called"); !os.IsNotExist(err) {
			t.Errorf("StageScoped ran %s", name)
		}
	}
}

// A stored sign-in for a second host, independent of forge auth.
func installStoredHelper(t *testing.T, repo string) string {
	t.Helper()
	gitNoPromptEnv(t)
	path := t.TempDir() + "/helper"
	gitFixtureScript(t, path, `test "$1" = get
 grep -qx 'host=objects.invalid'
 echo called >> "$0.called"
 printf 'username=stored\npassword=fixture\n'`)
	mustGit(t, repo, "config", "credential.helper", "")
	mustGit(t, repo, "config", "--add", "credential.helper", path)
	return path + ".called"
}

const lookupStored = `result=$(printf 'protocol=https\nhost=objects.invalid\n\n' | git credential fill)
echo "$result" | grep -qx 'password=fixture'
`

func TestCommitAndPush_PrePushUploadsSecondObject(t *testing.T) {
	repo := initRepo(t)
	bare := t.TempDir() + "/origin.git"
	mustGit(t, repo, "init", "--bare", bare)
	snapWriteFile(t, repo, "outside", "independent blob")
	oid := mustGitOut(t, repo, "hash-object", "-w", "outside")
	if err := os.Remove(repo + "/outside"); err != nil {
		t.Fatal(err)
	}
	if exec.Command("git", "-C", bare, "cat-file", "-e", oid).Run() == nil {
		t.Fatal("remote already has blob")
	}
	marker := installStoredHelper(t, repo)
	gitFixtureScript(t, repo+"/.git/hooks/pre-push", lookupStored+fmt.Sprintf(`
test "$GOBIN" = fixture-tools
test "$GOFLAGS" = -trimpath
exec git -c %q push --no-verify %q %s:refs/tags/upload`, urlPushNoTrackingArgs(bare)[1], bare, oid))
	snapWriteFile(t, repo, "agent", "branch content\n")
	res, err := (&Pusher{}).CommitAndPush(t.Context(), CommitAndPushArgs{RepoDir: repo, RemoteURL: bare, Branch: "publish", CommitMessage: "publish", CommitToolchainEnv: []string{"GOBIN=fixture-tools", "GOFLAGS=-trimpath"}})
	if err != nil {
		t.Fatal(err)
	}
	if bareBranchTip(t, bare, "publish") != res.HeadSHA {
		t.Fatal("branch did not land")
	}
	if strings.Contains(mustGitOut(t, bare, "rev-list", "--objects", "publish"), oid) {
		t.Fatal("blob reachable from branch")
	}
	if snapRefSHA(t, bare, "refs/tags/upload") != oid {
		t.Error("published branch missing second ref")
	}
	if out, err := exec.Command("git", "-C", bare, "cat-file", "blob", oid).Output(); err != nil || string(out) != "independent blob" {
		t.Errorf("second blob missing or wrong: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("pre-push did not use stored helper")
	}
}

func TestCheckoutRemoteBranch_RequiredSmudgeUsesHelper(t *testing.T) {
	repo := initRepo(t)
	bare := t.TempDir() + "/origin.git"
	mustGit(t, repo, "init", "--bare", bare)
	mustGit(t, repo, "remote", "add", "origin", bare)
	mustGit(t, repo, "checkout", "-b", "target")
	snapWriteFile(t, repo, ".gitattributes", "object filter=fixture\n")
	snapWriteFile(t, repo, "object", "original\n")
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-m", "filtered file")
	tip := mustGitOut(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "origin", "target")
	mustGit(t, repo, "checkout", "main")
	mustGit(t, repo, "branch", "-D", "target")
	marker := installStoredHelper(t, repo)
	filter := t.TempDir() + "/smudge"
	gitFixtureScript(t, filter, lookupStored+`sed 's/original/materialized/'`)
	mustGit(t, repo, "config", "filter.fixture.smudge", filter)
	mustGit(t, repo, "config", "filter.fixture.clean", "sed s/materialized/original/")
	mustGit(t, repo, "config", "filter.fixture.required", "true")
	if _, err := os.Stat(repo + "/object"); !os.IsNotExist(err) {
		t.Fatal("file already present")
	}
	got, err := CheckoutRemoteBranch(t.Context(), repo, "origin", "target", "", nil)
	if err != nil {
		t.Fatalf("required smudge checkout failed: %v", err)
	}
	if got != tip || mustGitOut(t, repo, "rev-parse", "HEAD") != tip {
		t.Fatal("target tip mismatch")
	}
	check := func() {
		if snapReadFile(t, repo, "object") != "materialized\n" || mustGitOut(t, repo, "show", ":object") != "original" {
			t.Fatal("wrong worktree or indexed bytes")
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal("smudge did not consult the helper")
		}
	}
	check()
	snapWriteFile(t, repo, "object", "dirty\n")
	if err := (&Pusher{}).revertSnapshotted(t.Context(), repo, []string{"object"}); err != nil {
		t.Fatal(err)
	}
	check()
}

// Retain the commands themselves so the assertions see the environment
// assigned after the factory returns, including each refreshed attempt.
func recordRemoteCommands(commands *[]*exec.Cmd) func(context.Context, string, ...string) *exec.Cmd {
	return func(ctx context.Context, name string, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, name, args...)
		switch gitSubcommand(args) {
		case "fetch", "ls-remote", "push":
			*commands = append(*commands, c)
		}
		return c
	}
}

func assertRemotePolicies(t *testing.T, commands []*exec.Cmd, auth bool) {
	t.Helper()
	if len(commands) == 0 {
		t.Fatal("no remote commands recorded")
	}
	for _, c := range commands {
		op := gitSubcommand(c.Args[1:])
		if slices.Contains(c.Args, "credential.helper=") || slices.Contains(c.Args, "core.hooksPath=/dev/null") != (op != "push") || !slices.Contains(c.Args, "commit.gpgsign=false") {
			t.Errorf("wrong policy for %s", op)
		}
		for _, key := range []string{"LC_ALL", "LANG"} {
			if v, _ := lookupEnv(c.Env, key); v != "C" {
				t.Errorf("%s: missing %s=C", op, key)
			}
		}
		hasHeader := false
		for _, e := range c.Env {
			if strings.HasPrefix(e, "GIT_CONFIG_VALUE_") && strings.Contains(e, "=AUTHORIZATION: basic ") {
				hasHeader = true
			}
		}
		if auth != hasHeader {
			t.Errorf("%s: header present=%t, want %t", op, hasHeader, auth)
		}
	}
}
