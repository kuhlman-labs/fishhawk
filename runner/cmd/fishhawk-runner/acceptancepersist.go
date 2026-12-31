package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

/*
 * Acceptance scenario-corpus persistence (E72.4 / #3328, slice C).
 *
 * After the acceptance verdict ships, the runner records the pass as
 * replayable scenarios and folds the run's approved retirements into the
 * ledger, then commits ONLY acceptance/scenarios/** onto the run branch:
 *
 *   persistAcceptanceScenarios — refuses a tree that is dirty ANYWHERE before
 *       it writes (the acceptance agent's WorkingDir is hygiene, not a
 *       boundary — ADR-050), then Compose+Amend+Write on a passed verdict,
 *       MergeRetired on every verdict, and a commit staging EXACTLY the paths
 *       it wrote (never `add -A` over the corpus dir) pushed to
 *       fetched.AcceptanceRunBranch. A re-record is Compose+Amend+Write: an
 *       existing corpus file at HEAD is READ and the new pass is AMENDED onto it
 *       (scenario.Existing → scenario.Amend) so the richer prior reproduction
 *       recipe is not silently replaced (#3412). Every failure is BEST-EFFORT (the verdict
 *       outcome never changes); the result names the exit path so the drop
 *       reporter can carry it.
 *   retirementDropReporter — the single deferred reporter armed the moment the
 *       WIRE delivers served retirements (before the prompt temp file is even
 *       written — #3396 — and BEFORE the target gate and
 *       provisionAcceptanceTree — binding condition 1) and disarmed ONLY by a
 *       successful acceptance_scenarios_pushed report (or by proving every
 *       served id already sits in the ledger at HEAD). On every other exit it
 *       ships outcome acceptance_scenario_retirement_dropped so an approved
 *       retirement can never vanish silently.
 *   scenarioRemovalGuard — pre-spawn category-B refusal of a scenario file
 *       deleted, modified or type-changed (any status but A) without a
 *       ledger entry, and of a ledger entry not
 *       backed by this run's approval.
 */

// Persist outcomes (acceptance_scenarios_persisted event `outcome`).
const (
	persistPushed  = "persist_pushed"
	persistSkipped = "persist_skipped"
	persistRefused = "persist_refused"
	persistFailed  = "persist_failed"
)

// retirementDropDefaultReason is the reason the deferred reporter ships when
// no specific exit path noted one — the stage returned between the prompt
// fetch and the persist step (a pre-spawn guard, an agent failure, a trace or
// verdict upload failure).
const retirementDropDefaultReason = "stage_exited_before_persist"

// retirementDropReportTimeout bounds the best-effort drop report: it runs from
// a deferred call on a context that may already be cancelled.
const retirementDropReportTimeout = 30 * time.Second

// retirementDropReporter is the deferred acceptance_scenario_retirement_dropped
// reporter (fix 4). nil-safe: every method is a no-op on a nil receiver so the
// unarmed (no served retirements) path costs nothing.
type retirementDropReporter struct {
	entries  []scenario.RetiredEntry
	reason   string
	disarmed bool
	// disarmReason is logged with the disarm so the trail says WHY nothing was
	// reported (pushed_and_reported | already_ledgered).
	disarmReason string
}

// newRetirementDropReporter arms the reporter for the served entries; nil when
// nothing was served (so every method is a no-op).
func newRetirementDropReporter(entries []scenario.RetiredEntry) *retirementDropReporter {
	if len(entries) == 0 {
		return nil
	}
	return &retirementDropReporter{entries: entries, reason: retirementDropDefaultReason}
}

// note records the exit path the drop report will carry. The last note wins;
// call sites are the guard, the verdict capture/validation branches and the
// persist outcomes, none of which follow one another on the same exit.
func (r *retirementDropReporter) note(reason string) {
	if r == nil || reason == "" {
		return
	}
	r.reason = reason
}

// disarm marks the retirements as persisted so report ships nothing.
func (r *retirementDropReporter) disarm(reason string) {
	if r == nil {
		return
	}
	r.disarmed = true
	r.disarmReason = reason
}

// report is the deferred call: ships outcome
// acceptance_scenario_retirement_dropped {retired, reason} best-effort and
// logs acceptance_scenario_retirement_dropped. It uses a fresh bounded
// context detached from ctx's cancellation because it runs on the way out of
// run(). A nil client or unissued key (the fetch never completed) logs the
// drop without a report — nothing to sign with.
func (r *retirementDropReporter) report(ctx context.Context, client uploadClient, cfg config, key *upload.IssuedKey, logSink io.Writer) {
	if r == nil || r.disarmed || len(r.entries) == 0 {
		if r != nil && r.disarmed {
			logEvent(logSink, "acceptance_scenario_retirement_persisted", map[string]string{
				"run_id": cfg.runID, "stage_id": cfg.stageID, "how": r.disarmReason,
				"retired_ids": strings.Join(retiredIDs(r.entries), ","),
			})
		}
		return
	}
	ids := strings.Join(retiredIDs(r.entries), ",")
	logEvent(logSink, "acceptance_scenario_retirement_dropped", map[string]string{
		"run_id": cfg.runID, "stage_id": cfg.stageID, "reason": r.reason, "retired_ids": ids,
	})
	if client == nil || key == nil {
		logEvent(logSink, "acceptance_scenario_retirement_drop_unreported", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID, "detail": "no upload client or unissued signing key",
		})
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retirementDropReportTimeout)
	defer cancel()
	if _, err := client.ShipPullRequest(rctx, upload.ShipPullRequestArgs{
		RunID:            cfg.runID,
		StageID:          cfg.stageID,
		PrivateKey:       key.PrivateKey,
		Outcome:          upload.OutcomeAcceptanceScenarioRetirementDropped,
		RetiredScenarios: r.entries,
		Reason:           r.reason,
	}); err != nil {
		logEvent(logSink, "acceptance_scenario_retirement_drop_report_failed", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID, "detail": err.Error(),
		})
		return
	}
	logEvent(logSink, "acceptance_scenario_retirement_drop_reported", map[string]string{
		"run_id": cfg.runID, "stage_id": cfg.stageID, "reason": r.reason, "retired_ids": ids,
	})
}

