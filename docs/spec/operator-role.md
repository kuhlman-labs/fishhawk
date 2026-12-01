# Operator role spec `operator-role-v0`

The contract for the operator role (ADR-040 / #997, D1): the agent that drives runs through their gates as the medium between human operators and implement/review agents. The role spec defines **behavior** (procedure, escalation posture, conventions, prohibitions); **authority** lives in the workflow spec's `operator_agent` delegation knobs (ADR-040 D2, #1026) and is not expressed here.

- Canonical schema: [`operator-role.schema.json`](operator-role.schema.json) (JSON Schema Draft 2020-12, `$id` pins `operator-role-v0`).
- Shipped default: [`operator-role-default.yaml`](operator-role-default.yaml) — a **product artifact**, versioned with the product, seeded from the 2026-06 dogfood playbook.
- Overlay schema: [`operator-role-overlay.schema.json`](operator-role-overlay.schema.json) — the contract for a repo's `.fishhawk/operator.yaml`.
- Go validation: `backend/internal/operatorrole` (embedded copies of all three, mirrored by `scripts/sync-schemas`, locked by the schema-sync gate). `Default()` returns the shipped spec, validated against its own schema at package init; `ValidateOverlay` is the canonical enforcement point for overlays.

## Artifact topology

The base role spec ships with the product. A repo does NOT write its own role spec; it may add a **thin overlay** at `.fishhawk/operator.yaml`. Procedure improvements discovered in any repo flow back into the product's default spec (file an issue), so every deployment benefits — this is the thinness rule, made structural by the overlay schema.

## Full role spec sections

| Field | Required | Shape | Meaning |
|---|---|---|---|
| `role` | yes | const `operator` | Role identity. v0 defines exactly one role. |
| `spec_version` | yes | enum `operator-role-v0` | Single-value enum per the versioning rules below. |
| `mission` | yes | non-empty string | Behavior posture in prose: distill don't relay; act only within delegation; page for everything else. |
| `gate_procedures` | yes | object, exactly the five keys | The playbook. Each key maps to a non-empty ordered list of prose steps. |
| `gate_procedures.pre_flight` | yes | string list | Checks before starting a run (clean main, daemon identity, committed spec changes). |
| `gate_procedures.plan_gate` | yes | string list | Verdict-awaiting, sweep reading, split-verdict arbitration, amendment discipline. |
| `gate_procedures.implement_review_gate` | yes | string list | Concern routing via fixup, waive discipline, false-positive handling. |
| `gate_procedures.merge_ritual` | yes | string list | Checks-green → approve → merge → post-merge walk sequence. |
| `gate_procedures.recovery` | yes | string list | Failure-category playbook (resume vs retry vs page). |
| `escalation.always_page` | yes | string or string list | Conditions that always page the human — either a passthrough reference to the workflow spec's `operator_agent.must_page_human` or an explicit condition list. Posture is fail-closed. |
| `escalation.page_format` | yes | non-empty string | What a page contains (distilled summary, never raw event streams). |
| `conventions` | no | object: snake_case key → prose value | Named working conventions. The section overlays merge into. |
| `forbidden` | yes | non-empty string list | Actions the role must never take, regardless of delegation. |
| `orchestration` | no (`x-intended-required`) | object, exactly `remit` / `delegation` / `reading_results` | The orchestration remit (ADR-097 D1): what the driver does, what it delegates to specialist jobs, and how it reads their results. Optional within v0; the shipped default always carries it. See [Orchestration remit](#orchestration-remit-adr-097-d1). |
| `orchestration.remit` | yes (within `orchestration`) | string list | Ordered remit steps: read gates, decide and disposition, dispatch/merge/page, do NOT perform evidence work inline, and remit-not-fence. |
| `orchestration.delegation.<kind>.when` | yes, for each of the six kinds | non-empty string | The situation that calls for requesting that specialist-job kind. |
| `orchestration.delegation.<kind>.read` | yes, for each of the six kinds | non-empty string | How to read that kind's result. |
| `orchestration.reading_results` | yes (within `orchestration`) | string list | The wait, the verdict, provenance (`runner_attested` vs `bearer`) and how to cite a result. |

Every object level is `additionalProperties: false` — the surface is closed; new sections are additive schema changes within v0.

**Reviewer-reject classification is read from config, not judged.** In the `implement_review_gate` and `escalation` procedures, the advisory-vs-hard line on a reviewer reject is resolved from the workflow spec's `operator_agent` contract, not from per-run operator judgment. The mapping is the [decision-class taxonomy](./workflow-v0.md#operator-agent-delegation-v05): an **advisory** agent reject (agent + human reviewers) is non-blocking and routes back through `may_route_fixup` / `convergent_concerns` (legible token `advisory_reviewer_reject`, v0.7+); a **gating** agent reject (agent-only) fires `gating_reviewer_reject` and pages (the legacy bare `reviewer_reject` resolves to this gating sense for back-compat); a **human** reject arrives as `plan_rejection` and pages. The run's resolved class is surfaced on the `GET /v0/runs/{id}` delegation block as `reviewer_reject_class`, so the operator agent reads it rather than re-deriving the authority. Authority is the ADR-027 `planreview.ResolveAuthority` semantics, unchanged. The interactive operator prompt that asks a human to classify the reject is a fallback **only** when no `operator_agent` contract governs the run (the fail-closed default, where every judgment pages).

**Per-stage model selection is read from config, not judged (#1421).** The operator agent's authority to choose each stage's model is declared in the workflow spec's `operator_agent.model_policy` contract (scenario A: an operator agent pinned to a frontier model decides each stage's model), not from per-run operator judgment. It reads the resolved policy from the `GET /v0/runs/{id}` delegation block (`delegation.model_policy`: `strategy`, per-stage `defaults`, and the `allowed` set) and **applies** it through the existing per-stage model override channels (#1416) — bounded by, never widening, the deployment per-adapter allow-list. This is declarative only: the backend resolution ladders are unchanged, so an absent `model_policy` leaves model selection byte-identical to today. See the [`model_policy` reference](./workflow-v0.md#operator-agent-delegation-v05).

## Orchestration remit (ADR-097 D1)

The shipped default carries an `orchestration` section (ADR-097 D1, #4301): the driver **reads gates, decides and dispositions, dispatches, merges and pages**, and does **not** perform evidence work inline. Counterfactual batteries, fan-in builds, cross-run overlap analysis, inventories, plan cross-checks against the tree, and ADR/issue drafting go to the matching specialist job via `fishhawk_request_specialist_job` ([`specialist-job-v1.md`](./specialist-job-v1.md)); the driver carries the job's conclusion plus its audit reference, not the bulky evidence.

- **`remit`** — the ordered procedure steps above.
- **`delegation`** — a recipe keyed by EXACTLY the six specialist-job kinds (`counterfactual_battery`, `fanin_build`, `overlap_scan`, `plan_crosscheck`, `inventory`, `draft`). Each recipe is `{when, read}`: when to request that kind and how to read its result. The key set is closed in the schema in both directions, and `TestDefaultRoundTrip` pins it equal to `specialistjob.AllKinds`, so a new kind without a recipe fails verify.
- **`reading_results`** — wait on the returned `next_step` with `fishhawk_get_specialist_job` (a stale job means the runner died); `pass` / `fail` / `inconclusive` is evidence, not a gate verdict; only a `runner_attested` result is `blocking_eligible` (ADR-089 D4) and a `bearer` result is advisory; cite the `job_id` and the `specialist_job_completed` sequence in the disposition or page.
- **A remit, not a capability fence.** The operator keeps its read scopes, so inline evidence work is a playbook deviation, never a permission error. The section adds no permission, scope or gate; authority still lives in the workflow spec's `operator_agent` knobs.
- **`next_actions` names the jobs.** The MCP next-step surfaces suggest the matching specialist-job request where they used to suggest inline evidence work (the supersede arm, the reject-without-concern advisory and the fix-up-recovery advisory; see `backend/internal/mcpserver/README.md` § "Specialist jobs").
- **Procedure, so overlays cannot touch it.** `orchestration` is a structurally excluded procedure field (see the thinness rule below): an overlay can neither override it nor null it out.

## Campaigns under the operator_agent contract

A **campaign** (ADR-047 / #1437) drives a whole epic's child issues as a dependency-ordered batch of runs (the lifecycle is narrated in [`ARCHITECTURE.md` §4.3](../ARCHITECTURE.md)). The operator role's relationship to a campaign is the SAME delegation it has to a solo run — authority is still entirely in each run's workflow-spec `operator_agent` knobs, never re-derived per campaign:

- **Auto-drive is the delegated knobs applied at scale.** The campaign driver's per-run gate action (E25.6) acts on a run gate only when the delegated knob's condition is met AND the real gate state independently matches (double-gated, fail-closed to observe-only) — the same `may_approve` / `may_route_fixup` / `may_retry` / `may_merge` semantics a solo operator agent applies, taken under the campaign actor identity (subject `operator-agent/campaign`, stamping `actor_kind=agent` exactly like every other delegated action — see [Identity and token issuance](#identity-and-token-issuance-d4)).
- **A `must_page_human` condition PAGES, it never acts (E25.7).** When a run hits a judgment point the contract flags `must_page_human` (`reviewer_reject`, `requirement_arbitration` — the same `escalation.always_page` posture as a solo run), the driver REFUSES the gate, pauses the item (and, under `pause_campaign`, the whole campaign), and pages the human/operator-agent with a distilled hand-off. The paged judgment is handled by the human or the operator-agent under delegation, exactly as a solo run's page would be.
- **Resume is the operator's explicit hand-back, never derived.** After the paged cause is resolved, the operator-agent resumes the campaign via `POST /v0/campaigns/{id}/resume` (or `fishhawk_resume_campaign`); a paused campaign is sticky (a sibling settling can never auto-unpause it). Resuming to mask an unresolved `must_page_human` cause is forbidden by the campaign procedure.

The campaign-scoped operator procedure (poll `fishhawk_get_campaign_status`; handle the distilled page; then `fishhawk_resume_campaign`) lives as the `conventions.campaign` entry in the shipped default spec, **not** as a new `gate_procedures` key — per the thinness rule, `gate_procedures` stays the closed five keys and named procedures that don't expand the closed set go under the open `conventions` map. Cross-references: the [`operator_agent` delegation knobs](./workflow-v0.md#operator-agent-delegation-v05) the auto-driver reads, and [`ARCHITECTURE.md` §4.3](../ARCHITECTURE.md) for the driver/pause/page/resume realization.

## Overlay contract (`.fishhawk/operator.yaml`)

The overlay may ONLY:

- **`knob_presets`** — named preset selection (snake_case key → preset name). The key shape is reserved here; preset values and their evaluation against `operator_agent` knobs are #1026's scope and may tighten additively within v0.
- **`conventions`** — local merge-ritual specifics and escalation contacts/channels, merged into the base spec's `conventions`.
- **`work_management`** — opaque pointer to the repo's work-management config (#1005/#1012).
- Identity fields: `spec_version` (required — names the base spec version the overlay targets) and optional `role`.

Example: [`examples/operator-role-overlay-example.yaml`](examples/operator-role-overlay-example.yaml).

### Thinness rule

Procedure fields (`mission`, `gate_procedures`, `escalation`, `forbidden`, `orchestration`) are structurally excluded from the overlay (an override of `orchestration` and a `null` that tries to remove it are both rejected): each is declared in the overlay schema with an always-failing `not` subschema whose `$comment` carries the rule text, so a violation's validator output names the rule — not just "additional properties not allowed". Draft 2020-12 treats `$comment` as an annotation (core spec §10.3, same basis as the repo's `x-intended-required` convention), so the embedded text is safe for all validators. The Go side (`operatorrole.ValidateOverlay`) returns a dedicated `*ThinnessError` naming the offending field: overlay may only set knob presets, local conventions, and the work-management pointer; procedure belongs in the product — file an issue.

Escalation **contacts and channels** are conventions and go under `conventions`; the `escalation` section itself (paging conditions and format) is procedure and stays in the product.

`.fishhawk/operator.yaml` must be a **single YAML document**: `ValidateOverlay` rejects a multi-document stream outright, since only the first document is schema-validated and a trailing document could otherwise carry procedure fields past the thinness rule.

## Identity and token issuance (D4)

A deployed operator-agent role instance acts under its own API token, never a human's. The token subject follows the convention:

```
operator-agent/<role-spec-version>      e.g. operator-agent/operator-role-v0
```

- **Issuance**: `fishhawkd token issue --subject operator-agent/operator-role-v0`. The default operator scope set (#526: `read:runs`, `read:audit`, `write:runs`, `write:approvals`, `write:stages`, `write:deploy`, `write:campaigns`) applies unchanged — the subject carries no `mcp:` prefix and the convention introduces no new scopes. Authority remains entirely in the workflow spec's `operator_agent` delegation knobs.
- **Pattern validation**: issuance rejects a subject carrying the `operator-agent/` prefix (or the bare string `operator-agent`) whose suffix is not a recognized role-spec version (currently exactly `operator-role-v0`, the same single-value set the schema's `spec_version` enum pins). Non-prefixed subjects are unaffected. Validation is issuance-time only — no read path validates subjects, so a version bump strands no existing token. Go implementation: `operatorrole.ValidateTokenSubject` / `operatorrole.IsTokenSubject`.
- **Audit attribution**: every delegated-action audit entry (`approval_submitted`, `stage_fixup_triggered`, `concern_waived`, `stage_retried`, `stage_override_retried`, and the bearer-auth PR-report appends) records `actor_subject` = the acting token subject, and selects `actor_kind` from it: `agent` when the subject carries the `operator-agent/` prefix, `user` for every other subject (human tokens, GitHub logins). A role-instance action and a human action on the same run are therefore distinguishable on the chain. The `delegated: "<rule>"` payload field (#1026) is an independent signal — it names the condition that authorized a delegated action, while `actor_kind` names who acted; a non-delegated action by the role token still records `agent`.

## Versioning

- `spec_version` is a required, single-value enum (`operator-role-v0`), matching the `version` / `plan_version` convention.
- The `$id` URL pins the version (`operator-role-v0.schema.json`); the canonical filename stays `operator-role.schema.json`.
- Additive optional fields are permitted within v0 and require validator-test updates. A breaking behavior change bumps to `operator-role-v1` in a new schema file; validators carry every version forever.
- The shipped default is validated against the full schema at backend package init, so the product artifact can never drift from its own schema.

## See also

- ADR-040 (#997) — decision record: artifact topology (D1), delegation knobs (D2), parallel-track prerequisites (D3), identity + paging (D4).
- `docs/spec/workflow-v0.md` — where the `operator_agent` delegation knobs will live (#1026).
- `docs/METHODOLOGY.md` — autonomy tiers, which map to knob presets.
- [`watch-role.md`](watch-role.md) — the officer of the watch's role spec (ADR-151): a separate role surface with its own schema and shipped default, and no overlay.
