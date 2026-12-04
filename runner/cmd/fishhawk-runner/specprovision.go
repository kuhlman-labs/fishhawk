package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

/*
 * Spec-declared acceptance provisioner (ADR-160 D2, D3, D4, D7 / #5990).
 *
 * A served acceptance_provision block (the stage's target.provision, #5989)
 * is the ONLY command source for its stage. specProvisionGateConfig builds a
 * gate config with source spec_argv from the served block alone: it never
 * reads the values of the named registry (FISHHAWK_ACCEPTANCE_PROVISIONER_*)
 * or the legacy pair (FISHHAWK_ACCEPTANCE_PREVIEW_*), so no refusal or
 * failure can fall back to them. Their set NAMES are recorded only so the gate
 * can log that they were shadowed.
 *
 * Supply switch (D3, ADR-161). FISHHAWK_RUNNER_SPEC_PROVISIONERS enables this
 * path ONLY at the exact value "1". With the switch off the gate refuses
 * spec_provisioner_capability_missing before every other branch, independently
 * of the server's own capability refusal.
 *
 * Checkout check (D2 item 3). Before either hook runs, checkProvisionCheckout
 * confirms the dispatch working_dir is a git work tree whose origin remote
 * names the run's repository path (owner/name, case-folded, host ignored);
 * otherwise acceptance_provisioner_checkout_mismatch. It detects a misbound
 * checkout; it does not authenticate the checkout's contents. Its two git
 * probes (rev-parse --is-inside-work-tree, remote get-url origin) run with an
 * EXPLICIT environment: the credential-stripped sanitizedGateEnv base, with
 * GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE, GIT_CONFIG,
 * GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT and GIT_CONFIG_KEY_* /
 * GIT_CONFIG_VALUE_* removed and GIT_CONFIG_GLOBAL / GIT_CONFIG_SYSTEM pinned
 * to /dev/null. The comparison therefore uses the origin URL as written in the
 * checkout's own .git/config: an ambient GIT_DIR cannot redirect the probe to
 * another repository, and no global or system url.<base>.insteadOf rewrite
 * applies. The failure detail names only the parsed origin PATH, never the raw
 * remote URL (which can embed a token).
 *
 * Exec (D2). argv and teardown_argv run directly, never through `sh -c`, via
 * the same hook contract as a registered command (runPreviewHook: sanitized
 * gate env plus FISHHAWK_PREVIEW_* and FISHHAWK_STAGE_*, own process group,
 * timeout with a group kill, teardown detached from cancellation and
 * bounded). The working directory is the dispatch working_dir made absolute
 * ONCE by checkProvisionCheckout; that same absolute path is the one checked,
 * the one argv[0] resolves against, and the hooks' cmd.Dir. argv[0] that is
 * absolute runs as given, one containing '/' resolves against that directory,
 * and a bare name resolves through the runner process PATH. argv never reaches
 * a log line or failure detail from the runner: a start failure (identified by
 * errors.As / errors.Is, not by message text) is re-wrapped without the
 * command path. A failing hook's own output tail can still echo its argv: the
 * documented ADR-160 residual.
 */

