---
id: ADR-151
title: "Officer of the watch: a Captain-attached repository seat with a closed traffic grant"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5697
supersedes: []
superseded_by: []
amends: ["ADR-080", "ADR-081", "ADR-093", "ADR-094", "ADR-097", "ADR-104", "ADR-143", "ADR-148"]
applies_to: []
---

# ADR-151: Officer of the watch: a Captain-attached repository seat with a closed traffic grant

## Context

On 2026-11-28 and 29, four campaigns ran at once on one host for one repository: C9 `bf09fcca`, C10 `5e6f2278`, the ADR-150 train work `ff7c8e01` and C11 `b4e83c2d`. Each had its own operator session (ADR-097 D1). At the Captain's request, a fifth session coordinated them and drove no run. It:

- **Kept one view.** A shell script read every campaign's status, the runner set, the dispatcher's status file and host load every 90 s, and alerted on changes.
- **Checked overlap across campaigns.** It made about 30 cross-campaign file-overlap checks by hand. A campaign's `scope_overlap` covers its own items only, and 52% of the 172 plan-time overlap pairs it reported were documentation-only.
- **Ordered work.** It sent about ten "hold until X merges" requests, and chained five items across two campaigns on the runner's `main.go`. Every operator had to agree to each step, and each agreement took 5 to 30 minutes. All of them agreed.
- **Froze and reloaded.** Per-run dispatch holds stood in for a freeze. Two stack reloads ran in windows that every operator had confirmed by message.
- **Recovered stranded work.** Head-of-line verify passes stranded for 68 min in total (#5683). Their operators re-dispatched them.
- **Kept merge discipline.** Inline and operator merges staled a live queue head twice (#4832).

Head-of-line losses came to about 4.3 h, 57% of the merge queue's busy time. Holds that had to be cleared by hand left an implement slot idle for about 2 slot-hours. (Efficiency measurements, 2026-11-29; evidence comments on #4653, #4762, #4832 and #5683.)

**No product seat covers this work.**
- The operator drives one campaign (ADR-097 D1).
- The first officer is a read-only seat on one campaign or run (ADR-089 D1, D2).
- ADR-080 says no crew role acts outside a governed run (`docs/adr/080-solo-captain-alpha.md:91`).
- The coordinator therefore ran under an operator credential, and nothing bounded what it could do. The operators correctly treated its relayed Captain rulings as context, not authority.

**The building blocks exist, but nothing owns them.**
- `fishhawk_hold_dispatch` needs only `write:runs`, and any member-write caller may clear a hold (`backend/internal/server/run_dispatch_hold.go:334-336`, `:349`). Its pre-check and append are not atomic, and the latest row wins (`:326-331`, `:105-109`).
- The promote verbs exist (`backend/internal/server/handlers.go:343`, `:347`).
- The dispatcher's pause file (ADR-104, `docs/adr/104-host-dispatcher.md:68`) has no audited verb (#5694).
- The campaign status read reconciles state as a side effect (`backend/internal/server/campaigns.go:2202`).

This record decides the repository-level seat and its bounded authority. The vocabulary is ADR-153 (#5698), and per-base merge ownership is ADR-152 (#5699).

## Options

- **A. Keep a convention.** No build. The authority stays unbounded and unrecorded, and every ordering step waits for every operator's consent.
- **B. Widen the first-officer seat to the repository.** This mixes read-only oversight, whose findings block gates (ADR-089 D4), with traffic authority, and it breaks ADR-089's read-only boundary.
- **C. A separate repository seat with a closed traffic grant (recommended).** The seat reads the repository, acts only through verbs the captain grants, and takes no gate decision.

## Recommendation

**Option C.**

**D1. The seat.**
- **One per repository.** A repository has at most one watch seat on its account. The seat is the officer of the watch (ADR-153 (#5698)). Its identifier is `watch`.
- **Attach.** Attaching is a tier-1 captain act (ADR-148 D1, D3). This record adds it to ADR-143 D2's list, and it is enabled with ADR-148's adoption step 1, as the first-officer acts are.
  - Session-only attach, the tier-1 entry, is not enabled until ADR-148 Direction (e), delivery of the seat's token, is decided and validated.
  - Until that enabling change, and on a deployment that ADR-148 D6 exempts, attach is admitted only on the sitting captain's own human `write:approvals` credential, and is shown as unproven.
  - No agent attaches a seat.
- **Identity.**
  - Attach mints a token with subject `watch/<repository>`. Every actor and audit classifier treats it as an agent subject (`backend/internal/server/actor.go`).
  - Its scope profile is pinned and clamped on every ingress.
  - The token is bound to its account and repository. Every verb refuses a run, campaign or queue entry of another repository.
- **Fixed at attach.** The captain chooses the grant subset (D2) and the spend cap (D9) at attach. Both are recorded on the attach row and fixed for the seat's life. A change means retiring the seat and attaching a new one. No update verb exists.
- **Grant dependencies.** Attach refuses a grant whose dependencies are unmet. A maintenance window (D2(d)) requires all stop (D2(b)).
- **Retirement.** Retiring the seat is a stop (ADR-148 D5): it removes authority, so any human credential the route accepts may retire it. (Early retirement of a first-officer seat is different: it removes oversight.)
- **Captain changes.** The seat retires, and its token is revoked, on `captain_assigned`, `captain_claimed` or `captain_relinquished` (ADR-083 rules 2 and 4), because its grant was the outgoing captain's delegation. Its holds and stops stay in force. A human clears or releases them under D2(a) and D5. An open window is reported as abandoned.

**D2. The grant.**

The captain chooses a subset of this closed set at attach. The set grows only by amending this record.
- **(a) Hold dispatch.** The watch may set a run dispatch hold on any run of the repository, under these rules:
  - **Release condition.** Each hold the watch sets carries `until_merged` or an expiry.
    - `until_merged` names its resolved targets. It clears itself, with a row whose actor is a system actor, when every target has merged. When a target can no longer merge, it raises an audited unsatisfiable event and leaves the hold set. #4762 implements this.
    - An expiry may be renewed only with a fresh reason.
  - **Episodes.** Each hold episode has an immutable set identity and records the setter: for the watch, its seat generation.
    - Set, renew and clear authorize against the current episode, and commit atomically with their audit row. An act against a stale episode changes nothing.
    - Expiry and `until_merged` release only the episode they evaluated.
  - **Who clears.**
    - The watch clears only episodes it set.
    - A watch-set episode may also be cleared by a human who meets the approval predicate of any gate of the held run, or by a human of captain tier (D5). On a run whose workflow declares no approval gate, only captain tier clears it. An operator-agent clear is refused with an audit row.
    - After a human clears a watch-set episode, the watch is notified. It may set at most one new episode on that run, with a fresh reason, before another human clear. A further disagreement follows the objection path below.
    - The watch never clears an episode an operator or a human set.
- **(b) All stop.** The watch may engage and release an all stop (D5).
- **(c) Promotion.** The watch may promote a queued stage within its concurrency group (ADR-094 A1 item 4) and a merge-queue entry (ADR-093 D2).
  - A watch promotion is refused when its order mutation would invalidate an in-flight candidate pass (ADR-150 D4). The check shares D4's per-base serialization.
  - Promoting a held verify pass (ADR-092 Q4) is not granted.
- **(d) Maintenance windows.** The watch may open and close the maintenance-window record (D6). The restart itself is not granted.
- **(e) Verification jobs.** The watch may request the verification jobs `overlap_scan` and `inventory` (ADR-097 D2).

**What no grant can include:**
- approving or rejecting a plan, stage or deployment;
- any merge;
- waiving or dispositioning a concern or finding;
- deciding a scope amendment;
- starting, cancelling, retrying, reaping or dispatching a run or stage;
- posting a host-dispatch marker;
- confirming or raising delegation, and every captain verb;
- attaching a seat;
- tracker writes;
- minting, reading or revoking a credential;
- editing `.fishhawk/**` or the workflow spec;
- any host act, including restarting services.

**Mandatory effects.** Every admitted watch act has these, whatever the subset:
- an audit row;
- a `notice` to the operator of every run the act affects;
- the escalations D2 and D5 require.

The watch's only message types are `notice` and `escalation` (D7). The message route refuses a watch-authored `work_request` or `consult` before recording anything. A watch message never creates or dispositions a concern.

**Enforcement.**
- A route allow-list on the seat token is the structural fence, in the pattern of `hostdispatcher.RouteAllowed` (`backend/internal/hostdispatcher/subject.go:187`).
- Each granted verb also checks the grant, the repository and the payload. The message type is one such check, because a route allow-list cannot tell payloads apart.
- A refused call returns a permission error and writes an audit row, over REST, the CLI and both MCP transports.

**Acting without consent.** Within its grant, the watch acts on another campaign's queued work without that operator's agreement. The server enforces these guardrails:
- **Next dispatch only.** A hold, promotion or stop takes effect at the next admission. It never interrupts a running stage or an in-flight pass.
- **Reason and evidence.** Each act carries a reason and evidence: the overlapping paths, or the merge it waits on. Both go into the mandatory notice.
- **Captain priority.**
  - A watch hold on a run of a hotfix campaign item is refused.
  - A watch promotion past an entry or stage whose latest promotion had a non-agent actor is refused.
- **Bounded delay.** The server sums watch-set hold time per campaign from the hold rows. Past a threshold (a few hours by default, set at attach), the server records an escalation to the captain.
- **Objections.** An operator objects with a `notice` to `watch`; the watch cannot answer a consult (ADR-081 rule 4). The watch then either reverses the act or sends the captain an `escalation` carrying a recommended default and its tradeoffs. The act stands until the watch reverses it or a human clears it.

**The watch carries no authority but its own.**
- **No message is authority.** The watch acts on no crew message as authority, whoever sent it.
- **How the captain rules.** The captain rules on a watch act by acting: clearing the hold, releasing the stop or retiring the seat. The captain's answer to a watch-sent escalation is advice to the watch. This narrows ADR-081 rule 2's binding text for watch-sent escalations only.
- **No relayed rulings.** The watch relays no captain ruling to an operator as authority. Gate decisions stay with each run's operator, under that run's delegation.

**D3. Watch status.**

One read per repository covers the repository's campaigns, runs, concurrency, merge queue, holds, stops and pending scope amendments.
- **It writes nothing.** The read triggers no reconcile, dependency refresh or hold release.
- **Authorization.**
  - A reader needs `read:runs` and `read:audit` on the repository.
  - Every field and event also passes the authorization of the route it is drawn from.
  - A run-bound `mcp:run:*` token, a host-dispatcher subject and a first-officer seat are refused.
- **Stranded stages.** A stage is stranded when it is `pending` or awaiting host dispatch, its run carries the `auto_dispatch` mark (ADR-104 Q3), and for longer than a bound it has had no live runner, no dispatch marker and no dispatcher refusal.
  - A queue head is never reported as `verifying` without a live runner for its pass (#5683).
- **Events.**
  - Changes drawn from the audit chain are delivered at least once with a cursor, so restarting the watch's session loses none.
  - Heartbeat-derived observations are current snapshots that carry their freshness, and are not replayed.
- **Containment.** Text that the watch's agent reads from status, events or messages reaches it only inside the crew-message or untrusted-text envelope (ADR-081 rule 5).

**D4. Cross-campaign overlap and clearance.**
- **Overlap.** Watch status computes overlap between the live runs of the repository, across campaigns.
  - A confirmed overlap is classified as code or documentation-only, using the merge overlap guard's definition (`backend/internal/server/merge_overlap_guard.go:112`).
  - An unavailable scope, a failed read or a truncated scan is reported as unknown, naming the missing evidence (`backend/internal/server/scope_overlap.go:65-74`).
- **Clearance.** On `plan_submitted` and `scope_amendment_pending` in any campaign, the watch compares the plan's or the amendment's code paths with other campaigns' live work. It answers with one of:
  - a clearance notice, when no code overlap is confirmed and nothing is unknown;
  - a watch-set hold with `until_merged` naming what to follow, when holds are granted (otherwise a notice recommending one);
  - a notice marked unknown, which is never a clearance and never an invented dependency.
- **Advisory only.** The comparison is product code over declared scopes, so it takes no `local-verify` slot. The clearance never blocks a plan approval.
- **The first officer is unchanged.** It keeps its campaign-anchored cross-checks (ADR-097 D3). The watch owns the cross-campaign view.

**D5. All stop.**
- **The record.** An all stop is a dispatch freeze for one repository: a server-side record on the account chain with an immutable identity, an owner (a human, or the watch seat at a grant generation) and a reason.
  - It is written as `repository_all_stop_engaged` and `repository_all_stop_released`.
  - Several stops may be engaged at once. The repository stays frozen while any of them is.
- **Where it binds.** fishhawkd refuses with `repository_all_stop` at each admission point:
  - the host-dispatch marker;
  - the orchestrator's stage dispatch, for a run whose runner is not host-local;
  - the start of a review round;
  - specialist-job admission;
  - merge-queue pass admission;
  - merge dispatch and auto-merge arming on every ADR-109 ledger path: inline, delegated, queue, and the `auto_merge` stage (ADR-152 (#5699)).

  That binds every caller: the host dispatcher, drive-mode, campaign item starts, an operator's own dispatch, fix-up, retry and acceptance.
- **What it leaves alone.** Running stages and in-flight forge calls continue and drain. Nothing is cancelled.
- **Engaging.** Engaging is a stop (ADR-148 D5). Any human credential the route accepts may engage, and so may the watch within its grant.
  - A watch-engaged stop pages the captain when it is engaged (ADR-083 rule 6).
  - It carries an expiry, or names an open maintenance window. Past the expiry, the server escalates to the captain; it never releases the stop.
- **Releasing.**
  - The watch may release only a stop owned by its current grant generation.
  - While a charter lease is active on the repository, the watch's release is refused, and a watch-owned stop is released only by a human, under the rules below.
  - A human may release a stop they engaged.
  - Releasing any other stop, whether a watch's or another human's, needs captain tier: the sitting captain (ADR-083 rule 2), or a caller who meets the repository's strictest human gate predicate, the test of ADR-083 rule 4. Captain tier is a test of who the caller is, not an ADR-148 tier: the release stays admitted on any human credential the route accepts. Where that predicate reduces to any non-agent token holder, the release is recorded as unverified, as ADR-083 rule 4 records a claim.
  - Every release shows the stop's recorded reason and records the releaser's acknowledgment. It also notifies whoever engaged the stop.
  - A release never clears the dispatcher pause file or the charter kill switch.
- **Other controls.** The dispatcher pause file and the charter kill switch are unchanged and independent of the all stop.
- **Residual.** Running timers continue under a stop. A long stop can reset a waiter's position (the waiter TTL, ADR-115 D6) or expire an ADR-112 wait.

**D6. Maintenance windows.**

A maintenance window is an audited record around a restart of the services that serve the repository.
- **Opening.** The watch opens a window by engaging its all stop.
  - One fishhawkd serves every repository on its host. The window therefore opens only once an all stop is engaged on every served repository.
  - The watch reads drain and stop state only for repositories whose account and visibility checks it passes. It receives no identity or state for any other repository.
  - A window on a host that serves a repository the watch cannot read is opened by the human host operator.
- **The drain read.** Watch status reports whether each readable served repository has none of these:
  - a live runner;
  - a review round in flight;
  - a merge-queue pass;
  - an outstanding merge dispatch;
  - an unresolved landing reservation (ADR-150 D5).

  The read is advisory and never authorizes a restart.
- **The restart is not granted.** The captain, or someone the captain directs with host access, restarts through the host's guarded entry point (ADR-104, `docs/adr/104-host-dispatcher.md:70`), which runs the pause, the tick drain, the stop and the live-runner scan.
- **Closing.** The watch closes the window once it observes a healthy start of the expected version. It then releases its stops.
- **Notices.** Opening and closing notify every operator on the readable served repositories.
- **Narrowing.** Restarts that survive load (ADR-115 D6, #4653) narrow the need for windows.

**D7. Messages.**
- **Roles (rule 3).** ADR-081's closed crew-role enum gains `watch` and `operator`. The server derives `watch` for a seat-subject token. Other sender roles are derived as today.
- **Anchors (rule 1).** ADR-081's anchors gain `repository`, for notices to everyone on a repository. A repository anchor sits on the account's global chain, as run-less anchors do (ADR-081 D2, option 2).
- **Addressing operators.** A message to `operator` is anchored on a run, and whoever drives that run reads it.
- **Injection test.** The shipping change adds a watch-recipient case to the agenteval injection corpus.

**D8. Ordering across campaigns.**
- **The mechanism.** The watch orders work across campaigns only with watch-set `until_merged` holds.
- **Native blocked-by links** stay tracker inputs. An external blocker holds an item and never releases it when the other campaign completes (`backend/internal/campaign/README.md:168-179`).
- **Notice on release.** When a hold clears itself, the held run's operator gets a notice.

**D9. Spend.**
- Watch status and events are product code. The model runs only on exceptions.
- The spend cap set at attach applies to specialist jobs, whose cost the server observes.
- Once the cap is reached, no new job is admitted. The seat posts one notice, and its other verbs stay available.

**D10. Paging and turnover.**
- **Paging.** Watch escalations go to the current captain through the captain record (ADR-083 rule 6). Each carries a recommended default and the tradeoffs. Decisions that can wait are batched.
- **Turnover.** A successor watch needs only the chain and the D3 read. The handover brief (E76) lists the watch's open holds, stops and windows. Replacing the session does not replace the seat.

**Directions.** Each requires an amendment of this record:
- **Stranded-stage re-attempt.** A verb asking the host dispatcher to re-attempt a stranded stage. It would apply only to an `auto_dispatch`-marked run, execute under the dispatcher's own identity and limits, and never post the marker or spawn a runner from the watch.
- **Host restart.** A constrained host executor for the restart.
- **Watch bill.** A registry of which session drives which campaign.
- **Operator inbox.** A delivery contract for the `operator` inbox, with authenticated replies.
- **Cap on the watch session.** An enforceable cap on the watch session's own model use.
- **Heartbeat replay.** Lossless replay of heartbeat transitions.
- **Stale overlap class.** A stale class for overlap pairs, once #5584 decides it.
- **Named external merge.** A watch-held window for a named merge outside Fishhawk (ADR-152 (#5699)).
- **The fleet.** A fleet watch, a commodore, signals between watches and a fleet-wide all stop (ADR-153 (#5698) reserves the names).
  - Bounded by ADR-130 D1 and D4.
  - No fleet order widens a repository's watch grant, and a fleet all stop is a stop.
  - Post-alpha (charter §2 D9).

**Validation.**
- **Grant fence.**
  - The watch token is refused, with an audit row, over REST, the CLI and both MCP transports, on each withheld verb: approve, reject, merge, waive, decide an amendment, start, cancel, retry, reap, dispatch, post a marker, file an issue, mint a token.
  - It is refused on a run of another repository, and on a verb outside its subset.
  - A `work_request` or `consult` sent through the allowed message route is refused.
  - A malformed or over-scoped watch subject is refused.
  - Removing the route allow-list fails these tests.
- **Attach.**
  - After enablement, a session attach succeeds and a bearer attach is refused.
  - On the interim and D6-exempt paths, only the sitting captain's own credential attaches, and the attach is shown as unproven.
  - After supported token delivery, an authenticated seat performs a granted act.
  - A grant with an unmet dependency is refused.
- **Holds.**
  - An operator-agent clear of a watch-set episode is refused.
  - A watch clear of an operator-set episode is refused.
  - A human who meets the run's gate predicate may clear a watch-set episode. The watch's second new episode on that run, after that clear, is refused.
  - A watch hold without `until_merged` or an expiry is refused.
  - A watch hold on a hotfix item is refused.
  - An operator clear authorized against an old episode, racing a human clear and a new watch hold, changes nothing.
  - An automatic release after replacement releases only its own episode.
  - Past the delay threshold, the server records an escalation.
- **Promotion.**
  - Promoting C in [A, B, C] while B is verifying neither changes the order nor cancels B.
  - Promotion past a human-promoted entry is refused.
- **All stop.**
  - An engaged stop refuses each D5 admission point: an operator's hand dispatch, a non-local run's dispatch, a review round, a queue pass and an inline merge. A delegated run that reaches may-merge, and an `auto_merge` stage, arm nothing.
  - A human who did not engage a stop, and who is not of captain tier, is refused its release. Every release records its acknowledgment and notifies whoever engaged the stop.
  - It leaves a running stage untouched.
  - With two stops engaged, releasing one leaves dispatch frozen.
  - A replacement seat cannot release the prior generation's stop.
  - Under an active charter lease, the watch's release of its own stop is refused.
  - A watch engage pages the captain. Past its expiry it escalates and stays engaged.
- **Watch status.**
  - A read over a campaign that the campaign status read would reconcile writes no row.
  - A `read:runs`-only token is refused.
  - A seeded stranded stage reads as stranded within the bound.
  - The audit cursor resumes with no gap.
  - An unreadable repository on the host is absent from the drain read.
  - An unplanned peer, an unreadable scope and a truncated scan each yield an unknown notice.
- **Seat lifecycle.**
  - Each of `captain_assigned`, `captain_claimed` and `captain_relinquished` retires the seat, revokes its token and leaves its holds and stops in force, clearable and releasable under D2(a) and D5.
  - A watch act racing retirement is either recorded before it or refused.
- **Capstone (`autonomy:low`).** Two campaigns run under the watch seat with no coordinator session. The capstone shows one cross-campaign hold that clears itself, one maintenance window and one clearance notice.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option C**, i.e. D1–D10 as stated in the Recommendation; the Directions are not decided. The Captain answered:
- **Q1: yes.** Within its grant, the watch acts on another campaign's queued work without that operator's agreement, under the server-enforced guardrails of D2.
- **Q2: yes.** All stop is a per-repository, server-side freeze that also stops merge dispatch and auto-merge arming. The host pause file stays separate.
- **Q3: yes**, the release and clear rules as stated in D2(a) and D5.

## Consequences

- **One owner for cross-campaign work.** Operators keep their gates. The watch holds the traffic verbs, and every act it takes is on the chain under its own identity.
- **New surfaces:**
  - the watch seat and its route allow-list;
  - hold episodes, with ownership and expiry;
  - the repository all-stop record, with its admission refusal;
  - watch status and its events;
  - the `watch` and `operator` roles and the `repository` anchor;
  - the maintenance-window record.
- **Builds on:**
  - #4762 (`until_merged`);
  - #5694, re-scoped to D5's repository all stop;
  - #5584 and #4803 (overlap classification);
  - #5683 and #5616 (dispatcher truthfulness and fairness);
  - #4655 (queue-pass capacity);
  - #4653 (restart survival);
  - #5054 and #4768 (reload guards).
- **Risk.** A watch can freeze, hold or reorder wrongly. These bound the damage:
  - every act is audited and noticed;
  - the server enforces the guardrails;
  - every act is reversible by a human;
  - the captain can retire the seat;
  - no act touches a gate.
- **Residuals.**
  - A process holding the captain's own credential is indistinguishable from the captain (ADR-148 D2). The seat bounds a watch under its own token, not a session under the captain's. For the same reason, an operator session holding the sitting captain's own bearer satisfies D5's captain-identity alternative where that credential is accepted. It satisfies D2(a)'s hold-clear predicate only if the captain's identity independently meets the held run's gate approval predicate and the credential meets the route's guards. These checks establish credential use, not that a person acted.
  - Sender roles other than `watch` are derived as today, so an operator's message can carry `captain` (`backend/internal/server/crewmessage.go:435-440`). The watch acts on no message as authority, which removes the hazard.
  - The restart stays a host act outside the product.
- **Phase.** Repository-level alpha (charter §2). The fleet is post-alpha.

**Relations.**

- **Amends:**
  - **ADR-080.** Its rule that no crew role acts outside a governed run (`:91`) gains one exception: the attached watch's D2 acts, under its grant.
  - **ADR-081.** Rule 3's role enum and derivation, rule 1's anchors, and rule 2's binding text for watch-sent escalations (D2, D7).
  - **ADR-093.** D2's promote verb admits the watch (D2(c)).
  - **ADR-094.** A1 item 4's promotion admits the watch (D2(c)).
  - **ADR-097.** D2's job requesters gain the watch seat (D2(e)).
  - **ADR-104.** The dispatcher's admission honours the all stop (D5).
  - **ADR-143.** D2's list gains watch attach (D1).
  - **ADR-148.** Watch attach is tier 1. Retiring the seat and engaging an all stop are stops (D1, D5).
- **Unchanged.** The all stop adds a guard in front of admission and changes no rule of ADR-092, ADR-093, ADR-097, ADR-115 or ADR-150.
- **Related:** ADR-083, ADR-089, ADR-101, ADR-130, ADR-152 (#5699), ADR-153 (#5698), E85 #4141, E114 #5612 and E115 #5643.

- **Record metadata.** amends: ["ADR-080", "ADR-081", "ADR-093", "ADR-094", "ADR-097", "ADR-104", "ADR-143", "ADR-148"]; supersedes: []; applies_to: []
