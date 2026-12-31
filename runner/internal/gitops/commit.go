// Package gitops contains the runner's git-write surface: create a
// branch, commit any agent edits, push to origin, and open a PR via
// GitHub's REST API. Distinct from internal/gitdiff (which is
// read-only and produces a constraint.Diff) because the write path
// is opinionated about author identity, branch naming, and the
// shape of the resulting pull-request artifact.
//
// Push auth, when a run token is supplied, is applied PER-INVOCATION as
// process-scoped git configuration rather than written to any config file.
// authConfigEnv builds GIT_CONFIG_COUNT/GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n
// entries (git >= 2.31) that set `http.<host>.extraheader` for the duration of
// exactly the git commands that talk to the remote with the token (the fetch
// paths, observeRemoteHead's ls-remote, and the push). After the maintenance
// pins (ConfigEnv, ADR-115 D2), one entry resets the extra-header list to
// empty (git-config(1): an empty value clears it), neutralizing any persisted
// or ambient extraheader — e.g. one actions/checkout wrote — so it cannot ride
// along as a duplicate Authorization header (the #199/#200 failure); the next
// sets the fresh Basic-auth header. The token
// stays off argv (env, not `-c`), preserving the no-command-line-credential
// discipline, and NOTHING is written to any config file, so there is no cleanup
// to guarantee on ANY exit path — including SIGKILL. This is the #1933 fix: the
// former persistent `git config --local` write leaked the ~1h-TTL token into
// the operator's shared $GIT_COMMON_DIR/config, where it outlived the run and
// broke every subsequent operator HTTPS git op with a 401. When no run token is
// supplied, auth is the calling environment's responsibility — in the hosted
// Actions flow (#201) actions/checkout's own extraheader authenticates, and for
// local-dev / bare-repo tests file-path remotes need no auth at all. PR
// creation (OpenPR) takes its token directly because GitHub's REST API needs an
// explicit `Authorization: Bearer <token>`.
package gitops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultRemote is the git remote ShipBranch pushes to. Always
// "origin" in the GitHub Actions checkout shape.
const DefaultRemote = "origin"

// ErrCommitWouldNotCompile is the sentinel a VerifyCommit hook wraps
// (via fmt.Errorf("%w: ...")) when the scope-only committed tree fails
// to compile because build-required files were excluded as scope drift
// (#728). CommitAndPush returns it BEFORE pushing, so the failure leaves
// origin untouched — no broken branch, no PR. The runner classifies it
// as a category-B failure (wrong-shaped output → re-scope/re-plan).
var ErrCommitWouldNotCompile = errors.New("gitops: committed tree would not compile")

// ErrCreatedOutOfScope is the general created-out-of-scope sentinel (#825,
// extending #818). It is the analogue of ErrCommitWouldNotCompile /
// ErrCommittedTestsFailed for the case where the agent CREATED net-new
// (untracked) files outside the approved scope.files: StageScoped (#581) would
// silently strip them from the scope-only commit while the in-scope edits that
// REFERENCE them land, shipping a self-inconsistent, misleadingly-green partial
// result. The gate is no longer fix-up-specific — it covers both the open-PR
// implement push and the fix-up pass; ErrFixupCreatedOutOfScope is the fix-up
// specialization that wraps this sentinel. The runner wraps the relevant value
// (via fmt.Errorf("%w: ...")) from a VerifyCommit branch and returns it BEFORE
// pushing, so origin is untouched. It is classified category-B (re-scope/re-plan).
// Only CREATED (untracked) out-of-scope files trip this; modified-but-out-of-scope
// drift stays flag-only (ADR-027).
var ErrCreatedOutOfScope = errors.New("gitops: created out-of-scope files")

// ErrFixupCreatedOutOfScope is the fix-up specialization of ErrCreatedOutOfScope
// (#818). A fix-up pass cannot widen the stage's fixed scope.files, so a net-new
// file the fix-up needed to create is out of scope by construction. It wraps
// ErrCreatedOutOfScope, so it satisfies BOTH errors.Is(err, ErrFixupCreatedOutOfScope)
// and errors.Is(err, ErrCreatedOutOfScope). The runner wraps this from the fix-up
// VerifyCommit branch and returns it BEFORE pushing, so origin is untouched. It is
// classified category-B (re-scope/re-plan); the backend's #788 fix-up recovery then
// restores the run to its pre-fix-up review gate. Only CREATED (untracked)
// out-of-scope files trip this; modified-but-out-of-scope drift stays flag-only
// (ADR-027).
var ErrFixupCreatedOutOfScope = fmt.Errorf("%w (fix-up)", ErrCreatedOutOfScope)

// ErrCommitOutOfScope is the post-commit out-of-scope assertion sentinel
// (#980): after the scope-only commit is created on the ScopeFiles path,
// CommitAndPush diffs the new commit against its parent and asserts every
// committed path matches the SAME declared-set matcher StageScoped staged
// with. A violation means the staging invariant broke — a path the drift
// report claims was excluded actually landed in the commit (run 4c2c6374's
// 21MB pre-staged binary) — so it fails loud naming each violating path,
// returned BEFORE the push (origin untouched, no broken branch, no PR).
// The runner classifies it category-B (artifact broken → re-scope/re-plan),
// symmetric with ErrCommitWouldNotCompile / ErrPushedTreeNotVerified. It is
// the commit-side complement of #960's tree-equivalence invariant: #960
// proves the pushed tree is the gate-verified tree, this proves the pushed
// commit's content is the declared scope and nothing else.
var ErrCommitOutOfScope = errors.New("gitops: commit contains out-of-scope paths")

// ErrScopeFilesMissing is the pre-push scope-completeness (shortfall) sentinel
// (#1151): the inverse of ErrCommitOutOfScope / ErrCreatedOutOfScope. After the
// scope-only commit on the standalone open-PR push path, the runner asserts the
// committed file set TOUCHES every CONCRETE declared scope.files path. When a
// declared path was NOT touched, the agent dropped an edit the approved plan
// required — the #1148 subset-PR class (run a4cfd41b: 8 declared scope files,
// only 6 committed, dropping the two edits that fixed the bug; PR #1149 opened
// anyway and burned a full review + a no-op fix-up). A VerifyCommit branch wraps
// this (via fmt.Errorf("%w: ...")) and returns it BEFORE the push, so origin is
// untouched (no broken branch, no PR). The runner classifies it category-B
// (re-scope/re-plan). Trailing-slash directory-prefix scope entries are skipped
// (a folded directory cannot require any specific touched path), so only
// exact-match concrete declared paths are enforced. The v1 gate is STRICT: an
// in-band self-exempt for a deliberately-no-op declared file is deferred to
// #1153. The gate runs only on the standalone open-PR push — fix-ups (which
// legitimately touch fewer files than the full scope) and decomposed children
// (narrowed slice scope on a shared branch) are excluded.
var ErrScopeFilesMissing = errors.New("gitops: commit did not touch every declared scope file")

// ScopeFilesMissingError is the typed form of ErrScopeFilesMissing (#1231). It
// carries the concrete declared scope.files paths the commit did NOT touch so
// the runner's scope-completeness park can record them without recomputing the
// shortfall. Unwrap returns the ErrScopeFilesMissing sentinel, so every
// existing errors.Is(err, ErrScopeFilesMissing) classification — including the
// runner's category-B mapping — keeps working unchanged.
//
// The runner returns it from the verifyCommit closure ONLY after every OTHER
// committed-tree gate (created-out-of-scope, binding-assertion, compile/test,
// verified-tree) has already passed, so when CommitAndPush sees it with
// ParkOnScopeShortfall set it is provably the SOLE gate failure — the
// missing-declared-scope-file-ONLY class (#1148/#1225). That class PARKS for an
// operator exempt/fail decision rather than failing category-B: CommitAndPush
// pushes the verified commit to the run branch anyway (so the held commit
// survives the runner exit and a later exempt resolution can open the PR from
// it, ADR-035) and surfaces ScopeShortfall instead of aborting. Any compound
// failure (missing + another gate) never reaches this type because the other
// gate returns its own non-parkable error first, keeping today's category-B.
type ScopeFilesMissingError struct {
	// Missing is the order-preserving list of concrete declared scope.files
	// paths the committed tree did not touch (the unexempted shortfall).
	Missing []string
	// Message is the full human-readable gate message (the "%w: declared N,
	// committed M" preamble). Error returns it verbatim so the runner's
	// failure-report narrative is byte-identical to the pre-#1231 wrap.
	Message string
}

func (e *ScopeFilesMissingError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return ErrScopeFilesMissing.Error()
}

// Unwrap returns the ErrScopeFilesMissing sentinel so
// errors.Is(err, ErrScopeFilesMissing) holds for the typed error.
func (*ScopeFilesMissingError) Unwrap() error { return ErrScopeFilesMissing }

// ErrCommittedTestsFailed is the test-gate analogue of
// ErrCommitWouldNotCompile (#800): the scope-only committed tree COMPILES
// (go vet passes) but a touched package's tests fail because a build- or
// test-required file was excluded as scope drift — e.g. a test fake/helper
// the plan didn't declare, present only in the agent's working tree, so the
// committed tree's tests are red while the working tree's are green
// (#780/#776). Like the compile gate it is returned BEFORE pushing, so the
// failure leaves origin untouched, and the runner classifies it as a
// category-B failure (wrong-shaped output → re-scope/re-plan).
var ErrCommittedTestsFailed = errors.New("gitops: committed tree tests failed")

// BuildRequiredDriftError is the typed carrier for the THIRD scope-completeness
// park shortfall class (#2548): build-required scope drift on a DECOMPOSED
// CHILD. A fan-out slice's scope-only committed tree compiles but its tests are
// red because a build-required file the slice needed is owned by a SIBLING
// slice, so the decomposition boundary cut a coupling. Unwrap returns the
// ErrCommittedTestsFailed sentinel, so every existing
// errors.Is(err, ErrCommittedTestsFailed) classification — the runner's
// category-B mapping and its test_gate_failed event selection — keeps its
// current verdict with no edit.
//
// It mirrors *ScopeFilesMissingError / *BindingAssertionsUnsatisfiedError
// field-for-field, and carries the same sole-failure guarantee: the runner
// returns it from the verifyCommit closure ONLY at a terminal pass point, when
// every OTHER committed-tree gate is green, so when CommitAndPush sees it with
// ParkOnBuildRequiredDrift set it is provably the SOLE gate failure. That class
// PARKS: CommitAndPush pushes the verified commit to the child's own sole-writer
// slice branch (so the slice's work survives the runner exit instead of being
// discarded) and surfaces BuildRequiredShortfall instead of aborting. Any
// compound failure returns an UNTYPED sentinel wrap from the runner's terminal
// resolver instead, keeping today's category-B abort.
//
// UNLIKE the two older classes this park is NOT exempt-eligible: the held
// commit's committed tree is RED by construction, and exempting it would open a
// PR from a red tree. The backend refuses `exempt` for it — the only admissible
// decision is `fail`, then correct the decomposition and re-run.
//
// Error() has ONE rule, byte-identical to ScopeFilesMissingError.Error(): it
// returns Message VERBATIM when Message is non-empty, and the
// ErrCommittedTestsFailed sentinel text when Message is empty.
type BuildRequiredDriftError struct {
	// Paths is the order-preserving list of scope-EXCLUDED (drift) paths the
	// committed tree needed to build — the candidate build-required set the
	// commit dropped.
	Paths []string
	// Message is the full human-readable gate message. Error returns it
	// verbatim so the runner's failure-report narrative is byte-identical to
	// the pre-#2548 wrap.
	Message string
}

func (e *BuildRequiredDriftError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return ErrCommittedTestsFailed.Error()
}

// Unwrap returns the ErrCommittedTestsFailed sentinel so
// errors.Is(err, ErrCommittedTestsFailed) holds for the typed error.
func (*BuildRequiredDriftError) Unwrap() error { return ErrCommittedTestsFailed }

// ErrPushedTreeNotVerified is the verified-SHA-invariant sentinel (#960):
// a VerifyCommit hook wraps it (via fmt.Errorf("%w: ...")) and returns it
// BEFORE the push when the staged commit's tree is NOT the tree the
// committed-tree verify gates (#651/#802) passed against and a single strict
// re-verify of the real committed HEAD did not explicitly pass. The gates
// verify a throwaway scope-only commit that is reset away; the real commit
// CommitAndPush builds later can differ (e.g. an unpinned FreshFetchBase
// fetched a moved origin/<base> between gate and push — a PinnedBaseSHA cut,
// #3973, cannot move that way), and without this check stage_state
// = succeeded would vouch for a pushed head no gate ever saw (run 07bce059).
// Returned before the push, so origin stays untouched; the runner classifies
// it category-B (artifact broken → re-scope/re-plan), symmetric with
// ErrCommitWouldNotCompile / ErrCommittedTestsFailed.
var ErrPushedTreeNotVerified = errors.New("gitops: pushed tree was not verified by the committed-tree gates")

// ErrPushNotCleared is returned by a VerifyCommit hook when the backend did not
// clear a fix-up's push. The commit exists locally, origin stays untouched, and
// no resume checkpoint is armed for it.
var ErrPushNotCleared = errors.New("gitops: fix-up push not cleared by the backend")

// ErrPushFailed is the PUSH-TRANSPORT sentinel (E45.86 / #3621): the
// gate-verified commit exists LOCALLY and every pre-push step succeeded — the
// stage, the commit, the VerifyCommit hook, the lease observation — and only
// `git push` itself failed. It is wrapped at the ONE push site in
// CommitAndPush, so a caller can distinguish "the tree is committed and the
// transport failed" (resumable: the retry can publish the same commit without
// re-invoking the agent) from every pre-commit and gate failure (not
// resumable: there is no commit to publish).
//
// DELIBERATELY NOT wrapped around the lease-observing ls-remote error
// ("gitops: observe remote head for lease"), which fires BEFORE the push: that
// one CAN mean the remote branch genuinely moved, and conflating the two would
// let a lease rejection claim a resumable checkpoint.
//
// Classification is unchanged: pushFailureCategory's default arm already
// returns "C" for a push transport fault, and this sentinel adds no new arm.
var ErrPushFailed = errors.New("gitops: push to the run branch failed")

// pushFailedError carries the ORIGINAL push error text unchanged while ALSO
// satisfying errors.Is(err, ErrPushFailed). A plain
// fmt.Errorf("%w", errors.Join(...)) would splice the sentinel's own sentence
// into the message and move every assertion that matches on the push error's
// text; a multi-error Unwrap keeps the string byte-identical and adds only the
// classification.
type pushFailedError struct{ err error }

func (e *pushFailedError) Error() string { return e.err.Error() }

func (e *pushFailedError) Unwrap() []error { return []error{e.err, ErrPushFailed} }

// ErrBaseFetchFailed is the PRE-COMMIT base-fetch sentinel (#4079): one of
// CommitAndPush's two snapshot-then-fetch arms (RebaseFromRemote,
// FreshFetchBase) had already saved the agent's uncommitted edits as a snapshot
// commit when the `git fetch` of the base — or the `git checkout -B <branch>
// FETCH_HEAD` that follows it — failed. The pinned FreshFetchBase sub-arm
// (PinnedBaseSHA, #3973) fetches nothing but returns the same typed error when
// its `git checkout -B <branch> <pin>` fails after the snapshot, so the
// recovery contract below holds there too.
// HEAD and the index are untouched (a failed fetch moves nothing, and
// git-checkout refuses before switching), the working tree is CLEAN, and the
// agent's edits live ONLY in the snapshot commit named on the typed
// BaseFetchError. That is the incident shape: the consolidated base ref did not
// resolve, the fetch failed, and the slice's work survived only because an
// operator found the stash entry by hand.
//
// It wraps nothing about the push transport, so ErrPushFailed never matches it,
// and it adds no classification arm: pushFailureCategory's default arm already
// returns category C for a git fault.
var ErrBaseFetchFailed = errors.New("gitops: base fetch failed after the agent edits were stashed")

// BaseFetchError is the typed form of ErrBaseFetchFailed. StashSHA is the
// snapshot commit this invocation's own SnapshotWorkTree created (ADR-115 D2,
// #4648) — stored at refs/fishhawk/stash/<SnapshotKey>, never on the shared
// refs/stash stack, so no other session's stash push can make it name the
// wrong commit. The field keeps its #4079 name because the snapshot is
// stash-SHAPED: `git stash apply <sha>` restores it exactly as it would a
// stash entry. Empty when there was nothing to save.
//
// The snapshot is deliberately NOT restored on this path: the caller's deferred
// working-tree restore runs on a clean tree today, and a dirty tree would change
// its behavior. The SHA is what keeps the edits recoverable
// (`git stash apply <sha>`), and the runner pins it under a durable ref.
type BaseFetchError struct {
	// Ref is the ref the failing fetch targeted (the base for FreshFetchBase,
	// the shared branch for RebaseFromRemote). On the pinned FreshFetchBase
	// sub-arm it is the declared base, FreshFetchBase, though no fetch ran.
	Ref string
	// StashSHA is the stash-shaped snapshot commit holding the agent's edits.
	StashSHA string
	// Err is the original failure, carrying the unchanged
	// "gitops: fetch <ref>: …" / "gitops: checkout <branch>: …" text.
	Err error
}

func (e *BaseFetchError) Error() string {
	msg := e.Err.Error()
	if e.StashSHA != "" {
		msg += "; agent edits preserved in snapshot commit " + e.StashSHA + " (recover with `git stash apply " + e.StashSHA + "`)"
	}
	return msg
}

// Unwrap yields BOTH the original error and the sentinel, so errors.Is matches
// ErrBaseFetchFailed and every assertion on the underlying git error still
// holds.
func (e *BaseFetchError) Unwrap() []error { return []error{e.Err, ErrBaseFetchFailed} }

// ErrFixupWorkStranded is the category-B sentinel for a fix-up pass that
// reported no changes while leaving its work behind rather than on the branch
// (#2884, run 8ae65577). The stranding shapes are a net-new stash entry (a
// stash is never a valid terminal artifact), a local HEAD that advanced past
// the fix-up base tip in unpushed commits, or work the committed-tree verify
// gate CERTIFIED that reached neither the working tree nor the branch — the
// gate records the tree object hash of the scope-only throwaway commit it
// certified, and the probe reports a stranding when that hash differs from the
// tree of the fix-up base tip (both resolved from the object graph) while the
// pass reports no changes (#3022).
//
// A DANGLING COMMIT is NOT one of these shapes and is no longer covered by any
// probe. #2884 shipped a reflog provenance walk that claimed to detect one; it
// was removed in #3023 as provably inert — its pre-pass snapshot was captured
// after the verify gate had already created and unwound its throwaway
// `fishhawk verify wip` commit, so the orphan 0421daeb/b6925a64 shape was
// already in its own baseline and skipped. The verified-tree probe covers that
// incident shape by a different route; see runner/README.md "The
// dangling-commit gap".
//
// Returned before any success report so the runner fails the stage category-B
// (re-scope/re-plan) and #788 recovery restores the pre-fix-up review gate
// instead of certifying work that is not on the pull request.
var ErrFixupWorkStranded = errors.New("gitops: fix-up work is stranded in local commits or a stash")

