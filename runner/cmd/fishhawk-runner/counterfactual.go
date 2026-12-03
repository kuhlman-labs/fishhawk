package main

// Runner-executed, plan-declared counterfactuals (E85.3 / #4143, Tier 2a).
//
// After an implement (or fix-up) pass's committed-tree verify gate passes, the
// runner executes each counterfactual the approved plan declared against a
// SCRATCH clone of the verified head — never the lineage worktree — and records
// one counterfactual_observed event per delivered spec. The per-spec execution
// (executeCounterfactual) returns a typed observation with no agent.Event or
// trace dependency, so a later battery (#4300) can call it directly; only
// runPlanCounterfactuals wraps the observations into trace events, and
// gate_evidence folds the observations it RETURNS, never a stream event.
//
// A spec RUNS UNTRUSTED REPOSITORY CODE in the clone (its baseline and mutated
// `go test`), and the clone's `.git` lives inside that writable tree, so a
// malicious baseline can append to <clone>/.git/config or plant
// <clone>/.git/info/attributes. HOST git run against a poisoned clone is a
// container-to-host escape: a relative core.worktree redirects a
// `git checkout`/`clean` out of the mount, and a filter.<x>.smudge/clean plus a
// "* filter=<x>" attribute runs a planted command on the host (gitops.HardeningArgs
// neutralizes hooks and fsmonitor, but not those). Two defenses close it (H1):
// each spec gets a FRESH clone — the phase re-materializes from the trusted
// lineage worktree between specs with os.RemoveAll + MaterializeClone instead
// of restoring the used clone with git, so spec N+1 never touches spec N's
// clone with git; and the one git call that must run after untrusted execution,
// the patch-form `git apply`, runs through cfGitApply under a GIT_DIR OUTSIDE
// the clone with the clone's config and attributes pinned off, refusing unless
// <clone>/.git is the runner's own directory. That GIT_DIR is minted FRESH and
// empty for every invocation and removed on every exit (#4360), so a
// repository a baseline plants at a predictable scratch path is never opened,
// and the git child gets the default-deny gate env rather than the runner's
// own: no config source that could define a smudge/clean driver is read, so a
// work-tree `filter=` attribute is inert.
//
// Classification reads the `go test -json` (test2json) action stream and the
// gate exec disposition, never free text, and an unmutated baseline must be
// GREEN before the mutated run counts — so an environment failure can never
// masquerade as RED. Long-form contract: runner/README.md § "Plan-declared
// counterfactuals".

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// Counterfactual phase bounds (approved plan step 8 / binding condition C4).
const (
	// counterfactualRunTimeout bounds ONE go test (or go list) run.
	counterfactualRunTimeout = 5 * time.Minute
	// counterfactualPhaseBudget bounds the whole phase: a spec not STARTED
	// inside it is recorded timeout/phase_budget_exhausted.
	counterfactualPhaseBudget = 20 * time.Minute
	// counterfactualLockWait is scripts/test's runner wait budget
	// (VERIFY_LOCK_WAIT_SECONDS) at its poll interval.
	counterfactualLockWait = 600 * time.Second
	counterfactualLockPoll = 2 * time.Second
	// counterfactualLockReacquireDelay (C4) is the minimum gap between
	// releasing the verify lock and taking it again, so a polling
	// scripts/test runner holder can claim it in between.
	counterfactualLockReacquireDelay = 5 * time.Second
)

// Observation vocabulary. Observed is red | green | timeout | error; Baseline
// adds skipped (no baseline ran).
const (
	cfOutcomeRed     = "red"
	cfOutcomeGreen   = "green"
	cfOutcomeTimeout = "timeout"
	cfOutcomeError   = "error"
	cfOutcomeSkipped = "skipped"
)

// Closed reason vocabulary (empty for red and green).
const (
	cfReasonInvalidSpec        = "invalid_spec"
	cfReasonNoVerifiedTree     = "no_verified_tree"
	cfReasonCloneFailed        = "clone_failed"
	cfReasonRestoreFailed      = "restore_failed"
	cfReasonControlNotBuilt    = "control_not_built"
	cfReasonMutationNotApplied = "mutation_not_applied"
	cfReasonMutationAmbiguous  = "mutation_ambiguous"
	cfReasonMutationOutside    = "mutation_outside_control_path"
	cfReasonBaselineNotGreen   = "baseline_not_green"
	cfReasonBuildFailed        = "build_failed"
	cfReasonNoTestsMatched     = "no_tests_matched"
	cfReasonTestCommandFailed  = "test_command_failed"
	cfReasonGateRefused        = "gate_refused"
	cfReasonGateUnavailable    = "gate_unavailable"
	cfReasonLockUnavailable    = "verify_lock_unavailable"
	cfReasonPhaseBudget        = "phase_budget_exhausted"
)

// errVerifyLockUnavailable is the bounded-wait expiry: a holder kept the lock
// for the whole budget. The Go side never prunes or steals.
var errVerifyLockUnavailable = errors.New("verify lock held for the whole wait budget")

