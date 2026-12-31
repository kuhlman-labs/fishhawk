package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// Per-run working-tree isolation (E22.X / #1137).
//
// On the local MCP loop every concurrent run historically shared one
// working tree (cfg.workingDir), so two agents driving runs on one host
// raced each other's checkouts, commits, and verify gates. This file
// provisions a lineage-keyed git worktree per run under the operator
// checkout's SHARED git dir, so each run (or each lineage, for a
// decomposed fan-out) gets its own isolated checkout while the operator's
// tracked tree stays untouched — worktrees live under .git and are
// invisible to `git status`.
//
// The keying is by LINEAGE root, not by run: a solo run keys on its own
// id, but all children of one decomposition parent key on the parent id
// so they share a single worktree and layer their commits onto the one
// shared fishhawk/run-<parent> branch (ADR-035). git refuses to check the
// same branch out in two worktrees, so sharing — not splitting — is the
// only correct shape for a fan-out.

// lineageRoot returns the worktree-keying root for a run: the parent run
// id for a decomposed child (so siblings share one worktree), else the
// run's own id for a solo run. It is the same key shortID derives for the
// shared branch at the decomposition push path, so the worktree and the
// shared branch agree.
//
// parallelIsolate (E24.4 / #1144) inverts the child case ONLY: when set
// AND this is a decomposed child, the root is the child's OWN id so each
// concurrent sibling provisions an isolated worktree (run-<child>) instead
// of racing the one shared run-<parent> tree. Concurrent children already
// own distinct per-slice sole-writer branches, so isolation is the correct
// shape for parallel; serial drive leaves it off and keeps the shared tree.
// The solo path is unaffected either way (it already keys on its own id).
func lineageRoot(runID, decomposedFromRunID string, parallelIsolate bool) string {
	if decomposedFromRunID != "" && !parallelIsolate {
		return shortID(decomposedFromRunID)
	}
	return shortID(runID)
}

// lineageRootFull returns the FULL (un-shortened) lineage-root run id —
// the parent run id for a decomposed child, else the run's own id. The
// worktree directory is keyed on the SHORT id (lineageRoot), which the
// backend's lineage_complete read can't take, so the full id is recorded
// in a sidecar beside the worktree (writeLineageRunID) for the sweep to
// resolve the short directory name back to a run id.
//
// parallelIsolate mirrors lineageRoot exactly so the sidecar names the
// SAME run id the (now per-child) worktree directory is keyed on: under
// the flag a decomposed child records its own full id, so the sweep's
// lineage_complete read targets the child (which, having no children of
// its own, is terminal == lineage_complete).
func lineageRootFull(runID, decomposedFromRunID string, parallelIsolate bool) string {
	if decomposedFromRunID != "" && !parallelIsolate {
		return decomposedFromRunID
	}
	return runID
}

// lineageStatusClient is the backend read sweepTerminalWorktrees needs:
// whether a lineage-root run is terminal with every decomposed child
// terminal. *upload.Client satisfies it via RunLineageComplete.
type lineageStatusClient interface {
	RunLineageComplete(ctx context.Context, runID string) (bool, error)
}

// worktreesDir resolves the fishhawk-worktrees directory under the repo's
// SHARED git dir. It uses `git rev-parse --git-common-dir` (NOT --git-dir)
// so an operator checkout that is itself a linked worktree still resolves
// to the one shared gitdir — every lineage worktree for a repo lands under
// a single root. The returned path is absolute.
func worktreesDir(ctx context.Context, repoDir string) (string, error) {
	if repoDir == "" {
		repoDir = "."
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("worktreesDir: abs repo dir: %w", err)
	}
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return "", fmt.Errorf("worktreesDir: rev-parse --git-common-dir: %w", gitErr(err))
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return "", fmt.Errorf("worktreesDir: empty --git-common-dir")
	}
	// git emits the common dir relative to the -C directory for a normal
	// repo (".git") and absolute for a linked worktree; normalize either to
	// an absolute path rooted at the operator checkout.
	if !filepath.IsAbs(common) {
		common = filepath.Join(absRepo, common)
	}
	// Canonicalize: git's absolute --git-common-dir is symlink-resolved
	// (e.g. /private/var on macOS) while filepath.Abs is not, so resolving
	// the common dir here makes worktreesDir return the SAME path whether
	// it is reached from the main checkout or from a linked worktree of it.
	if resolved, rerr := filepath.EvalSymlinks(common); rerr == nil {
		common = resolved
	}
	return filepath.Join(common, "fishhawk-worktrees"), nil
}

// baseDivergenceError reports that a FRESH lineage worktree would be seeded
// from an operator checkout whose HEAD is NOT an ancestor of (or equal to) the
// declared base's remote-tracking ref — the #1866 diverged-seed footgun (a
// leftover unmerged commit on the operator HEAD, the MCP-cwd-default footgun,
// contaminates the agent's tree, the reviewer diff, and the NoChanges probe).
// Its Error() names both resolved SHAs and the recovery so a diverged operator
// environment surfaces loudly at dispatch — before any agent budget burns.
type baseDivergenceError struct {
	headSHA string
	baseRef string
	baseSHA string
}

