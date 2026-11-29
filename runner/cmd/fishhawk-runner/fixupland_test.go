package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
)

// fixuplandGit runs a git command in dir, failing the test on error.
func fixuplandGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// fixuplandRepo initializes a temp git repo with one commit and returns its
// directory and the initial commit SHA.
func fixuplandRepo(t *testing.T) (dir, initialSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir = t.TempDir()
	fixuplandGit(t, dir, "init", "--initial-branch=main")
	fixuplandGit(t, dir, "config", "user.name", "init")
	fixuplandGit(t, dir, "config", "user.email", "init@example.com")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "add", "-A")
	fixuplandGit(t, dir, "commit", "-m", "initial")
	initialSHA = fixuplandGit(t, dir, "rev-parse", "HEAD")
	return dir, initialSHA
}

// --- gitStashList (real repo) --------------------------------------------

func TestGitStashList_EmptyStashIsEmptySliceNilError(t *testing.T) {
	dir, _ := fixuplandRepo(t)
	got, err := gitStashList(context.Background(), dir)
	if err != nil {
		t.Fatalf("an absent stash ref must NOT error, got: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("empty stash must be an empty slice, got %v", got)
	}
}

// TestGitStashList_UnbornHeadEmptyStashIsNotAnError isolates the empty-list
// guard (#4786): `git log --no-walk` with no revision defaults to HEAD, which on
// an unborn HEAD fails. An empty stash must skip the parent read entirely, so a
// repository with no commit yet still reads as an empty stash with a nil error.
func TestGitStashList_UnbornHeadEmptyStashIsNotAnError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	fixuplandGit(t, dir, "init", "--initial-branch=main")
	got, err := gitStashList(context.Background(), dir)
	if err != nil {
		t.Fatalf("an empty stash on an unborn HEAD must NOT error, got: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("want an empty slice, got %v", got)
	}
}

func TestGitStashList_TwoStashesNewestFirstWithSubjects(t *testing.T) {
	dir, firstHead := fixuplandRepo(t)
	// First stash, made on the initial commit.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edit one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "stash", "push", "-m", "first")
	// A commit between the two stashes, so the two entries' first parents differ
	// and Parent is proven to be the HEAD each entry was made on (#4786).
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("second head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "add", "-A")
	fixuplandGit(t, dir, "commit", "-m", "second head")
	secondHead := fixuplandGit(t, dir, "rev-parse", "HEAD")
	// Second stash, made on the second commit.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edit two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "stash", "push", "-m", "second")

	got, err := gitStashList(context.Background(), dir)
	if err != nil {
		t.Fatalf("gitStashList: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 stash entries, got %d: %v", len(got), got)
	}
	// Newest first.
	if !strings.Contains(got[0].Subject, "second") {
		t.Errorf("newest stash first: got[0].Subject = %q, want it to mention 'second'", got[0].Subject)
	}
	if !strings.Contains(got[1].Subject, "first") {
		t.Errorf("got[1].Subject = %q, want it to mention 'first'", got[1].Subject)
	}
	for i, e := range got {
		if len(e.SHA) != 40 {
			t.Errorf("entry %d SHA %q is not a 40-hex commit sha", i, e.SHA)
		}
	}
	// Parent is the entry's FIRST parent: the HEAD it was stashed on.
	if got[0].Parent != secondHead {
		t.Errorf("got[0].Parent = %q, want the HEAD it was stashed on %q", got[0].Parent, secondHead)
	}
	if got[1].Parent != firstHead {
		t.Errorf("got[1].Parent = %q, want the HEAD it was stashed on %q", got[1].Parent, firstHead)
	}
}

// TestGitStashList_ParentlessEntryHasEmptyParent: a hand-made entry whose commit
// has no parent (a root commit pointed at by refs/stash) is listed with Parent
// "" and a nil error. It is unattributable, not a snapshot failure, so an odd
// pre-existing operator entry never fails the pre-push snapshot closed (#4786).
func TestGitStashList_ParentlessEntryHasEmptyParent(t *testing.T) {
	dir, root := fixuplandRepo(t)
	fixuplandGit(t, dir, "update-ref", "--create-reflog", "-m", "root", "refs/stash", root)

	got, err := gitStashList(context.Background(), dir)
	if err != nil {
		t.Fatalf("a parentless entry must NOT error, got: %v", err)
	}
	if len(got) != 1 || got[0].SHA != root {
		t.Fatalf("want exactly the root-commit entry %s, got %v", root, got)
	}
	if got[0].Parent != "" {
		t.Errorf("a root-commit entry must carry Parent \"\", got %q", got[0].Parent)
	}
}

// TestGitStashList_ParentReadFailureIsAnError: when the batched parent read
// fails, gitStashList returns a wrapped error rather than entries with empty
// parents, the same fail-closed contract as a failed list read (#4786). A PATH
// git wrapper fails only the `git log --no-walk=unsorted` call; the list read
// still runs the real git.
func TestGitStashList_ParentReadFailureIsAnError(t *testing.T) {
	dir, _ := fixuplandRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("stashed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "stash", "push", "-m", "one")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"--no-walk=unsorted\" ]; then echo 'injected parent-read failure' >&2; exit 128; fi\ndone\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := gitStashList(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "gitops: stash parents:") {
		t.Fatalf("a failed parent read must be a wrapped error, got entries=%v err=%v", got, err)
	}
	if got != nil {
		t.Errorf("no entries may be returned on the error path, got %v", got)
	}
}

// --- strandedFixupWork (seamed) — one case per enumerated mode -----------

// withFixupSeams installs canned fixup helper seams, restoring on cleanup.
func withFixupSeams(t *testing.T,
	stash func(context.Context, string) ([]stashEntry, error),
	head func(context.Context, string) (string, error),
) {
	t.Helper()
	origStash, origHead := fixupStashList, fixupLocalHead
	if stash != nil {
		fixupStashList = stash
	}
	if head != nil {
		fixupLocalHead = head
	}
	t.Cleanup(func() {
		fixupStashList, fixupLocalHead = origStash, origHead
	})
}

func TestStrandedFixupWork_NetNewStashOnly(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha00000000000000000000000000000000", Subject: "WIP on fishhawk/run"}}, nil
		},
		func(context.Context, string) (string, error) { return "base", nil },
	)
	reasons, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "stashsha") {
		t.Fatalf("want one reason naming the stash sha, got %v", reasons)
	}
}

