---
id: ADR-179
title: "Run the receipt cutover from an administrative command"
status: accepted
date: 2026-12-26
issue: https://github.com/kuhlman-labs/fishhawk/issues/6511
supersedes: []
superseded_by: []
amends: ["ADR-177", "ADR-178"]
applies_to: []
---

# ADR-179: Run the receipt cutover from an administrative command

## Context

ADR-177 §2 (#6461) requires the receipt cutover to happen "in one atomic migration" with externally authorized inputs: the database service, a unique observation identifier and two time limits. ADR-178 (#6470) requires the deployment authority to consume that single-use authorization before submission, and the migration owner to enforce both limits from one clock started before submission.

ADR-006 (#70) defines migrations as numbered SQL files applied by `fishhawkd migrate` at deploy time. `migrate up` applies every pending file to the configured database. A numbered file cannot meet those requirements by itself:

- It has no inputs. It runs the same way on every deployment, including new installs and disposable databases without an authorization.
- The migration tool commits its journal marker separately, before and after the file. A cutover that aborts on a timeout leaves the journal dirty and stops later migrations until someone repairs it. A cutover that commits can also be left marked dirty.
- Some deployments retry the migration job by themselves. The migration journal prevents reapplying a completed file and blocks progress while dirty, but it does not enforce single-use authorization.

#6504 adds the observation table with inserts blocked. The installer that writes the observation and attaches tracking cannot be planned until this is settled.

## Options

1. Make the cutover a numbered migration that reads its inputs from connection settings. Where they are absent it must either fail, which blocks later migrations on every unauthorized deployment, or skip, which records a cutover that did not happen.
2. Install a dormant owner-only database routine in a numbered migration and call it later with the inputs. Every database then holds a callable routine that lifts protections. Deployments where the application and the migration owner share one login cannot keep the application from calling it. One call also cannot give lock acquisition and installation separate statement timeouts.
3. Run the cutover from an explicit `fishhawkd` administrative command, as one owner transaction with the inputs. No callable cutover routine stays in the database. The schema then differs between databases at the same migration version, depending on whether the cutover ran.

## Recommendation

Adopt option 3. It amends three records narrowly. ADR-177 §2's "one atomic migration" becomes one atomic transaction run by the administrative command. Where ADR-177 §2 and ADR-178 §1 bind evidence to "the migration", they now mean the exact migration version the database is at, and the authority's record also names the release build that supplied the cutover SQL. ADR-006 gains one exception: this command may change the schema outside the numbered files. Every other condition of ADR-006 and ADR-176 through ADR-178 stays.

1. **Delivery.** Numbered migrations deliver the cutover's prerequisites in an inert state and never perform the cutover. Later migrations must preserve a committed observation and uninterrupted tracking. The cutover SQL ships in the release and is reviewed and tested like a migration. Only the explicit command runs it. Migration jobs, server startup and API or MCP callers never do.
2. **One transaction.** The command excludes and drains run writers, checks every precondition, permits and stores the one observation, permits terminal clocks and attaches tracking. All of it commits or none does. The stored observation stays protected against a second row, change, deletion and truncation. The receipt table stays blocked until its own activation step.
3. **Authorization.** Before any lock or submission, the deployment authority durably consumes the authorization for this exact service, identifier, limits, release build and migration version, and grants this one invocation the sole right to submit it. A record that is already consumed never permits a submission, including after a restart or a proven abort. The migration owner proves the connection reaches the authorized service from evidence other than the supplied service name.
4. **Schema match.** No migration can overlap the cutover. While migrations are excluded, the command requires a clean journal at exactly the authorized version, which must also be its own release's version, and records that version with the observation. It checks the protected objects against what its own release expects and refuses any drift. It does not write the journal.
5. **Single submission.** The command never reconnects or retries by itself. A missing observation is no permission to retry, including after a restore. ADR-178 §4 governs every failed or uncertain attempt.
6. **Trust.** The migration owner and database administrators stay trusted, as in ADR-177 §5. Where the application shares the owner's login, it already has the power to change these objects, and this decision does not remove it. An observation without the authority's matching record or confirmed timely installation blocks attachment, activation and cleanup until reconciled under ADR-178 §4. Using a late observation or relaxing either limit for an existing attempt requires another ADR.

## Decision

Accepted by the Captain on 2026-12-26. Adopt option 3 as recommended.

## Consequences

Ordinary deployments keep one migration path and are never blocked by a missing cutover authorization. A database can stay without a cutover indefinitely, with receipts disabled.

The migration version alone no longer fixes the exact schema: it does not show whether the cutover ran. Every later migration must work, and be tested, both before and after a cutover. The observation and the authority's external record show which state applies.

Require real PostgreSQL tests that migrations alone never cut over; that a missing or mismatched authorization, a dirty or different version or a drifted object is refused before any change; that a migration and the cutover cannot overlap; that a second invocation for the same attempt is refused after an aborted first one; that an aborted cutover leaves the schema and journal unchanged and later migrations working; and that a lost reply causes no second submission. Keep the tests of ADR-177 and ADR-178. This decision authorizes no deployment, grant, cutover or activation.

- **Record metadata.** amends: ["ADR-006", "ADR-177", "ADR-178"]; supersedes: []; applies_to: []
