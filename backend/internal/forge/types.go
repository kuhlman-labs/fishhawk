package forge

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file holds the forge-neutral vocabulary the Forge interface
// speaks (ADR-058 / E45.4). Every declaration here moved verbatim off
// the concrete githubclient package, which now re-declares each name as
// an ALIAS to the canonical here — so the two spellings are the same
// type and the same error value, and the move is behavior-preserving by
// construction. The types are GitHub-shaped today because GitHub is the
// only implementation; the shapes generalize (a GitLab merge request is
// a PullRequest, a pipeline status is a check run) and get their
// forge-neutral refinement when the second implementation lands, not
// from this pass guessing it.
//
// forge imports only stdlib. That is load-bearing: githubclient already
// imports forge (scoped.go, #2009), so a stdlib-only forge is what keeps
// the alias direction cycle-free.

// Errors callers may want to switch on.
//
// The message prefixes stay "githubclient:" deliberately. These are the
// SAME error values the concrete client has always returned — they reach
// operators through logs and audit entries, and this refactor is a
// zero-behavior-change move. Re-prefixing them would be a user-visible
// change smuggled into a mechanical extraction. A forge-neutral
// re-wording is a follow-up, not this pass.
var (
	// ErrNotFound means the resource (repo, file, workflow)
	// doesn't exist OR the App's installation lacks access. GitHub
	// returns 404 for both cases by design — we can't distinguish.
	ErrNotFound = errors.New("githubclient: not found")
	// ErrForbidden means the installation token was rejected (401)
	// or the App lacks permission for the request (403).
	ErrForbidden = errors.New("githubclient: forbidden")
	// ErrValidation means the forge rejected the request as malformed
	// (422). Typical: bad ref name, missing required input.
	ErrValidation = errors.New("githubclient: validation failed")
	// ErrNotInstalled means the GitHub App is not installed on the
	// target repo (GET /repos/{owner}/{repo}/installation returned
	// 404). Distinct from ErrNotFound so callers can surface a
	// precise user-facing error instead of a generic "not found".
	ErrNotInstalled = errors.New("githubclient: app not installed on repo")
	// ErrPullRequestExists means CreatePullRequest hit a 422 whose
	// body indicates a PR already exists for the requested head/base
	// pair. The orchestrator's consolidated-PR path treats this as a
	// benign lost race (ADR-032 / #714) and recovers the existing PR
	// URL via ListOpenPullRequestsByHead rather than failing the
	// settle. Distinct from ErrValidation so the caller can switch on
	// it without re-parsing the 422 body.
	ErrPullRequestExists = errors.New("githubclient: pull request already exists for head/base")
	// ErrMergeConflict means MergeBranch hit a 409 — the head branch
	// could not be merged into the base because of a merge conflict.
	// The fan-in integration step (ADR-041 / #1142) switches on this to
	// fail the decomposed parent's implement stage category-B RECOVERABLE
	// (a dedicated slice_integration_conflict audit + next_action) rather
	// than treating it as an opaque error. Distinct from ErrValidation so
	// the caller distinguishes a genuine conflict from a malformed request.
	ErrMergeConflict = errors.New("githubclient: merge conflict")
	// ErrPullRequestCleanStatus means EnableAutoMerge was rejected
	// because the PR is ALREADY in a merge-ready ("clean") status — GitHub
	// refuses to queue auto-merge on a PR that could be merged synchronously
	// right now (E48.7 / #1954). This is the common operator flow: the
	// operator's `gh pr review --approve` plus green required checks settle the
	// PR clean before the merge verb enables auto-merge, so the enable errors.
	// The githubAutoMerger falls back to a synchronous REST merge (with the
	// run's merge method, E93.2 / #4658) on this sentinel (serve.go). Wrapped
	// ALONGSIDE ErrValidation (both are reported via errors.Is) so existing
	// ErrValidation callers are unaffected.
	ErrPullRequestCleanStatus = errors.New("githubclient: pull request already in clean status")
	// ErrPullRequestUnstableStatus means EnableAutoMerge was rejected because
	// the PR is in GitHub's UNSTABLE mergeStateStatus — enablePullRequestAutoMerge
	// refuses a PR whose required checks have not all passed (E67.56 / #2717).
	// GitHub defines UNSTABLE as "mergeable with a non-passing commit status",
	// which covers BOTH a still-pending required context AND one that has already
	// COMPLETED and FAILED — so this sentinel is NOT proof the checks are merely
	// unfinished, and a failed non-required check leaves a PR UNSTABLE forever.
	// This is a NOT-YET (or never, on a failed check) precondition, not a dispatch
	// failure: the operator merge path turns it into a bounded wait rather than an
	// error whose remedy is guaranteed to fail. Deliberately NOT eligible for the
	// ErrPullRequestCleanStatus synchronous-REST fallback: a REST merge on
	// an UNSTABLE PR would SUCCEED and land the change before its pending checks
	// report. Wrapped ALONGSIDE ErrValidation (both via errors.Is) so existing
	// ErrValidation callers are unaffected. Keeps the "githubclient:" prefix to
	// match the sibling sentinels moved into this package.
	ErrPullRequestUnstableStatus = errors.New("githubclient: pull request checks have not settled (unstable status)")
	// ErrPullRequestNotMergeable means the synchronous merge
	// (PUT /repos/{owner}/{repo}/pulls/{number}/merge) returned 405 — the PR
	// is not in a mergeable state (base moved, checks not settled, draft, …).
	// Distinct from ErrValidation so the merge caller can surface an actionable
	// retryable error rather than an opaque 4xx (E48.7 / #1954).
	ErrPullRequestNotMergeable = errors.New("githubclient: pull request not mergeable")
	// ErrUnsupported means a forge's API cannot express a Forge operation,
	// so the implementation fails closed rather than fabricating a result.
	// Its producers today are all in the GitLab adapter (ADR-058 / #1859):
	// the git-data trio — GetCommit (GitLab exposes no tree SHA on a commit),
	// CreateTree, and CreateCommit (GitLab has no git-data REST API; commit
	// authoring is POST .../repository/commits with an actions[] array) — and
	// MergeBranch (GitLab has no server-side branch-merge endpoint outside a
	// merge request). Their only consumers today (the GitHub-App onboarding
	// scaffold and the ADR-041 fan-in) are GitHub-flow-specific, so GitLab
	// fan-in is a documented deferral. Distinct from ErrValidation: the
	// request was well-formed; the forge simply has no surface for it. This
	// sentinel is a NEW forge-neutral value, so its message carries the
	// forge-neutral "forge:" prefix rather than the "githubclient:" prefix
	// the moved sentinels preserve.
	ErrUnsupported = errors.New("forge: operation not supported by this forge")
	// ErrMergeMethodNotAllowed means the forge refused a merge because the
	// repository's merge settings disallow the requested merge method (E93.2 /
	// #4658). It is never decided from forge error wording: the server
	// attributes a typed merge refusal to it only after re-reading the
	// repository's documented settings (GitHub GraphQL mergeCommitAllowed /
	// squashMergeAllowed / rebaseMergeAllowed) and finding the declared method
	// disallowed. Carried ALONGSIDE the original refusal sentinel, so every
	// existing classification of that sentinel still holds.
	ErrMergeMethodNotAllowed = errors.New("forge: merge method not allowed by the repository's merge settings")
	// ErrMergeMethodUnsupported means the forge has no per-request surface for
	// the requested merge method (E93.2 / #4658): GitLab's merge API takes no
	// merge method, so a REBASE request is refused before any HTTP call. Wrapped
	// with ErrUnsupported by its producer.
	ErrMergeMethodUnsupported = errors.New("forge: merge method not supported by this forge")
	// ErrPullRequestNotMergeReady means a head-pinned merge dispatch refused
	// BEFORE sending any merge request, because the forge does not report the
	// pull request merge-ready at the pinned head (#4676): GitHub's
	// mergeable_state is not clean / has_hooks (blocked, behind, draft,
	// unknown, empty, an unrecognised value, or a merge conflict). A pinned
	// dispatch never arms a queued auto-merge, so nothing was merged or armed
	// and the merge-dispatch claim is released. Carried by *NotMergeReadyError.
	// Deliberately NOT wrapped with ErrValidation or ErrPullRequestNotMergeable,
	// so the merge-method attribution never pays a settings read for it.
	ErrPullRequestNotMergeReady = errors.New("forge: pull request not merge-ready at the pinned head")
)