func TestStrandedFixupWork_AdvancedHeadOnly(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, nil },
		func(context.Context, string) (string, error) { return "advancedhead", nil },
	)
	reasons, _, err := strandedFixupWork(context.Background(), ".", "basetip", "", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "basetip") || !strings.Contains(reasons[0], "advancedhead") {
		t.Fatalf("want one reason naming expected and actual heads, got %v", reasons)
	}
}

// TestStrandedFixupWork_AllThreeModes drives all THREE surviving probes at once
// and asserts each reason's OWN identifying substring, not just the count
// (#3023). A count-only assertion stays green if a probe is silently dropped
// from strandedFixupWork during a signature change and another probe emits two
// reasons; the per-reason substrings cannot.
func TestStrandedFixupWork_AllThreeModes(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha", Subject: "WIP"}}, nil
		},
		func(context.Context, string) (string, error) { return "advancedhead", nil },
	)
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		return "basetree", nil
	})
	reasons, _, err := strandedFixupWork(context.Background(), ".", "basetip", "", nil, "verifiedtree")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 3 {
		t.Fatalf("want three reasons, got %d: %v", len(reasons), reasons)
	}
	joined := strings.Join(reasons, "\n")
	// Probe 1: the net-new stash sha.
	if !strings.Contains(reasons[0], "stashsha") {
		t.Errorf("probe 1 reason must name the stash sha, got %q (all: %s)", reasons[0], joined)
	}
	// Probe 2: BOTH heads.
	if !strings.Contains(reasons[1], "basetip") || !strings.Contains(reasons[1], "advancedhead") {
		t.Errorf("probe 2 reason must name expected and actual heads, got %q (all: %s)", reasons[1], joined)
	}
	// Probe 3: BOTH tree hashes.
	if !strings.Contains(reasons[2], "verifiedtree") || !strings.Contains(reasons[2], "basetree") {
		t.Errorf("probe 3 reason must name the certified and base trees, got %q (all: %s)", reasons[2], joined)
	}
}

func TestStrandedFixupWork_CleanReportsNothing(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, nil },
		func(context.Context, string) (string, error) { return "base", nil },
	)
	reasons, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("a clean pass must report no reasons, got %v", reasons)
	}
}

func TestStrandedFixupWork_ProbeErrorPropagates(t *testing.T) {
	sentinel := errors.New("boom")
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, sentinel },
		func(context.Context, string) (string, error) { return "base", nil },
	)
	_, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "")
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("want the probe error propagated, got %v", err)
	}
}

// --- probe 1 lineage attribution on the shared stash stack (#4786) --------

// stashWorktreeFixture is the #4786 shared-stash fixture, in REAL git: a main
// worktree on C1; linked worktree A (this fix-up pass's checkout) on its own
// branch at C2, a child of C1; and linked worktree B (a sibling run) on its own
// branch from C1 at C3. All three share one refs/stash through $GIT_COMMON_DIR.
type stashWorktreeFixture struct {
	main, a, b string
	c1, c2, c3 string
}

func newStashWorktreeFixture(t *testing.T) stashWorktreeFixture {
	t.Helper()
	var f stashWorktreeFixture
	f.main, f.c1 = fixuplandRepo(t)
	root := t.TempDir()
	f.a, f.b = filepath.Join(root, "a"), filepath.Join(root, "b")
	commitIn := func(dir, file string) string {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fixuplandGit(t, dir, "add", "-A")
		fixuplandGit(t, dir, "commit", "-m", file)
		return fixuplandGit(t, dir, "rev-parse", "HEAD")
	}
	fixuplandGit(t, f.main, "worktree", "add", "-b", "pass-a", f.a, f.c1)
	f.c2 = commitIn(f.a, "pass-a.txt")
	fixuplandGit(t, f.main, "worktree", "add", "-b", "sibling-b", f.b, f.c1)
	f.c3 = commitIn(f.b, "sibling-b.txt")
	return f
}

// stashIn edits the shared tracked file a.txt in dir, stashes it and returns
// the new entry's SHA.
func (f stashWorktreeFixture) stashIn(t *testing.T, dir, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(msg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "stash", "push", "-m", msg)
	return fixuplandGit(t, dir, "rev-parse", "refs/stash")
}

// assertShared asserts the fixture is not vacuous: A's `git stash list` lists
// every entry in want, wherever it was made (the stack really is shared), and
// each entry's first parent is the HEAD it was made on.
func (f stashWorktreeFixture) assertShared(t *testing.T, want map[string]string) {
	t.Helper()
	listed := fixuplandGit(t, f.a, "stash", "list", "--format=%H")
	for sha, parent := range want {
		if !strings.Contains(listed, sha) {
			t.Fatalf("setup: A's stash list must show entry %s made in another worktree (shared refs/stash), got:\n%s", sha, listed)
		}
		if got := fixuplandGit(t, f.a, "rev-parse", sha+"^1"); got != parent {
			t.Fatalf("setup: entry %s first parent = %s, want the HEAD it was made on %s", sha, got, parent)
		}
	}
}