func retiredIDs(entries []scenario.RetiredEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return out
}

// acceptancePersistInputs is everything persistAcceptanceScenarios reads.
type acceptancePersistInputs struct {
	// treeDir is the provisioned acceptance tree (acceptanceTreePath) — the
	// detached merge-candidate checkout the scenario commit is made in.
	treeDir string
	// runBranch / remoteURL / pushToken address the push. An empty runBranch
	// (older backend, ledger gap) or remoteURL (no owner/name, or a
	// misconfigured forge) skips.
	runBranch string
	remoteURL string
	pushToken string
	// remoteSkipDetail names WHY remoteURL is empty, folded into the
	// persist_skipped reason so the silent degrade is diagnosable (approval
	// condition 3, E45.80 / #3613). Empty when remoteURL is set.
	remoteSkipDetail string
	// issue is the trigger issue number (scenario id key); 0 skips recording.
	issue int
	// prNumber is the run's PR (0 = unknown, recorded as-is, NEVER the issue).
	prNumber int
	headSHA  string
	runID    string
	criteria []upload.AcceptanceCriterionEntry
	retired  []scenario.RetiredEntry
	// verdict is the VALIDATED (coerced), REDACTED verdict bytes — the same
	// bytes that shipped, so no unredacted prose lands in the repository.
	verdict     []byte
	authorName  string
	authorEmail string
	now         func() time.Time
	// restoreAuthority maps the stage's allocated target authority back to
	// the declared one in persisted scenario rows (ADR-115 / #4019), so the
	// corpus stays port-stable across opted-in runs. nil (every stage that
	// has not opted in) leaves the rows exactly as driven.
	restoreAuthority func(string) string
}

// restore applies restoreAuthority to one persisted row field, or returns s
// unchanged when the stage has not opted into the per-stage environment.
func (in acceptancePersistInputs) restore(s string) string {
	if in.restoreAuthority == nil {
		return s
	}
	return in.restoreAuthority(s)
}

// acceptancePersistResult is the persist step's outcome for the caller's
// report + drop-reporter decisions.
type acceptancePersistResult struct {
	outcome string
	reason  string
	// headSHA / baseSHA are the pushed commit coordinates (persistPushed only).
	headSHA string
	baseSHA string
	// scenarioIDs are the ids written this pass (persistPushed only).
	scenarioIDs []string
	// amended are the ids that AMENDED a prior corpus file this pass (a subset
	// of scenarioIDs). Log-only: never on the acceptance_scenarios_pushed wire
	// report.
	amended []string
	// retirementsLedgered is true when every served retirement is already in
	// retired.yaml at HEAD — a re-run after a prior successful persist — so
	// the drop reporter may disarm even though nothing was pushed this pass.
	retirementsLedgered bool
	// pushAttempted is true ONLY on the PushCommittedBranch error branch
	// (#5307 SS1): that call can land the push and still error (its remote-tip
	// confirm or tip-mismatch check), and its error does not say which step
	// failed, so ANY error from it counts as attempted. Its pre-push guards
	// (destination check, token env) are therefore reported conservatively as
	// attempted. Every earlier persist_failed, every persist_skipped (including
	// no_remote after a local commit) and every persist_refused leaves it false.
	pushAttempted bool
}

