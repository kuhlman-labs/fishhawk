---
id: ADR-164
title: "Operator actions carry receipts, and one revision-bound read says what is true now"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6220
supersedes: []
superseded_by: []
amends: ["ADR-037", "ADR-077"]
amended_by: ["ADR-175", "ADR-177"]
applies_to: []
---

# ADR-164: Operator actions carry receipts, and one revision-bound read says what is true now

## Context

A run can outlive the operator session that started it, and a transport can lose a reply. ADR-163 (#6219) D2 tests this: a successor given only the run id must finish an interrupted run with no duplicate action, no decision on stale evidence and no unnecessary Captain page. Today the server cannot say whether an unanswered call took effect, and "what next" is computed outside the server. Tool projection and the lookout identifiers are decided separately in ADR-168 (#6224).

**What exists (origin/main 1030d9c5b).**
- **Idempotency is per endpoint, and inconsistent.**
  - ADR-037 decided "Idempotent dispatch" on the strength of `start_run`'s `idempotency_key` (`docs/adr/037-agent-facing-waits-follow-mcp-tasks-contract.md:37`).
  - `POST /v0/runs` answers a repeated (repo, key) with the earlier run, whatever the new body says (`backend/internal/server/runs.go:1857-1866`). The key's active scope is (repo, key), so two repositories in one account can hold the same key (`backend/internal/run/queries.sql:33-39`). The lookup sits after validation and before admission, so a replay writes no audit row (`runs.go:1831-1846`).
  - `POST /v0/runs/{run_id}/recover` (`fishhawk_resume_run`) shares that keyspace (`backend/internal/server/recover.go:289-302`; `backend/internal/mcpserver/resume_run.go:33`). A key first used by a start therefore replays the started run to a recovery call that names another parent.
  - In-place recovery of a decomposition child re-opens the child as its duplicate guard, so a replay fails the eligibility check instead of returning the first answer (`recover.go:588-605`).
  - `POST /v0/stages/{stage_id}/retry` (`fishhawk_retry_stage`) takes no key (`backend/internal/mcpserver/client.go:2947-2952`). After a lost reply, a re-call is refused because the stage is no longer failed, and the caller cannot tell its own success from another actor's.
- **Dispatch conflates a replay with a re-dispatch.**
  - `POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch` answers 200 `transitioned: false` for a stage already `dispatched`, as "the legal manual re-dispatch … the caller proceeds and re-spawns" (`docs/api/v0.openapi.yaml:22759-22761`).
  - `fishhawk_dispatch_stage` writes its attribution row best-effort before the marker (`backend/internal/mcpserver/dispatch_stage.go:590-610`). It proceeds on `transitioned: false` (`:612-617`), hands a queued 409 to a slot waiter (`:619-625`), and spawns from the MCP process (`:678`).
  - Its live-runner guard blocks only a `running` target and fails open on a read error (`backend/internal/mcpserver/host_dispatch_guard.go:195-199`, `:217-222`).
  - So a re-call after a lost reply can spawn a second runner. And a `running` observation does not say which dispatch started the runner. The reap path pins an attempt for exactly this reason: "a retried attempt is ALSO `running`" (`backend/internal/server/reap_failure.go:396-400`).
- **Partial precedents.**
  - A slot waiter sends a client-chosen `admission_nonce` to recognise its own admission after a lost response (`client.go:3367-3371`). It re-POSTs the marker every poll interval, and each POST refreshes the queue row's `last_seen_at`, which keeps the stage's place (`backend/internal/mcpserver/concurrency_slot.go:14-24`).
  - The reap probe returns live, dead or unknown, and never dead outside the local runner (`backend/internal/mcpserver/reap_stage.go:486-499`).
  - ADR-109's dispatch ledger: a unique violation means "already dispatched" and the forge is not called; a failed dispatch stays `dispatch_failed` (`docs/adr/109-merge-queue-owns-the-merge.md:46-50`). Its A1 releases an orphaned claim on forge evidence and leaves an indeterminate read visible in `next_actions` (`:104-107`).
- **`next_actions` is computed in the MCP process.** It is a pure, display-only function over data the tools already fetched (`backend/internal/mcpserver/next_actions.go:15-24`), and its first entry is "the suggested default" (`:79`). Staleness appears only in individual folds, such as merge-candidate staleness and review head mismatch (`:222`, `:934`). REST, the CLI and the Web UI do not compute it.
- **ADR-077 bounds `fishhawk_get_run_status`** at 32 KiB (`docs/adr/077-bounding-get-run-status-response.md:108`). A pointer returns at least the omitted content (`:121`). The MCP gate admits any authenticated caller to this read (`backend/internal/server/mcpscopes.go:105-112`). Some sources it could draw on are narrower: captain-request reads need `read:audit` and refuse run-bound tokens, lookout seats, watch seats and the host dispatcher (`docs/adr/159-captain-requests.md:242-247`).
- **Evidence has different bindings.**
  - A plan approval binds the plan revision and its scope. Plan-less adoption binds the exact PR head (`docs/adr/121-protected-judge.md:128-135`).
  - A `passed` verdict can transfer to a new head without a new pass, recorded as `merge_candidate_verdict_transferred` (`docs/adr/096-merge-candidate-verdict-transfer.md:44`, `:55`). The transfer surface is declared per repository (`docs/adr/124-verdict-transfer-surface-declaration.md:43-49`). ADR-142 keeps a scenario chain's classification (`docs/adr/142-merge-verification-after-scenario-commits.md:38`), and its results stay exact-head results (`:44`). ADR-157 selects a forge verdict only when no enforce-mode transfer exists (`docs/adr/157-forge-checks-satisfy-merge-candidate.md:84`). Neither is a transfer.
- **Each recovery verb answers one failure** (files under `backend/internal/mcpserver/`):
  - `fishhawk_reap_stage`: a stage stranded with no live runner (`reap_stage.go:260-272`);
  - `fishhawk_revive_run`: a terminal-failed run (`revive_run.go:57-66`);
  - `fishhawk_reconcile_reviews`: a round orphaned by a restart (`reconcile_reviews.go:61-66`);
  - `fishhawk_record_merge_observation`, then `fishhawk_reconcile_merge`: a recorded merge whose run is still held open (`merge_recovery.go:175-180`).

## Options

- **A. A runbook.** Document the recovery procedures. ADR-163 (#6219) D2's successor has only the run id, so this fails by construction.
- **B. Preconditions only.** Expected-state or expected-head compare-and-swap on each mutating verb stops a second effect. A refused replay still cannot tell its caller whether its own call landed, and unknown outcomes stay invisible.
- **C. Receipts, and one server-computed situation read (recommended).**

## Recommendation

**Option C.**

**D1. Receipts (amends ADR-037's "Idempotent dispatch" bullet).**
- **Verbs.** Receipts start with three verbs and their routes:
  - `fishhawk_dispatch_stage` (host-dispatch);
  - `fishhawk_retry_stage` (retry);
  - `fishhawk_resume_run` (recover).

  They also cover every verb that calls those routes, such as `fishhawk_run_stage` and `fishhawk_drive_run` (`v0.openapi.yaml:22746-22748`). Other mutating operator verbs adopt these rules by issue.
- **Wire name.** The client request id travels as the existing `Idempotency-Key` header and `idempotency_key` MCP argument, not `X-Request-ID`, which only correlates logs (`backend/internal/server/middleware.go:151-165`).
- **Key scope.** A receipted key is unique per (account, key). The repository is resolved from the target. The server reserves a key atomically, so concurrent identical requests get one decision: a concurrent caller receives the same receipt once it is decided. `start_run` is not receipted here and keeps its (repository, key) scope; its payload binding is Direction (a).
- **Lookup order.** The order is:
  1. authentication;
  2. authorization;
  3. request-shape validation;
  4. receipt lookup and reservation;
  5. mutable state preconditions, such as stage state and recovery eligibility;
  6. admission.

  A malformed request, and a 5xx before a decision, write no receipt. A replay therefore returns the first answer even after that answer changed the state the preconditions read.
- **Dispositions.**
  - `accepted`.
  - `queued`: the stage holds a place in a concurrency queue. A replay of the key returns the receipt's current state and does not queue the stage twice.
    - Slot-waiter continuation polls carry the receipt's attempt id, which supersedes `admission_nonce`. Each poll refreshes the queue lease and re-evaluates admission on that receipt. It writes no new receipt and does not fence the attempt.
    - On admission the receipt advances in place to `accepted`, which opens its spawn claim.
    - If the queue lease expires or the run turns terminal first, the receipt advances to `refused` with `slot_waiter_expired` (a new code).
  - `refused`, with its typed code. Only state and authority refusals reached after the lookup are receipted. Refusals for admission, capacity, rate or availability (429, 503, a parked admission) write no receipt, and can be retried under the same key.
- **The receipt.** Receipts are a table of their own with a unique (account, key) constraint. They are not derived from the audit chain. A receipt holds:
  - the key, or none;
  - the verb and target (run, stage), and the target's head at decision;
  - the actor;
  - a fingerprint of the caller-supplied payload;
  - the disposition;
  - the resulting state reference (state written, audit sequence);
  - for a dispatch, its attempt id;
  - the outcome (D2).

  It is written in the same transaction as the change, and the change's audit row names it.
- **Retention.** Keyed `accepted` and `queued` receipts are kept with the run's records. Unkeyed and refused receipts are deleted 30 days after the target run is terminal.
- **Replay and conflict.**
  - The same key, verb, target and payload returns the original receipt, marked `replayed: true`. Nothing is re-executed and no audit row is written.
  - The same key with another verb, target or payload is refused with 409 `idempotency_key_conflict` (a new code), and nothing is recorded. This applies in both crossover directions: a recover key held by a start, and a start key held by a recover.
  - **Legacy keys.** A key held by a run that was created by `start_run`, or before receipts existed, is never migrated into the receipt table.
    - A legacy replay resolves within (repository, creating verb, target). The creating verb is read from the run's provenance. A replay of that verb and target returns the run.
    - A match in another repository is neither a conflict nor disclosed.
    - Within the same repository, a new receipted key equal to a legacy key is a conflict.
  - Otherwise `start_run`'s replay rule is unchanged.
- **Unkeyed calls** also write a receipt. It cannot be replayed, but D3 lists it.
- **Dispatch attempts.**
  - **The attempt id.** An accepted or queued dispatch gets an attempt id (new). It is persisted with the receipt, before any attribution row, and carried through admission, the spawn arguments, the runner's reports and the reap.
  - **The spawn claim.** The receipt carries a spawn claim, exercisable only after admission. The process that will spawn the runner (the MCP process or a slot waiter) takes the claim by compare-and-swap before it spawns. It then reports the host, pid and time to the receipt. A replay returns the receipt, and the caller spawns only if it wins the claim.
  - **Fencing.** A runner report counts only for the attempt whose id it carries.
    - A replacement dispatch, under a new key, is admitted only after the earlier attempt is established unable to act. Either its claim was never taken and the replacement voids it by compare-and-swap, or the reap probe establishes the launched runner dead. A reap row alone proves neither.
    - Until then, the earlier receipt stays `unknown` and replacement is withheld.
    - Once replacement is admitted, the server refuses the earlier attempt's reports.

**D2. A receipt says what is known.**
- The disposition is always known. The outcome of an effect outside the server's transaction, such as a runner spawn or a forge call, is one of:
  - `observed`, with the evidence reference;
  - `failed`, with the evidence reference;
  - `unknown`, naming what is unknown and since when;
  - `none`, when the whole effect is the server's own.
- The server resolves `unknown` from evidence it already trusts, attributed by attempt id. ADR-109 A1 is the model.
  - A runner reporting `running` with the attempt id makes the outcome `observed`.
  - A reap whose probe established the runner dead makes it `failed`. A reap row alone does not.
- After a declared bound, a claim not yet resolved reads `unknown`, with remedies:
  - A claim never taken: "replay the key to take the claim", or "re-dispatch with a new key, which voids it".
  - A claim taken but unreported: "re-dispatch with a new key once the reap probe establishes the runner dead".
- Otherwise the receipt stays `unknown`, and D3 shows it with the remedy that applies. An inference is never recorded as `observed`.

**D3. One situation read per run (amends ADR-077).**
- **Where it is computed.** The server computes the situation beside the receipts and evidence bindings, so every surface and MCP build gets one answer.
  - REST serves it at `GET /v0/runs/{run_id}/situation` (new).
  - `fishhawk_get_run_status` embeds it as a `situation` block. It is not a separate tool, because a fresh operator needs one "where are we" read, not two.
  - `next_actions` becomes a projection of the situation's actions, so the two cannot disagree.
- **Visibility.** Each source's own visibility and containment rules are applied before any entry, count, recommendation or pointer is computed. ADR-159's captain-request rules are one example. A source withheld from the caller is named as withheld, never presented as empty.
- **Contents.**
  - **Revisions:** the current code head, and the approved plan revision and scope.
  - **Receipts:** the recent receipts.
  - **Open objections:** blocking concerns, holds and stops, pending scope amendments, clarifications and Captain requests. A `plan_defect` record (ADR-165 (#6221)) is one too.
  - **Evidence**, judged by the freshness rule below.
  - **A recommended action,** with the evidence it rests on.
  - **Alternatives:** every action the caller is authorized to take that would change the outcome. Each states what it consumes and what it changes. An action that needs authority the caller lacks is listed as owed by that role, for example the Captain, and is not offered as a call.
- **Freshness (the family's one definition; ADR-163 (#6219) and ADR-165 (#6221) cite it).** Evidence is valid for its governing binding:
  - for a plan approval, the plan revision and scope;
  - for a head-bound verdict or adoption, the head;
  - or a governing ADR-096 transfer, which reads `transferred` with its audit reference and its ADR-124 surface.

  ADR-142's scenario classification and ADR-157's exact-head forge verdict are reported under their own rules, never as transfers. Evidence is `stale` only when its binding no longer holds at the instant of decision. It is `unknown` when it records no binding. A mutating verb rechecks the governing binding when it acts, not only when the situation was read.
- **No forced action.** The recommendation leads the alternatives and never replaces them. A state the server cannot classify is reported as unclassified, as today (`next_actions.go:26-31`).
- **Bound (ADR-077).** The situation is the top tier of the ladder: every other field is elided first.
  - When the situation alone exceeds the budget, it returns a bounded summary: counts by kind, the revisions, the recommendation and the newest entries of each kind.
  - It also returns a continuation addressed to a snapshot of this read. The continuation returns the omitted entries as of that snapshot even after the run advances, under the same authorization.
  - An elided evidence item reads `unknown`, never current.

**D4. Recovery verbs name their failure.** Each recovery verb names the failure it recovers, in its description and in its situation entry. The situation offers a verb only while that failure is present. ADR-163 (#6219) D2's walks measure which verbs retire; this record does not decide it.

### Directions (out of scope here; require an amendment)
- **(a)** Payload binding for `start_run`, including scheduled and alert starts that reuse a key per window (`backend/internal/mcpserver/schedules.go:28`).
- **(b)** Requiring a key from agent operator tokens.
- **(c)** Automatic repair: the server performs a recovery verb's remedy itself. This needs a closed list of server-authorized repairs, each justified by the walks. A retry-safe operation can still require an operator. ADR-109 A1 is the precedent.

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D4 are adopted as written. The Directions are not decided.

## Consequences

- **Positive.**
  - A lost reply is recoverable by replaying the key or reading the receipt.
  - Exactly one process spawns a runner for an attempt, and an observation names its attempt.
  - A successor reads one bounded answer: what changed, what is stale, what blocks, and what each authorized action would do.
- **Cost.**
  - A receipt table with atomic reservation.
  - Attempt ids threaded through dispatch, spawn, report and reap.
  - The `next_actions` classifier moves to the server.
  - Situation snapshots kept for continuation.
- **Residual.**
  - An unkeyed call stays ambiguous to its caller, though visible.
  - A legacy key has no payload fingerprint, so it cannot detect a changed payload.
  - While the reap probe answers unknown, replacement stays withheld.
- **Relationships.**
  - Amends ADR-037 (D1) and ADR-077 (D3).
  - Consistent with ADR-096, ADR-121, ADR-124, ADR-142 and ADR-157, whose bindings D3 reads under each record's own rules.
  - ADR-109's merge dispatch ledger is unchanged; a receipt records a decision beside it.
- **Record metadata.** amends: ["ADR-037", "ADR-077"]; supersedes: []; applies_to: []
