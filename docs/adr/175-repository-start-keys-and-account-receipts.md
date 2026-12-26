---
id: ADR-175
title: "Define how repository start keys and account receipts interact"
status: accepted
date: 2026-12-19
issue: https://github.com/kuhlman-labs/fishhawk/issues/6436
supersedes: []
superseded_by: []
amends: ["ADR-164"]
applies_to: []
---

# ADR-175: Define how repository start keys and account receipts interact

## Context

ADR-164 D1 (#6220) gives start_run a repository key and recovery an account key. Issue #6233 must enforce both. A start and a recovery can have different account contexts for the same repository, especially when a target has no account. The legacy runs index is unique on repository and key (backend/internal/postgres/migrations/0011_runs_idempotency_key.up.sql, lines 25–27). Ordinary reads can see fewer rows under tenant policy (0057_row_level_security.up.sql, lines 35–39). Inserting a start without accounting for an existing receipt could hide an earlier recovery or let the second verb act.

## Options

1. Check only the caller's account. This avoids testing other partitions but a start under a different identity can take the repository key after a recovery.
2. Reserve every key globally. This makes unrelated repositories interfere and changes existing start behavior.
3. Keep both scopes and require a repository-local conflict between a legacy key and a receipt. Reveal only a generic conflict when the exact repository and key are occupied.

## Recommendation

Adopt option 3. Amend ADR-164 D1 for the intersection of start_run and legacy keys with receipted recovery in #6233. Leave payload binding for starts, dispatch attempts and other verbs to their existing decisions.

1. **Identity.** Authenticate, authorize the operation and repository or target, then validate the request before any lookup. Resolve the repository from the authorized operation. Use the same repository and key equality as the existing start index and request handling. For a recovery use the authenticated account after target authorization, including for an accountless target. An authorized identity with no account uses one distinct local partition. Missing or failed identity resolution never selects it. Treat a target without an account separately from a caller without one.
2. **Keys.** Starts and older keyed runs retain their repository scope and provenance. Never backfill them. A new receipted recovery uses the receipt alone for its key. Do not also populate the legacy runs key. A receipt occupies its account and key across repositories. Two accounts may hold distinct receipts under the same key, even in one repository, subject to independent target authorization and state checks. A legacy key and a receipt must never coexist for the same repository and key.
3. **Decision.** Resolve keyed replay and conflict after authorization and shape validation, before mutable preconditions or admission, including in-place child recoveries. A valid legacy replay takes precedence over an unrelated receipt in another repository. A start checks only the requested repository and key. Replay an authorized matching legacy start under the existing rule. An older recovery or any retained recovery receipt in this repository conflicts, regardless of account. A receipt in another repository has no effect on a start. A recovery first resolves any legacy key in the target repository. Only recovery of the same immediate parent can replay a legacy recovery. A different verb or target conflicts. Otherwise apply D1 to the caller's exact account and key across repositories. A matching receipt replays, a mismatch conflicts, and a miss permits a fresh decision. Other accounts' receipts never supply or block a recovery. Authorize every returned result again. Never project a hidden result. A caller who cannot read an occupied legacy binding gets the same generic conflict regardless of its verb or target. For a visible matching binding with a separately protected result, enforce the ordinary result access check before replay. Treat impossible duplicate or inconsistent bindings as an error and do no work.
4. **Visibility.** After authorization a caller can learn that an exact repository and key cannot be used from the generic 409 idempotency_key_conflict. This deliberately permits that limited inference even when the occupant is otherwise invisible. Reveal no occupant identifier, account, count, verb or disposition. Never expose a listing or a separate existence probe. Keep tenant filtering on all evidence reads. Use a narrow database enforcement operation with fixed predicates for each writer. Its only caller-supplied inputs are the authorized repository and key. For a fresh start test for any legacy binding or retained receipt there. For a recovery test only for a legacy binding there, then resolve receipts within the caller's exact partition. The operation may consider hidden rows solely for this check, returns only free or occupied on success and is unavailable to read paths. Apply the same authorization rules with and without tenant filtering. Resolve authorized matches through ordinary scoped reads. Distinguish a conflict on an inaccessible binding from a visible match requiring separate result authorization. Return identical outcomes with both database modes. No new cross-account read grants or weakened row policies. If enforcement or lookup is unavailable, fail before effects with retryable HTTP 503, no receipt or admission. Never treat filtered absence as proof that the repository key is free.
5. **Concurrency and rollout.** Serialize reservation, decision and expiry over intersecting repository and account keys across start and recovery writers. Include scheduled and alert starts using these keys. Preserve D1's transaction, replay, refusal and retention rules. A retained keyed refusal occupies the key until its required deletion. Release its occupancy atomically on expiry. Replays and conflicts create no new run, receipt or audit entry. First deploy a compatible release that enforces both key scopes on all writers with new receipt creation disabled. Before first activation only, keep legacy recovery behavior. Once active, persist the activation state across rollback. Compatible writers must still honor all live bindings. If unable to record a required new decision, refuse it before effects with retryable HTTP 503. Before activation, verify the deployed versions and fence or drain every older writer including in-flight calls by a deadline at most 15 minutes after fencing begins. Before fencing, the deployment operator records the deadline and writer inventory in the rollout record. Require timestamped confirmation there of every writer stopped, fenced or compatible before that deadline. Abort activation on timeout or incomplete proof. Prevent incompatible writers from starting or resuming writes, including on restart, failover or rollback. Keep this compatible release as the rollback floor after activation. Lowering that floor requires a superseding ADR and proof that every existing receipt remains honored. Never discard retained receipts for rollback.

## Decision

Accepted by the Captain on 2026-12-19. Adopt option 3 as recommended.

## Consequences

An authorized caller can infer occupancy by trying a known key. Operators should use unrelated opaque keys. A retained refusal can block a start in another account for that repository. Rollback to a pre-activation writer can remain unavailable indefinitely. The same key remains usable for independent starts in different repositories. A prior start in repository A and a receipt in repository B can both replay. No global lookup is exposed.

Require real database tests with tenant policies enforced, both arrival orders and concurrent operations. Exercise two accounts, accountless callers and targets, multiple repositories, legacy provenance, reauthorization, retained refusals, expiry, unavailable enforcement, retries and rollback. Check identical visibility decisions in both database modes, failed activation with an old writer still running and concurrent start during expiry. A restarted incompatible writer must be unable to write after activation, including after failover or rollback. Verify no execution effects from both start and recovery for the same repository key while either binding is retained, at most one execution effect per independently scoped binding and none for a retained refusal. Verify unchanged authorized replays, independent starts and no disclosure beyond the stated conflict.

- **Record metadata.** amends: ["ADR-164"]; supersedes: []; applies_to: []