// persistAcceptanceScenarios records the pass and merges the retirements,
// then commits and pushes exactly the corpus paths it wrote to the run
// branch. It never returns an error: every branch resolves to an
// acceptancePersistResult naming the exit path, and the caller keeps the
// verdict outcome unchanged. Only bytes the runner itself produced this pass
// (scenario.Write / scenario.WriteRetired output) can enter the commit: a
// path dirty before the first write, or dirty afterwards without having been
// written, is persist_refused whether it sits inside acceptance/scenarios/**
// or outside it.
func persistAcceptanceScenarios(ctx context.Context, in acceptancePersistInputs, p pusher, logSink io.Writer) acceptancePersistResult {
	skip := func(reason string) acceptancePersistResult {
		return acceptancePersistResult{outcome: persistSkipped, reason: reason}
	}
	fail := func(reason string) acceptancePersistResult {
		return acceptancePersistResult{outcome: persistFailed, reason: reason}
	}
	if in.now == nil {
		in.now = time.Now
	}
	if in.treeDir == "" || !isGitWorkTree(ctx, in.treeDir) {
		return skip("no_acceptance_tree")
	}
	if in.runBranch == "" {
		return skip("no_run_branch")
	}
	corpusDir := filepath.Join(in.treeDir, filepath.FromSlash(scenario.CorpusDir))
	ledgerPath := scenario.CorpusDir + "/" + scenario.RetiredFile

	// (a) BEFORE anything is written, the tree must be PRISTINE. It is a
	// detached checkout of the merge candidate, and the acceptance agent's
	// temp-dir WorkingDir is hygiene, not a filesystem boundary (ADR-050
	// residual: a hostile agent or hostile merge-candidate code can write
	// anywhere on the runner host), so ANY dirty path — inside
	// acceptance/scenarios/** exactly as much as outside it — is a write the
	// runner did not make, and the commit is REFUSED. Refusing here, before
	// LoadRetired reads the ledger, is what keeps a planted retired.yaml from
	// being merged as if it were HEAD's, and a planted scenario file from being
	// promoted into a credentialed push as run-authored. retirementsLedgered
	// stays false on every refusal: a tampered tree proves nothing about the
	// ledger, so the drop reporter stays armed.
	dirty, err := gitPorcelainPaths(ctx, in.treeDir)
	if err != nil {
		return fail("status: " + err.Error())
	}
	if len(dirty) > 0 {
		return acceptancePersistResult{outcome: persistRefused, reason: "dirty_before_write: " + strings.Join(dirty, ",")}
	}
	// (a') The corpus root components ABOVE the dir scenario.Write receives
	// (acceptance/, acceptance/scenarios/) sit outside the package-level
	// guard's view, so a COMMITTED symlink there (the tree is clean, (a)
	// passes) would redirect every write below it out of the tree (#3396).
	// Refuse by component name before the first write; retirementsLedgered
	// stays false so the drop reporter ships this reason. treeDir itself is
	// deliberately unchecked (a symlinked temp root is legitimate). A symlink
	// BELOW the corpus dir (issue-<N>/ or a leaf) is refused inside
	// scenario.Write / WriteRetired and surfaces as scenario_write: /
	// retired_ledger_write: naming the component.
	if err := scenario.RefuseSymlinks(in.treeDir, scenario.CorpusDir); err != nil {
		return acceptancePersistResult{outcome: persistRefused, reason: "symlinked_corpus_path: " + err.Error()}
	}

	// (b) Verdict passed → Compose + Write one scenario per drivable criterion
	// whose row passed. A missing issue number cannot key the id, so it records
	// nothing (never the PR number) — the retirement merge below still runs.
	// wrote is the exact repo-relative path set this pass produced (the Write
	// return paths plus the ledger): it is the ONLY thing that may be staged.
	var v acceptanceVerdict
	if err := json.Unmarshal(in.verdict, &v); err != nil {
		return fail("verdict_undecodable: " + err.Error())
	}
	var written []string
	var amended []string
	wrote := map[string]bool{}
	if v.Verdict == "passed" && in.issue > 0 {
		rows, _, err := coerceAcceptanceCriteria(v.Criteria)
		if err != nil {
			return fail("verdict_criteria_undecodable: " + err.Error())
		}
		results := make([]scenario.CriterionResult, 0, len(rows))
		for _, r := range rows {
			// restore maps an opted-in stage's allocated authority back to
			// the declared one (#4019). This projection is the only path from
			// verdict rows into the persisted corpus; the shipped verdict
			// bytes stay as driven.
			results = append(results, scenario.CriterionResult{
				ID: r.ID, Result: r.Result, StepsTaken: in.restore(r.StepsTaken),
				Expected: in.restore(r.Expected), Observed: in.restore(r.Observed), ReproHandle: in.restore(r.ReproHandle),
			})
		}
		crits := make([]scenario.Criterion, 0, len(in.criteria))
		for _, c := range in.criteria {
			crits = append(crits, scenario.Criterion{
				ID: c.ID, Statement: c.Statement, VerifyHint: c.VerifyHint,
				Preconditions: c.Preconditions, Drivable: c.Drivable,
			})
		}
		origin := scenario.Origin{
			Issue: in.issue, PR: in.prNumber, RunID: in.runID, HeadSHA: in.headSHA,
			RecordedAt: in.now().UTC().Truncate(time.Second),
		}
		for _, s := range scenario.Compose(crits, results, origin) {
			// Re-record: AMEND onto the prior corpus file at HEAD rather than
			// blindly replacing it, so the richer prior reproduction recipe is
			// not lost (#3412). The tree was proven clean at (a), so the file
			// Existing reads IS HEAD's. An undecodable prior file is replaced as
			// before (logged) — failing closed would strand a corrupted scenario
			// permanently, since a hand edit is refused by the removal guard.
			if prev, found, err := scenario.Existing(corpusDir, s.ID); err != nil {
				logEvent(logSink, "acceptance_scenario_amend_skipped", map[string]string{
					"run_id": in.runID, "scenario_id": s.ID, "detail": err.Error(),
				})
			} else if found {
				var rep scenario.AmendReport
				s, rep = scenario.Amend(prev, s)
				amended = append(amended, s.ID)
				logEvent(logSink, "acceptance_scenario_amended", map[string]string{
					"run_id": in.runID, "scenario_id": s.ID,
					"prior_run_id": prev.Origin.RunID, "prior_head_sha": prev.Origin.HeadSHA,
					"steps_kept": rep.StepsKept,
				})
			}
			rel, err := scenario.Write(corpusDir, s)
			if err != nil {
				return fail("scenario_write: " + err.Error())
			}
			wrote[scenario.CorpusDir+"/"+rel] = true
			written = append(written, s.ID)
		}
	} else if v.Verdict == "passed" && in.issue == 0 {
		logEvent(logSink, "acceptance_scenario_record_skipped", map[string]string{
			"run_id": in.runID, "reason": "no_issue_number",
		})
	}

	// (c) Regardless of verdict, merge the served FULL entries into the ledger,
	// reason preserved (MergeRetired keeps an existing entry whole on a
	// duplicate id). Write only when the merge grew the ledger. The ledger read
	// here is HEAD's: (a) proved the tree clean before any write.
	ledgered := false
	if len(in.retired) > 0 {
		existing, err := scenario.LoadRetired(corpusDir)
		if err != nil {
			return fail("retired_ledger_unreadable: " + err.Error())
		}
		merged := scenario.MergeRetired(existing, in.retired)
		if len(merged) > len(existing) {
			if err := scenario.WriteRetired(corpusDir, merged); err != nil {
				return fail("retired_ledger_write: " + err.Error())
			}
			wrote[ledgerPath] = true
		} else {
			ledgered = true
		}
	}

	// (d) The dirty set must now be a SUBSET of wrote: a path that turned dirty
	// since (a) and that this pass did not write landed from outside the
	// runner and is REFUSED, never staged around. Then stage those exact paths
	// (never a directory, never `add -A`) and re-assert on the staged set.
	dirty, err = gitPorcelainPaths(ctx, in.treeDir)
	if err != nil {
		return fail("status: " + err.Error())
	}
	if stray := notWritten(dirty, wrote); len(stray) > 0 {
		return acceptancePersistResult{outcome: persistRefused, reason: "dirty_unwritten: " + strings.Join(stray, ",")}
	}
	if len(dirty) == 0 {
		return acceptancePersistResult{outcome: persistSkipped, reason: "unchanged", retirementsLedgered: ledgered}
	}
	if out, err := gitTree(ctx, in.treeDir, append([]string{"add", "--"}, dirty...)...); err != nil {
		return fail("add: " + strings.TrimSpace(out))
	}
	stagedOut, err := gitTree(ctx, in.treeDir, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return fail("diff --cached: " + strings.TrimSpace(stagedOut))
	}
	staged := splitNUL([]byte(stagedOut))
	if stray := notWritten(staged, wrote); len(stray) > 0 {
		return acceptancePersistResult{outcome: persistRefused, reason: "staged_unwritten: " + strings.Join(stray, ",")}
	}
	if len(staged) == 0 {
		return acceptancePersistResult{outcome: persistSkipped, reason: "unchanged", retirementsLedgered: ledgered}
	}

	// (e) Commit with the run's author (per-invocation -c, never a config
	// write into the shared admin dir) under the hardened git config, then
	// push PINNED to the new head. PushCommittedBranch is a plain (no-force)
	// push: the commit's parent is the merge-candidate head the branch tip is
	// expected to be, so a tip that moved makes the push non-fast-forward and
	// it fails here rather than overwriting a foreign commit.
	baseOut, err := gitTree(ctx, in.treeDir, "rev-parse", "HEAD")
	if err != nil {
		return fail("rev-parse HEAD: " + strings.TrimSpace(baseOut))
	}
	baseSHA := strings.TrimSpace(baseOut)
	authorName, authorEmail := in.authorName, in.authorEmail
	if authorName == "" {
		authorName = gitops.DefaultAuthorName
	}
	if authorEmail == "" {
		authorEmail = gitops.DefaultAuthorEmail
	}
	msg := fmt.Sprintf("chore(acceptance): record scenario corpus for run %s\n\nScenarios recorded: %d (amended: %d). Retirements merged: %d.\n",
		in.runID, len(written), len(amended), len(in.retired))
	commit := gitops.NewCommand(ctx, gitops.CommandOptions{Policy: gitops.Strict}, "-C", in.treeDir,
		"-c", "user.name="+authorName, "-c", "user.email="+authorEmail,
		"commit", "--signoff", "-m", msg)
	if out, err := commit.CombinedOutput(); err != nil {
		return fail("commit: " + strings.TrimSpace(string(out)))
	}
	headOut, err := gitTree(ctx, in.treeDir, "rev-parse", "HEAD")
	if err != nil {
		return fail("rev-parse new HEAD: " + strings.TrimSpace(headOut))
	}
	headSHA := strings.TrimSpace(headOut)
	if in.remoteURL == "" {
		reason := "no_remote"
		if in.remoteSkipDetail != "" {
			reason += ": " + in.remoteSkipDetail
		}
		return acceptancePersistResult{outcome: persistSkipped, reason: reason, baseSHA: baseSHA, headSHA: headSHA}
	}
	if _, err := p.PushCommittedBranch(ctx, gitops.PushCommittedBranchArgs{
		RepoDir: in.treeDir, Branch: in.runBranch, RemoteURL: in.remoteURL,
		PushToken: in.pushToken, HeadSHA: headSHA,
	}); err != nil {
		return acceptancePersistResult{outcome: persistFailed, reason: "push: " + err.Error(), baseSHA: baseSHA, headSHA: headSHA, pushAttempted: true}
	}
	sort.Strings(written)
	sort.Strings(amended)
	return acceptancePersistResult{outcome: persistPushed, headSHA: headSHA, baseSHA: baseSHA, scenarioIDs: written, amended: amended, retirementsLedgered: true}
}

