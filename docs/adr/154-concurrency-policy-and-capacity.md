---
id: ADR-154
title: "Concurrency limits: the workflow declares policy, the execution environment declares capacity"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5732
supersedes: []
superseded_by: []
amends: ["ADR-094"]
amended_by: ["ADR-161"]
applies_to: []
---

# ADR-154: Concurrency limits: the workflow declares policy, the execution environment declares capacity

## Context

The Captain asked how concurrency limits should differ between local and hosted runs. The starting bias was to declare everything in the workflow file, which does not work for a local run.

Much of the answer is already ratified:
- **ADR-094 D4.** The host capacity limit "is declared BY THE HOST, not the repository spec" (`docs/adr/094-resource-keyed-admission.md:75`).
- **ADR-094 A1 item 6.** "A repository spec cannot set a host-scoped group's limit", because that is a cross-repository trust boundary (`:163`).
- **ADR-094 A5.** One declarer per (account, host label): the host dispatcher (`:304`).
- **ADR-094 A6.** Declared values for the other host groups (`:364-367`).
- **ADR-115 A1 item 3.** `executor.verify.concurrency` is "a repository's statement about its own verify, a correctness bound" that composes with the host's resource bound (`docs/adr/115-parallel-stages-up-to-merge.md:272`).

Four gaps remain:

1. **The implement limit is a spec number on a shared host group.**
   - A spec's `concurrency: {limit: N}` sizes `local-implement:<host>` for its request, and defaults to 1 (`backend/internal/concurrency/concurrency.go:42`).
   - A fresh host declaration only lowers it: `min(spec, declared)` (`backend/internal/server/stage_concurrency.go:384-396`).
   - The group counts every repository's holders (`backend/internal/concurrency/store.go:95-105`). So one repository's number narrows a slot pool that every other repository on the host competes for.
   - This repository declares `limit: 3`, and its comment lists host prerequisites (`.fishhawk/workflows.yaml:641-656`).
