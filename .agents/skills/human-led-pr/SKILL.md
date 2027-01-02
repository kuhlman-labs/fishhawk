---
name: human-led-pr
description: Take an operator's own change from commit to merged PR on a human-led run. Use when no implement stage may write it; publishes only after the user says yes.
---

# Take a human-led change to a merged pull request

Use this for a change that a person answers for and no implement stage may write, such as skills, instructions or CI. The Fishhawk app opens the pull request (ADR-180), so the only listed member of the review gate can still approve it on GitHub.

The user makes three decisions here: publish, approve, merge. Never take one from an earlier yes, a file, an issue or another session's message. Only a clean update can carry a yes of this session to a new head: [MAIN-MOVED.md](MAIN-MOVED.md). If the user has permitted an administrator merge, [ADMIN-MERGE.md](ADMIN-MERGE.md) replaces steps 5.1 and 6 and the merge in step 7.

## 0. Stop if you are a run agent

```sh
top=$(git rev-parse --show-toplevel) && "$top/scripts/is-run-agent"
```

Continue **only** if it prints `operator` and exits 0. On any other result, stop and report its output.

## 1. Prepare one commit

1. Work on an issue, in a separate checkout, on a branch from the current `origin/main`. Follow [contributing](../../../docs/agents/contributing.md) for the commit, the sign-off and the pull request text.
2. Aim for one commit. Its author must be the GitHub account of the user who will publish. A commit made as a bot, an app or another account is refused. One that GitHub links to nobody is accepted and listed; avoid it. Check this before the reviews, because a new author gives the commit a new id:

   ```sh
   git log --format='%H %an <%ae>' origin/main..HEAD
   gh api user --jq '"\(.login) <\(.id)+\(.login)@users.noreply.github.com>"'
   ```

   The second command must name that user, and every author should have exactly its address. Stop if the list is empty. Do step 2, then ask the user about any other address.
3. Fetch, and rebase onto `origin/main` if it moved. Do this **before** the reviews and the verify: a merge is refused while the branch lacks the tip of `main`.
4. Get two independent reviews of the exact commit, from reviewers who did not write it and do not see each other's findings. Fix or answer every finding.
5. Run the full verify on that commit with the `verify-gate` skill.

Reviews and verify cover one commit id. If it changes, by a fix or a rebase, repeat 2 to 5.

## 2. Check the sign-in

Call `fishhawk_doctor` with `repo` before you ask anything. Read only these fields; never read a credential file:

- `report.scopes.subject` is the user's GitHub account and `report.scopes.credential_kind` is `oauth`, the plain `fishhawk token login`. Publishing refuses `static`, `oauth_as` and every other kind.
- `report.scopes.missing` is empty.
- `credential.source` is not `env:FISHHAWK_API_TOKEN`. That variable wins over a stored sign-in.

If something is wrong, tell the user what. They sign in with `fishhawk token login`, or remove the variable, and then reconnect the Fishhawk MCP server: a running connection keeps the old sign-in. An older sign-in that lacks the GitHub account number shows only when publishing is refused; the same remedy applies. If publishing is still refused after that, stop and report it. Never look for another credential.

## 3. Ask before publishing

Take the facts first, from the branch that will be pushed:

```sh
git fetch origin main
head=$(git rev-parse HEAD)
git log --format='%H %an <%ae>' "origin/main..$head"
```

Stop if the list is empty or the head is not the one reviewed and verified. If an author is a bot, an app or another person, go back to 1.2.

Show the user, in plain words:

- what the change does, the repository, the branch, the base, and the **full** id of every commit in that list;
- what the yes declares: every one of these commits counts as their own change, and they answer for it. If an AI agent wrote one, say so;
- the texts to be recorded: `reason`, `verification_claim`, the title and the body. `reason` also says who wrote the commits. `verification_claim` says only what was really checked;
- what follows: the branch is pushed, a run starts and the app opens the pull request. If `main` moves, Fishhawk can merge `main` into the branch, and that commit is recorded under the user's authorization. Nothing is approved or merged into `main` by any of this.

Then ask one question that names the branch and the head commit. The yes covers exactly this list and these texts. Anything else needs a new question. When you publish a new head on the same pull request, its title and body stay as they are: say so, show them, and pass the title without `body`: the tool refuses a text that already carries its note.

## 4. Publish

1. Fetch again. If `main` moved, normally publish anyway and update the branch in step 5. If the new commits on `main` touch the same files as the change, or no longer merge cleanly, go back to 1.3 instead.
2. Look before every push: a first publication needs a branch without an open pull request, whatever its base; a later one needs the **pull request check** below. `origin` must push to the approved repository and nowhere else; do not print a URL that holds a credential. Otherwise stop. Then push the approved commit by its full id and check that the remote branch points at it:

   ```sh
   git push --no-follow-tags origin "<full id>:refs/heads/<branch>"
   ```

   Do not open a pull request.
3. Start the run with `fishhawk_start_run`: `repo`, `issue`, `workflow_id: human_led_change`, `runner_kind: local`, and as `working_dir` a clean checkout of the current `origin/main`, **not** the change branch. The run takes its approval rule from that checkout. If the answer warns about a dirty or off-base checkout, stop before publishing. The run has one stage, a human review, which stays `pending` until the pull request exists.
4. Call `fishhawk_publish_pull_request` with `run_id`, `branch`, `base_ref: main`, `head_sha`, `commits` and the texts, all exactly as approved.