// NotMergeReadyError is the typed refusal a head-pinned merge dispatch
// returns when the forge does not report the pull request merge-ready at
// ExpectedHeadSHA (#4676). No merge request was sent. Unwrap returns
// ErrPullRequestNotMergeReady. Conflicting marks a merge conflict
// (PullRequestConflicting held), which callers answer with the conflict
// wording and remedy rather than as "not merge-ready".
type NotMergeReadyError struct {
	// MergeableState is GitHub's mergeable_state at the read ("" when the
	// forge had not computed it yet).
	MergeableState string
	// ExpectedHeadSHA is the pinned head the dispatch was for.
	ExpectedHeadSHA string
	// Conflicting is true when the pull request has a merge conflict.
	Conflicting bool
}

// Error names the state ("unknown" when empty), the pinned head and, when
// Conflicting, the merge conflict.
func (e *NotMergeReadyError) Error() string {
	state := e.MergeableState
	if state == "" {
		state = "unknown"
	}
	msg := fmt.Sprintf("forge: pull request not merge-ready at pinned head %s (mergeable_state %s)", e.ExpectedHeadSHA, state)
	if e.Conflicting {
		msg += ": merge conflict"
	}
	return msg
}

// Unwrap returns ErrPullRequestNotMergeReady.
func (*NotMergeReadyError) Unwrap() error { return ErrPullRequestNotMergeReady }

