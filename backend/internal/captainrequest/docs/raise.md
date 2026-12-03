# Captain-request Desk: the raise

`Desk.Raise` (`raise.go`) implements the raise rules in [ADR-159](../../../../docs/adr/159-captain-requests.md) D1 (ID allocation) and D4 (raise serialization, collapse, topic, supersession and the store-owned predicates), plus the D2 per-subject cap and the D5 rule that references resolve in scope. The package contract is in [`../README.md`](../README.md). The chain and projection are described in [`store.md`](store.md), and the Desk, its lock keys and the terminal transitions in [`terminal.md`](terminal.md).

## API

`Raise(ctx, RaiseParams{AccountID, Actor, Input})` returns `(*RaiseResult{Request, Collapsed}, error)`.

- `Input` is the raise body. `Raise` runs `ValidateRaise` on it again, so a body that did not come through `ParseRaise` must meet the same rules. A nil body returns `ErrInvalid`. `Raise` canonicalizes ID references (`d7` becomes `D7`) on a deep copy, so the caller's body is never modified.
- `Actor` needs a subject and a kind, or the raise returns `ErrInvalid`. The Desk does **not** check raise eligibility. The caller (#5934) derives the actor server-side and refuses ineligible subjects (D2) before calling `Raise`.
- `Collapsed = true` means the raise matched an open request and appended nothing. `Request` is that open request.

## Order

All of these steps run in ONE `postgres.WithTenant` transaction (READ COMMITTED), and every lock is held through commit:

1. Take `subjectLockKey(account, repository, subject)`.
2. Read the repository's captain-request entries from the **chain**, never from the projection, and fold them with the shared fold. Keep this subject's open requests.
3. **Collapse.** If an open request matches on every semantic field, return it with `Collapsed = true` and append nothing.
4. **Topic.** If the raise has a non-empty `topic` that equals an open request's topic, refuse with `captain_request_topic_open`, unless `supersedes` names that request.
5. **Supersedes.** Take the target's `requestLockKey` and re-read the target from the chain under that lock. Then refuse with:
   - `captain_request_not_found` if the target is unknown or in another repository;
   - `captain_request_not_raiser` if another subject raised it;
   - `captain_request_closed` if it is no longer open.
6. **Cap.** If the open count is at `Limits.Cap`, refuse with `captain_request_cap_reached`. A superseding raise is exempt.
7. **References and predicates.** Each reference must resolve in the request's account and repository, or the raise is refused `captain_request_reference_not_found`. A predicate that already holds is refused `captain_request_predicate_met`; the run and campaign predicates are read through the same source the evaluator's `Recheck` runs (`predicates.go`), and a source error refuses the raise with that error (fail closed). An `expires_at` beyond the horizon is refused `captain_request_invalid` with rule `beyond_horizon`.
8. Take `allocLockKey(account, kind)`. Set number = `MAX(number) + 1`, read from the **chain**. Append `captain_request_raised`.
9. When superseding, append the target's `captain_request_retired` as the system actor `system:captain-request`. It records predicate `superseded`, `superseded_by` set to the new ID, and the new raised entry's sequence as evidence.
10. Project each request the raise appended for. The projection is the monotonic `Store.Upsert` of the row the fold derives after the append.
11. After the transaction committed, when superseding, fire the Desk's request-terminal observer for the target, so the evaluator's `request_closed` cascade runs in its own transactions holding none of these locks ([`evaluate.md`](evaluate.md)).

No refusal appends anything. The `afterRaisedAppend` test hook runs after **every** append, so a failure at that point shows that the raised and retired entries commit or roll back together.

## Lock order

The order is **subject → target request → alloc → audit partition** (D1, D4). The partition lock is taken inside `audit.AppendGlobalChainedTx`. The terminal operations take **request → partition**. No path takes these locks in any other order. Two further facts rule out a deadlock:

- No path holds the alloc lock while it waits for a request lock. (A superseding raise holds the target's request lock while it waits for the alloc lock; that is the documented order, not an inversion.)
- No path holds the partition lock while it waits for a request lock.

`TestDesk_Raise_LockOrderRequestBeforeAllocAndPartition` observes both facts: with either inverted, PostgreSQL reports SQLSTATE 40P01.

## The sole controls (approval condition C2)

The subject lock and the chain read taken under it are the ONLY collapse, topic, cap and allocation-scope controls. Supersession is a terminal transition of its target. Its ONLY ordering control is the target's request lock plus the chain re-read under that lock: the chain check and the request lock are the sole controls. The projection is never read to admit or refuse a raise. A missing or stale row is overwritten by `Upsert`, and no projection state can produce `captain_request_closed` or `captain_request_not_found`.

Under READ COMMITTED, each statement takes a new snapshot. A raise that has acquired its subject lock therefore sees every committed raise in its scope. A concurrent answer, withdrawal or dismissal can only close requests, so a stale read can cause a stale refusal but never an extra admission. The target re-read under its lock is what makes a superseding raise lose to an answer that committed first.

## Rules

- **Collapse** compares these fields, in this order, as canonical JSON: kind, `topic`, question or step, options (labels and recommended flags), command, `detail`, blocks and `retire_when`. An absent list and an empty list are equal. `seat_label` and `supersedes` are not compared. Collapse is scoped to one account, repository and subject, and only an open request can be a collapse target. Collapse is checked before the topic, supersession and cap rules.
- **Topic.** An empty topic never conflicts. The same topic under another subject or in another repository does not conflict either.
- **Cap.** The count is this subject's open requests in this repository, from the fold. A superseding raise is admitted at the cap, because the open count does not change.
- **References (D5, approval condition C7).** These references resolve in the request's account (`IS NOT DISTINCT FROM`, so the untenanted partition matches only NULL) **and** repository:
  - every `run` and `campaign` reference, in `blocks` and in `retire_when` (`run_merged`, `run_terminal`, `campaign_terminal`), resolves against `runs` / `campaigns`;
  - every `request` reference, in `blocks` and in `retire_when` (`request_closed`), resolves from the chain.

  An unknown reference and one in another account or repository get the same refusal. `issue` and `pull_request` blocks are display references and are not resolved.
- **Predicates already met (D4: "a predicate already true at raise is refused").** These are refused with `captain_request_predicate_met`, and nothing is appended:
  - `expires_at` at or before now;
  - `request_closed` on a terminal request;
  - `request_closed` on the request this raise supersedes, which this transaction retires;
  - `run_terminal` on a run in a terminal state, `run_merged` on a run whose own chain carries merge evidence, and `campaign_terminal` on a terminal campaign, each read through its source in `predicates.go`. A succeeded run with no merge evidence does not meet `run_merged` and is admitted. A source error (an unknown state) refuses the raise with that error.
- **Canonical run and campaign refs.** `Raise` stores each `run_merged`, `run_terminal` and `campaign_terminal` ref in `uuid.UUID.String()`'s lower-case form, so the evaluator's JSONB containment matches it. Mixed-case and lower-case refs to one run therefore also collapse.
- **Horizon.** An `expires_at` more than `Limits.ExpiresHorizon` (30 days) past the Desk's clock is refused with `ErrInvalid` and `FieldError{Rule: "beyond_horizon"}`. An `expires_at` exactly at the horizon is admitted.
- **Allocation (D1, approval condition C3).** There is one counter per account and kind, shared across every repository and subject. `maxNumber` takes `MAX((payload->>'number')::bigint)` over `captain_request_raised` entries. The guard `^[1-9][0-9]{0,17}$` in the same `WHERE` skips any malformed number, so the cast cannot fail. A truncated projection does not reset the counter.

## Unreachable defensive branches

`ValidateRaise` has already checked the grammar of `supersedes`, every request reference and every `expires_at`. The `ParseID` and `AtTime` error branches in `lockTarget`, `resolveRequest` and `resolveReferences` therefore cannot be reached through `Raise`. They stay as fail-closed guards, and no test reaches them.

## Controls

Each mutation below was applied to the control's body, the named test was run and observed RED, and the file was restored byte-identical (checked with `cmp`). The race tests were run with `-race`. Their barriers release once every other participant has arrived at the hook, has returned, or is observed waiting on the lock in `pg_locks` (`granted = false`). A 5 s backstop applies, and it never fired on correct code (approval condition C5).

| Control | Test | Mutation → observed |
|---|---|---|
| subject lock (collapse) | `TestDesk_Raise_ConcurrentIdenticalCreateOne` | drop the subject lock → 8 concurrent identical raises got D1…D8 instead of D1 |
| subject lock (cap) | `TestDesk_Raise_ConcurrentAtCapBoundary` | drop the subject lock → 6 raised entries and 6 admitted, want 3 |
| alloc lock scope | `TestDesk_Raise_ConcurrentDistinctIDsAcrossSubjectsAndRepos` | add the subject to the alloc key → both raises allocate D1, and the second fails with a duplicate ID |
| collapse | `TestDesk_Raise_CollapseIdentical` | delete the match → the topic-less identical raise appends (3 raised entries, want 2) |
| collapse fields | `TestDesk_Raise_ChangedFieldDoesNotCollapse` | drop `detail` from the key → the changed-detail raise collapses |
| collapse scope: subject | `TestDesk_Raise_CollapseScope` | drop the subject filter → another subject's raise collapses |
| collapse scope: open only | `TestDesk_Raise_CollapseScope` | drop the `Open()` filter → the raise after a withdrawal collapses into the withdrawn request |
| topic | `TestDesk_Raise_TopicOpenRefusedUnlessSuperseding` | delete the check → the conflicting raise is admitted |
| empty topic never conflicts | `TestDesk_Raise_TopicOpenRefusedUnlessSuperseding` | treat `""` as a topic → the second topic-less raise is refused |
| cap boundary | `TestDesk_Raise_CapAtLimitAndOneOver` | `>=` → `>` → the fourth raise is admitted |
| collapse before cap | `TestDesk_Raise_CollapseCheckedBeforeCap` | cap check moved first → `ErrCapReached` |
| superseding cap exemption | `TestDesk_Raise_SupersedingAtCapAdmitted` | remove the exemption → `ErrCapReached` |
| supersession atomic | `TestDesk_Raise_SupersessionAtomic` | commit the retirement in its own transaction → the failed raise leaves 1 terminal entry on the chain |
| supersede: target open | `TestDesk_Raise_SupersedingLosesToAnswer` | delete the `!t.Open()` refusal → the raise is admitted, and the chain holds 2 raised entries |
| supersede: re-read under lock | `TestDesk_Raise_SupersedingLosesToAnswer_Racing` | read the target before its lock → 2 raised and 2 terminal entries on the chain |
| supersede: raiser only | `TestDesk_Raise_SupersedeOtherSubjectOrRepoRefused` | delete the subject check → another subject's supersession is admitted |
| references: repository | `TestDesk_Raise_ReferencesResolveInAccountAndRepo` | drop `AND repo = $3` → the other repository's run is admitted |
| references: account | `TestDesk_Raise_ReferencesResolveInAccountAndRepo` | drop the account predicate → the other account's run is admitted |
| references: request in blocks | `TestDesk_Raise_ReferencesResolveInAccountAndRepo` | skip the resolution → the other-repository and unknown requests are admitted |
| references: `request_closed` | `TestDesk_Raise_ReferencesResolveInAccountAndRepo` | skip the resolution → the other-repository and unknown requests are admitted |
| `expires_at` already met | `TestDesk_Raise_StoreOwnedPredicateMet` | delete the refusal → past and now are admitted |
| run and campaign predicates already met | `TestDesk_Raise_RunAndCampaignPredicateMet` | delete the `holds` → `ErrPredicateMet` branch → the failed-run, merged-run and cancelled-campaign raises are admitted, raised count rises → RED |
| source error fails closed | `TestDesk_Raise_PredicateSourceErrorRefuses` | ignore the source error → the unknown-state run's raise is admitted → RED |
| canonical UUID refs | `TestEvaluator_OnRunTerminal_RetiresRunTerminal` | skip `canonicalizeUUIDRefs` → the upper-case ref is stored → RED |
| post-commit supersession fire | `TestEvaluator_CascadeOnSupersession` | delete the call → the dependent stays open → RED |
| `request_closed` already met | `TestDesk_Raise_StoreOwnedPredicateMet` | delete the refusal → admitted, 3 raised entries |
| `request_closed` on the target | `TestDesk_Raise_StoreOwnedPredicateMet` | delete the refusal → admitted |
| horizon | `TestDesk_Raise_StoreOwnedPredicateMet` | delete the check → horizon + 1 s is admitted |
| re-validation | `TestDesk_Raise_RevalidatesAndCanonicalizes` | skip `ValidateRaise` → the one-option decision is admitted (and a nil body panics) |
| actor required | `TestDesk_Raise_RevalidatesAndCanonicalizes` | skip `requireActor` → an empty-subject raise is appended |
| canonical references | `TestDesk_Raise_RevalidatesAndCanonicalizes` | skip `canonicalize` → `supersedes: "d1"` is refused `ErrTopicOpen` |
| no write-through | `TestDesk_Raise_RevalidatesAndCanonicalizes` | canonicalize the caller's body → the caller's refs become `D1` |
| counter per kind | `TestDesk_Raise_AllocatesPerAccountAndKind` | count every kind as `decision` → A3, want A1 |
| counter on the chain | `TestDesk_Raise_CounterReadsTheChain` | read `MAX` from `captain_requests` → D1 is re-allocated (duplicate ID) |
| numeric `MAX` (C3) | `TestDesk_Raise_AllocatesPastNine` | compare as text in `maxNumberSQL` → D10 is re-allocated (duplicate ID), want D11 |
| target projection (cross-layer) | `TestDesk_LiveProjectionEqualsRebuildAndGet` | drop the target's `project` → the live row differs from the rebuild |
| lock order | `TestDesk_Raise_LockOrderRequestBeforeAllocAndPartition` | a blocker holds the target's request lock until the superseding raise is observed waiting on it in `pg_locks`, then takes a later lock. Take `allocLockKey` before `lockTarget` → the `alloc` row deadlocks (SQLSTATE 40P01) → RED; take the target lock after the raised append → the `alloc` and `partition` rows deadlock (40P01) → RED |
| lock order under load | `TestDesk_Raise_NoDeadlockUnderConcurrentSupersedeAndAnswer` | take the target lock after the raised append → RED, but through 2 terminal entries on the target (the mutation also loses the re-read under the lock); this load test never reproduced 40P01, which is why the deterministic row above exists |