func (e *baseDivergenceError) Error() string {
	return fmt.Sprintf(
		"seed checkout HEAD %s is not an ancestor of the declared base %s (origin/%s at %s): "+
			"a fresh run worktree seeded from this diverged operator checkout would contaminate "+
			"the agent's tree and the review diff (#1866, ADR-035 declared-base). Recovery: "+
			"re-dispatch with working_dir pointing at a clean checkout of %s, or reset/rebase the "+
			"checkout onto origin/%s.",
		e.headSHA, e.baseRef, e.baseRef, e.baseSHA, e.baseRef, e.baseRef)
}

// ancestryProbe runs `git merge-base --is-ancestor <headRev> <baseRev>` in
// repoDir, returning its raw error: nil when headRev is an ancestor of (or
// equal to) baseRev, a *exec.ExitError with code 1 when it is provably NOT,
// and any other error when the probe itself failed. It is a package-level var
// so a test can force the probe-error degrade branch (#1866
// ancestry_probe_failed) deterministically without corrupting a real repo.
var ancestryProbe = func(ctx context.Context, repoDir, headRev, baseRev string) error {
	return gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir,
		"merge-base", "--is-ancestor", headRev, baseRev).Run()
}

// resolveHead resolves the operator checkout's current HEAD to a concrete
// commit SHA. The caller pins this value so the seed-ancestry check and the
// subsequent `git worktree add` reference the SAME immutable commit rather than
// re-resolving the mutable symbolic HEAD twice (the #1866 check-then-add race).
func resolveHead(ctx context.Context, repoDir string) (string, error) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir,
		"rev-parse", "HEAD").Output()
	if err != nil {
		return "", gitErr(err)
	}
	return strings.TrimSpace(string(out)), nil
}

// verifySeedAncestry is the #1866 seed-ancestry guard. Since #3973 it runs
// only on resolveLineageSeed's operator-HEAD FALLBACK (a logged
// lineage_seed_fallback reason or the FISHHAWK_LINEAGE_SEED_FROM_HEAD=1
// opt-in): a seed that is the fetched declared-base tip needs no ancestry
// proof. Before a FRESH lineage worktree is seeded from the operator
// checkout, it verifies headRev — the
// PINNED commit the caller will seed the worktree from — is an ancestor of (or
// equal to) the declared base's remote-tracking ref refs/remotes/origin/<base>.
// On PROVEN divergence it returns a *baseDivergenceError (mapped by the caller
// to the working_dir_diverged_from_base runner_failed reason). It degrades to a
// logged skip — never a block — when evidence is unavailable (remote
// unconfigured, tracking ref unresolvable, or the ancestry probe itself
// errors), mirroring the #1302/#1363 not-wired-vs-transient degrade contract:
// an infra flake must never hard-fail a stage the old code would have run.
//
// headRev is a concrete commit SHA the caller resolved ONCE (not the symbolic
// "HEAD"): the same immutable commit is both checked here and handed to
// `git worktree add`, so an operator HEAD that advances to a local-only commit
// between this check and the seed cannot slip a diverged commit past the guard
// (the check-then-add TOCTOU the mutable operator checkout would otherwise open).
//
// The check is offline/auth-free by design (no fetch): `git push` updates the
// remote-tracking ref, so a checkout whose extra commits were genuinely pushed
// cannot false-refuse against the local origin/<base> ref.
func verifySeedAncestry(ctx context.Context, repoDir, headRev, baseRef string, logSink io.Writer) error {
	if baseRef == "" {
		return nil
	}
	// (b) Remote not configured — the bare local-test-repo / GitHub-not-wired
	// degrade state (#1302): no origin/<base> to compare against, so skip.
	if !remoteConfigured(ctx, repoDir, gitops.DefaultRemote) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_worktree_base_guard_skipped","reason":"remote_unconfigured"}`+"\n")
		return nil
	}
	trackingRef := "refs/remotes/" + gitops.DefaultRemote + "/" + baseRef
	// (c) Tracking ref unresolvable (never fetched, shallow single-ref
	// checkout, deleted) — skip: there is no local base tip to compare against.
	baseOut, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir,
		"rev-parse", "--verify", "--quiet", trackingRef).Output()
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_worktree_base_guard_skipped","reason":"base_ref_unresolvable"}`+"\n")
		return nil
	}
	// (d) headRev ancestor-of/equal-to the base tip → nil (commit-time
	// FreshFetchBase handles a base that has since advanced, ADR-043).
	probeErr := ancestryProbe(ctx, repoDir, headRev, trackingRef)
	if probeErr == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(probeErr, &ee) && ee.ExitCode() == 1 {
		// Proven not-an-ancestor: refuse loud with both resolved SHAs. headRev
		// is already the pinned SHA, so no second (racy) HEAD resolution.
		return &baseDivergenceError{
			headSHA: headRev,
			baseRef: baseRef,
			baseSHA: strings.TrimSpace(string(baseOut)),
		}
	}
	// Any other probe failure (git unavailable, transient) → skip, never
	// hard-fail a stage the old code would have run.
	_, _ = fmt.Fprintf(logSink,
		`{"event":"lineage_worktree_base_guard_skipped","reason":"ancestry_probe_failed"}`+"\n")
	return nil
}

