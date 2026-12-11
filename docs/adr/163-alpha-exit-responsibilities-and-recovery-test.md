---
id: ADR-163
title: "Alpha exits on six demonstrated responsibilities and a fresh-operator recovery test, not seats"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6219
supersedes: []
superseded_by: []
amends: ["ADR-080"]
applies_to: []
---

# ADR-163: Alpha exits on six demonstrated responsibilities and a fresh-operator recovery test, not seats

## Context

ADR-080 ratified Option 2: a solo-captain alpha with the full crew, local, and readiness defined "per role, not per feature list" (`docs/adr/080-solo-captain-alpha.md:52`, `:60`). The charter applies this rule in two places:
- a thirteen-row crew table (`.fishhawk/charter.md:67-79`);
- theme T9: "Every role in the table above reaches its done-means on this repository and on one repository that is not this one" (`:97-98`).

ADR-080 kept Option 3 (core crew only, `080:45`) as a fallback "if T9 stalls" (`080:93`).

On 2026-12-11 the Captain asked three agents from different model families what the product should be from the agent's seat. They converged on four points:
- judge alpha by responsibilities shown on another repository, not by seat count;
- test whether a fresh operator can finish an interrupted run;
- add no seats or ceremonies before alpha exits;
- say plainly that alpha does not verify human presence.

