package main

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
)

const (
	signerProbeBudget = 15 * time.Second
	signerPipeGrace   = 250 * time.Millisecond
)

type signerResult int

const (
	signerReady signerResult = iota // includes signing disabled
	signerUnavailable
	signerTimedOut
)

// Keep Git's host configuration and access to the operator's signing agent.
// In particular, don't pass the stage bearer, forge tokens or other runner
// secrets through to the configured program.
func signerEnv(cfg config) ([]string, error) {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME", "PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG",
			"SSH_AUTH_SOCK", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "GNUPGHOME",
			"GPG_TTY", "DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS":
		default:
			if !strings.HasPrefix(key, "LC_") && !strings.HasPrefix(key, "XDG_") && !strings.HasPrefix(key, "GIT_CONFIG_") {
				continue
			}
		}
		env = append(env, entry)
	}
	env, err := gitops.AppendConfigEnv(append(env, gitops.NonInteractiveEnv()...))
	if err != nil {
		return nil, err
	}
	return append(env, gitops.IdentityEnv(cmp.Or(cfg.commitAuthorName, gitops.DefaultAuthorName),
		cmp.Or(cfg.commitAuthorEmail, gitops.DefaultAuthorEmail))...), nil
}

// Only a boolean and an object name are ever needed. Drain excess output
// without retaining it, and never expose diagnostics from the signer.
type probeOutput []byte

func (b *probeOutput) Write(p []byte) (int, error) {
	*b = append(*b, p[:min(len(p), 128-len(*b))]...)
	return len(p), nil
}

func probeSigner(parent context.Context, cfg config, budget time.Duration) signerResult {
	// One deadline across all three commands, including pipe cleanup.
	ctx, cancel := context.WithTimeout(parent, min(budget, signerProbeBudget)-signerPipeGrace)
	defer cancel()
	env, err := signerEnv(cfg)
	if err != nil {
		return signerUnavailable
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = cfg.workingDir, env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		cmd.WaitDelay = signerPipeGrace
		var out probeOutput
		cmd.Stdout = &out
		err := cmd.Run()
		return strings.TrimSpace(string(out)), err
	}
	enabled, err := git("config", "--type=bool", "--default=false", "--get", "commit.gpgsign")
	if err == nil && enabled == "true" {
		var tree string
		tree, err = git("mktree") // nil stdin reads EOF
		if err == nil {
			// Parentless, unreachable, and hook-free. Leave format, key and
			// program selection entirely to Git.
			_, err = git("commit-tree", "-S", "-m", "Fishhawk signer availability check", tree)
		}
	} else if err == nil && enabled == "false" {
		return signerReady
	} else if err == nil {
		return signerUnavailable
	}
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		return signerTimedOut
	}
	if err != nil {
		return signerUnavailable
	}
	return signerReady
}
