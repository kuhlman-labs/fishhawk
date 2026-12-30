---
name: sync-main
description: Update the local Fishhawk checkout and stack after a merge. Use for pull main, sync, update local or post-merge requests.
disable-model-invocation: true
---

# Sync main after a merge

`scripts/dev post-merge [<issue>] [--start-deps]` does the whole walk:

1. `git pull --ff-only origin main`
2. `scripts/cleanup-merged`
3. an optional issue-closed check
4. `reload`, which rebuilds all five binaries, restarts fishhawkd and gates on `/healthz`

The command is the easy part. The judgment is in **whether it is safe to pull and restart right now**.

## Operator-only: stop if you are a run agent

This skill stops services or deletes state, and its confirmation steps need a human. Before anything else:

```sh
top=$(git rev-parse --show-toplevel) && "$top/scripts/is-run-agent"
```

Continue **only** if it prints `operator` and exits 0. On any other result, stop, do nothing, and report its output to the user. That includes `run-agent: …`, a `git` error (you are not in a repository checkout), and a missing script (this checkout predates the guard). The contract lives in `scripts/README.md` § "`is-run-agent`".

## 1. Is anything live? (stop and ask if yes)

```sh
pgrep -fl '[f]ishhawk-runner .*--run-id' || echo no-live-runner
git branch --show-current; git status --short
```

If the fishhawk MCP tools are available, also run `fishhawk_list_runs` and look for runs in a non-terminal state whose `working_dir` is this checkout. `post-merge` itself queries `GET /v0/restart-blockers` and refuses on what it reports (`scripts/README.md` § "Restart-blocker guard for reload / post-merge"). Each of these makes a pull or restart harmful:

| Live state | What a pull / restart breaks |
|---|---|
| A runner mid-stage | Restarting fishhawkd can strand its stage in `running` (recoverable only via the REST `reap-failure` endpoint). `post-merge` refuses on its own; `--force` needs the user's explicit OK |
| A decomposed parent with children not yet dispatched | Advancing `main` can break each later child's seed. `post-merge` refuses (`undispatched_child`). Known false positive: children of a CANCELLED or otherwise terminal parent are still reported (#4184, #4186). Confirm the parent is terminal before asking the user for `--force` |
| A review round in flight that a restart would not re-dispatch | Advisory rounds are re-dispatched at boot (ADR-091). A gating-authority round, a capped round, or one whose inputs cannot be rebuilt is still terminated as failed. `post-merge` refuses on it (`review_in_flight`); `--force` needs the user's explicit OK |
| The user is awaiting (`fishhawk_await_*`) on another run | The restart kills the await with `connection refused` |

If any apply, report what's live and **hold**. Offer to do the safe parts now (delete stale local copies, prune branches) and pull later.

## 2. Clear files the pull would refuse

A pull can refuse when a local, previously-ignored or untracked file sits at a path the merge now tracks (e.g. a hand-copied `.claude/settings.json`). For each such path, compare it with the merged version and delete it only if identical:

```sh
git fetch -q origin main
git show origin/main:<path> | cmp -s - <path> && echo identical
```

If the file differs, show the diff and ask. Never discard local edits silently.

## 3. Pull and reload

If the merge brings a migration or changes authorization, use the backup route in [deploy-local](../deploy-local/UPDATE.md) instead.

Requires: on `main`, with a clean tree.

```sh
scripts/dev post-merge <issue-number-if-known> --start-deps
```

- A diverged local `main` fails loudly by design. Don't resolve it with a merge commit; show `git log --oneline origin/main..main` and ask.
- When the pull changes `scripts/dev`, `post-merge` re-executes the pulled copy with the original arguments. It validates the hand-off and repeats the restart guards before continuing. Set `FISHHAWK_DEV_POST_MERGE_REEXEC=0` to keep running the loaded copy. If the pulled script fails at top level, fix it before running `scripts/dev reload` to restore the dispatcher (#5404). See the [post-merge hand-off](../../../scripts/README.md#re-exec-of-a-pulled-scriptsdev-5224).

## 4. Confirm the new code is live

- **fishhawkd:** `/healthz` `git_sha` equals `git rev-parse --short HEAD`.
- **fishhawk-runner:** spawned fresh from `bin/` per stage, and `post-merge` rebuilds it (`reload` forces `--all`). When the merge changed runner stages (e.g. ADR-090's merge-candidate verify-only stage), confirm `bin/fishhawk-runner version` shows the new GitSHA. Never restart fishhawkd alone: a stale runner silently ignores new stage instructions.
- **fishhawk-mcp:** relay the closing banner verbatim.
  - `auto-swap` / `schema_major_shim`: this is an expectation, not a confirmed swap. Confirm with `fishhawk_doctor` or a version-returning MCP call showing the new GitSHA. If it is stale, run `bin/fishhawk-mcp-shim --status`, then the user reconnects the MCP client.
  - `ACTION REQUIRED` / shim rebuilt: the user must reconnect their MCP client (`/mcp` in Claude Code).
  - An ordinary MCP rebuild can print `VERIFY` when the bounded registration probe was inconclusive before teardown. Check the GitSHA with a version-returning MCP call. If it is stale, inspect `bin/fishhawk-mcp-shim --status` and reconnect.

Report: the new HEAD, which branches were pruned, the healthz SHA, and the banner. Flag anything you held back.