// ErrFixupPushNotLanded is the category-B sentinel for a fix-up pass that
// committed and pushed a head, but whose remote branch tip does not reflect
// that head afterward — the push did not land on the branch (#2884). Returned
// naming the expected pushed head and the actual remote tip (or "absent"), it
// fails the stage category-B rather than reporting fixup_pushed for a head the
// PR would not merge. A read failure of the remote tip is NOT this sentinel: an
// ls-remote fault is category-C infra, wrapped in ErrVerifyInfraFailure so it
// stays retryable in place and is never mistaken for a moved branch.
var ErrFixupPushNotLanded = errors.New("gitops: fix-up push did not land on the branch")

// ErrVerifyInfraFailure is the infrastructure-failure sentinel for a verify
// command that did not COMPLETE for a reason outside the diff (#2645): a
// tool's global lock held by a concurrent process (golangci-lint's
// `parallel golangci-lint is running`), a container-start timeout under
// daemon load (#972), or — only at the pre-push strict re-verify, and only
// where the change's own in-scope content already ran this verify command to
// completion — a command killed by a signal. That is MVP_SPEC §6 category-C
// infrastructure: the stage is retryable in place via fishhawk_retry_stage
// rather than parked for a re-scope/re-plan.
//
// It is deliberately NOT wrapped around ErrPushedTreeNotVerified or
// ErrCommittedTestsFailed: errors.Is is disjunctive, so a wrap carrying both
// would still match the category-B chain and the B verdict would survive.
// The runner's pushFailureCategory checks this sentinel FIRST for the same
// reason.
var ErrVerifyInfraFailure = errors.New("gitops: verify command failed for an infrastructure reason")

// ErrBaseRebaseConflict is the sentinel returned when reapplying the agent's
// snapshotted working-tree edits onto a freshly-fetched authoritative base
// fails with a merge conflict — the agent edited lines the base advanced past,
// so the `git stash apply <snapshot>` onto the clean fetched base conflicts
// (#866, ADR-035 follow-up). It is returned BEFORE any push (origin untouched),
// after the conflicted apply is aborted with `git reset --hard` (working tree
// reset to the clean fetched base; the snapshot commit is RETAINED at its
// refs/fishhawk/stash/ ref and named on the typed error, recoverable with
// `git stash apply <sha>` — ADR-115 D2, #4648; the shared refs/stash stack is
// never used). The runner classifies it category-B (re-base/re-plan).
// Only a real CONFLICT trips this; an unrelated restore failure keeps the
// prior generic git-error wrap. Recovery is a clean abort, not auto-resolution —
// auto-merging divergent edits would risk shipping an unreviewed (silent-bad)
// tree, the exact class the fail-loud path avoids.
var ErrBaseRebaseConflict = errors.New("gitops: stash pop conflicted reapplying agent edits onto fetched base")

// conflictCaptureByteCap bounds each captured conflict-context blob
// (ConflictHunks, StashPatch) on a BaseRebaseConflictError so a pathological
// diff cannot bloat the returned error or the re-invoke prompt built from it
// (#989).
const conflictCaptureByteCap = 64 << 10

// BaseRebaseConflictError is the typed form of ErrBaseRebaseConflict (#989):
// it carries the conflict context RestoreSnapshot captures during the clean
// abort so
// the runner can re-invoke the agent ONCE on the fresh base with both sides of
// the conflict in hand, instead of immediately failing the stage category-B.
// Unwrap returns the ErrBaseRebaseConflict sentinel, so every existing
// errors.Is classification keeps working unchanged. All context fields are
// BEST-EFFORT: a failed capture command degrades the field to empty without
// blocking or reordering the #866/#893 clean-abort sequence.
type BaseRebaseConflictError struct {
	// ConflictPaths are the repo-relative paths the conflicted pop left with
	// unmerged index entries (parsed from `git ls-files --unmerged`).
	ConflictPaths []string

	// ConflictHunks is the `git diff` of the half-applied conflicted pop —
	// the combined-diff representation carrying the conflict markers —
	// captured BETWEEN the unmerged probe and the `reset --hard` abort (the
	// only window the markers exist). Truncated to conflictCaptureByteCap.
	ConflictHunks string

	// StashPatch is the agent's snapshotted patch (`git stash show -p <sha>`),
	// captured AFTER the reset — a conflict retains the snapshot. Truncated
	// to conflictCaptureByteCap.
	StashPatch string

	// SnapshotSHA is the retained snapshot commit holding the agent's edits
	// (ADR-115 D2, #4648), set by the call site that restored it. Empty when
	// the restoring caller did not name one.
	SnapshotSHA string

	// popErr is the original `git stash apply` failure, preserved for the
	// error message.
	popErr error
}

func (e *BaseRebaseConflictError) Error() string {
	msg := ErrBaseRebaseConflict.Error() + ": working tree reset to fetched base, "
	if e.SnapshotSHA != "" {
		msg += "edits preserved in snapshot commit " + e.SnapshotSHA + " (recover with `git stash apply " + e.SnapshotSHA + "`)"
	} else {
		msg += "edits preserved in the retained snapshot commit"
	}
	msg += " — re-base the run or replan"
	if len(e.ConflictPaths) > 0 {
		msg += " (conflicted paths: " + strings.Join(e.ConflictPaths, ", ") + ")"
	}
	if e.popErr != nil {
		msg += ": " + e.popErr.Error()
	}
	return msg
}

// Unwrap returns the ErrBaseRebaseConflict sentinel so
// errors.Is(err, ErrBaseRebaseConflict) holds for the typed error.
func (*BaseRebaseConflictError) Unwrap() error { return ErrBaseRebaseConflict }

// DefaultAuthorName + DefaultAuthorEmail are the dev/CLI fallback bot
// identity used ONLY when the caller doesn't override — i.e. runs with no
// resolvable GitHub App (local-runner, CLI, dev). For App-backed runs the
// backend now resolves the App's own bot identity dynamically (App slug +
// bot user-id) and threads it through CommitAndPushArgs.AuthorName/Email,
// so attributed commits show `<slug>[bot]` rather than this constant (#722).
// Matches the pattern Actions uses for github-actions[bot] but with a
// Fishhawk slug so audit consumers can distinguish.
const (
	DefaultAuthorName  = "fishhawk-runner[bot]"
	DefaultAuthorEmail = "fishhawk-runner@users.noreply.github.com"
)

