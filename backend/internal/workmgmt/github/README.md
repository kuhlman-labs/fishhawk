# backend/internal/workmgmt/github

GitHub work-item provider (`github_projects`): issue filing, board placement on Projects v2, board-state transitions, and the epic-children query (see `backend/internal/workmgmt/README.md` for the capability contracts).

## User-owned Projects v2 board placement (#1114)

Why a GitHub App installation token can't board Project #7:

- `FISHHAWKD_PROJECTS_TOKEN` (`--projects-token`, `serve.go` → `cfg.GitHub.ProjectsToken`) is an optional user PAT/UAT carrying the **`project`** scope. A GitHub App installation token has no user-projects permission, so it cannot reach a personal-account Projects v2 (the `Could not resolve to a ProjectV2 with the number 7` errors).
- The provider's `placeOnBoard` opts the three board-placement GraphQL calls (`ProjectFields` / `AddProjectItem` / `SetProjectItemSingleSelect`) into the projects token via `githubclient.WithProjectsToken(ctx)` **only when `proj.OwnerType=="user"`**.
- `doGraphQL` honors the flag only when `Client.ProjectsToken` is non-empty, otherwise it falls back to the installation token — so issue creation (REST) + epic sub-issue linking (`AddSubIssue`, repo-scoped) stay on the installation token, and an unset token preserves the #1107 best-effort `boarded:false` degradation unchanged.
- The token is a secret: never logged or traced (startup logs `projects_token_configured` presence only), never included in an error message.
- Code: `backend/internal/githubclient/{client.go,projects.go}` + `backend/internal/workmgmt/github/provider.go`.

## Work-item read/list (#2230 / ADR-064)

`reader.go` implements the optional `workmgmt.WorkItemReader` capability. It has **no production consumer** — #2230 reserves the board-as-input seam. The cross-package contract (typed degradation, the never-a-board-item-list rule, the post-filter honesty note, the MCP invariant) lives in `../README.md`; what follows is GitHub-specific.

