package main

import (
	"cmp"
	"context"
	"errors"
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
	env := gitops.IdentityEnv(cmp.Or(cfg.commitAuthorName, gitops.DefaultAuthorName),
		cmp.Or(cfg.commitAuthorEmail, gitops.DefaultAuthorEmail))
	git := func(policy gitops.CommandPolicy, args ...string) (string, error) {
		cmd := gitops.NewCommand(ctx, gitops.CommandOptions{Dir: cfg.workingDir, Policy: policy, Env: env}, args...)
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
	enabled, err := git(gitops.SignerProbe, "config", "--type=bool", "--default=false", "--get", "commit.gpgsign")
	if err == nil && enabled == "true" {
		var tree string
		tree, err = git(gitops.Ordinary, "mktree") // nil stdin reads EOF
		if err == nil {
			// Parentless, unreachable, and hook-free. Git selects the format
			// and key. NewCommand pins the operator's program.
			_, err = git(gitops.SignerProbe, "commit-tree", "-S", "-m", "Fishhawk signer availability check", tree)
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