// PullRequestConflicting is the ONE merge-conflict predicate (#3109, #4676):
// GitHub's mergeable_state "dirty", or a non-nil Mergeable that is false. A
// nil Mergeable (still computing, or a forge without the field) is never a
// conflict. The server's pre-verdict conflict guard, the pinned readiness
// pre-read and the GitHub leaf all call it, so the three cannot drift.
func PullRequestConflicting(mergeableState string, mergeable *bool) bool {
	return mergeableState == "dirty" || (mergeable != nil && !*mergeable)
}

// RepoRef names a repository. ID (decimal forge id) and Host (authority
// including any port) are optional observations, never routing inputs.
type RepoRef struct {
	Owner string
	Name  string
	ID    string `json:",omitempty"`
	Host  string `json:",omitempty"`
}

// String returns "owner/name" for use in log lines and URLs.
func (r RepoRef) String() string { return r.Owner + "/" + r.Name }

// Repository is the slice of a repository API response Fishhawk needs for
// the App-PR onboarding path (E29.7): the default branch is the base ref
// the scaffold commit and PR target. Other fields land here as callers
// need them.
type Repository struct {
	// DefaultBranch is the repo's default branch name (e.g. "main"),
	// decoded from `default_branch`. The onboarding scaffolder resolves
	// it per repo because the installation webhook payload does not carry
	// it (only repository names).
	DefaultBranch string
}

// FileContent is the decoded result of FileFetcher.FetchFile.
type FileContent struct {
	// Path is the repo-relative path of the fetched file, as the forge
	// reported it back.
	Path string
	// Content is the file's decoded bytes.
	Content []byte
	// SHA is the forge's blob id for the file's content at the ref
	// (GitHub: the blob SHA, GitLab: blob_id). Stable per content, so an
	// unchanged file yields the same SHA across refetches — the key the
	// per-repo conventions loader (#2022) reuses a cached parse on.
	SHA string
}

// GitCommit is the slice of a git-commit object Fishhawk needs to author a
// follow-on commit, or to verify how a merge commit was built: the commit's
// own SHA, the tree it points at, and its parents.
type GitCommit struct {
	// SHA is the commit object's SHA.
	SHA string
	// TreeSHA is the SHA of the tree the commit points at — the base_tree
	// for a create-tree call that adds files on top of this commit.
	TreeSHA string
	// Parents are the commit's parent SHAs in the order the commit object
	// records them (a merge commit's first parent is the branch it was
	// merged into). The ADR-112 R1(a)(ii) clean-advance check compares a
	// queue/rebase merge commit's parents against [prior head, base tip].
	// Empty for a root commit; nil from a provider that does not report
	// parents (GitLab), which a caller must treat as unverifiable.
	Parents []string
}

// TreeEntry is one file placed into a new tree by CreateTree. Content is
// the file's full text — the Git Data API creates the underlying blob
// implicitly from inline content, so no separate CreateBlob call is
// needed. Path is repo-relative (no leading slash).
type TreeEntry struct {
	Path    string
	Content string
}

