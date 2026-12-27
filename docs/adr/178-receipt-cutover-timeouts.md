---
id: ADR-178
title: "Handle receipt cutover timeouts when commit may be irreversible"
status: accepted
date: 2026-12-23
issue: https://github.com/kuhlman-labs/fishhawk/issues/6470
supersedes: []
superseded_by: []
amends: ["ADR-177"]
amended_by: ["ADR-179"]
applies_to: []
---

# ADR-178: Handle receipt cutover timeouts when commit may be irreversible

## Context

ADR-177 §2 (#6461) requires rollback on either cutover timeout. A final SQL check cannot guarantee rollback through lock release. [PostgreSQL 16.16](https://github.com/postgres/postgres/blob/REL_16_16/src/backend/access/transam/xact.c#L2108-L2180) records the commit before releasing the locks. In a disposable database for #6466 a third session took a database timestamp before each read of pg_locks. It matched the PID holding the granted table lock to the PID recorded with the committed observation. That backend held the same lock continuously from acquisition until transaction end. With an 80 ms statement timeout and deliberately delayed commit, it still saw the lock at 85.515, 80.537 and 80.956 ms from statement start in three trials. All three observations committed. The last positive sample in the control was at 42.092 ms. A writer's overall insert duration alone would not prove when the lock was released.

## Options

1. Keep an unconditional rollback guarantee. Refuse cutover on a platform that cannot provide it.
2. Accept a commit whenever the last SQL check passed. This leaves the actual writer pause unverified.
3. Require timely release for admission. Abort while possible, preserve any committed observation and block use when timely release is unproven.

## Recommendation

Adopt option 3. Amend only the timeout outcome and corresponding tests in ADR-177 §2 and Consequences. Keep both limits, the atomic observation and tracking requirement, the single-use authorization and all other conditions. Keep every ADR-176 (#6454) activation and recovery requirement. This amendment adds a proven timely cutover as a prerequisite to activation.

1. **Before exclusion.** The deployment authority durably reserves and consumes the authorization outside the database before the migration owner can submit the cutover. Record the attempt as unresolved, bound to the service, migration, unique observation ID and both authorized limits. An unresolved attempt blocks another installation, activation, receipt attachment and cleanup. Preserve the record independently across restart, restore and promotion. A missing record or incomplete history cannot establish success or allow a retry. The ADR-176 deployment authority designates the observer and records its identity with the attempt before submission. The observer supplies measurements only.

2. **Enforce both limits.** Start one elapsed-time measurement before submission, no later than the first possible writer exclusion or lock request. The acquisition limit runs through the last required lock, including writer drain. The total limit runs through release of every cutover lock blocking writers. Count queueing and installation. Once timely acquisition is proven, installation may continue past the acquisition deadline within the total limit. Any additional required lock must still meet the original acquisition deadline. Never reset either budget or grant extra time for commit. Each interval must end strictly before its own deadline. The migration owner must arm bounded lock and statement waits before submission, check both remaining budgets during acquisition and the total budget before returning from the installation statement, and enforce an independent deadline outside that statement. Stop when an applicable budget is exhausted or uncertain, cancel outstanding work promptly and roll back whenever still possible. Do not knowingly enter commit after a failed check. Cancellation, timeout, disconnect and a lost reply alone prove neither abort nor release.

3. **Prove the result.** Only the ADR-176 deployment authority may record a timely installation. Require durable evidence for the exact attempt of both bounds, the matching committed observation and uninterrupted tracking under ADR-177. Use conservative elapsed upper bounds from trusted clocks that include pauses, measurement uncertainty and gaps. Refuse an unbounded interval. The migration owner must separately capture completion of lock acquisition. The designated observer supplies the release measurements. For example, it can measure from before submission through a successful post-commit check in another session that all relevant locks have been released. Require matching attempt and backend identity.

   For an upper bound on release, take the end timestamp after the successful check returns and any probe locks are released. To prove a lock persisted through a deadline, timestamp before the confirming read and establish continuous ownership of that lock through the sample. Neither a final SQL timestamp nor commit visibility proves release. Prefer passive observation. If probing, use only bounded, nonblocking checks that cannot impede writers and release immediately. Include probe time through release in the total bound. A late check alone cannot establish the earlier release time.

   Independent confirmation of the committed observation remains mandatory. Activation, attachment and cleanup each require the authority's recorded timely installation for that exact observation in addition to all existing checks. Timely installation grants no activation permission.

4. **Reconcile without replacement.** The authority reconciles against complete authoritative history and independent evidence, including after restart, restore or promotion.

   - **Proven abort.** Only proof the attempt never committed and cannot commit permits retry, even after a timeout or overrun. Require a fresh authorization and identifier and all original prerequisites.
   - **Unknown outcome.** Keep the attempt unresolved until proven aborted or committed. Never replace an observation that may have committed.
   - **Committed.** Never repeat installation. Preserve the observation and continuous tracking, including after a late commit. If either bound was missed or remains unproven, block activation, attachment and cleanup. A delayed acknowledgment can be reconciled as timely only from durable evidence proving both original bounds. A known overrun cannot be cleared by remeasurement, operator waiver or a new baseline. Using a late observation or relaxing either limit for an existing attempt requires another ADR.

## Decision

Accepted by the Captain on 2026-12-23. Adopt option 3 as recommended.

## Consequences

An irreversible commit or slow rollback can hold writers beyond the authorized pause. The limits govern cancellation and admission. They cannot guarantee a physical release deadline. A deployment that requires that guarantee must decline cutover. A committed overrun or lost evidence may block receipt use indefinitely. Preserve existing rules for unrelated writes. This decision authorizes no deployment, grants or activation.

Require real PostgreSQL tests for each timeout while rollback is possible, proving no partial installation, consumed authorization and writer release. Exercise a delay after a successful final check with an independent waiting writer. Use an independent observer to establish that a specific blocking lock remained held at the deadline. Prove that a committed overrun retains its observation and tracking, cannot be retried and blocks activation, attachment and cleanup.

Separately refuse admission for visible commit with an outstanding lock, a partial probe, missing evidence for either bound and equality at either deadline. Use controlled timing evidence for exact equality. Test timely acquisition with installation finishing after the acquisition deadline but within the total limit, and refuse a later required lock that misses its original deadline. Reject release measurements from anyone other than the designated observer. Require the migration owner's separate acquisition evidence. Refuse each use after restore without the authority's matching timing record. Cover a timely control, lost acknowledgment, restore to a pre-observation backup, repeated reconciliation, a delayed acknowledgment with durable proof of timely acquisition and release, and a proven terminal abort after timeout followed by a fresh attempt. Test both database modes. Keep ADR-177's other tests.

- **Record metadata.** amends: ["ADR-177"]; supersedes: []; applies_to: []