// Pusher executes git commands against a working tree. Cmd is
// overridable for tests so the helper can drive a fake git binary
// without standing up a real working copy.
type Pusher struct {
	policy CommandPolicy

	// Binary is the git executable. Empty defaults to "git".
	Binary string

	// Cmd builds the *exec.Cmd. nil defaults to exec.CommandContext.
	Cmd func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// withPolicy scopes a call class to one operation, including its retries.
func (p Pusher) withPolicy(policy CommandPolicy) *Pusher {
	p.policy = policy
	return &p
}

func (p *Pusher) command(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	return NewCommand(ctx, CommandOptions{Dir: dir, Binary: p.Binary, Cmd: p.Cmd, Policy: p.policy, Env: env}, args...)
}

// CommitAndPushArgs collects everything CommitAndPush needs.
type CommitAndPushArgs struct {
	// CommitToolchainEnv supplies sanitized hook tools to the final commit and ordinary push only.
	CommitToolchainEnv []string

	// RepoDir is the git working directory the agent edited.
	RepoDir string

	// Branch is the branch name to create. Caller is responsible
	// for namespacing (e.g. "fishhawk/run-<id>/stage-<id>").
	Branch string

	// CommitMessage is used verbatim. Multi-line messages are
	// supported via embedded newlines.
	CommitMessage string

	// AuthorName / AuthorEmail override the default bot identity.
	// Empty values fall back to DefaultAuthorName / DefaultAuthorEmail.
	AuthorName  string
	AuthorEmail string

	// Remote is the git remote name. Empty defaults to DefaultRemote.
	Remote string

	// RemoteURL is the URL `git push` targets. Required.
	// Authentication is the caller's job — actions/checkout's
	// extraheader handles HTTPS auth in the canonical Actions
	// flow; for local-dev / bare-repo tests, file-path remotes
	// don't need auth at all.
	RemoteURL string

	// PushToken, when non-empty, authenticates the remote-touching git
	// commands (the fetch paths, observeRemoteHead's ls-remote, and the
	// push) for an http/https RemoteURL. It is applied per-invocation as a
	// process-scoped `http.<host>.extraheader` via authConfigEnv's
	// GIT_CONFIG_* environment entries — NEVER written to any config file,
	// so nothing needs cleanup on any exit path (the #1933 fix). Use it to
	// supply a freshly-minted token: App installation tokens have a ~1-hour
	// TTL and a long agent run can outlive the token minted at workflow start.
	//
	// Empty value (the default) means "use ambient auth" — caller trusts
	// whatever extraheader the environment (e.g. actions/checkout) set up.
	// It is the PRE-verify credential; see RefreshPushToken for the
	// post-verify refresh the lease ls-remote and push run on (#3443).
	PushToken string

	// ForceWithLease, when true, adds --force-with-lease to the push
	// so concurrent pushes to the shared branch are rejected rather
	// than silently overwritten. Used for decomposed-child runs.
	ForceWithLease bool

	// RebaseFromRemote, when true, fetches the remote branch and
	// rebases the local work on top instead of creating a new branch
	// with checkout -b. Used for subsequent decomposed-child runs
	// where the shared branch already exists on the remote.
	// Uncommitted agent edits are snapshotted before the fetch+rebase
	// and restored afterwards.
	RebaseFromRemote bool

	// FreshFetchBase, when non-empty AND RebaseFromRemote is false,
	// names the authoritative base branch (e.g. "main") the new run
	// branch must be cut from via a fresh fetch of origin/<base>
	// instead of the ambient local HEAD. It is the standalone
	// single-writer analogue of the decomposed-child RebaseFromRemote
	// fetch path: it reuses the same snapshot -> fetch -> checkout -B
	// FETCH_HEAD -> restore machinery so the agent's uncommitted
	// edits survive while only the base changes. It exists to prevent
	// a foreign commit another writer made in the same shared local
	// checkout (the #797 shape) from riding in as the run branch base.
	// On the FreshFetchBase path the recorded BaseSHA is re-captured
	// from the freshly-fetched tip, so the value the backend records as
	// the run's fork point (artifact base_sha) is the trustworthy
	// authoritative ref. This brings the local runner to the base
	// isolation GitHub Actions' actions/checkout already provides.
	// Empty (the default) keeps the unchanged `checkout -b` path, so
	// the decomposed-child and fix-up callers are unaffected (ADR-035,
	// #861). With PinnedBaseSHA set, this arm cuts from the pin instead
	// of fetching (see PinnedBaseSHA).
	FreshFetchBase string

	// PinnedBaseSHA is the dispatch-time base the stage was judged against
	// (#3973): the commit the runner established the working tree on before
	// the agent ran (the standalone #3454 advance tip, a decomposition
	// child's wave base, or its own slice branch tip). It applies ONLY on the
	// FreshFetchBase arm (RebaseFromRemote false, FreshFetchBase non-empty)
	// and only when non-empty. There, CommitAndPush does NOT fetch the base:
	// it verifies the pin is a commit in RepoDir BEFORE snapshotting (an absent
	// object fails closed with the edits still in the working tree, never a
	// silent re-fetch of a moved tip), then snapshots, cuts Branch from the pin
	// with `checkout -B`, reapplies the edits, and records BaseSHA = the pin.
	// A base that moved mid-stage therefore cannot cause a commit-time
	// snapshot-restore conflict, and the commit is cut from the base the gates
	// verified; merge time reconciles any later movement. FreshFetchBase still
	// names the base on a *BaseFetchError from the pinned checkout. Empty (the
	// default) keeps the fetch path byte-identical for fix-ups, degrade paths
	// and every unpinned caller. The RebaseFromRemote arm ignores it.
	PinnedBaseSHA string

	// SnapshotKey names the ref the base-moving arms (RebaseFromRemote,
	// FreshFetchBase) save the agent's uncommitted edits under across the
	// checkout: refs/fishhawk/stash/<SnapshotKey> (ADR-115 D2, #4648). The
	// runner passes the stage id, so its stage-end sweep can delete a
	// snapshot a conflict retained. Empty uses a per-call random key. The
	// shared refs/stash stack is never used.
	SnapshotKey string

	// UpdateTrackingRef, when true, sets the local remote-tracking ref
	// refs/remotes/<remote>/<branch> to the pushed HEAD after a
	// successful push, so subsequent same-clone reads (decomposition
	// fan-out routing + policy base ref) observe the branch as present.
	// A URL push (git push <url> HEAD:<branch>) does not create or update
	// that tracking ref, so without this the next child in a local fan-out
	// mis-routes to the first-child `checkout -b` path (#770). The remote
	// branch tip equals the pushed HEAD, so the ref is set deterministically
	// with `git update-ref` (no fetch, no auth).
	//
	// "A URL push leaves no tracking ref" is the contract for UpdateTrackingRef
	// false, and it holds on every git because the push argv carries
	// urlPushNoTrackingArgs: git >= 2.56 would otherwise write
	// refs/remotes/<r>/<b> itself whenever exactly one configured remote has
	// the push URL, while git <= 2.55 never does (#4767). With the guard, this
	// field's explicit update-ref is the ONLY writer of the tracking ref on
	// every git. The guard depends on git's push-URL uniqueness rule and
	// reserves the remote name urlPushNoTrackingRemote; see
	// runner/README.md "URL-push tracking-ref guard".
	UpdateTrackingRef bool

	// ScopeFiles is the approved plan's declared paths (#581). When
	// non-empty, CommitAndPush stages exactly these paths instead of
	// `git add -A`, and reports any dirty-but-undeclared paths via
	// CommitAndPushResult.ScopeDrift. When empty, staging falls back
	// to `git add -A` (preserves the plan_missing_for_implement
	// behavior). Paths are repo-relative, matching scope.files entries.
	ScopeFiles []string

	// ParkOnScopeShortfall, when true, changes the disposition of a
	// missing-declared-scope-file-ONLY gate failure (#1231): when VerifyCommit
	// returns a *ScopeFilesMissingError — which the runner emits ONLY after
	// every other committed-tree gate has passed, so it is the SOLE failure —
	// CommitAndPush PUSHES the verified commit to the run branch anyway and
	// reports the shortfall via CommitAndPushResult.ScopeShortfall instead of
	// aborting the push. The held commit must survive the runner exit so a
	// later operator exempt resolution can open the PR from that exact head
	// (ADR-035: the same run writing its own branch, no re-commit). Any OTHER
	// VerifyCommit error (including a plain ErrScopeFilesMissing wrap that is
	// not the typed *ScopeFilesMissingError) still aborts the push BEFORE origin
	// is touched, unchanged. Set only on the standalone open-PR implement push;
	// false everywhere else keeps the strict #1151 category-B gate byte-identical.
	ParkOnScopeShortfall bool

	// ParkOnAssertionShortfall is the binding-assertion sibling of
	// ParkOnScopeShortfall (#2501): when VerifyCommit returns a
	// *BindingAssertionsUnsatisfiedError — which the runner emits ONLY after
	// every other committed-tree gate has passed, so it is the SOLE failure —
	// CommitAndPush PUSHES the verified commit to the run branch anyway and
	// reports the unsatisfied assertions via
	// CommitAndPushResult.AssertionShortfall instead of aborting the push. The
	// held commit must survive the runner exit so a later operator exempt
	// resolution can open the PR from that exact head (ADR-035: the same run
	// writing its own branch, no re-commit). Any OTHER VerifyCommit error
	// (including a plain ErrBindingAssertionUnsatisfied wrap that is not the
	// typed *BindingAssertionsUnsatisfiedError) still aborts the push BEFORE
	// origin is touched, unchanged. Set only on the standalone open-PR implement
	// push; false everywhere else keeps the strict #1171 category-B gate
	// byte-identical.
	ParkOnAssertionShortfall bool

	// ParkOnBuildRequiredDrift is the build-required-drift sibling of
	// ParkOnScopeShortfall / ParkOnAssertionShortfall (#2548): when VerifyCommit
	// returns a *BuildRequiredDriftError — which the runner emits ONLY after
	// every OTHER committed-tree gate has passed, so it is the SOLE failure —
	// CommitAndPush PUSHES the gate-verified commit to the child's own
	// sole-writer slice branch anyway and reports the build-required paths via
	// CommitAndPushResult.BuildRequiredShortfall instead of aborting. The slice's
	// ~25-minute pass survives the runner exit on that branch instead of being
	// discarded, and the operator gets the paths that broke the boundary. Any
	// OTHER VerifyCommit error (including a plain ErrCommittedTestsFailed wrap
	// that is not the typed *BuildRequiredDriftError, and any compound failure)
	// still aborts the push BEFORE origin is touched, unchanged. Set only on the
	// DECOMPOSED-CHILD implement push (isDecomposed && !isFixup); false
	// everywhere else keeps the strict category-B abort byte-identical.
	ParkOnBuildRequiredDrift bool

	// VerifyCommit, when non-nil, is invoked AFTER the scope-only commit
	// is created and BEFORE the push, with the new HEAD SHA and the scope
	// drift (dirty-but-undeclared paths excluded from the commit). A
	// non-nil error aborts the push and is returned to the caller verbatim
	// — because no push has happened yet, a gate failure leaves origin
	// untouched (no broken branch, no PR). This is the compile-gate hook
	// for #728: the runner supplies a callback that compiles the committed
	// tree in an isolated worktree and returns ErrCommitWouldNotCompile
	// when build-required drift was dropped. Keeping the build logic in a
	// caller-supplied callback keeps gitops toolchain-agnostic. Never
	// invoked on the NoChanges short-circuit paths.
	VerifyCommit func(ctx context.Context, headSHA string, drift []string) error

	// RefreshPushToken, when non-nil, re-resolves the push credential AFTER
	// the VerifyCommit hook returns and BEFORE the first post-verify
	// authenticated git op (observeRemoteHead's lease ls-remote, then the
	// push), rebuilding the process-scoped auth via authConfigEnv(RemoteURL,
	// fresh) (#3443). The fault it closes: PushToken is minted at the top of
	// the runner's push path, but VerifyCommit — the committed-tree gate and,
	// on verified_tree_mismatch, the FULL pushed-tree re-verify — can hold it
	// for 25-30 minutes, and the backend's CachedProvider guarantees only ~5
	// minutes of remaining life at mint. So the very first post-verify op
	// could fail `remote: Invalid username or token` on a token that was
	// valid when handed in.
	//
	// Contract: called EXACTLY ONCE on the post-verify path. A non-nil error
	// OR an empty token is a refresh FAILURE — the held auth is kept and the
	// failure is recorded, never aborting the verified commit on a backend
	// blip; it is annotated onto any subsequent auth rejection. The hook is
	// then ALSO the retry credential: an auth-rejected ls-remote or push
	// (isRemoteAuthRejected) refreshes and re-attempts EXACTLY ONCE per op.
	// The pre-verify FreshFetchBase / RebaseFromRemote fetches deliberately
	// keep the initial PushToken — they run seconds after the mint. A nil
	// hook keeps the single-token behavior byte-identical (no refresh, no
	// auth-rejected retry).
	RefreshPushToken func(ctx context.Context) (string, error)
}

// CommitAndPushResult captures the SHAs the runner needs to populate
// the pull-request artifact.
type CommitAndPushResult struct {
	// HeadSHA is the new branch tip after commit. Empty when
	// NoChanges is true.
	HeadSHA string

	// TreeSHA is the tree object hash of the pushed commit
	// (`git rev-parse HEAD^{tree}`), the content-addressed identity of
	// the exact snapshot that left the runner. Callers stamp it into
	// push/PR audit events so the trail proves the gates' verified tree
	// equals the pushed tree (#960). Empty when NoChanges is true.
	TreeSHA string

	// BaseSHA is the commit the branch was created from (i.e. HEAD
	// of the source branch immediately before our commit).
	BaseSHA string

	// NoChanges is true when the working tree had nothing staged.
	// The caller handles this as a workflow signal — typically a
	// policy_event in the trace and an early return — rather than
	// a hard failure. Branch is NOT created in this case.
	NoChanges bool

	// ScopeDrift lists dirty paths the working tree carried that were
	// NOT in the approved plan's scope.files (#581). These are
	// excluded from the commit — never staged — and surfaced for the
	// caller to flag (non-blocking, matching the spec's flag-only
	// scope-drift treatment, ADR-027). Always empty when ScopeFiles
	// was empty (the `git add -A` fallback path).
	ScopeDrift []string

	// ScopeShortfall lists the concrete declared scope.files paths the pushed
	// commit did NOT touch (#1231). Non-empty ONLY when ParkOnScopeShortfall was
	// set AND the missing-declared-scope-file gate was the sole committed-tree
	// failure: the verified commit WAS pushed to the run branch (HeadSHA/TreeSHA
	// are populated) but NO PR is implied — the caller reports a
	// scope-completeness park carrying these paths instead of opening a PR.
	// Always empty otherwise, so the existing success path is byte-identical.
	ScopeShortfall []string

	// AssertionShortfall lists the declared binding assertions the pushed commit
	// did NOT satisfy (#2501), the sibling of ScopeShortfall. Non-empty ONLY when
	// ParkOnAssertionShortfall was set AND the binding-assertion gate was the sole
	// committed-tree failure: the verified commit WAS pushed to the run branch
	// (HeadSHA/TreeSHA are populated) but NO PR is implied — the caller reports a
	// scope-completeness park carrying these assertions instead of opening a PR.
	// Always empty otherwise, so the existing success path is byte-identical.
	AssertionShortfall []BindingAssertionResult

	// BuildRequiredShortfall lists the scope-EXCLUDED paths the pushed commit
	// needed to build (#2548), the decomposed-child sibling of ScopeShortfall.
	// Non-empty ONLY when ParkOnBuildRequiredDrift was set AND the committed-tree
	// TEST gate was the sole committed-tree failure with non-empty drift: the
	// verified commit WAS pushed to the child's slice branch (HeadSHA/TreeSHA are
	// populated) but NO PR is implied — the caller reports a scope-completeness
	// park carrying these paths. Always empty otherwise, so the existing success
	// path is byte-identical.
	BuildRequiredShortfall []string
}

// CommitAndPush configures a bot author, creates Branch, stages
// every change in RepoDir, commits with CommitMessage, and pushes
// to RemoteURL. Push authentication is the caller's responsibility
// (typically via actions/checkout's pre-set extraheader). Returns
// NoChanges=true with no other side effects when the working tree
// is clean.
func (p *Pusher) CommitAndPush(ctx context.Context, args CommitAndPushArgs) (*CommitAndPushResult, error) {
	if args.RepoDir == "" {
		return nil, errors.New("gitops: RepoDir required")
	}
	if args.Branch == "" {
		return nil, errors.New("gitops: Branch required")
	}
	if args.RemoteURL == "" {
		return nil, errors.New("gitops: RemoteURL required")
	}

	authorName := orDefault(args.AuthorName, DefaultAuthorName)
	authorEmail := orDefault(args.AuthorEmail, DefaultAuthorEmail)
	remote := orDefault(args.Remote, DefaultRemote)

	// Process-scoped auth for the remote-touching git commands (#1933): build
	// the GIT_CONFIG_* extraheader entries once and pass them ONLY to the
	// fetch / ls-remote / push invocations below. Nothing is written to any
	// config file, so there is no cleanup on any exit path. Nil (ambient auth)
	// when PushToken is empty or RemoteURL is not http/https.
	authEnv, err := authConfigEnv(args.RemoteURL, args.PushToken)
	if err != nil {
		return nil, err
	}

	// Capture the base SHA before doing anything so the eventual
	// PR knows where the branch diverged.
	baseSHA, err := p.runOut(ctx, args.RepoDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("gitops: rev-parse HEAD: %w", err)
	}
	baseSHA = strings.TrimSpace(baseSHA)

	// Cheap "is the working tree dirty?" probe. `status --porcelain`
	// is empty when clean.
	status, err := p.runOut(ctx, args.RepoDir, "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("gitops: status: %w", err)
	}
	if strings.TrimSpace(status) == "" {
		return &CommitAndPushResult{NoChanges: true, BaseSHA: baseSHA}, nil
	}

	// The author/committer identity rides on the commit invocation itself
	// (ADR-115 D2, #4648). It is never written with `git config user.*`: in a
	// linked worktree that writes the SHARED $GIT_COMMON_DIR/config, which
	// every sibling worktree's stage and the operator's own commits read.
	identEnv := IdentityEnv(authorName, authorEmail)
	// The pre-commit snapshot of the agent's edits (the three base-moving
	// arms below) is stored at refs/fishhawk/stash/<key>, never on the shared
	// refs/stash stack a sibling worktree or the operator may push or pop.
	snapKey := args.SnapshotKey
	if snapKey == "" {
		snapKey = perCallSnapshotKey("commit")
	}

	if args.RebaseFromRemote {
		// Shared-branch path for subsequent decomposed children: the remote
		// branch already exists. Snapshot uncommitted agent edits, fetch the
		// remote tip over the run's own credential, reset the local branch
		// to it, restore the edits, then fall through to add+commit+push.
		//
		// The fetch targets args.RemoteURL (the authenticated HTTPS URL),
		// not the named remote — in the operator's checkout the named
		// `origin` is typically an SSH URL whose auth depends on the
		// operator's SSH agent, which may be unavailable (#772). authEnv
		// carries the run's installation token to the fetch as process-scoped
		// git config (#1933), authenticating it without writing to any config
		// file.
		//
		// #4079: the snapshot commit is named by SnapshotWorkTree itself, so
		// a fetch/checkout failure below can say where the agent's edits are
		// with no read of a shared stack another session may have pushed onto.
		snap, saved, err := p.snapshotAgentEdits(ctx, args.RepoDir, snapKey)
		if err != nil {
			return nil, err
		}
		// Fetch the remote branch tip into FETCH_HEAD. A URL fetch does not
		// create or update any refs/remotes/<name>/<branch> tracking ref, so
		// the subsequent checkout references FETCH_HEAD explicitly.
		if err := p.withPolicy(Transport).runEnvLockRetry(ctx, args.RepoDir, authEnv, "fetch", args.RemoteURL, args.Branch); err != nil {
			return nil, &BaseFetchError{Ref: args.Branch, StashSHA: snap.SHA, Err: fmt.Errorf("gitops: fetch %s: %w", args.Branch, err)}
		}
		// Create/reset the local branch to the fetched remote tip. The agent's
		// edits are snapshotted (uncommitted), so there are no local commits to
		// rebase — this is equivalent to the prior fetch+checkout+pull --rebase
		// with the branch fast-forwarded to the remote tip.
		if err := p.withPolicy(Materialize).runEnvLockRetry(ctx, args.RepoDir, nil, "checkout", "-B", args.Branch, "FETCH_HEAD"); err != nil {
			return nil, &BaseFetchError{Ref: args.Branch, StashSHA: snap.SHA, Err: fmt.Errorf("gitops: checkout %s: %w", args.Branch, err)}
		}
		if err := p.restoreAgentEdits(ctx, args.RepoDir, snap, saved); err != nil {
			return nil, err
		}
	} else if args.FreshFetchBase != "" && args.PinnedBaseSHA != "" {
		// Pinned sub-branch of the FreshFetchBase arm (#3973): cut the run
		// branch from the dispatch-time base the stage was judged against, with
		// NO base fetch, so a PR merged into the base mid-stage can neither
		// snapshot-restore-conflict the commit nor move the recorded base.
		//
		// The object check runs BEFORE the snapshot: nothing has been saved
		// yet, so an absent pin fails closed with the agent's edits still in
		// the working tree. It is deliberately NOT a BaseFetchError (there is
		// no snapshot to name) and never falls back to fetching a moved tip.
		pin := args.PinnedBaseSHA
		if _, err := p.runOut(ctx, args.RepoDir, "rev-parse", "--verify", "--quiet", pin+"^{commit}"); err != nil {
			return nil, fmt.Errorf("gitops: pinned base %s is not a commit in the repository (nothing snapshotted; the agent edits remain in the working tree): %w", pin, err)
		}
		snap, saved, err := p.snapshotAgentEdits(ctx, args.RepoDir, snapKey)
		if err != nil {
			return nil, err
		}
		// A failed checkout keeps #4079's contract exactly: the same typed
		// error, Err text and un-restored snapshot the fetch arm returns, so
		// ErrBaseFetchFailed matches and the runner pins and names it.
		if err := p.withPolicy(Materialize).runEnvLockRetry(ctx, args.RepoDir, nil, "checkout", "-B", args.Branch, pin); err != nil {
			return nil, &BaseFetchError{Ref: args.FreshFetchBase, StashSHA: snap.SHA, Err: fmt.Errorf("gitops: checkout %s: %w", args.Branch, err)}
		}
		// The pin is the commit the edits were made on, so the reapply lands
		// where it was taken; RestoreSnapshot's ErrBaseRebaseConflict machinery
		// is unchanged for the case where it was not.
		if err := p.restoreAgentEdits(ctx, args.RepoDir, snap, saved); err != nil {
			return nil, err
		}
		pinnedBase, err := p.runOut(ctx, args.RepoDir, "rev-parse", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("gitops: rev-parse pinned base: %w", err)
		}
		baseSHA = strings.TrimSpace(pinnedBase)
	} else if args.FreshFetchBase != "" {
		// Standalone single-writer path (#861, ADR-035 prevention): cut the
		// run branch from a freshly-fetched authoritative base instead of the
		// ambient local HEAD, so a foreign commit another writer made in the
		// same shared checkout (the #797 shape) cannot become the branch base.
		// Mirrors the RebaseFromRemote machinery above: authenticate the fetch
		// over RemoteURL (sidestepping a broken ambient origin, #772),
		// snapshot the agent's uncommitted scope edits, fetch the base tip into
		// FETCH_HEAD, cut the branch from that fetched tip, then reapply the
		// edits onto the clean base. A restore conflict (agent edited lines
		// the base advanced past) is detected specifically by RestoreSnapshot
		// and surfaces as ErrBaseRebaseConflict (category-B) after a clean
		// reset --hard abort, with no push and never a silent bad tree.
		snap, saved, err := p.snapshotAgentEdits(ctx, args.RepoDir, snapKey)
		if err != nil {
			return nil, err
		}
		// Base-freshness positioning (ADR-043 rev 2, #1294): this fetch sits as
		// LATE in CommitAndPush as the reapply-before-commit invariant allows.
		// Since #3973 it runs only for UNPINNED callers (fix-ups, degrade
		// paths, a child whose wave base was absent at dispatch); a pinned
		// stage takes the arm above and cuts from its dispatch-time base.
		// The fetch -> checkout -B FETCH_HEAD -> restore sequence MUST complete
		// before the staging/commit below: the checkout resets the working tree
		// to the fetched base and the restore reapplies the agent's edits onto it,
		// so the fetch cannot be deferred past the commit without committing
		// against the stale ambient base. The residual staleness window is
		// therefore the (intentionally small) interval between this fetch and
		// the commit/VerifyCommit gates — there is no later, no-cost point to
		// fetch from, so this is the freshest base a provider-agnostic fix can
		// guarantee. A base that advances AFTER the push (the post-push
		// semantic-staleness race) is out of reach here by construction and is
		// documented as an ACCEPTED known limitation in docs/ARCHITECTURE.md.
		//
		// Fetch the authoritative base branch tip into FETCH_HEAD. A URL fetch
		// does not create a refs/remotes tracking ref, so the checkout
		// references FETCH_HEAD explicitly. authEnv carries the run token to
		// the fetch as process-scoped git config (#1933, #772).
		//
		// A failure of either step below is a BaseFetchError (#4079): the edits
		// are in the snapshot commit, HEAD has not moved, and the snapshot SHA
		// is the recovery point the runner pins and names in the failure reason.
		if err := p.withPolicy(Transport).runEnvLockRetry(ctx, args.RepoDir, authEnv, "fetch", args.RemoteURL, args.FreshFetchBase); err != nil {
			return nil, &BaseFetchError{Ref: args.FreshFetchBase, StashSHA: snap.SHA, Err: fmt.Errorf("gitops: fetch %s: %w", args.FreshFetchBase, err)}
		}
		if err := p.withPolicy(Materialize).runEnvLockRetry(ctx, args.RepoDir, nil, "checkout", "-B", args.Branch, "FETCH_HEAD"); err != nil {
			return nil, &BaseFetchError{Ref: args.FreshFetchBase, StashSHA: snap.SHA, Err: fmt.Errorf("gitops: checkout %s: %w", args.Branch, err)}
		}
		if err := p.restoreAgentEdits(ctx, args.RepoDir, snap, saved); err != nil {
			return nil, err
		}
		// Re-capture baseSHA from the freshly-fetched tip (now HEAD) so the
		// recorded fork point reflects the trustworthy authoritative ref rather
		// than the stale ambient HEAD captured before the fetch. Scoped to this
		// path only — the RebaseFromRemote and plain checkout -b paths keep
		// their BaseSHA semantics unchanged.
		fetchedBase, err := p.runOut(ctx, args.RepoDir, "rev-parse", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("gitops: rev-parse fetched base: %w", err)
		}
		baseSHA = strings.TrimSpace(fetchedBase)
	} else {
		if err := p.withPolicy(Materialize).run(ctx, args.RepoDir, "checkout", "-b", args.Branch); err != nil {
			return nil, fmt.Errorf("gitops: checkout -b %s: %w", args.Branch, err)
		}
	}
	// Scope-bounded staging (#581): when the approved plan declared a
	// scope.files set, stage exactly those paths and exclude any
	// dirty-but-undeclared files (recorded as drift). Otherwise fall
	// back to `git add -A` — the plan_missing_for_implement path where
	// we have no scope to bound against.
	var scopeDrift []string
	if len(args.ScopeFiles) > 0 {
		drift, err := p.StageScoped(ctx, args.RepoDir, args.ScopeFiles)
		if err != nil {
			return nil, err
		}
		scopeDrift = drift
		// All dirty files were out of scope → nothing staged. Treat as
		// NoChanges rather than letting `git commit` fail with "nothing
		// to commit"; the caller logs the empty-changes signal (and the
		// drift) instead of a hard error.
		staged, err := p.runOut(ctx, args.RepoDir, "diff", "--cached", "--name-only")
		if err != nil {
			return nil, fmt.Errorf("gitops: diff --cached: %w", err)
		}
		if strings.TrimSpace(staged) == "" {
			return &CommitAndPushResult{NoChanges: true, BaseSHA: baseSHA, ScopeDrift: scopeDrift}, nil
		}
	} else if err := p.run(ctx, args.RepoDir, "add", "-A"); err != nil {
		return nil, fmt.Errorf("gitops: add: %w", err)
	}
	commitEnv := slices.Concat(args.CommitToolchainEnv, identEnv)
	if err := p.withPolicy(FinalCommit).runEnv(ctx, args.RepoDir, commitEnv, "commit", "--signoff", "-m", args.CommitMessage); err != nil {
		return nil, fmt.Errorf("gitops: commit: %w", err)
	}

	headSHA, err := p.runOut(ctx, args.RepoDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("gitops: rev-parse new HEAD: %w", err)
	}
	headSHA = strings.TrimSpace(headSHA)

	// Resolve the commit's tree object hash (#960) so the caller can
	// stamp the pushed snapshot's content identity into the audit chain.
	treeSHA, err := p.runOut(ctx, args.RepoDir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return nil, fmt.Errorf("gitops: rev-parse new HEAD tree: %w", err)
	}
	treeSHA = strings.TrimSpace(treeSHA)

	// Post-commit out-of-scope assertion (#980), ScopeFiles path only (the
	// add -A fallback has no scope to bound against). StageScoped's mixed
	// reset makes a violation structurally impossible, so this is the
	// fail-loud backstop proving the drift report and the commit's actual
	// content agree — returned BEFORE the push and before the (more
	// expensive) VerifyCommit gates, so origin stays untouched.
	if len(args.ScopeFiles) > 0 {
		if err := p.assertCommitInScope(ctx, args.RepoDir, headSHA, args.ScopeFiles); err != nil {
			return nil, err
		}
	}

	// Compile-gate hook (#728): verify the scope-only committed tree
	// before any push. Runs after the commit exists (so headSHA is real
	// and checkoutable in an isolated worktree) but before the push, so a
	// gate failure leaves origin untouched. scopeDrift names the files the
	// commit excluded — the candidate build-required set the callback
	// reports in its error.
	var scopeShortfall []string
	var assertionShortfall []BindingAssertionResult
	var buildRequiredShortfall []string
	if args.VerifyCommit != nil {
		if err := args.VerifyCommit(ctx, headSHA, scopeDrift); err != nil {
			// Scope-completeness park (#1231, generalized to a second shortfall
			// class by #2501): a *ScopeFilesMissingError (or a
			// *BindingAssertionsUnsatisfiedError) is the runner's signal that
			// THAT gate was the SOLE committed-tree failure (the closure runs
			// every other gate first, and returns an UNTYPED sentinel wrap for a
			// compound failure). When the caller opted into the matching park
			// flag, DON'T abort — fall through to the push so the verified commit
			// lands on the run branch, and surface the shortfall so the caller
			// reports a scope-completeness park rather than opening a PR. Any
			// other error — including a plain ErrScopeFilesMissing /
			// ErrBindingAssertionUnsatisfied wrap that is NOT the typed value —
			// still aborts before origin is touched.
			//
			// #2548 adds a THIRD arm for the decomposed-child build-required
			// class. The `default: return nil, err` arm STAYS LAST and unchanged,
			// so an untyped wrap — including a compound one — still aborts before
			// the push with origin untouched.
			var smErr *ScopeFilesMissingError
			var baErr *BindingAssertionsUnsatisfiedError
			var brErr *BuildRequiredDriftError
			switch {
			case args.ParkOnScopeShortfall && errors.As(err, &smErr):
				scopeShortfall = smErr.Missing
			case args.ParkOnAssertionShortfall && errors.As(err, &baErr):
				assertionShortfall = baErr.Unsatisfied
			case args.ParkOnBuildRequiredDrift && errors.As(err, &brErr):
				buildRequiredShortfall = brErr.Paths
			default:
				return nil, err
			}
		}
	}

	// Post-verify push-token refresh (#3443). authEnv was built from the
	// token the runner minted BEFORE the VerifyCommit hook above, which can
	// run for 25-30 minutes on the pushed-tree re-verify path — long enough
	// for a token the backend served with ~5 minutes of life to expire. So
	// when the caller supplied RefreshPushToken, re-resolve the credential
	// NOW, after verify and before the first post-verify authenticated op
	// (the lease ls-remote, then the push). A failed refresh (error or empty
	// token) keeps the held authEnv and is recorded on auth — the verified
	// commit must not die on a backend blip; the auth-rejected retry inside
	// authedRemoteOp gives it one more chance per op. Nothing is persisted
	// to any config file on either token (#1933).
	auth := &pushAuth{env: authEnv}
	if args.RefreshPushToken != nil {
		auth.refreshErr = auth.refresh(ctx, args)
	}

	pushArgs := append(urlPushNoTrackingArgs(args.RemoteURL), "push", args.RemoteURL, fmt.Sprintf("HEAD:%s", args.Branch))
	if args.ForceWithLease {
		// A *bare* --force-with-lease compares the push against the local
		// remote-tracking ref, but git cannot associate that ref with a URL
		// push (we push to RemoteURL, not the remote name; on git >= 2.56 the
		// urlPushNoTrackingArgs guard keeps that true, #4767), so a bare lease
		// on a shared-branch URL push always rejects with `(stale info)`
		// regardless of the ref's value (#767). So we always bind the lease to
		// an EXPLICIT expected-value (--force-with-lease=<branch>:<sha>), which
		// git honors on a URL push because it needs no tracking information.
		var lease string
		trackingRef := fmt.Sprintf("refs/remotes/%s/%s", remote, args.Branch)
		if track, err := p.runOut(ctx, args.RepoDir, "rev-parse", "--verify", "--quiet", trackingRef); err == nil && strings.TrimSpace(track) != "" {
			// Tracking ref present — a subsequent decomposed child, kept current
			// by this function's post-push update-ref. Lease against its value.
			lease = fmt.Sprintf("--force-with-lease=%s:%s", args.Branch, strings.TrimSpace(track))
		} else {
			// No tracking ref (the FreshFetchBase worktree case, e.g. a
			// standalone sole-writer run-owned branch after a partial prior
			// ship, #1872): a bare lease would reject on a URL push, so observe
			// the remote head DIRECTLY via ls-remote and bind the lease to it.
			// A stale self-owned ref is overwritten exactly as observed, while a
			// ref that MOVED after observation still fails the lease.
			var observed string
			lsErr := p.authedRemoteOp(ctx, args, auth, func(env []string) error {
				var err error
				observed, err = p.observeRemoteHead(ctx, args.RepoDir, args.RemoteURL, args.Branch, env)
				return err
			})
			if lsErr != nil {
				return nil, fmt.Errorf("gitops: observe remote head for lease: %w", lsErr)
			}
			if observed != "" {
				lease = fmt.Sprintf("--force-with-lease=%s:%s", args.Branch, observed)
			}
			// observed == "" → the ref does not exist yet; push plain. Creating a
			// new ref cannot be non-fast-forward, and git rejects a lease for a
			// ref it cannot verify — so no lease flag is added.
		}
		if lease != "" {
			pushArgs = append(pushArgs, lease)
		}
	}
	if err := p.authedRemoteOp(ctx, args, auth, func(env []string) error {
		return p.withPolicy(OrdinaryPush).runEnv(ctx, args.RepoDir, slices.Concat(args.CommitToolchainEnv, env), pushArgs...)
	}); err != nil {
		// E45.86 / #3621: name the transport failure with ErrPushFailed so the
		// caller can arm a push-resume checkpoint. The error STRING is unchanged
		// ("gitops: push <remote>: <err>") — only an additional sentinel is joined
		// in — so every assertion on the prefix and every pushFailureCategory
		// classification behaves exactly as before.
		return nil, &pushFailedError{err: fmt.Errorf("gitops: push %s: %w", remote, err)}
	}

	// Materialize the local remote-tracking ref to the just-pushed HEAD
	// (#770). The push above carries urlPushNoTrackingArgs, so it leaves
	// refs/remotes/<remote>/<branch> alone (git >= 2.56 would otherwise write
	// it, #4767), and without this the next decomposed child reading that ref
	// sees the shared branch as absent and mis-routes. The remote branch tip
	// equals headSHA because we just pushed local HEAD to it, so this is exact
	// with no fetch and no remote auth.
	if args.UpdateTrackingRef {
		trackingRef := fmt.Sprintf("refs/remotes/%s/%s", remote, args.Branch)
		if err := p.runEnvLockRetry(ctx, args.RepoDir, nil, "update-ref", trackingRef, headSHA); err != nil {
			return nil, fmt.Errorf("gitops: update tracking ref %s: %w", trackingRef, err)
		}
	}

	return &CommitAndPushResult{
		HeadSHA:        headSHA,
		TreeSHA:        treeSHA,
		BaseSHA:        baseSHA,
		ScopeDrift:     scopeDrift,
		ScopeShortfall: scopeShortfall,
		// AssertionShortfall is the #2501 sibling of ScopeShortfall: non-empty
		// only on an unsatisfied-binding-assertion-ONLY park.
		AssertionShortfall: assertionShortfall,
		// BuildRequiredShortfall is the #2548 decomposed-child sibling: non-empty
		// only on a build-required-drift-ONLY park.
		BuildRequiredShortfall: buildRequiredShortfall,
	}, nil
}

// StageScoped stages exactly the declared scope paths and returns the
// set of dirty-but-undeclared paths (scope drift). It first runs a mixed
// `git reset -q` (whole-tree, index → HEAD, working tree untouched) so the
// index is the single source of truth (#980), then reads `git status
// --porcelain -uall` to enumerate every dirty path, stages the ones that
// match a declared path via a single `git add -A -- <paths>` (per-path
// -A covers create, modify, AND delete), and returns the remainder as
// drift. Drift paths are never staged; declared paths that are clean
// are a no-op. Staging only the paths git already reports dirty means
// `git add` never errors on a pathspec that matches nothing.
//
// Index-authority postcondition: on return the index equals HEAD plus
// exactly the declared dirty paths. Without the reset, a file the agent
// pre-staged with its own `git add` was never unstaged — `git commit`
// commits the index, so the pre-staged out-of-scope file landed in the
// commit while the drift report claimed it was excluded (#980, run
// 4c2c6374's 21MB binary). The reset also makes a pre-staged net-new file
// untracked again, restoring the #818 created-out-of-scope gate's reach:
// `git ls-files --others` (UntrackedPaths) excludes index-resident files,
// so a staged net-new file was invisible to the gate.
//
// -uall (--untracked-files=all) enumerates untracked files inside a
// brand-new directory individually rather than collapsing them to a
// single directory entry (e.g. `?? backend/internal/budget/`), which
// matches no file-level scope.files entry and would be misclassified as
// drift, leaving the declared file unstaged (#691).
func (p *Pusher) StageScoped(ctx context.Context, repoDir string, scopeFiles []string) (drift []string, err error) {
	if err := p.run(ctx, repoDir, "reset", "-q"); err != nil {
		return nil, fmt.Errorf("gitops: reset index: %w", err)
	}
	status, err := p.runOut(ctx, repoDir, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("gitops: status: %w", err)
	}
	matcher := newScopeMatcher(scopeFiles)
	var toStage []string
	for _, line := range strings.Split(status, "\n") {
		path := porcelainPath(line)
		if path == "" {
			continue
		}
		if matcher.matches(path) {
			toStage = append(toStage, path)
		} else {
			drift = append(drift, path)
		}
	}
	if len(toStage) > 0 {
		addArgs := append([]string{"add", "-A", "--"}, toStage...)
		if err := p.run(ctx, repoDir, addArgs...); err != nil {
			return nil, fmt.Errorf("gitops: add scoped: %w", err)
		}
	}
	return drift, nil
}

// snapshotAgentEdits saves the agent's uncommitted edits (tracked changes and
// untracked, non-ignored files) as a stash-shaped snapshot commit at
// SnapshotRef(key) and reverts the working tree to HEAD, so the base-moving
// checkout that follows starts clean (ADR-115 D2, #4648). It replaces the
// former `git stash --include-untracked`, whose shared refs/stash stack a
// sibling worktree's stage or the operator could push onto or pop between
// this invocation's push and its pop. saved is false when there was nothing to
// save; the restore is then skipped.
func (p *Pusher) snapshotAgentEdits(ctx context.Context, repoDir, key string) (snap Snapshot, saved bool, err error) {
	snap, saved, err = p.SnapshotWorkTree(ctx, repoDir, key, nil)
	if err != nil {
		return snap, saved, fmt.Errorf("gitops: snapshot agent edits: %w", err)
	}
	return snap, saved, nil
}

// restoreAgentEdits reapplies a snapshotAgentEdits snapshot onto the
// freshly-checked-out base with RestoreSnapshot (the same `git stash apply`
// merge machinery the former `git stash pop` used, so the #866/#893/#989
// conflict contract holds unchanged) and, on success, drops its ref
// best-effort — a leftover is swept at stage end. On a restore conflict the
// ref is RETAINED and the typed *BaseRebaseConflictError names the snapshot
// commit (SnapshotSHA), so the edits stay recoverable with
// `git stash apply <sha>`. saved=false (nothing was saved) is a no-op.
func (p *Pusher) restoreAgentEdits(ctx context.Context, repoDir string, snap Snapshot, saved bool) error {
	if !saved {
		return nil
	}
	if err := p.RestoreSnapshot(ctx, repoDir, snap); err != nil {
		return withSnapshotSHA(err, snap)
	}
	_ = p.DropSnapshot(ctx, repoDir, snap)
	return nil
}

// withSnapshotSHA stamps snap's commit onto a *BaseRebaseConflictError in
// err's chain, so the conflict error names where the edits are kept. Any
// other error is returned unchanged.
func withSnapshotSHA(err error, snap Snapshot) error {
	var bre *BaseRebaseConflictError
	if errors.As(err, &bre) {
		bre.SnapshotSHA = snap.SHA
	}
	return err
}

// perCallSnapshotKey returns a snapshot key unique to one call, for a caller
// that has no stage-scoped key (CleanDriftPaths, RestoreHeadPreserving, a
// CommitAndPush with no SnapshotKey): two concurrent calls in sibling
// worktrees can never share a snapshot ref.
func perCallSnapshotKey(kind string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to a
		// time-derived suffix rather than a shared constant.
		return fmt.Sprintf("%s-%d", kind, time.Now().UnixNano())
	}
	return kind + "-" + hex.EncodeToString(b[:])
}