2. **Capacity is set by hand.**
   - The shipped dispatcher reads `FISHHAWK_HOST_CAPACITY` and `FISHHAWK_HOST_IMPLEMENT_LIMIT` (`backend/internal/mcpserver/hostcapacity.go:108-145`).
   - ADR-094 A6 and ADR-104 A4 also decide `FISHHAWK_HOST_GROUP_LIMITS`, which is not yet built (#5661, #5662).
   - Nothing derives a value from measured resources. One container verify was measured at about 4.2 GiB and about 12 of 14 cores (`.fishhawk/workflows.yaml:641-651`). The VM size and swap observed on 2026-11-28 are operator-reported.
3. **No surface explains a governing limit.**
   - The marker reports the governing capacity and its source only when the legacy capacity field disagrees (`stage_concurrency.go:397-412`).
   - Run concurrency blocks do not keep that provenance.
   - `fishhawk_doctor` reports a value local to its own process (`backend/internal/mcpserver/onboard.go:394-428`).
   - The #5654 walk could not tell which side governed (#5672).
4. **A hosted run has no declarer.**
   - ADR-094 A5 item 7 defers it to a credential registered to the workspace (`094:325`).
   - Slot groups are "inert" for every runner kind other than local (`docs/spec/workflow-v2.schema.json:454`).

## Options

- **A. Everything in the workflow file.** One place to read. But every host would get the same number, and ADR-094 A1 item 6's trust boundary would be reversed.
- **B. Everything from the environment.** A repository would lose its correctness bounds and its chosen ceilings.
- **C. Split by owner (recommended).** The workflow owns repository policy, and the execution environment owns its resource and target limits. The effective admission satisfies both, and each surface names what bound it. This record decides the split and the reporting. The mechanism for a per-repository implement ceiling is left to a later amendment.

## Recommendation

**Option C.**

**D1. Who owns a limit.**
- **Repository policy.** A repository's statement that holds on any host. Examples:
  - a correctness bound: ADR-115 verify concurrency, or an exclusive external target;
  - a ceiling the repository chooses: how many of its implement stages may run at once, or ADR-150 `merge_queue.depth`.
- **Environment limits.** What the executing environment can hold.
  - Locally these are the host's resource limits (capacity, implement, verify) and its target limit (preview-target).
  - Each group keeps its own purpose. Preview-target protects a target's exclusivity (`094:404`); implement and verify bound the host's work.
  - The host's declarer declares them (ADR-094 A5, A6; ADR-104 A3, A4).
- **Product invariants.** ADR-092's per-base pass serialization, read with ADR-150 D3's one live pass per candidate, and ADR-152 (#5699)'s per-base merge ownership are neither. They are mandatory, and no workflow declares them.
- **The target state.** A workflow declares only repository policy: no host number and no host prerequisite.
  - Today one form still sizes the shared `local-implement:<host>` group from a spec: the bare `{limit: N}` shorthand, which resizes the group on an implement stage and adds it on any other stage (`094:192`; `backend/internal/server/stage_concurrency.go:268-269`). It is ADR-094 A5 item 5's spec value.
  - This is the remaining departure from ADR-094 A1 item 6. They stay as they are until the repository-ceiling direction below is decided.

**D2. A host-owned fallback for the implement limit.**
- fishhawkd gains `--default-host-implement-limit` (environment variable `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT`, an integer from 1 to 64). This amends ADR-094 A5 item 5's "There is no fishhawkd default for this limit" (`094:323`).
- The host value for `local-implement:<host>` is resolved in this order:
  1. a valid `host_implement_limit` in the fresh declaration (A5 item 1);
  2. otherwise the fishhawkd default. This covers a fresh declaration that omits the field, and a stale or dropped declaration.
- A set value outside 1..64 refuses fishhawkd start-up, as A5 item 2 (b) states for its sibling.
- This also amends A5 item 1's "an absent `host_implement_limit` leaves item 5's spec value" (`094:307`) and item 5's "Otherwise it uses the spec value, as today" (`094:319`). Both now read: otherwise `min(spec value, fishhawkd default)` when the default is set, else the spec value.
- A5 item 5's rule is unchanged: a host value caps the spec value, as `min(spec, host value)`, and never raises it. With neither host value, the spec value governs, or 1, as today.
- **Upgrade and rollback.**
  - The setting is opt-in and unset by default, so nothing changes until a host operator sets it.
  - Set it before upgrading the dispatcher, as A5 orders its sibling (`094:330`).
  - Remove the setting before reverting fishhawkd, as A5 states for `--default-host-capacity` (`094:331`).
  - The source column is additive and nullable. A reverted binary ignores it, and the migration is retained.

**D3. Every surface names the governing value and its source.**
- **Doctor.** ADR-094 A5 item 3 and A6 item 5 already require `fishhawk_doctor` to report the server's governing value and source (`094:317`, `:374`). This record extends that to every host group on the ladder, including D2's new rung, for the exact account and host label.
  - For implement, doctor reports D2's host ceiling and its source, or that no host ceiling is configured. It does not present that ceiling as any stage's effective limit.
  - Each stage's concurrency entry reports its own limit, resolved as `min(spec value, host ceiling)`, and its source.
- **The source vocabulary.** For integer-limit resolution it extends the existing enum (`declaration`, `fishhawkd_default`, `default`) with `spec`: the stage's declared value governs.
  - When the spec value and the host value are equal, the host source is reported.
  - ADR-094 A5 item 6 and ADR-100 are unchanged. ADR-100's controller, override and shadow reporting is outside this vocabulary, and an enforced controller value is never represented as an integer-ladder value or source.
- **Stale declarations.** A stale or dropped declaration is shown beside the fallback that governs.
- **Where the limit is recorded.** The slot row records the limit and source together at each queue evaluation and at admission.
  - A queued stage shows the pair from its latest marker evaluation.
  - A held stage keeps the pair from its admission, for that active episode.
  - An existing row whose source was never recorded reports it as unavailable. It is never reported as `default`, and never reconstructed from the current heartbeat.
- **Doctor's own value.** Doctor never presents a value computed in its own process as the governing one.
- This record contributes the read side of #5672.

**D4. Fallbacks belong to the environment.** ADR-094 A6's fishhawkd defaults and the built-in values are environment-side fallbacks, never repository policy. Each keeps its group's purpose.

**Directions, not decided.** Each needs its own amendment of this record, carrying amends ["ADR-094"] (ADR-113 D6).
- **A per-repository implement ceiling.** This would make a spec's implement limit a repository ceiling, and the shared host group environment-owned only. It closes D1's departure. The amendment must decide:
  - **Keying.** A built-in key that no spec can declare. `spec:<repo>:implement` collides with user-declared groups (`backend/internal/concurrency/concurrency.go:319-321`).
  - **Membership.** Every implement stage of the repository holds the group, so mixed workflows and captured versions agree on one ceiling (`docs/spec/workflow-v2.md:722`).
  - **FIFO.** A ceiling-blocked waiter does not hold the host group's FIFO line, as ADR-094 A4 treats a capacity-bound waiter (`backend/internal/concurrency/store.go:619-621`).
  - **The non-implement shorthand.** Its new meaning.
  - **Upgrade and rollback.** For live holders and queued sets (`store.go:503-510`).
  - **An undeclared ceiling.** The Captain leans towards "no repository ceiling, the environment governs". That reading is gated on ADR-115 D2's verify exclusion (#4655). Even then, only a repository that declares `shared` verify on the container path would run above 1. A failure to resolve policy is never "no ceiling".
- **Derived local sizing.** `fishhawk_doctor` may suggest values (ADR-115 D3, unchanged). Automatic derivation must sum implement gates, verify passes, specialist jobs and services together. It must also define its inputs, per-field precedence, the ADR-104 A3 item 2 handshake and a provenance field. Until then, the `FISHHAWK_HOST_*` variables are the only declaration.
- **A change record.** One audit row for each change of a governing host limit, from any source, written on change only.
- **Hosted capacity.** A hosted environment would declare through a credential registered to the workspace (ADR-094 A5 item 7). Whether that declarer is a host, the ADR-075 controller or a runner pool is for the hosted design (ADR-080 A1: hosted is beta). A workspace's budget or quota would be policy at account scope.

**Validation.**
- **D2 rungs.** With no fresh declaration, a fishhawkd default of 2 and a spec `limit: 3`, the stage admits 2, reported as `fishhawkd_default`.
  - With a fresh declaration of 4, it admits 3, reported as `spec`.
  - With neither host value, it admits 3, reported as `spec`.
  - With no spec limit and no host value, it admits 1, reported as `default`.
  - With a fresh declaration that carries `host_capacity` only, a fishhawkd default of 2 and a spec `limit: 3`, the stage admits 2, reported as `fishhawkd_default`.
  - **Counterfactual:** without the new rung, the first case admits 3 and turns RED.
- **D3, queued and admitted.** A queued stage and an admitted stage each carry every group's governing limit and source.
- **D3, stale declaration.** A stale declaration is shown beside the governing fishhawkd default.
- **D3, doctor.** Doctor's implement ceiling equals the server's host resolution. Two stages with different spec values under the same host ceiling report different effective limits.
- **D3, history.** A row held before the upgrade reports its source as unavailable. A declaration that changes between queueing, admission and a later read shows the pair for each point.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option C**, i.e. D1–D4 as stated in the Recommendation; the Directions are not decided. Q1 was not separately answered: the per-repository ceiling direction stands as written, recorded as the Captain's leaning, and ratifies nothing in it.

**Ratification question.**
- **Q1 (Directions).** Is the direction for the per-repository implement ceiling right: a built-in repository group, with an undeclared ceiling meaning "no ceiling" once #4655 ships and verify is `shared`? It is recorded as the Captain's leaning. An answer steers the later amendment and ratifies nothing in the direction.

## Consequences

- **The principle is settled.** A repository states its policy and each environment states its limits. The departure that remains is named, with the direction that closes it.
- **For this repository.**
  - The host prerequisites in the `limit: 3` comment in `.fishhawk/workflows.yaml` move to the host documentation (`docs/agents/operations.md`).
  - `scripts/dev` sets `--default-host-implement-limit` from the host's existing value, so a stale dispatcher no longer reverts the implement limit to the spec value.
  - Both are human-led edits.
- **Implementation.**
  - The fishhawkd setting and its rung (`stage_concurrency.go`).
  - The source column beside the slot limit.
  - Doctor's server read (#5615).
  - Schema and doc text, including the per-request capacity text at `workflow-v2.schema.json:454`.
- **Residuals.**
  - A host declaration is still client-supplied (ADR-094 Q1).
  - D1's departure remains until the ceiling direction is decided.
  - A session-spawned stage does not declare (ADR-104 A4).
  - Fairness across repositories is out of scope. Within one account and host label, admission follows ADR-094's FIFO and reservation rules with the A7, watch and campaign-hotfix promotions. There are no repository reservations and no bounded wait.
- **Relationships.**
  - This record amends ADR-094: A5 item 1's absent-field sentence, A5 item 5's "Otherwise" sentence and its "no fishhawkd default", and A5 item 3 and A6 item 5's doctor rungs.
  - ADR-104 and ADR-115 are unchanged.
  - Related: ADR-075, ADR-080, ADR-092, ADR-093, ADR-100, ADR-104, ADR-115, ADR-150, ADR-151 (#5697), ADR-152 (#5699); E114 #5612 (#5661, #5662, #5663, #5672); #4655.
- **Record metadata.** amends: ["ADR-094"]; supersedes: []; applies_to: []
