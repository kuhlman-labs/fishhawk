# fishhawk-mcp-shim

Stdio **session-survival supervisor** for the [`fishhawk-mcp`](../fishhawk-mcp/) MCP server ([ADR-060 / #1921](https://github.com/kuhlman-labs/fishhawk/issues/1921)).

## Why

Claude Code owns the MCP server subprocess and does **not** reconnect a restarted stdio server. A `scripts/dev reload` that rebuilds `fishhawk-mcp` leaves the live session pointed at the old binary until the operator runs `/mcp` by hand (see [ADR-021 gotcha](../fishhawk-mcp/README.md) and the dev-loop reconnect banner). The shim closes that gap: it sits between the client and `fishhawk-mcp`, watches the child binary for a rebuild, and hot-swaps it under the live session so the tool set refreshes with no manual reconnect.

## Scope: the STDIO path only (ADR-076 slice 2 / #2390)

The shim supervises the **stdio** `fishhawk-mcp` child. It has nothing to do
with fishhawkd's `/mcp` route, which serves the same tool registry over
streamable HTTP on fishhawkd's own listener.

A client connected to `/mcp` needs no reconnect-after-rebuild dance: a
`scripts/dev reload` restarts `fishhawkd` itself, and the client reconnects to
the same URL, so there is no long-lived subprocess holding stale code the way
the harness-owned stdio child does. (Claude Code will not re-establish a dropped
HTTP MCP connection on its own either — that is a client-side gap, not a stale
binary, and is E66's concern rather than the shim's.)

The `childTransport` seam mentioned below is what would let a future phase point
the shim at that HTTP upstream instead of a stdio child; nothing in #2390
changes the shim.

## How it works

The shim spawns `fishhawk-mcp` as a child over pipes and passes newline-delimited JSON-RPC frames **byte-verbatim** in both directions. It parses only (a) the client's `initialize` request (recorded with the child's response), (b) the protocol version a client stamps into each request's `params._meta` and the client's `subscriptions/listen` request (both SEP-2575, see the two-protocol contract below), and (c) message ids, for in-flight request tracking.

- **Content poller** — a sha-256 poll (never mtime; a reload rebuild can be a byte-identical no-op) over the child binary path, with a settle debounce so a half-written `go build -o` output never triggers a swap.
- **Swap** — on a confirmed content change the shim quiesces (waits for zero in-flight client requests up to `--quiesce-timeout`; on timeout it defers the swap to the next idle moment — it never kills a child mid-request), SIGTERMs the old child (SIGKILL-escalated to its process group after a grace period), spawns the new binary and **re-establishes the session per the protocol the client negotiated** (the two-protocol contract below), then synthesizes `notifications/tools/list_changed` upstream so the client re-reads the tool set.
- **Crash recovery** — a crashed child is respawned with capped exponential backoff through the same re-establishment path; any requests orphaned by the crash get synthesized JSON-RPC error responses so the client is never stranded. A stateless session's listen stream is never orphan-errored (an error under its id would tear the client's subscription down for good) — it is re-sent to the respawned child instead.
- **Swap gate** — a swap needs a re-establishable session. A **stateless** session always has one (nothing to replay), so the gate opens on it directly. For a **legacy** session the gate allows the swap when the handshake completed; when the handshake was never MATCHED but an `initialize` **is** recorded and the child has served at least one result-bearing response, it **presumes** the handshake and allows the swap (recording `handshake_presumed`); and it refuses — saying which — when no `initialize` was ever recorded, or when there is no served-result evidence yet.

### The two-protocol contract (#2460)