// gitTree runs git in dir and returns its combined output.
func gitTree(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}

// gitPorcelainPaths returns every dirty path (`status --porcelain -uall -z`),
// rename records reduced to their new path.
func gitPorcelainPaths(ctx context.Context, dir string) ([]string, error) {
	out, err := gitTree(ctx, dir, "status", "--porcelain", "-uall", "-z")
	if err != nil {
		return nil, errors.New(strings.TrimSpace(out))
	}
	recs := splitNUL([]byte(out))
	var paths []string
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue
		}
		paths = append(paths, rec[3:])
		if rec[0] == 'R' || rec[0] == 'C' {
			i++ // the origin path follows as its own NUL record
		}
	}
	return paths, nil
}

// notWritten returns the paths in paths that are not in wrote — the exact
// repo-relative set persistAcceptanceScenarios produced this pass.
func notWritten(paths []string, wrote map[string]bool) []string {
	var out []string
	for _, p := range paths {
		if !wrote[p] {
			out = append(out, p)
		}
	}
	return out
}

// Removal-guard categories (pre-spawn category-B runner_failed reasons).
const (
	guardRemovedWithoutRetirement = "acceptance_scenario_removed_without_retirement"
	guardRetirementUnledgered     = "acceptance_scenario_retirement_unledgered"
)