const (
	// specProvisionersEnv is the D3 runner-side supply switch.
	specProvisionersEnv = "FISHHAWK_RUNNER_SPEC_PROVISIONERS"
	// specProvisionersEnabledValue is the ONLY value that enables it (ADR-161).
	specProvisionersEnabledValue = "1"

	// provisionerSourceSpecArgv is the acceptance_provisioner_resolved source
	// of a served target.provision.
	provisionerSourceSpecArgv = "spec_argv"

	// acceptanceReasonProvisionerCheckoutMismatch fails a target.provision
	// stage whose dispatch working_dir is not a checkout of the run's
	// repository (or no working_dir was dispatched), before either hook runs.
	acceptanceReasonProvisionerCheckoutMismatch = "acceptance_provisioner_checkout_mismatch"
	// acceptanceReasonTargetUnverifiable fails a target.provision stage whose
	// target exposes no comparable build identity: a spec-declared target must
	// prove it serves the merge candidate (D7). Named and `none` stages keep
	// warn-and-proceed.
	acceptanceReasonTargetUnverifiable = "acceptance_target_unverifiable"
	// acceptanceReasonSpecProvisionerSupplyOff is the runner-side refusal of a
	// served target.provision with the supply switch off. It byte-mirrors the
	// server's specProvisionerReasonCapabilityMissing
	// (backend/internal/server/acceptance_provision.go), so server, runner and
	// the MCP preflight share one code for "this runner does not supply
	// spec-provisioner".
	acceptanceReasonSpecProvisionerSupplyOff = "spec_provisioner_capability_missing"
	// acceptanceEventProvisionerDeprecatedSource is the runner-log event a
	// resolution through the named registry or the legacy pair emits on a
	// runner dispatched with a working_dir (D4).
	acceptanceEventProvisionerDeprecatedSource = "acceptance_provisioner_deprecated_source"
	// specProvisionReplacement is the spec field the deprecation log names.
	specProvisionReplacement = "target.provision"
)

// legacyPreviewKnobs are the four legacy FISHHAWK_ACCEPTANCE_PREVIEW_* host
// variables a served target.provision shadows.
var legacyPreviewKnobs = []string{
	previewCmdEnv,
	previewTeardownCmdEnv,
	previewProvisionTimeoutSecsEnv,
	previewReadyTimeoutSecsEnv,
}

// specProvisionersEnabled reports whether the D3 supply switch is on: true
// ONLY for the exact value "1" (ADR-161: absent or any other value, including
// "true" or " 1", does not enable it).
func specProvisionersEnabled(getenv func(string) string) bool {
	return getenv(specProvisionersEnv) == specProvisionersEnabledValue
}

// specProvisionGateConfig builds the gate config for a served
// acceptance_provision block. It reads getenv ONLY for the supply switch and
// environ ONLY for variable NAMES: neither host family's values are read, so
// no code path can fall back to them. Served budgets that are nil, zero or
// negative take the legacy defaults (300s / 60s); the poll pacing is seeded
// exactly as previewGateConfigFor seeds it.
func specProvisionGateConfig(getenv func(string) string, environ []string, prov *upload.AcceptanceProvision) previewGateConfig {
	gcfg := previewGateConfig{
		provisionTimeout:  defaultPreviewProvisionTimeout,
		readyTimeout:      defaultPreviewReadyTimeout,
		pollInterval:      defaultPreviewPollInterval,
		quickInterval:     defaultPreviewQuickPollInterval,
		quickAttempts:     defaultPreviewQuickProbeAttempts,
		provisionerSource: provisionerSourceSpecArgv,
		requireIdentity:   true,
		specSupplyOn:      specProvisionersEnabled(getenv),
		shadowed:          shadowedHostProvisionerNames(environ),
	}
	if prov == nil {
		return gcfg
	}
	gcfg.provisionArgv = append([]string(nil), prov.Argv...)
	gcfg.teardownArgv = append([]string(nil), prov.TeardownArgv...)
	gcfg.provisionTimeout = servedSeconds(prov.TimeoutSecs, defaultPreviewProvisionTimeout)
	gcfg.readyTimeout = servedSeconds(prov.ReadyTimeoutSecs, defaultPreviewReadyTimeout)
	gcfg.checkoutRepo = prov.Repo
	return gcfg
}

// servedSeconds converts a served optional budget, falling back to def on
// nil, zero or negative.
func servedSeconds(v *int, def time.Duration) time.Duration {
	if v == nil || *v <= 0 {
		return def
	}
	return time.Duration(*v) * time.Second
}

