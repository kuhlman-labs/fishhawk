# backend/internal/githubclient

GitHub REST operations (read workflow spec, fire workflow_dispatch, PR surfaces); consumes `githubapp.TokenProvider`.

## Consolidated-PR surface (#714 / ADR-032)

`CreatePullRequest(scope, repo, head, base, title, body)` POSTs `/repos/{o}/{r}/pulls` — the one GitHub write surface for the decomposition's single PR.

- It body-sniffs its own 422 for the duplicate marker and returns the typed `ErrPullRequestExists` BEFORE `classifyStatus` consumes the body (which maps all 422 → `ErrValidation`).
- `ListOpenPullRequestsByHead(scope, repo, headBranch, base)` GETs `/pulls?head={owner}:{branch}&base&state=open` to recover the existing PR's `html_url` on that lost-race path (the 422 body carries no guaranteed PR number).

## Branch delete — `DeleteRef` (E68.67 / #3562)

`DeleteRef(scope, repo, branch)` sends `DELETE /repos/{o}/{r}/git/refs/heads/{branch}` and is the github half of `forge.RefDeleter` (promoted onto `forge/github.Forge`, compile-asserted there). Its consumer is the server's run-branch sweep.

- **The branch is escaped with `escapePath`, NOT `url.PathEscape`.** A slice branch is `fishhawk/run-<short>/slice-<n>`; its slashes are ref-hierarchy separators GitHub must see, and `url.PathEscape` would send `fishhawk%2Frun-…` — a single literal segment that does not exist. Pinned by `TestDeleteRef_SlashedBranchPathPreserved`, which asserts the ESCAPED request path.
- **Absent is nil.** GitHub answers a delete of a nonexistent reference with 422 `Reference does not exist` (not 404); both that 422 and a 404 return nil, so a re-sweep is an idempotent no-op (`TestDeleteRef_MissingReferenceIsBenign`). The 422 is body-sniffed BEFORE `classifyStatus` consumes the body (the `CreateRef` shape), so a 422 carrying any OTHER message stays `ErrValidation` and never masquerades as a deletion (`TestDeleteRef_OtherValidationErrorSurfaces`).
- 401/403 → `ErrForbidden` (a protected ref or ruleset), other non-2xx → a status-bearing error. Argument guards (zero scope, missing `TokenProvider`, empty owner/name, empty branch) fire before any HTTP call (`TestDeleteRef_ArgumentGuards`). It does NOT opt into the transient-retry transport below, so a transient 5xx surfaces to the caller rather than being retried (the sweep records it on its audit row).

## Transient-retry transport (#2167 / E48.45)

`New()` installs a bounded-retry `http.RoundTripper` (`retryTransport`) on the default `Client.HTTP` (30s Timeout unchanged), so an isolated GitHub 5xx / secondary-rate-limit / primary-rate-limit blip is absorbed in-process instead of failing the caller (the observed `gitops: open PR: 500` outage that re-ran the whole implement stage). The runner's `gitops.OpenPRClient` carries the same contract in its own explicit loop.

- **Retry-safety is method-gated, not body-presence-gated.** A `req.GetBody`-present POST is NOT automatically retry-safe: a 5xx that arrives AFTER the server applied the mutation would duplicate it. The transport retries only (a) idempotent reads (GET/HEAD) and (b) mutations whose call site EXPLICITLY opts in via `withRetryableMutation(ctx)` AND that carry a replayable body. The ONLY opt-in call sites are `CreatePullRequest` and `CreateRef`, each guarded server-side by an already-exists 422 sniff, so a re-applied create collapses to a benign no-op. Issue-comment / GraphQL-mutation / create-issue / label / release-asset-upload POSTs never opt in and are never retried.
- **Retryable status set (`retryableStatus`).** ALL 5xx (`>= 500`), 429, and a 403 carrying a rate-limit signal (`Retry-After` header, or `x-ratelimit-remaining:0`). A plain permission 403 (no rate-limit headers) is NOT retried — it returns promptly. Retrying a rare permanent 5xx is fail-safe: bounded attempts then a return.
- **Backoff (`retryDelay`).** Honors `Retry-After` (integer seconds OR HTTP-date per RFC 7231 §7.1.3), else `X-RateLimit-Reset` (unix epoch seconds) when `x-ratelimit-remaining:0`, else exponential `base * 2^attempt` with full jitter. Every wait is capped to `maxDelay` AND to the REMAINING request-context budget: a server-provided delay that meets OR exceeds the remaining budget (`delay >= remaining`, the boundary) gives up PROMPTLY (returns the classified response) rather than sleeping the whole deadline only to issue a doomed retry. Every sleep is context-aware, so a caller cancellation / client Timeout stops retries cleanly mid-sleep. A malformed header falls through to backoff (fail-safe, never a hang).
- **Bounds.** Up to `maxRetries` additional attempts (defaults resolved in `newRetryTransport`); an exhausted-retries request returns the classified error.
- **Idempotent PR-open is already satisfied** (no `CreatePullRequest` semantic change): the duplicate 422 → `ErrPullRequestExists` → `ListOpenPullRequestsByHead` adopt-by-head path recovers a lost create race. The 422 sniff is a 4xx, so the transport never retries it. This closes issue criterion 3 for retry-ABSORBED PR-open failures (the common transient / rate-limit case); the sustained-outage checkpoint-resume (retry_stage skipping the agent re-run on an already-pushed branch) is a separate follow-up.

## Consolidated-diff surface (#1060)

`ComparePatch(scope, repo, base, head)` GETs `/repos/{o}/{r}/compare/{base}...{head}` and returns a `ComparePatchResult{HeadSHA, CommitsTruncated, Patch, Files[], FilesComplete, Truncated, TruncationReason}` — the diff source for a decomposed parent's consolidated implement review (the parent has no runner trace bundle).

