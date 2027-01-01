---
title: Workflow spec
description: .fishhawk/workflows.yaml — the live major, and what an author of a frozen-major document needs to know.
---

`.fishhawk/workflows.yaml` declares the workflows for the repository it sits in.
This page covers all three live majors on purpose: `workflow-v0`, `workflow-v1`
and `workflow-v2` are simultaneously supported off a single `main`, so a
per-major page set would be three pages describing one product. The [support
table](/fishhawk/reference/#workflow-spec-major-support) is the status of each;
[versioning](/fishhawk/reference/versioning/) records why it is laid out this
way.

**Write new specs at `workflow-v2`.** The rest of this page describes v2 unless
it says otherwise; the [frozen majors](#the-frozen-majors-v0-and-v1) section
below is what a `0.x` or `1.x` author needs.

## The shape of a document

```yaml
version: "2"            # required — the single token "2"

defaults:               # optional — file-level executor / reviewers / budget
  executor: {...}

workflows:              # required — at least one
  feature_change:
    description: Default workflow for feature work.
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
        gates:
          - type: approval
            approvals:
              count: 1
              not: [author, agent]
```

`version` is required and decides which schema validates the document. At v2 it
is the bare token `"2"`: **v2 has no minor chain.** v0 carried an additive
`0.3`–`0.7` chain and v1 a `1.0`–`1.6` chain, and both gated field acceptance on
the declared minor. At v2 a field is accepted because the schema declares it.

## What a stage declares

| Key | What |
|---|---|
| `id`, `type` | The stage's name and kind (`plan`, `implement`, `review`, …). |
| `executor` | `agent:` (`claude-code`, `codex`, or `antigravity`) for an agent stage, `human: true` for a human one. An agent executor may pin `model:`, `agent_version:`, and `reasoning_effort:` (`low`, `medium`, `high`, `xhigh`, `max` — passed to Claude Code and Antigravity as `--effort`, to Codex as `model_reasoning_effort`; absent leaves the agent on its own default). `verify:` names the test command run before the pull request opens. A `deploy` stage instead declares `delegate:` — a GitHub Actions workflow or a webhook `url`; a webhook may name a `secret_env` (an environment variable fishhawkd reads at dispatch, placed in a `secret_header` or a `secret_field`) so the credential is never in the file. |
| `inputs` | A `github_issue`, or an `artifact` `from_stage:` an earlier stage. |
| `produces` | The artifact this stage must emit — `plan`, `pull_request`, … |
| `constraints` | Rules checked against the real diff. See [constraint](/fishhawk/concepts/constraint/). |
| `gates` | Approvals that must be satisfied before the run advances. |
| `reviewers` | Advisory or gating review, by agents and/or humans. |
| `budget` | Token and runtime limits, advisory or enforced. |

## v2-only grammar

Three things exist only at v2, and are the reason to prefer it:

- **Same-document reuse.** File-level and workflow-level `defaults`, plus
  workflow `extends`, resolved before schema validation — so a stage can inherit
  its executor rather than repeating it.
- **Shape normalization.** `constraints` as an object, `auto_advance`, and the
  `needs:` shorthand, rewritten at parse time into the older representation.
  Nothing downstream changed; the document just reads better.
- **Autonomy grammar.** An `autonomy:` tier shorthand plus a per-action-class
  matrix (`report` / `gated` / `auto`), which replaced v1's `operator_agent`
  block.

v2 also *removes* several v0/v1 back-compat forms. Each removed or renamed form
is rejected with a message naming its replacement, so a v1 document pasted into
a v2 file fails loudly rather than silently meaning something else.

## The frozen majors: v0 and v1

If you maintain a document that declares `version: "0.x"` or `"1.x"`, this is
what applies to you:

- **It keeps working, with no action.** Both schemas stay embedded, compiled,
  routed and validated. That is pinned by a test, not by a convention.
- **Nothing rejects a new `0.x` or `1.x` document either.** It is accepted; it
  is discouraged, because the reuse, shape and autonomy grammar above exists
  only at v2 and `fishhawk init` emits v2 presets.
- **No removal date is set, and none is planned.**
- **To move, run `fishhawk migrate-spec`.** It translates an existing v1
  document and prints an approval-eligibility report rather than rewriting
  blind. The field-by-field migration path is in
  [`docs/spec/workflow-migration.md`](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/spec/workflow-migration.md).

A document declaring a major above 2 fails closed — it is not routed to the
newest schema on the assumption that newer is compatible.

## Validating

```sh
fishhawk validate ./.fishhawk/workflows.yaml
```

Validate with the CLI or the backend rather than with a bare JSON Schema
runner: a v2 document using `defaults` or `extends` needs same-document reuse
resolved before the schema sees it, and a bare validator rejects a spec the
product accepts.

## The canonical reference

Every field of every major is documented in
[`docs/spec/`](https://github.com/kuhlman-labs/fishhawk/tree/main/docs/spec),
alongside the JSON Schemas themselves. That is the source of truth; the
orientation above is hand-written; the field reference below is generated from
those schemas and drift-gated.

## Generated field reference

<!-- BEGIN GENERATED workflow-spec -->

_Generated from the canonical sources by `scripts/gen-site-reference`; do not edit between the markers. Description-only edits to a source are not diffed — the delta tables below compare shape (type, requiredness, enum members, default)._

> **See also:** [Driving a run](/fishhawk/operating/driving-a-run/) — the operator loop these reference surfaces serve. This page is the field reference, not a restatement of that guide.

## Field reference

### `workflow-v2`

The live major — write new specs here.

#### workflow-v2 — top-level fields

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `version` | string | required | enum: `2` | Spec syntax version. workflow-v2 advertises the single token "2" and has NO minor chain (unlike v0's additive 0.3…0.7 and v1's 1.0…1.6 minor chains). Declare exactly "2": the validator routes a spec to this schema when its version major is 2, and the dotted minor forms ("2.0", "2.1", …) are REJECTED by this enum. Field acceptance under v2 is by schema declaration, not by a declared minor. Old specs in the audit log remain readable forever via their historical schemas; this enum gates *new* v2 specs only. |
| `workflows` | object | required |  | Named workflows. Keys are snake_case identifiers (e.g. feature_change). At least one workflow must be defined. |
| `defaults` | object | optional |  | FILE-LEVEL reuse defaults (E52.4 / #2216): the lowest rung of the same-document resolution ladder — file defaults -> extends base -> workflow defaults -> the stage's own declaration, later winning. Applied to every stage of every workflow in this document before schema validation, so an inherited executor satisfies $defs/stage's required list with no schema relaxation. MERGE SEMANTICS: `executor` and `budget` merge KEY-WISE (the receiving side wins per key) because they carry only execution parameters; `reviewers` is taken WHOLE from exactly one rung and is NEVER blended, because it determines review AUTHORITY (ADR-027) and a supplemented `human` key would silently convert a gating stage into an advisory one. Arrays REPLACE wholesale everywhere — a governance file never accumulates an approver or reviewer its author did not write. Cross-FILE inclusion (`include:`) is deliberately out of scope (ADR-067). This block is INLINED here and on $defs/workflow rather than factored into a shared $defs entry. That was originally FORCED: the interim v1->v2 copy-fidelity allow-list capped licensed divergent paths at ~15, and a shared $def would have spent a fourth. That check and its cap are RETIRED (#2320), so the duplication is now a free CHOICE rather than a constraint — it is kept because changing it would be churn, not a fix. Either way, the two inline bodies MUST be kept in sync: an edit to one is an edit to both. |
| `test_conventions` | array of `test_convention` | optional |  | Optional per-repo test-location conventions that generalize the plan-gate test sweep (#1004) beyond the built-in Go (name.go -> name_test.go) and colocated-TypeScript defaults. Each entry maps production files matching a glob to candidate test-file path templates. Declared entries are ADDITIVE to the built-in defaults (Go + colocated TS stay covered regardless), so a repo typically declares only its Python / Ruby / parallel-tree conventions. Advisory-only and fail-open: the sweep never blocks a plan. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `review_conventions` | object | optional |  | Named repo-declared review conventions (ADR-068 / E55.2 / #2243): a map from a snake_case convention name (^[a-z][a-z0-9_]*$, the v2 identifier rule — a non-matching key is refused as an additional property, the same idiom `workflows` uses) to one entry naming a repo-relative document that a review stage SELECTS by name through its `reviewers.conventions` list. A convention is DECLARED here and never auto-discovered — no file is read because it exists at a conventional path. Every declared entry must be selected by at least one stage of the RESOLVED document (one declared and selected nowhere is refused as a control that does nothing), and every selected name must resolve to an entry here; both rules, plus the canonical repo-relative path rule, are enforced at semantic validation by the backend and `fishhawk validate`. GRAMMAR ONLY in this change: nothing renders a convention into a reviewer prompt yet — rendering and severity_cap enforcement are #2244 (E55.3) and the review-prompt wiring is #2797. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `reviewer_personas` | object | optional |  | Named reviewer personas (ADR-084 / E55.8 / #3753): a map from a snake_case persona name (^[a-z][a-z0-9_]*$, the v2 identifier rule — a non-matching key is refused as an additional property) to a persona declaring a model configuration and a remit document. A plan or implement stage ATTACHES personas by name through its `reviewers.personas` list; each attached persona runs as a SEPARATE reviewer invocation with its OWN prompt (the stage's review prompt plus the persona's remit and, for a persona declaring `decision_record`, the decision-record index and the records selected for the change), in addition to the stage's standard `reviewers.agents`, whose prompt is unchanged. A persona inherits the stage's review authority and counts toward the round's configured reviewers. A persona is DECLARED here and never auto-discovered. Every declared persona must be attached by at least one stage of the RESOLVED document OR required by at least one workflow escalation's `require.reviewers` (ADR-084 D2(c) / E55.9 / #3754) — one declared and attached nowhere is refused as a control that does nothing, and every attached name must resolve to an entry here; both rules, plus the remit path rule and the persona agent's agent_version syntax, are enforced at semantic validation by the backend and `fishhawk validate`. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `verdict_transfer` | `verdict_transfer` | optional |  | The repository's merge-candidate verdict-transfer surface (ADR-124 / #4657, amending ADR-098): ONE top-level block per repository, never one per workflow, so no workflow carries a narrower surface. It is read from the run's cached ADMISSION spec, so a pull request cannot change the surface its own transfer decision uses, and an edit applies to runs admitted after it merges. An ABSENT block refuses every transfer (`undecidable:surface_undeclared`). Only the member types and the closed member set are schema-enforced: an empty, incomplete or malformed declaration is a classification refusal, never an admission failure. Members: `$defs/verdict_transfer`. Declared by workflow-v2; accepted whenever present (v2 has no minor chain). |
| `merge_method` | string | optional | enum: `squash`, `merge`, `rebase` | The repository's forge merge method (ADR-110 portability; E93.2 / #4658): the method every merge path of a run dispatches with — inline merge_run, a delegated merge, merge-on-pass and the check-gated auto-merge stage. ONE top-level declaration per repository, never one per workflow. It is read from the run's cached ADMISSION spec, so a pull request cannot change the method its own merge uses, and an edit applies to runs admitted after it merges. ABSENT means `squash`, the product default, so a repository that declares nothing keeps today's squash merge. Declared by workflow-v2 only: v0 and v1 stay frozen, refuse the key, and always merge with squash. GitHub honours all three values per pull request, subject to the repository's own merge settings; a method those settings disallow is refused by the forge and reported as merge_method_refused. GitLab mapping: `squash` sends squash=true; `merge` sends an explicit squash=false, so a merge request author's squash selection is overridden and the project's merge-method setting decides the commit shape; `rebase` is refused BEFORE the merge-dispatch claim, because a GitLab merge request merge has no per-request merge method. |
| `forge_checks` | `forge_checks` | optional |  | Declaration only (ADR-157, #5824). No server path acts on it today, even in enforce mode. Later phases #6029, #6030 and #6031 would use only the run's cached admission spec, never a candidate checkout. This block and its #6171 additions are operator-authored tier-I repository policy requiring Captain adoption. |
| `merge_queue` | `merge_queue` | optional |  | The speculative merge-train block (ADR-150 D1, E115.1 / #5644): declares the train depth; absent means 1. The effective depth is resolved by the merge queue (ADR-150 D1, #5645). Members: `$defs/merge_queue`. |

#### workflow-v2 — definitions

##### `review_convention`

One named review convention (ADR-068 / #2243). The document is named by `path` — there is NO inline `text:` alternative (additionalProperties false), so the convention text lives in the repository under review and changes through the same review as any other file. `applies_to` narrows WHICH changes the convention attaches to; `severity_cap` bounds how strongly a reviewer may weigh a finding citing it; `required` decides whether a missing document fails the review stage.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `path` | string | required | minLength: `1` | Repo-relative, slash-separated path of the convention document, e.g. `docs/conventions/backend.md`. Semantic validation refuses an absolute path, a backslash, an empty / `.` / `..` segment, a non-canonical spelling (one path.Clean would rewrite) and a control or line-separator character — the same rule set the repo-document resolver applies when it fetches the file, which stays the authoritative check at resolution time. |
| `applies_to` | `predicate` | optional |  | Optional shared path predicate (E53.1 / #2224) deciding which changes this convention attaches to — the same object `applies_to` routing and `escalations.match` consume, NOT a bare glob list. ABSENT means the convention attaches to every review of every stage that selects it. `change_kind` is refused here (nothing produces a change kind today, so the convention could never attach). |
| `severity_cap` | string | optional | enum: `low`, `medium` | Optional ceiling on the severity a reviewer may assign to a concern that rests on this convention. ABSENT means UNCAPPED (the convention's findings carry whatever severity the reviewer assigns). `high` is deliberately not declarable: it is the top of the reviewer concern-severity ladder (high > medium > low), so a `high` cap would clamp nothing and is refused as a control that does nothing. Enforced by the review-prompt rendering in #2244 (E55.3); grammar only here. |
| `required` | boolean | optional | default: `true` | Whether the review stage FAILS when the declared document is missing at the reviewed base. Defaults to `true` (fail loudly, never review silently without the convention); `false` degrades to reviewing without it. Grammar only here: the runtime fail-loudly half is an explicit obligation on #2244 (E55.3 rendering), wired into the review prompts by #2797. |

##### `test_convention`

One test-location convention: a production file whose repo-relative path matches `match` is expected to have a test at one of `candidates`. The plan-gate test sweep (#1004) flags an existing candidate test that is absent from the plan's scope.files.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `match` | string | required | minLength: `1` | Doublestar glob (bmatcuk/doublestar/v4 semantics; `**` crosses directory separators) matched against the repo-relative production-file path, e.g. `**/*.go`, `**/*.{ts,tsx}`, `src/**/*.py`. A scoped file whose basename also matches a candidate's test-file shape is treated as a test, not a production file. |
| `candidates` | array of string | required | minItems: `1` | Candidate test-file path templates for a matched production file. Template variables: `{dir}` (the production file's directory), `{name}` (basename without its final extension), `{ext}` (final extension without the leading dot), `{relpath}` (full repo-relative path without its final extension). Examples: `{dir}/{name}_test.go`, `tests/test_{name}.py`, `spec/{relpath}_spec.rb`. The sweep reports a candidate that exists on the base ref but is missing from scope.files. |

##### `workflow`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `stages` | array of `stage` | required | minItems: `1` |  |
| `description` | string | optional |  |  |
| `applies_to` | `predicate` | optional |  | Optional routing declaration (E53.3 / #2226): the changes this workflow may be used for. It is a $defs/predicate (E53.1 / #2224) — the SAME match rule `escalations` and the review-conventions consume, deliberately not a second matcher. A workflow declaring no `applies_to` accepts any change, which is what keeps every pre-#2226 document unaffected. Enforcement is fail-closed and runs in TWO PHASES, each at the earliest point its criterion has a PRODUCER: `labels` and `trigger` are evaluated at run admission (POST /v0/runs), `paths` at the PLAN GATE against the approved plan's scope.files. `change_kind` is REJECTED inside `applies_to` by the backend and by `fishhawk validate` — no producer emits a change kind, so a workflow declaring it could never be selected, which is indistinguishable from the feature being broken; $defs/predicate itself keeps the criterion for its other consumers. `applies_to` FILTERS an operator-named workflow_id, it never selects one, so two workflows with overlapping predicates is benign rather than a coin flip. BOTH ENFORCEMENT POINTS ARE LIVE: a run whose issue labels or trigger do not satisfy the declaration is refused at POST /v0/runs, and a plan whose scope.files reaches outside a declared `paths` is refused at the plan gate. The sanctioned exception is the audited `applies_to_override` (a reason is REQUIRED), which carries forward to the plan gate from its run-scoped audit entry. See docs/spec/workflow-v2.md § 'Workflow routing (applies_to)'. |
| `schedule` | `schedule` | optional |  |  |
| `on_ci_failure` | `on_ci_failure` | optional |  |  |
| `policy` | `policy` | optional |  |  |
| `auto_advance` | boolean | optional |  | Opt-in auto-advance mode (#1023 / #996 theme 1; renamed from v0/v1's `drive` by E52.6 / #2218): when true, fishhawkd auto-advances the run's mechanical transitions (plan-approved dispatch, review-verdict settlement, fixup re-park, checks-green awaiting_merge) and records a run_auto_advanced audit entry per advance. Judgment points (gate approvals, concern routing, merge) always park. Default false preserves operator-driven advancement. Overridable per-run via POST /v0/runs `drive`. This is a SPEC-SURFACE rename only — the semantics are byte-identical to v0/v1's `drive`, which spelling v0 and v1 keep unchanged; the parser rewrites `auto_advance` to the `drive` key before the typed decode, so the Go field, the runs.drive column, the per-run API override and every read site are untouched. A v2 document declaring `drive` is rejected with a message naming `auto_advance`. |
| `budgets` | array of `periodic_budget` | optional |  | Periodic per-workflow cost ceilings (ADR-030 / #688). Each entry caps total USD spend across all runs of this workflow within a calendar period, resetting at the period boundary. Distinct from the per-stage `budget` ($defs/budget: token/runtime caps on one stage execution). Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `autonomy` | `autonomy_tier` | optional |  |  |
| `actions` | `action_matrix` | optional |  |  |
| `decomposition` | `decomposition` | optional |  |  |
| `escalations` | array of `escalation` | optional | minItems: `1` | Per-path escalation rules (E53.4 / #2227): each entry RAISES the requirements that apply to a change matching its predicate. An escalation may only ever raise — a declared value that does not exceed the workflow's baseline, or that composes to the baseline unchanged, is a VALIDATION ERROR rather than a silently accepted no-op, so an operator reading the block can trust that every entry does something. When several entries match one change the composition is the STRICTEST per dimension and therefore ORDER-INDEPENDENT (max count, sorted de-duplicated UNION of member_of as a conjunction, strictest min_permission, lowest max_autonomy) — never last-match-wins. `max_autonomy` is a CEILING on AGENT autonomy (equivalently a floor on human involvement), applied LAST over the fully resolved action matrix, after the workflow tier and after every explicit `actions` override, so an explicit `actions: {merge: {mode: auto}}` cannot re-widen past it. NOT inherited through `extends` (which folds stages only), matching `applies_to`. See docs/spec/workflow-v2.md § 'Escalations'. |
| `gate_container` | `gate_container` | optional |  | WORKFLOW-LEVEL gate container (E51.3 / #2136): the container image every gate command of every stage of this workflow runs in, unless a stage declares its own `gate_container` (the stage block wins). Precedence: stage > workflow > the runner's FISHHAWK_GATE_IMAGE > the clone-sandbox / clone fallback. NOT inherited through `extends` (which folds stages only) and NOT a `defaults` key. See docs/spec/workflow-v2.md § 'Gate container (gate_container)'. |
| `extends` | string | optional | pattern: `^[a-z][a-z0-9_]*$` | SAME-DOCUMENT inheritance (E52.4 / #2216): names another workflow key in this document as this workflow's base. The base's resolved stages are inherited in their declared ORDER; a stage this workflow declares with a matching `id` merges onto the base stage IN THE BASE'S POSITION, and a stage with a new id is appended in declaration order (reordering is deliberately not expressible). Chains resolve transitively. An `extends` naming a workflow this document does not define, and an `extends` cycle (including a self-reference), are both rejected before schema validation with a message naming the offender. Resolution runs BEFORE schema validation, so a deriving workflow may omit `stages` entirely and still satisfy this definition's required list. Cross-FILE inclusion (`include:`) is deliberately out of scope (ADR-067). |
| `defaults` | object | optional |  | WORKFLOW-LEVEL reuse defaults (E52.4 / #2216): the rung ABOVE the extends base and BELOW this workflow's own stage declarations — file defaults -> extends base -> workflow defaults -> the stage's own declaration. A workflow-level default therefore OVERRIDES a value an inherited base stage declared explicitly, which is what makes "extend the base but swap the agent everywhere" expressible; a stage declared on THIS workflow still wins over it. Same merge semantics as the file-level block: `executor` and `budget` merge KEY-WISE, `reviewers` is taken WHOLE from exactly one rung and never blended (it determines review AUTHORITY), and arrays REPLACE wholesale. |

##### `schedule`

Optional workflow-level cadence (E79.1 / #3725): when fishhawkd's scheduler is enabled (--enable-scheduler, OFF by default) and lists this repository, it starts exactly one run of this workflow per due WINDOW, with trigger_source `scheduled`. A window is the latest cron fire time at or before the scheduler's tick, evaluated in `timezone`; the run's Idempotency-Key is `scheduled:<workflow_id>:<window start UTC RFC3339>`, so a double tick or a restart inside one window replays the existing run instead of minting a second. Only the LATEST window is ever attempted — no backfill after downtime. A scheduled run passes every admission control a POST /v0/runs does (applies_to, charter, plan-reviewer capability, blocking periodic budgets) and stops at every gate; with runner_kind local it parks at awaiting_host_dispatch until a host dispatches it. Declared BESIDE `applies_to`, not inside it: applies_to is the shared $defs/predicate (also consumed by escalations and review_conventions) and a cadence is not a match criterion. Rejected by the backend and by `fishhawk validate`, beyond this shape, when the workflow's `applies_to.trigger` does not list `scheduled` (the run would be refused at admission every window), when `cron` is malformed, when `timezone` is not a known IANA zone, or when `cron` can never fire (e.g. `0 0 30 2 *`). See docs/spec/workflow-v2.md § 'Workflow schedule'.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `cron` | string | required | minLength: `1` | Five whitespace-separated NUMERIC fields: minute (0-59), hour (0-23), day-of-month (1-31), month (1-12), day-of-week (0-7, 0 and 7 both Sunday). Each field accepts `*`, `N`, `A-B`, comma lists, `*/S` and `A-B/S`. Names (MON, JAN) and macros (@daily) are refused. Vixie semantics: when BOTH day-of-month and day-of-week are restricted, a day matches if EITHER matches. |
| `timezone` | string | optional | minLength: `1` | IANA time zone name (e.g. America/Chicago) the cron fields are evaluated in. Absent means UTC. The zone database is embedded in every binary (time/tzdata), so validation and evaluation do not depend on the host's zoneinfo. |
| `issue` | integer | optional | min: `1` | Optional anchor issue number. When set, each scheduled run is anchored to issue N (trigger_ref `issue:N` plus its issue context), exactly as an on_demand run naming that issue is; absent means the run carries no issue anchor. |

##### `decomposition`

Per-workflow decomposition controls (E24.6 / #1146). Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_parallel` | integer | optional | min: `0` | Maximum number of decomposed child runs that may dispatch concurrently for a run of this workflow. 0 = unlimited. Per-workflow override of the global FISHHAWKD_MAX_PARALLEL_CHILDREN; when > 0 it wins, otherwise the global default applies. This declares the cap; concurrency throttling that consumes it lands in E24.3 (#1143). |

##### `policy`

Per-workflow execution policy.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_stage_runtime` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Default wall-clock cap for every agent stage in the workflow. Overridable per-stage via executor.timeout. Parsed by time.ParseDuration. Resolved by spec.ResolveStageTimeout on the backend and delivered to the runner via agent_timeout_seconds on the prompt-fetch response. |

##### `on_ci_failure`

Auto-retry policy when a required CI check fails on the implement stage's PR (#276 / E16). The dispatcher fires a fresh implement workflow_dispatch up to `max_retries` times, threading the new run via `parent_run_id` (#216). Only the closed set of failing conclusions in stagecheck.DeriveState triggers a retry; `fishhawk_audit_complete` failures are explicitly excluded — retrying won't fix Fishhawk's own audit gaps.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_retries` | integer | optional | min: `0`; max: `5` | Bound on the retry chain length. 1 (the default when the field is absent) means "on CI failure, dispatch one more run, total agent-touch count 2." 0 disables auto-retries — useful for low-autonomy workflows that prefer a human re-trigger. Capped at 5 to keep runaway loops contained in v0. |

##### `stage`

One workflow stage. The `required: [id, type, executor]` list is enforced on the RESOLVED document, NOT on the raw author bytes: a stage MAY omit `executor` and inherit one from a file- or workflow-level `defaults` block or an `extends` base (E52.4 / #2216). Same-document reuse resolution runs BEFORE schema validation, so an inherited executor satisfies this required list with no schema relaxation. CONSEQUENCE for tooling: a bare `check-jsonschema --schemafile` run resolves no reuse, so it REJECTS a reuse-bearing document the product ACCEPTS — for such a document `fishhawk validate` (or the backend) is the authority, because it resolves first. Readers that must reason about resolved stages resolve reuse before checking (that is what `fishhawk doctor`'s execution-path rung does, #2340).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `id` | string | required | pattern: `^[a-z][a-z0-9_]*$` | Unique within the parent workflow. Referenced by inputs.from_stage. |
| `type` | string | required | enum: `plan`, `implement`, `review`, `deploy`, `acceptance` | Closed set, read in BOTH senses (E52.7 / #2219). The names are inherited from v0 and are RETAINED deliberately (ADR-067 §2 — do not rename), but they are GENERAL: plan is PROPOSE (emit a proposal — a code plan, or a grooming report), implement is APPLY (apply the proposed change — source edits, or tracker mutations), review is GATE (a decision point on the result). A workflow that produces no code diff at all uses these same three types; see examples/workflow-v2-backlog-grooming.yaml. deploy is the v1 delegating release stage (ADR-038 / #925): it holds no deploy logic or credentials in Fishhawk — it delegates execution to an external pipeline via a delegating executor (executor.delegate) and gates on pre-flight constraints. acceptance (ADR-049 / #1519) is a runner-hosted advisory acceptance stage: it uses an ordinary agent/human executor (never executor.delegate) and carries neither the pre-flight deploy constraints nor the deployment artifact — the validator rejects those on an acceptance stage exactly as on any non-deploy stage. Because the type names are general, POST-HOC DIFF CONSTRAINT VALIDITY BINDS TO WHAT A STAGE PRODUCES, NOT TO ITS TYPE NAME: at v2 a stage carrying one must declare the pull_request artifact. The type<->executor binding and both constraint bindings are enforced semantically by the validator. Custom stage types remain disallowed. |
| `executor` | `executor` | required |  |  |
| `inputs` | array of `input` | optional |  |  |
| `produces` | array of `produces` | optional |  |  |
| `needs` | array of string | optional | minItems: `1` | Shorthand for the common artifact-wiring case (E52.6 / #2218): each entry names an EARLIER stage in the same workflow whose default artifact this stage consumes, and expands at parse time to the equivalent `inputs` entry {artifact: <derived>, from_stage: <id>}. The artifact is derived from the REFERENCED stage's type — a `plan` stage yields the `plan` artifact and an `implement` stage yields `pull_request`. A referent of any other type (review / deploy / acceptance) has no default input artifact and is REJECTED, naming longhand `inputs:` as the way to express it. That includes a `deploy` referent even though $defs/input's artifact enum carries `deployment` (E35.1 / #1598): the deployment input is CONSUMER-bound — valid only on an acceptance stage (ADR-053) — so a default derived from the referent alone would be misleading on every other consumer, and it is declarable longhand only. `needs` MAY be combined with longhand `inputs:` on the same stage: the declared inputs come first and the derived entries follow in `needs` order, and a derived entry whose (artifact, from_stage) pair already appears verbatim among the declared inputs is dropped, so the resolved input set is identical however the author spelled it. The referent must exist and must be EARLIER in the workflow; both are enforced by the same from_stage graph-shape rules the longhand form goes through, with their existing messages. |
| `constraints` | `constraint` | optional |  |  |
| `budget` | `budget` | optional |  |  |
| `gates` | array of `gate` | optional |  |  |
| `reviewers` | `reviewers_config` | optional |  |  |
| `egress` | `stage_egress` | optional |  |  |
| `permissions` | `stage_permissions` | optional |  |  |
| `concurrency` | `stage_concurrency` | optional |  |  |
| `gate_container` | `gate_container` | optional |  | PER-STAGE gate container override (E51.3 / #2136): replaces the workflow-level `gate_container` for this stage's gate commands. Resolved by stage IDENTITY, so two stages of one type may declare different images. Under `extends`, a deriving stage that names a source (image, or dockerfile + context) REPLACES the base stage's source rather than blending with it. See docs/spec/workflow-v2.md § 'Gate container (gate_container)'. |
| `target` | `stage_target` | optional |  |  |
| `replay` | `stage_replay` | optional |  | Acceptance stages only. Advisory regression corpus settings merge by key under extends. At least one member must remain after inheritance. An empty override preserves a populated base. If the server cannot serve a declaration, its warning names the reason and the runner reports host_fallback or default for the value it uses. |

##### `stage_replay`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_scenarios` | integer | optional | min: `0` | Repository demand (ADR-161 D1), advisory (D6). Sample at most this many scenarios (0 through 9223372036854775807). A served 0 disables replay. Even a declared 0 can go unserved, in which case the runner uses FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS or the default of 25. |
| `time_cap` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Repository demand (ADR-161 D1), advisory (D6). Total replay time requested in the prompt, 1 through 9223372036854775807 ns. A declared 0s is refused because the budget must be positive. The legacy fallback FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS accepts positive whole seconds only, so host 0 selects the 600-second default. |

##### `stage_target`

The acceptance target declaration (ADR-086 decision 4 / #3796; ADR-160 D1). Valid ONLY on an acceptance stage: `fishhawk validate` and fishhawkd reject it on any other stage type with an error naming the stage's `target` key, and reject a workflow whose acceptance stages declare different targets. The block declares EXACTLY ONE of `provisioner` and `provision`; neither, or both, is refused. `provisioner` NAMES an operator-registered provisioner, resolved on the runner host from FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD / _TEARDOWN_CMD / _TIMEOUT_SECS / _READY_TIMEOUT_SECS (NAME uppercased); the reserved literal `none` declares an externally managed target (no provisioning; the target-identity gate still runs). `provision` is the spec-declared alternative: the provision and teardown argv themselves, which the runner executes only as served from the run's pinned spec, as trusted host code in the credential-stripped gate environment (ADR-160 D1/D2). A declaration takes precedence over the runner host's legacy FISHHAWK_ACCEPTANCE_PREVIEW_CMD; an absent `target` keeps that legacy behaviour. Under `extends` a deriving stage's `target` is taken WHOLE, never blended with the base stage's. Optional `stage_environment: true` opts the stage into ADR-115's per-stage environment (#4019): the runner allocates the stage its own port block and namespace, and the declared provisioner's provision and teardown commands and the acceptance agent consume FISHHAWK_STAGE_PORT_BASE / FISHHAWK_STAGE_NAMESPACE / FISHHAWK_STAGE_ID. See docs/spec/workflow-v2.md § 'Acceptance target (target)'.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `provisioner` | string | optional | pattern: `^[a-z][a-z0-9_]{0,31}$` | The provisioner NAME (lowercase letter first, then lowercase letters, digits and underscores; at most 32 characters), or the reserved `none` for an externally managed target. A name ending in `_teardown` or `_ready` is rejected: its registry variables would alias another name's (`x_teardown`'s _CMD is `x`'s _TEARDOWN_CMD; `x_ready`'s _TIMEOUT_SECS is `x`'s _READY_TIMEOUT_SECS). Mutually exclusive with `provision`. |
| `provision` | `stage_target_provision` | optional |  |  |
| `stage_environment` | boolean | optional |  | Opt the acceptance stage into ADR-115's per-stage environment (#4019). `true` declares that the declared provisioner's provision and teardown commands (a named provisioner's or `provision`'s argv) and the acceptance agent consume FISHHAWK_STAGE_PORT_BASE (the first port of a runner-allocated 10-port block), FISHHAWK_STAGE_NAMESPACE (a per-stage token for isolating databases, schemas, containers and caches) and FISHHAWK_STAGE_ID; the runner rebinds the declared target host to `<host>:<port_base>`. The validators (not this schema) additionally require a named provisioner or a `provision` block (not `none`) and exactly one egress target host `localhost:<port>` or `127.0.0.1:<port>`, and refuse a declared `{group: preview-target, scope: host}` concurrency entry, because an opted-in target is per-stage. `false` or absent keeps the fixed declared target and its ADR-094 A8 admission default: a stage whose served egress list is absent, empty or holds a host-local entry also holds `host:<host>:preview-target`. `true` exempts the stage from that default (its own lease isolates it), and no repository group replaces it (ADR-115 A3). Needs a runner that advertises the `stage-environment` capability. |

##### `stage_target_provision`

A spec-declared acceptance provisioner (ADR-160 D1), the alternative to a registered `provisioner` NAME. The runner executes `argv` (and `teardown_argv`) DIRECTLY as an argument vector: no `sh -c`, no templating (a repository that wants a shell writes ["sh", "-c", "…"] itself). Inputs reach the commands through the environment only: FISHHAWK_PREVIEW_SHA, FISHHAWK_PREVIEW_TARGET_HOST, and the FISHHAWK_STAGE_* variables of a stage opted into `stage_environment`. Both validators (not this schema) also cap the TOTAL of argv plus teardown_argv at 4096 bytes (the sum of every element's UTF-8 byte length), and require a stage declaring `provision` to resolve exactly one egress target host, refused at the stage's `target/provision`. The runner executes only argv served from the run's pinned spec, as trusted host code with the credential-stripped gate environment and no filesystem or network isolation (ADR-160 D2).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `argv` | array of string | required | minItems: `1` | REQUIRED. The provision command's argument vector: argv[0] is the program (a relative path containing a slash resolves against the dispatch checkout, an absolute path stays absolute, a bare name resolves through the runner's PATH), exec'd directly with no shell and no templating. Non-empty, and every element a non-empty string. |
| `teardown_argv` | array of string | optional | minItems: `1` | Optional. The teardown command's argument vector, under the same rules as `argv`; it runs detached from cancellation, bounded by `timeout_secs`. Absent declares no teardown; an empty list is refused. |
| `timeout_secs` | integer | optional | min: `1`; max: `86400` | Optional. The provision budget in whole seconds (1-86400), also bounding teardown. Absent keeps the runner's legacy default of 300 s. |
| `ready_timeout_secs` | integer | optional | min: `1`; max: `86400` | Optional. The readiness budget in whole seconds (1-86400): how long the runner waits for the declared target host to answer after provisioning. Absent keeps the runner's legacy default of 60 s. |

##### `gate_container`

The container a stage's gate commands (verify, diff_coverage, the auto-format absorb) run in (E51.3 / #2136; ADR-063). Exactly ONE source: a registry `image`, OR an in-repo build declared as `dockerfile` + `context` together. Declarable at workflow level and per stage; precedence is stage > workflow > the runner's FISHHAWK_GATE_IMAGE > the clone-sandbox / clone fallback. The runner applies a per-profile image policy (digest pinning, an operator allowlist, in-repo builds closed down) before anything runs; a declaration the runner cannot honour runs the fallback with a warning in local / self-hosted and is refused in hosted. The key `services` is RESERVED for daemon-dependent gates (#2137) and is rejected today by additionalProperties. See docs/spec/workflow-v2.md § 'Gate container (gate_container)'.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `image` | string | optional | minLength: `1`; maxLength: `512`; pattern: `^[A-Za-z0-9][A-Za-z0-9._/:-]*(@sha256:[a-f0-9]{64})?$` | A registry image reference, optionally digest-pinned (`ghcr.io/org/gate@sha256:<64 hex>`). The image must be PULLABLE from a registry: a local-only image belongs in `dockerfile` + `context` or the operator's FISHHAWK_GATE_IMAGE. A tag-only reference warns in local / self-hosted and is refused in hosted. Mutually exclusive with `dockerfile` / `context`. |
| `dockerfile` | string | optional | minLength: `1`; maxLength: `1024`; pattern: `^[A-Za-z0-9._][A-Za-z0-9._/-]*$` | Repository-relative path of the Dockerfile an in-repo gate image is built from: no leading `/`, no `..` segment. Requires `context`; mutually exclusive with `image`. |
| `context` | string | optional | minLength: `1`; maxLength: `1024`; pattern: `^[A-Za-z0-9._][A-Za-z0-9._/-]*$` | Repository-relative build-context directory for `dockerfile` (`.` is the repository root): no leading `/`, no `..` segment. A narrow context keeps the content-digest build cache warm. Requires `dockerfile`; mutually exclusive with `image`. |

##### `stage_concurrency`

Per-stage concurrency groups (#3964 / ADR-087; group sets ADR-094 D2/D3 / #4240; host capacity and add-only default sets ADR-094 D4/D5 and Amendments A2/A4 / #4241; acceptance's preview-target default ADR-094 A8 and ADR-115 A3 / #4650): how many stages of one group may hold a dispatch slot at once. Admission happens at the host-dispatch spawn marker; a dispatch that cannot get a slot is QUEUED (the stage stays awaiting_host_dispatch and its stage reads carry a concurrency block), never refused. DEFAULT SETS, held with no declaration: EVERY host-dispatched agent stage holds one slot of the host capacity group `host:<host>:capacity`, whose limit the host operator sets per marker request (`FISHHAWK_HOST_CAPACITY` in the dispatching MCP process, 1..64, default 3), never a spec. An implement stage also holds `local-implement:<host>` at limit 1; a merge-candidate verify-only pass also holds `local-verify:<host>` (ADR-092 D3); an acceptance stage that ADR-094 A8 classifies local (not opted into `target.stage_environment`, and its served `egress.target_hosts` list, read from the workflow's first acceptance stage, is absent, empty or holds a host-local entry such as `localhost`, a 127.0.0.0/8 literal or `host.docker.internal`) also holds the built-in `host:<host>:preview-target`, whatever its provisioner; any other acceptance stage, and a plan, agent review or any other agent stage, holds only the capacity group. No default set adds a repository group (ADR-115 A3): an acceptance stage that shares an environment declares a group covering every participant. Every declaration ADDS to the default set; none removes a default group. TWO FORMS, mutually exclusive. The single-group SHORTHAND `group`/`limit`: an omitted `group` declares the host implement group `local-implement:<host>` with the declared `limit`, resizing the implement default on an implement stage and adding it elsewhere; a named `group` is REPOSITORY-scoped (e.g. a shared deploy target) and is added at the declared `limit`, and on an implement stage `local-implement:<host>` stays in the set at limit 1. The SET form `groups` lists groups to add, each with an explicit `scope` (`host` or `repository`). A stage is admitted to its whole set ALL-OR-NOTHING: it holds a slot in every group at once or in none. Each group except the capacity group is strictly FIFO with head-of-line blocking at any limit: a later waiter is refused a group while an earlier live waiter on it belongs to a multi-group set, or while no slot remains after reserving one per earlier live waiter. The capacity group applies only the reservation rule, and there an earlier live waiter reserves a capacity slot only while it is capacity-bound, i.e. every other group of its set would admit it now (ADR-094 Amendment A4); a waiter blocked only on another group reserves nothing, and the capacity group blocks only when holders plus earlier capacity-bound reservations reach the limit (at capacity 3 with implement limit 2, two holding implements and any number of queued implements leave one capacity slot for a plan, acceptance or verify pass). Canonical group keys (ADR-094 Amendment A1): host `implement` is `local-implement:<host>`, host `verify` is `local-verify:<host>`, repository `<name>` is `spec:<owner/repo>:<name>`, any other host group is `host:<host>:<name>`. Two host names are reserved, so a `groups` entry naming either with scope `host` is refused: `verify` (`local-verify:<host>` is for server-decided merge-candidate verify passes and specialist jobs) and `capacity` (every stage already holds it, sized by the host operator; matched after trimming and lowercasing). `preview-target` is a built-in host group (`host:<host>:preview-target`), for stages sharing one host's preview target. Host-scoped groups are SHARED BY EVERY REPOSITORY on the host, so a `groups` entry with scope `host` must NOT carry `limit`: the host implement group takes the host default, and `preview-target` and any other host group take the host operator's governing limit (ADR-094 Amendment A6: the host dispatcher's declared `host_group_limits` entry, else fishhawkd's `--default-host-group-limit`, else 1). A duplicate (scope, group) pair is refused. All four rules are semantic checks in fishhawk validate and fishhawkd. When stages of one group declare different limits, the ADMITTING stage's limit governs. Honoured only for host-dispatched (runner_kind local) agent stages; inert elsewhere. Stage-level only: deliberately NOT inheritable through `defaults`. minProperties 1: an empty `concurrency: {}` is an authoring error, not a default. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `group` | string | optional | pattern: `^[a-z0-9][a-z0-9._-]{0,62}$` | Shorthand: name of a repository-scoped concurrency group (lowercase alphanumerics plus `.`, `_`, `-`; at most 63 characters, starting with an alphanumeric), ADDED to the stage type's default set; on an implement stage the host implement group stays in the set at limit 1. Absent = the host implement group `local-implement:<host>`, at `limit`. Two stages naming the same group in the same repository share its slots, across runs. Mutually exclusive with `groups`. |
| `limit` | integer | optional | min: `1`; max: `64` | Shorthand: maximum number of stages of the group holding a slot at once, 1..64. Absent = 1. With `group` omitted it sizes `local-implement:<host>`; it never sizes the host capacity group. The admitting stage's limit governs when stages of one group disagree. Mutually exclusive with `groups`. |
| `groups` | array of object | optional | minItems: `1`; maxItems: `8` | Groups the stage holds IN ADDITION to its type's default set (ADR-094 D2/D3; add-only per D5 and Amendment A2): one entry per group, the whole set admitted all-or-nothing. Mutually exclusive with the `group`/`limit` shorthand. A duplicate (scope, group) pair, a `limit` on any scope `host` entry, and a scope `host` entry naming the reserved `verify` or `capacity`, are semantic errors. |

##### `stage_permissions`

Declared per-stage permissions (E53.5 / #2228): a DECLARATION-ONLY record of the network destinations, write paths and shell posture a stage's agent is expected to use. This declaration is validated, audited and surfaced but is NOT enforced until E51 (#2133); do not rely on it as containment. `permissions.network` is a SPELLING of the stage `egress` allowance — it is normalized into the same field after decode, so an acceptance stage declaring it lands on the one enforced path exactly as `egress` does; declaring BOTH `egress` and `permissions.network` on one stage is a validation error, never a precedence rule. minProperties 1: an empty `permissions: {}` is an authoring error, not a default.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `network` | `stage_egress` | optional |  | The network destinations the stage's agent is expected to reach, as the SAME host / host:port grammar as `egress` — this is a SPELLING of `egress`, normalized into it after decode (declaring both on one stage is a validation error). This declaration is validated, audited and surfaced but is NOT enforced until E51 (#2133); do not rely on it as containment. On an ACCEPTANCE stage the resolved allowance IS enforced today by the runner's default-deny egress proxy, because it normalizes into `egress`; on any other stage type it is a declaration only. |
| `write` | array of string | optional | minItems: `1` | Doublestar globs (bmatcuk/doublestar/v4 semantics; `**` crosses `/`) naming the paths the stage's agent is expected to write, validated and matched through the SAME shared predicate as `applies_to` and `escalations` so the write dialect cannot drift. This declaration is validated, audited and surfaced but is NOT enforced until E51 (#2133); do not rely on it as containment. |
| `shell` | string | optional | enum: `none`, `restricted`, `unrestricted` | The stage's declared shell posture: `none`, `restricted` or `unrestricted`. This declaration is validated, audited and surfaced but is NOT enforced until E51 (#2133); do not rely on it as containment. |

##### `stage_egress`

Egress allowance (ADR-050 / #1532; generalized E53.5 / #2228): the declared target-instance host(s) a stage's agent is expected to reach. On an ACCEPTANCE stage the allow-list IS enforced today by the runner's default-deny egress proxy — these entries are the single customer-controlled slot, with the model API endpoint and the Fishhawk backend added by the runner and not declarable here. On any OTHER stage type the declaration is surfaced and audited but NOT enforced until E51 (#2133). At workflow-v2 an `egress` block (equivalently the `permissions.network` spelling) is valid on any agent-executor stage and rejected on a human or delegate executor; below major 2 it stays acceptance-stage-only. Keep the grammar minimal: hosts, not URLs — scheme and path are not egress-relevant.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `target_hosts` | array of string | required | minItems: `1` | The target-instance host(s) the acceptance agent validates against. Default-deny: any destination not listed here (beyond the runner-added model endpoint and Fishhawk backend) is blocked by the egress proxy. |

##### `executor`

Exactly one of agent (string), human (true), or delegate (an external pipeline). The delegate branch is the v1 delegating executor (ADR-038 / #925) and is valid ONLY on a deploy stage; agent/human are valid only on non-deploy stages. The type<->executor binding is enforced semantically by the validator.

Type: object. 

##### `input`

Type: object. 

##### `produces`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `artifact` | string | required | enum: `plan`, `pull_request`, `deployment`, `acceptance`, `grooming_report`, `upkeep_report`, `comms_report` | Closed set. plan/pull_request are inherited from v0; deployment is the v1 runtime artifact a deploy stage emits (ADR-038 / #925) capturing the delegated release outcome {environment, ref/sha, external_run_url, outcome, rollback_handle}, valid ONLY on a deploy stage; acceptance is the artifact an acceptance stage emits (ADR-049 / #1531) capturing the acceptance-evidence record {verdict, per-criterion results, content_hash refs to evidence blobs}, valid ONLY on an acceptance stage; grooming_report is the v2-only backlog-grooming proposal a PROPOSE stage emits instead of a plan (ADR-065 §3 / E54.3 #2235) capturing the rubric-cited ordering, duplicate candidates, hygiene defects, suggested depends_on edges, vision-drift flags and decomposition suggestions, valid ONLY on a `plan`-typed stage (ADR-067 §2 reads `plan` as PROPOSE) and REQUIRING schema: grooming_report_v1, and never declared alongside the plan artifact on the same stage; upkeep_report is the v2-only upkeep-scan proposal a PROPOSE stage emits instead of a plan (E79.2 / #3726), valid ONLY on a `plan`-typed stage and REQUIRING schema: upkeep_report_v1, and never declared alongside the plan or grooming_report artifact on the same stage; comms_report is the v2-only user-report-scan proposal a PROPOSE stage emits instead of a plan (E81.5 / #3775), valid ONLY on a `plan`-typed stage and REQUIRING schema: comms_report_v1, and never declared alongside the plan, grooming_report or upkeep_report artifact on the same stage. v0 and v1 are frozen majors and do not admit grooming_report, upkeep_report or comms_report. All five stage-type bindings are enforced semantically by the validator. Custom artifacts remain deferred. |
| `schema` | string | optional |  | Artifact schema version (e.g. standard_v1 for plan, grooming_report_v1 for grooming_report, upkeep_report_v1 for upkeep_report, comms_report_v1 for comms_report). REQUIRED by the validator for all four of those artifacts; MVP_SPEC §4.3 — a proposal artifact is schema-versioned for forward compatibility. |
| `persistence` | array of `persistence` | optional |  |  |

##### `persistence`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `target` | string | required | enum: `originating_issue`, `fishhawk_audit_log` |  |
| `mode` | string | required | enum: `rendered_comment`, `canonical` | rendered_comment: posted as a formatted comment on the target. canonical: stored as the authoritative copy in the audit log. |
| `update_on_change` | boolean | optional |  | Re-publish to the target if the artifact is regenerated. |

##### `constraint`

A stage's constraints, as ONE object keyed by constraint kind (E52.6 / #2218). v0 and v1 spell this as a LIST of single-kind objects, each pinned to exactly one key by maxProperties:1; v2 drops maxProperties because an object's keys are naturally unique, so one object states every kind the stage declares and the exactly-one-kind-per-entry rule is gone. minProperties:1 stays, so `constraints: {}` is rejected as a no-op. The v2 object normalizes at parse time to a ONE-ELEMENT list of the legacy representation — it denotes exactly one constraint value — so no constraint consumer changed and v0/v1 documents are never re-resolved. Two families: the post-hoc diff constraints (max_files_changed, forbidden_paths, allowed_paths, required_outcomes, diff_coverage, agent_instruction_paths) evaluated against a stage's produced diff — closed set per MVP_SPEC §4.1, valid on a non-deploy stage that ACTUALLY PRODUCES A DIFF — and the PRE-FLIGHT deploy constraints (allowed_environments, change_freeze, required_upstream; ADR-038 / #925) evaluated BEFORE a delegating deploy stage executes. ADR-038 makes the post-hoc diff constraints meaningless for a delegating deploy and the pre-flight kinds meaningless off a deploy stage; the type<->constraint binding is still enforced semantically by the validator, which reports a v2 violation at /constraints/<kind> rather than at a list index that names nothing the author wrote. AT V2 THE POST-HOC FAMILY ALSO BINDS TO THE PRODUCED-ARTIFACT SET, NOT THE STAGE TYPE NAME (E52.7 / #2219): a stage carrying one of these kinds must declare produces: [{artifact: pull_request}], because the stage types are general (plan/implement/review read as propose/apply/gate, ADR-067 §2) and a workflow on those types may produce no diff at all — a diff constraint there can never be evaluated. An ABSENT or empty produces list reads as 'produces no diff', so omitting produces does not exempt a stage. CONTRAST WITH v0/v1: there the binding stays type-keyed (valid on any non-deploy stage), because v0/v1 documents legitimately declare these constraints on a stage with no produces list; the generalization is licensed only from v2 forward. The violation names the constraint kind and both fixes: declare the artifact, or remove the constraint.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_files_changed` | integer | optional | min: `1` |  |
| `forbidden_paths` | array of string | optional | minItems: `1` | Glob patterns (gitignore-style) that the stage's diff must not touch. |
| `allowed_paths` | array of string | optional | minItems: `1` | Glob patterns; the stage's diff must touch only these paths. |
| `required_outcomes` | array of string | optional | minItems: `1` | Outcomes the stage must satisfy. `tests_added_or_updated` is filename-shape-aware (a test-named file in the diff satisfies it). `verification_reported` (ADR-059 / #1886) is substance-aware: it reads the runner's machine-verified committed-tree verify evidence and is satisfied ONLY when that gate reported `passed` — an absent signal, a failed gate, and a skipped gate each violate. Opt-in per workflow; a workflow declaring it must configure `executor.verify` or it can never be satisfied. |
| `diff_coverage` | object | optional |  | POST-HOC diff constraint (ADR-059 / #1888). Opt-in new-line coverage gate: the runner executes `command` against the stage's committed tree, reads the coverage report the command writes to `report_path`, intersects its per-line coverage with the lines this stage ADDED relative to `base_ref`, and reports the measurement as gate evidence. The BACKEND is authoritative for the verdict — it fails the stage category-B when new-line coverage is below `min_new_line_coverage`. A missing measurement is a VIOLATION, not a pass; a diff with zero new coverable lines is a vacuous PASS. Valid on an IMPLEMENT stage only: the implement runner is the layer that measures, and because an absent signal on a declared constraint is a violation, declaring it on any other stage type would be a guaranteed false failure — so the semantic validator rejects it there rather than at evaluation time. A workflow that does not declare it behaves byte-identically to today. |
| `agent_instruction_paths` | object | optional |  | POST-HOC diff constraint (E80.12 / #3942): the per-stage OPT-OUT from the built-in agent-instruction-path constraint. The built-in is ON for every implement stage at every major whether or not this key is declared: it forbids the stage's diff from writing an agent-instruction path, i.e. a file named AGENTS.md, AGENTS.override.md, CLAUDE.md, CLAUDE.local.md or GEMINI.md at any depth, or any path under a .agent, .agents, .claude, .codex, _agent or _agents directory component, all matched case-insensitively (backend/internal/agentpaths, the same definition the review sandbox skips; ADR-162 D5). This key only RELAXES it, in exactly one of two forms: `enforce: false` turns the built-in off for the stage, and `writable` exempts EXACT, case-sensitive repo-relative paths. The two forms are mutually exclusive. Valid on an implement stage only (and, like every post-hoc kind at v2, on a stage that produces pull_request); each writable entry must be a canonical repo-relative path that is itself an agent-instruction path. Those two rules are enforced by the backend's semantic validator. Declared only by workflow-v2: a v0/v1 document cannot opt out. The built-in applies only when the run's cached spec resolves. |
| `allowed_environments` | array of string | optional | minItems: `1` | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). The deploy stage may target only these environments. Distinct from the post-hoc diff constraints, which are meaningless for a delegating deploy; valid only on a deploy stage. |
| `change_freeze` | boolean | optional |  | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). When true the deploy stage is blocked while a change freeze is active. The freeze-signal source is out of scope for the spec (it belongs to the run lifecycle / runner that consume the spec); this declares the gate. Valid only on a deploy stage. |
| `required_upstream` | array of string | optional | minItems: `1` | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). Upstream conditions that must hold before the deploy stage is allowed to run. Valid only on a deploy stage. |

##### `budget`

Per-stage resource ceiling (token/runtime/cost caps on ONE stage execution; distinct from the workflow-level periodic_budget). AC-4 decision (E52.5 / #2217): limit_usd is the PRIMARY cost lever but is NOT required — a budget declaring only max_tokens, only limit_usd, only max_runtime, any combination, or nothing at all is valid. ADR-067 ratified unifying the units, not mandating a cost model, so the choice lives here in the schema text rather than in a required-field rule. Fields are DECODED ONLY in this slice: no reader of a stage budget exists in the repo, and wiring stage-budget enforcement is #2328's (E48.55) work.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_tokens` | integer | optional | min: `1` | OPTIONAL SECONDARY lever (E52.5 / #2217): a per-stage token ceiling, retained for operators who want a token cap in addition to (or instead of) the primary limit_usd USD ceiling. Not required — see this budget's own description for the AC-4 primary-not-required decision. DECLARED BUT NOT ENFORCED — see #2328: under the cache-aware four-bucket token sum (#1349) the shipped preset numbers are off by roughly two orders of magnitude, so this is calibration-pending, not enforcement-pending. limit_usd is the enforced ceiling. |
| `max_runtime` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Per-stage wall-clock cap as a Go duration string parsed by time.ParseDuration (E52.5 / #2217). This REPLACES v0/v1's bare-integer max_runtime_minutes: the v0/v1 value 15 becomes 15m, so a stage budget now spells its runtime cap in the SAME form as policy.max_stage_runtime, executor.timeout and executor.verify.timeout. The pattern is a strict SUBSET of what time.ParseDuration accepts (it also parses fractional / signed / micro-sign forms the pattern rejects), matching the convention of those three existing v2 duration fields byte-for-byte. DECLARED BUT NOT ENFORCED — see #2328: like max_tokens, the runtime cap is calibration-pending, not enforcement-pending. limit_usd is the enforced ceiling. |
| `limit_usd` | number | optional |  | The stage's PRIMARY cost ceiling in USD (E52.5 / #2217), in the same unit as the workflow-level budgets[].limit_usd. Primary but NOT required (AC-4) — see this budget's own description. ENFORCED per stage at spec major 2 and above (E48.55 / #2328): the stage's summed cost_recorded spend is compared against this ceiling on each raw trace upload; enforcement: blocking halts (cancels) the run, advisory (the default) audits only. Repeated uploads of the same bundle are deduped by content hash. |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | v0 ships advisory only; blocking arrives in v0.x with the Fishhawk-issued ephemeral key path. |

##### `periodic_budget`

A workflow-level recurring cost ceiling (ADR-030 / #688). Caps aggregate USD spend across all runs of the workflow within a calendar period. Distinct from the per-stage `budget` def, which caps token/runtime on a single stage execution.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `period` | string | required | enum: `weekly`, `monthly` | Calendar reset cadence. weekly resets at the start of the ISO week; monthly resets on the first of the month. Boundaries are timezone-aware. |
| `limit_usd` | number | required |  | Cost ceiling in USD for the period, summed from runs.cost_usd_total across the workflow's runs created within the current period. |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | advisory (default): emit a budget_alert audit entry + issue comment on warn_at and 100% crossings; never blocks. blocking: refuse a NEW run at admission once the period spend exhausts limit_usd (an operator can override with budget_override), and, while the period spend stays over, refuse the host dispatcher's later spawns of an admitted run (ADR-030 Amendment A1). Running stages finish, an override-admitted run and its decomposition children are exempt, and a hand dispatch is not gated. The dispatcher re-reads the default branch's budgets every tick, so raising limit_usd or switching to advisory there applies on its next tick; a GitLab run is evaluated against its admission spec. |
| `warn_at` | number | optional | min: `0`; max: `1` | Optional fraction in [0,1] (e.g. 0.8 for 80%) at which an advisory warning fires ahead of the 100% crossing. Absent means only the 100% threshold is surfaced. |

##### `gate`

Type: object. 

##### `autonomy_tier`

Autonomy TIER SHORTHAND (ADR-066 / E52.10 / #2222) — one word that expands to a full action matrix, replacing v0/v1's five may_* knobs. low = every action class at `mode: gated`: nothing is delegated, every judgment pages the human, and no page_human_on list is implied (there is nothing to except). medium = approve, fixup and retry at `mode: auto` under their named conditions, waive and merge gated. high = medium plus waive and merge at `mode: auto`. medium and high both expand to the same seven-event page_human_on list (gating_reviewer_reject, plan_rejection, scope_amendment, budget_override, policy_override, exception_request, requirement_arbitration). The three tiers are METHODOLOGY.md's low/medium/high and reproduce the shipped workflow-preset-<tier>.yaml delegation blocks exactly, with the v2 `gating_reviewer_reject` spelling in place of the bare `reviewer_reject` v2 removed. An explicit `actions` entry OVERRIDES the tier for THAT CLASS ONLY — unlisted classes keep the tier's value, and a class no tier names resolves to the fail-closed `mode: gated`. Declarable at workflow level (default for every gate) and on an approval gate; a gate declaring EITHER `autonomy` or `actions` supplies the WHOLE block and inherits nothing from the workflow level. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor).

Type: string. enum: `low`, `medium`, `high`

##### `action_entry`

One action class's delegation setting (ADR-066 / E52.10 / #2222). `mode` says WHO acts: `gated` — the human acts (the fail-closed default, and what an absent entry resolves to); `auto` — the operator agent may act without paging; `report` — the operator agent surfaces a PROPOSAL for the human and does NOT act. Only `auto` widens agent authority, and it is the only mode that requires a condition: `mode: auto` REQUIRES a `when` naming that class's single backend-evaluable condition, because the backend must be able to answer the predicate from run state. An auto entry with no `when`, an auto entry naming another class's condition, and an auto entry on an EXTENSION class (a class name this schema does not enumerate, which therefore has no backend-evaluable condition at all) are each REJECTED by the backend with a message naming the class and its legal condition. That per-class binding is deliberately NOT expressed as JSON Schema: the class-name set is OPEN (see action_matrix), so no keyword can bind a condition to a class that is not enumerated, and a raw check-jsonschema run therefore accepts a document the backend rejects. `mode: report` fires when the gate is LIVE and, when a `when` is declared, additionally requires that condition to be met — a bare `report` entry surfaces whenever the gate is reachable. A `when` declared on `mode: report` is subject to the SAME per-class binding as `mode: auto`: it must name that class's own condition, and a foreign or extension-class `when` is REJECTED (it would name a predicate the report arm cannot evaluate against this gate and would otherwise never surface). BACKLOG-GROOMING CLASS REGISTRY (ADR-065 / E54.4 / #2236; milestone added by E54.9 / #2309): `hygiene` is a KNOWN class bound to when: objective_reversible and is the ONLY auto-eligible grooming class; `ordering`, `dedup`, `scoping` and `milestone` are KNOWN grooming classes that carry NO condition, so `mode: auto` on any of them is REFUSED BY CONSTRUCTION by the backend, with a message naming the class and why it can never be delegated (ordering re-ranks the backlog, dedup closes items as duplicates, scoping decomposes/iceboxes/closes items, milestone scopes a release milestone against a human-supplied release definition — none of those effects is objectively reversible). That binding stays BACKEND-enforced rather than schema-enforced for the same reason the five run-driving ones do: the class-name set is OPEN, so no keyword can bind a condition to a class name, and a raw check-jsonschema run therefore accepts `scoping: {mode: auto}` where the backend rejects it.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `mode` | string | required | enum: `report`, `gated`, `auto` | report = surface a proposal, never act. gated = the human acts; this is what knob-absence meant in v0/v1 and what an unlisted class resolves to. auto = the operator agent may act, and `when` is then REQUIRED. |
| `when` | string | optional | enum: `clean_dual_approval`, `convergent_concerns`, `solo_low`, `infra_flake`, `gates_resolved_ci_green`, `objective_reversible` | The backend-evaluable condition under which the class's mode applies. Each is legal for exactly ONE class: clean_dual_approval→approve, convergent_concerns→fixup, solo_low→waive, infra_flake→retry, gates_resolved_ci_green→merge (the five v0 delegation conditions, ADR-040 / #1026), and objective_reversible→hygiene (the BACKLOG-GROOMING condition, ADR-065 / E54.4 / #2236: every mutation the grooming report proposes is an objective, reversible hygiene defect fix and none is destructive). The other backlog-grooming classes — `ordering`, `dedup`, `scoping` and `milestone` (E54.9 / #2309) — carry NO condition and so can never declare a `when`; `mode: auto` on them is unwritable. That per-class binding is enforced by the backend (which names the class and its legal condition), not here, because the class-name set is open. REQUIRED for `mode: auto`; optional for `mode: report` (absent means fire on gate-live) but, when present on `mode: report`, must name that class's own condition — a foreign or extension-class `when` on a report entry is REJECTED by the backend, same as at `mode: auto`; carries no meaning for `mode: gated`. |
| `min_severity` | string | optional | enum: `low`, `medium`, `high` | Accepted on the `fixup` class ONLY (backend-enforced — the open class-name set puts this out of schema's reach). Minimum open-concern severity that satisfies convergent_concerns when EVERY implement-review verdict is approve-class (approve / approve_with_concerns; #1964). Absent defaults to medium: a dual-approve round whose only open concern is low-severity parks for the operator instead of auto-routing a full fix-up pass. Set to low to restore route-on-any-concern. A reject verdict BYPASSES the threshold. This is v0/v1's operator_agent.route_fixup_min_severity, moved onto the class it governs. |

##### `action_matrix`

The ACTION MATRIX (ADR-066 / E52.10 / #2222) — workflow-v2's replacement for the v0/v1 `operator_agent` block, which v2 REMOVED. Every property other than the two RESERVED keys below is an ACTION CLASS mapped to an action_entry: `approve`, `fixup`, `waive`, `retry` and `merge` are the five classes the backend knows how to evaluate (they carry v0/v1's may_approve, may_route_fixup + route_fixup_min_severity, may_waive, may_retry and may_merge respectively). The class-name set is deliberately OPEN and per-workflow-type extensible (ADR-065): a workflow type may declare its own class, e.g. `promote` or `rollback`. An unknown class is SAFE BY CONSTRUCTION — it is accepted at `mode: gated` and `mode: report`, where it delegates nothing, and REJECTED at `mode: auto`, where it would need a backend-evaluable condition that does not exist. Absence is fail-closed at every level: an absent matrix, an absent class entry and `mode: gated` all mean the human acts, exactly as an absent may_* knob did. Declarable at workflow level (default for every gate) and on an approval gate; a gate declaring EITHER `autonomy` or `actions` supplies the WHOLE block — entries are NEVER merged across levels, matching the wholesale override semantics the operator_agent block had. Authority semantics (ADR-027) are unchanged: delegation changes who may act, not what gates exist. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). BACKLOG-GROOMING CLASSES (ADR-065 / E54.4 / #2236; milestone added by E54.9 / #2309) are a registered extension of this open set: `hygiene` (auto-eligible under when: objective_reversible), plus `ordering`, `dedup`, `scoping` and `milestone`, which are known but NON-DELEGABLE — accepted at `mode: gated` and `mode: report`, and REJECTED at `mode: auto` by the backend because no backend-evaluable condition exists or may be added for them. None of the five belongs to the resolved matrix's default set: an undeclared grooming class emits no entry, so an ordinary code-change workflow's delegation block is unchanged.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `page_human_on` | array of string | optional |  | RESERVED KEY (not an action class). Events that always page the human regardless of any class's mode — v0/v1's operator_agent.must_page_human, renamed onto the matrix. Closed set; an event listed here is never absorbed by a delegation. The reviewer-reject taxonomy carries exactly TWO tokens in v2: advisory_reviewer_reject (an agent reject under advisory review authority — arbitrable / auto-routed) and gating_reviewer_reject (an agent reject under gating authority — pages the human). The legacy bare reviewer_reject token, which v0/v1 accept and resolve to the gating class, is REMOVED in v2 (E52.3 / #2215): declare gating_reviewer_reject for the same effect. When the block declares no page_human_on, the `autonomy` tier's list applies (medium and high expand to the seven-event list; low expands to none). |
| `model_policy` | object | optional |  | RESERVED KEY (not an action class). Scenario-A operator-agent model-selection contract (#1421), moved here from the removed operator_agent block: declares how the operator agent picks each stage's model, spec-declared and per-repo configurable rather than left to ad-hoc per-gate overrides. Declarative only — the operator agent reads the resolved policy from the run-status delegation block and applies it through the existing per-stage model override channels (#1416), bounded by — never widening — the deployment per-adapter allow-list; this contract adds no new backend resolution code. Part of the matrix, so inherited under the SAME wholesale-override semantics as the class entries (a gate-level block replaces the workflow-level one entirely — model_policy is never merged across levels). All sub-fields optional; an absent model_policy is byte-identical to today. |

##### `approvals`

Forge-neutral approval predicate for an approval gate (E39.2 / #1707). At workflow-v2 it is the SOLE approval predicate (E52.2 / #2214): the legacy GitHub-handle `approvers` role allow-list was removed, so the gate approval branch lists `approvals` in its `required` set — an approval gate always declares exactly this block and is never a no-op. (v0 and v1 still accept both forms and enforce mutual exclusion via an inner oneOf.) `count` is REQUIRED (matching ADR-055's ratified preset default `approvals: {count: 1, not: [author, agent]}`, where count is always explicit) so an empty `approvals: {}` is a no-op and fails validation. The predicate fields carry no repo-specific @-handle, keeping the block forge-neutral; `min_permission` and `member_of` are annotated `x-intended-required` (optional now, intended to become required in a future major). Accepted whenever present under workflow-v2.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `count` | integer | required | min: `1` | REQUIRED. The number of distinct approvals that must be collected before the gate clears. Always explicit (ADR-055); an integer >= 1, so `approvals: {}` (a no-op empty predicate) is rejected. |
| `not` | array of string | optional |  | Relationships excluded from satisfying the gate. `author` bars the change's own author; `agent` bars any automated agent identity. Forge-neutral: these are relationship classes, not handles. |
| `min_permission` | string | optional | enum: `read`, `triage`, `write`, `maintain`, `admin` | Minimum forge-neutral repository permission tier an approver must hold, mirroring backend/internal/identity.Permission (the `none` tier is omitted — a min_permission of none is meaningless). Optional now; annotated x-intended-required for promotion to required in a future major. |
| `member_of` | string | optional | minLength: `1` | A forge-neutral group (org or org/team) an approver must belong to. Optional now; annotated x-intended-required for promotion to required in a future major. |
| `members` | array of string | optional |  | Explicit approver subjects as plain forge-neutral strings (plain identifiers, NOT GitHub-specific @-prefixed handles), keeping the approvals block forge-neutral. |

##### `agent_reviewer`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `provider` | string | required | enum: `anthropic`, `claudecode`, `codex`, `antigravity` | Reviewer adapter to invoke. Must be configured in the deployment (FISHHAWKD_ANTHROPIC_API_KEY / FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER / FISHHAWKD_ENABLE_CODEX_REVIEWER / FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER); a gating stage naming an unconfigured provider fails dispatch up front. |
| `model` | string | optional |  | Model identifier passed to the adapter. Empty/absent falls back to the provider's deployment-configured default model. |
| `reasoning_effort` | string | optional | enum: `low`, `medium`, `high`, `xhigh`, `max` | Reviewer reasoning-effort override (#1493; claudecode E28.5 / #3896; antigravity ADR-162 / #6098). For a codex reviewer it is one rung of the per-reviewer ladder: deployment default (FISHHAWKD_CODEX_REASONING_EFFORT, a codex-only default) < this reasoning_effort; the resolved value is passed as a `-c model_reasoning_effort=<effort>` CLI override. For an antigravity reviewer it resolves through the same two-rung ladder (FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT < this reasoning_effort) and is passed as `--effort <effort>`. For a claudecode reviewer this value alone is passed as `--effort <effort>` (no deployment-default rung; absent = today's spawn, no `--effort`). Ignored by the anthropic (API) adapter, which takes no reasoning-effort parameter. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `agent_version` | string | optional | minLength: `1` | Optional semver comparator RANGE (a space-separated AND list, e.g. ">=0.30 <0.31") of this reviewer's agent CLI versions the workflow was validated against (E32.13 / #1743; antigravity #6098). Enforced for codex and antigravity reviewers, whose CLI versions the backend probes via `--version` before dispatch: a probed version OUTSIDE the range fails the review dispatch LOUDLY; an unprobeable version degrades and proceeds. The anthropic (SDK) and claudecode adapters take no CLI version and ignore it. A RANGE, not an exact pin — the binary pin stays a host concern via FISHHAWK_CODEX_BIN / FISHHAWK_ANTIGRAVITY_BIN (#1741 / #1769); this field owns only the spec-level contract. Permanently optional; absent = no constraint. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `optional` | boolean | optional | default: `false` | Per-reviewer degradation policy (#1495). The spec is authoritative for WHICH reviewers run; the FISHHAWKD_ANTHROPIC_API_KEY / FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER / FISHHAWKD_ENABLE_CODEX_REVIEWER / FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER env flags are deployment CAPABILITY gates (is the provider available on this deployment), not policy switches. When this reviewer's provider is unavailable on this deployment, run creation NO LONGER hard-fails on the gap — the run is created and the reviewer degrades at the runtime review loop with a capability-framed *_review_skipped audit (distinct from a genuine reviewer error). false (default) means the deployment SHOULD run this reviewer: an unavailable provider surfaces LOUDLY (ERROR log + capability audit) but still does not block. true means a graceful, quiet advisory-skip when the provider is unavailable. The coarse case of NO reviewer backend configured at all on the deployment is a separate, deployment-wide misconfiguration and still hard-fails run creation irrespective of this flag. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |

##### `persona_remit`

A reviewer persona's remit document (ADR-084 / E55.8 / #3753): the repo-relative file the persona reviews against, added to the persona's OWN prompt as an injected document resolved at the run's pinned admission commit. It reuses the E55.2 review-conventions machinery INLINE rather than naming a `review_conventions` entry — the same canonical repo-relative path rule and the same `severity_cap` closed set — and deliberately carries no `required` / `applies_to`: a remit that cannot be resolved at review time degrades ONLY the persona (it does not run and records a terminal `*_review_skipped` entry with reason `persona_remit_unavailable`), never the stage, except that a persona an escalation attached, under gating review authority, fails the reviewed stage with a named reason (#3913). There is no inline `text:` alternative (additionalProperties false).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `path` | string | required | minLength: `1` | Repo-relative, slash-separated path of the remit document, e.g. `docs/review/security-remit.md`. Semantic validation (backend and `fishhawk validate`) applies the review-conventions path rule: an absolute path, a backslash, an empty / `.` / `..` segment, a non-canonical spelling and a control or line-separator character are refused. |
| `severity_cap` | string | optional | enum: `low`, `medium` | Optional ceiling on the severity this persona may assign to a concern. ABSENT means UNCAPPED. The same closed set as a review convention's severity_cap (`high` would clamp nothing and is refused). GRAMMAR ONLY here: the clamp at verdict ingest is E55.10 (#3755). |

##### `persona_decision_record`

A reviewer persona's decision-record opt-in (ADR-084 D4(b) / binding rule 4 / E78.5 / #3756). When declared, each review round the persona joins resolves the named index (schema_version `adr-index-v1`, e.g. `docs/adr/index.json`) at the run's pinned admission commit — never the change's branch — selects the records whose `applies_to` globs match the round's change paths (the plan scope at plan review; the approved plan scope united with the diff at implement review), and adds the index (under its own budget, 1.5× the repo-document resolver cap: 49,152 bytes at the 32 KiB default, shown truncated only when it alone exceeds that budget) plus every matching record IN FULL to the persona's OWN prompt, in rank order, while the summed rendered bytes of the selected records stay within a separate record budget equal to the resolver cap, so the index never starves the records; a match that does not fit is dropped by rank (it and every lower-ranked match), named in the prompt and recorded in a `document_truncated` audit entry, never shown truncated. Each record is framed with its status, and only an `accepted` record is presented as settled. An index that is missing, malformed, or names a record absent at that commit degrades ONLY the persona (it does not run; reason `persona_remit_unavailable` with a `decision_record_*` detail), never the stage, except that a persona an escalation attached, under gating review authority, fails the reviewed stage with a named reason (#3913); the standard reviewers' prompts never carry the record. There is no inline alternative (additionalProperties false).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `index` | string | required | minLength: `1` | Repo-relative, slash-separated path of the decision-record index, e.g. `docs/adr/index.json`. Semantic validation (backend and `fishhawk validate`) applies the review-conventions path rule: an absolute path, a backslash, an empty / `.` / `..` segment, a non-canonical spelling and a control or line-separator character are refused. |

##### `reviewer_persona`

One named reviewer persona (ADR-084 / E55.8 / #3753). ADR-084 binding rule 1: "A named persona declares a model configuration and a remit document." `agent` is the model configuration — the SAME shape as one `reviewers.agents[]` entry ($defs/agent_reviewer), so provider, model, reasoning_effort, agent_version and optional mean exactly what they mean there; `remit` is the document the persona reviews against; the optional `decision_record` opts the persona into the decision-record selection (ADR-084 D4(b) / E78.5 / #3756).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `agent` | `agent_reviewer` | required |  |  |
| `remit` | `persona_remit` | required |  |  |
| `decision_record` | `persona_decision_record` | optional |  |  |

##### `reviewers_config`

Plan-review reviewers for plan stages (ADR-027). The `authority` property DECLARES whether agent reviewers can block; when it is ABSENT the count-derived DEFAULT governs, read on len(agents): len(agents)>0 && human==0 → gating (agent rejections block stage advancement); len(agents)>0 && human>0 → advisory (agent verdicts surfaced, cannot block human approval); len(agents)==0 → gateless. An explicit `authority` WINS over the counts. The bare `agent` integer count that v0/v1 accept is REMOVED in v2 (E52.3 / #2215) — `agents` is the sole agent-reviewer declaration and the effective agent count is len(agents). When the reviewers block is absent entirely NO reviewers are configured: Stage.Reviewers stays nil, the effective agent count is 0, and the stage resolves gateless. There is no {human:1} default — an absent block configures no reviewer authority, and a human approval requirement is declared by a stage gate of type approval, not by reviewers.human (E52.12 / #2322).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `authority` | string | optional | enum: `advisory`, `gating` | Explicit review-authority declaration (E53.2 / #2225): states whether this stage's AGENT reviewers can BLOCK stage advancement, instead of leaving it inferred from the reviewer counts. `gating` — an agent reject blocks advancement (no human approver overrides). `advisory` — agent verdicts are surfaced but cannot block; the human gate is authoritative. ABSENT reproduces the ADR-027 count-derived rule EXACTLY: len(agents)>0 && human==0 → gating; len(agents)>0 && human>0 → advisory; len(agents)==0 → gateless — so every existing spec keeps byte-identical gating behavior. An explicit value WINS over the counts: `gating` alongside `human: 1` gates, and `advisory` alongside `human: 0` stays advisory. `gateless` is NOT declarable — it is the zero-agent OUTCOME, not a policy; a declaration (either value) with no agent reviewers (an absent/empty `agents` list) is REJECTED at semantic validation in both the backend and the CLI with a message naming the stage and the fix. Declaring `gating` engages the run-creation reviewer-availability check, so a stage naming an unconfigured reviewer provider fails run creation up front. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `agents` | array of `agent_reviewer` | optional | minItems: `1` | Heterogeneous agent reviewers (#955): one entry per reviewer invocation, each naming its provider and optionally its model. The effective agent count for the ADR-027 authority table is len(agents). Authority semantics are unchanged: heterogeneity changes WHO reviews, not gating semantics. |
| `human` | integer | optional | min: `0` | Number of human approvers required. 0 means no human approval gate for this plan stage. |
| `review_timeout` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Per-stage review-budget floor (#1494). The stage's review_timeout OVERRIDES the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default — it sets the Floor rung of the size-aware review-wait budget (Floor + PerKB*ceil(promptKB), clamped to [Floor,Cap]) for this stage's agent reviews; the deployment-level PerKB and Cap are unchanged. Parsed by time.ParseDuration; an unparseable or absent value falls back to the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default. Resolved by spec.ResolveReviewTimeout on the backend. Declared by workflow-v2; accepted whenever present (v2 has no minor chain — a field is accepted because the schema declares it, not because the document declared a high enough minor). |
| `conventions` | array of string | optional | minItems: `1` | Review conventions this stage's agent reviewers are handed (ADR-068 / E55.2 / #2243): each item names an entry of the top-level `review_conventions` map, in the order the reviewer receives them. Semantic validation (backend and `fishhawk validate`) refuses a name that resolves to no declared entry, a selection on any stage type other than `plan` or `implement` (the only stages with a reviewer loop), and a selection on a stage configuring no agent reviewers. Travels with a `defaults.reviewers` block as part of the WHOLE reviewers value, so a file-level reviewers default carrying conventions is subject to the stage-type rule on every stage that inherits it. Grammar only in this change: rendering is #2244 (E55.3) and wiring is #2797. |
| `personas` | array of string | optional | minItems: `1` | Reviewer personas attached to this stage (ADR-084 / E55.8 / #3753): each item names an entry of the top-level `reviewer_personas` map, and each attached persona reviews this stage as one extra reviewer invocation, in list order, after the standard `agents`. Semantic validation (backend and `fishhawk validate`) refuses a name that resolves to no declared persona, an attachment on any stage type other than `plan` or `implement` (the only stages with a reviewer loop), and an attachment on a stage configuring no agent reviewers (a persona reviews IN ADDITION to the standard reviewers and inherits their authority). Travels with a `defaults.reviewers` block as part of the WHOLE reviewers value, so a file-level reviewers default carrying personas is subject to the stage-type rule on every stage that inherits it. |

##### `escalation`

One escalation rule (E53.4 / #2227): a `match` predicate plus the `require` block it RAISES for a change satisfying it. The `match:` WRAPPER IS STRUCTURALLY FORCED, not stylistic — $defs/predicate is additionalProperties:false, and JSON Schema Draft 2020-12 evaluates additionalProperties against the WHOLE instance object, so an escalation cannot $ref the predicate and carry a sibling `require` key. Hoisting `paths:` to the escalation level would mean re-declaring the predicate's properties inline, which is exactly the second-matcher drift E53.1 exists to prevent on a predicate that now backs applies_to across three seams. The predicate is used verbatim with ONE consumer-side refusal: `change_kind` is rejected inside `escalations` for the same reason applies_to rejects it — nothing produces a change kind, so the escalation could never fire, which is indistinguishable from the control being broken.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `match` | `predicate` | required |  | The change this escalation applies to, as a $defs/predicate (E53.1 / #2224) — the SAME match rule `applies_to` and the review-conventions consume, deliberately not a second matcher. `paths` is evaluated against the UNION of the plan's top-level scope.files and every decomposition sub_plan / split_proposal phase scope, so a fan-out slice cannot reach an escalated path without escalating. |
| `require` | `escalation_requirements` | required |  | The requirements this escalation RAISES for a matching change. At least one dimension must be declared (minProperties 1) — an escalation that requires nothing is refused structurally rather than accepted as a no-op. |

##### `escalation_requirements`

The raised requirements of one escalation (E53.4 / #2227). Every dimension is optional individually but the block may not be EMPTY (minProperties 1), so `require: {}` is a schema error. Composition across several matching escalations is the strictest per dimension and therefore order-independent. Each dimension is checked at validation time to prove it actually RAISES something: `count` and `min_permission` must exceed the workflow's least-restrictive baseline (the max count and the strictest tier over every approval gate, because a workflow-level escalation applies to every gate); `member_of` is refused when EVERY applicable approval gate already names the group (the conjunction de-duplicates it, so the composed set is identical to the baseline); `max_autonomy` is refused when clamping the resolved matrix leaves it identical; and `reviewers` (ADR-084 D2(c) / E55.9 / #3754) is refused when a named persona is undeclared, when no plan or implement stage runs agent review for it to join, or when every agent-reviewing plan or implement stage already attaches it statically. `reviewers` alone satisfies minProperties 1, and it raises only the REVIEW: it does not touch the approval gate or the autonomy clamp, so a reviewers-only escalation leaves those seams exactly as they were.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `approvals` | object | optional |  | Raised approval-gate requirements. The NESTED minProperties 1 is load-bearing: without it `require: {approvals: {}}` would satisfy the outer minProperties while requiring nothing, so the claim that a no-op escalation is refused structurally would be only mostly true. A `require.approvals` block on a workflow declaring NO approval gate is refused by the validator — it raises nothing anywhere. |
| `max_autonomy` | `autonomy_tier` | optional |  | A CEILING on AGENT autonomy for a matching change — equivalently a floor on human involvement. It is applied LAST, over the FULLY RESOLVED action matrix: after the workflow (or gate) tier expansion and after every explicit `actions` override, so an explicit `actions: {merge: {mode: auto}}` cannot re-widen past the ceiling. Every class at `mode: auto` that the ceiling tier does not also hold at `auto` is downgraded to `gated` (its condition dropped, provenance recorded as `escalation`); `gated` and `report` are untouched, and an extension class clamps to `gated`, fail-closed. Composes as the LOWEST tier. Because clamping only ever downgrades, a ceiling is monotone-decreasing BY CONSTRUCTION and cannot lower any requirement — so it carries a NO-OP check (a ceiling whose clamp leaves the resolved matrix identical is refused) rather than a raise-check. |
| `reviewers` | array of string | optional | minItems: `1` | Reviewer personas this escalation ATTACHES to a matching change's agent review (ADR-084 D2(c) / E55.9 / #3754), so a sensitive path pulls in its persona without duplicating its globs onto a stage. Each item names an entry of the top-level `reviewer_personas` map. The persona attaches to the PLAN review when the plan under review's scope union matches this escalation, and to the IMPLEMENT review when the APPROVED plan's scope union UNION the reviewed diff's changed paths (rename sources included) matches it, so scope drift into a sensitive path still attaches the persona. Escalation-attached personas compose with the reviewed stage's static `reviewers.personas` as a de-duplicated union (a persona attached both ways runs once) and run through the same persona invocation as a static attachment, except that a persona an escalation attached, under gating review authority, fails the reviewed stage with a named reason (#3913). Semantic validation (backend and `fishhawk validate`) refuses a name that resolves to no declared persona, an escalation on a workflow with no plan or implement stage configuring agent reviewers (the persona would have no review loop to join), and a persona EVERY agent-reviewing plan or implement stage already attaches statically (it would raise nothing). This dimension raises only the review: it does not raise the approval gate or clamp autonomy. |

##### `predicate`

One declarative path predicate (E53.1 / #2224): the SINGLE match rule that E53.3's applies_to routing (#2226), E53.4's escalations (#2227) and ADR-068's review-conventions (#2211) each $ref rather than re-declaring a shape. Match semantics are RATIFIED (ADR-066 / #2209): AND across criteria TYPES (every declared type must be satisfied) and OR WITHIN a list (any one entry satisfies its type); an undeclared type does not constrain. An empty predicate is an ERROR, never match-all — enforced here by minProperties 1 and again by spec.Predicate.Validate. Matching is byte-safe and fail-closed (the Go matcher decodes git's C-quoted paths and names an undecodable path rather than silently not matching). Its FIRST consumer is a workflow's `applies_to` (E53.3 / #2226), which $refs it unchanged; #2227 and #2211 wire the other two. This definition is deliberately UNTOUCHED by its consumers — a consumer that needs a narrower grammar rejects the criterion at its own declaration site (as `applies_to` does for `change_kind`) rather than editing the shared shape. See docs/spec/workflow-v2.md § 'Path predicate'.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `paths` | array of string | optional | minItems: `1` | doublestar path globs matched against a change's paths, `**` crossing `/`. Satisfied when ANY change path matches ANY glob (spec.Predicate uses the same doublestar.Match call the plan-gate test sweep makes). Repo-relative, slash-separated. |
| `labels` | array of string | optional | minItems: `1` | Issue/PR label names. Satisfied when the change carries ANY of them. |
| `change_kind` | array of string | optional | minItems: `1` | Change-kind tokens. Satisfied when the change's kind is ANY of them. |
| `trigger` | array of string | optional | minItems: `1` | Trigger forms this predicate accepts. `diff` is a code-diff run; `scheduled` and `on_demand` are the non-diff forms (ADR-067 decoupled stage types from producing a diff, so a scheduled groomer or on-demand incident intake is routable by the same mechanism). A change with no trigger normalizes to `diff`. Satisfied when the change's trigger is ANY listed form. |

##### `verdict_transfer`

The repository's declared verdict-transfer surface (ADR-124 / #4657). ADR-096 verdict transfer lets a merge candidate keep its verify verdict across a base advance when the base delta and the pull-request delta are independent; the daemon's transfer mode (off, shadow or enforce; default shadow) decides whether a decision is only recorded or acted on. The block is read ONLY from the run's cached ADMISSION spec, never from a checkout. No member is required and no list has a minimum length: semantic validation is the classifier's, and each problem there refuses transfer (the merge-candidate pass then runs) rather than failing admission. An absent block refuses as `undecidable:surface_undeclared`; a block with no `global_surface` entry as `undecidable:surface_incomplete`; a malformed entry as `undecidable:invalid_surface:<entry>`; a workspace with no supported import-graph adapter (today: a Go workspace, a `go.work` or `go.mod` at the repository root; a nested module is not sufficient) as `undecidable:unsupported_language`; a changed path no class covers as `undecidable:unclassified_path`; an opaque path as `undecidable:opaque_path`. Every changed path on both sides is classified with a fixed precedence, the first match deciding: `global_surface`, then `opaque_paths`, then the import-graph adapter's coverage, then `inert_paths`. The workflow spec `.fishhawk/workflows.yaml` itself always forces the pass (self-covering). A valid pattern that matches no current file is prospective coverage: it is recorded on the transfer row as a diagnostic and never refused. Every transfer and shadow row records the classifier version, the declaration's content digest and its admission provenance.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `global_surface` | array of string | optional |  | The ADR-098 D1 verdict-wide (G) class: root-anchored doublestar patterns over repository-relative, slash-separated paths. A changed path matching one, on either the pull-request delta or the base delta, forces the merge-candidate pass (`global_surface:<path>`). G is checked first, so it wins over every other class. At least one entry is needed for the declaration to be usable: a block with none refuses as `undecidable:surface_incomplete` at classification, never at admission. |
| `shared_artifact_dirs` | array of string | optional |  | The ADR-096 D1(d) shared-artifact directory prefixes: repository-relative directories, each ending in `/`. A pull-request-delta path and a base-delta path that ANY declared directory both contain are dependent (`shared_artifact:<dir>`), whatever other class covers them; an inert entry never exempts a path from this rule. A prefix equal to `/`, not ending in `/`, or not canonical refuses as `undecidable:invalid_surface:<entry>`. |
| `doc_check_inputs` | array of string | optional |  | The ADR-098 D1 doc-check (D) inputs: root-anchored doublestar patterns. Until ADR-098's D-i/D-ii relaxation lands (#4317), a match on either side forces the pass (`doc_check:<path>`), a conservative superset of the eventual rule. |
| `inert_paths` | array of string | optional |  | Declared-inert patterns (root-anchored doublestar), consulted ONLY for a changed path that no other class covers. They are checked after `global_surface`, `opaque_paths` and the import-graph adapter's coverage, so an inert entry never removes a path from graph reach or from the shared-artifact rule; it only stops an otherwise-unclassified path refusing as `undecidable:unclassified_path`. Inertness is declared, never defaulted. |
| `opaque_paths` | array of string | optional |  | Root-anchored doublestar patterns naming subtrees whose change the classifier refuses to reason about: a changed path matching one (and no `global_surface` pattern) refuses transfer as `undecidable:opaque_path:<path>`. |
| `completeness_check` | string | optional |  | A DECLARATIVE reference naming the conformance test or harness that proves this declaration covers every verify input (ADR-124 D4). fishhawkd NEVER executes, evaluates or interpolates it: the value is plain text, and only its presence matters. Enforce mode acts only for a declaration naming one; without it (absent, empty or whitespace only) the repository's transfer decisions stay in shadow. |

##### `forge_checks`

Inactive repository declaration. Incomplete declarations can parse but remain ineligible.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `mode` | string | optional | enum: `shadow`, `enforce`; default: `shadow` | Defaults to shadow. Shadow would retain the local verdict. Enforce would also require server authorization. |
| `checks` | array of `forge_check` | optional |  | All-of leaf jobs that perform verify work. Each name must occur only once across all three lists, even across Apps and workflows. Repetition makes the declaration ineligible. |
| `outside_verify` | array of string | optional |  | Jobs outside verify whose skips would be allowed. |
| `tested_tree` | string | optional | enum: `head_checkout` | The workflow would check out the pull request head SHA. |
| `disqualifying_paths` | array of string | optional |  | Additional root-relative CI control globs. Local verification would always apply to .fishhawk/workflows.yaml, .github/workflows/** and .github/actions/**. No exclusions. |
| `wait` | string | optional | default: `15m`; pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Fallback delay, default 15m. Product validators require 1m through 24h inclusive. This field sets the ceiling independently of ADR-157. |
| `attestations` | `forge_checks_attestations` | optional |  | Operator assurances. Eligibility requires coverage, check_credentials and tested_tree. |
| `patch_coverage_check` | string | optional |  | Optional exact checks name for changed-line coverage (#6171). The additional route would also require the patch_coverage attestation and prior local evidence. |
| `path_filtered_jobs` | array of `forge_path_filtered_job` | optional |  | Separate verify jobs with path filters (#6171). On other heads only listed filtered or outside jobs could skip without forcing local verification. Running filtered jobs could still fail or hold the set. |

##### `forge_check`

A satisfying check would require all three identifiers.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `name` | string | optional |  | Exact check-run name of a job that runs verify work, excluding aggregators. |
| `app` | string | optional |  | GitHub App slug that produces the check run. |
| `workflow` | string | optional |  | Repository-relative .yml or .yaml file directly under .github/workflows/. |

##### `forge_path_filtered_job`

An optional path-filtered job declaration under #6171.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `name` | string | optional |  | Exact job name, distinct from satisfying and outside jobs. |
| `paths` | array of string | optional |  | List every root-relative path pattern that makes verify run the same checks. A match would require local verification. |

##### `forge_checks_attestations`

Declaration only. Missing assurances count as false.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `coverage` | boolean | optional |  | Checks cover verify apart from patch coverage on every head excluded by neither D4 nor a listed filtered path. |
| `check_credentials` | boolean | optional |  | No job running pull-request-controlled code holds credentials able to create or update check runs of a declared App. |
| `tested_tree` | boolean | optional |  | Every credited job checks out the pull request head SHA. |
| `patch_coverage` | boolean | optional |  | The named check enforces changed-line coverage with threshold, exclusions and minimum-statement floor at least as strict as verify (#6171). |

##### `merge_queue`

Declares the speculative merge-train depth (ADR-150 D1); absent means 1. The effective depth is resolved by the merge queue (ADR-150 D1, #5645).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `depth` | integer | optional | min: `1`; max: `8` | The declared train depth, an integer from 1 to 8; absent means 1. |


### `workflow-v1`

Frozen. Accepted and validated forever; migrate with `fishhawk migrate-spec`.

#### workflow-v1 — top-level fields

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `version` | string | required | enum: `1.0`, `1.1`, `1.2`, `1.3`, `1.4`, `1.5`, `1.6` | Spec syntax version. workflow-v1 advertises 1.0 (the initial grammar plus the E23.2 deploy surface), 1.1 (adds the `acceptance` stage type, ADR-049 / #1519), 1.2 (adds the `acceptance` produces artifact, ADR-049 / #1531, E31.3), 1.3 (adds the acceptance-stage `egress` allowance, ADR-050 / #1532, E31.4), 1.4 (adds the `agent_version` compatibility range on the executor's agent branch and per reviewer in reviewers.agents[], E32.13 / #1743), 1.5 (adds the `verification_reported` required outcome, ADR-059 / #1886), and 1.6 (adds the `diff_coverage` post-hoc constraint kind, ADR-059 / #1888). Each is an additive minor — every lower-minor spec remains valid — mirroring v0's additive 0.3…0.7 minor chain. The validator routes a spec to this schema when its version major is 1 (minor is not routing-significant). Old specs in the audit log remain readable forever via their historical schemas; this enum gates *new* v1 specs only. |
| `workflows` | object | required |  | Named workflows. Keys are snake_case identifiers (e.g. feature_change). At least one workflow must be defined. |
| `roles` | object | optional |  | Named roles referenced by gate approvers. Keys are snake_case identifiers; values list GitHub user/team refs. |
| `test_conventions` | array of `test_convention` | optional |  | Optional per-repo test-location conventions that generalize the plan-gate test sweep (#1004) beyond the built-in Go (name.go -> name_test.go) and colocated-TypeScript defaults. Each entry maps production files matching a glob to candidate test-file path templates. Declared entries are ADDITIVE to the built-in defaults (Go + colocated TS stay covered regardless), so a repo typically declares only its Python / Ruby / parallel-tree conventions. Advisory-only and fail-open: the sweep never blocks a plan. Additive optional field within workflow-v0.x — accepted at every advertised version. |

#### workflow-v1 — definitions

##### `test_convention`

One test-location convention: a production file whose repo-relative path matches `match` is expected to have a test at one of `candidates`. The plan-gate test sweep (#1004) flags an existing candidate test that is absent from the plan's scope.files.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `match` | string | required | minLength: `1` | Doublestar glob (bmatcuk/doublestar/v4 semantics; `**` crosses directory separators) matched against the repo-relative production-file path, e.g. `**/*.go`, `**/*.{ts,tsx}`, `src/**/*.py`. A scoped file whose basename also matches a candidate's test-file shape is treated as a test, not a production file. |
| `candidates` | array of string | required | minItems: `1` | Candidate test-file path templates for a matched production file. Template variables: `{dir}` (the production file's directory), `{name}` (basename without its final extension), `{ext}` (final extension without the leading dot), `{relpath}` (full repo-relative path without its final extension). Examples: `{dir}/{name}_test.go`, `tests/test_{name}.py`, `spec/{relpath}_spec.rb`. The sweep reports a candidate that exists on the base ref but is missing from scope.files. |

##### `role`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `members` | array of `member-ref` | required | minItems: `1` |  |

##### `member-ref`

GitHub user (@user) or team (@org/team) reference. Resolved against the GitHub App installation at run time.

Type: string. pattern: `^@[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)?$`

##### `workflow`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `stages` | array of `stage` | required | minItems: `1` |  |
| `description` | string | optional |  |  |
| `on_ci_failure` | `on_ci_failure` | optional |  |  |
| `policy` | `policy` | optional |  |  |
| `drive` | boolean | optional |  | Opt-in drive mode (#1023 / #996 theme 1): when true, fishhawkd auto-advances the run's mechanical transitions (plan-approved dispatch, review-verdict settlement, fixup re-park, checks-green awaiting_merge) and records a run_auto_advanced audit entry per advance. Judgment points (gate approvals, concern routing, merge) always park. Default false preserves operator-driven advancement. Overridable per-run via POST /v0/runs `drive`. Additive within workflow-v0.x. |
| `budgets` | array of `periodic_budget` | optional |  | Periodic per-workflow cost ceilings (ADR-030 / #688). Each entry caps total USD spend across all runs of this workflow within a calendar period, resetting at the period boundary. Distinct from the per-stage `budget` ($defs/budget: token/runtime caps on one stage execution). Requires version 0.4+. |
| `operator_agent` | `operator_agent` | optional |  |  |
| `decomposition` | `decomposition` | optional |  |  |

##### `decomposition`

Per-workflow decomposition controls (E24.6 / #1146). Requires version 0.6+.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_parallel` | integer | optional | min: `0` | Maximum number of decomposed child runs that may dispatch concurrently for a run of this workflow. 0 = unlimited. Per-workflow override of the global FISHHAWKD_MAX_PARALLEL_CHILDREN; when > 0 it wins, otherwise the global default applies. This declares the cap; concurrency throttling that consumes it lands in E24.3 (#1143). |

##### `policy`

Per-workflow execution policy.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_stage_runtime` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Default wall-clock cap for every agent stage in the workflow. Overridable per-stage via executor.timeout. Parsed by time.ParseDuration. Resolved by spec.ResolveStageTimeout on the backend and delivered to the runner via agent_timeout_seconds on the prompt-fetch response. |

##### `on_ci_failure`

Auto-retry policy when a required CI check fails on the implement stage's PR (#276 / E16). The dispatcher fires a fresh implement workflow_dispatch up to `max_retries` times, threading the new run via `parent_run_id` (#216). Only the closed set of failing conclusions in stagecheck.DeriveState triggers a retry; `fishhawk_audit_complete` failures are explicitly excluded — retrying won't fix Fishhawk's own audit gaps.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_retries` | integer | optional | min: `0`; max: `5` | Bound on the retry chain length. 1 (the default when the field is absent) means "on CI failure, dispatch one more run, total agent-touch count 2." 0 disables auto-retries — useful for low-autonomy workflows that prefer a human re-trigger. Capped at 5 to keep runaway loops contained in v0. |

##### `stage`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `id` | string | required | pattern: `^[a-z][a-z0-9_]*$` | Unique within the parent workflow. Referenced by inputs.from_stage. |
| `type` | string | required | enum: `plan`, `implement`, `review`, `deploy`, `acceptance` | Closed set. plan/implement/review are inherited from v0; deploy is the v1 delegating release stage (ADR-038 / #925). A deploy stage holds no deploy logic or credentials in Fishhawk — it delegates execution to an external pipeline via a delegating executor (executor.delegate) and gates on pre-flight constraints. acceptance (v1.1, ADR-049 / #1519) is a runner-hosted advisory acceptance stage: it uses an ordinary agent/human executor (never executor.delegate) and carries neither the pre-flight deploy constraints nor the deployment artifact — the validator rejects those on an acceptance stage exactly as on any non-deploy stage. The type<->executor<->constraint binding is enforced semantically by the validator. Custom stage types remain disallowed. |
| `executor` | `executor` | required |  |  |
| `inputs` | array of `input` | optional |  |  |
| `produces` | array of `produces` | optional |  |  |
| `constraints` | array of `constraint` | optional |  |  |
| `budget` | `budget` | optional |  |  |
| `gates` | array of `gate` | optional |  |  |
| `reviewers` | `reviewers_config` | optional |  |  |
| `egress` | `stage_egress` | optional |  |  |

##### `stage_egress`

Egress allowance for an acceptance stage (v1.3, ADR-050 / #1532): the declared target-instance host(s) the acceptance agent may reach. Valid ONLY on an acceptance stage — the validator rejects it on any other type. These entries are the single customer-controlled slot in the runner's default-deny egress allow-list; the model API endpoint and the Fishhawk backend are added by the runner and are not declarable here. Keep the grammar minimal: hosts, not URLs — scheme and path are not egress-relevant.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `target_hosts` | array of string | required | minItems: `1` | The target-instance host(s) the acceptance agent validates against. Default-deny: any destination not listed here (beyond the runner-added model endpoint and Fishhawk backend) is blocked by the egress proxy. |

##### `executor`

Exactly one of agent (string), human (true), or delegate (an external pipeline). The delegate branch is the v1 delegating executor (ADR-038 / #925) and is valid ONLY on a deploy stage; agent/human are valid only on non-deploy stages. The type<->executor binding is enforced semantically by the validator.

Type: object. 

##### `input`

Type: object. 

##### `produces`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `artifact` | string | required | enum: `plan`, `pull_request`, `deployment`, `acceptance` | Closed set. plan/pull_request are inherited from v0; deployment is the v1 runtime artifact a deploy stage emits (ADR-038 / #925) capturing the delegated release outcome {environment, ref/sha, external_run_url, outcome, rollback_handle}, valid ONLY on a deploy stage; acceptance is the v1.2 artifact an acceptance stage emits (ADR-049 / #1531) capturing the acceptance-evidence record {verdict, per-criterion results, content_hash refs to evidence blobs}, valid ONLY on an acceptance stage. Both stage-type bindings are enforced semantically by the validator. Custom artifacts remain deferred. |
| `schema` | string | optional |  | Artifact schema version (e.g. standard_v1 for plan). |
| `persistence` | array of `persistence` | optional |  |  |

##### `persistence`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `target` | string | required | enum: `originating_issue`, `fishhawk_audit_log` |  |
| `mode` | string | required | enum: `rendered_comment`, `canonical` | rendered_comment: posted as a formatted comment on the target. canonical: stored as the authoritative copy in the audit log. |
| `update_on_change` | boolean | optional |  | Re-publish to the target if the artifact is regenerated. |

##### `constraint`

Exactly one constraint kind per object. Two families: the post-hoc diff constraints (max_files_changed, forbidden_paths, allowed_paths, required_outcomes, diff_coverage) evaluated against a stage's produced diff — closed set per MVP_SPEC §4.1, valid on non-deploy stages — and the v1 PRE-FLIGHT deploy constraints (allowed_environments, change_freeze, required_upstream; ADR-038 / #925) evaluated BEFORE a delegating deploy stage executes. ADR-038 makes the post-hoc diff constraints meaningless for a delegating deploy and the pre-flight kinds meaningless off a deploy stage; the type<->constraint binding is enforced semantically by the validator.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_files_changed` | integer | optional | min: `1` |  |
| `forbidden_paths` | array of string | optional | minItems: `1` | Glob patterns (gitignore-style) that the stage's diff must not touch. |
| `allowed_paths` | array of string | optional | minItems: `1` | Glob patterns; the stage's diff must touch only these paths. |
| `required_outcomes` | array of string | optional | minItems: `1` | Outcomes the stage must satisfy. `tests_added_or_updated` is filename-shape-aware (a test-named file in the diff satisfies it). `verification_reported` (v1.5, ADR-059 / #1886) is substance-aware: it reads the runner's machine-verified committed-tree verify evidence and is satisfied ONLY when that gate reported `passed` — an absent signal, a failed gate, and a skipped gate each violate. Opt-in per workflow; a workflow declaring it must configure `executor.verify` or it can never be satisfied. |
| `diff_coverage` | object | optional |  | POST-HOC diff constraint (v1.6, ADR-059 / #1888). Opt-in new-line coverage gate: the runner executes `command` against the stage's committed tree, reads the coverage report the command writes to `report_path`, intersects its per-line coverage with the lines this stage ADDED relative to `base_ref`, and reports the measurement as gate evidence. The BACKEND is authoritative for the verdict — it fails the stage category-B when new-line coverage is below `min_new_line_coverage`. A missing measurement is a VIOLATION, not a pass; a diff with zero new coverable lines is a vacuous PASS. Valid on an IMPLEMENT stage only: the implement runner is the layer that measures, and because an absent signal on a declared constraint is a violation, declaring it on any other stage type would be a guaranteed false failure — so the semantic validator rejects it there rather than at evaluation time. A workflow that does not declare it behaves byte-identically to today. |
| `allowed_environments` | array of string | optional | minItems: `1` | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). The deploy stage may target only these environments. Distinct from the post-hoc diff constraints, which are meaningless for a delegating deploy; valid only on a deploy stage. |
| `change_freeze` | boolean | optional |  | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). When true the deploy stage is blocked while a change freeze is active. The freeze-signal source is out of scope for the spec (it belongs to the run lifecycle / runner that consume the spec); this declares the gate. Valid only on a deploy stage. |
| `required_upstream` | array of string | optional | minItems: `1` | PRE-FLIGHT deploy constraint (evaluated BEFORE execution; ADR-038 / #925). Upstream conditions that must hold before the deploy stage is allowed to run. Valid only on a deploy stage. |

##### `budget`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_tokens` | integer | optional | min: `1` |  |
| `max_runtime_minutes` | integer | optional | min: `1` |  |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | v0 ships advisory only; blocking arrives in v0.x with the Fishhawk-issued ephemeral key path. |

##### `periodic_budget`

A workflow-level recurring cost ceiling (ADR-030 / #688). Caps aggregate USD spend across all runs of the workflow within a calendar period. Distinct from the per-stage `budget` def, which caps token/runtime on a single stage execution.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `period` | string | required | enum: `weekly`, `monthly` | Calendar reset cadence. weekly resets at the start of the ISO week; monthly resets on the first of the month. Boundaries are timezone-aware. |
| `limit_usd` | number | required |  | Cost ceiling in USD for the period, summed from runs.cost_usd_total across the workflow's runs created within the current period. |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | advisory (default): emit a budget_alert audit entry + issue comment on warn_at and 100% crossings; never blocks. blocking: refuse a NEW run at admission once the period spend exhausts limit_usd; in-flight runs are untouched and an operator can override. |
| `warn_at` | number | optional | min: `0`; max: `1` | Optional fraction in [0,1] (e.g. 0.8 for 80%) at which an advisory warning fires ahead of the 100% crossing. Absent means only the 100% threshold is surfaced. |

##### `gate`

Type: object. 

##### `operator_agent`

Delegation knobs for the operator agent (ADR-040 / #1026). Each may_* knob names the single backend-evaluable condition under which the operator agent may take that action without paging the human; the per-knob enums are a closed set — the backend must be able to answer every condition from run state. Absent block (and absent knob) = fail-closed: nothing is delegated, every judgment pages the human. Declarable at workflow level (default for all gates) and on an approval gate (per-gate override; a gate-level block wins WHOLESALE over the workflow block — knobs are not merged). Authority semantics (ADR-027) are unchanged: delegation changes who may act, not what gates exist. Requires version 0.5+.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `may_approve` | string | optional | enum: `clean_dual_approval` | The operator agent may approve a gate when every configured reviewer for the gated stage returned an approve verdict and zero concerns are open. |
| `may_route_fixup` | string | optional | enum: `convergent_concerns` | The operator agent may route review concerns to a fixup when all reviewer verdicts are in, at least one concern is open, and no reviewer rejected. When every verdict is approve-class the auto-route additionally requires an open concern at or above route_fixup_min_severity (default medium); see that field. |
| `route_fixup_min_severity` | string | optional | enum: `low`, `medium`, `high` | Minimum open-concern severity that satisfies may_route_fixup's convergent_concerns condition when EVERY implement-review verdict is approve-class (approve / approve_with_concerns). Absent defaults to medium: a dual-approve round whose only open concern is low-severity parks for the operator instead of auto-routing a full fix-up pass (#1964). Set to low to restore the legacy route-on-any-concern behavior. A reject verdict BYPASSES the threshold — advisory arbitration and the gating-reject page are unchanged. Additive optional field within workflow-v1.x — accepted at every advertised version (the agent_version / executor.model precedent; no version enum bump). |
| `may_waive` | string | optional | enum: `solo_low` | The operator agent may waive a concern when it is the only open concern and its severity is low. |
| `may_retry` | string | optional | enum: `infra_flake` | The operator agent may retry a failed stage when the latest stage failure is classified as an infrastructure flake. |
| `may_merge` | string | optional | enum: `gates_resolved_ci_green` | The operator agent may merge when no gate approvals are pending, zero concerns are open, the PR is open, and required checks are green. Evaluated and surfaced in v0; merge itself happens on GitHub, so backend enforcement attaches once a merge action surface exists. |
| `must_page_human` | array of string | optional |  | Events that always page the human regardless of the may_* knobs. Closed v0 set; an event listed here is never absorbed by a delegation. The reviewer-reject taxonomy carries three tokens: the explicit advisory_reviewer_reject (an agent reject under advisory review authority — arbitrable / auto-routed) and gating_reviewer_reject (an agent reject under gating authority — pages the human), plus the legacy bare reviewer_reject, which is preserved and maps to the gating class for back-compat (requires version 0.7+ for the explicit tokens). |
| `model_policy` | object | optional |  | Scenario-A operator-agent model-selection contract (#1421): declares how the operator agent picks each stage's model, spec-declared and per-repo configurable rather than left to ad-hoc per-gate overrides. Declarative only — the operator agent reads the resolved policy from the run-status delegation block and applies it through the existing per-stage model override channels (#1416), bounded by — never widening — the deployment per-adapter allow-list; this contract adds no new backend resolution code. Part of the operator_agent block, so inherited under the SAME wholesale-override semantics as the may_* knobs (a gate-level operator_agent block replaces the workflow-level one entirely — model_policy is never merged across levels). All sub-fields optional; an absent model_policy is byte-identical to today. Requires version 0.5+. |

##### `approvers`

Either any_of (one approver suffices) or all_of (every named role must approve).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `any_of` | array of string | optional | minItems: `1` |  |
| `all_of` | array of string | optional | minItems: `1` |  |

##### `approvals`

Forge-neutral approval predicate for an approval gate (E39.2 / #1707). An additive, optional alternative to the legacy GitHub-handle `approvers` allow-list: a gate declares EXACTLY ONE of the two (the gate's inner oneOf enforces the mutual exclusion), so every existing approvers-only gate stays valid. `count` is REQUIRED (matching ADR-055's ratified preset default `approvals: {count: 1, not: [author, agent]}`, where count is always explicit) so an empty `approvals: {}` is a no-op and fails validation. The predicate fields carry no repo-specific @-handle, keeping the block forge-neutral; `min_permission` and `member_of` are annotated `x-intended-required` (optional now, intended to become required in a future major). Accepted at every advertised v1 version.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `count` | integer | required | min: `1` | REQUIRED. The number of distinct approvals that must be collected before the gate clears. Always explicit (ADR-055); an integer >= 1, so `approvals: {}` (a no-op empty predicate) is rejected. |
| `not` | array of string | optional |  | Relationships excluded from satisfying the gate. `author` bars the change's own author; `agent` bars any automated agent identity. Forge-neutral: these are relationship classes, not handles. |
| `min_permission` | string | optional | enum: `read`, `triage`, `write`, `maintain`, `admin` | Minimum forge-neutral repository permission tier an approver must hold, mirroring backend/internal/identity.Permission (the `none` tier is omitted — a min_permission of none is meaningless). Optional now; annotated x-intended-required for promotion to required in a future major. |
| `member_of` | string | optional | minLength: `1` | A forge-neutral group (org or org/team) an approver must belong to. Optional now; annotated x-intended-required for promotion to required in a future major. |
| `members` | array of string | optional |  | Explicit approver subjects as plain forge-neutral strings (NOT the GitHub-specific @-prefixed member-ref used by the legacy roles.members path), keeping the approvals block forge-neutral. |

##### `reviewers_config`

Plan-review reviewer counts for plan stages (ADR-027). Authority table: agent>0 && human==0 → gating (agent rejections block stage advancement); agent>0 && human>0 → advisory (agent verdicts surfaced, cannot block human approval); agent==0 → gateless. The effective agent count is len(agents) when the `agents` list is present and non-empty, else the bare `agent` integer. When the reviewers block is absent entirely NO reviewers are configured: Stage.Reviewers stays nil, the effective agent count is 0, and the stage resolves gateless. There is no {human:1} default — an absent block configures no reviewer authority, and a human approval requirement is declared by a stage gate of type approval, not by reviewers.human (E52.12 / #2322).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `agent` | integer | optional | min: `0` | Number of agent reviewers to invoke after the plan artifact is validated. 0 (default) means no agent review. Superseded by `agents` when that list is present and non-empty; each invocation then uses the deployment's precedence-selected default adapter. |
| `agents` | array of object | optional | minItems: `1` | Heterogeneous agent reviewers (#955): one entry per reviewer invocation, each naming its provider and optionally its model. When present and non-empty this list supersedes the bare `agent` integer count — the effective agent count for the ADR-027 authority table is len(agents). Authority semantics are unchanged: heterogeneity changes WHO reviews, not gating semantics. |
| `human` | integer | optional | min: `0` | Number of human approvers required. 0 means no human approval gate for this plan stage. |
| `review_timeout` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Per-stage review-budget floor (#1494). The stage's review_timeout OVERRIDES the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default — it sets the Floor rung of the size-aware review-wait budget (Floor + PerKB*ceil(promptKB), clamped to [Floor,Cap]) for this stage's agent reviews; the deployment-level PerKB and Cap are unchanged. Parsed by time.ParseDuration; an unparseable or absent value falls back to the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default. Resolved by spec.ResolveReviewTimeout on the backend. Additive optional field within workflow-v1.x — accepted at every advertised version. |


### `workflow-v0`

Frozen. Accepted and validated forever.

#### workflow-v0 — top-level fields

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `version` | string | required | enum: `0.3`, `0.4`, `0.5`, `0.6`, `0.7` | Spec syntax version. 0.7 adds the explicit advisory_reviewer_reject / gating_reviewer_reject delegation page-event classes (#1378), additive within workflow-v0.x; the bare reviewer_reject is preserved and resolves to the gating sense. 0.6 adds workflow.decomposition.max_parallel — a per-workflow override of FISHHAWKD_MAX_PARALLEL_CHILDREN bounding how many decomposed child runs dispatch concurrently (E24.6 / #1146), additive within workflow-v0.x. 0.5 adds operator_agent — delegation knobs for the operator agent, declarable at workflow level and per approval gate (ADR-040 / #1026), additive within workflow-v0.x. 0.4 adds workflow.budgets — periodic per-workflow cost ceilings (ADR-030 / #688), additive within workflow-v0.x. 0.3 adds workflow.on_ci_failure.max_retries for the auto-retry epic (#276 / #277), workflow.policy.max_stage_runtime and stage.executor.timeout for spec-governed agent timeouts (#452). 0.2 dropped gate.blocking_checks (ADR-017 / #249); 0.1 is rejected. Old specs in the audit log remain readable forever via the historical schemas; this enum gates *new* specs only. |
| `workflows` | object | required |  | Named workflows. Keys are snake_case identifiers (e.g. feature_change). At least one workflow must be defined. |
| `roles` | object | optional |  | Named roles referenced by gate approvers. Keys are snake_case identifiers; values list GitHub user/team refs. |
| `test_conventions` | array of `test_convention` | optional |  | Optional per-repo test-location conventions that generalize the plan-gate test sweep (#1004) beyond the built-in Go (name.go -> name_test.go) and colocated-TypeScript defaults. Each entry maps production files matching a glob to candidate test-file path templates. Declared entries are ADDITIVE to the built-in defaults (Go + colocated TS stay covered regardless), so a repo typically declares only its Python / Ruby / parallel-tree conventions. Advisory-only and fail-open: the sweep never blocks a plan. Additive optional field within workflow-v0.x — accepted at every advertised version. |

#### workflow-v0 — definitions

##### `test_convention`

One test-location convention: a production file whose repo-relative path matches `match` is expected to have a test at one of `candidates`. The plan-gate test sweep (#1004) flags an existing candidate test that is absent from the plan's scope.files.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `match` | string | required | minLength: `1` | Doublestar glob (bmatcuk/doublestar/v4 semantics; `**` crosses directory separators) matched against the repo-relative production-file path, e.g. `**/*.go`, `**/*.{ts,tsx}`, `src/**/*.py`. A scoped file whose basename also matches a candidate's test-file shape is treated as a test, not a production file. |
| `candidates` | array of string | required | minItems: `1` | Candidate test-file path templates for a matched production file. Template variables: `{dir}` (the production file's directory), `{name}` (basename without its final extension), `{ext}` (final extension without the leading dot), `{relpath}` (full repo-relative path without its final extension). Examples: `{dir}/{name}_test.go`, `tests/test_{name}.py`, `spec/{relpath}_spec.rb`. The sweep reports a candidate that exists on the base ref but is missing from scope.files. |

##### `role`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `members` | array of `member-ref` | required | minItems: `1` |  |

##### `member-ref`

GitHub user (@user) or team (@org/team) reference. Resolved against the GitHub App installation at run time.

Type: string. pattern: `^@[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)?$`

##### `workflow`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `stages` | array of `stage` | required | minItems: `1` |  |
| `description` | string | optional |  |  |
| `on_ci_failure` | `on_ci_failure` | optional |  |  |
| `policy` | `policy` | optional |  |  |
| `drive` | boolean | optional |  | Opt-in drive mode (#1023 / #996 theme 1): when true, fishhawkd auto-advances the run's mechanical transitions (plan-approved dispatch, review-verdict settlement, fixup re-park, checks-green awaiting_merge) and records a run_auto_advanced audit entry per advance. Judgment points (gate approvals, concern routing, merge) always park. Default false preserves operator-driven advancement. Overridable per-run via POST /v0/runs `drive`. Additive within workflow-v0.x. |
| `budgets` | array of `periodic_budget` | optional |  | Periodic per-workflow cost ceilings (ADR-030 / #688). Each entry caps total USD spend across all runs of this workflow within a calendar period, resetting at the period boundary. Distinct from the per-stage `budget` ($defs/budget: token/runtime caps on one stage execution). Requires version 0.4+. |
| `operator_agent` | `operator_agent` | optional |  |  |
| `decomposition` | `decomposition` | optional |  |  |

##### `decomposition`

Per-workflow decomposition controls (E24.6 / #1146). Requires version 0.6+.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_parallel` | integer | optional | min: `0` | Maximum number of decomposed child runs that may dispatch concurrently for a run of this workflow. 0 = unlimited. Per-workflow override of the global FISHHAWKD_MAX_PARALLEL_CHILDREN; when > 0 it wins, otherwise the global default applies. This declares the cap; concurrency throttling that consumes it lands in E24.3 (#1143). |

##### `policy`

Per-workflow execution policy.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_stage_runtime` | string | optional | pattern: `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | Default wall-clock cap for every agent stage in the workflow. Overridable per-stage via executor.timeout. Parsed by time.ParseDuration. Resolved by spec.ResolveStageTimeout on the backend and delivered to the runner via agent_timeout_seconds on the prompt-fetch response. |

##### `on_ci_failure`

Auto-retry policy when a required CI check fails on the implement stage's PR (#276 / E16). The dispatcher fires a fresh implement workflow_dispatch up to `max_retries` times, threading the new run via `parent_run_id` (#216). Only the closed set of failing conclusions in stagecheck.DeriveState triggers a retry; `fishhawk_audit_complete` failures are explicitly excluded — retrying won't fix Fishhawk's own audit gaps.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_retries` | integer | optional | min: `0`; max: `5` | Bound on the retry chain length. 1 (the default when the field is absent) means "on CI failure, dispatch one more run, total agent-touch count 2." 0 disables auto-retries — useful for low-autonomy workflows that prefer a human re-trigger. Capped at 5 to keep runaway loops contained in v0. |

##### `stage`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `id` | string | required | pattern: `^[a-z][a-z0-9_]*$` | Unique within the parent workflow. Referenced by inputs.from_stage. |
| `type` | string | required | enum: `plan`, `implement`, `review` | v0 closed set. Custom stage types are deliberately disallowed. |
| `executor` | `executor` | required |  |  |
| `inputs` | array of `input` | optional |  |  |
| `produces` | array of `produces` | optional |  |  |
| `constraints` | array of `constraint` | optional |  |  |
| `budget` | `budget` | optional |  |  |
| `gates` | array of `gate` | optional |  |  |
| `reviewers` | `reviewers_config` | optional |  |  |

##### `executor`

Exactly one of agent (string) or human (true).

Type: object. 

##### `input`

Type: object. 

##### `produces`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `artifact` | string | required | enum: `plan`, `pull_request` | v0 closed set. Custom artifacts deferred. |
| `schema` | string | optional |  | Artifact schema version (e.g. standard_v1 for plan). |
| `persistence` | array of `persistence` | optional |  |  |

##### `persistence`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `target` | string | required | enum: `originating_issue`, `fishhawk_audit_log` |  |
| `mode` | string | required | enum: `rendered_comment`, `canonical` | rendered_comment: posted as a formatted comment on the target. canonical: stored as the authoritative copy in the audit log. |
| `update_on_change` | boolean | optional |  | Re-publish to the target if the artifact is regenerated. |

##### `constraint`

Exactly one constraint kind per object. Closed set per MVP_SPEC §4.1.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_files_changed` | integer | optional | min: `1` |  |
| `forbidden_paths` | array of string | optional | minItems: `1` | Glob patterns (gitignore-style) that the stage's diff must not touch. |
| `allowed_paths` | array of string | optional | minItems: `1` | Glob patterns; the stage's diff must touch only these paths. |
| `required_outcomes` | array of string | optional | minItems: `1` |  |

##### `budget`

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `max_tokens` | integer | optional | min: `1` |  |
| `max_runtime_minutes` | integer | optional | min: `1` |  |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | v0 ships advisory only; blocking arrives in v0.x with the Fishhawk-issued ephemeral key path. |

##### `periodic_budget`

A workflow-level recurring cost ceiling (ADR-030 / #688). Caps aggregate USD spend across all runs of the workflow within a calendar period. Distinct from the per-stage `budget` def, which caps token/runtime on a single stage execution.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `period` | string | required | enum: `weekly`, `monthly` | Calendar reset cadence. weekly resets at the start of the ISO week; monthly resets on the first of the month. Boundaries are timezone-aware. |
| `limit_usd` | number | required |  | Cost ceiling in USD for the period, summed from runs.cost_usd_total across the workflow's runs created within the current period. |
| `enforcement` | string | optional | enum: `advisory`, `blocking` | advisory (default): emit a budget_alert audit entry + issue comment on warn_at and 100% crossings; never blocks. blocking: refuse a NEW run at admission once the period spend exhausts limit_usd; in-flight runs are untouched and an operator can override. |
| `warn_at` | number | optional | min: `0`; max: `1` | Optional fraction in [0,1] (e.g. 0.8 for 80%) at which an advisory warning fires ahead of the 100% crossing. Absent means only the 100% threshold is surfaced. |

##### `gate`

Type: object. 

##### `operator_agent`

Delegation knobs for the operator agent (ADR-040 / #1026). Each may_* knob names the single backend-evaluable condition under which the operator agent may take that action without paging the human; the per-knob enums are a closed set — the backend must be able to answer every condition from run state. Absent block (and absent knob) = fail-closed: nothing is delegated, every judgment pages the human. Declarable at workflow level (default for all gates) and on an approval gate (per-gate override; a gate-level block wins WHOLESALE over the workflow block — knobs are not merged). Authority semantics (ADR-027) are unchanged: delegation changes who may act, not what gates exist. Requires version 0.5+.

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `may_approve` | string | optional | enum: `clean_dual_approval` | The operator agent may approve a gate when every configured reviewer for the gated stage returned an approve verdict and zero concerns are open. |
| `may_route_fixup` | string | optional | enum: `convergent_concerns` | The operator agent may route review concerns to a fixup when all reviewer verdicts are in, at least one concern is open, and no reviewer rejected. When every verdict is approve-class the auto-route additionally requires an open concern at or above route_fixup_min_severity (default medium); see that field. |
| `route_fixup_min_severity` | string | optional | enum: `low`, `medium`, `high` | Minimum open-concern severity that satisfies may_route_fixup's convergent_concerns condition when EVERY implement-review verdict is approve-class (approve / approve_with_concerns). Absent defaults to medium: a dual-approve round whose only open concern is low-severity parks for the operator instead of auto-routing a full fix-up pass (#1964). Set to low to restore the legacy route-on-any-concern behavior. A reject verdict BYPASSES the threshold — advisory arbitration and the gating-reject page are unchanged. Additive optional field within workflow-v0.x — accepted at every advertised version (the agent_version / executor.model precedent; no version enum bump). |
| `may_waive` | string | optional | enum: `solo_low` | The operator agent may waive a concern when it is the only open concern and its severity is low. |
| `may_retry` | string | optional | enum: `infra_flake` | The operator agent may retry a failed stage when the latest stage failure is classified as an infrastructure flake. |
| `may_merge` | string | optional | enum: `gates_resolved_ci_green` | The operator agent may merge when no gate approvals are pending, zero concerns are open, the PR is open, and required checks are green. Evaluated and surfaced in v0; merge itself happens on GitHub, so backend enforcement attaches once a merge action surface exists. |
| `must_page_human` | array of string | optional |  | Events that always page the human regardless of the may_* knobs. Closed v0 set; an event listed here is never absorbed by a delegation. The reviewer-reject taxonomy carries three tokens: the explicit advisory_reviewer_reject (an agent reject under advisory review authority — arbitrable / auto-routed) and gating_reviewer_reject (an agent reject under gating authority — pages the human), plus the legacy bare reviewer_reject, which is preserved and maps to the gating class for back-compat (requires version 0.7+ for the explicit tokens). |
| `model_policy` | object | optional |  | Scenario-A operator-agent model-selection contract (#1421): declares how the operator agent picks each stage's model, spec-declared and per-repo configurable rather than left to ad-hoc per-gate overrides. Declarative only — the operator agent reads the resolved policy from the run-status delegation block and applies it through the existing per-stage model override channels (#1416), bounded by — never widening — the deployment per-adapter allow-list; this contract adds no new backend resolution code. Part of the operator_agent block, so inherited under the SAME wholesale-override semantics as the may_* knobs (a gate-level operator_agent block replaces the workflow-level one entirely — model_policy is never merged across levels). All sub-fields optional; an absent model_policy is byte-identical to today. Requires version 0.5+. |

##### `approvers`

Either any_of (one approver suffices) or all_of (every named role must approve).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `any_of` | array of string | optional | minItems: `1` |  |
| `all_of` | array of string | optional | minItems: `1` |  |

##### `reviewers_config`

Plan-review reviewer counts for plan stages (ADR-027). Authority table: agent>0 && human==0 → gating (agent rejections block stage advancement); agent>0 && human>0 → advisory (agent verdicts surfaced, cannot block human approval); agent==0 → gateless. The effective agent count is len(agents) when the `agents` list is present and non-empty, else the bare `agent` integer. When the reviewers block is absent entirely NO reviewers are configured: Stage.Reviewers stays nil, the effective agent count is 0, and the stage resolves gateless. There is no {human:1} default — an absent block configures no reviewer authority, and a human approval requirement is declared by a stage gate of type approval, not by reviewers.human (E52.12 / #2322).

| Field | Type | Required | Constraints | Description |
|---|---|---|---|---|
| `agent` | integer | optional | min: `0` | Number of agent reviewers to invoke after the plan artifact is validated. 0 (default) means no agent review. Superseded by `agents` when that list is present and non-empty; each invocation then uses the deployment's precedence-selected default adapter. |
| `agents` | array of object | optional | minItems: `1` | Heterogeneous agent reviewers (#955): one entry per reviewer invocation, each naming its provider and optionally its model. When present and non-empty this list supersedes the bare `agent` integer count — the effective agent count for the ADR-027 authority table is len(agents). Authority semantics are unchanged: heterogeneity changes WHO reviews, not gating semantics. |
| `human` | integer | optional | min: `0` | Number of human approvers required. 0 means no human approval gate for this plan stage. |


## What changed between majors

Shape deltas only — a field whose description changed but whose type, requiredness, enum members and default did not is NOT listed here.

### workflow-v1 → workflow-v2

| Field | Change | Detail |
|---|---|---|
| `/$defs/action_entry` | added | new at the newer major |
| `/$defs/action_entry/properties/min_severity` | added | new at the newer major |
| `/$defs/action_entry/properties/mode` | added | new at the newer major |
| `/$defs/action_entry/properties/when` | added | new at the newer major |
| `/$defs/action_matrix` | added | new at the newer major |
| `/$defs/action_matrix/properties/model_policy` | added | new at the newer major |
| `/$defs/action_matrix/properties/page_human_on` | added | new at the newer major |
| `/$defs/agent_reviewer` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/agent_version` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/model` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/optional` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/provider` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/reasoning_effort` | added | new at the newer major |
| `/$defs/approvers` | removed | present in the older major, absent at the newer |
| `/$defs/approvers/properties/all_of` | removed | present in the older major, absent at the newer |
| `/$defs/approvers/properties/any_of` | removed | present in the older major, absent at the newer |
| `/$defs/autonomy_tier` | added | new at the newer major |
| `/$defs/budget/properties/limit_usd` | added | new at the newer major |
| `/$defs/budget/properties/max_runtime` | added | new at the newer major |
| `/$defs/budget/properties/max_runtime_minutes` | removed | present in the older major, absent at the newer |
| `/$defs/constraint/properties/agent_instruction_paths` | added | new at the newer major |
| `/$defs/escalation` | added | new at the newer major |
| `/$defs/escalation/properties/match` | added | new at the newer major |
| `/$defs/escalation/properties/require` | added | new at the newer major |
| `/$defs/escalation_requirements` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/approvals` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/max_autonomy` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/reviewers` | added | new at the newer major |
| `/$defs/forge_check` | added | new at the newer major |
| `/$defs/forge_check/properties/app` | added | new at the newer major |
| `/$defs/forge_check/properties/name` | added | new at the newer major |
| `/$defs/forge_check/properties/workflow` | added | new at the newer major |
| `/$defs/forge_checks` | added | new at the newer major |
| `/$defs/forge_checks/properties/attestations` | added | new at the newer major |
| `/$defs/forge_checks/properties/checks` | added | new at the newer major |
| `/$defs/forge_checks/properties/disqualifying_paths` | added | new at the newer major |
| `/$defs/forge_checks/properties/mode` | added | new at the newer major |
| `/$defs/forge_checks/properties/outside_verify` | added | new at the newer major |
| `/$defs/forge_checks/properties/patch_coverage_check` | added | new at the newer major |
| `/$defs/forge_checks/properties/path_filtered_jobs` | added | new at the newer major |
| `/$defs/forge_checks/properties/tested_tree` | added | new at the newer major |
| `/$defs/forge_checks/properties/wait` | added | new at the newer major |
| `/$defs/forge_checks_attestations` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/check_credentials` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/coverage` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/patch_coverage` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/tested_tree` | added | new at the newer major |
| `/$defs/forge_path_filtered_job` | added | new at the newer major |
| `/$defs/forge_path_filtered_job/properties/name` | added | new at the newer major |
| `/$defs/forge_path_filtered_job/properties/paths` | added | new at the newer major |
| `/$defs/gate_container` | added | new at the newer major |
| `/$defs/gate_container/properties/context` | added | new at the newer major |
| `/$defs/gate_container/properties/dockerfile` | added | new at the newer major |
| `/$defs/gate_container/properties/image` | added | new at the newer major |
| `/$defs/member-ref` | removed | present in the older major, absent at the newer |
| `/$defs/merge_queue` | added | new at the newer major |
| `/$defs/merge_queue/properties/depth` | added | new at the newer major |
| `/$defs/operator_agent` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_approve` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_merge` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_retry` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_route_fixup` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_waive` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/model_policy` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/must_page_human` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/route_fixup_min_severity` | removed | present in the older major, absent at the newer |
| `/$defs/persona_decision_record` | added | new at the newer major |
| `/$defs/persona_decision_record/properties/index` | added | new at the newer major |
| `/$defs/persona_remit` | added | new at the newer major |
| `/$defs/persona_remit/properties/path` | added | new at the newer major |
| `/$defs/persona_remit/properties/severity_cap` | added | new at the newer major |
| `/$defs/predicate` | added | new at the newer major |
| `/$defs/predicate/properties/change_kind` | added | new at the newer major |
| `/$defs/predicate/properties/labels` | added | new at the newer major |
| `/$defs/predicate/properties/paths` | added | new at the newer major |
| `/$defs/predicate/properties/trigger` | added | new at the newer major |
| `/$defs/produces/properties/artifact` | changed | enum members differ |
| `/$defs/review_convention` | added | new at the newer major |
| `/$defs/review_convention/properties/applies_to` | added | new at the newer major |
| `/$defs/review_convention/properties/path` | added | new at the newer major |
| `/$defs/review_convention/properties/required` | added | new at the newer major |
| `/$defs/review_convention/properties/severity_cap` | added | new at the newer major |
| `/$defs/reviewer_persona` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/agent` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/decision_record` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/remit` | added | new at the newer major |
| `/$defs/reviewers_config/properties/agent` | removed | present in the older major, absent at the newer |
| `/$defs/reviewers_config/properties/agents` | changed | type "array of object"→"array of `agent_reviewer`" |
| `/$defs/reviewers_config/properties/authority` | added | new at the newer major |
| `/$defs/reviewers_config/properties/conventions` | added | new at the newer major |
| `/$defs/reviewers_config/properties/personas` | added | new at the newer major |
| `/$defs/role` | removed | present in the older major, absent at the newer |
| `/$defs/role/properties/members` | removed | present in the older major, absent at the newer |
| `/$defs/schedule` | added | new at the newer major |
| `/$defs/schedule/properties/cron` | added | new at the newer major |
| `/$defs/schedule/properties/issue` | added | new at the newer major |
| `/$defs/schedule/properties/timezone` | added | new at the newer major |
| `/$defs/stage/properties/concurrency` | added | new at the newer major |
| `/$defs/stage/properties/constraints` | changed | type "array of `constraint`"→"`constraint`" |
| `/$defs/stage/properties/gate_container` | added | new at the newer major |
| `/$defs/stage/properties/needs` | added | new at the newer major |
| `/$defs/stage/properties/permissions` | added | new at the newer major |
| `/$defs/stage/properties/replay` | added | new at the newer major |
| `/$defs/stage/properties/target` | added | new at the newer major |
| `/$defs/stage_concurrency` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/group` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/groups` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/limit` | added | new at the newer major |
| `/$defs/stage_permissions` | added | new at the newer major |
| `/$defs/stage_permissions/properties/network` | added | new at the newer major |
| `/$defs/stage_permissions/properties/shell` | added | new at the newer major |
| `/$defs/stage_permissions/properties/write` | added | new at the newer major |
| `/$defs/stage_replay` | added | new at the newer major |
| `/$defs/stage_replay/properties/max_scenarios` | added | new at the newer major |
| `/$defs/stage_replay/properties/time_cap` | added | new at the newer major |
| `/$defs/stage_target` | added | new at the newer major |
| `/$defs/stage_target/properties/provision` | added | new at the newer major |
| `/$defs/stage_target/properties/provisioner` | added | new at the newer major |
| `/$defs/stage_target/properties/stage_environment` | added | new at the newer major |
| `/$defs/stage_target_provision` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/argv` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/ready_timeout_secs` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/teardown_argv` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/timeout_secs` | added | new at the newer major |
| `/$defs/verdict_transfer` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/completeness_check` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/doc_check_inputs` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/global_surface` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/inert_paths` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/opaque_paths` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/shared_artifact_dirs` | added | new at the newer major |
| `/$defs/workflow/properties/actions` | added | new at the newer major |
| `/$defs/workflow/properties/applies_to` | added | new at the newer major |
| `/$defs/workflow/properties/auto_advance` | added | new at the newer major |
| `/$defs/workflow/properties/autonomy` | added | new at the newer major |
| `/$defs/workflow/properties/defaults` | added | new at the newer major |
| `/$defs/workflow/properties/drive` | removed | present in the older major, absent at the newer |
| `/$defs/workflow/properties/escalations` | added | new at the newer major |
| `/$defs/workflow/properties/extends` | added | new at the newer major |
| `/$defs/workflow/properties/gate_container` | added | new at the newer major |
| `/$defs/workflow/properties/operator_agent` | removed | present in the older major, absent at the newer |
| `/$defs/workflow/properties/schedule` | added | new at the newer major |
| `/properties/defaults` | added | new at the newer major |
| `/properties/forge_checks` | added | new at the newer major |
| `/properties/merge_method` | added | new at the newer major |
| `/properties/merge_queue` | added | new at the newer major |
| `/properties/review_conventions` | added | new at the newer major |
| `/properties/reviewer_personas` | added | new at the newer major |
| `/properties/roles` | removed | present in the older major, absent at the newer |
| `/properties/verdict_transfer` | added | new at the newer major |
| `/properties/version` | changed | enum members differ |

### workflow-v0 → workflow-v2

| Field | Change | Detail |
|---|---|---|
| `/$defs/action_entry` | added | new at the newer major |
| `/$defs/action_entry/properties/min_severity` | added | new at the newer major |
| `/$defs/action_entry/properties/mode` | added | new at the newer major |
| `/$defs/action_entry/properties/when` | added | new at the newer major |
| `/$defs/action_matrix` | added | new at the newer major |
| `/$defs/action_matrix/properties/model_policy` | added | new at the newer major |
| `/$defs/action_matrix/properties/page_human_on` | added | new at the newer major |
| `/$defs/agent_reviewer` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/agent_version` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/model` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/optional` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/provider` | added | new at the newer major |
| `/$defs/agent_reviewer/properties/reasoning_effort` | added | new at the newer major |
| `/$defs/approvals` | added | new at the newer major |
| `/$defs/approvals/properties/count` | added | new at the newer major |
| `/$defs/approvals/properties/member_of` | added | new at the newer major |
| `/$defs/approvals/properties/members` | added | new at the newer major |
| `/$defs/approvals/properties/min_permission` | added | new at the newer major |
| `/$defs/approvals/properties/not` | added | new at the newer major |
| `/$defs/approvers` | removed | present in the older major, absent at the newer |
| `/$defs/approvers/properties/all_of` | removed | present in the older major, absent at the newer |
| `/$defs/approvers/properties/any_of` | removed | present in the older major, absent at the newer |
| `/$defs/autonomy_tier` | added | new at the newer major |
| `/$defs/budget/properties/limit_usd` | added | new at the newer major |
| `/$defs/budget/properties/max_runtime` | added | new at the newer major |
| `/$defs/budget/properties/max_runtime_minutes` | removed | present in the older major, absent at the newer |
| `/$defs/constraint/properties/agent_instruction_paths` | added | new at the newer major |
| `/$defs/constraint/properties/allowed_environments` | added | new at the newer major |
| `/$defs/constraint/properties/change_freeze` | added | new at the newer major |
| `/$defs/constraint/properties/diff_coverage` | added | new at the newer major |
| `/$defs/constraint/properties/required_upstream` | added | new at the newer major |
| `/$defs/escalation` | added | new at the newer major |
| `/$defs/escalation/properties/match` | added | new at the newer major |
| `/$defs/escalation/properties/require` | added | new at the newer major |
| `/$defs/escalation_requirements` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/approvals` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/max_autonomy` | added | new at the newer major |
| `/$defs/escalation_requirements/properties/reviewers` | added | new at the newer major |
| `/$defs/forge_check` | added | new at the newer major |
| `/$defs/forge_check/properties/app` | added | new at the newer major |
| `/$defs/forge_check/properties/name` | added | new at the newer major |
| `/$defs/forge_check/properties/workflow` | added | new at the newer major |
| `/$defs/forge_checks` | added | new at the newer major |
| `/$defs/forge_checks/properties/attestations` | added | new at the newer major |
| `/$defs/forge_checks/properties/checks` | added | new at the newer major |
| `/$defs/forge_checks/properties/disqualifying_paths` | added | new at the newer major |
| `/$defs/forge_checks/properties/mode` | added | new at the newer major |
| `/$defs/forge_checks/properties/outside_verify` | added | new at the newer major |
| `/$defs/forge_checks/properties/patch_coverage_check` | added | new at the newer major |
| `/$defs/forge_checks/properties/path_filtered_jobs` | added | new at the newer major |
| `/$defs/forge_checks/properties/tested_tree` | added | new at the newer major |
| `/$defs/forge_checks/properties/wait` | added | new at the newer major |
| `/$defs/forge_checks_attestations` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/check_credentials` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/coverage` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/patch_coverage` | added | new at the newer major |
| `/$defs/forge_checks_attestations/properties/tested_tree` | added | new at the newer major |
| `/$defs/forge_path_filtered_job` | added | new at the newer major |
| `/$defs/forge_path_filtered_job/properties/name` | added | new at the newer major |
| `/$defs/forge_path_filtered_job/properties/paths` | added | new at the newer major |
| `/$defs/gate_container` | added | new at the newer major |
| `/$defs/gate_container/properties/context` | added | new at the newer major |
| `/$defs/gate_container/properties/dockerfile` | added | new at the newer major |
| `/$defs/gate_container/properties/image` | added | new at the newer major |
| `/$defs/member-ref` | removed | present in the older major, absent at the newer |
| `/$defs/merge_queue` | added | new at the newer major |
| `/$defs/merge_queue/properties/depth` | added | new at the newer major |
| `/$defs/operator_agent` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_approve` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_merge` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_retry` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_route_fixup` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/may_waive` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/model_policy` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/must_page_human` | removed | present in the older major, absent at the newer |
| `/$defs/operator_agent/properties/route_fixup_min_severity` | removed | present in the older major, absent at the newer |
| `/$defs/persona_decision_record` | added | new at the newer major |
| `/$defs/persona_decision_record/properties/index` | added | new at the newer major |
| `/$defs/persona_remit` | added | new at the newer major |
| `/$defs/persona_remit/properties/path` | added | new at the newer major |
| `/$defs/persona_remit/properties/severity_cap` | added | new at the newer major |
| `/$defs/predicate` | added | new at the newer major |
| `/$defs/predicate/properties/change_kind` | added | new at the newer major |
| `/$defs/predicate/properties/labels` | added | new at the newer major |
| `/$defs/predicate/properties/paths` | added | new at the newer major |
| `/$defs/predicate/properties/trigger` | added | new at the newer major |
| `/$defs/produces/properties/artifact` | changed | enum members differ |
| `/$defs/review_convention` | added | new at the newer major |
| `/$defs/review_convention/properties/applies_to` | added | new at the newer major |
| `/$defs/review_convention/properties/path` | added | new at the newer major |
| `/$defs/review_convention/properties/required` | added | new at the newer major |
| `/$defs/review_convention/properties/severity_cap` | added | new at the newer major |
| `/$defs/reviewer_persona` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/agent` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/decision_record` | added | new at the newer major |
| `/$defs/reviewer_persona/properties/remit` | added | new at the newer major |
| `/$defs/reviewers_config/properties/agent` | removed | present in the older major, absent at the newer |
| `/$defs/reviewers_config/properties/agents` | changed | type "array of object"→"array of `agent_reviewer`" |
| `/$defs/reviewers_config/properties/authority` | added | new at the newer major |
| `/$defs/reviewers_config/properties/conventions` | added | new at the newer major |
| `/$defs/reviewers_config/properties/personas` | added | new at the newer major |
| `/$defs/reviewers_config/properties/review_timeout` | added | new at the newer major |
| `/$defs/role` | removed | present in the older major, absent at the newer |
| `/$defs/role/properties/members` | removed | present in the older major, absent at the newer |
| `/$defs/schedule` | added | new at the newer major |
| `/$defs/schedule/properties/cron` | added | new at the newer major |
| `/$defs/schedule/properties/issue` | added | new at the newer major |
| `/$defs/schedule/properties/timezone` | added | new at the newer major |
| `/$defs/stage/properties/concurrency` | added | new at the newer major |
| `/$defs/stage/properties/constraints` | changed | type "array of `constraint`"→"`constraint`" |
| `/$defs/stage/properties/egress` | added | new at the newer major |
| `/$defs/stage/properties/gate_container` | added | new at the newer major |
| `/$defs/stage/properties/needs` | added | new at the newer major |
| `/$defs/stage/properties/permissions` | added | new at the newer major |
| `/$defs/stage/properties/replay` | added | new at the newer major |
| `/$defs/stage/properties/target` | added | new at the newer major |
| `/$defs/stage/properties/type` | changed | enum members differ |
| `/$defs/stage_concurrency` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/group` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/groups` | added | new at the newer major |
| `/$defs/stage_concurrency/properties/limit` | added | new at the newer major |
| `/$defs/stage_egress` | added | new at the newer major |
| `/$defs/stage_egress/properties/target_hosts` | added | new at the newer major |
| `/$defs/stage_permissions` | added | new at the newer major |
| `/$defs/stage_permissions/properties/network` | added | new at the newer major |
| `/$defs/stage_permissions/properties/shell` | added | new at the newer major |
| `/$defs/stage_permissions/properties/write` | added | new at the newer major |
| `/$defs/stage_replay` | added | new at the newer major |
| `/$defs/stage_replay/properties/max_scenarios` | added | new at the newer major |
| `/$defs/stage_replay/properties/time_cap` | added | new at the newer major |
| `/$defs/stage_target` | added | new at the newer major |
| `/$defs/stage_target/properties/provision` | added | new at the newer major |
| `/$defs/stage_target/properties/provisioner` | added | new at the newer major |
| `/$defs/stage_target/properties/stage_environment` | added | new at the newer major |
| `/$defs/stage_target_provision` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/argv` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/ready_timeout_secs` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/teardown_argv` | added | new at the newer major |
| `/$defs/stage_target_provision/properties/timeout_secs` | added | new at the newer major |
| `/$defs/verdict_transfer` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/completeness_check` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/doc_check_inputs` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/global_surface` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/inert_paths` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/opaque_paths` | added | new at the newer major |
| `/$defs/verdict_transfer/properties/shared_artifact_dirs` | added | new at the newer major |
| `/$defs/workflow/properties/actions` | added | new at the newer major |
| `/$defs/workflow/properties/applies_to` | added | new at the newer major |
| `/$defs/workflow/properties/auto_advance` | added | new at the newer major |
| `/$defs/workflow/properties/autonomy` | added | new at the newer major |
| `/$defs/workflow/properties/defaults` | added | new at the newer major |
| `/$defs/workflow/properties/drive` | removed | present in the older major, absent at the newer |
| `/$defs/workflow/properties/escalations` | added | new at the newer major |
| `/$defs/workflow/properties/extends` | added | new at the newer major |
| `/$defs/workflow/properties/gate_container` | added | new at the newer major |
| `/$defs/workflow/properties/operator_agent` | removed | present in the older major, absent at the newer |
| `/$defs/workflow/properties/schedule` | added | new at the newer major |
| `/properties/defaults` | added | new at the newer major |
| `/properties/forge_checks` | added | new at the newer major |
| `/properties/merge_method` | added | new at the newer major |
| `/properties/merge_queue` | added | new at the newer major |
| `/properties/review_conventions` | added | new at the newer major |
| `/properties/reviewer_personas` | added | new at the newer major |
| `/properties/roles` | removed | present in the older major, absent at the newer |
| `/properties/verdict_transfer` | added | new at the newer major |
| `/properties/version` | changed | enum members differ |

## The six primitives

MVP_SPEC §4.1 declares six workflow primitives, no more. Each is defined in the schema and demonstrated in a shipped example:

| Primitive | Schema anchor | Example key | Demonstrated in |
|---|---|---|---|
| workflow | `workflow` | `workflows:` | same-document reuse example |
| stage | `stage` | `stages:` | same-document reuse example |
| gate | `gate` | `gates:` | backlog grooming example |
| constraint | `constraint` | `constraints:` | same-document reuse example |
| approver | `approvals` | `approvals:` | backlog grooming example |
| artifact | `produces` | `produces:` | same-document reuse example |

### Example — same-document reuse

```yaml
# Workflow-v2 example — same-document reuse: `defaults` and `extends`
# (E52.4 / #2216).
#
# Validates against ../workflow-v2.schema.json. This file is the SHARED
# CROSS-VALIDATOR FIXTURE: it is read over the module wall by
#
#   TestV2Reuse_SharedFixtureResolvesIdenticallyAcrossValidators
#     in backend/internal/spec  AND  in cli/internal/spec
#
# Each module runs its OWN resolution over this document and asserts the
# result canonicalizes byte-for-byte to ../examples/workflow-v2-reuse.resolved.json,
# the golden resolved document beside it. The golden is a THIRD PARTY to that
# comparison — the two modules are never compared to each other — so a
# backend-only or CLI-only change to the algorithm fails the other module's
# test instead of silently diverging. The backend additionally drives this
# file through the FULL chain (schema validation, v2shape normalization, the
# typed decode and the semantic validator).
#
# THE `defaults:` AND `extends:` KEYS ARE DELIBERATELY PRESENT IN THE GOLDEN.
# The golden captures the document immediately AFTER resolution and BEFORE any
# v2shape normalization — the one point in the pipeline both modules reach
# identically. The reuse keys are stripped later (backend only, before its
# typed decode), so they still appear in the golden by design, not by omission.
#
# WHAT THIS DOCUMENT EXERCISES, rung by rung and rule by rule:
#
#   - file-level defaults.executor + defaults.reviewers + defaults.budget
#   - a base workflow (`base_change`) inheriting all three
#   - a deriving workflow (`feature_change`) with `extends` PLUS its own
#     `defaults`, overriding a file-level key everywhere
#   - a stage overridden BY ID (`apply`), keeping the base's position
#   - a stage declaring its own reviewers (defaults do NOT override it)
#   - a deriving stage declaring ONE agent reviewer where the base declared
#     TWO — the array-replace proof (never concatenate)
#   - a stage whose inputs[].from_stage references a stage existing ONLY in
#     the base (`propose`)
#   - a `human: true` gate stage under a file-level defaults.executor.agent —
#     the executor BRANCH RULE (the agent default is dropped wholesale)
#   - a DELEGATING deploy stage under that same agent default — the branch
#     rule on the highest-consequence branch, where a grafted `agent` key
#     would both break the oneOf and misrepresent who executes a deploy
#   - a base stage carrying the v2 `constraints` OBJECT and the `needs:`
#     shorthand, inherited verbatim and normalized afterwards in its resolved
#     position (the ordering pin: resolution precedes normalization)
#   - a third workflow (`hotfix_change`) extending the deriving one — the
#     TRANSITIVE chain

version: "2"

# THE LOWEST RUNG. Applied to every stage of every workflow below.
defaults:
  executor:
    agent: claude-code
    timeout: 30m
  reviewers:
    human: 1
    agents:
      - provider: claudecode
      - provider: codex
  budget:
    max_runtime: 45m

workflows:
  # ---------------------------------------------------------------- base ---
  base_change:
    description: >-
      The base workflow. Every stage here inherits its executor, reviewers and
      budget from the file-level defaults unless it says otherwise.

    stages:
      # Inherits executor {agent: claude-code, timeout: 30m} wholesale — it
      # declares NO executor of its own, and still satisfies $defs/stage's
      # required [id, type, executor] because resolution runs before schema
      # validation.
      - id: propose
        type: plan
        inputs:
          - source: github_issue
            required: true

      # Declares its own executor KEY-WISE: the file default's agent survives,
      # this stage's longer timeout wins. Carries the v2 constraints OBJECT
      # and the needs: shorthand, both inherited verbatim by every deriving
      # workflow and normalized afterwards in their resolved positions.
      - id: apply
        type: implement
        executor:
          timeout: 60m
        produces:
          - artifact: pull_request
        needs: [propose]
        constraints:
          max_files_changed: 40

      # Declares its own reviewers block. The file default declares BOTH human
      # and agents; this stage declares ONLY human, and the block is taken
      # WHOLE — no agents are supplemented from a rung the author did not
      # write on this stage.
      - id: gate
        type: review
        executor:
          human: true
        reviewers:
          human: 1

  # ------------------------------------------------------------ deriving ---
  feature_change:
    description: >-
      Extends base_change. Its own defaults swap the agent for every inherited
      stage; its own stage declarations still win over that.
    extends: base_change

    # THE MIDDLE RUNG. Above the base's stages, below this workflow's own
    # stage declarations.
    defaults:
      executor:
        agent: codex

    stages:
      # Overrides the base `apply` stage BY ID: it keeps the base's POSITION
      # (second, after the inherited `propose`), the base's constraints
      # object, its produces list and its needs: shorthand, while this
      # declaration's budget wins key-wise over the file default.
      #
      # Its reviewers block declares ONE agent where the file default declares
      # TWO — the array-replace proof. The resolved stage has exactly one
      # agent reviewer, and no `human` key supplemented from the file default.
      - id: apply
        type: implement
        budget:
          max_runtime: 90m
        reviewers:
          agents:
            - provider: codex

      # A NEW stage appended in declaration order. Its from_stage references
      # `propose`, which exists ONLY in the base — the graph-shape check runs
      # post-resolution, so it resolves.
      - id: verify
        type: review
        executor:
          human: true
        inputs:
          - artifact: pull_request
            from_stage: apply

      # THE BRANCH RULE, delegate side. A deploy stage delegating to an
      # external pipeline, under a file-level defaults.executor.agent AND a
      # workflow-level defaults.executor.agent. Both are dropped WHOLESALE —
      # the branchless `timeout` goes with them — so the resolved executor
      # carries the delegate branch alone, with no `agent` key grafted on. It
      # has to be wholesale: $defs/executor's delegate and human branches set
      # unevaluatedProperties: false, so even a surviving stray `timeout`
      # would fail the oneOf on a document whose author wrote nothing wrong.
      - id: ship
        type: deploy
        executor:
          delegate:
            target: github_actions
            workflow_ref: deploy.yml
        inputs:
          - artifact: pull_request
            from_stage: apply

  # ---------------------------------------------------------- transitive ---
  hotfix_change:
    description: >-
      Extends the DERIVING workflow, so its stages resolve through the whole
      chain: file defaults -> base_change -> feature_change -> here.
    extends: feature_change

    stages:
      # Overrides the inherited `gate` stage by id. Its `human: true` executor
      # survives every agent default on every rung — the branch rule, human
      # side.
      - id: gate
        type: review
        executor:
          human: true
        budget:
          max_runtime: 10m
```

### Example — backlog grooming (gates and approvals)

```yaml
# Workflow-v2 example — a NON-CODE-CHANGE workflow on the standard stage types
# (E52.7 / #2219, ADR-067 §2).
#
# Validates against ../workflow-v2.schema.json. Parsed end to end by
# TestParseV2_BacklogGroomingExample_ValidatesAndProducesNoDiff in
# backend/internal/spec, so a schema-invalid or drifted example fails that test
# rather than only a manual check-jsonschema run.
#
# WHY THIS FILE EXISTS. The v0 stage-type names read as if every workflow ships
# code. They do not: plan / implement / review are conceptually PROPOSE / APPLY
# / GATE, and ADR-067 §2 settled that the names are RETAINED rather than
# renamed. This workflow is the worked example — it proposes a grooming report,
# gates it on a human approval, and applies the approved mutations. Nothing here
# touches a line of source, and no stage declares the pull_request artifact.
#
# WHAT THAT NOW IMPLIES. At workflow-v2 the post-hoc diff constraints
# (max_files_changed, forbidden_paths, allowed_paths, required_outcomes,
# diff_coverage) bind to what a stage PRODUCES, not to its type name. Adding any
# of them to any stage of this file would be REJECTED, because no stage here
# declares `produces: [{artifact: pull_request}]` — an absent or empty produces
# list reads as "produces no diff" at major >= 2. That is the point: a diff
# constraint on a workflow with no diff can never be evaluated, and v2 says so
# at parse time instead of at run time.
#
# The grooming_report artifact kind is ADR-065 §3's decision and lands HERE
# (E54.3 / #2235): the propose stage below declares it, which is what makes this
# example ALSO the proof that the artifact is declarable on a real propose stage.
# Declaring grooming_report does not make this a code-change workflow — no stage
# declares the pull_request artifact, so the post-hoc diff constraints stay
# unavailable here exactly as described above.
#
# THIS FILE IS THE SHIPPED BACKLOG-GROOMING DECLARATION (E54.4 / #2236), and it
# is the declaration UNDER TEST: the TestShippedGroomingExample_* family in
# backend/internal/spec reads THESE bytes from disk and asserts the resolved
# matrix, the trigger routing, the approval gates and the stage types. A drift
# in this file reddens those tests rather than passing unnoticed.
#
# THE AUTONOMY DECLARATION. Two blocks that look like they overlap and do not:
#
#   autonomy: low   governs the five RUN-DRIVING classes (approve, fixup, waive,
#                   retry, merge). Low delegates none of them.
#   actions: {...}  governs the four BACKLOG-GROOMING classes. Low's expansion
#                   never names a grooming class, so the two sets are DISJOINT
#                   and declaring both is not an explicit-overrides-tier
#                   conflict: hygiene legitimately resolves to auto here.
#
# (An escalation `max_autonomy: low` CEILING is a different operation and DOES
# clamp hygiene to gated — ClampResolvedMatrix downgrades every auto class the
# ceiling tier's expansion does not name.)
#
# WHY EACH GROOMING CLASS SITS WHERE IT DOES:
#
#   hygiene: auto     objective, reversible defect fixes (a missing label, an
#                     absent parent link) — the ONE auto-eligible grooming class,
#                     and the only one for which a backend-evaluable condition
#                     (objective_reversible) exists.
#   ordering: gated   re-ranks the backlog. Not objectively reversible.
#   dedup: gated      closes items as duplicates. Not objectively reversible.
#   scoping: report   decomposes, iceboxes or closes items — the most destructive
#                     class, so it only ever SURFACES a proposal and never acts.
#                     `mode: auto` on any of these three is refused at PARSE time
#                     by the backend, not merely defaulted away.
#
# THE TRIGGER FORM. `applies_to: {trigger: [scheduled, on_demand]}` is the
# non-diff routing declaration (ADR-067): a grooming run arrives periodically or
# on operator demand and carries no diff, so it must not be routed as one.
# `on_demand` HAS a producer as of E54.22 / #2826 — a run started with
# `trigger_source: on_demand`, which appliesto.TriggerFormForSource maps to
# spec.TriggerOnDemand — so this declaration is ENFORCED against real runs
# today, not merely declarable. `scheduled` still has none (no scheduler
# exists), so the declaration is satisfied only through the on-demand form.

version: "2"

workflows:
  backlog_grooming:
    description: >-
      Propose a backlog grooming report, gate it on a human approval, then apply
      the approved mutations. Produces no code diff at any stage.
    auto_advance: true

    # Non-diff routing (ADR-067): a grooming run is periodic or operator-
    # initiated and carries no paths. Satisfied today by a run started with
    # trigger_source: on_demand (E54.22 / #2826); see the header.
    applies_to:
      trigger: [scheduled, on_demand]

    # The five run-driving classes: nothing delegated.
    autonomy: low

    # The four backlog-grooming classes. Disjoint from the tier above.
    actions:
      hygiene:
        mode: auto
        when: objective_reversible
      ordering:
        mode: gated
      dedup:
        mode: gated
      scoping:
        mode: report

    stages:
      # PROPOSE. A `plan`-typed stage need not emit a plan artifact — it emits a
      # proposal, and here the proposal is a grooming report. The artifact binds
      # to the stage TYPE (plan = PROPOSE per ADR-067 §2), not to the workflow
      # name, and a grooming_report-producing stage must declare its schema for
      # the same forward-compatibility reason a plan declares standard_v1.
      - id: groom
        type: plan
        executor:
          agent: claude-code
          timeout: 20m
        inputs:
          - source: github_issue
            required: true
        produces:
          - artifact: grooming_report
            schema: grooming_report_v1
        gates:
          - type: approval
            sla: 24_hours
            # Forge-neutral approval predicate (E39.2 / #1707). At v2 `approvals`
            # is the ONLY approval form: the legacy GitHub-handle `approvers`
            # allow-list and top-level `roles` map were removed (E52.2 / #2214).
            approvals:
              count: 1
              not: [author, agent]

      # APPLY. An `implement`-typed stage applies the approved mutations — here
      # tracker updates, not source edits. It carries no diff constraints and
      # produces no pull_request, which v2 accepts and evaluates accordingly.
      - id: apply
        type: implement
        executor:
          agent: claude-code
          timeout: 30m
        needs: [groom]

      # GATE. A `review`-typed stage is a gate on the applied result. Review
      # stages emit no artifact in any major.
      - id: confirm
        type: review
        executor:
          human: true
        gates:
          - type: approval
            sla: 24_hours
            approvals:
              count: 1
              not: [agent]
```

<!-- END GENERATED workflow-spec -->