// counterfactualExecutor carries the seams and bounds one counterfactual
// phase runs under. Zero values are never used: newCounterfactualExecutor
// fills the production defaults and tests override single fields.
type counterfactualExecutor struct {
	// lockPath is the PRIMARY repository's verify lock; "" when it could not
	// be resolved, which records error/verify_lock_unavailable rather than
	// running unlocked.
	lockPath       string
	pid            int
	runTimeout     time.Duration
	phaseBudget    time.Duration
	lockWait       time.Duration
	lockPoll       time.Duration
	reacquireDelay time.Duration
	// exec is the gate exec seam (runBoundedGateArgvDisposed in production):
	// sanitized env, process-group kill, container path when selected.
	exec func(ctx context.Context, argv []string, dir, lintCacheDir string, timeout time.Duration) (string, int, gateDisposition)
	// materialize builds the scratch clone (materializeGateCheckout).
	materialize func(ctx context.Context, repoDir, headSHA, parent string) (string, error)
	now         func() time.Time
	lastRelease time.Time
	// phaseCleanupDir is the runner-owned phase directory the last
	// runCounterfactualPhase created ("" when it created none). Its name is
	// runner-minted, so it is safe to log.
	phaseCleanupDir string
	// phaseCleanupErr is the error of that phase directory's final removal
	// (nil when it was removed, or no phase ran). runPlanCounterfactualsWith
	// surfaces it as a counterfactual_cleanup_failed log line and trace event.
	phaseCleanupErr error
}

func newCounterfactualExecutor(ctx context.Context, repoDir string) *counterfactualExecutor {
	lockPath, _ := verifyLockPathFor(ctx, repoDir)
	return &counterfactualExecutor{
		lockPath:       lockPath,
		pid:            os.Getpid(),
		runTimeout:     counterfactualRunTimeout,
		phaseBudget:    counterfactualPhaseBudget,
		lockWait:       counterfactualLockWait,
		lockPoll:       counterfactualLockPoll,
		reacquireDelay: counterfactualLockReacquireDelay,
		exec: func(ctx context.Context, argv []string, dir, lintCacheDir string, timeout time.Duration) (string, int, gateDisposition) {
			return runBoundedGateArgvDisposed(ctx, argv, dir, lintCacheDir, timeout)
		},
		materialize: materializeGateCheckout,
		now:         time.Now,
	}
}

// runPlanCounterfactuals is the main.go entry point: it executes every
// delivered spec against a scratch clone of the verified head and returns
// exactly one observation per spec plus its counterfactual_observed trace
// event (none for zero specs, so gate_evidence stays byte-identical). The
// caller hands the OBSERVATIONS to composeGateEvidence as a runner-owned
// runnerCounterfactualObservations record; the events are trace-only, so a
// counterfactual_observed line in the agent's stream can neither shadow nor
// displace them (the gate_isolation precedent).
// The verified head is the LAST verify_run head whose tree equals
// verifiedTreeSHA — the tree the PR head carries; when there is none every
// spec records error/no_verified_tree.
func runPlanCounterfactuals(ctx context.Context, cfg config, repoDir string, events []agent.Event, verifiedTreeSHA string, specs []upload.CounterfactualSpec, logSink io.Writer) ([]agent.Event, []counterfactualObservationEvidence) {
	if len(specs) == 0 {
		return nil, nil
	}
	return runPlanCounterfactualsWith(ctx, cfg, newCounterfactualExecutor(ctx, repoDir), repoDir, events, verifiedTreeSHA, specs, logSink)
}

// runPlanCounterfactualsWith is runPlanCounterfactuals on a caller-supplied
// executor (the test seam). A phase directory whose final removal failed is
// surfaced as ONE counterfactual_cleanup_failed log line plus trace event
// carrying the runner-owned phase directory and the failure's op and errno
// only (cfCleanupDetail) — never the failing path, whose components a
// baseline names. It is a trace-only kind: not folded into gate_evidence and
// not an audit category.
func runPlanCounterfactualsWith(ctx context.Context, cfg config, x *counterfactualExecutor, repoDir string, events []agent.Event, verifiedTreeSHA string, specs []upload.CounterfactualSpec, logSink io.Writer) ([]agent.Event, []counterfactualObservationEvidence) {
	// The plan and the backend ingest both cap counterfactuals at
	// gateEvidenceCounterfactualCap (8); a longer delivery is never executed
	// past it, so the phase cannot spend budget on observations nothing keeps.
	if len(specs) > gateEvidenceCounterfactualCap {
		logEvent(logSink, "counterfactual_specs_truncated", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID,
			"delivered": fmt.Sprint(len(specs)), "executed": fmt.Sprint(gateEvidenceCounterfactualCap),
		})
		specs = specs[:gateEvidenceCounterfactualCap]
	}
	head, tree := lastVerifyRunHead(events)
	if verifiedTreeSHA == "" || tree != verifiedTreeSHA {
		head, tree = "", ""
	}
	obs := runCounterfactualPhase(ctx, x, repoDir, head, tree, specs)
	out := make([]agent.Event, 0, len(obs)+1)
	for _, o := range obs {
		logEvent(logSink, "counterfactual_observed", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID,
			"index": fmt.Sprint(o.Index), "control_path": o.ControlPath,
			"baseline": o.Baseline, "observed": o.Observed, "reason": o.Reason,
		})
		out = append(out, counterfactualObservedEvent(cfg, o))
	}
	if x.phaseCleanupErr != nil {
		detail := cfCleanupDetail(x.phaseCleanupErr)
		logEvent(logSink, "counterfactual_cleanup_failed", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID,
			"phase_dir": x.phaseCleanupDir, "detail": detail,
		})
		out = append(out, agent.Event{
			Kind: "counterfactual_cleanup_failed",
			Payload: agent.MakePayload(map[string]any{
				"run_id": cfg.runID, "stage_id": cfg.stageID,
				"phase_dir": x.phaseCleanupDir, "detail": detail,
			}),
		})
	}
	return out, obs
}

