package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type signerFixture struct{ dir, repo, ran string }

// program returns a script that only records its name and fails.
func (f signerFixture) program(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+name+" >> '"+f.ran+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f signerFixture) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.ran)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_ = os.Remove(f.ran)
	lines := strings.Fields(string(b))
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), ",")
}

func newSignerFixture(t *testing.T) signerFixture {
	t.Helper()
	isolateProcessGitConfig(t)
	f := signerFixture{dir: t.TempDir(), repo: t.TempDir()}
	f.ran = f.dir + "/ran"
	t.Setenv("GIT_CONFIG_GLOBAL", f.dir+"/global")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", f.dir+"/key").CombinedOutput(); err != nil {
		t.Fatalf("keygen: %v %s", err, out)
	}
	mustGit(t, f.repo, "init", "-q", "-b", "main")
	for _, kv := range [][2]string{{"user.name", "t"}, {"user.email", "t@example.invalid"}, {"maintenance.auto", "false"},
		{"gpg.format", "ssh"}, {"user.signingkey", f.dir + "/key"}} {
		mustGit(t, f.repo, "config", "--global", kv[0], kv[1])
	}
	mustGit(t, f.repo, "commit", "-q", "-S", "--allow-empty", "-m", "signed base")
	mustGit(t, f.repo, "config", "--global", "commit.gpgsign", "true")
	return f
}

// Every way a repository can name a signature program, against both calls that
// sign. Without the pins the planted program runs.
func TestSignerPins_RepositoryProgramNeverRuns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		operator [2]string
		plant    func(*testing.T, signerFixture, string)
	}{
		{"ssh", [2]string{"gpg.ssh.program"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.ssh.program", p)
		}},
		{"openpgp", [2]string{"gpg.program", "openpgp"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.program", p)
		}},
		{"openpgp-alias", [2]string{"gpg.program", "openpgp"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.openpgp.program", p)
		}},
		{"x509", [2]string{"gpg.x509.program", "x509"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.x509.program", p)
		}},
		{"format-switch", [2]string{"gpg.program"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.format", "openpgp")
			mustGit(t, f.repo, "config", "gpg.program", p)
		}},
		{"include", [2]string{"gpg.ssh.program"}, func(t *testing.T, f signerFixture, p string) {
			if err := os.WriteFile(f.repo+"/.git/more", []byte("[gpg \"ssh\"]\n\tprogram = "+p+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			mustGit(t, f.repo, "config", "include.path", "more")
		}},
		{"worktree", [2]string{"gpg.ssh.program"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "extensions.worktreeConfig", "true")
			mustGit(t, f.repo, "config", "--worktree", "gpg.ssh.program", p)
		}},
		{"repository-key", [2]string{"gpg.ssh.program"}, func(t *testing.T, f signerFixture, p string) {
			mustGit(t, f.repo, "config", "gpg.ssh.program", p)
			mustGit(t, f.repo, "config", "user.signingkey", f.repo+"/planted-key")
		}},
	} {
		for _, call := range []struct {
			name   string
			policy CommandPolicy
			args   []string
		}{
			{"probe", SignerProbe, []string{"commit-tree", "-S", "-m", "probe", "HEAD^{tree}"}},
			{"commit", FinalCommit, []string{"commit", "--allow-empty", "-m", "final"}},
		} {
			t.Run(tc.name+"/"+call.name, func(t *testing.T) {
				f := newSignerFixture(t)
				mustGit(t, f.repo, "config", "--global", tc.operator[0], f.program(t, "operator"))
				if tc.operator[1] != "" {
					mustGit(t, f.repo, "config", "--global", "gpg.format", tc.operator[1])
				}
				tc.plant(t, f, f.program(t, "planted"))
				if err := exec.Command("git", append([]string{"-C", f.repo}, call.args...)...).Run(); err == nil {
					t.Fatal("fixture signed")
				}
				if got := f.calls(t); got != "planted" {
					t.Fatalf("fixture ran %q, want the planted program", got)
				}
				if err := NewCommand(t.Context(), CommandOptions{Dir: f.repo, Policy: call.policy}, call.args...).Run(); err == nil {
					t.Fatal("signed with a failing program")
				}
				if got := f.calls(t); got != "operator" {
					t.Fatalf("ran %q, want only the operator's program", got)
				}
			})
		}
	}
}