// scenarioRemovalGuard inspects `git diff --name-status <merge-base>..HEAD --
// acceptance/scenarios/` in treeDir and returns a non-empty category-B reason
// (plus detail) when:
//
//   - a scenario file was DELETED, MODIFIED or TYPE-CHANGED (T: replaced by
//     a symlink, or any status other than a pure addition) and its id is in
//     neither retired.yaml@HEAD nor the served retirement set
//     (acceptance_scenario_removed_without_retirement) — a retirement is the
//     only sanctioned way a scenario leaves the corpus;
//   - retired.yaml gained an entry at HEAD whose id is not in the served set
//     (acceptance_scenario_retirement_unledgered) — a hand-edited ledger row
//     not backed by this run's approval.
//
// An unresolvable merge base (no base ref, unrelated histories) emits
// acceptance_scenario_guard_unresolved and returns "" — the stage proceeds.
// Scenario ids are derived from the corpus path (the inverse of
// scenario.PathFor, which is how every recorded file is named).
func scenarioRemovalGuard(ctx context.Context, treeDir, baseRef string, served []scenario.RetiredEntry, runID string, logSink io.Writer) (reason, detail string) {
	unresolved := func(why string) (string, string) {
		logEvent(logSink, "acceptance_scenario_guard_unresolved", map[string]string{
			"run_id": runID, "detail": why, "outcome": "guard_skipped",
		})
		return "", ""
	}
	if treeDir == "" || !isGitWorkTree(ctx, treeDir) {
		return unresolved("no acceptance tree")
	}
	mergeBase := ""
	for _, ref := range []string{"refs/remotes/origin/" + baseRef, "refs/heads/" + baseRef, baseRef} {
		out, err := gitTree(ctx, treeDir, "merge-base", "HEAD", ref)
		if err == nil && strings.TrimSpace(out) != "" {
			mergeBase = strings.TrimSpace(out)
			break
		}
	}
	if mergeBase == "" {
		return unresolved("merge base with " + baseRef + " unresolvable")
	}
	// --no-renames is load-bearing: with rename detection on, a deleted
	// scenario paired with a similar new file surfaces as R0xx and the
	// deletion would slip past the D check.
	diffOut, err := gitTree(ctx, treeDir, "diff", "--name-status", "--no-renames", "-z", mergeBase+"..HEAD", "--", scenario.CorpusDir+"/")
	if err != nil {
		return unresolved("diff: " + strings.TrimSpace(diffOut))
	}
	recs := splitNUL([]byte(diffOut))

	allowed := make(map[string]bool, len(served))
	for _, e := range served {
		allowed[e.ID] = true
	}
	ledgerPath := scenario.CorpusDir + "/" + scenario.RetiredFile
	headLedger, err := ledgerAt(ctx, treeDir, "HEAD", ledgerPath)
	if err != nil {
		return guardRetirementUnledgered, "retired.yaml at HEAD unreadable: " + err.Error()
	}
	for _, e := range headLedger {
		allowed[e.ID] = true
	}

	ledgerChanged := false
	for i := 0; i < len(recs); i++ {
		status := recs[i]
		if i+1 >= len(recs) {
			break
		}
		i++
		path := recs[i]
		if path == ledgerPath {
			ledgerChanged = true
			continue
		}
		// ALLOW-list, not a deny-list: only a pure addition (A) leaves the
		// existing corpus intact. Every other status — D, M, and T (a file
		// replaced by a symlink or vice versa; with --no-renames R/C cannot
		// appear) — replaces or removes a scenario that existed at the merge
		// base, and a T whose symlink target is not a scenario document would
		// otherwise make scenario.Load fail and skip replay wholesale without
		// any retirement. An unknown status is treated the same way (fail
		// closed).
		if status == "" || status[0] == 'A' {
			continue
		}
		id := scenarioIDForPath(path)
		if !allowed[id] {
			return guardRemovedWithoutRetirement, fmt.Sprintf("%s %s (id %s) is not in retired.yaml@HEAD or the served retirements", status[:1], path, id)
		}
	}
	if ledgerChanged {
		baseLedger, err := ledgerAt(ctx, treeDir, mergeBase, ledgerPath)
		if err != nil {
			return guardRetirementUnledgered, "retired.yaml at merge base unreadable: " + err.Error()
		}
		known := make(map[string]bool, len(baseLedger))
		for _, e := range baseLedger {
			known[e.ID] = true
		}
		servedIDs := make(map[string]bool, len(served))
		for _, e := range served {
			servedIDs[e.ID] = true
		}
		for _, e := range headLedger {
			if !known[e.ID] && !servedIDs[e.ID] {
				return guardRetirementUnledgered, fmt.Sprintf("retired.yaml entry %s is new at HEAD and not among this run's approved retirements", e.ID)
			}
		}
	}
	logEvent(logSink, "acceptance_scenario_guard_passed", map[string]string{
		"run_id": runID, "merge_base": mergeBase, "ledgered_ids": strings.Join(retiredIDs(headLedger), ","),
	})
	return "", ""
}

// ledgerAt decodes retired.yaml at rev (absent = empty ledger).
func ledgerAt(ctx context.Context, treeDir, rev, ledgerPath string) ([]scenario.RetiredEntry, error) {
	if _, err := gitTree(ctx, treeDir, "cat-file", "-e", rev+":"+ledgerPath); err != nil {
		return nil, nil
	}
	raw, err := gitops.NewCommand(ctx, gitops.CommandOptions{}, "-C", treeDir, "show", rev+":"+ledgerPath).Output()
	if err != nil {
		return nil, fmt.Errorf("show %s:%s: %w", rev, ledgerPath, err)
	}
	dir, err := os.MkdirTemp("", "fishhawk-ledger-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, scenario.RetiredFile), raw, 0o600); err != nil {
		return nil, err
	}
	return scenario.LoadRetired(dir)
}

