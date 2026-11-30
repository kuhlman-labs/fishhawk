# Plan artifact `standard_v1`

The output of every `type: plan` stage. Validated by the runner (E5.4 / #31) before a stage is considered successful, persisted into the audit log as the canonical record of agent intent, and rendered as a comment on the originating GitHub issue.

The canonical schema is [`plan-standard-v1.schema.json`](plan-standard-v1.schema.json). An example plan that validates lives at [`examples/plan-standard-v1-example.json`](examples/plan-standard-v1-example.json).

> **Frozen at Day 21** of the v0 build. Old plans in the audit log remain readable forever — never break this schema in place. Future versions land as `standard_v2` etc., and the plan validator (E1.5 / #20) keeps every version readable.

### Schema evolution policy

`standard_v1.x` is **additive-only**. New fields must be optional; the existing required-field set is frozen. Clients that validate against `standard_v1` must tolerate unknown fields (they are collected as annotations per JSON Schema Draft 2020-12 §10.3 and must not cause validation failure).

**Required-field promotion** requires a major version bump (`standard_v2`). During the deprecation window, the plan validator accepts both `standard_v1` and `standard_v2` artifacts and routes each to its respective schema. The backend advertises which versions it can validate via the `/healthz` schema-versions endpoint (once #466 lands).

**`x-intended-required` annotation** — a non-standard JSON Schema keyword used to signal that a field is currently optional but is a candidate for required promotion in the next major version. Example:

```json
"some_field": {
  "type": "string",
  "x-intended-required": true
}
```

This annotation does not affect validation (see §10.3). It is a contract signal for schema authors: the soak period during which the field is optional must be declared in the introducing PR body before the required promotion is merged.

**`x-coerce-principal` / `x-coerce-defaults` annotations** — non-standard JSON Schema keywords on `$defs` entries that opt a definition into server-side coercion. When a bare string appears where the schema expects an object, `TryCoerce` uses these annotations to reconstruct the object automatically:

- `x-coerce-principal` (string): the property name that receives the bare string value.
- `x-coerce-defaults` (object): default values for all other required properties. The sentinel `"<<runtime:now>>"` on any string value is replaced with the upload timestamp at runtime.

Example — adding coercion to a new `$defs` entry:

```json
"my-object": {
  "type": "object",
  "required": ["name", "kind"],
  "x-coerce-principal": "name",
  "x-coerce-defaults": {"kind": "default"},
  "properties": { ... }
}
```

Any property whose `$ref` (or array `items.$ref`) points to an annotated `$defs` entry is automatically registered at package init — no code change to `TryCoerce` is required. Both `x-coerce-principal` and `x-coerce-defaults` are collected as annotations per JSON Schema Draft 2020-12 §10.3 and do not affect validation.

**Removals** follow a longer deprecation window — duration TBD. No fields have been removed from `standard_v1`.

## Top-level shape

```json
{
  "plan_version": "standard_v1",

  "ticket_reference": { "type": "...", "url": "...", "id": "..." },
  "generated_by":     { "agent": "...", "model": "...", "timestamp": "..." },

  "summary":      "...",
  "scope":        { "files": [...], "estimated_lines_changed": 0 },
  "approach":     [ { "step": 1, "description": "..." }, ... ],
  "verification": { "test_strategy": "...", "rollback_plan": "..." },

  "predicted_runtime_minutes":    20,
  "predicted_runtime_confidence": "medium",

  "risks_and_assumptions": ["..."],
  "decomposition": { "rationale": "...", "sub_plans": [...] },
  "model_recommendation": { "implement_model": "...", "rationale": "...", "complexity_assessed": "low|medium|high" },
  "surface_sweep_exemptions": [ { "pattern": "...", "sibling": "...", "reason": "..." } ],
  "scope_removals": [ { "path": "...", "reason": "..." } ],
  "over_cap": false,
  "split_proposal": { "rationale": "...", "phases": [ { "title": "...", "scope": { "files": [...] }, "depends_on": [] }, ... ] },
  "irreducible": { "rationale": "...", "atomicity_basis": "..." },
  "new_architectural_decision": { "rationale": "...", "related_adrs": ["..."], "decision_summary": "..." },
  "delivery": "full|partial",
  "remaining_scope": "...",
  "counterfactuals": [ { "control_path": "...", "mutation": { "find": "...", "replace": "..." }, "tests": { "run": "...", "package": "..." }, "expect": "red" } ]
}
```

`plan_version` is required and pins the document to this schema. The validator routes versions to their respective schemas; an unknown version is a category-A failure.

## Required fields

### `ticket_reference`

```json
{
  "type": "github_issue",
  "url":  "https://github.com/kuhlman-labs/fishhawk/issues/1247",
  "id":   "kuhlman-labs/fishhawk#1247"
}
```

`type` is `github_issue` in v0 (closed set; v0.x adds Linear and Jira). `url` is the canonical web URL; `id` is a stable identifier suitable for indexing.

### `generated_by`

```json
{
  "agent":     "claude-code",
  "model":     "claude-opus-4-7",
  "version":   "build-abc123",
  "timestamp": "2026-04-30T14:22:11Z"
}
```

`agent` matches the workflow spec's `executor.agent`. `model` is the specific model. `timestamp` is RFC 3339, recorded at agent invocation. `version` is optional and used when the agent surfaces a build SHA.

### `summary`

A non-empty human-readable description. The plan-review UI renders this as the lead paragraph; the GitHub issue comment uses it as the headline. One to three sentences.

### `scope`

```json
{
  "files": [
    { "path": "backend/internal/api/audit_export.go", "operation": "create" },
    { "path": "backend/internal/api/router.go",        "operation": "modify" }
  ],
  "estimated_lines_changed": 250
}
```

`files` lists every file the agent intends to touch with one of `create | modify | delete`. The runner's post-hoc constraint check (E5.5 / #53) compares this list against the actual diff and against the stage's `forbidden_paths` / `allowed_paths` constraints.

`scope.files` is also read by the implement-review agent (ADR-027 impl 2/2) as a **flag-only drift signal**: when the implement-stage diff touches files outside `scope.files`, the review agent emits a `{category: "scope"}` concern naming the out-of-scope files — it does **not** auto-reject. Only an overall verdict of `reject` (a blocking plan/correctness problem) blocks stage advancement under gating authority; scope drift alone surfaces as a concern for the operator to weigh.

`estimated_lines_changed` is a reviewer cue, not enforced.

### `approach`

Ordered list of steps. Each step has a 1-indexed `step` number and a `description`. At least one step is required. Steps are how reviewers grok intent quickly; the runner does not consume them programmatically.

```json
[
  { "step": 1, "description": "Add /v0/audit/export endpoint with date-range filters" },
  { "step": 2, "description": "Stream JSON Lines from audit_entries with cursor-based pagination" },
  { "step": 3, "description": "Add an integration test that seeds 1000 entries and asserts ordering" }
]
```

### `verification`

```json
{
  "test_strategy": "Integration test: seed 1000 audit entries across 3 dates, exercise --from/--to filters, assert pagination cursor is stable.",
  "rollback_plan": "Revert the PR. Endpoint is additive and reads existing tables; no data migration to roll back."
}
```

Reviewers expect concrete tests, not "add tests." Rollback plans flag whether a change is purely additive or has data migration consequences.

`verification` also carries three optional, additive fields within `standard_v1` — `acceptance_criteria` and `out_of_scope` (ADR-049 #3, E31 wave 0), and `acceptance_surface` (E72.1 / #3325, documented below):

```json
{
  "test_strategy": "...",
  "rollback_plan": "...",
  "acceptance_criteria": [
    {
      "id": "bulk-export-paginates",
      "statement": "GET /v0/audit/export returns a stable cursor across pages.",
      "source": "explicit",
      "source_ref": "kuhlman-labs/fishhawk#1247"
    },
    {
      "id": "large-range-bounded",
      "statement": "A very large date range is bounded by a per-page row limit.",
      "source": "inferred",
      "rationale": "The ticket implies unbounded ranges are a risk; inferred to guard memory.",
      "blocking": false,
      "verify_hint": "Assert the response caps at the per-page limit for a 1-year range.",
      "preconditions": ["The audit table is seeded with > 1 page of entries."]
    }
  ],
  "out_of_scope": ["Streaming compression is not addressed by this change."]
}
```

#### `verification.acceptance_criteria`

Optional array. Each entry is a provenance-tagged acceptance criterion. The `id` is the **join key** threaded across plan → acceptance execution → evidence → triage → feedback, so it must be unique within a plan (enforced beyond the schema in `plan.semanticCheck`; a duplicate is a `*SemanticError`).

| Field | Required | Meaning |
|---|---|---|
| `id` | yes | Slug (`^[a-z0-9][a-z0-9-]*$`), unique within `acceptance_criteria`. The plan→execution→evidence→feedback join key. |
| `statement` | yes | What must hold for the change to be accepted. |
| `source` | yes | `explicit` (stated in the ticket/spec) or `inferred` (derived by the agent). |
| `source_ref` | no | Where an explicit criterion came from (issue anchor, spec section). |
| `rationale` | only when `source = inferred` | Why the agent inferred the criterion. A schema `if/then` conditional makes it required for inferred criteria (an inferred criterion without a rationale is a `*SchemaError`). |
| `blocking` | no | Whether failing the criterion blocks acceptance. **Defaults to `true`**; downstream consumers apply the default when omitted. |
| `verify_hint` | no | A hint to the acceptance executor on how to verify. |
| `preconditions` | no | Conditions that must hold before the criterion can be verified. |
| `skip_expected` | no | Marks a criterion the acceptance agent cannot validate against the localhost preview (its trigger needs an external event the default-deny egress sandbox cannot produce). Optional boolean; omitting it leaves the criterion drivable as usual. |
| `expectation_basis` | only when `skip_expected = true` | Cites where the criterion's expectation is actually validated — e.g. the integration/e2e test with a fake. A schema `if/then` conditional makes it required when `skip_expected` is `true` (a marked criterion without a basis is a `*SchemaError`). |

When **every** criterion in `acceptance_criteria` carries `skip_expected: true` with a non-empty `expectation_basis`, the orchestrator short-circuits acceptance dispatch straight to a **not-validated** verdict (basis `all-skip-with-basis`) with no runner spawn and no preview — there is nothing the sandboxed acceptance agent could observe. The verdict is `not_validated`, never `passed` (#2347): the stage verified ZERO criteria, so it is recorded as such and merge-eligible rather than certified. The payload also carries `criteria_live_validation`, the count of criteria marked `requires_live_validation`, so a skip with a tracked operator-validation walk is distinguishable from one skipped on any other basis. A legacy criterion that omits `skip_expected` entirely never triggers the required-`expectation_basis` conditional, so older plans validate and dispatch exactly as before.

**Plan-gate advisory `all_criteria_skip_expected` (#3026).** Because that whole-plan shape is decided at authoring time, the deterministic acceptance rule set flags it at the plan gate, where it can still be fixed: a plan declaring at least one criterion whose criteria are ALL `skip_expected`-with-basis draws one PLAN-LEVEL `all_criteria_skip_expected` finding (empty `criterion_id`) on the plan-review gate evidence, plus an `all_skip_short_circuit: true` headline on the `plan_acceptance_precheck` audit payload. The rule reuses the same predicate the orchestrator short-circuits on, so the gate advisory and the runtime behaviour agree by construction — including the whitespace-only-`expectation_basis` edge, where neither treats the plan as all-skip. Like `undecidable_criterion` (#2512) and `missing_live_validation_marker` (#2845) it is **ADVISORY and never refuses a plan**: a change may genuinely have no in-sandbox observable. It applies no cross-rule suppression — an all-skip plan naming a live target still draws its `missing_live_validation_marker` findings. **Suppressed under `acceptance_surface: none` (E72.1 / #3325):** the invariant is narrowed to "fires when the short-circuit WOULD run" — a plan declaring `none` has its acceptance stage omitted at plan approval, so the short-circuit never runs and the advisory about it is moot. The orchestrator predicate itself is unchanged: a stage that still exists (a child run, or a parent whose stage delete failed after the marker was recorded) short-circuits exactly as before.

**Plan-gate advisories `criterion_restates_test` and `no_observable_criterion` (E72.1 / #3325).** The acceptance agent verifies a criterion by OBSERVING one of five operator-observable surfaces on the localhost preview: an HTTP route/response/status code, an MCP tool result (`fishhawk_*` tool), a CLI exit code/stderr/stdout, a rendered prompt, or a persisted audit row. A criterion whose only evidence is an in-repository Go test RESTATES the plan's `test_strategy` — the implement-verify gate already proves it, and the acceptance agent cannot observe a Go test passing.

- `criterion_restates_test` — PER CRITERION. Fires when `verify_hint` (verify_hint ALONE — never the statement, never `expectation_basis`) names in-repository Go test evidence — a `_test.go` path, a bare `TestFoo` name, `go test`, `scripts/test`, a unit/table/table-driven/golden-file test, `pgtest`/`httptest` — and names NO observable surface. Single-token surface markers (`http`, `endpoint`, `response`, `cli`, `stderr`, `stdout`, `prompt`, `localhost`, `preview`, `healthz`, …) are matched on TOKENS, so `client` never counts as `cli`; multi-word/path markers (`GET /`, `/v0/`, `status code`, `tool result`, `fishhawk_`, `exit code`, `rendered prompt`, `audit row`, …) are matched as substrings. ONE named surface clears the finding however many tests the hint also cites. The test-only match is POLARITY-AWARE (E72.22 / #3559): a marker carried inside a NEGATED disclaimer — a negator within 4 tokens BEFORE the marker, as in "a rendered file in the checkout, not a Go test" — is the hint DENYING Go-test evidence, not asserting it, so it earns nothing; the window is measured BACKWARD only, so a negation AFTER the marker ("run `go test ./...`; the README is not stale") still fires. A THIRD suppressor sits beside the five-surface list (also #3559): a hint naming a concrete non-test RENDERED FILE the acceptance agent can open in the checkout (`.md`, `.mdx`, `.yaml`, `.yml`, `.json`, `.txt`, `.tmpl`) clears the finding — excluding a `testdata` path segment and a `*_test.*` basename, both of which are test evidence in a permitted extension, and excluding `.go` outright so a Go source or `_test.go` path never clears it. Read that honestly: it is a third, independently-named SUPPRESSOR, not a sixth observable surface — the five-surface contract in the finding text is unchanged. Exempt: a criterion declared `skip_expected`-with-basis or `requires_live_validation`. Residuals, stated honestly: an EMPTY `verify_hint` is never flagged (the rule fires on positive test-only evidence, not on absence); an author can clear it by naming a surface in prose — acceptable for an advisory rule; a hint that genuinely restates a test while citing a doc path ("the corpus documented in `docs/foo.md` is exercised by `TestBar`") now clears the finding, a deliberate false-negative trade against the false positive #3510 demonstrated; and the 4-token window is inherited from `livenessProximityWindow`, so a negation phrased further from its marker does not suppress. Refinement intake (`refinement.EvaluateDraftCriteria`) dispatches through the same evaluator but is structurally inert here because drafts carry no `verify_hint`.
- `no_observable_criterion` — PER PLAN, one finding with an empty `criterion_id`. Fires when the plan declares at least one criterion, does NOT declare `acceptance_surface: none`, is NOT the all-skip shape, and EVERY criterion is either a sanctioned declaration (`skip_expected`-with-basis / `requires_live_validation`) or drew `criterion_restates_test` — the acceptance stage would dispatch a runner with nothing it can observe. It is deliberately NOT emitted for an all-skip plan (that shape already draws `all_criteria_skip_expected`; two advisories saying the same thing is habituation) and NOT under `acceptance_surface: none` (the declaration IS the answer). These are the only two cross-rule suppressions the rule set applies.

**Plan-gate advisory `blocking_criterion_undecided` (E68.28 / #3057).** A BLOCKING acceptance criterion is a gate: something must be able to return pass or fail for it. `criterion_restates_test` above fires on POSITIVE test-only evidence in `verify_hint` and is deliberately SILENT on an empty hint, so the ABSENCE case — a blocking criterion naming no deciding test and no observable surface AT ALL — was unguarded by every rule in the set. This rule closes exactly that gap and nothing wider; it says nothing about the QUALITY of a non-empty hint, which the sibling rule owns.

- `blocking_criterion_undecided` — PER CRITERION. Fires when the criterion is effectively BLOCKING (`blocking` omitted or `true`) and its `verify_hint` is EMPTY or whitespace-only. What it reads: `verify_hint` ALONE — never the statement, never `expectation_basis`. Three exemptions. The first two are the SHARED exemption predicate `undecidable_criterion` uses rather than a re-spelled copy: a non-blocking criterion, and a criterion carrying a sanctioned declaration (`skip_expected: true` with a non-blank `expectation_basis`, or `requires_live_validation: true`) — so a skip-with-basis criterion carrying NO hint is exempt, the declaration itself being the answer. The third makes the rule INTAKE-INERT: a criterion with an EMPTY `source` is never flagged. `source` is a REQUIRED schema enum, so every criterion on a schema-valid plan carries one and the real gate is unaffected, while `refinement.EvaluateDraftCriteria`'s intake mapping deliberately leaves it empty — so the rule cannot fire on a draft, by construction, exactly the way the provenance rules are inert there. The three sanctioned remedies the finding names: name the deciding test or surface in `verify_hint`; downgrade to `blocking: false`; or mark `requires_live_validation: true` paired with `skip_expected: true` + an `expectation_basis`. ADVISORY — it never refuses a plan. Residuals, stated rather than glossed: (1) it is cleared by ANY non-empty `verify_hint`, however uninformative — the plan prompt's Deciding-test rule is the prevention and this rule is the reviewer's prompt to trace one; (2) it fires on a large fraction of legacy plans, whose criteria commonly carry no `verify_hint` — that is the intended signal rather than noise, since such a criterion genuinely names nothing that decides it. It does NOT fire on refinement-intake drafts: the `source` conjunct above makes it structurally inert there, an operator decision taken at implement time (a rule firing on 100% of drafts by construction is noise that teaches operators to ignore it, and it would have made the intake preview's checked-and-clean contract unreachable).

Both are **ADVISORY and never refuse a plan** (promotion to a refusal is deferred by the issue); the remedy each names is the same pair — give the criterion a `verify_hint` naming the surface the acceptance agent observes, or declare `verification.acceptance_surface: none`. The `plan_acceptance_precheck` audit payload carries the per-criterion findings, a `restates_test_count`, and an `acceptance_surface_none` headline, and the plan-review gate evidence renders both rules as de-escalated `ADVISORY` lines (the #3317 treatment) — those two surfaces are owned by `backend/internal/server` and `backend/internal/prompt`.

**Rendering to plan reviewers is a single de-escalated advisory, not a concern-forcing finding (#3317).** The finding above renders to the two plan reviewers as one `- ADVISORY all_criteria_skip_expected:` line carrying an explicit HANDLING instruction — acknowledge it in `free_form`; do not record it as a concern or let it drive a `reject`/`approve_with_concerns` verdict, unless a specific criterion in the plan could genuinely be driven against the localhost preview, in which case record exactly one concern naming that criterion — rather than the gate-evidence preamble's default "MUST be recorded as a high-severity concern" treatment every other finding gets. This is a rendering-only change: the `plan_acceptance_precheck` audit payload and its `all_skip_short_circuit` headline are byte-unchanged, and the merge-verdict path's "NOT a validated pass" warning (#2347) is untouched — a reviewer or approver reading either surface sees exactly what it saw before.

**Plan-gate advisory `criterion_requires_database` (E72.63 / #4095).** The acceptance network sandbox admits only the preview target's ports and Fishhawk's own endpoints, so a repository-local check that needs a database or a container daemon cannot run there: it fails `connect: operation not permitted` and the criterion lands `undecidable`, recorded under the `sandbox_denied_db` cause (`undecidable_causes` on `acceptance_outcome_recorded`). The committed-tree verify gate already runs every such test against a runner-provisioned Postgres, so the honest plan-time shapes are a criterion the preview decides, or a declared skip citing that gate.

- `criterion_requires_database` — PER CRITERION. What it reads: `verify_hint` ALONE — never the statement, never `expectation_basis` (a basis citing "the committed-tree verify gate runs the pgtest-backed `TestX`" is the remedy, not the defect). Markers, matched as lowercase substrings: `pgtest`, `testcontainers`, `_pg_test.go`, `FISHHAWK_TEST_PG_URL`, `db-backed`, `database-backed`, `postgres-backed`, `psql`, `docker run`, `docker exec`, `docker compose`. A bare `database` or `postgres` is deliberately not a marker: "the preview database returns the row" describes observable state, not a check the agent must run. Three suppressors, each pinned by its own test row: (1) the sanctioned declaration — `skip_expected: true` with a non-blank `expectation_basis`, or `requires_live_validation: true` (the shared exemption every advisory rule uses); (2) a named operator-observable surface (the five-surface markers `criterion_restates_test` uses), with `FISHHAWK_TEST_PG_URL` blanked out first because it contains the `fishhawk_` surface substring and would otherwise clear its own finding; (3) a NEGATED marker — a negator within 4 tokens BEFORE it ("no database needed, not a pgtest test"), the same backward polarity window `criterion_restates_test` applies. The two remedies the finding names: name the preview surface that decides the criterion in `verify_hint`, or declare `skip_expected: true` with an `expectation_basis` citing the committed-tree verify gate that runs the test. No cross-rule suppression: a `pgtest`-only hint draws BOTH this rule and `criterion_restates_test`, which answer different questions. **ADVISORY — it never refuses a plan.** It renders to plan reviewers as a generic `- FINDING criterion_requires_database (criterion: <id>): …` line (no per-rule wiring, like `blocking_criterion_undecided`), so it carries the gate-evidence preamble's default treatment rather than the #3317 de-escalated `ADVISORY` handling. INTAKE-INERT by construction: refinement drafts carry no `verify_hint`, so no marker can match. Residuals, stated rather than glossed: (1) a hint naming a plain `foo_test.go` that happens to be pgtest-backed (the exact #4094 hint shape) is NOT detected — that would need the server to inspect test sources; the acceptance prompt's sandbox-limits section covers the shape at runtime instead; (2) an author can clear the finding by naming a surface in prose, acceptable for an advisory rule; (3) the 4-token window is inherited, so a negation phrased further from its marker does not suppress.

**`undecidable_criterion` consults `verify_hint` (#3163).** The rule flags a criterion whose statement names a capability the sandboxed acceptance executor lacks. It does NOT flag a criterion whose statement names an external TRIGGER capability — a live MCP client, a real operator session, a real webhook delivery — when its `verify_hint` (verify_hint ALONE, never `expectation_basis`, never the statement) names an in-repository / repository-local harness, because a hermetic in-process test genuinely can fabricate that trigger, and a hint naming such a harness is positive evidence the executor can decide the criterion (the same signal `buildAcceptance`'s Posture B reads). A LIVE forge/deploy/external TARGET is NOT exemptible this way — no in-repository harness stands one up, so it keeps firing regardless of the hint (#2845 preserved). So for a hermetic check the correct fix is to NAME its harness in `verify_hint`; marking a sandbox-decidable check `skip_expected` skips verification the executor could actually perform. The rule stays **ADVISORY** — it never refuses a plan.

**Live-TARGET matches are POLARITY-AWARE in BOTH rules (#3016, E72.32 / #3614).** `missing_live_validation_marker` flags a criterion whose statement names a LIVE forge/deploy/external target and which is not marked `requires_live_validation`; `undecidable_criterion` flags one whose statement names a capability the sandboxed executor lacks. Neither flags a criterion asserting the **ABSENCE** of a live dependency whose stated verification needs no live target. One shared post-filter decides that for both rules, so they cannot drift apart on what counts as a negated live target (the drift that produced #3614, where the polarity filter existed on only one of them). Suppression requires BOTH conjuncts:

- **Every liveness-bearing anchor in the statement is negated.** An anchor is negated when a negation token sits within four tokens BEFORE it, **or** when it falls inside a negator's forward scope — a four-token forward walk that **RESETS its budget at each comma or semicolon** and **TERMINATES at a sentence boundary**. That is what lets ONE negator distribute across a coordinated list: in "No live forge, network egress, or deployed environment is required" a single `no` governs all three nouns, though the last sits six tokens behind it. A sentence boundary is detected only at end-of-word, so the interior dot in `github.com` never ends a scope.
- **The stated verification method — `verify_hint`/`expectation_basis`, never the statement — names a procedure that needs no live target.** Either an **in-repository harness** (a `_test.go` file, `go test`, `pgtest`/`httptest`, a fake or stub) **or a sandbox-local procedure** (a `localhost`/`loopback`/`127.0.0.1` endpoint, the acceptance preview, an `/v0/dev/` route, the in-process stub forge). Once the first conjunct holds, the statement itself asserts that no live target is involved, so the question is not "is the harness in this repository?" but "does the stated verification need a live target?" — and a loopback/localhost-preview procedure does not.

**Either conjunct ALONE never suppresses.** A genuinely live-dependent criterion citing a unit test, or a localhost preview, still draws both findings (#2845 preserved), and one un-negated anchor anywhere makes the first conjunct false. `requires_live_validation` (and, for `undecidable_criterion`, `skip_expected`-with-basis) still short-circuits ahead of everything. Both rules remain **ADVISORY** and never refuse a plan. For `undecidable_criterion` the suppression skips only the matched capability and keeps scanning, so a LATER live capability in the same statement still fires.

The `missing_live_validation_marker` remedy text is correspondingly **conditional**: it prescribes the `requires_live_validation` + `skip_expected` + `expectation_basis` triple for a genuinely live-dependent criterion, and explicitly warns an author NOT to add that triple to an in-sandbox absence assertion — marking one skips a criterion the sandbox can actually verify, which is how a plan drifts into the all-skip shape above.

**Accepted residuals, stated rather than papered over.** The matcher is a deterministic word list and does not parse: (a) a comma arriving within budget extends a negation scope across a comma-SPLICED clause as readily as across a list item, so "no live forge, the deployed environment serves the endpoint" suppresses where a parser would not; (b) a negator adjacent to an anchor but scoping a different constituent ("the resolver does not fail when the live forge lister is registered") suppresses too; (c) an anchor phrase that straddles a comma ("a live, forge round-trip") contributes no anchor at all, matching the clause-scoped substring matcher it serves. Every residual fails in the advisory-MISS direction, and each is pinned by a named test in `backend/internal/plan/acceptance_check_test.go` so a later change to negation scoping is a visible edit rather than silent drift.

`acceptance_criteria` is annotated `x-intended-required: true` in the schema: it is additive-optional today, but a future `standard` version promotes it to required after an E31 soak period (see `docs/agents/change-checklists.md` → Schema change checklist). Downstream consumers are later E31 waves — **E31.5** (`plan_acceptance_precheck`) and **E31.7** (the runner acceptance agent) — which is why the field is optional now and no consumer depends on it yet.

#### `verification.out_of_scope`

Optional array of non-empty strings stating what the change deliberately does NOT cover, so reviewers and downstream acceptance don't treat an omission as a gap. Additive-optional within `standard_v1`.

#### `verification.acceptance_surface`

Optional string, enum `["none"]` (E72.1 / #3325). The plan's explicit declaration that the change exposes NO operator-observable surface — none of the five surfaces above — so there is nothing an acceptance agent could observe. Additive-optional within `standard_v1`; omitted means undeclared. Observable-surface values are deliberately NOT enumerated: a drivable criterion needs no declaration, its `verify_hint` names the surface.

```json
{
  "test_strategy": "go test ./backend/internal/plan/... — the existing table tests cover the renamed helper.",
  "rollback_plan": "Revert the PR.",
  "acceptance_surface": "none",
  "acceptance_criteria": [
    {
      "id": "helper-renamed",
      "statement": "The renamed helper is exercised by the existing table test.",
      "source": "inferred",
      "rationale": "A rename has no observable surface; the only evidence is the in-repository test.",
      "skip_expected": true,
      "expectation_basis": "backend/internal/plan/acceptance_check_test.go exercises the renamed helper directly."
    }
  ]
}
```

**Mutually exclusive with any drivable criterion.** `plan.Parse` rejects `none` alongside a criterion that is NOT `skip_expected` with a non-whitespace `expectation_basis` (a `*SemanticError` naming the criterion id and both remedies: mark it skip_expected with an expectation_basis, or drop `acceptance_surface`). A JSON Schema `if/then` cannot express "every array element satisfies X when a sibling property is set", so the guard lives in `semanticCheck`, beside the duplicate-id check, and runs on a non-decomposed plan too. It is ALSO enforced directly on the plan-upload path (E72.6 / #3381): `plan.Parse` is not on the ship path (`POST /v0/runs/{run_id}/plan` validates the schema plus only the `delivery` rule), so `handleShipPlan` calls the narrow `plan.CheckAcceptanceSurface` after schema validation and refuses `400 plan_invalid` — `details.error` naming the criterion id — BEFORE the artifact is stored; otherwise the plan reached the gate and approval deleted the acceptance stage that would have verified its own criterion. Zero criteria plus `none` is legal, with or without `out_of_scope`. The TrimSpace reading matches `AcceptanceSkippableAllSkipWithBasis`, so a `none` plan that carries any criterion is exactly the all-skip shape by construction. `plan.DeclaresNoAcceptanceSurface(v)` is the single predicate (exact match — the enum constrains the wire value) the gate hook, the pre-check headline, and the advisory suppression dispatch through.

**What the declaration does at the plan gate (marker first, then stage delete).** On approval of a plan declaring `none`, the plan gate records an `acceptance_stage_omitted` audit row scoped to the PLAN stage FIRST, and only then deletes the run's pending acceptance stage — so the run is genuinely minted without an acceptance stage instead of carrying one that short-circuits to a `not_validated` verdict with reviewer ceremony. The ordering is durable-record-first: a failure between the two writes leaves the run with its stage and no marker (it short-circuits as today), or with the marker and its stage (repaired by the next approval, which finds the marker and completes the idempotent delete) — never stage-less and marker-less. The merge gate reads the marker as its own merge-eligible disposition only when no acceptance-stage row exists. The hook, the marker category, and the gate disposition are owned by `backend/internal/server` (see its README); this document owns the artifact contract. Under `none` the `all_criteria_skip_expected` advisory is suppressed as moot, and `no_observable_criterion` is not emitted.

### Verification with tiered checkpoints

Plans that include expensive test gates must allocate wall-clock time for them in `predicted_runtime_minutes`. The agent should name cheap per-batch checks separately from the expensive final pass:

```json
{
  "test_strategy": "After each batch of changes: run unit tests for the touched package only (e.g. `go test ./internal/foo/...`). Final iteration when implementation is complete: run the full flake check (`go test -count 100 -race ./...`). The expensive final pass is estimated at 15 minutes and is included in predicted_runtime_minutes."
}
```

Expensive gates are: `-count >= 50`, or `-race` combined with `./...` (full-repo). These are reserved for the final iteration. The advisory heuristic in `plan.Warnings` surfaces a warning when an expensive gate appears in `test_strategy` but `predicted_runtime_minutes` is below 20, flagging plans where the runtime budget is implausibly short for the stated verification approach.

**`plan.Warnings` advisory `counterfactual_mechanism_missing` (E68.28 / #3057).** A second advisory reads `test_strategy`: a sentence that makes a COUNTERFACTUAL CLAIM — it names a control deletion (`delete`/`remove`/`comment out`/`stub out`/`mutate`/`with the control absent`/`counterfactual`) AND a RED outcome (`red`/`reddens`/`fail*`, matched on whole tokens so `required` and `predicted` never count) — while stating no MECHANISM in that sentence or the immediately following one draws one warning quoting a bounded (≤160-rune, rune-safe) excerpt. A mechanism is any of `because`/`since`/`so that`/`otherwise`/`fixture`/`isolat`/`only guard`/`only thing in the path`/`would produce`/`observable`/`setup`/`seed*`. The remedy the warning names is a SETUP obligation, because in every reported instance the defect was in the fixture's setup and not its assertion: state the fixture state that makes the deletion observable — what the test would produce if the control were absent — or construct an isolating case. At most 5 warnings, then one `(N more … suppressed)` tail, so the `plan_warnings` payload stays bounded. ADVISORY: `plan.Warnings` never refuses a plan. Residual, stated rather than glossed: the detector is LEXICAL and therefore evadable by construction — a hollow `because` clause clears it. The plan prompt's Counterfactual attainability rule clause (5) is the prevention; this warning is the reviewer's prompt to trace one. The structured, runner-EXECUTED form of the same obligation is the top-level `counterfactuals` array (E85.3 / #4143).

### Runtime prediction

Two required fields capture the agent's estimate of how long the implement stage will take.

#### `predicted_runtime_minutes`

Integer ≥ 1. The agent's estimate in minutes, CALIBRATED — when the plan-stage prompt renders a calibration hint, this is the number after the fleet factor has been applied. Used to surface scope problems early: if the estimate exceeds the implement-stage budget (per ADR-025), the agent must also populate `decomposition.sub_plans`. It is also the term the dynamic implement kill cap and the `runtime_observed` calibration series build on, so its meaning is deliberately unchanged by #2862.

#### `raw_predicted_runtime_minutes`

Integer ≥ 1. **Optional** (additive within `standard_v1`, #2862). The agent's PRE-calibration estimate — the number it arrived at *before* multiplying by the fleet calibration factor the hint supplied.

It exists because folding the factor into `predicted_runtime_minutes` destroys the raw estimate at the source: a raw 90 times a 0.56 fleet ratio lands at ~50, the implement-budget gate sees `50 <= 60`, and a required decomposition dissolves with nothing in the artifact recording it was ever triggered.

The implement-budget gate therefore evaluates **`max(predicted_runtime_minutes, raw_predicted_runtime_minutes)`**. Calibration applies only in the structure-ADDING direction: a factor below 1.0 can never pull a plan under the budget, while a factor above 1.0 can still push one over. `raw_predicted_runtime_minutes` equal to `predicted_runtime_minutes` is legitimate (factor 1.0, or no hint rendered) and the schema enforces no relation between the two.

Populate it whenever the prompt rendered a calibration hint. Omitting it is legal and leaves the gate reading `predicted_runtime_minutes` exactly as before, but a hint-bearing plan that omits it draws a plan-gate advisory, because the gate then cannot verify that calibration did not clear the budget.

#### `predicted_runtime_confidence`

One of `"low"`, `"medium"`, or `"high"`.

| Value | Meaning |
|---|---|
| `low` | Rough guess; significant unknowns remain |
| `medium` | Reasonably grounded; agent has read the relevant code |
| `high` | Well-understood scope; agent has high certainty |

`predicted_runtime_minutes` and `predicted_runtime_confidence` are MUST-populate: every `standard_v1` artifact must carry an estimate and a confidence level. `raw_predicted_runtime_minutes` is optional and reported alongside them whenever a calibration hint was rendered. The plan-stage prompt instructs the agent accordingly (ADR-025 D1 framing).

## Optional fields

### `risks_and_assumptions`

```json
[
  "Assumes audit_entries.payload_jsonb has indexed fields the filter uses",
  "Risk: large date ranges could be expensive; mitigated by a cursor-based limit of 1000 rows per page"
]
```

Free-form strings. The plan-review UI surfaces these in a sidebar. Useful for the agent to flag uncertainty rather than over-claim confidence.

### Decomposition

Populated when the agent's runtime estimate exceeds the implement-stage budget — measured against the LARGER of `predicted_runtime_minutes` and `raw_predicted_runtime_minutes`, which is the number the budget gate reads (#2862). Signals that the agent believes the work should be split across multiple runs. A plan carrying a `split_proposal` never carries a `decomposition`: the two are mutually exclusive ([#5392](https://github.com/kuhlman-labs/fishhawk/issues/5392), see `split_proposal` below).

```json
{
  "decomposition": {
    "rationale": "Estimated runtime (90 min) exceeds the 60-minute implement-stage budget. Splitting into schema migration (Part A) and application logic + tests (Part B).",
    "sub_plans": [
      {
        "title": "Part A: schema migration",
        "scope_hint": "Add the new columns and indexes; no application code changes.",
        "predicted_runtime_minutes": 20,
        "predicted_runtime_confidence": "high"
      },
      {
        "title": "Part B: application logic and tests",
        "scope_hint": "Wire up the new columns in service layer and add integration tests.",
        "predicted_runtime_minutes": 55,
        "predicted_runtime_confidence": "medium"
      }
    ]
  }
}
```

#### `decomposition.rationale`

Required when `decomposition` is present. Explains why the work was split and how the sub-plans relate.

#### `decomposition.sub_plans`

Required array with at least two entries. Each entry is a `SubPlanSummary`:

| Field | Type | Required | Notes |
|---|---|---|---|
| `title` | string (1–200 chars) | yes | Must be unique within the array |
| `scope_hint` | string | yes | What this sub-plan covers |
| `scope` | `{ "files": [...] }` object | no in the schema; **required by the semantic gate when decomposing** (#1669) | The files THIS slice will touch. Same shape as the top-level `scope`. Every sub-plan must declare a non-empty `scope.files` — enforced by the plan-gate semantic validator, not the JSON Schema (see the validation rules below). |
| `depends_on` | array of integers ≥ 0 | no | 0-based indices of sibling `sub_plans` this slice depends on. Omitted/empty = no dependency (first wave). |
| `predicted_runtime_minutes` | integer ≥ 1 | yes | Estimate for this sub-plan's implement stage |
| `predicted_runtime_confidence` | `"low"` / `"medium"` / `"high"` | yes | Confidence in the sub-plan estimate |
| `model_recommendation` | `{ implement_model, rationale, complexity_assessed }` object | no | This slice's per-child model recommendation. Same shape as the top-level `model_recommendation`; resolved through the same chokepoint at the child's plan gate. |

The decomposition fan-out child minted for a sub-plan uses that sub-plan's `scope.files` — rather than the parent plan's full `scope.files` — for its implement-stage `scope_handoff` (commit bounding) and scope-drift detection, and its implement prompt binds it to implement ONLY those files (the full parent plan is shown for context only). This keeps each child bounded to its own slice instead of the whole parent change.

**Every sub-plan MUST declare its own non-empty `scope.files` when the plan decomposes (#1669).** This is a semantic-validator rule (`plan/validate.go`), described here in prose rather than encoded as a JSON-Schema `required` field — deliberately, so it needs no schema-major bump. Before #1669 a sub-plan that omitted `scope` inherited the parent's FULL `scope.files`; that made every fan-out child implement the ENTIRE plan, so the disjoint slice branches conflicted wholesale at fan-in and could never consolidate. A decomposition in which any slice omits `scope.files` is now rejected at the plan gate as a `*SemanticError` naming the offending slice(s). Each slice must own a disjoint file set — combined with the single-owner rule below, this partitions the parent scope across the slices so each fan-out child is scoped to its slice, not the whole plan.

**`depends_on` and dispatch waves (#1258).** Each sub-plan may declare `depends_on`: a list of 0-based indices into the same `sub_plans` array naming the sibling slices it must run after. The plan package derives the dispatch order with `plan.Waves`, a deterministic Kahn topological sort: wave 0 holds every slice with no unsatisfied dependency, and each subsequent wave holds the slices whose dependencies all landed in an earlier wave. Within a wave, indices are ordered ascending. A decomposition that declares no `depends_on` anywhere collapses to a single wave containing every slice (back-compat: today's parallel fan-out). A `depends_on` index that is out of range (`< 0` or `≥ len(sub_plans)`), self-referential (a slice depending on its own index), or part of a dependency cycle is rejected at the plan gate as a `*SemanticError`. No downstream dispatch consumes the waves yet — wave-ordered `run_children` dispatch lands separately (slice B, #1278).

**Runtime-sum invariant**: the validator warns (but does not reject) when the sum of `sub_plans[*].predicted_runtime_minutes` is less than the parent `predicted_runtime_minutes`. The agent may legitimately compress work when breaking it into smaller pieces; the soft warning surfaces the gap for human review.

**Lifecycle**: as of ADR-025 D4 (#455), `decomposition` is acted upon by the orchestrator. After plan approval, when the orchestrator's `Advance` would dispatch the parent's implement stage, it checks the approved plan: if `decomposition.sub_plans` is populated, the orchestrator mints one child run per sub-plan (each carrying `parent_run_id = parent.id` and `decomposed_from = parent.id`, with an issue_context built from the parent's title plus the sub-plan's `scope_hint`), parks the parent's implement stage in `awaiting_children`, and emits a `plan_decomposed` audit entry listing the child IDs. The child-completion sweeper (`backend/internal/childcompletion/`) transitions the parent stage to `succeeded` once every child reaches a terminal state successfully, or to `failed-C` if any child failed. Child runs themselves skip the fanout check (their `decomposed_from` is non-nil), so recursion is bounded at one level.

### `model_recommendation`

The agent's optional, complexity-informed recommendation for which model should execute the implement stage (#1013). Advisory — the operator ratifies or overrides it at the plan-approval gate, and the resolved model is validated against the deployment's per-adapter allowed-model set.

```json
{
  "model_recommendation": {
    "implement_model": "claude-opus-4-8",
    "rationale": "Cross-layer change threading a field through wire, domain, persistence, and render; non-trivial seams warrant the stronger model.",
    "complexity_assessed": "high"
  }
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `implement_model` | string (≥ 1 char) | yes (when the object is present) | Model identifier recommended for the implement stage (e.g. `claude-opus-4-8`). |
| `rationale` | string (≥ 1 char) | yes (when the object is present) | Why this model fits the assessed complexity. Rendered alongside the recommendation in the plan-review surface. |
| `complexity_assessed` | `"low"` / `"medium"` / `"high"` | yes (when the object is present) | The agent's complexity assessment, informing the recommendation; stamped onto calibration history. |

`model_recommendation` is one rung of the implement-model resolution ladder: deployment default < workflow-spec `executor.model` < plan `model_recommendation.implement_model` < operator gate decision. When omitted, resolution falls through to the next-lower rung (ultimately the deployment default spawn — byte-identical to today's behavior). The whole object is additive-optional within `standard_v1.x`; a plan that omits it validates unchanged. A decomposed sub-plan may carry its own `model_recommendation` (see the sub-plan table above), resolved through the same chokepoint at the child's plan gate.

### `surface_sweep_exemptions`

The plan's optional, machine-readable declarations that a surface-sweep **lockstep pattern's sibling correctly needs no change** in this plan (#1544) — the structured form of the prose "justify why a sibling needs no change" escape hatch. The plan-gate surface sweep flags a plan that scopes one member of a known multi-surface pattern (e.g. `status_template.go`) without its coupled siblings (e.g. `notifier.go`). But a path-only sweep cannot tell an `@`-mention render edit (which *does* need its `notifier.go` peer) from a system-actor render edit (which does not) — both are `status_template.go`-only. A declared exemption lets the planner assert the distinction and pass the sweep without the false-positive finding.

```json
{
  "surface_sweep_exemptions": [
    {
      "pattern": "actor @-mention render surfaces",
      "sibling": "backend/internal/issuecomment/notifier.go",
      "reason": "This adds a system-actor render (deployment_dispatched) that mentions no @-user, so the notifier.go @-mention peer needs no change."
    }
  ]
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `pattern` | string (≥ 1 char) | yes | The surface-sweep pattern's name, exactly as surfaced in the plan-gate surface-coupling sibling map (e.g. `actor @-mention render surfaces`). |
| `sibling` | string (≥ 1 char) | yes | Repo-relative path of the pattern sibling that correctly needs no change in this plan. |
| `reason` | string (≥ 1 char) | yes | Why the sibling needs no change. Rendered to plan reviewers as a **challengeable** justification, so a bogus reason is never silent. |

**When to use.** Only when you scope a lockstep pattern's trigger but a listed sibling genuinely needs no change — most commonly a purely data-driven addition to a shared render file that adds no new coupling. Do not use it to skip a sibling that actually must move in lockstep.

**How the sweep honors it.** The sweep suppresses a missing-sibling finding only when the pattern's entire missing set is covered by matching `(pattern, sibling)` exemptions; a partial exemption still fires a finding for the remaining uncovered siblings (the true positive is preserved). A declared top-level exemption also applies to every decomposition sub-plan's own scope. Each **applied** exemption is recorded in the `plan_surface_sweep` audit payload (`applied_exemptions`) and rendered into the plan-review prompt's gate evidence, so a reviewer can challenge a bogus reason — the reviewer-visibility guardrail. A non-matching, non-firing, or already-scoped-sibling exemption is a harmless no-op and is not recorded as applied. The whole array is additive-optional within `standard_v1.x`; a plan that omits it validates and sweeps exactly as before.

### `scope_removals`

The plan's optional, machine-readable declarations that a path present in the **revision base** plan is **deliberately dropped** by this revision (#2516). A `fishhawk_revise_plan` pass regenerates the WHOLE plan artifact, so a narrowly-scoped revision constraint can drop files the prior plan scoped even when it says "keep everything else". The plan gate diffs the new plan's scoped paths against the revision base and **REFUSES** an undeclared narrowing — it re-dispatches the plan stage once with the enumerated carry-forward set rather than admitting the narrowed plan to review. A matching `scope_removals` entry suppresses that refusal for exactly the declared path.

```json
{
  "scope_removals": [
    {
      "path": "backend/internal/server/legacy_shim.go",
      "reason": "The operator's constraint replaces the shim with the direct call path, so this file is no longer touched by the revised design."
    }
  ]
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `path` | string (≥ 1 char) | yes | Repo-relative path, present in the revision base plan's scope, that this revision deliberately drops. |
| `reason` | string (≥ 1 char) | yes | Why the revision constraint genuinely obsoletes the path. Rendered to plan reviewers as a **challengeable** justification, so a bogus reason is never silent. |

**When to use.** Only when the revision constraint genuinely obsoletes a file the prior plan scoped — the constraint replaces the mechanism that file implemented, or moves the work to a different seam. Do NOT use it to shed files the revised design still needs: the declaration explains a drop, it does not exempt the planner from the check. The refusal stays computed from the machine diff of the two plans.

**What the gate does with it.** The gate subtracts declared paths from the dropped set: a drop is suppressed for exactly the declared path, and every OTHER dropped path still refuses. When the whole narrowing is declared, the pass is no longer counted as a regression (it no longer refunds the revise budget — a declared drop is not a mistake) and the plan parks at the approval gate as normal, with `declared_removals` recorded in the `plan_scope_regression` audit payload. An entry naming a path that was NOT dropped is a harmless no-op. The whole array is additive-optional within `standard_v1.x`; a plan that omits it validates and diffs exactly as before.

**What reviewers see (#5499).** The same audit payload carries `acknowledged_removals`: one `{path, reason}` entry per declared drop, in `declared_removals` order, an empty array on a clean diff. The reason is stored as bounded data: whitespace collapsed to a single line and cut to at most 200 bytes, ending in a `…[truncated]` marker when cut. The plan-review prompt renders each entry as an `ACKNOWLEDGED REMOVAL` line, not in the high-severity scope-regression block:

```text
- ACKNOWLEDGED REMOVAL: backend/internal/server/legacy_shim.go — reason (plan-authored, unverified): "The operator's constraint replaces the shim …"
```

The reason is quoted and labelled plan-authored and unverified, because the gate checks only that the path was dropped and declared, never that the reason is true. The line's HANDLING tells reviewers that a declared reason does not establish that the removal is safe, that a security-relevant removal still warrants a concern, and to challenge a reason by naming work in the plan that still has to change the file. Only when the pass has no undeclared drop does the block also state that the refusal and the revise-budget refund did not fire. In a pass that mixes declared and undeclared drops, the undeclared ones keep the high-severity render.

### `over_cap`

An optional planner **self-declaration hint** that `scope.files` exceeds the resolved implement-stage `max_files_changed` cap (#2053). The plan-stage prompt injects the resolved cap as a hard planning constraint and asks the planner to keep `scope.files` at or under it; when the work genuinely cannot fit, the planner sets `over_cap: true` as a courtesy so the flag round-trips.

```json
{
  "over_cap": true
}
```

**Advisory only — the gate signal is server-authoritative.** The plan-gate over-cap advisory is derived **server-side** from `len(scope.files)` versus the resolved cap (`runPlanWarnings`), and it fires regardless of whether `over_cap` is omitted, `false`, or `true`. No enforcement or detection path may branch on `over_cap` to decide whether a plan is over cap — the flag never suppresses (nor is required to trigger) the deterministic count-derived advisory. It exists so an honest planner can flag its own over-cap plan explicitly, not as the mechanism that surfaces the condition. Additive-optional within `standard_v1.x`; a plan that omits it validates and gates exactly as before.

### `split_proposal`

The optional ordered-phase split a plan carries when `scope.files` exceeds the resolved implement-stage `max_files_changed` cap **by count** (#2055, E50.3). It is an object with a `rationale` and an ordered `phases` array (at least two). Each phase declares its own `scope.files` (intended at or under the cap so the phase ships as its own within-cap plan), an optional `scope_hint`, and optional `depends_on` edges. The canonical shape is `expand -> migrate -> contract` for compile-atomic changes, with `depends_on` edges `expand(0) <- migrate(1) <- contract(2)`.

```json
{
  "split_proposal": {
    "rationale": "rename spans more files than the cap; split expand->migrate->contract",
    "phases": [
      { "title": "Expand",   "scope": { "files": [ { "path": "a.go", "operation": "modify" } ] } },
      { "title": "Migrate",  "depends_on": [0], "scope": { "files": [ { "path": "b.go", "operation": "modify" } ] } },
      { "title": "Contract", "depends_on": [1], "scope": { "files": [ { "path": "c.go", "operation": "modify" } ] } }
    ]
  }
}
```

**Server-authoritative, count-derived reject — regardless of `over_cap`.** A plan over the cap **by count** that carries no `split_proposal` is **REJECTED** server-side at the plan gate (a terminal `plan_review_failed` audit entry, plan stage failed category-B, no advancement). The authoritative over-cap signal is the server-derived `len(scope.files)` versus the resolved cap (`overCapSplitRejection`, reusing the same `overCapByCount` count as the advisory) — it **never reads `over_cap`**, so an over-cap-by-count monolith without a split is rejected whether `over_cap` is omitted, `false`, or `true`. An over-cap plan carrying a valid `split_proposal` is accepted; an under-cap plan is unaffected. `over_cap` remains an advisory courtesy only. See a full worked example in [`examples/split-proposal-example.yaml`](examples/split-proposal-example.yaml). Additive-optional within `standard_v1.x`; a plan that omits it validates as before.

There is deliberately **no** `over_cap: true ⇒ split_proposal present` coupling in the plan-package semantic validator. Because that validator has no view of the resolved cap, such a check was count-blind — it rejected an **under-cap** plan that merely set the `over_cap` hint, turning the advisory into a server rejection across every `plan.Parse` caller (the plan reviewers plus the fail-open scope/surface/test gate checks) and breaking the under-cap-unaffected guarantee (#2055 fixup). The count-derived server reject above is the sole authoritative over-cap enforcement; the semantic validator only checks the **structure** of a `split_proposal` that is present (see below).

**Per-phase cap validation + landability non-guarantee (#2412).** When the on-approval hook files the phased children of a `split_proposal`, it first checks **each phase's** declared `scope.files` count against the resolved implement cap. If any phase is itself over cap, the hook files **zero** children and records a `split_filing_refused` marker rather than emitting a lead phase that would fail category-B in its own implement stage (#2410's 160-files-against-45 case). Independently, split-filing does **not** verify a phase's **independent landability**: it checks file counts and (when the runner shipped a reachability sweep) Go symbol reachability, but it does **not** detect **path-keyed couplings** — literal file-path strings in surface-sweep tables, path-keyed maps in tests, and build/rebuild matrices — so a phase that moves or renames files may leave such a coupling dangling and may not be individually green. Every filed child body and the parent comment state this plainly, and the non-contract phase done-means no longer asserts the resulting tree "compiles as an at-or-under-cap intermediate".

**`decomposition` and `split_proposal` are mutually exclusive ([#5392](https://github.com/kuhlman-labs/fishhawk/issues/5392)).** A `decomposition` fans ONE run's implement stage out into slices, while the scope-cap gate counts the plan's top-level `scope.files` plus any granted additions and does not sum slices, so a decomposition never brings an over-cap plan under the cap. A `split_proposal` files each phase as its own issue, and the orchestrator skips the fan-out for a plan carrying one. A plan carrying both therefore earned the budget gate's decomposition credit and then ran whole, over the cap, with no override. Carry `split_proposal` and no `decomposition` when `scope.files` is over the cap by count, even when the estimate is also over the implement budget (the approver then acknowledges the estimate with `--override-budget`). Carry `decomposition` and no `split_proposal` when the plan is within the cap but over the budget. The pairing is the predicate `Plan.CarriesDecompositionAndSplit`: a `decomposition` with at least one sub-plan AND a `split_proposal` with at least one phase. It is refused at three layers:

1. **Upload.** `POST /v0/runs/{run_id}/plan` (`handleShipPlan`) refuses a plan carrying both with `422 plan_decomposition_with_split_proposal` BEFORE storing it, on every plan stage whatever its gate or reviewer configuration, so a gateless stage cannot settle it to `succeeded`. The refusal shares the #646 schema-retry budget: one bounded in-run re-plan with the exclusivity message fed back, then the plan stage fails category-B. It leaves no plan artifact and records a `plan_decomposition_with_split_proposal` audit row (channel `plan_upload`, with `retry_scheduled` the actual retry outcome).
2. **Parse.** `plan.Parse` returns a `*SemanticError` naming both fields and the remedy (see the semantic rules below), so a re-review of a stored plan flags it.
3. **Approval.** Every plan-approval channel refuses a stored plan carrying both, fail-closed and with no override. The HTTP approve route refuses `422 plan_decomposition_with_split_proposal`, or `plan_exclusivity_unverifiable` (503, 500 or 409) when the stage's plan cannot be read. The issue-comment channel refuses with an `approval_comment_refused` breadcrumb (reason `plan_exclusivity`). The auto-drive `may_approve` arm declines with decision state `exclusivity_refused` or `exclusivity_unverifiable`. The split-filing resume verb (`POST /v0/runs/{run_id}/split-filing/resume`) refuses `409 plan_decomposition_with_split_proposal`.

**The orchestrator's fan-out guard is a backstop ([#5222](https://github.com/kuhlman-labs/fishhawk/issues/5222)).** When an approved plan carries a `split_proposal` with at least one phase, the orchestrator does not fan out a `decomposition` the same plan also carries: fanning out beside the filed split phases would mint over-cap children. After #5392 that guard fires only for a plan artifact stored AND approved, or settled on a gateless stage, before the rule. That holds because `handleShipPlan` is the sole SERVING-path writer of a plan artifact and it refuses the pairing before it stores anything (pinned by `TestPlanArtifactCreate_SoleWriterIsGuarded`). The dev-only fixture seeder (`devfixtures/apply.go`) also writes plan artifacts, but it is not a serving path and is the test's one named allow-list entry. A split plan's parent implement stage falls through to an ordinary dispatch at its approved scope, including when split filing is refused (`split_filing_refused`) or fails, which leaves no split children and no fan-out. A `split_proposal` with an empty `phases` array files nothing and does not suppress the fan-out.

**Residual: two approval channels skip the scope-cap and budget gates.** The scope-cap gate (`checkPlanScopeCap`) and the budget gate (`checkPlanBudget`) run only on the HTTP approve route (`POST /v0/stages/{stage_id}/approvals`). There a split-only over-cap plan is refused `422 plan_violates_scope_cap` unless a `remove_scope_files` trim brings it under the cap or `--override-scope-cap` applies (its minimum physical changed-file count fits the cap). The issue-comment channel and the auto-drive `may_approve` arm run neither gate, so a split-only over-cap plan approved through either is bounded only by the implement stage's re-check of the real diff against `max_files_changed`. This predates #5392 and is not changed by it; it is tracked as an operator follow-up.

### `irreducible`

The optional structured way for a planner facing a **compile-atomic** change to **DECLINE** proposing a `split_proposal` instead of fabricating one it knows is invalid (#2412). The **presence** of the object (with a non-empty `rationale`) is the declaration — the schema-idiomatic form of the triggering issue's `irreducible: true`. `atomicity_basis` optionally names the language/toolchain rule that makes the change atomic.

```json
{
  "irreducible": {
    "rationale": "the method's receiver base type must live in its own package, so the change cannot be phased into at-or-under-cap commits",
    "atomicity_basis": "Go requires a method's receiver base type in the method's own package"
  }
}
```

**Read by the gate — the contrast with hint-only `over_cap`.** Unlike `over_cap` (which no enforcement path may read), `irreducible` **is** read by exactly one enforcement site (`server.overCapSplitRejection`): a well-formed `irreducible` with no `split_proposal` **converts the count-derived over-cap HARD REJECT into a surfaced advisory** the operator decides at the gate. The read is **positional widen-only** — the reject function decides the plan **is** over cap from `len(scope.files)` vs the resolved cap *first*, and consults `irreducible` only afterwards, so an under-cap plan returns before the field is ever read and no under-cap plan can change behaviour (reconciling this with #2055's rule that reading a plan field must not make the gate *reject* a plan the count says is fine).

**It never suppresses the count-derived over-cap advisory.** The declaration does not silence the deterministic `len(scope.files)`-vs-cap advisory; that advisory still fires, and a **second** advisory surfaces the `irreducible` rationale (and `atomicity_basis`) to the operator as a **challengeable** claim. The plan-gate advisory ordering — count-derived advisory first, then the irreducible advisory — is the observable proof of non-suppression.

**It does not make the change landable.** Approving an `irreducible` over-cap plan does not bypass the cap: the implement stage re-checks `max_files_changed` against the **real diff**, so landing it still needs a governed `max_files_changed` raise. `irreducible` is **mutually exclusive** with `split_proposal` — a plan both declining and proposing a split is contradictory and is rejected by `plan.Parse`. Additive-optional within `standard_v1.x`; a plan that omits it validates and gates exactly as before.

### `new_architectural_decision`

The optional object a planner sets to declare that the plan sets **new architectural direction** (E78.4 / #3748). As with `irreducible`, the **presence** of the object is the declaration. Declare it for a new component boundary, a new persistence shape, a new protocol or wire contract, a new trust boundary, or a departure from a cited ADR. Do not declare it for routine work inside existing decisions, which is most plans.

```json
{
  "new_architectural_decision": {
    "rationale": "the plan adds a durable queue between the backend and the runner, a boundary no existing ADR covers",
    "related_adrs": ["ADR-082"],
    "decision_summary": "crew messages move to a durable queue"
  }
}
```

| Field | Required | Meaning |
|---|---|---|
| `rationale` | yes | Why the plan sets new direction rather than working inside existing decisions. |
| `related_adrs` | yes | ADR ids the direction relates to or departs from (free-form, e.g. `ADR-082` or `#3728`). An **empty** array is valid: no existing ADR covers it. |
| `decision_summary` | yes | **One** line naming the direction. Not enforced by a pattern; one-line renderers flatten it. |

**Advisory only — the contrast with `irreducible`.** `irreducible` is read by an enforcement site (`server.overCapSplitRejection`). `new_architectural_decision` is read by **no** enforcement site: only the plan-gate advisory pass (`server.runPlanWarnings`) reads it, appending **one** `plan_warnings` advisory, last in order, that names the decision summary, the rationale and the related ADRs (`none cited` when empty). The captain decides whether the direction needs an ADR: approve (optionally filing one with `fishhawk_file_issue` type `adr`) or reject the plan. The plan-review prompt renders the declaration for the reviewers, and the `revise_plan` revision base carries it forward in both whole and digest mode. Additive-optional within `standard_v1.x` (no `x-intended-required`); a plan that omits it validates, warns and renders exactly as before.

### `delivery` / `remaining_scope`

The optional pair a planner sets to declare a **partial delivery** (E83.52 / #4085): the approved plan deliberately delivers only a slice of the triggering issue's scope, and part of its done-means is left for a later run. Absent `delivery` means `full`; a full delivery (the normal case) omits both keys.

```json
{
  "delivery": "partial",
  "remaining_scope": "the merge-time issue comment and the held-commit resume land in a later run"
}
```

| Field | Required | Meaning |
|---|---|---|
| `delivery` | no | `full` or `partial`. Absent means `full`. |
| `remaining_scope` | when `delivery` is `partial` | The short statement (≤ 2000 chars) of what the issue still needs after this delivery. Required by the schema's root `if`/`then` when `delivery` is `partial`; rejected by `plan.Parse` and by `plan.Validate` when blank or when `delivery` is absent or `full`, so `POST /v0/runs/{run_id}/plan` refuses those shapes `400 plan_invalid` before the artifact is stored. |

`plan.(*Plan).IsPartialDelivery()` is the one shared definition every consumer reads; it is true exactly when `delivery` is `partial` (it does not re-check `remaining_scope`, because reading a malformed declaration as partial is the safe direction). For a partial plan:

- **PR body.** Every PR-body producer references the issue with `Refs #N` instead of `Closes #N`: the implement prompt's PR-description instruction (the agent-authored body), the decomposed parent's consolidated PR (`consolidatedPRTitleBody`), and the held-commit resume (`heldCommitPRTitleBody`).
- **Ship-time guard.** When the implement stage ships its PR, the server rewrites any active closing reference to `#N` the agent still wrote (`Closes`/`Fixes`/`Resolves #N`, code spans and fences excluded) to `Refs #N` and records a `partial_delivery_closing_reference_neutralized` audit row. A body left with no active `Refs #N` (the runner's stub body included) gains one under the same append conditions as the full-delivery `Closes #N` append below, recorded as `issue_reference_appended`.
- **Merge-time comment.** When the PR merges, Fishhawk posts one deduplicated comment on issue N naming the merged PR and the remaining scope (prose-neutralized), stating that the remaining scope was not delivered by that PR, and records `partial_delivery_remaining_scope_posted`.
- **Plan gate.** The declaration surfaces to the approver as a `PARTIAL DELIVERY` `plan_warnings` advisory naming the remaining scope, on `fishhawk_get_plan` (`delivery` / `remaining_scope`), on the issue anchor's current-plan block, and in the plan-review and implement prompt renders.

Named residuals: (a) a later fix-up or operator PR-body edit that reintroduces `Closes #N` is not re-checked before merge; (b) on GitLab the merge-time comment posts while the ship-time guard is GitHub-only; (c) an agent-authored commit message carrying a closing keyword is not rewritten (the implement prompt forbids it). A full or legacy plan is unaffected on every other surface and still closes its issue. At ship time the guard appends `Closes #N` to a full or legacy plan's PR body when the body has no active closing reference to the issue (a body carrying only `Refs #N` included): on GitHub, for a run triggered by an `issue:N` reference that is neither `scheduled` nor `on_demand`, when the plan is readable, the PR's head is the run branch, the PR is open and the run and stage are live, and when the appended line would not sit inside an unclosed trailing fence. Where the guard withholds the append it records an `issue_reference_skipped` audit row naming the reason; a GitLab run, a run with no trigger issue, and a failed forge read or edit record nothing. The guard's full contract and residuals are in `backend/internal/server/docs/merge.md` § Partial delivery. Additive-optional within `standard_v1.x` (no `x-intended-required`).

### `counterfactuals`

The optional array of **runner-executed counterfactuals** (E85.3 / #4143). Each entry names a production control the change adds or tightens, a mutation that disables it, and the Go tests that should go RED when it is disabled. Unlike the prose counterfactual record in `verification.test_strategy` (and the implement agent's self-reported sidecar), the runner EXECUTES each entry and the review gate reads the runner's observation, not a claim.

```json
{
  "counterfactuals": [
    {
      "control_path": "backend/internal/plan/validate.go",
      "mutation": { "find": "len(cfs) > MaxCounterfactuals", "replace": "false" },
      "tests": { "run": "^TestValidate_Counterfactuals_CapEnforced$", "package": "./backend/internal/plan" },
      "expect": "red"
    }
  ]
}
```

| Field | Required | Meaning |
|---|---|---|
| `control_path` | yes | Repo-relative path of the production file holding the control. The mutation is confined to this file. Not a `_test.go` file: a test-side control cannot be shown load-bearing by its own tests going RED (#3107). |
| `mutation` | yes | Exactly one form. `find` + `replace`: replace the single occurrence of `find` with `replace` (an empty `replace` deletes the match; `replace` must differ from `find`). `patch`: a unified diff applied with `git apply`, touching only `control_path`. |
| `tests.run` | yes | The `go test -run` selector. Must match at least one test. |
| `tests.package` | yes | Repo-relative Go package path, e.g. `./backend/internal/plan` or `./backend/internal/plan/...`. |
| `expect` | yes | `red`, the only defined value: the named tests must FAIL with the control mutated. |

**Execution.** After the implement (or fix-up) pass's committed-tree verify gate passes, the runner executes each entry sequentially against a scratch clone of the verified head (never the run's worktree): an unmutated baseline `go test -json -count=1 -run <run> <package>`, which must pass, then the same run with the mutation applied, then a restore. Each `go test` run holds the per-repository verify lock for its own duration and is bounded (5 minutes per run, 20 minutes for the whole phase). The observation is classified from the `go test -json` event stream and the exec disposition, never from free text: `red` (a test failed with the control mutated), `green` (every matched test still passed), `timeout`, or `error` with a closed-vocabulary reason (for example `baseline_not_green`, `build_failed`, `no_tests_matched`, `mutation_not_applied`, `mutation_ambiguous`) — so an environment failure can never read as RED. Each observation rides the runner-signed trace bundle (`gate_evidence.counterfactual_observations`) and becomes one `counterfactual_observed` audit row. A **`green`** observation raises one `server_check`-provenance implement concern with category `control_unpinned`: it is gate-visible, only a human can waive or defer it, and while it is open delegated (autonomy-tier) approve/merge settlement cannot fire. `red` passes silently; `timeout` and `error` are recorded and raise nothing.

At most `plan.MaxCounterfactuals` (8) entries. The cap and the exactly-one-form rule are semantic (see "Validation rules beyond the schema"), not schema keywords: the runner derives every plan stage's structured-output schema from this one, and a `maxItems` or `oneOf` would reach that derivation (#1741). Entries are delivered only to a non-decomposed implement stage: a plan that also carries `decomposition.sub_plans` draws a `counterfactuals_not_executed_for_decomposition` `plan_warnings` advisory and its entries never run (declare them in the plan of the slice that owns the control). Additive-optional within `standard_v1.x` (no `x-intended-required`); a plan that omits it validates, warns and executes exactly as before.

## Validation rules beyond the schema

JSON Schema enforces structure. The validator (E1.5 / #20) layers on:

- `scope.files[].path` matches at least one of the stage's `allowed_paths` (when set) and none of the `forbidden_paths`.
- `generated_by.timestamp` is within the run's wall-clock window (catches clock-skew or replay).
- `generated_by.agent` matches the workflow spec's `executor.agent` for the active stage.
- `decomposition.sub_plans[*].title` must be unique within the array (semantic check in the plan package; returns `*SemanticError` on violation).
- Every sub-plan in a decomposition must declare a non-empty `scope.files`. A decomposition in which any slice omits its scope returns `*SemanticError` naming the offending slice(s) (semantic check `checkSubPlanScopesDeclared` in the plan package, #1669). An unscoped slice used to inherit the parent's full `scope.files`, which made every fan-out child implement the whole plan and produced disjoint slice branches that conflicted wholesale at fan-in and could never consolidate. This is enforced by the semantic validator, NOT the JSON Schema (no schema-major bump).
- A file path may appear in at most one sub-plan's `scope.files` within a decomposition. A path scoped by two or more slices returns `*SemanticError` (semantic check in the plan package), because the orchestrator partitions per-slice `scope.files` for commit bounding and scope-drift detection — the non-owning slice's edit to a shared file would be drift-excluded and silently shipped inert (#1062). The planner must re-slice so all edits to one file live in a single slice. (With per-slice scope now mandatory, every sub-plan is checked; the single-owner rule partitions the parent scope across disjoint slices.)
- `decomposition.sub_plans[*].depends_on` must form a valid DAG: every index in `[0, len(sub_plans))`, never self-referential, and free of cycles. `plan.Waves` validates this and returns `*SemanticError` on violation (#1258). The waves it derives are not yet consumed by dispatch (slice B, #1278).
- `over_cap` is hint-only: the plan-package semantic validator enforces **no** `over_cap ⇒ split_proposal` coupling. A plan self-declaring `over_cap: true` without a `split_proposal` parses cleanly — the count-blind coupling that once rejected it also rejected under-cap plans that merely set the hint, so it was removed (#2055 fixup). The authoritative over-cap enforcement is the server-side count-derived reject (`overCapSplitRejection`), which never reads `over_cap`.
- `split_proposal.phases[*].title` must be unique within the array, every phase must declare a non-empty `scope.files`, and `split_proposal.phases[*].depends_on` must form a valid DAG (every index in `[0, len(phases))`, never self-referential, free of cycles — reusing the same Kahn sort as `plan.Waves`). Each returns `*SemanticError` on violation (semantic check `checkSplitProposal` in the plan package, #2055).
- `decomposition` is **mutually exclusive** with `split_proposal` ([#5392](https://github.com/kuhlman-labs/fishhawk/issues/5392)): a plan carrying a `decomposition` with at least one sub-plan AND a `split_proposal` with at least one phase returns `*SemanticError` naming both fields and the remedy (semantic check `checkDecompositionSplitExclusive` in the plan package, over the shared predicate `Plan.CarriesDecompositionAndSplit`). The upload path enforces the same rule through `plan.CheckDecompositionSplitExclusive`, which decodes only the two fields and returns the same message, while `plan.Validate` stays schema-only for its other callers. Like `irreducible` below it adds no cap-aware logic: which of the two a plan should carry depends on the resolved cap and budget, which the message states as the remedy.
- `irreducible` is **mutually exclusive** with `split_proposal`: a plan carrying both returns `*SemanticError` (a plan cannot both decline and propose a split). And an `irreducible` whose `rationale` is blank/whitespace-only — which the schema's `minLength: 1` admits (a single space) — returns `*SemanticError`: an unjustified declaration is exactly the bare flag the design refuses (semantic check `checkIrreducible` in the plan package, #2412). `irreducible` adds **no** cap-aware logic to the semantic validator (it still has no view of the resolved cap), so no under-cap plan changes behaviour; the cap-aware relaxation lives at the server gate (`overCapSplitRejection`).
- `new_architectural_decision` rejects whitespace-only values the schema's `minLength: 1` admits: a blank `rationale`, a blank `decision_summary`, or a blank `related_adrs` entry each returns `*SemanticError` naming the exact field path (`new_architectural_decision.rationale`, `.decision_summary`, `.related_adrs[i]`) (semantic check `checkNewArchitecturalDecision` in the plan package, E78.4 / #3748). `NewArchitecturalDecision.Declared()` applies the same three rules, so the advisory and the renders agree with the validator. No cap-aware or cross-field coupling.
- `delivery` / `remaining_scope` (E83.52 / #4085): the schema's root `if`/`then` requires `remaining_scope` when `delivery` is `partial`, which the runner's schema-only `Validate` already enforces. The semantic check `checkDelivery` adds the two rules the schema does not express: a `partial` delivery with a whitespace-only `remaining_scope` (which `minLength: 1` admits) and a non-empty `remaining_scope` paired with an absent or `full` delivery each return `*SemanticError` naming `remaining_scope`. The backend runs `checkDelivery` from BOTH `plan.Parse` (`semanticCheck`) and `plan.Validate` (the plan-upload path, which never reaches `Parse`); the runner's copy does not, so such a plan passes the runner and is refused at upload.
- `counterfactuals` (E85.3 / #4143): the semantic check `checkCounterfactuals` enforces what the schema deliberately does not express (a `maxItems` or `oneOf` would reach the derived structured-output schema, #1741). Each violation is a `*SchemaError` whose `Violations` name the member by JSON Pointer (at most one per member, all collected): more than 8 entries (`/counterfactuals`); a `control_path` that is whitespace-only, absolute, contains a backslash or a `..` segment, or ends in `_test.go` (`/counterfactuals/<i>/control_path`); a `mutation` with both forms or neither (`…/mutation`), `find` without `replace` or `replace` equal to `find` (`…/mutation/replace`), `replace` without `find` (`…/mutation/find`); a whitespace-only `tests.run` (`…/tests/run`); a `tests.package` that is absolute or contains a `..` segment (`…/tests/package`; a `/...` wildcard is not one). Like `checkDelivery`, it runs from BOTH `plan.Parse` and `plan.Validate`; the runner's schema-only copy does not run it, so such a plan passes the runner and is refused at upload.

These cross-references aren't expressible in JSON Schema cleanly.

### Server-side coercion

The backend applies a narrow set of coercions when an agent emits a bare string where the schema expects an object — a class of elision errors seen when agents omit wrapper keys. Coercion fires only after schema validation fails with a `*SchemaError`; `*ParseError` and semantic errors bypass it entirely.

**Covered paths and default shapes:**

| Path | Coerced to |
|---|---|
| `/ticket_reference` (bare string `s`) | `{"type": "github_issue", "url": s, "id": "unknown"}` |
| `/generated_by` (bare string `s`) | `{"agent": s, "model": "unknown", "timestamp": "<upload-time>"}` |
| `/scope/files[i]` (bare string `s`) | `{"path": s, "operation": "modify"}` |
| `/decomposition/sub_plans[i]` (bare string `s`) | `{"title": s, "scope_hint": "", "predicted_runtime_minutes": 1, "predicted_runtime_confidence": "low"}` |

After coercions are applied, the plan is re-validated against the full schema. If it passes, the coerced bytes are stored as the artifact (not the agent's original bytes) and a `plan_coerced` audit entry is appended with:

```json
{
  "run_id": "...",
  "stage_id": "...",
  "coercions": [
    {
      "field_path": "/generated_by",
      "original_type": "string",
      "original_value": "claude-code",
      "coerced_to": { "agent": "claude-code", "model": "unknown", "timestamp": "2026-05-26T12:00:00Z" }
    }
  ]
}
```

If re-validation still fails (e.g., the plan has a non-string type at a coercible location, or other schema violations persist), the upload returns 400 and the stage transitions to failed-B as normal.

**Rationale and compliance.** Coercion is a robustness mechanism, not a way to hide bad agent output. A spike in `plan_coerced` audit entries is a prompt-quality signal: the plan-stage prompt is not instructing the agent to emit the correct wrapper structure. Operators should treat rising `plan_coerced` rates as a cue to improve the prompt, not as an acceptable steady state. The coerced artifact is stored verbatim so the audit log reflects what was actually persisted.

## Persistence

Per `MVP_SPEC.md` §4.3:

| Surface | Mode | Notes |
|---|---|---|
| `fishhawk_audit_log` | `canonical` | Full structure, immutable. The audit log is the source of truth. Unconditional — recorded regardless of the `originating_issue` declaration below. |
| `originating_issue`  | `rendered_comment` | Projected into the run's living-anchor comment on the GitHub issue (#1054), not a standalone plan comment. Whether and how it tracks a regenerated plan is governed by `update_on_change` — see `workflow-v2.md`'s [Produces](workflow-v2.md#produces) section for the full one-shot / tracking / undeclared contract. |

The runner ships the canonical JSON to the backend; the backend resolves the workflow's declared persistence into `spec.IssueEchoPolicyFor` (E45.41 / #3346) and the notifier folds the plan into the living anchor accordingly — posted via the GitHub App's installation token for a github-family run, and through `forge.IssueOperations` for every other forge family whose adapter implements it (GitLab included; edit-in-place needs `forge.IssueCommentEditor`, else the anchor degrades to append-only), per E45.52 / #3481.

## See also

- `MVP_SPEC.md` §4.3 — original specification of required and optional fields.
- `MVP_SPEC.md` §4.4 — audit log persistence.
- `workflow-v0.md` — the workflow spec that produces these artifacts.
- ADR-025 — stage budget framing and the `predicted_runtime_minutes` requirement.