MCP protocol **2026-07-28** ([SEP-2575](https://modelcontextprotocol.io/seps/2575-stateless-mcp)) removed both things the original swap was built on: a client on it never sends `initialize` (it opens with `server/discover`, stamps the negotiated version into every request's `params._meta` under `io.modelcontextprotocol/protocolVersion`, and re-sends its capabilities on each request), and it receives list-changed notifications only over a long-lived `subscriptions/listen` **request** that is answered by notifications, never by a response, for the life of the subscription. Left unhandled, such a session would never swap — the gate would refuse forever with `deferred_no_initialize_recorded`, and even past the gate the unanswered listen request would pin quiesce in `deferred_in_flight`. The shim therefore keeps two session models. The classification is revisable in exactly ONE direction — **stateless → legacy** the first time an `initialize` request is seen, never the reverse (#3288, below):

| | **legacy** (`≤ 2025-11-25`) | **stateless** (`≥ 2026-07-28`, SEP-2575) |
|---|---|---|
| Classified from | the absence of a stateless version in any request's `_meta` (the default) | the first upstream request whose `params._meta` carries a protocol version `≥ 2026-07-28` (the go-sdk client stamps every request, so `server/discover` sets it) **and** no `initialize` has been seen; an `initialize` reclassifies the session legacy and latches it there for the life of the shim |
| Recorded | the client's `initialize` request and the child's response | the client's `subscriptions/listen` request, byte-verbatim, and its JSON-RPC id (`listen_stream_id`); the listen request is **never** counted as in-flight, so quiesce does not wait on it |
| Re-established on swap / respawn by | replaying the recorded `initialize` under a synthetic collision-proof id (response swallowed), then `notifications/initialized` | re-sending the recorded `subscriptions/listen` to the fresh child **under its original id** — that id is what the child stamps into every notification it routes over the stream (`io.modelcontextprotocol/subscriptionId`), so subscription correlation survives the swap |
| Client told the tool set changed by | an untagged `notifications/tools/list_changed` | the same notification tagged with the listen id in `params._meta` (untagged when the client opened no listen stream) |
| Swap gate | handshake done / presumed / refused, as above | always open |

The legacy ladder is byte-for-byte the pre-#2460 behaviour; the stateless arm sits in front of it.

**Reclassification: a refused `server/discover` (#3288).** The go-sdk v1.7.0 client stamps `2026-07-28` into its `server/discover` request *before* it knows whether the server supports the RPC. A version-skewed (pre-SEP-2575) child answers method-not-found, the client falls back to the legacy `initialize` handshake — and the shim has already classified the session stateless from the probe. So an `initialize` request reclassifies the session **legacy**: the next swap replays the handshake instead of skipping it, which is what stops the fresh child coming up un-initialized and the client's next call failing with `method "tools/list" is invalid during session initialization`. Three rules make that safe:

- **Legacy wins on the same frame.** An `initialize` carrying a stateless `_meta` stamp classifies legacy — it is conclusive evidence of an initialize lifecycle, and classifying it stateless would skip the very handshake it establishes.
- **The classification is latched.** Once an `initialize` has been seen, no later frame may put the session back on the stateless arm, whatever protocol version its `params._meta` carries — including the go-sdk's own post-fallback requests.
- **Reclassification drops any recorded listen stream**, so `listen_stream_id` is empty for the now-legacy session as the state-file table says. That cannot discard a live subscription: a SEP-2575 client opens `subscriptions/listen` only *after* a successful `server/discover`, which is exactly the case in which no fallback `initialize` is ever sent.

The end-to-end proof drives a real go-sdk v1.7.0 `mcp.Client` through the supervisor against two real `mcp.Server` children (`protocol_stateless_e2e_test.go`): the client's `ListTools` reflects the new child after a swap, a tool added to the fresh child afterwards is announced under the original subscription id, the negotiated version equals the shim's `statelessProtocolVersion` constant (so a go-sdk bump that moves the latest protocol reddens `TestNegotiatedVersionMatchesShimConstant` by name), a legacy-handshake client still gets the full replay, and `TestDiscoveryRejectionFallsBackAndReplaysHandshake` drives the #3288 shape end to end — a stock client against a child that REFUSES `server/discover`, so the probe reaches the shim and classifies the session stateless before the fallback `initialize` reclassifies it, and the post-swap `ListTools` proves the fresh child was handshaked.

The child connection sits behind a small `childTransport` seam so a later phase can substitute a streamable-HTTP upstream — the [#655](https://github.com/kuhlman-labs/fishhawk/issues/655) gateway phase-0 constraint.

## Diagnosing a shim that stopped swapping

The [#2831](https://github.com/kuhlman-labs/fishhawk/issues/2831) failure shape: the shim is alive, the child is alive, `bin/fishhawk-mcp` was rebuilt hours ago — and the session is still on the old binary, with nothing said about it. The tell is a tool call returning a `git_sha` that does not match `git rev-parse --short HEAD`.

```sh
bin/fishhawk-mcp-shim --status                      # every live shim, human-readable
bin/fishhawk-mcp-shim --status --stale-only         # machine mode: stale entries only, silent when clean
```

`--status` spawns no child and reads no stdin — it only reads the state dir, so running it against a live session is safe. It also prunes the leftover snapshots of shims that are no longer running — and only those (see below). It hashes each snapshot's `child_path` to compare against the launch baseline, but only when that path is a **regular file**: `child_path` is untrusted input, and opening a FIFO or a device node would block a reader that has no timeout. Anything non-regular, unstattable or unhashable classifies `pending`, never `stale`.

### The state file

Every running shim writes `<state-dir>/<shim-pid>.json` on each watcher tick and each swap-state transition. The write is atomic (temp file in the same dir, then `rename`), so a reader sees a whole snapshot or the previous one — never a partial write. The document is flat, schema `fishhawk-mcp-shim/state/v1`:

| Field | Meaning |
|---|---|
| `shim_pid`, `shim_git_sha` | which shim wrote this, built from which commit |
| `child_pid`, `child_path` | the running child — the same pid a `ps` table shows |
| `child_launch_hash` | sha-256 of the bytes the child was launched from |
| `pending_swap_hash`, `pending_since` | the confirmed content change waiting to be applied, and since when |
| `session_protocol` | `legacy` (initialize handshake, replayed on swap) or `stateless` (SEP-2575, re-subscribed on swap) — see the two-protocol contract |
| `listen_stream_id` | the raw JSON-RPC id of the client's recorded `subscriptions/listen` request; empty for a legacy session or a stateless client that opened no stream |
| `handshake_done`, `handshake_presumed` | whether a legacy session can be replayed, and whether that was inferred rather than observed (both stay `false` for a stateless session, which needs neither) |
| `served_results` | result-bearing child responses — the evidence the presumption keys on |
| `in_flight`, `oldest_in_flight_id`, `oldest_in_flight_since` | what is holding a swap off, and for how long |
| `quiesce_expired` | the active quiesce timed out; the swap is waiting passively for idle |
| `last_swap_at`, `last_swap_outcome`, `updated_at` | the last attempt, its verdict, and snapshot freshness |

`last_swap_outcome` is one of `swapped`, `crash_respawn`, `deferred_no_initialize_recorded`, `deferred_handshake_not_observed`, `deferred_in_flight`. Each deferral is ALSO logged to stderr — on the transition, then at most once every 5 minutes while the same denial persists. A stateless swap records the same `swapped`; the two handshake deferrals can only occur on a legacy session. `session_protocol` and `listen_stream_id` are additive on the unchanged `v1` schema — a reader binds only on an unrecognised schema string, and `--status` renders an absent field as `(none)`.

A snapshot is classified against the binary currently on disk: **current** (hashes equal), **pending** (hashes differ but the swap is younger than `--stale-grace`, or its age/path cannot be read — the fail-safe direction, so a just-rebuilt binary never draws a false alarm), or **stale** (hashes differ AND the swap has been pending at least the grace period).

The snapshot carries no request payloads, no environment and no credentials — only pids, paths, content hashes and JSON-RPC ids.

### Leftover state files are the steady state

A shim removes its own snapshot when it shuts down cleanly. A SIGKILLed or harness-terminated shim never does, so its file persists with a dead pid. The reader skips any snapshot whose `shim_pid` is not a live process (a `signal 0` probe — which cannot distinguish a *reused* pid, at worst one stale advisory line and never anything destructive; `EPERM` counts as **alive**, see the residuals), and `--status` **removes** those leftovers as it reports them. `--stale-only` never reports skips at all: it is consumed by `scripts/dev`, where leftover-file chatter on a machine with nothing actually stale would be pure noise.

Because that prune DELETES files in an operator-supplied directory, the reader only treats a file as a snapshot when it positively validates as one, on three axes: its name is `<positive-pid>.json` (the canonical form `writeState` produces), its `schema` is exactly `fishhawk-mcp-shim/state/v1`, and its `shim_pid` equals the pid in its own filename. Anything failing any of those — an unrelated `*.json`, another tool's document, a snapshot whose recorded pid contradicts its name — is reported on stderr under `--status` and left strictly alone. Only a fully validated snapshot for a dead pid is ever removed.

**Shared state directory (residual).** The default `${TMPDIR:-/tmp}/fishhawk-mcp-shim` lives under a world-writable temp dir. The shim creates it `0700`, but a directory that already exists with a permissive mode (planted by another local user before any shim ran) is used as found. In that case another local user can drop a well-formed `<pid>.json` naming a live pid, which `--status` would then report and whose `child_path` it would hash — leaking the first 12 hex characters of the sha-256 of any file that user could already have the shim read. Nothing follows a planted symlink: `CreateTemp` is `O_EXCL` and `rename` replaces a link rather than writing through it. The exposure is local-only and read-of-hash-prefix, accepted for a dev-loop diagnostic; on a shared host, point `--state-dir` (or `FISHHAWK_MCP_SHIM_STATE_DIR`) at a directory you own — and see the state-dir coupling note below before doing so.


## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--child` | sibling `fishhawk-mcp` next to the shim executable | path to the `fishhawk-mcp` child binary |
| `--poll-interval` | `2s` | how often to poll the child binary for a content change |
| `--quiesce-timeout` | `30s` | how long to wait for zero in-flight requests before deferring a swap |
| `--status` | off | report every live shim's swap state and exit — spawns no child, reads no stdin, writes no state file |
| `--stale-only` | off | with `--status`: print ONLY stale shims, and **nothing at all** (stdout or stderr) when none are stale |
| `--version` | off | print the SHIM's own build identity, `<Version> (<GitSHA>)` (bare `<Version>` when unstamped), and exit — like `--status` it spawns no child, reads no stdin and writes no state file (#4117). The CHILD's identity is the `serverInfo.version` it advertises on `initialize` |
| `--state-dir` | `${TMPDIR:-/tmp}/fishhawk-mcp-shim` | where per-shim snapshots live (env: `FISHHAWK_MCP_SHIM_STATE_DIR`) |
| `--stale-grace` | `60s` | how long a pending swap must have been outstanding before it counts as stale |
| `--env-file` | `../.env` beside the shim's `bin/` dir, sourced only inside a fishhawk checkout | the `.env` each child spawn sources `FISHHAWK_HOST_LABEL`, `FISHHAWK_HOST_CAPACITY` and every `FISHHAWK_ACCEPTANCE_PROVISIONER_*` variable from when the shim's own env lacks them; `--env-file=` disables sourcing. See [Host settings from the checkout .env](#host-settings-from-the-checkout-env-5592) |

## Registration

**One-time operator re-registration (required).** To move a live session off the manual-reconnect treadmill you must re-point the harness's `fishhawk` MCP server entry at the shim **instead of** `fishhawk-mcp` — a one-time step per host. If a plain `fishhawk-mcp` entry already exists, remove it and re-add pointed at the shim binary:

```sh
fishhawk token login --backend-url http://localhost:8080   # mint a credential once
claude mcp remove fishhawk    # drop the existing plain fishhawk-mcp entry, if any
claude mcp add fishhawk -- /path/to/bin/fishhawk-mcp-shim
```

The registration mirrors the sibling [`fishhawk-mcp`](../fishhawk-mcp/README.md#install-operators) form — the binary path given positionally after the `--` separator — just pointed at the shim binary. With the standard `bin/` layout no `--child` flag is needed. Run `/mcp` once after re-registering so the session picks up the shim; from then on child rebuilds hot-swap with no further `/mcp`.

The shim passes its env through to the child, adding at most the host settings and provisioner registrations below ([Host settings from the checkout .env](#host-settings-from-the-checkout-env-5592)): it adds no auth of its own and forwards `FISHHAWK_API_TOKEN` / `FISHHAWK_BACKEND_URL` straight to the child. With a **stored credential** (`fishhawk token login`) there is no `--env FISHHAWK_API_TOKEN` to pass — the child resolves the bearer from the shared [`credstore`](../../../credstore/README.md) at startup. If you would rather keep the token in the environment, wire it with `-e FISHHAWK_API_TOKEN=$FISHHAWK_API_TOKEN` on the `claude mcp add` line above (and `FISHHAWK_BACKEND_URL` too when it is not the default `http://localhost:8080`); an explicit env token wins over the store.

### `scripts/dev` integration

The shim is wired into the dev loop ([#1922](https://github.com/kuhlman-labs/fishhawk/issues/1922)) as the fifth rebuild-matrix binary with its **own** trigger glob (`backend/cmd/fishhawk-mcp-shim/` only — deliberately not the `backend/internal/plan|spec` shared-lib case, so it rebuilds rarely). `scripts/dev reload` (`--all`) rebuilds `bin/fishhawk-mcp-shim` alongside the others; a running shim keeps its open inode, so the on-disk rebuild is inert until a manual `/mcp` (see the accepted residual below).

`scripts/dev up`/`reload` select exactly one closing banner:

- **schema-major bump, shim not registered, registration undetermined (or the shim binary was itself rebuilt)** — a `.fishhawk/workflows.yaml` `version:` MAJOR change; unconditional and first in precedence (#1422). The stern `ACTION REQUIRED` wording: the live `fishhawk-mcp` validates the spec locally on its stale embedded schema, so the loop stays broken until you run `/mcp`. The rebuilt-shim and undetermined conjuncts are fail-safe — a running shim keeps its open inode, so a shim-binary rebuild needs a manual `/mcp` regardless, and a registration that could not be read (#4875) cannot promise a swap.
- **schema-major bump, shim registered and not itself rebuilt** — the same bump and the same precedence slot, but a different body (#2349): the registered shim **should have hot-swapped** the rebuilt child, so the new major is expected to be live already and the banner asks you to VERIFY (a `fishhawk_doctor` reporting `spec.valid: true`, or a version-returning tool call reflecting the new GitSHA) rather than reconnect. Like the auto-swap note it states the swap as an expectation, never as fact — `scripts/dev` cannot observe the harness-owned shim — and names `bin/fishhawk-mcp-shim --status` then `/mcp` as the refutation path (#2831).
- **shim rebuilt** — `fishhawk-mcp-shim` source changed: a distinct banner telling you to run `/mcp` once (the shim swaps its child, not itself).
- **reconnect** — `fishhawk-mcp` changed and the shim is **not** registered: the legacy manual-reconnect banner.
- **auto-swap** — `fishhawk-mcp` changed and the shim **is** registered: a one-line note stating that the shim **should** hot-swap the rebuilt child within about two poll intervals, and that a version-returning tool call reflecting the new GitSHA is what confirms or refutes it. It deliberately does not assert the swap as an accomplished fact: `scripts/dev` cannot observe the harness-owned shim process, and a false "no `/mcp` needed" is exactly the silent-stale trap #2831 describes.
- **undetermined** — `fishhawk-mcp` changed and `claude mcp get fishhawk` gave no usable answer ([#4875](https://github.com/kuhlman-labs/fishhawk/issues/4875)): a `VERIFY` banner saying the registration is undetermined, that a registered shim should hot-swap the rebuilt child, that a version-returning tool call reflecting the new GitSHA confirms it, and that `bin/fishhawk-mcp-shim --status` then `/mcp` is the refutation path. A schema-major bump or a rebuilt shim binary outranks it.

`scripts/dev up` (inherited by `reload`/`post-merge`) also runs a **non-fatal stale-shim advisory**, mirroring the stale-worktree one: it probes `bin/fishhawk-mcp-shim --status --stale-only` and, on non-empty output, prints a warning naming each stale shim and pointing at `/mcp`. Every degrade is silence — no shim binary, a non-executable path, a non-zero probe exit, empty output, probe stderr (which is discarded outright, so a future diagnostic writing to stderr cannot turn the advisory into noise), and a probe that **does not return in time**: the call is wall-clock bounded (`_run_with_timeout`, 5s) because `cmd_up` runs it before anything else, so an unbounded probe would hang `scripts/dev up`/`reload` rather than degrade.

**State-dir coupling.** The advisory forwards `FISHHAWK_MCP_SHIM_STATE_DIR` to the probe as `--state-dir` only when that variable is set in `scripts/dev`'s OWN environment. A shim registered with a custom state dir that `scripts/dev` cannot see (for example `claude mcp add ... -e FISHHAWK_MCP_SHIM_STATE_DIR=...`) writes its snapshots elsewhere, the probe reads the default dir, finds nothing, and stays silent — a false negative. Treat the override as test-only unless you also export it where `scripts/dev` runs.

Registration is detected via the `FISHHAWK_MCP_SHIM_REGISTERED` env override (sourced from `.env`; `1`/`true` or `0`/`false`) winning over a bounded `claude mcp get fishhawk` probe. **Not registered** is an answer: the `claude` CLI is absent, or it ran and exited 1-123, or it exited 0 without naming the shim; that keeps the manual banner (the fail-safe direction). **Undetermined** is no answer: the probe expired, could not start or launch (exit 124-127), was killed (exit >= 128), or exited 0 with no output. `reload` runs the probe before its guards and teardown, so a hung CLI can never leave the backend down; see "Bounded registration probe" in [`scripts/README.md`](../../../scripts/README.md).

## Host settings from the checkout .env (#5592)

A session's stdio `fishhawk-mcp` and the host dispatcher `scripts/dev` starts
must agree on `FISHHAWK_HOST_LABEL` (the `local-implement:<label>` and
`host:<label>:capacity` groups) and, until ADR-094 Amendment A5
([#5609](https://github.com/kuhlman-labs/fishhawk/issues/5609)) ships, on
`FISHHAWK_HOST_CAPACITY`. `scripts/dev` reads both from the checkout `.env`;
the harness's MCP registration does not. So when the shim's own environment
lacks either key, the shim sources it from that `.env` into every child it
spawns. The same holds for the acceptance provisioner registry
(`FISHHAWK_ACCEPTANCE_PROVISIONER_*`, [#5885](https://github.com/kuhlman-labs/fishhawk/issues/5885));
see [Acceptance provisioner registrations](#acceptance-provisioner-registrations-5885).

1. **Trust model.** `.env` is operator-owned code that `scripts/dev` already
   sources at every `up` and reload. The shim runs it the same way, as the
   operator's own user: `zsh -f -c 'set -a; source "$1" …'` with an
   environment of only `PATH` and `HOME`, stdin and stdout of the `source`
   on the null device, and stderr discarded. It runs at EVERY child spawn,
   so any side effect in the file runs then too; a process the file
   backgrounds is killed when the evaluation ends (item 5). A `.env` that
   reads an ambient variable (say `${USER}`) sees it unset here. `zsh -f` skips
   `~/.zshenv` and the other startup files, but zsh always reads
   `/etc/zshenv`; a key exported there is what a `scripts/dev` child sees
   too.
2. **An allowlist, only as exported scalars.** Only the two host keys,
   `FISHHAWK_HOST_LABEL` and `FISHHAWK_HOST_CAPACITY`, plus the
   `FISHHAWK_ACCEPTANCE_PROVISIONER_*` prefix family (a name matching
   `^FISHHAWK_ACCEPTANCE_PROVISIONER_[A-Za-z0-9_]+$`) are ever read back, and
   each only when zsh types it as an exported scalar, integer or float:
   exactly what a child of `set -a; source .env` sees. An array (zsh never
   exports one) or a `typeset +x` key is not sourced. No other key in the
   file (the token, `FISHHAWK_HOST_DISPATCH_STATE_DIR`,
   `FISHHAWK_AGENT_ENV_*`, the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*`, the
   bare prefix, anything) can reach the child.
3. **Explicit env wins, per variable.** A key present in the shim's
   environment, even set-but-empty (`FISHHAWK_HOST_LABEL=` in the
   registration), is never overridden. That holds for each family variable
   on its own: a registration-env `_CMD` wins while the `.env` still supplies
   the `_TEARDOWN_CMD`, and a set-but-empty registration value blocks
   sourcing, so `fishhawk-mcp` resolves that provisioner unregistered. An
   empty sourced value is skipped.
4. **Which file.** The default is `../.env` beside the shim's `bin/` dir,
   sourced ONLY when that directory is a fishhawk checkout: `../.git` exists
   and `../scripts/dev` is a regular file. In a release install (the shim in
   some `bin/` with no checkout around it) the default sources nothing and
   the shim says so once on stderr, naming the skipped path and
   `--env-file` as the remedy. `--env-file <path>` names a file anywhere;
   `--env-file=` disables sourcing (a host without zsh, or an operator who
   prefers none). For the default and an explicit file alike, the file must
   be a regular file owned by the current uid and not group- or
   world-writable.
5. **Fail closed.** A missing file is silent. Each of these gives one stderr
   line naming the file and the reason, never a value or any text of the
   file, and sources nothing: a stat error, a FIFO or other non-regular file
   (never opened, so it cannot block a spawn), a file another uid owns, a
   group- or world-writable file, zsh missing from `PATH`, the 5 s timeout,
   a non-zero exit, a process left holding the output open, more than 16 KiB
   of output, and a malformed frame (the file called `exit`, printed from a
   trap, or put a NUL in a value). The frame is all-or-nothing: a malformed
   family member (a NUL in a provisioner value, a name outside the family's
   shape) also stops the host keys being sourced on that spawn. The evaluator's whole process group is
   SIGKILLed on every path once it returns, the timeout, a refusal and a
   clean exit alike, so nothing the file backgrounds outlives the evaluation.
6. **Invalid capacity.** A sourced `FISHHAWK_HOST_CAPACITY` that is not an
   integer in 1..64 (the rule `fishhawk-mcp` applies) is skipped with a line
   naming the key and the range, not the value, so it can never stop the
   child from starting. The label is still sourced.
7. **CRLF.** The shim does no CR or whitespace normalisation: whatever zsh
   yields is passed as is, for example a trailing `\r` from a CRLF file, and
   `fishhawk-mcp` trims the label and the capacity.
8. **When it applies.** The file is re-read at every spawn: startup, a
   hot-swap and a crash-respawn, so an edited `.env` moves the session's
   label or capacity at the next spawn, as `scripts/dev reload` moves the
   dispatcher's. One `/mcp` is needed after the shim binary itself changes.
   A value hand-set in the MCP registration's env keeps winning; remove it
   to let the `.env` govern. Each spawn logs one line naming the sourced
   keys and the file, never their values.

### Acceptance provisioner registrations (#5885)

**Migration to `target.provision` (ADR-160).** Upgrade fishhawkd first and
list the run's `owner/name` in `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`.
Update MCP and every eligible runner. Before declaring the block, set
`FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` in each launcher's environment,
including the shim's parent for interactive dispatch. The shim passes that
switch through unchanged, even when empty. It never sources the switch or
`FISHHAWK_ACCEPTANCE_PREVIEW_*` from the checkout `.env`, including on
respawn. Only the exact value `1` enables supply.

Check `fishhawk_doctor.acceptance_provisioning` for the interactive and
dispatcher settings separately. Its warnings name each deprecated family
present, `FISHHAWK_ACCEPTANCE_PREVIEW_*` or
`FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*`. Keep existing registrations
and legacy settings until pinned runs drain. The shim continues sourcing
missing named registrations for those runs, with explicit launcher settings
winning per key.

For a pinned named stage, `fishhawk_dispatch_stage(acceptance)` resolves a declared
`target: {provisioner: <name>}` from the `fishhawk-mcp` process environment,
and the runner it spawns inherits that environment and runs the registered
command. So every set `FISHHAWK_ACCEPTANCE_PROVISIONER_*` line in the `.env`
(for `dev_preview`, `FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD` and
`_TEARDOWN_CMD`, plus any `_TIMEOUT_SECS` / `_READY_TIMEOUT_SECS`) is sourced
into each child, under the rules above. Values are carried verbatim (spaces
and quotes intact) and never logged: the per-spawn line names keys only.

**A `_CMD` value sourced from `.env` is a command `fishhawk-mcp` (via the
runner) EXECUTES.** The `.env` must therefore stay operator-owned: gitignored,
mode 0600, and never repository-supplied. The ownership and permission checks
in item 4 refuse a file another uid owns or others can write, but nothing
here can tell an operator's file from one a repository put there.

**There is no `dev_preview` default.** `scripts/dev` defaults the
`dev_preview` pair (and the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*` pair) into
the host dispatcher only; this released binary embeds no repository's command
text. For a pinned `dev_preview` stage in an interactive session, set the two
lines in `.env` (the quoted examples in `.env.example`). Without a registration,
dispatch that needs this provisioner refuses `acceptance_provisioner_unregistered`.
The host dispatcher keeps its default.

An edit to these lines reaches the session at the next child spawn (startup,
hot-swap or crash-respawn). A rebuilt shim binary itself needs one `/mcp`
before this sourcing is live.

## Layout

A separate binary built from the **backend module**, sibling to `fishhawk-mcp` per ADR-021.

- `watcher.go` — the sha-256 content poller (never mtime, settle-debounced).
- `supervisor.go` — quiesce, swap gate, session classification (one-way: stateless → legacy on an
  `initialize`, then latched), session re-establishment (legacy handshake replay with a synthetic
  id; SEP-2575 listen-stream re-send under the original id), crash respawn with capped backoff,
  orphaned-request error synthesis, swap-state publication.
- `protocol_stateless_e2e_test.go` — the end-to-end proof with a real go-sdk client and real
  `mcp.Server` children (self-contained; hoists nothing from the `supervisor_test.go` harness),
  including `TestDiscoveryRejectionFallsBackAndReplaysHandshake`: a child that refuses
  `server/discover`, so the fallback `initialize` reclassifies the session legacy (#3288).
- `state.go` — the swap-state snapshot, its atomic file transport, the liveness/staleness
  classifier and the `--status` renderer (#2831).
- `transport.go` (+ `transport_unix.go` / `transport_other.go`) — the `childTransport` seam a
  streamable-HTTP upstream can later replace stdio through (#655 phase 0).

## Accepted residuals

- **A same-turn schema-new tool fails once.** Claude Code honours `notifications/tools/list_changed` across turns but not mid-turn ([anthropics/claude-code#31893](https://github.com/anthropics/claude-code/issues/31893), verified in the ADR-060 spike set). A tool whose schema is brand-new in the just-swapped binary fails once within the turn it was announced, then works.
- **A long-lived in-flight request defers a swap indefinitely — by design.** Legitimate stdio calls in this repo block for hours (7200s `await_stage` heartbeats), so force-orphaning them to unblock a swap would be a worse defect than the one being fixed. The deferral is now VISIBLE instead of silent: the snapshot carries `deferred_in_flight` with the oldest request's id and age, and stderr says so on a rate-limited line. Ending the call, or `/mcp`, is the remedy.
- **A pid-reuse false positive is possible.** Liveness is a `signal 0` probe, which cannot tell a reused pid from the original. The worst case is one spurious advisory line; nothing destructive keys off it.
- **An unsignalable live pid is reported, never pruned.** The other direction of the same probe: `signal 0` against a live process owned by another user returns `EPERM`, which means *exists but not yours*, not *gone*. Because `--status` **deletes** the snapshots of pids it calls dead, `EPERM` is deliberately classified **alive** — a foreign shim writing into a shared state dir (or a reused pid now held by another user's process) has its snapshot reported rather than destroyed. The cost is one extra line for a pid the caller could not signal anyway; the alternative loses a running shim's diagnostic file.
- **A state-file write failure degrades the diagnostic, not the proxy.** A read-only or full `TMPDIR` logs once and the shim keeps serving frames.
- **Session classification comes from the client's own `_meta`.** A client that stamps no protocol version into its requests is treated as legacy — the fail-safe direction: that path still refuses a swap loudly (`deferred_no_initialize_recorded`) rather than swapping blind onto an uninitialised child.
- **Claude Code's client is not the go-sdk client.** How it handles an unsolicited or subscription-tagged `tools/list_changed` under 2026-07-28 cannot be observed from this repository, so the operator-visible confirmation of a swap stays what it was: a version-returning tool call reflecting the new GitSHA, **re-reading the tool description** rather than relying on a cached one (a cached description is exactly what a missed notification leaves behind).
- **The default `.env` is the shim binary's checkout, not the session's** (#5592). A session registered against one checkout's `bin/fishhawk-mcp-shim` reads that checkout's `.env`, whichever directory it works in. `--env-file` points elsewhere.
- **The `.env` checks are a stat before zsh opens the path** (#5592). A file swapped between the two is not caught; the file and its directory are the operator's own.
- **No provisioner default in the interactive session** (#5885). `scripts/dev` defaults the `dev_preview` pair into the host dispatcher. A pinned stage needing that named hook still requires an interactive registration. The shim sources missing keys only when `.env` sets them. See [Acceptance provisioner registrations](#acceptance-provisioner-registrations-5885).
- **Sourcing needs zsh** (#5592). A host without it gets one warning per spawn and no sourcing; register with `--env-file=` to silence it.
- **Shim-binary changes still need one manual `/mcp`.** The shim swaps the *child*; a rebuild of the shim itself is still owned by the harness, so a change to `fishhawk-mcp-shim` needs a one-time `/mcp` reconnect like any MCP server change.