func foreignSHAs(foreign []foreignStashEntry) map[string]foreignStashEntry {
	m := make(map[string]foreignStashEntry, len(foreign))
	for _, e := range foreign {
		m[e.SHA] = e
	}
	return m
}

// TestStrandedFixupWork_SiblingWorktreeStashIgnored decides #4786 AC2: stashes
// made in a sibling run's worktree (parent C3, its own branch) and in the main
// worktree (parent C1, an ANCESTOR of the PR branch) during A's pass are both
// net-new on the shared stack, yet neither strands A. Both are returned as
// foreign, naming their parents and A's anchor. Real, unseamed probes.
func TestStrandedFixupWork_SiblingWorktreeStashIgnored(t *testing.T) {
	f := newStashWorktreeFixture(t)
	ctx := context.Background()
	pre, err := gitStashList(ctx, f.a)
	if err != nil || len(pre) != 0 {
		t.Fatalf("setup: pre-pass snapshot = %v, %v; want empty", pre, err)
	}
	sB := f.stashIn(t, f.b, "sibling-b-stash")
	sMain := f.stashIn(t, f.main, "main-checkout-stash")
	f.assertShared(t, map[string]string{sB: f.c3, sMain: f.c1})

	reasons, foreign, err := strandedFixupWork(ctx, f.a, f.c2, f.c2, pre, "")
	if err != nil {
		t.Fatalf("strandedFixupWork: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("stashes made in other worktrees must not strand this pass, got %d reasons: %v", len(reasons), reasons)
	}
	got := foreignSHAs(foreign)
	if len(got) != 2 || got[sB].Parent != f.c3 || got[sMain].Parent != f.c1 {
		t.Fatalf("want both foreign entries with their parents (B %s on %s, main %s on %s), got %+v", sB, f.c3, sMain, f.c1, foreign)
	}
	for _, e := range foreign {
		if !slices.Equal(e.Anchors, []string{f.c2}) {
			t.Errorf("foreign entry %s anchors = %v, want [%s]", e.SHA, e.Anchors, f.c2)
		}
	}
}

// TestStrandedFixupWork_OwnWorktreeStashStillStrands: the same fixture plus a
// stash made in A itself (parent C2, the checkout tip). Exactly one reason fires
// and it names A's stash, never B's or the main worktree's.
func TestStrandedFixupWork_OwnWorktreeStashStillStrands(t *testing.T) {
	f := newStashWorktreeFixture(t)
	ctx := context.Background()
	pre, err := gitStashList(ctx, f.a)
	if err != nil || len(pre) != 0 {
		t.Fatalf("setup: pre-pass snapshot = %v, %v; want empty", pre, err)
	}
	sB := f.stashIn(t, f.b, "sibling-b-stash")
	sMain := f.stashIn(t, f.main, "main-checkout-stash")
	sA := f.stashIn(t, f.a, "own-pass-stash")
	f.assertShared(t, map[string]string{sB: f.c3, sMain: f.c1, sA: f.c2})

	reasons, foreign, err := strandedFixupWork(ctx, f.a, f.c2, f.c2, pre, "")
	if err != nil {
		t.Fatalf("strandedFixupWork: %v", err)
	}
	if len(reasons) != 1 {
		t.Fatalf("want exactly one reason (A's own stash), got %d: %v", len(reasons), reasons)
	}
	if !strings.Contains(reasons[0], sA) || !strings.Contains(reasons[0], f.c2) {
		t.Errorf("the reason must name A's stash %s and its parent %s, got %q", sA, f.c2, reasons[0])
	}
	if strings.Contains(reasons[0], sB) || strings.Contains(reasons[0], sMain) {
		t.Errorf("the reason must not name B's %s or main's %s stash, got %q", sB, sMain, reasons[0])
	}
	if got := foreignSHAs(foreign); len(got) != 2 || got[sA].SHA != "" {
		t.Errorf("want B's and main's entries foreign and A's not, got %+v", foreign)
	}
}

// TestStrandedFixupWork_BaseTipOffCheckoutLineageIsNotAnAnchor pins approval
// condition RR1: the post-agent base tip is an anchor only when it descends
// from the checkout tip. The agent ran `git reset --hard` onto C1 (the
// `git reset --hard origin/main` shape), so the base tip read after it is C1,
// which is NOT a descendant of the checkout tip C2. A stash whose parent EQUALS
// that base tip, made in A after the reset, and the main worktree's stash on C1
// are both foreign: the checkout tip is the sole anchor. An unconditional base
// anchor would attribute every main-checkout stash to this pass.
func TestStrandedFixupWork_BaseTipOffCheckoutLineageIsNotAnAnchor(t *testing.T) {
	f := newStashWorktreeFixture(t)
	ctx := context.Background()
	pre, err := gitStashList(ctx, f.a)
	if err != nil || len(pre) != 0 {
		t.Fatalf("setup: pre-pass snapshot = %v, %v; want empty", pre, err)
	}
	fixuplandGit(t, f.a, "reset", "--hard", f.c1)
	baseTip := fixuplandGit(t, f.a, "rev-parse", "HEAD")
	if baseTip != f.c1 {
		t.Fatalf("setup: base tip after the reset = %s, want C1 %s", baseTip, f.c1)
	}
	if err := exec.Command("git", "-C", f.a, "merge-base", "--is-ancestor", f.c2, baseTip).Run(); err == nil {
		t.Fatalf("setup: base tip %s must NOT descend from the checkout tip %s", baseTip, f.c2)
	}
	sA := f.stashIn(t, f.a, "after-reset-stash")
	sMain := f.stashIn(t, f.main, "main-checkout-stash")
	f.assertShared(t, map[string]string{sA: baseTip, sMain: f.c1})

	reasons, foreign, err := strandedFixupWork(ctx, f.a, baseTip, f.c2, pre, "")
	if err != nil {
		t.Fatalf("strandedFixupWork: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("an off-lineage base tip must not be an anchor: a stash whose parent equals it is not attributed, got %v", reasons)
	}
	got := foreignSHAs(foreign)
	if len(got) != 2 || got[sA].Parent != baseTip || got[sMain].Parent != f.c1 {
		t.Fatalf("want both entries foreign, got %+v", foreign)
	}
	if !slices.Equal(got[sA].Anchors, []string{f.c2}) {
		t.Errorf("the checkout tip must be the sole anchor, got %v", got[sA].Anchors)
	}
}

// withRecordingAncestry installs a fixupIsAncestor fake that records every
// (ancestor, descendant) pair and answers through fn.
func withRecordingAncestry(t *testing.T, fn func(ancestor, descendant string) (bool, error)) *[][2]string {
	t.Helper()
	var calls [][2]string
	withStrandedAncestry(t, func(_ context.Context, _, ancestor, descendant string) (bool, error) {
		calls = append(calls, [2]string{ancestor, descendant})
		return fn(ancestor, descendant)
	})
	return &calls
}

// TestStrandedFixupWork_NoAnchorsAttributesEveryNetNewEntry: with neither a
// base tip nor a checkout tip there is no lineage to attribute against, so a
// net-new entry WITH a parent still strands the pass (the pre-#4786
// conservative behaviour) and the ancestry probe is never called.
func TestStrandedFixupWork_NoAnchorsAttributesEveryNetNewEntry(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha", Subject: "WIP", Parent: "stashparent"}}, nil
		},
		func(context.Context, string) (string, error) { return "", nil },
	)
	calls := withRecordingAncestry(t, func(string, string) (bool, error) { return false, nil })
	reasons, foreign, err := strandedFixupWork(context.Background(), ".", "", "", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "stashsha") || !strings.Contains(reasons[0], "stashparent") {
		t.Fatalf("with no anchor the entry must strand the pass, got reasons=%v foreign=%+v", reasons, foreign)
	}
	if len(*calls) != 0 {
		t.Errorf("no anchor means no ancestry probe, got calls %v", *calls)
	}
}

