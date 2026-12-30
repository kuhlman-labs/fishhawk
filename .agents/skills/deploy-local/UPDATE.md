# Update the local stack with a backup

Use this when an update brings a database migration or changes authorization, or when the user asks for a backup first. For an ordinary merge, use [sync-main](../sync-main/SKILL.md).

This is for the local stack only. Three rules hold throughout:

- Never pass `--force`, and never migrate down.
- Never restore a backup over live data without the user's yes to exactly that.
- A held run and a slice that is not dispatched yet are the user's decision, not a reason to force.

Run everything from the main checkout. `U` is `.agents/skills/deploy-local/update.sh`; it stops for a run agent, as step 0 of [SKILL.md](SKILL.md) does.

## 1. Ask, then check

First settle the environment that the new server will start with, and use one shell for all steps. If your tool starts a new shell for each command, repeat the exports and unsets every time, and set `target` to the full commit printed in step 1. Never compute `target` again. If the environment changes later, start again here.

- Settings that someone gave on the command line at the last start are lost in a restart. Ask the user for them and export them now. Lasting ones belong in `.env`.
- The server does not get everything from this shell. `scripts/dev` prints the names it leaves out and adds them to `logs/fishhawkd-env.log`. Something that fishhawkd needs belongs in `.env`, except the two consents that `scripts/README.md` names. Model and AWS credentials, their config directories, the PostgreSQL connection variables, `FISHHAWKD_*` and `OTEL_*` still come from this shell, so unset any that belong only to this session. If `FISHHAWK_RUN_AGENT` or `FISHHAWK_RUN_ID` is set, stop; never unset it.
- If something on this machine restarts the stack by itself, pause it now and start it again after the update.

Then ask the user four things:

- Is another session or person using the stack? A process check does not show someone who is waiting for an answer from it.
- Is an agent review running? Reviews run inside fishhawkd. `check` reports only those that a restart would lose. One that starts again afterwards is not reported, and its work so far is paid for twice.
- Does another Postgres on this machine, or a tunnel to one, use the same port? `backup` cannot see that and could then save the wrong database.
- Is the host dispatcher paused on purpose? The update starts it again without the pause. To keep it off, export `FISHHAWK_DEV_HOST_DISPATCH=0` as well. `.env` goes before the shell, so go on only if `check` prints `host dispatcher: stays off`.

```sh
git fetch -q origin main
target=$(git rev-parse origin/main)   # one fixed commit for all steps
echo "$target"
$U check
$U changes "$target"
```

`check` needs the `main` branch, a clean tree, no live runner, no running verify and no restart blocker. If it says STOP, report why and wait, or ask. Do not work around it. If the server is down, neither `check` nor `changes` can pass. Say so, and ask the user whether to go on with `backup` alone. It prints the applied migration; compare the target's migrations with it by hand. If it prints UNKNOWN, stop: the recovery sections of `backend/internal/postgres/README.md` come first, and the user decides.

`changes` lists the migrations and the best-known authorization files that the target adds to the database and the server as they are now. The second list is only a hint: any handler can change who may do what. Read the merged pull requests too. For each new migration, follow the "Before crossing" checks in `backend/internal/postgres/README.md` and the topic it names, against the version the database is at now. If a migration has no such section, say so and read its SQL. An update that crosses several migrations is rehearsed on a disposable copy first. Do not continue while one of these is open. If authorization changes, the inventory in the [auth change checklist](../../../docs/agents/change-checklists.md) comes first. Take it through the [token-migrate](../token-migrate/SKILL.md) skill, which checks the database, with a fishhawkd built from the target in a worktree (`--for` and `--bin`). The running one would compare with its own older default scopes. Tell the user what the update brings, and whether going back will be possible (step 4).

## 2. Prebuild, then back up

```sh
$U prebuild "$target" && $U check && $U backup
```

`prebuild` builds all five binaries of the commit in a scratch worktree, so a broken build shows up while the old stack still runs. It takes minutes, so it comes before the backup.

`backup` writes an owner-only dump, names its time and proves that its contents can be listed. That does not prove a restore. It stops if the server uses another database than the local container's. Writes that arrive after its start may be missing, so go on to step 3 at once. The dump holds everything in the database: do not copy it elsewhere, and never commit it.

## 3. Update and verify

Run this in the same shell as steps 1 and 2.

```sh
scripts/dev post-merge --expect "$target" --start-deps &&
  $U verify "$target"
```

`post-merge` first compares `origin/main` with the target. If they differ, it refuses and changes neither the checkout nor the stack; start again with the new commit. Then it pauses the host dispatcher, so that no runner starts in between, runs its own guards, moves `main` to exactly the target, deletes local branches that are already merged, rebuilds, applies the migrations and restarts. If a guard refuses, stop and report it.

`verify` compares the running server with the commit, and the applied migration with the newest one in the commit. Then follow steps 3 and 4 of [SKILL.md](SKILL.md): the runner has the new version, and the MCP banner is passed on word for word. Report the backup's path and time too.

## 4. If the update is bad

Fixing forward is the default. Collect the log, keep the backup and tell the user.

| The update brought | Going back |
|---|---|
| No migration | The old build can run on the database. It needs the user's yes, because it moves the shared checkout off `main` |
| A migration | The old build is safe only if the README of the package that owns the migration says so, with its conditions. Keep the migration files: `scripts/dev` runs `migrate up` first, and a build that lacks the applied migration stops there, with the server already down. So go back with a new commit on `main` that reverts the code only |
| New credentials or a token binding | First stop issuing, then revoke what the old build cannot judge. See [apitoken](../../../backend/internal/apitoken/README.md) § Rollout and rollback |

Restoring the backup loses everything written since: runs, audit rows, approvals and tokens. Say from when the backup is and what would be lost, then ask. Restore into a separate database first and look at it.