// worktreeProvisionFailureReason maps a provisionLineageWorktree error to the
// runner_failed reason string: "working_dir_diverged_from_base" for the #1866
// seed-ancestry refusal, else the generic "worktree_provision". Factored out
// so main.go's call site stays a two-line change and the reason mapping is
// unit-testable.
func worktreeProvisionFailureReason(err error) string {
	var bde *baseDivergenceError
	if errors.As(err, &bde) {
		return "working_dir_diverged_from_base"
	}
	return "worktree_provision"
}

const (
	// worktreeAdminGitMaxAttempts bounds how many times worktreeAdminGit re-runs
	// a worktree-admin git op on the transient enumeration signature before
	// surfacing the failure. Four attempts (one initial + three retries) over the
	// short backoff comfortably outlast a sibling git process's millisecond-scale
	// commondir create/remove.
	worktreeAdminGitMaxAttempts = 4
	// worktreeAdminGitBackoff is the pause between retries — short, because the
	// racing sibling git process finishes its commondir create/remove in
	// milliseconds, so a brief yield clears the transient.
	worktreeAdminGitBackoff = 25 * time.Millisecond
)

// worktreeAdminGitRun executes `git -C repoDir <args...>` and returns its
// combined stdout+stderr. It is a package-level seam so a test can inject a
// first-attempt transient (the git-internal commondir enumeration race, or a
// worktree-registry lock contention) then delegate to real git, exercising
// worktreeAdminGit's retries deterministically without needing a real
// concurrent git process to reproduce the race. It runs under
// gitops.LockRetryLocaleEnv so a lockfile-contention failure carries the
// untranslated message gitops.IsLockContention matches (ADR-115 D2, #4648).
var worktreeAdminGitRun = func(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	policy := gitops.Ordinary
	if len(args) >= 2 && args[0] == "worktree" && args[1] == "add" {
		policy = gitops.Materialize
	}
	cmd := gitops.NewCommand(ctx, gitops.CommandOptions{Policy: policy, Env: gitops.LockRetryLocaleEnv()},
		append([]string{"-C", repoDir}, args...)...)
	return cmd.CombinedOutput()
}

// isTransientWorktreeAdminErr reports whether a failed worktree-admin git op's
// combined output carries the git-INTERNAL worktree-enumeration transient: git's
// worktree add/list scan of .git/worktrees/* transiently fails reading a
// `commondir` file that a SIBLING git process (another run's post-provision
// stage checkout/commit, which runs OUTSIDE the worktree-admin lock and so
// cannot be serialized) is mid-creating/removing. The signature observed on CI
// is the errno-0 `failed to read '.git/worktrees/run-XXX/commondir': Success`;
// the match is the general `failed to read` + `commondir` shape, case-insensitive
// substring. It is deliberately conservative — a real add failure (name
// collision, missing base SHA) never carries both tokens, so it does NOT match
// and surfaces immediately rather than being retried.
func isTransientWorktreeAdminErr(combinedOutput string) bool {
	s := strings.ToLower(combinedOutput)
	return strings.Contains(s, "failed to read") && strings.Contains(s, "commondir")
}

