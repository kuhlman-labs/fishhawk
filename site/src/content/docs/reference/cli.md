---
title: CLI
description: The fishhawk command surface, generated from the command inventory bound to the executable.
---

`fishhawk` is the command-line interface to a Fishhawk backend. The command
groups today:

| Command | What |
|---|---|
| `init` | Scaffold `.fishhawk/workflows.yaml` from an autonomy preset. |
| `validate` | Validate a workflow document against its declared major. |
| `migrate-spec` | Translate a v1 document to v2 with an eligibility report. |
| `run` | Open and drive runs. |
| `plan` | Read a run's plan. |
| `audit` | Query the audit log. |
| `inbox` | List captain requests and escalation references, answer requests or dismiss them. |
| `export` | Export an audit chain for offline verification. |
| `token` | Mint and store a backend credential. |
| `doctor` | Diagnose a local setup. |

`fishhawk <command> --help` is authoritative for flags. The component README is
[`cli/README.md`](https://github.com/kuhlman-labs/fishhawk/blob/main/cli/README.md).

## Generated command reference

<!-- BEGIN GENERATED cli -->

_Generated from the canonical sources by `scripts/gen-site-reference`; do not edit between the markers. Description-only edits to a source are not diffed — the delta tables below compare shape (type, requiredness, enum members, default)._

> **See also:** [Driving a run](/fishhawk/operating/driving-a-run/) — the operator loop these reference surfaces serve. This page is the field reference, not a restatement of that guide.

## Commands

Every command below is rendered from the `cli/internal/cmdinfo` inventory, which `TestCLIFlagsMatchExecutableSurface` binds to the live `flag.FlagSet` of each command in both directions — so a flag cannot appear here that the binary does not register, nor a registered flag be omitted. `fishhawk <command> --help` prints the same flags with their defaults.

### Overview

Show decisions, work to check, stalled work, progress and recent merges.

Flags: `--backend-url`, `--token`, `--timeout`, `--short`, `--json`, `--watch`, `--repo`

Bare `fishhawk` used to print usage on stderr and exit 2. It now reads the
network and writes an overview to stdout, which may include sensitive titles.
Use `fishhawk help` or `fishhawk --help` for offline help. The overview never
prompts. It uses the usual token flag, environment, stored sign-in or anonymous
development access.

Each check reads decisions and work concurrently. The root `--timeout` defaults
to 10s. Named commands using the common flags default to 60s. A stored sign-in
refresh can take a separate 30s first, for up to about 40s of network wait by
default. A positive `--timeout` changes only the concurrent reads.

`fishhawk --repo acme/app` filters both lists and recent merges by exact,
case-sensitive repository name. Without it you see all visible repositories,
regardless of Git origin. The server limits each read globally to 500 attention
entries and 200 work entries. Filtering happens afterward. A cut, damaged row,
missing source or escalation that cannot be assigned under the filter can
leave a partial answer even for an empty repository.

The first line counts decisions, including crew escalations, separately from
work **to check**. Only an exact repository and run ID match removes work from
that second group. For split work, a child decision and a parent waiting for a
person can describe the same wait. Never add those counts. Failed, quiet and
unknown work each have a count. Moving includes starting. Waiting and work
that has yet to start are separate. Shipped counts merges in the past 24 hours.

Captain requests show the kind, repository, ID, wait from `raised_at` and any
positive `open_blocks` count. Read the full request with `fishhawk inbox`.
Clarifications show the quoted run title and “the planner has questions”.
Request text, questions, suggested answers and crew prose stay out of every
format. A damaged request gets a placeholder and contributes no confirmed need.

A partial answer keeps readable rows, marks counts as known so far and gives
a remedy on stdout. Check `FISHHAWK_BACKEND_URL` or start `fishhawkd` if
unreachable. Retry a timeout with a longer `--timeout`. For a rejected sign-in,
use `fishhawk token login`. A cut or unavailable inbox can be checked with
`fishhawk inbox`. An unreported captain inbox keeps returning 3 on every check
until visibility changes. Use a captain sign-in with `read:audit` or ask an
administrator to enable the inbox.

`fishhawk --short` prints one line, for example
`Nothing needs you. Seven pieces of work are moving. Checked 14:05.`
Text times use local HH:MM with the date on other days.
`fishhawk --json` prints one object per line. Choose one of these formats
or omit both for the full text.

| JSON field | Meaning |
|---|---|
| `complete`, `summary` | Boolean result and the short line as a string. |
| `checked_at`, `last_complete_at` | RFC3339 observation time and last complete check in this process, or null before success. |
| `repo`, `next` | Repository filter and suggested read command, each a string or null. |
| `gaps` | Array of objects with `source`, `reason` and `remedy` strings, for example `captain_inbox` with `not_reported`. |
| `needs_you`, `to_check`, `not_moving` | Ordered arrays of known rows with labels, available identifiers and times. Empty arrays can accompany gaps. A request can have `"label":"DECISION"`, `"repo":"acme/app"`, `"id":"D7"`, RFC3339 `since`, a positive integer `open_blocks` and `"pointer":"fishhawk inbox"`. Crew ages use integer `age_seconds`. |
| Row `title` | External issue and run titles are not checked by Fishhawk. This string removes controls, format characters and line and paragraph separators. Text quotes it on one line and escapes quotes and backslashes. Titles never supply command arguments. |
| `moving`, `waiting` | Objects or null when unread. Moving has integer `total`, `starting` and a `steps` map of counts. Waiting counts `waiting` and `not_started`. |
| `shipped_24h` | Integer count or null when unread. |

`fishhawk --watch` checks immediately and waits 30s after each result, including
partial answers. It appends blocks separated by a blank line, or one short or
JSON line per check. It resolves credentials each time and never replays old
rows. SIGINT or SIGTERM during reads or the wait returns the last emitted
status, initially 3. Normal signal handling applies during refresh and output.
Ctrl-C there usually gives shell status 130. A closed pipe can end with SIGPIPE.

Root exit codes

- `0` complete, even with decisions or stalled work
- `1` output failure
- `2` usage error
- `3` incomplete answer

For `fishhawk run watch` only, `3` means `amendment_pending` and `4` means timeout.

### Named commands

| Command | Arguments | Synopsis |
|---|---|---|
| `fishhawk run start` | — | Trigger a workflow run. |
| `fishhawk run status` | `<run-id>` | Show a run's current state. |
| `fishhawk run list` | — | List runs with optional filters. |
| `fishhawk run cancel` | `<run-id>` | Cancel an in-flight run. |
| `fishhawk run open` | `<run-id>` | Open a run's detail page in the browser. |
| `fishhawk run retry` | `<stage-id>` | Retry a failed stage or reopen an eligible acceptance stage. |
| `fishhawk run watch` | `<run-id>` | Block until a stage settles. |
| `fishhawk plan approve` | `<run-id>` | Approve the plan stage on a run. |
| `fishhawk plan reject` | `<run-id>` | Reject the plan stage on a run (category-D failure). |
| `fishhawk plan revise` | `<run-id>` | Force a constrained replan pass. |
| `fishhawk token login` | — | Use device login (add --adr-ratify for a separate adr:ratify credential) or --oauth for the OAuth 2.1 browser flow. |
| `fishhawk token list` | — | List ordinary local credentials by backend URL. Dedicated ADR credentials are excluded. |
| `fishhawk deploy status` | `<run-id>` | Show the deploy stage state and the deployment artifact. |
| `fishhawk deploy approve` | `<run-id>` | Approve the deploy stage's pre-execution gate (needs write:deploy). |
| `fishhawk deploy reject` | `<run-id>` | Reject the deploy stage's pre-execution gate (category-D failure). |
| `fishhawk deploy rollback` | `<run-id>` | Roll back a settled deploy (re-dispatches the rollback path). |
| `fishhawk release preview` | — | Render release notes for a ref range without persisting. |
| `fishhawk release prepare` | — | Persist rendered release notes as a release_notes artifact. |
| `fishhawk release cut` | — | Record the operator's ratified release version (no git tag push). |
| `fishhawk release publish` | — | Write the notes to the GitHub Release body + asset. |
| `fishhawk campaign start` | — | Create a campaign from an epic ref. |
| `fishhawk campaign status` | `<campaign-id>` | Show a campaign's rollup status and next action. |
| `fishhawk campaign list` | — | List campaigns with optional filters. |
| `fishhawk campaign resume` | `<campaign-id>` | Resume a paused campaign (hand back to the auto-driver). |
| `fishhawk audit list` | `<run-id>` | List audit entries for a run. |
| `fishhawk audit tail` | `<run-id>` | Follow the audit log of a run in real time. |
| `fishhawk inbox` | — | List captain requests and escalation references. |
| `fishhawk inbox answer` | `<ID> <choice>` | Answer a decision or report an action done or declined. |
| `fishhawk inbox dismiss` | `<ID>` | Dismiss a captain request with a reason and optional note. |
| `fishhawk init` | — | Scaffold a repo for Fishhawk (spec, charter skeleton, governance config, agent docs, MCP registration, preflight). |
| `fishhawk validate` | `[path]` | Validate a workflow spec file locally. |
| `fishhawk migrate-spec` | `[path]` | Migrate a workflow-v1 spec to workflow-v2 with an approval-eligibility report. |
| `fishhawk runner start` | — | Spawn the fishhawk-runner locally against an already-minted run. |
| `fishhawk doctor` | — | Run local-loop install checks. |
| `fishhawk file-issue` | — | File a work item (issue/bug/chore/adr) via repo conventions. |
| `fishhawk diagnose` | `<run-id>` | Show a run's product-facts diagnostic bundle. |
| `fishhawk report-issue` | `<run-id>` | File an upstream Fishhawk product bug/feature with a redacted, deduped bundle. |
| `fishhawk approve-review-gate` | `<run-id>` | Approve a human-executor review gate with a forge-check attestation (human credential only). |
| `fishhawk export` | — | Assemble a complete compliance export (JSON or --csv) for external verification. |

### Flags per command

#### `fishhawk run start`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--workflow`, `--workflow-sha`, `--trigger-ref`, `--runner-kind`, `--working-dir`, `--spec-file`, `--issue`, `--forge`, `--override-budget`, `--upstream-run-id`, `--applies-to-override`, `--applies-to-override-reason`

#### `fishhawk run status`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk run list`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--workflow`, `--state`, `--limit`, `--cursor`

#### `fishhawk run cancel`

Flags: `--backend-url`, `--token`, `--timeout`

#### `fishhawk run open`

Flags: `--backend-url`, `--token`, `--timeout`, `--print-url`

#### `fishhawk run retry`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk run watch`

Flags: `--backend-url`, `--token`, `--timeout`, `--stage`, `--until`, `--poll`, `--max-duration`

#### `fishhawk plan approve`

Flags: `--backend-url`, `--token`, `--timeout`, `--plan-artifact-id`, `--reason`, `--output`, `--o`

#### `fishhawk plan reject`

Flags: `--backend-url`, `--token`, `--timeout`, `--plan-artifact-id`, `--reason`, `--output`, `--o`

#### `fishhawk plan revise`

Flags: `--backend-url`, `--token`, `--timeout`, `--constraint`, `--force`, `--output`, `--o`

#### `fishhawk token login`

Flags: `--backend-url`, `--token`, `--timeout`, `--provider`, `--client-id`, `--adr-ratify`, `--oauth`, `--oauth-client-id`

#### `fishhawk token list`

Flags: none.

#### `fishhawk deploy status`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk deploy approve`

Flags: `--backend-url`, `--token`, `--timeout`, `--reason`, `--environment`, `--override-freeze`, `--output`, `--o`

#### `fishhawk deploy reject`

Flags: `--backend-url`, `--token`, `--timeout`, `--reason`, `--output`, `--o`

#### `fishhawk deploy rollback`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk release preview`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--from`, `--to`, `--output`, `--o`

#### `fishhawk release prepare`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--from`, `--to`, `--stage-id`, `--output`, `--o`

#### `fishhawk release cut`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--run-id`, `--artifact-id`, `--version`, `--stage-id`, `--bump-level`, `--output`, `--o`

#### `fishhawk release publish`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--tag`, `--run-id`, `--artifact-id`, `--stage-id`, `--output`, `--o`

#### `fishhawk campaign start`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--epic`, `--pause-policy`, `--operator-agent`, `--output`, `--o`

#### `fishhawk campaign status`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk campaign list`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--state`, `--limit`, `--cursor`

#### `fishhawk campaign resume`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk audit list`

Flags: `--backend-url`, `--token`, `--timeout`, `--category`, `--stage`, `--limit`, `--cursor`, `--output`, `--o`

#### `fishhawk audit tail`

Flags: `--backend-url`, `--token`, `--timeout`, `--interval`, `--output`, `--o`, `--max-polls`

#### `fishhawk inbox`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--state`

#### `fishhawk inbox answer`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--text`, `--reason`, `--yes`

#### `fishhawk inbox dismiss`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--reason`, `--note`, `--yes`

#### `fishhawk init`

Flags: `--backend-url`, `--token`, `--timeout`, `--preset`, `--shape`, `--working-dir`, `--budget-usd`, `--single-reviewer`, `--human-gates`, `--force`, `--repo`, `--project-number`, `--project-owner`, `--gitlab-project`, `--skip-mcp-register`

#### `fishhawk validate`

Flags: `--emit-resolved`

#### `fishhawk migrate-spec`

Flags: `--out`, `--in-place`, `--report-only`

#### `fishhawk runner start`

Flags: `--backend-url`, `--token`, `--timeout`, `--run-id`, `--stage-id`, `--workflow`, `--stage`, `--working-dir`, `--github-repo`, `--forge`, `--gitlab-base-url`, `--base-branch`, `--no-pr`, `--runner-binary`

#### `fishhawk doctor`

Flags: `--backend-url`, `--token`, `--timeout`, `--runner-binary`, `--working-dir`, `--repo`, `--spec-only`, `--run-verify-command`, `--skip-verify-command`, `--verify-timeout`

#### `fishhawk file-issue`

Flags: `--backend-url`, `--token`, `--timeout`, `--repo`, `--type`, `--summary`, `--body`, `--complexity`, `--status`, `--parent-epic`, `--run-id`, `--label`, `--supersedes`, `--companion-to`, `--evidence-run`, `--output`, `--o`

#### `fishhawk diagnose`

Flags: `--backend-url`, `--token`, `--timeout`, `--output`, `--o`

#### `fishhawk report-issue`

Flags: `--backend-url`, `--token`, `--timeout`, `--kind`, `--description`, `--include-free-text`, `--output`, `--o`

#### `fishhawk approve-review-gate`

Flags: `--backend-url`, `--token`, `--timeout`, `--attest`, `--output`, `--o`

#### `fishhawk export`

Flags: `--backend-url`, `--token`, `--timeout`, `--from`, `--to`, `--repo`, `--run`, `--limit`, `--csv`, `--out`

<!-- END GENERATED cli -->