// cfCleanupDetail renders a removal error as its operation and errno text
// only. The failing path of a *fs.PathError is dropped: it lies under the
// clone, where a baseline chose the names, so it never reaches a log or the
// trace. Any other error renders as a fixed string.
func cfCleanupDetail(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Op + ": " + pe.Err.Error()
	}
	return "remove failed"
}

// runCounterfactualPhase executes specs strictly sequentially and returns
// exactly one observation per spec, in spec order. Each spec runs against a
// FRESH clone of headSHA (never repoDir's working tree): the phase materializes
// one, executes a spec, then — because that spec ran untrusted repository code
// in the clone and may have poisoned its <clone>/.git — re-materializes a clean
// clone from the trusted lineage worktree for the NEXT spec (os.RemoveAll +
// x.materialize), never restoring the used clone with host git (H1). A removal
// that fails, or a re-materialize that fails, leaves no clean tree for the
// remaining specs, so they record error/restore_failed instead of running on a
// stale or poisoned one; a failed removal is checked explicitly and never
// reaches x.materialize (#4360). The last clone is removed with the parent at
// the end, and that removal's error is recorded on x for the caller to surface.
func runCounterfactualPhase(ctx context.Context, x *counterfactualExecutor, repoDir, headSHA, treeSHA string, specs []upload.CounterfactualSpec) []counterfactualObservationEvidence {
	x.phaseCleanupDir, x.phaseCleanupErr = "", nil
	out := make([]counterfactualObservationEvidence, 0, len(specs))
	all := func(observed, reason string) []counterfactualObservationEvidence {
		for _, s := range specs {
			o := x.baseObservation(s, headSHA, treeSHA)
			o.Observed, o.Reason = observed, reason
			out = append(out, o)
		}
		return out
	}
	if headSHA == "" {
		return all(cfOutcomeError, cfReasonNoVerifiedTree)
	}
	parent, err := os.MkdirTemp("", "fishhawk-counterfactual-")
	if err != nil {
		return all(cfOutcomeError, cfReasonCloneFailed)
	}
	x.phaseCleanupDir = parent
	defer func() {
		if err := os.RemoveAll(parent); err != nil {
			x.phaseCleanupErr = err
		}
	}()
	clone, err := x.materialize(ctx, repoDir, headSHA, parent)
	if err != nil {
		return all(cfOutcomeError, cfReasonCloneFailed)
	}
	phaseStart := x.now()
	cloneBroken := false
	for i, s := range specs {
		o := x.baseObservation(s, headSHA, treeSHA)
		switch {
		case cloneBroken:
			o.Observed, o.Reason = cfOutcomeError, cfReasonRestoreFailed
		case x.now().Sub(phaseStart) >= x.phaseBudget:
			o.Observed, o.Reason = cfOutcomeTimeout, cfReasonPhaseBudget
		default:
			o = x.executeCounterfactual(ctx, clone, parent, headSHA, treeSHA, s)
			if i < len(specs)-1 {
				// Discard the (possibly poisoned) clone with a pure-filesystem
				// RemoveAll — never host git, which a planted core.worktree or
				// filter would subvert — and clone afresh from the trusted
				// source for the next spec. A removal that fails leaves the
				// used clone in place, so the next spec must not run at all.
				if err := os.RemoveAll(clone); err != nil {
					cloneBroken = true
				} else if clone, err = x.materialize(ctx, repoDir, headSHA, parent); err != nil {
					cloneBroken = true
				}
			}
		}
		out = append(out, o)
	}
	return out
}

func (x *counterfactualExecutor) baseObservation(s upload.CounterfactualSpec, headSHA, treeSHA string) counterfactualObservationEvidence {
	return counterfactualObservationEvidence{
		Index:          s.Index,
		ControlPath:    s.ControlPath,
		TestRun:        s.TestRun,
		TestPackage:    s.TestPackage,
		HeadSHA:        headSHA,
		TreeSHA:        treeSHA,
		Baseline:       cfOutcomeSkipped,
		TimeoutSeconds: int(x.runTimeout / time.Second),
	}
}