// worktreeAdminGit runs a worktree-admin git op through the worktreeAdminGitRun
// seam, retrying on the isTransientWorktreeAdminErr signature with a short
// backoff up to worktreeAdminGitMaxAttempts. Each attempt itself runs through
// gitops.RetryLockContention, so a sibling stage's git briefly holding a
// worktree-registry, ref or packed-refs lock waits within the gitops bound
// (ADR-115 D2, #4648) while this commondir-transient loop is unchanged. Each
// commondir retry emits exactly one worktree_admin_git_retry event (mirroring
// the runner's verify_infra_flake_retry diagnostic). A non-transient error returns immediately on the first attempt —
// unretried and unmasked — as does a transient once the attempt cap is reached or
// the context is done; in every terminal case the captured combined output is
// returned alongside the error so the caller's error wrapping stays actionable.
func worktreeAdminGit(ctx context.Context, repoDir string, logSink io.Writer, args ...string) ([]byte, error) {
	var out []byte
	var err error
	for attempt := 1; attempt <= worktreeAdminGitMaxAttempts; attempt++ {
		out, err = gitops.RetryLockContention(ctx, func() ([]byte, error) { return worktreeAdminGitRun(ctx, repoDir, args...) })
		if err == nil {
			return out, nil
		}
		if attempt >= worktreeAdminGitMaxAttempts || !isTransientWorktreeAdminErr(string(out)) || ctx.Err() != nil {
			return out, err
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"worktree_admin_git_retry","attempt":%d,"op":%q,"detail":%q}`+"\n",
			attempt, strings.Join(args, " "), strings.TrimSpace(string(out)))
		select {
		case <-ctx.Done():
			return out, err
		case <-time.After(worktreeAdminGitBackoff):
		}
	}
	return out, err
}

// lineageSeedFromHeadEnvVar is the runner-env opt-in (#3973) that restores the
// pre-#3973 seed: a FRESH lineage worktree is seeded from the operator
// checkout's HEAD (still behind verifySeedAncestry) instead of from the fetched
// tip of the declared base. It is the ONLY way to seed a run from unpushed
// local commits while the declared base is fetchable; the value must be
// exactly "1".
const lineageSeedFromHeadEnvVar = "FISHHAWK_LINEAGE_SEED_FROM_HEAD"

// Lineage seed sources, logged as `source` on lineage_worktree_seeded.
const (
	lineageSeedSourceDeclaredBase = "declared_base"
	lineageSeedSourceOperatorHead = "operator_head"
)

// lineageSeedGetenv is the environment reader provisionLineageWorktree hands
// resolveLineageSeed. It is a package-level var — the injected-getenv shape
// orphansweep uses for FISHHAWK_ORPHAN_SWEEP — so a test drives the opt-in
// without t.Setenv (which would forbid t.Parallel in the caller).
var lineageSeedGetenv = os.Getenv

// resolveLineageSeed picks the commit a FRESH lineage worktree is seeded from
// (#3973). By default that is the freshly fetched tip of the run's DECLARED
// base ref — main for a top-level run, the consolidated or wave base for a
// decomposition child — NOT the HEAD of the shared, mutable operator checkout.
// So the #1866 contamination class (a leftover unmerged commit, or a newer
// pulled main that is not an ancestor of a child's consolidated base, on the
// operator HEAD) is closed whenever the declared base is fetchable, and the
// lineage_seed_fallback line names the hosts where it is not.
//
// The steps, in order; the first that applies selects the operator-HEAD
// fallback with the named reason:
//
//	FISHHAWK_LINEAGE_SEED_FROM_HEAD == "1" → operator_opt_in
//	empty baseRef                          → base_ref_absent (nothing declared)
//	!remoteConfigured                      → remote_unconfigured (#1302 not wired)
//	remoteHasBranch error                  → base_query_failed (offline host)
//	remoteHasBranch false                  → base_ref_absent (never-pushed base)
//	fetchDiffBaseTip error, or a tip that  → fetch_failed
//	  is not a local commit (verifySeedCommit)
//
// Otherwise the seed is the fetched tip (source declared_base). The query and
// fetch use AMBIENT auth (token "" — the #1951 degrade contract): there is no
// token mint at provision time, and an auth failure lands on fetch_failed or
// base_query_failed, i.e. today's HEAD seed, never a hard failure. The fetch
// writes refs/remotes/origin/<base> in the shared repo but never moves the
// operator's HEAD or working tree.
//
// The fallback is the pre-#3973 path exactly: resolveHead ONCE (the pinned SHA
// closes the #1866 check-then-add TOCTOU), then verifySeedAncestry, whose
// *baseDivergenceError still maps to working_dir_diverged_from_base. The
// ancestry guard runs on the fallback ONLY — a seed that IS the base tip needs
// no ancestry proof. One lineage_seed_fallback {reason, base_ref} line is
// logged before the HEAD resolution, so a refusal also names why HEAD was used.
func resolveLineageSeed(ctx context.Context, repoDir, baseRef string, getenv func(string) string, logSink io.Writer) (seedSHA, source string, err error) {
	reason, detail := "", ""
	switch {
	case strings.TrimSpace(getenv(lineageSeedFromHeadEnvVar)) == "1":
		reason = "operator_opt_in"
	case baseRef == "":
		reason = "base_ref_absent"
	case !remoteConfigured(ctx, repoDir, gitops.DefaultRemote):
		reason = "remote_unconfigured"
	default:
		exists, qErr := remoteHasBranch(ctx, repoDir, gitops.DefaultRemote, baseRef, "")
		switch {
		case qErr != nil:
			reason, detail = "base_query_failed", qErr.Error()
		case !exists:
			reason = "base_ref_absent"
		default:
			tip, fErr := fetchDiffBaseTip(ctx, repoDir, gitops.DefaultRemote, baseRef, "")
			tip = strings.TrimSpace(tip)
			if fErr == nil {
				fErr = verifySeedCommit(ctx, repoDir, tip)
			}
			if fErr != nil {
				reason, detail = "fetch_failed", fErr.Error()
				break
			}
			return tip, lineageSeedSourceDeclaredBase, nil
		}
	}

	_, _ = fmt.Fprintf(logSink,
		`{"event":"lineage_seed_fallback","reason":%q,"base_ref":%q,"detail":%q}`+"\n", reason, baseRef, detail)

	// Resolve HEAD to a concrete commit ONCE and pin it: the same immutable
	// SHA is both checked by the seed-ancestry guard and handed to `git
	// worktree add`. Because the operator checkout is mutable, resolving the
	// symbolic "HEAD" twice (once in the guard, once at `worktree add`) would
	// open a TOCTOU window — HEAD could advance to a local-only commit in
	// between and seed the fresh worktree from the diverged commit the guard is
	// meant to prevent (#1866 concurrency). Pinning closes that window.
	headSHA, err := resolveHead(ctx, repoDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve HEAD: %w", err)
	}
	// #1866 seed-ancestry guard — on the operator-HEAD fallback only.
	if err := verifySeedAncestry(ctx, repoDir, headSHA, baseRef, logSink); err != nil {
		return "", "", err
	}
	return headSHA, lineageSeedSourceOperatorHead, nil
}

// verifySeedCommit proves a fetched base tip names a commit object present in
// repoDir before it is handed to `git worktree add`. A fetch that reported
// success but left no usable commit (an empty tip, or a SHA whose object is not
// local) is a failed fetch: resolveLineageSeed maps it to the fetch_failed
// fallback instead of failing the provision with an unresolvable seed.
func verifySeedCommit(ctx context.Context, repoDir, tip string) error {
	if tip == "" {
		return errors.New("fetch returned an empty base tip")
	}
	if err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", repoDir,
		"rev-parse", "--verify", "--quiet", tip+"^{commit}").Run(); err != nil {
		return fmt.Errorf("fetched base tip %s is not a commit in the local object store: %w", tip, gitErr(err))
	}
	return nil
}

