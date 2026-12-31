package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
)

func signerScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func installTestSigner(t *testing.T, repo, body string) string {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("keygen: %v %s", err, out)
	}
	signerScript(t, dir+"/sign", fmt.Sprintf("dir='%s'\n", dir)+body)
	tgit(t, repo, "config", "gpg.format", "ssh")
	tgit(t, repo, "config", "user.signingkey", key)
	// The program counts only in the operator's own config.
	t.Setenv("GIT_CONFIG_GLOBAL", dir+"/global")
	tgit(t, repo, "config", "--global", "gpg.ssh.program", dir+"/sign")
	tgit(t, repo, "config", "--global", "maintenance.auto", "false") // replaces the suite's global config
	tgit(t, repo, "config", "commit.gpgsign", "true")
	return dir
}

func signerFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSignerProbe_ConfigAndIsolation(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	work := t.TempDir()
	tgit(t, repo, "worktree", "add", "-b", "probe", work)
	tgit(t, repo, "config", "extensions.worktreeConfig", "true")
	dir := installTestSigner(t, repo, `
echo "${UNLISTED_SIGNER_TEST-absent}" >> "$dir/calls"
echo private-signer-diagnostic >&2
if test -e "$dir/refuse"; then exit 1; fi
exec ssh-keygen "$@"`)
	t.Setenv("UNLISTED_SIGNER_TEST", "leaked")
	tgit(t, repo, "config", "--global", "maintenance.auto", "false")
	tgit(t, repo, "config", "--global", "commit.gpgsign", "true")
	tgit(t, repo, "config", "--unset", "commit.gpgsign")
	signerScript(t, repo+"/.git/hooks/pre-commit", "touch '"+dir+"/hook'")
	mustWrite(t, work+"/a.txt", "staged")
	tgit(t, work, "add", "a.txt")
	mustWrite(t, work+"/a.txt", "unstaged")
	mustWrite(t, work+"/new", "untracked")
	cfg := config{workingDir: work, commitAuthorName: "Probe Bot"}
	snapshot := func() []string {
		return []string{
			tgit(t, work, "show-ref"), tgit(t, work, "symbolic-ref", "HEAD"), gitHead(t, work),
			tgit(t, work, "diff", "--cached"), tgit(t, work, "diff"),
			signerFile(t, work+"/new"), signerFile(t, tgit(t, work, "rev-parse", "--absolute-git-dir")+"/index"),
			tgit(t, work, "config", "--show-origin", "--list"), signerFile(t, repo+"/.git/config"), signerFile(t, dir+"/global"),
		}
	}
	check := func(want signerResult, calls string) {
		t.Helper()
		before := snapshot()
		if got := probeSigner(t.Context(), cfg, signerProbeBudget); got != want {
			t.Fatalf("probe result %d, want %d", got, want)
		}
		if !slices.Equal(before, snapshot()) {
			t.Fatal("probe changed refs, HEAD, config, index or files")
		}
		if got := signerFile(t, dir+"/calls"); got != calls {
			t.Fatalf("signer calls and inherited variable = %q, want %q", got, calls)
		}
		if _, err := os.Stat(dir + "/hook"); !os.IsNotExist(err) {
			t.Fatal("pre-commit hook ran")
		}
	}
	check(signerReady, "absent\n")
	objects := strings.Fields(tgit(t, work, "fsck", "--no-progress", "--unreachable"))
	i := slices.Index(objects, "commit")
	if i < 0 {
		t.Fatalf("no signed probe commit: %v", objects)
	}
	raw := tgit(t, work, "cat-file", "-p", objects[i+1])
	if strings.Contains(raw, "\nparent ") || !strings.Contains(raw, "gpgsig -----BEGIN SSH SIGNATURE-----") ||
		!strings.Contains(raw, "author Probe Bot <"+gitops.DefaultAuthorEmail+">") ||
		!strings.Contains(raw, "committer Probe Bot <"+gitops.DefaultAuthorEmail+">") ||
		tgit(t, work, "ls-tree", objects[i+1]) != "" {
		t.Fatalf("unexpected probe commit: %s", raw)
	}
	mustWrite(t, dir+"/refuse", "")
	const twice = "absent\nabsent\n"
	check(signerUnavailable, twice)
	tgit(t, work, "config", "--worktree", "commit.gpgsign", "false")
	check(signerReady, twice)
	tgit(t, work, "config", "--worktree", "--unset", "commit.gpgsign")
	tgit(t, repo, "config", "--global", "--unset", "commit.gpgsign")
	check(signerReady, twice)
	tgit(t, work, "config", "--worktree", "commit.gpgsign", "invalid")
	check(signerUnavailable, twice)
	t.Setenv("GIT_CONFIG_COUNT", "malformed")
	if probeSigner(t.Context(), cfg, signerProbeBudget) != signerUnavailable {
		t.Fatal("invalid Git environment treated as ready")
	}
}

func TestSignerProbe_Hang(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "pipe"} {
		t.Run(mode, func(t *testing.T) {
			repo, _, _ := verifiedTreeRepo(t)
			dir := installTestSigner(t, repo, `
sleep 300 &
echo $! > "$dir/helper"
echo $$ > "$dir/signer"
wait`)
			if mode == "pipe" {
				// Git exits normally with stdout still open in a descendant.
				signerScript(t, dir+"/git", fmt.Sprintf("sleep 300 &\necho $! > '%s/helper'\necho false", dir))
				t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan signerResult, 1)
			budget := scaledD(2 * time.Second)
			if mode != "timeout" {
				budget = signerProbeBudget
			}
			go func() { done <- probeSigner(ctx, config{workingDir: repo}, budget) }()
			end := time.Now().Add(scaledD(4 * time.Second))
			getPID := func(name string) int {
				for time.Now().Before(end) {
					if data, _ := os.ReadFile(dir + "/" + name); strings.Contains(string(data), "\n") {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				return sleeperPid(t, dir+"/"+name)
			}
			pids := []int{getPID("helper")}
			if mode != "pipe" {
				pids = append(pids, getPID("signer"))
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case result := <-done:
				if result != signerTimedOut {
					t.Fatalf("wedged signer returned %d", result)
				}
			case <-time.After(scaledD(4 * time.Second)):
				t.Fatal("probe still blocked")
			}
			if mode == "pipe" {
				return
			}
			for _, pid := range pids {
				for stop := time.Now().Add(scaledD(time.Second)); processAlive(pid) && time.Now().Before(stop); {
					time.Sleep(10 * time.Millisecond)
				}
				if processAlive(pid) {
					t.Fatalf("probe process %d survived into next attempt", pid)
				}
			}
		})
	}
}