// executeCounterfactual runs ONE spec in clone (a clean checkout of headSHA)
// and returns its typed observation. It is the battery-callable unit (C5): no
// agent.Event, no trace. scratch is a directory OUTSIDE clone for the patch
// file and lint cache. The caller restores clone afterwards.
func (x *counterfactualExecutor) executeCounterfactual(ctx context.Context, clone, scratch, headSHA, treeSHA string, s upload.CounterfactualSpec) counterfactualObservationEvidence {
	start := x.now()
	// Trim control_path ONCE, before every check below (validation, the C2
	// walk, C6, the patch confinement and the mutation itself), as the
	// backend's plan validation does.
	s.ControlPath = strings.TrimSpace(s.ControlPath)
	o := x.baseObservation(s, headSHA, treeSHA)
	finish := func(observed, reason string) counterfactualObservationEvidence {
		o.Observed, o.Reason = observed, reason
		o.DurationMS = x.now().Sub(start).Milliseconds()
		return o
	}
	if !validCounterfactualSpec(s) {
		return finish(cfOutcomeError, cfReasonInvalidSpec)
	}
	// C2: every component of control_path must be a real (non-symlink)
	// directory/file inside the clone before anything runs. The baseline below
	// executes repository code, so applyCounterfactualMutation re-walks it at
	// the mutation boundary too.
	if _, err := containedControlFile(clone, s.ControlPath); err != nil {
		return finish(cfOutcomeError, cfReasonInvalidSpec)
	}
	runDir, pkgArg, err := resolveCounterfactualPackage(clone, s.TestPackage)
	if err != nil {
		return finish(cfOutcomeError, cfReasonInvalidSpec)
	}
	lintCache := filepath.Join(scratch, "golangci-lint-cache")

	// C6: a control the matched packages do not compile reads as a false
	// GREEN, so prove it is built before running anything.
	if observed, reason := x.controlBuilt(ctx, clone, runDir, pkgArg, s.ControlPath, lintCache); observed != "" {
		return finish(observed, reason)
	}

	baseline, baseReason := x.goTest(ctx, runDir, pkgArg, s.TestRun, lintCache)
	o.Baseline = baseline
	if baseline != cfOutcomeGreen {
		switch baseReason {
		case cfReasonLockUnavailable, cfReasonGateRefused, cfReasonGateUnavailable:
			return finish(cfOutcomeError, baseReason)
		}
		return finish(cfOutcomeError, cfReasonBaselineNotGreen)
	}

	sum, reason := applyCounterfactualMutation(ctx, clone, scratch, s)
	if reason != "" {
		return finish(cfOutcomeError, reason)
	}
	o.MutationSHA256 = sum

	observed, mReason := x.goTest(ctx, runDir, pkgArg, s.TestRun, lintCache)
	return finish(observed, mReason)
}

// validCounterfactualSpec re-validates a delivered spec (the backend validated
// the plan, but the runner never trusts the wire): a contained relative
// control path (trimmed first, so padding cannot hide a `_test.go` suffix),
// exactly one well-formed mutation form, a non-blank selector and package,
// and expect == red.
func validCounterfactualSpec(s upload.CounterfactualSpec) bool {
	control := strings.TrimSpace(s.ControlPath)
	if !containedRelPath(control) || strings.HasSuffix(control, "_test.go") {
		return false
	}
	if strings.TrimSpace(s.TestRun) == "" || strings.TrimSpace(s.TestPackage) == "" || s.Expect != "red" {
		return false
	}
	switch s.MutationKind {
	case upload.CounterfactualMutationReplace:
		return s.Find != "" && s.Patch == "" && s.Replace != s.Find
	case upload.CounterfactualMutationPatch:
		return strings.TrimSpace(s.Patch) != "" && s.Find == "" && s.Replace == ""
	}
	return false
}