// provisionLineageWorktree returns the absolute path to the lineage's
// worktree, creating it on first use and reusing it for every subsequent
// run that keys on the same root (decomposed-child sharing). The worktree
// is a detached checkout at <worktrees-dir>/run-<root>; downstream git ops
// re-derive their repo dir from cfg.workingDir, so relocating that one field
// into the returned path isolates the whole stage.
//
// baseRef is the declared PR base branch. A FRESH provision (not the reuse
// path) is seeded by resolveLineageSeed: the fetched tip of origin/<baseRef>
// by default, the operator HEAD behind verifySeedAncestry (#1866) only on a
// logged lineage_seed_fallback (#3973). The reuse path is exempt: a
// mid-lineage worktree's HEAD is legitimately the run branch, and its seed was
// chosen at first provision. Plan and implement stages share this call site,
// so both get the declared-base seed. Provisioning NEVER moves a reused
// worktree's HEAD: the pre-agent advances in lineagebase.go do, after this
// returns — the standalone implement advance (#3454) and the plan-revision
// advance on a revised run's plan dispatch (#4867).
func provisionLineageWorktree(ctx context.Context, repoDir, root, baseRef string, logSink io.Writer) (string, error) {
	if repoDir == "" {
		repoDir = "."
	}
	wtDir, err := worktreesDir(ctx, repoDir)
	if err != nil {
		return "", fmt.Errorf("provisionLineageWorktree: %w", err)
	}
	target := filepath.Join(wtDir, "run-"+root)

	// Decomposed-child reuse: a sibling child of the same parent already
	// provisioned this lineage's worktree. Reuse it so every child layers
	// onto the one shared branch in one tree.
	registered, err := listWorktreePaths(ctx, repoDir)
	if err != nil {
		return "", fmt.Errorf("provisionLineageWorktree: %w", err)
	}
	if isRegisteredWorktree(target, registered) {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_worktree_reused","root":%q,"path":%q}`+"\n", root, target)
		return target, nil
	}

	// Pick the seed — FRESH provisions only (the reuse return above exempts
	// mid-lineage stages and already-seeded siblings). The #1866 refusal is
	// returned unwrapped so its runner_failed detail stays byte-identical.
	seedSHA, source, err := resolveLineageSeed(ctx, repoDir, baseRef, lineageSeedGetenv, logSink)
	if err != nil {
		var bde *baseDivergenceError
		if errors.As(err, &bde) {
			return "", err
		}
		return "", fmt.Errorf("provisionLineageWorktree: %w", err)
	}

	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		return "", fmt.Errorf("provisionLineageWorktree: mkdir worktrees dir: %w", err)
	}
	// `git worktree add --detach <path> <seed-sha>` — the same pattern the
	// verify gate uses (main.go runVerifyCommittedTree), seeded from the
	// concrete SHA resolveLineageSeed chose (the fetched base tip, or the pinned
	// operator HEAD the ancestry guard checked). --detach avoids claiming a
	// branch; the run's own branch/commit work happens via the downstream
	// FreshFetchBase / checkoutChildBase / commit sequences in the worktree.
	if out, err := worktreeAdminGit(ctx, repoDir, logSink,
		"worktree", "add", "--detach", target, seedSHA); err != nil {
		return "", fmt.Errorf("provisionLineageWorktree: worktree add: %v: %s",
			err, strings.TrimSpace(string(out)))
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"lineage_worktree_created","root":%q,"path":%q}`+"\n", root, target)
	_, _ = fmt.Fprintf(logSink,
		`{"event":"lineage_worktree_seeded","root":%q,"base_ref":%q,"seed_sha":%q,"source":%q}`+"\n",
		root, baseRef, seedSHA, source)
	return target, nil
}

// listWorktreePaths enumerates the absolute paths of every worktree
// registered against repoDir's shared gitdir via
// `git worktree list --porcelain` (the `worktree <path>` records).
func listWorktreePaths(ctx context.Context, repoDir string) ([]string, error) {
	// Routed through the transient-retry wrapper (the enumeration race the add
	// path hits also afflicts this scan). logSink is io.Discard because
	// listWorktreePaths's signature is shared with out-of-package callers; the
	// retry itself — the load-bearing behavior — still fires, only its diagnostic
	// line is suppressed here. worktreeAdminGit uses CombinedOutput, so on failure
	// the captured output (stderr included) is carried in out rather than the
	// ExitError.Stderr gitErr reads — surface it directly instead.
	out, err := worktreeAdminGit(ctx, repoDir, io.Discard, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("worktree list: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			paths = append(paths, strings.TrimSpace(p))
		}
	}
	return paths, nil
}

// isRegisteredWorktree reports whether target is among the registered
// worktree paths, comparing canonicalized (symlink-resolved) paths so a
// macOS /var vs /private/var mismatch doesn't read a real reuse as a fresh
// provision.
func isRegisteredWorktree(target string, registered []string) bool {
	tr := canonPath(target)
	for _, p := range registered {
		if canonPath(p) == tr {
			return true
		}
	}
	return false
}

// canonPath resolves symlinks where possible, falling back to a cleaned
// path when the target doesn't yet exist on disk.
func canonPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// lineageLockPath is the lineage lockfile for root: run-<root>.lock under the
// repository's shared fishhawk-worktrees dir (worktreesDir). It only computes
// the path; it creates nothing. acquireLineageLock and the read-only
// `lineage-lock-status` subcommand (#5485) both derive the path here.
func lineageLockPath(ctx context.Context, repoDir, root string) (string, error) {
	wtDir, err := worktreesDir(ctx, repoDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(wtDir, "run-"+root+".lock"), nil
}

// acquireLineageLock serializes same-lineage stages with an O_EXCL
// lockfile keyed to the lineage root. Decomposition drives a lineage's
// stages strictly sequentially, so a held lock by a LIVE process means a
// concurrent same-lineage stage is racing the shared tree — fail loud
// (category-A) rather than corrupt it. A lock left by a CRASHED prior
// stage (pid no longer alive) is reclaimed and the acquire retried.
//
// The lockfile lives BESIDE the worktree under <worktrees-dir> (NOT inside
// it) so it can never be swept into the run's commit by the in-worktree
// `git add -A` / scoped staging — a file at the worktree root would be.
// It records pid + run id for diagnosis and is removed by the returned
// release func (deferred to stage end).
//
// A LIVE holder is no longer automatically legitimate (#2545). Before this
// function will signal anything it must PROVE the holder is an orphan of a
// CANCELLED run — see evictTerminalLockHolder, which owns the whole rule and
// refuses on every unprovable branch. client is the backend read that rule
// needs; nil selects the refuse branch, so the fail-loud behavior is exactly
// today's. When the holder IS proven and confirmed dead, its lockfile is
// reclaimed and the acquire retried. Anything else fails loud with an error
// naming the holder pid, its run id and its state, so an operator driving over
// HTTP MCP can diagnose the wedge without ps.
//
// The lock path comes from lineageLockPath, the single lock-path definition
// this acquirer shares with the read-only `lineage-lock-status` subcommand
// (#5485), so the host dispatcher's probe reads the very file acquired here.
func acquireLineageLock(ctx context.Context, repoDir, root, runID string, client runStateClient, logSink io.Writer) (func(), error) {
	lockPath, err := lineageLockPath(ctx, repoDir, root)
	if err != nil {
		return nil, fmt.Errorf("acquireLineageLock: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("acquireLineageLock: mkdir worktrees dir: %w", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n%s\n", os.Getpid(), runID)
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquireLineageLock: open lock: %w", err)
		}
		pid := readLockPID(lockPath)
		if pid > 0 && processAlive(pid) {
			// A LIVE holder: evict it ONLY if it is provably an orphaned runner
			// of a cancelled run. Every unprovable branch refuses, leaving the
			// holder and its lockfile untouched (#2545).
			holderRunID := readLockRunID(lockPath)
			holderState, evictErr := evictTerminalLockHolder(ctx, lockPath, root, pid, client, logSink)
			if evictErr != nil {
				if holderRunID == "" {
					holderRunID = "unknown"
				}
				if holderState == "" {
					holderState = "unknown"
				}
				return nil, fmt.Errorf(
					"acquireLineageLock: lineage %s already locked by live pid %d "+
						"(run %s, state %s): %w — a concurrent same-lineage stage must run "+
						"sequentially; if pid %d is an orphaned runner, cancel run %s and retry, "+
						"or kill pid %d by hand",
					root, pid, holderRunID, holderState, evictErr, pid, holderRunID, pid)
			}
			// Evicted: the holder's run was cancelled and the process is
			// confirmed dead. Fall through to reclaim its lockfile and retry.
		} else {
			// Stale lock from a crashed prior stage — reclaim and retry once.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"lineage_lock_reclaimed","root":%q,"stale_pid":%d}`+"\n", root, pid)
		}
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("acquireLineageLock: reclaim stale lock: %w", err)
		}
	}
	return nil, fmt.Errorf("acquireLineageLock: lineage %s lock still contended after reclaim", root)
}