// shadowedHostProvisionerNames returns the sorted, de-duplicated NAMES of the
// set host-family variables (the four legacy knobs and every
// FISHHAWK_ACCEPTANCE_PROVISIONER_* entry). It never looks past the '='.
func shadowedHostProvisionerNames(environ []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		if key == "" || seen[key] {
			continue
		}
		shadowed := strings.HasPrefix(key, provisionerRegistryPrefix)
		for _, knob := range legacyPreviewKnobs {
			if key == knob {
				shadowed = true
			}
		}
		if shadowed {
			seen[key] = true
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// originRepoPath extracts the repository path (owner/name, or a nested group
// path) from a git remote URL: a scheme URL (userinfo and host discarded) or
// scp-like [user@]host:path. A local path, a file:// URL or an empty remote is
// rejected. A leading '/', a trailing '/' and one trailing ".git" are trimmed.
func originRepoPath(remote string) (string, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", false
	}
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || strings.EqualFold(u.Scheme, "file") || u.Host == "" {
			return "", false
		}
		path = u.Path
	} else {
		// git's rule: a ':' before any '/' makes the remote scp-like;
		// otherwise it is a local path.
		colon := strings.IndexByte(remote, ':')
		slash := strings.IndexByte(remote, '/')
		if colon <= 0 || (slash >= 0 && slash < colon) {
			return "", false
		}
		path = remote[colon+1:]
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.Trim(path, "/")
	if path == "" {
		return "", false
	}
	return path, true
}

// provisionCheckoutGitStripped are the git variables removed from the
// checkout probes' environment (C4) so an ambient value cannot redirect the
// probe to another repository or inject configuration.
var provisionCheckoutGitStripped = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
	"GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
}

// provisionCheckoutGitEnv is the checkout probes' explicit environment: the
// credential-stripped gate env, the git redirection / config-injection
// variables removed, and the global and system config pinned to /dev/null.
func provisionCheckoutGitEnv() []string {
	var out []string
	for _, kv := range sanitizedGateEnv() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") ||
			key == "GIT_CONFIG_GLOBAL" || key == "GIT_CONFIG_SYSTEM" {
			continue
		}
		stripped := false
		for _, name := range provisionCheckoutGitStripped {
			if key == name {
				stripped = true
			}
		}
		if !stripped {
			out = append(out, kv)
		}
	}
	return append(out, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
}

// provisionCheckoutGitTimeout bounds each checkout probe.
const provisionCheckoutGitTimeout = 30 * time.Second