// scenarioIDForPath inverts scenario.PathFor: acceptance/scenarios/issue-101/
// crit-b.yaml → scenario:issue-101/crit-b.
func scenarioIDForPath(path string) string {
	rel := strings.TrimPrefix(path, scenario.CorpusDir+"/")
	return scenario.IDPrefix + strings.TrimSuffix(rel, ".yaml")
}

// acceptancePersistRemote resolves the push URL for the scenario commit
// through the SAME forge-derived seam every other runner push uses
// (remoteURLFor, E45.80 / #3613): github.com for the github forge,
// <gitlab-base-url>/<slug> for gitlab. It returns ("", nil) when no
// owner/name is configured at all, and ("", err) when one is configured but
// the forge is misconfigured (e.g. --forge=gitlab with no --gitlab-base-url).
//
// Both empty-URL cases degrade to persist_skipped rather than failing the
// acceptance stage — the scenario-corpus push is best-effort — but they are
// DISTINGUISHED in the log detail (see acceptancePersistRemoteSkipDetail):
// this is the one site that degrades silently, so an operator must be able to
// tell "no remote configured" from "forge misconfigured".
func acceptancePersistRemote(cfg config) (string, error) {
	repoSlug := cfg.githubRepo
	if repoSlug == "" {
		repoSlug = os.Getenv("GITHUB_REPOSITORY")
	}
	owner, repoName, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || repoName == "" {
		return "", nil
	}
	return remoteURLFor(cfg, owner, repoName)
}

// acceptancePersistRemoteURL is the push-URL test seam (overridden to a
// file-path bare remote). It keeps the historical func(config) string shape;
// a helper error degrades to the empty-string persist_skipped path, with the
// underlying reason recovered by acceptancePersistRemoteSkipDetail.
var acceptancePersistRemoteURL = func(cfg config) string {
	url, err := acceptancePersistRemote(cfg)
	if err != nil {
		return ""
	}
	return url
}

// acceptancePersistRemoteSkipDetail names WHY the remote resolved empty, so
// the persist_skipped reason distinguishes "no owner/name configured" from a
// forge misconfiguration. Empty when the remote in fact resolved (the seam is
// overridden in tests, so the two can disagree — the seam wins for the push
// decision and this is pure diagnosis).
func acceptancePersistRemoteSkipDetail(cfg config) string {
	if _, err := acceptancePersistRemote(cfg); err != nil {
		return err.Error()
	}
	return "no owner/name configured"
}

// acceptanceReplayInputs is the prompt-served replay input bundle
// (FetchedPrompt.Acceptance{RunBranch,PullRequestNumber,IssueNumber,Criteria,
// RetiredScenarios}), threaded out of fetchPromptToFile as ONE tuple element.
type acceptanceReplayInputs struct {
	runBranch string
	prNumber  int
	issue     int
	criteria  []upload.AcceptanceCriterionEntry
	retired   []scenario.RetiredEntry
	// stageEnvironment is FetchedPrompt.AcceptanceStageEnvironment: the
	// stage's target opts into ADR-115's per-stage environment (#4019).
	// Carried in this bundle so fetchPromptToFile's signature is unchanged.
	stageEnvironment bool
	// restoreAuthority is the per-stage environment's allocated->declared
	// authority rewrite (#4019), set by run() after allocation; nil when the
	// stage has not opted in. Copied onto acceptancePersistInputs.
	restoreAuthority func(string) string
	// provision is FetchedPrompt.AcceptanceProvision: the stage's served
	// target.provision (ADR-160, #5990), nil when the stage declares none.
	// When set, run() builds the acceptance gate config from it ALONE
	// (specProvisionGateConfig); it is the stage's only command source. Carried
	// in this bundle, like stageEnvironment, so fetchPromptToFile's signature
	// is unchanged.
	provision *upload.AcceptanceProvision
}

func acceptanceReplayInputsFromPrompt(got *upload.FetchedPrompt) acceptanceReplayInputs {
	if got == nil {
		return acceptanceReplayInputs{}
	}
	return acceptanceReplayInputs{
		runBranch: got.AcceptanceRunBranch,
		prNumber:  got.AcceptancePullRequestNumber,
		issue:     got.AcceptanceIssueNumber,
		criteria:  got.AcceptanceCriteria,
		retired:   got.AcceptanceRetiredScenarios,

		stageEnvironment: got.AcceptanceStageEnvironment,
		provision:        got.AcceptanceProvision,
	}
}

// acceptanceServedVerdictIDs is the join-key set validateAcceptanceVerdict
// admits: the served criterion ids UNION the served replay scenario ids, so a
// scenario row is a member (and an unknown id still fails closed).
func acceptanceServedVerdictIDs(criteriaIDs []string, set scenario.ReplaySet) []string {
	out := append([]string(nil), criteriaIDs...)
	for _, sc := range set.Scenarios {
		out = append(out, sc.ScenarioID)
	}
	return out
}

// maxPersistReasonBytes bounds the reason the not-pushed report carries
// (#5307). The backend re-bounds to the same 1 KiB after its own strip and
// redaction (maxPersistReasonBytes in backend/internal/server/pullrequest.go).
const maxPersistReasonBytes = 1024