// PullRequest is a pull request as the forge surface reads it back.
type PullRequest struct {
	NodeID  string
	HeadSHA string
	State   string // "open" | "closed"
	Merged  bool   // true when state=closed and the PR was merged
	// BaseRef is the PR's target branch name (the `base.ref` field).
	// It is the independently-trustworthy compare anchor for the run
	// branch lineage guard (ADR-035, #858): the forge knows what the PR
	// targets, so a contaminated branch commit cannot launder it the
	// way a runner-reported base_sha can.
	BaseRef string
	// HeadRef is the PR's source branch name (the `head.ref` field) —
	// the run branch. The ADR-035 reset remediation (#867) force-updates
	// THIS ref to rewind a foreign on-top commit off the run branch.
	HeadRef string
	// HeadRepoFullName is the "owner/name" of the repository the PR's head
	// branch lives in (GitHub's `head.repo.full_name`, #5648). It differs
	// from the base repository on a fork PR, and is EMPTY when GitHub returns
	// `head.repo: null` (the head fork was deleted) or the adapter does not
	// populate it (CreatePullRequest / ListOpenPullRequestsByHead, GitLab).
	// Empty means UNKNOWN: the merge-train membership check (ADR-150 D2)
	// excludes an entry whose head repository is empty or differs from the
	// base repository. Populated by GetPullRequest on the GitHub adapter.
	HeadRepoFullName string
	// AutoMergeSet reports that the forge merges the pull request by itself once
	// its requirements pass. Populated only by GetPullRequest on the GitHub
	// adapter, so false elsewhere means unknown (#5444).
	AutoMergeSet bool
	// Number and HTMLURL are populated by CreatePullRequest and
	// ListOpenPullRequestsByHead (the consolidated-PR path, #714).
	// GetPullRequest leaves HTMLURL empty — its callers only need
	// NodeID/HeadSHA/State/Merged/Body.
	Number  int
	HTMLURL string
	// Body is the PR description. Populated by GetPullRequest so the
	// merge-time economics stamp (#1702) can splice its delimited section
	// into the existing body idempotently. Empty on CreatePullRequest /
	// ListOpenPullRequestsByHead results (they don't read it back).
	Body string
	// Mergeable is GitHub's `mergeable` boolean — true when the PR can be
	// merged, false on a merge conflict (E64.14 / #3109). It is a POINTER
	// because GitHub computes mergeability in a BACKGROUND job and returns
	// JSON `null` while that job is still running, so absent (nil) must stay
	// distinguishable from false: a nil Mergeable means UNKNOWN, never clean.
	// Populated by GetPullRequest; nil on CreatePullRequest /
	// ListOpenPullRequestsByHead results (they don't read it back). The GitLab
	// adapter (gitlab.go) leaves it nil, so every consumer MUST fail open on
	// the zero value — a nil Mergeable is never treated as a conflict.
	Mergeable *bool
	// MergeableState is GitHub's `mergeable_state` string (E64.14 / #3109):
	// "dirty" is the merge-conflict value; "clean", "blocked", "behind",
	// "unstable", "draft", "unknown" and "" are the other documented/observed
	// states. It is an undocumented-but-stable REST field, treated as ADVISORY
	// and paired with the documented Mergeable boolean rather than trusted
	// alone. Populated by GetPullRequest; "" on the other constructors and on
	// the GitLab adapter (which has no equivalent field), so a zero value means
	// UNKNOWN, never CLEAN — every consumer must fail open on it.
	MergeableState string
	// MergedAt is the forge's own merge timestamp — WHEN the merge happened,
	// as distinct from when Fishhawk learned of it (E64.32 / #3136). It is a
	// POINTER for the same three-state reason Mergeable is: GitHub returns
	// `merged_at` as JSON `null` on an unmerged pull request, so absent must
	// stay distinguishable from the zero time. A nil MergedAt means UNKNOWN
	// and NEVER a merge at the Unix epoch.
	//
	// Populated by GetPullRequest on BOTH the GitHub and GitLab adapters
	// (gitlab.go's mergeRequestToPR passes the MR's merged_at through as of
	// E64.40 / #3151); nil on CreatePullRequest / ListOpenPullRequestsByHead
	// results (they don't read it back). Every consumer MUST treat nil as
	// unknown — the record-merge-observation endpoint refuses rather than
	// recording a fact it cannot carry.
	MergedAt *time.Time
	// MergeCommitSHA is the commit the merge produced (`merge_commit_sha`) —
	// the durable forge-side artifact a merge observation points at
	// (E64.32 / #3136). Empty means UNKNOWN, never "merged with no commit":
	// populated by GetPullRequest on BOTH the GitHub and GitLab adapters
	// (E64.40 / #3151) and "" on CreatePullRequest / ListOpenPullRequestsByHead
	// results, so a consumer that needs it must refuse on the zero value rather
	// than record an empty SHA.
	MergeCommitSHA string
	// MergedBy is the merging account's forge login (#4132): GitHub's
	// `merged_by.login`; GitLab's `merge_user.username`, else the deprecated
	// `merged_by.username`. Empty when the pull request is unmerged or the
	// adapter does not populate it (CreatePullRequest /
	// ListOpenPullRequestsByHead on GitHub), so empty means UNKNOWN. The
	// merge-settled review gate's members check (server/merge_members.go)
	// reads it as the merger identity.
	MergedBy string
}

