package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// specProvisionCheckout creates a real, offline checkout for dispatch tests.
// Return a canonical path so the expected argv is independent of TMPDIR aliases.
func specProvisionCheckout(t *testing.T, repo string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realGit(t, dir, "init", "-q")
	realGit(t, dir, "remote", "add", "origin", "https://forge.invalid/"+repo+".git")
	return dir
}

func TestAcceptanceProvisionCheckout(t *testing.T) {
	const repo = "Acme/Group/Widgets"
	const mismatch = `the checkout's origin does not match the run repository "Acme/Group/Widgets"`
	const unusable = "the checkout's origin is unusable"
	const treeError = "could not verify a Git work tree in working_dir"
	const remoteError = "could not read the checkout's origin"
	r := &runResolver{}
	check := func(t *testing.T, ctx context.Context, dir, expected string, provided bool, want string) {
		t.Helper()
		got, why := r.checkSpecProvisionCheckout(ctx, acceptanceTargetOpts{
			workingDir: dir, dirProvided: provided, provisioning: acceptanceProvisioning{repo: expected},
		})
		if why != want || (want == "" && got != dir) || (want != "" && got != "") {
			t.Fatalf("checkout returned dir %q, diagnosis %q, want %q", got, why, want)
		}
	}

	dir := specProvisionCheckout(t, repo)
	for _, tc := range []struct{ name, origin, want string }{
		{"https_userinfo", "https://user:S3CRET@host.invalid/Acme/Group/Widgets.git", ""},
		{"http_userinfo", "http://user:S3CRET@other.invalid/acme/group/widgets/", ""},
		{"ssh", "ssh://git@forge.invalid:2222/ACME/group/WIDGETS.git", ""},
		{"scp", "git@mirror.invalid:Acme/Group/Widgets", ""},
		{"slashes", "https://mirror.invalid//Acme/Group/Widgets.git/", ""},
		{"different_origin", "https://forge.invalid/Acme/Group/Other.git", mismatch},
		{"different_group", "https://forge.invalid/Acme/Else/Widgets.git", mismatch},
		{"extra_group", "https://forge.invalid/Extra/Acme/Group/Widgets.git", mismatch},
		{"empty", "", unusable},
		{"local", "/srv/Acme/Group/Widgets.git", unusable},
		{"file", "file:///srv/Acme/Group/Widgets.git", unusable},
		{"scheme", "ftp://forge.invalid/Acme/Group/Widgets.git", unusable},
		{"bad_scp", "us%er@forge.invalid:Acme/Group/Widgets.git", unusable},
		{"query", "https://forge.invalid/Acme/Group/Widgets.git?S3CRET", unusable},
		{"fragment", "https://forge.invalid/Acme/Group/Widgets.git#S3CRET", unusable},
		{"ambiguous_credentials", "https://user:12/S3CRET@forge.invalid/Acme/Group/Widgets.git", unusable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realGit(t, dir, "config", "remote.origin.url", tc.origin)
			check(t, t.Context(), dir, repo, true, tc.want)
		})
	}
	t.Run("bare", func(t *testing.T) {
		bare := t.TempDir()
		realGit(t, bare, "init", "--bare", "-q")
		realGit(t, bare, "remote", "add", "origin", "https://forge.invalid/"+repo+".git")
		check(t, t.Context(), bare, repo, true, "working_dir is not inside a Git work tree")
	})
	t.Run("non_tree", func(t *testing.T) {
		check(t, t.Context(), t.TempDir(), repo, true, treeError)
	})
	t.Run("missing_origin", func(t *testing.T) {
		d := t.TempDir()
		realGit(t, d, "init", "-q")
		check(t, t.Context(), d, repo, true, remoteError)
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		check(t, ctx, specProvisionCheckout(t, repo), repo, true, "the checkout check was cancelled or timed out")
	})
	t.Run("cancelled_during_origin", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		prev := checkoutGit
		t.Cleanup(func() { checkoutGit = prev })
		checkoutGit = func(_ context.Context, _ string, args ...string) (string, error) {
			if args[0] == "rev-parse" {
				return "true", nil
			}
			cancel()
			return "git@forge.invalid:" + repo, nil
		}
		check(t, ctx, dir, repo, true, "the checkout check was cancelled or timed out")
	})

	const rev = "rev-parse --is-inside-work-tree"
	const remote = "remote get-url origin"
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, expected string
		provided             bool
		fail, want           string
		calls                []string
	}{
		{"implicit", dir, repo, false, "", "target.provision requires an explicit or run-bound working_dir", nil},
		{"blank", "", repo, true, "", "working_dir must be absolute", nil},
		{"relative", ".", repo, true, "", "working_dir must be absolute", nil},
		{"missing_repo", dir, "", true, "", "the run repository is unavailable", nil},
		{"blank_repo", dir, " ", true, "", "the run repository is unavailable", nil},
		{"missing_dir", filepath.Join(dir, "missing"), repo, true, "", "working_dir does not exist or is inaccessible", nil},
		{"file_path", file, repo, true, "", "working_dir is not a directory", nil},
		{"symlink_loop", loop, repo, true, "", "working_dir could not be resolved", nil},
		{"rev_parse_error", dir, repo, true, rev, treeError, []string{rev}},
		{"remote_error", dir, repo, true, remote, remoteError, []string{rev, remote}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Successful output even on error isolates the error check.
			resp := map[string]gitResp{rev: {out: "true\n"}, remote: {out: "git@forge.invalid:" + repo + ".git\n"}}
			if tc.fail != "" {
				resp[tc.fail] = gitResp{out: resp[tc.fail].out, err: errors.New("GIT_ERROR_CANARY")}
			}
			calls := stubCheckoutGit(t, resp)
			check(t, t.Context(), tc.path, tc.expected, tc.provided, tc.want)
			if !reflect.DeepEqual(*calls, tc.calls) {
				t.Errorf("git calls %v, want %v", *calls, tc.calls)
			}
		})
	}
}