func TestSignerPins_KeyCommand(t *testing.T) {
	f := newSignerFixture(t)
	mustGit(t, f.repo, "config", "--global", "--unset", "user.signingkey")
	mustGit(t, f.repo, "config", "gpg.ssh.defaultKeyCommand", f.program(t, "planted"))
	args := []string{"commit", "--allow-empty", "-m", "x"}
	_ = exec.Command("git", append([]string{"-C", f.repo}, args...)...).Run()
	if got := f.calls(t); got != "planted" {
		t.Fatalf("fixture ran %q", got)
	}
	if err := NewCommand(t.Context(), CommandOptions{Dir: f.repo, Policy: FinalCommit}, args...).Run(); err == nil {
		t.Fatal("committed without a key")
	}
	if got := f.calls(t); got != "" {
		t.Fatalf("ran %q", got)
	}
}

func TestSignerPins_TrustedSources(t *testing.T) {
	f := newSignerFixture(t)
	pins := func(args ...string) ([]string, []string) {
		t.Helper()
		got, ignored, err := signerPins(t.Context(), CommandOptions{Dir: f.repo}, args)
		if err != nil {
			t.Fatal(err)
		}
		return got, ignored
	}
	want := func(program string, got []string) {
		t.Helper()
		if !slices.Equal(got, []string{"-c", "gpg.program=" + program, "-c", "gpg.openpgp.program=" + program,
			"-c", "gpg.x509.program=gpgsm", "-c", "gpg.ssh.program=ssh-keygen", "-c", "gpg.ssh.defaultkeycommand="}) {
			t.Fatalf("pins = %q", got)
		}
	}
	mustGit(t, f.repo, "config", "gpg.program", "/repo")
	mustGit(t, f.repo, "config", "gpg.ssh.program", "/repo")
	got, ignored := pins()
	want("gpg", got) // Git's default, not the repository's value
	if !slices.Equal(ignored, []string{"gpg.program", "gpg.ssh.program"}) {
		t.Fatalf("ignored = %q", ignored)
	}
	if names := IgnoredSignerSettings(t.Context(), f.repo); !slices.Equal(names, ignored) {
		t.Fatalf("reported = %q", names)
	}
	mustGit(t, f.repo, "config", "--global", "gpg.program", "/global")
	got, _ = pins()
	want("/global", got)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "gpg.openpgp.program")
	t.Setenv("GIT_CONFIG_VALUE_0", "/counted")
	got, _ = pins()
	want("/counted", got)
	// An empty value is the operator's choice too, as in Git.
	t.Setenv("GIT_CONFIG_VALUE_0", "")
	got, _ = pins()
	want("", got)

	// A conditional include in the operator's config follows -C.
	other := t.TempDir()
	if err := os.WriteFile(f.dir+"/work", []byte("[gpg]\n\tprogram = /work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "0")
	mustGit(t, f.repo, "config", "--global", "includeIf.gitdir:**/"+filepath.Base(f.repo)+"/.git.path", f.dir+"/work")
	got, _, err := signerPins(t.Context(), CommandOptions{Dir: other}, []string{"-C", f.repo, "commit"})
	if err != nil {
		t.Fatal(err)
	}
	want("/work", got)
}

func TestSignerPins_ReadFailureStopsCommand(t *testing.T) {
	f := newSignerFixture(t)
	head := mustGitOut(t, f.repo, "rev-parse", "HEAD")
	fake := f.dir + "/fakegit"
	script := "#!/bin/sh\ncase \" $* \" in *\" --show-scope \"*) echo partial; exit 1;; esac\nexec git \"$@\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err := NewCommand(t.Context(), CommandOptions{Dir: f.repo, Binary: fake, Policy: FinalCommit}, "commit", "--allow-empty", "-m", "x").Run()
	if err == nil || !strings.Contains(err.Error(), "read signer settings") {
		t.Fatalf("error = %v", err)
	}
	if got := mustGitOut(t, f.repo, "rev-parse", "HEAD"); got != head {
		t.Fatal("committed after a failed read")
	}
	// The push guard reads exit 1 as "no such setting". The failed signer read
	// must not pass its own code on.
	p := &Pusher{Binary: fake}
	if _, code, err := p.withPolicy(Strict).probeOut(t.Context(), f.repo, "config", "--get-regexp", "x"); code != -1 || err == nil {
		t.Fatalf("probe code = %d, %v", code, err)
	}
}

// Reading a signed commit must not start the repository's program either.
func TestSignerPins_ReadsAndMerge(t *testing.T) {
	f := newSignerFixture(t)
	mustGit(t, f.repo, "config", "gpg.ssh.program", f.program(t, "planted"))
	mustGit(t, f.repo, "config", "gpg.ssh.allowedSignersFile", os.DevNull)
	mustGit(t, f.repo, "config", "log.showSignature", "true")
	for _, args := range [][]string{{"log", "-1", "--format=%B"}, {"show", "-s", "--format=%B"}} {
		_ = exec.Command("git", append([]string{"-C", f.repo}, args...)...).Run()
		if got := f.calls(t); got != "planted" {
			t.Fatalf("%s: fixture ran %q", args[0], got)
		}
		if err := NewCommand(t.Context(), CommandOptions{Dir: f.repo}, args...).Run(); err != nil {
			t.Fatal(err)
		}
		if got := f.calls(t); got != "" {
			t.Fatalf("%s ran %q", args[0], got)
		}
	}
	// The conflict pass merges under Strict. The operator's wish to check
	// signatures holds, with the operator's program.
	mustGit(t, f.repo, "config", "--global", "gpg.ssh.program", f.program(t, "operator"))
	mustGit(t, f.repo, "config", "merge.verifySignatures", "true")
	mustGit(t, f.repo, "branch", "side")
	mustGit(t, f.repo, "commit", "--allow-empty", "--no-gpg-sign", "-q", "-m", "diverge")
	side := mustGitOut(t, f.repo, "-c", "gpg.ssh.program=ssh-keygen", "commit-tree", "-S", "-p", "side", "-m", "side", "HEAD^{tree}")
	_ = NewCommand(t.Context(), CommandOptions{Dir: f.repo, Policy: Strict}, "merge", "--no-commit", "--no-ff", side).Run()
	if got := f.calls(t); got != "operator" {
		t.Fatalf("merge ran %q", got)
	}
}

func TestSignerPins_Push(t *testing.T) {
	f := newSignerFixture(t)
	bare := t.TempDir()
	mustGit(t, bare, "init", "-q", "--bare")
	mustGit(t, bare, "config", "receive.certNonceSeed", "fixture")
	mustGit(t, f.repo, "config", "push.gpgSign", "if-asked")
	mustGit(t, f.repo, "config", "gpg.ssh.program", f.program(t, "planted"))
	mustGit(t, f.repo, "config", "--global", "gpg.ssh.program", f.program(t, "operator"))
	args := []string{"push", bare, "HEAD:refs/heads/x"}
	_ = exec.Command("git", append([]string{"-C", f.repo}, args...)...).Run()
	if got := f.calls(t); got != "planted" {
		t.Fatalf("fixture ran %q", got)
	}
	_ = NewCommand(t.Context(), CommandOptions{Dir: f.repo, Policy: OrdinaryPush}, args...).Run()
	if got := f.calls(t); got != "operator" {
		t.Fatalf("push ran %q", got)
	}
}

func TestRunOutEnv_HidesPushCredential(t *testing.T) {
	f := newSignerFixture(t)
	const token = "synthetic-token-value"
	env, err := authConfigEnv("https://forge.invalid/r", token)
	if err != nil {
		t.Fatal(err)
	}
	header, _ := lookupEnv(env, "GIT_CONFIG_VALUE_3")
	b64 := header[strings.LastIndexByte(header, ' ')+1:]
	hook := "#!/bin/sh\n{ git config --get-all http.https://forge.invalid/.extraheader; echo \"part=" + b64 + "\"; echo \"plain=" + token + "\"; echo hook-reason; echo \"Authentication failed for x\"; } >&2\nexit 1\n"
	if err := os.WriteFile(f.repo+"/.git/hooks/pre-push", []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	bare := t.TempDir()
	mustGit(t, bare, "init", "-q", "--bare")
	_, err = (&Pusher{}).withPolicy(OrdinaryPush).runOutEnv(t.Context(), f.repo, env, "push", bare, "HEAD:refs/heads/x")
	if err == nil {
		t.Fatal("hook did not refuse")
	}
	msg := err.Error()
	if !strings.Contains(msg, "hook-reason") || strings.Count(msg, "[REDACTED:push-credential]") != 3 {
		t.Fatalf("hook text or redactions missing: %d", strings.Count(msg, "[REDACTED:push-credential]"))
	}
	for i, secret := range []string{header, b64, token} {
		if strings.Contains(msg, secret) {
			t.Errorf("form %d of the credential is in the error", i)
		}
	}
	// Empty and very short values replace nothing.
	short := ConfigEnv([2]string{"http.x.extraheader", ""}, [2]string{"http.x.extraheader", "a b"})
	if got := RedactAuthHeader("a b plain", short); got != "a b plain" {
		t.Errorf("short value replaced: %q", got)
	}
	if !isRemoteAuthRejected(err) {
		t.Error("a rejected sign-in is no longer recognised")
	}
}
