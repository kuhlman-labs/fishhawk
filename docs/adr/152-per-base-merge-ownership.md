---
id: ADR-152
title: "Per-base merge ownership: every merge Fishhawk dispatches or arms goes through the queue"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5699
supersedes: []
superseded_by: []
amends: ["ADR-017", "ADR-090", "ADR-093", "ADR-109"]
amended_by: ["ADR-156"]
applies_to: []
---

# ADR-152: Per-base merge ownership: every merge Fishhawk dispatches or arms goes through the queue

## Context

ADR-109 (#4601) makes the merge queue own a merge **per run**. "While any queue entry, live or held, carries merge intent for a run", an inline `merge_run` refuses with `merge_queue_owns_merge` and the delegated arm only observes (`docs/adr/109-merge-queue-owns-the-merge.md`, Decision).

ADR-093 (#4224) D1 keeps an inline path: "An up-to-date PR with a valid pass for its exact head and base may merge inline, as today" (`docs/adr/093-fishhawk-owned-merge-queue.md:73`). D5 leaves external merges unblocked (`:94-96`).

ADR-017 (`:74`) and ADR-090 D8 leave the orchestrator's `auto_merge` stage to forge auto-merge.

So a level pull request can merge while another run's entry holds the line on the same base, and the live entry's pass goes stale (#4832). It happened twice:
- **2026-10-29.** #4829 merged inline while #4827's entry was verifying, which cost a second advance and pass.
- **2026-11-28.** In 11 h there were 9 queue merges, 4 inline run merges and 2 operator merges. Two of them staled a green head:
  - operator merge #5642, after 883f38d4's pass: 44 min of re-verify;
  - inline merge #5668, followed by operator record PR #5667, under 1fb93c6d's pass: 24 min.

  Each re-verify costs about 1,400 s of the single verify slot.

Speculative depth raises the cost (ADR-150, #5641):
- under D4, "a base tip whose tree differs from the current C₀'s tree invalidates every position";
- under D5, a move between a landing's pre-check and its merge stops the base at depth 1.

**The Captain's direction on #4832 (2026-11-29).**
- Make merge ownership per base.
- Cover the delegated arm, auto-merge, and the merges Fishhawk can intercept.
- Settle the ADR-150 D4/D5 interactions before #5655 raises this repository's depth.

## Options

- **A. Keep ownership per run, with guidance only.** No build. The cost grows with depth.
- **B. Per-base ownership for every merge Fishhawk dispatches or arms; merges outside Fishhawk are recorded, not blocked (recommended).**
- **C. Also block merges outside Fishhawk through forge branch rules.** These differ per forge and repository, would lock a human out of their own forge, and reverse ADR-093 D5.

## Recommendation

**Option B.**

**D1. When the queue owns the base.** The queue owns a base while any of these holds:
- it has a `live` entry;
- it has a `held` entry, including a yielded one;
- it has an unresolved landing reservation (ADR-150 D5).

A yielded entry is skipped by admission (`backend/internal/mergequeue/README.md:106-110`). New entries are therefore still admitted and serviced while it waits. The yielded entry keeps its merge intent (ADR-112 R3).

While the queue owns the base:
- **`merge_run` and the delegated arm.** Where either would have merged inline, it enqueues the run at the tail with its merge intent recorded (`merge_queue_entered`). Neither arms forge auto-merge.
- **The orchestrator's `auto_merge` stage.** It does not arm. It waits until the queue no longer owns the base and no occupancy (D2) stands, then arms under D2.
  - The end of ownership or of an occupancy re-advances each waiting stage, oldest wait first.
  - A stage that has waited longer than D2's bound pages the operator.
- **Merges outside the queue.** A merge outside the queue is allowed only when the queue does not own the base and no occupancy (D2) stands. While an occupancy stands on a base the queue does not own, `merge_run` and the delegated arm enqueue as above and the entry waits under D2. The `auto_merge` stage waits.
- **What this changes in earlier records.**
  - It replaces ADR-093 D1's inline bullet.
  - It widens ADR-109's ownership from "for a run" to "for the base".
  - It narrows ADR-017's and ADR-090 D8's auto-merge path by this rule only. ADR-090 D8's verify exclusion is unchanged.

**No exception for `provider_unsupported`.** ADR-112 R6 applies R1 and R2 to inline `merge_run` and the delegated arm as well as the queue (`docs/adr/112-queue-merge-forge-approval-predicate.md:145`; `backend/internal/server/merge_run.go:1032-1044`). A merge refused there is refused on every path today. This record changes nothing for it, and grants no exception to ADR-112.

**D2. Exclusion holds through the forge outcome.**
- **One lock on both sides.** The inline, delegated and arming paths decide under the per-base lock, which they take inside the run's merge-intent lock. The enqueue and admission paths take the same per-base lock.
- **A fourth ledger path.** The `auto_merge` stage claims the ADR-109 dispatch ledger as a fourth path, `auto_merge_stage`, before it arms (`backend/internal/orchestrator/orchestrator.go:4500`). This amends ADR-109.
- **Base occupancy.** A ledger claim on the inline, delegated, queue or `auto_merge_stage` path occupies its targeted account, repository and base, in state `dispatched` or `dispatch_failed`, until the End conditions below are met. Removing its queue entry, or making its run terminal, does not release occupancy. An unresolved ADR-150 landing reservation remains a separate barrier. `dispatch_failed` records an uncertain outcome (`backend/internal/mergequeue/store.go:1118-1132`).
  - A terminal run does not end occupancy. The `auto_merge` stage succeeds as soon as it arms, and its run completes while the forge auto-merge is still pending (`backend/internal/orchestrator/orchestrator.go:4488-4492`, `:609-611`). Cancelling a run does not disarm the forge either.
  - **Binding.** The occupancy is durably bound to the account, repository and base the dispatch targeted.
  - **Effect.** While a base is occupied, no entry on it is admitted, no candidate is built and no pass starts.
  - **End.** Occupancy ends when one of these happens:
    - the pull request is observed merged or closed;
    - the claim is released on forge evidence that nothing is armed and nothing was applied;
    - the operator reconciles the claim with that evidence.

    A re-arm keeps the occupancy, with no admission gap.
  - **Bound.** An occupancy older than a declared bound (by default ADR-112's approval wait) pages the operator. The queue read surface shows each occupancy's run, pull request and age.
- **A refused check.** A check that finds the queue owning the base, or the base occupied, writes nothing to the forge.
- **Every interceptable path.** Every Fishhawk-controlled or otherwise interceptable merge path, operator or forge, enforces D1 and D2 at its dispatch boundary. The implementing change inventories these paths and names those that cannot be intercepted.

**D3. Urgent work and a stuck line.**
- **No bypass.** No option merges outside the queue while it owns the base.
- **Promotion.** Urgent work uses the promote verb, within ADR-150 D4's rule that a position 1 holding a candidate, a live pass or a landing reservation is never displaced. A hotfix campaign's runs follow the same path.
- **A level head (amends ADR-093 D3 step 2).** At effective depth 1, an entry that reaches the head still level, with a valid pass for its exact head and the current base tip, merges on that pass without a new one. Above depth 1, the entry lands only under ADR-150 D5.
- **A line that cannot land.** The queue cannot land when a landing reservation is unresolved, a head is held on a dispatch claim, or an occupancy stands. No Fishhawk-dispatched merge then reaches the base until the operator resolves the blocker under ADR-150 D5 or ADR-109. The break-glass is a human merge on the forge outside Fishhawk, which D4 records.

**D4. Merges outside Fishhawk** stay unblocked (ADR-093 D5).
- **The record.** While the queue owns the base, each base advance is attributed once and recorded as `merge_queue_external_advance` when it is not a queue landing. Attribution reads the current dispatch claims and the durable `merge_dispatch_settled` history (`backend/internal/audit/categories.go:703`).
- **What the record names:**
  - the account, repository and base;
  - the prior and observed tips;
  - the pull request, or the pushed commit when there is none;
  - the forge-reported actor when the forge reports one, sanitised as forge-derived text;
  - an attribution:
    - `fishhawk` when a Fishhawk dispatch or settlement for that pull request exists, for example a late landing after a release (ADR-109 A2);
    - `external` when the forge's evidence shows another actor;
    - `unknown` when evidence is missing or unreadable.
- **Deduplication.** The base and the observed tip form the dedup identity, persisted across restarts.
- **Where it shows.** The queue read surface (ADR-150 D8) shows the record.
- **Unchanged.** ADR-150 D4's rebuild and D5's post-check apply to the move.

**D5. Interaction with the speculative train.**
- **At effective depth 1.** D1 changes only where a level run's merge lands: behind the head instead of ahead of it. ADR-096 and ADR-098 transfer is unchanged.
- **At any depth.** Joining the tail changes no earlier position, so under ADR-150 D4 it invalidates nothing ahead.
- **Sequencing on this repository.** This repository does not declare `merge_queue.depth` above 1 (#5655) until D1, D2 and D4 have shipped. This is an ordering of work. It adds no input to ADR-150 D1's effective-depth rule.

**Direction.** Automatic disarm of a forge auto-merge whose occupancy has passed its bound, or whose required checks fail. It requires an amendment of this record.

**Validation.**
- **Who owns the base.**
  - While another run's entry is live or held, including yielded, a level run's `merge_run` enqueues, and is admitted past the yielded entry.
  - It merges inline when the queue does not own the base.
  - While a landing reservation is unresolved, an inline merge enqueues.
  - A merge whose forge approval folds to `provider_unsupported` stays refused on the inline, delegated and queue paths alike (ADR-112 R6).
- **Arming paths.**
  - A delegated run that reaches may-merge while an entry is live joins the tail.
  - The `auto_merge` stage does not arm while the queue owns the base. It claims the ledger before it arms.
- **Occupancy.**
  - An entry enqueued while another run's auto-merge is armed is not admitted until that claim ends. Removing the occupancy check lets its pass start.
  - A claim marked `dispatch_failed` keeps the base occupied until it is reconciled.
  - An `auto_merge` run that has completed with its pull request still open keeps the base occupied. So does a cancelled run whose auto-merge is still armed.
  - While an occupancy stands with no queue entry, a level `merge_run` enqueues and its entry waits. With no entry on the base, a waiting `auto_merge` stage arms once the occupancy ends, oldest wait first. With an entry on the base, it keeps waiting.
  - A queue dispatch with an uncertain outcome, followed by cancellation at effective depth 1: dropping its entry admits no other entry, builds no candidate and starts no pass until that occupancy ends.
  - An occupancy past its bound pages the operator.
- **Racing.**
  - Racing an enqueue against an inline merge never produces a forge merge during a live pass on that base.
  - Removing the per-base lock on either side fails this.
- **The external-advance record.**
  - A base advance seeded outside Fishhawk while an entry is live writes one record attributed `external`.
  - A late Fishhawk landing after a release is attributed `fishhawk`.
  - Unreadable evidence is attributed `unknown`.
  - A replay after a restart writes no second record.
- **Depth.**
  - At depth 2, a tail join leaves positions 1 and 2's candidates and passes intact.
  - At depth 1, a level head merges on its existing pass, and a moved base forces a new pass.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option B**, i.e. D1–D5 as stated in the Recommendation; automatic disarm is a Direction and is not decided. This implements the Captain's 2026-11-29 ruling on #4832. The `provider_unsupported` case needs no exception, because ADR-112 R6 already refuses it on every path.

## Consequences

- **Cost.** A level pull request may wait one or more line turns, about 25 minutes each (measured 2026-11-28), where it used to merge at once. A routine-change auto-merge waits for the base to clear, but it never joins the line: a yielded entry awaiting an approval holds every waiting `auto_merge` stage until that entry clears or its intent is withdrawn. On GitHub, a yielded entry waiting on an approval sends every level merge through the queue until it clears.
- **Gain.** No merge that Fishhawk dispatches or arms can stale a live head, and the train's passes survive at depth.
- **Risks.**
  - An armed pull request with a red check occupies its base until the operator acts or the pull request closes. The bound pages the operator. Automatic disarm is the direction above.
  - A line that cannot land blocks every Fishhawk merge on its base until it is resolved. The break-glass is a human forge merge, which D4 records.
  - A human merge outside Fishhawk can still stale the line. It is recorded. The operating procedure (`docs/OPERATING_MODEL.md`, updated with the implementing change) is to wait until the queue no longer owns the base.
- **Implementation.**
  - #4832, re-scoped to D1 to D3.
  - The occupancy and external-advance records and their queue-surface fields, as children of E115 #5643.
  - #5655 gains the D5 sequencing.

**Relations.**

- **Amends:**
  - ADR-093 (#4224): D1's inline bullet, D3 step 2 at depth 1, and D5's external merges, which are now recorded and still unblocked.
  - ADR-109 (#4601): ownership per base, and the fourth ledger path.
  - ADR-017 and ADR-090: the auto-merge path, narrowed by D1 and D2 only.
- **Related:** ADR-092, ADR-112, ADR-150 (#5641), ADR-151 (#5697).

- **Record metadata.** amends: ["ADR-017", "ADR-090", "ADR-093", "ADR-109"]; supersedes: []; applies_to: []

## Amendment A2: occupancy and ownership never bar the run that holds them

Ratification: Captain, 2026-11-30 (issue #5789), ratifying the text as converged in the operator's ADR review (docs/adr/README.md § "Drafting and review"; round 2: Astra gpt-6-astra APPROVE, Fable claude-fable-5-2 approve_with_concerns, one low), with erratum E1 (Fable-supplied: the item-2 re-claim guard also excludes another run's occupancy), which the Captain accepted. Recorded by the operator. It changes no front-matter field. It is numbered A2, and this record has no in-body Amendment A1: the text filed as "ADR-152 Amendment A1" (#5752) was ratified as its own record, ADR-156 (#5755), which this record carries as `amended_by`.

**Context.**
- **What D1 and D2 say.**
  - D1: the queue owns a base while it has a `live` entry, a `held` entry or an unresolved landing reservation. While it does, `merge_run` and the delegated arm enqueue at the tail (`docs/adr/152-per-base-merge-ownership.md:51-59`). While an occupancy stands on a base the queue does not own, they also enqueue (`:63`).
  - D2's Effect: "While a base is occupied, no entry on it is admitted, no candidate is built and no pass starts" (`:77`).
  - D2's End: only the pull request being observed merged or closed, a release on forge evidence, or an operator reconcile ends an occupancy. "A re-arm keeps the occupancy" (`:80-83`).
- **The deadlock the literal text allows.** Run X's uncertain dispatch occupies base B. X is re-enqueued, and its entry is held behind another run's held entry Y. By D2's Effect nothing is admitted, so X's entry never reaches the head and X never merges. By D2's End nothing but X's own outcome, or an operator reconcile, ends the occupancy. The base stays stuck until the operator intervenes.
- **The self-ownership loop the literal text allows.** When X's own intent-bearing entry is `live`, D1 makes the queue own the base, so an inline `merge_run` for X would enqueue X behind itself. Today the inline path already refuses such a run with 409 `merge_queue_owns_merge`, because its own entry carries its merge intent (`backend/internal/server/merge_run.go:589-597`, `:2486-2490`; `backend/internal/server/merge_queue_merge.go:651`). The queue merges it on its green pass.
- **Where this arose.** #4832 implements ADR-152 D1 to D3. At its plan gate (run 89d4c24e, 2026-11-30) the operator ruled both exceptions below as necessary for liveness, conditional on this amendment.

**Decision.**
1. **The occupant's own entry goes next.** On a base occupied by run X:
   - X's own held entry, when it is not yielded, is the next entry admitted on the base: it is ordered ahead of every other run's held entry. This is an order mutation under ADR-150 D4, so the suffix it changes is invalidated.
   - Two limits apply. While another run's entry is live on the base, X's entry is not admitted until that entry leaves the live state. A position 1 holding a candidate, a live pass or a landing reservation is never displaced (ADR-150 D4): X's entry is then placed directly behind it, as a promotion would be. In both cases the base waits for D2's End or Bound.
   - For X's admitted entry, X's own occupancy also permits candidate building and pass start. All other admission, verification and dispatch rules remain in force.
   - A yielded entry of X rejoins only through ADR-112's re-probe clear, never because of the occupancy.
2. **The occupant's re-claim after a re-arm.** After an operator re-arm has removed X's `dispatch_failed` claim (ADR-109: the re-arm stays explicit and operator-only), X holds no claim while its occupancy stands (D2's End: "A re-arm keeps the occupancy"). X then re-claims on the path its entry state allows:
   - When X has an active queue entry carrying merge intent, the queue re-decides at X's admitted entry, and the inline path refuses `merge_queue_owns_merge`.
   - When X has no active queue entry, X's `merge_run` or delegated arm may re-claim inline instead of enqueuing under D1's occupancy bullet (`:63`). It may do so only while no other run's live or held entry, including a yielded one, no unresolved landing reservation and no other run's occupancy is on the same account, repository and base. Otherwise it enqueues under D1, and item 1 applies.
   - The check and the re-claim occur under the per-base lock inside X's merge-intent lock. The re-claim keeps the occupancy. A `dispatched` claim is never re-claimed.
3. **A run's own entry does not make the queue own the base against that run.** D1's ownership test excludes the calling run's own `live` or `held` entry on the same account, repository and base when that entry carries merge intent. That run's merge proceeds through the queue's merge-on-pass, and the inline path keeps refusing it with `merge_queue_owns_merge` (ADR-109). An own entry that carries no merge intent is not excluded: D1 applies as written. Every other run's entry, an unresolved landing reservation and any occupancy still count against the caller.
4. **Exclusion against every other run is unchanged.** Items 1 to 3 apply only to the run that holds the occupancy or the entry. For any other run, D1's ownership and D2's Effect hold exactly as written.
5. **What this changes in the record.** D1's ownership list (`:51-54`), D1's occupancy bullet (`:63`) and D2's Effect bullet (`:77`) each read with "except as Amendment A2 provides for the run that holds them".

**Consequences.**
- **Liveness.** A base occupied by X can progress through X's own entry or X's re-claim, except while another run's entry is live, while a position 1 holds a candidate, a live pass or a landing reservation, or while X's entry is yielded. Those cases wait for D2's End or Bound. The operator is still paged when the occupancy outlives D2's bound.
- **Ordering.** X's entry can move ahead of held entries queued before it, as an ADR-150 D4 order mutation. That is the only reordering. Promotion rules are unchanged.
- **Yields.** ADR-112 R3 and A1.3 still govern a yielded entry. An occupant whose entry re-yields is not re-admitted until a re-probe clears it, so admission cannot loop.
- **Unchanged.** D2's lock, binding, End, Bound and refused-check rules; D3; D4; ADR-150 D5; ADR-156's merge window.

**Risks and residuals.**
- **A yielded occupant.** If X's entry stays yielded, with or without a standing claim, the base waits for an ADR-112 re-probe clear or for D2's End or Bound. After a re-arm, a yielded X holds no claim and nothing is armed on the forge, yet the occupancy stands. The exits are a qualifying approval that clears the yield, or the pull request merging or closing. The operator page is the backstop.
- **A claim-less occupancy.** After a re-arm, D2's End items 2 and 3 have no claim to act on, so such an occupancy ends only by the pull request merging or closing, or by X's re-claim settling.
- **An occupant re-claim racing a held entry.** The re-claim and admission share the per-base lock (D2), so they serialize.

**Validation.**
- **The deadlock fixture.** X occupies B. Y is held ahead of X's non-yielded held entry. X's entry is admitted next, and the suffix Y belonged to is invalidated. Y is not admitted before X's occupancy ends.
- **The limits.** With another run's entry live, X's entry is not admitted. With a protected position 1, X's entry is placed directly behind it.
- **A yielded occupant.** X's yielded entry is not admitted by the occupancy rule. After an ADR-112 re-probe clear it is admitted next.
- **The re-claim.** After a re-arm, X with no queue entry re-claims inline on an otherwise empty base. With Y held on the base, X enqueues instead, and item 1 admits it next. A `dispatched` claim is never re-claimed.
- **Another run is still excluded.** Z, holding no occupancy, gets `base_owned` while X's occupancy stands.
- **Own entry.** An inline `merge_run` for a run whose own intent-bearing entry is live answers `merge_queue_owns_merge`. A run whose own entry carries no intent is treated under D1 as written.