func TestSpecProvisionConfinement(t *testing.T) {
	const repo = "Acme/Widgets"
	for _, mode := range []string{"http", "dispatcher", "stdio"} {
		t.Run(mode, func(t *testing.T) {
			inside := specProvisionCheckout(t, repo)
			outside := specProvisionCheckout(t, repo)
			root := t.TempDir()
			link := filepath.Join(root, "checkout")
			if err := os.Symlink(inside, link); err != nil {
				t.Fatal(err)
			}
			r := &runResolver{httpTransport: mode == "http", allowedRoots: []string{root, inside}}
			opts := acceptanceTargetOpts{workingDir: link, dirProvided: true, dispatcher: mode == "dispatcher", provisioning: resolveStageProvisioning(specProvisionStage("enabled"), repo, []string{"FISHHAWK_RUNNER_SPEC_PROVISIONERS=1"}, nil)}
			original := checkoutGit
			t.Cleanup(func() { checkoutGit = original })
			var paths []string
			var first context.Context
			// Swap the lexical name after resolution, before either Git read.
			checkoutGit = func(ctx context.Context, dir string, args ...string) (string, error) {
				paths = append(paths, dir)
				if first == nil {
					first = ctx
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > checkoutProbeTimeout {
						t.Errorf("missing shared probe timeout: %v", deadline)
					}
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, link); err != nil {
						t.Fatal(err)
					}
				} else if ctx != first {
					t.Error("git probes did not share one context")
				}
				return original(ctx, dir, args...)
			}
			got, refusal, _ := r.checkAcceptanceDispatch(t.Context(), nil, opts)
			if got != inside || refusal != nil || !reflect.DeepEqual(paths, []string{inside, inside}) {
				t.Fatalf("expected pinned %q, got path=%q refusal=%+v git=%v", inside, got, refusal, paths)
			}
			if mode == "stdio" {
				return
			}
			// A fresh dispatch has its own deadline. Only observe whether it
			// reaches Git at all after the link has moved outside the roots.
			paths = nil
			checkoutGit = func(ctx context.Context, dir string, args ...string) (string, error) {
				paths = append(paths, dir)
				return original(ctx, dir, args...)
			}
			got, refusal, _ = r.checkAcceptanceDispatch(t.Context(), nil, opts)
			if got != "" || refusal == nil || refusal.Code != "acceptance_provisioner_checkout_mismatch" || len(paths) != 0 {
				t.Fatalf("outside swap: path=%q refusal=%+v git=%v, want no git", got, refusal, paths)
			}
		})
	}
}

