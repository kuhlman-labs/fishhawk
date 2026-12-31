package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/kuhlman-labs/fishhawk/redaction"
)

// checkSpecProvisionCheckout detects a misbound dispatch checkout (ADR-160
// D2). Confinement limits the directory we point Git at. Git can still
// read files elsewhere. This check authenticates nothing and the runner
// checks again. Return the path used by both probes for --working-dir.
func (r *runResolver) checkSpecProvisionCheckout(ctx context.Context, opts acceptanceTargetOpts) (checkedDir, diagnosis string) {
	if !opts.dirProvided {
		return "", "target.provision requires an explicit or run-bound working_dir"
	}
	if !filepath.IsAbs(opts.workingDir) {
		return "", "working_dir must be absolute"
	}
	repo := opts.provisioning.repo
	if strings.TrimSpace(repo) == "" {
		return "", "the run repository is unavailable"
	}

	var dir string
	if r.httpTransport {
		var ok bool
		dir, ok = r.checkoutProbeTarget(opts.workingDir)
		if !ok {
			return "", "working_dir could not be confined to an allowed checkout root"
		}
	} else {
		var err error
		dir, err = resolveForConfinement(opts.workingDir)
		if err != nil {
			return "", "working_dir could not be resolved"
		}
		if opts.dispatcher && !hostDispatchConfined(dir, r.allowedRoots) {
			return "", "working_dir is outside the dispatcher checkout roots"
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", "working_dir does not exist or is inaccessible"
	}
	if !info.IsDir() {
		return "", "working_dir is not a directory"
	}

	ctx, cancel := context.WithTimeout(ctx, checkoutProbeTimeout)
	defer cancel()
	tree, err := checkoutGit(ctx, dir, "rev-parse", "--is-inside-work-tree")
	if ctx.Err() != nil {
		return "", "the checkout check was cancelled or timed out"
	}
	if err != nil {
		return "", "could not verify a Git work tree in working_dir"
	}
	if strings.TrimSpace(tree) != "true" {
		return "", "working_dir is not inside a Git work tree"
	}
	remote, err := checkoutGit(ctx, dir, "remote", "get-url", "origin")
	if ctx.Err() != nil {
		return "", "the checkout check was cancelled or timed out"
	}
	if err != nil {
		return "", "could not read the checkout's origin"
	}
	// Even a valid remote can contain credentials disguised as path
	// segments. Only the expected repository may appear in the diagnosis.
	_, path, ok := redaction.GitOrigin(remote)
	if !ok {
		return "", "the checkout's origin is unusable"
	}
	if !strings.EqualFold(path, repo) {
		return "", "the checkout's origin does not match the run repository " + quoteCheckoutValue(repo)
	}
	return dir, ""
}