// provisionCheckoutGit runs one checkout probe in dir under the explicit env.
func provisionCheckoutGit(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, provisionCheckoutGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = provisionCheckoutGitEnv()
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// checkProvisionCheckout verifies that dir (the dispatch working_dir) is a git
// work tree whose origin remote names repo (case-folded, host ignored). It
// returns the ABSOLUTE directory it checked, which the caller must use as the
// hooks' working directory, and a failure detail ("" = ok). The detail names
// the expected repository and at most the parsed origin path, never the raw
// remote URL.
func checkProvisionCheckout(ctx context.Context, dir, repo string) (absDir, detail string) {
	const remedy = "dispatch the acceptance stage with working_dir set to a checkout of that repository"
	if dir == "" {
		return "", fmt.Sprintf("the acceptance stage declares target.provision but no working_dir was dispatched; a spec-declared provisioner runs only in a checkout of %s; %s", repo, remedy)
	}
	if repo == "" {
		return "", "the served acceptance_provision names no repository, so the dispatch checkout cannot be matched to the run; the backend must serve the run's repository with target.provision"
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Sprintf("working_dir %q cannot be made absolute; %s", dir, remedy)
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return "", fmt.Sprintf("working_dir %q is missing or not a directory; expected a checkout of %s; %s", abs, repo, remedy)
	}
	if out, err := provisionCheckoutGit(ctx, abs, "rev-parse", "--is-inside-work-tree"); err != nil || out != "true" {
		return "", fmt.Sprintf("working_dir %q is not a git work tree; expected a checkout of %s; %s", abs, repo, remedy)
	}
	remote, err := provisionCheckoutGit(ctx, abs, "remote", "get-url", "origin")
	if err != nil || remote == "" {
		return "", fmt.Sprintf("working_dir %q has no origin remote; expected a checkout of %s; %s", abs, repo, remedy)
	}
	got, ok := originRepoPath(remote)
	if !ok {
		return "", fmt.Sprintf("working_dir %q has an origin remote that is not a repository URL (a local path or an unrecognised form); expected a checkout of %s; %s", abs, repo, remedy)
	}
	if !strings.EqualFold(got, repo) {
		return "", fmt.Sprintf("working_dir %q is a checkout whose origin names %q, not the run's repository %s; %s", abs, got, repo, remedy)
	}
	return abs, ""
}

// errProvisionArgvEmpty refuses a served argv with no program.
var errProvisionArgvEmpty = errors.New("the served target.provision argv is empty")

// errProvisionDirNotAbsolute refuses a hook directory that was not made
// absolute by checkProvisionCheckout: a relative directory would resolve a
// slash-relative argv[0] twice (once by the join, once against cmd.Dir).
var errProvisionDirNotAbsolute = errors.New("the spec-declared provisioner's working directory is not absolute")

// errProvisionStart marks a spec-declared hook that could not be started. Its
// message never carries the command path.
var errProvisionStart = errors.New("the spec-declared provisioner argv[0] could not be started")

// resolveProvisionArgv0 resolves argv[0]: absolute stays as given, one
// containing '/' joins the (absolute) dir, a bare name resolves through the
// runner process PATH (exec.LookPath).
func resolveProvisionArgv0(argv0, dir string) (string, error) {
	if filepath.IsAbs(argv0) {
		return argv0, nil
	}
	if strings.Contains(argv0, "/") {
		return filepath.Join(dir, argv0), nil
	}
	return exec.LookPath(argv0)
}

// runPreviewArgv runs a spec-declared argv directly (no shell) in dir through
// the shared hook contract. dir must be absolute. A start failure is
// re-wrapped without the command path, so argv never reaches the caller's log
// line or failure detail.
func runPreviewArgv(ctx context.Context, argv []string, expectedSHA, host, dir string, timeout time.Duration, extraEnv []string) error {
	if len(argv) == 0 || argv[0] == "" {
		return errProvisionArgvEmpty
	}
	if !filepath.IsAbs(dir) {
		return errProvisionDirNotAbsolute
	}
	path, err := resolveProvisionArgv0(argv[0], dir)
	if err != nil {
		return scrubProvisionStartError(err)
	}
	err = runPreviewHook(ctx, path, argv[1:], expectedSHA, host, dir, timeout, extraEnv)
	if isProvisionStartFailure(err) {
		return scrubProvisionStartError(err)
	}
	return err
}

// isProvisionStartFailure classifies an os/exec start failure by type: the
// LookPath / exec shapes (*exec.Error, exec.ErrNotFound, exec.ErrDot) and the
// fork/exec *fs.PathError. All of them embed the command path in their text.
func isProvisionStartFailure(err error) bool {
	if err == nil {
		return false
	}
	var execErr *exec.Error
	var pathErr *fs.PathError
	return errors.As(err, &execErr) || errors.As(err, &pathErr) ||
		errors.Is(err, exec.ErrNotFound) || errors.Is(err, exec.ErrDot)
}

// scrubProvisionStartError returns errProvisionStart with a path-free cause:
// the errno text, or the os/exec sentinel's fixed message.
func scrubProvisionStartError(err error) error {
	cause := "could not start"
	var errno syscall.Errno
	switch {
	case errors.Is(err, exec.ErrDot):
		cause = "it resolved relative to the current directory through PATH"
	case errors.Is(err, exec.ErrNotFound):
		cause = "executable file not found in the runner PATH"
	case errors.As(err, &errno):
		cause = errno.Error()
	case errors.Is(err, fs.ErrPermission):
		cause = "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		cause = "no such file or directory"
	}
	return fmt.Errorf("%w: %s; argv is not echoed, so check that argv[0] exists in the dispatch checkout (slash-relative), as an absolute path, or on the runner PATH (bare name)", errProvisionStart, cause)
}
