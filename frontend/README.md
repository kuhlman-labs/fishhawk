# Fishhawk Web UI

The browser surface for plan review, approval, audit log search, and
run visualization. Vite + React 19 + React Router 8 + TypeScript,
styled with Tailwind CSS v4 + shadcn/ui (per
[ADR-004](https://github.com/kuhlman-labs/fishhawk/issues/68)).

Read the [style guide](STYLE_GUIDE.md) before adding or changing a screen.
Existing screens predate it.

This directory is its own pnpm package, decoupled from the Go modules
above it. CI's TS lane runs for `frontend/**` and for the files in
[`outside-inputs.txt`](outside-inputs.txt). Other backend changes don't pay the
install/test cost.

## Layout

- `src/main.tsx` — entry; mounts `<App />` inside `<BrowserRouter>`.
- `src/App.tsx` — route table.
- `src/routes/` — one file per route (`root` is the app shell;
  `login` is rendered outside the shell; `now` is the index route;
  `all-work` lists runs and campaigns; `repositories` lists repositories;
  `work`, `evidence`, `stage` and `campaign` show one piece of work or one
  campaign;
  `repository`, `command` and `limits` are the three pages of one repository;
  `record`, `record-entry` and `record-export` are the record;
  `not-found` catches the rest).
- `src/repo/chain-verification.ts` — the pure export fold behind the record's
  tampering check.
- `src/repository/` — the parts of the three repository pages: the captain,
  agent limits, results, rules and the summary for the next captain. See
  "Repository" below.
- `src/auth/` — auth context, provider, `RequireAuth` gate, hook.
  The provider fetches `/v0/auth/me`; routes inside `<Root />` are
  gated behind it.
- `src/api/` — typed wrappers around the v0 REST surface
  (`client.ts`), TS mirrors of the OpenAPI schemas (`types.ts`,
  `plan.ts`), and a small `useAsync` hook for component-level
  data loading.
- `src/work/` — the parts the work pages share. The planning step renders
  `plan-document.tsx`. It shares `plan-evidence.tsx` and `plan-warnings.ts`
  with the plan decision, using the display reader in `src/api/plan.ts`.
- `src/run-narrative/` — the evidence page's data layer
  (#1715): pure derivations (`narrative.ts`) and the composed loader
  (`use-run-narrative.ts`). See "Evidence data layer" below.
- `src/decisions/` — one screen per parked decision at `/decisions/:itemId`, built to
  the style guide. See "Decision screens" below.
- `src/requests/` — a captain request, its answers and its receipt at
  `/requests/<repository>/<ID>`.
- `src/record/` — the record: sentences for entries (`sentences.ts`), filters,
  the merged feed and the tampering check. See "The record" below.
- `src/now/` — what each row on Now says: the question for a decision, and the
  state of a piece of work.
- `src/attention/` — the answers each kind of decision may offer
  (`decision-verbs.ts`).
- `src/components/ui/` — shadcn-copied primitives (currently just
  `Button`; add more on demand, never as a library dep).
- `src/lib/cn.ts` — `clsx + tailwind-merge` class helper.
- `src/index.css` — Tailwind v4 entry and the design tokens from
  [`STYLE_GUIDE.md`](STYLE_GUIDE.md). `src/theme-tokens.test.ts` checks the
  values against the guide and the contrast against WCAG.
- `font-licenses.ts` — copies the font licenses into the build. Inter and
  JetBrains Mono come from `@fontsource-variable/*`, imported in `src/index.css`.
  `pnpm build` writes them to `dist/assets/` as `.woff2` files, never data URLs,
  so the app loads no third-party font and works under `font-src 'self'`.
- `src/lib/theme.ts` — the System, Light or Dark choice. CSS follows the
  operating system by itself; a choice sets `data-theme` on `<html>`.
  `public/theme-init.js` applies a saved choice before the first paint.

## Develop

Requires Node 22 (22.23.4+), 24 (24.15+), or 26+ and the pinned pnpm 12.21.0.
CI and the gate image use Node 26.13.1. Settings live in `pnpm-workspace.yaml`:
`allowBuilds` preserves the install-script allowlist. `pmOnFail: ignore` keeps
the lockfile to one YAML document for GitHub dependency alerts, while
`engines.pnpm` rejects an install with a version other than `packageManager`.

```sh
pnpm install
pnpm dev          # http://localhost:5173 → proxies /v0 to localhost:8080
pnpm typecheck
pnpm lint
pnpm test         # vitest, jsdom
pnpm build        # tsc -b + vite build → dist/
```

### Colors

`pnpm lint` rejects raw colors such as `text-neutral-500` or `#33241a` in
`src/`; use the roles in [`STYLE_GUIDE.md`](STYLE_GUIDE.md).

### Lint dependency override

ESLint 10.15 uses minimatch 11 directly. TypeScript-ESLint 8.72.2 still
declares minimatch 10, so `overrides` in `pnpm-workspace.yaml` pins only
`@typescript-eslint/typescript-estree>minimatch` to 11.0.8. The parser uses
the named `minimatch` export with `{ dot: true }` to match project-service
allowlist paths; `dependency-chain.test.ts` exercises that consumer with
matching, dotfile, and excluded paths. The override fits the existing Node
22.23.4+ baseline. Remove it once an upstream TypeScript-ESLint release resolves
minimatch 11.0.1 or newer without the override, then regenerate the lockfile
and run the frontend checks.

For backend talkback, run `fishhawkd serve` in another terminal; the
Vite dev server proxies `/v0/*` to `http://localhost:8080` so the
session cookie set by `/v0/auth/github/callback` is same-origin from
the browser's perspective. Override the proxy target by editing
`vite.config.ts` if the backend runs elsewhere.

A local deployment needs no dev server: `scripts/dev up` builds this package,
and `fishhawkd` serves `dist/` at `http://localhost:8080`
(`backend/internal/server/webui.go`). It sends a content security policy that
allows only our own files, so an inline script or a file from another address
works in `pnpm dev` but is blocked there.

### Running from a run worktree (#3030)

A Fishhawk run executes in a git worktree nested under `.git/` — e.g.
`<repo>/.git/fishhawk-worktrees/run-<id>/frontend`. Out of the box the
frontend toolchain (Vite/Vitest) is UNRUNNABLE there: Vite's
`server.fs.deny` default includes `**/.git/**`, and because the served
root (`server.fs.allow[0]`) is the frontend directory whose absolute path
contains a `.git` segment, that rule denies EVERY module under the root.
The refusal surfaces as a misleading message — in this toolchain
(vite 8.2.2 / vitest 4.1.11) the vitest `setupFiles` refusal renders as
`Error: Cannot find module '/src/test-setup.ts'` and component imports as
`Failed to load url … Does the file exist?`. The file exists and the
resolved config root is the FULL nested path (the `.git` segment is NOT
stripped), so the originating issue's proposed fix — making `setupFiles`
an absolute path — does not work and should not be re-tried; the path was
never the problem.

`vite-fs-deny.ts` drops exactly the `**/.git/**` rule, and ONLY when the
config directory has a `.git` path SEGMENT (`isNestedUnderGitDir`, a
segment match — `.github`, `my.git` and `.gitignore-dir` do not trigger
it). In a normal checkout `resolveFsDeny` returns `undefined`, so Vite
applies its stock defaults verbatim and the dev server's posture is
unchanged. The remaining rules are read from Vite's own resolved defaults
via `resolveConfig({ configFile: false }, 'serve')` — never hardcoded — so
a future Vite upgrade that widens the list is inherited automatically and a
rename of the git rule fails loudly rather than silently dropping
protection. Verified `pnpm test` green — 30 files / 288 tests — from both
a `.git`-nested worktree and a normal checkout.

SECURITY RESIDUAL (deliberate, narrow): this narrows a default-deny rule.
The reachable surface is dev-server file reads within `server.fs.allow`. A
git worktree carries a `.git` FILE not directory, so no worktree-local
repository metadata was being protected — but the rule ALSO denied any
DESCENDANT `.git` directory inside the served root (a nested repo, a
vendored checkout, or one cloned under the tree later), and within a
`.git`-nested checkout those are no longer denied by this rule. The
carve-out fires only when the checkout root itself sits under a `.git`
segment, and never in a normal checkout.

## What's stubbed

- **Text search of the record.** `GET /v0/audit` filters by one category and one
  run, so `/record` says it can't search text instead of searching only the
  entries it has loaded.

## Now, the home page

`/` renders `src/routes/now.tsx`. Needs You reads `GET /v0/attention?limit=500`
for parked decisions followed by open captain requests and crew escalation
references in Desk order. `GET /v0/work` supplies work in progress and shipped
work. `useLive` checks both every 30 seconds while the tab is visible.

- **Never a false all-clear.** "Nothing needs you" needs a complete, current
  answer. An incomplete one counts from below ("At least two things need you"),
  and a failed check labels the old data with its time and pauses decisions.
- **Nothing moves while someone reads.** A changed list waits behind "Show 2
  new".
- **The server ranks and names.** Rows keep the server's order. Unknown work
  states are shown as unknown. See Captain requests for skipped list entries.
- **Count each item once.** Inbox rows count toward Needs You. They add no work
  to the total. A parked decision and its work count once toward the work total.
  Hide the total while either check is incomplete.
- **Shared wire fixtures.** Now tests read `attention_list.json`,
  `attention_list_mixed.json` and `captain_request_list.json` in `testdata/wire/`.
  The gate view client test reads `gate_view.json` from the same directory.

`/runs` and `/campaigns` are the two lists under "All work"
(`src/routes/all-work.tsx`). Published GitHub comments link to `/runs/...` and
`/campaigns/...`, so those paths must keep working.

## Decision screens

Parked decisions use `/decisions/:itemId` (`src/decisions/`) or link to the work.
Neither inbox kind offers controls on that route. The queue holds no forms.

| Kind                             | Answers          | Endpoint                                                   |
| -------------------------------- | ---------------- | ---------------------------------------------------------- |
| `plan_gate`                      | Approve / Reject | `POST /v0/stages/{id}/approvals`                           |
| `scope_amendment`                | Allow / Deny     | `POST /v0/runs/{run}/scope-amendments/{id}/decision`       |
| `split_verdict`, `paged_concern` | Waive / Defer    | `POST /v0/concerns/{id}/waive`, `/defer`                   |
| a suggested waive on a concern   | Accept / Reject  | `POST /v0/concerns/{id}/waive-proposal/confirm`, `/reject` |
| `acceptance_disposition`         | none             | the server refuses this answer from a browser session      |
| `attend_human_led_campaign`      | none             | no endpoint                                                |

- **`DECISION_VERBS` is the only source of answers.** Tests check that each
  screen offers exactly those, and that no control restarts, retries or
  dispatches work.
- **Confirm only a recorded answer.** `useAnswer` returns to the queue after the
  server accepts. If the connection fails, the screen says the outcome is
  unknown and offers no second answer.
- **Never call an answer unrecorded on a guess.** After a server error or a lost
  race the answer may be stored, so the screen says that it couldn't confirm it.
- **Answer only what was read.** Both plan answers send the displayed
  `plan_artifact_id`. The server checks it against the stage’s newest
  `standard_v1` plan and refuses a stale answer with `409 plan_changed`.
  The incomplete-change screen separately rechecks the queue before sending.
- **Read consequences from that artifact.** Show partial delivery and remaining
  work, architectural decisions, splits or reasons against splitting, model
  recommendations and known gaps in checking before the answers. Exclusions,
  removed paths and acceptance checks each have a disclosure with a count
  only when the list is complete. Ignore blank risks, exclusions and optional
  atomicity basis text. An unreadable deciding field blocks answers. The latest
  recorded step warnings may concern another revision. Wait for them or the read
  deadline and report gaps in warnings or model advice without blocking a readable plan.
  `src/decisions/plan-fields.test.tsx` accounts for each schema field on this
  screen, including deliberate omissions.
- **Report what the server did.** An approval that leaves the plan waiting says
  that it still needs more. A repeat submission reports the earlier answer.
- **Fail closed.** A missing id, an unreadable plan or an unknown kind gets no
  buttons. There is no single-item endpoint, so the route reads the queue and
  never calls an item missing from an incomplete list answered.
- **Agent text is only ever shown as text**, and is never sent as the person's
  reason.

## Captain requests

An agent can ask the captain a question or give the captain a task (ADR-159).
Now links a structured session request to `/requests/<repository>/<ID>`. The
repository may have more than two parts. A part equal to `.` or `..` makes the
row text only because browsers would change the path.

- **Sources.** Use the attention inbox directly, including a complete empty
  inbox. If the server omits both metadata and inbox rows, sets `page_cut` or
  reports `unavailable` (including expiry of its 250 ms read), start
  `GET /v0/captain-requests` at page one. Replace the inbox with the paged
  result. Keep the known prefix if the read fails before any usable rows.
  A complete refill clears the cut or unavailable warning.
- **Pagination.** Follow `next_cursor` even across empty pages, up to 20 pages
  of 200 entries in eight seconds or the remaining 20-second page deadline
  less 250 ms, whichever is shorter. A request repeated on a later page makes
  the check incomplete even when the cursor ends. The same holds for a
  repeated crew sequence. Keep the first occurrence. A remaining cursor,
  timeout, failed page or `escalations_truncated` also leaves a gap. Only a
  legacy server's unconfigured first page establishes an absent Desk.
- **Independent warnings.** Missing metadata on a new inbox row, unknown or
  conflicting entries and bearer envelopes preclude an all-clear. Skip unreadable
  entries. A read failure takes precedence over the skipped-entry warning.
  Keep parked decisions visible. Only parked `truncated` and `degraded` affect
  the decision check on work pages. The fixed escalation notice and closed
  count appear even on empty success and alone indicate no gap.
- **Crew references.** Show the sequence, sender role, anchor and age as text.
  Give the read and decision instructions in the [style guide](STYLE_GUIDE.md).
  The page never fetches messages or offers a ruling.
- **Read before replying.** Fetch `GET /v0/captain-requests/{id}?repository=…`
  again on the request route. Use the structured D6 fields and treat the
  command as inert text. A reply approves no work and changes no step.
- **Answers.** Send one key or Other with required text. A decision reason is
  optional. An action accepts done with an optional reason or declined with
  a required reason. Dismiss requires `moot`, `answered_elsewhere`, `duplicate`
  or `misaddressed` and a note. Trim text and limit each field to 500 characters.
  The qualified answer or dismiss POST uses session cookies, `X-CSRF-Token`
  and `X-Fishhawk-Confirmation: web_ui`.
- **Receipts.** Only success returns to Now. Keep the server's flags visible
  through a failed refresh and on closed deep links. Neither open list can
  recover earlier or external replies on a fresh load. That part of ADR-159 D3
  remains open.

Run `pnpm exec vitest run src/requests/request.test.tsx` here and
`scripts/test single -run '^TestAttention_WebUISession$' ./backend/internal/server/`
at the repository root. Both use the reply bodies in
`testdata/wire/captain_request_inbox.json`.

## Work pages

| Route                   | File                      | Answers                                                |
| ----------------------- | ------------------------- | ------------------------------------------------------ |
| `/runs/:id`             | `src/routes/work.tsx`     | How is this going, and what does it need?              |
| `/runs/:id/evidence`    | `src/routes/evidence.tsx` | What is behind the decisions? Worst news first         |
| `/runs/:id/stages/:sid` | `src/routes/stage.tsx`    | What did this step produce, and what did the agent do? |
| `/campaigns/:id`        | `src/routes/campaign.tsx` | How far is this epic, and what holds it up?            |

Shared parts live in `src/work/`. The rules they keep:

- **Published links keep working.** GitHub comments link to `/runs/:id`,
  `/runs/:id/stages/:sid`, `/runs/:id/stages/` (no stage id), `?entry=N` and
  `#audit`. An entry link redirects to `/record/runs/:id/:sequence`.
- **No answers here.** Decisions have their own screens. `Waiting` lists the ones
  that belong to a page, and says when the queue couldn't be checked in full.
- **Planning shows the newest plan for the step.** An unsupported version
  gets a notice even if an older plan is readable. A metadata-only listing
  loads that artifact by ID. The document adds steps, files, tests, rollback
  and provenance to the shared plan evidence. A different artifact on refresh
  starts a fresh read of the step’s warnings.
- **Each read fails on its own.** Only a missing run or campaign fails the page.
- **Unknown is never good news.** An unreadable merge record, an unknown state, a
  GitHub check without a result and a rules check without a recorded pass are all
  named as such. `steps.ts` never drops a step it doesn't know.
- **The newest attempt speaks for a step** (`newestStages`). Review and
  acceptance are one step, "Check", and a failure in either wins. The acceptance stage ends as `succeeded` even when
  its checks failed, so its label comes from the recorded result
  (`src/work/acceptance-result.ts`).
- **Agent logs load on request**, with failed tool calls open.
  `src/implement/transcript-bundle.ts` splits the stream and
  `transcript-event.ts` adapts one agent's format. The server sends the redacted
  log only (`GET /v0/stages/{id}/trace`).
- **A campaign's `operator_agent` replaces** each run's agent limits. It is never
  merged with them, and the page says so.

## Repository (#6526)

Three pages, each with its own address. Every read has its own loading and
error state, so one failure never blanks a page, and a missing figure says
"Unknown" or "Not recorded", never zero.

| Address                       | Route            | What it is for                                                                     |
| ----------------------------- | ---------------- | ---------------------------------------------------------------------------------- |
| `/repos/:owner/:name`         | `repository.tsx` | who is captain, what agents may do alone, results, the rules                       |
| `/repos/:owner/:name/command` | `command.tsx`    | offer, accept, withdraw, step down, take command                                   |
| `/repos/:owner/:name/limits`  | `limits.tsx`     | confirm agent limits or ask for stricter ones; `?workflow=` picks one kind of work |

Old links keep working: `?tab=record` goes to `/record?repo=owner/name` and
`?tab=bridge` to the command page, with other parameters and the hash kept.

- **Results** ask for `weeks=2`: the server counts whole weeks from Monday
  (UTC), so one week would be empty every Monday. The heading states the start
  that the server reports. `truncated: true` shows a warning and "At least".
- **Rules** come from the newest run's cached spec. The page warns on
  `schema_supported: false` or `spec_valid: false`. The API reports no approvers
  for version 2 rules, so the page says that instead of implying there are none.
- **One wire fixture per endpoint.** `repository.test.tsx` serves the backend's
  goldens `testdata/wire/repodash_*.json` through the real client, so a renamed
  field fails a test. Do not write a second copy by hand.

**The server decides authority.** `GET /v0/auth/me` has no sign-in provider and
a captain is `github:octo` or `gitlab:octo`, so the page can't know whether the
viewer is captain. The record's state decides which answers are offered;
"(you)" is only a hint. `src/repository/refusals.ts` has a sentence for each
refusal code, and an unknown code shows the server's own message.

**Unread is never confirmed.** `src/repository/confirmation.ts` checks the
view's `confirmation` block before any verdict: when it is absent or carries
`unavailable`, its workflow list is empty exactly as if all were confirmed. A
501 `delegation_confirm_unconfigured`, or no captain, removes both answers and
says why. A part of the handover summary that failed or is missing says
"Unknown", and only a part that was read says "None".

**A confirmation names what was on the screen.** It sends that workflow's own
`content_hash`, never the hash of the whole view, which the server recomputes
and refuses. After a 409 `delegation_hash_stale` the page reads the limits
again, so the next confirmation covers the new ones.

**Limits only go down here.** The form offers levels below the current one, and
nothing when the level is `low` or not set. The answer files one issue and
changes nothing in force, and the page says so. If the issue was filed but not
recorded (`details.filed_ref`), the form closes so nobody files a second one.

Types are mirrored by hand in `src/api/captain.ts`; change both sides together.

## The record (E40.24 / #6525)

| Route                           | Shows                                                  |
| ------------------------------- | ------------------------------------------------------ |
| `/record`                       | Entries as sentences, by day, with the tampering check |
| `/record/runs/:runId/:sequence` | One entry: facts, hashes and raw JSON                  |
| `/record/entries/:sequence`     | An entry without a run. Needs `?category=`             |
| `/record/export`                | Downloads                                              |

`/record` reads `?show=` (a filter), `?category=` (one audit category, for old
links) and `?repo=owner/name`. `/audit` redirects to it with its query. Build
links with `src/record/paths.ts`.

- **It opens on the main events.** Routine entries and categories without wording
  are left out, the page says so, and "Everything" shows them. A known failure is
  never left out.
- **Sentences claim only what the payload says.** `sentences.ts` maps a category
  and payload to fixed words, counts and short identifiers. An unreadable payload
  gives a shorter sentence. A category without wording gets a generic sentence
  and is never dropped. Free text comes from `entryReason`, with whose words it
  is, and is always rendered as text.
- **Who acted** follows `isAgentSubject` in `backend/internal/server/actor.go`: an
  agent's subject is an agent even where the entry recorded `user`.
- **The feed has no gaps.** The API takes one category at a time and no
  repository, so `feed.ts` reads one list per category and merges them, and looks
  up each run's repository. It shows an entry only when every list has been read
  back to that time. One press reads a bounded amount, then the page says how far
  back it looked. Entries whose repository can't be read are counted in a notice.
- **An entry without a run** has no read of its own, so its page looks through
  the newest 5,000 entries of its category.

**Tampering check** (`integrity-check.tsx`). It runs when asked, over
`GET /v0/audit/export`, 25 pieces of work at a time, through the pure
`src/repo/chain-verification.ts`. It checks each chain's first entry, links and
order, and whether a signing key covers the export time. It does **not** recompute
entry hashes, because that needs a byte-exact copy of Go's JSON encoding and code
served by the backend proves nothing about the backend (ADR-008). It can't verify
signatures, because the export holds no trace bundles (ADR-054). So the page never
says the record is intact, and points to `fishhawk-verify` for proof.

It fails closed: a body that isn't Export v1 counts as not checked, a failed read
says nothing is known, a check of no entries isn't a pass, and only the exact
header `X-Fishhawk-Export-Complete: true` counts as everything. Expired keys are
reported apart from broken links, because keys last 30 minutes.

**Export** offers the full record, a CSV, and the agent-changes report as Markdown
or JSON. Each file holds up to 50 pieces of work. The page says when more match
and downloads the next part. A 403 names the missing permission.

## Evidence data layer (E40.4 / #1715)

`src/run-narrative/` holds the data layer behind the evidence page. It adds NO backend surface: every section reads an endpoint that
already ships. `narrative.ts` is pure (no fetch, no React) — every decoder
takes an `unknown` payload and returns null on a shape it cannot read, never
throwing. `use-run-narrative.ts` is the composed loader.

| Section           | Reads                                                                                                            | Derivation                                                                    |
| ----------------- | ---------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------- |
| plan              | `listRunStages` → newest `plan` stage → `listStageArtifacts` → `getArtifact`                                     | `derivePlan` (standard_v1 only)                                               |
| advisory verdicts | audit `plan_reviewed` + `implement_reviewed`; `getRunGateView`                                                   | `decodeReviewVerdicts` → `joinConcernLifecycle`                               |
| diff summary      | plan `scope.files`; newest decodable audit `policy_evaluated`                                                    | `deriveScopeDivergence`                                                       |
| acceptance        | newest audit `acceptance_outcome_recorded` → `getArtifact(artifact_id)`; plan `verification.acceptance_criteria` | `latestAcceptanceOutcome`, `decodeAcceptanceArtifact`, `deriveAcceptanceRows` |
| approvals         | audit `approval_submitted`                                                                                       | `deriveApprovals`                                                             |
| merge             | audit `pr_merged`, `merge_verdict_recorded`, `merge_observation_recorded`, `pr_closed_without_merge`             | `deriveMerge` (+ `unavailable[]`)                                             |

- **Degrade one section, never the page.** Every read runs under
  `Promise.allSettled`; a rejected, unconfigured (503 `gate_view_unconfigured`)
  or undecodable read becomes a `DegradeNote {section, kind, read, message}`
  on the ONE section that depends on it (`kind`: `read_failed` / `absent` /
  `unreadable` / `incomplete`). `SectionState.model === null` means the whole
  section is unavailable; a non-null model with notes is a partial degrade
  (e.g. acceptance keeps the recorded verdict + tallies when the artifact
  read fails; verdicts keep every concern labelled `unavailable` when the
  gate view fails). The only page-level failure is `getRun`.
- **Unavailable merge evidence is INDETERMINATE, not "Not merged".** The
  merge section survives a partial read failure (`readable > 0`), but the
  failed read could itself hold the merge event — so
  `MergeSectionModel.unavailable[]` names every merge category whose read
  rejected, and the page says the merge is unknown whenever no
  terminal outcome was decoded and that list is non-empty. A terminal
  outcome (`pr_merged` / `merge_observation_recorded` /
  `pr_closed_without_merge`) is positive evidence and still stands on its
  own. A recorded merge verdict alone is not an observed merge.
- **Bounded reads.** One `listRunAudit` per category with the `category`
  filter and `limit=500`, paginating until `next_cursor` is null or
  `AUDIT_MAX_PAGES` (10), which records an `incomplete` note.
- **Staged scope comes from `policy_evaluated`, not the PR artifact.** The
  `pull_request` artifact carries only `files_changed_count`; the real
  changed-file list is `EvaluationPayload.diff[]`. A rename (`status: "R"`)
  stages its `old_path` too, because standard_v1 has no rename operation —
  a planned rename is declared as delete-old + create-new, and without the
  fold the deleted half reads as a false "declared, not staged" divergence.
- **Per-criterion acceptance rows come from the acceptance ARTIFACT.**
  `acceptance_outcome_recorded` carries only `artifact_id` / `content_hash`,
  the verdict and the tallies. The row inventory is the PLAN's
  `verification.acceptance_criteria`: every plan criterion gets a row, and one
  the artifact did not record renders `pending`; an artifact criterion the
  plan does not declare is appended with `inPlan: false`. The acceptance
  stage is found by the outcome entry's `stage_id`, not `stage.type`
  (`StageType` deliberately stays the OpenAPI enum, which lacks `acceptance`).
- **One decoding contract for acceptance criteria** (`src/api/acceptance.ts`):
  `normalizeAcceptanceCriteria` folds the historical object-keyed-by-id
  variant into the flat array BEFORE `isAcceptanceArtifact` decides, so the
  guard rejects only content neither shape decodes. Read bodies through
  `decodeAcceptanceArtifact`, which returns the normalized array.
- **Concern lifecycle join.** Reviewer verdict payloads carry no concern id,
  so `joinConcernLifecycle` matches open rows on (stage_kind, reviewer_model,
  origin_review_sequence, category, note) and settled rows — which carry no
  origin sequence — on the same key minus the sequence, each row joining at
  most once. An unjoined concern is `unmatched`, never dropped.
- **External hrefs are scheme-allowlisted.** A url decoded from untrusted
  agent output — the plan artifact's `ticket_reference.url`, a `pr_url` off
  an audit payload — passes through `safeExternalHref`, which renders only
  absolute `http:`/`https:` urls as links (React escapes link TEXT but not a
  link's SCHEME, so a `javascript:` value would otherwise be a clickable
  script link). Anything else renders as inert text, so the operator still
  sees the recorded value.

## Post-sign-in redirect intent

`<RequireAuth>` (`src/auth/require-auth.tsx`) captures
`location.pathname + location.search` and forwards it to `/login` as
`?next=…` when an unauthenticated visitor hits a deep link. The Login
route (`src/routes/login.tsx`) reads `next` and appends it to
`/v0/auth/github/login?next=…`. `safeNext` (`src/auth/safe-next.ts`) drops
anything that isn't a path on this site first, and also guards the redirect
for someone who is already signed in.

The backend stashes the value in a short-lived `fishhawk_oauth_next`
cookie at login (`server.handleGitHubLogin`) — only after
`isSafeRelativeRedirect` passes, dropping anything that looks like an
absolute URL, scheme-relative URL, or `/\…` Windows-path fragment. The
callback (`server.handleGitHubCallback`) reads the cookie, re-validates
(defense in depth), uses it as the redirect target, and clears the
cookie. Tampered or malformed values fall back to the
operator-configured default. Constants in
`backend/internal/auth/auth.go`.

## See also

- `docs/MVP_SPEC.md` §5.1.3 (Web UI scope)
- [`STYLE_GUIDE.md`](STYLE_GUIDE.md) (color, type, components, states, wording)
- `docs/BRAND_FOUNDATIONS.md` §6 (UI principles: restraint,
  audit log as a first-class surface)
- `docs/api/v0.openapi.yaml` (the REST contract this UI consumes)