They differed on one point. In the final sign-offs, one agent would defer presence only if every action that requires it is withheld. Another accepted interim guards with plain disclosure. The Captain directed that the alpha definition be amended to match. ADR-164 (#6220) to ADR-168 (#6224) carry the mechanisms.

**What exists (origin/main 1030d9c5b).**
- **Seats.** Beyond the shipped loop, ten charter rows name a seat epic. On 2026-12-11 each epic is open and labelled `milestone:alpha` (tracker labels): E54 #2232, E71 #3240, E33 #1583, E35 #1585, E78 #3699, E75 #3696, E79 #3700, E80 #3701, E81 #3702 and E85 #4141. The officer of the watch is not a charter row. It is a seat in its own right: one per repository, subject `watch/<repository>`, classified as an agent (`docs/adr/151-officer-of-the-watch.md:52-59`). Its epic is E116 #5709, also `milestone:alpha`.
- **Sensitive changes.** A workflow's `escalations` raise requirements for a change that matches a path predicate (`docs/spec/workflow-v2.md:397`). An escalation need not attach a persona; it may raise only approvals. `require.reviewers` attaches a reviewer persona, such as security, to a matching change (`:425`; `docs/adr/084-reviewer-personas.md:47`). The architect persona's remit is the in-repo decision record (`084:17`).
- **Stop and resume.**
  - Stops are admitted on any human credential and are never gated above tier 0 (`docs/adr/148-human-authority-ladder.md:76`).
  - Any human may engage an all stop, and so may the watch within its grant (`151:169`).
  - The watch may release only a stop of its current grant generation. A human may release a stop they engaged. Releasing any other stop needs captain tier (`151:171-176`).
  - A dispatch hold set by the watch is cleared by a human who meets an approval predicate on a gate of the held run, or by captain tier (`151:79`).
- **Presence.** ADR-144 adopts its mechanism for no action and builds nothing (`docs/adr/144-proof-of-presence.md:39`, `:49`). ADR-148 D4 places these actions on tier 2 (`148:60-66`):
  - captain handover;
  - delegation confirmation;
  - ADR-121 tier-I adoption;
  - ratification;
  - production approval;
  - early retirement, and budget changes, of a first-officer seat (now the lookout).

  Each tier-2 entry takes effect only with its own enabling change. Until then, "the action keeps the rule its governing record states today" (`148:74`). No tier-2 entry is enforced. The human-only registry (`backend/internal/server/human_only_actions.go:84`) holds two entries:
  - server-check clearing, enforced on `session` (`:54-66`);
  - watch-seat attach, not enforced (`:76-81`).

  No WebAuthn code exists under `backend/`.
- **Live tier-2 verbs.** These verbs exist today, each recorded under ADR-143 exclusion (vii) (`human_only_actions.go:136-149`):
  - Captain offer and accept (`backend/internal/server/handlers.go:164`, `:166`) refuse agent and delegated actors (`backend/internal/captain/transition.go:88-95`).
  - Delegation confirmation (`handlers.go:287`) does the same through `delegationconfirm.GuardActor` (`backend/internal/delegationconfirm/delegationconfirm.go:377-385`).
  - Seat retirement (`handlers.go:201`) refuses agent subjects only (`backend/internal/server/first_officer_seat.go:187-194`).

  The ratification verb is not built. #4635 (`phase:alpha`) builds its OAuth method. The tier-2 steps #5361 and #5362, and the presence epic E111 #5389, are `milestone:beta`.
- **Agent-drivable credentials.** In a local run that is not charter-driven, "every control that rests on a credential's subject is agent-drivable" (`docs/adr/149-confinement-before-charter-operation.md:79`).
- **Charter operation.** ADR-101 D10 blocks any lease, in shadow or pilot (`docs/adr/101-charter-authorization-mode.md:165-173`). ADR-149 D2 adds confinement as a ninth prerequisite (`149:65`). No lease code exists under `backend/` or `runner/`.
- **Review evaluation.** ADR-118 judges a reviewer-model change offline, by a paired experiment (`docs/adr/118-review-changes-judged-not-repinned.md:61`, `:122`). It judges the change online by a scheduled check over live review rounds (`:123-129`).
- **ADR-080 A1.** Before the first external alpha user is onboarded, the readiness check tells that user the single-host residuals (`080:140-143`). Its ADR-056 row is the precedent: "No alpha document or product surface claims" what the build does not prove (`080:111`).

## Options

- **A. Keep Option 2 as ratified.** The open seat epics hold the exit, including seats the loop does not need, such as comms and upkeep. No row tests whether someone other than the founder can recover a run (charter T12, `:106-108`).
- **B. ADR-080 Option 3 as written.** The exit is the shipped loop, the bridge and the local install; "the added crew roles land in beta" (`080:45`). This is the fastest exit. It drops the sensitive-path security review and the decision-record check along with the seats that carry them, and it has no recovery test.
- **C. Six responsibilities, a fresh-operator recovery test, a seat freeze, named deferrals and a plain presence statement (recommended).** The exit judges what the crew must do for one person to run a repository: plan, implement, review, accept, hand off and stay under the captain's authority. Seats outside that set stay built and are not exit criteria.

## Recommendation

Option C.

**D1. The six responsibilities.** This replaces two things:
- the "full crew" clause of ADR-080's Decision (`080:60`);
- its per-role readiness rule (`080:52`) and charter T9.

Crew readiness for alpha is six responsibilities. The exit judges each responsibility, not the seat that carries it.

Each is demonstrated through governed runs on this repository and on one repository that is not this one. The evidence is recorded on the alpha tracker E73 #3694 (`080:63`). Before its runs, the other repository's setup declares three things, so that D1.3 and D1.6 cannot pass vacuously:
- at least one sensitive-path escalation that attaches the security persona;
- at least one decision record;
- at least one prior recorded gate decision.

The six responsibilities:
1. **Planning to an approved plan.** An issue becomes a plan with declared scope and acceptance criteria. Its reviews settle, and the captain approves it at the plan gate.
2. **Implementation within approved scope.** The implement stage changes only the approved scope. Any widening goes through a scope amendment that is decided, not taken.
3. **Independent review.** Reviewers other than the implementer judge the change. On each repository the evidence shows both of these:
   - a change that matches a declared escalation attaching the security persona, and that persona's review of it (an escalation that only raises approvals does not count);
   - the plan checked against the in-repo decision record and the precedent recorded at the gate.
4. **Acceptance against a running instance.** A running instance is validated against the plan's criteria, and the verdict is recorded (charter `:68`).
5. **Operator handoff.** The recovery test in D2 passes.
6. **Captain authority.** The captain approves, stops and resumes. For a change matching a security-review escalation, the evidence names who can stop it and who authorizes its resumption under the governing records (`148:76`; `151:79`, `:169-176`). It keeps two release rights apart:
   - the watch releasing a stop of its own grant generation;
   - a human releasing another actor's stop, which needs captain tier.

   It shows one stop, and one resumption with the rule that admitted it.

The other charter themes and the alpha sentence (charter `:56-61`) are unchanged. T12 gains D2 as its exit check.

**D2. The fresh-operator recovery test.** A real run is interrupted by ending the operator session at one of three points:
1. after the server has accepted a dispatch and before its reply reaches the operator;
2. while the run waits on a captain decision;
3. after a fix-up has moved the head, so that evidence recorded earlier may no longer hold.

**How often.** Each point is interrupted three times on this repository and once on the other repository. Each interruption is taken over by a fresh successor. The test passes only if every takeover passes.

**The successor.** The successor is a new operator session. It starts with the run id and the MCP tools its token admits.
- **Allowed:** anything checked into the repository and served by the product.
- **Excluded:** user memory, transcripts and scratch files, the predecessor's included.

Neither the captain nor the predecessor coaches the successor. The captain answers only what the successor pages.

**Passing.** A takeover passes when the successor brings the run to a terminal state, merged or stopped by a captain decision, with:
- **zero duplicate actions.** A duplicate is two accepted effects for one intent. A refused call, or a replay that returns the original outcome, is not one. Effects are counted from the audit chain and from a record of the actual runner launches on the host, kept alongside it, so that a second process the chain does not record is still counted.
- **zero decisions on stale evidence.** "Stale" has the meaning ADR-164 (#6220) D3 gives it.
- **zero unnecessary captain pages.** The Captain judges each page and records the judgement in the walk. A page is unnecessary when the run's recorded state already answered it, or when it asked for a decision within the operator's delegation.

**Evidence.** Each takeover is recorded as an operator walk posted on E73. The walk gives:
- the run id and the interruption point;
- the successor's tool calls;
- the audit range and the launch record checked against each criterion.

A failure is an alpha defect (charter T12, `:106-108`). It is filed with its interruption point, and the point is rerun once the fix lands. This record decides the test, not the mechanism. ADR-164 (#6220) proposes a mechanism, and a pass by any mechanism counts.

**D3. Seats outside the responsibilities.**

| Seat | Exit role |
|---|---|
| Planner, implementer, reviewers, acceptance | D1.1–D1.4 |
| Security | D1.3, for sensitive-path review only; its advisory watch is not an exit criterion |
| Architect; historian | D1.3, for the decision-record and precedent check; the historian's handover briefs also support D1.5 |
| Operator | D1.5 |
| Officer of the watch (E116 #5709, ADR-151) | Not an exit criterion. A human stop, hold and release suffice for D1.6. Stops the watch engages stay governed by ADR-151. |
| Lookout, groomer, product manager, release manager, ops, upkeep, comms | Not an exit criterion |

A seat that is not an exit criterion stays built and governed by its records. Its work is ranked on the rubric, not as a phase blocker.

No crew seat is added before alpha exits. A crew seat is a row of the charter's crew table, or a standing agent identity with its own grant or token, such as the lookout or the watch. A reviewer provider or persona that serves D1.3 is not a new seat.

**D4. Deferred to beta.** Each row below is "Deferred to beta" in ADR-080 A1's sense (`080:103`): delivery is first required at beta, and existing code stays governed by its records. The label edits are the captain's, as ADR-080's were (`080:63`).

| Epic | Labels on 2026-12-11 | After |
|---|---|---|
| E98 #4921, ADR-135 public roadmap, Phase 1 | `phase:v0`, no milestone | beta |
| E102 #4970, ADR-132 release candidates and promotion | `milestone:beta` | beta, confirmed |
| E103 #4990, ADR-133 production smoke verification | `milestone:beta` | beta, confirmed |
| E115 #5643, ADR-150 speculative merge train | `phase:alpha` | beta for a declared depth above 1. Work that keeps the depth-1 queue merging only verified heads stays in alpha under charter rubric line R3. |
| E109 #5315, ADR-118 per-arm gate | `milestone:alpha` | Beta for online paired-arm experiments requiring live run volume. ADR-118's offline paired evaluation and its scheduled pre/post check (`118:123-137`) retain their governing rules. |
| E111 #5389, proof of presence | `milestone:beta` | beta (D5) |

Fleet and hosted work already outside alpha stays outside it (charter D1–D9, `:116-126`).

**D5. Presence honesty.** This is the Captain's choice between the two brainstorm positions in Context. Withholding every tier-2 action is Direction (a).
- **(a) No claim.** Alpha verifies no human presence. No alpha document, release note or product surface states or implies that a person was present for a decision. A surface that describes a human decision gives the acting subject it is attributed to and the credential kind used, and nothing more.
- **(b) The interim guard stays.** E111 and every tier-2 enabling change in ADR-148's adoption order (`148:74`) are beta. Until an entry's enabling change lands, its action keeps the guard its governing record states. This covers:
  - the live verbs: handover offer and accept, delegation confirmation, and early retirement of a campaign-scoped or run-scoped lookout seat;
  - any such verb that lands during alpha without its entry, such as ADR-113 D2's ratification verb (#4635).

  On the single-host stack these actions are agent-drivable (`149:79`). That residual is stated, not hidden. Refusing them until E111 lands would remove the change of command the alpha sentence requires (charter `:56-58`). It would also gain nothing over the manual ratification path, which carries no credential rule (`148:130`).
- **(c) Unbuilt tier-2 actions stay unbuilt.** No responsibility in D1 needs production-class approval (ADR-132 D4) or a seat budget change (`148:88`). Neither is built in alpha.
- **(d) Readiness check.** ADR-080 A1's readiness check, item 3 (`080:140-143`), gains one disclosure. Alpha verifies no human presence, so on the single-host stack an agent holding the person's credential can take every human decision, tier-2 actions included.
- **(e) Charter operation stays disabled.** Unattended charter operation (ADR-101) is not an alpha capability and not an exit criterion. ADR-101 D10 and ADR-149 D2 already block any lease. This record adds no prerequisite and removes none. ADR-148 Direction (a) stays undecided (`148:92`).

### Directions (out of scope here; require an amendment)

- **(a) Refusing tier-2 actions in alpha.** Refuse every tier-2 action until E111 lands. This trades the change of command for a stronger presence posture.
- **(b) A product harness for D2.** A scenario that injects the three interruptions repeatably.
- **(c) Changing the exit set.** Restoring a seat as an exit criterion, or adding a seventh responsibility, such as release.
- **(d) Who owns the second repository.** Whether D1's other repository must belong to an external alpha user in ADR-080 A1's sense (`080:135`).

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D5 are adopted as written. The Directions are not decided.

## Consequences

- **What this amends in ADR-080.**
  - The Decision's "full crew" clause (`:60`) is replaced by D1 for alpha exit. The solo-captain, local alpha stands.
  - The second scope guard (`:52`) is replaced, for crew readiness, by D1 to D3.
  - The Risk paragraph's Option 3 fallback (`:93`) is closed, because Option C is this record.
  - A1's readiness check, item 3 (`:140-143`), gains D5(d).
  - The milestone table (`:71-85`) gains D4's rows.
- **What stands.** These parts of ADR-080 are unchanged:
  - the `v0.1.0` guard (`:51`);
  - earned autonomy (`:54`);
  - the GitLab ruling (`:56`);
  - the "Unchanged" paragraph (`:91`);
  - A1's phase table (`:108-125`);
  - the changes ADR-099, ADR-130, ADR-151, ADR-153 and ADR-155 made to it.
- **The charter.** The charter text that applies this record is the maintainer's to change, in its own change (`.fishhawk/charter.md:266`). That text covers the §2 table, T9, T12 and the D-lines. It lands after this record is ratified, or in the same change as the record, never before. This record does not edit the charter.
- **Costs.**
  - The exit no longer claims a full crew. That claim waits for beta or for Direction (c).
  - D2 needs at least twelve deliberate interruptions of real runs across the two repositories. Each failure blocks exit until it is fixed and rerun.
  - The other repository needs a security escalation, a decision record and a prior gate decision before its runs count.
  - Eight seat epics lose phase-blocking priority.
- **Residuals.**
  - Tier-2 actions remain agent-drivable in alpha (D5(b)), and alpha users are told so (D5(d)).
  - A seat that is not an exit criterion can regress without blocking exit. Its own tests are the only guard.
  - D2 counts effects from the audit chain and the launch record. An effect that neither records is not detected.
- **Record metadata.** amends: ["ADR-080"]; supersedes: []; applies_to: []