- `FilesComplete` requires a present, non-null JSON `files` array below the [300-file compare cap](https://docs.github.com/en/rest/commits/commits#compare-two-commits) with a nonblank `filename` on every row. An explicit empty array qualifies. At 300 or more, even with all hunks present, the list is unproven and `Truncated` is true.
- GitHub can omit a patch while reporting every name. An absent or empty body with `changes > 0` still sets `Truncated` and the oversized-diff notice without clearing `FilesComplete`. A binary file or pure rename with zero changes needs no body. See [forge comparison file coverage](../forge/README.md#comparison-file-coverage-6044).
- `Patch` reconstructs a unified diff by prefixing each file's hunks with a synthetic `diff --git` header.
- `HeadSHA` is the LAST listed commit. GitHub lists at most 250 commits, so `CommitsTruncated` is set when `total_commits` exceeds the listed count: `HeadSHA` is then not the head tip, and a consumer keying on the tip (the permission-drift check, #3935) treats it as unresolved. It does not set `Truncated` (the file list is unaffected).
- Each `Files[]` entry carries `Path`, the forge `Status` word, and `PreviousPath` — a `"renamed"` entry's `previous_filename` (the rename SOURCE), empty otherwise or when GitHub omits it. It exists so the permission-drift check can evaluate a rename's SOURCE against the declared surfaces, not only its destination (#3935); an empty `PreviousPath` on a rename is "source unknown", not "no source". GitLab's forge fills the same field from `old_path` on a `renamed_file` entry.

## Forge credential-scope surface (#2009 / ADR-058)

Every exported installation-scoped `*Client` method takes a `forge.CredentialScope` as its first post-`ctx` argument. There is ONE surface: the `Scoped`-suffixed variants that phase 1 (EXPAND, #2009) added alongside the `int64` originals are gone, and the original names now carry the scope. This is the contract state — phase 5/5 of the #1855 forge-credential split (#2013).

- **One surface, resolved once at the boundary.** Each installation-scoped method resolves its scope to a GitHub installation id exactly once on entry via `installationIDForScope`, then hands the `int64` to the unexported plumbing (`buildRequest`, `doGraphQL`, `fetchRulesetContexts`). That plumbing stays `int64` by design: it is below the forge boundary and speaks GitHub's REST/GraphQL wire format.
- **Zero-scope fail-closed rule.** Every installation-scoped method rejects a zero (`IsZero() == true`) or unparseable scope before issuing any request. Serving reads identify nonnumeric refs in the error. Offline identity reads report an invalid credential scope without echoing input. See `backend/internal/forge/README.md` for the scope contract.
- **Constructors.** `NewWithCredentialProvider(forge.CredentialProvider)` is the forge-neutral entry point. `New(githubapp.TokenProvider)` and `NewWithSigner` are kept as the GitHub-convenience constructors (`fishhawkd`'s `serve.go` builds via `NewWithSigner`); both feed the same scope-taking surface through the unexported `credentialTokens` adapter, which wraps the int64-taking `githubapp.TokenProvider`. The choice of constructor does not change the method surface.
- **The gate.** `backend/internal/forge/credential_scope_gate_test.go` walks all three modules' non-test Go source and fails, naming `file:line`, if an `installationID int64` declaration reappears outside its sanctioned survivor allowlist (GitHub App token internals, this package's unexported plumbing, webhook ingest, run persistence, and the onboarding payload mirrors). A second assertion pins this package specifically: no exported `*Client` method may take a bare `int64` installation id.

## Per-installation REST base-URL routing (Mode 2, #2094 / E44.16)

`*Client` carries two additive, backward-compatible fields — `ResolveBaseURL func(ctx, installationRef string) (string, error)` and `AllowedInstallationHosts []string` — that route installation-scoped requests to a per-installation forge endpoint (data-resident installs on `<slug>.ghe.com`, ADR-057 Amendment A1). This extends the githubapp mint precedent (#1826) to the whole REST surface.

- **Request construction.** Serving methods apply the override in `buildRequest` (`applyInstallationBaseURL`). Offline identity reads pin the override before calling the same builder so every page and numeric refetch uses the same base. `codescanning.go`, `gitdata.go`, and `projects.go` build their URL via `endpoint(...)` and pass it here — so per-installation routing needed NO edit to any of those files. `scoped.go` constructs no requests of its own.
- **Fail-closed, before the token ships.** `applyInstallationBaseURL` runs BEFORE the token is minted. A resolver error, an override that is not a well-formed absolute https URL (`account.ValidateResolvedBaseURL`), or — when `AllowedInstallationHosts` is non-empty — a host outside the allowlist (`account.HostAllowed`) each return an error and issue NO request. The validation + allowlist contract is the shared forge-neutral one in `backend/internal/account/hostpolicy.go` (promoted verbatim from githubapp so it cannot drift).
- **Backward-compatible.** A nil resolver or an empty resolved base (NULL column / unknown installation) keeps the deployment default (`BaseURL`, else `DefaultBaseURL`).
- **Rewrite gate is URL-prefix, not caller.** Only requests prefixed by the REST API base are rewritten (scheme+host+base-path swapped, path+query preserved). Release-asset uploads (`UploadBaseURL`/`DefaultUploadBaseURL`) and the static-token user-Projects GraphQL path (`buildStaticTokenRequest`, not installation-scoped) are left untouched; installation-scoped GraphQL issued via `buildRequest` IS rewritten because it targets the API base.

`WebHost(ctx, scope)` returns the browser host the same installation's pull request links carry, through the same override. `api.github.com` and `api.<slug>.ghe.com` drop the `api.` label; `WebBaseURL` names the origin where the API base cannot (the dev stub).

## Offline repository identity

ADR-105 D1/D2 and D7 step 2 (#5327) use concrete reads in `repository_identity.go`. The `RepoRef` alias gains optional decimal `ID` and authority `Host` fields. Empty fields are omitted from JSON and `String()` remains `Owner/Name`. Neither field routes requests. The `Forge` interface and serving readers are unchanged.

- `ListInstallationRepositories(ctx, scope, pageLimit)` rebuilds each page on the pinned base. Use 50 for backfill. Count drift, duplicate ids or folded names, ambiguous continuation, truncation and page failures discard the entire list.
- `LookupRepositoryIdentity(ctx, scope, repo)` requires a direct lowercase name match or one numeric move. For 301/302/307/308 it takes only the canonical id from a root-relative or HTTPS location and calls the same by-id read as `GetRepositoryByID(ctx, scope, id)`. A missing move target is a source failure. A direct `ErrNotFound` can mean invisible.
- `GetRepositoryInstallation(ctx, expected, repo)` uses the App JWT on the current name. It returns a matching positive credential scope or an error, including `ErrNotInstalled` on 404. A zero expected scope is deployment-base discovery only. The caller must independently establish a known route before minting or binding. Serving code keeps using `GetRepoInstallation`.

Each operation pins one HTTPS base with its API prefix and port, checks any override against the installation allowlist, and disables automatic redirects on a private HTTP client copy. The caller must supply the same frozen routing policy for mint, REST and App requests. API-specific residency authorities such as `api.<slug>.ghe.com` remain unsupported pending #5328 and #5329. Each success requires one JSON document of at most 8 MiB with unique members and a positive numeric id. Repository facts also require a two-component `full_name` in forge case and a nonzero `created_at`. These observations establish no historical validity window or authority.

## Forge vocabulary aliases (#1858 / E45.4)

The forge-surface DTO vocabulary this package used to define — `RepoRef`, `Repository`, `GitCommit`, `TreeEntry`, `PullRequest`, `PullRequestRef`, `MergeMethod` (+ consts), `BranchProtection`, `RulesetRequiredCheck`, `ComparePatch{Result,File}`, `CreateCheckRun{Params,Result}`, `CheckRunStatus`/`CheckRunConclusion` (+ consts) — plus the sentinel errors now live canonically in `backend/internal/forge` (`types.go`). This package re-declares each as a type ALIAS (`type RepoRef = forge.RepoRef`) and each error as an assignment (`var ErrNotFound = forge.ErrNotFound`), in the alias block near the top of `client.go`.

- **An alias is the same type, not a new named type.** Every existing reference — in production code and in the many test fixtures that build `&githubclient.Client{}` literals and `githubclient.PullRequest{}` values — keeps compiling against the same type with zero behavior change; method sets and assignability are preserved. Each aliased error `var` binds the SAME value as its forge canonical, so `errors.Is` holds across both spellings.
- **The aliases are for the UNMIGRATED non-forge surfaces.** Issues/comments/reactions still spell `RepoRef` through `githubclient`; they keep working via the alias. Migrated packages reference `forge.*` directly, enforced by `backend/internal/forge/consumer_migration_gate_test.go` (a sibling migration, #1858) so an alias-compatible no-op touch cannot silently pass for a real migration.
- The exported `*Client` methods (`CreateRef`, `MergeBranch`, `CreatePullRequest`, `ComparePatch`, …) are unchanged: their signatures already spoke this vocabulary, which is now the moved `forge.*` types via the aliases. `forge/github` embeds `*Client` to promote them onto `forge.Forge`.

## Auto-merge enable sentinels (`EnableAutoMerge`)

`EnableAutoMerge` issues GitHub's `enablePullRequestAutoMerge` GraphQL mutation. It is UNPINNED (no `expectedHeadOid`) and is `QueueMerge`'s unpinned primary only: a head-pinned dispatch never sends it (#4676, § "Head-pinned synchronous merge" below). The mutation returns HTTP 200 with an application-level `errors` array on a refusal. The refusal message is substring-classified into `ErrValidation` plus, for two known precondition classes, an additional wrapped sentinel (Go multi-`%w`, so every existing `errors.Is(err, ErrValidation)` caller is unaffected):

- **`ErrPullRequestCleanStatus`** (message contains `"clean status"`, #1954) — the PR is ALREADY merge-ready, so GitHub refuses to queue auto-merge on something it could merge synchronously right now. The unpinned operator merge ladder (`QueueMerge` with an empty head, which the `serve.go` `githubAutoMerger` leaf delegates to, #4641) **falls back to a synchronous REST merge** (with the run's declared merge method, default squash — E93.2 / #4658) on this sentinel.
- **`ErrPullRequestUnstableStatus`** (message contains `"unstable status"`, E67.56 / #2717) — the PR is in GitHub's UNSTABLE `mergeStateStatus`: its required checks have NOT all passed. GitHub defines UNSTABLE as "mergeable with a non-passing commit status", which covers BOTH a still-pending required context AND one that has already COMPLETED and FAILED — so this sentinel is **not** proof the checks are merely unfinished, and a failed non-required check leaves a PR UNSTABLE forever. This class **takes NO REST fallback**, deliberately: a synchronous REST merge (any method) on an UNSTABLE PR would SUCCEED and land the change before its pending checks report. The server maps it to a bounded wait (`409 merge_checks_pending`), not a merge.

The two substrings (`"clean status"` vs `"unstable status"`) are disjoint, so neither branch can capture the other's message — pinned by paired positive/negative `errors.Is` assertions across the clean, unstable, and unrelated messages in `client_test.go`. A future GitHub rewording of either message degrades to the plain `ErrValidation` (the status-quo generic path), never a wrong merge.

## Head-pinned merge — `MergePullRequestAtHead` (ADR-093 D3, E87.5 / #4296)

`MergePullRequestAtHead(ctx, scope, repo, prNumber, method, expectedHeadSHA)` is `MergePullRequest` with the head PINNED: the same `PUT /repos/{owner}/{repo}/pulls/{number}/merge`, whose body also carries `sha` ("SHA that pull request head must match to allow merge"). It is the merge queue's merge-on-pass leaf (`serve.go` `githubAutoMerger.MergePullRequestAtHead`, reached through `server.ForgeMerger`'s optional `HeadPinnedMerger`), so a head that moved after the queue verified it is refused by GitHub rather than merged.

- **Synchronous only.** It never touches `EnableAutoMerge` / GraphQL: a queued auto-merge waits on checks while the base may move, which would land a tree the queue never verified against the current base. It is also the PUT `QueueMerge`'s head-pinned arm sends after its readiness check (next section).
- **An empty (or whitespace) `expectedHeadSHA` is refused before any HTTP call**, so the pinned seam can never silently degrade into an unpinned merge.
- **Status mapping is `MergePullRequest`'s**: 405 → `ErrPullRequestNotMergeable`; 409 (head modified / sha mismatch) → `ErrMergeConflict` — the sentinel merge-on-pass re-advances on; 422 → `ErrValidation` AND `ErrMergeUnprocessable` (multi-`%w`), the typed refusal the merge-dispatch ledger releases on (a generic GraphQL error envelope is `ErrValidation` only, an uncertain outcome; `TestEnableAutoMerge_GenericGraphQLError_NotATypedRefusal`); 401/403/404 via `classifyStatus`.
- Both methods share one private body (`mergePullRequest`); `MergePullRequest` passes an empty sha and its request stays byte-shaped as before (no `sha` key).

Pinned by `TestMergePullRequestAtHead_{SendsShaAndMethod,EmptyShaRefusedBeforeHTTP,StatusMapping}` and `TestMergePullRequest_OmitsSha` in `client_test.go`. GitHub pins only the HEAD, not the base: a base push in the instant between the queue's base re-probe and this call is a documented merge-on-pass residual (`backend/internal/server/README.md`).

## Head-pinned synchronous merge — `QueueMerge` (#4641, #4676)

`QueueMerge(ctx, scope, repo, prNumber, method, expectedHeadSHA)` is the operator merge dispatch, moved here from `serve.go`'s `githubAutoMerger` so one production function carries it. A non-empty `expectedHeadSHA` (the head the merge-candidate gate verified) is a HEAD-PINNED dispatch and **never arms a GitHub auto-merge** (#4676): an auto-merge armed at a pinned head can stay armed after a later write-access push and fire at a head the forge-approval fold never judged. The pinned arm is the unexported `mergeAtHeadWhenReady`, one synchronous REST merge behind a fail-closed readiness check:

1. A blank (empty or whitespace) head is refused before any HTTP call, so it never degrades to the unpinned ladder.
2. `GetPullRequest`. A read failure returns its error; nothing is sent.
3. A closed pull request (merged or not) is refused as `ErrPullRequestNotMergeable`, the typed refusal GitHub's PUT answers for an unmergeable PR, with nothing sent. A closed unmerged PR is therefore never a resumable not-merge-ready state (the server answers its existing 502).
4. A head other than `expectedHeadSHA`, or an EMPTY GET head, is `ErrMergeConflict` with a `*HeadMismatchError` (basis `precheck`); nothing is sent.
5. `forge.PullRequestConflicting` (`mergeable_state` `dirty`, or `mergeable` false whatever the state) is a `*forge.NotMergeReadyError` with `Conflicting: true`; no PUT.
6. `unstable` keeps its pre-#4676 identity, `ErrValidation` AND `ErrPullRequestUnstableStatus` (the server's `checks_pending`); no PUT.
7. Any state `mergeReadyState` rejects is a `*forge.NotMergeReadyError`; no PUT. Only `clean` and `has_hooks` qualify (the lower-cased `MergeStateStatus` values, <https://docs.github.com/en/graphql/reference/enums#mergestatestatus>), so `blocked`, `behind`, `draft`, `unknown`, an empty state (GitHub still computing) and an unrecognised value all refuse. The leaf stays fail-closed where the server's readiness pre-read falls through.
8. Otherwise `MergePullRequestAtHead` (`sha`). Its 409 ("sha was provided and pull request head did not match", <https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request>) gains a `*HeadMismatchError` with basis `rest_sha`. Its 405 stays the unattributed `ErrPullRequestNotMergeable`, never `NotMergeReady`, so the server keeps its 502.

Between the readiness GET and the PUT the head cannot merge unjudged: `sha` pins it. `mergeable_state` is computed asynchronously, so the readiness check narrows, but cannot close, the window in which a bypass-capable App's PUT lands past a pending required check: the GitHub App must not be on a ruleset bypass list (`../server/docs/merge-queue.md`).

An EMPTY `expectedHeadSHA` means no head was evaluated (a GitLab-family run or an ungated GitHub admit) and keeps the unpinned ladder, request-identical to before: `EnableAutoMerge` (no `expectedHeadOid`, variables exactly `id` + `method`; `TestEnableAutoMerge_UnpinnedRequestUnchanged`), falling back to `MergePullRequest` (no `sha`) ONLY on `ErrPullRequestCleanStatus` (#1954). The UNSTABLE-status class never takes the fallback (#2717).

| `expectedHeadSHA` | dispatch |
|---|---|
| non-empty (pinned) | `mergeAtHeadWhenReady`: readiness GET, then `MergePullRequestAtHead` (`sha`); never an auto-merge |
| empty (no head evaluated) | `EnableAutoMerge`, then `MergePullRequest` on clean status |

`EnableAutoMergeAtHead` (the `expectedHeadOid` pinned enable) was deleted by #4676.

**Head-mismatch basis.** Every head-mismatch refusal wraps `ErrMergeConflict` together with a `*HeadMismatchError` (recover it with `errors.As`). Its `Basis` says how the mismatch was established:

| `Basis` | established by | nothing applied? |
|---|---|---|
| `precheck` (`HeadMismatchPrecheck`) | the pre-PUT GET (a different or empty head); nothing sent | yes, guaranteed |
| `rest_sha` (`HeadMismatchRESTSha`) | ANY 409 on the pinned PUT (GitHub documents it as a sha mismatch, so the label names the status, not a proven mismatch) | yes: the PUT was refused, nothing merged |
| `graphql_reread` (`HeadMismatchGraphQLReread`) | NO LONGER PRODUCED (#4676): a pinned enable's GraphQL error plus a fresh GET showing a moved head. Kept because `merge_dispatch_settled` rows recorded before #4676 carry it | INFERRED, not guaranteed |

The server's D1 merge-dispatch ledger RELEASES the run's claim on `precheck` and `rest_sha` and on every `forge.ErrPullRequestNotMergeReady` refusal (no PUT was sent); `graphql_reread` (and an empty or unrecognised basis) leaves it `dispatch_failed` for reconciliation or the operator re-arm (#4749, `../mergequeue/README.md` § "Merge-dispatch ledger").

Pinned by `TestQueueMerge_*` in `client_test.go` (`PinnedNeverArmsAutoMerge`, `PinnedHasHooksMerges`, `PinnedNotReadyStatesSendNoPut`, `PinnedUnstableSendsNoPut`, `PinnedPrecheckHeadMoved`, `PinnedShaMismatchIsHeadMismatch`, `Pinned405IsNotMergeable`, `PinnedClosedPRFallsToFailure`, `PinnedGetFailureSendsNothing`, `WhitespaceHeadRefused`), which run over a recording fake (`pinFake`) whose PUT answers 200 by default, modelling a bypass-capable App so only the leaf's own readiness check keeps a not-ready PR from merging.

## Single issue responses (#4635)

`GetIssue` and `UpdateIssue` preserve every `updated_at` string in `Issue.UpdatedAt`,
including fractional seconds, the original offset and invalid text. Missing,
null and non-string values yield `""`. Call `UpdatedAtTime()` to parse RFC 3339
on demand. Empty and invalid strings return a parse error. User-report listings
still require valid timestamps to order their results.

Both responses expose the opener's bare `user.login` and numeric `user.id` as
`AuthorLogin` and `AuthorID`. Each field decodes independently. An absent, null
or non-object `user` leaves both unknown. A non-string login yields `""` and anything
except a positive JSON integer in the int64 range yields `0`. Consumers must
treat either unknown as unusable for identity. These observations establish
neither identity continuity nor repository authority. The offline repository
identity checks above remain separate.

## Repository issue enumeration (#2230)

`ListRepoIssues` (`projects.go`) enumerates a repository's ISSUES via the GraphQL `repository.issues` connection — the primitive the work-management read capability (`workmgmt.WorkItemReader`, see `../workmgmt/README.md`) lists through.

- **Never a ProjectV2 board item list.** A board item list caps at 100 and truncates silently (the AGENTS.md Project #7 pagination trap); the search REST API caps a result set at 1000 (`searchByTitleMaxPages`). This connection paginates to completion instead: `first:100` pages ordered ascending by number, following `pageInfo.endCursor` while `hasNextPage` is true. Modelled on `ListSubIssues` (#2102).
- **Fail-closed page cap.** `listRepoIssuesMaxPages = 100` (10 000 issues). Reaching it with more pages remaining returns an error naming the repo and the accumulated count, and NO partial slice. A nil `repository` node is likewise a hard error, not an empty set.
- **Filters.** `ListRepoIssuesOptions.Labels` and `.States` reach the `labels:` / `states:` connection arguments; an empty filter encodes as GraphQL `null` ("no filter"), never an empty list.
- **Optional board status.** With `WantBoardStatus` and a `ProjectID`, each node also selects `projectItems` and the item whose `project.id` matches supplies `BoardStatus` — the same unambiguous match `ProjectItemStatus` makes. The nested page is bounded (`listRepoIssuesProjectItemsFirst = 20`) and **fails closed on truncation**: a FULL page that does not carry the target project makes board membership undecidable, so the call returns a typed `*BoardMembershipUndecidableError` (naming the repo, issue, cap and target project — matchable with `errors.As`, not just greppable) rather than reporting `OnBoard=false` for an issue that may well be on the board. Without the opt-in the `projectItems` selection is omitted from the document entirely, so a caller pays neither the selection nor its Projects (v2) permission surface.
- Routes through `doGraphQL`, so `ErrForbidden`/`ErrValidation` classification and the `WithProjectsToken` opt-in (#1114) both apply.

## Sub-issue PARENT query — `IssueParent` (#2179)

`IssueParent` (`projects.go`) is the parent-direction peer of `ListSubIssues`: given an issue number it resolves that issue's sub-issue PARENT (number + title) in ONE GraphQL round trip (`repository(owner,name){ issue(number){ parent { number title } } }`), going number → parent directly so it needs no `IssueNodeID` pre-step. It is the query the live-validation walk hook (`server/live_validation_filing.go`, #2179) needs to resolve the TRUE epic of a triggering CHILD issue.

- **A nil parent is NOT an error.** A nil `repository`, `issue`, or `parent` all return `(nil, nil)` — an issue with no sub-issue parent is the normal answer — as does a parent that decodes with `Number <= 0` (a bogus `#0` ref is never returned).
- **Guards reject before any request** (blank owner/name, `number <= 0`), mirroring `ListSubIssues`' guard style. Sub-issues are repo-scoped, so it uses the installation-token path (no `WithProjectsToken` opt-in) and propagates `doGraphQL`'s `ErrForbidden`/`ErrValidation`/transport errors verbatim.

## Native "blocked by" read — `IssueBlockedBy` (#4028)

`IssueBlockedBy` (`projects.go`) reads an issue's native GitHub issue-dependency relation in ONE GraphQL round trip (`repository(owner,name){ issue(number){ blockedBy(first:100){ totalCount nodes{ number repository{ nameWithOwner } } } } }`) and returns one `BlockingIssueRef{Number, Repository}` per blocking issue, `Repository` being the blocker's `nameWithOwner` verbatim (a blocker can live in another repository; the caller decides same-repo-ness). Its only consumers are the campaign dependency paths of `workmgmt/github`; `ListSubIssues` is unchanged.

- **Fail-closed, unlike `IssueParent`.** The result becomes campaign dependency edges, so every ambiguous shape is an error, never an empty or partial list: a null `repository` or `issue` wraps `ErrNotFound` naming the issue; `totalCount` greater than the nodes returned wraps the exported `ErrRelationTruncated` naming the issue and both counts; a node with `number <= 0` or an empty `nameWithOwner` is an error naming the issue. Only a genuinely empty relation returns `(nil, nil)`.
- **Errors otherwise propagate.** A GraphQL errors envelope (e.g. a host whose `Issue` type has no `blockedBy` field) is `ErrValidation`; a 403 is `ErrForbidden`. Guards (zero scope, blank owner/name, `number <= 0`) reject before any request.
- **Token.** Issue dependencies are repo-scoped, so it uses the installation-token path (no `WithProjectsToken` opt-in). Every in-repo test runs against an httptest fake: the field shape and its readability under a live App installation token are NOT exercised in-loop and need an operator walk against the real API.

## Repository activity listings for user reports (#3771 / E81.1)

`ListIssuesUpdatedSince` and `ListIssueCommentsUpdatedSince` (`userreports.go`) list every issue / issue comment in a repository updated at or after a bound — the transport under the user-report source reader (`workmgmt.UserReportReader`). `gitlabclient.ListIssuesUpdatedAfter` is the GitLab peer and carries the same walk.

- **Oldest-first keyset walk, never newest-first offset pages.** Requests use `sort=updated&direction=asc&per_page=100&since=…`. After each page with more remaining, the next request MOVES `since` to the page's latest `updated_at` (page 1), so a deletion or transfer between requests cannot shift an unread node onto an already-read offset. Only when a whole page shares one `updated_at` (an equal-timestamp run the bound cannot step past) is the next OFFSET page requested under the same bound — and because a removal between two offset requests shifts a node off the page boundary, such a pass is re-walked from page 1 until two CONSECUTIVE passes observe the identical (id, `updated_at`) set before the bound moves past the run (`gitlabclient` carries the same walk). `since` is sent truncated down to whole seconds in RFC3339, GitHub's documented form; truncating down only re-reads. Page URLs are built from the client's own base; the `Link` header is read only for whether a next page exists.
- **Boundary re-reads are expected.** `since` returns nodes updated AT the bound, so each moved bound re-reads its boundary nodes; an item updated mid-walk also reappears at the tail. The caller dedupes (one shared `workmgmt` helper). If GitHub's `since` were ever exclusive, nodes sharing a page's last timestamp beyond that page could be missed — the walk relies on the observed inclusive behaviour.
- **Truncation, not failure, at the cap.** `userReportMaxPages = 100` requests per listing. Reaching it with nodes remaining returns what was read with `ListingMeta.Truncated` and `ResumeAt` (the last read `updated_at`, or the run's `updated_at` when the cap lands before a run is confirmed; every node updated strictly before it was returned, and it is always after `since`). The one fail-closed case is a capped walk that never confirmed one equal-timestamp run AT `since`: no resume point beyond `since` exists, so it returns `ErrEqualTimestampRunExceedsCap` (match with `errors.Is`) and no items.
- **Forge-clock anchor.** `ListingMeta.Date` is the FIRST response's `Date` header, zero when absent or unparseable — never the host clock (the AGENTS.md cross-clock-domain trap).
- **Decode.** Issues skip nodes carrying `pull_request` (they still count toward the walk). Comments include PR-conversation comments, marked `OnPullRequest` from a `/pull/` segment in `html_url`; an unrecognised shape reads false (over-inclusion is the safe direction). `IssueNumber` is `issue_url`'s last segment, 0 when not a positive integer. `author_association` and the `reactions` rollup are three-state: an absent or null key sets `AssociationPresent` / `ReactionsPresent` false rather than reading as NONE / zero. Reactions are a SNAPSHOT — adding one does not bump `updated_at`.
- Errors classify through `classifyStatus` (`ErrForbidden`, `ErrNotFound`); an unparseable `updated_at` / `created_at` fails the listing (the walk cannot order the node).

## Merge-outcome reads (#3779 / E82.2)

Two reads back `backend/internal/mergeoutcome` (contract: that package's README).

- **`ListCheckRunsForRef` (`checkruns.go`)** lists EVERY check-run attempt on a commit — `GET /repos/{o}/{r}/commits/{ref}/check-runs?filter=all&per_page=100&page=N` — so a caller can fix a conclusion as of a past instant. `filter=all` is deliberate: GitHub's default `filter=latest` keeps only the newest attempt per name, which would let a re-run that finished after the caller's cut-off overwrite the conclusion that held at it. Each `CheckRunSummary` carries id, name, status, conclusion (empty while null), `started_at` / `completed_at` (nil while null), the check-suite id (re-run attempts share a suite) and the app slug; no output text is decoded.
- **Pagination and truncation.** Pages until `total_count` is reached, up to `checkRunsPageCap = 5` pages (500 runs). `truncated=true` when the cap stops the read with runs remaining, or when a short page arrives before `total_count` (the listing moved underneath); a caller must then treat the listing as incomplete, never as complete.
- **Guards and errors.** A zero scope, missing `TokenProvider`, blank owner/name or empty ref is refused before any request (`TestListCheckRunsForRef_RefusesBadInput`). Non-2xx classifies through `classifyStatus` (`ErrNotFound`, `ErrForbidden`, `ErrValidation`, else the status-bearing `githubclient: list check runs: <code>: …` error); it is a GET, so the transient-retry transport absorbs isolated 5xx/rate-limit blips.
- **`GetCommitFiles` (`commitfiles.go`)** reads a commit's first-page changed-file list with per-file additions/deletions for the revert attestation; a paginated list (Link `rel="next"` or the 300-file page cap) or an entry missing its counts sets `Truncated` with a `TruncationReason`, and the caller treats it as unknown.

## CI re-trigger surface (#4082 / E83.49)

Two methods in `workflowruns.go` back `POST /v0/runs/{run_id}/retrigger-ci` (`fishhawk_retrigger_ci`; contract: `../server/retrigger_ci.go`). Both reuse the existing `WorkflowRun` type.

- **`ListWorkflowRunsForHeadSHA(scope, repo, headSHA)`** — `GET /repos/{o}/{r}/actions/runs?head_sha={sha}&per_page=100`, FIRST page only (assumed to cover one PR head's CI). Every event is returned (`pull_request`, `push`, `workflow_dispatch`, …); filtering is the caller's job. A JSON-null `conclusion` decodes to `""`.
- **`RerunWorkflowRun(scope, repo, runID)`** — `POST /repos/{o}/{r}/actions/runs/{run_id}/rerun`, GitHub's 201 is success. A re-run is a new attempt of the same run at the same commit: no ref, commit or pull-request state changes. It is a POST with no `withRetryableMutation` opt-in, so the transient-retry transport never replays it.
- **Guards and errors.** A zero scope, missing `TokenProvider`, blank owner/name, empty sha or a run id `<= 0` is refused before any request (`TestWorkflowRuns_RefuseBadInput`). Non-2xx classifies through `classifyStatus` (`ErrForbidden` — including GitHub's 403 for a run that cannot be re-run — `ErrNotFound`, `ErrValidation`, else a status-bearing error). The App manifest already grants `actions: write`.

## Open pull-request listing (#3750)

- **`ListOpenPullRequests(scope, repo, maxPulls)` (`openpulls.go`)** lists a repository's open pull requests for the upkeep scan's Dependabot coverage (contract: `../upkeep/README.md` § "Dependabot coverage and advisory filing (#3750)") — `GET /repos/{o}/{r}/pulls?state=open&per_page=100&page=N`. Each `OpenPullRequest` carries number, `html_url`, title, body (`""` when null), `user.login`, `head.ref`, `base.ref` and `base.repo.default_branch` (`""` when the base repo is null) — the last two let the matcher refuse a pull request that does not target the default branch. Page URLs are built from the client's own base and the `Link` header is read only for whether a `rel="next"` page exists (the `userreports.go` posture), so a response header never redirects the installation token (`TestListOpenPullRequests_LinkHostIsNotFollowed`). It stops at `maxPulls` with `truncated=true` when pull requests remain (`TestListOpenPullRequests_MaxCapTruncates`), and an empty page that still advertises a next one ends the walk truncated rather than looping. `maxPulls < 1`, a zero scope, a missing `TokenProvider` or a blank owner/name is refused before any request; non-2xx classifies through `classifyStatus` (`ErrForbidden`, `ErrNotFound`, else a status-bearing error). It is a GET, so the transient-retry transport absorbs isolated 5xx/rate-limit blips.

## Forge-approval reads (ADR-112, #4619 / #4620)

Both reads authenticate with the RUN's installation token (`installationIDForScope(scope)`), never the boot-singleton identity, and are consumed by the server's ADR-112 forge-approval fold.

- **`PullRequestReviewSnapshot(scope, repo, number)` (`reviewsnapshot.go`)** — ONE GraphQL query (through `doGraphQL`) per page reading `repository { isPrivate pullRequest { merged state headRefOid reviewDecision mergeStateStatus author latestOpinionatedReviews(first:100, writersOnly:true) { databaseId state submittedAt commit{oid} author } } }`. Returns a typed `ReviewSnapshot`: enum fields verbatim, `""` for a GraphQL null (`reviewDecision` is null when the base requires no review, so `""` is NOT "not approved"); `ReviewActor{Present, Typename, Login, DatabaseID}` with `Present=false` for a null (deleted) author and `DatabaseID` only for a `User`. **Cost**: one GraphQL call per page, bounded by `reviewSnapshotMaxPages = 3`; a listing still advertising a next page at the cap (or with an empty cursor) returns `Truncated=true`, never silently cut. `writersOnly` is a GitHub-side pre-filter the fold does NOT rely on — it re-reads every candidate's permission. **Failure classes**: a zero scope, missing `TokenProvider`, blank owner/name or `number <= 0` is refused before any request; a GraphQL `errors` envelope is `ErrValidation`; a null `pullRequest` is `ErrNotFound`; HTTP statuses classify through `classifyStatus`.
- **`CollaboratorPermission(scope, repo, login)` (`collaboratorpermission.go`, #4620)** — `GET /repos/{o}/{r}/collaborators/{login}/permission`, returning `role_name` and the legacy `permission` verbatim; `RepoPermission.EffectiveRole()` ranks them (`role_name` when it is one of admin/maintain/write/triage/read, else the legacy field — so a custom role falls back conservatively). **Cost**: one REST GET per reviewer. **Failure classes**: a blank login, or one containing `/`, a zero scope, missing `TokenProvider` or blank owner/name is refused before any request; the login is path-escaped; 404 is `ErrNotFound` (the CALLER decides — this is NOT the identity provider's 404→`PermissionNone` contract, which, like the review gate's quorum path, is untouched).
  The response's `user.login` and `user.id` populate `UserLogin` and `UserID`
  under the same independent rules as single issue responses. The request
  login never fills a missing response login. Unknown values are unusable
  for identity and have no effect on role ranking.
- **`GetCommit` decodes `Parents`** (`parents[].sha`, in commit-object order) for the ADR-112 R1(a)(ii) clean-advance check: `server/rebase_branch.go` verifies a base-advance merge commit's parents are exactly `[prior head, base tip]` and records `clean_verified` on `branch_rebased`.

## Merge-settings read — `AllowedMergeMethods` (E93.2 / #4658)

- **`AllowedMergeMethods(scope, repo)` (`mergemethods.go`)** — ONE GraphQL query (through `doGraphQL`, on the RUN's installation token) reading `repository(owner, name) { mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed }` into `forge.AllowedMergeMethods`. Consumed ONLY by `server.ForgeMerger`'s merge-method ATTRIBUTION (via serve.go's `githubAutoMerger`, which implements `server.MergeMethodPolicyReader`): after a typed merge refusal, the server re-reads the settings and wraps the refusal as `forge.ErrMergeMethodNotAllowed` only when the declared method is disallowed — never by matching forge wording. **Failure classes (all fail closed, never a guessed value)**: a zero scope, missing `TokenProvider` or blank owner/name is refused before any request; a transport error, a non-2xx (`classifyStatus`), a GraphQL `errors` envelope (`ErrValidation`), a null repository (`ErrNotFound`) or ANY of the three fields absent/null is an error. The merge functions (`QueueMerge`, `EnableAutoMerge*`, `MergePullRequest*`) are unchanged: they already take the method as a parameter, so the default squash wire is byte-identical. Pinned by `TestAllowedMergeMethods_*`.

## Shared default-branch resolver — `DefaultBranches` (#4660)

- `(*Client).DefaultBranches()` returns this Client's ONE `*defaultbranch.Resolver` (`backend/internal/defaultbranch`), built lazily over the Client itself (its `GetRepository`, `GET /repos/{owner}/{repo}` → `default_branch`) and returned as the same pointer on every call (an `atomic.Value` compare-and-swap, so a racing first build keeps one instance). The holder is an `atomic.Value` rather than a mutex so the test fixtures that copy a configured `Client` to repoint `BaseURL` stay `copylocks`-clean; a copy made AFTER the resolver is built shares it and reads through the ORIGINAL Client, so copy before first use.
- fishhawkd wires that instance into `server.Config.DefaultBranch` and `orchestrator.Orchestrator.DefaultBranch`, so the ruleset read below, the server's base reads and the orchestrator's base reads share one TTL cache (10 min positive, 30 s negative) per scope + repository.
- `ListRulesetRequiredChecks` (the `forge.Forge` entrypoint) evaluates `~DEFAULT_BRANCH` against the branch this resolver reads — no longer a `main` approximation. An unresolved read returns the typed `*defaultbranch.UnresolvedError` (`defaultbranch.ReasonOf` names the reason) and issues NO ruleset request. `ListRulesetRequiredChecksForDefault` is unchanged: its caller (the #2506 run-create capture) passes a default branch it already holds.
- Pinned by `TestListRulesetRequiredChecks_ResolvesDefaultBranchOnce`, `_MatchesForgeDefaultBranch`, `_UnresolvedRefuses`, `_UnresolvedNegativeCached` and `TestClientDefaultBranches_SameInstance`.

## Base up-to-date requirement read (ADR-150 D1, #5645)

- **`ReadBaseUpToDateRequirement(scope, repo, branch)` (`branchrules.go`)** combines three reads, sequentially and fail-fast (classic → rules → merge queue), into `UpToDateRequirement{ClassicStrict, RulesetStrict, MergeQueueRule}`; `Required()` is any of the three. The server's merge-train depth resolver clamps a base to depth 1 when it is required (`backend/internal/server/docs/merge-queue.md` § "Effective train depth").
  - Classic: `GetBranchProtection` now also decodes `required_status_checks.strict` into `forge.BranchProtection.RequiredStatusChecksStrict` (false when the rule is absent). A classic **404 means not protected** (`ClassicStrict` false, no error); every other classic failure, a 403 included, is returned and the rules read is not made.
  - Rules: `GetBranchRules` reads `GET /repos/{owner}/{repo}/rules/branches/{branch}?per_page=100` — every ACTIVE rule applying to the branch from repository and organization rulesets (`evaluate` and `disabled` rulesets are omitted by GitHub) — decoding each rule's `type`, `ruleset_id` and `parameters.strict_required_status_checks_policy`. A `required_status_checks` rule with the strict policy sets `RulesetStrict`; a `merge_queue` rule sets `MergeQueueRule`. It follows `rel="next"` up to 10 pages; a listing still advertising a next page at the cap is an error, never a silently cut list. A 403 (`ErrForbidden`) or 404 (`ErrNotFound`) here is an ERROR, never "no rules". A rules failure is returned and the merge-queue read is not made.
  - Merge queue (#5765): `GetBranchMergeQueue` issues ONE GraphQL query, `repository(owner, name) { mergeQueue(branch: $branch) { id } }` ([`Repository.mergeQueue`](https://docs.github.com/en/graphql/reference/objects#repository)), and is always made after a successful rules read. A non-null `mergeQueue` sets `MergeQueueRule`; a null one leaves it unchanged. It exists because a merge queue required only through CLASSIC protection's "Require merge queue" is absent from the rules listing, which reports ruleset rules only, while `Repository.mergeQueue` reports the branch's queue whatever configured it. The read strips the `WithProjectsToken` flag, so it always authenticates with the run's installation token, never the static projects token.
- **Failure classes (all errors; the caller fails closed)**: a zero scope, missing `TokenProvider`, blank owner/name or blank branch is refused before any request (each of the three reads guards independently); a transport error, any non-2xx other than the classic 404, a decode error and the page cap are returned. For the merge-queue read: a GraphQL `errors` envelope is `ErrValidation` (for example a GHES without `Repository.mergeQueue`), a null `repository` is `ErrNotFound`, and a `mergeQueue` key absent from the response or a non-object `mergeQueue` is an error, never "no queue".
- **Permissions.** The rules endpoint needs only `metadata: read`; classic protection needs the `administration: read` Fishhawk already holds (ADR-017). An App without it gets 403, which fails closed. The merge-queue read is an installation-token GraphQL read; a refusal fails closed the same way.
- Pinned by `TestGetBranchProtection_Strict`, `TestGetBranchRules_*`, `TestGetBranchMergeQueue_*` and `TestReadBaseUpToDateRequirement_*`. The classic-queue case is live-validated by an operator walk whose scratch base carries a head-of-line queue entry for a run declaring `merge_queue.depth: 3`, since the read is only made for a declared depth above 1.