// PullRequestRef is the thin PR identity ListPullRequestsForCommit
// returns — enough for the release-evidence walk to name the PR that
// landed a commit without reading the whole PR back.
type PullRequestRef struct {
	Number int
	URL    string
	Title  string
}

// MergeMethod names how a PR is merged.
type MergeMethod string

// Merge methods accepted by EnableAutoMerge and MergePullRequest.
const (
	MergeMethodSquash MergeMethod = "SQUASH"
	MergeMethodMerge  MergeMethod = "MERGE"
	MergeMethodRebase MergeMethod = "REBASE"
)

// MergeMethodFromDeclaration maps a workflow-v2 `merge_method` declaration (the
// spec package's closed lowercase set squash | merge | rebase, E93.2 / #4658)
// onto the forge MergeMethod. Any other value is an error, never a guessed
// method: the caller fails closed.
func MergeMethodFromDeclaration(declared string) (MergeMethod, error) {
	switch declared {
	case "squash":
		return MergeMethodSquash, nil
	case "merge":
		return MergeMethodMerge, nil
	case "rebase":
		return MergeMethodRebase, nil
	}
	return "", fmt.Errorf("forge: unknown merge method declaration %q (want squash, merge or rebase)", declared)
}

// MergeMethodName is the lowercase closed-set name of a MergeMethod (squash,
// merge, rebase) — the declaration vocabulary every operator-facing refusal
// renders. An unknown method renders "" so a caller can never echo an
// unvalidated value.
func MergeMethodName(m MergeMethod) string {
	switch m {
	case MergeMethodSquash:
		return "squash"
	case MergeMethodMerge:
		return "merge"
	case MergeMethodRebase:
		return "rebase"
	}
	return ""
}

// AllowedMergeMethods is which merge methods a repository (or a forge family)
// can apply (E93.2 / #4658): the GitHub repository settings read, or the
// static per-family table MergeMethodsForFamily.
type AllowedMergeMethods struct {
	Squash bool
	Merge  bool
	Rebase bool
}

// Allows reports whether m is allowed. An unknown method is NOT allowed.
func (a AllowedMergeMethods) Allows(m MergeMethod) bool {
	switch m {
	case MergeMethodSquash:
		return a.Squash
	case MergeMethodMerge:
		return a.Merge
	case MergeMethodRebase:
		return a.Rebase
	}
	return false
}

// Names lists the allowed members of the closed set {squash, merge, rebase} in
// that fixed order — the only allowed-method rendering a refusal surface may
// carry (never forge text). Never nil, so a refusal renders [] rather than
// null when nothing is allowed.
func (a AllowedMergeMethods) Names() []string {
	out := []string{}
	if a.Squash {
		out = append(out, "squash")
	}
	if a.Merge {
		out = append(out, "merge")
	}
	if a.Rebase {
		out = append(out, "rebase")
	}
	return out
}

// MergeMethodsForFamily is the STATIC per-forge-family merge-method table
// (E93.2 / #4658): which methods a family can apply per merge request,
// independent of any repository setting. github: all three (each a
// per-request GraphQL/REST merge method). gitlab: squash and merge only — the
// merge API carries no merge method, so a per-request rebase is impossible
// (the project's merge-method setting governs). Any other family has no static
// knowledge and allows all three; such a run is refused by the server's forge
// resolver before any forge call anyway. Every merge path consults this table
// BEFORE its merge-dispatch claim (or merge call), so a statically impossible
// declaration is refused with nothing claimed.
func MergeMethodsForFamily(family string) AllowedMergeMethods {
	if family == "gitlab" {
		return AllowedMergeMethods{Squash: true, Merge: true}
	}
	return AllowedMergeMethods{Squash: true, Merge: true, Rebase: true}
}