// boundPersistReason cuts reason to at most maxPersistReasonBytes on a UTF-8
// rune boundary, so the shipped reason is always valid UTF-8.
func boundPersistReason(reason string) string {
	if len(reason) <= maxPersistReasonBytes {
		return reason
	}
	cut := maxPersistReasonBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

// persistAndReportAcceptanceScenarios is the run() glue around
// persistAcceptanceScenarios: it resolves the push remote + token, runs the
// persist step against the provisioned acceptance tree, redacts the persist
// reason with the stage's known values (#5307 SS5), emits
// acceptance_scenarios_persisted, ships acceptance_scenarios_pushed on a push
// and acceptance_scenarios_not_pushed on every other exit (#5307), and settles
// the deferred drop reporter — disarmed ONLY by a successful pushed report (or
// an already-ledgered retirement set); every other outcome is noted as the
// drop reason. Never changes the stage outcome.
//
// known is the stage's acceptanceKnown set (the one redactAcceptanceVerdict
// uses). It is applied BEFORE the log line, the drop-reporter note and the
// report, because the reason can carry agent-choosable file names
// (dirty_before_write: <paths>) and git stderr.
func persistAndReportAcceptanceScenarios(ctx context.Context, cfg config, client uploadClient, issued *upload.IssuedKey,
	in acceptanceReplayInputs, headSHA string, verdict []byte, drop *retirementDropReporter, known *redaction.KnownValues, logSink io.Writer) {
	pin := acceptancePersistInputs{
		treeDir:     acceptanceTreePath(cfg.runID, cfg.stageID),
		runBranch:   in.runBranch,
		issue:       in.issue,
		prNumber:    in.prNumber,
		headSHA:     headSHA,
		runID:       cfg.runID,
		criteria:    in.criteria,
		retired:     in.retired,
		verdict:     verdict,
		authorName:  cfg.commitAuthorName,
		authorEmail: cfg.commitAuthorEmail,

		restoreAuthority: in.restoreAuthority,
	}
	// Resolve the remote + credential only when a push can happen: the token
	// mint is best-effort (mintBaseAuthToken degrades to ambient auth).
	if in.runBranch != "" {
		pin.remoteURL = acceptancePersistRemoteURL(cfg)
		if pin.remoteURL == "" {
			// Approval condition 3: name the UNDERLYING reason on the one site
			// that degrades silently, so "no remote configured" and "forge
			// misconfigured" are distinguishable in persist_skipped.
			pin.remoteSkipDetail = acceptancePersistRemoteSkipDetail(cfg)
		}
		if pin.remoteURL != "" {
			pin.pushToken = mintBaseAuthToken(ctx, cfg, client, issued, logSink)
		}
	}
	res := persistAcceptanceScenarios(ctx, pin, newPusher(), logSink)
	// SS5: redact the reason with the stage's known values and the default
	// patterns before it reaches any sink — the log line, the drop reporter
	// and the not-pushed report all carry this one redacted string.
	if res.reason != "" {
		red, _ := redaction.RedactDefaultKnown([]byte(res.reason), known)
		res.reason = string(red)
	}
	logEvent(logSink, "acceptance_scenarios_persisted", map[string]string{
		"run_id": cfg.runID, "stage_id": cfg.stageID, "outcome": res.outcome, "reason": res.reason,
		"head_sha": res.headSHA, "base_sha": res.baseSHA, "branch": in.runBranch,
		"scenario_ids": strings.Join(res.scenarioIDs, ","), "amended_ids": strings.Join(res.amended, ","),
		"retired_ids":    strings.Join(retiredIDs(in.retired), ","),
		"push_attempted": strconv.FormatBool(res.pushAttempted),
	})
	if res.outcome != persistPushed {
		if res.retirementsLedgered {
			drop.disarm("already_ledgered")
		} else {
			drop.note(res.outcome + ":" + res.reason)
		}
		reportAcceptanceScenariosNotPushed(ctx, cfg, client, issued, in.runBranch, res, logSink)
		return
	}
	if client == nil || issued == nil {
		drop.note("push_report_unsendable")
		return
	}
	if _, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID:            cfg.runID,
		StageID:          cfg.stageID,
		PrivateKey:       issued.PrivateKey,
		Outcome:          upload.OutcomeAcceptanceScenariosPushed,
		Branch:           in.runBranch,
		HeadSHA:          res.headSHA,
		BaseSHA:          res.baseSHA,
		ScenarioIDs:      res.scenarioIDs,
		RetiredScenarios: in.retired,
	}); err != nil {
		drop.note("push_report_failed: " + err.Error())
		logEvent(logSink, "acceptance_scenarios_push_report_failed", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID, "detail": err.Error(),
		})
		return
	}
	drop.disarm("pushed_and_reported")
	logEvent(logSink, "acceptance_scenarios_pushed", map[string]string{
		"run_id": cfg.runID, "stage_id": cfg.stageID, "branch": in.runBranch,
		"head_sha": res.headSHA, "base_sha": res.baseSHA,
		"scenario_ids": strings.Join(res.scenarioIDs, ","), "retired_ids": strings.Join(retiredIDs(in.retired), ","),
	})
}

// reportAcceptanceScenariosNotPushed ships the acceptance_scenarios_not_pushed
// report (#5307) for a non-push persist exit, best-effort: the backend records
// the outcome the fishhawk_await_stage acceptance hold waits for. A nil client
// or unissued key ships nothing. A ship error logs
// acceptance_scenarios_not_pushed_report_failed and never changes the stage
// outcome or the drop reporter. res.reason is already redacted by the caller;
// an empty reason falls back to the outcome name (the backend requires one).
func reportAcceptanceScenariosNotPushed(ctx context.Context, cfg config, client uploadClient, issued *upload.IssuedKey,
	runBranch string, res acceptancePersistResult, logSink io.Writer) {
	if client == nil || issued == nil {
		return
	}
	reason := res.reason
	if reason == "" {
		reason = res.outcome
	}
	if _, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID:          cfg.runID,
		StageID:        cfg.stageID,
		PrivateKey:     issued.PrivateKey,
		Outcome:        upload.OutcomeAcceptanceScenariosNotPushed,
		PersistOutcome: res.outcome,
		PushAttempted:  res.pushAttempted,
		Reason:         boundPersistReason(reason),
		Branch:         runBranch,
	}); err != nil {
		logEvent(logSink, "acceptance_scenarios_not_pushed_report_failed", map[string]string{
			"run_id": cfg.runID, "stage_id": cfg.stageID, "persist_outcome": res.outcome, "detail": err.Error(),
		})
	}
}