// unmergedConflictPaths parses `git ls-files --unmerged` output (lines of
// `<mode> <sha> <stage>\t<path>`, up to three stage entries per conflicted
// path) into a deduplicated, order-preserving path list.
func unmergedConflictPaths(unmerged string) []string {
	seen := make(map[string]bool)
	var paths []string
	for _, line := range strings.Split(unmerged, "\n") {
		_, path, ok := strings.Cut(line, "\t")
		if !ok || path == "" || seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return paths
}

// truncateCapture bounds a captured conflict-context blob to
// conflictCaptureByteCap, annotating the cut so a truncated capture is
// distinguishable from a complete one.
func truncateCapture(s string) string {
	if len(s) <= conflictCaptureByteCap {
		return s
	}
	return s[:conflictCaptureByteCap] + "\n… [truncated]"
}

// scopeMatcher is the single source of truth for "does this repo-relative
// path match the declared scope.files set" (#980). StageScoped partitions
// dirty paths with it, and assertCommitInScope re-checks the committed
// paths against it, so staging and the post-commit assertion can never
// disagree on what "in scope" means. Declared entries split into exact-match
// paths and trailing-slash directory prefixes: a trailing-slash entry (#824)
// is a folded directory — every created file beneath it matches — while a
// plain entry stays exact-match, so a regular file never prefix-matches a
// sibling (foo/bar.go must never match foo/bar.go.bak).
type scopeMatcher struct {
	declared    map[string]bool
	dirPrefixes []string
}

func newScopeMatcher(scopeFiles []string) scopeMatcher {
	m := scopeMatcher{declared: make(map[string]bool, len(scopeFiles))}
	for _, f := range scopeFiles {
		if strings.HasSuffix(f, "/") {
			m.dirPrefixes = append(m.dirPrefixes, f)
			continue
		}
		m.declared[f] = true
	}
	return m
}

func (m scopeMatcher) matches(path string) bool {
	return m.declared[path] || hasDirPrefix(path, m.dirPrefixes)
}

// assertCommitInScope enforces the post-commit out-of-scope assertion
// (#980): every path the commit changed relative to its parent must match
// the declared scope set. It runs `git diff-tree -r -z --no-commit-id
// --name-only <sha>` — the commit produced by the staging path is always
// parented (CommitAndPush captures a pre-existing HEAD as BaseSHA before
// committing), so diff-tree lists its changes against that parent; -z
// yields NUL-separated unquoted paths, immune to core.quotePath quoting.
// Any committed path outside the matcher returns ErrCommitOutOfScope
// naming each violating path; callers invoke it BEFORE the push so a
// violation leaves origin untouched.
func (p *Pusher) assertCommitInScope(ctx context.Context, repoDir, headSHA string, scopeFiles []string) error {
	violations, err := outOfScopePaths(ctx, p, repoDir, headSHA, scopeFiles)
	if err != nil {
		return err
	}
	if len(violations) > 0 {
		return fmt.Errorf("%w: commit %s contains %d path(s) outside the declared scope.files: %s",
			ErrCommitOutOfScope, headSHA, len(violations), strings.Join(violations, ", "))
	}
	return nil
}

// OutOfScopePaths returns, in diff-tree order, every path the commit at headSHA
// changed relative to its parent that does NOT match the declared scope set —
// nil when the commit is entirely in scope. It is the exported read of the
// post-commit scope assertion (#980): the SAME diff-tree enumeration and the
// SAME newScopeMatcher assertCommitInScope uses (both call outOfScopePaths), so
// a caller re-checking a commit it did not make — the reverify resume's held
// commit (#4190) — and the push path can never disagree on what "in scope"
// means. A diff-tree failure (an unknown sha) is an error, never an empty set.
//
// Package-level (not a *Pusher method) like MissingScopeFiles: the caller has
// no *Pusher in scope.
func OutOfScopePaths(ctx context.Context, repoDir, headSHA string, scopeFiles []string) ([]string, error) {
	return outOfScopePaths(ctx, &Pusher{}, repoDir, headSHA, scopeFiles)
}

// outOfScopePaths is the shared body of assertCommitInScope and
// OutOfScopePaths. `git diff-tree -r -z --no-commit-id --name-only <sha>` — the
// commit is always parented, so diff-tree lists its changes against that
// parent; -z yields NUL-separated unquoted paths, immune to core.quotePath.
func outOfScopePaths(ctx context.Context, p *Pusher, repoDir, headSHA string, scopeFiles []string) ([]string, error) {
	out, err := p.runOut(ctx, repoDir, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", headSHA)
	if err != nil {
		return nil, fmt.Errorf("gitops: diff-tree %s: %w", headSHA, err)
	}
	matcher := newScopeMatcher(scopeFiles)
	var violations []string
	for _, path := range strings.Split(out, "\x00") {
		if path == "" {
			continue
		}
		if !matcher.matches(path) {
			violations = append(violations, path)
		}
	}
	return violations, nil
}

// MissingScopeFiles enforces the pre-push scope-completeness (shortfall) gate
// (#1151): it enumerates the file set the commit at headSHA changed relative to
// its parent and returns BOTH the subset of declared CONCRETE paths the commit
// did NOT touch (missing) and the full committed path set (committed). It is the
// inverse of assertCommitInScope — that proves every committed path is declared,
// this proves every declared concrete path is committed.
//
// It runs `git diff-tree -r -z --no-commit-id --name-only <headSHA>` — the same
// NUL-separated, quotePath-immune enumeration assertCommitInScope relies on (the
// commit is always parented, so diff-tree lists its FULL change set against the
// parent, not an incremental delta). A delete-operation declared path the commit
// actually deletes shows up as a changed (status D) path, so it counts as
// touched and does not false-trip. Trailing-slash directory-prefix declared
// entries are skipped (newScopeMatcher's split semantics) — a folded directory
// cannot require any specific touched path — so only exact-match concrete paths
// are required. Non-repo-relative declared entries (absolute, or '..'-traversal)
// are skipped too: a `git diff-tree --name-only` file set is always
// repo-relative, so such a path can never match a committed path and counting it
// toward the shortfall would be a guaranteed false-trip — the defensive
// companion (#1155) to the #730 prose-extractor fix.
// The returned committed set lets the caller render the precise
// "declared N scope files, committed M" message and populate the
// scope_files_missing event from real data rather than a recomputation.
//
// Package-level (not a *Pusher method) like UntrackedPaths: the caller is the
// VerifyCommit closure with no *Pusher in scope.
func MissingScopeFiles(ctx context.Context, repoDir, headSHA string, declared []string) (missing []string, committed []string, err error) {
	out, err := (&Pusher{}).runOut(ctx, repoDir, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", headSHA)
	if err != nil {
		return nil, nil, fmt.Errorf("gitops: diff-tree %s: %w", headSHA, err)
	}
	present := make(map[string]bool)
	for _, path := range strings.Split(out, "\x00") {
		if path == "" {
			continue
		}
		if !present[path] {
			present[path] = true
			committed = append(committed, path)
		}
	}
	// Require only the exact-match concrete declared paths: a trailing-slash
	// entry is a folded directory prefix (#824) that cannot require any specific
	// touched path. Iterate the declared slice (not newScopeMatcher's map) to
	// keep the missing list order-preserving.
	for _, d := range declared {
		if strings.HasSuffix(d, "/") {
			continue
		}
		// A non-repo-relative declared path (absolute, or '..'-traversal) can
		// never appear in a repo-relative diff-tree file set, so requiring it
		// would be a guaranteed false-trip. The #730 prose extractor now drops
		// such tokens at the source; this is the defensive companion (#1155).
		if strings.HasPrefix(d, "/") || strings.Contains(d, "..") {
			continue
		}
		if !present[d] {
			missing = append(missing, d)
		}
	}
	return missing, committed, nil
}

// hasDirPrefix reports whether path lies under any of the trailing-slash
// directory prefixes (#824). `git status --porcelain -uall` lists each
// created file by its full repo-relative path, so a file inside a folded
// directory (e.g. `corpus/newcase/`) surfaces as `corpus/newcase/x.json` and
// matches the prefix. An empty prefix list short-circuits to false.
func hasDirPrefix(path string, dirPrefixes []string) bool {
	for _, prefix := range dirPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// UntrackedPaths returns the subset of candidates that git reports as
// untracked (created, non-gitignored) in repoDir — i.e. brand-new files
// the working tree carries that are not in the index. It runs
// `git ls-files --others --exclude-standard` (the supported enumeration of
// untracked, non-ignored files) and intersects the result with candidates.
//
// This isolates the created-vs-modified distinction the fix-up scope gate
// (#818) needs: a modified-but-out-of-scope tracked file is flag-only drift
// (ADR-027), but a CREATED out-of-scope file would be silently stripped from a
// fix-up's scope-only commit while the in-scope change that references it lands.
// It is a package-level function (not a *Pusher method) because the caller is a
// VerifyCommit closure with no *Pusher in scope, matching the package-level
// gate helpers.
func UntrackedPaths(ctx context.Context, repoDir string, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	out, err := (&Pusher{}).runOut(ctx, repoDir, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("gitops: ls-files --others: %w", err)
	}
	untracked := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			untracked[p] = true
		}
	}
	var created []string
	for _, c := range candidates {
		if untracked[c] {
			created = append(created, c)
		}
	}
	return created, nil
}

// CaptureHead records the operator's current checkout position so it can be
// restored after an implement/fix-up pass moves HEAD onto the run branch
// (#911). It returns the short branch name on an attached HEAD, or the raw
// commit SHA with detached=true on a detached HEAD (the hosted
// actions/checkout shape, where the workflow checks out a SHA rather than a
// branch). Either value is a valid restore target for `git checkout --force`.
//
// `git symbolic-ref --quiet --short HEAD` prints the branch short name and
// exits 0 on an attached HEAD; on a detached HEAD it exits non-zero (with
// --quiet suppressing the error text), which is how the detached case is
// detected. It is a package-level function (not a *Pusher method) to mirror
// UntrackedPaths — the caller has no *Pusher in scope.
func CaptureHead(ctx context.Context, repoDir string) (ref string, detached bool, err error) {
	out, serr := (&Pusher{}).runOut(ctx, repoDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if serr == nil {
		if branch := strings.TrimSpace(out); branch != "" {
			return branch, false, nil
		}
	}
	// Detached HEAD (or symbolic-ref produced no name): fall back to the SHA.
	sha, rerr := (&Pusher{}).runOut(ctx, repoDir, "rev-parse", "HEAD")
	if rerr != nil {
		return "", false, fmt.Errorf("gitops: capture HEAD: %w", rerr)
	}
	return strings.TrimSpace(sha), true, nil
}

// ErrBranchCheckedOutElsewhere is the fix-up preflight sentinel (#1549): the
// run branch CheckoutRemoteBranch is about to `checkout -B` is already checked
// out in ANOTHER linked worktree of the same gitdir (typically the operator's
// main working tree). git-worktree(1) permits a given branch in at most one
// linked worktree, so the on-branch `checkout -B` would fail with a raw
// exit-128 `'<branch>' is already used by worktree at '<path>'` that names
// neither the cause class nor the recovery. CheckoutRemoteBranch detects the
// competing worktree BEFORE the checkout (and before the fetch) and returns a
// message wrapping this sentinel naming the blocking path and the recovery, so
// the runner call site can classify it via errors.Is and surface a
// self-diagnosing reason token (fixup_base_worktree_conflict) instead of the
// generic fixup_base_checkout.
var ErrBranchCheckedOutElsewhere = errors.New("gitops: run branch already checked out in another worktree")

// CheckoutRemoteBranch fetches refs/heads/<branch> from the named remote
// and checks the local working tree out onto it, returning the fetched tip
// SHA so the caller can run the ADR-035 lineage comparison against the
// stage's recorded head (#967). It is the fix-up pass's base-establishment
// primitive: instead of inheriting the operator's incidental checkout, the
// runner pins the working tree to the live PR-branch tip before the agent
// is invoked.
//
// Before fetching, it runs a preflight (worktreeHoldingBranch) that detects a
// COMPETING linked worktree already holding <branch>: the on-branch
// `checkout -B <branch>` collides with such a worktree (git-worktree(1) allows
// a branch in at most one linked worktree), so the preflight returns a
// distinct, actionable error wrapping ErrBranchCheckedOutElsewhere rather than
// letting the checkout fail with a raw git-128. The preflight runs FIRST — no
// network round-trip needed and the conflict path is unit-testable without a
// remote. Resetting <branch> in the CURRENT worktree via `checkout -B` is
// legal (the operator's incidental checkout of the very run branch), so the
// current worktree is excluded from the detection. CheckoutRemoteBranchDetached
// needs no such preflight: a detached HEAD claims no branch name and never
// collides (#1361).
//
// The fetch (fetchRemoteBranchTip) pulls `+refs/heads/<branch>` into a
// transient per-call private ref (the leading + forces a non-fast-forward
// update) and then publishes the fetched tip to trackingRef, which is
// refs/remotes/<remote>/<branch> derived from the SAME remote the fetch
// targets — fetch source and compared/checked-out ref stay in lockstep by
// construction, never a hard-coded "origin" against a different remote. The
// fetch never names the shared tracking ref (--refmap= switches off git's
// opportunistic tracking-ref update), so a concurrent fetch of the same ref
// cannot fail it with a compare-and-swap error (#4835); the publish is an
// update-ref with no old value, so trackingRef deterministically holds the
// fetched tip on return regardless of the repo's fetch config. The checkout is
// `checkout -B <branch> <trackingRef>`, resetting any stale local branch of the
// same name to the fetched tip.
//
// Auth: when pushToken is non-empty and the remote resolves to an http(s)
// URL, the fetch authenticates per-invocation with a freshly-minted token via
// AuthEnvForRemote's process-scoped extraheader entries, which also RESET any
// stale persisted extraheader on the shared config so a fix-up base-checkout
// fetch cannot die on a polluted header (the run-0ae81e43 failure, #1951).
// An empty pushToken, a non-http remote, or an unresolvable remote falls back
// to ambient auth (byte-identical to before) — in the hosted Actions flow
// actions/checkout's live extraheader authenticates, and for local-dev /
// bare-repo tests file remotes need no auth at all. Like CaptureHead /
// RestoreHead it is a package-level function because the caller has no
// *Pusher in scope.
//
// createdPaths is the run's own create-operation scope subset (#2128). After
// the fetch resolves the target ref and BEFORE the `checkout -B`, any of those
// paths still sitting in the working tree as an UNTRACKED file that the target
// ref tracks is pruned by pruneStrandedCreatedFiles — otherwise a prior
// reset-to-main that stranded the run's created files makes the checkout abort
// with "untracked working tree files would be overwritten" (the #2128
// category-C fix-up_base_checkout failure). The prune is a DESTRUCTIVE removal
// doubly bounded to a safe set; see pruneStrandedCreatedFiles for the safety
// invariant. A nil/empty createdPaths reduces to prior behavior exactly.
func CheckoutRemoteBranch(ctx context.Context, repoDir, remote, branch, pushToken string, createdPaths []string) (tipSHA string, err error) {
	if branch == "" {
		return "", errors.New("gitops: branch required")
	}
	p := &Pusher{}
	competing, err := worktreeHoldingBranch(ctx, p, repoDir, branch)
	if err != nil {
		return "", err
	}
	if competing != "" {
		return "", fmt.Errorf("gitops: %w: run branch %q is checked out in worktree %q — switch that tree off the branch (git checkout main) and re-dispatch; budget intact", ErrBranchCheckedOutElsewhere, branch, competing)
	}
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	trackingRef, tip, err := fetchRemoteBranchTip(ctx, p, repoDir, remote, branch, authEnv)
	if err != nil {
		return "", err
	}
	if err := pruneStrandedCreatedFiles(ctx, p, repoDir, trackingRef, createdPaths); err != nil {
		return "", err
	}
	if err := p.withPolicy(Materialize).runEnvLockRetry(ctx, repoDir, nil, "checkout", "-B", branch, trackingRef); err != nil {
		return "", fmt.Errorf("gitops: checkout -B %s %s: %w", branch, trackingRef, err)
	}
	return tip, nil
}

// pruneStrandedCreatedFiles removes UNTRACKED working-tree files that a prior
// reset-to-main stranded at paths the run CREATES, so the subsequent
// `checkout -B <branch> <trackingRef>` is not aborted by git's "untracked
// working tree files would be overwritten by checkout" guard (the #2128
// category-C fix-up_base_checkout failure). createdPaths is the run's
// create-operation scope subset; trackingRef is the target ref the caller is
// about to check out.
//
// Safety — this is a DESTRUCTIVE removal, so each candidate is DOUBLY bounded
// and removed ONLY on positive confirmation of BOTH:
//
//  1. The path is POSITIVELY UNTRACKED. pathIsUntracked reports true only when
//     git LISTS the path as an "other" (untracked) file; a tracked path is
//     never listed, and any git error/ambiguity yields false → SKIP. We do NOT
//     use `git ls-files --error-unmatch`, whose non-zero exit conflates a
//     genuinely-untracked path with a git/repo/index/lock error: a transient
//     error on a TRACKED file would be misread as "untracked" and the file
//     deleted, losing local changes. The invariant "never remove a tracked
//     working-tree file" therefore holds even when a git predicate errors.
//  2. The target ref POSITIVELY tracks a blob at that path
//     (`git cat-file -e <trackingRef>:<path>` exits 0). A non-zero exit → SKIP,
//     so an operator's unrelated untracked file (absent from the target ref) is
//     never removed.
//
// Containment: because bound (2) requires the path to name a blob in the target
// ref's TREE, removal is bounded to paths the target ref tracks — a path that
// escapes repoDir (a "../" traversal or an absolute path) can never name a blob
// in that tree, so it is never removed. Do NOT reorder or weaken the cat-file
// guard: together with the untracked check it is the containment boundary that
// keeps this destructive step from reaching any path outside the run's own
// created, target-ref-tracked set.
func pruneStrandedCreatedFiles(ctx context.Context, p *Pusher, repoDir, trackingRef string, createdPaths []string) error {
	for _, rel := range createdPaths {
		if rel == "" {
			continue
		}
		full := filepath.Join(repoDir, rel)
		if _, err := os.Lstat(full); err != nil {
			continue // nothing on disk at this path — nothing stranded
		}
		if !pathIsUntracked(ctx, p, repoDir, rel) {
			continue // not POSITIVELY untracked — never touch a tracked file
		}
		if err := p.run(ctx, repoDir, "cat-file", "-e", trackingRef+":"+rel); err != nil {
			continue // target ref does not track this path — out of the safe set
		}
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("gitops: prune stranded created file %q: %w", rel, err)
		}
	}
	return nil
}

// pathIsUntracked reports whether rel names a working-tree file that git
// POSITIVELY reports as untracked (present in the working tree, absent from the
// index). It lists untracked files at that pathspec with
// `git ls-files --others -z -- <rel>` and returns true ONLY when the exact path
// appears in the output. This is a POSITIVE signal, deliberately distinct from
// `git ls-files --error-unmatch` (whose non-zero exit cannot tell a genuinely
// untracked path apart from a git/repo/index error): a tracked path is never
// listed here, and ANY error (bad repo/index/lock, a pathspec outside the repo)
// makes runOut return an error → false, so the caller fails safe and skips the
// destructive remove.
func pathIsUntracked(ctx context.Context, p *Pusher, repoDir, rel string) bool {
	out, err := p.runOut(ctx, repoDir, "ls-files", "--others", "-z", "--", rel)
	if err != nil {
		return false
	}
	for _, f := range strings.Split(out, "\x00") {
		if f == rel {
			return true
		}
	}
	return false
}

// worktreeHoldingBranch reports the path of any OTHER linked worktree of
// repoDir's shared gitdir that currently has <branch> checked out, or "" when
// none does. It identifies the CURRENT worktree via `git rev-parse
// --show-toplevel` and excludes it (resetting the branch in the current
// worktree via `checkout -B` is legal), then parses `git worktree list
// --porcelain` — one record per worktree, a `worktree <abs-path>` line and,
// for a branch checkout, a `branch refs/heads/<name>` line (a detached
// worktree emits `detached` instead) — mirroring the porcelain parse in
// runner/cmd/fishhawk-runner/worktree.go listWorktreePaths. Paths are compared
// canonicalized (symlink-resolved) so a macOS /var vs /private/var mismatch
// does not read a real match as a miss.
func worktreeHoldingBranch(ctx context.Context, p *Pusher, repoDir, branch string) (string, error) {
	top, err := p.runOut(ctx, repoDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("gitops: rev-parse --show-toplevel: %w", err)
	}
	current := canonWorktreePath(strings.TrimSpace(top))

	out, err := p.runOut(ctx, repoDir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("gitops: worktree list --porcelain: %w", err)
	}
	want := "branch refs/heads/" + branch
	var wtPath string
	for _, line := range strings.Split(out, "\n") {
		if wt, ok := strings.CutPrefix(line, "worktree "); ok {
			wtPath = strings.TrimSpace(wt)
			continue
		}
		if strings.TrimSpace(line) == want && wtPath != "" {
			if canonWorktreePath(wtPath) != current {
				return wtPath, nil
			}
		}
	}
	return "", nil
}

// canonWorktreePath resolves symlinks where possible, falling back to an
// absolute/cleaned path when the target cannot be resolved, so worktree paths
// from `git worktree list` and `git rev-parse --show-toplevel` compare equal
// despite a /var vs /private/var symlink split.
func canonWorktreePath(pth string) string {
	if r, err := filepath.EvalSymlinks(pth); err == nil {
		return r
	}
	if abs, err := filepath.Abs(pth); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(pth)
}

// privateFetchRefPrefix is the namespace of the per-call private ref
// fetchRemoteBranchTip fetches into. A ref here is transient: the fetch that
// creates it deletes it before returning.
const privateFetchRefPrefix = "refs/fishhawk/fetch/"

// privateFetchRefDropTimeout bounds the cancellation-independent delete of a
// private fetch ref (see dropPrivateFetchRef).
const privateFetchRefDropTimeout = 30 * time.Second

// fetchRemoteBranchTip is the shared fetch+rev-parse prologue of
// CheckoutRemoteBranch, CheckoutRemoteBranchDetached and FetchBaseTip. It
// fetches refs/heads/<branch> from the named remote and returns the
// remote-tracking ref refs/remotes/<remote>/<branch> (derived from the SAME
// remote the fetch targets — see CheckoutRemoteBranch's doc for the lockstep
// rationale) plus the fetched tip SHA. The two checkout variants diverge only
// in HOW they move the working tree onto that tip: on-branch `checkout -B`
// (fix-up) vs. detached `checkout --detach` (the decomposed-child base, #1361).
//
// The fetch NEVER names a shared ref, so it cannot lose a compare-and-swap on
// one (#4835). A fetch whose destination is the shared tracking ref reads that
// ref's old value and stores the new one only if it is still unchanged; any
// other fetch of the same remote branch (an operator's, a sibling run's) that
// lands in between fails this one with `cannot lock ref ... is at X but
// expected Y`. Instead the fetch writes a per-call PRIVATE ref
// (refs/fishhawk/fetch/tip-<hex>, unique per call via perCallSnapshotKey so
// sibling worktrees never share it), the tip is read from that ref, and it is
// then PUBLISHED to the tracking ref by an `update-ref` that carries no old
// value — a write with no compare step cannot lose a race. The private ref is
// dropped on return. Two fetch flags are load-bearing:
//
//   - --refmap= (empty): a fetch of a named remote that has a configured
//     fetch refspec also updates the matching tracking ref opportunistically,
//     WITH a compare against the value it read (git-fetch(1), CONFIGURED
//     REMOTE-TRACKING BRANCHES). A private destination alone therefore does not
//     remove the race; an empty refmap switches the opportunistic update off.
//   - --no-tags: an explicit-destination refspec auto-follows tags that point
//     into the fetched history, which would be another shared write.
//
// On return the tracking ref holds the fetched tip, so by-name readers of
// refs/remotes/<remote>/<branch> see what they always saw. This is a
// compatibility contract, not a pin: the returned SHA is bound to the private
// ref's value, but the tracking ref is last-writer-wins, so a concurrent fetch
// can move it between this publish and a later by-name read (a pre-existing
// window; the pinned-consumer design is #5039). IsLockContention still refuses
// to retry a CAS mismatch; that rule stands because this path no longer has one.
//
// authEnv carries the run token's process-scoped auth (authConfigEnv's
// GIT_CONFIG_* entries, resolved by AuthEnvForRemote) so the fetch
// authenticates per-invocation with a fresh credential and neutralizes any
// stale persisted extraheader on the shared config (#1951) — a nil authEnv
// falls back to ambient auth (byte-identical to before this seam existed).
// authEnv rides the fetch ALONE: the rev-parse, the publish and the delete are
// local and need no credential.
func fetchRemoteBranchTip(ctx context.Context, p *Pusher, repoDir, remote, branch string, authEnv []string) (trackingRef, tipSHA string, err error) {
	remote = orDefault(remote, DefaultRemote)
	trackingRef = fmt.Sprintf("refs/remotes/%s/%s", remote, branch)
	privateRef := privateFetchRefPrefix + perCallSnapshotKey("tip")
	defer dropPrivateFetchRef(ctx, p, repoDir, privateRef)
	if err := p.withPolicy(Transport).runEnvLockRetry(ctx, repoDir, authEnv, "fetch", "--no-tags", "--refmap=", remote,
		fmt.Sprintf("+refs/heads/%s:%s", branch, privateRef)); err != nil {
		return "", "", fmt.Errorf("gitops: fetch %s from %s: %w", branch, remote, err)
	}
	tip, err := p.runOut(ctx, repoDir, "rev-parse", privateRef)
	if err != nil {
		return "", "", fmt.Errorf("gitops: rev-parse %s: %w", privateRef, err)
	}
	tip = strings.TrimSpace(tip)
	if err := p.runEnvLockRetry(ctx, repoDir, nil, "update-ref", trackingRef, tip); err != nil {
		return "", "", fmt.Errorf("gitops: update-ref %s: %w", trackingRef, err)
	}
	return trackingRef, tip, nil
}

// dropPrivateFetchRef deletes a private fetch ref. It runs under a context
// detached from ctx's cancellation and bounded by privateFetchRefDropTimeout,
// so a cancelled stage still cleans up without being able to hang. The error is
// discarded: a failed delete leaves one inert ref and must not fail a fetch that
// succeeded. Because the drop is deferred it always runs after the publish, so
// the tip stays referenced throughout.
func dropPrivateFetchRef(ctx context.Context, p *Pusher, repoDir, ref string) {
	dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), privateFetchRefDropTimeout)
	defer cancel()
	_ = p.runEnvLockRetry(dropCtx, repoDir, nil, "update-ref", "-d", ref)
}