// TestStrandedFixupWork_ParentlessNetNewEntryStillStrands: an entry with no
// first parent is unattributable and still strands the pass, and the ancestry
// probe is never called with an empty parent. An owned entry WITH a parent is
// listed first so the anchors are resolved before the parentless entry is
// judged: the no-parent arm is then the only thing keeping it owned.
func TestStrandedFixupWork_ParentlessNetNewEntryStillStrands(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{
				{SHA: "ownedsha", Subject: "WIP", Parent: "ownedparent"},
				{SHA: "parentlesssha", Subject: "odd"},
			}, nil
		},
		func(context.Context, string) (string, error) { return "tip", nil },
	)
	calls := withRecordingAncestry(t, func(_, descendant string) (bool, error) {
		return descendant == "ownedparent", nil
	})
	reasons, _, err := strandedFixupWork(context.Background(), ".", "tip", "tip", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 2 || !strings.Contains(reasons[1], "parentlesssha") {
		t.Fatalf("the parentless entry must strand the pass, got %v", reasons)
	}
	for _, c := range *calls {
		if c[1] == "" {
			t.Errorf("the ancestry probe must never be called with an empty parent, got calls %v", *calls)
		}
	}
}

// TestStrandedFixupWork_StashOwnershipProbeErrorFailsClosed: an ownership
// ancestry-probe failure returns a non-nil error (category C at the caller) and
// no reasons, never a silent clean verdict.
func TestStrandedFixupWork_StashOwnershipProbeErrorFailsClosed(t *testing.T) {
	sentinel := errors.New("merge-base: bad object")
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha", Subject: "WIP", Parent: "stashparent"}}, nil
		},
		func(context.Context, string) (string, error) { return "tip", nil },
	)
	withRecordingAncestry(t, func(string, string) (bool, error) { return false, sentinel })
	reasons, foreign, err := strandedFixupWork(context.Background(), ".", "tip", "tip", nil, "")
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "stash ownership probe:") || !strings.Contains(err.Error(), "stashsha") {
		t.Fatalf("want the ownership probe error wrapped and naming the stash, got reasons=%v foreign=%+v err=%v", reasons, foreign, err)
	}
	if reasons != nil || foreign != nil {
		t.Errorf("no verdict may be returned on the fail-closed path, got reasons=%v foreign=%+v", reasons, foreign)
	}
}

// TestStrandedFixupWork_AnchorProbeErrorFailsClosed: when the base tip differs
// from the checkout tip, the RR1 descent probe decides whether the base tip is
// an anchor; its failure fails CLOSED too.
func TestStrandedFixupWork_AnchorProbeErrorFailsClosed(t *testing.T) {
	sentinel := errors.New("merge-base: bad object")
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha", Subject: "WIP", Parent: "stashparent"}}, nil
		},
		func(context.Context, string) (string, error) { return "posttip", nil },
	)
	withRecordingAncestry(t, func(ancestor, descendant string) (bool, error) {
		if ancestor == "checkouttip" && descendant == "posttip" {
			return false, sentinel
		}
		return true, nil
	})
	reasons, _, err := strandedFixupWork(context.Background(), ".", "posttip", "checkouttip", nil, "")
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "stash anchor probe:") {
		t.Fatalf("want the anchor probe error wrapped, got reasons=%v err=%v", reasons, err)
	}
}

