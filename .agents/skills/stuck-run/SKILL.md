---
name: stuck-run
description: Find out why a Fishhawk run is not moving. Read-only; names the evidence and the regular next step.
---

# Find out why a run is not moving

This skill takes no action. Name the cause, the evidence and the next step, then stop: the operator decides whether to take it. Do not retry, clear, promote, cancel, approve or merge here.

## 1. Read

Take the run id from the user, or list the live runs with `fishhawk_list_runs`. Then:

1. `fishhawk_get_watch_status` for the repository: live runs, slots, the merge queue, stranded stages. It never writes.
2. `fishhawk_get_run_status`: the current stage and its state, `dispatch_hold`, `auto_dispatch`, `host_dispatch` (the dispatcher's state and its latest refusal for this run), `next_actions`.
3. `fishhawk_get_gate_view`: `merge_readiness`, `merge_candidate_queue`, `scope_overlap`, open concerns.
4. Only if those do not answer it: `fishhawk_get_merge_queue`, `fishhawk_list_audit` (oldest rows first, so page to the end), `fishhawk_doctor` for the host's capacity, `fishhawk_all_stop` with action `status`.

Reads 2 and 3 can write: they release an `until_merged` hold whose target has merged, record and announce a hold that can no longer be met, and add a `precedent_surfaced` audit row when an operator first sees a gate. If that must not happen, stay with read 1.

If `next_actions` already names a step and nothing below contradicts it, report that step. A hold, a stop or a `held` dispatcher goes before any advice to dispatch.

## 2. Match

| Cause | Evidence | Regular next step |
|---|---|---|
| The run is held | `dispatch_hold` with `held_by` and a reason | The user decides whether to clear it. A hold is a decision, not a fault |
| A parent run is held | `dispatch_hold` with `inherited: true`; the holder is an ancestor | The same, on the ancestor. Clearing the child does nothing |
| The hold waits for a merge that cannot happen | `until_merged_unsatisfiable` on the hold | The user clears the hold or, for a failed run or a closed pull request, brings the target back. A cancelled run cannot come back |
| The repository is stopped | `fishhawk_all_stop` status shows a stop; dispatches answer `repository_all_stop` | Name each stop that binds the run and who may release it (`release_by`) |
| The hold or stop could not be read | `dispatch_hold_unavailable` or `all_stop_unavailable` is true | Unknown is not free: dispatches are refused until the read works. Report it and read again |
| No free slot | The stage's `concurrency` block: `awaiting_concurrency_slot` with a position and `waiter_live: true` | Wait. Name the holders |
| Probably nobody waits for the slot any more | The same block with `waiter_live: false`: the waiter has not reported for a minute, for example because the MCP client reconnected. It may still be alive | Read again. If the run or its parent has `auto_dispatch`, the host dispatcher may have queued it: follow the `host_dispatch` rows. Otherwise, only if the stage still waits for a local dispatch and nothing else works on it, call the verb again that queued it: `fishhawk_dispatch_stage`, `fishhawk_run_stage`, `fishhawk_drive_run` or `fishhawk_run_children`. Another verb can start more than this stage. If nobody knows which one it was, ask the user |
| Nothing dispatches the run | The stage is pending or `awaiting_host_dispatch`, there is no `concurrency` block, no hold and no unavailable read, `runner_kind` is `local`, no gate before it is open, and neither the run nor its parent has `auto_dispatch` | Check that nothing else works on the stage. Then `fishhawk_dispatch_stage`, once per stage, or `fishhawk_run_children` for children. The dispatcher skips an unmarked run without a message ([#5240](https://github.com/kuhlman-labs/fishhawk/issues/5240)) |
| The stage waits for an implement stage before it | That implement stage has not finished, for example because a fix-up, a retry or a verify pass reopened it. A dispatch can answer `dispatch_not_admissible` with the reason `implement_not_finished`, or that a sibling stage is at work | Look at the implement stage first. If it works, wait. If it waits for a person, or its runner is gone, that is the cause: use its row. Once it has succeeded and nothing else holds the stage, the dispatcher or a live waiter goes on; if there is none, dispatch the stage again |
| A fix-up, retry or revive is refused because a later stage is at work | The answer says that the implement stage is not reopened, and names the later stage and its state | Follow the remedy in that answer: wait until the stage, its child runs or its deployment has ended. If its runner is gone, the runbook's section on `fishhawk_reap_stage` |
| A deploy was approved but did not start | The approval answered `implement_not_finished` and says that it is recorded; the stage is still `awaiting_deploy_approval` | Once implement has finished, another approver approves. With a single approver only a new run helps, so the user decides whether to cancel this one ([#6781](https://github.com/kuhlman-labs/fishhawk/issues/6781)). If the answer says that nothing was recorded, the same person approves again |
| The queue says verifying, but no runner works | `merge_candidate_queue.phase`. `verify_not_dispatched`: nobody started the pass, or its waiter is gone. `verify_queued`: it waits for a slot or already holds one; `verify_queue_status` says which. An audit row or a server log that says `verifying` is the recorded phase, not proof of a runner | For `verify_not_dispatched`, the step in `verify_next_step` |
| The dispatcher will try again | `host_dispatch.state` is `live` or `waiting`, for example with `refusal_code: concurrency_slot_queued`, but not with a code from the next row | Wait and read again; do not dispatch by hand, even if `next_actions` offers it. If the same code stays for more than 30 minutes (`refusal_first_at`), stop waiting and report it with its detail. `unverified` means that its state could not be confirmed: report that |
| The dispatcher waits for the implement review | `host_dispatch.state` is `waiting` with `refusal_code` `implement_review_in_flight` or `implement_review_not_started`; `refusal_first_at` says since when | This does not always end by itself: a review round can be lost or never have started. Report the review status and what `next_actions` offers. Dispatching acceptance by hand goes on without that review, so only the user decides it |
| The dispatcher holds it | `host_dispatch.state` is `held`; `refusal_code` tells a budget block, a paused campaign and a hotfix hold apart | The remedy for that code. A dispatch by hand passes a budget block and spends past the limit, so only the user decides it |
| The dispatcher does not start it | `host_dispatch.state` is `refusing`, `capped`, `paused`, `stale` or `absent`, with a refusal or tick failure code, a detail, times and paths where it has them | Report what the block says. `absent` can also mean another state directory, and `stale` a wrong clock or an unfinished pass: check the process before you call it stopped |
| The queue holds the entry | `merge_candidate_queue.state` is `held`, or the entry has a `yield_reason` | Follow its `next_step` and `note`; name the `live_run_id` |
| Waiting for a person | The plan or review stage is `awaiting_approval`; a scope amendment is pending; a concern needs a human | Name the decision and who may make it |
| The forge approval is missing or was dismissed | `merge_readiness.blockers` with `approval_dismissed`, or a merge answer `forge_approval_required` | Follow `details.next_step`: the answer can also mean a veto, or that the approval could not be read. If it says to approve, the user approves the current head |
| A check stays yellow | `fishhawk_audit_complete` is pending; its output names what is missing. `stage_not_terminal`: a stage or verify pass has not finished or not started. `review_pending`: an agent review is out. `merge_candidate_unverified`: the current head has no passed verify pass yet | Follow the named item. It does not wait for the approval, but the verify pass it needs can: if that pass has not started, look at the queue and approval rows. If the pass waits for the approval and the approval for this check, say so and let the user decide. Do not restart CI |
| The plan overlaps another run | `scope_overlap_hold` from `fishhawk_get_plan`, while the plan waits at its gate | Follow that text. Of two runs that both wait there, the one with the lower run id goes first; a run past its plan stage goes before both. Entries of class `stale` or `docs_only` hold nothing |
| The merge is refused because of an overlap | The answer `overlapping_implement_in_flight`, with `overlap.blocking`: another run resolves a conflict on the same paths. `overlap_undetermined`: the comparison was not possible, `overlap.reason` says why | Wait for the named stage, or for `overlap_undetermined` report the reason. An override is the user's decision |
| The host is short of memory | `host_dispatch` or a dispatch answers `host_memory_pressure` | Wait until it clears. Do not start more work |
| The stage says running, but nothing runs | The stage's wait status (`plan_`, `implement_` or `acceptance_stage_wait_status`) and the age of the last progress | First show that no runner is alive on its host. Then the runbook's section on `fishhawk_reap_stage` |

More than one cause can apply. Report all that you found, the one that acts first at the top.

## 3. Report

For each cause: one sentence, the field and value that show it, the next step and who may take it. If nothing matches, say so and list what you read. Do not guess, and do not suggest `--force`, a new run or a cancellation as a way around a hold, a queue or an overlap.

## References

- The operator runbook served by the Fishhawk MCP server (source: `backend/internal/mcpserver/runbook.md`)
- [Local operations](../../../docs/agents/operations.md) for host capacity and memory