// CheckoutRemoteBranchDetached is the decomposed-child base-establishment
// path (#1361). Like CheckoutRemoteBranch it fetches the base branch tip
// from the named remote (sharing the same private-ref fetch prologue),
// but it then moves the working tree onto that tip with `git checkout
// --detach <tipSHA>` — a DETACHED HEAD that claims NO branch name.
//
// This is what fixes the #1361 collision. The on-branch `checkout -B main`
// claims the gitdir-global `main` branch name, which git refuses when the
// operator's primary checkout already has `main` checked out in another
// linked worktree (`fatal: 'main' is already used by worktree at ...`). That
// killed BOTH the run_children --parallel-isolate child (which runs in its
// own run-<child> worktree) and the host fishhawk_dispatch_stage child (which
// shares the run-<parent> worktree) at child_base_checkout. A detached HEAD
// claims no branch name, so it never collides with the operator's primary
// `main` worktree.
//
// The decomposed-child commit path does not require HEAD to be ON the base
// branch: CommitAndPush cuts each per-slice sole-writer branch fresh from a
// freshly-fetched origin/<base> (freshFetchBase routing, ADR-035), or, when the
// runner pins the tip this function returns (PinnedBaseSHA, #3973), from that
// pinned commit with no commit-time fetch, so establishing the working tree at
// the base tip via a detached HEAD is sufficient. Auth mirrors CheckoutRemoteBranch: env-scoped fresh-token auth
// (with the stale-header reset) when pushToken is supplied and the remote is
// http(s), ambient fallback otherwise (#1951). The function is package-level
// for the same reasons as CheckoutRemoteBranch.
func CheckoutRemoteBranchDetached(ctx context.Context, repoDir, remote, branch, pushToken string) (tipSHA string, err error) {
	if branch == "" {
		return "", errors.New("gitops: branch required")
	}
	p := &Pusher{}
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	_, tip, err := fetchRemoteBranchTip(ctx, p, repoDir, remote, branch, authEnv)
	if err != nil {
		return "", err
	}
	if err := p.withPolicy(Materialize).run(ctx, repoDir, "checkout", "--detach", tip); err != nil {
		return "", fmt.Errorf("gitops: checkout --detach %s: %w", tip, err)
	}
	return tip, nil
}

