# Workflow spec v2

Reference for `.fishhawk/workflows.yaml` at major version 2. The canonical schema is [`workflow-v2.schema.json`](workflow-v2.schema.json) (JSON Schema Draft 2020-12). Examples live in [`examples/`](examples/).

> **This page is the complete reference for major 2.** Every member a v2 document may declare is documented here. [`workflow-v0.md`](workflow-v0.md) and [`workflow-v1.md`](workflow-v1.md) are the two **frozen** earlier majors: read them to understand a spec that still declares `version: "0.x"` or `"1.x"`, not to look up a v2 field. The per-child record of how v2 diverged from v1 is retained as history in the [appendix](#appendix-what-changed-from-v0v1).

## What a v2 document is

A single YAML file declaring one or more **workflows**. A workflow is an ordered list of **stages**; a stage names who executes it, what it consumes, what it produces, what it may not do, and what must be approved before or after it runs. Fishhawk orchestrates and gates; it holds no build, test, or deploy logic of its own.

```yaml
version: "2"
```

`version` is required and is the single token `"2"`. **v2 has no minor chain.** v0 carried an additive `0.3…0.7` chain and v1 a `1.0…1.6` chain, and both gated field acceptance on the declared minor. v2 does not: **a field is accepted because this schema declares it** (ADR-067 scope item 4). The dotted forms (`"2.0"`, `"2.1"`, …) route to this schema by major but are rejected by the collapsed enum. See [Version routing](#version-routing) for how a document reaches this schema at all.

## Top-level shape

```yaml
version: "2"            # required
defaults:               # optional; file-level executor / reviewers / budget defaults
  executor: {...}
  reviewers: {...}
  budget: {...}
test_conventions: [...] # optional; per-repo test-location rules for the plan-gate test sweep
review_conventions:     # optional; named review-convention documents, selected per stage
  <convention_name>: {path: ...}
reviewer_personas:      # optional; named reviewer personas (model config + remit + optional decision record), attached per stage
  <persona_name>: {agent: {provider: ...}, remit: {path: ...}}
verdict_transfer:       # optional; the repository's verdict-transfer surface (ADR-124)
  global_surface: [...]
merge_method: squash    # optional; the repository's forge merge method (squash | merge | rebase; absent = squash)
merge_queue: {depth: 1} # optional train depth
forge_checks: {}        # optional repository declaration (ADR-157)
workflows:              # required; at least one workflow
  <workflow_id>:
    description: "..."
    stages: [...]
```

The document root is closed (`additionalProperties: false`) over exactly these ten keys: `version`, `defaults`, `test_conventions`, `review_conventions`, `reviewer_personas`, `verdict_transfer`, `merge_method`, `merge_queue`, `forge_checks`, and `workflows`. There is **no top-level `roles` map** at major 2 — approval membership lives on the gate's own `approvals` block.

`<workflow_id>` and every stage `id` are `snake_case` — `^[a-z][a-z0-9_]*$`.

## Reuse: `defaults` and `extends`

v2 has two SAME-DOCUMENT reuse primitives:

- **`defaults:`** — declarable at **file** level and at **workflow** level, scoped to the `executor`, `reviewers` and `budget` blocks.
- **`extends:`** — on a workflow, naming another workflow key **in the same document** as its base.

Cross-**file** inclusion (`include:`) is deliberately **out of scope** — see ADR-067 (and ADR-057 for the multi-tenant context in which a cross-file surface would have to be designed). Everything below resolves within one `.fishhawk/workflows.yaml`.

Worked example: [`examples/workflow-v2-reuse.yaml`](examples/workflow-v2-reuse.yaml), with its resolved form beside it at [`examples/workflow-v2-reuse.resolved.json`](examples/workflow-v2-reuse.resolved.json).

### Resolution order

For every defaultable block on every stage, the effective value folds in exactly this order, **later winning**:

1. the **file**-level `defaults`
2. the value the **`extends` base stage** declared
3. the **workflow**-level `defaults`
4. the **stage's own declaration**

Rung 3 sits above rung 2 deliberately: a workflow-level default **overrides a value the inherited base stage declared explicitly**, which is what makes *"extend the base but swap the agent everywhere"* expressible. A stage declared on the deriving workflow still wins over all of it.

Chains resolve transitively (`c` extends `b` extends `a`), and a deriving workflow may omit `stages` entirely — it inherits the base's set whole.

### Merge semantics

| Value | Rule |
|---|---|
| object | merges **key-wise**, recursively; the winning rung takes each key |
| array | **REPLACES wholesale** — never concatenated |
| `stages` | the ONE keyed array: merged **by stage `id`** |
| `reviewers` | taken **WHOLE** from exactly one rung — never blended |
| `executor` | key-wise, **except** the branch rule below |
| `gate_container` | key-wise, **except** the source rule: a deriving stage naming a source **replaces** the base stage's source — see [Gate container](#gate-container-gate_container) |
| `target` | taken **WHOLE** from the deriving stage — never blended — see [Acceptance target](#acceptance-target-target) |
| `replay` | merges by member on matching stage IDs under `extends` — see [Acceptance replay](#acceptance-replay-replay) |

**Arrays replace, they never concatenate.** This is a governance rule, not a convenience: a `reviewers.agents` or `approvals` list that accumulated entries by inheritance would give a stage an approver or a reviewer **its author did not write**. Declaring one agent reviewer where the base declared two resolves to exactly one — the deriving one.

**`stages` is the keyed exception.** Base stages keep their order and positions; a deriving stage whose `id` matches merges onto the base stage **in the base's position**; a deriving stage with a new id is **appended** in declaration order. Reordering is deliberately not expressible. Declaring the same `id` twice in one workflow is **rejected**, because two entries targeting one base stage have no defined merge order.

### `reviewers` is taken whole; `executor` and `budget` merge key-wise

The asymmetry is deliberate. **A block that determines review AUTHORITY is taken as authored or not at all; blocks that carry only execution parameters merge key-wise.**

Consider file defaults `reviewers: {human: 1, agents: [a, b]}` and a stage declaring `reviewers: {agents: [c]}`. A key-wise merge resolves to `{human: 1, agents: [c]}` — the stage's agents correctly replace the default's, but `human: 1` is **supplemented from a block the author never wrote on that stage**. That is not cosmetic: the ADR-027 authority table reads `len(agents) > 0 && human == 0` as **gating** and `len(agents) > 0 && human > 0` as **advisory**, so the supplemented human converts a gating review into an arbitrable one, and nothing in the document says so.

So a stage (or workflow) that **declares** `reviewers` gets that block exactly as authored, with no merge from any defaults rung. Declared or inherited — never blended. A block-level `reviewers.authority` (the explicit authority declaration) travels **with** the block for the same reason: it is authority, so it is taken whole from exactly one rung and is never supplemented onto a stage that declared its own `reviewers`.

`executor` and `budget` keep the key-wise merge: they carry no authority semantics, and block-level replacement would make a file-level `defaults.executor.timeout` useless for every stage that declares an executor, which is nearly all of them.

### The executor branch rule

`$defs/executor` is a `oneOf` over three mutually exclusive branches — `agent`, `human`, `delegate`. The rule has two halves, and both drop the incoming fragment **WHOLESALE** for that stage, branchless keys such as `timeout` included:

1. **Different branch.** A defaults (or base) executor selecting a different branch than the stage's own executor is dropped.
2. **Closed branch.** A defaults (or base) executor of **any** shape — including a branchless `{timeout: 30m}` — is dropped for a stage on the `human` or `delegate` branch. Those two `oneOf` arms declare no property beyond their own branch key.

```yaml
defaults:
  executor:
    agent: claude-code # applies to every agent-executed stage below
    timeout: 30m

workflows:
  feature_change:
    stages:
      - id: apply
        type: implement # inherits {agent: claude-code, timeout: 30m} whole

      - id: gate
        type: review
        executor:
          human: true # resolves to {human: true} — NO agent, NO timeout

      - id: ship
        type: deploy
        executor:
          delegate: # resolves to the delegate block alone
            target: github_actions
            workflow_ref: deploy.yml
```

Without the first half the file-level `agent` default would graft an `agent` key — and every agent-branch-only key — onto each `human: true` gate stage and each delegating deploy stage, and the schema's `oneOf` would then reject a document whose author wrote nothing wrong. The drop is *wholesale* rather than branch-key-only because the `human` and `delegate` branches set `unevaluatedProperties: false`, so even a stray surviving `timeout` fails the branch.

The second half exists because that same rejection returns one case over for a **branchless** default, which the first half cannot see. A file-level `defaults: {executor: {timeout: 30m}}` declares no branch, so it would merge key-wise into `{human: true}` and produce `{human: true, timeout: 30m}` — which the human arm rejects exactly as it rejects a grafted `agent`. Essentially every real workflow carries a human gate stage, so without the closed-branch half the bare-`timeout` default would reject nearly every realistic document. Both halves fail the same way — the default is dropped, never reinterpreted — so a bare `{timeout: 30m}` reaches every agent stage and silently skips every human gate and delegating deploy stage.

### A bare key is an error — not "inherit" and not "blank"

A block written with **no value** — `reviewers:`, `executor:`, `budget:`, or a stage's `type:` with nothing after the colon — is an **error**, reported at the stage's **own path**. It is neither a way to inherit a default nor a way to blank a block:

- To **inherit** the file- or workflow-level default, **OMIT the key** entirely.
- To **state a value**, write it explicitly.

A bare `reviewers:` means neither "no reviewers" nor "take the file default" — it is a null, and `$defs/reviewers_config` (like `$defs/executor` and `$defs/budget`) is `type: object`, so the schema rejects it. Crucially, the rejection does **not** depend on whether a `defaults` block exists elsewhere: the null is preserved as authored and fails at its own path either way, with no action at a distance.

```yaml
defaults:
  reviewers:
    human: 1

workflows:
  feature_change:
    stages:
      - id: apply
        type: implement
        # reviewers OMITTED -> inherits {human: 1} from the file defaults

      - id: gate
        type: review
        reviewers:      # ERROR: a bare key is null, rejected at
                        # /workflows/feature_change/stages/1/reviewers —
                        # NOT silently replaced by the file default
```

The same holds for a `defaults` block whose own key is bare (`defaults: {reviewers:}`): nothing is applied to any stage and the null is rejected at the defaults path, rather than being fabricated onto every stage.

### Rejections

Two authoring errors are rejected before schema validation, with messages naming the offender:

```
extends names workflow "nope", which this document does not define; defined workflows: alpha, zebra
extends forms a cycle: alpha -> beta -> alpha; a workflow cannot inherit from itself, directly or transitively
```

A self-reference (`solo` extending `solo`) reports as the same cycle. A duplicate stage id inside one workflow's own `stages` list is rejected the same way, naming the id and both positions.

### Where errors point

**Resolution runs BEFORE schema validation**, so the schema (and every semantic rule after it) validates the **resolved** document. That is what lets a stage inherit its `executor` and still satisfy `$defs/stage`'s `required: [id, type, executor]` with no schema relaxation, and lets `inputs[].from_stage` reference a stage that exists only in the inherited base.

The cost is the same tradeoff `needs:` expansion accepts: a reported error **path** points at a position in the resolved document, which for a deriving workflow may not be a position its author wrote. Read the path against the resolved form, not the source.

Post-resolution enforcement has one operator-facing consequence: a **bare `check-jsonschema` run resolves no reuse**, so it rejects a valid reuse-bearing document — a stage that inherits its `executor` trips `$defs/stage`'s `required` list when the raw bytes are validated directly. Use `fishhawk validate` (or let the backend validate), which resolves first. This is the same asymmetry the action-class rules note the other way round (a raw run *accepts* a document the backend *rejects*): the bare schema is neither a superset nor a subset of what the product accepts, so it is not the authority for a reuse-bearing spec.

To keep a bare `check-jsonschema` run in the loop anyway, pipe it the **resolved** document (E52.22 / #2351):

```sh
fishhawk validate --emit-resolved .fishhawk/workflows.yaml \
    | check-jsonschema --schemafile docs/spec/workflow-v2.schema.json \
        --default-filetype yaml -
```

`--emit-resolved` writes the resolved document to stdout and nothing else (the loss warning goes to stderr); `--default-filetype yaml` is required because `check-jsonschema` assumes JSON on stdin. It **resolves without validating** — a zero exit from the left half means *resolvable*, not *valid*, and it runs neither the mandatory-charter rule nor the stage-reference sweeps, so `fishhawk validate` without the flag remains the authority. Comments, key order and anchors are not preserved: the emitted form is machine-readable only and must never be written back over the source.

The `defaults` and `extends` keys are stripped after validation, before the typed decode. No Go struct, database column, API field or consumer read site sees either key.

## Workflow members

```yaml
workflows:
  feature_change:
    description: "..."      # optional; free-form
    applies_to:             # optional; the changes this workflow may be used for
      labels: [dependencies]
    schedule:               # optional; a cadence (requires applies_to.trigger: [scheduled, ...])
      cron: "0 9 * * 1-5"
    extends: base_change    # optional; another workflow key in this document
    autonomy: medium        # optional; tier shorthand (low | medium | high)
    actions: {...}          # optional; per-action-class delegation matrix
    auto_advance: false     # optional; auto-advance mechanical transitions
    policy:                 # optional
      max_stage_runtime: 30m
    on_ci_failure:          # optional
      max_retries: 1
    budgets: [...]          # optional; periodic USD ceilings across runs
    decomposition:          # optional
      max_parallel: 3
    gate_container: {...}   # optional; the image every gate runs in (a stage may override)
    defaults: {...}         # optional; workflow-level reuse defaults
    stages: [...]           # required (or inherited whole via extends)
```

| Member | Meaning |
|---|---|
| `description` | Free-form prose. Carried, never interpreted. |
| `applies_to` | A [path predicate](#path-predicate) declaring which changes may use this workflow — see [Workflow routing](#workflow-routing-applies_to). Absent means *any* change. |
| `schedule` | A cadence on which fishhawkd's scheduler starts one run of this workflow per due window — see [Workflow schedule](#workflow-schedule-schedule). Absent means the scheduler never starts it. |
| `extends` | Names another workflow in this document as this one's base — see [Reuse](#reuse-defaults-and-extends). |
| `autonomy` | Tier shorthand expanding to a full action matrix — see [Autonomy](#autonomy-tier-shorthand-and-action-matrix). |
| `actions` | The per-action-class delegation matrix, and the home of the two reserved keys `page_human_on` and `model_policy`. |
| `auto_advance` | Opt-in auto-advancement of mechanical run transitions. |
| `policy` | Workflow-level execution envelope; its one member is `max_stage_runtime`. |
| `on_ci_failure` | Auto-retry policy for a failed required check on the implement stage's PR. |
| `budgets` | Recurring USD ceilings across **all** runs of the workflow. |
| `decomposition` | Decomposition controls; its one member is `max_parallel`. |
| `gate_container` | The container every gate command of every stage runs in, unless the stage declares its own — see [Gate container](#gate-container-gate_container). Not inherited through `extends`. |
| `defaults` | Workflow-level `executor` / `reviewers` / `budget` defaults — rung 3 of the resolution ladder. |
| `stages` | The ordered stage list. Required, unless inherited whole through `extends`. |

### `policy.max_stage_runtime`

The workflow's wall-clock envelope for agent stages, as a Go duration string (`"30m"`, `"1h"`, `"90s"`). It is the middle rung of a three-level precedence, highest first:

1. `stage.executor.timeout` — the exception; use when one stage's SLO differs from the rest.
2. `policy.max_stage_runtime` — the spirit; the workflow's overall envelope.
3. The backend default (15 minutes) — when neither is set.

The backend resolves this at prompt-fetch time and delivers the resolved value to the runner; the runner applies its own 15-minute fallback when the delivered value is zero.

### `on_ci_failure.max_retries`

```yaml
on_ci_failure:
  max_retries: 1 # integer 0..5; default 1 when the block is absent
```

When a **required** CI check fails on the implement stage's PR, the dispatcher fires a fresh implement dispatch up to `max_retries` times. A chain of length N means the agent is dispatched N+1 times total. `0` disables auto-retry — useful for a low-autonomy workflow where a human prefers to re-trigger after inspecting the failure.

**Exception: a decomposed parent's consolidated PR is never auto-retried.** When the run the failing check correlates to is a decomposed parent (it has decomposition children), its PR is the consolidated fan-in of the slices, and a retry child would re-run a single-implement lineage the decomposition already replaced. The dispatcher refuses instead, writing a `ci_retry_skipped` audit row chained to the parent with reason `decomposed_parent_consolidated_lineage`; the same refusal, with reason `decomposition_children_lookup_failed`, applies when the children lookup itself fails (the check fails closed). The refusal consumes no retry budget. Recovery stays with the parent's own fix-up (`fishhawk_fixup_stage` on the parent's implement stage, which lands on the consolidated branch) or the merge-candidate route where fix-up routing is delegated.

Only the closed set of failing conclusions (`failure`, `timed_out`, `cancelled`, `action_required`, `stale`, `startup_failure`) fires a retry; `success` / `neutral` / `skipped` are no-ops. A `cancelled` or `stale` check at a head older than the run's current recorded head (Fishhawk's audit-ledger head, not a forge read) consumes no retry and is recorded as a `ci_retry_skipped` row (`check_superseded_by_newer_head`), while the same conclusion at the current head, or with no recorded head, still retries. `fishhawk_audit_complete` failures are **excluded** — retrying does not fill Fishhawk's own audit gaps. Only failures of checks in the run's branch-protection snapshot count, so a failing third-party non-required check triggers nothing.

### `auto_advance`

```yaml
auto_advance: true # boolean; default false
```

Opt-in auto-advancement of the run transitions that carry no judgment content — plan-approved → implement dispatch, review verdicts settling a gate, fix-up-pushed re-review re-park, and all-gates-resolved + checks-green parking at a derived `awaiting_merge`. Each advance records a `run_auto_advanced` audit entry naming the transition rule. Judgment points (gate approvals, concern routing, merge) always park for the operator.

The workflow-level value is the default for every run of the workflow; `POST /v0/runs` accepts a per-run override that wins over it. The resolved flag is persisted on the run row at create time, so a spec edit mid-run does not change an in-flight run's behaviour.

### Periodic budgets (`budgets`)

A workflow-level list of recurring cost ceilings (ADR-030). Each entry caps total USD spend across **all runs** of the workflow within a calendar period, resetting at the period boundary. This is distinct from the per-stage [`budget`](#budget-per-stage), which governs one stage execution.

```yaml
budgets:
  - period: weekly            # weekly | monthly
    limit_usd: 50             # ceiling in USD for the period (> 0)
    enforcement: advisory     # advisory (default) | blocking
    warn_at: 0.8              # optional fraction [0,1]
```

- **`period`** — `weekly` resets at the start of the ISO week; `monthly` on the first of the month. Boundaries are timezone-aware, computed in the backend's `FISHHAWKD_BUDGET_TIMEZONE` (default UTC).
- **`limit_usd`** — the ceiling, summed from each run's recorded cost total across the workflow's runs created within the current period.
- **`enforcement`** — `advisory` (default) appends a `budget_alert` audit entry and posts an advisory comment on the triggering issue when period spend crosses `warn_at` and again at 100%, each deduped so either tier fires at most once per period; runs never block. `blocking` refuses a **new** run at admission once the period spend exhausts `limit_usd` (`402 budget_exhausted`; an operator can force past with `budget_override`). It also gates the host dispatcher (ADR-030 Amendment A1): while the period spend stays over, the dispatcher refuses each later spawn of an admitted run `budget_blocked`. A running stage finishes, a run admitted with `budget_override` and its decomposition children are exempt, a merge-candidate verify-only pass is exempt, and a hand `fishhawk_dispatch_stage` is not gated. The dispatcher reads the default branch's current budgets on every tick, so raising `limit_usd` or switching to `advisory` there applies on its next tick, and lowering a limit or making a budget `blocking` parks in-flight runs' later stages just as fast. A GitLab run, or a deployment with no GitHub client, is evaluated against its admission spec, so only the period rollover clears it.
- **`warn_at`** — the fraction at which the advisory warning fires ahead of the 100% crossing. Absent means only the 100% threshold is surfaced.

> Cost honesty caveat: bundles that report no known usage undercount spend, so a ceiling may be crossed later than true spend would imply. Period spend is a lower bound on actual spend, and the advisory comment repeats the caveat so a reader does not treat the figure as exact.

### `decomposition.max_parallel`

```yaml
decomposition:
  max_parallel: 3 # integer >= 0; 0 = unlimited
```

The maximum number of decomposed child runs that may dispatch **concurrently** for a run of this workflow. `0` — and an absent block — means unlimited. It is a per-workflow override of the global `FISHHAWKD_MAX_PARALLEL_CHILDREN` operator default: when `max_parallel > 0` the knob wins, otherwise the global default applies.

### Workflow routing (`applies_to`)

```yaml
applies_to: # optional; a $defs/predicate — see "Path predicate" below
  labels: [dependencies, documentation]
  paths: ["docs/**"]
  trigger: [diff]
```

`applies_to` declares **which changes this workflow may be used for**. It is a [path predicate](#path-predicate) — the same match rule `escalations` and [`review_conventions`](#review-conventions) consume, used verbatim rather than reimplemented — so the criteria and their combination rules are the predicate's: AND across declared criteria types, OR within a list, and an undeclared type does not constrain. The one documented divergence is the **quantifier applied to `paths`**, described under "Enforcement" below: the predicate's `paths` rule is existential (*any* change path matching *any* glob), and a confinement control needs the universal reading (*every* path accepted). The quantifier is applied around the ratified matcher, not inside a second one.

A workflow declaring **no** `applies_to` accepts any change. That is what leaves every document written before this property existed unaffected, and it is why the absent case is *not* an empty predicate (an empty predicate is an authoring error, never match-all).

**Enforcement is fail-closed, in two phases.** Each criterion is evaluated at the earliest point in a run where something actually *produces* the value it matches against:

| Criterion | Evaluated at | Against |
|---|---|---|
| `labels` | run admission — `POST /v0/runs` **and the webhook dispatch path** | the run's issue-context label snapshot (API) or the forge-supplied `issue.labels[]` (webhook) |
| `trigger` | run admission (both admission points) | the run's trigger form |
| `paths` | the **plan gate** | the plan's `scope.files`, **unioned** with every `decomposition.sub_plans[].scope.files` and `split_proposal.phases[].scope.files`. Declaring it on a workflow with no plan stage is **refused at validation** (E53.15 / #2377) — see below |

Both admission points evaluate the **same** `labels` / `trigger` predicate through one shared core. The webhook dispatch path (`issues.labeled`, `/fishhawk run`) creates runs directly, so without evaluating `applies_to` there an operator's routing declaration would silently not hold for webhook-triggered runs (E53.10 / #2361). The webhook seam evaluates against the **forge-authoritative** `issue.labels[]` on the event payload — the forge's own view of the issue, stronger provenance than the caller-attested snapshot the API path receives — and refuses fail-closed before creating any run row, surfacing the refusal as a comment on the triggering issue. `paths` needs no webhook-specific work: a webhook-created run reaches the same plan gate as any other.

The `paths` deferral is not a weakening. At admission a code-change run has no paths yet — nothing has proposed a diff — so evaluating `paths` there could only match against zero paths, which the AND-across-types rule turns into a blanket refusal. The plan gate is the first point where a path set exists, and the set it checks is `scope.files`, which is **binding rather than descriptive**: the existing scope gate confines the implement stage to it. A run admitted under a workflow declaring `paths: ["docs/**"]` is therefore *confined* to `docs/**`, not merely claimed to be. Both rejection points fire before any implement work, so a refusal costs a re-run and never half-applied work.

Three properties of the `paths` evaluation follow from that, and none of them is the predicate's default reading:

- **The quantifier is universal.** *Every* path in the set must be accepted by the declaration, not merely one of them. Under the predicate's own existential rule a plan scoping `[docs/x.md, backend/everything.go]` would satisfy `paths: ["docs/**"]` and the confinement guarantee above would be false. The rejection message names the offending paths (capped, with the elided count reported).
- **The set is the union, not the top level.** A decomposition fan-out child runs bounded to its *slice* scope and a `split_proposal` phase carries its own, so a top-level-only check would let a slice reach outside the declaration.
- **A plan committing to no files at all is refused**, not admitted on a vacuous "every one of zero paths matched". Nothing in an empty scope demonstrates the plan falls inside the declaration.

**A `paths` criterion on a workflow that declares no plan stage is refused** (E53.15 / #2377). Because `paths` is evaluated at the plan gate, a workflow with no `plan` stage produces no `scope.files` set for it to check, so the criterion could never be evaluated — no rejection, no audit entry, no signal that the declaration did nothing. Both the backend and `fishhawk validate` refuse it at parse time, in the same shape as the `change_kind` rejection below, with a message naming the workflow, the missing plan stage and the two alternatives. The refusal is **unconditional**: no other control admits the declaration, and in particular a stage's `constraints.allowed_paths` does not, because the *routing* criterion is still never evaluated.

The load-bearing reading for an author is unchanged by the refusal, only made explicit: a workflow that must be path-confined at routing time needs a plan stage, and `labels` / `trigger` are the criteria that hold on *every* workflow regardless of shape. The third option is the stage's own `constraints.allowed_paths`, a **post-hoc** envelope checked against the produced diff after the agent has run rather than at routing — a real control, with different timing, and the accurate description of it. In this repository only `feature_change` declares a plan stage, so `paths` is declarable on exactly one of the four workflows; `routine_change` states its `allowed_paths` envelope in those terms.

The rule reads the **`extends`-resolved** stage list: a plan stage inherited from a base satisfies it, because reuse resolution folds stages before validation and it is the resolved shape that decides whether a `scope.files` producer exists. It also **composes forward** — should a future stage type produce an authoritative pre-implementation path set, the refusal relaxes on its own by admitting that type as a producer, rather than needing the rule repealed.

**The trust boundary differs by admission path.** On `POST /v0/runs` issue labels are fetched by the caller and shipped inline on the create request, so a caller determined to route a change through the wrong workflow can attest whatever labels it likes — there, `applies_to` prevents **misrouting**, not a determined authorized caller, and server-side label fetching is the named hardening path. The **webhook** path is stronger: the labels are the forge's own `issue.labels[]`, not a caller attestation. The sanctioned exception is the audited override, and it exists **only on `POST /v0/runs`** (`applies_to_override` plus a required reason), which admits the run and records why — an escape hatch that leaves a trail. A **webhook trigger carries no `applies_to_override`**: the event carries no operator request, so there is nowhere to pass one, and the webhook refusal comment names amending the declaration or re-starting the run through `POST /v0/runs` / the CLI instead. An operator who needs the override re-starts the run through the API path where it is available.

**An issue-less run resolves to an empty label set and is refused.** A `cli` or `ui` run carries no issue context, so a workflow declaring `labels` cannot be satisfied by it. This is fail-closed by design; the refusal names the absent issue context specifically, rather than reporting a generic predicate mismatch that would send the operator looking for a label that was never going to be there.

**`change_kind` is rejected inside `applies_to`.** The shared predicate grammar carries the criterion for its other consumers, but nothing populates a change kind today, so a workflow declaring it would be selectable by no run at all — a state indistinguishable, from the operator's side, from the routing control being broken. Both the backend and `fishhawk validate` refuse it at parse time with a message naming the missing producer.

**The non-diff `trigger` forms both have producers.** `on_demand` is minted by an operator- or event-initiated non-diff run (E54.22 / #2826). `scheduled` is minted **only** by fishhawkd's in-process scheduler, for a workflow declaring a [`schedule`](#workflow-schedule-schedule) (E79.1 / #3725); `POST /v0/runs` refuses it as a reserved trigger source, so an operator cannot start a "scheduled" run by hand. A predicate declaring **only** `scheduled` therefore admits scheduler-started runs and nothing else — which is what a workflow meant to run on a cadence wants — and matches nothing on a deployment that has not enabled the scheduler.

**Overlap is benign by construction.** `applies_to` *filters* a workflow the operator named; it never *selects* one. Two workflows whose predicates both match a change is not a coin flip — the requested `workflow_id` is admitted if its own predicate is satisfied, and the other workflow is simply another one that would also have been legal.

`extends` folds **stages** only, so a deriving workflow does not inherit its base's `applies_to`; declare the routing predicate on each workflow that needs one. This matches every other non-stage member (`budgets`, `policy`, `decomposition`, `autonomy` are likewise not inherited).

> `applies_to` is **enforced on every path that can start a run**: the schema accepts it, the parser round-trips it, both validators check it, and every run consults it. A run whose labels or trigger do not satisfy the declaration is refused at admission — on `POST /v0/runs` **and** on the webhook dispatch path (`issues.labeled`, `/fishhawk run`), both through the same shared evaluation core — and a plan whose `scope.files` reaches outside a declared `paths` is refused at the plan gate. Every refusal names the workflows that *would* accept the change, evaluated at **both** phases, so a named alternative cannot turn out to reject the same run at admission. The audited `applies_to_override` (with its required reason) is available on `POST /v0/runs`; a webhook trigger carries no override, so its refusal is unconditional.

### Workflow schedule (`schedule`)

```yaml
workflows:
  backlog_grooming:
    applies_to:
      trigger: [scheduled, on_demand]   # required: the schedule's runs are `scheduled`
    schedule:                            # optional
      cron: "0 9 * * 1"                  # required; five numeric fields
      timezone: America/Chicago          # optional; IANA name, default UTC
      issue: 1234                        # optional; anchor issue number
    stages: [...]
```

`schedule` declares a **cadence**: when fishhawkd runs with its scheduler enabled (`--enable-scheduler`, **off by default**) and the repository is in the scheduler's configured repo list, it starts **exactly one run of this workflow per due window**, with `trigger_source: scheduled`. It is declared **beside** `applies_to`, not inside it: `applies_to` is the shared [path predicate](#path-predicate) that `escalations` and `review_conventions` also consume, and a cadence is not a match criterion.

| Member | Meaning |
|---|---|
| `cron` | Required. Five whitespace-separated **numeric** fields: minute `0-59`, hour `0-23`, day-of-month `1-31`, month `1-12`, day-of-week `0-7` (`0` and `7` are both Sunday). Each field is a comma list of `*`, `N`, `A-B`, `*/S` or `A-B/S`. Names (`MON`, `JAN`), macros (`@daily`) and a bare `N/S` are refused. |
| `timezone` | Optional IANA zone name the cron fields are evaluated in. Absent means `UTC`. `Local` is refused — it means whatever the host is set to. The zone database is embedded in every binary (`time/tzdata`), so the backend and `fishhawk validate` accept the same names regardless of the host's zoneinfo. |
| `issue` | Optional anchor issue number. When set, every scheduled run is anchored to that issue (`trigger_ref: issue:N` and its issue context), exactly as an `on_demand` run naming the issue is; absent means the run carries no issue anchor. |

**Day rule.** As in Vixie cron, when **both** day-of-month and day-of-week are restricted (neither field begins with `*`), a day matches if **either** matches — `0 0 13 * 5` fires on the 13th *and* on every Friday. When either field begins with `*` (including a stepped `*/S`), both must match — `0 0 */13 * 5` fires only on a Friday that is the 1st, 14th or 27th.

**Windows.** A window is the **latest cron fire time at or before** the scheduler's tick, evaluated in `timezone`. The run's `Idempotency-Key` is `scheduled:<workflow_id>:<window start, UTC RFC3339>`, which the existing `(idempotency_key, repo)` uniqueness makes exactly-once: a second tick, or a restarted fishhawkd, inside the same window replays the existing run instead of minting another. Daylight-saving transitions follow from evaluating real instants: a local time a spring-forward transition skips never occurs and so never fires that day, and a local time a fall-back transition repeats occurs twice and is **two** distinct windows. Only the **latest** window is ever attempted — a scheduler that was down across several fire times, or a schedule newly declared, starts one run for the most recent window, never a backfill.

**A scheduled run is an ordinary run.** It passes every admission control `POST /v0/runs` applies — `applies_to`, the grooming charter requirement, the plan-reviewer capability gate, blocking periodic `budgets` — and a refusal is recorded for that window rather than retried every tick. It then stops at every gate like any other run; nothing about being scheduled widens its autonomy. With `runner_kind: local` a started run parks at `awaiting_host_dispatch` until a host dispatches it — the scheduler does not auto-dispatch.

**Validation.** Beyond the schema's shape, the backend and `fishhawk validate` reject a `schedule`, at `/workflows/<name>/schedule` with one named message per mode, when:

- the workflow's `applies_to.trigger` does not list `scheduled` — including a workflow with no `applies_to` at all, and one whose `applies_to` declares no `trigger` criterion. Every run the scheduler starts carries the `scheduled` trigger form, so a scheduled workflow must opt in to it explicitly; a trigger list that omitted it would have every scheduled run refused at admission. This rule is reported first;
- `cron` is malformed — the message names the offending field and value;
- `timezone` is not a known IANA zone name;
- `cron` can **never** fire because no declared month has a declared day-of-month (`0 0 30 2 *`, `0 0 31 4,6,9,11 *`). This is decided statically, never by searching forward from the current date; `0 0 29 2 *` (leap days only) is valid.

`extends` folds stages only, so a deriving workflow does not inherit its base's `schedule`, matching `applies_to`.

### Escalations

```yaml
escalations: # optional; each entry RAISES the requirements for a matching change
  - match: # a $defs/predicate — see "Path predicate" below
      paths: ["infra/**", "**/*.tf"]
    require:
      approvals:
        count: 2 # the workflow's approval gates declare count: 1
        min_permission: admin # they declare min_permission: write
        member_of: platform/security # no gate requires this group
      max_autonomy: low # the workflow declares autonomy: high
      reviewers: [security] # attach the security persona to this change's agent review
```

`escalations` declares **what gets stricter for a change matching a predicate**. Each entry pairs a `match` [path predicate](#path-predicate) — the same shared matcher `applies_to` consumes, not a second one — with a `require` block, and a change satisfying the predicate has the block's requirements *raised* — a higher approval `count`, an additional `member_of` group, a stricter `min_permission`, a lower `max_autonomy` ceiling, an additional reviewer persona (`reviewers`). A workflow declaring no `escalations` is on the unchanged path: nothing is raised, and the enforcement seams short-circuit before any extra read.

**The `match:` wrapper is structurally forced, not stylistic.** `$defs/predicate` is `additionalProperties: false`, and JSON Schema Draft 2020-12 evaluates `additionalProperties` against the *whole instance object* rather than the referencing subschema's own scope. An escalation therefore **cannot** `$ref` the predicate and carry a sibling `require` key — the hoisted form

```yaml
escalations:
  - paths: ["infra/**"] # NOT valid: the predicate is a closed object
    require: { max_autonomy: low }
```

is rejected by the schema. Writing it that way would mean re-declaring the predicate's properties inline, which is the second-matcher drift the shared predicate exists to prevent now that it backs `applies_to` across three seams. The worked example at the top of this section is the implementable form.

**An escalation may only ever RAISE**, and that is a validation error rather than a convention. A declared value that does not exceed the workflow's baseline — or that composes to the baseline unchanged — is refused at parse time by the backend *and* by `fishhawk validate`, so a block an operator reads as a control can be trusted to actually do something. The five dimensions are not all checked the same way:

| Dimension | Check | Baseline it is measured against |
|---|---|---|
| `approvals.count` | **raise** — must exceed | the **highest** `count` any approval gate declares |
| `approvals.min_permission` | **raise** — must be stricter | the **strictest** tier any approval gate declares (absent = no constraint, so any tier raises) |
| `approvals.member_of` | **no-op** — refused only when every gate already names it | the group set every applicable approval gate already requires |
| `max_autonomy` | **no-op** — refused when the clamp changes nothing | the workflow's resolved action matrix, plus each gate declaring its own `autonomy` / `actions` block |
| `reviewers` | **no-op** — refused only when every agent-reviewing stage already attaches it | the static `reviewers.personas` of every `plan` / `implement` stage that configures agent reviewers |

The baseline for the two raise-checks is the workflow's **least-restrictive** declaration, because a workflow-level escalation applies to *every* approval gate: one that raised gate A while leaving gate B untouched would not hold the invariant workflow-wide. The rejection names the baseline, so an author is not left guessing which gate they failed.

**No no-op check is a lowering check**, and conflating the two misreads the control. Membership composes as a *conjunction* over a de-duplicated set, so adding a group can only ever narrow the eligible approver set — no lowering is expressible. The autonomy clamp only ever downgrades `auto` to `gated`, so a ceiling is monotone-decreasing by construction — again no lowering is expressible. What *is* expressible on both dimensions is an escalation that raises **nothing**: a `member_of` every approval gate already requires de-duplicates away to the identical set, and a ceiling no higher than what the workflow already resolves to leaves every action class exactly as it was. Those are what the no-op checks refuse. A group named by *some* but not all approval gates is accepted — it genuinely raises the gates that omit it. The `reviewers` no-op check has the same shape: a persona attachment composes as a de-duplicated *union* with a stage's static `reviewers.personas`, so it can only ever add a reviewer invocation, and the one thing expressible is a persona every agent-reviewing stage already attaches — refused; a persona attached statically on *some* agent-reviewing stages is accepted, because it raises the others.

A `require.approvals` block on a workflow declaring **no approval gate at all** is refused too: there is nothing anywhere for it to raise. Such a workflow may still declare `max_autonomy`, which acts through delegation rather than through a gate.

**`require.reviewers` attaches a [reviewer persona](#reviewer-personas) to a matching change** (ADR-084 D2(c) / E55.9 / #3754), so a sensitive path pulls in its persona without its globs being duplicated onto a stage. It is a non-empty list of unique `snake_case` names, each naming a declared `reviewer_personas` entry, and alone satisfies the `require` block. Three refusals, run after the `approvals` and `max_autonomy` checks and before the `match.paths` plan-stage rule, on both the backend and `fishhawk validate` with byte-identical messages:

- a name matching no declared persona — at `/workflows/<wf>/escalations/<i>/require/reviewers/<j>`, the first such name;
- a workflow with **no `plan` or `implement` stage configuring agent reviewers** — at `.../require/reviewers`: an escalated persona has no review loop to join, so it would run no review wherever the escalation fires;
- the **no-op** above — at the item's index, in the shared only-ever-raise message shape.

At runtime the persona attaches **per review**, matched on the paths that review is about:

| Review | Paths the escalation is matched against |
|---|---|
| plan review | the plan **under review**'s scope union (`scope.files` plus every decomposition sub-plan / split-proposal phase scope) — no approved plan exists yet |
| implement review | the **approved** plan's scope union **∪** the pass and stage-cumulative paths, plus consolidated paths on decomposed parents (including partial comparison results and rename / copy sources) — so scope drift into a sensitive path, or moving a file *out* of one, still attaches the persona |

`labels` and `trigger` criteria are read from the run's admission context, exactly as at the approval gate. Escalation-attached personas compose with the reviewed stage's static `reviewers.personas` as a de-duplicated union (a persona attached both ways runs **once**) and then run through the same persona invocation as a static attachment — their own prompt, the stage's authority, `persona_remit_unavailable` on an unresolvable remit — with one difference: under **gating** review authority, an escalation-attached persona that cannot run (an unresolvable remit or decision record, a provider unavailable on the deployment whatever its `optional`, or escalations that cannot be evaluated) **fails the reviewed stage** with a named `escalation_persona_unavailable` reason instead of letting the round settle on the standard reviewers alone (#3913); a persona attached both statically and by a fired escalation counts as escalation-attached. Each review round that attaches at least one persona through an escalation records one `escalation_persona_attached` audit entry naming each persona, the fired declaration indices and their stable rule keys, the path source, and whether the match came from the diff alone. A change that matches no `require.reviewers` escalation runs no extra reviewer.

**`reviewers` raises only the review.** It is deliberately not part of the composed requirement the approval gate and delegation resolution read, so a **reviewers-only** escalation raises nothing at either seam: the gate's count, membership and permission and the delegation clamp are exactly what they would be without it. It is still a *fired* escalation there, so the `escalation_fired` audit entry at those seams is written for it and names the rule, with no "Raised:" clause — accurate, because nothing is raised at a gate.

**Composition across several matching escalations is the strictest per dimension, and therefore order-independent.** `count` composes as the max, `member_of` as the sorted de-duplicated union (a **conjunction** — an approver must belong to *every* composed group), `min_permission` as the strictest tier, `max_autonomy` as the lowest tier. Max, min and set union are commutative, so shuffling the declaration order cannot change the result: there is no last-match-wins to reason about. One consequence follows from the conjunction and is intended: two escalations naming disjoint groups produce a requirement no single approver can satisfy. For a control that may only raise, that surfaces as a gate which cannot clear — the fail-closed reading — rather than one silently weakened.

**`max_autonomy` is a ceiling on AGENT autonomy** — equivalently a floor on human involvement. It is applied **last**, over the *fully resolved* action matrix: after the tier expansion and after every explicit `actions` override. Every class at `mode: auto` that the ceiling tier does not also hold at `auto` is downgraded to `gated`, its `when` condition dropped and its provenance recorded as `escalation`; `gated` and `report` classes are untouched (neither delegates), and an extension class the ceiling tier does not name clamps to `gated`, fail-closed. Applying the ceiling to the tier or to the declared entries instead would let an explicit `actions: {merge: {mode: auto}}` re-widen the class afterwards, which is exactly the failure the last-position rule exists to prevent. The clamp also re-derives the operator-agent knob block, because that — not the surfaced matrix — is what every enforcement site reads.

**Enforcement is at both seams, and a fired escalation is audited at every seam it fires at.** The approval gate raises the required count, the membership conjunction and the minimum permission (at the quorum count *and* at the pre-submit authorization check, so the two can never disagree); delegation resolution applies the ceiling. A `max_autonomy`-only escalation on a workflow with no approval gate changes behaviour purely through delegation, and is audited there rather than going unrecorded.

`paths` is evaluated against the **union** of the plan's `scope.files` and every `decomposition.sub_plans[].scope.files` and `split_proposal.phases[].scope.files`, the same union `applies_to` uses — a fan-out slice bounded to its own scope must not be able to reach an escalated path without escalating.

**`change_kind` is rejected inside `match`**, for the same reason `applies_to` rejects it: nothing produces a change kind today, so the escalation could never fire, which is indistinguishable from the control being broken.

**A `match.paths` criterion on a workflow that declares no plan stage is refused** (E53.16 / #2382), the escalation twin of the `applies_to.paths` rule above. Because `paths` is evaluated at the approval gate against the approved plan's `scope.files` union, a workflow with no `plan` stage produces no set for it to match against, so the escalation could never fire — worse than the routing case, because the control fails to *raise* rather than merely fails to route. Both the backend and `fishhawk validate` refuse it at parse time, reading the **extends-resolved** stage list (a plan stage inherited through `extends` satisfies it). The refusal is **unconditional**: no other control admits the declaration — in particular a stage's `constraints.allowed_paths` does not, because the escalation is still never evaluated — and it is reported last, after the `change_kind` and only-ever-raise diagnoses, so the sharper spelling error wins. It composes forward: a future stage type producing an authoritative pre-implementation path set relaxes the refusal by joining the producer set rather than repealing the rule. `labels` / `trigger` matches are unaffected, as are the `require` dimensions (`approvals`, `min_permission`, `max_autonomy` under a non-paths match) that do not depend on paths.

`extends` folds **stages** only, so a deriving workflow does not inherit its base's `escalations`; declare them on each workflow that needs them, exactly as with `applies_to`.

## Stages

```yaml
stages:
  - id: apply                 # required; snake_case, unique within the workflow
    type: implement           # required; plan | implement | review | deploy | acceptance
    executor: {...}           # required (or inherited from defaults / a base stage)
    inputs: [...]             # optional; what this stage consumes
    needs: [plan]             # optional; shorthand for artifact wiring
    produces: [...]           # optional; what this stage records
    constraints: {...}        # optional; object keyed by constraint kind
    budget: {...}             # optional; per-stage caps
    gates: [...]              # optional; approval / check gates
    reviewers: {...}          # optional; agent + human review policy
    egress: {...}             # optional; egress allowance (enforced on an acceptance stage)
    permissions: {...}        # optional; declared network/write/shell (declaration-only)
    concurrency: {...}        # optional; dispatch concurrency group or group set (host-dispatched agent stages)
    gate_container: {...}     # optional; the image this stage's gates run in (overrides the workflow's)
    target: {...}             # optional; acceptance only: the registered provisioner or spec-declared provision argv that brings the target up
    replay: {...}             # optional advisory regression corpus settings for acceptance stages only
```

Stage `id` is unique within the workflow and is what `inputs[].from_stage` and `needs` reference. `type` is the closed five-token enum below. `executor` names who runs the stage and is required on the **resolved** document — a stage may omit it and inherit one from a `defaults` block or an `extends` base.

## Stage types: propose / apply / gate

The stage-type enum is five tokens: `plan`, `implement`, `review`, `deploy`, `acceptance`. The v0 names were coined for code-change workflows and read as if every workflow ships a diff. They do not. **The names are retained deliberately** (ADR-067 §2 — *do not rename*: renaming would churn every existing spec, the `stages.type` column, the API and the runner for a cosmetic gain), so each type carries two readings — the one a code-change workflow reads, and the general one every other workflow reads.

| Type | Code-change reading | General reading | Produces a diff? |
|---|---|---|---|
| `plan` | propose an implementation plan | **propose** — emit a proposal of any kind (a plan, a grooming report, a migration inventory) | no |
| `implement` | write the code | **apply** — apply the proposed change, whether that is source edits or tracker mutations | only if it says so |
| `review` | review the diff | **gate** — a decision point on the result | no |
| `deploy` | delegate a release (ADR-038) | delegate any externally-owned action | no (delegated) |
| `acceptance` | validate a running instance (ADR-049) | emit a verdict against declared criteria | no |

A workflow that grooms a backlog — propose a report, gate the proposal on an approval, apply the approved mutations, then confirm the result — is spelled with `plan` → `implement` → `review` and produces no code at any stage. Its first approval gate sits on the `plan` stage, because that is where the judgment is, and a second closes the `review` stage. Worked example: [`examples/workflow-v2-backlog-grooming.yaml`](examples/workflow-v2-backlog-grooming.yaml) (`groom` → `apply` → `confirm`). That file is the **shipped** grooming declaration and carries the full picture: `applies_to: {trigger: [scheduled, on_demand]}` for non-diff routing, `autonomy: low` over the run-driving classes plus the four-class grooming matrix, and a forge-neutral `approvals` gate on each of its two gated stages. It is read from disk and asserted by the `TestShippedGroomingExample_*` family in `backend/internal/spec`, so a drift in the file reddens a test.

### `plan` — propose

Code-change reading: an agent (or a human) reads the triggering issue and writes an implementation plan — the `standard_v1` plan artifact, with its scope file list, approach, and verification strategy.

General reading: a `plan` stage **proposes**. The artifact is a proposal of whatever kind the workflow is about: a grooming report naming the issues to retitle, an inventory of call sites a migration must touch, a release-notes draft. Nothing in the type requires the proposal to describe code.

- **Executor branches:** `agent` or `human`. Not `delegate` — that is deploy-only.
- **Produces:** the `plan` artifact, which must carry `schema: standard_v1`. A stage producing `plan` and nothing else produces no diff.
- **Reviewers:** the `reviewers` block has runtime effect here — agent and/or human plan review, with authority resolved per ADR-027.
- **Gates:** an approval gate on a plan stage is enforced by Fishhawk. The vote approves intent before any change is applied.

### `implement` — apply

Code-change reading: the agent writes the code against the approved plan, and the runner commits the scope-only tree and opens a pull request.

General reading: an `implement` stage **applies** the proposed change. Whether that means source edits, tracker mutations, or an inventory rewrite is the workflow's business. A stage produces a diff only if it **says so** by declaring the `pull_request` artifact — which is also what makes a post-hoc diff constraint valid on it (see [Constraints](#constraints)).

- **Executor branches:** `agent` or `human`.
- **Produces:** `pull_request` for a code change; nothing, for a stage whose effect is external.
- **Reviewers:** the `reviewers` block has runtime effect here — the implement-review loop reuses the same config and the same ADR-027 authority semantics as plan review.
- **Constraints:** the post-hoc diff kinds bind here, and `diff_coverage` and `agent_instruction_paths` are valid on this type only. The built-in [agent-instruction-path constraint](#agent_instruction_paths) is on for every `implement` stage by default.

### `review` — gate

Code-change reading: a reviewer reads the diff and approves, requests changes, or rejects.

General reading: a `review` stage is a **gate** — a decision point on the result of the preceding stage. It produces no artifact of its own; its output is a verdict and the gate transition that follows.

- **Executor branches:** `agent` or `human`.
- **Produces:** nothing — a review stage emits no artifact in any major. That is why `needs:` rejects a `review` referent: there is no default artifact to derive, so a later stage that must consume something from it declares the wiring longhand.
- **Gates:** for a review stage, `approvals` is Fishhawk's own predicate; branch protection's required-reviewers remains the forge-side gate on the PR itself. A review stage carrying a `check` gate makes Fishhawk queue an auto-merge against the implement stage's PR and step out of the way.

### `deploy` — delegate

Code-change reading: hand a release to an external pipeline (ADR-038) and capture its outcome.

General reading: a `deploy` stage **delegates**. It is the one type Fishhawk deliberately holds no logic and no credentials for: it triggers something it does not own, gates the trigger, and records the result.

- **Executor branches:** `delegate` **only**. A deploy stage MUST use `executor.delegate` and MUST NOT use `agent` or `human`; conversely no non-deploy stage may use `delegate`.
- **Produces:** the `deployment` artifact, valid on this type only.
- **Constraints:** the three **pre-flight** kinds (`allowed_environments`, `change_freeze`, `required_upstream`) are valid here and nowhere else; the post-hoc diff kinds are **not** valid here, because a delegating deploy produces no reviewable diff.
- **Gates:** an approval gate on a deploy stage is a pre-execution gate — it blocks before the external pipeline is triggered.

### `acceptance` — verdict

Code-change reading: validate a running instance of the change against its acceptance criteria (ADR-049), on the same execution shape as `review`.

General reading: an `acceptance` stage emits a **verdict** with evidence. It adds no new stage states — it rides the ordinary agent-stage lifecycle — and it is advisory: the verdict is arbitrated, not self-executing.

- **Executor branches:** `agent` or `human`. Not `delegate`.
- **Produces:** the `acceptance` artifact, valid on this type only — the durable evidence record (`{verdict, per-criterion results, content-hash references to evidence blobs}`).
- **Inputs:** may consume an earlier deploy stage's `deployment` artifact to validate a deployed environment — see [Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy).
- **Constraints:** the pre-flight deploy kinds are not valid here.
- **`egress`:** the egress allowance below. On an acceptance stage it is **enforced** today by the runner's default-deny proxy; the same block is declarable on any other agent stage as a declaration only (see [Permissions](#permissions-network--write--shell)).
- **`target`:** acceptance-only — declares how the acceptance target is brought up: exactly one of an operator-registered provisioner name (or `none` for an externally managed target) and a spec-declared `provision` argv (see [Acceptance target](#acceptance-target-target)).
- **`replay`** sets the stage's advisory scenario count and total prompt time budget (see [Acceptance replay](#acceptance-replay-replay)).

#### `egress.target_hosts`

```yaml
- id: acceptance
  type: acceptance
  executor:
    agent: claude-code
  egress:
    target_hosts:
      - staging.example.com
      - preview.internal.example.com:8443
  produces:
    - artifact: acceptance
```

The `egress` block (ADR-050; generalized E53.5 / #2228) declares the **target-instance host(s)** a stage's agent may reach.

- `egress.target_hosts` is required within the block and takes at least one entry. Each entry is `host` or `host:port` — never a URL; the schema pattern rejects a scheme, a path, and a wildcard. An entry without a port permits the default HTTP/HTTPS ports (80, 443) only; an entry with a port permits exactly that port.
- On an **acceptance** stage these entries are the **single customer-controlled slot** of the acceptance agent's default-deny egress allow-list, and they are **enforced** today: the runner adds the model API endpoint and the Fishhawk backend itself (neither declarable here), the acceptance invocation is forced through the runner-embedded egress proxy, destinations outside the composed allow-list are refused `403`, hostname resolutions are DNS-pinned against rebinding, and a public hostname resolving into loopback or private space is refused outright.
- On **any other** agent stage (v2 loosened the acceptance-only binding) an `egress` block — equivalently the `permissions.network` spelling below — is **declaration-only**: surfaced and audited but **not enforced until E51 (#2133)**. Below major 2 the block stays acceptance-stage-only.
- The first acceptance-stage `target_hosts` entry is also rendered into the acceptance prompt's target-instance section in full URL form — a schemeless `host:port` gains an `http://` prefix. That prefix applies to the **prompt seam only**; the allow-list itself keeps the verbatim `host:port` grammar. A spec with no `egress` block renders an explicit not-declared line.

#### Acceptance replay (`replay`)

```yaml
- id: taste
  type: acceptance
  executor: {agent: claude-code}
  replay:
    max_scenarios: 2
    time_cap: 1m30s
```

Each acceptance stage can request how many prior regression scenarios to
sample and how much time to spend on them in total. The time budget is an
instruction in the prompt. It does not change the stage timeout or guarantee
that the agent will finish replay within the budget.

| Field | Ownership and effect | Accepted declaration | Deprecated runner fallback | Default |
|---|---|---|---|---|
| `replay.max_scenarios` | **Repository demand** (ADR-161 D1), **advisory** (D6) | Integer from 0 through 9223372036854775807 on shipped 64-bit targets. A served 0 disables replay and leaves the ordinary criteria in place. | `FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS` (nonnegative integer, including 0) | 25 scenarios |
| `replay.time_cap` | **Repository demand** (ADR-161 D1), **advisory** (D6) | Unsigned duration segments matching `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$`, totaling 1 through 9223372036854775807 ns | `FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS` (1 through 9223372036 whole seconds) | 600 seconds |

A declared `0s` is refused because a replay time budget must be positive.
Use `max_scenarios: 0` to disable replay. Host seconds of `0` select the
default because the legacy variable treats nonpositive seconds as unset.
The runner also ignores malformed, padded and out-of-range host values.
An invalid known declaration received by the runner fails the stage.

**Inheritance.** Only an acceptance stage may declare `replay`. There is no
root, workflow or `defaults` setting. Under `extends`, stages with the same
`id` merge `replay` by member. Either member can be overridden, and neither
can be unset with `null`. A block still empty after inheritance is refused
at the stage's `/replay` path. With the example above as the base,
`replay: {}` keeps both 2 and `1m30s`, while `replay: {max_scenarios: 0}`
keeps `1m30s`.
Different acceptance stages can declare different caps even though their
`target` declarations must agree.

**Serving and sources.** Both prompt routes return only the matched stage's
resolved declarations in `acceptance_replay`, preserving the duration spelling.
The runner appends the corpus after fetching the prompt, so the preview
alone cannot show the final section or which sources the runner used.
Each field resolves independently, even with replay disabled or no readable
corpus. The runner reports a served declaration as `spec` at level `stage`
(including inherited values), otherwise a usable host value as `host_fallback`,
otherwise `default`.

A source of `host_fallback` or `default` can also mean the server could not
serve a declaration. For an unreadable snapshot, missing workflow, failed
stage-list read or unmatched stage, the server warns with the run ID, stage
ID and reason and omits `acceptance_replay` from an otherwise successful
response. It never borrows a sibling's settings. **Even a declared count of
0 can go unserved.** Replay then uses the host value or default and can run.
Older runners can ignore these advisory fields without a capability check.
Their missing source reports appear as `unreported`. Source reports describe
resolution only and do not establish that a scenario ran.

#### Acceptance target (`target`)

```yaml
- id: acceptance
  type: acceptance
  executor:
    agent: claude-code
  egress:
    target_hosts: [localhost:8090]
  target:
    provisioner: dev_preview      # a registered NAME, or `none`
```

```yaml
- id: acceptance
  type: acceptance
  executor:
    agent: claude-code
  egress:
    target_hosts: [localhost:8090]  # exactly one host for a provision stage
  target:
    provision:                      # the spec-declared alternative (ADR-160 D1)
      argv: ["scripts/dev", "preview"]                # required, non-empty
      teardown_argv: ["scripts/dev", "preview-down"]  # optional
      timeout_secs: 900             # optional; default 300; also bounds teardown
      ready_timeout_secs: 120       # optional; default 60
```

The optional `target` block (ADR-086 decision 4 / #3796; ADR-160 D1) declares **how the acceptance target is brought up** at the run's expected head. It declares **exactly one** of `provisioner`, a name the runner host resolves against commands its operator registered, and `provision`, the provision and teardown argv themselves, declared in the spec. A block with neither, or both, is refused by the schema and both validators (at the stage's `target`).

- **`target.provisioner`** is either a **name** matching `^[a-z][a-z0-9_]{0,31}$`, or the reserved literal **`none`**.
- **A name** (**deprecated** by ADR-160 D4 in favour of `target.provision`, still supported) is resolved on the runner host from its own registry: `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` (required), `_TEARDOWN_CMD`, `_TIMEOUT_SECS` and `_READY_TIMEOUT_SECS`, with `<NAME>` the name uppercased (`dev_preview` → `FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD`). The hook contract is the legacy preview hook's: the command runs through `sh -c` in the dispatch working directory with `FISHHAWK_PREVIEW_SHA` and `FISHHAWK_PREVIEW_TARGET_HOST` set, and the registry variables never reach the acceptance agent. A declared name whose `_CMD` is unset on the runner host fails the stage before any agent spawns (`acceptance_provisioner_unregistered`, naming the missing variable), and the MCP dispatch surfaces refuse it the same way before spawning a runner.
- **A name ending in `_teardown` or `_ready` is rejected** (schema and both validators): its registry variables would alias another name's — `x_teardown`'s `_CMD` is `x`'s `_TEARDOWN_CMD`, and `x_ready`'s `_TIMEOUT_SECS` is `x`'s `_READY_TIMEOUT_SECS`.
- **`none`** declares an **externally managed** target: nothing is provisioned, and the target-identity gate still runs. That gate binds the verdict to the expected head only when the target's `/healthz` exposes `git_sha`; an unverifiable probe proceeds, as before. A declared `none` overrides the runner host's legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD`.
- **Precedence.** A declaration (a name or `none`) takes precedence over the runner host's legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD`, which the runner then ignores with a logged note naming the variable, never its value. A stage **without** `target` keeps the legacy behaviour unchanged, so keeping the legacy pair set on a host is safe: it serves runs whose pinned spec predates the declaration.
- **`auto_preview` and the host dispatcher.** Neither carries a built-in provisioning command. When admission requests a target and supplies a head, an undeclared stage with no legacy variable makes `auto_preview` and the host dispatcher refuse dispatch with `preview_unconfigured`, naming the declaration and the registration; declare `target: {provisioner: none}` for a target you manage yourself.
- **Logging.** The runner records the resolved provisioner name and its source (`spec_argv` for `provision`, `spec`, `legacy_env`, `none` or `unconfigured`), never the command or argv. A resolution through a name or the legacy pair on a runner dispatched with a working directory also logs `acceptance_provisioner_deprecated_source`, naming `target.provision` as the replacement (ADR-160 D4): both host-command families are deprecated, not removed. A registered hook that **fails** still has its own stdout/stderr tail recorded in the stage-failure or teardown-failure record, and that output may echo the command — so never put a secret inline in a registered command; use environment indirection.
- **`target.provision`** (ADR-160 D1) declares the provisioner in the spec instead of naming a registered one. The block is closed: any key other than its four is refused.
  - **`argv`** (required) is the provision command's argument vector, a non-empty list of non-empty strings. The runner execs it **directly**: no `sh -c`, no templating. A repository that wants a shell writes `["sh", "-c", "…"]` itself.
  - **`teardown_argv`** (optional) is the teardown command's argument vector, under the same rules; an empty list is refused, and an absent one declares no teardown.
  - **Inputs arrive through the environment only:** `FISHHAWK_PREVIEW_SHA`, `FISHHAWK_PREVIEW_TARGET_HOST`, and the `FISHHAWK_STAGE_*` variables of a stage opted into `stage_environment`.
  - **`timeout_secs`** (optional) is the provision budget, which also bounds teardown; **`ready_timeout_secs`** (optional) is the readiness budget. Each is a whole number of seconds from 1 to 86400. Absent keeps the runner's legacy defaults of **300 s** and **60 s**.
  - **Size cap.** Both validators refuse a block whose `argv` plus `teardown_argv` total more than **4096 bytes**, measured as the sum of every element's UTF-8 byte length with no separators, at the stage's `target/provision`. The schema also caps each element at 4096 characters.
  - **Exactly one egress target host.** A stage declaring `provision` must resolve exactly one egress target host (the `egress` or `permissions.network` spelling, after `extends`); both validators refuse any other count at the stage's `target/provision`. The host need not be loopback unless the stage opts into `stage_environment`.
  - **`stage_environment`** R1–R3 below apply to a `provision` stage unchanged (R1 cannot fire, because `provision` is not `none`).
  - **Runner execution** (#5990). The runner execs the served argv in the dispatch working directory after checking that it is a git checkout whose `origin` names the run's repository (`acceptance_provisioner_checkout_mismatch` otherwise, including when no working directory was dispatched, as on a CI runner). A slash-relative `argv[0]` resolves against that checkout, an absolute one runs as given, and a bare name resolves through the runner's `PATH`. On a provision stage an unverifiable target fails `acceptance_target_unverifiable` instead of proceeding. The runner executes a block only when launched with `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` and refuses it otherwise (`spec_provisioner_capability_missing`). It never falls back to a host-registered command. Contract: `docs/acceptance-preview.md` § "Spec-declared provisioner".
  - **Rollout (#5991).** Upgrade fishhawkd first and list the run's `owner/name` in `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`. Update MCP and all eligible runners, then set `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` in each launcher's environment before declaring `target.provision`. The shim never imports that switch from a checkout `.env`. Check the two launcher observations in `fishhawk_doctor.acceptance_provisioning`. Keep both deprecated families until pinned runs drain.
  - **Local preflight.** When a runner is needed, a stage entitlement verdict selects spec provisioning ahead of any host registration. MCP checks supply, entitlement, any required host and head, and the explicit or bound checkout. An absent verdict prompts one bounded refresh of the same stage. If no verdict reaches the launcher, MCP may still take the legacy path ([#6648](https://github.com/kuhlman-labs/fishhawk/issues/6648)).
  - **Prompt enforcement.** fishhawkd (#5989) serves the block as `acceptance_provision` only to a runner advertising the `spec-provisioner` capability (which a runner does only with that switch on), for a repository entitled by fishhawkd's `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`. Otherwise it refuses the prompt with 409 `spec_provisioner_capability_missing` (checked first) or 409 `acceptance_provisioner_not_enabled`, and the stage fails category C. A provision stage, with or without `stage_environment: true`, is therefore never served as undeclared, so the runner host's legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*` commands never run in place of the declared argv.
- **Acceptance-only.** `target` on any other stage type is rejected with an error naming that stage's `target` key. All acceptance stages of one workflow must declare the **same** `target` (an absent one included), because a run's provisioner is resolved from the workflow's **first** acceptance stage. `provision` blocks compare as declared, argv, teardown argv and budgets included (an explicit `timeout_secs: 300` differs from an absent one). The error renders a `provision` block as `target.provision (sha256:<12 hex>)`, a fingerprint of the block, so it never echoes argv; agreement itself is decided on the full block.
- **Reuse.** Under `extends` a deriving stage's `target` is taken **whole**, a `provision` block included; a silent deriving stage inherits the base block. A deriving `provisioner` therefore replaces a base `provision` block rather than blending into a block that declares both. `target` is not a `defaults` key.
- **`target.stage_environment`** (optional boolean; ADR-115, #4019) opts the acceptance stage into a **per-stage environment**. With `true`, the runner allocates the stage its own block of 10 consecutive ports on the runner host and a namespace token, and exports three variables to the declared provisioner's provision **and** teardown commands (a named provisioner's, or `provision`'s argv) and to the acceptance agent:
  - `FISHHAWK_STAGE_PORT_BASE`, the first port of the block. The target listens on it; the block's other nine ports are the stage's for auxiliary services.
  - `FISHHAWK_STAGE_NAMESPACE`, a stable per-stage token. Prefix every database, schema, container, pid-file and cache name with it, so two concurrent stages never share state.
  - `FISHHAWK_STAGE_ID`, the stage id.

  The runner rebinds the declared target host to `<declared host>:<FISHHAWK_STAGE_PORT_BASE>` for the egress allow-list, the target-identity probe and the prompt's target URL, and releases the block only after teardown. The variables are runner-supplied and never declared in the spec. Any key other than `provisioner`, `provision` and `stage_environment` is rejected.
- **What an opted-in stage must declare.** Both validators refuse `stage_environment: true`, reporting at the stage's `target/stage_environment`:
  - with provisioner `none`, because an externally managed target cannot be moved to the allocated port (R1);
  - unless the stage's resolved egress (either the `egress` or the `permissions.network` spelling, after `extends`) lists **exactly one** target host whose host is `localhost` (ASCII case-insensitive) or the literal `127.0.0.1`, with a port 1–65535 (R2). Every other `127.0.0.0/8` literal, `::1`, a host without a port and any non-loopback host are refused, because the runner checks the allocated block free on exactly the loopback addresses the declared host dials (`127.0.0.1`, plus `::1` for `localhost`);
  - beside a `concurrency.groups` entry `{group: preview-target, scope: host}`, compared trimmed and lowercased, because an opted-in target is per-stage, which is ADR-094 D5's exit condition for that shared slot (R3). A repository-scoped group named `preview-target` stays legal.
- **Absent equals `false`.** `false` and an absent key are the same declaration: the fixed declared target, with the default admission set ADR-094 A8 gives it (`host:<host>:preview-target` beside capacity when its served targets address the host; see [Concurrency](#concurrency)), and R1–R3 never apply. The one-target-per-workflow rule compares the whole block, so every acceptance stage must also agree on `stage_environment` (`false` agrees with absent).
- **Admission.** The opt-in exempts the stage from the `preview-target` default (ADR-094 A8), and its own lease isolates it. No declaration removes a default group (ADR-094 A2 item 1), and no repository group is added in its place (ADR-115 A3.1). An opted-in acceptance stage holds its host capacity slot `host:<host>:capacity` and any repository groups it declares; because it neither takes nor can declare the host `preview-target` group, it does not serialize on the host's shared preview slot, so opted-in acceptance stages on one host run concurrently up to its capacity.
- **Minimum runner.** The opt-in needs a runner built from #4019's change or later, which advertises the `stage-environment` capability on the `X-Fishhawk-Runner-Capabilities` handshake. fishhawkd refuses an opted-in acceptance stage's prompt fetch from a runner that does not advertise it, with a 409 naming the capability, so the stage fails closed rather than provisioning at the fixed declared port without the preview-target slot. **Rollout:** do not land a repository's opt-in (setting `stage_environment: true` and removing its `{group: preview-target, scope: host}` declaration) until every runner on the host that can run that repository's acceptance stages carries the capability. The runner-side contract (port pool, lock directory, events and failure reasons) is in [the acceptance preview guide](../acceptance-preview.md).
- **Trust** (ADR-160 D2). For **`provision`**, the runner executes only argv the backend serves from the run's pinned spec; neither the candidate tree nor the runner environment can supply or change it. Pinning fixes the bytes, not their authorship: repository review and merge policy governs commands admitted from merged default-branch content, while an inline spec or a checkout-discovered spec can carry commands the run creator chose without that review. Execution is trusted host code: the credential-stripped gate environment, its own process group and bounded timeouts, but no filesystem or network isolation, so a hook can read what the runner's OS user can read. A spec-declared provisioner executes only under fishhawkd's per-repository entitlement plus the runner's supply (ADR-160 D3). For **`provisioner`**, a run's pinned spec can likewise come from a caller-supplied inline spec or a working-tree checkout, not only the base branch. That is safe because a name is pattern-bounded and resolves against commands the host operator registered: a hostile spec can choose among registered provisioners, choose `none` (still identity-gated as above), or name an unregistered one (which fails closed). On a shared host any run may select any registered provisioner; per-repository scoping is not provided.

The declared name reaches the runner on the acceptance stage's prompt response and the MCP surfaces on the stage read, both as `acceptance_provisioner`; the opt-in reaches the runner on the prompt response as `acceptance_stage_environment`.

#### Post-deploy acceptance (acceptance after deploy)

An acceptance stage may validate a **deployed environment** rather than a preview instance (E35.1 / #1598, ADR-053 verify-option A): it declares the earlier deploy stage's `deployment` artifact as an input. Worked example, validated by the backend and CLI test suites: [`examples/workflow-v2-release-acceptance.yaml`](examples/workflow-v2-release-acceptance.yaml).

```yaml
stages:
  - id: deploy
    type: deploy
    executor:
      delegate: {target: github_actions, workflow_ref: deploy.yml, git_ref: main}
    constraints:
      allowed_environments: [staging]   # staging-only — see rule 3
    produces:
      - artifact: deployment
  - id: verify
    type: acceptance
    executor:
      agent: claude-code
    inputs:
      - artifact: deployment             # longhand only; needs: [deploy] is rejected
        from_stage: deploy
    egress:
      target_hosts: [staging.example.com]
    produces:
      - artifact: acceptance
```

`deployment` is the one input artifact that is **consumer-bound**, so it is declarable longhand only — `needs: [<deploy stage>]` stays rejected with the no-default-artifact error. The backend validator applies four binding rules to each `deployment` input, in this order, after the input's `from_stage` has resolved to an earlier stage (an unknown or later referent reports the ordinary `from_stage` error first):

| # | Rule | Reported path | Message |
|---|---|---|---|
| 1 | the consuming stage is an `acceptance` stage | `…/inputs/<j>/artifact` | `deployment input is valid only on an acceptance stage, not a "<type>" stage (ADR-053)` |
| 2 | `from_stage` names a `deploy` stage | `…/inputs/<j>/from_stage` | `deployment input must come from a deploy stage; from_stage "<id>" is a "<type>" stage (ADR-053)` |
| 3 | that deploy stage's `allowed_environments` does not include `production` (case-insensitive) | `…/inputs/<j>/from_stage` | `acceptance stage "<id>" consumes the deployment of deploy stage "<id>", whose allowed_environments includes "<env>": post-deploy acceptance is staging-only and a production target is rejected (ADR-053 Decision 3). …` |
| 4 | the acceptance stage declares an egress allowance naming the deployed host | `…/stages/<i>/egress` | `an acceptance stage consuming a deployment artifact must declare egress.target_hosts naming the deployed environment host (ADR-053)` |

- **Rule 3 is ADR-053 Decision 3's production-host rejection, and its limit is stated:** a host string is not classified — nothing can tell from `staging.example.com` or `10.0.4.2:8443` whether it is production — so the deploy stage's **environment declaration is the signal**. Only the literal environment name `production` is recognised (in any letter case); an alias such as `prod`, or a production host listed in `egress.target_hosts` behind a deploy stage that declares only `staging`, is not detected. A deploy stage that declares no `allowed_environments` at all passes rule 3.
- **Rule 4** accepts either spelling — `egress.target_hosts` or `permissions.network` (normalized into the same field). Because a v2 egress declaration is valid only on an agent-executor stage, a post-deploy acceptance stage runs under an **agent** executor.
- All four are **backend-only** binding rules (like the other stage-binding rules): `fishhawk validate` checks the schema half — that `deployment` is an input-enum member — and the binding rules surface via `fishhawk_validate` (MCP) and at run creation. Below major 2 none is reachable: the frozen v1 input enum has no `deployment` member, so a v1 document declaring one fails at the schema.

**Sequencing contract.** A stage declared after a `deploy` stage is dispatchable **only once every earlier deploy stage in the run has `succeeded`**. While an earlier deploy is still in flight (`awaiting_deploy_approval`, `dispatched`, `running`, `awaiting_deployment`), or has `failed` or been `cancelled`, the later stage is **held `pending`**:

- the orchestrator does not dispatch it when the run advances — including the advance that follows a deploy approval, which parks the deploy at `awaiting_deployment`;
- the host-dispatch marker (`POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch`) refuses it with `409 dispatch_not_admissible` (reason `deploy_not_succeeded`) and leaves its state unchanged — in **both** admissible arms, a `pending` stage and one parked at `awaiting_host_dispatch` (E35.3 / #1600), so a stage re-parked without passing the orchestrator's hold is still held; an already-`dispatched` stage keeps its idempotent re-spawn answer; a stage-list read failure there refuses `500` (fail-closed);
- a **failed** deploy fails the run, and the acceptance stage never dispatches.

The hold keys on the stage **behind** a deploy, not on the acceptance type, so it also applies to a **second deploy stage**: behind a not-yet-succeeded first deploy, the second stays `pending` — it is not parked at `awaiting_deploy_approval` until the first has succeeded. Post-deploy acceptance is **staging-only** in E35 (ADR-053 Decision fork 3).

A `plan` stage holds the stages declared after it in the same way: none of them starts before the plan stage has `succeeded`, which includes its approval gate. The host-dispatch marker answers `409 dispatch_not_admissible` with reason `plan_not_succeeded`, or `earlier_stage_failed` if the plan stage failed.

An `implement` stage holds the stages declared after it while it is unfinished, also when it is reopened for a fix-up, a retry or a verify pass. In the other direction it is not reopened while a stage after it is at work: wait until that stage has ended. This is the dependency order within one run (ADR-115 D1), not a limit on concurrency. The host-dispatch marker answers `409 dispatch_not_admissible` with reason `implement_not_finished`; the held stage keeps its state and is dispatched as usual once the implement stage has finished.

**Deployed-target identity (E35.2 / #1599).** Before the acceptance agent spawns, the runner's identity gate probes the first declared target host's `/healthz` and compares its `git_sha` against the stage's expected head. For a post-deploy acceptance stage that expectation is the **deployed build's commit SHA**, read from the consumed deploy stage's `deployment` artifacts — never a PR head:

- **Source.** The artifact's `sha` (a full 40- or 64-hex commit SHA), else its `ref` when that is itself a full 40- or 64-hex SHA. The deploy reconciler fills `sha` from the polled delegate workflow run's `head_sha`, because its `ref` is the dispatch `git_ref` (e.g. `main`), a symbolic name the probe can never match. **Assumption:** the delegate pipeline deploys its own head commit. A pipeline that deploys a different build (an image tag passed as an input, say) makes the probe report **stale** — a fail-closed direction.
- **Fail-closed cases.** The expectation is EMPTY — and the runner and the dispatch verb refuse the stage pre-spawn with `acceptance_expected_head_unresolved` — when the deploy stage has no deployment record; the newest record is not `succeeded` (`rolled_back`, `failed`, `partial`); no succeeded record carries a full SHA (a symbolic `ref` only, or an abbreviated SHA); succeeded records name more than one distinct SHA (e.g. a different record posted after dispatch); the stage declares more than one `deployment` input; or the backend cannot determine whether the stage consumes a deployment at all (a run or stage read error, an unparseable spec, a stage that does not map to the spec). It never falls back to a reported PR head.
- **Stale vs verified.** A target serving a different `git_sha`, or a `-dirty` build, is **stale** (`acceptance_target_stale`, category C). A target serving a ≥7-char prefix of the deployed SHA is **verified**.
- **Unverifiable targets.** A deploy target that is not a fishhawkd build typically exposes no `git_sha` on `/healthz` (or no JSON `/healthz` at all). The gate classifies it **unverifiable**, logs `acceptance_target_unverified` and **proceeds** — the same warn-and-proceed posture as a preview target. Read the verdict honestly in that case: it is still bound to the recorded deployed SHA, but the probe did NOT confirm the host serves that build. Serve `git_sha` on `/healthz` to make the identity check bite.
- **Verdict binding.** A shipped `passed` verdict binds to the same deployed SHA, resolved only after the stage's dispatch anchor and episode-restart checks; an unresolvable deployed SHA clamps the verdict to `undecidable` (`head_unresolved`).

Acceptance stages that consume no `deployment` input keep the reported-head expectation unchanged.

**Failed post-deploy verdict: rollback offer (E35.3 / #1600, ADR-053).** When a failed verdict on an acceptance stage sequenced after a deploy stage triages to **class 1** (`failure_mode: error`, or a regressed replayed scenario accompanied by a failed criterion) or **class 4** (unitemized / works-as-planned dispute, or a scenario-only replay regression, #4873), triage records the paged disposition `rollback_offered` on `acceptance_triage_decided` instead of the default route:

- **Operator-gated, never auto-fired.** The offer takes no state transition and dispatches nothing. The operator rolls back explicitly — `fishhawk deploy rollback <run-id>` / `POST /v0/runs/{run_id}/deployment/rollback` — or arbitrates the verdict to keep the deploy. `rollback_offered` pages a human (the issue-thread ping names only the class and disposition), which also makes it arbitrable.
- **Payload.** The entry gains `rollback_offer: {deploy_stage_id, deployment_artifact_id, rollback_handle}`: the verified deploy, the deployment record the handle was read from, and the handle. The two record fields are empty when the deploy stored no forward record or no handle, or when the handle read failed (the reason says so); the offer still stands because the rollback endpoint re-reads the handle and refuses `500` with no dispatch on a read error.
- **Stored-handle selection.** Among the deploy stage's `deployment` records, rollback sub-action records (a `rollback_action`, or `outcome: rolled_back`) are ignored, and the **newest forward record that carries a non-empty `rollback_handle`** wins — so a pipeline callback carrying a handle beats a newer, handle-less reconciler record. The rollback re-dispatch carries it as the `github_actions` `workflow_dispatch` input `fishhawk_rollback_handle`, or as the webhook body's `variables.FISHHAWK_ROLLBACK_HANDLE`, **only when non-empty**: GitHub refuses an undeclared `workflow_dispatch` input (`422`), so a pipeline that returns a `rollback_handle` must declare `fishhawk_rollback_handle` under `on.workflow_dispatch.inputs`, and one that never returns a handle never sees it. The rollback's `202` body and `deployment_rollback_initiated` payload echo `rollback_handle` and `deployment_artifact_id`; `fishhawk deploy rollback --output json` does not carry those two fields yet.
- **Release shape only.** The offer fires only on a run with **no `implement` stage** — the release shape, where class 1 would otherwise degrade to `fixup_unavailable_paged`, so the offer strictly improves the outcome. A mixed workflow (an `implement` stage ahead of the deploy) keeps today's class-1 fix-up route and records no offer. A run with no deploy stage before the acceptance stage (`feature_change`) keeps every existing disposition.
- **Multi-deploy degrade.** The rollback endpoint is run-scoped and reverts the run's **first** deploy stage. When the deploy the acceptance verified (the nearest one before it) is a different stage (#2642), triage records `paged` instead, so it never offers a rollback that would revert another deploy.
- **Ordering and classes.** An acceptance stage that has not settled still records `unsettled_paged`. The offer is not an auto-route, so the acceptance re-run budget does not suppress it (`rerun_budget_exhausted` is not recorded over it). Class 2 keeps its re-run, class 3 (on a plan-less release run, any itemized assertion failure) its `paged`, and class 5 its terminal page.

## Permissions (`network` / `write` / `shell`)

The optional per-stage `permissions` block (E53.5 / #2228) is a **declaration-only** record of what a stage's agent is expected to do: the network destinations it reaches, the paths it writes, and its shell posture. It is **validated, audited and surfaced but not enforced until E51 (#2133)** — do not rely on it as containment; enforcement is a separate epic. It is valid on any **agent-executor** stage and rejected on a `human` or `delegate` executor, because a stage that runs no agent has no such declaration to make.

```yaml
- id: apply
  type: implement
  executor:
    agent: claude-code
  permissions:
    network:
      target_hosts:
        - api.internal.example.com:8443
    write:
      - "src/**/*.go"
      - "docs/**"
    shell: restricted
```

- **`permissions.network`** is a **spelling of `egress`**, not a parallel key: it carries the identical `target_hosts` grammar and is normalized into the stage's `egress` field at parse time, so an acceptance stage declaring `permissions.network` lands on the one enforced path exactly as `egress` does. Declaring **both** `egress` and `permissions.network` on one stage is a **validation error**, never a precedence rule — the quiet way to ship a silently-differing allow-list.
- **`permissions.write`** is a list of doublestar globs (`**` crosses `/`) naming the paths the agent is expected to write. They are validated and matched through the **same shared [path predicate](#path-predicate)** as `applies_to` and `escalations`, so the write dialect cannot drift.
- **`permissions.shell`** is a closed posture enum: `none`, `restricted`, or `unrestricted`.
- An empty `permissions: {}` is an authoring error (the schema requires at least one of `network`, `write`, `shell`).

The declaration is surfaced on the run-status read (`permissions[]`, each entry carrying an honest per-entry `enforced` flag — true only for an acceptance stage's network declaration) and recorded once per run as a `stage_permissions_declared` audit entry with an explicit `enforced: false` at the feature level.

## Concurrency

The optional per-stage `concurrency` block (#3964 / ADR-087; group sets ADR-094 D2/D3, #4240; host capacity and add-only default sets ADR-094 D4/D5 and Amendment A2, #4241; acceptance's `preview-target` default ADR-094 Amendment A8 and ADR-115 Amendment A3, #4650) adds a stage to one or more **concurrency groups** beside its default set (keyed on its type and, for acceptance, its served target hosts and per-stage environment opt-in): at most `limit` stages of one group hold a dispatch slot at once. Admission happens at the host-dispatch spawn marker (`POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch`). A dispatch that cannot get a slot is **queued, never refused**: the stage stays `awaiting_host_dispatch`, its stage reads carry a `concurrency` block with `status: awaiting_concurrency_slot`, the queue position and the current holders, and it is admitted when a holder settles, parks, or is released by the liveness backstop.

```yaml
- id: apply
  type: implement
  executor:
    agent: claude-code
  concurrency:
    limit: 2                  # widen the host implement group to two implements

- id: smoke
  type: acceptance
  executor:
    agent: claude-code
  concurrency:
    group: deploy-target      # adds a repository-scoped named group
    limit: 1

- id: apply-and-deploy
  type: implement
  executor:
    agent: claude-code
  concurrency:
    groups:                   # groups ADDED to the default set, admitted all-or-nothing
      - group: preview-target # built-in host group, at the host operator's limit (default 1)
        scope: host
      - group: deploy-target
        scope: repository
        limit: 1
```

`apply-and-deploy` holds four slots at once: `host:<host>:capacity` and `local-implement:<host>` (its defaults), plus `host:<host>:preview-target` and `spec:<owner/repo>:deploy-target`.

- **The default sets need no declaration.** Every host-dispatched (`runner_kind: local`) agent stage holds one slot of the **host capacity group** `host:<host>:capacity`, whatever its type. Beside it:

  | Stage | Default set |
  |---|---|
  | `implement` | `host:<host>:capacity`, `local-implement:<host>` (limit 1) |
  | merge-candidate verify-only pass (ADR-092) | `host:<host>:capacity`, `local-verify:<host>` (the host's governing verify limit, default 1) |
  | `acceptance` that ADR-094 A8 classifies local (not opted in, and its served target list is empty or holds a host-local entry) | `host:<host>:capacity`, `host:<host>:preview-target` (the host operator's governing limit, default 1) |
  | any other `acceptance` | `host:<host>:capacity` |
  | `plan`, an agent review, any other agent stage | `host:<host>:capacity` |

  **Acceptance's local classification (ADR-094 Amendment A8).** It reads what the server serves the runner for the stage: the `target.stage_environment` opt-in and the `egress.target_hosts` list, both taken from the workflow's **first** acceptance stage, as execution does. A spec that is absent or unparseable, an unknown workflow id, a workflow with no acceptance stage, and an absent `egress` block all count as local. A stage is exempt only when it is opted in, or when its list is non-empty and holds no host-local entry. The provisioner (a name, the legacy path or `none`) and a `deployment` input never change the result. The match is textual, with no DNS: each entry is trimmed and lower-cased, its port and one terminal dot are removed, and IP literals are compared as parsed addresses. A host is host-local when it is `localhost` or ends in `.localhost`; is in 127.0.0.0/8, or is `::1`, `0.0.0.0` or `::`; is `host.docker.internal`, `host.containers.internal` or `gateway.docker.internal`; or does not parse as an IP address and its last dot-separated label begins with a digit (`127.1`, `0x7f.0.0.1`). So two non-opted-in acceptance stages that serve `localhost:8090` serialize per host, across repositories, with no declaration. A stage that declares `{group: preview-target, scope: host}` resolves to the same set (the declaration deduplicates against the default), and no declaration removes the default. An `acceptance` stage that opts into `target.stage_environment` is exempt from the default and cannot declare the host `preview-target` group either, because its target is per-stage (ADR-094 D5's exit condition; see [Acceptance target](#acceptance-target-target)); it still holds its host capacity slot and any repository groups it declares.

  **A shared environment is declared (ADR-115 Amendment A3).** No default set adds a repository-scoped group: ADR-115 D2's repository-exclusive default is withdrawn, so an acceptance stage whose targets are all off the host holds `host:<host>:capacity` alone, whatever its provisioner. An acceptance stage that shares an environment with other runs declares a group that covers every participating run:
  - **A shared environment such as a staging deployment:** a repository-scoped `{group: <name>, limit: 1}`. The admitting stage's `limit` governs, so every participant names the same group at limit 1. It spans hosts within one account.
  - **A target on the host that A8 does not recognise as local** (the host's LAN address, or a custom or DNS-aliased name for it): `{group: preview-target, scope: host}`, which joins the stage to the default's group.
  - **A host-scoped group** `{group: <name>, scope: host}` takes the host operator's governing limit (built-in 1). It is exclusive only while that limit stays 1, and it does not cover a target reached from several hosts.
  - **What no declaration covers:** an environment shared across both repositories and hosts; a delegated deploy, or any other work outside host-dispatched agent stages, because declarations are inert there (see **Scope of effect** below); and participants in another account. These need coordination outside admission. No validator checks these obligations.

  So two local implement stages on one host never run at once, and the host's total runner count is bounded by its capacity. `<host>` is the label the dispatching client sends; a client that sends none lands in `local-implement:unknown` and `host:unknown:capacity`. The verify-only default deliberately keeps ADR-092 D3's host verify group rather than D5's per-base group (ADR-094 A2 item 5).
- **Host capacity is the host operator's.** The capacity limit comes from the server, not the spec or the request (ADR-094 Amendment A5): a valid `host_capacity` declared in the host dispatcher's fresh heartbeat for the run's account and the host label, else fishhawkd's `--default-host-capacity`, else **3**. The marker request's own `capacity` (an MCP process's `FISHHAWK_HOST_CAPACITY`, 1–64) is validated but does not size admission. The host implement group's host value is a `host_implement_limit` declared in that fresh heartbeat, else fishhawkd's `--default-host-implement-limit` (ADR-154 D2); it caps the group at the lower of the spec's value and the host value and never raises it. A spec cannot declare, resize or remove the capacity group.
- **Every other host group's limit is the host operator's too (ADR-094 Amendment A6).** `local-verify:<host>`, `host:<host>:preview-target` and any other `host:<host>:<name>` are each sized from the first of: the host dispatcher's fresh heartbeat `host_group_limits` entry for that group name (`verify` for `local-verify:<host>`; the dispatcher's `FISHHAWK_HOST_GROUP_LIMITS`), fishhawkd's `--default-host-group-limit <name>=<n>` / `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS`, else the built-in **1**. A verify limit above 1 is the host operator's statement that that many verify gates fit on the host (prefer container-isolated gates, `FISHHAWK_GATE_IMAGE`); a `preview-target` limit above 1 needs that many independent preview targets. `fishhawk_doctor`'s `host_capacity` rung reports each value and its source. No spec sizes these groups.
- **Every declaration adds.** No form removes a default group (ADR-094 A2 item 1).
- **Two forms, mutually exclusive.** The single-group shorthand `group`/`limit`: a stage that omits `group` declares the host implement group `local-implement:<host>` at the declared `limit`, which resizes the implement default on an `implement` stage (the way to widen or narrow it) and adds the group elsewhere. A stage that names a `group` adds that repository group at the declared `limit`; on an `implement` stage `local-implement:<host>` stays in the set at limit 1 (see **Running N implements at once** below). The set form `groups` lists groups to add; declaring `groups` beside `group` or `limit` is a schema error naming the conflicting field.
- **Running N implements at once.** The bare shorthand `concurrency: {limit: N}` on an `implement` stage is the only way to run N implements in parallel on one host, and it gives up a named group. A stage that names a `group` keeps `local-implement:<host>` at limit 1, a `scope: host` entry in `groups` carries no `limit`, and `groups` cannot be combined with the shorthand, so a named group plus a raised implement limit has no in-spec remedy (ADR-094 A2 item 6). The host value (a dispatcher's fresh `host_implement_limit`, else fishhawkd's `--default-host-implement-limit`) applies min(spec value, host value): it only lowers the implement limit and never raises it (ADR-094 A5 item 5, ADR-154 D2), so a stage that names a group still cannot run N implements. N is also bounded by the host's governing capacity on `host:<host>:capacity` (a fresh declaration, else fishhawkd's `--default-host-capacity`, else the default 3) and by that implement host value; for example, `limit: 5` on a default host runs at most 3. The gap is deliberate (Captain ruling 2026-11-27, #5623).
- **`groups`** is a list of 1–8 entries `{group, scope, limit}`. `group` takes the `group` pattern; `scope` is `host` or `repository` (required); `limit` is `1`–`64`, absent `1`, and is allowed on `repository` entries only.
  - **All-or-nothing.** A stage with a set holds a slot in every group at once or in none: if any group is full it queues in all of them and holds nothing.
  - **Strict per-group FIFO.** In each group G, a later waiter is refused while (i) an earlier live waiter on G belongs to a multi-group set, or (ii) no slot of G remains after reserving one per earlier live waiter. A single-group earlier waiter at limit 2 or more with a free unreserved slot blocks nobody, as before; head-of-line blocking is accepted over starving multi-group stages (ADR-094 Q2).
  - **The capacity group is exempt from rule (i).** On `host:<host>:capacity` only rule (ii) applies (Captain ruling 2026-11-20, #4241), and there an earlier live waiter reserves a capacity slot only while it is capacity-bound: every other group of its set would admit it now (ADR-094 Amendment A4). A waiter queued only on another group reserves nothing, so capacity blocks only when holders plus earlier capacity-bound reservations reach the limit. At capacity 3 with implement limit 2, two holding implements and any number of queued implements leave one capacity slot for a plan, acceptance or verify pass. Rule (i) still applies to every other group.
  - **Adds to the default set.** A `groups` list adds each entry to the stage's default set (ADR-094 A2 item 1, replacing A1 decision 5's replace rule). `{group: implement, scope: host}` on an implement stage names a group it already holds, so it changes nothing.
  - **Canonical keys (ADR-094 Amendment A1).** Host `implement` is `local-implement:<host>` and host `verify` is `local-verify:<host>` (the same groups the shipped defaults use); repository `<name>` is `spec:<owner/repo>:<name>` (the same group the shorthand `group` names); any other host group is `host:<host>:<name>`.
  - **Host-scoped groups are shared by every repository on the host.** That is a cross-repository trust boundary, so a repository's spec cannot set their limit: a `scope: host` entry carrying `limit` is refused, for any name, by `fishhawk validate` and by fishhawkd. The host implement group takes the host default limit (capped by the host value: a declared `host_implement_limit`, else fishhawkd's `--default-host-implement-limit`), the capacity group is sized by the server's governing value above, and `preview-target` and any other host-scoped group take the host operator's governing limit above (built-in 1). The shorthand `concurrency: {limit: N}` still sets the host implement group's limit, unchanged.
  - **`preview-target` is a built-in host group.** `{group: preview-target, scope: host}` is `host:<host>:preview-target`, for stages that share one host's preview target (D5's acceptance group). A non-opted-in acceptance stage that ADR-094 A8 classifies local already holds it by default, so declaring it there changes nothing; declare it on an acceptance stage whose on-host target A8 does not recognise, or on another stage type that drives the host's preview target. It is shared across every repository on the host, and its limit is the host operator's governing value above (a declared or fishhawkd-default `preview-target` entry, else 1).
  - **Host `verify` is reserved.** `local-verify:<host>` is reserved for server-decided merge-candidate verify passes and runner-executed specialist jobs, so an entry `{group: verify, scope: host}` is refused at that entry by `fishhawk validate` and by fishhawkd, with or without a `limit`. `{group: implement, scope: host}` stays declarable, and a repository-scoped group named `verify` is an ordinary repository group.
  - **Host `capacity` is reserved.** Every stage already holds `host:<host>:capacity`, so an entry `{group: capacity, scope: host}` is refused at that entry, with or without a `limit`. The match is on the canonical name, trimmed and lowercased; the schema pattern already refuses a case or whitespace variant in a document. A repository-scoped group named `capacity` is an ordinary repository group.
  - A duplicate `(scope, group)` pair in one set is refused.
- **Merge-candidate verify-only passes (ADR-092 D3, #4200).** A stage carrying a live merge-candidate verify-only pass is admitted through `{host:<host>:capacity, local-verify:<host>}` (at the host's governing verify limit, default 1) regardless of a declared group.
- **`group`** names a **repository-scoped** group: two stages naming the same group in the same repository share its slots across runs, and the same name in another repository is a different group. It matches `^[a-z0-9][a-z0-9._-]{0,62}$` (lowercase alphanumerics plus `.`, `_`, `-`; at most 63 characters).
- **`limit`** is an integer `1`–`64`; absent means `1`. When stages of one group declare different limits, the **admitting** stage's `limit` governs.
- An empty `concurrency: {}` is an authoring error (the schema requires at least one of `group`, `limit`, `groups`).
- **Scope of effect.** The block is honoured only for host-dispatched agent stages; on a stage dispatched any other way it is inert. It is **stage-level only** — it is not a `defaults` key, so it is never inherited from a file- or workflow-level `defaults` block.

## Gate container (`gate_container`)

The optional `gate_container` block (E51.3 / #2136; ADR-063) declares the container a stage's **gate commands** run in — the `verify` command, the `diff_coverage` measurement and the auto-format absorb all reach the same seam, so all of them run in it. It is declarable at **workflow** level and **per stage**.

```yaml
workflows:
  feature_change:
    gate_container:                         # workflow level: every stage's gates
      image: ghcr.io/org/gate@sha256:4f1c...e9   # digest-pinned registry image
    stages:
      - id: apply
        type: implement
        executor:
          agent: claude-code
        gate_container:                     # stage override: an in-repo build
          dockerfile: build/gate/Dockerfile
          context: build/gate
```

**Shape — exactly one source.** The block carries a registry `image`, **or** an in-repo build declared as `dockerfile` **and** `context` together. `image` beside either build key, a `dockerfile` without its `context` (or the reverse), and an empty `{}` are schema errors at the block's path. `image` is a docker-style reference, optionally digest-pinned (`name@sha256:<64 lowercase hex>`), at most 512 characters. `dockerfile` and `context` are **repository-relative** paths: no leading `/`, no `..` segment (`context: .` is the repository root). The block is closed: the key `services` is **reserved** for daemon-dependent gates (#2137, today the runner's `FISHHAWK_GATE_SERVICES`) and is rejected until that lands. v0 and v1 reject the key outright.

**Precedence, highest first:** the stage's `gate_container` > the workflow's `gate_container` > the runner's `FISHHAWK_GATE_IMAGE` > the `clone-sandbox` / `clone` fallback. The stage is resolved by **identity**, not by type, so two stages of one type may declare different images, and a retry or recovery child resolves to the declaration of the stage it re-runs. The backend echoes the effective block, and whether it came from the `stage` or the `workflow`, on the stage prompt; the runner applies it.

**Reuse.** A workflow-level `gate_container` is **not** inherited through `extends` (no workflow-level key is — the same rule as `applies_to` and `schedule`), and `gate_container` is **not** a `defaults` key. A base **stage's** block is inherited like any other stage key, under the **source rule**: when the deriving stage's block names any source key (`image`, `dockerfile`, `context`), the base block's source keys are dropped first, so a base `{image}` overridden by a deriving `{dockerfile, context}` resolves to exactly the deriving build rather than a blended two-source block. A deriving stage that is silent inherits the base block whole.

**Image policy (applied by the runner, per `FISHHAWK_DEPLOYMENT_PROFILE`).** The operator-chosen `FISHHAWK_GATE_IMAGE` is exempt from this policy; a declared block is not.

| Declared | `local` / `self-hosted` | `hosted` |
|---|---|---|
| `image`, digest-pinned | allowed | allowed only when it matches the operator allowlist |
| `image`, tag-only | allowed with a warning | **refused** |
| `image` off a configured allowlist | **refused** | **refused** |
| `dockerfile` + `context` | allowed (`FISHHAWK_GATE_BUILD=deny` disables) | **refused** unless `FISHHAWK_GATE_BUILD=allow` **and** an allowlist is configured |

The allowlist (`FISHHAWK_GATE_IMAGE_ALLOWLIST`) is validated at runner startup; its entry grammar is in `runner/internal/gateiso/README.md`. A refusal is a category-C gate failure naming the rule — never a fallback to `FISHHAWK_GATE_IMAGE`, and never routed to the fix agent.

**Pull semantics.** A declared `image` must be **pullable from a registry**. The runner pulls it explicitly before the gate, under its own timeout and outside the gate's timeout, with the container runtime CLI's **own** credential store on the runner host — Fishhawk passes no credential and the spec cannot carry one. A pinned reference is pulled only when absent and run by that pin; a tag-only reference is always pulled and then run by the resolved `name@<digest>`, so a concurrent retag cannot change what runs. Any pull or inspect failure, timeout, registry outage or missing digest fails the gate category C. **A local-only image cannot be declared as `image`:** a tag-only reference that cannot be pulled fails category C with a named reason telling the operator to declare it as `dockerfile` + `context`, or to set it as the runner's `FISHHAWK_GATE_IMAGE`.

**In-repo builds.** The build context is the **committed** tree at the gate's head SHA, materialized from git — uncommitted and untracked working-tree files never enter a gate image — with `.dockerignore` applied to what is sent. The image is tagged by a content digest derived from the git tree hash of `context`, the `dockerfile` blob hash at that SHA and the `.dockerignore` effect, so every gate kind and every clone of one commit hits one cached image, and a mode-only change rebuilds. `RUN` steps build with `--network=none`; base images are pulled through the daemon. Before any build the runner statically scans the Dockerfile — instructions case-insensitively — and refuses, category C with a named reason: a control character other than tab and newline, a bare CR, or non-ASCII whitespace (the builder also separates an instruction from its arguments on a vertical tab, form feed or CR, so only space and tab may); a line whose first word is not a Dockerfile instruction; a quoted or backslash-escaped `--flag`; any non-ASCII character on an instruction line (keep it in a comment or a heredoc body — the builder's flag lexer splits a word on some UTF-8 bytes, so `target=/tà--mount=from=<image>` is a second mount to it); a parser directive that can select a build frontend (`# syntax=`, `// syntax=`, a JSON first line) or any other leading directive it does not recognise as harmless; an `ADD`/`COPY` source that is not a plain, clean, relative in-context path (a `$`, `://`, `@` or `.git`, a host-like first component, or an scp-like `x:y`); `RUN --network=` anything but `none`; `RUN --security=insecure`; and, under `hosted`, `RUN --mount=type=cache`. With an allowlist configured every base — each `FROM`, `COPY --from=<image>` and `RUN --mount=…,from=<image>` — must pass it (and be digest-pinned under `hosted`); a variable-bearing base is refused there because it cannot be checked statically. `COPY --from=<n>` names stage `n`, but a digits-only `RUN --mount from=` names an **image** (`from=0` is `docker.io/library/0`), so it is checked as a base. Two separate bounds apply, both outside the gate timeout: reading and materializing the committed source share 20 minutes, and the build itself gets its own 20 minutes. Build tags accumulate one per distinct content digest and carry the label `fishhawk.gate-build=1`; prune them with `docker image prune -a --filter label=fishhawk.gate-build=1`. Prefer a **narrow** `context`: `context: .` hashes the repository root, so every commit is a new digest and a new build.

**The image contract.** A gate image is run with no Docker socket inside, as a non-root user (`--user`, or `--userns=keep-id` under rootless podman), with its entrypoint reset and the gate argv exec'd as given (a committed-tree verify gate's argv runs behind the runner's `sh` launch-marker wrapper, which the verify command's own `sh -c` already requires), `--network=none`, `--cap-drop=ALL`, `no-new-privileges`, the mount guard and per-exec caches, and `GOPROXY=off` — so the toolchain the gate needs must already be in the image.

**Evidence.** The stage's `gate_isolation` evidence records the image source (`stage`, `workflow`, or the operator env), the resolved digest or built image id, and the build-context digest of the **final deciding** gate, plus a count of distinct images when one stage ran more than one. A declaration the runner could not honour (no safe container runtime under `auto`, or an explicit `clone` / `clone-sandbox` mode) runs the fallback with a warning and a `declared_unhonored` marker in `local` / `self-hosted`, and is refused in `hosted`.

**Honest limits.** The static scan is a deny-by-default guard over the Dockerfile text, not a sandbox: `RUN` steps run as root inside the build, a base image's `ONBUILD` triggers are not visible to it, and outside `hosted` BuildKit cache mounts persist on the daemon across builds (an accepted limit there). **Without `FISHHAWK_GATE_IMAGE_ALLOWLIST`, build bases are pulled with whatever credentials the runner's pinned docker config holds:** a declared build's `FROM` / `COPY --from=` / `RUN --mount from=` references are unconstrained, so the Dockerfile can reach any registry host (an egress channel, with data encodable in the image name) and, only under an operator `FISHHAWK_GATE_DOCKER_CONFIG` (the default config carries no credential, #4046), read any private image that config holds credentials for. Configure the allowlist (or `FISHHAWK_GATE_BUILD=deny`) on any runner whose container runtime holds registry credentials. A Dockerfile in the repository is writable by the agent that authors the change, so a build declaration protects the **host**, not the verdict. Daemon-dependent gates and `services` stay with #2137. Runner contract: `runner/internal/gateiso/README.md`.

## Executor

`executor` is a `oneOf` over three mutually exclusive branches. Exactly one of `agent`, `human`, `delegate` is declared, and each branch is closed — a key from another branch is a schema error, not a tolerated extra.

### The `agent` branch

```yaml
executor:
  agent: claude-code        # provider id; claude-code (default), codex, or antigravity
  model: claude-opus-4-8    # optional; per-stage model override
  agent_version: ">=2.1 <2.2" # optional; semver comparator RANGE
  reasoning_effort: high    # optional; low | medium | high | xhigh | max
  timeout: 20m              # optional; per-stage wall-clock cap
  agent_self_retry: false   # optional; default false (ADR-023)
  verify:                   # optional; in-band test gate
    command: 'scripts/test verify'
    timeout: 10m
    max_iterations: 0
    scoped_prepass: auto    # optional; auto | always | never
```

- **`agent`** — a free-form string the runner resolves to a coding-agent adapter. Three providers ship: `claude-code` (the default — Anthropic's Claude Code CLI, reading `ANTHROPIC_API_KEY`), `codex` (the OpenAI Codex CLI, reading `OPENAI_API_KEY`), and `antigravity` (the Google Antigravity CLI `agy`, reading `GEMINI_API_KEY` or local host Google Account login, ADR-162). An unknown id fails the stage category-A before the agent is invoked.
- **`model`** — a per-stage model override, one rung of the implement-model resolution ladder (lowest precedence first): deployment default < `executor.model` < the plan artifact's `model_recommendation` < the operator's gate decision. The highest non-empty rung wins; an empty resolved model spawns the agent on the deployment default. The resolved model is validated against the deployment's per-adapter allowed-model set at the approval gate, and an unknown model is rejected there, naming its source.
- **`timeout`** — a Go duration string; the highest rung of the [stage-timeout precedence](#policymax_stage_runtime).
- **`agent_self_retry`** — opt-in (default `false`, per ADR-023): the agent may perform one self-initiated retry when it detects a recoverable failure, before the workflow's `on_ci_failure` policy applies.
- **`agent_version`** — see [Agent version compatibility](#agent-version-compatibility) below.
- **`reasoning_effort`** — `low | medium | high | xhigh | max`; a per-stage reasoning-effort pin (E28.5 / #3896) for any agent stage (plan, implement including fix-up passes, acceptance). Today it has a single rung — this spec value; there is no deployment default and no gate override. The backend resolves it for the dispatched stage and returns it on the stage's `/prompt` and `/prompt-render` responses as `reasoning_effort` + `reasoning_effort_source`; for the implement stage it is also stamped on the `model_resolved` audit entry the approval gate already writes (a plan stage's effort is observable on its prompt response only — the gate mints no new plan `model_resolved` entry for it). The runner passes it verbatim: `claude-code` and `antigravity` as `--effort <effort>`, `codex` as `-c model_reasoning_effort=<effort>`. Absent = today's spawn, byte-identical (no effort flag; the agent's own default). It is a pass-through: not every model accepts every level, and the agent CLI/API rejects a level its model does not support. A CLI too old to know the flag fails at startup — declare `agent_version` as the loud pre-spawn guard. Inheritable from `defaults.executor` like any other agent-branch key.

### The `verify` gate

An in-band test gate that fires after the agent exits cleanly and before the bundle is committed. When `verify` is absent the gate is skipped.

| Field | Meaning |
|---|---|
| `command` | Executed via `sh -c`. Classified by exit code per the [verify exit-code contract](#verify-exit-code-contract): only `0` passes, `75` and `73` mean the change was NOT judged, and any other non-zero exit is a category-A failure. |
| `timeout` | Go duration string; defaults to 10 minutes when absent. Bounds each verify execution, and also sizes the stage's per-gate-phase budget (below). |
| `max_iterations` | Verify-fix loop budget, integer `>= 0`, default `0`. |
| `scoped_prepass` | When the runner's scoped verify pre-pass runs inside the verify-fix loop: `auto`, `always` or `never`. Optional and advisory; see [Scoped pre-pass](#scoped-pre-pass-scoped_prepass) below. |

`max_iterations: 0` is a single-shot demote-on-failure gate. A value `> 0` enables a bounded evaluator-optimizer fix loop against the committed scope-only tree, capping total verify-fix agent invocations across the stage at that value. The runner captures combined stdout and stderr into a `verify_run` bundle event (`command`, `exit_code`, `output`, `outcome`) so an operator can see why the gate failed without re-running it. The gate fires only when the agent itself succeeded — re-running the tests against a broken working tree would be misleading.

**Two budgets (#4023).** `executor.timeout` bounds each agent invocation only: the initial pass, every verify-fix re-invoke and a base-rebase re-invoke each get it afresh, and the time the verify gate spends never counts against it. Each GATE phase (the stretch after an agent invocation exits, up to the next invocation or the push) gets its own budget of `17 × verify.timeout` of verify-execution time. 17 is the runner's enumerated maximum of verify executions one gate phase runs: the scoped and full forms of an iteration plus every in-place absorb and re-run, and the strict re-verify before push with its re-runs. Only time spent executing the verify command is charged. Each verify's timeout is clipped to what remains, and an exhausted gate budget ends the stage category C with a reason beginning `verify gate timed out` that names the gate budget, retryable in place. The worst-case wall clock is therefore bounded by `(max_iterations+1) × executor.timeout` of agent time plus `(max_iterations+1) × 17 × verify.timeout` of verify time, plus the uncharged runner plumbing between them. The runner reports the current phase, its elapsed time and the gate budget left on the stage-progress ingest, so stage health reads the current phase's remaining budget instead of `executor.timeout` minus the stage's age.

A workflow declaring the `verification_reported` required outcome **must** configure `verify` on that stage, or the outcome can never be satisfied.

#### Verify command environment

The runner supplies test-concurrency settings to repository verify commands.
A command that uses them can schedule its tests within the gate's resource
budget. The settings also apply to repositories with their own test wrapper.

- `FISHHAWK_TEST_OVERLAP` selects sequential test groups (`0`) or permits
  independent groups to run concurrently (`1`). The runner trims surrounding
  whitespace and defaults an unset or empty setting to `0`. Any other value
  fails runner startup. The runner pins the selected value on every gate,
  including the working-tree gate, overriding inherited and extra environment
  values. Fishhawk's `scripts/test` uses `1` to permit overlapping module lanes.
- `FISHHAWK_TEST_P` is a positive integer for package parallelism
  (`go test -p` in Fishhawk's wrapper). For a container gate with a CPU limit
  of C cores, the runner supplies `min(4, max(1, floor(C/2)))`. It keeps a
  smaller positive integer already in the gate environment. Missing, malformed
  or non-positive values take the derived value. Without a CPU limit the
  runner derives no value, including for a memory-only limit. The reference
  wrapper defaults an unset or empty value to `4`.

#### Scoped pre-pass (`scoped_prepass`)

Inside the verify-fix loop, the runner can run a **scoped** verify (only the touched Go packages, passed to the command as `FISHHAWK_VERIFY_PACKAGES`) before the full one. The scoped form is a fast pre-pass. The full form always decides. `scoped_prepass` (E118.30 / #6000; the #5693 modes) selects when the pre-pass runs on an iteration with a non-empty package set:

| Value | Pre-pass runs on |
|---|---|
| `auto` (the default) | verify-fix iterations only, after a fix agent re-invoke. The first iteration and its in-place re-runs run the full form once. |
| `always` | every iteration (the pre-#5693 shape). |
| `never` | no iteration: every iteration runs the full form once. |

- **Precedence (ADR-161 D6).** The spec value wins, with demand source `spec`. When the spec is silent, the runner falls back to the deprecated `FISHHAWK_GATE_SCOPED_PREPASS` host variable, with source `host_fallback`. That fallback logs one `config_deprecated_source` line naming the variable and this field, never the value. With neither set, the product default `auto` applies, with source `default`. A malformed host value still fails the runner at startup, as before.
- **Owner.** Repository demand (ADR-161 D1): how much pre-verification the repository's own fix loop pays for.
- **Advisory.** The pre-pass is an optimisation, so the field ships no runner capability token and no prompt refusal. An older runner ignores the key and applies its host value or `auto`. It reports no source, so the backend records `unreported` for the stage, never `spec`.
- **`unreported` on a gate-less implement stage is expected.** The runner resolves the field only on an implement stage that configures `verify`. An implement stage with no `verify` command reports no source, so the backend records `unreported` for it. There, `unreported` does not mean an older runner.
- **Level.** The backend serves the stage's resolved executor, after `defaults` and `extends`, which keeps no provenance. A value inherited from `defaults.executor.verify` therefore reports level `stage`, not `workflow`.
- **Inert outside the loop's ordinary iterations.** It changes nothing at `max_iterations: 0` (the single-shot gate), in the strict re-verify before push, in a decomposition child's slice gate (one verify per gate decision, see [Verify exit-code contract](#verify-exit-code-contract)), on an empty package set, or for a `command` that ignores `FISHHAWK_VERIFY_PACKAGES`.
- **Unknown members refuse; extend runner-first.** Both validators accept only the three members above, so a runner is served an unknown member only when fishhawkd's schema is newer than the runner. A runner that knows this field refuses such a stage before any worktree, lock or agent, with `runner_failed` `reason=config` naming the field, the served value, the accepted members and the remedy: correct the spec value, or upgrade the runner if the member is newer. It never falls back to the host value or `auto` after that refusal (ADR-161 D2 item 5). So a future member needs a runner-first rollout: upgrade every runner before any spec declares it.
- **Rollback.** Reverting fishhawkd past this field's schema first requires draining or cancelling every run pinned to a spec that declares `executor.verify.scoped_prepass` (ADR-161 D6 step 5).

#### Verify exit-code contract

The runner classifies a verify run by its **exit code**, not by scraping its output (#4022). The contract is project-agnostic — any `command` may use it — and the two reserved codes are sysexits(3)'s.

| Exit | Meaning | Runner behaviour |
|---|---|---|
| `0` | passed | The only passing exit; the tree is verified. |
| `75` (`EX_TEMPFAIL`) | infrastructure or temporary failure; the change was NOT judged | Re-run in place, bounded. Never routed to the verify-fix agent and never spends a fix iteration. Still `75` at the bound: the stage ends category C (retryable in place), reason lead `verify_infra_tempfail`. |
| `73` (`EX_CANTCREAT`) | the command could not acquire its shared verify lock; the change was NOT judged | Re-run in place, bounded; never routed to the fix agent. Still refused at the bound: category C, reason lead `verify_lock_contended`. |
| any other non-zero | the change failed | The single-shot gate fails; with `max_iterations > 0` it is the verify-fix loop's input. |

- **Applies at every committed-tree verify site**: the verify-fix loop, the single-shot gate, the strict re-verify before push, reverify-resume and the merge-candidate verify (where `75`/`73` read as not executed, never as a red tree).
- **Decomposition children (#5498).** A decomposition child's non-fix-up implement stage runs one verify per gate decision, scoped to the slice's reverse-import reach when the [verdict-transfer surface](#verdict-transfer-verdict_transfer) allows it, instead of a scoped pre-pass plus a full re-verify. The parent's fan-in merge-candidate pass is the full verify and the merge precondition. Any path the gate cannot classify widens it to full. Child fix-ups and the strict re-verify before push stay full.
- **Container launch failure (ADR-102 A1, #5408).** On the container gate path the runner execs the verify argv behind a launch-marker wrapper that prints a per-exec runner nonce line before it starts the command. A runtime exit of `125`, `126` or `127` with no marker line means the command never started, so the change was NOT judged. The implement gates (the verify-fix loop, the single-shot gate, the strict re-verify before push and reverify-resume) end category C and never call the fix agent. The merge-candidate verify reports `not_executed` / `verify_gate_launch_failed` and routes no fix-up. The same codes after the marker are the command's own status: the change failed. Host paths are unchanged.
- **Container OOM kill (ADR-102 A2, #5807).** Applies only on a memory-bounded runner (`FISHHAWK_GATE_MEMORY` set). The runner keeps the gate container after exit (no `--rm`, label `org.fishhawk.gate-container=1`) and removes it itself. After a launched (marker present), non-timed-out exec with a non-zero exit, it reads the runtime's own `State.OOMKilled` for the gate container and, when one is provisioned, its Postgres service container. The read is out of band of the command's output, and an exit `0` is never inspected (A2.1). An affirmative `true` means the gate reached no verdict, and it takes precedence over the exit code, `75` and `73` included. The implement gates (the verify-fix loop, the single-shot gate, the strict re-verify before push and reverify-resume) end category C with reason lead `verify gate OOM-killed:` naming `FISHHAWK_GATE_MEMORY=<value>`. They never call the fix agent and never re-run in place (A2.2). The runner declares `no_verdict: oom_killed` on that committed-tree `verify_run`, so the backend's trace-time arm records the stage row category C `verify_gate_no_verdict:` and names the `FISHHAWK_GATE_MEMORY` remedy. The merge-candidate verify reports `not_executed` / `verify_gate_oom_killed` and routes no fix-up. A `diff_coverage` measurement whose gate is OOM-attested reports outcome `not_measured` (see [`diff_coverage`](#diff_coverage)). `false`, a failed read or unparsable output keeps the existing classification, and `signal: killed` text or exit `137` alone is never attestation (A2.3). Unbounded runners keep the same argv and run no read (A2.4). The unmarked container execs read the same attestation on any non-timed-out non-zero exit, before their output (ADR-102 A3): a counterfactual run or its control-built `go list` records `error` / `test_command_failed`; a fan-in package records `error` / `gate_oom_killed`, so the job is `inconclusive`; a crosscheck `go_test` probe records `error` / `gate_oom_killed`, so the crosscheck is `inconclusive` / `probe_error`, even when real FAIL lines coincide. None of them is ever a pass. A runtime that does not report a child or service OOM keeps the existing reading (A2.5). An OOM-killed #4229 scoped flake-absorb re-run keeps the earlier full verify's category. An OOM-attested re-run that shares its head or tree with an earlier executed red keeps stage-row category B under #5812's guard, even though the runner reports C (A2.6).
- **Only an explicit pass passes.** A verify outcome counts as `passed` only when it IS `passed`; anything else is not a pass (#3983). An attempted gate whose run reports `skipped` (its throwaway checkout could not be prepared) is re-run once, then ends category C with reason lead `verify_gate_skipped` — no verified tree, no fix agent. A gate that cannot stage, commit or resolve the scope-only tree never ran the command, so it also ends category C with the same lead, without the re-run (#5172). A stage with no scope changes still skips the gate as a no-op.
- **Text signatures remain a fallback.** For a tool that cannot set an exit code, the runner still recognises a fixed set of infrastructure-failure signatures in a failed verify's output and absorbs them as before. Declaring project-specific signatures in this spec is not available yet (#4022 Proposal 2, deferred).
- **Collision residual.** A `command` whose own red tree exits `75` or `73` steers that red to category C instead of the fix agent. It is never read as a pass: a push still needs an exit `0`. Wrap such a tool so its failures exit `1`. On the container gate path docker and podman return the contained command's status for every code but their own `125`/`126`/`127`, so `75` and `73` survive; those three are read through the launch marker, never by code alone.
- **This repository's `scripts/test verify`** (and `verify --in-gate-image`) exits `73` on every verify-lock refusal — the shell-kind immediate refusal, the runner-kind refusal after its wait budget, the retaken-after-displacement refusal and the never-settled bail-out — and exits `75` when its lint leg's host-toolchain precondition finds only host or gate-image tool mismatches against coherent pins (`scripts/check-gate-image --host` exit `3`: a stale gate image or host Go after a pin bump, printed as `host_toolchain_mismatch` and, inside the gate container, `gate_image_stale` naming the image, #5453); a pin-file defect the diff caused still exits `1`. `scripts/check-frontend` exits `75` on missing offline tools or cache. Long form: `scripts/README.md` § "The verify lock" and § "Lint".

### The `human` branch

```yaml
executor:
  human: true
```

The stage blocks on a person. The branch declares `human` and nothing else — `unevaluatedProperties: false`, so `model`, `timeout`, `verify`, `agent_self_retry`, `agent_version` and `reasoning_effort` are all schema errors here, and a `defaults.executor` fragment of any shape is dropped rather than grafted on (see [the executor branch rule](#the-executor-branch-rule)).

### The `delegate` branch

Deploy stages only. `executor.delegate` names the external pipeline via a `target` discriminator:

| `target` | Required | Optional | Meaning |
|---|---|---|---|
| `github_actions` | `workflow_ref` | `git_ref` | Dispatch a GitHub Actions workflow via `workflow_dispatch`. `workflow_ref` is the workflow file or id (e.g. `deploy.yml`); `git_ref` is the branch, tag or sha to dispatch against — absent means the provider default. Requires a GitHub App installation on the run (`installation_id`); a run created for GitLab has none, so the deploy stage fails at trigger time with a message naming `webhook` (#3465). |
| `webhook` | `url` | `secret_env`, `secret_header`, `secret_field` | POST the deploy trigger to a generic webhook endpoint. Forge-neutral — the deploy path for GitLab-created runs ([docs/deploy/gitlab.md](../deploy/gitlab.md)). The three optional fields are the **secret channel** (E45.57 / #3497), below. |

#### Webhook secret channel

Never put a credential in `url`: the URL is committed with this document and recorded verbatim in audit payloads. Declare the credential's **name** instead and fishhawkd resolves its value at dispatch:

- `secret_env` — the name of an environment variable (`^[A-Za-z_][A-Za-z0-9_]*$`) read from **fishhawkd's own process environment** at deploy dispatch — the process that runs `fishhawkd`, not the runner host or the MCP host. The value is never in this document. Unset **or empty** at dispatch fails the deploy stage category C with a `deployment_dispatch_failed` row naming the **variable**, before any request leaves the process. On rollback the same refusal is a `502 rollback_dispatch_failed` naming the variable.
- `secret_header` — the request header that carries the value. Defaults to `PRIVATE-TOKEN` (GitLab's access-token header) when `secret_env` is set and `secret_field` is not.
- `secret_field` — a **top-level JSON body key** that carries the value instead of a header (GitLab's pipeline-trigger `token`).

The schema enforces that neither `secret_header` nor `secret_field` may be declared without `secret_env` (`dependentRequired`) and that the two placements are mutually exclusive (`not: {required: [secret_header, secret_field]}`). Both the CLI and the backend apply those.

**Two further rules are enforced SERVER-SIDE at run admission (`POST /v0/runs`) ONLY — `fishhawk validate` is schema-only and ACCEPTS such a spec:**

1. `secret_env` MUST NOT start with `FISHHAWKD_` or `FISHHAWK_` — Fishhawk's own configuration namespace. A committed spec naming `FISHHAWKD_DATABASE_URL` would otherwise exfiltrate fishhawkd's own credentials to an arbitrary URL. (The JSON Schema cannot express a negative prefix: the validator compiles `pattern` with Go regexp, which has no lookahead.)
2. `secret_field` MUST NOT be one of the **reserved trigger-body keys** the POST already writes — `fishhawk_run_id`, `fishhawk_stage_id`, `fishhawk_rollback`, `repo`, `workflow_id`, `variables` (`spec.WebhookReservedBodyKeys`). The correlation marker would be overwritten silently otherwise; for `fishhawk_rollback` the receiver would lose the rollback/forward distinction.

**Wire shape and two intentional tightenings (accepted for every webhook target, not only GitLab).** The trigger body carries the flat correlation keys as before **plus** an additive `variables` object (`FISHHAWK_RUN_ID`, `FISHHAWK_STAGE_ID`, `FISHHAWK_REPO`, `FISHHAWK_WORKFLOW_ID`, and `FISHHAWK_ROLLBACK: "true"` on rollback, plus `FISHHAWK_ROLLBACK_HANDLE` on a rollback when the deploy stored a `rollback_handle` — see [Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy)) so a GitLab pipeline trigger targeted directly receives them as CI variables — a relay decoding into a struct ignores it; one validating with `additionalProperties: false` must admit it. And fishhawkd **never follows a redirect** from the target: a 3xx fails the stage (or the rollback) carrying **only the status code** — never the `Location` header, never the response body — and an unparsable `Location` is reported as the fixed error class `redirect_parse`. A target that previously relied on fishhawkd following a 3xx now fails with that status. Transport failures are reported by class (`timeout`, `dns`, `connection_refused`, `tls`, `redirect_parse`, `other`) plus the committed `url`, and the resolved value is redacted from every reason, detail, error and log line. The `deployment_dispatched` / `deployment_rollback_initiated` payloads record `secret_env` and `secret_placement` (`header` | `body`) — names only.

```yaml
executor:
  delegate:
    target: webhook
    url: https://gitlab.example.com/api/v4/projects/42/trigger/pipeline?ref=main
    secret_env: DEPLOY_TRIGGER_TOKEN
    secret_field: token
```

### Agent version compatibility

`agent_version` declares the semver comparator **range** of agent CLI versions a workflow was validated against, on two surfaces: the executor's agent branch, and each entry of `reviewers.agents[]`. Absent on both surfaces means **no constraint**.

**It is a range, not an exact pin.** CLIs release near-daily; the binary pin stays a host concern via the `FISHHAWK_AGENT_BIN` / `FISHHAWK_CODEX_BIN` / `FISHHAWK_ANTIGRAVITY_BIN` overrides. A value is a space-separated AND list of comparators, each an operator (`>=`, `>`, `<=`, `<`, `=`, `==`) immediately followed by a 1-to-3-part dotted version (`2`, `2.1`, `2.1.5`; partial bounds zero-pad, so `>=2.1` means `>=2.1.0`). Examples: `">=2.1 <2.2"`, `"=3.0.1"`. A malformed range is rejected by the semantic validator at parse time, not silently accepted.

The comparison extracts the first semver token from the probed version string, so `"2.1.5 (Claude Code)"` compares as `2.1.5`. Behaviour per outcome:

| Resolved CLI version | Result |
|---|---|
| in range | dispatch proceeds |
| out of range | the stage fails loudly **pre-spawn** (category C) with an `agent_version_mismatch` log naming the range and the resolved version; the agent never runs |
| unprobeable (no extractable token) | an `agent_version_uncomparable` warning, then proceed |

The reviewer-side range is **codex-only**: the backend probes the codex reviewer CLI before dispatch and fails the review dispatch on an out-of-range version. The anthropic (SDK) and claudecode adapters take no CLI version and ignore the field.

## Reviewers

The `reviewers` block declares who must weigh in before a stage advances (ADR-027). It is declarable on any stage type but has runtime effect on `plan` and `implement` stages — the implement-review loop reuses the same config and the same authority semantics.

```yaml
reviewers:
  authority: advisory             # optional; advisory | gating; absent -> count-derived default
  agents:
    - provider: anthropic         # anthropic | claudecode | codex | antigravity
      model: claude-opus-4-8      # optional; empty -> the provider's deployment default
      reasoning_effort: high      # optional; codex, claudecode, and antigravity
      agent_version: ">=0.30 <0.31" # optional; codex-only
      optional: false             # optional; default false
    - provider: codex
      optional: true
  human: 1                        # integer >= 0; default 0
  review_timeout: 10m             # optional; this stage's review-budget floor
  conventions: [backend]          # optional; plan / implement only; names review_conventions entries
  personas: [security]            # optional; plan / implement only; names reviewer_personas entries
```

- **`agents`** — one entry per agent reviewer, minimum one entry when the key is present. The effective agent count is `len(agents)`; there is no bare integer count at major 2.
- **`provider`** — required per entry, and must be configured in the deployment (`FISHHAWKD_ANTHROPIC_API_KEY` / `FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER` / `FISHHAWKD_ENABLE_CODEX_REVIEWER` / `FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER`). Those env flags are **capability gates** — "is this provider available here" — not policy switches that override the spec.
- **`model`** — the reviewer's model; empty means the provider's deployment-configured default. The self-review guard runs per invocation against each reviewer's returned model: if it matches the plan's own generating model the server logs a warning and does not block.
- **`reasoning_effort`** — `low | medium | high | xhigh | max`, honoured by the **codex**, **claudecode**, and **antigravity** adapters; the anthropic (API) adapter takes no reasoning-effort parameter and ignores it. For **codex** it resolves through a two-rung ladder: the deployment default (`FISHHAWKD_CODEX_REASONING_EFFORT`) < this value, and a non-empty result is passed as `-c model_reasoning_effort=<effort>`. For **antigravity** (ADR-162 / #6098) it resolves through the same two-rung ladder (`FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT` < this value) and is passed as `--effort <effort>`. For **claudecode** (E28.5 / #3896) this spec value alone is passed as `--effort <effort>` — `FISHHAWKD_CODEX_REASONING_EFFORT` is codex-scoped and never falls through to it, so an absent value spawns with no `--effort`, byte-identical to before. The schema enum is the sole guard before the value reaches any CLI.
- **`optional`** — the per-reviewer degradation policy when the provider is **unavailable on this deployment**. `false` (default) surfaces the gap loudly (an `ERROR` log naming the env knob plus a capability audit) but does not block; `true` is a quiet advisory skip. Either way the gap is recorded as a `reviewer_capability_unavailable` audit at run-create time and as a capability-framed `*_review_skipped` audit when the loop runs — deliberately distinct from a genuine reviewer error, because the reviewer never ran. A deployment with **no** reviewer backend wired at all is still a hard run-create failure: that is a deployment-wide misconfiguration, and `optional` does not apply to it.
- **`authority`** — `advisory | gating`; optional. Declares **explicitly** whether this stage's agent reviewers can block, instead of leaving it inferred from the counts. See **[Authority](#authority)** below.
- **`human`** — how many human approvals the stage's review requires.
- **`conventions`** — the [review conventions](#review-conventions) this stage's agent reviewers are handed, by name, in list order. Valid only on a `plan` or `implement` stage, only on a stage with at least one agent reviewer, and every name must resolve to a declared `review_conventions` entry; a non-empty list of unique snake_case names.
- **`personas`** — the [reviewer personas](#reviewer-personas) attached to this stage, by name: each runs as **one extra reviewer invocation** with its own model configuration and its own prompt, in addition to (and after) the `agents` above. Valid only on a `plan` or `implement` stage, only on a stage with at least one agent reviewer, and every name must resolve to a declared `reviewer_personas` entry; a non-empty list of unique snake_case names.
- **`review_timeout`** — a Go duration string setting the **floor** rung of the size-aware review-wait budget (`Floor + PerKB × ceil(promptKB)`, clamped to `[Floor, Cap]`) for **this stage's** agent reviews, so plan and implement stages can carry different review timeouts. Two-rung ladder: the deployment default (`FISHHAWKD_PLAN_REVIEW_TIMEOUT`) < this value. Only the floor is per-stage; the `PerKB` and `Cap` rungs stay deployment-level.

### Authority

**When `authority` is absent, authority is count-derived** (the ADR-027 default), so heterogeneity changes *who* reviews, not the gating semantics:

| Reviewers | Authority | Effect |
|---|---|---|
| `len(agents) > 0` and `human == 0` | **gating** | Agent rejections block advancement to `awaiting_approval`. Every agent review must approve (or approve-with-concerns) first. |
| `len(agents) > 0` and `human > 0` | **advisory** | Agent verdicts are surfaced and recorded as `plan_reviewed` / `implement_reviewed` audit entries, but cannot block human approval. |
| `len(agents) == 0` | **gateless** | No agent review. Human approval, if any, proceeds unchanged. |

**An explicit `authority` WINS over the counts.** Declare it when the count-derived reading is not the one you want: `authority: gating` alongside `human: 1` gates (agent rejections block, even though a human approver is present), and `authority: advisory` alongside `human: 0` stays advisory (agent verdicts surface but never block). Absent, the field reproduces the table above exactly, so every spec that omits it keeps byte-identical gating behavior.

```yaml
# A human approves the plan, but an agent reject still blocks it — the
# count-derived rule would have read this as advisory.
reviewers:
  authority: gating
  agents:
    - provider: anthropic
  human: 1
```

`gateless` is **not declarable** — it is the zero-agent outcome, not a policy. A declaration (either value) on a stage with **no agent reviewers** is rejected at validation in both the backend and `fishhawk validate`, e.g. `stage "plan": reviewers.authority: "gating" declares agent-reviewer authority but the stage configures no agent reviewers; declare at least one entry under reviewers.agents, or remove reviewers.authority to fall back to the count-derived ADR-027 default`.

Declaring `authority: gating` engages the **run-creation reviewer-availability check**: a gating stage naming a provider the deployment has not configured fails **run creation** up front with `plan_reviewer_unconfigured`, rather than dispatching and degrading later. So adding `authority: gating` to an existing spec whose reviewers name an unconfigured provider will make new runs fail to start until the provider is configured (or the declaration is removed). In **advisory** mode an unresolvable provider instead degrades per reviewer: a `*_review_failed` audit carries the resolve error and the loop continues with the remaining reviewers.

The resolved mode and its provenance (`declared` | `derived`) are surfaced per stage on `GET /v0/runs/{id}` as `review_authority[]`, so an operator reads the mode instead of re-deriving it.

**Absent `reviewers` block:** **no reviewers are configured**: `Stage.Reviewers` stays `nil`, the effective agent count is `0`, and the stage resolves **gateless** — consistent with `gateless` being the zero-agent outcome rather than a declarable policy. There is **no `{human: 1}` default**; nothing materializes one, and a caller reading a nil block interprets that nil directly rather than substituting a default. A human approval requirement is declared by a stage `gates:` entry of type `approval` (read by `hasApprovalGate`), **not** by `reviewers.human` (E52.12 / #2322).

## Inputs and `needs:`

Two `inputs` shapes:

```yaml
inputs:
  # external trigger
  - source: github_issue   # forge-neutral issue-anchored member | pull_request
    required: true         # optional boolean

  # an artifact from an earlier stage in the same run
  - artifact: plan         # plan | pull_request | deployment
    from_stage: propose
```

`source` names the external trigger the run is opened against. `required` marks the trigger as mandatory for the stage. `artifact` + `from_stage` wire an earlier stage's output into this one; the input-artifact enum has three members, `plan`, `pull_request` and `deployment`. `deployment` (E35.1 / #1598) is consumable only by an acceptance stage from an earlier deploy stage — see [Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy).

`github_issue` is the `source` enum's ISSUE-ANCHORED member — `Run.IsIssueAnchored` (`backend/internal/run/run.go`) keys on it (alongside `on_demand` and `scheduled`) — and it is the correct value on EVERY forge, not a GitHub-only literal. A GitLab issue trigger creates the run with `trigger_source: github_issue` (`matchGitLabIssue` in `backend/internal/webhook/dispatcher.go`). There is deliberately NO `gitlab_issue` member: adding one would need a `runs_trigger_source_check` migration and a widening of `IsIssueAnchored`, and it is not required because the existing member is already forge-neutral. Do not infer a `gitlab_issue` member from the widened `grooming-report-v1.schema.json` enum (`github_issue | gitlab_issue | jira_issue`) — that is a DIFFERENT schema for a different surface. See [`docs/deploy/gitlab.md`](../deploy/gitlab.md) § "What is GitHub-only today" for the GitLab issue-input degradation and the supported escape hatch.

### `needs:` shorthand

```yaml
needs: [propose]
```

Each entry names an **earlier** stage whose default artifact this stage consumes, and expands to the equivalent `inputs` entry. The artifact is derived from the **referenced** stage's type:

| Referent type | Derived artifact |
|---|---|
| `plan` | `plan` |
| `implement` | `pull_request` |
| `review`, `deploy`, `acceptance` | **rejected** — no default input artifact; declare the wiring longhand with `inputs:` |

A review stage produces no artifact and the `acceptance` artifact is not declarable as an input. A `deploy` referent is rejected even though `deployment` is an input-enum member: that input is **consumer-bound** — valid only on an acceptance stage — so a default derived from the referent alone would be wrong on every other consumer, and it is declarable longhand only (see [Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy)).

**`needs:` and longhand `inputs:` may be combined on the same stage.** Ordering and dedupe:

- declared `inputs` keep their positions; derived entries follow, in `needs` order;
- a derived entry whose `(artifact, from_stage)` pair already appears verbatim among the declared inputs is **dropped**.

So the resolved input set is identical however the author spelled it.

Referent errors reuse the existing `from_stage` graph-shape rules with their unchanged messages: a referent that does not exist reports `from_stage "…" does not match any stage id`, and a self or later reference reports the must-be-earlier error. One tradeoff follows: the report names the post-expansion `inputs` index rather than the `needs` entry the author wrote. That is deliberate — one canonical error beats two competing ones.

> **`fishhawk validate` now resolves `needs` referents locally (E52.13 / #2323).** The CLI ports the backend's needs-expansion and `from_stage` rules onto the same raw tree, so `fishhawk validate` reports the identical errors at the identical post-expansion paths: a `needs` (or longhand `inputs[].from_stage`) naming a nonexistent stage reports `from_stage "…" does not match any stage id`, a self or later reference reports the must-be-earlier error, and a `review` / `deploy` / `acceptance` referent with no default input artifact reports the no-default-artifact error at `/needs/<j>`. What still surfaces **only server-side, at run creation** is the stage-BINDING class (see the [Produces](#produces) note and [Validation rules beyond the schema](#validation-rules-beyond-the-schema)).

## Produces

```yaml
produces:
  - artifact: plan          # plan | pull_request | deployment | acceptance | grooming_report | upkeep_report | comms_report
    schema: standard_v1     # plan / grooming_report / upkeep_report / comms_report; the artifact schema version
    persistence:
      - target: originating_issue   # originating_issue | fishhawk_audit_log
        mode: rendered_comment      # rendered_comment | canonical
        update_on_change: true      # optional; republish when regenerated
```

| `artifact` | Valid on | Records |
|---|---|---|
| `plan` | `plan` | The proposal, as `standard_v1`. `schema: standard_v1` is required alongside it. |
| `pull_request` | any non-deploy stage | A code change. This is the **diff signal** the post-hoc constraints bind to. |
| `deployment` | `deploy` only | The delegated release outcome (`{environment, ref/sha, external_run_url, outcome, rollback_handle}`). |
| `acceptance` | `acceptance` only | The durable acceptance-evidence record (`{verdict, per-criterion results, content-hash references}`). |
| `grooming_report` | `plan` only | **v2-only** (ADR-065 §3 / #2235). The backlog-grooming proposal a PROPOSE stage emits *instead of* a plan: a rubric-cited ordering plus duplicate candidates, hygiene defects, suggested `depends_on` edges, vision-drift flags and decomposition suggestions, as `grooming_report_v1`. `schema: grooming_report_v1` is **required** alongside it, and a stage may not declare **both** `plan` and `grooming_report` — a propose stage proposes one thing. See [`grooming-report-v1.md`](grooming-report-v1.md). |
| `upkeep_report` | `plan` only | **v2-only** (E79.2 / #3726). The upkeep-scan proposal a PROPOSE stage emits *instead of* a plan: recorded-run flake, toolchain-pin drift and deprecation findings to file, as `upkeep_report_v1`. `schema: upkeep_report_v1` is **required** alongside it, and a stage may not declare `upkeep_report` together with `plan` or `grooming_report` — a propose stage proposes one thing. On captain approval, the server files the approved findings as issues. See the [report contract](upkeep-report-v1.md). See [`examples/workflow-v2-upkeep-scan.yaml`](examples/workflow-v2-upkeep-scan.yaml). |
| `comms_report` | `plan` only | **v2-only** (E81.5 / #3775). The user-report-scan proposal a PROPOSE stage emits *instead of* a plan: draft responses and issues proposed from user-authored reports, as `comms_report_v1`. `schema: comms_report_v1` is **required** alongside it, and a stage may not declare `comms_report` together with `plan`, `grooming_report` or `upkeep_report` — a propose stage proposes one thing. The `comms_report_v1` contract and its ingest handler land in #4015. See [`examples/workflow-v2-user-report-scan.yaml`](examples/workflow-v2-user-report-scan.yaml). |

The `grooming_report`, `upkeep_report` and `comms_report` bindings key on the **stage type**, not on a workflow name: `plan` reads as PROPOSE (ADR-067 §2), so any propose stage in any workflow may emit one. Declaring any of them does **not** make a stage produce a diff — `pull_request` remains the only diff signal, so a grooming, upkeep or user-report-scan workflow still cannot carry a post-hoc diff constraint. An `upkeep_report` workflow requires **no charter** (the [charter requirement](#validation-rules-beyond-the-schema) keys on `grooming_report` only). A `comms_report` workflow needs no charter at validate or run admission either; its comms charter is enforced when the scan prompt is served (phase 4, #4014). Rejections:

```
grooming_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 —
not a "implement" stage (ADR-065 §3)

grooming_report-producing stage must declare schema: grooming_report_v1, got ""

upkeep_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 —
not a "implement" stage (E79.2)

upkeep_report-producing stage must declare schema: upkeep_report_v1, got ""

stage "scan" declares both the upkeep_report and plan artifacts; a propose stage proposes one
thing — drop whichever this stage does not emit (E79.2)

comms_report artifact is valid only on a plan stage — the PROPOSE stage per ADR-067 §2 —
not a "implement" stage (E81.5)

comms_report-producing stage must declare schema: comms_report_v1, got ""

stage "scan" declares both the comms_report and plan artifacts; a propose stage proposes one
thing — drop whichever this stage does not emit (E81.5)
```

The upkeep message names whichever of `plan`, `grooming_report` or `comms_report` the stage declares beside `upkeep_report`, in either declaration order — except that an `upkeep_report` declared AFTER `comms_report` is refused by the comms message. The comms message names whichever of `plan`, `grooming_report` or `upkeep_report` the stage declares beside `comms_report`; when `upkeep_report` is declared first, the upkeep message (naming `comms_report`) fires instead.

`persistence` says where a copy of the artifact lands. `target` is `fishhawk_audit_log` (the authoritative copy, `mode: canonical`) or `originating_issue` (the human-readable echo on the tracker, `mode: rendered_comment`). `fishhawk_audit_log` / `canonical` is unconditional: the artifact store + audit chain record it regardless of anything below.

`target: originating_issue` + `mode: rendered_comment` on a plan stage governs the **living anchor** (#1054): the single run-status comment the backend keeps edited in place on the triggering issue, which projects run state, reviewer verdicts, economics and the plan itself. This is the *only* consumer of `originating_issue`/`rendered_comment` persistence (`spec.IssueEchoPolicyFor`, E45.41 / #3346) — declaring it does not create a second, separate plan-document comment.

- **Declared + `update_on_change: true`**: the anchor's plan section tracks the latest plan artifact; each earlier version is kept collapsed as "superseded", annotated with the rejection reason (if any) that retired it.
- **Declared, flag omitted**: one-shot — the *first* published plan artifact is pinned as the anchor's current plan forever; later revisions are not republished, and the anchor notes how many were skipped.
- **No `originating_issue` entry on the plan stage at all**: the anchor carries no plan content — only a one-line pointer to view the plan on the run page. The plan is still fully readable there and in `fishhawk_audit_log`/`canonical`.

The anchor is delivered on BOTH forges (E45.52 / #3481): the notifier derives the run's comment family from `installation_ref` — the github family posts through the GitHub App client unchanged, and every other family (`gitlab:<project_id>`) posts through `forge.IssueOperations`. Edit-in-place is capability-negotiated: a forge implementing the optional `forge.IssueCommentEditor` (the GitLab adapter does — `PUT /projects/:id/issues/:iid/notes/:note_id`) keeps the single anchor edited in place; a forge that implements `IssueOperations` WITHOUT the editor degrades to append-only (each update is a new comment), and the `status_comment_posted` audit row names which happened via `forge` + `comment_mode` (`edit_in_place` | `append_only`). Contract: [`docs/issue-comment-surfaces.md`](../issue-comment-surfaces.md) § "Forge family routing". Residual: the notifier is constructed only when a GitHub App client is configured, so a GitLab-only fishhawkd with no GitHub App still delivers no echo.

## Constraints

At major 2 `constraints` is **one object keyed by kind**, not a list:

```yaml
constraints:
  max_files_changed: 45
  forbidden_paths: ["infra/**", ".github/workflows/**"]
```

An object's keys are unique, so a v2 `constraints` block denotes exactly one constraint set and cannot express the duplicate-kind document that made the old list form ambiguous. `constraints: {}` is rejected as a no-op (`minProperties: 1`). A binding violation is reported at `/constraints/<kind>` — the kind the author actually wrote.

### Post-hoc diff constraints

Evaluated **after** the stage runs, against the produced diff. A hit is a category-B failure.

| Kind | Shape | Meaning |
|---|---|---|
| `max_files_changed` | integer | Ceiling on files touched by the stage's diff. |
| `forbidden_paths` | array of globs | Paths the diff must not touch. |
| `allowed_paths` | array of globs | Paths the diff may touch; mutually informative with `forbidden_paths`. |
| `required_outcomes` | array of enum members | Outcomes that must hold — see below. |
| `diff_coverage` | object | New-line coverage floor for the diff — see below. |
| `agent_instruction_paths` | object | Opt-out from the built-in agent-instruction-path constraint, which is on by default — see below. |

**Known limitation: the backend gates read these from the FIRST stage of the evaluated type.** `max_files_changed`, `forbidden_paths`, `allowed_paths`, `required_outcomes` and `diff_coverage` are read by the post-implement gate (and, for the path kinds, the plan-gate precheck) from the first spec stage whose type matches. In a workflow with two stages of one type, the later stage's declaration validates but is not read. `agent_instruction_paths` is the exception: it is resolved per evaluated stage (see [below](#agent_instruction_paths)). Keying the rest per stage is #4345.

#### `required_outcomes`

| Member | Satisfied when |
|---|---|
| `tests_added_or_updated` | the diff contains a test-*named* file. Filename-shape-aware: it does not inspect the file's contents. Two vacuous-satisfaction carve-outs: a non-empty diff touching no unit-testable source at all (docs/scripts/config only, #610), and a **comment-only Go correction** (#2660) — see below. |
| `ci_green` | required checks pass. The one outcome whose missing signal **defers** to branch protection. |
| `verification_reported` | the stage's committed-tree verify gate reported `passed`. |

**Comment-only Go corrections (#2660).** `tests_added_or_updated` is also vacuously satisfied when the stage's emitted unified diff proves a narrow syntactic property: every changed testable-source file is a `.go` file with status `A`/`M`, every one has a patch section, every changed line in those sections is blank or an ordinary `//` line comment (never a Go directive such as `//go:build`), and no backtick appears anywhere in the section. This makes a doc-comment fix landable through `feature_change`, which previously required a test file for a change with no behavior to test. It is **fail-closed** on every other input (absent or truncated patch, binary or C-quoted section, non-`.go` source, a delete/rename, a directive line, any other changed line) and it is NOT a claim of behavioral emptiness: a changed `//`-shaped line inside a raw-string literal whose delimiters lie outside the emitted context is admitted, per occurrence. The plan-approval gate refuses the statically-knowable unlandable case up front (`plan_missing_required_tests`), with `--comment-only` as the escape for exactly this case. Contract: `backend/internal/policy/README.md`.

`verification_reported` is the substance-aware sibling of `tests_added_or_updated`: it gates on what the stage actually **ran**, not on a filename.

| Signal at evaluation time | Result |
|---|---|
| committed-tree verify reported `passed` | satisfied |
| committed-tree verify reported `failed` | violation, naming the outcome and the failing command |
| committed-tree verify reported `failed` and every failing command exited `75` | still a violation, but when it is the stage's **only** violation the backend fails the stage category C (reason lead `verify_infra_tempfail`, retryable in place) instead of B, matching the [exit-code contract](#verify-exit-code-contract); any other exit code or any other violation stays B (#5264) |
| committed-tree verify reported `failed` and every failing, non-superseded run carries a runner-declared `no_verdict` from the closed set (`refused`, `unavailable`, `launch_failed`, `timed_out`, `lock_contended`, `oom_killed`): the gate reached no verdict | still a violation, but when it is the stage's **only** violation and no executed red verify (failed, undeclared, not exit `75`) shares a declared run's head or tree, the backend fails the stage category C (reason lead `verify_gate_no_verdict`, retryable in place) instead of B. An undeclared exit `-1`, an unknown value, or a never-executed `skipped` gate stays B (#5812; skipped gates: #5833) |
| committed-tree verify reported `skipped` | violation — a skipped gate is not a passed gate |
| no verification evidence in the trace | violation (`no verification evidence in trace`) |

It is **fail-closed in every absent-or-negative mode** and, unlike `tests_added_or_updated`, has no filename inspection and no docs-only vacuous-satisfaction branch: a diff whose only change is `foo_test.go` does not satisfy it, and neither does a docs-only diff. It is also **not deferrable** — deferring it would reconstruct the vacuous pass it exists to remove. A workflow declaring it **must** configure `executor.verify` on the stage. Runner-side it is backend-authoritative: the runner's in-line check fires before either committed-tree verify gate runs, so it skips this outcome rather than asserting on it. It does not replace `tests_added_or_updated`; the two are independent and may be declared together.

#### `diff_coverage`

```yaml
constraints:
  diff_coverage:
    command: "coverage run -m pytest && coverage lcov -o coverage.lcov"
    report_path: coverage.lcov
    format: lcov              # optional; lcov is the only member
    min_new_line_coverage: 85
    base_ref: main            # optional; omitted = the run's base branch
  required_outcomes: [verification_reported]
produces:
  - artifact: pull_request
```

The customer declares the command; the runner **measures**; the backend is **authoritative** for the verdict.

| Field | Required | Meaning |
|---|---|---|
| `command` | yes | Shell command (`sh -c`) producing the coverage report, run from the repo root of a throwaway `git worktree` checkout of the stage's committed tree. Same containment as the verify gate: bounded timeout, process-group kill, default-deny gate-env allow-list (it never sees runner credentials), disposable checkout. |
| `report_path` | yes | Repo-relative path the command writes the report to. An absolute path or a `..` escape is rejected at parse time. |
| `format` | no (`lcov`) | Report format. `lcov` is the only member — an enum so a later change can add others. |
| `min_new_line_coverage` | yes | Integer 0–100, compared with `>=`, so a measurement exactly at the threshold passes. |
| `base_ref` | no | Git ref the diff is taken against (merge-base semantics). Omitted means the run's base branch, resolved by the runner at measurement time. An empty ref never reaches git. |

LCOV is the format because it is the one per-line format every major ecosystem can emit; the parsed grammar is the stable `SF:` / `DA:<line>,<hits>` / `end_of_record` subset and other record types are ignored, not rejected.

| Signal at evaluation time | Result |
|---|---|
| measured, at or above the threshold | satisfied |
| measured, **zero** new coverable lines | satisfied — a diff that added nothing cannot be under-covered |
| measured, below the threshold | violation naming covered/total, the percentage, the threshold, and the uncovered files |
| the command exited non-zero | violation naming the command, its exit code, and its output tail |
| the command succeeded but wrote no readable report | violation naming `report_path` |
| the report was not parseable | violation naming the path and the parse error |
| `base_ref` could not be resolved | violation naming the unresolved ref |
| `not_measured`: the runtime attested that the command's gate container was OOM-killed under `FISHHAWK_GATE_MEMORY` ([ADR-102 A2](#verify-exit-code-contract), #5807) | still a violation, but when every violation is the `diff_coverage` one and the committed-tree verify did not report `failed`, the backend fails the stage category C (reason lead `diff_coverage_not_measured`, retryable in place) instead of B. The runner fails the stage category C only when nothing failed before it; an earlier failure keeps its category and reason |
| **no diff-coverage evidence in the trace at all** | violation (`no diff-coverage evidence in trace`) |

**Absence of a measurement is a violation, not a pass.** The runner emits evidence whenever the constraint is configured, including the zero-new-lines case — an explicit zero is auditable, whereas silence is indistinguishable from a runner that failed to run. The added-line set is taken merge-base → the committed tree the command ran against, with the merge base pinned to a SHA before that tree is materialized so a `base_ref` naming the branch being committed onto cannot collapse the diff to empty. Two denominator exclusions are deliberate: an added line in a file the report never measured, and an added line the report measured no statement on. `diff_coverage` is valid on an **`implement` stage only** — the implement runner is the layer that measures, and an absent signal on a declared constraint is a violation, so declaring it elsewhere would be a guaranteed false failure. A coverage percentage credits execution, not assertion: a vacuous test still earns diff coverage.

#### `agent_instruction_paths`

Every `implement` stage carries a **built-in** constraint that no spec has to declare (E80.12 / #3942; extended by ADR-162 D5): its diff may not write an **agent-instruction path**. That is a file named `AGENTS.md`, `AGENTS.override.md`, `CLAUDE.md`, `CLAUDE.local.md` or `GEMINI.md` at any depth, or any path with a `.agent`, `.agents`, `.claude`, `.codex`, `_agent` or `_agents` directory component. Every comparison is case-insensitive, because a case-insensitive filesystem resolves `agents.md` or `.Claude/` to the file a coding-agent CLI loads. The list and the matcher live in one place, `backend/internal/agentpaths`, which the review sandbox also uses to skip these paths. A changed file counts by its path, and a rename (`R` row) also counts by its source path; a copy (`C` row) leaves its source untouched and counts only by its destination. A hit is a category-B failure named `agent_instruction_paths`.

The built-in is **default-on at every major**. The `agent_instruction_paths` key only **relaxes** it, in exactly one of two forms:

```yaml
constraints:
  agent_instruction_paths:
    writable: [AGENTS.md]      # the exact root file stays writable; agents.md and docs/AGENTS.md do not

constraints:
  agent_instruction_paths:
    enforce: false             # the built-in is off for this stage
```

- `writable` exempts **exact, case-sensitive** repo-relative paths. It takes no globs: the schema rejects `*`, `?`, `[`, `]`, `{`, `}`, `!` and a leading `/`. The validator additionally requires each entry to be canonical (`./AGENTS.md` and `docs/../AGENTS.md` are rejected), free of `..`, and itself an agent-instruction path, so an exemption can never reach past the class it relaxes.
- `enforce: false` turns the built-in off for that stage. `enforce: true` restates the default. `enforce: false` together with `writable` is rejected by the schema as contradictory.
- The key is valid on an **`implement` stage only**, because the built-in applies nowhere else. Like every post-hoc kind it also needs the `pull_request` artifact, so a non-diff-producing stage gets the [produced-artifact message](#post-hoc-constraints-bind-to-the-produced-artifact) first. A diff-producing stage typed other than `implement` gets `agent_instruction_paths is valid only on an implement stage`. A bad `writable` entry is reported at `/constraints/agent_instruction_paths/writable/<index>`.
- **v0 and v1 cannot opt out.** Their frozen schemas do not declare the key, so a v0/v1 `implement` stage always carries the built-in, unrelaxed.

Where it is enforced:

- **The post-implement policy gate** (`policy_evaluated`) is the authority. It resolves the rule from the evaluated stage's OWN spec stage, by type ordinal: the k-th `implement` run stage reads the k-th `implement` spec stage, so one stage's `enforce: false` or `writable` list never covers another stage's diff (#4311). When the evaluated stage cannot be resolved (its stage rows cannot be read, it is absent from them, its ordinal is past the workflow's `implement` stages, or the workflow declares no `implement` stage at all), it **fails closed**: the built-in is enforced with no `writable` list, and the stage is evaluated, never skipped as `stage_not_in_spec`. Only a run whose spec is unavailable, unparseable, or no longer names the workflow gets a `policy_evaluated` row carrying a `skip_reason` (`spec_unavailable`, `spec_unparseable`, `workflow_not_in_spec`) and no built-in protection.
- **The plan-gate scope precheck** (`plan_scope_precheck`) applies the same rule to the plan's `scope.files`, as an advisory finding, folded to the STRICTEST rule across every `implement` stage: a plan does not say which stage writes which file, so it flags a path when SOME stage's gate would. That is: the built-in is enforced when any `implement` stage enforces it, and `writable` is the intersection of the enforcing stages' lists. An opted-out stage flags nothing, so it does not narrow the intersection.
- **The runner's in-line check** applies the same default only when it is given `--constraints-file` and `--check-base-ref`, and keys it on the stage type its `--fetch-prompt` response resolves. A local replay without `--fetch-prompt` resolves no stage type, so the runner check stays off there and the backend gate decides.
- **Permission drift** reads an opt-out or a new `writable` entry as a widening of the stage's restrictions.

### Post-hoc constraints bind to the produced artifact

Because the type names are general, **constraint validity keys on what a stage PRODUCES, not on its type name.** A stage carrying any post-hoc diff constraint must declare the `pull_request` artifact:

```yaml
# rejected — nothing to evaluate the constraint against
- id: apply
  type: implement
  executor: { agent: claude-code }
  constraints:
    max_files_changed: 5

# accepted — the stage says it produces a diff
- id: apply
  type: implement
  executor: { agent: claude-code }
  constraints:
    max_files_changed: 5
  produces:
    - artifact: pull_request
```

The message names the kind and both fixes:

```
post-hoc diff constraint "max_files_changed" is valid only on a stage that produces a diff;
stage "apply" declares no pull_request artifact (ADR-067).
Declare produces: [{artifact: pull_request}] on this stage, or remove the constraint.
```

`pull_request` is the diff signal because it is the only artifact in the closed set that **denotes a code change**: `deployment` is delegated to an external pipeline, `acceptance` is a verdict, and `plan`, `grooming_report`, `upkeep_report` and `comms_report` are proposals.

> **An absent or empty `produces` list reads as "produces no diff."** Omitting `produces` does not exempt a stage — that is what gives the rule teeth. The permissive alternative ("absent means unknown, so allow it") would let any stage keep a diff constraint simply by staying silent, which is exactly the case this rule exists to reject. The fix is one line: declare the artifact, or drop the constraint.

Two orderings are contracts rather than accidents:

- A **deploy** stage gets its own ADR-038 message (`post-hoc diff constraint is not valid on a deploy stage`), never this one.
- A stage that does produce `pull_request` but is typed other than `implement` still gets the `diff_coverage is valid only on an implement stage` message, and likewise `agent_instruction_paths is valid only on an implement stage`.

> **`fishhawk validate` does NOT report this binding.** This is a stage-BINDING rule (which produced artifact a constraint binds to), and the binding class stays backend-only — the CLI carries no typed decode and no autonomy resolver — so it surfaces **only server-side, at run creation**. `fishhawk validate` DOES now resolve stage references (duplicate ids, `needs`, `inputs[].from_stage`); only the binding class remains asymmetric (E52.13 / #2323).

### Pre-flight deploy constraints

Evaluated **before** a deploy stage executes, and valid on a deploy stage only:

| Kind | Shape | Meaning |
|---|---|---|
| `allowed_environments` | array of strings, min 1 | The stage may target only these environments. |
| `change_freeze` | boolean | When `true`, the stage is blocked while a change freeze is active. The freeze-signal source is out of scope for the spec. |
| `required_upstream` | array, unique, items `review_merged` \| `ci_green`, min 1 | Upstream conditions that must hold before the stage may run. |

A v2 `constraints` object may mix a pre-flight and a post-hoc kind, because it is one value. On a non-deploy stage the **pre-flight** diagnosis wins and is reported at `/constraints/<pre-flight kind>`: a pre-flight deploy constraint on a non-deploy stage is wrong regardless of what the stage produces, and fixing it is a prerequisite for the produced-artifact question even arising.

## Budget (per-stage)

```yaml
budget:
  limit_usd: 8.5        # primary cost ceiling, same unit as budgets[].limit_usd
  max_runtime: 15m      # Go duration string
  max_tokens: 200000    # optional secondary lever
  enforcement: advisory # advisory | blocking
```

A cap on one stage execution, distinct from the workflow-level [`budgets`](#periodic-budgets-budgets) which govern aggregate USD spend across runs.

- **`limit_usd`** is the **primary** cost lever and is **not required**. A budget declaring only `max_tokens`, only `limit_usd`, only `max_runtime`, any combination, or nothing at all is valid: ADR-067 ratified unifying the units, not mandating a cost model. It is **enforced per stage at spec major 2 and above** (#2328): on each raw trace upload the backend sums this stage's recorded cost (`cost_recorded` ledger entries, deduped by bundle content hash) and compares it against the ceiling. A breach with `enforcement: blocking` **halts (cancels) the run** and records a `stage_budget_exceeded` audit entry; with `enforcement: advisory` it records the same entry and the run proceeds. A stage with no `limit_usd` (or a `limit_usd` of 0, which the schema forbids) is never enforced, and v0/v1 documents cannot declare `limit_usd` at all, so legacy specs never enforce a stage ceiling.
- **`max_runtime`** is the same duration form as every other v2 duration — the identical pattern (`^([0-9]+(ns|us|ms|s|m|h))+$`) as `policy.max_stage_runtime`, `executor.timeout`, `executor.verify.timeout` and `replay.time_cap`. Replay additionally requires a positive total that fits in a Go duration. The pattern is a strict subset of what Go's duration parser accepts (which also takes fractional and signed forms), so authors use whole numbers for each segment. Sub-minute caps such as `30s` are expressible. **Declared but not enforced** (#2328): under the cache-aware four-bucket token sum (#1349) the shipped preset numbers are off by roughly two orders of magnitude, so the runtime cap is calibration-pending, not enforcement-pending.
- **`max_tokens`** is an optional secondary lever. **Declared but not enforced** (#2328), for the same calibration reason as `max_runtime`; `limit_usd` is the enforced ceiling.
- **`enforcement`** — `advisory` (the default) records a `stage_budget_exceeded` audit entry on an overrun and lets the run proceed; `blocking` additionally cancels the run. Enforcement is evaluated only for the `limit_usd` ceiling on a spec major ≥ 2, and only on the raw trace-upload variant (the redacted variant of the same bundle is not re-evaluated). This repo's own workflows declare `enforcement: advisory` on every agent stage.

## Gates

A stage may declare gates. Two types:

```yaml
gates:
  # Approval gate — blocks until the predicate is satisfied.
  - type: approval
    approvals:
      count: 1
      not: [author, agent]
      min_permission: write
      member_of: my-org/reviewers
      members: [alice, bob]
    sla: 4_business_hours   # optional; D-category timeout
    autonomy: low           # optional; per-gate autonomy override
    actions: {...}          # optional; per-gate action matrix

  # Check gate — delegates to forge branch protection.
  - type: check
```

`sla` is the gate's D-category timeout. `autonomy` and `actions` on a gate override the workflow-level block **wholesale** — see [Placement, and the wholesale gate override](#placement-and-the-wholesale-gate-override).

A **check** gate carries no other spec-level field. When a review stage carries one, Fishhawk queues an auto-merge, with the repository's declared [merge method](#merge-method-merge_method) (default `squash`), against the implement stage's pull request and transitions the review stage to `succeeded` immediately; the forge's own auto-merge machinery performs the merge once the required checks pass. Fishhawk's role is to queue and step out of the way. Required CI checks are not declared in the spec — they are derived from branch protection at run-create time and snapshotted onto the run.

### `approvals` — the sole approval predicate

At major 2 the forge-neutral `approvals` block is the **only** approval predicate. The gate approval branch lists `approvals` in its `required` set, so an approval gate **always** declares one and can never be a no-op. A gate declaring `type: approval` with no `approvals` block, or `approvals: {}`, is rejected.

| Field | Required | Shape | Meaning |
|---|---|---|---|
| `count` | **yes** | integer `>= 1` | Distinct approvals to collect before the gate clears. Always explicit (ADR-055), so an empty predicate fails validation. |
| `not` | no | array, unique, items `author` \| `agent` | Relationship classes barred from satisfying the gate — the change's own `author`, and any automated `agent` identity. Forge-neutral relationship classes, not handles. The two legs enforce **asymmetrically** — see below. |
| `min_permission` | no (`x-intended-required`) | enum `read` \| `triage` \| `write` \| `maintain` \| `admin` | Minimum forge-neutral repository permission tier an approver must hold. |
| `member_of` | no (`x-intended-required`) | string, min 1 | A forge-neutral group (an org, or `org/team`) an approver must belong to. |
| `members` | no | array of strings (each min length 1; the list itself may be empty) | An **exact-match approver allow-list** (#4116): an approval is admitted only from a listed principal, and a merge-settled review gate settles only when a listed forge identity accepted the change (#4132). Entries are provider-qualified subjects (`github:kuhlman-labs`) or plain logins qualified with the run's forge (`alice` → `github:alice` on a GitHub run) — never `@`-prefixed handles. An empty or absent list is no restriction. See [What `members` means at runtime](#what-members-means-at-runtime). |

`min_permission` and `member_of` are annotated [`x-intended-required`](../../AGENTS.md#schema-change-checklist): optional now, intended to become required in a future major. They are deliberately **not** promoted here; that promotion is a separate decision.

The three canonical presets (`docs/spec/workflow-preset-{low,medium,high}.yaml`) ship `approvals: {count: 1, not: [author, agent]}` — ADR-055's ratified preset default — so a freshly-scaffolded repo has no placeholder handle to replace.

#### What `not` means at runtime

The two members enforce asymmetrically, and the asymmetry is deliberate (#2358).

**`author` — conditional, and narrower than it reads.** The author is the identity that produced change **content**. Fishhawk resolves it from a closed allow-list of audit categories, today exactly one: `operator_commit_vouched`, the operator's audited declaration that a hand-pushed commit belongs to this run's lineage. Operator **governance** acts are explicitly *not* authorship and resolve no author — answering a clarification, driving a stage (`run_auto_driven`), approving with binding conditions, deciding a scope amendment, waiving or deferring a concern. A gate declaring `not: [author]` therefore refuses a self-approval only where such an authorship signal exists on the run; where none does, the leg is skipped and the remaining controls stand. The narrowing is the point: under the earlier rule — the earliest user-kind actor of *any* category — merely steering a run made the operator its "author" and locked them out of their own gate. An allow-list, rather than a deny-list of governance categories, is used so a future gate verb cannot silently re-open that wedge; its failure mode is "no author resolved", not a false refusal.

At a **plan** gate no authorship signal exists yet — the artifact under review is agent-authored and the operator is steering — so `not: [author]` does not bite there at all. Do not read a plan gate as author-protected. Its real controls are the agent floor below and the distinct-human `count`.

**`agent` — an unconditional floor.** An automated identity never satisfies a human quorum on *any* gate carrying an `approvals` block, whether or not `not` names `agent`. Its approval is recorded (audit `channel: delegated`) but never counted and never advances the gate. Declaring `agent` documents intent; omitting it does **not** permit an agent approver.

**Deployment caveat.** Until the backend change that reads `not` is deployed, the field is parsed, schema-validated and documented but read by no enforcement code — on such a deployment a declared `not:` is grammar rather than enforcement, and the author leg fires on *any* gate carrying an `approvals` block.

#### What `members` means at runtime

A non-empty `members` list is enforced as an exact-match allow-list on the approval's **principal** (#4116). An empty (`members: []`) or absent list leaves the gate exactly as it was.

- **Canonicalisation.** A member carrying a provider prefix (`github:kuhlman-labs`, `gitlab:alice`) is used verbatim. A plain member (`alice`) is qualified with the **run's** forge family (`github` for a run with no installation ref), so `alice` is `github:alice` on a GitHub run and `gitlab:alice` on a GitLab run. The principal is **never** qualified and must already be forge-shaped (`github:` / `gitlab:`): a plain subject such as `brett@local-mcp`, an agent subject `operator-agent/...`, or `anonymous` matches no member, even one spelled identically. Run-bound MCP subjects (`mcp:run:<uuid>`) never match either. The comparison is byte-exact after qualification — no case folding, no trimming — so a mismatch refuses and never admits. Copy entries from the `actor_subject` an approval audit row records (or `fishhawk doctor`), which is `github:<login>` exactly as the forge returns it.
- **The principal.** For a direct submission it is the authenticated subject. For a **delegated** submission it is the `on_behalf_of` the `approval_submitted` row records: the real operator for a human-kind token, or the **seated captain** for an agent-kind one (a vacant seat has no principal and is refused). It is never the synthetic `operator-agent/delegated` subject the delegated vote is recorded under.
- **Credential (#4633; ADR-123, #4750, RATIFIED 2026-10-27).** The subject rule above checks only the principal's SHAPE. When the principal IS the presenting credential's own subject (a direct submission, or a delegated human-kind one), the credential that authenticated the request must also be forge-verified: `session` (a browser session from the forge sign-in), `oauth` (a `fishhawk token login` device-flow token) or `oauth_as` (an OAuth authorization-server token). A static API token — `fishhawkd token issue`, or a child token minted through `POST /v0/tokens` — cannot satisfy a `members` gate even when its subject is listed; it keeps working for non-approval calls. A token with no recorded auth method, any other auth method, and an identity with no credential marker are refused too (an allow-list, fail closed). A delegated agent-kind submission's principal is the seated captain, not its credential's subject, so it is not credential-evaluated. This applies at every approval-row gate (every gate that records an approval row); a merge-settled review gate checks forge-read identities instead (below).
- **Admitted is not counted.** A listed delegated submission is admitted (200, row recorded) and still never counted, and agent approvals are never counted — the agent floor in [What `not` means at runtime](#what-not-means-at-runtime) is unconditional. A **non-delegated** agent-kind submission (`operator-agent/...`) has no forge identity, so on a `members` gate it is now refused `403` with no row, where before it was recorded but never counted; gate progress is unchanged.
- **Escalations cannot widen it.** `members` comes from the gate's baseline only. An escalation's `require.approvals` has no `members` key (the schema rejects one), so a fired escalation can raise the count, the membership conjunction or the permission tier but never adds a principal.
- **Refusal shape.** An unlisted principal is refused `403 approver_predicate_unmet` with `details.predicate: members`, `details.members` (the declared list) and `details.members_principal`, before any forge call and before the vote is recorded (no approval row). An `approval_predicate_rejected` audit entry records `members`, `members_principal` and `members_listed: false` in its `predicate_snapshot`. A listed principal refused on its credential gets the same `403` with `details.reason: credential_not_forge_verified`, `details.credential_kind` (`static`, `unrecorded`, `mcp_run` or `unknown`) and `details.forge_verified_kinds`, and its rejection snapshot records `members_listed: true` plus `members_credential`; an admitted approval's `approval_submitted` snapshot records `members_credential` too. A run row that cannot be read to learn the run's forge fails closed with the retryable `503 forge_unavailable` (`reason: run_row_unreadable`, `predicate: members`).
- **Count-time filter.** The same rule filters the quorum count, so an approval that reached the table without the pre-submit check — the in-process campaign auto-driver, or a row recorded before the enforcement deployed — cannot count either. If the run row cannot be read at count time, the gate does not advance on that pass.
- **Merge-settled review gates (#4132).** A review gate that settles on PR merge (`feature_change`'s review stage) records no approval row; it settles through `resolveReviewStageOnMerge`, reached from the GitHub `pull_request` webhook, the merge-status poll reconciler (`ResolveReviewFromPollState`, which polls GitHub and — through the forge registry — GitLab) and the GitLab merge-request webhook. All three share ONE `members` check at merge time. **Identities:** the merger, read from the **forge** on both forges (GitHub `merged_by`; GitLab `merge_user`, else the deprecated `merged_by`, and only once the MR is `merged`), with the webhook's user-kind actor used as a fallback **only** when the forge read yields no merger (the poll's system actor is never an identity); plus, on GitHub, every reviewer whose latest non-`COMMENTED`/`PENDING` review is `APPROVED`. GitLab MR approvals are not read yet, so a GitLab gate is merger-only. Each identity is qualified `github:<login>` / `gitlab:<username>` and matched with the same byte-exact rule as above; **any** listed identity admits. **Hold:** otherwise the review stage stays parked at `awaiting_approval`, no `pr_merged` row is written and the run does not complete, and a `merge_settle_members_refused` audit row records the declared `members`, the qualified `merger` (+ `merger_source`: `forge` \| `webhook`), the `approvers` and a `reason`: `no_listed_identity` (every identity was read, none is listed), `identity_unavailable` (the merger or the GitHub reviews could not be read, so a listed identity might be unseen) or `members_unevaluable` (the run's cached spec cannot be parsed or no longer declares the run's workflow). The row is deduplicated per review stage and identity set. **Recovery:** the merge reconciler re-polls a parked review stage on every tick on both forges, so a later listed GitHub approval, or a recovered forge read, resolves it; the operator's audited `fishhawk_record_merge_observation` + `fishhawk_reconcile_merge` supersede path is **not** `members`-checked. **Unchanged:** a gate with no (or empty) `members`, a run with no cached spec, and a cached spec with no review-type stage settle exactly as before, with no forge read. A transient failure to list the run's stages on a merge also holds (no `pr_merged`), so the next redelivery or poll retries rather than settling without the check.

#### Forge resolution

When a gate sets `min_permission` and/or `member_of`, the backend resolves the predicate against the forge at **each** approval event, before recording the vote; no forge result is cached between requests. A human submitter whose resolved permission is below `min_permission`, or who is not a member of `member_of`, is refused `403 approver_predicate_unmet` and no approval row is inserted. A forge failure (error, rate-limit, timeout, or an ad-hoc run with no repository to resolve against) **fails the gate closed** with a retryable `503 forge_unavailable`. Agent and delegated submissions are recorded-but-never-counted and are not forge-gated — though on a gate declaring `members` they are still `members`-checked against their principal (above), and that check runs first.

At each approval event the backend records a `predicate_snapshot` — the submitter's auth method, channel, resolved permission and membership, the declared `members` list with the evaluated `members_principal` / `members_listed` when the gate declares one, and the resulting quorum state — into the `approval_submitted` audit entry, including on both rejection paths. See [`docs/ARCHITECTURE.md` §8.1](../ARCHITECTURE.md#81-approval-identity).

The permission vocabulary is forge-neutral and ordered `none` < `read` < `triage` < `write` < `maintain` < `admin`. GitHub maps its role names directly onto it; another forge maps its own tiers onto the same vocabulary — GitLab **Maintainer** → `maintain`, **Owner** → `admin` — with no schema change.

#### Where approval gates enforce

- **Plan stages** — enforced by Fishhawk. On a workflow-v2 gate a decision is accepted ONLY through `POST /v0/stages/{id}/approvals` (the MCP approve/reject verbs, the CLI `fishhawk plan approve|reject`, and the web UI), which evaluates the gate's `approvals` predicate. The issue-comment surfaces — a reply comment on the issue thread (`+1` / `👍` / `lgtm`), a `/fishhawk approve|reject [reason]` slash command, and a reaction — are REFUSED on every workflow-v2 gate, approve and reject alike, until they reach predicate parity (ADR-123 D4 / #4755): a refused comment records nothing, leaves the stage awaiting approval, and is written as an `approval_comment_refused` audit entry (`reason: comment_channel_refused`, `cause: workflow_v2_gate`). Only v0/v1 gates on the legacy `approvers` check keep the comment surfaces under that check; every other v0/v1 approval gate (a v1 gate declaring `approvals`) is refused the same way (`cause: approvals_predicate_gate`, #5300). Every accepted decision converges on one approval row plus an `approval_submitted` audit entry, and the surface of origin is recorded so a later reader can attribute the decision.
- **Review stages** — branch protection's required-reviewers is the forge-side gate on the pull request; Fishhawk records reviewer activity from review events and transitions the review stage on the PR merging.
- **Deploy stages** — a pre-execution gate: it blocks before the external pipeline is triggered.

## Autonomy: tier shorthand and action matrix

Two surfaces declare how much the operator agent may do without paging a human (ADR-066):

```yaml
workflows:
  feature_change:
    autonomy: medium          # tier shorthand — expands to a full matrix
    actions:                  # per-class overrides, each winning for that class ONLY
      approve:
        mode: gated           # tighten one class the tier delegates
      fixup:
        mode: auto
        when: convergent_concerns
        min_severity: high
      page_human_on:          # RESERVED key
        - gating_reviewer_reject
```

### The three modes

`mode` says **who acts**:

| `mode` | Meaning |
|---|---|
| `gated` | The human acts. This is the **fail-closed default**: it is what an absent matrix, an absent class entry and an unrecognized class all resolve to. |
| `report` | The operator agent surfaces a **proposal** and does not act. It records a `run_auto_driven` attribution row with `act: report`; the run does **not** park on it and no gate action is dispatched. |
| `auto` | The operator agent may act without paging — the only mode that widens authority, and the only one that requires a condition. |

**When a `report` entry fires:** when the gate is **live**, and — only when the entry declares a `when` — additionally when that condition is met. A bare `report` entry with no `when` therefore surfaces whenever the gate is reachable; requiring a condition that need not exist would make the mode inert. A `when` declared on a `report` entry is subject to the **same per-class binding** as `mode: auto`: it must name that class's own condition. The row is emitted **at most once per gate occurrence per class**. A gate occurrence spans one opening of the gate: a gate a human takes an hour to reach produces one row, not one per poll cycle, while a gate that closes and re-opens is a **new occurrence** and re-surfaces the proposal. What counts as a re-opening is **per class**: a **fresh review round** for `approve` / `route_fixup` / `waive` (a fix-up round trip), a **subsequent distinct failure of the same stage** for `retry` (a stage that fails, is retried and fails again), and a **re-becoming-ready merge gate** for `merge` (a gate that became ready, un-became ready and became ready again).

**Known limitation (residual under-emission).** The re-occurrence discriminators are read from the audit chain, and each degrades to the base occurrence key on an unreadable read — so an unreadable discriminator **under-emits** (it suppresses a re-surface) rather than flooding, the safe direction. The `merge` proxy is the run's approval count, which advances only across an un-ready/re-ready cycle driven by an approval; a merge gate re-readied **without an intervening approval** (a gate re-closed by a retry or a fix-up re-dispatch) keeps its key and under-emits. Closing that gap needs a new audit category recording a stage entering/leaving `awaiting_approval` — summing today's available signals would instead break the at-most-once guarantee, so it is deliberately deferred.

### `mode: auto` requires a condition

Each known action class has exactly **one** backend-evaluable condition — the backend has to be able to answer the predicate from run state:

| Class | `when` | Met when |
|---|---|---|
| `approve` | `clean_dual_approval` | every configured reviewer for the gated stage returned an approve verdict and zero concerns are open |
| `fixup` | `convergent_concerns` (+ `min_severity`) | all reviewer verdicts are in, at least one concern is open, and no gating-authority reviewer rejected |
| `waive` | `solo_low` | exactly one open concern, and its severity is low |
| `retry` | `infra_flake` | the latest stage failure is classified as an infrastructure flake |
| `merge` | `gates_resolved_ci_green` | no pending gate approvals, zero open concerns, PR open, required checks green |
| `hygiene` | `objective_reversible` | every mutation the grooming report proposes is an objective, reversible hygiene defect fix (a missing label, an absent parent link, a stale status) and none is destructive |

`min_severity` is accepted on the `fixup` class only. It tunes when `convergent_concerns` auto-routes on an all-approve round: when every verdict is approve-class — no reject to arbitrate — the fix-up auto-routes only if at least one open concern ranks at or above this threshold (`low` < `medium` < `high`, default `medium`). A dual-approve round whose sole open concern is low-severity therefore parks for the operator rather than spending a full fix-up pass. A **reject** verdict bypasses the threshold entirely. An unrecognized severity ranks below `low` and parks (fail-closed).

Four documents are rejected with a message naming the class:

- `mode: auto` with **no** `when`,
- `mode: auto` whose `when` is another class's condition,
- `mode: auto` on an **extension** class (below), which has no backend-evaluable condition at all,
- `mode: auto` on a **non-delegable backlog-grooming** class (`ordering`, `dedup`, `scoping`, `milestone` — below), which is refused by its own branch, with a message naming the class and why it can never be delegated,
- `mode: report` that declares a `when` which is **not that class's own condition** (a foreign condition, or any `when` on an extension class). A bare `report` with no `when` is always accepted; a declared `when` must name the class's own condition, so a proposal the report arm cannot evaluate is refused at validation rather than silently dropped at fire time.

These rules are enforced by the **backend**, not by JSON Schema: the class-name set is open, so no schema keyword can bind a condition to a class the schema does not enumerate. A raw `check-jsonschema` run therefore accepts a document the backend rejects.

### Extension classes

The class-name set is deliberately **open** and per-workflow-type extensible (ADR-065): a workflow type may declare its own class, e.g. `promote` or `rollback`. An unknown class is safe **by construction** — accepted at `mode: gated` and `mode: report`, where it delegates nothing, and rejected at `mode: auto`, where it would need a condition that does not exist.

A class the backend *does* name but deliberately gives no condition is a stronger case of the same rule — see [Backlog-grooming action classes](#backlog-grooming-action-classes) below.

### Backlog-grooming action classes

Five classes extend the open set for backlog grooming (ADR-065 / E54.4 / #2236; `milestone` added by E54.9 / #2309). They are a **registry**, not a convention: what a destructive class may resolve to is decided at parse time, not by a default a later refactor can drift.

| Class | The action | Delegable? |
|---|---|---|
| `hygiene` | objective, reversible defect fixes — a missing label, an absent parent link, a stale status | **yes**, at `mode: auto` under `when: objective_reversible` |
| `ordering` | re-ranks the backlog | **no** |
| `dedup` | closes items as duplicates | **no** |
| `scoping` | decomposes, iceboxes or closes items | **no** |
| `milestone` | scopes a release milestone against a human-supplied release definition — selects, sequences and excludes items and records the calls it declined to make | **no** |

`hygiene` is the only one for which a backend-evaluable condition exists. The other four carry **no condition at all**, and `mode: auto` on any of them is **rejected at parse time** with a message naming the class — not defaulted away. Both are declarable at `mode: gated` and at `mode: report`.

Two independent controls refuse `<non-delegable>: auto`: the explicit branch above, and the class's absence from the condition registry (which makes the extension-class rule the second refusal). Each is pinned by its own test, so neither masks the other's removal.

**A workflow tier and the grooming classes are disjoint sets.** `autonomy: low` expands to `approve` / `fixup` / `waive` / `retry` / `merge` only — it never names a grooming class — so declaring `autonomy: low` **and** an explicit grooming matrix is not an explicit-overrides-tier contradiction, and `hygiene` legitimately resolves to `auto` under it. An escalation's `max_autonomy: low` **ceiling** is a different operation and *does* clamp `hygiene` to `gated`, via the documented extension-class fail-closed arm.

**No grooming class reaches a `may_*` knob.** The derived-OperatorAgent bridge maps only the five run-driving classes, so a `hygiene: {mode: auto}` class derives an **empty** knob block and widens authority at no enforcement site. That is what makes shipping `objective_reversible` before its evaluator exists fail-closed rather than a gap — the posture the non-diff `trigger` forms originally shipped with, declarable before anything produced them. Both now have producers (`scheduled` since the [workflow schedule](#workflow-schedule-schedule), E79.1 / #3725), so `objective_reversible` alone carries that precedent.

### The tiers

`autonomy` expands to a matrix. The three tiers are `docs/METHODOLOGY.md`'s autonomy tiers and reproduce the shipped `workflow-preset-<tier>.yaml` delegation blocks:

| Class | `low` | `medium` | `high` |
|---|---|---|---|
| `approve` | `gated` | `auto` / `clean_dual_approval` | `auto` / `clean_dual_approval` |
| `fixup` | `gated` | `auto` / `convergent_concerns` | `auto` / `convergent_concerns` |
| `retry` | `gated` | `auto` / `infra_flake` | `auto` / `infra_flake` |
| `waive` | `gated` | `gated` | `auto` / `solo_low` |
| `merge` | `gated` | `gated` | `auto` / `gates_resolved_ci_green` |
| `page_human_on` | *(none)* | the seven events below | the seven events below |

The medium/high page list is `gating_reviewer_reject`, `plan_rejection`, `scope_amendment`, `budget_override`, `policy_override`, `exception_request`, `requirement_arbitration`. A tier emits `gating_reviewer_reject`, never a bare `reviewer_reject` — a tier must not expand to a value undeclarable under the grammar it belongs to.

**What is and is not machine-checked:** the corpus at `docs/spec/tier-expansion-fixtures.json` links the two hand-maintained implementations (`expandTier` in `backend/internal/spec` and `tierExpansion` in `cli/internal/spec`) — a drift between them fails CI. The prose table and the `$defs/autonomy_tier` description in the JSON Schema are transcribed by hand only and are not machine-checked against the corpus.

An explicit `actions` entry **overrides the tier for that class only**; unlisted classes keep the tier's value, and a class no tier names resolves to `gated`.

### `page_human_on` — the events that always page

`page_human_on` is a reserved key of `actions`, not an action class. It lists the events that page the human regardless of any class's `mode`. Closed set: `gating_reviewer_reject` (an agent reject on an agent-only implement review, where no human approver overrides it), `advisory_reviewer_reject` (an agent reject under agent + human authority — non-blocking and arbitrable, so it does not page on its own), `plan_rejection`, `scope_amendment`, `budget_override`, `policy_override`, `exception_request`, `requirement_arbitration`, and `clarification_request` (the planner parking the plan stage at `awaiting_input` because the issue is not yet plannable).

A human reviewer's reject never arrives as an agent review verdict at all — it surfaces as a gate rejection, which already pages.

### `model_policy` — operator-agent model selection

`model_policy` is the other **reserved key** of `actions`, so it keeps the wholesale gate-override semantics it needs. Neither reserved key is an action class, and a property named like one of them is never treated as one.

```yaml
actions:
  model_policy:
    strategy: explicit_defaults     # follow_plan_recommendation | explicit_defaults
    defaults:                       # applied under explicit_defaults; each stage optional
      plan: claude-opus-4-8
      implement: claude-sonnet-4-6
      review: gpt-6.2-astra
    allowed:                        # composes with — never widens — the deployment allow-list
      - claude-opus-4-8
      - claude-sonnet-4-6
      - gpt-6.2-astra
```

- **`strategy`** — `follow_plan_recommendation` (the operator agent follows the plan artifact's per-stage model recommendation) or `explicit_defaults` (it applies the `defaults` map, falling back to the deployment default for any unset stage).
- **`defaults`** — an optional model per stage kind: `plan`, `implement`, `review`, each optional. (This key is `model_policy`'s own; it is unrelated to the file- and workflow-level reuse `defaults` block.)
- **`allowed`** — the models the operator agent may select. It **composes with, never widens,** the deployment per-adapter allow-list.

`model_policy` is **declarative**: the operator agent reads the resolved policy from the run-status delegation block and applies it through the existing per-stage model override channels, still bounded by the deployment allow-list. An absent `model_policy` is omitted from the wire.

### Placement, and the wholesale gate override

Both surfaces are declarable at **workflow** level (the default for every gate) and on an **approval gate**. A gate declaring **either** `autonomy` or `actions` supplies the WHOLE block — nothing is inherited from the workflow level. So a gate declaring only `actions: {merge: {mode: auto, when: gates_resolved_ci_green}}` on an `autonomy: high` workflow has **no tier**: `merge` is auto and every other class falls to `gated`, not to high's value. `page_human_on` and `model_policy` are part of the block and are likewise never merged across levels.

**Fail-closed default.** A level declaring neither surface delegates nothing: every judgment pages the human. Nothing expressible in this grammar widens agent authority beyond what the run-state conditions above can answer.

### Provenance

Resolution records, per class, **which input decided it**: `explicit` (an `actions` entry), `tier` (the shorthand expansion), or `default` (the fail-closed fallback). The resolved tier and matrix are surfaced on the run-status `delegation` block alongside the evaluated-action list, so an operator can read `approve: gated (tier)` rather than infer it from a missing knob.

## Incident hotfix preset (`hotfix_change`)

The incident hotfix workflow (ADR-053, E35.5 / #1602) ships as [`examples/workflow-v2-hotfix-change.yaml`](examples/workflow-v2-hotfix-change.yaml). It is composed only from the grammar above; no rule in the validator is specific to it. Three tests read the shipped bytes: `backend/internal/spec/hotfix_change_test.go` (stage shape, trigger routing, resolved matrix, and the tighter-than-`feature_change` comparison against the embedded medium preset), `backend/internal/server/hotfix_change_preset_test.go` (alert admission → persisted run → run-status `delegation` block), and the CLI's `TestRunValidate_HotfixChangeExample_OK`. Nothing registers it by default: the operator copies the `hotfix_change` stanza into `.fishhawk/workflows.yaml` and adapts the repository-specific knobs (reviewer models, the verify command, the full `forbidden_paths` list). In this repository that copy also needs a `hotfix_change.implement` case in `testdata/policy/agent-instruction-paths.json` in the same commit, because `TestRepoSpecForbidsAgentInstructionPaths` requires a case for every implement stage in the live spec.

**Shape.** The same in-run stages as `feature_change`: `plan` → `implement` → `acceptance` (against the **preview** instance, before merge) → `review` (human). The plan gate is **retained**. Alert text is untrusted input, and the plan gate puts the plan derived from it in front of a human before any code is written. One consequence follows: the implement stage declares no `executor.timeout`, so `policy.max_stage_runtime: 20m` is also the **plan gate's implement budget**. A hotfix plan predicting more than about 20 minutes is refused at approval and pushed to decompose (or to an explicit budget override). An incident fix that big is a `feature_change`, or a decomposed run.

### Tightened knobs

| Knob | medium-preset `feature_change` | `hotfix_change` | Enforced today? | Rationale |
|---|---|---|---|---|
| `policy.max_stage_runtime` | `30m` | `20m` | **yes**: the resolved agent stage timeout, and the plan gate's implement budget | emergency cadence; see the plan-gate consequence above |
| `budget.limit_usd` (plan / implement / acceptance) | 4 / 12 / — (no acceptance stage) | 3 / 8 / 3 | **yes**: per-stage spend is checked on each trace upload (#2328); at the preset's `enforcement: advisory` a breach records `stage_budget_exceeded` and the run proceeds, while `blocking` cancels the run | the cost ceiling that actually binds |
| `constraints.max_files_changed` | 45 | 15 | **yes**: post-hoc diff constraint | a hotfix is a narrow change |
| `budget.max_runtime` (plan / implement / acceptance) | `15m` / `30m` / — | `10m` / `20m` / `10m` | **no**: declared, calibration-pending (#2328) | states intent only |
| `budget.max_tokens` (plan / implement / acceptance) | 200000 / 500000 / — | 150000 / 300000 / 150000 | **no**: declared, calibration-pending (#2328) | states intent only |
| `executor.verify.timeout` | `15m` | `15m`, **unchanged** | yes | a gate killed by its timeout reads as a verify failure with no failing test (#3383) |
| `on_ci_failure.max_retries` | 1 | 1 | yes | one self-heal on a routine CI regression |
| periodic `budgets` | weekly, advisory, $50 | **none** | — | advisory changes nothing for the run; blocking refuses a new run at admission and parks an admitted run's later host-dispatched stages, which would refuse or stall an incident fix |
| `reviewers` | two advisory agents + `human: 1` | the same | — | dual review runs concurrently, so it costs no wall-clock |

The emergency cadence is enforced by `max_stage_runtime`, `max_files_changed` and `limit_usd`. The tighter `max_runtime` and `max_tokens` values state intent only and enforce nothing until #2328's calibration lands. `TestHotfixChangeExample_TighterThanFeatureChange` pins the strict-less comparisons, including `limit_usd`, and pins the unchanged verify timeout.

### Delegation: merge is never delegated

The workflow declares `autonomy: medium` plus explicit `actions` entries `approve`, `waive` and `merge`, each `mode: gated`, and an explicit `page_human_on` listing the full nine-event closed set. That is the medium tier's seven events plus `advisory_reviewer_reject` and `clarification_request`, so any reviewer reject pages during an incident. Resolved matrix:

| Class | Mode | Source |
|---|---|---|
| `approve` | `gated` | `explicit` |
| `fixup` | `auto` / `convergent_concerns` | `tier` |
| `waive` | `gated` | `explicit` |
| `retry` | `auto` / `infra_flake` | `tier` |
| `merge` | `gated` | `explicit` |

"Merge is never delegated" is a **convention**, and its enforcing knobs are named here:

- **The explicit `actions.merge: {mode: gated}` entry.** An explicit entry wins over any tier for its class, so raising the workflow to `autonomy: high` leaves approve, waive and merge `gated`. The medium tier already gates waive and merge; the explicit entries exist so that a tier change cannot widen them. `TestHotfixChangeExample_MergeNeverDelegated` asserts `Source: explicit` and re-resolves the document with the tier raised to `high`.
- **No gate-level `autonomy` / `actions` block.** A gate-level block replaces the workflow block wholesale ([Placement](#placement-and-the-wholesale-gate-override)), so anyone adding one must restate `merge: {mode: gated}` in it.
- **The `review` stage's human approval gate**, whose `approvals.not: [author, agent]` excludes the change's author and any agent identity.

**Limit:** the grammar does not refuse `merge: {mode: auto, when: gates_resolved_ci_green}` on this workflow. Unlike the non-delegable backlog-grooming classes, `merge` is auto-eligible, so an operator who edits their copy to delegate merge is not stopped by the validator. The tests pin the shipped bytes only.

### Routing: `applies_to.trigger` includes `diff`

The alert ingress (E35.4 / #1601) auto-starts its source's workflow, `hotfix_change` by default, with `trigger_source: alert`. Admission maps that source onto the `diff` trigger form (`appliesto.TriggerFormForSource`), so the preset declares `applies_to: {trigger: [diff]}`. A workflow that omits `diff` refuses every auto-started alert run with 422 `workflow_not_applicable`; `TestStartAlertRun_ShippedHotfixChangePresetAdmitted` pins this, with a `[scheduled]` variant that is refused. The preset declares no `labels` criterion: the alert path hydrates issue context best-effort, and a labels criterion fails closed on an empty snapshot. Auto-start itself is off unless the alert source sets `auto_start: true` (ADR-053 fork 2). See `backend/internal/alerttrigger/README.md`.

### Post-deploy verification is a follow-on `release` run

`hotfix_change` does **not** deploy and does **not** verify the deploy. Its acceptance stage validates the preview instance before merge, as in `feature_change`. A hotfix gets post-deploy verification **only** when the operator starts the follow-on `release` run after merge, built from [`examples/workflow-v2-release-acceptance.yaml`](examples/workflow-v2-release-acceptance.yaml) ([Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy)). That run is staging-only (ADR-053 Decision 3: a production alert is verified against staging), and a failed verdict there yields the operator-gated rollback offer, which applies only to a run with no `implement` stage. Three runtime facts keep deploy and verify out of this workflow today:

1. Acceptance target and egress resolution read the **first** acceptance stage run-wide, so a second, post-deploy acceptance stage would get the preview's host and target URL.
2. A plan omitting acceptance (`verification.acceptance_surface: none`) deletes **every** pending acceptance stage of the run.
3. A post-deploy acceptance stage placed after `review` leaves the merge gate at `acceptance_pending`.

## Test conventions

An optional **top-level** `test_conventions` array making test-location rules per-repo data for the plan-gate test sweep. Each entry maps production files matching a glob to candidate test-file path templates; the sweep flags a candidate test that **exists on the base ref but is missing from the plan's scope file list**. Advisory-only and fail-open — it never blocks a plan.

```yaml
test_conventions:
  - match: "src/**/*.py"
    candidates:
      - "tests/test_{name}.py"
  - match: "lib/**/*.rb"
    candidates:
      - "spec/{relpath}_spec.rb"
```

- **`match`** — a doublestar glob (`**` crosses `/`) matched against the repo-relative production-file path. A scoped file whose basename matches a candidate's shape is treated as a test, not a production file.
- **`candidates`** — one or more test-file path templates (minimum one) for a matched production file. Template variables: `{dir}` (the production file's directory), `{name}` (basename without its final extension), `{ext}` (final extension without the dot), `{relpath}` (the repo-relative path without its final extension).
- **Built-in defaults are always on.** The sweep ships defaults reproducing the Go rule (`**/*.go` → `{dir}/{name}_test.go`) and colocated TypeScript. Declared conventions **append** to these — they never replace them — so a repo declaring only Python and Ruby keeps Go and TypeScript covered.

## Review conventions

An optional **top-level** `review_conventions` map declaring repo-specific documents an agent reviewer is handed alongside the plan or diff it reviews (ADR-068 / E55.2 / #2243). Each entry is **named**; a `plan` or `implement` stage **selects** entries by name through [`reviewers.conventions`](#reviewers).

```yaml
review_conventions:
  backend:
    path: docs/conventions/backend.md
  crypto:
    path: docs/conventions/crypto.md
    applies_to:                 # optional; a $defs/predicate object
      paths: ["backend/internal/crypto/**", "**/*_crypto.go"]
    severity_cap: medium        # optional; low | medium; absent = uncapped
    required: false             # optional; default true

workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        # ...
        reviewers:
          agents: [{provider: anthropic}]
          conventions: [backend, crypto]
```

- **`review_conventions`** — a map from a `snake_case` convention name (`^[a-z][a-z0-9_]*$`) to one entry; at least one entry when the key is present.
- **`path`** — required. The repo-relative, slash-separated path of the convention document. It must be **canonical**: an absolute path, a backslash, an empty segment (a doubled or trailing slash), a `.` or `..` segment, and a control or line-separator character are each refused at validation, naming the reason. The repo-document resolver that fetches the file applies the same rule set at resolution time and stays the authoritative check.
- **`applies_to`** — optional. A [path predicate](#path-predicate) narrowing which changes the convention attaches to — the **same object** `applies_to` routing and `escalations.match` consume, not a bare glob list (`applies_to: ["backend/**"]` is a schema error; write `applies_to: {paths: ["backend/**"]}`). **Absent**, the convention attaches to every review of every stage that selects it. `change_kind` is refused here exactly as on the other two consumers: nothing produces a change kind today, so the convention could never attach. The predicate's own rules (no empty predicate, no malformed glob, a known `trigger` form) are checked at this declaration site by the shared validator.
- **`severity_cap`** — optional; `low` or `medium`. A ceiling on the severity a reviewer may assign to a concern that rests on this convention, **enforced by the server at verdict ingest** (see [Runtime semantics](#runtime-semantics-e553--2244)), not by asking the model. **Absent means uncapped.** `high` is not declarable: it is the top of the reviewer concern-severity ladder (`high` > `medium` > `low`), so a `high` cap would clamp nothing, and a control that does nothing is refused rather than accepted.
- **`required`** — optional; **defaults to `true`**. Whether the review **fails** when the declared document is missing at the run's admission commit. `true` fails loudly rather than letting a review run silently without the convention; `false` degrades to reviewing without it and records the omission. What "fails" means per reviewer authority is under [Runtime semantics](#runtime-semantics-e553--2244).

**Named and referenced, not inline.** A convention names a file in the repository under review, so its text changes through the same review as any other file. There is no inline `text:` alternative — the entry is `additionalProperties: false`, so `text:` is a schema error.

**Declared, never auto-discovered.** No document is read because it exists at a conventional path. A convention reaches a reviewer only when it is declared here **and** selected by a stage.

**Every declared entry must be selected, and every selection must resolve.** A stage's `reviewers.conventions` naming an undeclared entry is refused at the selector's index (`/workflows/<wf>/stages/<i>/reviewers/conventions/<j>`, mirroring `inputs[].from_stage`), and an entry no stage selects is refused at `/review_conventions/<name>` — a declaration that reaches no reviewer is a control that does nothing. Selection is valid only on a `plan` or `implement` stage (the only stages with an agent-review loop) and only on a stage configuring at least one agent reviewer.

**Interaction with `defaults.reviewers`.** `conventions` lives inside the `reviewers` block, and a `defaults.reviewers` block is taken **whole** onto every stage that does not declare its own `reviewers` (see [Reuse](#reuse-defaults-and-extends)). A file-level reviewers default carrying `conventions` therefore lands on every inheriting stage — including a `review`, `acceptance` or `deploy` stage, where it is refused at that stage's resolved path. Give such a stage its own `reviewers` block. Conversely, a selection made only inside a `defaults.reviewers` block that no stage inherits selects nothing, and the entry it names is refused as unselected.

### Runtime semantics (E55.3 / #2244)

A selected convention is now **rendered and enforced**, not inert. The server-side contract (selection helpers, resolution core, ingest, the dispatch-lock bound) is `backend/internal/server/README.md` § "Review-convention consumer"; prompt placement is `backend/internal/prompt/README.md`; the verdict fields are `backend/internal/planreview/README.md`.

- **Where it is read: review prompts only.** Conventions reach the agent reviewers of the selecting `plan` stage (plan review) and `implement` stage (implement review, including the fix-up re-review and a decomposed parent's consolidated review). They never reach an author prompt — plan, implement, fix-up or acceptance — and never the `/prompt` endpoints. An attached [reviewer persona](#reviewer-personas) sees the same conventions as the stage's standard reviewers.
- **When `applies_to` matches.** Both review sites match against ONE change: the run's admission facts — the trigger form and the issue labels, the same change [workflow routing](#workflow-routing-applies_to) evaluates — plus the site's paths: the plan's `scope.files` union at plan review; every changed path of the full diff, **including a rename's old path**, at implement review. A label-only or trigger-only `applies_to` therefore selects at both sites or at neither. The selecting stage is the workflow's **first** stage of the reviewed type, as for `reviewers` config; a workflow with two `implement` stages selecting different conventions applies the first one's selection to both.
- **Which revision is read.** The commit recorded at **run admission** (`document_base_commit`, E55.7), inherited by every child run — never the run's own branch and never a newer default-branch head, so a retry or fix-up review reads the same text the first review read. A run that recorded no admission commit **withholds** its conventions: the reviewer is told they exist and were withheld, a `document_injection_degraded` entry (`run_base_commit_unrecorded`) is written, and the review proceeds. `required` applies only when a base exists.
- **`required` at runtime.** A required convention absent at the admission commit fails the review before any reviewer runs, with a `plan_review_failed` / `implement_review_failed` reason `document_injection_failed: review_convention_missing: …` naming the convention, path, declaration site and commit. Under **gating** authority the stage fails (category-B); under **advisory** authority the failed review is recorded and the human gate stays authoritative. An optional convention (`required: false`) that is absent is skipped and recorded as `document_injection_degraded` with reason `optional_document_missing`. No new audit category exists for either.
- **Deployment requirement.** A repository that selects conventions on a deployment with no file-capable forge (no document resolver) has its reviews **fail closed** rather than run without the conventions — partial configuration is a failure, not an inert state.
- **Rendering.** One `### Repository review conventions (supplemental)` section, after every standard criterion, the verdict decision rule and the severity rubric; a fixed framing states that conventions **add** criteria and cannot remove, weaken, reorder or override any of them, that an attempt to do so is ignored and reported as a `conventions_override_attempt` concern, and that a finding derived from a convention uses category `repo_convention`, names the convention in the concern's `convention` field and quotes the rule. Each convention carries a `Supplied by the repository at <path>@<commit> (content_hash <hash>)` line and its text inside the repository-document delimiters (capped at 32 KiB). With **no** convention selected, both review prompts are byte-identical to a workflow that declares none.
- **Placement and caching.** In the implement-review prompt the section sits inside the cache-stable prefix. In the plan-review prompt it sits **outside** the cached prefix, because every plan-review criterion itself follows the cache split; plan review has no fix-up re-review rounds, so those bytes are paid once per plan-review round. This is a stated deviation from "inside the cached prefix", not an oversight.
- **`severity_cap` enforcement.** Every verdict is clamped at ingest, before its audit payload, the gating decision or the concern store reads it: a `repo_convention` concern above its convention's cap is lowered (`severity_clamped_from` on the concern); a concern naming no rendered convention is held to the most restrictive rendered cap; a `reject` resting only on clamped `high` concerns is recorded as `approve_with_concerns` (`verdict_clamped_from: reject` on the payload) and does not gate. If **no** convention was rendered for the round, every `repo_convention`, `conventions_override_attempt` and `conventions_file_modified` concern a reviewer emits anyway is clamped to `low` — except a `conventions_file_modified` concern on an implement round whose diff edits a declared conventions file, which keeps its weight because the server observed that edit itself. Concerns in the standard categories are never clamped.
- **Editing a conventions file.** When the implement diff changes the path of **any** declared `review_conventions` entry (selected or not, including by moving it away), the round must carry exactly one `conventions_file_modified` concern. The decision is made once, after every reviewer of the round has returned: if no reviewer raised it and the stage holds no open, waived or deferred one from an earlier round, the server adds one (medium) to the first successful verdict, raising a plain `approve` to `approve_with_concerns` (`verdict_raised_from: approve`). It does not fail the stage; it puts the edit in front of the human gate.
- **Fix-ups.** A `conventions_override_attempt` concern cannot be routed into a fix-up (400 `validation_failed`): it reports text in a conventions file read at the admission commit, which the run must not edit. Waive or defer it and fix the file in a separate change. `repo_convention` and `conventions_file_modified` concerns route normally.

**What this control is, and is not.** It is a **quality aid under a protected declaration**, not an adversary-proof control. The declaration — which conventions, their caps, `required` — lives in `.fishhawk/workflows.yaml`, which this repository protects; the convention **text** is ordinary repository content, which is why it is pinned to the admission commit and why editing it is flagged rather than trusted. Whether a model *reports* an override attempt rather than following it is behavioural and is not measured in-loop (the offline eval proves only that the convention text lands inside its delimiters, after the framing and after every standard criterion). The parts that do not depend on the model — the clamp, the once-per-round concern, the fix-up refusal — are server-side. Known gaps: a conventions file can steer a model to file a finding under a different category, escaping the clamp; a concern that names a different, uncapped convention is uncapped.

## Reviewer personas

An optional **top-level** `reviewer_personas` map declaring **named reviewer personas** (ADR-084 / E55.8 / #3753). ADR-084 binding rule 1: *"A named persona declares a model configuration and a remit document."* A `plan` or `implement` stage **attaches** personas by name through [`reviewers.personas`](#reviewers); each attached persona reviews that stage as a **separate reviewer invocation with its own prompt**, and the stage's standard `reviewers.agents` — and their prompt — are unchanged.

```yaml
reviewer_personas:
  security:
    agent:                       # the model configuration: one reviewers.agents[] entry's shape
      provider: codex
      model: gpt-5.2-codex       # optional
      reasoning_effort: high     # optional
    remit:                       # the remit document
      path: docs/review/security-remit.md
      severity_cap: medium       # optional; low | medium; absent = uncapped

workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        # ...
        reviewers:
          agents: [{provider: anthropic}]
          personas: [security]
```

- **`reviewer_personas`** — a map from a `snake_case` persona name (`^[a-z][a-z0-9_]*$`) to one persona; at least one entry when the key is present. A persona entry is closed over exactly `agent` and `remit` (both required) and the optional `decision_record`.
- **`agent`** — the persona's model configuration. It is the **same schema** (`$defs/agent_reviewer`) as one [`reviewers.agents[]`](#reviewers) entry, so `provider` (required; `anthropic | claudecode | codex | antigravity`), `model`, `reasoning_effort`, `agent_version` and `optional` mean exactly what they mean there. A malformed `agent_version` range is refused at the persona's own path (`/reviewer_personas/<name>/agent/agent_version`).
- **`remit`** — the document the persona reviews against: `path` (required) and `severity_cap` (optional). The remit **reuses the review-conventions machinery inline** rather than naming a `review_conventions` entry: `path` is held to the same canonical repo-relative path rule (refused with the same reasons as a [review convention](#review-conventions) `path`), and `severity_cap` is the same closed set (`low` | `medium`; `high` is not declarable). Like a convention, a remit names a file in the repository under review — there is no inline `text:` alternative. Unlike a convention it carries no `required` and no `applies_to`: an attached persona reviews every change its stage reviews, and a remit that cannot be resolved degrades only the persona (below), never the stage.
- **`decision_record`** — optional; opts the persona into the [decision-record selection](#decision-record-selection) (ADR-084 D4(b) / binding rule 4 / E78.5 / #3756). Closed over exactly `index` (required): the repo-relative path of the decision-record index (`adr-index-v1`, e.g. `docs/adr/index.json`), held to the same canonical path rule as `remit.path` and refused at `/reviewer_personas/<name>/decision_record/index` with the same reasons. The rule runs after the remit rule and before the `agent_version` rule, in both the backend and `fishhawk validate`. A persona without `decision_record` reads no decision record and its prompt is exactly as described below.

**Two attachment routes.** A persona is attached either **statically**, by a stage's `reviewers.personas` (it then reviews every change that stage reviews), or **by an escalation**, through an [escalation's `require.reviewers`](#escalations) (it then reviews only a change matching that escalation's predicate). The two compose as a de-duplicated union per review, so a persona attached both ways runs once.

**Declared, never auto-discovered; every declared persona must be attached, and every attachment must resolve.** A stage's `reviewers.personas` naming an undeclared persona is refused at the attachment's index (`/workflows/<wf>/stages/<i>/reviewers/personas/<j>`) — an escalation's `require.reviewers` naming one is refused at its own index — and a persona that no stage of the resolved document attaches **and** no escalation requires is refused at `/reviewer_personas/<name>` — a declaration that runs no review is a control that does nothing. Attachment is valid only on a `plan` or `implement` stage (the only stages with an agent-review loop) and only on a stage configuring at least one agent reviewer: a persona reviews **in addition to** the standard reviewers and inherits their authority. Each persona rule runs immediately after its `review_conventions` sibling, in both the backend and `fishhawk validate`.

**Interaction with `defaults.reviewers`.** `personas` lives inside the `reviewers` block, which a `defaults.reviewers` block supplies **whole** to every stage that does not declare its own. An attachment inherited that way counts as an attachment on each inheriting stage (and is subject to the stage-type rule there); an attachment made only inside a `defaults.reviewers` block that every stage overrides attaches nothing, and the persona it names is refused as unattached — the same rule, with the same verdict on both validators, as `reviewers.conventions`.

**Runtime contract.** At review time each attached persona becomes one extra invocation in the stage's existing plan-review or implement-review loop:

- **Its own prompt.** The persona's prompt is the stage's normal review prompt (the plan or diff, plus every document already injected for the stage) with the persona's remit appended as one more injected document, resolved from the run's pinned admission commit. The standard reviewers' prompt is built exactly as it is without the persona, byte for byte. The persona's own `agent` configuration is used as declared; a gate-resolved review-model override does not apply to it.
- **Inherits the stage.** A persona inherits the stage's review authority (a persona reject under `gating` authority blocks like any agent reject), counts toward the round's configured reviewers, is named in the `*_review_started` entry's `personas` list, and stamps `persona` on its verdict entry.
- **Fails closed for the persona only.** A persona whose remit cannot be resolved — the document is missing at the base commit, the run recorded no base commit, no repo-document resolver is configured, or the injection cannot be attributed — does **not** run: it records a terminal `*_review_skipped` entry with reason `persona_remit_unavailable` and a named `detail`, and the standard reviewers still run. The same holds for a persona's declared decision record (below), with a `decision_record_*` detail. A persona whose provider is unavailable on the deployment degrades like any reviewer (`reviewer_unavailable`, per its `optional`). **Exception (#3913):** a persona an [escalation's `require.reviewers`](#escalations) attached — even one the stage also attaches statically — that cannot run, under **gating** review authority, fails the reviewed stage (category B, reason `*_review_rejected: escalation_persona_unavailable: …` naming each persona and its skip reason), and `optional: true` does not exempt it, because an escalation may only raise; its skip entry carries `escalation_attached: true`. A static-only persona, and any persona under advisory authority, keeps the degrade.

### Decision-record selection

A persona declaring `decision_record` reviews against the repository's settled decisions as well as its remit (ADR-084 D4(b) / binding rule 4 / E78.5 / #3756):

```yaml
reviewer_personas:
  architect:
    agent: {provider: anthropic}
    remit: {path: docs/review/architect-remit.md}
    decision_record:
      index: docs/adr/index.json   # adr-index-v1
```

- **Pinned to the base.** Each review round the persona joins resolves the index, and every record it selects, at the run's pinned **admission commit** — never the change's branch, so a branch that edits a decision record cannot change what the persona is shown.
- **Selected by `applies_to`.** The index is parsed strictly (`schema_version: adr-index-v1`; an unknown field, a malformed id / path / status / glob, or a duplicate id or path refuses the whole index). A record is selected when one of its `applies_to` globs (the shared [path predicate](#path-predicate)) matches the round's change paths — the plan's scope at plan review; the **approved** plan's scope united with the reviewed diff's paths at implement review. A record with an empty `applies_to` is never selected.
- **Ranked, then budgeted, never truncated.** Matches are ranked `accepted` first, then by more matched change paths, then newer (higher ADR number), then id. The index is always injected, under its **own budget**, 1.5× the repo-document resolver cap (49,152 bytes at the 32 KiB default; shown truncated only when it alone exceeds that budget, #6280). The matching records follow **in full**, in rank order, while the summed rendered bytes of the shown records stay within a **separate record budget** equal to the resolver cap (32 KiB by default; `cap_bytes` on the selection entry), so the index's size never starves the records (#4399). The persona's remit and the fixed system framing are **outside** both budgets. The first match that does not fit whole, and every lower-ranked match, is shown only as its **Decision section(s)** — every level-2 section whose heading begins with "Decision", verbatim, framed as an excerpt naming the record's path (#4489) — when that fits what remains; so no record is shown more fully than a higher-ranked one. The first match with no Decision section or whose excerpt does not fit is dropped along with every lower-ranked match; dropped records are named in the prompt and in one `document_truncated` audit entry carrying a `selection` payload, and a record is never shown truncated.
- **Status is framed, not implied.** Each injected record is headed with its status: only `accepted` is presented as a settled decision; `unknown` (acceptance never confirmed), `proposed`, `superseded` and `rejected` are each framed as what they are.
- **Persona-only and attributed.** The index and records reach the persona's own prompt only — the standard reviewers' prompts are unchanged byte for byte — and the remit, index and records are attributed as one injection set (`document_injected`: path, commit, content hash), so a persona's quote of a record is verified against the text it was actually shown.
- **Fails closed for the persona only.** A missing index (`decision_record_index_missing`), a malformed index (`decision_record_invalid`), or a selected record absent at the commit, a missing or malformed base commit, or any other resolution failure (`decision_record_unresolvable`) skips the persona with `persona_remit_unavailable` — never a partial selection, and never the stage, except that a persona an escalation attached, under gating review authority, fails the reviewed stage with a named reason (#3913).

**Not yet.** `severity_cap` is grammar only until E55.10 (#3755) clamps a persona's concerns at ingest and attributes them by reviewer role. Runner-hosted reviewers (E63 / #2307) must carry personas when they land (ADR-084 rule 6).

## Verdict transfer (`verdict_transfer`)

An optional **top-level** `verdict_transfer` block declaring the repository's **merge-candidate verdict-transfer surface** (ADR-124 / #4657, amending ADR-098). ADR-096 verdict transfer lets a merge candidate keep its verify verdict across a base advance when the base delta and the pull request's own delta are independent; the daemon's transfer mode (`off` | `shadow` | `enforce`, default `shadow`) decides whether a transfer decision is only recorded or acted on. The surface is the repository's to declare (ADR-110): the product carries no built-in pattern set and never applies one implicitly.

```yaml
verdict_transfer:
  global_surface:            # verdict-wide (G): a change here always re-verifies
    - "go.work"
    - "**/go.mod"
    - "ci/**"
  shared_artifact_dirs:      # directories both deltas may meet in
    - "web/"
  doc_check_inputs: []       # doc-check (D) inputs
  inert_paths:               # paths no verify input reads
    - "**/README.md"
    - "docs/**"
  opaque_paths: []           # subtrees the classifier must not reason about
  completeness_check: "go test ./internal/coverage -run TestDeclarationComplete"
```

Quote every entry: a bare `**` scalar is a YAML alias.

- **One block per repository.** `verdict_transfer` sits at the document root, never inside a workflow, so no workflow can carry a narrower surface.
- **Read from the admission spec.** The block is resolved from the run's cached **admission** spec, never from a checkout, so a pull request cannot change the surface its own transfer decision uses, and an edit applies to runs admitted after it merges. A change to the workflow spec itself (`.fishhawk/workflows.yaml`) always forces the pass, whatever the block declares: the spec is self-covering.
- **Members.** No member is required and no list has a minimum length; the schema enforces only the member types and the closed member set (an unknown member is refused at admission).
  - **`global_surface`** — the ADR-098 D1 verdict-wide (G) class: root-anchored doublestar patterns over repository-relative, slash-separated paths. A changed path matching one, on either delta, forces the pass.
  - **`shared_artifact_dirs`** — ADR-096 D1(d) shared-artifact directory prefixes, each ending in `/`. A pull-request path and a base-delta path that any declared directory both contain are dependent, whatever else covers them.
  - **`doc_check_inputs`** — the ADR-098 D1 doc-check (D) inputs. Until ADR-098's D-i/D-ii relaxation lands (#4317), a match on either side forces the pass (`doc_check:<path>`).
  - **`inert_paths`** — declared-inert patterns, consulted only for a changed path that no other class covers.
  - **`opaque_paths`** — subtrees whose change refuses transfer (`undecidable:opaque_path:<path>`).
  - **`completeness_check`** — a declarative reference naming the conformance test or harness that proves the declaration covers every verify input (ADR-124 D4). fishhawkd never executes, evaluates or interpolates it; only its presence matters.
- **Refusals, not admission failures.** An empty, incomplete or malformed declaration still parses; the classifier refuses transfer for it and the merge-candidate pass runs:
  - no block → `undecidable:surface_undeclared` (a v0/v1 spec, which cannot declare one, never transfers);
  - no `global_surface` entry → `undecidable:surface_incomplete`;
  - a malformed entry (a pattern syntax error, an absolute or non-canonical path, a directory not ending in `/`) → `undecidable:invalid_surface:<entry>`;
  - no supported import-graph adapter for the **workspace** → `undecidable:unsupported_language`. Today the one adapter is Go, and it applies when a `go.work` or `go.mod` sits at the repository root; a Go module nested elsewhere in the tree is not sufficient;
  - a changed path that no class covers → `undecidable:unclassified_path`.
- **Precedence.** Inside a supported workspace every changed path, on both deltas, is classified by the first match of: `global_surface`, then `opaque_paths`, then the adapter's import-graph coverage (a non-Go path under a package directory belongs to that package), then `inert_paths`. An inert entry never removes a path from graph reach or from the shared-artifact rule; it only stops an otherwise-unclassified path from refusing. Inertness is declared, never defaulted.
- **Prospective coverage.** A valid pattern that matches no current file is not an error: it is recorded on the transfer row as a diagnostic and never refused, and it is not evidence of completeness.
- **Enforce waits for a completeness check.** Enforce mode acts only for a declaration naming `completeness_check`; without one (absent, empty or whitespace only) the repository's decisions stay in shadow.
- **Recorded identity.** Every transfer and shadow row records the classifier version, the declaration's content digest and its admission provenance.
- **Second consumer: the slice gate (#5498).** A decomposition child's implement gate reads the same declaration to decide whether its one verify may be scoped to the slice's reverse-import reach. It is an explicitly **weaker** consumer than transfer. A changed path matching `global_surface`, `doc_check_inputs`, `opaque_paths` or the workflow spec, or any `go.work`, `go.mod` or `go.sum`, forces the full gate. It departs from the inert rule above: a declared-inert path under no package directory contributes no tests. It has no data-read edges and no shared-artifact rule. The parent's fan-in merge-candidate pass stays the full verify and backstops it. A refused or absent declaration keeps the child on the full gate.

## Merge method (`merge_method`)

An optional **top-level** scalar declaring the repository's **forge merge method** (E93.2 / #4658): `squash`, `merge` or `rebase`. Absent means `squash`, the product default ADR-110 names, so a repository that declares nothing keeps today's squash merge. The method is the repository's to declare (ADR-110): no merge path hard-codes one.

```yaml
merge_method: merge
```

- **One per repository.** `merge_method` sits at the document root, never inside a workflow, so every workflow of a repository merges the same way.
- **Read from the admission spec.** The method is resolved from the run's cached **admission** spec (the source `verdict_transfer` uses), never from a checkout, so a pull request cannot change the method its own merge uses, and an edit applies to runs admitted after it merges. An admission spec that does not parse resolves to no method: every merge path refuses rather than falling back to `squash`.
- **Every merge path.** The resolved method is what inline `merge_run`, a delegated merge, merge-on-pass, and the check-gated auto-merge stage each dispatch with.
- **v2 only.** v0 and v1 stay frozen: their closed roots refuse the key, and a v0/v1 run always merges with `squash`.
- **GitHub.** All three values apply per pull request (the GraphQL `mergeMethod` / REST `merge_method`), subject to the repository's own merge settings. A method those settings disallow is refused by the forge; Fishhawk re-reads the repository's settings to attribute that refusal and reports it as `merge_method_refused`. The attribution is best-effort under the caller's deadline, so a plain `not_mergeable` refusal does not prove the method was allowed.
- **GitLab.** A merge request merge has no per-request merge method, so the mapping is:
  - `squash` → `squash: true`;
  - `merge` → an explicit `squash: false`, which overrides a merge request author's squash selection; the project's merge-method setting then decides the commit shape (and a project squash option of `always` or `never` can still override the request);
  - `rebase` → refused **before** the merge-dispatch claim on every merge path (`merge_method_refused`, reason `forge_unsupported`), so nothing is claimed and the forge is never called. Declare `squash` or `merge` for a GitLab repository, and merge a run admitted under `rebase` by hand.

## Merge queue (`merge_queue`)

An optional **top-level** `merge_queue` block declaring the **speculative merge-train depth** ([ADR-150](../adr/150-speculative-merge-queue.md) D1; E115.1 / #5644). Absent means a depth of 1. The effective depth is resolved by the merge queue (ADR-150 D1, #5645).

```yaml
merge_queue:
  depth: 3
```

- **One per repository.** `merge_queue` sits at the document root beside `merge_method`, never inside a workflow.
- **`depth`.** An integer from 1 to 8. An absent block, an empty block (`merge_queue: {}`) or an absent `depth` means 1, the unchanged ADR-093 cycle.
- **Closed block.** `depth` is its only member; any other key is refused. The schema's closed block and integer range are the whole check, with no semantic rule beyond them.
- **v2 only.** v0 and v1 stay frozen: their closed roots refuse the key.
- **Not yet acted on.** The declared depth is not the effective depth. No merge-queue path reads the declaration yet: the D1 clamps, train build and landing are later E115 changes, so every repository still runs at depth 1.

## Forge checks (`forge_checks`)

**Declaration only.** No server path acts on this block today, even with
`mode: enforce`. Verification and merge decisions are unchanged. Under
[ADR-157](../adr/157-forge-checks-satisfy-merge-candidate.md) D1, D4 and D9,
later phases of #5824 (#6029, #6030 and #6031) would read only the run's
cached admission spec, never a candidate checkout.

The block and every nested field are **Repository demand** under ADR-161 D1.
This is operator-authored tier-I repository policy. Adoption and changes
require the Captain's approval, including both additions in the
[ratified #6171 amendment](https://github.com/kuhlman-labs/fishhawk/issues/6171#issuecomment-8159735671).
Declare it once at the root. Neither `defaults` nor `extends` passes it to stages.

```yaml
forge_checks:
  mode: enforce
  checks:
    - {name: Unit tests, app: github-actions, workflow: .github/workflows/unit.yml}
    - {name: Patch, app: ci-2, workflow: .github/workflows/coverage.yaml}
  outside_verify: [Publish]
  tested_tree: head_checkout
  disqualifying_paths: ["scripts/**", "ci/*.sh"]
  wait: 2m3s
  attestations: {coverage: true, check_credentials: true, tested_tree: true, patch_coverage: true}
  patch_coverage_check: Patch
  path_filtered_jobs:
    - {name: Web, paths: ["web/**", "shared/**"]}
    - {name: Docs, paths: ["docs/**"]}
```

### Admission and effective values

All members are optional. The schema checks types, enumerations, duration
syntax and the closed keys of the block, each check, each filtered job and
the attestations. Even `{}` and a filtered job missing paths can parse.
An explicit null block fails. Frozen v0 and v1 refuse the key.

- `mode` accepts `shadow` (default) or `enforce`. In shadow, local verification
  would still govern. Enforce would also require an enforce selection and
  server policy under D9. `EffectiveMode()` reports the declaration alone,
  returning shadow unless the value is exactly enforce.
- `wait` is the fallback delay. Use unsigned integer components with units
  `ns`, `us`, `ms`, `s`, `m` or `h`. The backend and CLI require a representable
  total from **1m through 24h inclusive**. The 24-hour ceiling is a choice
  for this field, not a rule of ADR-157. `EffectiveWait()` returns 15m for
  absence or a zero Go value. An explicit `0s` fails admission.

### Declaration eligibility

A job name can appear only once across `checks`, `outside_verify` and
`path_filtered_jobs`, even for jobs from different workflow files or Apps.
A repeated name makes the declaration ineligible. Names are exact,
case-sensitive, nonblank and free of edge whitespace and control characters.

- `checks` lists all-of leaf jobs. Each job must itself perform part of
  verify. Aggregating results is insufficient. Each entry gives the exact
  check-run `name`, a GitHub `app` slug (alphanumeric runs separated by
  hyphens) and a canonical repository-relative `workflow` file directly
  under `.github/workflows/` ending in `.yml` or `.yaml`. Every listed check
  would need a credited success.
- `outside_verify` lists names of jobs in those workflows outside verify.
- `path_filtered_jobs` (#6171) lists separate jobs by `name`. Each job's
  nonempty `paths` must list every path that makes verify run the same checks.
  A match would require local verification. On other heads only a listed
  filtered or outside job could skip without forcing local verification.
  A running filtered job could still fail or hold the check set.
- `patch_coverage_check` (#6171), when present, must exactly name a member
  of `checks`, even without a patch attestation.
- `disqualifying_paths` adds every path controlling CI execution, selection
  or aggregation. `EffectiveDisqualifyingPaths()` starts with the non-removable
  D4 set (`.fishhawk/workflows.yaml`, `.github/workflows/**`, `.github/actions/**`)
  and appends unseen entries in order. Filtered job paths remain separate.
  Both lists use repository-rooted doublestar globs with canonical relative
  paths, no surrounding whitespace and no leading `!`. A D4 match on either
  side of a rename, or an unreadable or truncated diff, would require a local pass.
- `tested_tree` accepts only `head_checkout`. The workflow would check out
  the pull request head SHA.
- `attestations` records operator assurances. Missing booleans count as false.
  - `coverage` affirms that the checks cover verify apart from patch coverage
    on every head excluded by neither D4 nor a listed filtered path.
  - `check_credentials` affirms that no job running pull-request-controlled
    code holds credentials able to create or update a declared App's check runs.
  - `tested_tree` affirms that every credited job checks out the head SHA.
  - Optional `patch_coverage` affirms that the named check enforces changed-line
    coverage with threshold, exclusions and minimum-statement floor at least
    as strict as verify.

`Eligible()` returns the first refusal in this order.

1. `forge_checks_undeclared` for absence.
2. `declaration_invalid:<member>` for malformed `checks`, `outside_verify`,
   `path_filtered_jobs`, `patch_coverage_check` or `disqualifying_paths`, in
   that order. A duplicate is charged to the later list.
3. `checks_empty`, then `tested_tree_undeclared`.
4. `attestation_missing:coverage`, `attestation_missing:check_credentials`,
   then `attestation_missing:tested_tree`.

Success returns true and an empty reason in either mode. Only an eligible
declaration with a matching patch check and true patch attestation yields
`HasAttestedPatchCoverage()`. Omit either and ordinary eligibility can
still hold, leaving only the original D2(b) route. The additional route
would still require prior local evidence and chain safeguards. Neither
helper proves what a job ran or selects a head. Diff matching (#6029),
chain evidence and #5944 remain separate work.

## Identifier namespaces

| Field | Pattern / values | Notes |
|---|---|---|
| `version` | `"2"` | Single token; no minor chain. A dotted `"2.0"` routes here by major and is then rejected. |
| Workflow / stage IDs | `^[a-z][a-z0-9_]*$` | snake_case; stage ids unique within a workflow |
| `extends` | a workflow key in the same document | same-document only; cycles and unknown bases rejected |
| `autonomy` | `low` \| `medium` \| `high` | tier shorthand; expands to the action matrix |
| `actions.<class>.mode` | `report` \| `gated` \| `auto` | `gated` is the fail-closed default |
| `actions.<class>.when` | one closed condition per class | required for `auto`; on `report` it must be that class's own condition |
| `actions.<class>.min_severity` | `low` \| `medium` \| `high` | `fixup` class only |
| `actions.page_human_on` | closed event set (see above) | reserved key, not an action class |
| `actions.model_policy.strategy` | `follow_plan_recommendation` \| `explicit_defaults` | reserved key, not an action class |
| Stage `type` | `plan` \| `implement` \| `review` \| `deploy` \| `acceptance` | closed set |
| Executor branch | `agent: <string>` xor `human: true` xor `delegate: {...}` | mutually exclusive; `delegate` is deploy-only |
| `executor.model` | non-empty string | agent branch only |
| `executor.agent_version` | space-separated comparator range | agent branch only; malformed ranges rejected by the validator |
| `executor.reasoning_effort` | `low` \| `medium` \| `high` \| `xhigh` \| `max` | agent branch only; claude-code and antigravity `--effort`, codex `-c model_reasoning_effort=` |
| `executor.agent_self_retry` | `true` \| `false` (default `false`) | agent branch only |
| `executor.timeout`, `executor.verify.timeout`, `policy.max_stage_runtime`, `budget.max_runtime`, `replay.time_cap` | `^([0-9]+(ns\|us\|ms\|s\|m\|h))+$` | one duration grammar throughout v2 |
| `executor.verify.max_iterations` | integer `>= 0` (default `0`) | `0` = single-shot gate |
| `executor.verify.scoped_prepass` | `auto` \| `always` \| `never` | advisory; absent = the deprecated `FISHHAWK_GATE_SCOPED_PREPASS` host fallback, else `auto` |
| `executor.delegate.target` | `github_actions` \| `webhook` | `workflow_ref` (+ optional `git_ref`), or `url` (+ optional `secret_env`, `secret_header` \| `secret_field`) |
| `reviewers.agents[].provider` | `anthropic` \| `claudecode` \| `codex` \| `antigravity` | must be a configured capability on the deployment |
| `reviewers.agents[].reasoning_effort` | `low` \| `medium` \| `high` \| `xhigh` \| `max` | codex and antigravity (env-default ladder), claudecode (spec value only); ignored by anthropic |
| `reviewers.agents[].optional` | `true` \| `false` (default `false`) | per-reviewer degradation policy |
| `reviewers.human` | integer `>= 0` (default `0`) | absent block → no reviewers configured; `Reviewers` nil; agent count `0`; resolves `gateless` (no `{human: 1}` default) |
| `reviewers.review_timeout` | duration string | this stage's review-budget floor |
| Input `source` | `github_issue` \| `pull_request` | external trigger; `github_issue` is the issue-anchored member (`Run.IsIssueAnchored`) and is correct on every forge — no `gitlab_issue` member exists |
| Input `artifact` | `plan` \| `pull_request` \| `deployment` | what a later stage may consume; `deployment` acceptance-only, from an earlier deploy stage (v2-only) |
| Produced `artifact` | `plan` \| `pull_request` \| `deployment` \| `acceptance` \| `grooming_report` \| `upkeep_report` \| `comms_report` | `deployment` deploy-only, `acceptance` acceptance-only, `grooming_report`, `upkeep_report` and `comms_report` plan-only (v2-only) |
| `produces[].schema` | `standard_v1` \| `grooming_report_v1` \| `upkeep_report_v1` \| `comms_report_v1` | required alongside the `plan`, `grooming_report`, `upkeep_report` and `comms_report` artifacts respectively |
| `persistence.target` | `originating_issue` \| `fishhawk_audit_log` | closed set |
| `persistence.mode` | `rendered_comment` \| `canonical` | closed set |
| `persistence.update_on_change` | `true` \| `false` | republish in place when the artifact is regenerated |
| Constraint kind | `max_files_changed`, `forbidden_paths`, `allowed_paths`, `required_outcomes`, `diff_coverage`, `agent_instruction_paths`, `allowed_environments`, `change_freeze`, `required_upstream` | object keys; at least one |
| `required_outcomes` items | `tests_added_or_updated`, `ci_green`, `verification_reported` | closed set |
| `required_upstream` items | `review_merged`, `ci_green` | closed set; deploy-only |
| `diff_coverage.format` | `lcov` | only member |
| `diff_coverage.min_new_line_coverage` | integer 0–100 | compared with `>=` |
| `budget.enforcement`, `budgets[].enforcement` | `advisory` \| `blocking` | advisory warns; `budgets[]` blocking refuses a new run at admission and parks an admitted run's later host-dispatched stages; stage `budget` blocking cancels the run |
| `concurrency.group` | `^[a-z0-9][a-z0-9._-]{0,62}$` | repository-scoped, added to the default set; absent = the host implement group `local-implement:<host>`; naming one on an `implement` stage leaves `local-implement:<host>` at limit 1 (no in-spec remedy, ADR-094 A2 item 6) |
| `concurrency.limit` | integer 1–64 (default `1`) | the admitting stage's limit governs |
| `concurrency.groups` | 1–8 entries `{group, scope, limit}` | mutually exclusive with `group`/`limit`; all-or-nothing; added to the default set; host `verify` and `capacity` reserved |
| `concurrency.groups[].scope` | `host` \| `repository` | required; host groups are shared by every repository on the host |
| `concurrency.groups[].limit` | integer 1–64 (default `1`) | `repository` entries only; refused on a `host` entry |
| `budgets[].period` | `weekly` \| `monthly` | calendar reset cadence |
| `budgets[].warn_at` | fraction `[0,1]` | early advisory threshold |
| `decomposition.max_parallel` | integer `>= 0` | `0` = unlimited |
| `on_ci_failure.max_retries` | integer `0..5` (default `1`) | `0` disables auto-retry |
| Gate `type` | `approval` \| `check` | closed set |
| `approvals.count` | integer `>= 1` | required |
| `approvals.not` items | `author` \| `agent` | forge-neutral relationship classes |
| `approvals.min_permission` | `read` \| `triage` \| `write` \| `maintain` \| `admin` | `x-intended-required` |
| `approvals.member_of` | non-empty string | one forge-neutral group; `x-intended-required` |
| `approvals.members` | array of subject strings | `github:<login>` / `gitlab:<login>`, or a plain login qualified with the run's forge; not `@`-prefixed handles; exact-match allow-list, empty = no restriction |
| `gates[].sla` | string | D-category gate timeout |
| `test_conventions[].match` | non-empty doublestar glob | `**` crosses `/` |
| `test_conventions[].candidates` | array of non-empty templates, min 1 | `{dir}` / `{name}` / `{ext}` / `{relpath}` |
| `review_conventions` keys | `^[a-z][a-z0-9_]*$` | snake_case convention names; at least one entry when present |
| `review_conventions.<name>.path` | canonical repo-relative path | no absolute / backslash / empty / `.` / `..` segment / control character |
| `review_conventions.<name>.severity_cap` | `low` \| `medium` | absent = uncapped; `high` is not declarable |
| `review_conventions.<name>.required` | `true` \| `false` (default `true`) | `true` fails the review on a document missing at the admission commit; `false` skips it with `optional_document_missing` (#2244) |
| `reviewers.conventions` items | `^[a-z][a-z0-9_]*$`, unique, min 1 | each names a declared `review_conventions` entry; `plan` / `implement` stages only |
| `reviewer_personas` keys | `^[a-z][a-z0-9_]*$` | snake_case persona names; at least one entry when present |
| `reviewer_personas.<name>.agent` | a `reviewers.agents[]` entry (`$defs/agent_reviewer`) | the persona's model configuration; `provider` required |
| `reviewer_personas.<name>.remit.path` | canonical repo-relative path | the review-conventions path rule |
| `reviewer_personas.<name>.remit.severity_cap` | `low` \| `medium` | absent = uncapped; grammar only until E55.10 (#3755) |
| `reviewer_personas.<name>.decision_record.index` | canonical repo-relative path | the review-conventions path rule; `decision_record` is optional and closed over `index` (E78.5 / #3756) |
| `reviewers.personas` items | `^[a-z][a-z0-9_]*$`, unique, min 1 | each names a declared `reviewer_personas` entry; `plan` / `implement` stages with an agent reviewer only |
| `escalations[].require.reviewers` items | `^[a-z][a-z0-9_]*$`, unique, min 1 | each names a declared `reviewer_personas` entry; the workflow needs an agent-reviewing `plan` / `implement` stage |

## Validation rules beyond the schema

The schema enforces structure. Layers above it enforce what JSON Schema cannot express cleanly:

- Every `inputs[].from_stage` references an existing, **earlier** stage `id` in the same workflow — evaluated against the resolved document, so a base-only stage is a legal referent.
- Within a workflow, stage `id`s are unique. A duplicate is rejected in the reuse resolver, before the keyed `stages` merge could swallow it.
- A stage producing `plan` declares `schema: standard_v1`.
- A `deploy` stage uses `executor.delegate`; no other stage type may.
- The `deployment` artifact and the three pre-flight constraint kinds are deploy-only; the `acceptance` artifact and the `egress` block are acceptance-only.
- A stage's `target` is acceptance-only, declares exactly one of `provisioner` and `provision`, its `provisioner` may not end in `_teardown` or `_ready`, and every acceptance stage of a workflow declares the same `target`, `stage_environment` and the whole `provision` block included. A `target.provision` block has a non-empty `argv` of non-empty strings, an optional non-empty `teardown_argv` of the same shape, budgets of 1–86400 seconds and at most 4096 bytes of argv in total, and its stage resolves exactly one egress target host. A `target.stage_environment: true` stage does not name `none`, resolves exactly one egress target host `localhost:<port>` or `127.0.0.1:<port>`, and declares no `{group: preview-target, scope: host}` entry (see [Acceptance target](#acceptance-target-target)).
- A stage's `replay` is acceptance-only. The count must fit an integer and the positive total time must fit a Go duration (see [Acceptance replay](#acceptance-replay-replay)).
- A post-hoc diff constraint requires the `pull_request` artifact; `diff_coverage` and `agent_instruction_paths` additionally require stage type `implement`, and each `agent_instruction_paths.writable` entry must be a canonical, `..`-free agent-instruction path (see [`agent_instruction_paths`](#agent_instruction_paths)).
- A `deployment` **input** is valid only on an `acceptance` stage, its `from_stage` must name a `deploy` stage whose `allowed_environments` does not include `production`, and the consuming stage must declare an egress allowance (see [Post-deploy acceptance](#post-deploy-acceptance-acceptance-after-deploy)).
- `mode: auto` requires that class's own `when`; `min_severity` is `fixup`-only; an extension class may not be `auto`; a non-delegable backlog-grooming class (`ordering`, `dedup`, `scoping`, `milestone`) may not be `auto`.
- An `agent_version` range parses as a comparator list.
- `extends` names a defined workflow and forms no cycle.
- A workflow's `schedule` requires `applies_to.trigger` to list `scheduled`, a well-formed numeric five-field `cron` that can fire on some calendar date, and a known IANA `timezone` (see [Workflow schedule](#workflow-schedule-schedule)).
- Every `escalations` entry actually **raises** something (see [Escalations](#escalations)): `count` and `min_permission` must exceed the workflow's least-restrictive baseline, `member_of` may not name a group every approval gate already requires, `require.approvals` needs an approval gate to raise, `max_autonomy` may not leave the resolved matrix identical, and `require.reviewers` must name declared personas, have an agent-reviewing `plan` / `implement` stage to join, and not name a persona every such stage already attaches. A `match.paths` criterion is additionally refused on a workflow that declares no plan stage (E53.16 / #2382), for the same reason `applies_to.paths` is — there is no `scope.files` producer for it to match against, so the escalation could never fire. `fishhawk validate` mirrors all of these except the `max_autonomy` no-op check, which needs the autonomy resolver the CLI deliberately does not carry.
- Every `review_conventions` entry's `path` is a canonical repo-relative path, and its `applies_to` is a well-formed predicate declaring no `change_kind`. A stage's `reviewers.conventions` is valid only on a `plan` or `implement` stage, names only declared entries, and requires at least one agent reviewer; every declared entry is selected by at least one stage of the resolved document (see [Review conventions](#review-conventions)).
- Every `reviewer_personas` entry's `remit.path` — and its `decision_record.index`, when declared — is a canonical repo-relative path and its `agent.agent_version` (when present) a well-formed range. A stage's `reviewers.personas` is valid only on a `plan` or `implement` stage, names only declared personas, and requires at least one agent reviewer; every declared persona is attached by at least one stage of the resolved document or required by at least one escalation's `require.reviewers` (see [Reviewer personas](#reviewer-personas)).
- `merge_method` carries **no** rule here: the schema's closed enum is the whole check. Whether a forge can apply the declared method is decided at merge time, per run, never at admission (see [Merge method](#merge-method-merge_method)).
- After schema validation the backend and CLI reject an unrepresentable or out-of-range `forge_checks.wait` at `/forge_checks/wait` before the semantic sweeps. Declaration eligibility does not gate admission.
- `verdict_transfer` carries **no** rule here, deliberately: an empty, incomplete or malformed declaration still validates, and the merge-candidate classifier refuses transfer for it instead (see [Verdict transfer](#verdict-transfer-verdict_transfer)), so a bad declaration never blocks a repository's unrelated runs.

`fishhawk validate` (the CLI) validates in two tiers. It reports schema errors, the removed-form messages, the reuse-resolution rejections, the `forge_checks.wait` bounds, the workflow/stage semantic sweeps (agent_version, reviewers.authority, applies_to, schedule, escalations, review_conventions, reviewer_personas, the acceptance `target` and `replay` rules), and — since E52.13 / #2323 — **stage-reference resolution**: duplicate stage ids, the `needs:` shorthand, and `inputs[].from_stage` referent/ordering, reported at the identical paths the backend uses. What remains backend-only is the stage-BINDING class: the ADR-038 type/executor/constraint bindings, the plan `schema: standard_v1` rule, the produces-artifact bindings (deployment / acceptance / grooming_report / upkeep_report / comms_report and the E52.7 post-hoc-constraint↔pull_request rule), the `agent_instruction_paths` implement-only and `writable`-entry rules (E80.12 / #3942), the post-deploy acceptance `deployment`-input bindings (E35.1 / #1598), and the `max_autonomy` no-op check that needs the autonomy resolver the CLI deliberately does not carry — these surface server-side at run creation.

## Version routing

The backend (`backend/internal/spec`) and the CLI (`cli/internal/spec`) compile the workflow-v0, workflow-v1 and workflow-v2 schemas at init and dispatch a spec to one of them by its `version` **major** component:

- `version: "0.x"` → `workflow-v0.schema.json`
- `version: "1.x"` → `workflow-v1.schema.json`
- `version: "2"` → `workflow-v2.schema.json` (a dotted `"2.0"` routes here by major but the collapsed enum rejects it)
- a missing / non-string / unparseable `version` falls through to the v0 schema, which then emits the existing required-version error, so a malformed version never silently passes
- a well-formed but unrecognized major (`>= 3`) **fails closed** with an error naming the supported majors (`0, 1, 2`)

`/healthz` advertises the `workflow-v0`, `workflow-v1` and `workflow-v2` embedded-schema hashes so a component can detect drift in any of them.

## v0 and v1: deprecation posture

**v0 and v1 are frozen, not removed, and no removal is planned.**

- Both schemas stay embedded, compiled, routed and validated **forever**. `TestFrozenMajorsV0AndV1AreImmutable` pins each one by content digest, so an edit to a shipped major fails a test rather than only a convention.
- Every audit-log run and every already-committed spec keeps working with **no action**. Old runs stay readable — that is the whole point of carrying every major forever.
- A **new** spec on v0 or v1 is still **accepted**. Nothing rejects a `0.x` or `1.x` document.
- A new spec on v0 or v1 is nonetheless **discouraged**. `fishhawk init` emits v2 presets; the reuse, legibility and autonomy work exists only at v2; and `fishhawk migrate-spec` translates an existing v1 document, printing an approval-eligibility report rather than rewriting blind. See [`workflow-migration.md`](workflow-migration.md).
- No removal date is set, and none is planned.

## Path predicate

`$defs/predicate` is one declarative match rule over a change — the SINGLE matcher that a workflow's [`applies_to`](#workflow-routing-applies_to) routing (E53.3 / #2226), `escalations` (E53.4 / #2227) and the review-conventions of ADR-068 (#2211) each `$ref` rather than each growing a subtly different matcher. All three consumers are now wired: `applies_to` was the first, then `escalations.match`, then a [`review_conventions`](#review-conventions) entry's `applies_to` (E55.2 / #2243). The definition is deliberately left **unchanged by its consumers**: a consumer needing a narrower grammar refuses the criterion at its own declaration site — as `applies_to` does for `change_kind` — rather than editing the shared shape out from under the others.

A predicate carries four optional criteria, each a non-empty list:

- `paths` — doublestar globs matched against the change's paths, with `**` crossing `/`. Repo-relative and slash-separated, matched with the same `doublestar.Match` call the plan-gate test sweep already makes.
- `labels` — issue/PR label names.
- `change_kind` — change-kind tokens.
- `trigger` — the run shapes this predicate accepts: `diff` (a code-diff run), `scheduled` and `on_demand`. The last two are the **non-diff** forms: ADR-067 decoupled stage types from "produces a diff", so a scheduled backlog groomer (ADR-065) or an on-demand incident intake (ADR-053) must be routable by the same mechanism as a diff run. A change carrying no trigger normalizes to `diff`, so an existing diff-shaped caller need not set it.

**Match semantics are AND across criteria types, OR within a list.** Every *declared* criteria type must be satisfied (the AND); a type is satisfied when *any one* of its entries matches (the OR). An *undeclared* type does not constrain the match.

| A predicate declaring… | matches a change when… |
|---|---|
| `paths` only | any change path matches any glob |
| `paths` and `labels` | a path matches **and** a label matches (both types) |
| `labels: [a, b]` | the change carries `a` **or** `b` (either entry) |
| `trigger: [scheduled]` and nothing else | the change's trigger is `scheduled` (a no-path change matches) |
| `paths` (against a `scheduled`, no-path change) | never — the paths type is declared and unsatisfiable against zero paths |

**An empty predicate — no criterion at all — is a validation error, never match-all.** It is rejected both at the schema layer (`minProperties: 1`) and by the Go validator, so "match everything" can never be written by accident. Path handling is binary-safe and fail-closed: the matcher decodes git's C-quoted path form and reports an undecodable path by name rather than leaving it silently unmatched.

## Control surface: what is enforced, and where

The control-surface fields (`reviewers.authority`, `applies_to`, `escalations`, `permissions`, `review_conventions`, `reviewer_personas`, `verdict_transfer`, `forge_checks`) do **not** share one enforcement status, and reading them as if they did — "declared, therefore guaranteed", or the tidier and equally false "everything here is unenforced" — misstates what the product actually holds. This table is the consolidated per-control account. It states nothing the sections above do not; it keeps the honest split in one place so no reader has to reassemble it. A "declared" control is validated, audited and surfaced, but it is not a guarantee until a seam reads it. The same split, in the same words, governs this repository's own governance in [`docs/METHODOLOGY.md`](../METHODOLOGY.md); the two are written to be read against each other.

| Control | What it constrains | Enforcement status |
|---|---|---|
| `reviewers.authority` | Whether a stage's agent reviewers gate advancement or merely advise (ADR-027). | **Enforced.** A declared `authority` wins over the count-derived reading at the review gate; the resolved mode and its provenance surface as `review_authority[]`. See [Authority](#authority). |
| `applies_to.labels`, `applies_to.trigger` | Which changes a workflow may be used for, by issue label and run shape. | **Enforced at run admission** — `POST /v0/runs` **and** the webhook dispatch path — through one shared evaluation core, fail-closed. See [Workflow routing](#workflow-routing-applies_to). |
| `applies_to.paths` | Confines a workflow's change set to declared globs. | **Enforced at the plan gate** against the `scope.files` union, universally quantified. **Refused at validation on a workflow that declares no plan stage** — there is no `scope.files` producer for it to check, so it could never be evaluated (E53.15 / #2377). |
| `escalations` | Raises the approval count, membership conjunction, minimum permission, or autonomy ceiling for a change matching a predicate, or attaches a reviewer persona to its review (`require.reviewers`). | **Enforced where declared**, at the approval gate and in delegation resolution, and — for `require.reviewers` — at the plan- and implement-review loops; a workflow declaring none short-circuits before any extra read. A `match.paths` criterion is **refused at validation on a workflow that declares no plan stage** — no `scope.files` producer, so it could never fire (E53.16 / #2382). The *mechanism* is shipped and tested; whether it holds on any given path depends on a declaration existing there. See [Escalations](#escalations). |
| `review_conventions` / `reviewers.conventions` | Which repo-declared convention documents a plan or implement stage's agent reviewers are handed, how severely a finding resting on one may be weighed (`severity_cap`), and whether a missing document fails the review (`required`). | **Enforced at the review loop** (E55.3 / #2244): selected conventions are resolved at the run's admission commit and rendered into the review prompt; `severity_cap` is clamped server-side at verdict ingest; a missing required document fails the review closed; an implement diff editing a declared conventions file draws exactly one `conventions_file_modified` concern per round (server-added when no reviewer raised it and none is already open, waived or deferred); a `conventions_override_attempt` concern cannot be routed to a fix-up. Whether a model reports rather than follows an override is **not** enforced — a quality aid under a protected declaration. See [Runtime semantics](#runtime-semantics-e553--2244). |
| `reviewer_personas` / `reviewers.personas` | Which named personas (a model configuration plus a remit document) review a plan or implement stage as extra reviewer invocations with their own prompts. | **Enforced at the review loop** for attachment and remit injection: each attached persona runs with the stage's authority and counts toward the round, and an unresolvable remit fails closed for that persona only (`persona_remit_unavailable`) — except that, under gating authority, an escalation-attached persona that cannot run fails the reviewed stage with a named `escalation_persona_unavailable` reason (#3913). A persona an escalation's `require.reviewers` names attaches only to a review whose paths match it (E55.9 / #3754). A persona's `decision_record` injects the index and the records whose `applies_to` matches the change, base-pinned and within the injection cap, into that persona's prompt only; an unreadable index or record fails closed for that persona only (E78.5 / #3756). `remit.severity_cap` is **validated only** until E55.10 (#3755). See [Reviewer personas](#reviewer-personas). |
| `forge_checks` | Declared checks for a merge candidate after a clean base advance. | Declaration only. No server path acts on it, including in enforce mode. |
| `verdict_transfer` | Whether a merge candidate may keep its verify verdict across a base advance (ADR-124). | **Read from the run's admission spec at the merge-candidate transfer decision**, never at admission: every undecidable case refuses transfer and the pass runs. The daemon's transfer mode decides whether a decision is recorded only (`shadow`, the default) or acted on (`enforce`), and enforce acts only for a declaration naming `completeness_check`. |
| `permissions.network` | The egress host(s) a stage's agent may reach. | **Enforced on an agent-executor `acceptance` stage**, where it normalizes into `egress` and the runner's default-deny proxy applies it — the pre-existing ADR-050 control. On **every other stage** it is a declaration only, until E51 (#2133). The run-status per-entry `enforced` flag encodes exactly this split. |
| `permissions.write` | The paths a stage's agent is expected to write. | Declared, audited (`stage_permissions_declared`) and surfaced (`permissions[]`), but **not enforced anywhere**, until E51 (#2133). |
| `permissions.shell` | The stage's shell posture (`none` / `restricted` / `unrestricted`). | Declared, audited and surfaced, but **not enforced anywhere**, until E51 (#2133). |
| The **charter** requirement on a grooming workflow | A workflow producing the `grooming_report` artifact may not start in a repo whose work-management conventions declare no `charter:` block — a grooming run ranks the backlog against the charter's rubric, and there is no unanchored-grooming mode (ADR-065). | **Enforced at run admission ONLY** — on every run-minting seam (`POST /v0/runs` and the campaign item-run start), pre-insert, fail-closed (an unreadable conventions file refuses too), with a `run_rejected_missing_charter` audit entry. It is **NOT** enforced by `fishhawk validate` or by any other static check: the CLI parses no work-management conventions today, so static enforcement would mean giving the validator a conventions loader it has no other reason to have. Read this precisely — such a workflow **validates**, and then **fails to start**. The discriminator is structural (the produced artifact), never the workflow name and never a `kind:` field. See [Backlog-grooming action classes](#backlog-grooming-action-classes) and `backend/internal/server/charter_gate.go`. |

The `permissions.network` row is the one place the "everything under `permissions:` is unenforced" shorthand is false, and getting it wrong under-claims a real control as badly as the tidy version over-claims the others: on an acceptance stage the network declaration is enforced today, because `permissions.network` is a spelling of `egress` and lands on the one enforced path. `permissions.write` and `permissions.shell` have no reader yet, and `escalations` holds only where an author has declared it.

## Appendix: what changed from v0/v1

Historical record. This appendix documents how v2 came to differ from v1 and what each E52 child licensed; it is **not** the reference — every member v2 declares is documented above.

> **v2 *began* as a structural copy of v1 (ADR-067 / #2213; the ADR-046 major-copy precedent) and the E52 children diverged it.** At the copy, every `$defs` entry and every non-`version` property was **validation-identical** to [`workflow-v1.schema.json`](workflow-v1.schema.json) — same keys, types, enums, `required` lists, `additionalProperties` settings, and `oneOf`/`anyOf`/`allOf` branches — with only the description strings, `$id`, `title`, and the `version` property differing. The invariant was **structural/validation equivalence, not byte identity**. That copy-fidelity check is now **retired** (#2320, settled): it existed to catch an accidental drop *during the copy*, and with v2 deliberately edited by the E52 children it had become a changelog of intended divergences rather than an invariant. The per-child sections below are the record. v0 and v1, by contrast, are **frozen** majors and are pinned by content digest in `backend/internal/spec` (`TestFrozenMajorsV0AndV1AreImmutable`).

### Summary of the divergences

- **The version enum collapsed to the single token `"2"`.** v0 carried an additive `0.3…0.7` chain and v1 a `1.0…1.6` chain; v2 has no minor chain.
- **Field acceptance is by schema declaration (ADR-067 scope item 4).** The inherited minor-gating prose (`Requires version 0.N+`, `accepted at every advertised version`) was rewritten to field-presence language throughout the v2 descriptions.
- **The bare `reviewer_reject` page-event token was removed (E52.3 / #2215).**
- **The `reviewers.agent` integer count was removed (E52.3 / #2215).**
- **The legacy `approvers` allow-list and the top-level `roles` map were removed (E52.2 / #2214):** the forge-neutral `approvals` block became the sole approval predicate.
- **Three surfaces were reshaped for legibility (E52.6 / #2218):** `constraints` became an object, `drive` became `auto_advance`, and `needs:` was added as shorthand for artifact wiring.
- **Stage-budget units were unified (E52.5 / #2217):** the runtime cap `max_runtime_minutes` became the Go-duration `max_runtime`, and `limit_usd` was added as the primary cost lever with `max_tokens` demoted to optional secondary.
- **The `operator_agent` delegation block was replaced by the unified autonomy grammar (ADR-066 / E52.10 / #2222):** an `actions` matrix of action classes at `mode: report | gated | auto`, plus an `autonomy: low | medium | high` tier shorthand.
- **Post-hoc diff constraints were re-bound to the produced artifact (E52.7 / #2219)** rather than to the stage type name.
- **Same-document reuse was added (E52.4 / #2216):** file- and workflow-level `defaults`, and workflow `extends`.

### Removed from v1

v2 dropped five back-compat duplicate surfaces. Four had an explicit successor already shipped in v0/v1, so the removal deleted a second way to say the same thing rather than a capability; the fifth (`operator_agent`) was replaced by a grammar that says strictly more. **v0 and v1 are unchanged** — the old forms remain valid there, and the shared Go types still carry them, so an existing spec keeps working until it is migrated (migration codemod: `fishhawk migrate-spec`, E52.8 / #2220 — see [`workflow-migration.md`](workflow-migration.md)).

| Removed in v2 | Replacement | Why |
|---|---|---|
| `operator_agent.must_page_human: [reviewer_reject]` | `gating_reviewer_reject` (and its sibling `advisory_reviewer_reject`) | The bare token was the pre-#1378 form and always resolved to the *gating* sense. The two explicit classes state the review authority at the declaration site instead of leaving it to be resolved. |
| `reviewers.agent: <N>` | `reviewers.agents: [{provider, model?}, …]` | The heterogeneous list (#955) already superseded the bare count — the effective agent count is `len(agents)`. Keeping both left two inputs feeding one ADR-027 authority decision. |
| gate `approvers: {any_of \| all_of: [role, …]}` (E52.2 / #2214) | gate `approvals: {count, members \| member_of \| min_permission}` | The forge-neutral `approvals` block (ADR-055 / #1707) already superseded the GitHub-handle role allow-list. Keeping both left two mutually-exclusive predicates on one gate. The translation is **not mechanical** — `min_permission` / `member_of` have no source in the old form — so it belongs to the codemod, which emits a before/after approval-eligibility diff rather than rewriting blind. |
| top-level `roles: {name: {members: […]}}` (E52.2 / #2214) | `approvals.member_of` / `approvals.members` | The `roles` map existed only to be named by `approvers`; with `approvers` gone it has nothing left to reference. Forge-neutral membership moved onto the gate's `approvals` block. |
| `operator_agent: {may_*, route_fixup_min_severity, must_page_human, model_policy}` (E52.10 / #2222) | `actions: {<class>: {mode, when}}` + the `autonomy: low \| medium \| high` shorthand | Five boolean-ish `may_*` knobs could say only *delegated* or *not*, with no way to express "propose it and let me decide", no name for the thing being delegated, and no shorthand for the three tiers every workflow actually picks from. The matrix names each action class once and gives it a `mode`; the tier expands to a matrix. |

A v2 document using any of these forms is rejected with a message naming the replacement, not the generic enum / `additional properties` message: the backend (`backend/internal/spec/v2removed.go`) and the CLI (`cli/internal/spec/validate.go`) each sweep the raw document for a routed major `>= 2` *before* schema validation. The sweep matches by **key name at any depth** — deliberately over-triggering rather than risk missing a legacy form — so in an already-invalid document the legacy-form message may precede a structural error.

For the two-form v0/v1 approval grammar (the legacy `approvers` allow-list alongside `approvals`, mutually exclusive), see [`workflow-v1.md`](workflow-v1.md) — that page is unchanged, as v1 is frozen and still accepts both forms.

### Reshaped from v1

Three surfaces changed SHAPE in v2 (E52.6 / #2218). None changed what it MEANS: each is rewritten at parse time into the representation v0/v1 already use, so no consumer, no Go type, no DB column and no API field changed. **v0 and v1 are unchanged** — the old spellings remain valid there.

| Surface | v0 / v1 | v2 |
|---|---|---|
| `constraints` | a **list** of objects, each pinned to exactly one kind (`maxProperties: 1`) | **one object** keyed by kind (`maxProperties` dropped; `minProperties: 1` stays) |
| auto-advance | `drive: true` | `auto_advance: true` |
| artifact wiring | `inputs: [{artifact: plan, from_stage: plan}]` | `needs: [plan]` (longhand still valid) |

```yaml
# v0 / v1
constraints:
  - max_files_changed: 45
  - forbidden_paths: ["infra/**"]

# v2
constraints:
  max_files_changed: 45
  forbidden_paths: ["infra/**"]
```

A v2 document using the list form is rejected with a message showing the object form, not the generic array/object type error; a v2 document using `drive:` is rejected with a message naming `auto_advance`. The `drive` rename is a **pure rename of the spec surface** — the parser rewrites `auto_advance` to the `drive` key before the typed decode, so `spec.Workflow.Drive`, the `runs.drive` column, the per-run `POST /v0/runs` override and every read site see the identical value.

#### Why no constraint consumer changed

The obvious move — collapse the v0/v1 **list** into one canonical object with a merge rule — was **rejected**, and this is the design decision the slice turned on.

Five consumers read `[]spec.Constraint`, and they fold a duplicate-kind document **differently**: `mergeConstraints` concatenates slice kinds and takes min-wins on `max_files_changed` / max-wins on `diff_coverage`; `flattenPathConstraints` concatenates and takes min-wins; `resolveDiffCoverageConfig` takes max-wins; the deploy pre-flight gate in `approvals.go` **assigns** inside its loop, so **last wins**; and `deployEnvironmentForRun` returns the **first** non-empty entry. On one document — `[{allowed_environments: [staging]}, {allowed_environments: [prod]}]` — the two deploy sites already disagree with **each other** today: the gate permits only `prod`, the deploy record reports `staging`. A canonical merge rule cannot preserve three mutually inconsistent folds, and concatenation specifically would have **silently loosened** that governance gate by also permitting `staging`.

So the rewrite runs in the other direction, which is **exact** rather than approximate: an object's keys are unique, so it denotes exactly **one** `Constraint`, and the parser normalizes a v2 object into a **one-element list** — the single-entry case all five folds agree on. v0/v1 documents keep their list representation and are never re-resolved. The divergences are preserved by not being touched, and v2 cannot express the duplicate-kind document that makes them differ.

A consequence worth stating: because a v2 object is one `Constraint`, a binding violation is reported at `/constraints/<kind>` rather than at a list index that names nothing the author wrote. Below major 2 the `/constraints/<index>` form is unchanged.

### Units

The per-stage `budget` spells its units the way the rest of v2 does (E52.5 / #2217): one duration form throughout, and cost in USD.

| v0 / v1 | v2 |
|---|---|
| `max_runtime_minutes: 15` (bare integer minutes) | `max_runtime: 15m` (Go duration string) |
| `max_tokens` the primary lever; no stage-level USD ceiling | `limit_usd` the **primary** cost lever; `max_tokens` an **optional secondary** lever |

Because minutes was a lossless integer, `15` becomes `15m`; unlike the integer form, `max_runtime` can express sub-minute caps such as `90s`. **v0 and v1 are unchanged** — both keep the `max_runtime_minutes` spelling and reject the v2 forms (each major's `$defs/budget` is `additionalProperties: false`). A v2 document using `max_runtime_minutes` is rejected with a message naming `max_runtime` and showing the equivalence (`max_runtime_minutes: 15` → `max_runtime: 15m`).

`enforcement` semantics were unchanged by that slice: it unified the *grammar* only. Stage-budget enforcement is tracked on **#2328**.

### Post-hoc constraint binding (E52.7 / #2219)

**v0 and v1 are unchanged** — there the post-hoc binding stays type-keyed (a post-hoc constraint is valid on any non-deploy stage). This is not an oversight: v0/v1 documents legitimately declare these constraints on an `implement` stage with no `produces` list at all, and applying the artifact-keyed rule below major 2 would newly reject valid specs. The generalization is licensed only from v2 forward.

## See also

- [Control surface: what is enforced, and where](#control-surface-what-is-enforced-and-where) — the consolidated per-control enforcement account, read against `docs/METHODOLOGY.md`.
- [`README.md`](README.md) — the versioning + coexistence policy across the three majors.
- [`workflow-migration.md`](workflow-migration.md) — `fishhawk migrate-spec`, the v1 → v2 codemod and its approval-eligibility report.
- [`workflow-preset.md`](workflow-preset.md) — the three shipped presets `fishhawk init` writes.
- [`plan-standard-v1.md`](plan-standard-v1.md) — the plan artifact a `plan` stage produces.
- [`workflow-v1.md`](workflow-v1.md), [`workflow-v0.md`](workflow-v0.md) — the frozen earlier majors, for reading an unmigrated spec.
- `docs/ARCHITECTURE.md` §4 — workflow run lifecycle; §10 — where the grammar, reuse, shape and binding code lives.
- [`docs/ARCHITECTURE.md` §8.1](../ARCHITECTURE.md#81-approval-identity) — approval identity: the IdentityProvider seam and the `predicate_snapshot` lifecycle.
