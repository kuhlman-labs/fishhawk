# Fishhawk Charter

The anchor for prioritization. A backlog grooming run (ADR-065 / E54) reads this
document from the base ref, and every ranking it proposes must cite a rubric line
below by id. If a proposed priority cannot cite a line here, the proposal is wrong
or this document is incomplete — both are useful signals, and both are fixed by a
human editing this file, never by an agent.

**This document is human-authored.** Agents read it; agents do not write it. It is
resolved from the run's base ref precisely so that a change cannot alter the
charter constraining it.

---

## 1. North star

Coding agents can write the code. The bottleneck is whether **one person can run a
repository the way a team would**: set its direction, trust what the agents did,
prove it, and hand it to the next person without losing how it was run.

Fishhawk is the governed, auditable workflow layer above coding agents. It is
agent-agnostic, forge-agnostic, and opinionated about process. The workflow spec,
the audit chain, and the approval gates are not compliance bolt-ons — they are the
product.

The unit is the **repository**. The human who commands a repository is its
**captain**. The agents that do the work are its **crew**: planner, implementer,
reviewers, acceptance, the operator that drives runs and campaigns, the lookout
that keeps a read-only watch over them, and the roles that keep a product
running after the merge. The captain decides how much the crew may
decide and where; the crew advises, disagrees on the record, and escalates what it
may not settle. An organization is a fleet of such repositories, each with its own
captain — the enterprise case is the same model repeated, not a different product.

The repository remains the unit of **governance**. A future **project** may be a
unit of **coordination**: a shared outcome, dependencies and readiness across
repository-local campaigns. It confers no authority over a member repository's
charter, approvals, credentials or merge gates. This is a post-alpha direction;
the phase boundary and revisit trigger are in §2, not an expansion of alpha.

The durable model is asymmetric and is not transitional scaffolding: **humans set
direction and approve outcomes; agents implement.** Every design decision should
make that asymmetry cheaper to operate, not erode it.

Doctrine belongs to the ship, not the captain. Standing orders (this charter, the
workflow spec, the operator overlay), decisions and their reasons, and the record
of how past gates were judged live in the repository and on the audit chain — so a
new captain inherits how the repository is run, and changes it only in the open.

> Your agents do the work. You command the crew. Fishhawk holds the record.

---

## 2. Current phase: alpha

**Alpha means one developer, on their own machine, commands the crew against their
own repository from the bridge — and could hand that repository to another
developer who picks it up without the first one in the room.** No Kubernetes, no
hosted service, no second approver, no founder assistance. The local stack
(`fishhawkd`, Postgres, object storage, the runner, the MCP server, and the Web UI)
comes up with the documented local path and nothing else.