// FetchBaseTip fetches refs/heads/<branch> from the named remote, publishes the
// tip to the remote-tracking ref refs/remotes/<remote>/<branch> and returns the
// fetched tip SHA, WITHOUT moving the working tree. It is the checkout-less
// sibling of CheckoutRemoteBranch / CheckoutRemoteBranchDetached, sharing the
// same private-ref fetch prologue (fetchRemoteBranchTip, which never names the
// shared tracking ref and so cannot lose a compare-and-swap, #4835): the runner
// uses it to re-anchor the policy-gate/review diff to the CURRENT base-branch
// tip (matching what GitHub renders on the PR) before merge-basing, so a
// long-lived run whose local base ref lags the advanced remote no longer folds
// the base's unrelated advance into the staged diff (#1975). Because it only
// fetches (no checkout), it never touches the working tree the fix-up agent's
// edits live on.
//
// Auth mirrors the checkout variants: when pushToken is supplied and the remote
// is http(s), the fetch authenticates per-invocation via AuthEnvForRemote's
// env-scoped fresh-token entries (which reset any stale persisted extraheader);
// an empty pushToken, a non-http remote, or an unresolvable remote falls back to
// ambient auth (#1951). It is package-level for the same reason as the checkout
// variants: the caller has no *Pusher in scope.
func FetchBaseTip(ctx context.Context, repoDir, remote, branch, pushToken string) (tipSHA string, err error) {
	if branch == "" {
		return "", errors.New("gitops: branch required")
	}
	p := &Pusher{}
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	_, tip, err := fetchRemoteBranchTip(ctx, p, repoDir, remote, branch, authEnv)
	if err != nil {
		return "", err
	}
	return tip, nil
}

// RemoteHasBranch reports whether branch exists on the named remote by
// querying the remote DIRECTLY with `git ls-remote --heads <remote>
// refs/heads/<branch>` (remote defaulting to DefaultRemote, matching
// fetchRemoteBranchTip). It reports true iff the command succeeds AND its
// stdout is non-empty: `git ls-remote` exits 0 with EMPTY output for a
// no-match (a branch absent on the remote is NOT an error), so existence
// must be derived from the output, not the exit code alone.
//
// Unlike `git show-ref --verify refs/remotes/origin/<branch>` — which reads
// only LOCAL tracking refs — this queries the actual remote, so a branch
// freshly created via the GitHub API is visible without a prior fetch. That
// is the #1363 fix: a native depends_on wave-N decomposed child bases on the
// integrate-wave CONSOLIDATED branch, which the MCP creates on GitHub via
// CreateRef/MergeBranch and which therefore NEVER enters the local runner's
// tracking refs. The local-tracking show-ref guard always returned false for
// it, so the child-base establishment block silently no-oped and the
// dependent slice ran against ambient HEAD (plain main) — unable to compile
// against its predecessors, failing wave fan-in (slice_integration_error).
//
// It returns (exists, error) rather than swallowing the error: the caller
// (the runner's wave-base block) must DISTINGUISH a genuine branch-absence
// (success + empty output → false, nil → legitimate graceful skip preserving
// the #1302 degrade contract) from a remote-query FAILURE (network/auth/
// transient ls-remote error → false, err), which on a decomposed child with
// an expected base must fail loud rather than silently degrade to running
// against ambient HEAD and reintroducing the #1363 symptom. The (exists,
// error) fail-loud-vs-degrade contract is unchanged by the #1951 auth thread.
//
// Auth mirrors the checkout variants: when pushToken is supplied and the
// remote is http(s), the ls-remote authenticates per-invocation via
// AuthEnvForRemote's env-scoped fresh-token entries (which reset any stale
// persisted extraheader), else it falls back to ambient auth (#1951).
func RemoteHasBranch(ctx context.Context, repoDir, remote, branch, pushToken string) (bool, error) {
	if branch == "" {
		return false, errors.New("gitops: branch required")
	}
	remote = orDefault(remote, DefaultRemote)
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	out, err := (&Pusher{}).withPolicy(Transport).runOutEnv(ctx, repoDir, authEnv, "ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return false, fmt.Errorf("gitops: ls-remote %s %s: %w", remote, branch, err)
	}
	return strings.TrimSpace(out) != "", nil
}

// RemoteBranchTip returns the commit SHA currently at refs/heads/<branch> on
// the named remote (defaulting to DefaultRemote), or "" when the branch does
// not exist there. It is the exported, remote-NAME-addressed counterpart of
// observeRemoteHead — same `git ls-remote --heads <remote> refs/heads/<branch>`
// probe and same per-invocation AuthEnvForRemote credential as RemoteHasBranch
// (#1363), which it generalizes from a boolean to the tip itself.
//
// CONTRACT, and the reason the two failure shapes are distinct: `git ls-remote`
// exits 0 with EMPTY stdout for a no-match, so an ABSENT branch is ("", nil)
// while an ls-remote FAILURE is ("", err). The caller must not conflate them —
// a transient network/auth fault is not evidence that the branch moved.
//
// Consumer: the #2169 PR-open checkpoint resume's remote-tip guard
// (openHeldCommitPR in runner/cmd/fishhawk-runner). That resume opens a PR from
// a commit no operator reviewed at a park gate, so it re-proves the run branch
// still points at the checkpointed head before touching the forge; a tip that
// is absent, moved, or unreadable fails the stage closed rather than shipping an
// artifact whose head_sha lies.
func RemoteBranchTip(ctx context.Context, repoDir, remote, branch, pushToken string) (string, error) {
	if branch == "" {
		return "", errors.New("gitops: branch required")
	}
	remote = orDefault(remote, DefaultRemote)
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	out, err := (&Pusher{}).withPolicy(Transport).runOutEnv(ctx, repoDir, authEnv, "ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("gitops: ls-remote %s %s: %w", remote, branch, err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", nil
	}
	// Format: "<sha>\trefs/heads/<branch>". Take the leading SHA field.
	if fields := strings.Fields(line); len(fields) > 0 {
		return fields[0], nil
	}
	return "", nil
}