// FamilyOfInstallationRef derives a run's forge family from its persisted
// credential ref (run.InstallationRef) with the same ladder the server's
// observationForgeID uses (pinned by a parity test there): nil, empty, or a
// value with no ':' (the pre-0076 bare-decimal GitHub shape) is "github";
// "<forge>:<id>" names that forge. Here so a package that cannot import the
// server (the orchestrator) applies MergeMethodsForFamily to the same family
// ForgeMerger routes on.
func FamilyOfInstallationRef(ref *string) string {
	if ref == nil || *ref == "" {
		return "github"
	}
	if i := strings.Index(*ref, ":"); i >= 0 {
		return (*ref)[:i]
	}
	return "github"
}

// BranchProtection is the classic branch-protection slice the dispatcher
// needs.
type BranchProtection struct {
	// RequiredStatusCheckContexts is the closed list of context
	// names a PR must report green before the forge allows merge.
	// Empty (nil or zero-length) means classic protection has no
	// required-status-checks rule for the branch — rulesets may
	// still contribute. The dispatcher derives the union per
	// ADR-017.
	RequiredStatusCheckContexts []string
	// EnforceAdmins mirrors classic protection's
	// `enforce_admins.enabled`. TRUE means the branch's rules apply
	// to repository admins too; FALSE means admins are EXEMPT and can
	// merge past every required status check this row contributes.
	//
	// It is NOT a count and must never be coerced into one — the
	// number of people it exempts is unknown to Fishhawk (#3161).
	// Additive: zero-valued (false) for producers that do not populate
	// it, so a consumer must not read `false` as a positive
	// "admins are exempt" unless the producer is known to decode it.
	// Only the GitHub client does; the GitLab adapter leaves it zero
	// and its results are classified `unknown` by mergegate rather
	// than read as a bypass finding.
	EnforceAdmins bool
	// RequiredStatusChecksStrict mirrors classic protection's
	// `required_status_checks.strict`: branches must be up to date
	// with the base before merging. FALSE when the branch has no
	// required-status-checks rule. Only the GitHub client populates
	// it; the GitLab adapter leaves it false, and the ADR-150 D1
	// depth clamp never reads it for a non-GitHub forge (that forge
	// clamps as forge_unsupported first).
	RequiredStatusChecksStrict bool
}

// RulesetRequiredCheck is one ruleset's contribution to a branch's
// required-status-check set.
type RulesetRequiredCheck struct {
	// RulesetID is the forge-side ruleset identifier — surfaced so
	// the snapshot's `sources` field can record exactly which
	// ruleset contributed.
	RulesetID int64
	// Contexts is the deduped list of context names the ruleset
	// requires. May be empty when the ruleset doesn't include a
	// `required_status_checks` rule.
	Contexts []string
	// BypassEntries is the number of entries in THIS ruleset's
	// top-level `bypass_actors` array. Zero means nothing bypasses
	// this ruleset.
	//
	// An entry is a role, team, app or integration — NOT a person
	// (#3161). One entry may cover many people or none, so this
	// count must never be rendered as a number of humans, and counts
	// from different rulesets must never be summed: each ruleset
	// enforces independently, so a merger has to bypass EVERY
	// requiring source, not any one of them. mergegate models that
	// conjunction; this field is only the per-ruleset decode.
	BypassEntries int
}

// ComparePatchFile is one changed file in a ComparePatchResult.
type ComparePatchFile struct {
	Path   string
	Status string
	// PreviousPath is the rename SOURCE when Status is "renamed" (GitHub's
	// `previous_filename`, GitLab's `old_path` on a `renamed_file` entry).
	// Empty when the forge reports none — a non-rename, or a rename whose
	// source the forge omitted; a consumer that must evaluate the source
	// treats an empty PreviousPath on a rename as unknown, never as absent.
	PreviousPath string
}