// TestStrandedFixupWork_BaseTipDescendingFromCheckoutTipIsAnAnchor pins the
// RR1 inclusion arm: a base tip that descends from the checkout tip is an
// anchor. In real git this arm never changes a verdict, because ancestry is
// transitive (a parent that descends from such a base tip also descends from
// the checkout tip). The fake is deliberately non-transitive so the inclusion
// is the only thing that makes the entry owned.
func TestStrandedFixupWork_BaseTipDescendingFromCheckoutTipIsAnAnchor(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) {
			return []stashEntry{{SHA: "stashsha", Subject: "WIP", Parent: "stashparent"}}, nil
		},
		func(context.Context, string) (string, error) { return "posttip", nil },
	)
	withRecordingAncestry(t, func(ancestor, descendant string) (bool, error) {
		return (ancestor == "checkouttip" && descendant == "posttip") ||
			(ancestor == "posttip" && descendant == "stashparent"), nil
	})
	reasons, foreign, err := strandedFixupWork(context.Background(), ".", "posttip", "checkouttip", nil, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "stashsha") {
		t.Fatalf("a base tip in the checkout lineage must be an anchor, got reasons=%v foreign=%+v", reasons, foreign)
	}
}

// TestStrandedFixupWork_NoNetNewEntryRunsNoAnchorProbe: the anchors resolve
// lazily, so a pass with no net-new stash never runs the descent probe and an
// ancestry fault cannot fail a clean pass closed.
func TestStrandedFixupWork_NoNetNewEntryRunsNoAnchorProbe(t *testing.T) {
	pre := []stashEntry{{SHA: "operatorsha", Subject: "operator", Parent: "operatorparent"}}
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return pre, nil },
		func(context.Context, string) (string, error) { return "posttip", nil },
	)
	calls := withRecordingAncestry(t, func(string, string) (bool, error) {
		return false, errors.New("must not be called")
	})
	reasons, foreign, err := strandedFixupWork(context.Background(), ".", "posttip", "checkouttip", pre, "")
	if err != nil || len(reasons) != 0 || len(foreign) != 0 {
		t.Fatalf("a pass with no net-new stash is clean, got reasons=%v foreign=%+v err=%v", reasons, foreign, err)
	}
	if len(*calls) != 0 {
		t.Errorf("no net-new entry means no ancestry probe, got calls %v", *calls)
	}
}

// --- verifiedFixupWorkStranded (probe 3, #3022) --------------------------

// withFixupBaseTree swaps the probe-3 base-tree seam, restoring on cleanup.
func withFixupBaseTree(t *testing.T, fn func(context.Context, string, string) (string, error)) {
	t.Helper()
	orig := fixupBaseTreeOf
	fixupBaseTreeOf = fn
	t.Cleanup(func() { fixupBaseTreeOf = orig })
}

// TestVerifiedFixupWorkStranded_CommitResetNoStashNoChanges reproduces the
// #3022 incident shape BY CONSTRUCTION in a REAL temp repo: on the base tip,
// write an edit, `git add`, `git commit` (the throwaway shape), capture that
// commit's tree, then `git reset --hard` back to the base tip so NO stash
// exists and HEAD equals the base tip. The verify gate's certified tree
// (the captured commit tree) then differs from the base tip's tree, so the
// probe must fire naming both tree hashes.
func TestVerifiedFixupWorkStranded_CommitResetNoStashNoChanges(t *testing.T) {
	dir, baseTip := fixuplandRepo(t)
	baseTree := fixuplandGit(t, dir, "rev-parse", baseTip+"^{tree}")

	// The pass: commit in-scope work, capture its tree, then hard-reset it away.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("verified fix work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "add", "-A")
	fixuplandGit(t, dir, "commit", "-m", "fishhawk verify wip")
	verifiedTree := fixuplandGit(t, dir, "rev-parse", "HEAD^{tree}")
	fixuplandGit(t, dir, "reset", "--hard", baseTip)

	// Positively assert the incident shape: HEAD at the base tip, clean working
	// tree, NO stash — the state probes 1 and 3 read as clean.
	if head := fixuplandGit(t, dir, "rev-parse", "HEAD"); head != baseTip {
		t.Fatalf("setup: HEAD should be the base tip, got %q want %q", head, baseTip)
	}
	if status := fixuplandGit(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("setup: working tree must be clean, got %q", status)
	}
	if stash := fixuplandGit(t, dir, "stash", "list"); stash != "" {
		t.Fatalf("setup: no stash must exist, got %q", stash)
	}
	if verifiedTree == baseTree {
		t.Fatalf("setup: the verified tree must differ from the base tree (got both %q)", baseTree)
	}

	reason, err := verifiedFixupWorkStranded(context.Background(), dir, baseTip, verifiedTree)
	if err != nil {
		t.Fatalf("verifiedFixupWorkStranded: %v", err)
	}
	if reason == "" {
		t.Fatal("probe must fire: verified work is on neither the working tree nor the branch")
	}
	if !strings.Contains(reason, verifiedTree) || !strings.Contains(reason, baseTree) {
		t.Errorf("reason must name both the certified tree and the base tree, got: %q", reason)
	}
}

// TestVerifiedFixupWorkStranded_EmptyWitnessAbstains: an empty verifiedTreeSHA
// (no verify gate ran / nothing staged) returns no reason and no error, and
// never touches the repo.
func TestVerifiedFixupWorkStranded_EmptyWitnessAbstains(t *testing.T) {
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		t.Fatal("base-tree resolve must not be called when the witness is empty")
		return "", nil
	})
	reason, err := verifiedFixupWorkStranded(context.Background(), ".", "basetip", "")
	if err != nil || reason != "" {
		t.Fatalf("empty witness must abstain, got reason=%q err=%v", reason, err)
	}
}