Alpha exits on six responsibilities, not on a count of crew seats (ADR-163
(#6219)). Each is demonstrated on this repository and on one repository that is not
this one:

| Responsibility | Exit means | Carried by |
|---|---|---|
| Planning | An issue becomes a plan the captain approves, with declared scope and criteria | shipped |
| Implementation | The approved plan is implemented within its approved scope | shipped |
| Independent review | Reviewers judge the change; a change matching a declared security-review escalation gets the named security review, and the plan is checked against the decision record and precedent | shipped; E80 #3701, E78 #3699, E75 #3696 |
| Acceptance | A running instance is validated against the plan's criteria | shipped; E72 #3324 |
| Operator handoff | A fresh operator session, given only the run id, passes the recovery test in ADR-163 (#6219) D2 | ADR-163 (#6219) D2; mechanism in ADR-164 (#6220) |
| Captain authority | The captain approves, stops and resumes; the record names who can stop a sensitive change and who authorizes its resumption | shipped |

The crew's seats, and the responsibility each carries:

| Seat | Ready means | Carried by |
|---|---|---|
| Planner, implementer, reviewers | The plan → implement → review loop reaches a governed merge on a repo that is not this one | shipped |
| Acceptance | A running instance is validated against the plan's criteria | shipped; E72 #3324 |
| Operator | Drives runs and campaigns within delegation and pages the captain with a distilled hand-off; a session driving work for the captain carries the title first officer (ADR-155) | shipped |
| Security | Reviews declared sensitive paths with a threat-model lens and watches advisories | E80 #3701 |
| Architect | Checks plans against the in-repo decision record | E78 #3699 |
| Historian | Reads the chain back: precedent at the gate, digests, handover briefs | E75 #3696 |
| Lookout | Keeps a standing, read-only watch over runs and the host — plan cross-checks, counterfactual batteries, overlap scans, premise checks, host health — and raises evidence-backed findings the captain dispositions | E85 #4141 (ADR-089, ADR-097); not an exit criterion (D10) |
| Groomer | Keeps the backlog decision-ready against this charter | E54 #2232; not an exit criterion (D10) |
| Product manager | Proposes direction and release briefs for the captain to ratify | E71 #3240; not an exit criterion (D10) |
| Release manager | Cuts an evidence-backed release the captain approves | E33 #1583; not an exit criterion (D10) |
| Ops | Verifies a deploy and turns an alert into a governed incident issue | E35 #1585; not an exit criterion (D10) |
| Upkeep | Files and runs routine upkeep (dependencies, flakes, deprecations) at high autonomy | E79 #3700; not an exit criterion (D10) |
| Comms | Turns user feedback into charter-anchored draft issues | E81 #3702; not an exit criterion (D10) |
| Officer of the watch | Holds the repository's coordination seat: dispatch holds, stops and their release within its grant | E116 #5709 (ADR-151); not an exit criterion (D10) |

Alpha is tracked by E73 #3694 (ADR-080 #3693, amended by ADR-163 (#6219)). The previous
alpha definition — an external team self-hosting on Kubernetes (E64 #2308) — moves
to beta.

### Phase themes

Themes T1–T6 are retired with the previous phase definition; their ids are not
reused (see §6).

- **T7 — The ship installs itself.** One documented local path brings up the whole
  stack on a developer's machine, from published binaries, with `init`/`doctor`
  getting a new repository to its first governed change without reading the source.
- **T8 — The bridge.** The Web UI is where the captain decides: an attention queue
  of what needs a human, gate decisions made there rather than in chat, and a
  per-repository view of crew activity and the record (E40). An approver who is not
  an engineer can act on a gate.
- **T10 — The crew talks on the record.** Agents consult and flag one another through
  typed, addressed messages on the audit chain. A message is advice, never an
  order; a disagreement escalates to the captain rather than looping.
- **T11 — Change of command.** Precedent, decisions, and open work are readable by
  a captain who did not create them; a handover is a recorded event with a brief;
  a divergence from precedent is surfaced at the gate and resolved either as a
  one-off or as a doctrine change.
- **T12 — The loop survives contact with someone who is not the founder.** Recovery
  and campaign reliability hold without operator folklore. A failure mode that needs
  founder knowledge to escape is an alpha defect. Its exit check is the
  fresh-operator recovery test (ADR-163 (#6219) D2): interrupt a real run after a
  dispatch is accepted but before its reply arrives, during a captain wait, and
  after a fix-up invalidates earlier evidence; a successor given only the run id
  finishes with no duplicate action, no decision on stale evidence and no
  unnecessary page. ADR-164 (#6220) adds receipts for operator actions and one
  read of what is true now as the means to pass it.
- **T13 — Responsibilities, not seats.** Each responsibility in the exit table above
  holds on this repository and on one that is not this one. A seat that carries no
  exit responsibility is built and governed, and is not an exit criterion.
- **T14 — The crew can say the plan is wrong.** An agent doing the work reports a
  defect in the approved plan with evidence instead of complying with it or working
  around it (ADR-165 (#6221)). A plan choice that changes observable behaviour is
  settled by one concrete example, and acceptance must be able to reject the wrong
  behaviour it names (ADR-166 (#6222)).
- **T15 — An agent knows what it was given.** Each distinct stage prompt the server
  serves, and each in-process reviewer invocation, records what context it carried,
  truncated or dropped; previews are excluded. Hazard notes for the paths a stage
  touches are shown to the operator and the captain only, and distinguish judged
  evidence from runner-reported violations; delivering them into a stage agent's
  prompt waits on measured injection resistance and its own decision (ADR-167
  (#6223)).

### What alpha does *not* require

Each line has a stable id. A grooming run that demotes an item for advancing only
one of these cites the D id alongside **V5**, and says so. Like the rubric ids, D
ids are retired and never recycled (§6).

| id | line |
|---|---|
| **D1** | Kubernetes or a production-posture Helm deployment (E62, E65, E69 — beta). |
| **D2** | Hosted multi-tenancy (E44). |
| **D3** | BYOK (E61) — satisfied by construction when the captain's own daemon holds their key. |
| **D4** | Runner-hosted reviewers (E63). |
| **D5** | MCP over HTTP (E66) — local MCP is stdio. |
| **D6** | A second eligible approver, or quorum. |
| **D7** | A second forge as a blocker — GitLab support stays shipped; its live walk is beta (ADR-080 #3693). |
| **D8** | Earned autonomy landing in alpha — the crew's record recommending changes to its own delegation is designed in alpha and may land after it; the captain always ratifies. |
| **D9** | Project coordination across repositories — visibility, coordinated execution and coordinated releases are outside alpha; the repository-local crew and bridge remain the alpha obligation. |
| **D10** | A seat that carries no exit responsibility reaching its done-means: lookout (E85), groomer (E54), product manager (E71), release manager (E33), ops (E35), upkeep (E79), comms (E81) and the officer of the watch (E116). No new crew seat is added before alpha exits (ADR-163 (#6219) D3). |
| **D11** | Release environments, promotion, production smoke and the public roadmap (E102, E103, E98 — beta). |
| **D12** | Speculative merge-train depth above one (E115). The default depth of one is today's queue; its correctness, serialized merge ownership and candidate verification stay in alpha. |
| **D13** | Online paired-arm reviewer experiments (E109) that need run volume a solo repository does not have. Offline paired model evaluation (ADR-118) is not deferred. |
| **D14** | Proof of presence (E111, ADR-144/145/148 — beta). Alpha claims no verified human presence: tier-2 actions keep their interim guards and are agent-drivable on one host, and alpha says so. Unattended charter operation (ADR-101) stays disabled (ADR-163 (#6219) D5). |

### Improvement and project directions

The crew's record should make recurring operator toil visible and support
reviewable proposals to improve the process. Intervention counts, waiting time
and active human effort are different quantities; fewer interventions alone do
not prove better outcomes. This advances V3 and T12 without adding an alpha exit
criterion. Evidence-based crew selection is later depth, not an alpha blocker.
Three accepted decisions govern this direction.
[ADR-127](../docs/adr/127-captain-interventions-by-cause.md) makes intervention
tracking a scoped alpha candidate under T8/T12 and V3. [#4880](https://github.com/kuhlman-labs/fishhawk/issues/4880)
[ADR-128](../docs/adr/128-process-improvement-proposals.md) defines process
improvement proposals. Neither decision adds an alpha exit criterion. [#4881](https://github.com/kuhlman-labs/fishhawk/issues/4881)
The first crew-recommendation slice under [ADR-129](../docs/adr/129-crew-configuration-suggestions.md)
depends on the product evidence contract. Existing rules for human adoption,
protected judges and self-improvement enablement still govern. [#4882](https://github.com/kuhlman-labs/fishhawk/issues/4882)

Project coordination proceeds from visibility to coordinated execution, with
coordinated releases considered only after delivery and partial-failure recovery
have been demonstrated. **Revisit trigger:** a concrete product change spanning
at least two repositories demonstrates recurring manual coordination that the
existing campaign surfaces cannot represent. Record the example and the expected
reduction in coordination work before prioritizing implementation. Until then,
project coordination advances a later phase (V5, D9). Grouping repositories to
find and filter them, and to see together what their own pages already show, for
oneself or shared with others, is not project coordination: it states no shared
goal, readiness or completion and grants no authority. Neither D9 nor the
revisit trigger applies to it, and it adds no alpha exit criterion. The accepted
[ADR-130](../docs/adr/130-cross-repository-project-coordination.md) sets
constraints on any project feature. Coordinated execution needs its own ADR
covering authorization and recovery before it can ship. Coordinated releases
also require their own ADR. [#4883](https://github.com/kuhlman-labs/fishhawk/issues/4883)

### Agent-experience direction

On 2026-12-11 the maintainer asked three agents from different model families what
this product should be from the seat of the agent it plans, gates, reviews and hands
context to. They converged on one finding: the decisions are sound, and the
friction is what the loop still asks an agent to remember. Local stage agents
are not confined: the runner checks the repository diff after the agent exits,
and writes outside the tree through a shell can go undetected (ADR-028, ADR-066),
so a stage can be spent before the agent learns it was outside its scope. The direction is to make a run survivable by an agent that was not there
when it started (T12, ADR-164 (#6220)); to let the agents doing the work report
that the plan is wrong, with evidence (T14, ADR-165 (#6221), ADR-166 (#6222)); and to
tell each agent what context it received (T15, ADR-167 (#6223)). The operator's
tool list shows only what its token may call (ADR-168 (#6224)). Work that removes
something an operator must remember ranks under V3; new crew seats and new
ceremony wait until alpha exits.

---

## 3. Non-goals

These are stable across phases. An item that advances one of these is drift, and a
grooming run should flag it as such rather than ranking it.

- **N1 — Fishhawk does not build a coding agent.** It orchestrates them. Work that
  improves an agent's coding ability rather than the governance around it is out.
- **N2 — Fishhawk is not a project management tool.** The customer's tracker is
  source of truth. The board is a projection and a selection surface, never a
  coordination bus (ADR-064). This is about the customer's work: Fishhawk does not
  replace their tracker or own their planning. Fishhawk planning its *own*
  program — a ratified charter, a release brief the groomer reads from, readiness
  against approved criteria (E71) — reads from the tracker and is in scope; it is
  not N2 drift.
- **N3 — Fishhawk is not a CI/CD platform.** It runs on the customer's CI.
- **N4 — Fishhawk does not own deploy mechanics.** The governed deploy *gate* and
  the signed record are in scope (ADR-038); pipeline logic, production credential
  custody, and rollout execution are not.
- **N5 — No monitoring or incident-response product.** Post-deploy verification
  feeding the dev loop is in scope (ADR-053); competing with an observability vendor
  is not.
- **N6 — No user-extensible stage types and no workflow conditionals.** The stage
  set is a small closed set. Conditional logic is where governance dies.
- **N8 — Flexibility is not a goal.** Fishhawk is opinionated on purpose. "Make it
  configurable" is usually the wrong answer to a disagreement about process.
- **N9 — No project-level authority bypass or atomic cross-repository merge.**
  Project coordination cannot override a member repository's policy, approvals,
  permissions or merge gates. Partial delivery is explicit; rollback and
  compensation remain separately authorized repository-local work.

**Retired N7 (2026-10-31).** The former non-goal, "No multi-repo workflows. A
separate product question", is retained here for historical citations only. The
maintainer opened project coordination as a post-alpha direction; D9 now carries
the phase exclusion and N9 the permanent authority boundary. N7 is not an active
drift rule and its identifier is never reused.

---

## 4. Prioritization rubric

Each line has a stable id. **A proposed ranking must cite at least one id.** Lines
are ordered by weight within their group; groups are not strictly ordered against
each other — an item scoring V1 and an item scoring R1 both belong near the top,
and the report should say which it is rather than blending them into one number.

### Value — does it move the current phase?

| id | line |
|---|---|
| **V1** | Directly unblocks the current phase definition (§2). For alpha: a solo developer cannot bring the stack up locally, cannot discharge an exit responsibility (§2) from the bridge, or cannot hand the repository to another captain without it. |
| **V2** | Advances an active phase theme (T7, T8, T10–T15) without being strictly blocking. |
| **V3** | Removes recurring operator toil that Fishhawk itself generates. Toil the product creates and does not absorb is a defect in the product, not a cost of doing business. |
| **V4** | Makes the governance story demonstrable to an evaluator — the question "how do I constrain what the agent may do?" needs a real answer, not an architecture diagram. |
| **V5** | Improves the product for a phase that is not the current one. Real value, wrong time; rank below V1–V4 and say so. |

### Risk — what does deferring it cost?

| id | line |
|---|---|
| **R1** | A window that closes. A breaking change that becomes unmakeable after the next milestone (the E52 case: a spec major cannot be broken in place after the first external consumer). Deferring converts a cheap change into a permanent constraint. |
| **R2** | A safety or containment property. Anything where the failure mode is an agent acting outside what a human approved, or an audit chain that cannot substantiate a claim. Governance defects outrank feature work. |
| **R3** | A correctness or data-integrity defect on a load-bearing path. |
| **R4** | Compounding cost: the item gets more expensive the longer it waits, typically because more code is written against the shape it should have had. |
| **R5** | Reputational exposure at the current phase — something an external operator would hit early and read as unreadiness. |
| **R6** | Verification integrity: a control that cannot fail for the reason it names. An assertion, gate or harness that stays green when the property it claims to protect is removed; a control whose deletion leaves the suite passing; an invariant asserted in prose or a doc comment with no executable counterpart. Rank at or above a comparable missing-coverage item — an unfalsifiable test is worse than an absent one, because it also suppresses the signal that the test is missing. A proposal citing this line names the counterfactual that would demonstrate the control is load-bearing: delete it, observe the failure, restore. |

### Dependency unblocking — what does it free?

| id | line |
|---|---|
| **U1** | Blocks two or more other items, or blocks an entire epic's critical path. |
| **U2** | Is on the critical path of the current phase's tracking epic. |
| **U3** | Reserves a seam whose retrofit cost across multiple implementations is high — cheap now, expensive after the second consumer exists. |
| **U4** | Blocks nothing, and nothing blocks it. Schedule on value alone. |

### Staleness and hygiene — is the item still true?

| id | line |
|---|---|
| **S1** | The body no longer describes the remaining work (scope moved, part already merged, a re-scope updated the title but not the body). Re-scope before ranking — a stale body produces a wrong plan, and this failure is recurrent. |
| **S2** | Superseded or duplicated by another item. Flag the pair and the basis; never close as a side effect of grooming. |
| **S3** | Depends on a decision that has since been made, or on an ADR that has since been ratified or rejected. Reconcile the body against the decision. |
| **S4** | Missing the structure the loop needs: absent Done-means, missing label namespace, unlinked parent epic, unrecorded `depends_on` edge, `boarded:false`. Objective and reversible — the `hygiene` action class. |
| **S5** | Aged out. Filed against a phase that has passed and not advanced since. Propose icebox, never silent closure. |

---

## 5. How a grooming run should use this

1. **Cite, do not blend.** Every ranking entry names the rubric id justifying it. A
   score with no citation fails validation (#2235).
2. **Prefer flagging to resolving.** An ambiguous scope call surfaced is worth more
   than a confident plan whose framing nobody agreed to. `mode: report` exists for
   this.
3. **Drift is a finding, not a ranking.** An item advancing a §3 non-goal is
   reported as drift. Do not quietly rank it last.
4. **Propose nothing when nothing changed.** Sub-threshold churn trains
   rubber-stamping, which erodes the gate every other control rests on (#2240).
5. **Nothing destructive by default.** Duplicate and scoping proposals are surfaced
   for a human. Nothing auto-closes.
6. **A gap here is a finding.** If a genuinely important item cannot cite any line
   above, say so in the report. That is a charter defect, and the fix is a human
   editing this file.

---

## 6. Amending this document

Edited by the repository maintainer, in its own change, reviewed like any other
governance surface. Because grooming resolves it from the base ref, an amendment
takes effect on runs starting after it merges — a change cannot loosen the charter
that constrains it.

Rubric ids are stable identifiers. Reuse of a retired id for a different meaning
would silently rewrite the justification of every past ranking that cited it: retire
ids, never recycle them.

**Amendment 2026-10-31.** At the maintainer's express request in the project
strategy discussion: distinguish repository governance from future project
coordination; add D9 and N9, retire N7, and record the revisit trigger and
improvement direction. The alpha done-means are unchanged. ADR-127–130 remain
draft proposals; this charter amendment does not ratify their technical decisions
or enable new runtime capabilities. The amendment takes effect after merge as
specified above.

**Amendment 2026-12-06.** Section 2 now reflects the 2026-11-04 acceptance of
ADR-127 through ADR-130 and records the delivery prerequisites for crew
recommendations and cross-repository coordination.

**Amendment 2026-12-11.** At the maintainer's express request, following the agent
brainstorm recorded in §2: alpha exits on six responsibilities rather than every
crew seat (ADR-163 (#6219), amending ADR-080); T12 gains the fresh-operator recovery
test as its exit check; T13–T15 are added; V1 and V2 follow the new exit rule and
theme set; D1 names E65; D10–D14 are added; §1 names the lookout.
**Retired T9 (2026-12-11).** The former theme, "The full crew reports for duty.
Every role in the table above reaches its done-means on this repository and on one
repository that is not this one", is retained here for historical citations only.
T13 carries the replacement exit rule; T9 is not an active theme and its identifier
is never reused. ADR-163 through ADR-168 were ratified by the captain on
2026-12-11; this amendment lands with or after the ADR-163 (#6219) record. It
enables no runtime capability ahead of the implementation those records direct,
and it takes effect after merge as specified above.

**Amendment 2027-01-01.** At the maintainer's express request of 2026-12-31: §2
states that grouping repositories to find and filter them, and to see together
what their own pages already show, for oneself or shared with others, is not
project coordination, so D9 and its revisit trigger do not apply to it. The
sentence on the later phase now names project coordination instead of project
work. D9, N9 and the alpha done-means are unchanged. This amendment enables no
runtime capability and takes effect after merge as specified above.
