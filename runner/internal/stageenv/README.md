# stageenv — per-stage acceptance environment allocator

Contract for `runner/internal/stageenv`. Anchor: **#4019**, implementing
**ADR-115** (per-stage environment) for an acceptance stage whose workflow
declares `target.stage_environment: true` (spec contract:
`docs/spec/workflow-v2.md` § "Acceptance target (target)").

## The problem

A fixed acceptance target (`localhost:8090`) is one host-wide resource, so
concurrent acceptance stages on one host must serialize on it (ADR-094 D5's
`preview-target` group). An opted-in stage instead gets its own **10-port
block** and **namespace token**, so stages run side by side without sharing a
port, database or cache name.

## What it hands out

`Allocator{LockDir, Pool, Listen}.Allocate(stageID, host)` returns a `*Lease`
with unexported fields and these accessors:

| Method | Value |
|---|---|
| `PortBase()` | the block's first port; the preview binds it |
| `Namespace()` | `fh` + the first 16 lowercase hex characters of `sha256(stageID)` |
| `StageID()` | the stage id |
| `Env()` | exactly `FISHHAWK_STAGE_PORT_BASE=<base>`, `FISHHAWK_STAGE_NAMESPACE=<token>`, `FISHHAWK_STAGE_ID=<id>`, in that order |
| `Release()` | drops the flock; idempotent and nil-safe |

The caller exports `Env()` to the named provisioner's provision **and**
teardown hooks and to the acceptance agent, and calls `Release()` only after
teardown. Ports `base+1..base+9` are the project's for companion services; only
`<declared host>:<base>` is on the agent's egress allow-list.

## Pool

`FISHHAWK_STAGE_PORT_POOL=<lo>-<hi>` (inclusive; default `24000-25999`, below the
Linux `32768-60999` and IANA/macOS `49152-65535` ephemeral ranges). `ParsePool`
refuses, naming the variable: a malformed value, `lo < 1024`, `hi > 65535`,
`lo > hi`, a pool narrower than one block, and an **unaligned** pool (`lo` not a
multiple of 10, or `hi+1` not a multiple of 10). `Allocate` applies the same
rules to a hand-built `Pool`.

Alignment exists because every lock file is keyed by the block's **absolute**
base port (`port-24010.lock`), not its index in the pool. Two runners with
different but overlapping aligned pools therefore agree on block identity and
can never both hold `24010`.

## Allocation order

1. **Host.** `host` must be `localhost` (ASCII case-insensitive) or the literal
   `127.0.0.1`; anything else is `ErrUnsupportedHost`, returned before the lock
   directory is touched.
2. **Lock directory.** `MkdirAll(LockDir, 0700)`, then `Lstat(LockDir)` must
   show a **real directory** (a symlink or a regular file is refused), **owned
   by the runner uid**, with **no group or other permission bit**. Any failure
   is `ErrLockDirUnsafe`, and the message names the offending mode or uid. An
   unsafe directory is refused, never repaired: nothing in the package calls
   `Chmod`. A fresh directory is created 0700 and umask only clears bits, so a
   runner never trips its own guard.
3. **Walk.** Blocks are tried starting at `sha256(stageID) mod blocks`,
   wrapping, so concurrent stages usually start apart.
4. **Lock file.** `<LockDir>/port-<base>.lock` is opened
   `O_RDWR|O_CREATE|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC`, mode 0600. A symlink
   (`ELOOP`) or a handle whose `fstat` is not a regular file is
   `ErrLockFileUnsafe`. Then `flock(LOCK_EX|LOCK_NB)`; `EWOULDBLOCK` means
   another stage holds the block, so the walk moves on. Lock files are never
   unlinked: unlinking a flock'd path would let a new opener lock a different
   inode under the same name.
5. **Bind check.** Every port of the block must be bindable (Listen, then
   Close) on every loopback address the declared host can dial: `127.0.0.1`
   for `127.0.0.1`; `127.0.0.1` **and** `::1` for `localhost` (RFC 6761 §6.3;
   Go's dialer may try `::1` first). `EADDRNOTAVAIL` on `::1` counts as free
   (the host has no IPv6 loopback, so nothing can listen or be dialled there);
   any other Listen error marks the block busy, and the block is unlocked and
   skipped.
6. **Exhaustion** is `ErrPoolExhausted`, naming the pool and how many blocks
   were held by other stages versus busy on a port.

The flock is per open file description: it conflicts across separate `open()`
calls even in one process, and the kernel drops it when the holder exits, so a
crashed runner never strands a block.

## Lock domain: one TMPDIR per host user

The runner's `LockDir` is `$TMPDIR/fishhawk-stage-ports`. Runners only see each
other's leases through the same directory, so **every runner on a host must
share one TMPDIR**. On Linux `/tmp` is shared between users: if another user
pre-creates `/tmp/fishhawk-stage-ports`, allocation is refused (owner check) and
the stage fails closed. The remedy is a per-user TMPDIR (macOS already gives
each user one), shared by all of that user's runners.

## Authority helpers

- `TargetHost(declared)` returns the host of a `localhost:<port>` or
  `127.0.0.1:<port>` authority (port 1-65535) as spelled, else
  `ErrUnsupportedHost`.
- `RebindTargetHost(declared, base)` returns `<declared host>:<base>`.
- `RewriteAuthority(text, from, to)` replaces every `from` not followed by
  another digit (`localhost:8090` never matches inside `localhost:80901`) and
  returns the count. It runs declared→allocated on the prompt and
  allocated→declared on persisted scenario rows.

## Limits

- **Bind-check TOCTOU.** A port can be taken between the check and the
  provision hook's bind; the hook or the readiness gate then fails category C,
  which ADR-115 D1 treats as retryable.
- **Wildcard listeners on macOS/BSD.** Go sets `SO_REUSEADDR`, under which BSD
  lets the probe bind `127.0.0.1:<p>` beside another process's `0.0.0.0:<p>` or
  `[::]:<p>` listener, so the probe misses it. A preview binding the specific
  loopback address then wins the dial; one binding the wildcard fails at
  provision (category C). Linux refuses the probe and the block is skipped.
- The `Listen` seam exists for tests; production uses `net.Listen("tcp", …)`.