const (
	// worktreeAdminLockName is the single per-gitdir lockfile that serializes
	// cross-lineage worktree-admin operations. It sits BESIDE the worktrees
	// under <worktrees-dir> (never inside a worktree), so it is never swept
	// into a run's commit — the same placement invariant as the lineage lock
	// and the run-id sidecar.
	worktreeAdminLockName = ".worktree-admin.lock"
	// worktreeAdminLockMaxWait bounds how long acquireWorktreeAdminLock blocks
	// on a LIVE holder before returning an actionable timeout error rather
	// than hanging the stage forever.
	worktreeAdminLockMaxWait = 30 * time.Second
	// worktreeAdminLockBackoff is the poll interval between contended acquire
	// attempts.
	worktreeAdminLockBackoff = 25 * time.Millisecond
)

// acquireWorktreeAdminLock serializes the cross-lineage worktree-admin
// critical section — the provision-time sweep (`git worktree remove
// --force`) plus the `git worktree list`/`add` ops — against the repo's
// shared gitdir.
//
// Cross-lineage safety decision (#1181, issue option (b)): git's
// worktree-admin subcommands are NOT a documented mutual-exclusion contract
// across concurrent invocations on a shared gitdir, and whatever internal
// locking they take varies by git version. Rather than audit git internals
// and depend on those version-specific guarantees (option (a)), we add our
// own deterministic, version-independent serialization here: a sibling run
// of a DIFFERENT lineage can no longer interleave a `git worktree remove
// --force` of a terminal lineage with another lineage's `git worktree
// add`/`list` on the same gitdir.
//
// Unlike acquireLineageLock — which fails LOUD because same-lineage
// concurrency is a decomposition bug — cross-lineage concurrent provisions
// are the feature's EXPECTED steady state on a multi-run host, so this lock
// BLOCKS rather than fails: it retries on contention with a short backoff,
// reclaims a stale lock whose recorded pid is no longer alive, and is
// bounded by a max-wait (and the caller's context deadline) so a wedged
// holder yields an actionable error instead of hanging the stage forever.
// The caller MUST hold it ONLY around the fast sweep+provision critical
// section (acquire before the sweep, release the moment provision returns,
// before the long stage).
//
// Records os.Getpid() on the first line (the format readLockPID parses) for
// diagnosis. The returned release func removes the lockfile.
func acquireWorktreeAdminLock(ctx context.Context, repoDir string, logSink io.Writer) (func(), error) {
	wtDir, err := worktreesDir(ctx, repoDir)
	if err != nil {
		return nil, fmt.Errorf("acquireWorktreeAdminLock: %w", err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		return nil, fmt.Errorf("acquireWorktreeAdminLock: mkdir worktrees dir: %w", err)
	}
	lockPath := filepath.Join(wtDir, worktreeAdminLockName)
	deadline := time.Now().Add(worktreeAdminLockMaxWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquireWorktreeAdminLock: open lock: %w", err)
		}
		// Contended. Reclaim a lock whose recorded holder has died (a crashed
		// prior stage), else back off and retry until the bounded deadline.
		pid := readLockPID(lockPath)
		if pid <= 0 || !processAlive(pid) {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"worktree_admin_lock_reclaimed","stale_pid":%d}`+"\n", pid)
			if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return nil, fmt.Errorf("acquireWorktreeAdminLock: reclaim stale lock: %w", rmErr)
			}
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"acquireWorktreeAdminLock: worktree-admin lock held by live pid %d "+
					"still contended after %s max-wait", pid, worktreeAdminLockMaxWait)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("acquireWorktreeAdminLock: %w", ctx.Err())
		case <-time.After(worktreeAdminLockBackoff):
		}
	}
}

// readLockPID reads the pid recorded on the first line of a lockfile.
// Returns 0 when the file is unreadable or the line is not an integer.
func readLockPID(lockPath string) int {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return 0
	}
	line := data
	if i := strings.IndexByte(string(data), '\n'); i >= 0 {
		line = data[:i]
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(line)))
	if err != nil {
		return 0
	}
	return pid
}

// processAlive reports whether a process with the given pid currently
// exists, using signal 0 (the portable liveness probe on unix): a nil
// error means alive, EPERM means alive-but-not-ours, and ESRCH/finished
// means dead.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// lineageRunIDPath returns the sidecar path that records a lineage root's
// FULL run id beside its worktree. It lives in <worktrees-dir> next to the
// `run-<root>` worktree and the `run-<root>.lock` lock — never inside the
// worktree, so it can't be swept into a run's commit.
func lineageRunIDPath(wtDir, root string) string {
	return filepath.Join(wtDir, "run-"+root+".runid")
}

// writeLineageRunID records the lineage root's FULL run id beside its
// worktree so a later sweepTerminalWorktrees can resolve the short
// `run-<root>` directory name back to the run id the backend's
// lineage_complete read takes. Best-effort: a write failure logs a
// degradation event and never fails the stage — the only consequence is
// that this lineage's worktree won't be reclaimable by short-id lookup
// (it stays under .git, invisible to git status).
func writeLineageRunID(ctx context.Context, repoDir, root, fullRunID string, logSink io.Writer) {
	wtDir, err := worktreesDir(ctx, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_runid_write_degraded","root":%q,"detail":%q}`+"\n", root, err.Error())
		return
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_runid_write_degraded","root":%q,"detail":%q}`+"\n", root, err.Error())
		return
	}
	if err := os.WriteFile(lineageRunIDPath(wtDir, root), []byte(fullRunID+"\n"), 0o644); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_runid_write_degraded","root":%q,"detail":%q}`+"\n", root, err.Error())
	}
}