// TestVerifiedFixupWorkStranded_EmptyBaseTipAbstains: no base tip to compare
// against abstains (the fixup_base_tip_unresolved log already records it).
func TestVerifiedFixupWorkStranded_EmptyBaseTipAbstains(t *testing.T) {
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		t.Fatal("base-tree resolve must not be called when the base tip is empty")
		return "", nil
	})
	reason, err := verifiedFixupWorkStranded(context.Background(), ".", "", "verifiedtree")
	if err != nil || reason != "" {
		t.Fatalf("empty base tip must abstain, got reason=%q err=%v", reason, err)
	}
}

// TestVerifiedFixupWorkStranded_TreeEqualsBaseIsClean: the certified tree is
// byte-identical to the base tip's tree, so the pass produced no in-scope work
// and the probe abstains.
func TestVerifiedFixupWorkStranded_TreeEqualsBaseIsClean(t *testing.T) {
	dir, baseTip := fixuplandRepo(t)
	baseTree := fixuplandGit(t, dir, "rev-parse", baseTip+"^{tree}")
	reason, err := verifiedFixupWorkStranded(context.Background(), dir, baseTip, baseTree)
	if err != nil {
		t.Fatalf("verifiedFixupWorkStranded: %v", err)
	}
	if reason != "" {
		t.Errorf("a tree equal to the base tree must abstain, got: %q", reason)
	}
}

// TestVerifiedFixupWorkStranded_BaseTreeResolveErrorFailsClosed: an unresolvable
// base tree FAILS CLOSED with the error propagated, never a silent clean verdict.
func TestVerifiedFixupWorkStranded_BaseTreeResolveErrorFailsClosed(t *testing.T) {
	sentinel := errors.New("rev-parse: bad object")
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		return "", sentinel
	})
	reason, err := verifiedFixupWorkStranded(context.Background(), ".", "basetip", "verifiedtree")
	if !errors.Is(err, sentinel) {
		t.Fatalf("a base-tree resolve failure must propagate (never a clean verdict), got reason=%q err=%v", reason, err)
	}
	if reason != "" {
		t.Errorf("no reason must be returned on the fail-closed path, got: %q", reason)
	}
}

// TestStrandedFixupWork_VerifiedTreeStrandedOnly proves probe 3 fires
// INDEPENDENTLY of probes 1-2: a clean stash and HEAD with a certified tree
// that differs from the base tree yields exactly ONE reason.
func TestStrandedFixupWork_VerifiedTreeStrandedOnly(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, nil },
		func(context.Context, string) (string, error) { return "base", nil },
	)
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		return "basetree", nil
	})
	reasons, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "verifiedtree")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "verifiedtree") || !strings.Contains(reasons[0], "basetree") {
		t.Fatalf("want exactly one probe-3 reason naming both trees, got %v", reasons)
	}
}

// TestStrandedFixupWork_VerifiedTreeEqualsBaseReportsNothing: the clean path
// with a base-EQUAL certified tree still reports zero reasons.
func TestStrandedFixupWork_VerifiedTreeEqualsBaseReportsNothing(t *testing.T) {
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, nil },
		func(context.Context, string) (string, error) { return "base", nil },
	)
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		return "basetree", nil
	})
	reasons, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "basetree")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("a base-equal certified tree must report no reasons, got %v", reasons)
	}
}

// TestStrandedFixupWork_VerifiedTreeProbeErrorPropagates is the probe-3 analogue
// of TestStrandedFixupWork_ProbeErrorPropagates (#3022 review, untested-path): a
// fixupBaseTreeOf seam failure must propagate THROUGH strandedFixupWork wrapped
// as "verified-tree probe:", so the category-C fail-closed path is pinned at the
// call-site boundary (not only at the helper level in
// TestVerifiedFixupWorkStranded_BaseTreeResolveErrorFailsClosed). Probes 1-2 read
// clean and the witness/base-tip are non-empty, so probe 3 is the sole error
// source.
func TestStrandedFixupWork_VerifiedTreeProbeErrorPropagates(t *testing.T) {
	sentinel := errors.New("rev-parse: bad object")
	withFixupSeams(t,
		func(context.Context, string) ([]stashEntry, error) { return nil, nil },
		func(context.Context, string) (string, error) { return "base", nil },
	)
	withFixupBaseTree(t, func(context.Context, string, string) (string, error) {
		return "", sentinel
	})
	_, _, err := strandedFixupWork(context.Background(), ".", "base", "", nil, "verifiedtree")
	if err == nil || !errors.Is(err, sentinel) {
		t.Fatalf("want the probe-3 error propagated from the call site, got %v", err)
	}
	if !strings.Contains(err.Error(), "verified-tree probe:") {
		t.Errorf("want the caller's verified-tree probe wrap, got %v", err)
	}
}

// --- the removed #2884 reflog probe: residual + coverage (#3023) ----------