- **Enumeration:** `githubclient.ListRepoIssues` — the GraphQL `repository.issues` connection, `first:100` pages ordered ascending by number, following `pageInfo.endCursor` until `hasNextPage:false`. It is modelled directly on `ListSubIssues` (#2102). A ProjectV2 board item list is NEVER used: it caps at 100 and truncates silently (the AGENTS.md Project #7 trap), and the search REST API caps at 1000 results (`searchByTitleMaxPages`).
- **Page cap:** `listRepoIssuesMaxPages = 100` (10 000 issues). Reaching it with more pages remaining is a fail-closed error naming the repo and the accumulated count — the caller gets the COMPLETE set or a hard error, never a partial slice it could mistake for complete.
- **Server-side filters:** `labels:` (forwarded verbatim) and `states:` (`OPEN` only unless `IncludeClosed`). Board state cannot be pushed down, so it is a client-side post-filter — see `../README.md`.
- **User-owned board token dependency (#1114):** Project #7 is USER-owned, which a GitHub App installation token cannot reach. When board state is requested against a user-owned project, the reader requires `ProjectsTokenConfigured()` and opts the board GraphQL calls into `githubclient.WithProjectsToken`; with no token it returns `*workmgmt.UnavailableError{Reason: ReasonNoProjectsToken}` naming `FISHHAWKD_PROJECTS_TOKEN`. This is the deliberate opposite of `Transition`, which degrades to a best-effort SKIP on the same condition — a skipped board move is a no-op, a silently board-less READ is a wrong answer.
- **Board state per item:** on the list path from the per-issue `projectItems` selection (whose truncation FAILS CLOSED — see `../README.md`); on the read path from `IssueNodeID` + `ProjectItemStatus`, the same calls `Transition` makes.
- **Undecidable board membership is TYPED.** `ListWorkItems` matches `githubclient`'s `*BoardMembershipUndecidableError` (the truncated-`projectItems` refusal) with `errors.As` and re-surfaces it as `*workmgmt.UnavailableError{Reason: ReasonBoardStateUndecidable}`, retaining the githubclient error in `Cause`. So a caller classifies it through the SAME `errors.As` chokepoint every other degradation uses, and can unwrap for the offending issue number; it never has to match on message text. `TestListWorkItems_UndecidableBoardMembershipIsTyped` drives it end to end over `httptest`.
- **`WorkItemRecord.URL` is LIST-PATH-ONLY.** The list path populates it from the GraphQL issue node's `url`; `ReadWorkItem` leaves it EMPTY, because `GetIssue` decodes `githubclient.Issue` — the REST single-issue payload — which carries no URL field at all. Widening that shared REST struct is deferred to the first consumer that needs it (several unrelated callers consume it). A caller must not read an empty URL from the read path as "this item has no URL": reconstruct it from `Number` plus the target repo, or read through `ListWorkItems`. Pinned by the URL assertion in `TestProvider_ReadWorkItem_AcceptsEveryRefForm` so the asymmetry cannot drift unnoticed.
- **Completion:** `Complete = closed AND completed`. The list path matches the UPPERCASE GraphQL enums (as `EpicChildren` does); the read path matches case-insensitively because `GetIssue` returns GitHub's LOWERCASE REST `state`/`state_reason` (as `ResolveDependencies` does).
- **Refs:** `ReadWorkItem` accepts `#N`, `N`, and `issue:N` through the existing `parseIssueRef` helper — no second regex. This is now LITERALLY true rather than true-by-caller-workaround: `parseIssueRef` is a thin delegate to the single shared `workmgmt.ParseIssueRef` (#3314), and the caller-side `TrimPrefix(ref, "issue:")` this call site used to run BEFORE delegating is gone — the raw ref reaches the shared parser unstripped, so a doubled `issue:` prefix is rejected here the same way it is on every other path.

## User-report read (E81.1 / #3771)

`userreports.go` implements `workmgmt.UserReportReader`. The cross-package contract (cursor rule, dedupe rule, code vocabulary) lives in `../README.md` § "User-report read capability".

- **Optional extension, not an `API` member.** `ListIssuesUpdatedSince` + `ListIssueCommentsUpdatedSince` are declared as `userReportLister`, the `issueParentReader` pattern, so filing and board-sync fakes do not grow stubs. `*githubclient.Client` is compile-time asserted against it. An API without it yields `ReasonNotImplemented`.
- **Mapping.** Issues come first, then comments. PR-conversation comments (`OnPullRequest`) are dropped, and PR nodes are already skipped by the issues listing. `Bot` = `user.type == "Bot"` OR a `[bot]` login suffix, two independent arms. `Internal` = `author_association` in {`OWNER`, `MEMBER`, `COLLABORATOR`}. `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN` and `NONE` are external. An absent association is unresolved, never internal, and an absent reactions object is unresolved, never zero. Each is named once on the page with a count (`association_unresolved`, `reactions_partial`).
- **Cursor.** It is anchored on the ISSUES listing's first-page `Date`, the scan's earliest request, and pulled back to either listing's `ResumeAt` on truncation. `req.NoteSince` is ignored and `NextNoteCursor` always equals `NextCursor`: the comments listing is independent of the issues listing, so no comment sits behind an unread issue.
- **Failures.** The shared `preflight` gives `ReasonNoInstallation` on a zero scope, re-stamped with the user-report capability name. `forge.ErrForbidden` from either listing gives `ReasonForbidden` with the cause retained. `githubclient.ErrEqualTimestampRunExceedsCap` gives `workmgmt.ErrUserReportUnresumable`, and both sentinels stay `errors.Is`-matchable. Anything else is wrapped. Every failure returns a NIL page.
- **What the real-client test proves.** `TestListUserReports_RealClientKeysetWalkReturnsEverySurvivorExactlyOnce` drives a real `githubclient.Client` over httptest. Between pages one already-read issue is deleted and another is updated. It asserts that every survivor comes back exactly once, with the newest `updated_at`. Removing the dedupe call, or turning the client walk back into an offset walk, reddens it.

## Grooming apply — the mutation half (E54.5 / #2237)

`grooming.go` implements the optional `workmgmt.GroomingMutator` capability. Like the reader it has **no production consumer** — #2237 reserves the board-WRITE seam. The provider-neutral contract (the closed vocabulary, the seven containment rules, the continue-and-report executor) lives in `../README.md`; what follows is GitHub-specific.

**Authorization is NOT re-litigated here.** Every containment decision — join, operator verdict, action-class mode, destructive authorization, idempotence diff, manual-placement courtesy — is made by `workmgmt.ApplyGrooming` before a request reaches this package. The one thing the provider re-checks is the expected-source set on a board move, as defence in depth, exactly as `Transition` already does.

### Kind → GitHub primitive

| Kind | Primitive | Notes |
|---|---|---|
| `label_set` | `GetIssue` → `AddIssueLabels` (POST `.../labels`) | **Additive, not a union PATCH — see below.** The payload carries only the labels being added; GitHub merges server-side. A label already present is a provider-side skip, not a write. |
| `epic_link` | `IssueParent` → `GetIssue` → `IssueNodeID` ×2 → `AddSubIssue` → `UpdateIssue(body)` | Idempotence keys on the STRUCTURAL parent (`IssueParent`), NOT the body marker (#2952) — see below. A structural parent = the proposal is a skip (**unless the #2810 ledger authorizes resuming the marker** — see below); ≠ the proposal is a typed `*ParentEpicConflictError`; NO structural parent takes the write path (`AddSubIssue`, marker stamped only when absent). |
| `depends_on_add` | `GetIssue` → `appendDependsOnRef` → `UpdateIssue(body)` | **ADDITIVE (#2860) — see below.** Merges the ref into an existing `Depends on:` line; only a ref the body ALREADY records is a skip. The filing path's `ensureDependsOnMarker` is untouched and keeps its never-double-stamp contract. |
| `close_duplicate` | `UpdateIssue(state=closed, state_reason=duplicate)` | **Destructive.** |
| `close_not_planned` | `UpdateIssue(state=closed, state_reason=not_planned)` | **Destructive.** Never `completed`, which would misreport a descoped item as delivered work. |
| `board_place` | `ProjectFields` → `IssueNodeID` → `ProjectItemStatus` → `placeIssueOnBoard` | Empty expected-source set ⇒ proceeds only while the item is genuinely OFF-board — **or while the #2810 ledger proves we half-placed it** (on-board, column unset), in which case the column is set directly against the known item id and `placeIssueOnBoard` is NOT re-entered. |
| `icebox` | the same board path, targeting the conventions' icebox column | **Destructive.** Routed through the SAME placement guard and idempotence check as `board_place` (approval condition I2) — an icebox move must not override a placement a human chose. |
| `field_set` | `ProjectFields("Estimate")` → `SetProjectItemSingleSelect` | The `missing_estimate` hygiene defect's fix. |
| `priority_set` | `ProjectFields("Priority")` → `SetProjectItemSingleSelect` | |
| `rank_set` | `ProjectFields("Rank")` → `SetProjectItemSingleSelect` | **A field write, not a queue reorder — see below.** |

### Marking a failure transient (#5225)

`ApplyGroomingMutation` ends `return res, markGroomingTransient(ctx, req.Kind, err)`, so the core's bounded in-apply re-settle (`../README.md`, "Bounded transient re-settle") can re-run a candidate whose write hit a forge blip. Preflight errors are never marked; nothing reached the forge. The classifier works in this order:

1. **Kind gate.** Only `depends_on_add`, `label_set`, `close_duplicate` and `close_not_planned` are ever marked (`workmgmt.GroomingMutationKind.TransientRetrySafe`). An `epic_link`, board or field error is returned unmarked whatever it says, so this provider stays safe even if the core's own gate were removed. An `epic_link` whose `AddSubIssue` landed and then answered 502 therefore stays `failed` in-apply; it converges on the NEXT apply instead, because `groomingLinkEpic` records the landed edge as `steps_landed` when a confirm read proves it (#5454, see "Partial-write evidence" below).
2. **The APPLY ctx, not the error.** A done apply ctx is never transient. `groomingErrorTransient` keys on `applyCtx.Err()` and never on `errors.Is(err, context.DeadlineExceeded)`: net/http's per-request client-timeout error implements `Is(context.DeadlineExceeded)` (`timeoutError.Is`, Go `src/net/http/transport.go`), so keying on the sentinel would misread a request timeout under a live budget as budget expiry.
3. **Deny-list.** `ErrForbidden`, `ErrNotFound`, `ErrValidation`, `*UnsupportedGroomingKindError`, `*ParentEpicConflictError`, `*workmgmt.UnavailableError` and `*workmgmt.PartialGroomingWriteError` are never transient, even when the chain also wraps a transport fault. EVERY 403 is denied, including GitHub's secondary-rate-limit 403: `githubclient.classifyStatus` collapses every 401/403 into `ErrForbidden` and drops the response headers, so the header-gated rate-limit 403 that `retryableStatus` recognises cannot be told apart from a permission 403 at this layer.
4. **Positive round-trip evidence only (approval condition N1a).** What is left is transient only when it came from an HTTP round trip: a `*url.Error` from `http.Client.Do` (any Op but `parse`, which is a locally-built URL) or another `net.Error`, or a `classifyStatus` 5xx or 429, matched as `githubclient: <op>: <status>: ` at the START of an error on the chain. githubclient's local failures — a missing `TokenProvider`, a marshal or decode wrap, a `buildRequest` URL error, a token-mint refusal — are not transient unless they wrap a transport fault.

Retry-After is not honoured; the core waits a fixed n×backoff. `githubclient`'s own `retryTransport` never retries an issue PATCH, a label POST or a GraphQL mutation, so a 5xx on these writes reaches this classifier unretried. The end-to-end tests in `grooming_test.go` keep `githubclient.New`'s production `http.Client` (retryTransport included) and count the PATCHes the forge received. Pinned by `TestApplyGroomingMutation_ServerErrorIsMarkedTransient`, `..._ValidationErrorIsNotTransient`, `..._DeterministicErrorsAreNotTransient`, `..._LocalClientErrorsAreNotTransient`, `..._EpicLinkErrorIsNotMarkedTransient`, `..._BoardAndFieldErrorsAreNotMarkedTransient`, `..._ClientTimeoutIsTransientWhileApplyCtxLive` and `..._ExpiredApplyCtxIsNotTransient`.

### `label_set` is ADDITIVE because a union PATCH is a lost update

GitHub's issue PATCH replaces `labels` **wholesale**. An add-a-label caller built on it must read the current set and PATCH the union — a read-modify-write whose window two concurrent applies can both enter: each reads the same pre-state, each computes a union missing the other's label, and the later PATCH replaces the earlier one's label away. No local guard closes that, because the losing write is a perfectly well-formed request.

So the write goes through `githubclient.AddIssueLabels` (`POST /repos/{o}/{r}/issues/{n}/labels`), which merges **server-side**: only the added labels cross the wire, and no client ever transmits the full set. The race is removed structurally rather than guarded, and the additive endpoint is exactly the additive operation a hygiene label fix means. The surviving `GetIssue` pre-read is **not** a correctness dependency — it reports the pre-state as `Observed` and turns an already-present label into a skip; a stale read costs at most one redundant additive POST, which GitHub treats as a no-op.

Pinned by `TestApplyGroomingMutation_CompetingLabelAddsBothSurvive`, whose fake models **both** write shapes and forces both racers to read before either writes, so reverting to the union PATCH turns it red on the committed label set — not on an error value.

`AddIssueLabels` is declared as the **optional** `labelAdder` extension of this package's `API` interface, not as a member of it: only this one mutation kind needs the primitive, so promoting it would force every `API` implementation that exercises only the filing and board-sync paths to carry a stub for a capability it never reaches. `*githubclient.Client` satisfies both, so production dispatch is unaffected; an `API` that lacks it is refused before the pre-read with a typed `ReasonNotImplemented` `UnavailableError` rather than falling back to the union PATCH (`TestApplyGroomingMutation_LabelSetWithoutTheAdditivePrimitiveIsRefused`).

### `epic_link` idempotence keys on the STRUCTURAL parent, not the body marker (#2952)

The sub-issue graph is the real relationship, and it is now what the idempotence diff reads. `workmgmt.WorkItemRecord.ParentRef` carries the structural parent, resolved through the **optional** `issueParentReader` extension of this package's `API` interface — the `labelAdder` precedent, for its reason: only the epic-link path needs `IssueParent`, so promoting it into `API` would force every filing/board-sync fake in sibling packages to carry a stub for a primitive it never reaches. `*githubclient.Client` satisfies it (asserted at compile time by `var _ issueParentReader = (*githubclient.Client)(nil)`, so a client signature drift fails the BUILD rather than falling through in production); an `API` that lacks it is refused with a typed `ReasonNotImplemented` `UnavailableError`, **never degraded to the body marker** — the marker is a rendering of the relationship, not the relationship, and a fall-through to it is the exact #2952 defect (`TestApplyGroomingMutation_EpicLinkWithoutTheParentPrimitiveIsRefused`).

Why the change: keying on the marker reported a body-marked-but-structurally-unlinked item (`#819`/`#821`/`#930`) as "already present" and wrote nothing — auditing a genuine REFUSAL as success, and masking that E22 #389 sits at GitHub's hard 100 sub-issue cap. The marker is still WRITTEN (both writes on the link path), because the repository's bodies carry the `Parent epic: #N` convention; it just no longer decides the diff.

`groomingLinkEpic` runs a **five-branch ladder** keyed on the structural parent:

1. structural parent present, **≠** proposal → typed `*ParentEpicConflictError` naming the STRUCTURAL parent; zero writes.
2. structural parent present, **=** proposal → skipped; zero writes.
3. no structural parent, a marker naming a DIFFERENT epic → `*ParentEpicConflictError` (a **STATED RESIDUAL**: the issue's fixtures all carry a matching marker, and #2237's invariant forbids leaving the body claiming one parent while the graph holds another — so this is preserved deliberately, not widened).
4. no structural parent, a marker already naming the proposal → **TAKE THE WRITE PATH** (the `#819`/`#821`/`#930` case): `AddSubIssue` links the missing edge, and the body PATCH is SKIPPED because the marker is already correct.
5. no structural parent, no marker → both writes.

Refs are compared NORMALIZED (`renderParentEpicMarker`, `1437` ≡ `#1437`), so a suggested fix written either way diffs equal.

**Order is deliberate on the write path: link first, marker second.** A marker written before a failed link would claim a relationship that does not exist and would *suppress* the retry. This way a failure between the two is loud (an error, candidate recorded failed). When the edge did NOT land, the next apply re-attempts the link; the residual is that the re-attempted `AddSubIssue` may be refused by GitHub (a duplicate edge, or the 100 sub-issue cap), which surfaces as a failed candidate rather than as a false "applied". When the edge DID land (the marker PATCH failed, or `AddSubIssue`'s answer was lost and a confirm read shows the edge, #5454), the failure carries `epic_edge_added` and the next apply never re-links: the #2810 resume stamps the marker alone, or, for branch 4, settles `already_applied` on the edge plus the matching marker.

It **refuses rather than re-parents** in branches 1 and 3 because this provider has no primitive to re-parent with: `linkEpic`'s only edge write is `AddSubIssue`, which ADDS an edge, and the client carries no sub-issue removal and no replace-parent option.

Pinned by, per branch: `..._EpicLinkStructuralConflict` (1), `..._EpicLinkStructuralParentAlreadyLinkedSkips` (2), `..._EpicLinkRefusesADifferentExistingParent` (3), `..._EpicLinkBodyMarkerWithoutTheEdgeStillLinks` (4, the headline #2952 case: `AddSubIssue` called, zero body PATCH), `..._EpicLinkPersistsBothTheEdgeAndTheMarker` (5, with DISTINCT child/parent node ids so the `AddSubIssue` direction is asserted), plus `..._EpicLinkReapplyIsANoOp` (real-provider round trip: the first write's recorded structural edge makes the second call skip), `..._EpicLinkMatchesTheParentAcrossRefShapes` (normalization control), `..._EpicLinkWithoutTheParentPrimitiveIsRefused` (the `ReasonNotImplemented` fail-closed), and the cross-boundary `TestApplyGrooming_EpicLinkBodyMarkedButUnlinkedFailsOnTheCap` (real core → provider → `*githubclient.Client` → httptest forge: a marker-but-no-edge item attempts the write and fails on the forge's own cap message, audited FAILED with the divergent `before={scalar:"", list:["#389"]}`, never `already_applied`).

### `rank_set` and `priority_set` are FIELD writes, not positional reordering (I3)

This repository's provider implements **no positional primitive**, and #2237 adds none. `rank_set` writes the board's `Rank` field value and `priority_set` writes `Priority`; the board's own item order does **not** move. That is a deliberate narrowing of the "queue order" language in the issue, not an omission: what E54.6 / #2238's campaign feed will actually read is the **Rank field value**, sorting on it to recover the proposed order. A consumer must not expect the board's visual ordering to reflect an applied `rank_set`.

The value written must be one of the field's configured single-select options. Anything else is `*UnsupportedGroomingKindError` naming the value and the available options — never a guess at the nearest option.

### The missing-icebox-column fail path (I5)

Two distinct cases, both **typed refusals**, never a silent no-op and never a misroute to another column:

- **No icebox column configured** — `workmgmt.ApplyGrooming` refuses upstream with the audited skip `icebox_column_unavailable` (`GroomingApplyRequest.IceboxColumn` is empty; work-management-v0's `states` map declares no icebox canonical state, so there is nothing to resolve it from). A caller that reaches the provider anyway gets `*UnsupportedGroomingKindError`. Pinned by `TestApplyGroomingMutation_IceboxWithNoColumnIsTypedNotSilent`.
- **Configured but not a board option** — `*UnsupportedGroomingKindError` naming the column and the available options, raised BEFORE any board write. Pinned by `TestApplyGroomingMutation_IceboxColumnNotOnBoardIsTypedNotSilent`.

### `githubclient.UpdateIssue`: pointer params are the safety property

`UpdateIssueParams` fields are all pointers and the marshalled body carries **only the non-nil ones**. This is not style. GitHub's PATCH replaces `labels` wholesale, so a value-typed `Labels []string` left at its zero value would serialize as `"labels":null` and silently strip every label off an issue an unrelated body-only update touched. With a pointer, *not set* and *set to empty* are distinct states, and only the caller's explicit choice reaches the wire. `TestUpdateIssue_RequestBodies` asserts the exact serialized body per case, including the body-only row that carries no `labels` key at all. A params set with no field is refused locally rather than sent.

### What the tests prove, and what needs live validation (I4)

The `httptest` fixtures pin the **request shape this provider emits** — method, path, exact serialized body, call count, and which calls are *not* made. They do **not** prove the forge accepts that shape. Specifically:

- **Verified locally:** the additive label POST's method, path and exact payload; the `duplicate` / `not_planned` state_reason values are the ones we *send*; the pointer-omission invariant; the epic-link structural-parent round trip (#2952); the board pre-check ordering; every typed refusal; and the end-to-end core → provider → transport seam (`TestApplyGrooming_EndToEndThroughGitHubProvider`), which asserts on the requests an httptest forge actually received.
- **Verified against the fake, not the wire:** the projects-token credential routing on a board write. `groomingMoveCard` passes the *unwrapped* `ctx` to `placeIssueOnBoard`, which re-applies `WithProjectsToken` itself for a user-owned board (#1114) — an asymmetry with `groomingSetField` that reads as a bug from a diff and has been raised as one twice. The httptest fixture accepts either credential and cannot discriminate, so the claim is asserted where it *is* observable: `TestApplyGroomingMutation_BoardWriteUsesTheProjectsToken` reads the context flag recorded by the fake at `AddProjectItem` / `SetProjectItemSingleSelect`, paired with an org-owned case proving the opt-in is scoped rather than unconditional. What remains unproven is that the *real* transport attaches the right bearer for that flag — a `githubclient` property, not a grooming one.
- **Requires live validation:** whether GitHub **honours** the proposed `state_reason` values on close; whether a real board carries `Rank` / `Priority` / `Estimate` as single-select fields with the proposed option names; and whether a re-attempted `AddSubIssue` on an already-linked child is refused or idempotent (the epic-link partial-failure residual above). None is decidable against a fixture, which accepts whatever it is handed.

The acceptance stage could not close that gap when this was written: no run could select the grooming workflow (its non-diff trigger form matched nothing v0 minted), so an acceptance pass on this slice short-circuited with every criterion skipped, as it did on #2234. **That is no longer true as of E54.22 / #2826:** `trigger_source: on_demand` maps to `spec.TriggerOnDemand`, so a grooming run can now be STARTED and GATED. It does not make the live-validation items above decidable against a fixture — they still need a real forge — and it does not close the grooming LOOP: `ApplyGrooming` still has no production caller (#2822), so an approved report applies nothing. This section remains the honest record for the live-validation items.

## Write-ahead hook and `LinkToEpic` (#4153)

`File` calls `req.NotifyCreated(ctx, created)` right after `CreateIssue` returns and BEFORE `placeOnBoard` / `linkEpic`, with the created number and `HTMLURL`. Labels and the `Depends on:` marker ride the create body, so they are atomic with the create; only the board and sub-issue steps follow the hook. `TestProvider_File_NotifyCreatedBeforeBoardAndLink` asserts the order `CreateIssue, hook, AddProjectItem, AddSubIssue`; `TestProvider_File_NoHookOnCreateFailure` pins that a failed create fires nothing.

`LinkToEpic` (the `workmgmt.EpicLinker` capability) attaches an already-filed child: it validates repo, installation scope, the epic ref and a positive child number BEFORE any API call (File's fail-closed messages), resolves the child's node id, then reuses `linkEpic`. GitHub refuses `AddSubIssue` for an issue that is already a sub-issue, so the caller (the refinement executor's link pass) links only children absent from `EpicChildren`. `TestProvider_LinkToEpic` and `TestProvider_LinkToEpic_FailsClosed` cover the happy path and every refusal.

## `EpicChild.Body` / `EpicChild.URL` and the create-payload marker guarantee (E50.7 / #2064)

`EpicChildren` maps two additive fields off each sub-issue, and both are carried **verbatim**:

- **`Body`** — the child's raw issue body, from the `body` field the `ListSubIssues` GraphQL selection already returned. It is the surface the split-filing forge-state adoption lookup reads (`splitfiling.FindAdoptableChild` asks `workmgmt.BodyHasIdempotencyKey` of it), and since #4153 the refinement executor's resume adoption too.
- **`URL`** — the child's canonical absolute URL, from the `url` field #2064 **added** to that selection (`githubclient.SubIssue.URL`). It is **never composed** from owner/repo/number: the filed path records `issue.HTMLURL` as the forge returned it and `githubclient.Client.BaseURL` is configurable, so a literal `https://github.com/{owner}/{repo}/issues/{n}` would be wrong on a GitHub Enterprise Server host. The split-filing adoption path records this value, so a composed url would put a URL no operator can follow on the completion marker.

`EpicChildren` applies **no state filter** — a child CLOSED before a re-approval is still returned and therefore still adoptable, because it was FILED and re-filing it would duplicate it. `TestProvider_EpicChildren_PopulatesBodyAndURLVerbatim` asserts both fields and the closed-child case; introducing a `state == "CLOSED"` skip in the mapping loop reddens it (`children = [...], want 2`).

**The create-payload guarantee is OBSERVED on the wire, not inferred.** `TestProviderFile_CreateRequestCarriesIdempotencyMarker` drives the real `Provider.File` against the real `githubclient` against the httptest mux, with a body rendered by the real `workmgmt.Apply` from a `FilingRequest` carrying an `IdempotencyKey`, and asserts the marker is present in the **create request body the fake server received** — after `ensureDependsOnMarker`'s body rewrite (the fixture declares a `depends_on` so the rewrite genuinely runs) and the JSON request assembly, and exactly once. This is the seam a serialization bug would live in; every other case in #2064 watches either a body handed to a fake provider or an `EpicChildren` OUTPUT. Deleting the stamping call in `workmgmt.Apply` reddens it.

## Campaign dependency sources: native "blocked by" + every legacy line (#4028)

A campaign `depends_on` edge has two sources, and every `DependsEdge` / `SatisfiedEdge` the provider builds carries `Source`:

- **Native** (`DependencySourceNative`): the issue's GitHub "blocked by" relation, read through `githubclient.IssueBlockedBy` (one GraphQL query per issue; a truncated relation, a missing issue/repository or an unidentifiable node is an error there, never a short list).
- **Legacy text** (`DependencySourceLegacyText`): EVERY line-start `Depends on:` body line. `parseDependsOnMarker` used to read only the FIRST line, so an appended second line was silently ignored; it now walks every match of the unchanged, line-anchored `dependsOnMarkerRE`, so mid-line prose (`... Depends on: #1 ...`) is still not a marker. Token classification, digests and display are unchanged.

`dependencyRefs(repo, native, body)` is the ONE per-item ref builder: native refs FIRST, then legacy refs. Every edge path dedups on `(From, To, ToRefDigest)` keeping the first occurrence, so an edge recorded both ways is ONE edge tagged native. A native ref whose `nameWithOwner` equals the target repo (case-insensitive) is resolvable; any other is UNRESOLVABLE with canonical token `<nameWithOwner>#<N>` and drops `DropTargetStateUnreadable` with no `GetIssue`, exactly as a cross-repo marker token does (its number is not a local issue number).

**Where the native relation is read — campaign paths ONLY.**

| Method | Native read | Callers |
|---|---|---|
| `ResolveDependencies` | yes — each NAMED item, inside the phase-1 worker after a successful `GetIssue`; never for a phase-2 target | campaign assembly only (items / grooming-order sources) |
| `CampaignEpicChildren` (`workmgmt.CampaignEpicChildrenQuerier`) | yes — every child after `ListSubIssues`, through the same bounded pool (`readBlockedByBounded`) | the campaign `epic_ref` branch only |
| `EpicChildren` | **no** — exactly the pre-#4028 forge calls (`IssueNodeID`, `ListSubIssues`, out-of-set `GetIssue`); edges are legacy-only | refinement filing resume, rolling-walk adoption, idempotency adoption, and the campaign fallback for a provider without the campaign capability |

The read is the OPTIONAL `blockedByReader` extension (the `labelAdder` / `issueParentReader` pattern), pinned on the production client by `var _ blockedByReader = (*githubclient.Client)(nil)`. **Every native failure fails campaign assembly loudly, never silently degrading to legacy-only:**

- an api without the extension → `*workmgmt.NativeDependencyReadError{Issue: 0, Reason: unsupported}` before any forge call;
- a failed read → `*workmgmt.NativeDependencyReadError{Issue: N, Reason}` with `ErrRelationTruncated` → `truncated`, `ErrForbidden` → `forbidden`, `ErrNotFound` → `not_found`, anything else (including context errors) → `read_failed`; `Cause` stays reachable through `Unwrap`.
- On `ResolveDependencies` the phase-1 rules are unchanged: the context check comes first (a deadline is `IssueSetResolutionTimeout`, never a native error), then the first error IN REQUEST ORDER; an item whose `GetIssue` failed is not native-read, so a native error never masks it. On `CampaignEpicChildren` the first failure in `ListSubIssues` order wins.

The native read runs under the App INSTALLATION token (repo-scoped, no `WithProjectsToken` opt-in). It is UNTESTED against a live installation token and a live GitHub host: every test here uses fakes. A host without `Issue.blockedBy` (older GHES) or an installation lacking the permission fails every GitHub campaign assembly closed. Writes are unchanged: filing and grooming `depends_on_add` still write the visible `Depends on:` line.

Pinned by the `TestProvider_*Native*`, `TestProvider_LegacyDependsOn_*`, `TestProvider_*CrossRepoNativeBlockedBy*`, `TestProvider_CampaignPaths_AbsentBlockedByReader_Unsupported`, `TestProvider_EpicChildren_MakesNoNativeRead_SucceedsWhenNativeFails` and `TestCampaignEpicChildrenByteIdenticalUnderJitter` tests in `provider_test.go`.

## Out-of-set target classification (#2953)

Both campaign source paths — the epic sweep (`EpicChildren` / `CampaignEpicChildren`, one shared body) and `ResolveDependencies` (the no-epic/grooming item set) — share ONE definition of the classification rules for every `depends_on` target OUTSIDE the assembled set, so "satisfied" means exactly one thing across the codebase. Since #3113 that definition is the PURE `classifyFetchedTarget(issue, err)`, which makes no forge call and consults no cache. The two paths reach it differently, because they fetch differently: `EpicChildren` calls the `classifyOutOfSetTarget(ctx, scope, repo, ref, cache)` wrapper, which keeps the no-forge-call guards, the memoizing `cache` and the inline `GetIssue`; `ResolveDependencies` fetches its targets in a bounded pool and then applies `classifyFetchedTarget` to the already-fetched result, reading it back through `lookupTargetState` (see "Three-phase issue-set resolution" below). The rules themselves are identical and fail closed by construction:

- an UNRESOLVABLE ref (a cross-repo `owner/repo#N` token, an owner-qualified ref, or garbage) and a non-positive `number` each stamp `DropTargetStateUnreadable` **without any `GetIssue` call** — calling `GetIssue` with the wrong target could read an unrelated issue's state and FALSELY satisfy the edge. Both guards exist on BOTH paths: `classifyOutOfSetTarget` for the epic sweep, and `needsTargetFetch` (which never enqueues such a ref for a read) plus `lookupTargetState` (which answers it without a cache entry) for the issue set. `TestNeedsTargetFetchRefusesUnresolvableRef` / `TestLookupTargetStateAnswersNoForgeCallRefsWithoutCache` assert them on a SYNTHETIC ref carrying `Resolvable=false` with a POSITIVE number — a shape `parseDependsOnMarker` cannot produce today (an unresolvable token always carries number 0), which is exactly why a through-the-parser test cannot serve as these guards' counterfactual vehicle;
- a `GetIssue` **error** → `DropTargetStateUnreadable` (never satisfied);
- a **nil** issue with no error → `DropTargetStateUnreadable` (a distinct guard from the error branch, so each is independently deletable);
- `closed` AND `completed` (case-insensitive; `GetIssue`'s REST payload is lowercase) → **satisfied**, appended to `EpicChildrenResult.SatisfiedEdges` carrying the observed state — the SAME closed-AND-completed rule `EpicChild.Complete` encodes;
- `closed` with any other `state_reason` (not_planned/duplicate) → `DropTargetClosedIncomplete`;
- anything else (open) → `DropNotChild`.

The `cache map[int]targetState` is created once per resolution call, so N references to one closed target cost ONE `GetIssue`, and a batch with no out-of-set edges makes ZERO extra calls (the pre-#2953 API-call profile for the common case is unchanged). That still holds after #3113 — the issue-set path fetches a DISTINCT, first-encounter-ordered target set rather than filling the cache opportunistically — and is now pinned by `TestResolveDependenciesTargetFetchedOncePerDistinctNumber` rather than only asserted here. `EpicChildren` classifies only targets ABSENT from `ListSubIssues` (true non-children); a closed-and-completed FELLOW child stays an in-set `Edge`, and the excluded-fellow-child elision is recorded by the campaign `FilterToSubset` layer instead — so the closed-complete fellow-child edge has exactly one owner (no double-recording in `SatisfiedEdges`). This SUPERSEDES the pre-#2953 contract (`DropNotChild` for every out-of-set target); it exists so a campaign whose prerequisite already landed assembles instead of refusing with advice that could never include a closed issue. Pinned by `TestResolveDependencies*`, `TestEpicChildrenOutOfEpicTargetClassification`, `TestClassifyOutOfSetTargetInvalidRefFailsClosed`, and the memoization/no-extra-read call-count tests in `provider_test.go`.

## Three-phase issue-set resolution (#3113)

`ResolveDependencies` is the no-epic campaign source, and a full ratified grooming order is sixty-plus items. Resolved serially it cost one round-trip per named issue plus one per distinct out-of-set `depends_on` target — ~60-100 sequential REST calls — which is why campaign assembly from a full order could not finish inside a caller's timeout. `EpicChildren` was never the cost: it reads its whole sibling set in ONE `ListSubIssues` call, so it is deliberately left serial and its output is byte-identical (pinned by `TestEpicChildrenByteIdenticalUnderJitter`). `CampaignEpicChildren` uses the pool only for its per-child native read (#4028) and then builds edges serially the same way (`TestCampaignEpicChildrenByteIdenticalUnderJitter`).

The resolution runs in three phases:

| Phase | What it does | Concurrency |
|---|---|---|
| 0 | Parse each `Items` ref via `parseIssueRef` (passed the RAW ref — no caller-side `issue:` strip, #3314), dedup into `numbers` preserving REQUEST ORDER (ratified rank order on the grooming path) | serial |
| 1 | Fetch every named issue, then its native "blocked by" relation (#4028) | bounded, `issueSetFetchConcurrency` (8) |
| 2 | Collect the DISTINCT out-of-set targets (native and legacy refs, via `dependencyRefs`) in first-encounter order (`outOfSetTargets`), fetch them with `GetIssue` only, build `stateCache` | bounded fetch, SERIAL cache build |
| 3 | Classify in request order, emit `Children`/`Edges`/`DroppedEdges`/`SatisfiedEdges`, sort | serial |

**No shared mutable state crosses a goroutine boundary, and there is no mutex.** A worker's only output is an `issueFetch` value sent on a buffered channel; the parent places each into an ordinal-indexed slice after the pool drains, and every map and slice write in the whole function is the parent's. Go's runtime throws on concurrent map writes *regardless of key*, so distinct keys would not have made a shared cache safe — the design avoids the question rather than guarding it. This is what makes the emitted `*workmgmt.EpicChildrenResult` **byte-identical to the serial result regardless of completion order**, pinned by `TestResolveDependenciesByteIdenticalUnderJitter` (50 repetitions under a fake that jitters per-call ordering, each `json.Marshal`ed and compared to the first AND to a hand-written serial golden). The 8-way bound is well under GitHub's published no-more-than-100-concurrent-requests REST guidance, and `TestResolveDependenciesConcurrencyBounded` pins it STRUCTURALLY in both directions: a non-blocking send on a capacity-8 slot channel records any 9th concurrent call as a violation (at most 8), while an arrivals channel plus a release closed after 8 arrivals proves at least 8 was reached (a serial implementation never releases, and an abort channel unblocks it so the test FAILS rather than deadlocks).

### Deadlines and the typed timeout

Every phase checks `ctx.Err()` **before** returning any wrapped fetch error and returns `*workmgmt.IssueSetResolutionTimeout` instead. Without that precedence a deadline would surface as `workmgmt/github: get issue #N: context deadline exceeded` — a deadline presented as a provider fault, which is exactly the misdiagnosis this change closes.

The counts use ONE uniform accounting rule (`issueSetTimeout` / `itemFullyResolved`), evaluated at whichever phase the deadline hit:

- **`Resolved`** counts items whose resolution is COMPLETE — the item's own fetch succeeded AND every out-of-set target it names is classified. An item naming no out-of-set target is fully resolved as soon as its fetch completes. A partially-resolved item is never counted.
- **`SuggestedLimit`** is the length of the longest fully-resolved **PREFIX** of the request order, and `0` for no suggestion. A prefix is what provably would have fit, because `grooming_order_limit` takes the top-N by ratified rank and this resolver preserves that order. It is deliberately conservative and will often suggest less than the true maximum — a suggestion that provably fits, or none. `TestResolveDependenciesSuggestedLimitPrefixOnly` pins that a non-prefix resolved set yields `0`, not `2`.

### Two distinctions that are easy to conflate

- **A context-TERMINATED target fetch is not an ordinary error.** An aborted fetch is never cached and never counts its item resolved; an ordinary 404/permission error still caches `DropTargetStateUnreadable` exactly as the serial path did, so #2953's meaning of "unreadable" is NOT widened. The paired `TestResolveDependenciesAbortedTargetNotCachedNotResolved` / `TestResolveDependenciesOrdinaryTargetErrorStillClassifies` drive the SAME target through both, so the distinction is context-termination and not error-vs-success.
- **A phase-1 fetch error is returned; a phase-2 one is not.** A named item the forge refuses — its issue OR its native relation (#4028) — fails the whole resolution (there is no meaningful result without it), and the error returned is deterministically the one FIRST IN REQUEST ORDER — the parent walks the ordinal-indexed slice ascending, so no worker's finishing order decides it. `TestResolveDependenciesFetchErrorFirstInRequestOrder` uses a DESCENDING `[20, 10]` fixture on purpose: on ascending input first-in-request-order and lowest-numbered coincide and the claim is invisible. A phase-2 (target) fetch error is a classification input, not a failure.

A named item the forge returns neither an issue nor an error for fails closed naming the item (`get issue #N: no issue returned`). Before #3113 that case dereferenced a nil issue and panicked.

Phase 3 carries one defensive branch: a target that reaches classification UNCLASSIFIED (absent from the cache because its fetch was context-terminated) returns the typed timeout rather than guessing. Guessing would either invent a satisfied dependency or fabricate an unreadable one, and both are worse than an honest refusal.

## Unresolvable-token identity (#2956)

A `DropTargetStateUnreadable` edge from an UNRESOLVABLE `depends_on` token (a cross-repo `owner/repo#N`, an owner-qualified ref, or garbage) carries `To:0`, so before #2956 every such edge rendered `issue:From->issue:0` and the per-item dedup key `(From,0)` collapsed two DIFFERENT cross-repo tokens into one edge — WHICH token vanished. `parseDependsOnMarker` now gives every unresolvable token an IDENTITY, threaded onto `workmgmt.DependsEdge` as `ToRefDigest`/`ToRef`:

- **Identity relation.** A token's CANONICAL form is its whitespace-trimmed, PRE-sanitization text (`dependsOnTokenCanonical` = `strings.TrimSpace`). Two tokens sharing a canonical form ARE one token and correctly collapse to one edge — the #2953 condition-3 dedup, preserved on purpose. Distinct canonical forms are distinguished by `dependsOnTokenDigest`: the first 16 hex chars (64 bits) of SHA-256 over the canonical form. For k distinct canonical tokens on one item the birthday-bound collision probability is ~k²/2⁶⁵ (~2.7e-16 at k=100), so the identity claim is explicitly PROBABILISTIC, not absolute — the digest is an operator-facing DIAGNOSTIC, never an authorization or satisfaction control.
- **Digest BEFORE sanitize.** The digest is taken over the canonical form; `sanitizeDependsOnToken` (control-rune/`U+FEFF` stripping, whitespace collapse, 64-rune bound with an ellipsis, `""` when nothing printable survives) is a DISPLAY transform applied AFTER, never before, so it can never merge two distinct canonical tokens onto one digest. The sanitized form rides out as `ToRef` (the raw token is untrusted issue-body content and never reaches a message unsanitized).
- **Dedup key** is now `dependsEdgeKey{From, To, Digest}`: two DISTINCT cross-repo tokens on one item produce two edges; a repeated IDENTICAL canonical token still collapses; a resolvable numeric ref carries an empty digest so its key reduces to `(From, To)` as before. `sortEdges` gains a `ToRefDigest` tiebreak so a set of `To:0` edges with distinct digests has a fully-determined order.
- **`dependsOnRefRE` is UNCHANGED.** The anchored `^\s*#?([1-9]\d*)\s*$` is the control that keeps a cross-repo ref from being reduced to a local number and read locally (`TestResolveDependenciesCrossRepoRefFailsClosed` / `TestEpicChildrenCrossRepoRefFailsClosed` still pass). #2956 makes the token VISIBLE (named in the operator refusal via `workmgmt.DependsEdge.TargetRef`) without making it RESOLVABLE. Pinned by `TestParseDependsOnMarker_*`, `TestResolveDependencies_TwoDistinctCrossRepoTokens_ReportedSeparately`, `TestSortEdges_ThirteenUnresolvableEdges_DigestOrdered`, and the EpicChildren mirrors in `provider_test.go`.

## The depends_on amend path is additive, and CRLF-aware (#2860)

`ensureDependsOnMarker` returns ANY marker-bearing body unchanged. That is
CORRECT for the FILING path it was written for (E34.3 / #1594): filing re-sends
an item's whole declared `depends_on` set, so a body already carrying a marker
already carries them. It is WRONG for the grooming AMEND path, which adds ONE
new edge to an item that may already record others — every SECOND approved edge
out of an item was refused, and the refusal was reported as
`depends_on marker already present`, indistinguishable from an idempotent no-op.
A measured 0/8 apply rate survived three grooming walks that way.

The amend path is `appendDependsOnRef`, a SEPARATELY NAMED sibling — two named
helpers, not one helper with a mode flag, so neither path can silently acquire
the other's behaviour. It returns `(newBody, changed)` and `changed` is never
true for a body that did not change:

- A ref that is not a reference at all (empty, whitespace, a bare `#`) is a
  no-op returning `changed == false`. BOTH body shapes matter: with a marker the
  splice would append a meaningless `, #`; WITHOUT one the delegation below
  returns the body unchanged (`renderDependsOnMarker` skips the token) while
  still reporting a change — a body that did not change, audited as applied.
- A ref the body already records is the genuine idempotent no-op.
- A marker-free body delegates to `ensureDependsOnMarker`.
- Otherwise the ref is spliced into the FIRST marker line's captured value.

**The splice is trailing-CR aware.** Go's `(?m)$` anchors immediately before a
`\n` only — it does not treat `\r\n` as one terminator — and `.` matches every
byte but `\n`, including a carriage return. So on a CRLF body
`dependsOnMarkerRE`'s `(.+)` capture ENDS WITH the CR, and appending at the raw
capture end would emit `#1641<CR>, #2032` and corrupt the line. The CR is
trimmed before appending and re-emitted after, preserving the line ending byte
for byte. Nothing outside the capture group is rewritten, so surrounding prose,
other marker lines and the final newline are untouched.
`TestAppendDependsOnRef_MergesIntoExistingMarker` and
`..._PreservesCRLFLineEndings` assert the ENTIRE resulting body, byte for byte.

**One normalizer decides ref SHAPE, across both packages.** `renderDependsOnMarker`,
`dependsOnMarkerRefs` (the membership read, which walks EVERY marker line the way
the core's `groomingMarkerObserved` does) and `appendDependsOnRef` all route
through `workmgmt.NormalizeIssueRef`. #2860 is a defect of two layers disagreeing
about whether a ref is already recorded, so a second normalization function here
— even one believed to agree — would rebuild it one level down. The render path's
empty-after-strip guard (`dependsOnRefStripped`) is NOT a competing normalizer: it
decides whether a token is emitted at all, never what shape it takes.
`NormalizeIssueRef("#")` returns the trimmed original `"#"`, which is non-empty,
so that guard must stay or a bare `#` would start being emitted as a reference.

One consequence is deliberate: a NON-NUMERIC ref on the filing path now persists
as written (`other/repo#1639`) rather than hashed (`#other/repo#1639`), which is
what makes the write and the later membership read agree. `parseDependsOnMarker`
classifies both shapes identically as `dependsOnRef{Resolvable: false}`, so
#2953's out-of-set classifier is unaffected and previously-filed bodies stay
readable.

## `manual_placement_preserved` and `not on board` are REFUSALS, not skips

Both are requested writes this provider DECLINED — nothing changed and nothing
was already correct — so since #2860 they return `Refused: true` with a
`RefuseReason` rather than `Skipped`. `labels already present`,
`parent epic already linked`, `already at target column` and
`depends_on ref already present` stay SKIPS: those are states the provider
OBSERVED as already-satisfied. Two of these are now CONDITIONAL on the #2810
partial-write ledger — `manual_placement_preserved` and
`parent epic already linked` are widened by exactly one evidence-gated case each
(see "Partial-write evidence and the resume write path"); with no evidence both
behave exactly as this section describes. The core reports the same refusal for its own
pre-dispatch placement guard, so the audit reads the same whichever layer
noticed first.

## Partial-write evidence and the resume write path (E54.15 / #2810)

This provider is where both multi-step grooming mutations half-write, so it is
where the evidence is PRODUCED and where the resume is EXECUTED. The
provider-neutral rule that decides whether to resume lives in
`backend/internal/workmgmt` — see that package's README for the ledger's
semantics and its stated residual.

**The five producing sites** — three FIRST-attempt sites and two RESUME sites. A
resume write that itself fails is still a half-write and must say so: a plain
error there would settle the entry `failed` with NO `steps_landed`, which under
the core's latest-record-wins bound ERASES the very evidence the resume ran on,
and every later apply would fall back to the permanent refusal (board) or
already-applied skip (epic) — the non-convergence #2810 exists to fix, one
transient forge error away. The forge shape is unchanged at that point (still
on-board column-unset; still edge-with-no-marker), so the honest record is the
SAME landed step the first failure carried.

- `placeIssueOnBoard` (`provider.go`): when `AddProjectItem` SUCCEEDED and
  `SetProjectItemSingleSelect` failed, it returns the unexported
  `boardPlacementStepError`. Its `Error()` is byte-identical to the message the
  bare wrap produced and `Unwrap()` returns the cause, so the two OTHER callers
  of this shared routine — the filing path (`Provider.File`) and the
  product-feedback path — which only render the message, are behaviourally
  unchanged. `groomingMoveCard` `errors.As`-es it and converts it to a
  `*workmgmt.PartialGroomingWriteError{Steps: [board_item_added]}`; every other
  error is returned unchanged.
- `groomingLinkEpic` branch 4/5 (`grooming.go`): when `linkEpic` SUCCEEDED and
  the marker `UpdateIssue` failed, it returns
  `*workmgmt.PartialGroomingWriteError{Steps: [epic_edge_added]}` instead of the
  bare wrap.
- `groomingLinkEpic` branch 4/5, the CONFIRM-READ producer (#5454): when
  `linkEpic` FAILED ambiguously and a confirm read showed the proposed parent,
  it returns the same typed error with the ORIGINAL link error as `Cause`, so
  the audit row still names the 502. `epicEdgeLandedAfterLinkError` decides it
  in four gates: the error came from the `AddSubIssue` call itself (`linkEpic`
  tags that failure with the unexported `subIssueLinkError`, whose `Error()` is
  byte-identical to the bare wrap and whose `Unwrap()` returns it, so `File`'s
  `EpicLinkError` and `LinkToEpic`'s error are unchanged; only this path
  inspects the tag); it is ambiguous
  (`groomingErrorTransient`: a 5xx, a 429 or a transport fault with the apply
  ctx live); one `IssueParent` read succeeds; and that read names THE PROPOSED
  parent. No marker is written in that apply. Branch 5's next apply resumes the
  marker; branch 4's marker is already correct, so its next apply settles
  `already_applied` with zero PATCHes. NO evidence (the next groom settles
  `already_applied` without a marker) for: a deterministic refusal, an expired
  apply ctx, a failed confirm read, a confirm read naming none or another
  parent, a failed parent-node lookup, a read-after-write race in which the
  edge lands moments after the confirm read, and items left edge-without-marker
  by failed rows written before #5454, which are NOT healed. Pinned by
  `TestApplyGrooming_EpicLinkEdgeLandedThen502ConvergesOnNextGroom`,
  `..._EpicLinkBranch4EdgeLandedThen502SettlesOnNextGroom` and one test per
  no-evidence mode (`../README.md`, "The epic_link settle ladder").
- The BOARD RESUME write (`groomingMoveCard`) and the EPIC RESUME write
  (`groomingLinkEpic` branch 1), when they fail, return the same typed error
  carrying the same step — `board_item_added` and `epic_edge_added`
  respectively.
  `TestApplyGrooming_BoardPlaceResumeWriteFailureStillConverges` and
  `TestApplyGrooming_EpicLinkResumeWriteFailureStillConverges` drive three
  applies each (fail, fail-the-resume, converge), consuming apply 2's OWN
  recorded ledger rather than apply 1's.

**The two resume write paths.**

- BOARD: `groomingResumeAllows` mirrors the core's board arm — empty
  `ExpectedFrom`, on-board, status unset, and `ResumeSteps` naming
  `board_item_added` — and is OR-ed into the `groomingSourceAllows` refusal.
  `groomingSourceAllows` ITSELF is not edited, so the icebox arm and the
  human-placement arm are byte-identical. The resume then writes the column with
  `SetProjectItemSingleSelect` **against the item id the pre-write
  `ProjectItemStatus` read already returned** — it does NOT re-enter
  `placeIssueOnBoard`. That is deliberate: the card is already on the board, so
  re-adding it would be a new third-party semantic claim (that
  `addProjectV2ItemById` is idempotent for an already-added card) this change
  does not make. `TestApplyGrooming_BoardPlacePartialWriteConvergesOnRetry`
  asserts NO second `AddItem` call.
- EPIC: `groomingLinkEpic` **branch 1** (structural parent already records the
  proposal) writes ONLY the marker when `ResumeSteps` names `epic_edge_added`
  AND the body carries NO marker at all — no `IssueNodeID`, no second
  `AddSubIssue`. Without that evidence branch 1 is byte-identical to its
  pre-#2810 shape (skip, `parent epic already linked`).

  **A DIVERGENT marker under that same evidence is REFUSED, not resumed over**
  (the fix-up pass on #2810). "No marker carries the proposal" is true of an
  ABSENT marker and of one naming a DIFFERENT parent, and the two need opposite
  answers: `ensureParentEpicMarker` is idempotent on the MARKER, not on the
  parent, so a body already reading `Parent epic: #390` comes back UNCHANGED, the
  PATCH writes the same bytes, and the branch would report `applied` over a body
  still claiming #390 — a fabricated audit row, which is the one outcome the
  typed-refusal discipline exists to prevent. So branch 1 returns the same
  `*ParentEpicConflictError` branch 3 returns for the mirror-image state, with
  zero writes; `TestApplyGrooming_EpicLinkResumeRefusesADivergentMarker` drives
  the genuine two-apply sequence (a human stamps the divergent marker between the
  applies) and asserts the audit outcome AND the PATCH count, since the body is
  byte-identical either way. The candidate is recorded `failed` with no
  `steps_landed`, which also ERASES the stale evidence.

**Unchanged, deliberately**: branches 2, 3 and 5. In particular branch 3 — a
DIVERGENT marker with no structural parent — keeps its `ParentEpicConflictError`
refusal, which is the correct fail-closed answer when the body and the graph
disagree. Branch 1's divergent-marker case above answers the same way for the
same reason, so the divergent-marker verdict does not depend on whether a
structural edge happens to exist. Its resurfacing cost is stated in the
`workmgmt` README.

### Live-validation walk for the partial-write resume (#2810)

Everything above is proven OFFLINE, against an httptest forge. What that proves
is the request SHAPE and the call sequence; it does NOT prove GitHub's real
GraphQL surface behaves as the fixture does. This is the executable walk that
closes that gap. Run it once, by hand, before treating the resume as validated.

**Target**: repository `kuhlman-labs/fishhawk`, board **Project #7**
(user-owned, so `FISHHAWKD_PROJECTS_TOKEN` must be a `project`-scoped PAT/UAT —
an App installation token cannot reach it, #1114). Use a THROWAWAY issue you
file for the walk, never a live backlog item, and pick an issue that is NOT
already on the board and has NO parent epic.

**Half-write A — board_place.** Induce it by making the column write fail while
the card add succeeds: revoke the projects token's WRITE scope after the add
lands (`ProjectFields` and the add are reads/writes that already happened; the
`SetProjectItemSingleSelect` that follows then fails). Do NOT try to induce it
by renaming the target column: `groomingMoveCard` resolves and VALIDATES the
option id once, before any write, so a rename that lands before the
`ProjectFields` read draws the typed `is not a Status option` refusal with zero
writes on BOTH the first attempt and the resume — the correct behaviour, but not
a half-write. (That refusal is itself pinned offline by
`TestApplyGrooming_BoardResumeRefusesAColumnMissingFromTheBoard`, which renames
the column BETWEEN the two applies; you do not need to walk it.) READ BACK to
confirm the half-written state:
the card appears on Project #7 with an EMPTY Status cell, and the run's
`grooming_mutation_applied` audit row for that entry id carries
`"outcome":"failed"` with `"steps_landed":["board_item_added"]`
(`GET /v0/runs/{run_id}/audit?category=grooming_mutation_applied`).

**Half-write B — epic_link.** Induce it by making the body PATCH fail while
`AddSubIssue` succeeds: lock the issue (or revoke `issues:write`) after the
sub-issue edge lands. READ BACK: the issue shows as a sub-issue of the parent
epic in the GitHub UI, its body carries NO `Parent epic:` line, and its audit row
carries `"outcome":"failed"` with `"steps_landed":["epic_edge_added"]`.

**The resume.** Restore the broken permission/option, then run a SECOND grooming
run on the same repo and workflow proposing the SAME entry (the entry id is
content-derived, so an unchanged proposal recomputes the same id), and approve it.

**PASS** — A: the card's Status cell now holds the proposed column, and the
second run's audit row for that entry id reads `"outcome":"applied"`. B: the
issue body now carries exactly ONE `Parent epic: #N` line naming the proposed
epic, the sub-issue edge is unchanged (still exactly one parent), and the row
reads `"outcome":"applied"`.

**FAIL** — any of: the second row reads `refused`/`manual_placement_preserved`
(A) or `skipped`/`already_applied` (B), meaning the evidence did not reach the
resume; the card is added to the board a SECOND time or the issue gains a second
parent edge, meaning the resume re-ran step one; or the body gains two
`Parent epic:` lines.

**Negative control, and do not skip it** — it is the half that proves the
resume is evidence-gated rather than simply permissive. Repeat half-write A,
then BEFORE the second run, manually append an `applied` outcome for that entry
(or simply let a run settle it) so the ledger is superseded; the second run must
REFUSE with `manual_placement_preserved` and leave the Status cell untouched.