// ComparePatchResult carries the unified-diff text + changed-file list for
// base...head, plus a truncation signal (#1060). It is the input the
// consolidated decomposition review builds its policy.Diff from, since the
// decomposed parent has no runner trace bundle of its own.
type ComparePatchResult struct {
	// HeadSHA is the tip commit of head (the last commit the comparison
	// reports), reused as the implement-review dedup key. Empty when the
	// comparison reports no commits ahead of base.
	HeadSHA string
	// CommitsTruncated is set when the forge capped the comparison's commit
	// listing (GitHub lists at most 250 commits while total_commits counts
	// them all). HeadSHA is then the last LISTED commit, NOT head's tip, so
	// a consumer that needs the tip commit must treat HeadSHA as unresolved.
	CommitsTruncated bool
	// Patch is the reconstructed unified diff: each changed file's hunks
	// prefixed with a synthetic `diff --git` header so a downstream
	// content reviewer reads it as an ordinary git diff. Empty when no
	// file carried a patch body.
	Patch string
	// Files is every changed file the comparison reported, with its
	// forge word-form status.
	Files []ComparePatchFile
	// FilesComplete is positive evidence that Files enumerates the whole
	// change. False covers both unknown and incomplete lists. This says
	// nothing about rename sources, commit coverage or visible patch text.
	FilesComplete bool `json:"-"`
	// Truncated warns of a GitHub file cap or oversized patch omission,
	// or a GitLab compare timeout. It is independent of FilesComplete.
	Truncated bool
	// TruncationReason names which cap tripped, for the degradation
	// log/audit. Empty when Truncated is false.
	TruncationReason string
}

// CheckRunStatus is the commit-status `status` enum.
//
// Check-run status values. Documented at
// https://docs.github.com/en/rest/checks/runs.
type CheckRunStatus string

// Check-run status values.
const (
	CheckRunStatusQueued     CheckRunStatus = "queued"
	CheckRunStatusInProgress CheckRunStatus = "in_progress"
	CheckRunStatusCompleted  CheckRunStatus = "completed"
)

// CheckRunConclusion is the Checks API `conclusion` enum.
// Required when status=completed; must be empty otherwise.
type CheckRunConclusion string

// Check-run conclusion values.
const (
	CheckRunConclusionSuccess        CheckRunConclusion = "success"
	CheckRunConclusionFailure        CheckRunConclusion = "failure"
	CheckRunConclusionNeutral        CheckRunConclusion = "neutral"
	CheckRunConclusionCancelled      CheckRunConclusion = "cancelled"
	CheckRunConclusionTimedOut       CheckRunConclusion = "timed_out"
	CheckRunConclusionActionRequired CheckRunConclusion = "action_required"
	CheckRunConclusionSkipped        CheckRunConclusion = "skipped"
)

// CreateCheckRunParams is the typed body for publishing a commit status.
// Only the fields Fishhawk uses today are surfaced; the GitHub schema is
// wider.
type CreateCheckRunParams struct {
	Name          string
	HeadSHA       string
	Status        CheckRunStatus
	Conclusion    CheckRunConclusion // required when Status==completed
	DetailsURL    string             // where the "Details" link on the forge points (typically a Fishhawk run URL)
	OutputTitle   string
	OutputSummary string
	// OutputText is the check run's LONG-FORM output body (GitHub's
	// `output.text`, rendered under the summary in the checks panel). Empty
	// omits it, so every pre-#3190 caller's request body is byte-identical.
	// Fishhawk uses it to carry the audit-complete MISSING list, which the
	// one-line summary has no room for — the field #3190 observed as null on a
	// stranded fishhawk_audit_complete check.
	OutputText string
}

// CreateCheckRunResult carries the bits of the forge's response we
// care about. ID lets a caller PATCH the same row later if a
// follow-up surface ever needs progressive updates; v0 callers
// typically POST a fresh row per state change and ignore it.
type CreateCheckRunResult struct {
	ID      int64
	HTMLURL string
}

// SnapshotRegistry returns a shallow copy of the process-global forge
// registry (registry.go). Paired with RestoreRegistry in a t.Cleanup, it
// lets a test register a fake forge and restore the registry afterwards, so
// a fake never leaks into a later test in the same package process — the
// registry is a single global map shared across every test in a run, and
// Register offers no removal.
func SnapshotRegistry() map[string]Forge {
	registryMu.RLock()
	defer registryMu.RUnlock()
	snap := make(map[string]Forge, len(registry))
	for id, f := range registry {
		snap[id] = f
	}
	return snap
}

// RestoreRegistry replaces the registry contents with snap (a prior
// SnapshotRegistry result), INCLUDING removing any ids registered since the
// snapshot was taken. See SnapshotRegistry.
func RestoreRegistry(snap map[string]Forge) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry = make(map[string]Forge, len(snap))
	for id, f := range snap {
		registry[id] = f
	}
}