// RemoteBranchTipURL is the URL-addressed sibling of RemoteBranchTip: it
// returns the commit SHA at refs/heads/<branch> on the remote reachable at
// remoteURL, or "" when the branch does not exist there. Where RemoteBranchTip
// resolves a configured remote NAME (and derives its auth from that remote),
// this probes a remote URL directly — the same `git ls-remote <url>
// refs/heads/<branch>` observeRemoteHead runs — so it works on a checkout whose
// named `origin` is an unusable SSH URL (#772) and on a FreshFetchBase worktree
// with no tracking ref. It authenticates with authConfigEnv(remoteURL,
// pushToken), the identical process-scoped credential the push used (#1933), so
// an https remote resolves under the same fresh run token that pushed.
//
// CONTRACT, identical to RemoteBranchTip and load-bearing for the #2884 fix-up-
// push-landed check: `git ls-remote` exits 0 with EMPTY stdout for a no-match,
// so an ABSENT branch is ("", nil) while an ls-remote FAILURE is ("", err). The
// caller must never conflate a transient network/auth fault with evidence that
// the branch moved — the fix-up landing check maps the two to different failure
// categories (B for a genuine mismatch, C for an unreadable tip).
func RemoteBranchTipURL(ctx context.Context, repoDir, remoteURL, branch, pushToken string) (string, error) {
	if branch == "" {
		return "", errors.New("gitops: branch required")
	}
	if remoteURL == "" {
		return "", errors.New("gitops: remote URL required")
	}
	authEnv, err := authConfigEnv(remoteURL, pushToken)
	if err != nil {
		return "", fmt.Errorf("gitops: build auth env: %w", err)
	}
	out, err := (&Pusher{}).withPolicy(Transport).runOutEnv(ctx, repoDir, authEnv, "ls-remote", remoteURL, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("gitops: ls-remote %s %s: %w", remoteURL, branch, err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", nil
	}
	// Format: "<sha>\trefs/heads/<branch>". Take the leading SHA field.
	if fields := strings.Fields(line); len(fields) > 0 {
		return fields[0], nil
	}
	return "", nil
}

// observeRemoteHead returns the current commit SHA of refs/heads/<branch> on
// the remote reachable at remoteURL, or "" when the branch does not exist
// there. It queries the remote DIRECTLY (`git ls-remote <remoteURL>
// refs/heads/<branch>`) rather than a local tracking ref, so it works on the
// FreshFetchBase worktree where no refs/remotes/<remote>/<branch> exists (#1872).
// It is the observed expected-value bound into a --force-with-lease on a URL
// push: a stale self-owned ref is overwritten exactly as observed, while a ref
// that moved between observation and push fails the lease and the push fails
// loud. `git ls-remote` exits 0 with EMPTY stdout for a no-match, so absence is
// derived from the output (empty SHA), not the exit code.
//
// env carries the run token's process-scoped auth (authConfigEnv's GIT_CONFIG_*
// entries) so the ls-remote authenticates per-invocation with the same fresh
// credential the push uses (#1933) — a nil env falls back to ambient auth.
func (p *Pusher) observeRemoteHead(ctx context.Context, repoDir, remoteURL, branch string, env []string) (string, error) {
	out, err := p.withPolicy(Transport).runOutEnv(ctx, repoDir, env, "ls-remote", remoteURL, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("gitops: ls-remote %s %s: %w", remoteURL, branch, err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", nil
	}
	// Format: "<sha>\trefs/heads/<branch>". Take the leading SHA field.
	if fields := strings.Fields(line); len(fields) > 0 {
		return fields[0], nil
	}
	return "", nil
}

// pushAuth is the mutable process-scoped auth the post-verify git ops run
// under: env is authConfigEnv's GIT_CONFIG_* entries (nil = ambient auth) and
// refreshErr is the most recent FAILED RefreshPushToken call, cleared once a
// refresh succeeds, so an auth rejection can name the refresh failure that
// preceded it (#3443).
type pushAuth struct {
	env        []string
	refreshErr error
}

// refresh calls args.RefreshPushToken exactly once and, on success, rebuilds
// env from the fresh token. A non-nil error OR an empty token is a refresh
// FAILURE: env is left holding the credential it already had (an empty token
// would otherwise yield authConfigEnv's nil — an UNauthenticated op — which
// is strictly worse than retrying the held one) and the failure is returned
// for the caller to record, never to abort on.
func (a *pushAuth) refresh(ctx context.Context, args CommitAndPushArgs) error {
	fresh, err := args.RefreshPushToken(ctx)
	if err != nil {
		return err
	}
	if fresh == "" {
		return errors.New("RefreshPushToken returned an empty token")
	}
	env, err := authConfigEnv(args.RemoteURL, fresh)
	if err != nil {
		return err
	}
	a.env = env
	a.refreshErr = nil
	return nil
}

// authedRemoteOpEnvPins are appended to the env of every git invocation
// authedRemoteOp runs: GIT_TERMINAL_PROMPT=0 so a rejected credential fails
// fast (`could not read Username`) instead of blocking on a tty prompt, and
// LC_ALL=C + LANG=C so git's client-side wording is the English text
// isRemoteAuthRejected matches regardless of the host locale. Later entries
// win in exec's environment, so these override any inherited value.
var authedRemoteOpEnvPins = []string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C"}

// authedRemoteOp runs one post-verify authenticated git op (the lease
// ls-remote or the push) under auth.env plus authedRemoteOpEnvPins. When the
// op fails with an auth rejection (isRemoteAuthRejected) AND the caller
// supplied RefreshPushToken, it refreshes the credential and re-runs the op
// EXACTLY ONCE — straight-line code, never a loop — so a runner whose
// post-verify refresh fell through on a failed refresh still gets one more
// chance instead of a terminal category-C with the verified commit stranded
// locally (#3443). Every other failure (network, non-fast-forward, a lease
// rejection) is returned as the SAME error value: no refresh, no second
// attempt. A second auth rejection is wrapped `after push-token refresh:`;
// a failed retry refresh is annotated onto the original rejection; and a
// post-verify refresh that had already failed (auth.refreshErr) is named on
// either path so the record shows both faults.
func (*Pusher) authedRemoteOp(ctx context.Context, args CommitAndPushArgs, auth *pushAuth, op func(env []string) error) error {
	err := op(auth.pinnedEnv())
	if err == nil || !isRemoteAuthRejected(err) || args.RefreshPushToken == nil {
		return err
	}
	priorNote := ""
	if auth.refreshErr != nil {
		priorNote = fmt.Sprintf("; the post-verify push-token refresh had already failed: %v", auth.refreshErr)
	}
	if rerr := auth.refresh(ctx, args); rerr != nil {
		return fmt.Errorf("%w (push-token refresh after auth rejection also failed: %v%s)", err, rerr, priorNote)
	}
	if err2 := op(auth.pinnedEnv()); err2 != nil {
		return fmt.Errorf("after push-token refresh%s: %w", priorNote, err2)
	}
	return nil
}

// pinnedEnv returns env plus authedRemoteOpEnvPins as a fresh slice, so the
// held auth entries are never appended to in place.
func (a *pushAuth) pinnedEnv() []string {
	out := make([]string, 0, len(a.env)+len(authedRemoteOpEnvPins))
	out = append(out, a.env...)
	return append(out, authedRemoteOpEnvPins...)
}

// remoteAuthRejectedMarkers are the stderr fragments runOutEnv folds into a
// git error when the remote rejected the credential: GitHub's `remote:` line
// verbatim from the #3443 logs, git's own HTTP-401 wording, git's
// no-credential-available wording under GIT_TERMINAL_PROMPT=0 (the shape a
// 401 on an extraheader-authenticated request produces), and a literal 401.
// TestIsRemoteAuthRejected classifies REAL git stderr captured from a 401
// fixture, so a git wording change fails there rather than silently
// disarming the retry.
var remoteAuthRejectedMarkers = []string{
	"Invalid username or token",
	"Authentication failed for",
	"could not read Username",
	"returned error: 401",
}

// isRemoteAuthRejected reports whether err (a runOutEnv-wrapped git failure)
// carries a remote credential rejection, per remoteAuthRejectedMarkers. A
// non-fast-forward, a `stale info` lease rejection, a connection refusal and
// a 403 are all NOT auth rejections.
func isRemoteAuthRejected(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	for _, m := range remoteAuthRejectedMarkers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// IsRemoteAuthRejected is the exported form of isRemoteAuthRejected, for
// callers outside gitops that classify a runOutEnv-wrapped git failure: the
// runner's fix-up base-checkout reason mapping (fixupCheckoutFailReason in
// runner/cmd/fishhawk-runner, token fixup_base_git_auth, #5212). It shares
// the one marker set, so the retry and the failure classification cannot
// disagree about what an auth rejection looks like.
func IsRemoteAuthRejected(err error) bool {
	return isRemoteAuthRejected(err)
}

// RemoteConfigured reports whether the named remote (defaulting to
// DefaultRemote) is configured in repoDir, via `git remote get-url <remote>`:
// a configured remote prints its URL and exits 0, while an unconfigured one
// exits non-zero ("No such remote"). It is the runner's not-wired-vs-transient
// discriminator for a RemoteHasBranch failure (#1363): an ls-remote error
// against a remote that is NOT configured is the "GitHub not wired" degrade
// state (#1302) — the local-runner / bare-checkout shape with no origin — which
// must gracefully skip the wave-base establishment to ambient HEAD, NOT fail
// loud. A genuine transient ls-remote failure (network/auth/SSH-agent drop)
// against a CONFIGURED remote stays fail-loud. It collapses every probe failure
// (unconfigured, or git itself unavailable) to a single false because the
// caller only consults it on an already-errored RemoteHasBranch path, where
// "cannot confirm the remote is wired" is exactly the skip-eligible case.
func RemoteConfigured(ctx context.Context, repoDir, remote string) bool {
	remote = orDefault(remote, DefaultRemote)
	out, err := (&Pusher{}).runOut(ctx, repoDir, "remote", "get-url", remote)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}

// AuthEnvForRemote resolves the named remote's URL and builds the same
// process-scoped git-config auth entries authConfigEnv produces for the push
// path, so a PRE-INVOKE remote-touching git operation (the fix-up base-checkout
// fetch, the decomposed-child base fetch, the wave-base ls-remote, the
// acceptance-tree object fetch) can authenticate per-invocation with a freshly
// minted installation token AND reset any stale persisted extraheader on the
// shared config — the run-0ae81e43 fix-up_base_checkout failure, where a stale
// http.extraheader left in the operator's shared worktree config killed the
// fetch (#1951). It returns the GIT_CONFIG_COUNT/GIT_CONFIG_KEY_n/
// GIT_CONFIG_VALUE_n entries (maintenance pins, then reset entry + fresh
// AUTHORIZATION header),
// scoped to whichever single git invocation they are passed to via
// runEnv/runOutEnv — nothing is written to any config file.
//
// It degrades to nil — ambient auth, byte-identical to the pre-#1951 behavior —
// when pushToken is empty (no credential to inject), the named remote is not
// configured (`git remote get-url` fails), the resolved remote URL is not
// http/https (SSH / file-path remotes, where authConfigEnv also no-ops), or
// authConfigEnv errors. Degrade-to-nil rather than error is deliberate: the
// env auth is an ENHANCEMENT over the prior ambient path, and any real remote
// problem surfaces on the subsequent fetch/ls-remote itself, not here. On a
// github_actions run this preserves actions/checkout's live extraheader as the
// ambient fallback on the degrade path while upgrading the normal path to
// self-sufficient fresh-token auth.
func AuthEnvForRemote(ctx context.Context, repoDir, remote, pushToken string) []string {
	if pushToken == "" {
		return nil
	}
	remote = orDefault(remote, DefaultRemote)
	out, err := (&Pusher{}).runOut(ctx, repoDir, "remote", "get-url", remote)
	if err != nil {
		return nil
	}
	remoteURL := strings.TrimSpace(out)
	if remoteURL == "" {
		return nil
	}
	env, err := authConfigEnv(remoteURL, pushToken)
	if err != nil {
		return nil
	}
	return env
}

// RestoreHead returns the operator's checkout to ref via `git checkout
// --force` (#911). After an implement/fix-up pass the runner has switched
// HEAD onto the run branch (via CommitAndPush's `checkout -b`/`-B`), and on a
// failed pass the tree is also dirty (staged+unstaged tracked modifications).
// --force is required so the switch is not refused by those modifications: it
// discards staged and unstaged changes to TRACKED files and moves HEAD off the
// run branch. A committed run-branch commit is NOT lost — the run branch ref
// still points at it (and on the success path it was already pushed to
// origin); restoring only moves HEAD off the branch.
//
// Untracked files are intentionally left in place: `git checkout --force` does
// not remove them, and a `git clean` to do so would risk deleting operator
// files the run never touched. The caller invokes this best-effort and
// log-only — a restore failure must never override the push's primary outcome.
func RestoreHead(ctx context.Context, repoDir, ref string) error {
	if err := (&Pusher{}).withPolicy(Materialize).run(ctx, repoDir, "checkout", "--force", ref); err != nil {
		return fmt.Errorf("gitops: restore HEAD to %s: %w", ref, err)
	}
	return nil
}

// DirtyPaths enumerates every dirty repo-relative path in repoDir — staged,
// unstaged, and untracked alike — via `git status --porcelain -uall`. -uall
// lists untracked files inside a brand-new directory individually rather than
// collapsing them to one directory entry, the same per-file enumeration
// rationale as StageScoped (#691): the caller compares these paths against
// per-file drift lists, so a folded directory entry would never match. The
// runner captures this snapshot BEFORE the agent is invoked (#943) so the
// post-stage drift cleanup can tell operator pre-existing edits apart from
// agent-introduced drift. It is a package-level function (not a *Pusher
// method) to mirror CaptureHead / UntrackedPaths — the run() call site has no
// *Pusher in scope.
func DirtyPaths(ctx context.Context, repoDir string) ([]string, error) {
	out, err := (&Pusher{}).runOut(ctx, repoDir, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("gitops: status: %w", err)
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if p := porcelainPath(line); p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// CleanDriftPaths reverts the given drift paths (#943) by saving them as a
// pathspec-limited snapshot (SnapshotWorkTree with paths: tracked-modified,
// tracked-deleted and untracked drift in one step; ignored files are left
// alone) and then dropping that snapshot's ref. It never touches the shared
// refs/stash stack (ADR-115 D2, #4648): the snapshot lives at a per-call
// refs/fishhawk/stash/ ref, so an operator's or a sibling worktree's stash
// entry can be neither popped nor dropped by it. Paths that turn out to be
// clean save nothing and are a no-op success. If the drop fails the ref is
// left in place and named in the returned error for the caller to log.
//
// Known limitation: a rename's source-path deletion is not in the drift list
// (porcelainPath returns the destination), so a renamed-as-drift source may
// stay dirty — rare, flag-only, matching ADR-027's non-blocking drift posture.
func CleanDriftPaths(ctx context.Context, repoDir string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	p := &Pusher{}
	snap, saved, err := p.SnapshotWorkTree(ctx, repoDir, perCallSnapshotKey("drift"), paths)
	if err != nil {
		return fmt.Errorf("gitops: snapshot drift paths: %w", err)
	}
	if !saved {
		// The named paths were already clean — nothing to revert.
		return nil
	}
	if err := p.DropSnapshot(ctx, repoDir, snap); err != nil {
		return fmt.Errorf("gitops: drop drift snapshot (left at %s, commit %s): %w", snap.Ref, snap.SHA, err)
	}
	return nil
}

// RestoreHeadPreserving is RestoreHead with a preserved-paths carve-out
// (#943): the named paths — operator edits that pre-dated the agent — are
// saved as a pathspec-limited snapshot before the forced checkout (which would
// otherwise discard tracked modifications) and reapplied after it with
// RestoreSnapshot. An empty preserve set delegates to RestoreHead unchanged.
// The snapshot lives at a per-call refs/fishhawk/stash/ ref, never on the
// shared refs/stash stack (ADR-115 D2, #4648). The reapply carries the #989
// conflict handling: a conflict aborts cleanly (reset --hard), RETAINS the
// snapshot ref, and returns a typed error naming it — as does a failed forced
// checkout — so operator content is never silently destroyed. The ref is
// dropped only after a clean reapply. Like RestoreHead, callers invoke this
// best-effort and log-only.
func RestoreHeadPreserving(ctx context.Context, repoDir, ref string, preserve []string) error {
	if len(preserve) == 0 {
		return RestoreHead(ctx, repoDir, ref)
	}
	p := &Pusher{}
	snap, saved, err := p.SnapshotWorkTree(ctx, repoDir, perCallSnapshotKey("preserve"), preserve)
	if err != nil {
		return fmt.Errorf("gitops: snapshot operator edits: %w", err)
	}
	if err := p.withPolicy(Materialize).run(ctx, repoDir, "checkout", "--force", ref); err != nil {
		if saved {
			return fmt.Errorf("gitops: restore HEAD to %s (operator edits kept in snapshot commit %s at %s; recover with `git stash apply %s`): %w", ref, snap.SHA, snap.Ref, snap.SHA, err)
		}
		return fmt.Errorf("gitops: restore HEAD to %s: %w", ref, err)
	}
	if !saved {
		return nil
	}
	if err := p.RestoreSnapshot(ctx, repoDir, snap); err != nil {
		return fmt.Errorf("gitops: reapply operator edits after restore (kept in snapshot commit %s at %s; recover with `git stash apply %s`): %w", snap.SHA, snap.Ref, snap.SHA, withSnapshotSHA(err, snap))
	}
	if err := p.DropSnapshot(ctx, repoDir, snap); err != nil {
		return fmt.Errorf("gitops: operator edits reapplied, but dropping snapshot %s failed: %w", snap.Ref, err)
	}
	return nil
}

// StagedPaths enumerates every repo-relative path whose content is STAGED in
// the index — `git status --porcelain -uall` lines whose INDEX column X is
// not ' ' (index matches HEAD), '?' (untracked) or '!' (ignored), i.e. the
// M/A/D/R/C/T index states of git-status(1) "Short Format". It is the
// index-column twin of DirtyPaths (which returns every dirty path regardless
// of column) and exists for the #3434 unused-grant disposition: after a
// committed-tree verify gate the index equals the verified throwaway commit's
// staged set (`git reset --soft` does not touch the index), so a granted path
// that is in DirtyPaths but NOT here was modified in the working tree yet
// EXCLUDED from the verified commit. A partially-staged `MM` entry counts as
// staged (its index content is in the commit); a rename returns the
// destination path, as porcelainPath does everywhere else.
func StagedPaths(ctx context.Context, repoDir string) ([]string, error) {
	out, err := (&Pusher{}).runOut(ctx, repoDir, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("gitops: status: %w", err)
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		switch line[0] {
		case ' ', '?', '!':
			continue
		}
		if p := porcelainPath(line); p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// porcelainPath extracts the repo-relative path from one `git status
// --porcelain` line. Returns "" for blank/short lines. For a rename
// ("R  old -> new") it returns the destination path, which is what a
// plan declares for a rename. Surrounding quotes (core.quotePath, used
// for paths with special characters) are stripped.
func porcelainPath(line string) string {
	// Minimum line is "XY p": two status codes, a space, one path char.
	if len(line) < 4 {
		return ""
	}
	rest := line[3:]
	if idx := strings.Index(rest, " -> "); idx >= 0 {
		rest = rest[idx+len(" -> "):]
	}
	return strings.Trim(rest, `"`)
}

// authConfigEnv builds the process-scoped git configuration environment that
// authenticates a single remote-touching git command with the run's
// installation token, WITHOUT writing anything to any config file. It returns
// the GIT_CONFIG_COUNT / GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n entries (git
// >= 2.31) that set `http.<host>.extraheader` for the duration of the one git
// invocation. NewCommand reindexes this standalone set after the operator's
// entries and uses the maintenance pins only once:
//
//   - entries 0-1 are the maintenance pins (ConfigEnv: maintenance.auto=false,
//     gc.auto=0), so an authenticated fetch/push starts no auto-maintenance
//     pass in a repository a sibling worktree shares (ADR-115 D2, #4648);
//   - entry 2 sets the extraheader key to an EMPTY value, which per git-config(1)
//     resets the extra-header list to empty — neutralizing any persisted or
//     ambient extraheader (one actions/checkout wrote, or a stale value a prior
//     runner version left in a shared worktree config) so it cannot ride along
//     as a duplicate Authorization header (the #199/#200 failure);
//   - entry 3 sets the fresh `AUTHORIZATION: basic <b64(x-access-token:token)>`
//     (the reset still precedes the set).
//
// Because the header lives in the process environment, not a config file,
// nothing needs cleanup on ANY exit path — including SIGKILL, which a
// defer-based cleanup of a persistent write could never cover. This is the
// #1933 fix: the former persistent `git config --local` write leaked the
// ~1h-TTL token into the operator's shared $GIT_COMMON_DIR/config, where it
// outlived the run and broke every subsequent operator HTTPS git op with a 401.
//
// It returns nil (ambient auth, byte-identical to the pre-token behavior) when
// pushToken is empty, or when remoteURL is not http/https (file-path bare-repo
// tests, SSH remotes). No host is special-cased: RemoteURL is whatever the
// caller's forge resolves to (github.com, gitlab.com, or a self-managed GitLab
// host — see the runner's remoteURLFor seam, E45.80 / #3613), and the
// extraheader key is derived from that URL's OWN host via pushHost. http:// is
// accepted alongside https:// deliberately — it arises in the dumb-HTTP
// end-to-end tests and in self-hosted setups where the header IS the intended
// auth, which is what makes those tests possible without a network.
func authConfigEnv(remoteURL, pushToken string) ([]string, error) {
	if pushToken == "" {
		return nil, nil
	}
	if !strings.HasPrefix(remoteURL, "https://") && !strings.HasPrefix(remoteURL, "http://") {
		return nil, nil
	}
	host, err := pushHost(remoteURL)
	if err != nil {
		return nil, fmt.Errorf("gitops: parse remote URL: %w", err)
	}
	key := "http." + host + ".extraheader"
	header := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+pushToken))
	return ConfigEnv([2]string{key, ""}, [2]string{key, header}), nil
}

// pushHost extracts the `<scheme>://<host>/` string git config keys
// scope extraheader to. Mirrors actions/checkout's convention exactly
// so a `--replace-all` overwrites the existing entry rather than
// appending a duplicate.
func pushHost(remoteURL string) (string, error) {
	u, err := url.Parse(remoteURL)
	if err != nil {
		return "", err
	}
	return u.Scheme + "://" + u.Host + "/", nil
}

// run invokes git with cwd=dir, returning a wrapped error including
// stderr on failure so callers can see what git complained about.
func (p *Pusher) run(ctx context.Context, dir string, gitArgs ...string) error {
	return p.runEnv(ctx, dir, nil, gitArgs...)
}

// runEnv adds per-invocation settings to the filtered Git environment.
func (p *Pusher) runEnv(ctx context.Context, dir string, env []string, gitArgs ...string) error {
	_, err := p.runOutEnv(ctx, dir, env, gitArgs...)
	return err
}

// runEnvLockRetry is runEnv funnelled through RetryLockContention: a ref,
// packed-refs or index lock a sibling worktree's git briefly holds waits
// within the bounded retry instead of failing the call, while every other
// failure (a CAS mismatch included) returns on the first attempt exactly as
// runEnv would (ADR-115 D2, #4648). The child carries LockRetryLocaleEnv after
// env, so the lockfile message IsLockContention classifies is git's
// untranslated English text whatever the host locale.
func (p *Pusher) runEnvLockRetry(ctx context.Context, dir string, env []string, gitArgs ...string) error {
	pinned := append(append(make([]string, 0, len(env)+2), env...), LockRetryLocaleEnv()...)
	_, err := RetryLockContention(ctx, func() ([]byte, error) {
		out, err := p.runOutEnv(ctx, dir, pinned, gitArgs...)
		return []byte(out), err
	})
	return err
}

// runOut invokes git with cwd=dir and returns the captured stdout
// trimmed of trailing newlines. stderr is folded into the returned
// error on non-zero exit.
func (p *Pusher) runOut(ctx context.Context, dir string, gitArgs ...string) (string, error) {
	return p.runOutEnv(ctx, dir, nil, gitArgs...)
}

// NonInteractiveEnv is the environment pin that makes every git child the
// runner spawns fail FAST on a missing or unusable credential instead of
// blocking on an interactive prompt.
//
// The failure it closes (run f199dcf1 / stage b62aec66): a remote-touching
// git op met a credential challenge it could not satisfy and opened a
// terminal prompt. git read the controlling terminal from a BACKGROUND
// process group, so the kernel delivered SIGTTIN to the WHOLE group — the
// runner itself included. The runner stopped in state T executing no
// instructions: it could not report, could not retry, and could not observe
// its own deadline, so the backend reported `running` for 57 minutes behind a
// stopped process. That is also why #3598's runner-side reap-failure channel
// structurally cannot cover this class — a stopped process reports nothing —
// and why the fix must remove the PROMPT rather than add a runner-side
// timeout.
//
// The two pins are NOT of equal weight:
//
//   - GIT_TERMINAL_PROMPT=0 is LOAD-BEARING. It carries the guarantee: git
//     refuses to read a credential from the terminal and fails with
//     `could not read Username for '<url>': terminal prompts disabled`.
//   - GIT_ASKPASS=/bin/false is DEFENCE IN DEPTH. It suppresses the askpass
//     path first, before the terminal prompt is ever reached. A host or image
//     WITHOUT /bin/false is still safe: git's exec of the missing helper
//     fails and it falls back to the terminal prompt, which
//     GIT_TERMINAL_PROMPT=0 then refuses. (An EMPTY GIT_ASKPASS would fall
//     through to the next askpass source rather than suppress it, which is
//     why the pin names a program rather than "".)
//
// Two honest residuals: an ssh:// passphrase prompt is NOT covered (pinning
// GIT_SSH_COMMAND would override an operator's own), and a credential HELPER
// that opens its own GUI or tty is not covered by GIT_TERMINAL_PROMPT.
func NonInteractiveEnv() []string {
	return []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false"}
}

// runOutEnv adds per-command settings without persisting them.
func (p *Pusher) runOutEnv(ctx context.Context, dir string, env []string, gitArgs ...string) (string, error) {
	cmd := p.command(ctx, dir, env, gitArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// A push hook's output is part of stderr. Redact before shortening.
		return "", fmt.Errorf("git %s: %w (stderr: %s)",
			strings.Join(gitArgs, " "), err, strings.TrimSpace(RedactAuthHeader(stderr.String(), env)))
	}
	return stdout.String(), nil
}

// RedactAuthHeader replaces the credential authConfigEnv put into env, in the
// three forms a hook can print unchanged: the header, its base64 part and the
// decoded token. A hook that alters the value isn't covered.
func RedactAuthHeader(text string, env []string) string {
	const minSecret = 8 // shorter values would hit ordinary words
	for _, entry := range env {
		name, header, _ := strings.Cut(entry, "=")
		index, ok := strings.CutPrefix(name, "GIT_CONFIG_VALUE_")
		if !ok {
			continue
		}
		key, _ := lookupEnv(env, "GIT_CONFIG_KEY_"+index)
		if !strings.HasSuffix(strings.ToLower(key), ".extraheader") {
			continue
		}
		secrets := []string{header}
		if i := strings.LastIndexByte(header, ' '); i >= 0 {
			secrets = append(secrets, header[i+1:])
			if raw, err := base64.StdEncoding.DecodeString(header[i+1:]); err == nil {
				_, token, _ := strings.Cut(string(raw), ":")
				secrets = append(secrets, string(raw), token)
			}
		}
		for _, secret := range secrets { // longest first
			if len(secret) >= minSecret {
				text = strings.ReplaceAll(text, secret, "[REDACTED:push-credential]")
			}
		}
	}
	return text
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// PushCommittedBranchArgs collects everything PushCommittedBranch needs. It is
// the ALREADY-COMMITTED sibling of CommitAndPushArgs: the caller has already
// produced the commit (the conflict-resolution pass's single `git commit
// --no-edit`, #3202) and needs only the authorized publish step, so nothing
// here stages, commits, or rewrites the working tree.
type PushCommittedBranchArgs struct {
	// RepoDir is the git working directory holding the commit.
	RepoDir string
	// Branch is the branch to publish. The commit is pushed as
	// <HeadSHA>:refs/heads/<Branch>, so the caller need not have the branch
	// checked out by name.
	Branch string
	// RemoteURL is the URL `git push` targets. Required.
	RemoteURL string
	// PushToken authenticates the push. Applied per-invocation as
	// process-scoped git config via authConfigEnv — nothing is written to any
	// config file. Empty means ambient auth (a file-path remote in tests).
	PushToken string
	// HeadSHA is the gate-authorized commit to publish, and it is the SOURCE
	// of the push refspec — not merely something checked afterwards. It must
	// be a full hexadecimal object id (40 or 64 lowercase hex characters); a
	// symbolic source such as "HEAD" or a branch name is REFUSED, because
	// anything git resolves at push time can name a different commit than the
	// one the gate authorized. The push is ALSO confirmed against it: after
	// pushing, the remote tip is observed via ls-remote and must equal
	// HeadSHA, so a push that reported success but left the remote elsewhere
	// (a concurrent writer, a server-side hook) is a loud error rather than a
	// silent claim.
	HeadSHA string
}

// fullObjectID reports whether s is a full hexadecimal git object id — 40
// characters for SHA-1, 64 for SHA-256, lowercase only (what `git rev-parse`
// emits). Anything else, including an abbreviated id or a ref name, is
// rejected: PushCommittedBranch uses HeadSHA as the SOURCE of its refspec, and
// only an object id names a fixed commit that cannot be re-resolved to
// something else between authorization and publication.
func fullObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// PushCommittedBranchResult reports the CONFIRMED remote tip.
type PushCommittedBranchResult struct {
	// RemoteHeadSHA is what ls-remote reported for refs/heads/<Branch> after
	// the push. Always equal to Args.HeadSHA on a nil error.
	RemoteHeadSHA string
}

// PushCommittedBranch publishes an already-committed branch tip and CONFIRMS
// the remote advanced to it (#3202).
//
// It is deliberately narrower than CommitAndPush: no checkout, no staging, no
// commit, no rebase, no lease. The conflict-resolution pass has already made
// its single merge commit under a passing confinement gate, and the only thing
// left is the authorized write — routed through this package so it reuses the
// same process-scoped authConfigEnv auth the implement push uses and the same
// observeRemoteHead confirmation.
//
// The publish is PINNED to args.HeadSHA. The refspec source is the authorized
// object id itself (`<HeadSHA>:refs/heads/<Branch>`), never `HEAD` — a
// symbolic source is resolved by git at push time, so a local HEAD that moved
// after the confinement gate ran (an agent-spawned background process outlives
// the agent's own turn, and .git is outside the working tree its contract
// confines it to) would publish an UNAUTHORIZED commit and only then be caught
// by the confirmation below, after the remote write. Pinning the source makes
// the wrong write unreachable rather than merely reported: a moved HEAD now
// changes nothing about what is published, and a HeadSHA that is not a full
// object id is refused before any remote is contacted.
//
// The remote-tip check remains load-bearing for what pinning cannot cover.
// `git push` exiting 0 is not
// proof the ref moved (a `--dry-run`-shaped invocation, a hook that rewrites,
// or a concurrent writer that lands after us all exit 0 from our side), and
// the caller reports a TERMINAL success to the backend on the strength of this
// call — so a tip that does not equal HeadSHA is an error, not a warning.
func (p *Pusher) PushCommittedBranch(ctx context.Context, args PushCommittedBranchArgs) (*PushCommittedBranchResult, error) {
	switch {
	case args.RepoDir == "":
		return nil, errors.New("gitops: RepoDir required")
	case args.Branch == "":
		return nil, errors.New("gitops: Branch required")
	case args.RemoteURL == "":
		return nil, errors.New("gitops: RemoteURL required")
	case args.HeadSHA == "":
		return nil, errors.New("gitops: HeadSHA required")
	case !fullObjectID(args.HeadSHA):
		return nil, fmt.Errorf(
			"gitops: HeadSHA %q is not a full object id — the push source must name a fixed commit, not a ref git resolves at push time",
			args.HeadSHA)
	}

	// The DESTINATION guard runs before ANY remote is contacted and before a
	// token is minted into an environment, exactly as the pinned-refspec guard
	// above does: a redirect that is only REPORTED after the write has already
	// exfiltrated the branch.
	if err := p.verifyPushDestination(ctx, args.RepoDir, args.RemoteURL); err != nil {
		return nil, err
	}

	authEnv, err := authConfigEnv(args.RemoteURL, args.PushToken)
	if err != nil {
		return nil, err
	}

	// Like the confirmation read, the push can carry a live token. It runs the
	// repository's `pre-push` hook — which the conflict-resolution agent could
	// have written, since `.git/hooks` is outside the working tree its contract
	// confines it to. HardeningArgs neutralizes that hook (and every other
	// key in the fixed prefix) for this invocation.
	pushArgs := append(urlPushNoTrackingArgs(args.RemoteURL), "push", args.RemoteURL, args.HeadSHA+":refs/heads/"+args.Branch)
	if err := p.withPolicy(Strict).runEnv(ctx, args.RepoDir, authEnv, pushArgs...); err != nil {
		return nil, fmt.Errorf("gitops: push committed branch %s: %w", args.Branch, err)
	}

	remoteHead, err := p.observeRemoteHead(ctx, args.RepoDir, args.RemoteURL, args.Branch, authEnv)
	if err != nil {
		return nil, fmt.Errorf("gitops: confirm pushed tip: %w", err)
	}
	if remoteHead != args.HeadSHA {
		return nil, fmt.Errorf(
			"gitops: remote tip of %s is %q after push, want %q — the push did not land the expected commit",
			args.Branch, remoteHead, args.HeadSHA)
	}
	return &PushCommittedBranchResult{RemoteHeadSHA: remoteHead}, nil
}

// InertHooksPath is what HardeningArgs points `core.hooksPath` at. `/dev/null`
// is not a directory and cannot be made one, so git looks for
// `/dev/null/<hook>`, finds nothing, and runs no hook — while an EMPTY value
// resolves hooks relative to the current directory (a path an agent CAN write)
// and a temp directory is one an agent with filesystem access could populate.
// The runner targets darwin/linux only, where `/dev/null` is guaranteed.
const InertHooksPath = "/dev/null"

// HardeningArgs returns the `git -c` options that neutralize the repository
// state which EXECUTES A COMMAND on an ordinary git invocation (#3202).
//
// It exists because of the conflict-resolution pass's threat model: the agent
// is handed a working-tree-edits-only CONTRACT, but a contract is not a
// control. `.git/hooks/*` and `.git/config` live OUTSIDE the working tree, so
// an agent that writes them changes what the runner's OWN post-agent git
// commands do — after the confinement gate has already inspected the tree and
// said yes. Every key here is one that hands git a command line to run:
//
//   - core.hooksPath — a pre-commit hook can `git add` content the gate never
//     saw; a prepare-commit-msg hook can rewrite the merge message after it was
//     compared; a pre-push hook runs with the freshly minted installation token
//     in the process environment.
//   - core.fsmonitor — runs on the very next index refresh and can falsify the
//     `git diff --name-only` / `git status` reads the gate DECIDES on, hiding an
//     out-of-set edit from the observation itself.
//   - core.editor / sequence.editor / core.pager — each spawns a process.
//   - commit.gpgsign — signing spawns `gpg.program`.
//   - log.showSignature — `log` and `show` spawn a signature program to check
//     signed commits. The runner never reads that output.
//   - credential.helper — an empty value RESETS the helper list (git-config(1)),
//     so no agent-configured helper binary runs while a push token is in scope.
//
// One key here covers a SECOND, distinct class, and the widening is deliberate
// rather than accidental: a key that executes nothing but changes how git
// PARSES the artifact the gate compares.
//
//   - core.commentChar — it selects which leading byte git's message cleanup
//     treats as a comment. The conflict-resolution pass compares the COMMITTED
//     message against the merge message the gate approved, and normalizes both
//     by dropping comment lines; without this pin that normalization is a GUESS
//     about the repository's configuration, and an agent that set
//     `core.commentChar=;` would move the boundary under the comparison. Pinning
//     it makes the runner-side normalization an exact match for git's own rule
//     instead.
//
// `-c` beats every config file, so this holds against `.git/config`,
// `$HOME/.gitconfig` and the system file alike.
//
// Read the residual honestly: this is a DENY-LIST of the keys that execute a
// command, not a proof that repository-local git state is inert. Content
// filters (`filter.<driver>.clean`) are keyed by a driver name that cannot be
// wildcarded away, which is why the conflict-resolution pass ALSO verifies the
// artifact it publishes — the staged bytes against what the gate observed, and
// the committed tree, parents and message against what it authorized — rather
// than relying on neutralization alone.
func HardeningArgs() []string {
	return []string{
		"-c", "core.hooksPath=" + InertHooksPath,
		"-c", "core.fsmonitor=false",
		"-c", "core.editor=true",
		"-c", "sequence.editor=true",
		"-c", "core.pager=cat",
		"-c", "commit.gpgsign=false",
		"-c", "credential.helper=",
		"-c", "core.commentChar=#",
		"-c", "log.showSignature=false",
	}
}

// pushDestinationRedaction is the fixed stand-in an unrecognisable URL is
// reported AS. It is a constant, so nothing an agent shapes can reach the
// operator-visible refusal through it.
const pushDestinationRedaction = "<redacted>"

// redactURLUserinfo strips credentials out of a URL before it reaches an
// operator-visible error.
//
// The URL this is applied to is one an ATTACKER may have shaped: a poisoned
// `url.<base>.insteadOf` rewrites the runner's remote into whatever the key
// says, including a `user:token@host` form, and the rewritten value flows
// straight into the refusal the runner reports to the backend. The same
// redaction posture the conflict-resolution config detail carries applies here.
//
// Three shapes, in order: a `scheme://` URL has its Userinfo cleared; an
// scp-like `user@host:path` has the userinfo replaced; anything matching
// NEITHER shape is emitted wholesale as the placeholder rather than guessed at.
//
// The scheme branch requires a literal `://`, not merely a non-empty
// url.URL.Scheme. `user:token@host:org/repo.git` PARSES with Scheme="user" —
// the colon before the `@` reads as a scheme separator — and clearing Userinfo
// on that parse is a no-op, so a scheme-only test returns the credential
// verbatim. Requiring `://` routes that shape to the scp branch instead.
//
// A password may itself hold '@' or '/', which moves where the host seems to
// begin: `user:p@ss@host:org/repo` and `https://user:12/ss@host/org/repo` (the
// latter parses, with NO Userinfo). So userinfo ends at the LAST '@'; a URL with
// an '@', plain or escaped, anywhere after its userinfo is not shown at all; and
// a query and a fragment are dropped.
func redactURLUserinfo(raw string) string {
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
			tail := strings.ToLower(u.Host + u.Path + u.RawQuery + u.Fragment)
			if !strings.Contains(tail, "@") && !strings.Contains(tail, "%40") && u.Opaque == "" {
				u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
				return u.String()
			}
		}
		return pushDestinationRedaction
	}
	if at := strings.LastIndexByte(raw, '@'); at > 0 {
		rest := raw[at+1:]
		// An scp-like remote is `[user@]host:path` — the colon must follow the
		// host, and the host itself carries no slash.
		if colon := strings.IndexByte(rest, ':'); colon > 0 && !strings.Contains(rest[:colon], "/") {
			return pushDestinationRedaction + "@" + rest
		}
	}
	return pushDestinationRedaction
}

// verifyPushDestination refuses to publish when the repository's configuration
// would send the push somewhere other than the URL the caller supplied (#3338).
//
// gitops.HardeningArgs is a DENY-LIST of keys that EXECUTE a command, and
// `url.<base>.insteadOf` / `url.<base>.pushInsteadOf` execute nothing — they
// silently REWRITE the destination. Enumerating them is not available either:
// the subsection is an arbitrary URL, so `url.<base>.*` is an unbounded
// namespace. The conflict-resolution pass's config-change gate closes a config
// the agent WRITES during the pass; this guard closes one that was ALREADY
// poisoned when the pass began, which capture-and-compare structurally cannot
// see. Both checks refuse BEFORE any remote is contacted.
//
// (a) DESTINATION IDENTITY. `git ls-remote --get-url <url>` is git's OWN URL
// resolution applied to a command-line URL, so it matches the MECHANISM rather
// than enumerating keys, and it covers any future rewriting git folds into that
// resolution. The resolved URL must equal the one supplied. A failure of the
// probe is itself a refusal: an unverifiable destination is not an approved one.
//
// (b) PUSH-REWRITE KEY. `--get-url` applies FETCH rewriting only — verified
// empirically: with `url.X.pushInsteadOf=Y` set, `ls-remote --get-url Y` prints
// Y unchanged and only `git remote get-url --push` shows the rewrite. So (a)
// structurally cannot see a pushInsteadOf redirect, and check (b) covers
// EXACTLY that gap by refusing when any `url.*.pushInsteadOf` key is configured.
//
// (b) is scoped to `pushinsteadof` and NOT to the whole `url.` namespace on
// purpose: this repository carries a benign `url.https://github.com/.insteadof
// = git@github.com:` in LOCAL scope, so a whole-namespace refusal would make
// the conflict-resolution pass permanently unusable in its own development
// environment. Coverage is unchanged — (a) covers insteadOf, because a hostile
// insteadOf that rewrote the supplied URL changes the resolved destination and
// (a) refuses it, while the benign key above rewrites in the OTHER direction and
// leaves the probe's answer identical.
//
// It cannot be an exact push-destination probe. `git remote get-url --push
// <name>` does not see a remote supplied only via `-c remote.<name>.url=<url>`
// (verified: `error: No such remote`), and registering a real remote would WRITE
// config, which the pass's own config-change gate would then refuse. So (b) is a
// key-PRESENCE refusal, and the residual — a benign global pushInsteadOf trips
// it — is stated in runner/README.md rather than implied away.
//
// (b)'s probe runs `--get-regexp -z` and parses git's OWN `key\nvalue\0`
// framing, the same posture the conflict-resolution config capture uses. Without
// `-z` git prints `key value\n`, and BOTH halves of that line-oriented shape
// disclose text the refusal is supposed to redact: a git config SUBSECTION may
// contain whitespace, so taking the first whitespace-separated field TRUNCATES
// `url.https://user:token@host path/.pushinsteadof` to a two-component key whose
// credential-bearing half redactConfigKeyName would then emit VERBATIM; and a
// config VALUE may contain a newline, so a line-split reads the value's
// continuation lines as key names. Under `-z` the record is NUL-terminated and
// the key ends at the FIRST newline, so neither shape is reachable.
func (p *Pusher) verifyPushDestination(ctx context.Context, repoDir, remoteURL string) error {
	resolved, code, err := p.withPolicy(Strict).probeOut(ctx, repoDir, "ls-remote", "--get-url", remoteURL)
	if err != nil {
		return fmt.Errorf(
			"gitops: refusing to push — the push destination could not be verified (git ls-remote --get-url exited %d): %w",
			code, err)
	}
	if got := strings.TrimSpace(resolved); got != remoteURL {
		return fmt.Errorf(
			"gitops: refusing to push — repository configuration rewrites the push destination to %q, not the authorized remote %q (a url.<base>.insteadOf key)",
			redactURLUserinfo(got), remoteURL)
	}

	out, code, err := p.withPolicy(Strict).probeOut(ctx, repoDir, "config", "--get-regexp", "-z", `^url\..*\.pushinsteadof$`)
	switch {
	case err == nil:
		keys := make([]string, 0, 2)
		for _, rec := range strings.Split(out, "\x00") {
			if rec == "" {
				continue
			}
			keys = append(keys, redactConfigKeyName(configRecordKey(rec)))
		}
		if len(keys) == 0 {
			// Exit 0 with no output is not a shape git produces for
			// --get-regexp; treat it as unverifiable rather than as a pass.
			return errors.New("gitops: refusing to push — the push-rewrite config probe returned no key on a successful exit")
		}
		return fmt.Errorf(
			"gitops: refusing to push — repository configuration carries a push-rewrite key (%s), which redirects `git push` without changing the URL git reports; the destination cannot be verified",
			strings.Join(keys, ", "))
	case code == 1 && strings.TrimSpace(out) == "":
		// git-config(1): --get-regexp exits 1 with no output when the pattern
		// matches nothing. That is the ONLY pass case.
		return nil
	default:
		return fmt.Errorf(
			"gitops: refusing to push — the push-rewrite config probe failed (git config --get-regexp exited %d): %w",
			code, err)
	}
}

// configRecordKey returns the KEY of one `git config --get-regexp -z` record.
//
// The framing is git's, not a guess: `-z` emits `key\nvalue\0`, so the record is
// NUL-terminated and the key/value separator INSIDE it is a NEWLINE (verified
// with od(1); git-config(1) --null). The key therefore ends at the FIRST
// newline, and everything after it is value bytes that must never reach the
// operator-visible refusal. A record with no newline is a valueless key, whose
// whole text is the key.
func configRecordKey(rec string) string {
	if nl := strings.IndexByte(rec, '\n'); nl >= 0 {
		return rec[:nl]
	}
	return rec
}

// redactConfigKeyName renders a git config key as `<section>.<redacted>.<final>`.
// The subsection of a `url.<base>.pushInsteadOf` key is an arbitrary URL and may
// itself carry a credential, so the middle is REPLACED by a constant rather than
// filtered — the same positive redaction the conflict-resolution config detail
// uses.
//
// git restricts a section and a final component to alphanumerics and `-`, and
// that restriction is ENFORCED here rather than assumed: it is the property that
// makes emitting those two verbatim safe, and the only reason a credential could
// ever occupy one of them is a caller that mis-framed the key (splitting a
// whitespace-bearing subsection, say). A part that is not git-shaped is replaced
// by the placeholder too, so a framing mistake degrades to an unhelpful refusal
// rather than to a disclosure.
func redactConfigKeyName(key string) string {
	first := strings.IndexByte(key, '.')
	last := strings.LastIndexByte(key, '.')
	if first < 0 {
		return pushDestinationRedaction
	}
	section, final := safeConfigPart(key[:first]), safeConfigPart(key[last+1:])
	if first == last {
		return section + "." + final
	}
	return section + "." + pushDestinationRedaction + "." + final
}

// safeConfigPart returns part when it has git's section/final-component shape —
// non-empty, alphanumerics and `-` only — and the placeholder otherwise.
func safeConfigPart(part string) string {
	if part == "" {
		return pushDestinationRedaction
	}
	for _, r := range part {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
		default:
			return pushDestinationRedaction
		}
	}
	return part
}

// probeOut runs git and returns (stdout, exit code, error). It exists because
// the destination guard must DISTINGUISH git's exit codes — `config
// --get-regexp` exits 1 with no output when nothing matches, which is the pass
// case, while any other non-zero exit is unverifiable and must fail closed —
// and runOutEnv discards stdout and the code on error. It goes through the same
// p.Cmd seam, so a test can fail exactly one probe invocation.
//
// The code is -1 when the failure was not a non-zero exit (git absent, context
// cancelled), which is never the pass case.
//
// It carries NonInteractiveEnv() for the same reason runOutEnv does: the pin
// must have no holes, and a probe that blocked on a credential prompt would
// wedge the runner exactly as run f199dcf1 did. It carries the maintenance
// pins (AppendConfigEnv) for the same reason too; a malformed inherited
// GIT_CONFIG_COUNT returns code -1 without spawning.
func (p *Pusher) probeOut(ctx context.Context, dir string, gitArgs ...string) (string, int, error) {
	cmd := p.command(ctx, dir, nil, gitArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return stdout.String(), code, fmt.Errorf("git %s: %w (stderr: %s)",
			strings.Join(gitArgs, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), 0, nil
}