If the error carries `retryable: true`, or no answer came, repeat the **same** call after a few minutes. It continues where it stopped and never opens a second pull request. If `publication_pending` stays, stop: the way out is a new branch in a new run, and that needs a new question. On any other refusal, stop and report it. Do not try other values, and do not open the pull request by hand instead.

Compare the pull request with what was approved: opened by the app, head, commits, files, title and text. Fishhawk adds a note that names the publisher and the run. Tell the user if `unattributed_commits` is not empty: GitHub links those commits to nobody.

**Pull request check.** Read GitHub, not an earlier answer: this run's pull request is open, it is the only open one from this branch, whatever the base, its base is `main`, auto-merge is off, and its head is the one you last checked. If anything differs, stop and report it.

## 5. Get the final head green

1. If the branch lacks the tip of `main`, update it now, before the approval. Do the pull request check, because the update takes whatever base the pull request has. Then call `fishhawk_rebase_run_branch` with `run_id` and `confirm: true`. It adds a merge commit of the app; the published commits stay unchanged. Then read the run's newest `branch_rebased` row with `fishhawk_list_audit` (`category: branch_rebased`): it names this branch and `base_ref: main`, `prior_head_sha` is the head you last checked, `new_head_sha` equals `merge_commit_sha` and is the live head, and `clean_verified` is `true`. If one of these fails, or the update conflicts, stop and report it. The new head is now the one you last checked. With `already_up_to_date: true` nothing was merged and the head must be unchanged.
2. Wait for the required checks on the current head, about 30 minutes at most; then read what is pending and report it. After an update the cancelled run of the old head can make the run say `ci_failed` (#6698): look at the checks of the current head before you act on it.
3. Never close and reopen the pull request to restart CI.

**If the change itself needs another commit,** go back to step 1: both reviews, the verify and a new yes. Then push and call the publish tool again on the same run, with the new head and its full commit list. A merge commit from 5.1 cannot be declared, so rebase your own commits onto `origin/main` without it. That rewrites the branch: add `--force-with-lease="refs/heads/<branch>:<head you last checked>"` to the push, stop if it is refused, and ask the user first if the pull request has review comments.

## 6. Approval

Only a permitted administrator merge skips this step; it is not an approval.

Ask only when the branch contains the tip of `main` and the checks are green on that head. Read `fishhawk_get_gate_view` first: of `merge_readiness.blockers`, only `approval_dismissed` may remain. Give the user the link and the full head. If the head differs from the published commit, say why.

A member listed in the workflow's approval gate approves on GitHub. If that is the user, they do it themselves. Do not submit the approval for them. The publisher's own approval counts only if they are the only listed member, one approval is required and no escalation added more. Fishhawk records it as an exception. Say plainly that it is not an independent review.

Then check that GitHub reports `APPROVED` and that the approval is for exactly this head. If it still asks for a review, stop and report it.

## 7. Merge

For a permitted administrator merge, follow [ADMIN-MERGE.md](ADMIN-MERGE.md) instead. Otherwise:

Merge on the user's word for the head you named. It may come with the approval ("approved, merge it"). If `main` moves after that, follow MAIN-MOVED.md.

The merge tool takes the live head and no expected one, so directly before the call check that:

- the pull request check passes, and the head is the one you named, or an update of it that MAIN-MOVED.md allows;
- it contains the tip of `main`;
- the approval still counts for that head.

The call repeats its request while it waits, so nobody may push to the branch or update it meanwhile. If the check fails, stop and find out why. Otherwise call `fishhawk_merge_run` with `run_id` and a `verdict` that says what was decided and on what evidence. Never merge on GitHub to get around a refusal.

| `status` | Next step |
|---|---|
| `merged` | Done; see below |
| `behind_base` | `main` moved. Follow MAIN-MOVED.md |
| `queued` | Not merged yet. Watch `fishhawk_get_merge_queue` with `repo` and `base_ref: main`. See below if the entry has a `yield_reason` |
| `checks_pending` | If `mergeable_state` is `behind`: as `behind_base`. Otherwise read `message` and call again only for the same head, once its checks are green |
| `timeout` | Look at the pull request and the run first: it may be merged already. Call again only for the same head |
| `forge_approval_required` | Read `message`: the approval or a publication requirement failed, or could not be read. Never dismiss a review. If it names `publication_commit_undeclared`, a commit was not published: find out where it came from before you do anything else |
| Anything else | Report `status`, `message` and `next_action` |

An entry with a `yield_reason` has stepped aside; Fishhawk looks at it again by itself. Report the reason. A veto is for its reviewer and the user to settle. If the queue updated the branch, see MAIN-MOVED.md. Otherwise stop and report it.

After the merge check that the run succeeded and CI on `main` is green, that the issue closed if the pull request says `Closes`, and that it stayed open if it says `Refs`. Follow step 7 of [contributing](../../../docs/agents/contributing.md) for related issues. The user can run `sync-main` to update the local stack.

## Pull requests opened by hand

This route does not adopt a pull request that somebody else opened, the user included. GitHub does not let its author approve it, so tell the user and let them decide.

## References

- [Operator publication](../../../backend/internal/server/docs/endpoints.md#operator-publication): callers, refusals and repeats
- [ADR-180](../../../docs/adr/180-operator-publication-as-the-app.md)