// containedRelPath reports whether p is a clean, relative, slash-separated
// path with no `..` segment and no backslash.
func containedRelPath(p string) bool {
	if strings.TrimSpace(p) == "" || strings.Contains(p, `\`) || strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// containedControlFile is binding condition C2, two independent layers: the
// component walk (lstatControlComponents) and the resolved-path containment
// (controlResolvesInsideClone). Either refusing refuses. It returns the
// absolute control path.
func containedControlFile(clone, rel string) (string, error) {
	abs, err := lstatControlComponents(clone, rel)
	if err != nil {
		return "", err
	}
	if err := controlResolvesInsideClone(clone, abs); err != nil {
		return "", err
	}
	return abs, nil
}

// lstatControlComponents Lstats EVERY component of rel under clone, refusing
// any symlink component (even one resolving inside the clone), a
// non-directory intermediate, or a non-regular leaf. It returns the absolute
// (lexical) control path.
func lstatControlComponents(clone, rel string) (string, error) {
	parts := strings.Split(filepath.Clean(filepath.FromSlash(rel)), string(filepath.Separator))
	cur := clone
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", fmt.Errorf("control path %q: bad component %q", rel, p)
		}
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("control path %q: component %q is a symlink", rel, p)
		}
		last := i == len(parts)-1
		if !last && !fi.IsDir() {
			return "", fmt.Errorf("control path %q: component %q is not a directory", rel, p)
		}
		if last && !fi.Mode().IsRegular() {
			return "", fmt.Errorf("control path %q is not a regular file", rel)
		}
	}
	return cur, nil
}

// controlResolvesInsideClone requires abs's EvalSymlinks result to stay
// inside clone's (so a clone root reached through a symlink, as /var ->
// /private/var is on macOS, still matches). This is DEFENSE IN DEPTH behind
// lstatControlComponents: that walk already refused every symlink component,
// so by the time this runs a control resolving outside the clone is reachable
// only in a walk->EvalSymlinks TOCTOU window (a component swapped to a symlink
// between the two calls); the os.Root the find/replace mutation goes through is
// the authority that closes that window on the write itself.
func controlResolvesInsideClone(clone, abs string) error {
	realClone, err := filepath.EvalSymlinks(clone)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	r, err := filepath.Rel(realClone, real)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return fmt.Errorf("control path %q resolves outside the clone", abs)
	}
	return nil
}

// resolveCounterfactualPackage maps tests.package onto a run directory and a
// `./`-anchored package argument. A clone with a root go.work or go.mod runs
// from the clone root (so the container path, which mounts only the run
// directory, still sees the whole workspace); otherwise it runs from the
// nearest go.mod above the package, with the package made relative to it.
// The `./` anchor is load-bearing: it keeps a bare path from being read as an
// import path and a leading `-` from being read as a flag.
func resolveCounterfactualPackage(clone, pkg string) (runDir, pkgArg string, err error) {
	p := strings.TrimSpace(pkg)
	p = strings.TrimPrefix(p, "./")
	if p == "" {
		p = "."
	}
	if p != "." && p != "..." && !containedRelPath(p) {
		return "", "", fmt.Errorf("package %q is not a contained relative path", pkg)
	}
	recursive := p == "..." || strings.HasSuffix(p, "/...")
	base := strings.TrimSuffix(strings.TrimSuffix(p, "..."), "/")
	if base == "" {
		base = "."
	}
	anchor := func(rel string) string {
		rel = filepath.ToSlash(rel)
		arg := "./" + rel
		if rel == "." {
			arg = "."
		}
		if recursive {
			if rel == "." {
				return "./..."
			}
			return arg + "/..."
		}
		return arg
	}
	if fileExists(filepath.Join(clone, "go.work")) || fileExists(filepath.Join(clone, "go.mod")) {
		return clone, anchor(base), nil
	}
	dir := filepath.Join(clone, filepath.FromSlash(base))
	for {
		if fileExists(filepath.Join(dir, "go.mod")) {
			rel, rerr := filepath.Rel(dir, filepath.Join(clone, filepath.FromSlash(base)))
			if rerr != nil {
				return "", "", rerr
			}
			return dir, anchor(rel), nil
		}
		if dir == clone {
			return "", "", fmt.Errorf("no go.mod above package %q", pkg)
		}
		dir = filepath.Dir(dir)
		if !strings.HasPrefix(dir, clone) {
			return "", "", fmt.Errorf("no go.mod above package %q", pkg)
		}
	}
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// controlImportPath is the import path of the package directory holding
// control (from the nearest go.mod's module directive, read on the HOST side
// so the container path's mount location never matters).
func controlImportPath(clone, control string) (string, error) {
	pkgDir := filepath.Join(clone, filepath.FromSlash(filepath.ToSlash(filepath.Dir(control))))
	dir := pkgDir
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			mod := modfile.ModulePath(data)
			if mod == "" {
				return "", fmt.Errorf("go.mod in %s has no module directive", dir)
			}
			rel, rerr := filepath.Rel(dir, pkgDir)
			if rerr != nil {
				return "", rerr
			}
			if rel == "." {
				return mod, nil
			}
			return mod + "/" + filepath.ToSlash(rel), nil
		}
		if dir == clone || !strings.HasPrefix(filepath.Dir(dir), clone) {
			return "", fmt.Errorf("no go.mod above %s", control)
		}
		dir = filepath.Dir(dir)
	}
}

// counterfactualGoListTemplate prints one "<import path>\t<file>" line per
// compiled Go file, test files included (C6). IgnoredGoFiles is deliberately
// absent: a build-excluded control is exactly what this check refuses.
const counterfactualGoListTemplate = `{{$p := .ImportPath}}` +
	`{{range .GoFiles}}{{$p}}{{"\t"}}{{.}}{{"\n"}}{{end}}` +
	`{{range .CgoFiles}}{{$p}}{{"\t"}}{{.}}{{"\n"}}{{end}}` +
	`{{range .TestGoFiles}}{{$p}}{{"\t"}}{{.}}{{"\n"}}{{end}}` +
	`{{range .XTestGoFiles}}{{$p}}{{"\t"}}{{.}}{{"\n"}}{{end}}`

// controlBuilt is binding condition C6: `go list` over tests.package must
// name control as a compiled file of a matched package. It returns ("", "")
// when it is, else the observation to record (error/control_not_built, or the
// exec disposition's timeout / gate error). An OOM-attested `go list`
// (gateOOMKilled, ADR-102 A2) proved nothing about the control, so it is
// error/test_command_failed (as classifyGoTestJSON's arm), never
// control_not_built.
func (x *counterfactualExecutor) controlBuilt(ctx context.Context, clone, runDir, pkgArg, control, lintCache string) (string, string) {
	want, err := controlImportPath(clone, control)
	if err != nil {
		return cfOutcomeError, cfReasonControlNotBuilt
	}
	out, code, disp := x.exec(ctx, []string{"go", "list", "-f", counterfactualGoListTemplate, pkgArg}, runDir, lintCache, x.runTimeout)
	switch disp {
	case gateTimedOut:
		return cfOutcomeTimeout, ""
	case gateRefused, gateCheckoutRefused:
		return cfOutcomeError, cfReasonGateRefused
	case gateUnavailable:
		return cfOutcomeError, cfReasonGateUnavailable
	case gateOOMKilled:
		return cfOutcomeError, cfReasonTestCommandFailed
	}
	if code != 0 {
		return cfOutcomeError, cfReasonControlNotBuilt
	}
	wantLine := want + "\t" + filepath.Base(control)
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		if strings.TrimRight(sc.Text(), "\r") == wantLine {
			return "", ""
		}
	}
	return cfOutcomeError, cfReasonControlNotBuilt
}

// goTest runs `go test -json -count=1 -run=<run> <pkg>` under the verify
// lock and classifies it. A lock that cannot be taken records
// error/verify_lock_unavailable and runs nothing.
func (x *counterfactualExecutor) goTest(ctx context.Context, runDir, pkgArg, run, lintCache string) (string, string) {
	release, err := x.acquireLock(ctx)
	if err != nil {
		return cfOutcomeError, cfReasonLockUnavailable
	}
	out, code, disp := x.exec(ctx, []string{"go", "test", "-json", "-count=1", "-run=" + run, pkgArg}, runDir, lintCache, x.runTimeout)
	release()
	return classifyGoTestJSON(out, code, disp)
}

// test2jsonEvent is the subset of a `go test -json` event the classifier
// reads (https://pkg.go.dev/cmd/test2json). FailedBuild (Go 1.24) names the
// package whose build failed on a package-level fail action.
type test2jsonEvent struct {
	Action      string `json:"Action"`
	Package     string `json:"Package"`
	Test        string `json:"Test"`
	Output      string `json:"Output"`
	FailedBuild string `json:"FailedBuild"`
}

// classifyGoTestJSON maps one run onto (observed, reason) from the exec
// disposition and the test2json action stream only. Order matters: a timeout
// or gate failure is never read as a verdict; a runtime-attested OOM kill of
// the memory-bounded gate container (gateOOMKilled, ADR-102 A2 / #5807) is
// error/test_command_failed BEFORE the event scan, so neither a test-level
// fail (possibly the OOM's own symptom) nor a compile OOM's build-fail can
// read as red or build_failed — it reuses an admitted closed-vocabulary
// reason because the backend allow-lists the counterfactual reasons
// (testdata/wire/counterfactual_outcomes.json); a build failure is error, never
// RED; a test-level fail is RED; no test-level pass/fail at all is
// no_tests_matched (never GREEN); exit 0 with a pass is GREEN; anything else
// is error/test_command_failed.
func classifyGoTestJSON(out string, code int, disp gateDisposition) (string, string) {
	switch disp {
	case gateTimedOut:
		return cfOutcomeTimeout, ""
	case gateRefused, gateCheckoutRefused:
		return cfOutcomeError, cfReasonGateRefused
	case gateUnavailable:
		return cfOutcomeError, cfReasonGateUnavailable
	case gateOOMKilled:
		return cfOutcomeError, cfReasonTestCommandFailed
	}
	var buildFail, pkgFail, setupMarker bool
	var testPass, testFail int
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev test2jsonEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch {
		case ev.Action == "build-fail":
			buildFail = true
		case ev.Test == "" && ev.Action == "fail":
			pkgFail = true
			if ev.FailedBuild != "" {
				buildFail = true
			}
		case ev.Test == "" && ev.Action == "output" &&
			(strings.Contains(ev.Output, "[build failed]") || strings.Contains(ev.Output, "[setup failed]")):
			setupMarker = true
		case ev.Test != "" && ev.Action == "fail":
			testFail++
		case ev.Test != "" && ev.Action == "pass":
			testPass++
		}
	}
	switch {
	case buildFail || (pkgFail && setupMarker && testFail == 0):
		return cfOutcomeError, cfReasonBuildFailed
	case testFail > 0:
		return cfOutcomeRed, ""
	case testPass == 0 && code == 0:
		return cfOutcomeError, cfReasonNoTestsMatched
	case testPass > 0 && code == 0:
		return cfOutcomeGreen, ""
	}
	return cfOutcomeError, cfReasonTestCommandFailed
}

// counterfactualMutationSHA256 identifies the applied mutation (C5): the
// SHA-256 of a canonical JSON encoding of its kind, control path and
// find/replace or patch text.
func counterfactualMutationSHA256(s upload.CounterfactualSpec) string {
	b, _ := json.Marshal(struct {
		Kind        string `json:"kind"`
		ControlPath string `json:"control_path"`
		Find        string `json:"find"`
		Replace     string `json:"replace"`
		Patch       string `json:"patch"`
	}{s.MutationKind, s.ControlPath, s.Find, s.Replace, s.Patch})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// applyCounterfactualMutation applies s's mutation inside clone and returns
// its SHA-256, or a closed reason. find/replace requires EXACTLY one
// occurrence of find in the control file. A patch must touch only the
// control path as a plain text modification (C3).
//
// C2 holds HERE, at the mutation boundary, not only before the baseline: the
// baseline ran the repository's own test code, which (through the container
// path's writable checkout mount) may have replaced the control or an
// intermediate directory with a symlink out of the clone. The component walk
// is therefore repeated immediately before anything reads or writes, and the
// find/replace I/O goes through an os.Root on the clone, so a component
// swapped after the walk still cannot redirect it to a host file.
func applyCounterfactualMutation(ctx context.Context, clone, scratch string, s upload.CounterfactualSpec) (string, string) {
	if _, err := containedControlFile(clone, s.ControlPath); err != nil {
		return "", cfReasonInvalidSpec
	}
	switch s.MutationKind {
	case upload.CounterfactualMutationReplace:
		return replaceInControlFile(clone, s)
	case upload.CounterfactualMutationPatch:
		// The patch form is the ONE mutation path that runs host git after the
		// baseline executed untrusted repository code in the clone. It runs
		// through cfGitApply, which mints its own fresh GIT_DIR under scratch
		// (outside the clone) for each call, so neither <clone>/.git/config
		// nor <clone>/.git/info/attributes nor anything a baseline planted
		// under scratch is read: a planted core.worktree cannot redirect the
		// write out of the clone and a planted filter cannot run on the host
		// (H1, #4360).
		pf, err := os.CreateTemp(scratch, "counterfactual-*.patch")
		if err != nil {
			return "", cfReasonMutationNotApplied
		}
		patchPath := pf.Name()
		_, werr := pf.WriteString(s.Patch)
		cerr := pf.Close()
		if werr != nil || cerr != nil {
			return "", cfReasonMutationNotApplied
		}
		stat, err := cfGitApply(ctx, clone, scratch, "apply", "--numstat", "--summary", patchPath)
		if err != nil {
			return "", cfReasonMutationNotApplied
		}
		if reason := checkPatchConfinedToControl(stat, s.ControlPath); reason != "" {
			return "", reason
		}
		if _, err := cfGitApply(ctx, clone, scratch, "apply", patchPath); err != nil {
			return "", cfReasonMutationNotApplied
		}
		return counterfactualMutationSHA256(s), ""
	}
	return "", cfReasonInvalidSpec
}

// replaceInControlFile performs the find/replace form through an os.Root
// opened on clone: every component is resolved inside the root, and one that
// resolves outside it (a symlink planted after the C2 walk) fails the read or
// the write rather than following it to a host file.
func replaceInControlFile(clone string, s upload.CounterfactualSpec) (string, string) {
	root, err := os.OpenRoot(clone)
	if err != nil {
		return "", cfReasonMutationNotApplied
	}
	defer func() { _ = root.Close() }()
	rel := filepath.FromSlash(s.ControlPath)
	fi, err := root.Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() {
		return "", cfReasonInvalidSpec
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", cfReasonMutationNotApplied
	}
	switch n := strings.Count(string(data), s.Find); {
	case n == 0:
		return "", cfReasonMutationNotApplied
	case n > 1:
		return "", cfReasonMutationAmbiguous
	}
	mutated := strings.Replace(string(data), s.Find, s.Replace, 1)
	if err := root.WriteFile(rel, []byte(mutated), fi.Mode().Perm()); err != nil {
		return "", cfReasonMutationNotApplied
	}
	return counterfactualMutationSHA256(s), ""
}

// checkPatchConfinedToControl reads `git apply --numstat --summary` output
// (C3): every numstat entry must be a TEXT change (`-\t-` marks binary) to
// exactly control; any summary line (create / delete / rename / copy / mode
// change) is refused. No entry at all means nothing would be applied.
func checkPatchConfinedToControl(stat, control string) string {
	entries := 0
	for _, line := range strings.Split(stat, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") {
			// --summary lines are space-indented: create mode, delete mode,
			// rename, copy, mode change. All change more than control's text.
			return cfReasonMutationOutside
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			return cfReasonMutationOutside
		}
		if fields[0] == "-" || fields[1] == "-" {
			return cfReasonMutationOutside
		}
		if fields[2] != control {
			return cfReasonMutationOutside
		}
		entries++
	}
	if entries == 0 {
		return cfReasonMutationNotApplied
	}
	return ""
}

// cfGitApply runs a `git apply` against clone's WORK TREE after the baseline
// has executed untrusted repository code there, reading NONE of the clone's
// own git metadata and nothing a baseline could have planted (H1, #4360).
//
//   - GIT_DIR is a directory minted fresh and empty under scratch for THIS
//     invocation (never a fixed, reusable name a baseline could pre-create as
//     a repository) and removed on every exit — success, git failure and
//     context cancellation alike. Its removal error is deliberately ignored:
//     the name is never reused, and it lives under the phase directory, whose
//     final removal is checked. `git apply` needs no repository state, so git
//     runs it outside any repository and discovers nothing from the clone.
//   - GIT_WORK_TREE anchors path resolution at the clone.
//   - The child env is the default-deny gate allow-list (sanitizedGateEnv),
//     never the runner's own env, so no runner credential reaches it; that
//     list already pins global and system config to /dev/null and drops every
//     inherited GIT_* key (GIT_CONFIG_PARAMETERS / GIT_CONFIG_COUNT included).
//     GIT_CONFIG_NOSYSTEM and GIT_ATTR_NOSYSTEM are pinned on top.
//
// With no repository, global or system config read, nothing can define a
// smudge/clean driver, so a work-tree `.gitattributes` filter line — or a
// relative core.worktree / filter planted in <clone>/.git — is inert.
// gitops.HardeningArgs is layered on as `-c` overrides for defense in depth.
// It refuses, minting nothing, unless <clone>/.git is the runner's own real
// directory.
func cfGitApply(ctx context.Context, clone, scratch string, args ...string) (string, error) {
	if err := cloneGitDirOwned(clone); err != nil {
		return "", err
	}
	gitDir, err := os.MkdirTemp(scratch, "cf-gitdir-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(gitDir) }()
	cmd := exec.CommandContext(ctx, "git", append(gitops.HardeningArgs(), args...)...)
	cmd.Dir = clone
	cmd.Env = append(sanitizedGateEnv(),
		"GIT_DIR="+gitDir,
		"GIT_WORK_TREE="+clone,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("git %s: %w: %s",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// cloneGitDirOwned refuses unless <clone>/.git is a real directory the runner
// itself materialized — not a symlink or gitfile a baseline could have swapped
// in to redirect git back at the host's repository. The fresh GIT_DIR in
// cfGitApply already means git never discovers <clone>/.git, so this is a
// fail-closed guard against the clone's metadata being tampered with, not the
// primary containment.
func cloneGitDirOwned(clone string) error {
	fi, err := os.Lstat(filepath.Join(clone, ".git"))
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("clone %q .git is not the runner's own directory", clone)
	}
	return nil
}

// acquireLock takes the per-repository verify lock as a `<pid>:runner`
// holder — a protocol-compatible SUBSET of scripts/test's lock: one atomic
// symlink(2) (EEXIST while held), a bounded poll, and NEVER a prune or a
// steal. It first honours the C4 re-acquire gap so a polling scripts/test
// holder gets its turn between two of this phase's runs. The returned
// release removes the link only while it still names this holder.
func (x *counterfactualExecutor) acquireLock(ctx context.Context) (func(), error) {
	if x.lockPath == "" {
		return nil, errVerifyLockUnavailable
	}
	if !x.lastRelease.IsZero() {
		if gap := x.reacquireDelay - x.now().Sub(x.lastRelease); gap > 0 {
			if !sleepCtx(ctx, gap) {
				return nil, ctx.Err()
			}
		}
	}
	target := fmt.Sprintf("%d:%s", x.pid, verifyLockOwnerRunner)
	deadline := x.now().Add(x.lockWait)
	for {
		err := os.Symlink(target, x.lockPath)
		if err == nil {
			return func() {
				releaseVerifyLock(x.lockPath, target)
				x.lastRelease = x.now()
			}, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if !x.now().Before(deadline) {
			return nil, errVerifyLockUnavailable
		}
		if !sleepCtx(ctx, x.lockPoll) {
			return nil, ctx.Err()
		}
	}
}

// releaseVerifyLock removes path only while it is still a symlink naming
// target — a lock some other holder now owns is left alone.
func releaseVerifyLock(path, target string) {
	if got, err := os.Readlink(path); err == nil && got == target {
		_ = os.Remove(path)
	}
}