func TestSpecProvisionGitEnv(t *testing.T) {
	const repo = "Acme/Widgets"
	dir := specProvisionCheckout(t, "Other/Wrong")
	decoy := specProvisionCheckout(t, repo)
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	// An inheriting Git would consider dir a work tree, but read the
	// matching origin from the decoy's config.
	t.Setenv("GIT_WORK_TREE", dir)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://forge.invalid/Acme/Widgets.git.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://forge.invalid/Other/Wrong.git")
	got, why := (&runResolver{}).checkSpecProvisionCheckout(t.Context(), acceptanceTargetOpts{workingDir: dir, dirProvided: true, provisioning: acceptanceProvisioning{repo: repo}})
	if got != "" || why != `the checkout's origin does not match the run repository "Acme/Widgets"` {
		t.Fatalf("ambient decoy: got dir=%q, diagnosis=%q", got, why)
	}
}

func TestSpecProvisionSafeDetail(t *testing.T) {
	prefix := "Acme/" + strings.Repeat("a", 75)
	dir := specProvisionCheckout(t, "Other/Wrong")
	for _, tc := range []struct {
		name, repo, origin, diagnosis string
	}{
		{"different_tails", prefix + "Expected", "https://forge.invalid/" + prefix + "Actual.git", `the checkout's origin does not match the run repository "` + prefix[:77] + `..."`},
		{"valid_credentials", "Acme/Widgets", "https://USER_CANARY:S3CRET@HOST_CANARY.invalid/PATH_CANARY/SEGMENT_CANARY/Origin.git", `the checkout's origin does not match the run repository "Acme/Widgets"`},
		{"encoded_control", "Acme/Widgets", "https://host.invalid/PATH_CANARY/%0aOrigin.git", "the checkout's origin is unusable"},
		{"ambiguous_credentials", "Acme/Widgets", "https://user:12/S3CRET@host.invalid/PATH_CANARY/Origin.git", "the checkout's origin is unusable"},
		{"formatting", "Acme/\x00\n\u202e\u2028\xff\"Widgets", "git@host.invalid:PATH_CANARY/Origin.git", `the checkout's origin does not match the run repository "Acme/\"Widgets"`},
		{"multibyte", "Group/" + strings.Repeat("界", 30), "git@host.invalid:PATH_CANARY/Origin.git", `the checkout's origin does not match the run repository "Group/` + strings.Repeat("界", 23) + `..."`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realGit(t, dir, "config", "remote.origin.url", tc.origin)
			opts := acceptanceTargetOpts{workingDir: dir, dirProvided: true, provisioning: resolveStageProvisioning(specProvisionStage("enabled"), tc.repo, []string{"FISHHAWK_RUNNER_SPEC_PROVISIONERS=1"}, nil)}
			got, refusal, warn := (&runResolver{}).checkAcceptanceDispatch(t.Context(), nil, opts)
			if got != "" || refusal == nil || refusal.Detail != "acceptance_provisioner_checkout_mismatch: "+tc.diagnosis {
				t.Fatalf("got dir=%q refusal=%+v, want fixed diagnosis %q", got, refusal, tc.diagnosis)
			}
			raw := string(mustMarshal(t, refusal)) + warn
			for _, bad := range []string{"CANARY", "S3CRET", "Actual", "Expected", "Origin.git", "%0a", "host.invalid", "\u202e", "\u2028", "\\u202e", "\\u2028", "\\u0000", "\\n", "�"} {
				if strings.Contains(raw, bad) {
					t.Errorf("leaked %q in %s", bad, raw)
				}
			}
		})
	}
}