// readLineageRunID reads the full run id recorded by writeLineageRunID,
// returning "" when the sidecar is absent or unreadable.
func readLineageRunID(wtDir, root string) string {
	data, err := os.ReadFile(lineageRunIDPath(wtDir, root))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// runIDRe matches a canonical-UUID-shaped run id (8-4-4-4-12 hex). It is
// intentionally shape-only, not a strict RFC-4122 version/variant check:
// the goal is to reject non-UUID fixture roots (e.g. "rid") before any
// backend call, and every real fishhawk run id the sidecar records is a
// canonical UUID.
var runIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// looksLikeRunID reports whether s has the canonical-UUID shape a real run
// id carries. A non-UUID sidecar value means the worktree is a leftover
// test fixture, not a real run, so it must be pruned locally rather than
// sent to the backend (which would 400 on an invalid run id).
func looksLikeRunID(s string) bool {
	return runIDRe.MatchString(s)
}

// pruneStaleWorktree removes a worktree the sweep has proven reclaimable
// (a non-run fixture root, or a run the backend definitively reports
// absent) and clears its sidecar, lock and agent-session ledger so the dir
// goes quiet. Best-effort: on a `git worktree remove` failure it logs one
// worktree_sweep_degraded line and leaves the entry; on success it removes the run-id sidecar, the
// run-<root>.lock and the run-<root>.agent-sessions.json ledger (#4089) and
// logs exactly one lineage_worktree_pruned line.
func pruneStaleWorktree(ctx context.Context, repoDir, wtDir, root, path, reason string, logSink io.Writer) {
	if out, err := worktreeAdminGit(ctx, repoDir, logSink,
		"worktree", "remove", "--force", path); err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"worktree_sweep_degraded","root":%q,"reason":%q,"detail":%q}`+"\n",
			root, reason, strings.TrimSpace(string(out)))
		return
	}
	_ = os.Remove(lineageRunIDPath(wtDir, root))
	_ = os.Remove(filepath.Join(wtDir, "run-"+root+".lock"))
	_ = os.Remove(agentSessionLedgerPath(wtDir, root))
	_, _ = fmt.Fprintf(logSink,
		`{"event":"lineage_worktree_pruned","root":%q,"reason":%q,"path":%q}`+"\n", root, reason, path)
}

// sweepTerminalWorktrees reclaims any lineage worktree whose root run the
// backend reports terminal-with-all-children-terminal (lineage_complete),
// the host-side half of the #1137 teardown contract: fishhawkd is the
// authority on lineage terminality (it can't reach the operator's
// filesystem), so the runner performs the physical `git worktree remove`
// lazily at the next provision. A worktree for a terminal lineage
// therefore lingers until the next run on this host — acceptable: it lives
// under .git, is invisible to git status, and is cheap.
//
// Called at provision start (before adding the new worktree). Entirely
// best-effort: a missing run-id sidecar, a backend error, or a git error
// logs a degradation event and is skipped — the sweep never fails the
// stage, and never removes a worktree it can't prove is reclaimable.
func sweepTerminalWorktrees(ctx context.Context, repoDir string, client lineageStatusClient, logSink io.Writer) {
	if client == nil {
		return
	}
	if repoDir == "" {
		repoDir = "."
	}
	wtDir, err := worktreesDir(ctx, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"worktree_sweep_degraded","detail":%q}`+"\n", err.Error())
		return
	}
	paths, err := listWorktreePaths(ctx, repoDir)
	if err != nil {
		_, _ = fmt.Fprintf(logSink,
			`{"event":"worktree_sweep_degraded","detail":%q}`+"\n", err.Error())
		return
	}
	canonWTDir := canonPath(wtDir)
	for _, p := range paths {
		// Only sweep worktrees under our fishhawk-worktrees dir — never
		// the operator's main checkout or an unrelated worktree.
		if filepath.Dir(canonPath(p)) != canonWTDir {
			continue
		}
		root, ok := strings.CutPrefix(filepath.Base(p), "run-")
		if !ok {
			continue
		}
		fullID := readLineageRunID(wtDir, root)
		if fullID == "" {
			// No sidecar → can't resolve the short name to a run id; leave
			// the worktree rather than guess.
			continue
		}
		if !looksLikeRunID(fullID) {
			// A non-UUID sidecar (e.g. a "rid" test fixture) can never be a
			// real run — prune it locally and NEVER query the backend (a
			// non-UUID run id would 400).
			pruneStaleWorktree(ctx, repoDir, wtDir, root, p, "non_run_root", logSink)
			continue
		}
		complete, err := client.RunLineageComplete(ctx, fullID)
		if err != nil {
			if errors.Is(err, upload.ErrNotFound) {
				// The backend definitively reports this run absent (deleted or
				// never created) → the worktree is orphaned. Prune once instead
				// of re-degrading on every runner start.
				pruneStaleWorktree(ctx, repoDir, wtDir, root, p, "run_not_found", logSink)
				continue
			}
			// Any other error may be transient — best-effort: log and leave
			// the worktree.
			_, _ = fmt.Fprintf(logSink,
				`{"event":"worktree_sweep_degraded","root":%q,"detail":%q}`+"\n", root, err.Error())
			continue
		}
		if !complete {
			continue
		}
		if out, err := worktreeAdminGit(ctx, repoDir, logSink,
			"worktree", "remove", "--force", p); err != nil {
			_, _ = fmt.Fprintf(logSink,
				`{"event":"worktree_sweep_degraded","root":%q,"detail":%q}`+"\n",
				root, strings.TrimSpace(string(out)))
			continue
		}
		// Worktree gone — remove its sidecar, lock and agent-session ledger
		// (#4089) so the dir is clean and no session pointer outlives it.
		_ = os.Remove(lineageRunIDPath(wtDir, root))
		_ = os.Remove(filepath.Join(wtDir, "run-"+root+".lock"))
		_ = os.Remove(agentSessionLedgerPath(wtDir, root))
		_, _ = fmt.Fprintf(logSink,
			`{"event":"lineage_worktree_swept","root":%q,"path":%q}`+"\n", root, p)
	}
}

// gitErr enriches an *exec.ExitError with its captured stderr so a git
// failure produces an actionable message rather than a bare exit status.
func gitErr(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}