// TestStrandedFixupWork_DanglingCommitResidual pins what the tree ACTUALLY
// detects after the inert #2884 reflog provenance probe was removed (#3023),
// against the incident's genuine post-unwind state built BY CONSTRUCTION in a
// real repo — the honest replacement for the deleted
// TestReflogStrandedCommits_DanglingVerifyWipCommit, whose name encoded a
// detection claim the runner never made in production.
//
// The state is established POSITIVELY, not assumed. `git reset --soft` alone
// does NOT reproduce it: it moves HEAD but leaves the index and working tree
// still holding the change, which is a DIFFERENT state from the one the gap
// describes. So the fixture soft-resets (the shape gitResetSoftHEAD1 leaves),
// then brings the repo to the genuine no-changes state and asserts every part
// of it — empty `git status --porcelain`, an empty staged diff, an empty
// unstaged diff, HEAD at the base tip, and no stash entry — before any probe is
// called. It also proves the dangling residue really is present: the commit
// object still exists and is NOT an ancestor of the base tip.
//
// The expected outcomes follow from what verifiedFixupWorkStranded actually
// does, which is read from the code and not assumed: it compares the caller's
// verifiedTreeSHA against `git rev-parse <baseTipSHA>^{tree}`. Both sides come
// from the OBJECT GRAPH — it never consults the working tree, the local HEAD or
// the remote tip. Hence:
//
//	(1) with NO verify witness (verifiedTreeSHA == ""), the probe abstains and
//	    the surviving three probes report NOTHING. This is the residual: no
//	    control detects a dangling commit as such, exactly as the file header
//	    and runner/README.md now state. The removed reflog probe would not have
//	    caught it either — its baseline is snapshotted after the gate already
//	    created and unwound this very commit.
//	(2) with the gate's witness present, probe 3 DOES detect this shape and the
//	    gap is closed. The certified tree differs from the base tip's tree, so
//	    exactly one reason fires naming both trees.
func TestStrandedFixupWork_DanglingCommitResidual(t *testing.T) {
	dir, baseTip := fixuplandRepo(t)
	baseTree := fixuplandGit(t, dir, "rev-parse", baseTip+"^{tree}")

	// The pass: commit the work as the verify gate does, capture the tree it
	// would certify, then unwind exactly as gitResetSoftHEAD1 does.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("wip work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, dir, "add", "-A")
	fixuplandGit(t, dir, "commit", "-m", "fishhawk verify wip")
	danglingSHA := fixuplandGit(t, dir, "rev-parse", "HEAD")
	verifiedTree := fixuplandGit(t, dir, "rev-parse", "HEAD^{tree}")
	fixuplandGit(t, dir, "reset", "--soft", baseTip)

	// A soft reset alone leaves the change STAGED — assert that is still true
	// here, so the step below is a real state change and not a no-op.
	if staged := fixuplandGit(t, dir, "diff", "--cached", "--name-only"); staged == "" {
		t.Fatal("setup invariant: reset --soft must leave the change staged; the fixture is not exercising the unwind shape")
	}

	// Now establish the GENUINE no-changes state the gap describes, and assert
	// every part of it before calling any probe.
	fixuplandGit(t, dir, "reset", "--hard", baseTip)
	if head := fixuplandGit(t, dir, "rev-parse", "HEAD"); head != baseTip {
		t.Fatalf("setup: HEAD must be the base tip, got %q want %q", head, baseTip)
	}
	if status := fixuplandGit(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("setup: working tree must be clean, got %q", status)
	}
	if staged := fixuplandGit(t, dir, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("setup: index must be clean, got %q", staged)
	}
	if unstaged := fixuplandGit(t, dir, "diff", "--name-only"); unstaged != "" {
		t.Fatalf("setup: working tree must have no unstaged change, got %q", unstaged)
	}
	if stash := fixuplandGit(t, dir, "stash", "list"); stash != "" {
		t.Fatalf("setup: no stash entry must exist, got %q", stash)
	}
	// The dangling residue really is present: the object survives and is on no
	// branch (not an ancestor of the base tip).
	if typ := fixuplandGit(t, dir, "cat-file", "-t", danglingSHA); typ != "commit" {
		t.Fatalf("setup: the dangling commit object must still exist, cat-file -t = %q", typ)
	}
	anc := exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", danglingSHA, baseTip)
	if err := anc.Run(); err == nil {
		t.Fatalf("setup: %s must NOT be reachable from the base tip, or it is not dangling", danglingSHA)
	}
	if verifiedTree == baseTree {
		t.Fatalf("setup: the certified tree must differ from the base tree (got both %q)", baseTree)
	}

	// (1) The residual. Real (unseamed) probes against the real repo, with NO
	// verify witness: nothing detects the dangling commit.
	reasons, _, err := strandedFixupWork(context.Background(), dir, baseTip, "", nil, "")
	if err != nil {
		t.Fatalf("strandedFixupWork: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("documented residual: with no verify witness NO probe detects a dangling commit, got %v", reasons)
	}

	// (2) The gap is closed when the gate's witness exists: probe 3 fires.
	reasons, _, err = strandedFixupWork(context.Background(), dir, baseTip, "", nil, verifiedTree)
	if err != nil {
		t.Fatalf("strandedFixupWork (with witness): %v", err)
	}
	if len(reasons) != 1 {
		t.Fatalf("want exactly one probe-3 reason, got %d: %v", len(reasons), reasons)
	}
	if !strings.Contains(reasons[0], verifiedTree) || !strings.Contains(reasons[0], baseTree) {
		t.Errorf("probe 3 reason must name the certified tree and the base tree, got: %q", reasons[0])
	}
}

// TestStrandedFixupWork_MovedBelowCheckoutTipStashResidual pins probe 1's
// UNDER-attribution residual (#4786, approval condition RR2), in the style of
// TestStrandedFixupWork_DanglingCommitResidual. The agent does in-scope work on
// the checkout tip C2 (the verify gate certifies its tree), then moves HEAD
// BELOW the checkout tip (`git checkout --detach` onto C1, the same shape as
// `git reset --hard origin/main`) and stashes the work there. The entry's first
// parent C1 descends from no anchor, so probe 1 reports it as foreign, never as
// this pass's. Hence:
//
//	(1) with NO verify witness (no verify command, or out-of-scope work), the
//	    pass reports NOTHING. This is the residual: the stash is logged as
//	    fixup_stash_foreign_ignored and the work is not caught.
//	(2) with the gate's witness, probe 3 fires: the certified tree differs from
//	    the base tip's tree, so exactly one reason names both trees.
func TestStrandedFixupWork_MovedBelowCheckoutTipStashResidual(t *testing.T) {
	f := newStashWorktreeFixture(t)
	ctx := context.Background()
	pre, err := gitStashList(ctx, f.a)
	if err != nil || len(pre) != 0 {
		t.Fatalf("setup: pre-pass snapshot = %v, %v; want empty", pre, err)
	}
	// The pass's work on the checkout tip, and the tree the gate would certify.
	if err := os.WriteFile(filepath.Join(f.a, "a.txt"), []byte("in-scope fix work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixuplandGit(t, f.a, "add", "a.txt")
	verifiedTree := fixuplandGit(t, f.a, "write-tree")
	// Move HEAD below the checkout tip, carrying the work, then stash it there.
	fixuplandGit(t, f.a, "checkout", "--detach", f.c1)
	fixuplandGit(t, f.a, "stash", "push", "-m", "agent-work-below-tip")
	agentStash := fixuplandGit(t, f.a, "rev-parse", "refs/stash")
	baseTip := fixuplandGit(t, f.a, "rev-parse", "HEAD")
	baseTree := fixuplandGit(t, f.a, "rev-parse", baseTip+"^{tree}")
	f.assertShared(t, map[string]string{agentStash: f.c1})
	if baseTip != f.c1 {
		t.Fatalf("setup: base tip = %s, want C1 %s", baseTip, f.c1)
	}
	if status := fixuplandGit(t, f.a, "status", "--porcelain"); status != "" {
		t.Fatalf("setup: the work must be on the stash only, status = %q", status)
	}
	if verifiedTree == baseTree {
		t.Fatalf("setup: the certified tree must differ from the base tree (got both %q)", baseTree)
	}

	// (1) The residual: no verify witness, nothing detects the stashed work.
	reasons, foreign, err := strandedFixupWork(ctx, f.a, baseTip, f.c2, pre, "")
	if err != nil {
		t.Fatalf("strandedFixupWork: %v", err)
	}
	if len(reasons) != 0 {
		t.Fatalf("documented residual: with no verify witness a stash made below the checkout tip is not caught, got %v", reasons)
	}
	if len(foreign) != 1 || foreign[0].SHA != agentStash || foreign[0].Parent != f.c1 {
		t.Fatalf("the agent's stash must be reported as foreign (logged, not silently dropped), got %+v", foreign)
	}

	// (2) With the gate's witness, probe 3 catches the work.
	reasons, _, err = strandedFixupWork(ctx, f.a, baseTip, f.c2, pre, verifiedTree)
	if err != nil {
		t.Fatalf("strandedFixupWork (with witness): %v", err)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], verifiedTree) || !strings.Contains(reasons[0], baseTree) {
		t.Fatalf("want exactly one probe-3 reason naming the certified and base trees, got %v", reasons)
	}
}

// --- verifyFixupPushLanded (seamed) — error IDENTITY per mode -------------

func withFixupRemoteTip(t *testing.T, fn func(context.Context, string, string, string, string) (string, error)) {
	t.Helper()
	orig := fixupRemoteBranchTip
	fixupRemoteBranchTip = fn
	t.Cleanup(func() { fixupRemoteBranchTip = orig })
}

func TestVerifyFixupPushLanded_Match(t *testing.T) {
	withFixupRemoteTip(t, func(context.Context, string, string, string, string) (string, error) {
		return "pushed-head", nil
	})
	if err := verifyFixupPushLanded(context.Background(), ".", "https://x/y", "br", "tok", "pushed-head"); err != nil {
		t.Fatalf("a matching remote tip must land, got: %v", err)
	}
}

func TestVerifyFixupPushLanded_Mismatch(t *testing.T) {
	withFixupRemoteTip(t, func(context.Context, string, string, string, string) (string, error) {
		return "some-other-head", nil
	})
	err := verifyFixupPushLanded(context.Background(), ".", "https://x/y", "br", "tok", "pushed-head")
	if !errors.Is(err, gitops.ErrFixupPushNotLanded) {
		t.Fatalf("a mismatching tip must be ErrFixupPushNotLanded, got: %v", err)
	}
	if !strings.Contains(err.Error(), "pushed-head") || !strings.Contains(err.Error(), "some-other-head") {
		t.Errorf("error must name both heads, got: %v", err)
	}
}

func TestVerifyFixupPushLanded_AbsentBranch(t *testing.T) {
	withFixupRemoteTip(t, func(context.Context, string, string, string, string) (string, error) {
		return "", nil // absent branch: ls-remote exits 0, empty
	})
	err := verifyFixupPushLanded(context.Background(), ".", "https://x/y", "br", "tok", "pushed-head")
	if !errors.Is(err, gitops.ErrFixupPushNotLanded) {
		t.Fatalf("an absent branch must be ErrFixupPushNotLanded, got: %v", err)
	}
	if !strings.Contains(err.Error(), "absent") {
		t.Errorf("error must name the absent tip, got: %v", err)
	}
}

func TestVerifyFixupPushLanded_UnreadableRemoteIsInfra(t *testing.T) {
	withFixupRemoteTip(t, func(context.Context, string, string, string, string) (string, error) {
		return "", errors.New("ls-remote: connection refused")
	})
	err := verifyFixupPushLanded(context.Background(), ".", "https://x/y", "br", "tok", "pushed-head")
	if !errors.Is(err, gitops.ErrVerifyInfraFailure) {
		t.Fatalf("an unreadable remote must be ErrVerifyInfraFailure (category C), got: %v", err)
	}
	if errors.Is(err, gitops.ErrFixupPushNotLanded) {
		t.Fatalf("an infra read failure must NOT be mistaken for a moved branch: %v", err)
	}
}
