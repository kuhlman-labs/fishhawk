# When `main` moves after the approval

A merge needs a branch that contains the tip of `main`. If Fishhawk merges `main` into the branch after the approval, the approval and the user's word to merge can stay valid. Only a word that the user gave you in this session counts, and the approval does not replace it.

## Update the branch

Do step 5.1 of [SKILL.md](SKILL.md) and wait for the required checks on the new head. Ask for nothing yet.

The approval and the word stay valid if all of this is true:

- **Only clean updates.** Begin with the head that you named to the user when you asked. Do not take it from the review: GitHub may show the new head there. Then read this run's `branch_rebased` and `conflict_resolution_pushed` rows after it, in order. Each `branch_rebased` row names this pull request, this branch and `base_ref: main`. Its `prior_head_sha` is the head before it, its `new_head_sha` equals its `merge_commit_sha`, and `clean_verified` is `true`. Rows with `already_up_to_date: true` change nothing; skip them. There is no `conflict_resolution_pushed` row. The last `new_head_sha` is the live head.
- **The approval still counts.** GitHub shows the pull request as `APPROVED`, and the user's approval is not dismissed. GitHub dismisses it if the update changed the pull request's diff, so read it every time.
- **The change is not protected.** For a protected change (the list in [ADMIN-MERGE.md](ADMIN-MERGE.md)) name the new head and ask for the user's word again. The approval on GitHub can stay. ADR-121 D5 requires a new adoption of every new head for its tier I; this skill asks for all protected changes. The word is not that adoption: Fishhawk has no gate for it yet.

Then merge as in step 7, and name both heads in the verdict and in your report. If the run already has a verdict from an earlier call, Fishhawk keeps that one: say so.

If you cannot establish one of these points, stop and report it. If only the approval was lost, repeat steps 6 and 7 for the new head. After another commit, a conflict or a merge of `main` by hand, the way on is "If the change itself needs another commit" in step 5: it needs a new publication as well.

## The queue updated the branch

The merge queue can make the same update, and nobody has asked for a merge of the new head. Then the entry steps aside. Its `yield_reason` is `operator_publication_held`, and `yield_detail` says that no merge was requested for exactly the current head. Another reason can come first: a failed or pending check, or `forge_approval_dismissed` if the update cost the approval. It changes once the checks are green and the approval is there.

1. Check the update's audit row as above, and the pull request with the new head.
2. Wait for the checks. Decide by the points above whether the approval and the word are still valid, or get new ones.
3. Wait until the `yield_reason` is `operator_publication_held` for the missing request. Its `yield_detail` can be out of date. Then read the entry and the pull request once more. Only if it is the same entry with the same reason, and the head is still the one you checked, call `fishhawk_withdraw_merge_intent` with `run_id` and a `reason`. Once it has succeeded, request the merge again as in step 7.

In any other case stop and report it.
