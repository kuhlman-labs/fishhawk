---
id: ADR-156
title: "Operator merge window: a run-less pull request's outside merge waits for a line turn"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5755
supersedes: []
superseded_by: []
amends: ["ADR-150", "ADR-152"]
applies_to: []
---

# ADR-156: Operator merge window: a run-less pull request's outside merge waits for a line turn

## Context

- **The cost.** An operator merges pull requests that have no run (decision records, configuration) outside Fishhawk, with an admin merge. ADR-152 (#5699) D4 keeps such merges unblocked and records them (`docs/adr/152-per-base-merge-ownership.md:93-106`). A queue entry cannot carry them, because an entry needs a run (`backend/internal/postgres/migrations/0101_merge_candidate_queue.up.sql:26`).
  - Each such merge that lands while a head is verifying, or holds a valid pass, invalidates that pass. ADR-093 D3 step 3 then re-advances and re-verifies.
  - From 2026-11-22 to 2026-11-29, 14 PRs were admin-merged to `main`, 12 of them with no run. Nine landed while a queue head was live, and six re-verify passes followed: 166 head-minutes. Six of the nine landed while the head was held by the merge overlap guard.
- **Above depth 1.** An outside merge between ADR-150 (#5641) D5's check (b) and the landing merge fires `merge_queue_landed_tree_mismatch` and stops the base (`docs/adr/150-speculative-merge-queue.md:259-262`).
- **Today.** Operators time these merges by hand.
- **ADR-151 (#5697) D6's maintenance window is a different record.** It wraps a host restart, opens through all stops on every served repository, and closes on a healthy start (`docs/adr/151-officer-of-the-watch.md:182-200`). ADR-151 D2(d) lets the watch open and close it (`:86`).

## Options

- **A. Keep timing by hand.** No product change. An operator cannot freeze admission, so a pass can start between the check and the merge.
- **B. An operator merge window: a base occupancy that schedules the outside merge between line turns (recommended).**
- **C. Queue entries for pull requests with no run.** The queue would verify and merge them like runs. That needs run-less entries, verdicts and approvals: a larger change than the problem.
- **D. A merge scope on ADR-151 D6's window.** ADR-151 D6 is a host-restart record, and the watch's grant over it, ADR-151 D2(d), is a closed set (`docs/adr/151-officer-of-the-watch.md:69`). A merge scope would widen that grant without its own decision. Rejected.

## Recommendation

**Option B.**

**D1. The window (amends ADR-152 D2).** An operator merge window is keyed by account, repository and base, and names one pull request. From take-effect it is a base occupancy under ADR-152 D2 (D5). Before that, only D3's barrier applies.
- It is not a queue entry, holds no ADR-109 ledger claim, and is persisted in its own record. ADR-109's ledger and its paths are unchanged.
- At most one window stands per base. A second open is refused `merge_window_exists`.
- **Only a run-less pull request.** Opening is refused `merge_window_pr_has_run` when the named pull request belongs to a non-terminal run or has an active queue entry. Such a pull request uses the queue, and ADR-152 D3's promote.

**D2. Authority.**
- An operator credential with the authority `fishhawk_merge_run` requires may open a window, the delegated operator-agent credential included. The outside merge itself still needs the forge's own merge permission.
- Any credential that may open a window may release any window on that base. Each act names its actor and is audited.
- This is the only new authority: a bounded, audited hold on one base's admission.
- The watch may not open or release one. ADR-151 D2(d) covers only ADR-151 D6's maintenance window.

**D3. The barrier.** From opening, no entry is admitted, no candidate is created and no pass starts on the base.
- Each is checked under the per-base lock, in the same transaction as the existing compare-and-swap (ADR-150 D7, `docs/adr/150-speculative-merge-queue.md:181-184`).
- A candidate build whose result commits after opening is refused, and that candidate is invalidated with cause `operator_window` (amends ADR-150 D4 and D7).
- A pass that is triggered but holds no verify slot has not started. Its slot grant re-checks the barrier, and a refused grant returns the entry to its pre-pass phase at its place.
- The barrier gates nothing else. It changes no train revision. A running pass completes, and only a green, current, eligible result may reserve and land under ADR-093 D3 or ADR-150 D5.

**D4. Taking effect.** The window takes effect when the base holds none of these:
- a running merge-candidate pass;
- at depth 1, a live head with merge intent and a valid passed or `not_required` verdict;
- above depth 1, a current green candidate in the contiguous passed prefix that begins at position 1;
- an unresolved landing reservation (ADR-150 D5);
- an outstanding merge dispatch (a ledger claim in `dispatched` or `dispatch_failed`).

A held or yielded entry needs re-admission before it can land, and a candidate behind one that needs a new pass cannot land, so neither blocks take-effect. Taking effect notifies the opener.

**D5. While in effect.** The base is occupied with ADR-152 D2's Effect (`docs/adr/152-per-base-merge-ownership.md:76`), and the operator merges the named pull request outside Fishhawk.
- **No bypass.** The window merges nothing and never names a run's pull request. It schedules the outside merge that ADR-152 D4 leaves unblocked. ADR-152 D3's "No bypass" is unchanged for every merge Fishhawk dispatches or arms.
- **Record (amends ADR-152 D4).** ADR-152 D4 records the base advance with its evidence-based attribution and deduplication. This record adds the window's id to it, and has it written even when the queue no longer owns the base. A window id does not establish attribution: `fishhawk`, `external` and `unknown` keep ADR-152 D4's existing predicates.
- **For the outside merge, ADR-150 D4 applies unchanged,** including its tree-difference predicate. This record's D3 separately adds the `operator_window` invalidation cause. While the window is in effect, this record's D4 boundary excludes a concurrent queue landing.

**D6. Closing and bounds.**
- **The window closes on whichever comes first:**
  - the named pull request observed merged or closed;
  - release;
  - its open bound, which runs from take-effect and pages the operator once.
- **Closing** ends the occupancy, and admission resumes onto the current base tip.
- **The wait bound** runs from opening. If the window has not taken effect by then, it pages the operator once and keeps waiting.
- **Declaring the bounds.** Both bounds are positive and declared; configuration supplies their defaults. They are separate from ADR-152 D2's occupancy bound.
- **A merge outside an in-effect window** is an ordinary outside merge: one made while the window still waits, or after it closes. ADR-150 D5's post-check and ADR-150 D6's mismatch and stop apply.

**D7. Relation to an ADR-151 all stop.** A stop does not close a window, and a window may open under a stop. The stop already refuses merge-queue pass admission and merge dispatch (`docs/adr/151-officer-of-the-watch.md:164-165`), and the outside merge is not Fishhawk work. Neither releases the other.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option B**, i.e. D1–D7 as stated in the Recommendation, with reviewer-supplied errata E1 and E2 accepted by the Captain at ratification. An operator merge window schedules the outside merge of a pull request that has no run between line turns: opening raises a barrier on new admission, candidate creation and pass start; the window takes effect at a landing-safe turn boundary as an ADR-152 D2 occupancy; it closes on the named merge, on release or on its open bound.

## Consequences

- **Gain.** A run-less merge lands between turns without interrupting a running pass. Earlier passes excluded by D4's boundary may still be invalidated.
- **Cost.**
  - **Persistence.** The window gets its own record and verbs, and the occupancy read gains windows; the queue read shows each window's pull request, state and age. It is its own E115 item (#5753). It lands after ADR-152 D2's ledger-claim occupancy (#4832), and before, or as a required check of, the train pump (#5648). Depth above 1 on this repository (#5655) waits for it.
  - **Waiting.** An admin merge waits for running passes and the passed prefix to land: one line turn at depth 1.
- **Unchanged.**
  - ADR-152 D1, D2's ledger-claim occupancy and its End conditions, D3 and D5. D4 is amended only by this record's D5: add the window id and record the window's base advance even when the queue no longer owns the base; attribution and deduplication remain unchanged.
  - ADR-150 apart from D4's added cause and D7's added refusal.
  - ADR-151 D6 and its grants.
  - ADR-093 and ADR-109.
- **Record metadata.** amends: ["ADR-150", "ADR-152"]; supersedes: []; applies_to: []

**Risks and residuals.**
- **An unnamed merge.** Nothing stops a different pull request being merged during the window. ADR-152 D4 records it, and ADR-150 D4 applies.
- **A long wait.** A head holding a valid pass that cannot land keeps the window waiting. Examples are a head held by the merge overlap guard, or by an all stop that refuses its landing. The wait bound pages the operator, who can release the window or merge outside without one. Six of the nine measured merges landed under an overlap hold, and a window would not have shortened those: it waits until the hold clears.
- **A yielded entry's pass** is staled by the window's merge.
- **Back-to-back windows** can hold the line repeatedly. Nothing bounds them in aggregate. Each is audited and paged past its bounds.

**Validation.**
- **Refusals.**
  - Opening for a pull request with a non-terminal run or an active entry is refused `merge_window_pr_has_run`.
  - A second open on the base is refused `merge_window_exists`.
  - A watch credential is refused.
- **The barrier.**
  - After opening, no entry is admitted and no pass starts. Removing the barrier check lets one start, and the test fails.
  - A late candidate result is refused and invalidated with cause `operator_window`.
  - A triggered pass waiting for a verify slot does not start, and keeps its place.
- **Running passes.**
  - A pass running at opening completes.
  - At depth 2, a green, current position 1 reserves and lands, and then the window takes effect.
  - A red or not-executed result does not land, and the window takes effect.
- **The boundary.**
  - A yielded depth-1 green head does not block take-effect.
  - A passed position 2 behind an unverified position 1 does not block take-effect.
  - An unresolved landing reservation blocks take-effect. Removing that check lets the window take effect early, and the test fails.
- **Races.** Opening and take-effect raced against admission, pass start and landing authorization never let a pass start or a landing dispatch while the window is in effect.
- **Closing.**
  - The named merge closes the window, and admission re-advances the next entry onto the new tip.
  - The open bound closes the window and pages once; the wait bound pages once without closing.
  - After closing on expiry, an outside merge between ADR-150 D5's check (b) and landing still produces the ADR-150 D6 stop.
- **The record.** The ADR-152 D4 record carries the window id, with attribution decided by ADR-152 D4's evidence, including on an empty base.
- **Arming.** `auto_merge` and the delegated arm do not arm while a window is in effect.
- **Stops.** A stopped green head does not dispatch while the window waits. Engaging or releasing a stop leaves the window unchanged.
- **Restart.** A window and both bound clocks survive a fishhawkd restart, in both states.