// maxReplayCoverageIDs caps each id list logged on acceptance_replay_coverage,
// the same 100 the backend's maxReplayCoverageIDs applies to
// acceptance_outcome_recorded.replay (#5115). maxReplayCoverageIDBytes is the
// per-id byte bound, the backend's maxFailedScenarioIDBytes.
const (
	maxReplayCoverageIDs     = 100
	maxReplayCoverageIDBytes = 256
)

// acceptanceReplayCoverageView is the LENIENT view of a shipped verdict that
// emitAcceptanceReplayCoverage reads: the row ids and the injected replay
// object, nothing else. It is decoded with plain json.Unmarshal, never the
// strict acceptanceVerdict DisallowUnknownFields decode, because the body
// carries the runner-injected top-level `replay` key that decode refuses
// (approval condition GG2).
type acceptanceReplayCoverageView struct {
	Criteria []struct {
		ID string `json:"id"`
	} `json:"criteria"`
	Replay *scenario.ReplaySet `json:"replay"`
}

// acceptanceVerdictRowIDs returns the verdict's row ids in order plus its
// injected replay object. The verdict is the validated, canonical (flat
// criteria array) body; a body that does not decode, or carries no replay
// object, is an error.
func acceptanceVerdictRowIDs(verdict []byte) ([]string, scenario.ReplaySet, error) {
	var v acceptanceReplayCoverageView
	if err := json.Unmarshal(verdict, &v); err != nil {
		return nil, scenario.ReplaySet{}, fmt.Errorf("verdict could not be decoded: %w", err)
	}
	if v.Replay == nil {
		return nil, scenario.ReplaySet{}, errors.New("verdict carries no replay object")
	}
	ids := make([]string, 0, len(v.Criteria))
	for _, c := range v.Criteria {
		ids = append(ids, c.ID)
	}
	return ids, *v.Replay, nil
}

// boundReplayCoverageIDs keeps at most maxReplayCoverageIDs ids, each cut to
// maxReplayCoverageIDBytes on a UTF-8 rune boundary, and comma-joins them.
func boundReplayCoverageIDs(ids []string) string {
	if len(ids) > maxReplayCoverageIDs {
		ids = ids[:maxReplayCoverageIDs]
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if len(id) > maxReplayCoverageIDBytes {
			cut := maxReplayCoverageIDBytes
			for cut > 0 && !utf8.RuneStart(id[cut]) {
				cut--
			}
			id = id[:cut]
		}
		out = append(out, id)
	}
	return strings.Join(out, ",")
}

// emitAcceptanceReplayCoverage logs one acceptance_replay_coverage event that
// reconciles the shipped verdict's scenario: rows against its injected replay
// object BY IDENTITY (#5115, scenario.ReconcileRows), so a served scenario
// with no row is named in the runner log before the ship. It reads the
// REDACTED verdict (approval condition GG3): every logged id — served or
// agent-authored — is the post-redaction id the backend reconciles, and each
// list is bounded by boundReplayCoverageIDs.
//
// Fields: served, complete ("true"/"false"), unreported / duplicated /
// unexpected (comma-joined, at most 100 ids each), their pre-bound
// unreported_count / duplicated_count / unexpected_count and
// unattributed_served_count (decimal integers, always rendered). logEvent
// drops empty-string values, so a list key is ABSENT when its list is empty;
// the counts are what always render. A count above the number of listed ids
// means the list was clipped.
//
// NON-FATAL: it never changes the stage outcome or the shipped body. A body
// that does not decode logs acceptance_replay_coverage_unreadable instead.
func emitAcceptanceReplayCoverage(logSink io.Writer, runID, stageID string, redactedVerdict []byte) {
	rowIDs, set, err := acceptanceVerdictRowIDs(redactedVerdict)
	if err != nil {
		logEvent(logSink, "acceptance_replay_coverage_unreadable", map[string]string{
			"run_id": runID, "stage_id": stageID, "detail": err.Error(),
		})
		return
	}
	cov := scenario.ReconcileRows(set, rowIDs)
	fields := map[string]string{
		"run_id":                    runID,
		"stage_id":                  stageID,
		"served":                    strconv.Itoa(set.Served),
		"complete":                  strconv.FormatBool(cov.Complete()),
		"unreported":                boundReplayCoverageIDs(cov.Unreported),
		"duplicated":                boundReplayCoverageIDs(cov.Duplicated),
		"unexpected":                boundReplayCoverageIDs(cov.Unexpected),
		"unreported_count":          strconv.Itoa(len(cov.Unreported)),
		"duplicated_count":          strconv.Itoa(len(cov.Duplicated)),
		"unexpected_count":          strconv.Itoa(len(cov.Unexpected)),
		"unattributed_served_count": strconv.Itoa(cov.Unattributed),
	}
	logEvent(logSink, "acceptance_replay_coverage", fields)
}

// replaySetHasCorpus reports whether the loaded corpus held ANY scenario —
// served, sampled out, or excluded by a retirement. Only then is the `replay`
// object injected into the verdict; an empty/absent corpus leaves the body
// unchanged (backend records replay:null).
func replaySetHasCorpus(set scenario.ReplaySet) bool {
	return set.CorpusSize > 0 || set.RetiredExcluded > 0 || len(set.Scenarios) > 0
}
